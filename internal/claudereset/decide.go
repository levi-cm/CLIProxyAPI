// Package claudereset decides when to spend Claude subscription reset grants.
//
// A grant only adds value when it lets the fleet serve demand that it could not
// serve otherwise. Allowance that renews unused is lost, and a grant spent early
// only moves consumption from that allowance to the restored one. So a grant is
// spent when the whole fleet is (nearly) out of the allowance it restores and a
// matching request arrived recently. It goes to the exhausted account where
// spending now gains the most over keeping the grant: the refill must be usable
// before the account renews (about two days at the pace a 5-hour window
// allows), and the grant kept would give the least later. An expiring grant
// waits for its last minutes, so the allowance still open is used first, and
// is then spent whatever the account's local state, so no grant the provider
// still accepts expires unused. It goes earlier only when its account is used
// up and renews soon after the grant ends, so a refill at the last call would
// be short; spending sooner otherwise only moves load off accounts whose own
// expiring grants then clear less. A weekly grant that ends before its used-up
// account renews is also spent at once when the whole fleet is out of weekly
// allowance: it would clear the same window at its last call, so spending it
// now loses nothing and gives more time to use the refill.
package claudereset

import (
	"fmt"
	"math"
	"sort"
	"time"
)

// Window names used in a grant's clears list.
const (
	WindowWeekly = "seven_day"
	WindowFable  = "seven_day_overage_included"
)

// Class groups grants by the allowance they restore.
type Class string

const (
	// ClassWeekly clears the account-wide weekly window (and possibly Fable).
	ClassWeekly Class = "weekly"
	// ClassFable clears only the Fable-scoped weekly window.
	ClassFable Class = "fable"
	// ClassUnsupported grants are never spent automatically.
	ClassUnsupported Class = "unsupported"
)

// Triggers recorded on operations.
const (
	TriggerWeeklyNeed = "weekly_need"
	TriggerFableNeed  = "fable_need"
	TriggerExpiry     = "expiry"
	TriggerLastCall   = "last_call"
	// TriggerExhausted spends a grant lost otherwise while the fleet is out.
	TriggerExhausted = "exhausted"
	// TriggerManual is a claim an operator requested for one grant.
	TriggerManual = "manual"
)

// Tuning. Usage is measured in percentage points of one account's window, so
// 100 points is one account's full weekly allowance.
const (
	// HeadroomThreshold is the open fleet allowance below which a need
	// trigger spends a grant. Spending on an exhausted account just before
	// the last open allowance runs out loses nothing: routing uses the
	// allowance that renews first, and the restored account renews last.
	HeadroomThreshold = 5.0
	// TargetMinUsed is the usage a target window must reach to be cleared.
	TargetMinUsed = 95.0
	// ExhaustedMinUsed is the usage at which a window counts as out of
	// allowance (0% left after rounding) for the exhausted trigger.
	ExhaustedMinUsed = 99.5
	// ImminentReset treats a window that renews this soon as already open, so
	// the fleet waits for the renewal instead of spending a grant.
	ImminentReset = 30 * time.Minute
	// DemandWindow is how recent a quota refusal must be.
	DemandWindow = 15 * time.Minute
	// ExpiryGuard raises the inventory refresh rate before a grant expires.
	ExpiryGuard = 24 * time.Hour
	// LastCall is the final stretch before a grant's end in which it is spent
	// unconditionally: only the provider's own conditions are checked, so local
	// health, holds, usage, 5-hour limits and earlier failures never let it
	// expire unused. Claims are retried each minute until ExpiryCutoff.
	LastCall = 20 * time.Minute
	// ExpiryCutoff stops claims this close to a grant's end.
	ExpiryCutoff = 2 * time.Minute
	// NeedMinRefill is the least time a need target's window must have left
	// before it renews, unless its grant ends first. A refill that renews
	// sooner is mostly lost, while the same grant restores a whole window
	// after the renewal.
	NeedMinRefill = 12 * time.Hour
	// RefillTime is about how long one account needs to use a fully restored
	// window at the pace its 5-hour window allows (a 5-hour window serves
	// roughly a tenth of a week). Restored allowance that renews sooner is
	// partly lost.
	RefillTime = 48 * time.Hour
	// EarlyGain is how much more of a refill spending a grant now must give
	// than keeping it for its last call, before a grant whose window is used up
	// and renews only after the grant ends is spent without fleet need: kept,
	// its refill would last under about 14 hours. A higher bar keeps the grant
	// when its last-call refill is still useful, because spending early moves
	// load off accounts whose own expiring grants then clear less.
	EarlyGain = 0.7
	// NeedSettle separates need-triggered claims, so the next decision sees the
	// restored allowance.
	NeedSettle = 10 * time.Minute
	// AccountSettle separates claims on one account. A claim also needs an
	// inventory read taken after the previous claim on that account.
	AccountSettle = 10 * time.Minute
	// MaxNeedClaimsPerDay bounds need-triggered claims as a safety net.
	MaxNeedClaimsPerDay = 3
	// StatusFreshFor is the maximum age of usage evidence used to spend.
	StatusFreshFor = 15 * time.Minute
)

