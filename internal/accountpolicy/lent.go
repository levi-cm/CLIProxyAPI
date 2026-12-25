package accountpolicy

import (
	"maps"
	"math"
	"strings"
	"sync"
	"time"
)

// A lent account is one that another person also uses. Its profile says how
// much of each allowance window stays free for that person. Accounts without a
// profile are the operator's own and keep the fixed reserve_percent.

// LentProfile holds the shares a lent account keeps free, in percent of a window.
type LentProfile struct {
	// AlwaysPercent of the week is kept until the last day before the reset.
	AlwaysPercent float64 `json:"always_percent" yaml:"always-percent"`
	// PerWorkdayPercent is kept on top for every workday left until the reset.
	PerWorkdayPercent float64 `json:"per_workday_percent" yaml:"per-workday-percent"`
	// FloorPercent is never used by the router, not even by running conversations.
	FloorPercent float64 `json:"floor_percent" yaml:"floor-percent"`
	// ReleaseHours before the weekly reset the kept share has shrunk to the floor.
	ReleaseHours float64 `json:"release_hours" yaml:"release-hours"`
	// FiveHourPercent of each 5-hour window is left free; 0 means no rule.
	FiveHourPercent float64 `json:"five_hour_percent" yaml:"five-hour-percent"`
	// MaxParallel requests are served at the same time; 0 means no limit.
	MaxParallel int `json:"max_parallel" yaml:"max-parallel"`
}

const (
	// LentNone marks an account as own although its e-mail has a profile.
	LentNone = "none"
	// MaxLentControl bounds "pause until" and "use more until".
	MaxLentControl = 90 * 24 * time.Hour

	defaultHolidayRegion = "DE-BY"
	weekSeconds          = 604800
	fiveHourSeconds      = 18000
	lentRamp             = 24 * time.Hour
	// Claude reports usage with every answer; idle accounts are read every 5 minutes.
	lentClaudeFreshSeconds = 900

	// Usage is reported after an answer, so every running request is assumed to
	// use this much more of the window, up to the cap. Running conversations stop
	// one such step early at most: a burst must not make them restart for nothing.
	lentWeekMargin        = 0.5
	lentWeekMarginCap     = 2
	lentFiveHourMargin    = 2
	lentFiveHourMarginCap = 10
)

// Reasons why a lent account takes no new conversation.
const (
	LentReasonPaused        = "lent_paused"
	LentReasonUnknown       = "lent_usage_unknown"
	LentReasonKept          = "lent_kept_share"
	LentReasonFloor         = "lent_floor"
	LentReasonFiveHour      = "lent_five_hour_share"
	LentReasonFiveHourFloor = "lent_five_hour_floor"
	LentReasonParallel      = "lent_parallel"
)

var defaultLentProfiles = map[string]LentProfile{
	"friend":  {AlwaysPercent: 15, PerWorkdayPercent: 7, FloorPercent: 5, ReleaseHours: 3, FiveHourPercent: 50, MaxParallel: 2},
	"partner": {AlwaysPercent: 10, PerWorkdayPercent: 2, FloorPercent: 3, ReleaseHours: 3},
}

// LentStatus is what a lent account may be used for now.
type LentStatus struct {
	Profile string `json:"profile"`
	// UsedPercent and KeptPercent belong to the tightest weekly window.
	UsedPercent float64 `json:"used_percent"`
	KeptPercent float64 `json:"kept_percent"`
	// UsablePercent is what new conversations may still use.
	UsablePercent float64 `json:"usable_percent"`
	// ReleaseAt is when the kept share has shrunk to the floor.
	ReleaseAt *time.Time `json:"release_at,omitempty"`
	ResetAt   *time.Time `json:"reset_at,omitempty"`
	// FiveHourResetAt is set while the 5-hour share closes the account.
	FiveHourResetAt *time.Time `json:"five_hour_reset_at,omitempty"`
	PausedUntil     *time.Time `json:"paused_until,omitempty"`
	UseMoreUntil    *time.Time `json:"use_more_until,omitempty"`
	ActiveRequests  int        `json:"active_requests"`
	MaxParallel     int        `json:"max_parallel"`
	// Reason is empty while new conversations may start here.
	Reason string `json:"reason,omitempty"`
	// Stopped means running conversations may not continue here either.
	Stopped bool `json:"stopped"`
}

