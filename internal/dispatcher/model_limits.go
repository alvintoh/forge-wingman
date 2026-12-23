package dispatcher

import (
	"cmp"
	"maps"
	"slices"

	"github.com/alvintoh/forge-wingman/internal/money"
	"github.com/alvintoh/forge-wingman/internal/providers"
	"github.com/alvintoh/forge-wingman/internal/runner"
)

// ModelSpend is a cost and the models that may have incurred it: one where the
// record names it, several where a claim may fall back from one to another, and
// none where nothing recorded it.
type ModelSpend struct {
	Models []string
	Cost   money.Micros
}

// ModelLimits are the monthly limits a plan publishes per model, which share one
// allowance: $1.50 on a model limited to $15 uses 10% of the month. A cost is
// charged at that share of the plan's own month, so the shares of all models add
// up and the plan's windows can meter them. The zero value charges a cost as it is.
type ModelLimits struct {
	month    money.Micros
	byModel  map[string]money.Micros
	tightest money.Micros
}

// WithModelLimits is cfg counting each model against its own monthly limit, its
// windows set to the share of the plan's month each allows. It is cfg unchanged,
// and false, with no limits, or when cfg has no month window or one of a period
// no share is published for.
func (cfg BudgetConfig) WithModelLimits(limits map[string]money.Micros) (BudgetConfig, bool) {
	var month money.Micros
	for _, w := range cfg.ProviderWindows {
		share, known := providers.WindowShare(w.Limit, w.Period)
		if !known {
			return cfg, false
		}
		// The month is the one window whose share is the whole limit.
		if share == w.Limit {
			month = w.Limit
		}
	}
	if len(limits) == 0 || month <= 0 {
		return cfg, false
	}
	windows := slices.Clone(cfg.ProviderWindows)
	for i, w := range windows {
		windows[i].Limit, _ = providers.WindowShare(month, w.Period)
	}
	tightest := month
	for _, limit := range limits {
		tightest = min(tightest, limit)
	}
	cfg.ProviderWindows = windows
	cfg.Limits = ModelLimits{month: month, byModel: maps.Clone(limits), tightest: tightest}
	return cfg, true
}

// charge is what cost counts as against the plan's windows, spends saying which
// models incurred how much of it. What spends does not account for is charged at
// the plan's tightest limit, so an unrecorded model is never undercounted.
func (l ModelLimits) charge(cost money.Micros, spends ...ModelSpend) money.Micros {
	if l.month <= 0 {
		return cost
	}
	var charged, accounted money.Micros
	for _, s := range spends {
		charged = charged.Plus(s.Cost.ScaleUp(l.month, l.limitOf(s.Models)))
		accounted = accounted.Plus(s.Cost)
	}
	if rest := cost - accounted; rest > 0 {
		charged = charged.Plus(rest.ScaleUp(l.month, l.tightest))
	}
	return charged
}

// limitOf is the tightest limit among models: the plan's month for a model that
// has none of its own, and the plan's tightest when a model is not known.
func (l ModelLimits) limitOf(models []string) money.Micros {
	if len(models) == 0 || slices.Contains(models, "") {
		return l.tightest
	}
	tightest := l.month
	for i, model := range models {
		limit, ok := l.byModel[model]
		if !ok {
			limit = l.month
		}
		if i == 0 || limit < tightest {
			tightest = limit
		}
	}
	return tightest
}

// roleModels are the models one claim will run in each role: every one its
// dispatch sends for the plan and the review, whose later ones are fallbacks.
type roleModels struct {
	plan, review     []string
	build, fixReview string
}

// modelsToRun are the models cand's claim will run, build being the one it is
// judged on: what its ticket named, then the owner's saved choice, then the
// defaults, the order the run workflow resolves them in.
func modelsToRun(cand Candidate, build string, saved runner.ModelChoice) roleModels {
	models := roleModels{
		plan: cand.PlanModels, build: cmp.Or(cand.Model, saved.Build, build),
		fixReview: firstOf(runner.DefaultFixReviewModels()),
	}
	if len(models.plan) == 0 {
		models.plan = []string{cmp.Or(saved.Plan, runner.DefaultPlanModel())}
	}
	switch {
	case cand.ReviewModel != "":
		models.review = []string{cand.ReviewModel}
	case saved.Review != "":
		models.review = savedReviewModels(saved)
	default:
		models.review = runner.DefaultReviewModels()
	}
	return models
}

// firstOf is the first of models, empty when there is none.
func firstOf(models []string) string {
	if len(models) == 0 {
		return ""
	}
	return models[0]
}

// spends is est split over the models this claim will run: past runs say what
// each role costs, and the claim says which model fills it. An estimate with no
// split is the plan's at the plan stage and the build's otherwise. What a split
// leaves out is charged at the plan's tightest limit.
func (m roleModels) spends(est Estimate, stage string) []ModelSpend {
	roles := est.Roles
	if stage == StagePlan {
		roles = RoleCosts{Plan: est.ProviderCost}
	} else if roles == (RoleCosts{}) {
		roles.Build = est.ProviderCost
	}
	spends := []ModelSpend{
		{Models: m.plan, Cost: roles.Plan},
		{Models: []string{m.build}, Cost: roles.Build},
		{Models: m.review, Cost: roles.Review},
		{Models: []string{m.fixReview}, Cost: roles.FixReview},
	}
	return slices.DeleteFunc(spends, func(s ModelSpend) bool { return s.Cost <= 0 })
}
