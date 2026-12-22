package auth

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/accountpolicy"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// equalRenewalFixture is the deadline fixture with two plain accounts of the
// same priority whose weekly windows renew at the given offsets from now.
func equalRenewalFixture(t *testing.T, renewA, renewB time.Duration, usedA, usedB float64) (*EarliestDeadlineSelector, *policyTestSource, []*Auth, time.Time) {
	t.Helper()
	s, p, _, now := deadlineFixture(t)
	for id, v := range map[string]struct {
		renew time.Duration
		used  float64
	}{"a": {renewA, usedA}, "b": {renewB, usedB}} {
		snapshot := p.snapshots[id]
		snapshot.Buckets[0].ResetAt = now.Add(v.renew)
		snapshot.Buckets[0].UsedPercent = v.used
		p.snapshots[id] = snapshot
	}
	return s, p, []*Auth{{ID: "a", Provider: "codex"}, {ID: "b", Provider: "codex"}}, now
}

func lastDecision(t *testing.T, p *policyTestSource) string {
	t.Helper()
	if len(p.decisions) == 0 {
		t.Fatal("no decision recorded")
	}
	return p.decisions[len(p.decisions)-1].Reason
}

// New sessions go to the account with the most weekly allowance left while
// renewals are within the window; outside it the earliest renewal still wins.
func TestEqualRenewalsSpreadNewSessionsByRemainingAllowance(t *testing.T) {
	for _, tc := range []struct {
		name           string
		renewB         time.Duration
		usedA, usedB   float64
		want, decision string
	}{
		{"b has more left", 5*24*time.Hour + 10*time.Minute, 40, 10, "b", "equal_renewal_balance"},
		{"a has more left", 5*24*time.Hour + 10*time.Minute, 10, 40, "a", "normal_weekly_reset"},
		{"equal use keeps earliest", 5*24*time.Hour + 10*time.Minute, 30, 30, "a", "normal_weekly_reset"},
		{"b renews slightly earlier but has less left", 5*24*time.Hour - 10*time.Minute, 10, 40, "a", "equal_renewal_balance"},
		{"exactly twelve hours apart", 5*24*time.Hour + 12*time.Hour, 40, 10, "b", "equal_renewal_balance"},
		{"over twelve hours apart", 5*24*time.Hour + 12*time.Hour + time.Second, 40, 10, "a", "normal_weekly_reset"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, p, auths, _ := equalRenewalFixture(t, 5*24*time.Hour, tc.renewB, tc.usedA, tc.usedB)
			got, err := s.Pick(context.Background(), "codex", "gpt-5", cliproxyexecutor.Options{}, auths)
			if err != nil || got.ID != tc.want {
				t.Fatalf("got %v err %v, want %s", got, err, tc.want)
			}
			if reason := lastDecision(t, p); reason != tc.decision {
				t.Fatalf("decision %q, want %q", reason, tc.decision)
			}
		})
	}
}

// A provider-neutral weekly snapshot can yield normal_weekly_reset even for
// Claude. It must not opt those accounts into Codex balancing.
func TestEqualRenewalsKeepClaudeDeadlineOrder(t *testing.T) {
	s, p, auths, _ := equalRenewalFixture(t, 5*24*time.Hour, 5*24*time.Hour+30*time.Minute, 55, 0)
	for _, a := range auths {
		a.Provider = "claude"
		snapshot := p.snapshots[a.ID]
		snapshot.Identity.Provider = a.Provider
		p.snapshots[a.ID] = snapshot
	}
	got, err := s.Pick(context.Background(), "claude", "claude-opus-5-5", cliproxyexecutor.Options{}, auths)
	if err != nil || got.ID != "a" {
		t.Fatalf("Claude should use the first renewal: %v %v", got, err)
	}
	if reason := lastDecision(t, p); reason != "normal_weekly_reset" {
		t.Fatalf("decision %q, want normal_weekly_reset", reason)
	}
}

func TestEqualRenewalsReadLiveSettings(t *testing.T) {
	s, p, auths, _ := equalRenewalFixture(t, 30*time.Hour, 36*time.Hour, 55, 0)
	check := func(want string) {
		t.Helper()
		got, err := s.Pick(context.Background(), "codex", "gpt-5", cliproxyexecutor.Options{}, auths)
		if err != nil || got.ID != want {
			t.Fatalf("settings %+v: got %v err %v, want %s", p.settings.EqualRenewal, got, err, want)
		}
	}
	check("b")
	p.settings.EqualRenewal.Enabled = false
	check("a")
	p.settings.EqualRenewal.Enabled = true
	p.settings.EqualRenewal.WindowHours = 5
	check("a")
	p.settings.EqualRenewal.WindowHours = 6
	check("b")
	p.settings.EqualRenewal.LeadHours = 30
	check("a")
	p.settings.EqualRenewal.LeadHours = 0
	check("b")
}

