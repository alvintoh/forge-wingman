package dispatcher

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/alvintoh/forge-wingman/internal/runner"
)

// GitHubMinutesReason is why private builds are paused, in the words the owner
// reads. GitHub gives one message for both causes, so both are named.
const GitHubMinutesReason = "GitHub Actions minutes are used up or a payment failed"

// GitHubMinutesPause is one GitHub account's pause on private-repository
// dispatch after GitHub refused to start a job for want of Actions minutes. Until
// is the first day of the month after the refusal at 00:00 UTC. LastProbeAt is
// when the account's last try was claimed: the refused build itself at first.
type GitHubMinutesPause struct {
	Account     string
	PausedAt    time.Time
	Until       time.Time
	LastProbeAt time.Time
	ProbeRepo   string
	ProbeRunID  string
	ProbeRunURL string
}

// Active reports whether the pause still holds at now.
func (p GitHubMinutesPause) Active(at time.Time) bool {
	return at.Before(p.Until)
}

// MayProbe reports whether a build may be tried at at: at most one per UTC day,
// and the refused build that started the pause counts as that day's.
func (p GitHubMinutesPause) MayProbe(at time.Time) bool {
	last, now := p.LastProbeAt.UTC(), at.UTC()
	return p.Active(at) && (last.Year() != now.Year() || last.YearDay() != now.YearDay())
}

// Notice is the one message the owner gets for this pause: it stands until the
// pause ends, so a repeat poll raises it once and a later pause raises its own.
func (p GitHubMinutesPause) Notice() Notice {
	return Notice{
		ID:    githubMinutesNoticeID(p.Account),
		Class: "github-minutes:" + p.Account,
		Detail: GitHubMinutesReason + " for " + p.Account + "; private builds are paused until " +
			p.Until.UTC().Format("2006-01-02") + " UTC, or until the one tried each day starts",
		Until: p.Until,
	}
}

func githubMinutesNoticeID(account string) string { return "github-minutes-" + account }

// GitHubMinutesReset is the first day of the month after at, at 00:00 UTC.
func GitHubMinutesReset(at time.Time) time.Time {
	u := at.UTC()
	return time.Date(u.Year(), u.Month()+1, 1, 0, 0, 0, 0, time.UTC)
}

// minutesAccount names the GitHub account owning repo, lower-cased.
func minutesAccount(repo string) string {
	owner, _, _ := strings.Cut(repo, "/")
	return strings.ToLower(owner)
}

// RunReader reads what GitHub says about a workflow run.
type RunReader interface {
	InspectRun(ctx context.Context, repo, runURL, runID string) (RunInfo, error)
	RunArtifacts(ctx context.Context, repo, runURL string) ([]RunArtifact, error)
	// CancelRun asks GitHub to cancel a workflow run, which goes on for a while
	// after GitHub agrees.
	CancelRun(ctx context.Context, repo, runURL string) error
}

// GitHubMinutesStore keeps the per-account pauses the dispatcher and surface
// read.
type GitHubMinutesStore interface {
	Pauses(ctx context.Context) ([]GitHubMinutesPause, error)
	// StartPause records a pause unless one is already active for its account,
	// reporting whether it created a new pause.
	StartPause(ctx context.Context, p GitHubMinutesPause, at time.Time) (bool, error)
	// ReserveProbe takes account's one try of at's UTC day for runID, reporting
	// false when another run already took it. A pause that ended needs no try.
	ReserveProbe(ctx context.Context, account, repo, runID, runURL string, at time.Time) (bool, error)
	RecordProbe(ctx context.Context, account, repo, runID, runURL string, at time.Time) error
	ClearPause(ctx context.Context, account string) error
}

// StageRun is a run at one attempt and the Actions run that attempt's stage was
// dispatched as.
type StageRun struct {
	RunID          string
	Ticket         string
	Repo           string
	Stage          string
	Attempt        int
	WorkflowRunURL string
}

// minutesState is one poll's read of the minutes pauses, passed to admission.
type minutesState struct {
	unreadable bool
	active     map[string]GitHubMinutesPause
}

// holds reports whether repo, when private, is withheld by the minutes pause.
func (s minutesState) holds(repo string, private bool) bool {
	if !private {
		return false
	}
	if s.unreadable {
		return true
	}
	_, ok := s.active[minutesAccount(repo)]
	return ok
}

// Why a run stopped for want of minutes was built again rather than continued.
const (
	minutesRebuildNotBuilt    = "GitHub refused it before its build had finished, so the run was built again"
	minutesRebuildUnavailable = "the model job's saved result was no longer available, so the run was built again"
	minutesRebuildRerunFailed = "the saved model result could not be rerun, so the run was built again"
)

