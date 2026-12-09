package auth

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/ha"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/ha/hatest"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

const (
	haTestProvider = "ha-refusal-fixture"
	haTestModel    = "ha-refusal-model"
	haTestAuthID   = "ha-refusal-auth"

	haHTTPSTarget = "https://provider.invalid/v1/chat/completions"
	haPlainTarget = "http://provider.invalid/v1/chat/completions"
)

// installHAClient makes an HA client the process default. writerFor > 0 grants
// writer authority for that long on the fake boottime clock.
func installHAClient(t *testing.T, writerFor time.Duration) (*ha.Client, *hatest.FakeClock) {
	return installHAClientAt(t, writerFor, "")
}

// installHAClientAt is installHAClient with the egress gateway at gateway.
func installHAClientAt(t *testing.T, writerFor time.Duration, gateway string) (*ha.Client, *hatest.FakeClock) {
	t.Helper()
	clock := hatest.NewFakeClock()
	client := ha.New(ha.Options{Mode: ha.ModeEnforce, Clock: clock, EgressGateway: gateway})
	if writerFor > 0 {
		client.ApplyAuthority(hatest.WriterAuthority(clock, 1, 1, writerFor))
	}
	prev := ha.Default()
	ha.SetDefault(client)
	t.Cleanup(func() { ha.SetDefault(prev) })
	return client, clock
}

// haAdmit admits a request on client as Gate H does.
func haAdmit(t *testing.T, client *ha.Client) *ha.Admission {
	t.Helper()
	admission, err := client.Admit(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admission.Done)
	return admission
}

// haTransport routes provider traffic through the HTTP proxy at proxyAddr
// (none when empty), guarded as proxyutil guards it.
func haTransport(proxyAddr string) *http.Transport {
	tr := &http.Transport{DisableKeepAlives: true}
	if proxyAddr != "" {
		tr.Proxy = http.ProxyURL(&url.URL{Scheme: "http", Host: proxyAddr})
	}
	ha.GuardTransport(tr)
	return tr
}

// haSend sends one upstream request the way executors do: it records the
// response headers and turns an error answer into a status error.
func haSend(ctx context.Context, tr *http.Transport, target string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, nil)
	if err != nil {
		return err
	}
	resp, err := (&http.Client{Transport: tr}).Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	logging.SetResponseHeaders(ctx, resp.Header)
	if resp.StatusCode >= http.StatusBadRequest {
		return customStatusError{code: resp.StatusCode, msg: string(body)}
	}
	return nil
}

func haUpstream(tr *http.Transport, target string) func(context.Context, *Auth) (cliproxyexecutor.Response, error) {
	return func(ctx context.Context, _ *Auth) (cliproxyexecutor.Response, error) {
		if err := haSend(ctx, tr, target); err != nil {
			return cliproxyexecutor.Response{}, err
		}
		return cliproxyexecutor.Response{Payload: []byte(`{"ok":true}`)}, nil
	}
}

type haCountingStore struct{ saves atomic.Int32 }

func (s *haCountingStore) List(context.Context) ([]*Auth, error) { return nil, nil }
func (s *haCountingStore) Save(_ context.Context, auth *Auth) (string, error) {
	s.saves.Add(1)
	return auth.ID, nil
}
func (s *haCountingStore) Delete(context.Context, string) error { return nil }

type haRefusalExecutor struct {
	execute   func(ctx context.Context, auth *Auth) (cliproxyexecutor.Response, error)
	stream    func(ctx context.Context) (*cliproxyexecutor.StreamResult, error)
	refresh   func(ctx context.Context) error // nil: the refresh succeeds
	refreshes atomic.Int32
}

func (e *haRefusalExecutor) Identifier() string { return haTestProvider }

func (e *haRefusalExecutor) Execute(ctx context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return e.execute(ctx, auth)
}

func (e *haRefusalExecutor) ExecuteStream(ctx context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	return e.stream(ctx)
}

func (e *haRefusalExecutor) Refresh(ctx context.Context, auth *Auth) (*Auth, error) {
	e.refreshes.Add(1)
	if e.refresh != nil {
		if err := e.refresh(ctx); err != nil {
			return nil, err
		}
	}
	updated := auth.Clone()
	updated.Metadata["access_token"] = "fixture-token-new"
	return updated, nil
}

func (e *haRefusalExecutor) CountTokens(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, errors.New("not implemented")
}

