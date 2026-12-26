package dispatcher

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// failure is how the board answers one ticket's delegation.
type failure int

const (
	// refused answers with an error and leaves the ticket alone.
	refused failure = iota + 1
	// lost never answers and leaves the ticket alone; lostLanded never answers
	// and delegates it.
	lost
	lostLanded
)

// ticketBoard is Linear and the run rows as consecutive polls see them: a
// delegation sets the delegate and moves the ticket's last change.
type ticketBoard struct {
	*fakeTicketStates
	issues    []Issue
	rows      map[string]TicketRun
	fail      map[string]failure
	readErr   error
	delegated []string
	asked     [][]string
	rowsErr   error
	// onDelegate runs once a delegation is answered.
	onDelegate func()
}

func (b *ticketBoard) ProjectIssues(context.Context, []string) ([]Issue, error) {
	return slices.Clone(b.issues), nil
}

func (b *ticketBoard) DelegateIssue(_ context.Context, uuid string) error {
	b.delegated = append(b.delegated, strings.TrimPrefix(uuid, "uuid-"))
	issue := b.ticket(strings.TrimPrefix(uuid, "uuid-"))
	how := b.fail[issue.ID]
	if b.onDelegate != nil {
		defer b.onDelegate()
	}
	if how == 0 || how == lostLanded {
		issue.DelegatedTo = "agent-1"
		issue.UpdatedAt = issue.UpdatedAt.Add(time.Minute)
	}
	switch how {
	case refused:
		return errors.New("linear refused")
	case lost, lostLanded:
		return &url.Error{Op: "Post", URL: "https://linear.test", Err: errors.New("connection reset")}
	}
	return nil
}

func (b *ticketBoard) TicketStateTypes(_ context.Context, tickets []string) (map[string]TicketState, error) {
	out := map[string]TicketState{}
	for _, id := range tickets {
		issue := b.ticket(id)
		out[id] = TicketState{StateType: issue.StateType, Delegated: issue.DelegatedTo == "agent-1"}
	}
	return out, b.readErr
}

func (b *ticketBoard) TicketRuns(_ context.Context, tickets []string) (map[string]TicketRun, error) {
	b.asked = append(b.asked, tickets)
	out := map[string]TicketRun{}
	for _, id := range tickets {
		if run, ok := b.rows[id]; ok {
			out[id] = run
		}
	}
	return out, b.rowsErr
}

func (b *ticketBoard) ticket(id string) *Issue {
	i := slices.IndexFunc(b.issues, func(i Issue) bool { return i.ID == id })
	return &b.issues[i]
}

// fakeBlockerStarts is the hand-over marks as the store keeps them.
type fakeBlockerStarts struct {
	marks              map[string]BlockerStart
	readErr, beginErr  error
	settleErr          error
	reads              [][]string
	writes             []string
	unavailableToBegin bool
	settleCtxErr       error
}

func (f *fakeBlockerStarts) BlockerStarts(_ context.Context, tickets []string) (map[string]BlockerStart, error) {
	f.reads = append(f.reads, tickets)
	out := map[string]BlockerStart{}
	for _, id := range tickets {
		if m, ok := f.marks[id]; ok {
			out[id] = m
		}
	}
	return out, f.readErr
}

func (f *fakeBlockerStarts) BeginBlockerStart(_ context.Context, id string, from, _ time.Time) (bool, error) {
	f.writes = append(f.writes, "begin "+id)
	if f.beginErr != nil || f.unavailableToBegin {
		return false, f.beginErr
	}
	f.marks[id] = BlockerStart{From: from}
	return true, nil
}

func (f *fakeBlockerStarts) ConfirmBlockerStart(ctx context.Context, id string, _ time.Time) error {
	f.settleCtxErr = ctx.Err()
	f.writes = append(f.writes, "confirm "+id)
	if f.settleErr == nil {
		f.marks[id] = BlockerStart{From: f.marks[id].From, Confirmed: true}
	}
	return f.settleErr
}

func (f *fakeBlockerStarts) DropBlockerStart(_ context.Context, id string) error {
	f.writes = append(f.writes, "drop "+id)
	if f.settleErr == nil {
		delete(f.marks, id)
	}
	return f.settleErr
}

