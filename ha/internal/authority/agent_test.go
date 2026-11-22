package authority

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	clientv3 "go.etcd.io/etcd/client/v3"
	"go.etcd.io/etcd/server/v3/embed"

	"github.com/router-for-me/CLIProxyAPI/v8/ha/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/ha/internal/gateway"
	"github.com/router-for-me/CLIProxyAPI/v8/ha/internal/ipc"
)

type fakeClock struct{ now atomic.Int64 }

func (c *fakeClock) Now() int64              { return c.now.Load() }
func (c *fakeClock) advance(d time.Duration) { c.now.Add(int64(d)) }

func embeddedEtcd(t *testing.T) string {
	t.Helper()
	cfg := embed.NewConfig()
	// These fixtures exercise the protocol without depending on shared disk fsync latency.
	cfg.UnsafeNoFsync = true
	cfg.Dir = t.TempDir()
	cfg.LogLevel = "error"
	loopback := url.URL{Scheme: "http", Host: "127.0.0.1:0"}
	cfg.ListenPeerUrls, cfg.AdvertisePeerUrls = []url.URL{loopback}, []url.URL{loopback}
	cfg.ListenClientUrls, cfg.AdvertiseClientUrls = []url.URL{loopback}, []url.URL{loopback}
	cfg.InitialCluster = cfg.InitialClusterFromName(cfg.Name)
	server, err := embed.StartEtcd(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(server.Close)
	select {
	case <-server.Server.ReadyNotify():
	case <-t.Context().Done():
		t.Fatal(t.Context().Err())
	case <-time.After(10 * time.Second):
		t.Fatal("embedded etcd did not become ready")
	}
	return "http://" + server.Clients[0].Addr().String()
}

func testConfig(t *testing.T, node string, endpoints ...string) config.Config {
	t.Helper()
	return config.Config{
		Node: node, Prefix: "/wp1-test/" + t.Name() + "/", Etcd: config.Etcd{Endpoints: endpoints},
		ConfigHash: "fixture", LeaseTTL: 5, CallTimeout: 2 * time.Second,
		Renew: 500 * time.Millisecond, SelfFence: 4 * time.Second, Mode: "enforce",
		Proxy: config.Proxy{HangThreshold: 5 * time.Second},
	}
}

func testStore(t *testing.T, cfg config.Config) *Store {
	t.Helper()
	store, err := NewStore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	return store
}

func testGrant(t *testing.T, store *Store) clientv3.LeaseID {
	t.Helper()
	lease, err := store.grant(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return lease
}

func testCampaign(t *testing.T, store *Store) campaignState {
	t.Helper()
	state, err := store.campaign(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return state
}

func testAcquire(t *testing.T, store *Store) (clientv3.LeaseID, int64) {
	t.Helper()
	lease, state := testGrant(t, store), testCampaign(t, store)
	inc, err := store.acquire(t.Context(), state, store.propose(lease, state))
	if err != nil || inc == 0 {
		t.Fatalf("acquire: incarnation=%d err=%v", inc, err)
	}
	return lease, inc
}

func TestAuthority(t *testing.T) {
	endpoint := embeddedEtcd(t)
	t.Run("AcquireRace", func(t *testing.T) {
		a, b := testStore(t, testConfig(t, "a", endpoint)), testStore(t, testConfig(t, "b", endpoint))
		agents := []*Store{a, b}
		type result struct {
			rev int64
			err error
		}
		start := make(chan struct{})
		finished := make(chan result, len(agents))
		for _, agent := range agents {
			state, lease := testCampaign(t, agent), testGrant(t, agent)
			go func() {
				<-start
				rev, err := agent.acquire(t.Context(), state, agent.propose(lease, state))
				finished <- result{rev, err}
			}()
		}
		close(start)
		r1, r2 := <-finished, <-finished
		if (r1.rev == 0) == (r2.rev == 0) || r1.err != nil || r2.err != nil {
			t.Fatalf("want one winner, got %+v and %+v", r1, r2)
		}
		view, err := a.Transfer(t.Context())
		if err != nil || view.Incarnation != max(r1.rev, r2.rev) || view.Acquired.Mod != view.Incarnation {
			t.Fatalf("acquisition marker must share the winning incarnation: %+v %v", view, err)
		}
		if state := testCampaign(t, b); state.seq.Value != 1 || state.hashes.Value.Active != "fixture" {
			t.Fatalf("unexpected sequence or config: %+v", state)
		}
	})
	t.Run("FencingComparesAndLateTransfer", func(t *testing.T) {
		a, b := testStore(t, testConfig(t, "a", endpoint)), testStore(t, testConfig(t, "b", endpoint))
		lease, inc := testAcquire(t, a)
		prepared, err := a.Prepare(t.Context(), Attempt{ID: "first", From: "a", FromIncarnation: inc, To: "b"})
		if err != nil {
			t.Fatal(err)
		}
		committed, err := a.Commit(t.Context(), prepared)
		if err != nil {
			t.Fatal(err)
		}
		pending := testCampaign(t, b)
		targetLease := testGrant(t, b)
		if _, errCancel := a.CancelCommitted(t.Context(), committed); errCancel != nil {
			t.Fatal(errCancel)
		}
		rev, err := b.acquire(t.Context(), pending, b.propose(targetLease, pending))
		if err != nil || rev != 0 {
			t.Fatalf("late directed transfer: incarnation=%d err=%v", rev, err)
		}
		state := testCampaign(t, a)
		newInc, err := a.acquire(t.Context(), state, a.propose(lease, state))
		if err != nil || newInc <= inc {
			t.Fatalf("reacquire: incarnation=%d err=%v", newInc, err)
		}
		// Compare the old incarnation even when the attempt revision matches.
		// This fixture writes a stale preparation as if a delayed source read it.
		kv, err := a.client.Put(t.Context(), a.key(handoverKey), jsonValue(prepared.Value))
		if err != nil {
			t.Fatal(err)
		}
		stale := prepared
		prepared.Mod = kv.Header.Revision
		if _, errCommit := a.Commit(t.Context(), prepared); errCommit != ErrConflict {
			t.Fatalf("old incarnation was not fenced: %v", errCommit)
		}
		if _, errCancel := a.CancelPrepared(t.Context(), stale); errCancel != ErrConflict {
			t.Fatalf("stale revision cancelled preparation: %v", errCancel)
		}
		if _, errCancel := a.CancelPrepared(t.Context(), prepared); errCancel != nil {
			t.Fatalf("could not cancel the exact preparation after a change of authority: %v", errCancel)
		}
		if current, errRead := a.authority(t.Context()); errRead != nil || current == nil || current.CreateRevision != newInc {
			t.Fatalf("new holder was touched: %v %v", current, errRead)
		}
	})
	t.Run("DirectedAcquire", func(t *testing.T) {
		a, b := testStore(t, testConfig(t, "a", endpoint)), testStore(t, testConfig(t, "b", endpoint))
		lease, inc := testAcquire(t, a)
		prepared, err := a.Prepare(t.Context(), Attempt{ID: "directed", From: "a", FromIncarnation: inc, To: "b"})
		if err != nil {
			t.Fatal(err)
		}
		committed, err := a.Commit(t.Context(), prepared)
		if err != nil {
			t.Fatal(err)
		}
		state := testCampaign(t, a)
		if _, errAcquire := a.acquire(t.Context(), state, a.propose(lease, state)); errAcquire == nil {
			t.Fatal("source campaigned during a committed transfer")
		}
		_, target := testAcquire(t, b)
		view, err := b.Transfer(t.Context())
		if err != nil || view.Incarnation != target || view.Attempt.Mod != 0 ||
			view.Acquired.Mod != target || view.Acquired.Value.AttemptID != "directed" {
			t.Fatalf("target did not consume the attempt atomically: %+v %v", view, err)
		}
		if _, errCancel := a.CancelCommitted(t.Context(), committed); errCancel != ErrConflict {
			t.Fatalf("source cancelled an acquired transfer: %v", errCancel)
		}
	})
	t.Run("RenewWithDeadEndpoint", func(t *testing.T) {
		dead, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer dead.Close()
		store := testStore(t, testConfig(t, "a", endpoint, "http://"+dead.Addr().String()))
		lease := testGrant(t, store)
		c := &fakeClock{}
		c.advance(time.Second)
		if result := store.renew(t.Context(), lease, c); result.err != nil || result.sent != c.Now() {
			t.Fatalf("healthy endpoint could not renew lease: %+v", result)
		}
		// The second endpoint never sends gRPC responses, but it must still
		// receive a connection while the successful one is free to win.
		tcp := dead.(*net.TCPListener)
		_ = tcp.SetDeadline(time.Now().Add(time.Second))
		conn, err := tcp.Accept()
		if err != nil {
			t.Fatal(err)
		}
		_ = conn.Close()
	})
	t.Run("ServerTTLVerification", func(t *testing.T) {
		cfg := testConfig(t, "a", endpoint)
		cfg.LeaseTTL = 1 // etcd's default minimum TTL exceeds one second
		store := testStore(t, cfg)
		if _, err := store.grant(t.Context()); err == nil {
			t.Fatal("accepted a TTL different from the request")
		}
	})
	t.Run("SelfFence", func(t *testing.T) {
		f := newProxyAgent(t, endpoint, os.Getpid())
		f.arm(t)
		_, inc, until := f.agent.Snapshot()
		if inc == 0 || until != f.clock.Now()+int64(f.agent.cfg.SelfFence) {
			t.Fatalf("incorrect deadline %d from send %d", until, f.clock.Now())
		}
		f.clock.advance(f.agent.cfg.SelfFence - 1)
		f.agent.publish()
		if role, _, _ := f.agent.Snapshot(); role != "writer" || f.fences.Load() != 0 {
			t.Fatal("fenced before the boottime deadline")
		}
		f.clock.advance(1)
		f.agent.publish()
		if role, _, until := f.agent.Snapshot(); role != "fenced" || until != 0 || f.fences.Load() != 1 {
			t.Fatalf("did not fence at the exact deadline: %s %d %d", role, until, f.fences.Load())
		}
		f.assertOwner(t, inc) // self-fence by itself does not revoke a lease
	})
	t.Run("SelfFenceClosesGatewayTunnel", func(t *testing.T) {
		f := newProxyAgent(t, endpoint, os.Getpid())
		f.arm(t)
		const grace = 500 * time.Millisecond
		g := gateway.New(gateway.Config{FenceGrace: grace}, f.agent, f.clock.Now)
		f.agent.fence = g.Fence

		ctx, cancel := context.WithCancel(t.Context())
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- g.Serve(ctx, ln) }()
		defer func() {
			cancel()
			if errServe := <-done; errServe != nil {
				t.Error(errServe)
			}
		}()
		upstream, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer upstream.Close()
		client, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()
		_ = client.SetReadDeadline(time.Now().Add(5 * time.Second))
		target := upstream.Addr()
		if _, errWrite := fmt.Fprintf(client, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target); errWrite != nil {
			t.Fatal(errWrite)
		}
		reader := bufio.NewReader(client)
		response, err := http.ReadResponse(reader, &http.Request{Method: http.MethodConnect})
		if err != nil || response.StatusCode != http.StatusOK {
			t.Fatalf("CONNECT: %v %v", response, err)
		}

		// A real agent expiry calls back into Snapshot through the gateway.
		start := time.Now()
		f.clock.advance(f.agent.cfg.SelfFence)
		f.agent.publish()
		if got := g.CountersMap()["open"]; got != 0 {
			t.Fatalf("publish returned with %d open tunnels", got)
		}
		_ = client.SetReadDeadline(start.Add(grace))
		if _, errRead := reader.ReadByte(); errRead != io.EOF {
			t.Fatalf("tunnel did not close within FenceGrace: %v", errRead)
		}
	})
	t.Run("PollBeforeAcquire", func(t *testing.T) {
		f := newProxyAgent(t, endpoint, os.Getpid())
		earlier := f.agent.store.readAuthority(t.Context())
		f.arm(t)
		_, inc, _ := f.agent.Snapshot()
		f.agent.reconcile(t.Context(), earlier)
		if role, current, _ := f.agent.Snapshot(); role != "writer" || current != inc || f.fences.Load() != 0 {
			t.Fatal("an older authority read changed the current incarnation")
		}
	})

	t.Run("ProxyGone", func(t *testing.T) {
		process := exec.Command("sh", "-c", "read -r line")
		input, err := process.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		if errStart := process.Start(); errStart != nil {
			t.Fatal(errStart)
		}
		var stop sync.Once
		shutdown := func() {
			stop.Do(func() {
				_ = input.Close()
				_ = process.Wait()
			})
		}
		t.Cleanup(shutdown)
		f := newProxyAgent(t, endpoint, process.Process.Pid)
		f.arm(t)
		_ = f.conn.Close()
		shutdown()
		f.http.Close()
		waitDisconnected(t, f.agent.proxy)
		f.agent.sampleProxy(t.Context())
		f.assertOwner(t, 0)
		if f.fences.Load() != 1 {
			t.Fatal("proxy death did not fence")
		}
	})
	t.Run("ShutdownRevokesImmediatelyWhenProxyPIDIsGone", func(t *testing.T) {
		process := exec.Command("sh", "-c", "exec sleep 60")
		if err := process.Start(); err != nil {
			t.Fatal(err)
		}
		shutdown := sync.OnceFunc(func() {
			_ = process.Process.Kill()
			_ = process.Wait()
		})
		t.Cleanup(shutdown)
		f := newProxyAgent(t, endpoint, process.Process.Pid)
		f.arm(t)
		_ = f.conn.Close()
		shutdown()
		waitDisconnected(t, f.agent.proxy)
		// No liveness probe has sampled the exit, and boottime has not advanced.
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if err := f.agent.Shutdown(ctx); err != nil {
			t.Fatal(err)
		}
		f.assertOwner(t, 0)
	})

	t.Run("ShutdownWaitsForLastPublishedDeadline", func(t *testing.T) {
		f := newProxyAgent(t, endpoint, os.Getpid())
		f.arm(t)
		_, inc, until := f.agent.Snapshot()
		_ = f.conn.Close()
		waitDisconnected(t, f.agent.proxy)
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- f.agent.Shutdown(ctx) }()
		for f.fences.Load() == 0 {
			select {
			case err := <-done:
				t.Fatalf("shutdown finished before fencing: %v", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			default:
				runtime.Gosched()
			}
		}
		f.assertOwner(t, inc)
		f.clock.now.Store(until)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		f.assertOwner(t, 0)
	})

	t.Run("AuthorityTransitionsAndRevokeErrorsAreLogged", func(t *testing.T) {
		var output bytes.Buffer
		previous := slog.Default()
		slog.SetDefault(slog.New(slog.NewJSONHandler(&output, nil)))
		t.Cleanup(func() { slog.SetDefault(previous) })

		f := newProxyAgent(t, endpoint, os.Getpid())
		f.arm(t)
		_, _, deadline := f.agent.Snapshot()
		f.clock.now.Store(0)
		f.agent.renewLease(t.Context())
		f.agent.renewLease(t.Context())

		f.clock.now.Store(deadline)
		f.agent.publish()
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := f.agent.Shutdown(ctx); err == nil {
			t.Fatal("expected canceled revoke")
		}
		if err := f.agent.Shutdown(t.Context()); err != nil {
			t.Fatal(err)
		}

		counts := make(map[string]int)
		for lines := bufio.NewScanner(&output); lines.Scan(); {
			var entry struct{ Msg, Node, Reason string }
			if err := json.Unmarshal(lines.Bytes(), &entry); err != nil {
				t.Fatal(err)
			}
			if entry.Node != "a" {
				t.Fatalf("node missing from transition: %s", lines.Text())
			}
			if entry.Msg == "authority_transition" {
				counts[entry.Reason]++
			} else {
				counts[entry.Msg]++
			}
		}
		for _, event := range []string{"authority_acquired", "local_deadline", "authority_renew_lost", "authority_revoke_failed", "authority_revoked"} {
			if counts[event] != 1 {
				t.Fatalf("want one %s event, got %d", event, counts[event])
			}
		}
	})

	t.Run("PreparedDrainFrameSurvivesDisconnectBeforeLiveness", func(t *testing.T) {
		f := newProxyAgent(t, endpoint, os.Getpid())
		f.arm(t)
		_, inc, _ := f.agent.Snapshot()
		path := f.conn.RemoteAddr().String()
		_ = f.conn.Close()
		waitDisconnected(t, f.agent.proxy)
		const attempt = "fixture-attempt"
		if _, ok := f.agent.BeginDrain(inc, attempt); ok {
			t.Fatal("started a drain without a live IPC peer")
		}
		conn, err := net.Dial("unix", path)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(time.Second))
		if errHello := json.NewEncoder(conn).Encode(map[string]any{"type": "hello", "proto": 1, "pid": os.Getpid()}); errHello != nil {
			t.Fatal(errHello)
		}
		var frame ipc.Authority
		if errRead := json.NewDecoder(conn).Decode(&frame); errRead != nil {
			t.Fatal(errRead)
		}
		if frame.Role != "fenced" || frame.Admission != "closed" || frame.HandoverAttempt != attempt {
			t.Fatalf("reconnect lost prepared drain state: %+v", frame)
		}
	})

	t.Run("StandbyFrameStaysFresh", func(t *testing.T) {
		f := newProxyAgent(t, endpoint, os.Getpid())
		_ = f.conn.SetReadDeadline(time.Now().Add(time.Second))
		dec := json.NewDecoder(f.conn)
		f.agent.publish()
		var first, next struct {
			Seq uint64
			ipc.Authority
		}
		if err := dec.Decode(&first); err != nil {
			t.Fatal(err)
		}
		f.clock.advance(250 * time.Millisecond)
		f.agent.publish()
		if err := dec.Decode(&next); err != nil {
			t.Fatalf("standby IPC became stale: %v", err)
		}
		if next.Seq <= first.Seq || next.Role != "standby" || next.Admission != "closed" {
			t.Fatalf("unexpected standby heartbeat: %+v", next)
		}
	})

	t.Run("DisconnectedIPCHang", func(t *testing.T) {
		f := newProxyAgent(t, endpoint, os.Getpid())
		f.arm(t)
		_, inc, _ := f.agent.Snapshot()
		_ = f.conn.Close()
		waitDisconnected(t, f.agent.proxy)
		f.agent.sampleProxy(t.Context())
		f.clock.advance(f.agent.cfg.Proxy.HangThreshold - time.Nanosecond)
		f.agent.sampleProxy(t.Context())
		f.assertOwner(t, inc)

		f.clock.advance(time.Nanosecond)
		f.agent.sampleProxy(t.Context())
		f.assertOwner(t, 0)
		if got := f.agent.Status(); !slices.Contains(got.EligibilityReasons, "proxy_hang_cooldown") {
			t.Fatalf("disconnected holder missed cooldown: %+v", got)
		}
	})

	t.Run("ProxyHang", func(t *testing.T) {
		f := newProxyAgent(t, endpoint, os.Getpid())
		f.arm(t)
		_, inc, until := f.agent.Snapshot()
		f.unhealthy.Store(true)
		lastPublished := f.agent.lastPublished
		f.clock.advance(500 * time.Millisecond)
		f.agent.sampleProxy(t.Context())
		f.agent.renewLease(t.Context())
		f.agent.publish()
		if f.agent.lastPublished != lastPublished {
			t.Fatal("a failed liveness probe emitted another writer frame")
		}
		if _, _, deadline := f.agent.Snapshot(); deadline != until {
			t.Fatal("a failed liveness probe extended the deadline")
		}
		f.clock.advance(3500 * time.Millisecond)
		f.agent.publish()
		f.agent.sampleProxy(t.Context())
		f.assertOwner(t, inc)
		if role, _, _ := f.agent.Snapshot(); role != "fenced" {
			t.Fatal("proxy hang did not self-fence")
		}
		f.clock.advance(1500 * time.Millisecond)
		f.agent.sampleProxy(t.Context())
		f.assertOwner(t, 0)
		f.unhealthy.Store(false)
		f.clock.advance(time.Second)
		f.agent.sampleProxy(t.Context())
		f.agent.renewLease(t.Context())
		f.clock.advance(30*time.Second - 1)
		f.agent.sampleProxy(t.Context())
		f.agent.reconcile(t.Context(), f.agent.store.readAuthority(t.Context()))
		f.assertOwner(t, 0)
		f.clock.advance(1)
		f.agent.sampleProxy(t.Context())
		f.agent.reconcile(t.Context(), f.agent.store.readAuthority(t.Context()))
		f.agent.renewLease(t.Context())
		if role, newInc, _ := f.agent.Snapshot(); role != "writer" || newInc <= inc {
			t.Fatalf("recovered proxy not eligible: %s %d", role, newInc)
		}
	})
}

type proxyAgent struct {
	agent     *Agent
	clock     *fakeClock
	conn      net.Conn
	http      *httptest.Server
	unhealthy atomic.Bool
	fences    atomic.Int32
}

func newProxyAgent(t *testing.T, endpoint string, pid int) *proxyAgent {
	t.Helper()
	f := &proxyAgent{clock: &fakeClock{}}
	f.clock.advance(time.Second)
	f.http = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/livez" && f.unhealthy.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(f.http.Close)
	cfg := testConfig(t, "a", endpoint)
	cfg.Proxy.LivezURL = f.http.URL + "/livez"
	cfg.Proxy.StartupzURL = f.http.URL + "/startupz"
	store := testStore(t, cfg)
	// Short socket directories keep the pathname within sockaddr_un.
	dir, err := os.MkdirTemp("", "wp1-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "agent.sock")
	server, err := ipc.Listen(path, cfg.Mode, cfg.CallTimeout)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- server.Serve(ctx) }()
	t.Cleanup(func() {
		cancel()
		if errServe := <-done; errServe != nil {
			t.Error(errServe)
		}
	})
	f.conn, err = net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.conn.Close() })
	if errHello := json.NewEncoder(f.conn).Encode(map[string]any{"type": "hello", "proto": 1, "pid": pid, "version": "fixture"}); errHello != nil {
		t.Fatal(errHello)
	}
	_ = f.conn.SetReadDeadline(time.Now().Add(time.Second))
	var initial ipc.Authority
	if errRead := json.NewDecoder(f.conn).Decode(&initial); errRead != nil || initial.Role != "standby" {
		t.Fatalf("initial IPC authority: %+v %v", initial, errRead)
	}
	_ = f.conn.SetReadDeadline(time.Time{})
	f.agent = NewAgent(cfg, store, f.clock, server, func() { f.fences.Add(1) })
	return f
}

func (f *proxyAgent) arm(t *testing.T) {
	t.Helper()
	f.agent.sampleProxy(t.Context())
	f.agent.renewLease(t.Context())
	f.agent.reconcile(t.Context(), f.agent.store.readAuthority(t.Context()))
	f.agent.renewLease(t.Context())
	if role, _, _ := f.agent.Snapshot(); role != "writer" {
		t.Fatalf("did not become writer: %+v", f.agent.Status())
	}
}

func (f *proxyAgent) assertOwner(t *testing.T, incarnation int64) {
	t.Helper()
	observed, err := f.agent.Revalidate(t.Context())
	if err != nil || observed != incarnation {
		t.Fatalf("want etcd incarnation %d, got %d: %v", incarnation, observed, err)
	}
}

func waitDisconnected(t *testing.T, proxy *ipc.Server) {
	t.Helper()
	timeout := time.After(time.Second)
	for proxy.Peer().Connected {
		select {
		case <-proxy.Changes():
		case <-timeout:
			t.Fatal("proxy connection did not close")
		}
	}
}