func (e *haRefusalExecutor) HttpRequest(context.Context, *Auth, *http.Request) (*http.Response, error) {
	return nil, errors.New("not implemented")
}

// haPreparingExecutor prepares request auth, as a token mint does.
type haPreparingExecutor struct {
	*haRefusalExecutor
	prepare func(ctx context.Context) error
}

func (e *haPreparingExecutor) ShouldPrepareRequestAuth(*Auth) bool { return true }
func (e *haPreparingExecutor) PrepareRequestAuth(ctx context.Context, auth *Auth) (*Auth, error) {
	if err := e.prepare(ctx); err != nil {
		return nil, err
	}
	return auth, nil
}

type haCredentialFixture struct {
	manager *Manager
	store   *haCountingStore
	before  *Auth
	saves   int32
}

func newHACredentialFixture(t *testing.T, exec ProviderExecutor) *haCredentialFixture {
	t.Helper()
	return newHACredentialFixtureMeta(t, exec, map[string]any{"access_token": "fixture-token", "refresh_token": "fixture-refresh"})
}

// newHACredentialFixtureMeta is newHACredentialFixture with the credential's
// metadata.
func newHACredentialFixtureMeta(t *testing.T, exec ProviderExecutor, metadata map[string]any) *haCredentialFixture {
	t.Helper()
	store := &haCountingStore{}
	manager := NewManager(store, nil, nil)
	manager.RegisterExecutor(exec)
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(haTestAuthID, haTestProvider, []*registry.ModelInfo{{ID: haTestModel}})
	t.Cleanup(func() { reg.UnregisterClient(haTestAuthID) })
	if _, err := manager.Register(context.Background(), &Auth{
		ID:       haTestAuthID,
		Provider: haTestProvider,
		Status:   StatusActive,
		Metadata: metadata,
	}); err != nil {
		t.Fatal(err)
	}
	before, ok := manager.GetByID(haTestAuthID)
	if !ok {
		t.Fatal("fixture credential not registered")
	}
	return &haCredentialFixture{manager: manager, store: store, before: before, saves: store.saves.Load()}
}

func (f *haCredentialFixture) execute(ctx context.Context) error {
	return f.executeWith(ctx, cliproxyexecutor.Options{})
}

func (f *haCredentialFixture) executeWith(ctx context.Context, opts cliproxyexecutor.Options) error {
	_, err := f.manager.Execute(ctx, []string{haTestProvider}, cliproxyexecutor.Request{Model: haTestModel}, opts)
	return err
}

// requireUntouched checks the HA rule: no cooldown, status, message, counter,
// refresh failure, rejected token, quota mark or persisted write.
func (f *haCredentialFixture) requireUntouched(t *testing.T) {
	t.Helper()
	f.requireUntouchedBut(t, false)
}

// requireUntouchedBut is requireUntouched that, with rejectedToken, allows
// the in-memory mark of an access token a provider answered 401 to.
func (f *haCredentialFixture) requireUntouchedBut(t *testing.T, rejectedToken bool) {
	t.Helper()
	after, ok := f.manager.GetByID(haTestAuthID)
	if !ok {
		t.Fatal("fixture credential disappeared")
	}
	b := f.before
	switch {
	case after.Status != b.Status || after.Unavailable != b.Unavailable || after.Disabled != b.Disabled:
		t.Fatalf("status changed: %q unavailable=%v disabled=%v", after.Status, after.Unavailable, after.Disabled)
	case after.StatusMessage != "" || after.LastError != nil:
		t.Fatalf("failure recorded: message %q, last error %+v", after.StatusMessage, after.LastError)
	case !after.NextRetryAfter.IsZero() || after.Quota.Exceeded:
		t.Fatalf("cooldown recorded: next retry %v, quota %+v", after.NextRetryAfter, after.Quota)
	case len(after.ModelStates) != 0:
		for model, state := range after.ModelStates {
			t.Fatalf("model state recorded for %s: %+v", model, state)
		}
	case after.Success != b.Success || after.Failed != b.Failed:
		t.Fatalf("counters changed: success %d->%d, failed %d->%d", b.Success, after.Success, b.Failed, after.Failed)
	case after.RefreshError != nil || !after.NextRefreshAfter.Equal(b.NextRefreshAfter) || !after.LastRefreshedAt.Equal(b.LastRefreshedAt):
		t.Fatalf("refresh state changed: error %+v, next %v, last %v", after.RefreshError, after.NextRefreshAfter, after.LastRefreshedAt)
	case !rejectedToken && after.RejectedAccessToken != "":
		t.Fatalf("access token marked rejected: %q", after.RejectedAccessToken)
	case !rejectedToken && after.Generation != b.Generation:
		t.Fatalf("credential mutated: generation %d->%d", b.Generation, after.Generation)
	}
	if saves := f.store.saves.Load(); saves != f.saves {
		t.Fatalf("credential persisted %d times", saves-f.saves)
	}
}

