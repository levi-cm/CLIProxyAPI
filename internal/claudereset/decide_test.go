package claudereset

import (
	"testing"
	"time"
)

var testNow = time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)

func weeklyGrant(id string, ends time.Time) Grant {
	return Grant{ID: id, Class: ClassWeekly, ClearsWeek: true, ClearsFable: true, ResetsTotal: 1, ResetsLeft: 1, UsableNow: true, StartsAt: testNow.Add(-24 * time.Hour), EndsAt: ends}
}

func fableGrant(id string, ends time.Time) Grant {
	g := weeklyGrant(id, ends)
	g.Class, g.ClearsWeek = ClassFable, false
	return g
}

func account(id string, weeklyUsed float64, weeklyReset time.Duration, fableUsed float64, grants ...Grant) Account {
	reset := testNow.Add(weeklyReset)
	observed := testNow.Add(-time.Minute)
	return Account{
		ID:      id,
		Healthy: true,
		Observation: Observation{
			ObservedAt: observed,
			Eligible:   true,
			Weekly:     Window{Known: true, Used: weeklyUsed, ResetAt: reset, ObservedAt: observed},
			Fable:      Window{Known: true, Used: fableUsed, ResetAt: reset, ObservedAt: observed},
			Grants:     grants,
		},
	}
}

func month() time.Time { return testNow.Add(20 * 24 * time.Hour) }

func exhaustedFleet() []Account {
	return []Account{
		account("a", 100, 2*24*time.Hour, 0, weeklyGrant("full", month())),
		account("b", 100, 5*24*time.Hour, 0, weeklyGrant("full", month())),
		account("c", 98, 3*24*time.Hour, 0, weeklyGrant("full", month())),
	}
}

func TestWeeklyNeedSpendsOnAccountRenewingLast(t *testing.T) {
	plan := Decide(Input{Now: testNow, Accounts: exhaustedFleet(), ClaudeDemandAt: testNow.Add(-time.Minute)})
	if plan.Claim == nil || plan.Claim.AccountID != "b" || plan.Claim.GrantID != "full" || plan.Claim.Trigger != TriggerWeeklyNeed {
		t.Fatalf("claim = %+v, want weekly need on b", plan.Claim)
	}
	if plan.Weekly.State != StateSpending || plan.Weekly.Headroom != 2 {
		t.Fatalf("weekly scope = %+v", plan.Weekly)
	}
}

func TestWeeklyNeedWaitsWhileAllowanceIsOpen(t *testing.T) {
	fleet := exhaustedFleet()
	fleet[2].Weekly.Used = 90
	plan := Decide(Input{Now: testNow, Accounts: fleet, ClaudeDemandAt: testNow})
	if plan.Claim != nil || plan.Weekly.State != StateOK {
		t.Fatalf("plan = %+v, want no claim while 10 points are open", plan)
	}
}

func TestWeeklyNeedRequiresRecentDemand(t *testing.T) {
	for _, demand := range []time.Time{{}, testNow.Add(-16 * time.Minute)} {
		plan := Decide(Input{Now: testNow, Accounts: exhaustedFleet(), ClaudeDemandAt: demand})
		if plan.Claim != nil || plan.Weekly.State != StateWaitingDemand {
			t.Fatalf("demand %v: plan = %+v, want waiting for demand", demand, plan)
		}
	}
}

func TestStaleEvidenceNeverSpends(t *testing.T) {
	fleet := exhaustedFleet()
	fleet[0].Weekly.ObservedAt = testNow.Add(-time.Hour)
	plan := Decide(Input{Now: testNow, Accounts: fleet, ClaudeDemandAt: testNow})
	if plan.Claim != nil || plan.Weekly.State != StateOK {
		t.Fatalf("plan = %+v, want stale account treated as open", plan)
	}
	// A fresh weekly reading does not make an old Fable reading fresh.
	fleet[0].Weekly.ObservedAt = testNow.Add(-time.Minute)
	for i := range fleet {
		fleet[i].Weekly.Used, fleet[i].Fable.Used = 50, 100
		fleet[i].Grants = append(fleet[i].Grants, fableGrant("fable", month()))
	}
	fleet[0].Fable.ObservedAt = testNow.Add(-time.Hour)
	plan = Decide(Input{Now: testNow, Accounts: fleet, ClaudeDemandAt: testNow, FableDemandAt: testNow})
	if plan.Claim != nil || plan.Fable.State != StateOK {
		t.Fatalf("plan = %+v, want the stale Fable reading treated as open", plan)
	}
}

