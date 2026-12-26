package dispatcher

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

var widgetReach = []RepoReach{{Repository: "octo/widget", Reachable: true}}

var phaseNow = time.Date(2026, 10, 21, 9, 0, 0, 0, time.UTC)

type fakePhaseProjects struct {
	listed   []PhaseProject
	err      error
	resolved []string
}

func (f *fakePhaseProjects) Listed(context.Context) ([]PhaseProject, error) { return f.listed, f.err }

func (f *fakePhaseProjects) ResolveStart(_ context.Context, repo string, _ time.Time, refusal string) error {
	f.resolved = append(f.resolved, repo+":"+refusal)
	return nil
}

type fakeSnapshots struct{ got []PhaseSnapshot }

func (f *fakeSnapshots) RecordSnapshots(_ context.Context, s []PhaseSnapshot) error {
	f.got = s
	return nil
}

type fakeRuns map[string]TicketRun

func (f fakeRuns) TicketRuns(context.Context, []string) (map[string]TicketRun, error) { return f, nil }

type fakeProjectIssues struct {
	issues    []Issue
	err       error
	delegated []string
	reads     int
}

func (f *fakeProjectIssues) ProjectIssues(context.Context, []string) ([]Issue, error) {
	f.reads++
	return f.issues, f.err
}

func (f *fakeProjectIssues) DelegateIssue(_ context.Context, id string) error {
	f.delegated = append(f.delegated, id)
	return nil
}

type fakeClosures struct {
	tickets [][]string
	settled []string
	at      time.Time
	err     error
}

func (f *fakeClosures) RecordTicketsClosed(_ context.Context, tickets, settled []string, at time.Time) (int, error) {
	f.tickets = append(f.tickets, tickets)
	f.settled = append(f.settled, settled...)
	f.at = at
	return len(tickets), f.err
}

type countingPullRequests struct {
	*fakePullRequests
	listed []string
}

func (c *countingPullRequests) Closed(ctx context.Context, repo string) ([]ClosedPR, error) {
	c.listed = append(c.listed, repo)
	return c.fakePullRequests.Closed(ctx, repo)
}

func phaseIssue(id, state, milestone string, order float64, delegate string) Issue {
	return Issue{
		ID: id, UUID: "uuid-" + id, Title: "[BE] " + id, Labels: []string{"size:S", "repo:octo/widget"},
		StateType: state, DelegatedTo: delegate, Project: "Roadmap",
		Milestone: Milestone{ID: milestone, Name: milestone, SortOrder: order},
	}
}

func phaseDeps(projects *fakePhaseProjects, snaps *fakeSnapshots, runs fakeRuns, issues *fakeProjectIssues) Deps {
	return Deps{
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now:    func() time.Time { return phaseNow },
		ProjectPhases: ProjectPhaseDeps{
			Projects: projects, Snapshots: snaps, Runs: runs, Issues: issues,
		},
		PullRequests: &fakePullRequests{},
	}
}

func widget(phase string) PhaseProject {
	return PhaseProject{Repository: "octo/widget", LinearProject: "Roadmap", StartPhase: phase, StartRequestedAt: phaseNow}
}

