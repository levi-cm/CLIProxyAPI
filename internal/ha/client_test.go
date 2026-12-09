package ha_test

import (
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/ha"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/ha/hatest"
)

type harness struct {
	client *ha.Client
	agent  *hatest.Agent
	clock  *hatest.FakeClock
	hello  map[string]any
	cancel context.CancelFunc
	done   chan struct{}
}

func startHarness(t *testing.T, mode ha.Mode) *harness {
	t.Helper()
	clock := hatest.NewFakeClock()
	agent := hatest.NewAgent(t)
	client := ha.New(ha.Options{SocketPath: agent.Path, Mode: mode, Version: "test", PID: 4242, Clock: clock})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		client.Run(ctx)
		close(done)
	}()
	h := &harness{client: client, agent: agent, clock: clock, cancel: cancel, done: done}
	t.Cleanup(h.stop)
	h.hello = agent.Accept()
	return h
}

func (h *harness) stop() {
	h.cancel()
	<-h.done
}

// becomeWriter sends a writer authority valid for d and waits until it is applied.
func (h *harness) becomeWriter(seq, incarnation int64, d time.Duration) {
	h.agent.SendAuthority(hatest.WriterAuthority(h.clock, seq, incarnation, d))
	h.agent.Drain()
}

func pipeConn(t *testing.T) (net.Conn, net.Conn) {
	t.Helper()
	server, peer := net.Pipe()
	t.Cleanup(func() {
		_ = server.Close()
		_ = peer.Close()
	})
	return server, peer
}

// connClosed probes a net.Pipe end without blocking: a closed pipe reports
// io.ErrClosedPipe before the (already expired) deadline is checked.
func connClosed(conn net.Conn) bool {
	_ = conn.SetWriteDeadline(time.Unix(1, 0))
	_, errWrite := conn.Write([]byte("x"))
	return errors.Is(errWrite, io.ErrClosedPipe)
}

func TestHelloAndWriterAuthority(t *testing.T) {
	h := startHarness(t, ha.ModeEnforce)
	if h.hello["proto"] != float64(ha.ProtocolVersion) || h.hello["pid"] != float64(4242) || h.hello["version"] != "test" {
		t.Fatalf("hello = %v", h.hello)
	}
	if h.client.Writer() || h.client.AdmissionOpen() || h.client.MayRefresh() {
		t.Fatal("client must not be writer before any authority")
	}
	if _, errAdmit := h.client.Admit(context.Background()); !errors.Is(errAdmit, ha.ErrNotWriter) {
		t.Fatalf("Admit before authority = %v, want ErrNotWriter", errAdmit)
	}
	if state, _ := h.client.ReadyState(); state != ha.StateStarting {
		t.Fatalf("state before MarkStarted = %q", state)
	}

	h.becomeWriter(1, 7, 10*time.Second)
	if !h.client.Writer() || !h.client.AdmissionOpen() || !h.client.MayRefresh() {
		t.Fatal("writer authority not applied")
	}
	if !h.client.Connected() {
		t.Fatal("Connected() = false")
	}
	h.client.MarkStarted()
	if state, incarnation := h.client.ReadyState(); state != ha.StateServing || incarnation != 7 {
		t.Fatalf("ReadyState = %q/%d, want serving/7", state, incarnation)
	}
}