func TestUnhealthyAccountAddsNoHeadroom(t *testing.T) {
	fleet := exhaustedFleet()
	fleet[2].Weekly.Used = 0
	fleet[2].Healthy = false
	plan := Decide(Input{Now: testNow, Accounts: fleet, ClaudeDemandAt: testNow})
	if plan.Claim == nil || plan.Claim.AccountID != "b" {
		t.Fatalf("plan = %+v, want claim when the open account cannot serve", plan)
	}
}

func TestImminentRenewalCountsAsOpen(t *testing.T) {
	fleet := exhaustedFleet()
	fleet[0].Weekly.ResetAt = testNow.Add(20 * time.Minute)
	plan := Decide(Input{Now: testNow, Accounts: fleet, ClaudeDemandAt: testNow})
	if plan.Claim != nil || plan.Weekly.State != StateOK {
		t.Fatalf("plan = %+v, want no claim right before a natural reset", plan)
	}
}

func TestNeedClaimsSettleAndCap(t *testing.T) {
	in := Input{Now: testNow, Accounts: exhaustedFleet(), ClaudeDemandAt: testNow, LastNeedClaimAt: testNow.Add(-5 * time.Minute)}
	if plan := Decide(in); plan.Claim != nil || plan.Weekly.State != StateSettling {
		t.Fatalf("plan = %+v, want settling", plan)
	}
	// A refusal from before the last claim is not new need.
	stale := in
	stale.ClaudeDemandAt, stale.LastNeedClaimAt = testNow.Add(-12*time.Minute), testNow.Add(-11*time.Minute)
	if plan := Decide(stale); plan.Claim != nil || plan.Weekly.State != StateWaitingDemand {
		t.Fatalf("plan = %+v, want waiting for a new refusal", plan)
	}
	in.LastNeedClaimAt, in.NeedClaims24h = testNow.Add(-time.Hour), MaxNeedClaimsPerDay
	if plan := Decide(in); plan.Claim != nil || plan.Weekly.State != StateCapped {
		t.Fatalf("plan = %+v, want capped", plan)
	}
	in.NeedClaims24h = 0
	in.Accounts[1].Pending = true
	if plan := Decide(in); plan.Claim != nil || plan.Weekly.State != StateOK {
		t.Fatalf("plan = %+v, want an unconfirmed reset counted as restored", plan)
	}
}

func TestWeeklyNeedWithoutGrantReportsNoGrant(t *testing.T) {
	fleet := exhaustedFleet()
	for i := range fleet {
		fleet[i].Grants[0].ResetsLeft = 0
	}
	plan := Decide(Input{Now: testNow, Accounts: fleet, ClaudeDemandAt: testNow})
	if plan.Claim != nil || plan.Weekly.State != StateNoGrant {
		t.Fatalf("plan = %+v, want no_grant", plan)
	}
}

func TestFableNeedUsesFableGrantWhereWeeklyIsLeft(t *testing.T) {
	fleet := []Account{
		account("a", 90, 4*24*time.Hour, 100, weeklyGrant("full", month()), fableGrant("fable", month())),
		account("b", 20, 6*24*time.Hour, 100, weeklyGrant("full", month()), fableGrant("fable", month())),
		account("c", 50, 6*24*time.Hour, 100, weeklyGrant("full", month())),
	}
	in := Input{Now: testNow, Accounts: fleet, ClaudeDemandAt: testNow, FableDemandAt: testNow}
	plan := Decide(in)
	if plan.Claim == nil || plan.Claim.AccountID != "b" || plan.Claim.GrantID != "fable" || plan.Claim.Trigger != TriggerFableNeed {
		t.Fatalf("claim = %+v, want Fable grant on b", plan.Claim)
	}
	if plan.Weekly.State != StateOK {
		t.Fatalf("weekly = %+v, want ok", plan.Weekly)
	}
	in.FableDemandAt = time.Time{}
	if plan = Decide(in); plan.Claim != nil || plan.Fable.State != StateWaitingDemand {
		t.Fatalf("plan = %+v, want waiting without Fable demand", plan)
	}
}

