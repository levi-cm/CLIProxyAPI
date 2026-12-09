package hatest

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/ha"
)

const (
	// GatewayRefusal is the egress gateway's CONNECT refusal.
	GatewayRefusal = "HTTP/1.1 503 " + ha.EgressRefusedReason + "\r\n" + ha.EgressRefusedHeader +
		": 1\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"
	// FallbackRefusal is the form the gateway sends when it cannot hijack.
	FallbackRefusal = "HTTP/1.1 503 Service Unavailable\r\n" + ha.EgressRefusedHeader +
		": 1\r\nContent-Length: 27\r\nConnection: close\r\n\r\n" + ha.EgressRefusedReason + "\n"
)

// ForgedRefusal answers with the egress gateway's tagged 503, as a provider
// trying to pass a failure off as a refusal would.
func ForgedRefusal(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set(ha.EgressRefusedHeader, "1")
	http.Error(w, ha.EgressRefusedReason, http.StatusServiceUnavailable)
}

// StartProxy runs an HTTP proxy and returns its host:port. It answers CONNECT
// with connectReply, or tunnels to the target when connectReply is empty, and
// answers plain requests with the gateway's tagged 503.
func StartProxy(t testing.TB, connectReply string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			ForgedRefusal(w, r)
			return
		}
		var up net.Conn
		if connectReply == "" {
			var err error
			if up, err = net.Dial("tcp", r.Host); err != nil {
				http.Error(w, "dial failed", http.StatusBadGateway)
				return
			}
			defer func() { _ = up.Close() }()
		}
		conn, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		if up == nil {
			_, _ = rw.WriteString(connectReply)
			_ = rw.Flush()
			return
		}
		_, _ = rw.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n")
		_ = rw.Flush()
		go func() { _, _ = io.Copy(up, rw); _ = up.Close() }()
		_, _ = io.Copy(conn, up)
	}))
	t.Cleanup(srv.Close)
	return srv.Listener.Addr().String()
}

// ClosedAddr returns a loopback host:port nothing listens on.
func ClosedAddr(t testing.TB) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}
