package dispatcher

import (
	"cmp"
	"context"
	"slices"
	"strings"

	"github.com/alvintoh/forge-wingman/internal/providers"
	"github.com/alvintoh/forge-wingman/internal/runner"
)

// claimStage is the stage a claim for cand dispatches with. A run whose plan
// stage has recorded a plan claims its build; an unplanned M or L claims its
// plan stage when two-stage dispatch is on; and an S run — which is never
// plan-staged — claims single-stage.
func claimStage(cand Candidate, twoStage bool) string {
	if !twoStage {
		return ""
	}
	if cand.Stage == StageBuild {
		return StageBuild
	}
	if cand.Size == "S" {
		return ""
	}
	return StagePlan
}

// admitClaims walks the queue in priority order, claiming every candidate
// Admit lets start and recording each one it withholds as a deferral naming
// the condition that bound it.
//
// A candidate whose repository no listed project names is held ahead of every
// condition, unclaimed and unrecorded, until a later poll finds it listed again;
// a planned build is exempt, as the owner's pause exempts it, so a run claimed
// before its project was removed runs to its end. The walk runs only once the
// list was read, so an unreadable list holds every candidate.
//
// A candidate whose ticket carries the owner's hold label is withheld ahead of
// every other admission condition but the circuit breaker. A planned run
// withheld this way has its build's wait told to its ticket, as any deferred build does.
//
// A candidate whose ticket this poll could not tell is still delegated is held
// until a later poll can: neither the delegated issues nor the withdrawal's own
// read carried it, or its withdrawal failed. A ticket among the delegated issues
// keeps its run claimable through a failed read.
//
// On an error it returns the claims already booked beside it, so the caller can
// dispatch or release them. The breaker and the owner's paused projects are the
// poll's own, read once before this walk (an unreadable set holds every
// repository), and so is the open-PR count across the allowlist; the provider
// halt and the verdict are keyed off each candidate's own plan. A breaker
// that cannot be read holds the walk as a tripped one would, and a budget
// ceiling raises at most one notice. A candidate a ceiling withholds is held
// on the plan it would run on, never moved to another plan or a free model. A
// candidate held for peak hours is no ceiling's, so it is not noticed.
//
// The settled run history is read at most once for the whole walk, the first
// time a candidate reaches its budget ceilings, and an estimate once per size
// rather than once per candidate: a backlog costs the poll one read of the
// history and one estimate of each size it holds, however many candidates are
// queued (AC1), and a walk whose candidates a non-budget limit withholds reads
// no history at all (AC5). The OpenCode Go plan's live usage is read at most
// once too, and only when a candidate's tier is that plan.
func admitClaims(ctx context.Context, d Deps, c Config, relations map[string]Relations, links map[string]string, heldOnLabel map[string]bool, minutes minutesState, res *Result, history HistoryLoader, prs openPRCount) ([]Claim, error) {
	candidates, err := d.Queue.Candidates(ctx)
	if err != nil {
		return nil, err
	}
	tripped := breakerTripped(ctx, d)
	paused := readPaused(ctx, d)
	listed := listedSet(c.Repos)
	limits := c.Limits.OrDefault()
	var mode PeakMode
	var saved runner.ModelChoice
	if len(candidates) > 0 {
		mode = readPeakMode(ctx, d)
		saved = d.Workflow.SavedChoice(ctx)
	}
	// A size's estimate is the poll's, not the candidate's: one estimator read
	// per size, however many candidates of that size the walk considers.
	type sizeEstimate struct {
		est Estimate
		err error
	}
	estimated := map[string]sizeEstimate{}
	estimateOf := func(size string) (Estimate, error) {
		if v, ok := estimated[size]; ok {
			return v.est, v.err
		}
		est, err := d.Estimator.Estimate(ctx, size)
		estimated[size] = sizeEstimate{est: est, err: err}
		return est, err
	}
	planned := map[string]sizeEstimate{}
	planEstimateOf := func(size string) (Estimate, error) {
		if v, ok := planned[size]; ok {
			return v.est, v.err
		}
		est, err := d.Estimator.EstimatePlan(ctx, size)
		planned[size] = sizeEstimate{est: est, err: err}
		return est, err
	}
	// The halt, the verdict and the private opt-in are read lazily and once per
	// plan, since a candidate is judged by the plan its own model names.
	halts := map[string]bool{}
	halted := func(plan string) bool {
		if v, ok := halts[plan]; ok {
			return v
		}
		v := providerHalted(ctx, d, plan)
		halts[plan] = v
		return v
	}
	verdicts := map[string]providers.Verdict{}
	verdictOf := func(plan string) providers.Verdict {
		if v, ok := verdicts[plan]; ok {
			return v
		}
		v := lookupVerdict(ctx, d, plan)
		verdicts[plan] = v
		return v
	}
	optIns := map[string]bool{}
	privateOptIn := func(plan string) bool {
		if v, ok := optIns[plan]; ok {
			return v
		}
		v := lookupPrivateOptIn(ctx, d, plan)
		optIns[plan] = v
		return v
	}
	// The plan's live usage is read at most once in the walk, and only when a
	// candidate's own tier is that plan.
	goUsage := newGoUsageReading(ctx, d)
	chooser := newModelChooser(ctx, d, c)
	var claims []Claim
	noticed := map[string]bool{}
	probeUsed := false
	// deferClaim keeps the withheld claim — with the words its ticket's session
	// is told and the condition it was already told — and counts the hold the
	// ceiling stands for under budget; a ceiling no hold reason covers is
	// counted as none.
	deferClaim := func(cand Candidate, stage, ceiling string, budget BudgetConfig, body string) {
		res.Deferrals = append(res.Deferrals, Deferral{
			RunID: cand.RunID, Ceiling: ceiling, At: d.Now(), Stage: stage, Words: body, Told: cand.DeferralTold,
		})
		recordHold(ctx, d, cand, ceiling, budget)
	}
	for _, cand := range candidates {
		stage := claimStage(cand, c.TwoStage)
		if !listed[strings.ToLower(cand.Repo)] && stage != StageBuild {
			d.Logger.Info("runHeldUnlisted", "run", cand.RunID, "repo", cand.Repo)
			continue
		}
		held, known := heldOnLabel[cand.RunID]
		if delegated, read := res.delegation[cand.RunID]; !delegated && (read || !known) {
			d.Logger.Info("runDeferred", "run", cand.RunID, "ceiling", ConditionDelegationUnread)
			if err := d.Queue.RecordWaitingOn(ctx, cand.RunID, ConditionDelegationUnread); err != nil {
				d.Logger.Warn("waitingOnNotRecorded", "run", cand.RunID, "err", err.Error())
			}
			deferClaim(cand, stage, ConditionDelegationUnread, c.Budget, "")
			continue
		}
		if !known {
			// A ticket delegated after the poll listed its issues is expected
			// here: its labels are unknown, so its run is claimed without them.
			d.Logger.Info("holdLabelUnread", "run", cand.RunID)
		}
		if held && !tripped {
			d.Logger.Info("runDeferred", "run", cand.RunID, "ceiling", ConditionHoldLabel)
			deferClaim(cand, stage, ConditionHoldLabel, c.Budget, holdLabelWords)
			continue
		}
		if res.unchecked[cand.RunID] {
			d.Logger.Info("runDeferred", "run", cand.RunID, "ceiling", ConditionModelsUnchecked)
			deferClaim(cand, stage, ConditionModelsUnchecked, c.Budget, "")
			continue
		}
		minutesHeld := minutes.holds(cand.Repo, cand.Private)
		probe := false
		if minutesHeld && !minutes.unreadable && !probeUsed {
			if p, ok := minutes.active[minutesAccount(cand.Repo)]; ok && p.MayProbe(d.Now()) {
				probe = true
			}
		}
		if minutesHeld && !probe {
			d.Logger.Info("runDeferred", "run", cand.RunID, "ceiling", ConditionGitHubMinutes)
			if err := d.Queue.RecordWaitingOn(ctx, cand.RunID, ConditionGitHubMinutes); err != nil {
				d.Logger.Warn("waitingOnNotRecorded", "run", cand.RunID, "err", err.Error())
			}
			deferClaim(cand, stage, ConditionGitHubMinutes, c.Budget,
				deferralBody(ConditionGitHubMinutes, claimTier{}, relations[cand.RunID], "", d.Now(), 0))
			continue
		}
		minutesHeld = minutesHeld && !probe
		est, err := estimateOf(cand.Size)
		if err != nil {
			// A failed estimate withholds only this candidate, not the whole
			// walk: the next poll re-reads the same candidates in the same
			// order, so nothing is lost, and one flaky estimate must not
			// block a lower-priority candidate whose own estimate would
			// have succeeded.
			d.Logger.Info("estimateFailed", "run", cand.RunID, "size", cand.Size, "err", err.Error())
			deferClaim(cand, stage, ConditionEstimateFailed, c.Budget, "")
			continue
		}
		if stage == StagePlan {
			// A plan stage's reservation is estimated from settled plan
			// phases rather than from whole runs.
			est, err = planEstimateOf(cand.Size)
			if err != nil {
				d.Logger.Info("planEstimateFailed", "run", cand.RunID, "size", cand.Size, "err", err.Error())
				deferClaim(cand, stage, ConditionEstimateFailed, c.Budget, "")
				continue
			}
		}
		reservation := Reservation{ProviderCost: est.ProviderCost, Stage: stage, Files: cand.PlanFiles}
		if cand.Private {
			reservation.RunnerMinutes = est.Minutes
		}
		choice := chooser.choose(cand, stage, d.Now())
		if choice.model != "" {
			cand.Model, reservation.ChosenModel = choice.model, choice.model
		}
		reservation.ModelReason, reservation.RatesVersion = choice.reason, choice.ratesVersion
		tier := c.tierOf(cand, stage)
		budget, candModel := tier.budget, tier.model
		if budget.ProviderFree {
			reservation.ProviderCost = 0
		} else {
			reservation.Spends = modelsToRun(cand, candModel, saved).spends(est, stage)
		}
		candPlan := runner.Provider(candModel)
		if cand.Private && slices.ContainsFunc(c.namedFreeModels(cand), func(m string) bool { return !privateOptIn(runner.Provider(m)) }) {
			d.Logger.Info("runDeferred", "run", cand.RunID, "ceiling", ConditionPrivateOptIn)
			deferClaim(cand, stage, ConditionPrivateOptIn, budget,
				deferralBody(ConditionPrivateOptIn, tier, relations[cand.RunID], candModel, d.Now(), est.Minutes))
			continue
		}
		var (
			usage  GoUsage
			goHeld string
		)
		if tier.plan == GoUsagePlan {
			usage = goUsage()
			budget = budget.WithGoUsage(usage, d.Now())
		}
		if spent, ok := usage.SpentWindow(d.Now()); ok {
			goHeld = spent.Binding()
		}
		facts := Facts{Limits: limits, Tuning: c.Tuning.OrDefault(), History: history, ProviderHalted: halted(candPlan), BreakerTripped: tripped,
			OpenPRs: reviewWIPFor(ctx, d, cand, prs), OpenPRsKnown: prs.known, Relations: relations[cand.RunID], Model: candModel,
			PeakHeld: PeakHeld(mode, candModel, d.Now(), est.Minutes), DecisionMode: c.DecisionMode, GoUsageHeld: goHeld,
			OwnerPaused: paused.holds(cand.Repo) && stage != StageBuild, GitHubMinutesPaused: minutesHeld}
		claimVerdict := verdictOf(candPlan)
		at := d.Now()
		ok, binding, err := d.Queue.TryClaim(ctx, cand.RunID, at, budget, facts, reservation)
		if err != nil {
			return claims, err
		}
		if ok {
			claim := Claim{RunID: cand.RunID, Repo: cand.Repo, Priority: cand.Priority, Verdict: claimVerdict,
				Stage: stage, Attempt: cand.Attempt, ClaimedAt: at, ResumeURL: cand.ResumeURL}
			if probe {
				claim.ProbeAccount = minutesAccount(cand.Repo)
				probeUsed = true
			}
			claims = append(claims, claim)
			continue
		}
		if binding == "" {
			// Another poll already claimed this row: not an admission matter.
			continue
		}
		ceiling := ceilingOf(binding)
		choices := deferralChoices(budget, ceiling, tier.plan, c.LastResortPlans)
		if held, ok := usage.heldOn(binding); ok {
			// The log counts every live hold under one token, its window and
			// reset apart.
			d.Logger.Info("runDeferred", "run", cand.RunID, "ceiling", CeilingGoUsage, "window", held.Name, "resets", held.resets())
			deferClaim(cand, stage, ceiling, budget, held.heldWords())
			if !noticed[ceiling] {
				noticed[ceiling] = noticeLiveHold(ctx, d, held, links[cand.RunID], choices)
			}
			continue
		}
		d.Logger.Info("runDeferred", "run", cand.RunID, "ceiling", ceiling)
		deferClaim(cand, stage, ceiling, budget,
			deferralBody(ceiling, tier, relations[cand.RunID], candModel, d.Now(), est.Minutes))
		if !noticed[ceiling] {
			noticed[ceiling] = noticeDeferral(ctx, d, budget, facts.Model, reservation, ceiling, links[cand.RunID], choices, history)
		}
	}
	if len(candidates) > 0 && len(res.Deferrals) == len(candidates) {
		d.Logger.Info("everyCandidateDeferred", "candidates", len(candidates))
	}
	return claims, nil
}

