package dispatcher

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/alvintoh/forge-wingman/internal/runner"
)

// delegateLane matches the lane a delegatable title opens with: the ticket
// templates' [BE], [FE] and [SLICE], read in any case as the runner reads a
// ticket's own lane tag. [INFRA] and [OPS] never match.
var delegateLane = regexp.MustCompile(`(?i)^\[(BE|FE|SLICE)\]`)

// holdTicketLabel takes a ticket out of every start and withholds the claim of
// a run already waiting for one: the owner's hold.
const holdTicketLabel = "wingman:hold"

// carriesHoldLabel reports whether labels carry the owner's hold, in any letter
// case.
func carriesHoldLabel(labels []string) bool {
	return slices.ContainsFunc(labels, func(l string) bool { return strings.EqualFold(l, holdTicketLabel) })
}

// The stages a run in flight shows, and the reasons a start request is refused.
const (
	PhaseStagePlanning = runner.RunStagePlanning
	PhaseStageBuilding = runner.RunStageBuilding

	StartRefusedPhaseMoved  = "phase-moved"
	StartRefusedUnreadable  = "linear-unreadable"
	StartRefusedUnreachable = "repository-unreachable"
	StartRefusedUnchecked   = "repository-unchecked"
	StartRefusedNoPhase     = "no-current-phase"
	StartRefusedNoEligible  = "no-eligible-ticket"
	SnapshotRunsUnreadable  = "runs-unreadable"
)

// PhaseStage is the stage word a run in flight is drawn with: a plan-stage
// reservation plans, and every other claim — a build's and a single-stage run's,
// which plans inside its own job — builds.
func PhaseStage(stage string) string {
	if stage == StagePlan {
		return PhaseStagePlanning
	}
	return PhaseStageBuilding
}

// Milestone is the Linear project milestone a ticket belongs to: a phase.
type Milestone struct {
	ID        string
	Name      string
	SortOrder float64
}

// PhaseProject is one listed project as the phase poll and the surface read it.
type PhaseProject struct {
	Repository    string
	LinearProject string
	AddedAt       time.Time
	Paused        bool
	// ClearBlockers is the owner's clear-blockers setting, true when none was ever saved.
	ClearBlockers bool
	// StartPhase and StartRequestedAt are the owner's pending request to start a
	// phase, zero when none is pending; StartRefusal is why the last one was not
	// carried out.
	StartPhase       string
	StartRequestedAt time.Time
	StartRefusal     string
}

// PhaseProgress is one phase's completed and total tickets.
type PhaseProgress struct {
	Name  string `firestore:"name" json:"name"`
	Done  int    `firestore:"done" json:"done"`
	Total int    `firestore:"total" json:"total"`
}

// PhaseTicket is a ticket of the current phase with a run in flight, and the
// stage that run is in.
type PhaseTicket struct {
	ID    string `firestore:"id" json:"id"`
	Title string `firestore:"title" json:"title"`
	Stage string `firestore:"stage" json:"stage"`
}

// PhaseSnapshot is what one poll read of a project's phases. An unreadable one
// says why and when, and carries nothing else.
type PhaseSnapshot struct {
	Repository string `firestore:"repository" json:"repository"`
	// LinearProject is the Linear project the snapshot reads, so the webhook can
	// tell an issue of a driven project from any other without the owner database.
	LinearProject string          `firestore:"linear_project" json:"-"`
	Phases        []PhaseProgress `firestore:"phases" json:"phases"`
	// Current is the first phase not fully done, empty when every phase is.
	Current  string        `firestore:"current" json:"current"`
	InFlight []PhaseTicket `firestore:"in_flight" json:"in_flight"`
	Queued   int           `firestore:"queued" json:"queued"`
	// QueuedBlocked is how many of the queued tickets wait on an open blocker.
	QueuedBlocked int `firestore:"queued_blocked" json:"queued_blocked"`
	// Eligible is the ids of the current phase's tickets a start would delegate,
	// and EligibleBlocked how many of them wait on an open blocker.
	Eligible        []string `firestore:"eligible" json:"eligible"`
	EligibleBlocked int      `firestore:"eligible_blocked" json:"eligible_blocked"`
	// AlsoStarts is the ids of the blockers that start once the eligible tickets do
	// and are not among them, in number order.
	AlsoStarts []string `firestore:"also_starts" json:"also_starts"`
	// Waiting is the current phase's open tickets that wait on an open blocker, in
	// number order.
	Waiting    []WaitingTicket `firestore:"waiting" json:"waiting"`
	Unreadable bool            `firestore:"unreadable" json:"unreadable"`
	Reason     string          `firestore:"reason" json:"reason"`
	At         time.Time       `firestore:"at" json:"at"`
}

