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

// balanceEqualRenewals shares new Codex sessions while there is time to keep
// both accounts usable. The extra allowance at risk is at most the work that
// could be done between renewals, a small part of a week at a steady pace.
// The lead time restores earliest-first ordering to limit waste and preserve
// later allowance for failover. Bound sessions still follow affinity.
//
// Only the leading run of same-priority Codex accounts with plain weekly
// renewals participates. Measure the window from the first deadline for every
// member, never from the previous member. The first mismatch ends the group.
// If any member lacks fresh, consistent evidence, recheckFailed asks the caller
// to rank again without balancing in case a member has just been blocked.
func (s *EarliestDeadlineSelector) balanceEqualRenewals(model string, opts cliproxyexecutor.Options, best *Auth, ranked []*Auth, evaluations map[string]accountpolicy.Evaluation) (chosen *Auth, recheckFailed bool) {
	first := evaluations[best.ID]
	if best.Provider != "codex" || !plainWeeklyRenewal(first) {
		return best, false
	}
	renewal := s.policy.Settings().EqualRenewal
	now := s.now()
	if !renewal.Enabled || first.Deadline.Sub(now) <= time.Duration(renewal.LeadHours)*time.Hour {
		return best, false
	}
	ordered := append([]*Auth(nil), ranked...)
	sort.SliceStable(ordered, func(i, j int) bool { return earlierPolicyAuth(ordered[i], ordered[j], evaluations) })
	if len(ordered) == 0 || ordered[0] != best {
		return best, false
	}
	last := first.Deadline.Add(time.Duration(renewal.WindowHours) * time.Hour)
	var group []*Auth
	var used []float64
	least := math.Inf(1)
	for _, a := range ordered {
		e := evaluations[a.ID]
		if a.Provider != best.Provider || authPriority(a) != authPriority(best) || !plainWeeklyRenewal(e) || e.Deadline.After(last) {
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
	// Only accounts within slack of the least used share sessions by ID.
	var even []*Auth
	for i, a := range group {
		if used[i] <= least+renewal.SlackPoints {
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
// read from one snapshot that must still evaluate as a plain weekly renewal at
// deadline, with fresh usage and a fresh, complete saved-credit inventory (so
// no hidden expiring credit can make an earlier deadline). The ordinary weekly
// window must be the only weekly window that applies to the model: a
// model-specific weekly limit could be nearly used up while the ordinary
// window looks empty.
func (s *EarliestDeadlineSelector) equalRenewalUsed(a *Auth, model string, deadline, now time.Time) (float64, bool) {
	snapshot, ok := s.policy.Snapshot(a.ID)
	settings := s.policy.Settings()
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
	if current := accountpolicy.Evaluate(snapshot, quotaModel, settings, now); !plainWeeklyRenewal(current) || !current.Deadline.Equal(deadline) {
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
	return used, count == 1
}