func TestFableNeedSkipsAccountWhoseWeeklyIsUsedUp(t *testing.T) {
	fleet := []Account{
		account("a", 100, 20*time.Minute, 100, fableGrant("fable", month())),
		account("b", 100, 4*24*time.Hour, 100, fableGrant("fable", month())),
	}
	fleet[0].Fable.ResetAt = testNow.Add(4 * 24 * time.Hour)
	plan := Decide(Input{Now: testNow, Accounts: fleet, FableDemandAt: testNow})
	if plan.Claim != nil {
		t.Fatalf("claim = %+v, want none: no account has weekly allowance for Fable", plan.Claim)
	}
}

func TestFableNeedNeverSpendsWeeklyGrant(t *testing.T) {
	fleet := []Account{
		account("a", 10, 4*24*time.Hour, 100, weeklyGrant("full", month())),
		account("b", 10, 4*24*time.Hour, 100, weeklyGrant("full", month())),
	}
	plan := Decide(Input{Now: testNow, Accounts: fleet, ClaudeDemandAt: testNow, FableDemandAt: testNow})
	if plan.Claim != nil || plan.Fable.State != StateNoGrant {
		t.Fatalf("plan = %+v, want no Fable claim from weekly grants", plan)
	}
}

// An expiring grant goes before its last call only when its account is used up
// and renews soon after the grant ends, so a last-call refill would barely be
// usable. Otherwise it waits for the last call: the open allowance is used
// first, and spending early would only move load off other accounts.
func TestExpiringGrantIsSpentEarlyOnlyWhenTheLastCallRefillIsShort(t *testing.T) {
	ends := testNow.Add(2 * 24 * time.Hour)
	fleet := []Account{
		account("a", 30, 53*time.Hour, 0, weeklyGrant("full", ends)),
		account("b", 100, 53*time.Hour, 0, weeklyGrant("full", ends)),
		account("c", 100, 4*24*time.Hour, 0, weeklyGrant("full", ends)),
	}
	// b renews 5 hours after its grant ends; c two days after, so its
	// last-call refill still lasts days.
	plan := Decide(Input{Now: testNow, Accounts: fleet})
	if plan.Claim == nil || plan.Claim.AccountID != "b" || plan.Claim.Trigger != TriggerExpiry {
		t.Fatalf("claim = %+v, want an early expiry claim on the used-up b", plan.Claim)
	}
	fleet[1].Weekly.Used = 90
	if plan = Decide(Input{Now: testNow, Accounts: fleet}); plan.Claim != nil {
		t.Fatalf("claim = %+v, want none while b has allowance open and c's last call is enough", plan.Claim)
	}
	if plan = Decide(Input{Now: ends.Add(-LastCall + time.Minute), Accounts: fleet}); plan.Claim == nil || plan.Claim.Trigger != TriggerLastCall {
		t.Fatalf("claim = %+v, want the last call", plan.Claim)
	}
	fleet[1].Weekly.Used = 100
	fleet[1].Grants[0].EndsAt = testNow.Add(time.Minute)
	fleet[1].Weekly.ResetAt = testNow.Add(5 * time.Hour)
	if plan = Decide(Input{Now: testNow, Accounts: fleet[1:2]}); plan.Claim != nil {
		t.Fatalf("claim = %+v, want none inside the expiry cutoff", plan.Claim)
	}
	// Not when the account renews before the grant ends: the renewal refills
	// it, and the last call clears what it used after.
	fleet[1].Grants[0].EndsAt = ends
	fleet[1].Weekly.ResetAt = testNow.Add(24 * time.Hour)
	if plan = Decide(Input{Now: testNow, Accounts: fleet[1:2]}); plan.Claim != nil {
		t.Fatalf("claim = %+v, want none: b renews before its grant ends", plan.Claim)
	}
}

func TestExpiryWaitsForRenewalBeforeTheGrantEnds(t *testing.T) {
	fleet := []Account{account("a", 80, 2*time.Hour, 0, weeklyGrant("full", testNow.Add(5*time.Hour)))}
	if plan := Decide(Input{Now: testNow, Accounts: fleet}); plan.Claim != nil {
		t.Fatalf("claim = %+v, want none: the window renews before the grant ends", plan.Claim)
	}
}

func TestExpiryScoresOnlyClearedWindows(t *testing.T) {
	g := weeklyGrant("weekly-only", testNow.Add(5*time.Hour))
	g.ClearsFable = false
	fleet := []Account{account("a", 0, 3*24*time.Hour, 90, g)}
	if plan := Decide(Input{Now: testNow, Accounts: fleet}); plan.Claim != nil {
		t.Fatalf("claim = %+v, want none: Fable usage is not cleared by a weekly-only grant", plan.Claim)
	}
}

