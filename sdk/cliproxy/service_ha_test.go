package cliproxy

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/buildinfo"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/ha"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/ha/hatest"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// Tests in this file swap the process-wide ha.Default and must not run in parallel.

func installHADefaultForTest(t *testing.T, client *ha.Client) {
	t.Helper()
	prev := ha.Default()
	ha.SetDefault(client)
	t.Cleanup(func() { ha.SetDefault(prev) })
}

type haRefreshExecutor struct {
	refreshCalls  atomic.Int64
	beforeRefresh func()
}

func (e *haRefreshExecutor) Identifier() string { return "ha-test" }

func (e *haRefreshExecutor) Execute(context.Context, *coreauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, nil
}

func (e *haRefreshExecutor) ExecuteStream(context.Context, *coreauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	return nil, errors.New("not implemented")
}

func (e *haRefreshExecutor) Refresh(_ context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	e.refreshCalls.Add(1)
	if e.beforeRefresh != nil {
		e.beforeRefresh()
	}
	updated := auth.Clone()
	updated.Metadata = map[string]any{"access_token": "fixture-new-access", "refresh_token": "fixture-refresh"}
	return updated, nil
}

func (e *haRefreshExecutor) CountTokens(context.Context, *coreauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, nil
}

func (e *haRefreshExecutor) HttpRequest(context.Context, *coreauth.Auth, *http.Request) (*http.Response, error) {
	return nil, errors.New("not implemented")
}

type haCountingStore struct {
	saves   atomic.Int64
	deletes atomic.Int64
}

func (s *haCountingStore) List(context.Context) ([]*coreauth.Auth, error) { return nil, nil }

func (s *haCountingStore) Save(_ context.Context, auth *coreauth.Auth) (string, error) {
	s.saves.Add(1)
	return auth.ID, nil
}

func (s *haCountingStore) Delete(context.Context, string) error {
	s.deletes.Add(1)
	return nil
}

type haRefreshFixture struct {
	manager  *coreauth.Manager
	executor *haRefreshExecutor
	store    *haCountingStore
	id       string
}

func newHARefreshFixture(t *testing.T) *haRefreshFixture {
	t.Helper()
	store := &haCountingStore{}
	executor := &haRefreshExecutor{}
	manager := coreauth.NewManager(store, &coreauth.RoundRobinSelector{}, nil)
	manager.RegisterExecutor(executor)
	auth := &coreauth.Auth{
		ID:               "ha-fixture",
		Provider:         "ha-test",
		Status:           coreauth.StatusError,
		Unavailable:      true,
		LastError:        &coreauth.Error{Code: "unauthorized", Message: "fixture"},
		NextRefreshAfter: time.Unix(1_700_000_000, 0).UTC(),
		Metadata:         map[string]any{"access_token": "fixture-old-access", "refresh_token": "fixture-refresh"},
	}
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("register: %v", errRegister)
	}
	return &haRefreshFixture{manager: manager, executor: executor, store: store, id: auth.ID}
}

// refreshState is the auth state Gate R must leave untouched.
type refreshState struct {
	Status           coreauth.Status
	Unavailable      bool
	LastError        *coreauth.Error
	RefreshFailures  int
	RequiresSignIn   bool
	NextRefreshAfter time.Time
	LastRefreshedAt  time.Time
	AccessToken      any
	Saves, Deletes   int64
}

func (f *haRefreshFixture) state(t *testing.T) refreshState {
	t.Helper()
	current, ok := f.manager.GetByID(f.id)
	if !ok {
		t.Fatal("fixture auth missing")
	}
	var lastError *coreauth.Error
	if current.LastError != nil {
		copied := *current.LastError
		lastError = &copied
	}
	return refreshState{
		Status:           current.Status,
		Unavailable:      current.Unavailable,
		LastError:        lastError,
		RefreshFailures:  current.RefreshFailures,
		RequiresSignIn:   current.RequiresSignIn,
		NextRefreshAfter: current.NextRefreshAfter,
		LastRefreshedAt:  current.LastRefreshedAt,
		AccessToken:      current.Metadata["access_token"],
		Saves:            f.store.saves.Load(),
		Deletes:          f.store.deletes.Load(),
	}
}

