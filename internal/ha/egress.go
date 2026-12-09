package ha

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"

	log "github.com/sirupsen/logrus"
)

// The egress gateway in the HA agent refuses provider traffic while this node
// may not write. Only transport hooks report its refusals, never a provider's
// status or text, so a provider cannot make a failure look like a refusal.

const (
	// EnvEgressGateway is the gateway's host:port as in the proxy URL that
	// routes provider traffic through it. Loopback names and addresses are
	// equal: localhost:18080 matches 127.0.0.1:18080.
	EnvEgressGateway = "CLIPROXY_HA_EGRESS_GATEWAY"
	// DefaultEgressGateway is the gateway's default listen address.
	DefaultEgressGateway = "127.0.0.1:18080"
	// GatewayProto is the egress gateway protocol the agent's authority
	// frames must report before the proxy trusts the refusal tag on plain
	// HTTP. From 1 the gateway strips the tag from upstream responses there.
	GatewayProto = 1
)

func init() {
	// Guard before any goroutine uses the default transport. Its clones keep
	// the hooks. The hooks decide per request, so HA mode started after
	// package init (for example from .env) applies, and with HA mode off they
	// change nothing.
	if t, ok := http.DefaultTransport.(*http.Transport); ok {
		guardTransport(t)
	}
}

// egressAttempt records what one upstream attempt saw of the egress gateway.
type egressAttempt struct {
	// refused: the gateway refused a CONNECT, or it could not be dialled.
	refused atomic.Bool
	// plain: the attempt's latest request went to the gateway as plain HTTP.
	// The gateway strips the refusal tag from upstream responses there.
	plain atomic.Bool
	// websocket: the attempt's latest WebSocket dial went through the gateway.
	websocket atomic.Bool
}

type egressKey struct{}

func egressFrom(ctx context.Context) *egressAttempt {
	if ctx == nil {
		return nil
	}
	e, _ := ctx.Value(egressKey{}).(*egressAttempt)
	return e
}

// WithEgressAttempt gives ctx a fresh egress record for one upstream attempt.
// It returns ctx unchanged when HA mode is off.
func WithEgressAttempt(ctx context.Context) context.Context {
	if ctx == nil || Default() == nil {
		return ctx
	}
	return context.WithValue(ctx, egressKey{}, &egressAttempt{})
}

// egressRefused reports whether the attempt in ctx was refused by the egress
// gateway: a refused CONNECT, a failed gateway dial, or a tagged 503 answering
// a plain-HTTP request sent through the gateway.
func egressRefused(ctx context.Context, status int, headers http.Header) bool {
	e := egressFrom(ctx)
	return e != nil && (e.refused.Load() ||
		(status == http.StatusServiceUnavailable && e.plain.Load() && headers.Get(EgressRefusedHeader) == "1"))
}

// gatewayKey returns host:port addr in the form gateway checks compare: the
// host in lower case and any loopback name or address as 127.0.0.1. It
// accepts a proxy URL too and returns "" for anything else. It never
// resolves names.
func gatewayKey(addr string) string {
	addr = strings.TrimSpace(addr)
	if strings.Contains(addr, "://") {
		u, err := url.Parse(addr)
		if err != nil {
			return ""
		}
		addr = proxyAddr(u)
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil || host == "" || port == "" {
		return ""
	}
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if ip := net.ParseIP(host); ip != nil {
		host = ip.String()
		if ip.IsLoopback() {
			host = "127.0.0.1"
		}
	} else if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port)
}

func isEgressGateway(addr string) bool {
	c := Default()
	return c != nil && c.egressGateway != "" && gatewayKey(addr) == c.egressGateway
}

func markRefused(ctx context.Context) {
	if e := egressFrom(ctx); e != nil {
		e.refused.Store(true)
	}
}

// proxyAddr returns the host:port a transport dials for proxy u.
func proxyAddr(u *url.URL) string {
	if u == nil {
		return ""
	}
	port := u.Port()
	if port == "" {
		port = "80"
		if u.Scheme == "https" {
			port = "443"
		}
	}
	return net.JoinHostPort(u.Hostname(), port)
}

// GuardTransport lets t report to the attempt in each request's context a
// CONNECT the egress gateway refused, a failed dial to the gateway, and
// whether the request went to the gateway as plain HTTP. Call it before
// first use and after setting t.Proxy. With HA mode off the hooks do nothing.
func GuardTransport(t *http.Transport) {
	if t != nil {
		guardTransport(t)
	}
}

