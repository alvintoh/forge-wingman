package dispatcher

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	provenBody = "## Verification\n\n| Check | What it proves | Result |\n|---|---|---|\n" +
		"| `check` job | the check job reports every gate passing, over the branch's own code: not proof | ✅ |\n"
	blockerTitle = "feat(widget): FRG-1 add the widget"
	blockerPull  = "https://github.com/octo/widget/pull/7"
)

// boardServer is Linear as the move uses it: one ticket's state and order, the
// exact requests it was sent, and how it answers the mutation.
type boardServer struct {
	*httptest.Server
	state  string
	order  float64
	team   []map[string]any
	bodies []string
	// refuse answers the mutation with an error and leaves the ticket alone;
	// loseReply makes the move and answers with an error; readsFail answers every
	// state read after the first with an error; onMove runs before the mutation is
	// answered.
	refuse, loseReply, readsFail bool
	onMove                       func()
	// movedOrder is the order the ticket is given in place of the one asked for.
	movedOrder *float64
	reads      int
}

func newBoard(t *testing.T) *boardServer {
	t.Helper()
	b := &boardServer{state: "state-review", order: 12.5, team: teamStates()}
	b.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("reading the request: %v", err)
		}
		b.bodies = append(b.bodies, string(raw))
		var req struct {
			Query     string `json:"query"`
			Variables struct {
				State string  `json:"state"`
				Order float64 `json:"order"`
			} `json:"variables"`
		}
		if err := json.Unmarshal(raw, &req); err != nil {
			t.Errorf("decoding the request: %v", err)
		}
		var reply map[string]any
		switch req.Query {
		case ticketStateQuery:
			b.reads++
			if b.readsFail && b.reads > 1 {
				http.Error(w, "unavailable", http.StatusBadGateway)
				return
			}
			kind := ""
			for _, s := range b.team {
				if s["id"] == b.state {
					kind, _ = s["type"].(string)
				}
			}
			reply = ticketReply("uuid-FRG-1", b.state, "", kind, b.order, b.team...)
		case setTicketStateMutation:
			if b.onMove != nil {
				b.onMove()
			}
			if !b.refuse {
				b.state, b.order = req.Variables.State, req.Variables.Order
				if b.movedOrder != nil {
					b.order = *b.movedOrder
				}
			}
			if b.refuse || b.loseReply {
				http.Error(w, "unavailable", http.StatusBadGateway)
				return
			}
			reply = setStateReply(true, b.state, b.order)
		default:
			t.Errorf("unexpected query: %s", req.Query)
		}
		if err := json.NewEncoder(w).Encode(reply); err != nil {
			t.Errorf("encoding the reply: %v", err)
		}
	}))
	t.Cleanup(b.Close)
	return b
}

func (b *boardServer) linear() Linear {
	return Linear{Endpoint: b.URL + "/graphql", Tokens: fixedToken("linear-token"), Delegate: "agent-1", Client: b.Client()}
}

// moves is how many times the board was asked to move the ticket.
func (b *boardServer) moves() int {
	n := 0
	for _, body := range b.bodies {
		if strings.Contains(body, "issueUpdate") {
			n++
		}
	}
	return n
}

// fakeDoneMarks is the run rows' done marks as the store keeps them.
type fakeDoneMarks struct {
	begun, done         map[string]bool
	calls               []string
	beginErr, settleErr error
	notEnded            bool
	settleCtxErr        error
}

func (f *fakeDoneMarks) BeginDone(_ context.Context, id string, _ time.Time) (bool, error) {
	f.calls = append(f.calls, "begin "+id)
	if f.beginErr != nil || f.notEnded || f.begun[id] || f.done[id] {
		return false, f.beginErr
	}
	f.begun[id] = true
	return true, nil
}

func (f *fakeDoneMarks) ConfirmDone(ctx context.Context, id string, _ time.Time) error {
	f.calls = append(f.calls, "confirm "+id)
	f.settleCtxErr = ctx.Err()
	if f.settleErr == nil {
		f.done[id] = true
	}
	return f.settleErr
}

func (f *fakeDoneMarks) DropDone(ctx context.Context, id string) error {
	f.calls = append(f.calls, "drop "+id)
	f.settleCtxErr = ctx.Err()
	if f.settleErr == nil {
		delete(f.begun, id)
	}
	return f.settleErr
}

// markedRuns reads each run with the mark the fake store holds for it.
type markedRuns struct {
	runs  map[string]TicketRun
	marks *fakeDoneMarks
	err   error
	asked [][]string
}

