package dispatcher

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
)

// TestPollWithdrawsAWaitingRunWhoseTicketClosed: a run queued for a ticket the
// owner has since completed is withdrawn at the poll's own moment, before the
// claim walk reads the queue.
func TestPollWithdrawsAWaitingRunWhoseTicketClosed(t *testing.T) {
	q := &fakeQueue{unclaimed: []string{"FRG-9"}}
	states := &fakeTicketStates{stateTypes: map[string]TicketState{"FRG-9": {StateType: stateTypeCompleted}}}
	d := pollDeps(fakeSource{}, q, &fakeWorkflow{})
	d.TicketStates = states
	if _, err := Poll(context.Background(), d, buildConfig); err != nil {
		t.Fatal(err)
	}
	if got := q.withdrawn; len(got) != 1 || got["FRG-9"] != stateTypeCompleted {
		t.Fatalf("withdrawn = %v, want the queued run of a completed ticket", got)
	}
	if !q.withdrawAt.Equal(pollAt) {
		t.Fatalf("withdrawn at %v, want the poll's own moment %v", q.withdrawAt, pollAt)
	}
}

// TestPollAsksAboutTheWaitingRunsAlone: only a run still waiting for a claim can
// be withdrawn, so a ticket whose run is claimed, waiting or settled is neither
// read nor touched, whatever its state.
func TestPollAsksAboutTheWaitingRunsAlone(t *testing.T) {
	q := &fakeQueue{unclaimed: []string{"FRG-1", "FRG-2"}}
	states := &fakeTicketStates{stateTypes: map[string]TicketState{
		"FRG-1": {StateType: "started", Delegated: true},
		"FRG-2": {StateType: stateTypeCanceled, Delegated: true},
		"FRG-3": {StateType: stateTypeCompleted, Delegated: true},
	}}
	d := pollDeps(fakeSource{}, q, &fakeWorkflow{})
	d.TicketStates = states
	if _, err := Poll(context.Background(), d, buildConfig); err != nil {
		t.Fatal(err)
	}
	if got := q.withdrawn; len(got) != 1 || got["FRG-2"] != stateTypeCanceled {
		t.Fatalf("withdrawn = %v, want only the canceled ticket's run", got)
	}
	if len(states.stateReads) != 1 || !slices.Equal(states.stateReads[0], []string{"FRG-1", "FRG-2"}) {
		t.Fatalf("state reads = %v, want the waiting runs alone", states.stateReads)
	}
}

// TestPollAsksLinearNothingWhenNoRunWaits: an empty queue costs no Linear read.
func TestPollAsksLinearNothingWhenNoRunWaits(t *testing.T) {
	q := &fakeQueue{}
	states := &fakeTicketStates{stateTypes: map[string]TicketState{"FRG-9": {StateType: stateTypeCompleted}}}
	d := pollDeps(fakeSource{}, q, &fakeWorkflow{})
	d.TicketStates = states
	if _, err := Poll(context.Background(), d, buildConfig); err != nil {
		t.Fatal(err)
	}
	if len(states.stateReads) != 0 || len(q.withdrawn) != 0 {
		t.Fatalf("state reads = %v, withdrawn = %v, want nothing asked of Linear for an empty queue",
			states.stateReads, q.withdrawn)
	}
}

// TestPollWithdrawsNothingWhenTheTicketReadFails (AC4): a Linear read that fails
// withdraws nothing on that poll, logs once, and never fails the poll itself.
func TestPollWithdrawsNothingWhenTheTicketReadFails(t *testing.T) {
	q := &fakeQueue{unclaimed: []string{"FRG-9"}}
	var logs bytes.Buffer
	d := pollDeps(fakeSource{}, q, &fakeWorkflow{})
	d.TicketStates = &fakeTicketStates{
		stateTypes:    map[string]TicketState{"FRG-9": {StateType: stateTypeCompleted}},
		stateTypesErr: errFirestore,
	}
	d.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	if _, err := Poll(context.Background(), d, buildConfig); err != nil {
		t.Fatalf("err = %v, want the poll to carry on without the read", err)
	}
	if len(q.withdrawn) != 0 {
		t.Fatalf("withdrawn = %v, want nothing withdrawn on a failed read", q.withdrawn)
	}
	if got := strings.Count(logs.String(), "msg=ticketStatesUnread"); got != 1 {
		t.Fatalf("log = %q, want one ticketStatesUnread", logs.String())
	}
	if !strings.Contains(logs.String(), `err="`+errFirestore.Error()+`"`) {
		t.Fatalf("log = %q, want the reason as its own field", logs.String())
	}
}

