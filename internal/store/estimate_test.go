package store

import (
	"context"
	"math"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/firestore"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
	"github.com/alvintoh/forge-wingman/internal/money"
	"github.com/alvintoh/forge-wingman/internal/runner"
)

// settledRecord writes id as a settled run of size, with the given cost and
// duration, as runner.Finalize would leave it.
func settledRecord(t *testing.T, client *firestore.Client, id, size string, cost money.Micros, durationMS int64, settledAt time.Time) {
	t.Helper()
	tk := runner.Ticket{ID: id, Title: "feat(x): add a file", Size: size, Body: "Add a file."}
	rec := runner.NewRecord(id, tk, settledAt.Add(-time.Hour))
	rec.SettledAt = settledAt
	rec.SettledProviderCostMicros = cost
	rec.DurationsMS = map[string]int64{"build": durationMS}
	if _, err := client.Collection(runsCollection).Doc(id).Set(context.Background(), fields(rec)); err != nil {
		t.Fatal(err)
	}
}

func TestSoundRecordsLeavesACorruptRecordOut(t *testing.T) {
	good := runner.Record{DurationsMS: map[string]int64{"build": 120_000}}
	bad := runner.Record{DurationsMS: map[string]int64{"build": math.MaxInt64}}
	neg := runner.Record{DurationsMS: map[string]int64{"build": -1}}

	got := soundRecords([]runner.Record{good, bad, neg})
	if len(got) != 1 || got[0].DurationsMS["build"] != 120_000 {
		t.Fatalf("sound records = %+v, want only the good record", got)
	}
}

func TestSoundRecordsLeavesACostOutOfRangeOut(t *testing.T) {
	withCost := func(cost money.Micros, ms int64) runner.Record {
		return runner.Record{DurationsMS: map[string]int64{"build": ms}, SettledProviderCostMicros: cost}
	}

	got := soundRecords([]runner.Record{
		withCost(0, 1_000),
		withCost(runner.MaxCostMicros, 2_000),
		withCost(-1, 3_000),
		withCost(runner.MaxCostMicros+1, 4_000),
	})
	if len(got) != 2 || got[0].DurationsMS["build"] != 1_000 || got[1].DurationsMS["build"] != 2_000 {
		t.Fatalf("sound records = %+v, want zero and the cap in and both bounds out", got)
	}
}

func TestSoundRecordsLeavesACorruptUsageCostOut(t *testing.T) {
	withUsage := func(cost float64) runner.Record {
		// A settled total reads zero because FromUSD maps an unsound usage
		// cost to zero, so only the recorded usage can tell it apart.
		return runner.Record{DurationsMS: map[string]int64{"build": 120_000}, Tokens: runner.Usage{Cost: cost}}
	}

	got := soundRecords([]runner.Record{
		withUsage(0),
		withUsage(math.NaN()),
		withUsage(-1),
		withUsage(1_000_001),
	})
	if len(got) != 1 || got[0].Tokens.Cost != 0 {
		t.Fatalf("sound records = %+v, want only the zero-cost record", got)
	}
}

func TestPlanStepsLeavesACorruptStepOut(t *testing.T) {
	good := runner.Step{Phase: runner.PhasePlan, Tokens: runner.Usage{Cost: 5}, DurationMS: 60_000}
	bad := runner.Step{Phase: runner.PhasePlan, Tokens: runner.Usage{Cost: 6}, DurationMS: math.MaxInt64}
	build := runner.Step{Phase: runner.PhaseBuild, Tokens: runner.Usage{Cost: 7}, DurationMS: 60_000}

	cost, ms, n := planSteps([]runner.Record{{Steps: []runner.Step{good, bad, build}}})
	if cost != 5 || ms != 60_000 || n != 1 {
		t.Fatalf("plan steps = %v cost, %d ms, %d steps, want only the good plan step", cost, ms, n)
	}
}

