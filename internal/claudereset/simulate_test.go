package claudereset

import (
	"fmt"
	"math"
	"os"
	"sort"
	"strings"
	"testing"
	"time"
)

// This file plays each scenario forward to check that the decision is the best
// one under uncertainty, instead of trusting the reasoning behind it.
//
// The model: three accounts, each with a weekly window (100 points) and a
// Fable window that renew together every 7 days, and a 5-hour window that
// serves a fixed share of the week. Requests go to the account with allowance
// left whose window renews soonest, Fable requests draw both windows, and
// whatever no account can serve is refused. A reset clears the windows its
// grant clears and leaves the renewal times unchanged.
//
// For each scenario every possible first move is played: the decision under
// test, pausing all claims for a while, and spending any usable grant at once.
// After the first move, Decide drives
// every later step. Each move is scored by the requests it serves over the
// lifetime of the grants, under several futures: light to very heavy demand,
// a burst, and two 5-hour window sizes. The best move has the smallest worst
// loss (regret) against the best move of each future.

// simStep is short enough that every 20-minute last call gets a step.
const simStep = 10 * time.Minute

type simAccount struct {
	id        string
	weekly    float64
	fable     float64
	renew     time.Time
	sessUsed  float64
	sessReset time.Time
	grants    []Grant
	lastClaim time.Time
}

type simFuture struct {
	name string
	// general and fable are demand in points per hour, h hours after start.
	general func(h float64) float64
	fable   func(h float64) float64
	// perSession is the weekly allowance one 5-hour window can serve.
	perSession float64
}

type simWorld struct {
	now         time.Time
	accounts    []simAccount
	lastGeneral time.Time
	lastFable   time.Time
	needClaims  []time.Time
	served      float64
	// policy decides each step; Decide unless a test compares another.
	policy func(Input) Plan
}

func newSimWorld(in Input) *simWorld {
	w := &simWorld{now: in.Now, lastGeneral: in.ClaudeDemandAt, lastFable: in.FableDemandAt, policy: Decide}
	if !in.LastNeedClaimAt.IsZero() {
		w.needClaims = append(w.needClaims, in.LastNeedClaimAt)
	}
	for _, a := range in.Accounts {
		w.accounts = append(w.accounts, simAccount{
			id: a.ID, weekly: a.Weekly.Used, fable: a.Fable.Used, renew: a.Weekly.ResetAt,
			sessUsed: a.Session.Used, sessReset: a.Session.ResetAt,
			grants: append([]Grant(nil), a.Grants...), lastClaim: a.LastClaimAt,
		})
	}
	return w
}

func (w *simWorld) input() Input {
	in := Input{Now: w.now, ClaudeDemandAt: w.lastGeneral, FableDemandAt: w.lastFable}
	for _, at := range w.needClaims {
		if at.After(in.LastNeedClaimAt) {
			in.LastNeedClaimAt = at
		}
		if w.now.Sub(at) < 24*time.Hour {
			in.NeedClaims24h++
		}
	}
	observed := w.now.Add(-time.Minute)
	for _, a := range w.accounts {
		session := Window{Known: true, ObservedAt: observed}
		if !a.sessReset.IsZero() && w.now.Before(a.sessReset) {
			session.Used, session.ResetAt = a.sessUsed, a.sessReset
		}
		in.Accounts = append(in.Accounts, Account{
			ID: a.id, Healthy: true, LastClaimAt: a.lastClaim,
			Observation: Observation{
				ObservedAt: observed, Eligible: true,
				Weekly:  Window{Known: true, Used: a.weekly, ResetAt: a.renew, ObservedAt: observed},
				Fable:   Window{Known: true, Used: a.fable, ResetAt: a.renew, ObservedAt: observed},
				Session: session,
				Grants:  append([]Grant(nil), a.grants...),
			},
		})
	}
	return in
}

func (w *simWorld) apply(c *Claim) {
	for i := range w.accounts {
		a := &w.accounts[i]
		if a.id != c.AccountID {
			continue
		}
		for j := range a.grants {
			g := &a.grants[j]
			if g.ID != c.GrantID || g.ResetsLeft <= 0 {
				continue
			}
			g.ResetsLeft--
			if g.ClearsWeek {
				a.weekly = 0
			}
			if g.ClearsFable {
				a.fable = 0
			}
			a.lastClaim = w.now
			if c.Trigger == TriggerWeeklyNeed || c.Trigger == TriggerFableNeed {
				w.needClaims = append(w.needClaims, w.now)
			}
			return
		}
	}
}

