package ha_test

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/ha"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/ha/hatest"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/proxyutil"
)

// gatewayWriter installs a writer default client whose egress gateway is addr.
func gatewayWriter(t *testing.T, addr string) {
	t.Helper()
	clock := hatest.NewFakeClock()
	client := ha.New(ha.Options{Mode: ha.ModeEnforce, Clock: clock, EgressGateway: addr})
	client.ApplyAuthority(hatest.WriterAuthority(clock, 1, 1, time.Hour))
	prev := ha.Default()
	ha.SetDefault(client)
	t.Cleanup(func() { ha.SetDefault(prev) })
}

// try sends one upstream attempt and reports whether its failure would be
// skipped as an egress refusal.
func try(t *testing.T, client *http.Client, target string) (skipped bool, status int) {
	t.Helper()
	ctx := ha.WithEgressAttempt(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, nil)
	if err != nil {
		t.Fatal(err)
	}
	var headers http.Header
	if resp, errDo := client.Do(req); errDo == nil {
		status, headers = resp.StatusCode, resp.Header
		_ = resp.Body.Close()
	}
	return ha.SkipResult(ctx, false, status, headers), status
}

// Findings 1, 7 and 9: only the egress gateway's own refusal is recognised,
// as the transport saw it: its CONNECT reply (also without the reason phrase),
// a failed dial to it, or its tagged answer to a plain request sent through
// it. Another proxy's identical reply, or a provider's tagged 503 over TLS or
// a direct connection, is an ordinary failure.
func TestEgressRefusalRecognisedOnlyFromGateway(t *testing.T) {
	tlsProvider := httptest.NewTLSServer(http.HandlerFunc(hatest.ForgedRefusal))
	defer tlsProvider.Close()
	directProvider := httptest.NewServer(http.HandlerFunc(hatest.ForgedRefusal))
	defer directProvider.Close()
	refusing := hatest.StartProxy(t, hatest.GatewayRefusal)
	fallback := hatest.StartProxy(t, hatest.FallbackRefusal)
	tunnel := hatest.StartProxy(t, "")
	down := hatest.ClosedAddr(t)
	const httpsTarget, plainTarget = "https://provider.invalid/v1", "http://provider.invalid/v1"

	for _, tc := range []struct {
		name, gateway, proxy, target string
		want                         bool
	}{
		{"connect refusal", refusing, refusing, httpsTarget, true},
		{"connect refusal without hijack", fallback, fallback, httpsTarget, true},
		{"plain refusal", refusing, refusing, plainTarget, true},
		{"gateway down, connect", down, down, httpsTarget, true},
		{"gateway down, plain", down, down, plainTarget, true},
		{"other proxy refuses connect", tunnel, refusing, httpsTarget, false},
		{"other proxy refuses plain", tunnel, refusing, plainTarget, false},
		{"other proxy down", tunnel, down, httpsTarget, false},
		{"provider tags 503 behind TLS", tunnel, tunnel, tlsProvider.URL, false},
		{"provider tags 503 directly", tunnel, "", directProvider.URL, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gatewayWriter(t, tc.gateway)
			tr := &http.Transport{DisableKeepAlives: true,
				TLSClientConfig: tlsProvider.Client().Transport.(*http.Transport).TLSClientConfig}
			if tc.proxy != "" {
				tr.Proxy = http.ProxyURL(&url.URL{Scheme: "http", Host: tc.proxy})
			}
			ha.GuardTransport(tr)
			skipped, status := try(t, &http.Client{Transport: tr}, tc.target)
			if skipped != tc.want {
				t.Fatalf("skipped = %v, want %v (status %d)", skipped, tc.want, status)
			}
			if forged := tc.target != httpsTarget && tc.target != plainTarget; forged && status != http.StatusServiceUnavailable {
				t.Fatalf("forged refusal not delivered: status %d", status)
			}
		})
	}
}