func TestPendingAccountIsQuarantinedOnly(t *testing.T) {
	ends := testNow.Add(2 * 24 * time.Hour)
	fleet := []Account{
		account("a", 100, 53*time.Hour, 0, weeklyGrant("full", ends)),
		account("b", 100, 53*time.Hour, 0, weeklyGrant("full", ends)),
	}
	fleet[0].Pending = true
	plan := Decide(Input{Now: testNow, Accounts: fleet})
	if plan.Claim == nil || plan.Claim.AccountID != "b" {
		t.Fatalf("claim = %+v, want the independent expiry claim on b", plan.Claim)
	}
}

func TestAccountSettleNeedsPostClaimInventory(t *testing.T) {
	a := account("a", 100, 3*24*time.Hour, 0)
	g := weeklyGrant("g", month())
	a.LastClaimAt = testNow.Add(-20 * time.Minute)
	a.ObservedAt = testNow.Add(-30 * time.Minute)
	if ok, reason := Usable(a, g, testNow); ok || reason != "settling" {
		t.Fatalf("usable=%v reason=%q, want settling without a post-claim read", ok, reason)
	}
	a.ObservedAt = testNow.Add(-time.Minute)
	if ok, reason := Usable(a, g, testNow); !ok {
		t.Fatalf("unusable after post-claim read: %s", reason)
	}
}

func TestUsableReasons(t *testing.T) {
	a := account("a", 100, 3*24*time.Hour, 0)
	base := weeklyGrant("g", month())
	cases := map[string]func(*Account, *Grant){
		"account_ineligible": func(a *Account, _ *Grant) { a.Eligible = false },
		"provider_cooldown":  func(a *Account, _ *Grant) { a.CooldownUntil = testNow.Add(time.Hour) },
		"unsupported_grant":  func(_ *Account, g *Grant) { g.Class = ClassUnsupported },
		"no_resets_left":     func(_ *Account, g *Grant) { g.ResetsLeft = 0 },
		"paused":             func(_ *Account, g *Grant) { g.Paused = true },
		"not_usable_now":     func(_ *Account, g *Grant) { g.UsableNow = false },
		"blocked":            func(_ *Account, g *Grant) { g.Blocked = true },
		"not_started":        func(_ *Account, g *Grant) { g.StartsAt = testNow.Add(time.Hour) },
		"expired":            func(_ *Account, g *Grant) { g.EndsAt = testNow },
		"requires_limit":     func(_ *Account, g *Grant) { g.RequiresLimit = true },
		"backoff":            func(a *Account, _ *Grant) { a.BackoffUntil = testNow.Add(time.Minute) },
		"pending":            func(a *Account, _ *Grant) { a.Pending = true },
		"unrecovered":        func(a *Account, _ *Grant) { a.Unrecovered = true },
	}
	for want, mutate := range cases {
		acct, g := a, base
		mutate(&acct, &g)
		if ok, reason := Usable(acct, g, testNow); ok || reason != want {
			t.Fatalf("%s: usable=%v reason=%q", want, ok, reason)
		}
	}
	a.AtLimit = true
	g := base
	g.RequiresLimit = true
	if ok, reason := Usable(a, g, testNow); !ok {
		t.Fatalf("at-limit grant unusable: %s", reason)
	}
}

func TestKnownFullSessionIsNeverATarget(t *testing.T) {
	soon := testNow.Add(5 * time.Hour)
	fleet := []Account{account("a", 60, 3*24*time.Hour, 0, weeklyGrant("full", soon))}
	fleet[0].Session = Window{Known: true, Used: 100, ResetAt: testNow.Add(20 * time.Minute), ObservedAt: testNow}
	if plan := Decide(Input{Now: testNow, Accounts: fleet}); plan.Claim != nil {
		t.Fatalf("claim = %+v, want none while the 5-hour window is full", plan.Claim)
	}
}

func TestSessionBlockedAccountIsNotATarget(t *testing.T) {
	fleet := exhaustedFleet()
	fleet[1].Session = Window{Known: true, Used: 100, ResetAt: testNow.Add(3 * time.Hour), ObservedAt: testNow}
	plan := Decide(Input{Now: testNow, Accounts: fleet, ClaudeDemandAt: testNow})
	if plan.Claim == nil || plan.Claim.AccountID != "c" {
		t.Fatalf("claim = %+v, want c (b's 5-hour window still blocks it)", plan.Claim)
	}
}

