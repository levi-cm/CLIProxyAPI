package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/accountpolicy"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// lend gives an account a profile. mutate may set the manual controls.
func lend(p *policyTestSource, id, profile string, mutate ...func(*accountpolicy.AccountControl)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	accounts := map[string]accountpolicy.AccountControl{}
	for k, v := range p.settings.Accounts {
		accounts[k] = v
	}
	c := accounts[id]
	c.LentProfile = profile
	for _, m := range mutate {
		m(&c)
	}
	accounts[id] = c
	p.settings.Accounts = accounts
}

func codexUsed(p *policyTestSource, id string, used float64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	v := p.snapshots[id]
	v.Buckets = append([]accountpolicy.Bucket(nil), v.Buckets...)
	v.Buckets[0].UsedPercent = used
	p.snapshots[id] = v
}

func rejectedWith(t *testing.T, err error, status int, code string) *Error {
	t.Helper()
	var rejection *Error
	if !errors.As(err, &rejection) || rejection.HTTPStatus != status || rejection.Code != code {
		t.Fatalf("error = %v, want %d %s", err, status, code)
	}
	return rejection
}

// Account a renews first. As a partner account it keeps 17% on this Sunday
// (10 + 2 for each of 3.58 workdays) and never gives up its floor of 3%.
func TestLentCodexNewAndRunningLimits(t *testing.T) {
	for _, tc := range []struct {
		name         string
		used         float64
		own          bool
		fresh        string
		running      string // empty: the bound turn is refused
		runningMoved string // the self-contained turn
	}{
		{name: "below kept share", used: 80, fresh: "a", running: "a", runningMoved: "a"},
		{name: "kept share", used: 84, fresh: "b", running: "a", runningMoved: "a"},
		{name: "just above the floor", used: 96, fresh: "b", running: "a", runningMoved: "a"},
		{name: "floor", used: 97, fresh: "b", runningMoved: "b"},
		{name: "own account is unchanged", used: 97, own: true, fresh: "a", running: "a", runningMoved: "a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, p, auths, _ := durableBindingFixture(t)
			if !tc.own {
				lend(p, "a", "partner")
			}
			minimalComplete(t, s, "gpt-5", minimalOptions("bound", minimalPlain), auths, "a")
			minimalComplete(t, s, "gpt-5", minimalOptions("plain", minimalPlain), auths, "a")
			codexUsed(p, "a", tc.used)
			minimalPick(t, s, "codex", "gpt-5", minimalOptions("fresh", minimalPlain), auths, tc.fresh)
			bound := minimalOptions("bound", "{"+minimalEncrypted+"}")
			if tc.running != "" {
				minimalPick(t, s, "codex", "gpt-5", bound, auths, tc.running)
			} else {
				got, err := s.Pick(context.Background(), "codex", "gpt-5", bound, auths)
				minimalReject(t, got, err, lentKeptShareCode)
				if last := p.decisions[len(p.decisions)-1]; last.Reason != lentKeptShareCode || last.CredentialID != "a" {
					t.Fatalf("decision = %+v", last)
				}
			}
			minimalPick(t, s, "codex", "gpt-5", minimalOptions("plain", minimalPlain), auths, tc.runningMoved)
		})
	}
}

// The refusal must survive a restart, where only the durable binding is left,
// and an account that is also cooling down.
func TestLentCodexFloorAfterRestart(t *testing.T) {
	for _, cooling := range []bool{false, true} {
		s, p, auths, now := durableBindingFixture(t)
		lend(p, "a", "partner")
		minimalComplete(t, s, "gpt-5", minimalOptions("bound", minimalPlain), auths, "a")
		s = minimalRestart(t, p, auths, now)
		codexUsed(p, "a", 98)
		if cooling {
			auths[0].ModelStates = map[string]*ModelState{"gpt-5": {
				Unavailable: true, NextRetryAfter: now.Add(time.Hour), Quota: QuotaState{Exceeded: true},
				LastError: &Error{HTTPStatus: http.StatusTooManyRequests, Message: "temporarily unavailable"},
			}}
		}
		got, err := s.Pick(context.Background(), "codex", "gpt-5", minimalOptions("bound", "{"+minimalEncrypted+"}"), auths)
		minimalReject(t, got, err, lentKeptShareCode)
	}
}

