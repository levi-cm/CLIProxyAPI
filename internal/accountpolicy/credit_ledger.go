package accountpolicy

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	log "github.com/sirupsen/logrus"
)

// CreditLedgerFile is the Codex credit ledger inside the policy state
// directory. It is kept apart from state.json so older builds ignore it and a
// rollback neither drops nor rewrites it.
const CreditLedgerFile = "codex-credits.json"

// DefaultGrantExpiryDays estimates how long an automatic (promotional) credit
// grant lasts when neither the provider nor the operator gives a date.
// OpenAI's published promotional terms use 30 days; purchases last longer.
const DefaultGrantExpiryDays = 30.0

const (
	creditLedgerVersion    = 1
	creditLedgerSchema     = 1
	minGrantExpiryDays     = 1.0
	maxGrantExpiryDays     = 730.0
	creditGrantMinimum     = 100.0
	creditDropMinimum      = 1000.0
	creditDropFraction     = 0.2
	creditLedgerMaxLots    = 300
	creditLedgerMaxDrops   = 50
	creditLedgerSampleSpan = 14 * 24 * time.Hour
	creditBurnWindow       = 7 * 24 * time.Hour
	creditBurnMinimumSpan  = 6 * time.Hour
	creditExpiringHorizon  = 7 * 24 * time.Hour
	creditDropTolerance    = 24 * time.Hour
	maxCreditPromoBytes    = 4096
	maxCreditTitle         = 120
	maxCreditNote          = 200
	creditOperatorPast     = 800 * 24 * time.Hour
	creditOperatorFuture   = 800 * 24 * time.Hour
)

// Credit lot kinds.
const (
	CreditLotBalanceGrant   = "balance_grant"
	CreditLotOpeningBalance = "opening_balance"
	CreditLotResetCredit    = "reset_credit"
)

// Credit expiry sources, most authoritative first.
const (
	CreditExpiryOperator = "operator"
	CreditExpiryProvider = "provider"
	CreditExpiryEstimate = "estimate"
	CreditExpiryUnknown  = "unknown"
)

type creditLedger struct {
	Version         int                             `json:"version"`
	GrantExpiryDays float64                         `json:"grant_expiry_days,omitempty"`
	Accounts        map[string]*creditLedgerAccount `json:"accounts"`
	Lots            []creditLot                     `json:"lots"`
	Drops           []CreditDrop                    `json:"drops"`
}

type creditLedgerAccount struct {
	AccountID    string               `json:"account_id,omitempty"`
	TrackedSince time.Time            `json:"tracked_since"`
	Balance      *float64             `json:"balance,omitempty"`
	ObservedAt   time.Time            `json:"observed_at,omitzero"`
	Samples      []creditLedgerSample `json:"samples,omitempty"`
}

type creditLedgerSample struct {
	At      time.Time `json:"at"`
	Balance float64   `json:"balance"`
}

// creditLot is one stored arrival. Remaining credits, status and estimated
// expiry are derived when the ledger is read.
type creditLot struct {
	ID                string          `json:"id"`
	CredentialID      string          `json:"credential_id"`
	AccountID         string          `json:"account_id,omitempty"`
	Kind              string          `json:"kind"`
	ProviderID        string          `json:"provider_id,omitempty"`
	Title             string          `json:"title,omitempty"`
	Amount            float64         `json:"amount"`
	BalanceBefore     *float64        `json:"balance_before,omitempty"`
	BalanceAfter      *float64        `json:"balance_after,omitempty"`
	ArrivedAfter      *time.Time      `json:"arrived_after,omitempty"`
	ArrivedAt         time.Time       `json:"arrived_at"`
	ProviderExpiresAt *time.Time      `json:"provider_expires_at,omitempty"`
	OperatorArrivedAt *time.Time      `json:"operator_arrived_at,omitempty"`
	OperatorExpiresAt *time.Time      `json:"operator_expires_at,omitempty"`
	Status            string          `json:"status,omitempty"`
	LastSeenAt        *time.Time      `json:"last_seen_at,omitempty"`
	Promo             json.RawMessage `json:"promo,omitempty"`
	Note              string          `json:"note,omitempty"`
}

