package gateway

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"strconv"
)

// The proxy recognises these to leave credentials untouched. Keep them equal
// to EgressRefusedHeader and EgressRefusedReason in internal/ha/refusal.go.
const (
	egressRefusedHeader = "X-CLIProxy-Egress-Refused"
	egressRefusedReason = "cliproxy-ha egress refused"
)

// refuse answers 503 with the tag header, which a provider's response cannot
// carry through the gateway. A CONNECT refusal also carries the reason phrase,
// which some WebSocket dialers report as the error text.
func refuse(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect {
		// http.Error cannot set a reason phrase. Without Hijack the tag alone
		// marks the refusal.
		if conn, rw, err := http.NewResponseController(w).Hijack(); err == nil {
			defer conn.Close()
			_, _ = rw.WriteString("HTTP/1.1 503 " + egressRefusedReason + "\r\n" + egressRefusedHeader +
				": 1\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
			_ = rw.Flush()
			return
		}
	}
	w.Header().Set(egressRefusedHeader, "1")
	http.Error(w, egressRefusedReason, http.StatusServiceUnavailable)
}

func (g *Gateway) serveProxy(w http.ResponseWriter, r *http.Request) {
	var host, port string
	if r.Method == http.MethodConnect {
		var err error
		host, port, err = net.SplitHostPort(r.URL.Host)
		if err != nil {
			http.Error(w, "CONNECT requires host:port", http.StatusBadRequest)
			return
		}
	} else {
		if r.URL.Scheme != "http" || r.URL.User != nil {
			http.Error(w, "absolute HTTP URL required", http.StatusBadRequest)
			return
		}
		host, port = r.URL.Hostname(), r.URL.Port()
		if port == "" {
			port = "80"
		}
	}
	n, err := strconv.Atoi(port)
	if host == "" || err != nil || n < 1 || n > 65535 {
		http.Error(w, "invalid target", http.StatusBadRequest)
		return
	}
	s := g.admit(r, host, port)
	if s == nil {
		refuse(w, r)
		return
	}
	defer g.finish(s)
	target := net.JoinHostPort(host, port)
	if r.Method == http.MethodConnect {
		g.tunnel(w, r, s, target)
		return
	}
	// Bind the physical socket to this admission even while sending a body or
	// waiting for response headers. Never use an ambient HTTP_PROXY.
	transport := &http.Transport{DisableKeepAlives: true, DisableCompression: true,
		DialContext: func(_ context.Context, network, _ string) (net.Conn, error) { return g.dial(s, network, target) },
	}
	proxy := httputil.ReverseProxy{Transport: transport, FlushInterval: -1,
		Rewrite: func(p *httputil.ProxyRequest) { p.Out.Host = p.In.URL.Host; p.Out.URL.RawQuery = p.In.URL.RawQuery },
		ModifyResponse: func(resp *http.Response) error {
			// Only the gateway may tag a refusal.
			resp.Header.Del(egressRefusedHeader)
			// An upgrade keeps its body, which must stay an io.ReadWriteCloser.
			if resp.StatusCode != http.StatusSwitchingProtocols {
				resp.Body = &watchedBody{ReadCloser: resp.Body, gateway: g, session: s}
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, _ error) {
			g.failed(w, r, s)
		},
	}
	proxy.ServeHTTP(w, r.WithContext(s.ctx))
}

// watchedBody reports the first failed read of a provider response body.
type watchedBody struct {
	io.ReadCloser
	gateway *Gateway
	session *session
	failed  bool
}

func (b *watchedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil && err != io.EOF && !b.failed {
		b.failed = true
		b.gateway.readFailed(b.session, err)
	}
	return n, err
}

// failed answers a request whose upstream exchange failed: the refusal when
// the session was cut before any byte reached the provider, else 502.
func (g *Gateway) failed(w http.ResponseWriter, r *http.Request, s *session) {
	if g.cut(s) {
		refuse(w, r)
		return
	}
	http.Error(w, "upstream unavailable", http.StatusBadGateway)
}

func (g *Gateway) tunnel(w http.ResponseWriter, r *http.Request, s *session, target string) {
	up, err := g.dial(s, "tcp", target)
	if err == nil && !g.commit(s) {
		_ = up.Close()
		err = context.Canceled
	}
	if err != nil {
		g.failed(w, r, s)
		return
	}
	client, rw, errHijack := http.NewResponseController(w).Hijack()
	if errHijack != nil {
		return
	}
	defer client.Close()
	if _, errWrite := rw.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n"); errWrite != nil {
		return
	}
	if errFlush := rw.Flush(); errFlush != nil {
		return
	}

	// Preserve bytes net/http prefetched with the CONNECT headers. EOF on
	// either side closes only its peer's write half so a final reply can drain.
	done := make(chan struct{})
	copyHalf := func(dst net.Conn, src io.Reader) {
		_, errCopy := io.Copy(dst, src)
		if cw, ok := dst.(interface{ CloseWrite() error }); ok && errCopy == nil {
			_ = cw.CloseWrite()
			return
		}
		_ = up.Close()
		_ = client.Close()
	}
	go func() { defer close(done); copyHalf(up, rw.Reader) }()
	copyHalf(client, up)
	<-done
}