func TestCommands(t *testing.T) {
	h := startHarness(t, ha.ModeEnforce)
	h.becomeWriter(1, 1, 10*time.Second)
	h.client.MarkStarted()

	if r := h.agent.Command("close_admission"); r["ok"] != true {
		t.Fatalf("close_admission = %v", r)
	}
	if h.client.AdmissionOpen() || !h.client.Writer() {
		t.Fatal("close_admission must close admission and keep writer")
	}
	if _, errAdmit := h.client.Admit(context.Background()); !errors.Is(errAdmit, ha.ErrAdmissionClosed) {
		t.Fatalf("Admit = %v, want ErrAdmissionClosed", errAdmit)
	}
	if state, _ := h.client.ReadyState(); state != ha.StateDraining {
		t.Fatalf("state = %q, want draining", state)
	}

	h.agent.Command("freeze_reads")
	if !h.client.FreezeReads() {
		t.Fatal("freeze_reads not applied")
	}
	h.agent.Command("reopen")
	if !h.client.AdmissionOpen() || h.client.FreezeReads() {
		t.Fatal("reopen must clear close_admission and freeze_reads")
	}
	h.agent.Command("pause_background")
	if !h.client.BackgroundPaused() {
		t.Fatal("pause_background not applied")
	}
	h.agent.Command("resume_background")
	if h.client.BackgroundPaused() {
		t.Fatal("resume_background not applied")
	}

	if r := h.agent.Command("explode"); r["ok"] != false || r["error"] != "unknown_op" {
		t.Fatalf("unknown op result = %v", r)
	}

	h.agent.Send(map[string]any{"type": "bogus", "id": "b1"})
	if r := h.agent.Read(); r["type"] != "error" || r["id"] != "b1" || r["error"] != "unknown_type" {
		t.Fatalf("unknown type result = %v", r)
	}
	h.agent.Send(map[string]any{"type": "query", "id": "b2", "what": "nothing"})
	if r := h.agent.Read(); r["type"] != "error" || r["id"] != "b2" || r["error"] != "unknown_query" {
		t.Fatalf("unknown query result = %v", r)
	}
	if !h.client.Writer() {
		t.Fatal("protocol errors must not change authority")
	}
}

func TestDrainCounters(t *testing.T) {
	h := startHarness(t, ha.ModeEnforce)
	h.becomeWriter(1, 1, 10*time.Second)

	a1, errAdmit1 := h.client.Admit(context.Background())
	a2, errAdmit2 := h.client.Admit(context.Background())
	if errAdmit1 != nil || errAdmit2 != nil {
		t.Fatalf("Admit: %v %v", errAdmit1, errAdmit2)
	}
	h.client.IncDispatched()
	h.client.IncBackground()
	r := h.agent.Drain()
	if r["admitted"] != float64(2) || r["dispatched"] != float64(1) || r["background_inflight"] != float64(1) {
		t.Fatalf("drain = %v", r)
	}

	conn, _ := pipeConn(t)
	a1.RegisterHijacked(conn)
	a1.RegisterHijacked(conn) // counted once
	a2.Done()
	a2.Done() // idempotent
	h.client.DecDispatched()
	h.client.DecBackground()
	r = h.agent.Drain()
	if r["admitted"] != float64(0) || r["dispatched"] != float64(0) || r["background_inflight"] != float64(0) {
		t.Fatalf("drain after release = %v", r)
	}
	a1.Done()
	if admitted, _, _ := h.client.Counters(); admitted != 0 {
		t.Fatalf("admitted = %d after Done of a hijacked request", admitted)
	}
}

func TestLocalDeadlineFencesWithoutAgentMessages(t *testing.T) {
	h := startHarness(t, ha.ModeEnforce)
	h.becomeWriter(1, 3, 5*time.Second)
	h.client.MarkStarted()

	request, errAdmit := h.client.Admit(context.Background())
	if errAdmit != nil {
		t.Fatalf("Admit: %v", errAdmit)
	}
	upgraded, errAdmitWS := h.client.Admit(context.Background())
	if errAdmitWS != nil {
		t.Fatalf("Admit: %v", errAdmitWS)
	}
	conn, _ := pipeConn(t)
	upgraded.RegisterHijacked(conn)
	if h.clock.Pending() != 1 {
		t.Fatalf("pending timers = %d, want 1", h.clock.Pending())
	}

	// 1 s left: still writer, but too little margin to start a refresh.
	h.clock.Advance(4 * time.Second)
	if !h.client.Writer() || h.client.MayRefresh() {
		t.Fatalf("at 1s left: Writer=%v MayRefresh=%v, want true/false", h.client.Writer(), h.client.MayRefresh())
	}
	if request.Context().Err() != nil {
		t.Fatal("context cancelled before the deadline")
	}

	// The agent sends nothing; the local timer fences at valid_until.
	h.clock.Advance(time.Second)
	if request.Context().Err() == nil || upgraded.Context().Err() == nil {
		t.Fatal("deadline did not cancel admitted contexts")
	}
	if !connClosed(conn) {
		t.Fatal("deadline did not close the hijacked conn")
	}
	if h.client.FenceCount() != 1 {
		t.Fatalf("FenceCount = %d, want 1", h.client.FenceCount())
	}
	if h.client.Writer() || h.client.AdmissionOpen() {
		t.Fatal("still writer after the deadline")
	}
	if state, incarnation := h.client.ReadyState(); state != ha.StateFenced || incarnation != 3 {
		t.Fatalf("ReadyState = %q/%d, want fenced/3", state, incarnation)
	}
	if errGate := h.client.RefreshGate(); !errors.Is(errGate, ha.ErrNotWriter) {
		t.Fatalf("RefreshGate = %v, want ErrNotWriter", errGate)
	}

	// A conn hijacked after the fence is closed at once.
	late, _ := pipeConn(t)
	request.RegisterHijacked(late)
	if !connClosed(late) {
		t.Fatal("conn hijacked after fence was not closed")
	}
	request.Done()
	upgraded.Done()
}

