package authority

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"syscall"
	"time"

	"go.etcd.io/etcd/api/v3/v3rpc/rpctypes"
	clientv3 "go.etcd.io/etcd/client/v3"

	"github.com/router-for-me/CLIProxyAPI/v8/ha/internal/clock"
	"github.com/router-for-me/CLIProxyAPI/v8/ha/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/ha/internal/ipc"
)

const (
	pollInterval  = 500 * time.Millisecond
	checkInterval = 25 * time.Millisecond
	streamPeriod  = 250 * time.Millisecond
	hangRecovery  = 30 * time.Second
)

type Agent struct {
	cfg       config.Config
	store     *Store
	clock     clock.Clock
	proxy     *ipc.Server
	http      *http.Client
	fence     func()
	wake      chan struct{}
	renewWake chan struct{}

	mu          sync.Mutex
	stopped     bool
	retired     bool
	role        string
	holder      string
	lease       clientv3.LeaseID
	pending     *proposal
	incarnation int64
	generation  uint64
	deadline    int64
	lastSend    int64
	renewFailed bool
	attempt     string
	paused      bool
	fencing     int
	frozen      bool

	probedPeer        uint64
	live              bool
	started           bool
	failedSince       int64
	disconnectedSince int64
	healthySince      int64
	cooldown          bool

	lastFrame      ipc.Authority
	lastPublished  int64
	lastPeer       uint64
	publishedPID   int
	publishedUntil int64

	stopMu       sync.Mutex
	withdrawal   withdrawal
	remoteReason string
	transitions  []Transition
	latencies    []float64
}

type Transition struct {
	At          time.Time `json:"at"`
	Role        string    `json:"role"`
	Incarnation int64     `json:"incarnation"`
	Reason      string    `json:"reason"`
}

type Status struct {
	Role               string       `json:"role"`
	Incarnation        int64        `json:"incarnation"`
	Holder             string       `json:"holder"`
	ValidUntil         int64        `json:"valid_until_boottime_ns"`
	ValidUntilMarginMS float64      `json:"valid_until_margin_ms"`
	EligibilityReasons []string     `json:"eligibility_reasons"`
	LastTransitions    []Transition `json:"last_transitions"`
	RenewalLatenciesMS []float64    `json:"renewal_latencies_ms"`
}

func NewAgent(cfg config.Config, store *Store, c clock.Clock, proxy *ipc.Server, fence func()) *Agent {
	transport := &http.Transport{DisableKeepAlives: true}
	return &Agent{
		cfg: cfg, store: store, clock: c, proxy: proxy, fence: fence,
		http: &http.Client{Transport: transport, Timeout: 400 * time.Millisecond,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		wake: make(chan struct{}, 1), renewWake: make(chan struct{}, 1), role: "standby",
		transitions: []Transition{{At: time.Now().UTC(), Role: "standby", Reason: "startup"}},
	}
}

func signal(c chan<- struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}

func (a *Agent) Run(ctx context.Context) {
	var workers sync.WaitGroup
	workers.Go(func() { a.store.Watch(ctx, func() { signal(a.wake) }) })
	workers.Go(func() {
		periodic(ctx, pollInterval, a.proxy.Changes(), a.sampleProxy)
	})
	workers.Go(func() {
		periodic(ctx, a.cfg.Renew, a.renewWake, a.renewLease)
	})
	reads := make(chan authorityRead, 1)
	workers.Go(func() {
		// A slow campaign must not delay the independent authority poll.
		periodic(ctx, pollInterval, a.wake, func(ctx context.Context) {
			sample := a.store.readAuthority(ctx)
			select {
			case <-reads:
			default:
			}
			reads <- sample
		})
	})
	workers.Go(func() {
		for {
			select {
			case <-ctx.Done():
				return
			case sample := <-reads:
				a.reconcile(ctx, sample)
			}
		}
	})

	// The local deadline and IPC heartbeat never wait for etcd or HTTP calls.
	tick := time.NewTicker(checkInterval)
	defer tick.Stop()
	for {
		select {
		case <-tick.C:
			a.publish()
		case <-ctx.Done():
			workers.Wait()
			return
		}
	}
}

func periodic(ctx context.Context, interval time.Duration, wake <-chan struct{}, run func(context.Context)) {
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for ctx.Err() == nil {
		run(ctx)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-wake:
		}
	}
}