func TestGateRRefusesRefreshWithoutAuthorityChange(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*ha.Client, *hatest.FakeClock)
	}{
		{"no authority", func(*ha.Client, *hatest.FakeClock) {}},
		{"standby", func(c *ha.Client, clock *hatest.FakeClock) {
			auth := hatest.WriterAuthority(clock, 1, 1, time.Hour)
			auth.Role = ha.RoleStandby
			c.ApplyAuthority(auth)
		}},
		{"writer below refresh margin", func(c *ha.Client, clock *hatest.FakeClock) {
			c.ApplyAuthority(hatest.WriterAuthority(clock, 1, 1, ha.MinRefreshMargin-time.Millisecond))
		}},
		{"writer past deadline", func(c *ha.Client, clock *hatest.FakeClock) {
			c.ApplyAuthority(hatest.WriterAuthority(clock, 1, 1, time.Minute))
			clock.Advance(time.Minute)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clock := hatest.NewFakeClock()
			client := ha.New(ha.Options{SocketPath: "unused", Clock: clock})
			tc.setup(client, clock)
			installHADefaultForTest(t, client)

			fixture := newHARefreshFixture(t)
			before := fixture.state(t)
			_, errRefresh := fixture.manager.ForceRefreshAuth(context.Background(), fixture.id)
			if !errors.Is(errRefresh, ha.ErrNotWriter) {
				t.Fatalf("ForceRefreshAuth = %v, want ErrNotWriter", errRefresh)
			}
			if calls := fixture.executor.refreshCalls.Load(); calls != 0 {
				t.Fatalf("executor Refresh called %d times on a non-writer", calls)
			}
			if after := fixture.state(t); !reflect.DeepEqual(before, after) {
				t.Fatalf("Gate R changed auth state:\nbefore %+v\nafter  %+v", before, after)
			}
		})
	}
}

func TestGateRAllowsWriterAndObserve(t *testing.T) {
	for _, tc := range []struct {
		name  string
		mode  ha.Mode
		setup func(*ha.Client, *hatest.FakeClock)
	}{
		{"writer", ha.ModeEnforce, func(c *ha.Client, clock *hatest.FakeClock) {
			c.ApplyAuthority(hatest.WriterAuthority(clock, 1, 1, time.Hour))
		}},
		{"observe without authority", ha.ModeObserve, func(*ha.Client, *hatest.FakeClock) {}},
		{"HA off", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var client *ha.Client
			if tc.setup != nil {
				clock := hatest.NewFakeClock()
				client = ha.New(ha.Options{SocketPath: "unused", Mode: tc.mode, Clock: clock})
				tc.setup(client, clock)
			}
			installHADefaultForTest(t, client)

			fixture := newHARefreshFixture(t)
			refreshed, errRefresh := fixture.manager.ForceRefreshAuth(context.Background(), fixture.id)
			if errRefresh != nil {
				t.Fatalf("ForceRefreshAuth: %v", errRefresh)
			}
			if fixture.executor.refreshCalls.Load() != 1 || refreshed.Metadata["access_token"] != "fixture-new-access" {
				t.Fatalf("refresh did not run: calls=%d token=%v", fixture.executor.refreshCalls.Load(), refreshed.Metadata["access_token"])
			}
		})
	}
}

func TestStartHAFromEnvOff(t *testing.T) {
	installHADefaultForTest(t, nil)
	if client, err := (&Service{}).startHAFromEnv(context.Background(), func(string) string { return "" }); client != nil || err != nil {
		t.Fatal("HA client created without CLIPROXY_HA_SOCKET")
	}
	if ha.Default() != nil {
		t.Fatal("ha.Default set with HA off")
	}
}

