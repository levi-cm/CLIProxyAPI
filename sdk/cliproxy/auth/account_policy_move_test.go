package auth

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/accountpolicy"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/accountpolicybindings"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/tidwall/gjson"
)

const moveInput = `{"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"visible"}]},{"type":"reasoning","encrypted_content":"opaque-old"},{"type":"compaction","encrypted_content":"opaque-summary"},{"type":"function_call","id":"fc-old","name":"read","call_id":"call-one","arguments":"{}"},{"type":"function_call_output","call_id":"call-one","output":"tool output"}],"include":["reasoning.encrypted_content"],"prompt_cache_key":"stable","client_metadata":{"x-codex-turn-state":"opaque-state"},"reasoning":{"effort":"high","encrypted_content":"opaque-reasoning"}}`

func checkVisible(t *testing.T, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) {
	t.Helper()
	for _, raw := range [][]byte{req.Payload, opts.OriginalRequest} {
		if bytes.Contains(raw, []byte("opaque")) || bytes.Contains(raw, []byte("fc-old")) || gjson.GetBytes(raw, "input.#").Int() != 3 || gjson.GetBytes(raw, "input.0.content.0.text").String() != "visible" || gjson.GetBytes(raw, "input.1.call_id").String() != "call-one" || gjson.GetBytes(raw, "input.2.output").String() != "tool output" || gjson.GetBytes(raw, "include.0").String() != "reasoning.encrypted_content" || gjson.GetBytes(raw, "prompt_cache_key").String() != "stable" || gjson.GetBytes(raw, "reasoning.effort").String() != "high" {
			t.Fatalf("unsafe or lost visible history: %s", raw)
		}
	}
	if opts.Headers.Get("X-Codex-Turn-State") != "" || opts.Metadata["turn_state"] != nil {
		t.Fatal("turn state crossed accounts")
	}
}

func admissionOwner(t *testing.T, m *Manager, opts cliproxyexecutor.Options) string {
	t.Helper()
	primary, _ := extractExplicitSessionIDs(opts.Headers, opts.OriginalRequest, opts.Metadata)
	owner, _, err := m.Selector().(*EarliestDeadlineSelector).durableStore().Lookup(accountpolicybindings.NewKey(policyClientScope(opts), "codex", primary, admissionModel))
	if err != nil {
		t.Fatal(err)
	}
	return owner.CredentialID
}

func TestCodexPolicyMoveOnlyOnCompletion(t *testing.T) {
	for _, mode := range []string{"http", "stream", "failure", "incomplete", "cancel", "deleted", "unknown", "floor", "held", "expired", "socket", "socket_floor", "socket_removed", "socket_http"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m, p, e := admissionFixture(t)
				enableCreditSpending(p.policyTestSource)
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				opts := admissionOptions(moveInput)
				opts.Headers.Set("X-Codex-Turn-State", "opaque-header")
				opts.Metadata["turn_state"] = "opaque-meta"
				before := "a"
				if mode != "unknown" {
					if err := admissionRequest(ctx, m, false, admissionOptions(`{"input":"first"}`)); err != nil {
						t.Fatal(err)
					}
					if got := admissionOwner(t, m, opts); got != "a" {
						t.Fatalf("fixture initial owner=%q", got)
					}
					e.calls = nil
				} else {
					before = ""
				}
				switch mode {
				case "deleted", "socket_removed":
					m.Remove(ctx, "a")
				case "floor", "socket_floor":
					exhaustAdmissionAccount(p, "a", 7500, time.Hour)
				case "held":
					p.settings.Accounts["a"] = accountpolicy.AccountControl{Hold: true}
				case "expired":
					m.mu.Lock()
					m.auths["a"].Metadata["access_token"] = "fixture"
					m.auths["a"].Metadata["expired"] = time.Now().Add(-time.Hour).Format(time.RFC3339)
					m.mu.Unlock()
				default:
					exhaustAdmissionAccount(p, "a", 20000, time.Hour)
				}
				if strings.HasPrefix(mode, "socket") {
					ctx = WithCodexSocketOwner(cliproxyexecutor.WithDownstreamWebsocket(ctx), "a")
					opts.Metadata[cliproxyexecutor.PinnedAuthMetadataKey] = "a"
				}
				if mode == "socket_http" {
					// Steering was enabled downstream but the selected credential
					// served an ordinary one-response SSE stream.
					ctx = cliproxyexecutor.WithWebsocketInput(ctx, make(chan cliproxyexecutor.WebsocketInput))
				}
				if mode == "failure" {
					e.fail = &Error{HTTPStatus: 400, Message: "invalid input"}
				}
				if mode == "incomplete" {
					e.output = `{"id":"partial","status":"incomplete"}`
				}
				e.inspect = func(r cliproxyexecutor.Request, o cliproxyexecutor.Options) {
					if got := admissionOwner(t, m, opts); got != before {
						t.Fatalf("premature binding %q", got)
					}
					checkVisible(t, r, o)
					if mode == "cancel" {
						cancel()
					}
				}
				err := admissionRequest(ctx, m, mode == "stream" || strings.HasPrefix(mode, "socket") || mode == "incomplete", opts)
				want := "b"
				switch mode {
				case "failure", "incomplete", "cancel":
					want = before
				default:
					if err != nil {
						t.Fatal(err)
					}
				}
				if got := admissionOwner(t, m, opts); got != want || strings.Join(e.calls, ",") != "b" {
					t.Fatalf("binding=%q want %q calls=%v err=%v", got, want, e.calls, err)
				}
				if string(opts.OriginalRequest) != moveInput || opts.Headers.Get("X-Codex-Turn-State") == "" {
					t.Fatal("mutated caller")
				}
				if want == "b" {
					// Full input from the client can still carry the previous account's items.
					restarted := NewEarliestDeadlineSelector(p, &FillFirstSelector{})
					restarted.SetBindingAuthResolver(m.GetByID)
					t.Cleanup(restarted.Stop)
					m.SetSelector(restarted)
					delete(opts.Metadata, cliproxyexecutor.PinnedAuthMetadataKey)
					e.inspect = func(r cliproxyexecutor.Request, o cliproxyexecutor.Options) { checkVisible(t, r, o) }
					if err := admissionRequest(context.Background(), m, false, opts); err != nil || strings.Join(e.calls, ",") != "b,b" {
						t.Fatalf("replay calls=%v err=%v", e.calls, err)
					}
				}
			})
		})
	}
}

