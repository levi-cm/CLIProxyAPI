package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"
)

type backend struct {
	name         string
	base         *url.URL
	readyURL     string
	state        string
	incarnation  int64
	lastProbe    time.Time
	markDowns    int64
	failedProbes int
	firstFailure time.Time
	// Reject a readiness result begun before a data-plane failure or refusal.
	generation  uint64
	probeCancel context.CancelFunc
	sessions    map[*session]struct{}
	// Last tagged refusal while serving; see observeProbeLocked.
	refusedAt time.Time
}

type session struct {
	ctx         context.Context
	cancel      context.CancelFunc
	incarnation int64
	// Once response headers are committed, close even a backpressured client.
	downstream net.Conn
}

type forwarder struct {
	cfg         config
	log         *slog.Logger
	dial        func(ctx context.Context, network, address string) (net.Conn, error)
	transport   *http.Transport
	probeClient http.Client
	backends    []*backend

	mu                         sync.Mutex
	changed                    chan struct{}
	holdStarted                chan struct{}
	newestIncarnation          int64
	holding                    int
	holdOverflow, bodyOverflow int64
	reservedBytes              int64
}

func newForwarder(cfg config, log *slog.Logger) *forwarder {
	// A fresh HTTP/1 connection per dispatch prevents net/http from replaying
	// an idempotent request on a reused connection. TCP keepalive remains on.
	dialer := &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}
	f := &forwarder{
		cfg: cfg, log: log, dial: dialer.DialContext,
		changed: make(chan struct{}), holdStarted: make(chan struct{}),
	}
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	f.transport = &http.Transport{
		DialContext: f.dialBackend,
		Protocols:   protocols, DisableKeepAlives: true, DisableCompression: true,
	}
	f.probeClient = http.Client{
		Transport:     f.transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	for _, c := range cfg.Backends {
		base, _ := url.Parse(c.BaseURL) // validated by loadConfig
		f.backends = append(f.backends, &backend{name: c.Name, base: base, readyURL: c.ReadyURL, state: "unknown", sessions: make(map[*session]struct{})})
	}
	return f
}

func (f *forwarder) dialBackend(ctx context.Context, network, address string) (net.Conn, error) {
	conn, err := f.dial(ctx, network, address)
	if err != nil {
		return nil, &upstreamDialError{err}
	}
	if guard, ok := ctx.Value(writeGuardKey{}).(*writeGuard); ok {
		return guardedConn{conn, guard}, nil
	}
	return conn, nil
}

func (f *forwarder) startProbes(ctx context.Context) func() {
	var wg sync.WaitGroup
	for _, b := range f.backends {
		wg.Go(func() { f.probeLoop(ctx, b) })
	}
	return wg.Wait
}

func (f *forwarder) probeLoop(ctx context.Context, b *backend) {
	for ctx.Err() == nil {
		f.mu.Lock()
		gen, wake := b.generation, f.holdStarted
		probeCtx, cancel := context.WithTimeout(ctx, time.Duration(f.cfg.ProbeTimeout))
		b.probeCancel = cancel
		f.mu.Unlock()

		state, inc := f.probe(probeCtx, b)
		f.mu.Lock()
		if gen == b.generation && probeCtx.Err() != context.Canceled && ctx.Err() == nil {
			if probeCtx.Err() == context.DeadlineExceeded {
				state, inc = "suspect", 0
			}
			f.observeProbeLocked(b, state, inc)
		}
		cancel()
		b.probeCancel = nil
		interval := f.cfg.ProbeInterval
		if f.holding > 0 {
			interval = f.cfg.ProbeIntervalHolding
		}
		f.mu.Unlock()
		timer := time.NewTimer(time.Duration(interval))
		select {
		case <-ctx.Done():
		case <-wake: // Hold began while probing or between probes. Sample now.
		case <-timer.C:
		}
		timer.Stop()
	}
}

func (f *forwarder) probe(ctx context.Context, b *backend) (string, int64) {
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, b.readyURL, nil)
	if err != nil {
		return "unknown", 0
	}
	resp, errDo := f.probeClient.Do(r)
	if errDo != nil {
		return "suspect", 0
	}
	defer resp.Body.Close()
	const maxReadyBody = 4096
	data, errRead := io.ReadAll(io.LimitReader(resp.Body, maxReadyBody+1))
	var ready struct {
		State       string
		Incarnation int64
	}
	if isConnectionError(errRead) {
		return "suspect", 0
	}
	if errRead != nil || len(data) > maxReadyBody || json.Unmarshal(data, &ready) != nil {
		return "unknown", 0
	}
	switch ready.State {
	case "serving":
		if resp.StatusCode == http.StatusOK {
			return ready.State, ready.Incarnation
		}
	case "draining", "fenced", "standby", "starting":
		if resp.StatusCode == http.StatusServiceUnavailable {
			return ready.State, ready.Incarnation
		}
	}
	return "unknown", 0
}

