package auth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/accountpolicy"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/accountpolicybindings"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	cliproxysession "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
)

// AccountPolicySource supplies immutable observations; selection never polls providers.
type AccountPolicySource interface {
	Settings() accountpolicy.Settings
	Snapshot(string) (accountpolicy.Snapshot, bool)
	RecordDecision(accountpolicy.Decision)
}

type policyBinding struct {
	authID             string
	epoch              uint64
	account, workspace string
	seen               time.Time
}

// EarliestDeadlineSelector composes deadline ranking with the existing session
// resolver/cache. The optional clock should be shared with the observation service.
type EarliestDeadlineSelector struct {
	automatic        automaticSpreadingState
	policy           AccountPolicySource
	fallback         Selector
	fallbacks        map[string]Selector
	disabledFallback Selector
	affinity         *SessionAffinitySelector
	now              func() time.Time
	mu               sync.Mutex
	idle             func(string) bool
	modelResolver    func(*Auth, string) string
	bindings         map[string]policyBinding
	bindingStore     *accountpolicybindings.Store
	bindingAuth      func(string) (*Auth, bool)
	claude           map[string]*claudeWeeklyState
	claudeFocus      string
	claudeLimits     map[string]*claudeLimitState
	activeCount      func(string) int
	// lent holds the parallel limit of every lent account evaluated last.
	lent map[string]int
}

func NewEarliestDeadlineSelector(policy AccountPolicySource, fallback Selector, clocks ...func() time.Time) *EarliestDeadlineSelector {
	if fallback == nil {
		fallback = &RoundRobinSelector{}
	}
	s := &EarliestDeadlineSelector{policy: policy, fallback: fallback, now: time.Now, bindings: make(map[string]policyBinding)}
	s.fallbacks = map[string]Selector{"round-robin": &RoundRobinSelector{}, "fill-first": &FillFirstSelector{}, "weighted-round-robin": &WeightedRoundRobinSelector{}}
	switch fallback.(type) {
	case *RoundRobinSelector:
		s.fallbacks["round-robin"] = fallback
	case *FillFirstSelector:
		s.fallbacks["fill-first"] = fallback
	case *WeightedRoundRobinSelector:
		s.fallbacks["weighted-round-robin"] = fallback
	}
	if len(clocks) > 0 && clocks[0] != nil {
		s.now = clocks[0]
	}
	s.affinity = NewSessionAffinitySelector(&deadlineRankingSelector{owner: s})
	return s
}

// SetIdleCheck installs the host's real execution accounting. Without it, an
// established session cannot migrate because a completed boundary is unproven.
func (s *EarliestDeadlineSelector) SetIdleCheck(check func(string) bool) {
	s.mu.Lock()
	s.idle = check
	s.mu.Unlock()
}

// SetModelResolver keeps alias and reasoning-suffix quota checks aligned with
// the manager's actual provider model, without changing requested model output.
func (s *EarliestDeadlineSelector) SetModelResolver(resolve func(*Auth, string) string) {
	s.mu.Lock()
	s.modelResolver = resolve
	s.mu.Unlock()
}

// SetDisabledFallback preserves the host's configured affinity when the optional
// policy is switched off through management settings.
func (s *EarliestDeadlineSelector) SetDisabledFallback(fallback Selector) {
	s.mu.Lock()
	s.disabledFallback = fallback
	s.mu.Unlock()
}