func TestFenceNowCommand(t *testing.T) {
	h := startHarness(t, ha.ModeEnforce)
	h.becomeWriter(1, 1, time.Hour)
	request, errAdmit := h.client.Admit(context.Background())
	if errAdmit != nil {
		t.Fatalf("Admit: %v", errAdmit)
	}
	defer request.Done()
	if r := h.agent.Command("fence_now"); r["ok"] != true {
		t.Fatalf("fence_now = %v", r)
	}
	if request.Context().Err() == nil {
		t.Fatal("fence_now did not cancel the admitted context")
	}
	if h.client.Writer() || h.client.Snapshot().Role != ha.RoleFenced {
		t.Fatalf("after fence_now: writer=%v role=%q", h.client.Writer(), h.client.Snapshot().Role)
	}
	if h.clock.Pending() != 0 {
		t.Fatal("deadline timer still armed after fence_now")
	}
}

func TestRoleChangeFences(t *testing.T) {
	h := startHarness(t, ha.ModeEnforce)
	h.becomeWriter(1, 1, time.Hour)
	h.client.MarkStarted()
	request, errAdmit := h.client.Admit(context.Background())
	if errAdmit != nil {
		t.Fatalf("Admit: %v", errAdmit)
	}
	defer request.Done()

	standby := hatest.WriterAuthority(h.clock, 2, 1, time.Hour)
	standby.Role = ha.RoleStandby
	h.agent.SendAuthority(standby)
	h.agent.Drain()
	if request.Context().Err() == nil {
		t.Fatal("role change did not cancel the admitted context")
	}
	if state, _ := h.client.ReadyState(); state != ha.StateStandby {
		t.Fatalf("state = %q, want standby", state)
	}
}

func TestStaleSeqIgnoredAndEqualSeqAccepted(t *testing.T) {
	h := startHarness(t, ha.ModeEnforce)
	h.becomeWriter(5, 1, 3*time.Second)

	stale := hatest.WriterAuthority(h.clock, 4, 1, time.Hour)
	stale.Role = ha.RoleStandby
	h.agent.SendAuthority(stale)
	h.agent.Drain()
	if !h.client.Writer() || h.client.Snapshot().Seq != 5 {
		t.Fatal("stale authority was applied")
	}

	// A heartbeat with the same seq extends the deadline.
	h.becomeWriter(5, 1, 10*time.Second)
	h.clock.Advance(5 * time.Second)
	if !h.client.Writer() {
		t.Fatal("equal-seq heartbeat did not extend the deadline")
	}
}

func TestIncarnationChangeResetsOverrides(t *testing.T) {
	h := startHarness(t, ha.ModeEnforce)
	h.becomeWriter(1, 1, time.Hour)
	h.agent.Command("close_admission")
	h.agent.Command("freeze_reads")

	h.becomeWriter(2, 1, time.Hour)
	if h.client.AdmissionOpen() || !h.client.FreezeReads() {
		t.Fatal("same incarnation must keep the overrides")
	}
	h.becomeWriter(3, 2, time.Hour)
	if !h.client.AdmissionOpen() || h.client.FreezeReads() {
		t.Fatal("new incarnation must reset the overrides")
	}

	closed := hatest.WriterAuthority(h.clock, 4, 2, time.Hour)
	closed.Admission = "closed"
	h.agent.SendAuthority(closed)
	h.agent.Drain()
	if h.client.AdmissionOpen() || !h.client.Writer() {
		t.Fatal("admission=closed in authority must close admission only")
	}
}

