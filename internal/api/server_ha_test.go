package api

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	gin "github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/clienterror"
	proxyconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/ha"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/ha/hatest"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/home"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"golang.org/x/crypto/bcrypt"
	"golang.org/x/net/http2"
)

// Tests in this file swap the process-wide ha.Default and must not run in parallel.

func installHADefault(t *testing.T, client *ha.Client) {
	t.Helper()
	prev := ha.Default()
	ha.SetDefault(client)
	t.Cleanup(func() { ha.SetDefault(prev) })
}

// newHAClient returns a client driven directly through ApplyAuthority/ApplyCommand.
func newHAClient(mode ha.Mode) (*ha.Client, *hatest.FakeClock) {
	clock := hatest.NewFakeClock()
	return ha.New(ha.Options{SocketPath: "unused", Mode: mode, Clock: clock}), clock
}

// startHAWithAgent runs a client against an in-test fake agent.
func startHAWithAgent(t *testing.T) (*ha.Client, *hatest.Agent, *hatest.FakeClock) {
	t.Helper()
	clock := hatest.NewFakeClock()
	agent := hatest.NewAgent(t)
	client := ha.New(ha.Options{SocketPath: agent.Path, Mode: ha.ModeEnforce, Clock: clock})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		client.Run(ctx)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	agent.Accept()
	return client, agent, clock
}

func newHAGateEngine(client *ha.Client) *gin.Engine {
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	engine.Use(haGateMiddleware(client))
	engine.GET("/healthz", func(c *gin.Context) { c.String(http.StatusOK, "ok") })
	engine.GET("/v1/test", func(c *gin.Context) {
		// A handler that sets the marker must not leak it on an admitted response.
		c.Header(ha.NotAdmittedHeader, "1")
		c.String(http.StatusOK, "admitted")
	})
	engine.GET("/v1/stream", func(c *gin.Context) {
		c.Header(ha.NotAdmittedHeader, "1")
		c.Writer.Flush()
		_, _ = c.Writer.WriteString("chunk")
	})
	return engine
}

func serveHA(engine http.Handler, method, path string) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	engine.ServeHTTP(recorder, httptest.NewRequest(method, path, nil))
	return recorder
}

func assertNotAdmitted(t *testing.T, recorder *httptest.ResponseRecorder, reason string) {
	t.Helper()
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503: %s", recorder.Code, recorder.Body.String())
	}
	if recorder.Header().Get("Retry-After") != "1" || recorder.Header().Get(ha.NotAdmittedHeader) != "1" {
		t.Fatalf("missing Retry-After/marker headers: %v", recorder.Header())
	}
	var body map[string]string
	if errDecode := json.Unmarshal(recorder.Body.Bytes(), &body); errDecode != nil {
		t.Fatalf("decode body %q: %v", recorder.Body.String(), errDecode)
	}
	if body["error"] != "not_admitted" || body["reason"] != reason {
		t.Fatalf("body = %v, want reason %q", body, reason)
	}
}

func assertAdmitted(t *testing.T, recorder *httptest.ResponseRecorder) {
	t.Helper()
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", recorder.Code, recorder.Body.String())
	}
	if present := len(recorder.Header().Values(ha.NotAdmittedHeader)) > 0; present {
		t.Fatalf("admitted response carries %s", ha.NotAdmittedHeader)
	}
}

func TestHAGateMiddlewareModes(t *testing.T) {
	t.Run("writer", func(t *testing.T) {
		client, clock := newHAClient(ha.ModeEnforce)
		client.ApplyAuthority(hatest.WriterAuthority(clock, 1, 1, time.Hour))
		engine := newHAGateEngine(client)
		assertAdmitted(t, serveHA(engine, http.MethodGet, "/v1/test"))
		assertAdmitted(t, serveHA(engine, http.MethodGet, "/v1/stream"))
		if admitted, _, _ := client.Counters(); admitted != 0 {
			t.Fatalf("admitted = %d after requests finished", admitted)
		}
	})
	t.Run("no authority", func(t *testing.T) {
		client, _ := newHAClient(ha.ModeEnforce)
		engine := newHAGateEngine(client)
		assertNotAdmitted(t, serveHA(engine, http.MethodGet, "/v1/test"), "not_writer")
		assertNotAdmitted(t, serveHA(engine, http.MethodPost, "/v1/unknown"), "not_writer")
		if recorder := serveHA(engine, http.MethodGet, "/healthz"); recorder.Code != http.StatusOK {
			t.Fatalf("/healthz = %d, want exempt", recorder.Code)
		}
	})
	t.Run("fenced", func(t *testing.T) {
		client, clock := newHAClient(ha.ModeEnforce)
		client.ApplyAuthority(hatest.WriterAuthority(clock, 1, 1, time.Second))
		clock.Advance(time.Second)
		engine := newHAGateEngine(client)
		assertNotAdmitted(t, serveHA(engine, http.MethodGet, "/v1/test"), "not_writer")
		if recorder := serveHA(engine, http.MethodGet, "/healthz"); recorder.Code != http.StatusOK {
			t.Fatalf("/healthz = %d, want exempt", recorder.Code)
		}
	})
	t.Run("admission closed", func(t *testing.T) {
		client, clock := newHAClient(ha.ModeEnforce)
		client.ApplyAuthority(hatest.WriterAuthority(clock, 1, 1, time.Hour))
		if errCommand := client.ApplyCommand("close_admission"); errCommand != nil {
			t.Fatal(errCommand)
		}
		engine := newHAGateEngine(client)
		assertNotAdmitted(t, serveHA(engine, http.MethodGet, "/v1/test"), "admission_closed")
	})
	t.Run("observe", func(t *testing.T) {
		client, _ := newHAClient(ha.ModeObserve)
		engine := newHAGateEngine(client)
		assertAdmitted(t, serveHA(engine, http.MethodGet, "/v1/test"))
	})
}

