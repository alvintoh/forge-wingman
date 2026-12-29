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
	"sync"
	"testing"
	"time"
)

const (
	provenBody = "## Verification\n\n| Check | What it proves | Result |\n|---|---|---|\n" +
		"| `check` job | the check job reports every gate passing, over the branch's own code: not proof | ✅ |\n"
	mergedTitle = "feat(widget): FRG-1 add the widget"
	mergedPull  = "https://github.com/octo/widget/pull/7"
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
	// drop leaves the ticket alone and answers the mutation only once the client
	// has given up on it.
	drop bool
	// sever leaves the ticket alone and breaks the mutation's connection.
	sever bool
	// updated is when the ticket last changed.
	updated time.Time
	onMove  func()
	// movedOrder is the order the ticket is given in place of the one asked for.
	movedOrder *float64
	reads      int
	// busy is held for a whole request, which a poll cut short does not wait for.
	busy sync.Mutex
}

func newBoard(t *testing.T) *boardServer {
	t.Helper()
	b := &boardServer{state: "state-review", order: 12.5, team: teamStates(), updated: phaseNow.Add(-time.Hour)}
	b.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b.busy.Lock()
		defer b.busy.Unlock()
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
			if strings.Contains(req.Query, "updatedAt") {
				reply["data"].(map[string]any)["issue"].(map[string]any)["updatedAt"] = b.updated.Format("2006-01-02T15:04:05.000Z")
			}
		case setTicketStateMutation:
			if b.onMove != nil {
				b.onMove()
			}
			if b.sever {
				panic(http.ErrAbortHandler)
			}
			if b.drop {
				<-r.Context().Done()
				return
			}
			if !b.refuse {
				b.touch()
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

// touch is any change to the ticket, which moves its last-changed time.
func (b *boardServer) touch() { b.updated = b.updated.Add(time.Minute) }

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
	// begun holds the ticket's last change each move was begun from.
	begun               map[string]time.Time
	done                map[string]bool
	calls               []string
	beginErr, settleErr error
	notEnded            bool
	settleCtxErr        error
}

func (f *fakeDoneMarks) BeginDone(_ context.Context, id string, from, _ time.Time) (bool, error) {
	f.calls = append(f.calls, "begin "+id)
	was, begun := f.begun[id]
	if f.beginErr != nil || f.notEnded || f.done[id] || begun && !was.Equal(from) {
		return false, f.beginErr
	}
	f.begun[id] = from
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

// markedRuns reads each run with the marks the fake store holds for it.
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
		run.MarkedDone = m.marks.done[id]
		run.DoneFrom, run.DoneBegun = m.marks.begun[id]
		run.DoneBegun = run.DoneBegun && !run.MarkedDone
		out[id] = run
	}
	return out, m.err
}

