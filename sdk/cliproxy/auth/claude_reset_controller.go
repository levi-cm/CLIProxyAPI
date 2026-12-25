package auth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/claudereset"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	log "github.com/sirupsen/logrus"
)

// The Claude reset controller spends Claude subscription reset grants
// automatically; internal/claudereset holds the decision rules. It reads
// provider state freely, but every journal write and provider write happens
// while it holds the account-policy redemption lock (the deployment fence) and
// the writer gate is open. Each claim is journaled before it is sent.
const (
	claudeResetTick         = time.Minute
	claudeResetStartDelay   = 90 * time.Second
	claudeResetInventoryAge = time.Hour
	// claudeResetNearAge refreshes inventory this often while a trigger is close.
	claudeResetNearAge = 5 * time.Minute
	// claudeResetNearMargin widens the need threshold for early refreshes.
	claudeResetNearMargin = 20.0
	// claudeResetClaimAge is the maximum age of the target's inventory at claim.
	claudeResetClaimAge = 90 * time.Second
	// claudeResetCallTimeout bounds one control-plane call; it never applies to
	// inference traffic.
	claudeResetCallTimeout = 30 * time.Second
	claudeResetRetryEvery  = time.Minute
	// claudeResetDropPoints is the usage drop that shows a vanished grant was
	// spent rather than expired.
	claudeResetDropPoints = 10.0
)

// A busy redemption lock is retried every claudeResetLockRetry, up to
// claudeResetLockAttempts tries (about 30s) per tick. Tests shorten the wait.
var (
	claudeResetLockRetry    = 2 * time.Second
	claudeResetLockAttempts = 15
)

// ClaudeResetClient talks to Anthropic's reset program for one account.
type ClaudeResetClient interface {
	// Status reads usage and the reset inventory, plus the same usage rendered
	// as unified rate-limit headers for the passive observation path.
	Status(ctx context.Context, a *Auth, accessToken string) (claudereset.Observation, http.Header, error)
	// Identity returns the token's account and organization UUIDs.
	Identity(ctx context.Context, a *Auth, accessToken string) (accountUUID, organizationUUID string, err error)
	// Claim spends one reset. A nil error carries the provider's result; any
	// error means the outcome is unknown.
	Claim(ctx context.Context, a *Auth, accessToken, organizationUUID, grantID, requestID string) (string, error)
}

// ClaudeResetOptions connects the controller to its host.
type ClaudeResetOptions struct {
	// Gate reports whether claims are allowed, and a reason when they are not.
	// "off" means the operator disabled automatic Claude resets.
	Gate func() (bool, string)
	// Lock acquires the redemption lock shared with the deployment runner and
	// account-policy redemption; it fails while another holder owns it.
	Lock func() (func(), error)
	// StateDir returns the account-policy state directory for the journal.
	StateDir func() string
	// Held reports operator holds; held accounts never serve restored allowance.
	Held func(id string) bool
	// Lent reports accounts another person also uses (nil: none). Their open
	// allowance never decides whether an own account needs a reset, and their
	// own grants are spent only by the last call, when they would expire.
	Lent func(a *Auth) bool
	// Revision changes whenever force-account or a hold changes (nil: never),
	// so refusal evidence from one routing view is not revived by a change back.
	Revision func() uint64
	// Forced returns the credential routing is forced to, empty when none;
	// while set, no other account serves.
	Forced func() string
	// Now overrides the clock in tests.
	Now func() time.Time
}

type claudeResetController struct {
	m      *Manager
	client ClaudeResetClient
	opts   ClaudeResetOptions
	cancel context.CancelFunc
	done   chan struct{}
	wake   chan struct{}

	mu          sync.Mutex
	recoveries  map[string]*claudeRecoveryProgress
	journal     *claudereset.Journal
	journalErr  string
	statuses    map[string]claudeResetStatusEntry
	bearers     map[string]claudeResetBearer
	tokenTried  map[string]time.Time
	plan        claudereset.Plan
	evaluatedAt time.Time
	allowed     bool
	gateReason  string
}

// claudeResetStatusEntry is one inventory read, bound to the registration,
// stored identity and verified bearer token it was read with.
type claudeResetStatusEntry struct {
	epoch   uint64
	account string
	org     string
	bearer  string
	obs     claudereset.Observation
	err     string
	tried   time.Time
}

// claudeRecoveryProgress is one spent reset's recovery in this process: the
// execution fence is taken once, and each routing recovery step runs once.
type claudeRecoveryProgress struct {
	fenced      bool
	weekly      bool
	fableModels bool
}

// claudeResetBearer is the provider-reported identity of one access token.
type claudeResetBearer struct {
	account string
	org     string
}