func TestConnectionLossHoldsUntilDeadlineThenReconnects(t *testing.T) {
	h := startHarness(t, ha.ModeEnforce)
	h.becomeWriter(9, 1, 10*time.Second)
	request, errAdmit := h.client.Admit(context.Background())
	if errAdmit != nil {
		t.Fatalf("Admit: %v", errAdmit)
	}
	defer request.Done()

	h.agent.CloseConn()
	hatest.WaitFor(t, "disconnect", func() bool { return !h.client.Connected() })
	if !h.client.Writer() || request.Context().Err() != nil {
		t.Fatal("connection loss must not fence before the deadline")
	}

	hello := h.agent.Accept()
	if hello["pid"] != float64(4242) {
		t.Fatalf("reconnect hello = %v", hello)
	}
	// A new session may restart seq numbering.
	h.becomeWriter(1, 1, 20*time.Second)
	if h.client.Snapshot().Seq != 1 {
		t.Fatal("first authority of a new session was ignored")
	}
	h.clock.Advance(15 * time.Second)
	if !h.client.Writer() {
		t.Fatal("extended deadline from the new session not applied")
	}
	h.clock.Advance(5 * time.Second)
	if h.client.Writer() || request.Context().Err() == nil {
		t.Fatal("deadline did not fence after reconnect")
	}
}

func TestShutdownFences(t *testing.T) {
	h := startHarness(t, ha.ModeEnforce)
	h.becomeWriter(1, 1, time.Hour)
	request, errAdmit := h.client.Admit(context.Background())
	if errAdmit != nil {
		t.Fatalf("Admit: %v", errAdmit)
	}
	defer request.Done()
	h.stop()
	if request.Context().Err() == nil || h.client.Writer() {
		t.Fatal("Run returning must fence")
	}
}

func TestObserveModeOnlyLogs(t *testing.T) {
	h := startHarness(t, ha.ModeObserve)
	if h.client.Mode() != ha.ModeObserve || !h.client.Observe() {
		t.Fatal("mode not observe")
	}
	request, errAdmit := h.client.Admit(context.Background())
	if errAdmit != nil {
		t.Fatalf("observe Admit = %v, want admitted", errAdmit)
	}
	defer request.Done()
	if errGate := h.client.RefreshGate(); errGate != nil {
		t.Fatalf("observe RefreshGate = %v", errGate)
	}
	h.client.MarkStarted()
	if state, _ := h.client.ReadyState(); state != ha.StateServing {
		t.Fatalf("observe state = %q, want serving", state)
	}

	h.becomeWriter(1, 1, time.Second)
	conn, _ := pipeConn(t)
	request.RegisterHijacked(conn)
	h.clock.Advance(2 * time.Second)
	// Observe-mode handover fencing leaves traffic alone. Retire is
	// separately covered by TestTerminationLatch.
	h.agent.Command("close_admission")
	h.agent.Command("freeze_reads")
	h.agent.Command("fence_now")
	if request.Context().Err() != nil || connClosed(conn) || h.client.FenceCount() != 0 {
		t.Fatal("observe mode must not cancel or close anything")
	}
}

func TestOptionsFromEnv(t *testing.T) {
	env := map[string]string{}
	getenv := func(k string) string { return env[k] }
	if _, enabled := ha.OptionsFromEnv(getenv); enabled {
		t.Fatal("HA enabled without socket")
	}
	env[ha.EnvSocket] = "  "
	if _, enabled := ha.OptionsFromEnv(getenv); enabled {
		t.Fatal("HA enabled with blank socket")
	}
	env[ha.EnvSocket] = "/run/ha.sock"
	opts, enabled := ha.OptionsFromEnv(getenv)
	if !enabled || opts.SocketPath != "/run/ha.sock" || opts.Mode != ha.ModeEnforce {
		t.Fatalf("opts = %+v enabled=%v", opts, enabled)
	}
	env[ha.EnvMode] = "Observe"
	if opts, _ = ha.OptionsFromEnv(getenv); opts.Mode != ha.ModeObserve {
		t.Fatalf("mode = %q", opts.Mode)
	}
	if ha.ParseMode("weird") != ha.ModeEnforce {
		t.Fatal("unknown mode must default to enforce")
	}
}