// A static priority, a stale usage reading or an expiring saved credit keeps
// the earliest-deadline choice.
func TestEqualRenewalsKeepEarliestWithoutPlainEvidence(t *testing.T) {
	t.Run("priority", func(t *testing.T) {
		s, _, auths, _ := equalRenewalFixture(t, 5*24*time.Hour, 5*24*time.Hour+10*time.Minute, 40, 10)
		auths[0].Attributes = map[string]string{"priority": "10"}
		if got, err := s.Pick(context.Background(), "codex", "gpt-5", cliproxyexecutor.Options{}, auths); err != nil || got.ID != "a" {
			t.Fatalf("got %v err %v", got, err)
		}
	})
	t.Run("stale reading", func(t *testing.T) {
		s, p, auths, now := equalRenewalFixture(t, 5*24*time.Hour, 5*24*time.Hour+10*time.Minute, 40, 10)
		b := p.snapshots["b"]
		b.Buckets[0].ObservedAt = now.Add(-time.Hour)
		p.snapshots["b"] = b
		if got, err := s.Pick(context.Background(), "codex", "gpt-5", cliproxyexecutor.Options{}, auths); err != nil || got.ID != "a" {
			t.Fatalf("got %v err %v", got, err)
		}
	})
	t.Run("expiring saved credit", func(t *testing.T) {
		s, p, auths, now := equalRenewalFixture(t, 5*24*time.Hour, 5*24*time.Hour+10*time.Minute, 10, 40)
		addExpiringCredit(p, now)
		if got, err := s.Pick(context.Background(), "codex", "gpt-5", cliproxyexecutor.Options{}, auths); err != nil || got.ID != "b" {
			t.Fatalf("expiring credit lost to balancing: %v err %v", got, err)
		}
		if reason := lastDecision(t, p); reason != "expiring_reset_credit" {
			t.Fatalf("decision %q", reason)
		}
	})
}

// With strict affinity (the owner's setting) a bound session stays on its
// account while new sessions go to the account with more allowance left.
func TestEqualRenewalsSplitNewSessionsAndKeepBoundOnes(t *testing.T) {
	const renewA = 5*24*time.Hour + 10*time.Hour + 40*time.Minute
	const renewB = renewA + 5*time.Hour + 20*time.Minute
	s, p, auths, _ := equalRenewalFixture(t, renewA, renewB, 55, 0)
	p.settings.Affinity = "strict"
	session := func(id string) cliproxyexecutor.Options {
		return cliproxyexecutor.Options{Headers: http.Header{"Session_id": []string{id}}, OriginalRequest: []byte(`{"input":"hello"}`), Metadata: map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "client-1"}}
	}
	first := session("first")
	// Bind the first session while only A is available.
	if got, err := s.Pick(context.Background(), "codex", "gpt-5", first, auths[:1]); err != nil || got.ID != "a" {
		t.Fatalf("first session: %v %v", got, err)
	}
	if got, err := s.Pick(context.Background(), "codex", "gpt-5", session("second"), auths); err != nil || got.ID != "b" {
		t.Fatalf("second session: %v %v", got, err)
	}
	first.OriginalRequest = []byte(`{"input":[{"role":"user","content":"hello"}]}`)
	if got, err := s.Pick(context.Background(), "codex", "gpt-5", first, auths); err != nil || got.ID != "a" {
		t.Fatalf("first session moved: %v %v", got, err)
	}
}