// EffectiveLentProfiles returns the shipped profiles with the stored ones on top.
func (s Settings) EffectiveLentProfiles() map[string]LentProfile {
	out := maps.Clone(defaultLentProfiles)
	maps.Copy(out, s.LentProfiles)
	return out
}

// LentProfileOf returns the profile assigned to an account. E-mail assignments
// count only after WithLentEmail.
func (s Settings) LentProfileOf(id string) (string, LentProfile, bool) {
	name := s.Accounts[id].LentProfile
	if name == "" || name == LentNone {
		return "", LentProfile{}, false
	}
	if p, ok := s.LentProfiles[name]; ok {
		return name, p, true
	}
	if p, ok := defaultLentProfiles[name]; ok {
		return name, p, true
	}
	// Validation prevents this; the strictest shipped profile protects the account.
	return name, defaultLentProfiles["friend"], true
}

// WithLentEmail applies the profile prepared for an e-mail address to account
// id. An assignment by credential ID, including "none", wins.
func (s Settings) WithLentEmail(id, email string) Settings {
	if len(s.LentEmails) == 0 || s.Accounts[id].LentProfile != "" {
		return s
	}
	name := s.lentEmailProfile(email)
	if name == "" {
		return s
	}
	accounts := make(map[string]AccountControl, len(s.Accounts)+1)
	maps.Copy(accounts, s.Accounts)
	control := accounts[id]
	control.LentProfile = name
	accounts[id] = control
	s.Accounts = accounts
	return s
}

func (s Settings) withLentEmails(emails map[string]string) Settings {
	for id, email := range emails {
		s = s.WithLentEmail(id, email)
	}
	return s
}

func (s Settings) lentEmailProfile(email string) string {
	email = strings.TrimSpace(email)
	if email == "" {
		return ""
	}
	for known, name := range s.LentEmails {
		if strings.EqualFold(strings.TrimSpace(known), email) {
			return name
		}
	}
	return ""
}

// LentStatus reports what a lent account may be used for. It returns false for
// own accounts. snapshot.ActiveRequests must be the live number of requests.
func (s Settings) LentStatus(snapshot Snapshot, model string, now time.Time) (LentStatus, bool) {
	id := snapshot.Identity.CredentialID
	name, p, ok := s.LentProfileOf(id)
	if !ok {
		return LentStatus{}, false
	}
	control := s.Accounts[id]
	status := LentStatus{Profile: name, PausedUntil: activeUntil(control.PausedUntil, now), UseMoreUntil: activeUntil(control.UseMoreUntil, now), ActiveRequests: snapshot.ActiveRequests, MaxParallel: p.MaxParallel}
	releaseAll := status.UseMoreUntil != nil || s.ForceAccount == id
	loc := cachedLocation(s.TimeZone)
	freshSeconds := s.FreshnessSeconds
	if snapshot.Identity.Provider == "claude" {
		freshSeconds = lentClaudeFreshSeconds
	}
	trusted := snapshot.LastError == "" || snapshot.LastError == "credit_inventory_unsupported"
	active := float64(snapshot.ActiveRequests)
	weekMargin := math.Min(active*lentWeekMargin, lentWeekMarginCap)
	fiveHourMargin := math.Min(active*lentFiveHourMargin, lentFiveHourMarginCap)
	step := math.Min(active, 1)

	known, seen, keptReached, floorReached, fiveHourReached, fiveHourFloor := false, false, false, false, false, false
	for _, b := range snapshot.Buckets {
		// A window that has ended says nothing about the current one.
		if !applicable(b, model) || !b.ResetAt.After(now) {
			continue
		}
		switch b.DurationSeconds {
		case weekSeconds:
			if b.Model == "" && trusted && fresh(b.ObservedAt, now, freshSeconds) {
				known = true
			}
			kept := p.kept(now, b.ResetAt, loc)
			if releaseAll {
				kept = p.FloorPercent
			}
			keptReached = keptReached || b.UsedPercent+weekMargin >= 100-kept
			floorReached = floorReached || b.UsedPercent+step*lentWeekMargin >= 100-p.FloorPercent
			if usable := math.Max(0, 100-kept-b.UsedPercent); !seen || usable < status.UsablePercent {
				release, reset := b.ResetAt.Add(-hours(p.ReleaseHours)), b.ResetAt
				status.UsedPercent, status.KeptPercent, status.UsablePercent = b.UsedPercent, kept, usable
				status.ReleaseAt, status.ResetAt = &release, &reset
				seen = true
			}
		case fiveHourSeconds:
			if p.FiveHourPercent <= 0 {
				continue
			}
			if b.UsedPercent+fiveHourMargin >= 100-p.FiveHourPercent {
				reset := b.ResetAt
				fiveHourReached, status.FiveHourResetAt = true, &reset
			}
			// Running conversations may use half of the kept 5-hour share.
			fiveHourFloor = fiveHourFloor || b.UsedPercent+step*lentFiveHourMargin >= 100-p.FiveHourPercent/2
		}
	}
	if !seen {
		status.KeptPercent = p.kept(now, now.Add(weekSeconds*time.Second), loc)
		if releaseAll {
			status.KeptPercent = p.FloorPercent
		}
	}
	switch {
	case floorReached:
		status.Reason, status.Stopped = LentReasonFloor, true
	case fiveHourFloor:
		status.Reason, status.Stopped = LentReasonFiveHourFloor, true
	case status.PausedUntil != nil:
		status.Reason = LentReasonPaused
	case !known:
		status.Reason = LentReasonUnknown
	case keptReached:
		status.Reason = LentReasonKept
	case fiveHourReached:
		status.Reason = LentReasonFiveHour
	case p.MaxParallel > 0 && snapshot.ActiveRequests >= p.MaxParallel:
		status.Reason = LentReasonParallel
	}
	return status, true
}

