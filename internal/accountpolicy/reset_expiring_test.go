package accountpolicy

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"
)

// stampLikeProvider dates a snapshot the way CodexClient.Discover does: usage
// is read first and the credit inventory a moment later.
func stampLikeProvider(s *Snapshot, now time.Time) {
	usage := now.Add(-time.Second)
	s.ObservedAt = usage
	s.InventoryObservedAt = usage.Add(500 * time.Millisecond)
	for i := range s.Buckets {
		s.Buckets[i].ObservedAt = usage
	}
}

func dropCredit(s *Snapshot, id string) {
	s.Credits = slices.DeleteFunc(s.Credits, func(c Credit) bool { return c.ID == id })
	s.AvailableCredits = len(s.Credits)
}

func TestRedemptionConfirmsWhenInventoryIsReadAfterUsage(t *testing.T) {
	now := testTime()
	b := testSnapshot("b", 7)
	expiry := now.Add(time.Hour)
	b.Credits = []Credit{testCredit("credit", &expiry)}
	b.AvailableCredits = 1
	b.Buckets[1].UsedPercent = 100
	stampLikeProvider(&b, now)
	p := &fakeProvider{snapshots: map[string]Snapshot{"b": b}}
	p.consume = func(Identity, string, string) (ConsumeResult, error) {
		next := p.snapshots["b"]
		dropCredit(&next, "credit")
		next.Buckets[1].UsedPercent = 0
		p.snapshots["b"] = next
		return ConsumeResult{Code: "reset", WindowsReset: 1}, nil
	}
	settings := DefaultSettings()
	settings.Enabled = true
	s, _ := fixtureService(t, p, &now, settings)
	op, err := s.Redeem(context.Background(), "b", "credit")
	if err != nil || op.State != "confirmed" {
		t.Fatalf("a reset read back with inventory after usage stayed open: %+v %v", op, err)
	}
}

// Production state on 2026-12-07: an old redemption answered already_redeemed
// stayed open for weeks and held back the account's next expiring credit.
func TestStuckAlreadyRedeemedOperationFreesTheExpiringCredit(t *testing.T) {
	now := testTime()
	expiring := now.Add(2 * time.Hour)
	later := now.Add(19 * 24 * time.Hour)
	b := testSnapshot("b", 7)
	b.Buckets[1].UsedPercent = 22
	b.Credits = []Credit{testCredit("old", nil), testCredit("expiring", &expiring), testCredit("later", &later)}
	b.AvailableCredits = 3
	stampLikeProvider(&b, now)
	p := &fakeProvider{snapshots: map[string]Snapshot{"b": b}}
	p.consume = func(Identity, string, string) (ConsumeResult, error) {
		return ConsumeResult{}, errors.New("lost response")
	}
	settings := DefaultSettings()
	settings.Enabled = true
	settings.Automation = "auto_expiring"
	s, _ := fixtureService(t, p, &now, settings)
	if op, _ := s.Redeem(context.Background(), "b", "old"); op.State != "outcome_unknown" {
		t.Fatalf("setup: %+v", op)
	}

	// The provider spent "old" and now reports the request as already redeemed.
	advance := func(to time.Time) {
		t.Helper()
		now = to
		p.mu.Lock()
		next := p.snapshots["b"]
		stampLikeProvider(&next, now)
		p.snapshots["b"] = next
		p.mu.Unlock()
		if err := s.Refresh(context.Background(), ""); err != nil {
			t.Fatal(err)
		}
	}
	p.mu.Lock()
	next := p.snapshots["b"]
	dropCredit(&next, "old")
	p.snapshots["b"] = next
	p.consume = func(_ Identity, _ string, credit string) (ConsumeResult, error) {
		if credit == "old" {
			return ConsumeResult{Code: "already_redeemed"}, nil
		}
		next := p.snapshots["b"]
		dropCredit(&next, credit)
		next.Buckets[1].UsedPercent = 0
		p.snapshots["b"] = next
		return ConsumeResult{Code: "reset", WindowsReset: 1}, nil
	}
	p.mu.Unlock()
	advance(now.Add(time.Minute))
	_ = s.Tick(context.Background())
	if ops := s.Operations(); len(ops) != 1 || ops[0].State != "confirmed" {
		t.Fatalf("already redeemed operation was not settled: %+v", ops)
	}
	if slices.Contains(p.credits, "expiring") {
		t.Fatal("spent a partly used account's credit before its expiry guard")
	}

	advance(expiring.Add(-9 * time.Minute))
	_ = s.Tick(context.Background())
	if !slices.Contains(p.credits, "expiring") {
		t.Fatalf("expiring credit was held back by the earlier reset: credits %v ops %+v", p.credits, s.Operations())
	}
	if slices.Contains(p.credits, "later") {
		t.Fatal("spent a credit that is not expiring")
	}
}