// Window is one usage window. Used is a percentage (0-100).
type Window struct {
	Known      bool      `json:"known"`
	Used       float64   `json:"used"`
	ResetAt    time.Time `json:"reset_at,omitzero"`
	ObservedAt time.Time `json:"observed_at,omitzero"`
}

func (w Window) fresh(now time.Time) bool {
	return w.Known && !w.ObservedAt.IsZero() && !w.ObservedAt.After(now.Add(time.Minute)) && now.Sub(w.ObservedAt) <= StatusFreshFor
}

// Current reports fresh evidence from the window that is running now: not
// renewed since it was observed.
func (w Window) Current(now time.Time) bool {
	return w.fresh(now) && (w.ResetAt.IsZero() || w.ResetAt.After(now))
}

func (w Window) renewsSoon(now time.Time) bool {
	return !w.ResetAt.IsZero() && w.ResetAt.Sub(now) <= ImminentReset
}

// open is the window's unused allowance; renewing windows count as open.
func (w Window) open(now time.Time) float64 {
	if w.renewsSoon(now) {
		return 100
	}
	return w.left()
}

// left is the window's unused allowance right now.
func (w Window) left() float64 {
	return math.Max(0, math.Min(100, 100-w.Used))
}

// Grant is one reset grant as reported by the provider.
type Grant struct {
	ID          string    `json:"id"`
	Label       string    `json:"label"`
	Class       Class     `json:"class"`
	ClearsWeek  bool      `json:"clears_weekly"`
	ClearsFable bool      `json:"clears_fable"`
	ResetsTotal int       `json:"resets_total"`
	ResetsLeft  int       `json:"resets_left"`
	StartsAt    time.Time `json:"starts_at,omitzero"`
	EndsAt      time.Time `json:"ends_at,omitzero"`
	Paused      bool      `json:"paused"`
	UsableNow   bool      `json:"usable_now"`
	// RequiresLimit means the provider accepts the claim only at the limit.
	RequiresLimit bool `json:"requires_limit"`
	// Blocked reports a provider blocking list or unavailable reason.
	Blocked bool `json:"blocked"`
}

// Observation is one account's provider-reported reset state.
type Observation struct {
	ObservedAt       time.Time `json:"observed_at,omitzero"`
	Eligible         bool      `json:"eligible"`
	IneligibleReason string    `json:"ineligible_reason,omitempty"`
	AtLimit          bool      `json:"at_limit"`
	CooldownUntil    time.Time `json:"cooldown_until,omitzero"`
	Exhausted        []string  `json:"exhausted,omitempty"`
	Weekly           Window    `json:"weekly"`
	Fable            Window    `json:"fable"`
	Session          Window    `json:"session"`
	Grants           []Grant   `json:"grants"`
}

// Account is one Claude account as the decision sees it. ObservedAt is the
// grant inventory read; each window carries its own observation time.
type Account struct {
	ID string
	// Healthy accounts can serve: enabled, authenticated and not on hold.
	Healthy bool
	Observation
	// BackoffUntil follows a failed claim on the account.
	BackoffUntil time.Time
	// Pending marks an unresolved claim on the account.
	Pending bool
	// PendingGrants names the grants those claims are for, when known.
	PendingGrants map[string]bool
	// GrantClaimedAt is the latest claim per grant that may have spent it.
	GrantClaimedAt map[string]time.Time
	// Unrecovered marks a spent reset whose effect no verified read has shown.
	Unrecovered bool
	// LastClaimAt is the latest settled or pending claim on the account.
	LastClaimAt time.Time
}