// requireCooled checks that ordinary credential accounting still applies.
func (f *haCredentialFixture) requireCooled(t *testing.T) {
	t.Helper()
	after, _ := f.manager.GetByID(haTestAuthID)
	state := after.ModelStates[haTestModel]
	if state == nil || !state.Unavailable || state.NextRetryAfter.IsZero() || after.Failed != f.before.Failed+1 {
		t.Fatalf("provider failure not recorded: failed %d, model state %+v", after.Failed, state)
	}
}

// requireCounted checks that the failure was counted against the credential.
func (f *haCredentialFixture) requireCounted(t *testing.T) {
	t.Helper()
	if after, _ := f.manager.GetByID(haTestAuthID); after.Failed != f.before.Failed+1 {
		t.Fatalf("failure not counted: failed %d->%d", f.before.Failed, after.Failed)
	}
}

func failWith(err func(context.Context) error) func(context.Context, *Auth) (cliproxyexecutor.Response, error) {
	return func(ctx context.Context, _ *Auth) (cliproxyexecutor.Response, error) {
		return cliproxyexecutor.Response{}, err(ctx)
	}
}

func succeed(context.Context, *Auth) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{Payload: []byte(`{"ok":true}`)}, nil
}

// The egress gateway's refusal, as the transport sees it, leaves the
// credential untouched: its CONNECT refusal (also in the form without the
// reason phrase), its plain-HTTP refusal and a failed dial to it.
func TestHAEgressRefusalLeavesCredentialUntouched(t *testing.T) {
	refusing := hatest.StartProxy(t, hatest.GatewayRefusal)
	fallback := hatest.StartProxy(t, hatest.FallbackRefusal)
	down := hatest.ClosedAddr(t)
	for _, tc := range []struct{ name, gateway, target string }{
		{"connect refusal", refusing, haHTTPSTarget},
		{"connect refusal without hijack", fallback, haHTTPSTarget},
		{"plain-HTTP refusal", refusing, haPlainTarget},
		{"gateway unreachable", down, haHTTPSTarget},
	} {
		t.Run(tc.name, func(t *testing.T) {
			installHAClientAt(t, time.Minute, tc.gateway)
			exec := &haRefusalExecutor{execute: haUpstream(haTransport(tc.gateway), tc.target)}
			f := newHACredentialFixture(t, exec)
			if err := f.execute(t.Context()); err == nil {
				t.Fatal("refused request succeeded")
			}
			f.requireUntouched(t)

			exec.execute = succeed
			if err := f.execute(t.Context()); err != nil {
				t.Fatalf("request after the refusal failed: %v", err)
			}
		})
	}
}

func TestHAPrepareEgressRefusalLeavesCredentialUntouched(t *testing.T) {
	refusing := hatest.StartProxy(t, hatest.GatewayRefusal)
	installHAClientAt(t, time.Minute, refusing)
	tr := haTransport(refusing)
	exec := &haPreparingExecutor{haRefusalExecutor: &haRefusalExecutor{}, prepare: func(ctx context.Context) error {
		return haSend(ctx, tr, "https://issuer.invalid/token")
	}}
	f := newHACredentialFixture(t, exec)
	if err := f.execute(t.Context()); err == nil {
		t.Fatal("refused preparation succeeded")
	}
	f.requireUntouched(t)
}

