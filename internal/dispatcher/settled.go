package dispatcher

import (
	"context"
	"maps"
	"slices"
	"time"

	"github.com/alvintoh/forge-wingman/internal/money"
	"github.com/alvintoh/forge-wingman/internal/runner"
)

// Settlement is one settled run as a poll's snapshot of the run history holds
// it: the stamps and totals the budget ceilings sum. A run that planned and
// never built carries PlanSettledAt and its plan spend with no settlement.
type Settlement struct {
	SettledAt     time.Time
	PlanSettledAt time.Time
	Plan          string
	Cost          money.Micros
	// Spends is what each recorded model step cost, which may account for less
	// than Cost: a retry's row keeps its earlier attempts' cost and not their steps.
	Spends   []ModelSpend
	Minutes  int64
	PlanCost money.Micros
	// PlanSpends is what each plan stage booked, by the models it was reserved for.
	PlanSpends  []ModelSpend
	PlanMinutes int64
	// PlanModel is the model the recorded plan came from, empty when none is. It
	// prices PlanCost on a row settled before PlanSpends was kept.
	PlanModel string
}

// SettledHistory is the settled run history one poll reads once: every run
// whose settlement, or whose plan stage's settlement, falls inside the widest
// window the poll's budgets reach back over. Every candidate's ceilings are
// then summed from it in memory, so the history costs a poll one read however
// many candidates it walks (AC1).
type SettledHistory []Settlement

// HistoryLoader loads one poll's snapshot of the settled run history: a poll
// builds one loader and hands it to every claim it walks and to its delegation,
// so the history costs one read however many candidates are queued, and it is
// read only once a candidate reaches its budget ceilings, so a poll whose
// candidates a non-budget limit holds reads none of it (AC1, AC5). Nil means the
// claimant holds no snapshot and reads the history in its own transaction.
type HistoryLoader func() (SettledHistory, error)

// newHistoryLoader is the loader one poll shares: the first caller reads the
// settled history at since, every later one reuses that snapshot.
func newHistoryLoader(ctx context.Context, q Queue, since time.Time) HistoryLoader {
	var (
		history SettledHistory
		err     error
		read    bool
	)
	return func() (SettledHistory, error) {
		if !read {
			read = true
			history, err = q.SettledHistory(ctx, since)
		}
		return history, err
	}
}

// Sums is the settled spend cfg's ceilings measure at at for model's own plan:
// what the runs that ended inside each window settled for, plus the reserved
// estimate their plan stages booked. A provider window holds each cost as
// cfg.Limits charges it; the model cap and cash hold plain dollars.
func (h SettledHistory) Sums(cfg BudgetConfig, model string, at time.Time) Settled {
	plan := runner.Provider(model)
	settled := Settled{Windows: make([]money.Micros, len(cfg.ProviderWindows))}
	charged := make(SettledHistory, len(h))
	for i, s := range h {
		charged[i] = s.charged(cfg.Limits)
	}
	for i, w := range cfg.ProviderWindows {
		settled.Windows[i] = charged.windowSpend(w, plan, at)
	}
	if modelCap, ok := cfg.ModelCaps[model]; ok {
		settled.ModelCap = h.windowSpend(modelCap, plan, at)
	}
	cashSince := cfg.Cash.Since(at)
	settled.CashCost, settled.CashMinutes = h.settledSince(cashSince, "")
	planCost, planMinutes := h.planSince(cashSince, "")
	settled.CashCost += planCost
	settled.CashMinutes += planMinutes
	return settled
}

// charged is what the settlement's own cost and its plan stage's count as
// against limits.
func (s Settlement) charged(limits ModelLimits) Settlement {
	s.Cost = limits.charge(s.Cost, s.Spends...)
	planned := s.PlanSpends
	if len(planned) == 0 {
		planned = []ModelSpend{{Models: []string{s.PlanModel}, Cost: s.PlanCost}}
	}
	s.PlanCost = limits.charge(s.PlanCost, planned...)
	return s
}

// windowSpend is what window holds at at for plan's own runs: what they settled
// for plus the reserved estimate of their plan stages, so a plan is counted
// against the ceiling it was checked against and never twice.
func (h SettledHistory) windowSpend(w Window, plan string, at time.Time) money.Micros {
	cost, _ := h.settledSince(w.Since(at), plan)
	planCost, _ := h.planSince(w.Since(at), plan)
	return cost.Plus(planCost)
}

// settledSince sums the runs settled at or after since that are on plan.
func (h SettledHistory) settledSince(since time.Time, plan string) (money.Micros, int64) {
	var cost money.Micros
	var minutes int64
	for _, s := range h {
		if s.SettledAt.IsZero() || s.SettledAt.Before(since) || !s.onPlan(plan) {
			continue
		}
		cost = cost.Plus(s.Cost)
		minutes += s.Minutes
	}
	return cost, minutes
}

// planSince sums the plan stages settled at or after since that are on plan: a
// run that planned and never built counts here alone, which is what it cost.
func (h SettledHistory) planSince(since time.Time, plan string) (money.Micros, int64) {
	var cost money.Micros
	var minutes int64
	for _, s := range h {
		if s.PlanSettledAt.IsZero() || s.PlanSettledAt.Before(since) || !s.onPlan(plan) {
			continue
		}
		cost = cost.Plus(s.PlanCost)
		minutes += s.PlanMinutes
	}
	return cost, minutes
}

// onPlan reports whether the settlement's run is on plan, every run being on
// plan "". A run settled before plans were recorded is on the default model's
// plan, as the store reads it.
func (s Settlement) onPlan(plan string) bool {
	if plan == "" {
		return true
	}
	if s.Plan != "" {
		return s.Plan == plan
	}
	return plan == runner.Provider(runner.DefaultModel())
}

// historySince is the earliest moment the budgets a poll admits against reach
// back to: its own, every other paid plan a claimed run may be on, and the free
// tier's. A claim's ceilings are summed from the poll's one snapshot of the
// settled history, so that snapshot must cover every window any of them measures.
func (c Config) historySince(at time.Time) time.Time {
	budgets := make([]BudgetConfig, 0, len(c.PlanBudgets)+2)
	budgets = append(budgets, c.Budget)
	for _, p := range c.PlanBudgets {
		budgets = append(budgets, p.Budget)
	}
	budgets = append(budgets, c.Budget.lastResort())
	since := at
	for _, b := range budgets {
		if s := b.Since(at); s.Before(since) {
			since = s
		}
	}
	return since
}

// Since is the earliest moment any of cfg's ceilings reaches back to from at.
func (cfg BudgetConfig) Since(at time.Time) time.Time {
	since := cfg.Cash.Since(at)
	for _, w := range slices.Concat(cfg.ProviderWindows, slices.Collect(maps.Values(cfg.ModelCaps))) {
		if s := w.Since(at); s.Before(since) {
			since = s
		}
	}
	return since
}
