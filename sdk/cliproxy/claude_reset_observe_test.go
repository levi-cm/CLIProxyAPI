package cliproxy

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	claudeauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/claude"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/claudereset"
)

// Shape of a live usage response with the reset inventory (values altered).
const claudeResetUsageFixture = `{
 "five_hour": null,
 "seven_day": {"utilization": 90.0, "resets_at": "2026-11-25T14:00:00.229654+00:00"},
 "limits": [
  {"kind": "weekly_all", "percent": 90, "resets_at": "2026-11-25T13:59:59.570899+00:00", "scope": null},
  {"kind": "weekly_scoped", "percent": 100, "resets_at": "2026-11-25T13:59:59.571069+00:00", "scope": {"model": {"id": null, "display_name": "Fable"}}}
 ],
 "cedar_ember": {
  "eligible": true, "ineligible_reason": null, "at_limit": true,
  "exhausted": ["seven_day_overage_included"],
  "grants": [
   {"id": "full-reset-2611", "label": "One full limit reset (November 2026)", "resets_total": 1, "resets_left": 1,
    "starts_at": "2026-11-10T21:30:00+00:00", "ends_at": "2026-12-10T22:00:00+00:00",
    "clears": ["seven_day", "seven_day_overage_included"], "paused": false, "usable_now": true,
    "use_requires_limit": false, "percent_used": {"seven_day": 90}, "blocking": [], "type": "weekly",
    "unavailable_reason": null, "gives_back_weekly": false},
   {"id": "launch-2610-fable", "label": "New model launch: one Fable reset", "resets_total": 1, "resets_left": 1,
    "starts_at": "2026-11-09T18:00:00+00:00", "ends_at": "2027-03-09T07:59:00+00:00",
    "clears": ["seven_day_overage_included"], "paused": false, "usable_now": true,
    "use_requires_limit": null, "blocking": ["x"], "type": "full", "unavailable_reason": null, "gives_back_weekly": true},
   {"id": "session-boost", "label": "Session", "resets_total": 1, "resets_left": 1, "clears": ["five_hour"],
    "usable_now": true, "use_requires_limit": false, "unavailable_reason": "region"}
  ],
  "next_grant_id": "full-reset-2611",
  "weekly_resets_at": "2026-11-25T14:00:00+00:00",
  "cooldown_until": null
 }
}`

func TestClaudeResetObservationFromUsage(t *testing.T) {
	var usage claudeauth.Usage
	if err := json.Unmarshal([]byte(claudeResetUsageFixture), &usage); err != nil {
		t.Fatal(err)
	}
	observed := time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)
	obs := claudeResetObservation(&usage, observed)
	if !obs.Eligible || !obs.AtLimit || !obs.ObservedAt.Equal(observed) || len(obs.Exhausted) != 1 {
		t.Fatalf("program = %+v", obs)
	}
	if !obs.Weekly.Known || obs.Weekly.Used != 90 || obs.Weekly.ResetAt.Format(time.RFC3339) != "2026-11-25T14:00:00Z" || !obs.Weekly.ObservedAt.Equal(observed) {
		t.Fatalf("weekly = %+v", obs.Weekly)
	}
	if !obs.Fable.Known || obs.Fable.Used != 100 || obs.Session.Known {
		t.Fatalf("fable = %+v session = %+v", obs.Fable, obs.Session)
	}
	if len(obs.Grants) != 3 {
		t.Fatalf("grants = %+v", obs.Grants)
	}
	full, fable, session := obs.Grants[0], obs.Grants[1], obs.Grants[2]
	if full.Class != claudereset.ClassWeekly || !full.ClearsWeek || !full.ClearsFable || full.RequiresLimit || full.Blocked || full.EndsAt.Format(time.RFC3339) != "2026-12-10T22:00:00Z" {
		t.Fatalf("full = %+v", full)
	}
	// A missing use_requires_limit is treated as required, as Claude Code does.
	if fable.Class != claudereset.ClassFable || !fable.RequiresLimit || !fable.Blocked {
		t.Fatalf("fable = %+v", fable)
	}
	if session.Class != claudereset.ClassUnsupported || !session.Blocked {
		t.Fatalf("session = %+v", session)
	}
}

