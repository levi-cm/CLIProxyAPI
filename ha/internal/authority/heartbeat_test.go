package authority

import (
	"context"
	"io"
	"net"
	"os"
	"os/exec"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/ha/internal/config"
)

// faultProxy forwards TCP to etcd. hold delays every reply while requests
// still reach etcd and commit, which makes replies ambiguous. cut drops every
// connection and refuses new ones until restore.
type faultProxy struct {
	ln     net.Listener
	target string
	gate   sync.RWMutex
	mu     sync.Mutex
	conns  map[net.Conn]struct{}
	down   bool
	held   bool
	work   sync.WaitGroup
}

func newFaultProxy(t *testing.T, endpoint string) *faultProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &faultProxy{ln: ln, target: endpoint[len("http://"):], conns: make(map[net.Conn]struct{})}
	p.work.Go(p.accept)
	t.Cleanup(func() {
		p.resume()
		p.cut()
		_ = ln.Close()
		p.work.Wait()
	})
	return p
}

func (p *faultProxy) endpoint() string { return "http://" + p.ln.Addr().String() }

func (p *faultProxy) accept() {
	for {
		client, err := p.ln.Accept()
		if err != nil {
			return
		}
		server, err := net.Dial("tcp", p.target)
		if err != nil {
			_ = client.Close()
			continue
		}
		p.mu.Lock()
		down := p.down
		if !down {
			p.conns[client], p.conns[server] = struct{}{}, struct{}{}
		}
		p.mu.Unlock()
		if down {
			_ = client.Close()
			_ = server.Close()
			continue
		}
		done := func() {
			_ = client.Close()
			_ = server.Close()
			p.mu.Lock()
			delete(p.conns, client)
			delete(p.conns, server)
			p.mu.Unlock()
		}
		p.work.Go(func() {
			defer done()
			_, _ = io.Copy(server, client)
		})
		p.work.Go(func() {
			defer done()
			buf := make([]byte, 32<<10)
			for {
				n, errRead := server.Read(buf)
				if n > 0 {
					p.gate.RLock()
					_, errWrite := client.Write(buf[:n])
					p.gate.RUnlock()
					if errWrite != nil {
						return
					}
				}
				if errRead != nil {
					return
				}
			}
		})
	}
}

func (p *faultProxy) hold() {
	p.gate.Lock()
	p.mu.Lock()
	p.held = true
	p.mu.Unlock()
}

func (p *faultProxy) resume() {
	p.mu.Lock()
	held := p.held
	p.held = false
	p.mu.Unlock()
	if held {
		p.gate.Unlock()
	}
}

func (p *faultProxy) cut() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.down = true
	for conn := range p.conns {
		_ = conn.Close()
	}
}

func (p *faultProxy) restore() {
	p.mu.Lock()
	p.down = false
	p.mu.Unlock()
}

// driftClock runs at num/den of the shared virtual real time.
type driftClock struct {
	real     *atomic.Int64
	num, den int64
}

func (c *driftClock) Now() int64 { return c.real.Load() * c.num / c.den }

