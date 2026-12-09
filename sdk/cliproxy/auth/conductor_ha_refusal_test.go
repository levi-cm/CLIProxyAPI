package auth

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/ha"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/ha/hatest"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// The two-site HA egress gateway refuses with this CONNECT reason phrase and
// tags plain-HTTP refusals with this header. The literals pin the wire format.
const (
	haTestRefusedReason = "cliproxy-ha egress refused"
	haTestRefusedHeader = "X-CLIProxy-Egress-Refused"
)

const (
	haTestProvider = "ha-refusal-fixture"
	haTestModel    = "ha-refusal-model"
	haTestAuthID   = "ha-refusal-auth"
)

// installHAClient makes an HA client the process default. writerFor > 0 grants
// writer authority for that long on the fake boottime clock.
func installHAClient(t *testing.T, writerFor time.Duration) (*ha.Client, *hatest.FakeClock) {
	t.Helper()
	clock := hatest.NewFakeClock()
	client := ha.New(ha.Options{Clock: clock})
	if writerFor > 0 {
		client.ApplyAuthority(hatest.WriterAuthority(clock, 1, 1, writerFor))
	}
	prev := ha.Default()
	ha.SetDefault(client)
	t.Cleanup(func() { ha.SetDefault(prev) })
	return client, clock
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
	refreshes atomic.Int32
}

func (e *haRefusalExecutor) Identifier() string { return haTestProvider }

func (e *haRefusalExecutor) Execute(ctx context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return e.execute(ctx, auth)
}

func (e *haRefusalExecutor) ExecuteStream(ctx context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	return e.stream(ctx)
}

