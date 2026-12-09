package claudereset

import (
	"strings"
	"testing"
	"time"
)

// The scenarios below check the decision against the best choice in ten
// situations. The value model behind "best":
//   - A reset is worth the allowance it restores that is used before the
//     account renews on its own; allowance left at renewal is lost, and one
//     account needs about two days to use a full week.
//   - Spending a grant costs what it would restore if kept: only a short
//     refill at its deadline if it ends before its account renews, up to a
//     whole later week if it outlives that week.
//   - A request refused while a grant could have served it is lost value, but
//     a grant that would only bridge hours to a free renewal is not worth
//     spending.
//   - Unconfirmed evidence never justifies a spend.
// An independent judge that saw only the situations agreed on five of them;
// simulate_test.go plays every choice forward to settle the rest.

func at(s string) time.Time {
	t, err := time.Parse("2006-01-02 15:04", s)
	if err != nil {
		panic(err)
	}
	return t
}

// scenarioAccount is a healthy, eligible account whose readings were taken a
// minute before now and whose Fable window renews with its weekly window.
func scenarioAccount(now time.Time, id string, weeklyUsed float64, renews string, grants ...Grant) Account {
	observed := now.Add(-time.Minute)
	reset := at(renews)
	gs := make([]Grant, len(grants))
	copy(gs, grants)
	return Account{
		ID:      id,
		Healthy: true,
		Observation: Observation{
			ObservedAt: observed,
			Eligible:   true,
			Weekly:     Window{Known: true, Used: weeklyUsed, ResetAt: reset, ObservedAt: observed},
			Fable:      Window{Known: true, Used: 0, ResetAt: reset, ObservedAt: observed},
			Session:    Window{Known: true, Used: 10, ResetAt: now.Add(2 * time.Hour), ObservedAt: observed},
			Grants:     gs,
		},
	}
}

var (
	novemberEnd = at("2026-12-10 22:00")
	decemberEnd = at("2027-01-10 22:00")
	fableEnd    = at("2027-03-09 07:59")
)

func fullReset() Grant  { return weeklyGrant("full-reset-2611", novemberEnd) }
func fableReset() Grant { return fableGrant("launch-2610-fable", fableEnd) }

type scenario struct {
	name  string
	story string
	in    Input
	// want is the sequence of decisions: "wait" or "account/grant/trigger".
	// After each claim the grant is marked spent and the windows it clears
	// read 0%, as a confirmed reset would show.
	want []string
}