// breakerTripped reads the breaker the way admission does: one that cannot be
// read holds as a tripped one would.
func breakerTripped(ctx context.Context, d Deps) bool {
	tripped, err := d.Breaker.Tripped(ctx)
	if err != nil {
		d.Logger.Warn("breakerCheckFailed", "err", err.Error())
		return true
	}
	return tripped
}

// listedSet is the poll's listed repositories, keyed lower-case as a repo:
// label is matched against them.
func listedSet(repos []string) map[string]bool {
	out := make(map[string]bool, len(repos))
	for _, r := range repos {
		out[strings.ToLower(r)] = true
	}
	return out
}

// readPaused reads the owner's paused projects the way the breaker is read: a
// read that fails holds every repository, since which are paused is unknown.
func readPaused(ctx context.Context, d Deps) pausedSet {
	repos, err := d.Phases.Paused(ctx)
	if err != nil {
		d.Logger.Warn("phaseCheckFailed", "err", err.Error())
		return pausedSet{all: true}
	}
	return pausedSet{repos: repos}
}

// providerHalted reads plan's halt the way admission does: a read that fails
// is logged and reads as not halted.
func providerHalted(ctx context.Context, d Deps, plan string) bool {
	v, err := d.Providers.Halted(ctx, plan)
	if err != nil {
		d.Logger.Info("providerHaltCheckFailed", "provider", plan, "err", err.Error())
		return false
	}
	return v
}