// reconcileMinutes settles the claimed runs whose workflow run ended with no
// outcome, brings each account's pause up to date, and returns to the queue the
// stopped runs that may start.
func reconcileMinutes(ctx context.Context, d Deps, issues []Issue) minutesState {
	now := d.Now()
	settleEndedRuns(ctx, d, now)
	pauses, err := d.Minutes.Pauses(ctx)
	if err != nil {
		d.Logger.Warn("githubMinutesUnread", "err", err.Error())
		return minutesState{unreadable: true}
	}
	active := make(map[string]GitHubMinutesPause, len(pauses))
	for _, p := range pauses {
		if endPause(ctx, d, p, now) {
			continue
		}
		active[p.Account] = p
		if err := d.Notices.Raise(ctx, p.Notice(), now); err != nil {
			d.Logger.Warn("githubMinutesNoticeNotRaised", "account", p.Account, "err", err.Error())
		}
	}
	resumeStopped(ctx, d, issues, active, now)
	return minutesState{active: active}
}

// settleEndedRuns settles each claimed run whose workflow run completed without
// recording an outcome, pausing its account when GitHub refused one of its jobs
// for want of minutes. A run GitHub cannot be asked about is left alone.
func settleEndedRuns(ctx context.Context, d Deps, now time.Time) {
	claimed, err := d.Queue.ClaimedRuns(ctx)
	if err != nil {
		d.Logger.Warn("githubMinutesClaimedRunsUnread", "err", err.Error())
		return
	}
	for _, run := range claimed {
		info, err := d.Runs.InspectRun(ctx, run.Repo, run.WorkflowRunURL, run.RunID)
		if err != nil {
			d.Logger.Info("githubMinutesRunUnread", "run", run.RunID, "repo", run.Repo, "err", err.Error())
			continue
		}
		if info.Status != "completed" {
			continue
		}
		reason, detail := runner.StopWorkflowEnded, unrecordedEnding(info)
		if info.MinutesRefused {
			reason, detail = runner.StopGitHubMinutes, "GitHub refused to start a job: "+GitHubMinutesReason
			if err := pauseAccount(ctx, d, minutesAccount(run.Repo), info.RefusedAt, now); err != nil {
				d.Logger.Warn("githubMinutesPauseNotSet", "run", run.RunID, "err", err.Error())
				continue
			}
		}
		settleEnded(ctx, d, run, reason, detail, now)
	}
}

// unrecordedEnding says how a workflow run that recorded no outcome ended.
func unrecordedEnding(info RunInfo) string {
	detail := "the GitHub workflow run ended as " + info.Conclusion + " and recorded no outcome"
	if info.PROpened {
		detail += "; its pull request is open"
	}
	return detail
}

// pauseAccount pauses account until the minutes reset that follows the refusal,
// which is not the poll's own month when the poll reads it after the month turned.
// A reset already passed pauses nothing.
func pauseAccount(ctx context.Context, d Deps, account string, refusedAt, now time.Time) error {
	if refusedAt.IsZero() || refusedAt.After(now) {
		refusedAt = now
	}
	p := GitHubMinutesPause{Account: account, PausedAt: now, Until: GitHubMinutesReset(refusedAt), LastProbeAt: refusedAt}
	if !p.Active(now) {
		return nil
	}
	created, err := d.Minutes.StartPause(ctx, p, now)
	if created {
		d.Logger.Warn("githubMinutesPauseSet", "account", account, "until", p.Until.Format(time.RFC3339))
	}
	return err
}

// settleEnded ends run's claim for reason and puts its ticket back.
func settleEnded(ctx context.Context, d Deps, run StageRun, reason runner.StopReason, detail string, now time.Time) {
	ticketState, ok, err := d.Queue.SettleWorkflowEnded(ctx, run, reason, detail, now)
	if err != nil {
		d.Logger.Warn("githubMinutesRunNotSettled", "run", run.RunID, "err", err.Error())
		return
	}
	if ok {
		d.Logger.Info("githubMinutesRunSettled", "run", run.RunID, "repo", run.Repo, "reason", string(reason))
		restoreTicket(ctx, d, run.Ticket, ticketState)
	}
}