func (f *forwarder) observeProbeLocked(b *backend, state string, inc int64) {
	now := time.Now()
	b.lastProbe = now.UTC()
	if state == "suspect" || state == "unknown" {
		if b.failedProbes == 0 {
			b.firstFailure = now
		}
		b.failedProbes++
		switch {
		case b.state == "down" || b.state == "fenced":
			return
		case b.failedProbes >= 3 && now.Sub(b.firstFailure) >= 3*time.Second:
			state = "down"
		}
		inc = b.incarnation
	} else {
		if inc > 0 && inc < b.incarnation {
			return
		}
		// A node can report serving while it refuses every request, e.g. after
		// its egress gateway died. The immediate probe of a new hold would mark
		// it up again at once and retry in a tight loop, so wait one holding
		// interval before trusting the same incarnation again.
		if state == "serving" && b.state == "draining" && inc == b.incarnation &&
			time.Since(b.refusedAt) < time.Duration(f.cfg.ProbeIntervalHolding) {
			return
		}
		if state == "serving" && !f.acceptServingLocked(b, inc) {
			return
		}
		b.failedProbes, b.firstFailure = 0, time.Time{}
	}
	f.transitionLocked(b, state, max(inc, b.incarnation), "probe")
}

func (f *forwarder) acceptServingLocked(b *backend, inc int64) bool {
	if inc < f.newestIncarnation {
		if b.incarnation < f.newestIncarnation {
			f.transitionLocked(b, "down", b.incarnation, "newer_incarnation")
		}
		return false
	}
	if inc > f.newestIncarnation {
		f.newestIncarnation = inc
		for _, peer := range f.backends {
			if peer != b && peer.incarnation < inc && (peer.state == "serving" || len(peer.sessions) != 0) {
				f.transitionLocked(peer, "down", peer.incarnation, "newer_incarnation")
			}
		}
	}
	return true
}

func (f *forwarder) transitionLocked(b *backend, state string, inc int64, reason string) {
	old, oldInc := b.state, b.incarnation
	b.state, b.incarnation = state, inc
	if old == state && oldInc == inc {
		return
	}
	switch state {
	case "serving":
		f.log.Info("mark_up", "backend", b.name, "previous", old, "incarnation", inc)
	case "draining":
		f.log.Info("draining", "backend", b.name, "previous", old)
	case "unknown", "suspect":
		f.log.Info("unconfirmed_readiness", "backend", b.name, "previous", old)
	case "down", "fenced":
		if old != "down" && old != "fenced" {
			b.markDowns++
			f.log.Info("mark_down", "backend", b.name, "state", state, "previous", old, "reason", reason)
		}
		for s := range b.sessions {
			s.cancel()
			if s.downstream != nil {
				_ = s.downstream.Close()
			}
			delete(b.sessions, s)
		}
	}
	close(f.changed)
	f.changed = make(chan struct{})
}

func (f *forwarder) failed(b *backend, s *session, reason string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if s.ctx.Err() != nil || s.incarnation != b.incarnation || b.state != "serving" {
		return
	}
	b.generation++
	f.transitionLocked(b, "suspect", b.incarnation, reason)
}

func (f *forwarder) refusedAdmission(b *backend, s *session) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if s.ctx.Err() != nil || b.state != "serving" || b.incarnation != s.incarnation {
		return
	}
	b.generation++
	b.refusedAt = time.Now()
	f.transitionLocked(b, "draining", b.incarnation, "not_admitted")
}

func (f *forwarder) status(w http.ResponseWriter) {
	type row struct {
		Name          string    `json:"name"`
		State         string    `json:"state"`
		Incarnation   int64     `json:"incarnation"`
		LastProbe     time.Time `json:"last_probe"`
		MarkDownCount int64     `json:"mark_down_count"`
	}
	f.mu.Lock()
	rows := make([]row, 0, len(f.backends))
	for _, b := range f.backends {
		rows = append(rows, row{b.name, b.state, b.incarnation, b.lastProbe, b.markDowns})
	}
	status := map[string]any{"backends": rows, "holding": f.holding, "hold_overflow": f.holdOverflow, "body_overflow": f.bodyOverflow}
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(status)
}