// eventually waits for a condition that depends on real network I/O.
func eventually(t *testing.T, what string, condition func() bool) {
	t.Helper()
	timeout := time.NewTimer(15 * time.Second)
	defer timeout.Stop()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for !condition() {
		select {
		case <-tick.C:
		case <-timeout.C:
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// pollFor advances the virtual clock by d in poll intervals and runs one
// authority poll after each step, as the poll loop would.
func (f *proxyAgent) pollFor(t *testing.T, d time.Duration) {
	t.Helper()
	for d > 0 {
		step := min(d, pollInterval)
		f.clock.advance(step)
		f.poll(t)
		d -= step
	}
}

// readWithin samples authority under a short context. Use it only for reads
// that are expected to fail.
func (f *proxyAgent) readWithin(t *testing.T, d time.Duration) authorityRead {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), d)
	defer cancel()
	sample := f.agent.store.readAuthority(ctx)
	sample.at = f.agent.clock.Now()
	return sample
}

func (f *proxyAgent) role() (string, int64) {
	role, inc, _ := f.agent.Snapshot()
	return role, inc
}

// pair starts writer A and an eligible standby B under one etcd prefix.
func pair(t *testing.T, cfgA, cfgB config.Config) (*proxyAgent, *proxyAgent) {
	t.Helper()
	a := newNodeAgent(t, cfgA, os.Getpid())
	b := newNodeAgent(t, cfgB, os.Getpid())
	a.arm(t)
	b.agent.sampleProxy(t.Context())
	return a, b
}

func readStore(t *testing.T, store *Store) authorityRead {
	t.Helper()
	sample := store.readAuthority(t.Context())
	if sample.err != nil {
		t.Fatal(sample.err)
	}
	return sample
}

func beatMod(sample authorityRead) int64 {
	if sample.beat == nil {
		return 0
	}
	return sample.beat.ModRevision
}

func TestHeartbeatStore(t *testing.T) {
	endpoint := embeddedEtcd(t)
	t.Run("HeartbeatAndReleaseCompareIncarnation", func(t *testing.T) {
		a := testStore(t, testConfig(t, "a", endpoint))
		inc := testAcquire(t, a)
		for _, wrong := range []int64{0, inc + 1} {
			if ok, err := a.heartbeat(t.Context(), wrong); ok || err != nil {
				t.Fatalf("heartbeat for incarnation %d: ok=%v err=%v", wrong, ok, err)
			}
		}
		if beat := readStore(t, a).beat; beat != nil {
			t.Fatalf("acquisition left a heartbeat or a wrong heartbeat applied: %s", beat.Value)
		}
		if ok, err := a.heartbeat(t.Context(), inc); !ok || err != nil {
			t.Fatalf("heartbeat for the current incarnation: ok=%v err=%v", ok, err)
		}
		sample := readStore(t, a)
		beat, err := decode[Beat](sample.beat)
		if err != nil || sample.owner.ModRevision != inc || sample.owner.Lease != 0 || sample.beat.Lease != 0 ||
			beat.Mod <= inc || beat.Value != (Beat{Node: "a", Incarnation: inc, SelfFence: int64(4 * time.Second), ClockRatePPM: 1000}) {
			t.Fatalf("unexpected authority keys: %+v %+v %v", sample.owner, sample.beat, err)
		}
		if applied, err := a.release(t.Context(), 0); applied || err != nil || readStore(t, a).released != nil {
			t.Fatalf("release of a foreign incarnation applied: %v %v", applied, err)
		}
		if applied, err := a.release(t.Context(), inc); !applied || err != nil || readStore(t, a).releasedIncarnation() != inc {
			t.Fatalf("release did not apply: %v %v", applied, err)
		}
		if current := readStore(t, a); current.owner == nil || current.owner.ModRevision != inc || beatMod(current) != beat.Mod {
			t.Fatal("release changed the authority or heartbeat key")
		}
		// A heartbeat that commits after the release, such as an ambiguous one,
		// leaves the release in place.
		if ok, err := a.heartbeat(t.Context(), inc); !ok || err != nil {
			t.Fatal(ok, err)
		}
		if got := readStore(t, a).releasedIncarnation(); got != inc {
			t.Fatalf("a late heartbeat hid the release: %d", got)
		}
	})
	t.Run("TakeoverComparesHeartbeat", func(t *testing.T) {
		a, b := testStore(t, testConfig(t, "a", endpoint)), testStore(t, testConfig(t, "b", endpoint))
		inc := testAcquire(t, a)
		if ok, err := a.heartbeat(t.Context(), inc); !ok || err != nil {
			t.Fatal(ok, err)
		}
		observed := readStore(t, b)
		state := testCampaign(t, b)
		if rev, err := b.acquire(t.Context(), state, b.propose(state, 0, 0)); rev != 0 || err != nil {
			t.Fatalf("a proposal for an absent key replaced a present one: %d %v", rev, err)
		}
		stale := b.propose(state, inc, beatMod(observed))
		if ok, err := a.heartbeat(t.Context(), inc); !ok || err != nil {
			t.Fatal(ok, err)
		}
		if rev, err := b.acquire(t.Context(), state, stale); rev != 0 || err != nil {
			t.Fatalf("a newer heartbeat did not abort the takeover: %d %v", rev, err)
		}
		observed, state = readStore(t, b), testCampaign(t, b)
		newInc, err := b.acquire(t.Context(), state, b.propose(state, inc, beatMod(observed)))
		if err != nil || newInc <= inc {
			t.Fatalf("takeover of the observed heartbeat: %d %v", newInc, err)
		}
		if sample := readStore(t, b); sample.owner.ModRevision != newInc || sample.beat != nil {
			t.Fatalf("new incarnation must start without a heartbeat: %+v %+v", sample.owner, sample.beat)
		}
		if ok, errBeat := a.heartbeat(t.Context(), inc); ok || errBeat != nil {
			t.Fatalf("old incarnation heartbeat applied: %v %v", ok, errBeat)
		}
		if applied, errRelease := a.release(t.Context(), inc); applied || errRelease != nil || readStore(t, b).released != nil {
			t.Fatalf("old incarnation release applied: %v %v", applied, errRelease)
		}
		if view, errView := b.Transfer(t.Context()); errView != nil || view.Incarnation != newInc || view.Acquired.Mod != newInc {
			t.Fatalf("acquisition marker: %+v %v", view, errView)
		}
	})
	t.Run("FirstHeartbeatAbortsTakeover", func(t *testing.T) {
		a, b := testStore(t, testConfig(t, "a", endpoint)), testStore(t, testConfig(t, "b", endpoint))
		inc := testAcquire(t, a)
		state := testCampaign(t, b)
		candidate := b.propose(state, inc, beatMod(readStore(t, b)))
		if candidate.beat != 0 {
			t.Fatalf("fresh incarnation already has a heartbeat: %d", candidate.beat)
		}
		if ok, err := a.heartbeat(t.Context(), inc); !ok || err != nil {
			t.Fatal(ok, err)
		}
		if rev, err := b.acquire(t.Context(), state, candidate); rev != 0 || err != nil {
			t.Fatalf("first heartbeat did not abort the takeover: %d %v", rev, err)
		}
	})
	t.Run("SettleBurnsOrFindsProposal", func(t *testing.T) {
		a, b := testStore(t, testConfig(t, "a", endpoint)), testStore(t, testConfig(t, "b", endpoint))
		state := testCampaign(t, a)
		burned := a.propose(state, 0, 0)
		if rev, err := a.settle(t.Context(), burned); rev != 0 || err != nil {
			t.Fatalf("settle of an unsent proposal: %d %v", rev, err)
		}
		if rev, err := a.acquire(t.Context(), state, burned); rev != 0 || err != nil {
			t.Fatalf("burned proposal still applied: %d %v", rev, err)
		}
		state, stateB := testCampaign(t, a), testCampaign(t, b)
		won, lost := a.propose(state, 0, 0), b.propose(stateB, 0, 0)
		inc, err := a.acquire(t.Context(), state, won)
		if err != nil || inc == 0 {
			t.Fatal(inc, err)
		}
		if rev, errSettle := a.settle(t.Context(), won); rev != inc || errSettle != nil {
			t.Fatalf("settle did not find the committed proposal: %d %v", rev, errSettle)
		}
		if rev, errSettle := b.settle(t.Context(), lost); rev != 0 || errSettle != nil {
			t.Fatalf("settle claimed a lost proposal: %d %v", rev, errSettle)
		}
	})
}

func TestHeartbeatAuthority(t *testing.T) {
	endpoint := embeddedEtcd(t)
	configs := func(t *testing.T, endpoint string) (config.Config, config.Config) {
		return testConfig(t, "a", endpoint), testConfig(t, "b", endpoint)
	}

	t.Run("SilentHolderAfterTakeoverWait", func(t *testing.T) {
		a, b := pair(t, testConfig(t, "a", endpoint), testConfig(t, "b", endpoint))
		_, inc := a.role()
		wait := b.agent.cfg.TakeoverWait
		// B's boottime is unrelated to A's, and B first sees the heartbeat late.
		b.clock.advance(time.Minute)
		b.poll(t)
		b.pollFor(t, wait-time.Nanosecond)
		if role, current := b.role(); role != "standby" || current != 0 {
			t.Fatalf("standby acquired before the takeover wait: %s %d", role, current)
		}
		a.assertOwner(t, inc)
		b.clock.advance(time.Nanosecond)
		b.poll(t)
		_, newInc := b.role()
		if newInc <= inc {
			t.Fatalf("standby did not take over after the wait: %d", newInc)
		}
		b.agent.beat(t.Context())
		if role, _ := b.role(); role != "writer" {
			t.Fatalf("new holder did not become writer: %s", role)
		}
		a.clock.advance(a.agent.cfg.Heartbeat)
		a.agent.beat(t.Context())
		if role, current := a.role(); role != "fenced" || current != 0 || a.fences.Load() != 1 {
			t.Fatalf("old holder kept authority: %s %d fences=%d", role, current, a.fences.Load())
		}
	})

	t.Run("HeartbeatAfterObservationAbortsTakeover", func(t *testing.T) {
		a, b := pair(t, testConfig(t, "a", endpoint), testConfig(t, "b", endpoint))
		_, inc := a.role()
		wait := b.agent.cfg.TakeoverWait
		b.poll(t)
		b.pollFor(t, wait-pollInterval)
		b.clock.advance(pollInterval)
		stale := b.read(t) // read after the full wait, reconciled late
		a.clock.advance(a.agent.cfg.Heartbeat)
		if !a.agent.beat(t.Context()) {
			t.Fatal("heartbeat failed")
		}
		b.agent.reconcile(t.Context(), stale)
		if _, current := b.role(); current != 0 {
			t.Fatalf("a heartbeat after the observation did not abort the takeover: %d", current)
		}
		if role, current := a.role(); role != "writer" || current != inc {
			t.Fatalf("writer lost authority: %s %d", role, current)
		}
		// The new heartbeat restarts the wait from B's first read of it.
		b.poll(t)
		b.pollFor(t, wait-time.Nanosecond)
		if _, current := b.role(); current != 0 {
			t.Fatalf("standby did not restart its wait: %d", current)
		}
		b.clock.advance(time.Nanosecond)
		b.poll(t)
		if _, current := b.role(); current <= inc {
			t.Fatalf("standby did not take over after the restarted wait: %d", current)
		}
	})

	t.Run("ReleaseAllowsImmediateTakeover", func(t *testing.T) {
		process := exec.Command("sh", "-c", "exec sleep 60")
		if err := process.Start(); err != nil {
			t.Fatal(err)
		}
		shutdown := sync.OnceFunc(func() {
			_ = process.Process.Kill()
			_ = process.Wait()
		})
		t.Cleanup(shutdown)
		cfgA, cfgB := configs(t, endpoint)
		a := newNodeAgent(t, cfgA, process.Process.Pid)
		b := newNodeAgent(t, cfgB, os.Getpid())
		a.arm(t)
		b.agent.sampleProxy(t.Context())
		_, inc := a.role()
		b.poll(t)
		_ = a.conn.Close()
		shutdown()
		a.http.Close()
		waitDisconnected(t, a.agent.proxy)
		a.agent.sampleProxy(t.Context())
		if a.fences.Load() != 1 {
			t.Fatal("proxy death did not fence before the release")
		}
		a.agent.releases.Wait()
		a.assertReleased(t, inc)
		before := b.clock.Now()
		b.poll(t)
		if _, current := b.role(); current <= inc || b.clock.Now() != before {
			t.Fatalf("standby did not take over a released incarnation at once: %d", current)
		}
	})

	t.Run("AmbiguousHeartbeatNeverExtendsDeadline", func(t *testing.T) {
		proxy := newFaultProxy(t, endpoint)
		cfgA, cfgB := configs(t, proxy.endpoint())
		cfgB.Etcd.Endpoints = []string{endpoint}
		a, b := pair(t, cfgA, cfgB)
		_, inc := a.role()
		_, _, until := a.agent.Snapshot()
		wait := b.agent.cfg.TakeoverWait
		b.poll(t)
		first := b.agent.observed
		b.pollFor(t, wait-pollInterval)

		a.clock.advance(a.agent.cfg.Heartbeat)
		proxy.hold()
		short, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
		ok := a.agent.beat(short)
		cancel()
		proxy.resume()
		if ok {
			t.Fatal("a heartbeat without a reply was reported as confirmed")
		}
		var late authorityRead
		eventually(t, "the unconfirmed heartbeat to commit", func() bool {
			late = b.read(t)
			return beatMod(late) > first.beat
		})
		if _, _, deadline := a.agent.Snapshot(); deadline != until {
			t.Fatalf("an unconfirmed heartbeat moved the deadline from %d to %d", until, deadline)
		}
		// The late commit restarts B's wait, so it can only delay a takeover.
		b.agent.reconcile(t.Context(), late)
		b.pollFor(t, pollInterval)
		if _, current := b.role(); current != 0 {
			t.Fatalf("standby took over despite a newer heartbeat: %d", current)
		}
		if b.agent.observed.since != late.at {
			t.Fatalf("standby wait did not restart at its first read of the late heartbeat")
		}
		a.assertOwner(t, inc)
	})

	t.Run("LateHeartbeatReplyIsIgnored", func(t *testing.T) {
		proxy := newFaultProxy(t, endpoint)
		cfgA, cfgB := configs(t, proxy.endpoint())
		cfgB.Etcd.Endpoints = []string{endpoint}
		a, b := pair(t, cfgA, cfgB)
		_, inc := a.role()
		_, _, until := a.agent.Snapshot()
		committed := beatMod(b.read(t))

		a.clock.advance(100 * time.Millisecond)
		proxy.hold()
		done := make(chan bool, 1)
		go func() { done <- a.agent.beat(context.WithoutCancel(t.Context())) }()
		eventually(t, "the held heartbeat to commit", func() bool { return beatMod(b.read(t)) > committed })
		// The reply arrives SelfFence after the send.
		a.clock.advance(a.agent.cfg.SelfFence)
		proxy.resume()
		if !<-done {
			t.Fatal("the late heartbeat reply was not a confirmed success")
		}
		a.agent.mu.Lock()
		deadline := a.agent.deadline
		a.agent.mu.Unlock()
		if deadline != until {
			t.Fatalf("a reply after SelfFence moved the deadline from %d to %d", until, deadline)
		}
		a.agent.publish()
		if role, current := a.role(); role != "fenced" || current != inc || a.fences.Load() != 1 {
			t.Fatalf("writer did not fence at its old deadline: %s %d fences=%d", role, current, a.fences.Load())
		}
	})

	t.Run("QuorumLossFencesWithoutTakeover", func(t *testing.T) {
		proxy := newFaultProxy(t, endpoint)
		cfgA, cfgB := configs(t, proxy.endpoint())
		a, b := pair(t, cfgA, cfgB)
		direct := testStore(t, testConfig(t, "a", endpoint))
		_, inc := a.role()
		_, _, until := a.agent.Snapshot()
		b.poll(t)

		proxy.cut()
		a.clock.advance(a.agent.cfg.Heartbeat)
		short, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		defer cancel()
		if a.agent.beat(short) {
			t.Fatal("heartbeat succeeded without etcd")
		}
		b.clock.advance(pollInterval)
		b.agent.reconcile(t.Context(), b.readWithin(t, 200*time.Millisecond))
		if reasons := b.agent.Status().EligibilityReasons; !slices.Contains(reasons, "etcd_unavailable") {
			t.Fatalf("standby did not report the outage: %v", reasons)
		}
		a.clock.now.Store(until)
		a.agent.publish()
		if role, current := a.role(); role != "fenced" || current != inc || a.fences.Load() != 1 {
			t.Fatalf("writer did not fence at its deadline: %s %d fences=%d", role, current, a.fences.Load())
		}
		// The outage outlasts the takeover wait on B's clock.
		b.clock.advance(b.agent.cfg.TakeoverWait + time.Second)
		b.agent.reconcile(t.Context(), b.readWithin(t, 200*time.Millisecond))

		proxy.restore()
		eventually(t, "B to read etcd again", func() bool {
			sample := b.read(t)
			if sample.err != nil {
				return false
			}
			b.agent.reconcile(t.Context(), sample)
			return true
		})
		if _, current := b.role(); current != 0 {
			t.Fatalf("standby took over on its first read after the outage: %d", current)
		}
		eventually(t, "A to heartbeat again", func() bool { return a.agent.beat(t.Context()) })
		if role, current := a.role(); role != "writer" || current != inc {
			t.Fatalf("writer did not resume its incarnation: %s %d", role, current)
		}
		b.pollFor(t, pollInterval)
		if _, current := b.role(); current != 0 {
			t.Fatalf("standby took over a live writer: %d", current)
		}
		if owner := readStore(t, direct).owner; owner == nil || owner.ModRevision != inc {
			t.Fatalf("authority changed during the outage: %+v", owner)
		}
	})

	t.Run("ReadGapKeepsTakeoverDeadline", func(t *testing.T) {
		// B cannot read etcd for a while, as during the election after the
		// holder's site died. B keeps the wait from the last heartbeat it saw,
		// so the election overlaps the wait, but it leaves a live incumbent at
		// least observeGap after its reads resume. A stays silent throughout.
		wait := testConfig(t, "b", endpoint).TakeoverWait
		for _, tc := range []struct {
			name     string
			gap      time.Duration
			takeover time.Duration // after B's last read before the gap
		}{
			{"Election", 2 * time.Second, wait},
			{"LongOutage", wait, wait + observeGap},
		} {
			t.Run(tc.name, func(t *testing.T) {
				proxy := newFaultProxy(t, endpoint)
				cfgB := testConfig(t, "b", proxy.endpoint())
				a, b := pair(t, testConfig(t, "a", endpoint), cfgB)
				_, inc := a.role()
				b.poll(t)
				proxy.cut()
				// Failed reads change nothing. One is enough, and a short real
				// outage keeps the client's reconnect backoff short.
				b.clock.advance(tc.gap)
				if sample := b.readWithin(t, 200*time.Millisecond); sample.err == nil {
					t.Fatal("read succeeded without etcd")
				}
				proxy.restore()
				eventually(t, "B to read etcd again", func() bool {
					sample := b.read(t)
					if sample.err != nil {
						return false
					}
					b.agent.reconcile(t.Context(), sample)
					return true
				})
				b.pollFor(t, tc.takeover-tc.gap-time.Nanosecond)
				if _, current := b.role(); current != 0 {
					t.Fatalf("standby acquired before %v: %d", tc.takeover, current)
				}
				b.clock.advance(time.Nanosecond)
				b.poll(t)
				if _, current := b.role(); current <= inc {
					t.Fatalf("standby did not take over at %v: %d", tc.takeover, current)
				}
			})
		}
	})

	t.Run("ClockDrift", func(t *testing.T) {
		// A's clock runs slow and B's runs fast. B reads A's last heartbeat at
		// the instant A sent it, the worst case. B waits at least
		// MinTakeoverWait for A's self_fence at the larger of both rate
		// bounds, whatever its own takeover_wait says.
		minimum := config.MinTakeoverWait(4*time.Second, 1e-3)
		for _, tc := range []struct {
			name       string
			drift      int64 // each clock's rate error, in ppm
			writerPPM  int64
			standbyPPM int64
			wait       time.Duration // B's takeover_wait
			overlap    bool
		}{
			{"MinimumWait", 1000, 1000, 1000, minimum, false},
			{"DefaultWait", 1000, 1000, 1000, 5 * time.Second, false},
			// A takeover_wait below the minimum cannot shorten the wait.
			{"ShortWaitRaisedToMinimum", 1000, 1000, 1000, 4 * time.Second, false},
			// The bound is tight: clocks outside it overlap.
			{"RateAboveBound", 5000, 1000, 1000, minimum, true},
			// The writer's larger bound, carried in its heartbeat, covers it.
			{"WriterRateRaisesWait", 5000, 5000, 1000, minimum, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var real atomic.Int64
				real.Store(int64(time.Second))
				cfgA, cfgB := configs(t, endpoint)
				cfgA.MaxClockRatePPM, cfgB.MaxClockRatePPM = tc.writerPPM, tc.standbyPPM
				cfgB.TakeoverWait = tc.wait
				a := newNodeAgent(t, cfgA, os.Getpid())
				b := newNodeAgent(t, cfgB, os.Getpid())
				a.agent.clock = &driftClock{real: &real, num: 1e6 - tc.drift, den: 1e6}
				b.agent.clock = &driftClock{real: &real, num: 1e6 + tc.drift, den: 1e6}
				a.arm(t)
				b.agent.sampleProxy(t.Context())
				_, _, until := a.agent.Snapshot()
				b.poll(t)
				const step = 10 * time.Millisecond
				for {
					if _, current := b.role(); current != 0 {
						break
					}
					if real.Add(int64(step)) > int64(20*time.Second) {
						t.Fatal("standby never took over")
					}
					a.agent.publish()
					b.poll(t)
				}
				// A's proxy may admit until FenceSlack after A's local deadline.
				margin := time.Duration(a.agent.clock.Now() - (until + int64(config.FenceSlack)))
				t.Logf("takeover wait %v: B acquired %v after A's fence plus slack (A's clock)", tc.wait, margin)
				if overlap := margin < 0; overlap != tc.overlap {
					t.Fatalf("overlap=%v, want %v (margin %v)", overlap, tc.overlap, margin)
				}
			})
		}
	})
}