func TestHAExemptPathsOnFullServer(t *testing.T) {
	client, _ := newHAClient(ha.ModeEnforce)
	installHADefault(t, client)
	server := newTestServer(t)
	for _, path := range []string{"/healthz", "/livez"} {
		if recorder := serveHA(server.engine, http.MethodGet, path); recorder.Code != http.StatusOK {
			t.Fatalf("%s = %d while fenced, want 200", path, recorder.Code)
		}
	}
	for _, path := range []string{"/startupz", "/readyz", "/ready-k8s"} {
		recorder := serveHA(server.engine, http.MethodGet, path)
		if recorder.Code != http.StatusServiceUnavailable || recorder.Header().Get(ha.NotAdmittedHeader) != "" {
			t.Fatalf("%s = %d %v, want a probe 503 without the marker", path, recorder.Code, recorder.Header())
		}
	}
	assertNotAdmitted(t, serveHA(server.engine, http.MethodGet, "/v1/models"), "not_writer")
}

func newManagedHAServer(t *testing.T) *Server {
	t.Helper()
	hash, errHash := bcrypt.GenerateFromPassword([]byte("test-password"), bcrypt.MinCost)
	if errHash != nil {
		t.Fatal(errHash)
	}
	cfg := &proxyconfig.Config{}
	cfg.RemoteManagement.SecretKey = string(hash)
	return newTestServerWithConfig(t, cfg)
}

func TestHARefusedManagementRoutes(t *testing.T) {
	client, clock := newHAClient(ha.ModeEnforce)
	client.ApplyAuthority(hatest.WriterAuthority(clock, 1, 1, time.Hour))
	installHADefault(t, client)
	server := newManagedHAServer(t)

	registered := map[string]bool{}
	var refused []string
	managed := 0
	for _, route := range server.engine.Routes() {
		registered[route.Method+" "+route.Path] = true
		if strings.Contains(route.Path, "/management/") {
			managed++
		}
		if haRefusedManagementRoute(route.Method, route.Path) {
			refused = append(refused, route.Method+" "+route.Path)
		}
	}
	if managed == 0 {
		t.Fatal("no management routes registered; the enumeration is meaningless")
	}
	sort.Strings(refused)
	t.Logf("refused management routes (%d of %d management routes):\n%s", len(refused), managed, strings.Join(refused, "\n"))

	// Every list entry must name a real route, so the lists cannot go stale silently.
	for path := range haRefusedManagementPosts {
		if !registered[http.MethodPost+" "+path] {
			t.Errorf("refused POST %s is not a registered route", path)
		}
	}
	for key := range haAllowedManagementWrites {
		if !registered[key] {
			t.Errorf("allowed write %s is not a registered route", key)
		}
	}
	// These GET handlers initiate or complete an asynchronous credential write.
	for _, path := range []string{"/v8/management/oauth/auth-url", "/v8/management/oauth/callback", "/v0/management/anthropic-auth-url", "/v0/management/codex-auth-url", "/v0/management/antigravity-auth-url", "/v0/management/kimi-auth-url", "/v0/management/kimi-ai-auth-url", "/v0/management/xai-auth-url", "/v0/management/devin-auth-url", "/v0/management/meta-auth-url"} {
		if !registered["GET "+path] || !haRefusedManagementRoute(http.MethodGet, path) {
			t.Errorf("missing policy for GET %s", path)
		}
	}

	// A permanent policy denial must never ask the forwarder to replay.
	request := httptest.NewRequest(http.MethodPost, "/v8/management/credentials", strings.NewReader(`{}`))
	request.RemoteAddr = "127.0.0.1:1234"
	recorder := httptest.NewRecorder()
	server.engine.ServeHTTP(recorder, request)
	for _, role := range []string{"writer", "standby"} {
		if role == "standby" {
			client.ApplyAuthority(ha.Authority{Seq: 2, Role: ha.RoleStandby})
			recorder = serveHA(server.engine, http.MethodPost, "/v8/management/credentials")
		}
		if recorder.Code != http.StatusForbidden || recorder.Header().Get(ha.NotAdmittedHeader) != "" || recorder.Header().Get("Retry-After") != "" || recorder.Body.String() != `{"error":"refused_in_ha_mode"}` {
			t.Fatalf("%s policy denial = %d %v %s", role, recorder.Code, recorder.Header(), recorder.Body)
		}
	}
	client.ApplyAuthority(hatest.WriterAuthority(clock, 3, 2, time.Hour))

	// An allowed management route passes Gate H (and then fails management auth instead).
	recorder = serveHA(server.engine, http.MethodGet, "/v8/management/config")
	if recorder.Header().Get(ha.NotAdmittedHeader) != "" {
		t.Fatalf("GET management route was refused by Gate H: %d", recorder.Code)
	}
}

