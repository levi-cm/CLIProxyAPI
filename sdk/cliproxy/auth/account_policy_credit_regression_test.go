package auth

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/accountpolicy"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/accountpolicybindings"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestCreditRefusalPreservesConversationOwnership(t *testing.T) {
	for _, path := range []string{"live", "durable_restart", "lcp", "fork"} {
		t.Run(path, func(t *testing.T) {
			s, p, auths, now := durableBindingFixture(t)
			ctx := context.Background()
			const model = "gpt-5"
			lcpOptions := func(body string) cliproxyexecutor.Options {
				return cliproxyexecutor.Options{
					SourceFormat: sdktranslator.FormatOpenAI, OriginalRequest: []byte(body),
					Metadata: map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "caller"},
				}
			}
			const transcript = `{"messages":[{"role":"system","content":"fixed"},{"role":"user","content":"first conversation"}]}`
			if path == "live" || path == "lcp" {
				p.settings.StateDir = ""
			}
			initial := minimalOptions("parent", minimalPlain)
			if path == "lcp" {
				initial = lcpOptions(transcript)
			}
			minimalComplete(t, s, model, initial, auths, "a")
			if path == "durable_restart" || path == "fork" {
				s = minimalRestart(t, p, auths, now)
			}
			// A busy owner keeps even self-contained work from moving.
			s.SetIdleCheck(func(string) bool { return false })
			enableCreditSpending(p)
			exhaustCreditAccount(p, now, 16000)

			opts := minimalOptions("parent", minimalPlain)
			if path == "lcp" {
				opts = lcpOptions(transcript)
			}
			if path == "fork" {
				opts = minimalOptions("child", `{"metadata":{"forked_from_thread_id":"parent"},"input":"continue"}`)
			}
			got, err := s.Pick(ctx, "codex", model, opts, auths)
			minimalReject(t, got, err, ownerOnCreditsCode)

			switch path {
			case "live":
				key := policyBindingKey("codex", model, initial)
				if owner, found := s.affinity.cache.Get(key); !found || owner != "a" || s.bindings[key].authID != "a" {
					t.Fatalf("live binding changed after refusal: %q, found=%v", owner, found)
				}
			case "durable_restart", "fork":
				if s.affinity.cache.Len() != 0 || len(s.bindings) != 0 {
					t.Fatal("refusal populated a live binding")
				}
				store := s.durableStore()
				key := accountpolicybindings.NewKey(policyClientScope(initial), "codex", "codex:parent", model)
				if owner, found, errLookup := store.Lookup(key); errLookup != nil || !found || owner.CredentialID != "a" {
					t.Fatalf("durable parent=%+v found=%v error=%v, want a", owner, found, errLookup)
				}
				child := accountpolicybindings.NewKey(policyClientScope(opts), "codex", "codex:child", model)
				if _, found, errLookup := store.Lookup(child); errLookup != nil || found {
					t.Fatalf("refusal persisted a child: found=%v error=%v", found, errLookup)
				}
			case "lcp":
				namespace := lcpAffinityNamespace("codex", model, opts.Metadata)
				fingerprints, minPrefix := lcpFingerprintsFromMetadata(opts.Metadata)
				if match, found := s.affinity.matcher.MatchFingerprints(namespace, fingerprints, minPrefix); !found || match.AuthID != "a" {
					t.Fatalf("LCP owner=%q found=%v, want a", match.AuthID, found)
				}
				fresh := lcpOptions(`{"messages":[{"role":"system","content":"fixed"},{"role":"user","content":"separate conversation"}]}`)
				minimalPick(t, s, "codex", model, fresh, auths, "b")
			}
		})
	}
}

func TestCreditOwnerCodexTurnStateHeader(t *testing.T) {
	for _, balance := range []float64{16000, 7500} {
		s, p, auths, now := durableBindingFixture(t)
		minimalComplete(t, s, "gpt-5", minimalOptions("owner", minimalPlain), auths, "a")
		enableCreditSpending(p)
		exhaustCreditAccount(p, now, balance)
		opts := minimalOptions("owner", minimalPlain)
		opts.Headers.Set("X-Codex-Turn-State", "opaque")
		want := ownerOnCreditsCode
		if balance == 7500 {
			want = ownerCreditFloorCode
		}
		got, err := s.Pick(context.Background(), "codex", "gpt-5", opts, auths)
		minimalReject(t, got, err, want)
	}
}