// StartClaudeResetController starts automatic Claude reset redemption.
func (m *Manager) StartClaudeResetController(ctx context.Context, client ClaudeResetClient, opts ClaudeResetOptions) {
	if m == nil || client == nil || opts.Gate == nil || opts.Lock == nil || opts.StateDir == nil {
		return
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Held == nil {
		opts.Held = func(string) bool { return false }
	}
	if opts.Forced == nil {
		opts.Forced = func() string { return "" }
	}
	runCtx, cancel := context.WithCancel(ctx)
	c := newClaudeResetController(m, client, opts)
	c.cancel, c.done = cancel, make(chan struct{})
	m.claudeResetMu.Lock()
	previous := m.claudeResets
	m.claudeResets = c
	m.claudeResetMu.Unlock()
	if previous != nil {
		previous.stop()
	}
	go func() {
		defer close(c.done)
		timer := time.NewTimer(claudeResetStartDelay)
		defer timer.Stop()
		select {
		case <-runCtx.Done():
			return
		case <-timer.C:
		}
		ticker := time.NewTicker(claudeResetTick)
		defer ticker.Stop()
		for {
			c.tick(runCtx)
			select {
			case <-runCtx.Done():
				return
			case <-ticker.C:
			case <-c.wake:
			}
		}
	}()
}

func newClaudeResetController(m *Manager, client ClaudeResetClient, opts ClaudeResetOptions) *claudeResetController {
	return &claudeResetController{m: m, client: client, opts: opts, statuses: map[string]claudeResetStatusEntry{},
		bearers: map[string]claudeResetBearer{}, tokenTried: map[string]time.Time{}, recoveries: map[string]*claudeRecoveryProgress{}, wake: make(chan struct{}, 1)}
}

// StopClaudeResetController stops the controller and waits for an in-flight
// claim to finish, so writer ownership is never released under a claim.
func (m *Manager) StopClaudeResetController() {
	if m == nil {
		return
	}
	m.claudeResetMu.Lock()
	c := m.claudeResets
	m.claudeResetMu.Unlock()
	if c != nil {
		c.stop()
	}
}

func (c *claudeResetController) stop() {
	if c.cancel != nil {
		c.cancel()
	}
	if c.done != nil {
		<-c.done
	}
}

// noteClaudeWindowRefusal remembers, on the logical request, a Claude attempt
// that Anthropic refused for the weekly or the Fable window (from the failed
// result's rate-limit headers). It becomes need only if the request finally
// fails; another account serving the retry means the fleet served it. Other
// refusals (5-hour window, entitlement or request-scoped limits) never count.
func (m *Manager) noteClaudeWindowRefusal(result Result, headers http.Header) {
	if m == nil || result.Success || len(headers) == 0 || !strings.EqualFold(strings.TrimSpace(result.Provider), "claude") {
		return
	}
	lease, ok := result.Options.Metadata[policyRequestLeaseMetadataKey].(*policyRequestLease)
	if !ok || lease == nil {
		return
	}
	// The result names the resolved model, so an alias route keeps its Fable
	// attribution; 7d_oi on a non-Fable model (an overage cap) is not Fable.
	_, weekly := ClaudeRejectedWindows(headers)
	fable := strings.EqualFold(claudeHeader(headers, "Anthropic-Ratelimit-Unified-"+claudeFableWindow+"-Status"), "rejected") && claudeFableModel(result.Model)
	if !weekly && !fable {
		return
	}
	lease.mu.Lock()
	lease.claudeWeeklyRefused = lease.claudeWeeklyRefused || weekly
	lease.claudeFableRefused = lease.claudeFableRefused || fable
	lease.mu.Unlock()
}

// noteClaudeRequestOutcome publishes Claude reset need when a request on a
// Claude route finally failed with a refusal: the window refusals its attempts
// collected, and a local refusal because every credential was cooling down.
// A local refusal counts only when the controller confirms that the cooldowns
// come from exhausted weekly or Fable windows. It wakes the controller.
func (m *Manager) noteClaudeRequestOutcome(providers []string, model string, err error, lease *policyRequestLease) {
	if m == nil || err == nil {
		return
	}
	var cooldown *modelCooldownError
	var selection *Error
	// Selection refused the route: every credential cooling down, possibly
	// alongside ones that cannot serve at all (auth_unavailable).
	// account_policy_unavailable: the policy selector found no eligible
	// account, for example a forced account whose cooldown was restored.
	local := (errors.As(err, &cooldown) && cooldown != nil) ||
		(errors.As(err, &selection) && selection != nil &&
			(selection.Code == "auth_unavailable" || selection.Code == "model_cooldown" || selection.Code == "account_policy_unavailable"))
	if !local && statusCodeFromError(err) != 429 {
		return
	}
	if !containsClaudeProvider(providers) {
		return
	}
	key := strings.ToLower(canonicalModelKey(model))
	// Window refusals were attributed from Claude results with their resolved
	// models, so an alias route keeps them.
	weekly, fable := false, false
	if lease != nil {
		lease.mu.Lock()
		weekly, fable = lease.claudeWeeklyRefused, lease.claudeFableRefused
		lease.mu.Unlock()
	}
	if !weekly && !fable && !local {
		return
	}
	// A local refusal's cause is judged now, against the fleet at refusal
	// time; later changes cannot give it a weekly or Fable cause.
	m.claudeResetMu.Lock()
	c := m.claudeResets
	m.claudeResetMu.Unlock()
	if c == nil {
		return
	}
	var pool *claudePool
	if lease != nil {
		pool = lease.claudePool
	}
	if pool == nil || c.routePool(c.claudeAuths(), pool.model).view() != pool.view() {
		// Without the pool the request started under, or when holds,
		// force-account or credentials changed while it ran (the request may
		// have been refused because of the change), this is not need.
		c.poke()
		return
	}
	// A local refusal's cause is judged now, against the accounts the request
	// could use when it started; later changes cannot give it a weekly or
	// Fable cause.
	localWeekly, localFable := false, false
	if local {
		localWeekly, localFable = c.localRefusalCauses(pool)
		localFable = localFable && m.claudeFableRoute(key)
	}
	if !weekly && !fable && !localWeekly && !localFable {
		// Without a confirmed cause this is not need, but fresher inventory
		// may confirm the next refusal: wake the controller.
		c.poke()
		return
	}
	m.recordClaudeRefusals(c, time.Now().UTC(), *pool, weekly, fable, localWeekly, localFable)
}

func containsClaudeProvider(providers []string) bool {
	for _, provider := range providers {
		if strings.EqualFold(strings.TrimSpace(provider), "claude") {
			return true
		}
	}
	return false
}

// ClaudeRejectedWindows reports which Claude usage windows a rate-limit
// response rejected: the 5-hour and weekly windows by their individual
// statuses, or by a rejected aggregate claim whose representative window has
// no individual status. An allowed or malformed individual status is never
// overridden by the aggregate.
func ClaudeRejectedWindows(headers http.Header) (fiveHour, weekly bool) {
	status := func(name string) string { return strings.ToLower(claudeHeader(headers, name)) }
	fiveHourStatus := status("Anthropic-Ratelimit-Unified-5h-Status")
	weeklyStatus := status("Anthropic-Ratelimit-Unified-7d-Status")
	fiveHour, weekly = fiveHourStatus == "rejected", weeklyStatus == "rejected"
	if status("Anthropic-Ratelimit-Unified-Status") == "rejected" {
		switch status("Anthropic-Ratelimit-Unified-Representative-Claim") {
		case "five_hour":
			fiveHour = fiveHour || fiveHourStatus == ""
		case "seven_day":
			weekly = weekly || weeklyStatus == ""
		}
	}
	return fiveHour, weekly
}

// claudeHeader reads a header case-insensitively, trimmed.
func claudeHeader(h http.Header, name string) string {
	if v := h.Get(name); v != "" {
		return strings.TrimSpace(v)
	}
	for k, v := range h {
		if strings.EqualFold(k, name) && len(v) > 0 {
			return strings.TrimSpace(v[0])
		}
	}
	return ""
}

// claudePool is the set of Claude accounts that can serve at one moment:
// healthy, not held and not excluded by force-account. Members are keyed by
// credential, account and organization, so a same-ID replacement differs.
type claudePool struct {
	key      string
	revision uint64
	// model is the route the pool was computed for; "" is the whole fleet.
	model   string
	members map[string]bool
}

// ids returns the credential IDs of the pool's members among auths.
func (p claudePool) ids(auths []*Auth) map[string]bool {
	out := make(map[string]bool, len(p.members))
	for _, a := range auths {
		if p.members[claudePoolMember(a)] {
			out[a.ID] = true
		}
	}
	return out
}

// view identifies the routing view: the members and the routing revision
// they were read under.
func (p claudePool) view() string {
	return strconv.FormatUint(p.revision, 10) + "\x00" + p.key
}

// claudeRefusalPool computes the routing pool of model now. A Claude request
// captures it when it starts, so its refusal is bound to the accounts that
// could serve its route even if a hold or override changes while it runs; nil
// without a controller.
func (m *Manager) claudeRefusalPool(model string) *claudePool {
	if m == nil {
		return nil
	}
	m.claudeResetMu.Lock()
	c := m.claudeResets
	m.claudeResetMu.Unlock()
	if c == nil {
		return nil
	}
	pool := c.routePool(c.claudeAuths(), model)
	return &pool
}

// recordClaudeRefusals stores confirmed need with the routing pool (the
// accounts that could serve) the request was routed under; it counts only
// while that pool is unchanged, so a force-account or hold change cannot hand
// one pool's refusal to accounts that served all along. It wakes the
// controller.
func (m *Manager) recordClaudeRefusals(c *claudeResetController, at time.Time, pool claudePool, weekly, fable, localWeekly, localFable bool) {
	refusal := claudeRefusal{at: at, pool: pool.view(), model: pool.model}
	m.claudeResetMu.Lock()
	if weekly {
		m.claudeRefusals.weekly = refusal
	}
	if fable {
		m.claudeRefusals.fable = refusal
	}
	if localWeekly {
		m.claudeRefusals.localWeekly = refusal
	}
	if localFable {
		m.claudeRefusals.localFable = refusal
	}
	m.claudeResetMu.Unlock()
	c.poke()
}

// pool returns the accounts of auths that can serve now (healthy, not held,
// not excluded by force-account).
func (c *claudeResetController) pool(auths []*Auth) claudePool {
	return c.routePool(auths, "")
}

// routeCapable reports whether a can serve model as selection routes it: the
// credential supports the model, and no model-support failure or disabled
// model state blocks it. Quota cooldowns keep it: a reset restores those.
func (c *claudeResetController) routeCapable(a *Auth, model string, now time.Time) bool {
	if strings.TrimSpace(model) == "" {
		return true
	}
	if !c.m.authSupportsRouteModel(registry.GetGlobalRegistry(), a, model) {
		return false
	}
	keys := map[string]bool{canonicalModelKey(model): true}
	if key := c.m.selectionModelKeyForAuth(a, model); key != "" {
		keys[key] = true
	}
	for stateModel, state := range a.ModelStates {
		if state == nil || !keys[canonicalModelKey(stateModel)] {
			continue
		}
		if state.Status == StatusDisabled || (state.Unavailable && state.NextRetryAfter.After(now) && isModelSupportResultError(state.LastError)) {
			return false
		}
	}
	return true
}

// routePool is pool restricted to the accounts that can serve model.
func (c *claudeResetController) routePool(auths []*Auth, model string) claudePool {
	revision := func() uint64 {
		if c.opts.Revision == nil {
			return 0
		}
		return c.opts.Revision()
	}
	now := c.now()
	// Holds and force-account are read between two reads of the routing
	// revision. Every change to them advances it in the same critical section,
	// so equal reads mean one consistent view.
	for attempt := 0; attempt < 3; attempt++ {
		before := revision()
		forced := ""
		if c.opts.Forced != nil {
			forced = c.opts.Forced()
		}
		ids := make([]string, 0, len(auths))
		members := make(map[string]bool, len(auths))
		for _, a := range auths {
			if c.healthyFor(a, forced, now) && c.routeCapable(a, model, now) {
				member := claudePoolMember(a)
				ids = append(ids, member)
				members[member] = true
			}
		}
		if revision() != before {
			continue
		}
		sort.Strings(ids)
		return claudePool{key: strings.Join(ids, "\x00"), revision: before, model: model, members: members}
	}
	// Routing keeps changing: a view no refusal or plan can match.
	return claudePool{key: "unstable\x00" + uuid.NewString(), model: model, members: map[string]bool{}}
}

func claudePoolMember(a *Auth) string {
	account, org := claudeResetIdentity(a)
	return a.ID + "|" + account + "|" + org
}

// claudeFableRoute reports whether route resolves to a Fable model on any
// Claude credential, so a neutral alias (for example "fable") keeps its Fable
// attribution on a local refusal that happened before any upstream attempt.
func (m *Manager) claudeFableRoute(route string) bool {
	if claudeFableModel(route) {
		return true
	}
	for _, a := range m.List() {
		if isClaudeAuth(a) && claudeFableModel(m.selectionModelKeyForAuth(a, route)) {
			return true
		}
	}
	return false
}

func (c *claudeResetController) poke() {
	if c == nil {
		return
	}
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

// claudeRefusal is confirmed need, the routing view (claudePool.view) it was
// refused under and the route model that view was computed for.
type claudeRefusal struct {
	at    time.Time
	pool  string
	model string
}

// claudeNeedViews are the routing views (and their route models) of the
// refusals a decision counted as weekly and Fable need.
type claudeNeedViews struct {
	weekly, weeklyModel string
	fable, fableModel   string
}

// forTrigger returns the view and route model a claim with trigger relies on.
func (v claudeNeedViews) forTrigger(trigger string) (string, string) {
	switch trigger {
	case claudereset.TriggerWeeklyNeed:
		return v.weekly, v.weeklyModel
	case claudereset.TriggerFableNeed:
		return v.fable, v.fableModel
	}
	return "", ""
}

type claudeRefusals struct {
	weekly, fable, localWeekly, localFable claudeRefusal
}

func (m *Manager) claudeRefusalTimes() claudeRefusals {
	m.claudeResetMu.Lock()
	defer m.claudeResetMu.Unlock()
	return m.claudeRefusals
}

func (c *claudeResetController) now() time.Time { return c.opts.Now().UTC() }

func (c *claudeResetController) tick(ctx context.Context) {
	allowed, reason := c.opts.Gate()
	c.mu.Lock()
	c.allowed, c.gateReason = allowed, reason
	c.mu.Unlock()
	if allowed && !c.ensureJournal() {
		allowed = false
	}

	auths := c.claudeAuths()
	now := c.now()
	c.refresh(ctx, auths, func(e claudeResetStatusEntry) bool { return now.Sub(e.obs.ObservedAt) >= claudeResetInventoryAge })
	// A refresh may have renewed tokens: decide on the current credentials.
	auths = c.claudeAuths()
	plan := c.evaluate(auths, "")
	// Passive usage only decides when to read early; decisions use verified reads.
	if allowed && (c.near(plan) || c.near(c.estimate(auths))) {
		now = c.now()
		c.refresh(ctx, auths, func(e claudeResetStatusEntry) bool {
			age := now.Sub(e.obs.ObservedAt)
			// In a last call every minute counts: such accounts are read each
			// tick, so a grant the provider accepts again is seen at once.
			return age >= claudeResetNearAge || age >= claudeResetTick/2 && inLastCall(e.obs, now)
		})
		auths = c.claudeAuths()
		plan = c.evaluate(auths, "")
	}
	if !allowed || ctx.Err() != nil || (plan.Claim == nil && !c.hasJournalWork()) {
		return
	}
	unlock, err := c.lock(ctx)
	if err != nil {
		log.Debugf("claude reset: redemption lock unavailable: %v", err)
		return
	}
	defer unlock()
	if !c.gateOpen() || !c.reloadJournal() {
		return
	}
	c.recoverLocal(ctx)
	c.recoverPending(ctx)
	// Several grants can be in their last call at once: try each in this tick,
	// so a grant whose account fails locally never holds up the others.
	if claims := claudereset.LastCallClaims(c.input(c.claudeAuths(), "", false)); len(claims) > 0 {
		for _, claim := range claims {
			if ctx.Err() != nil || !c.gateOpen() {
				return
			}
			c.claim(ctx, claim)
		}
		return
	}
	plan = c.evaluate(c.claudeAuths(), "")
	if plan.Claim == nil || ctx.Err() != nil {
		return
	}
	c.claim(ctx, *plan.Claim)
}

// lock takes the redemption lock. Codex redemption and the deployment runner
// hold it only briefly, so a busy lock is retried for a while instead of
// costing the whole tick: the last call has few ticks.
func (c *claudeResetController) lock(ctx context.Context) (func(), error) {
	for attempt := 1; ; attempt++ {
		unlock, err := c.opts.Lock()
		if err == nil || attempt >= claudeResetLockAttempts {
			return unlock, err
		}
		timer := time.NewTimer(claudeResetLockRetry)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, err
		case <-timer.C:
		}
	}
}

func (c *claudeResetController) gateOpen() bool {
	allowed, _ := c.opts.Gate()
	return allowed
}

// reloadJournal re-reads the journal under the redemption lock, so decisions
// see every operation, including one another process journaled.
func (c *claudeResetController) reloadJournal() bool {
	c.mu.Lock()
	j := c.journal
	c.mu.Unlock()
	if j == nil {
		return false
	}
	if err := j.Reload(); err != nil {
		log.WithError(err).Error("claude reset: journal reload failed; claims paused")
		return false
	}
	return true
}

// hasJournalWork reports unresolved claims or unfinished local recoveries.
func (c *claudeResetController) hasJournalWork() bool {
	now := c.now()
	for _, op := range c.operations() {
		if op.State == claudereset.OpPending || (op.State == claudereset.OpDone && !op.Recovered && now.Before(claudereset.RecoveryUntil(op))) {
			return true
		}
	}
	return false
}

// near reports whether a trigger may fire soon, which justifies fresher reads.
func (c *claudeResetController) near(plan claudereset.Plan) bool {
	if plan.Claim != nil || c.hasJournalWork() {
		return true
	}
	limit := claudereset.HeadroomThreshold + claudeResetNearMargin
	if plan.Weekly.Headroom < limit || plan.Fable.Headroom < limit {
		return true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	for _, e := range c.statuses {
		for _, g := range e.obs.Grants {
			if g.EndsAt.IsZero() || g.ResetsLeft <= 0 || !g.EndsAt.After(now) {
				continue
			}
			if g.EndsAt.Sub(now) <= claudereset.ExpiryGuard {
				return true
			}
			// A grant that ends before its account renews may be spent once
			// the account is used up: a nearly used one is read often.
			if g.ClearsWeek && e.obs.Weekly.ResetAt.After(g.EndsAt) && e.obs.Weekly.Used >= 100-limit ||
				g.ClearsFable && e.obs.Fable.ResetAt.After(g.EndsAt) && e.obs.Fable.Used >= 100-limit {
				return true
			}
		}
	}
	return false
}

// inLastCall reports whether obs lists a grant with resets left whose last
// call is open or opens within a tick.
func inLastCall(obs claudereset.Observation, now time.Time) bool {
	for _, g := range obs.Grants {
		if g.ResetsLeft > 0 && g.EndsAt.After(now) && g.EndsAt.Sub(now) <= claudereset.LastCall+claudeResetTick {
			return true
		}
	}
	return false
}

func (c *claudeResetController) ensureJournal() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.journal != nil {
		return true
	}
	j, err := claudereset.OpenJournal(c.opts.StateDir())
	if err != nil {
		if c.journalErr == "" {
			log.WithError(err).Error("claude reset: journal unavailable; automatic resets are paused")
		}
		c.journalErr = "journal unavailable"
		return false
	}
	c.journal, c.journalErr = j, ""
	return true
}

func (c *claudeResetController) operations() []claudereset.Operation {
	c.mu.Lock()
	j := c.journal
	c.mu.Unlock()
	if j == nil {
		return nil
	}
	return j.Operations()
}

func (c *claudeResetController) saveOp(op claudereset.Operation) error {
	c.mu.Lock()
	j := c.journal
	c.mu.Unlock()
	if j == nil {
		return errors.New("journal unavailable")
	}
	return j.Save(op)
}

func (c *claudeResetController) claudeAuths() []*Auth {
	// Only Claude credentials are cloned: a request captures its pool from here.
	c.m.mu.RLock()
	defer c.m.mu.RUnlock()
	var out []*Auth
	for _, a := range c.m.auths {
		if isClaudeAuth(a) {
			out = append(out, a.Clone())
		}
	}
	return out
}

func (c *claudeResetController) healthy(a *Auth) bool {
	forced := ""
	if c.opts.Forced != nil {
		forced = c.opts.Forced()
	}
	return c.healthyFor(a, forced, c.now())
}

// healthyFor is healthy with the force-account override already read. It
// mirrors selection's credential checks (isAuthBlockedForModel): a disabled,
// terminally unauthorized or expired-token credential cannot serve, so it
// neither counts as open allowance nor receives a reset.
func (c *claudeResetController) healthyFor(a *Auth, forced string, now time.Time) bool {
	if a == nil || a.Disabled || a.Status == StatusDisabled || hasUnauthorizedAuthFailure(a) || accessTokenExpired(a, now) || c.opts.Held(a.ID) || (c.opts.Lent != nil && c.opts.Lent(a)) {
		return false
	}
	return forced == "" || forced == a.ID
}

func claudeResetIdentity(a *Auth) (string, string) {
	account, _ := a.Metadata["account_uuid"].(string)
	org, _ := a.Metadata["organization_uuid"].(string)
	return strings.ToLower(strings.TrimSpace(account)), strings.ToLower(strings.TrimSpace(org))
}

func claudeResetBearerKey(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:16])
}