func TestLentPinnedAccountMayPassKeptShareButNotFloor(t *testing.T) {
	s, p, auths, _ := durableBindingFixture(t)
	lend(p, "a", "partner")
	pinned := func() cliproxyexecutor.Options {
		opts := minimalOptions("pinned", minimalPlain)
		opts.Metadata[cliproxyexecutor.PinnedAuthMetadataKey] = "a"
		return opts
	}
	codexUsed(p, "a", 90)
	minimalPick(t, s, "codex", "gpt-5", pinned(), auths, "a")
	codexUsed(p, "a", 97)
	got, err := s.Pick(context.Background(), "codex", "gpt-5", pinned(), auths[:1])
	minimalReject(t, got, err, lentKeptShareCode)
}

// Force and overrides use the account down to its floor, never below.
func TestLentForceAndOverrideStopAtFloor(t *testing.T) {
	s, p, auths, _ := deadlineFixture(t)
	lend(p, "a", "partner")
	p.settings.ForceAccount = "a"
	codexUsed(p, "a", 90)
	minimalPick(t, s, "codex", "gpt-5", cliproxyexecutor.Options{}, auths, "a")
	codexUsed(p, "a", 97)
	if got, err := s.Pick(context.Background(), "codex", "gpt-5", cliproxyexecutor.Options{}, auths); err == nil && got.ID == "a" {
		t.Fatal("force passed the floor")
	}
}

// When the account opens again only new conversations return to it.
func TestLentReopeningDoesNotMoveRunningConversations(t *testing.T) {
	s, p, auths, _ := durableBindingFixture(t)
	p.settings.Affinity = "strict"
	lend(p, "a", "partner")
	codexUsed(p, "a", 90)
	minimalComplete(t, s, "gpt-5", minimalOptions("on-b", minimalPlain), auths, "b")
	codexUsed(p, "a", 1)
	minimalPick(t, s, "codex", "gpt-5", minimalOptions("on-b", minimalPlain), auths, "b")
	minimalPick(t, s, "codex", "gpt-5", minimalOptions("fresh", minimalPlain), auths, "a")

	// A lent account does not pull conversations at a safe boundary either.
	p.settings.Affinity = "deadline_at_boundary"
	minimalPick(t, s, "codex", "gpt-5", minimalOptions("on-b", minimalPlain), auths, "b")
}

func TestLentManualControlsExpire(t *testing.T) {
	s, p, auths, now := deadlineFixture(t)
	clock := now
	s.now = func() time.Time { return clock }
	p.settings.FreshnessSeconds = 24 * 60 * 60
	until := now.Add(time.Hour)
	fresh := func(want string) {
		t.Helper()
		minimalPick(t, s, "codex", "gpt-5", cliproxyexecutor.Options{}, auths, want)
	}
	lend(p, "a", "partner", func(c *accountpolicy.AccountControl) { c.PausedUntil = &until })
	running := minimalOptions("running", minimalPlain)
	p.settings.Accounts["a"] = accountpolicy.AccountControl{LentProfile: "partner"}
	minimalPick(t, s, "codex", "gpt-5", running, auths, "a")
	lend(p, "a", "partner", func(c *accountpolicy.AccountControl) { c.PausedUntil = &until })
	fresh("b")
	minimalPick(t, s, "codex", "gpt-5", running, auths, "a") // running work goes on
	clock = until
	fresh("a")

	clock = now
	codexUsed(p, "a", 90)
	fresh("b")
	lend(p, "a", "partner", func(c *accountpolicy.AccountControl) { c.PausedUntil, c.UseMoreUntil = nil, &until })
	fresh("a")
	clock = until
	fresh("b")
}