func TestHARefusedManagementRouteClassification(t *testing.T) {
	for _, tc := range []struct {
		method, path string
		want         bool
	}{
		{http.MethodPost, "/v8/management/credentials", true},
		{http.MethodPost, "/v0/management/api-call", true},
		{http.MethodPut, "/v8/management/some-new-config", true},
		{http.MethodPatch, "/v0/management/anything", true},
		{http.MethodDelete, "/v8/management/oauth/session", false},
		{http.MethodPost, "/v8/management/oauth/siwc/bind", true},
		{http.MethodPost, "/v8/management/oauth/callback", true},
		{http.MethodGet, "/v8/management/oauth/callback", true},
		{http.MethodGet, "/v8/management/oauth/auth-url", true},
		{http.MethodGet, "/v0/management/codex-auth-url", true},
		{http.MethodGet, "/v8/management/oauth/siwc/status", false},
		{http.MethodGet, "/v8/management/config", false},
		{http.MethodPut, "/v1/not-management", false},
	} {
		if got := haRefusedManagementRoute(tc.method, tc.path); got != tc.want {
			t.Errorf("%s %s refused=%v, want %v", tc.method, tc.path, got, tc.want)
		}
	}
}

func TestHAObserveModeDoesNotRefuseManagementWrites(t *testing.T) {
	client, _ := newHAClient(ha.ModeObserve)
	engine := gin.New()
	engine.Use(haGateMiddleware(client))
	engine.POST("/v8/management/credentials", func(c *gin.Context) { c.Status(http.StatusNoContent) })
	if recorder := serveHA(engine, http.MethodPost, "/v8/management/credentials"); recorder.Code != http.StatusNoContent {
		t.Fatalf("observe mode refused a management write: %d", recorder.Code)
	}
}