func TestCodexPolicyMoveIncrementalRequiresHistory(t *testing.T) {
	for _, ws := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			m, _, e := admissionFixture(t)
			ctx := context.Background()
			if ws {
				ctx = cliproxyexecutor.WithDownstreamWebsocket(ctx)
			}
			opts := admissionOptions(`{"previous_response_id":"old","input":[{"role":"user","content":"delta"}]}`)
			err := admissionRequest(ctx, m, ws, opts)
			var replay *fullInputRequired
			if !errors.As(err, &replay) || statusCodeFromError(err) != http.StatusBadRequest || !strings.Contains(err.Error(), "previous_response_not_found") || len(e.calls) != 0 {
				t.Fatalf("incremental ws=%t calls=%v error=%v", ws, e.calls, err)
			}
		})
	}
}

func TestCodexPolicyMoveAdditionalOpaqueItems(t *testing.T) {
	for _, item := range []string{
		`{"type":"function_call","encrypted_function_args":["foreign"],"call_id":"c","arguments":"visible arguments"}`,
		`{"type":"function_call_output","call_id":"c","output":[{"type":"encrypted_content","encrypted_content":"foreign"},{"type":"input_text","text":"visible output"}]}`,
		`{"type":"agent_message","content":[{"type":"encrypted_content","encrypted_content":"foreign"},{"type":"input_text","text":"visible part"}]}`,
		`{"type":"message","role":"assistant","encrypted_content":"foreign","content":"visible message"}`,
		`{"type":"context_compaction","encrypted_content":"foreign"}`,
	} {
		synctest.Test(t, func(t *testing.T) {
			m, _, e := admissionFixture(t)
			opts := admissionOptions(`{"input":[` + item + `,{"role":"user","content":"visible user"}]}`)
			e.inspect = func(r cliproxyexecutor.Request, o cliproxyexecutor.Options) {
				if !acquisitionOf(o).moving || bytes.Contains(r.Payload, []byte("foreign")) || bytes.Contains(o.OriginalRequest, []byte("foreign")) {
					t.Fatalf("unknown ciphertext was forwarded: %s", r.Payload)
				}
				if !strings.Contains(item, "context_compaction") && bytes.Count(r.Payload, []byte("visible")) != 2 {
					t.Fatalf("visible input lost: %s", r.Payload)
				}
			}
			if err := admissionRequest(context.Background(), m, false, opts); err != nil || len(e.calls) != 1 {
				t.Fatalf("unexpected result: %v, %v", err, e.calls)
			}
		})
	}
}

