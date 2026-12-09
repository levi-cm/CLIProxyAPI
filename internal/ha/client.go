// Package ha is the proxy side of the two-site failover: it follows the
// authority stream published by cliproxy-ha-agent over a Unix socket and
// exposes the gate state used by Gate H (admission), Gate R (refresh) and the
// probes. HA mode is enabled only when CLIPROXY_HA_SOCKET is set; without it
// no client exists and nothing in this package changes proxy behaviour.
package ha

import (
	"context"
	"errors"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	log "github.com/sirupsen/logrus"
)

// Environment variables that enable and configure HA mode.
const (
	EnvSocket = "CLIPROXY_HA_SOCKET"
	EnvMode   = "CLIPROXY_HA_MODE"
)

// Roles published by the agent.
const (
	RoleWriter  = "writer"
	RoleStandby = "standby"
	RoleFenced  = "fenced"
)

// Readiness states reported by /readyz.
const (
	StateServing  = "serving"
	StateDraining = "draining"
	StateFenced   = "fenced"
	StateStarting = "starting"
	StateStandby  = "standby"
)

// NotAdmittedHeader marks a response for a request that never reached a provider.
const NotAdmittedHeader = "X-CLIProxy-Not-Admitted"

// MinRefreshMargin is the minimum remaining authority required to start a credential refresh.
const MinRefreshMargin = 2 * time.Second

// NotWriterRetryDelay is how long the auto-refresh loop waits before retrying a
// refresh that Gate R refused because this node is not the writer.
const NotWriterRetryDelay = 5 * time.Second

// Mode selects whether gates block (enforce) or only log (observe).
type Mode string

// Supported modes.
const (
	ModeEnforce Mode = "enforce"
	ModeObserve Mode = "observe"
)

// Errors returned by the gates.
var (
	ErrNotWriter       = errors.New("ha: not writer")
	ErrAdmissionClosed = errors.New("ha: admission closed")
)

// Authority is the latest authority message received from the agent.
type Authority struct {
	Seq                  int64  `json:"seq"`
	Role                 string `json:"role"`
	Mode                 string `json:"mode"`
	Incarnation          int64  `json:"incarnation"`
	ValidUntilBoottimeNs int64  `json:"valid_until_boottime_ns"`
	Admission            string `json:"admission"`
	FreezeReads          bool   `json:"freeze_reads"`
	HandoverAttempt      string `json:"handover_attempt"`
	// GatewayProto is the agent's egress gateway protocol; see GatewayProto.
	// Agents before it send none.
	GatewayProto int `json:"gateway_proto"`
}

// Options configure a Client.
type Options struct {
	// SocketPath is the agent's Unix socket.
	SocketPath string
	// Mode defaults to enforce.
	Mode Mode
	// Version is reported in hello.
	Version string
	// PID is reported in hello; defaults to os.Getpid().
	PID int
	// Clock defaults to SystemClock().
	Clock Clock
	// EgressGateway is the egress gateway's host:port; defaults to DefaultEgressGateway.
	EgressGateway string
}

// OptionsFromEnv builds Options from CLIPROXY_HA_SOCKET, CLIPROXY_HA_MODE and
// CLIPROXY_HA_EGRESS_GATEWAY.
// It reports false when HA mode is off (socket unset or blank).
func OptionsFromEnv(getenv func(string) string) (Options, bool) {
	if getenv == nil {
		getenv = os.Getenv
	}
	socket := strings.TrimSpace(getenv(EnvSocket))
	if socket == "" {
		return Options{}, false
	}
	return Options{SocketPath: socket, Mode: ParseMode(getenv(EnvMode)), EgressGateway: strings.TrimSpace(getenv(EnvEgressGateway))}, true
}

// ParseMode maps CLIPROXY_HA_MODE to a Mode; anything but "observe" is enforce.
func ParseMode(raw string) Mode {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", string(ModeEnforce):
		return ModeEnforce
	case string(ModeObserve):
		return ModeObserve
	default:
		log.WithField("value", raw).Warn("ha: unknown CLIPROXY_HA_MODE, using enforce")
		return ModeEnforce
	}
}

