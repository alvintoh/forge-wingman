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
	"testing/synctest"
	"time"

	"github.com/alvintoh/forge-wingman/internal/linear"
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
	// gateway answers with a server error and leaves the ticket alone.
	gateway
)

// ticketBoard is Linear and the run rows as consecutive polls see them: a
// delegation sets the delegate and moves the ticket's last change.
type ticketBoard struct {
	*fakeTicketStates
	issues  []Issue
	rows    map[string]TicketRun
	fail    map[string]failure
	readErr error
	// unlisted is left out of the read-back of a ticket's state.
	unlisted  string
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
	case gateway:
		return fmt.Errorf("delegating: %w", linear.ErrServer)
	case lost, lostLanded:
		return &url.Error{Op: "Post", URL: "https://linear.test", Err: errors.New("connection reset")}
	}
	return nil
}

func (b *ticketBoard) TicketStateTypes(_ context.Context, tickets []string) (map[string]TicketState, error) {
	out := map[string]TicketState{}
	for _, id := range tickets {
		if id == b.unlisted {
			continue
		}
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
	marks map[string]BlockerStart
	told  []string
	// slowOwner is how long recording an owner takes.
	slowOwner          time.Duration
	readErr, beginErr  error
	ownerErr           error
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

func (f *fakeBlockerStarts) BeginBlockerStart(_ context.Context, id string, from, at time.Time) (bool, error) {
	f.writes = append(f.writes, "begin "+id)
	if f.beginErr != nil || f.unavailableToBegin {
		return false, f.beginErr
	}
	f.marks[id] = BlockerStart{From: from, BegunAt: at}
	return true, nil
}

func (f *fakeBlockerStarts) ConfirmBlockerStart(ctx context.Context, id string, from, at time.Time) error {
	f.settleCtxErr = ctx.Err()
	f.writes = append(f.writes, "confirm "+id)
	if f.settleErr == nil {
		m := f.marks[id]
		m.From, m.Confirmed, m.ConfirmedAt = from, true, at
		f.marks[id] = m
	}
	return f.settleErr
}

func (f *fakeBlockerStarts) DropBlockerStart(_ context.Context, id string, begun time.Time) error {
	f.writes = append(f.writes, "drop "+id)
	if f.settleErr == nil && begun.Equal(f.marks[id].BegunAt) {
		delete(f.marks, id)
	}
	return f.settleErr
}

func (f *fakeBlockerStarts) RecordTold(_ context.Context, id string, _ time.Time) error {
	f.told = append(f.told, id)
	if f.settleErr == nil {
		m := f.marks[id]
		m.Told = true
		f.marks[id] = m
	}
	return f.settleErr
}

func (f *fakeBlockerStarts) RecordOwner(ctx context.Context, id string, _ time.Time) error {
	if f.slowOwner > 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(f.slowOwner):
		}
	}
	f.writes = append(f.writes, "owner "+id)
	if f.ownerErr != nil {
		return f.ownerErr
	}
	m := f.marks[id]
	m.Owner, m.Told = true, false
	f.marks[id] = m
	return nil
}

// ruleWrites is the writes the rule made of its own hand-overs.
func (f *fakeBlockerStarts) ruleWrites() []string {
	return slices.DeleteFunc(slices.Clone(f.writes), func(w string) bool { return strings.HasPrefix(w, "owner ") })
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
	// now is the poll's clock, a schedule's interval on at each poll, and tick moves
	// it on at each reading too.
	now  time.Time
	tick time.Duration
}