// clearing is one poll over a merged ticket with nothing left to check and the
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
	marks := &fakeDoneMarks{begun: map[string]time.Time{}, done: map[string]bool{}}
	return &clearing{
		board:    newBoard(t),
		projects: []PhaseProject{{Repository: "octo/widget", LinearProject: "Roadmap", ClearBlockers: true}},
		issues:   []Issue{phaseIssue("FRG-1", "started", "P1", 1, "agent-1"), blocked},
		pulls: &countingPullRequests{fakePullRequests: &fakePullRequests{closed: map[string][]ClosedPR{
			"octo/widget": {{Number: 7, Title: mergedTitle, Body: provenBody, URL: mergedPull, MergedAt: phaseNow}},
		}}},
		runs:   &markedRuns{runs: map[string]TicketRun{"FRG-1": {Ended: true, PullURL: mergedPull, UpdatedAt: phaseNow.Add(-29 * 24 * time.Hour)}}, marks: marks},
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
	d.Now = func() time.Time { return phaseNow }
	issues := make([]Issue, len(c.issues))
	copy(issues, c.issues)
	issues[0].UpdatedAt = c.board.updated
	d.ProjectPhases = ProjectPhaseDeps{
		Projects: &fakePhaseProjects{listed: c.projects}, Snapshots: c.snaps, Runs: c.runs,
		Issues: &fakeProjectIssues{issues: issues}, Completer: c.board.linear(), DoneMarks: c.marks,
	}
	_, err := Poll(ctx, d, c.config)
	c.board.busy.Lock()
	defer c.board.busy.Unlock()
	if err != nil && ctx.Err() == nil {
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

func TestPollMarksAMergedTicketDoneAndUnblocksWhatWaitsOnIt(t *testing.T) {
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
			if !strings.Contains(c.logs.String(), "msg=mergedTicketMarkedDone ticket=FRG-1") {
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

// TestPollMarksAMergedTicketThatBlocksNothingDone moves a merged ticket to Done
// even when no open ticket waits on it.
func TestPollMarksAMergedTicketThatBlocksNothingDone(t *testing.T) {
	for name, spoil := range map[string]func(*clearing){
		"blocks nothing":                func(c *clearing) { c.issues[1].BlockedByOpen = nil },
		"blocks only a finished ticket": func(c *clearing) { c.issues[1].StateType = "completed" },
		"blocks only an unlisted ticket": func(c *clearing) {
			c.issues = c.issues[:1]
			c.issues[0].Blocks = []string{"FRG-2"}
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newClearing(t)
			spoil(c)
			c.poll(t, context.Background())
			if c.board.state != "state-done" || !c.marks.done["FRG-1"] {
				t.Errorf("the ticket is in %s, marked %v, want it done; logs %s", c.board.state, c.marks.done, c.logs)
			}
			if !strings.Contains(c.logs.String(), "msg=mergedTicketMarkedDone ticket=FRG-1") {
				t.Errorf("logs = %s, want the move told", c.logs)
			}
		})
	}
}

// TestPollLeavesAMergedTicketOpen spoils one fact at a time: Linear is asked nothing,
// no mark is written, and the log names the reason where the ticket got that far.
func TestPollLeavesAMergedTicketOpen(t *testing.T) {
	const kept = "msg=mergedTicketKeptOpen ticket=FRG-1 reason="
	other := PhaseProject{Repository: "octo/other", LinearProject: "Elsewhere", ClearBlockers: true}
	for name, tt := range map[string]struct {
		spoil func(*clearing)
		log   string
	}{
		"the setting is off": {func(c *clearing) { c.projects[0].ClearBlockers = false }, ""},
		"the setting is off with nothing waiting on it": {func(c *clearing) {
			c.projects[0].ClearBlockers = false
			c.issues[1].BlockedByOpen = nil
		}, ""},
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
		"already completed":         {func(c *clearing) { c.issues[0].StateType = "completed" }, ""},
		"canceled":                  {func(c *clearing) { c.issues[0].StateType = "canceled" }, ""},
		"a duplicate":               {func(c *clearing) { c.issues[0].StateType = "duplicate" }, ""},
		"state unknown":             {func(c *clearing) { c.issues[0].StateType = "" }, ""},
		"no pull request merged":    {func(c *clearing) { c.merged().MergedAt = time.Time{} }, ""},
		"only a longer id is named": {func(c *clearing) { c.merged().Title = "feat: FRG-10 other work" }, ""},
		"held":                      {func(c *clearing) { c.issues[0].Labels = append(c.issues[0].Labels, "Wingman:Hold") }, kept + keptHeld},
		"held with nothing waiting on it": {func(c *clearing) {
			c.issues[0].Labels = append(c.issues[0].Labels, "Wingman:Hold")
			c.issues[1].BlockedByOpen = nil
		}, kept + keptHeld},
		"another open pull request": {func(c *clearing) {
			c.open.pulls = map[string][]ClosedPR{"octo/widget": {{Number: 9, Title: "fix: FRG-1 more"}}}
		}, kept + keptOpenPull},
		"another open pull request with nothing waiting on it": {func(c *clearing) {
			c.open.pulls = map[string][]ClosedPR{"octo/widget": {{Number: 9, Title: "fix: FRG-1 more"}}}
			c.issues[1].BlockedByOpen = nil
		}, kept + keptOpenPull},
		"the open listing failed":                           {func(c *clearing) { c.open.err = errors.New("github down") }, kept + keptPullsUnread},
		"the closed listing is truncated, its times unread": {func(c *clearing) { c.pulls.closedErr, c.pulls.keepOnErr = ErrClosedTruncated, true }, kept + keptPullsUnread},
		"an open pull request in another repository": {func(c *clearing) {
			c.projects = append(c.projects, other)
			c.config.Repos = append(c.config.Repos, "octo/other")
			c.open.pulls = map[string][]ClosedPR{"octo/other": {{Number: 3, Title: "feat: FRG-1 the other half"}}}
		}, kept + keptOpenPull},
		"no Verification table": {func(c *clearing) { c.merged().Body = "All good." }, kept + leftNoTable},
		"no Verification table with nothing waiting on it": {func(c *clearing) {
			c.merged().Body = "All good."
			c.issues[1].BlockedByOpen = nil
		}, kept + leftNoTable},
		"a second merged pull request has something left": {func(c *clearing) {
			c.merge(ClosedPR{Title: "fix: FRG-1 follow up", Body: provenBody + "\n- [ ] read it back live\n"})
		}, kept + leftUntickedBox},
		"an unticked row with nothing waiting on it": {func(c *clearing) {
			c.merged().Body = tableHead + "| AC1 | the page lists it | [ ] |\n"
			c.issues[1].BlockedByOpen = nil
		}, kept + leftUnprovenRow},
		"a pending row with nothing waiting on it": {func(c *clearing) {
			c.merged().Body = provenBody + "| AC2 | the page lists it | ⏳ after merge |\n"
			c.issues[1].BlockedByOpen = nil
		}, kept + leftUnprovenRow},
		"reverted by GitHub's button": {func(c *clearing) {
			c.merge(ClosedPR{Title: "Undo the widget", Body: "Reverts octo/widget#7"})
		}, kept + keptReverted},
		"reverted with nothing waiting on it": {func(c *clearing) {
			c.merge(ClosedPR{Title: "Undo the widget", Body: "Reverts octo/widget#7"})
			c.issues[1].BlockedByOpen = nil
		}, kept + keptReverted},
		"a merged revert names the ticket": {func(c *clearing) {
			c.merge(ClosedPR{Title: `Revert "` + mergedTitle + `"`, Body: provenBody})
		}, kept + keptReverted},
		"the closed listing holds a pull request twice": {func(c *clearing) { c.merge(ClosedPR{Number: 7, Title: "docs: a page"}) }, kept + keptPullsUnread},
		"no run row":        {func(c *clearing) { delete(c.runs.runs, "FRG-1") }, kept + keptNoRun},
		"the run is queued": {func(c *clearing) { c.runs.runs["FRG-1"] = TicketRun{Ended: true, Queued: true, PullURL: mergedPull} }, kept + keptRunUnfinished},
		"the run is in flight": {func(c *clearing) {
			c.runs.runs["FRG-1"] = TicketRun{Ended: true, Stage: PhaseStageBuilding, PullURL: mergedPull}
		}, kept + keptRunUnfinished},
		"the run last changed 30 days ago": {func(c *clearing) {
			c.runs.runs["FRG-1"] = TicketRun{Ended: true, PullURL: mergedPull, UpdatedAt: phaseNow.Add(-30 * 24 * time.Hour)}
		}, kept + keptRunOld},
		"the run's last change is unknown": {func(c *clearing) { c.runs.runs["FRG-1"] = TicketRun{Ended: true, PullURL: mergedPull} }, kept + keptRunOld},
		"the run waits for a decision":     {func(c *clearing) { c.runs.runs["FRG-1"] = TicketRun{PullURL: mergedPull} }, kept + keptRunUnfinished},
		"the run opened no pull request": {func(c *clearing) {
			c.runs.runs["FRG-1"] = TicketRun{Ended: true, UpdatedAt: phaseNow}
			c.merged().URL = ""
		}, kept + keptRunNotMerged},
		"only another pull request merged": {func(c *clearing) { c.merged().URL = "https://github.com/octo/widget/pull/70" }, kept + keptRunNotMerged},
		"the run rows cannot be read":      {func(c *clearing) { c.runs.err = errFirestore }, "msg=mergedTicketRunsUnread"},
		"moved once before, then reopened": {func(c *clearing) { c.marks.done["FRG-1"] = true }, ""},
		"moved once before, then reopened with nothing waiting on it": {func(c *clearing) {
			c.marks.done["FRG-1"] = true
			c.issues[1].BlockedByOpen = nil
		}, ""},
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
			if tt.log == "" && strings.Contains(logs, "mergedTicketKeptOpen") {
				t.Errorf("logs = %s, want no reason told", logs)
			}
			if len(c.snaps.got) != len(c.projects) {
				t.Errorf("recorded %d snapshots, want one per project", len(c.snaps.got))
			}
		})
	}
}

// TestPollReadsHandMadeReverts merges one more pull request, or two, beside the
// ticket's own and reads whether that takes the ticket's back.
func TestPollReadsHandMadeReverts(t *testing.T) {
	const sha = "abcdef0123456789abcdef0123456789abcdef01"
	undo := func(body string) []ClosedPR { return []ClosedPR{{Title: "chore: undo the widget", Body: body}} }
	for name, tt := range map[string]struct {
		prs  []ClosedPR
		done bool
	}{
		"the line, not the first":          {undo("Reverts octo/widget#5\nReverts octo/widget#7\n"), false},
		"two on one line":                  {undo("Reverts #5 and #7."), false},
		"a bare number":                    {undo("Breaks the build.\n\nReverts #7"), false},
		"any letter case and a full stop":  {undo("reverts Octo/Widget#7."), false},
		"behind a colon":                   {undo("Reverts: #7"), false},
		"in a list":                        {undo("- [x] built\n  - Reverts #7, the widget"), false},
		"quoted and emphasised":            {undo("> **Reverts #7**"), false},
		"CRLF line endings":                {undo("Reverts #7\r\nbecause"), false},
		"by its commit":                    {undo("This reverts commit " + sha + "."), false},
		"by a short commit in capitals":    {undo("this reverts commit " + strings.ToUpper(sha[:7])), false},
		"by title":                         {[]ClosedPR{{Title: `chore: Revert "` + mergedTitle + `"`, Body: provenBody}}, false},
		"by title, behind another ticket":  {[]ClosedPR{{Title: `FRG-9: revert "` + mergedTitle + `" for now`, Body: provenBody}}, false},
		"by a title carrying the number":   {[]ClosedPR{{Title: `Revert "feat: the widget (#7)"`}}, false},
		"by a title in curly quotes":       {[]ClosedPR{{Title: "revert: \u201cfeat: the widget (#7)\u201d"}}, false},
		"the ticket before the verb":       {[]ClosedPR{{Title: "fix(widget): FRG-1 revert the widget", Body: provenBody}}, false},
		"the ticket first of all":          {[]ClosedPR{{Title: "FRG-1: revert the widget", Body: provenBody}}, false},
		"backed out":                       {[]ClosedPR{{Title: "fix(widget): FRG-1 back out the widget", Body: provenBody}}, false},
		"rolled back":                      {[]ClosedPR{{Title: "fix(widget): roll back FRG-1", Body: provenBody}}, false},
		"a number in the title":            {[]ClosedPR{{Title: "chore: revert PR #7"}}, false},
		"the title alone says revert":      {[]ClosedPR{{Title: "chore: revert the widget", Body: strings.Repeat("Why. ", 100) + "It came with #7."}}, false},
		"the ticket named in the body":     {undo("Reverts the FRG-1 work."), false},
		"this reverts a number":            {undo("This reverts #7."), false},
		"by its address":                   {undo("Reverts https://github.com/octo/widget/pull/7"), false},
		"by its commit in backticks":       {undo("This reverts commit\n`" + sha + "`"), false},
		"the second of two commits":        {undo("This reverts commits " + strings.Repeat("1", 40) + " and " + sha), false},
		"another repository's address":     {undo("Reverts https://github.com/octo/other/pull/7"), true},
		"a number without a word for it":   {undo("Follows #7 for FRG-1."), true},
		"a number far from the word":       {undo("Reverts the colour." + strings.Repeat(" Why.", 50) + " Follows #7."), true},
		"the ticket's own words":           {nil, true},
		"another ticket's pull request":    {append(undo("Reverts #5"), ClosedPR{Number: 5, Title: "docs: FRG-9 a page"}), true},
		"another number":                   {undo("Reverts #77"), true},
		"another commit":                   {undo("This reverts commit 1123456."), true},
		"a commit of six digits":           {undo("This reverts commit " + sha[:6]), true},
		"a mention mid-sentence":           {undo("Unlike the job that reverts #7, this keeps it."), false},
		"another title":                    {[]ClosedPR{{Title: `Revert "feat: another widget"`}}, true},
		"the same number elsewhere, named": {undo("Reverts octo/other#7"), true},
		"a title about reverting":          {[]ClosedPR{{Title: "feat(dispatcher): FRG-1 revert an auto-merge that turns main red", Body: provenBody}}, false},
		"a conventional revert title":      {[]ClosedPR{{Title: "fix(widget)!: revert FRG-1", Body: provenBody}}, false},
		"a plain revert title":             {[]ClosedPR{{Title: "Revert the FRG-1 widget", Body: provenBody}}, false},
		"a word that opens like revert":    {[]ClosedPR{{Title: "fix: revertible FRG-1 settings", Body: provenBody}}, true},
	} {
		t.Run(name, func(t *testing.T) {
			c := newClearing(t)
			c.merged().MergeCommit = sha
			if tt.prs == nil {
				c.merged().Title, c.merged().Body = "revert: FRG-1 the old widget", provenBody+"\nReverts #7 and FRG-1.\n"
			}
			c.merge(tt.prs...)
			c.poll(t, context.Background())
			if got := c.board.state == "state-done"; got != tt.done || !tt.done && len(c.board.bodies) != 0 {
				t.Errorf("moved = %v after %d requests, want %v; logs %s", got, len(c.board.bodies), tt.done, c.logs)
			}
			if told := strings.Contains(c.logs.String(), "msg=mergedTicketKeptOpen ticket=FRG-1 reason="+keptReverted); told == tt.done {
				t.Errorf("logs = %s, want the revert told only when it holds the ticket", c.logs)
			}
		})
	}
}

func TestPollSkipsARevertThatNeverMerged(t *testing.T) {
	c := newClearing(t)
	c.pulls.closed["octo/widget"] = append(c.pulls.closed["octo/widget"], ClosedPR{Number: 20, Title: `Revert "` + mergedTitle + `"`, Body: "Reverts octo/widget#7"})
	c.poll(t, context.Background())
	if c.board.state != "state-done" {
		t.Errorf("the ticket is in %s, want it done; logs %s", c.board.state, c.logs)
	}
}

// otherRepo lists a second repository, under linearProject.
func (c *clearing) otherRepo(linearProject string) {
	c.projects = append(c.projects, PhaseProject{Repository: "octo/other", LinearProject: linearProject, ClearBlockers: true})
	c.config.Repos = append(c.config.Repos, "octo/other")
}

func TestPollReadsARevertedNumberInItsOwnRepository(t *testing.T) {
	for body, want := range map[string]string{"Reverts #7": "state-done", "Reverts octo/widget#7": "state-review"} {
		c := newClearing(t)
		c.otherRepo("Roadmap")
		c.pulls.closed["octo/other"] = []ClosedPR{{Number: 8, Title: "chore: undo", Body: body, MergedAt: phaseNow}}
		c.poll(t, context.Background())
		if c.board.state != want {
			t.Errorf("%q in another repository left the ticket in %s, want %s; logs %s", body, c.board.state, want, c.logs)
		}
	}
}

// TestAnUnreadRepositoryHoldsOnlyItsOwnProjectsTickets fails one listing of a
// second repository, listed under the ticket's Linear project or another one.
func TestAnUnreadRepositoryHoldsOnlyItsOwnProjectsTickets(t *testing.T) {
	for name, tt := range map[string]struct {
		project string
		spoil   func(*clearing)
		want    string
	}{
		"closed, its own project": {"roadmap", func(c *clearing) { c.pulls.closedErr, c.pulls.failClosed = errors.New("github down"), "octo/other" }, "state-review"},
		"closed, another project": {"Elsewhere", func(c *clearing) { c.pulls.closedErr, c.pulls.failClosed = errors.New("github down"), "octo/other" }, "state-done"},
		"open, its own project":   {"roadmap", func(c *clearing) { c.config.Repos = c.config.Repos[:1] }, "state-review"},
		"open, another project":   {"Elsewhere", func(c *clearing) { c.config.Repos = c.config.Repos[:1] }, "state-done"},
		"closed, another project, an open pull request there": {"Elsewhere", func(c *clearing) {
			c.pulls.closedErr, c.pulls.failClosed = errors.New("github down"), "octo/other"
			c.open.pulls = map[string][]ClosedPR{"octo/other": {{Number: 3, Title: "feat: FRG-1 the other half"}}}
		}, "state-review"},
	} {
		t.Run(name, func(t *testing.T) {
			c := newClearing(t)
			c.otherRepo(tt.project)
			tt.spoil(c)
			c.poll(t, context.Background())
			if c.board.state != tt.want {
				t.Errorf("the ticket is in %s, want %s; logs %s", c.board.state, tt.want, c.logs)
			}
		})
	}
}

func TestPollMatchesTheRunsPullRequestInAnyLetterCase(t *testing.T) {
	c := newClearing(t)
	c.merged().URL = "https://github.com/Octo/Widget/pull/7"
	c.poll(t, context.Background())
	if c.board.state != "state-done" {
		t.Errorf("the ticket is in %s, want it done; logs %s", c.board.state, c.logs)
	}
}

func TestPollMarksATicketOfAnotherListedProjectDone(t *testing.T) {
	c := newClearing(t)
	c.projects = append(c.projects, PhaseProject{Repository: "octo/other", LinearProject: "Elsewhere"})
	c.config.Repos = []string{"Octo/Widget", "octo/other"}
	c.issues[1].Project = "Elsewhere"
	c.poll(t, context.Background())
	if c.board.state != "state-done" {
		t.Errorf("the ticket is in %s, want it done: its own project's setting is on", c.board.state)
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
				t.Errorf("the ticket is in %s, want %s", c.board.state, tt.want)
			}
			if tt.want == "state-review" && (len(c.marks.calls) != 0 || !strings.Contains(c.logs.String(), "mergedTicketNotMarkedDone")) {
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
	if !strings.Contains(logs, "msg=mergedTicketMoveFailed ticket=FRG-1 moved=false") || strings.Contains(logs, "add the widget") {
		t.Errorf("logs = %s, want the failure without the ticket's text", logs)
	}
	if got := c.snaps.got[0]; got.EligibleBlocked != 1 || !slices.Equal(got.Phases, []PhaseProgress{{"P1", 0, 2}}) {
		t.Errorf("snapshot = %+v, want FRG-2 still blocked and FRG-1 still open", got)
	}

	c.board.refuse = false
	c.poll(t, context.Background())
	if c.board.state != "state-done" || !c.marks.done["FRG-1"] {
		t.Errorf("the next poll left the ticket in %s, marked %v, want it done", c.board.state, c.marks.done)
	}
}

func TestPollCountsAMoveWhoseReplyWasLost(t *testing.T) {
	c := newClearing(t)
	c.board.loseReply = true
	c.poll(t, context.Background())
	if !c.marks.done["FRG-1"] || c.snaps.got[0].EligibleBlocked != 0 {
		t.Errorf("marks %v snapshot %+v, want the move confirmed from the read back", c.marks.calls, c.snaps.got[0])
	}
	if strings.Contains(c.logs.String(), "mergedTicketMoveFailed") {
		t.Errorf("logs = %s, want no failure told", c.logs)
	}
}

func TestPollTellsAMoveThatLostTheTicketsPlace(t *testing.T) {
	c := newClearing(t)
	elsewhere := 99.0
	c.board.movedOrder = &elsewhere
	c.poll(t, context.Background())
	if !c.marks.done["FRG-1"] || !strings.Contains(c.logs.String(), "msg=mergedTicketMoveFailed ticket=FRG-1 moved=true") {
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
				t.Fatalf("the ticket is in %s, want it done by the first poll", c.board.state)
			}
			if name == "the record failed" && !strings.Contains(c.logs.String(), "msg=doneMarkNotSettled ticket=FRG-1 moved=true") {
				t.Errorf("logs = %s, want the failed record told", c.logs)
			}
			c.board.state, c.board.loseReply, c.board.readsFail, c.marks.settleErr = "state-review", false, false, nil
			c.board.touch()
			c.poll(t, context.Background())
			if c.board.state != "state-review" || c.board.moves() != 1 {
				t.Errorf("the reopened ticket is in %s after %d moves, want it left open", c.board.state, c.board.moves())
			}
			if unsettled := strings.Contains(c.logs.String(), "level=WARN msg=mergedTicketMoveUnsettled ticket=FRG-1"); unsettled != (name != "recorded") {
				t.Errorf("logs = %s, want a move never confirmed told, and only that", c.logs)
			}
		})
	}
}

