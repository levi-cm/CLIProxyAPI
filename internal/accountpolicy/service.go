package accountpolicy

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	log "github.com/sirupsen/logrus"
)

type storedState struct {
	Override           RoutingOverride           `json:"routing_override"`
	OverrideIdentity   Identity                  `json:"routing_override_identity"`
	OverrideIdentities []Identity                `json:"routing_override_identities,omitempty"`
	Version            int                       `json:"version"`
	Revision           uint64                    `json:"revision"`
	Settings           Settings                  `json:"settings"`
	Snapshots          map[string]Snapshot       `json:"snapshots"`
	Operations         []Operation               `json:"operations"`
	Schedules          []Schedule                `json:"schedules"`
	Decisions          []Decision                `json:"decisions"`
	Recoveries         map[string]recoveryRecord `json:"recoveries,omitempty"`
	RetryAt            map[string]time.Time      `json:"retry_at,omitempty"`
	WriteFailures      map[string]string         `json:"write_failures,omitempty"`
}
type recoveryRecord struct {
	Before Snapshot `json:"before"`
	After  Snapshot `json:"after"`
}
type discoveryState struct {
	Next      time.Time
	Failures  int
	Identity  Identity
	Requested uint64
}
type Service struct {
	automationRequirementPersisted bool
	settingsUpdateMu               sync.Mutex
	historyCollectionObserver      func(bool)
	mu                             sync.RWMutex
	routingChanged                 chan struct{}
	state                          storedState
	opts                           Options
	locks                          map[string]chan struct{}
	discovery                      map[string]discoveryState
	semaphore                      chan struct{}
	stateDir                       string
	replica                        bool
	// owner reports that Run holds the state directory's owner lock.
	owner bool
	// routingRevision changes whenever force-account or a hold changes.
	routingRevision uint64
	refreshMu       sync.Mutex
	requested       map[string]uint64
	wake            chan struct{}
	creditSamples   map[string][]creditSample
	// creditLedger is nil when its journal is unreadable (see creditLedgerErr).
	creditLedger    *creditLedger
	creditLedgerErr string
}

func clone[T any](v T) T {
	data, _ := json.Marshal(v)
	var out T
	_ = json.Unmarshal(data, &out)
	return out
}