// TestPollWithdrawsNothingWhenTheWaitingRunsCannotBeRead (AC4): a store read that
// fails withdraws nothing and asks Linear nothing, so a closed or undelegated
// ticket is never inferred from a failed listing.
func TestPollWithdrawsNothingWhenTheWaitingRunsCannotBeRead(t *testing.T) {
	q := &fakeQueue{unclaimedErr: errFirestore}
	var logs bytes.Buffer
	states := &fakeTicketStates{}
	d := pollDeps(fakeSource{}, q, &fakeWorkflow{})
	d.TicketStates = states
	d.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	if _, err := Poll(context.Background(), d, buildConfig); err != nil {
		t.Fatalf("err = %v, want the poll to carry on without the listing", err)
	}
	if len(states.stateReads) != 0 || len(q.withdrawn) != 0 {
		t.Fatalf("state reads = %v, withdrawn = %v, want nothing withdrawn", states.stateReads, q.withdrawn)
	}
	if got := strings.Count(logs.String(), "msg=unclaimedTicketsUnread"); got != 1 {
		t.Fatalf("log = %q, want one unclaimedTicketsUnread", logs.String())
	}
}

// TestPollReportsAFailedWithdrawalWithoutFailingThePoll: a write that fails is
// logged and leaves the poll running, as every other store warning does.
func TestPollReportsAFailedWithdrawalWithoutFailingThePoll(t *testing.T) {
	q := &fakeQueue{unclaimed: []string{"FRG-9"}, withdrawErr: errFirestore}
	var logs bytes.Buffer
	d := pollDeps(fakeSource{}, q, &fakeWorkflow{})
	d.TicketStates = &fakeTicketStates{stateTypes: map[string]TicketState{"FRG-9": {StateType: stateTypeCompleted}}}
	d.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	if _, err := Poll(context.Background(), d, buildConfig); err != nil {
		t.Fatalf("err = %v, want the poll to carry on", err)
	}
	if got := strings.Count(logs.String(), "msg=runsNotWithdrawn"); got != 1 {
		t.Fatalf("log = %q, want one runsNotWithdrawn", logs.String())
	}
}

// TestPollRequeuesAWithdrawnRunWhoseTicketIsDelegatedAgain: Delegated lists only
// open tickets, so a withdrawn run's ticket among them was delegated and open
// again and its run goes back to the queue, while any other run already held is
// logged as already queued and left as it is (AC7).
func TestPollRequeuesAWithdrawnRunWhoseTicketIsDelegatedAgain(t *testing.T) {
	for name, tc := range map[string]struct {
		withdrawn    map[string]string
		wantReopened []string
		wantLog      string
		notLog       string
	}{
		"withdrawn":     {map[string]string{"FRG-18": stateTypeCompleted}, []string{"FRG-18"}, "withdrawnRunRequeued", "ticketAlreadyQueued"},
		"not withdrawn": {nil, nil, "ticketAlreadyQueued", "withdrawnRunRequeued"},
	} {
		t.Run(name, func(t *testing.T) {
			q := &fakeQueue{holds: map[string]bool{"FRG-18": true}, withdrawn: tc.withdrawn}
			var logged bytes.Buffer
			d := pollDeps(fakeSource{issues: []Issue{admitted("size:M", "repo:octo/scratch")}}, q, &fakeWorkflow{})
			d.Logger = slog.New(slog.NewTextHandler(&logged, nil))
			if _, err := Poll(context.Background(), d, buildConfig); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(q.reopened, tc.wantReopened) {
				t.Fatalf("reopened = %v, want %v", q.reopened, tc.wantReopened)
			}
			if !strings.Contains(logged.String(), tc.wantLog) || strings.Contains(logged.String(), tc.notLog) {
				t.Fatalf("log = %q, want %s and no %s", logged.String(), tc.wantLog, tc.notLog)
			}
		})
	}
}

