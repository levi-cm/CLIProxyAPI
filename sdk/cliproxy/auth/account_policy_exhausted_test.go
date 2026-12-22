package auth

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/accountpolicy"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// exhaust gives an account the snapshot Codex discovery records when the
// weekly allowance is used up: quota_blocked, ineligible, and one aggregate
// Allowed flag copied onto both the five-hour and the weekly window.
func exhaust(p *policyTestSource, id string, renewal time.Time) {
	exhaustWindows(p, id, 40, renewal.Add(-6*24*time.Hour), 100, renewal)
}

func exhaustWindows(p *policyTestSource, id string, shortUsed float64, shortReset time.Time, weeklyUsed float64, weeklyReset time.Time) {
	snapshot := p.snapshots[id]
	blocked := false
	snapshot.Status, snapshot.Eligible = "quota_blocked", false
	snapshot.Buckets = []accountpolicy.Bucket{
		{Scope: "ordinary", DurationSeconds: 18000, UsedPercent: shortUsed, Allowed: &blocked, ObservedAt: snapshot.ObservedAt, ResetAt: shortReset, Limit: "rate_limit"},
		{Scope: "ordinary", DurationSeconds: 604800, UsedPercent: weeklyUsed, Allowed: &blocked, ObservedAt: snapshot.ObservedAt, ResetAt: weeklyReset, Limit: "rate_limit"},
	}
	p.snapshots[id] = snapshot
}

func policyRefusal(t *testing.T, err error) *Error {
	t.Helper()
	var refusal *Error
	if !errors.As(err, &refusal) || refusal == nil {
		t.Fatalf("no policy refusal: %v", err)
	}
	if refusal.Code != "account_policy_unavailable" || statusCodeFromError(err) != http.StatusServiceUnavailable {
		t.Fatalf("code or status changed: %+v status %d", refusal, statusCodeFromError(err))
	}
	return refusal
}

// With every account out of allowance the refusal names the earliest renewal
// and gives it as Retry-After, keeping the code and status callers match on.
func TestExhaustedRefusalNamesTheRenewal(t *testing.T) {
	s, p, auths, now := deadlineFixture(t)
	exhaust(p, "a", now.Add(5*time.Hour+30*time.Second))
	exhaust(p, "b", now.Add(26*time.Hour))
	_, err := s.Pick(context.Background(), "codex", "gpt-5", cliproxyexecutor.Options{}, auths)
	refusal := policyRefusal(t, err)
	if !strings.Contains(refusal.Message, "no account has allowance left until 2026-10-04 17:00:30 UTC") || strings.Contains(refusal.Message, "new conversation") {
		t.Fatalf("message: %q", refusal.Message)
	}
	if got := SafeResponseHeaders(err).Get("Retry-After"); got != "18030" {
		t.Fatalf("Retry-After %q, want 18030", got)
	}
}

// A conversation pinned to its account gets that account's own renewal, even
// when another account renews earlier.
func TestExhaustedPinnedOwnerGetsItsOwnRenewal(t *testing.T) {
	s, p, auths, now := deadlineFixture(t)
	exhaust(p, "a", now.Add(5*time.Hour))
	exhaust(p, "b", now.Add(26*time.Hour))
	opts := cliproxyexecutor.Options{
		OriginalRequest: []byte(`{"input":[{"type":"reasoning","encrypted_content":"opaque"}]}`),
		Metadata:        map[string]any{cliproxyexecutor.PinnedAuthMetadataKey: "b"},
	}
	_, err := s.Pick(context.Background(), "codex", "gpt-5", opts, auths)
	refusal := policyRefusal(t, err)
	for _, want := range []string{"this conversation's account has no allowance left until 2026-10-05 14:00:00 UTC", "start a new conversation", "any account that has allowance"} {
		if !strings.Contains(refusal.Message, want) {
			t.Fatalf("message %q lacks %q", refusal.Message, want)
		}
	}
	if got := SafeResponseHeaders(err).Get("Retry-After"); got != "93600" {
		t.Fatalf("Retry-After %q, want the owner's 93600", got)
	}
	if !IsAllowanceExhaustedError(err) {
		t.Fatal("not marked as allowance exhaustion")
	}
}