func TestCodexPolicyMoveDuplexPublishesWhileOpen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, _, _ := admissionFixture(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		ctx = cliproxyexecutor.WithWebsocketInput(cliproxyexecutor.WithDownstreamWebsocket(ctx), make(chan cliproxyexecutor.WebsocketInput))
		opts := admissionOptions(moveInput)
		a := m.codexAcquisition(ctx, []string{"codex"}, admissionModel, &opts)
		a.moving = true
		auth, _ := m.GetByID("b")
		a.selector.captureDurableBinding("mixed", admissionModel, opts, auth)
		ch := make(chan cliproxyexecutor.StreamChunk, 2)
		ch <- cliproxyexecutor.StreamChunk{Payload: []byte(`{"type":"response.created","response":{"id":"r"}}`)}
		stream := m.wrapStreamResult(ctx, auth, "codex", admissionModel, admissionModel, nil, nil, ch, OAuthModelAliasResult{}, false, opts, 0)
		<-stream.Chunks
		if got := admissionOwner(t, m, opts); got != "" {
			t.Fatalf("premature duplex publication %q", got)
		}
		ch <- cliproxyexecutor.StreamChunk{Payload: []byte(`{"type":"response.completed","response":{"id":"r","status":"completed"}}`)}
		<-stream.Chunks
		if got := admissionOwner(t, m, opts); got != "b" {
			t.Fatalf("socket remained open without owner: %q", got)
		}
		for _, kind := range []string{"response.steer", "response.create", "response.append"} {
			raw := []byte(`{"type":"` + kind + `","previous_response_id":"r","input":[{"type":"reasoning","encrypted_content":"opaque-old"},{"role":"user","content":"more"}]}`)
			clean, err := CodexSocketInput(opts, raw)
			if err != nil || bytes.Contains(clean, []byte("opaque-old")) || gjson.GetBytes(clean, "previous_response_id").String() != "r" || gjson.GetBytes(clean, "input.0.content").String() != "more" {
				t.Fatalf("unsafe follow-up %s: %v", clean, err)
			}
		}
		close(ch)
		for range stream.Chunks {
		}
	})
}

func TestCodexPolicyMoveSkipsReplacedCredential(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, _, e := admissionFixture(t)
		ctx := context.Background()
		if err := admissionRequest(ctx, m, false, admissionOptions(`{"input":"initial"}`)); err != nil {
			t.Fatal(err)
		}
		m.mu.Lock()
		m.auths["a"].Metadata["account_id"] = "replacement"
		m.auths["a"].Metadata["workspace_id"] = "replacement"
		m.auths["a"].RegistrationEpoch++
		m.mu.Unlock()
		e.inspect = func(r cliproxyexecutor.Request, o cliproxyexecutor.Options) { checkVisible(t, r, o) }
		opts := admissionOptions(moveInput)
		if err := admissionRequest(ctx, m, true, opts); err != nil || strings.Join(e.calls, ",") != "a,b" || admissionOwner(t, m, opts) != "b" {
			t.Fatalf("reused old quota evidence: calls=%v err=%v", e.calls, err)
		}
	})
}

func TestCodexPolicyMoveFencesLateCompletion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, p, e := admissionFixture(t)
		ctx := context.Background()
		if err := admissionRequest(ctx, m, false, admissionOptions(`{"input":"initial"}`)); err != nil {
			t.Fatal(err)
		}
		exhaustAdmissionAccount(p, "a", 7500, time.Hour)
		e.inspect = func(r cliproxyexecutor.Request, o cliproxyexecutor.Options) {
			checkVisible(t, r, o)
			m.mu.Lock()
			m.auths["b"].RegistrationEpoch++
			m.mu.Unlock()
		}
		opts := admissionOptions(moveInput)
		_ = admissionRequest(ctx, m, false, opts)
		if strings.Join(e.calls, ",") != "a,b" || admissionOwner(t, m, opts) != "a" {
			t.Fatalf("stale completion published: %v", e.calls)
		}
	})
}