// claimTier is what a claim is judged on: the budget, the plan whose ceilings
// or free tier that budget is, and the build model.
type claimTier struct {
	budget BudgetConfig
	plan   string
	model  string
}

// tierOf is the tier cand's claim at stage is judged on. A ticket that names a
// free model is judged on the free tier at either stage. A build-stage claim
// keeps the tier its plan stage claimed, so the run is bound by one plan's
// ceilings throughout; one whose plan is unknown to this configuration, or
// recorded none, keeps the default plan's.
func (c Config) tierOf(cand Candidate, stage string) claimTier {
	if c.namedFree(cand) {
		return claimTier{budget: c.Budget.lastResort(), plan: runner.Provider(cand.Model), model: cand.Model}
	}
	if stage == StageBuild {
		for _, p := range c.PlanBudgets {
			if p.Plan == cand.Plan {
				return claimTier{budget: p.Budget, plan: p.Plan, model: cmp.Or(cand.Model, p.Models.Build)}
			}
		}
	}
	return claimTier{budget: c.Budget, plan: runner.Provider(c.Model), model: cmp.Or(cand.Model, c.Model)}
}

// namedFree reports whether every model cand's run will use is one of a
// configured plan's free models: the build model its ticket named, the review
// model it named or the default review models, and, for a run that plans, the
// plan models it named or the default plan model.
func (c Config) namedFree(cand Candidate) bool {
	if cand.Model == "" {
		return false
	}
	models := []string{cand.Model}
	if cand.ReviewModel != "" {
		models = append(models, cand.ReviewModel)
	} else {
		models = append(models, runner.DefaultReviewModels()...)
	}
	if cand.Size != "S" {
		if len(cand.PlanModels) > 0 {
			models = append(models, cand.PlanModels...)
		} else {
			models = append(models, runner.DefaultPlanModel())
		}
	}
	return !slices.ContainsFunc(models, func(m string) bool { return !c.isFree(m) })
}