func (a *Agent) publish() {
	a.mu.Lock()
	expired := a.expireLocked(a.clock.Now())
	a.publishLocked()
	if expired {
		a.fenceLocked()
	}
	a.mu.Unlock()
}

// Snapshot can be called by the gateway during Fence. Keep publication blocked
// across the callback without holding the state lock in gateway code.
func (a *Agent) fenceLocked() {
	a.fencing++
	a.mu.Unlock()
	a.fence()
	a.mu.Lock()
	a.fencing--
}

func (a *Agent) expireLocked(now int64) bool {
	if a.role != "writer" || (now > 0 && now < a.deadline) {
		return false
	}
	a.deadline = 0
	a.generation++
	a.transitionLocked("fenced", "local_deadline")
	return true
}

func (a *Agent) transitionLocked(role, reason string) {
	previous := a.transitions[len(a.transitions)-1]
	if previous.Role == role && previous.Incarnation == a.incarnation && previous.Reason == reason {
		return
	}
	a.role = role
	slog.Info("authority_transition", "node", a.cfg.Node, "role", role, "incarnation", a.incarnation,
		"previous_role", previous.Role, "previous_incarnation", previous.Incarnation, "reason", reason)
	if len(a.transitions) >= 16 {
		a.transitions = a.transitions[1:]
	}
	a.transitions = append(a.transitions, Transition{time.Now().UTC(), role, a.incarnation, reason})
}

func (a *Agent) liveLocked() bool {
	peer := a.proxy.Peer()
	return a.live && peer.Connected && peer.ID == a.probedPeer
}

func (a *Agent) publishLocked() {
	now := a.clock.Now()
	role, inc, deadline := a.snapshotLocked(now)
	value := ipc.Authority{
		Role: role, Mode: a.cfg.Mode, Incarnation: inc, ValidUntil: deadline,
		Admission: "closed", FreezeReads: a.frozen, HandoverAttempt: a.attempt,
	}
	if role == "writer" {
		if !a.liveLocked() {
			// Remember the drain state for a new session without extending
			// the grant on any unverified peer.
			a.proxy.Publish(value, 0)
			return
		}
		if a.attempt == "" {
			value.Admission = "open"
		}
	}
	peer := a.proxy.Peer()
	// A connected standby also needs fresh frames for the proxy's /ready-k8s.
	heartbeat := role == "writer" || role == "standby"
	if value == a.lastFrame && peer.ID == a.lastPeer &&
		(!heartbeat || now-a.lastPublished < int64(streamPeriod-checkInterval)) {
		return
	}
	a.proxy.Publish(value, a.probedPeer)
	if role == "writer" && peer.Connected && peer.ID == a.probedPeer {
		a.publishedPID = peer.PID
		a.publishedUntil = deadline
	}
	a.lastFrame, a.lastPeer, a.lastPublished = value, peer.ID, now
}

func (a *Agent) snapshotLocked(now int64) (string, int64, int64) {
	if a.role == "writer" {
		if now <= 0 || now >= a.deadline {
			return "fenced", a.incarnation, 0
		}
		return a.role, a.incarnation, a.deadline
	}
	return a.role, a.incarnation, 0
}

func (a *Agent) Snapshot() (string, int64, int64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.snapshotLocked(a.clock.Now())
}

// Revalidate returns the incarnation from one linearizable authority read.
func (a *Agent) Revalidate(ctx context.Context) (int64, error) {
	owner, err := a.store.authority(ctx)
	if err != nil || owner == nil {
		return 0, err
	}
	return owner.CreateRevision, nil
}