// Input is everything one decision needs.
type Input struct {
	Now      time.Time
	Accounts []Account
	// ClaudeDemandAt and FableDemandAt are the latest matching requests the
	// fleet refused for quota (HTTP 429): demand it could not serve.
	ClaudeDemandAt time.Time
	FableDemandAt  time.Time
	// LastNeedClaimAt and NeedClaims24h come from need claims, pending or spent.
	LastNeedClaimAt time.Time
	NeedClaims24h   int
	// WeeklyRoute and FableRoute, when set, are the account IDs that can serve
	// the route whose refusal is that scope's demand. The scope's headroom and
	// targets count only them: an account that cannot serve the refused model
	// neither vetoes nor receives its reset.
	WeeklyRoute map[string]bool
	FableRoute  map[string]bool
}

// restrict returns in with accounts outside route marked as unable to serve.
func restrict(in Input, route map[string]bool) Input {
	if route == nil {
		return in
	}
	accounts := make([]Account, len(in.Accounts))
	for i, a := range in.Accounts {
		a.Healthy = a.Healthy && route[a.ID]
		accounts[i] = a
	}
	in.Accounts = accounts
	return in
}

// Claim is a grant the decision wants spent.
type Claim struct {
	AccountID string `json:"account_id"`
	GrantID   string `json:"grant_id"`
	Class     Class  `json:"class"`
	Trigger   string `json:"trigger"`
	Reason    string `json:"reason"`
}

// Scope states.
const (
	StateOK            = "ok"
	StateWaitingDemand = "waiting_demand"
	StateSettling      = "settling"
	StateCapped        = "capped"
	StateNoGrant       = "no_grant"
	StateSpending      = "spending"
)

// ScopeStatus explains a need trigger.
type ScopeStatus struct {
	Headroom  float64    `json:"headroom"`
	Threshold float64    `json:"threshold"`
	DemandAt  *time.Time `json:"demand_at,omitempty"`
	State     string     `json:"state"`
	Reason    string     `json:"reason"`
}

// Plan is a decision: at most one claim, plus why.
type Plan struct {
	Claim  *Claim      `json:"claim,omitempty"`
	Weekly ScopeStatus `json:"weekly"`
	Fable  ScopeStatus `json:"fable"`
}

// Decide returns the next grant to spend, if any.
func Decide(in Input) Plan {
	plan := Plan{}
	weekly, fable := restrict(in, in.WeeklyRoute), restrict(in, in.FableRoute)
	plan.Weekly = needScope(weekly, in.ClaudeDemandAt, weeklyHeadroom)
	if plan.Weekly.State == StateSpending {
		if claim, reason := weeklyTarget(weekly); claim != nil {
			plan.Claim = claim
		} else {
			plan.Weekly.State, plan.Weekly.Reason = StateNoGrant, reason
		}
	}
	plan.Fable = needScope(fable, in.FableDemandAt, fableHeadroom)
	if plan.Fable.State == StateSpending {
		if plan.Claim != nil {
			plan.Fable.State, plan.Fable.Reason = StateSettling, "a weekly reset is being spent first"
		} else if claim, reason := fableTarget(fable); claim != nil {
			plan.Claim = claim
		} else {
			plan.Fable.State, plan.Fable.Reason = StateNoGrant, reason
		}
	}
	if last := lastCallTarget(in); last != nil {
		plan.Claim = last
	} else if expiring := expiryTarget(in); expiring != nil {
		// A grant lost otherwise goes before a need claim draws on one that
		// lasts: restoring the exhausted account may meet the need as well.
		plan.Claim = expiring
	} else if out := exhaustedTarget(in); out != nil {
		plan.Claim = out
		plan.Weekly.State, plan.Weekly.Reason = StateSpending, "the fleet is out of weekly allowance and this reset ends before its account renews"
	}
	return plan
}