func TestPackageGateHelpers(t *testing.T) {
	prev := ha.Default()
	t.Cleanup(func() { ha.SetDefault(prev) })
	ha.SetDefault(nil)
	if errGate := ha.RefreshGate(); errGate != nil {
		t.Fatalf("RefreshGate with HA off = %v", errGate)
	}
	ha.SetDefault(ha.New(ha.Options{SocketPath: "unused", Clock: hatest.NewFakeClock()}))
	if errGate := ha.RefreshGate(); !errors.Is(errGate, ha.ErrNotWriter) {
		t.Fatalf("RefreshGate without authority = %v", errGate)
	}
	if !ha.RefreshRetryAt(errors.New("other")).IsZero() {
		t.Fatal("RefreshRetryAt for other errors must be zero")
	}
	if retry := ha.RefreshRetryAt(ha.ErrNotWriter); retry.IsZero() || retry.Before(time.Now()) {
		t.Fatalf("RefreshRetryAt(ErrNotWriter) = %v", retry)
	}
}

func TestWriterReplacementFencesOutgoingGrant(t *testing.T) {
	for _, tc := range []struct {
		name    string
		elapsed time.Duration
		next    int64
	}{
		{"late renewal before timer", time.Second, 8},
		{"new incarnation", 0, 9},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clock := hatest.NewFakeClock()
			client := ha.New(ha.Options{Clock: clock})
			client.ApplyAuthority(hatest.WriterAuthority(clock, 1, 8, time.Second))
			old, err := client.Admit(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer old.Done()
			raw, peer := pipeConn(t)
			old.RegisterHijacked(raw)
			clock.ElapseBoottime(tc.elapsed)
			client.ApplyAuthority(hatest.WriterAuthority(clock, 2, tc.next, time.Hour))
			if old.Context().Err() == nil || !connClosed(peer) {
				t.Fatal("outgoing work survived replacement")
			}
			fresh, err := client.Admit(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer fresh.Done()
			if fresh.Context().Err() != nil || client.FenceCount() != 1 {
				t.Fatal("replacement grant was fenced")
			}
		})
	}
}