func (m *markedRuns) TicketRuns(_ context.Context, tickets []string) (map[string]TicketRun, error) {
	m.asked = append(m.asked, tickets)
	out := map[string]TicketRun{}
	for id, run := range m.runs {
		run.MarkedDone = run.MarkedDone || m.marks.begun[id] || m.marks.done[id]
		out[id] = run
	}
	return out, m.err
}

// clearing is one poll over a merged blocker with nothing left to check and the
// ticket waiting on it; a test spoils one part of it.
type clearing struct {
	board    *boardServer
	projects []PhaseProject
	issues   []Issue
	open     fakeOpenPRs
	pulls    *countingPullRequests
	runs     *markedRuns
	marks    *fakeDoneMarks
	snaps    *fakeSnapshots
	config   Config
	logs     *bytes.Buffer
}

func newClearing(t *testing.T) *clearing {
	t.Helper()
	blocked := phaseIssue("FRG-2", "unstarted", "P1", 1, "")
	blocked.BlockedByOpen = []string{"FRG-1"}
	blocked.BlockerStates = map[string]string{"FRG-1": "started"}
	marks := &fakeDoneMarks{begun: map[string]bool{}, done: map[string]bool{}}
	return &clearing{
		board:    newBoard(t),
		projects: []PhaseProject{{Repository: "octo/widget", LinearProject: "Roadmap", ClearBlockers: true}},
		issues:   []Issue{phaseIssue("FRG-1", "started", "P1", 1, "agent-1"), blocked},
		pulls: &countingPullRequests{fakePullRequests: &fakePullRequests{closed: map[string][]ClosedPR{
			"octo/widget": {{Number: 7, Title: blockerTitle, Body: provenBody, URL: blockerPull, MergedAt: phaseNow}},
		}}},
		runs:   &markedRuns{runs: map[string]TicketRun{"FRG-1": {Ended: true, PullURL: blockerPull}}, marks: marks},
		marks:  marks,
		snaps:  &fakeSnapshots{},
		config: Config{Repos: []string{"octo/widget"}},
	}
}

func (c *clearing) merged() *ClosedPR { return &c.pulls.closed["octo/widget"][0] }

func (c *clearing) merge(prs ...ClosedPR) {
	for i, pr := range prs {
		if pr.Number == 0 {
			pr.Number = 20 + i
		}
		pr.MergedAt = phaseNow
		c.pulls.closed["octo/widget"] = append(c.pulls.closed["octo/widget"], pr)
	}
}

func (c *clearing) poll(t *testing.T, ctx context.Context) {
	t.Helper()
	d := pollDeps(fakeSource{}, &fakeQueue{}, &fakeWorkflow{})
	c.logs = captureLogs(&d)
	d.OpenPRs, d.PullRequests = c.open, c.pulls
	issues := make([]Issue, len(c.issues))
	copy(issues, c.issues)
	d.ProjectPhases = ProjectPhaseDeps{
		Projects: &fakePhaseProjects{listed: c.projects}, Snapshots: c.snaps, Runs: c.runs,
		Issues: &fakeProjectIssues{issues: issues}, Completer: c.board.linear(), DoneMarks: c.marks,
	}
	if _, err := Poll(ctx, d, c.config); err != nil && ctx.Err() == nil {
		t.Fatal(err)
	}
}

// wantBody is the exact request body the Linear client sends for a query.
func wantBody(t *testing.T, query, variables string) string {
	t.Helper()
	q, err := json.Marshal(query)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf(`{"query":%s,"variables":%s}`, q, variables)
}

func TestPollMarksAMergedBlockerDoneAndUnblocksWhatWaitsOnIt(t *testing.T) {
	for name, paused := range map[string]bool{"running project": false, "stopped project": true} {
		t.Run(name, func(t *testing.T) {
			c := newClearing(t)
			c.projects[0].Paused = paused
			c.poll(t, context.Background())

			want := []string{
				wantBody(t, ticketStateQuery, `{"id":"FRG-1"}`),
				wantBody(t, setTicketStateMutation, `{"id":"uuid-FRG-1","state":"state-done","order":12.5}`),
			}
			if !slices.Equal(c.board.bodies, want) {
				t.Fatalf("Linear received\n%s\nwant\n%s", strings.Join(c.board.bodies, "\n"), strings.Join(want, "\n"))
			}
			if want := []string{"begin FRG-1", "confirm FRG-1"}; !slices.Equal(c.marks.calls, want) {
				t.Errorf("done marks = %v, want %v", c.marks.calls, want)
			}
			got := c.snaps.got[0]
			if got.EligibleBlocked != 0 || !slices.Equal(got.Eligible, []string{"FRG-2"}) || !slices.Equal(got.Phases, []PhaseProgress{{"P1", 1, 2}}) {
				t.Errorf("snapshot = %+v, want FRG-2 unblocked and FRG-1 counted done", got)
			}
			if !strings.Contains(c.logs.String(), "msg=blockerMarkedDone ticket=FRG-1") {
				t.Errorf("logs = %s, want the move told", c.logs)
			}
		})
	}
}

