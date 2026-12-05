package auth

import (
	"context"
	"net/http"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/accountpolicybindings"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
	log "github.com/sirupsen/logrus"
)

const durableBindingSelectionKey = "account_policy_durable_selection"
const durableBindingExpectedKey = "account_policy_durable_expected"
const durableBindingParentKey = "account_policy_durable_parent"

type durableSelection struct {
	key      accountpolicybindings.Key
	owner    accountpolicybindings.Owner
	expected *accountpolicybindings.Owner
	parent   *accountpolicybindings.ParentBinding
	epoch    uint64
}

type creditMigration struct {
	from, to                  string
	key, parentKey, sessionID string
	provider, model           string
	binding                   policyBinding
	lcp                       *session.MerklePrefixMatch
	create                    bool
}

// SetBindingAuthResolver supplies a fresh registered credential at completion.
// Process-local registration epochs guard late results; they are never persisted.
func (s *EarliestDeadlineSelector) SetBindingAuthResolver(resolve func(string) (*Auth, bool)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.bindingAuth = resolve
}

func (s *EarliestDeadlineSelector) durableStore() *accountpolicybindings.Store {
	settings := s.policy.Settings()
	if settings.StateDir == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.bindingStore == nil {
		s.bindingStore = accountpolicybindings.New(settings.StateDir)
	}
	return s.bindingStore
}

func durableOwner(a *Auth) (accountpolicybindings.Owner, bool) {
	id, err := PolicyAccountIdentity(a)
	if err != nil {
		return accountpolicybindings.Owner{}, false
	}
	return accountpolicybindings.Owner{CredentialID: id.CredentialID, AccountID: id.AccountID, WorkspaceID: id.WorkspaceID}, true
}

func (s *EarliestDeadlineSelector) restoreDurableBindings(ctx context.Context, provider, model string, opts cliproxyexecutor.Options, auths []*Auth) error {
	if (provider != "codex" && provider != "mixed") || policyClientScope(opts) == "" {
		return nil
	}
	s.durableMu.Lock()
	defer s.durableMu.Unlock()
	store := s.durableStore()
	opts.Metadata["account_policy_binding_lookup"] = "unavailable"
	if store == nil {
		return nil
	}
	primary, parent := extractExplicitSessionIDs(opts.Headers, opts.OriginalRequest, opts.Metadata)
	if primary == "" {
		return nil
	} // Never infer a lost owner from prompt similarity.
	primary = session.BoundSessionIdentity(primary)
	modelKey := canonicalModelKey(model)
	for _, id := range []string{primary, session.BoundSessionIdentity(parent)} {
		if id == "" {
			continue
		}
		// The manager's multi-provider route namespace is "mixed". Ownership
		// records describe the actual selected provider, never that route label.
		key := accountpolicybindings.NewKey(policyClientScope(opts), "codex", id, modelKey)
		owner, found, err := store.Lookup(key)
		opts.Metadata["account_policy_binding_lookup"] = "miss"
		if found {
			opts.Metadata["account_policy_binding_lookup"] = "hit"
		}
		if err != nil {
			opts.Metadata["account_policy_binding_lookup"] = "error"
		}
		if err != nil {
			return &Error{Code: "account_policy_binding_state_unavailable", Message: "conversation ownership state is unavailable; no account can be inferred", HTTPStatus: http.StatusServiceUnavailable}
		}
		if id == primary {
			var expected *accountpolicybindings.Owner
			if found {
				copy := owner
				expected = &copy
			}
			opts.Metadata[durableBindingExpectedKey] = expected
		}
		if !found {
			continue
		}
		var auth *Auth
		for _, candidate := range auths {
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
			return &Error{Code: "account_policy_owner_mismatch", Message: "saved conversation owner is unavailable or its credential/account/workspace identity changed", HTTPStatus: http.StatusConflict}
		}
		if pinned := pinnedAuthIDFromMetadata(opts.Metadata); id == primary && pinned != "" && pinned != owner.CredentialID {
			return &Error{Code: "account_policy_owner_mismatch", Message: "explicit account conflicts with the saved conversation owner", HTTPStatus: http.StatusConflict}
		}
		cacheKey := policyAffinityNamespace(provider, opts) + "::" + id + "::" + modelKey
		if !available {
			if errFloor := s.rejectOwnerCreditFloor(ctx, model, opts, owner.CredentialID, auth); errFloor != nil {
				return errFloor
			}
			s.mu.Lock()
			idle := s.idle
			s.mu.Unlock()
			if id == primary && parent == "" && policyRequestReplayable(ctx, opts) && idle != nil && idle(owner.CredentialID) {
				s.affinity.cache.CompareAndDelete(cacheKey, owner.CredentialID)
				return nil // Preserve existing migration of self-contained work only.
			}
			if errTransport := s.ownerTransportCooldown(auth, modelKey); errTransport != nil {
				return errTransport
			}
			return &Error{Code: "unsafe_affinity_unavailable", Message: "saved conversation owner is unavailable; account-specific continuation cannot move", HTTPStatus: http.StatusConflict}
		}
		cached, exists := s.affinity.cache.Get(cacheKey)
		if exists && cached != owner.CredentialID {
			return &Error{Code: "account_policy_owner_conflict", Message: "local and durable conversation owners conflict; continuation cannot be routed safely", HTTPStatus: http.StatusConflict}
		}
		if !exists {
			s.affinity.cache.Set(cacheKey, auth.ID)
			s.mu.Lock()
			s.bindings[cacheKey] = policyBinding{authID: auth.ID, epoch: auth.RegistrationEpoch, account: owner.AccountID, workspace: owner.WorkspaceID, seen: s.now()}
			s.mu.Unlock()
		}
		if id == primary {
			return nil // A known child owns its continuation independently of its parent.
		}
		opts.Metadata[durableBindingParentKey] = &accountpolicybindings.ParentBinding{Key: key, Owner: owner}
	}
	return nil
}