// Finding 1 and 7: a refusal is recognised only from the transport's view of
// the egress gateway. Text, a tag a provider or another proxy sends, or
// another proxy's refusal or outage is an ordinary failure.
func TestHAForgedRefusalsStillCountAgainstCredential(t *testing.T) {
	tlsForger := httptest.NewTLSServer(http.HandlerFunc(hatest.ForgedRefusal))
	defer tlsForger.Close()
	plainForger := httptest.NewServer(http.HandlerFunc(hatest.ForgedRefusal))
	defer plainForger.Close()
	tunnel := hatest.StartProxy(t, "")
	refusing := hatest.StartProxy(t, hatest.GatewayRefusal)
	down := hatest.ClosedAddr(t)
	viaProxy := func(proxyAddr, target string) func(context.Context) error {
		tr := haTransport(proxyAddr)
		tr.TLSClientConfig = tlsForger.Client().Transport.(*http.Transport).TLSClientConfig
		return func(ctx context.Context) error { return haSend(ctx, tr, target) }
	}
	for _, tc := range []struct {
		name string
		err  func() func(context.Context) error // built after the HA client
	}{
		{"reason phrase in a transport error", func() func(context.Context) error {
			return func(context.Context) error {
				return &url.Error{Op: "Post", URL: haHTTPSTarget, Err: &net.OpError{Op: "proxyconnect", Net: "tcp", Err: errors.New(ha.EgressRefusedReason)}}
			}
		}},
		{"gateway-shaped dial error from a direct dial", func() func(context.Context) error {
			return func(context.Context) error {
				return &url.Error{Op: "Post", URL: haHTTPSTarget, Err: &net.OpError{
					Op: "proxyconnect", Net: "tcp", Err: &os.SyscallError{Syscall: "connect", Err: syscall.ECONNREFUSED},
				}}
			}
		}},
		{"provider tags 503 inside the tunnel", func() func(context.Context) error { return viaProxy(tunnel, tlsForger.URL) }},
		{"provider tags 503 directly", func() func(context.Context) error { return viaProxy("", plainForger.URL) }},
		{"another proxy refuses CONNECT", func() func(context.Context) error { return viaProxy(refusing, haHTTPSTarget) }},
		{"another proxy tags 503", func() func(context.Context) error { return viaProxy(refusing, haPlainTarget) }},
		{"another proxy unreachable", func() func(context.Context) error { return viaProxy(down, haHTTPSTarget) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The gateway is the tunnel proxy, which never refuses.
			installHAClientAt(t, time.Minute, tunnel)
			f := newHACredentialFixture(t, &haRefusalExecutor{execute: failWith(tc.err())})
			if err := f.execute(t.Context()); err == nil {
				t.Fatal("failure succeeded")
			}
			f.requireCounted(t)
		})
	}
}

// A provider 403, a tag on another status or the reason phrase inside a
// provider body is a provider answer.
func TestHAProviderFailuresStillCoolCredential(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  func(context.Context) error
	}{
		{"provider 403", func(context.Context) error {
			return customStatusError{code: http.StatusForbidden, msg: "egress refused"}
		}},
		{"tag on a 403", func(ctx context.Context) error {
			headers := http.Header{}
			headers.Set(ha.EgressRefusedHeader, "1")
			logging.SetResponseHeaders(ctx, headers)
			return customStatusError{code: http.StatusForbidden, msg: "forbidden"}
		}},
		{"reason phrase in a provider body", func(context.Context) error {
			return customStatusError{code: http.StatusForbidden, msg: ha.EgressRefusedReason}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			installHAClient(t, time.Minute)
			f := newHACredentialFixture(t, &haRefusalExecutor{execute: failWith(tc.err)})
			if err := f.execute(t.Context()); err == nil {
				t.Fatal("provider failure succeeded")
			}
			f.requireCooled(t)
		})
	}
}

// With HA mode off, the gateway's refusals keep upstream accounting.
func TestHAOffKeepsAccountingForRefusalShapes(t *testing.T) {
	if ha.Default() != nil {
		t.Fatal("HA client installed by another test")
	}
	refusing := hatest.StartProxy(t, hatest.GatewayRefusal)
	for _, tc := range []struct{ name, target string }{
		{"connect refusal", haHTTPSTarget},
		{"plain-HTTP refusal", haPlainTarget},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newHACredentialFixture(t, &haRefusalExecutor{execute: haUpstream(haTransport(refusing), tc.target)})
			if err := f.execute(t.Context()); err == nil {
				t.Fatal("failure succeeded")
			}
			f.requireCounted(t)
		})
	}
}

// A 401 near the end of the grant: Gate R refuses the refresh, so neither the
// token nor the credential may be condemned. The next writer refreshes it.
func TestHAGateRRefusedUnauthorizedLeavesCredentialUntouched(t *testing.T) {
	client, _ := installHAClient(t, time.Second)
	if !client.Writer() || client.MayRefresh() {
		t.Fatal("fixture must be a writer inside the refresh margin")
	}
	exec := &haRefusalExecutor{execute: failWith(func(context.Context) error {
		return &Error{HTTPStatus: http.StatusUnauthorized, Code: "unauthorized", Message: "401 unauthorized"}
	})}
	f := newHACredentialFixture(t, exec)
	if err := f.execute(haAdmit(t, client).Context()); err == nil {
		t.Fatal("401 succeeded")
	}
	if calls := exec.refreshes.Load(); calls != 0 {
		t.Fatalf("Gate R let %d refreshes through", calls)
	}
	f.requireUntouched(t)
}