func TestPhaseEligibleTable(t *testing.T) {
	ok := phaseIssue("FRG-1", "unstarted", "P1", 1, "")
	with := func(f func(*Issue)) Issue {
		i := ok
		f(&i)
		return i
	}
	withBody := func(body string) Issue { return with(func(i *Issue) { i.Body = body }) }
	const constraint = "Do not edit anything under `.github/workflows/`."
	tests := []struct {
		name  string
		issue Issue
		run   TicketRun
		want  bool
	}{
		{"code lane with a size", ok, TicketRun{}, true},
		{"slice lane in any case", with(func(i *Issue) { i.Title = "[slice] x" }), TicketRun{}, true},
		{"infra lane", with(func(i *Issue) { i.Title = "[INFRA] x" }), TicketRun{}, false},
		{"ops lane", with(func(i *Issue) { i.Title = "[OPS] x" }), TicketRun{}, false},
		{"no size label", with(func(i *Issue) { i.Labels = []string{"repo:octo/widget"} }), TicketRun{}, true},
		{"no size label, sized above the ceiling", with(func(i *Issue) {
			i.Labels = []string{"repo:octo/widget"}
			i.Body = "## Acceptance criteria\n" + strings.Repeat("1. A criterion.\n", maxACs+1)
		}), TicketRun{}, false},
		{"a size label outside the ladder", with(func(i *Issue) { i.Labels = []string{"size:enormous", "repo:octo/widget"} }), TicketRun{}, false},
		{"another repository", with(func(i *Issue) { i.Labels = []string{"size:S", "repo:octo/other"} }), TicketRun{}, false},
		{"started", with(func(i *Issue) { i.StateType = "started" }), TicketRun{}, false},
		{"completed", with(func(i *Issue) { i.StateType = "completed" }), TicketRun{}, false},
		{"names a workflow path", with(func(i *Issue) { i.Body = "edit .github/workflows/ci.yml" }), TicketRun{}, true},
		{"the directory in another sentence", withBody("Keep the checks green. Leave `.github/workflows/` alone."), TicketRun{}, true},
		{"only the constraint sentence", withBody(constraint), TicketRun{}, true},
		{"held by the owner", with(func(i *Issue) { i.Labels = append([]string{"Wingman:Hold"}, i.Labels...) }), TicketRun{}, false},
		{"already delegated", with(func(i *Issue) { i.DelegatedTo = "agent-1" }), TicketRun{}, false},
		{"run row ended", ok, TicketRun{Ended: true}, false},
		{"run queued", ok, TicketRun{Queued: true}, false},
		{"run in flight", ok, TicketRun{Stage: PhaseStageBuilding}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := phaseEligible(tt.issue, "octo/widget", tt.run); got != tt.want {
				t.Errorf("phaseEligible = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestPollProjectsSnapshotsTheCurrentPhase(t *testing.T) {
	snaps := &fakeSnapshots{}
	blocked := phaseIssue("FRG-4", "unstarted", "P2", 2, "")
	blocked.BlockedByOpen = []string{"FRG-3"}
	queuedBlocked := phaseIssue("FRG-6", "unstarted", "P2", 2, "agent-1")
	queuedBlocked.BlockedByOpen = []string{"FRG-3"}
	issues := &fakeProjectIssues{issues: []Issue{
		phaseIssue("FRG-1", "completed", "P1", 1, ""),
		phaseIssue("FRG-2", "completed", "P1", 1, ""),
		phaseIssue("FRG-3", "started", "P2", 2, "agent-1"),
		blocked,
		phaseIssue("FRG-5", "unstarted", "P2", 2, ""),
		queuedBlocked,
		phaseIssue("FRG-7", "unstarted", "P3", 3, ""),
		phaseIssue("FRG-8", "canceled", "P2", 2, ""),
	}}
	runs := fakeRuns{"FRG-3": {Stage: PhaseStageBuilding}, "FRG-6": {Queued: true}}
	pollProjects(context.Background(), phaseDeps(&fakePhaseProjects{listed: []PhaseProject{{Repository: "octo/widget", LinearProject: "Roadmap"}}}, snaps, runs, issues), widgetReach, nil)

	if len(snaps.got) != 1 {
		t.Fatalf("recorded %d snapshots, want 1", len(snaps.got))
	}
	got := snaps.got[0]
	wantPhases := []PhaseProgress{{"P1", 2, 2}, {"P2", 0, 4}, {"P3", 0, 1}}
	if !slices.Equal(got.Phases, wantPhases) || got.Current != "P2" {
		t.Errorf("phases = %v current %q, want %v current P2", got.Phases, got.Current, wantPhases)
	}
	if got.LinearProject != "Roadmap" {
		t.Errorf("linear project = %q, want Roadmap", got.LinearProject)
	}
	if want := []PhaseTicket{{ID: "FRG-3", Title: "[BE] FRG-3", Stage: "building"}}; !slices.Equal(got.InFlight, want) || got.Queued != 1 || got.QueuedBlocked != 1 || got.EligibleBlocked != 1 {
		t.Errorf("in flight %v queued %d queued blocked %d eligible blocked %d", got.InFlight, got.Queued, got.QueuedBlocked, got.EligibleBlocked)
	}
	if want := []string{"FRG-4", "FRG-5"}; !slices.Equal(got.Eligible, want) {
		t.Errorf("eligible = %v, want %v", got.Eligible, want)
	}
}

func TestPollProjectsMarksTheRunsOfCompletedAndCanceledTickets(t *testing.T) {
	for _, tt := range []struct {
		name string
		err  error
	}{
		{"recorded", nil},
		{"the store fails", errors.New("firestore unavailable")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			snaps := &fakeSnapshots{}
			issues := &fakeProjectIssues{issues: []Issue{
				phaseIssue("FRG-1", "completed", "P1", 1, ""),
				phaseIssue("FRG-2", "canceled", "P1", 1, ""),
				phaseIssue("FRG-3", "started", "P1", 1, "agent-1"),
				phaseIssue("FRG-4", "unstarted", "P1", 1, ""),
			}}
			closures := &fakeClosures{err: tt.err}
			d := phaseDeps(&fakePhaseProjects{listed: []PhaseProject{{Repository: "octo/widget", LinearProject: "Roadmap"}}}, snaps, fakeRuns{}, issues)
			d.ProjectPhases.Closures = closures
			pollProjects(context.Background(), d, widgetReach, nil)
			if len(closures.tickets) != 1 || !slices.Equal(closures.tickets[0], []string{"FRG-1", "FRG-2"}) || !closures.at.Equal(phaseNow) {
				t.Fatalf("marked closed %v at %v, want [FRG-1 FRG-2] once at %v", closures.tickets, closures.at, phaseNow)
			}
			if !slices.Equal(closures.settled, []string{"FRG-1", "FRG-2"}) {
				t.Errorf("seen closed = %v, want the completed FRG-1 and the canceled FRG-2", closures.settled)
			}
			if len(snaps.got) != 1 || snaps.got[0].Unreadable {
				t.Errorf("snapshots = %+v, want the project's snapshot recorded whatever the marking did", snaps.got)
			}
		})
	}
}

func TestPollProjectsMarksTheRunOfATicketAMergedPullRequestNames(t *testing.T) {
	merged := time.Date(2026, 10, 20, 9, 0, 0, 0, time.UTC)
	tests := []struct {
		name string
		prs  []ClosedPR
		want []string
	}{
		{"merged title with Linear's closed ticket", []ClosedPR{{Title: "feat: FRG-4 add y", MergedAt: merged}}, []string{"FRG-1", "FRG-4"}},
		{"open ticket in an unmerged pull request", []ClosedPR{{Title: "feat: FRG-4 add y"}}, []string{"FRG-1"}},
		{"open ticket inside a longer id", []ClosedPR{{Title: "feat: FRG-45 add y", MergedAt: merged}}, []string{"FRG-1"}},
		{"open ticket absent from every title", []ClosedPR{{Title: "feat: add y", MergedAt: merged}}, []string{"FRG-1"}},
		{"closed ticket also named by a merged title", []ClosedPR{{Title: "feat: FRG-1 add y", MergedAt: merged}}, []string{"FRG-1"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			issues := &fakeProjectIssues{issues: []Issue{
				phaseIssue("FRG-1", "completed", "P1", 1, ""),
				phaseIssue("FRG-4", "started", "P1", 1, ""),
			}}
			closures := &fakeClosures{}
			d := phaseDeps(&fakePhaseProjects{listed: []PhaseProject{{Repository: "octo/widget", LinearProject: "Roadmap"}}}, &fakeSnapshots{}, fakeRuns{}, issues)
			d.ProjectPhases.Closures = closures
			d.PullRequests = &fakePullRequests{closed: map[string][]ClosedPR{"octo/widget": tt.prs}}
			pollProjects(context.Background(), d, widgetReach, nil)
			if len(closures.tickets) != 1 || !slices.Equal(closures.tickets[0], tt.want) {
				t.Fatalf("marked closed %v, want %v once", closures.tickets, tt.want)
			}
			if !slices.Equal(closures.settled, []string{"FRG-1"}) {
				t.Errorf("seen closed = %v, want FRG-1 alone: FRG-4 is open", closures.settled)
			}
		})
	}
}

func TestPollProjectsReadsEachRepositoryOnceAndUsesATruncatedListing(t *testing.T) {
	merged := time.Date(2026, 10, 20, 9, 0, 0, 0, time.UTC)
	issues := &fakeProjectIssues{issues: []Issue{phaseIssue("FRG-4", "started", "P1", 1, "")}}
	closures := &fakeClosures{}
	projects := &fakePhaseProjects{listed: []PhaseProject{
		{Repository: "octo/widget", LinearProject: "Roadmap"},
		{Repository: "Octo/Widget", LinearProject: "Backlog"},
	}}
	d := phaseDeps(projects, &fakeSnapshots{}, fakeRuns{}, issues)
	d.ProjectPhases.Closures = closures
	prs := &countingPullRequests{fakePullRequests: &fakePullRequests{
		closed:    map[string][]ClosedPR{"octo/widget": {{Title: "feat: FRG-4 add y", MergedAt: merged}}},
		closedErr: ErrClosedTruncated, keepOnErr: true,
	}}
	d.PullRequests = prs
	pollProjects(context.Background(), d, widgetReach, nil)
	if !slices.Equal(prs.listed, []string{"octo/widget"}) {
		t.Fatalf("listed %v, want the repository once", prs.listed)
	}
	if len(closures.tickets) != 1 || !slices.Equal(closures.tickets[0], []string{"FRG-4"}) {
		t.Fatalf("marked closed %v, want [FRG-4] once from the truncated listing", closures.tickets)
	}
}

func TestPollProjectsReadsTheOtherRepositoriesWhenOneListingFails(t *testing.T) {
	merged := time.Date(2026, 10, 20, 9, 0, 0, 0, time.UTC)
	issues := &fakeProjectIssues{issues: []Issue{phaseIssue("FRG-4", "started", "P1", 1, "")}}
	closures := &fakeClosures{}
	projects := &fakePhaseProjects{listed: []PhaseProject{
		{Repository: "octo/widget", LinearProject: "Roadmap"},
		{Repository: "octo/gadget", LinearProject: "Backlog"},
	}}
	d := phaseDeps(projects, &fakeSnapshots{}, fakeRuns{}, issues)
	d.ProjectPhases.Closures = closures
	d.PullRequests = &fakePullRequests{
		closed:    map[string][]ClosedPR{"octo/gadget": {{Title: "feat: FRG-4 add y", MergedAt: merged}}},
		closedErr: errors.New("github unavailable"), failClosed: "octo/widget",
	}
	pollProjects(context.Background(), d, widgetReach, nil)
	if len(closures.tickets) != 1 || !slices.Equal(closures.tickets[0], []string{"FRG-4"}) {
		t.Fatalf("marked closed %v, want [FRG-4] once from the repository that listed", closures.tickets)
	}
}

func TestPollProjectsKeepsMarkingLinearClosedTicketsWhenThePullRequestsCannotBeRead(t *testing.T) {
	snaps := &fakeSnapshots{}
	issues := &fakeProjectIssues{issues: []Issue{
		phaseIssue("FRG-1", "completed", "P1", 1, ""),
		phaseIssue("FRG-4", "started", "P1", 1, ""),
	}}
	closures := &fakeClosures{}
	var logged strings.Builder
	d := phaseDeps(&fakePhaseProjects{listed: []PhaseProject{{Repository: "octo/widget", LinearProject: "Roadmap"}}}, snaps, fakeRuns{}, issues)
	d.Logger = slog.New(slog.NewTextHandler(&logged, nil))
	d.ProjectPhases.Closures = closures
	d.PullRequests = &fakePullRequests{closedErr: errors.New("github unavailable")}
	pollProjects(context.Background(), d, widgetReach, nil)
	if len(closures.tickets) != 1 || !slices.Equal(closures.tickets[0], []string{"FRG-1"}) {
		t.Fatalf("marked closed %v, want [FRG-1] once", closures.tickets)
	}
	if got := logged.String(); !strings.Contains(got, "mergedPullRequestsUnread") || !strings.Contains(got, "github unavailable") {
		t.Errorf("log = %q, want a mergedPullRequestsUnread warning carrying the error", got)
	}
	if len(snaps.got) != 1 || snaps.got[0].Unreadable {
		t.Errorf("snapshots = %+v, want the project's snapshot recorded", snaps.got)
	}
}

func TestStartDelegatesTheCurrentPhaseOnceAndIsIdempotent(t *testing.T) {
	projects := &fakePhaseProjects{listed: []PhaseProject{widget("P1")}}
	issues := &fakeProjectIssues{issues: []Issue{
		phaseIssue("FRG-1", "unstarted", "P1", 1, ""),
		phaseIssue("FRG-2", "unstarted", "P1", 1, "agent-1"),
		phaseIssue("FRG-3", "unstarted", "P2", 2, ""),
	}}
	d := phaseDeps(projects, &fakeSnapshots{}, fakeRuns{}, issues)
	pollProjects(context.Background(), d, widgetReach, nil)
	if want := []string{"uuid-FRG-1"}; !slices.Equal(issues.delegated, want) {
		t.Fatalf("delegated %v, want %v: another phase's ticket or one already delegated was taken", issues.delegated, want)
	}
	if want := []string{"octo/widget:"}; !slices.Equal(projects.resolved, want) {
		t.Fatalf("resolved %v, want %v", projects.resolved, want)
	}

	issues.issues[0].DelegatedTo = "agent-1"
	pollProjects(context.Background(), d, widgetReach, nil)
	if len(issues.delegated) != 1 {
		t.Errorf("delegated %v after a second poll, want nothing more", issues.delegated)
	}
}

func TestStartDelegatesTicketsWhateverTheySayAboutWorkflows(t *testing.T) {
	projects := &fakePhaseProjects{listed: []PhaseProject{widget("P1")}}
	snaps := &fakeSnapshots{}
	constraint := phaseIssue("FRG-1", "unstarted", "P1", 1, "")
	constraint.Body = "## Constraint\n\nDo not edit anything under `.github/workflows/`.\n\n## Files\n\n- internal/dispatcher/projects.go\n"
	crlf := phaseIssue("FRG-2", "unstarted", "P1", 1, "")
	crlf.Body = strings.ReplaceAll(constraint.Body, "\n", "\r\n")
	crlf.BlockedByOpen = []string{"FRG-9"}
	naming := phaseIssue("FRG-3", "unstarted", "P1", 1, "")
	naming.Body = constraint.Body + "\nAlso edit `.github/workflows/ci.yml`.\n"
	naming.BlockedByOpen = []string{"FRG-9"}
	elsewhere := phaseIssue("FRG-4", "unstarted", "P1", 1, "")
	elsewhere.Body = "Keep the checks green. Leave `.github/workflows/` alone."
	issues := &fakeProjectIssues{issues: []Issue{constraint, crlf, naming, elsewhere}}
	pollProjects(context.Background(), phaseDeps(projects, snaps, fakeRuns{}, issues), widgetReach, nil)

	if len(snaps.got) != 1 {
		t.Fatalf("recorded %d snapshots, want 1", len(snaps.got))
	}
	if want := []string{"FRG-1", "FRG-2", "FRG-3", "FRG-4"}; !slices.Equal(snaps.got[0].Eligible, want) {
		t.Errorf("eligible = %v, want %v", snaps.got[0].Eligible, want)
	}
	if got := snaps.got[0].EligibleBlocked; got != 2 {
		t.Errorf("eligible blocked = %d, want 2: a blocked ticket naming a workflow file is still eligible", got)
	}
	if want := []string{"uuid-FRG-1", "uuid-FRG-2", "uuid-FRG-3", "uuid-FRG-4"}; !slices.Equal(issues.delegated, want) {
		t.Errorf("delegated %v, want %v", issues.delegated, want)
	}
	if want := []string{"octo/widget:"}; !slices.Equal(projects.resolved, want) {
		t.Errorf("resolved %v, want %v", projects.resolved, want)
	}
}

func TestStartIsRefusedWhenThePhaseMoved(t *testing.T) {
	projects := &fakePhaseProjects{listed: []PhaseProject{widget("P1")}}
	issues := &fakeProjectIssues{issues: []Issue{
		phaseIssue("FRG-1", "completed", "P1", 1, ""),
		phaseIssue("FRG-2", "unstarted", "P2", 2, ""),
	}}
	pollProjects(context.Background(), phaseDeps(projects, &fakeSnapshots{}, fakeRuns{}, issues), widgetReach, nil)
	if len(issues.delegated) != 0 {
		t.Fatalf("delegated %v, want nothing once the confirmed phase is done", issues.delegated)
	}
	if want := []string{"octo/widget:phase-moved"}; !slices.Equal(projects.resolved, want) {
		t.Errorf("resolved %v, want %v", projects.resolved, want)
	}
}

func TestStartDelegatesNothingWhenLinearCannotBeRead(t *testing.T) {
	projects := &fakePhaseProjects{listed: []PhaseProject{widget("P1")}}
	snaps := &fakeSnapshots{}
	issues := &fakeProjectIssues{err: errors.New("page 2 failed"), issues: []Issue{
		phaseIssue("FRG-1", "unstarted", "P1", 1, ""), phaseIssue("FRG-2", "completed", "P1", 1, ""),
	}}
	closures := &fakeClosures{}
	d := phaseDeps(projects, snaps, fakeRuns{}, issues)
	d.ProjectPhases.Closures = closures
	pollProjects(context.Background(), d, widgetReach, nil)
	if len(issues.delegated) != 0 {
		t.Fatalf("delegated %v from a failed read", issues.delegated)
	}
	if len(closures.tickets) != 0 {
		t.Fatalf("marked closed %v from a failed read", closures.tickets)
	}
	if len(snaps.got) != 1 || !snaps.got[0].Unreadable || snaps.got[0].Reason != StartRefusedUnreadable || !snaps.got[0].At.Equal(phaseNow) ||
		snaps.got[0].LinearProject != "Roadmap" {
		t.Errorf("snapshot = %+v, want unreadable with its reason and time", snaps.got)
	}
	if want := []string{"octo/widget:linear-unreadable"}; !slices.Equal(projects.resolved, want) {
		t.Errorf("resolved %v, want %v", projects.resolved, want)
	}
}

func TestProjectIssuesReadsWhenEachTicketWasCreatedAndLastChanged(t *testing.T) {
	created, updated := time.Date(2026, 10, 4, 9, 0, 0, 0, time.UTC), time.Date(2026, 10, 4, 9, 30, 0, 123_000_000, time.UTC)
	node := linearNode("FRG-1", 2, "size:S")
	node["createdAt"], node["updatedAt"] = "2026-10-04T09:00:00.000Z", "2026-10-04T09:30:00.123Z"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), `createdAt\n`) || !strings.Contains(string(body), `updatedAt\n`) {
			t.Errorf("the query asked for neither time: %s", body)
		}
		_ = json.NewEncoder(w).Encode(linearReply("agent-1", false, "", node))
	}))
	defer srv.Close()
	l := Linear{Endpoint: srv.URL, Tokens: fixedToken("linear-token"), Delegate: "agent-1", Client: srv.Client()}
	issues, err := l.ProjectIssues(context.Background(), []string{"Roadmap"})
	if err != nil || len(issues) != 1 || !issues[0].CreatedAt.Equal(created) || !issues[0].UpdatedAt.Equal(updated) {
		t.Fatalf("ProjectIssues = %+v, %v, want FRG-1 created %v and changed %v", issues, err, created, updated)
	}
}

