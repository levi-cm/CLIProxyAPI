package handover_test

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.etcd.io/etcd/server/v3/embed"

	"github.com/router-for-me/CLIProxyAPI/v8/ha/internal/authority"
	"github.com/router-for-me/CLIProxyAPI/v8/ha/internal/clock"
	"github.com/router-for-me/CLIProxyAPI/v8/ha/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/ha/internal/handover"
	"github.com/router-for-me/CLIProxyAPI/v8/ha/internal/ipc"
	"github.com/router-for-me/CLIProxyAPI/v8/ha/internal/status"
)

const fixtureToken = "test-admin-token"

func TestAgentHandover(t *testing.T) {
	cfg := embed.NewConfig()
	// These fixtures exercise the protocol without depending on shared disk fsync latency.
	cfg.UnsafeNoFsync = true
	cfg.Dir, cfg.LogLevel = t.TempDir(), "error"
	local := url.URL{Scheme: "http", Host: "127.0.0.1:0"}
	cfg.ListenPeerUrls, cfg.AdvertisePeerUrls = []url.URL{local}, []url.URL{local}
	cfg.ListenClientUrls, cfg.AdvertiseClientUrls = []url.URL{local}, []url.URL{local}
	cfg.InitialCluster = cfg.InitialClusterFromName(cfg.Name)
	etcd, err := embed.StartEtcd(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer etcd.Close()
	select {
	case <-etcd.Server.ReadyNotify():
	case <-time.After(10 * time.Second):
		t.Fatal("embedded etcd did not become ready")
	}
	endpoint := "http://" + etcd.Clients[0].Addr().String()

	t.Run("SimultaneousCampaigns", func(t *testing.T) {
		a, b := launch(t, "a", endpoint, false), launch(t, "b", endpoint, false)
		a.started.Store(true)
		b.started.Store(true)
		await(t, func() bool {
			left, _, _ := a.agent.Snapshot()
			right, _, _ := b.agent.Snapshot()
			return left == "writer" && right == "standby" || right == "writer" && left == "standby"
		})
		inc, err := a.agent.Revalidate(t.Context())
		lrole, linc, _ := a.agent.Snapshot()
		rrole, rinc, _ := b.agent.Snapshot()
		if err != nil || inc == 0 || (lrole == "writer") == (rrole == "writer") || (inc != linc && inc != rinc) {
			t.Fatalf("invalid authority: %s %d, %s %d, etcd %d %v", lrole, linc, rrole, rinc, inc, err)
		}
	})
	t.Run("RetireFencesBeforeReleaseAndPeerAcquires", func(t *testing.T) {
		a := launch(t, "a", endpoint, false)
		a.started.Store(true)
		old := waitWriter(t, a)
		b := launch(t, "b", endpoint, false)
		b.started.Store(true)
		if response := a.request("POST", "/v1/retire", "wrong", ""); response.Code != http.StatusUnauthorized {
			t.Fatalf("unauthorized retirement returned %d", response.Code)
		}
		// Check etcd before the fixture acknowledges the proxy fence.
		type fenceObservation struct {
			incarnation int64
			reason      string
		}
		observed := make(chan fenceObservation, 1)
		a.onFence.Store(&fenceCallback{func(reason string) {
			inc, _ := a.agent.Revalidate(t.Context())
			observed <- fenceObservation{inc, reason}
		}})
		if response := a.request("POST", "/v1/retire", fixtureToken, ""); response.Code != http.StatusNoContent {
			t.Fatalf("retire returned %d %s", response.Code, response.Body)
		}
		select {
		case fence := <-observed:
			if fence.incarnation != old || fence.reason != "retire" || a.fences.Load() == 0 {
				t.Fatalf("proxy fence = %+v, want retirement before releasing incarnation %d", fence, old)
			}
		default:
			t.Fatal("proxy never received fence_now")
		}
		if got := waitWriter(t, b); got <= old {
			t.Fatalf("peer acquired old incarnation %d", got)
		}
		if response := a.request("POST", "/v1/retire", fixtureToken, ""); response.Code != http.StatusNoContent || a.peerFences.Load() != 1 {
			t.Fatalf("retry returned %d, fence count %d", response.Code, a.peerFences.Load())
		}
		if got := a.agent.Status(); !slices.Contains(got.EligibilityReasons, "retired") || got.Role != "fenced" {
			t.Fatalf("agent remained eligible after retire: %+v", got)
		}
	})
	t.Run("Commit", func(t *testing.T) {
		a := launch(t, "a", endpoint, false)
		a.started.Store(true)
		old := waitWriter(t, a)
		b := launch(t, "b", endpoint, false)
		b.started.Store(true)
		await(t, func() bool { return len(b.agent.Status().EligibilityReasons) == 0 })
		if response := a.request("GET", "/healthz", "", ""); response.Code != http.StatusOK {
			t.Fatalf("healthz status = %d", response.Code)
		}
		for _, path := range []string{"/v1/status", "/v1/handover/no-such-attempt", "/unknown"} {
			if response := a.request("GET", path, "wrong", ""); response.Code != http.StatusUnauthorized {
				t.Fatalf("%s status = %d without token", path, response.Code)
			}
		}
		response := a.request("GET", "/v1/status", fixtureToken, "")
		if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"gateway_counters":{"fixture":42}`) {
			t.Fatalf("status = %d %s", response.Code, response.Body)
		}
		id := a.startHandover(t)
		result := a.finished(t, id)
		if result.Outcome != "acquired" || result.Incarnation <= old || result.ClosedAt == nil ||
			result.DrainedAt == nil || result.CommittedAt == nil || result.FreezeConfirmedAt == nil ||
			result.FreezeConfirmedAt.After(*result.CommittedAt) || result.FrozenDrain == nil ||
			*result.FrozenDrain != (ipc.Drain{}) || a.fences.Load() == 0 || !a.fencedDrain.Load() || a.peerFences.Load() != 0 || a.reopens.Load() != 0 {
			t.Fatalf("unexpected transfer result: %+v", result)
		}
		if got := waitWriter(t, b); got != result.Incarnation {
			t.Fatalf("target became writer at %d, expected %d", got, result.Incarnation)
		}
		if role, _, _ := a.agent.Snapshot(); role == "writer" {
			t.Fatal("source still serving after transfer")
		}
	})
	t.Run("CancelAndReopen", func(t *testing.T) {
		a := launch(t, "a", endpoint, true)
		a.started.Store(true)
		old := waitWriter(t, a)
		result := a.finished(t, a.startHandover(t))
		if result.Outcome != "cancelled" || result.Error != "frozen_drain_failed" ||
			result.FreezeConfirmedAt != nil || result.FrozenDrain != nil || a.reopens.Load() != 1 || a.peerFences.Load() != 0 {
			t.Fatalf("unexpected drain cancellation: %+v", result)
		}
		if got := waitWriter(t, a); got != old {
			t.Fatalf("cancelled attempt changed source incarnation: %d -> %d", old, got)
		}
	})
	t.Run("FreezeMustBeAcknowledged", func(t *testing.T) {
		a := launch(t, "a", endpoint, false)
		a.rejectFreeze.Store(true)
		a.started.Store(true)
		old := waitWriter(t, a)
		result := a.finished(t, a.startHandover(t))
		if result.Outcome != "cancelled" || result.Error != "freeze_reads_failed" || a.fencedDrain.Load() {
			t.Fatalf("unexpected unacknowledged freeze result: %+v", result)
		}
		if got := waitWriter(t, a); got != old {
			t.Fatalf("failed freeze changed source incarnation: %d -> %d", old, got)
		}
	})
	t.Run("CancelCommittedAndReacquire", func(t *testing.T) {
		a := launch(t, "a", endpoint, false)
		a.started.Store(true)
		old := waitWriter(t, a)
		id := a.startHandover(t)
		await(t, func() bool {
			result := a.result(t, id)
			frame := a.lastAuthority.Load()
			return result.CommittedAt != nil && frame != nil && frame.Incarnation == 0
		})
		frame := a.lastAuthority.Load()
		if frame.Admission != "closed" || !frame.FreezeReads || frame.HandoverAttempt != id {
			t.Fatalf("unresolved transfer lost its frame state: %+v", frame)
		}
		result := a.finished(t, id)
		if result.Outcome != "cancelled" || result.Error != "target_timeout" || result.CommittedAt == nil ||
			a.reopens.Load() != 0 || !a.fencedDrain.Load() || a.peerFences.Load() != 0 {
			t.Fatalf("unexpected committed cancellation: %+v", result)
		}
		if elapsed := result.FinishedAt.Sub(*result.CommittedAt); elapsed < 1500*time.Millisecond {
			t.Fatalf("target grace period was only %v", elapsed)
		}
		if got := waitWriter(t, a); got <= old {
			t.Fatalf("source did not acquire a new incarnation: %d -> %d", old, got)
		}
	})
}

type fenceCallback struct{ run func(string) }

type fixture struct {
	agent         *authority.Agent
	handler       http.Handler
	started       atomic.Bool
	reopens       atomic.Int32
	fences        atomic.Int32
	peerFences    atomic.Int32
	onFence       atomic.Pointer[fenceCallback]
	lastAuthority atomic.Pointer[ipc.Authority]
	rejectFreeze  atomic.Bool
	fencedDrain   atomic.Bool
}

func launch(t *testing.T, node, endpoint string, frozenBusy bool) *fixture {
	t.Helper()
	f := &fixture{}
	httpProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/startupz" && !f.started.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(httpProxy.Close)
	dir, err := os.MkdirTemp("", "wp1-hand-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	cfg := config.Config{
		Node: node, Prefix: "/wp1-test/" + t.Name() + "/", Etcd: config.Etcd{Endpoints: []string{endpoint}},
		Heartbeat: 250 * time.Millisecond, Retry: 100 * time.Millisecond, TakeoverWait: 5 * time.Second,
		CallTimeout: 2 * time.Second, SelfFence: 4 * time.Second, MaxClockRatePPM: config.DefaultClockRatePPM,
		Mode: "enforce", ConfigHash: "fixture", Socket: filepath.Join(dir, "agent.sock"),
		Proxy: config.Proxy{LivezURL: httpProxy.URL + "/livez", StartupzURL: httpProxy.URL + "/startupz", HangThreshold: 5 * time.Second},
	}
	tokenFile := filepath.Join(dir, "token")
	if errWrite := os.WriteFile(tokenFile, []byte(fixtureToken+"\n"), 0600); errWrite != nil {
		t.Fatal(errWrite)
	}
	store, err := authority.NewStore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	proxy, err := ipc.Listen(cfg.Socket, cfg.Mode, cfg.CallTimeout)
	if err != nil {
		t.Fatal(err)
	}
	if info, errStat := os.Stat(cfg.Socket); errStat != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("socket not 0600: %v %v", info, errStat)
	}
	ipcCtx, cancelIPC := context.WithCancel(t.Context())
	ipcDone := make(chan error, 1)
	go func() { ipcDone <- proxy.Serve(ipcCtx) }()
	t.Cleanup(func() {
		cancelIPC()
		if errServe := <-ipcDone; errServe != nil {
			t.Error(errServe)
		}
	})
	conn, err := net.Dial("unix", cfg.Socket)
	if err != nil {
		t.Fatal(err)
	}
	fakeDone := make(chan struct{})
	go func() {
		defer close(fakeDone)
		f.fakeProxy(conn, frozenBusy)
	}()
	t.Cleanup(func() { _ = conn.Close(); <-fakeDone })

	c := clock.System{}
	f.agent = authority.NewAgent(cfg, store, c, proxy, func() { f.fences.Add(1) })
	ctx, cancel := context.WithCancel(t.Context())
	manager := handover.New(ctx, node, store, f.agent, proxy, c)
	agentDone := make(chan struct{})
	go func() {
		defer close(agentDone)
		f.agent.Run(ctx)
	}()
	t.Cleanup(func() { cancel(); <-agentDone; manager.Wait() })
	f.handler, err = status.New(tokenFile, f.agent, manager, func() map[string]int64 { return map[string]int64{"fixture": 42} })
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *fixture) fakeProxy(conn net.Conn, frozenBusy bool) {
	enc := json.NewEncoder(conn)
	dec := json.NewDecoder(conn)
	if err := enc.Encode(map[string]any{"type": "hello", "proto": 1, "pid": os.Getpid(), "version": "fixture"}); err != nil {
		return
	}
	frozen := false
	for {
		var request struct {
			Type, ID, Op, Reason string
			ipc.Authority
		}
		if err := dec.Decode(&request); err != nil {
			return
		}
		switch request.Type {
		case "authority":
			f.lastAuthority.Store(&request.Authority)
		case "command":
			ok := true
			switch request.Op {
			case "freeze_reads":
				ok = !f.rejectFreeze.Load()
				frozen = ok
			case "fence_now":
				f.peerFences.Add(1)
				if callback := f.onFence.Load(); callback != nil {
					callback.run(request.Reason)
				}
			case "reopen":
				f.reopens.Add(1)
				frozen = false
			}
			if err := enc.Encode(map[string]any{"type": "command_result", "id": request.ID, "ok": ok}); err != nil {
				return
			}
		case "query":
			upgraded := 1
			if frozen {
				frame := f.lastAuthority.Load()
				f.fencedDrain.Store(frame != nil && frame.Role == "fenced" && frame.Admission == "closed" && frame.FreezeReads)
				if !frozenBusy {
					upgraded = 0
				}
			}
			if err := enc.Encode(map[string]any{
				"type": "drain", "id": request.ID, "admitted": 0, "dispatched": 0, "background_inflight": 0, "upgraded": upgraded,
			}); err != nil {
				return
			}
		}
	}
}

func (f *fixture) request(method, path, token, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	response := httptest.NewRecorder()
	f.handler.ServeHTTP(response, req)
	return response
}

func (f *fixture) startHandover(t *testing.T) string {
	t.Helper()
	response := f.request("POST", "/v1/handover", fixtureToken, `{"to":"b"}`)
	var result struct {
		ID string `json:"attempt_id"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil || response.Code != http.StatusAccepted || result.ID == "" {
		t.Fatalf("handover status = %d %s, %v", response.Code, response.Body, err)
	}
	return result.ID
}

func (f *fixture) result(t *testing.T, id string) handover.Result {
	t.Helper()
	response := f.request("GET", "/v1/handover/"+id, fixtureToken, "")
	var result handover.Result
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil || response.Code != http.StatusOK {
		t.Fatalf("attempt status = %d %s", response.Code, response.Body)
	}
	return result
}

func (f *fixture) finished(t *testing.T, id string) handover.Result {
	t.Helper()
	var result handover.Result
	await(t, func() bool {
		result = f.result(t, id)
		return result.FinishedAt != nil
	})
	return result
}

func waitWriter(t *testing.T, f *fixture) int64 {
	t.Helper()
	var inc int64
	await(t, func() bool {
		role, incarnation, _ := f.agent.Snapshot()
		inc = incarnation
		return role == "writer"
	})
	return inc
}

func await(t *testing.T, condition func() bool) {
	t.Helper()
	timeout := time.NewTimer(7 * time.Second)
	defer timeout.Stop()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for !condition() {
		select {
		case <-tick.C:
		case <-timeout.C:
			t.Fatal("condition did not become true")
		}
	}
}