// OwnsSelector transfers the configured fallback's lifetime when the host wraps
// an existing affinity selector, preserving its current bindings.
func (s *EarliestDeadlineSelector) OwnsSelector(selector Selector) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return isSameSelector(selector, s.disabledFallback) || isSameSelector(selector, s.fallback)
}
func (s *EarliestDeadlineSelector) SelectorWantsAcrossPriorities() bool { return true }
func (s *EarliestDeadlineSelector) Stop() {
	s.affinity.Stop()
	s.mu.Lock()
	fallback := s.disabledFallback
	s.mu.Unlock()
	if stop, ok := fallback.(StoppableSelector); ok {
		stop.Stop()
	}
}
func (s *EarliestDeadlineSelector) OnResult(result Result) {
	if s.policy == nil || !s.policy.Settings().Enabled {
		s.mu.Lock()
		fallback := s.disabledFallback
		s.mu.Unlock()
		if fallback == nil {
			fallback = s.fallback
		}
		if observer, ok := fallback.(interface{ OnResult(Result) }); ok {
			observer.OnResult(result)
		}
		return
	}
	// A failed account remains the thread's owner until a subsequent request
	// proves that failover can preserve its conversation state.
	if result.Success {
		s.persistDurableBinding(result)
		s.affinity.OnResult(result)
	}
}
func (s *EarliestDeadlineSelector) InvalidateAuth(id string) {
	s.affinity.InvalidateAuth(id)
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.claude, id)
	delete(s.claudeLimits, id)
	delete(s.lent, id)
	for key, b := range s.bindings {
		if b.authID == id {
			delete(s.bindings, key)
		}
	}
}

func (s *EarliestDeadlineSelector) ActiveBindings(id string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	count := 0
	for key, b := range s.bindings {
		if now.Sub(b.seen) > time.Hour {
			delete(s.bindings, key)
		} else if b.authID == id {
			count++
		}
	}
	return count
}

// A public lookup without client identity cannot disambiguate isolated bindings.
func (s *EarliestDeadlineSelector) LookupAffinity(_, _, _ string, _ ...func(string) bool) (string, string) {
	return "", "unsupported"
}

func policyClientScope(opts cliproxyexecutor.Options) string {
	caller, _ := opts.Metadata[cliproxyexecutor.CallerScopeMetadataKey].(string)
	if caller == "" {
		caller = opts.Headers.Get("Authorization")
	}
	if caller == "" {
		return ""
	}
	digest := sha256.Sum256([]byte(caller))
	return hex.EncodeToString(digest[:])
}

func policyAffinityNamespace(provider string, opts cliproxyexecutor.Options) string {
	scope := policyClientScope(opts)
	if scope == "" {
		return provider + "::unidentified-client"
	}
	return provider + "::client-" + scope
}

func policyBindingKey(provider, model string, opts cliproxyexecutor.Options) string {
	session := CanonicalSessionID(opts.Headers, opts.OriginalRequest, opts.Metadata)
	if session == "" {
		return ""
	}
	return policyAffinityNamespace(provider, opts) + "::" + session + "::" + canonicalModelKey(model)
}

func (s *EarliestDeadlineSelector) Pick(ctx context.Context, provider, model string, opts cliproxyexecutor.Options, auths []*Auth) (picked *Auth, pickErr error) {
	defer func() { logPolicyRejection(ctx, model, opts, pickErr) }()
	if s.policy == nil || !s.policy.Settings().Enabled {
		s.mu.Lock()
		fallback := s.disabledFallback
		s.mu.Unlock()
		if fallback == nil {
			fallback = s.fallback
		}
		return fallback.Pick(ctx, provider, model, opts, auths)
	}
	available, err := getSelectorAvailableAuthsAcrossPriorities(ctx, auths, provider, model, s.now())
	if err != nil {
		if floor := s.unavailableOwnerCreditFloor(ctx, provider, model, opts); floor != nil {
			return nil, floor
		}
		return nil, err
	}
	eligible, evaluations, _ := s.evaluate(provider, model, available)
	if len(eligible) == 0 {
		if floor := s.unavailableOwnerCreditFloor(ctx, provider, model, opts); floor != nil {
			return nil, floor
		}
		return nil, s.noAccountError(model, opts, available)
	}
	opts.EnsureMetadata()
	// Missing client identity cannot safely share persistent conversation state.
	if policyClientScope(opts) == "" {
		if policyRequestHasLocalState(opts) && pinnedAuthIDFromMetadata(opts.Metadata) == "" {
			return nil, &Error{Code: "account_policy_client_unknown", Message: "client identity is required for account-specific continuation", HTTPStatus: 409}
		}
		return (&deadlineRankingSelector{owner: s}).Pick(ctx, provider, model, opts, eligible)
	}
	if errRestore := s.restoreDurableBindings(ctx, provider, model, opts, eligible, evaluations); errRestore != nil {
		return nil, errRestore
	}
	selected, errPick := s.affinity.Pick(ctx, provider, model, opts, eligible)
	if errPick != nil || selected == nil {
		return selected, errPick
	}
	key := policyBindingKey(provider, model, opts)
	if key != "" {
		snapshot, _ := s.policy.Snapshot(selected.ID)
		s.mu.Lock()
		// Bounded by the session cache's capacity and TTL, without storing prompts.
		if len(s.bindings) >= defaultMaxSessionEntries {
			for staleKey, b := range s.bindings {
				if s.now().Sub(b.seen) > time.Hour {
					delete(s.bindings, staleKey)
				}
			}
		}
		if len(s.bindings) < defaultMaxSessionEntries {
			s.bindings[key] = policyBinding{authID: selected.ID, epoch: selected.RegistrationEpoch, account: snapshot.Identity.AccountID, workspace: snapshot.Identity.WorkspaceID, seen: s.now()}
		}
		s.mu.Unlock()
	}
	s.captureDurableBinding(provider, model, opts, selected)
	return selected, nil
}