// TestPollTriesAgainAMoveThatNeverLanded leaves a move begun with its outcome
// unknown and the ticket as it was; the next poll makes it.
func TestPollTriesAgainAMoveThatNeverLanded(t *testing.T) {
	for name, first := range map[string]func(*testing.T, *clearing){
		"the poll was cut short": func(t *testing.T, c *clearing) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			c.board.drop, c.board.onMove = true, cancel
			c.poll(t, ctx)
		},
		"the request timed out": func(t *testing.T, c *clearing) {
			c.board.drop = true
			c.board.Client().Timeout = 200 * time.Millisecond
			c.poll(t, context.Background())
		},
		"the connection broke": func(t *testing.T, c *clearing) {
			c.board.sever = true
			c.poll(t, context.Background())
		},
		"the poll ended before the move": func(_ *testing.T, c *clearing) { c.marks.begun["FRG-1"] = c.board.updated },
	} {
		t.Run(name, func(t *testing.T) {
			c := newClearing(t)
			first(t, c)
			if from, begun := c.marks.begun["FRG-1"]; !begun || !from.Equal(c.board.updated) || slices.Contains(c.marks.calls, "drop FRG-1") {
				t.Fatalf("marks %v begun from %v, want the move kept as begun", c.marks.calls, c.marks.begun)
			}
			c.board.drop, c.board.sever, c.board.onMove = false, false, nil
			c.poll(t, context.Background())
			if c.board.state != "state-done" || !c.marks.done["FRG-1"] || strings.Contains(c.logs.String(), "mergedTicketMoveUnsettled") {
				t.Errorf("the next poll left the ticket in %s, marked %v, want it done; logs %s", c.board.state, c.marks.done, c.logs)
			}
		})
	}
}