func TestPlanStepsLeavesAStepWithAnInvalidAmountOut(t *testing.T) {
	good := runner.Step{Phase: runner.PhasePlan, Tokens: runner.Usage{Cost: 5}, DurationMS: 60_000}
	// A step at the per-record ceiling is sound; one above it is corrupt, and
	// dropping the whole step is what keeps it out of the mean.
	atCap := runner.Step{Phase: runner.PhasePlan, Tokens: runner.Usage{Cost: 1_000_000}, DurationMS: 60_000}
	over := runner.Step{Phase: runner.PhasePlan, Tokens: runner.Usage{Cost: 1_000_001}, DurationMS: 60_000}
	nan := runner.Step{Phase: runner.PhasePlan, Tokens: runner.Usage{Cost: math.NaN()}, DurationMS: 60_000}
	posInf := runner.Step{Phase: runner.PhasePlan, Tokens: runner.Usage{Cost: math.Inf(1)}, DurationMS: 60_000}
	negInf := runner.Step{Phase: runner.PhasePlan, Tokens: runner.Usage{Cost: math.Inf(-1)}, DurationMS: 60_000}
	neg := runner.Step{Phase: runner.PhasePlan, Tokens: runner.Usage{Cost: -1}, DurationMS: 60_000}

	cost, ms, n := planSteps([]runner.Record{{Steps: []runner.Step{good, atCap, over, nan, posInf, negInf, neg}}})
	if cost != 1_000_005 || ms != 120_000 || n != 2 {
		t.Fatalf("plan steps = %v cost, %d ms, %d steps, want the good step and the one at the cap", cost, ms, n)
	}
}

func TestEstimateIsTheMeanOfSettledRunsOfTheRequestedSize(t *testing.T) {
	_, client := queue(t)
	size := "S-" + fresh("mean")
	a, b, other := fresh("est-s-a"), fresh("est-s-b"), fresh("est-m")
	forget(t, client, a, b, other)
	settledRecord(t, client, a, size, 2*money.Dollar, 120_000, queueAt)                // 2 minutes
	settledRecord(t, client, b, size, 4*money.Dollar, 180_000, queueAt.Add(time.Hour)) // 3 minutes
	settledRecord(t, client, other, "M-"+size, 100*money.Dollar, 60_000, queueAt)      // a different size, must not be averaged in

	got, err := NewEstimates(client).Estimate(context.Background(), size)
	if err != nil {
		t.Fatal(err)
	}
	if got.ProviderCost != 3*money.Dollar || got.Minutes != 2 {
		t.Fatalf("estimate = %+v, want the mean of the two runs of this size (3 dollars, 2.5m rounded down to 2)", got)
	}
}

func TestEstimateLeavesACorruptRecordOutOfTheMean(t *testing.T) {
	_, client := queue(t)
	size := "S-" + fresh("corrupt-mean")
	good, bad := fresh("est-good"), fresh("est-corrupt")
	forget(t, client, good, bad)
	settledRecord(t, client, good, size, 2*money.Dollar, 120_000, queueAt)
	settledRecord(t, client, bad, size, 100*money.Dollar, math.MaxInt64, queueAt.Add(time.Hour))

	got, err := NewEstimates(client).Estimate(context.Background(), size)
	if err != nil {
		t.Fatal(err)
	}
	if got.ProviderCost != 2*money.Dollar || got.Minutes != 2 {
		t.Fatalf("estimate = %+v, want the good run's cost and 2 minutes alone", got)
	}
}

func TestEstimateLeavesANegativeCostOutOfTheMean(t *testing.T) {
	_, client := queue(t)
	size := "S-" + fresh("negative-cost")
	bad, good := fresh("est-neg-cost"), fresh("est-neg-good")
	forget(t, client, bad, good)
	settledRecord(t, client, bad, size, -5_000_000, 120_000, queueAt)
	settledRecord(t, client, good, size, 1_000_000, 60_000, queueAt.Add(time.Hour))

	got, err := NewEstimates(client).Estimate(context.Background(), size)
	if err != nil {
		t.Fatal(err)
	}
	if got.ProviderCost != 1_000_000 {
		t.Fatalf("estimate = %v, want the sound record's 1000000 alone", got.ProviderCost)
	}
}

func TestEstimateLeavesAnOverCapCostOutOfTheMean(t *testing.T) {
	_, client := queue(t)
	size := "S-" + fresh("over-cap-cost")
	over, good := fresh("est-over-cost"), fresh("est-over-good")
	forget(t, client, over, good)
	// 4611686018427387905 is above the ceiling and half int64's range plus
	// one; with the in-range record beside it nothing overflows, so this pins
	// the upper bound alone.
	settledRecord(t, client, over, size, 4611686018427387905, 120_000, queueAt.Add(time.Hour))
	settledRecord(t, client, good, size, 2*money.Dollar, 60_000, queueAt)

	got, err := NewEstimates(client).Estimate(context.Background(), size)
	if err != nil {
		t.Fatal(err)
	}
	if got.ProviderCost != 2*money.Dollar {
		t.Fatalf("estimate = %v, want the in-range record's cost alone", got.ProviderCost)
	}
}