// CreditDrop is a sudden balance fall that normal spending cannot explain,
// typically an expiry.
type CreditDrop struct {
	CredentialID   string    `json:"credential_id"`
	At             time.Time `json:"at"`
	PreviousAt     time.Time `json:"previous_at"`
	Amount         float64   `json:"amount"`
	BalanceBefore  float64   `json:"balance_before"`
	BalanceAfter   float64   `json:"balance_after"`
	ExpectedExpiry bool      `json:"expected_expiry"`
}

// CodexCreditsStatus is the read-only operator view of the credit ledger.
type CodexCreditsStatus struct {
	SchemaVersion   int                           `json:"schema_version"`
	Available       bool                          `json:"available"`
	Reason          string                        `json:"reason,omitempty"`
	EvaluatedAt     time.Time                     `json:"evaluated_at"`
	GrantExpiryDays float64                       `json:"grant_expiry_days"`
	Accounts        map[string]CodexCreditAccount `json:"accounts"`
	Lots            []CodexCreditLot              `json:"lots"`
	Drops           []CreditDrop                  `json:"drops"`
}

// CodexCreditExpiry is the earliest dated balance lot that still holds credits.
type CodexCreditExpiry struct {
	At        time.Time `json:"at"`
	Source    string    `json:"source"`
	Remaining float64   `json:"remaining"`
	DaysLeft  float64   `json:"days_left"`
}

// CodexResetCreditSummary summarises the account's saved full resets.
type CodexResetCreditSummary struct {
	Available     int        `json:"available"`
	NextExpiresAt *time.Time `json:"next_expires_at,omitempty"`
	Expiring7d    int        `json:"expiring_7d"`
}

// CodexCreditAccount holds per-account expiry figures. Null numbers are unknown.
type CodexCreditAccount struct {
	Balance          *float64                `json:"balance"`
	ObservedAt       *time.Time              `json:"observed_at,omitempty"`
	TrackedSince     time.Time               `json:"tracked_since"`
	BurnPerDay       *float64                `json:"burn_per_day"`
	BurnWindowHours  *float64                `json:"burn_window_hours"`
	NextExpiry       *CodexCreditExpiry      `json:"next_expiry,omitempty"`
	Expiring7d       float64                 `json:"expiring_7d"`
	UnknownExpiry    float64                 `json:"unknown_expiry"`
	ProjectedUnused  *float64                `json:"projected_unused"`
	NeededBurnPerDay *float64                `json:"needed_burn_per_day"`
	ResetCredits     CodexResetCreditSummary `json:"reset_credits"`
}

// CodexCreditLot is one recorded arrival with its derived state.
type CodexCreditLot struct {
	ID            string          `json:"id"`
	CredentialID  string          `json:"credential_id"`
	Kind          string          `json:"kind"`
	Title         string          `json:"title,omitempty"`
	Amount        float64         `json:"amount"`
	Remaining     float64         `json:"remaining"`
	BalanceBefore *float64        `json:"balance_before,omitempty"`
	BalanceAfter  *float64        `json:"balance_after,omitempty"`
	ArrivedAfter  *time.Time      `json:"arrived_after,omitempty"`
	ArrivedAt     time.Time       `json:"arrived_at"`
	ExpiresAt     *time.Time      `json:"expires_at,omitempty"`
	ExpirySource  string          `json:"expiry_source"`
	DaysLeft      *float64        `json:"days_left,omitempty"`
	Status        string          `json:"status"`
	LastSeenAt    *time.Time      `json:"last_seen_at,omitempty"`
	Promo         json.RawMessage `json:"promo,omitempty"`
	Note          string          `json:"note,omitempty"`
}

// CreditLotPatch is an operator correction. A Set flag with a nil time clears
// the override; Note replaces the note when non-nil.
type CreditLotPatch struct {
	SetExpiresAt bool
	ExpiresAt    *time.Time
	SetArrivedAt bool
	ArrivedAt    *time.Time
	Note         *string
}

func newCreditLedger() *creditLedger {
	return &creditLedger{Version: creditLedgerVersion, Accounts: map[string]*creditLedgerAccount{}, Lots: []creditLot{}, Drops: []CreditDrop{}}
}