func TestHAFenceCancelsAdmittedContextsAndClosesHijackedConns(t *testing.T) {
	client, agent, clock := startHAWithAgent(t)
	agent.SendAuthority(hatest.WriterAuthority(clock, 1, 1, time.Hour))
	agent.Drain()

	gin.SetMode(gin.TestMode)
	engine := gin.New()
	engine.Use(haGateMiddleware(client))
	blocking := make(chan struct{})
	cancelled := make(chan error, 1)
	engine.GET("/v1/block", func(c *gin.Context) {
		close(blocking)
		<-c.Request.Context().Done()
		cancelled <- c.Request.Context().Err()
	})
	hijacked := make(chan struct{})
	engine.GET("/v1/ws", func(c *gin.Context) {
		conn, rw, errHijack := c.Writer.Hijack()
		if errHijack != nil {
			t.Errorf("hijack: %v", errHijack)
			return
		}
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: test\r\n\r\n")
		_ = rw.Flush()
		close(hijacked)
		_, _ = io.Copy(io.Discard, conn) // returns when the fence closes conn
	})
	srv := newTestHTTPServer(t, engine)

	go func() {
		resp, errGet := http.Get(srv.URL + "/v1/block")
		if errGet == nil {
			_ = resp.Body.Close()
		}
	}()
	<-blocking

	conn, errDial := net.Dial("tcp", strings.TrimPrefix(srv.URL, "http://"))
	if errDial != nil {
		t.Fatal(errDial)
	}
	defer func() { _ = conn.Close() }()
	if _, errWrite := conn.Write([]byte("GET /v1/ws HTTP/1.1\r\nHost: test\r\nConnection: Upgrade\r\nUpgrade: test\r\n\r\n")); errWrite != nil {
		t.Fatal(errWrite)
	}
	reader := bufio.NewReader(conn)
	status, errStatus := reader.ReadString('\n')
	if errStatus != nil || !strings.Contains(status, "101") {
		t.Fatalf("upgrade status %q: %v", status, errStatus)
	}
	<-hijacked
	if drain := agent.Drain(); drain["admitted"] != float64(1) {
		t.Fatalf("drain = %v, want 1 admitted (hijacked conns are not counted)", drain)
	}

	if result := agent.Command("fence_now"); result["ok"] != true {
		t.Fatalf("fence_now = %v", result)
	}
	select {
	case errCtx := <-cancelled:
		if !errors.Is(errCtx, context.Canceled) {
			t.Fatalf("handler context error = %v", errCtx)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("fence did not cancel the admitted request context")
	}
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	if _, errRead := io.Copy(io.Discard, reader); errRead != nil {
		t.Fatalf("hijacked conn was not closed by the fence: %v", errRead)
	}
	if client.FenceCount() != 1 {
		t.Fatalf("FenceCount = %d", client.FenceCount())
	}
	assertNotAdmitted(t, serveHA(engine, http.MethodGet, "/v1/block"), "not_writer")
}

func TestHAProbeStates(t *testing.T) {
	type want struct {
		startup, ready, k8s int
		state               string
	}
	check := func(t *testing.T, engine *gin.Engine, w want, incarnation int64) {
		t.Helper()
		if recorder := serveHA(engine, http.MethodGet, "/livez"); recorder.Code != http.StatusOK {
			t.Fatalf("/livez = %d", recorder.Code)
		}
		if recorder := serveHA(engine, http.MethodGet, "/startupz"); recorder.Code != w.startup {
			t.Fatalf("/startupz = %d, want %d", recorder.Code, w.startup)
		}
		for path, code := range map[string]int{"/readyz": w.ready, "/ready-k8s": w.k8s} {
			recorder := serveHA(engine, http.MethodGet, path)
			if recorder.Code != code {
				t.Fatalf("%s = %d, want %d: %s", path, recorder.Code, code, recorder.Body.String())
			}
			if recorder.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("%s missing Cache-Control: no-store", path)
			}
			var body struct {
				State       string `json:"state"`
				Incarnation int64  `json:"incarnation"`
			}
			if errDecode := json.Unmarshal(recorder.Body.Bytes(), &body); errDecode != nil {
				t.Fatalf("%s body %q: %v", path, recorder.Body.String(), errDecode)
			}
			if body.State != w.state || body.Incarnation != incarnation {
				t.Fatalf("%s body = %+v, want %s/%d", path, body, w.state, incarnation)
			}
			if head := serveHA(engine, http.MethodHead, path); head.Code != code || head.Body.Len() != 0 {
				t.Fatalf("HEAD %s = %d with %d body bytes", path, head.Code, head.Body.Len())
			}
		}
	}
	newProbeEngine := func(client *ha.Client) *gin.Engine {
		gin.SetMode(gin.TestMode)
		engine := gin.New()
		engine.Use(haGateMiddleware(client))
		registerHAProbes(engine, client)
		return engine
	}

	client, agent, clock := startHAWithAgent(t)
	engine := newProbeEngine(client)
	check(t, engine, want{http.StatusServiceUnavailable, http.StatusServiceUnavailable, http.StatusServiceUnavailable, ha.StateStarting}, 0)

	client.MarkStarted()
	check(t, engine, want{http.StatusOK, http.StatusServiceUnavailable, http.StatusServiceUnavailable, ha.StateFenced}, 0)

	client.ApplyAuthority(hatest.WriterAuthority(clock, 1, 4, time.Hour))
	check(t, engine, want{http.StatusOK, http.StatusOK, http.StatusOK, ha.StateServing}, 4)

	_ = client.ApplyCommand("close_admission")
	check(t, engine, want{http.StatusOK, http.StatusServiceUnavailable, http.StatusServiceUnavailable, ha.StateDraining}, 4)

	standby := hatest.WriterAuthority(clock, 2, 5, time.Hour)
	standby.Role = ha.RoleStandby
	agent.SendAuthority(standby)
	agent.Drain()
	check(t, engine, want{http.StatusOK, http.StatusServiceUnavailable, http.StatusOK, ha.StateStandby}, 5)

	_ = client.ApplyCommand("fence_now")
	check(t, engine, want{http.StatusOK, http.StatusServiceUnavailable, http.StatusServiceUnavailable, ha.StateFenced}, 5)

	observe, _ := newHAClient(ha.ModeObserve)
	observe.MarkStarted()
	check(t, newProbeEngine(observe), want{http.StatusOK, http.StatusOK, http.StatusOK, ha.StateServing}, 0)
}

func TestHAOffInstallsNothing(t *testing.T) {
	installHADefault(t, nil)
	server := newTestServer(t)
	if handlers := server.haGateMiddlewares(); handlers != nil {
		t.Fatalf("haGateMiddlewares = %d handlers with HA off", len(handlers))
	}
	for _, route := range server.engine.Routes() {
		switch route.Path {
		case "/livez", "/startupz", "/readyz", "/ready-k8s":
			t.Fatalf("probe route %s %s registered with HA off", route.Method, route.Path)
		}
	}
	if recorder := serveHA(server.engine, http.MethodGet, "/healthz"); recorder.Code != http.StatusOK {
		t.Fatalf("/healthz = %d with HA off", recorder.Code)
	}
	if recorder := serveHA(server.engine, http.MethodGet, "/livez"); recorder.Code != http.StatusNotFound {
		t.Fatalf("/livez = %d with HA off, want 404", recorder.Code)
	}
	offHandlers := len(server.engine.Handlers)

	client, _ := newHAClient(ha.ModeEnforce)
	installHADefault(t, client)
	onServer := newTestServer(t)
	if got := len(onServer.engine.Handlers); got != offHandlers+1 {
		t.Fatalf("global middleware count: HA on %d, HA off %d; want exactly one more", got, offHandlers)
	}
}

type haHijackRecorder struct {
	*httptest.ResponseRecorder
	conn net.Conn
}

func (w *haHijackRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return w.conn, bufio.NewReadWriter(bufio.NewReader(w.conn), bufio.NewWriter(w.conn)), nil
}