// TestPollLeavesAnUnsettledMoveOfAChangedTicket warns on every poll and asks
// Linear nothing: whether the move landed cannot be told.
func TestPollLeavesAnUnsettledMoveOfAChangedTicket(t *testing.T) {
	for name, from := range map[string]time.Time{"changed since": phaseNow.Add(-2 * time.Hour), "its time was never read": {}} {
		t.Run(name, func(t *testing.T) {
			c := newClearing(t)
			c.marks.begun["FRG-1"] = from
			if from.IsZero() {
				c.board.updated = from
			}
			for range 2 {
				c.poll(t, context.Background())
				if len(c.board.bodies) != 0 || len(c.marks.calls) != 0 {
					t.Errorf("Linear received %v and marks %v, want nothing", c.board.bodies, c.marks.calls)
				}
				if !strings.Contains(c.logs.String(), "level=WARN msg=mergedTicketMoveUnsettled ticket=FRG-1") {
					t.Errorf("logs = %s, want the unsettled move told on each poll", c.logs)
				}
			}
		})
	}
}

// TestATruncatedListingIsWholeForATicketCreatedAfterIt lists pull requests down
// to a time and reads the ticket created around it.
func TestATruncatedListingIsWholeForATicketCreatedAfterIt(t *testing.T) {
	oldest := phaseNow.Add(-48 * time.Hour)
	for name, tt := range map[string]struct {
		created time.Time
		spoil   func(*clearing)
		want    string
	}{
		"created after":           {oldest.Add(time.Second), nil, "state-done"},
		"created at that time":    {oldest, nil, "state-review"},
		"created before":          {oldest.Add(-time.Second), nil, "state-review"},
		"created at no read time": {time.Time{}, nil, "state-review"},
		"one listed at no read time": {oldest.Add(time.Second), func(c *clearing) {
			c.pulls.closed["octo/widget"][1].UpdatedAt = time.Time{}
		}, "state-review"},
		"nothing listed": {oldest.Add(time.Second), func(c *clearing) {
			c.otherRepo("Roadmap")
			c.pulls.failClosed = "octo/other"
		}, "state-review"},
		"a number listed twice": {oldest.Add(time.Second), func(c *clearing) { c.pulls.closed["octo/widget"][1].Number = 7 }, "state-review"},
	} {
		t.Run(name, func(t *testing.T) {
			c := newClearing(t)
			c.issues[0].CreatedAt = tt.created
			c.merged().UpdatedAt = phaseNow
			c.merge(ClosedPR{Title: "docs: a page", UpdatedAt: oldest})
			c.pulls.closedErr, c.pulls.keepOnErr, c.pulls.failClosed = ErrClosedTruncated, true, "octo/widget"
			if tt.spoil != nil {
				tt.spoil(c)
			}
			c.poll(t, context.Background())
			if c.board.state != tt.want {
				t.Errorf("the ticket is in %s, want %s; logs %s", c.board.state, tt.want, c.logs)
			}
		})
	}
}