func TestCodexPolicyClaudeProjectionKeepsToolPair(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, _, e := admissionFixture(t)
		opts := admissionOptions(`{"messages":[{"role":"assistant","content":[{"type":"thinking","signature":"old","thinking":"private"},{"type":"tool_use","id":"tool-1","name":"read","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"tool-1","content":"answer"}]}]}`)
		opts.SourceFormat = "claude"
		e.inspect = func(r cliproxyexecutor.Request, o cliproxyexecutor.Options) {
			if bytes.Contains(r.Payload, []byte("old")) || bytes.Count(r.Payload, []byte("tool-1")) != 2 {
				t.Fatalf("invalid pair %s", r.Payload)
			}
			// Simulate an encrypted item regenerated during translation or replay.
			body, err := ProjectCodexInput(o, []byte(`{"input":[{"type":"reasoning","encrypted_content":"old"},{"type":"function_call","call_id":"c"},{"type":"function_call_output","call_id":"c","output":"answer"}]}`))
			if err != nil || bytes.Contains(body, []byte("old")) || gjson.GetBytes(body, "input.#").Int() != 2 {
				t.Fatalf("translated history %s %v", body, err)
			}
		}
		if err := admissionRequest(context.Background(), m, false, opts); err != nil || len(e.calls) != 1 {
			t.Fatalf("dispatch %v %v", e.calls, err)
		}
	})
}

func TestCodexPolicyHintAndOwnerOutputSurviveRestart(t *testing.T) {
	for _, move := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			m, p, e := admissionFixture(t)
			ctx := context.Background()
			initial := admissionOptions(`{"input":"first","client_metadata":{"x-codex-routing-hint":"model=test;tier=priority"}}`)
			initial.Headers.Set("X-Codex-Routing-Hint", "model=test;tier=priority")
			e.inspect = func(r cliproxyexecutor.Request, o cliproxyexecutor.Options) {
				if a := acquisitionOf(o); a.moving || a.visible || o.Headers.Get("X-Codex-Routing-Hint") == "" {
					t.Fatal("ordinary routing hint triggered projection")
				}
			}
			if err := admissionRequest(ctx, m, false, initial); err != nil {
				t.Fatal(err)
			}
			const newer = `{"type":"reasoning","encrypted_content":"new-owner-reasoning"},{"type":"compaction","encrypted_content":"new-owner-summary"}`
			if move {
				exhaustAdmissionAccount(p, "a", 7500, time.Hour)
				e.output = `{"id":"second","status":"completed","output":[` + newer + `]}`
				e.inspect = func(r cliproxyexecutor.Request, o cliproxyexecutor.Options) { checkVisible(t, r, o) }
				if err := admissionRequest(ctx, m, true, admissionOptions(moveInput)); err != nil {
					t.Fatal(err)
				}
			}
			restarted := NewEarliestDeadlineSelector(p, &FillFirstSelector{})
			restarted.SetBindingAuthResolver(m.GetByID)
			t.Cleanup(restarted.Stop)
			m.SetSelector(restarted)
			history := newer
			if move {
				history += `,{"type":"reasoning","encrypted_content":"opaque-old"},{"type":"compaction","encrypted_content":"previously-unseen-old"}`
			}
			opts := admissionOptions(`{"input":[` + history + `,{"role":"user","content":"next"}]}`)
			e.inspect = func(r cliproxyexecutor.Request, o cliproxyexecutor.Options) {
				for _, raw := range [][]byte{r.Payload, o.OriginalRequest} {
					if !bytes.Contains(raw, []byte("new-owner-summary")) || !bytes.Contains(raw, []byte("new-owner-reasoning")) || bytes.Contains(raw, []byte("old")) || acquisitionOf(o).visible != move {
						t.Fatalf("move=%v input=%s", move, raw)
					}
				}
			}
			if err := admissionRequest(ctx, m, false, opts); err != nil {
				t.Fatal(err)
			}
			if move {
				// Switch to an unseen model. Only unanimous session recovery
				// can supply the owner and its verified output on this turn.
				const otherModel = "other-policy-model"
				for _, id := range []string{"a", "b"} {
					registry.GetGlobalRegistry().RegisterClient(id, "codex", []*registry.ModelInfo{{ID: admissionModel}, {ID: otherModel}})
					m.RefreshSchedulerEntry(id)
				}
				inspect := e.inspect
				e.inspect = func(r cliproxyexecutor.Request, o cliproxyexecutor.Options) {
					if acquisitionOf(o).moving || o.Metadata["account_policy_binding_lookup"] != "session_hit" {
						t.Fatalf("lost cross-model owner: %v", o.Metadata["account_policy_binding_lookup"])
					}
					inspect(r, o)
				}
				req := cliproxyexecutor.Request{Model: otherModel, Payload: opts.OriginalRequest}
				if _, err := m.Execute(ctx, []string{"codex"}, req, opts); err != nil || strings.Join(e.calls, ",") != "a,b,b,b" {
					t.Fatalf("model switch calls=%v err=%v", e.calls, err)
				}
			}
		})
	}
}

