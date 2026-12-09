package ipctest

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/ha/internal/gateway"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	proxy "github.com/router-for-me/CLIProxyAPI/v8/internal/ha"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/ha/hatest"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const refusalModel = "fixture-model"

// egress runs the real egress gateway under a writer grant whose deadline the
// test controls on a virtual boottime clock.
type egress struct {
	gw    *gateway.Gateway
	addr  string
	url   string
	now   atomic.Int64
	mu    sync.Mutex
	until int64
}

func (e *egress) Snapshot() (string, int64, int64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return "writer", 1, e.until
}
func (e *egress) Revalidate(context.Context) (int64, error) { return 1, nil }

// grant renews the writer grant for an hour; lapse lets it run out, as when
// the HA agent is lost.
func (e *egress) grant() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.until = e.now.Load() + int64(time.Hour)
}
func (e *egress) lapse() { e.now.Store(e.until) }

func startEgress(t *testing.T) *egress {
	t.Helper()
	e := &egress{}
	e.now.Store(1)
	e.grant()
	e.gw = gateway.New(gateway.Config{}, e, e.now.Load)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- e.gw.Serve(ctx, ln) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	e.addr = ln.Addr().String()
	e.url = "http://" + e.addr
	return e
}

// installWriter makes this proxy the writer for an hour, with the egress
// gateway at gatewayAddr.
func installWriter(t *testing.T, gatewayAddr string) (*proxy.Client, *hatest.FakeClock) {
	t.Helper()
	clock := hatest.NewFakeClock()
	client := proxy.New(proxy.Options{Clock: clock, EgressGateway: gatewayAddr})
	client.ApplyAuthority(hatest.WriterAuthority(clock, 1, 1, time.Hour))
	prev := proxy.Default()
	proxy.SetDefault(client)
	t.Cleanup(func() { proxy.SetDefault(prev) })
	return client, clock
}

type countingStore struct{ saves atomic.Int32 }

func (s *countingStore) List(context.Context) ([]*cliproxyauth.Auth, error) { return nil, nil }
func (s *countingStore) Save(_ context.Context, auth *cliproxyauth.Auth) (string, error) {
	s.saves.Add(1)
	return auth.ID, nil
}
func (s *countingStore) Delete(context.Context, string) error { return nil }

// credential is an openai-compatible API key credential that reaches its
// provider through the egress gateway, with real executor and accounting.
type credential struct {
	manager  *cliproxyauth.Manager
	store    *countingStore
	provider string
	id       string
}

func newCredential(t *testing.T, provider, baseURL, proxyURL string) *credential {
	t.Helper()
	store := &countingStore{}
	c := &credential{manager: cliproxyauth.NewManager(store, nil, nil), store: store, provider: provider, id: provider + "-auth"}
	c.manager.RegisterExecutor(executor.NewOpenAICompatExecutor(provider, &config.Config{}))
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(c.id, provider, []*registry.ModelInfo{{ID: refusalModel}})
	t.Cleanup(func() { reg.UnregisterClient(c.id) })
	if _, err := c.manager.Register(context.Background(), &cliproxyauth.Auth{
		ID: c.id, Provider: provider, Status: cliproxyauth.StatusActive, ProxyURL: proxyURL,
		Attributes: map[string]string{"base_url": baseURL, "api_key": "fixture-key"},
	}); err != nil {
		t.Fatal(err)
	}
	return c
}

func (c *credential) execute(ctx context.Context) error {
	_, err := c.manager.Execute(ctx, []string{c.provider}, cliproxyexecutor.Request{
		Model:   refusalModel,
		Payload: []byte(`{"model":"` + refusalModel + `","messages":[{"role":"user","content":"hi"}]}`),
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FromString("openai")})
	return err
}