// decide runs the controller's decisions for this step; it claims at most once
// per account, as the settle rules allow.
func (w *simWorld) decide() {
	for range len(w.accounts) {
		plan := w.policy(w.input())
		c := plan.Claim
		if c == nil {
			return
		}
		w.apply(c)
	}
}

func (w *simWorld) renew() {
	for i := range w.accounts {
		a := &w.accounts[i]
		for !w.now.Before(a.renew) {
			a.weekly, a.fable = 0, 0
			a.renew = a.renew.Add(7 * 24 * time.Hour)
		}
		if !a.sessReset.IsZero() && !w.now.Before(a.sessReset) {
			a.sessUsed, a.sessReset = 0, time.Time{}
		}
	}
}

func (w *simWorld) serve(f simFuture, h float64) {
	order := make([]int, len(w.accounts))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(i, j int) bool { return w.accounts[order[i]].renew.Before(w.accounts[order[j]].renew) })
	hours := simStep.Hours()
	route := func(demand float64, fable bool) float64 {
		for _, i := range order {
			if demand <= 1e-9 {
				break
			}
			a := &w.accounts[i]
			room := math.Min(100-a.weekly, (100-a.sessUsed)/100*f.perSession)
			if fable {
				room = math.Min(room, 100-a.fable)
			}
			x := math.Min(demand, room)
			if x <= 1e-9 {
				continue
			}
			if a.sessReset.IsZero() {
				a.sessReset = w.now.Add(5 * time.Hour)
			}
			a.weekly = settle(a.weekly + x)
			a.sessUsed = settle(a.sessUsed + x/f.perSession*100)
			if fable {
				a.fable = settle(a.fable + x)
			}
			w.served += x
			demand -= x
		}
		return demand
	}
	refusedAt := w.now.Add(simStep - time.Minute)
	if route(f.fable(h)*hours, true) > 1e-6 {
		w.lastFable = refusedAt
	}
	if route(f.general(h)*hours, false) > 1e-6 {
		w.lastGeneral = refusedAt
	}
}

// settle rounds away float drift, so a window filled in several steps reads
// exactly 100% used, as the provider reports it.
func settle(used float64) float64 { return math.Round(used*1e6) / 1e6 }

type simMove struct {
	name  string
	claim *Claim        // spent at the start, before Decide runs
	pause time.Duration // no claims at all for this long
}

func simulate(in Input, f simFuture, m simMove, end time.Time) float64 {
	return simulateWith(Decide, in, f, m, end)
}

func simulateWith(policy func(Input) Plan, in Input, f simFuture, m simMove, end time.Time) float64 {
	w := newSimWorld(in)
	w.policy = policy
	start := in.Now
	for first := true; w.now.Before(end); first = false {
		w.renew()
		if first && m.claim != nil {
			w.apply(m.claim)
		}
		if w.now.Sub(start) >= m.pause {
			w.decide()
		}
		w.serve(f, w.now.Sub(start).Hours())
		w.now = w.now.Add(simStep)
	}
	return w.served
}

func constant(rate float64) func(float64) float64 { return func(float64) float64 { return rate } }

// phases is demand at first for the first hours, then later.
func phases(first, hours, later float64) func(float64) float64 {
	return func(h float64) float64 {
		if h < hours {
			return first
		}
		return later
	}
}