func (f *fakeBlockerStarts) RecordTakenBack(_ context.Context, id string, _ time.Time) error {
	f.writes = append(f.writes, "taken-back "+id)
	if f.settleErr == nil {
		m := f.marks[id]
		m.TakenBack = true
		f.marks[id] = m
	}
	return f.settleErr
}

// chaining is a project whose phase P1 holds a ticket the owner handed over,
// waiting on one of phase P3; a test changes one part of it.
type chaining struct {
	board    *ticketBoard
	marks    *fakeBlockerStarts
	projects *fakePhaseProjects
	snaps    *fakeSnapshots
	repos    []string
	unreach  string
	logs     *bytes.Buffer
}

func newChaining() *chaining {
	c := &chaining{
		board:    &ticketBoard{fakeTicketStates: &fakeTicketStates{}, rows: map[string]TicketRun{}, fail: map[string]failure{}},
		marks:    &fakeBlockerStarts{marks: map[string]BlockerStart{}},
		projects: &fakePhaseProjects{listed: []PhaseProject{{Repository: "octo/widget", LinearProject: "Roadmap", ClearBlockers: true}}},
		snaps:    &fakeSnapshots{},
		repos:    []string{"octo/widget"},
	}
	c.waiting("FRG-10", "FRG-20")
	c.add("FRG-20", "P3")
	return c
}

// add puts an open ticket nobody handed over on the board, in phase or in none
// when it is empty.
func (c *chaining) add(id, phase string, blockers ...string) *Issue {
	order := map[string]float64{"P1": 1, "P2": 2, "P3": 3}[phase]
	issue := phaseIssue(id, "unstarted", phase, order, "")
	issue.BlockedByOpen = blockers
	issue.UpdatedAt = phaseNow
	c.board.issues = append(c.board.issues, issue)
	return c.board.ticket(id)
}

// waiting puts a ticket of P1 the owner handed over on the board, its run queued.
func (c *chaining) waiting(id string, blockers ...string) *Issue {
	issue := c.add(id, "P1", blockers...)
	issue.DelegatedTo = "agent-1"
	c.board.rows[id] = TicketRun{Queued: true}
	return issue
}

// admit gives each delegated ticket with no run row a queued one, as the next
// poll's admission does.
func (c *chaining) admit() {
	for _, i := range c.board.issues {
		if _, has := c.board.rows[i.ID]; !has && i.DelegatedTo != "" {
			c.board.rows[i.ID] = TicketRun{Queued: true}
		}
	}
}

func (c *chaining) deps() Deps {
	d := pollDeps(fakeSource{}, &fakeQueue{}, &fakeWorkflow{})
	c.logs = captureLogs(&d)
	d.TicketStates = c.board
	if c.unreach != "" {
		d.OpenPRs = fakeOpenPRs{err: errors.New("404"), failOnly: c.unreach}
	}
	d.ProjectPhases = ProjectPhaseDeps{
		Projects: c.projects, Snapshots: c.snaps, Runs: c.board, Issues: c.board, Starts: c.marks,
	}
	return d
}

// poll runs one poll and returns the tickets it delegated.
func (c *chaining) poll(t *testing.T) []string {
	t.Helper()
	c.board.delegated = nil
	if _, err := Poll(context.Background(), c.deps(), Config{Repos: c.repos}); err != nil {
		t.Fatal(err)
	}
	return c.board.delegated
}

func (c *chaining) wantStarts(t *testing.T, want ...string) {
	t.Helper()
	if got := c.poll(t); !slices.Equal(got, want) {
		t.Fatalf("delegated %v, want %v\nlogs:\n%s", got, want, c.logs)
	}
}

