package auth

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/accountpolicy"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/accountpolicybindings"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
)

const (
	maxPolicyWaiters = 16
)

// One budget spans all pre-output attempts. No deadline is installed on an
// upstream request, and the stream handoff ends acquisition permanently.
type policyAcquisition struct {
	ctx             context.Context
	moving, visible bool
	published       bool
	opaque          codexOpaqueHistory
	replayingHTTP   bool
	expected        *accountpolicybindings.Owner
	manager         *Manager
	selector        *EarliestDeadlineSelector
	model, owner    string
	deadline        time.Time
	backoff         time.Duration
}

func (m *Manager) codexWaitLimit() time.Duration {
	seconds := 0
	if cfg := m.runtimeConfigSnapshot(); cfg != nil {
		seconds = cfg.CodexPolicyWaitSeconds
	}
	if seconds == 0 {
		seconds = 240
	}
	return time.Duration(max(0, min(seconds, 270))) * time.Second
}

// CodexPolicyAcquisition reports whether response handlers must defer optional
// keepalives until credential acquisition has finished.
func (m *Manager) CodexPolicyAcquisition(providers []string) bool {
	if m == nil || len(providers) != 1 || providers[0] != "codex" || m.HomeEnabled() || m.hasPluginScheduler() {
		return false
	}
	s, ok := m.Selector().(*EarliestDeadlineSelector)
	return ok && s.policy != nil && s.policy.Settings().Enabled
}

func (m *Manager) codexAcquisition(ctx context.Context, providers []string, model string, opts *cliproxyexecutor.Options) *policyAcquisition {
	if !m.CodexPolicyAcquisition(providers) {
		return nil
	}
	s, ok := m.Selector().(*EarliestDeadlineSelector)
	if !ok {
		return nil
	}
	a := &policyAcquisition{ctx: ctx, manager: m, selector: s, model: model, owner: pinnedAuthIDFromMetadata(opts.Metadata), deadline: time.Now().Add(m.codexWaitLimit()), backoff: time.Second}
	opts.Metadata = cloneRequestMetadata(opts.Metadata)
	opts.EnsureMetadata()
	opts.PolicyAcquisition = a
	return a
}

func notePolicyOwner(opts cliproxyexecutor.Options, id string) {
	if a := acquisitionOf(opts); a != nil && pinnedAuthIDFromMetadata(opts.Metadata) == "" {
		a.owner = id
	}
}

type policyBlock struct {
	reason      string
	next        time.Time
	observe     bool
	operational bool
}

func (b policyBlock) failure(now time.Time) error {
	base := &Error{Code: "account_policy_unavailable", HTTPStatus: http.StatusServiceUnavailable, Message: "no account satisfies account policy (" + b.reason + ")"}
	// Codex honors the hint on each attempt. A bounded poll permits an
	// earlier refill or hold release without promising one at a fixed time.
	delay := 30 * time.Second
	if b.next.After(now) {
		delay = min(delay, max(5*time.Second, b.next.Sub(now)))
	}
	return &authUnavailableError{base: base, retryAfter: delay}
}

type policyCandidate struct {
	auth       *Auth
	model      string
	refreshing bool
}

// Snapshot the same route and credential constraints as selection before
// consulting the policy service, which may call back into the manager.
func (a *policyAcquisition) candidates(ctx context.Context, opts cliproxyexecutor.Options) ([]policyCandidate, <-chan struct{}) {
	m := a.manager
	eligibility := authSelectionEligibilityForRequest(ctx, opts)
	reg := registry.GetGlobalRegistry()
	pin := pinnedAuthIDFromMetadata(opts.Metadata)
	var out []policyCandidate
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, c := range m.auths {
		if c == nil || c.Provider != "codex" || executorKeyFromAuth(c) != "codex" || c.Disabled || c.Status == StatusDisabled ||
			(pin != "" && c.ID != pin) || !eligibility.allows(c) || !m.authSupportsRouteModel(reg, c, a.model) ||
			(cliproxyexecutor.RequiredUpstreamWebsocket(ctx) && !authWebsocketsEnabled(c)) {
			continue
		}
		job := m.refreshJobs[c.ID]
		refreshing := job != nil && job.registrationEpoch == c.RegistrationEpoch
		if refreshing && m.refreshChanged == nil {
			m.refreshChanged = make(chan struct{})
		}
		out = append(out, policyCandidate{c.Clone(), m.selectionModelForAuth(c, a.model), refreshing})
	}
	return out, m.refreshChanged
}

