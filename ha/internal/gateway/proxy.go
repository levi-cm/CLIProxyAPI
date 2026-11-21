package gateway

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"strconv"
)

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
		http.Error(w, "egress refused", http.StatusForbidden)
		return
	}
	defer g.finish(s)
	target := net.JoinHostPort(host, port)
	if r.Method == http.MethodConnect {
		g.tunnel(w, s, target)
		return
	}
	// Bind the physical socket to this admission even while sending a body or
	// waiting for response headers. Never use an ambient HTTP_PROXY.
	transport := &http.Transport{DisableKeepAlives: true, DisableCompression: true,
		DialContext: func(_ context.Context, network, _ string) (net.Conn, error) { return g.dial(s, network, target) },
	}
	proxy := httputil.ReverseProxy{Transport: transport, FlushInterval: -1,
		Rewrite: func(p *httputil.ProxyRequest) { p.Out.Host = p.In.URL.Host; p.Out.URL.RawQuery = p.In.URL.RawQuery },
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			http.Error(w, "upstream unavailable", http.StatusBadGateway)
		},
	}
	proxy.ServeHTTP(w, r.WithContext(s.ctx))
}

func (g *Gateway) tunnel(w http.ResponseWriter, s *session, target string) {
	up, err := g.dial(s, "tcp", target)
	if err != nil {
		http.Error(w, "upstream unavailable", http.StatusBadGateway)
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
