package dispatcher

import (
	"cmp"
	"context"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/alvintoh/forge-wingman/internal/runner"
)

const (
	// pullRepairTimeout bounds the repair phase, so a slow GitHub never holds the
	// claims that follow it.
	pullRepairTimeout = 30 * time.Second
	// MaxPullRepairs is how many repairs one pull request is given.
	MaxPullRepairs = 2
	// WebFlowLogin is the account GitHub commits as for a change made on its site
	// or through its API, a branch update among them.
	WebFlowLogin = "web-flow"
)

// The reasons a repair is not claimed beside admission's own conditions.
const (
	// ConditionRepairRunning holds a pull request whose last repair still has its slot.
	ConditionRepairRunning = "repair-running"
	// ConditionRepairsSpent holds a pull request that has had MaxPullRepairs.
	ConditionRepairsSpent = "repairs-spent"
	// ConditionRepairRunChanged holds one whose run was requeued or superseded since it was read.
	ConditionRepairRunChanged = "repair-run-changed"
	// ConditionRepairRefused opens the condition that holds one whose last repair
	// refused the head it is still at; the refusal's reason follows it.
	ConditionRepairRefused = "repair-refused-"
)

// repairRefusals says each refusal the same head would meet again, for the owner.
var repairRefusals = map[string]string{
	string(runner.FixPushPersonCommit):  "conflicts with main and holds a commit a person made, so it is not repaired",
	string(runner.FixPushProtectedPath): "conflicts with main in a protected path, a migration or a file under .github, so it is not repaired",
}

// ConflictedPulls is GitHub as the poll judges a conflicting pull request.
type ConflictedPulls interface {
	PullCommits(ctx context.Context, repo string, number int) ([]PullCommit, error)
	PullFiles(ctx context.Context, repo string, number int) ([]string, error)
}

// RepairRun is the run that opened a pull request, as its row records it.
type RepairRun struct {
	RunID   string
	Ticket  string
	Attempt int
	// Model is the build model the row names, empty for the default, and Plan the
	// provider plan its claim was judged on.
	Model   string
	Plan    string
	Private bool
}

// PullRepair is one pull request to repair, at the head its conflict was read at.
type PullRepair struct {
	Repo    string
	Number  int
	URL     string
	HeadSHA string
	Run     RepairRun
}

// PullRepairs counts and claims the repairs of open pull requests. It never
// writes a run's own row.
type PullRepairs interface {
	// RepairRun returns the run whose recorded, open pull request is at pullURL,
	// or false when no run records it.
	RepairRun(ctx context.Context, pullURL string) (RepairRun, bool, error)
	// ClaimRepair counts a repair of p and reserves its slot in one transaction,
	// or names what withholds it. The count is spent whatever becomes of the
	// dispatch, so a crash after it can never repair forever.
	ClaimRepair(ctx context.Context, p PullRepair, at time.Time, cfg BudgetConfig, facts Facts, res Reservation) (ok bool, binding string, err error)
	// ReleaseRepair drops the slot c's repair holds and leaves its count. A refused
	// reason is kept, and withholds another repair of the same head.
	ReleaseRepair(ctx context.Context, c Claim, refused string) error
	// RunningRepairs lists the repairs holding a slot whose workflow run is known.
	RunningRepairs(ctx context.Context) ([]RunningRepair, error)
}

// RunningRepair is a repair's claim and the workflow run it was dispatched as.
type RunningRepair struct {
	Claim          Claim
	WorkflowRunURL string
}

// repairConflicted starts a repair of each ready runner pull request that
// conflicts with its base. Like the branch update phase it reports and never
// fails the poll: a pull request it could not judge waits for the next one.
func repairConflicted(ctx context.Context, d Deps, c Config, heldOnLabel map[string]bool, minutes minutesState, history HistoryLoader, byRepo map[string][]ClosedPR) {
	releaseEndedRepairs(ctx, d)
	var admission *repairAdmission
	for _, repo := range c.Repos {
		pulls := map[PullRef]ClosedPR{}
		var refs []PullRef
		for _, pr := range byRepo[repo] {
			if pr.Draft || !strings.HasPrefix(pr.Head, runner.BranchPrefix) || !strings.EqualFold(pr.HeadRepo, repo) {
				continue
			}
			ref := PullRef{Repo: repo, Number: pr.Number}
			pulls[ref], refs = pr, append(refs, ref)
		}
		for batch := range slices.Chunk(refs, MaxSummaryRefs) {
			summaries, err := d.Branches.PullSummaries(ctx, batch)
			if err != nil {
				d.Logger.Warn("pullConflictsUnread", "repo", repo, "prs", len(batch), "err", err.Error())
				continue
			}
			for _, ref := range batch {
				summary := summaries[ref]
				if summary.State != PullStateOpen || summary.Draft || summary.MergeState != MergeStateConflicting || summary.HeadSHA == "" {
					continue
				}
				if admission == nil {
					admission = newRepairAdmission(ctx, d, c, minutes, history)
				}
				if err := admission.repair(ctx, ref, pulls[ref], summary.HeadSHA, heldOnLabel); err != nil {
					d.Logger.Warn("pullRepairFailed", "repo", repo, "pr", ref.Number, "err", err.Error())
				}
			}
		}
	}
}