func scenarios() []scenario {
	var out []scenario

	// 1. Today's real fleet: one account is used up, but it renews by itself
	// in 9 hours and the fleet has 172 points open. Keep every grant.
	now := at("2026-11-26 18:00")
	out = append(out, scenario{
		name:  "quiet week",
		story: "B is at 100% but renews in 9 h; A and C have room; nothing is refused",
		in: Input{Now: now, Accounts: []Account{
			scenarioAccount(now, "A", 0, "2026-12-02 14:00", fullReset(), fableReset()),
			scenarioAccount(now, "B", 100, "2026-11-27 03:00", fullReset(), fableReset()),
			scenarioAccount(now, "C", 28, "2026-11-27 15:00", fullReset(), fableReset()),
		}},
		want: []string{"wait"},
	})

	// 2. The whole fleet is out and requests are refused. A renews in a day,
	// too soon to use up a refill, and its reset can restore a whole later
	// week. B and C both have days to use a refill; C's reset is worth more
	// kept: at its deadline it would still refill C for 23 hours, B's only
	// for 11. Spend B's.
	now = at("2026-12-01 12:00")
	out = append(out, scenario{
		name:  "whole fleet runs out",
		story: "all three are used up and weekly requests were refused 3 minutes ago",
		in: Input{Now: now, ClaudeDemandAt: now.Add(-3 * time.Minute), Accounts: []Account{
			scenarioAccount(now, "A", 100, "2026-12-02 14:00", fullReset()),
			scenarioAccount(now, "B", 100, "2026-12-04 03:00", fullReset()),
			scenarioAccount(now, "C", 98, "2026-12-04 15:00", fullReset()),
		}},
		want: []string{"B/full-reset-2611/weekly_need"},
	})

	// 3. Out of allowance, but A renews in 20 minutes for free. A week-sized
	// grant is worth far more than 20 minutes of refusals.
	now = at("2026-12-02 13:40")
	out = append(out, scenario{
		name:  "renewal 20 minutes away",
		story: "all three are used up, but A renews at 14:00",
		in: Input{Now: now, ClaudeDemandAt: now, Accounts: []Account{
			scenarioAccount(now, "A", 100, "2026-12-02 14:00", fullReset()),
			scenarioAccount(now, "B", 100, "2026-12-04 03:00", fullReset()),
			scenarioAccount(now, "C", 100, "2026-12-04 15:00", fullReset()),
		}},
		want: []string{"wait"},
	})

	// 4. Only the 5-hour limits block the fleet. No grant clears a 5-hour
	// window, so a reset would serve nothing (even if a refusal were
	// misattributed to the weekly window).
	now = at("2026-12-03 10:00")
	four := []Account{
		scenarioAccount(now, "A", 55, "2026-12-07 14:00", fullReset()),
		scenarioAccount(now, "B", 62, "2026-12-08 03:00", fullReset()),
		scenarioAccount(now, "C", 40, "2026-12-08 15:00", fullReset()),
	}
	for i, renews := range []time.Duration{90 * time.Minute, 3 * time.Hour, 4 * time.Hour} {
		four[i].Session = Window{Known: true, Used: 100, ResetAt: now.Add(renews), ObservedAt: now.Add(-time.Minute)}
	}
	out = append(out, scenario{
		name:  "only 5-hour limits",
		story: "weekly allowance is left everywhere; all 5-hour windows are full",
		in:    Input{Now: now, ClaudeDemandAt: now, Accounts: four},
		want:  []string{"wait"},
	})

	// 5. C's reset was spent two minutes ago, but C's latest reading predates
	// it. A new refusal must not spend B's grant on that old reading.
	now = at("2026-12-01 12:12")
	claimed := at("2026-12-01 12:10")
	five := []Account{
		scenarioAccount(now, "A", 100, "2026-12-02 14:00", fullReset()),
		scenarioAccount(now, "B", 100, "2026-12-04 03:00", fullReset()),
		scenarioAccount(now, "C", 98, "2026-12-04 15:00", fullReset()),
	}
	before := at("2026-12-01 12:09")
	five[2].ObservedAt, five[2].Weekly.ObservedAt, five[2].Fable.ObservedAt = before, before, before
	five[2].LastClaimAt = claimed
	out = append(out, scenario{
		name:  "reset just spent, old reading",
		story: "C was reset at 12:10; its reading is from 12:09; a request was refused at 12:11",
		in: Input{Now: now, ClaudeDemandAt: at("2026-12-01 12:11"), LastNeedClaimAt: claimed, NeedClaims24h: 1,
			Accounts: five},
		want: []string{"wait"},
	})

	// 6. B ran out in the grant's last week, and B renews only 5 hours after
	// the grant ends. Kept, the reset would refill B for 11 hours at its
	// deadline; spent now, B has four days to use it. Spend it now, even
	// though A and C still have room.
	now = at("2026-12-07 09:00")
	out = append(out, scenario{
		name:  "runs out in the grant's last week",
		story: "B is at 96%, renews 12-11 03:00; its full reset ends 12-10 22:00; A and C have room",
		in: Input{Now: now, Accounts: []Account{
			scenarioAccount(now, "A", 30, "2026-12-09 14:00", fullReset(), fableReset()),
			scenarioAccount(now, "B", 96, "2026-12-11 03:00", fullReset(), fableReset()),
			scenarioAccount(now, "C", 40, "2026-12-11 15:00", fullReset(), fableReset()),
		}},
		want: []string{"B/full-reset-2611/expiry", "wait"},
	})

	// 7. Same week, but B still has 40% left. B may never run out before it
	// renews; spending now clears only 60%. Waiting until B runs out, or the
	// grant's final hours, clears more.
	out = append(out, scenario{
		name:  "last week, room left",
		story: "as scenario 6, but B is at 60%",
		in: Input{Now: now, Accounts: []Account{
			scenarioAccount(now, "A", 30, "2026-12-09 14:00", fullReset(), fableReset()),
			scenarioAccount(now, "B", 60, "2026-12-11 03:00", fullReset(), fableReset()),
			scenarioAccount(now, "C", 40, "2026-12-11 15:00", fullReset(), fableReset()),
		}},
		want: []string{"wait"},
	})

	// 8. The full resets' last call: each is lost otherwise, so all three are
	// spent, whatever their usage. The Fable resets run until March: keep.
	now = at("2026-12-10 21:45")
	out = append(out, scenario{
		name:  "final hours",
		story: "full resets end at 22:00; A 12%, B 55%, C 45%",
		in: Input{Now: now, Accounts: []Account{
			scenarioAccount(now, "A", 12, "2026-12-16 14:00", fullReset(), fableReset()),
			scenarioAccount(now, "B", 55, "2026-12-11 03:00", fullReset(), fableReset()),
			scenarioAccount(now, "C", 45, "2026-12-11 15:00", fullReset(), fableReset()),
		}},
		want: []string{"A/full-reset-2611/last_call", "B/full-reset-2611/last_call", "C/full-reset-2611/last_call", "wait"},
	})

	// 9. Fable is out everywhere and a Fable request was refused. Spend a
	// Fable reset, never a full one. Fable draws the weekly window, so draw
	// the weekly allowance that renews first: B's, renewing in 17 hours with
	// 30% left. A's 60% must last six more days.
	now = at("2026-12-03 10:00")
	nine := []Account{
		scenarioAccount(now, "A", 40, "2026-12-09 14:00", fullReset(), fableReset()),
		scenarioAccount(now, "B", 70, "2026-12-04 03:00", fullReset(), fableReset()),
		scenarioAccount(now, "C", 55, "2026-12-04 15:00", fullReset(), fableReset(), fableGrant("launch-2610-fable-6mo", fableEnd)),
	}
	for i := range nine {
		nine[i].Fable.Used = 100
	}
	out = append(out, scenario{
		name:  "Fable out everywhere",
		story: "Fable at 100% on all three; weekly A 40%, B 70%, C 55%",
		in:    Input{Now: now, FableDemandAt: now.Add(-2 * time.Minute), Accounts: nine},
		want:  []string{"B/launch-2610-fable/fable_need"},
	})

	// 10. Old and new monthly resets overlap during a shortage. A's November
	// reset ends tomorrow, 5 hours before A renews: kept, it would refill A
	// only for those hours, so it goes now, before any need claim. B's
	// December reset is kept for January.
	now = at("2026-12-09 12:00")
	out = append(out, scenario{
		name:  "old and new monthly resets overlap",
		story: "all out; A holds the November and December resets, B only December, C none",
		in: Input{Now: now, ClaudeDemandAt: now.Add(-time.Minute), Accounts: []Account{
			scenarioAccount(now, "A", 100, "2026-12-11 03:00", fullReset(), weeklyGrant("full-reset-2612", decemberEnd)),
			scenarioAccount(now, "B", 100, "2026-12-11 15:00", weeklyGrant("full-reset-2612", decemberEnd)),
			scenarioAccount(now, "C", 100, "2026-12-10 08:00"),
		}},
		want: []string{"A/full-reset-2611/expiry"},
	})
	return out
}