func TestEstimateFallsBackToTheFirstSoundSettledRunWhenEveryCostIsOutOfRange(t *testing.T) {
	queue(t) // skips without the emulator
	ctx := context.Background()

	// A project of its own, so the first-ever settled run is the one seeded here.
	client, err := firestore.NewClient(ctx, "forge-wingman-test-out-of-range-cost")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	settledRecord(t, client, "est-first-cost", "S-other", 3*money.Dollar, 120_000, queueAt)
	settledRecord(t, client, "est-neg-size", "S-only-neg-cost", -5_000_000, 120_000, queueAt.Add(time.Hour))

	got, err := NewEstimates(client).Estimate(ctx, "S-only-neg-cost")
	if err != nil {
		t.Fatal(err)
	}
	if got.ProviderCost != 3*money.Dollar || got.Minutes != 2 {
		t.Fatalf("estimate = %+v, want the first-ever settled run's figures", got)
	}

	// And the fallback is filtered too: a first-ever run out of range leaves zero.
	empty, err := firestore.NewClient(ctx, "forge-wingman-test-out-of-range-first-cost")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = empty.Close() })
	settledRecord(t, empty, "est-first-neg", "S-any", -5_000_000, 120_000, queueAt)

	if got, err := NewEstimates(empty).Estimate(ctx, "S-unseen"); err != nil || got != (dispatcher.Estimate{}) {
		t.Fatalf("estimate = %+v, err %v, want zero rather than the out-of-range run's figures", got, err)
	}
}

func TestEstimateFallsBackWhenEverySizeRunIsCorrupt(t *testing.T) {
	queue(t) // skips without the emulator
	ctx := context.Background()
	// A project of its own, so the first-ever settled run is the one seeded here.
	client, err := firestore.NewClient(ctx, "forge-wingman-test-corrupt-size")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	settledRecord(t, client, "est-first", "S-other", 3*money.Dollar, 120_000, queueAt)
	settledRecord(t, client, "est-corrupt", "S-only-corrupt", 100*money.Dollar, math.MaxInt64, queueAt.Add(time.Hour))

	got, err := NewEstimates(client).Estimate(ctx, "S-only-corrupt")
	if err != nil {
		t.Fatal(err)
	}
	if got.ProviderCost != 3*money.Dollar || got.Minutes != 2 {
		t.Fatalf("estimate = %+v, want the first-ever settled run's figures", got)
	}
}

func TestEstimateIsZeroWhenTheFirstEverRunIsCorrupt(t *testing.T) {
	queue(t) // skips without the emulator
	ctx := context.Background()
	client, err := firestore.NewClient(ctx, "forge-wingman-test-corrupt-first")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	settledRecord(t, client, "est-corrupt-first", "S-any", 100*money.Dollar, math.MaxInt64, queueAt)

	if got, err := NewEstimates(client).Estimate(ctx, "S-unseen"); err != nil || got != (dispatcher.Estimate{}) {
		t.Fatalf("estimate = %+v, err %v, want zero rather than the corrupt run's figures", got, err)
	}
}

func TestEstimateFallsBackToTheFirstEverSettledRunForAnUnseenSize(t *testing.T) {
	_, client := queue(t)
	// Earlier than any other test in this suite settles a run, so the
	// "first ever" query is deterministic despite the collection being
	// shared across the whole suite.
	veryFirst := queueAt.Add(-100 * 365 * 24 * time.Hour)
	first, later := fresh("est-fallback-first"), fresh("est-fallback-later")
	forget(t, client, first, later)
	settledRecord(t, client, first, "M", 5*money.Dollar, 60_000, veryFirst)
	settledRecord(t, client, later, "M", 9*money.Dollar, 60_000, veryFirst.Add(time.Hour))

	size := "L-" + fresh("unseen") // a size no run has ever been settled at
	got, err := NewEstimates(client).Estimate(context.Background(), size)
	if err != nil {
		t.Fatal(err)
	}
	if got.ProviderCost != 5*money.Dollar {
		t.Fatalf("estimate = %+v, want the first-ever settled run's cost as the fallback", got)
	}
}

