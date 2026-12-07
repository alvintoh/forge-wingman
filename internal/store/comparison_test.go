package store

import (
	"cmp"
	"context"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/firestore"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
	"github.com/alvintoh/forge-wingman/internal/money"
	"github.com/alvintoh/forge-wingman/internal/runner"
)

// The two models a build trial compares. A run whose ticket names neither is
// credited to the one its own build step records.
const (
	defaultModel = "command-code/deepseek/deepseek-v4.1-flash"
	trialModel   = "command-code/xiaomi/mimo-v2.6-pro"
)

// comparedRun is a settled run as the comparison reads it.
type comparedRun struct {
	plan, model, timeOfUse, costDrift string
	outcome                           runner.Outcome
	settledAt                         time.Time
	cost                              money.Micros
	// input and cacheRead are the run's own recorded input tokens: what it read
	// fresh and what its provider served from cache.
	input, cacheRead int64
	// cache is the phase figures the record carries, absent for a run recorded
	// before the phases' figures were recorded at all.
	cache map[string]runner.PhaseCache
	// noSteps writes the document with no step at all, which Finalize never
	// produces (it settles only a run that reached an agent) and the
	// comparison still has to read.
	noSteps bool
	// stepPhase and stepModel are the phase and the model the run's one step
	// records, the build on the run's own label when unset: a run whose ticket
	// named no model is credited to the one its build step names.
	stepPhase runner.Phase
	stepModel string
	// leadingSteps are written ahead of that step.
	leadingSteps []runner.Step
	// wallClock is how long the run took, an hour when unset.
	wallClock time.Duration
	// rewrite is the measurement a merge wrote onto the run's row, absent for
	// a run no merge has reached.
	rewrite *dispatcher.Rewrite
	// size is the ticket's size, S when unset.
	size string
}

