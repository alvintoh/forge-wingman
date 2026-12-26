package dispatcher

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/alvintoh/forge-wingman/internal/runner"
)

const (
	// clearBlockersTimeout bounds the whole step, which the claims' dispatch waits on.
	clearBlockersTimeout = 30 * time.Second
	// doneMarkTimeout bounds each write that settles a move, which outlives the
	// poll's own deadline.
	doneMarkTimeout = 10 * time.Second
)

// Why a merged blocker is left open, beside the reasons leftToCheck gives.
const (
	keptPullsUnread   = "pull-requests-unread"
	keptHeld          = "held"
	keptOpenPull      = "open-pull-request"
	keptNoRun         = "no-run"
	keptRunUnfinished = "run-unfinished"
	keptRunNotMerged  = "run-pull-request-not-merged"
	keptReverted      = "reverted"
	keptRunOld        = "run-too-old"
)

// TicketCompleter moves a ticket to its team's completed state in two steps, so
// the move can be recorded as begun in between.
type TicketCompleter interface {
	CompletionMove(ctx context.Context, ticketID string) (TicketMove, bool, error)
	MoveTicket(ctx context.Context, ticketID string, move TicketMove) (bool, error)
}

// DoneMarks records on a ticket's run row that a poll moved it to Done.
type DoneMarks interface {
	// BeginDone records that a move is about to be made of a ticket last changed
	// at from. It reports false when the ticket was ever seen closed, when a move was
	// begun from another time or only just now, or when the run is no longer ended.
	BeginDone(ctx context.Context, runID string, from, at time.Time) (bool, error)
	// ConfirmDone records that Linear confirmed the move.
	ConfirmDone(ctx context.Context, runID string, at time.Time) error
	// DropDone takes back a move that was begun and not made.
	DropDone(ctx context.Context, runID string) error
}

func (p ProjectPhaseDeps) clearsBlockers() bool {
	return p.Completer != nil && p.DoneMarks != nil
}

// clearBlockers marks Done each open ticket that blocks another open one, was
// built by a run whose pull request merged, and has nothing left to check, in
// every project whose clear-blockers setting is on, paused or not. It takes each
// from issues' open blockers, so this poll's snapshots read what it unblocked. A
// ticket seen closed once is never moved again, a move whose outcome was lost is made
// again only while the ticket is unchanged since, and any doubt leaves it open. No
// failure here fails the poll.
func clearBlockers(ctx context.Context, d Deps, projects []PhaseProject, issues []Issue, closed []repoClosed, openPulls map[string][]ClosedPR) {
	deps := d.ProjectPhases
	if !deps.clearsBlockers() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, clearBlockersTimeout)
	defer cancel()

	merged := mergedPulls(closed)
	var candidates []string
	changed := map[string]time.Time{}
	for _, issue := range issues {
		if !ticketOpen(issue.StateType) || !clearsProject(projects, issue.Project) || !blocksOpenTicket(issues, issue.ID) {
			continue
		}
		pulls := pullsNaming(merged, issue.ID)
		if len(pulls) == 0 {
			continue
		}
		if reason := keepOpen(issue, projects, pulls, closed, openPulls); reason != "" {
			d.Logger.Info("mergedBlockerKeptOpen", "ticket", issue.ID, "reason", reason)
			continue
		}
		candidates = append(candidates, issue.ID)
		changed[issue.ID] = issue.UpdatedAt
	}
	if len(candidates) == 0 {
		return
	}
	runs, err := deps.Runs.TicketRuns(ctx, candidates)
	if err != nil {
		d.Logger.Warn("blockerRunsUnread", "tickets", len(candidates), "err", err.Error())
		return
	}
	for _, id := range candidates {
		run, ok := runs[id]
		if run.MarkedDone {
			continue
		}
		if run.DoneBegun && (run.DoneFrom.IsZero() || !run.DoneFrom.Equal(changed[id])) {
			d.Logger.Warn("blockerMoveUnsettled", "ticket", id)
			continue
		}
		if reason := runKeepsOpen(run, ok, id, pullsNaming(merged, id), closed, d.Now()); reason != "" {
			d.Logger.Info("mergedBlockerKeptOpen", "ticket", id, "reason", reason)
			continue
		}
		if ctx.Err() != nil {
			d.Logger.Warn("blockersNotAllCleared", "err", ctx.Err().Error())
			return
		}
		if markDone(ctx, d, id) {
			closeBlocker(issues, id)
		}
	}
}

// keepOpen is why issue stays open whatever its run says, or empty. pulls is the
// merged pull requests naming it. An open pull request naming it keeps it open in
// any repository read; one that could not be read whole does so only for the
// tickets of a Linear project it is listed under.
func keepOpen(issue Issue, projects []PhaseProject, pulls []ClosedPR, closed []repoClosed, openPulls map[string][]ClosedPR) string {
	if carriesHoldLabel(issue.Labels) {
		return keptHeld
	}
	unread := false
	for _, r := range closed {
		open, read := pullsOf(openPulls, r.repo)
		if len(pullsNaming(open, issue.ID)) > 0 {
			return keptOpenPull
		}
		if (!read || !r.wholeFor(issue)) && listedUnder(projects, r.repo, issue.Project) {
			unread = true
		}
	}
	if unread {
		return keptPullsUnread
	}
	for _, pr := range pulls {
		if reason := leftToCheck(pr.Body); reason != "" {
			return reason
		}
	}
	return ""
}