func NewService(opts Options) (*Service, error) {
	opts.Settings = EnforceAutomationRequirement(opts.Settings)
	if err := ValidateSettings(opts.Settings); err != nil {
		return nil, err
	}
	if opts.Provider == nil || opts.Accounts == nil {
		return nil, policyError("invalid_settings", "provider and accounts are required")
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if (opts.Settings.Enabled || opts.Settings.ObservationsEnabled) && opts.Settings.StateDir == "" {
		return nil, policyError("invalid_settings", "enabled account policy or observations require durable state directory")
	}
	s := &Service{opts: opts, stateDir: opts.Settings.StateDir, locks: map[string]chan struct{}{}, discovery: map[string]discoveryState{}, semaphore: make(chan struct{}, 2), requested: map[string]uint64{}, wake: make(chan struct{}, 1), state: storedState{Version: 1, Settings: clone(opts.Settings), Snapshots: map[string]Snapshot{}, Operations: []Operation{}, Schedules: []Schedule{}, Decisions: []Decision{}}}
	seen := map[string]bool{}
	for _, id := range opts.Accounts() {
		if id.CredentialID == "" {
			return nil, policyError("invalid_settings", "empty account credential mapping")
		}
		logical := id.Provider + "\x00" + id.AccountID + "\x00" + id.WorkspaceID
		if id.AccountID != "" && seen[logical] {
			return nil, policyError("conflict", "duplicate logical account ownership")
		}
		seen[logical] = true
	}
	if s.stateDir != "" {
		if err := func() error {
			if !opts.Settings.Enabled && !opts.Settings.ObservationsEnabled {
				return nil
			}
			return os.MkdirAll(s.stateDir, 0700)
		}(); err != nil {
			return nil, policyError("persistence", "cannot create policy state directory")
		}
		data, err := os.ReadFile(filepath.Join(s.stateDir, "state.json"))
		if err == nil {
			if json.Unmarshal(data, &s.state) != nil || s.state.Version != 1 || ValidateSettings(s.state.Settings) != nil || !validStoredRoutingOverride(s.state) {
				return nil, policyError("persistence", "invalid policy journal")
			}
			s.automationRequirementPersisted = s.state.Settings.AutomationRequired
			if s.state.Snapshots == nil {
				s.state.Snapshots = map[string]Snapshot{}
			}
			s.state.Settings.StateDir = s.stateDir
			// Observation collection follows the startup configuration, including journals
			// created before the independent observation setting existed.
			s.state.Settings.ObservationsEnabled = opts.Settings.ObservationsEnabled
			s.state.Settings.UsageHistoryEnabled = opts.Settings.UsageHistoryEnabled
			// Journals written before credit spending existed adopt the startup
			// configuration; once persisted, operator changes stay durable.
			var raw struct {
				Settings map[string]json.RawMessage `json:"settings"`
			}
			if json.Unmarshal(data, &raw) == nil {
				if _, persisted := raw.Settings["credit_spending"]; !persisted {
					s.state.Settings.CreditSpending = opts.Settings.CreditSpending
				}
				if _, persisted := raw.Settings["claude_resets"]; !persisted {
					s.state.Settings.ClaudeResets = opts.Settings.ClaudeResets
				}
			}
			// A replica configured read-only cannot acquire authority from persisted settings.
			if opts.Settings.ReadOnly {
				s.state.Settings.ReadOnly = true
			}
			if s.state.Settings.AutomationRequired || automaticRedemption(s.state.Settings.Automation) || opts.Settings.AutomationRequired {
				s.state.Settings.AutomationRequired = true
				if !automaticRedemption(s.state.Settings.Automation) && automaticRedemption(opts.Settings.Automation) {
					s.state.Settings.Automation = opts.Settings.Automation
				}
				s.state.Settings = EnforceAutomationRequirement(s.state.Settings)
				s.state.Settings.ReadOnly = opts.Settings.ReadOnly
			} else if !opts.Settings.Enabled {
				s.state.Settings.Enabled = false
				s.state.Settings.Automation = "off"
			}
			if !s.state.Settings.AutomationRequired && (opts.Settings.Automation == "off" || opts.Settings.Automation == "notify") {
				s.state.Settings.Automation = opts.Settings.Automation
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, policyError("persistence", "cannot read policy journal")
		}
	}
	s.creditLedger, s.creditLedgerErr = loadCreditLedger(s.stateDir)
	if s.creditLedgerErr != "" {
		log.WithField("file", CreditLedgerFile).Warn("codex credit ledger is unreadable; credit arrivals are not recorded")
	}
	return s, nil
}

func (s *Service) now() time.Time { return s.opts.Now().UTC() }

// Now returns the service clock shared with routing evaluation.
func (s *Service) Now() time.Time { return s.now() }

// RequestRefresh coalesces provider quota and credential events without polling in inference handlers.
func (s *Service) RequestRefresh(id string) {
	s.refreshMu.Lock()
	s.requested[id]++
	s.refreshMu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Writer reports whether this instance owns the state directory and may
// perform provider writes. Replicas and read-only instances never write.
func (s *Service) Writer() bool {
	if s == nil {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.owner && !s.replica && !s.state.Settings.ReadOnly
}

// LockRedemption acquires the redemption lock that fences provider writes
// against deployment cutovers and policy redemption. It fails unless this
// instance is the writer or while another holder owns the lock.
func (s *Service) LockRedemption() (func(), error) {
	if !s.Writer() {
		return nil, policyError("read_only", "only the policy writer may redeem")
	}
	return lockJournal(s.stateDir)
}

// StateDir returns the protected state directory, empty when none is used.
func (s *Service) StateDir() string {
	if s == nil {
		return ""
	}
	return s.stateDir
}

// routingKey identifies the operator controls that decide which accounts may
// route: the force-account override and holds.
func routingKey(settings Settings) string {
	held := make([]string, 0, len(settings.Accounts))
	for id, control := range settings.Accounts {
		if control.Hold {
			held = append(held, id)
		}
	}
	sort.Strings(held)
	return settings.ForceAccount + "\x00" + strings.Join(held, "\x00")
}

// noteRoutingLocked advances the routing revision when force-account or a
// hold differs from before.
func (s *Service) noteRoutingLocked(before string) {
	if routingKey(s.state.Settings) != before {
		s.routingRevision++
	}
}

// RoutingRevision changes whenever force-account or a hold changes, so
// evidence gathered under one routing view is never revived by a later
// change back to it.
func (s *Service) RoutingRevision() uint64 {
	if s == nil {
		return 0
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.routingRevision
}

// ForcedAccount returns the force-account override without copying settings.
func (s *Service) ForcedAccount() string {
	if s == nil {
		return ""
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.state.Settings.ForceAccount
}

// Held reports whether the operator holds account id, without copying settings.
func (s *Service) Held(id string) bool {
	if s == nil {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.state.Settings.Accounts[id].Hold
}

func (s *Service) Settings() Settings {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return clone(s.state.Settings)
}

// RoutingChanges signals publication of new policy evidence. Subscribe before
// reading snapshots so a refill between discovery and the wait cannot be lost.
func (s *Service) RoutingChanges() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.routingChanged == nil {
		s.routingChanged = make(chan struct{})
	}
	return s.routingChanged
}

func (s *Service) signalRoutingLocked() {
	if s.routingChanged != nil {
		close(s.routingChanged)
		s.routingChanged = nil
	}
}

func (s *Service) Snapshot(id string) (Snapshot, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	v, ok := s.state.Snapshots[id]
	return clone(v), ok
}
func (s *Service) Accounts() []Snapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := []Snapshot{}
	for _, v := range s.state.Snapshots {
		out = append(out, clone(v))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Identity.CredentialID < out[j].Identity.CredentialID })
	return out
}
func (s *Service) Decisions() []Decision {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return clone(s.state.Decisions)
}
func (s *Service) Operations() []Operation {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return clone(s.state.Operations)
}
func (s *Service) Schedules() []Schedule {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return clone(s.state.Schedules)
}

// persistLocked makes one atomic replacement of the complete policy state. Failed writes roll back memory.
func (s *Service) persistLocked(before storedState) error {
	if s.replica {
		return nil
	}
	if s.stateDir == "" {
		return nil
	}
	if err := os.MkdirAll(s.stateDir, 0700); err != nil {
		s.state = before
		return policyError("persistence", "cannot create policy state directory")
	}
	unlock, err := lockNamed(s.stateDir, "state.lock")
	if err != nil {
		s.state = before
		return err
	}
	defer unlock()
	if diskData, errRead := os.ReadFile(filepath.Join(s.stateDir, "state.json")); errRead == nil {
		var disk storedState
		if json.Unmarshal(diskData, &disk) != nil || disk.Revision != before.Revision {
			s.state = before
			return policyError("conflict", "policy state changed in another process")
		}
	} else if !errors.Is(errRead, os.ErrNotExist) {
		s.state = before
		return policyError("persistence", "cannot read policy journal revision")
	}
	s.state.Revision = before.Revision + 1
	data, err := json.Marshal(s.state)
	if err != nil {
		s.state = before
		return policyError("persistence", "cannot encode policy journal")
	}
	f, err := os.CreateTemp(s.stateDir, ".state-*")
	if err != nil {
		s.state = before
		return policyError("persistence", "cannot prepare policy journal")
	}
	name := f.Name()
	defer os.Remove(name)
	if err = f.Chmod(0600); err == nil {
		_, err = f.Write(data)
	}
	if err == nil {
		err = f.Sync()
	}
	errClose := f.Close()
	if err == nil {
		err = errClose
	}
	if err == nil {
		err = os.Rename(name, filepath.Join(s.stateDir, "state.json"))
	}
	if err != nil {
		s.state = before
		return policyError("persistence", "cannot commit policy journal")
	}
	dir, errOpen := os.Open(s.stateDir)
	if errOpen == nil {
		err = dir.Sync()
		errClose = dir.Close()
		if err == nil {
			err = errClose
		}
	} else {
		err = errOpen
	}
	if err != nil {
		return policyError("persistence", "cannot synchronize policy journal")
	}
	s.automationRequirementPersisted = s.state.Settings.AutomationRequired
	return nil
}
func (s *Service) MergeSettings(update func(Settings) (Settings, error)) error {
	s.settingsUpdateMu.Lock()
	defer s.settingsUpdateMu.Unlock()
	s.mu.Lock()
	routingBefore := routingKey(s.state.Settings)
	var notify func(bool)
	var collectionEnabled bool
	defer func() {
		s.noteRoutingLocked(routingBefore)
		s.mu.Unlock()
		if notify != nil {
			notify(collectionEnabled)
		}
	}()
	next, err := update(clone(s.state.Settings))
	if err != nil {
		return err
	}
	next, err = s.checkAutomationRequirementLocked(next)
	if err != nil {
		return err
	}
	if err = ValidateSettings(next); err != nil {
		return err
	}
	if !validCreditUnlocks(next, s.now()) {
		return policyError("invalid_settings", "credit reserve unlock exceeds the maximum duration")
	}
	if next.StateDir != s.stateDir {
		return policyError("invalid_settings", "state directory cannot change while running")
	}
	if next.ObservationsEnabled && s.stateDir == "" {
		return policyError("invalid_settings", "enabled observations require durable state directory")
	}
	if s.opts.Settings.ReadOnly && !next.ReadOnly {
		return policyError("read_only", "replica configuration requires read-only mode")
	}
	if s.replica && !next.ReadOnly {
		return policyError("read_only", "another proxy owns automatic redemption")
	}
	if next.ForceAccount != "" && s.state.Override.State == "active" && s.state.Override.ExpiresAt.After(s.now()) {
		return policyError("conflict", "temporary override is active")
	}
	before := clone(s.state)
	s.state.Settings = clone(next)
	if !next.Enabled {
		s.endOverrideLocked("policy-disabled")
	}
	if err := s.persistLocked(before); err != nil {
		return err
	}
	s.signalRoutingLocked()
	if before.Settings.UsageHistoryEnabled != next.UsageHistoryEnabled {
		notify = s.historyCollectionObserver
		collectionEnabled = next.UsageHistoryEnabled
	}
	return nil
}
func (s *Service) UpdateSettings(settings Settings) error {
	return s.MergeSettings(func(Settings) (Settings, error) { return settings, nil })
}
func (s *Service) RecordDecision(d Decision) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if d.At.IsZero() {
		d.At = s.now()
	}
	s.state.Decisions = append(s.state.Decisions, d)
	if len(s.state.Decisions) > 200 {
		s.state.Decisions = s.state.Decisions[len(s.state.Decisions)-200:]
	}
}
func (s *Service) identity(id string) (Identity, error) {
	ids := s.opts.Accounts()
	for _, v := range ids {
		if v.CredentialID == id {
			if v.AccountID != "" {
				for _, other := range ids {
					if other.CredentialID != v.CredentialID && other.Provider == v.Provider && other.AccountID == v.AccountID && other.WorkspaceID == v.WorkspaceID {
						return Identity{}, policyError("conflict", "duplicate logical account ownership")
					}
				}
			}
			return v, nil
		}
	}
	return Identity{}, policyError("unknown_account", "account credential mapping not found")
}
func sameIdentity(a, b Identity) bool {
	return a.CredentialID == b.CredentialID && a.Provider == b.Provider && (a.AccountID == "" || a.AccountID == b.AccountID) && (a.WorkspaceID == "" || a.WorkspaceID == b.WorkspaceID) && a.Generation == b.Generation
}

func sameOwnership(a, b Identity) bool {
	return a.CredentialID == b.CredentialID && a.Provider == b.Provider && a.AccountID == b.AccountID && a.WorkspaceID == b.WorkspaceID
}
func (s *Service) accountLock(ctx context.Context, id Identity) (func(), error) {
	key := id.Provider + "\x00" + id.AccountID + "\x00" + id.WorkspaceID
	if id.AccountID == "" {
		key = id.CredentialID
	}
	s.mu.Lock()
	ch := s.locks[key]
	if ch == nil {
		ch = make(chan struct{}, 1)
		s.locks[key] = ch
	}
	s.mu.Unlock()
	select {
	case ch <- struct{}{}:
		return func() { <-ch }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *Service) Refresh(ctx context.Context, id string) error {
	if id != "" {
		identity, err := s.identity(id)
		if err != nil {
			return err
		}
		unlock, err := s.accountLock(ctx, identity)
		if err != nil {
			return err
		}
		defer unlock()
		_, err = s.discoverLocked(ctx, identity)
		return err
	}
	ids := s.opts.Accounts()
	jobs := make(chan Identity)
	errs := make(chan error, len(ids))
	var wg sync.WaitGroup
	for n := 0; n < 2; n++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for identity := range jobs {
				if err := s.Refresh(ctx, identity.CredentialID); err != nil {
					errs <- err
				}
			}
		}()
	}
	for _, identity := range ids {
		select {
		case jobs <- identity:
		case <-ctx.Done():
			close(jobs)
			wg.Wait()
			return ctx.Err()
		}
	}
	close(jobs)
	wg.Wait()
	close(errs)
	var all []error
	for err := range errs {
		all = append(all, err)
	}
	return errors.Join(all...)
}

func (s *Service) discoverLocked(ctx context.Context, id Identity) (Snapshot, error) {
	started := s.now()
	s.refreshMu.Lock()
	requested := s.requested[id.CredentialID] + s.requested[""]
	s.refreshMu.Unlock()
	select {
	case s.semaphore <- struct{}{}:
	case <-ctx.Done():
		return Snapshot{}, ctx.Err()
	}
	next, errRead := s.opts.Provider.Discover(ctx, id)
	if errRead == nil {
		for _, b := range next.Buckets {
			if math.IsNaN(b.UsedPercent) || math.IsInf(b.UsedPercent, 0) || b.UsedPercent < 0 || b.UsedPercent > 100 {
				errRead = policyError("provider_error", "invalid quota observation")
				next.WritesDisabled = true
				break
			}
		}
	}
	// Promo is not serialized; keep it for the credit ledger only.
	promo := next.Promo
	next = clone(next)
	<-s.semaphore
	now := s.now()
	s.mu.Lock()
	old := s.state.Snapshots[id.CredentialID]
	before := clone(s.state)
	settings := s.state.Settings
	tracking := s.discovery[id.CredentialID]
	if errRead == nil && (!sameIdentity(id, next.Identity) || next.ObservedAt.After(now) || (!old.ObservedAt.IsZero() && next.ObservedAt.Before(old.ObservedAt))) {
		errRead = policyError("identity_mismatch", "provider evidence identity or observation order mismatch")
		next.WritesDisabled = true
	}
	if errRead != nil {
		tracking.Identity = id
		tracking.Requested = requested
		// Retained quota belongs to its last successfully observed owner. A failed
		// discovery after reassignment must not relabel that account's evidence.
		if old.Identity.CredentialID == "" {
			old.Identity = id
		}
		old.LastError = "provider discovery failed"
		old.WritesDisabled = old.WritesDisabled || next.WritesDisabled
		tracking.Failures++
		backoff := time.Duration(1<<min(tracking.Failures, 6)) * time.Second
		var delayed interface{ RetryDelay() time.Duration }
		if errors.As(errRead, &delayed) && delayed.RetryDelay() > backoff {
			backoff = delayed.RetryDelay()
		}
		tracking.Next = now.Add(backoff)
		s.discovery[id.CredentialID] = tracking
		s.state.Snapshots[id.CredentialID] = old
		errSave := s.persistLocked(before)
		s.mu.Unlock()
		if errSave != nil {
			return old, errSave
		}
		return old, policyError("provider_error", "provider discovery failed")
	}
	providerIdentity := next.Identity
	next.Identity = id
	if next.Identity.AccountID == "" {
		next.Identity.AccountID = providerIdentity.AccountID
	}
	if next.Identity.WorkspaceID == "" {
		next.Identity.WorkspaceID = providerIdentity.WorkspaceID
	}
	next.Version = old.Version + 1
	next.ObservedAt = next.ObservedAt.UTC()
	next.InventoryObservedAt = next.InventoryObservedAt.UTC()
	if code := s.state.WriteFailures[id.CredentialID]; code != "" {
		if next.WritesDisabled || next.LastError != "" || code == "consume_schema_changed" {
			next.WritesDisabled = true
			next.LastError = code
		} else {
			// A clean discovery disproves a failure that a discovery reported
			// (identity, usage or inventory format), as a stray error page can.
			// Kept for good, it would let every later credit of the account
			// expire. A changed consume answer stays: no read disproves it.
			delete(s.state.WriteFailures, id.CredentialID)
			log.WithFields(log.Fields{"auth": id.CredentialID, "code": code}).Warn("account policy: write failure cleared after a clean discovery; redemption resumes")
		}
	}
	for i := range next.Buckets {
		next.Buckets[i].ObservedAt = next.Buckets[i].ObservedAt.UTC()
		next.Buckets[i].ResetAt = next.Buckets[i].ResetAt.UTC()
	}
	for i := range next.Credits {
		next.Credits[i].GrantedAt = next.Credits[i].GrantedAt.UTC()
		if next.Credits[i].ExpiresAt != nil {
			instant := next.Credits[i].ExpiresAt.UTC()
			next.Credits[i].ExpiresAt = &instant
		}
	}
	// A consume no_credit result is newer authoritative evidence than a lagging
	// inventory GET. Keep the selected benefit unavailable until its details change.
	for _, op := range s.state.Operations {
		if op.CredentialID != id.CredentialID || !invalidatedCredit(op, next) {
			continue
		}
		for i := range next.Credits {
			if next.Credits[i].ID == op.CreditID {
				next.Credits[i].Status = "unavailable"
				next.InventoryComplete = false
			}
		}
	}
	s.state.Snapshots[id.CredentialID] = clone(next)
	s.recordCreditSampleLocked(id.CredentialID, next)
	for i, op := range s.state.Operations {
		if op.CredentialID == id.CredentialID && unresolved(op.State) && confirmedRecovery(op, next) {
			op.State = "confirmed"
			op.Error = ""
			op.After = &next
			op.UpdatedAt = now
			s.state.Operations[i] = clone(op)
		}
	}
	// After confirmation, so a reset redeemed in this observation reads as redeemed.
	s.observeCreditLedgerLocked(next, promo)
	recoveryBefore := clone(old)
	recoveryBefore.Identity.Generation = id.Generation
	recoveryBefore.ObservedAt = started
	if settings.Enabled && s.opts.Recover != nil && recovered(recoveryBefore, next) {
		if s.state.Recoveries == nil {
			s.state.Recoveries = map[string]recoveryRecord{}
		}
		s.state.Recoveries[id.CredentialID] = recoveryRecord{Before: recoveryBefore, After: clone(next)}
	}
	pendingRecovery, hasRecovery := s.state.Recoveries[id.CredentialID]
	if hasRecovery {
		pendingRecovery.Before.Identity.Generation = id.Generation
		pendingRecovery.Before.ObservedAt = started
	}
	interval := 5 * time.Minute
	if next.ActiveRequests > 0 || next.ActiveBindings > 0 {
		interval = time.Minute
	}
	if s.opts.IsIdle != nil && !s.opts.IsIdle(id.CredentialID) {
		interval = time.Minute
	}
	for _, c := range next.Credits {
		if c.ExpiresAt != nil && c.ExpiresAt.After(now) && c.ExpiresAt.Sub(now) <= time.Hour {
			interval = time.Minute
		}
	}
	tracking = discoveryState{Next: now.Add(observationDelay(interval, settings.FreshnessSeconds, id.CredentialID))}
	tracking.Identity = id
	tracking.Requested = requested
	s.discovery[id.CredentialID] = tracking
	errSave := s.persistLocked(before)
	if errSave == nil && !hasRecovery {
		s.signalRoutingLocked()
	}
	archivedOperations := clone(s.state.Operations)
	s.mu.Unlock()
	s.notifyObservation(old, next, archivedOperations)
	_ = s.MaintainOverride()
	if errSave != nil {
		return next, errSave
	}
	if hasRecovery {
		// Reconciliation publishes the manager's quota state after the
		// observation. Wake waiters only once both snapshots are available.
		defer func() {
			s.mu.Lock()
			s.signalRoutingLocked()
			s.mu.Unlock()
		}()
	}
	if settings.Enabled && s.opts.Recover != nil && hasRecovery && recovered(pendingRecovery.Before, next) {
		if current, errCurrent := s.identity(id.CredentialID); errCurrent == nil && sameIdentity(id, current) {
			if errRecover := s.opts.Recover(ctx, pendingRecovery.Before, next); errRecover != nil {
				s.mu.Lock()
				beforeFailure := clone(s.state)
				failed := s.state.Snapshots[id.CredentialID]
				failed.LastError = "local cooldown reconciliation pending"
				s.state.Snapshots[id.CredentialID] = failed
				errSaveFailure := s.persistLocked(beforeFailure)
				s.mu.Unlock()
				if errSaveFailure != nil {
					return next, errSaveFailure
				}
				return next, policyError("recovery_failed", "local cooldown reconciliation failed")
			}
			s.mu.Lock()
			beforeRecovery := clone(s.state)
			delete(s.state.Recoveries, id.CredentialID)
			errPersist := s.persistLocked(beforeRecovery)
			s.mu.Unlock()
			if errPersist != nil {
				return next, errPersist
			}
		}
	}
	return next, nil
}

func recovered(before, after Snapshot) bool {
	if before.Identity.CredentialID == "" || !sameIdentity(before.Identity, after.Identity) || after.ObservedAt.Before(before.ObservedAt) {
		return false
	}
	for _, old := range before.Buckets {
		for _, next := range after.Buckets {
			if old.Scope != next.Scope || old.Model != next.Model || old.DurationSeconds != next.DurationSeconds || next.ObservedAt.Before(old.ObservedAt) {
				continue
			}
			if next.Allowed != nil && !*next.Allowed || next.UsedPercent >= 100 {
				continue
			}
			if (old.UsedPercent >= 100 || old.Allowed != nil && !*old.Allowed) || (next.ResetAt.After(old.ResetAt) && next.UsedPercent < old.UsedPercent) {
				return true
			}
		}
	}
	return false
}

func (s *Service) Schedule(id, creditID string, at time.Time) (Schedule, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	settings := s.state.Settings
	if settings.ReadOnly {
		return Schedule{}, policyError("read_only", "scheduled reset writes are read-only")
	}
	snapshot, ok := s.state.Snapshots[id]
	if !ok {
		return Schedule{}, policyError("unknown_account", "account snapshot not found")
	}
	credit, ok := findCredit(snapshot, creditID)
	if !ok {
		return Schedule{}, policyError("unknown_credit", "selected credit not found")
	}
	now := s.now()
	if !fresh(snapshot.InventoryObservedAt, now, settings.FreshnessSeconds) || snapshot.LastError != "" || snapshot.WritesDisabled {
		return Schedule{}, policyError("stale_evidence", "fresh verified credit inventory is required")
	}
	if snapshot.Identity.AccountID == "" || snapshot.Identity.WorkspaceID == "" || snapshot.Identity.Provider == "" {
		return Schedule{}, policyError("identity_mismatch", "scheduled resets require verified account ownership")
	}
	if !at.After(now) || !usableCredit(credit, settings, now) || credit.ExpiresAt != nil && !at.Before(*credit.ExpiresAt) {
		return Schedule{}, policyError("invalid_schedule", "schedule must be before selected credit expiry and after current time")
	}
	sch := Schedule{ID: uuid.NewString(), CredentialID: id, CreditID: creditID, AccountID: snapshot.Identity.AccountID, WorkspaceID: snapshot.Identity.WorkspaceID, Provider: snapshot.Identity.Provider, At: at.UTC()}
	before := clone(s.state)
	for _, old := range s.state.Schedules {
		if old.CredentialID == id && old.CreditID == creditID {
			return Schedule{}, policyError("conflict", "credit already has a schedule")
		}
	}
	s.state.Schedules = append(s.state.Schedules, sch)
	return sch, s.persistLocked(before)
}
func (s *Service) CancelSchedule(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	before := clone(s.state)
	for i, sch := range s.state.Schedules {
		if sch.ID == id {
			s.state.Schedules = append(s.state.Schedules[:i], s.state.Schedules[i+1:]...)
			return s.persistLocked(before)
		}
	}
	return policyError("unknown_schedule", "schedule not found")
}
func findCredit(snapshot Snapshot, id string) (Credit, bool) {
	for _, credit := range snapshot.Credits {
		if credit.ID == id {
			return credit, true
		}
	}
	return Credit{}, false
}

func (s *Service) Run(ctx context.Context) {
	var releaseOwner func()
	defer func() {
		if releaseOwner != nil {
			s.mu.Lock()
			s.owner = false
			s.mu.Unlock()
			releaseOwner()
		}
	}()
	acquireOwner := func() {
		settings := s.Settings()
		if releaseOwner != nil || (!settings.Enabled && !settings.ObservationsEnabled) || s.stateDir == "" {
			return
		}
		_ = os.MkdirAll(s.stateDir, 0700)
		unlock, err := lockNamed(s.stateDir, "owner.lock")
		if err != nil {
			s.mu.Lock()
			s.replica = true
			s.state.Settings.ReadOnly = true
			s.mu.Unlock()
		} else {
			releaseOwner = unlock
			s.mu.Lock()
			s.owner = true
			// Another owner may have written the ledger since startup.
			s.creditLedger, s.creditLedgerErr = loadCreditLedger(s.stateDir)
			s.mu.Unlock()
		}
	}
	acquireOwner()
	var workers sync.WaitGroup
	var workMu sync.Mutex
	busy := map[string]bool{}
	defer workers.Wait()
	dispatch := func() {
		// Startup must durably latch automatic redemption even before any account
		// exists. Only the owner of the scheduler journal may perform this write.
		if releaseOwner != nil {
			s.mu.Lock()
			if s.state.Settings.AutomationRequired && !s.automationRequirementPersisted {
				if err := s.persistLocked(clone(s.state)); err != nil {
					log.WithField("code", "automation_lock_persistence").Error("cannot persist permanent automatic reset requirement; retrying")
				}
			}
			s.mu.Unlock()
		}
		_ = s.MaintainOverride()
		settings := s.Settings()
		if !settings.Enabled && !settings.ObservationsEnabled {
			return
		}
		for _, identity := range s.opts.Accounts() {
			workMu.Lock()
			if busy[identity.CredentialID] {
				workMu.Unlock()
				continue
			}
			busy[identity.CredentialID] = true
			workMu.Unlock()
			workers.Add(1)
			go func(account Identity) {
				defer workers.Done()
				defer func() { workMu.Lock(); delete(busy, account.CredentialID); workMu.Unlock() }()
				_ = s.tickAccount(ctx, account)
			}(identity)
		}
	}
	dispatch()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			acquireOwner()
			dispatch()
		case <-s.wake:
			acquireOwner()
			dispatch()
		}
	}
}