func (e *haRefusalExecutor) Refresh(_ context.Context, auth *Auth) (*Auth, error) {
	e.refreshes.Add(1)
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

// haPreparingExecutor fails request auth preparation, as a token mint through
// the egress gateway does when the gateway refuses.
type haPreparingExecutor struct {
	*haRefusalExecutor
	prepareErr error
}

func (e *haPreparingExecutor) ShouldPrepareRequestAuth(*Auth) bool { return true }
func (e *haPreparingExecutor) PrepareRequestAuth(context.Context, *Auth) (*Auth, error) {
	return nil, e.prepareErr
}

type haCredentialFixture struct {
	manager *Manager
	store   *haCountingStore
	before  *Auth
	saves   int32
}

func newHACredentialFixture(t *testing.T, exec ProviderExecutor) *haCredentialFixture {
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
		Metadata: map[string]any{"access_token": "fixture-token", "refresh_token": "fixture-refresh"},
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
	_, err := f.manager.Execute(ctx, []string{haTestProvider}, cliproxyexecutor.Request{Model: haTestModel}, cliproxyexecutor.Options{})
	return err
}

// requireUntouched checks the HA rule: no cooldown, status, message, counter,
// rejected token, quota mark or persisted write.
func (f *haCredentialFixture) requireUntouched(t *testing.T) {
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
	case after.RejectedAccessToken != "":
		t.Fatalf("access token marked rejected: %q", after.RejectedAccessToken)
	case after.Generation != b.Generation:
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

func connectRefusal() error {
	return &url.Error{Op: "Post", URL: "https://provider.invalid/v1/chat/completions", Err: errors.New(haTestRefusedReason)}
}

// setRefusalTag records response headers as the transport delivers them.
func setRefusalTag(ctx context.Context) {
	headers := http.Header{}
	headers.Set(haTestRefusedHeader, "1")
	headers.Set("Content-Type", "text/plain; charset=utf-8")
	logging.SetResponseHeaders(ctx, headers)
}

func taggedRefusal(ctx context.Context) error {
	setRefusalTag(ctx)
	return customStatusError{code: http.StatusServiceUnavailable, msg: haTestRefusedReason + "\n"}
}

func failWith(err func(context.Context) error) func(context.Context, *Auth) (cliproxyexecutor.Response, error) {
	return func(ctx context.Context, _ *Auth) (cliproxyexecutor.Response, error) {
		return cliproxyexecutor.Response{}, err(ctx)
	}
}

func TestHAEgressRefusalLeavesCredentialUntouched(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  func(context.Context) error
	}{
		{"connect reason phrase", func(context.Context) error { return connectRefusal() }},
		{"tagged plain-HTTP 503", taggedRefusal},
		{"gateway unreachable", func(context.Context) error {
			return &url.Error{Op: "Post", URL: "http://provider.invalid/v1/chat/completions", Err: &net.OpError{
				Op: "proxyconnect", Net: "tcp", Err: &os.SyscallError{Syscall: "connect", Err: syscall.ECONNREFUSED},
			}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			installHAClient(t, time.Minute)
			exec := &haRefusalExecutor{execute: failWith(tc.err)}
			f := newHACredentialFixture(t, exec)
			if err := f.execute(t.Context()); err == nil {
				t.Fatal("refused request succeeded")
			}
			f.requireUntouched(t)

			exec.execute = func(context.Context, *Auth) (cliproxyexecutor.Response, error) {
				return cliproxyexecutor.Response{Payload: []byte(`{"ok":true}`)}, nil
			}
			if err := f.execute(t.Context()); err != nil {
				t.Fatalf("request after the refusal failed: %v", err)
			}
		})
	}
}

func TestHAPrepareEgressRefusalLeavesCredentialUntouched(t *testing.T) {
	installHAClient(t, time.Minute)
	exec := &haPreparingExecutor{haRefusalExecutor: &haRefusalExecutor{}, prepareErr: connectRefusal()}
	f := newHACredentialFixture(t, exec)
	if err := f.execute(t.Context()); err == nil {
		t.Fatal("refused preparation succeeded")
	}
	f.requireUntouched(t)
}

// Only our gateway's tagged 503 counts. A provider 403, a tag on another status
// or the reason phrase inside a provider body is a provider answer.
func TestHAProviderFailuresStillCoolCredential(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  func(context.Context) error
	}{
		{"provider 403", func(context.Context) error {
			return customStatusError{code: http.StatusForbidden, msg: "egress refused"}
		}},
		{"tag on a 403", func(ctx context.Context) error {
			setRefusalTag(ctx)
			return customStatusError{code: http.StatusForbidden, msg: "forbidden"}
		}},
		{"reason phrase in a provider body", func(context.Context) error {
			return customStatusError{code: http.StatusForbidden, msg: haTestRefusedReason}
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

// With HA mode off, refusal-shaped failures keep upstream accounting.
func TestHAOffKeepsAccountingForRefusalShapes(t *testing.T) {
	if ha.Default() != nil {
		t.Fatal("HA client installed by another test")
	}
	for _, tc := range []struct {
		name string
		err  func(context.Context) error
	}{
		{"connect reason phrase", func(context.Context) error { return connectRefusal() }},
		{"tagged plain-HTTP 503", taggedRefusal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newHACredentialFixture(t, &haRefusalExecutor{execute: failWith(tc.err)})
			if err := f.execute(t.Context()); err == nil {
				t.Fatal("failure succeeded")
			}
			f.requireCooled(t)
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
	if err := f.execute(t.Context()); err == nil {
		t.Fatal("401 succeeded")
	}
	if calls := exec.refreshes.Load(); calls != 0 {
		t.Fatalf("Gate R let %d refreshes through", calls)
	}
	f.requireUntouched(t)
}

// A writer that lost authority must not record or persist any failure.
func TestHAFailureAfterAuthorityLossLeavesCredentialUntouched(t *testing.T) {
	client, clock := installHAClient(t, time.Minute)
	exec := &haRefusalExecutor{execute: func(context.Context, *Auth) (cliproxyexecutor.Response, error) {
		clock.Advance(2 * time.Minute)
		return cliproxyexecutor.Response{}, customStatusError{code: http.StatusForbidden, msg: "forbidden"}
	}}
	f := newHACredentialFixture(t, exec)
	if err := f.execute(t.Context()); err == nil {
		t.Fatal("failure succeeded")
	}
	if client.Writer() {
		t.Fatal("fixture still writer")
	}
	f.requireUntouched(t)
}

// fenceStream starts a stream on an admitted context, fences the proxy after
// the first chunk and drains the stream. regrant re-acquires authority on a
// new incarnation before the cut stream is recorded.
func fenceStream(t *testing.T, regrant bool) *haCredentialFixture {
	t.Helper()
	client, clock := installHAClient(t, time.Minute)
	admission, err := client.Admit(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer admission.Done()
	cut := make(chan struct{})
	exec := &haRefusalExecutor{stream: func(ctx context.Context) (*cliproxyexecutor.StreamResult, error) {
		chunks := make(chan cliproxyexecutor.StreamChunk)
		go func() {
			defer close(chunks)
			chunks <- cliproxyexecutor.StreamChunk{Payload: []byte("data: {}\n\n")}
			<-ctx.Done()
			<-cut
			chunks <- cliproxyexecutor.StreamChunk{Err: ctx.Err()}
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
	fenceStream(t, false).requireUntouched(t)
}

func TestHAFencedStreamAfterRegrantLeavesCredentialUntouched(t *testing.T) {
	fenceStream(t, true).requireUntouched(t)
}

// Already safe: the non-stream path returns the context error before any result is recorded.
func TestHAFencedRequestLeavesCredentialUntouched(t *testing.T) {
	client, _ := installHAClient(t, time.Minute)
	admission, err := client.Admit(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer admission.Done()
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
