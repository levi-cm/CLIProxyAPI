package auth

import (
	"net/http"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/accountpolicy"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// noEligibleAccountError is the refusal when policy finds no eligible account.
// If every candidate is out of allowance until a known time (fresh evidence),
// clients learn when and get that time as Retry-After (for a conversation
// without a verified owner, the earliest candidate renewal is only a lower
// bound), instead of retrying a
// refusal that cannot change for hours. A conversation pinned to its account
// gets that account's own time and is told it can continue in a new
// conversation on any account with allowance. The code and status stay
// account_policy_unavailable / 503 (callers match on the code); any other
// cause keeps the generic message.
func (s *EarliestDeadlineSelector) noEligibleAccountError(provider, model string, opts cliproxyexecutor.Options, auths []*Auth) error {
	generic := &Error{Code: "account_policy_unavailable", Message: "no account satisfies account policy", HTTPStatus: http.StatusServiceUnavailable}
	now := s.now()
	candidates, settingsFor := s.policyCandidates(provider, auths)
	renewals := make(map[string]time.Time, len(candidates))
	var earliest time.Time
	for _, a := range candidates {
		if a == nil {
			continue
		}
		renewal, ok := s.allowanceRenewal(a, model, settingsFor(a), now)
		if !ok {
			return generic
		}
		renewals[a.ID] = renewal
		if earliest.IsZero() || renewal.Before(earliest) {
			earliest = renewal
		}
	}
	if earliest.IsZero() {
		return generic
	}
	until := earliest
	message := "no account has allowance left until " + utcSecond(until) + "; retry after then"
	if policyRequestHasLocalState(opts) {
		if owner, pinned := renewals[pinnedAuthIDFromMetadata(opts.Metadata)]; pinned {
			until = owner
			message = "this conversation's account has no allowance left until " + utcSecond(until) + " and its saved state cannot move to another account; retry after then, or start a new conversation with a plain-text handoff of the context to continue on any account that has allowance"
		} else {
			message = "no account that can serve this conversation has allowance left; the earliest renewal among them is " + utcSecond(until) + ", but this conversation's own account may renew later; retry after then, or start a new conversation with a plain-text handoff of the context to continue on any account that has allowance"
		}
	}
	return NewAllowanceExhaustedError(message, until.Sub(now))
}

// NewAllowanceExhaustedError is the account_policy_unavailable refusal (503)
// for accounts out of allowance, carrying retryAfter as its Retry-After; see
// IsAllowanceExhaustedError.
func NewAllowanceExhaustedError(message string, retryAfter time.Duration) error {
	return &authUnavailableError{
		base:               &Error{Code: "account_policy_unavailable", Message: message, HTTPStatus: http.StatusServiceUnavailable},
		retryAfter:         retryAfter,
		allowanceExhausted: true,
	}
}

func utcSecond(t time.Time) string { return t.UTC().Format("2006-01-02 15:04:05 UTC") }

// allowanceRenewal is when an account that policy refuses because its
// allowance is used up can serve again; it only explains the refusal and never
// changes selection. Exhaustion is either policy's own quota_block or the
// provider-reported quota_blocked status (Codex marks the whole account
// ineligible). The time comes only from window-specific evidence: the latest
// renewal among applicable windows at 100% usage. The Allowed flag is not used,
// since Codex copies one aggregate flag onto every window and it cannot tell a
// full five-hour window from a full week. It needs fresh evidence (a fresh,
// error-free snapshot and fresh used-up windows), since policy keeps a known
// block on stale evidence but a published deadline must be current. It reports
// false for any other reason, or when no used-up window explains the refusal.
func (s *EarliestDeadlineSelector) allowanceRenewal(a *Auth, model string, settings accountpolicy.Settings, now time.Time) (time.Time, bool) {
	snapshot, ok := s.policy.Snapshot(a.ID)
	freshFor := time.Duration(settings.FreshnessSeconds) * time.Second
	fresh := func(at time.Time) bool { return !at.IsZero() && !at.After(now) && now.Sub(at) <= freshFor }
	if !ok || snapshot.Identity.CredentialID != a.ID || snapshot.Identity.Provider != a.Provider || !fresh(snapshot.ObservedAt) || snapshot.LastError != "" {
		return time.Time{}, false
	}
	quotaModel := canonicalModelKey(model)
	s.mu.Lock()
	resolve := s.modelResolver
	s.mu.Unlock()
	if resolve != nil {
		quotaModel = resolve(a, model)
	}
	e := accountpolicy.Evaluate(snapshot, quotaModel, settings, now)
	providerBlocked := snapshot.Status == "quota_blocked" && !snapshot.Eligible && (e.Reason == "authentication_or_account_unavailable" || e.Reason == "account_ineligible")
	if e.Eligible || (e.Reason != "quota_block" && !providerBlocked) {
		return time.Time{}, false
	}
	// A provider limit whose aggregate Allowed flag is false must show which of
	// its windows is full; a denial no full window explains has no known
	// renewal and keeps the generic refusal. Windows are grouped by the limit ID
	// discovery assigns (Bucket.Limit): distinct limits can share scope, model
	// and even name, and the entry's position keeps them apart. A window without
	// an ID is ambiguous and keeps the generic refusal too.
	denied := map[string]bool{}
	full := map[string]bool{}
	var renewal time.Time
	for _, b := range snapshot.Buckets {
		// Same applicability rule as accountpolicy.Evaluate.
		applicable := (b.Scope == "ordinary" || b.Scope == "" || b.Model != "" && b.Scope != "code_review") && (b.Model == "" || b.Model == quotaModel)
		if !applicable {
			continue
		}
		if b.Limit == "" {
			return time.Time{}, false
		}
		group := b.Limit
		if b.Allowed != nil && !*b.Allowed {
			denied[group] = true
		}
		if b.UsedPercent < 100 {
			continue
		}
		if !fresh(b.ObservedAt) || !b.ResetAt.After(now) {
			return time.Time{}, false
		}
		full[group] = true
		if b.ResetAt.After(renewal) {
			renewal = b.ResetAt
		}
	}
	for group := range denied {
		if !full[group] {
			return time.Time{}, false
		}
	}
	return renewal, !renewal.IsZero()
}