// Client holds the proxy's view of authority and the admitted-work registry.
type Client struct {
	socketPath    string
	mode          Mode
	version       string
	pid           int
	clock         Clock
	egressGateway string // gatewayKey form; "" when invalid
	gatewayProto  atomic.Int64

	started    atomic.Bool
	admitted   atomic.Int64
	dispatched atomic.Int64
	background atomic.Int64
	fences     atomic.Int64

	mu                 sync.Mutex
	auth               Authority
	connected          bool
	sessionFresh       bool
	lastFrameBoottime  int64
	cmdAdmissionClosed bool
	cmdFreezeReads     bool
	backgroundPaused   bool
	wasWriter          bool
	fencePending       bool
	terminating        bool
	runCtx             context.Context
	modeMismatchLogged bool
	timer              Timer
	timerDeadline      int64
	nextID             uint64
	requests           map[uint64]*Admission
	conns              map[uint64]*hijackedConn

	writeMu sync.Mutex
	ipcConn net.Conn

	observeLogAt atomic.Int64
}

// New creates a client. Call Run to connect to the agent.
func New(opts Options) *Client {
	mode := opts.Mode
	if mode != ModeObserve {
		mode = ModeEnforce
	}
	clock := opts.Clock
	if clock == nil {
		clock = SystemClock()
	}
	pid := opts.PID
	if pid == 0 {
		pid = os.Getpid()
	}
	gateway := opts.EgressGateway
	if gateway == "" {
		gateway = DefaultEgressGateway
	}
	c := &Client{
		socketPath:    opts.SocketPath,
		mode:          mode,
		version:       opts.Version,
		pid:           pid,
		clock:         clock,
		egressGateway: gatewayKey(gateway),
		requests:      make(map[uint64]*Admission),
		conns:         make(map[uint64]*hijackedConn),
	}
	if c.egressGateway == "" {
		log.WithField("component", "ha").Errorf("ha: %s is not a host:port; no egress refusal is recognised and refusals count against credentials", EnvEgressGateway)
	}
	c.gatewayProto.Store(-1) // until the first authority frame
	return c
}

// Mode returns the configured gate mode.
func (c *Client) Mode() Mode { return c.mode }

// Observe reports whether gates only log.
func (c *Client) Observe() bool { return c.mode == ModeObserve }

// MarkStarted records that Run reached its main select (/startupz turns 200).
func (c *Client) MarkStarted() {
	if c.started.CompareAndSwap(false, true) {
		log.Info("ha: proxy startup complete")
	}
}

// Started reports whether MarkStarted was called.
func (c *Client) Started() bool { return c.started.Load() }

// Snapshot returns the latest authority as received (local fence applied).
func (c *Client) Snapshot() Authority {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.auth
}

// Connected reports whether the IPC connection to the agent is up.
func (c *Client) Connected() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.connected
}

// Writer reports role=="writer" and boottime now < valid_until.
func (c *Client) Writer() bool {
	c.mu.Lock()
	writer := c.evaluateLocked(c.clock.NowBoottimeNs())
	c.mu.Unlock()
	return writer
}

// AdmissionOpen reports whether new requests may be admitted (writer and admission open).
func (c *Client) AdmissionOpen() bool {
	c.mu.Lock()
	writer := c.evaluateLocked(c.clock.NowBoottimeNs())
	open := writer && c.admissionOpenLocked()
	c.mu.Unlock()
	return open
}

// MayRefresh reports writer with at least MinRefreshMargin of authority left.
func (c *Client) MayRefresh() bool {
	_, ok := c.refreshGrant()
	return ok
}

// FreezeReads reports whether the agent asked to freeze reads.
func (c *Client) FreezeReads() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cmdFreezeReads || c.auth.FreezeReads
}

// BackgroundPaused reports whether the agent paused background work.
func (c *Client) BackgroundPaused() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.backgroundPaused
}

// ReadyState returns the /readyz state and incarnation.
func (c *Client) ReadyState() (string, int64) {
	c.mu.Lock()
	now := c.clock.NowBoottimeNs()
	writer := c.evaluateLocked(now)
	incarnation := c.auth.Incarnation
	state := StateFenced
	switch {
	case c.terminatingLocked():
		state = StateFenced
	case !c.started.Load():
		state = StateStarting
	case c.mode == ModeObserve:
		// Observe mode: plain serving readiness without an agent dependency.
		state = StateServing
	case writer && c.admissionOpenLocked():
		state = StateServing
	case writer:
		state = StateDraining
	// Standby needs a fresh frame on this session. A disconnected writer
	// retains its existing deadline because self-fence D is shorter than lease TTL.
	case c.auth.Role == RoleStandby && c.connected && !c.sessionFresh && c.lastFrameBoottime > 0 && now >= c.lastFrameBoottime && now-c.lastFrameBoottime < int64(time.Second):
		state = StateStandby
	}
	c.mu.Unlock()
	return state, incarnation
}

