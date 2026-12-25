package accountpolicy

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func berlin(t *testing.T) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Fatal(err)
	}
	return loc
}

func TestBavarianWorkdays(t *testing.T) {
	loc := berlin(t)
	for _, tc := range []struct {
		day  string
		work bool
		why  string
	}{
		{"2026-01-01", false, "New Year"}, {"2026-01-02", true, "plain Friday"}, {"2026-01-06", false, "Epiphany"},
		{"2026-04-03", false, "Good Friday"}, {"2026-04-06", false, "Easter Monday"}, {"2026-04-07", true, "after Easter"},
		{"2026-05-01", false, "Labour Day"}, {"2026-05-14", false, "Ascension"}, {"2026-05-25", false, "Whit Monday"},
		{"2026-06-04", false, "Corpus Christi"}, {"2025-06-19", false, "Corpus Christi"}, {"2025-08-15", false, "Assumption"},
		{"2025-10-03", false, "German Unity"}, {"2027-11-01", false, "All Saints"}, {"2026-10-31", false, "Saturday"},
		{"2025-10-31", true, "Reformation Day is no holiday in Bavaria"}, {"2025-11-19", true, "Repentance Day is no public holiday"},
		{"2026-12-24", false, "free day"}, {"2026-12-25", false, "Christmas"}, {"2025-12-26", false, "Christmas"},
		{"2026-12-31", false, "free day"}, {"2024-03-29", false, "Good Friday in a leap year"}, {"2024-05-30", false, "Corpus Christi in a leap year"},
	} {
		day, err := time.ParseInLocation("2006-01-02", tc.day, loc)
		if err != nil {
			t.Fatal(err)
		}
		if got := isWorkday(day); got != tc.work {
			t.Errorf("%s (%s): workday %v", tc.day, tc.why, got)
		}
	}
	for year, want := range map[int]string{2024: "2024-03-31", 2025: "2025-04-20", 2026: "2026-04-05", 2027: "2027-03-28", 2038: "2038-04-25"} {
		if got := easterSunday(year).Format("2006-01-02"); got != want {
			t.Errorf("Easter %d: %s want %s", year, got, want)
		}
	}
}

func TestLentKeptShare(t *testing.T) {
	loc := berlin(t)
	friend, partner := defaultLentProfiles["friend"], defaultLentProfiles["partner"]
	for _, tc := range []struct {
		name       string
		profile    LentProfile
		now, reset string
		want       float64
	}{
		{"whole normal week", friend, "2026-11-02 00:00", "2026-11-09 00:00", 50},
		{"Wednesday noon", friend, "2026-11-04 12:00", "2026-11-09 00:00", 15 + 7*2.5},
		{"Wednesday noon, partner", partner, "2026-11-04 12:00", "2026-11-09 00:00", 10 + 2*2.5},
		{"weekend before the last day", friend, "2026-11-07 12:00", "2026-11-09 00:00", 15},
		{"last day starts without a jump", friend, "2026-11-08 00:00", "2026-11-09 00:00", 15},
		{"last day, 12 hours left", friend, "2026-11-08 12:00", "2026-11-09 00:00", 5 + 10*9.0/21},
		{"released", friend, "2026-11-08 21:00", "2026-11-09 00:00", 5},
		{"released until the reset", friend, "2026-11-08 23:59", "2026-11-09 00:00", 5},
		{"last day on a workday starts at its own share", friend, "2026-11-04 12:00", "2026-11-05 12:00", 22},
		{"last day on a workday falls further", friend, "2026-11-05 00:00", "2026-11-05 12:00", 5 + 17*9.0/21},
		{"reset in the middle of a workday", friend, "2026-11-02 12:00", "2026-11-04 12:00", 15 + 7*2},
		{"Christmas week", friend, "2026-12-24 00:00", "2026-12-31 00:00", 15 + 7*3},
		{"last week of the year", friend, "2026-12-28 00:00", "2027-01-04 00:00", 15 + 7*3},
		{"Corpus Christi inside the week", friend, "2026-06-01 00:00", "2026-06-08 00:00", 15 + 7*4},
		{"clocks go forward", friend, "2026-03-27 12:00", "2026-03-31 00:00", 15 + 7*1.5},
		{"clocks go back", friend, "2026-10-23 12:00", "2026-10-27 00:00", 15 + 7*1.5},
	} {
		parse := func(v string) time.Time {
			at, err := time.ParseInLocation("2006-01-02 15:04", v, loc)
			if err != nil {
				t.Fatal(err)
			}
			return at.UTC()
		}
		if got := tc.profile.kept(parse(tc.now), parse(tc.reset), loc); math.Abs(got-tc.want) > 1e-9 {
			t.Errorf("%s: kept %.4f want %.4f", tc.name, got, tc.want)
		}
	}
	// The last-day ramp never raises the kept share, and it never leaves the limits.
	strict := LentProfile{AlwaysPercent: 90, PerWorkdayPercent: 20, FloorPercent: 5, ReleaseHours: 24}
	reset := time.Date(2026, 11, 6, 15, 0, 0, 0, loc)
	for _, p := range []LentProfile{friend, partner, strict, {AlwaysPercent: 5, PerWorkdayPercent: 30, FloorPercent: 5}} {
		last := 101.0
		for at := reset.Add(-7 * 24 * time.Hour); !at.After(reset); at = at.Add(17 * time.Minute) {
			got := p.kept(at, reset, loc)
			if got > last+1e-9 || got > 100 || got < p.FloorPercent {
				t.Fatalf("%+v: kept %.3f after %.3f at %s", p, got, last, at)
			}
			last = got
		}
	}
}