// exhaustedTarget spends a weekly grant now on an account out of weekly
// allowance while every account that can serve is out too, when the grant ends
// before that account renews. Such a grant clears this same used-up window at
// its last call anyway, and at the limit the usage cannot grow, so spending it
// now clears the same and only adds time to use the refill. Allowance still
// open anywhere blocks it: that allowance is used first, so it is never pushed
// aside by the refill and then wiped by its own account's expiring grant or
// renewal. The account that renews first goes first, as its refill is the
// most likely to renew unused; a restored account counts as open until a read
// confirms it, so one claim goes at a time.
func exhaustedTarget(in Input) *Claim {
	now := in.Now
	for _, a := range in.Accounts {
		if servingLeft(a, now) > 100-ExhaustedMinUsed {
			return nil
		}
	}
	var best *candidate
	for _, a := range in.Accounts {
		if !a.Healthy || sessionFull(a, now) || !a.Weekly.Current(now) || a.Weekly.Used < ExhaustedMinUsed {
			continue
		}
		for _, g := range a.Grants {
			if g.Class != ClassWeekly || !g.ClearsWeek || !endsWithin(g, a.Weekly) {
				continue
			}
			if ok, _ := Usable(a, g, now); !ok {
				continue
			}
			c := candidate{account: a, grant: g, reset: a.Weekly.ResetAt}
			if best == nil || c.reset.Before(best.reset) ||
				c.reset.Equal(best.reset) && (endsBefore(g, best.grant) || !endsBefore(best.grant, g) && a.ID < best.account.ID) {
				best = &c
			}
		}
	}
	if best == nil {
		return nil
	}
	return &Claim{AccountID: best.account.ID, GrantID: best.grant.ID, Class: ClassWeekly, Trigger: TriggerExhausted,
		Reason: fmt.Sprintf("fleet is out of weekly allowance; grant expires %s, before this used-up account renews %s, so spending it now loses nothing",
			best.grant.EndsAt.UTC().Format(time.RFC3339), best.reset.UTC().Format(time.RFC3339))}
}

// servingLeft is the weekly allowance account a can serve now. Missing,
// stale or unconfirmed evidence counts as open, so no spend relies on it, and
// so does a window that renewed since it was read.
func servingLeft(a Account, now time.Time) float64 {
	if !a.Healthy {
		return 0
	}
	if unconfirmed(a) || !a.Weekly.Current(now) {
		return 100
	}
	if sessionBlocked(a, now) {
		return 0
	}
	return a.Weekly.left()
}

func needScope(in Input, demandAt time.Time, headroom func(Account, time.Time) float64) ScopeStatus {
	now := in.Now
	total := 0.0
	for _, a := range in.Accounts {
		total += headroom(a, now)
	}
	st := ScopeStatus{Headroom: math.Round(total*10) / 10, Threshold: HeadroomThreshold}
	if !demandAt.IsZero() {
		at := demandAt.UTC()
		st.DemandAt = &at
	}
	switch {
	case total >= HeadroomThreshold:
		st.State, st.Reason = StateOK, fmt.Sprintf("%.0f points of allowance are still open across the fleet", total)
	case demandAt.IsZero() || now.Sub(demandAt) > DemandWindow:
		st.State, st.Reason = StateWaitingDemand, "no request was refused for quota in the last 15 minutes"
	case !in.LastNeedClaimAt.IsZero() && !demandAt.After(in.LastNeedClaimAt):
		// One refusal justifies one reset: a new claim needs a refusal after
		// the last one, which may already have met this shortage.
		st.State, st.Reason = StateWaitingDemand, "no request was refused since the last automatic reset"
	case !in.LastNeedClaimAt.IsZero() && now.Sub(in.LastNeedClaimAt) < NeedSettle:
		st.State, st.Reason = StateSettling, "waiting for the last reset to show in usage"
	case in.NeedClaims24h >= MaxNeedClaimsPerDay:
		st.State, st.Reason = StateCapped, "daily safety limit for automatic resets reached"
	default:
		st.State, st.Reason = StateSpending, "the fleet is out of allowance and requests are being refused"
	}
	return st
}

// weeklyHeadroom is the account's open weekly allowance. Accounts that cannot
// serve contribute nothing. Accounts without fresh evidence, or with a claim
// whose outcome is unknown, are assumed open, so neither stale data nor an
// unconfirmed reset ever leads to another spend.
func weeklyHeadroom(a Account, now time.Time) float64 {
	if !a.Healthy {
		return 0
	}
	if unconfirmed(a) || !a.Weekly.fresh(now) {
		return 100
	}
	if sessionBlocked(a, now) {
		return 0
	}
	return a.Weekly.open(now)
}