// simFutures covers steady demand from light to very heavy, a burst that
// fades, and quiet days followed by heavy demand, where a kept grant is worth
// the most.
func simFutures(fable bool) []simFuture {
	type demand struct {
		name    string
		general func(float64) float64
		fable   func(float64) float64
	}
	none := constant(0)
	var demands []demand
	if fable {
		for _, g := range []float64{0.8, 2.4} {
			for _, fr := range []float64{0.5, 2} {
				demands = append(demands, demand{fmt.Sprintf("general %.1f/h, Fable %.1f/h", g, fr), constant(g), constant(fr)})
			}
		}
		demands = append(demands,
			demand{"general 1.6/h, Fable 2/h for 36 h then 0.2/h", constant(1.6), phases(2, 36, 0.2)},
			demand{"general 1.6/h, Fable 0.2/h for 4 days then 2/h", constant(1.6), phases(0.2, 96, 2)})
	} else {
		for _, g := range []float64{0.8, 1.6, 2.4, 4} {
			demands = append(demands, demand{fmt.Sprintf("%.1f/h", g), constant(g), none})
		}
		demands = append(demands,
			demand{"5/h for 36 h, then 1/h", phases(5, 36, 1), none},
			demand{"0.8/h for 1 day, then 3/h", phases(0.8, 24, 3), none},
			demand{"0.8/h for 4 days, then 4/h", phases(0.8, 96, 4), none})
	}
	var out []simFuture
	for _, d := range demands {
		for _, per := range []float64{10, 20} {
			out = append(out, simFuture{name: fmt.Sprintf("%s, 5-hour window = %.0f%% of a week", d.name, per), general: d.general, fable: d.fable, perSession: per})
		}
	}
	return out
}

func simMoves(in Input, decided *Claim) []simMove {
	moves := []simMove{
		{name: "decision: " + describe(decided)},
		{name: "pause 1 h", pause: time.Hour},
		{name: "pause 6 h", pause: 6 * time.Hour},
		{name: "pause 24 h", pause: 24 * time.Hour},
	}
	for _, a := range in.Accounts {
		for _, g := range a.Grants {
			if ok, _ := Usable(a, g, in.Now); ok {
				moves = append(moves, simMove{name: "spend " + a.ID + "/" + g.ID, claim: &Claim{AccountID: a.ID, GrantID: g.ID, Trigger: "forced"}})
			}
		}
	}
	return moves
}

// simEnd is a week after the last grant that demand can use ends.
func simEnd(in Input, fable bool) time.Time {
	end := in.Now
	for _, a := range in.Accounts {
		for _, g := range a.Grants {
			if (g.Class == ClassWeekly || fable) && g.EndsAt.After(end) {
				end = g.EndsAt
			}
		}
	}
	return end.Add(8 * 24 * time.Hour)
}

func TestResetScenariosAreBestUnderUncertainty(t *testing.T) {
	if testing.Short() {
		t.Skip("simulation")
	}
	for i, s := range scenarios() {
		if !s.in.LastNeedClaimAt.IsZero() {
			// Scenario 5 tests a safety rule on an outdated reading; the
			// simulation always reads current usage.
			continue
		}
		t.Run(s.name, func(t *testing.T) {
			t.Parallel()
			fable := !s.in.FableDemandAt.IsZero()
			futures := simFutures(fable)
			moves := simMoves(s.in, Decide(s.in).Claim)
			end := simEnd(s.in, fable)
			served := make([][]float64, len(moves))
			best := make([]float64, len(futures))
			for m, move := range moves {
				served[m] = make([]float64, len(futures))
				for f, future := range futures {
					served[m][f] = simulate(s.in, future, move, end)
					best[f] = math.Max(best[f], served[m][f])
				}
			}
			worst := make([]float64, len(moves))
			mean := make([]float64, len(moves))
			for m := range moves {
				for f := range futures {
					worst[m] = math.Max(worst[m], best[f]-served[m][f])
					mean[m] += (best[f] - served[m][f]) / float64(len(futures))
				}
			}
			var lines []string
			minWorst := math.Inf(1)
			for m, move := range moves {
				minWorst = math.Min(minWorst, worst[m])
				lines = append(lines, fmt.Sprintf("  %-40s worst loss %6.1f, mean loss %5.1f points", move.name, worst[m], mean[m]))
			}
			t.Logf("scenario %d (%s):\n%s", i+1, s.story, strings.Join(lines, "\n"))
			if worst[0] > minWorst+0.5 || os.Getenv("CLAUDE_RESET_SIM_DETAIL") != "" {
				for f, future := range futures {
					var row []string
					for m, move := range moves {
						row = append(row, fmt.Sprintf("    %-40s served %7.1f  loss %6.1f", move.name, served[m][f], best[f]-served[m][f]))
					}
					t.Logf("  future %s:\n%s", future.name, strings.Join(row, "\n"))
				}
			}
			if worst[0] > minWorst+0.5 {
				t.Fatalf("scenario %d: the decision's worst loss is %.1f points; another move's is %.1f", i+1, worst[0], minWorst)
			}
		})
	}
}
