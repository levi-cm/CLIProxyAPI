package auth

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/accountpolicy"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// exhaustCreditAccount turns account a into a weekly-exhausted Pro account with
// the given provider credit balance.
func exhaustCreditAccount(p *policyTestSource, now time.Time, balance float64) {
	a := p.snapshots["a"]
	blocked := false
	a.Status = "quota_blocked"
	a.Eligible = false
	a.Buckets = []accountpolicy.Bucket{{Scope: "ordinary", DurationSeconds: 604800, UsedPercent: 100, Allowed: &blocked, ObservedAt: now, ResetAt: now.Add(4 * 24 * time.Hour)}}
	a.CreditBalance = &balance
	p.snapshots["a"] = a
}

func enableCreditSpending(p *policyTestSource) {
	p.settings.CreditSpending = accountpolicy.CreditSpending{Enabled: true}
}

func TestDeadlineSelectorPrefersFreshCodexAllowance(t *testing.T) {
	for _, tc := range []struct {
		name, want string
	}{
		{"allowance", "b"},
		{"both_on_credits", "a"},
		{"quota_blocked", "a"},
		{"held", "a"},
		{"cooling_down", "a"},
		{"stale", "b"},
		{"unknown", "b"},
		{"claude_allowance", "a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, p, auths, now := deadlineFixture(t)
			enableCreditSpending(p)
			exhaustCreditAccount(p, now, 16000)
			b := p.snapshots["b"]
			b.Buckets[0].ResetAt = now.Add(6 * 24 * time.Hour)
			switch tc.name {
			case "both_on_credits", "quota_blocked":
				b.Status, b.Eligible, b.Buckets[0].UsedPercent = "quota_blocked", false, 100
				if tc.name == "both_on_credits" {
					b.CreditBalance = p.snapshots["a"].CreditBalance
				}
			case "held":
				p.settings.Accounts["b"] = accountpolicy.AccountControl{Hold: true}
			case "cooling_down":
				auths[1].ModelStates = map[string]*ModelState{"gpt-5": {
					Unavailable: true, NextRetryAfter: now.Add(time.Hour), Quota: QuotaState{Exceeded: true},
				}}
			case "stale":
				b.ObservedAt = now.Add(-time.Hour)
				b.Buckets[0].ResetAt = now.Add(time.Hour)
			case "unknown":
				b.Buckets = nil
			case "claude_allowance":
				b.Identity.Provider, auths[1].Provider = "claude", "claude"
			}
			p.snapshots["b"] = b
			minimalPick(t, s, "mixed", "gpt-5", cliproxyexecutor.Options{}, auths, tc.want)
		})
	}
}

func TestDeadlineSelectorStopsCreditSpendingAtFloor(t *testing.T) {
	s, p, auths, now := deadlineFixture(t)
	enableCreditSpending(p)
	exhaustCreditAccount(p, now, 7600) // below the 7,500 floor plus 250 margin
	got, err := s.Pick(context.Background(), "codex", "gpt-5", cliproxyexecutor.Options{}, auths)
	if err != nil || got.ID != "b" {
		t.Fatalf("picked %v err=%v, want b once a reaches its floor", got, err)
	}
	// With both accounts at their floors nothing is eligible.
	b := p.snapshots["b"]
	blocked := false
	b.Status, b.Eligible = "quota_blocked", false
	b.Buckets = []accountpolicy.Bucket{{Scope: "ordinary", DurationSeconds: 604800, UsedPercent: 100, Allowed: &blocked, ObservedAt: now, ResetAt: now.Add(24 * time.Hour)}}
	low := 7000.0
	b.CreditBalance = &low
	p.snapshots["b"] = b
	if got, err := s.Pick(context.Background(), "codex", "gpt-5", cliproxyexecutor.Options{}, auths); err == nil {
		t.Fatalf("picked %v below both floors", got.ID)
	}
	// A manual unlock makes the reserve usable again.
	until := now.Add(time.Hour)
	p.settings.Accounts = map[string]accountpolicy.AccountControl{"b": {CreditReserveUnlockedUntil: &until}}
	if got, err := s.Pick(context.Background(), "codex", "gpt-5", cliproxyexecutor.Options{}, auths); err != nil || got.ID != "b" {
		t.Fatalf("unlock picked %v err=%v, want b", got, err)
	}
}

func TestDeadlineSelectorPrefersAllowanceThatWouldBeLost(t *testing.T) {
	s, p, auths, now := deadlineFixture(t)
	enableCreditSpending(p)
	exhaustCreditAccount(p, now, 62454.42)
	b := p.snapshots["b"]
	b.Buckets[0].ResetAt = now.Add(20 * time.Hour)
	p.snapshots["b"] = b
	got, err := s.Pick(context.Background(), "codex", "gpt-5", cliproxyexecutor.Options{}, auths)
	if err != nil || got.ID != "b" {
		t.Fatalf("picked %v err=%v, want b whose allowance renews soonest", got, err)
	}
}