// TicketRun is where one ticket's run row stands: ended (stopped, abandoned,
// withdrawn, or carrying an outcome, so only an operator's requeue, or a
// redelegation for a withdrawn run, takes it further), waiting in the queue,
// or in flight at a stage.
type TicketRun struct {
	Ended  bool
	Queued bool
	Stage  string
	// PullURL is the pull request the run opened, empty unless the run's last
	// attempt ended by opening one.
	PullURL string
	// MarkedDone is whether a poll has seen the ticket Done, moved there by it or not.
	MarkedDone bool
	// DoneBegun is whether a poll began to move the ticket to Done and has not
	// seen it there, and DoneFrom the ticket's last change as read before the move.
	DoneBegun bool
	DoneFrom  time.Time
	// UpdatedAt is the row's last change.
	UpdatedAt time.Time
	// Merged is whether a poll or the owner merged the pull request the run opened,
	// and AutoMerged whether that one is marked for auto-merge with no wait reason.
	Merged     bool
	AutoMerged bool
	// Decision is whether the run waits for the owner's answer.
	Decision bool
	// Retryable is whether the inbox lists the ended run for the owner to retry.
	Retryable bool
	// Requeues is whether a later poll returns the ended run to the queue by itself.
	Requeues bool
	// SetAside is whether the ended run no longer speaks for its ticket: it was
	// withdrawn, or the ticket was seen closed after the run was last queued.
	SetAside bool
}

// ProjectPhaseDeps are the optional dependencies of the phase poll; it runs
// only when every one is set.
type ProjectPhaseDeps struct {
	// Projects lists the listed projects and settles a start request.
	Projects PhaseProjects
	// Snapshots stores each poll's snapshots.
	Snapshots PhaseSnapshots
	// Runs reads the run rows of tickets.
	Runs PhaseRuns
	// Issues reads the projects' tickets and delegates one.
	Issues ProjectIssues
	// Closures is optional: left unset, no stopped run is marked as its ticket
	// closed.
	Closures TicketClosures
	// Archived is optional: left unset, no archived ticket is cancelled.
	Archived ArchivedTickets
	// Completer and DoneMarks are optional: with either unset, no merged blocker
	// is marked Done.
	Completer TicketCompleter
	DoneMarks DoneMarks
	// Starts is optional: left unset, no blocker of a waiting ticket is handed over.
	Starts BlockerStarts
	// AutoMerge is optional: left unset, no pull request is read as merging by itself.
	AutoMerge AutoMergeRules
}

func (p ProjectPhaseDeps) ready() bool {
	return p.Projects != nil && p.Snapshots != nil && p.Runs != nil && p.Issues != nil
}

// PhaseProjects reads the owner's listed projects and settles a start request:
// ResolveStart clears the request made at requestedAt, recording refusal against
// the project when it is not empty, and leaves a newer request alone.
type PhaseProjects interface {
	Listed(ctx context.Context) ([]PhaseProject, error)
	ResolveStart(ctx context.Context, repository string, requestedAt time.Time, refusal string) error
}

// PhaseSnapshots stores a poll's snapshots, one per project.
type PhaseSnapshots interface {
	RecordSnapshots(ctx context.Context, snapshots []PhaseSnapshot) error
}

// PhaseRuns reads the run rows of the named tickets; a ticket with none is absent.
type PhaseRuns interface {
	TicketRuns(ctx context.Context, tickets []string) (map[string]TicketRun, error)
}

// ProjectIssues is Linear as the phase poll uses it: the tickets of the named
// projects, and a delegation.
type ProjectIssues interface {
	ProjectIssues(ctx context.Context, projects []string) ([]Issue, error)
	DelegateIssue(ctx context.Context, issueID string) error
}

// TicketClosures marks, on each stopped run of the closed tickets not marked
// yet, when the poll found its ticket closed or delivered by a merged pull
// request, and returns how many it marked. In the same pass it marks each ended
// run of the settled tickets, those Linear holds completed or canceled, as seen closed.
type TicketClosures interface {
	RecordTicketsClosed(ctx context.Context, closed, settled []string, at time.Time) (int, error)
}