// Without a verified owner a continuation gets no owner-specific claim: only
// the first renewal among the accounts that could serve it.
func TestExhaustedContinuationWithUnknownOwnerStaysGeneral(t *testing.T) {
	s, p, auths, now := deadlineFixture(t)
	exhaust(p, "a", now.Add(5*time.Hour))
	exhaust(p, "b", now.Add(26*time.Hour))
	opts := cliproxyexecutor.Options{OriginalRequest: []byte(`{"input":[{"type":"reasoning","encrypted_content":"opaque"}]}`)}
	_, err := s.Pick(context.Background(), "codex", "gpt-5", opts, auths)
	refusal := policyRefusal(t, err)
	if !strings.Contains(refusal.Message, "no account that can serve this conversation has allowance left; the earliest renewal among them is 2026-10-04 17:00:00 UTC, but this conversation's own account may renew later") || strings.Contains(refusal.Message, "this conversation's account") {
		t.Fatalf("message: %q", refusal.Message)
	}
	if got := SafeResponseHeaders(err).Get("Retry-After"); got != "18000" {
		t.Fatalf("Retry-After %q, want 18000", got)
	}
}

// A zero-weight account, which the weighted fallback never selects, neither
// supplies the renewal nor suppresses it.
func TestExhaustedRenewalIgnoresZeroWeightAccounts(t *testing.T) {
	s, p, auths, now := deadlineFixture(t)
	p.settings.Fallback = "weighted-round-robin"
	exhaust(p, "a", now.Add(time.Hour))
	exhaust(p, "b", now.Add(26*time.Hour))
	auths[0].Attributes = map[string]string{AttributeWeight: "0"}
	_, err := s.Pick(context.Background(), "codex", "gpt-5", cliproxyexecutor.Options{}, auths)
	if got := SafeResponseHeaders(err).Get("Retry-After"); got != "93600" {
		t.Fatalf("Retry-After %q, want b's 93600 (a has weight 0)", got)
	}
}

// A full five-hour window with weekly allowance left gives the five-hour
// renewal, not the weekly one the aggregate Allowed flag would suggest.
func TestExhaustedShortWindowGivesItsOwnRenewal(t *testing.T) {
	s, p, auths, now := deadlineFixture(t)
	exhaustWindows(p, "a", 100, now.Add(2*time.Hour), 20, now.Add(5*24*time.Hour))
	exhaustWindows(p, "b", 100, now.Add(3*time.Hour), 20, now.Add(6*24*time.Hour))
	_, err := s.Pick(context.Background(), "codex", "gpt-5", cliproxyexecutor.Options{}, auths)
	refusal := policyRefusal(t, err)
	if !strings.Contains(refusal.Message, "until 2026-10-04 14:00:00 UTC") {
		t.Fatalf("message: %q", refusal.Message)
	}
	if got := SafeResponseHeaders(err).Get("Retry-After"); got != "7200" {
		t.Fatalf("Retry-After %q, want the five-hour 7200", got)
	}
}