func (s *EarliestDeadlineSelector) evaluate(provider, model string, auths []*Auth) ([]*Auth, map[string]accountpolicy.Evaluation, bool) {
	settings := s.policy.Settings()
	preferred := s.preferredAccount(provider)
	_, splitShares := s.routingSplit(provider)
	_, pressureMembers := s.routingPressure(provider)
	splitShares = append(splitShares, pressureMembers...)
	splitMembers := make(map[string]bool, len(splitShares))
	for _, share := range splitShares {
		splitMembers[share.CredentialID] = true
	}
	s.mu.Lock()
	resolve := s.modelResolver
	s.mu.Unlock()
	now := s.now()
	unknown := false
	eligible := make([]*Auth, 0, len(auths))
	if _, weighted := s.effectiveFallback().(*WeightedRoundRobinSelector); weighted {
		auths = positiveWeightAuths(auths)
	}
	evaluations := make(map[string]accountpolicy.Evaluation, len(auths))
	var limited []*Auth
	limitedEvaluations := make(map[string]accountpolicy.Evaluation)
	for _, a := range auths {
		if a == nil {
			continue
		}
		snapshot, ok := s.policy.Snapshot(a.ID)
		if !ok {
			snapshot.Identity = accountpolicy.Identity{CredentialID: a.ID, Provider: a.Provider}
		}
		if snapshot.Identity.CredentialID != a.ID || snapshot.Identity.Provider != a.Provider {
			continue
		}
		quotaModel := canonicalModelKey(model)
		if resolve != nil {
			quotaModel = resolve(a, model)
		}
		accountSettings := withLentEmail(settings, a)
		if a.ID == preferred || splitMembers[a.ID] {
			accounts := make(map[string]accountpolicy.AccountControl, len(accountSettings.Accounts)+1)
			for id, c := range accountSettings.Accounts {
				accounts[id] = c
			}
			c := accounts[a.ID]
			c.ReservePercent = 0
			// An override may use a lent account down to its floor.
			useMore := now.Add(time.Hour)
			c.UseMoreUntil = &useMore
			accounts[a.ID] = c
			accountSettings.Accounts = accounts
		}
		evaluation := s.evaluateAccount(a, snapshot, quotaModel, accountSettings, now)
		if !evaluation.Eligible {
			continue
		}
		if !evaluation.Known {
			evaluation.Deadline = lastKnownWeeklyDeadline(snapshot, quotaModel, now)
			if !evaluation.Deadline.IsZero() {
				evaluation.Reason = "last_known_weekly_reset"
			}
		}
		if isClaudeAuth(a) && evaluation.Deadline.IsZero() {
			if reset, ok := s.claudeDeadline(a, now); ok {
				evaluation.Deadline = reset
				evaluation.Reason = "claude_weekly_reset"
			}
		}
		if isClaudeAuth(a) {
			s.observeClaudeAuthLimits(a)
			if s.claudeLimitBlocked(a.ID, a.RegistrationEpoch, quotaModel, now) {
				if evaluation.Lent != nil {
					continue // upstream could bill the other person's extra usage
				}
				limited = append(limited, a)
				limitedEvaluations[a.ID] = evaluation
				continue
			}
		}
		eligible = append(eligible, a)
		evaluations[a.ID] = evaluation
		unknown = unknown || !evaluation.Known
	}
	// A full 5-hour or Fable window only steers traffic to an open account. When
	// every account is full, upstream decides and the reactive cooldown applies.
	if len(eligible) == 0 && len(limited) > 0 {
		for _, a := range limited {
			eligible = append(eligible, a)
			evaluations[a.ID] = limitedEvaluations[a.ID]
			unknown = unknown || !limitedEvaluations[a.ID].Known
		}
	}
	return eligible, evaluations, unknown
}

