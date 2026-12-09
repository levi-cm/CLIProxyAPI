package ha_test

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/ha"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/ha/hatest"
)

// defaultWriter installs a default client in mode holding writer authority for d.
func defaultWriter(t *testing.T, mode ha.Mode, d time.Duration) (*ha.Client, *hatest.FakeClock) {
	t.Helper()
	clock := hatest.NewFakeClock()
	client := ha.New(ha.Options{Mode: mode, Clock: clock})
	if d > 0 {
		client.ApplyAuthority(hatest.WriterAuthority(clock, 1, 1, d))
	}
	prev := ha.Default()
	ha.SetDefault(client)
	t.Cleanup(func() { ha.SetDefault(prev) })
	return client, clock
}

// refusedAttempt starts an upstream attempt in ctx that the egress gateway
// refused, as the transport hooks report it.
func refusedAttempt(ctx context.Context) context.Context {
	ctx = ha.WithEgressAttempt(ctx)
	ha.NoteProxyConnect(ctx, ha.DefaultEgressGateway, nil)
	return ctx
}

func admit(t *testing.T, client *ha.Client) *ha.Admission {
	t.Helper()
	admission, err := client.Admit(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admission.Done)
	return admission
}

func TestSkipResultOffWithoutHA(t *testing.T) {
	prev := ha.Default()
	ha.SetDefault(nil)
	t.Cleanup(func() { ha.SetDefault(prev) })
	ctx := context.Background()
	if ha.WithEgressAttempt(ctx) != ctx {
		t.Fatal("HA mode off must not change attempt contexts")
	}
	if ha.SkipResult(refusedAttempt(ctx), false, 0, nil) {
		t.Fatal("HA mode off must keep upstream accounting")
	}
	if ha.RefreshRefused(ctx) {
		t.Fatal("HA mode off must not refuse refreshes")
	}
}

func TestSkipResultOnWriter(t *testing.T) {
	client, _ := defaultWriter(t, ha.ModeEnforce, time.Minute)
	admission := admit(t, client)
	ctx := admission.Context()

	if !ha.SkipResult(refusedAttempt(ctx), false, 0, nil) {
		t.Fatal("egress refusal counted against the credential")
	}
	if !admission.NotAdmitted() {
		t.Fatal("refused request not reported as not admitted")
	}
	if ha.SkipResult(ha.WithEgressAttempt(ctx), false, http.StatusForbidden, nil) {
		t.Fatal("provider 403 on a writer skipped")
	}
	if admission.NotAdmitted() {
		t.Fatal("request that reached a provider reported as not admitted")
	}
}

// Finding 2: every outcome that reached a provider is recorded, not only a
// failure, so a later error answer is never turned into a replayable 503.
func TestSkipResultRecordsReachedOnEveryOutcome(t *testing.T) {
	client, _ := defaultWriter(t, ha.ModeEnforce, time.Minute)
	for _, success := range []bool{true, false} {
		admission := admit(t, client)
		ctx := admission.Context()
		ha.SkipResult(refusedAttempt(ctx), false, 0, nil)
		if ha.SkipResult(ha.WithEgressAttempt(ctx), success, http.StatusOK, nil) {
			t.Fatalf("success=%v: result on a writer skipped", success)
		}
		if admission.NotAdmitted() {
			t.Fatalf("success=%v: request that reached a provider reported as not admitted", success)
		}
	}
}

// Finding 5: Gate R's refresh margin does not apply to results. Results are
// skipped only without authority or when authority changed since admission.
func TestSkipResultWithoutAuthority(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode ha.Mode
		d    time.Duration
		want bool
	}{
		{"standby", ha.ModeEnforce, 0, true},
		{"writer inside the refresh margin", ha.ModeEnforce, time.Second, false},
		{"observe mode standby", ha.ModeObserve, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defaultWriter(t, tc.mode, tc.d)
			if got := ha.SkipResult(context.Background(), false, http.StatusForbidden, nil); got != tc.want {
				t.Fatalf("SkipResult = %v, want %v", got, tc.want)
			}
		})
	}
}