func TestEstimateIsZeroWhenNoRunHasEverSettled(t *testing.T) {
	queue(t) // skips without the emulator
	ctx := context.Background()
	// The emulator keeps each project's data apart, and nothing writes to this
	// one, so it is a system with no settled run at all.
	client, err := firestore.NewClient(ctx, "forge-wingman-test-empty")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	if got, err := NewEstimates(client).Estimate(ctx, "M"); err != nil || got != (dispatcher.Estimate{}) {
		t.Fatalf("estimate = %+v, err %v, want zero on a system with no settled run", got, err)
	}
}

func TestEstimateIgnoresARunThatHasNotSettledYet(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	size := "S-" + fresh("mix")
	settledID := fresh("est-mix-settled")
	unsettled := queuedRun(fresh("est-mix-unsettled"), 1)
	unsettled.Ticket.Size = size
	forget(t, client, settledID, unsettled.RunID)
	settledRecord(t, client, settledID, size, 6*money.Dollar, 60_000, queueAt)
	if err := q.Enqueue(ctx, unsettled); err != nil {
		t.Fatal(err)
	}

	got, err := NewEstimates(client).Estimate(ctx, size)
	if err != nil {
		t.Fatal(err)
	}
	if got.ProviderCost != 6*money.Dollar {
		t.Fatalf("estimate = %+v, want only the settled run's cost, unaveraged with the unsettled one", got)
	}
}

func TestEstimateCountsARunAnOldFreeTierClaimSettled(t *testing.T) {
	_, client := queue(t)
	ctx := context.Background()
	size := "S-" + fresh("legacy-free")
	free, paid := fresh("est-legacy-free"), fresh("est-legacy-paid")
	forget(t, client, free, paid)
	settledRecord(t, client, paid, size, 4*money.Dollar, 60_000, queueAt)
	settledRecord(t, client, free, size, 0, 60_000, queueAt)
	writeLegacyClaimFields(t, client, free)

	if got, err := NewEstimates(client).Estimate(ctx, size); err != nil || got.ProviderCost != 2*money.Dollar {
		t.Fatalf("estimate = %+v, err %v, want the free run averaged in like any other", got, err)
	}
}

// settledRecordWithSteps writes id as a settled run of size whose steps carry
// the phases given, as a run that planned inline leaves it.
func settledRecordWithSteps(t *testing.T, client *firestore.Client, id, size string, settledAt time.Time, steps ...runner.Step) {
	t.Helper()
	tk := runner.Ticket{ID: id, Title: "feat(x): add a file", Size: size, Body: "Add a file."}
	rec := runner.NewRecord(id, tk, settledAt.Add(-time.Hour))
	rec.SettledAt = settledAt
	rec.Steps = steps
	if _, err := client.Collection(runsCollection).Doc(id).Set(context.Background(), fields(rec)); err != nil {
		t.Fatal(err)
	}
}

func TestEstimatePlanIsTheMeanOfThePlanPhaseOfSettledRuns(t *testing.T) {
	_, client := queue(t)
	size := "M-" + fresh("plan")
	a, b := fresh("plan-a"), fresh("plan-b")
	forget(t, client, a, b)
	settledRecordWithSteps(t, client, a, size, queueAt,
		runner.Step{Phase: runner.PhasePlan, Tokens: runner.Usage{Cost: 0.04}, DurationMS: 180_000},
		runner.Step{Phase: runner.PhaseBuild, Tokens: runner.Usage{Cost: 2}, DurationMS: 3_600_000})
	settledRecordWithSteps(t, client, b, size, queueAt.Add(time.Hour),
		runner.Step{Phase: runner.PhasePlan, Tokens: runner.Usage{Cost: 0.06}, DurationMS: 300_000})

	got, err := NewEstimates(client).EstimatePlan(context.Background(), size)
	if err != nil {
		t.Fatal(err)
	}
	if got.ProviderCost != money.FromUSD(0.05) || got.Minutes != 4 {
		t.Fatalf("plan estimate = %+v, want the mean of the two plan phases (5 cents, 4 minutes), not the build's", got)
	}
}

func TestEstimatePlanFallsBackToTheColdStartDefaultWhenNoPlanPhaseHasSettled(t *testing.T) {
	_, client := queue(t)
	size := "M-" + fresh("noplan")
	id := fresh("plan-none")
	forget(t, client, id)
	settledRecord(t, client, id, size, 2*money.Dollar, 120_000, queueAt)

	got, err := NewEstimates(client).EstimatePlan(context.Background(), size)
	if err != nil {
		t.Fatal(err)
	}
	if got != dispatcher.DefaultPlanEstimate {
		t.Fatalf("plan estimate = %+v, want the cold-start default %+v", got, dispatcher.DefaultPlanEstimate)
	}
}

