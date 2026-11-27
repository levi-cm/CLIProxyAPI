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
	Drops           []creditDropRecord              `json:"drops"`
}

type creditLedgerAccount struct {
	AccountID    string               `json:"account_id,omitempty"`
	TrackedSince time.Time            `json:"tracked_since"`
	Balance      *float64             `json:"balance,omitempty"`
	ObservedAt   time.Time            `json:"observed_at,omitzero"`
	Samples      []creditLedgerSample `json:"samples,omitempty"`
}

// creditLedgerSample is one hourly bucket: the first balance seen in the hour
// and the credits spent from then until the next bucket. Spend is classified
// per observation, so a large hour of ordinary spending is never mistaken for
// a drop.
type creditLedgerSample struct {
	At      time.Time `json:"at"`
	Balance float64   `json:"balance"`
	Spent   float64   `json:"spent"`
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

// creditDropRecord stores a drop with its account, so a reassigned
// credential's history is never shown as the new account's.
type creditDropRecord struct {
	CreditDrop
	AccountID string `json:"account_id,omitempty"`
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
	return &creditLedger{Version: creditLedgerVersion, Accounts: map[string]*creditLedgerAccount{}, Lots: []creditLot{}, Drops: []creditDropRecord{}}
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
		ledger.Drops = []creditDropRecord{}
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
// successful Codex observation. promo is the provider's promotion object;
// redeemed reports reset credits that this policy confirmed as redeemed. It
// returns whether anything durable changed.
func (l *creditLedger) observe(snap Snapshot, promo json.RawMessage, redeemed func(string) bool) bool {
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
		spent := 0.0
		if account.Balance == nil {
			if balance > 0 {
				after := balance
				l.Lots = append(l.Lots, creditLot{ID: creditLotID("bal", cred, account.AccountID, CreditLotOpeningBalance, at.Format(time.RFC3339Nano)), CredentialID: cred, AccountID: account.AccountID, Kind: CreditLotOpeningBalance, Amount: balance, BalanceAfter: &after, ArrivedAt: at, Promo: creditPromo(promo)})
			}
			changed = true
		} else {
			previous, previousAt := *account.Balance, account.ObservedAt
			switch {
			case balance-previous >= creditGrantMinimum:
				before, after := previous, balance
				since := previousAt
				l.Lots = append(l.Lots, creditLot{ID: creditLotID("bal", cred, account.AccountID, CreditLotBalanceGrant, at.Format(time.RFC3339Nano)), CredentialID: cred, AccountID: account.AccountID, Kind: CreditLotBalanceGrant, Amount: balance - previous, BalanceBefore: &before, BalanceAfter: &after, ArrivedAfter: &since, ArrivedAt: at, Promo: creditPromo(promo)})
				changed = true
			case isCreditDrop(previous, balance):
				l.Drops = append(l.Drops, creditDropRecord{CreditDrop: CreditDrop{CredentialID: cred, At: at, PreviousAt: previousAt, Amount: previous - balance, BalanceBefore: previous, BalanceAfter: balance, ExpectedExpiry: l.expiryNear(cred, account.AccountID, previousAt, at)}, AccountID: account.AccountID})
				changed = true
			case balance < previous:
				spent = previous - balance
			}
		}
		account.Balance = &balance
		account.ObservedAt = at
		// Persist every observation so a restart compares against the latest
		// balance, not a checkpoint up to an hour old.
		changed = true
		n := len(account.Samples)
		if n > 0 {
			// Spend since the previous observation belongs to the bucket it started in.
			account.Samples[n-1].Spent += spent
		}
		if n == 0 || at.Truncate(time.Hour).After(account.Samples[n-1].At.Truncate(time.Hour)) {
			account.Samples = append(account.Samples, creditLedgerSample{At: at, Balance: balance})
			cut := 0
			for cut < len(account.Samples) && at.Sub(account.Samples[cut].At) > creditLedgerSampleSpan {
				cut++
			}
			account.Samples = append([]creditLedgerSample(nil), account.Samples[cut:]...)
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
		// A confirmed redemption beats a stale listed row.
		status := credit.Status
		if redeemed != nil && redeemed(credit.ID) {
			status = "redeemed"
		}
		i := l.lotIndex(id)
		if i < 0 {
			l.Lots = append(l.Lots, creditLot{ID: id, CredentialID: cred, AccountID: accountID, Kind: CreditLotResetCredit, ProviderID: credit.ID, Title: truncateRunes(credit.Title, maxCreditTitle), Amount: 1, ArrivedAt: credit.GrantedAt.UTC(), ProviderExpiresAt: copyTime(credit.ExpiresAt), Status: status, LastSeenAt: &lastSeen})
			changed = true
			continue
		}
		lot := &l.Lots[i]
		lot.LastSeenAt = &lastSeen
		if lot.Status != status {
			lot.Status = status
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
		// A redemption confirmed later still upgrades a missing reset.
		next := lot.Status
		switch {
		case lot.Status == "redeemed":
		case redeemed != nil && redeemed(lot.ProviderID):
			next = "redeemed"
		case lot.Status == "gone" || lot.Status == "expired":
		case lot.ProviderExpiresAt != nil && !lot.ProviderExpiresAt.After(inventoryAt):
			next = "expired"
		default:
			next = "gone"
		}
		if next != lot.Status {
			lot.Status = next
			changed = true
		}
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
		l.Drops = append([]creditDropRecord(nil), l.Drops[len(l.Drops)-creditLedgerMaxDrops:]...)
	}
}

func lotArrival(lot creditLot) time.Time {
	if lot.OperatorArrivedAt != nil {
		return *lot.OperatorArrivedAt
	}
	return lot.ArrivedAt
}

// lotExpiry returns a lot's expiry and its source. Balance grants without a
// provider or operator date expire an assumed number of days (offer terms,
// 30 by default) after their earliest possible arrival. Only the arrival side
// is conservative; the term is an assumption until the operator sets a date.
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

// burn averages spending over the last week of hourly buckets. Rises
// (grants) and drops (expiries) were excluded when each observation was
// classified.
func (a *creditLedgerAccount) burn(now time.Time) (perDay, windowHours float64, ok bool) {
	if a.Balance == nil || a.ObservedAt.After(now) {
		return 0, 0, false
	}
	var start time.Time
	spent := 0.0
	for _, sample := range a.Samples {
		if now.Sub(sample.At) > creditBurnWindow || sample.At.After(a.ObservedAt) {
			continue
		}
		if start.IsZero() {
			start = sample.At
		}
		spent += sample.Spent
	}
	span := a.ObservedAt.Sub(start)
	if start.IsZero() || span < creditBurnMinimumSpan {
		return 0, 0, false
	}
	return spent / span.Hours() * 24, span.Hours(), true
}

// fifoCredits is one balance lot's remaining credits, in spending order.
type fifoCredits struct {
	expiry    *time.Time // nil: unknown, or an estimate that already passed
	source    string
	remaining float64
}

// projectFIFO spends lots oldest first at perHour credits and returns the
// credits that expire before spending reaches them. Undated lots never expire
// but still delay the lots behind them.
func projectFIFO(lots []fifoCredits, now time.Time, perHour float64) float64 {
	reached, unused := 0.0, 0.0 // hours from now until spending reaches the next lot
	for _, lot := range lots {
		if lot.expiry == nil {
			if perHour > 0 {
				reached += lot.remaining / perHour
			}
			continue
		}
		deadline := lot.expiry.Sub(now).Hours()
		if perHour <= 0 || deadline <= reached {
			unused += lot.remaining
			continue
		}
		if finish := reached + lot.remaining/perHour; finish > deadline {
			unused += lot.remaining - perHour*(deadline-reached)
			reached = deadline
		} else {
			reached = finish
		}
	}
	return unused
}

// neededFIFO is the daily spend that uses every dated lot before it expires
// when lots are spent oldest first: all older credits must go first.
func neededFIFO(lots []fifoCredits, now time.Time) (float64, bool) {
	cumulative, needed, dated := 0.0, 0.0, false
	for _, lot := range lots {
		cumulative += lot.remaining
		if lot.expiry == nil {
			continue
		}
		dated = true
		needed = math.Max(needed, cumulative/math.Max(lot.expiry.Sub(now).Hours()/24, 1.0/1440))
	}
	return needed, dated
}

// status derives the operator view. snapshots selects the Codex credentials
// that still exist. Only a credential's current account is shown; history of a
// previous account stays in the file.
func (l *creditLedger) status(snapshots map[string]Snapshot, now time.Time) CodexCreditsStatus {
	days := l.expiryDays()
	out := CodexCreditsStatus{SchemaVersion: creditLedgerSchema, Available: true, EvaluatedAt: now, GrantExpiryDays: days, Accounts: map[string]CodexCreditAccount{}, Lots: []CodexCreditLot{}, Drops: []CreditDrop{}}
	current := func(cred, accountID string) bool {
		account := l.Accounts[cred]
		return account == nil || sameLedgerAccount(accountID, account.AccountID)
	}

	// Oldest credits are spent first, so the balance fills the newest lots.
	remaining := map[string]float64{}
	excess := map[string]float64{}
	ordered := map[string][]creditLot{}
	for cred, account := range l.Accounts {
		var lots []creditLot
		for _, lot := range l.Lots {
			if lot.CredentialID == cred && lot.Kind != CreditLotResetCredit && sameLedgerAccount(lot.AccountID, account.AccountID) {
				lots = append(lots, lot)
			}
		}
		sort.SliceStable(lots, func(i, j int) bool { return lotArrival(lots[i]).Before(lotArrival(lots[j])) })
		ordered[cred] = lots
		if account.Balance == nil {
			continue
		}
		left := math.Max(0, *account.Balance)
		for i := len(lots) - 1; i >= 0; i-- {
			take := math.Min(math.Max(0, lots[i].Amount), left)
			remaining[lots[i].ID] = take
			left -= take
		}
		excess[cred] = left
	}

	views := map[string]CodexCreditLot{}
	for _, lot := range l.Lots {
		if !current(lot.CredentialID, lot.AccountID) {
			continue
		}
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
		views[lot.ID] = view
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
		var fifo []fifoCredits
		unknown := 0.0
		for _, lot := range ordered[cred] {
			lv := views[lot.ID]
			if lv.Remaining <= 0 {
				continue
			}
			entry := fifoCredits{remaining: lv.Remaining}
			if lv.ExpiresAt != nil && lv.ExpiresAt.After(now) {
				entry.expiry, entry.source = lv.ExpiresAt, lv.ExpirySource
			} else {
				// No date, or a passed estimate with credits still present.
				unknown += lv.Remaining
			}
			fifo = append(fifo, entry)
		}
		if excess[cred] > 0 {
			// Balance above the recorded lots arrived last, in rises below the grant minimum.
			unknown += excess[cred]
			fifo = append(fifo, fifoCredits{remaining: excess[cred]})
		}
		view.UnknownExpiry = roundCredits(unknown)
		for _, entry := range fifo {
			if entry.expiry == nil {
				continue
			}
			if view.NextExpiry == nil || entry.expiry.Before(view.NextExpiry.At) {
				view.NextExpiry = &CodexCreditExpiry{At: *entry.expiry, Source: entry.source, Remaining: roundCredits(entry.remaining), DaysLeft: daysUntil(*entry.expiry, now)}
			}
			if !entry.expiry.After(now.Add(creditExpiringHorizon)) {
				view.Expiring7d += entry.remaining
			}
		}
		view.Expiring7d = roundCredits(view.Expiring7d)
		if needed, dated := neededFIFO(fifo, now); dated {
			needed = roundCredits(needed)
			view.NeededBurnPerDay = &needed
		}
		if perDay, window, ok := account.burn(now); ok {
			burn, hours := roundCredits(perDay), math.Round(window*10)/10
			unused := roundCredits(projectFIFO(fifo, now, perDay/24))
			view.BurnPerDay, view.BurnWindowHours, view.ProjectedUnused = &burn, &hours, &unused
		}
		for _, lot := range out.Lots {
			if lot.CredentialID != cred || lot.Kind != CreditLotResetCredit || lot.Status != "available" {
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
		if current(l.Drops[i].CredentialID, l.Drops[i].AccountID) {
			out.Drops = append(out.Drops, l.Drops[i].CreditDrop)
		}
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

// creditLedgerWriterLocked reports whether this instance may write the ledger:
// it holds the owner lock and is neither a replica nor read-only.
func (s *Service) creditLedgerWriterLocked() bool {
	return s.owner && !s.replica && !s.state.Settings.ReadOnly && s.stateDir != ""
}

// persistCreditLedgerLocked writes the ledger. Only the writer persists; other
// instances keep their observations in memory.
func (s *Service) persistCreditLedgerLocked() error {
	if !s.creditLedgerWriterLocked() || s.creditLedger == nil {
		return nil
	}
	if err := os.MkdirAll(s.stateDir, 0o700); err != nil {
		return fmt.Errorf("codex credit ledger: state directory: %w", err)
	}
	return writeCreditLedger(s.stateDir, s.creditLedger)
}

// observeCreditLedgerLocked updates the ledger from a successful observation.
// Ledger failures never fail discovery.
func (s *Service) observeCreditLedgerLocked(snap Snapshot, promo json.RawMessage) {
	if s.creditLedger == nil || snap.Identity.Provider != "codex" {
		return
	}
	redeemed := func(creditID string) bool {
		for _, op := range s.state.Operations {
			if op.CredentialID == snap.Identity.CredentialID && op.CreditID == creditID && sameLedgerAccount(op.AccountID, snap.Identity.AccountID) && (op.State == "confirmed" || op.Result == "reset" || op.Result == "already_redeemed") {
				return true
			}
		}
		return false
	}
	if !s.creditLedger.observe(snap, promo, redeemed) {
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
	if !s.creditLedgerWriterLocked() {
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