// fableHeadroom is the account's open Fable allowance. Fable also draws the
// weekly window, so it is bounded by the weekly headroom.
func fableHeadroom(a Account, now time.Time) float64 {
	weekly := weeklyHeadroom(a, now)
	if !a.Healthy || unconfirmed(a) || !a.Fable.fresh(now) {
		return weekly
	}
	return math.Min(weekly, a.Fable.open(now))
}

// unconfirmed reports an account whose last claim may have restored allowance
// that no verified read has shown taking effect (a read right after the claim
// may still show the old usage); it counts as restored, so a reset never
// justifies spending another on stale evidence.
func unconfirmed(a Account) bool {
	return a.Pending || a.Unrecovered || (!a.LastClaimAt.IsZero() && !a.ObservedAt.After(a.LastClaimAt))
}

// sessionBlocked reports a full 5-hour window that keeps the account from
// serving for a while; one renewing soon still counts as open headroom.
func sessionBlocked(a Account, now time.Time) bool {
	// A full window without a known renewal time may be about to renew, so it
	// is no evidence of a lasting block.
	return a.Session.fresh(now) && a.Session.Used >= 100 && !a.Session.ResetAt.IsZero() && !a.Session.renewsSoon(now)
}

// SessionBlocked reports a verified full 5-hour window that keeps the account
// from serving for a while (not renewing soon).
func SessionBlocked(a Account, now time.Time) bool { return sessionBlocked(a, now) }

// sessionFull reports a known-full 5-hour window; such an account is never a
// claim target, however soon the window renews.
func sessionFull(a Account, now time.Time) bool {
	return a.Session.fresh(now) && a.Session.Used >= 100 && (a.Session.ResetAt.IsZero() || a.Session.ResetAt.After(now))
}

func exhausted(a Account, window string, w Window) bool {
	if w.Known && w.Used >= TargetMinUsed {
		return true
	}
	for _, name := range a.Exhausted {
		if name == window {
			return true
		}
	}
	return false
}

// Usable reports whether grant g on account a can be claimed now, and why not.
func Usable(a Account, g Grant, now time.Time) (bool, string) {
	switch {
	case !a.Eligible:
		return false, "account_ineligible"
	case !a.CooldownUntil.IsZero() && a.CooldownUntil.After(now):
		return false, "provider_cooldown"
	case g.Class == ClassUnsupported:
		return false, "unsupported_grant"
	case g.ResetsLeft <= 0:
		return false, "no_resets_left"
	case g.Paused:
		return false, "paused"
	case !g.UsableNow:
		return false, "not_usable_now"
	case g.Blocked:
		return false, "blocked"
	case !g.StartsAt.IsZero() && g.StartsAt.After(now):
		return false, "not_started"
	case !g.EndsAt.IsZero() && g.EndsAt.Sub(now) <= ExpiryCutoff:
		return false, "expired"
	case g.RequiresLimit && !a.AtLimit:
		return false, "requires_limit"
	case a.Pending:
		return false, "pending"
	case a.Unrecovered:
		return false, "unrecovered"
	case !a.BackoffUntil.IsZero() && a.BackoffUntil.After(now):
		return false, "backoff"
	case !a.LastClaimAt.IsZero() && (now.Sub(a.LastClaimAt) < AccountSettle || !a.ObservedAt.After(a.LastClaimAt)):
		return false, "settling"
	}
	return true, ""
}

// bestGrant returns the usable grant of class that expires first.
func bestGrant(a Account, class Class, now time.Time) (Grant, bool) {
	var best Grant
	found := false
	for _, g := range a.Grants {
		if g.Class != class {
			continue
		}
		if ok, _ := Usable(a, g, now); !ok {
			continue
		}
		if !found || endsBefore(g, best) {
			best, found = g, true
		}
	}
	return best, found
}

func endsBefore(a, b Grant) bool {
	switch {
	case a.EndsAt.IsZero():
		return false
	case b.EndsAt.IsZero():
		return true
	case !a.EndsAt.Equal(b.EndsAt):
		return a.EndsAt.Before(b.EndsAt)
	}
	return a.ID < b.ID
}

