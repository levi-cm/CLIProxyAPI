package auth

import (
	"context"
	"net/http"
	"testing"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// A fork inherits its parent's upstream thread even with plain input, so a
// parent at its credit floor gets the floor refusal instead of a move.
func TestCreditFloorForkLineageIsAccountBound(t *testing.T) {
	for _, path := range []string{"live", "durable_restart"} {
		t.Run(path, func(t *testing.T) {
			s, p, auths, now := durableBindingFixture(t)
			if path == "live" {
				p.settings.StateDir = ""
			}
			minimalComplete(t, s, "gpt-5", minimalOptions("parent", minimalPlain), auths, "a")
			if path == "durable_restart" {
				s = minimalRestart(t, p, auths, now)
			}
			enableCreditSpending(p)
			exhaustCreditAccount(p, now, 7500)
			opts := minimalOptions("child", `{"metadata":{"forked_from_thread_id":"parent"},"input":"continue"}`)
			got, err := s.Pick(context.Background(), "codex", "gpt-5", opts, auths)
			minimalReject(t, got, err, ownerCreditFloorCode)
		})
	}
}

// The positive transport direction: a WebSocket-capable allowance account is a
// usable alternative for a pinned WebSocket request, so the credit owner refuses.
func TestCreditRequiredWebsocketCountsWebsocketAllowance(t *testing.T) {
	s, p, auths, now := deadlineFixture(t)
	for _, a := range auths {
		if a.Attributes == nil {
			a.Attributes = map[string]string{}
		}
		a.Attributes["websockets"] = "true"
	}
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
	if refusal := CodexCreditOwnerConflict(err); refusal == nil || refusal.Code != ownerOnCreditsCode {
		t.Fatalf("pinned selection = %v, %v; want %s", got, err, ownerOnCreditsCode)
	}
}

// Ordinary pinned turns must not pay for an alternatives scan while the owner
// still has allowance; the scan starts only once the owner spends credits.
func TestPinnedCreditScanOnlyWhenOwnerSpendsCredits(t *testing.T) {
	s, p, auths, now := deadlineFixture(t)
	enableCreditSpending(p)
	m := NewManager(nil, s, nil)
	m.RegisterExecutor(&openAICompatPoolExecutor{id: "codex"})
	for _, a := range auths {
		if _, err := m.Register(context.Background(), a); err != nil {
			t.Fatal(err)
		}
	}
	opts := minimalOptions("pinned", minimalPlain)
	ctx := m.pinnedCodexCreditContext(context.Background(), s, "", "a", opts, nil, now)
	if ctx.Value(pinnedCodexAlternativesKey{}) != nil {
		t.Fatal("allowance owner scanned alternatives")
	}
	exhaustCreditAccount(p, now, 16000)
	ctx = m.pinnedCodexCreditContext(context.Background(), s, "", "a", opts, nil, now)
	if alternatives, _ := ctx.Value(pinnedCodexAlternativesKey{}).([]*Auth); len(alternatives) == 0 {
		t.Fatal("credit owner did not collect alternatives")
	}
}

// Base migrated a replayable session from an allowance owner to a credit
// account at a boundary; allowance-first ranking keeps the allowance owner.
func TestDeadlineBoundaryKeepsAllowanceOwnerOverCreditAccount(t *testing.T) {
	s, p, auths, now := deadlineFixture(t)
	creditSessionOptions := func() cliproxyexecutor.Options {
		return cliproxyexecutor.Options{Headers: http.Header{"X-Claude-Code-Session-Id": []string{"credit-session"}}, OriginalRequest: []byte(`{"input":"full replayable input"}`), Metadata: map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "caller"}}
	}
	exhaustCreditAccount(p, now, 62454.42)
	first, err := s.Pick(context.Background(), "codex", "gpt-5", creditSessionOptions(), auths)
	if err != nil || first.ID != "b" {
		t.Fatalf("first=%v err=%v, want allowance account b", first, err)
	}
	enableCreditSpending(p)
	next, err := s.Pick(context.Background(), "codex", "gpt-5", creditSessionOptions(), auths)
	if err != nil || next.ID != "b" {
		t.Fatalf("next=%v err=%v, want allowance owner b retained", next, err)
	}
}

// Self-contained work of an idle credit owner moves to the allowance account
// like a deadline-boundary migration; account-bound or pinned work still refuses.
func TestCreditOwnerMovesSelfContainedWork(t *testing.T) {
	for _, path := range []string{"bound", "durable", "lcp", "pressure", "fork", "pinned", "busy"} {
		t.Run(path, func(t *testing.T) {
			s, p, auths, now := durableBindingFixture(t)
			provider, model := "mixed", "gpt-5"
			initial := minimalOptions("parent", minimalPlain)
			if path == "pressure" {
				provider = "codex"
			}
			if path != "durable" {
				p.settings.StateDir = ""
			}
			if path == "lcp" {
				initial.Headers = nil
				initial.SourceFormat = sdktranslator.FormatOpenAI
				initial.OriginalRequest = []byte(`{"messages":[{"role":"system","content":"stable"},{"role":"user","content":"first"}]}`)
			}
			if path != "pinned" {
				if got, err := s.Pick(context.Background(), provider, model, initial, auths); err != nil || got == nil || got.ID != "a" {
					t.Fatalf("initial pick = %v, %v", got, err)
				}
				s.OnResult(Result{AuthID: "a", Provider: "codex", Model: model, Success: true, Options: initial})
			}
			if path == "durable" {
				s = minimalRestart(t, p, auths, now)
			}
			s.SetIdleCheck(func(string) bool { return path != "busy" })
			enableCreditSpending(p)
			exhaustCreditAccount(p, now, 16000)
			opts := minimalOptions("parent", minimalPlain)
			switch path {
			case "lcp":
				opts = initial
			case "pressure":
				s.policy = &pressureSource{p, true}
			case "fork":
				opts = minimalOptions("child", `{"metadata":{"forked_from_thread_id":"parent"},"input":"continue"}`)
			case "pinned":
				opts.Metadata[cliproxyexecutor.PinnedAuthMetadataKey] = "a"
			}
			got, err := s.Pick(context.Background(), provider, model, opts, auths)
			if path == "fork" || path == "pinned" || path == "busy" {
				minimalReject(t, got, err, ownerOnCreditsCode)
				return
			}
			if err != nil || got == nil || got.ID != "b" {
				t.Fatalf("pick = %v, %v; want allowance account b", got, err)
			}
			// The move rebinds, so later account-bound turns stay on b.
			s.OnResult(Result{AuthID: "b", Provider: "codex", Model: model, Success: true, Options: opts})
			next := opts
			if path != "lcp" {
				next = minimalOptions("parent", "{"+minimalEncrypted+"}")
			}
			if got, err = s.Pick(context.Background(), provider, model, next, auths); err != nil || got == nil || got.ID != "b" {
				t.Fatalf("next pick = %v, %v; want rebound owner b", got, err)
			}
		})
	}
}
