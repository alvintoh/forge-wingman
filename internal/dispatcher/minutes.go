package dispatcher

import (
	"context"
	"strings"
	"time"

	"github.com/alvintoh/forge-wingman/internal/runner"
)

// GitHubMinutesPause is one GitHub account's pause on private-repository
// dispatch after a job was refused because the account's Actions minutes were
// used up. Until is the first day of the next month at 00:00 UTC.
type GitHubMinutesPause struct {
	Account     string
	PausedAt    time.Time
	Until       time.Time
	Reason      string
	LastProbeAt time.Time
	ProbeRepo   string
	ProbeRunID  string
	ProbeRunURL string
}

// Active reports whether the pause still holds at now.
func (p GitHubMinutesPause) Active(at time.Time) bool {
	return p.Account != "" && !p.Until.IsZero() && at.Before(p.Until)
}

// MayProbe reports whether a probe build may be tried at now: at most one per
// UTC day, and the refused build that started the pause counts as that day's.
func (p GitHubMinutesPause) MayProbe(at time.Time) bool {
	if !p.Active(at) {
		return false
	}
	if p.LastProbeAt.IsZero() {
		return true
	}
	last, now := p.LastProbeAt.UTC(), at.UTC()
	return last.Year() != now.Year() || last.YearDay() != now.YearDay()
}

// Notice is the one message the owner gets for this pause, keyed by account and
// reset time so a repeat poll raises it once and a later pause raises its own.
func (p GitHubMinutesPause) Notice() Notice {
	account := strings.ToLower(p.Account)
	reason := p.Reason
	if reason == "" {
		reason = "GitHub Actions minutes are used up"
	}
	return Notice{
		ID:     githubMinutesNoticeID(account, p.Until),
		Class:  "github-minutes:" + account,
		Detail: reason + " for " + account + "; private builds are paused until " + p.Until.UTC().Format("2006-01-02") + " UTC",
	}
}

func githubMinutesNoticeID(account string, until time.Time) string {
	return "github-minutes-" + strings.ToLower(account) + "-" + until.UTC().Format("20060102")
}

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
	InspectRun(ctx context.Context, repo, runURL string) (RunInfo, error)
	RunArtifacts(ctx context.Context, repo, runURL string) ([]RunArtifact, error)
}

// GitHubMinutesStore keeps the per-account pauses the dispatcher and surface
// read.
type GitHubMinutesStore interface {
	Pauses(ctx context.Context) ([]GitHubMinutesPause, error)
	// StartPause records a pause unless one is already active for its account,
	// reporting whether it created a new pause.
	StartPause(ctx context.Context, p GitHubMinutesPause, at time.Time) (bool, error)
	RecordProbe(ctx context.Context, account, repo, runID, runURL string, at time.Time) error
	ClearPause(ctx context.Context, account string) error
}

// ClaimedRun is one claimed run with no outcome, to ask GitHub about.
type ClaimedRun struct {
	RunID          string
	Ticket         string
	Repo           string
	Stage          string
	Attempt        int
	WorkflowRunURL string
}

// WorkflowSettled is a claimed run settled because its workflow run ended
// without recording an outcome.
type WorkflowSettled struct {
	RunID       string
	Ticket      string
	Repo        string
	Stage       string
	Attempt     int
	TicketState string
}

// MinutesStoppedRun is a run stopped because GitHub refused its job for
// minutes, waiting for the pause to end.
type MinutesStoppedRun struct {
	RunID          string
	Ticket         string
	Repo           string
	Stage          string
	Attempt        int
	WorkflowRunURL string
}