func TestPollStartsTheBlockersOfAWaitingTicket(t *testing.T) {
	hold := func(i *Issue) { i.Labels = append(i.Labels, holdTicketLabel) }
	for name, tt := range map[string]struct {
		change func(*chaining)
		want   []string
	}{
		"in another phase": {func(*chaining) {}, []string{"FRG-20"}},
		"in the same phase": {func(c *chaining) {
			c.board.ticket("FRG-20").Milestone = Milestone{ID: "P1", Name: "P1", SortOrder: 1}
		}, []string{"FRG-20"}},
		"in no phase": {func(c *chaining) { c.board.ticket("FRG-20").Milestone = Milestone{} }, []string{"FRG-20"}},
		"of a waiting ticket in a later phase": {func(c *chaining) {
			c.board.ticket("FRG-10").Milestone = Milestone{ID: "P2", Name: "P2", SortOrder: 2}
			c.add("FRG-11", "P1")
		}, []string{"FRG-20"}},
		"a chain of three, by number": {func(c *chaining) {
			c.board.ticket("FRG-20").BlockedByOpen = []string{"FRG-9"}
			c.add("FRG-9", "", "FRG-100")
			c.add("FRG-100", "P2")
		}, []string{"FRG-9", "FRG-20", "FRG-100"}},
		"two tickets blocking each other": {func(c *chaining) {
			c.board.ticket("FRG-20").BlockedByOpen = []string{"FRG-10"}
		}, []string{"FRG-20"}},
		"a cycle further along": {func(c *chaining) {
			c.board.ticket("FRG-20").BlockedByOpen = []string{"FRG-21"}
			c.add("FRG-21", "P3", "FRG-20")
		}, []string{"FRG-20", "FRG-21"}},
		"one shared by two waiting tickets": {func(c *chaining) { c.waiting("FRG-11", "FRG-20") }, []string{"FRG-20"}},
		"one failing the test, its own passing": {func(c *chaining) {
			b := c.board.ticket("FRG-20")
			b.Title, b.BlockedByOpen = "[OPS] rotate the key", []string{"FRG-21"}
			c.add("FRG-21", "P3")
		}, []string{"FRG-21"}},
		"one held part way along": {func(c *chaining) {
			b := c.board.ticket("FRG-20")
			b.BlockedByOpen = []string{"FRG-21"}
			hold(b)
			c.add("FRG-21", "P3")
		}, []string{"FRG-21"}},
		"one running, its own not begun": {func(c *chaining) {
			b := c.board.ticket("FRG-20")
			b.StateType, b.DelegatedTo, b.BlockedByOpen = "started", "agent-1", []string{"FRG-21"}
			c.board.rows["FRG-20"] = TicketRun{Stage: PhaseStageBuilding}
			c.add("FRG-21", "P3")
		}, []string{"FRG-21"}},
		"one withdrawn beside one that is not": {func(c *chaining) {
			c.board.ticket("FRG-10").BlockedByOpen = []string{"FRG-20", "FRG-21"}
			c.board.rows["FRG-20"] = TicketRun{Ended: true}
			c.add("FRG-21", "P3")
		}, []string{"FRG-21"}},
		"one in another Linear project": {func(c *chaining) {
			c.projects.listed = append(c.projects.listed, PhaseProject{Repository: "octo/gadget", LinearProject: "Elsewhere", ClearBlockers: true})
			c.repos = append(c.repos, "octo/gadget")
			b := c.board.ticket("FRG-20")
			b.Project, b.Labels, b.BlockedByOpen = "Elsewhere", []string{"size:S", "repo:octo/gadget"}, []string{"FRG-21"}
			c.add("FRG-21", "P3")
		}, nil},
		"one labelled with another Linear project's repository": {func(c *chaining) {
			c.projects.listed = append(c.projects.listed, PhaseProject{Repository: "octo/gadget", LinearProject: "Elsewhere", ClearBlockers: true})
			c.repos = append(c.repos, "octo/gadget")
			b := c.board.ticket("FRG-20")
			b.Labels, b.BlockedByOpen = []string{"size:S", "repo:octo/gadget"}, []string{"FRG-21"}
			c.add("FRG-21", "P3")
		}, []string{"FRG-21"}},
		"none through one closed as a duplicate": {func(c *chaining) {
			b := c.board.ticket("FRG-20")
			b.StateType, b.BlockedByOpen = stateTypeDuplicate, []string{"FRG-21"}
			c.add("FRG-21", "P3")
		}, nil},
		"one in a Linear project nobody listed": {func(c *chaining) {
			c.board.ticket("FRG-10").BlockedByOpen = []string{"ABC-7", "FRG-20"}
		}, []string{"FRG-20"}},
		"none, the waiting ticket's run having ended": {func(c *chaining) {
			c.board.rows["FRG-10"] = TicketRun{Ended: true}
		}, nil},
		"none, the waiting ticket's run in flight": {func(c *chaining) {
			c.board.rows["FRG-10"] = TicketRun{Stage: PhaseStageBuilding}
		}, nil},
		"none, the ticket handed over and not admitted": {func(c *chaining) { delete(c.board.rows, "FRG-10") }, nil},
		"none, nobody having handed the ticket over":    {func(c *chaining) { c.board.ticket("FRG-10").DelegatedTo = "" }, nil},
		"none, the waiting ticket closed":               {func(c *chaining) { c.board.ticket("FRG-10").StateType = "canceled" }, nil},
		"none, taken back while its run waited for a decision": {func(c *chaining) {
			c.board.rows["FRG-20"] = TicketRun{}
		}, nil},
		"none, the setting off":     {func(c *chaining) { c.projects.listed[0].ClearBlockers = false }, nil},
		"none, the project stopped": {func(c *chaining) { c.projects.listed[0].Paused = true }, nil},
		"none, the projects unreadable": {func(c *chaining) {
			c.projects.err = errors.New("firestore unavailable")
		}, nil},
		"none, the run rows unreadable": {func(c *chaining) { c.board.rowsErr = errors.New("firestore unavailable") }, nil},
		"none, the marks unreadable":    {func(c *chaining) { c.marks.readErr = errors.New("firestore unavailable") }, nil},
		"none, the mark unwritable":     {func(c *chaining) { c.marks.beginErr = errors.New("firestore unavailable") }, nil},
		"none, another poll beginning":  {func(c *chaining) { c.marks.unavailableToBegin = true }, nil},
		"none, the repository unreachable": {func(c *chaining) {
			c.unreach = "octo/widget"
		}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			c := newChaining()
			tt.change(c)
			c.wantStarts(t, tt.want...)
			if len(tt.want) > 0 {
				c.admit()
				c.wantStarts(t)
			}
		})
	}
}