// loadCreditLedger reads the ledger. A missing file starts an empty ledger; an
// unreadable one disables the ledger without touching the file.
func loadCreditLedger(dir string) (*creditLedger, string) {
	ledger := newCreditLedger()
	if dir == "" {
		return ledger, ""
	}
	data, err := os.ReadFile(filepath.Join(dir, CreditLedgerFile))
	if errors.Is(err, os.ErrNotExist) {
		return ledger, ""
	}
	if err != nil || json.Unmarshal(data, ledger) != nil || ledger.Version != creditLedgerVersion {
		return nil, "journal_unavailable"
	}
	if ledger.Accounts == nil {
		ledger.Accounts = map[string]*creditLedgerAccount{}
	}
	for id, account := range ledger.Accounts {
		if account == nil {
			delete(ledger.Accounts, id)
		}
	}
	if ledger.Lots == nil {
		ledger.Lots = []creditLot{}
	}
	if ledger.Drops == nil {
		ledger.Drops = []CreditDrop{}
	}
	return ledger, ""
}

func (l *creditLedger) expiryDays() float64 {
	if l.GrantExpiryDays >= minGrantExpiryDays && l.GrantExpiryDays <= maxGrantExpiryDays {
		return l.GrantExpiryDays
	}
	return DefaultGrantExpiryDays
}

func creditLotID(prefix string, parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return prefix + "-" + hex.EncodeToString(sum[:])[:12]
}

func (l *creditLedger) lotIndex(id string) int {
	for i := range l.Lots {
		if l.Lots[i].ID == id {
			return i
		}
	}
	return -1
}

func sameLedgerAccount(a, b string) bool { return a == "" || b == "" || a == b }

func isCreditDrop(before, after float64) bool {
	drop := before - after
	return drop >= creditDropMinimum && drop >= creditDropFraction*before
}

func copyTime(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	v := t.UTC()
	return &v
}

func truncateRunes(s string, n int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) > n {
		r = r[:n]
	}
	return string(r)
}

// creditPromo keeps a provider promo object only when it is a small JSON object.
func creditPromo(raw json.RawMessage) json.RawMessage {
	text := strings.TrimSpace(string(raw))
	if len(text) == 0 || len(text) > maxCreditPromoBytes || text[0] != '{' || !json.Valid([]byte(text)) {
		return nil
	}
	return json.RawMessage(text)
}