// endPause clears p and its notice once it expired or a job of its try started
// after the try was claimed, reporting whether the pause ended.
func endPause(ctx context.Context, d Deps, p GitHubMinutesPause, now time.Time) bool {
	why := "reset"
	if p.Active(now) {
		if p.ProbeRunURL == "" {
			return false
		}
		info, err := d.Runs.InspectRun(ctx, p.ProbeRepo, p.ProbeRunURL, p.ProbeRunID)
		if err != nil {
			d.Logger.Info("githubMinutesProbeUnread", "account", p.Account, "err", err.Error())
			return false
		}
		if info.MinutesRefused || !info.LastJobStart.After(p.LastProbeAt) {
			return false
		}
		why = "try-started"
	}
	if err := d.Minutes.ClearPause(ctx, p.Account); err != nil {
		d.Logger.Warn("githubMinutesPauseNotCleared", "account", p.Account, "err", err.Error())
		return !p.Active(now)
	}
	if err := d.Notices.Clear(ctx, githubMinutesNoticeID(p.Account)); err != nil {
		d.Logger.Warn("githubMinutesNoticeNotCleared", "account", p.Account, "err", err.Error())
	}
	d.Logger.Info("githubMinutesPauseEnded", "account", p.Account, "reason", why)
	return true
}

// resumeStopped returns to the queue every run stopped for want of minutes whose
// account is no longer paused, and one run of a paused account that may try a
// build today, since the stopped run may be the only one there is to try. A held,
// closed or no longer delegated ticket is left stopped, and so is a run GitHub
// cannot be asked about, which the next poll asks about again.
func resumeStopped(ctx context.Context, d Deps, issues []Issue, active map[string]GitHubMinutesPause, now time.Time) {
	stopped, err := d.Queue.MinutesStoppedRuns(ctx)
	if err != nil {
		d.Logger.Warn("githubMinutesStoppedUnread", "err", err.Error())
		return
	}
	byTicket := make(map[string]Issue, len(issues))
	for _, issue := range issues {
		byTicket[issue.ID] = issue
	}
	tried := map[string]bool{}
	for _, run := range stopped {
		account := minutesAccount(run.Repo)
		pause, paused := active[account]
		if paused && (tried[account] || !pause.MayProbe(now)) {
			continue
		}
		issue, delegated := byTicket[run.Ticket]
		if !delegated || issue.StateType == stateTypeCompleted || issue.StateType == stateTypeCanceled || carriesHoldLabel(issue.Labels) {
			d.Logger.Info("githubMinutesResumeSkipped", "run", run.RunID, "ticket", run.Ticket)
			continue
		}
		note, err := rebuildNote(ctx, d, run, now)
		if err != nil {
			d.Logger.Warn("githubMinutesSavedResultUnread", "run", run.RunID, "err", err.Error())
			continue
		}
		rerunURL := run.WorkflowRunURL
		if note != "" {
			rerunURL = ""
		}
		attempt, err := d.Queue.ResumeMinutesStopped(ctx, run.RunID, now, rerunURL, note)
		if err != nil {
			d.Logger.Warn("githubMinutesRunNotResumed", "run", run.RunID, "err", err.Error())
			continue
		}
		tried[account] = true
		d.Logger.Info("githubMinutesRunResumed", "run", run.RunID, "repo", run.Repo,
			"rerun", rerunURL != "", "attempt", attempt)
	}
}

// rebuildNote is why a stopped run must be built again, or "" when its workflow
// run can continue. One whose pull request opened always continues, since building
// it again would open a second, and so does one already running again.
func rebuildNote(ctx context.Context, d Deps, run StageRun, now time.Time) (string, error) {
	info, err := d.Runs.InspectRun(ctx, run.Repo, run.WorkflowRunURL, run.RunID)
	switch {
	case err != nil:
		return "", err
	case info.PROpened || info.Status != "completed":
		return "", nil
	case !info.ModelSucceeded:
		return minutesRebuildNotBuilt, nil
	}
	artifacts, err := d.Runs.RunArtifacts(ctx, run.Repo, run.WorkflowRunURL)
	if err != nil {
		return "", err
	}
	kept := make(map[string]bool, len(artifacts))
	for _, artifact := range artifacts {
		if artifact.Expired || !artifact.ExpiresAt.After(now) {
			return minutesRebuildUnavailable, nil
		}
		kept[artifact.Name] = true
	}
	// Every later job runs the binary the ticket job saved. A build that changed
	// nothing saved no bundle, and skipped its check.
	result := kept["bundle"] || info.CheckSkipped
	if run.Stage == StagePlan {
		result = kept["plan"]
	}
	if !kept["runner"] || !result {
		return minutesRebuildUnavailable, nil
	}
	return "", nil
}