// TestPollStartsBlockersOnlyFromWhatTheOwnerHandedOver: a ticket the rule
// started itself begins no chain once what it was started for is taken back.
func TestPollStartsBlockersOnlyFromWhatTheOwnerHandedOver(t *testing.T) {
	c := newChaining()
	c.wantStarts(t, "FRG-20")
	c.admit()

	c.board.ticket("FRG-10").DelegatedTo = ""
	c.board.rows["FRG-10"] = TicketRun{Ended: true}
	c.board.ticket("FRG-20").BlockedByOpen = []string{"FRG-21"}
	c.add("FRG-21", "P3")
	c.wantStarts(t)

	// The owner takes the blocker back and hands it over again: it is now the owner's.
	b := c.board.ticket("FRG-20")
	b.DelegatedTo, b.UpdatedAt = "", b.UpdatedAt.Add(time.Minute)
	c.board.rows["FRG-20"] = TicketRun{Ended: true}
	c.wantStarts(t)
	b = c.board.ticket("FRG-20")
	b.DelegatedTo = "agent-1"
	c.board.rows["FRG-20"] = TicketRun{Queued: true}
	c.wantStarts(t, "FRG-21")
}

// TestPollNeverStartsABlockerTheOwnerTookBack covers the two ways to see it: the
// withdrawn run row, and no row at all when it was taken back before a poll
// admitted it.
func TestPollNeverStartsABlockerTheOwnerTookBack(t *testing.T) {
	for name, tt := range map[string]struct {
		row  bool
		fail failure
	}{
		"after its run was queued":                      {row: true},
		"before any run row":                            {},
		"before any run row, its delegation unanswered": {fail: lostLanded},
	} {
		t.Run(name, func(t *testing.T) {
			c := newChaining()
			if tt.fail != 0 {
				c.board.fail["FRG-20"] = tt.fail
				c.board.readErr = errors.New("linear unavailable")
			}
			c.wantStarts(t, "FRG-20")
			b := c.board.ticket("FRG-20")
			b.DelegatedTo, b.UpdatedAt = "", b.UpdatedAt.Add(time.Minute)
			if tt.row {
				c.board.rows["FRG-20"] = TicketRun{Ended: true}
			}
			c.wantStarts(t)
			c.wantStarts(t)
			if n := strings.Count(strings.Join(c.marks.writes, ","), "taken-back"); n != 1 {
				t.Errorf("mark writes = %v, want the taking back recorded once", c.marks.writes)
			}
		})
	}
}