// runKeepsOpen is why a ticket's run leaves it open, or empty: the run has to
// have ended, one of merged, those naming ticket id, has to be the pull request it
// opened, and nothing in closed may take that work back. A run last changed before
// the window TicketClosures marks may be of a ticket already closed once, unseen.
func runKeepsOpen(run TicketRun, found bool, id string, merged []ClosedPR, closed []repoClosed, now time.Time) string {
	switch {
	case !found:
		return keptNoRun
	case !run.Ended || run.Queued || run.Stage != "":
		return keptRunUnfinished
	case run.PullURL == "" || !slices.ContainsFunc(merged, func(pr ClosedPR) bool { return strings.EqualFold(pr.URL, run.PullURL) }):
		return keptRunNotMerged
	case takenBack(closed, id, run.PullURL):
		return keptReverted
	case !run.UpdatedAt.After(now.Add(-runner.TrailingWindow)):
		return keptRunOld
	}
	return ""
}

// markDone moves ticket id to Done and reports whether Linear confirmed it. The
// move is recorded as begun before it is made, and dropped again only when Linear
// is known to have refused it: a record that then fails, a poll cut short or an
// outcome never learned leaves it begun, for a later poll to settle.
func markDone(ctx context.Context, d Deps, id string) bool {
	deps := d.ProjectPhases
	move, open, err := deps.Completer.CompletionMove(ctx, id)
	if err != nil {
		d.Logger.Warn("blockerNotMarkedDone", "ticket", id, "err", err.Error())
		return false
	}
	if !open {
		return false
	}
	begun, err := deps.DoneMarks.BeginDone(ctx, id, move.From, d.Now())
	if err != nil {
		d.Logger.Warn("blockerNotMarkedDone", "ticket", id, "err", err.Error())
		return false
	}
	if !begun {
		return false
	}
	moved, moveErr := deps.Completer.MoveTicket(ctx, id, move)
	if moveErr != nil {
		d.Logger.Warn("blockerMoveFailed", "ticket", id, "moved", moved, "err", moveErr.Error())
	}
	settleCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), doneMarkTimeout)
	defer cancel()
	switch {
	case moved:
		d.Logger.Info("blockerMarkedDone", "ticket", id)
		err = deps.DoneMarks.ConfirmDone(settleCtx, id, d.Now())
	case !errors.Is(moveErr, ErrMoveUnknown):
		err = deps.DoneMarks.DropDone(settleCtx, id)
	}
	if err != nil {
		d.Logger.Warn("doneMarkNotSettled", "ticket", id, "moved", moved, "err", err.Error())
	}
	return moved
}

// clearsProject reports whether every listed project reading the Linear project
// named name has its clear-blockers setting on, and at least one does.
func clearsProject(projects []PhaseProject, name string) bool {
	on := false
	for _, p := range projects {
		if !strings.EqualFold(p.LinearProject, name) {
			continue
		}
		if !p.ClearBlockers {
			return false
		}
		on = true
	}
	return on
}

// listedUnder reports whether repo is listed under the Linear project named project.
func listedUnder(projects []PhaseProject, repo, project string) bool {
	return slices.ContainsFunc(projects, func(p PhaseProject) bool {
		return strings.EqualFold(p.Repository, repo) && strings.EqualFold(p.LinearProject, project)
	})
}

// blocksOpenTicket reports whether an open ticket of issues waits on id.
func blocksOpenTicket(issues []Issue, id string) bool {
	return slices.ContainsFunc(issues, func(i Issue) bool {
		return ticketOpen(i.StateType) && slices.Contains(i.BlockedByOpen, id)
	})
}

// closeBlocker marks ticket id completed in issues and takes it from what the
// others wait on.
func closeBlocker(issues []Issue, id string) {
	for i := range issues {
		if issues[i].ID == id {
			issues[i].StateType = stateTypeCompleted
		}
		issues[i].BlockedByOpen = slices.DeleteFunc(slices.Clone(issues[i].BlockedByOpen), func(b string) bool { return b == id })
	}
}

func mergedPulls(closed []repoClosed) []ClosedPR {
	var out []ClosedPR
	for _, r := range closed {
		for _, pr := range r.prs {
			if !pr.MergedAt.IsZero() {
				out = append(out, pr)
			}
		}
	}
	return out
}

// pullsNaming is the pull requests whose title carries id as a whole word.
func pullsNaming(prs []ClosedPR, id string) []ClosedPR {
	var out []ClosedPR
	for _, pr := range prs {
		if hasWord(pr.Title, id) {
			out = append(out, pr)
		}
	}
	return out
}

// pullsOf is repo's entry in byRepo, matched in any letter case, and whether it
// has one.
func pullsOf(byRepo map[string][]ClosedPR, repo string) ([]ClosedPR, bool) {
	for name, prs := range byRepo {
		if strings.EqualFold(name, repo) {
			return prs, true
		}
	}
	return nil, false
}