// observe records arrivals, drops and hourly balance samples from one
// successful Codex observation. redeemed reports reset credits that this
// policy confirmed as redeemed. It returns whether anything durable changed.
func (l *creditLedger) observe(snap Snapshot, redeemed func(string) bool) bool {
	cred := snap.Identity.CredentialID
	if cred == "" || snap.Identity.Provider != "codex" || snap.ObservedAt.IsZero() {
		return false
	}
	changed := false
	account := l.Accounts[cred]
	if account != nil && !sameLedgerAccount(account.AccountID, snap.Identity.AccountID) {
		// The credential now belongs to another account; earlier lots keep theirs.
		account = nil
	}
	if account == nil {
		account = &creditLedgerAccount{AccountID: snap.Identity.AccountID, TrackedSince: snap.ObservedAt.UTC()}
		l.Accounts[cred] = account
		changed = true
	} else if account.AccountID == "" && snap.Identity.AccountID != "" {
		account.AccountID = snap.Identity.AccountID
		changed = true
	}
	at := snap.ObservedAt.UTC()
	if b := snap.CreditBalance; b != nil && !snap.CreditsUnlimited && !math.IsNaN(*b) && !math.IsInf(*b, 0) && (account.ObservedAt.IsZero() || at.After(account.ObservedAt)) {
		balance := *b
		if account.Balance == nil {
			if balance > 0 {
				after := balance
				l.Lots = append(l.Lots, creditLot{ID: creditLotID("bal", cred, account.AccountID, CreditLotOpeningBalance, at.Format(time.RFC3339Nano)), CredentialID: cred, AccountID: account.AccountID, Kind: CreditLotOpeningBalance, Amount: balance, BalanceAfter: &after, ArrivedAt: at, Promo: creditPromo(snap.Promo)})
			}
			changed = true
		} else {
			previous, previousAt := *account.Balance, account.ObservedAt
			switch {
			case balance-previous >= creditGrantMinimum:
				before, after := previous, balance
				since := previousAt
				l.Lots = append(l.Lots, creditLot{ID: creditLotID("bal", cred, account.AccountID, CreditLotBalanceGrant, at.Format(time.RFC3339Nano)), CredentialID: cred, AccountID: account.AccountID, Kind: CreditLotBalanceGrant, Amount: balance - previous, BalanceBefore: &before, BalanceAfter: &after, ArrivedAfter: &since, ArrivedAt: at, Promo: creditPromo(snap.Promo)})
				changed = true
			case isCreditDrop(previous, balance):
				l.Drops = append(l.Drops, CreditDrop{CredentialID: cred, At: at, PreviousAt: previousAt, Amount: previous - balance, BalanceBefore: previous, BalanceAfter: balance, ExpectedExpiry: l.expiryNear(cred, account.AccountID, previousAt, at)})
				changed = true
			}
		}
		account.Balance = &balance
		account.ObservedAt = at
		if n := len(account.Samples); n == 0 || at.Truncate(time.Hour).After(account.Samples[n-1].At.Truncate(time.Hour)) {
			account.Samples = append(account.Samples, creditLedgerSample{At: at, Balance: balance})
			cut := 0
			for cut < len(account.Samples) && at.Sub(account.Samples[cut].At) > creditLedgerSampleSpan {
				cut++
			}
			account.Samples = append([]creditLedgerSample(nil), account.Samples[cut:]...)
			changed = true
		}
	}
	if !snap.InventoryObservedAt.IsZero() && l.observeResetCredits(cred, account.AccountID, snap, redeemed) {
		changed = true
	}
	if changed {
		l.trim()
	}
	return changed
}

// expiryNear reports whether a dated balance lot expired around a drop.
func (l *creditLedger) expiryNear(cred, accountID string, from, to time.Time) bool {
	days := l.expiryDays()
	for _, lot := range l.Lots {
		if lot.CredentialID != cred || lot.Kind == CreditLotResetCredit || !sameLedgerAccount(lot.AccountID, accountID) {
			continue
		}
		if at, _ := lotExpiry(lot, days); at != nil && !at.Before(from.Add(-creditDropTolerance)) && !at.After(to.Add(creditDropTolerance)) {
			return true
		}
	}
	return false
}

func (l *creditLedger) observeResetCredits(cred, accountID string, snap Snapshot, redeemed func(string) bool) bool {
	changed := false
	inventoryAt := snap.InventoryObservedAt.UTC()
	seen := map[string]bool{}
	for _, credit := range snap.Credits {
		if credit.ID == "" {
			continue
		}
		id := creditLotID("reset", cred, credit.ID)
		seen[id] = true
		lastSeen := inventoryAt
		i := l.lotIndex(id)
		if i < 0 {
			l.Lots = append(l.Lots, creditLot{ID: id, CredentialID: cred, AccountID: accountID, Kind: CreditLotResetCredit, ProviderID: credit.ID, Title: truncateRunes(credit.Title, maxCreditTitle), Amount: 1, ArrivedAt: credit.GrantedAt.UTC(), ProviderExpiresAt: copyTime(credit.ExpiresAt), Status: credit.Status, LastSeenAt: &lastSeen})
			changed = true
			continue
		}
		lot := &l.Lots[i]
		lot.LastSeenAt = &lastSeen
		if lot.Status != credit.Status {
			lot.Status = credit.Status
			changed = true
		}
		if credit.ExpiresAt != nil && (lot.ProviderExpiresAt == nil || !lot.ProviderExpiresAt.Equal(*credit.ExpiresAt)) {
			lot.ProviderExpiresAt = copyTime(credit.ExpiresAt)
			changed = true
		}
	}
	// A partial inventory cannot prove that a credit is gone.
	if !snap.InventoryComplete {
		return changed
	}
	for i := range l.Lots {
		lot := &l.Lots[i]
		if lot.Kind != CreditLotResetCredit || lot.CredentialID != cred || seen[lot.ID] || !sameLedgerAccount(lot.AccountID, accountID) {
			continue
		}
		if lot.Status == "gone" || lot.Status == "expired" || lot.Status == "redeemed" {
			continue
		}
		switch {
		case redeemed != nil && redeemed(lot.ProviderID):
			lot.Status = "redeemed"
		case lot.ProviderExpiresAt != nil && !lot.ProviderExpiresAt.After(inventoryAt):
			lot.Status = "expired"
		default:
			lot.Status = "gone"
		}
		changed = true
	}
	return changed
}