func TestPollMovesNothingItCannotRecordFirst(t *testing.T) {
	for name, tt := range map[string]struct {
		spoil func(*clearing)
		log   string
	}{
		"the store fails":                     {func(c *clearing) { c.marks.beginErr = errFirestore }, "mergedTicketNotMarkedDone"},
		"the run started or was marked since": {func(c *clearing) { c.marks.notEnded = true }, ""},
	} {
		t.Run(name, func(t *testing.T) {
			c := newClearing(t)
			tt.spoil(c)
			c.poll(t, context.Background())
			if c.board.moves() != 0 {
				t.Errorf("the ticket was moved %d times, want none", c.board.moves())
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
	c.runs.runs["FRG-3"] = TicketRun{Ended: true, PullURL: "https://github.com/octo/widget/pull/8", UpdatedAt: phaseNow}
	c.merge(ClosedPR{Number: 8, Title: "feat: FRG-3 the other ticket", Body: provenBody, URL: "https://github.com/octo/widget/pull/8"})
	c.issues = append(c.issues, phaseIssue("FRG-4", "started", "P1", 1, "agent-1"))
	c.merge(ClosedPR{Number: 9, Title: "feat: FRG-4 the page", Body: provenBody, URL: "https://github.com/octo/widget/pull/9"})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c.board.onMove = cancel
	c.poll(t, ctx)
	if want := []string{"begin FRG-1", "confirm FRG-1"}; !slices.Equal(c.marks.calls, want) || c.marks.settleCtxErr != nil {
		t.Errorf("done marks = %v settled under %v, want %v on a live context", c.marks.calls, c.marks.settleCtxErr, want)
	}
	if c.board.moves() != 1 || !strings.Contains(c.logs.String(), "msg=mergedTicketsNotAllMarked tickets=1") {
		t.Errorf("%d moves, logs %s, want the second ticket left for the next poll", c.board.moves(), c.logs)
	}
}

func TestClearBlockersMarksEveryMergedTicketDoneInOnePoll(t *testing.T) {
	const total = 3
	var issues []Issue
	runs := map[string]TicketRun{}
	read := repoClosed{repo: "octo/widget", whole: true}
	for i := 1; i <= total; i++ {
		id, url := fmt.Sprintf("FRG-%d", i), fmt.Sprintf("https://github.com/octo/widget/pull/%d", i)
		issues = append(issues, phaseIssue(id, "started", "P1", 1, "agent-1"))
		runs[id] = TicketRun{Ended: true, PullURL: url, UpdatedAt: phaseNow.Add(-time.Hour)}
		read.prs = append(read.prs, ClosedPR{Number: i, Title: "feat: " + id + " a page", Body: provenBody, URL: url, MergedAt: phaseNow})
	}
	marks := &fakeDoneMarks{begun: map[string]time.Time{}, done: map[string]bool{}}
	completer := &recordingCompleter{}
	var d Deps
	logs := captureLogs(&d)
	d.Now = func() time.Time { return phaseNow }
	d.ProjectPhases = ProjectPhaseDeps{Runs: &markedRuns{runs: runs, marks: marks}, Completer: completer, DoneMarks: marks}
	projects := []PhaseProject{{Repository: "octo/widget", LinearProject: "Roadmap", ClearBlockers: true}}
	open := map[string][]ClosedPR{"octo/widget": nil}

	clearBlockers(context.Background(), d, projects, issues, []repoClosed{read}, open)
	if len(completer.moved) != total || len(marks.done) != total {
		t.Errorf("moved %d tickets and marked %d done, want %d", len(completer.moved), len(marks.done), total)
	}
	if strings.Contains(logs.String(), "mergedTicketsNotAllMarked") {
		t.Errorf("logs = %s, want the whole poll marked", logs)
	}
}

type recordingCompleter struct {
	moved []string
}

func (r *recordingCompleter) CompletionMove(_ context.Context, ticketID string) (TicketMove, bool, error) {
	return TicketMove{IssueID: ticketID, StateID: "state-done", From: phaseNow}, true, nil
}

func (r *recordingCompleter) MoveTicket(_ context.Context, ticketID string, _ TicketMove) (bool, error) {
	r.moved = append(r.moved, ticketID)
	return true, nil
}

func TestPollBoundsTheWholeStep(t *testing.T) {
	c := newClearing(t)
	deadline := &deadlineCompleter{}
	d := phaseDeps(&fakePhaseProjects{listed: c.projects}, c.snaps, nil, &fakeProjectIssues{issues: c.issues})
	d.PullRequests = c.pulls
	d.ProjectPhases.Runs, d.ProjectPhases.Completer, d.ProjectPhases.DoneMarks = c.runs, deadline, c.marks
	pollProjects(context.Background(), d, widgetReach, map[string][]ClosedPR{"octo/widget": nil})
	if left := time.Until(deadline.at); deadline.at.IsZero() || left > 30*time.Second || left < 20*time.Second {
		t.Errorf("the step's deadline is %v away, want 30 seconds", left)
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
