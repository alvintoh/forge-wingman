package dispatcher

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	"github.com/alvintoh/forge-wingman/internal/runner"
)

// waitingReadTimeout bounds the reads that tell a merging pull request from one
// waiting for the owner, which the snapshots wait on.
const waitingReadTimeout = 15 * time.Second

// WaitingReason is what an open blocker is doing, or the step it waits for the
// owner to take.
type WaitingReason string

// The reasons a ticket waits on its blocker. waitingNeedsMe says which wait for
// the owner.
const (
	WaitingRunning      WaitingReason = "running"
	WaitingQueued       WaitingReason = "queued"
	WaitingMerging      WaitingReason = "merging"
	WaitingInProgress   WaitingReason = "in-progress"
	WaitingNotStarted   WaitingReason = "not-started"
	WaitingUnknown      WaitingReason = "unknown"
	WaitingMerge        WaitingReason = "merge"
	WaitingDraft        WaitingReason = "draft"
	WaitingMerged       WaitingReason = "merged"
	WaitingStopped      WaitingReason = "stopped"
	WaitingDecision     WaitingReason = "decision"
	WaitingHeld         WaitingReason = "held"
	WaitingByHand       WaitingReason = "by-hand"
	WaitingOtherProject WaitingReason = "other-project"
)

// WaitingTicket is an open ticket of the current phase, one of its open blockers,
// and why that blocker is still open.
type WaitingTicket struct {
	ID           string        `firestore:"id" json:"id"`
	Title        string        `firestore:"title" json:"title"`
	BlockerID    string        `firestore:"blocker_id" json:"blocker_id"`
	BlockerTitle string        `firestore:"blocker_title" json:"blocker_title"`
	Reason       WaitingReason `firestore:"reason" json:"reason"`
	// Stage is the running blocker's stage, and Phase the queued one's phase, empty
	// when it is in none.
	Stage   string `firestore:"stage" json:"stage"`
	Phase   string `firestore:"phase" json:"phase"`
	NeedsMe bool   `firestore:"needs_me" json:"needs_me"`
}

// AutoMergeRules reads the owner's auto-merge settings once.
type AutoMergeRules interface {
	// AutoMergeAllowed returns whether the settings let a pull request of a
	// repository merge by itself.
	AutoMergeAllowed(ctx context.Context) (func(repository string) bool, error)
}

// MergesItself reports whether an open pull request will merge with nothing waiting
// on the owner: its run record marked it for auto-merge and names no wait reason,
// the settings allow it, and GitHub shows the request standing with neither a
// conflict nor a failed merge check, or the review that would make it still running.
func MergesItself(marked, allowed bool, pr PullSummary) bool {
	requested := pr.AutoMergeRequested && pr.MergeState != MergeStateConflicting && !pr.MergeCheckFailed
	return marked && allowed && (requested || pr.ReviewRunning)
}

// waitingNeedsMe reports whether a reason waits for the owner, given the project's
// clear-blockers setting. The projects page words each reason by the same rule.
func waitingNeedsMe(reason WaitingReason, clearBlockers bool) bool {
	switch reason {
	case WaitingRunning, WaitingQueued, WaitingMerging, WaitingInProgress, WaitingUnknown:
		return false
	case WaitingNotStarted:
		return !clearBlockers
	case WaitingMerge, WaitingDraft, WaitingMerged, WaitingStopped, WaitingDecision, WaitingHeld, WaitingByHand, WaitingOtherProject:
		return true
	}
	return true
}

// waitingFacts is what a poll read that says why a blocker is still open.
type waitingFacts struct {
	projects []PhaseProject
	issues   map[string]Issue
	marks    blockerMarks
	closed   []repoClosed
	merged   []ClosedPR
	// eligible is the tickets a start of each repository takes, as its snapshot lists them.
	eligible  map[string][]string
	openPulls map[string][]ClosedPR
	// allowed and summaries are read only for the pull requests marked for auto-merge.
	allowed   func(repository string) bool
	summaries map[PullRef]PullSummary
}