// trim bounds the ledger, dropping the oldest arrivals and drops first.
func (l *creditLedger) trim() {
	if len(l.Lots) > creditLedgerMaxLots {
		sort.SliceStable(l.Lots, func(i, j int) bool { return lotArrival(l.Lots[i]).Before(lotArrival(l.Lots[j])) })
		l.Lots = append([]creditLot(nil), l.Lots[len(l.Lots)-creditLedgerMaxLots:]...)
	}
	if len(l.Drops) > creditLedgerMaxDrops {
		l.Drops = append([]CreditDrop(nil), l.Drops[len(l.Drops)-creditLedgerMaxDrops:]...)
	}
}

func lotArrival(lot creditLot) time.Time {
	if lot.OperatorArrivedAt != nil {
		return *lot.OperatorArrivedAt
	}
	return lot.ArrivedAt
}

// lotExpiry returns a lot's expiry and its source. Balance grants without a
// provider or operator date expire an estimated number of days after their
// earliest possible arrival, so the estimate is never later than the truth.
func lotExpiry(lot creditLot, days float64) (*time.Time, string) {
	if lot.OperatorExpiresAt != nil {
		return copyTime(lot.OperatorExpiresAt), CreditExpiryOperator
	}
	if lot.ProviderExpiresAt != nil {
		return copyTime(lot.ProviderExpiresAt), CreditExpiryProvider
	}
	if lot.Kind == CreditLotResetCredit {
		return nil, CreditExpiryUnknown
	}
	arrival := lot.ArrivedAfter
	if lot.OperatorArrivedAt != nil {
		arrival = lot.OperatorArrivedAt
	}
	if arrival == nil {
		return nil, CreditExpiryUnknown
	}
	at := arrival.UTC().Add(time.Duration(days * 24 * float64(time.Hour)))
	return &at, CreditExpiryEstimate
}

func roundCredits(v float64) float64 { return math.Round(v*100) / 100 }

func daysUntil(at, now time.Time) float64 {
	return math.Round(at.Sub(now).Hours()/24*10) / 10
}

// burn averages spending over the last week of hourly samples. Rises
// (grants) and drops (expiries) are not spending.
func (a *creditLedgerAccount) burn(now time.Time) (perDay, windowHours float64, ok bool) {
	points := make([]creditLedgerSample, 0, len(a.Samples)+1)
	for _, sample := range a.Samples {
		if now.Sub(sample.At) <= creditBurnWindow && !sample.At.After(now) {
			points = append(points, sample)
		}
	}
	if a.Balance != nil && (len(points) == 0 || a.ObservedAt.After(points[len(points)-1].At)) && !a.ObservedAt.After(now) && now.Sub(a.ObservedAt) <= creditBurnWindow {
		points = append(points, creditLedgerSample{At: a.ObservedAt, Balance: *a.Balance})
	}
	if len(points) < 2 {
		return 0, 0, false
	}
	span := points[len(points)-1].At.Sub(points[0].At)
	if span < creditBurnMinimumSpan {
		return 0, 0, false
	}
	spent := 0.0
	for i := 1; i < len(points); i++ {
		if fall := points[i-1].Balance - points[i].Balance; fall > 0 && !isCreditDrop(points[i-1].Balance, points[i].Balance) {
			spent += fall
		}
	}
	return spent / span.Hours() * 24, span.Hours(), true
}

type datedCredits struct {
	at        time.Time
	source    string
	remaining float64
}

