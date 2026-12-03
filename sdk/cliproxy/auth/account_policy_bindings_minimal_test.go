package auth

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/accountpolicy"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/accountpolicybindings"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

const minimalPlain = `{"input":"hello"}`
const minimalEncrypted = `"input":[{"type":"reasoning","encrypted_content":"opaque"}]`
const minimalFork = `{"metadata":{"forked_from_thread_id":"parent"},"input":[{"type":"reasoning","encrypted_content":"opaque"}]}`

func minimalOptions(thread, body string) cliproxyexecutor.Options {
	return bindingOptions(thread, "caller", body)
}

func minimalPick(t *testing.T, s *EarliestDeadlineSelector, provider, model string, opts cliproxyexecutor.Options, auths []*Auth, want string) *Auth {
	t.Helper()
	got, err := s.Pick(context.Background(), provider, model, opts, auths)
	if err != nil || got == nil || got.ID != want {
		id := ""
		if got != nil {
			id = got.ID
		}
		t.Fatalf("%s/%s owner=%q error=%v, want %s", provider, model, id, err, want)
	}
	return got
}

func minimalReject(t *testing.T, got *Auth, err error, code string) {
	t.Helper()
	var rejection *Error
	if got != nil || !errors.As(err, &rejection) || rejection.HTTPStatus != http.StatusConflict || rejection.Code != code {
		id := ""
		if got != nil {
			id = got.ID
		}
		t.Fatalf("owner=%q error=%v, want 409 %s", id, err, code)
	}
}

func minimalComplete(t *testing.T, s *EarliestDeadlineSelector, model string, opts cliproxyexecutor.Options, auths []*Auth, owner string) {
	t.Helper()
	minimalPick(t, s, "codex", model, opts, auths, owner)
	s.OnResult(Result{AuthID: owner, Provider: "codex", Model: model, Success: true, Options: opts})
}

func minimalRestart(t *testing.T, p *policyTestSource, auths []*Auth, now time.Time) *EarliestDeadlineSelector {
	t.Helper()
	s := NewEarliestDeadlineSelector(p, &FillFirstSelector{}, func() time.Time { return now })
	t.Cleanup(s.Stop)
	setBindingResolver(s, auths)
	return s
}

func TestMinimalOwnerModelSwitchAndFork(t *testing.T) {
	for _, fork := range []bool{false, true} {
		name := "same_session"
		if fork {
			name = "fork"
		}
		t.Run(name, func(t *testing.T) {
			s, p, auths, now := durableBindingFixture(t)
			minimalComplete(t, s, "gpt-5", minimalOptions("parent", minimalPlain), auths, "a")
			addExpiringCredit(p, now)
			restarted := minimalRestart(t, p, auths, now)
			const model = "gpt-5.1"
			thread, body := "parent", "{"+minimalEncrypted+"}"
			if fork {
				thread, body = "child", minimalFork
			}
			opts := minimalOptions(thread, body)
			minimalPick(t, restarted, "codex", model, opts, auths, "a")
			selection, ok := opts.Metadata[durableBindingSelectionKey].(durableSelection)
			if !ok || selection.expected != nil || opts.Metadata["account_policy_binding_lookup"] != "session_hit" {
				t.Fatal("recovered owner was not captured as a new model binding")
			}
			if id, ok := restarted.affinity.cache.Get(policyBindingKey("codex", model, opts)); !ok || id != "a" {
				t.Fatal("recovered owner was not cached through ordinary affinity")
			}
			restarted.OnResult(Result{AuthID: "a", Provider: "codex", Model: model, Success: true, Options: opts})
			resume := minimalOptions(thread, "{"+minimalEncrypted+"}")
			minimalPick(t, minimalRestart(t, p, auths, now), "codex", model, resume, auths, "a")
			if resume.Metadata["account_policy_binding_lookup"] != "hit" {
				t.Fatal("completed turn did not persist the new exact key")
			}
		})
	}
}

func TestMinimalOwnerRejectsUnsafeRecovery(t *testing.T) {
	for _, tc := range []struct{ name, code string }{
		{"unavailable", "unsafe_affinity_unavailable"},
		{"identity_changed", "account_policy_owner_mismatch"},
		{"session_conflict", "account_policy_owner_conflict"},
		{"parent_conflict", "account_policy_owner_conflict"},
		{"child_and_parent_disagree", "account_policy_owner_conflict"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, p, auths, now := durableBindingFixture(t)
			minimalComplete(t, s, "gpt-5", minimalOptions("parent", minimalPlain), auths, "a")
			addExpiringCredit(p, now)
			opts := minimalOptions("parent", "{"+minimalEncrypted+"}")
			switch tc.name {
			case "unavailable":
				p.settings.Accounts["a"] = accountpolicy.AccountControl{Hold: true}
			case "identity_changed":
				auths[0].Metadata["account_id"] = "replacement"
				auths[0].Metadata["workspace_id"] = "replacement"
			case "session_conflict", "parent_conflict":
				minimalComplete(t, s, "gpt-5.2", minimalOptions("parent", minimalPlain), auths, "b")
				if tc.name == "parent_conflict" {
					opts = minimalOptions("child", minimalFork)
				}
			case "child_and_parent_disagree":
				minimalComplete(t, s, "gpt-5.2", minimalOptions("child", minimalPlain), auths, "b")
				opts = minimalOptions("child", minimalFork)
			}
			got, err := minimalRestart(t, p, auths, now).Pick(context.Background(), "codex", "gpt-5.1", opts, auths)
			minimalReject(t, got, err, tc.code)
			if tc.code == "account_policy_owner_conflict" && opts.Metadata["account_policy_binding_lookup"] != "session_conflict" {
				t.Fatal("cross-model conflict was not classified")
			}
		})
	}
}