func TestHAFenceClosesUpgradeAfterHandlerReturns(t *testing.T) {
	client, agent, clock := startHAWithAgent(t)
	agent.SendAuthority(hatest.WriterAuthority(clock, 1, 1, time.Hour))
	agent.Drain()
	engine := gin.New()
	engine.Use(haGateMiddleware(client))
	var relay net.Conn
	engine.GET("/v1/ws", func(c *gin.Context) {
		var err error
		relay, _, err = c.Writer.Hijack()
		if err != nil {
			t.Fatal(err)
		}
	})
	server, peer := net.Pipe()
	defer server.Close()
	defer peer.Close()
	engine.ServeHTTP(&haHijackRecorder{httptest.NewRecorder(), server}, httptest.NewRequest(http.MethodGet, "/v1/ws", nil))
	defer relay.Close()
	if drain := agent.Drain(); drain["admitted"] != float64(0) {
		t.Fatalf("drain = %v", drain)
	}
	if result := agent.Command("fence_now"); result["ok"] != true {
		t.Fatalf("fence = %v", result)
	}
	_ = peer.SetReadDeadline(time.Unix(1, 0))
	if _, err := peer.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("relay still open after fence: %v", err)
	}
}

func TestHAStandbyReadinessNeedsFreshSession(t *testing.T) {
	client, agent, clock := startHAWithAgent(t)
	client.MarkStarted()
	engine := gin.New()
	registerHAProbes(engine, client)
	check := func(want int) {
		t.Helper()
		r := serveHA(engine, http.MethodGet, "/ready-k8s")
		if r.Code != want {
			t.Fatalf("/ready-k8s = %d %s, want %d", r.Code, r.Body.String(), want)
		}
	}
	frame := ha.Authority{Seq: 1, Role: ha.RoleStandby}
	agent.SendAuthority(frame)
	agent.Drain()
	check(200)
	clock.Advance(time.Second)
	check(503)
	agent.SendAuthority(frame)
	agent.Drain()
	check(200)
	agent.CloseConn()
	hatest.WaitFor(t, "standby disconnect", func() bool { return !client.Connected() })
	check(503)
	agent.Accept()
	check(503)
	agent.SendAuthority(hatest.WriterAuthority(clock, 2, 1, 4*time.Second))
	agent.Drain()
	agent.CloseConn()
	hatest.WaitFor(t, "writer disconnect", func() bool { return !client.Connected() })
	clock.Advance(2 * time.Second)
	check(200)
	clock.Advance(2 * time.Second)
	check(503)
}

func TestHAProbesBeforeHomeHeartbeat(t *testing.T) {
	prev := home.Current()
	home.ClearCurrent()
	t.Cleanup(func() { home.SetCurrent(prev) })
	client, clock := newHAClient(ha.ModeEnforce)
	client.MarkStarted()
	client.ApplyAuthority(hatest.WriterAuthority(clock, 1, 1, time.Hour))
	installHADefault(t, client)
	cfg := &proxyconfig.Config{}
	cfg.Home.Enabled = true
	s := newTestServerWithConfig(t, cfg)
	for _, path := range []string{"/livez", "/startupz", "/readyz", "/ready-k8s"} {
		for _, method := range []string{"GET", "HEAD"} {
			if r := serveHA(s.engine, method, path); r.Code != 200 || r.Header().Get("Cache-Control") != "no-store" {
				t.Errorf("%s %s = %d %s", method, path, r.Code, r.Body)
			}
		}
	}
	if r := serveHA(s.engine, "GET", "/v1/models"); r.Code != 503 {
		t.Fatal("fixture business route bypassed Home")
	}
}

func TestHAFrozenHijackReturnsNoBufferedReader(t *testing.T) {
	client, clock := newHAClient(ha.ModeEnforce)
	client.ApplyAuthority(hatest.WriterAuthority(clock, 1, 1, time.Hour))
	engine := gin.New()
	engine.Use(haGateMiddleware(client))
	engine.GET("/v1/ws", func(c *gin.Context) {
		if err := client.ApplyCommand("freeze_reads"); err != nil {
			t.Fatal(err)
		}
		conn, rw, err := c.Writer.Hijack()
		if err == nil || rw != nil || conn != nil {
			t.Error("frozen handler received the hijacked connection or its buffered reader")
		}
	})
	raw, peer := net.Pipe()
	defer raw.Close()
	defer peer.Close()
	engine.ServeHTTP(&haHijackRecorder{httptest.NewRecorder(), raw}, httptest.NewRequest(http.MethodGet, "/v1/ws", nil))
}