func TestProjectIssuesReadsTheTitleOfEachOpenBlocker(t *testing.T) {
	node := linearNode("FRG-1", 2, "size:S")
	blocker := func(id, state, title string) map[string]any {
		issue := map[string]any{"identifier": id, "state": map[string]any{"type": state}}
		if title != "" {
			issue["title"] = title
		}
		return map[string]any{"type": "blocks", "issue": issue}
	}
	node["inverseRelations"] = map[string]any{"nodes": []map[string]any{
		blocker("FRG-2", "started", "Store the feed"), blocker("FRG-3", "started", ""), blocker("FRG-4", "completed", "Done"),
	}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if _, relations, _ := strings.Cut(string(body), "inverseRelations"); !strings.Contains(relations, `title\n`) {
			t.Errorf("the query asked for no blocker's title: %s", body)
		}
		_ = json.NewEncoder(w).Encode(linearReply("agent-1", false, "", node))
	}))
	defer srv.Close()
	l := Linear{Endpoint: srv.URL, Tokens: fixedToken("linear-token"), Delegate: "agent-1", Client: srv.Client()}
	issues, err := l.ProjectIssues(context.Background(), []string{"Roadmap"})
	if err != nil || len(issues) != 1 || !maps.Equal(issues[0].BlockerTitles, map[string]string{"FRG-2": "Store the feed"}) {
		t.Fatalf("ProjectIssues = %+v, %v, want the title of FRG-2 alone", issues, err)
	}
}

