package claudereset

import (
	"testing"
	"time"
)

// screenshotFleet is the 2026-12-10 situation: account 1 has 2% weekly left
// and renews in 5d 18h, account 2 is used up and only has a Fable grant that
// outlasts its renewal, account 3 is used up and renews in 19h. Both weekly
// grants end in 2h, before their accounts renew.
func screenshotFleet() []Account {
	ends := testNow.Add(2 * time.Hour)
	return []Account{
		account("one", 98, 5*24*time.Hour+18*time.Hour, 0, weeklyGrant("w1", ends), fableGrant("f1", month())),
		account("two", 100, 7*time.Hour, 0, fableGrant("f2", month())),
		account("three", 100, 19*time.Hour, 0, weeklyGrant("w3", ends), fableGrant("f3", month())),
	}
}

func TestExhaustedWaitsWhileAnyAllowanceIsOpen(t *testing.T) {
	plan := Decide(Input{Now: testNow, Accounts: screenshotFleet()})
	if plan.Claim != nil {
		t.Fatalf("claim = %+v, want none while account one still has 2%%", plan.Claim)
	}
}

func TestExhaustedSpendsOnTheAccountRenewingFirstWithoutDemand(t *testing.T) {
	fleet := screenshotFleet()
	fleet[0].Weekly.Used = 100
	plan := Decide(Input{Now: testNow, Accounts: fleet})
	if plan.Claim == nil || plan.Claim.AccountID != "three" || plan.Claim.GrantID != "w3" || plan.Claim.Trigger != TriggerExhausted || plan.Claim.Class != ClassWeekly {
		t.Fatalf("claim = %+v, want exhausted claim of w3 on three", plan.Claim)
	}
	if plan.Weekly.State != StateSpending {
		t.Fatalf("weekly scope = %+v, want spending", plan.Weekly)
	}
}

func TestExhaustedCountsRoundedZeroAsOut(t *testing.T) {
	fleet := screenshotFleet()
	fleet[0].Weekly.Used = 99.6
	fleet[2].Weekly.Used = 99.5
	plan := Decide(Input{Now: testNow, Accounts: fleet})
	if plan.Claim == nil || plan.Claim.AccountID != "three" || plan.Claim.Trigger != TriggerExhausted {
		t.Fatalf("claim = %+v, want exhausted claim on three", plan.Claim)
	}
	fleet[0].Weekly.Used = 99.4
	if plan := Decide(Input{Now: testNow, Accounts: fleet}); plan.Claim != nil {
		t.Fatalf("claim = %+v, want none with 0.6 points left", plan.Claim)
	}
}

func TestExhaustedKeepsAGrantThatOutlastsTheRenewal(t *testing.T) {
	fleet := screenshotFleet()
	fleet[0].Weekly.Used = 100
	// Account three now renews before its grant ends: the grant can clear the
	// next window instead, so it is kept. Account one still qualifies.
	fleet[2].Grants[0].EndsAt = testNow.Add(30 * time.Hour)
	plan := Decide(Input{Now: testNow, Accounts: fleet})
	if plan.Claim == nil || plan.Claim.AccountID != "one" || plan.Claim.GrantID != "w1" {
		t.Fatalf("claim = %+v, want w1 on one", plan.Claim)
	}
	fleet[0].Grants[0].EndsAt = testNow.Add(7 * 24 * time.Hour)
	if plan := Decide(Input{Now: testNow, Accounts: fleet}); plan.Claim != nil {
		t.Fatalf("claim = %+v, want none when every grant outlasts its renewal", plan.Claim)
	}
}

func TestExhaustedNeverSpendsFableGrants(t *testing.T) {
	fleet := screenshotFleet()
	fleet[0].Weekly.Used = 100
	for i := range fleet {
		fleet[i].Fable.ResetAt = testNow.Add(40 * 24 * time.Hour)
		fleet[i].Fable.Used = 100
	}
	fleet[0].Grants, fleet[2].Grants = fleet[0].Grants[1:], fleet[2].Grants[1:]
	if plan := Decide(Input{Now: testNow, Accounts: fleet}); plan.Claim != nil {
		t.Fatalf("claim = %+v, want no Fable grant spent", plan.Claim)
	}
}

