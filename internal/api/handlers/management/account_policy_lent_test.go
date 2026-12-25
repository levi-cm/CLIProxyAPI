package management

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/accountpolicy"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// lentTestRouter serves the policy API with a Codex account "a" and two Claude
// accounts, "friend" and "own", on a Sunday in UTC.
func lentTestRouter(t *testing.T) (*gin.Engine, *accountpolicy.Service) {
	t.Helper()
	t.Setenv("MANAGEMENT_PASSWORD", "operator-test")
	now := time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)
	settings := accountpolicy.DefaultSettings()
	settings.Enabled, settings.StateDir, settings.TimeZone = true, t.TempDir(), "UTC"
	manager := coreauth.NewManager(nil, nil, nil)
	service, err := accountpolicy.NewService(accountpolicy.Options{Settings: settings, Provider: policyFixtureProvider{}, Now: func() time.Time { return now }, IsIdle: func(string) bool { return true },
		Accounts: func() []accountpolicy.Identity {
			return []accountpolicy.Identity{{CredentialID: "a", AccountID: "upstream-a", WorkspaceID: "workspace-a", Provider: "codex"}}
		},
		AccountEmails: func() map[string]string { return map[string]string{"friend": "friend@example.com"} }})
	if err != nil {
		t.Fatal(err)
	}
	selector := coreauth.NewEarliestDeadlineSelector(service, &coreauth.FillFirstSelector{}, func() time.Time { return now })
	t.Cleanup(selector.Stop)
	manager.SetSelector(selector)
	reset := strconv.FormatInt(now.Add(4*24*time.Hour).Unix(), 10)
	for _, a := range []*coreauth.Auth{
		{ID: "a", Provider: "codex"},
		{ID: "own", Provider: "claude", Metadata: map[string]any{"email": "own@example.com"}},
		{ID: "friend", Provider: "claude", Metadata: map[string]any{"email": "Friend@Example.com"}, Quota: coreauth.QuotaState{ObservedAt: now, Signals: map[string]string{
			"Anthropic-Ratelimit-Unified-7d-Reset": reset, "Anthropic-Ratelimit-Unified-7d-Utilization": "0.20",
			"Anthropic-Ratelimit-Unified-7d_oi-Reset": reset, "Anthropic-Ratelimit-Unified-7d_oi-Utilization": "0.70",
		}}},
	} {
		if _, err = manager.Register(context.Background(), a); err != nil {
			t.Fatal(err)
		}
	}
	h := NewHandler(&config.Config{}, "", manager)
	h.SetAccountPolicy(service)
	r := gin.New()
	g := r.Group("/v8/management/account-policy", h.AccountPolicyMiddleware())
	g.GET("/accounts", h.GetAccountPolicyAccounts)
	g.PATCH("/settings", h.PatchAccountPolicySettings)
	return r, service
}