// Balancing never skips an account that renews in between, and it stops in
// the last day before the first renewal.
func TestEqualRenewalsLeadingGroupAndApproach(t *testing.T) {
	t.Run("intervening deadline", func(t *testing.T) {
		s, p, auths, now := equalRenewalFixture(t, 5*24*time.Hour, 5*24*time.Hour+40*time.Minute, 40, 10)
		c := p.snapshots["b"]
		c.Identity.CredentialID, c.Identity.AccountID, c.Identity.WorkspaceID = "c", "account-c", "workspace-c"
		c.Buckets = append(c.Buckets[:0:0], c.Buckets...)
		c.Buckets[0].ResetAt = now.Add(5*24*time.Hour + 20*time.Minute)
		c.Buckets[0].UsedPercent = 30
		p.snapshots["c"] = c
		auths = append(auths, &Auth{ID: "c", Provider: "codex", Attributes: map[string]string{"priority": "5"}})
		if got, err := s.Pick(context.Background(), "codex", "gpt-5", cliproxyexecutor.Options{}, auths); err != nil || got.ID != "a" {
			t.Fatalf("skipped the intervening account: %v %v", got, err)
		}
	})
	for _, tc := range []struct {
		renewA time.Duration
		want   string
	}{
		{23 * time.Hour, "a"},
		{24 * time.Hour, "a"},
		{24*time.Hour + time.Second, "b"},
	} {
		t.Run(tc.renewA.String()+" before first renewal", func(t *testing.T) {
			s, _, auths, _ := equalRenewalFixture(t, tc.renewA, tc.renewA+5*time.Hour, 40, 10)
			if got, err := s.Pick(context.Background(), "codex", "gpt-5", cliproxyexecutor.Options{}, auths); err != nil || got.ID != tc.want {
				t.Fatalf("got %v err %v, want %s", got, err, tc.want)
			}
		})
	}
}

// The usage read re-evaluates the snapshot it reads: a newer snapshot that can
// no longer serve, or whose window renews at another time, gives no reading.
func TestEqualRenewalUsageReadMatchesEvaluation(t *testing.T) {
	s, p, auths, now := equalRenewalFixture(t, 5*24*time.Hour, 5*24*time.Hour+10*time.Minute, 40, 10)
	b, deadline := auths[1], now.Add(5*24*time.Hour+10*time.Minute)
	if used, ok := s.equalRenewalUsed(b, "gpt-5", deadline, now); !ok || used != 10 {
		t.Fatalf("plain reading: %v %v", used, ok)
	}
	snapshot := p.snapshots["b"]
	snapshot.Eligible = false
	p.snapshots["b"] = snapshot
	if used, ok := s.equalRenewalUsed(b, "gpt-5", deadline, now); ok {
		t.Fatalf("reading from a snapshot that cannot serve: %v", used)
	}
	snapshot.Eligible = true
	snapshot.Buckets = append(snapshot.Buckets[:0:0], snapshot.Buckets...)
	snapshot.Buckets[0].ResetAt = deadline.Add(time.Minute)
	p.snapshots["b"] = snapshot
	if used, ok := s.equalRenewalUsed(b, "gpt-5", deadline, now); ok {
		t.Fatalf("reading from a window that renews at another time: %v", used)
	}
}

// Once use is within two points, session IDs split the burst deterministically.
func TestEqualRenewalsSplitABurstBySessionID(t *testing.T) {
	const renewA = 5*24*time.Hour + 10*time.Hour + 40*time.Minute
	s, p, auths, _ := equalRenewalFixture(t, renewA, renewA+5*time.Hour+20*time.Minute, 55, 53)
	ranker := &deadlineRankingSelector{owner: s}
	seen := map[string]int{}
	for i := range 16 {
		opts := cliproxyexecutor.Options{Headers: http.Header{"Session_id": []string{"burst-" + string(rune('a'+i))}}, OriginalRequest: []byte(`{"input":"hello"}`), Metadata: map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "client-1"}}
		got, err := s.Pick(context.Background(), "codex", "gpt-5", opts, auths)
		if err != nil {
			t.Fatal(err)
		}
		again, err := ranker.Pick(context.Background(), "codex", "gpt-5", opts, auths)
		if err != nil || again.ID != got.ID {
			t.Fatalf("session %d mapped to %v then %v (%v)", i, got.ID, again, err)
		}
		seen[got.ID]++
		// Rank without affinity to check that a narrower live slack takes
		// effect even for IDs whose hash would have chosen A.
		p.settings.EqualRenewal.SlackPoints = 1.5
		if next, err := ranker.Pick(context.Background(), "codex", "gpt-5", opts, auths); err != nil || next.ID != "b" {
			t.Fatalf("narrow slack: got %v err %v, want b", next, err)
		}
		p.settings.EqualRenewal.SlackPoints = 2
	}
	if seen["a"] == 0 || seen["b"] == 0 {
		t.Fatalf("burst not split: %v", seen)
	}
}