// Round 2, item 4: Gate R applies only when a refresh would run. A 401 on a
// credential without a refresh credential, such as an API key, is the
// provider's verdict and counts, even inside the refresh margin.
func TestHAGateRSkipsUnauthorizedWithoutRefreshCredential(t *testing.T) {
	client, _ := installHAClient(t, time.Second)
	if !client.Writer() || client.MayRefresh() {
		t.Fatal("fixture must be a writer inside the refresh margin")
	}
	exec := &haRefusalExecutor{execute: failWith(func(context.Context) error {
		return &Error{HTTPStatus: http.StatusUnauthorized, Code: "unauthorized", Message: "401 unauthorized"}
	})}
	f := newHACredentialFixtureMeta(t, exec, map[string]any{"api_key": "fixture-key"})
	if err := f.execute(haAdmit(t, client).Context()); err == nil {
		t.Fatal("401 succeeded")
	}
	if calls := exec.refreshes.Load(); calls != 0 {
		t.Fatalf("refresh ran %d times without a refresh credential", calls)
	}
	f.requireCounted(t)
}

// Finding 4, request path: the refresh a 401 prompts is refused by the egress
// gateway. No issuer saw it, so neither the refresh failure nor the 401 may
// count. The provider's 401 itself still marks its token rejected in memory.
func TestHAGatewayRefusedRefreshAfterUnauthorizedLeavesCredentialUntouched(t *testing.T) {
	refusing := hatest.StartProxy(t, hatest.GatewayRefusal)
	client, _ := installHAClientAt(t, time.Minute, refusing)
	tr := haTransport(refusing)
	exec := &haRefusalExecutor{
		execute: failWith(func(context.Context) error {
			return &Error{HTTPStatus: http.StatusUnauthorized, Code: "unauthorized", Message: "401 unauthorized"}
		}),
		refresh: func(ctx context.Context) error { return haSend(ctx, tr, "https://issuer.invalid/token") },
	}
	f := newHACredentialFixture(t, exec)
	if err := f.execute(haAdmit(t, client).Context()); err == nil {
		t.Fatal("401 succeeded")
	}
	if calls := exec.refreshes.Load(); calls != 1 {
		t.Fatalf("refresh ran %d times, want 1", calls)
	}
	f.requireUntouchedBut(t, true)
}

// Finding 4, background path: a refresh the egress gateway refused returns
// ErrNotWriter, so the refresh loop retries soon and records nothing.
func TestHAGatewayRefusedBackgroundRefreshLeavesCredentialUntouched(t *testing.T) {
	refusing := hatest.StartProxy(t, hatest.GatewayRefusal)
	installHAClientAt(t, time.Minute, refusing)
	tr := haTransport(refusing)
	exec := &haRefusalExecutor{refresh: func(ctx context.Context) error { return haSend(ctx, tr, "https://issuer.invalid/token") }}
	f := newHACredentialFixture(t, exec)
	// The refresh loop's worker makes exactly this call.
	_, err := f.manager.refreshAuthForRequestAtEpoch(context.Background(), haTestAuthID, "", f.before.RegistrationEpoch)
	if !errors.Is(err, ha.ErrNotWriter) || ha.RefreshRetryAt(err).IsZero() {
		t.Fatalf("refused refresh returned %v", err)
	}
	if calls := exec.refreshes.Load(); calls != 1 {
		t.Fatalf("refresh ran %d times, want 1", calls)
	}
	f.requireUntouched(t)
}

var haCompact = cliproxyexecutor.Options{Alt: "responses/compact"}