func TestProjectIssuesFailsOnAPartialRead(t *testing.T) {
	refuseSecond := func(n int, _ string) bool { return n == 1 }
	srv, _ := gatedServer(t, refuseSecond,
		linearReply("agent-1", true, "cursor-1", linearNode("FRG-1", 2, "size:S")),
		linearReply("agent-1", false, "", linearNode("FRG-2", 2, "size:S")))
	l := Linear{Endpoint: linearURL(srv), Tokens: fixedToken("linear-token"), Delegate: "agent-1", Client: srv.Client(), Page: 1}
	issues, err := l.ProjectIssues(context.Background(), []string{"Roadmap"})
	if err == nil || issues != nil {
		t.Fatalf("ProjectIssues = %v, %v, want no issues from a read that lost a page", issues, err)
	}
}

func TestDelegateIssueFailsUnlessLinearReportsTheDelegate(t *testing.T) {
	reply := func(delegate string, success bool) map[string]any {
		return map[string]any{"data": map[string]any{"issueUpdate": map[string]any{
			"success": success, "issue": map[string]any{"delegate": map[string]any{"id": delegate}}}}}
	}
	for name, tt := range map[string]struct {
		delegate string
		success  bool
		wantErr  bool
	}{
		"delegated to the agent":    {"agent-1", true, false},
		"delegated to someone else": {"someone-else", true, true},
		"reported unsuccessful":     {"agent-1", false, true},
	} {
		t.Run(name, func(t *testing.T) {
			srv, seen := queryServer(t, reply(tt.delegate, tt.success))
			l := Linear{Endpoint: linearURL(srv), Tokens: fixedToken("t"), Delegate: "agent-1", Client: srv.Client()}
			err := l.DelegateIssue(context.Background(), "uuid-1")
			if (err != nil) != tt.wantErr {
				t.Errorf("err = %v, want error %v", err, tt.wantErr)
			}
			if got := (*seen)[0].query; !strings.Contains(got, "delegateId") {
				t.Errorf("the mutation does not set the delegate: %s", got)
			}
		})
	}
}