// refresh reads the inventory of every Claude account whose entry is due,
// including accounts that cannot serve right now, so the last call knows their
// grants. An expiring token is refreshed first for an account never read in
// this process or whose grant nears its last call; the last call spends
// whatever the local state.
func (c *claudeResetController) refresh(ctx context.Context, auths []*Auth, due func(claudeResetStatusEntry) bool) {
	for _, a := range auths {
		if ctx.Err() != nil {
			return
		}
		if refreshed, ok := c.readableToken(ctx, a); ok {
			a = refreshed
		} else {
			continue
		}
		account, org := claudeResetIdentity(a)
		c.mu.Lock()
		e, ok := c.statuses[a.ID]
		c.mu.Unlock()
		retryAfter := time.Minute
		// A failed read is retried less often, but never in a last call,
		// where each minute is an attempt.
		if e.err != "" && !inLastCall(e.obs, c.now()) {
			retryAfter = claudeResetNearAge
		}
		same := ok && e.epoch == a.RegistrationEpoch && e.account == account && e.org == org && e.bearer == claudeResetBearerKey(authAccessToken(a))
		if same && (!due(e) || c.now().Sub(e.tried) < retryAfter) {
			continue
		}
		c.readStatus(ctx, a, "", "")
	}
}

// readableToken returns a with a token fit for a read. It renews the token of
// an account never read in this process when it expires (at most every
// claudeResetNearAge), and of an account whose grant nears its last call when
// it expires (at most once per tick) or looks rejected: marked unauthorized or
// its last read failed (at most every claudeResetNearAge, since a renewal
// rotates the refresh token). Other accounts keep their token as routing
// renews it. ok is false when a due renewal failed.
func (c *claudeResetController) readableToken(ctx context.Context, a *Auth) (*Auth, bool) {
	now := c.now()
	soon := c.lastCallSoon(a.ID)
	c.mu.Lock()
	e := c.statuses[a.ID]
	last := c.tokenTried[a.ID]
	c.mu.Unlock()
	expiring := !a.HasValidAccessToken(now.Add(2 * time.Minute))
	// A rejected token is renewed near a last call, and on an account never
	// read yet: after a restart no grant is known, so "near" cannot be told.
	// There only the token checks count (a 401 on the credential, a failed
	// identity check of the token, a 401/403 from the usage endpoint), not a
	// busy or failing usage endpoint. Renewals stay at most every 5 minutes.
	unauthorized := hasUnauthorizedAuthFailure(a)
	rejected := soon && (unauthorized || e.err != "") ||
		e.obs.ObservedAt.IsZero() && (unauthorized || e.err == claudeResetErrTokenIdentity || e.err == claudeResetErrTokenRejected)
	spacing := claudeResetNearAge
	switch {
	case expiring && soon:
		spacing = claudeResetTick / 2
	case expiring && e.obs.ObservedAt.IsZero(), rejected:
	default:
		return a, true
	}
	if now.Sub(last) < spacing {
		return a, true
	}
	c.mu.Lock()
	c.tokenTried[a.ID] = now
	c.mu.Unlock()
	var refreshed *Auth
	var err error
	if expiring {
		refreshed, _, err = c.claimToken(ctx, a)
	} else {
		refreshed, err = c.m.ForceRefreshAuth(ctx, a.ID)
	}
	if err != nil || refreshed == nil {
		c.setStatusError(a.ID, "token refresh failed")
		return a, false
	}
	return refreshed, true
}

// claudeResetErrTokenIdentity is the read error of a token the provider does
// not accept for the credential's identity, such as a revoked one.
const claudeResetErrTokenIdentity = "token identity does not match the credential"

// claudeResetErrTokenRejected is the read error of a token the usage endpoint
// refused (401 or 403).
const claudeResetErrTokenRejected = "access token rejected by the usage endpoint"

// ErrClaudeResetTokenRejected marks a ClaudeResetClient read refused for the
// access token, so the controller can renew it.
var ErrClaudeResetTokenRejected = errors.New("claude reset: access token rejected")

// claudeResetLastCallLead starts reading accounts outside routing this long
// before their grants' last call, so a verified read is ready when it opens.
const claudeResetLastCallLead = 15 * time.Minute

// lastCallSoon reports whether the account's last inventory, verified or not,
// lists a grant with resets left whose last call is open or opens soon.
func (c *claudeResetController) lastCallSoon(id string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	for _, g := range c.statuses[id].obs.Grants {
		if !g.EndsAt.IsZero() && g.ResetsLeft > 0 && g.EndsAt.Sub(now) <= claudereset.LastCall+claudeResetLastCallLead && g.EndsAt.After(now) {
			return true
		}
	}
	return false
}

// bearerIdentity returns the provider identity of token, cached per token.
func (c *claudeResetController) bearerIdentity(ctx context.Context, a *Auth, token string) (claudeResetBearer, bool) {
	key := claudeResetBearerKey(token)
	c.mu.Lock()
	cached, ok := c.bearers[key]
	c.mu.Unlock()
	if ok {
		return cached, true
	}
	callCtx, cancel := context.WithTimeout(ctx, claudeResetCallTimeout)
	account, org, err := c.client.Identity(callCtx, a, token)
	cancel()
	if err != nil {
		return claudeResetBearer{}, false
	}
	b := claudeResetBearer{account: strings.ToLower(strings.TrimSpace(account)), org: strings.ToLower(strings.TrimSpace(org))}
	c.mu.Lock()
	if len(c.bearers) >= 64 {
		c.bearers = map[string]claudeResetBearer{}
	}
	c.bearers[key] = b
	c.mu.Unlock()
	return b, true
}