func TestCodexPolicyMoveDuplexSteeredSuccessorPublishes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, p, e := admissionFixture(t)
		if err := admissionRequest(context.Background(), m, false, admissionOptions(`{"input":"initial"}`)); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		ctx = cliproxyexecutor.WithWebsocketInput(cliproxyexecutor.WithDownstreamWebsocket(ctx), make(chan cliproxyexecutor.WebsocketInput))
		opts := admissionOptions(moveInput)
		a := m.codexAcquisition(ctx, []string{"codex"}, admissionModel, &opts)
		original, _ := m.GetByID("a")
		expected, _ := durableOwner(original)
		a.expected = &expected
		req := cliproxyexecutor.Request{Model: admissionModel, Payload: opts.OriginalRequest}
		if moved, err := a.move(ctx, &req, &opts); !moved || err != nil {
			t.Fatalf("move=%t err=%v", moved, err)
		}
		target, _ := m.GetByID("b")
		if _, err := a.selector.pickVisible(ctx, "mixed", admissionModel, opts, []*Auth{target}, a); err != nil {
			t.Fatal(err)
		}
		ch := make(chan cliproxyexecutor.StreamChunk)
		stream := m.wrapStreamResult(ctx, target, "codex", admissionModel, admissionModel, nil, nil, ch, OAuthModelAliasResult{}, false, opts, 0)
		send := func(raw string) {
			t.Helper()
			ch <- cliproxyexecutor.StreamChunk{Payload: []byte(raw), Incomplete: gjson.Get(raw, "type").String() == "response.incomplete"}
			if got := <-stream.Chunks; string(got.Payload) != raw || got.Err != nil {
				t.Fatalf("forwarded %+v", got)
			}
		}
		send(`{"type":"response.created","response":{"id":"first"}}`)
		send(`{"type":"response.output_item.done","item":{"type":"reasoning","encrypted_content":"abandoned"}}`)
		send(`{"type":"response.steer.accepted","steer":{"id":"s1","previous_response_id":"first"}}`)
		send(`{"type":"response.incomplete","response":{"id":"first","status":"incomplete","incomplete_details":{"reason":"steered"}}}`)
		send(`{"type":"response.created","response":{"id":"second","previous_response_id":"first"}}`)
		send(`{"type":"response.output_item.done","response_id":"second","item":{"type":"reasoning","encrypted_content":"verified-second"}}`)
		send(`{"type":"response.completed","response":{"id":"first","status":"completed"}}`)
		if got := admissionOwner(t, m, opts); got != "a" {
			t.Fatalf("interrupted turn published %q", got)
		}
		send(`{"type":"response.completed","response":{"id":"second","status":"completed","output":[]}}`)
		if got := admissionOwner(t, m, opts); got != "b" {
			t.Fatalf("successor owner %q", got)
		}
		send(`{"type":"response.created","response":{"id":"third"}}`)
		send(`{"type":"response.done","response":{"id":"third","status":"completed","output":[{"type":"compaction","encrypted_content":"verified-third"}]}}`)
		cancel()
		close(ch)
		for range stream.Chunks {
		}
		restarted := NewEarliestDeadlineSelector(p, &FillFirstSelector{})
		restarted.SetBindingAuthResolver(m.GetByID)
		t.Cleanup(restarted.Stop)
		m.SetSelector(restarted)
		e.inspect = func(r cliproxyexecutor.Request, o cliproxyexecutor.Options) {
			got := string(r.Payload)
			if !acquisitionOf(o).visible || acquisitionOf(o).moving || !strings.Contains(got, "verified-second") || !strings.Contains(got, "verified-third") || strings.Contains(got, "abandoned") || strings.Contains(got, "opaque-old") {
				t.Fatalf("reconnected history %s", got)
			}
		}
		reconnect := admissionOptions(`{"input":[{"type":"reasoning","encrypted_content":"opaque-old"},{"type":"reasoning","encrypted_content":"abandoned"},{"type":"reasoning","encrypted_content":"verified-second"},{"type":"compaction","encrypted_content":"verified-third"},{"role":"user","content":"next"}]}`)
		if err := admissionRequest(context.Background(), m, false, reconnect); err != nil || strings.Join(e.calls, ",") != "a,b" {
			t.Fatalf("calls=%v err=%v", e.calls, err)
		}
	})
}