func (a *Agent) eligibilityLocked(now int64) []string {
	reasons := []string{}
	if a.retired {
		reasons = append(reasons, "retired")
	} else if a.stopped {
		reasons = append(reasons, "stopping")
	}
	if a.attempt != "" {
		reasons = append(reasons, "handover_in_progress")
	}
	if now <= 0 {
		reasons = append(reasons, "boottime_unavailable")
	}
	if !a.liveLocked() {
		reasons = append(reasons, "proxy_not_live")
	}
	if !a.started {
		reasons = append(reasons, "proxy_not_started")
	}
	if a.cooldown && (a.healthySince == 0 || now-a.healthySince < int64(hangRecovery)) {
		reasons = append(reasons, "proxy_hang_cooldown")
	}
	return reasons
}

func (a *Agent) Status() Status {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.clock.Now()
	role, inc, deadline := a.snapshotLocked(now)
	reasons := a.eligibilityLocked(now)
	if a.remoteReason != "" {
		reasons = append(reasons, a.remoteReason)
	}
	var margin float64
	if deadline > now {
		margin = float64(deadline-now) / float64(time.Millisecond)
	}
	return Status{
		Role: role, Incarnation: inc, Holder: a.holder, ValidUntil: deadline,
		ValidUntilMarginMS: margin, EligibilityReasons: reasons,
		LastTransitions:    append([]Transition{}, a.transitions...),
		RenewalLatenciesMS: append([]float64{}, a.latencies...),
	}
}

func (a *Agent) grant(ctx context.Context) {
	lease, err := a.store.grant(ctx)
	if err != nil {
		return
	}
	a.mu.Lock()
	if a.stopped {
		a.mu.Unlock()
		_ = a.store.revoke(context.WithoutCancel(ctx), lease)
		return
	}
	a.lease = lease
	a.mu.Unlock()
	signal(a.wake)
}

func (a *Agent) renewLease(ctx context.Context) {
	a.mu.Lock()
	lease, inc, generation, stopped := a.lease, a.incarnation, a.generation, a.stopped
	a.mu.Unlock()
	if stopped {
		return
	}
	if lease == 0 {
		a.grant(ctx)
		return
	}
	result := a.store.renew(ctx, lease, a.clock)
	if result.err != nil {
		if ctx.Err() == nil {
			a.mu.Lock()
			if !a.stopped && a.lease == lease && inc != 0 && inc == a.incarnation && !a.renewFailed {
				a.renewFailed = true
				slog.Warn("authority_renew_lost", "node", a.cfg.Node, "incarnation", inc, "error", result.err)
			}
			a.mu.Unlock()
		}
		if errors.Is(result.err, rpctypes.ErrLeaseNotFound) {
			a.loseLease(lease)
		}
		return
	}

	a.mu.Lock()
	if a.lease == lease {
		a.renewFailed = false
		if len(a.latencies) >= 16 {
			a.latencies = a.latencies[1:]
		}
		a.latencies = append(a.latencies, float64(result.latency)/float64(time.Millisecond))
	}
	if inc == 0 || !a.canPublishRenewal(lease, inc, generation, result.sent) {
		a.mu.Unlock()
		return
	}
	expired := a.expireLocked(a.clock.Now())
	if expired {
		a.publishLocked()
		a.fenceLocked()
		a.mu.Unlock()
		return
	}
	if a.role != "writer" {
		// A first publish or recovery after a local fence requires current ownership.
		a.mu.Unlock()
		owner, err := a.store.authority(ctx)
		if err != nil || owner == nil || owner.CreateRevision != inc || owner.Lease != int64(lease) {
			signal(a.wake)
			return
		}
		a.mu.Lock()
		if !a.canPublishRenewal(lease, inc, generation, result.sent) {
			a.mu.Unlock()
			return
		}
	}
	a.lastSend = result.sent
	a.deadline = result.sent + int64(a.cfg.SelfFence)
	a.transitionLocked("writer", "lease_confirmed")
	a.publishLocked()
	a.mu.Unlock()
}