// ArchivedTicket is an archived ticket still open in a milestone: Linear counts
// it in the milestone's progress until it is closed.
type ArchivedTicket struct {
	IssueID       string
	ID            string
	Project       string
	CanceledState string
}

// ArchivedTickets reads the listed projects' open archived tickets and cancels
// one, taking it out of its milestone.
type ArchivedTickets interface {
	OpenArchived(ctx context.Context, projects []string) ([]ArchivedTicket, error)
	CancelArchived(ctx context.Context, t ArchivedTicket) error
}

// phaseView is one project's snapshot with the tickets a start would delegate,
// and what it was read from: the Linear project's tickets, and the run rows of
// those that can start or wait.
type phaseView struct {
	snapshot PhaseSnapshot
	eligible []Issue
	issues   []Issue
	runs     map[string]TicketRun
}

// pollProjects reads Linear once for every listed project, writes each
// project's snapshot, and carries out each pending start request. A Linear read
// that fails writes an unreadable snapshot and delegates nothing; no failure
// here fails the poll. A start on a repository this poll did not find reachable
// is refused. Between the read and the snapshots, each merged blocker with
// nothing left to check is marked Done; openPulls is each repository's open pull
// requests as this poll read them, with no entry for one it could not read. The
// blockers of the waiting tickets are handed over last, after any start.
func pollProjects(ctx context.Context, d Deps, reaches []RepoReach, openPulls map[string][]ClosedPR) {
	deps := d.ProjectPhases
	if !deps.ready() {
		return
	}
	projects, err := deps.Projects.Listed(ctx)
	if err != nil {
		d.Logger.Warn("phaseProjectsUnread", "err", err.Error())
		return
	}
	if len(projects) == 0 {
		return
	}
	sweepArchived(ctx, d, projects)
	at := d.Now()
	issues, err := deps.Issues.ProjectIssues(ctx, linearProjects(projects))
	if err != nil {
		d.Logger.Warn("phaseIssuesUnread", "err", err.Error())
	}
	var closed []repoClosed
	if err == nil {
		closed = closedPullRequests(ctx, d, projects)
		recordClosed(ctx, d, issues, closed, at)
		clearBlockers(ctx, d, projects, issues, closed, openPulls)
	}
	marks := readBlockerMarks(ctx, d, projects, issues, at)
	views := make([]phaseView, 0, len(projects))
	for _, p := range projects {
		if err != nil {
			views = append(views, phaseView{snapshot: unreadableSnapshot(p, StartRefusedUnreadable, at)})
			continue
		}
		views = append(views, projectView(ctx, d, p, projects, issues, marks, at))
	}
	listWaiting(ctx, d, projects, views, issues, marks, closed, openPulls)
	snapshots := make([]PhaseSnapshot, 0, len(views))
	for _, v := range views {
		snapshots = append(snapshots, v.snapshot)
	}
	if err := deps.Snapshots.RecordSnapshots(ctx, snapshots); err != nil {
		d.Logger.Warn("phaseSnapshotsNotRecorded", "projects", len(snapshots), "err", err.Error())
	}
	reads := map[string]RepoReach{}
	for _, r := range reaches {
		reads[strings.ToLower(r.Repository)] = r
	}
	tried := map[string]bool{}
	for i, p := range projects {
		if !p.StartRequestedAt.IsZero() {
			var read *RepoReach
			if r, ok := reads[strings.ToLower(p.Repository)]; ok {
				read = &r
			}
			for _, id := range startPhase(ctx, d, p, views[i], read) {
				tried[id] = true
			}
		}
	}
	startBlockers(ctx, d, projects, views, reads, marks, tried)
}

// sweepArchived cancels every listed project's archived tickets still open in a
// milestone, paused projects included. A failed read or cancel is logged and
// leaves the poll running.
func sweepArchived(ctx context.Context, d Deps, projects []PhaseProject) {
	archived := d.ProjectPhases.Archived
	if archived == nil {
		return
	}
	names := linearProjects(projects)
	tickets, err := archived.OpenArchived(ctx, names)
	if err != nil {
		d.Logger.Warn("archivedTicketNotCancelled", "projects", strings.Join(names, ","), "err", err.Error())
		return
	}
	for _, t := range tickets {
		if err := archived.CancelArchived(ctx, t); err != nil {
			d.Logger.Warn("archivedTicketNotCancelled", "ticket", t.ID, "project", t.Project, "err", err.Error())
			continue
		}
		d.Logger.Info("archivedTicketCancelled", "ticket", t.ID, "project", t.Project)
	}
}