// TestPollFailsWhenAReopenedTicketsRunCannotBeRequeued: the requeue's failure is
// the poll's, so the ticket is tried again next poll.
func TestPollFailsWhenAReopenedTicketsRunCannotBeRequeued(t *testing.T) {
	q := &fakeQueue{holds: map[string]bool{"FRG-18": true}, withdrawn: map[string]string{"FRG-18": stateTypeCompleted},
		reopenErr: errFirestore}
	d := pollDeps(fakeSource{issues: []Issue{admitted("size:M", "repo:octo/scratch")}}, q, &fakeWorkflow{})
	if _, err := Poll(context.Background(), d, buildConfig); !errors.Is(err, errFirestore) {
		t.Fatalf("err = %v, want the requeue's failure", err)
	}
}

// TestPollWithdrawsAWaitingRunWhoseTicketIsNoLongerDelegated: an open ticket
// delegated to nobody or to another agent withdraws its queued or planned run
// as undelegated, while one still delegated to the configured agent keeps its
// run (AC1).
func TestPollWithdrawsAWaitingRunWhoseTicketIsNoLongerDelegated(t *testing.T) {
	q := &fakeQueue{unclaimed: []string{"FRG-9", "FRG-10"}}
	states := &fakeTicketStates{stateTypes: map[string]TicketState{
		"FRG-9":  {StateType: "started", Delegated: false},
		"FRG-10": {StateType: "started", Delegated: true},
	}}
	d := pollDeps(fakeSource{}, q, &fakeWorkflow{})
	d.TicketStates = states
	if _, err := Poll(context.Background(), d, buildConfig); err != nil {
		t.Fatal(err)
	}
	if got := q.withdrawn; len(got) != 1 || got["FRG-9"] != "undelegated" {
		t.Fatalf("withdrawn = %v, want only the undelegated ticket's run", got)
	}
}

// TestPollWithdrawsNothingForATicketWithoutAStateType (AC4): a ticket the state
// read left out or returned without a state type withdraws nothing, while the
// other tickets of the same reply are still judged.
func TestPollWithdrawsNothingForATicketWithoutAStateType(t *testing.T) {
	q := &fakeQueue{unclaimed: []string{"FRG-1", "FRG-2", "FRG-3"}}
	states := &fakeTicketStates{stateTypes: map[string]TicketState{
		"FRG-1": {StateType: stateTypeCompleted},
		"FRG-2": {StateType: ""},
	}}
	d := pollDeps(fakeSource{}, q, &fakeWorkflow{})
	d.TicketStates = states
	if _, err := Poll(context.Background(), d, buildConfig); err != nil {
		t.Fatal(err)
	}
	if got := q.withdrawn; len(got) != 1 || got["FRG-1"] != stateTypeCompleted {
		t.Fatalf("withdrawn = %v, want only the ticket the reply gave a state to", got)
	}
}