func describe(c *Claim) string {
	if c == nil {
		return "wait"
	}
	return c.AccountID + "/" + c.GrantID + "/" + c.Trigger
}

// spend applies a confirmed reset to the input.
func spend(in *Input, c *Claim) {
	for i := range in.Accounts {
		a := &in.Accounts[i]
		if a.ID != c.AccountID {
			continue
		}
		for j := range a.Grants {
			g := &a.Grants[j]
			if g.ID != c.GrantID {
				continue
			}
			g.ResetsLeft--
			if g.ClearsWeek {
				a.Weekly.Used = 0
			}
			if g.ClearsFable {
				a.Fable.Used = 0
			}
		}
	}
}

func TestResetScenariosMakeTheBestDecision(t *testing.T) {
	for i, s := range scenarios() {
		t.Run(s.name, func(t *testing.T) {
			in := s.in
			var got []string
			for range s.want {
				plan := Decide(in)
				got = append(got, describe(plan.Claim))
				if plan.Claim == nil {
					break
				}
				spend(&in, plan.Claim)
			}
			if strings.Join(got, ", ") != strings.Join(s.want, ", ") {
				t.Fatalf("scenario %d (%s): decisions = %v, want %v", i+1, s.story, got, s.want)
			}
		})
	}
}

// The live fleet on 2026-12-09 16:08 UTC, when these rules were deployed: B's
// November reset was spent on 12-07. Neither remaining November reset is worth
// spending early, even if C runs out first: kept for the last call it still
// refills C for 17 hours, and A renews only on 12-16. Both go in the last call.
func TestDecember2026MonthlyResetsGoInTheLastCall(t *testing.T) {
	now := at("2026-12-09 16:08")
	fleet := []Account{
		scenarioAccount(now, "A", 0, "2026-12-16 14:00", fullReset(), fableReset()),
		scenarioAccount(now, "B", 62, "2026-12-11 03:00", fableReset()),
		scenarioAccount(now, "C", 73, "2026-12-11 15:00", fullReset(), fableReset(), fableGrant("launch-2610-fable-6mo", fableEnd)),
	}
	if plan := Decide(Input{Now: now, Accounts: fleet}); plan.Claim != nil {
		t.Fatalf("now: claim = %+v, want none", plan.Claim)
	}
	// Not even if C were used up right now: kept, its grant still refills C
	// for 17 hours at the last call (gain 0.61, below EarlyGain).
	fleet[2].Weekly.Used = 100
	if plan := Decide(Input{Now: now, Accounts: fleet}); plan.Claim != nil {
		t.Fatalf("C used up now: claim = %+v, want none", plan.Claim)
	}
	fleet[2].Weekly.Used = 73
	// C runs out early tomorrow, while A still has room.
	early := at("2026-12-10 06:00")
	for i := range fleet {
		obs := early.Add(-time.Minute)
		fleet[i].ObservedAt, fleet[i].Weekly.ObservedAt, fleet[i].Fable.ObservedAt, fleet[i].Session.ObservedAt = obs, obs, obs, obs
		fleet[i].Session.ResetAt = early.Add(2 * time.Hour)
	}
	fleet[2].Weekly.Used = 100
	if plan := Decide(Input{Now: early, Accounts: fleet}); plan.Claim != nil {
		t.Fatalf("C used up: claim = %+v, want none", plan.Claim)
	}
	last := at("2026-12-10 21:45")
	for i := range fleet {
		obs := last.Add(-time.Minute)
		fleet[i].ObservedAt, fleet[i].Weekly.ObservedAt, fleet[i].Fable.ObservedAt, fleet[i].Session.ObservedAt = obs, obs, obs, obs
	}
	in := Input{Now: last, Accounts: fleet}
	var got []string
	for range 3 {
		plan := Decide(in)
		got = append(got, describe(plan.Claim))
		if plan.Claim == nil {
			break
		}
		spend(&in, plan.Claim)
	}
	if want := "A/full-reset-2611/last_call, C/full-reset-2611/last_call, wait"; strings.Join(got, ", ") != want {
		t.Fatalf("last call: decisions = %v, want %s", got, want)
	}
}