func TestStartIsRefusedWhenNothingIsEligible(t *testing.T) {
	projects := &fakePhaseProjects{listed: []PhaseProject{widget("P1")}}
	held := phaseIssue("FRG-1", "unstarted", "P1", 1, "")
	held.Labels = append(held.Labels, holdTicketLabel)
	issues := &fakeProjectIssues{issues: []Issue{held}}
	pollProjects(context.Background(), phaseDeps(projects, &fakeSnapshots{}, fakeRuns{}, issues), widgetReach, nil)
	if len(issues.delegated) != 0 {
		t.Fatalf("delegated %v, want nothing", issues.delegated)
	}
	if want := []string{"octo/widget:no-eligible-ticket"}; !slices.Equal(projects.resolved, want) {
		t.Errorf("resolved %v, want %v", projects.resolved, want)
	}
}

func TestAProjectWithNoPendingRequestIsSnapshottedAndLeftAlone(t *testing.T) {
	p := widget("")
	p.StartRequestedAt = time.Time{}
	projects := &fakePhaseProjects{listed: []PhaseProject{p}}
	issues := &fakeProjectIssues{issues: []Issue{phaseIssue("FRG-1", "unstarted", "P1", 1, "")}}
	snaps := &fakeSnapshots{}
	pollProjects(context.Background(), phaseDeps(projects, snaps, fakeRuns{}, issues), widgetReach, nil)
	if len(snaps.got) != 1 || len(issues.delegated) != 0 || len(projects.resolved) != 0 {
		t.Errorf("snapshots %d, delegated %v, resolved %v: want a snapshot and nothing else", len(snaps.got), issues.delegated, projects.resolved)
	}
}