func TestAccountPolicyLentSettings(t *testing.T) {
	r, service := lentTestRouter(t)
	patch := func(want int, body string) {
		t.Helper()
		if w := policyRequest(r, http.MethodPatch, "/settings", body, "operator-test"); w.Code != want {
			t.Fatalf("%s: %d %s", body, w.Code, w.Body.String())
		}
	}
	patch(200, `{"accounts":{"a":{"reserve_percent":25}}}`)
	patch(200, `{"accounts":{"a":{"lent_profile":"partner"}}}`)
	if c := service.Settings().Accounts["a"]; c.LentProfile != "partner" || c.ReservePercent != 25 {
		t.Fatalf("control = %+v, want the profile and the kept fixed reserve", c)
	}
	// A profile is patched field by field, on top of the shipped values.
	patch(200, `{"lent_profiles":{"friend":{"always_percent":20}}}`)
	patch(200, `{"lent_profiles":{"friend":{"max_parallel":3},"family":{"always_percent":40}}}`)
	profiles := service.Settings().EffectiveLentProfiles()
	if f := profiles["friend"]; f.AlwaysPercent != 20 || f.MaxParallel != 3 || f.PerWorkdayPercent != 7 || f.FloorPercent != 5 {
		t.Fatalf("friend = %+v", f)
	}
	if f := profiles["family"]; f.AlwaysPercent != 40 || f.FiveHourPercent != 50 || f.FloorPercent != 5 {
		t.Fatalf("family = %+v, want the strict shipped values below its own", f)
	}
	patch(200, `{"lent_profiles":{"friend":null}}`)
	if f := service.Settings().EffectiveLentProfiles()["friend"]; f.AlwaysPercent != 15 {
		t.Fatalf("friend = %+v, want the shipped values again", f)
	}
	patch(200, `{"lent_emails":{" New.Friend@Example.com ":"friend","two@example.com":"family"}}`)
	patch(200, `{"lent_emails":{"new.friend@example.com":""}}`)
	if emails := service.Settings().LentEmails; len(emails) != 1 || emails["two@example.com"] != "family" {
		t.Fatalf("emails = %v", emails)
	}

	before := service.Settings()
	for _, body := range []string{
		`{"accounts":{"a":{"lent_profile":"unknown"}}}`,
		`{"lent_profiles":{"family":null}}`, // still used by an address
		`{"lent_profiles":{"friend":{"floor_percent":60}}}`,
		`{"lent_profiles":{"friend":{"alway_percent":10}}}`,
		`{"lent_profiles":{"none":{"always_percent":10}}}`,
		`{"lent_profiles":[]}`,
		`{"lent_emails":{"no-address":"friend"}}`,
		`{"lent_emails":{"x@example.com":"unknown"}}`,
		`{"holiday_region":"DE-BE"}`,
		`{"accounts":{"a":{"paused_until":"2030-01-01T00:00:00Z"}}}`,
		`{"accounts":{"own":{"paused_until":"2026-10-04T14:00:00Z"}}}`, // would do nothing
	} {
		patch(400, body)
	}
	after := service.Settings()
	if b, a := mustJSON(t, before), mustJSON(t, after); b != a {
		t.Fatalf("a rejected patch changed the settings:\n%s\n%s", b, a)
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestAccountPolicyShowsLentAccounts(t *testing.T) {
	r, _ := lentTestRouter(t)
	for _, body := range []string{
		`{"lent_emails":{"friend@example.com":"friend"}}`,
		`{"accounts":{"a":{"lent_profile":"partner"},"friend":{"use_more_until":"2026-10-04T14:00:00Z"}}}`,
	} {
		if w := policyRequest(r, http.MethodPatch, "/settings", body, "operator-test"); w.Code != 200 {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	read := func() map[string]lentAccountStatus {
		t.Helper()
		w := policyRequest(r, http.MethodGet, "/accounts", "", "operator-test")
		var body struct {
			Lent struct {
				Profiles map[string]accountpolicy.LentProfile
				Accounts map[string]lentAccountStatus
			}
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != 200 {
			t.Fatal(w.Code, err)
		}
		if len(body.Lent.Profiles) != 2 || len(body.Lent.Accounts) != 2 {
			t.Fatalf("lent = %+v, want both shipped profiles and the two lent accounts", body.Lent)
		}
		return body.Lent.Accounts
	}
	accounts := read()
	// The Codex account has not been read yet.
	if a := accounts["a"]; a.Profile != "partner" || a.Reason != accountpolicy.LentReasonUnknown || a.Stopped {
		t.Fatalf("a = %+v", a)
	}
	// With "use more" only the floor is kept.
	f := accounts["friend"]
	if f.Profile != "friend" || f.Reason != "" || f.KeptPercent != 5 || f.UsablePercent != 75 || f.UseMoreUntil == nil || f.ReleaseAt == nil || f.Fable == nil || f.Fable.UsablePercent != 25 {
		t.Fatalf("friend = %+v fable = %+v", f, f.Fable)
	}
	if w := policyRequest(r, http.MethodPatch, "/settings", `{"accounts":{"friend":{"use_more_until":"1970-01-01T00:00:00Z","paused_until":"2026-10-04T14:00:00Z"}}}`, "operator-test"); w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	// 15% and 7% for each of Monday to Wednesday and half of Thursday.
	if f = read()["friend"]; f.Reason != accountpolicy.LentReasonPaused || f.PausedUntil == nil || f.UseMoreUntil != nil || f.KeptPercent != 39.5 {
		t.Fatalf("paused friend = %+v", f)
	}
}
