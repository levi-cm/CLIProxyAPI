package auth

import (
	"context"
	"net/http"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/accountpolicy"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// Lent accounts are also used by another person; accountpolicy.LentStatus says
// what the router may still use. New conversations need an account whose status
// has no reason against it. Running conversations go on until it is stopped.

const (
	lentKeptShareCode = "account_policy_kept_share"
	lentBusyCode      = "account_policy_lent_busy"

	// ClaudeWeekUnusedHeader is set by the router, never by Anthropic, on a usage
	// read that found no open weekly window: nothing is used until one starts.
	ClaudeWeekUnusedHeader = "X-Cliproxy-Claude-Week-Unused"
)

var (
	// A conversation that may move waits this long for a place on its account.
	lentMoveWait = 20 * time.Second
	// Work that has nowhere else to go waits this long before it fails.
	lentBusyWait = 5 * time.Minute
)

// SetActiveCount installs the number of requests running on an account now.
func (s *EarliestDeadlineSelector) SetActiveCount(count func(string) int) {
	s.mu.Lock()
	s.activeCount = count
	s.mu.Unlock()
}

// policySettings returns the settings with a profile prepared for the
// account's e-mail address applied.
func (s *EarliestDeadlineSelector) policySettings(a *Auth) accountpolicy.Settings {
	return withLentEmail(s.policy.Settings(), a)
}

func withLentEmail(settings accountpolicy.Settings, a *Auth) accountpolicy.Settings {
	if a == nil || len(settings.LentEmails) == 0 {
		return settings
	}
	return settings.WithLentEmail(a.ID, authMetadataString(a, "email"))
}

// evaluateAccount applies the account policy to one account. It completes the
// evidence of lent accounts with live request counts and Claude usage, which
// the policy snapshots do not have.
func (s *EarliestDeadlineSelector) evaluateAccount(a *Auth, snapshot accountpolicy.Snapshot, model string, settings accountpolicy.Settings, now time.Time) accountpolicy.Evaluation {
	if _, _, lent := settings.LentProfileOf(a.ID); !lent {
		s.mu.Lock()
		delete(s.lent, a.ID)
		s.mu.Unlock()
		return accountpolicy.Evaluate(snapshot, model, settings, now)
	}
	s.mu.Lock()
	count := s.activeCount
	s.mu.Unlock()
	snapshot.ActiveRequests = 0
	if count != nil {
		snapshot.ActiveRequests = count(a.ID)
	}
	evaluation := accountpolicy.Evaluate(snapshot, model, settings, now)
	if evaluation.Lent != nil && isClaudeAuth(a) {
		if status, ok := settings.LentStatus(s.lentClaudeSnapshot(a, snapshot.ActiveRequests, model, now), model, now); ok {
			evaluation.Lent = &status
			if status.Stopped {
				evaluation = accountpolicy.Evaluation{Known: true, Reason: status.Reason, Lent: &status}
			}
		}
	}
	limit := 0
	if evaluation.Lent != nil {
		limit = evaluation.Lent.MaxParallel
	}
	s.mu.Lock()
	if s.lent == nil {
		s.lent = make(map[string]int)
	}
	s.lent[a.ID] = limit
	s.mu.Unlock()
	return evaluation
}

// lentClaudeSnapshot renders the usage windows reported by Claude responses and
// the usage poller as policy buckets.
func (s *EarliestDeadlineSelector) lentClaudeSnapshot(a *Auth, active int, model string, now time.Time) accountpolicy.Snapshot {
	s.observeClaude(a)
	s.observeClaudeAuthLimits(a)
	snapshot := accountpolicy.Snapshot{Identity: accountpolicy.Identity{CredentialID: a.ID, Provider: "claude"}, ActiveRequests: active}
	const week, fiveHours = 7 * 24 * 60 * 60, 5 * 60 * 60
	s.mu.Lock()
	defer s.mu.Unlock()
	if state := s.claude[a.ID]; state != nil && !state.unused.After(state.observed) {
		snapshot.Buckets = append(snapshot.Buckets, accountpolicy.Bucket{Scope: "ordinary", DurationSeconds: week, UsedPercent: state.used, ResetAt: state.reset, ObservedAt: state.observed})
	} else if state != nil {
		// No weekly window is open: it starts, unused, with the next request.
		snapshot.Buckets = append(snapshot.Buckets, accountpolicy.Bucket{Scope: "ordinary", DurationSeconds: week, ResetAt: now.Add(claudeWeek), ObservedAt: state.unused})
	}
	limits := s.claudeLimits[a.ID]
	if limits == nil || a.RegistrationEpoch != 0 && limits.epoch != 0 && a.RegistrationEpoch != limits.epoch {
		return snapshot
	}
	if w, ok := limits.windows[claudeFiveHourWindow]; ok {
		snapshot.Buckets = append(snapshot.Buckets, accountpolicy.Bucket{Scope: "ordinary", DurationSeconds: fiveHours, UsedPercent: w.used, ResetAt: w.reset, ObservedAt: w.observed})
	}
	if w, ok := limits.windows[claudeFableWindow]; ok && claudeFableModel(model) {
		snapshot.Buckets = append(snapshot.Buckets, accountpolicy.Bucket{Scope: "fable", Model: model, DurationSeconds: week, UsedPercent: w.used, ResetAt: w.reset, ObservedAt: w.observed})
	}
	return snapshot
}

// observeClaudeWeekUnused records that the usage page showed no weekly window.
func (s *EarliestDeadlineSelector) observeClaudeWeekUnused(id string, at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.claude == nil {
		s.claude = make(map[string]*claudeWeeklyState)
	}
	state := s.claude[id]
	if state == nil {
		state = &claudeWeeklyState{}
		s.claude[id] = state
	}
	if at.After(state.unused) {
		state.unused = at
	}
}

// LentStatus reports what the router may use of an account now; false means an
// own account. It serves views and refusals, not the selection itself.
func (s *EarliestDeadlineSelector) LentStatus(a *Auth, model string) (accountpolicy.LentStatus, bool) {
	if s == nil || s.policy == nil || a == nil {
		return accountpolicy.LentStatus{}, false
	}
	settings := s.policySettings(a)
	if _, _, lent := settings.LentProfileOf(a.ID); !settings.Enabled || !lent {
		return accountpolicy.LentStatus{}, false
	}
	snapshot, ok := s.policy.Snapshot(a.ID)
	if !ok {
		snapshot.Identity = accountpolicy.Identity{CredentialID: a.ID, Provider: a.Provider}
	}
	s.mu.Lock()
	resolve := s.modelResolver
	s.mu.Unlock()
	quotaModel := canonicalModelKey(model)
	if resolve != nil && model != "" {
		quotaModel = resolve(a, model)
	}
	if e := s.evaluateAccount(a, snapshot, quotaModel, settings, s.now()); e.Lent != nil {
		return *e.Lent, true
	}
	return accountpolicy.LentStatus{}, false
}

// lentLimit returns the parallel limit seen by the last evaluation, and whether
// the account is lent, without reading the settings again.
func (s *EarliestDeadlineSelector) lentLimit(id string) (int, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	limit, lent := s.lent[id]
	return limit, lent
}

// openForNew drops the lent accounts that take no new conversation. An account
// that is only at its parallel limit is kept as the last choice, to wait for.
func openForNew(eligible []*Auth, evaluations map[string]accountpolicy.Evaluation, pinned string) []*Auth {
	open, busy := make([]*Auth, 0, len(eligible)), []*Auth(nil)
	for _, a := range eligible {
		lent := evaluations[a.ID].Lent
		switch {
		case lent == nil || lent.Reason == "" || a.ID == pinned:
			open = append(open, a)
		case lent.Reason == accountpolicy.LentReasonParallel:
			busy = append(busy, a)
		}
	}
	if len(open) == 0 {
		return busy
	}
	return open
}

// noAccountError explains why no account may take the request.
func (s *EarliestDeadlineSelector) noAccountError(model string, opts cliproxyexecutor.Options, auths []*Auth) error {
	if pinned := pinnedAuthIDFromMetadata(opts.Metadata); pinned != "" {
		if err := s.lentRefusal(pinned, nil, model); err != nil {
			return err
		}
	}
	message := "no account satisfies account policy"
	for _, a := range auths {
		if a == nil {
			continue
		}
		if _, lent := s.lentLimit(a.ID); !lent {
			continue
		}
		if status, _ := s.LentStatus(a, model); status.Reason != "" {
			message += "; a lent account is closed (" + status.Reason + ")"
			break
		}
	}
	return &Error{Code: "account_policy_unavailable", Message: message, HTTPStatus: http.StatusServiceUnavailable}
}

// lentRefusal returns the error for work bound to a lent account that may not
// be used any further, nil when the account is open to running conversations.
func (s *EarliestDeadlineSelector) lentRefusal(id string, a *Auth, model string) error {
	if a == nil {
		s.mu.Lock()
		resolve := s.bindingAuth
		s.mu.Unlock()
		if resolve != nil {
			a, _ = resolve(id)
		}
	}
	status, ok := s.LentStatus(a, model)
	if !ok || !status.Stopped {
		return nil
	}
	s.policy.RecordDecision(accountpolicy.Decision{CredentialID: id, Provider: a.Provider, Model: model, Reason: lentKeptShareCode, At: s.now()})
	message := "This conversation's account is shared with another person, and the share kept free for them is reached. Account-bound state cannot move, so start a new conversation with a plain-text handoff to continue on another account."
	if status.Reason == accountpolicy.LentReasonFiveHourFloor && status.FiveHourResetAt != nil {
		message = "This conversation's account is shared with another person, and the share of its 5-hour window kept free for them is reached. It opens again at " + status.FiveHourResetAt.UTC().Format("15:04 UTC") + ". To continue earlier, start a new conversation with a plain-text handoff."
	}
	return &Error{Code: lentKeptShareCode, Message: message, HTTPStatus: http.StatusConflict}
}

func lentBusyError() error {
	return &Error{Code: lentBusyCode, Message: "the lent account already serves as many conversations as its profile allows and no other account can take this one; try again when one has finished", HTTPStatus: http.StatusServiceUnavailable}
}

// reserve counts the request on its lent account before it starts. When the
// account is at its limit it returns a channel that closes when a request ends.
// Accounts without a limit are counted later, as ever.
func (s *EarliestDeadlineSelector) reserve(opts cliproxyexecutor.Options, id string) <-chan struct{} {
	limit, _ := s.lentLimit(id)
	lease, _ := opts.Metadata[policyRequestLeaseMetadataKey].(*policyRequestLease)
	if limit <= 0 || lease == nil {
		return nil
	}
	return lease.reserveSlot(id, limit)
}

// pickOpen selects an account for new work and reserves its place there. A
// non-nil channel means that only busy lent accounts are left.
func (r *deadlineRankingSelector) pickOpen(ctx context.Context, provider, model string, opts cliproxyexecutor.Options, auths []*Auth) (*Auth, <-chan struct{}, error) {
	for retried := false; ; retried = true {
		selected, err := r.rank(ctx, provider, model, opts, auths)
		if err != nil || selected == nil {
			return selected, nil, err
		}
		freed := r.owner.reserve(opts, selected.ID)
		if freed == nil {
			return selected, nil, nil
		}
		// Another request may have taken the last place since the ranking; the
		// next one sees that and prefers an account with room.
		if retried {
			return nil, freed, nil
		}
	}
}

// Pick starts new work. If only busy lent accounts are left it waits for one.
func (r *deadlineRankingSelector) Pick(ctx context.Context, provider, model string, opts cliproxyexecutor.Options, auths []*Auth) (*Auth, error) {
	var expired <-chan time.Time
	for {
		selected, freed, err := r.pickOpen(ctx, provider, model, opts, auths)
		if freed == nil {
			return selected, err
		}
		if expired == nil {
			timer := time.NewTimer(lentBusyWait)
			defer timer.Stop()
			expired = timer.C
		}
		select {
		case <-freed:
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-expired:
			return nil, lentBusyError()
		}
	}
}

// PickBound continues a conversation on its account.
func (r *deadlineRankingSelector) PickBound(ctx context.Context, provider, model string, opts cliproxyexecutor.Options, bound *Auth, auths []*Auth) (*Auth, error) {
	selected, err := r.pickBound(ctx, provider, model, opts, bound, auths)
	if err != nil || selected == nil {
		return selected, err
	}
	return r.keepPlace(ctx, provider, model, opts, selected, auths)
}

// keepPlace makes a conversation wait for a free place on its busy lent
// account. If its turn is self-contained it moves after a short wait.
func (r *deadlineRankingSelector) keepPlace(ctx context.Context, provider, model string, opts cliproxyexecutor.Options, owner *Auth, auths []*Auth) (*Auth, error) {
	s := r.owner
	freed := s.reserve(opts, owner.ID)
	if freed == nil {
		return owner, nil
	}
	move, expired := time.NewTimer(lentMoveWait), time.NewTimer(lentBusyWait)
	defer move.Stop()
	defer expired.Stop()
	for freed != nil {
		select {
		case <-freed:
			freed = s.reserve(opts, owner.ID)
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-move.C:
			if s.movable(ctx, provider, opts, owner.ID) {
				if target, busy, err := r.pickOpen(ctx, provider, model, opts, auths); err == nil && busy == nil && target != nil {
					return target, nil
				}
			}
		case <-expired.C:
			return nil, lentBusyError()
		}
	}
	// The other conversations may have used up the account meanwhile.
	if eligible, _, _ := s.evaluate(provider, model, []*Auth{owner}); len(eligible) == 0 {
		finishPolicyAttempt(opts)
		if err := r.PickUnavailable(ctx, provider, model, opts, owner.ID); err != nil {
			return nil, err
		}
		return r.Pick(ctx, provider, model, opts, auths)
	}
	return owner, nil
}

// subagentMayLeave reports whether a subagent that starts now can run on
// another account than its parent's. It is a new conversation, so a lent
// account that is closed for new work should not get it.
func (s *EarliestDeadlineSelector) subagentMayLeave(ctx context.Context, provider string, opts cliproxyexecutor.Options, parent string, parentAccount *Auth, e accountpolicy.Evaluation) bool {
	if e.Lent == nil || e.Lent.Reason == "" {
		return false
	}
	child, _ := opts.Metadata[cliproxyexecutor.CanonicalSessionIDMetadataKey].(string)
	if !isSubagentSession(child, parent) || !policyCreditRequestReplayable(ctx, opts) {
		return false
	}
	return !s.claudeCredential(provider, parentAccount.ID) || !claudeRequestAccountBound(opts.OriginalRequest)
}