// RefreshGrant binds a queued refresh to the client and uninterrupted grant
// that admitted it. A late renewal may reuse the incarnation after a fence.
type RefreshGrant struct {
	client      *Client
	incarnation int64
	fences      int64
}

func (c *Client) refreshGrant() (RefreshGrant, bool) {
	if c == nil {
		return RefreshGrant{}, true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.clock.NowBoottimeNs()
	ok := c.evaluateLocked(now) && c.auth.ValidUntilBoottimeNs-now >= int64(MinRefreshMargin)
	return RefreshGrant{c, c.auth.Incarnation, c.fences.Load()}, ok
}

func (c *Client) refreshRefusal() error {
	if c != nil && c.Observe() {
		c.mu.Lock()
		terminating := c.terminatingLocked()
		c.mu.Unlock()
		if terminating {
			return ErrNotWriter
		}
		c.ObserveLog("ha observe: would refuse credential refresh")
		return nil
	}
	return ErrNotWriter
}

// BeginRefresh checks Gate R and captures the grant before waiting for a credential.
func BeginRefresh() (RefreshGrant, error) {
	grant, ok := Default().refreshGrant()
	if !ok {
		return grant, grant.client.refreshRefusal()
	}
	return grant, nil
}

// Recheck validates Gate R after serialization and immediately before the issuer call.
func (g RefreshGrant) Recheck() error {
	current, ok := Default().refreshGrant()
	if current != g || !ok {
		return current.client.refreshRefusal()
	}
	return nil
}

func (c *Client) RefreshGate() error {
	if !c.MayRefresh() {
		return c.refreshRefusal()
	}
	return nil
}

// Counters returns the drain counters.
func (c *Client) Counters() (admitted, dispatched, background int64) {
	return c.admitted.Load(), c.dispatched.Load(), c.background.Load()
}

// FenceCount returns how many times this client fenced admitted work.
func (c *Client) FenceCount() int64 { return c.fences.Load() }

// IncDispatched counts a provider dispatch that is in flight.
func (c *Client) IncDispatched() { c.dispatched.Add(1) }

// DecDispatched ends a dispatch counted by IncDispatched.
func (c *Client) DecDispatched() { c.dispatched.Add(-1) }

// IncBackground counts background work (refresh, polling) that is in flight.
func (c *Client) IncBackground() { c.background.Add(1) }

// DecBackground ends background work counted by IncBackground.
func (c *Client) DecBackground() { c.background.Add(-1) }

// ObserveLog logs an observe-mode decision, at most once per second.
func (c *Client) ObserveLog(msg string, fields ...log.Fields) {
	now := time.Now().UnixNano()
	last := c.observeLogAt.Load()
	if now-last < int64(time.Second) || !c.observeLogAt.CompareAndSwap(last, now) {
		return
	}
	entry := log.WithField("component", "ha")
	for _, f := range fields {
		entry = entry.WithFields(f)
	}
	entry.Info(msg)
}

// Admission is one request admitted by Gate H.
type Admission struct {
	c       *Client
	id      uint64
	ctx     context.Context
	cancel  context.CancelFunc
	counted bool
	done    bool
	// state travels in execution contexts; see refusal.go.
	state *requestState
}

// Admit registers a request with Gate H. In enforce mode it refuses with
// ErrNotWriter or ErrAdmissionClosed; in observe mode it always admits and logs.
// The returned admission's Context is cancelled on fence; call Done when the
// handler returns.
func (c *Client) Admit(parent context.Context) (*Admission, error) {
	if parent == nil {
		parent = context.Background()
	}
	c.mu.Lock()
	writer := c.evaluateLocked(c.clock.NowBoottimeNs())
	var refusal error
	switch {
	case !writer:
		refusal = ErrNotWriter
	case !c.admissionOpenLocked():
		refusal = ErrAdmissionClosed
	}
	if refusal != nil && (c.mode == ModeEnforce || c.terminatingLocked()) {
		c.mu.Unlock()
		return nil, refusal
	}
	ctx, cancel := context.WithCancel(parent)
	c.nextID++
	a := &Admission{c: c, id: c.nextID, cancel: cancel, counted: true,
		state: &requestState{c: c, incarnation: c.auth.Incarnation, fences: c.fences.Load()}}
	a.ctx = context.WithValue(ctx, admissionKey{}, a.state)
	c.requests[a.id] = a
	c.admitted.Add(1)
	c.mu.Unlock()
	if refusal != nil {
		c.ObserveLog("ha observe: would refuse request", log.Fields{"reason": refusal.Error()})
	}
	return a, nil
}

// Context returns the admission context, cancelled on fence or Done.
func (a *Admission) Context() context.Context { return a.ctx }

// RegisterHijacked records an upgraded connection so a fence closes it. The
// request leaves the admitted count once it is upgraded. A nil result rejects
// the upgrade; the caller must also discard any buffered bytes from Hijack.
func (a *Admission) RegisterHijacked(conn net.Conn) net.Conn {
	if a == nil || conn == nil {
		return conn
	}
	c := a.c
	c.mu.Lock()
	defer c.mu.Unlock()
	c.evaluateLocked(c.clock.NowBoottimeNs())
	if a.counted {
		a.counted = false
		c.admitted.Add(-1)
	}
	tracked := &hijackedConn{Conn: conn, admission: a}
	c.conns[a.id] = tracked
	if a.done || c.terminatingLocked() || (c.mode == ModeEnforce && (a.state.fenced || c.cmdFreezeReads || c.auth.FreezeReads)) {
		a.cancel()
		if errClose := tracked.closeLocked(); errClose != nil && !errors.Is(errClose, net.ErrClosed) {
			log.WithError(errClose).Warn("ha: close refused upgrade")
		}
		return nil
	}
	return tracked
}

type hijackedConn struct {
	net.Conn
	admission *Admission
}

func (conn *hijackedConn) Close() error {
	a := conn.admission
	a.c.mu.Lock()
	defer a.c.mu.Unlock()
	return conn.closeLocked()
}

func (conn *hijackedConn) closeLocked() error {
	a := conn.admission
	err := conn.Conn.Close()
	if (err == nil || errors.Is(err, net.ErrClosed)) && a.c.conns[a.id] == conn {
		delete(a.c.conns, a.id)
	}
	return err
}

// Done releases the admission when its handler returns.
func (a *Admission) Done() { a.Finish() }

// Finish is Done that also reports whether a fence cancelled the request
// before it finished, i.e. while its handler was still running.
func (a *Admission) Finish() bool {
	if a == nil {
		return false
	}
	c := a.c
	c.mu.Lock()
	fenced := a.state.fenced
	if a.done {
		c.mu.Unlock()
		return fenced
	}
	a.done = true
	if a.counted {
		a.counted = false
		c.admitted.Add(-1)
	}
	delete(c.requests, a.id)
	c.mu.Unlock()
	a.cancel()
	return fenced
}

func (c *Client) writerLocked(now int64) bool {
	return !c.terminatingLocked() && !c.fencePending && now > 0 && c.auth.Role == RoleWriter && now < c.auth.ValidUntilBoottimeNs
}

func (c *Client) terminatingLocked() bool {
	return c.terminating || (c.runCtx != nil && c.runCtx.Err() != nil)
}

func (c *Client) admissionOpenLocked() bool {
	return !c.cmdAdmissionClosed && c.auth.Admission != "closed"
}

// evaluateLocked recomputes writer status, arms the local deadline timer and fences
// outgoing work under the admission lock before a replacement can admit.
func (c *Client) evaluateLocked(now int64) bool {
	writer := c.writerLocked(now)
	switch {
	case writer && !c.wasWriter:
		c.wasWriter = true
		log.WithFields(log.Fields{"component": "ha", "incarnation": c.auth.Incarnation}).Info("ha: writer authority acquired")
	case !writer && c.wasWriter:
		c.wasWriter = false
		reason := "deadline passed"
		if c.auth.Role != RoleWriter {
			reason = "role " + c.auth.Role
		}
		c.fenceLocked(reason)
	}
	c.armTimerLocked(writer, now)
	return writer
}

// Go timers use monotonic time, which stops during Linux suspend. Re-read
// boottime within 250 ms of resuming, or sooner at the known grant deadline.
func (c *Client) armTimerLocked(writer bool, now int64) {
	if !writer {
		if c.timer != nil {
			c.timer.Stop()
			c.timer = nil
			c.timerDeadline = 0
		}
		return
	}
	delay := min(time.Duration(c.auth.ValidUntilBoottimeNs-now), 250*time.Millisecond)
	deadline := now + int64(delay)
	if c.timer != nil && c.timerDeadline <= deadline {
		return
	}
	if c.timer != nil {
		c.timer.Stop()
	}
	c.timerDeadline = deadline
	c.timer = c.clock.AfterFunc(delay, func() { c.onDeadline(deadline) })
}

func (c *Client) onDeadline(deadline int64) {
	c.mu.Lock()
	if c.timer == nil || c.timerDeadline != deadline {
		c.mu.Unlock()
		return
	}
	c.timer = nil
	c.timerDeadline = 0
	c.evaluateLocked(c.clock.NowBoottimeNs())
	c.mu.Unlock()
}

// fenceLocked cancels admitted work and closes hijacked connections. In observe mode it only logs.
func (c *Client) fenceLocked(reason string) error {
	entry := log.WithFields(log.Fields{
		"component":   "ha",
		"reason":      reason,
		"incarnation": c.auth.Incarnation,
		"admitted":    len(c.requests),
		"hijacked":    len(c.conns),
	})
	if c.mode == ModeObserve && !c.terminatingLocked() {
		entry.Warn("ha observe: writer authority lost; would cancel admitted requests")
		return nil
	}
	entry.Warn("ha: writer authority lost; fencing admitted requests")
	c.fences.Add(1)
	for _, a := range c.requests {
		a.state.fenced = true
		a.cancel()
	}
	errClose := c.closeUpgradesLocked()
	c.fencePending = errClose != nil
	if errClose != nil {
		log.WithError(errClose).Warn("ha: fence hijacked connections")
		return errClose
	}
	return nil
}

// Gate H owns the raw connection, not the WebSocket writer. Injecting a 1012
// frame here could interleave with a data frame or precede the handshake.
func (c *Client) closeUpgradesLocked() error {
	if c.mode == ModeObserve && !c.terminatingLocked() {
		return nil
	}
	for _, conn := range c.conns {
		conn.admission.cancel()
	}
	var err error
	for _, conn := range c.conns {
		if errClose := conn.closeLocked(); errClose != nil && !errors.Is(errClose, net.ErrClosed) {
			err = errors.Join(err, errClose)
		}
	}
	return err
}

// fenceNow drops writer status immediately and fences admitted work.
func (c *Client) fenceNow(reason string) error {
	c.mu.Lock()
	// The v1.1 transfer sequence must close admission and freeze reads on
	// this session before fence_now. An unprepared fence retires the proxy.
	// An explicit retire also wins when retirement overlaps a transfer.
	handover := reason == "fence_now" && c.cmdAdmissionClosed && c.cmdFreezeReads
	c.terminating = c.terminating || !handover
	c.auth.Role = RoleFenced
	c.auth.ValidUntilBoottimeNs = 0
	c.wasWriter = false
	errFence := c.fenceLocked(reason)
	c.armTimerLocked(false, 0)
	c.mu.Unlock()
	return errFence
}

// ApplyAuthority installs an authority message (normally received from the agent).
func (c *Client) ApplyAuthority(msg Authority) {
	c.mu.Lock()
	if c.terminatingLocked() {
		c.mu.Unlock()
		return
	}
	if !c.sessionFresh && msg.Seq < c.auth.Seq {
		current := c.auth.Seq
		c.mu.Unlock()
		log.WithFields(log.Fields{"component": "ha", "seq": msg.Seq, "current": current}).Debug("ha: ignoring stale authority")
		return
	}
	// A failed close keeps the old grant fenced. A later frame may retry.
	if c.fencePending {
		if errClose := c.closeUpgradesLocked(); errClose != nil {
			c.mu.Unlock()
			return
		}
		c.fencePending = false
	}
	// A delayed timer or a coalesced role change must not carry old work
	// into a renewed or replaced grant.
	now := c.clock.NowBoottimeNs()
	if c.wasWriter && (!c.writerLocked(now) || msg.Incarnation != c.auth.Incarnation) {
		c.wasWriter = false
		if errFence := c.fenceLocked("outgoing grant ended"); errFence != nil {
			c.armTimerLocked(false, 0)
			c.mu.Unlock()
			return
		}
	}
	c.sessionFresh = false
	c.lastFrameBoottime = now
	if msg.Incarnation != c.auth.Incarnation {
		// A new incarnation starts with no handover overrides.
		c.cmdAdmissionClosed = false
		c.cmdFreezeReads = false
	}
	if msg.Mode != "" && Mode(msg.Mode) != c.mode && !c.modeMismatchLogged {
		c.modeMismatchLogged = true
		log.WithFields(log.Fields{"component": "ha", "agent_mode": msg.Mode, "proxy_mode": c.mode}).Warn("ha: agent mode differs from CLIPROXY_HA_MODE; proxy mode applies")
	}
	if prev := c.gatewayProto.Swap(int64(msg.GatewayProto)); prev != int64(msg.GatewayProto) && msg.GatewayProto != GatewayProto {
		log.WithFields(log.Fields{"component": "ha", "agent_gateway_proto": msg.GatewayProto, "proxy_gateway_proto": GatewayProto}).Error("ha: agent egress gateway protocol differs from the proxy's; run both from the same image (plain-HTTP egress refusals count against credentials below protocol 1)")
	}
	c.auth = msg
	if msg.FreezeReads {
		if errClose := c.closeUpgradesLocked(); errClose != nil {
			log.WithError(errClose).Warn("ha: freeze hijacked connections")
		}
	}
	c.evaluateLocked(c.clock.NowBoottimeNs())
	c.mu.Unlock()
}

// ErrUnknownOp is returned by ApplyCommand for an unsupported op.
var ErrUnknownOp = errors.New("unknown_op")

// ApplyCommand applies an imperative agent command (fence_now, close_admission,
// freeze_reads, reopen, pause_background, resume_background).
func (c *Client) ApplyCommand(op string) error {
	switch op {
	case "fence_now":
		return c.fenceNow("fence_now")
	case "close_admission":
		c.setFlag(func() { c.cmdAdmissionClosed = true })
	case "freeze_reads":
		c.mu.Lock()
		defer c.mu.Unlock()
		c.cmdFreezeReads = true
		if c.Observe() && !c.terminatingLocked() {
			c.ObserveLog("ha observe: cannot confirm an enforced freeze")
			return errors.New("freeze_requires_enforce_mode")
		}
		return c.closeUpgradesLocked()
	case "reopen":
		c.setFlag(func() { c.cmdAdmissionClosed = false; c.cmdFreezeReads = false })
	case "pause_background":
		c.setFlag(func() { c.backgroundPaused = true })
	case "resume_background":
		c.setFlag(func() { c.backgroundPaused = false })
	default:
		return ErrUnknownOp
	}
	log.WithFields(log.Fields{"component": "ha", "op": op}).Info("ha: command applied")
	return nil
}

func (c *Client) setFlag(set func()) {
	c.mu.Lock()
	set()
	c.mu.Unlock()
}

var defaultClient atomic.Pointer[Client]

// Default returns the process HA client, or nil when HA mode is off.
func Default() *Client { return defaultClient.Load() }

// SetDefault installs (or, with nil, removes) the process HA client.
func SetDefault(c *Client) { defaultClient.Store(c) }

// ClearDefaultIf removes only the client owned by the stopping service.
func ClearDefaultIf(c *Client) { defaultClient.CompareAndSwap(c, nil) }

// RefreshGate applies Gate R with the process client; nil when HA mode is off.
func RefreshGate() error {
	if c := Default(); c != nil {
		return c.RefreshGate()
	}
	return nil
}

// RefreshRetryAt returns when the auto-refresh loop should retry after a
// refresh refused by Gate R, so a standby does not spin on due credentials.
// It returns the zero time for any other result.
func RefreshRetryAt(errRefresh error) time.Time {
	if errors.Is(errRefresh, ErrNotWriter) {
		return time.Now().Add(NotWriterRetryDelay)
	}
	return time.Time{}
}