func TestStartHAFromEnvConnectsToAgent(t *testing.T) {
	installHADefaultForTest(t, nil)
	agent := hatest.NewAgent(t)
	env := map[string]string{ha.EnvSocket: agent.Path, ha.EnvMode: "observe"}
	ctx, cancel := context.WithCancel(context.Background())

	s := &Service{}
	client, err := s.startHAFromEnv(ctx, func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.stopHA)
	if client == nil || ha.Default() != client || client.Mode() != ha.ModeObserve {
		t.Fatalf("client=%v default=%v", client, ha.Default())
	}
	t.Cleanup(func() {
		cancel()
		hatest.WaitFor(t, "HA client shutdown", func() bool { return !client.Connected() && !client.Writer() })
	})

	hello := agent.Accept()
	if hello["version"] != buildinfo.Version || hello["proto"] != float64(ha.ProtocolVersion) {
		t.Fatalf("hello = %v", hello)
	}
	agent.SendAuthority(hatest.WriterAuthority(ha.SystemClock(), 1, 2, time.Hour))
	agent.Drain()
	if !client.Writer() {
		t.Fatal("authority from the agent not applied")
	}

	if again, errAgain := s.startHAFromEnv(ctx, func(k string) string { return env[k] }); errAgain != nil || again != client {
		t.Fatal("second start must reuse the installed client")
	}
	if client.Started() {
		t.Fatal("started before markHAStarted")
	}
	client.MarkStarted()
	if !client.Started() {
		t.Fatal("markHAStarted did not mark the client")
	}
}

type observedHAClock struct {
	*hatest.FakeClock
	read  chan struct{}
	armed atomic.Bool
}

func (c *observedHAClock) NowBoottimeNs() int64 {
	now := c.FakeClock.NowBoottimeNs()
	if c.armed.Swap(false) {
		close(c.read)
	}
	return now
}

func TestGateRRechecksQueuedRefresh(t *testing.T) {
	for _, change := range []string{"deadline", "margin", "incarnation"} {
		t.Run(change, func(t *testing.T) {
			clock := &observedHAClock{FakeClock: hatest.NewFakeClock(), read: make(chan struct{})}
			client := ha.New(ha.Options{Clock: clock})
			client.ApplyAuthority(hatest.WriterAuthority(clock, 1, 1, 10*time.Second))
			installHADefaultForTest(t, client)
			f := newHARefreshFixture(t)
			entered, release := make(chan struct{}), make(chan struct{})
			f.executor.beforeRefresh = func() {
				if f.executor.refreshCalls.Load() == 1 {
					close(entered)
					<-release
				}
			}
			first, second := make(chan error, 1), make(chan error, 1)
			refresh := func(result chan<- error) {
				_, err := f.manager.ForceRefreshAuth(context.Background(), f.id)
				result <- err
			}
			go refresh(first)
			<-entered // first caller holds the per-credential lock
			before := f.state(t)
			clock.armed.Store(true)
			go refresh(second)
			<-clock.read          // second caller sampled the original writer while the lock was held
			_ = client.Snapshot() // synchronize with the completed Gate R check
			switch change {
			case "deadline":
				clock.Advance(10 * time.Second)
			case "margin":
				clock.Advance(9 * time.Second)
			case "incarnation":
				client.ApplyAuthority(hatest.WriterAuthority(clock, 2, 2, 10*time.Second))
			}
			close(release)
			if err := <-first; err != nil {
				t.Fatalf("first refresh: %v", err)
			}
			if err := <-second; !errors.Is(err, ha.ErrNotWriter) {
				t.Fatalf("queued refresh = %v, want quiet refusal", err)
			}
			after := f.state(t)
			if f.executor.refreshCalls.Load() != 1 || after.Saves != before.Saves+1 || after.RefreshFailures != 0 || after.LastError != nil || after.RequiresSignIn {
				t.Fatalf("extra executor call or credential mutation: calls=%d, state=%+v", f.executor.refreshCalls.Load(), after)
			}
		})
	}
}

