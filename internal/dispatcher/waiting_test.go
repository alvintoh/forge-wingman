package dispatcher

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alvintoh/forge-wingman/internal/runner"
)

const waitingPull = "https://github.com/octo/widget/pull/7"

// fakeAutoMerge is the owner's auto-merge settings, allowing the repositories named.
type fakeAutoMerge struct {
	on    []string
	err   error
	reads int
	// slow is how long a read takes.
	slow time.Duration
}

func (f *fakeAutoMerge) AutoMergeAllowed(context.Context) (func(string) bool, error) {
	f.reads++
	time.Sleep(f.slow)
	return func(repo string) bool { return slices.Contains(f.on, repo) }, f.err
}

// summaryBranches answers each pull request read with one summary.
type summaryBranches struct {
	fakeBranches
	summary PullSummary
	err     error
	asked   [][]PullRef
	// hangs makes the first read wait for its context to end.
	hangs bool
}

func (b *summaryBranches) PullSummaries(ctx context.Context, refs []PullRef) (map[PullRef]PullSummary, error) {
	b.asked = append(b.asked, refs)
	if b.hangs && len(b.asked) == 1 {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	out := map[PullRef]PullSummary{}
	for _, ref := range refs {
		out[ref] = b.summary
	}
	return out, b.err
}

// waitingPoll is chaining's project, a ticket of P1 waiting on a blocker of P3, with
// the pull requests a poll reads; a test changes one part of it.
type waitingPoll struct {
	*chaining
	open      fakeOpenPRs
	closed    *fakePullRequests
	branches  *summaryBranches
	autoMerge *fakeAutoMerge
}

func newWaiting() *waitingPoll {
	return &waitingPoll{
		chaining:  newChaining(),
		open:      fakeOpenPRs{pulls: map[string][]ClosedPR{}},
		closed:    &fakePullRequests{closed: map[string][]ClosedPR{}},
		branches:  &summaryBranches{summary: PullSummary{State: PullStateOpen, AutoMergeRequested: true}},
		autoMerge: &fakeAutoMerge{on: []string{"octo/widget"}},
	}
}

func (w *waitingPoll) blocker() *Issue { return w.board.ticket("FRG-20") }

// opened gives the blocker an ended run whose pull request is open.
func (w *waitingPoll) opened(change func(*TicketRun, *ClosedPR)) {
	run := TicketRun{Ended: true, PullURL: waitingPull}
	pr := ClosedPR{Number: 7, Title: "feat: FRG-20 a thing", URL: waitingPull}
	change(&run, &pr)
	w.blocker().StateType = "started"
	w.board.rows["FRG-20"] = run
	w.open.pulls["octo/widget"] = append(w.open.pulls["octo/widget"], pr)
}

// secondRepository lists octo/gadget under the same Linear project.
func (w *waitingPoll) secondRepository() {
	w.projects.listed = append(w.projects.listed, PhaseProject{Repository: "octo/gadget", LinearProject: "Roadmap", ClearBlockers: true})
	w.repos = append(w.repos, "octo/gadget")
}

// poll runs one poll and returns each project's snapshot.
func (w *waitingPoll) poll(t *testing.T) []PhaseSnapshot {
	t.Helper()
	d := w.deps()
	d.OpenPRs, d.PullRequests, d.Branches = w.open, w.closed, w.branches
	d.ProjectPhases.AutoMerge = w.autoMerge
	d.ProjectPhases.Closures = &fakeClosures{}
	// The rewrite measurement fails the poll on closed pull requests it cannot read.
	if _, err := Poll(context.Background(), d, Config{Repos: w.repos}); err != nil && w.closed.closedErr == nil {
		t.Fatal(err)
	}
	return w.snaps.got
}

// on is the entry of the waiting ticket whose blocker is id, for reason.
func on(id string, reason WaitingReason, needsMe bool) WaitingTicket {
	return WaitingTicket{ID: "FRG-10", Title: "[BE] FRG-10", BlockerID: id, BlockerTitle: "[BE] " + id, Reason: reason, NeedsMe: needsMe}
}

func TestPollSaysWhyATicketWaits(t *testing.T) {
	elsewhere := func(w *waitingPoll, state string) {
		w.board.issues = slices.DeleteFunc(w.board.issues, func(i Issue) bool { return i.ID == "FRG-20" })
		w.board.ticket("FRG-10").BlockerStates = map[string]string{"FRG-20": state}
		w.board.ticket("FRG-10").BlockerTitles = map[string]string{"FRG-20": "[BE] FRG-20"}
	}
	state := func(s string) func(*waitingPoll) { return func(w *waitingPoll) { w.blocker().StateType = s } }
	run := func(r TicketRun) func(*waitingPoll) { return func(w *waitingPoll) { w.board.rows["FRG-20"] = r } }
	merged := func(w *waitingPoll) {
		w.closed.closed["octo/widget"] = []ClosedPR{{Number: 7, Title: "feat: FRG-20 a thing", URL: waitingPull, MergedAt: phaseNow}}
	}
	marked := func(change func(*waitingPoll)) func(*waitingPoll) {
		return func(w *waitingPoll) {
			w.opened(func(r *TicketRun, _ *ClosedPR) { r.AutoMerged = true })
			change(w)
		}
	}
	inPhase := func(w *waitingPoll) { w.blocker().Milestone = Milestone{ID: "P1", Name: "P1", SortOrder: 1} }
	byHand := func(reason WaitingReason, needsMe bool) WaitingTicket {
		e := on("FRG-20", reason, needsMe)
		e.Title = "[OPS] FRG-10"
		return e
	}
	held := func(w *waitingPoll) { w.blocker().Labels = append(w.blocker().Labels, "Wingman:Hold") }
	both := func(changes ...func(*waitingPoll)) func(*waitingPoll) {
		return func(w *waitingPoll) {
			for _, c := range changes {
				c(w)
			}
		}
	}
	none := func(*waitingPoll) {}
	stopped := TicketRun{Ended: true, Retryable: true, UpdatedAt: phaseNow}
	is := func(reason WaitingReason, needsMe bool) WaitingTicket { return on("FRG-20", reason, needsMe) }
	staged := func(stage string) WaitingTicket {
		e := is(WaitingRunning, false)
		e.Stage = stage
		return e
	}
	queued := func(phase string) WaitingTicket {
		e := is(WaitingQueued, false)
		e.Phase = phase
		return e
	}
	for name, tt := range map[string]struct {
		change func(*waitingPoll)
		want   WaitingTicket
	}{
		"a run planning":                            {run(TicketRun{Stage: PhaseStagePlanning}), staged("planning")},
		"a run building":                            {run(TicketRun{Stage: PhaseStageBuilding}), staged("building")},
		"a claimed run between its reservations":    {run(TicketRun{}), staged("building")},
		"a run building over a draft it opened":     {both(func(w *waitingPoll) { w.opened(func(_ *TicketRun, p *ClosedPR) { p.Draft = true }) }, run(TicketRun{Stage: PhaseStageBuilding})), staged("building")},
		"a held ticket whose run is under way":      {both(held, run(TicketRun{Stage: PhaseStageBuilding})), staged("building")},
		"a run queued in a phase":                   {run(TicketRun{Queued: true}), queued("P3")},
		"a run queued in no phase":                  {both(func(w *waitingPoll) { w.blocker().Milestone = Milestone{} }, run(TicketRun{Queued: true})), queued("")},
		"a run a later poll requeues":               {run(TicketRun{Ended: true, Requeues: true}), queued("P3")},
		"a ticket handed over and not yet admitted": {func(w *waitingPoll) { w.blocker().DelegatedTo = "agent-1" }, queued("P3")},
		"a queued run held by the owner":            {both(held, run(TicketRun{Queued: true})), is(WaitingHeld, true)},
		"a run waiting for an answer":               {both(held, run(TicketRun{Decision: true})), is(WaitingDecision, true)},
		"a run that stopped":                        {both(state("started"), run(stopped)), is(WaitingStopped, true)},
		"a run the inbox does not list":             {both(state("started"), run(TicketRun{Ended: true, UpdatedAt: phaseNow})), is(WaitingByHand, true)},
		"a run stopped too long ago for the inbox": {run(TicketRun{Ended: true, Retryable: true, UpdatedAt: phaseNow.Add(-runner.TrailingWindow)}),
			is(WaitingByHand, true)},
		"a run that stopped, its pulls unread":      {both(run(stopped), func(w *waitingPoll) { w.open.err = errors.New("502") }), is(WaitingStopped, true)},
		"a pull request closed without merging":     {run(TicketRun{Ended: true, PullURL: waitingPull}), is(WaitingByHand, true)},
		"a ready pull request":                      {func(w *waitingPoll) { w.opened(func(*TicketRun, *ClosedPR) {}) }, is(WaitingMerge, true)},
		"a ready one whose title leaves out the id": {func(w *waitingPoll) { w.opened(func(_ *TicketRun, p *ClosedPR) { p.Title = "feat: a thing" }) }, is(WaitingMerge, true)},
		"a draft":                                         {func(w *waitingPoll) { w.opened(func(_ *TicketRun, p *ClosedPR) { p.Draft = true }) }, is(WaitingDraft, true)},
		"a pull request opened by hand":                   {both(func(w *waitingPoll) { w.opened(func(*TicketRun, *ClosedPR) {}) }, func(w *waitingPoll) { delete(w.board.rows, "FRG-20") }), is(WaitingMerge, true)},
		"a pull request merging by itself":                {marked(none), is(WaitingMerging, false)},
		"one marked, its review still running":            {marked(func(w *waitingPoll) { w.branches.summary = PullSummary{State: PullStateOpen, ReviewRunning: true} }), is(WaitingMerging, false)},
		"one marked, its request withdrawn":               {marked(func(w *waitingPoll) { w.branches.summary.AutoMergeRequested = false }), is(WaitingMerge, true)},
		"one marked, in conflict":                         {marked(func(w *waitingPoll) { w.branches.summary.MergeState = MergeStateConflicting }), is(WaitingMerge, true)},
		"one marked, a required check failed":             {marked(func(w *waitingPoll) { w.branches.summary.MergeCheckFailed = true }), is(WaitingMerge, true)},
		"one marked, the settings not allowing it":        {marked(func(w *waitingPoll) { w.autoMerge.on = nil }), is(WaitingMerge, true)},
		"one marked, the settings unread":                 {marked(func(w *waitingPoll) { w.autoMerge.err = errors.New("firestore unavailable") }), is(WaitingMerge, true)},
		"one marked, merged since it was listed":          {marked(func(w *waitingPoll) { w.branches.summary.State = PullStateMerged }), is(WaitingMerged, true)},
		"one marked, closed since it was listed":          {marked(func(w *waitingPoll) { w.branches.summary.State = PullStateClosed }), is(WaitingByHand, true)},
		"one not started, an earlier pull request merged": {merged, is(WaitingNotStarted, false)},
		"one not started, a pull request of its own open": {func(w *waitingPoll) {
			w.opened(func(*TicketRun, *ClosedPR) {})
			w.blocker().StateType = "unstarted"
			delete(w.board.rows, "FRG-20")
		}, is(WaitingMerge, true)},
		"one in triage": {state("triage"), is(WaitingByHand, true)},
		"one in triage, an earlier pull request merged": {both(state("triage"), merged), is(WaitingByHand, true)},
		"one marked, its state unread":                  {marked(func(w *waitingPoll) { w.branches.err = errors.New("502") }), is(WaitingUnknown, false)},
		"a pull request that merged":                    {both(state("started"), run(TicketRun{Ended: true, PullURL: waitingPull}), merged), is(WaitingMerged, true)},
		"one that merged long ago":                      {both(state("started"), run(TicketRun{Ended: true, PullURL: waitingPull, Merged: true})), is(WaitingMerged, true)},
		"one that merged with no run":                   {both(state("started"), merged), is(WaitingMerged, true)},
		"one merged and a second open":                  {both(merged, func(w *waitingPoll) { w.opened(func(*TicketRun, *ClosedPR) {}) }), is(WaitingMerge, true)},
		"one merged and held":                           {both(held, run(TicketRun{Ended: true, PullURL: waitingPull}), merged), is(WaitingMerged, true)},
		"a started ticket with no run":                  {state("started"), is(WaitingInProgress, false)},
		"a started one marked held":                     {both(held, state("started")), is(WaitingInProgress, false)},
		"a started one, its pulls unread":               {both(state("started"), func(w *waitingPoll) { w.open.err = errors.New("502") }), is(WaitingUnknown, false)},
		"a run's pull request, the open ones unread":    {both(run(TicketRun{Ended: true, PullURL: waitingPull}), func(w *waitingPoll) { w.open.err = errors.New("502") }), is(WaitingUnknown, false)},
		"a run's pull request, the closed ones unread": {both(run(TicketRun{Ended: true, PullURL: waitingPull}),
			func(w *waitingPoll) { w.closed.closedErr = errors.New("502") }), is(WaitingUnknown, false)},
		"a run's pull request in a repository not read": {run(TicketRun{Ended: true, PullURL: "https://github.com/octo/moved/pull/7"}), is(WaitingUnknown, false)},
		"a ticket not started":                          {none, is(WaitingNotStarted, false)},
		"one the project stopped":                       {func(w *waitingPoll) { w.projects.listed[0].Paused = true }, is(WaitingNotStarted, false)},
		"one START takes, its ticket not handed over": {func(w *waitingPoll) {
			w.board.ticket("FRG-10").DelegatedTo = ""
			delete(w.board.rows, "FRG-10")
		}, is(WaitingNotStarted, false)},
		"one of the phase, its ticket not for a run": {func(w *waitingPoll) {
			w.waitingByHand()
			w.blocker().Milestone = Milestone{ID: "P1", Name: "P1", SortOrder: 1}
		}, WaitingTicket{ID: "FRG-10", Title: "[OPS] FRG-10", BlockerID: "FRG-20", BlockerTitle: "[BE] FRG-20", Reason: WaitingNotStarted}},
		"one of a later phase nothing hands over": {func(w *waitingPoll) { w.waitingByHand() },
			WaitingTicket{ID: "FRG-10", Title: "[OPS] FRG-10", BlockerID: "FRG-20", BlockerTitle: "[BE] FRG-20", Reason: WaitingByHand, NeedsMe: true}},
		"one the owner took back":             {func(w *waitingPoll) { w.marks.marks["FRG-20"] = BlockerStart{Owner: true} }, is(WaitingByHand, true)},
		"one not started, the records unread": {func(w *waitingPoll) { w.marks.readErr = errors.New("firestore unavailable") }, is(WaitingUnknown, false)},
		"one not started, the setting off":    {func(w *waitingPoll) { w.projects.listed[0].ClearBlockers = false }, is(WaitingNotStarted, true)},
		"one a start of a later phase would take": {func(w *waitingPoll) {
			w.waitingByHand()
			w.add("FRG-40", "P2", "FRG-20")
		}, WaitingTicket{ID: "FRG-10", Title: "[OPS] FRG-10", BlockerID: "FRG-20", BlockerTitle: "[BE] FRG-20", Reason: WaitingByHand, NeedsMe: true}},
		"a ready pull request beside a draft": {both(state("started"), func(w *waitingPoll) {
			w.open.pulls["octo/widget"] = []ClosedPR{{Number: 7, Title: "FRG-20", URL: waitingPull, Draft: true}, {Number: 8, Title: "FRG-20", URL: waitingPull + "8"}}
		}), is(WaitingMerge, true)},
		"one marked and closed, another open": {func(w *waitingPoll) {
			w.opened(func(r *TicketRun, p *ClosedPR) { r.AutoMerged, p.Number, p.URL = true, 8, waitingPull+"8" })
		}, is(WaitingMerge, true)},
		"a started one, another project's pulls unread": {both(state("started"), func(w *waitingPoll) {
			w.projects.listed = append(w.projects.listed, PhaseProject{Repository: "octo/gadget", LinearProject: "Elsewhere"})
			w.repos = append(w.repos, "octo/gadget")
			w.blocker().Labels = nil
			w.open.err, w.open.failOnly = errors.New("502"), "octo/gadget"
		}), is(WaitingInProgress, false)},
		"a ticket of the phase reopened after its run": {both(func(w *waitingPoll) {
			w.blocker().Milestone = Milestone{ID: "P1", Name: "P1", SortOrder: 1}
		}, run(TicketRun{Ended: true, SetAside: true})), is(WaitingByHand, true)},
		"one of the phase the owner took back": {both(inPhase, func(w *waitingPoll) {
			w.marks.marks["FRG-20"] = BlockerStart{Owner: true}
		}), is(WaitingByHand, true)},
		"one a poll sees taken back": {func(w *waitingPoll) {
			w.marks.marks["FRG-20"] = BlockerStart{From: w.blocker().UpdatedAt.Add(-time.Minute), Confirmed: true}
		}, is(WaitingByHand, true)},
		"one just handed over, the read not showing it": {func(w *waitingPoll) {
			w.marks.marks["FRG-20"] = BlockerStart{From: w.blocker().UpdatedAt, Confirmed: true}
		}, queued("P3")},
		"one the owner took back, nothing running": {both(inPhase, func(w *waitingPoll) {
			w.waitingByHand()
			w.marks.marks["FRG-20"] = BlockerStart{Owner: true}
		}), byHand(WaitingNotStarted, false)},
		"one of the phase reopened after its run, nothing running": {both(inPhase, func(w *waitingPoll) {
			w.waitingByHand()
		}, run(TicketRun{Ended: true, SetAside: true})), byHand(WaitingByHand, true)},
		"one labelled for a repository of another project, the setting off": {func(w *waitingPoll) {
			w.projects.listed = append(w.projects.listed, PhaseProject{Repository: "octo/gadget", LinearProject: "Elsewhere"})
			w.repos = append(w.repos, "octo/gadget")
			w.projects.listed[0].ClearBlockers = false
			w.blocker().Labels = []string{"size:S", "repo:octo/gadget"}
		}, is(WaitingByHand, true)},
		"one its held ticket pauses": {func(w *waitingPoll) {
			w.board.ticket("FRG-10").Labels = append(w.board.ticket("FRG-10").Labels, "wingman:hold")
		}, is(WaitingByHand, true)},
		"one of the phase its held ticket pauses": {both(inPhase, func(w *waitingPoll) {
			w.board.ticket("FRG-10").Labels = append(w.board.ticket("FRG-10").Labels, "wingman:hold")
		}), is(WaitingByHand, true)},
		"one its held ticket pauses, another ticket waiting on it": {func(w *waitingPoll) {
			w.board.ticket("FRG-10").Labels = append(w.board.ticket("FRG-10").Labels, "wingman:hold")
			w.waiting("FRG-41", "FRG-20")
			w.board.ticket("FRG-41").Milestone = Milestone{ID: "P2", Name: "P2", SortOrder: 2}
		}, is(WaitingNotStarted, false)},
		"one of a later phase, its ticket not handed over while the phase runs": {func(w *waitingPoll) {
			w.board.ticket("FRG-10").DelegatedTo = ""
			delete(w.board.rows, "FRG-10")
			w.waiting("FRG-41")
		}, is(WaitingByHand, true)},
		"one of the phase nobody handed over while the phase runs": {both(inPhase, func(w *waitingPoll) {
			w.waitingByHand()
			w.add("FRG-41", "P1").StateType = "started"
			w.board.rows["FRG-41"] = TicketRun{Stage: PhaseStageBuilding}
		}), byHand(WaitingByHand, true)},
		"one reopened after its run, the setting off": {both(run(TicketRun{Ended: true, SetAside: true}), func(w *waitingPoll) {
			w.projects.listed[0].ClearBlockers = false
		}), is(WaitingByHand, true)},
		"one held":                  {held, is(WaitingHeld, true)},
		"one held, the setting off": {both(held, func(w *waitingPoll) { w.projects.listed[0].ClearBlockers = false }), is(WaitingHeld, true)},
		"one no run can build":      {func(w *waitingPoll) { w.blocker().Labels = []string{"size:XL", "repo:octo/widget"} }, is(WaitingByHand, true)},
		"one no run can build, the setting off": {func(w *waitingPoll) {
			w.blocker().Labels = []string{"size:S"}
			w.projects.listed[0].ClearBlockers = false
		}, is(WaitingByHand, true)},
		"one handed over that no run can build":      {func(w *waitingPoll) { w.blocker().Labels, w.blocker().DelegatedTo = nil, "agent-1" }, is(WaitingByHand, true)},
		"a duplicate still linked":                   {state(stateTypeDuplicate), is(WaitingByHand, true)},
		"a ticket reopened after its run, begun":     {both(state("started"), run(TicketRun{Ended: true, SetAside: true})), is(WaitingInProgress, false)},
		"a ticket reopened after its run":            {run(TicketRun{Ended: true, SetAside: true}), is(WaitingByHand, true)},
		"one reopened after its pull request closed": {both(state("started"), run(TicketRun{Ended: true, SetAside: true, PullURL: waitingPull})), is(WaitingInProgress, false)},
		"one reopened after its merge":               {both(run(TicketRun{Ended: true, SetAside: true, PullURL: waitingPull}), merged), is(WaitingMerged, true)},
		"one in another project":                     {func(w *waitingPoll) { elsewhere(w, "backlog") }, is(WaitingOtherProject, true)},
		"one in another project, started":            {func(w *waitingPoll) { elsewhere(w, "started") }, is(WaitingInProgress, false)},
		"one in another project, running": {both(func(w *waitingPoll) { elsewhere(w, "started") },
			run(TicketRun{Stage: PhaseStageBuilding})), staged("building")},
		"one in another project, its state unread": {func(w *waitingPoll) { elsewhere(w, "") }, is(WaitingUnknown, false)},
		"one in another listed project": {func(w *waitingPoll) {
			w.projects.listed = append(w.projects.listed, PhaseProject{Repository: "octo/gadget", LinearProject: "Elsewhere", ClearBlockers: true})
			w.repos = append(w.repos, "octo/gadget")
			w.blocker().Project, w.blocker().Labels = "Elsewhere", []string{"size:S", "repo:octo/gadget"}
		}, is(WaitingOtherProject, true)},
		"one with no title": {func(w *waitingPoll) {
			elsewhere(w, "backlog")
			w.board.ticket("FRG-10").BlockerTitles = nil
		}, WaitingTicket{ID: "FRG-10", Title: "[BE] FRG-10", BlockerID: "FRG-20", BlockerTitle: "FRG-20", Reason: WaitingOtherProject, NeedsMe: true}},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWaiting()
			tt.change(w)
			got := w.poll(t)[0]
			if want := []WaitingTicket{tt.want}; !slices.Equal(got.Waiting, want) {
				t.Errorf("waiting = %+v\nwant      %+v\nlogs:\n%s", got.Waiting, want, w.logs)
			}
		})
	}
}