type candidate struct {
	account Account
	grant   Grant
	// tier, then score, rank candidates, higher first.
	tier  int
	score float64
	reset time.Time
}

// endsWithin reports whether g ends before window w renews.
func endsWithin(g Grant, w Window) bool {
	return !g.EndsAt.IsZero() && w.ResetAt.After(g.EndsAt)
}

// refillShare is the share of a full refill that can be used between from and
// the renewal of w.
func refillShare(w Window, from time.Time) float64 {
	return math.Max(0, math.Min(1, w.ResetAt.Sub(from).Hours()/RefillTime.Hours()))
}

const week = 7 * 24 * time.Hour

// keepValue is the share of a full refill g still gives if it is kept rather
// than spent on used-up window w now. A grant that ends before w renews is then
// spent in its last call on this still used-up window, and its refill lasts
// only until w renews. A grant that lasts through the next window can restore
// a whole later window. One that ends during the next window can clear only
// what that window used by its last call: about the share of the week that
// has passed by then.
func keepValue(g Grant, w Window) float64 {
	if g.EndsAt.IsZero() {
		return 1
	}
	final := g.EndsAt.Add(-LastCall)
	if endsWithin(g, w) {
		return refillShare(w, final)
	}
	next := Window{ResetAt: w.ResetAt.Add(week)}
	if !next.ResetAt.After(g.EndsAt) {
		return 1
	}
	used := math.Max(0, math.Min(1, final.Sub(w.ResetAt).Hours()/week.Hours()))
	return used * refillShare(next, final)
}

// gain is how much more of a refill spending g on w now gives than keeping it.
func gain(g Grant, w Window, now time.Time) float64 {
	return math.Round((refillShare(w, now)-keepValue(g, w))*100) / 100
}

// worthRefill reports whether spending g on window w now can beat keeping it:
// the refill has at least NeedMinRefill to be used, or g cannot outlive w.
func worthRefill(g Grant, w Window, now time.Time) bool {
	return endsWithin(g, w) || w.ResetAt.Sub(now) >= NeedMinRefill
}

func pick(cands []candidate) candidate {
	sort.SliceStable(cands, func(i, j int) bool {
		a, b := cands[i], cands[j]
		if a.tier != b.tier {
			return a.tier > b.tier
		}
		if a.score != b.score {
			return a.score > b.score
		}
		if !a.reset.Equal(b.reset) {
			return a.reset.After(b.reset)
		}
		if endsBefore(a.grant, b.grant) != endsBefore(b.grant, a.grant) {
			return endsBefore(a.grant, b.grant)
		}
		return a.account.ID < b.account.ID
	})
	return cands[0]
}

// weeklyTarget picks the exhausted account whose grant gains the most from
// being spent now rather than kept: its refill can be used up before the
// window renews, and kept, the grant would give the least later. Ties go to
// the account that renews last.
func weeklyTarget(in Input) (*Claim, string) {
	now := in.Now
	var cands []candidate
	for _, a := range in.Accounts {
		if !a.Healthy || !a.Weekly.fresh(now) || sessionFull(a, now) || !exhausted(a, WindowWeekly, a.Weekly) {
			continue
		}
		if a.Weekly.ResetAt.IsZero() || a.Weekly.renewsSoon(now) {
			continue
		}
		g, ok := bestGrant(a, ClassWeekly, now)
		if !ok || !worthRefill(g, a.Weekly, now) {
			continue
		}
		cands = append(cands, candidate{account: a, grant: g, score: gain(g, a.Weekly, now), reset: a.Weekly.ResetAt})
	}
	if len(cands) == 0 {
		return nil, "no exhausted account has a usable weekly reset that is worth spending before its renewal"
	}
	c := pick(cands)
	return &Claim{AccountID: c.account.ID, GrantID: c.grant.ID, Class: ClassWeekly, Trigger: TriggerWeeklyNeed,
		Reason: fmt.Sprintf("fleet weekly allowance is used up; this reset gains the most from being spent now (renews %s)", c.reset.UTC().Format(time.RFC3339))}, ""
}