func TestClassOf(t *testing.T) {
	cases := []struct {
		clears        []string
		want          Class
		weekly, fable bool
	}{
		{[]string{WindowWeekly, WindowFable}, ClassWeekly, true, true},
		{[]string{WindowWeekly}, ClassWeekly, true, false},
		{[]string{WindowFable}, ClassFable, false, true},
		{[]string{"five_hour"}, ClassUnsupported, false, false},
		// Names the decision does not track never make a grant unusable. The
		// December 2026 full reset came with two of them.
		{[]string{WindowWeekly, WindowFable, "seven_day_oauth_apps", "seven_day_cowork"}, ClassWeekly, true, true},
		{[]string{"seven_day_cowork", WindowWeekly}, ClassWeekly, true, false},
		{[]string{WindowWeekly, "five_hour"}, ClassWeekly, true, false},
		{[]string{WindowFable, "seven_day_cowork"}, ClassFable, false, true},
		// A grant that restores neither tracked window stays unsupported.
		{[]string{"seven_day_cowork"}, ClassUnsupported, false, false},
		{[]string{"seven_days", ""}, ClassUnsupported, false, false},
		{nil, ClassUnsupported, false, false},
	}
	for _, c := range cases {
		got, weekly, fable := ClassOf(c.clears)
		if got != c.want || weekly != c.weekly || fable != c.fable {
			t.Fatalf("ClassOf(%v) = %s %v %v, want %s %v %v", c.clears, got, weekly, fable, c.want, c.weekly, c.fable)
		}
	}
}

func TestSessionBlockedNeedsAKnownLaterRenewal(t *testing.T) {
	a := Account{}
	for _, tc := range []struct {
		name    string
		resetAt time.Time
		want    bool
	}{
		{"unknown renewal", time.Time{}, false},
		{"renews soon", testNow.Add(20 * time.Minute), false},
		{"renews later", testNow.Add(3 * time.Hour), true},
	} {
		a.Session = Window{Known: true, Used: 100, ResetAt: tc.resetAt, ObservedAt: testNow}
		if got := SessionBlocked(a, testNow); got != tc.want {
			t.Fatalf("%s: blocked = %v, want %v", tc.name, got, tc.want)
		}
	}
	// A known-full window is still never a target, whatever its renewal time.
	a.Session = Window{Known: true, Used: 100, ObservedAt: testNow}
	if !sessionFull(a, testNow) {
		t.Fatal("full session without a renewal time is not excluded as a target")
	}
}

// lastCallFleet has three accounts whose weekly grant ends in 8 minutes, in
// states that keep the ordinary expiry rule from spending any of them.
func lastCallFleet() []Account {
	ends := testNow.Add(8 * time.Minute)
	unhealthy := account("a", 100, 3*24*time.Hour, 0, weeklyGrant("full", ends))
	unhealthy.Healthy = false
	unused := account("b", 0, 3*24*time.Hour, 0, weeklyGrant("full", ends))
	unused.Weekly.ObservedAt = testNow.Add(-2 * time.Hour) // stale usage
	busy := account("c", 60, 3*24*time.Hour, 0, weeklyGrant("full", ends))
	busy.Session = Window{Known: true, Used: 100, ResetAt: testNow.Add(3 * time.Hour), ObservedAt: testNow}
	busy.Unrecovered = true
	busy.LastClaimAt = testNow.Add(-time.Minute)
	return []Account{unhealthy, unused, busy}
}

func TestLastCallSpendsWhateverTheLocalState(t *testing.T) {
	fleet := lastCallFleet()
	if c := expiryTarget(Input{Now: testNow, Accounts: fleet}); c != nil {
		t.Fatalf("ordinary expiry claim = %+v; the fixture must defeat it", c)
	}
	for i := range fleet {
		in := Input{Now: testNow, Accounts: fleet[i : i+1]}
		plan := Decide(in)
		if plan.Claim == nil || plan.Claim.AccountID != fleet[i].ID || plan.Claim.Trigger != TriggerLastCall {
			t.Fatalf("account %s: claim = %+v, want last call", fleet[i].ID, plan.Claim)
		}
	}
	// Before the last call opens nothing is forced.
	if plan := Decide(Input{Now: testNow.Add(-LastCall), Accounts: fleet}); plan.Claim != nil {
		t.Fatalf("claim %+v before the last call", plan.Claim)
	}
}