// waitingByHand makes the waiting ticket one nobody hands over.
func (w *waitingPoll) waitingByHand() {
	i := w.board.ticket("FRG-10")
	i.Title, i.DelegatedTo = "[OPS] FRG-10", ""
	delete(w.board.rows, "FRG-10")
}

func TestABlockerNotStartedBecauseItIsTheOwnersNeedsTheOwner(t *testing.T) {
	w := newWaiting()
	w.marks.marks["FRG-20"] = BlockerStart{Owner: true}
	got := w.poll(t)[0].Waiting
	if want := []WaitingTicket{on("FRG-20", WaitingByHand, true)}; !slices.Equal(got, want) {
		t.Errorf("waiting = %+v, want %+v", got, want)
	}
	if !strings.Contains(w.logs.String(), "msg=blockerNotStarted ticket=FRG-20 repo=octo/widget reason="+notStartedHandedOver) {
		t.Errorf("the poll did not say it leaves the blocker to the owner:\n%s", w.logs)
	}
}

// TestAnEligibleBlockerReadsAsStartedByStart ties the row to the list a start takes.
func TestAnEligibleBlockerReadsAsStartedByStart(t *testing.T) {
	for name, tt := range map[string]struct {
		change func(*waitingPoll)
		want   WaitingReason
	}{
		"the owner's":          {func(*waitingPoll) {}, WaitingNotStarted},
		"the records unread":   {func(w *waitingPoll) { w.marks.readErr = errors.New("firestore unavailable") }, WaitingNotStarted},
		"while the phase runs": {func(w *waitingPoll) { w.waiting("FRG-41") }, WaitingByHand},
		"in the other repository": {func(w *waitingPoll) {
			w.secondRepository()
			w.blocker().Labels = []string{"size:S", "repo:octo/gadget"}
		}, WaitingNotStarted},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWaiting()
			w.waitingByHand()
			w.blocker().Milestone = Milestone{ID: "P1", Name: "P1", SortOrder: 1}
			w.marks.marks["FRG-20"] = BlockerStart{Owner: true}
			tt.change(w)
			snaps := w.poll(t)
			if got := snaps[0].Waiting; len(got) != 1 || got[0].Reason != tt.want {
				t.Errorf("waiting = %+v, want %s", got, tt.want)
			}
			if !slices.ContainsFunc(snaps, func(s PhaseSnapshot) bool { return slices.Contains(s.Eligible, "FRG-20") }) {
				t.Error("the blocker is not listed as eligible")
			}
		})
	}
}

