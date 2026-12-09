//go:build linux

package ipctest

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/ha/internal/ipc"
	proxy "github.com/router-for-me/CLIProxyAPI/v8/internal/ha"
)

// Round 2, item 6: the agent reports its egress gateway protocol in its
// authority frames, so a proxy connected to it over the real socket trusts
// its gateway's refusal tag on plain HTTP. An agent that did not report it
// would make the refusal count against the credential.
func TestAgentFrameEnablesPlainHTTPRefusal(t *testing.T) {
	egress := startEgress(t)
	dir, err := os.MkdirTemp("", "ha-ipc-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "agent.sock")
	server, stop := startServer(t, path)
	defer stop()
	clock := proxy.SystemClock()
	client := proxy.New(proxy.Options{SocketPath: path, Clock: clock, EgressGateway: egress.addr})
	client.MarkStarted()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		client.Run(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()
	peer := nextPeer(t, server)
	server.Publish(ipc.Authority{Role: "writer", Mode: "enforce", Incarnation: 1,
		ValidUntil: clock.NowBoottimeNs() + int64(time.Hour), Admission: "open"}, peer)
	if _, errDrain := server.Drain(ctx, peer); errDrain != nil {
		t.Fatal(errDrain)
	}
	if !client.Writer() {
		t.Fatal("agent frame did not make the proxy the writer")
	}
	prev := proxy.Default()
	proxy.SetDefault(client)
	t.Cleanup(func() { proxy.SetDefault(prev) })

	var hits atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer provider.Close()
	c := newCredential(t, "ha-proto-fixture", provider.URL+"/v1", egress.url)
	egress.lapse()
	admission, err := client.Admit(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	errExec := c.execute(admission.Context())
	notAdmitted := admission.NotAdmitted()
	admission.Done()
	if errExec == nil {
		t.Fatal("refused request succeeded")
	}
	c.requireAvailable(t)
	if !notAdmitted || hits.Load() != 0 {
		t.Fatalf("not admitted %v, provider hits %d: %v", notAdmitted, hits.Load(), errExec)
	}
}