// namedFreeModels are the models cand's ticket named that are a configured
// plan's free models.
func (c Config) namedFreeModels(cand Candidate) []string {
	named := append([]string{cand.Model, cand.ReviewModel}, cand.PlanModels...)
	return slices.DeleteFunc(named, func(m string) bool { return m == "" || !c.isFree(m) })
}

// isFree reports whether model is one of a configured plan's free models.
func (c Config) isFree(model string) bool {
	return slices.ContainsFunc(c.LastResortPlans, func(models []string) bool { return slices.Contains(models, model) })
}

// lookupPrivateOptIn reads whether the owner has opted private repositories in
// to plan's free tier. A failed read is logged and reads as no opt-in, so a
// private candidate is held rather than run unconsented.
func lookupPrivateOptIn(ctx context.Context, d Deps, plan string) bool {
	p, _, err := d.ModelPlans.Plan(ctx, plan)
	if err != nil {
		d.Logger.Info("privateOptInLookupFailed", "provider", plan, "err", err.Error())
		return false
	}
	return p.PrivateOptIn
}

// lookupVerdict reads provider's recorded verdict. A failed read is logged and
// reported as unknown rather than blocking the run: the verdict informs the
// owner and never gates dispatch.
func lookupVerdict(ctx context.Context, d Deps, provider string) providers.Verdict {
	if d.Plans == nil {
		return ""
	}
	verdict, err := d.Plans.Verdict(ctx, provider)
	if err != nil {
		d.Logger.Info("providerVerdictLookupFailed", "provider", provider, "err", err.Error())
		return providers.VerdictUnknown
	}
	return verdict
}