// The usage reading of a lent account decides whether new work may start.
func TestLentUnknownUsageTakesNoNewWork(t *testing.T) {
	s, p, auths, now := deadlineFixture(t)
	v := p.snapshots["a"]
	v.Buckets = []accountpolicy.Bucket{{Scope: "ordinary", DurationSeconds: 604800, UsedPercent: 20, ObservedAt: now.Add(-time.Hour), ResetAt: now.Add(4 * 24 * time.Hour)}}
	p.snapshots["a"] = v
	lend(p, "a", "partner")
	minimalPick(t, s, "codex", "gpt-5", cliproxyexecutor.Options{}, auths, "b")
	_, err := s.Pick(context.Background(), "codex", "gpt-5", cliproxyexecutor.Options{}, auths[:1])
	if e := rejectedWith(t, err, http.StatusServiceUnavailable, "account_policy_unavailable"); !strings.Contains(e.Message, accountpolicy.LentReasonUnknown) {
		t.Fatalf("message = %q", e.Message)
	}
}

func TestLentEmailAssignmentFollowsTheAddress(t *testing.T) {
	s, p, auths, _ := deadlineFixture(t)
	p.settings.LentEmails = map[string]string{"friend@example.com": "partner"}
	codexUsed(p, "a", 90)
	minimalPick(t, s, "codex", "gpt-5", cliproxyexecutor.Options{}, auths, "a")
	// The first login and a later one with another file name.
	for _, id := range []string{"a", "a-again"} {
		v := p.snapshots["a"]
		v.Identity.CredentialID = id
		p.snapshots[id] = v
		lentAuth := &Auth{ID: id, Provider: "codex", Metadata: map[string]any{"email": "Friend@Example.com"}}
		minimalPick(t, s, "codex", "gpt-5", cliproxyexecutor.Options{}, []*Auth{lentAuth, auths[1]}, "b")
	}
	// An assignment by credential ID wins, also the one that says "own account".
	lentAuth := &Auth{ID: "a", Provider: "codex", Metadata: map[string]any{"email": "friend@example.com"}}
	lend(p, "a", accountpolicy.LentNone)
	minimalPick(t, s, "codex", "gpt-5", cliproxyexecutor.Options{}, []*Auth{lentAuth, auths[1]}, "a")
	if len(p.settings.Accounts) != 1 {
		t.Fatalf("selection changed the stored accounts: %v", p.settings.Accounts)
	}
}

// Two accounts that renew together share new work by what is still usable.
func TestLentEqualRenewalComparesUsableShare(t *testing.T) {
	s, p, auths, _ := equalRenewalFixture(t, 5*24*time.Hour, 5*24*time.Hour+10*time.Minute, 30, 40)
	minimalPick(t, s, "codex", "gpt-5", cliproxyexecutor.Options{}, auths, "a")
	lend(p, "a", "partner")
	minimalPick(t, s, "codex", "gpt-5", cliproxyexecutor.Options{}, auths, "b")
}

func TestLentAccountNeverSpendsCredits(t *testing.T) {
	s, p, auths, now := deadlineFixture(t)
	enableCreditSpending(p)
	exhaustCreditAccount(p, now, 20000)
	p.settings.Accounts["b"] = accountpolicy.AccountControl{Hold: true}
	minimalPick(t, s, "codex", "gpt-5", cliproxyexecutor.Options{}, auths, "a")
	lend(p, "a", "partner")
	if got, err := s.Pick(context.Background(), "codex", "gpt-5", cliproxyexecutor.Options{}, auths); err == nil {
		t.Fatalf("picked %s on credits", got.ID)
	}
}