func (a *Agent) canPublishRenewal(lease clientv3.LeaseID, inc int64, generation uint64, sent int64) bool {
	now := a.clock.Now()
	return !a.stopped && a.lease == lease && a.incarnation == inc && a.generation == generation &&
		!a.paused && a.fencing == 0 && a.liveLocked() && sent > a.lastSend && now >= sent && now-sent < int64(a.cfg.SelfFence)
}

func (a *Agent) loseLease(lease clientv3.LeaseID) {
	a.mu.Lock()
	if a.lease != lease {
		a.mu.Unlock()
		return
	}
	held := a.incarnation != 0
	a.lease, a.pending = 0, nil
	if held {
		a.clearEpochLocked("lease_lost")
		a.fenceLocked()
	}
	a.mu.Unlock()
	signal(a.renewWake)
	signal(a.wake)
}

func (a *Agent) clearEpochLocked(reason string) {
	a.incarnation, a.deadline, a.lastSend, a.publishedUntil = 0, 0, 0, 0
	a.publishedPID = 0
	a.paused, a.renewFailed = false, false
	a.generation++
	a.transitionLocked("fenced", reason)
	a.publishLocked()
}

func (a *Agent) probe(ctx context.Context, url string) (bool, bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return false, false
	}
	res, err := a.http.Do(req)
	if err != nil {
		return false, errors.Is(err, syscall.ECONNREFUSED)
	}
	_ = res.Body.Close()
	return res.StatusCode == http.StatusOK, false
}

func (a *Agent) sampleProxy(ctx context.Context) {
	peer := a.proxy.Peer()
	startupCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	startup := make(chan bool, 1)
	go func() {
		ok, _ := a.probe(startupCtx, a.cfg.Proxy.StartupzURL)
		startup <- ok
	}()
	responsive, refused := a.probe(ctx, a.cfg.Proxy.LivezURL)
	missing := proxyPIDGone(peer.PID)
	started := false
	if responsive {
		started = <-startup
	}
	// A response sampled against a different IPC generation cannot arm this peer.
	if ctx.Err() != nil || peer != a.proxy.Peer() {
		return
	}
	a.applyProbe(ctx, peer, responsive, responsive && peer.Connected && !missing, started, refused && !peer.Connected && missing)
}

func (a *Agent) applyProbe(ctx context.Context, peer ipc.Peer, responsive, live, started, gone bool) {
	now := a.clock.Now()
	a.mu.Lock()
	if a.stopped || peer != a.proxy.Peer() {
		a.mu.Unlock()
		return
	}
	changed := a.live != live || a.started != started || a.probedPeer != peer.ID
	if peer.Connected || a.incarnation == 0 {
		a.disconnectedSince = 0
	} else if a.disconnectedSince == 0 || a.probedPeer != peer.ID {
		a.disconnectedSince = now
	}
	if a.probedPeer != peer.ID {
		a.healthySince = 0
	}
	a.probedPeer, a.live, a.started = peer.ID, live, started
	if responsive {
		a.failedSince = 0
	} else if a.failedSince == 0 {
		a.failedSince = now
	}
	if live {
		if a.healthySince == 0 {
			a.healthySince = now
		}
		if a.cooldown && now-a.healthySince >= int64(hangRecovery) {
			a.cooldown = false
			changed = true
		}
	} else {
		a.healthySince = 0
	}
	threshold := int64(a.cfg.Proxy.HangThreshold)
	hung := !responsive && a.failedSince > 0 && now-a.failedSince >= threshold
	ipcHung := a.disconnectedSince > 0 && now-a.disconnectedSince >= threshold
	var revoke clientv3.LeaseID
	if a.incarnation != 0 && (gone || hung || ipcHung) {
		revoke = a.lease
		a.lease, a.pending = 0, nil
		reason := "proxy_gone"
		if !gone {
			a.cooldown = true
			reason = "proxy_hung"
			if ipcHung && !hung {
				reason = "proxy_ipc_hung"
			}
		}
		a.clearEpochLocked(reason)
		a.fenceLocked()
	}
	a.publishLocked()
	a.mu.Unlock()
	if revoke != 0 {
		_ = a.store.revoke(context.WithoutCancel(ctx), revoke)
		signal(a.renewWake)
		signal(a.wake)
		return
	}
	if changed {
		signal(a.wake)
		if live {
			signal(a.renewWake)
		}
	}
}