// TestPollReadsTheClosedListingOnceForThePhases pins the cost of the step:
// one closed listing for the whole phase poll, and no Linear request.
func TestPollReadsTheClosedListingOnceForThePhases(t *testing.T) {
	c := newClearing(t)
	c.issues[0].Labels = append(c.issues[0].Labels, holdTicketLabel)
	d := pollDeps(fakeSource{}, &fakeQueue{}, &fakeWorkflow{})
	d.PullRequests = c.pulls
	closures := &fakeClosures{}
	d.ProjectPhases = ProjectPhaseDeps{
		Projects: &fakePhaseProjects{listed: c.projects}, Snapshots: c.snaps, Runs: c.runs, Closures: closures,
		Issues: &fakeProjectIssues{issues: c.issues}, Completer: c.board.linear(), DoneMarks: c.marks,
	}
	pollProjects(context.Background(), d, widgetReach, map[string][]ClosedPR{"octo/widget": nil})
	if want := []string{"octo/widget"}; !slices.Equal(c.pulls.listed, want) {
		t.Errorf("closed listings read = %v, want %v", c.pulls.listed, want)
	}
	if want := [][]string{{"FRG-1"}}; !reflect.DeepEqual(closures.tickets, want) {
		t.Errorf("tickets recorded closed = %v, want %v from the same listing", closures.tickets, want)
	}
	if len(c.board.bodies) != 0 || len(c.marks.calls) != 0 {
		t.Errorf("Linear received %v and marks %v, want nothing", c.board.bodies, c.marks.calls)
	}
}

