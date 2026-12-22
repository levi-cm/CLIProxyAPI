package auth

import (
	"context"
	"errors"
	"strings"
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

func TestCodexPolicyHTTPReconstructsIndexedOutput(t *testing.T) {
	const message = `data: {"type":"response.output_item.done","output_index":0,"item":{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}}`
	const call = `data: {"type":"response.output_item.done","output_index":1,"item":{"type":"function_call","call_id":"pair","name":"read","arguments":"{}"}}`
	const terminal = `data: {"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[]}}`
	for _, tc := range []struct {
		name   string
		frames []string
		want   bool
	}{
		{"ordered", []string{message, call, terminal}, true},
		{"reversed", []string{call + "\n" + message, terminal}, true},
		{"missing", []string{call, terminal}, false},
		{"unfinished", []string{message, `data: {"type":"response.output_item.added","output_index":1}`, terminal}, false},
		{"duplicate", []string{message, message, terminal}, false},
		{"absent", []string{terminal}, false},
		{"opaque_only", []string{`data: {"type":"response.output_item.done","output_index":0,"item":{"type":"reasoning","encrypted_content":"old"}}`, terminal}, false},
		{"broken_call", []string{message, strings.Replace(call, "call_id", "missing", 1), terminal}, false},
		{"oversized", []string{message, strings.Replace(call, "read", strings.Repeat("x", maxTranscriptBytes), 1), terminal}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m, _, _ := admissionFixture(t)
				ctx := context.Background()
				opts := admissionOptions(`{"input":"first"}`)
				a := m.codexAcquisition(ctx, []string{"codex"}, admissionModel, &opts)
				owner, _ := m.GetByID("a")
				ch := make(chan cliproxyexecutor.StreamChunk, len(tc.frames))
				for _, frame := range tc.frames {
					ch <- cliproxyexecutor.StreamChunk{Payload: []byte(frame)}
				}
				close(ch)
				stream := m.wrapStreamResult(ctx, owner, "codex", admissionModel, admissionModel, nil, nil, ch, OAuthModelAliasResult{}, false, opts, 0)
				i := 0
				for chunk := range stream.Chunks {
					if string(chunk.Payload) != tc.frames[i] {
						t.Fatal("altered native stream")
					}
					i++
				}
				opts = admissionOptions(`{"previous_response_id":"resp_1","input":[{"type":"function_call_output","call_id":"pair","output":"ok"}]}`)
				req := cliproxyexecutor.Request{Payload: opts.OriginalRequest}
				err := a.restoreHTTP(&req, &opts)
				if !tc.want {
					var missing *fullInputRequired
					if !errors.As(err, &missing) {
						t.Fatalf("partial history reused: %v", err)
					}
					return
				}
				body := gjson.ParseBytes(req.Payload)
				if err != nil || body.Get("input.1.content.0.text").String() != "ok" || body.Get("input.2.call_id").String() != "pair" || body.Get("input.3.call_id").String() != "pair" {
					t.Fatalf("lost output %s %v", req.Payload, err)
				}
			})
		})
	}
}