// recordClosed marks the stopped runs of the tickets Linear holds completed or
// canceled, and of the open tickets a merged pull request names in its title,
// so the inbox stops offering a retry of work closed elsewhere. Each ended run of
// a completed or canceled ticket is marked as seen closed, so one reopened later is
// never closed by clearBlockers. A failure is logged and leaves the poll running.
func recordClosed(ctx context.Context, d Deps, issues []Issue, pulls []repoClosed, at time.Time) {
	closures := d.ProjectPhases.Closures
	if closures == nil {
		return
	}
	var settled []string
	for _, issue := range issues {
		if issue.StateType == stateTypeCompleted || issue.StateType == stateTypeCanceled {
			settled = append(settled, issue.ID)
		}
	}
	var prs []ClosedPR
	for _, r := range pulls {
		prs = append(prs, r.prs...)
	}
	closed := slices.Concat(settled, mergedTickets(issues, prs))
	if len(closed) == 0 {
		return
	}
	marked, err := closures.RecordTicketsClosed(ctx, closed, settled, at)
	if err != nil {
		d.Logger.Warn("ticketsClosedNotRecorded", "tickets", len(closed), "err", err.Error())
		return
	}
	if marked > 0 {
		d.Logger.Info("ticketsClosedRecorded", "runs", marked)
	}
}

// repoClosed is one repository's closed pull requests as a poll read them, and
// whether the listing is whole: neither failed nor truncated, and holding no pull
// request twice, which a listing that moved between two pages does.
type repoClosed struct {
	repo  string
	prs   []ClosedPR
	whole bool
	// since is the oldest last change a truncated listing reaches, zero for any
	// other listing and for one holding a pull request whose time was not read.
	since time.Time
}

// wholeFor reports whether the listing holds every closed pull request that can
// name issue. A truncated one does for an issue created after its oldest entry
// last changed, since whatever it left out changed no later than that.
func (r repoClosed) wholeFor(issue Issue) bool {
	return r.whole || !r.since.IsZero() && issue.CreatedAt.After(r.since)
}

// closedPullRequests reads the closed pull requests of each distinct repository
// the projects name, or nothing when no dependency uses them. A truncated listing
// is kept as read, and a failed one is logged and left empty; neither is whole.
func closedPullRequests(ctx context.Context, d Deps, projects []PhaseProject) []repoClosed {
	if d.ProjectPhases.Closures == nil && !d.ProjectPhases.clearsBlockers() {
		return nil
	}
	var out []repoClosed
	for _, p := range projects {
		if slices.ContainsFunc(out, func(r repoClosed) bool { return strings.EqualFold(r.repo, p.Repository) }) {
			continue
		}
		prs, err := d.PullRequests.Closed(ctx, p.Repository)
		if err != nil && !errors.Is(err, ErrClosedTruncated) {
			d.Logger.Warn("mergedPullRequestsUnread", "repo", p.Repository, "err", err.Error())
			prs = nil
		}
		read := repoClosed{repo: p.Repository, prs: prs}
		switch {
		case repeatsPull(prs):
		case err == nil:
			read.whole = true
		case len(prs) > 0:
			read.since = slices.MinFunc(prs, func(a, b ClosedPR) int { return a.UpdatedAt.Compare(b.UpdatedAt) }).UpdatedAt
		}
		out = append(out, read)
	}
	return out
}

// repeatsPull reports whether prs holds one number twice.
func repeatsPull(prs []ClosedPR) bool {
	seen := make(map[int]bool, len(prs))
	for _, pr := range prs {
		if seen[pr.Number] {
			return true
		}
		seen[pr.Number] = true
	}
	return false
}

// linearProjects is the distinct Linear project names the listed projects name.
func linearProjects(projects []PhaseProject) []string {
	var names []string
	for _, p := range projects {
		if !slices.Contains(names, p.LinearProject) {
			names = append(names, p.LinearProject)
		}
	}
	return names
}

func unreadableSnapshot(p PhaseProject, reason string, at time.Time) PhaseSnapshot {
	return PhaseSnapshot{Repository: p.Repository, LinearProject: p.LinearProject, Unreadable: true, Reason: reason, At: at}
}