func TestCreditRequiredWebsocketExcludesHTTPAllowance(t *testing.T) {
	s, p, auths, now := deadlineFixture(t)
	auths[0].Attributes["websockets"] = "true"
	enableCreditSpending(p)
	exhaustCreditAccount(p, now, 16000)
	ctx := cliproxyexecutor.WithRequiredUpstreamWebsocket(cliproxyexecutor.WithDownstreamWebsocket(context.Background()))
	m := NewManager(nil, s, nil)
	m.RegisterExecutor(&openAICompatPoolExecutor{id: "codex"})
	for _, a := range auths {
		if _, err := m.Register(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	opts := minimalOptions("pinned", minimalPlain)
	opts.Metadata[cliproxyexecutor.PinnedAuthMetadataKey] = "a"
	opts.Metadata[cliproxyexecutor.ExecutionSessionMetadataKey] = "socket"
	got, _, _, err := m.pickNextMixed(ctx, []string{"codex"}, "", opts, nil)
	if err != nil || got == nil || got.ID != "a" {
		t.Fatalf("pinned selection = %v, %v", got, err)
	}
}

func TestCreditFloorAfterOtherModelRecovery(t *testing.T) {
	for _, mode := range []string{"available", "cooldown", "fleet_floor"} {
		t.Run(mode, func(t *testing.T) {
			s, p, auths, now := durableBindingFixture(t)
			minimalComplete(t, s, "gpt-5", minimalOptions("owner", minimalPlain), auths, "a")
			enableCreditSpending(p)
			exhaustCreditAccount(p, now, 7500)
			if mode == "cooldown" {
				auths[0].ModelStates = map[string]*ModelState{"gpt-5.1": {
					Unavailable: true, NextRetryAfter: now.Add(time.Hour), Quota: QuotaState{Exceeded: true},
					LastError: &Error{HTTPStatus: http.StatusTooManyRequests, Message: "fixture cooldown"},
				}}
			}
			if mode == "fleet_floor" {
				b := p.snapshots["a"]
				b.Identity = p.snapshots["b"].Identity
				p.snapshots["b"] = b
			}
			got, err := s.Pick(context.Background(), "mixed", "gpt-5.1", minimalOptions("owner", "{"+minimalEncrypted+"}"), auths)
			minimalReject(t, got, err, ownerCreditFloorCode)
		})
	}
}

type creditOverrideSource struct {
	*policyTestSource
	preferred string
	split     bool
}

func (p *creditOverrideSource) PreferredAccount(string) string { return p.preferred }
func (p *creditOverrideSource) RoutingSplit(string) (string, []accountpolicy.RoutingShare) {
	if !p.split {
		return "", nil
	}
	return "split", []accountpolicy.RoutingShare{{CredentialID: "a"}, {CredentialID: "b"}}
}

func TestCreditBoundaryRetainsPreferredOverride(t *testing.T) {
	s, p, auths, now := deadlineFixture(t)
	source := &creditOverrideSource{policyTestSource: p}
	s.policy = source
	minimalPick(t, s, "codex", "gpt-5", minimalOptions("owner", minimalPlain), auths, "a")
	enableCreditSpending(p)
	exhaustCreditAccount(p, now, 16000)
	b := p.snapshots["a"]
	b.Identity = p.snapshots["b"].Identity
	p.snapshots["b"] = b
	source.preferred = "b"
	minimalPick(t, s, "codex", "gpt-5", minimalOptions("owner", minimalPlain), auths, "b")
}

func TestCreditSplitKeepsAllowanceAndIgnoresClaudeAsAlternative(t *testing.T) {
	s, p, auths, now := deadlineFixture(t)
	s.policy = &creditOverrideSource{policyTestSource: p, split: true}
	enableCreditSpending(p)
	exhaustCreditAccount(p, now, 16000)
	m := NewManager(nil, s, nil)
	for range 4 {
		opts, lease := m.trackPolicyRequest(context.Background(), cliproxyexecutor.Options{})
		defer lease.release()
		minimalPick(t, s, "codex", "gpt-5", opts, auths, "b")
		if err := beginPolicyAttempt(context.Background(), opts, "b"); err != nil {
			t.Fatal(err)
		}
	}
	minimalPick(t, s, "mixed", "gpt-5", minimalOptions("owner", minimalPlain), auths[:1], "a")
	b := p.snapshots["b"]
	b.Identity.Provider, auths[1].Provider = "claude", "claude"
	p.snapshots["b"] = b
	minimalPick(t, s, "mixed", "gpt-5", minimalOptions("owner", "{"+minimalEncrypted+"}"), auths, "a")
}

func TestCreditChecksLeaveIneligibleNonCreditAffinityToBase(t *testing.T) {
	for _, path := range []string{"bound", "parent"} {
		for _, disable := range []bool{false, true} {
			s, p, auths, now := deadlineFixture(t)
			r := &deadlineRankingSelector{owner: s}
			minimalPick(t, s, "codex", "gpt-5", minimalOptions("parent", minimalPlain), auths, "a")
			enableCreditSpending(p)
			if disable {
				p.settings.CreditSpending.Enabled = false
				exhaustCreditAccount(p, now, 16000)
			} else {
				p.settings.Accounts["a"] = accountpolicy.AccountControl{Hold: true}
			}
			opts := minimalOptions("parent", "{"+minimalEncrypted+"}")
			ctx := context.Background()
			var got *Auth
			var err error
			if path == "parent" {
				got, err = r.PickParent(ctx, "codex", "gpt-5", opts, "codex:parent", auths[0], auths)
			} else {
				got, err = r.PickBound(ctx, "codex", "gpt-5", opts, auths[0], auths)
			}
			if err != nil || got != auths[0] {
				t.Fatalf("%s disabled=%v: %v, %v", path, disable, got, err)
			}
		}
	}
}

func TestCreditFloorResolverReceivesRawRouteModelAfterRestore(t *testing.T) {
	s, p, auths, now := durableBindingFixture(t)
	const route = "gpt-5(high)"
	minimalComplete(t, s, route, minimalOptions("owner", minimalPlain), auths, "a")
	enableCreditSpending(p)
	exhaustCreditAccount(p, now, 7500)
	s.SetModelResolver(func(a *Auth, model string) string {
		if model != route {
			t.Errorf("%s model resolver got %q, want %q", a.ID, model, route)
		}
		return "gpt-5"
	})
	got, err := s.Pick(context.Background(), "codex", route, minimalOptions("owner", "{"+minimalEncrypted+"}"), auths)
	minimalReject(t, got, err, ownerCreditFloorCode)
}

func TestCreditFloorWhenOnlyLCPOrDerivedOwnerIsKnown(t *testing.T) {
	for _, path := range []string{"lcp", "derived"} {
		t.Run(path, func(t *testing.T) {
			s, p, auths, now := deadlineFixture(t)
			opts := func(stateful bool) cliproxyexecutor.Options {
				req := cliproxyexecutor.Options{Metadata: map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "caller"}}
				if path == "lcp" {
					req.SourceFormat = sdktranslator.FormatOpenAI
				}
				req.OriginalRequest = []byte(`{"messages":[{"role":"system","content":"fixed"},{"role":"user","content":"first"}]}`)
				if stateful {
					req.Metadata["previous_response_id"] = "opaque"
				}
				return req
			}
			minimalPick(t, s, "mixed", "gpt-5", opts(false), auths, "a")
			enableCreditSpending(p)
			exhaustCreditAccount(p, now, 7500)
			p.settings.Accounts["b"] = accountpolicy.AccountControl{Hold: true}
			got, err := s.Pick(context.Background(), "mixed", "gpt-5", opts(true), auths)
			minimalReject(t, got, err, ownerCreditFloorCode)
		})
	}
}