func (s *EarliestDeadlineSelector) effectiveFallback() Selector {
	name := s.policy.Settings().Fallback
	s.mu.Lock()
	defer s.mu.Unlock()
	if fallback := s.fallbacks[name]; fallback != nil {
		return fallback
	}
	return s.fallback
}

func (s *EarliestDeadlineSelector) decision(a *Auth, provider, model, reason string, e accountpolicy.Evaluation, fallback bool) {
	if a == nil {
		return
	}
	s.policy.RecordDecision(accountpolicy.Decision{CredentialID: a.ID, Provider: a.Provider, Model: model, Reason: reason, Deadline: e.Deadline, At: s.now(), Fallback: fallback})
}

type deadlineRankingSelector struct{ owner *EarliestDeadlineSelector }

func (r *deadlineRankingSelector) SelectorWantsAcrossPriorities() bool { return true }
func (r *deadlineRankingSelector) AffinityNamespace(provider string, opts cliproxyexecutor.Options) string {
	return policyAffinityNamespace(provider, opts)
}

// rank chooses the account for new work. See Pick for lent accounts at their limit.
func (r *deadlineRankingSelector) rank(ctx context.Context, provider, model string, opts cliproxyexecutor.Options, auths []*Auth) (*Auth, error) {
	s := r.owner
	eligible, evaluations, _ := s.evaluate(provider, model, auths)
	if len(eligible) == 0 {
		if floor := s.unavailableOwnerCreditFloor(ctx, provider, model, opts); floor != nil {
			return nil, floor
		}
		return nil, s.noAccountError(model, opts, auths)
	}
	localState := policyRequestHasLocalState(opts)
	pinned := pinnedAuthIDFromMetadata(opts.Metadata)
	if pinned != "" {
		for _, a := range eligible {
			if a.ID != pinned {
				continue
			}
			e := evaluations[a.ID]
			if err := s.rejectOwnerCredits(ctx, provider, model, opts, a, eligible, evaluations); err != nil {
				return nil, err
			}
			if localState || e.Credits {
				s.decision(a, provider, model, "explicit_continuation_owner", e, false)
				return a, nil
			}
			break
		}
		if _, ok := evaluations[pinned]; !ok {
			if err := s.rejectOwnerCreditFloor(ctx, model, opts, pinned, nil); err != nil {
				return nil, err
			}
		}
	}
	if localState {
		if pinned == "" {
			recovered, err := s.recoverOtherModelOwner(ctx, provider, model, opts, eligible, false)
			if err != nil {
				return nil, err
			}
			if recovered != nil {
				if errCredit := s.rejectOwnerCredits(ctx, provider, model, opts, recovered, eligible, evaluations); errCredit != nil {
					return nil, errCredit
				}
				s.decision(recovered, provider, model, "conversation_owner_other_model", evaluations[recovered.ID], false)
				return recovered, nil
			}
		}
		return nil, &Error{Code: "account_policy_owner_unknown", Message: "account-specific continuation requires an established binding or explicit account owner; if the original owner cannot be recovered, start a new conversation with a plain-text handoff", HTTPStatus: 409}
	}
	if eligible = openForNew(eligible, evaluations, pinned); len(eligible) == 0 {
		return nil, s.noAccountError(model, opts, auths)
	}
	rankedCandidates := policyRankingCandidates(eligible, evaluations)
	if preferred := s.preferredAccount(provider); preferred != "" {
		for _, a := range rankedCandidates {
			if a.ID == preferred {
				s.decision(a, provider, model, "temporary_override", evaluations[a.ID], false)
				return a, nil
			}
		}
	}
	if selected := s.pickSplit(provider, opts, rankedCandidates, evaluations); selected != nil {
		s.decision(selected, provider, model, "temporary_concurrent_pressure", evaluations[selected.ID], false)
		return selected, nil
	}
	if selected := s.pickPressure(provider, opts, rankedCandidates, evaluations); selected != nil {
		s.decision(selected, provider, model, "temporary_concurrent_pressure", evaluations[selected.ID], false)
		return selected, nil
	}
	if selected := s.pickAutomatic(provider, model, opts, rankedCandidates, evaluations); selected != nil {
		e := evaluations[selected.ID]
		reason := e.Reason
		for _, a := range rankedCandidates {
			if earlierPolicyAuth(a, selected, evaluations) {
				reason = "automatic_concurrent_pressure_forecast"
				break
			}
		}
		s.decision(selected, provider, model, reason, e, false)
		return selected, nil
	}
	// The second pass ranks without equal-renewal balancing, after balancing
	// found newer or inconsistent evidence for an account it compared. Both
	// passes start from the same candidates, before tier filtering.
	pool := eligible
	for balance := true; ; balance = false {
		// Automatic assessment may observe newer hard blocks or deadlines. Refresh
		// fallback evidence instead of selecting from the superseded evaluation.
		eligible, evaluations, _ = s.evaluate(provider, model, pool)
		if len(eligible) == 0 {
			if floor := s.unavailableOwnerCreditFloor(ctx, provider, model, opts); floor != nil {
				return nil, floor
			}
			return nil, s.noAccountError(model, opts, auths)
		}
		if eligible = openForNew(eligible, evaluations, pinned); len(eligible) == 0 {
			return nil, s.noAccountError(model, opts, auths)
		}
		eligible = policyRankingCandidates(eligible, evaluations)
		ranked := make([]*Auth, 0, len(eligible))
		claudeIncomplete := false
		for _, a := range eligible {
			if !evaluations[a.ID].Deadline.IsZero() {
				ranked = append(ranked, a)
			} else if isClaudeAuth(a) {
				claudeIncomplete = true
			}
		}
		// A Claude account is observed only after it serves a request, so ranking
		// before every account has been observed would starve the unobserved ones.
		if len(ranked) == 0 || claudeIncomplete {
			a, err := s.effectiveFallback().Pick(ctx, provider, model, opts, eligible)
			s.decision(a, provider, model, "missing_or_stale_evidence", accountpolicy.Evaluation{}, true)
			return a, err
		}
		best := ranked[0]
		for _, candidate := range ranked[1:] {
			if earlierPolicyAuth(candidate, best, evaluations) {
				best = candidate
			}
		}
		reason := evaluations[best.ID].Reason
		if balance {
			balanced, recheckFailed := s.balanceEqualRenewals(model, opts, best, ranked, evaluations)
			if recheckFailed {
				continue
			}
			if balanced != best {
				best, reason = balanced, "equal_renewal_balance"
			}
		}
		e := evaluations[best.ID]
		s.decision(best, provider, model, reason, e, !e.Known)
		return best, nil
	}
}