// fableTarget picks a Fable-exhausted account with weekly allowance left.
// Restored Fable usage draws the weekly window, and weekly allowance is what
// the fleet needs most; Fable grants rarely run short. So it prefers weekly
// allowance that renews within RefillTime and would partly go unused anyway,
// the soonest first, as routing does. Otherwise it takes the account with the
// most weekly allowance left, which the restored Fable allowance can use most.
func fableTarget(in Input) (*Claim, string) {
	now := in.Now
	var cands []candidate
	for _, a := range in.Accounts {
		if !a.Healthy || !a.Fable.fresh(now) || !a.Weekly.fresh(now) || sessionFull(a, now) || !exhausted(a, WindowFable, a.Fable) {
			continue
		}
		weekly := a.Weekly.left()
		if weekly < HeadroomThreshold || a.Fable.ResetAt.IsZero() || a.Fable.renewsSoon(now) || a.Weekly.renewsSoon(now) {
			continue
		}
		g, ok := bestGrant(a, ClassFable, now)
		if !ok || !worthRefill(g, a.Fable, now) {
			continue
		}
		c := candidate{account: a, grant: g, score: math.Floor(weekly / 10), reset: a.Fable.ResetAt}
		if until := a.Weekly.ResetAt.Sub(now); !a.Weekly.ResetAt.IsZero() && until < RefillTime {
			c.tier, c.score = 1, -math.Round(until.Minutes())
		}
		cands = append(cands, c)
	}
	if len(cands) == 0 {
		return nil, "no Fable-exhausted account with weekly allowance left has a usable Fable reset that is worth spending before its renewal"
	}
	c := pick(cands)
	return &Claim{AccountID: c.account.ID, GrantID: c.grant.ID, Class: ClassFable, Trigger: TriggerFableNeed,
		Reason: "fleet Fable allowance is used up; this account's weekly allowance is the cheapest to draw"}, ""
}

// cleared returns the usage grant g would clear on a, or false when a cleared
// window lacks fresh evidence or renews before the grant ends (the renewal
// clears it anyway, and usage after it is the better target).
func cleared(a Account, g Grant, now time.Time) (float64, bool) {
	best := 0.0
	for _, item := range []struct {
		clears bool
		w      Window
	}{{g.ClearsWeek, a.Weekly}, {g.ClearsFable, a.Fable}} {
		if !item.clears {
			continue
		}
		if !item.w.fresh(now) || item.w.ResetAt.IsZero() || !item.w.ResetAt.After(g.EndsAt) {
			return 0, false
		}
		best = math.Max(best, item.w.Used)
	}
	return best, true
}

// expiryTarget spends a grant before its last call when spendEarly allows it.
func expiryTarget(in Input) *Claim {
	now := in.Now
	var best *candidate
	for _, a := range in.Accounts {
		if !a.Healthy || sessionFull(a, now) {
			continue
		}
		for _, g := range a.Grants {
			if g.EndsAt.IsZero() {
				continue
			}
			if ok, _ := Usable(a, g, now); !ok {
				continue
			}
			used, ok := cleared(a, g, now)
			if !ok || !spendEarly(a, g, now) {
				continue
			}
			c := candidate{account: a, grant: g, score: used}
			if best == nil || endsBefore(g, best.grant) || (!endsBefore(best.grant, g) && (used > best.score || (used == best.score && a.ID < best.account.ID))) {
				best = &c
			}
		}
	}
	if best == nil {
		return nil
	}
	return &Claim{AccountID: best.account.ID, GrantID: best.grant.ID, Class: best.grant.Class, Trigger: TriggerExpiry,
		Reason: fmt.Sprintf("grant expires %s, before this used-up account renews; at its last call the refill would barely be usable", best.grant.EndsAt.UTC().Format(time.RFC3339))}
}

// spendEarly reports a grant to spend before its last call: the window it
// restores is used up now (at least TargetMinUsed on a fresh read; a provider
// exhaustion flag alone is not enough) and renews only after the grant ends, so the grant
// cannot help a later window, and spent at its last call its refill would be
// usable for much less time than now. A grant whose window renews long after
// it ends is kept: spending it early would only take load from accounts whose
// own expiring grants then clear less. A grant that clears the weekly window is
// judged on it, else on the Fable window.
func spendEarly(a Account, g Grant, now time.Time) bool {
	if g.ClearsWeek {
		return earlyWindow(g, a.Weekly, now)
	}
	// Restored Fable allowance also draws the weekly window.
	return g.ClearsFable && a.Weekly.fresh(now) && a.Weekly.left() >= HeadroomThreshold && earlyWindow(g, a.Fable, now)
}

