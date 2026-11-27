package accountpolicy

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func ledgerSnapshot(at time.Time, balance float64) Snapshot {
	b := balance
	return Snapshot{Identity: Identity{CredentialID: "codex-a", AccountID: "acct-a", Provider: "codex"}, ObservedAt: at, CreditBalance: &b}
}

func lotsOfKind(status CodexCreditsStatus, kind string) []CodexCreditLot {
	var out []CodexCreditLot
	for _, lot := range status.Lots {
		if lot.Kind == kind {
			out = append(out, lot)
		}
	}
	return out
}

func near(a, b float64) bool { return math.Abs(a-b) < 0.01 }

func TestCreditLedgerRecordsOpeningAndGrantsWithFIFORemaining(t *testing.T) {
	t0 := testTime()
	l := newCreditLedger()
	snaps := map[string]Snapshot{"codex-a": ledgerSnapshot(t0, 0)}
	if !l.observe(ledgerSnapshot(t0, 45000), nil, nil) {
		t.Fatal("first observation must record the opening balance")
	}
	l.observe(ledgerSnapshot(t0.Add(5*time.Minute), 44900), nil, nil)   // spending
	l.observe(ledgerSnapshot(t0.Add(7*time.Minute), 44950), nil, nil)   // small rise: no grant
	l.observe(ledgerSnapshot(t0.Add(10*time.Minute), 107450), nil, nil) // +62,500 grant

	status := l.status(snaps, t0.Add(time.Hour))
	opening, grants := lotsOfKind(status, CreditLotOpeningBalance), lotsOfKind(status, CreditLotBalanceGrant)
	if len(opening) != 1 || len(grants) != 1 {
		t.Fatalf("lots = %+v", status.Lots)
	}
	if opening[0].ExpirySource != CreditExpiryUnknown || opening[0].ExpiresAt != nil || opening[0].Status != "active" {
		t.Fatalf("opening lot = %+v", opening[0])
	}
	grant := grants[0]
	if !near(grant.Amount, 62500) || grant.ArrivedAfter == nil || !grant.ArrivedAfter.Equal(t0.Add(7*time.Minute)) {
		t.Fatalf("grant = %+v", grant)
	}
	// Dated by the earlier observation, so the estimate is never late.
	if want := t0.Add(7 * time.Minute).Add(30 * 24 * time.Hour); grant.ExpiresAt == nil || !grant.ExpiresAt.Equal(want) || grant.ExpirySource != CreditExpiryEstimate {
		t.Fatalf("grant expiry = %v %s, want %v estimate", grant.ExpiresAt, grant.ExpirySource, want)
	}
	// FIFO: the balance fills the newest lot first.
	if !near(grant.Remaining, 62500) || !near(opening[0].Remaining, 44950) {
		t.Fatalf("remaining grant=%v opening=%v", grant.Remaining, opening[0].Remaining)
	}
	account := status.Accounts["codex-a"]
	if account.NextExpiry == nil || account.NextExpiry.Source != CreditExpiryEstimate || !near(account.UnknownExpiry, 44950) {
		t.Fatalf("account = %+v", account)
	}
	// Oldest first: the 44,950 undated credits go before the grant, so all
	// 107,450 must be spent within the grant's ~29.96 days.
	if account.NeededBurnPerDay == nil || *account.NeededBurnPerDay < 3585 || *account.NeededBurnPerDay > 3587 {
		t.Fatalf("needed burn = %v", account.NeededBurnPerDay)
	}
	if status.Lots[0].ID != grant.ID {
		t.Fatal("lots must be newest arrival first")
	}

	// Spending drains the oldest lot first.
	l.observe(ledgerSnapshot(t0.Add(2*time.Hour), 70000), nil, nil)
	status = l.status(snaps, t0.Add(2*time.Hour))
	opening, grants = lotsOfKind(status, CreditLotOpeningBalance), lotsOfKind(status, CreditLotBalanceGrant)
	if !near(grants[0].Remaining, 62500) || !near(opening[0].Remaining, 7500) {
		t.Fatalf("after spending: grant=%v opening=%v", grants[0].Remaining, opening[0].Remaining)
	}
}

