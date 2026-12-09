package ha_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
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

// Round 2, item 1: the gorilla WebSocket dialer reports the gateway's CONNECT
// refusal only as its reason phrase ("Service Unavailable" in the fallback
// form) and a failed proxy dial as that dial's net.OpError. The phrase counts
// only when the dial's guarded Proxy function sent it through the gateway.
func TestNoteDialErrorRecognisesGatewayForms(t *testing.T) {
	gatewayWriter(t, ha.DefaultEgressGateway)
	gateway := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 18080}
	other := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 18081}
	refusal := errors.New(ha.EgressRefusedReason)
	fallback := errors.New(http.StatusText(http.StatusServiceUnavailable))
	for _, tc := range []struct {
		name  string
		proxy string // the dialer's proxy URL, "" for a dial without one
		err   error
		want  bool
	}{
		{"connect refusal", "http://127.0.0.1:18080", refusal, true},
		{"connect refusal, fallback form", "http://127.0.0.1:18080", fallback, true},
		{"connect refusal via localhost", "http://localhost:18080", refusal, true},
		{"another proxy's phrase", "http://127.0.0.1:18081", refusal, false},
		{"another proxy's fallback phrase", "http://127.0.0.1:18081", fallback, false},
		{"phrase on a direct dial", "", refusal, false},
		{"phrase from an https proxy at the gateway address", "https://127.0.0.1:18080", refusal, false},
		{"gateway dial", "", &net.OpError{Op: "dial", Net: "tcp", Addr: gateway, Err: syscall.ECONNREFUSED}, true},
		{"other dial", "", &net.OpError{Op: "dial", Net: "tcp", Addr: other, Err: syscall.ECONNREFUSED}, false},
		{"gateway read", "", &net.OpError{Op: "read", Net: "tcp", Addr: gateway, Err: syscall.ECONNRESET}, false},
		{"reason phrase in a handshake error", "http://127.0.0.1:18080", errors.New("websocket: bad handshake: " + ha.EgressRefusedReason), false},
	} {
		ctx := ha.WithEgressAttempt(context.Background())
		proxy := ha.GuardWebsocketProxy(func(*http.Request) (*url.URL, error) {
			if tc.proxy == "" {
				return nil, nil
			}
			return url.Parse(tc.proxy)
		})
		req := (&http.Request{URL: &url.URL{Scheme: "https", Host: "provider.invalid"}}).WithContext(ctx)
		if _, err := proxy(req); err != nil {
			t.Fatal(err)
		}
		ha.NoteDialError(ctx, tc.err)
		if got := ha.SkipResult(ctx, false, 0, nil); got != tc.want {
			t.Errorf("%s: skipped = %v, want %v", tc.name, got, tc.want)
		}
	}
	if ha.GuardWebsocketProxy(nil) != nil {
		t.Fatal("a dialer without a proxy got one")
	}
}

// Round 2, item 2: gateway addresses compare after normalisation. localhost
// and the loopback address name the same gateway, in either setting.
func TestGatewayAddressComparedNormalised(t *testing.T) {
	refusing := hatest.StartProxy(t, hatest.GatewayRefusal)
	_, port, err := net.SplitHostPort(refusing)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, gateway, proxy string }{
		{"gateway localhost, proxy 127.0.0.1", "localhost:" + port, "127.0.0.1:" + port},
		{"gateway 127.0.0.1, proxy localhost", "127.0.0.1:" + port, "localhost:" + port},
		{"gateway in upper case", "LOCALHOST:" + port, "127.0.0.1:" + port},
		{"gateway as a URL", "http://localhost:" + port, "127.0.0.1:" + port},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gatewayWriter(t, tc.gateway)
			tr := &http.Transport{DisableKeepAlives: true, Proxy: http.ProxyURL(&url.URL{Scheme: "http", Host: tc.proxy})}
			ha.GuardTransport(tr)
			for _, target := range []string{"https://provider.invalid/v1", "http://provider.invalid/v1"} {
				if skipped, status := try(t, &http.Client{Transport: tr}, target); !skipped {
					t.Errorf("%s: refusal not recognised (status %d)", target, status)
				}
			}
		})
	}
}