// Every message on an open duplex connection is checked, without credit
// spending being enabled.
func TestLentDuplexFollowupStopsAtFloor(t *testing.T) {
	s, p, auths, _ := deadlineFixture(t)
	lend(p, "a", "partner")
	m := NewManager(nil, s, nil)
	ctx := cliproxyexecutor.WithDownstreamWebsocket(context.Background())
	ctx = cliproxyexecutor.WithWebsocketInput(ctx, make(chan cliproxyexecutor.WebsocketInput))
	ctx = cliproxyexecutor.WithWebsocketTurnAuthorizer(ctx, func([]byte) ([]byte, error) { return nil, nil })
	const model = "lent-duplex-fixture"
	reg := registry.GetGlobalRegistry()
	for _, a := range auths {
		if _, err := m.Register(ctx, a); err != nil {
			t.Fatal(err)
		}
		reg.RegisterClient(a.ID, "codex", []*registry.ModelInfo{{ID: model}})
		t.Cleanup(func() { reg.UnregisterClient(a.ID) })
	}
	checked := false
	m.RegisterExecutor(&creditDuplexTestExecutor{
		openAICompatPoolExecutor: &openAICompatPoolExecutor{id: "codex"},
		followup: func(ctx context.Context, auth *Auth) {
			checked = true
			for _, step := range []struct {
				used float64
				code string
			}{{90, ""}, {97, lentKeptShareCode}} {
				codexUsed(p, "a", step.used)
				refusal, err := cliproxyexecutor.AuthorizeWebsocketTurn(ctx, []byte(`{"type":"response.create","input":"continue"}`))
				if err != nil {
					t.Errorf("follow-up closed the socket: %v", err)
				}
				var payload struct {
					Status int
					Error  struct{ Code string }
				}
				if step.code == "" {
					if len(refusal) != 0 {
						t.Errorf("refused at %v%%: %s", step.used, refusal)
					}
				} else if errDecode := json.Unmarshal(refusal, &payload); errDecode != nil || payload.Status != http.StatusConflict || payload.Error.Code != step.code {
					t.Errorf("refusal = %s, want 409 %s", refusal, step.code)
				}
			}
		},
	})
	opts := minimalOptions("socket", minimalPlain)
	opts.Metadata[cliproxyexecutor.ExecutionSessionMetadataKey] = "socket"
	stream, err := m.ExecuteStream(ctx, []string{"codex"}, cliproxyexecutor.Request{Model: model, Payload: []byte(minimalPlain)}, opts)
	if err != nil {
		t.Fatal(err)
	}
	readOpenAICompatStreamPayload(t, stream)
	if !checked {
		t.Fatal("no follow-up was checked")
	}
}

// Claude has no policy snapshot. On this Monday a friend account keeps 43% with
// four workdays left, and a partner account 18%.
func TestLentClaudeNewAndRunningLimits(t *testing.T) {
	const model = "claude-opus-4-5"
	for _, tc := range []struct {
		name, profile  string
		used           float64
		fresh, running string
	}{
		{"friend below kept share", "friend", 0.56, "a", "a"},
		{"friend at kept share", "friend", 0.58, "m", "a"},
		{"friend at floor", "friend", 0.95, "m", "m"},
		{"partner below kept share", "partner", 0.81, "a", "a"},
		{"partner at kept share", "partner", 0.83, "m", "a"},
		{"partner at floor", "partner", 0.97, "m", "m"},
		{"own account", "", 0.97, "a", "a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newClaudeFixture(t)
			f.p.settings.Affinity = "strict"
			f.observe("a", 4*24*time.Hour, 0.1)
			f.observe("m", 5*24*time.Hour, 0.1)
			f.observe("x", 6*24*time.Hour, 0.1)
			running := claudeOptions("running")
			if got := f.pick(t, model, running); got != "a" {
				t.Fatalf("bound to %s", got)
			}
			lend(f.p, "a", tc.profile)
			f.now = f.now.Add(time.Second)
			f.observe("a", 4*24*time.Hour-time.Second, tc.used)
			if got := f.pick(t, model, claudeOptions("fresh")); got != tc.fresh {
				t.Fatalf("new conversation on %s, want %s", got, tc.fresh)
			}
			if got := f.pick(t, model, running); got != tc.running {
				t.Fatalf("running conversation on %s, want %s", got, tc.running)
			}
		})
	}
}