func TestPollDoesNotStartAConfirmedBlockerReadBeforeItsHandOver(t *testing.T) {
	c := newChaining()
	c.marks.marks["FRG-20"] = BlockerStart{From: phaseNow, Confirmed: true}
	c.wantStarts(t)
	if len(c.marks.writes) != 0 {
		t.Errorf("mark writes = %v, want none: an unchanged ticket was not taken back", c.marks.writes)
	}
}

func TestPollStopsStartingBlockersWhenTheProjectStopsBetweenPolls(t *testing.T) {
	c := newChaining()
	c.wantStarts(t, "FRG-20")
	c.admit()
	c.board.ticket("FRG-10").BlockedByOpen = []string{"FRG-20", "FRG-21"}
	c.add("FRG-21", "P3")
	c.projects.listed[0].Paused = true
	c.wantStarts(t)
	c.projects.listed[0].Paused = false
	c.wantStarts(t, "FRG-21")
}

func TestPollRetriesAFailedHandOverAndStartsTheRest(t *testing.T) {
	for name, tt := range map[string]struct {
		fail    failure
		readErr error
		edited  bool
		again   []string
		writes  []string
	}{
		"refused": {fail: refused, again: []string{"FRG-20"},
			writes: []string{"begin FRG-20", "drop FRG-20"}},
		"refused, the ticket edited since": {fail: refused, edited: true, again: []string{"FRG-20"},
			writes: []string{"begin FRG-20", "drop FRG-20"}},
		"unanswered": {fail: lost, again: []string{"FRG-20"},
			writes: []string{"begin FRG-20"}},
		"unanswered, and landed": {fail: lostLanded,
			writes: []string{"begin FRG-20", "confirm FRG-20"}},
		"refused, and not read back": {fail: refused, readErr: errors.New("linear unavailable"), again: []string{"FRG-20"},
			writes: []string{"begin FRG-20"}},
		"unanswered, the ticket changed since": {fail: lost, edited: true,
			writes: []string{"begin FRG-20"}},
	} {
		t.Run(name, func(t *testing.T) {
			c := newChaining()
			c.board.ticket("FRG-10").BlockedByOpen = []string{"FRG-20", "FRG-21"}
			c.add("FRG-21", "P3")
			c.board.ticket("FRG-20").Title = "[BE] a private title"
			c.board.ticket("FRG-20").Body = "a private body"
			c.board.fail["FRG-20"], c.board.readErr = tt.fail, tt.readErr
			c.wantStarts(t, "FRG-20", "FRG-21")
			if want := append(slices.Clone(tt.writes), "begin FRG-21", "confirm FRG-21"); !slices.Equal(c.marks.writes, want) {
				t.Errorf("mark writes = %v, want %v", c.marks.writes, want)
			}
			if logs := c.logs.String(); !strings.Contains(logs, "msg=blockerStartFailed ticket=FRG-20 repo=octo/widget") || strings.Contains(logs, "private") {
				t.Errorf("logs = %s, want the failure told by id and none of the ticket's text", logs)
			}
			if !strings.Contains(c.logs.String(), "msg=pollComplete") {
				t.Errorf("logs = %s, want the poll to finish", c.logs)
			}
			delete(c.board.fail, "FRG-20")
			c.board.readErr = nil
			if tt.edited {
				b := c.board.ticket("FRG-20")
				b.UpdatedAt = b.UpdatedAt.Add(time.Minute)
			}
			c.admit()
			c.wantStarts(t, tt.again...)
		})
	}
}

