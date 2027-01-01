// Package dispatcher admits the tickets Linear delegates to the run queue and
// dispatches every run each poll's admission lets start.
package dispatcher

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"
)

// Result is what one poll found delegated, what it admitted, and what it
// dispatched.
type Result struct {
	Seen       int
	Enqueued   []string
	Rejections []Rejection
	// Deferrals is every candidate a ceiling or condition withheld this poll,
	// in the order admission walked them (FR-22). Reconsidered next poll.
	Deferrals []Deferral
	// Dispatched is the id of every run this poll claimed and started.
	Dispatched []string

	// Reach is whether each listed repository's open PRs could be read this poll.
	Reach []RepoReach

	// issues is what the poll read from Linear, kept for the stuck check.
	issues []Issue
	// unchecked is every owner's retry whose ticket's models could not be
	// checked this poll, which the claim walk holds rather than claim on the
	// models the run held before.
	unchecked map[string]bool
	// delegation is what the withdrawal step learned of each waiting run's
	// ticket, as withdrawWaiting reports it.
	delegation map[string]bool
	// openPulls is each listed repository's open pull requests as the count
	// read them, which the branch update and the open rewrite record consider
	// rather than listing again, and openPullsAt is when that read began.
	openPulls   map[string][]ClosedPR
	openPullsAt time.Time
}

// Poll admits every issue still delegated, records each in-flight run whose
// ticket description changed since it was claimed, then returns the runs that
// stopped on a known transient fault to the queue, withdraws the waiting runs
// whose ticket Linear closed or is no longer delegated, and walks the queue in
// priority order claiming every run Admit lets start, tells each deferred
// build why it waits in its ticket's agent session once the claims are
// dispatched, abandons the claims that outlived their window, measures the
// merges that landed since the last poll and every open runner PR's lines so
// far, raises a notice for each run stuck past its limit, for each listed
// repository whose branch rules stopped requiring the merge checks, and for
// each failed check on a merged runner pull request's merge commit, records
// whether each listed repository could be read and the names of the Linear
// projects an added one may be picked from, posts the notices waiting,
// whatever the rest of the poll did, and last brings every auto-merge pull
// request behind its base up to date.
// A ticket the queue already holds is left alone; a candidate a condition
// withholds is deferred, not rejected, and reconsidered next poll; and a run
// whose dispatch fails is released rather than left claimed, so the next
// poll considers it again.
func Poll(ctx context.Context, d Deps, c Config) (Result, error) {
	if name := d.missing(); name != "" {
		return Result{}, fmt.Errorf("dispatcher dependency %s is not set", name)
	}
	// The owner's removals go first, so nothing else this poll does claims, requeues
	// or frees a run the owner asked to remove.
	start := d.Now()
	removeCtx, cancelRemove := context.WithTimeout(ctx, removalsTimeout)
	removeErr := sweepRemovals(removeCtx, d)
	cancelRemove()
	LogPhase(d.Logger, "removals", start, d.Now())
	res, err := poll(ctx, d, c)
	// The deferrals are told after the poll's dispatch, so a slow or failed post
	// never delays a claim's dispatch.
	start = d.Now()
	tellCtx, cancelTell := context.WithTimeout(ctx, deferralPhaseTimeout)
	tellDeferrals(tellCtx, d, res.Deferrals)
	cancelTell()
	LogPhase(d.Logger, "deferrals", start, d.Now())
	start = d.Now()
	recordProjectNames(ctx, d)
	LogPhase(d.Logger, "projectNames", start, d.Now())
	start = d.Now()
	sweepErr := sweepAbandoned(ctx, d)
	LogPhase(d.Logger, "sweep", start, d.Now())
	start = d.Now()
	rewriteErr := errors.Join(
		measureRewrites(ctx, d, c),
		measureOpenRewrites(ctx, d, c.Repos, res.openPulls, res.openPullsAt, openRewriteTimeout),
	)
	LogPhase(d.Logger, "rewrite", start, d.Now())
	start = d.Now()
	checksCtx, cancelChecks := context.WithTimeout(ctx, checksTimeout)
	checksErr := settleChecks(checksCtx, d)
	cancelChecks()
	LogPhase(d.Logger, "checks", start, d.Now())
	start = d.Now()
	mergeChecksCtx, cancelMergeChecks := context.WithTimeout(ctx, mergeChecksTimeout)
	mergeChecksErr := noticeFailedMergeChecks(mergeChecksCtx, d, c.Repos)
	cancelMergeChecks()
	LogPhase(d.Logger, "mergeChecks", start, d.Now())
	start = d.Now()
	rulesetCtx, cancelRuleset := context.WithTimeout(ctx, rulesetTimeout)
	rulesetErr := noticeRulesetDrift(rulesetCtx, d, c.Repos)
	cancelRuleset()
	LogPhase(d.Logger, "ruleset", start, d.Now())
	start = d.Now()
	decideErr := postDecisions(ctx, d, c)
	LogPhase(d.Logger, "decisions", start, d.Now())
	start = d.Now()
	stuckErr := noticeStuck(ctx, d, res.issues)
	LogPhase(d.Logger, "stuck", start, d.Now())
	start = d.Now()
	noticeErr := postNotices(ctx, d)
	LogPhase(d.Logger, "notices", start, d.Now())
	start = d.Now()
	updateCtx, cancelUpdate := context.WithTimeout(ctx, pullUpdateTimeout)
	bringBehindUpToDate(updateCtx, d, c.Repos, res.openPulls)
	cancelUpdate()
	LogPhase(d.Logger, "pullUpdates", start, d.Now())
	return res, errors.Join(err, removeErr, sweepErr, rewriteErr, checksErr, mergeChecksErr, rulesetErr, decideErr, stuckErr, noticeErr)
}