func newChaining() *chaining {
	c := &chaining{
		board:    &ticketBoard{fakeTicketStates: &fakeTicketStates{}, rows: map[string]TicketRun{}, fail: map[string]failure{}},
		marks:    &fakeBlockerStarts{marks: map[string]BlockerStart{}},
		projects: &fakePhaseProjects{listed: []PhaseProject{{Repository: "octo/widget", LinearProject: "Roadmap", ClearBlockers: true}}},
		snaps:    &fakeSnapshots{},
		repos:    []string{"octo/widget"},
		now:      phaseNow,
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
	d.Now = func() time.Time { c.now = c.now.Add(c.tick); return c.now }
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
	defer func() { c.now = c.now.Add(15 * time.Minute) }()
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
		}, nil},
		"one running and held, its own not begun": {func(c *chaining) {
			b := c.board.ticket("FRG-20")
			b.StateType, b.DelegatedTo, b.BlockedByOpen = "started", "agent-1", []string{"FRG-21"}
			hold(b)
			c.board.rows["FRG-20"] = TicketRun{Stage: PhaseStageBuilding}
			c.add("FRG-21", "P3")
		}, nil},
		"none, the waiting ticket held": {func(c *chaining) { hold(c.board.ticket("FRG-10")) }, nil},
		"one a held ticket and another both wait on": {func(c *chaining) {
			hold(c.board.ticket("FRG-10"))
			c.waiting("FRG-11", "FRG-20")
		}, []string{"FRG-20"}},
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
		"none, the ticket taken back and its run still queued": {func(c *chaining) {
			c.board.ticket("FRG-10").DelegatedTo = ""
			c.marks.marks["FRG-10"] = BlockerStart{Owner: true}
			c.add("FRG-12", "P3", "FRG-10")
		}, nil},
		"none, the waiting ticket closed": {func(c *chaining) { c.board.ticket("FRG-10").StateType = "canceled" }, nil},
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
			if n := strings.Count(strings.Join(c.marks.writes, ","), "owner FRG-20"); n != 1 {
				t.Errorf("mark writes = %v, want the taking back recorded once", c.marks.writes)
			}
		})
	}
}

// TestPollNeverStartsWhatTheOwnerHandedOverAndTookBack: the ticket had no run row
// yet when it was taken back, so only the record of who handed it over tells.
func TestPollNeverStartsWhatTheOwnerHandedOverAndTookBack(t *testing.T) {
	for name, handOver := range map[string]func(*testing.T, *chaining){
		"by START": func(t *testing.T, c *chaining) {
			c.board.ticket("FRG-20").Milestone = Milestone{ID: "P1", Name: "P1", SortOrder: 1}
			c.projects.listed[0].StartPhase, c.projects.listed[0].StartRequestedAt = "P1", phaseNow
			c.wantStarts(t, "FRG-20")
			c.projects.listed[0].StartPhase, c.projects.listed[0].StartRequestedAt = "", time.Time{}
		},
		"by START with the setting off": func(t *testing.T, c *chaining) {
			c.projects.listed[0].ClearBlockers = false
			c.board.ticket("FRG-20").Milestone = Milestone{ID: "P1", Name: "P1", SortOrder: 1}
			c.projects.listed[0].StartPhase, c.projects.listed[0].StartRequestedAt = "P1", phaseNow
			c.wantStarts(t, "FRG-20")
			c.projects.listed[0].StartPhase, c.projects.listed[0].StartRequestedAt = "", time.Time{}
			c.projects.listed[0].ClearBlockers = true
		},
		"by hand": func(t *testing.T, c *chaining) {
			c.board.ticket("FRG-20").DelegatedTo = "agent-1"
			c.wantStarts(t)
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newChaining()
			handOver(t, c)
			b := c.board.ticket("FRG-20")
			b.DelegatedTo, b.UpdatedAt = "", b.UpdatedAt.Add(time.Minute)
			c.wantStarts(t)
			c.wantStarts(t)
		})
	}
}

// TestPollRecordsAnOwnersHandOverOnce, and a record that cannot be written stops
// nothing the ticket waits on.
func TestPollRecordsAnOwnersHandOverOnce(t *testing.T) {
	c := newChaining()
	c.marks.ownerErr = errors.New("firestore unavailable")
	c.wantStarts(t, "FRG-20")
	c.marks.ownerErr, c.marks.writes = nil, nil
	c.wantStarts(t)
	c.wantStarts(t)
	if want := []string{"owner FRG-10"}; !slices.Equal(c.marks.writes, want) {
		t.Errorf("mark writes = %v, want %v", c.marks.writes, want)
	}
}