func guardTransport(t *http.Transport) {
	if proxy := t.Proxy; proxy != nil {
		t.Proxy = func(req *http.Request) (*url.URL, error) {
			u, err := proxy(req)
			if e := egressFrom(req.Context()); e != nil {
				e.plain.Store(err == nil && u != nil && req.URL.Scheme == "http" && isEgressGateway(proxyAddr(u)) && trustsPlainRefusal())
			}
			return u, err
		}
	}
	// A transport cloned from a guarded one already has these hooks.
	if t.OnProxyConnectResponse != nil {
		return
	}
	t.OnProxyConnectResponse = func(ctx context.Context, proxyURL *url.URL, _ *http.Request, resp *http.Response) error {
		NoteProxyConnect(ctx, proxyAddr(proxyURL), resp)
		return nil
	}
	if t.DialContext == nil && t.Dial != nil {
		return
	}
	dial := t.DialContext
	if dial == nil {
		dial = (&net.Dialer{}).DialContext
	}
	t.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := dial(ctx, network, addr)
		if err != nil {
			NoteProxyConnect(ctx, addr, nil)
		}
		return conn, err
	}
}

// trustsPlainRefusal reports whether the agent runs a gateway that strips
// the refusal tag from upstream responses to plain-HTTP requests.
func trustsPlainRefusal() bool {
	c := Default()
	return c != nil && c.gatewayProto.Load() >= GatewayProto
}

// NoteProxyConnect records how a proxy connection went for the attempt in
// ctx. addr is the proxy's host:port and resp its CONNECT response, nil when
// the dial failed. A failed dial to the egress gateway or the gateway's
// tagged 503 is an egress refusal.
func NoteProxyConnect(ctx context.Context, addr string, resp *http.Response) {
	if resp != nil && (resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get(EgressRefusedHeader) != "1") {
		return
	}
	if isEgressGateway(addr) {
		markRefused(ctx)
	}
}

// GuardWebsocketProxy wraps a WebSocket dialer's Proxy function so that the
// attempt in the dial's context records whether the dial goes through the
// egress gateway. NoteDialError reads it. It returns nil for nil.
func GuardWebsocketProxy(proxy func(*http.Request) (*url.URL, error)) func(*http.Request) (*url.URL, error) {
	if proxy == nil {
		return nil
	}
	return func(req *http.Request) (*url.URL, error) {
		u, err := proxy(req)
		if e := egressFrom(req.Context()); e != nil {
			e.websocket.Store(err == nil && u != nil && u.Scheme == "http" && isEgressGateway(proxyAddr(u)))
		}
		return u, err
	}
}

// NoteDialError records a failed WebSocket dial for the attempt in ctx. The
// gorilla dialer reports a refused CONNECT only by the response's reason
// phrase, and a failed proxy dial as that dial's net.OpError. The gateway
// answers a CONNECT with 503 only to refuse it, with its own reason phrase or,
// as a fallback, the standard one. The phrase counts only when the dial's
// guarded Proxy function sent it through the gateway.
func NoteDialError(ctx context.Context, err error) {
	var opErr *net.OpError
	switch {
	case err == nil:
	case errors.As(err, &opErr) && opErr.Op == "dial" && opErr.Addr != nil:
		NoteProxyConnect(ctx, opErr.Addr.String(), nil)
	case err.Error() == EgressRefusedReason || err.Error() == http.StatusText(http.StatusServiceUnavailable):
		if e := egressFrom(ctx); e != nil && e.websocket.Load() {
			markRefused(ctx)
		}
	}
}

// Refresh runs a credential refresh with its own egress record. With HA mode
// on, a refresh the egress gateway refused returns ErrNotWriter: no issuer
// saw it, so it must not count against the credential.
func Refresh[T any](ctx context.Context, refresh func(context.Context) (T, error)) (T, error) {
	if ctx == nil || Default() == nil {
		return refresh(ctx)
	}
	e := &egressAttempt{}
	out, err := refresh(context.WithValue(ctx, egressKey{}, e))
	if err != nil && e.refused.Load() {
		var zero T
		return zero, ErrNotWriter
	}
	return out, err
}

// CheckEgressProxy logs at error level when provider traffic sent with proxy
// setting raw ("" for none) from source bypasses the egress gateway. Its
// refusals there would count against credentials, and its traffic is not
// fenced. The log names the proxy's scheme and host:port only, never
// credentials. It reports whether raw routes through the gateway.
func (c *Client) CheckEgressProxy(source, raw string) bool {
	raw = strings.TrimSpace(raw)
	fields := log.Fields{"component": "ha", "source": source, "gateway": c.egressGateway}
	var reason string
	switch u, err := url.Parse(raw); {
	case raw == "":
		reason = "no proxy: provider traffic goes direct"
	case strings.EqualFold(raw, "direct") || strings.EqualFold(raw, "none"):
		reason = "proxy disabled: provider traffic goes direct"
	case err != nil || u.Host == "":
		reason = "invalid proxy URL"
	case u.Scheme != "http" || gatewayKey(proxyAddr(u)) != c.egressGateway || c.egressGateway == "":
		fields["proxy"] = u.Scheme + "://" + u.Host
		reason = "proxy is not the egress gateway"
	default:
		return true
	}
	log.WithFields(fields).Errorf("ha: %s; set it to http://%s", reason, c.egressGateway)
	return false
}