func TestExhaustedNeedsFreshConfirmedEvidence(t *testing.T) {
	stale := screenshotFleet()
	stale[0].Weekly.Used = 100
	stale[1].Weekly.ObservedAt = testNow.Add(-time.Hour)
	if plan := Decide(Input{Now: testNow, Accounts: stale}); plan.Claim != nil {
		t.Fatalf("stale fleet member: claim = %+v, want none", plan.Claim)
	}
	staleTarget := screenshotFleet()
	staleTarget[0].Weekly.Used = 100
	staleTarget[0].Weekly.ObservedAt = testNow.Add(-time.Hour)
	if plan := Decide(Input{Now: testNow, Accounts: staleTarget}); plan.Claim != nil {
		t.Fatalf("stale account one: claim = %+v, want none", plan.Claim)
	}
	pending := screenshotFleet()
	pending[0].Weekly.Used = 100
	pending[2].Pending = true
	if plan := Decide(Input{Now: testNow, Accounts: pending}); plan.Claim != nil {
		t.Fatalf("pending: claim = %+v, want none while a reset may be restoring three", plan.Claim)
	}
	settling := screenshotFleet()
	settling[0].Weekly.Used = 100
	settling[2].LastClaimAt = testNow.Add(-30 * time.Second)
	if plan := Decide(Input{Now: testNow, Accounts: settling}); plan.Claim != nil {
		t.Fatalf("unconfirmed: claim = %+v, want none until a read shows the reset", plan.Claim)
	}
}

func TestExhaustedIgnoresAllowanceThatCannotServe(t *testing.T) {
	fleet := screenshotFleet()
	fleet[0].Healthy = false
	fleet[1].Weekly.Used = 50
	fleet[1].Session = Window{Known: true, Used: 100, ResetAt: testNow.Add(3 * time.Hour), ObservedAt: testNow.Add(-time.Minute)}
	plan := Decide(Input{Now: testNow, Accounts: fleet})
	if plan.Claim == nil || plan.Claim.AccountID != "three" || plan.Claim.Trigger != TriggerExhausted {
		t.Fatalf("claim = %+v, want three while one is unhealthy and two is 5-hour blocked", plan.Claim)
	}
}

func TestExhaustedSkipsAFullSessionTarget(t *testing.T) {
	fleet := screenshotFleet()
	fleet[0].Weekly.Used = 100
	fleet[2].Session = Window{Known: true, Used: 100, ResetAt: testNow.Add(10 * time.Minute), ObservedAt: testNow.Add(-time.Minute)}
	plan := Decide(Input{Now: testNow, Accounts: fleet})
	if plan.Claim == nil || plan.Claim.AccountID != "one" {
		t.Fatalf("claim = %+v, want one while three's 5-hour window is full", plan.Claim)
	}
}

func TestLastCallPrecedesExhausted(t *testing.T) {
	fleet := screenshotFleet()
	fleet[0].Weekly.Used = 100
	fleet[0].Grants[0].EndsAt = testNow.Add(10 * time.Minute)
	plan := Decide(Input{Now: testNow, Accounts: fleet})
	if plan.Claim == nil || plan.Claim.Trigger != TriggerLastCall || plan.Claim.AccountID != "one" {
		t.Fatalf("claim = %+v, want last call on one first", plan.Claim)
	}
}

func TestExhaustedTreatsARenewedWindowAsOpen(t *testing.T) {
	fleet := screenshotFleet()
	fleet[0].Weekly.Used = 100
	// Account two's fresh read still shows it used up, but its window renewed
	// a minute ago: it has a full week open, so no reset is spent.
	fleet[1].Weekly.ResetAt = testNow.Add(-time.Minute)
	if plan := Decide(Input{Now: testNow, Accounts: fleet}); plan.Claim != nil {
		t.Fatalf("claim = %+v, want none while account two has renewed", plan.Claim)
	}
}