// readyMinutesClaim checks a claim just before its dispatch, and reports false
// once it put the run back instead. A run to continue may have waited in the queue
// past its saved result's expiry, so it is moved to a fresh attempt when that is
// gone. A claim that is an account's try of the day takes that try, which another
// poll may have taken since this one read the pause.
func readyMinutesClaim(ctx context.Context, d Deps, claim Claim) (Claim, bool) {
	resumed := claim
	if claim.ResumeURL != "" {
		note, err := rebuildNote(ctx, d, resumedRun(claim), d.Now())
		if err == nil && note != "" {
			claim, err = rebuildClaim(ctx, d, claim, note)
		}
		if err != nil {
			stopAgain(ctx, d, resumed, err)
			return Claim{}, false
		}
	}
	if claim.ProbeAccount == "" {
		return claim, true
	}
	ok, err := d.Minutes.ReserveProbe(ctx, claim.ProbeAccount, claim.Repo, claim.RunID, claim.ResumeURL, claim.ClaimedAt)
	if ok && err == nil {
		return claim, true
	}
	if err == nil {
		err = errors.New("another run took the account's try of the day")
	}
	if claim.ResumeURL != "" {
		stopAgain(ctx, d, claim, err)
		return Claim{}, false
	}
	d.Logger.Warn("githubMinutesTryNotTaken", "run", claim.RunID, "account", claim.ProbeAccount, "err", err.Error())
	if err := d.Queue.Release(ctx, claim.RunID, d.Now()); err != nil {
		d.Logger.Error("githubMinutesClaimNotReleased", "run", claim.RunID, "err", err.Error())
	}
	return Claim{}, false
}

// rerunRefused decides what becomes of a claim whose rerun failed with cause. A
// workflow run that is running again was accepted after all, and running is true.
// One GitHub plainly refused is moved to a fresh attempt to dispatch, unless its
// pull request is open. Anything else is stopped as it was, so the next poll asks
// again: a rerun that timed out may still have been accepted.
func rerunRefused(ctx context.Context, d Deps, claim Claim, cause error) (next Claim, running, ok bool) {
	info, err := d.Runs.InspectRun(ctx, claim.Repo, claim.ResumeURL, claim.RunID)
	if err == nil && info.Status != "completed" {
		return claim, true, true
	}
	if err == nil && !plainlyRefused(cause) {
		err = cause
	}
	if err == nil && info.PROpened {
		settleEnded(ctx, d, resumedRun(claim), runner.StopWorkflowEnded, "its pull request is open, but GitHub would not finish the run's record", d.Now())
		return Claim{}, false, false
	}
	if err == nil {
		next, err = rebuildClaim(ctx, d, claim, minutesRebuildRerunFailed)
	}
	if err != nil {
		stopAgain(ctx, d, claim, err)
		return Claim{}, false, false
	}
	return next, false, true
}

// plainlyRefused reports whether err is GitHub saying no to a request, rather than an
// answer that was lost, a fault of its own, or being asked too often.
func plainlyRefused(err error) bool {
	var refused *APIError
	return errors.As(err, &refused) && refused.Status < http.StatusInternalServerError && !rateLimited(refused)
}

// rateLimited reports whether GitHub refused only because it was asked too often. It
// answers 403 or 429 for that, and only the words tell such a 403 from a real refusal.
func rateLimited(err *APIError) bool {
	return err.Status == http.StatusTooManyRequests || strings.Contains(strings.ToLower(err.Reason), "rate limit")
}

// rebuildClaim moves claim to its next attempt, to be built from the start.
func rebuildClaim(ctx context.Context, d Deps, claim Claim, note string) (Claim, error) {
	next, err := d.Queue.RebuildClaim(ctx, claim.RunID, claim.Attempt, note, d.Now())
	claim.Attempt, claim.ResumeURL = next, ""
	return claim, err
}

// stopAgain stops a resumed claim for want of minutes as it was before, so the
// next poll asks about it again.
func stopAgain(ctx context.Context, d Deps, claim Claim, cause error) {
	d.Logger.Warn("githubMinutesRunNotContinued", "run", claim.RunID, "err", cause.Error())
	settleEnded(ctx, d, resumedRun(claim), runner.StopGitHubMinutes, "GitHub could not be asked to continue the run it had refused to start", d.Now())
}

func resumedRun(claim Claim) StageRun {
	return StageRun{RunID: claim.RunID, Ticket: claim.RunID, Repo: claim.Repo, Stage: claim.Stage, Attempt: claim.Attempt, WorkflowRunURL: claim.ResumeURL}
}