// TestPollStartsNoBlockerItJustClosed: the step before this one marks a blocker Done
// in the same poll, so neither it nor what only it waited on is started.
func TestPollStartsNoBlockerItJustClosed(t *testing.T) {
	for name, on := range map[string]bool{"closed in this poll": true, "left open": false} {
		t.Run(name, func(t *testing.T) {
			c := newClearing(t)
			c.issues[1].DelegatedTo = "agent-1"
			c.issues[0].BlockedByOpen = []string{"FRG-3"}
			below := phaseIssue("FRG-3", "unstarted", "P2", 2, "")
			below.UpdatedAt = phaseNow
			c.issues = append(c.issues, below)
			c.runs.runs["FRG-2"] = TicketRun{Queued: true}
			if !on {
				c.merged().Body = "no verification table"
			}
			marks := &fakeBlockerStarts{marks: map[string]BlockerStart{}}
			linear := &fakeProjectIssues{issues: c.issues}
			d := pollDeps(fakeSource{}, &fakeQueue{}, &fakeWorkflow{})
			c.issues[0].UpdatedAt = c.board.updated
			d.OpenPRs, d.PullRequests = c.open, c.pulls
			d.ProjectPhases = ProjectPhaseDeps{
				Projects: &fakePhaseProjects{listed: c.projects}, Snapshots: c.snaps, Runs: c.runs,
				Issues: linear, Completer: c.board.linear(), DoneMarks: c.marks, Starts: marks,
			}
			if _, err := Poll(context.Background(), d, c.config); err != nil {
				t.Fatal(err)
			}
			want := []string{"uuid-FRG-3"}
			if on {
				want = nil
			}
			if !slices.Equal(linear.delegated, want) || (c.board.moves() == 1) != on {
				t.Errorf("delegated %v after %d moves, want %v", linear.delegated, c.board.moves(), want)
			}
		})
	}
}

func TestPollStartsBlockersAcrossTwoRepositoriesOfOneLinearProject(t *testing.T) {
	gadget := []string{"size:S", "repo:octo/gadget"}
	for name, tt := range map[string]struct {
		change func(*chaining)
		want   []string
	}{
		"each once, whichever repository waits": {func(c *chaining) {
			c.waiting("FRG-11", "FRG-20", "FRG-21").Labels = gadget
		}, []string{"FRG-20", "FRG-21"}},
		"one failing, tried once": {func(c *chaining) {
			c.waiting("FRG-11", "FRG-20").Labels = gadget
			c.board.fail["FRG-20"] = refused
		}, []string{"FRG-20", "FRG-21"}},
		"none of the stopped repository's": {func(c *chaining) {
			c.projects.listed[1].Paused = true
		}, []string{"FRG-20"}},
		"none for a ticket of the stopped repository": {func(c *chaining) {
			c.projects.listed[0].Paused = true
		}, nil},
		"none with either setting off": {func(c *chaining) {
			c.projects.listed[1].ClearBlockers = false
		}, nil},
		"none of an unreachable repository's": {func(c *chaining) {
			c.unreach = "octo/gadget"
		}, []string{"FRG-20"}},
	} {
		t.Run(name, func(t *testing.T) {
			c := newChaining()
			c.projects.listed = append(c.projects.listed, PhaseProject{Repository: "octo/gadget", LinearProject: "roadmap", ClearBlockers: true})
			c.repos = append(c.repos, "octo/gadget")
			c.board.ticket("FRG-10").BlockedByOpen = []string{"FRG-20", "FRG-21"}
			c.add("FRG-21", "P3").Labels = gadget
			tt.change(c)
			c.wantStarts(t, tt.want...)
		})
	}
}

// TestStartGoesBeforeTheBlockersRule: a ticket START delegates is the owner's, so
// the rule neither delegates it again in the same poll nor marks it as its own.
func TestStartGoesBeforeTheBlockersRule(t *testing.T) {
	for name, fail := range map[string]failure{"delegated": 0, "START's delegation failing": refused} {
		t.Run(name, func(t *testing.T) {
			c := newChaining()
			c.board.ticket("FRG-20").Milestone = Milestone{ID: "P1", Name: "P1", SortOrder: 1}
			c.board.fail["FRG-20"] = fail
			c.projects.listed[0].StartPhase, c.projects.listed[0].StartRequestedAt = "P1", phaseNow
			c.wantStarts(t, "FRG-20")
			if len(c.marks.writes) != 0 {
				t.Errorf("mark writes = %v, want none", c.marks.writes)
			}
		})
	}
}