// readStatus reads a's inventory with its current token. It succeeds only when
// the token's provider identity matches the stored credential identity (and,
// when given, the expected one), so the inventory is decision-grade for that
// account. Reads of other identities are discarded.
func (c *claudeResetController) readStatus(ctx context.Context, a *Auth, wantAccount, wantOrg string) (claudereset.Observation, bool) {
	started := c.now()
	account, org := claudeResetIdentity(a)
	c.mu.Lock()
	e := c.statuses[a.ID]
	if e.epoch != a.RegistrationEpoch || e.account != account || e.org != org {
		e = claudeResetStatusEntry{epoch: a.RegistrationEpoch, account: account, org: org}
	}
	e.tried = started
	c.statuses[a.ID] = e
	c.mu.Unlock()
	token := authAccessToken(a)
	if exp, ok := a.AccessTokenExpirationTime(); token == "" || account == "" || org == "" || (ok && !exp.IsZero() && !exp.After(started)) {
		c.setStatusError(a.ID, "access token or identity unavailable")
		return claudereset.Observation{}, false
	}
	if wantAccount != "" && (account != wantAccount || org != wantOrg) {
		c.setStatusError(a.ID, "credential identity changed")
		return claudereset.Observation{}, false
	}
	bearer, ok := c.bearerIdentity(ctx, a, token)
	if !ok || bearer.account != account || bearer.org != org {
		c.setStatusError(a.ID, claudeResetErrTokenIdentity)
		return claudereset.Observation{}, false
	}
	callCtx, cancel := context.WithTimeout(ctx, claudeResetCallTimeout)
	obs, headers, err := c.client.Status(callCtx, a, token)
	cancel()
	if err != nil {
		log.Debugf("claude reset: inventory read failed for %s: %v", a.ID, err)
		msg := "inventory read failed"
		if errors.Is(err, ErrClaudeResetTokenRejected) {
			msg = claudeResetErrTokenRejected
		}
		c.setStatusError(a.ID, msg)
		return claudereset.Observation{}, false
	}
	obs.ObservedAt = started
	for _, w := range []*claudereset.Window{&obs.Weekly, &obs.Fable, &obs.Session} {
		if w.Known {
			w.ObservedAt = started
		}
	}
	c.mu.Lock()
	c.statuses[a.ID] = claudeResetStatusEntry{epoch: a.RegistrationEpoch, account: account, org: org, bearer: claudeResetBearerKey(token), obs: obs, tried: started}
	c.mu.Unlock()
	if len(headers) > 0 {
		c.m.observeClaudeUsage(a.ID, a.RegistrationEpoch, headers, started)
	}
	return obs, true
}

func (c *claudeResetController) setStatusError(id, msg string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.statuses[id]
	e.err = msg
	c.statuses[id] = e
}

// verifiedEntry returns a's inventory when it was read with the credential's
// current token, registration and identity, and that token verified as that
// account. Anything else is not decision-grade evidence.
func (c *claudeResetController) verifiedEntry(a *Auth) (claudeResetStatusEntry, bool) {
	account, org := claudeResetIdentity(a)
	e := c.statuses[a.ID]
	if e.obs.ObservedAt.IsZero() || e.epoch != a.RegistrationEpoch || e.account != account || e.org != org || e.bearer != claudeResetBearerKey(authAccessToken(a)) {
		return claudeResetStatusEntry{}, false
	}
	if b, ok := c.bearers[e.bearer]; !ok || b.account != account || b.org != org {
		return claudeResetStatusEntry{}, false
	}
	return e, true
}

// accounts builds the decision view: verified inventory, operator holds and
// journal history. withSignals also overlays unverified passive usage; that
// view only decides when to read early, never what to spend.
func (c *claudeResetController) accounts(auths []*Auth, history claudereset.History, withSignals bool) []claudereset.Account {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]claudereset.Account, 0, len(auths))
	for _, a := range auths {
		account, _ := claudeResetIdentity(a)
		acct := claudereset.Account{ID: a.ID, Healthy: c.healthy(a)}
		for _, key := range []string{claudereset.AccountKey(account, a.ID), claudereset.AccountKey("", a.ID)} {
			if history.Pending[key] {
				acct.Pending = true
			}
			for grant := range history.PendingGrants[key] {
				if acct.PendingGrants == nil {
					acct.PendingGrants = map[string]bool{}
				}
				acct.PendingGrants[grant] = true
			}
			for grant, at := range history.GrantClaimAt[key] {
				if acct.GrantClaimedAt == nil {
					acct.GrantClaimedAt = map[string]time.Time{}
				}
				if at.After(acct.GrantClaimedAt[grant]) {
					acct.GrantClaimedAt[grant] = at
				}
			}
			if history.Unrecovered[key] {
				acct.Unrecovered = true
			}
			if history.BackoffUntil[key].After(acct.BackoffUntil) {
				acct.BackoffUntil = history.BackoffUntil[key]
			}
			if history.LastClaimAt[key].After(acct.LastClaimAt) {
				acct.LastClaimAt = history.LastClaimAt[key]
			}
		}
		if e, ok := c.verifiedEntry(a); ok {
			acct.Observation = e.obs
		}
		if withSignals {
			mergeClaudeSignals(&acct, a)
		}
		out = append(out, acct)
	}
	return out
}

// evaluate decides on verified evidence and records the plan. ignoreOp leaves
// one journaled operation out, for re-deciding that unresolved claim.
func (c *claudeResetController) evaluate(auths []*Auth, ignoreOp string) claudereset.Plan {
	plan, _ := c.evaluatePool(auths, ignoreOp)
	return plan
}

// claimView sets t's routing view from the views of the decision that planned
// a claim with trigger.
func (t *claimTarget) claimView(views claudeNeedViews, trigger string) {
	t.pool, t.poolModel = views.forTrigger(trigger)
}

// evaluatePool is evaluate that also returns the routing pool whose refusals
// it counted as need.
func (c *claudeResetController) evaluatePool(auths []*Auth, ignoreOp string) (claudereset.Plan, claudeNeedViews) {
	in, pool := c.inputPool(auths, ignoreOp, false)
	plan := claudereset.Decide(in)
	if ignoreOp == "" {
		c.mu.Lock()
		c.plan, c.evaluatedAt = plan, in.Now
		c.mu.Unlock()
	}
	return plan, pool
}

// estimate decides on verified and passive evidence, only to pace reads.
func (c *claudeResetController) estimate(auths []*Auth) claudereset.Plan {
	return claudereset.Decide(c.input(auths, "", true))
}

func (c *claudeResetController) input(auths []*Auth, ignoreOp string, withSignals bool) claudereset.Input {
	in, _ := c.inputPool(auths, ignoreOp, withSignals)
	return in
}

func (c *claudeResetController) inputPool(auths []*Auth, ignoreOp string, withSignals bool) (claudereset.Input, claudeNeedViews) {
	now := c.now()
	ops := c.operations()
	if ignoreOp != "" {
		kept := ops[:0]
		for _, op := range ops {
			if op.ID != ignoreOp {
				kept = append(kept, op)
			}
		}
		ops = kept
	}
	history := claudereset.Summarize(ops, now)
	in := claudereset.Input{Now: now, LastNeedClaimAt: history.LastNeedClaimAt, NeedClaims24h: history.NeedClaims24h}
	// Health comes from the same routing snapshot as the pool, so the plan and
	// the view it counts refusals for agree.
	snapshot := c.pool(auths)
	in.Accounts = c.accounts(auths, history, withSignals)
	for i, a := range auths {
		in.Accounts[i].Healthy = snapshot.members[claudePoolMember(a)]
	}
	// Need is a refusal Anthropic attributed to the window, or a local refusal
	// while every account of its route is blocked by that window, and only
	// while that route's pool is unchanged. The scope then counts only the
	// accounts that can serve that route.
	r := c.m.claudeRefusalTimes()
	routes := map[string]claudePool{"": snapshot}
	current := func(model string) claudePool {
		p, ok := routes[model]
		if !ok {
			p = c.routePool(auths, model)
			routes[model] = p
		}
		return p
	}
	latest := func(refusals ...claudeRefusal) (time.Time, claudeRefusal) {
		var best claudeRefusal
		for _, refusal := range refusals {
			if refusal.at.After(best.at) && refusal.pool == current(refusal.model).view() {
				best = refusal
			}
		}
		return best.at, best
	}
	var views claudeNeedViews
	var weekly, fable claudeRefusal
	in.ClaudeDemandAt, weekly = latest(r.weekly, r.localWeekly)
	in.FableDemandAt, fable = latest(r.fable, r.localFable)
	if !in.ClaudeDemandAt.IsZero() {
		in.WeeklyRoute = current(weekly.model).ids(auths)
		views.weekly, views.weeklyModel = weekly.pool, weekly.model
	}
	if !in.FableDemandAt.IsZero() {
		in.FableRoute = current(fable.model).ids(auths)
		views.fable, views.fableModel = fable.pool, fable.model
	}
	return in, views
}

// localRefusalCauses reports whether a local refusal right now is caused by
// exhausted weekly windows, or by exhausted weekly or Fable windows, across
// every account of pool, the accounts the request could use when it started
// (verified inventory or cooldowns ending at the window's reset).
func (c *claudeResetController) localRefusalCauses(pool *claudePool) (weekly, fable bool) {
	auths := c.claudeAuths()
	now := c.now()
	// Classification needs only inventory and cooldowns, not the journal.
	accts := c.accounts(auths, claudereset.History{}, false)
	matched := 0
	for i, a := range auths {
		member := pool.members[claudePoolMember(a)]
		accts[i].Healthy = member
		if member {
			matched++
		}
	}
	if matched != len(pool.members) {
		// A starting member is gone: its block cannot be confirmed.
		return false, false
	}
	return fleetCooling(auths, accts, false, now), fleetCooling(auths, accts, true, now)
}

// windowOut reports a window the evidence shows used up.
func windowOut(obs claudereset.Observation, name string, w claudereset.Window) bool {
	if w.Known && w.Used >= 100 {
		return true
	}
	for _, exhausted := range obs.Exhausted {
		if exhausted == name {
			return true
		}
	}
	return false
}

// cooldownCausedBy reports an active quota cooldown on a that ends at reset:
// the credential-wide one, or a model's (Fable models only when fable).
func cooldownCausedBy(a *Auth, reset time.Time, fable bool, now time.Time) bool {
	if reset.IsZero() {
		return false
	}
	active := func(q QuotaState, retry time.Time, lastErr *Error) bool {
		until := quotaCooldownUntil(q, retry)
		return policyQuotaFailure(q, lastErr) && until.After(now) && causedBy(until, reset)
	}
	if !fable && active(a.Quota, a.NextRetryAfter, a.LastError) {
		return true
	}
	for model, state := range a.ModelStates {
		if state != nil && (!fable || claudeFableModel(model)) && active(state.Quota, state.NextRetryAfter, state.LastError) {
			return true
		}
	}
	return false
}