func (r *deadlineRankingSelector) PickUnavailable(ctx context.Context, provider, model string, opts cliproxyexecutor.Options, id string) error {
	s := r.owner
	if err := s.rejectOwnerCreditFloor(ctx, model, opts, id, nil); err != nil {
		return err
	}
	if s.movable(ctx, provider, opts, id) {
		return nil
	}
	if err := s.lentRefusal(id, nil, model); err != nil {
		return err
	}
	s.policy.RecordDecision(accountpolicy.Decision{CredentialID: id, Provider: provider, Model: model, Reason: "unsafe_affinity_unavailable", At: s.now()})
	return &Error{Code: "unsafe_affinity_unavailable", Message: "account-specific continuation cannot move to another account", HTTPStatus: 409}
}

// movable reports whether a conversation can leave its account.
func (s *EarliestDeadlineSelector) movable(ctx context.Context, provider string, opts cliproxyexecutor.Options, id string) bool {
	if !policyRequestReplayable(ctx, opts) {
		return false
	}
	// A replayable Claude turn carries its whole history and no account-local
	// state, so it may move while the old account still serves other requests.
	// Workspace-scoped state (files, containers, server tool results) exists only
	// on the owner, so such a turn keeps its 409. The provider is "mixed" for
	// multi-provider routing, so the owner's credential decides.
	if s.claudeCredential(provider, id) {
		return !claudeRequestAccountBound(opts.OriginalRequest)
	}
	s.mu.Lock()
	idle := s.idle
	s.mu.Unlock()
	return idle != nil && idle(id)
}