func TestLastCallKeepsProviderConditionsAndPending(t *testing.T) {
	for name, mutate := range map[string]func(*Account){
		"ineligible": func(a *Account) { a.Eligible = false },
		"cooldown":   func(a *Account) { a.CooldownUntil = testNow.Add(time.Hour) },
		"spent":      func(a *Account) { a.Grants[0].ResetsLeft = 0 },
		"blocked":    func(a *Account) { a.Grants[0].Blocked = true },
		"not usable": func(a *Account) { a.Grants[0].UsableNow = false },
		"cutoff":     func(a *Account) { a.Grants[0].EndsAt = testNow.Add(ExpiryCutoff) },
		"pending":    func(a *Account) { a.Pending = true },
	} {
		a := lastCallFleet()[0]
		a.Grants = append([]Grant(nil), a.Grants...)
		mutate(&a)
		if plan := Decide(Input{Now: testNow, Accounts: []Account{a}}); plan.Claim != nil {
			t.Fatalf("%s: claim = %+v", name, plan.Claim)
		}
	}
}

func TestLastCallFailedAccountNeverStarvesOthers(t *testing.T) {
	fleet := lastCallFleet()
	fleet[0].BackoffUntil = testNow.Add(time.Hour)
	plan := Decide(Input{Now: testNow, Accounts: fleet})
	if plan.Claim == nil || plan.Claim.AccountID != "b" {
		t.Fatalf("claim = %+v, want b before the refused a", plan.Claim)
	}
	// Alone, the refused account is still retried.
	plan = Decide(Input{Now: testNow, Accounts: fleet[:1]})
	if plan.Claim == nil || plan.Claim.AccountID != "a" || plan.Claim.Trigger != TriggerLastCall {
		t.Fatalf("claim = %+v, want a retried", plan.Claim)
	}
}

func TestLastCallPrecedesNeed(t *testing.T) {
	fleet := exhaustedFleet()
	fleet[0].Grants = append(fleet[0].Grants, weeklyGrant("ending", testNow.Add(5*time.Minute)))
	plan := Decide(Input{Now: testNow, Accounts: fleet, ClaudeDemandAt: testNow})
	if plan.Claim == nil || plan.Claim.AccountID != "a" || plan.Claim.GrantID != "ending" || plan.Claim.Trigger != TriggerLastCall {
		t.Fatalf("claim = %+v, want the ending grant first", plan.Claim)
	}
}

// A pending claim on one grant holds back only that grant in the last call.
func TestLastCallPendingIsPerGrant(t *testing.T) {
	ends := testNow.Add(8 * time.Minute)
	a := account("a", 60, 3*24*time.Hour, 100, weeklyGrant("full", ends))
	a.Pending = true
	a.PendingGrants = map[string]bool{"fable-only": true}
	if claims := LastCallClaims(Input{Now: testNow, Accounts: []Account{a}}); len(claims) != 1 || claims[0].GrantID != "full" {
		t.Fatalf("claims = %+v, want the full reset despite another grant's pending claim", claims)
	}
	a.PendingGrants["full"] = true
	if claims := LastCallClaims(Input{Now: testNow, Accounts: []Account{a}}); len(claims) != 0 {
		t.Fatalf("claims = %+v, want none: the grant's own claim is resent instead", claims)
	}
}

// A used-up account's expiring grant goes before a need claim that would draw
// on another account's grant that lasts: kept, it is worth only a last-call
// refill, while the lasting one can restore a whole later week.
func TestExpiringGrantPrecedesNeed(t *testing.T) {
	fleet := []Account{
		// a renews 5 hours after its grant ends, so the grant goes early.
		account("a", 100, 53*time.Hour, 0, weeklyGrant("expiring", testNow.Add(2*24*time.Hour))),
		account("b", 99, 5*24*time.Hour, 0, weeklyGrant("long-lived", testNow.Add(30*24*time.Hour))),
	}
	plan := Decide(Input{Now: testNow, Accounts: fleet, ClaudeDemandAt: testNow})
	if plan.Claim == nil || plan.Claim.AccountID != "a" || plan.Claim.GrantID != "expiring" || plan.Claim.Trigger != TriggerExpiry {
		t.Fatalf("claim = %+v, want the expiring grant on a before b's lasting one", plan.Claim)
	}
}