// weeklyCooldown reports an active quota cooldown that only the weekly window
// can explain: it ends at the weekly reset and not at the Fable reset.
func weeklyCooldown(a *Auth, acct claudereset.Account, now time.Time) bool {
	if acct.Fable.ResetAt.IsZero() || causedBy(acct.Weekly.ResetAt, acct.Fable.ResetAt) || causedBy(acct.Fable.ResetAt, acct.Weekly.ResetAt) {
		return false
	}
	return cooldownCausedBy(a, acct.Weekly.ResetAt, false, now)
}

// fleetCooling reports whether every healthy account is blocked by its weekly
// window (or, for fable, by its weekly or Fable window), according to verified
// inventory or a cooldown caused by that window.
func fleetCooling(auths []*Auth, accts []claudereset.Account, fable bool, now time.Time) bool {
	seen, restorable := false, false
	for i, a := range auths {
		acct := accts[i]
		if !acct.Healthy {
			continue
		}
		seen = true
		// Exhaustion evidence counts only when fresh and from the window that
		// is running now; a renewed or stale reading proves nothing. A cooldown
		// proves a weekly cause only when its deadline cannot also be the
		// Fable window's: the two usually renew together, and a Fable refusal
		// can block the whole credential while weekly allowance remains.
		weeklyOut := (acct.Weekly.Current(now) && windowOut(acct.Observation, claudereset.WindowWeekly, acct.Weekly)) || weeklyCooldown(a, acct, now)
		if weeklyOut {
			// A weekly reset restores this account for weekly need.
			restorable = restorable || !fable
			continue
		}
		// A verified full 5-hour window blocks the account as the decision
		// counts it, but no reset grant reopens it.
		if claudereset.SessionBlocked(acct, now) {
			continue
		}
		if fable && ((acct.Fable.Current(now) && windowOut(acct.Observation, claudereset.WindowFable, acct.Fable)) || cooldownCausedBy(a, acct.Fable.ResetAt, true, now)) {
			restorable = true
			continue
		}
		return false
	}
	// A fleet blocked only by 5-hour windows is not need: no grant helps.
	return seen && restorable
}

// mergeClaudeSignals overlays each usage window from response headers or the
// usage poller when that window was observed after the inventory. A header
// without a reset keeps the known reset time.
func mergeClaudeSignals(acct *claudereset.Account, a *Auth) {
	observed := a.Quota.ObservedAt
	if observed.IsZero() || len(a.Quota.Signals) == 0 {
		return
	}
	merge := func(name string, w *claudereset.Window) {
		if !observed.After(w.ObservedAt) {
			return
		}
		prefix := "Anthropic-Ratelimit-Unified-" + name + "-"
		raw := strings.TrimSpace(a.Quota.Signals[http.CanonicalHeaderKey(prefix+"Utilization")])
		status := strings.ToLower(strings.TrimSpace(a.Quota.Signals[http.CanonicalHeaderKey(prefix+"Status")]))
		used, errUsed := strconv.ParseFloat(raw, 64)
		switch {
		case errUsed == nil && !math.IsNaN(used) && !math.IsInf(used, 0) && used >= 0:
			used *= 100
		case status == "rejected":
			used = 100
		default:
			return
		}
		if status == "rejected" && used < 100 {
			used = 100
		}
		next := claudereset.Window{Known: true, Used: used, ResetAt: w.ResetAt, ObservedAt: observed}
		if seconds, errReset := strconv.ParseInt(strings.TrimSpace(a.Quota.Signals[http.CanonicalHeaderKey(prefix+"Reset")]), 10, 64); errReset == nil && seconds > 0 {
			next.ResetAt = time.Unix(seconds, 0).UTC()
		}
		*w = next
	}
	merge("7d", &acct.Weekly)
	merge(claudeFiveHourWindow, &acct.Session)
	merge(claudeFableWindow, &acct.Fable)
}

// claimToken returns a valid access token, refreshing it when it expires soon.
func (c *claudeResetController) claimToken(ctx context.Context, a *Auth) (*Auth, string, error) {
	if !a.HasValidAccessToken(c.now().Add(2 * time.Minute)) {
		refreshed, err := c.m.ForceRefreshAuth(ctx, a.ID)
		if err != nil {
			return nil, "", err
		}
		a = refreshed
	}
	token := authAccessToken(a)
	if token == "" {
		return nil, "", errors.New("access token unavailable")
	}
	return a, token, nil
}

// claimTarget is the credential, token and verified read a claim is bound to.
type claimTarget struct {
	auth  *Auth
	token string
	obs   claudereset.Observation
	// pool is the routing view (claudePool.view) whose refusal justified a
	// need claim, computed for route poolModel.
	pool      string
	poolModel string
}

// reconcileTarget is target for read-only reconciliation: operator
// holds and force-account restrict where claims are sent, not whether a
// verified read may settle an earlier claim.
func (c *claudeResetController) reconcileTarget(ctx context.Context, id, wantAccount, wantOrg string) (claimTarget, bool) {
	return c.target(ctx, id, wantAccount, wantOrg, false)
}

// target refreshes the token if it expires soon, then re-reads the inventory
// with it. The claim must use the same verified token, registration and
// identity as this read. eligible also requires that the account may receive a
// claim; a last call drops that requirement.
func (c *claudeResetController) target(ctx context.Context, id, wantAccount, wantOrg string, eligible bool) (claimTarget, bool) {
	a, ok := c.m.GetByID(id)
	if !ok || !isClaudeAuth(a) {
		return claimTarget{}, false
	}
	a, token, err := c.claimToken(ctx, a)
	if err != nil {
		return claimTarget{}, false
	}
	obs, ok := c.readStatus(ctx, a, wantAccount, wantOrg)
	if !ok {
		return claimTarget{}, false
	}
	t := claimTarget{auth: a, token: token, obs: obs}
	return t, c.unchanged(t, eligible)
}

// poolChanged reports a need claim or resend whose routing view, the one
// whose refusal justified it, changed after it was planned. Expiry and last
// call claims need no refusal.
func (c *claudeResetController) poolChanged(t claimTarget, op claudereset.Operation) bool {
	need := op.Trigger == claudereset.TriggerWeeklyNeed || op.Trigger == claudereset.TriggerFableNeed
	return need && (t.pool == "" || c.routePool(c.claudeAuths(), t.poolModel).view() != t.pool)
}

// exhaustedChanged reports an exhausted claim the decision no longer makes,
// taken again just before sending: allowance may have opened on another
// account (a hold lifted, a window renewed) since it was planned.
func (c *claudeResetController) exhaustedChanged(op claudereset.Operation) bool {
	if op.Trigger != claudereset.TriggerExhausted {
		return false
	}
	plan := c.evaluate(c.claudeAuths(), op.ID)
	return !sameClaim(plan.Claim, claudereset.Claim{AccountID: op.CredentialID, GrantID: op.GrantID, Trigger: op.Trigger})
}

// unchanged reports whether the credential is still exactly as it was read;
// eligible also requires that it may receive a claim (healthy, not held, not
// excluded by force-account).
func (c *claudeResetController) unchanged(t claimTarget, eligible bool) bool {
	current, ok := c.m.GetByID(t.auth.ID)
	// Eligibility comes from one routing snapshot, so a hold and a
	// force-account change are never read from two policy states.
	if !ok || current.RegistrationEpoch != t.auth.RegistrationEpoch || authAccessToken(current) != t.token ||
		(eligible && !c.pool([]*Auth{current}).members[claudePoolMember(current)]) {
		return false
	}
	readAccount, readOrg := claudeResetIdentity(t.auth)
	account, org := claudeResetIdentity(current)
	return account == readAccount && org == readOrg
}

func findGrant(obs claudereset.Observation, id string) (claudereset.Grant, bool) {
	for _, g := range obs.Grants {
		if g.ID == id {
			return g, true
		}
	}
	return claudereset.Grant{}, false
}

// sameGeneration reports whether g is the grant op was made on: a claim
// journaled with its grant's end matches only a grant with that end, as a
// later grant may carry the same id.
func sameGeneration(op claudereset.Operation, g claudereset.Grant) bool {
	return op.GrantEndsAt.IsZero() || sameGrantEnd(g.EndsAt, op.GrantEndsAt)
}

// sendable reports whether op may go out against obs: its grant generation is
// still listed and has not ended. A claim is never sent after its grant
// ended, nor against a later grant that carries the same id.
func sendable(op claudereset.Operation, obs claudereset.Observation, now time.Time) bool {
	g, ok := findGrant(obs, op.GrantID)
	return ok && sameGeneration(op, g) && (op.GrantEndsAt.IsZero() || now.Before(op.GrantEndsAt))
}

func sameClaim(a *claudereset.Claim, b claudereset.Claim) bool {
	return a != nil && a.AccountID == b.AccountID && a.GrantID == b.GrantID && a.Trigger == b.Trigger
}

func baseline(clears bool, w claudereset.Window) *claudereset.WindowBaseline {
	if !clears || !w.Known {
		return nil
	}
	return &claudereset.WindowBaseline{Used: w.Used, ResetAt: w.ResetAt}
}

// claim re-reads the target with a verified token, repeats the decision on
// that read and submits only if it still holds.
func (c *claudeResetController) claim(ctx context.Context, planned claudereset.Claim) {
	fields := log.Fields{"auth": planned.AccountID, "grant": planned.GrantID, "trigger": planned.Trigger}
	// A last call spends the grant whatever the account's routing state.
	t, ok := c.target(ctx, planned.AccountID, "", "", planned.Trigger != claudereset.TriggerLastCall)
	if !ok {
		return
	}
	decided, views := planned, claudeNeedViews{}
	if planned.Trigger == claudereset.TriggerLastCall {
		// Each last-call grant stands alone: it only has to still qualify on
		// the fresh read, whichever grant the decision would pick first.
		if !c.lastCallDue(planned.AccountID, planned.GrantID, "") {
			return
		}
	} else {
		var verified claudereset.Plan
		verified, views = c.evaluatePool(c.claudeAuths(), "")
		if !sameClaim(verified.Claim, planned) {
			return
		}
		decided = *verified.Claim
	}
	t.claimView(views, decided.Trigger)
	grant, ok := findGrant(t.obs, planned.GrantID)
	if !ok {
		return
	}
	account, org := claudeResetIdentity(t.auth)
	now := c.now()
	op := claudereset.Operation{
		ID: uuid.NewString(), RequestID: uuid.NewString(), CredentialID: t.auth.ID, AccountUUID: account, OrganizationUUID: org,
		GrantID: grant.ID, GrantLabel: grant.Label, Class: decided.Class, ClearsWeekly: grant.ClearsWeek, ClearsFable: grant.ClearsFable,
		Trigger: decided.Trigger, Reason: decided.Reason, ResetsLeftBefore: grant.ResetsLeft, GrantEndsAt: grant.EndsAt,
		WeeklyBefore: baseline(grant.ClearsWeek, t.obs.Weekly), FableBefore: baseline(grant.ClearsFable, t.obs.Fable),
		State: claudereset.OpPending, CreatedAt: now, UpdatedAt: now,
	}
	log.WithFields(fields).WithField("reason", op.Reason).Info("claude reset: claiming reset")
	c.submit(ctx, t, op)
}

