package authority

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.etcd.io/etcd/api/v3/mvccpb"
	clientv3 "go.etcd.io/etcd/client/v3"

	"github.com/router-for-me/CLIProxyAPI/v8/ha/internal/clock"
	"github.com/router-for-me/CLIProxyAPI/v8/ha/internal/config"
)

// logBuffer collects slog output from concurrent goroutines.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func captureLogs(t *testing.T) *logBuffer {
	t.Helper()
	logs := &logBuffer{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return logs
}

func (f *proxyAgent) setDiscipline(d clock.Discipline, err error) {
	f.agent.mu.Lock()
	f.agent.discipline = func() (clock.Discipline, error) { return d, err }
	f.agent.mu.Unlock()
}

func TestRunHeartbeatsCadence(t *testing.T) {
	cfg := config.Config{Heartbeat: 250 * time.Millisecond, Retry: 100 * time.Millisecond}
	start := time.Unix(0, 0)
	now := start
	beats := []struct {
		ok   bool
		took time.Duration
	}{
		{true, 100 * time.Millisecond}, // next one Heartbeat after this one started
		{false, 50 * time.Millisecond}, // failed or unknown: Retry after it ended
		{true, 300 * time.Millisecond}, // slower than Heartbeat: next one at once
		{true, 0},
	}
	var waits, starts []time.Duration
	n := 0
	beat := func(context.Context) bool {
		starts = append(starts, now.Sub(start))
		b := beats[n]
		n++
		now = now.Add(b.took)
		return b.ok
	}
	wait := func(_ context.Context, d time.Duration) bool {
		waits = append(waits, d)
		now = now.Add(max(d, 0))
		return n < len(beats)
	}
	runHeartbeats(t.Context(), cfg, beat, wait, func() time.Time { return now })
	ms := time.Millisecond
	if want := []time.Duration{150 * ms, 100 * ms, -50 * ms, 250 * ms}; !slices.Equal(waits, want) {
		t.Fatalf("waits %v, want %v", waits, want)
	}
	if want := []time.Duration{0, 250 * ms, 400 * ms, 700 * ms}; !slices.Equal(starts, want) {
		t.Fatalf("heartbeats started at %v, want %v", starts, want)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	runHeartbeats(ctx, cfg, func(context.Context) bool {
		t.Fatal("heartbeat after cancel")
		return false
	}, wait, time.Now)
}

func TestTakeoverWaitFromHeartbeat(t *testing.T) {
	a := &Agent{cfg: config.Config{SelfFence: 4 * time.Second, TakeoverWait: 5 * time.Second, MaxClockRatePPM: 1000}}
	beat := func(value string) *mvccpb.KeyValue { return &mvccpb.KeyValue{Value: []byte(value), ModRevision: 7} }
	for _, tc := range []struct {
		name string
		kv   *mvccpb.KeyValue
		want time.Duration
	}{
		{"NoHeartbeat", nil, 5 * time.Second},
		{"LegacyHeartbeat", beat(`{"holder":"a","incarnation":3}`), 5 * time.Second},
		{"Unreadable", beat(`{`), 5 * time.Second},
		{"LongerSelfFence", beat(`{"self_fence_ns":8000000000,"max_clock_rate_ppm":1000}`), config.MinTakeoverWait(8*time.Second, 1e-3)},
		{"LargerRate", beat(`{"self_fence_ns":4000000000,"max_clock_rate_ppm":100000}`), config.MinTakeoverWait(4*time.Second, 0.1)},
		{"RateCapped", beat(`{"self_fence_ns":4000000000,"max_clock_rate_ppm":999999999}`), config.MinTakeoverWait(4*time.Second, 0.1)},
		{"SelfFenceCapped", beat(`{"self_fence_ns":9000000000000000000}`), config.MinTakeoverWait(time.Hour, 1e-3)},
		{"ShorterIsIgnored", beat(`{"self_fence_ns":1000000000,"max_clock_rate_ppm":200}`), 5 * time.Second},
	} {
		if got := a.takeoverWait(tc.kv); got != tc.want {
			t.Errorf("%s: wait %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestReconnectBackoffFitsReadGap(t *testing.T) {
	// After a quorum loss heals, a standby must read etcd again within
	// observeGap, or it gives up the wait it already served.
	b := reconnect.Backoff
	if worst := time.Duration(float64(b.MaxDelay) * (1 + b.Jitter)); worst >= observeGap {
		t.Fatalf("reconnect backoff can reach %v, not below the read gap grace %v", worst, observeGap)
	}
}

func TestHeartbeatGuards(t *testing.T) {
	endpoint := embeddedEtcd(t)

	t.Run("LeaseHolderIsNeverTakenOver", func(t *testing.T) {
		b := newNodeAgent(t, testConfig(t, "b", endpoint), os.Getpid())
		store := b.agent.store
		lease, err := store.client.Grant(t.Context(), 5)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = store.client.Put(t.Context(), store.key(authorityKey), jsonValue(Holder{Node: "a"}), clientv3.WithLease(lease.ID)); err != nil {
			t.Fatal(err)
		}
		renewals, err := store.client.KeepAlive(t.Context(), lease.ID)
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			for range renewals {
			}
		}()
		// The transaction refuses even a takeover that compares the current
		// authority and heartbeat revisions.
		observed := readStore(t, store)
		state := testCampaign(t, store)
		if rev, errAcquire := store.acquire(t.Context(), state, store.propose(state, observed.owner.ModRevision, beatMod(observed))); rev != 0 || errAcquire != nil {
			t.Fatalf("took over a lease-backed key: %d %v", rev, errAcquire)
		}
		// The agent does not campaign however long the lease holder renews.
		b.agent.sampleProxy(t.Context())
		b.poll(t)
		b.pollFor(t, 3*b.agent.cfg.TakeoverWait)
		if _, current := b.role(); current != 0 {
			t.Fatalf("standby took over a lease holder: %d", current)
		}
		if reasons := b.agent.Status().EligibilityReasons; !slices.Contains(reasons, "lease_holder") {
			t.Fatalf("standby did not report the lease holder: %v", reasons)
		}
		if owner := readStore(t, store).owner; owner == nil || owner.Lease != int64(lease.ID) {
			t.Fatalf("lease holder lost its key: %+v", owner)
		}
		// Only the key's deletion frees authority, and then at once.
		if _, err = store.client.Delete(t.Context(), store.key(authorityKey)); err != nil {
			t.Fatal(err)
		}
		b.poll(t)
		if _, current := b.role(); current == 0 {
			t.Fatal("standby did not acquire the deleted key")
		}
	})

	t.Run("WriterSelfFenceSetsStandbyWait", func(t *testing.T) {
		// A rolled out a longer self_fence than B's takeover_wait covers.
		cfgA := testConfig(t, "a", endpoint)
		cfgA.SelfFence, cfgA.TakeoverWait = 8*time.Second, 9*time.Second
		a, b := pair(t, cfgA, testConfig(t, "b", endpoint))
		_, inc := a.role()
		wait := config.MinTakeoverWait(cfgA.SelfFence, 1e-3)
		if wait <= b.agent.cfg.TakeoverWait {
			t.Fatalf("fixture: %v does not exceed B's own wait", wait)
		}
		b.poll(t)
		b.pollFor(t, wait-time.Nanosecond)
		if _, current := b.role(); current != 0 {
			t.Fatalf("standby used its own takeover_wait for a longer self_fence: %d", current)
		}
		b.clock.advance(time.Nanosecond)
		b.poll(t)
		if _, current := b.role(); current <= inc {
			t.Fatalf("standby did not take over after the writer's wait: %d", current)
		}
	})

	t.Run("DeletedKey", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			released bool
		}{{"LiveHeartbeatWaits", false}, {"ReleasedIsFreeAtOnce", true}} {
			t.Run(tc.name, func(t *testing.T) {
				a, b := pair(t, testConfig(t, "a", endpoint), testConfig(t, "b", endpoint))
				_, inc := a.role()
				if tc.released {
					if applied, err := a.agent.store.release(t.Context(), inc); !applied || err != nil {
						t.Fatal(applied, err)
					}
				}
				b.poll(t)
				if _, err := b.agent.store.client.Delete(t.Context(), b.agent.store.key(authorityKey)); err != nil {
					t.Fatal(err)
				}
				b.poll(t)
				if tc.released {
					if _, current := b.role(); current <= inc {
						t.Fatalf("standby did not take over a released, deleted key at once: %d", current)
					}
					return
				}
				// Someone deleted a live writer's key. Its heartbeat still counts.
				b.pollFor(t, b.agent.cfg.TakeoverWait-time.Nanosecond)
				if _, current := b.role(); current != 0 {
					t.Fatalf("standby acquired a deleted key before the takeover wait: %d", current)
				}
				b.clock.advance(time.Nanosecond)
				b.poll(t)
				if _, current := b.role(); current <= inc {
					t.Fatalf("standby did not acquire after the takeover wait: %d", current)
				}
			})
		}
	})

	t.Run("HangBeforeDeadline", func(t *testing.T) {
		for _, shutdown := range []bool{false, true} {
			name := "ReleasesAfterDeadline"
			if shutdown {
				name = "ShutdownTakesOverOwedRelease"
			}
			t.Run(name, func(t *testing.T) {
				cfg := testConfig(t, "a", endpoint)
				cfg.Proxy.HangThreshold = time.Second
				f := newNodeAgent(t, cfg, os.Getpid())
				f.arm(t)
				_, inc, until := f.agent.Snapshot()
				_ = f.conn.Close()
				waitDisconnected(t, f.agent.proxy)
				f.agent.sampleProxy(t.Context())
				f.clock.advance(cfg.Proxy.HangThreshold)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				f.agent.sampleProxy(ctx)
				if role, current := f.role(); role != "fenced" || current != 0 {
					t.Fatalf("hang did not clear the epoch: %s %d", role, current)
				}
				if f.clock.Now() >= until {
					t.Fatal("fixture: the hang must fire before the published deadline")
				}
				// A hung proxy keeps its gates open until its last deadline.
				if got := f.releasedIncarnation(t); got != 0 {
					t.Fatalf("released %d before the proxy's last deadline", got)
				}
				if shutdown {
					cancel()
					f.agent.releases.Wait()
					if got := f.releasedIncarnation(t); got != 0 {
						t.Fatalf("canceled release applied: %d", got)
					}
					f.clock.now.Store(until)
					if err := f.agent.Shutdown(t.Context()); err != nil {
						t.Fatal(err)
					}
				} else {
					f.clock.now.Store(until)
					f.agent.releases.Wait()
				}
				f.assertReleased(t, inc)
			})
		}
	})

	t.Run("ReleaseRetriesUntilApplied", func(t *testing.T) {
		proxy := newFaultProxy(t, endpoint)
		f := newNodeAgent(t, testConfig(t, "a", proxy.endpoint()), os.Getpid())
		f.arm(t)
		_, inc, _ := f.agent.Snapshot()
		direct := testStore(t, testConfig(t, "a", endpoint))
		logs := captureLogs(t)
		proxy.cut()
		done := make(chan error, 1)
		go func() { done <- f.agent.releaseFenced(t.Context(), inc) }()
		eventually(t, "a failed release", func() bool { return strings.Contains(logs.String(), "authority_release_failed") })
		select {
		case err := <-done:
			t.Fatalf("release gave up: %v", err)
		default:
		}
		if got := readStore(t, direct).releasedIncarnation(); got != 0 {
			t.Fatalf("release applied without etcd: %d", got)
		}
		proxy.restore()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if got := readStore(t, direct).releasedIncarnation(); got != inc {
			t.Fatalf("retried release did not apply: %d", got)
		}
	})

	t.Run("ReleaseSurvivesLateHeartbeat", func(t *testing.T) {
		a, b := pair(t, testConfig(t, "a", endpoint), testConfig(t, "b", endpoint))
		_, inc := a.role()
		b.poll(t)
		// A fenced and released, then a heartbeat it sent earlier commits.
		if applied, err := a.agent.store.release(t.Context(), inc); !applied || err != nil {
			t.Fatal(applied, err)
		}
		if ok, err := a.agent.store.heartbeat(t.Context(), inc); !ok || err != nil {
			t.Fatal(ok, err)
		}
		before := b.clock.Now()
		b.poll(t)
		if _, current := b.role(); current <= inc || b.clock.Now() != before {
			t.Fatalf("a late heartbeat hid the release: %d", current)
		}
	})

	t.Run("WithdrawSettlesPendingAcquisition", func(t *testing.T) {
		proxy := newFaultProxy(t, endpoint)
		f := newNodeAgent(t, testConfig(t, "a", proxy.endpoint()), os.Getpid())
		f.agent.sampleProxy(t.Context())
		direct := testStore(t, testConfig(t, "a", endpoint))
		store := f.agent.store
		state := testCampaign(t, store)
		candidate := store.propose(state, 0, 0)
		// reconcile records a proposal as pending before it sends it.
		f.agent.mu.Lock()
		f.agent.pending = &candidate
		f.agent.mu.Unlock()
		proxy.hold()
		short, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
		rev, err := store.acquire(short, state, candidate)
		cancel()
		proxy.resume()
		if err == nil {
			t.Fatalf("held acquisition got a reply: %d", rev)
		}
		var won int64
		eventually(t, "the held acquisition to commit", func() bool {
			if owner := readStore(t, direct).owner; owner != nil {
				won = owner.ModRevision
			}
			return won != 0
		})
		if err = f.agent.Shutdown(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := readStore(t, direct).releasedIncarnation(); got != won {
			t.Fatalf("withdraw did not release the settled acquisition %d: %d", won, got)
		}
	})

	t.Run("ClockRateGuard", func(t *testing.T) {
		logs := captureLogs(t)
		f := newProxyAgent(t, endpoint, os.Getpid())
		// A 1000 ppm slew plus the oscillator allowance exceeds 1000 ppm.
		f.setDiscipline(clock.Discipline{Tick: 10010}, nil)
		f.agent.sampleProxy(t.Context())
		f.poll(t)
		if _, current := f.role(); current != 0 {
			t.Fatalf("campaigned without a clock rate bound: %d", current)
		}
		if reasons := f.agent.Status().EligibilityReasons; !slices.Contains(reasons, "clock_rate_unbounded") {
			t.Fatalf("missing clock reason: %v", reasons)
		}
		f.setDiscipline(clock.Discipline{Tick: 10000}, nil)
		f.poll(t)
		f.agent.beat(t.Context())
		if role, _ := f.role(); role != "writer" {
			t.Fatalf("did not become writer with a bounded clock: %s", role)
		}
		_, _, until := f.agent.Snapshot()
		committed := beatMod(f.read(t))

		f.setDiscipline(clock.Discipline{}, errors.New("fixture: adjtimex unavailable"))
		f.clock.advance(f.agent.cfg.Heartbeat)
		if f.agent.beat(t.Context()) {
			t.Fatal("heartbeat reported success without a clock rate bound")
		}
		if got := beatMod(f.read(t)); got != committed {
			t.Fatal("wrote a heartbeat without a clock rate bound")
		}
		if _, _, deadline := f.agent.Snapshot(); deadline != until {
			t.Fatalf("extended the deadline without a clock rate bound: %d to %d", until, deadline)
		}
		if reasons := f.agent.Status().EligibilityReasons; !slices.Contains(reasons, "clock_rate_unavailable") {
			t.Fatalf("missing clock reason: %v", reasons)
		}
		f.setDiscipline(clock.Discipline{Tick: 10000}, nil)
		if !f.agent.beat(t.Context()) {
			t.Fatal("heartbeat failed after the clock recovered")
		}
		if _, _, deadline := f.agent.Snapshot(); deadline <= until {
			t.Fatal("deadline not extended after the clock recovered")
		}
		for _, event := range []string{`"msg":"clock_rate_exceeded"`, `"msg":"clock_rate_restored"`} {
			if !strings.Contains(logs.String(), event) {
				t.Fatalf("missing log %s", event)
			}
		}
	})
}