func TestRejectedTokenDuringConsumeStaysRetryable(t *testing.T) {
	for _, code := range []string{"authentication_rejected", "automatic_writes_disabled"} {
		t.Run(code, func(t *testing.T) {
			now := testTime()
			expiry := now.Add(5 * time.Minute)
			b := testSnapshot("b", 7)
			b.Credits = []Credit{testCredit("credit", &expiry)}
			b.AvailableCredits = 1
			stampLikeProvider(&b, now)
			p := &fakeProvider{snapshots: map[string]Snapshot{"b": b}}
			p.consume = func(Identity, string, string) (ConsumeResult, error) {
				return ConsumeResult{}, &CodexError{Code: code, StatusCode: 403}
			}
			settings := DefaultSettings()
			settings.Enabled = true
			settings.Automation = "auto_expiring"
			s, _ := fixtureService(t, p, &now, settings)
			_ = s.Tick(context.Background())
			if len(p.credits) != 1 {
				t.Fatalf("expiring credit not attempted: %v", p.credits)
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
			_ = s.Tick(context.Background())
			if snap, _ := s.Snapshot("b"); snap.WritesDisabled {
				t.Fatalf("a transient failure latched writes off: %q", snap.LastError)
			}
			if ops := s.Operations(); len(ops) != 1 || ops[0].State != "confirmed" || len(p.credits) != 2 {
				t.Fatalf("retry after %s: credits %v ops %+v", code, p.credits, ops)
			}
		})
	}
}

// An operation that never resolves must not cost the account's next credit at
// its expiry, and a lost answer for that credit is retried at the usual pace.
func TestOpenOperationNeverHoldsBackAnExpiringCredit(t *testing.T) {
	now := testTime()
	expiring := now.Add(2 * time.Hour)
	b := testSnapshot("b", 7)
	b.Buckets[1].UsedPercent = 22
	b.Credits = []Credit{testCredit("stuck", nil), testCredit("expiring", &expiring)}
	b.AvailableCredits = 2
	stampLikeProvider(&b, now)
	p := &fakeProvider{snapshots: map[string]Snapshot{"b": b}}
	sent := map[string]int{}
	lose := map[string]bool{"stuck": true, "expiring": true}
	p.consume = func(_ Identity, _ string, credit string) (ConsumeResult, error) {
		sent[credit]++
		if lose[credit] {
			return ConsumeResult{}, errors.New("lost response")
		}
		next := p.snapshots["b"]
		dropCredit(&next, credit)
		next.Buckets[1].UsedPercent = 0
		p.snapshots["b"] = next
		return ConsumeResult{Code: "reset", WindowsReset: 1}, nil
	}
	settings := DefaultSettings()
	settings.Enabled = true
	settings.Automation = "auto_expiring"
	s, _ := fixtureService(t, p, &now, settings)
	if op, _ := s.Redeem(context.Background(), "b", "stuck"); op.State != "outcome_unknown" {
		t.Fatalf("setup: %+v", op)
	}
	advance := func(to time.Time) {
		t.Helper()
		now = to
		p.mu.Lock()
		next := p.snapshots["b"]
		stampLikeProvider(&next, now)
		p.snapshots["b"] = next
		p.mu.Unlock()
		if err := s.Refresh(context.Background(), ""); err != nil {
			t.Fatal(err)
		}
		_ = s.Tick(context.Background())
	}
	advance(now.Add(time.Minute))
	if sent["expiring"] != 0 {
		t.Fatal("an open operation let a credit outside its expiry guard through")
	}
	advance(expiring.Add(-9 * time.Minute))
	if sent["expiring"] != 1 {
		t.Fatalf("expiring credit held back by another credit's open operation: %v", sent)
	}
	advance(now.Add(time.Second))
	if sent["expiring"] != 1 {
		t.Fatalf("a lost answer was resent before its retry delay: %v", sent)
	}
	lose["expiring"] = false
	advance(now.Add(time.Minute))
	if sent["expiring"] != 2 {
		t.Fatalf("lost answer not retried: %v", sent)
	}
	for _, op := range s.Operations() {
		if op.CreditID == "expiring" && op.State != "confirmed" {
			t.Fatalf("expiring credit op = %+v", op)
		}
	}
}

// A lost answer whose credit then expires unused, followed by a natural
// renewal, is not a confirmed reset: the operation is closed as expired.
func TestExpiredCreditAndNaturalRenewalAreNotConfirmed(t *testing.T) {
	now := testTime()
	expiry := now.Add(5 * time.Minute)
	b := testSnapshot("b", 7)
	b.Buckets[1].UsedPercent = 100
	b.Credits = []Credit{testCredit("credit", &expiry)}
	b.AvailableCredits = 1
	stampLikeProvider(&b, now)
	p := &fakeProvider{snapshots: map[string]Snapshot{"b": b}}
	p.consume = func(Identity, string, string) (ConsumeResult, error) {
		return ConsumeResult{}, errors.New("provider unreachable")
	}
	settings := DefaultSettings()
	settings.Enabled = true
	s, _ := fixtureService(t, p, &now, settings)
	if op, _ := s.Redeem(context.Background(), "b", "credit"); op.State != "outcome_unknown" {
		t.Fatalf("setup: %+v", op)
	}
	// The credit expires unused and the weekly window renews on its own.
	now = expiry.Add(time.Hour)
	next := p.snapshots["b"]
	dropCredit(&next, "credit")
	next.Buckets[1].UsedPercent = 3
	next.Buckets[1].ResetAt = now.Add(7 * 24 * time.Hour)
	stampLikeProvider(&next, now)
	p.snapshots["b"] = next
	if err := s.Refresh(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	if op := s.Operations()[0]; op.State == "confirmed" {
		t.Fatalf("an expired credit was confirmed as redeemed: %+v", op)
	}
	op, _ := s.Redeem(context.Background(), "b", "credit")
	if op.State != "expired" || len(p.requests) != 1 {
		t.Fatalf("open operation of an expired credit: %+v, %d writes", op, len(p.requests))
	}
}