func TestHAServiceTeardownAndRestart(t *testing.T) {
	installHADefaultForTest(t, nil)
	agent := hatest.NewAgent(t)
	t.Setenv(ha.EnvSocket, agent.Path)
	first := &Service{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := first.startHA(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(first.stopHA)
	agent.Accept()
	previous := ha.Default()
	previous.MarkStarted()
	if err := first.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if ha.Default() != nil || previous.Connected() {
		t.Fatal("Shutdown returned with stale HA client or live IPC session")
	}
	second := &Service{}
	if _, err := second.startHA(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(second.stopHA)
	agent.Accept()
	defer second.Shutdown(context.Background())
	client := ha.Default()
	if client == nil || client == previous || client.Started() {
		t.Fatal("restart did not install a fresh client")
	}
	replacement := ha.New(ha.Options{})
	ha.SetDefault(replacement)
	if err := second.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if client.Connected() || ha.Default() != replacement {
		t.Fatal("shutdown stopped or cleared the wrong client")
	}
	ha.SetDefault(nil)
	t.Setenv(ha.EnvSocket, "")
	off := &Service{}
	if client, err := off.startHA(ctx); client != nil || err != nil {
		t.Fatalf("HA off: %v %v", client, err)
	}
	if ha.Default() != nil {
		t.Fatal("HA-off restart installed a client")
	}
}

// Round 2, item 2: at HA start every configured provider egress path that
// bypasses the egress gateway is logged at error level, naming its source and
// credential ID, never the proxy's credentials. Loopback names match.
func TestHAStartLogsEgressBypass(t *testing.T) {
	client := ha.New(ha.Options{Clock: hatest.NewFakeClock(), EgressGateway: "localhost:18080"})
	manager := coreauth.NewManager(nil, nil, nil)
	for id, proxyURL := range map[string]string{
		"ha-egress-gateway": "http://127.0.0.1:18080",
		"ha-egress-other":   "http://fixture-user:fixture-secret@proxy.example:3128",
		"ha-egress-socks":   "socks5://127.0.0.1:18080",
		"ha-egress-direct":  "direct",
		"ha-egress-global":  "",
	} {
		if _, err := manager.Register(context.Background(), &coreauth.Auth{ID: id, Provider: "ha-test", ProxyURL: proxyURL}); err != nil {
			t.Fatal(err)
		}
	}
	cfg := &config.Config{}
	cfg.ProxyURL = "http://LOCALHOST:18080"
	s := &Service{cfg: cfg, coreManager: manager}
	env := map[string]string{"HTTPS_PROXY": "http://127.0.0.1:18080", "http_proxy": "http://proxy.example:3128"}

	logs := hatest.CaptureErrors(t)
	s.checkHAEgress(client, func(key string) string { return env[key] })
	lines := logs.Lines()
	bypass := map[string]string{
		"credential ha-egress-other":  "proxy=\"http://proxy.example:3128\"",
		"credential ha-egress-socks":  "proxy=\"socks5://127.0.0.1:18080\"",
		"credential ha-egress-direct": "proxy disabled",
		"source=HTTP_PROXY":           "proxy=\"http://proxy.example:3128\"",
	}
	for source, detail := range bypass {
		if !logs.Has(source, detail, "set it to http://127.0.0.1:18080") {
			t.Errorf("no error log for %s with %s in %q", source, detail, lines)
		}
	}
	if len(lines) != len(bypass) {
		t.Errorf("got %d error logs, want %d: %q", len(lines), len(bypass), lines)
	}
	for _, line := range lines {
		if strings.Contains(line, "fixture-secret") || strings.Contains(line, "fixture-user") {
			t.Fatalf("proxy credentials logged: %s", line)
		}
	}
}

// Without any proxy setting, provider traffic goes direct: that is logged too.
func TestHAStartLogsMissingEgressProxy(t *testing.T) {
	client := ha.New(ha.Options{Clock: hatest.NewFakeClock()})
	logs := hatest.CaptureErrors(t)
	(&Service{cfg: &config.Config{}}).checkHAEgress(client, func(string) string { return "" })
	if lines := logs.Lines(); len(lines) != 1 || !logs.Has("requests.proxy-url", "no proxy") {
		t.Fatalf("error logs %q", lines)
	}
}