func TestLentClaudeAccountBoundTurnGetsClearError(t *testing.T) {
	const model = "claude-opus-4-5"
	f := newClaudeFixture(t)
	setBindingResolver(f.s, f.list)
	lend(f.p, "a", "friend")
	f.observe("a", 4*24*time.Hour, 0.1)
	f.observe("m", 5*24*time.Hour, 0.1)
	opts := claudeOptions("container")
	if got := f.pick(t, model, opts); got != "a" {
		t.Fatalf("bound to %s", got)
	}
	bound := claudeOptions("container")
	bound.OriginalRequest = []byte(`{"container":"container_1","messages":[{"role":"user","content":"hello"}]}`)
	for _, step := range []struct {
		name   string
		limit  func()
		wanted string
	}{
		{"week", func() { f.observe("a", 4*24*time.Hour, 0.96) }, "new conversation"},
		{"five hours", func() {
			f.observe("a", 4*24*time.Hour, 0.1)
			f.limit("a", claudeFiveHourWindow, 0.8, 2*time.Hour, "allowed")
		}, "18:00 UTC"},
	} {
		f.now = f.now.Add(time.Second)
		step.limit()
		got, err := f.s.Pick(context.Background(), "claude", model, bound, f.list)
		minimalReject(t, got, err, lentKeptShareCode)
		if !strings.Contains(err.Error(), step.wanted) {
			t.Fatalf("%s: message %q lacks %q", step.name, err, step.wanted)
		}
	}
}

// The 5-hour share stops new work at 50% and running work at 75% for a friend.
func TestLentClaudeFiveHourAndFableWindows(t *testing.T) {
	for _, tc := range []struct {
		name, model, window string
		used                float64
		resetIn             time.Duration
		fresh, running      string
	}{
		{"5h below", "claude-opus-4-5", claudeFiveHourWindow, 0.49, 2 * time.Hour, "a", "a"},
		{"5h share", "claude-opus-4-5", claudeFiveHourWindow, 0.5, 2 * time.Hour, "m", "a"},
		{"5h hard margin", "claude-opus-4-5", claudeFiveHourWindow, 0.75, 2 * time.Hour, "m", "m"},
		{"5h full", "claude-opus-4-5", claudeFiveHourWindow, 1, 2 * time.Hour, "m", "m"},
		{"fable share", "claude-fable-5-1", claudeFableWindow, 0.6, 4 * 24 * time.Hour, "m", "a"},
		{"fable floor", "claude-fable-5-1", claudeFableWindow, 0.96, 4 * 24 * time.Hour, "m", "m"},
		{"fable window, other model", "claude-opus-4-5", claudeFableWindow, 0.96, 4 * 24 * time.Hour, "a", "a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newClaudeFixture(t)
			lend(f.p, "a", "friend")
			f.p.settings.Affinity = "strict"
			observe := func() {
				f.observe("a", 4*24*time.Hour, 0.1)
				f.observe("m", 5*24*time.Hour, 0.1)
				f.observe("x", 6*24*time.Hour, 0.1)
			}
			observe()
			running := claudeOptions("running")
			if got := f.pick(t, tc.model, running); got != "a" {
				t.Fatalf("bound to %s", got)
			}
			status := "allowed"
			if tc.used == 1 {
				status = "rejected"
			}
			f.limit("a", tc.window, tc.used, tc.resetIn, status)
			if got := f.pick(t, tc.model, claudeOptions("fresh")); got != tc.fresh {
				t.Fatalf("new conversation on %s, want %s", got, tc.fresh)
			}
			if got := f.pick(t, tc.model, running); got != tc.running {
				t.Fatalf("running conversation on %s, want %s", got, tc.running)
			}
			// Once the 5-hour window has ended the account is open again.
			if tc.window == claudeFiveHourWindow {
				f.now = f.now.Add(2*time.Hour + 2*time.Minute)
				observe()
				if got := f.pick(t, tc.model, claudeOptions("later")); got != "a" {
					t.Fatalf("after the window: %s", got)
				}
			}
		})
	}
}