func TestMinimalOwnerKeepsUnknownForIneligibleIDs(t *testing.T) {
	for _, tc := range []struct {
		name, fields string
		headers      http.Header
	}{
		{name: "prompt_cache_key", fields: `"prompt_cache_key":"shared",`},
		{name: "conversation", fields: `"conversation":{"id":"conversation"},`},
		{name: "generic_thread", headers: http.Header{"X-Thread-Id": {"thread"}}},
		{name: "agent_alias", headers: http.Header{"Session-Id": {"parent"}, "Thread-Id": {"child"}, "X-Codex-Turn-Metadata": {`{"agent_name":"/root/worker"}`}}},
		{name: "bounded", headers: http.Header{"Session-Id": {strings.Repeat("x", 253)}}},
		{name: "metadata_only", headers: http.Header{"X-Codex-Turn-Metadata": {`{"session_id":"metadata-only"}`}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, auths, _ := durableBindingFixture(t)
			opts := minimalOptions("", "{"+tc.fields+minimalEncrypted+"}")
			opts.Headers = tc.headers
			id, _ := extractExplicitSessionIDs(opts.Headers, opts.OriginalRequest, opts.Metadata)
			if id == "" {
				t.Fatal("fixture did not produce an explicit identity")
			}
			owner, _ := durableOwner(auths[0])
			if err := s.durableStore().Put(accountpolicybindings.NewKey(policyClientScope(opts), "codex", id, "gpt-5"), owner, nil); err != nil {
				t.Fatal(err)
			}
			got, err := s.Pick(context.Background(), "codex", "gpt-5.1", opts, auths)
			minimalReject(t, got, err, "account_policy_owner_unknown")
		})
	}
}

func TestMinimalOwnerSubagentAndForkParentIdentity(t *testing.T) {
	subagent := func(thread, body string) cliproxyexecutor.Options {
		opts := minimalOptions("root", body)
		opts.Headers.Set("X-Openai-Subagent", "collab_spawn")
		if thread != "" {
			opts.Headers.Set("Thread-Id", thread)
		}
		return opts
	}
	t.Run("subagent_without_thread_id_keeps_unknown", func(t *testing.T) {
		s, p, auths, now := durableBindingFixture(t)
		minimalComplete(t, s, "gpt-5", minimalOptions("root", minimalPlain), auths, "a")
		addExpiringCredit(p, now)
		minimalComplete(t, s, "gpt-5.2", subagent("child", minimalPlain), auths, "b")
		// The root Session-Id names the root conversation, not this child.
		got, err := minimalRestart(t, p, auths, now).Pick(context.Background(), "codex", "gpt-5.1", subagent("", "{"+minimalEncrypted+"}"), auths)
		minimalReject(t, got, err, "account_policy_owner_unknown")
	})
	t.Run("subagent_with_thread_id_recovers_own_owner", func(t *testing.T) {
		s, p, auths, now := durableBindingFixture(t)
		minimalComplete(t, s, "gpt-5", minimalOptions("root", minimalPlain), auths, "a")
		addExpiringCredit(p, now)
		minimalComplete(t, s, "gpt-5.2", subagent("child", minimalPlain), auths, "b")
		minimalPick(t, minimalRestart(t, p, auths, now), "codex", "gpt-5.1", subagent("child", "{"+minimalEncrypted+"}"), auths, "b")
	})
	t.Run("fork_with_unverifiable_parent_keeps_unknown", func(t *testing.T) {
		s, p, auths, now := durableBindingFixture(t)
		minimalComplete(t, s, "gpt-5", minimalOptions("child", minimalPlain), auths, "a")
		addExpiringCredit(p, now)
		parent := strings.Repeat("p", 253)
		opts := minimalOptions("child", `{"metadata":{"forked_from_thread_id":"`+parent+`"},`+minimalEncrypted+`}`)
		got, err := minimalRestart(t, p, auths, now).Pick(context.Background(), "codex", "gpt-5.1", opts, auths)
		minimalReject(t, got, err, "account_policy_owner_unknown")
	})
}

