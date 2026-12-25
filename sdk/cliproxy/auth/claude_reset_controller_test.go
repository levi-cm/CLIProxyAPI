package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/accountpolicy"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/claudereset"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type fakeClaudeResetClient struct {
	mu          sync.Mutex
	statuses    map[string]claudereset.Observation
	identity    map[string][2]string
	claims      []string // "auth/grant/request"
	results     []string // consumed in order; "" means unknown outcome
	onClaim     func(authID, requestID string)
	statusReads map[string]int
	failStatus  map[string]bool
	// stale keeps an account's inventory unchanged after a reset, as when the
	// reset has not propagated yet.
	stale      map[string]bool
	staleFable map[string]bool
	onStatus   func(authID string)
	// headers makes Status return usage headers for the observation path.
	headers bool
}

func (f *fakeClaudeResetClient) Status(_ context.Context, a *Auth, _ string) (claudereset.Observation, http.Header, error) {
	if f.onStatus != nil {
		f.onStatus(a.ID)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.statusReads[a.ID]++
	obs, ok := f.statuses[a.ID]
	if !ok || f.failStatus[a.ID] {
		return claudereset.Observation{}, nil, errors.New("no status")
	}
	if !f.headers {
		return obs, nil, nil
	}
	// Render usage as unified rate-limit headers, as the real client does.
	h := http.Header{}
	for _, item := range []struct {
		name string
		w    claudereset.Window
	}{{"7d", obs.Weekly}, {claudeFableWindow, obs.Fable}} {
		if item.w.Known {
			prefix := "Anthropic-Ratelimit-Unified-" + item.name + "-"
			h.Set(prefix+"Utilization", strconv.FormatFloat(item.w.Used/100, 'f', -1, 64))
			h.Set(prefix+"Reset", strconv.FormatInt(item.w.ResetAt.Unix(), 10))
		}
	}
	return obs, h, nil
}

func (f *fakeClaudeResetClient) Identity(_ context.Context, a *Auth, _ string) (string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id, ok := f.identity[a.ID]
	if !ok {
		return "", "", errors.New("no identity")
	}
	return id[0], id[1], nil
}

func (f *fakeClaudeResetClient) Claim(_ context.Context, a *Auth, _ string, _ string, grantID, requestID string) (string, error) {
	if f.onClaim != nil {
		f.onClaim(a.ID, requestID)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.claims = append(f.claims, a.ID+"/"+grantID+"/"+requestID)
	if len(f.results) == 0 {
		return "", errors.New("unexpected claim")
	}
	result := f.results[0]
	f.results = f.results[1:]
	if result == "" {
		return "", errors.New("timeout")
	}
	if result == "reset" {
		// As upstream: the grant is used and the cleared windows reopen; a
		// stale account still reports the old usage.
		obs := f.statuses[a.ID]
		if !f.stale[a.ID] {
			obs.Weekly.Used = 0
			if !f.staleFable[a.ID] {
				obs.Fable.Used = 0
			}
		}
		obs.Grants = append([]claudereset.Grant(nil), obs.Grants...)
		for i := range obs.Grants {
			if obs.Grants[i].ID == grantID {
				obs.Grants[i].ResetsLeft--
			}
		}
		f.statuses[a.ID] = obs
	}
	return result, nil
}

type claudeResetFixture struct {
	m      *Manager
	client *fakeClaudeResetClient
	c      *claudeResetController
	now    time.Time
	allow  bool
	dir    string
	locked bool
	onLock func()
	held   map[string]bool
	// revision is the routing revision; hold advances it.
	revision uint64
}

func claudeResetObs(weeklyUsed float64, weeklyReset time.Time, grantLeft int) claudereset.Observation {
	return claudereset.Observation{
		Eligible: true,
		Weekly:   claudereset.Window{Known: true, Used: weeklyUsed, ResetAt: weeklyReset},
		Fable:    claudereset.Window{Known: true, Used: 0, ResetAt: weeklyReset},
		Grants: []claudereset.Grant{{
			ID: "full-reset-2611", Label: "One full limit reset", Class: claudereset.ClassWeekly, ClearsWeek: true, ClearsFable: true,
			ResetsTotal: 1, ResetsLeft: grantLeft, UsableNow: true,
			EndsAt: weeklyReset.Add(30 * 24 * time.Hour),
		}},
	}
}

func quotaCooldown(until time.Time) *ModelState {
	return &ModelState{Status: StatusError, Unavailable: true, NextRetryAfter: until, LastError: &Error{HTTPStatus: 429, Message: "limit"},
		Quota: QuotaState{Exceeded: true, Reason: "quota", NextRecoverAt: until}}
}

func newClaudeResetFixture(t *testing.T) *claudeResetFixture {
	t.Helper()
	// Manager cooldown bookkeeping uses the real clock, so the fixture clock
	// starts at real time and fixture deadlines stay in the future.
	f := &claudeResetFixture{m: NewManager(nil, nil, nil), now: time.Now().UTC().Truncate(time.Second), allow: true, dir: t.TempDir()}
	f.client = &fakeClaudeResetClient{statuses: map[string]claudereset.Observation{}, identity: map[string][2]string{}, statusReads: map[string]int{}, failStatus: map[string]bool{}, stale: map[string]bool{}, staleFable: map[string]bool{}}
	f.held = map[string]bool{}
	// Every account is out of weekly allowance; b renews last. Each account's
	// cooldowns end at its weekly reset (plus fuzz), as a weekly 429 sets them.
	resets := map[string]time.Time{"a": f.now.Add(48 * time.Hour), "b": f.now.Add(120 * time.Hour), "c": f.now.Add(72 * time.Hour)}
	for i, id := range []string{"a", "b", "c"} {
		account := "acct-" + id
		org := "11111111-1111-1111-1111-11111111111" + string(rune('1'+i))
		until := resets[id].Add(40 * time.Second)
		registerClaudeUsageAuth(t, f.m, id, func(a *Auth) {
			a.Metadata["account_uuid"] = account
			a.Metadata["organization_uuid"] = org
			a.ModelStates = map[string]*ModelState{"claude-opus-5-5": quotaCooldown(until), "claude-fable-5-2": quotaCooldown(until)}
		})
		f.client.identity[id] = [2]string{account, org}
		// Selection routes a model only to credentials registered for it.
		registry.GetGlobalRegistry().RegisterClient(id, "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}, {ID: "claude-fable-5-2"}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
	}
	f.client.statuses["a"] = claudeResetObs(100, resets["a"], 1)
	f.client.statuses["b"] = claudeResetObs(100, resets["b"], 1)
	f.client.statuses["c"] = claudeResetObs(99, resets["c"], 1)
	f.c = newClaudeResetController(f.m, f.client, ClaudeResetOptions{
		Gate: func() (bool, string) { return f.allow, map[bool]string{true: "", false: "not_writer"}[f.allow] },
		Lock: func() (func(), error) {
			if f.locked {
				return nil, errors.New("held by the deployment runner")
			}
			if f.onLock != nil {
				f.onLock()
			}
			return func() {}, nil
		},
		StateDir: func() string { return f.dir },
		Held:     func(id string) bool { return f.held[id] },
		Revision: func() uint64 { return f.revision },
		Now:      func() time.Time { return f.now },
	})
	f.m.claudeResets = f.c
	f.refused(time.Minute)
	return f
}

// hold changes an operator hold, advancing the routing revision as account
// policy does.
func (f *claudeResetFixture) hold(id string, on bool) {
	f.held[id] = on
	f.revision++
}

// outcome publishes a failed Claude request through a real request lease, as
// Execute does: the lease captures the routing pool when it starts.
func (f *claudeResetFixture) outcome(model string, err error) {
	_, lease := f.m.trackPolicyRequest(context.Background(), cliproxyexecutor.Options{}, claudeDemand)
	defer lease.release()
	f.m.noteClaudeRequestOutcome([]string{"claude"}, model, err, lease)
}

// refused records a weekly-window refusal ago before the fixture clock, for
// the routing pool of that moment.
func (f *claudeResetFixture) refused(ago time.Duration) {
	f.m.recordClaudeRefusals(f.c, f.now.Add(-ago), f.c.routePool(f.c.claudeAuths(), claudeDemand.model), true, false, false, false)
}

// clearRefusals forgets recorded need.
func (f *claudeResetFixture) clearRefusals() {
	f.m.claudeResetMu.Lock()
	f.m.claudeRefusals = claudeRefusals{}
	f.m.claudeResetMu.Unlock()
}

func (f *claudeResetFixture) ops(t *testing.T) []claudereset.Operation {
	t.Helper()
	j, err := claudereset.OpenJournal(f.dir)
	if err != nil {
		t.Fatal(err)
	}
	return j.Operations()
}

func (f *claudeResetFixture) op(t *testing.T, credential string) claudereset.Operation {
	t.Helper()
	for _, op := range f.ops(t) {
		if op.CredentialID == credential {
			return op
		}
	}
	return claudereset.Operation{}
}

func TestClaudeResetClaimsJournaledResetAndRestoresRouting(t *testing.T) {
	f := newClaudeResetFixture(t)
	f.client.onClaim = func(authID, requestID string) {
		ops := f.ops(t)
		if len(ops) != 1 || ops[0].State != claudereset.OpPending || ops[0].RequestID != requestID || ops[0].CredentialID != authID || ops[0].Attempts != 1 {
			t.Fatalf("claim sent before a pending journal entry: %+v", ops)
		}
	}
	f.client.results = []string{"reset"}
	stale := f.m.nextExecutionSeq() // a request dispatched before the reset
	f.c.tick(context.Background())

	if len(f.client.claims) != 1 || !strings.HasPrefix(f.client.claims[0], "b/full-reset-2611/") {
		t.Fatalf("claims = %v, want one claim on b", f.client.claims)
	}
	ops := f.ops(t)
	if len(ops) != 1 || ops[0].State != claudereset.OpDone || ops[0].Result != "reset" || ops[0].Trigger != claudereset.TriggerWeeklyNeed || ops[0].ResetsLeftBefore != 1 || !ops[0].Recovered || ops[0].AccountUUID != "acct-b" {
		t.Fatalf("ops = %+v", ops)
	}
	b, _ := f.m.GetByID("b")
	for model, st := range b.ModelStates {
		if st.Unavailable || st.Quota.Exceeded {
			t.Fatalf("%s cooldown not cleared on b: %+v", model, st)
		}
	}
	a, _ := f.m.GetByID("a")
	if st := a.ModelStates["claude-opus-5-5"]; st == nil || !st.Unavailable {
		t.Fatalf("cooldown changed on a: %+v", st)
	}
	// Pre-recovery dispatches can no longer re-apply b's cooldown or headers.
	f.m.mu.RLock()
	predates := f.m.resultPredatesQuotaRecoveryLocked("b", "claude-opus-5-5", stale, false)
	f.m.mu.RUnlock()
	if !predates {
		t.Fatal("no recovery watermark recorded for b")
	}

	// The settle period prevents a second need claim on the same evidence.
	f.client.results = []string{"reset"}
	f.now = f.now.Add(2 * time.Minute)
	f.c.tick(context.Background())
	if len(f.client.claims) != 1 {
		t.Fatalf("second claim during settle: %v", f.client.claims)
	}
}

func TestClaudeResetSuccessfulTrafficIsNotDemand(t *testing.T) {
	f := newClaudeResetFixture(t)
	f.clearRefusals()
	f.c.tick(context.Background())
	if len(f.client.claims) != 0 {
		t.Fatalf("claimed without a refused request: %v", f.client.claims)
	}
	status, _ := f.m.ClaudeResetStatus()
	if status.Weekly.State != claudereset.StateWaitingDemand {
		t.Fatalf("weekly = %+v", status.Weekly)
	}
}

func TestClaudeResetUnknownOutcomeRetriesWithSameRequestID(t *testing.T) {
	f := newClaudeResetFixture(t)
	f.client.results = []string{"", "already_used"}
	f.c.tick(context.Background())
	if ops := f.ops(t); len(ops) != 1 || ops[0].State != claudereset.OpPending || ops[0].Attempts != 1 {
		t.Fatalf("ops after unknown outcome = %+v", ops)
	}
	// Within the retry spacing nothing is resent.
	f.now = f.now.Add(30 * time.Second)
	f.c.tick(context.Background())
	if len(f.client.claims) != 1 {
		t.Fatalf("claims = %v", f.client.claims)
	}
	f.now = f.now.Add(time.Minute)
	f.c.tick(context.Background())
	if len(f.client.claims) != 2 || f.client.claims[0] != f.client.claims[1] {
		t.Fatalf("retry did not reuse the request: %v", f.client.claims)
	}
	if ops := f.ops(t); len(ops) != 1 || ops[0].State != claudereset.OpDone || ops[0].Result != "already_used" || ops[0].Attempts != 2 {
		t.Fatalf("ops = %+v", ops)
	}
}

func TestClaudeResetPendingResendNeedsCurrentDecision(t *testing.T) {
	f := newClaudeResetFixture(t)
	f.client.results = []string{""}
	f.c.tick(context.Background())
	// Demand has passed: the unresolved claim is not resent.
	f.refused(time.Hour)
	f.now = f.now.Add(2 * time.Minute)
	f.c.tick(context.Background())
	if len(f.client.claims) != 1 {
		t.Fatalf("resent without a current need: %v", f.client.claims)
	}
	f.now = f.now.Add(claudereset.ClaimRetryWindow)
	f.c.tick(context.Background())
	if op := f.op(t, "b"); op.State != claudereset.OpFailed || op.Result != claudereset.ResultNotConsumed {
		t.Fatalf("op = %+v, want not_consumed", op)
	}
}

func TestClaudeResetPendingSettlesFromInventory(t *testing.T) {
	for _, tc := range []struct {
		left  int
		state string
	}{{0, claudereset.OpDone}, {1, claudereset.OpFailed}} {
		f := newClaudeResetFixture(t)
		f.client.results = []string{""}
		f.c.tick(context.Background())
		f.client.statuses["b"] = claudeResetObs(100, f.now.Add(120*time.Hour), tc.left)
		f.now = f.now.Add(claudereset.ClaimRetryWindow + time.Minute)
		f.refused(time.Minute)
		f.client.results = []string{"reset"}
		f.c.tick(context.Background())
		settledOp := f.op(t, "b")
		bClaims := 0
		for _, claim := range f.client.claims {
			if strings.HasPrefix(claim, "b/") {
				bClaims++
			}
		}
		if settledOp.State != tc.state || bClaims != 1 {
			t.Fatalf("left %d: b op = %+v claims = %v", tc.left, settledOp, f.client.claims)
		}
		// A spent reset restores the fleet; an unspent one lets the next account serve.
		if want := map[bool]int{true: 1, false: 2}[tc.left == 0]; len(f.client.claims) != want {
			t.Fatalf("left %d: claims = %v, want %d", tc.left, f.client.claims, want)
		}
	}
}

func TestClaudeResetRetryFindsSpentGrantWithoutResend(t *testing.T) {
	f := newClaudeResetFixture(t)
	f.client.results = []string{""}
	f.c.tick(context.Background())
	// The first claim spent the grant; the next read shows it.
	f.client.statuses["b"] = claudeResetObs(0, f.now.Add(120*time.Hour), 0)
	f.now = f.now.Add(2 * time.Minute)
	f.c.tick(context.Background())
	if len(f.client.claims) != 1 {
		t.Fatalf("resent a spent claim: %v", f.client.claims)
	}
	if op := f.op(t, "b"); op.State != claudereset.OpDone || op.Result != claudereset.ResultReconciled || !op.Recovered {
		t.Fatalf("op = %+v", op)
	}
}

func TestClaudeResetGateBlocksClaimsButReportsInventory(t *testing.T) {
	f := newClaudeResetFixture(t)
	f.allow = false
	f.c.tick(context.Background())
	if len(f.client.claims) != 0 {
		t.Fatalf("claimed without the writer gate: %v", f.client.claims)
	}
	status, ok := f.m.ClaudeResetStatus()
	if !ok || status.Active || status.InactiveReason != "not_writer" || len(status.Accounts) != 3 || len(status.Accounts["b"].Grants) != 1 {
		t.Fatalf("status = %+v", status)
	}
	if status.Planned == nil || status.Planned.AccountID != "b" {
		t.Fatalf("planned = %+v, want the claim a writer would make", status.Planned)
	}
}

func TestClaudeResetForeignTokenNeverReadsOrClaims(t *testing.T) {
	f := newClaudeResetFixture(t)
	f.client.identity["b"] = [2]string{"someone-else", f.client.identity["b"][1]}
	f.client.results = []string{"reset"}
	f.c.tick(context.Background())
	if f.client.statusReads["b"] != 0 {
		t.Fatalf("inventory read with a foreign token: %v", f.client.statusReads)
	}
	// Without verified evidence b counts as open, so nothing is spent.
	if len(f.client.claims) != 0 {
		t.Fatalf("claims = %v", f.client.claims)
	}
	status, _ := f.m.ClaudeResetStatus()
	if status.Accounts["b"].Error == "" || len(status.Accounts["b"].Grants) != 0 {
		t.Fatalf("b status = %+v", status.Accounts["b"])
	}
}

func TestClaudeResetWaitsWhileAllowanceIsOpen(t *testing.T) {
	f := newClaudeResetFixture(t)
	f.client.statuses["c"] = claudeResetObs(40, f.now.Add(72*time.Hour), 1)
	f.c.tick(context.Background())
	if len(f.client.claims) != 0 {
		t.Fatalf("claimed while allowance is open: %v", f.client.claims)
	}
	status, _ := f.m.ClaudeResetStatus()
	if status.Weekly.State != claudereset.StateOK || status.Weekly.Headroom != 60 {
		t.Fatalf("weekly = %+v", status.Weekly)
	}
}

type quotaRefusal struct{}

func (quotaRefusal) Error() string   { return "quota" }
func (quotaRefusal) StatusCode() int { return 429 }

func TestClaudeRefusalCountsOnlyWhenTheRequestFails(t *testing.T) {
	f := newClaudeResetFixture(t)
	f.clearRefusals()
	m := f.m
	header := func(window string) http.Header {
		h := http.Header{}
		h.Set("Anthropic-Ratelimit-Unified-"+window+"-Status", "rejected")
		return h
	}
	claude := []string{"claude"}
	request := func(window string) *policyRequestLease {
		opts, lease := m.trackPolicyRequest(context.Background(), cliproxyexecutor.Options{}, claudeDemand)
		t.Cleanup(lease.release)
		resolved := "claude-opus-5-5"
		if window == claudeFableWindow {
			resolved = "claude-fable-5-2"
		}
		m.noteClaudeWindowRefusal(Result{Provider: "claude", Model: resolved, Options: opts}, header(window))
		return lease
	}
	// Another account served the retry: no need.
	m.noteClaudeRequestOutcome(claude, "claude-opus-5-5", nil, request("7d"))
	// A final 429 whose attempts hit only the 5-hour window, or a non-Claude route.
	m.noteClaudeRequestOutcome(claude, "claude-opus-5-5", quotaRefusal{}, request("5h"))
	m.noteClaudeRequestOutcome([]string{"openai-compatibility"}, "claude-opus-5-5", quotaRefusal{}, request("7d"))
	if r := m.claudeRefusalTimes(); !r.weekly.at.IsZero() || !r.localWeekly.at.IsZero() {
		t.Fatalf("refusal counted without a failed weekly request: %+v", r)
	}
	m.noteClaudeRequestOutcome(claude, "claude-opus-5-5", quotaRefusal{}, request("7d"))
	if r := m.claudeRefusalTimes(); r.weekly.at.IsZero() || !r.fable.at.IsZero() {
		t.Fatalf("weekly refusal = %+v", r)
	}
	// An alias route keeps the attribution of the resolved Fable model.
	m.noteClaudeRequestOutcome(claude, "fable", quotaRefusal{}, request("7d_oi"))
	if r := m.claudeRefusalTimes(); r.fable.at.IsZero() {
		t.Fatal("Fable refusal on an alias route not recorded")
	}
	// Without verified inventory confirming a window cause, a local refusal is not need.
	f.outcome("claude-fable-5-2", newModelCooldownError("claude-fable-5-2", "claude", time.Hour))
	if r := m.claudeRefusalTimes(); !r.localWeekly.at.IsZero() || !r.localFable.at.IsZero() {
		t.Fatalf("unconfirmed local refusal = %+v", r)
	}
}

func TestClaudeResetNoSecondSpendWhileResetNotVisible(t *testing.T) {
	for _, used := range []float64{100, 99} {
		f := newClaudeResetFixture(t)
		obs := f.client.statuses["b"]
		obs.Weekly.Used = used
		f.client.statuses["b"] = obs
		// b's reset is spent, but its inventory still shows the old usage, and
		// later reads fail.
		f.client.stale["b"] = true
		f.client.results = []string{"reset", "reset"}
		f.c.tick(context.Background())
		// A successful read after the claim still shows the old usage.
		f.now = f.now.Add(time.Minute)
		f.refused(time.Second)
		f.c.tick(context.Background())
		if len(f.client.claims) != 1 || f.op(t, "b").Recovered {
			t.Fatalf("used %v: claims = %v op = %+v", used, f.client.claims, f.op(t, "b"))
		}
		f.client.failStatus["b"] = true
		for i := 0; i < 15; i++ {
			f.now = f.now.Add(time.Minute)
			f.refused(time.Second)
			f.c.tick(context.Background())
		}
		if len(f.client.claims) != 1 {
			t.Fatalf("used %v: a second reset was spent before b's reset was visible: %v", used, f.client.claims)
		}
	}
}

func TestClaudeRefusalAttribution(t *testing.T) {
	g := newClaudeResetFixture(t)
	g.clearRefusals()
	m := g.m
	claude := []string{"claude"}
	// An Opus request refused with 7d_oi rejected (an overage cap) is not Fable need.
	opts, lease := m.trackPolicyRequest(context.Background(), cliproxyexecutor.Options{}, claudeDemand)
	t.Cleanup(lease.release)
	h := http.Header{}
	h.Set("Anthropic-Ratelimit-Unified-7d_oi-Status", "rejected")
	m.noteClaudeWindowRefusal(Result{Provider: "claude", Options: opts}, h)
	m.noteClaudeRequestOutcome(claude, "claude-opus-5-5", quotaRefusal{}, lease)
	if r := m.claudeRefusalTimes(); !r.fable.at.IsZero() {
		t.Fatalf("non-Fable request counted as Fable need: %+v", r)
	}
	// Selection refusing with auth_unavailable (cooling plus unusable
	// credentials) is a local refusal when the fleet is weekly-blocked now.
	f := newClaudeResetFixture(t)
	f.client.statuses["c"] = claudeResetObs(100, f.client.statuses["c"].Weekly.ResetAt, 1)
	f.c.refresh(context.Background(), f.c.claudeAuths(), func(claudeResetStatusEntry) bool { return true })
	f.outcome("claude-opus-5-5", &Error{Code: "auth_unavailable", HTTPStatus: 503})
	if r := f.m.claudeRefusalTimes(); r.localWeekly.at.IsZero() {
		t.Fatal("auth_unavailable selection refusal not recorded")
	}
}

func TestRestoredNeedsADropFromTheBaseline(t *testing.T) {
	obs := claudereset.Observation{}
	w := func(used float64) claudereset.Window { return claudereset.Window{Known: true, Used: used} }
	b := func(used float64) *claudereset.WindowBaseline { return &claudereset.WindowBaseline{Used: used} }
	for _, tc := range []struct {
		before *claudereset.WindowBaseline
		after  claudereset.Window
		want   bool
	}{
		// Exhausted at claim time: only a clear drop proves the reset.
		{b(99), w(99), false},
		{b(99), w(95), false},
		{b(99), w(2), true},
		{b(100), w(100), false},
		{b(100), claudereset.Window{}, false},
		// Not exhausted at claim time: an open window is enough.
		{b(0), w(0), true},
		{b(4), w(3), true},
		{b(50), w(50), true},
		{nil, w(50), true},
	} {
		if got := restored(tc.before, obs, claudereset.WindowWeekly, tc.after); got != tc.want {
			t.Fatalf("restored(%+v, %+v) = %v, want %v", tc.before, tc.after, got, tc.want)
		}
	}
}

func TestClaudeResetRecoversEachWindowOnItsOwnEvidence(t *testing.T) {
	f := newClaudeResetFixture(t)
	obs := f.client.statuses["b"]
	obs.Fable.Used = 100
	f.client.statuses["b"] = obs
	// The weekly restore shows at once; Fable still shows the old usage.
	f.client.staleFable["b"] = true
	f.client.results = []string{"reset"}
	f.c.tick(context.Background())
	b, _ := f.m.GetByID("b")
	if b.ModelStates["claude-opus-5-5"].Unavailable || !b.ModelStates["claude-fable-5-2"].Unavailable {
		t.Fatalf("opus %+v fable %+v, want weekly cleared and Fable kept", b.ModelStates["claude-opus-5-5"], b.ModelStates["claude-fable-5-2"])
	}
	if f.op(t, "b").Recovered {
		t.Fatal("recovered before every cleared window was confirmed")
	}
	// A request dispatched after the reset keeps its evidence across later
	// recovery passes: the fence is taken once.
	afterReset := f.m.nextExecutionSeq()
	// Once Fable shows the reset, recovery completes.
	obs = f.client.statuses["b"]
	obs.Fable.Used = 0
	f.client.statuses["b"] = obs
	f.now = f.now.Add(time.Minute)
	f.c.tick(context.Background())
	f.m.mu.RLock()
	refenced := f.m.resultPredatesQuotaRecoveryLocked("b", "claude-opus-5-5", afterReset, false)
	f.m.mu.RUnlock()
	if refenced {
		t.Fatal("a later recovery pass fenced a request dispatched after the reset")
	}
	b, _ = f.m.GetByID("b")
	if b.ModelStates["claude-fable-5-2"].Unavailable || !f.op(t, "b").Recovered {
		t.Fatalf("fable %+v recovered %v", b.ModelStates["claude-fable-5-2"], f.op(t, "b").Recovered)
	}
}

func TestClaudeResetRecoveryFencesBeforeItsRead(t *testing.T) {
	f := newClaudeResetFixture(t)
	stale := f.m.nextExecutionSeq() // dispatched before the reset
	claimed := false
	fenced := false
	f.client.onClaim = func(string, string) { claimed = true }
	f.client.onStatus = func(id string) {
		if id == "b" && claimed {
			f.m.mu.RLock()
			fenced = f.m.resultPredatesQuotaRecoveryLocked("b", "claude-opus-5-5", stale, false)
			f.m.mu.RUnlock()
		}
	}
	f.client.results = []string{"reset"}
	f.c.tick(context.Background())
	if !claimed || !fenced {
		t.Fatalf("claimed=%v fenced during the recovery read=%v", claimed, fenced)
	}
}

func TestClaudeResetLocalRefusalNeedsWindowCause(t *testing.T) {
	f := newClaudeResetFixture(t)
	f.clearRefusals()
	f.c.refresh(context.Background(), f.c.claudeAuths(), func(claudeResetStatusEntry) bool { return true })
	refuse := func() {
		f.outcome("claude-opus-5-5", newModelCooldownError("claude-opus-5-5", "claude", time.Hour))
	}
	// At refusal time c (99%) is cooling for another cause (a 5-hour window):
	// the refusal is not weekly need, and later fleet changes cannot make it one.
	c, _ := f.m.GetByID("c")
	c.ModelStates = map[string]*ModelState{"claude-opus-5-5": quotaCooldown(f.now.Add(3 * time.Hour))}
	if _, err := f.m.Update(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	refuse()
	c, _ = f.m.GetByID("c")
	c.ModelStates = map[string]*ModelState{"claude-opus-5-5": quotaCooldown(f.client.statuses["c"].Weekly.ResetAt.Add(40 * time.Second))}
	if _, err := f.m.Update(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	f.client.results = []string{"reset"}
	f.c.tick(context.Background())
	if len(f.client.claims) != 0 {
		t.Fatalf("claimed on a refusal whose cause was not weekly when it happened: %v", f.client.claims)
	}
	// A refusal while verified inventory shows every account weekly-exhausted is need.
	f.client.statuses["c"] = claudeResetObs(100, f.client.statuses["c"].Weekly.ResetAt, 1)
	f.now = f.now.Add(2 * time.Minute)
	f.c.refresh(context.Background(), f.c.claudeAuths(), func(claudeResetStatusEntry) bool { return true })
	refuse()
	f.now = f.now.Add(time.Minute)
	f.c.tick(context.Background())
	if len(f.client.claims) != 1 || !strings.HasPrefix(f.client.claims[0], "b/") {
		t.Fatalf("claims = %v, want b", f.client.claims)
	}
}

func TestClaudeResetLocalRefusalIgnoresRenewedOrStaleExhaustion(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(f *claudeResetFixture)
	}{
		// a's cached reading says exhausted, but its window renewed since then.
		{"renewed", func(f *claudeResetFixture) {
			e := f.c.statuses["a"]
			e.obs.Weekly.ResetAt = f.now.Add(-time.Minute)
			f.c.statuses["a"] = e
		}},
		// a's exhausted reading is older than the freshness limit.
		{"stale", func(f *claudeResetFixture) {
			e := f.c.statuses["a"]
			e.obs.Weekly.ObservedAt = f.now.Add(-time.Hour)
			f.c.statuses["a"] = e
		}},
	} {
		f := newClaudeResetFixture(t)
		f.c.refresh(context.Background(), f.c.claudeAuths(), func(claudeResetStatusEntry) bool { return true })
		// No weekly cooldown backs a's state; only the reading could.
		a, _ := f.m.GetByID("a")
		a.ModelStates = map[string]*ModelState{"claude-opus-5-5": quotaCooldown(f.now.Add(3 * time.Hour))}
		if _, err := f.m.Update(context.Background(), a); err != nil {
			t.Fatal(err)
		}
		tc.mutate(f)
		f.outcome("claude-opus-5-5", newModelCooldownError("claude-opus-5-5", "claude", time.Hour))
		if r := f.m.claudeRefusalTimes(); !r.localWeekly.at.IsZero() {
			t.Fatalf("%s: local refusal given a weekly cause: %+v", tc.name, r)
		}
	}
}

// A Fable refusal can block the whole credential until the Fable deadline,
// which usually equals the weekly one. A local refusal then must not count as
// weekly need while verified inventory shows weekly allowance left.
func TestClaudeResetFableCooldownAtWeeklyDeadlineIsNotWeeklyNeed(t *testing.T) {
	f := newClaudeResetFixture(t)
	f.clearRefusals()
	// c is at 96% weekly; its credential-wide cooldown ends at the shared deadline.
	f.client.statuses["c"] = claudeResetObs(96, f.client.statuses["c"].Weekly.ResetAt, 1)
	f.c.refresh(context.Background(), f.c.claudeAuths(), func(claudeResetStatusEntry) bool { return true })
	c, _ := f.m.GetByID("c")
	until := f.client.statuses["c"].Weekly.ResetAt.Add(time.Second)
	c.ModelStates = map[string]*ModelState{"claude-opus-5-5": {Status: StatusActive}}
	c.Quota = QuotaState{Exceeded: true, Reason: "quota", NextRecoverAt: until}
	c.Unavailable, c.NextRetryAfter, c.LastError = true, until, &Error{HTTPStatus: 429}
	if _, err := f.m.Update(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	f.outcome("claude-opus-5-5", newModelCooldownError("claude-opus-5-5", "claude", time.Hour))
	if r := f.m.claudeRefusalTimes(); !r.localWeekly.at.IsZero() {
		t.Fatalf("a Fable-caused credential cooldown counted as weekly need: %+v", r)
	}
}

func TestClaudeResetNoSecondSpendWhileResetUnconfirmed(t *testing.T) {
	f := newClaudeResetFixture(t)
	f.client.results = []string{"reset", "reset"}
	f.client.onClaim = func(authID, _ string) {
		if authID == "b" {
			// Inventory reads of b fail from the claim on.
			f.client.failStatus["b"] = true
		}
	}
	f.c.tick(context.Background())
	for i := 0; i < 15; i++ {
		f.now = f.now.Add(time.Minute)
		f.refused(time.Second)
		f.c.tick(context.Background())
	}
	if len(f.client.claims) != 1 {
		t.Fatalf("a second reset was spent while b's reset is unconfirmed: %v", f.client.claims)
	}
}

func TestClaudeResetRecoveryWaitsForVisibleReset(t *testing.T) {
	f := newClaudeResetFixture(t)
	j, err := claudereset.OpenJournal(f.dir)
	if err != nil {
		t.Fatal(err)
	}
	reset := f.client.statuses["a"].Weekly.ResetAt
	done := claudereset.Operation{ID: "op", CredentialID: "a", AccountUUID: "acct-a", OrganizationUUID: f.client.identity["a"][1], GrantID: "full-reset-2611",
		Class: claudereset.ClassWeekly, ClearsWeekly: true, ClearsFable: true, Trigger: claudereset.TriggerWeeklyNeed, State: claudereset.OpDone, Result: "reset",
		WeeklyBefore: &claudereset.WindowBaseline{Used: 100, ResetAt: reset}, FableBefore: &claudereset.WindowBaseline{Used: 0, ResetAt: reset},
		CreatedAt: f.now.Add(-5 * time.Minute), UpdatedAt: f.now.Add(-5 * time.Minute), ConfirmedAt: f.now.Add(-5 * time.Minute)}
	if errSave := j.Save(done); errSave != nil {
		t.Fatal(errSave)
	}
	// Inventory still shows the week used up: nothing is cleared yet.
	f.c.tick(context.Background())
	if a, _ := f.m.GetByID("a"); !a.ModelStates["claude-opus-5-5"].Unavailable || f.op(t, "a").Recovered {
		t.Fatal("recovered before the reset was visible")
	}
	// After a restart restored the credential-wide cooldown and a passive read
	// advanced the credential's timestamp, the visible reset still clears it.
	a, _ := f.m.GetByID("a")
	a.Quota = QuotaState{Exceeded: true, Reason: "quota", NextRecoverAt: reset.Add(40 * time.Second)}
	a.Unavailable, a.NextRetryAfter, a.LastError = true, reset.Add(40*time.Second), &Error{HTTPStatus: 429}
	a.UpdatedAt = f.now
	if _, err = f.m.Update(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	obs := f.client.statuses["a"]
	obs.Weekly.Used = 0
	f.client.statuses["a"] = obs
	f.now = f.now.Add(time.Minute)
	f.c.tick(context.Background())
	a, _ = f.m.GetByID("a")
	if a.Unavailable || a.Quota.Exceeded || a.ModelStates["claude-opus-5-5"].Unavailable || !f.op(t, "a").Recovered {
		t.Fatalf("credential = unavailable %v quota %+v opus %+v recovered %v", a.Unavailable, a.Quota, a.ModelStates["claude-opus-5-5"], f.op(t, "a").Recovered)
	}
}

func TestClaudeResetRespectsDeploymentFenceAndRecheckedGate(t *testing.T) {
	f := newClaudeResetFixture(t)
	f.client.results = []string{"reset"}
	f.locked = true
	f.c.tick(context.Background())
	if len(f.client.claims) != 0 || len(f.ops(t)) != 0 {
		t.Fatalf("claimed or journaled while the fence was held: %v", f.client.claims)
	}
	// Losing writer authority while waiting for the fence also stops the claim.
	f.locked = false
	f.onLock = func() { f.allow = false }
	f.c.tick(context.Background())
	if len(f.client.claims) != 0 || len(f.ops(t)) != 0 {
		t.Fatalf("claimed after the gate closed: %v", f.client.claims)
	}
}

func TestClaudeResetFailedPreClaimReadStopsClaim(t *testing.T) {
	f := newClaudeResetFixture(t)
	f.client.results = []string{"reset"}
	f.c.refresh(context.Background(), f.c.claudeAuths(), func(claudeResetStatusEntry) bool { return true })
	f.client.failStatus["b"] = true
	f.c.tick(context.Background())
	if len(f.client.claims) != 0 {
		t.Fatalf("claimed on a failed verification read: %v", f.client.claims)
	}
}

func TestClaudeResetReplacedCredentialIsNotClaimed(t *testing.T) {
	f := newClaudeResetFixture(t)
	f.client.results = []string{""}
	f.c.tick(context.Background())
	if ops := f.ops(t); len(ops) != 1 || ops[0].State != claudereset.OpPending {
		t.Fatalf("ops = %+v", ops)
	}
	// The credential file now holds another account: no resend, no settlement
	// from the replacement's inventory.
	b, _ := f.m.GetByID("b")
	b.Metadata["account_uuid"] = "acct-other"
	if _, err := f.m.Update(context.Background(), b); err != nil {
		t.Fatal(err)
	}
	f.client.identity["b"] = [2]string{"acct-other", f.client.identity["b"][1]}
	f.client.statuses["b"] = claudeResetObs(100, f.now.Add(120*time.Hour), 0)
	for _, step := range []time.Duration{2 * time.Minute, claudereset.ClaimRetryWindow, 30 * time.Minute} {
		f.now = f.now.Add(step)
		f.c.tick(context.Background())
	}
	if len(f.client.claims) != 1 {
		t.Fatalf("resent for a replaced credential: %v", f.client.claims)
	}
	if op := f.op(t, "b"); op.State != claudereset.OpPending {
		t.Fatalf("settled from another account's inventory: %+v", op)
	}
	f.now = f.now.Add(claudereset.UnresolvedAfter)
	f.c.tick(context.Background())
	if op := f.op(t, "b"); op.State != claudereset.OpFailed || op.Result != claudereset.ResultIdentityChanged {
		t.Fatalf("op = %+v, want identity_changed", op)
	}
}

func TestClaudeResetRestartAfterSendReconciles(t *testing.T) {
	f := newClaudeResetFixture(t)
	j, err := claudereset.OpenJournal(f.dir)
	if err != nil {
		t.Fatal(err)
	}
	// A crash after the POST left the attempt journaled but not its outcome.
	sent := claudereset.Operation{ID: "op", RequestID: "req-1", CredentialID: "b", AccountUUID: "acct-b", OrganizationUUID: f.client.identity["b"][1],
		GrantID: "full-reset-2611", Class: claudereset.ClassWeekly, ClearsWeekly: true, ClearsFable: true, Trigger: claudereset.TriggerWeeklyNeed,
		ResetsLeftBefore: 1, State: claudereset.OpPending, Attempts: 1, CreatedAt: f.now.Add(-3 * time.Minute), UpdatedAt: f.now.Add(-3 * time.Minute)}
	if errSave := j.Save(sent); errSave != nil {
		t.Fatal(errSave)
	}
	f.client.statuses["b"] = claudeResetObs(0, f.now.Add(120*time.Hour), 0)
	f.c.tick(context.Background())
	if len(f.client.claims) != 0 {
		t.Fatalf("claims = %v, want the spent claim settled without a resend", f.client.claims)
	}
	if op := f.op(t, "b"); op.State != claudereset.OpDone || op.Result != claudereset.ResultReconciled || !op.Recovered {
		t.Fatalf("op = %+v", op)
	}
	// A resend refused while the inventory still shows the old count may
	// follow an earlier attempt that landed: the claim stays pending and
	// quarantined, and no other account is claimed for the same shortage.
	g := newClaudeResetFixture(t)
	j, err = claudereset.OpenJournal(g.dir)
	if err != nil {
		t.Fatal(err)
	}
	sent.CreatedAt, sent.UpdatedAt = g.now.Add(-3*time.Minute), g.now.Add(-3*time.Minute)
	if errSave := j.Save(sent); errSave != nil {
		t.Fatal(errSave)
	}
	g.client.results = []string{"rate_limited", "reset"}
	g.c.tick(context.Background())
	if op := g.op(t, "b"); len(g.client.claims) != 1 || g.client.claims[0] != "b/full-reset-2611/req-1" || op.Attempts != 2 || op.State != claudereset.OpPending {
		t.Fatalf("claims = %v op = %+v", g.client.claims, op)
	}
	// The post-window reconciliation decides: an unchanged count settles it
	// unspent, and only then may the next account serve the need.
	g.now = g.now.Add(claudereset.ClaimRetryWindow)
	g.refused(time.Second)
	g.c.tick(context.Background())
	if op := g.op(t, "b"); op.State != claudereset.OpFailed || op.Result != claudereset.ResultNotConsumed {
		t.Fatalf("op = %+v", op)
	}
}

func TestClaudeResetLocalRecoveryResumesAfterRestart(t *testing.T) {
	f := newClaudeResetFixture(t)
	j, err := claudereset.OpenJournal(f.dir)
	if err != nil {
		t.Fatal(err)
	}
	// The reset was spent and journaled, but the process stopped before the
	// local recovery. Only Fable was restored.
	done := claudereset.Operation{ID: "op", CredentialID: "a", AccountUUID: "acct-a", OrganizationUUID: f.client.identity["a"][1], GrantID: "fable",
		Class: claudereset.ClassFable, ClearsFable: true, Trigger: claudereset.TriggerFableNeed, State: claudereset.OpDone, Result: "reset",
		FableBefore: &claudereset.WindowBaseline{Used: 100, ResetAt: f.client.statuses["a"].Fable.ResetAt},
		CreatedAt:   f.now.Add(-5 * time.Minute), UpdatedAt: f.now.Add(-5 * time.Minute), ConfirmedAt: f.now.Add(-5 * time.Minute)}
	if errSave := j.Save(done); errSave != nil {
		t.Fatal(errSave)
	}
	f.client.statuses["c"] = claudeResetObs(10, f.now.Add(72*time.Hour), 1)
	obs := f.client.statuses["a"]
	obs.Weekly.Used = 50
	f.client.statuses["a"] = obs
	f.c.tick(context.Background())
	a, _ := f.m.GetByID("a")
	if st := a.ModelStates["claude-fable-5-2"]; st == nil || st.Unavailable || st.Quota.Exceeded {
		t.Fatalf("Fable cooldown not cleared: %+v", st)
	}
	if st := a.ModelStates["claude-opus-5-5"]; st == nil || !st.Unavailable {
		t.Fatalf("a Fable reset cleared the Opus cooldown: %+v", st)
	}
	if ops := f.ops(t); len(ops) != 1 || !ops[0].Recovered {
		t.Fatalf("recovery not journaled: %+v", ops)
	}
}

func TestClaudeResetOneRefusalSpendsOneGrant(t *testing.T) {
	f := newClaudeResetFixture(t)
	f.client.results = []string{"reset", "reset"}
	f.c.tick(context.Background())
	if len(f.client.claims) != 1 || !strings.HasPrefix(f.client.claims[0], "b/") || !f.op(t, "b").Recovered {
		t.Fatalf("claims = %v op = %+v", f.client.claims, f.op(t, "b"))
	}
	// b recovered and serves; eleven minutes later it is put on hold. The fleet
	// looks short again, but no request was refused since b's reset.
	f.held["b"] = true
	for i := 0; i < 4; i++ {
		f.now = f.now.Add(3 * time.Minute)
		f.c.tick(context.Background())
	}
	if len(f.client.claims) != 1 {
		t.Fatalf("one refusal spent a second grant: %v", f.client.claims)
	}
	// A new refusal is new need.
	f.refused(time.Second)
	f.c.tick(context.Background())
	if len(f.client.claims) != 2 || !strings.HasPrefix(f.client.claims[1], "c/") {
		t.Fatalf("claims = %v, want c after a new refusal", f.client.claims)
	}
}

// A refusal while routing was forced to A cannot spend B's grant after the
// override moves to B: B served every request since.
func TestClaudeResetRefusalBoundToRoutingPool(t *testing.T) {
	f := newClaudeResetFixture(t)
	f.clearRefusals()
	forced := "a"
	f.c.opts.Forced = func() string { return forced }
	// a is exhausted with no usable grant; b is serving at 96%.
	f.client.statuses["a"] = claudeResetObs(100, f.client.statuses["a"].Weekly.ResetAt, 0)
	f.client.statuses["b"] = claudeResetObs(96, f.client.statuses["b"].Weekly.ResetAt, 1)
	f.refused(time.Second)
	forced = "b"
	f.client.results = []string{"reset"}
	f.now = f.now.Add(time.Minute)
	f.c.tick(context.Background())
	if len(f.client.claims) != 0 {
		t.Fatalf("a refusal for one routing pool spent another's grant: %v", f.client.claims)
	}
}

func TestClaudeResetSkipsHeldAccount(t *testing.T) {
	f := newClaudeResetFixture(t)
	f.held["b"] = true
	f.refused(time.Second) // a refusal for the pool without b
	f.client.results = []string{"reset"}
	f.c.tick(context.Background())
	if len(f.client.claims) != 1 || !strings.HasPrefix(f.client.claims[0], "c/") {
		t.Fatalf("claims = %v, want c while b is on hold", f.client.claims)
	}
}

// A lent account is no capacity for the own ones, however much it has left, and
// its reset is not spent for need, only when it would expire otherwise.
func TestClaudeResetTreatsLentAccountsApart(t *testing.T) {
	f := newClaudeResetFixture(t)
	lent := ""
	f.c.opts.Lent = func(a *Auth) bool { return a.ID == lent }
	open := f.client.statuses["b"]
	open.Weekly.Used = 10
	f.client.statuses["b"] = open
	f.c.tick(context.Background())
	if len(f.client.claims) != 0 {
		t.Fatalf("claims = %v, want none while an own account is open", f.client.claims)
	}
	lent = "b"
	f.refused(time.Second)
	f.client.results = []string{"reset"}
	f.c.tick(context.Background())
	if len(f.client.claims) != 1 || !strings.HasPrefix(f.client.claims[0], "c/") {
		t.Fatalf("claims = %v, want c while only the lent b is open", f.client.claims)
	}

	f = lastCallFixture(t)
	f.c.opts.Lent = func(a *Auth) bool { return a.ID == "a" }
	f.client.results = []string{"reset", "reset", "reset"}
	f.c.tick(context.Background())
	if !strings.Contains(strings.Join(f.client.claims, " "), "a/") {
		t.Fatalf("claims = %v, want the expiring reset of the lent account too", f.client.claims)
	}
}

type failingCooldownStore struct{}

func (failingCooldownStore) Load(context.Context) ([]CooldownStateRecord, error) { return nil, nil }
func (failingCooldownStore) Save(context.Context, []CooldownStateRecord) error {
	return errors.New("disk full")
}

func TestRecoverClaudeResetGuards(t *testing.T) {
	f := newClaudeResetFixture(t)
	reset := f.client.statuses["a"].Weekly.ResetAt
	recovery := ClaudeResetRecovery{CredentialID: "a", AccountUUID: "acct-a", OrganizationUUID: f.client.identity["a"][1], ClearsWeekly: true, ClearsFable: true,
		WeeklyResetAt: reset, FableResetAt: reset, WeeklyOpen: true, FableOpen: true, ObservedAt: f.now.Add(-time.Minute), ConfirmedAt: f.now.Add(-2 * time.Minute)}
	wrong := recovery
	wrong.AccountUUID = "acct-other"
	if err := f.m.RecoverClaudeReset(context.Background(), wrong); err == nil {
		t.Fatal("recovered a credential that now holds another account")
	}
	f.m.SetCooldownStateStore(failingCooldownStore{})
	if err := f.m.RecoverClaudeReset(context.Background(), recovery); err == nil {
		t.Fatal("recovery reported success without a durable cooldown save")
	}
	if a, _ := f.m.GetByID("a"); !a.ModelStates["claude-opus-5-5"].Unavailable {
		t.Fatal("unpersisted recovery was published")
	}
	f.m.SetCooldownStateStore(nil)
	// A cooldown recorded after the post-reset read is a newer failure, and one
	// ending at another deadline (a 5-hour window) has another cause: both stay.
	a, _ := f.m.GetByID("a")
	a.ModelStates["claude-opus-5-5"].UpdatedAt = f.now
	a.ModelStates["claude-sonnet-5-5"] = quotaCooldown(f.now.Add(3 * time.Hour))
	if _, err := f.m.Update(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	if err := f.m.RecoverClaudeReset(context.Background(), recovery); err != nil {
		t.Fatal(err)
	}
	a, _ = f.m.GetByID("a")
	if !a.ModelStates["claude-opus-5-5"].Unavailable || a.ModelStates["claude-fable-5-2"].Unavailable || !a.ModelStates["claude-sonnet-5-5"].Unavailable {
		t.Fatalf("states = opus %+v fable %+v sonnet %+v", a.ModelStates["claude-opus-5-5"], a.ModelStates["claude-fable-5-2"], a.ModelStates["claude-sonnet-5-5"])
	}
}

func TestRecoverClaudeResetKeepsCooldownsOfClosedWindows(t *testing.T) {
	f := newClaudeResetFixture(t)
	reset := f.client.statuses["a"].Weekly.ResetAt
	// A weekly-only grant: the post-reset read still shows Fable used up.
	r := ClaudeResetRecovery{CredentialID: "a", AccountUUID: "acct-a", OrganizationUUID: f.client.identity["a"][1], ClearsWeekly: true,
		WeeklyResetAt: reset, WeeklyOpen: true, FableOpen: false, ObservedAt: f.now, ConfirmedAt: f.now}
	if err := f.m.RecoverClaudeReset(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	a, _ := f.m.GetByID("a")
	if a.ModelStates["claude-opus-5-5"].Unavailable || !a.ModelStates["claude-fable-5-2"].Unavailable {
		t.Fatalf("weekly-only reset: opus %+v fable %+v", a.ModelStates["claude-opus-5-5"], a.ModelStates["claude-fable-5-2"])
	}
	// A deadline that also matches a still-full 5-hour window stays.
	g := newClaudeResetFixture(t)
	r.FableOpen, r.SessionFull, r.SessionResetAt = true, true, reset.Add(-time.Minute)
	if err := g.m.RecoverClaudeReset(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	if a, _ = g.m.GetByID("a"); !a.ModelStates["claude-opus-5-5"].Unavailable {
		t.Fatal("cleared a cooldown that may belong to the full 5-hour window")
	}
}

type forgetWindowsSelector struct {
	FillFirstSelector
	windows []string
}

func (s *forgetWindowsSelector) ForgetClaudeLimits(_ string, _ uint64, windows []string, _ time.Time) {
	s.windows = append(s.windows, windows...)
}

func TestClaudeResetLaggingFullReadDoesNotStrandFable(t *testing.T) {
	f := newClaudeResetFixture(t)
	settings := accountpolicy.DefaultSettings()
	settings.Enabled = true
	sel := NewEarliestDeadlineSelector(&policyTestSource{settings: settings, snapshots: map[string]accountpolicy.Snapshot{}}, &FillFirstSelector{})
	sel.now = func() time.Time { return f.now }
	sel.SetBindingAuthResolver(f.m.GetByID)
	t.Cleanup(sel.Stop)
	f.m.SetSelector(sel)
	f.client.headers = true
	obs := f.client.statuses["b"]
	obs.Fable.Used = 100
	f.client.statuses["b"] = obs
	// The first post-claim read lags: Fable still shows full with the same reset.
	f.client.staleFable["b"] = true
	f.client.results = []string{"reset"}
	f.c.tick(context.Background())
	// A later read, after the claim was confirmed, still lags.
	f.now = f.now.Add(time.Minute)
	f.c.tick(context.Background())
	b, _ := f.m.GetByID("b")
	if !sel.claudeLimitBlocked("b", b.RegistrationEpoch, "claude-fable-5-2", f.now) {
		t.Fatal("setup: the lagging read did not mark Fable full")
	}
	// The reset shows up: the same deadline, now open.
	obs = f.client.statuses["b"]
	obs.Fable.Used = 0
	f.client.statuses["b"] = obs
	f.now = f.now.Add(time.Minute)
	f.c.tick(context.Background())
	if !f.op(t, "b").Recovered {
		t.Fatalf("op = %+v", f.op(t, "b"))
	}
	if sel.claudeLimitBlocked("b", b.RegistrationEpoch, "claude-fable-5-2", f.now) {
		t.Fatal("Fable stays blocked on the restored account after the reset became visible")
	}
}

func TestClaudeResetForcedAccountOnlyServes(t *testing.T) {
	f := newClaudeResetFixture(t)
	f.c.opts.Forced = func() string { return "a" }
	f.refused(time.Second) // a refusal while routing is forced to a
	f.client.results = []string{"reset"}
	f.c.tick(context.Background())
	// Only a serves while forced; b and c renew later but cannot serve.
	if len(f.client.claims) != 1 || !strings.HasPrefix(f.client.claims[0], "a/") {
		t.Fatalf("claims = %v, want the forced account", f.client.claims)
	}
}

func TestRecoverClaudeResetFablePassChecksBothDeadlines(t *testing.T) {
	f := newClaudeResetFixture(t)
	weeklyReset := f.client.statuses["a"].Weekly.ResetAt
	fableReset := weeklyReset.Add(-24 * time.Hour)
	// The Fable cooldown came from the weekly window; the weekly pass ran
	// while Fable was still unconfirmed, so the Fable pass must check both.
	r := ClaudeResetRecovery{CredentialID: "a", AccountUUID: "acct-a", OrganizationUUID: f.client.identity["a"][1], ClearsWeekly: true, ClearsFable: true,
		WeeklyResetAt: weeklyReset, FableResetAt: fableReset, WeeklyOpen: true, FableOpen: false, ObservedAt: f.now, ConfirmedAt: f.now,
		Pass: &ClaudeResetPass{Weekly: true}, Fenced: true}
	if err := f.m.RecoverClaudeReset(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	if a, _ := f.m.GetByID("a"); !a.ModelStates["claude-fable-5-2"].Unavailable {
		t.Fatal("Fable cooldown cleared before Fable was confirmed")
	}
	r.FableOpen, r.Pass = true, &ClaudeResetPass{Fable: true}
	if err := f.m.RecoverClaudeReset(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	if a, _ := f.m.GetByID("a"); a.ModelStates["claude-fable-5-2"].Unavailable {
		t.Fatal("weekly-caused Fable cooldown stranded after the Fable pass")
	}
}

func TestRecoverClaudeResetFableRepairsCredentialWideCooldown(t *testing.T) {
	f := newClaudeResetFixture(t)
	weeklyReset := f.client.statuses["a"].Weekly.ResetAt
	fableReset := weeklyReset.Add(-24 * time.Hour)
	sessionReset := f.now.Add(2 * time.Hour)
	set := func(until time.Time) {
		a, _ := f.m.GetByID("a")
		// Only the credential-wide cooldown blocks; the models themselves are open.
		a.ModelStates = map[string]*ModelState{"claude-opus-5-5": {Status: StatusActive}, "claude-fable-5-2": {Status: StatusActive}}
		a.Quota = QuotaState{Exceeded: true, Reason: "quota", NextRecoverAt: until}
		a.Unavailable, a.NextRetryAfter, a.LastError = true, until, &Error{HTTPStatus: 429}
		if _, err := f.m.Update(context.Background(), a); err != nil {
			t.Fatal(err)
		}
	}
	r := ClaudeResetRecovery{CredentialID: "a", AccountUUID: "acct-a", OrganizationUUID: f.client.identity["a"][1], ClearsFable: true,
		FableResetAt: fableReset, WeeklyOpen: true, FableOpen: true, ObservedAt: f.now, ConfirmedAt: f.now}
	// A refusal of the 5-hour and Fable windows set the credential-wide
	// cooldown to the later, Fable deadline; the 5-hour window renewed since.
	set(fableReset.Add(40 * time.Second))
	if err := f.m.RecoverClaudeReset(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	if a, _ := f.m.GetByID("a"); a.Unavailable || a.Quota.Exceeded {
		t.Fatalf("a Fable reset left the credential blocked: unavailable %v quota %+v", a.Unavailable, a.Quota)
	}
	// A credential-wide cooldown that may still belong to a full 5-hour window stays.
	set(sessionReset.Add(40 * time.Second))
	r.SessionFull, r.SessionResetAt = true, sessionReset
	if err := f.m.RecoverClaudeReset(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	if a, _ := f.m.GetByID("a"); !a.Unavailable {
		t.Fatal("cleared a credential-wide cooldown of the full 5-hour window")
	}
}

// A Fable request refused by the 5-hour and Fable windows sets a
// credential-scoped cooldown to the Fable deadline and wraps the sibling model
// states in it. A Fable-only reset must release those wrappers too, while an
// independent cooldown underneath survives.
func TestRecoverClaudeResetReleasesPropagatedCredentialCooldown(t *testing.T) {
	m := NewManager(nil, nil, nil)
	id := "claude-propagated-" + uuid.NewString()
	opus, fable, sonnet := "claude-opus-5-5", "claude-fable-5-2", "claude-sonnet-5-5"
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(id, "claude", []*registry.ModelInfo{{ID: opus}, {ID: fable}, {ID: sonnet}})
	t.Cleanup(func() { reg.UnregisterClient(id) })
	org := "33333333-3333-3333-3333-333333333333"
	if _, err := m.Register(context.Background(), &Auth{ID: id, Provider: "claude", Status: StatusActive,
		Metadata: map[string]any{"access_token": "tok", "account_uuid": "acct-p", "organization_uuid": org}}); err != nil {
		t.Fatal(err)
	}
	mark := func(model string, ok bool, retry time.Duration, credential bool) {
		r := Result{AuthID: id, Provider: "claude", Model: model, Success: ok, CredentialScope: credential}
		if !ok {
			r.RetryAfter = &retry
			r.Error = &Error{HTTPStatus: http.StatusTooManyRequests, Message: "limit"}
		}
		m.MarkResult(context.Background(), r)
	}
	mark(sonnet, false, 3*time.Hour, false) // independent model-scoped block
	mark(opus, true, 0, false)
	fableDeadline := time.Now().Add(5 * 24 * time.Hour).Truncate(time.Second)
	mark(fable, false, time.Until(fableDeadline), true)
	a, _ := m.GetByID(id)
	if blocked, _, _ := isAuthBlockedForModel(a, opus, time.Now()); !blocked {
		t.Fatal("setup: the credential-scoped refusal did not block Opus")
	}
	r := ClaudeResetRecovery{CredentialID: id, AccountUUID: "acct-p", OrganizationUUID: org, ClearsFable: true,
		FableResetAt: fableDeadline, WeeklyOpen: true, FableOpen: true, ObservedAt: time.Now().Add(time.Second), ConfirmedAt: time.Now()}
	if err := m.RecoverClaudeReset(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	a, _ = m.GetByID(id)
	for _, model := range []string{opus, fable} {
		if blocked, reason, _ := isAuthBlockedForModel(a, model, time.Now()); blocked {
			t.Fatalf("%s still blocked after the Fable reset: %v (state %+v)", model, reason, a.ModelStates[model])
		}
	}
	if blocked, _, _ := isAuthBlockedForModel(a, sonnet, time.Now()); !blocked {
		t.Fatal("the independent Sonnet cooldown did not survive")
	}
}

func TestRecoverClaudeResetKeepsIndependentCooldownBelowReportingModel(t *testing.T) {
	f := newClaudeResetFixture(t)
	weeklyReset := f.client.statuses["a"].Weekly.ResetAt
	fableReset := weeklyReset.Add(-24 * time.Hour)
	independent := f.now.Add(2 * time.Hour)
	a, _ := f.m.GetByID("a")
	// Fable had its own model-scoped cooldown when a credential-scoped Fable
	// refusal wrapped it (the reporting model keeps the earlier block below).
	st := quotaCooldown(fableReset.Add(40 * time.Second))
	below := quotaCooldown(independent)
	st.credentialQuotaShadow = below
	a.ModelStates = map[string]*ModelState{"claude-fable-5-2": st, "claude-opus-5-5": {Status: StatusActive}}
	if _, err := f.m.Update(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	r := ClaudeResetRecovery{CredentialID: "a", AccountUUID: "acct-a", OrganizationUUID: f.client.identity["a"][1], ClearsFable: true,
		FableResetAt: fableReset, WeeklyOpen: true, FableOpen: true, ObservedAt: f.now.Add(time.Second), ConfirmedAt: f.now}
	if err := f.m.RecoverClaudeReset(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	a, _ = f.m.GetByID("a")
	if got := a.ModelStates["claude-fable-5-2"]; got == nil || !got.Unavailable || !got.NextRetryAfter.Equal(independent) {
		t.Fatalf("independent Fable cooldown not reinstated: %+v", got)
	}
}

func TestRecoverClaudeResetForgetsOnlyClearedWindow(t *testing.T) {
	f := newClaudeResetFixture(t)
	sel := &forgetWindowsSelector{}
	f.m.SetSelector(sel)
	base := ClaudeResetRecovery{CredentialID: "a", AccountUUID: "acct-a", OrganizationUUID: f.client.identity["a"][1], ConfirmedAt: f.now, ObservedAt: f.now, WeeklyOpen: true, FableOpen: true}
	weeklyOnly := base
	weeklyOnly.ClearsWeekly = true
	if err := f.m.RecoverClaudeReset(context.Background(), weeklyOnly); err != nil {
		t.Fatal(err)
	}
	if len(sel.windows) != 0 {
		t.Fatalf("weekly-only reset forgot %v", sel.windows)
	}
	fable := base
	fable.ClearsFable = true
	if err := f.m.RecoverClaudeReset(context.Background(), fable); err != nil {
		t.Fatal(err)
	}
	if len(sel.windows) != 1 || sel.windows[0] != claudeFableWindow {
		t.Fatalf("forgot %v, want the Fable window", sel.windows)
	}
}

func TestSettledComparesEachWindowWithItsOwnBaseline(t *testing.T) {
	now := time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)
	reset := now.Add(48 * time.Hour)
	op := claudereset.Operation{GrantID: "g", ClearsWeekly: true, ClearsFable: true, ResetsLeftBefore: 1,
		WeeklyBefore: &claudereset.WindowBaseline{Used: 100, ResetAt: reset}, FableBefore: &claudereset.WindowBaseline{Used: 20, ResetAt: reset}}
	if _, known := settled(op, claudereset.Observation{}, now); known {
		t.Fatal("vanished grant settled without a reported window")
	}
	unchanged := claudereset.Observation{Weekly: claudereset.Window{Known: true, Used: 100}, Fable: claudereset.Window{Known: true, Used: 20}}
	if _, known := settled(op, unchanged, now); known {
		t.Fatal("unchanged windows taken as a spent reset (Fable compared with the weekly baseline)")
	}
	dropped := claudereset.Observation{Weekly: claudereset.Window{Known: true, Used: 1}, Fable: claudereset.Window{Known: true, Used: 20}}
	if consumed, known := settled(op, dropped, now); !known || !consumed {
		t.Fatal("dropped weekly usage not accepted as a spent reset")
	}
	if _, known := settled(op, dropped, reset.Add(time.Hour)); known {
		t.Fatal("a natural renewal was taken as a spent reset")
	}
}

func TestClaudeResetPassiveSignalsNeverDriveClaims(t *testing.T) {
	f := newClaudeResetFixture(t)
	// c's verified inventory shows allowance left; a later passive header says
	// it is used up. Only verified evidence may justify a spend.
	f.client.statuses["c"] = claudeResetObs(40, f.now.Add(72*time.Hour), 1)
	f.c.refresh(context.Background(), f.c.claudeAuths(), func(claudeResetStatusEntry) bool { return true })
	c, _ := f.m.GetByID("c")
	c.Quota.ObservedAt = f.now.Add(time.Second)
	c.Quota.Signals = map[string]string{"Anthropic-Ratelimit-Unified-7d-Utilization": "1", "Anthropic-Ratelimit-Unified-7d-Status": "rejected"}
	if _, err := f.m.Update(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	f.client.results = []string{"reset"}
	f.c.tick(context.Background())
	if len(f.client.claims) != 0 {
		t.Fatalf("passive headers drove a claim: %v", f.client.claims)
	}
}

func TestClaudeResetGateClosedAfterJournalMarksNotSent(t *testing.T) {
	f := newClaudeResetFixture(t)
	saves := 0
	f.c.opts.Gate = func() (bool, string) {
		// Open through planning; closed once the attempt is journaled.
		if len(f.ops(t)) > 0 {
			saves++
			return false, "not_writer"
		}
		return true, ""
	}
	f.client.results = []string{"reset"}
	f.c.tick(context.Background())
	if len(f.client.claims) != 0 {
		t.Fatalf("claim sent after the gate closed: %v", f.client.claims)
	}
	op := f.op(t, "b")
	if op.State != claudereset.OpFailed || op.Result != claudereset.ResultNotSent || saves == 0 {
		t.Fatalf("op = %+v", op)
	}
	if h := claudereset.Summarize(f.ops(t), f.now); !h.BackoffUntil[claudereset.AccountKey("acct-b", "b")].IsZero() {
		t.Fatalf("an unsent claim paused the account: %+v", h)
	}
}

func TestStopClaudeResetControllerDrains(t *testing.T) {
	m := NewManager(nil, nil, nil)
	m.StartClaudeResetController(context.Background(), &fakeClaudeResetClient{}, ClaudeResetOptions{
		Gate:     func() (bool, string) { return false, "not_writer" },
		Lock:     func() (func(), error) { return func() {}, nil },
		StateDir: func() string { return t.TempDir() },
	})
	m.claudeResetMu.Lock()
	c := m.claudeResets
	m.claudeResetMu.Unlock()
	m.StopClaudeResetController()
	select {
	case <-c.done:
	default:
		t.Fatal("controller still running after stop")
	}
}

// A forced account whose weekly cooldown was restored after a restart makes
// the policy selector refuse with account_policy_unavailable. That refusal,
// through the real Manager.Execute path and with no preloaded need, must arm
// the forced account's weekly reset.
func TestClaudeResetForcedAccountCooldownThroughExecute(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	model := "claude-opus-5-5"
	reset := now.Add(96 * time.Hour)
	executor := &claudeCancellationTestExecutor{}
	m := NewManager(nil, nil, NoopHook{})
	m.SetRetryConfig(0, 0, 0)
	m.RegisterExecutor(executor)
	ids := map[string]string{"a": "claude-forced-a-" + uuid.NewString(), "b": "claude-forced-b-" + uuid.NewString()}
	client := &fakeClaudeResetClient{statuses: map[string]claudereset.Observation{}, identity: map[string][2]string{}, statusReads: map[string]int{},
		failStatus: map[string]bool{}, stale: map[string]bool{}, staleFable: map[string]bool{}}
	for i, key := range []string{"a", "b"} {
		id := ids[key]
		account, org := "acct-"+key, "22222222-2222-2222-2222-22222222222"+string(rune('1'+i))
		a := &Auth{ID: id, Provider: "claude", Status: StatusActive, Attributes: map[string]string{"auth_kind": "oauth"},
			Metadata: map[string]any{"access_token": "tok-" + key, "account_uuid": account, "organization_uuid": org, "request_retry": float64(0)}}
		if key == "a" {
			a.ModelStates = map[string]*ModelState{model: quotaCooldown(reset.Add(40 * time.Second))}
		}
		registry.GetGlobalRegistry().RegisterClient(id, "claude", []*registry.ModelInfo{{ID: model}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
		if _, err := m.Register(context.Background(), a); err != nil {
			t.Fatal(err)
		}
		client.identity[id] = [2]string{account, org}
	}
	client.statuses[ids["a"]] = claudeResetObs(100, reset, 1)
	client.statuses[ids["b"]] = claudeResetObs(10, reset, 1)
	settings := accountpolicy.DefaultSettings()
	settings.Enabled = true
	settings.ForceAccount = ids["a"]
	sel := NewEarliestDeadlineSelector(&policyTestSource{settings: settings, snapshots: map[string]accountpolicy.Snapshot{}}, &FillFirstSelector{})
	sel.SetBindingAuthResolver(m.GetByID)
	t.Cleanup(sel.Stop)
	m.SetSelector(sel)
	c := newClaudeResetController(m, client, ClaudeResetOptions{
		Gate:     func() (bool, string) { return true, "" },
		Lock:     func() (func(), error) { return func() {}, nil },
		StateDir: func() string { return t.TempDir() },
		Held:     func(string) bool { return false },
		Forced:   func() string { return ids["a"] },
		Now:      func() time.Time { return now },
	})
	m.claudeResetMu.Lock()
	m.claudeResets = c
	m.claudeResetMu.Unlock()
	c.refresh(context.Background(), c.claudeAuths(), func(claudeResetStatusEntry) bool { return true })

	if _, err := m.Execute(context.Background(), []string{"claude"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{}); err == nil {
		t.Fatal("Execute served while the forced account is cooling down")
	}
	if executor.executeCalls.Load() != 0 {
		t.Fatalf("an excluded account served the request: %d calls", executor.executeCalls.Load())
	}
	if r := m.claudeRefusalTimes(); r.localWeekly.at.IsZero() {
		t.Fatalf("the forced account's weekly refusal was not recorded: %+v", r)
	}
	client.results = []string{"reset"}
	c.tick(context.Background())
	if len(client.claims) != 1 || !strings.HasPrefix(client.claims[0], ids["a"]+"/") {
		t.Fatalf("claims = %v, want the forced account", client.claims)
	}
}

func TestClaudeRefusalKeepsThePoolItStartedUnder(t *testing.T) {
	f := newClaudeResetFixture(t)
	f.clearRefusals()
	f.client.statuses["c"] = claudeResetObs(100, f.client.statuses["c"].Weekly.ResetAt, 1)
	forced := ""
	f.c.opts.Forced = func() string { return forced }
	f.c.refresh(context.Background(), f.c.claudeAuths(), func(claudeResetStatusEntry) bool { return true })
	f.c.tick(context.Background()) // evaluates, caching the full pool
	forced = "a"
	// A request starts while routing is forced to a, and the override is
	// cleared before it fails: its refusal belongs to the pool {a}.
	_, lease := f.m.trackPolicyRequest(context.Background(), cliproxyexecutor.Options{}, claudeDemand)
	defer lease.release()
	forced = ""
	f.m.noteClaudeRequestOutcome([]string{"claude"}, "claude-opus-5-5", newModelCooldownError("claude-opus-5-5", "claude", time.Hour), lease)
	f.client.results = []string{"reset"}
	f.now = f.now.Add(time.Minute)
	f.c.tick(context.Background())
	if r := f.m.claudeRefusalTimes(); !r.localWeekly.at.IsZero() {
		t.Fatalf("a refusal under a routing change was recorded: %+v", r)
	}
	if len(f.client.claims) != 0 {
		t.Fatalf("a forced-pool refusal was spent on the full pool: %v", f.client.claims)
	}
	// A refusal of a request routed under the full pool is need there.
	f.outcome("claude-opus-5-5", newModelCooldownError("claude-opus-5-5", "claude", time.Hour))
	f.now = f.now.Add(time.Minute)
	f.c.tick(context.Background())
	if len(f.client.claims) != 1 || !strings.HasPrefix(f.client.claims[0], "b/") {
		t.Fatalf("claims = %v, want b", f.client.claims)
	}
}

func TestClaudeResetLocalRefusalCountsSessionBlockedPeers(t *testing.T) {
	f := newClaudeResetFixture(t)
	f.clearRefusals()
	// b has weekly allowance left, but its verified 5-hour window is full for
	// hours: it cannot serve and no reset grant reopens it.
	b := claudeResetObs(10, f.client.statuses["b"].Weekly.ResetAt, 1)
	b.Session = claudereset.Window{Known: true, Used: 100, ResetAt: f.now.Add(3 * time.Hour)}
	f.client.statuses["b"] = b
	f.client.statuses["c"] = claudeResetObs(100, f.client.statuses["c"].Weekly.ResetAt, 1)
	f.c.refresh(context.Background(), f.c.claudeAuths(), func(claudeResetStatusEntry) bool { return true })
	f.outcome("claude-opus-5-5", newModelCooldownError("claude-opus-5-5", "claude", time.Hour))
	if r := f.m.claudeRefusalTimes(); r.localWeekly.at.IsZero() {
		t.Fatal("refusal of a fleet blocked by weekly and 5-hour windows not recorded")
	}
	f.client.results = []string{"reset"}
	f.now = f.now.Add(time.Minute)
	f.c.tick(context.Background())
	// c renews last among the weekly-exhausted accounts.
	if len(f.client.claims) != 1 || !strings.HasPrefix(f.client.claims[0], "c/") {
		t.Fatalf("claims = %v, want c", f.client.claims)
	}
}

func TestClaudeResetLocalRefusalOfSessionOnlyFleetIsNotNeed(t *testing.T) {
	f := newClaudeResetFixture(t)
	f.clearRefusals()
	for _, id := range []string{"a", "b", "c"} {
		obs := claudeResetObs(10, f.client.statuses[id].Weekly.ResetAt, 1)
		obs.Session = claudereset.Window{Known: true, Used: 100, ResetAt: f.now.Add(3 * time.Hour)}
		f.client.statuses[id] = obs
	}
	f.c.refresh(context.Background(), f.c.claudeAuths(), func(claudeResetStatusEntry) bool { return true })
	f.outcome("claude-opus-5-5", newModelCooldownError("claude-opus-5-5", "claude", time.Hour))
	if r := f.m.claudeRefusalTimes(); !r.localWeekly.at.IsZero() || !r.localFable.at.IsZero() {
		t.Fatalf("a fleet blocked only by 5-hour windows counted as need: %+v", r)
	}
}

// claudeDemand is the demand a Claude request registers, as Execute does.
var claudeDemand = policyRequestDemand{providers: []string{"claude"}, model: "claude-opus-5-5"}

// weeklyRefusedRequest starts a Claude request (capturing the routing pool),
// marks an upstream weekly-window refusal on it and returns its lease.
func (f *claudeResetFixture) weeklyRefusedRequest(t *testing.T) *policyRequestLease {
	opts, lease := f.m.trackPolicyRequest(context.Background(), cliproxyexecutor.Options{}, claudeDemand)
	t.Cleanup(lease.release)
	h := http.Header{}
	h.Set("Anthropic-Ratelimit-Unified-7d-Status", "rejected")
	f.m.noteClaudeWindowRefusal(Result{Provider: "claude", Model: "claude-opus-5-5", Options: opts}, h)
	return lease
}

func TestClaudeRefusalUnderHoldDoesNotSpendTheHeldAccount(t *testing.T) {
	f := newClaudeResetFixture(t)
	f.clearRefusals()
	f.c.tick(context.Background()) // evaluates the full pool
	// b is held between evaluations; a request starts while only a and c route.
	f.held["b"] = true
	lease := f.weeklyRefusedRequest(t)
	f.m.noteClaudeRequestOutcome([]string{"claude"}, "claude-opus-5-5", quotaRefusal{}, lease)
	if r := f.m.claudeRefusalTimes(); r.weekly.at.IsZero() {
		t.Fatal("the weekly refusal was not recorded")
	}
	// b is released: the refusal belongs to {a, c}, not to the pool with b.
	f.held["b"] = false
	f.client.results = []string{"reset"}
	f.now = f.now.Add(time.Minute)
	f.c.tick(context.Background())
	if len(f.client.claims) != 0 {
		t.Fatalf("a refusal under a hold spent the held account's grant: %v", f.client.claims)
	}
}

func TestClaudeLocalRefusalIsJudgedOnTheStartingPool(t *testing.T) {
	f := newClaudeResetFixture(t)
	f.clearRefusals()
	// b can still serve 4 points; a and c are out.
	f.client.statuses["b"] = claudeResetObs(96, f.client.statuses["b"].Weekly.ResetAt, 1)
	f.client.statuses["c"] = claudeResetObs(100, f.client.statuses["c"].Weekly.ResetAt, 1)
	f.c.refresh(context.Background(), f.c.claudeAuths(), func(claudeResetStatusEntry) bool { return true })
	_, lease := f.m.trackPolicyRequest(context.Background(), cliproxyexecutor.Options{}, claudeDemand)
	defer lease.release()
	// b is held while the request runs, so selection refuses it locally; b
	// was in the request's pool and is not window-blocked, so this is not need.
	f.held["b"] = true
	f.m.noteClaudeRequestOutcome([]string{"claude"}, "claude-opus-5-5", newModelCooldownError("claude-opus-5-5", "claude", time.Hour), lease)
	if r := f.m.claudeRefusalTimes(); !r.localWeekly.at.IsZero() {
		t.Fatalf("a refusal caused by a hold counted as weekly need: %+v", r)
	}
	f.held["b"] = false
	f.client.results = []string{"reset"}
	f.now = f.now.Add(time.Minute)
	f.c.tick(context.Background())
	if len(f.client.claims) != 0 {
		t.Fatalf("claims = %v, want none", f.client.claims)
	}
}

func TestClaudeNeedClaimRechecksThePoolBeforeSending(t *testing.T) {
	f := newClaudeResetFixture(t)
	journaled := regexp.MustCompile(`"attempts":\s*1`)
	// After the claim on b is journaled, a is held: the pool whose refusal
	// justified the claim is gone, so the claim is not sent.
	f.c.opts.Gate = func() (bool, string) {
		if data, err := os.ReadFile(filepath.Join(f.dir, claudereset.JournalFile)); err == nil && journaled.Match(data) {
			f.held["a"] = true
		}
		return true, ""
	}
	f.client.results = []string{"reset"}
	f.c.tick(context.Background())
	if len(f.client.claims) != 0 {
		t.Fatalf("claim sent after its routing pool changed: %v", f.client.claims)
	}
	if op := f.op(t, "b"); op.Result != claudereset.ResultNotSent {
		t.Fatalf("op = %+v, want not_sent", op)
	}
}

func TestClaudeRefusalDuringAHoldAndReleaseIsNotNeed(t *testing.T) {
	f := newClaudeResetFixture(t)
	f.clearRefusals()
	// A request starts under the full pool and is dispatched to a.
	lease := f.weeklyRefusedRequest(t)
	// While a is in flight, b is held and released again, so the retry may
	// have skipped b: the membership looks the same, the revision does not.
	f.hold("b", true)
	f.hold("b", false)
	f.m.noteClaudeRequestOutcome([]string{"claude"}, "claude-opus-5-5", quotaRefusal{}, lease)
	if r := f.m.claudeRefusalTimes(); !r.weekly.at.IsZero() {
		t.Fatalf("a refusal across a hold and release was recorded: %+v", r)
	}
	f.client.results = []string{"reset"}
	f.now = f.now.Add(time.Minute)
	f.c.tick(context.Background())
	if len(f.client.claims) != 0 {
		t.Fatalf("claims = %v, want none", f.client.claims)
	}
}

func TestClaudeRefusalEvidenceIsNotRevivedByARelease(t *testing.T) {
	f := newClaudeResetFixture(t)
	f.clearRefusals()
	lease := f.weeklyRefusedRequest(t)
	f.m.noteClaudeRequestOutcome([]string{"claude"}, "claude-opus-5-5", quotaRefusal{}, lease)
	if r := f.m.claudeRefusalTimes(); r.weekly.at.IsZero() {
		t.Fatal("the weekly refusal was not recorded")
	}
	// A hold and release after the refusal retire it: the same members under a
	// newer routing revision are a different view.
	f.hold("b", true)
	f.hold("b", false)
	f.client.results = []string{"reset"}
	f.now = f.now.Add(time.Minute)
	f.c.tick(context.Background())
	if len(f.client.claims) != 0 {
		t.Fatalf("claims = %v, want none", f.client.claims)
	}
}

func TestClaudeResendRechecksThePoolBeforeSending(t *testing.T) {
	f := newClaudeResetFixture(t)
	f.client.results = []string{"", "reset"}
	f.c.tick(context.Background())
	if len(f.client.claims) != 1 || f.op(t, "b").State != claudereset.OpPending {
		t.Fatalf("claims = %v op = %+v", f.client.claims, f.op(t, "b"))
	}
	// The resend is journaled, then a is held: the view that justified the
	// resend is gone, so it is not sent and stays pending for reconciliation.
	resend := regexp.MustCompile(`"attempts":\s*2`)
	f.c.opts.Gate = func() (bool, string) {
		if data, err := os.ReadFile(filepath.Join(f.dir, claudereset.JournalFile)); err == nil && resend.Match(data) && !f.held["a"] {
			f.hold("a", true)
		}
		return true, ""
	}
	f.now = f.now.Add(2 * time.Minute)
	f.c.tick(context.Background())
	if len(f.client.claims) != 1 {
		t.Fatalf("resend sent after its routing view changed: %v", f.client.claims)
	}
	if op := f.op(t, "b"); op.State != claudereset.OpPending {
		t.Fatalf("op = %+v, want pending", op)
	}
}

func TestClaudeLocalRefusalNeedsEveryStartingMember(t *testing.T) {
	f := newClaudeResetFixture(t)
	f.client.statuses["c"] = claudeResetObs(100, f.client.statuses["c"].Weekly.ResetAt, 1)
	f.c.refresh(context.Background(), f.c.claudeAuths(), func(claudeResetStatusEntry) bool { return true })
	pool := f.c.pool(f.c.claudeAuths())
	if weekly, _ := f.c.localRefusalCauses(&pool); !weekly {
		t.Fatal("a fleet of verified exhausted members is not weekly-blocked")
	}
	// A starting member that is gone cannot be confirmed blocked.
	pool.members["gone|acct-gone|org-gone"] = true
	if weekly, fable := f.c.localRefusalCauses(&pool); weekly || fable {
		t.Fatalf("classified without evidence for every starting member: weekly=%v fable=%v", weekly, fable)
	}
}

func TestClaudeResetExpiredCredentialDoesNotVetoNeed(t *testing.T) {
	f := newClaudeResetFixture(t)
	f.clearRefusals()
	f.client.statuses["c"] = claudeResetObs(100, f.client.statuses["c"].Weekly.ResetAt, 1)
	// b's access token expired and its refresh keeps failing: selection skips
	// b, and its inventory cannot be read.
	b, _ := f.m.GetByID("b")
	b.Metadata["expired"] = f.now.Add(-time.Minute).Format(time.RFC3339)
	if _, err := f.m.Update(context.Background(), b); err != nil {
		t.Fatal(err)
	}
	if b, _ = f.m.GetByID("b"); !accessTokenExpired(b, f.now) {
		t.Fatal("fixture: b's token is not expired")
	}
	f.client.failStatus["b"] = true
	f.refused(time.Second)
	f.client.results = []string{"reset"}
	f.c.tick(context.Background())
	// b cannot serve, so it adds no assumed allowance and gets no reset; c
	// renews last among the accounts that can.
	if len(f.client.claims) != 1 || !strings.HasPrefix(f.client.claims[0], "c/") {
		t.Fatalf("claims = %v, want c", f.client.claims)
	}
}

func TestClaudePoolReadsOneRoutingSnapshot(t *testing.T) {
	f := newClaudeResetFixture(t)
	f.held["b"] = true
	released := false
	// b is released right after the scan read its hold.
	f.c.opts.Held = func(id string) bool {
		held := f.held[id]
		if id == "b" && !released {
			released = true
			f.hold("b", false)
		}
		return held
	}
	pool := f.c.pool(f.c.claudeAuths())
	if !pool.members[claudePoolMember(mustAuth(t, f.m, "b"))] || pool.revision != f.revision {
		t.Fatalf("pool = %+v at revision %d, want b at %d", pool.members, pool.revision, f.revision)
	}
	// A revision that never settles yields a view nothing can match.
	f.c.opts.Revision = func() uint64 { f.revision++; return f.revision }
	if first, second := f.c.pool(f.c.claudeAuths()).view(), f.c.pool(f.c.claudeAuths()).view(); first == second {
		t.Fatal("unstable routing produced a repeatable view")
	}
}

func mustAuth(t *testing.T, m *Manager, id string) *Auth {
	t.Helper()
	a, ok := m.GetByID(id)
	if !ok {
		t.Fatalf("auth %s missing", id)
	}
	return a
}

func TestClaudeResendNeedsTheOriginalTrigger(t *testing.T) {
	f := newClaudeResetFixture(t)
	f.client.results = []string{"", "reset"}
	f.c.tick(context.Background())
	if op := f.op(t, "b"); op.State != claudereset.OpPending || op.Trigger != claudereset.TriggerWeeklyNeed {
		t.Fatalf("op = %+v, want a pending need claim", op)
	}
	// The need has passed, but b's grant now ends within hours, so a re-plan
	// selects the same grant for expiry: the need claim is not resent on it.
	f.clearRefusals()
	obs := f.client.statuses["b"]
	obs.Grants[0].EndsAt = f.now.Add(3 * time.Hour)
	f.client.statuses["b"] = obs
	f.now = f.now.Add(2 * time.Minute)
	f.c.tick(context.Background())
	if len(f.client.claims) != 1 {
		t.Fatalf("need claim resent on expiry evidence: %v", f.client.claims)
	}
}

func TestClaudeFableNeedCountsOnlyFableCapableAccounts(t *testing.T) {
	f := newClaudeResetFixture(t)
	f.clearRefusals()
	fableGrant := claudereset.Grant{ID: "fable-reset", Label: "Fable reset", Class: claudereset.ClassFable, ClearsFable: true,
		ResetsTotal: 1, ResetsLeft: 1, UsableNow: true, EndsAt: f.now.Add(20 * 24 * time.Hour)}
	for _, id := range []string{"a", "b", "c"} {
		obs := claudeResetObs(20, f.client.statuses[id].Weekly.ResetAt, 1)
		obs.Fable.Used = 100
		f.client.statuses[id] = obs
	}
	// a is Fable-exhausted with a Fable reset; b has Fable allowance open but
	// cannot serve Fable (its credential does not offer the model).
	a := f.client.statuses["a"]
	a.Grants = append(a.Grants, fableGrant)
	f.client.statuses["a"] = a
	b := f.client.statuses["b"]
	b.Fable.Used = 0
	f.client.statuses["b"] = b
	registry.GetGlobalRegistry().RegisterClient("b", "claude", []*registry.ModelInfo{{ID: "claude-opus-5-5"}})
	f.c.refresh(context.Background(), f.c.claudeAuths(), func(claudeResetStatusEntry) bool { return true })
	fableDemand := policyRequestDemand{providers: []string{"claude"}, model: "claude-fable-5-2"}
	opts, lease := f.m.trackPolicyRequest(context.Background(), cliproxyexecutor.Options{}, fableDemand)
	defer lease.release()
	h := http.Header{}
	h.Set("Anthropic-Ratelimit-Unified-7d_oi-Status", "rejected")
	f.m.noteClaudeWindowRefusal(Result{Provider: "claude", Model: "claude-fable-5-2", Options: opts}, h)
	f.m.noteClaudeRequestOutcome([]string{"claude"}, "claude-fable-5-2", quotaRefusal{}, lease)
	f.client.results = []string{"reset"}
	f.now = f.now.Add(time.Minute)
	f.c.tick(context.Background())
	if len(f.client.claims) != 1 || !strings.HasPrefix(f.client.claims[0], "a/fable-reset/") {
		st, _ := f.m.ClaudeResetStatus()
		t.Fatalf("claims = %v, want a's Fable reset; fable = %+v", f.client.claims, st.Fable)
	}
}

func TestClaudeAggregateWeeklyRejectionIsAttributed(t *testing.T) {
	for _, tc := range []struct {
		name   string
		weekly string
		want   bool
	}{{"individual status absent", "", true}, {"individual status allowed", "allowed", false}} {
		f := newClaudeResetFixture(t)
		f.clearRefusals()
		opts, lease := f.m.trackPolicyRequest(context.Background(), cliproxyexecutor.Options{}, claudeDemand)
		h := http.Header{}
		h.Set("Anthropic-Ratelimit-Unified-Status", "rejected")
		h.Set("Anthropic-Ratelimit-Unified-Representative-Claim", "seven_day")
		if tc.weekly != "" {
			h.Set("Anthropic-Ratelimit-Unified-7d-Status", tc.weekly)
		}
		f.m.noteClaudeWindowRefusal(Result{Provider: "claude", Model: "claude-opus-5-5", Options: opts}, h)
		f.m.noteClaudeRequestOutcome([]string{"claude"}, "claude-opus-5-5", quotaRefusal{}, lease)
		lease.release()
		if got := !f.m.claudeRefusalTimes().weekly.at.IsZero(); got != tc.want {
			t.Fatalf("%s: weekly refusal recorded = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestClaudeExpiryClaimRechecksEligibilityFromOneSnapshot(t *testing.T) {
	f := newClaudeResetFixture(t)
	f.clearRefusals()
	obs := f.client.statuses["a"]
	// a renews in 48h: a grant ending 4h before that is spent early.
	obs.Grants[0].EndsAt = f.now.Add(44 * time.Hour)
	f.client.statuses["a"] = obs
	forced := ""
	f.c.opts.Forced = func() string { return forced }
	journaled := regexp.MustCompile(`"attempts":\s*1`)
	armed, moved := false, false
	f.c.opts.Gate = func() (bool, string) {
		if data, err := os.ReadFile(filepath.Join(f.dir, claudereset.JournalFile)); err == nil && journaled.Match(data) {
			armed = true
		}
		return true, ""
	}
	// During the final check, after force-account was read, routing is forced
	// to b: the expiry claim on a must not be sent.
	f.c.opts.Held = func(id string) bool {
		if armed && !moved && id == "a" {
			moved = true
			forced = "b"
			f.revision++
		}
		return f.held[id]
	}
	f.client.results = []string{"reset"}
	f.c.tick(context.Background())
	if !moved {
		t.Fatal("fixture: no expiry claim reached the final check")
	}
	if len(f.client.claims) != 0 {
		t.Fatalf("expiry claim sent after routing moved away: %v", f.client.claims)
	}
	if op := f.op(t, "a"); op.Trigger != claudereset.TriggerExpiry || op.Result != claudereset.ResultNotSent {
		t.Fatalf("op = %+v, want a not-sent expiry claim", op)
	}
}

func TestClaudeRouteCapableKeepsQuotaButNotModelSupportBlocks(t *testing.T) {
	f := newClaudeResetFixture(t)
	a := mustAuth(t, f.m, "a")
	// The fixture's quota cooldowns keep a in the route: a reset restores them.
	if !f.c.routeCapable(a, "claude-fable-5-2", f.now) {
		t.Fatal("a quota-cooling account left its route")
	}
	a.ModelStates["claude-fable-5-2"] = &ModelState{Status: StatusError, Unavailable: true, NextRetryAfter: f.now.Add(12 * time.Hour),
		LastError: &Error{HTTPStatus: 400, Message: "requested model is not supported"}}
	if f.c.routeCapable(a, "claude-fable-5-2", f.now) {
		t.Fatal("a model-support cooldown kept the account in the Fable route")
	}
	if !f.c.routeCapable(a, "claude-opus-5-5", f.now) {
		t.Fatal("a Fable model-support cooldown removed the account from the Opus route")
	}
}

func TestClaudeResetClaimsWhileTheAccountServes(t *testing.T) {
	f := newClaudeResetFixture(t)
	// b, the account renewing last, is serving a request (for example a long
	// stream) when the fleet runs out.
	_, lease := f.m.trackPolicyRequest(context.Background(), cliproxyexecutor.Options{}, claudeDemand)
	defer lease.release()
	lease.selectAuth("b")
	if f.m.PolicyIsIdle("b") {
		t.Fatal("fixture: b is not serving")
	}
	f.client.results = []string{"reset"}
	f.c.tick(context.Background())
	// The reset is spent without waiting for b to go idle, and the running
	// request is left alone.
	if len(f.client.claims) != 1 || !strings.HasPrefix(f.client.claims[0], "b/") {
		t.Fatalf("claims = %v, want b while it serves", f.client.claims)
	}
	if op := f.op(t, "b"); op.State != claudereset.OpDone {
		t.Fatalf("op = %+v, want done", op)
	}
	if got := f.m.PolicyRuntime("b").ActiveRequests; got != 1 {
		t.Fatalf("active requests on b = %d, want the running request kept", got)
	}
}

// lastCallFixture is the usual fleet with every grant ending in 8 minutes and
// no refused request: only the last call can spend.
func lastCallFixture(t *testing.T) *claudeResetFixture {
	f := newClaudeResetFixture(t)
	f.clearRefusals()
	for _, id := range []string{"a", "b", "c"} {
		obs := f.client.statuses[id]
		obs.Grants[0].EndsAt = f.now.Add(8 * time.Minute)
		f.client.statuses[id] = obs
	}
	return f
}

// TestClaudeResetLastCallSpendsEveryGrant: three grants end together while no
// account can serve (held, forced elsewhere, no usage, no demand); one tick
// spends each, and a refused one never starves the others.
func TestClaudeResetLastCallSpendsEveryGrant(t *testing.T) {
	f := lastCallFixture(t)
	for _, id := range []string{"a", "b", "c"} {
		obs := f.client.statuses[id]
		obs.Weekly.Used = 0
		f.client.statuses[id] = obs
	}
	f.held["a"] = true
	f.c.opts.Forced = func() string { return "zz-elsewhere" }
	f.client.results = []string{"not_eligible", "reset", "reset"}
	f.c.tick(context.Background())
	if len(f.client.claims) != 3 {
		t.Fatalf("claims = %v, want three in one tick", f.client.claims)
	}
	for i, want := range []string{"a/", "b/", "c/"} {
		if !strings.HasPrefix(f.client.claims[i], want+"full-reset-2611/") {
			t.Fatalf("claims = %v", f.client.claims)
		}
	}
	for _, id := range []string{"b", "c"} {
		if op := f.op(t, id); op.State != claudereset.OpDone || op.Trigger != claudereset.TriggerLastCall {
			t.Fatalf("%s op = %+v", id, op)
		}
	}
	// The refused account is retried on the next tick despite its backoff.
	f.now = f.now.Add(time.Minute)
	f.client.results = []string{"reset"}
	f.c.tick(context.Background())
	if len(f.client.claims) != 4 || !strings.HasPrefix(f.client.claims[3], "a/") {
		t.Fatalf("claims = %v, want a retried", f.client.claims)
	}
	// Nothing is left to spend.
	f.now = f.now.Add(time.Minute)
	f.c.tick(context.Background())
	if len(f.client.claims) != 4 {
		t.Fatalf("claims = %v, want no more", f.client.claims)
	}
}

// TestClaudeResetLastCallWaitsForItsWindow: a partly used account keeps its
// grant until the last call opens.
func TestClaudeResetLastCallWaitsForItsWindow(t *testing.T) {
	f := lastCallFixture(t)
	for _, id := range []string{"a", "b", "c"} {
		obs := f.client.statuses[id]
		obs.Weekly.Used = 60
		obs.Grants[0].EndsAt = f.now.Add(3 * time.Hour)
		f.client.statuses[id] = obs
	}
	f.c.tick(context.Background())
	if len(f.client.claims) != 0 {
		t.Fatalf("claims = %v, want none hours before the end", f.client.claims)
	}
}

// TestClaudeResetLastCallResendsEachPendingClaim: unknown outcomes on all
// accounts are each resent with their own request ID.
func TestClaudeResetLastCallResendsEachPendingClaim(t *testing.T) {
	f := lastCallFixture(t)
	f.client.results = []string{"", "", ""}
	f.c.tick(context.Background()) // a, b, c: unknown
	f.now = f.now.Add(time.Minute)
	f.client.results = []string{"", "reset", "reset"}
	f.c.tick(context.Background()) // all resent; a unknown again
	f.now = f.now.Add(time.Minute)
	f.client.results = []string{"reset"}
	f.c.tick(context.Background()) // a resent
	byAuth := map[string][]string{}
	for _, claim := range f.client.claims {
		parts := strings.Split(claim, "/")
		byAuth[parts[0]] = append(byAuth[parts[0]], parts[2])
	}
	for id, n := range map[string]int{"a": 3, "b": 2, "c": 2} {
		reqs := byAuth[id]
		if len(reqs) != n {
			t.Fatalf("%s claims = %v (all %v)", id, reqs, f.client.claims)
		}
		for _, r := range reqs {
			if r != reqs[0] {
				t.Fatalf("%s resent with a new request id: %v", id, reqs)
			}
		}
		if op := f.op(t, id); op.State != claudereset.OpDone {
			t.Fatalf("%s op = %+v", id, op)
		}
	}
}

// TestClaudeResetLastCallSurvivesAccountFailingLocally: a's reads start
// failing in the last call (no refusal, so no backoff); b and c are still
// spent in the same tick.
func TestClaudeResetLastCallSurvivesAccountFailingLocally(t *testing.T) {
	f := lastCallFixture(t)
	ends := f.now.Add(30 * time.Minute)
	for _, id := range []string{"a", "b", "c"} {
		obs := f.client.statuses[id]
		obs.Weekly.Used = 60
		obs.Grants[0].EndsAt = ends
		f.client.statuses[id] = obs
	}
	f.c.tick(context.Background()) // verified reads, nothing due yet
	if len(f.client.claims) != 0 {
		t.Fatalf("claims before the last call: %v", f.client.claims)
	}
	f.now = ends.Add(-8 * time.Minute)
	f.client.failStatus["a"] = true
	f.client.results = []string{"reset", "reset"}
	f.c.tick(context.Background())
	if len(f.client.claims) != 2 || !strings.HasPrefix(f.client.claims[0], "b/") || !strings.HasPrefix(f.client.claims[1], "c/") {
		t.Fatalf("claims = %v, want b and c despite a failing", f.client.claims)
	}
	// a is spent as soon as it can be read again.
	f.client.failStatus["a"] = false
	f.now = f.now.Add(time.Minute)
	f.client.results = []string{"reset"}
	f.c.tick(context.Background())
	if len(f.client.claims) != 3 || !strings.HasPrefix(f.client.claims[2], "a/") {
		t.Fatalf("claims = %v, want a after it recovers", f.client.claims)
	}
}

type lastCallRefreshExecutor struct {
	mockOAuthErrorExecutor
	onRefresh func(*Auth)
}

func (e *lastCallRefreshExecutor) Refresh(_ context.Context, a *Auth) (*Auth, error) {
	e.refreshCalls.Add(1)
	if e.onRefresh != nil {
		e.onRefresh(a)
	}
	a.Metadata["access_token"] = "renewed-" + a.ID
	a.Metadata["expired"] = time.Now().Add(time.Hour).Format(time.RFC3339)
	return a, nil
}

// TestClaudeResetLastCallRefreshesNeverReadToken: after a restart, an account
// whose token expired and that routing does not refresh is still read and
// spent: the controller refreshes its token to learn its grants.
func TestClaudeResetLastCallRefreshesNeverReadToken(t *testing.T) {
	f := lastCallFixture(t)
	e := &lastCallRefreshExecutor{mockOAuthErrorExecutor: mockOAuthErrorExecutor{id: "claude"}}
	f.m.RegisterExecutor(e)
	a, _ := f.m.GetByID("a")
	a.Metadata["expired"] = f.now.Add(-time.Minute).Format(time.RFC3339)
	if _, err := f.m.Update(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	f.client.results = []string{"reset", "reset", "reset"}
	f.c.tick(context.Background())
	if e.refreshCalls.Load() == 0 {
		t.Fatal("a's expired token was never refreshed")
	}
	if len(f.client.claims) != 3 || !strings.HasPrefix(f.client.claims[0], "a/") {
		t.Fatalf("claims = %v, want a, b and c", f.client.claims)
	}
}

// TestClaudeResetLastCallRenewsRejectedToken: a's token looks valid but was
// rejected (unauthorized, reads fail); near the last call the controller
// renews it, reads a again and spends its grant.
func TestClaudeResetLastCallRenewsRejectedToken(t *testing.T) {
	f := lastCallFixture(t)
	ends := f.now.Add(30 * time.Minute)
	for _, id := range []string{"a", "b", "c"} {
		obs := f.client.statuses[id]
		obs.Weekly.Used = 60
		obs.Grants[0].EndsAt = ends
		f.client.statuses[id] = obs
	}
	f.c.tick(context.Background()) // verified reads, nothing due yet
	e := &lastCallRefreshExecutor{mockOAuthErrorExecutor: mockOAuthErrorExecutor{id: "claude"}}
	e.onRefresh = func(a *Auth) {
		f.client.mu.Lock()
		f.client.failStatus[a.ID] = false
		f.client.mu.Unlock()
	}
	f.m.RegisterExecutor(e)
	a, _ := f.m.GetByID("a")
	a.Unavailable, a.Status, a.LastError = true, StatusError, &Error{HTTPStatus: 401, Code: "unauthorized", Message: "rejected"}
	if _, err := f.m.Update(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	if a, _ = f.m.GetByID("a"); !hasUnauthorizedAuthFailure(a) || !a.HasValidAccessToken(f.now.Add(time.Hour)) {
		t.Fatal("fixture: a must look valid but be marked unauthorized")
	}
	f.client.failStatus["a"] = true
	f.now = ends.Add(-8 * time.Minute)
	f.client.results = []string{"reset", "reset", "reset"}
	f.c.tick(context.Background())
	if e.refreshCalls.Load() == 0 {
		t.Fatal("a's rejected token was never renewed")
	}
	if len(f.client.claims) != 3 || !strings.HasPrefix(f.client.claims[0], "a/") {
		t.Fatalf("claims = %v, want a, b and c", f.client.claims)
	}
}

// TestClaudeResetExpiryClaimPendingIntoTheLastCallIsResent: an expiry claim
// with a lost outcome that is still open when the last call opens is resent,
// with its request id and on last-call terms, once the decision names the last
// call instead. An early expiry claim is made at least a day before the end, so
// the open claim is journaled directly.
func TestClaudeResetExpiryClaimPendingIntoTheLastCallIsResent(t *testing.T) {
	f := lastCallFixture(t)
	ends := f.now.Add(claudereset.LastCall + 2*time.Minute)
	for _, id := range []string{"a", "b", "c"} {
		obs := f.client.statuses[id]
		obs.Weekly.Used = 60
		obs.Grants[0].EndsAt = f.now.Add(3 * time.Hour)
		if id == "a" {
			obs.Weekly.Used = 100
			obs.Grants[0].EndsAt = ends
		}
		f.client.statuses[id] = obs
	}
	open := openClaim(t, f, claudereset.TriggerExpiry, f.now)
	f.client.claims = []string{"a/" + open.GrantID + "/" + open.RequestID}
	// Held meanwhile: the last call sends regardless of routing.
	f.held["a"] = true
	f.now = ends.Add(-claudereset.LastCall + time.Minute)
	f.client.results = []string{"reset"}
	f.c.tick(context.Background())
	if len(f.client.claims) != 2 || f.client.claims[1] != f.client.claims[0] {
		t.Fatalf("claims = %v, want the pending claim resent with its request id", f.client.claims)
	}
	if op := f.op(t, "a"); op.State != claudereset.OpDone {
		t.Fatalf("op = %+v", op)
	}
}

// TestClaudeResetBusyRedemptionLockIsWaitedFor: Codex redemption briefly
// holds the shared lock; the last call waits for it rather than losing the
// tick.
func TestClaudeResetBusyRedemptionLockIsWaitedFor(t *testing.T) {
	f := lastCallFixture(t)
	retry := claudeResetLockRetry
	claudeResetLockRetry = time.Millisecond
	t.Cleanup(func() { claudeResetLockRetry = retry })
	lock := f.c.opts.Lock
	busy := 3
	f.c.opts.Lock = func() (func(), error) {
		if busy > 0 {
			busy--
			return nil, errors.New("another proxy owns account redemption")
		}
		return lock()
	}
	f.client.results = []string{"reset", "reset", "reset"}
	f.c.tick(context.Background())
	if len(f.client.claims) != 3 {
		t.Fatalf("claims = %v, want all three after the lock frees", f.client.claims)
	}
}

// Regressions found by an end-to-end review of the last-call fixes.

func TestClaudeResetLastCallRenewsRejectedTokenAfterRestart(t *testing.T) {
	f := lastCallFixture(t)
	f.clearRefusals()
	// Simulate restart at last call. No cached inventory; token is revoked early but expiry far ahead.
	e := &lastCallRefreshExecutor{mockOAuthErrorExecutor: mockOAuthErrorExecutor{id: "claude"}}
	e.onRefresh = func(a *Auth) { f.client.failStatus[a.ID] = false }
	f.m.RegisterExecutor(e)
	a, _ := f.m.GetByID("a")
	a.Metadata["expired"] = f.now.Add(24 * time.Hour).Format(time.RFC3339)
	a.Unavailable, a.Status, a.LastError = true, StatusError, &Error{HTTPStatus: 401, Code: "unauthorized", Message: "rejected"}
	if _, err := f.m.Update(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	f.client.failStatus["a"] = true
	f.client.results = []string{"reset", "reset", "reset"}
	for i := 0; i < 7; i++ {
		f.c.tick(context.Background())
		f.now = f.now.Add(time.Minute)
	}
	if e.refreshCalls.Load() == 0 {
		t.Fatal("never refreshed revoked unexpired token after restart with no inventory")
	}
	if len(f.client.claims) != 3 {
		t.Fatalf("lost grant: claims %v", f.client.claims)
	}
}

func TestClaudeResetLastCallIgnoresOtherGrantsPendingClaim(t *testing.T) {
	f := lastCallFixture(t)
	// A distinct Fable grant is unresolved. Its inventory entry has vanished
	// without verified usage recovery; safe retry of the full reset is independent.
	if !f.c.ensureJournal() {
		t.Fatal("journal")
	}
	account, org := claudeResetIdentity(func() *Auth { a, _ := f.m.GetByID("c"); return a }())
	op := claudereset.Operation{ID: "other-op", RequestID: "other-request", CredentialID: "c", AccountUUID: account, OrganizationUUID: org, GrantID: "launch-2610-fable", Class: claudereset.ClassFable, ClearsFable: true, Trigger: claudereset.TriggerFableNeed, ResetsLeftBefore: 1, State: claudereset.OpPending, CreatedAt: f.now.Add(-20 * time.Minute), UpdatedAt: f.now.Add(-20 * time.Minute), FableBefore: &claudereset.WindowBaseline{Used: 100, ResetAt: f.now.Add(24 * time.Hour)}}
	obs := f.client.statuses["c"]
	obs.Fable.Used = 100
	f.client.statuses["c"] = obs
	if err := f.c.saveOp(op); err != nil {
		t.Fatal(err)
	}
	f.client.results = []string{"reset", "reset", "reset"}
	for i := 0; i < 7; i++ {
		f.c.tick(context.Background())
		f.now = f.now.Add(time.Minute)
	}
	if len(f.client.claims) != 3 {
		t.Fatalf("full reset blocked by unrelated pending Fable grant: claims %v", f.client.claims)
	}
}

// Regressions found by the Claude-focused reviews of the last-call fixes.

func TestClaudeResetLastCallSeesProviderRecoverBeforeCutoff(t *testing.T) {
	f := lastCallFixture(t)
	for _, id := range []string{"a", "b", "c"} {
		obs := f.client.statuses[id]
		obs.Weekly.Used = 60
		obs.Grants[0].EndsAt = f.now.Add(6 * time.Minute)
		if id != "a" {
			obs.Grants[0].ResetsLeft = 0
		}
		f.client.statuses[id] = obs
	}
	f.client.results = []string{"not_eligible"}
	f.c.tick(context.Background())
	if len(f.client.claims) != 1 {
		t.Fatalf("want initial refusal; claims=%v", f.client.claims)
	}
	f.now = f.now.Add(time.Minute)
	obs := f.client.statuses["a"]
	obs.Grants = append([]claudereset.Grant(nil), obs.Grants...)
	obs.Grants[0].UsableNow = false
	f.client.statuses["a"] = obs
	f.c.tick(context.Background())
	obs.Grants = append([]claudereset.Grant(nil), obs.Grants...)
	obs.Grants[0].UsableNow = true
	f.client.statuses["a"] = obs
	f.client.results = []string{"reset"}
	for range 2 {
		f.now = f.now.Add(time.Minute)
		f.c.tick(context.Background())
	}
	if len(f.client.claims) != 2 {
		t.Fatalf("provider was accepting for two last-call ticks; got %d claims", len(f.client.claims))
	}
}

func TestClaudeResetSpentGrantIsNotClaimedAgainOnStaleInventory(t *testing.T) {
	f := lastCallFixture(t)
	ends := f.now.Add(claudereset.LastCall + 2*time.Minute)
	for _, id := range []string{"a", "b", "c"} {
		obs := f.client.statuses[id]
		obs.Weekly.Used = 60
		obs.Grants[0].EndsAt = f.now.Add(3 * time.Hour)
		if id == "a" {
			obs.Weekly.Used = 100
			obs.Grants[0].EndsAt = ends
		}
		f.client.statuses[id] = obs
	}
	// An early claim whose outcome was lost; it is made a day or more before
	// the end, so it is journaled directly.
	open := openClaim(t, f, claudereset.TriggerExpiry, f.now)
	f.client.claims = []string{"a/" + open.GrantID + "/" + open.RequestID}
	f.now = ends.Add(-claudereset.LastCall + time.Minute)
	f.held["a"] = true
	// The provider acknowledged the original claim with already_used while the
	// inventory still shows the pre-claim count and usage (asynchronous propagation).
	f.client.results = []string{"already_used"}
	f.c.tick(context.Background())
	if len(f.client.claims) != 2 || f.client.claims[1] != f.client.claims[0] {
		t.Fatalf("want one idempotent resend only; got %v", f.client.claims)
	}
}

func TestClaudeResetNearlyUsedAccountIsReadOftenForImmediateSpend(t *testing.T) {
	f := lastCallFixture(t)
	for _, id := range []string{"a", "b", "c"} {
		obs := f.client.statuses[id]
		obs.Weekly.Used = 60
		// a renews in 48h: its grant ending 4h before is spent once a is used up.
		obs.Grants[0].EndsAt = f.now.Add(44 * time.Hour)
		if id == "a" {
			// Nearly used, below the 95% at which it counts as used up.
			obs.Weekly.Used = 90
		}
		f.client.statuses[id] = obs
	}
	f.c.tick(context.Background())
	obs := f.client.statuses["a"]
	obs.Weekly.Used = 100
	f.client.statuses["a"] = obs
	f.client.results = []string{"reset"}
	// Provider exhausts a five minutes later; no passive update arrives.
	for range 15 {
		f.now = f.now.Add(time.Minute)
		f.c.tick(context.Background())
	}
	if len(f.client.claims) != 1 {
		t.Fatalf("fully exhausted grant remained unspent after fifteen ticks; status reads=%v", f.client.statusReads)
	}
}

// a fully used account whose grant ends days before its
// renewal is claimed on the first tick, on a verified read.
func TestClaudeResetImmediateSpendDaysAhead(t *testing.T) {
	f := newClaudeResetFixture(t)
	f.clearRefusals()
	obs := f.client.statuses["a"] // 100%, renews in 48h
	obs.Grants[0].EndsAt = f.now.Add(40 * time.Hour)
	f.client.statuses["a"] = obs
	f.client.results = []string{"reset"}
	f.c.tick(context.Background())
	if len(f.client.claims) != 1 || !strings.HasPrefix(f.client.claims[0], "a/") {
		t.Fatalf("claims = %v, want a's immediate expiry claim", f.client.claims)
	}
	if op := f.op(t, "a"); op.Trigger != claudereset.TriggerExpiry || op.State != claudereset.OpDone {
		t.Fatalf("op = %+v", op)
	}
	// Nothing more: a's usage is restored, b's and c's grants outlive renewal.
	f.now = f.now.Add(15 * time.Minute)
	f.c.tick(context.Background())
	if len(f.client.claims) != 1 {
		t.Fatalf("claims = %v, want one", f.client.claims)
	}
}

// a passive header says 100% while the verified read says
// 60%: an early verified read is taken, and only it decides.
func TestClaudeResetPassiveFullUsePacesAVerifiedRead(t *testing.T) {
	for _, providerFull := range []bool{false, true} {
		f := newClaudeResetFixture(t)
		f.clearRefusals()
		obs := f.client.statuses["a"]
		obs.Weekly.Used = 60
		obs.Grants[0].EndsAt = f.now.Add(40 * time.Hour)
		f.client.statuses["a"] = obs
		f.c.tick(context.Background())
		if len(f.client.claims) != 0 {
			t.Fatalf("claims = %v at 60%%", f.client.claims)
		}
		if providerFull {
			obs.Weekly.Used = 100
			f.client.statuses["a"] = obs
		}
		f.now = f.now.Add(6 * time.Minute)
		a, _ := f.m.GetByID("a")
		a.Quota.ObservedAt = f.now
		a.Quota.Signals = map[string]string{"Anthropic-Ratelimit-Unified-7d-Utilization": "1", "Anthropic-Ratelimit-Unified-7d-Status": "rejected",
			"Anthropic-Ratelimit-Unified-7d_oi-Utilization": "0"}
		if _, err := f.m.Update(context.Background(), a); err != nil {
			t.Fatal(err)
		}
		reads := f.client.statusReads["a"]
		f.client.results = []string{"reset"}
		f.c.tick(context.Background())
		t.Logf("providerFull=%v: reads %d->%d claims %v", providerFull, reads, f.client.statusReads["a"], f.client.claims)
		if providerFull != (len(f.client.claims) == 1) {
			t.Fatalf("providerFull=%v claims=%v", providerFull, f.client.claims)
		}
	}
}

// a pending need claim whose grant reaches its last call is
// resent with its request id even though the routing pool changed (c held),
// and is not double-sent in that tick when its outcome is lost again.
func TestClaudeResetNeedClaimPendingIntoLastCallResendsOnce(t *testing.T) {
	f := newClaudeResetFixture(t)
	f.client.results = []string{""}
	f.c.tick(context.Background())
	if op := f.op(t, "b"); op.State != claudereset.OpPending || op.Trigger != claudereset.TriggerWeeklyNeed {
		t.Fatalf("op = %+v, want a pending need claim on b", op)
	}
	f.clearRefusals()
	f.hold("c", true)
	f.hold("b", true)
	f.now = f.now.Add(2 * time.Minute)
	obs := f.client.statuses["b"]
	obs.Grants[0].EndsAt = f.now.Add(claudereset.LastCall - time.Minute)
	f.client.statuses["b"] = obs
	// The fixture moves the grant's end instead of the clock. A grant's end
	// never changes, so the journaled claim moves with it: it stays a claim on
	// this grant, not on a later one that carries the same id.
	pending := f.op(t, "b")
	pending.GrantEndsAt = obs.Grants[0].EndsAt
	if err := f.c.saveOp(pending); err != nil {
		t.Fatal(err)
	}
	f.client.results = []string{""}
	f.c.tick(context.Background())
	if len(f.client.claims) != 2 || f.client.claims[1] != f.client.claims[0] {
		t.Fatalf("claims = %v, want the need claim resent once with its id", f.client.claims)
	}
	f.now = f.now.Add(2 * time.Minute)
	f.client.results = []string{"reset"}
	f.c.tick(context.Background())
	if len(f.client.claims) != 3 || f.client.claims[2] != f.client.claims[0] {
		t.Fatalf("claims = %v", f.client.claims)
	}
	if op := f.op(t, "b"); op.State != claudereset.OpDone || op.Trigger != claudereset.TriggerWeeklyNeed {
		t.Fatalf("op = %+v", op)
	}
}

// After a restart, a failing usage endpoint alone does not renew a valid
// token: only a failure that points at the token does.
func TestClaudeResetNeverReadAccountKeepsTokenOnPlainReadFailure(t *testing.T) {
	f := lastCallFixture(t)
	e := &lastCallRefreshExecutor{mockOAuthErrorExecutor: mockOAuthErrorExecutor{id: "claude"}}
	f.m.RegisterExecutor(e)
	a, _ := f.m.GetByID("a")
	a.Metadata["expired"] = f.now.Add(24 * time.Hour).Format(time.RFC3339)
	if _, err := f.m.Update(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	f.client.failStatus["a"] = true
	for i := 0; i < 7; i++ {
		f.c.tick(context.Background())
		f.now = f.now.Add(time.Minute)
	}
	if n := e.refreshCalls.Load(); n != 0 {
		t.Fatalf("renewed a valid token %d times on plain read failures", n)
	}
}

// Regressions found by the final review.

func TestClaudeResetLastCallRereadsAfterATransientFailure(t *testing.T) {
	f := lastCallFixture(t)
	for _, id := range []string{"a", "b", "c"} {
		o := f.client.statuses[id]
		o.Weekly.Used = 60
		o.Grants[0].EndsAt = f.now.Add(6 * time.Minute)
		if id == "a" {
			o.Grants[0].UsableNow = false
		} else {
			o.Grants[0].ResetsLeft = 0
		}
		f.client.statuses[id] = o
	}
	f.c.tick(context.Background())
	f.now = f.now.Add(time.Minute)
	f.client.failStatus["a"] = true
	f.c.tick(context.Background())
	f.client.failStatus["a"] = false
	o := f.client.statuses["a"]
	o.Grants = append([]claudereset.Grant(nil), o.Grants...)
	o.Grants[0].UsableNow = true
	f.client.statuses["a"] = o
	f.client.results = []string{"reset"}
	for range 2 {
		f.now = f.now.Add(time.Minute)
		f.c.tick(context.Background())
	}
	if len(f.client.claims) != 1 {
		t.Fatalf("last-call grant remained unspent despite provider recovery before cutoff: reads=%v claims=%v", f.client.statusReads, f.client.claims)
	}
}

type usage401StatusClient struct {
	*fakeClaudeResetClient
	rejected bool
}

func (c *usage401StatusClient) Status(ctx context.Context, a *Auth, token string) (claudereset.Observation, http.Header, error) {
	if c.rejected && a.ID == "a" {
		return claudereset.Observation{}, nil, fmt.Errorf("%w: fetch Claude OAuth usage failed with status 401", ErrClaudeResetTokenRejected)
	}
	return c.fakeClaudeResetClient.Status(ctx, a, token)
}
func TestClaudeResetNeverReadUsage401RenewsToken(t *testing.T) {
	f := lastCallFixture(t)
	a, _ := f.m.GetByID("a")
	a.Metadata["expired"] = f.now.Add(24 * time.Hour).Format(time.RFC3339)
	if _, err := f.m.Update(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	c := &usage401StatusClient{fakeClaudeResetClient: f.client, rejected: true}
	f.c.client = c
	e := &lastCallRefreshExecutor{mockOAuthErrorExecutor: mockOAuthErrorExecutor{id: "claude"}}
	e.onRefresh = func(a *Auth) {
		if a.ID == "a" {
			c.rejected = false
		}
	}
	f.m.RegisterExecutor(e)
	f.client.results = []string{"reset", "reset", "reset"}
	for range 6 {
		f.c.tick(context.Background())
		f.now = f.now.Add(time.Minute)
	}
	if c.rejected {
		t.Fatalf("never renewed the token rejected by the usage endpoint, claims=%v", f.client.claims)
	}
}

// manualFixture has grants ending in three days on partly used accounts:
// no decision rule would spend them now.
func manualFixture(t *testing.T) *claudeResetFixture {
	f := newClaudeResetFixture(t)
	f.clearRefusals()
	for _, id := range []string{"a", "b", "c"} {
		obs := f.client.statuses[id]
		obs.Weekly.Used = 60
		obs.Grants[0].EndsAt = f.now.Add(3 * 24 * time.Hour)
		f.client.statuses[id] = obs
	}
	f.m.claudeResetMu.Lock()
	f.m.claudeResets = f.c
	f.m.claudeResetMu.Unlock()
	return f
}

// An operator's claim spends the grant at once, whatever the decision rules
// and the account's local state say.
func TestClaudeResetManualClaimSpendsAtOnce(t *testing.T) {
	f := manualFixture(t)
	f.hold("a", true)
	f.c.tick(context.Background())
	if len(f.client.claims) != 0 {
		t.Fatalf("automatic claims %v; the fixture must not spend on its own", f.client.claims)
	}
	f.client.results = []string{"reset"}
	op, err := f.m.ClaimClaudeResetNow(context.Background(), "a", "full-reset-2611", seen(t, f, "a", "full-reset-2611"))
	if err != nil || op.State != claudereset.OpDone || op.Trigger != claudereset.TriggerManual || op.Result != "reset" {
		t.Fatalf("op = %+v, err = %v", op, err)
	}
	if len(f.client.claims) != 1 || !strings.HasPrefix(f.client.claims[0], "a/full-reset-2611/") {
		t.Fatalf("claims = %v", f.client.claims)
	}
}

// A grant the provider does not accept, or one already spent, is refused
// without a claim.
func TestClaudeResetManualClaimRefusesUnusableGrant(t *testing.T) {
	f := manualFixture(t)
	obs := f.client.statuses["a"]
	obs.Grants[0].ResetsLeft = 0
	f.client.statuses["a"] = obs
	if _, err := f.m.ClaimClaudeResetNow(context.Background(), "a", "full-reset-2611", seen(t, f, "a", "full-reset-2611")); !errors.Is(err, ErrClaudeResetNotUsable) {
		t.Fatalf("err = %v, want ErrClaudeResetNotUsable", err)
	}
	if _, err := f.m.ClaimClaudeResetNow(context.Background(), "a", "no-such-grant", seen(t, f, "a", "no-such-grant")); !errors.Is(err, ErrClaudeResetNotUsable) {
		t.Fatalf("err = %v, want ErrClaudeResetNotUsable for an unknown grant", err)
	}
	if len(f.client.claims) != 0 {
		t.Fatalf("claims = %v", f.client.claims)
	}
}

// A closed gate (not the writer, read-only, resets off) refuses the claim.
func TestClaudeResetManualClaimNeedsTheGate(t *testing.T) {
	f := manualFixture(t)
	f.allow = false
	if _, err := f.m.ClaimClaudeResetNow(context.Background(), "a", "full-reset-2611", seen(t, f, "a", "full-reset-2611")); !errors.Is(err, ErrClaudeResetGateClosed) {
		t.Fatalf("err = %v, want ErrClaudeResetGateClosed", err)
	}
	if len(f.client.claims) != 0 {
		t.Fatalf("claims = %v", f.client.claims)
	}
}

// A claim whose answer was lost is resent with its request id, by a second
// click and by the controller's own ticks; it never starts another claim.
func TestClaudeResetManualClaimResendsItsOpenClaim(t *testing.T) {
	f := manualFixture(t)
	f.client.results = []string{""}
	op, err := f.m.ClaimClaudeResetNow(context.Background(), "a", "full-reset-2611", seen(t, f, "a", "full-reset-2611"))
	if err != nil || op.State != claudereset.OpPending {
		t.Fatalf("op = %+v, err = %v, want a pending claim", op, err)
	}
	f.now = f.now.Add(time.Minute)
	f.client.results = []string{""}
	if _, err = f.m.ClaimClaudeResetNow(context.Background(), "a", "full-reset-2611", seen(t, f, "a", "full-reset-2611")); err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(time.Minute)
	f.client.results = []string{"reset"}
	f.c.tick(context.Background())
	if len(f.client.claims) != 3 || f.client.claims[1] != f.client.claims[0] || f.client.claims[2] != f.client.claims[0] {
		t.Fatalf("claims = %v, want one request id sent three times", f.client.claims)
	}
	if got := f.op(t, "a"); got.State != claudereset.OpDone || got.Trigger != claudereset.TriggerManual {
		t.Fatalf("op = %+v", got)
	}
}

// A click resends an open automatic claim on the grant on the operator's
// terms, even in the minutes before the grant ends where the automatic rules
// hold a resend back.
func TestClaudeResetManualClaimResendsAnAutomaticClaimNearTheEnd(t *testing.T) {
	f := manualFixture(t)
	obs := f.client.statuses["a"]
	obs.Grants[0].EndsAt = f.now.Add(time.Minute)
	f.client.statuses["a"] = obs
	if !f.c.ensureJournal() {
		t.Fatal("journal")
	}
	a, _ := f.m.GetByID("a")
	account, org := claudeResetIdentity(a)
	open := claudereset.Operation{ID: "need-op", RequestID: "11111111-2222-3333-4444-555555555555", CredentialID: "a", AccountUUID: account, OrganizationUUID: org,
		GrantID: "full-reset-2611", Class: claudereset.ClassWeekly, ClearsWeekly: true, Trigger: claudereset.TriggerWeeklyNeed, ResetsLeftBefore: 1,
		State: claudereset.OpPending, CreatedAt: f.now.Add(-time.Minute), UpdatedAt: f.now.Add(-time.Minute), Attempts: 1,
		WeeklyBefore: &claudereset.WindowBaseline{Used: 60, ResetAt: obs.Weekly.ResetAt}}
	if err := f.c.saveOp(open); err != nil {
		t.Fatal(err)
	}
	f.client.results = []string{"reset"}
	op, err := f.m.ClaimClaudeResetNow(context.Background(), "a", "full-reset-2611", seen(t, f, "a", "full-reset-2611"))
	if err != nil || op.ID != "need-op" || op.State != claudereset.OpDone {
		t.Fatalf("op = %+v, err = %v", op, err)
	}
	if len(f.client.claims) != 1 || !strings.HasSuffix(f.client.claims[0], "/"+open.RequestID) {
		t.Fatalf("claims = %v, want the open claim resent with its request id", f.client.claims)
	}
}

// A claim the account's reservation kept from the journal was never sent and
// is reported as busy, not as pending.
func TestClaudeResetManualClaimReportsANotSentClaimAsBusy(t *testing.T) {
	f := manualFixture(t)
	release, err := f.m.AcquirePolicyReset(context.Background(), "a")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if _, err = f.m.ClaimClaudeResetNow(context.Background(), "a", "full-reset-2611", seen(t, f, "a", "full-reset-2611")); !errors.Is(err, ErrClaudeResetBusy) {
		t.Fatalf("err = %v, want ErrClaudeResetBusy", err)
	}
	if len(f.client.claims) != 0 || len(f.c.operations()) != 0 {
		t.Fatalf("claims %v, operations %v", f.client.claims, f.c.operations())
	}
}

// openClaim journals a pending claim on a's grant, as the automatic path
// would, made at createdAt.
func openClaim(t *testing.T, f *claudeResetFixture, trigger string, createdAt time.Time) claudereset.Operation {
	t.Helper()
	if !f.c.ensureJournal() {
		t.Fatal("journal")
	}
	a, _ := f.m.GetByID("a")
	account, org := claudeResetIdentity(a)
	obs := f.client.statuses["a"]
	op := claudereset.Operation{ID: "open-" + trigger, RequestID: uuid.NewString(), CredentialID: "a", AccountUUID: account, OrganizationUUID: org,
		GrantID: "full-reset-2611", Class: claudereset.ClassWeekly, ClearsWeekly: true, Trigger: trigger, ResetsLeftBefore: obs.Grants[0].ResetsLeft,
		State: claudereset.OpPending, CreatedAt: createdAt, UpdatedAt: createdAt, Attempts: 1,
		WeeklyBefore: &claudereset.WindowBaseline{Used: obs.Weekly.Used, ResetAt: obs.Weekly.ResetAt}}
	if err := f.c.saveOp(op); err != nil {
		t.Fatal(err)
	}
	return op
}

// A click's open claim that provably did not spend the grant and can no longer
// be resent is settled, and one new claim starts under a new request id.
func TestClaudeResetManualStaleClaimIsSettledAndReplaced(t *testing.T) {
	f := manualFixture(t)
	stale := openClaim(t, f, claudereset.TriggerManual, f.now.Add(-2*claudereset.ClaimRetryWindow))
	f.client.results = []string{"reset"}
	op, err := f.m.ClaimClaudeResetNow(context.Background(), "a", "full-reset-2611", seen(t, f, "a", "full-reset-2611"))
	if err != nil || op.ID == stale.ID || op.State != claudereset.OpDone || op.RequestID == stale.RequestID {
		t.Fatalf("op = %+v, err = %v", op, err)
	}
	if old := f.c.operation(stale.ID, claudereset.Operation{}); old.State != claudereset.OpFailed || old.Result != claudereset.ResultNotConsumed {
		t.Fatalf("stale claim = %+v, want failed/not consumed", old)
	}
	if len(f.client.claims) != 1 || strings.HasSuffix(f.client.claims[0], "/"+stale.RequestID) {
		t.Fatalf("claims = %v, want one under the new request id", f.client.claims)
	}
}

// seen is what the dashboard shows for account id's grant right now: the
// account's identity fingerprint and the grant's resets left.
func seen(t *testing.T, f *claudeResetFixture, id, grantID string) ClaimExpectation {
	t.Helper()
	a, ok := f.m.GetByID(id)
	if !ok {
		t.Fatalf("no account %s", id)
	}
	want := ClaimExpectation{Identity: ClaudeResetFingerprint(claudeResetIdentity(a))}
	for _, g := range f.client.statuses[id].Grants {
		if g.ID == grantID {
			want.ResetsLeft, want.EndsAt = g.ResetsLeft, g.EndsAt
		}
	}
	return want
}

// A click spends one reset from the state it saw: retried after a lost
// answer, however late, it gets that claim back and never spends a second
// reset. A click on the new state spends the next one, as asked.
func TestClaudeResetManualClickSpendsOneResetFromWhatItSaw(t *testing.T) {
	f := manualFixture(t)
	obs := f.client.statuses["a"]
	obs.Grants[0].ResetsTotal, obs.Grants[0].ResetsLeft = 2, 2
	f.client.statuses["a"] = obs
	click := seen(t, f, "a", "full-reset-2611")
	f.client.results = []string{"reset"}
	first, err := f.m.ClaimClaudeResetNow(context.Background(), "a", "full-reset-2611", click)
	if err != nil || first.State != claudereset.OpDone {
		t.Fatalf("first = %+v, err = %v", first, err)
	}
	obs = f.client.statuses["a"]
	obs.Grants[0].ResetsLeft = 1
	f.client.statuses["a"] = obs
	f.now = f.now.Add(2 * time.Hour)
	f.client.results = []string{"reset"}
	again, err := f.m.ClaimClaudeResetNow(context.Background(), "a", "full-reset-2611", click)
	if err != nil || again.ID != first.ID || len(f.client.claims) != 1 {
		t.Fatalf("again = %+v, err = %v, claims = %v; want the first claim and no second spend", again, err, f.client.claims)
	}
	next, err := f.m.ClaimClaudeResetNow(context.Background(), "a", "full-reset-2611", seen(t, f, "a", "full-reset-2611"))
	if err != nil || next.ID == first.ID || next.State != claudereset.OpDone || len(f.client.claims) != 2 {
		t.Fatalf("next = %+v, err = %v, claims = %v; want the second reset spent on the new state", next, err, f.client.claims)
	}
}

// An automatic claim made from the state a click saw answers the click; a
// click that sees the state after it spends the remaining reset, even right
// before the grant ends.
func TestClaudeResetManualClickAndTheAutomaticClaim(t *testing.T) {
	f := manualFixture(t)
	obs := f.client.statuses["a"]
	obs.Grants[0].ResetsTotal, obs.Grants[0].ResetsLeft = 2, 2
	obs.Grants[0].EndsAt = f.now.Add(time.Minute)
	f.client.statuses["a"] = obs
	stale := seen(t, f, "a", "full-reset-2611")
	auto := openClaim(t, f, claudereset.TriggerLastCall, f.now.Add(-3*time.Minute))
	auto.State, auto.Result, auto.UpdatedAt, auto.ConfirmedAt = claudereset.OpDone, "reset", f.now.Add(-2*time.Minute), f.now.Add(-2*time.Minute)
	if err := f.c.saveOp(auto); err != nil {
		t.Fatal(err)
	}
	obs = f.client.statuses["a"]
	obs.Grants[0].ResetsLeft = 1
	f.client.statuses["a"] = obs
	f.client.results = []string{"reset"}
	if op, err := f.m.ClaimClaudeResetNow(context.Background(), "a", "full-reset-2611", stale); err != nil || op.ID != auto.ID || len(f.client.claims) != 0 {
		t.Fatalf("stale click: op = %+v, err = %v, claims = %v", op, err, f.client.claims)
	}
	op, err := f.m.ClaimClaudeResetNow(context.Background(), "a", "full-reset-2611", seen(t, f, "a", "full-reset-2611"))
	if err != nil || op.ID == auto.ID || op.State != claudereset.OpDone || len(f.client.claims) != 1 {
		t.Fatalf("fresh click: op = %+v, err = %v, claims = %v; want the remaining reset spent", op, err, f.client.claims)
	}
}

// A click is refused when the account behind the credential changed, or
// when the grant changed with no claim from the state the click saw.
func TestClaudeResetManualClickRefusesAChangedAccountOrGrant(t *testing.T) {
	f := manualFixture(t)
	want := seen(t, f, "a", "full-reset-2611")
	other := want
	other.Identity = ClaudeResetFingerprint("someone-else", "other-org")
	if _, err := f.m.ClaimClaudeResetNow(context.Background(), "a", "full-reset-2611", other); !errors.Is(err, ErrClaudeResetAccountChanged) {
		t.Fatalf("err = %v, want ErrClaudeResetAccountChanged", err)
	}
	stale := want
	stale.ResetsLeft = want.ResetsLeft + 1
	if _, err := f.m.ClaimClaudeResetNow(context.Background(), "a", "full-reset-2611", stale); !errors.Is(err, ErrClaudeResetChanged) {
		t.Fatalf("err = %v, want ErrClaudeResetChanged", err)
	}
	if len(f.client.claims) != 0 {
		t.Fatalf("claims = %v", f.client.claims)
	}
}

// A click that takes over an open automatic claim marks it as the
// operator's: when the answer is lost, the controller keeps resending it in
// the last two minutes, where an automatic claim would stop.
func TestClaudeResetManualTakeoverOutlivesTheCutoff(t *testing.T) {
	f := manualFixture(t)
	obs := f.client.statuses["a"]
	obs.Grants[0].EndsAt = f.now.Add(4 * time.Minute)
	f.client.statuses["a"] = obs
	open := openClaim(t, f, claudereset.TriggerLastCall, f.now.Add(-time.Minute))
	f.client.results = []string{""}
	if op, err := f.m.ClaimClaudeResetNow(context.Background(), "a", "full-reset-2611", seen(t, f, "a", "full-reset-2611")); err != nil || op.ID != open.ID || !op.OperatorRequested {
		t.Fatalf("op = %+v, err = %v", op, err)
	}
	f.now = f.now.Add(150 * time.Second) // inside the 2-minute cutoff
	f.client.results = []string{"reset"}
	f.c.tick(context.Background())
	if len(f.client.claims) != 2 || f.client.claims[1] != f.client.claims[0] {
		t.Fatalf("claims = %v, want the taken-over claim resent inside the cutoff", f.client.claims)
	}
}

// Found by review, with a lock that behaves like the production flock.

// realTryLock makes the fixture's redemption lock behave like the
// production flock: non-blocking, exclusive across goroutines.
func realTryLock(t *testing.T, f *claudeResetFixture) {
	var mu sync.Mutex
	f.c.opts.Lock = func() (func(), error) {
		if !mu.TryLock() {
			return nil, errors.New("busy")
		}
		return mu.Unlock, nil
	}
	oldRetry, oldAttempts := claudeResetLockRetry, claudeResetLockAttempts
	claudeResetLockRetry, claudeResetLockAttempts = 5*time.Millisecond, 2000
	t.Cleanup(func() { claudeResetLockRetry, claudeResetLockAttempts = oldRetry, oldAttempts })
}

type clickResult struct {
	op  claudereset.Operation
	err error
}

// Two concurrent clicks on a grant holding several resets spend one.
func TestClaudeResetManualConcurrentClicksSpendOnce(t *testing.T) {
	f := manualFixture(t)
	realTryLock(t, f)
	obs := f.client.statuses["a"]
	obs.Grants[0].ResetsTotal, obs.Grants[0].ResetsLeft = 3, 3
	f.client.statuses["a"] = obs
	entered := make(chan struct{}, 4)
	release := make(chan struct{})
	f.client.onClaim = func(string, string) { entered <- struct{}{}; <-release }
	f.client.results = []string{"reset", "reset", "reset"}
	want := seen(t, f, "a", "full-reset-2611")
	res := make([]clickResult, 2)
	var wg sync.WaitGroup
	for i := range res {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			op, err := f.m.ClaimClaudeResetNow(context.Background(), "a", "full-reset-2611", want)
			res[i] = clickResult{op, err}
		}(i)
	}
	<-entered
	time.Sleep(100 * time.Millisecond)
	close(release)
	wg.Wait()
	if len(f.client.claims) != 1 {
		t.Fatalf("claims = %v, results = %+v; want exactly one", f.client.claims, res)
	}
	for _, r := range res {
		if r.err != nil {
			t.Fatalf("results = %+v", res)
		}
		if r.op.ID != res[0].op.ID {
			t.Fatalf("both clicks should report the same claim: %+v", res)
		}
	}
}

// A click racing the automatic last call: whichever runs first, the grant
// is claimed once under one request id.
func TestClaudeResetManualClickRacingTheLastCall(t *testing.T) {
	for _, clickFirst := range []bool{true, false} {
		f := manualFixture(t)
		realTryLock(t, f)
		obs := f.client.statuses["a"]
		obs.Grants[0].EndsAt = f.now.Add(10 * time.Minute)
		f.client.statuses["a"] = obs
		entered := make(chan struct{}, 4)
		release := make(chan struct{})
		f.client.onClaim = func(string, string) { entered <- struct{}{}; <-release }
		f.client.results = []string{"reset", "reset"}
		want := seen(t, f, "a", "full-reset-2611")
		var wg sync.WaitGroup
		var click clickResult
		runClick := func() {
			defer wg.Done()
			op, err := f.m.ClaimClaudeResetNow(context.Background(), "a", "full-reset-2611", want)
			click = clickResult{op, err}
		}
		runTick := func() { defer wg.Done(); f.c.tick(context.Background()) }
		wg.Add(2)
		if clickFirst {
			go runClick()
		} else {
			go runTick()
		}
		<-entered
		if clickFirst {
			go runTick()
		} else {
			go runClick()
		}
		time.Sleep(150 * time.Millisecond)
		close(release)
		wg.Wait()
		if len(f.client.claims) != 1 {
			t.Fatalf("clickFirst=%v claims = %v click = %+v", clickFirst, f.client.claims, click)
		}
		if click.err != nil || click.op.State != claudereset.OpDone {
			t.Fatalf("clickFirst=%v click = %+v", clickFirst, click)
		}
	}
}

// A claim from the state the click saw that ended without proof either way
// (it may have spent the grant) answers the click; no claim is sent.
func TestClaudeResetManualUnresolvedClaimAnswersTheClick(t *testing.T) {
	for _, result := range []string{claudereset.ResultUnresolved, claudereset.ResultIdentityChanged, claudereset.ResultAccountGone} {
		f := manualFixture(t)
		op := openClaim(t, f, claudereset.TriggerExpiry, f.now.Add(-2*time.Hour))
		op.State, op.Result, op.UpdatedAt = claudereset.OpFailed, result, f.now.Add(-10*time.Minute)
		if err := f.c.saveOp(op); err != nil {
			t.Fatal(err)
		}
		f.client.results = []string{"reset"}
		got, err := f.m.ClaimClaudeResetNow(context.Background(), "a", "full-reset-2611", seen(t, f, "a", "full-reset-2611"))
		if err != nil || got.ID != op.ID || len(f.client.claims) != 0 {
			t.Fatalf("%s: got = %+v err = %v claims = %v", result, got, err, f.client.claims)
		}
	}
}

// A pending claim on the same account's grant made under another credential
// id blocks a new claim.
func TestClaudeResetManualPendingUnderAnotherCredentialBlocks(t *testing.T) {
	f := manualFixture(t)
	op := openClaim(t, f, claudereset.TriggerLastCall, f.now.Add(-time.Minute))
	op.ID, op.CredentialID = "other-cred-op", "old-credential"
	if err := f.c.saveOp(op); err != nil {
		t.Fatal(err)
	}
	// Remove the "a" copy openClaim saved, keep only the other-credential one.
	ops := f.c.operations()
	for _, o := range ops {
		if o.ID == "open-last_call" {
			o.State, o.Result = claudereset.OpFailed, claudereset.ResultNotSent
			_ = f.c.saveOp(o)
		}
	}
	f.client.results = []string{"reset"}
	_, err := f.m.ClaimClaudeResetNow(context.Background(), "a", "full-reset-2611", seen(t, f, "a", "full-reset-2611"))
	if !errors.Is(err, ErrClaudeResetOpen) || len(f.client.claims) != 0 {
		t.Fatalf("err = %v claims = %v", err, f.client.claims)
	}
}

// A refused first attempt (provider result) does not block a later click,
// and is not returned as the answer.
func TestClaudeResetManualRefusedClaimDoesNotBlockTheNextClick(t *testing.T) {
	f := manualFixture(t)
	f.client.results = []string{"ineligible"}
	op, err := f.m.ClaimClaudeResetNow(context.Background(), "a", "full-reset-2611", seen(t, f, "a", "full-reset-2611"))
	if err != nil || op.State != claudereset.OpFailed {
		t.Fatalf("op = %+v err = %v", op, err)
	}
	f.now = f.now.Add(time.Minute)
	f.client.results = []string{"reset"}
	again, err := f.m.ClaimClaudeResetNow(context.Background(), "a", "full-reset-2611", seen(t, f, "a", "full-reset-2611"))
	if err != nil || again.ID == op.ID || again.State != claudereset.OpDone {
		t.Fatalf("again = %+v err = %v", again, err)
	}
}

// Context cancelled after journaling (caller gone): claim stays pending and
// the next click resends it with the same request id.
func TestClaudeResetManualClaimSurvivesTheCallerLeaving(t *testing.T) {
	f := manualFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	f.client.onClaim = func(string, string) { cancel() }
	f.client.results = []string{""}
	op, err := f.m.ClaimClaudeResetNow(ctx, "a", "full-reset-2611", seen(t, f, "a", "full-reset-2611"))
	if err != nil || op.State != claudereset.OpPending {
		t.Fatalf("op = %+v err = %v", op, err)
	}
	f.client.onClaim = nil
	f.now = f.now.Add(time.Minute)
	f.client.results = []string{"reset"}
	again, err := f.m.ClaimClaudeResetNow(context.Background(), "a", "full-reset-2611", seen(t, f, "a", "full-reset-2611"))
	if err != nil || again.ID != op.ID || len(f.client.claims) != 2 || f.client.claims[0] != f.client.claims[1] {
		t.Fatalf("again = %+v err = %v claims = %v", again, err, f.client.claims)
	}
}

// An open claim made from another state is neither taken over nor reported
// as the click's answer, and no claim starts beside it; a stale replay still
// gets its own earlier claim back.
func TestClaudeResetManualClickLeavesAnotherStatesOpenClaimAlone(t *testing.T) {
	f := manualFixture(t)
	obs := f.client.statuses["a"]
	obs.Grants[0].ResetsTotal, obs.Grants[0].ResetsLeft = 2, 2
	f.client.statuses["a"] = obs
	replay := seen(t, f, "a", "full-reset-2611") // the operator's earlier view: 2 left
	f.client.results = []string{"reset"}
	first, err := f.m.ClaimClaudeResetNow(context.Background(), "a", "full-reset-2611", replay)
	if err != nil || first.State != claudereset.OpDone {
		t.Fatalf("first = %+v, err = %v", first, err)
	}
	obs = f.client.statuses["a"]
	obs.Grants[0].ResetsLeft = 1
	f.client.statuses["a"] = obs
	open := openClaim(t, f, claudereset.TriggerLastCall, f.now.Add(-time.Minute)) // from the state with 1 left
	f.now = f.now.Add(time.Minute)
	if op, err := f.m.ClaimClaudeResetNow(context.Background(), "a", "full-reset-2611", replay); err != nil || op.ID != first.ID {
		t.Fatalf("replay = %+v, err = %v; want its own claim", op, err)
	}
	// A click from a view with 0 left matches neither claim: refused while
	// the other is open.
	gone := seen(t, f, "a", "full-reset-2611")
	gone.ResetsLeft = 0
	if _, err := f.m.ClaimClaudeResetNow(context.Background(), "a", "full-reset-2611", gone); !errors.Is(err, ErrClaudeResetOpen) {
		t.Fatalf("err = %v, want ErrClaudeResetOpen", err)
	}
	if got := f.c.operation(open.ID, claudereset.Operation{}); got.OperatorRequested || got.State != claudereset.OpPending {
		t.Fatalf("open claim = %+v; another state's click must leave it alone", got)
	}
	if len(f.client.claims) != 1 {
		t.Fatalf("claims = %v", f.client.claims)
	}
}

// The status view names each account by the fingerprint of the identity its
// inventory was read with.
func TestClaudeResetStatusFingerprintsTheShownAccount(t *testing.T) {
	f := manualFixture(t)
	f.c.tick(context.Background())
	a, _ := f.m.GetByID("a")
	st := f.c.status()
	if got, want := st.Accounts["a"].Identity, ClaudeResetFingerprint(claudeResetIdentity(a)); got == "" || got != want {
		t.Fatalf("identity = %q, want %q", got, want)
	}
}

// A claim from the click's state under another credential of the same
// account answers the click: the account's resets are one set.
func TestClaudeResetManualClickMatchesTheAccountNotTheFile(t *testing.T) {
	f := manualFixture(t)
	other := openClaim(t, f, claudereset.TriggerManual, f.now.Add(-time.Hour))
	other.ID, other.CredentialID = "other-file-op", "a-old-file"
	other.State, other.Result, other.UpdatedAt = claudereset.OpDone, "reset", f.now.Add(-time.Hour)
	if err := f.c.saveOp(other); err != nil {
		t.Fatal(err)
	}
	stale := f.c.operation("open-manual", claudereset.Operation{})
	stale.State, stale.Result = claudereset.OpFailed, claudereset.ResultNotSent
	if err := f.c.saveOp(stale); err != nil {
		t.Fatal(err)
	}
	f.client.results = []string{"reset"}
	op, err := f.m.ClaimClaudeResetNow(context.Background(), "a", "full-reset-2611", seen(t, f, "a", "full-reset-2611"))
	if err != nil || op.ID != other.ID || len(f.client.claims) != 0 {
		t.Fatalf("op = %+v, err = %v, claims = %v", op, err, f.client.claims)
	}
}

// A done claim on a grant that has since ended does not answer a click on a
// live grant that carries the same id again.
func TestClaudeResetManualEndedGrantsClaimDoesNotAnswer(t *testing.T) {
	f := manualFixture(t)
	old := openClaim(t, f, claudereset.TriggerLastCall, f.now.Add(-9*24*time.Hour))
	old.State, old.Result, old.UpdatedAt, old.GrantEndsAt = claudereset.OpDone, "reset", f.now.Add(-9*24*time.Hour), f.now.Add(-8*24*time.Hour)
	if err := f.c.saveOp(old); err != nil {
		t.Fatal(err)
	}
	f.client.results = []string{"reset"}
	op, err := f.m.ClaimClaudeResetNow(context.Background(), "a", "full-reset-2611", seen(t, f, "a", "full-reset-2611"))
	if err != nil || op.ID == old.ID || op.State != claudereset.OpDone || len(f.client.claims) != 1 {
		t.Fatalf("op = %+v, err = %v, claims = %v; want a new claim on the live grant", op, err, f.client.claims)
	}
}

// A confirmation names one grant generation: once that grant ended, a later
// grant with the same id and count is another reset. The old confirmation
// gets its own claim back and never spends the new grant; one that was never
// claimed is refused. A confirmation of the new grant spends it.
func TestClaudeResetManualStaleConfirmationSpendsNoReplacementGrant(t *testing.T) {
	f := manualFixture(t)
	const grant = "full-reset-2611"
	claimed := seen(t, f, "a", grant)
	unclaimed := seen(t, f, "b", grant)
	f.client.results = []string{"reset"}
	first, err := f.m.ClaimClaudeResetNow(context.Background(), "a", grant, claimed)
	if err != nil || first.State != claudereset.OpDone || len(f.client.claims) != 1 {
		t.Fatalf("first = %+v, err = %v, claims = %v", first, err, f.client.claims)
	}
	f.now = claimed.EndsAt.Add(time.Hour)
	for id, left := range map[string]int{"a": claimed.ResetsLeft, "b": unclaimed.ResetsLeft} {
		obs := f.client.statuses[id]
		obs.Grants[0].ResetsLeft, obs.Grants[0].EndsAt = left, f.now.Add(7*24*time.Hour)
		obs.Weekly.ResetAt = f.now.Add(8 * 24 * time.Hour)
		f.client.statuses[id] = obs
	}
	f.client.results = []string{"reset", "reset"}
	again, err := f.m.ClaimClaudeResetNow(context.Background(), "a", grant, claimed)
	if err != nil || again.ID != first.ID || len(f.client.claims) != 1 {
		t.Fatalf("again = %+v, err = %v, claims = %v; want the first claim back", again, err, f.client.claims)
	}
	if _, err := f.m.ClaimClaudeResetNow(context.Background(), "b", grant, unclaimed); !errors.Is(err, ErrClaudeResetChanged) || len(f.client.claims) != 1 {
		t.Fatalf("err = %v, claims = %v; want ErrClaudeResetChanged without a claim", err, f.client.claims)
	}
	fresh, err := f.m.ClaimClaudeResetNow(context.Background(), "a", grant, seen(t, f, "a", grant))
	if err != nil || fresh.ID == first.ID || fresh.State != claudereset.OpDone || len(f.client.claims) != 2 {
		t.Fatalf("fresh = %+v, err = %v, claims = %v; want a claim on the new grant", fresh, err, f.client.claims)
	}
}

// A click takes over an open weekly-need claim and its answer is lost: the
// next tick resends it on the operator's terms (no pool check), with the same
// request id.
func TestClaudeResetManualTakenOverNeedClaimIsResentByTick(t *testing.T) {
	f := manualFixture(t)
	open := openClaim(t, f, claudereset.TriggerWeeklyNeed, f.now.Add(-time.Minute))
	f.client.results = []string{""}
	op, err := f.m.ClaimClaudeResetNow(context.Background(), "a", "full-reset-2611", seen(t, f, "a", "full-reset-2611"))
	if err != nil || op.ID != open.ID || !op.OperatorRequested || op.State != claudereset.OpPending {
		t.Fatalf("op = %+v, err = %v", op, err)
	}
	f.now = f.now.Add(time.Minute)
	f.client.results = []string{"reset"}
	f.c.tick(context.Background())
	if len(f.client.claims) != 2 || f.client.claims[1] != f.client.claims[0] {
		t.Fatalf("claims = %v, want the taken-over need claim resent by the tick", f.client.claims)
	}
	if got := f.op(t, "a"); got.ID != open.ID || got.State != claudereset.OpDone {
		t.Fatalf("op = %+v", got)
	}
}

// An open claim is never resent after its grant ended, nor against a later
// grant that carries the same id: not by a retried click, not by the tick.
func TestClaudeResetPendingClaimNeverSpendsAReplacementGrant(t *testing.T) {
	for _, mode := range []string{"retry", "tick", "ended"} {
		t.Run(mode, func(t *testing.T) {
			f := manualFixture(t)
			const grant = "full-reset-2611"
			obs := f.client.statuses["a"]
			obs.Grants[0].EndsAt = f.now.Add(time.Minute)
			f.client.statuses["a"] = obs
			want := seen(t, f, "a", grant)
			f.client.results = []string{""}
			op, err := f.m.ClaimClaudeResetNow(context.Background(), "a", grant, want)
			if err != nil || op.State != claudereset.OpPending || len(f.client.claims) != 1 {
				t.Fatalf("op = %+v, err = %v, claims = %v; want one pending claim", op, err, f.client.claims)
			}
			f.now = want.EndsAt.Add(time.Minute)
			if mode != "ended" {
				// A later grant with the same id and count.
				obs = f.client.statuses["a"]
				obs.Grants[0].EndsAt = f.now.Add(7 * 24 * time.Hour)
				f.client.statuses["a"] = obs
			}
			f.client.results = []string{"reset"}
			if mode == "tick" {
				f.c.tick(context.Background())
			} else if _, err := f.m.ClaimClaudeResetNow(context.Background(), "a", grant, want); err != nil {
				t.Fatalf("retried click: %v", err)
			}
			if len(f.client.claims) != 1 || f.client.statuses["a"].Grants[0].ResetsLeft != want.ResetsLeft {
				t.Fatalf("claims = %v, resets left %d; the claim went out after its grant ended", f.client.claims, f.client.statuses["a"].Grants[0].ResetsLeft)
			}
		})
	}
}

// A later grant that carries the same id says nothing about a claim on the
// earlier one; the same grant with the same count says it was not spent.
func TestClaudeResetSettledIgnoresAReplacementGrant(t *testing.T) {
	ends := time.Date(2026, 12, 10, 22, 0, 0, 0, time.UTC)
	op := claudereset.Operation{GrantID: "g", ResetsLeftBefore: 1, GrantEndsAt: ends}
	later := claudereset.Observation{Grants: []claudereset.Grant{{ID: "g", ResetsLeft: 1, EndsAt: ends.Add(7 * 24 * time.Hour)}}}
	if consumed, known := settled(op, later, ends.Add(time.Hour)); known {
		t.Fatalf("settled = %v, %v; a replacement grant cannot decide the claim", consumed, known)
	}
	same := claudereset.Observation{Grants: []claudereset.Grant{{ID: "g", ResetsLeft: 1, EndsAt: ends}}}
	if consumed, known := settled(op, same, ends.Add(-time.Hour)); !known || consumed {
		t.Fatalf("settled = %v, %v; the same grant with the same count was not spent", consumed, known)
	}
}

// A click takes over an open claim even when the account cannot be read right
// then: the takeover is journaled first, so later ticks resend the claim on the
// operator's terms.
func TestClaudeResetManualTakeoverIsJournaledWhenTheReadFails(t *testing.T) {
	f := manualFixture(t)
	open := openClaim(t, f, claudereset.TriggerWeeklyNeed, f.now.Add(-time.Minute))
	want := seen(t, f, "a", "full-reset-2611")
	f.client.failStatus["a"] = true
	if _, err := f.m.ClaimClaudeResetNow(context.Background(), "a", "full-reset-2611", want); !errors.Is(err, ErrClaudeResetUnreadable) {
		t.Fatalf("err = %v, want ErrClaudeResetUnreadable", err)
	}
	if !f.c.reloadJournal() {
		t.Fatal("journal")
	}
	if got := f.c.operation(open.ID, claudereset.Operation{}); !got.OperatorRequested || got.State != claudereset.OpPending || len(f.client.claims) != 0 {
		t.Fatalf("op = %+v, claims = %v; want the open claim taken over in the journal", got, f.client.claims)
	}
}

// exhaustedFixture is a fleet with no allowance left anywhere and no refused
// request, where only a's grant ends before its account renews.
func exhaustedFixture(t *testing.T) *claudeResetFixture {
	t.Helper()
	f := newClaudeResetFixture(t)
	f.clearRefusals()
	c := f.client.statuses["c"]
	c.Weekly.Used = 100
	f.client.statuses["c"] = c
	a := f.client.statuses["a"]
	a.Grants = append([]claudereset.Grant(nil), a.Grants...)
	a.Grants[0].EndsAt = f.now.Add(2 * time.Hour)
	f.client.statuses["a"] = a
	return f
}

func TestClaudeResetExhaustedSpendsExpiringGrantWithoutDemand(t *testing.T) {
	f := exhaustedFixture(t)
	f.client.results = []string{"reset"}
	f.c.tick(context.Background())
	if len(f.client.claims) != 1 || !strings.HasPrefix(f.client.claims[0], "a/full-reset-2611/") {
		t.Fatalf("claims = %v, want one claim on a", f.client.claims)
	}
	if op := f.op(t, "a"); op.Trigger != claudereset.TriggerExhausted || op.State != claudereset.OpDone {
		t.Fatalf("op = %+v", op)
	}
}

// Allowance that opens between planning and sending stops the claim.
func TestClaudeResetExhaustedRecheckedBeforeSending(t *testing.T) {
	f := exhaustedFixture(t)
	c := f.client.statuses["c"]
	c.Weekly.Used = 50
	f.client.statuses["c"] = c
	f.hold("c", true)
	f.c.opts.Gate = func() (bool, string) {
		if len(f.ops(t)) > 0 && f.held["c"] {
			// The hold on c, which has half its week left, lifts once the
			// claim is journaled.
			f.hold("c", false)
		}
		return true, ""
	}
	f.client.results = []string{"reset"}
	f.c.tick(context.Background())
	if len(f.client.claims) != 0 {
		t.Fatalf("claim sent although c opened: %v", f.client.claims)
	}
	if op := f.op(t, "a"); op.Trigger != claudereset.TriggerExhausted || op.Result != claudereset.ResultNotSent {
		t.Fatalf("op = %+v, want an unsent exhausted claim", op)
	}
}