// TestPollClaimsAWaitingRunOnlyWhileItsTicketMayStillBeDelegated: a run whose
// ticket is in neither the delegated issues nor the state read is held for a
// later poll, as is one whose withdrawal failed, while a ticket either read
// reports delegated keeps its run claimable.
func TestPollClaimsAWaitingRunOnlyWhileItsTicketMayStillBeDelegated(t *testing.T) {
	listed := []Issue{{ID: "FRG-1"}}
	open := func(delegated bool) map[string]TicketState {
		return map[string]TicketState{"FRG-1": {StateType: "started", Delegated: delegated}}
	}
	for name, tc := range map[string]struct {
		issues       []Issue
		states       fakeTicketStates
		unclaimedErr error
		withdrawErr  error
		claimed      bool
	}{
		"the state read fails":                       {states: fakeTicketStates{stateTypesErr: errFirestore}},
		"the waiting runs cannot be listed":          {unclaimedErr: errFirestore},
		"the reply carries no ticket":                {states: fakeTicketStates{stateTypes: map[string]TicketState{}}},
		"the reply carries no state type":            {states: fakeTicketStates{stateTypes: map[string]TicketState{"FRG-1": {}}}},
		"the withdrawal fails":                       {states: fakeTicketStates{stateTypes: open(false)}, withdrawErr: errFirestore},
		"the withdrawal fails for a listed ticket":   {issues: listed, states: fakeTicketStates{stateTypes: open(false)}, withdrawErr: errFirestore},
		"the state read fails for a listed ticket":   {issues: listed, states: fakeTicketStates{stateTypesErr: errFirestore}, claimed: true},
		"the reply leaves out a listed ticket":       {issues: listed, states: fakeTicketStates{stateTypes: map[string]TicketState{}}, claimed: true},
		"the ticket was delegated after the listing": {states: fakeTicketStates{stateTypes: open(true)}, claimed: true},
	} {
		t.Run(name, func(t *testing.T) {
			q := &fakeQueue{
				candidates:   []Candidate{{RunID: "FRG-1", Repo: "octo/scratch", Size: "M", Stage: StageBuild, Priority: 1}},
				unclaimedErr: tc.unclaimedErr, withdrawErr: tc.withdrawErr,
			}
			d, teller, holds := holdLabelDeps(q, tc.issues)
			d.TicketStates = &tc.states
			res, err := Poll(context.Background(), d, plannedConfig())
			if err != nil {
				t.Fatal(err)
			}
			if claimed := len(q.claimed) == 1; claimed != tc.claimed {
				t.Fatalf("claimed = %v, want %v", claimed, tc.claimed)
			}
			if len(q.withdrawn) != 0 {
				t.Fatalf("withdrawn = %v, want nothing withdrawn", q.withdrawn)
			}
			if tc.claimed {
				if len(res.Deferrals) != 0 || len(q.waitingOn) != 0 {
					t.Fatalf("deferrals = %+v, waiting on %v, want none", res.Deferrals, q.waitingOn)
				}
				return
			}
			if len(res.Deferrals) != 1 || res.Deferrals[0].Ceiling != "delegation-unread" {
				t.Fatalf("deferrals = %+v, want the run held on delegation-unread", res.Deferrals)
			}
			if q.waitingOn["FRG-1"] != "delegation-unread" {
				t.Fatalf("waiting on %v, want the hold recorded for the stuck notice", q.waitingOn)
			}
			if len(teller.calls) != 0 || len(holds.recorded) != 0 {
				t.Fatalf("told %+v, recorded %+v, want a failed read neither told nor counted", teller.calls, holds.recorded)
			}
		})
	}
}

func TestPollHoldsAnUnreadRunWhoseConditionCannotBeRecorded(t *testing.T) {
	q := &fakeQueue{candidates: []Candidate{{RunID: "FRG-1", Repo: "octo/scratch", Size: "M", Priority: 1}}, waitingOnErr: errFirestore}
	d := pollDeps(fakeSource{}, q, &fakeWorkflow{})
	d.TicketStates = &fakeTicketStates{stateTypesErr: errFirestore}
	res, err := Poll(context.Background(), d, buildConfig)
	if err != nil || len(q.claimed) != 0 || len(res.Deferrals) != 1 {
		t.Fatalf("claimed %v, deferrals %+v, err %v, want the run held and the poll unharmed", q.claimed, res.Deferrals, err)
	}
}