// TestPollIgnoresAReadOlderThanTheHandOver: another poll began it from a later
// change than the one this poll read.
func TestPollIgnoresAReadOlderThanTheHandOver(t *testing.T) {
	c := newChaining()
	c.marks.marks["FRG-20"] = BlockerStart{From: phaseNow.Add(time.Second), Confirmed: true}
	c.wantStarts(t)
	if got := c.marks.marks["FRG-20"]; got.Owner {
		t.Errorf("record = %+v, want it still the rule's own", got)
	}
}

func TestPollDoesNotStartAConfirmedBlockerReadBeforeItsHandOver(t *testing.T) {
	c := newChaining()
	c.marks.marks["FRG-20"] = BlockerStart{From: phaseNow, Confirmed: true}
	c.wantStarts(t)
	if len(c.marks.ruleWrites()) != 0 || c.marks.marks["FRG-20"].Owner {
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
		fail     failure
		readErr  error
		unlisted string
		edited   bool
		again    []string
		writes   []string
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
		"refused, and left out of the read-back": {fail: refused, unlisted: "FRG-20", again: []string{"FRG-20"},
			writes: []string{"begin FRG-20"}},
		"answered with a server error": {fail: gateway, again: []string{"FRG-20"},
			writes: []string{"begin FRG-20"}},
		"unanswered, the ticket changed since": {fail: lost, edited: true,
			writes: []string{"begin FRG-20"}},
	} {
		t.Run(name, func(t *testing.T) {
			c := newChaining()
			c.tick = time.Millisecond
			c.board.unlisted = tt.unlisted
			c.board.ticket("FRG-10").BlockedByOpen = []string{"FRG-20", "FRG-21"}
			c.add("FRG-21", "P3")
			c.board.ticket("FRG-20").Title = "[BE] a private title"
			c.board.ticket("FRG-20").Body = "a private body"
			c.board.fail["FRG-20"], c.board.readErr = tt.fail, tt.readErr
			c.wantStarts(t, "FRG-20", "FRG-21")
			if want := append(slices.Clone(tt.writes), "begin FRG-21", "confirm FRG-21"); !slices.Equal(c.marks.ruleWrites(), want) {
				t.Errorf("mark writes = %v, want %v", c.marks.ruleWrites(), want)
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
	for name, tt := range map[string]struct {
		change func(*chaining)
		want   []string
		writes []string
	}{
		"delegated": {func(*chaining) {}, []string{"FRG-20"}, []string{"owner FRG-10", "owner FRG-20", "confirm FRG-20"}},
		"START's delegation failing": {func(c *chaining) { c.board.fail["FRG-20"] = refused },
			[]string{"FRG-20"}, []string{"owner FRG-10", "owner FRG-20"}},
		"START failing before it": {func(c *chaining) {
			c.add("FRG-5", "P1")
			slices.Reverse(c.board.issues)
			c.board.fail["FRG-5"] = refused
		}, []string{"FRG-5"}, []string{"owner FRG-10", "owner FRG-5"}},
		"START's delegation landing unanswered": {func(c *chaining) { c.board.fail["FRG-20"] = lostLanded },
			[]string{"FRG-20"}, []string{"owner FRG-10", "owner FRG-20", "confirm FRG-20"}},
		"begun by the rule, never confirmed": {func(c *chaining) {
			c.marks.marks["FRG-20"] = BlockerStart{From: phaseNow}
		}, []string{"FRG-20"}, []string{"owner FRG-10", "owner FRG-20", "confirm FRG-20"}},
	} {
		t.Run(name, func(t *testing.T) {
			c := newChaining()
			c.board.ticket("FRG-20").Milestone = Milestone{ID: "P1", Name: "P1", SortOrder: 1}
			tt.change(c)
			c.projects.listed[0].StartPhase, c.projects.listed[0].StartRequestedAt = "P1", phaseNow
			c.wantStarts(t, tt.want...)
			if !slices.Equal(c.marks.writes, tt.writes) {
				t.Errorf("mark writes = %v, want %v", c.marks.writes, tt.writes)
			}
		})
	}
}

// TestStartDelegatesNothingItCannotRecord: the request stays pending, so the next
// poll carries it out.
func TestStartDelegatesNothingItCannotRecord(t *testing.T) {
	c := newChaining()
	c.board.ticket("FRG-20").Milestone = Milestone{ID: "P1", Name: "P1", SortOrder: 1}
	c.projects.listed[0].StartPhase, c.projects.listed[0].StartRequestedAt = "P1", phaseNow
	c.marks.ownerErr = errors.New("firestore unavailable")
	c.wantStarts(t)
	if len(c.projects.resolved) != 0 || !strings.Contains(c.logs.String(), "msg=phaseDelegationFailed") {
		t.Errorf("settled %v, want the request pending and the failure logged: %s", c.projects.resolved, c.logs)
	}
	c.marks.ownerErr = nil
	c.wantStarts(t, "FRG-20")
}

// starting is START covering two tickets, with nothing waiting beside them.
func starting() *chaining {
	c := newChaining()
	c.board.issues, c.board.rows = nil, map[string]TicketRun{}
	c.add("FRG-20", "P1")
	c.add("FRG-30", "P1")
	c.projects.listed[0].StartPhase, c.projects.listed[0].StartRequestedAt = "P1", c.now
	return c
}

func (c *chaining) takeBack(id string) {
	b := c.board.ticket(id)
	b.DelegatedTo, b.UpdatedAt = "", b.UpdatedAt.Add(time.Minute)
}

// TestAPendingStartLeavesWhatTheOwnerTookBack: START stopped at the second
// ticket, and the owner took the first back before the poll that carries the rest out.
func TestAPendingStartLeavesWhatTheOwnerTookBack(t *testing.T) {
	for name, on := range map[string]bool{"the setting on": true, "the setting off": false} {
		t.Run(name, func(t *testing.T) {
			c := starting()
			c.projects.listed[0].ClearBlockers = on
			c.board.fail["FRG-30"] = refused
			c.wantStarts(t, "FRG-20", "FRG-30")
			c.takeBack("FRG-20")
			delete(c.board.fail, "FRG-30")
			c.wantStarts(t, "FRG-30")
			if want := []string{"octo/widget:"}; !slices.Equal(c.projects.resolved, want) {
				t.Errorf("settled %q, want the request carried out", c.projects.resolved)
			}
			if !strings.Contains(c.logs.String(), "msg=phaseTicketSkipped ticket=FRG-20 repo=octo/widget reason=taken-back") {
				t.Errorf("logs = %s, want the skipped ticket named", c.logs)
			}

			// A new START covers it again.
			c.projects.listed[0].StartRequestedAt = c.now
			c.wantStarts(t, "FRG-20")
		})
	}
}

func TestStartLeavesATicketWhoseRunWaitsForADecision(t *testing.T) {
	c := starting()
	c.board.rows["FRG-20"] = TicketRun{Decision: true}
	c.wantStarts(t, "FRG-30")
	if got, want := c.snaps.got[0].Eligible, []string{"FRG-30"}; !slices.Equal(got, want) {
		t.Errorf("eligible = %v, want %v", got, want)
	}
}

func TestAPendingStartWithEveryTicketTakenBackIsSettled(t *testing.T) {
	c := starting()
	c.wantStarts(t, "FRG-20", "FRG-30")
	c.takeBack("FRG-20")
	c.takeBack("FRG-30")
	c.projects.resolved = nil // the first poll was cut before it settled the request
	c.wantStarts(t)
	if want := []string{"octo/widget:"}; !slices.Equal(c.projects.resolved, want) {
		t.Errorf("settled %q, want the request carried out", c.projects.resolved)
	}
}

func TestStartDelegatesNothingWhileTheRecordsAreUnread(t *testing.T) {
	c := starting()
	c.marks.readErr = errors.New("firestore unavailable")
	c.wantStarts(t)
	if len(c.projects.resolved) != 0 || !strings.Contains(c.logs.String(), "msg=phaseDelegationFailed") {
		t.Errorf("settled %q, want the request pending and the failure logged: %s", c.projects.resolved, c.logs)
	}
	c.marks.readErr = nil
	c.wantStarts(t, "FRG-20", "FRG-30")
}

// TestPollSaysOnceThatAnOwnersTicketIsNotStarted: the owner has to hand it over.
func TestPollSaysOnceThatAnOwnersTicketIsNotStarted(t *testing.T) {
	const words = "msg=blockerNotStarted ticket=FRG-20 repo=octo/widget reason=handed-over-before"
	c := newChaining()
	c.marks.marks["FRG-20"] = BlockerStart{Owner: true}
	c.projects.listed = append(c.projects.listed, PhaseProject{Repository: "octo/gadget", LinearProject: "Roadmap", ClearBlockers: true})
	c.repos = append(c.repos, "octo/gadget")
	c.waiting("FRG-11", "FRG-20").Labels = []string{"size:S", "repo:octo/gadget"}
	c.wantStarts(t)
	if n := strings.Count(c.logs.String(), words); n != 1 {
		t.Errorf("logged %d times, want once: %s", n, c.logs)
	}
	c.wantStarts(t)
	if strings.Contains(c.logs.String(), "blockerNotStarted") || !slices.Equal(c.marks.told, []string{"FRG-20"}) {
		t.Errorf("told %v, want nothing new said: %s", c.marks.told, c.logs)
	}
}

// TestPollSaysNothingOfAnOwnersTicketItWouldNotStartAnyway: the record is not what
// stops it.
func TestPollSaysNothingOfAnOwnersTicketItWouldNotStartAnyway(t *testing.T) {
	for name, change := range map[string]func(*chaining){
		"started by the poll": func(c *chaining) {
			c.marks.marks["FRG-20"] = BlockerStart{From: phaseNow, Confirmed: true}
		},
		"handed over":       func(c *chaining) { c.board.ticket("FRG-20").DelegatedTo = "agent-1" },
		"its run withdrawn": func(c *chaining) { c.board.rows["FRG-20"] = TicketRun{Ended: true} },
		"not the runner's":  func(c *chaining) { c.board.ticket("FRG-20").Title = "[OPS] rotate the key" },
	} {
		t.Run(name, func(t *testing.T) {
			c := newChaining()
			c.marks.marks["FRG-20"] = BlockerStart{Owner: true}
			change(c)
			c.wantStarts(t)
			if len(c.marks.told) != 0 || strings.Contains(c.logs.String(), "blockerNotStarted") {
				t.Errorf("told %v, want nothing said: %s", c.marks.told, c.logs)
			}
		})
	}
}

// TestPollCountsATicketTakenBackOnlyFromALaterRead: another poll's hand-over was
// under way when this poll read Linear, so an edit read then says nothing of it.
func TestPollCountsATicketTakenBackOnlyFromALaterRead(t *testing.T) {
	before, after := phaseNow.Add(-time.Second), phaseNow.Add(time.Second)
	for name, tt := range map[string]struct {
		start BlockerStart
		want  bool
	}{
		"read after it was begun":          {BlockerStart{BegunAt: before}, true},
		"read before it was begun":         {BlockerStart{BegunAt: after}, false},
		"read as it was begun":             {BlockerStart{BegunAt: phaseNow}, false},
		"read after it was confirmed":      {BlockerStart{BegunAt: before, Confirmed: true, ConfirmedAt: before}, true},
		"read between the two":             {BlockerStart{BegunAt: before, Confirmed: true, ConfirmedAt: after}, false},
		"read before one dropped and kept": {BlockerStart{Confirmed: true, ConfirmedAt: after}, false},
	} {
		t.Run(name, func(t *testing.T) {
			c := newChaining()
			tt.start.From = phaseNow.Add(-time.Minute)
			c.marks.marks["FRG-20"] = tt.start
			c.marks.unavailableToBegin = true
			c.wantStarts(t)
			if got := c.marks.marks["FRG-20"].Owner; got != tt.want {
				t.Errorf("the owner's = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestPollRecordsOwnersWithinATimeOfItsOwn: the tickets that block another are
// recorded first, since only those could be started later, and one left unrecorded
// is still the owner's in this poll.
func TestPollRecordsOwnersWithinATimeOfItsOwn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newChaining()
		c.board.issues, c.board.rows = nil, map[string]TicketRun{}
		for i := range 20 {
			c.waiting(fmt.Sprintf("FRG-%d", 100+i))
		}
		c.waiting("FRG-10", "FRG-20", "FRG-21")
		c.add("FRG-20", "P3").DelegatedTo = "agent-1"
		c.add("FRG-21", "P3")
		c.marks.slowOwner = 2 * time.Second
		began := time.Now()
		c.wantStarts(t, "FRG-21")
		if took := time.Since(began); took != blockerMarksTimeout {
			t.Errorf("the poll took %v, want it cut at %v", took, blockerMarksTimeout)
		}
		if len(c.marks.writes) == 0 || c.marks.writes[0] != "owner FRG-20" {
			t.Errorf("mark writes = %v, want the blocker recorded first", c.marks.writes)
		}
		if !strings.Contains(c.logs.String(), "msg=ticketOwnersNotAllRecorded tickets=15") || strings.Contains(c.logs.String(), "msg=ticketOwnerNotRecorded") {
			t.Errorf("logs = %s, want the 15 left told in one line", c.logs)
		}
		c.marks.slowOwner = 0
		c.wantStarts(t)
		for _, i := range c.board.issues {
			if i.ID != "FRG-21" && !c.marks.marks[i.ID].Owner {
				t.Errorf("%s was not recorded by the next poll", i.ID)
			}
		}
	})
}

// TestAStartedTicketBeginsItsChain: START over a ticket the rule had begun makes it
// the owner's, so its blockers start once what the rule began it for is gone.
func TestAStartedTicketBeginsItsChain(t *testing.T) {
	c := newChaining()
	b := c.board.ticket("FRG-20")
	b.Milestone, b.BlockedByOpen = Milestone{ID: "P1", Name: "P1", SortOrder: 1}, []string{"FRG-21"}
	c.add("FRG-21", "P3")
	c.marks.marks["FRG-20"] = BlockerStart{From: phaseNow}
	c.board.ticket("FRG-10").StateType = "canceled"
	c.projects.listed[0].StartPhase, c.projects.listed[0].StartRequestedAt = "P1", phaseNow
	c.wantStarts(t, "FRG-20")
	c.projects.listed[0].StartPhase, c.projects.listed[0].StartRequestedAt = "", time.Time{}
	c.admit()
	c.wantStarts(t, "FRG-21")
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
		}, []string{"FRG-9"}},
		"one of the phase a sibling repository runs": {func(c *chaining) {
			c.projects.listed = append(c.projects.listed, PhaseProject{Repository: "octo/gadget", LinearProject: "Roadmap", ClearBlockers: true})
			c.board.ticket("FRG-20").Labels = []string{"size:S", "repo:octo/gadget"}
			c.board.ticket("FRG-20").Milestone = Milestone{ID: "P1", Name: "P1", SortOrder: 1}
		}, []string{"FRG-9", "FRG-20", "FRG-100"}},
		"not one whose run ended": {func(c *chaining) { c.board.rows["FRG-20"] = TicketRun{Ended: true} }, []string{"FRG-9", "FRG-100"}},
		"not one taken back":      {func(c *chaining) { c.marks.marks["FRG-20"] = BlockerStart{From: phaseNow, Owner: true} }, []string{"FRG-9", "FRG-100"}},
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
	if want := [][]string{{"FRG-20", "FRG-11", "FRG-32", "FRG-10"}}; !reflect.DeepEqual(c.marks.reads, want) {
		t.Errorf("marks read = %v, want the delegated tickets and the blockers once", c.marks.reads)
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
	if want := []string{"begin FRG-20", "confirm FRG-20"}; !slices.Equal(c.marks.ruleWrites(), want) || c.marks.settleCtxErr != nil {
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