func (s *EarliestDeadlineSelector) captureDurableBinding(model string, opts cliproxyexecutor.Options, a *Auth) {
	if a.Provider != "codex" || policyClientScope(opts) == "" || s.durableStore() == nil {
		return
	}
	primary, _ := extractExplicitSessionIDs(opts.Headers, opts.OriginalRequest, opts.Metadata)
	owner, valid := durableOwner(a)
	if primary == "" || !valid {
		return
	}
	expected, _ := opts.Metadata[durableBindingExpectedKey].(*accountpolicybindings.Owner)
	selection := durableSelection{key: accountpolicybindings.NewKey(policyClientScope(opts), a.Provider, session.BoundSessionIdentity(primary), canonicalModelKey(model)), owner: owner, expected: expected, epoch: a.RegistrationEpoch}
	if migration, _ := opts.Metadata[creditMigrationKey].(*creditMigration); migration != nil && migration.parentKey != "" {
		selection.parent, _ = opts.Metadata[durableBindingParentKey].(*accountpolicybindings.ParentBinding)
	}
	opts.Metadata[durableBindingSelectionKey] = selection
}

func (s *EarliestDeadlineSelector) persistDurableBinding(result Result) bool {
	if !result.Success || result.SkipQuotaObservation || result.Provider != "codex" {
		return false
	}
	selection, found := result.Options.Metadata[durableBindingSelectionKey].(durableSelection)
	if !found || selection.owner.CredentialID != result.AuthID {
		return false
	}
	s.mu.Lock()
	resolve := s.bindingAuth
	s.mu.Unlock()
	if resolve == nil {
		return false
	}
	a, exists := resolve(result.AuthID)
	owner, valid := durableOwner(a)
	if !exists || !valid || owner != selection.owner || a.RegistrationEpoch != selection.epoch {
		return false
	}
	store := s.durableStore()
	if store == nil {
		return false
	}
	if err := store.PutWithParent(selection.key, selection.owner, selection.expected, selection.parent); err != nil {
		log.WithField("component", "account-policy-bindings").Error("conversation owner was not persisted; resume after restart may require recovery")
		return false
	}
	return true
}

// completeCreditMigration publishes only a successful attempt. Durable
// ownership is authoritative for both route namespaces.
func (s *EarliestDeadlineSelector) completeCreditMigration(result Result, migration *creditMigration) {
	if !result.Success || result.SkipQuotaObservation || result.AuthID != migration.to || result.Provider != "codex" {
		return
	}
	s.durableMu.Lock()
	defer s.durableMu.Unlock()
	opts := result.Options
	_, durable := opts.Metadata[durableBindingSelectionKey].(durableSelection)
	if durable {
		if !s.persistDurableBinding(result) {
			return
		}
	} else {
		if expected, _ := opts.Metadata[durableBindingExpectedKey].(*accountpolicybindings.Owner); expected != nil || opts.Metadata[durableBindingParentKey] != nil {
			return
		}
		s.mu.Lock()
		resolve := s.bindingAuth
		s.mu.Unlock()
		if resolve != nil {
			current, exists := resolve(migration.to)
			if !exists || current == nil || current.RegistrationEpoch != migration.binding.epoch {
				return
			}
		}
	}
	binding := migration.binding
	binding.seen = s.now()
	// In-memory mutations and their identity bookkeeping must agree before the
	// next bound selection checks the replacement credential.
	s.mu.Lock()
	defer s.mu.Unlock()
	if migration.lcp != nil {
		fingerprints, minPrefix := lcpFingerprintsFromMetadata(opts.Metadata)
		tail, _ := opts.Metadata[cliproxyexecutor.LCPTailFingerprintsMetadataKey].([]string)
		env, _ := opts.Metadata[cliproxyexecutor.LCPEnvironmentDigestMetadataKey].(string)
		namespace := lcpAffinityNamespace(migration.provider, migration.model, opts.Metadata)
		if s.affinity.matcher.RebindFingerprintsWithContext(namespace, fingerprints, tail, env, minPrefix, *migration.lcp, migration.to) {
			key := policyBindingKey(migration.provider, migration.model, opts)
			if old, exists := s.bindings[key]; key != "" && (!exists || old.authID == migration.from) && len(s.bindings) < defaultMaxSessionEntries {
				s.bindings[key] = binding
			}
		}
		return
	}
	if migration.key == "" {
		return
	}
	keys := s.affinity.cache.rebindCreditOwner(migration.key, migration.parentKey, migration.from, migration.to, migration.sessionID, migration.create)
	if len(keys) == 0 && !durable {
		return
	}
	for _, provider := range []string{"codex", "mixed"} {
		key := policyBindingKey(provider, migration.model, opts)
		if key != "" && key != migration.key {
			keys = append(keys, s.affinity.cache.rebindCreditOwner(key, "", migration.from, migration.to, migration.sessionID, false)...)
		}
	}
	for _, key := range keys {
		if _, exists := s.bindings[key]; exists || len(s.bindings) < defaultMaxSessionEntries {
			s.bindings[key] = binding
		}
	}
}