// TestBlockersRuleChangesNoClaim: the runs a poll queues and claims, their order
// and the holds are the same with the rule on and off, the blocked ticket's among
// them.
func TestBlockersRuleChangesNoClaim(t *testing.T) {
	run := func(on bool) (Result, []tryClaimCall, []string) {
		c := newChaining()
		c.projects.listed[0].ClearBlockers = on
		blocked := *c.board.ticket("FRG-10")
		blocked.BlockedBy = []string{"FRG-20"}
		source := []Issue{blocked, *c.waiting("FRG-12"), *c.waiting("FRG-11"), *c.waiting("FRG-13")}
		q := &fakeQueue{
			holds:    map[string]bool{"FRG-10": true, "FRG-11": true},
			bindings: map[string]string{"FRG-10": ConditionBlocked, "FRG-13": ConditionReviewWIP},
		}
		for i, issue := range source {
			source[i].Body = "Add the widget."
			q.candidates = append(q.candidates, Candidate{RunID: issue.ID, Repo: "octo/widget", Size: "S", Priority: 2})
		}
		d := c.deps()
		d.Queue, d.Source = q, fakeSource{issues: source}
		res, err := Poll(context.Background(), d, Config{Repos: c.repos, Limits: Limits{ReviewWIP: 2}})
		if err != nil {
			t.Fatal(err)
		}
		for i := range q.tryClaims {
			q.tryClaims[i].facts.History = nil // one snapshot per poll, compared by address
		}
		return res, q.tryClaims, c.board.delegated
	}
	off, offClaims, offStarted := run(false)
	on, onClaims, onStarted := run(true)
	if len(offStarted) != 0 || !slices.Equal(onStarted, []string{"FRG-20"}) {
		t.Fatalf("started %v off and %v on, want FRG-20 only when on", offStarted, onStarted)
	}
	if want := []string{"FRG-12", "FRG-11"}; !slices.Equal(off.Dispatched, want) || len(off.Enqueued) != 2 {
		t.Fatalf("queued %v and dispatched %v with the rule off, want two and %v", off.Enqueued, off.Dispatched, want)
	}
	if !slices.Equal(off.Enqueued, on.Enqueued) || !slices.Equal(off.Dispatched, on.Dispatched) ||
		!reflect.DeepEqual(off.Deferrals, on.Deferrals) || !reflect.DeepEqual(offClaims, onClaims) {
		t.Errorf("with the rule on, queued %v, dispatched %v and held %v, or a claim's facts, differ from %v, %v and %v",
			on.Enqueued, on.Dispatched, on.Deferrals, off.Enqueued, off.Dispatched, off.Deferrals)
	}
}

func TestPollRecordsWhatStartAlsoStarts(t *testing.T) {
	for name, tt := range map[string]struct {
		change func(*chaining)
		want   []string
	}{
		"blockers outside the phase, by number": {func(*chaining) {}, []string{"FRG-9", "FRG-20", "FRG-100"}},
		"the same for a stopped project":        {func(c *chaining) { c.projects.listed[0].Paused = true }, []string{"FRG-9", "FRG-20", "FRG-100"}},
		"not one that fails the test": {func(c *chaining) {
			c.board.ticket("FRG-20").Labels = append(c.board.ticket("FRG-20").Labels, holdTicketLabel)
		}, []string{"FRG-9", "FRG-100"}},
		"not one whose run ended": {func(c *chaining) { c.board.rows["FRG-20"] = TicketRun{Ended: true} }, []string{"FRG-9", "FRG-100"}},
		"not one taken back":      {func(c *chaining) { c.marks.marks["FRG-20"] = BlockerStart{From: phaseNow, TakenBack: true} }, []string{"FRG-9", "FRG-100"}},
		"none with nothing eligible": {func(c *chaining) {
			for _, id := range []string{"FRG-10", "FRG-11"} {
				c.board.ticket(id).StateType = "started"
			}
		}, []string{}},
		"none with the setting off":  {func(c *chaining) { c.projects.listed[0].ClearBlockers = false }, []string{}},
		"none with the marks unread": {func(c *chaining) { c.marks.readErr = errors.New("firestore unavailable") }, []string{}},
		"none of a stopped neighbour's": {func(c *chaining) {
			c.projects.listed = append(c.projects.listed, PhaseProject{Repository: "octo/gadget", LinearProject: "Roadmap", ClearBlockers: true, Paused: true})
			c.board.ticket("FRG-20").Labels = []string{"size:S", "repo:octo/gadget"}
		}, []string{"FRG-9", "FRG-100"}},
	} {
		t.Run(name, func(t *testing.T) {
			c := newChaining()
			c.board.issues, c.board.rows = nil, map[string]TicketRun{}
			c.add("FRG-10", "P1", "FRG-20", "FRG-11")
			c.add("FRG-11", "P1", "FRG-9")
			c.add("FRG-9", "")
			c.add("FRG-20", "P3", "FRG-100")
			c.add("FRG-100", "P2", "FRG-10")
			tt.change(c)
			c.wantStarts(t)
			if got := c.snaps.got[0].AlsoStarts; !reflect.DeepEqual(got, tt.want) {
				t.Errorf("also starts = %#v, want %#v", got, tt.want)
			}
		})
	}
}

