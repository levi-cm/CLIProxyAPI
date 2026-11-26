package claudereset

import (
	"math"
	"math/rand/v2"
	"os"
	"sort"
	"strconv"
	"testing"
	"time"
)

// deployedDecide is the decision production ran before these rules (776e6036):
// need claims go to the exhausted account that renews last (Fable: the most
// weekly allowance left); a grant that ends before its account renews is spent
// as soon as the account is fully used; any other expiring grant goes in its
// last call. The new rules are checked against it on random fleets, so they
// improve on it in general rather than only in the ten scenarios.
func deployedDecide(in Input) Plan {
	plan := Plan{}
	weekly, fable := restrict(in, in.WeeklyRoute), restrict(in, in.FableRoute)
	plan.Weekly = needScope(weekly, in.ClaudeDemandAt, weeklyHeadroom)
	if plan.Weekly.State == StateSpending {
		if claim := deployedTarget(weekly, ClassWeekly); claim != nil {
			plan.Claim = claim
		} else {
			plan.Weekly.State = StateNoGrant
		}
	}
	plan.Fable = needScope(fable, in.FableDemandAt, fableHeadroom)
	if plan.Fable.State == StateSpending {
		if plan.Claim != nil {
			plan.Fable.State = StateSettling
		} else if claim := deployedTarget(fable, ClassFable); claim != nil {
			plan.Claim = claim
		} else {
			plan.Fable.State = StateNoGrant
		}
	}
	if last := lastCallTarget(in); last != nil {
		plan.Claim = last
	} else if expiring := deployedExpiry(in); expiring != nil {
		plan.Claim = expiring
	}
	return plan
}

func deployedTarget(in Input, class Class) *Claim {
	now := in.Now
	var cands []candidate
	for _, a := range in.Accounts {
		if !a.Healthy || !a.Weekly.fresh(now) || sessionFull(a, now) {
			continue
		}
		c := candidate{account: a, reset: a.Weekly.ResetAt}
		if class == ClassWeekly {
			if !exhausted(a, WindowWeekly, a.Weekly) || a.Weekly.ResetAt.IsZero() || a.Weekly.renewsSoon(now) {
				continue
			}
		} else {
			weekly := a.Weekly.left()
			if !a.Fable.fresh(now) || !exhausted(a, WindowFable, a.Fable) || weekly < HeadroomThreshold ||
				a.Fable.ResetAt.IsZero() || a.Fable.renewsSoon(now) || a.Weekly.renewsSoon(now) {
				continue
			}
			c.score, c.reset = math.Floor(weekly/10), a.Fable.ResetAt
		}
		g, ok := bestGrant(a, class, now)
		if !ok {
			continue
		}
		c.grant = g
		cands = append(cands, c)
	}
	if len(cands) == 0 {
		return nil
	}
	c := pick(cands)
	trigger := TriggerWeeklyNeed
	if class == ClassFable {
		trigger = TriggerFableNeed
	}
	return &Claim{AccountID: c.account.ID, GrantID: c.grant.ID, Class: class, Trigger: trigger}
}

func deployedExpiry(in Input) *Claim {
	now := in.Now
	var best *candidate
	for _, a := range in.Accounts {
		if !a.Healthy || sessionFull(a, now) {
			continue
		}
		for _, g := range a.Grants {
			if g.EndsAt.IsZero() {
				continue
			}
			if ok, _ := Usable(a, g, now); !ok {
				continue
			}
			used, ok := cleared(a, g, now)
			full := g.ClearsWeek && a.Weekly.Used >= 100 || !g.ClearsWeek && g.ClearsFable && a.Fable.Used >= 100
			if !ok || !full {
				continue
			}
			c := candidate{account: a, grant: g, score: used}
			if best == nil || endsBefore(g, best.grant) || (!endsBefore(best.grant, g) && (used > best.score || (used == best.score && a.ID < best.account.ID))) {
				best = &c
			}
		}
	}
	if best == nil {
		return nil
	}
	return &Claim{AccountID: best.account.ID, GrantID: best.grant.ID, Class: best.grant.Class, Trigger: TriggerExpiry}
}