func TestCreditLedgerBurnProjectionAndDropDetection(t *testing.T) {
	t0 := testTime()
	l := newCreditLedger()
	l.observe(ledgerSnapshot(t0, 20000), nil, nil)
	expiry := t0.Add(12*time.Hour + 2*24*time.Hour)
	l.Lots[0].OperatorExpiresAt = &expiry
	for h := 1; h <= 12; h++ {
		l.observe(ledgerSnapshot(t0.Add(time.Duration(h)*time.Hour), 20000-float64(h)*100), nil, nil)
	}
	now := t0.Add(12 * time.Hour)
	status := l.status(map[string]Snapshot{"codex-a": ledgerSnapshot(now, 0)}, now)
	account := status.Accounts["codex-a"]
	if account.BurnPerDay == nil || !near(*account.BurnPerDay, 2400) || account.BurnWindowHours == nil || !near(*account.BurnWindowHours, 12) {
		t.Fatalf("burn = %v over %v", account.BurnPerDay, account.BurnWindowHours)
	}
	// 18,800 left, 2 days to expiry at 2,400/day: 4,800 used, 14,000 lost.
	if account.ProjectedUnused == nil || !near(*account.ProjectedUnused, 14000) {
		t.Fatalf("projected unused = %v", account.ProjectedUnused)
	}
	if account.NeededBurnPerDay == nil || !near(*account.NeededBurnPerDay, 9400) || !near(account.Expiring7d, 18800) {
		t.Fatalf("needed = %v expiring = %v", account.NeededBurnPerDay, account.Expiring7d)
	}
	if account.NextExpiry == nil || account.NextExpiry.Source != CreditExpiryOperator || account.NextExpiry.DaysLeft != 2 {
		t.Fatalf("next expiry = %+v", account.NextExpiry)
	}

	// The balance vanishes at the operator's expiry: a drop that matches it.
	gone := expiry.Add(5 * time.Minute)
	l.observe(ledgerSnapshot(gone, 300), nil, nil)
	status = l.status(map[string]Snapshot{"codex-a": ledgerSnapshot(gone, 0)}, gone)
	if len(status.Drops) != 1 || !status.Drops[0].ExpectedExpiry || !near(status.Drops[0].Amount, 18500) {
		t.Fatalf("drops = %+v", status.Drops)
	}
	// The drop is not spending.
	if burn := status.Accounts["codex-a"].BurnPerDay; burn != nil && *burn > 2400 {
		t.Fatalf("burn counted the drop: %v", *burn)
	}
}

func TestCreditLedgerResetCreditLifecycle(t *testing.T) {
	t0 := testTime()
	l := newCreditLedger()
	soon, later := t0.Add(2*24*time.Hour), t0.Add(20*24*time.Hour)
	snap := ledgerSnapshot(t0, 100)
	snap.InventoryObservedAt, snap.InventoryComplete = t0, true
	snap.Credits = []Credit{{ID: "r1", Type: "codex_rate_limits", Status: "available", Title: "Full reset", GrantedAt: t0.Add(-28 * 24 * time.Hour), ExpiresAt: &soon}, {ID: "r2", Type: "codex_rate_limits", Status: "available", GrantedAt: t0.Add(-10 * 24 * time.Hour), ExpiresAt: &later}, {ID: "r3", Type: "codex_rate_limits", Status: "available", GrantedAt: t0.Add(-time.Hour), ExpiresAt: &later}}
	l.observe(snap, nil, nil)
	status := l.status(map[string]Snapshot{"codex-a": snap}, t0)
	resets := lotsOfKind(status, CreditLotResetCredit)
	if len(resets) != 3 || resets[0].ExpirySource != CreditExpiryProvider || resets[0].Remaining != 1 {
		t.Fatalf("resets = %+v", resets)
	}
	summary := status.Accounts["codex-a"].ResetCredits
	if summary.Available != 3 || summary.Expiring7d != 1 || summary.NextExpiresAt == nil || !summary.NextExpiresAt.Equal(soon) {
		t.Fatalf("reset summary = %+v", summary)
	}

	// A partial inventory proves nothing.
	partial := ledgerSnapshot(t0.Add(time.Minute), 100)
	partial.InventoryObservedAt = partial.ObservedAt
	l.observe(partial, nil, nil)
	for _, lot := range l.Lots {
		if lot.Kind == CreditLotResetCredit && lot.Status != "available" {
			t.Fatalf("partial inventory changed %s to %s", lot.ProviderID, lot.Status)
		}
	}

	// Complete inventory without r1 (expired), r2 (redeemed by policy) and r3 (gone).
	after := soon.Add(time.Hour)
	empty := ledgerSnapshot(after, 100)
	empty.InventoryObservedAt, empty.InventoryComplete = after, true
	l.observe(empty, nil, func(id string) bool { return id == "r2" })
	got := map[string]string{}
	for _, lot := range l.Lots {
		got[lot.ProviderID] = lot.Status
	}
	if got["r1"] != "expired" || got["r2"] != "redeemed" || got["r3"] != "gone" {
		t.Fatalf("statuses = %v", got)
	}
	if status := l.status(map[string]Snapshot{"codex-a": empty}, after); status.Accounts["codex-a"].ResetCredits.Available != 0 {
		t.Fatalf("summary still counts settled resets: %+v", status.Accounts["codex-a"].ResetCredits)
	}
}