func lentSettings(id, profile string) Settings {
	s := DefaultSettings()
	s.Enabled = true
	s.Accounts = map[string]AccountControl{id: {LentProfile: profile, ReservePercent: 99}}
	return s
}

func TestLentStatusLimits(t *testing.T) {
	// Sunday 4 October 2026, 14:00 in Berlin.
	now := testTime()
	week := func(used float64) Bucket {
		return Bucket{Scope: "ordinary", DurationSeconds: weekSeconds, UsedPercent: used, ResetAt: now.Add(48 * time.Hour), ObservedAt: now}
	}
	fiveHours := func(used float64) Bucket {
		return Bucket{Scope: "ordinary", DurationSeconds: fiveHourSeconds, UsedPercent: used, ResetAt: now.Add(time.Hour), ObservedAt: now}
	}
	kept := defaultLentProfiles["friend"].kept(now, now.Add(48*time.Hour), berlin(t))
	stale := week(10)
	stale.ObservedAt = now.Add(-time.Hour)
	staleFull := week(96)
	staleFull.ObservedAt = now.Add(-time.Hour)
	passed := week(99)
	passed.ResetAt = now.Add(-time.Minute)
	fable := week(96)
	fable.Scope, fable.Model = "fable", "claude-fable-5"
	soon, past := now.Add(time.Hour), now.Add(-time.Second)
	for _, tc := range []struct {
		name    string
		profile string
		model   string
		buckets []Bucket
		active  int
		control AccountControl
		forced  bool
		reason  string
		stopped bool
	}{
		{name: "room left", buckets: []Bucket{week(10)}},
		{name: "just below the kept share", buckets: []Bucket{week(99.9 - kept)}},
		{name: "kept share reached", buckets: []Bucket{week(100 - kept)}, reason: LentReasonKept},
		{name: "a running request may still use some", buckets: []Bucket{week(99.9 - kept)}, active: 1, reason: LentReasonKept},
		{name: "running conversations go on above the kept share", buckets: []Bucket{week(94.9)}, reason: LentReasonKept},
		{name: "floor", buckets: []Bucket{week(95)}, reason: LentReasonFloor, stopped: true},
		{name: "one step early while requests run", buckets: []Bucket{week(94.5)}, active: 50, reason: LentReasonFloor, stopped: true},
		{name: "a burst does not stop running conversations", buckets: []Bucket{week(94.4)}, active: 50, reason: LentReasonKept},
		{name: "use more", buckets: []Bucket{week(94.9)}, control: AccountControl{UseMoreUntil: &soon}},
		{name: "use more has expired", buckets: []Bucket{week(94.9)}, control: AccountControl{UseMoreUntil: &past}, reason: LentReasonKept},
		{name: "use more stops at the floor", buckets: []Bucket{week(95)}, control: AccountControl{UseMoreUntil: &soon}, reason: LentReasonFloor, stopped: true},
		{name: "forced", buckets: []Bucket{week(94.9)}, forced: true},
		{name: "forced stops at the floor", buckets: []Bucket{week(95)}, forced: true, reason: LentReasonFloor, stopped: true},
		{name: "paused", buckets: []Bucket{week(10)}, control: AccountControl{PausedUntil: &soon}, reason: LentReasonPaused},
		{name: "pause has expired", buckets: []Bucket{week(10)}, control: AccountControl{PausedUntil: &past}},
		{name: "pause wins over use more", buckets: []Bucket{week(10)}, control: AccountControl{PausedUntil: &soon, UseMoreUntil: &soon}, reason: LentReasonPaused},
		{name: "never read", reason: LentReasonUnknown},
		{name: "old reading", buckets: []Bucket{stale}, reason: LentReasonUnknown},
		{name: "old reading above the floor", buckets: []Bucket{staleFull}, reason: LentReasonFloor, stopped: true},
		{name: "reading of the previous week", buckets: []Bucket{passed}, reason: LentReasonUnknown},
		{name: "5-hour share free", buckets: []Bucket{week(10), fiveHours(49)}},
		{name: "5-hour share reached", buckets: []Bucket{week(10), fiveHours(50)}, reason: LentReasonFiveHour},
		{name: "5-hour margin reached", buckets: []Bucket{week(10), fiveHours(75)}, reason: LentReasonFiveHourFloor, stopped: true},
		{name: "partner has no 5-hour rule", profile: "partner", buckets: []Bucket{week(10), fiveHours(99)}},
		{name: "parallel limit", buckets: []Bucket{week(10)}, active: 2, reason: LentReasonParallel},
		{name: "partner has no parallel limit", profile: "partner", buckets: []Bucket{week(10)}, active: 50},
		{name: "model window at the floor", model: "claude-fable-5", buckets: []Bucket{week(10), fable}, reason: LentReasonFloor, stopped: true},
		{name: "other models ignore it", model: "claude-opus-5-5", buckets: []Bucket{week(10), fable}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			profile := tc.profile
			if profile == "" {
				profile = "friend"
			}
			s := lentSettings("a", profile)
			tc.control.LentProfile = profile
			s.Accounts["a"] = tc.control
			if tc.forced {
				s.ForceAccount = "a"
			}
			for _, provider := range []string{"codex", "claude"} {
				snapshot := Snapshot{Identity: Identity{CredentialID: "a", Provider: provider}, Buckets: tc.buckets, ActiveRequests: tc.active}
				got, ok := s.LentStatus(snapshot, tc.model, now)
				if !ok || got.Reason != tc.reason || got.Stopped != tc.stopped {
					t.Fatalf("%s: %+v", provider, got)
				}
			}
		})
	}
}

