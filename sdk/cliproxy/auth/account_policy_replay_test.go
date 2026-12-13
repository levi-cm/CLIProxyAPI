package auth

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/tidwall/gjson"
)

func TestCodexPolicyHTTPReplaysCompletedHistory(t *testing.T) {
	for _, stream := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			m, p, e := admissionFixture(t)
			ctx := context.Background()
			opts := admissionOptions(`{"input":"first"}`)
			if err := admissionRequest(ctx, m, stream, opts); err != nil {
				t.Fatal(err)
			}
			exhaustAdmissionAccount(p, "a", 7500, time.Hour)
			opts = admissionOptions(`{"previous_response_id":"resp-first","input":[{"role":"user","content":"second"}]}`)
			for _, bad := range []cliproxyexecutor.Options{
				bindingOptions("wait-thread", "foreign", string(opts.OriginalRequest)),
				bindingOptions("other", "caller", string(opts.OriginalRequest)),
			} {
				var missing *fullInputRequired
				if err := admissionRequest(ctx, m, stream, bad); !errors.As(err, &missing) || len(e.calls) != 1 {
					t.Fatalf("foreign history access %v", err)
				}
			}
			e.inspect = func(r cliproxyexecutor.Request, o cliproxyexecutor.Options) {
				for _, raw := range [][]byte{r.Payload, o.OriginalRequest} {
					body := gjson.ParseBytes(raw)
					if body.Get("previous_response_id").Exists() || body.Get("input.0.content").String() != "first" || body.Get("input.1.content").String() != "answer" || body.Get("input.2.content").String() != "second" {
						t.Fatalf("lost HTTP history: %s", raw)
					}
				}
			}
			if err := admissionRequest(ctx, m, stream, opts); err != nil || len(e.calls) != 2 || e.calls[1] != "b" {
				t.Fatalf("HTTP replay stream=%t calls=%v err=%v", stream, e.calls, err)
			}
			<-time.After(replayTTL)
			if len(m.codexReplay.get(opts, "resp-first")) > 0 {
				t.Fatal("expired replay still readable")
			}
		})
	}
}

func TestCodexPolicySocketMoveRequiresFullCreate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, p, e := admissionFixture(t)
		enableCreditSpending(p.policyTestSource)
		ctx := cliproxyexecutor.WithDownstreamWebsocket(context.Background())
		if err := admissionRequest(ctx, m, true, admissionOptions(`{"input":"initial"}`)); err != nil {
			t.Fatal(err)
		}
		exhaustAdmissionAccount(p, "a", 15000, time.Hour)
		ctx = WithCodexSocketOwner(ctx, "a")
		opts := admissionOptions(`{"type":"response.create","previous_response_id":"resp-first","input":"delta"}`)
		opts.Metadata[cliproxyexecutor.PinnedAuthMetadataKey] = "a"
		var required *fullInputRequired
		if err := admissionRequest(ctx, m, true, opts); !errors.As(err, &required) || len(e.calls) != 1 {
			t.Fatalf("delta forwarded %v %v", e.calls, err)
		}
		opts.OriginalRequest = []byte(moveInput)
		e.inspect = func(r cliproxyexecutor.Request, o cliproxyexecutor.Options) { checkVisible(t, r, o) }
		if err := admissionRequest(ctx, m, true, opts); err != nil || len(e.calls) != 2 || e.calls[1] != "b" || admissionOwner(t, m, opts) != "b" {
			t.Fatalf("full replay %v %v", e.calls, err)
		}
	})
}
