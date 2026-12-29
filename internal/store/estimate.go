package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"cloud.google.com/go/firestore"
	"google.golang.org/api/iterator"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
	"github.com/alvintoh/forge-wingman/internal/money"
	"github.com/alvintoh/forge-wingman/internal/runner"
)

// estimateScanLimit bounds the size estimate's scan: a poll reads only the
// latest settled runs of each size, so an estimate never grows with the whole
// run history (AC6).
const estimateScanLimit = 20

// Estimates reads past runs' settled cost and duration to estimate an
// unclaimed run's own (PRD Q4): the mean of the latest estimateScanLimit
// settled runs of the requested size, falling back to the first ever settled
// run — any size — when none exist for that size yet. A brand new system with
// no settled runs at all estimates zero, so its own first runs are what seeds
// every estimate after them, rather than blocking on data that cannot exist
// yet. A settled run whose duration a stored summary could not carry, whose
// recorded usage cost is not a sound dollar figure, or whose settled cost is
// outside the range one record may settle at, is left out of the mean, so one
// corrupt row cannot drive it. A plan step whose amount is not a sound dollar
// figure is left out the same way.
type Estimates struct {
	client *firestore.Client
}

// NewEstimates returns an Estimates backed by client.
func NewEstimates(client *firestore.Client) *Estimates { return &Estimates{client: client} }

// Estimate implements dispatcher.Estimator.
func (e *Estimates) Estimate(ctx context.Context, size string) (dispatcher.Estimate, error) {
	recs, err := e.settledBySize(ctx, size)
	if err != nil {
		return dispatcher.Estimate{}, err
	}
	recs = soundRecords(recs)
	if len(recs) == 0 {
		recs, err = e.firstSettled(ctx)
		if err != nil {
			return dispatcher.Estimate{}, err
		}
		recs = soundRecords(recs)
	}
	return meanEstimate(recs), nil
}

// soundRecords is recs without a record whose phase durations a stored summary
// could not carry, whose recorded usage cost is not a sound dollar figure, or
// whose settled cost is outside the range a record may settle at. A cost
// outside that range is left out rather than clamped: the ceiling is a
// corruption bound on a record's total, which sums the run's attempts, and
// dropping is intended. A size whose every run is unsound falls back like a
// size with no runs.
func soundRecords(recs []runner.Record) []runner.Record {
	var out []runner.Record
	for _, r := range recs {
		if !runner.DurationsInRange(r.DurationsMS) {
			continue
		}
		if !runner.ValidCost(r.Tokens.Cost) {
			continue
		}
		if r.SettledProviderCostMicros < 0 || r.SettledProviderCostMicros > runner.MaxCostMicros {
			continue
		}
		out = append(out, r)
	}
	return out
}

// meanEstimate is the mean cost, in all and by role, and duration over recs; a
// mean over nothing is zero.
func meanEstimate(recs []runner.Record) dispatcher.Estimate {
	if len(recs) == 0 {
		return dispatcher.Estimate{}
	}
	var costSum money.Micros
	var minutesSum int64
	var roles dispatcher.RoleCosts
	for _, r := range recs {
		costSum += r.SettledProviderCostMicros
		addRoles(&roles, r.Steps)
		minutesSum += runner.BillableMinutes(r.DurationsMS)
	}
	n := int64(len(recs))
	count := money.Micros(n)
	return dispatcher.Estimate{
		ProviderCost: costSum / count,
		Roles: dispatcher.RoleCosts{
			Plan: roles.Plan / count, Build: roles.Build / count,
			Review: roles.Review / count, FixReview: roles.FixReview / count,
		},
		Minutes: minutesSum / n,
	}
}

// addRoles adds each step's cost to the role its phase ran in: the build model
// also makes the fix, rebase and gate-repair rounds. A step of another phase, or one whose
// amount is not a sound dollar figure, is left out of every role.
func addRoles(roles *dispatcher.RoleCosts, steps []runner.Step) {
	for _, s := range steps {
		if !runner.ValidCost(s.Tokens.Cost) {
			continue
		}
		cost := money.FromUSD(s.Tokens.Cost)
		switch s.Phase {
		case runner.PhasePlan:
			roles.Plan = roles.Plan.Plus(cost)
		case runner.PhaseBuild, runner.PhaseFix, runner.PhaseRebase, runner.PhaseGateRepair:
			roles.Build = roles.Build.Plus(cost)
		case runner.PhaseReview:
			roles.Review = roles.Review.Plus(cost)
		case runner.PhaseFixReview:
			roles.FixReview = roles.FixReview.Plus(cost)
		case runner.PhaseProjection, runner.PhaseWorktree, runner.PhaseAgentStart,
			runner.PhaseCommit, runner.PhasePR, runner.PhaseHandoff:
		}
	}
}