func TestDeadlineSelectorIgnoresStaleCreditBalance(t *testing.T) {
	s, p, auths, now := deadlineFixture(t)
	enableCreditSpending(p)
	exhaustCreditAccount(p, now, 62454.42)
	a := p.snapshots["a"]
	a.ObservedAt = now.Add(-15 * time.Minute)
	p.snapshots["a"] = a
	got, err := s.Pick(context.Background(), "codex", "gpt-5", cliproxyexecutor.Options{}, auths)
	if err != nil || got.ID != "b" {
		t.Fatalf("picked %v err=%v, want b when a's balance is stale", got, err)
	}
}

func TestDeadlineCreditOwnerPaths(t *testing.T) {
	for _, path := range []string{"bound", "durable", "fork", "pinned", "other_model", "execution_session", "lcp", "pressure"} {
		t.Run(path, func(t *testing.T) {
			for _, tc := range []struct {
				name, want     string
				stateful, hold bool
			}{
				{"stateful", "", true, false},
				{"replayable", "b", false, false},
				{"no_alternative", "a", true, true},
			} {
				if path == "execution_session" && !tc.stateful || path == "other_model" && !tc.stateful {
					continue
				}
				t.Run(tc.name, func(t *testing.T) {
					s, p, auths, now := durableBindingFixture(t)
					provider, model := "mixed", "gpt-5"
					ctx := context.Background()
					initial := minimalOptions("parent", minimalPlain)
					if path == "pressure" {
						provider = "codex"
					}
					if path == "bound" || path == "fork" || path == "pressure" || path == "execution_session" {
						p.settings.StateDir = ""
					}
					if path == "execution_session" {
						ctx = cliproxyexecutor.WithDownstreamWebsocket(ctx)
						initial.Headers = nil
						initial.Metadata[cliproxyexecutor.ExecutionSessionMetadataKey] = "socket"
					}
					if path == "lcp" {
						initial.Headers = nil
						initial.SourceFormat = sdktranslator.FormatOpenAI
						initial.OriginalRequest = []byte(`{"messages":[{"role":"system","content":"stable"},{"role":"user","content":"first"}]}`)
					}
					if path != "pinned" {
						got, err := s.Pick(ctx, provider, model, initial, auths)
						if err != nil || got == nil || got.ID != "a" {
							t.Fatalf("initial pick = %v, %v", got, err)
						}
						s.OnResult(Result{AuthID: "a", Provider: "codex", Model: model, Success: true, Options: initial})
					}
					if path == "durable" || path == "other_model" {
						s = minimalRestart(t, p, auths, now)
					}
					s.SetIdleCheck(func(string) bool { return false })
					enableCreditSpending(p)
					exhaustCreditAccount(p, now, 16000)
					if tc.hold {
						p.settings.Accounts["b"] = accountpolicy.AccountControl{Hold: true}
					}
					body := minimalPlain
					if tc.stateful {
						body = "{" + minimalEncrypted + "}"
					}
					opts := minimalOptions("parent", body)
					switch path {
					case "fork":
						opts = minimalOptions("child", `{"metadata":{"forked_from_thread_id":"parent"},`+body[1:])
					case "pinned":
						opts.Metadata[cliproxyexecutor.PinnedAuthMetadataKey] = "a"
					case "other_model":
						model = "gpt-5.1"
					case "execution_session":
						opts.Headers = nil
						opts.Metadata[cliproxyexecutor.ExecutionSessionMetadataKey] = "socket"
					case "lcp":
						opts.Headers = nil
						opts.SourceFormat = initial.SourceFormat
						opts.OriginalRequest = initial.OriginalRequest
						if tc.stateful {
							opts.Metadata["previous_response_id"] = "bound-state"
						}
					case "pressure":
						s.policy = &pressureSource{p, true}
					}
					got, err := s.Pick(ctx, provider, model, opts, auths)
					if tc.want == "" {
						minimalReject(t, got, err, "account_policy_owner_on_credits")
					} else if err != nil || got == nil || got.ID != tc.want {
						t.Fatalf("owner=%v error=%v, want %s", got, err, tc.want)
					}
					last := p.decisions[len(p.decisions)-1]
					if tc.want == "" && last.Reason != "account_policy_owner_on_credits" ||
						tc.want == "b" && last.Reason != "credit_avoidance_migration_from_a" {
						t.Fatalf("decision = %+v", last)
					}
					if path == "durable" && tc.want == "b" {
						// A failed attempt must leave the saved owner usable for a retry.
						s.OnResult(Result{AuthID: "b", Provider: "codex", Model: model, Options: opts})
						opts = minimalOptions("parent", minimalPlain)
						minimalPick(t, s, provider, model, opts, auths, "b")
						s.OnResult(Result{AuthID: "b", Provider: "codex", Model: model, Success: true, Options: opts})
						minimalPick(t, minimalRestart(t, p, auths, now), provider, model,
							minimalOptions("parent", "{"+minimalEncrypted+"}"), auths, "b")
					}
				})
			}
		})
	}
}

