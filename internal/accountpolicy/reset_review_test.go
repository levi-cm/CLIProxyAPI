package accountpolicy

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"
)

// Regressions found by an adversarial review of the expiring-credit fixes.

func reviewSettings() Settings {
	s := DefaultSettings()
	s.Enabled = true
	s.Automation = "auto_expiring"
	return s
}

func TestConfirmedCreditIsNeverSentUnderANewRequestID(t *testing.T) {
	now := testTime()
	expiry := now.Add(5 * time.Minute)
	b := testSnapshot("b", 7)
	b.Credits = []Credit{testCredit("credit", &expiry)}
	b.AvailableCredits = 1
	p := &fakeProvider{snapshots: map[string]Snapshot{"b": b}}
	p.consume = func(_ Identity, _ string, credit string) (ConsumeResult, error) {
		next := p.snapshots["b"]
		dropCredit(&next, credit)
		for i := range next.Buckets {
			next.Buckets[i].UsedPercent = 0
		}
		p.snapshots["b"] = next
		return ConsumeResult{Code: "reset", WindowsReset: 1}, nil
	}
	s, _ := fixtureService(t, p, &now, reviewSettings())
	if op, err := s.Redeem(context.Background(), "b", "credit"); err != nil || op.State != "confirmed" {
		t.Fatalf("setup %s %v", op.State, err)
	}
	// A stale inventory response resurrects the already consumed credit, while new work uses 1%.
	now = now.Add(time.Second)
	next := p.snapshots["b"]
	next.Credits = []Credit{testCredit("credit", &expiry)}
	next.AvailableCredits = 1
	next.Buckets[1].UsedPercent = 1
	stampLikeProvider(&next, now)
	next.ObservedAt = now
	next.InventoryObservedAt = now
	p.snapshots["b"] = next
	if err := s.Refresh(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	_ = s.Tick(context.Background())
	if len(p.requests) != 1 {
		t.Fatalf("confirmed credit submitted again: %d requests, distinct UUID=%v", len(p.requests), p.requests[0] != p.requests[1])
	}
}

func TestOpenOperationBypassUsesTheFreshExpiry(t *testing.T) {
	now := testTime()
	expiry := now.Add(5 * time.Minute)
	extended := now.Add(2 * time.Hour)
	b := testSnapshot("b", 7)
	b.Credits = []Credit{testCredit("old", nil), testCredit("new", &expiry)}
	b.AvailableCredits = 2
	p := &fakeProvider{snapshots: map[string]Snapshot{"b": b}}
	p.consume = func(_ Identity, _ string, _ string) (ConsumeResult, error) {
		return ConsumeResult{}, errors.New("lost response")
	}
	s, _ := fixtureService(t, p, &now, reviewSettings())
	if op, _ := s.Redeem(context.Background(), "b", "old"); op.State != "outcome_unknown" {
		t.Fatal(op.State)
	}
	// Inventory changes after the cached expiry decision but before write preparation.
	next := p.snapshots["b"]
	next.Credits = []Credit{testCredit("old", nil), testCredit("new", &extended)}
	p.snapshots["b"] = next
	_ = s.Tick(context.Background())
	if slices.Contains(p.credits, "new") {
		t.Fatalf("submitted a credit outside the expiry guard at 40%% usage: %v", p.credits)
	}
}

func TestEveryOpenOperationIsRetriedEvenWhenItsCreditIsGone(t *testing.T) {
	now := testTime()
	expiry := now.Add(5 * time.Minute)
	b := testSnapshot("b", 7)
	b.Credits = []Credit{testCredit("old", nil), testCredit("new", &expiry)}
	b.AvailableCredits = 2
	p := &fakeProvider{snapshots: map[string]Snapshot{"b": b}}
	attempts := 0
	p.consume = func(_ Identity, _ string, credit string) (ConsumeResult, error) {
		if credit == "new" {
			attempts++
			if attempts > 1 {
				return ConsumeResult{Code: "already_redeemed"}, nil
			}
			next := p.snapshots["b"]
			dropCredit(&next, "new")
			p.snapshots["b"] = next
		}
		return ConsumeResult{}, errors.New("lost response")
	}
	s, _ := fixtureService(t, p, &now, reviewSettings())
	if op, _ := s.Redeem(context.Background(), "b", "old"); op.State != "outcome_unknown" {
		t.Fatal(op.State)
	}
	_ = s.Tick(context.Background())
	if attempts != 1 {
		t.Fatalf("setup: %d attempts", attempts)
	}
	for i := 0; i < 3; i++ {
		now = now.Add(time.Minute)
		next := p.snapshots["b"]
		stampLikeProvider(&next, now)
		p.snapshots["b"] = next
		if err := s.Refresh(context.Background(), ""); err != nil {
			t.Fatal(err)
		}
		_ = s.Tick(context.Background())
	}
	if attempts != 2 {
		t.Fatalf("secondary absent operation never retried: %v", p.credits)
	}
}

func TestRefreshEveryTickCannotStarveADueCredit(t *testing.T) {
	now := testTime()
	expiry := now.Add(5 * time.Minute)
	b := testSnapshot("b", 7)
	b.Credits = []Credit{testCredit("credit", &expiry)}
	b.AvailableCredits = 1
	p := &fakeProvider{snapshots: map[string]Snapshot{"b": b}}
	s, _ := fixtureService(t, p, &now, reviewSettings())
	p.discover = func(_ Identity) (Snapshot, error) {
		now = now.Add(200 * time.Millisecond)
		next := p.snapshots["b"]
		next.ObservedAt = now.Add(-100 * time.Millisecond)
		next.InventoryObservedAt = now
		for i := range next.Buckets {
			next.Buckets[i].ObservedAt = next.ObservedAt
		}
		p.snapshots["b"] = next
		return next, nil
	}
	for now.Before(expiry) {
		s.RequestRefresh("b")
		_ = s.Tick(context.Background())
		now = now.Add(30 * time.Second)
	}
	if len(p.requests) == 0 {
		t.Fatal("due credit expired without a provider consume despite usage and complete continuously refreshed inventory")
	}
}

// An open op holds back a credit that the early-expiring rule would spend.
// Counts provider discoveries over 120 one-second ticks.
func TestHeldBackCreditDoesNotHitTheProvider(t *testing.T) {
	now := testTime()
	later := now.Add(3 * 24 * time.Hour)
	b := testSnapshot("b", 7)
	f := false
	b.Buckets[1].UsedPercent = 100
	b.Buckets[1].Allowed = &f
	b.Credits = []Credit{testCredit("stuck", nil), testCredit("later", &later)}
	b.AvailableCredits = 2
	stampLikeProvider(&b, now)
	p := &fakeProvider{snapshots: map[string]Snapshot{"b": b}}
	discovers := 0
	p.discover = func(id Identity) (Snapshot, error) {
		discovers++
		return p.snapshots[id.CredentialID], nil
	}
	p.consume = func(Identity, string, string) (ConsumeResult, error) {
		return ConsumeResult{}, &CodexError{Code: "rate_limited", StatusCode: 429, RetryAfter: time.Hour}
	}
	settings := DefaultSettings()
	settings.Enabled = true
	settings.Automation = "auto_expiring"
	s, _ := fixtureService(t, p, &now, settings)
	if op, _ := s.Redeem(context.Background(), "b", "stuck"); op.State != "outcome_unknown" {
		t.Fatalf("setup %+v", op)
	}
	start := now
	base := discovers
	for i := 1; i <= 120; i++ {
		now = start.Add(time.Duration(i) * time.Second)
		p.mu.Lock()
		n := p.snapshots["b"]
		stampLikeProvider(&n, now)
		p.snapshots["b"] = n
		p.mu.Unlock()
		_ = s.Tick(context.Background())
	}
	if discovers-base > 4 {
		t.Errorf("held-back credit drives provider discovery every tick: %d", discovers-base)
	}
}

// A credit is spent in its expiry guard only if the account has usage to
// clear: a reset at 0% gives nothing back.
func TestExpiringCreditNeedsUsageToSpend(t *testing.T) {
	now := testTime()
	expiry := now.Add(5 * time.Minute)
	b := testSnapshot("b", 7)
	for i := range b.Buckets {
		b.Buckets[i].UsedPercent = 0
	}
	b.Credits = []Credit{testCredit("credit", &expiry)}
	b.AvailableCredits = 1
	stampLikeProvider(&b, now)
	p := &fakeProvider{snapshots: map[string]Snapshot{"b": b}}
	settings := DefaultSettings()
	settings.Enabled = true
	settings.Automation = "auto_expiring"
	s, _ := fixtureService(t, p, &now, settings)
	_ = s.Tick(context.Background())
	if len(p.credits) != 0 {
		t.Fatalf("spent a credit on an unused account: %v", p.credits)
	}
}

// already_redeemed confirms only on a complete inventory.
func TestAlreadyRedeemedNeedsACompleteInventory(t *testing.T) {
	now := testTime()
	expiry := now.Add(time.Hour)
	b := testSnapshot("b", 7)
	b.Credits = []Credit{testCredit("credit", &expiry)}
	b.AvailableCredits = 1
	stampLikeProvider(&b, now)
	op := Operation{CreditID: "credit", Result: "already_redeemed", Before: &b}
	after := b
	after.Credits = nil
	after.AvailableCredits = 0
	after.InventoryComplete = false
	if confirmedRecovery(op, after) {
		t.Fatal("confirmed on an incomplete inventory")
	}
	after.InventoryComplete = true
	if !confirmedRecovery(op, after) {
		t.Fatal("not confirmed on a complete inventory without the credit")
	}
}

// An open operation closes as expired only on a complete inventory that no
// longer offers its credit and does not list it as redeemed.
func TestExpiredOpenNeedsEvidence(t *testing.T) {
	now := testTime()
	expiry := now.Add(-time.Minute)
	b := testSnapshot("b", 7)
	b.Credits = []Credit{testCredit("credit", &expiry)}
	op := Operation{CreditID: "credit", Before: &b}
	after := b
	if expiredOpen(op, after, now) {
		t.Fatal("closed while the credit is still offered")
	}
	after.Credits = []Credit{testCredit("credit", &expiry)}
	after.Credits[0].Status = "redeemed"
	if expiredOpen(op, after, now) {
		t.Fatal("closed a credit listed as redeemed; the resend must settle it")
	}
	after.Credits = nil
	after.InventoryComplete = false
	if expiredOpen(op, after, now) {
		t.Fatal("closed on an incomplete inventory")
	}
	after.InventoryComplete = true
	if !expiredOpen(op, after, now) {
		t.Fatal("not closed on a complete inventory without the credit")
	}
}

// A write failure that a discovery reported during a consume clears after a
// clean discovery, so one glitch never stops every later credit.
func TestWriteFailureLatchClearsAfterACleanDiscovery(t *testing.T) {
	now := testTime()
	expiry := now.Add(5 * time.Minute)
	b := testSnapshot("b", 7)
	b.Credits = []Credit{testCredit("credit", &expiry)}
	b.AvailableCredits = 1
	stampLikeProvider(&b, now)
	p := &fakeProvider{snapshots: map[string]Snapshot{"b": b}}
	p.consume = func(Identity, string, string) (ConsumeResult, error) {
		return ConsumeResult{}, &CodexError{Code: "usage_schema_changed"}
	}
	settings := DefaultSettings()
	settings.Enabled = true
	settings.Automation = "auto_expiring"
	s, _ := fixtureService(t, p, &now, settings)
	_ = s.Tick(context.Background())
	if snap, _ := s.Snapshot("b"); !snap.WritesDisabled {
		t.Fatal("setup: the schema failure did not pause writes")
	}
	p.mu.Lock()
	p.consume = func(Identity, string, string) (ConsumeResult, error) {
		next := p.snapshots["b"]
		dropCredit(&next, "credit")
		next.Buckets[1].UsedPercent = 0
		p.snapshots["b"] = next
		return ConsumeResult{Code: "reset", WindowsReset: 1}, nil
	}
	next := p.snapshots["b"]
	now = now.Add(time.Minute)
	stampLikeProvider(&next, now)
	p.snapshots["b"] = next
	p.mu.Unlock()
	if err := s.Refresh(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	if snap, _ := s.Snapshot("b"); snap.WritesDisabled {
		t.Fatalf("a clean discovery left writes paused: %q", snap.LastError)
	}
	_ = s.Tick(context.Background())
	if ops := s.Operations(); len(ops) != 1 || ops[0].State != "confirmed" {
		t.Fatalf("credit not redeemed after the latch cleared: %+v", ops)
	}
}

// Regressions found by the final review.

func TestResendThatResetsTheAccountDefersOtherCredits(t *testing.T) {
	now := testTime()
	expiry := now.Add(5 * time.Minute)
	b := testSnapshot("b", 7)
	b.Credits = []Credit{testCredit("old", nil), testCredit("expiring", &expiry)}
	b.AvailableCredits = 2
	p := &fakeProvider{snapshots: map[string]Snapshot{"b": b}}
	p.consume = func(Identity, string, string) (ConsumeResult, error) { return ConsumeResult{}, errors.New("lost") }
	s, _ := fixtureService(t, p, &now, reviewSettings())
	if op, _ := s.Redeem(context.Background(), "b", "old"); op.State != "outcome_unknown" {
		t.Fatal(op.State)
	}
	now = now.Add(time.Minute)
	next := p.snapshots["b"]
	stampLikeProvider(&next, now)
	p.snapshots["b"] = next
	p.consume = func(_ Identity, _ string, id string) (ConsumeResult, error) {
		next := p.snapshots["b"]
		dropCredit(&next, id)
		for i := range next.Buckets {
			next.Buckets[i].UsedPercent = 0
		}
		p.snapshots["b"] = next
		return ConsumeResult{Code: "reset", WindowsReset: 1}, nil
	}
	if err := s.Refresh(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	_ = s.Tick(context.Background())
	if len(p.credits) != 2 {
		t.Fatalf("sent %v; expiring credit must wait until new usage accrues", p.credits)
	}
}

func TestExpiryStraddledBySplitReadDoesNotConfirm(t *testing.T) {
	now := testTime()
	expiry := now.Add(time.Minute)
	b := testSnapshot("b", 7)
	b.Buckets[1].UsedPercent = 100
	b.Buckets[1].ResetAt = expiry.Add(-time.Second)
	b.Credits = []Credit{testCredit("c", &expiry)}
	op := Operation{CreditID: "c", Before: &b, State: "outcome_unknown"}
	after := clone(b)
	after.ObservedAt = expiry.Add(-500 * time.Millisecond)
	after.InventoryObservedAt = expiry.Add(500 * time.Millisecond)
	after.Buckets[1].ObservedAt = after.ObservedAt
	after.Buckets[1].UsedPercent = 0
	after.Buckets[1].ResetAt = expiry.Add(7 * 24 * time.Hour)
	dropCredit(&after, "c")
	if confirmedRecovery(op, after) {
		t.Fatal("natural renewal and inventory expiry on opposite sides of the expiry boundary falsely confirmed")
	}
}

// A confirmed credit that a lagging inventory still lists is skipped by the
// tick itself, so it neither reaches the provider nor holds back the
// account's other credits.
func TestConfirmedCreditStillListedDoesNotHoldBackOthers(t *testing.T) {
	now := testTime()
	first := now.Add(4 * time.Minute)
	second := now.Add(5 * time.Minute)
	b := testSnapshot("b", 7)
	b.Credits = []Credit{testCredit("first", &first), testCredit("second", &second)}
	b.AvailableCredits = 2
	stampLikeProvider(&b, now)
	p := &fakeProvider{snapshots: map[string]Snapshot{"b": b}}
	p.consume = func(_ Identity, _ string, credit string) (ConsumeResult, error) {
		next := p.snapshots["b"]
		if credit == "first" {
			dropCredit(&next, credit)
			next.Buckets[1].UsedPercent = 0
		}
		p.snapshots["b"] = next
		return ConsumeResult{Code: "reset", WindowsReset: 1}, nil
	}
	s, _ := fixtureService(t, p, &now, reviewSettings())
	if op, err := s.Redeem(context.Background(), "b", "first"); err != nil || op.State != "confirmed" {
		t.Fatalf("setup %+v %v", op, err)
	}
	// The inventory lags and lists "first" again; new usage accrued.
	now = now.Add(time.Second)
	next := p.snapshots["b"]
	next.Credits = []Credit{testCredit("first", &first), testCredit("second", &second)}
	next.AvailableCredits = 2
	next.Buckets[1].UsedPercent = 5
	stampLikeProvider(&next, now)
	p.snapshots["b"] = next
	if err := s.Refresh(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	_ = s.Tick(context.Background())
	if len(p.credits) != 2 || p.credits[1] != "second" {
		t.Fatalf("credits sent %v, want the second credit after the confirmed first", p.credits)
	}
}

// Regressions found by the delta confirmation.

func TestResendReloadRechecksHold(t *testing.T) {
	now := testTime()
	expiry := now.Add(5 * time.Minute)
	b := testSnapshot("b", 7)
	b.Credits = []Credit{testCredit("old", nil), testCredit("expiring", &expiry)}
	b.AvailableCredits = 2
	p := &fakeProvider{snapshots: map[string]Snapshot{"b": b}}
	p.consume = func(Identity, string, string) (ConsumeResult, error) { return ConsumeResult{}, errors.New("lost") }
	s, _ := fixtureService(t, p, &now, reviewSettings())
	if op, _ := s.Redeem(context.Background(), "b", "old"); op.State != "outcome_unknown" {
		t.Fatal(op.State)
	}
	now = now.Add(time.Minute)
	next := p.snapshots["b"]
	stampLikeProvider(&next, now)
	p.snapshots["b"] = next
	var holdErr error
	p.consume = func(_ Identity, _ string, credit string) (ConsumeResult, error) {
		if credit == "old" {
			holdErr = s.MergeSettings(func(settings Settings) (Settings, error) {
				settings.Accounts["b"] = AccountControl{Hold: true}
				return settings, nil
			})
		}
		return ConsumeResult{Code: "nothing_to_reset"}, nil
	}
	if err := s.Refresh(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	_ = s.Tick(context.Background())
	if holdErr != nil || !s.Held("b") {
		t.Fatalf("hold setup failed: %v", holdErr)
	}
	if len(p.credits) != 2 {
		t.Fatalf("provider submissions after hold: %v", p.credits)
	}
}

func TestResendReloadKeepsDueCreditWithNewUsage(t *testing.T) {
	now := testTime()
	expiry := now.Add(5 * time.Minute)
	b := testSnapshot("b", 7)
	b.Credits = []Credit{testCredit("old", nil), testCredit("expiring", &expiry)}
	b.AvailableCredits = 2
	p := &fakeProvider{snapshots: map[string]Snapshot{"b": b}}
	p.consume = func(Identity, string, string) (ConsumeResult, error) { return ConsumeResult{}, errors.New("lost") }
	s, _ := fixtureService(t, p, &now, reviewSettings())
	if op, _ := s.Redeem(context.Background(), "b", "old"); op.State != "outcome_unknown" {
		t.Fatal(op.State)
	}
	now = now.Add(time.Minute)
	next := p.snapshots["b"]
	stampLikeProvider(&next, now)
	p.snapshots["b"] = next
	p.consume = func(_ Identity, _ string, credit string) (ConsumeResult, error) {
		next := p.snapshots["b"]
		dropCredit(&next, credit)
		for i := range next.Buckets {
			next.Buckets[i].UsedPercent = 1
		}
		p.snapshots["b"] = next
		return ConsumeResult{Code: "reset", WindowsReset: 1}, nil
	}
	if err := s.Refresh(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	_ = s.Tick(context.Background())
	if len(p.credits) != 3 || p.credits[2] != "expiring" || p.requests[0] != p.requests[1] {
		t.Fatalf("unexpected submissions %v", p.credits)
	}
}
