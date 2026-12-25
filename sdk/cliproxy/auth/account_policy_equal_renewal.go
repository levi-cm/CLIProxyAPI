package auth

import (
	"hash/fnv"
	"math"
	"sort"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/accountpolicy"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	cliproxysession "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
)

// Equal renewals (owner decision, 2026-12-11): accounts whose plain weekly
// allowance renews within equalRenewalWindow count as one deadline. Their
// unused allowance is lost at about the same time, so new sessions are spread
// across them instead of draining the earliest first; bound sessions keep
// their owner under the affinity setting. This is part of the deadline order,
// not the forecast-based automatic spreading that
// automatic-spreading-enabled controls.
const equalRenewalWindow = time.Hour

// equalRenewalApproach restores earliest-first ordering this long before the
// first renewal, so the account that renews first is used up first at the end.
const equalRenewalApproach = 2 * time.Hour

// equalRenewalSlack is how close (percentage points of weekly use) accounts
// must be to share new sessions by session ID; a wider gap sends new sessions
// to the account with the most allowance left until they even out.
const equalRenewalSlack = 2.0

// sameRenewal reports whether two deadlines are within equalRenewalWindow.
func sameRenewal(first, deadline time.Time) bool {
	return !first.IsZero() && !deadline.IsZero() && deadline.Sub(first) <= equalRenewalWindow && first.Sub(deadline) <= equalRenewalWindow
}

// balanceEqualRenewals returns the account a new session should use instead of
// best, the earliest-deadline choice. The group is the leading run of accounts
// in deadline order that share best's provider and priority and whose plain
// weekly allowance renews within equalRenewalWindow of best's; the first
// account outside it ends the group, so no other deadline is skipped. Every
// member must have consistent, fresh evidence (see equalRenewalUsed); if one
// does not, recheckFailed asks the caller to rank again from fresh evidence
// without balancing, since a member may have just been blocked. Members within
// equalRenewalSlack of the least used one share new sessions by session ID;
// without a session ID the least used one wins.
func (s *EarliestDeadlineSelector) balanceEqualRenewals(model string, opts cliproxyexecutor.Options, best *Auth, ranked []*Auth, evaluations map[string]accountpolicy.Evaluation) (chosen *Auth, recheckFailed bool) {
	first := evaluations[best.ID]
	now := s.now()
	if !plainWeeklyRenewal(first) || first.Deadline.Sub(now) <= equalRenewalApproach {
		return best, false
	}
	ordered := append([]*Auth(nil), ranked...)
	sort.SliceStable(ordered, func(i, j int) bool { return earlierPolicyAuth(ordered[i], ordered[j], evaluations) })
	if len(ordered) == 0 || ordered[0] != best {
		return best, false
	}
	var group []*Auth
	var used []float64
	least := math.Inf(1)
	for _, a := range ordered {
		e := evaluations[a.ID]
		if a.Provider != best.Provider || authPriority(a) != authPriority(best) || !plainWeeklyRenewal(e) || !sameRenewal(first.Deadline, e.Deadline) {
			break
		}
		u, ok := s.equalRenewalUsed(a, model, e.Deadline, now)
		if !ok {
			return best, true
		}
		group, used = append(group, a), append(used, u)
		least = math.Min(least, u)
	}
	if len(group) < 2 {
		return best, false
	}
	var even []*Auth
	for i, a := range group {
		if used[i] <= least+equalRenewalSlack {
			even = append(even, a)
		}
	}
	if session := newSessionID(opts); session != "" && len(even) > 1 {
		h := fnv.New32a()
		_, _ = h.Write([]byte(session))
		return even[h.Sum32()%uint32(len(even))], false
	}
	for i, a := range group {
		if used[i] == least {
			return a, false
		}
	}
	return best, false
}

func newSessionID(opts cliproxyexecutor.Options) string {
	info, ok := cliproxysession.ExtractSessionInfo(opts.Headers, opts.OriginalRequest, opts.Metadata)
	if !ok {
		return ""
	}
	return info.CallerScope + "\x00" + info.SessionID
}

func plainWeeklyRenewal(e accountpolicy.Evaluation) bool {
	return e.Eligible && e.Known && !e.Credits && e.Reason == "normal_weekly_reset" && !e.Deadline.IsZero()
}

// equalRenewalUsed is the account's used ordinary weekly allowance (percent),
// plus the share kept free on a lent account,
// read from one snapshot that must still evaluate as a plain weekly renewal at
// deadline, with fresh usage and a fresh, complete saved-credit inventory (so
// no hidden expiring credit can make an earlier deadline). The ordinary weekly
// window must be the only weekly window that applies to the model: a
// model-specific weekly limit could be nearly used up while the ordinary
// window looks empty.
func (s *EarliestDeadlineSelector) equalRenewalUsed(a *Auth, model string, deadline, now time.Time) (float64, bool) {
	snapshot, ok := s.policy.Snapshot(a.ID)
	settings := s.policySettings(a)
	freshFor := time.Duration(settings.FreshnessSeconds) * time.Second
	fresh := func(at time.Time) bool { return !at.IsZero() && !at.After(now) && now.Sub(at) <= freshFor }
	if !ok || snapshot.Identity.CredentialID != a.ID || snapshot.Identity.Provider != a.Provider || !snapshot.InventoryComplete || !fresh(snapshot.ObservedAt) || !fresh(snapshot.InventoryObservedAt) || snapshot.LastError != "" {
		return 0, false
	}
	quotaModel := canonicalModelKey(model)
	s.mu.Lock()
	resolve := s.modelResolver
	s.mu.Unlock()
	if resolve != nil {
		quotaModel = resolve(a, model)
	}
	current := accountpolicy.Evaluate(snapshot, quotaModel, settings, now)
	if !plainWeeklyRenewal(current) || !current.Deadline.Equal(deadline) {
		return 0, false
	}
	used, count := 0.0, 0
	for _, b := range snapshot.Buckets {
		// Same applicability rule as accountpolicy.Evaluate.
		applicable := (b.Scope == "ordinary" || b.Scope == "" || b.Model != "" && b.Scope != "code_review") && (b.Model == "" || b.Model == quotaModel)
		if !applicable || b.DurationSeconds != 604800 {
			continue
		}
		if (b.Scope != "ordinary" && b.Scope != "") || !fresh(b.ObservedAt) || !b.ResetAt.Equal(deadline) || math.IsNaN(b.UsedPercent) || math.IsInf(b.UsedPercent, 0) || b.UsedPercent < 0 || b.UsedPercent >= 100 {
			return 0, false
		}
		used = b.UsedPercent
		count++
	}
	if current.Lent != nil {
		used += current.Lent.KeptPercent // compare what the router may still use
	}
	return used, count == 1
}