// settledBySize is the latest estimateScanLimit settled runs of size, newest
// first: the mean of the runs nearest the one being estimated, and a read that
// does not grow with the size's whole history (AC6). The size equality with a
// settled_at order needs the composite index infra/firestore.tf declares. A row
// carrying no settlement is never returned by an ordered query, which is the
// settlement check the scan would otherwise make in Go.
func (e *Estimates) settledBySize(ctx context.Context, size string) ([]runner.Record, error) {
	iter := e.client.Collection(runsCollection).
		Where(sizeField, "==", size).
		OrderBy(settledAtField, firestore.Desc).
		Limit(estimateScanLimit).
		Documents(ctx)
	defer iter.Stop()
	var out []runner.Record
	for {
		snap, err := iter.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("reading runs of size %s: %w", size, err)
		}
		var rec runner.Record
		if err := snap.DataTo(&rec); err != nil {
			return nil, fmt.Errorf("decoding run %s: %w", snap.Ref.ID, err)
		}
		if !rec.SettledAt.IsZero() {
			out = append(out, rec)
		}
	}
	return out, nil
}

// EstimatePlan implements dispatcher.Estimator's plan half: the mean cost and
// duration of the plan phase over past settled runs, gathered the way Estimate
// gathers the run itself and falling back the same way — the size's own
// settled runs, then the first run that ever settled a plan phase of any size,
// then DefaultPlanEstimate. A plan step whose amount is not a sound dollar
// figure is left out, so the fallback is used when the size's own runs carry no
// sound step, and the default when the fallback carries none either. The
// samples are the plan phase single-stage runs ran inside their build, since
// the plan job reports no summary.
func (e *Estimates) EstimatePlan(ctx context.Context, size string) (dispatcher.Estimate, error) {
	recs, err := e.settledBySize(ctx, size)
	if err != nil {
		return dispatcher.Estimate{}, err
	}
	cost, ms, n := planSteps(recs)
	if n == 0 {
		recs, err = e.firstSettled(ctx)
		if err != nil {
			return dispatcher.Estimate{}, err
		}
		cost, ms, n = planSteps(recs)
	}
	if n == 0 {
		return dispatcher.DefaultPlanEstimate, nil
	}
	return dispatcher.Estimate{
		ProviderCost: money.FromUSD(cost / float64(n)),
		Minutes:      runner.BillableMinutes(map[string]int64{string(runner.PhasePlan): ms / n}),
	}, nil
}

// planSteps sums the cost and duration of every plan-phase step across recs,
// leaving out a whole step — its amount, duration and count — whose duration a
// stored summary could not carry or whose amount is not a sound dollar figure
// (finite, not negative and within the per-record ceiling), so no stored step
// can drive the mean. Leaving every step out leaves n zero, which EstimatePlan
// treats like no plan phase at all.
func planSteps(recs []runner.Record) (cost float64, ms int64, n int64) {
	for _, r := range recs {
		for _, s := range r.Steps {
			if s.Phase != runner.PhasePlan || !runner.DurationInRange(s.DurationMS) ||
				!runner.ValidCost(s.Tokens.Cost) {
				continue
			}
			cost += s.Tokens.Cost
			ms += s.DurationMS
			n++
		}
	}
	return cost, ms, n
}

// firstSettled is the first run ever settled, regardless of size — PRD Q4's
// fallback for a size no run has settled yet.
func (e *Estimates) firstSettled(ctx context.Context) ([]runner.Record, error) {
	iter := e.client.Collection(runsCollection).
		Where(settledAtField, ">", time.Time{}).
		OrderBy(settledAtField, firestore.Asc).
		Limit(1).
		Documents(ctx)
	defer iter.Stop()
	snap, err := iter.Next()
	if errors.Is(err, iterator.Done) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading the first settled run: %w", err)
	}
	var rec runner.Record
	if err := snap.DataTo(&rec); err != nil {
		return nil, fmt.Errorf("decoding run %s: %w", snap.Ref.ID, err)
	}
	return []runner.Record{rec}, nil
}