func TestDeadlineCreditFloorOwnerPaths(t *testing.T) {
	for _, path := range []string{"bound", "durable", "durable_cooldown", "both_at_floor"} {
		for _, stateful := range []bool{false, true} {
			name := "replayable"
			if stateful {
				name = "stateful"
			}
			if !stateful && path == "both_at_floor" {
				continue
			}
			t.Run(path+"/"+name, func(t *testing.T) {
				s, p, auths, now := durableBindingFixture(t)
				if path == "bound" {
					p.settings.StateDir = ""
				}
				minimalComplete(t, s, "gpt-5", minimalOptions("parent", minimalPlain), auths, "a")
				if path != "bound" {
					s = minimalRestart(t, p, auths, now)
					s.SetIdleCheck(func(string) bool { return true })
				}
				enableCreditSpending(p)
				exhaustCreditAccount(p, now, 7500)
				if path == "durable_cooldown" {
					auths[0].ModelStates = map[string]*ModelState{"gpt-5": {
						Unavailable: true, NextRetryAfter: now.Add(time.Hour), Quota: QuotaState{Exceeded: true},
						LastError: &Error{HTTPStatus: http.StatusTooManyRequests, Message: "temporarily unavailable"},
					}}
				}
				if path == "both_at_floor" {
					b := p.snapshots["a"]
					b.Identity = p.snapshots["b"].Identity
					p.snapshots["b"] = b
				}
				if stateful {
					got, err := s.Pick(context.Background(), "codex", "gpt-5", minimalOptions("parent", "{"+minimalEncrypted+"}"), auths)
					minimalReject(t, got, err, "account_policy_owner_credit_floor")
					if last := p.decisions[len(p.decisions)-1]; last.Reason != "account_policy_owner_credit_floor" {
						t.Fatalf("decision = %+v", last)
					}
				} else {
					minimalPick(t, s, "codex", "gpt-5", minimalOptions("parent", minimalPlain), auths, "b")
				}
			})
		}
	}
}

func TestManagerPinnedCodexCreditOwner(t *testing.T) {
	for _, route := range []string{"codex", "mixed"} {
		for _, tc := range []struct {
			name, want, code string
		}{
			{"websocket", "", "account_policy_owner_on_credits"},
			{"websocket_floor", "", "account_policy_owner_credit_floor"},
			{"replayable", "b", ""},
			{"no_alternative", "a", ""},
			{"claude_owner", "a", ""},
		} {
			t.Run(route+"/"+tc.name, func(t *testing.T) {
				s, p, auths, now := deadlineFixture(t)
				enableCreditSpending(p)
				balance := 16000.0
				if tc.name == "websocket_floor" {
					balance = 7500
				}
				if tc.name == "claude_owner" {
					a := p.snapshots["a"]
					a.Identity.Provider, auths[0].Provider = "claude", "claude"
					p.snapshots["a"] = a
				} else {
					exhaustCreditAccount(p, now, balance)
				}
				if tc.name == "no_alternative" {
					p.settings.Accounts["b"] = accountpolicy.AccountControl{Hold: true}
				}
				ctx := context.Background()
				opts := minimalOptions("pinned", minimalPlain)
				opts.Metadata[cliproxyexecutor.PinnedAuthMetadataKey] = "a"
				if tc.name != "replayable" {
					ctx = cliproxyexecutor.WithDownstreamWebsocket(ctx)
					opts.Metadata[cliproxyexecutor.ExecutionSessionMetadataKey] = "socket"
				}
				m := NewManager(nil, s, nil)
				m.RegisterExecutor(&openAICompatPoolExecutor{id: "codex"})
				m.RegisterExecutor(&openAICompatPoolExecutor{id: "claude"})
				for _, a := range auths {
					if _, err := m.Register(ctx, a); err != nil {
						t.Fatal(err)
					}
				}
				var got *Auth
				var err error
				if route == "codex" {
					got, err = m.SelectAuth(ctx, auths[0].Provider, "", opts)
				} else {
					got, _, _, err = m.pickNextMixed(ctx, []string{"codex", "claude"}, "", opts, nil)
				}
				if tc.code != "" {
					minimalReject(t, got, err, tc.code)
				} else if err != nil || got == nil || got.ID != tc.want {
					t.Fatalf("pinned owner=%v error=%v, want %s", got, err, tc.want)
				}
			})
		}
	}
}