// Inconsistent evidence on any group member, including one between the
// earliest account and a later one, keeps the earliest-deadline choice.
func TestEqualRenewalsNeedConsistentEvidenceForTheWholeGroup(t *testing.T) {
	threeAccounts := func(t *testing.T) (*EarliestDeadlineSelector, *policyTestSource, []*Auth, time.Time) {
		s, p, auths, now := equalRenewalFixture(t, 5*24*time.Hour, 5*24*time.Hour+7*time.Hour, 40, 30)
		c := p.snapshots["b"]
		c.Identity.CredentialID, c.Identity.AccountID, c.Identity.WorkspaceID = "c", "account-c", "workspace-c"
		c.Buckets = append(c.Buckets[:0:0], c.Buckets...)
		c.Buckets[0].ResetAt = now.Add(5*24*time.Hour + 10*time.Hour)
		c.Buckets[0].UsedPercent = 10
		p.snapshots["c"] = c
		return s, p, append(auths, &Auth{ID: "c", Provider: "codex"}), now
	}
	t.Run("all consistent", func(t *testing.T) {
		s, _, auths, _ := threeAccounts(t)
		if got, err := s.Pick(context.Background(), "codex", "gpt-5", cliproxyexecutor.Options{}, auths); err != nil || got.ID != "c" {
			t.Fatalf("got %v %v, want c", got, err)
		}
	})
	t.Run("window starts at the first renewal", func(t *testing.T) {
		s, p, auths, now := threeAccounts(t)
		// Both adjacent gaps are seven hours, but C renews 14 hours after A.
		p.snapshots["c"].Buckets[0].ResetAt = now.Add(5*24*time.Hour + 14*time.Hour)
		if got, err := s.Pick(context.Background(), "codex", "gpt-5", cliproxyexecutor.Options{}, auths); err != nil || got.ID != "b" {
			t.Fatalf("got %v %v, want b", got, err)
		}
	})
	t.Run("middle account inventory incomplete", func(t *testing.T) {
		s, p, auths, _ := threeAccounts(t)
		b := p.snapshots["b"]
		b.InventoryComplete = false
		p.snapshots["b"] = b
		if got, err := s.Pick(context.Background(), "codex", "gpt-5", cliproxyexecutor.Options{}, auths); err != nil || got.ID != "a" {
			t.Fatalf("skipped an account with incomplete saved-reset inventory: %v %v", got, err)
		}
	})
	t.Run("middle account inventory stale", func(t *testing.T) {
		s, p, auths, now := threeAccounts(t)
		b := p.snapshots["b"]
		b.InventoryObservedAt = now.Add(-time.Hour)
		p.snapshots["b"] = b
		if got, err := s.Pick(context.Background(), "codex", "gpt-5", cliproxyexecutor.Options{}, auths); err != nil || got.ID != "a" {
			t.Fatalf("skipped an account with stale saved-reset inventory: %v %v", got, err)
		}
	})
}

// flipSnapshotSource changes one account's snapshot from its flipAt-th read
// on, to land a change between ranking and the balancing recheck.
type flipSnapshotSource struct {
	*policyTestSource
	id            string
	calls, flipAt int
	flip          func(accountpolicy.Snapshot) accountpolicy.Snapshot
}

func (f *flipSnapshotSource) Snapshot(id string) (accountpolicy.Snapshot, bool) {
	snapshot, ok := f.policyTestSource.Snapshot(id)
	if id == f.id {
		f.calls++
		if f.flipAt > 0 && f.calls >= f.flipAt {
			snapshot = f.flip(snapshot)
		}
	}
	return snapshot, ok
}

// When the recheck finds that the earliest account can no longer serve, the
// selector ranks again from fresh evidence instead of returning it.
func TestEqualRenewalsRerankWhenTheWinnerChanges(t *testing.T) {
	pick := func(t *testing.T, flipAt int) (string, int) {
		_, p, auths, now := equalRenewalFixture(t, 5*24*time.Hour, 5*24*time.Hour+10*time.Minute, 10, 40)
		src := &flipSnapshotSource{policyTestSource: p, id: "a", flipAt: flipAt, flip: func(s accountpolicy.Snapshot) accountpolicy.Snapshot {
			s.Eligible = false
			return s
		}}
		s := NewEarliestDeadlineSelector(src, &FillFirstSelector{})
		s.now = func() time.Time { return now }
		t.Cleanup(s.Stop)
		got, err := s.Pick(context.Background(), "codex", "gpt-5", cliproxyexecutor.Options{}, auths)
		if err != nil {
			t.Fatal(err)
		}
		return got.ID, src.calls
	}
	// Learn how many reads of a a normal pick makes; the last is the recheck.
	id, reads := pick(t, 0)
	if id != "a" || reads < 2 {
		t.Fatalf("baseline picked %s with %d reads of a", id, reads)
	}
	if id, _ := pick(t, reads); id != "b" {
		t.Fatalf("returned the earliest account after its recheck showed it cannot serve: %s", id)
	}
}