// Finding 3: /responses/compact records availability-neutral results through
// its own path, which applies the same HA guard.
func TestHACompactNeutralResultUsesHAGuard(t *testing.T) {
	t.Run("egress refusal", func(t *testing.T) {
		refusing := hatest.StartProxy(t, hatest.GatewayRefusal)
		client, _ := installHAClientAt(t, time.Minute, refusing)
		f := newHACredentialFixture(t, &haRefusalExecutor{execute: haUpstream(haTransport(refusing), haPlainTarget)})
		if err := f.executeWith(haAdmit(t, client).Context(), haCompact); err == nil {
			t.Fatal("refused compact succeeded")
		}
		f.requireUntouched(t)
	})
	t.Run("authority lapsed mid-request", func(t *testing.T) {
		client, clock := installHAClient(t, time.Minute)
		f := newHACredentialFixture(t, &haRefusalExecutor{execute: failWith(func(context.Context) error {
			clock.Advance(2 * time.Minute)
			return customStatusError{code: http.StatusInternalServerError, msg: "upstream failed"}
		})})
		if err := f.executeWith(haAdmit(t, client).Context(), haCompact); err == nil {
			t.Fatal("compact failure succeeded")
		}
		f.requireUntouched(t)
	})
	t.Run("provider failure on a writer", func(t *testing.T) {
		client, _ := installHAClient(t, time.Minute)
		f := newHACredentialFixture(t, &haRefusalExecutor{execute: failWith(func(context.Context) error {
			return customStatusError{code: http.StatusInternalServerError, msg: "upstream failed"}
		})})
		if err := f.executeWith(haAdmit(t, client).Context(), haCompact); err == nil {
			t.Fatal("compact failure succeeded")
		}
		f.requireCounted(t)
	})
}

// Finding 2: once any attempt of a request reached a provider, the request is
// not reported as not admitted, whatever that attempt's outcome, so a later
// error answer is never made replayable at the other site.
func TestHAReachedAttemptIsNeverNotAdmitted(t *testing.T) {
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "upstream failed", http.StatusInternalServerError)
	}))
	defer provider.Close()
	refusing := hatest.StartProxy(t, hatest.GatewayRefusal)
	for _, tc := range []struct {
		name string
		opts cliproxyexecutor.Options
		then func(*testing.T) func(context.Context, *Auth) (cliproxyexecutor.Response, error)
	}{
		{"success", cliproxyexecutor.Options{}, func(*testing.T) func(context.Context, *Auth) (cliproxyexecutor.Response, error) {
			return succeed
		}},
		{"compact neutral failure", haCompact, func(*testing.T) func(context.Context, *Auth) (cliproxyexecutor.Response, error) {
			return haUpstream(haTransport(""), provider.URL)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, _ := installHAClientAt(t, time.Minute, refusing)
			exec := &haRefusalExecutor{execute: haUpstream(haTransport(refusing), haPlainTarget)}
			f := newHACredentialFixture(t, exec)
			admission := haAdmit(t, client)
			_ = f.executeWith(admission.Context(), tc.opts)
			if !admission.NotAdmitted() {
				t.Fatal("refused request not reported as not admitted")
			}
			exec.execute = tc.then(t)
			_ = f.executeWith(admission.Context(), tc.opts)
			if admission.NotAdmitted() {
				t.Fatal("request that reached a provider reported as not admitted")
			}
		})
	}
}

// Round 2, item 3: a stream whose first payload arrived reached its provider.
// After a refused first attempt, the request must not be reported as not
// admitted while the stream runs or after it fails mid-way, or the handler
// would answer the replayable 503 for a request the provider billed.
func TestHAStartedStreamIsNeverNotAdmitted(t *testing.T) {
	refusing := hatest.StartProxy(t, hatest.GatewayRefusal)
	client, _ := installHAClientAt(t, time.Minute, refusing)
	tr := haTransport(refusing)
	exec := &haRefusalExecutor{stream: func(ctx context.Context) (*cliproxyexecutor.StreamResult, error) {
		return nil, haSend(ctx, tr, haPlainTarget)
	}}
	f := newHACredentialFixture(t, exec)
	admission := haAdmit(t, client)
	stream := func() (*cliproxyexecutor.StreamResult, error) {
		return f.manager.ExecuteStream(admission.Context(), []string{haTestProvider}, cliproxyexecutor.Request{Model: haTestModel}, cliproxyexecutor.Options{})
	}
	if _, err := stream(); err == nil {
		t.Fatal("refused stream started")
	}
	if !admission.NotAdmitted() {
		t.Fatal("refused stream not reported as not admitted")
	}

	cut := make(chan struct{})
	exec.stream = func(context.Context) (*cliproxyexecutor.StreamResult, error) {
		chunks := make(chan cliproxyexecutor.StreamChunk)
		go func() {
			defer close(chunks)
			chunks <- cliproxyexecutor.StreamChunk{Payload: []byte("data: {}\n\n")}
			<-cut
			chunks <- cliproxyexecutor.StreamChunk{Err: customStatusError{code: http.StatusBadGateway, msg: "upstream reset"}}
		}()
		return &cliproxyexecutor.StreamResult{Chunks: chunks}, nil
	}
	result, err := stream()
	if err != nil {
		t.Fatal(err)
	}
	if chunk := <-result.Chunks; chunk.Err != nil || len(chunk.Payload) == 0 {
		t.Fatalf("first chunk = %+v", chunk)
	}
	if admission.NotAdmitted() {
		t.Fatal("running stream reported as not admitted")
	}
	close(cut)
	for range result.Chunks {
	}
	if admission.NotAdmitted() {
		t.Fatal("stream cut mid-way reported as not admitted")
	}
}