func TestEstimatePlanIsTheDefaultWhenEveryStepAmountIsInvalid(t *testing.T) {
	queue(t) // skips without the emulator
	ctx := context.Background()
	// A project of its own, so the fallback's first settled run is the one
	// seeded here.
	client, err := firestore.NewClient(ctx, "forge-wingman-test-plan-invalid-amount")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	settledRecordWithSteps(t, client, "plan-invalid-amount", "M", queueAt,
		runner.Step{Phase: runner.PhasePlan, Tokens: runner.Usage{Cost: math.NaN()}, DurationMS: 60_000},
		runner.Step{Phase: runner.PhasePlan, Tokens: runner.Usage{Cost: math.Inf(1)}, DurationMS: 60_000},
		runner.Step{Phase: runner.PhasePlan, Tokens: runner.Usage{Cost: -1}, DurationMS: 60_000})

	got, err := NewEstimates(client).EstimatePlan(ctx, "M")
	if err != nil {
		t.Fatal(err)
	}
	if got != dispatcher.DefaultPlanEstimate {
		t.Fatalf("plan estimate = %+v, want the cold-start default %+v", got, dispatcher.DefaultPlanEstimate)
	}
}

// The any-size fallback still applies when the requested size's runs carry no
// sound plan step: an invalid step amount is left out of that set, so the first
// ever settled run's sound step is used rather than the default.
func TestEstimatePlanFallsBackToAnotherSizesSoundPlanStep(t *testing.T) {
	queue(t) // skips without the emulator
	ctx := context.Background()
	// A project of its own, so the fallback's first settled run is the one
	// seeded here.
	client, err := firestore.NewClient(ctx, "forge-wingman-test-plan-invalid-fallback")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	settledRecordWithSteps(t, client, "plan-fallback-good", "S-other", queueAt,
		runner.Step{Phase: runner.PhasePlan, Tokens: runner.Usage{Cost: 0.05}, DurationMS: 120_000})
	settledRecordWithSteps(t, client, "plan-fallback-bad", "M", queueAt.Add(time.Hour),
		runner.Step{Phase: runner.PhasePlan, Tokens: runner.Usage{Cost: math.NaN()}, DurationMS: 60_000})

	got, err := NewEstimates(client).EstimatePlan(ctx, "M")
	if err != nil {
		t.Fatal(err)
	}
	if got.ProviderCost != money.FromUSD(0.05) || got.Minutes != 2 {
		t.Fatalf("plan estimate = %+v, want the other size's sound step (5 cents, 2 minutes)", got)
	}
}

// The size estimate reads the latest estimateScanLimit settled runs of its size
// and averages those, so its read does not grow as the size's history does
// (AC6): 40 settled runs cost it 20 reads, and the mean of the latest 20, not
// of all 40.
func TestEstimateReadsOnlyTheLatestSettledRunsOfASize(t *testing.T) {
	reads := new(atomic.Int64)
	client := countingClient(t, reads, new(atomic.Int64), new(atomic.Int64), new(atomic.Int64), false)
	size := "S-" + fresh("estimate-latest")
	var ids []string
	for i := 1; i <= 2*estimateScanLimit; i++ {
		id := fresh("estimate-latest")
		ids = append(ids, id)
		// A dollar for the newest through 40 for the oldest, so the mean of the
		// latest estimateScanLimit runs cannot be the mean of them all.
		settledRecord(t, client, id, size, money.Micros(i)*money.Dollar, 60_000, queueAt.Add(-time.Duration(i)*time.Minute))
	}
	forget(t, client, ids...)
	seeded := reads.Load()

	got, err := NewEstimates(client).Estimate(context.Background(), size)
	if err != nil {
		t.Fatal(err)
	}
	if read := reads.Load() - seeded; read > estimateScanLimit {
		t.Fatalf("the estimate read %d settled runs of size %s, want at most %d", read, size, estimateScanLimit)
	}
	// The $1 run is the newest and the $40 run the oldest, so the latest
	// estimateScanLimit of them average $10.50 where all 40 average $20.50.
	if want := money.FromUSD(10.5); got.ProviderCost != want {
		t.Fatalf("estimate = %v, want %v: the mean of the latest %d settled runs", got.ProviderCost, want, estimateScanLimit)
	}
}