// requireAvailable checks the HA rule: a refusal leaves no cooldown, status,
// message, failure counter, quota mark or persisted write.
func (c *credential) requireAvailable(t *testing.T) {
	t.Helper()
	auth, ok := c.manager.GetByID(c.id)
	if !ok {
		t.Fatal("credential disappeared")
	}
	switch {
	case auth.Status != cliproxyauth.StatusActive || auth.Unavailable || auth.Disabled:
		t.Fatalf("%s: status %q unavailable=%v disabled=%v", c.provider, auth.Status, auth.Unavailable, auth.Disabled)
	case auth.StatusMessage != "" || auth.LastError != nil:
		t.Fatalf("%s: failure recorded: %q %+v", c.provider, auth.StatusMessage, auth.LastError)
	case !auth.NextRetryAfter.IsZero() || auth.Quota.Exceeded || len(auth.ModelStates) != 0:
		t.Fatalf("%s: cooldown recorded: %v %+v %+v", c.provider, auth.NextRetryAfter, auth.Quota, auth.ModelStates)
	case auth.Failed != 0:
		t.Fatalf("%s: failed counter %d", c.provider, auth.Failed)
	}
	if saves := c.store.saves.Load(); saves != 0 {
		t.Fatalf("%s: credential persisted %d times", c.provider, saves)
	}
}

// The agent-loss scenario: the gateway's grant lapses while this proxy still
// believes it is the writer. The refusal must not touch the credential, the
// request must be reported as not admitted so another site can replay it, and
// the credential must serve again as soon as authority returns.
func TestLapsedEgressGrantLeavesCredentialAvailable(t *testing.T) {
	egress := startEgress(t)
	client, _ := installWriter(t, egress.addr)

	var hits atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"chatcmpl-1","object":"chat.completion","model":"` + refusalModel +
			`","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
	}))
	defer provider.Close()
	plain := newCredential(t, "ha-plain-fixture", provider.URL+"/v1", egress.url)
	// The CONNECT refusal happens before any name resolution or TLS.
	tunnel := newCredential(t, "ha-connect-fixture", "https://provider.invalid/v1", egress.url)

	egress.lapse()
	for _, c := range []*credential{plain, tunnel} {
		admission, err := client.Admit(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		errExec := c.execute(admission.Context())
		notAdmitted := admission.NotAdmitted()
		admission.Done()
		if errExec == nil {
			t.Fatalf("%s: refused request succeeded", c.provider)
		}
		c.requireAvailable(t)
		if !notAdmitted {
			t.Fatalf("%s: refusal not reported as not admitted: %v", c.provider, errExec)
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("provider saw %d refused requests", hits.Load())
	}
	if counters := egress.gw.CountersMap(); counters["refused_fenced"] < 2 || counters["accepted"] != 0 {
		t.Fatalf("gateway counters %v", counters)
	}

	egress.grant()
	if err := plain.execute(context.Background()); err != nil {
		t.Fatalf("request after the grant returned: %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("provider saw %d requests", hits.Load())
	}
	if auth, _ := plain.manager.GetByID(plain.id); auth.Failed != 0 || auth.StatusMessage != "" {
		t.Fatalf("credential after the grant: failed %d, message %q", auth.Failed, auth.StatusMessage)
	}
}

// The grant lapses, on the gateway and on this proxy, while a request is at
// the provider, which then answers 403. The provider saw the request, so it is
// not replayable, but the answer of an attempt that outlived the grant never
// cools or marks the credential.
func TestGrantLapseMidRequestLeavesCredentialAvailable(t *testing.T) {
	egress := startEgress(t)
	client, clock := installWriter(t, egress.addr)
	var hits atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		egress.lapse()
		clock.Advance(2 * time.Hour)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":{"message":"forbidden","type":"permission_error"}}`))
	}))
	defer provider.Close()
	c := newCredential(t, "ha-midrequest-fixture", provider.URL+"/v1", egress.url)

	admission, err := client.Admit(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	errExec := c.execute(admission.Context())
	notAdmitted := admission.NotAdmitted()
	admission.Done()
	if errExec == nil {
		t.Fatal("request answered 403 succeeded")
	}
	if hits.Load() != 1 {
		t.Fatalf("provider saw %d requests", hits.Load())
	}
	c.requireAvailable(t)
	if notAdmitted {
		t.Fatal("request the provider saw reported as not admitted")
	}
}