// decemberUsage is the live usage response of 2026-12-25 (identifiers removed):
// the December full reset also names two scoped weekly windows.
func decemberUsage(t *testing.T, weekly float64, renews string) *claudeauth.Usage {
	t.Helper()
	raw := fmt.Sprintf(`{
 "five_hour": null,
 "seven_day": {"utilization": %[1]v, "resets_at": %[2]q},
 "limits": [
  {"kind": "weekly_all", "percent": %[1]v, "resets_at": %[2]q, "scope": null},
  {"kind": "weekly_scoped", "percent": 0, "resets_at": %[2]q, "scope": {"model": {"id": null, "display_name": "Fable"}}}
 ],
 "cedar_ember": {
  "eligible": true, "ineligible_reason": null, "at_limit": false, "exhausted": [],
  "grants": [
   {"id": "full-reset-2612", "label": "One full limit reset (December 2026)", "resets_total": 1, "resets_left": 1,
    "starts_at": "2026-12-21T19:00:00+00:00", "ends_at": "2026-12-25T07:59:00+00:00",
    "clears": ["seven_day", "seven_day_overage_included", "seven_day_oauth_apps", "seven_day_cowork"],
    "paused": false, "usable_now": true, "use_requires_limit": false,
    "percent_used": {"seven_day": %[1]v, "seven_day_overage_included": 0}, "blocking": [], "arm": null,
    "type": "weekly", "unavailable_reason": null, "gives_back_weekly": false}
  ],
  "next_grant_id": "full-reset-2612", "weekly_resets_at": %[2]q, "cooldown_until": null
 }
}`, weekly, renews)
	var usage claudeauth.Usage
	if err := json.Unmarshal([]byte(raw), &usage); err != nil {
		t.Fatal(err)
	}
	return &usage
}

// TestDecember2026FullResetIsSpent follows the December reset from the raw
// provider answer to the decision on the live fleet of 2026-12-25: it waits
// while allowance is open, goes at once when the whole fleet is used up, and
// otherwise goes on every account in the last call.
func TestDecember2026FullResetIsSpent(t *testing.T) {
	decide := func(now string, weekly map[string]float64) (string, claudereset.Input) {
		at, err := time.Parse(time.RFC3339, now)
		if err != nil {
			t.Fatal(err)
		}
		in := claudereset.Input{Now: at}
		for _, a := range []struct{ id, renews string }{
			{"a", "2026-12-30T14:00:00+00:00"},
			{"b", "2027-01-01T03:00:00+00:00"},
			{"c", "2026-12-25T15:00:00+00:00"},
		} {
			obs := claudeResetObservation(decemberUsage(t, weekly[a.id], a.renews), at.Add(-time.Minute))
			g := obs.Grants[0]
			if g.Class != claudereset.ClassWeekly || !g.ClearsWeek || !g.ClearsFable || g.RequiresLimit || g.Blocked {
				t.Fatalf("grant = %+v, want a usable weekly reset", g)
			}
			in.Accounts = append(in.Accounts, claudereset.Account{ID: a.id, Healthy: true, Observation: obs})
		}
		plan := claudereset.Decide(in)
		if plan.Claim == nil {
			return "wait", in
		}
		return plan.Claim.AccountID + "/" + plan.Claim.GrantID + "/" + plan.Claim.Trigger, in
	}
	open := map[string]float64{"a": 1, "b": 0, "c": 65}
	if got, _ := decide("2026-12-25T05:00:00Z", open); got != "wait" {
		t.Fatalf("allowance open: %s, want wait", got)
	}
	used := map[string]float64{"a": 100, "b": 100, "c": 100}
	if got, _ := decide("2026-12-25T05:00:00Z", used); got != "c/full-reset-2612/exhausted" {
		t.Fatalf("fleet used up: %s, want c, which renews first, at once", got)
	}
	_, in := decide("2026-12-25T07:40:00Z", open)
	var last []string
	for _, claim := range claudereset.LastCallClaims(in) {
		last = append(last, claim.AccountID+"/"+claim.GrantID)
	}
	if got := strings.Join(last, ", "); got != "a/full-reset-2612, b/full-reset-2612, c/full-reset-2612" {
		t.Fatalf("last call = %s, want every account", got)
	}
}
