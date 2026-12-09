package authority

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"syscall"
	"time"

	"go.etcd.io/etcd/api/v3/mvccpb"

	"github.com/router-for-me/CLIProxyAPI/v8/ha/internal/clock"
	"github.com/router-for-me/CLIProxyAPI/v8/ha/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/ha/internal/ipc"
)

const (
	pollInterval  = 500 * time.Millisecond
	checkInterval = 25 * time.Millisecond
	streamPeriod  = 250 * time.Millisecond
	hangRecovery  = 30 * time.Second
	// observeGap is the longest normal pause between successful authority
	// reads. After a longer one, a standby leaves the incumbent at least
	// observeGap to heartbeat before it takes over.
	observeGap = 2 * pollInterval
)

var errBoottime = errors.New("boottime unavailable")

type Agent struct {
	cfg      config.Config
	store    *Store
	clock    clock.Clock
	proxy    *ipc.Server
	http     *http.Client
	fence    func()
	wake     chan struct{}
	beatWake chan struct{}
	// discipline reads the kernel clock discipline; tests replace it.
	discipline func() (clock.Discipline, error)
	// releases tracks owed releases still being written.
	releases sync.WaitGroup

	mu          sync.Mutex
	stopped     bool
	retired     bool
	role        string
	holder      string
	pending     *proposal
	incarnation int64
	generation  uint64
	deadline    int64
	lastSend    int64
	beatFailed  bool
	attempt     string
	paused      bool
	fencing     int
	frozen      bool
	observed    observation
	takeover    *time.Timer
	clockReason string
	// clockSince is the boottime of the first clock discipline sample after
	// the last failed one, or 0 while the last sample failed. A takeover wait
	// counts only from here, so every sample during it passed.
	clockSince int64
	// owed is a release still due for an incarnation that a proxy failure
	// cleared. It is written once the proxy's last deadline plus FenceSlack
	// has passed.
	owed withdrawal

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

// observation is the standby's view of the current authority. since is the
// first local boottime at which this node read the pair (auth, beat), and
// wait is how long that pair must stay unchanged before a takeover.
type observation struct {
	auth, beat int64
	released   bool
	// untimed is set when the heartbeat carries no valid timing fields, so
	// no wait can prove its writer fenced; only a release or a newer valid
	// heartbeat frees it.
	untimed  bool
	since    int64
	wait     time.Duration
	read     int64
	revision int64
}

type Transition struct {
	At          time.Time `json:"at"`
	Role        string    `json:"role"`
	Incarnation int64     `json:"incarnation"`
	Reason      string    `json:"reason"`
}

type Status struct {
	Role                 string       `json:"role"`
	Incarnation          int64        `json:"incarnation"`
	Holder               string       `json:"holder"`
	ValidUntil           int64        `json:"valid_until_boottime_ns"`
	ValidUntilMarginMS   float64      `json:"valid_until_margin_ms"`
	EligibilityReasons   []string     `json:"eligibility_reasons"`
	LastTransitions      []Transition `json:"last_transitions"`
	HeartbeatLatenciesMS []float64    `json:"heartbeat_latencies_ms"`
}

func NewAgent(cfg config.Config, store *Store, c clock.Clock, proxy *ipc.Server, fence func()) *Agent {
	transport := &http.Transport{DisableKeepAlives: true}
	return &Agent{
		cfg: cfg, store: store, clock: c, proxy: proxy, fence: fence, discipline: clock.ReadDiscipline,
		http: &http.Client{Transport: transport, Timeout: 400 * time.Millisecond,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		wake: make(chan struct{}, 1), beatWake: make(chan struct{}, 1), role: "standby",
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
	workers.Go(func() { a.heartbeatLoop(ctx) })
	reads := make(chan authorityRead, 1)
	workers.Go(func() {
		// A slow campaign must not delay the independent authority poll.
		periodic(ctx, pollInterval, a.wake, func(ctx context.Context) {
			sample := a.store.readAuthority(ctx)
			sample.at = a.clock.Now()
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
	defer a.stopTakeoverTimer()

	// The local deadline and IPC heartbeat never wait for etcd or HTTP calls.
	tick := time.NewTicker(checkInterval)
	defer tick.Stop()
	for {
		select {
		case <-tick.C:
			a.publish()
		case <-ctx.Done():
			workers.Wait()
			a.releases.Wait()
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
	// Every tick samples the clock discipline. A failed sample ends a writer's
	// deadline at once and restarts a standby's takeover wait.
	expired := a.expireLocked(a.clock.Now(), a.clockRateLocked())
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

// expireLocked ends a writer's deadline once it has passed, or at once when
// clockReason reports a failed clock rate check. It reports whether it did.
func (a *Agent) expireLocked(now int64, clockReason string) bool {
	if a.role != "writer" {
		return false
	}
	reason := clockReason
	if now <= 0 || now >= a.deadline {
		reason = "local_deadline"
	}
	if reason == "" {
		return false
	}
	a.deadline = 0
	a.generation++
	a.transitionLocked("fenced", reason)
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
	return owner.ModRevision, nil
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
	if reason := a.clockRateLocked(); reason != "" {
		reasons = append(reasons, reason)
	}
	return reasons
}

// clockRateLocked reads the kernel clock discipline and returns why the local
// clock rate could exceed max_clock_rate_ppm, or "". The proof needs that bound
// on both nodes, so while it fails this node does not campaign, a writer ends
// its deadline, and a standby's takeover wait restarts (see clockSince). Only
// changes are logged.
func (a *Agent) clockRateLocked() string {
	d, err := a.discipline()
	reason, bound := "", 0.0
	if err != nil {
		reason = "clock_rate_unavailable"
	} else if bound = d.RateBound()*1e6 + config.OscillatorPPM; bound > float64(a.cfg.MaxClockRatePPM) {
		reason = "clock_rate_unbounded"
	}
	// Taken after the read, so a passing sample never starts a wait early.
	if now := a.clock.Now(); reason != "" {
		a.clockSince = 0
	} else if a.clockSince == 0 && now > 0 {
		a.clockSince = now
	}
	if reason != a.clockReason {
		fields := []any{"node", a.cfg.Node, "reason", reason, "bound_ppm", bound, "limit_ppm", a.cfg.MaxClockRatePPM,
			"tick", d.Tick, "freq_ppm", float64(d.Freq) / 65536, "offset", d.Offset, "status", d.Status,
			"constant", d.Constant, "pending_us", d.Pending}
		if reason == "" {
			slog.Info("clock_rate_restored", fields...)
		} else {
			slog.Warn("clock_rate_exceeded", append(fields, "error", err)...)
		}
		a.clockReason = reason
	}
	return reason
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
		LastTransitions:      append([]Transition{}, a.transitions...),
		HeartbeatLatenciesMS: append([]float64{}, a.latencies...),
	}
}

// heartbeatLoop runs one heartbeat at a time, through runHeartbeats. A beatWake
// starts the next heartbeat at once.
func (a *Agent) heartbeatLoop(ctx context.Context) {
	runHeartbeats(ctx, a.cfg, a.beat, func(ctx context.Context, d time.Duration) bool {
		timer := time.NewTimer(d)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return false
		case <-timer.C:
		case <-a.beatWake:
		}
		return true
	}, time.Now)
}

// runHeartbeats starts the next heartbeat Heartbeat after the previous one
// started if that one was decided, at once if it took longer, or Retry after
// it ended if it failed or its outcome is unknown. A heartbeat never overlaps
// the previous one, so Heartbeat + CallTimeout bounds the gap between sends.
func runHeartbeats(ctx context.Context, cfg config.Config, beat func(context.Context) bool,
	wait func(context.Context, time.Duration) bool, now func() time.Time) {
	for ctx.Err() == nil {
		started := now()
		next := cfg.Retry
		if beat(ctx) {
			next = cfg.Heartbeat - now().Sub(started)
		}
		if !wait(ctx, next) {
			return
		}
	}
}

// beat writes one heartbeat for the current incarnation. Only a confirmed
// write extends the deadline, from the boottime taken before the request.
// It reports false when the write failed, its outcome is unknown, or the
// clock rate check refused it.
func (a *Agent) beat(ctx context.Context) bool {
	a.mu.Lock()
	inc, generation, stopped := a.incarnation, a.generation, a.stopped
	if stopped || inc == 0 {
		a.mu.Unlock()
		return true
	}
	if reason := a.clockRateLocked(); reason != "" {
		// Without the rate bound the standby's wait proves nothing, so end the
		// deadline at once, as the local deadline does, and send no heartbeat.
		// The standby takes over after W unless the bound holds again first.
		if a.expireLocked(a.clock.Now(), reason) {
			a.publishLocked()
			a.fenceLocked()
		}
		a.mu.Unlock()
		return false
	}
	a.mu.Unlock()
	sent := a.clock.Now()
	ok, err := false, errBoottime
	if sent > 0 {
		ok, err = a.store.heartbeat(ctx, inc)
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	current := !a.stopped && inc == a.incarnation
	if err != nil {
		if ctx.Err() == nil && current && !a.beatFailed {
			a.beatFailed = true
			slog.Warn("authority_heartbeat_failed", "node", a.cfg.Node, "incarnation", inc, "error", err)
		}
		return false
	}
	if !ok {
		// The authority key changed, so this incarnation is lost for good.
		if current {
			a.clearEpochLocked("heartbeat_rejected")
			a.fenceLocked()
			signal(a.wake)
		}
		return true
	}
	if current {
		a.beatFailed = false
		if len(a.latencies) >= 16 {
			a.latencies = a.latencies[1:]
		}
		a.latencies = append(a.latencies, float64(a.clock.Now()-sent)/float64(time.Millisecond))
	}
	if !a.canPublishHeartbeatLocked(inc, generation, sent) {
		return true
	}
	if a.expireLocked(a.clock.Now(), "") {
		a.publishLocked()
		a.fenceLocked()
		return true
	}
	a.lastSend = sent
	a.deadline = sent + int64(a.cfg.SelfFence)
	a.transitionLocked("writer", "heartbeat_confirmed")
	a.publishLocked()
	return true
}

func (a *Agent) canPublishHeartbeatLocked(inc int64, generation uint64, sent int64) bool {
	now := a.clock.Now()
	return !a.stopped && a.incarnation == inc && a.generation == generation &&
		!a.paused && a.fencing == 0 && a.liveLocked() && sent > a.lastSend && now >= sent && now-sent < int64(a.cfg.SelfFence)
}

// releaseFenced tells the standby that incarnation is fenced. Call it only
// after the fence is confirmed. It retries at the Retry cadence until the
// release applies, authority has moved on, or ctx ends. The release has its
// own key, so a heartbeat that commits late cannot overwrite it.
func (a *Agent) releaseFenced(ctx context.Context, incarnation int64) error {
	failed := false
	for {
		applied, err := a.store.release(ctx, incarnation)
		if err == nil {
			slog.Info("authority_released", "node", a.cfg.Node, "incarnation", incarnation, "applied", applied)
			return nil
		}
		if !failed {
			failed = true
			slog.Error("authority_release_failed", "node", a.cfg.Node, "incarnation", incarnation, "error", err)
		}
		timer := time.NewTimer(a.cfg.Retry)
		select {
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf("release incarnation %d: %w", incarnation, errors.Join(err, ctx.Err()))
		case <-timer.C:
		}
	}
}

// releaseOwed writes the release that a proxy failure left owed, once the
// proxy's gates have closed (see waitForProxy).
func (a *Agent) releaseOwed(ctx context.Context, owed withdrawal) {
	if a.waitForProxy(ctx, owed) != nil || a.releaseFenced(ctx, owed.incarnation) != nil {
		return // Shutdown takes over the owed release.
	}
	a.mu.Lock()
	if a.owed.incarnation == owed.incarnation {
		a.owed = withdrawal{}
	}
	a.mu.Unlock()
	signal(a.wake)
}

func (a *Agent) clearEpochLocked(reason string) {
	a.incarnation, a.deadline, a.lastSend, a.publishedUntil = 0, 0, 0, 0
	a.publishedPID = 0
	a.paused, a.beatFailed = false, false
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
	var owed withdrawal
	if a.incarnation != 0 && (gone || hung || ipcHung) {
		// A hung proxy fences itself at the last deadline it received, so the
		// release waits for that deadline. A gone proxy has no gates left.
		owed = withdrawal{incarnation: a.incarnation, pid: a.publishedPID, deadline: a.publishedUntil}
		if gone {
			owed.deadline = 0
		}
		a.owed = owed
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
	if owed.incarnation != 0 {
		a.releases.Go(func() { a.releaseOwed(ctx, owed) })
		signal(a.wake)
		return
	}
	if changed {
		signal(a.wake)
		if live {
			signal(a.beatWake)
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
	if a.stopped || sample.revision < a.incarnation || sample.revision < a.observed.revision {
		// The poll can finish before the local acquisition transaction does.
		a.mu.Unlock()
		return
	}
	a.observeLocked(sample)
	a.holder = holder
	inc, pending := a.incarnation, a.pending
	lost := inc != 0 && (owner == nil || owner.ModRevision != inc)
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
		a.resolveAcquire(ctx, pending)
		return
	}
	if owner != nil && !lost && inc != 0 {
		a.stopTakeoverTimer()
		a.setRemoteReason("")
		return
	}
	if owner != nil && owner.Lease != 0 {
		// An older build holds authority with an etcd lease. Its keepalives
		// extend its grant out of this node's sight and its checks ignore a
		// rewrite, so no wait proves it fenced; only the key's deletion does.
		a.stopTakeoverTimer()
		a.setRemoteReason("lease_holder")
		return
	}
	state, err := a.store.campaign(ctx)
	if err != nil {
		a.setRemoteReason("campaign_state_unavailable")
		return
	}
	reason := a.store.campaignExclusion(state)
	a.setRemoteReason(reason)
	if reason != "" {
		return
	}
	a.mu.Lock()
	now := a.clock.Now()
	from, beat, ready := a.takeoverLocked(owner, state, now)
	if !ready || a.stopped || a.incarnation != 0 || a.pending != nil || len(a.eligibilityLocked(now)) != 0 {
		a.mu.Unlock()
		return
	}
	candidate := a.store.propose(state, from, beat)
	a.pending = &candidate
	waited, wasReleased, wait := time.Duration(now-a.observed.since), a.observed.released, a.observed.wait
	a.mu.Unlock()

	rev, err := a.store.acquire(ctx, state, candidate)
	if err != nil {
		a.resolveAcquire(ctx, &candidate)
		return
	}
	if rev != 0 && (from != 0 || beat != 0) {
		slog.Info("authority_takeover", "node", a.cfg.Node, "incarnation", rev, "from_incarnation", from,
			"from_heartbeat", beat, "released", wasReleased, "handover", state.attempt.Value.State == "committed",
			"observed_ms", waited.Milliseconds(), "wait_ms", wait.Milliseconds())
	}
	a.finishAcquire(&candidate, rev)
}

// observeLocked records when this node first read the current authority and
// heartbeat revisions. A newer heartbeat or authority restarts the wait.
func (a *Agent) observeLocked(sample authorityRead) {
	// Every poll also samples the clock discipline (see clockSince).
	a.clockRateLocked()
	o := &a.observed
	if sample.at <= 0 {
		*o = observation{revision: sample.revision}
		return
	}
	var auth, beat int64
	if sample.owner != nil {
		auth = sample.owner.ModRevision
	}
	if sample.beat != nil {
		beat = sample.beat.ModRevision
	}
	switch {
	case o.since == 0 || auth != o.auth || beat != o.beat:
		wait, err := a.takeoverWait(sample.beat)
		if err != nil && !o.untimed {
			// Logged once per run of invalid heartbeats.
			slog.Warn("authority_heartbeat_invalid", "node", a.cfg.Node, "authority", auth, "heartbeat", beat,
				"error", err)
		}
		o.auth, o.beat, o.since, o.wait, o.untimed = auth, beat, sample.at, wait, err != nil
	case sample.at-o.read > int64(observeGap):
		// This node could not read etcd for a while, for example during an
		// election or a quorum loss. Keep the wait from the last heartbeat it
		// saw, so an election overlaps the wait, but give a live incumbent at
		// least observeGap to heartbeat again. This can only delay a takeover.
		// read is when the previous reply arrived, so the gap also counts the
		// time this read spent in flight.
		o.since = max(o.since, sample.at-int64(o.wait)+int64(observeGap))
	}
	// A release does not change the pair, so check it on every read.
	o.released = sample.releasedIncarnation() != 0
	o.read, o.revision = sample.at, sample.revision
}

// takeoverWait is how long the heartbeat kv must stay unchanged before this
// node may take over. The writer's D and clock rate bound come from its
// heartbeat, so a writer with a longer D than this node's own still gets
// MinTakeoverWait for its D. The result is never below this node's
// TakeoverWait. Without a heartbeat the writer holds no deadline yet, so this
// node's own values apply. A heartbeat that cannot be decoded, or whose
// self_fence_ns or max_clock_rate_ppm is missing or outside the range the
// config accepts, returns an error: no wait is then known to be safe.
func (a *Agent) takeoverWait(kv *mvccpb.KeyValue) (time.Duration, error) {
	fence, ppm := a.cfg.SelfFence, a.cfg.MaxClockRatePPM
	if kv != nil {
		beat, err := decode[Beat](kv)
		if err != nil {
			return 0, err
		}
		if beat.Value.SelfFence <= 0 || beat.Value.SelfFence > int64(time.Hour) {
			return 0, fmt.Errorf("heartbeat self_fence_ns %d is missing or out of range", beat.Value.SelfFence)
		}
		if beat.Value.ClockRatePPM <= config.OscillatorPPM || beat.Value.ClockRatePPM > config.MaxClockRatePPM {
			return 0, fmt.Errorf("heartbeat max_clock_rate_ppm %d is missing or out of range", beat.Value.ClockRatePPM)
		}
		fence, ppm = time.Duration(beat.Value.SelfFence), max(ppm, beat.Value.ClockRatePPM)
	}
	return max(a.cfg.TakeoverWait, config.MinTakeoverWait(fence, float64(ppm)/1e6)), nil
}

// takeoverLocked reports whether this node may acquire now, and which
// authority and heartbeat revisions the acquisition must compare. An
// incarnation is free once its release is visible, or after its wait without a
// newer heartbeat. An absent key is free at once when no heartbeat is left,
// its incarnation was released, or a committed handover names this node.
// Otherwise someone deleted a live writer's key, and the same wait applies.
// The wait counts only time over which every clock sample passed, and a
// heartbeat without valid timing fields gets no timed takeover at all.
// Lease-backed keys never reach here (see reconcile).
func (a *Agent) takeoverLocked(owner *mvccpb.KeyValue, state campaignState, now int64) (int64, int64, bool) {
	a.stopTakeoverTimerLocked()
	var auth int64
	if owner != nil {
		auth = owner.ModRevision
	}
	o := a.observed
	if owner != nil && owner.Lease != 0 || o.since <= 0 || o.auth != auth || now <= 0 {
		return 0, 0, false
	}
	directed := owner == nil && state.attempt.Value.State == "committed" && state.attempt.Value.To == a.cfg.Node
	if o.released || directed || owner == nil && o.beat == 0 {
		return o.auth, o.beat, true
	}
	if o.untimed || a.clockSince <= 0 {
		return 0, 0, false
	}
	wait := int64(o.wait) - (now - max(o.since, a.clockSince))
	if wait <= 0 {
		return o.auth, o.beat, true
	}
	a.takeover = time.AfterFunc(time.Duration(wait), func() { signal(a.wake) })
	return 0, 0, false
}

func (a *Agent) stopTakeoverTimerLocked() {
	if a.takeover != nil {
		a.takeover.Stop()
		a.takeover = nil
	}
}

func (a *Agent) stopTakeoverTimer() {
	a.mu.Lock()
	a.stopTakeoverTimerLocked()
	a.mu.Unlock()
}

func (a *Agent) setRemoteReason(reason string) {
	a.mu.Lock()
	a.remoteReason = reason
	a.mu.Unlock()
}

// resolveAcquire settles an acquisition whose reply was lost. It keeps the
// proposal pending until etcd answers, so no second proposal can race it.
func (a *Agent) resolveAcquire(ctx context.Context, candidate *proposal) {
	rev, err := a.store.settle(ctx, *candidate)
	if err != nil {
		return
	}
	a.finishAcquire(candidate, rev)
}

func (a *Agent) finishAcquire(candidate *proposal, rev int64) {
	a.mu.Lock()
	if a.pending != candidate || a.stopped {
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
	a.stopTakeoverTimerLocked()
	a.transitionLocked("fenced", "authority_acquired")
	a.publishLocked()
	a.mu.Unlock()
	signal(a.beatWake)
}