// haCreditsExecutor is an Antigravity executor: the haRefusalExecutor under
// the provider name the credits fallback serves.
type haCreditsExecutor struct{ *haRefusalExecutor }

func (haCreditsExecutor) Identifier() string { return "antigravity" }

// haResultHook records the results accounting saw, and whether each came from
// a credits attempt.
type haResultHook struct {
	NoopHook
	mu      sync.Mutex
	results []Result
	credits []bool
}

func (h *haResultHook) OnResult(ctx context.Context, result Result) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.results = append(h.results, result)
	h.credits = append(h.credits, AntigravityCreditsRequested(ctx))
}

// Round 2, item 5: each Antigravity credits attempt has its own egress
// record, so the gateway's refusal of it is recognised and never recorded.
func TestHAAntigravityCreditsRefusalIsNotRecorded(t *testing.T) {
	const authID, model = "ha-credits-auth", "claude-ha-credits-model"
	refusing := hatest.StartProxy(t, hatest.GatewayRefusal)
	client, _ := installHAClientAt(t, time.Minute, refusing)
	tr := haTransport(refusing)
	var creditsAttempts atomic.Int32
	exec := haCreditsExecutor{&haRefusalExecutor{execute: func(ctx context.Context, _ *Auth) (cliproxyexecutor.Response, error) {
		if !AntigravityCreditsRequested(ctx) {
			return cliproxyexecutor.Response{}, &Error{HTTPStatus: http.StatusServiceUnavailable, Message: "MODEL_CAPACITY_EXHAUSTED"}
		}
		creditsAttempts.Add(1)
		return cliproxyexecutor.Response{}, haSend(ctx, tr, haHTTPSTarget)
	}}}
	hook := &haResultHook{}
	manager := NewManager(nil, nil, hook)
	manager.SetConfig(&internalconfig.Config{QuotaExceeded: internalconfig.QuotaExceeded{AntigravityCredits: true}})
	manager.SetRetryConfig(0, 0, 1)
	manager.RegisterExecutor(exec)
	if _, err := manager.Register(context.Background(), &Auth{ID: authID, Provider: "antigravity", Status: StatusActive}); err != nil {
		t.Fatal(err)
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(authID, "antigravity", []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() { reg.UnregisterClient(authID) })
	manager.RefreshSchedulerEntry(authID)

	if _, err := manager.Execute(haAdmit(t, client).Context(), []string{"antigravity"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{}); err == nil {
		t.Fatal("refused credits attempt succeeded")
	}
	if creditsAttempts.Load() == 0 {
		t.Fatal("credits fallback did not run")
	}
	hook.mu.Lock()
	defer hook.mu.Unlock()
	for i, credits := range hook.credits {
		if credits {
			t.Fatalf("refused credits attempt recorded: %+v", hook.results[i])
		}
	}
	if len(hook.results) == 0 {
		t.Fatal("the capacity failure before the fallback was not recorded")
	}
}

// Addendum: when the grant lapses while a request is upstream, no answer or
// transport error from that attempt can cool or mark the credential.
func TestHALapseMidRequestNeverTouchesCredential(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"401", &Error{HTTPStatus: http.StatusUnauthorized, Code: "unauthorized", Message: "401 unauthorized"}},
		{"402", customStatusError{code: http.StatusPaymentRequired, msg: "payment required"}},
		{"403", customStatusError{code: http.StatusForbidden, msg: "forbidden"}},
		{"429", customStatusError{code: http.StatusTooManyRequests, msg: "rate limited"}},
		{"500", customStatusError{code: http.StatusInternalServerError, msg: "internal"}},
		{"502", customStatusError{code: http.StatusBadGateway, msg: "upstream unavailable"}},
		{"503", customStatusError{code: http.StatusServiceUnavailable, msg: "unavailable"}},
		{"transport error", &url.Error{Op: "Post", URL: haHTTPSTarget, Err: &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, clock := installHAClient(t, time.Minute)
			exec := &haRefusalExecutor{execute: failWith(func(context.Context) error {
				clock.Advance(2 * time.Minute)
				return tc.err
			})}
			f := newHACredentialFixture(t, exec)
			if err := f.execute(haAdmit(t, client).Context()); err == nil {
				t.Fatal("failure succeeded")
			}
			if client.Writer() {
				t.Fatal("fixture still writer")
			}
			if calls := exec.refreshes.Load(); calls != 0 {
				t.Fatalf("lapsed node refreshed %d times", calls)
			}
			f.requireUntouched(t)
		})
	}
}