// TestPollLeavesABlockerOpen spoils one fact at a time: Linear is asked nothing,
// no mark is written, and the log names the reason where the ticket got that far.
func TestPollLeavesABlockerOpen(t *testing.T) {
	const kept = "msg=mergedBlockerKeptOpen ticket=FRG-1 reason="
	other := PhaseProject{Repository: "octo/other", LinearProject: "Elsewhere", ClearBlockers: true}
	for name, tt := range map[string]struct {
		spoil func(*clearing)
		log   string
	}{
		"the setting is off": {func(c *clearing) { c.projects[0].ClearBlockers = false }, ""},
		"the setting is off for one of the project's repositories": {func(c *clearing) {
			c.projects = append(c.projects, PhaseProject{Repository: "octo/other", LinearProject: "roadmap"})
			c.config.Repos = append(c.config.Repos, "octo/other")
		}, ""},
		"the setting is on only for the blocked ticket's project": {func(c *clearing) {
			c.projects[0].ClearBlockers = false
			c.projects = append(c.projects, other)
			c.config.Repos = append(c.config.Repos, "octo/other")
			c.issues[1].Project = "Elsewhere"
		}, ""},
		"already completed":              {func(c *clearing) { c.issues[0].StateType = "completed" }, ""},
		"canceled":                       {func(c *clearing) { c.issues[0].StateType = "canceled" }, ""},
		"a duplicate":                    {func(c *clearing) { c.issues[0].StateType = "duplicate" }, ""},
		"state unknown":                  {func(c *clearing) { c.issues[0].StateType = "" }, ""},
		"blocks nothing":                 {func(c *clearing) { c.issues[1].BlockedByOpen = nil }, ""},
		"blocks only a finished ticket":  {func(c *clearing) { c.issues[1].StateType = "completed" }, ""},
		"blocks only an unlisted ticket": {func(c *clearing) { c.issues = c.issues[:1]; c.issues[0].Blocks = []string{"FRG-2"} }, ""},
		"no pull request merged":         {func(c *clearing) { c.merged().MergedAt = time.Time{} }, ""},
		"only a longer id is named":      {func(c *clearing) { c.merged().Title = "feat: FRG-10 other work" }, ""},
		"held":                           {func(c *clearing) { c.issues[0].Labels = append(c.issues[0].Labels, "Wingman:Hold") }, kept + keptHeld},
		"another open pull request": {func(c *clearing) {
			c.open.pulls = map[string][]ClosedPR{"octo/widget": {{Number: 9, Title: "fix: FRG-1 more"}}}
		}, kept + keptOpenPull},
		"the open listing failed":         {func(c *clearing) { c.open.err = errors.New("github down") }, kept + keptPullsUnread},
		"the closed listing is truncated": {func(c *clearing) { c.pulls.closedErr, c.pulls.keepOnErr = ErrClosedTruncated, true }, kept + keptPullsUnread},
		"another repository's closed listing failed": {func(c *clearing) {
			c.projects = append(c.projects, other)
			c.config.Repos = append(c.config.Repos, "octo/other")
			c.pulls.closedErr, c.pulls.failClosed = errors.New("github down"), "octo/other"
		}, kept + keptPullsUnread},
		"an open pull request in another repository": {func(c *clearing) {
			c.projects = append(c.projects, other)
			c.config.Repos = append(c.config.Repos, "octo/other")
			c.open.pulls = map[string][]ClosedPR{"octo/other": {{Number: 3, Title: "feat: FRG-1 the other half"}}}
		}, kept + keptOpenPull},
		"no Verification table": {func(c *clearing) { c.merged().Body = "All good." }, kept + leftNoTable},
		"a second merged pull request has something left": {func(c *clearing) {
			c.merge(ClosedPR{Title: "fix: FRG-1 follow up", Body: provenBody + "\n- [ ] read it back live\n"})
		}, kept + leftUntickedBox},
		"reverted by GitHub's button": {func(c *clearing) {
			c.merge(ClosedPR{Title: "Undo the widget", Body: "Reverts octo/widget#7"})
		}, ""},
		"reverted by hand": {func(c *clearing) {
			c.merge(ClosedPR{Title: `Revert "` + blockerTitle + `"`, Body: provenBody})
		}, kept + keptRunNotMerged},
		"no run row":        {func(c *clearing) { delete(c.runs.runs, "FRG-1") }, kept + keptNoRun},
		"the run is queued": {func(c *clearing) { c.runs.runs["FRG-1"] = TicketRun{Ended: true, Queued: true, PullURL: blockerPull} }, kept + keptRunUnfinished},
		"the run is in flight": {func(c *clearing) {
			c.runs.runs["FRG-1"] = TicketRun{Ended: true, Stage: PhaseStageBuilding, PullURL: blockerPull}
		}, kept + keptRunUnfinished},
		"the run waits for a decision": {func(c *clearing) { c.runs.runs["FRG-1"] = TicketRun{PullURL: blockerPull} }, kept + keptRunUnfinished},
		"the run opened no pull request": {func(c *clearing) {
			c.runs.runs["FRG-1"] = TicketRun{Ended: true}
			c.merged().URL = ""
		}, kept + keptRunNotMerged},
		"only another pull request merged": {func(c *clearing) { c.merged().URL = "https://github.com/octo/widget/pull/70" }, kept + keptRunNotMerged},
		"the run rows cannot be read":      {func(c *clearing) { c.runs.err = errFirestore }, "msg=blockerRunsUnread"},
		"moved once before, then reopened": {func(c *clearing) { c.marks.done["FRG-1"] = true }, ""},
		"a move begun and never settled":   {func(c *clearing) { c.marks.begun["FRG-1"] = true }, ""},
	} {
		t.Run(name, func(t *testing.T) {
			c := newClearing(t)
			tt.spoil(c)
			c.poll(t, context.Background())
			if len(c.board.bodies) != 0 || len(c.marks.calls) != 0 {
				t.Errorf("Linear received %v and marks %v, want nothing", c.board.bodies, c.marks.calls)
			}
			logs := c.logs.String()
			if tt.log != "" && !strings.Contains(logs, tt.log) {
				t.Errorf("logs = %s, want %q", logs, tt.log)
			}
			if tt.log == "" && strings.Contains(logs, "mergedBlockerKeptOpen") {
				t.Errorf("logs = %s, want no reason told", logs)
			}
			if len(c.snaps.got) != len(c.projects) {
				t.Errorf("recorded %d snapshots, want one per project", len(c.snaps.got))
			}
		})
	}
}