func TestAStartOfTheOtherRepositoryBringsItsBlockers(t *testing.T) {
	w := newWaiting()
	w.secondRepository()
	w.waitingByHand()
	w.blocker().Labels = []string{"size:S", "repo:octo/gadget"}
	w.add("FRG-42", "P1", "FRG-20").Labels = []string{"size:S", "repo:octo/gadget"}
	got := w.poll(t)[0].Waiting
	if len(got) != 2 || got[0].Reason != WaitingNotStarted || got[1].Reason != WaitingNotStarted {
		t.Errorf("waiting = %+v, want both rows not started", got)
	}
}

func TestReadsOfWhyATicketWaitsShareOneTimeLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWaiting()
		w.opened(func(r *TicketRun, _ *ClosedPR) { r.AutoMerged = true })
		w.autoMerge.slow = waitingReadTimeout - time.Second
		w.branches.hangs = true
		began := time.Now()
		got := w.poll(t)[0].Waiting
		if took := time.Since(began); took != waitingReadTimeout {
			t.Errorf("the poll took %v, want it cut at %v", took, waitingReadTimeout)
		}
		if want := []WaitingTicket{on("FRG-20", WaitingUnknown, false)}; !slices.Equal(got, want) {
			t.Errorf("waiting = %+v, want %+v", got, want)
		}
	})
}