// submit sends op's claim and settles it. The attempt is journaled before the
// request leaves, so a crash never hides a sent claim, and a resend reuses the
// request ID, which the provider treats as the same claim. After journaling it
// re-checks the gate, the credential, the inventory age and the resend window,
// and the request is bounded by that window. New selections of the account
// wait while the claim and its local recovery run.
func (c *claudeResetController) submit(ctx context.Context, t claimTarget, op claudereset.Operation) {
	c.submitAs(ctx, t, op, false)
}

// submitAs is submit; operator sends the claim on last-call terms, as an
// operator asked for it now, whatever first triggered it.
func (c *claudeResetController) submitAs(ctx context.Context, t claimTarget, op claudereset.Operation, operator bool) {
	fields := log.Fields{"auth": op.CredentialID, "grant": op.GrantID, "trigger": op.Trigger, "operation": op.ID}
	release, errReserve := c.m.AcquirePolicyReset(ctx, op.CredentialID)
	if errReserve != nil {
		return
	}
	defer release()
	op.Attempts++
	op.UpdatedAt = c.now()
	if errSave := c.saveOp(op); errSave != nil {
		log.WithFields(fields).WithError(errSave).Error("claude reset: cannot journal claim; not sent")
		return
	}
	deadline := op.CreatedAt.Add(claudereset.ClaimRetryWindow)
	// A claim whose grant has reached its last call is sent on last-call terms,
	// whatever first triggered it.
	lastCall := operator || op.OperatorRequested || op.Trigger == claudereset.TriggerLastCall || op.Trigger == claudereset.TriggerManual || c.lastCallDue(op.CredentialID, op.GrantID, op.ID)
	if !c.gateOpen() || !c.unchanged(t, !lastCall) || (!lastCall && (c.poolChanged(t, op) || c.exhaustedChanged(op))) || !c.now().Before(deadline) || c.now().Sub(t.obs.ObservedAt) > claudeResetClaimAge || !sendable(op, t.obs, c.now()) {
		if op.Attempts == 1 {
			op.State, op.Result, op.UpdatedAt = claudereset.OpFailed, claudereset.ResultNotSent, c.now()
			_ = c.saveOp(op)
		}
		return
	}
	// Sampled after the checks, so the request never outlives the window.
	timeout := claudeResetCallTimeout
	if left := deadline.Sub(c.now()); left < timeout {
		timeout = left
	}
	if timeout <= 0 {
		return
	}
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	result, err := c.client.Claim(callCtx, t.auth, t.token, op.OrganizationUUID, op.GrantID, op.RequestID)
	cancel()
	if err != nil {
		log.WithFields(fields).Warn("claude reset: claim outcome unknown; it will be retried with the same request id")
		return
	}
	op.ConfirmedAt = c.now()
	switch result {
	case "reset", "already_used":
		op.State, op.Result = claudereset.OpDone, result
	default:
		if op.Attempts > 1 {
			// A refused resend says nothing about an earlier attempt whose
			// outcome was lost: that one may have landed while the inventory
			// still shows the old count. Only fewer resets left settles it now;
			// otherwise the claim stays pending (quarantined and counted against
			// the cap) until the post-window reconciliation decides.
			obs, ok := c.readStatus(ctx, t.auth, op.AccountUUID, op.OrganizationUUID)
			if ok {
				if consumed, known := settled(op, obs, c.now()); known && consumed {
					op.State, op.Result = claudereset.OpDone, claudereset.ResultReconciled
					break
				}
			}
			log.WithFields(fields).WithField("result", result).Info("claude reset: resend refused; claim stays pending until reconciliation")
			return
		}
		op.State, op.Result = claudereset.OpFailed, result
	}
	op.UpdatedAt = c.now()
	if errSave := c.saveOp(op); errSave != nil {
		log.WithFields(fields).WithError(errSave).Error("claude reset: cannot journal claim outcome")
		return
	}
	if op.State == claudereset.OpDone {
		log.WithFields(fields).WithField("result", op.Result).Info("claude reset: reset redeemed")
		c.recover(ctx, op, false)
		return
	}
	log.WithFields(fields).WithField("result", op.Result).Warn("claude reset: claim refused; account paused for automatic resets")
}

// settled decides op from a verified inventory read of the same identity:
// fewer resets left means spent, the same count means not spent. A vanished
// grant, or a later grant that carries the same id, counts as spent only when
// a cleared window is reported, fell at least claudeResetDropPoints below its
// own baseline and has not renewed naturally. known is false when the
// evidence cannot decide.
func settled(op claudereset.Operation, obs claudereset.Observation, now time.Time) (consumed bool, known bool) {
	if g, ok := findGrant(obs, op.GrantID); ok && sameGeneration(op, g) {
		return g.ResetsLeft < op.ResetsLeftBefore, true
	}
	for _, item := range []struct {
		before *claudereset.WindowBaseline
		after  claudereset.Window
	}{{op.WeeklyBefore, obs.Weekly}, {op.FableBefore, obs.Fable}} {
		if item.before == nil || !item.after.Known || item.before.ResetAt.IsZero() || !now.Before(item.before.ResetAt) {
			continue
		}
		if item.after.Used <= item.before.Used-claudeResetDropPoints {
			return true, true
		}
	}
	return false, false
}

// recoverPending resolves unresolved claims. Each starts from a fresh read
// verified for the journaled identity: a spent reset is settled at once. An
// unspent one is resent with the same request ID only within the retry window
// and only if the decision still selects the same grant. Later the inventory
// settles it, and a claim that still cannot be decided after UnresolvedAfter
// ends its account's quarantine as unresolved, still counted as spent.
func (c *claudeResetController) recoverPending(ctx context.Context) {
	for _, op := range c.operations() {
		if op.State != claudereset.OpPending || ctx.Err() != nil {
			continue
		}
		now := c.now()
		age := now.Sub(op.CreatedAt)
		every := claudeResetRetryEvery
		if op.Trigger == claudereset.TriggerLastCall || op.Trigger == claudereset.TriggerManual || op.OperatorRequested || c.lastCallDue(op.CredentialID, op.GrantID, op.ID) {
			// Every tick: the cutoff leaves few attempts.
			every = claudeResetRetryEvery / 2
		}
		if age < claudereset.ClaimRetryWindow && now.Sub(op.UpdatedAt) < every {
			continue
		}
		if t, ok := c.reconcileTarget(ctx, op.CredentialID, op.AccountUUID, op.OrganizationUUID); ok {
			// Judge renewal at the read's completion, not before it.
			consumed, known := settled(op, t.obs, c.now())
			switch {
			case known && consumed:
				c.settle(ctx, op, claudereset.OpDone, claudereset.ResultReconciled)
				continue
			case known && age >= claudereset.ClaimRetryWindow:
				c.settle(ctx, op, claudereset.OpFailed, claudereset.ResultNotConsumed)
				continue
			case known:
				// Several grants can be in their last call at once, so the
				// resend only needs this grant to still qualify, not to be the
				// one the decision would pick first. That holds for a claim
				// first made on another trigger too: the decision now names the
				// last call, so the trigger check below would strand it.
				if c.lastCallDue(op.CredentialID, op.GrantID, op.ID) {
					c.submit(ctx, t, op)
					continue
				}
				// An operator's claim, or one an operator took over, is resent
				// while its grant may still be spent: no decision rule applies.
				if op.Trigger == claudereset.TriggerManual || op.OperatorRequested {
					if c.manualDue(op.CredentialID, op.GrantID, op.ID) {
						c.submit(ctx, t, op)
					}
					continue
				}
				if op.Trigger == claudereset.TriggerLastCall {
					continue
				}
				replanned, views := c.evaluatePool(c.claudeAuths(), op.ID)
				// The same trigger must still hold: an expiry claim is not resent
				// on need evidence, nor a need claim on expiry.
				if replanned.Claim != nil && replanned.Claim.AccountID == op.CredentialID && replanned.Claim.GrantID == op.GrantID && replanned.Claim.Trigger == op.Trigger {
					t.claimView(views, op.Trigger)
					c.submit(ctx, t, op)
				}
				continue
			}
		}
		if age < claudereset.UnresolvedAfter {
			continue
		}
		result := claudereset.ResultUnresolved
		if current, okCurrent := c.m.GetByID(op.CredentialID); !okCurrent || !isClaudeAuth(current) {
			result = claudereset.ResultAccountGone
		} else if account, org := claudeResetIdentity(current); account != op.AccountUUID || org != op.OrganizationUUID {
			result = claudereset.ResultIdentityChanged
		}
		c.settle(ctx, op, claudereset.OpFailed, result)
	}
}

// lastCallDue reports whether the account's grant qualifies for the last call
// on verified evidence, leaving ignoreOp (a claim being resent) out of the
// account's history.
func (c *claudeResetController) lastCallDue(accountID, grantID, ignoreOp string) bool {
	in := c.input(c.claudeAuths(), ignoreOp, false)
	for _, a := range in.Accounts {
		if a.ID != accountID {
			continue
		}
		g, ok := findGrant(a.Observation, grantID)
		return ok && claudereset.LastCallUsable(a, g, in.Now)
	}
	return false
}

// manualDue reports whether an operator may spend the account's grant now, on
// verified evidence, leaving ignoreOp (a claim being resent) out of the
// account's history.
func (c *claudeResetController) manualDue(accountID, grantID, ignoreOp string) bool {
	in := c.input(c.claudeAuths(), ignoreOp, false)
	for _, a := range in.Accounts {
		if a.ID != accountID {
			continue
		}
		g, ok := findGrant(a.Observation, grantID)
		return ok && claudereset.ManualUsable(a, g, in.Now)
	}
	return false
}

func (c *claudeResetController) settle(ctx context.Context, op claudereset.Operation, state, result string) {
	op.State, op.Result, op.UpdatedAt = state, result, c.now()
	if state == claudereset.OpDone {
		op.ConfirmedAt = op.UpdatedAt
	}
	if errSave := c.saveOp(op); errSave != nil {
		return
	}
	log.WithFields(log.Fields{"auth": op.CredentialID, "grant": op.GrantID, "operation": op.ID, "result": op.Result}).Info("claude reset: unresolved claim settled")
	if op.State == claudereset.OpDone {
		c.recover(ctx, op, true)
	}
}