// Claude reports usage with answers and every 5 minutes, Codex every minute.
func TestLentFreshnessPerProvider(t *testing.T) {
	now := testTime()
	s := lentSettings("a", "partner")
	for _, tc := range []struct {
		provider string
		age      time.Duration
		reason   string
	}{{"codex", 2 * time.Minute, ""}, {"codex", 3 * time.Minute, LentReasonUnknown}, {"claude", 14 * time.Minute, ""}, {"claude", 16 * time.Minute, LentReasonUnknown}} {
		snapshot := Snapshot{Identity: Identity{CredentialID: "a", Provider: tc.provider}, Buckets: []Bucket{{Scope: "ordinary", DurationSeconds: weekSeconds, UsedPercent: 1, ResetAt: now.Add(100 * time.Hour), ObservedAt: now.Add(-tc.age)}}}
		if got, _ := s.LentStatus(snapshot, "", now); got.Reason != tc.reason {
			t.Errorf("%s after %s: %q want %q", tc.provider, tc.age, got.Reason, tc.reason)
		}
	}
}

func TestEvaluateLentAndOwnAccounts(t *testing.T) {
	now := testTime()
	snapshot := testSnapshot("a", 7)
	snapshot.Buckets[1].UsedPercent = 85
	settings := DefaultSettings()
	settings.Enabled = true
	settings.Accounts = map[string]AccountControl{"a": {ReservePercent: 20}}
	if e := Evaluate(snapshot, "", settings, now); e.Eligible || e.Reason != "account_reserve" || e.Lent != nil {
		t.Fatalf("own account changed: %+v", e)
	}
	settings.Accounts["a"] = AccountControl{ReservePercent: 20, LentProfile: "partner"}
	if e := Evaluate(snapshot, "", settings, now); !e.Eligible || !e.Known || e.Lent == nil || e.Lent.Reason != LentReasonKept {
		t.Fatalf("a running conversation must go on: %+v", e)
	}
	snapshot.Buckets[1].UsedPercent = 97
	if e := Evaluate(snapshot, "", settings, now); e.Eligible || !e.Known || e.Reason != LentReasonFloor {
		t.Fatalf("floor: %+v", e)
	}
	settings.Accounts["a"] = AccountControl{Hold: true, LentProfile: "partner"}
	if e := Evaluate(snapshot, "", settings, now); e.Eligible || e.Reason != "account_hold" {
		t.Fatalf("hold: %+v", e)
	}
	settings.Enabled = false
	if e := Evaluate(snapshot, "", settings, now); !e.Eligible || e.Lent != nil {
		t.Fatalf("disabled policy: %+v", e)
	}
}