// The transports provider traffic actually uses recognise the gateway's
// refusal, with or without its reason phrase (finding 9): proxyutil's HTTP
// transport, a clone of a guarded transport (as built from a guarded default
// transport), and proxyutil's CONNECT dialer.
func TestProxyTransportsRecogniseGatewayRefusal(t *testing.T) {
	for form, reply := range map[string]string{"reason phrase": hatest.GatewayRefusal, "without hijack": hatest.FallbackRefusal} {
		refusing := hatest.StartProxy(t, reply)
		gatewayWriter(t, refusing)
		proxyURL := "http://" + refusing

		built, _, err := proxyutil.BuildHTTPTransport(proxyURL)
		if err != nil {
			t.Fatal(err)
		}
		base := &http.Transport{}
		ha.GuardTransport(base)
		clone := base.Clone()
		clone.Proxy = http.ProxyURL(&url.URL{Scheme: "http", Host: refusing})
		ha.GuardTransport(clone)
		for name, tr := range map[string]*http.Transport{"proxyutil": built, "clone": clone} {
			if skipped, _ := try(t, &http.Client{Transport: tr}, "https://provider.invalid/v1"); !skipped {
				t.Errorf("%s, %s transport: CONNECT refusal not recognised", form, name)
			}
		}

		dialer, _, err := proxyutil.BuildDialer(proxyURL)
		if err != nil {
			t.Fatal(err)
		}
		ctx := ha.WithEgressAttempt(context.Background())
		if _, errDial := dialer.(interface {
			DialContext(context.Context, string, string) (net.Conn, error)
		}).DialContext(ctx, "tcp", "provider.invalid:443"); errDial == nil {
			t.Fatalf("%s: refused CONNECT dial succeeded", form)
		}
		if !ha.SkipResult(ctx, false, 0, nil) {
			t.Errorf("%s, proxyutil dialer: CONNECT refusal not recognised", form)
		}
	}
}

// The gorilla WebSocket dialer reports the gateway's CONNECT refusal as the
// bare reason phrase and a failed proxy dial as that dial's net.OpError.
func TestNoteDialErrorRecognisesGatewayForms(t *testing.T) {
	gatewayWriter(t, ha.DefaultEgressGateway)
	gateway := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 18080}
	other := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 18081}
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"connect refusal", errors.New(ha.EgressRefusedReason), true},
		{"gateway dial", &net.OpError{Op: "dial", Net: "tcp", Addr: gateway, Err: syscall.ECONNREFUSED}, true},
		{"other dial", &net.OpError{Op: "dial", Net: "tcp", Addr: other, Err: syscall.ECONNREFUSED}, false},
		{"gateway read", &net.OpError{Op: "read", Net: "tcp", Addr: gateway, Err: syscall.ECONNRESET}, false},
		{"reason phrase in a handshake error", errors.New("websocket: bad handshake: " + ha.EgressRefusedReason), false},
	} {
		ctx := ha.WithEgressAttempt(context.Background())
		ha.NoteDialError(ctx, tc.err)
		if got := ha.SkipResult(ctx, false, 0, nil); got != tc.want {
			t.Errorf("%s: skipped = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// Finding 4: a refresh the egress gateway refused returns ErrNotWriter, so it
// never counts against the credential. Its record is its own.
func TestRefreshMapsGatewayRefusalToNotWriter(t *testing.T) {
	errIssuer := errors.New("issuer refused the token")
	refused := func(ctx context.Context) (int, error) {
		ha.NoteProxyConnect(ctx, ha.DefaultEgressGateway, nil)
		return 0, errIssuer
	}
	rejected := func(context.Context) (int, error) { return 0, errIssuer }

	prev := ha.Default()
	t.Cleanup(func() { ha.SetDefault(prev) })
	ha.SetDefault(nil)
	if _, err := ha.Refresh(context.Background(), refused); !errors.Is(err, errIssuer) {
		t.Fatalf("HA mode off: %v", err)
	}

	gatewayWriter(t, ha.DefaultEgressGateway)
	attempt := ha.WithEgressAttempt(context.Background())
	if _, err := ha.Refresh(attempt, refused); !errors.Is(err, ha.ErrNotWriter) {
		t.Fatalf("refused refresh: %v", err)
	}
	if ha.SkipResult(attempt, false, http.StatusUnauthorized, nil) {
		t.Fatal("the refresh's refusal leaked into the attempt that prompted it")
	}
	if _, err := ha.Refresh(attempt, rejected); !errors.Is(err, errIssuer) {
		t.Fatalf("issuer rejection: %v", err)
	}
	if v, err := ha.Refresh(attempt, func(context.Context) (int, error) { return 7, nil }); v != 7 || err != nil {
		t.Fatalf("refresh = %d, %v", v, err)
	}
}

// With HA mode off nothing is guarded: transports stay byte-identical.
func TestGuardTransportOffWithoutHA(t *testing.T) {
	if os.Getenv(ha.EnvSocket) != "" {
		t.Skip("HA socket set in the test environment")
	}
	prev := ha.Default()
	ha.SetDefault(nil)
	t.Cleanup(func() { ha.SetDefault(prev) })
	tr := &http.Transport{}
	ha.GuardTransport(tr)
	if tr.Proxy != nil || tr.OnProxyConnectResponse != nil || tr.DialContext != nil {
		t.Fatal("transport guarded with HA mode off")
	}
	if dt, ok := http.DefaultTransport.(*http.Transport); ok && dt.OnProxyConnectResponse != nil {
		t.Fatal("default transport guarded with HA mode off")
	}
}
