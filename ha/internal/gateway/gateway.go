// Package gateway fences the proxy's HTTP and CONNECT egress at the local agent.
package gateway

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

type Authority interface {
	Snapshot() (role string, incarnation int64, validUntilBoottimeNs int64)
	Revalidate(ctx context.Context) (incarnation int64, err error)
}

type Config struct {
	Listen             string
	StandbyAllow       []string
	RevalidateInterval time.Duration
	FenceGrace         time.Duration
}

type Gateway struct {
	cfg   Config
	auth  Authority
	now   func() int64
	allow map[string]bool

	mu sync.Mutex
	// Fence requires a new snapshot. A linearizable mismatch retires the
	// incarnation itself, even if local renewals keep extending its deadline.
	fencedInc, fencedUntil int64
	retiredInc             int64
	writerInc              int64
	stopping               bool
	active                 map[*session]struct{}

	accepted         int64
	refusedStandby   int64
	refusedFenced    int64
	closedOnFence    int64
	revalidateErrors int64
}

type session struct {
	inc                  int64 // zero for an independently standby-allowed session
	ctx                  context.Context
	cancel               context.CancelFunc
	upstream, downstream net.Conn
	// committed: bytes went upstream or the tunnel was answered, so the
	// client can no longer get a refusal. Guarded by Gateway.mu.
	committed bool
}

func New(cfg Config, auth Authority, nowBoottimeNs func() int64) *Gateway {
	if cfg.Listen == "" {
		cfg.Listen = "127.0.0.1:18080"
	}
	if cfg.RevalidateInterval <= 0 {
		cfg.RevalidateInterval = 250 * time.Millisecond
	}
	if cfg.FenceGrace <= 0 {
		cfg.FenceGrace = 500 * time.Millisecond
	}
	g := &Gateway{
		cfg: cfg, auth: auth, now: nowBoottimeNs,
		active: make(map[*session]struct{}),
		allow:  make(map[string]bool),
	}
	for _, entry := range cfg.StandbyAllow {
		entry = strings.ToLower(strings.TrimSpace(entry))
		if strings.HasPrefix(entry, "[") && strings.HasSuffix(entry, "]") {
			entry = entry[1 : len(entry)-1]
		}
		g.allow[entry] = true
	}
	return g
}

func (g *Gateway) CountersMap() map[string]int64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	return map[string]int64{
		"open":              int64(len(g.active)),
		"accepted":          g.accepted,
		"refused_standby":   g.refusedStandby,
		"refused_fenced":    g.refusedFenced,
		"closed_on_fence":   g.closedOnFence,
		"revalidate_errors": g.revalidateErrors,
	}
}

// closeLocked also covers a dial still in progress. dial rejects a
// late connection if the session disappeared during the dial. A session
// that has not committed keeps its downstream, so its handler can still
// send the refusal.
func (g *Gateway) closeLocked(s *session) {
	delete(g.active, s)
	s.cancel()
	if s.upstream != nil {
		_ = s.upstream.Close()
	}
	if s.downstream != nil && s.committed {
		_ = s.downstream.Close()
	}
}

func (g *Gateway) fenceExceptLocked(validInc int64) {
	for s := range g.active {
		if s.inc != 0 && s.inc != validInc {
			g.closeLocked(s)
			g.closedOnFence++
		}
	}
}

// refreshLocked checks admission and retires old sessions under the same lock.
func (g *Gateway) refreshLocked() (role string, writerInc int64, remaining time.Duration) {
	role, inc, until := g.auth.Snapshot()
	if role != "writer" {
		g.fencedInc, g.fencedUntil = 0, 0
	}
	if role == "writer" && inc > g.retiredInc && (inc != g.fencedInc || until > g.fencedUntil) {
		if now := g.now(); now > 0 && now < until {
			remaining = time.Duration(until - now)
			writerInc = inc
		}
	}
	if g.writerInc != writerInc {
		g.fenceExceptLocked(writerInc)
		g.writerInc = writerInc
	}
	return
}

// Fence closes writer sockets before returning. Call it outside the authority's
// state lock, since it snapshots the deadline that must be superseded.
func (g *Gateway) Fence() {
	g.mu.Lock()
	defer g.mu.Unlock()
	_, g.fencedInc, g.fencedUntil = g.auth.Snapshot()
	g.fenceExceptLocked(0)
	g.writerInc = 0
}

type connKey struct{}

func (g *Gateway) ListenAndServe(ctx context.Context) error {
	ln, err := net.Listen("tcp", g.cfg.Listen)
	if err != nil {
		return err
	}
	return g.Serve(ctx, ln)
}