func TestPollProjectsReadsNothingWithoutListedProjects(t *testing.T) {
	issues := &fakeProjectIssues{}
	pollProjects(context.Background(), phaseDeps(&fakePhaseProjects{}, &fakeSnapshots{}, fakeRuns{}, issues), widgetReach, nil)
	if issues.reads != 0 {
		t.Errorf("Linear was read %d times with no project listed", issues.reads)
	}
}

func TestACompletedTicketIsNeverInFlightOrQueued(t *testing.T) {
	snaps := &fakeSnapshots{}
	issues := &fakeProjectIssues{issues: []Issue{
		phaseIssue("FRG-1", "completed", "P1", 1, ""),
		phaseIssue("FRG-2", "unstarted", "P1", 1, ""),
	}}
	runs := fakeRuns{"FRG-1": {Stage: PhaseStageBuilding}}
	pollProjects(context.Background(), phaseDeps(&fakePhaseProjects{listed: []PhaseProject{{Repository: "octo/widget", LinearProject: "Roadmap"}}}, snaps, runs, issues), widgetReach, nil)
	if got := snaps.got[0]; len(got.InFlight) != 0 || got.Queued != 0 {
		t.Errorf("in flight %v queued %d, want the completed ticket left out", got.InFlight, got.Queued)
	}
}

