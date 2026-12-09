package ha

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
)

// The egress gateway in the HA agent refuses provider traffic while this node
// may not write. Only transport hooks report its refusals, never a provider's
// status or text, so a provider cannot make a failure look like a refusal.

const (
	// EnvEgressGateway is the gateway's host:port, exactly as in the proxy URL
	// that routes provider traffic through it.
	EnvEgressGateway = "CLIPROXY_HA_EGRESS_GATEWAY"
	// DefaultEgressGateway is the gateway's default listen address.
	DefaultEgressGateway = "127.0.0.1:18080"
)

// envEnabled is HA mode as set in the environment at process start, so
// transports built before the client starts are guarded too.
var envEnabled = strings.TrimSpace(os.Getenv(EnvSocket)) != ""

func init() {
	// Guard before any goroutine uses the default transport. Its clones keep
	// the dial and CONNECT hooks.
	if t, ok := http.DefaultTransport.(*http.Transport); ok && envEnabled {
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

func isEgressGateway(addr string) bool {
	c := Default()
	return c != nil && addr != "" && addr == c.egressGateway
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
// first use and after setting t.Proxy. It does nothing when HA mode is off.
func GuardTransport(t *http.Transport) {
	if t != nil && (envEnabled || Default() != nil) {
		guardTransport(t)
	}
}

func guardTransport(t *http.Transport) {
	if proxy := t.Proxy; proxy != nil {
		t.Proxy = func(req *http.Request) (*url.URL, error) {
			u, err := proxy(req)
			if e := egressFrom(req.Context()); e != nil {
				e.plain.Store(err == nil && req.URL.Scheme == "http" && isEgressGateway(proxyAddr(u)))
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

// NoteDialError records a failed WebSocket dial for the attempt in ctx. The
// gorilla dialer reports the gateway's CONNECT refusal as the bare reason
// phrase and a failed proxy dial as that dial's net.OpError.
func NoteDialError(ctx context.Context, err error) {
	var opErr *net.OpError
	switch {
	case err == nil:
	case err.Error() == EgressRefusedReason:
		markRefused(ctx)
	case errors.As(err, &opErr) && opErr.Op == "dial" && opErr.Addr != nil:
		NoteProxyConnect(ctx, opErr.Addr.String(), nil)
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