// projectView reads the run rows of the project's open tickets in its current
// phase, of its blocked tickets handed over in any, and of the blockers of both,
// and builds the snapshot; a run store that cannot be read leaves it
// unreadable, since the eligibility rule needs the rows.
func projectView(ctx context.Context, d Deps, p PhaseProject, projects []PhaseProject, all []Issue, marks blockerMarks, at time.Time) phaseView {
	var issues []Issue
	for _, issue := range all {
		if strings.EqualFold(issue.Project, p.LinearProject) {
			issues = append(issues, issue)
		}
	}
	progress, current := phaseProgress(issues)
	var open []Issue
	var ids []string
	for _, issue := range issues {
		if current != "" && issue.Milestone.Name == current && issue.StateType != stateTypeCompleted && issue.StateType != stateTypeCanceled {
			open = append(open, issue)
			ids = append(ids, issue.ID)
		}
	}
	if marks.starting(p.LinearProject) {
		ids = withBlockers(issues, ids)
	}
	if current != "" {
		ids = withDirectBlockers(issues, current, ids)
	}
	runs := map[string]TicketRun{}
	if len(ids) > 0 {
		var err error
		if runs, err = d.ProjectPhases.Runs.TicketRuns(ctx, ids); err != nil {
			d.Logger.Warn("phaseRunsUnread", "repo", p.Repository, "err", err.Error())
			return phaseView{snapshot: unreadableSnapshot(p, SnapshotRunsUnreadable, at)}
		}
	}
	v := phaseView{snapshot: PhaseSnapshot{
		Repository: p.Repository, LinearProject: p.LinearProject, Phases: progress, Current: current,
		InFlight: []PhaseTicket{}, Eligible: []string{}, AlsoStarts: []string{}, At: at,
	}, issues: issues, runs: runs}
	for _, issue := range open {
		run := runs[issue.ID]
		blocked := len(issue.BlockedByOpen) > 0
		switch {
		case run.Stage != "":
			v.snapshot.InFlight = append(v.snapshot.InFlight, PhaseTicket{ID: issue.ID, Title: issue.Title, Stage: run.Stage})
		case run.Queued:
			v.snapshot.Queued++
			if blocked {
				v.snapshot.QueuedBlocked++
			}
		}
		if phaseEligible(issue, p.Repository, run) {
			v.eligible = append(v.eligible, issue)
			v.snapshot.Eligible = append(v.snapshot.Eligible, issue.ID)
			if blocked {
				v.snapshot.EligibleBlocked++
			}
		}
	}
	for _, b := range openBlockers(issues, v.snapshot.Eligible) {
		if !slices.Contains(v.snapshot.Eligible, b.ID) && blockerRepository(projects, p, b, runs, marks) != "" {
			v.snapshot.AlsoStarts = append(v.snapshot.AlsoStarts, b.ID)
		}
	}
	return v
}

// phaseProgress is each milestone's done and total tickets in Linear's own
// milestone order, and the name of the first one not fully done. A ticket in no
// milestone belongs to no phase.
func phaseProgress(issues []Issue) (progress []PhaseProgress, current string) {
	type phase struct {
		order float64
		PhaseProgress
	}
	var phases []phase
	for _, issue := range issues {
		if issue.Milestone.ID == "" || issue.StateType == stateTypeCanceled {
			continue
		}
		i := slices.IndexFunc(phases, func(p phase) bool { return p.Name == issue.Milestone.Name })
		if i < 0 {
			phases = append(phases, phase{order: issue.Milestone.SortOrder, PhaseProgress: PhaseProgress{Name: issue.Milestone.Name}})
			i = len(phases) - 1
		}
		phases[i].Total++
		if issue.StateType == stateTypeCompleted {
			phases[i].Done++
		}
	}
	slices.SortFunc(phases, func(a, b phase) int {
		switch {
		case a.order < b.order:
			return -1
		case a.order > b.order:
			return 1
		}
		return strings.Compare(a.Name, b.Name)
	})
	for _, p := range phases {
		progress = append(progress, p.PhaseProgress)
		if current == "" && p.Done < p.Total {
			current = p.Name
		}
	}
	return progress, current
}