func TestPhaseProgressLeavesCanceledTicketsOut(t *testing.T) {
	progress, current := phaseProgress([]Issue{
		phaseIssue("FRG-1", "completed", "P1", 1, ""),
		phaseIssue("FRG-2", "canceled", "P1", 1, ""),
	})
	if want := []PhaseProgress{{"P1", 1, 1}}; !slices.Equal(progress, want) || current != "" {
		t.Errorf("progress %v current %q, want %v with no current phase", progress, current, want)
	}
}

func TestPollReadsProjectPhasesOnlyAgainstAUsableAllowlist(t *testing.T) {
	for name, tt := range map[string]struct {
		cfg   Config
		reads int
	}{
		"empty":      {Config{}, 0},
		"unreadable": {Config{ReposErr: errFirestore}, 0},
		"usable":     {Config{Repos: []string{"octo/widget"}}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			issues := &fakeProjectIssues{}
			deps := pollDeps(fakeSource{}, &fakeQueue{}, &fakeWorkflow{})
			deps.ProjectPhases = ProjectPhaseDeps{
				Projects:  &fakePhaseProjects{listed: []PhaseProject{{Repository: "octo/widget", LinearProject: "Roadmap"}}},
				Snapshots: &fakeSnapshots{}, Runs: fakeRuns{}, Issues: issues,
			}
			if _, err := Poll(context.Background(), deps, tt.cfg); err != nil {
				t.Fatal(err)
			}
			if issues.reads != tt.reads {
				t.Errorf("Linear read %d times, want %d", issues.reads, tt.reads)
			}
		})
	}
}