// A lent Claude account that is full must not be used as the last resort: the
// other person could pay for it. An own account keeps today's behaviour.
func TestLentClaudeFullWindowIsNoLastResort(t *testing.T) {
	f := newClaudeFixture(t)
	f.observe("a", 4*24*time.Hour, 0.1)
	f.limit("a", claudeFiveHourWindow, 1, 2*time.Hour, "rejected")
	only := f.list[:1]
	if got, err := f.s.Pick(context.Background(), "claude", "claude-opus-4-5", claudeOptions("one"), only); err != nil || got.ID != "a" {
		t.Fatalf("own account: %v %v", got, err)
	}
	lend(f.p, "a", "partner") // no 5-hour rule of its own
	_, err := f.s.Pick(context.Background(), "claude", "claude-opus-4-5", claudeOptions("two"), only)
	rejectedWith(t, err, http.StatusServiceUnavailable, "account_policy_unavailable")
}

func TestLentClaudeUnknownUsageAndUnusedWeek(t *testing.T) {
	const model = "claude-opus-4-5"
	f := newClaudeFixture(t)
	lend(f.p, "a", "friend")
	f.observe("m", 5*24*time.Hour, 0.1)
	f.observe("x", 6*24*time.Hour, 0.1)
	fresh := func(name, want string) {
		t.Helper()
		if got := f.pick(t, model, claudeOptions(name)); got != want {
			t.Fatalf("%s: new conversation on %s, want %s", name, got, want)
		}
	}
	fresh("never read", "m")
	f.observe("a", 4*24*time.Hour, 0.1)
	fresh("read", "a")
	f.now = f.now.Add(20 * time.Minute)
	fresh("stale", "m")

	// The week ends unused: the usage page shows no window until the next
	// request, which must be allowed or nobody would ever learn more.
	f.now = f.now.Add(4 * 24 * time.Hour)
	f.auths["m"].Unavailable = true
	f.auths["m"].Disabled = true
	f.auths["x"].Disabled = true
	if _, err := f.s.Pick(context.Background(), "claude", model, claudeOptions("ended"), f.list); err == nil {
		t.Fatal("started new work without a reading of the new week")
	}
	f.s.ObserveResponseHeaders("a", "claude", 0, http.Header{ClaudeWeekUnusedHeader: []string{"1"}}, f.now)
	fresh("unused week", "a")
	f.now = f.now.Add(time.Second)
	f.observe("a", 7*24*time.Hour, 0.99)
	if _, err := f.s.Pick(context.Background(), "claude", model, claudeOptions("used up"), f.list); err == nil {
		t.Fatal("the reading of the new week was ignored")
	}
}

// Running Claude conversations are never moved to a lent account to use it up.
func TestLentClaudeIsNoFocusTarget(t *testing.T) {
	const model = "claude-opus-4-5"
	for profile, want := range map[string]string{"": "x", "partner": "a"} {
		f := newClaudeFixture(t)
		lend(f.p, "x", profile)
		opts := claudeOptions("running")
		f.bindToLatest(t, model, opts, 0.12)
		if got := f.pick(t, model, opts); got != want {
			t.Fatalf("profile %q: running conversation on %s, want %s", profile, got, want)
		}
		if got := f.pick(t, model, claudeOptions("fresh")); got != "x" {
			t.Fatalf("profile %q: new conversation on %s, want x", profile, got)
		}
	}
}

func shortenLentWaits(t *testing.T, move, busy time.Duration) {
	t.Helper()
	oldMove, oldBusy := lentMoveWait, lentBusyWait
	lentMoveWait, lentBusyWait = move, busy
	t.Cleanup(func() { lentMoveWait, lentBusyWait = oldMove, oldBusy })
}

func lentParallelFixture(t *testing.T, limit int) (*EarliestDeadlineSelector, *policyTestSource, []*Auth, *Manager) {
	t.Helper()
	s, p, auths, _ := deadlineFixture(t)
	p.settings.LentProfiles = map[string]accountpolicy.LentProfile{"two": {AlwaysPercent: 10, FloorPercent: 3, MaxParallel: limit}}
	lend(p, "a", "two")
	m := NewManager(nil, s, nil)
	s.SetActiveCount(m.PolicyActiveRequests)
	return s, p, auths, m
}