// The last call opens 20 minutes before a grant ends, not earlier.
func TestLastCallOpensTwentyMinutesBeforeTheEnd(t *testing.T) {
	ends := testNow.Add(20 * time.Minute)
	fleet := []Account{account("a", 60, 3*24*time.Hour, 0, weeklyGrant("full", ends))}
	if plan := Decide(Input{Now: ends.Add(-21 * time.Minute), Accounts: fleet}); plan.Claim != nil {
		t.Fatalf("claim = %+v, want none 21 minutes before the end", plan.Claim)
	}
	if plan := Decide(Input{Now: ends.Add(-19 * time.Minute), Accounts: fleet}); plan.Claim == nil || plan.Claim.Trigger != TriggerLastCall {
		t.Fatalf("claim = %+v, want the last call 19 minutes before the end", plan.Claim)
	}
}

// Immediate spend needs a fresh read of the full window.
func TestImmediateSpendIgnoresStaleFullUse(t *testing.T) {
	a := account("a", 100, 3*24*time.Hour, 0, weeklyGrant("full", testNow.Add(2*24*time.Hour)))
	a.Weekly.ObservedAt = testNow.Add(-2 * time.Hour)
	if plan := Decide(Input{Now: testNow, Accounts: []Account{a}}); plan.Claim != nil {
		t.Fatalf("claim = %+v, want none on a stale 100%% read", plan.Claim)
	}
}

// A grant claimed after the account's last read is not claimed again in its
// last call until a later read shows resets left.
func TestLastCallWaitsForAReadAfterAClaim(t *testing.T) {
	a := account("a", 60, 3*24*time.Hour, 0, weeklyGrant("full", testNow.Add(8*time.Minute)))
	a.GrantClaimedAt = map[string]time.Time{"full": testNow}
	if claims := LastCallClaims(Input{Now: testNow, Accounts: []Account{a}}); len(claims) != 0 {
		t.Fatalf("claims = %+v, want none on a read older than the claim", claims)
	}
	a.ObservedAt = testNow.Add(time.Second)
	if claims := LastCallClaims(Input{Now: testNow, Accounts: []Account{a}}); len(claims) != 1 {
		t.Fatalf("claims = %+v, want the grant once a later read lists it", claims)
	}
}

// A manual claim needs only what the provider requires, up to the grant's end.
func TestManualUsableIgnoresTheWindowNotTheProvider(t *testing.T) {
	g := weeklyGrant("full", testNow.Add(3*24*time.Hour))
	a := account("a", 10, 5*24*time.Hour, 0, g)
	a.Healthy = false
	if !ManualUsable(a, g, testNow) {
		t.Fatal("manual claim refused days before the end on an unhealthy account")
	}
	if LastCallUsable(a, g, testNow) {
		t.Fatal("last call open days before the end")
	}
	g.ResetsLeft = 0
	if ManualUsable(a, g, testNow) {
		t.Fatal("manual claim allowed with no resets left")
	}
	g.ResetsLeft = 1
	if ManualUsable(a, g, g.EndsAt) {
		t.Fatal("manual claim allowed at the grant's end")
	}
}

// Early expiry needs the window's own reading at the limit: a provider
// exhaustion flag on a read showing allowance open is not enough.
func TestEarlyExpiryNeedsAUsedUpReading(t *testing.T) {
	a := account("a", 60, 53*time.Hour, 0, weeklyGrant("full", testNow.Add(2*24*time.Hour)))
	a.Exhausted = []string{WindowWeekly}
	if plan := Decide(Input{Now: testNow, Accounts: []Account{a}}); plan.Claim != nil {
		t.Fatalf("claim = %+v, want none at 60%% used", plan.Claim)
	}
}

// An unknown weekly renewal never counts as renewing soon in Fable need.
func TestFableNeedIgnoresUnknownWeeklyRenewal(t *testing.T) {
	fleet := []Account{
		account("a", 50, 3*24*time.Hour, 100, fableGrant("fable", month())),
		account("b", 85, 3*24*time.Hour, 100, fableGrant("fable", month())),
	}
	fleet[1].Weekly.ResetAt = time.Time{}
	plan := Decide(Input{Now: testNow, Accounts: fleet, FableDemandAt: testNow})
	if plan.Claim == nil || plan.Claim.AccountID != "a" {
		t.Fatalf("claim = %+v, want a (most weekly left; b's weekly renewal is unknown)", plan.Claim)
	}
}