// fenceStream starts a stream on an admitted context, fences the proxy after
// the first chunk and drains the stream. regrant re-acquires authority on a
// new incarnation before the cut stream is recorded. dropErr makes the
// executor end the cut stream without an error, as some executors do.
func fenceStream(t *testing.T, regrant, dropErr bool) *haCredentialFixture {
	t.Helper()
	client, clock := installHAClient(t, time.Minute)
	admission := haAdmit(t, client)
	cut := make(chan struct{})
	exec := &haRefusalExecutor{stream: func(ctx context.Context) (*cliproxyexecutor.StreamResult, error) {
		chunks := make(chan cliproxyexecutor.StreamChunk)
		go func() {
			defer close(chunks)
			chunks <- cliproxyexecutor.StreamChunk{Payload: []byte("data: {}\n\n")}
			<-ctx.Done()
			<-cut
			if !dropErr {
				chunks <- cliproxyexecutor.StreamChunk{Err: ctx.Err()}
			}
		}()
		return &cliproxyexecutor.StreamResult{Chunks: chunks}, nil
	}}
	f := newHACredentialFixture(t, exec)
	result, err := f.manager.ExecuteStream(admission.Context(), []string{haTestProvider}, cliproxyexecutor.Request{Model: haTestModel}, cliproxyexecutor.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if chunk := <-result.Chunks; chunk.Err != nil || len(chunk.Payload) == 0 {
		t.Fatalf("first chunk = %+v", chunk)
	}
	client.ApplyAuthority(ha.Authority{Seq: 2, Role: ha.RoleStandby, Incarnation: 1, Admission: "closed"})
	if admission.Context().Err() == nil {
		t.Fatal("fence did not cancel the admitted request")
	}
	if regrant {
		client.ApplyAuthority(hatest.WriterAuthority(clock, 3, 2, time.Minute))
		if !client.MayRefresh() {
			t.Fatal("authority not re-acquired")
		}
	}
	close(cut)
	for range result.Chunks {
	}
	return f
}

func TestHAFencedStreamLeavesCredentialUntouched(t *testing.T) {
	fenceStream(t, false, false).requireUntouched(t)
}

func TestHAFencedStreamAfterRegrantLeavesCredentialUntouched(t *testing.T) {
	fenceStream(t, true, false).requireUntouched(t)
}

// Finding 6: a fenced stream whose executor drops the error is not recorded
// as a success either.
func TestHAFencedStreamWithoutErrorLeavesCredentialUntouched(t *testing.T) {
	for _, regrant := range []bool{false, true} {
		fenceStream(t, regrant, true).requireUntouched(t)
	}
}

// Already safe: the non-stream path returns the context error before any result is recorded.
func TestHAFencedRequestLeavesCredentialUntouched(t *testing.T) {
	client, _ := installHAClient(t, time.Minute)
	admission := haAdmit(t, client)
	started := make(chan struct{})
	exec := &haRefusalExecutor{execute: func(ctx context.Context, _ *Auth) (cliproxyexecutor.Response, error) {
		close(started)
		<-ctx.Done()
		return cliproxyexecutor.Response{}, ctx.Err()
	}}
	f := newHACredentialFixture(t, exec)
	done := make(chan error, 1)
	go func() { done <- f.execute(admission.Context()) }()
	<-started
	client.ApplyAuthority(ha.Authority{Seq: 2, Role: ha.RoleStandby, Incarnation: 1, Admission: "closed"})
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("fenced request error = %v", err)
	}
	f.requireUntouched(t)
}