func TestFreezeClosesUpgradesBeforeAck(t *testing.T) {
	h := startHarness(t, ha.ModeEnforce)
	h.becomeWriter(1, 1, time.Hour)
	open := func() (*ha.Admission, net.Conn, net.Conn) {
		a, err := h.client.Admit(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		raw, peer := pipeConn(t)
		return a, a.RegisterHijacked(raw), peer
	}
	active, _, peer := open()
	defer active.Done()
	relay, owned, _ := open()
	relay.Done()
	if got := h.agent.Drain()["upgraded"]; got != float64(2) {
		t.Fatalf("upgraded = %v, want 2", got)
	}
	if err := owned.Close(); err != nil {
		t.Fatal(err)
	}
	if got := h.agent.Drain()["upgraded"]; got != float64(1) {
		t.Fatalf("upgraded after caller close = %v", got)
	}
	if result := h.agent.Command("freeze_reads"); result["ok"] != true || !connClosed(peer) || active.Context().Err() == nil {
		t.Fatalf("ack before close and cancellation: %v", result)
	}
	if drain := h.agent.Drain(); drain["upgraded"] != float64(0) || drain["admitted"] != float64(0) {
		t.Fatalf("drain after freeze = %v", drain)
	}
	late, _, latePeer := open()
	defer late.Done()
	if !connClosed(latePeer) {
		t.Fatal("upgrade accepted during freeze")
	}
	h.agent.Command("reopen")
	reopened, _, reopenedPeer := open()
	defer reopened.Done()
	if connClosed(reopenedPeer) {
		t.Fatal("upgrade stayed frozen after reopen")
	}
	frame := hatest.WriterAuthority(h.clock, 2, 1, time.Hour)
	frame.FreezeReads = true
	h.agent.SendAuthority(frame)
	if got := h.agent.Drain()["upgraded"]; got != float64(0) || !connClosed(reopenedPeer) {
		t.Fatal("frame freeze failed to close upgrade")
	}
}

type suspendClock struct {
	*hatest.FakeClock // scheduled timers advance on monotonic time
	elapsed           time.Duration
}

func (c *suspendClock) NowBoottimeNs() int64 { return c.FakeClock.NowBoottimeNs() + int64(c.elapsed) }

func TestBoottimeRecheckAfterSuspend(t *testing.T) {
	clock := &suspendClock{FakeClock: hatest.NewFakeClock()}
	client := ha.New(ha.Options{Clock: clock})
	client.ApplyAuthority(hatest.WriterAuthority(clock, 1, 1, 4*time.Second))
	active, err := client.Admit(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer active.Done()
	raw, peer := pipeConn(t)
	active.RegisterHijacked(raw)
	clock.elapsed = 5 * time.Second
	clock.Advance(250 * time.Millisecond)
	if active.Context().Err() == nil || !connClosed(peer) {
		t.Fatal("work survived suspend and a 250 ms timer interval")
	}
}

func TestUnavailableBoottimeRefusesWriter(t *testing.T) {
	clock := hatest.NewFakeClock()
	client := ha.New(ha.Options{Clock: clock})
	client.ApplyAuthority(hatest.WriterAuthority(clock, 1, 1, 4*time.Second))
	clock.ElapseBoottime(-time.Duration(clock.NowBoottimeNs()))
	if client.Writer() || client.MayRefresh() || client.AdmissionOpen() {
		t.Fatal("writer accepted without a boottime reading")
	}
}

func TestReconnectUsesFrameOverrides(t *testing.T) {
	h := startHarness(t, ha.ModeEnforce)
	h.becomeWriter(9, 7, time.Hour)
	h.agent.Command("close_admission")
	h.agent.Command("freeze_reads")
	h.agent.Command("pause_background")
	h.agent.CloseConn()
	h.agent.Accept()
	if h.client.AdmissionOpen() || !h.client.FreezeReads() {
		t.Fatal("reconnect opened handover before first frame")
	}
	h.becomeWriter(1, 7, time.Hour)
	if !h.client.AdmissionOpen() || h.client.FreezeReads() || h.client.BackgroundPaused() {
		t.Fatal("new session retained command overrides")
	}
	h.agent.CloseConn()
	h.agent.Accept()
	frame := hatest.WriterAuthority(h.clock, 1, 7, time.Hour)
	frame.Admission = "closed"
	frame.FreezeReads = true
	h.agent.SendAuthority(frame)
	h.agent.Drain()
	if h.client.AdmissionOpen() || !h.client.FreezeReads() {
		t.Fatal("new session ignored handover in first frame")
	}
}

func TestTerminationLatch(t *testing.T) {
	for _, trigger := range []string{"bare retire", "retire during handover", "SIGTERM"} {
		for _, mode := range []ha.Mode{ha.ModeEnforce, ha.ModeObserve} {
			t.Run(trigger+"/"+string(mode), func(t *testing.T) {
				h := startHarness(t, mode)
				h.client.MarkStarted()
				h.becomeWriter(1, 3, time.Hour)
				if trigger != "SIGTERM" {
					command := map[string]any{"type": "command", "id": "r", "op": "fence_now"}
					if trigger == "retire during handover" {
						h.agent.Command("close_admission")
						h.agent.Command("freeze_reads")
						command["reason"] = "retire"
					}
					h.agent.Send(command)
					if ack := h.agent.Read(); ack["id"] != "r" || ack["ok"] != true {
						t.Fatalf("retire = %v", ack)
					}
					h.agent.CloseConn()
					h.agent.Accept()
					h.becomeWriter(1, 4, time.Hour)
				} else {
					h.stop()
					h.client.ApplyAuthority(hatest.WriterAuthority(h.clock, 2, 4, time.Hour))
				}
				h.client.ApplyCommand("reopen")
				if state, _ := h.client.ReadyState(); state != ha.StateFenced || h.client.Writer() || h.client.AdmissionOpen() {
					t.Fatalf("terminating client regained %s", state)
				}
				if a, err := h.client.Admit(context.Background()); !errors.Is(err, ha.ErrNotWriter) {
					if a != nil {
						a.Done()
					}
					t.Fatalf("terminating admission: %v", err)
				}
				if err := h.client.RefreshGate(); !errors.Is(err, ha.ErrNotWriter) {
					t.Fatalf("terminating refresh: %v", err)
				}
			})
		}
	}
	t.Run("ordinary handover", func(t *testing.T) {
		h := startHarness(t, ha.ModeEnforce)
		h.becomeWriter(1, 3, time.Hour)
		h.agent.Command("close_admission")
		h.agent.Command("freeze_reads")
		h.agent.Command("fence_now")
		h.becomeWriter(2, 4, time.Hour)
		if !h.client.Writer() {
			t.Fatal("handover fence permanently retired this proxy")
		}
	})
}

type retryCloseConn struct {
	net.Conn
	fail bool
}

func (conn *retryCloseConn) Close() error {
	if conn.fail {
		return errors.New("fixture close failed")
	}
	return conn.Conn.Close()
}

func TestReplacementWaitsForOutgoingSocketClose(t *testing.T) {
	clock := hatest.NewFakeClock()
	client := ha.New(ha.Options{Clock: clock})
	client.ApplyAuthority(hatest.WriterAuthority(clock, 1, 5, time.Hour))
	a, err := client.Admit(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	raw, peer := pipeConn(t)
	conn := &retryCloseConn{Conn: raw, fail: true}
	a.RegisterHijacked(conn)
	a.Done()
	next := hatest.WriterAuthority(clock, 2, 6, time.Hour)
	client.ApplyAuthority(next)
	if client.Writer() || client.AdmissionOpen() {
		t.Fatal("replacement published while an outgoing socket remained open")
	}
	conn.fail = false
	client.ApplyAuthority(next)
	if !connClosed(peer) || !client.AdmissionOpen() {
		t.Fatal("replacement did not retry the close before opening")
	}
}

func TestObserveNeverAcknowledgesAnEnforcedFreeze(t *testing.T) {
	h := startHarness(t, ha.ModeObserve)
	h.becomeWriter(1, 1, time.Hour)
	a, err := h.client.Admit(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer a.Done()
	raw, peer := pipeConn(t)
	a.RegisterHijacked(raw)
	if ack := h.agent.Command("freeze_reads"); ack["ok"] != false || connClosed(peer) {
		t.Fatalf("observe freeze = %v, closed = %v", ack, connClosed(peer))
	}
	if got := h.agent.Drain()["upgraded"]; got != float64(1) {
		t.Fatalf("upgraded = %v", got)
	}
}

// Finish tells Gate H whether a fence cut the request while it ran.
func TestFinishReportsOnlyAFenceBeforeTheRequestEnded(t *testing.T) {
	for _, mode := range []ha.Mode{ha.ModeEnforce, ha.ModeObserve} {
		t.Run(string(mode), func(t *testing.T) {
			h := startHarness(t, mode)
			h.becomeWriter(1, 1, time.Hour)
			finished, errAdmit1 := h.client.Admit(context.Background())
			running, errAdmit2 := h.client.Admit(context.Background())
			if errAdmit1 != nil || errAdmit2 != nil {
				t.Fatalf("Admit: %v %v", errAdmit1, errAdmit2)
			}
			if finished.Finish() {
				t.Fatal("an unfenced request reported a fence")
			}
			// Losing the writer role fences; observe mode only logs it.
			standby := hatest.WriterAuthority(h.clock, 2, 1, time.Hour)
			standby.Role = ha.RoleStandby
			h.agent.SendAuthority(standby)
			h.agent.Drain()
			if finished.Finish() {
				t.Fatal("a fence after the request ended was reported")
			}
			// Observe mode never cancels a request, so it never cuts one.
			if got, want := running.Finish(), mode == ha.ModeEnforce; got != want {
				t.Fatalf("Finish = %v, want %v", got, want)
			}
			running.Done() // no-op after Finish
			if admitted, _, _ := h.client.Counters(); admitted != 0 {
				t.Fatalf("admitted = %d", admitted)
			}
		})
	}
}