// releaseEndedRepairs frees the slot of every repair whose workflow run ended.
// One whose address was never recorded keeps its slot until the sweep drops it,
// since it may still be running.
func releaseEndedRepairs(ctx context.Context, d Deps) {
	running, err := d.PullRepairs.RunningRepairs(ctx)
	if err != nil {
		d.Logger.Warn("pullRepairsUnread", "err", err.Error())
		return
	}
	for _, r := range running {
		claim := r.Claim
		info, err := d.Runs.InspectRun(ctx, claim.Repo, r.WorkflowRunURL, claim.RunID)
		if err != nil {
			d.Logger.Info("pullRepairRunUnread", "run", claim.RunID, "repo", claim.Repo, "err", err.Error())
			continue
		}
		if info.Status != "completed" {
			continue
		}
		if info.MinutesRefused {
			if err := pauseAccount(ctx, d, minutesAccount(claim.Repo), info.RefusedAt, d.Now()); err != nil {
				d.Logger.Warn("githubMinutesPauseNotSet", "run", claim.RunID, "err", err.Error())
			}
		}
		if _, known := repairRefusals[info.RepairRefused]; !known {
			info.RepairRefused = ""
		}
		if err := d.PullRepairs.ReleaseRepair(ctx, claim, info.RepairRefused); err != nil {
			d.Logger.Warn("pullRepairNotReleased", "run", claim.RunID, "err", err.Error())
			continue
		}
		d.Logger.Info("pullRepairEnded", "run", claim.RunID, "repo", claim.Repo, "conclusion", info.Conclusion, "refused", info.RepairRefused)
	}
}

// repairAdmission is what one poll's repairs are all admitted on, read at the
// first conflict so a poll that meets none reads nothing.
type repairAdmission struct {
	d       Deps
	c       Config
	minutes minutesState
	history HistoryLoader
	tripped bool
	paused  pausedSet
	mode    PeakMode
	saved   runner.ModelChoice
	goUsage func() GoUsage
}

func newRepairAdmission(ctx context.Context, d Deps, c Config, minutes minutesState, history HistoryLoader) *repairAdmission {
	return &repairAdmission{d: d, c: c, minutes: minutes, history: history,
		tripped: breakerTripped(ctx, d), paused: readPaused(ctx, d), mode: readPeakMode(ctx, d),
		saved: d.Workflow.SavedChoice(ctx), goUsage: newGoUsageReading(ctx, d)}
}

// repair claims and dispatches one repair of the conflicting pull request pr at
// head, or says why it waits.
func (a *repairAdmission) repair(ctx context.Context, ref PullRef, pr ClosedPR, head string, heldOnLabel map[string]bool) error {
	d := a.d
	run, ok, err := d.PullRepairs.RepairRun(ctx, pr.URL)
	if err != nil {
		return err
	}
	held, delegated := heldOnLabel[run.Ticket]
	waits := func(reason string) error {
		d.Logger.Info("pullRepairWaits", "repo", ref.Repo, "pr", ref.Number, "run", run.RunID, "reason", reason)
		return nil
	}
	switch {
	case !ok:
		return waits("no-run")
	case !delegated:
		return waits("not-delegated")
	case held:
		return waits(ConditionHoldLabel)
	case a.minutes.holds(ref.Repo, run.Private):
		return waits(ConditionGitHubMinutes)
	}
	commits, err := d.ConflictedPulls.PullCommits(ctx, ref.Repo, ref.Number)
	if err != nil {
		return err
	}
	if commit, found := personCommit(commits); found {
		if err := a.leave(ctx, ref, pr, "repair-person", "conflicts with main and holds a commit a person made, so it is not repaired"); err != nil {
			return err
		}
		return waits("person-commit " + commit.SHA)
	}
	files, err := d.ConflictedPulls.PullFiles(ctx, ref.Repo, ref.Number)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(files, runner.InGitHubFolder) {
		if err := a.leave(ctx, ref, pr, "repair-github-folder", "conflicts with main and changes a file under .github, so it is not repaired"); err != nil {
			return err
		}
		return waits("github-folder")
	}
	cfg, facts, res, why, err := a.terms(ctx, run, ref.Repo)
	if err != nil {
		return err
	}
	if why != "" {
		return waits(why)
	}
	claim := Claim{RunID: run.RunID, Repo: ref.Repo, Stage: StageRepair, Attempt: run.Attempt, ClaimedAt: d.Now()}
	claimed, binding, err := d.PullRepairs.ClaimRepair(ctx,
		PullRepair{Repo: ref.Repo, Number: ref.Number, URL: pr.URL, HeadSHA: head, Run: run}, claim.ClaimedAt, cfg, facts, res)
	if err != nil {
		return err
	}
	if binding == ConditionRepairsSpent {
		if err := a.leave(ctx, ref, pr, "repairs-spent", fmt.Sprintf("still conflicts with main after %d repairs", MaxPullRepairs)); err != nil {
			return err
		}
	}
	if reason, refused := strings.CutPrefix(binding, ConditionRepairRefused); refused {
		if err := a.leave(ctx, ref, pr, "repair-refused", repairRefusals[reason]); err != nil {
			return err
		}
	}
	if !claimed {
		return waits(binding)
	}
	stageURL, err := d.Workflow.Dispatch(ctx, claim)
	if err != nil {
		// Only a plain refusal proves nothing started; any other failure keeps the slot.
		if plainlyRefused(err) {
			if rerr := d.PullRepairs.ReleaseRepair(ctx, claim, ""); rerr != nil {
				d.Logger.Warn("pullRepairNotReleased", "run", run.RunID, "err", rerr.Error())
			}
		}
		return err
	}
	d.Logger.Info("pullRepairDispatched", "repo", ref.Repo, "pr", ref.Number, "run", run.RunID, "head", head)
	recordStageRunURL(ctx, d, claim, stageURL)
	return nil
}

