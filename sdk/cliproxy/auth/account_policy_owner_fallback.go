package auth

import (
	"context"
	"crypto/sha256"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/accountpolicybindings"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
	"github.com/tidwall/gjson"
)

func recoverableCodexSession(id string) bool {
	value, codex := strings.CutPrefix(id, "codex:")
	hashAt := strings.LastIndexByte(value, '#')
	return codex && value != "" && !strings.Contains(value, ":agent:") &&
		(hashAt < 0 || len(value)-hashAt-1 != 2*sha256.Size)
}

// codexSubagentRequest reports Codex subagent signals. Without a Thread-Id such
// a request falls back to the root Session-Id, which names the root, not the child.
func codexSubagentRequest(headers http.Header) bool {
	var meta string
	for name, values := range headers {
		if len(values) == 0 {
			continue
		}
		value := strings.TrimSpace(values[0])
		switch strings.ToLower(name) {
		case "x-openai-subagent":
			if value != "" && !strings.EqualFold(value, "false") && value != "0" {
				return true
			}
		case "x-codex-parent-thread-id":
			if value != "" {
				return true
			}
		case "x-codex-turn-metadata":
			meta = value
		}
	}
	return meta != "" && (gjson.Get(meta, "subagent_kind").String() == "thread_spawn" || gjson.Get(meta, "parent_thread_id").String() != "")
}

// codexSessionHeaderMatches requires the id to come from a Codex header. A
// subagent's own id must come from Thread-Id.
func codexSessionHeaderMatches(headers http.Header, id string) bool {
	subagent := codexSubagentRequest(headers)
	for name, values := range headers {
		switch lower := strings.ToLower(name); lower {
		case "session-id", "session_id", "thread-id", "thread_id":
			if subagent && strings.HasPrefix(lower, "session") {
				continue
			}
			for _, value := range values {
				if "codex:"+session.NormalizeExplicitID(value) == id {
					return true
				}
			}
		}
	}
	return false
}

// recoverOtherModelOwner attributes state to the unique saved session owner.
// A same-key migration or an unrecorded turn on another account can make that
// attribution wrong for a request this path would otherwise refuse as unknown.
func (s *EarliestDeadlineSelector) recoverOtherModelOwner(ctx context.Context, provider, model string, opts cliproxyexecutor.Options, eligible []*Auth, floorOnly bool) (*Auth, error) {
	if provider != "codex" && provider != "mixed" {
		return nil, nil
	}
	floorOnly = floorOnly || !slices.ContainsFunc(eligible, func(a *Auth) bool { return a.Provider == "codex" })
	if floorOnly && (!s.codexCreditPolicyEnabled() || policyCreditRequestReplayable(ctx, opts)) {
		return nil, nil
	}
	caller := policyClientScope(opts)
	if caller == "" {
		return nil, nil
	}
	primary, parent := extractExplicitSessionIDs(opts.Headers, opts.OriginalRequest, opts.Metadata)
	if !recoverableCodexSession(primary) || !codexSessionHeaderMatches(opts.Headers, primary) {
		return nil, nil
	}
	if fork, _ := opts.Metadata[cliproxyexecutor.IsForkMetadataKey].(bool); !fork {
		parent = ""
	} else if parent != "" && !recoverableCodexSession(parent) {
		// An unverifiable parent could disagree with the child; keep base's refusal.
		return nil, nil
	}
	store := s.durableStore()
	if store == nil {
		return nil, nil
	}
	owner, history, err := store.LookupSessionHistory(caller, "codex", primary, parent)
	if errors.Is(err, accountpolicybindings.ErrConflict) {
		if floorOnly {
			return nil, nil
		}
		opts.Metadata["account_policy_binding_lookup"] = "session_conflict"
		return nil, &Error{Code: "account_policy_owner_conflict", Message: "saved conversation owners disagree; continuation cannot be routed safely", HTTPStatus: http.StatusConflict}
	}
	if err != nil || owner == (accountpolicybindings.Owner{}) {
		return nil, nil
	}
	opts.Metadata["account_policy_binding_lookup"] = "session_hit"

	notePolicyOwner(opts, owner.CredentialID)
	var auth *Auth
	for _, candidate := range eligible {
		if candidate.ID == owner.CredentialID {
			auth = candidate
			break
		}
	}
	available := auth != nil
	if !available {
		s.mu.Lock()
		resolve := s.bindingAuth
		s.mu.Unlock()
		if resolve != nil {
			auth, _ = resolve(owner.CredentialID)
		}
	}
	identity, valid := durableOwner(auth)
	snapshot, exists := s.policy.Snapshot(owner.CredentialID)
	if !valid || identity != owner || !exists || snapshot.Identity.CredentialID != owner.CredentialID || snapshot.Identity.Provider != "codex" || snapshot.Identity.AccountID != owner.AccountID || snapshot.Identity.WorkspaceID != owner.WorkspaceID {
		if floorOnly {
			return nil, nil
		}
		return nil, &Error{Code: "account_policy_owner_mismatch", Message: "saved conversation owner is unavailable or its credential/account/workspace identity changed", HTTPStatus: http.StatusConflict}
	}
	if errFloor := s.rejectOwnerCreditFloor(ctx, model, opts, owner.CredentialID, auth); errFloor != nil {
		return nil, errFloor
	}
	if floorOnly {
		return nil, nil
	}
	if available {
		if a := acquisitionOf(opts); a != nil && history.Mixed {
			a.visible = true
			a.opaque.restore(owner, history)
		}
		return auth, nil
	}
	if errTransport := s.ownerTransportCooldown(auth, canonicalModelKey(model)); errTransport != nil {
		return nil, errTransport
	}
	return nil, &Error{Code: "unsafe_affinity_unavailable", Message: "saved conversation owner is unavailable; account-specific continuation cannot move", HTTPStatus: http.StatusConflict}
}