// listWaiting sets, on every readable view, the current phase's open tickets that
// wait on an open blocker and why. It reads GitHub and the auto-merge settings once
// each, and only when a blocker's pull request is marked for auto-merge.
func listWaiting(ctx context.Context, d Deps, projects []PhaseProject, views []phaseView, issues []Issue, marks blockerMarks, closed []repoClosed, openPulls map[string][]ClosedPR) {
	f := waitingFacts{projects: projects, issues: make(map[string]Issue, len(issues)), marks: marks,
		closed: closed, merged: mergedPulls(closed), openPulls: openPulls, eligible: map[string][]string{}}
	for i, p := range projects {
		f.eligible[p.Repository] = views[i].snapshot.Eligible
	}
	for _, issue := range issues {
		f.issues[issue.ID] = issue
	}
	f.readMarked(ctx, d, views)
	for i := range views {
		if views[i].snapshot.Unreadable {
			continue
		}
		views[i].snapshot.Waiting = []WaitingTicket{}
		for _, issue := range waitingOnBlockers(views[i]) {
			views[i].snapshot.Waiting = append(views[i].snapshot.Waiting, f.waiting(projects[i], views[i], issue))
		}
	}
}

// waitingOnBlockers is v's current phase's open tickets with an open blocker, in
// number order.
func waitingOnBlockers(v phaseView) []Issue {
	var out []Issue
	for _, issue := range v.issues {
		if v.snapshot.Current != "" && issue.Milestone.Name == v.snapshot.Current && ticketOpen(issue.StateType) && len(issue.BlockedByOpen) > 0 {
			out = append(out, issue)
		}
	}
	slices.SortFunc(out, func(a, b Issue) int { return compareTicketNumbers(a.ID, b.ID) })
	return out
}

// readMarked reads the settings and GitHub's view of every pull request marked for
// auto-merge that a waiting ticket's blocker has open. As in the inbox, settings
// that cannot be read allow nothing.
func (f *waitingFacts) readMarked(ctx context.Context, d Deps, views []phaseView) {
	f.allowed = func(string) bool { return false }
	var refs []PullRef
	for _, v := range views {
		for _, issue := range waitingOnBlockers(v) {
			for _, id := range issue.BlockedByOpen {
				run := v.runs[id]
				pr, ok := f.openPull(id, run)
				if ref, marked := markedPull(run, pr); ok && marked && !slices.Contains(refs, ref) {
					refs = append(refs, ref)
				}
			}
		}
	}
	if len(refs) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, waitingReadTimeout)
	defer cancel()
	if rules := d.ProjectPhases.AutoMerge; rules != nil {
		allowed, err := rules.AutoMergeAllowed(ctx)
		if err != nil {
			d.Logger.Warn("waitingAutoMergeUnread", "err", err.Error())
		} else {
			f.allowed = allowed
		}
	}
	f.summaries = make(map[PullRef]PullSummary, len(refs))
	for batch := range slices.Chunk(refs, MaxSummaryRefs) {
		read, err := d.Branches.PullSummaries(ctx, batch)
		if err != nil {
			d.Logger.Warn("waitingPullsUnread", "prs", len(batch), "err", err.Error())
			continue
		}
		for ref, summary := range read {
			f.summaries[ref] = summary
		}
	}
}

// waiting is the entry of issue, a ticket of p's current phase: the first by number
// of its open blockers that needs the owner, else the first.
func (f waitingFacts) waiting(p PhaseProject, v phaseView, issue Issue) WaitingTicket {
	var first *WaitingTicket
	for _, id := range slices.SortedFunc(slices.Values(issue.BlockedByOpen), compareTicketNumbers) {
		entry := WaitingTicket{ID: issue.ID, Title: issue.Title, BlockerID: id, BlockerTitle: issue.BlockerTitles[id]}
		blocker, known := f.issues[id]
		if known {
			entry.BlockerTitle = blocker.Title
		} else {
			blocker = Issue{ID: id, StateType: issue.BlockerStates[id]}
		}
		entry.BlockerTitle = cmp.Or(entry.BlockerTitle, id)
		run, has := v.runs[id]
		entry.Reason = f.reason(p, v, blocker, run, has)
		if entry.Reason == WaitingRunning {
			// A claimed run holds no reservation while it settles.
			entry.Stage = cmp.Or(run.Stage, PhaseStageBuilding)
		}
		if entry.Reason == WaitingQueued {
			entry.Phase = blocker.Milestone.Name
		}
		entry.NeedsMe = waitingNeedsMe(entry.Reason, p.ClearBlockers)
		if entry.NeedsMe {
			return entry
		}
		if first == nil {
			first = &entry
		}
	}
	return *first
}