// TestHARefusedRequestAnswersNotAdmitted covers Gate H's answer when the
// egress gateway refused a request's upstream attempts.
func TestHARefusedRequestAnswersNotAdmitted(t *testing.T) {
	refused := func(ctx context.Context) {
		ctx = ha.WithEgressAttempt(ctx)
		ha.NoteProxyConnect(ctx, ha.DefaultEgressGateway, nil)
		ha.SkipResult(ctx, false, 0, nil)
	}
	reached := func(ctx context.Context) { ha.SkipResult(ha.WithEgressAttempt(ctx), false, http.StatusForbidden, nil) }
	for _, tc := range []struct {
		name     string
		attempts []func(context.Context)
		fence    bool
		started  bool // the handler sent its headers before the attempts
		status   int
		want     int
		marker   bool
	}{
		{name: "every attempt refused", attempts: []func(context.Context){refused, refused}, status: http.StatusBadGateway, want: http.StatusServiceUnavailable, marker: true},
		{name: "a provider answered", attempts: []func(context.Context){reached, refused}, status: http.StatusBadGateway, want: http.StatusBadGateway},
		{name: "fenced", attempts: []func(context.Context){refused}, fence: true, status: http.StatusBadGateway, want: http.StatusBadGateway},
		{name: "no upstream attempt", status: http.StatusBadRequest, want: http.StatusBadRequest},
		{name: "success", attempts: []func(context.Context){refused}, status: http.StatusOK, want: http.StatusOK},
		{name: "stream already started", attempts: []func(context.Context){refused}, started: true, status: http.StatusBadGateway, want: http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, clock := newHAClient(ha.ModeEnforce)
			client.ApplyAuthority(hatest.WriterAuthority(clock, 1, 1, time.Hour))
			installHADefault(t, client)
			gin.SetMode(gin.TestMode)
			engine := gin.New()
			engine.Use(haGateMiddleware(client))
			engine.POST("/v1/chat/completions", func(c *gin.Context) {
				if tc.started {
					c.Status(http.StatusOK)
					c.Writer.Flush()
				}
				// Handlers run upstream attempts on a fresh context that carries the admission.
				execCtx := ha.WithAdmissionFrom(context.Background(), c.Request.Context())
				for _, attempt := range tc.attempts {
					attempt(execCtx)
				}
				if tc.fence {
					client.ApplyAuthority(ha.Authority{Seq: 2, Role: ha.RoleStandby, Incarnation: 1, Admission: "closed"})
				}
				// An upstream header passed through must not leak the gateway's tag.
				c.Header(ha.EgressRefusedHeader, "1")
				c.JSON(tc.status, gin.H{"error": "upstream"})
			})
			recorder := serveHA(engine, http.MethodPost, "/v1/chat/completions")
			if recorder.Code != tc.want {
				t.Fatalf("status = %d, want %d", recorder.Code, tc.want)
			}
			marked := len(recorder.Header().Values(ha.NotAdmittedHeader)) > 0
			if marked != tc.marker || (tc.marker && recorder.Header().Get("Retry-After") != "1") {
				t.Fatalf("headers = %v, want marker %v", recorder.Header(), tc.marker)
			}
			if recorder.Header().Get(ha.EgressRefusedHeader) != "" {
				t.Fatalf("egress refusal tag reached the client: %v", recorder.Header())
			}
		})
	}
}

// TestHAAdmissionRefusalNeverRunsHandler: Gate H answers before the handler,
// so a refused request never reaches credential accounting.
func TestHAAdmissionRefusalNeverRunsHandler(t *testing.T) {
	client, clock := newHAClient(ha.ModeEnforce)
	installHADefault(t, client)
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	engine.Use(haGateMiddleware(client))
	calls := 0
	engine.POST("/v1/chat/completions", func(c *gin.Context) { calls++ })
	assertNotAdmitted(t, serveHA(engine, http.MethodPost, "/v1/chat/completions"), "not_writer")
	client.ApplyAuthority(hatest.WriterAuthority(clock, 1, 1, time.Hour))
	if errCommand := client.ApplyCommand("close_admission"); errCommand != nil {
		t.Fatal(errCommand)
	}
	assertNotAdmitted(t, serveHA(engine, http.MethodPost, "/v1/chat/completions"), "admission_closed")
	if calls != 0 {
		t.Fatalf("handler ran %d times for refused requests", calls)
	}
}

// fenceCutLab serves Gate H behind the production access logger and recovery.
type fenceCutLab struct {
	srv     *httptest.Server
	client  *ha.Client
	log     *logtest.Hook
	running chan struct{} // a handler reached its wait point
	served  chan struct{} // a request finished, its access log line included
	finish  func()        // lets waiting handlers complete normally
	done    chan struct{}
}

