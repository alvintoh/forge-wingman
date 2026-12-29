package store

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
	"github.com/alvintoh/forge-wingman/internal/money"
	"github.com/alvintoh/forge-wingman/internal/runner"
)

// limitedPlan is a $60 plan whose costly model has $15 a month and whose
// generous one has $100, so a five-hour window holds a fifth of $60.
func limitedPlan(t *testing.T) (cfg dispatcher.BudgetConfig, plan string) {
	t.Helper()
	plan = fresh("limits-plan")
	cfg, ok := dispatcher.BudgetConfig{
		ProviderWindows: []dispatcher.Window{
			{Name: windowName, Period: 5 * time.Hour, Limit: 20 * money.Dollar},
			{Name: "month", Period: 720 * time.Hour, Limit: 60 * money.Dollar},
		},
		Cash:   historyBudget.Cash,
		Runner: historyBudget.Runner,
	}.WithModelLimits(map[string]money.Micros{plan + "/costly": 15 * money.Dollar, plan + "/generous": 100 * money.Dollar})
	if !ok {
		t.Fatal("the limits were not applied")
	}
	return cfg, plan
}

func TestSpendChargesEachRecordedStepToItsOwnModel(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	cfg, plan := limitedPlan(t)
	at := queueAt.Add(time.Minute)
	// $1 costly (4), $5 generous (3) and $0.50 of an earlier attempt (2), beside
	// a $0.25 plan stage on the generous model (0.15).
	seedRow(t, client, fresh("limits-settled"), map[string]any{
		planField: plan, settledAtField: queueAt, settledProviderCostField: int64(6_500_000),
		planSettledAtField: queueAt, planSpendMicrosField: int64(250_000), planModelField: plan + "/generous",
		stepsField: []runner.Step{
			{Phase: runner.PhaseBuild, Model: plan + "/generous", Tokens: runner.Usage{Cost: 5}},
			{Phase: runner.PhaseReview, Model: plan + "/costly", Tokens: runner.Usage{Cost: 1}},
		},
	})
	snapshot := func() (dispatcher.SettledHistory, error) { return q.SettledHistory(ctx, cfg.Since(at)) }
	want := []money.Micros{9_150_000, 9_150_000}
	for name, history := range map[string]dispatcher.HistoryLoader{"the poll's snapshot": snapshot, "the store's own scan": nil} {
		_, settled, err := q.Spend(ctx, cfg, plan+"/generous", at, history)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(settled.Windows, want) {
			t.Errorf("%s charges %v, want %v", name, settled.Windows, want)
		}
	}
}

func TestTryClaimChargesARunInFlightByTheSplitItsClaimBooked(t *testing.T) {
	type part struct {
		model string
		cost  money.Micros
	}
	for name, tt := range map[string]struct {
		parts   []part
		binding string
	}{
		// Of the window's 12: $4 is 2.40 on the $100 model and 16 on the $15 one.
		"on the generous model":              {parts: []part{{"/generous", 4 * money.Dollar}}},
		"on the costly model":                {parts: []part{{"/costly", 4 * money.Dollar}}, binding: windowName},
		"a tenth of it on the costly model":  {parts: []part{{"/generous", 3_600_000}, {"/costly", 400_000}}},
		"most of it in no part":              {parts: []part{{"/generous", money.Dollar}}, binding: windowName},
		"no split, as an older claim booked": {binding: windowName},
	} {
		t.Run(name, func(t *testing.T) {
			q, client := queue(t)
			ctx := context.Background()
			cfg, plan := limitedPlan(t)
			running, waiting := queuedRun(fresh("limits-running"), 1), queuedRun(fresh("limits-waiting"), 2)
			forget(t, client, running.RunID, waiting.RunID)
			resetLedger(t, client, 5)
			for _, run := range []dispatcher.Queued{running, waiting} {
				if err := q.Enqueue(ctx, run); err != nil {
					t.Fatal(err)
				}
			}
			var spends []dispatcher.ModelSpend
			for _, p := range tt.parts {
				spends = append(spends, dispatcher.ModelSpend{Models: []string{plan + p.model}, Cost: p.cost})
			}
			facts := openFacts
			facts.Model = plan + "/generous"
			// The first claim is admitted by the plan's plain windows.
			if ok, binding, err := q.TryClaim(ctx, running.RunID, queueAt, generousBudget, facts,
				dispatcher.Reservation{ProviderCost: 4 * money.Dollar, Spends: spends}); err != nil || !ok {
				t.Fatalf("ok = %v, binding = %q, err = %v, want the first run claimed", ok, binding, err)
			}
			ok, binding, err := q.TryClaim(ctx, waiting.RunID, queueAt.Add(time.Minute), cfg, facts, dispatcher.Reservation{
				ProviderCost: money.Dollar, Spends: []dispatcher.ModelSpend{{Models: []string{facts.Model}, Cost: money.Dollar}}})
			if err != nil {
				t.Fatal(err)
			}
			if ok != (tt.binding == "") || binding != tt.binding {
				t.Fatalf("ok = %v, binding = %q, want binding %q", ok, binding, tt.binding)
			}
		})
	}
}