// reason is why blocker is still open: what its run is doing while that goes on,
// else where its pull request stands, else how its run ended, else its ticket's own
// state. has is whether it has a run row at all.
func (f waitingFacts) reason(p PhaseProject, v phaseView, blocker Issue, run TicketRun, has bool) WaitingReason {
	held := carriesHoldLabel(blocker.Labels)
	switch {
	case run.Decision:
		return WaitingDecision
	case run.Queued || run.Requeues:
		if held {
			return WaitingHeld
		}
		return WaitingQueued
	case run.Stage != "" || has && !run.Ended:
		return WaitingRunning
	}
	at := v.snapshot.At
	if pr, ok := f.openPull(blocker.ID, run); ok {
		return f.openReason(run, pr, at)
	}
	triage := blocker.StateType == stateTypeTriage
	notStarted := triage || slices.Contains(unstartedStates, blocker.StateType)
	// A merged pull request naming a ticket nobody began delivered an earlier part of it.
	if run.Merged || (has || !notStarted) && len(pullsNaming(f.merged, blocker.ID)) > 0 {
		return WaitingMerged
	}
	if has && !run.SetAside {
		if run.PullURL != "" && !f.pullRead(blocker, run.PullURL) {
			return WaitingUnknown
		}
		return endedReason(run, at)
	}
	switch {
	case triage:
		return WaitingByHand
	case blocker.StateType == "":
		return WaitingUnknown
	case slices.Contains(unstartedStates, blocker.StateType):
		return f.unstartedReason(p, v, blocker, has, held)
	case !ticketOpen(blocker.StateType):
		return WaitingByHand
	case f.openUnread(blocker):
		return WaitingUnknown
	}
	return WaitingInProgress
}

// endedReason is stopped for a run the inbox lists at at for a retry, and by-hand for
// one that ended with nothing left to offer: cancelled, abandoned, without a change,
// closed unmerged, or last changed before the inbox's window.
func endedReason(run TicketRun, at time.Time) WaitingReason {
	if run.Retryable && run.UpdatedAt.After(at.Add(-runner.TrailingWindow)) {
		return WaitingStopped
	}
	return WaitingByHand
}

// openReason is why a pull request listed as open has not merged, or where it stands
// when it merged or closed since.
func (f waitingFacts) openReason(run TicketRun, pr ClosedPR, at time.Time) WaitingReason {
	if ref, marked := markedPull(run, pr); marked {
		summary, read := f.summaries[ref]
		switch {
		case !read:
			return WaitingUnknown
		case summary.State == PullStateMerged:
			return WaitingMerged
		case summary.State == PullStateClosed:
			return endedReason(run, at)
		}
		if MergesItself(marked, f.allowed(ref.Repo), summary) {
			return WaitingMerging
		}
	}
	if pr.Draft {
		return WaitingDraft
	}
	return WaitingMerge
}

// unstartedReason is why a blocker nobody began has not started. With the setting
// on, one that neither the rule nor a start will hand over is left to the owner.
func (f waitingFacts) unstartedReason(p PhaseProject, v phaseView, blocker Issue, has, held bool) WaitingReason {
	if !strings.EqualFold(blocker.Project, p.LinearProject) {
		return WaitingOtherProject
	}
	if held {
		return WaitingHeld
	}
	// The rule's confirmed hand-over counts while the read is too old to show it.
	start := f.marks.starts[blocker.ID]
	handedOver := blocker.DelegatedTo != "" || start.Confirmed && !start.Owner
	blocker.DelegatedTo = ""
	switch {
	case has || !slices.ContainsFunc(f.projects, func(o PhaseProject) bool {
		return strings.EqualFold(o.LinearProject, p.LinearProject) && phaseEligible(blocker, o.Repository, TicketRun{})
	}):
		return WaitingByHand
	case handedOver:
		return WaitingQueued
	case !p.ClearBlockers || v.idle() && f.startTakes(blocker.ID):
		return WaitingNotStarted
	case clearsProject(f.projects, p.LinearProject) && !f.marks.starting(p.LinearProject):
		// Without its records a poll cannot tell a ticket the owner took back.
		return WaitingUnknown
	case f.startsWithoutMe(p, v, blocker):
		return WaitingNotStarted
	}
	return WaitingByHand
}