// A model-specific weekly limit that also applies disables balancing: the
// ordinary window alone would hide that the model is nearly used up.
func TestEqualRenewalsSkipModelSpecificWeeklyLimits(t *testing.T) {
	s, p, auths, now := equalRenewalFixture(t, 5*24*time.Hour, 5*24*time.Hour+10*time.Minute, 40, 10)
	b := p.snapshots["b"]
	b.Buckets = append(b.Buckets[:0:0], b.Buckets...)
	b.Buckets = append(b.Buckets, accountpolicy.Bucket{Scope: "model", Model: "gpt-5", DurationSeconds: 604800, UsedPercent: 99, ObservedAt: now, ResetAt: b.Buckets[0].ResetAt})
	p.snapshots["b"] = b
	if got, err := s.Pick(context.Background(), "codex", "gpt-5", cliproxyexecutor.Options{}, auths); err != nil || got.ID != "a" {
		t.Fatalf("balanced onto an account whose model limit is nearly used up: %v %v", got, err)
	}
}

// recheckBlockSource blocks b and c from b's blockAt-th read on.
type recheckBlockSource struct {
	*policyTestSource
	reads, blockAt int
	blocked        bool
}

func (r *recheckBlockSource) Snapshot(id string) (accountpolicy.Snapshot, bool) {
	if id == "b" {
		r.reads++
		if r.blockAt > 0 && r.reads >= r.blockAt {
			r.blocked = true
		}
	}
	snapshot, ok := r.policyTestSource.Snapshot(id)
	if r.blocked && (id == "b" || id == "c") {
		blocked := false
		snapshot.Status, snapshot.Eligible = "quota_blocked", false
		snapshot.Buckets = []accountpolicy.Bucket{{Scope: "ordinary", DurationSeconds: 604800, UsedPercent: 100, Allowed: &blocked, ObservedAt: snapshot.Buckets[0].ObservedAt, ResetAt: snapshot.Buckets[0].ResetAt}}
	}
	return snapshot, ok
}

// If the recheck finds every allowance account blocked, the fresh ranking
// still considers the credit-backed account the first pass filtered out.
func TestEqualRenewalsRerankKeepsCreditBackedAccount(t *testing.T) {
	pick := func(t *testing.T, blockAt int) (*Auth, error, int) {
		_, p, _, now := deadlineFixture(t)
		enableCreditSpending(p)
		exhaustCreditAccount(p, now, 16000)
		b := p.snapshots["b"]
		b.Buckets[0].ResetAt, b.Buckets[0].UsedPercent = now.Add(5*24*time.Hour), 40
		p.snapshots["b"] = b
		c := b
		c.Identity.CredentialID, c.Identity.AccountID, c.Identity.WorkspaceID = "c", "account-c", "workspace-c"
		c.Buckets = []accountpolicy.Bucket{b.Buckets[0]}
		c.Buckets[0].ResetAt, c.Buckets[0].UsedPercent = now.Add(5*24*time.Hour+10*time.Minute), 10
		p.snapshots["c"] = c
		src := &recheckBlockSource{policyTestSource: p, blockAt: blockAt}
		s := NewEarliestDeadlineSelector(src, &FillFirstSelector{})
		s.now = func() time.Time { return now }
		t.Cleanup(s.Stop)
		auths := []*Auth{{ID: "a", Provider: "codex"}, {ID: "b", Provider: "codex"}, {ID: "c", Provider: "codex"}}
		got, err := s.Pick(context.Background(), "codex", "gpt-5", cliproxyexecutor.Options{}, auths)
		return got, err, src.reads
	}
	got, err, reads := pick(t, 0)
	if err != nil || got.ID != "c" || reads < 2 {
		t.Fatalf("baseline: %v %v after %d reads of b", got, err, reads)
	}
	if got, err, _ := pick(t, reads); err != nil || got.ID != "a" {
		t.Fatalf("credit-backed account lost after the recheck blocked both allowance accounts: %v %v", got, err)
	}
}
