package executor

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/ha"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/ha/hatest"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// Two-site HA, round 2, item 1: the real WebSocket dial recognises the egress
// gateway's CONNECT refusal, in both its forms, and a failed dial to it. The
// same reply from any other proxy is an ordinary failure.
func TestCodexWebsocketDialRecognisesOnlyGatewayRefusal(t *testing.T) {
	refusing := hatest.StartProxy(t, hatest.GatewayRefusal)
	fallback := hatest.StartProxy(t, hatest.FallbackRefusal)
	tunnel := hatest.StartProxy(t, "")
	down := hatest.ClosedAddr(t)
	for _, tc := range []struct {
		name, gateway, proxy string
		want                 bool
	}{
		{"gateway refuses", refusing, refusing, true},
		{"gateway refuses without hijack", fallback, fallback, true},
		{"gateway down", down, down, true},
		{"another proxy sends the gateway's refusal", tunnel, refusing, false},
		{"another proxy sends the fallback form", tunnel, fallback, false},
		{"another proxy down", tunnel, down, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clock := hatest.NewFakeClock()
			client := ha.New(ha.Options{Mode: ha.ModeEnforce, Clock: clock, EgressGateway: tc.gateway})
			client.ApplyAuthority(hatest.WriterAuthority(clock, 1, 1, time.Hour))
			prev := ha.Default()
			ha.SetDefault(client)
			t.Cleanup(func() { ha.SetDefault(prev) })

			e := NewCodexWebsocketsExecutor(&config.Config{})
			auth := &cliproxyauth.Auth{ID: "ha-ws-fixture", Provider: "codex", ProxyURL: "http://" + tc.proxy}
			ctx := ha.WithEgressAttempt(context.Background())
			conn, _, _, err := e.dialCodexWebsocket(ctx, auth, "wss://provider.invalid/v1/responses", http.Header{})
			if err == nil {
				_ = conn.Close()
				t.Fatal("dial succeeded")
			}
			if got := ha.SkipResult(ctx, false, 0, nil); got != tc.want {
				t.Fatalf("skipped = %v, want %v (dial error %v)", got, tc.want, err)
			}
		})
	}
}