func TestMergesItselfNeedsTheMarkAndTheSettings(t *testing.T) {
	merging := PullSummary{AutoMergeRequested: true, ReviewRunning: true}
	if !MergesItself(true, true, merging) || MergesItself(false, true, merging) || MergesItself(true, false, merging) {
		t.Error("want a pull request merging by itself only when marked and allowed")
	}
}

func TestPollListsEveryBlockedTicketOfThePhase(t *testing.T) {
	w := newWaiting()
	w.waiting("FRG-9", "FRG-20")
	w.add("FRG-11", "P1")
	w.add("FRG-12", "P1", "FRG-20").StateType = "completed"
	w.add("FRG-13", "P1", "FRG-20").StateType = stateTypeDuplicate
	w.add("FRG-14", "P2", "FRG-20")
	w.add("FRG-100", "P1", "FRG-20").StateType = "started"
	var got []string
	for _, e := range w.poll(t)[0].Waiting {
		got = append(got, e.ID)
	}
	if want := []string{"FRG-9", "FRG-10", "FRG-100"}; !slices.Equal(got, want) {
		t.Errorf("waiting = %v, want %v", got, want)
	}
}

func TestATicketShowsTheBlockerThatNeedsTheOwnerFirst(t *testing.T) {
	for name, tt := range map[string]struct {
		change func(*waitingPoll)
		want   WaitingTicket
	}{
		"the first that needs the owner": {func(w *waitingPoll) {
			w.board.rows["FRG-100"] = TicketRun{Decision: true}
			w.board.rows["FRG-30"] = TicketRun{Ended: true, Retryable: true, UpdatedAt: phaseNow}
		}, on("FRG-30", WaitingStopped, true)},
		"else the first by number": {func(*waitingPoll) {}, on("FRG-3", WaitingNotStarted, false)},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWaiting()
			w.board.ticket("FRG-10").BlockedByOpen = []string{"FRG-100", "FRG-30", "FRG-3"}
			for _, id := range []string{"FRG-100", "FRG-30", "FRG-3"} {
				w.add(id, "P3")
			}
			tt.change(w)
			if got := w.poll(t)[0].Waiting; !slices.Equal(got, []WaitingTicket{tt.want}) {
				t.Errorf("waiting = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestTicketsBlockingEachOtherBothWait(t *testing.T) {
	w := newWaiting()
	w.board.issues = nil
	w.waiting("FRG-1", "FRG-2")
	w.waiting("FRG-2", "FRG-1")
	want := []WaitingTicket{
		{ID: "FRG-1", Title: "[BE] FRG-1", BlockerID: "FRG-2", BlockerTitle: "[BE] FRG-2", Reason: WaitingQueued, Phase: "P1"},
		{ID: "FRG-2", Title: "[BE] FRG-2", BlockerID: "FRG-1", BlockerTitle: "[BE] FRG-1", Reason: WaitingQueued, Phase: "P1"},
	}
	if got := w.poll(t)[0].Waiting; !slices.Equal(got, want) {
		t.Errorf("waiting = %+v, want %+v", got, want)
	}
}

func TestTwoRepositoriesOnOneProjectAgreeOnWhatWaits(t *testing.T) {
	gadget := func(w *waitingPoll) { w.blocker().Labels = []string{"size:S", "repo:octo/gadget"} }
	run := func(w *waitingPoll) {
		w.board.rows["FRG-20"] = TicketRun{Ended: true, PullURL: waitingPull}
	}
	unread := func(repo string) func(*waitingPoll) {
		return func(w *waitingPoll) {
			w.blocker().StateType = "started"
			w.open.err, w.open.failOnly = errors.New("502"), repo
		}
	}
	for name, tt := range map[string]struct {
		change []func(*waitingPoll)
		want   []WaitingTicket
	}{
		"a blocker of the other repository": {[]func(*waitingPoll){gadget},
			[]WaitingTicket{on("FRG-20", WaitingNotStarted, false), on("FRG-20", WaitingNotStarted, false)}},
		"a blocker of the other repository, stopped": {[]func(*waitingPoll){gadget, func(w *waitingPoll) { w.projects.listed[1].Paused = true }},
			[]WaitingTicket{on("FRG-20", WaitingByHand, true), on("FRG-20", WaitingByHand, true)}},
		"its pull request": {[]func(*waitingPoll){gadget, func(w *waitingPoll) {
			w.open.pulls["octo/gadget"] = []ClosedPR{{Number: 3, Title: "FRG-20", Draft: true}}
		}}, []WaitingTicket{on("FRG-20", WaitingDraft, true), on("FRG-20", WaitingDraft, true)}},
		"its own repository unread": {[]func(*waitingPoll){gadget, unread("octo/gadget")},
			[]WaitingTicket{on("FRG-20", WaitingUnknown, false), on("FRG-20", WaitingUnknown, false)}},
		"the other repository unread": {[]func(*waitingPoll){gadget, unread("octo/widget")},
			[]WaitingTicket{on("FRG-20", WaitingInProgress, false), on("FRG-20", WaitingInProgress, false)}},
		"its run's pull request, its closed ones unread": {[]func(*waitingPoll){run, func(w *waitingPoll) {
			w.closed.closedErr, w.closed.failClosed = errors.New("502"), "octo/widget"
		}}, []WaitingTicket{on("FRG-20", WaitingUnknown, false), on("FRG-20", WaitingUnknown, false)}},
		"its run's pull request, the other closed ones unread": {[]func(*waitingPoll){run, func(w *waitingPoll) {
			w.closed.closedErr, w.closed.failClosed = errors.New("502"), "octo/gadget"
		}}, []WaitingTicket{on("FRG-20", WaitingByHand, true), on("FRG-20", WaitingByHand, true)}},
		"one naming no repository, one unread": {[]func(*waitingPoll){func(w *waitingPoll) { w.blocker().Labels = nil }, unread("octo/gadget")},
			[]WaitingTicket{on("FRG-20", WaitingUnknown, false), on("FRG-20", WaitingUnknown, false)}},
		"the setting off in one": {[]func(*waitingPoll){func(w *waitingPoll) { w.projects.listed[1].ClearBlockers = false }},
			[]WaitingTicket{on("FRG-20", WaitingByHand, true), on("FRG-20", WaitingNotStarted, true)}},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWaiting()
			w.secondRepository()
			for _, change := range tt.change {
				change(w)
			}
			var got []WaitingTicket
			for _, snap := range w.poll(t) {
				got = append(got, snap.Waiting...)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("waiting = %+v\nwant      %+v", got, tt.want)
			}
		})
	}
}

// TestSayingWhyReadsOnceAPoll pins its cost: no run read beside the phase's own,
// whatever the setting, and one read of the marked pull requests and the settings.
func TestSayingWhyReadsOnceAPoll(t *testing.T) {
	w := newWaiting()
	w.projects.listed[0].ClearBlockers = false
	w.board.ticket("FRG-10").BlockedByOpen = []string{"FRG-20", "OPS-7", ""}
	w.add("FRG-30", "P3", "FRG-31")
	w.add("FRG-12", "P1", "FRG-33").StateType = "completed"
	w.poll(t)
	if want := [][]string{{"FRG-10", "FRG-20", "OPS-7"}}; !reflect.DeepEqual(w.board.asked, want) {
		t.Errorf("run rows read = %v, want %v", w.board.asked, want)
	}
	if len(w.branches.asked) != 0 || w.autoMerge.reads != 0 {
		t.Errorf("read %v and the settings %d times, want neither with nothing marked", w.branches.asked, w.autoMerge.reads)
	}

	w.secondRepository()
	w.opened(func(r *TicketRun, _ *ClosedPR) { r.AutoMerged = true })
	w.waiting("FRG-11", "FRG-20")
	w.poll(t)
	if want := [][]PullRef{{{Repo: "octo/widget", Number: 7}}}; !reflect.DeepEqual(w.branches.asked, want) || w.autoMerge.reads != 1 {
		t.Errorf("read %v and the settings %d times, want %v and once", w.branches.asked, w.autoMerge.reads, want)
	}
}

func TestAnUnreadableProjectListsNothingWaiting(t *testing.T) {
	w := newWaiting()
	w.board.rowsErr = errors.New("firestore unavailable")
	if got := w.poll(t)[0]; !got.Unreadable || got.Waiting != nil {
		t.Errorf("snapshot = %+v, want it unreadable with nothing waiting", got)
	}
	w = newWaiting()
	w.projects.listed[0].ClearBlockers = false
	w.board.issues = slices.Clone(w.board.issues[:1])
	w.board.ticket("FRG-10").Milestone = Milestone{}
	if got := w.poll(t)[0]; len(got.Waiting) != 0 || len(w.board.asked) != 0 {
		t.Errorf("waiting = %+v having read %v, want nothing of a project with no phase", got.Waiting, w.board.asked)
	}
	w = newWaiting()
	w.board.ticket("FRG-10").BlockedByOpen = nil
	if got := w.poll(t)[0]; got.Waiting == nil || len(got.Waiting) != 0 {
		t.Errorf("waiting = %#v, want an empty list", got.Waiting)
	}
}