func TestPollClearsABlockerOfATicketInAnotherListedProject(t *testing.T) {
	c := newClearing(t)
	c.projects = append(c.projects, PhaseProject{Repository: "octo/other", LinearProject: "Elsewhere"})
	c.config.Repos = []string{"Octo/Widget", "octo/other"}
	c.issues[1].Project = "Elsewhere"
	c.poll(t, context.Background())
	if c.board.state != "state-done" {
		t.Errorf("the blocker is in %s, want it done: its own project's setting is on", c.board.state)
	}
}

func TestPollChoosesTheTeamsCompletedState(t *testing.T) {
	review := stateNode("state-review", "In Review", "started")
	for name, tt := range map[string]struct {
		team []map[string]any
		want string
	}{
		"the one named Done": {[]map[string]any{review, stateNode("state-shipped", "Shipped", "completed"), stateNode("state-done", "Done", "completed")}, "state-done"},
		"else the first":     {[]map[string]any{review, stateNode("state-shipped", "Shipped", "completed"), stateNode("state-live", "Live", "completed")}, "state-shipped"},
		"none, so no move":   {[]map[string]any{review, stateNode("state-done", "Done", "started")}, "state-review"},
	} {
		t.Run(name, func(t *testing.T) {
			c := newClearing(t)
			c.board.team = tt.team
			c.poll(t, context.Background())
			if c.board.state != tt.want {
				t.Errorf("the blocker is in %s, want %s", c.board.state, tt.want)
			}
			if tt.want == "state-review" && (len(c.marks.calls) != 0 || !strings.Contains(c.logs.String(), "blockerNotMarkedDone")) {
				t.Errorf("marks %v logs %s, want no mark and the failure told", c.marks.calls, c.logs)
			}
		})
	}
}

func TestPollLeavesATicketLinearAlreadyClosed(t *testing.T) {
	for _, state := range []string{"state-done", "state-canceled"} {
		c := newClearing(t)
		c.board.state = state
		c.poll(t, context.Background())
		if c.board.moves() != 0 || len(c.marks.calls) != 0 {
			t.Errorf("%s: moved %d times with marks %v, want the ticket left alone", state, c.board.moves(), c.marks.calls)
		}
	}
}

func TestPollRetriesAMoveLinearRefused(t *testing.T) {
	c := newClearing(t)
	c.board.refuse = true
	c.poll(t, context.Background())
	if want := []string{"begin FRG-1", "drop FRG-1"}; !slices.Equal(c.marks.calls, want) {
		t.Fatalf("done marks = %v, want %v", c.marks.calls, want)
	}
	logs := c.logs.String()
	if !strings.Contains(logs, "msg=blockerMoveFailed ticket=FRG-1 moved=false") || strings.Contains(logs, "add the widget") {
		t.Errorf("logs = %s, want the failure without the ticket's text", logs)
	}
	if got := c.snaps.got[0]; got.EligibleBlocked != 1 || !slices.Equal(got.Phases, []PhaseProgress{{"P1", 0, 2}}) {
		t.Errorf("snapshot = %+v, want FRG-2 still blocked and FRG-1 still open", got)
	}

	c.board.refuse = false
	c.poll(t, context.Background())
	if c.board.state != "state-done" || !c.marks.done["FRG-1"] {
		t.Errorf("the next poll left the blocker in %s, marked %v, want it done", c.board.state, c.marks.done)
	}
}

func TestPollCountsAMoveWhoseReplyWasLost(t *testing.T) {
	c := newClearing(t)
	c.board.loseReply = true
	c.poll(t, context.Background())
	if !c.marks.done["FRG-1"] || c.snaps.got[0].EligibleBlocked != 0 {
		t.Errorf("marks %v snapshot %+v, want the move confirmed from the read back", c.marks.calls, c.snaps.got[0])
	}
	if strings.Contains(c.logs.String(), "blockerMoveFailed") {
		t.Errorf("logs = %s, want no failure told", c.logs)
	}
}

func TestPollTellsAMoveThatLostTheTicketsPlace(t *testing.T) {
	c := newClearing(t)
	elsewhere := 99.0
	c.board.movedOrder = &elsewhere
	c.poll(t, context.Background())
	if !c.marks.done["FRG-1"] || !strings.Contains(c.logs.String(), "msg=blockerMoveFailed ticket=FRG-1 moved=true") {
		t.Errorf("marks %v logs %s, want the move recorded and its order told", c.marks.calls, c.logs)
	}
}