func (a *Agent) reconcile(ctx context.Context, sample authorityRead) {
	if sample.err != nil {
		a.setRemoteReason("etcd_unavailable")
		return
	}
	owner := sample.owner
	var holder string
	if owner != nil {
		info, errDecode := decode[Holder](owner)
		if errDecode != nil {
			a.setRemoteReason("authority_unreadable")
			return
		}
		holder = info.Value.Node
	}
	a.mu.Lock()
	if a.stopped || sample.revision < a.incarnation {
		// The poll can finish before the local acquisition transaction does.
		a.mu.Unlock()
		return
	}
	a.holder = holder
	lease, inc, pending := a.lease, a.incarnation, a.pending
	lost := inc != 0 && (owner == nil || owner.CreateRevision != inc || owner.Lease != int64(lease))
	if lost {
		a.clearEpochLocked("authority_changed")
		a.fenceLocked()
	}
	if owner != nil && a.incarnation == 0 && pending == nil && !a.stopped && a.liveLocked() && holder != a.cfg.Node {
		a.transitionLocked("standby", "another_holder")
		a.publishLocked()
	}
	a.mu.Unlock()
	if pending != nil {
		a.resolveAcquire(ctx, *pending)
		return
	}
	if owner != nil && !lost && inc != 0 {
		a.setRemoteReason("")
		return
	}
	state, err := a.store.campaign(ctx)
	if err != nil {
		a.setRemoteReason("campaign_state_unavailable")
		return
	}
	reason := a.store.campaignExclusion(state)
	a.setRemoteReason(reason)
	if owner != nil || reason != "" || lease == 0 {
		return
	}
	a.mu.Lock()
	if a.lease != lease || len(a.eligibilityLocked(a.clock.Now())) != 0 {
		a.mu.Unlock()
		return
	}
	candidate := a.store.propose(lease, state)
	a.pending = &candidate
	a.mu.Unlock()

	rev, err := a.store.acquire(ctx, state, candidate)
	if err != nil {
		a.resolveAcquire(ctx, candidate)
		return
	}
	a.finishAcquire(lease, rev)
}

func (a *Agent) setRemoteReason(reason string) {
	a.mu.Lock()
	a.remoteReason = reason
	a.mu.Unlock()
}

func (a *Agent) resolveAcquire(ctx context.Context, candidate proposal) {
	owner, err := a.store.confirm(ctx, candidate)
	if err != nil {
		return
	}
	if owner != nil {
		a.finishAcquire(candidate.lease, owner.CreateRevision)
		return
	}
	// Retire an uncertain lease before issuing another proposal. A delayed
	// transaction can no longer leave us renewing an unrecognized authority.
	a.loseLease(candidate.lease)
	_ = a.store.revoke(context.WithoutCancel(ctx), candidate.lease)
}

func (a *Agent) finishAcquire(lease clientv3.LeaseID, rev int64) {
	a.mu.Lock()
	if a.lease != lease || a.stopped {
		a.mu.Unlock()
		return
	}
	a.pending = nil
	if rev == 0 {
		a.mu.Unlock()
		return
	}
	a.incarnation, a.holder, a.remoteReason = rev, a.cfg.Node, ""
	a.generation++
	a.transitionLocked("fenced", "authority_acquired")
	a.publishLocked()
	a.mu.Unlock()
	signal(a.renewWake)
}