func (a *policyAcquisition) block(c policyCandidate, settings accountpolicy.Settings, now time.Time) policyBlock {
	s := a.selector
	snapshot, ok := s.policy.Snapshot(c.auth.ID)
	if !ok {
		snapshot.Identity = accountpolicy.Identity{Provider: "codex", CredentialID: c.auth.ID}
	}
	if snapshot.Identity.Provider != "codex" || snapshot.Identity.CredentialID != c.auth.ID || a.moving && !s.verifiedMoveTarget(c.auth) {
		return policyBlock{reason: "identity_mismatch"}
	}
	e := accountpolicy.Evaluate(snapshot, canonicalModelKey(c.model), settings, now)
	if !e.Eligible {
		switch e.Reason {
		case "account_hold", "different_forced_account", "account_reserve":
			return policyBlock{reason: e.Reason}
		}
		if snapshot.Status != "quota_blocked" && e.Reason != "quota_block" {
			return policyBlock{reason: e.Reason}
		}
		b := policyBlock{reason: "allowance_exhausted"}
		credit := accountpolicy.CreditState(snapshot, canonicalModelKey(c.model), settings, now)
		switch credit.State {
		case accountpolicy.CreditStateFloorReached:
			b.reason = "credit_floor"
		case accountpolicy.CreditStateUnknown:
			b.reason, b.observe = "credit_balance_unverified", true
		}
		b.next = accountpolicy.AllowanceRenewal(snapshot, canonicalModelKey(c.model), settings, now)
		b.observe = b.observe || accountpolicy.ResetPendingOrAvailable(snapshot, settings, now) || b.next.IsZero() && credit.State != accountpolicy.CreditStateFloorReached
		return b
	}
	blocked, reason, next := isAuthBlockedForModel(c.auth, c.model, now)
	if !blocked {
		return policyBlock{}
	}
	if c.refreshing {
		return policyBlock{reason: "credential_refresh", observe: true, operational: true}
	}
	if reason == blockReasonDisabled || !next.After(now) {
		return policyBlock{reason: "credential_unavailable"}
	}
	failure := c.auth.LastError
	if state := c.auth.ModelStates[canonicalModelKey(c.model)]; state != nil && c.auth.Quota.Reason != "credential_quota" {
		failure = state.LastError
	}
	b := policyBlock{reason: "credential_cooldown", next: next, operational: true}
	if reason == blockReasonCooldown {
		b.reason = "quota_cooldown"
		b.observe = accountpolicy.ResetPendingOrAvailable(snapshot, settings, now)
	} else if failure != nil && failure.HTTPStatus >= 500 && failure.HTTPStatus < 600 {
		b.reason = fmt.Sprintf("upstream_%d", failure.HTTPStatus)
	} else if isOwnerTemporaryFailure(failure) {
		b.reason = "upstream_transport"
	}
	return b
}