// idle reports whether v's project has no run queued or in flight. A start is offered
// only then.
func (v phaseView) idle() bool {
	return !slices.ContainsFunc(v.issues, func(i Issue) bool { return v.runs[i.ID].Queued || v.runs[i.ID].Stage != "" })
}

// startTakes reports whether a snapshot lists ticket id as eligible, so a start
// hands it over whoever handed it over before.
func (f waitingFacts) startTakes(id string) bool {
	for _, ids := range f.eligible {
		if slices.Contains(ids, id) {
			return true
		}
	}
	return false
}

// startsWithoutMe reports whether blocker, which passes a start's test but is not
// taken by one, starts by itself or once a start is made, in any repository of p's
// Linear project. A ticket handed over whose run waits brings its blockers, and so
// do the tickets a start takes. One the owner handed over or took back is left to
// the owner.
func (f waitingFacts) startsWithoutMe(p PhaseProject, v phaseView, blocker Issue) bool {
	for _, o := range f.projects {
		if blockerRepository(f.projects, o, blocker, v.runs, f.marks) == "" {
			continue
		}
		from := waitingTickets(o, v, f.marks)
		if v.idle() {
			from = append(from, f.eligible[o.Repository]...)
		}
		if slices.ContainsFunc(openBlockers(v.issues, from), func(b Issue) bool { return b.ID == blocker.ID }) {
			return true
		}
	}
	return false
}

// openPull is the open pull request of ticket id: the one its run opened, else one
// whose title names the ticket, a ready one before a draft.
func (f waitingFacts) openPull(id string, run TicketRun) (ClosedPR, bool) {
	var named []ClosedPR
	for _, p := range f.projects {
		pulls, _ := pullsOf(f.openPulls, p.Repository)
		for _, pr := range pulls {
			if strings.EqualFold(pr.URL, run.PullURL) {
				return pr, true
			}
		}
		named = append(named, pullsNaming(pulls, id)...)
	}
	if len(named) == 0 {
		return ClosedPR{}, false
	}
	if i := slices.IndexFunc(named, func(pr ClosedPR) bool { return !pr.Draft }); i >= 0 {
		return named[i], true
	}
	return named[0], true
}

// markedPull is pr's reference when it is the pull request run opened and its
// record marks it for auto-merge.
func markedPull(run TicketRun, pr ClosedPR) (PullRef, bool) {
	if !run.AutoMerged || !strings.EqualFold(pr.URL, run.PullURL) {
		return PullRef{}, false
	}
	repo, number, err := ParsePullURL(run.PullURL)
	return PullRef{Repo: repo, Number: number}, err == nil
}

// pullRead reports whether this poll read every open and closed pull request that
// url, one a run of issue opened, could be among.
func (f waitingFacts) pullRead(issue Issue, url string) bool {
	repo, _, err := ParsePullURL(url)
	if err != nil {
		return false
	}
	_, open := pullsOf(f.openPulls, repo)
	return open && slices.ContainsFunc(f.closed, func(r repoClosed) bool {
		return strings.EqualFold(r.repo, repo) && r.wholeFor(issue)
	})
}

// openUnread reports whether the open pull requests of a repository issue may be
// built in could not be read: the one its label names, else any listed under its
// Linear project.
func (f waitingFacts) openUnread(issue Issue) bool {
	var repos []string
	for _, p := range f.projects {
		if strings.EqualFold(p.LinearProject, issue.Project) {
			repos = append(repos, p.Repository)
		}
	}
	if repo, reason, _ := repository(issue.Labels, repos); reason == "" {
		repos = []string{repo}
	}
	return slices.ContainsFunc(repos, func(repo string) bool {
		_, read := pullsOf(f.openPulls, repo)
		return !read
	})
}

// withDirectBlockers is ids with the open blockers of each open ticket of issues in
// the named phase, each once, wherever the blocker lives.
func withDirectBlockers(issues []Issue, phase string, ids []string) []string {
	for _, issue := range issues {
		if issue.Milestone.Name != phase || !ticketOpen(issue.StateType) {
			continue
		}
		for _, id := range issue.BlockedByOpen {
			if id != "" && !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
	}
	return ids
}
