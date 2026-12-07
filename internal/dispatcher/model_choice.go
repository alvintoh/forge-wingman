package dispatcher

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/alvintoh/forge-wingman/internal/providers"
	"github.com/alvintoh/forge-wingman/internal/runner"
)

// ModelRecord is one build model's settled runs of one size, credited the way
// the store's model comparison credits them: how many settled, how many of
// those passed, and the input tokens they read fresh and from the provider's
// cache.
type ModelRecord struct {
	Model   string
	Size    string
	Settled int
	Passed  int
	// FreshInput and CacheRead are the runs' input tokens read uncached and
	// served from the provider's cache, which the model's cache share is
	// measured from. A count below zero reads as zero in the ranking.
	FreshInput int64
	CacheRead  int64
}

// ModelRecords reads every build model's settled record per size over the runs
// settled at or after since.
type ModelRecords interface {
	ModelRecords(ctx context.Context, since time.Time) ([]ModelRecord, error)
}

// The bar a model clears for a size: at least minEligibleRuns settled runs of
// that size built on it, and at least minPassPercent of them passed.
const (
	minEligibleRuns = 5
	minPassPercent  = 80
)

// The reference token mix a model is priced over: one million input tokens and
// output at 2% of input, the shape measured for this product's runs on its
// vendor's plan. Only the ratio decides the ranking, since every model is
// priced over the same mix; the cache share splits the input per model.
const (
	referenceInputTokens  = 1_000_000
	referenceOutputTokens = 20_000
)

// ReasonNamedByTicket is the reason a run records for a build model its
// ticket's model: label named.
const ReasonNamedByTicket = "named by the ticket"

// MaxModelReasonBytes bounds the reason a run records for its build model; the
// store caps what it writes at it.
const MaxModelReasonBytes = 64

// ChosenReason is the reason a run records for a model the claim chose for
// size at the hour of at, in UTC, since the rates it was ranked by change by
// the hour.
func ChosenReason(size string, at time.Time) string {
	return fmt.Sprintf("cheapest eligible for size %s at %02d:00 UTC", size, at.UTC().Hour())
}

// noEligibleReason is the reason a run of size records for building on the
// default because no candidate cleared the bar and admission.
func noEligibleReason(size string) string { return "no eligible model for size " + size }

// recordsUnreadableReason is the reason a run of size records for building on
// the default because the settled records could not be read.
func recordsUnreadableReason(size string) string { return "model records unreadable for size " + size }

// plansUnreadableReason is the reason a run of size records for building on the
// default because a candidate's plan could not be read, so admission could
// neither refuse nor admit it.
func plansUnreadableReason(size string) string { return "model plans unreadable for size " + size }

// eligible reports whether r clears the bar: enough settled runs, and enough of
// them passed. The rate is compared in whole numbers so 4 of 5 is exactly 80%.
func eligible(r ModelRecord) bool {
	return r.Settled >= minEligibleRuns && r.Passed*100 >= r.Settled*minPassPercent
}

// RankEligible is the models among candidates that clear the bar for size,
// cheapest first: each priced over the reference mix at the rates in force at
// at, its input split by the model's own cache share across every size, ties
// broken by name. A candidate with no rate card, or no record clearing the bar
// for size, is left out, and a record's negative token count reads as zero.
//
// Worked example, off-peak, both models at a 95% cache share over the
// reference mix of 1M input and 20k output tokens:
//
//	deepseek-v4.1-flash: 1M x (0.95 x 0.003 + 0.05 x 0.15) + 20k x 0.6 = $0.02235
//	claude-haiku-5-5:    1M x (0.95 x 0.01  + 0.05 x 0.10) + 20k x 0.5 = $0.02450
//
// so Flash ranks first; at a weekday peak hour its card doubles to $0.04470
// and Haiku ranks first.
func RankEligible(records []ModelRecord, size string, candidates []string, rates func(model string) (providers.Rates, bool), at time.Time) []string {
	fresh, cached := map[string]int64{}, map[string]int64{}
	passed := map[string]bool{}
	for _, r := range records {
		fresh[r.Model], cached[r.Model] = runner.AddTokens(fresh[r.Model], r.FreshInput), runner.AddTokens(cached[r.Model], r.CacheRead)
		if r.Size == size && eligible(r) {
			passed[r.Model] = true
		}
	}
	type priced struct {
		model string
		cost  float64
	}
	var ranked []priced
	for _, model := range candidates {
		card, ok := rates(model)
		if !ok || !passed[model] {
			continue
		}
		share := runner.CachedShare(fresh[model], cached[model])
		r := card.At(at)
		perInputToken := share*r.CacheRead + (1-share)*r.Input
		ranked = append(ranked, priced{model: model,
			cost: (referenceInputTokens*perInputToken + referenceOutputTokens*r.Output) / 1_000_000})
	}
	slices.SortFunc(ranked, func(a, b priced) int {
		return cmp.Or(cmp.Compare(a.cost, b.cost), strings.Compare(a.model, b.model))
	})
	out := make([]string, len(ranked))
	for i, p := range ranked {
		out[i] = p.model
	}
	return out
}

// rankingReference is the instant the weekly ranking prices every model at: a
// Sunday, which no peak window covers (Peak.Covers), so each plan's off-peak
// rates apply whatever hours its card names and the ranking does not move with
// the weekday the refresh ran on. The claim's own ranking prices at its own hour.
var rankingReference = time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)