func newFenceCutLab(t *testing.T, h2 bool) *fenceCutLab {
	t.Helper()
	lab := &fenceCutLab{
		log:     captureAccessLog(t),
		running: make(chan struct{}, 8),
		served:  make(chan struct{}, 8),
		done:    make(chan struct{}),
	}
	var once sync.Once
	lab.finish = func() { once.Do(func() { close(lab.done) }) }
	client, clock := newHAClient(ha.ModeEnforce)
	installHADefault(t, client)
	client.ApplyAuthority(hatest.WriterAuthority(clock, 1, 1, time.Hour))
	lab.client = client

	gin.SetMode(gin.TestMode)
	engine := gin.New()
	engine.Use(logging.GinLogrusLogger(), logging.GinLogrusRecovery(), haGateMiddleware(client))
	// Like handlers.ForwardStream, handlers return without writing when
	// their context ends.
	engine.GET("/v1/stream", func(c *gin.Context) {
		c.Header("Content-Type", "text/event-stream")
		_, _ = c.Writer.WriteString("data: one\n\n")
		c.Writer.Flush()
		lab.running <- struct{}{}
		select {
		case <-c.Request.Context().Done():
		case <-lab.done:
			_, _ = c.Writer.WriteString("data: [DONE]\n\n")
			c.Writer.Flush()
		}
	})
	engine.GET("/v1/unstarted", func(c *gin.Context) {
		c.Header("Content-Type", "text/event-stream")
		lab.running <- struct{}{}
		select {
		case <-c.Request.Context().Done():
		case <-lab.done:
		}
	})
	engine.GET("/v1/complete", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"answer": "complete"})
		lab.running <- struct{}{}
		select {
		case <-c.Request.Context().Done():
		case <-lab.done:
		}
	})
	lab.srv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() { lab.served <- struct{}{} }()
		engine.ServeHTTP(w, r)
	}))
	t.Cleanup(lab.srv.Close)
	t.Cleanup(lab.finish) // runs first: no handler may block Close
	if !h2 {
		lab.srv.Start()
		return lab
	}
	// Production serves x/net HTTP/2 on its TLS listener.
	if errHTTP2 := http2.ConfigureServer(lab.srv.Config, &http2.Server{}); errHTTP2 != nil {
		t.Fatal(errHTTP2)
	}
	lab.srv.TLS = &tls.Config{NextProtos: []string{"h2", "http/1.1"}}
	lab.srv.EnableHTTP2 = true
	lab.srv.StartTLS()
	return lab
}

func (lab *fenceCutLab) fence(t *testing.T) {
	t.Helper()
	if errFence := lab.client.ApplyCommand("fence_now"); errFence != nil {
		t.Fatal(errFence)
	}
}

// get sends a request in the background: until a handler returns, an
// unflushed response has no headers yet.
func (lab *fenceCutLab) get(path string) <-chan *http.Response {
	responses := make(chan *http.Response, 1)
	go func() {
		resp, errGet := lab.srv.Client().Get(lab.srv.URL + path)
		if errGet != nil {
			resp = nil
		}
		responses <- resp
	}()
	return responses
}

func fenceCutWait[T any](t *testing.T, c <-chan T) T {
	t.Helper()
	select {
	case v := <-c:
		return v
	case <-time.After(10 * time.Second):
		t.Fatal("timed out")
		var zero T
		return zero
	}
}

func fenceCutResponse(t *testing.T, responses <-chan *http.Response, protoMajor int) *http.Response {
	t.Helper()
	resp := fenceCutWait(t, responses)
	if resp == nil {
		t.Fatal("request failed")
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	if resp.ProtoMajor != protoMajor {
		t.Fatalf("protocol %s, want major %d", resp.Proto, protoMajor)
	}
	return resp
}

func captureAccessLog(t *testing.T) *logtest.Hook {
	t.Helper()
	logger := log.StandardLogger()
	level := logger.GetLevel()
	logger.SetLevel(log.InfoLevel)
	hooks := logger.ReplaceHooks(make(log.LevelHooks))
	t.Cleanup(func() {
		logger.ReplaceHooks(hooks)
		logger.SetLevel(level)
	})
	return logtest.NewLocal(logger)
}

// accessLines returns the access log lines for path and fails on any
// recovered panic.
func accessLines(t *testing.T, hook *logtest.Hook, path string) []*log.Entry {
	t.Helper()
	var lines []*log.Entry
	for _, entry := range hook.AllEntries() {
		if entry.Message == "recovered from panic" || entry.Data["stack"] != nil {
			t.Fatalf("recovery logged a panic: %v", entry.Data)
		}
		if strings.Contains(entry.Message, " "+strconv.Quote(path)) {
			lines = append(lines, entry)
		}
	}
	return lines
}

func assertAccessLine(t *testing.T, entry *log.Entry, status int, level log.Level, fenceCut bool) {
	t.Helper()
	if !strings.HasPrefix(entry.Message, strconv.Itoa(status)+" |") || entry.Level != level {
		t.Fatalf("access line %s %q, want status %d at %s", entry.Level, entry.Message, status, level)
	}
	if strings.Contains(entry.Message, errFenceCut.Error()) != fenceCut {
		t.Fatalf("access line %q: fence-cut tag present = %v", entry.Message, !fenceCut)
	}
}

var fenceCutProtocols = []struct {
	name  string
	h2    bool
	major int
}{{"http1", false, 1}, {"http2", true, 2}}

// TestHAFenceCutStreamFailsVisibly: a started stream cut by a fence ends with
// a transport error, not a clean end of stream, and is logged as 499.
func TestHAFenceCutStreamFailsVisibly(t *testing.T) {
	for _, proto := range fenceCutProtocols {
		t.Run(proto.name, func(t *testing.T) {
			lab := newFenceCutLab(t, proto.h2)
			resp := fenceCutResponse(t, lab.get("/v1/stream"), proto.major)
			reader := bufio.NewReader(resp.Body)
			if line, errRead := reader.ReadString('\n'); errRead != nil || line != "data: one\n" {
				t.Fatalf("first event %q: %v", line, errRead)
			}
			fenceCutWait(t, lab.running)
			lab.fence(t)
			rest, errRead := io.ReadAll(reader)
			switch {
			case errRead == nil:
				t.Fatalf("fence-cut stream ended cleanly after %q", rest)
			case !proto.h2 && !errors.Is(errRead, io.ErrUnexpectedEOF):
				t.Fatalf("read error %v, want unexpected EOF", errRead)
			case proto.h2 && !strings.Contains(errRead.Error(), "INTERNAL_ERROR"):
				t.Fatalf("read error %v, want a stream reset", errRead)
			}
			fenceCutWait(t, lab.served)
			lines := accessLines(t, lab.log, "/v1/stream")
			if len(lines) != 1 {
				t.Fatalf("%d access lines", len(lines))
			}
			assertAccessLine(t, lines[0], clienterror.StatusClientClosedRequest, log.WarnLevel, true)
		})
	}
}

// TestHAStreamWithoutFenceIsUntouched: normal streams end cleanly, log 200,
// and leave an HTTP/1.1 connection reusable; a later fence changes nothing.
func TestHAStreamWithoutFenceIsUntouched(t *testing.T) {
	for _, proto := range fenceCutProtocols {
		t.Run(proto.name, func(t *testing.T) {
			lab := newFenceCutLab(t, proto.h2)
			lab.finish()
			var reused []bool
			for range 2 {
				trace := &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) { reused = append(reused, info.Reused) }}
				request, errRequest := http.NewRequestWithContext(httptrace.WithClientTrace(context.Background(), trace), http.MethodGet, lab.srv.URL+"/v1/stream", nil)
				if errRequest != nil {
					t.Fatal(errRequest)
				}
				resp, errGet := lab.srv.Client().Do(request)
				if errGet != nil {
					t.Fatal(errGet)
				}
				body, errRead := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				if errRead != nil || string(body) != "data: one\n\ndata: [DONE]\n\n" || resp.ProtoMajor != proto.major {
					t.Fatalf("%s body %q: %v", resp.Proto, body, errRead)
				}
				fenceCutWait(t, lab.served)
			}
			if len(reused) != 2 || !reused[1] {
				t.Fatalf("connection reuse %v, want the second request on the first connection", reused)
			}
			lab.fence(t)
			lines := accessLines(t, lab.log, "/v1/stream")
			if len(lines) != 2 {
				t.Fatalf("%d access lines", len(lines))
			}
			for _, line := range lines {
				assertAccessLine(t, line, http.StatusOK, log.InfoLevel, false)
			}
		})
	}
}