// status derives the operator view. snapshots selects the Codex credentials
// that still exist.
func (l *creditLedger) status(snapshots map[string]Snapshot, now time.Time) CodexCreditsStatus {
	days := l.expiryDays()
	out := CodexCreditsStatus{SchemaVersion: creditLedgerSchema, Available: true, EvaluatedAt: now, GrantExpiryDays: days, Accounts: map[string]CodexCreditAccount{}, Lots: []CodexCreditLot{}, Drops: []CreditDrop{}}

	// Oldest credits are spent first, so the balance fills the newest lots.
	remaining := map[string]float64{}
	excess := map[string]float64{}
	for cred, account := range l.Accounts {
		if account.Balance == nil {
			continue
		}
		var lots []creditLot
		for _, lot := range l.Lots {
			if lot.CredentialID == cred && lot.Kind != CreditLotResetCredit && sameLedgerAccount(lot.AccountID, account.AccountID) {
				lots = append(lots, lot)
			}
		}
		sort.SliceStable(lots, func(i, j int) bool { return lotArrival(lots[i]).After(lotArrival(lots[j])) })
		left := math.Max(0, *account.Balance)
		for _, lot := range lots {
			take := math.Min(math.Max(0, lot.Amount), left)
			remaining[lot.ID] = take
			left -= take
		}
		excess[cred] = left
	}

	lotAccount := map[string]string{}
	for _, lot := range l.Lots {
		lotAccount[lot.ID] = lot.AccountID
		view := CodexCreditLot{ID: lot.ID, CredentialID: lot.CredentialID, Kind: lot.Kind, Title: lot.Title, Amount: roundCredits(lot.Amount), BalanceBefore: lot.BalanceBefore, BalanceAfter: lot.BalanceAfter, ArrivedAfter: copyTime(lot.ArrivedAfter), ArrivedAt: lot.ArrivedAt, LastSeenAt: copyTime(lot.LastSeenAt), Promo: lot.Promo, Note: lot.Note}
		if lot.OperatorArrivedAt != nil {
			view.ArrivedAt = *lot.OperatorArrivedAt
			view.ArrivedAfter = nil
		}
		expiry, source := lotExpiry(lot, days)
		view.ExpiresAt, view.ExpirySource = expiry, source
		if expiry != nil {
			left := daysUntil(*expiry, now)
			view.DaysLeft = &left
		}
		if lot.Kind == CreditLotResetCredit {
			view.Status = lot.Status
			if lot.Status == "available" {
				view.Remaining = 1
			}
		} else {
			view.Remaining = roundCredits(remaining[lot.ID])
			switch {
			case view.Remaining <= 0:
				view.Status = "used"
			case expiry != nil && !expiry.After(now):
				view.Status = "past_expiry"
			default:
				view.Status = "active"
			}
		}
		out.Lots = append(out.Lots, view)
	}
	sort.SliceStable(out.Lots, func(i, j int) bool { return out.Lots[i].ArrivedAt.After(out.Lots[j].ArrivedAt) })

	for cred, account := range l.Accounts {
		snapshot, ok := snapshots[cred]
		if !ok || snapshot.Identity.Provider != "codex" || !sameLedgerAccount(account.AccountID, snapshot.Identity.AccountID) {
			continue
		}
		view := CodexCreditAccount{TrackedSince: account.TrackedSince}
		if account.Balance != nil {
			balance, at := roundCredits(*account.Balance), account.ObservedAt
			view.Balance, view.ObservedAt = &balance, &at
		}
		var dated []datedCredits
		unknown := excess[cred]
		for _, lot := range out.Lots {
			if lot.CredentialID != cred || lot.Kind == CreditLotResetCredit || lot.Remaining <= 0 || !sameLedgerAccount(lotAccount[lot.ID], account.AccountID) {
				continue
			}
			// A passed estimate with credits still present was wrong: unknown.
			if lot.ExpiresAt == nil || !lot.ExpiresAt.After(now) {
				unknown += lot.Remaining
				continue
			}
			dated = append(dated, datedCredits{at: *lot.ExpiresAt, source: lot.ExpirySource, remaining: lot.Remaining})
		}
		view.UnknownExpiry = roundCredits(unknown)
		sort.SliceStable(dated, func(i, j int) bool { return dated[i].at.Before(dated[j].at) })
		if len(dated) > 0 {
			first := dated[0]
			view.NextExpiry = &CodexCreditExpiry{At: first.at, Source: first.source, Remaining: roundCredits(first.remaining), DaysLeft: daysUntil(first.at, now)}
			cumulative, needed := 0.0, 0.0
			for _, d := range dated {
				if !d.at.After(now.Add(creditExpiringHorizon)) {
					view.Expiring7d += d.remaining
				}
				cumulative += d.remaining
				needed = math.Max(needed, cumulative/math.Max(d.at.Sub(now).Hours()/24, 1.0/24))
			}
			view.Expiring7d = roundCredits(view.Expiring7d)
			needed = roundCredits(needed)
			view.NeededBurnPerDay = &needed
		}
		if perDay, window, ok := account.burn(now); ok {
			burn, hours := roundCredits(perDay), math.Round(window*10)/10
			view.BurnPerDay, view.BurnWindowHours = &burn, &hours
			if len(dated) > 0 {
				consumed, unused := 0.0, 0.0
				for _, d := range dated {
					capacity := perDay / 24 * d.at.Sub(now).Hours()
					use := math.Min(math.Max(capacity-consumed, 0), d.remaining)
					unused += d.remaining - use
					consumed += use
				}
				unused = roundCredits(unused)
				view.ProjectedUnused = &unused
			} else {
				zero := 0.0
				view.ProjectedUnused = &zero
			}
		}
		for _, lot := range out.Lots {
			if lot.CredentialID != cred || lot.Kind != CreditLotResetCredit || lot.Status != "available" || !sameLedgerAccount(lotAccount[lot.ID], account.AccountID) {
				continue
			}
			view.ResetCredits.Available++
			if lot.ExpiresAt != nil {
				if view.ResetCredits.NextExpiresAt == nil || lot.ExpiresAt.Before(*view.ResetCredits.NextExpiresAt) {
					view.ResetCredits.NextExpiresAt = copyTime(lot.ExpiresAt)
				}
				if !lot.ExpiresAt.After(now.Add(creditExpiringHorizon)) {
					view.ResetCredits.Expiring7d++
				}
			}
		}
		out.Accounts[cred] = view
	}
	for i := len(l.Drops) - 1; i >= 0; i-- {
		out.Drops = append(out.Drops, l.Drops[i])
	}
	return out
}