// A burst never gets more places than the profile allows; the rest goes to the
// other account without waiting.
func TestLentParallelLimitHoldsUnderBurst(t *testing.T) {
	s, _, auths, m := lentParallelFixture(t, 2)
	leases := make([]*policyRequestLease, 60)
	var onLent atomic.Int32
	var wg sync.WaitGroup
	for i := range leases {
		wg.Add(1)
		go func() {
			defer wg.Done()
			opts, l := m.trackPolicyRequest(context.Background(), cliproxyexecutor.Options{})
			leases[i] = l
			got, err := s.Pick(context.Background(), "codex", fmt.Sprintf("model-%d", i%3), opts, auths)
			if err != nil {
				t.Errorf("pick: %v", err)
				return
			}
			if got.ID == "a" {
				onLent.Add(1)
			}
			if err = beginPolicyAttempt(context.Background(), opts, got.ID); err != nil {
				t.Errorf("begin: %v", err)
			}
			if active := m.PolicyActiveRequests("a"); active > 2 {
				t.Errorf("%d requests on the lent account", active)
			}
		}()
	}
	wg.Wait()
	if onLent.Load() != 2 || m.PolicyActiveRequests("a") != 2 || m.PolicyActiveRequests("b") != 58 {
		t.Fatalf("lent %d, counts %d/%d", onLent.Load(), m.PolicyActiveRequests("a"), m.PolicyActiveRequests("b"))
	}
	for _, l := range leases {
		l.release()
	}
	if m.PolicyActiveRequests("a") != 0 || m.PolicyActiveRequests("b") != 0 {
		t.Fatal("requests stay counted after they ended")
	}
}

// Many waiters, one place: each gets it in turn and the limit always holds.
func TestLentParallelWaitersTakeTurns(t *testing.T) {
	shortenLentWaits(t, time.Hour, time.Hour)
	s, _, auths, m := lentParallelFixture(t, 1)
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			opts, l := m.trackPolicyRequest(context.Background(), minimalOptions(fmt.Sprintf("thread-%d", i%5), minimalPlain))
			defer l.release()
			got, err := s.Pick(context.Background(), "codex", "gpt-5", opts, auths[:1])
			if err != nil || got.ID != "a" {
				t.Errorf("pick: %v %v", got, err)
				return
			}
			if active := m.PolicyActiveRequests("a"); active != 1 {
				t.Errorf("%d requests on the lent account", active)
			}
		}()
	}
	wg.Wait()
	if m.PolicyActiveRequests("a") != 0 || len(m.policySlotFreed) != 0 {
		t.Fatalf("left over: %d requests, %d channels", m.PolicyActiveRequests("a"), len(m.policySlotFreed))
	}
}