// TestHAFenceBeforeAnyWriteAnswersRetryable: a request fenced before its
// handler wrote gets a retryable 503 instead of an empty 200. It carries no
// not-admitted marker, because a provider may have seen the request.
func TestHAFenceBeforeAnyWriteAnswersRetryable(t *testing.T) {
	for _, proto := range fenceCutProtocols {
		t.Run(proto.name, func(t *testing.T) {
			lab := newFenceCutLab(t, proto.h2)
			responses := lab.get("/v1/unstarted")
			fenceCutWait(t, lab.running)
			lab.fence(t)
			resp := fenceCutResponse(t, responses, proto.major)
			body, errRead := io.ReadAll(resp.Body)
			if errRead != nil || resp.StatusCode != http.StatusServiceUnavailable {
				t.Fatalf("status %d body %q: %v", resp.StatusCode, body, errRead)
			}
			if resp.Header.Get("Retry-After") != "1" || resp.Header.Get(ha.NotAdmittedHeader) != "" ||
				!strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
				t.Fatalf("headers %v", resp.Header)
			}
			var answer map[string]string
			if errDecode := json.Unmarshal(body, &answer); errDecode != nil || answer["error"] != "fenced" {
				t.Fatalf("body %q: %v", body, errDecode)
			}
			fenceCutWait(t, lab.served)
			lines := accessLines(t, lab.log, "/v1/unstarted")
			if len(lines) != 1 {
				t.Fatalf("%d access lines", len(lines))
			}
			assertAccessLine(t, lines[0], http.StatusServiceUnavailable, log.ErrorLevel, true)
		})
	}
}

// TestHAFenceAfterCompleteBodyKeepsIt: a non-stream body written in full
// before the fence is delivered as written.
func TestHAFenceAfterCompleteBodyKeepsIt(t *testing.T) {
	for _, proto := range fenceCutProtocols {
		t.Run(proto.name, func(t *testing.T) {
			lab := newFenceCutLab(t, proto.h2)
			responses := lab.get("/v1/complete")
			fenceCutWait(t, lab.running)
			lab.fence(t)
			resp := fenceCutResponse(t, responses, proto.major)
			body, errRead := io.ReadAll(resp.Body)
			if errRead != nil || resp.StatusCode != http.StatusOK || string(body) != `{"answer":"complete"}` {
				t.Fatalf("status %d body %q: %v", resp.StatusCode, body, errRead)
			}
			fenceCutWait(t, lab.served)
			lines := accessLines(t, lab.log, "/v1/complete")
			if len(lines) != 1 {
				t.Fatalf("%d access lines", len(lines))
			}
			assertAccessLine(t, lines[0], http.StatusOK, log.InfoLevel, false)
		})
	}
}