func earlyWindow(g Grant, w Window, now time.Time) bool {
	return w.Current(now) && w.Used >= TargetMinUsed && endsWithin(g, w) && gain(g, w, now) >= EarlyGain
}

// LastCallUsable reports whether grant g on account a may be spent by the last
// call now: it ends within LastCall, the provider still accepts it, and no
// unresolved claim on that grant may already have spent it. Local state
// (health, holds, force-account, usage, 5-hour limits, failure backoff, claim
// settling) is deliberately ignored, since the grant is lost otherwise.
func LastCallUsable(a Account, g Grant, now time.Time) bool {
	if g.EndsAt.IsZero() || g.EndsAt.Sub(now) > LastCall || g.EndsAt.Sub(now) <= ExpiryCutoff {
		return false
	}
	return providerAccepts(a, g, now)
}

// ManualUsable reports whether an operator may spend grant g on account a now.
// It checks what LastCallUsable checks except the time window: the operator
// chooses the moment, up to the grant's end.
func ManualUsable(a Account, g Grant, now time.Time) bool {
	if !g.EndsAt.IsZero() && !g.EndsAt.After(now) {
		return false
	}
	return providerAccepts(a, g, now)
}

// providerAccepts reports whether the provider still accepts grant g on
// account a, and no claim on that grant may already have spent it. Local state
// is ignored.
func providerAccepts(a Account, g Grant, now time.Time) bool {
	switch {
	case !a.Eligible, !a.CooldownUntil.IsZero() && a.CooldownUntil.After(now):
		return false
	case g.Class == ClassUnsupported, g.ResetsLeft <= 0, g.Paused, !g.UsableNow, g.Blocked:
		return false
	case !g.StartsAt.IsZero() && g.StartsAt.After(now):
		return false
	case g.RequiresLimit && !a.AtLimit:
		return false
	}
	// After a claim that may have spent this grant, only a later read can
	// show it still has resets left; an older one would claim it again.
	if at := a.GrantClaimedAt[g.ID]; !at.IsZero() && !a.ObservedAt.After(at) {
		return false
	}
	// A pending claim on this grant may already have spent it, and is resent
	// instead. One on another grant does not hold this one back.
	if a.PendingGrants != nil {
		return !a.PendingGrants[g.ID]
	}
	return !a.Pending
}

// LastCallClaims lists every grant in its last minutes, to be spent
// unconditionally. Accounts without a recent failed claim go first, so one
// account the provider keeps refusing never delays the others; then the grant
// that ends first.
func LastCallClaims(in Input) []Claim {
	now := in.Now
	type due struct {
		candidate
		backoff bool
	}
	var all []due
	for _, a := range in.Accounts {
		backoff := !a.BackoffUntil.IsZero() && a.BackoffUntil.After(now)
		for _, g := range a.Grants {
			if LastCallUsable(a, g, now) {
				all = append(all, due{candidate{account: a, grant: g}, backoff})
			}
		}
	}
	sort.SliceStable(all, func(i, j int) bool {
		a, b := all[i], all[j]
		if a.backoff != b.backoff {
			return !a.backoff
		}
		if endsBefore(a.grant, b.grant) != endsBefore(b.grant, a.grant) {
			return endsBefore(a.grant, b.grant)
		}
		if a.account.ID != b.account.ID {
			return a.account.ID < b.account.ID
		}
		return a.grant.ID < b.grant.ID
	})
	out := make([]Claim, 0, len(all))
	for _, d := range all {
		out = append(out, Claim{AccountID: d.account.ID, GrantID: d.grant.ID, Class: d.grant.Class, Trigger: TriggerLastCall,
			Reason: fmt.Sprintf("last call: grant expires %s; spent unconditionally so it is not lost", d.grant.EndsAt.UTC().Format(time.RFC3339))})
	}
	return out
}

// lastCallTarget is the first grant the last call spends.
func lastCallTarget(in Input) *Claim {
	if claims := LastCallClaims(in); len(claims) > 0 {
		return &claims[0]
	}
	return nil
}