func writeCreditLedger(dir string, ledger *creditLedger) error {
	data, err := json.Marshal(ledger)
	if err != nil {
		return fmt.Errorf("codex credit ledger: encode: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".codex-credits-*")
	if err != nil {
		return fmt.Errorf("codex credit ledger: create: %w", err)
	}
	name := tmp.Name()
	defer func() { _ = os.Remove(name) }()
	if err = tmp.Chmod(0o600); err == nil {
		_, err = tmp.Write(data)
	}
	if err == nil {
		err = tmp.Sync()
	}
	if errClose := tmp.Close(); err == nil {
		err = errClose
	}
	if err == nil {
		err = os.Rename(name, filepath.Join(dir, CreditLedgerFile))
	}
	if err != nil {
		return fmt.Errorf("codex credit ledger: commit: %w", err)
	}
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("codex credit ledger: open directory: %w", err)
	}
	errSync := d.Sync()
	if errClose := d.Close(); errSync == nil {
		errSync = errClose
	}
	if errSync != nil {
		return fmt.Errorf("codex credit ledger: sync directory: %w", errSync)
	}
	return nil
}

// persistCreditLedgerLocked writes the ledger. Replicas never write.
func (s *Service) persistCreditLedgerLocked() error {
	if s.replica || s.stateDir == "" || s.creditLedger == nil {
		return nil
	}
	if err := os.MkdirAll(s.stateDir, 0o700); err != nil {
		return fmt.Errorf("codex credit ledger: state directory: %w", err)
	}
	return writeCreditLedger(s.stateDir, s.creditLedger)
}

// observeCreditLedgerLocked updates the ledger from a successful observation.
// Ledger failures never fail discovery.
func (s *Service) observeCreditLedgerLocked(snap Snapshot) {
	if s.creditLedger == nil || snap.Identity.Provider != "codex" {
		return
	}
	redeemed := func(creditID string) bool {
		for _, op := range s.state.Operations {
			if op.CredentialID == snap.Identity.CredentialID && op.CreditID == creditID && (op.State == "confirmed" || op.Result == "reset" || op.Result == "already_redeemed") {
				return true
			}
		}
		return false
	}
	if !s.creditLedger.observe(snap, redeemed) {
		return
	}
	if err := s.persistCreditLedgerLocked(); err != nil {
		log.WithError(err).Warn("codex credit ledger could not be saved")
	}
}

// CodexCredits returns the credit ledger view.
func (s *Service) CodexCredits() CodexCreditsStatus {
	now := s.now()
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.creditLedger == nil {
		reason := s.creditLedgerErr
		if reason == "" {
			reason = "journal_unavailable"
		}
		return CodexCreditsStatus{SchemaVersion: creditLedgerSchema, Reason: reason, EvaluatedAt: now, GrantExpiryDays: DefaultGrantExpiryDays, Accounts: map[string]CodexCreditAccount{}, Lots: []CodexCreditLot{}, Drops: []CreditDrop{}}
	}
	return s.creditLedger.status(s.state.Snapshots, now)
}

func (s *Service) mutateCreditLedger(update func(*creditLedger) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.creditLedger == nil {
		return policyError("persistence", "codex credit ledger is unavailable")
	}
	if s.replica || s.state.Settings.ReadOnly {
		return policyError("read_only", "only the policy writer may change the codex credit ledger")
	}
	next := clone(*s.creditLedger)
	if next.Accounts == nil {
		next.Accounts = map[string]*creditLedgerAccount{}
	}
	if err := update(&next); err != nil {
		return err
	}
	before := s.creditLedger
	s.creditLedger = &next
	if err := s.persistCreditLedgerLocked(); err != nil {
		s.creditLedger = before
		return policyError("persistence", "cannot save codex credit ledger")
	}
	return nil
}

// SetCodexGrantExpiryDays changes the expiry estimate for undated grants.
func (s *Service) SetCodexGrantExpiryDays(days float64) error {
	if math.IsNaN(days) || days < minGrantExpiryDays || days > maxGrantExpiryDays {
		return policyError("invalid_settings", "grant expiry days must be between 1 and 730")
	}
	return s.mutateCreditLedger(func(l *creditLedger) error {
		l.GrantExpiryDays = days
		return nil
	})
}

// PatchCodexCreditLot records an operator's arrival or expiry date, or a note.
// Saved resets carry provider dates, so only their note can change.
func (s *Service) PatchCodexCreditLot(id string, patch CreditLotPatch) error {
	now := s.now()
	invalid := func() error { return policyError("invalid_settings", "invalid codex credit lot update") }
	if patch.ExpiresAt != nil && (patch.ExpiresAt.Before(now.Add(-creditOperatorPast)) || patch.ExpiresAt.After(now.Add(creditOperatorFuture))) {
		return invalid()
	}
	if patch.ArrivedAt != nil && (patch.ArrivedAt.Before(now.Add(-creditOperatorPast)) || patch.ArrivedAt.After(now.Add(time.Hour))) {
		return invalid()
	}
	if patch.Note != nil && len([]rune(*patch.Note)) > maxCreditNote {
		return invalid()
	}
	return s.mutateCreditLedger(func(l *creditLedger) error {
		i := l.lotIndex(id)
		if i < 0 {
			return policyError("unknown_credit", "unknown codex credit lot")
		}
		lot := &l.Lots[i]
		if lot.Kind == CreditLotResetCredit && (patch.SetExpiresAt || patch.SetArrivedAt) {
			return invalid()
		}
		if patch.SetExpiresAt {
			lot.OperatorExpiresAt = copyTime(patch.ExpiresAt)
		}
		if patch.SetArrivedAt {
			lot.OperatorArrivedAt = copyTime(patch.ArrivedAt)
		}
		if patch.Note != nil {
			lot.Note = strings.TrimSpace(*patch.Note)
		}
		return nil
	})
}