// randomFleet draws a fleet state in the weeks before monthly resets expire.
func randomFleet(r *rand.Rand) Input {
	now := at("2026-12-01 00:00").Add(time.Duration(r.IntN(10*24)) * time.Hour)
	end := now.Add(time.Duration(12+r.IntN(12*24)) * time.Hour)
	in := Input{Now: now}
	for _, id := range []string{"A", "B", "C"} {
		used := float64(r.IntN(101))
		if r.Float64() < 0.4 {
			used = 100
		}
		renews := now.Add(time.Duration(1+r.IntN(7*24*2)) * 30 * time.Minute)
		a := scenarioAccount(now, id, used, renews.Format("2006-01-02 15:04"))
		if r.Float64() < 0.3 {
			a.Fable.Used = 100
		}
		grantEnd := end
		if r.Float64() < 0.3 {
			grantEnd = now.Add(time.Duration(12+r.IntN(20*24)) * time.Hour)
		}
		if r.Float64() < 0.8 {
			a.Grants = append(a.Grants, weeklyGrant("full-reset-2611", grantEnd))
		}
		if r.Float64() < 0.3 {
			a.Grants = append(a.Grants, weeklyGrant("full-reset-2612", grantEnd.Add(30*24*time.Hour)))
		}
		if r.Float64() < 0.5 {
			a.Grants = append(a.Grants, fableReset())
		}
		in.Accounts = append(in.Accounts, a)
	}
	if Decide(in).Weekly.Headroom < HeadroomThreshold {
		in.ClaudeDemandAt = now
	}
	if Decide(in).Fable.Headroom < HeadroomThreshold {
		in.FableDemandAt = now
	}
	return in
}

func TestNewRulesBeatDeployedRulesOnRandomFleets(t *testing.T) {
	if testing.Short() {
		t.Skip("simulation")
	}
	seed, fleets := uint64(2611), 60
	if v, err := strconv.ParseUint(os.Getenv("CLAUDE_RESET_SIM_SEED"), 10, 64); err == nil {
		seed = v
	}
	if v, err := strconv.Atoi(os.Getenv("CLAUDE_RESET_SIM_FLEETS")); err == nil {
		fleets = v
	}
	r := rand.New(rand.NewPCG(seed, seed+1))
	none := constant(0)
	futures := []simFuture{
		{name: "1.6/h", general: constant(1.6), fable: constant(0.1), perSession: 10},
		{name: "2.4/h", general: constant(2.4), fable: constant(0.1), perSession: 20},
		{name: "4/h", general: constant(4), fable: none, perSession: 10},
		{name: "5/h for 36 h, then 1/h", general: phases(5, 36, 1), fable: none, perSession: 20},
		{name: "0.8/h for 1 day, then 3/h", general: phases(0.8, 24, 3), fable: constant(0.3), perSession: 10},
		{name: "0.8/h for 4 days, then 4/h", general: phases(0.8, 96, 4), fable: none, perSession: 20},
	}
	type result struct {
		fleet, future int
		diff          float64
	}
	var results []result
	total := 0.0
	for i := range fleets {
		in := randomFleet(r)
		end := simEnd(in, false)
		for f, future := range futures {
			diff := simulateWith(Decide, in, future, simMove{}, end) - simulateWith(deployedDecide, in, future, simMove{}, end)
			results = append(results, result{i, f, diff})
			total += diff
		}
	}
	sort.Slice(results, func(i, j int) bool { return results[i].diff < results[j].diff })
	better, worse := 0, 0
	for _, x := range results {
		switch {
		case x.diff > 0.5:
			better++
		case x.diff < -0.5:
			worse++
		}
	}
	worst := results[0]
	t.Logf("%d runs: new rules serve %.0f points more in total (%.1f per run); better in %d, worse in %d, equal in %d; worst %.1f (fleet %d, %s), best %+.1f",
		len(results), total, total/float64(len(results)), better, worse, len(results)-better-worse,
		worst.diff, worst.fleet, futures[worst.future].name, results[len(results)-1].diff)
	for _, x := range results[:min(5, len(results))] {
		t.Logf("  %+.1f fleet %d, %s", x.diff, x.fleet, futures[x.future].name)
	}
	if total < 0 {
		t.Fatalf("new rules serve %.0f points less than the deployed rules", -total)
	}
}
