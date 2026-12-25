package helps

import (
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"golang.org/x/net/proxy"
)

// A burst of parallel requests must leave its connections open for the next one.
func TestClaudeCodeTransportReusesConnectionsOfABurst(t *testing.T) {
	const parallel = 8
	var connections atomic.Int64
	var arrived sync.WaitGroup
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		arrived.Done()
		arrived.Wait() // all requests of the burst are in flight together
	}))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			connections.Add(1)
		}
	}
	server.StartTLS()
	defer server.Close()
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	transport := newClaudeCodeRoundTripperForDialerAndRoots(proxy.Direct, roots)
	defer transport.CloseIdleConnections()

	var returned atomic.Int64
	for range 3 {
		arrived.Add(parallel)
		var burst sync.WaitGroup
		for range parallel {
			burst.Go(func() {
				request, errRequest := http.NewRequest(http.MethodPost, server.URL, strings.NewReader("{}"))
				if errRequest != nil {
					t.Error(errRequest)
					return
				}
				response, errRoundTrip := transport.RoundTrip(request)
				if errRoundTrip != nil {
					t.Error(errRoundTrip)
					arrived.Done()
					return
				}
				_, _ = io.Copy(io.Discard, response.Body)
				_ = response.Body.Close()
				returned.Add(1)
			})
		}
		burst.Wait()
	}
	// A connection returns to the pool just after its body ends, so a request of
	// the next burst may rarely dial once more.
	if got := connections.Load(); got > 2*parallel {
		t.Fatalf("%d connections for 3 bursts of %d, want them reused", got, parallel)
	}
	if returned.Load() != 3*parallel {
		t.Fatalf("%d of %d requests succeeded", returned.Load(), 3*parallel)
	}
}