// kept is the share of the week that stays free at now. In the last 24 hours it
// falls in a straight line to the floor, and never rises because of that.
func (p LentProfile) kept(now, reset time.Time, loc *time.Location) float64 {
	base := func(at time.Time) float64 {
		return math.Min(100, p.AlwaysPercent+p.PerWorkdayPercent*workdaysBetween(at, reset, loc))
	}
	kept := base(now)
	if left := reset.Sub(now); left < lentRamp {
		release, share := hours(p.ReleaseHours), 0.0
		if left > release {
			share = float64(left-release) / float64(lentRamp-release)
		}
		kept = math.Min(kept, p.FloorPercent+(base(reset.Add(-lentRamp))-p.FloorPercent)*share)
	}
	return math.Max(kept, p.FloorPercent)
}

func hours(h float64) time.Duration { return time.Duration(h * float64(time.Hour)) }

func activeUntil(until *time.Time, now time.Time) *time.Time {
	if until == nil || !until.After(now) {
		return nil
	}
	at := until.UTC()
	return &at
}

// workdaysBetween counts the workdays from one instant to another in the local
// calendar. A day covered partly counts as that fraction of its real length,
// which is 23 or 25 hours when the clocks change.
func workdaysBetween(from, to time.Time, loc *time.Location) float64 {
	if limit := from.Add(8 * 24 * time.Hour); to.After(limit) {
		to = limit
	}
	days := 0.0
	y, m, d := from.In(loc).Date()
	for start := time.Date(y, m, d, 0, 0, 0, 0, loc); start.Before(to); {
		d++
		end := time.Date(y, m, d, 0, 0, 0, 0, loc)
		if isWorkday(start) {
			first, last := start, end
			if first.Before(from) {
				first = from
			}
			if last.After(to) {
				last = to
			}
			days += float64(last.Sub(first)) / float64(end.Sub(start))
		}
		start = end
	}
	return days
}