func (a *policyAcquisition) recover(ctx context.Context, req *cliproxyexecutor.Request, options *cliproxyexecutor.Options, err error) (bool, error) {
	if a == nil || isRequestStopError(err) || errorCodeFromError(err) == "account_policy_binding_state_unavailable" || a.manager.Selector() != a.selector || isCapacityError(err) || isCapacityFinal(err) || cliproxyexecutor.IsUpstreamWebsocketTurnError(err) {
		return false, nil
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	opts := *options
	code := errorCodeFromError(err)
	status := statusCodeFromError(err)
	temporary := status >= 500 && status < 600 || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || isTransientTransportResultError(resultErrorFromError(err))
	selection := code == "account_policy_unavailable" || code == "auth_not_found" || code == "auth_unavailable"
	ownerBlocked := ownershipRefusal(code)
	socketOwner, _ := ctx.Value(socketOwnerKey{}).(string)
	socketBlocked := socketOwner != "" && socketOwner == pinnedAuthIDFromMetadata(opts.Metadata) && selection
	if ownerBlocked && code != "unsafe_affinity_unavailable" && a.canMove(ctx, opts) {
		return a.move(ctx, req, options)
	}
	if pinnedAuthIDFromMetadata(opts.Metadata) != "" && !a.canMove(ctx, opts) {
		if ownerBlocked {
			// A hard pin never authorizes switching credentials.
			return false, policyBlock{reason: "pinned_" + code}.failure(a.selector.now())
		}
		if hasUpstreamExecutionAttempt(err) && a.selector.ownerCreditState(a.owner, nil, a.model) == accountpolicy.CreditStateFloorReached {
			// Let the existing retry round surface the newer credit decision.
			return false, nil
		}
	}
	if status == http.StatusTooManyRequests || !selection && !ownerBlocked && !temporary {
		return false, nil
	}
	var changes <-chan struct{}
	if source, ok := a.selector.policy.(interface{ RoutingChanges() <-chan struct{} }); ok {
		changes = source.RoutingChanges()
	}
	settings := a.selector.policy.Settings()
	if !settings.Enabled {
		return false, nil
	}
	candidates, refresh := a.candidates(ctx, opts)
	// When every credential is filtered out before affinity selection, the
	// selector may never see a saved owner. Recover it for a temporary wait
	// only, without modifying selection, bindings or caches.
	if !a.moving && a.owner == "" && policyClientScope(opts) != "" {
		primary, _ := extractExplicitSessionIDs(opts.Headers, opts.OriginalRequest, opts.Metadata)
		if store := a.selector.durableStore(); store != nil && primary != "" {
			key := accountpolicybindings.NewKey(policyClientScope(opts), "codex", session.BoundSessionIdentity(primary), canonicalModelKey(a.model))
			if owner, found, errLookup := store.Lookup(key); errLookup == nil && found {
				for _, candidate := range candidates {
					if id, ok := durableOwner(candidate.auth); ok && id == owner {
						a.owner = owner.CredentialID
						break
					}
				}
			}
		}
	}
	now := a.selector.now()
	var best policyBlock
	var ready bool
	targets := make(map[string]uint64)
	for _, c := range candidates {
		b := a.block(c, settings, now)
		if a.owner == c.auth.ID && b.operational {
			targets = map[string]uint64{c.auth.ID: c.auth.RegistrationEpoch}
			best = b
			ready = false
			break
		}
		if b.operational {
			targets[c.auth.ID] = c.auth.RegistrationEpoch
		}
		switch b.reason {
		case "allowance_exhausted", "credit_floor", "credit_balance_unverified", "quota_cooldown":
			targets[c.auth.ID] = c.auth.RegistrationEpoch
		}
		if b.reason == "" {
			ready = true
			continue
		}
		observe := best.observe || b.observe
		if best.reason == "" || best.reason == "different_forced_account" || !b.next.IsZero() && (best.next.IsZero() || b.next.Before(best.next)) {
			best = b
		}
		best.observe = observe
	}
	if socketBlocked && !best.operational && a.canMove(ctx, opts) {
		// Selection may have failed before consulting durable ownership
		// (a removed, expired or exhausted socket credential).
		return a.move(ctx, req, options)
	}
	if ready {
		if ownerBlocked {
			return a.move(ctx, req, options)
		}
		if selection && !hasUpstreamExecutionAttempt(err) {
			// A refill may have been published just before subscription.
			if code != "account_policy_unavailable" {
				return false, nil
			}
		}
		if !selection && !hasUpstreamExecutionAttempt(err) && code != "empty_stream" && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
			return false, nil
		}
		targets = nil // This is transport backoff, not queued demand for a reset.
		best = policyBlock{reason: "upstream_transport", next: now.Add(a.backoff)}
		if hint := retryAfterFromError(err); hint != nil && *hint > a.backoff {
			best.next = now.Add(*hint)
		}
		a.backoff = min(15*time.Second, 2*a.backoff)
		// Unrelated discovery publications must not defeat transport backoff.
		changes, refresh = nil, nil
	}
	if best.reason == "" {
		if settings.ForceAccount != "" {
			return false, policyBlock{reason: "forced_account_unavailable"}.failure(now)
		}
		if code == "account_policy_unavailable" {
			return false, policyBlock{reason: "no_matching_credential"}.failure(now)
		}
		return false, nil
	}
	remaining := time.Until(a.deadline)
	wait := best.next.Sub(now)
	if best.observe {
		if wait <= 0 || wait > 15*time.Second {
			wait = 15 * time.Second
		}
		wait = min(wait, remaining)
	}
	if wait <= 0 || wait > remaining {
		return false, best.failure(now)
	}
	m := a.manager
	if m.policyWaiters.Add(1) > maxPolicyWaiters {
		m.policyWaiters.Add(-1)
		best.reason = "waiter_limit, " + best.reason
		return false, best.failure(now)
	}
	defer m.policyWaiters.Add(-1)
	m.setRefillTargets(opts, targets)
	defer m.setRefillTargets(opts, nil)
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case <-changes:
	case <-refresh:
	case <-timer.C:
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	return true, nil
}