// Work admitted under one incarnation is skipped once this node holds
// another, even if it never saw a fence in between.
func TestSkipResultAfterIncarnationChange(t *testing.T) {
	client, clock := defaultWriter(t, ha.ModeEnforce, time.Minute)
	admission := admit(t, client)
	client.ApplyAuthority(hatest.WriterAuthority(clock, 2, 2, time.Minute))
	if !client.MayRefresh() {
		t.Fatal("new incarnation not writer")
	}
	if !ha.SkipResult(admission.Context(), false, http.StatusForbidden, nil) {
		t.Fatal("failure from an older incarnation counted")
	}
}

// Finding 6: work admitted under a grant stays skipped after a fence, success
// included, even when the node regains authority before its result is
// recorded.
func TestSkipResultForFencedAdmission(t *testing.T) {
	client, clock := defaultWriter(t, ha.ModeEnforce, time.Minute)
	admission := admit(t, client)
	if !ha.SkipResult(refusedAttempt(admission.Context()), false, 0, nil) {
		t.Fatal("egress refusal counted")
	}
	client.ApplyAuthority(ha.Authority{Seq: 2, Role: ha.RoleStandby, Incarnation: 1, Admission: "closed"})
	client.ApplyAuthority(hatest.WriterAuthority(clock, 3, 1, time.Minute))
	if !client.MayRefresh() {
		t.Fatal("authority not regained")
	}
	for _, success := range []bool{true, false} {
		if !ha.SkipResult(admission.Context(), success, http.StatusOK, nil) {
			t.Fatalf("success=%v: result of fenced work counted", success)
		}
	}
	if admission.NotAdmitted() {
		t.Fatal("fenced request reported as not admitted")
	}
}

// A Gate R refusal skips exactly the failure that prompted the refresh, even
// when authority returns before the result is recorded.
func TestRefreshRefusedSkipsPromptingFailureOnce(t *testing.T) {
	client, clock := defaultWriter(t, ha.ModeEnforce, time.Minute)
	ctx := admit(t, client).Context()
	if ha.RefreshRefused(ctx) {
		t.Fatal("writer with margin refused")
	}

	clock.Advance(59 * time.Second)
	if !ha.RefreshRefused(ctx) {
		t.Fatal("writer inside the refresh margin allowed to refresh")
	}
	client.ApplyAuthority(hatest.WriterAuthority(clock, 2, 1, time.Minute))
	if !ha.SkipResult(ctx, false, http.StatusUnauthorized, nil) {
		t.Fatal("401 whose refresh Gate R refused was counted")
	}
	if ha.SkipResult(ctx, false, http.StatusUnauthorized, nil) {
		t.Fatal("Gate R refusal skipped a later failure")
	}
}

// Finding 4: a refresh the egress gateway refused marks the failure that
// prompted it, like a Gate R refusal.
func TestNoteRefreshErrorSkipsPromptingFailure(t *testing.T) {
	client, _ := defaultWriter(t, ha.ModeEnforce, time.Minute)
	ctx := admit(t, client).Context()
	ha.NoteRefreshError(ctx, errors.New("token endpoint said no"))
	if ha.SkipResult(ctx, false, http.StatusUnauthorized, nil) {
		t.Fatal("a refresh the issuer refused skipped the 401")
	}
	ha.NoteRefreshError(ctx, ha.ErrNotWriter)
	if !ha.SkipResult(ctx, false, http.StatusUnauthorized, nil) {
		t.Fatal("401 whose refresh the gateway refused was counted")
	}
}

func TestWithAdmissionFrom(t *testing.T) {
	client, _ := defaultWriter(t, ha.ModeEnforce, time.Minute)
	admission := admit(t, client)
	base := context.Background()
	if got := ha.WithAdmissionFrom(base, context.Background()); got != base {
		t.Fatal("context without an admission changed")
	}
	if got := ha.WithAdmissionFrom(base, nil); got != base {
		t.Fatal("nil request context changed the execution context")
	}
	exec := ha.WithAdmissionFrom(base, admission.Context())
	if !ha.SkipResult(refusedAttempt(exec), false, 0, nil) || !admission.NotAdmitted() {
		t.Fatal("execution context does not carry the admission")
	}
	if exec.Err() != nil {
		t.Fatal("execution context took the admission's cancellation")
	}
}
