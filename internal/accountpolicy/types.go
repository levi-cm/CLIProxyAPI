// Package accountpolicy implements optional account deadline routing and durable reset automation.
package accountpolicy

import (
	"context"
	"encoding/json"
	"time"
)

type Settings struct {
	// Nil retains the historical conservative spreading gates. False disables
	// forecast-based automatic spreading and keeps deadline order, in which
	// plain weekly renewals within an hour count as one deadline (owner
	// decision, 2026-12-11; see sdk/cliproxy/auth/account_policy_equal_renewal.go).
	AutomaticSpreadingEnabled *bool                     `json:"automatic_spreading_enabled,omitempty" yaml:"automatic-spreading-enabled,omitempty"`
	AutomationRequired        bool                      `json:"automation_required" yaml:"automation-required"`
	UsageHistoryEnabled       bool                      `json:"usage_history_enabled" yaml:"usage-history-enabled"`
	Enabled                   bool                      `json:"enabled" yaml:"enabled"`
	ObservationsEnabled       bool                      `json:"observations_enabled" yaml:"observations-enabled"`
	Mode                      string                    `json:"mode" yaml:"mode"`
	Automation                string                    `json:"automation" yaml:"automation"`
	Fallback                  string                    `json:"fallback" yaml:"fallback"`
	Affinity                  string                    `json:"affinity" yaml:"affinity"`
	StateDir                  string                    `json:"state_dir" yaml:"state-dir"`
	TimeZone                  string                    `json:"time_zone" yaml:"time-zone"`
	ExpiryGuardSeconds        int                       `json:"expiry_guard_seconds" yaml:"expiry-guard-seconds"`
	FreshnessSeconds          int                       `json:"freshness_seconds" yaml:"freshness-seconds"`
	SavedCreditReserve        int                       `json:"saved_credit_reserve" yaml:"saved-credit-reserve"`
	ReadOnly                  bool                      `json:"read_only" yaml:"read-only"`
	ForceAccount              string                    `json:"force_account" yaml:"force-account"`
	CreditTypes               []string                  `json:"credit_types" yaml:"credit-types"`
	Accounts                  map[string]AccountControl `json:"accounts" yaml:"accounts"`
	CreditSpending            CreditSpending            `json:"credit_spending" yaml:"credit-spending"`
	// ClaudeFocus is "auto" (empty) or "off". Auto moves running Claude
	// conversations to the account whose weekly allowance would otherwise expire
	// unused; off keeps every running conversation on its account.
	ClaudeFocus string `json:"claude_focus,omitempty" yaml:"claude-focus,omitempty"`
	// ClaudeResets is "auto" (empty) or "off". Auto spends Claude reset grants
	// when the fleet runs out of the allowance they restore, or before they
	// expire unused; off never spends them automatically.
	ClaudeResets string `json:"claude_resets" yaml:"claude-resets,omitempty"`
	// LentProfiles overrides or extends the shipped profiles "friend" and
	// "partner" for accounts that another person also uses (see lent.go).
	LentProfiles map[string]LentProfile `json:"lent_profiles,omitempty" yaml:"lent-profiles,omitempty"`
	// LentEmails assigns a profile by account e-mail, also before the account exists.
	LentEmails map[string]string `json:"lent_emails,omitempty" yaml:"lent-emails,omitempty"`
	// HolidayRegion selects the public holidays; empty means "DE-BY", the only one.
	HolidayRegion string `json:"holiday_region,omitempty" yaml:"holiday-region,omitempty"`
}
type AccountControl struct {
	Hold           bool    `json:"hold" yaml:"hold"`
	ReservePercent float64 `json:"reserve_percent" yaml:"reserve-percent"`
	// CreditReserveUnlockedUntil temporarily allows credit routing below the floor.
	CreditReserveUnlockedUntil *time.Time `json:"credit_reserve_unlocked_until,omitempty" yaml:"credit-reserve-unlocked-until,omitempty"`
	// LentProfile names the profile of an account that another person also uses.
	// It replaces ReservePercent, which stays stored for older binaries. Empty
	// means an own account unless LentEmails assigns a profile; "none" always does.
	LentProfile string `json:"lent_profile,omitempty" yaml:"lent-profile,omitempty"`
	// PausedUntil stops new conversations on a lent account; running ones finish.
	PausedUntil *time.Time `json:"paused_until,omitempty" yaml:"paused-until,omitempty"`
	// UseMoreUntil lets new conversations use a lent account down to its floor.
	UseMoreUntil *time.Time `json:"use_more_until,omitempty" yaml:"use-more-until,omitempty"`
}
type Identity struct {
	CredentialID string `json:"credential_id"`
	AccountID    string `json:"account_id"`
	WorkspaceID  string `json:"workspace_id"`
	Provider     string `json:"provider"`
	Alias        string `json:"alias"`
	Generation   uint64 `json:"generation"`
}
type Bucket struct {
	Scope           string    `json:"scope"`
	Model           string    `json:"model"`
	DurationSeconds int64     `json:"duration_seconds"`
	UsedPercent     float64   `json:"used_percent"`
	Allowed         *bool     `json:"allowed"`
	ResetAt         time.Time `json:"reset_at"`
	ObservedAt      time.Time `json:"observed_at"`
	Source          string    `json:"source"`
}
type Credit struct {
	ID           string     `json:"id"`
	Type         string     `json:"type"`
	Status       string     `json:"status"`
	Title        string     `json:"title"`
	GrantedAt    time.Time  `json:"granted_at"`
	ExpiresAt    *time.Time `json:"expires_at"`
	DetailsKnown bool       `json:"details_known"`
	Scopes       []string   `json:"scopes"`
}
type Snapshot struct {
	Identity            Identity  `json:"identity"`
	Version             uint64    `json:"version"`
	Plan                string    `json:"plan"`
	Status              string    `json:"status"`
	Eligible            bool      `json:"eligible"`
	Buckets             []Bucket  `json:"buckets"`
	Credits             []Credit  `json:"credits"`
	AvailableCredits    int       `json:"available_credits"`
	InventoryComplete   bool      `json:"inventory_complete"`
	ObservedAt          time.Time `json:"observed_at"`
	InventoryObservedAt time.Time `json:"inventory_observed_at"`
	LastError           string    `json:"last_error"`
	WritesDisabled      bool      `json:"writes_disabled"`
	ActiveRequests      int       `json:"active_requests"`
	ActiveBindings      int       `json:"active_bindings"`
	Transport           string    `json:"transport"`
	// Provider credit balance observed with the usage snapshot (not reset credits).
	CreditBalance    *float64 `json:"credit_balance,omitempty"`
	HasCredits       *bool    `json:"has_credits,omitempty"`
	CreditsUnlimited bool     `json:"credits_unlimited,omitempty"`
	// Promo is the provider's promotion object. It only feeds the credit
	// ledger and is never serialized, so snapshots and state.json keep their shape.
	Promo json.RawMessage `json:"-"`
}
type Evaluation struct {
	Eligible bool      `json:"eligible"`
	Known    bool      `json:"known"`
	Deadline time.Time `json:"deadline"`
	Reason   string    `json:"reason"`
	// Credits marks an exhausted account kept eligible by its credit balance.
	Credits bool `json:"credits,omitempty"`
	// Lent is set for accounts that another person also uses. New conversations
	// need an empty Lent.Reason; Eligible still covers running ones.
	Lent *LentStatus `json:"lent,omitempty"`
}
type Decision struct {
	CredentialID string    `json:"credential_id"`
	Provider     string    `json:"provider"`
	Model        string    `json:"model"`
	Reason       string    `json:"reason"`
	Deadline     time.Time `json:"deadline"`
	At           time.Time `json:"at"`
	Fallback     bool      `json:"fallback"`
}
type Operation struct {
	ID           string    `json:"id"`
	RequestID    string    `json:"request_id"`
	CredentialID string    `json:"credential_id"`
	AccountID    string    `json:"account_id"`
	WorkspaceID  string    `json:"workspace_id"`
	CreditID     string    `json:"credit_id"`
	State        string    `json:"state"`
	Result       string    `json:"result"`
	Error        string    `json:"error"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
	Before       *Snapshot `json:"before"`
	After        *Snapshot `json:"after"`
}
type Schedule struct {
	ID           string    `json:"id"`
	CredentialID string    `json:"credential_id"`
	CreditID     string    `json:"credit_id"`
	AccountID    string    `json:"account_id"`
	WorkspaceID  string    `json:"workspace_id"`
	Provider     string    `json:"provider"`
	At           time.Time `json:"at"`
}
type ConsumeResult struct {
	Code         string `json:"code"`
	WindowsReset int    `json:"windows_reset"`
}
type Provider interface {
	Discover(context.Context, Identity) (Snapshot, error)
	Consume(context.Context, Identity, string, string) (ConsumeResult, error)
}
type Options struct {
	OverrideAccountState func(string) (Identity, string)
	Observe              func(Snapshot, Snapshot, []Operation)
	Settings             Settings
	Provider             Provider
	Accounts             func() []Identity
	// AccountEmails maps credential IDs to account e-mails for LentEmails.
	AccountEmails func() map[string]string
	Recover       func(context.Context, Snapshot, Snapshot) error
	Now           func() time.Time
	HasDemand     func(string) bool
	IsIdle        func(string) bool
	AcquireReset  func(context.Context, string) (func(), error)
}