// terms is what a repair of run is admitted on: its model's budget, with the
// smallest run's estimate standing for the one bounded agent round it makes. It
// takes no review slot, since its pull request already holds one. why names a
// condition no claim is needed to see.
func (a *repairAdmission) terms(ctx context.Context, run RepairRun, repo string) (cfg BudgetConfig, facts Facts, res Reservation, why string, err error) {
	d, now := a.d, a.d.Now()
	// The repair calls the build model alone, so the run's other models do not count.
	cand := Candidate{RunID: run.RunID, Repo: repo, Size: "S", Private: run.Private, Plan: run.Plan, Model: run.Model, ReviewModel: run.Model}
	if run.Private && slices.ContainsFunc(a.c.namedFreeModels(cand), func(m string) bool { return !lookupPrivateOptIn(ctx, d, runner.Provider(m)) }) {
		return cfg, facts, res, ConditionPrivateOptIn, nil
	}
	est, err := d.Estimator.Estimate(ctx, cand.Size)
	if err != nil {
		return cfg, facts, res, "", err
	}
	tier := a.c.tierOf(cand, StageBuild)
	cfg = tier.budget
	res = Reservation{Stage: StageRepair}
	if run.Private {
		res.RunnerMinutes = est.Minutes
	}
	if !cfg.ProviderFree {
		res.ProviderCost = est.ProviderCost
		res.Spends = []ModelSpend{{Models: []string{cmp.Or(run.Model, a.saved.Build, tier.model)}, Cost: est.ProviderCost}}
	}
	facts = Facts{Limits: a.c.Limits.OrDefault(), Tuning: a.c.Tuning.OrDefault(), History: a.history, Model: tier.model,
		BreakerTripped: a.tripped, OwnerPaused: a.paused.holds(repo), ProviderHalted: providerHalted(ctx, d, runner.Provider(tier.model)),
		PeakHeld: PeakHeld(a.mode, tier.model, now, est.Minutes), OpenPRsKnown: true}
	if tier.plan == GoUsagePlan {
		usage := a.goUsage()
		cfg = cfg.WithGoUsage(usage, now)
		if spent, ok := usage.SpentWindow(now); ok {
			facts.GoUsageHeld = spent.Binding()
		}
	}
	return cfg, facts, res, "", nil
}

// leave tells the owner, once per pull request and reason, that no repair of it
// will be tried.
func (a *repairAdmission) leave(ctx context.Context, ref PullRef, pr ClosedPR, class, detail string) error {
	return a.d.Notices.Raise(ctx, Notice{
		ID:     fmt.Sprintf("%s-%s-%d", class, url.PathEscape(ref.Repo), ref.Number),
		Class:  fmt.Sprintf("%s:%s#%d", class, ref.Repo, ref.Number),
		Detail: detail,
		Link:   pr.URL,
	}, a.d.Now())
}

// personCommit is the first commit not proved to be a bot's. A plain commit must be
// the runner's own; a merge must be GitHub's own verified commit, which is what a
// branch update makes whoever asks for it. The repair itself reads what the merge
// holds. An empty listing proves nothing, so it reads as a person's.
func personCommit(commits []PullCommit) (PullCommit, bool) {
	if len(commits) == 0 {
		return PullCommit{}, true
	}
	i := slices.IndexFunc(commits, func(c PullCommit) bool {
		if c.Merge {
			return !c.Verified || c.Committer != WebFlowLogin
		}
		return c.Login != runner.CommitAuthorLogin || c.Committer != runner.CommitAuthorLogin
	})
	if i < 0 {
		return PullCommit{}, false
	}
	return commits[i], true
}