// These cases capture the production-base outcomes, including pre-existing routing behavior.
func TestMinimalOwnerPreservesBaseDecisions(t *testing.T) {
	t.Run("plain_model_switch_and_nonfork_parent_miss", func(t *testing.T) {
		s, p, auths, now := durableBindingFixture(t)
		minimalComplete(t, s, "gpt-5", minimalOptions("parent", minimalPlain), auths, "a")
		addExpiringCredit(p, now)
		minimalPick(t, s, "codex", "gpt-5.1", minimalOptions("parent", minimalPlain), auths, "b")
		child := minimalOptions("parent", "{"+minimalEncrypted+"}")
		child.Headers.Set("Thread-Id", "child")
		got, err := s.Pick(context.Background(), "codex", "gpt-5.2", child, auths)
		minimalReject(t, got, err, "account_policy_owner_unknown")
	})
	t.Run("parent_live_conflicts_with_exact_after_interruption", func(t *testing.T) {
		s, p, auths, _ := durableBindingFixture(t)
		p.settings.Affinity = "deadline_at_boundary"
		minimalComplete(t, s, "gpt-5", minimalOptions("parent", minimalPlain), auths[1:], "b")
		minimalComplete(t, s, "gpt-5.1", minimalOptions("child", minimalPlain), auths[1:], "b")
		// Move the parent's live affinity to A without persisting the interrupted turn.
		minimalPick(t, s, "codex", "gpt-5", minimalOptions("parent", minimalPlain), auths, "a")
		got, err := s.Pick(context.Background(), "codex", "gpt-5", minimalOptions("child", minimalFork), auths)
		minimalReject(t, got, err, "account_policy_owner_conflict")
	})
	t.Run("exact_parent_overrides_child_other_model_after_restart", func(t *testing.T) {
		s, p, auths, now := durableBindingFixture(t)
		minimalComplete(t, s, "gpt-5", minimalOptions("parent", minimalPlain), auths[1:], "b")
		minimalComplete(t, s, "gpt-5.1", minimalOptions("parent", minimalPlain), auths, "a")
		minimalComplete(t, s, "gpt-5.1", minimalOptions("child", `{"metadata":{"forked_from_thread_id":"parent"},"input":"plain"}`), auths, "a")
		// pre-existing: an exact parent outranks the child's other-model record.
		minimalPick(t, minimalRestart(t, p, auths, now), "codex", "gpt-5", minimalOptions("child", minimalFork), auths, "b")
	})
	t.Run("live_claude_continuation_on_mixed_alias", func(t *testing.T) {
		s, p, auths, now := durableBindingFixture(t)
		minimalComplete(t, s, "gpt-5", minimalOptions("thread", minimalPlain), auths, "a")
		claude := &Auth{ID: "claude", Provider: "claude"}
		snapshot := p.snapshots["b"]
		snapshot.Identity.CredentialID, snapshot.Identity.Provider = claude.ID, claude.Provider
		p.snapshots[claude.ID] = snapshot
		p.settings.Accounts["a"] = accountpolicy.AccountControl{Hold: true}
		p.settings.Accounts["b"] = accountpolicy.AccountControl{Hold: true}
		mixed := append(auths, claude)
		minimalPick(t, s, "mixed", "mixed-alias", minimalOptions("thread", minimalPlain), mixed, claude.ID)
		minimalPick(t, s, "mixed", "mixed-alias", minimalOptions("thread", "{"+minimalEncrypted+"}"), mixed, claude.ID)
		// With no live affinity and no eligible Codex candidate, base refuses the turn.
		got, err := minimalRestart(t, p, auths, now).Pick(context.Background(), "mixed", "mixed-alias", minimalOptions("thread", "{"+minimalEncrypted+"}"), mixed)
		minimalReject(t, got, err, "account_policy_owner_unknown")
	})
	t.Run("failed_fork_retry_after_parent_migration", func(t *testing.T) {
		s, p, auths, now := durableBindingFixture(t)
		p.settings.Affinity = "deadline_at_boundary"
		minimalComplete(t, s, "gpt-5", minimalOptions("parent", minimalPlain), auths, "a")
		minimalPick(t, s, "codex", "gpt-5", minimalOptions("child", minimalFork), auths, "a")
		s.OnResult(Result{AuthID: "a", Provider: "codex", Model: "gpt-5", Success: false})
		addExpiringCredit(p, now)
		minimalComplete(t, s, "gpt-5", minimalOptions("parent", minimalPlain), auths, "b")
		minimalComplete(t, s, "gpt-5", minimalOptions("child", minimalFork), auths, "a")
		minimalPick(t, minimalRestart(t, p, auths, now), "codex", "gpt-5", minimalOptions("child", minimalFork), auths, "a")
	})
	t.Run("nonfork_subagent_keeps_live_child", func(t *testing.T) {
		for _, model := range []string{"gpt-5", "gpt-5.1"} {
			t.Run(model, func(t *testing.T) {
				s, p, auths, now := durableBindingFixture(t)
				minimalComplete(t, s, model, minimalOptions("parent", minimalPlain), auths, "a")
				addExpiringCredit(p, now)
				minimalPick(t, s, "codex", "gpt-5.1", minimalOptions("child", minimalPlain), auths, "b")
				child := minimalOptions("parent", "{"+minimalEncrypted+"}")
				child.Headers.Set("Thread-Id", "child")
				minimalPick(t, s, "codex", "gpt-5.1", child, auths, "b")
			})
		}
	})
}