func (g *Gateway) Serve(ctx context.Context, ln net.Listener) error {
	ctx, cancel := context.WithCancel(ctx)
	server := &http.Server{Handler: http.HandlerFunc(g.serveProxy), MaxHeaderBytes: 64 << 10,
		ReadHeaderTimeout: 5 * time.Second, DisableGeneralOptionsHandler: true,
		BaseContext: func(net.Listener) context.Context { return ctx },
		ConnContext: func(ctx context.Context, c net.Conn) context.Context { return context.WithValue(ctx, connKey{}, c) },
	}
	var wg sync.WaitGroup
	wg.Go(func() { g.watchDeadline(ctx) })
	wg.Go(func() { g.revalidateLoop(ctx) })
	wg.Go(func() {
		<-ctx.Done()
		g.mu.Lock()
		g.stopping = true
		for s := range g.active {
			g.closeLocked(s)
		}
		g.mu.Unlock()
		_ = server.Close()
	})
	err := server.Serve(ln)
	cancel()
	wg.Wait()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func (g *Gateway) watchDeadline(ctx context.Context) {
	// Re-read CLOCK_BOOTTIME even if the Go timer's clock stopped in suspend.
	poll := max(time.Nanosecond, g.cfg.FenceGrace/2)
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			g.mu.Lock()
			_, inc, remaining := g.refreshLocked()
			g.mu.Unlock()
			wait := poll
			if inc != 0 {
				wait = min(wait, remaining)
			}
			timer.Reset(wait)
		}
	}
}

func (g *Gateway) revalidateLoop(ctx context.Context) {
	ticker := time.NewTicker(g.cfg.RevalidateInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			g.mu.Lock()
			_, before, _ := g.refreshLocked()
			g.mu.Unlock()
			if before == 0 {
				continue
			}
			seen, err := g.auth.Revalidate(ctx)
			g.mu.Lock()
			if err != nil {
				g.revalidateErrors++
			} else if seen != before {
				g.retiredInc = max(g.retiredInc, before)
			}
			g.refreshLocked()
			g.mu.Unlock()
		}
	}
}

func (g *Gateway) admit(r *http.Request, host, port string) *session {
	g.mu.Lock()
	defer g.mu.Unlock()
	role, inc, _ := g.refreshLocked()
	host = strings.ToLower(host)
	allowed := g.allow[host] || g.allow[net.JoinHostPort(host, port)]
	if g.stopping || (inc == 0 && !allowed) {
		if role == "standby" && !g.stopping {
			g.refusedStandby++
		} else {
			g.refusedFenced++
		}
		return nil
	}
	ctx, cancel := context.WithCancel(r.Context())
	conn, _ := ctx.Value(connKey{}).(net.Conn)
	s := &session{inc: inc, ctx: ctx, cancel: cancel, downstream: conn}
	g.active[s] = struct{}{}
	g.accepted++
	return s
}

func (g *Gateway) finish(s *session) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.active, s)
	s.cancel()
	if s.upstream != nil {
		_ = s.upstream.Close()
	}
}

func (g *Gateway) dial(s *session, network, addr string) (net.Conn, error) {
	dialer := net.Dialer{Timeout: 5 * time.Second}
	c, err := dialer.DialContext(s.ctx, network, addr)
	if err != nil {
		return nil, err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.refreshLocked()
	if _, ok := g.active[s]; !ok {
		_ = c.Close()
		return nil, context.Canceled
	}
	s.upstream = c
	return upstreamConn{Conn: c, gateway: g, session: s}, nil
}

// upstreamConn guards both the tunnel copy and net/http's absolute-form writes.
// Embedding net.Conn keeps copy fast paths from writing around the check.
type upstreamConn struct {
	net.Conn
	gateway *Gateway
	session *session
}

func (c upstreamConn) Write(p []byte) (int, error) {
	if !c.gateway.commit(c.session) {
		return 0, context.Canceled
	}
	// Never hold the gateway lock across a write. Fence must be able to
	// close this connection even when the upstream is backpressured.
	return c.Conn.Write(p)
}

// commit checks current authority and marks s committed unless it ended.
func (g *Gateway) commit(s *session) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if s.inc != 0 {
		g.refreshLocked()
	}
	if _, active := g.active[s]; !active || s.ctx.Err() != nil {
		return false
	}
	s.committed = true
	return true
}

// cut reports that s ended before it committed: a fence, lapse or shutdown
// stopped it before any byte reached the provider.
func (g *Gateway) cut(s *session) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if s.inc != 0 {
		g.refreshLocked()
	}
	_, active := g.active[s]
	return !s.committed && (!active || s.ctx.Err() != nil)
}

func (c upstreamConn) CloseWrite() error {
	if half, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return half.CloseWrite()
	}
	return c.Conn.Close()
}