// isWorkday applies the holidays of Bavaria, the only supported region.
// 24 and 31 December are not public holidays there but count as free days.
func isWorkday(day time.Time) bool {
	if weekday := day.Weekday(); weekday == time.Saturday || weekday == time.Sunday {
		return false
	}
	y, m, d := day.Date()
	switch [2]int{int(m), d} {
	case [2]int{1, 1}, [2]int{1, 6}, [2]int{5, 1}, [2]int{8, 15}, [2]int{10, 3}, [2]int{11, 1},
		[2]int{12, 24}, [2]int{12, 25}, [2]int{12, 26}, [2]int{12, 31}:
		return false
	}
	switch time.Date(y, m, d, 0, 0, 0, 0, time.UTC).YearDay() - easterSunday(y).YearDay() {
	case -2, 1, 39, 50, 60: // Good Friday, Easter Monday, Ascension, Whit Monday, Corpus Christi
		return false
	}
	return true
}

// easterSunday uses the anonymous Gregorian algorithm.
func easterSunday(year int) time.Time {
	a, b, c := year%19, year/100, year%100
	h := (19*a + b - b/4 - (b-(b+8)/25+1)/3 + 15) % 30
	l := (32 + 2*(b%4) + 2*(c/4) - h - c%4) % 7
	m := (a + 11*h + 22*l) / 451
	n := h + l - 7*m + 114
	return time.Date(year, time.Month(n/31), n%31+1, 0, 0, 0, 0, time.UTC)
}

var locations sync.Map

// cachedLocation avoids reading the zone file on every selection.
func cachedLocation(name string) *time.Location {
	if loc, ok := locations.Load(name); ok {
		return loc.(*time.Location)
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return time.UTC // settings with an unknown zone are rejected
	}
	locations.Store(name, loc)
	return loc
}

func validLent(s Settings) bool {
	percent := func(v float64) bool { return v >= 0 && v <= 100 } // false for NaN
	if s.HolidayRegion != "" && s.HolidayRegion != defaultHolidayRegion {
		return false
	}
	for name, p := range s.LentProfiles {
		if name == "" || name != strings.TrimSpace(name) || len(name) > 40 || name == LentNone {
			return false
		}
		if !percent(p.AlwaysPercent) || !percent(p.PerWorkdayPercent) || !percent(p.FloorPercent) || !percent(p.FiveHourPercent) ||
			p.FloorPercent > p.AlwaysPercent || !(p.ReleaseHours >= 0 && p.ReleaseHours <= 24) || p.MaxParallel < 0 || p.MaxParallel > 1000 {
			return false
		}
	}
	known := func(name string) bool {
		_, stored := s.LentProfiles[name]
		_, shipped := defaultLentProfiles[name]
		return stored || shipped
	}
	for email, name := range s.LentEmails {
		if !strings.Contains(email, "@") || !known(name) {
			return false
		}
	}
	for _, c := range s.Accounts {
		if c.LentProfile != "" && c.LentProfile != LentNone && !known(c.LentProfile) {
			return false
		}
	}
	return true
}

// validLentControls bounds the manual controls. Past values mean inactive.
func validLentControls(s Settings, now time.Time) bool {
	limit := now.Add(MaxLentControl)
	for _, c := range s.Accounts {
		if c.PausedUntil != nil && c.PausedUntil.After(limit) || c.UseMoreUntil != nil && c.UseMoreUntil.After(limit) {
			return false
		}
	}
	return true
}

// EffectiveSettings returns the settings with the profiles prepared by e-mail
// applied to the accounts that exist now.
func (s *Service) EffectiveSettings() Settings {
	return s.Settings().withLentEmails(s.accountEmails())
}

// accountEmails must not be called with s.mu held: it asks the credential store.
func (s *Service) accountEmails() map[string]string {
	if s.opts.AccountEmails == nil {
		return nil
	}
	s.mu.RLock()
	prepared := len(s.state.Settings.LentEmails) > 0
	s.mu.RUnlock()
	if !prepared {
		return nil
	}
	return s.opts.AccountEmails()
}

// Lent reports whether an account has a profile, without copying settings.
func (s *Service) Lent(id, email string) bool {
	if s == nil {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	switch s.state.Settings.Accounts[id].LentProfile {
	case "":
		return s.state.Settings.lentEmailProfile(email) != ""
	case LentNone:
		return false
	}
	return true
}