// comparedRecord writes id as the run Finalize would leave it, with the
// comparison's own fields set.
func comparedRecord(t *testing.T, client *firestore.Client, id string, c comparedRun) {
	t.Helper()
	tk := runner.Ticket{ID: id, Title: "feat(x): add a file", Size: cmp.Or(c.size, "S"), Body: "Add a file."}
	// A run that has not settled yet has no time of its own, and a zero one
	// would fall below Firestore's own range once the step's own span is taken
	// off it.
	wall := c.wallClock
	if wall == 0 {
		wall = time.Hour
	}
	started := queueAt.Add(-wall)
	if !c.settledAt.IsZero() {
		started = c.settledAt.Add(-wall)
	}
	rec := runner.NewRecord(id, tk, started)
	rec.Plan = c.plan
	rec.ModelLabels = runner.ModelLabels{Build: c.model}
	rec.SettledAt = c.settledAt
	rec.SettledProviderCostMicros = c.cost
	rec.Outcome = c.outcome
	rec.TimeOfUse = c.timeOfUse
	rec.CostDrift = c.costDrift
	if !c.noSteps {
		phase := c.stepPhase
		if phase == "" {
			phase = runner.PhaseBuild
		}
		model := c.stepModel
		if model == "" {
			model = c.model
		}
		tokens := runner.Usage{Input: c.input, CacheRead: c.cacheRead, Cost: c.cost.USD()}
		rec.Steps = append(slices.Clone(c.leadingSteps), runner.Step{
			Phase: phase, Round: 1, Model: model,
			Tokens: tokens, At: started,
		})
		rec.Tokens = tokens
	}
	rec.Cache = c.cache
	if _, err := client.Collection(runsCollection).Doc(id).Set(context.Background(), fields(rec)); err != nil {
		t.Fatal(err)
	}
	if c.rewrite != nil {
		// Through the writer the dispatcher measures with, so the comparison
		// reads the row the product actually leaves.
		if err := NewRewrites(client).Record(context.Background(), id,
			dispatcher.Measured{Rewrite: *c.rewrite, MergedAt: c.settledAt, PR: 1}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestProviderTrailingCostIsTheMeanOfThatProvidersOwnSettledRuns(t *testing.T) {
	_, client := queue(t)
	plan, other := fresh("trail"), fresh("trail-other")
	a, b, c, elsewhere, unsettled := fresh("trail-a"), fresh("trail-b"), fresh("trail-c"),
		fresh("trail-away"), fresh("trail-unsettled")
	forget(t, client, a, b, c, elsewhere, unsettled)
	comparedRecord(t, client, a, comparedRun{plan: plan, model: "command-code/x", settledAt: queueAt, cost: money.Dollar})
	comparedRecord(t, client, b, comparedRun{plan: plan, model: "command-code/x", settledAt: queueAt, cost: 2 * money.Dollar})
	comparedRecord(t, client, c, comparedRun{plan: plan, model: "command-code/x", settledAt: queueAt, cost: 3 * money.Dollar})
	comparedRecord(t, client, elsewhere, comparedRun{plan: other, model: "command-code/x", settledAt: queueAt, cost: 100 * money.Dollar})
	comparedRecord(t, client, unsettled, comparedRun{plan: plan, model: "command-code/x", cost: 100 * money.Dollar})

	mean, sample, err := NewRecords(client).ProviderTrailingCost(context.Background(), plan, queueAt.Add(-time.Hour), "")
	if err != nil {
		t.Fatal(err)
	}
	if mean != 2*money.Dollar || sample != 3 {
		t.Fatalf("trailing cost = %d micros over %d runs, want $2 over this provider's three settled runs", mean, sample)
	}
}

func TestProviderTrailingCostLeavesOutTheRunItCompares(t *testing.T) {
	_, client := queue(t)
	plan := fresh("trail-self")
	a, b, self := fresh("self-a"), fresh("self-b"), fresh("self-run")
	forget(t, client, a, b, self)
	comparedRecord(t, client, a, comparedRun{plan: plan, model: "command-code/x", settledAt: queueAt, cost: money.Dollar})
	comparedRecord(t, client, b, comparedRun{plan: plan, model: "command-code/x", settledAt: queueAt, cost: 2 * money.Dollar})
	comparedRecord(t, client, self, comparedRun{plan: plan, model: "command-code/x", settledAt: queueAt, cost: 6 * money.Dollar})

	mean, sample, err := NewRecords(client).ProviderTrailingCost(context.Background(), plan, queueAt.Add(-time.Hour), self)
	if err != nil {
		t.Fatal(err)
	}
	if mean != 3*money.Dollar/2 || sample != 2 {
		t.Fatalf("trailing cost = %d micros over %d runs, want $1.50 over the two runs it does not name", mean, sample)
	}
}

func TestProviderTrailingCostIsZeroWithoutAnyOfThatProvidersRuns(t *testing.T) {
	_, client := queue(t)
	free := fresh("trail-none")
	forget(t, client, free)
	comparedRecord(t, client, free, comparedRun{plan: fresh("trail-elsewhere"), model: "command-code/x", settledAt: queueAt, cost: money.Dollar})

	mean, sample, err := NewRecords(client).ProviderTrailingCost(context.Background(), fresh("trail-unseen"), queueAt.Add(-time.Hour), "")
	if err != nil {
		t.Fatal(err)
	}
	if mean != 0 || sample != 0 {
		t.Fatalf("trailing cost = %d micros over %d runs, want no average for a provider with no settled runs", mean, sample)
	}
}

func TestComparisonReportsEachModelsRunsAndEachProvidersTimeOfUse(t *testing.T) {
	_, client := queue(t)
	ctx := context.Background()
	plan, model := fresh("cmp"), fresh("cmp-model")
	passed, unchanged, failed := fresh("cmp-passed"), fresh("cmp-unchanged"), fresh("cmp-failed")
	forget(t, client, passed, unchanged, failed)
	comparedRecord(t, client, passed, comparedRun{plan: plan, model: model, settledAt: queueAt,
		cost: money.Dollar, outcome: runner.OutcomePROpened, timeOfUse: runner.TimeOfUsePeak})
	comparedRecord(t, client, unchanged, comparedRun{plan: plan, model: model, settledAt: queueAt.Add(time.Minute),
		cost: 3 * money.Dollar, outcome: runner.OutcomeNoChanges, timeOfUse: runner.TimeOfUsePeak,
		costDrift: "cost $3.0000 is 50% above the $2.0000 average of 6 of this provider's runs"})
	comparedRecord(t, client, failed, comparedRun{plan: plan, model: model, settledAt: queueAt.Add(2 * time.Minute),
		cost: 2 * money.Dollar, outcome: runner.OutcomeAgentFailed, timeOfUse: runner.TimeOfUseOffPeak})

	got, err := NewRecords(client).Comparison(ctx, queueAt.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if m, ok := findModel(got.Models, model); !ok {
		t.Fatalf("models = %+v, want this test's model", got.Models)
	} else if m.Tickets != 3 || m.Passed != 2 || m.CostPerTicket != 2*money.Dollar {
		t.Fatalf("model = %+v, want three tickets, two passed, at $2 each", m)
	}
	if p, ok := findProvider(got.Providers, plan); !ok {
		t.Fatalf("providers = %+v, want this test's provider", got.Providers)
	} else if p.Sample != 3 || p.TrailingCostPerTicket != 2*money.Dollar {
		t.Fatalf("provider = %+v, want the three runs at $2 each", p)
	} else if p.PeakTickets != 2 || p.PeakCost != 4*money.Dollar || p.OffPeakTickets != 1 || p.OffPeakCost != 2*money.Dollar {
		t.Fatalf("provider = %+v, want 2 peak runs at $4 and 1 off-peak at $2", p)
	}
	if len(got.Drifted) != 1 || got.Drifted[0].RunID != unchanged || got.Drifted[0].Provider != plan ||
		got.Drifted[0].Model != model || got.Drifted[0].Cost != 3*money.Dollar {
		t.Fatalf("drifted = %+v, want the flagged run alone", got.Drifted)
	}
	if !slices.IsSortedFunc(got.Models, func(a, b ModelComparison) int { return strings.Compare(a.Model, b.Model) }) ||
		!slices.IsSortedFunc(got.Providers, func(a, b ProviderComparison) int { return strings.Compare(a.Provider, b.Provider) }) {
		t.Fatalf("models %+v or providers %+v are not in a stable order", got.Models, got.Providers)
	}
}

func TestComparisonLeavesOutARunThatReachedNoAgent(t *testing.T) {
	_, client := queue(t)
	plan, ran, stopped := fresh("nosteps"), fresh("nosteps-ran"), fresh("nosteps-stopped")
	forget(t, client, ran, stopped)
	comparedRecord(t, client, ran, comparedRun{plan: plan, model: "command-code/x", settledAt: queueAt, cost: money.Dollar})
	comparedRecord(t, client, stopped, comparedRun{plan: plan, model: "command-code/x", settledAt: queueAt, cost: 100 * money.Dollar, noSteps: true})

	got, err := NewRecords(client).Comparison(context.Background(), queueAt.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Models) != 1 || got.Models[0].Model != "command-code/x" || got.Models[0].Tickets != 1 {
		t.Fatalf("models = %+v, want only the run that reached an agent", got.Models)
	}
	if p, ok := findProvider(got.Providers, plan); !ok {
		t.Fatalf("providers = %+v, want this test's provider", got.Providers)
	} else if p.Sample != 1 || p.TrailingCostPerTicket != money.Dollar {
		t.Fatalf("provider = %+v, want the one run that reached an agent counted once", p)
	}
}

// TestComparisonReportsNoEmptyName: a document that names no model at all — no
// label on the run and no model on a build step — has no model to credit and no
// provider to bill, so it appears under neither rather than under an empty name.
func TestComparisonReportsNoEmptyName(t *testing.T) {
	_, client := queue(t)
	bare := fresh("bare")
	forget(t, client, bare)
	comparedRecord(t, client, bare, comparedRun{settledAt: queueAt, cost: money.Dollar})

	got, err := NewRecords(client).Comparison(context.Background(), queueAt.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if m, ok := findModel(got.Models, ""); ok {
		t.Fatalf("reported a model with no name: %+v", m)
	}
	if p, ok := findProvider(got.Providers, ""); ok {
		t.Fatalf("reported a provider with no name: %+v", p)
	}
}

// TestComparisonCreditsARunToTheModelItsBuildStepRanOn asserts a run is credited
// to the model its own build step ran on, so a run whose ticket named no model
// still reaches the model table, and a record with no build step falls back to
// the label the ticket named (AC1).
func TestComparisonCreditsARunToTheModelItsBuildStepRanOn(t *testing.T) {
	_, client := queue(t)
	plan := fresh("credit")
	named, stale, stopped := fresh("credit-named"), fresh("credit-stale"), fresh("credit-stopped")
	forget(t, client, named, stale, stopped)
	// What a default-model run looks like: the ticket named no model, and the
	// step names the one that built it.
	comparedRecord(t, client, named, comparedRun{plan: plan, settledAt: queueAt,
		cost: money.Dollar, stepModel: trialModel})
	// A ticket whose label does not name what built its run.
	comparedRecord(t, client, stale, comparedRun{plan: plan, model: defaultModel, settledAt: queueAt.Add(time.Minute),
		cost: money.Dollar, stepModel: trialModel})
	// A record that stopped before its build has no build step to credit, so
	// its label is all the comparison has.
	comparedRecord(t, client, stopped, comparedRun{plan: plan, model: defaultModel, settledAt: queueAt.Add(2 * time.Minute),
		cost: money.Dollar, stepPhase: runner.PhasePlan, stepModel: trialModel})

	got, err := NewRecords(client).Comparison(context.Background(), queueAt.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if m, ok := findModel(got.Models, trialModel); !ok || m.Tickets != 2 {
		t.Fatalf("models = %+v, want the two runs whose build step ran on %s", got.Models, trialModel)
	}
	if m, ok := findModel(got.Models, defaultModel); !ok || m.Tickets != 1 {
		t.Fatalf("models = %+v, want the run with no build step credited to its label", got.Models)
	}
}

func TestComparisonSkipsABuildStepThatNamesNoModel(t *testing.T) {
	_, client := queue(t)
	plan, id := fresh("credit-blank"), fresh("credit-blank-run")
	forget(t, client, id)
	comparedRecord(t, client, id, comparedRun{plan: plan, settledAt: queueAt, stepModel: trialModel,
		leadingSteps: []runner.Step{{Phase: runner.PhaseBuild, Round: 1, At: queueAt.Add(-time.Hour)}}})

	got, err := NewRecords(client).Comparison(context.Background(), queueAt.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if m, ok := findModel(got.Models, trialModel); !ok || m.Tickets != 1 {
		t.Fatalf("models = %+v, want the run credited to the first build step that names a model", got.Models)
	}
}

func TestCreditedModelFallsBackToTheTicketsLabelOnlyForABuildThatNamedNoModel(t *testing.T) {
	label := runner.ModelLabels{Build: "p/label"}
	for name, tt := range map[string]struct {
		steps []runner.Step
		want  string
	}{
		"one build model":                   {[]runner.Step{{Phase: runner.PhaseBuild, Model: "p/a"}}, "p/a"},
		"a build that moved models":         {[]runner.Step{{Phase: runner.PhaseBuild, Model: "p/a"}, {Phase: runner.PhaseBuild, Round: 2, Model: "p/b"}}, ""},
		"a build step naming no model":      {[]runner.Step{{Phase: runner.PhaseBuild}}, "p/label"},
		"a run that stopped before a build": {[]runner.Step{{Phase: runner.PhasePlan, Model: "p/plan"}}, "p/label"},
	} {
		if got := creditedModel(runner.Record{ModelLabels: label, Steps: tt.steps}); got != tt.want {
			t.Errorf("%s: creditedModel = %q, want %q", name, got, tt.want)
		}
	}
}

func TestComparisonCreditsNoModelForABuildThatSwitchedModel(t *testing.T) {
	_, client := queue(t)
	plan, fallback, id := fresh("credit-switch"), fresh("credit-switch-fallback"), fresh("credit-switch-run")
	forget(t, client, id)
	// The trial model's build failed over to a fallback, which finished it.
	comparedRecord(t, client, id, comparedRun{plan: plan, settledAt: queueAt, stepModel: fallback,
		leadingSteps: []runner.Step{{Phase: runner.PhaseBuild, Round: 1, Model: trialModel, At: queueAt.Add(-time.Hour)}}})

	got, err := NewRecords(client).Comparison(context.Background(), queueAt.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	for _, model := range []string{trialModel, fallback} {
		if m, ok := findModel(got.Models, model); ok {
			t.Fatalf("model %s = %+v, want a build that switched model credited to neither", model, m)
		}
	}
}

// TestComparisonReportsEachModelsWallClock asserts a model's row carries the mean
// wall-clock minutes of its own runs, each read from the run's start to its
// settlement (AC2).
func TestComparisonReportsEachModelsWallClock(t *testing.T) {
	_, client := queue(t)
	plan, model := fresh("clock"), fresh("clock-model")
	quick, slow := fresh("clock-quick"), fresh("clock-slow")
	forget(t, client, quick, slow)
	comparedRecord(t, client, quick, comparedRun{plan: plan, model: model, settledAt: queueAt, wallClock: 20 * time.Minute})
	comparedRecord(t, client, slow, comparedRun{plan: plan, model: model, settledAt: queueAt.Add(time.Minute), wallClock: 70 * time.Minute})

	got, err := NewRecords(client).Comparison(context.Background(), queueAt.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if m, ok := findModel(got.Models, model); !ok || m.MinutesPerTicket != 45 {
		t.Fatalf("model = %+v (ok %v), want the mean of a 20 and a 70 minute run", m, ok)
	}
}

// TestComparisonReportsEachModelsRewriteRate asserts a model's row carries the
// rewrite rate of the runs a merge has measured, and reads as no measurement at
// all for a model no merge has reached (AC5).
func TestComparisonReportsEachModelsRewriteRate(t *testing.T) {
	_, client := queue(t)
	plan := fresh("rate")
	model, openModel := fresh("rate-model"), fresh("rate-open-model")
	first, second, open := fresh("rate-first"), fresh("rate-second"), fresh("rate-open")
	forget(t, client, first, second, open)
	comparedRecord(t, client, first, comparedRun{plan: plan, model: model, settledAt: queueAt,
		rewrite: &dispatcher.Rewrite{AgentLines: 400, OwnerLines: 100}})
	comparedRecord(t, client, second, comparedRun{plan: plan, model: model, settledAt: queueAt.Add(time.Minute),
		rewrite: &dispatcher.Rewrite{AgentLines: 100, OwnerLines: 50}})
	// A run no merge has reached has no lines behind it, so it is no sample of
	// its model's rate.
	comparedRecord(t, client, open, comparedRun{plan: plan, model: openModel, settledAt: queueAt.Add(2 * time.Minute)})

	got, err := NewRecords(client).Comparison(context.Background(), queueAt.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if m, ok := findModel(got.Models, model); !ok || m.RewriteRate != 0.3 || m.RewriteSample != 2 {
		t.Fatalf("model = %+v (ok %v), want 150 owner lines over 500 agent lines across two runs", m, ok)
	}
	if m, ok := findModel(got.Models, openModel); !ok || m.RewriteRate != 0 || m.RewriteSample != 0 {
		t.Fatalf("model = %+v (ok %v), want a run no merge measured to report no rate", m, ok)
	}
}

func TestComparisonLeavesARunWithUnmeasuredCommitsOutOfTheRewriteRate(t *testing.T) {
	_, client := queue(t)
	plan, model := fresh("rate-gap"), fresh("rate-gap-model")
	whole, partial := fresh("rate-gap-whole"), fresh("rate-gap-partial")
	forget(t, client, whole, partial)
	comparedRecord(t, client, whole, comparedRun{plan: plan, model: model, settledAt: queueAt,
		rewrite: &dispatcher.Rewrite{AgentLines: 400, OwnerLines: 100}})
	// GitHub gave no line counts for one of this PR's commits, so its lines
	// undercount and it is no sample of the rate.
	comparedRecord(t, client, partial, comparedRun{plan: plan, model: model, settledAt: queueAt.Add(time.Minute),
		rewrite: &dispatcher.Rewrite{AgentLines: 10, OwnerLines: 90, UnmeasuredCommits: 1}})

	got, err := NewRecords(client).Comparison(context.Background(), queueAt.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if m, ok := findModel(got.Models, model); !ok || m.RewriteRate != 0.25 || m.RewriteSample != 1 {
		t.Fatalf("model = %+v (ok %v), want only the fully measured run behind the rate", m, ok)
	}
}

func TestComparisonListsDriftedRunsNewestFirst(t *testing.T) {
	_, client := queue(t)
	older, newer := fresh("drift-older"), fresh("drift-newer")
	forget(t, client, older, newer)
	comparedRecord(t, client, older, comparedRun{plan: fresh("drift"), model: "command-code/x", settledAt: queueAt,
		cost: money.Dollar, costDrift: "cost $1.0000 is 100% above the $0.5000 average of 6 of this provider's runs"})
	comparedRecord(t, client, newer, comparedRun{plan: fresh("drift"), model: "command-code/x", settledAt: queueAt.Add(time.Minute),
		cost: 2 * money.Dollar, costDrift: "cost $2.0000 is 100% above the $1.0000 average of 6 of this provider's runs"})

	got, err := NewRecords(client).Comparison(context.Background(), queueAt.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	at := slices.IndexFunc(got.Drifted, func(d DriftedRun) bool { return d.RunID == newer })
	if at != 0 {
		t.Fatalf("drifted = %+v, want the newest flagged run first", got.Drifted)
	}
}

// TestComparisonReportsEachRunsPromptCacheShare asserts the comparison lists
// every settled run that read input with the share of it the provider served
// from cache, newest first, and leaves out a run that read none (AC2). Each run
// also carries its build and plan phases' own figures as a view prints them and
// as the first-request share behind each, and reads as never recorded, with no
// first share, for a run whose record holds none.
func TestComparisonReportsEachRunsPromptCacheShare(t *testing.T) {
	_, client := queue(t)
	plan := fresh("cache")
	cold, warm, hot, none := fresh("cache-cold"), fresh("cache-warm"), fresh("cache-hot"), fresh("cache-none")
	forget(t, client, cold, warm, hot, none)
	comparedRecord(t, client, cold, comparedRun{plan: plan, model: "command-code/x", settledAt: queueAt,
		input: 960, cacheRead: 40})
	comparedRecord(t, client, warm, comparedRun{plan: plan, model: "command-code/x", settledAt: queueAt.Add(time.Minute),
		input: 250, cacheRead: 750})
	comparedRecord(t, client, hot, comparedRun{plan: plan, model: "command-code/x", settledAt: queueAt.Add(2 * time.Minute),
		input: 10, cacheRead: 990, cache: map[string]runner.PhaseCache{
			string(runner.PhaseBuild): {FirstFresh: 10, FirstCached: 90, CachedShare: 0.75},
			string(runner.PhasePlan):  {FirstFresh: 10, FirstCached: 10, CachedShare: 0.25},
		}})
	comparedRecord(t, client, none, comparedRun{plan: plan, model: "command-code/x", settledAt: queueAt.Add(3 * time.Minute)})

	got, err := NewRecords(client).Comparison(context.Background(), queueAt.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	want := []RunCache{
		{RunID: hot, Provider: plan, Model: "command-code/x", CachedShare: 0.99,
			BuildCache: "90% first, 75% phase", PlanCache: "50% first, 25% phase",
			BuildFirstShare: share(0.9), PlanFirstShare: share(0.5),
			SettledAt: queueAt.Add(2 * time.Minute)},
		{RunID: warm, Provider: plan, Model: "command-code/x", CachedShare: 0.75,
			BuildCache: runner.PhaseCacheNotRecorded, PlanCache: runner.PhaseCacheNotRecorded,
			SettledAt: queueAt.Add(time.Minute)},
		{RunID: cold, Provider: plan, Model: "command-code/x", CachedShare: 0.04,
			BuildCache: runner.PhaseCacheNotRecorded, PlanCache: runner.PhaseCacheNotRecorded,
			SettledAt: queueAt},
	}
	if !reflect.DeepEqual(got.Runs, want) {
		t.Fatalf("runs = %+v, want each run that read input, newest first, at %+v", got.Runs, want)
	}
}

// TestComparisonServesNoPlanSharesForARunWithNoPlanStage asserts a run whose
// record holds build and review figures and none for a plan reads its plan as
// none with no first share, its build as figures and a first share, and carries
// nothing of the review phase. The phase figures are a real run's. Its token
// totals are chosen to agree with them: the run's share lies between its two
// phases' own, and its totals hold both phases' first requests.
func TestComparisonServesNoPlanSharesForARunWithNoPlanStage(t *testing.T) {
	_, client := queue(t)
	plan, id := fresh("noplan"), fresh("noplan-run")
	forget(t, client, id)
	comparedRecord(t, client, id, comparedRun{plan: plan, model: "command-code/x", settledAt: queueAt,
		input: 120000, cacheRead: 1080000, cache: map[string]runner.PhaseCache{
			string(runner.PhaseBuild):  {FirstFresh: 1348, FirstCached: 81920, CachedShare: 0.9798857313021004},
			string(runner.PhaseReview): {FirstFresh: 103817, FirstCached: 0, CachedShare: 0.8812872493758102},
		}})

	got, err := NewRecords(client).Comparison(context.Background(), queueAt.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	want := []RunCache{{RunID: id, Provider: plan, Model: "command-code/x", CachedShare: 0.9,
		BuildCache: "98% first, 98% phase", PlanCache: runner.PhaseCacheNone,
		BuildFirstShare: share(0.9838113080655234),
		SettledAt:       queueAt}}
	if !reflect.DeepEqual(got.Runs, want) {
		t.Fatalf("runs = %+v, want %+v", got.Runs, want)
	}
}

// TestComparisonServesAColdPhaseAsAShareOfZeroNotNil asserts a phase whose first
// request read nothing from cache is a share of zero, which is a measurement,
// and is not mistaken for a phase with no share to read.
func TestComparisonServesAColdPhaseAsAShareOfZeroNotNil(t *testing.T) {
	_, client := queue(t)
	plan, id := fresh("coldphase"), fresh("coldphase-run")
	forget(t, client, id)
	comparedRecord(t, client, id, comparedRun{plan: plan, model: "command-code/x", settledAt: queueAt,
		input: 500, cacheRead: 0, cache: map[string]runner.PhaseCache{
			string(runner.PhaseBuild): {FirstFresh: 500, FirstCached: 0, CachedShare: 0},
		}})

	got, err := NewRecords(client).Comparison(context.Background(), queueAt.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	want := []RunCache{{RunID: id, Provider: plan, Model: "command-code/x", CachedShare: 0,
		BuildCache: "0% first, 0% phase", PlanCache: runner.PhaseCacheNone,
		BuildFirstShare: share(0), SettledAt: queueAt}}
	if !reflect.DeepEqual(got.Runs, want) {
		t.Fatalf("runs = %+v, want a cold build phase as zero, not nil: %+v", got.Runs, want)
	}
}

// TestPlanCachesSumsEachPlansTrailingRunsPerPhase asserts a plan's figures are
// its trailing runs' own summed per phase — a phase's first-request tokens with
// the rest, and its whole input read back from those runs' steps — that a plan
// whose runs recorded no figure is left out, and that a window nothing settled
// in reports no plan at all.
func TestPlanCachesSumsEachPlansTrailingRunsPerPhase(t *testing.T) {
	_, client := queue(t)
	plan, quiet := fresh("plancache"), fresh("plancache-quiet")
	hot, cold, bare, planless := fresh("plancache-hot"), fresh("plancache-cold"), fresh("plancache-bare"), fresh("plancache-planless")
	forget(t, client, hot, cold, bare, planless)
	build := map[string]runner.PhaseCache{string(runner.PhaseBuild): {FirstFresh: 10, FirstCached: 90}}
	comparedRecord(t, client, hot, comparedRun{plan: plan, model: "command-code/x", settledAt: queueAt,
		input: 10, cacheRead: 90, cache: build})
	comparedRecord(t, client, cold, comparedRun{plan: plan, model: "command-code/x", settledAt: queueAt.Add(time.Minute),
		input: 90, cacheRead: 10, cache: build})
	comparedRecord(t, client, bare, comparedRun{plan: quiet, model: "command-code/x", settledAt: queueAt.Add(2 * time.Minute),
		input: 10, cacheRead: 90})
	comparedRecord(t, client, planless, comparedRun{plan: "", model: "command-code/x", settledAt: queueAt.Add(3 * time.Minute),
		input: 10, cacheRead: 90, cache: build})

	got, err := NewRecords(client).PlanCaches(context.Background(), queueAt.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	want := PlanCache{string(runner.PhaseBuild): {FirstFresh: 20, FirstCached: 180, CachedShare: 0.5}}
	if !maps.Equal(got[plan], want) {
		t.Fatalf("plan cache = %+v, want %+v", got[plan], want)
	}
	if _, ok := got[""]; ok {
		t.Fatalf("a run with no plan got %+v", got[""])
	}
	if _, ok := got[quiet]; ok {
		t.Fatalf("a plan whose runs recorded no figure got %+v", got[quiet])
	}
	empty, err := NewRecords(client).PlanCaches(context.Background(), queueAt.Add(24*time.Hour))
	if err != nil || len(empty) != 0 {
		t.Fatalf("plan caches in a window nothing settled in = %+v, err %v", empty, err)
	}
}

// share is a pointer to a share, as RunCache holds one.
func share(v float64) *float64 { return &v }

func findModel(models []ModelComparison, model string) (ModelComparison, bool) {
	if at := slices.IndexFunc(models, func(m ModelComparison) bool { return m.Model == model }); at >= 0 {
		return models[at], true
	}
	return ModelComparison{}, false
}

func findProvider(providers []ProviderComparison, provider string) (ProviderComparison, bool) {
	if at := slices.IndexFunc(providers, func(p ProviderComparison) bool { return p.Provider == provider }); at >= 0 {
		return providers[at], true
	}
	return ProviderComparison{}, false
}

func TestModelRecordsCountsEachModelsSettledAndPassedRunsPerSize(t *testing.T) {
	_, client := queue(t)
	model, other := "command-code/"+fresh("records"), "command-code/"+fresh("records-other")
	settled := queueAt
	runs := map[string]comparedRun{
		fresh("rec-s-pass"):    {model: model, size: "S", settledAt: settled, outcome: runner.OutcomePROpened, input: 10, cacheRead: 90},
		fresh("rec-s-nochg"):   {model: model, size: "S", settledAt: settled, outcome: runner.OutcomeNoChanges, input: 20, cacheRead: 80},
		fresh("rec-s-stopped"): {model: model, size: "S", settledAt: settled, outcome: runner.OutcomeStopped, input: 5, cacheRead: 5},
		fresh("rec-m-pass"):    {model: model, size: "M", settledAt: settled, outcome: runner.OutcomePROpened, input: 1, cacheRead: 1},
		fresh("rec-other"):     {model: other, size: "S", settledAt: settled, outcome: runner.OutcomePROpened},
		// Neither counts toward a model: one took no step, one has not settled.
		fresh("rec-nosteps"): {model: model, size: "S", settledAt: settled, outcome: runner.OutcomePROpened, noSteps: true},
		fresh("rec-open"):    {model: model, size: "S", outcome: runner.OutcomePROpened},
	}
	for id, run := range runs {
		forget(t, client, id)
		comparedRecord(t, client, id, run)
	}
	got, err := NewRecords(client).ModelRecords(context.Background(), queueAt.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	got = slices.DeleteFunc(got, func(r dispatcher.ModelRecord) bool { return r.Model != model && r.Model != other })
	want := []dispatcher.ModelRecord{
		{Model: model, Size: "M", Settled: 1, Passed: 1, FreshInput: 1, CacheRead: 1},
		{Model: model, Size: "S", Settled: 3, Passed: 2, FreshInput: 35, CacheRead: 175},
		{Model: other, Size: "S", Settled: 1, Passed: 1},
	}
	slices.SortFunc(want, func(a, b dispatcher.ModelRecord) int {
		return cmp.Or(strings.Compare(a.Model, b.Model), strings.Compare(a.Size, b.Size))
	})
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("records = %+v, want %+v", got, want)
	}
}

func TestModelRecordsMeasuresTheCacheShareFromTheCreditedModelsBuildSteps(t *testing.T) {
	_, client := queue(t)
	model := "command-code/" + fresh("records-share")
	id := fresh("rec-share")
	forget(t, client, id)
	reviewSteps := []runner.Step{
		{Phase: runner.PhaseReview, Round: 1, Model: "command-code/reviewer", Tokens: runner.Usage{Input: 1000, CacheRead: 0}, At: queueAt},
		{Phase: runner.PhasePlan, Round: 1, Model: model, Tokens: runner.Usage{Input: 500}, At: queueAt},
		// A build step no model ran, which the credit ignores too.
		{Phase: runner.PhaseBuild, Round: 1, Tokens: runner.Usage{Input: 300}, At: queueAt},
	}
	comparedRecord(t, client, id, comparedRun{model: model, size: "M", settledAt: queueAt, outcome: runner.OutcomePROpened,
		input: 10, cacheRead: 90, leadingSteps: reviewSteps})
	// The run's own totals hold every step, as Finalize sums them.
	if _, err := client.Collection(runsCollection).Doc(id).Update(context.Background(), []firestore.Update{
		{Path: "tokens.input", Value: int64(1810)}, {Path: "tokens.cache_read", Value: int64(90)},
	}); err != nil {
		t.Fatal(err)
	}
	got, err := NewRecords(client).ModelRecords(context.Background(), queueAt.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	got = slices.DeleteFunc(got, func(r dispatcher.ModelRecord) bool { return r.Model != model })
	want := []dispatcher.ModelRecord{{Model: model, Size: "M", Settled: 1, Passed: 1, FreshInput: 10, CacheRead: 90}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("records = %+v, want only the build step's tokens", got)
	}
}

// TestModelRecordsReadsANegativeBuildStepCountAsZero asserts a build step with
// a negative token count adds nothing to its model's record. The step must not
// net against another step's positive count inside the totals the ranking
// clamps.
func TestModelRecordsReadsANegativeBuildStepCountAsZero(t *testing.T) {
	_, client := queue(t)
	model := "command-code/" + fresh("records-negative")
	id := fresh("rec-negative")
	forget(t, client, id)
	leading := []runner.Step{{Phase: runner.PhaseBuild, Round: 1, Model: model,
		Tokens: runner.Usage{Input: 100, CacheRead: 90}, At: queueAt}}
	comparedRecord(t, client, id, comparedRun{model: model, size: "M", settledAt: queueAt,
		outcome: runner.OutcomePROpened, input: 10, cacheRead: -90, leadingSteps: leading})
	got, err := NewRecords(client).ModelRecords(context.Background(), queueAt.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	got = slices.DeleteFunc(got, func(r dispatcher.ModelRecord) bool { return r.Model != model })
	want := []dispatcher.ModelRecord{{Model: model, Size: "M", Settled: 1, Passed: 1, FreshInput: 110, CacheRead: 90}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("records = %+v, want the negative step count read as zero", got)
	}
}