func TestStartIsRefusedOnAnUnreachableRepository(t *testing.T) {
	projects := &fakePhaseProjects{listed: []PhaseProject{widget("P1")}}
	issues := &fakeProjectIssues{issues: []Issue{phaseIssue("FRG-1", "unstarted", "P1", 1, "")}}
	reaches := []RepoReach{{Repository: "Octo/Widget", Reachable: false, Reason: ReachForbidden}}
	pollProjects(context.Background(), phaseDeps(projects, &fakeSnapshots{}, fakeRuns{}, issues), reaches, nil)
	if len(issues.delegated) != 0 {
		t.Fatalf("delegated %v on an unreachable repository", issues.delegated)
	}
	if want := []string{"octo/widget:repository-unreachable"}; !slices.Equal(projects.resolved, want) {
		t.Errorf("resolved %v, want %v", projects.resolved, want)
	}
}

func TestStartIsRefusedWhenTheProjectHasNoCurrentPhase(t *testing.T) {
	projects := &fakePhaseProjects{listed: []PhaseProject{widget("P1")}}
	issues := &fakeProjectIssues{issues: []Issue{phaseIssue("FRG-1", "completed", "P1", 1, "")}}
	pollProjects(context.Background(), phaseDeps(projects, &fakeSnapshots{}, fakeRuns{}, issues), widgetReach, nil)
	if want := []string{"octo/widget:no-current-phase"}; !slices.Equal(projects.resolved, want) {
		t.Errorf("resolved %v, want %v", projects.resolved, want)
	}
}

func TestLinearProjectsKeepEveryDistinctSpelling(t *testing.T) {
	got := linearProjects([]PhaseProject{{LinearProject: "Roadmap"}, {LinearProject: "roadmap"}, {LinearProject: "Roadmap"}, {LinearProject: "Other"}})
	if want := []string{"Roadmap", "roadmap", "Other"}; !slices.Equal(got, want) {
		t.Errorf("linearProjects = %v, want %v", got, want)
	}
}

func TestLinearPageSizeIsTheConfiguredPositiveOrTheDefault(t *testing.T) {
	for page, want := range map[int]int{50: 50, 0: linearPage, -3: linearPage} {
		if got := (Linear{Page: page}).pageSize(); got != want {
			t.Errorf("Page %d: pageSize = %d, want %d", page, got, want)
		}
	}
}

func TestACanceledTicketIsNeverInFlightOrQueued(t *testing.T) {
	snaps := &fakeSnapshots{}
	issues := &fakeProjectIssues{issues: []Issue{
		phaseIssue("FRG-1", "canceled", "P1", 1, ""),
		phaseIssue("FRG-2", "unstarted", "P1", 1, ""),
	}}
	runs := fakeRuns{"FRG-1": {Stage: PhaseStageBuilding}}
	pollProjects(context.Background(), phaseDeps(&fakePhaseProjects{listed: []PhaseProject{{Repository: "octo/widget", LinearProject: "Roadmap"}}}, snaps, runs, issues), widgetReach, nil)
	if got := snaps.got[0]; len(got.InFlight) != 0 || got.Queued != 0 {
		t.Errorf("in flight %v queued %d, want the canceled ticket left out", got.InFlight, got.Queued)
	}
}

func TestStartIsRefusedWhenTheRepositoryWasNotReadThisPoll(t *testing.T) {
	projects := &fakePhaseProjects{listed: []PhaseProject{widget("P1")}}
	issues := &fakeProjectIssues{issues: []Issue{phaseIssue("FRG-1", "unstarted", "P1", 1, "")}}
	pollProjects(context.Background(), phaseDeps(projects, &fakeSnapshots{}, fakeRuns{}, issues), nil, nil)
	if len(issues.delegated) != 0 {
		t.Fatalf("delegated %v with no read of the repository", issues.delegated)
	}
	if want := []string{"octo/widget:repository-unchecked"}; !slices.Equal(projects.resolved, want) {
		t.Errorf("resolved %v, want %v", projects.resolved, want)
	}
}

func TestPhaseStageWordsEachKindOfReservation(t *testing.T) {
	for _, tt := range []struct {
		name  string
		stage string
		want  string
	}{
		{"a plan-stage reservation", StagePlan, "planning"},
		{"a build-stage reservation", StageBuild, "building"},
		{"a single-stage claim", "", "building"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := PhaseStage(tt.stage); got != tt.want {
				t.Errorf("PhaseStage(%q) = %q, want %q", tt.stage, got, tt.want)
			}
		})
	}
}