func (r *deadlineRankingSelector) pickBound(ctx context.Context, provider, model string, opts cliproxyexecutor.Options, bound *Auth, auths []*Auth) (*Auth, error) {
	s := r.owner
	eligible, evaluations, unknown := s.evaluate(provider, model, auths)
	e := evaluations[bound.ID]
	key := policyBindingKey(provider, model, opts)
	s.mu.Lock()
	binding, exists := s.bindings[key]
	idle := s.idle
	s.mu.Unlock()
	snapshot, _ := s.policy.Snapshot(bound.ID)
	if exists && (binding.authID != bound.ID || binding.epoch != bound.RegistrationEpoch || binding.account != snapshot.Identity.AccountID || binding.workspace != snapshot.Identity.WorkspaceID) {
		if err := r.PickUnavailable(ctx, provider, model, opts, bound.ID); err != nil {
			return nil, err
		}
		return r.Pick(ctx, provider, model, opts, auths)
	}
	if bound.Provider == "codex" && !e.Eligible {
		if err := s.rejectOwnerCreditFloor(ctx, model, opts, bound.ID, bound); err != nil {
			return nil, err
		}
	}
	target, err := s.ownerCreditTarget(ctx, provider, model, opts, bound, eligible, evaluations)
	if err != nil {
		return nil, err
	}
	if target != nil {
		s.decision(target, provider, model, "credit_migration_from_"+bound.ID, evaluations[target.ID], false)
		return target, nil
	}
	splitID, _ := s.routingSplit(provider)
	pressureID, _ := s.routingPressure(provider)
	if splitID != "" || pressureID != "" {
		s.decision(bound, provider, model, "retained_spreading_owner", e, false)
		return bound, nil
	}
	if isClaudeAuth(bound) {
		if target := s.claudeFocusTarget(s.now()); target != "" && target != bound.ID && claudeConversationPortable(ctx, model, opts) {
			for _, candidate := range auths {
				if te, eligible := evaluations[candidate.ID]; eligible && candidate.ID == target {
					s.decision(candidate, provider, model, "claude_focus_migration_from_"+bound.ID, te, false)
					return candidate, nil
				}
			}
		}
	}
	reason := "strict_affinity"
	if s.policy.Settings().Affinity == "deadline_at_boundary" {
		reason = "unsafe_or_unknown_continuation"
		parent, _ := opts.Metadata[cliproxyexecutor.ParentSessionIDMetadataKey].(string)
		if parent == "" && !unknown && policyRequestReplayable(ctx, opts) && idle != nil && idle(bound.ID) {
			rankedCandidates := policyRankingCandidates(eligible, evaluations)
			preferred := s.preferredAccount(provider)
			for _, candidate := range rankedCandidates {
				if e := evaluations[candidate.ID]; candidate.ID == preferred && e.Eligible && (e.Lent == nil || e.Lent.Reason == "") {
					s.decision(candidate, provider, model, "temporary_override_at_boundary", evaluations[candidate.ID], false)
					return candidate, nil
				}
			}
			var best *Auth
			for _, candidate := range rankedCandidates {
				ce := evaluations[candidate.ID]
				if ce.Lent == nil && ce.Eligible && !ce.Deadline.IsZero() && (best == nil || ce.Deadline.Before(evaluations[best.ID].Deadline)) {
					best = candidate
				}
			}
			if best != nil && best.ID != bound.ID && evaluations[best.ID].Deadline.Before(e.Deadline) {
				be := evaluations[best.ID]
				s.decision(best, provider, model, "deadline_migration_from_"+bound.ID, be, false)
				return best, nil
			}
			reason = "retained_affinity"
		}
	}
	s.decision(bound, provider, model, reason, e, false)
	return bound, nil
}