func TestLentAccountNeverSpendsCredits(t *testing.T) {
	now := testTime()
	settings := creditTestSettings()
	snapshot := exhaustedCreditSnapshot(now, 60000)
	if e := Evaluate(snapshot, "", settings, now); !e.Eligible || !e.Credits {
		t.Fatalf("setup: %+v", e)
	}
	settings.Accounts = map[string]AccountControl{"codex-a": {LentProfile: "partner"}}
	if e := Evaluate(snapshot, "", settings, now); e.Eligible || e.Credits {
		t.Fatalf("lent account spends credits: %+v", e)
	}
	if got := CreditState(snapshot, "", settings, now).State; got != CreditStateDisabled {
		t.Fatalf("credit state %q", got)
	}
}

func TestLentAssignmentPrecedence(t *testing.T) {
	s := DefaultSettings()
	s.LentEmails = map[string]string{"friend@example.com": "friend"}
	s.Accounts = map[string]AccountControl{"own": {LentProfile: LentNone}, "other": {LentProfile: "partner"}, "held": {Hold: true}}
	for _, tc := range []struct{ id, email, want string }{
		{"new-login-file", "friend@example.com", "friend"}, {"another-file", " Friend@Example.com", "friend"},
		{"held", "friend@example.com", "friend"}, {"own", "friend@example.com", ""},
		{"other", "friend@example.com", "partner"}, {"stranger", "someone@example.com", ""}, {"stranger", "", ""},
	} {
		resolved := s.WithLentEmail(tc.id, tc.email)
		if got, _, _ := resolved.LentProfileOf(tc.id); got != tc.want {
			t.Errorf("%s/%s: %q want %q", tc.id, tc.email, got, tc.want)
		}
	}
	if !s.WithLentEmail("held", "friend@example.com").Accounts["held"].Hold || len(s.Accounts) != 3 || s.Accounts["held"].LentProfile != "" {
		t.Fatal("resolving an e-mail lost a control or changed the shared settings")
	}
	// Changing a profile changes every account that uses it.
	s.LentProfiles = map[string]LentProfile{"friend": {AlwaysPercent: 60, FloorPercent: 1}}
	if _, p, _ := s.WithLentEmail("new-login-file", "friend@example.com").LentProfileOf("new-login-file"); p.AlwaysPercent != 60 {
		t.Fatalf("profile %+v", p)
	}
	if got := s.EffectiveLentProfiles(); len(got) != 2 || got["friend"].AlwaysPercent != 60 || got["partner"].AlwaysPercent != 10 || defaultLentProfiles["friend"].AlwaysPercent != 15 {
		t.Fatalf("profiles %+v", got)
	}
}