// TestStartCoversWhatItAlsoStarts follows START over the polls after it: the
// snapshot's list is what they hand over.
func TestStartCoversWhatItAlsoStarts(t *testing.T) {
	c := newChaining()
	c.board.ticket("FRG-10").DelegatedTo = ""
	delete(c.board.rows, "FRG-10")
	c.board.ticket("FRG-20").BlockedByOpen = []string{"FRG-21"}
	c.add("FRG-21", "")
	c.projects.listed[0].StartPhase, c.projects.listed[0].StartRequestedAt = "P1", phaseNow
	c.wantStarts(t, "FRG-10")
	promised := c.snaps.got[0].AlsoStarts
	c.projects.listed[0].StartPhase, c.projects.listed[0].StartRequestedAt = "", time.Time{}
	c.admit()
	if got := c.poll(t); len(got) != 2 || !slices.Equal(got, promised) {
		t.Errorf("the next poll started %v, want the %v the snapshot listed", got, promised)
	}
}

// TestTheBlockersRuleReadsOnceAPoll pins its cost: no read of its own but the marks,
// and the run rows of the phase, the waiting tickets and their blockers in one.
func TestTheBlockersRuleReadsOnceAPoll(t *testing.T) {
	c := newChaining()
	c.add("FRG-11", "P1")
	c.board.ticket("FRG-10").BlockedByOpen = []string{"FRG-11", "FRG-20"}
	c.board.rows["FRG-11"] = TicketRun{Ended: true}
	c.add("FRG-30", "P3", "FRG-32")
	c.add("FRG-32", "P3").DelegatedTo = "agent-1"
	c.add("FRG-31", "P3").StateType = "completed"
	c.wantStarts(t, "FRG-20")
	if want := [][]string{{"FRG-10", "FRG-11", "FRG-20"}}; !reflect.DeepEqual(c.board.asked, want) {
		t.Errorf("run rows read = %v, want %v", c.board.asked, want)
	}
	if want := [][]string{{"FRG-10", "FRG-20", "FRG-11", "FRG-30", "FRG-32"}}; !reflect.DeepEqual(c.marks.reads, want) {
		t.Errorf("marks read = %v, want the open tickets once", c.marks.reads)
	}

	c.projects.listed[0].ClearBlockers = false
	c.marks.reads = nil
	c.wantStarts(t)
	if len(c.marks.reads) != 0 {
		t.Errorf("marks read = %v with the setting off, want none", c.marks.reads)
	}
}

// TestPollStopsStartingBlockersWhenCutShort: the hand-over under way is settled
// past the poll's own deadline, and no other is begun.
func TestPollStopsStartingBlockersWhenCutShort(t *testing.T) {
	c := newChaining()
	c.board.ticket("FRG-10").BlockedByOpen = []string{"FRG-20", "FRG-21"}
	c.add("FRG-21", "P3")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c.board.onDelegate = cancel
	_, _ = Poll(ctx, c.deps(), Config{Repos: c.repos})
	if want := []string{"FRG-20"}; !slices.Equal(c.board.delegated, want) {
		t.Errorf("delegated %v, want %v", c.board.delegated, want)
	}
	if want := []string{"begin FRG-20", "confirm FRG-20"}; !slices.Equal(c.marks.writes, want) || c.marks.settleCtxErr != nil {
		t.Errorf("mark writes = %v under %v, want %v under a live context", c.marks.writes, c.marks.settleCtxErr, want)
	}
	if !strings.Contains(c.logs.String(), "msg=blockersNotAllStarted") {
		t.Errorf("logs = %s, want the cut told", c.logs)
	}
}

func TestCompareTicketNumbers(t *testing.T) {
	ids := []string{"FRG-100", "FRG-20", "ABC-20", "FRG-9", "odd"}
	slices.SortFunc(ids, compareTicketNumbers)
	if got, want := fmt.Sprint(ids), "[odd FRG-9 ABC-20 FRG-20 FRG-100]"; got != want {
		t.Errorf("sorted = %s, want %s", got, want)
	}
}