// LogPhase logs how long one phase of a poll took, so a slow poll can be traced
// to the call it waited on.
func LogPhase(logger *slog.Logger, phase string, start, end time.Time) {
	logger.Info("pollPhase", "phase", phase, "ms", end.Sub(start).Milliseconds())
}

// recordTicketChanges compares each delegated ticket's description with the copy
// its run was claimed with, logging every run the comparison stamped. A read
// that fails changes nothing and never fails the poll: the comparison is a
// report, and the dispatch it runs beside must still happen.
func recordTicketChanges(ctx context.Context, d Deps, issues []Issue) {
	descriptions := make(map[string]string, len(issues))
	for _, issue := range issues {
		descriptions[issue.ID] = issue.Body
	}
	changed, err := d.Queue.RecordTicketChanges(ctx, descriptions, d.Now())
	if err != nil {
		d.Logger.Warn("ticketChangesUnread", "err", err.Error())
	}
	for _, runID := range changed {
		d.Logger.Info("ticketChangedMidRun", "run", runID)
	}
}

func poll(ctx context.Context, d Deps, c Config) (Result, error) {
	// One loader for the whole poll: the claim walk and the delegation share it,
	// so the settled run history is read once whichever of them reaches for it
	// first, and neither reads it at all unless something needs it (AC1, AC5).
	history := newHistoryLoader(ctx, d.Queue, c.historySince(d.Now()))
	start := d.Now()
	issues, err := d.Source.Delegated(ctx)
	if err != nil {
		return Result{}, err
	}
	LogPhase(d.Logger, "delegated", start, d.Now())
	res := Result{Seen: len(issues), issues: issues}
	start = d.Now()
	recordTicketChanges(ctx, d, issues)
	LogPhase(d.Logger, "ticketChange", start, d.Now())
	listed := allowlistRead(d, c)
	start = d.Now()
	if listed {
		for _, issue := range issues {
			admitErr := admit(ctx, d, c, issue, &res)
			if admitErr != nil {
				return res, admitErr
			}
		}
	}
	LogPhase(d.Logger, "admit", start, d.Now())
	relations := make(map[string]Relations, len(issues))
	links := make(map[string]string, len(issues))
	heldOnLabel := make(map[string]bool, len(issues))
	for _, issue := range issues {
		relations[issue.ID] = Relations{
			Known: true, BlockedBy: issue.BlockedBy, Blocks: issue.Blocks, BlockedByOpen: issue.BlockedByOpen,
		}
		links[issue.ID] = issue.URL
		heldOnLabel[issue.ID] = carriesHoldLabel(issue.Labels)
	}
	// A run that stopped on a known transient fault returns to the queue ahead
	// of the claim walk, so the retry it earns is claimed by this same poll
	// rather than waiting for the next one.
	start = d.Now()
	requeueErr := requeueStopped(ctx, d)
	LogPhase(d.Logger, "requeue", start, d.Now())
	// A run whose ticket closed or is no longer delegated while it waited is
	// withdrawn before the claim walk, so this poll cannot take it.
	start = d.Now()
	res.delegation = withdrawWaiting(ctx, d)
	LogPhase(d.Logger, "withdraw", start, d.Now())
	start = d.Now()
	minutes := reconcileMinutes(ctx, d, issues)
	LogPhase(d.Logger, "minutes", start, d.Now())
	start = d.Now()
	var prs openPRCount
	if listed {
		prs, res.Reach = countOpenPRs(ctx, d, c.Repos)
		res.openPulls, res.openPullsAt = prs.byRepo, prs.readAt
	}
	LogPhase(d.Logger, "openPRs", start, d.Now())
	// Ahead of the claim walk: a full queue would otherwise take every slot a
	// finished run frees, and its pull request would never be repaired.
	start = d.Now()
	repairCtx, cancelRepair := context.WithTimeout(ctx, pullRepairTimeout)
	repairConflicted(repairCtx, d, c, heldOnLabel, minutes, history, prs.byRepo)
	cancelRepair()
	LogPhase(d.Logger, "pullRepairs", start, d.Now())
	start = d.Now()
	var claims []Claim
	var claimErr error
	if listed {
		claims, claimErr = admitClaims(ctx, d, c, relations, links, heldOnLabel, minutes, &res, history, prs)
	}
	LogPhase(d.Logger, "claim", start, d.Now())
	start = d.Now()
	recordReach(ctx, d, res.Reach)
	LogPhase(d.Logger, "reach", start, d.Now())
	start = d.Now()
	if listed {
		pollProjects(ctx, d, res.Reach, res.openPulls)
	}
	LogPhase(d.Logger, "projects", start, d.Now())
	phaseErrs := []error{requeueErr, claimErr}
	start = d.Now()
	for _, claim := range claims {
		claim, ok := readyMinutesClaim(ctx, d, claim)
		if !ok {
			continue
		}
		startTicket(ctx, d, claim)
		stageURL, err := dispatch(ctx, d, claim)
		if err != nil {
			phaseErrs = append(phaseErrs, err)
			continue
		}
		if claim.ProbeAccount != "" {
			if err := d.Minutes.RecordProbe(ctx, claim.ProbeAccount, claim.Repo, claim.RunID, stageURL, claim.ClaimedAt); err != nil {
				d.Logger.Warn("githubMinutesProbeNotRecorded", "run", claim.RunID, "account", claim.ProbeAccount, "err", err.Error())
			} else {
				d.Logger.Info("githubMinutesProbeDispatched", "run", claim.RunID, "account", claim.ProbeAccount)
			}
		}
		res.Dispatched = append(res.Dispatched, claim.RunID)
	}
	LogPhase(d.Logger, "dispatch", start, d.Now())
	if err := errors.Join(phaseErrs...); err != nil {
		return res, err
	}
	d.Logger.Info("pollComplete", "seen", res.Seen, "enqueued", len(res.Enqueued),
		"rejected", len(res.Rejections), "deferred", len(res.Deferrals), "dispatched", len(res.Dispatched))
	return res, nil
}