// phaseEligible reports whether a start may delegate issue: a code-lane ticket
// the dispatcher sizes within the ceiling, with the project's repository label,
// that nobody has begun, carries no hold label — which also withholds the claim
// of a run already waiting — has no delegate yet and no run row that has ended,
// is queued, waits for a decision or is in flight. A workflow path in its body changes nothing.
func phaseEligible(issue Issue, repo string, run TicketRun) bool {
	if !delegateLane.MatchString(issue.Title) ||
		// An unknown state reads as started.
		!slices.Contains(unstartedStates, issue.StateType) ||
		issue.DelegatedTo != "" || run.Ended || run.Queued || run.Decision || run.Stage != "" || carriesHoldLabel(issue.Labels) {
		return false
	}
	if _, reason, _ := repository(issue.Labels, []string{repo}); reason != "" {
		return false
	}
	_, _, reason, _ := ticketSize(issue)
	return reason == ""
}

// startPhase carries out p's pending start request against the snapshot just
// read: it is refused when Linear could not be read, when the repository was
// not read this poll or could not be, when the project has no current phase, when the current phase is
// no longer the one the owner confirmed, or when nothing is eligible; otherwise
// every eligible ticket is delegated. A delegation that fails leaves the request
// pending, and the next poll skips what was already delegated, whether or not the
// owner took it back since; a request with nothing else left is carried out. While
// the records cannot be read nothing is delegated and the request stays pending. It
// returns the tickets the request covers, reached or not, or none when it is refused.
func startPhase(ctx context.Context, d Deps, p PhaseProject, v phaseView, read *RepoReach) (covered []string) {
	refusal := ""
	switch {
	case v.snapshot.Unreadable:
		refusal = v.snapshot.Reason
	case read == nil:
		refusal = StartRefusedUnchecked
	case !read.Reachable:
		refusal = StartRefusedUnreachable
	case v.snapshot.Current == "":
		refusal = StartRefusedNoPhase
	case v.snapshot.Current != p.StartPhase:
		refusal = StartRefusedPhaseMoved
	case len(v.eligible) == 0:
		refusal = StartRefusedNoEligible
	}
	if refusal == "" {
		covered = v.snapshot.Eligible
		delegated := 0
		starts, err := startRecords(ctx, d, covered)
		for _, issue := range v.eligible {
			if start := starts[issue.ID]; err == nil && start.Confirmed && !start.ConfirmedAt.Before(p.StartRequestedAt) {
				d.Logger.Info("phaseTicketSkipped", "ticket", issue.ID, "repo", p.Repository, "reason", "taken-back")
				continue
			}
			if err == nil {
				err = delegateForOwner(ctx, d, issue)
			}
			if err != nil {
				d.Logger.Error("phaseDelegationFailed", "repo", p.Repository, "phase", p.StartPhase,
					"delegated", delegated, "err", err.Error())
				return covered
			}
			delegated++
		}
		d.Logger.Info("phaseStarted", "repo", p.Repository, "phase", p.StartPhase,
			"eligible", len(v.eligible), "delegated", delegated)
	} else {
		d.Logger.Warn("phaseStartRefused", "repo", p.Repository, "phase", p.StartPhase, "reason", refusal)
	}
	if err := d.ProjectPhases.Projects.ResolveStart(ctx, p.Repository, p.StartRequestedAt, refusal); err != nil {
		d.Logger.Warn("phaseStartNotSettled", "repo", p.Repository, "err", err.Error())
	}
	return covered
}

// startRecords reads the records of tickets, or none when no store keeps them.
func startRecords(ctx context.Context, d Deps, tickets []string) (map[string]BlockerStart, error) {
	if d.ProjectPhases.Starts == nil {
		return nil, nil
	}
	return d.ProjectPhases.Starts.BlockerStarts(ctx, tickets)
}

// delegateForOwner delegates issue, recorded first as the owner's and then as
// confirmed: one taken back before it has a run row leaves nothing else to tell it
// by. A failed delegation Linear made all the same counts as made.
func delegateForOwner(ctx context.Context, d Deps, issue Issue) error {
	starts := d.ProjectPhases.Starts
	if starts == nil {
		return d.ProjectPhases.Issues.DelegateIssue(ctx, issue.UUID)
	}
	if err := starts.RecordOwner(ctx, issue.ID, d.Now()); err != nil {
		return err
	}
	delegated, _, err := delegate(ctx, d, issue)
	if !delegated {
		return err
	}
	settleCtx, cancel := settling(ctx)
	defer cancel()
	if err := starts.ConfirmBlockerStart(settleCtx, issue.ID, issue.UpdatedAt, d.Now()); err != nil {
		d.Logger.Warn("phaseStartNotRecorded", "ticket", issue.ID, "err", err.Error())
	}
	return nil
}