func TestValidateLentSettings(t *testing.T) {
	good := LentProfile{AlwaysPercent: 10, FloorPercent: 5}
	for name, change := range map[string]func(*Settings){
		"unknown profile":            func(s *Settings) { s.Accounts = map[string]AccountControl{"a": {LentProfile: "nobody"}} },
		"unknown profile for e-mail": func(s *Settings) { s.LentEmails = map[string]string{"a@example.com": "nobody"} },
		"none for e-mail":            func(s *Settings) { s.LentEmails = map[string]string{"a@example.com": LentNone} },
		"not an e-mail":              func(s *Settings) { s.LentEmails = map[string]string{"a": "friend"} },
		"region":                     func(s *Settings) { s.HolidayRegion = "DE-BE" },
		"reserved name":              func(s *Settings) { s.LentProfiles = map[string]LentProfile{LentNone: good} },
		"empty name":                 func(s *Settings) { s.LentProfiles = map[string]LentProfile{"": good} },
		"floor above kept":           func(s *Settings) { s.LentProfiles = map[string]LentProfile{"x": {AlwaysPercent: 4, FloorPercent: 5}} },
		"not a number":               func(s *Settings) { s.LentProfiles = map[string]LentProfile{"x": {AlwaysPercent: math.NaN()}} },
		"release":                    func(s *Settings) { s.LentProfiles = map[string]LentProfile{"x": {ReleaseHours: 25}} },
		"parallel":                   func(s *Settings) { s.LentProfiles = map[string]LentProfile{"x": {MaxParallel: -1}} },
	} {
		s := DefaultSettings()
		change(&s)
		if ValidateSettings(s) == nil {
			t.Errorf("accepted %s", name)
		}
	}
	s := DefaultSettings()
	s.LentProfiles, s.HolidayRegion = map[string]LentProfile{"team": good}, "DE-BY"
	s.LentEmails = map[string]string{"a@example.com": "team"}
	s.Accounts = map[string]AccountControl{"a": {LentProfile: "team"}, "b": {LentProfile: "friend"}, "c": {LentProfile: LentNone}}
	if err := ValidateSettings(s); err != nil {
		t.Fatal(err)
	}
}

func TestLentServiceControlsAndRevision(t *testing.T) {
	now := testTime()
	a, b := testSnapshot("a", 4), testSnapshot("b", 7)
	p := &fakeProvider{snapshots: map[string]Snapshot{"a": a, "b": b}}
	settings := DefaultSettings()
	settings.Enabled = true
	s, opts := fixtureService(t, p, &now, settings)
	emails := map[string]string{"a": "friend@example.com", "b": "own@example.com"}
	opts.AccountEmails = func() map[string]string { return emails }
	s.opts.AccountEmails = opts.AccountEmails
	merge := func(change func(*Settings)) error {
		return s.MergeSettings(func(next Settings) (Settings, error) { change(&next); return next, nil })
	}
	revision := s.RoutingRevision()
	if err := merge(func(n *Settings) { n.LentEmails = map[string]string{"friend@example.com": "friend"} }); err != nil {
		t.Fatal(err)
	}
	if s.RoutingRevision() == revision {
		t.Fatal("a lent assignment must advance the routing revision")
	}
	if !s.Lent("a", emails["a"]) || s.Lent("b", emails["b"]) || s.Lent("a", "") {
		t.Fatal("lent lookup")
	}
	if name, _, _ := s.EffectiveSettings().LentProfileOf("a"); name != "friend" {
		t.Fatalf("effective profile %q", name)
	}
	if name, _, _ := s.Settings().LentProfileOf("a"); name != "" {
		t.Fatal("resolved assignment leaked into the stored settings")
	}
	tooLong := now.Add(MaxLentControl + time.Minute)
	for _, control := range []AccountControl{{PausedUntil: &tooLong}, {UseMoreUntil: &tooLong}} {
		if merge(func(n *Settings) { n.Accounts = map[string]AccountControl{"a": control} }) == nil {
			t.Fatal("accepted an unbounded control")
		}
	}
	until := now.Add(MaxLentControl)
	if err := merge(func(n *Settings) { n.Accounts = map[string]AccountControl{"a": {PausedUntil: &until}} }); err != nil {
		t.Fatal(err)
	}
	if restarted, err := NewService(opts); err != nil || restarted.EffectiveSettings().Accounts["a"].PausedUntil == nil || !restarted.Lent("a", emails["a"]) {
		t.Fatalf("restart lost the assignment: %v", err)
	}
}

func TestLentOverrideStopsAtFloor(t *testing.T) {
	now := testTime()
	b := testSnapshot("b", 7)
	b.Buckets[1].UsedPercent = 90 // above the kept share, below the floor
	p := &fakeProvider{snapshots: map[string]Snapshot{"b": b}}
	settings := lentSettings("b", "partner")
	s, _ := fixtureService(t, p, &now, settings)
	o, err := s.ReplaceOverride("b", 1, 0)
	if err != nil {
		t.Fatalf("an override may ignore the kept share: %v", err)
	}
	if _, err = s.CancelOverride(o.Revision); err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	b.Buckets[1].UsedPercent = 98
	p.snapshots["b"] = b
	p.mu.Unlock()
	if err = s.Refresh(context.Background(), "b"); err != nil {
		t.Fatal(err)
	}
	if _, err = s.ReplaceOverride("b", 1, s.RoutingOverride().Revision); err == nil {
		t.Fatal("an override may not go below the floor")
	}
}