// Round 2, item 2: HA mode may start after package init, as when .env sets
// CLIPROXY_HA_SOCKET. Transports built before it, and clones of the default
// transport, recognise the gateway's refusal once it is on. A clone given a
// new Proxy function recognises plain-HTTP refusals only when guarded again,
// so this checks the clone's CONNECT refusal.
func TestTransportsBuiltBeforeHAStartRecogniseRefusal(t *testing.T) {
	refusing := hatest.StartProxy(t, hatest.GatewayRefusal)
	prev := ha.Default()
	ha.SetDefault(nil)
	t.Cleanup(func() { ha.SetDefault(prev) })
	built, _, err := proxyutil.BuildHTTPTransport("http://" + refusing)
	if err != nil {
		t.Fatal(err)
	}
	clone := http.DefaultTransport.(*http.Transport).Clone()
	clone.Proxy = http.ProxyURL(&url.URL{Scheme: "http", Host: refusing})

	gatewayWriter(t, refusing)
	for _, tc := range []struct {
		name   string
		tr     *http.Transport
		target string
	}{
		{"proxyutil, CONNECT", built, "https://provider.invalid/v1"},
		{"proxyutil, plain", built, "http://provider.invalid/v1"},
		{"default transport clone, CONNECT", clone, "https://provider.invalid/v1"},
	} {
		if skipped, status := try(t, &http.Client{Transport: tc.tr}, tc.target); !skipped {
			t.Errorf("%s: refusal not recognised (status %d)", tc.name, status)
		}
	}
}

// Round 2, item 6: an agent before gateway protocol 1 sends no gateway_proto.
// Its gateway may pass a provider's tag through on plain HTTP, so a tagged
// plain 503 counts against the credential there. Its CONNECT refusals and a
// failed dial to it stay recognised.
func TestPlainRefusalTrustedOnlyFromCurrentGateway(t *testing.T) {
	refusing := hatest.StartProxy(t, hatest.GatewayRefusal)
	for _, tc := range []struct {
		name, proto string
		plain       bool
	}{
		{"agent without gateway_proto", "", false},
		{"agent at gateway_proto 0", `,"gateway_proto":0`, false},
		{"agent at gateway_proto 1", `,"gateway_proto":1`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clock := hatest.NewFakeClock()
			client := ha.New(ha.Options{Mode: ha.ModeEnforce, Clock: clock, EgressGateway: refusing})
			frame := fmt.Sprintf(`{"seq":1,"role":"writer","mode":"enforce","incarnation":1,"valid_until_boottime_ns":%d,"admission":"open"%s}`,
				clock.NowBoottimeNs()+int64(time.Hour), tc.proto)
			var authority ha.Authority
			if err := json.Unmarshal([]byte(frame), &authority); err != nil {
				t.Fatal(err)
			}
			logs := hatest.CaptureErrors(t)
			client.ApplyAuthority(authority)
			if !client.Writer() {
				t.Fatal("frame did not grant writer authority")
			}
			if mismatch := logs.Has("egress gateway protocol"); mismatch == tc.plain {
				t.Errorf("protocol mismatch logged = %v", mismatch)
			}
			prev := ha.Default()
			ha.SetDefault(client)
			t.Cleanup(func() { ha.SetDefault(prev) })

			tr := &http.Transport{DisableKeepAlives: true, Proxy: http.ProxyURL(&url.URL{Scheme: "http", Host: refusing})}
			ha.GuardTransport(tr)
			if skipped, _ := try(t, &http.Client{Transport: tr}, "http://provider.invalid/v1"); skipped != tc.plain {
				t.Fatalf("plain refusal skipped = %v, want %v", skipped, tc.plain)
			}
			if skipped, _ := try(t, &http.Client{Transport: tr}, "https://provider.invalid/v1"); !skipped {
				t.Fatal("CONNECT refusal not recognised")
			}
		})
	}
}

// The default transport is guarded at package init, whatever the
// environment. With HA mode off the hooks change nothing: the gateway's
// refusal is an ordinary failure and reaches the caller as before.
func TestGuardedTransportInertWithoutHA(t *testing.T) {
	prev := ha.Default()
	ha.SetDefault(nil)
	t.Cleanup(func() { ha.SetDefault(prev) })
	if dt, ok := http.DefaultTransport.(*http.Transport); !ok || dt.OnProxyConnectResponse == nil {
		t.Fatal("default transport not guarded at init")
	}
	refusing := hatest.StartProxy(t, hatest.GatewayRefusal)
	tr := &http.Transport{DisableKeepAlives: true, Proxy: http.ProxyURL(&url.URL{Scheme: "http", Host: refusing})}
	ha.GuardTransport(tr)
	if skipped, status := try(t, &http.Client{Transport: tr}, "http://provider.invalid/v1"); skipped || status != http.StatusServiceUnavailable {
		t.Fatalf("plain refusal: skipped %v, status %d", skipped, status)
	}
	req, err := http.NewRequest(http.MethodPost, "https://provider.invalid/v1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp, errDo := (&http.Client{Transport: tr}).Do(req); errDo == nil {
		_ = resp.Body.Close()
		t.Fatal("refused CONNECT succeeded")
	}
}