// recoverLocal finishes local recovery of spent resets, for example after a
// restart between the claim and its recovery, until it succeeds or the cleared
// windows would have renewed anyway.
func (c *claudeResetController) recoverLocal(ctx context.Context) {
	now := c.now()
	for _, op := range c.operations() {
		if op.State == claudereset.OpDone && !op.Recovered && now.Before(claudereset.RecoveryUntil(op)) && ctx.Err() == nil {
			c.recover(ctx, op, true)
		}
	}
}

// restored reports affirmative evidence that a reset took effect on a cleared
// window: its usage fell clearly below the pre-claim baseline. A reading that
// is merely below 100% may still be the old usage. Without a baseline it falls
// back to the window being open.
func restored(before *claudereset.WindowBaseline, obs claudereset.Observation, name string, w claudereset.Window) bool {
	if windowOut(obs, name, w) {
		return false
	}
	if before == nil || before.Used < claudereset.TargetMinUsed {
		// The window was not exhausted at claim time, so an unchanged reading
		// cannot be mistaken for spendable allowance: open is enough.
		return true
	}
	if !w.Known {
		return false
	}
	drop := math.Min(claudeResetDropPoints, before.Used/2)
	return w.Used <= before.Used-drop && w.Used < before.Used
}

// recover makes routing use the restored allowance at once and records it
// only after the recovery is durable. It first takes a verified inventory read
// of the journaled identity and finishes only once that read shows the cleared
// windows open; cooldowns are cleared on that evidence. reserve holds new
// selections of the account during the recovery when the caller does not.
func (c *claudeResetController) recover(ctx context.Context, op claudereset.Operation, reserve bool) {
	fields := log.Fields{"auth": op.CredentialID, "grant": op.GrantID, "operation": op.ID}
	if reserve {
		release, errReserve := c.m.AcquirePolicyReset(ctx, op.CredentialID)
		if errReserve != nil {
			return
		}
		defer release()
	}
	a, ok := c.m.GetByID(op.CredentialID)
	if !ok {
		return
	}
	c.mu.Lock()
	progress := c.recoveries[op.ID]
	if progress == nil {
		progress = &claudeRecoveryProgress{}
		c.recoveries[op.ID] = progress
	}
	fenced := progress.fenced
	c.mu.Unlock()
	// Results of executions dispatched before now predate the reset; fence
	// them once, before the first read, so none lands as a cooldown while it
	// runs. Later passes keep that boundary, so requests dispatched after the
	// reset keep their own evidence.
	if !fenced {
		// Fence every model: a stale credential-scoped refusal must not re-apply
		// a repaired credential-wide cooldown, even after a Fable-only reset.
		if !c.m.fenceClaudeRecovery(op.CredentialID, op.AccountUUID, op.OrganizationUUID, true) {
			return
		}
		c.mu.Lock()
		progress.fenced = true
		c.mu.Unlock()
	}
	obs, ok := c.readStatus(ctx, a, op.AccountUUID, op.OrganizationUUID)
	if !ok {
		return
	}
	weeklyOpen := !windowOut(obs, claudereset.WindowWeekly, obs.Weekly)
	fableOpen := !windowOut(obs, claudereset.WindowFable, obs.Fable)
	if op.ClearsWeekly {
		weeklyOpen = restored(op.WeeklyBefore, obs, claudereset.WindowWeekly, obs.Weekly)
	}
	if op.ClearsFable {
		fableOpen = restored(op.FableBefore, obs, claudereset.WindowFable, obs.Fable)
	}
	// Each cleared window recovers on its own evidence: a confirmed weekly
	// restore clears weekly cooldowns even while Fable is still unconfirmed.
	// The operation is recovered only when every cleared window is confirmed.
	complete := (!op.ClearsWeekly || weeklyOpen) && (!op.ClearsFable || fableOpen)
	if (!op.ClearsWeekly || !weeklyOpen) && (!op.ClearsFable || !fableOpen) {
		log.WithFields(fields).Debug("claude reset: spent reset not yet visible in inventory; recovery retried")
		return
	}
	confirmed := op.ConfirmedAt
	if confirmed.IsZero() {
		confirmed = op.UpdatedAt
	}
	r := ClaudeResetRecovery{CredentialID: op.CredentialID, AccountUUID: op.AccountUUID, OrganizationUUID: op.OrganizationUUID,
		ClearsWeekly: op.ClearsWeekly, ClearsFable: op.ClearsFable, ConfirmedAt: confirmed,
		WeeklyOpen: weeklyOpen, FableOpen: fableOpen, ObservedAt: obs.ObservedAt,
		SessionFull: obs.Session.Known && obs.Session.Used >= 100, SessionResetAt: obs.Session.ResetAt}
	if op.WeeklyBefore != nil {
		r.WeeklyResetAt = op.WeeklyBefore.ResetAt
	}
	if op.FableBefore != nil {
		r.FableResetAt = op.FableBefore.ResetAt
	}
	// Each window's routing recovery runs once; a later pass recovers only the
	// newly confirmed window and keeps newer observations.
	// Fable models become usable once both windows they draw are confirmed:
	// that pass checks both cleared deadlines for them.
	weeklyOK := !op.ClearsWeekly || weeklyOpen
	fableOK := !op.ClearsFable || fableOpen
	c.mu.Lock()
	newWeekly := op.ClearsWeekly && weeklyOpen && !progress.weekly
	newFableModels := weeklyOK && fableOK && !progress.fableModels
	c.mu.Unlock()
	if newWeekly || newFableModels {
		r.Pass, r.Fenced = &ClaudeResetPass{Weekly: newWeekly, Fable: newFableModels}, true
		if err := c.m.RecoverClaudeReset(ctx, r); err != nil {
			log.WithFields(fields).WithError(err).Warn("claude reset: reset spent but local recovery failed; it will be retried")
			return
		}
		c.mu.Lock()
		progress.weekly = progress.weekly || newWeekly
		progress.fableModels = progress.fableModels || newFableModels
		c.mu.Unlock()
	}
	if !complete {
		log.WithFields(fields).Debug("claude reset: reset partly visible; remaining windows retried")
		return
	}
	op.Recovered = true
	if errSave := c.saveOp(op); errSave != nil {
		log.WithFields(fields).WithError(errSave).Warn("claude reset: cannot journal recovery")
		return
	}
	c.mu.Lock()
	delete(c.recoveries, op.ID)
	c.mu.Unlock()
}

// ClaudeResetGrantStatus is one grant in ClaudeResetStatus.
type ClaudeResetGrantStatus struct {
	claudereset.Grant
	Usable         bool   `json:"usable"`
	UnusableReason string `json:"unusable_reason,omitempty"`
}

// ClaudeResetAccountStatus is one account in ClaudeResetStatus.
type ClaudeResetAccountStatus struct {
	ObservedAt       *time.Time               `json:"observed_at,omitempty"`
	Fresh            bool                     `json:"fresh"`
	Healthy          bool                     `json:"healthy"`
	Pending          bool                     `json:"pending"`
	Error            string                   `json:"error,omitempty"`
	Eligible         bool                     `json:"eligible"`
	IneligibleReason string                   `json:"ineligible_reason,omitempty"`
	AtLimit          bool                     `json:"at_limit"`
	Weekly           claudereset.Window       `json:"weekly"`
	Fable            claudereset.Window       `json:"fable"`
	Session          claudereset.Window       `json:"session"`
	BackoffUntil     *time.Time               `json:"backoff_until,omitempty"`
	Grants           []ClaudeResetGrantStatus `json:"grants"`
	// Identity fingerprints the account's verified identity
	// (ClaudeResetFingerprint); an operator's claim must name it.
	Identity string `json:"identity,omitempty"`
}

// ClaudeResetStatus is the controller's read-only state for management views.
type ClaudeResetStatus struct {
	Mode           string                              `json:"mode"`
	Active         bool                                `json:"active"`
	InactiveReason string                              `json:"inactive_reason,omitempty"`
	EvaluatedAt    *time.Time                          `json:"evaluated_at,omitempty"`
	Weekly         claudereset.ScopeStatus             `json:"weekly"`
	Fable          claudereset.ScopeStatus             `json:"fable"`
	Planned        *claudereset.Claim                  `json:"planned,omitempty"`
	Accounts       map[string]ClaudeResetAccountStatus `json:"accounts"`
	Operations     []claudereset.Operation             `json:"operations"`
}

// ClaudeResetStatus reports the automatic Claude reset state, or false when
// the controller is not running. Raw credential IDs key the accounts. It never
// calls the provider.
func (m *Manager) ClaudeResetStatus() (ClaudeResetStatus, bool) {
	if m == nil {
		return ClaudeResetStatus{}, false
	}
	m.claudeResetMu.Lock()
	c := m.claudeResets
	m.claudeResetMu.Unlock()
	if c == nil {
		return ClaudeResetStatus{}, false
	}
	return c.status(), true
}

// Errors of ClaimClaudeResetNow.
var (
	// ErrClaudeResetUnavailable: the controller is not running or its journal
	// cannot be read.
	ErrClaudeResetUnavailable = errors.New("claude reset: automatic resets are not running")
	// ErrClaudeResetGateClosed: this instance may not redeem now (not the
	// writer, read-only, or Claude resets switched off).
	ErrClaudeResetGateClosed = errors.New("claude reset: this instance may not redeem now")
	// ErrClaudeResetBusy: another redemption or a deploy holds the lock.
	ErrClaudeResetBusy = errors.New("claude reset: another redemption is running")
	// ErrClaudeResetUnreadable: the account could not be read with a verified
	// token.
	ErrClaudeResetUnreadable = errors.New("claude reset: the account could not be read")
	// ErrClaudeResetNotUsable: the provider does not accept the grant now, or
	// a claim on it may already have spent it.
	ErrClaudeResetNotUsable = errors.New("claude reset: the grant cannot be spent now")
	// ErrClaudeResetAccountChanged: the credential no longer has the identity
	// the operator saw.
	ErrClaudeResetAccountChanged = errors.New("claude reset: the account changed")
	// ErrClaudeResetChanged: the grant's resets left changed since the
	// operator saw it, and no claim made from that state is journaled.
	ErrClaudeResetChanged = errors.New("claude reset: the grant changed")
	// ErrClaudeResetOpen: another claim on the grant, made from a different
	// state, is still open.
	ErrClaudeResetOpen = errors.New("claude reset: another claim on the grant is open")
)