// RankSizes is where candidates stand on records for each ticket size, S, M and
// L in that order: those clearing the bar in the order RankEligible gives at the
// reference off-peak hour, each with its counts, and every other candidate
// below the bar with its counts, a model with no settled run of the size among
// them. A candidate that clears the bar but has no rate card is in neither
// list, since it cannot be priced.
func RankSizes(records []ModelRecord, candidates []string, rates func(model string) (providers.Rates, bool)) []providers.SizeRanking {
	type key struct{ model, size string }
	counts := make(map[key]providers.RankedModel, len(records))
	cleared := make(map[key]bool, len(records))
	for _, r := range records {
		k := key{r.Model, r.Size}
		counts[k] = providers.RankedModel{Model: r.Model, Settled: r.Settled, Passed: r.Passed}
		cleared[k] = eligible(r)
	}
	var out []providers.SizeRanking
	for _, size := range []string{SizeSmall, SizeMedium, SizeLarge} {
		row := providers.SizeRanking{Size: size}
		ranked := RankEligible(records, size, candidates, rates, rankingReference)
		for _, model := range ranked {
			row.Ranked = append(row.Ranked, counts[key{model, size}])
		}
		for _, model := range candidates {
			if k := (key{model, size}); !cleared[k] {
				count := counts[k]
				count.Model = model
				row.BelowBar = append(row.BelowBar, count)
			}
		}
		out = append(out, row)
	}
	return out
}

// modelChooser gives one poll's unlabelled candidates their build model: the
// settled records are read once, the first time a candidate needs them, and
// each model admission is asked about once per set of labels.
type modelChooser struct {
	ctx     context.Context
	d       Deps
	c       Config
	read    bool
	unread  bool
	records []ModelRecord
	refused map[string]bool
}

// modelChoice is the build model a claim records for a run, and why: a chosen
// model with the version of the rates it was ranked by, the default with the
// reason none was chosen, or nothing at all where the choice does not apply.
type modelChoice struct {
	model, reason, ratesVersion string
}

func newModelChooser(ctx context.Context, d Deps, c Config) *modelChooser {
	return &modelChooser{ctx: ctx, d: d, c: c, refused: map[string]bool{}}
}

// choose is the build model a claim of cand at stage records, and why. A ticket
// that named a build model keeps it, as a retry keeps one an earlier claim chose,
// and a planned run's build keeps what its plan-stage claim recorded: the choice
// does not apply to them, and the store keeps or writes their reason. Otherwise
// the cheapest eligible model admission allows is chosen, and with none the run
// builds on the default for the reason none was chosen: that no candidate
// cleared the bar and admission, that the settled records could not be read, or
// that a candidate's plan could not be read. A poll with no records reader or no
// candidates has none eligible. A free model is never chosen, since moving a run
// onto a free tier is the owner's choice.
//
// Two known limits matter once a second paid plan exists. A chosen model that
// the budget, peak-hour or Go-usage checks then hold defers the run rather than
// falling back to the default. And a chosen model on another plan is judged on
// the default plan's budget, since tierOf reads a non-build claim's budget from
// Config.Budget.
func (m *modelChooser) choose(cand Candidate, stage string, at time.Time) modelChoice {
	if cand.Model != "" || stage == StageBuild {
		return modelChoice{}
	}
	if m.d.ModelRecords == nil || len(m.c.BuildCandidates) == 0 {
		return modelChoice{reason: noEligibleReason(cand.Size)}
	}
	if !m.read {
		m.read = true
		records, err := m.d.ModelRecords.ModelRecords(m.ctx, at.Add(-runner.TrailingWindow))
		if err != nil {
			m.d.Logger.Warn("modelRecordsUnread", "run", cand.RunID, "err", err.Error())
			m.unread = true
		} else {
			m.records = records
		}
	}
	if m.unread {
		return modelChoice{reason: recordsUnreadableReason(cand.Size)}
	}
	plansUnread := false
	for _, model := range RankEligible(m.records, cand.Size, m.c.BuildCandidates, providers.RatesFor, at) {
		if m.c.isFree(model) {
			continue
		}
		allowed, plansRead := m.allows(cand, model)
		if !plansRead {
			plansUnread = true
			continue
		}
		if allowed {
			m.d.Logger.Info("buildModelChosen", "run", cand.RunID, "size", cand.Size, "model", model)
			return modelChoice{model: model, reason: ChosenReason(cand.Size, at), ratesVersion: providers.RatesVersion()}
		}
	}
	if plansUnread {
		return modelChoice{reason: plansUnreadableReason(cand.Size)}
	}
	return modelChoice{reason: noEligibleReason(cand.Size)}
}

// allows reports whether admission lets cand's run build on model beside the
// review and plan models its ticket named, and whether its plan could be read:
// a failed read is neither a refusal nor an admission.
func (m *modelChooser) allows(cand Candidate, model string) (allowed, plansRead bool) {
	labels := runner.ModelLabels{Build: model, Review: cand.ReviewModel, Plan: cand.PlanModels}
	key := strings.Join(append([]string{labels.Build, labels.Review}, labels.Plan...), "\x00")
	if refused, ok := m.refused[key]; ok {
		return !refused, true
	}
	reason, _, err := checkModels(m.ctx, m.d.ModelPlans, labels, m.c.Model, m.c.Plans)
	if err != nil {
		m.d.Logger.Warn("modelConfigLookupFailed", "run", cand.RunID, "model", model, "err", err.Error())
		return false, false
	}
	m.refused[key] = reason != ""
	return reason == "", true
}