func TestCreditLedgerReassignedCredentialStartsOver(t *testing.T) {
	t0 := testTime()
	l := newCreditLedger()
	l.observe(ledgerSnapshot(t0, 5000), nil, nil)
	moved := ledgerSnapshot(t0.Add(time.Minute), 9000)
	moved.Identity.AccountID = "acct-b"
	l.observe(moved, nil, nil)
	status := l.status(map[string]Snapshot{"codex-a": moved}, t0.Add(time.Minute))
	if len(lotsOfKind(status, CreditLotBalanceGrant)) != 0 || len(lotsOfKind(status, CreditLotOpeningBalance)) != 1 || len(l.Lots) != 2 {
		t.Fatalf("a reassigned credential must open a new balance and hide the old one: %+v", status.Lots)
	}
	if account := status.Accounts["codex-a"]; !near(account.UnknownExpiry, 9000) {
		t.Fatalf("old account's lot counted: %+v", account)
	}
}

func TestCreditLedgerPersistsPatchesAndRejectsBadInput(t *testing.T) {
	now := testTime()
	snap := testSnapshot("a", 4)
	balance := 62000.0
	snap.CreditBalance = &balance
	snap.Promo = json.RawMessage(`{"title":"Launch bonus"}`)
	p := &fakeProvider{snapshots: map[string]Snapshot{"a": snap}}
	settings := DefaultSettings()
	settings.ObservationsEnabled = true
	service, opts := fixtureService(t, p, &now, settings)
	if _, err := os.Stat(filepath.Join(opts.Settings.StateDir, CreditLedgerFile)); !os.IsNotExist(err) {
		t.Fatalf("an instance without the owner lock must not write the ledger: %v", err)
	}
	if err := service.SetCodexGrantExpiryDays(30); err == nil {
		t.Fatal("an instance without the owner lock must reject ledger changes")
	}
	service.mu.Lock()
	service.owner = true
	service.mu.Unlock()

	status := service.CodexCredits()
	if !status.Available || len(status.Lots) != 1 || status.Lots[0].Kind != CreditLotOpeningBalance || string(status.Lots[0].Promo) != `{"title":"Launch bonus"}` {
		t.Fatalf("status = %+v", status)
	}
	lotID := status.Lots[0].ID
	if raw, _ := json.Marshal(service.state.Snapshots["a"]); strings.Contains(string(raw), "promo") {
		t.Fatal("promo must stay out of the policy snapshot")
	}

	// A grant arrives.
	now = now.Add(5 * time.Minute)
	p.mu.Lock()
	next := p.snapshots["a"]
	next.ObservedAt, next.InventoryObservedAt = now, now
	more := 124500.0
	next.CreditBalance = &more
	p.snapshots["a"] = next
	p.mu.Unlock()
	if err := service.Refresh(context.Background(), "a"); err != nil {
		t.Fatal(err)
	}
	if grants := lotsOfKind(service.CodexCredits(), CreditLotBalanceGrant); len(grants) != 1 || !near(grants[0].Amount, 62500) {
		t.Fatalf("grants = %+v", grants)
	}
	if _, err := os.Stat(filepath.Join(opts.Settings.StateDir, CreditLedgerFile)); err != nil {
		t.Fatalf("ledger not persisted: %v", err)
	}
	if raw, _ := os.ReadFile(filepath.Join(opts.Settings.StateDir, "state.json")); strings.Contains(string(raw), "promo") {
		t.Fatal("promo must stay out of state.json")
	}

	// Operator dates: arrival drives the estimate, an expiry overrides it.
	arrived := now.Add(-22 * 24 * time.Hour)
	if err := service.PatchCodexCreditLot(lotID, CreditLotPatch{SetArrivedAt: true, ArrivedAt: &arrived}); err != nil {
		t.Fatal(err)
	}
	if err := service.SetCodexGrantExpiryDays(31); err != nil {
		t.Fatal(err)
	}
	opening := lotsOfKind(service.CodexCredits(), CreditLotOpeningBalance)[0]
	if opening.ExpirySource != CreditExpiryEstimate || !opening.ExpiresAt.Equal(arrived.Add(31*24*time.Hour)) || !opening.ArrivedAt.Equal(arrived) {
		t.Fatalf("opening after arrival patch = %+v", opening)
	}
	expires := now.Add(3 * 24 * time.Hour)
	note := "Settings → Usage shows 3 Dec"
	if err := service.PatchCodexCreditLot(lotID, CreditLotPatch{SetExpiresAt: true, ExpiresAt: &expires, Note: &note}); err != nil {
		t.Fatal(err)
	}
	opening = lotsOfKind(service.CodexCredits(), CreditLotOpeningBalance)[0]
	if opening.ExpirySource != CreditExpiryOperator || !opening.ExpiresAt.Equal(expires) || opening.Note != note {
		t.Fatalf("opening after expiry patch = %+v", opening)
	}

	for name, err := range map[string]error{
		"unknown lot":    service.PatchCodexCreditLot("bal-missing", CreditLotPatch{Note: &note}),
		"future arrival": service.PatchCodexCreditLot(lotID, CreditLotPatch{SetArrivedAt: true, ArrivedAt: &expires}),
		"days too low":   service.SetCodexGrantExpiryDays(0),
		"days NaN":       service.SetCodexGrantExpiryDays(math.NaN()),
	} {
		if err == nil {
			t.Fatalf("%s: expected an error", name)
		}
	}

	// A restart reloads the ledger, including operator dates.
	restarted, err := NewService(opts)
	if err != nil {
		t.Fatal(err)
	}
	restarted.state.Snapshots = service.state.Snapshots
	reloaded := restarted.CodexCredits()
	if len(reloaded.Lots) != 2 || reloaded.GrantExpiryDays != 31 {
		t.Fatalf("reloaded = %+v", reloaded)
	}

	// An unreadable ledger is reported, never overwritten.
	path := filepath.Join(opts.Settings.StateDir, CreditLedgerFile)
	if err = os.WriteFile(path, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	broken, err := NewService(opts)
	if err != nil {
		t.Fatal(err)
	}
	if status := broken.CodexCredits(); status.Available || status.Reason != "journal_unavailable" {
		t.Fatalf("broken status = %+v", status)
	}
	broken.owner = true
	if err = broken.SetCodexGrantExpiryDays(30); err == nil {
		t.Fatal("an unavailable ledger must reject changes")
	}
	if data, _ := os.ReadFile(path); string(data) != "{broken" {
		t.Fatal("an unreadable ledger must not be overwritten")
	}
}

func TestCreditPromoKeepsOnlySmallObjects(t *testing.T) {
	for raw, keep := range map[string]bool{`null`: false, ``: false, `"text"`: false, `{"a":1}`: true, `{"a":}`: false} {
		if got := creditPromo(json.RawMessage(raw)) != nil; got != keep {
			t.Fatalf("creditPromo(%q) kept=%v", raw, got)
		}
	}
	big := `{"a":"` + strings.Repeat("x", maxCreditPromoBytes) + `"}`
	if creditPromo(json.RawMessage(big)) != nil {
		t.Fatal("oversized promo kept")
	}
}

// Twelve 5-minute polls spending 175 each fall 21% in one hour. Classified per
// poll, that is spend, not a drop.
func TestCreditLedgerHeavyHourIsSpendNotDrop(t *testing.T) {
	t0 := testTime()
	l := newCreditLedger()
	l.observe(ledgerSnapshot(t0, 10000), nil, nil)
	balance := 10000.0
	at := t0
	for i := 0; i < 12; i++ {
		at = at.Add(5 * time.Minute)
		balance -= 175
		l.observe(ledgerSnapshot(at, balance), nil, nil)
	}
	for h := 1; h <= 5; h++ {
		l.observe(ledgerSnapshot(at.Add(time.Duration(h)*time.Hour), balance), nil, nil)
	}
	now := at.Add(5 * time.Hour)
	status := l.status(map[string]Snapshot{"codex-a": ledgerSnapshot(now, 0)}, now)
	if len(status.Drops) != 0 {
		t.Fatalf("ordinary spend recorded as a drop: %+v", status.Drops)
	}
	burn := status.Accounts["codex-a"].BurnPerDay
	if burn == nil || !near(*burn, 2100/6.0*24) {
		t.Fatalf("burn = %v, want %v", burn, 2100/6.0*24)
	}
}

// Older undated credits are spent before newer dated ones, so the dated lot
// behind them can expire unused.
func TestCreditProjectionFollowsSpendingOrder(t *testing.T) {
	now := testTime()
	tomorrow := now.Add(24 * time.Hour)
	lots := []fifoCredits{{remaining: 7500}, {expiry: &tomorrow, source: CreditExpiryEstimate, remaining: 7500}}
	if unused := projectFIFO(lots, now, 7500.0/24); !near(unused, 7500) {
		t.Fatalf("projected unused = %v, want 7500", unused)
	}
	if needed, dated := neededFIFO(lots, now); !dated || !near(needed, 15000) {
		t.Fatalf("needed = %v, want 15000", needed)
	}
	if unused := projectFIFO(lots, now, 15000.0/24); !near(unused, 0) {
		t.Fatalf("at the needed rate nothing expires, got %v", unused)
	}
	if unused := projectFIFO(lots, now, 0); !near(unused, 7500) {
		t.Fatalf("without spending the dated lot expires, got %v", unused)
	}
}

// A redemption confirmed after the reset left the inventory still upgrades it.
func TestCreditLedgerLateConfirmationUpgradesGoneReset(t *testing.T) {
	t0 := testTime()
	later := t0.Add(20 * 24 * time.Hour)
	l := newCreditLedger()
	snap := ledgerSnapshot(t0, 100)
	snap.InventoryObservedAt, snap.InventoryComplete = t0, true
	snap.Credits = []Credit{{ID: "r1", Type: "codex_rate_limits", Status: "available", GrantedAt: t0.Add(-time.Hour), ExpiresAt: &later}}
	l.observe(snap, nil, nil)
	missing := ledgerSnapshot(t0.Add(time.Minute), 100)
	missing.InventoryObservedAt, missing.InventoryComplete = missing.ObservedAt, true
	l.observe(missing, nil, nil)
	if l.Lots[1].Status != "gone" {
		t.Fatalf("status = %s, want gone", l.Lots[1].Status)
	}
	confirmed := ledgerSnapshot(t0.Add(2*time.Minute), 100)
	confirmed.InventoryObservedAt, confirmed.InventoryComplete = confirmed.ObservedAt, true
	if !l.observe(confirmed, nil, func(id string) bool { return id == "r1" }) || l.Lots[1].Status != "redeemed" {
		t.Fatalf("status = %s, want redeemed", l.Lots[1].Status)
	}
}

// The view of a reassigned credential hides the previous account's drops.
func TestCreditLedgerHidesPreviousAccountDrops(t *testing.T) {
	t0 := testTime()
	l := newCreditLedger()
	l.observe(ledgerSnapshot(t0, 50000), nil, nil)
	l.observe(ledgerSnapshot(t0.Add(time.Minute), 1000), nil, nil)
	if len(l.Drops) != 1 {
		t.Fatalf("drops = %+v", l.Drops)
	}
	moved := ledgerSnapshot(t0.Add(2*time.Minute), 9000)
	moved.Identity.AccountID = "acct-b"
	l.observe(moved, nil, nil)
	if status := l.status(map[string]Snapshot{"codex-a": moved}, moved.ObservedAt); len(status.Drops) != 0 {
		t.Fatalf("previous account's drop shown: %+v", status.Drops)
	}
}

// Final-hour need uses the real time left; a confirmed redemption beats a
// stale listed row; every balance observation is checkpointed.
func TestCreditLedgerSecondReviewRegressions(t *testing.T) {
	now := testTime()
	soon := now.Add(30 * time.Minute)
	if needed, _ := neededFIFO([]fifoCredits{{expiry: &soon, remaining: 600}}, now); !near(needed, 28800) {
		t.Fatalf("final-hour needed = %v, want 28800", needed)
	}

	later := now.Add(20 * 24 * time.Hour)
	l := newCreditLedger()
	snap := ledgerSnapshot(now, 100)
	snap.InventoryObservedAt, snap.InventoryComplete = now, true
	snap.Credits = []Credit{{ID: "r1", Type: "codex_rate_limits", Status: "available", GrantedAt: now.Add(-time.Hour), ExpiresAt: &later}}
	l.observe(snap, nil, nil)
	stale := snap
	stale.ObservedAt, stale.InventoryObservedAt = now.Add(time.Minute), now.Add(time.Minute)
	l.observe(stale, nil, func(id string) bool { return id == "r1" })
	if l.Lots[1].Status != "redeemed" {
		t.Fatalf("stale available row overwrote the confirmed redemption: %s", l.Lots[1].Status)
	}

	if !l.observe(ledgerSnapshot(now.Add(2*time.Minute), 90), nil, nil) || !l.Accounts["codex-a"].ObservedAt.Equal(now.Add(2*time.Minute)) {
		t.Fatal("every balance observation must be checkpointed")
	}
}