// Any account refused for another reason, or a used-up window without a known
// future renewal, keeps the generic refusal without a retry time.
func TestOtherRefusalsStayGeneric(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(p *policyTestSource, now time.Time)
	}{
		{"one account on hold", func(p *policyTestSource, now time.Time) {
			exhaust(p, "a", now.Add(time.Hour))
			p.settings.Accounts["b"] = accountpolicy.AccountControl{Hold: true}
		}},
		{"renewal unknown", func(p *policyTestSource, now time.Time) {
			exhaust(p, "a", now.Add(time.Hour))
			exhaust(p, "b", time.Time{})
		}},
		{"stale snapshot with a future renewal", func(p *policyTestSource, now time.Time) {
			exhaust(p, "a", now.Add(time.Hour))
			exhaust(p, "b", now.Add(2*time.Hour))
			b := p.snapshots["b"]
			b.ObservedAt = now.Add(-time.Hour)
			for i := range b.Buckets {
				b.Buckets[i].ObservedAt = b.ObservedAt
			}
			p.snapshots["b"] = b
		}},
		{"denied without a full window", func(p *policyTestSource, now time.Time) {
			exhaust(p, "a", now.Add(time.Hour))
			exhaustWindows(p, "b", 90, now.Add(time.Hour), 95, now.Add(2*time.Hour))
		}},
		{"model limit denied without a full window", func(p *policyTestSource, now time.Time) {
			exhaust(p, "a", now.Add(time.Hour))
			// The ordinary five-hour window is full, but the gpt-5 limit is also
			// denied with no full window: its renewal is unknown.
			exhaustWindows(p, "b", 100, now.Add(2*time.Hour), 20, now.Add(5*24*time.Hour))
			b := p.snapshots["b"]
			denied := false
			b.Buckets = append(b.Buckets, accountpolicy.Bucket{Scope: "model", Model: "gpt-5", DurationSeconds: 604800, UsedPercent: 50, Allowed: &denied, ObservedAt: b.ObservedAt, ResetAt: now.Add(3 * 24 * time.Hour), Limit: "additional:gpt-5"})
			p.snapshots["b"] = b
		}},
		{"two named limits share scope and model", func(p *policyTestSource, now time.Time) {
			exhaust(p, "a", now.Add(time.Hour))
			exhaust(p, "b", now.Add(2*time.Hour))
			// One gpt-5 limit is full; another with the same scope and model is
			// denied at 50%, so its renewal is unknown.
			b := p.snapshots["b"]
			denied := false
			b.Buckets = append(b.Buckets,
				accountpolicy.Bucket{Scope: "model", Model: "gpt-5", DurationSeconds: 604800, UsedPercent: 100, Allowed: &denied, ObservedAt: b.ObservedAt, ResetAt: now.Add(3 * time.Hour), Limit: "additional:gpt-5-weekly"},
				accountpolicy.Bucket{Scope: "model", Model: "gpt-5", DurationSeconds: 604800, UsedPercent: 50, Allowed: &denied, ObservedAt: b.ObservedAt, ResetAt: now.Add(4 * time.Hour), Limit: "additional:gpt-5-burst"})
			p.snapshots["b"] = b
		}},
		{"two limits with the same name", func(p *policyTestSource, now time.Time) {
			exhaust(p, "a", now.Add(time.Hour))
			exhaust(p, "b", now.Add(2*time.Hour))
			// Discovery keeps same-named entries apart by position: the full one
			// cannot explain the other's denial.
			b := p.snapshots["b"]
			denied := false
			b.Buckets = append(b.Buckets,
				accountpolicy.Bucket{Scope: "model", Model: "gpt-5", DurationSeconds: 604800, UsedPercent: 100, Allowed: &denied, ObservedAt: b.ObservedAt, ResetAt: now.Add(3 * time.Hour), Limit: "additional:0:Model allowance"},
				accountpolicy.Bucket{Scope: "model", Model: "gpt-5", DurationSeconds: 604800, UsedPercent: 50, Allowed: &denied, ObservedAt: b.ObservedAt, ResetAt: now.Add(4 * time.Hour), Limit: "additional:1:Model allowance"})
			p.snapshots["b"] = b
		}},
		{"window without a limit name", func(p *policyTestSource, now time.Time) {
			exhaust(p, "a", now.Add(time.Hour))
			exhaust(p, "b", now.Add(2*time.Hour))
			b := p.snapshots["b"]
			for i := range b.Buckets {
				b.Buckets[i].Limit = ""
			}
			p.snapshots["b"] = b
		}},
		{"snapshot reports an error", func(p *policyTestSource, now time.Time) {
			exhaust(p, "a", now.Add(time.Hour))
			exhaust(p, "b", now.Add(2*time.Hour))
			b := p.snapshots["b"]
			b.LastError = "usage read failed"
			p.snapshots["b"] = b
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, p, auths, now := deadlineFixture(t)
			tc.setup(p, now)
			_, err := s.Pick(context.Background(), "codex", "gpt-5", cliproxyexecutor.Options{}, auths)
			refusal := policyRefusal(t, err)
			if refusal.Message != "no account satisfies account policy" {
				t.Fatalf("message: %q", refusal.Message)
			}
			if got := SafeResponseHeaders(err).Get("Retry-After"); got != "" {
				t.Fatalf("Retry-After %q on a generic refusal", got)
			}
		})
	}
}