// MinutesResumed is where a resumed minutes-stopped run now sits: its queue
// state, attempt and the Linear state its ticket held before its claim.
type MinutesResumed struct {
	State       string
	Attempt     int
	TicketState string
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

const (
	minutesReasonText         = "GitHub Actions minutes are used up"
	minutesRebuildUnavailable = "the model job's saved result was no longer available, so the run was built again"
	minutesRebuildUnread      = "the model job's saved result could not be read, so the run was built again"
	minutesRebuildRerunFailed = "the saved model result could not be rerun, so the run was built again"
)

// reconcileMinutes settles claimed runs whose workflow run ended with no
// outcome, starts or clears the per-account pause, and resumes runs waiting
// for a pause that has ended.
func reconcileMinutes(ctx context.Context, d Deps, issues []Issue) minutesState {
	now := d.Now()
	unreadable := false
	if _, err := d.Minutes.Pauses(ctx); err != nil {
		d.Logger.Warn("githubMinutesUnread", "err", err.Error())
		unreadable = true
	}
	claimed, err := d.Queue.ClaimedRuns(ctx)
	if err != nil {
		d.Logger.Warn("githubMinutesClaimedRunsUnread", "err", err.Error())
	} else {
		for _, run := range claimed {
			if run.WorkflowRunURL == "" {
				d.Logger.Info("githubMinutesRunUnread", "run", run.RunID, "repo", run.Repo, "reason", "no-url")
				continue
			}
			info, err := d.Runs.InspectRun(ctx, run.Repo, run.WorkflowRunURL)
			if err != nil {
				d.Logger.Info("githubMinutesRunUnread", "run", run.RunID, "repo", run.Repo, "err", err.Error())
				continue
			}
			if info.Status != "completed" {
				continue
			}
			reason := runner.StopWorkflowEnded
			detail := "the GitHub workflow run ended with no outcome recorded"
			if info.Conclusion != "" {
				detail = "the GitHub workflow run ended with conclusion " + info.Conclusion + " and recorded no outcome"
			}
			if info.MinutesRefused {
				reason = runner.StopGitHubMinutes
				detail = minutesReasonText + ": " + minutesRefusalAnnotation
				account := minutesAccount(run.Repo)
				p := GitHubMinutesPause{
					Account:     account,
					PausedAt:    now,
					Until:       GitHubMinutesReset(now),
					Reason:      minutesReasonText,
					LastProbeAt: now,
				}
				created, err := d.Minutes.StartPause(ctx, p, now)
				if err != nil {
					d.Logger.Warn("githubMinutesPauseNotSet", "account", account, "err", err.Error())
					continue
				}
				if created {
					d.Logger.Warn("githubMinutesPauseSet", "account", account, "until", p.Until.Format(time.RFC3339))
				}
			}
			settled, ok, err := d.Queue.SettleWorkflowEnded(ctx, run.RunID, run.Attempt, reason, detail, run.WorkflowRunURL, run.Stage, now)
			if err != nil {
				d.Logger.Warn("githubMinutesRunNotSettled", "run", run.RunID, "err", err.Error())
				continue
			}
			if !ok {
				continue
			}
			d.Logger.Info("githubMinutesRunSettled", "run", run.RunID, "repo", run.Repo, "reason", string(reason))
			restoreTicket(ctx, d, settled.Ticket, settled.TicketState)
		}
	}
	if unreadable {
		return minutesState{unreadable: true}
	}
	pauses, err := d.Minutes.Pauses(ctx)
	if err != nil {
		d.Logger.Warn("githubMinutesUnread", "err", err.Error())
		return minutesState{unreadable: true}
	}
	active := map[string]GitHubMinutesPause{}
	for _, p := range pauses {
		account := strings.ToLower(p.Account)
		if !p.Active(now) {
			if err := d.Minutes.ClearPause(ctx, account); err != nil {
				d.Logger.Warn("githubMinutesPauseNotCleared", "account", account, "err", err.Error())
				continue
			}
			if err := d.Notices.Clear(ctx, githubMinutesNoticeID(account, p.Until)); err != nil {
				d.Logger.Warn("githubMinutesNoticeNotCleared", "account", account, "err", err.Error())
			}
			d.Logger.Info("githubMinutesPauseExpired", "account", account)
			continue
		}
		if p.ProbeRunURL != "" {
			info, err := d.Runs.InspectRun(ctx, p.ProbeRepo, p.ProbeRunURL)
			if err != nil {
				d.Logger.Info("githubMinutesProbeUnread", "account", account, "err", err.Error())
			} else if info.Started && !info.MinutesRefused {
				if err := d.Minutes.ClearPause(ctx, account); err != nil {
					d.Logger.Warn("githubMinutesPauseNotCleared", "account", account, "err", err.Error())
					active[account] = p
					continue
				}
				if err := d.Notices.Clear(ctx, githubMinutesNoticeID(account, p.Until)); err != nil {
					d.Logger.Warn("githubMinutesNoticeNotCleared", "account", account, "err", err.Error())
				}
				d.Logger.Info("githubMinutesProbeStarted", "account", account, "run", p.ProbeRunID)
				continue
			}
		}
		active[account] = p
		if err := d.Notices.Raise(ctx, p.Notice(), now); err != nil {
			d.Logger.Warn("githubMinutesNoticeNotRaised", "account", account, "err", err.Error())
		}
	}
	byTicket := make(map[string]Issue, len(issues))
	for _, issue := range issues {
		byTicket[issue.ID] = issue
	}
	stopped, err := d.Queue.MinutesStoppedRuns(ctx)
	if err != nil {
		d.Logger.Warn("githubMinutesStoppedUnread", "err", err.Error())
	} else {
		for _, run := range stopped {
			account := minutesAccount(run.Repo)
			if _, paused := active[account]; paused {
				continue
			}
			issue, known := byTicket[run.Ticket]
			if !known {
				d.Logger.Info("githubMinutesResumeSkipped", "run", run.RunID, "ticket", run.Ticket, "reason", "ticket-absent")
				continue
			}
			if issue.StateType == stateTypeCompleted || issue.StateType == stateTypeCanceled {
				d.Logger.Info("githubMinutesResumeSkipped", "run", run.RunID, "ticket", run.Ticket, "reason", "ticket-closed")
				continue
			}
			if carriesHoldLabel(issue.Labels) {
				d.Logger.Info("githubMinutesResumeSkipped", "run", run.RunID, "ticket", run.Ticket, "reason", "hold-label")
				continue
			}
			rerunURL := ""
			note := minutesRebuildUnavailable
			if run.WorkflowRunURL != "" {
				available, err := savedResultAvailable(ctx, d.Runs, run.Repo, run.WorkflowRunURL, run.Stage, now)
				switch {
				case err != nil:
					d.Logger.Warn("githubMinutesSavedResultUnread", "run", run.RunID, "err", err.Error())
					note = minutesRebuildUnread
				case available:
					rerunURL, note = run.WorkflowRunURL, ""
				}
			}
			res, err := d.Queue.ResumeMinutesStopped(ctx, run.RunID, now, rerunURL, note)
			if err != nil {
				d.Logger.Warn("githubMinutesRunNotResumed", "run", run.RunID, "err", err.Error())
				continue
			}
			restoreTicket(ctx, d, run.Ticket, res.TicketState)
			d.Logger.Info("githubMinutesRunResumed", "run", run.RunID, "repo", run.Repo,
				"rerun", rerunURL != "", "state", res.State, "attempt", res.Attempt)
		}
	}
	return minutesState{active: active}
}

// savedResultAvailable reports whether the workflow run's model job finished
// and the artifacts a rerun needs are still present.
func savedResultAvailable(ctx context.Context, runs RunReader, repo, runURL, stage string, now time.Time) (bool, error) {
	info, err := runs.InspectRun(ctx, repo, runURL)
	if err != nil {
		return false, err
	}
	if info.Status != "completed" || !info.ModelSucceeded {
		return false, nil
	}
	artifacts, err := runs.RunArtifacts(ctx, repo, runURL)
	if err != nil {
		return false, err
	}
	if len(artifacts) == 0 {
		return false, nil
	}
	names := make(map[string]bool, len(artifacts))
	for _, artifact := range artifacts {
		if artifact.Expired || (!artifact.ExpiresAt.IsZero() && !artifact.ExpiresAt.After(now)) {
			return false, nil
		}
		names[artifact.Name] = true
	}
	if stage == StagePlan {
		return names["plan"], nil
	}
	if names["bundle"] {
		return true, nil
	}
	return info.CheckSkipped, nil
}
