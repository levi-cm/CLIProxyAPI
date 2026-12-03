package auth

import (
	"crypto/sha256"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/accountpolicybindings"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
)

func recoverableCodexSession(id string) bool {
	value, codex := strings.CutPrefix(id, "codex:")
	hashAt := strings.LastIndexByte(value, '#')
	return codex && value != "" && !strings.Contains(value, ":agent:") &&
		(hashAt < 0 || len(value)-hashAt-1 != 2*sha256.Size)
}

func codexSessionHeaderMatches(headers http.Header, id string) bool {
	for name, values := range headers {
		switch strings.ToLower(name) {
		case "session-id", "session_id", "thread-id", "thread_id":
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
func (s *EarliestDeadlineSelector) recoverOtherModelOwner(provider, model string, opts cliproxyexecutor.Options, eligible []*Auth) (*Auth, error) {
	if provider != "codex" && provider != "mixed" {
		return nil, nil
	}
	if !slices.ContainsFunc(eligible, func(a *Auth) bool { return a.Provider == "codex" }) {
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
	if fork, _ := opts.Metadata[cliproxyexecutor.IsForkMetadataKey].(bool); !fork || !recoverableCodexSession(parent) {
		parent = ""
	}
	store := s.durableStore()
	if store == nil {
		return nil, nil
	}
	owner, err := store.LookupSessionOwner(caller, "codex", primary, parent)
	if errors.Is(err, accountpolicybindings.ErrConflict) {
		opts.Metadata["account_policy_binding_lookup"] = "session_conflict"
		return nil, &Error{Code: "account_policy_owner_conflict", Message: "saved conversation owners disagree; continuation cannot be routed safely", HTTPStatus: http.StatusConflict}
	}
	if err != nil || owner == (accountpolicybindings.Owner{}) {
		return nil, nil
	}
	opts.Metadata["account_policy_binding_lookup"] = "session_hit"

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
		return nil, &Error{Code: "account_policy_owner_mismatch", Message: "saved conversation owner is unavailable or its credential/account/workspace identity changed", HTTPStatus: http.StatusConflict}
	}
	if available {
		return auth, nil
	}
	if errTransport := s.ownerTransportCooldown(auth, canonicalModelKey(model)); errTransport != nil {
		return nil, errTransport
	}
	return nil, &Error{Code: "unsafe_affinity_unavailable", Message: "saved conversation owner is unavailable; account-specific continuation cannot move", HTTPStatus: http.StatusConflict}
}