// TestPollNeverMovesAReopenedTicketAgain reopens the ticket after each way a move
// can end without a clean record.
func TestPollNeverMovesAReopenedTicketAgain(t *testing.T) {
	for name, spoil := range map[string]func(*clearing){
		"recorded":                        func(*clearing) {},
		"the record failed":               func(c *clearing) { c.marks.settleErr = errFirestore },
		"the move could not be read back": func(c *clearing) { c.board.loseReply, c.board.readsFail = true, true },
	} {
		t.Run(name, func(t *testing.T) {
			c := newClearing(t)
			spoil(c)
			c.poll(t, context.Background())
			if c.board.state != "state-done" {
				t.Fatalf("the blocker is in %s, want it done by the first poll", c.board.state)
			}
			if name == "the record failed" && !strings.Contains(c.logs.String(), "msg=doneMarkNotSettled ticket=FRG-1 moved=true") {
				t.Errorf("logs = %s, want the failed record told", c.logs)
			}
			c.board.state, c.board.loseReply, c.board.readsFail, c.marks.settleErr = "state-review", false, false, nil
			c.poll(t, context.Background())
			if c.board.state != "state-review" || c.board.moves() != 1 {
				t.Errorf("the reopened blocker is in %s after %d moves, want it left open", c.board.state, c.board.moves())
			}
		})
	}
}

func TestPollMovesNothingItCannotRecordFirst(t *testing.T) {
	for name, tt := range map[string]struct {
		spoil func(*clearing)
		log   string
	}{
		"the store fails":                     {func(c *clearing) { c.marks.beginErr = errFirestore }, "blockerNotMarkedDone"},
		"the run started or was marked since": {func(c *clearing) { c.marks.notEnded = true }, ""},
	} {
		t.Run(name, func(t *testing.T) {
			c := newClearing(t)
			tt.spoil(c)
			c.poll(t, context.Background())
			if c.board.moves() != 0 {
				t.Errorf("the blocker was moved %d times, want none", c.board.moves())
			}
			if !strings.Contains(c.logs.String(), tt.log) {
				t.Errorf("logs = %s, want %q", c.logs, tt.log)
			}
		})
	}
}

func TestPollCutShortSettlesTheMoveInHandAndStartsNoOther(t *testing.T) {
	c := newClearing(t)
	c.issues = append(c.issues, phaseIssue("FRG-3", "started", "P1", 1, "agent-1"))
	c.issues[1].BlockedByOpen = append(c.issues[1].BlockedByOpen, "FRG-3")
	c.runs.runs["FRG-3"] = TicketRun{Ended: true, PullURL: "https://github.com/octo/widget/pull/8"}
	c.merge(ClosedPR{Number: 8, Title: "feat: FRG-3 the other blocker", Body: provenBody, URL: "https://github.com/octo/widget/pull/8"})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c.board.onMove = cancel
	c.poll(t, ctx)
	if want := []string{"begin FRG-1", "confirm FRG-1"}; !slices.Equal(c.marks.calls, want) || c.marks.settleCtxErr != nil {
		t.Errorf("done marks = %v settled under %v, want %v on a live context", c.marks.calls, c.marks.settleCtxErr, want)
	}
	if c.board.moves() != 1 || !strings.Contains(c.logs.String(), "blockersNotAllCleared") {
		t.Errorf("%d moves, logs %s, want the second blocker left for the next poll", c.board.moves(), c.logs)
	}
}

func TestPollBoundsTheWholeStep(t *testing.T) {
	c := newClearing(t)
	deadline := &deadlineCompleter{}
	d := phaseDeps(&fakePhaseProjects{listed: c.projects}, c.snaps, nil, &fakeProjectIssues{issues: c.issues})
	d.PullRequests = c.pulls
	d.ProjectPhases.Runs, d.ProjectPhases.Completer, d.ProjectPhases.DoneMarks = c.runs, deadline, c.marks
	pollProjects(context.Background(), d, widgetReach, map[string][]ClosedPR{"octo/widget": nil})
	if left := time.Until(deadline.at); deadline.at.IsZero() || left > clearBlockersTimeout {
		t.Errorf("the step's deadline is %v away, want one within %v", left, clearBlockersTimeout)
	}
}

// deadlineCompleter keeps the deadline it was asked under and moves nothing.
type deadlineCompleter struct{ at time.Time }

func (d *deadlineCompleter) CompletionMove(ctx context.Context, _ string) (TicketMove, bool, error) {
	d.at, _ = ctx.Deadline()
	return TicketMove{}, false, nil
}

func (d *deadlineCompleter) MoveTicket(context.Context, string, TicketMove) (bool, error) {
	return false, errors.New("not expected")
}