// One entry's split past its own cost must not stand in for another's missing one.
func TestAnOlderReservationIsNotCoveredByAnothersSplit(t *testing.T) {
	got := reservedTotals(ledgerDoc{Reservations: map[string]reservationEntry{
		"new": {ProviderCostMicros: 10, Spends: []reservedSpend{{Models: []string{"p/generous"}, Cost: 12}}},
		"old": {ProviderCostMicros: 5},
	}})
	var unnamed money.Micros
	for _, s := range got.Spends {
		if len(s.Models) == 0 {
			unnamed += s.Cost
		}
	}
	if got.ProviderCost != 15 || unnamed != 5 {
		t.Fatalf("reserved %d with %d on no model, want 15 with the older 5", got.ProviderCost, unnamed)
	}
}

func TestEstimateSplitsTheMeanCostByRole(t *testing.T) {
	_, client := queue(t)
	size := "M-" + fresh("roles")
	step := func(phase runner.Phase, usd float64) runner.Step {
		return runner.Step{Phase: phase, Model: "p/any", Tokens: runner.Usage{Cost: usd}}
	}
	// $4 of attempts and $2, a mean of $3.
	for id, row := range map[string]map[string]any{
		fresh("roles-a"): {settledProviderCostField: int64(4_000_000), stepsField: []runner.Step{
			step(runner.PhasePlan, 0.2), step(runner.PhaseBuild, 1), step(runner.PhaseReview, 0.3), step(runner.PhaseFixReview, 0.1),
			step(runner.PhaseBuild, 0.4), step(runner.PhaseFix, 0.2), step(runner.PhaseRebase, 0.3), step("gate-repair", 0.1),
			step(runner.PhaseReview, 1_000_001), step(runner.PhaseHandoff, 0.5),
		}},
		fresh("roles-b"): {settledProviderCostField: int64(2_000_000), stepsField: []runner.Step{step(runner.PhaseBuild, 2)}},
	} {
		row[sizeField], row[settledAtField] = size, queueAt
		seedRow(t, client, id, row)
	}
	got, err := NewEstimates(client).Estimate(context.Background(), size)
	if err != nil {
		t.Fatal(err)
	}
	want := dispatcher.Estimate{ProviderCost: 3 * money.Dollar,
		Roles: dispatcher.RoleCosts{Plan: 100_000, Build: 2 * money.Dollar, Review: 150_000, FixReview: 50_000}}
	if got != want {
		t.Fatalf("estimate = %+v, want %+v", got, want)
	}
}

// Two plans on models of different limits, each priced at its own however the
// replan's stage ended.
func TestAReplanOnAnotherModelKeepsTheFirstPlansPrice(t *testing.T) {
	settle := func(ctx context.Context, q *Queue, id string, attempt int) error {
		if err := NewRecords(q.client).WritePlan(ctx, id, runner.PlanRecord{Files: []string{"a.go"}, BaseSHA: "base", SettledAt: queueAt}); err != nil {
			return err
		}
		return q.SettlePlan(ctx, id, attemptOf(attempt))
	}
	for name, replan := range map[string]func(ctx context.Context, q *Queue, id string, attempt int) error{
		"settled": settle,
		"suspended": func(ctx context.Context, q *Queue, id string, _ int) error {
			return q.Suspend(ctx, id, storeDecision, "", queueAt)
		},
		"stopped": func(ctx context.Context, q *Queue, id string, _ int) error {
			return q.Stop(ctx, id, runner.StopPlanStageFailed, "failed", queueAt)
		},
	} {
		t.Run(name, func(t *testing.T) {
			q, client := queue(t)
			ctx := context.Background()
			cfg, plan := limitedPlan(t)
			run := queuedRun(fresh("limits-replan"), 1)
			forget(t, client, run.RunID)
			resetLedger(t, client, 5)
			if err := q.Enqueue(ctx, run); err != nil {
				t.Fatal(err)
			}
			facts := openFacts
			facts.Model = plan + "/generous"
			claim := func(model string) {
				t.Helper()
				if ok, binding, err := q.TryClaim(ctx, run.RunID, queueAt, generousBudget, facts, dispatcher.Reservation{Stage: dispatcher.StagePlan,
					ProviderCost: money.Dollar, Spends: []dispatcher.ModelSpend{{Models: []string{plan + model}, Cost: money.Dollar}}}); err != nil || !ok {
					t.Fatalf("ok = %v, binding = %q, err = %v, want the plan claimed", ok, binding, err)
				}
			}
			claim("/generous")
			if err := settle(ctx, q, run.RunID, 0); err != nil {
				t.Fatal(err)
			}
			requeued, err := q.RequeueForReplan(ctx, run.RunID, queueAt, unreadPull(t))
			if err != nil {
				t.Fatal(err)
			}
			claim("/costly")
			if err := replan(ctx, q, run.RunID, requeued.Attempt); err != nil {
				t.Fatal(err)
			}
			_, settled, err := q.Spend(ctx, cfg, plan+"/generous", queueAt.Add(time.Minute), nil)
			if err != nil {
				t.Fatal(err)
			}
			// $1 of $100 is 0.60 of the $60 month and $1 of $15 is 4.00.
			if settled.Windows[0] != 4_600_000 || settled.CashCost < 2*money.Dollar {
				t.Fatalf("windows = %v, cash = %d, want 4.60 charged and the $2 kept in cash", settled.Windows, settled.CashCost)
			}
		})
	}
}