func TestLentParallelBoundConversation(t *testing.T) {
	occupy := func(t *testing.T, s *EarliestDeadlineSelector, m *Manager, auths []*Auth) *policyRequestLease {
		t.Helper()
		opts, l := m.trackPolicyRequest(context.Background(), cliproxyexecutor.Options{})
		if got, err := s.Pick(context.Background(), "codex", "gpt-5", opts, auths); err != nil || got.ID != "a" {
			t.Fatalf("occupy: %v %v", got, err)
		}
		return l
	}
	pick := func(s *EarliestDeadlineSelector, m *Manager, auths []*Auth, body string) (*Auth, error) {
		opts, l := m.trackPolicyRequest(context.Background(), minimalOptions("bound", body))
		defer l.release()
		return s.Pick(context.Background(), "codex", "gpt-5", opts, auths)
	}
	t.Run("waits for its account", func(t *testing.T) {
		shortenLentWaits(t, time.Hour, time.Hour)
		s, _, auths, m := lentParallelFixture(t, 1)
		if got, err := pick(s, m, auths, minimalPlain); err != nil || got.ID != "a" {
			t.Fatalf("bind: %v %v", got, err)
		}
		other := occupy(t, s, m, auths)
		type result struct {
			auth *Auth
			err  error
		}
		done := make(chan result, 1)
		go func() {
			a, err := pick(s, m, auths, "{"+minimalEncrypted+"}")
			done <- result{a, err}
		}()
		for waiting := false; !waiting; time.Sleep(time.Millisecond) {
			m.policyRuntimeMu.Lock()
			waiting = m.policySlotFreed["a"] != nil
			m.policyRuntimeMu.Unlock()
		}
		select {
		case r := <-done:
			t.Fatalf("did not wait: %v %v", r.auth, r.err)
		default:
		}
		other.release()
		if r := <-done; r.err != nil || r.auth.ID != "a" {
			t.Fatalf("after the wait: %v %v", r.auth, r.err)
		}
	})
	t.Run("moves when it can", func(t *testing.T) {
		shortenLentWaits(t, time.Millisecond, time.Hour)
		s, _, auths, m := lentParallelFixture(t, 1)
		if got, err := pick(s, m, auths, minimalPlain); err != nil || got.ID != "a" {
			t.Fatalf("bind: %v %v", got, err)
		}
		// The idle check of this fixture is always true, as for a finished turn.
		defer occupy(t, s, m, auths).release()
		if got, err := pick(s, m, auths, minimalPlain); err != nil || got.ID != "b" {
			t.Fatalf("self-contained turn: %v %v", got, err)
		}
	})
	t.Run("fails clearly at the end", func(t *testing.T) {
		shortenLentWaits(t, time.Millisecond, 30*time.Millisecond)
		s, _, auths, m := lentParallelFixture(t, 1)
		if got, err := pick(s, m, auths, minimalPlain); err != nil || got.ID != "a" {
			t.Fatalf("bind: %v %v", got, err)
		}
		defer occupy(t, s, m, auths).release()
		_, err := pick(s, m, auths, "{"+minimalEncrypted+"}")
		rejectedWith(t, err, http.StatusServiceUnavailable, lentBusyCode)
		_, err = pick(s, m, auths[:1], minimalPlain)
		rejectedWith(t, err, http.StatusServiceUnavailable, lentBusyCode)
	})
	t.Run("a cancelled client stops waiting", func(t *testing.T) {
		shortenLentWaits(t, time.Hour, time.Hour)
		s, _, auths, m := lentParallelFixture(t, 1)
		defer occupy(t, s, m, auths).release()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		opts, l := m.trackPolicyRequest(ctx, minimalOptions("cancelled", minimalPlain))
		defer l.release()
		if _, err := s.Pick(ctx, "codex", "gpt-5", opts, auths[:1]); !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v", err)
		}
	})
}

// A subagent that starts now is a new conversation, so it leaves a lent account
// that takes none. With account-bound input it has to stay with its parent.
func TestLentSubagentLeavesClosedAccount(t *testing.T) {
	s, p, auths, _ := deadlineFixture(t)
	lend(p, "a", "partner")
	options := func(agent, body string) cliproxyexecutor.Options {
		h := http.Header{"X-Claude-Code-Session-Id": []string{"parent"}}
		if agent != "" {
			h.Set("X-Claude-Code-Agent-Id", agent)
		}
		return cliproxyexecutor.Options{Headers: h, OriginalRequest: []byte(body), Metadata: map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "caller"}}
	}
	minimalPick(t, s, "codex", "gpt-5", options("", `{"input":"parent"}`), auths, "a")
	minimalPick(t, s, "codex", "gpt-5", options("early", `{"input":"child"}`), auths, "a")
	codexUsed(p, "a", 90)
	minimalPick(t, s, "codex", "gpt-5", options("late", `{"input":"child"}`), auths, "b")
	minimalPick(t, s, "codex", "gpt-5", options("late", `{"input":"child again"}`), auths, "b")
	minimalPick(t, s, "codex", "gpt-5", options("early", `{"input":"child again"}`), auths, "a")
	minimalPick(t, s, "codex", "gpt-5", options("", `{"input":"parent again"}`), auths, "a")
	minimalPick(t, s, "codex", "gpt-5", options("bound", "{"+minimalEncrypted+"}"), auths, "a")
}
