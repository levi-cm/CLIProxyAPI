package ha_test

import (
	"context"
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

func tagged(value string) http.Header {
	h := http.Header{}
	h.Set(ha.EgressRefusedHeader, value)
	return h
}

func TestEgressRefusedRecognisesOnlyGatewayRefusals(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		message string
		headers http.Header
		want    bool
	}{
		{"connect reason phrase", 0, `Post "https://provider.invalid/v1": ` + ha.EgressRefusedReason, nil, true},
		{"gateway unreachable", 0, `Post "http://provider.invalid/v1": proxyconnect tcp: dial tcp 127.0.0.1:18080: connect: connection refused`, nil, true},
		{"gateway unreachable via proxyutil", 0, "dial HTTP proxy failed: dial tcp 127.0.0.1:18080: connect: connection refused", nil, true},
		{"connect refusal via proxyutil", 0, "proxy CONNECT returned status 503 " + ha.EgressRefusedReason, nil, true},
		{"tagged 503", http.StatusServiceUnavailable, "", tagged("1"), true},
		{"other transport error", 0, "read: connection reset by peer", nil, false},
		{"untagged 503", http.StatusServiceUnavailable, ha.EgressRefusedReason, nil, false},
		{"tag with another value", http.StatusServiceUnavailable, "", tagged("yes"), false},
		{"tagged 403", http.StatusForbidden, "", tagged("1"), false},
		{"reason phrase in a 403 body", http.StatusForbidden, ha.EgressRefusedReason, nil, false},
		{"old gateway 403", http.StatusForbidden, "egress refused", nil, false},
	} {
		if got := ha.EgressRefused(tc.status, tc.message, tc.headers); got != tc.want {
			t.Errorf("%s: EgressRefused = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestSkipFailedResultOffWithoutHA(t *testing.T) {
	prev := ha.Default()
	ha.SetDefault(nil)
	t.Cleanup(func() { ha.SetDefault(prev) })
	if ha.SkipFailedResult(context.Background(), 0, ha.EgressRefusedReason, nil) {
		t.Fatal("HA mode off must keep upstream accounting")
	}
	if ha.RefreshRefused(context.Background()) {
		t.Fatal("HA mode off must not refuse refreshes")
	}
}

func TestSkipFailedResultOnWriter(t *testing.T) {
	client, _ := defaultWriter(t, ha.ModeEnforce, time.Minute)
	admission, err := client.Admit(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer admission.Done()
	ctx := admission.Context()

	if !ha.SkipFailedResult(ctx, 0, ha.EgressRefusedReason, nil) {
		t.Fatal("egress refusal counted against the credential")
	}
	if !admission.NotAdmitted() {
		t.Fatal("refused request not reported as not admitted")
	}
	if ha.SkipFailedResult(ctx, http.StatusForbidden, "forbidden", nil) {
		t.Fatal("provider 403 on a writer skipped")
	}
	if admission.NotAdmitted() {
		t.Fatal("request that reached a provider reported as not admitted")
	}
}

func TestSkipFailedResultWithoutAuthority(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode ha.Mode
		d    time.Duration
		want bool
	}{
		{"standby", ha.ModeEnforce, 0, true},
		{"writer inside the refresh margin", ha.ModeEnforce, time.Second, true},
		{"observe mode standby", ha.ModeObserve, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defaultWriter(t, tc.mode, tc.d)
			if got := ha.SkipFailedResult(context.Background(), http.StatusForbidden, "forbidden", nil); got != tc.want {
				t.Fatalf("SkipFailedResult = %v, want %v", got, tc.want)
			}
		})
	}
}

// Work admitted under a grant stays skipped after a fence even when the node
// regains authority before its result is recorded.
func TestSkipFailedResultForFencedAdmission(t *testing.T) {
	client, clock := defaultWriter(t, ha.ModeEnforce, time.Minute)
	admission, err := client.Admit(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer admission.Done()
	if !ha.SkipFailedResult(admission.Context(), 0, ha.EgressRefusedReason, nil) {
		t.Fatal("egress refusal counted")
	}
	client.ApplyAuthority(ha.Authority{Seq: 2, Role: ha.RoleStandby, Incarnation: 1, Admission: "closed"})
	client.ApplyAuthority(hatest.WriterAuthority(clock, 3, 2, time.Minute))
	if !client.MayRefresh() {
		t.Fatal("authority not regained")
	}
	if !ha.SkipFailedResult(admission.Context(), http.StatusForbidden, "forbidden", nil) {
		t.Fatal("failure of fenced work counted")
	}
	if admission.NotAdmitted() {
		t.Fatal("fenced request reported as not admitted")
	}
}

// A Gate R refusal skips exactly the failure that prompted the refresh, even
// when authority returns before the result is recorded.
func TestRefreshRefusedSkipsPromptingFailureOnce(t *testing.T) {
	client, clock := defaultWriter(t, ha.ModeEnforce, time.Minute)
	admission, err := client.Admit(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer admission.Done()
	ctx := admission.Context()
	if ha.RefreshRefused(ctx) {
		t.Fatal("writer with margin refused")
	}

	clock.Advance(59 * time.Second)
	if !ha.RefreshRefused(ctx) {
		t.Fatal("writer inside the refresh margin allowed to refresh")
	}
	client.ApplyAuthority(hatest.WriterAuthority(clock, 2, 1, time.Minute))
	if !ha.SkipFailedResult(ctx, http.StatusUnauthorized, "unauthorized", nil) {
		t.Fatal("401 whose refresh Gate R refused was counted")
	}
	if ha.SkipFailedResult(ctx, http.StatusUnauthorized, "unauthorized", nil) {
		t.Fatal("Gate R refusal skipped a later failure")
	}
	if admission.NotAdmitted() {
		t.Fatal("a 401 reached a provider")
	}
}

func TestWithAdmissionFrom(t *testing.T) {
	client, _ := defaultWriter(t, ha.ModeEnforce, time.Minute)
	admission, err := client.Admit(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer admission.Done()
	base := context.Background()
	if got := ha.WithAdmissionFrom(base, context.Background()); got != base {
		t.Fatal("context without an admission changed")
	}
	if got := ha.WithAdmissionFrom(base, nil); got != base {
		t.Fatal("nil request context changed the execution context")
	}
	exec := ha.WithAdmissionFrom(base, admission.Context())
	if !ha.SkipFailedResult(exec, 0, ha.EgressRefusedReason, nil) || !admission.NotAdmitted() {
		t.Fatal("execution context does not carry the admission")
	}
	if exec.Err() != nil {
		t.Fatal("execution context took the admission's cancellation")
	}
}