func TestDeadlineCreditRankingRejectsPressureSpill(t *testing.T) {
	s, p, auths, now := deadlineFixture(t)
	s.policy = &pressureSource{p, true}
	enableCreditSpending(p)
	exhaustCreditAccount(p, now, 16000)
	m := NewManager(nil, s, nil)
	for range 4 {
		opts, lease := m.trackPolicyRequest(context.Background(), cliproxyexecutor.Options{})
		defer lease.release()
		got := minimalPick(t, s, "codex", "gpt-5", opts, auths, "b")
		if err := beginPolicyAttempt(context.Background(), opts, got.ID); err != nil {
			t.Fatal(err)
		}
	}
}

type creditDuplexTestExecutor struct {
	*openAICompatPoolExecutor
	followup func(context.Context, *Auth)
}

func (e *creditDuplexTestExecutor) ExecuteStream(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	e.followup(ctx, auth)
	return e.openAICompatPoolExecutor.ExecuteStream(ctx, auth, req, opts)
}

func TestCodexDuplexFollowupChecksLiveCreditState(t *testing.T) {
	for _, tc := range []struct {
		name, code string
		balance    float64
		hold       bool
	}{
		{"allowance_elsewhere", "account_policy_owner_on_credits", 16000, false},
		{"floor", "account_policy_owner_credit_floor", 7500, false},
		{"no_alternative", "", 16000, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, p, auths, now := deadlineFixture(t)
			enableCreditSpending(p)
			m := NewManager(nil, s, nil)
			ctx := cliproxyexecutor.WithDownstreamWebsocket(context.Background())
			ctx = cliproxyexecutor.WithWebsocketInput(ctx, make(chan cliproxyexecutor.WebsocketInput))
			frontEndChecks := 0
			ctx = cliproxyexecutor.WithWebsocketTurnAuthorizer(ctx, func([]byte) ([]byte, error) {
				frontEndChecks++
				return nil, nil
			})
			const model = "credit-duplex-fixture"
			reg := registry.GetGlobalRegistry()
			for _, a := range auths {
				if _, err := m.Register(ctx, a); err != nil {
					t.Fatal(err)
				}
				reg.RegisterClient(a.ID, "codex", []*registry.ModelInfo{{ID: model}})
				t.Cleanup(func() { reg.UnregisterClient(a.ID) })
			}
			m.RegisterExecutor(&creditDuplexTestExecutor{
				openAICompatPoolExecutor: &openAICompatPoolExecutor{id: "codex"},
				followup: func(ctx context.Context, auth *Auth) {
					if auth.ID != "a" {
						t.Errorf("initial owner = %s, want a", auth.ID)
					}
					exhaustCreditAccount(p, now, tc.balance)
					if tc.hold {
						p.settings.Accounts["b"] = accountpolicy.AccountControl{Hold: true}
					}
					for _, frame := range []string{
						`{"type":"response.create","input":"continue"}`,
						`{"type":"response.append","input":"continue"}`,
						`{"type":"response.steer","input":"continue"}`,
					} {
						refusal, err := cliproxyexecutor.AuthorizeWebsocketTurn(ctx, []byte(frame))
						if err != nil {
							t.Errorf("follow-up closed the socket: %v", err)
						}
						if tc.code == "" {
							if len(refusal) != 0 {
								t.Errorf("follow-up rejected without an alternative: %s", refusal)
							}
							continue
						}
						var payload struct {
							Type   string
							Status int
							Error  struct{ Code string }
						}
						if errDecode := json.Unmarshal(refusal, &payload); errDecode != nil || payload.Type != "error" || payload.Status != http.StatusConflict || payload.Error.Code != tc.code {
							t.Errorf("frame %s: refusal = %s, want 409 %s", frame, refusal, tc.code)
						}
					}
				},
			})
			opts := minimalOptions("socket", minimalPlain)
			opts.Metadata[cliproxyexecutor.ExecutionSessionMetadataKey] = "socket"
			stream, err := m.ExecuteStream(ctx, []string{"codex"}, cliproxyexecutor.Request{Model: model, Payload: []byte(minimalPlain)}, opts)
			if err != nil {
				t.Fatal(err)
			}
			readOpenAICompatStreamPayload(t, stream)
			if frontEndChecks != 3 {
				t.Fatalf("front-end checks = %d, want 3", frontEndChecks)
			}
		})
	}
}