// The mandatory automation keeps saving expiring resets on lent accounts, but
// never spends one of them for the router's own demand.
func TestLentAccountResets(t *testing.T) {
	for _, tc := range []struct {
		name       string
		automation string
		lent       bool
		used       float64
		expiry     func(time.Time) *time.Time
		spent      bool
	}{
		{"expiry guard", "auto_expiring", true, 30, func(now time.Time) *time.Time { at := now.Add(5 * time.Minute); return &at }, true},
		{"used up and expires before the reset", "auto_expiring", true, 100, func(now time.Time) *time.Time { at := now.Add(24 * time.Hour); return &at }, true},
		{"used up but the reset comes first", "auto_expiring", true, 100, func(now time.Time) *time.Time { at := now.Add(20 * 24 * time.Hour); return &at }, false},
		{"own account spends a saved one for demand", "auto_all_saved", false, 100, func(time.Time) *time.Time { return nil }, true},
		{"lent account keeps it", "auto_all_saved", true, 100, func(time.Time) *time.Time { return nil }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := testTime()
			b := testSnapshot("b", 7)
			b.Buckets[1].UsedPercent = tc.used
			if tc.used >= 100 {
				b.Buckets[1].Allowed = boolPointer(false)
			}
			b.Credits = []Credit{testCredit("one", tc.expiry(now)), testCredit("two", tc.expiry(now))}
			b.AvailableCredits = 2
			p := &fakeProvider{snapshots: map[string]Snapshot{"b": b}}
			settings := DefaultSettings()
			settings.Enabled, settings.Automation = true, tc.automation
			if tc.lent {
				settings.Accounts = map[string]AccountControl{"b": {LentProfile: "partner"}}
			}
			s, _ := fixtureService(t, p, &now, settings)
			if err := s.tickAccount(context.Background(), b.Identity); err != nil && !tc.spent {
				t.Fatal(err)
			}
			if spent := len(p.requests) > 0; spent != tc.spent {
				t.Fatalf("spent %v want %v (%v)", spent, tc.spent, p.requests)
			}
		})
	}
}

// An older binary ignores the new fields and still applies the stored reserve;
// the new binary reads a journal that has none of them.
func TestLentStateCompatibility(t *testing.T) {
	now := testTime()
	p := &fakeProvider{snapshots: map[string]Snapshot{"a": testSnapshot("a", 4)}}
	settings := DefaultSettings()
	settings.Enabled = true
	settings.Accounts = map[string]AccountControl{"a": {ReservePercent: 25}}
	s, opts := fixtureService(t, p, &now, settings)
	file := filepath.Join(settings.StateDir, "state.json")
	if settings.StateDir == "" {
		file = filepath.Join(s.StateDir(), "state.json")
	}
	before, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"lent_profile", "lent_emails", "holiday_region", "paused_until"} {
		if json.Valid(before) && containsField(before, field) {
			t.Fatalf("journal without lent accounts contains %q", field)
		}
	}
	if err = s.MergeSettings(func(next Settings) (Settings, error) {
		control := next.Accounts["a"]
		control.LentProfile = "partner"
		next.Accounts["a"] = control
		next.LentEmails = map[string]string{"friend@example.com": "friend"}
		return next, nil
	}); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var old struct {
		Version  int `json:"version"`
		Settings struct {
			Accounts map[string]struct {
				Hold           bool    `json:"hold"`
				ReservePercent float64 `json:"reserve_percent"`
			} `json:"accounts"`
		} `json:"settings"`
	}
	if err = json.Unmarshal(after, &old); err != nil || old.Version != 1 || old.Settings.Accounts["a"].ReservePercent != 25 {
		t.Fatalf("older binary view: %+v %v", old, err)
	}
	if restarted, errNew := NewService(opts); errNew != nil || restarted.Settings().Accounts["a"].LentProfile != "partner" {
		t.Fatalf("restart: %v", errNew)
	}
}

func containsField(data []byte, field string) bool {
	var walk func(any) bool
	walk = func(v any) bool {
		switch x := v.(type) {
		case map[string]any:
			for key, value := range x {
				if key == field || walk(value) {
					return true
				}
			}
		case []any:
			for _, value := range x {
				if walk(value) {
					return true
				}
			}
		}
		return false
	}
	var decoded any
	return json.Unmarshal(data, &decoded) == nil && walk(decoded)
}