// PickParent verifies the parent's credential generation and logical ownership
// before inheritance. It deliberately does not apply deadline migration.
func (r *deadlineRankingSelector) PickParent(ctx context.Context, provider, model string, opts cliproxyexecutor.Options, parent string, bound *Auth, auths []*Auth) (*Auth, error) {
	s := r.owner
	key := policyAffinityNamespace(provider, opts) + "::" + cliproxysession.BoundSessionIdentity(parent) + "::" + canonicalModelKey(model)
	s.mu.Lock()
	binding, exists := s.bindings[key]
	s.mu.Unlock()
	snapshot, _ := s.policy.Snapshot(bound.ID)
	if !exists || binding.authID != bound.ID || binding.epoch != bound.RegistrationEpoch || binding.account != snapshot.Identity.AccountID || binding.workspace != snapshot.Identity.WorkspaceID {
		if err := r.PickUnavailable(ctx, provider, model, opts, bound.ID); err != nil {
			return nil, err
		}
		return r.Pick(ctx, provider, model, opts, auths)
	}
	eligible, evaluations, _ := s.evaluate(provider, model, auths)
	if bound.Provider == "codex" && !evaluations[bound.ID].Eligible {
		if err := s.rejectOwnerCreditFloor(ctx, model, opts, bound.ID, bound); err != nil {
			return nil, err
		}
	}
	if err := s.rejectOwnerCredits(ctx, provider, model, opts, bound, eligible, evaluations); err != nil {
		return nil, err
	}
	if s.subagentMayLeave(ctx, provider, opts, parent, bound, evaluations[bound.ID]) {
		if selected, busy, err := r.pickOpen(ctx, provider, model, opts, auths); err == nil && busy == nil && selected != nil {
			return selected, nil
		}
	}
	s.decision(bound, provider, model, "parent_affinity", evaluations[bound.ID], false)
	return r.keepPlace(ctx, provider, model, opts, bound, auths)
}

// Replayability is a positive check of self-contained input, plus explicit
// rejection of account-local lineage anywhere in the payload. No replay occurs here.
func policyRequestReplayable(ctx context.Context, opts cliproxyexecutor.Options) bool {
	if cliproxyexecutor.DownstreamWebsocket(ctx) {
		return false
	}
	if metadataContinuationCategory(opts) != "" {
		return false
	}
	for _, key := range []string{cliproxyexecutor.ExecutionSessionMetadataKey} {
		if v, ok := opts.Metadata[key]; ok && v != nil && v != "" {
			return false
		}
	}
	root, ok := validJSONText(opts.OriginalRequest)
	if !ok || requestContinuationCategory(root) != "" {
		return false
	}
	var fields [2]string
	jsonFields(root, []string{"input", "messages"}, fields[:])
	hasElement := func(array string) (found bool) {
		forEachJSONElement(array, func(string) bool { found = true; return false })
		return found
	}
	if input := fields[0]; input != "" {
		switch input[0] {
		case '"':
			return strings.TrimSpace(jsonString(input)) != ""
		case '[':
			return hasElement(input)
		}
	}
	return hasElement(fields[1])
}

func (s *EarliestDeadlineSelector) preferredAccount(provider string) string {
	if p, ok := s.policy.(interface{ PreferredAccount(string) string }); ok {
		return p.PreferredAccount(provider)
	}
	return ""
}