// ClaimExpectation is what the operator saw when asking for a reset: the
// account's identity fingerprint (ClaudeResetFingerprint), the grant's resets
// left and its end. A click spends one reset from that state, never another;
// a grant that carries the same id and count again after it ended is another
// state.
type ClaimExpectation struct {
	Identity   string
	ResetsLeft int
	EndsAt     time.Time
}

// sameGrantEnd compares grant ends to the second, as the status view shows
// them; a grant without an end matches only another without one.
func sameGrantEnd(a, b time.Time) bool {
	if a.IsZero() || b.IsZero() {
		return a.IsZero() == b.IsZero()
	}
	return a.Unix() == b.Unix()
}

// ClaudeResetFingerprint names a verified account identity without its ids.
func ClaudeResetFingerprint(account, org string) string {
	if account == "" || org == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("claude-account\x00" + account + "\x00" + org))
	return hex.EncodeToString(sum[:16])
}

// ClaimClaudeResetNow spends one reset of a grant at once at an operator's
// request, as the operator saw it: the account must still have the identity
// want names, and one reset is spent from want.ResetsLeft. A claim already
// made from that state answers the request instead of a new one: an open
// claim is resent with its request id, a finished one is returned. So a
// retried or repeated click never spends a second reset, however late. It
// uses the automatic claim path: journaled before it is sent, under the
// redemption lock and the writer gate. No decision rule or local state
// applies; the provider's own conditions do.
func (m *Manager) ClaimClaudeResetNow(ctx context.Context, id, grantID string, want ClaimExpectation) (claudereset.Operation, error) {
	if m == nil {
		return claudereset.Operation{}, ErrClaudeResetUnavailable
	}
	m.claudeResetMu.Lock()
	c := m.claudeResets
	m.claudeResetMu.Unlock()
	if c == nil {
		return claudereset.Operation{}, ErrClaudeResetUnavailable
	}
	return c.claimNow(ctx, id, grantID, want)
}

func (c *claudeResetController) claimNow(ctx context.Context, id, grantID string, want ClaimExpectation) (claudereset.Operation, error) {
	if !c.gateOpen() {
		return claudereset.Operation{}, ErrClaudeResetGateClosed
	}
	if !c.ensureJournal() {
		return claudereset.Operation{}, ErrClaudeResetUnavailable
	}
	unlock, err := c.lock(ctx)
	if err != nil {
		return claudereset.Operation{}, ErrClaudeResetBusy
	}
	defer unlock()
	if !c.gateOpen() {
		return claudereset.Operation{}, ErrClaudeResetGateClosed
	}
	if !c.reloadJournal() {
		return claudereset.Operation{}, ErrClaudeResetUnavailable
	}
	a, ok := c.m.GetByID(id)
	if !ok || !isClaudeAuth(a) {
		return claudereset.Operation{}, ErrClaudeResetUnreadable
	}
	account, org := claudeResetIdentity(a)
	if ClaudeResetFingerprint(account, org) != want.Identity {
		return claudereset.Operation{}, ErrClaudeResetAccountChanged
	}
	// A claim on this account's grant, under any credential of the account:
	// the account's resets are the same whichever file carries its token.
	mine := func(op claudereset.Operation) bool {
		return op.GrantID == grantID && op.AccountUUID == account && op.OrganizationUUID == org
	}
	// A claim made from the state the operator saw is the answer. An open
	// one, automatic or manual, becomes the operator's: marked so, then
	// resent on the operator's terms with its request id; only if it provably
	// did not spend the grant and can no longer be resent may a new claim
	// start. A finished one that may have spent the grant is returned,
	// however long ago it ran.
	for _, op := range c.operations() {
		// The same state includes the grant's end: a claim on a grant that has
		// ended never answers a click on a later grant with the same id and
		// count (while still open it does block a new claim beside it, below).
		// A claim journaled without its grant's end cannot tell, so it counts
		// as the same grant: it may have spent this reset.
		if !mine(op) || op.ResetsLeftBefore != want.ResetsLeft || !op.GrantEndsAt.IsZero() && !sameGrantEnd(op.GrantEndsAt, want.EndsAt) {
			continue
		}
		if op.State != claudereset.OpPending {
			if op.MayHaveSpent() {
				return op, nil
			}
			continue
		}
		// An open claim under another credential of the account is resolved
		// through that credential by the automatic loop; the click waits.
		if op.CredentialID != id {
			continue
		}
		if !op.OperatorRequested {
			op.OperatorRequested = true
			if errSave := c.saveOp(op); errSave != nil {
				return claudereset.Operation{}, ErrClaudeResetUnavailable
			}
		}
		got, over, errResend := c.resendNow(ctx, op)
		if errResend != nil || !over {
			return got, errResend
		}
	}
	// An open claim made from another state may still spend the grant: no
	// new claim beside it, and it is not this click's answer either.
	for _, op := range c.operations() {
		if mine(op) && op.State == claudereset.OpPending {
			return claudereset.Operation{}, ErrClaudeResetOpen
		}
	}
	t, ok := c.target(ctx, id, account, org, false)
	if !ok {
		return claudereset.Operation{}, ErrClaudeResetUnreadable
	}
	grant, ok := findGrant(t.obs, grantID)
	if ok && (grant.ResetsLeft != want.ResetsLeft || !sameGrantEnd(grant.EndsAt, want.EndsAt)) {
		return claudereset.Operation{}, ErrClaudeResetChanged
	}
	if !ok || !c.manualDue(id, grantID, "") {
		return claudereset.Operation{}, ErrClaudeResetNotUsable
	}
	now := c.now()
	op := claudereset.Operation{
		ID: uuid.NewString(), RequestID: uuid.NewString(), CredentialID: t.auth.ID, AccountUUID: account, OrganizationUUID: org,
		GrantID: grant.ID, GrantLabel: grant.Label, Class: grant.Class, ClearsWeekly: grant.ClearsWeek, ClearsFable: grant.ClearsFable,
		Trigger: claudereset.TriggerManual, Reason: "requested by an operator", ResetsLeftBefore: grant.ResetsLeft, GrantEndsAt: grant.EndsAt,
		WeeklyBefore: baseline(grant.ClearsWeek, t.obs.Weekly), FableBefore: baseline(grant.ClearsFable, t.obs.Fable),
		State: claudereset.OpPending, CreatedAt: now, UpdatedAt: now, OperatorRequested: true,
	}
	log.WithFields(log.Fields{"auth": op.CredentialID, "grant": op.GrantID, "trigger": op.Trigger}).Info("claude reset: claiming reset at an operator's request")
	c.submitAs(ctx, t, op, true)
	// A claim missing from the journal was never sent: the account's reset
	// reservation was taken.
	got := c.operation(op.ID, claudereset.Operation{})
	if got.ID == "" {
		return claudereset.Operation{}, ErrClaudeResetBusy
	}
	return got, nil
}

// resendNow resends an open claim at an operator's request, on last-call
// terms and with its request id. over reports that the claim provably did not
// spend its grant and can no longer be resent, so a new claim may start.
func (c *claudeResetController) resendNow(ctx context.Context, op claudereset.Operation) (claudereset.Operation, bool, error) {
	t, ok := c.reconcileTarget(ctx, op.CredentialID, op.AccountUUID, op.OrganizationUUID)
	if !ok {
		return op, false, ErrClaudeResetUnreadable
	}
	consumed, known := settled(op, t.obs, c.now())
	switch {
	case known && consumed:
		c.settle(ctx, op, claudereset.OpDone, claudereset.ResultReconciled)
	case known && c.now().Sub(op.CreatedAt) >= claudereset.ClaimRetryWindow:
		c.settle(ctx, op, claudereset.OpFailed, claudereset.ResultNotConsumed)
		return c.operation(op.ID, op), true, nil
	default:
		c.submitAs(ctx, t, op, true)
	}
	return c.operation(op.ID, op), false, nil
}

// operation returns the journaled state of operation id, or fallback when the
// journal does not hold it.
func (c *claudeResetController) operation(id string, fallback claudereset.Operation) claudereset.Operation {
	for _, op := range c.operations() {
		if op.ID == id {
			return op
		}
	}
	return fallback
}

func (c *claudeResetController) status() ClaudeResetStatus {
	// One credential snapshot for inventory and identities: inventory is only
	// attached for the identity it was read with, so each fingerprint names
	// the account its inventory belongs to.
	auths := c.claudeAuths()
	in := c.input(auths, "", false)
	plan := claudereset.Decide(in)
	now := in.Now
	c.mu.Lock()
	out := ClaudeResetStatus{Mode: "auto", Active: c.allowed && c.journalErr == "", InactiveReason: c.gateReason,
		Weekly: plan.Weekly, Fable: plan.Fable, Planned: plan.Claim, Accounts: map[string]ClaudeResetAccountStatus{}}
	if c.journalErr != "" && out.InactiveReason == "" {
		out.InactiveReason = "journal_unavailable"
	}
	if c.gateReason == "off" {
		out.Mode = "off"
	}
	at := now
	out.EvaluatedAt = &at
	errs := map[string]string{}
	for id, e := range c.statuses {
		errs[id] = e.err
	}
	c.mu.Unlock()
	identities := map[string]string{}
	for _, auth := range auths {
		identities[auth.ID] = ClaudeResetFingerprint(claudeResetIdentity(auth))
	}
	for _, a := range in.Accounts {
		st := ClaudeResetAccountStatus{Healthy: a.Healthy, Pending: a.Pending, Error: errs[a.ID], Eligible: a.Eligible, IneligibleReason: a.IneligibleReason,
			AtLimit: a.AtLimit, Weekly: a.Weekly, Fable: a.Fable, Session: a.Session, Grants: []ClaudeResetGrantStatus{}, Identity: identities[a.ID]}
		if !a.ObservedAt.IsZero() {
			observed := a.ObservedAt
			st.ObservedAt = &observed
		}
		st.Fresh = !a.Weekly.ObservedAt.IsZero() && now.Sub(a.Weekly.ObservedAt) <= claudereset.StatusFreshFor
		if a.BackoffUntil.After(now) {
			until := a.BackoffUntil
			st.BackoffUntil = &until
		}
		for _, g := range a.Grants {
			usable, reason := claudereset.Usable(a, g, now)
			st.Grants = append(st.Grants, ClaudeResetGrantStatus{Grant: g, Usable: usable, UnusableReason: reason})
		}
		out.Accounts[a.ID] = st
	}
	ops := c.operations()
	if len(ops) > 50 {
		ops = ops[:50]
	}
	out.Operations = make([]claudereset.Operation, 0, len(ops))
	for _, op := range ops {
		op.AccountUUID, op.OrganizationUUID, op.RequestID = "", "", ""
		out.Operations = append(out.Operations, op)
	}
	return out
}
