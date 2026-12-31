package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/firestore"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
	"github.com/alvintoh/forge-wingman/internal/runner"
)

// TestWithdrawRunsWithdrawsOnlyTheRunsStillWaitingForAClaim: a run queued or
// planned for a closed ticket is withdrawn with its reason and the moment, and a
// run claimed, waiting, stopped or abandoned is left as it is (AC1, AC3).
func TestWithdrawRunsWithdrawsOnlyTheRunsStillWaitingForAClaim(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	prefix := fresh(fmt.Sprintf("withdraw-%d", time.Now().UnixNano()))
	id := func(name string) string { return prefix + "-" + name }
	rows := map[string]map[string]any{}
	rows["queued"] = map[string]any{stateField: stateQueued}
	rows["planned"] = map[string]any{stateField: statePlanned}
	rows["claimed"] = map[string]any{stateField: stateClaimed}
	rows["waiting"] = map[string]any{stateField: stateWaiting}
	rows["stopped"] = map[string]any{
		stateField:      stateStopped,
		outcomeField:    string(runner.OutcomeStopped),
		stopReasonField: string(runner.StopWaitingOnOwner),
	}
	rows["abandoned"] = map[string]any{stateField: stateAbandoned}
	reasons := map[string]string{}
	for name, row := range rows {
		row[ticketIDField] = id(name)
		row[updatedAtField] = queueAt
		reasons[id(name)] = "completed"
		seedRow(t, client, id(name), row)
	}
	var logged bytes.Buffer
	q = q.WithLogger(slog.New(slog.NewTextHandler(&logged, nil)))

	withdrawn, err := q.WithdrawRuns(ctx, reasons, queueAt.Add(time.Minute))
	if err != nil || withdrawn != 2 {
		t.Fatalf("withdrawn = %d, %v, want the queued and planned runs alone", withdrawn, err)
	}
	for _, name := range []string{"queued", "planned"} {
		row := readRow(t, client, id(name))
		if row[stateField] != stateWithdrawn {
			t.Errorf("%s run state = %v, want %v", name, row[stateField], stateWithdrawn)
		}
		if at, _ := row[updatedAtField].(time.Time); !at.Equal(queueAt.Add(time.Minute)) {
			t.Errorf("%s run updated at %v, want the moment it was withdrawn", name, at)
		}
		if at, _ := row[withdrawnAtField].(time.Time); !at.Equal(queueAt.Add(time.Minute)) {
			t.Errorf("%s run withdrawn at %v, want the poll's own moment", name, at)
		}
		if row[withdrawnReasonField] != "completed" {
			t.Errorf("%s run reason = %v, want the state type that closed the ticket", name, row[withdrawnReasonField])
		}
	}
	for _, name := range []string{"claimed", "waiting", "stopped", "abandoned"} {
		row := readRow(t, client, id(name))
		if row[stateField] != rows[name][stateField] {
			t.Errorf("%s run state = %v, want %v left as it was", name, row[stateField], rows[name][stateField])
		}
		if v, ok := row[withdrawnAtField]; ok {
			t.Errorf("%s run withdrawn at %v, want no withdrawal", name, v)
		}
	}
	if got := strings.Count(logged.String(), "msg=runWithdrawn"); got != 2 {
		t.Fatalf("log = %q, want one runWithdrawn per withdrawn run", logged.String())
	}
	for _, name := range []string{"queued", "planned"} {
		if !strings.Contains(logged.String(), "run="+id(name)) || !strings.Contains(logged.String(), "reason=completed") {
			t.Errorf("log = %q, want %s's run and reason as separate attributes", logged.String(), name)
		}
	}
	if withdrawn, err := q.WithdrawRuns(ctx, reasons, queueAt.Add(2*time.Minute)); err != nil || withdrawn != 0 {
		t.Fatalf("second poll withdrew %d, %v, want nothing written again", withdrawn, err)
	}
}

// TestUnclaimedTicketsListsOnlyTheRunsWaitingForAClaim: the read a poll asks
// Linear about names the queued and the planned, and no run that already moved
// on.
func TestUnclaimedTicketsListsOnlyTheRunsWaitingForAClaim(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	prefix := fresh(fmt.Sprintf("unclaimed-%d", time.Now().UnixNano()))
	id := func(name string) string { return prefix + "-" + name }
	rows := map[string]string{}
	rows["queued"] = stateQueued
	rows["planned"] = statePlanned
	rows["claimed"] = stateClaimed
	rows["waiting"] = stateWaiting
	rows["stopped"] = stateStopped
	rows["withdrawn"] = stateWithdrawn
	for name, state := range rows {
		seedRow(t, client, id(name), map[string]any{
			stateField:     state,
			ticketIDField:  id(name),
			updatedAtField: queueAt,
		})
	}
	tickets, err := q.UnclaimedTickets(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"queued", "planned"} {
		if !slices.Contains(tickets, id(name)) {
			t.Errorf("the %s run is not listed among the waiting runs", name)
		}
	}
	for _, name := range []string{"claimed", "waiting", "stopped", "withdrawn"} {
		if slices.Contains(tickets, id(name)) {
			t.Errorf("the %s run is listed among the waiting runs", name)
		}
	}
}

// TestRequeueClearsTheWithdrawnMarkers: the operator's requeue is the way back
// from a withdrawal, so the row must not keep saying why and when it was
// withdrawn.
func TestRequeueClearsTheWithdrawnMarkers(t *testing.T) {
	q, client := queue(t)
	id := fresh(fmt.Sprintf("withdrawn-requeue-%d", time.Now().UnixNano()))
	row := map[string]any{stateField: stateWithdrawn}
	row[withdrawnAtField] = queueAt
	row[withdrawnReasonField] = "completed"
	row[withdrawnStateField] = statePlanned
	row[reopenedAtField] = queueAt
	seedRow(t, client, id, row)

	if _, err := q.Requeue(context.Background(), id, queueAt.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	requeued := readRow(t, client, id)
	if requeued[stateField] != stateQueued {
		t.Fatalf("state = %v after a requeue, want %v", requeued[stateField], stateQueued)
	}
	if v, ok := requeued[withdrawnAtField]; ok {
		t.Fatalf("withdrawn at = %v after a requeue, want it cleared", v)
	}
	if v, ok := requeued[withdrawnReasonField]; ok {
		t.Fatalf("withdrawn reason = %v after a requeue, want it cleared", v)
	}
	if v, ok := requeued[withdrawnStateField]; ok {
		t.Fatalf("withdrawn state = %v after a requeue, want it cleared", v)
	}
	if v, ok := requeued[reopenedAtField]; ok {
		t.Fatalf("reopened at = %v after a requeue, want it cleared", v)
	}
}

// TestRequeueReopenedReturnsOnlyAWithdrawnRun: a withdrawn run goes back to the
// queue with the moment its ticket was found delegated and open again and its
// withdrawn markers cleared, and any other run is reported untouched (AC7).
func TestRequeueReopenedReturnsOnlyAWithdrawnRun(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	at := queueAt.Add(time.Minute)
	for name, tc := range map[string]struct {
		state, wantState string
		want             bool
	}{
		"withdrawn": {stateWithdrawn, stateQueued, true},
		"claimed":   {stateClaimed, stateClaimed, false},
	} {
		id := fresh(fmt.Sprintf("reopened-%s-%d", name, time.Now().UnixNano()))
		seedRow(t, client, id, map[string]any{
			stateField: tc.state, withdrawnAtField: queueAt, withdrawnReasonField: "completed",
		})
		requeued, err := q.RequeueReopened(ctx, id, at)
		if err != nil || requeued != tc.want {
			t.Fatalf("%s run: requeued = %v, %v, want %v", name, requeued, err, tc.want)
		}
		row := readRow(t, client, id)
		if row[stateField] != tc.wantState {
			t.Fatalf("%s run: state = %v, want %v", name, row[stateField], tc.wantState)
		}
		reopened, _ := row[reopenedAtField].(time.Time)
		if tc.want && (!reopened.Equal(at) || row[withdrawnReasonField] != nil) {
			t.Fatalf("%s run: reopened at %v, reason %v, want the moment recorded and the withdrawal cleared",
				name, reopened, row[withdrawnReasonField])
		}
		if !tc.want && !reopened.IsZero() {
			t.Fatalf("%s run: reopened at %v, want the row left as it was", name, reopened)
		}
	}
}

// TestExistsReportsAWithdrawnRun: admission tells a withdrawn run from any other
// held run by the read it already makes.
func TestExistsReportsAWithdrawnRun(t *testing.T) {
	q, client := queue(t)
	for name, tc := range map[string]struct {
		state               string
		exists, isWithdrawn bool
	}{
		"withdrawn": {stateWithdrawn, true, true},
		"queued":    {stateQueued, true, false},
		"absent":    {"", false, false},
	} {
		id := fresh(fmt.Sprintf("exists-%s-%d", name, time.Now().UnixNano()))
		if tc.state != "" {
			seedRow(t, client, id, map[string]any{stateField: tc.state})
		}
		exists, withdrawn, err := q.Exists(context.Background(), id)
		if err != nil || exists != tc.exists || withdrawn != tc.isWithdrawn {
			t.Fatalf("%s: exists %v, withdrawn %v, err %v", name, exists, withdrawn, err)
		}
	}
}

// TestRequeueAfterConflictLeavesAWithdrawnRunToAnOperator: the automatic requeue
// a rebase conflict asks for never returns a withdrawn run, which waits for the
// operator's own requeue or a new delegation.
func TestRequeueAfterConflictLeavesAWithdrawnRunToAnOperator(t *testing.T) {
	q, client := queue(t)
	id := fresh(fmt.Sprintf("withdrawn-conflict-%d", time.Now().UnixNano()))
	seedRow(t, client, id, map[string]any{stateField: stateWithdrawn})

	if _, err := q.RequeueAfterConflict(context.Background(), id, queueAt.Add(time.Minute), 2); !errors.Is(err, ErrRunWithdrawn) {
		t.Fatalf("err = %v, want the withdrawn run left to an operator", err)
	}
	if state := readRow(t, client, id)[stateField]; state != stateWithdrawn {
		t.Fatalf("state = %v, want the withdrawn run untouched", state)
	}
}

// pollClosedTickets is the state read a poll makes: the state types a test gives
// a ticket, every other ticket left out as one Linear did not return.
type pollClosedTickets struct {
	types map[string]dispatcher.TicketState
}

func (p pollClosedTickets) TicketStateTypes(_ context.Context, tickets []string) (map[string]dispatcher.TicketState, error) {
	out := make(map[string]dispatcher.TicketState, len(tickets))
	for _, ticket := range tickets {
		if state, ok := p.types[ticket]; ok {
			out[ticket] = state
		}
	}
	return out, nil
}

func (pollClosedTickets) StartTicket(context.Context, string) (string, error) { return "", nil }

func (pollClosedTickets) RestoreTicket(context.Context, string, string) error { return nil }

func (pollClosedTickets) HoldTicket(context.Context, string) error { return nil }

// TestAPollWithdrawsAQueuedRunWhoseTicketClosedBeforeClaimingIt: the withdrawal
// runs before the claim walk, so the poll that finds the closed ticket never
// dispatches the run, and its row records why and when (AC1).
func TestAPollWithdrawsAQueuedRunWhoseTicketClosedBeforeClaimingIt(t *testing.T) {
	q, client := queue(t)
	resetLedger(t, q.client, 1)
	id := pollCandidates(t, q, 1)[0]
	deps := pollReadDeps(q, 0)
	deps.TicketStates = pollClosedTickets{types: map[string]dispatcher.TicketState{id: {StateType: "completed"}}}

	res, err := dispatcher.Poll(context.Background(), deps, pollReadConfig())
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(res.Dispatched, id) {
		t.Fatalf("dispatched %v, want the withdrawn run never claimed", res.Dispatched)
	}
	row := readRow(t, client, id)
	if row[stateField] != stateWithdrawn {
		t.Fatalf("state = %v, want %v", row[stateField], stateWithdrawn)
	}
	if at, _ := row[withdrawnAtField].(time.Time); !at.Equal(pollAt) {
		t.Fatalf("withdrawn at %v, want the poll's own moment %v", at, pollAt)
	}
	if reason := row[withdrawnReasonField]; reason != "completed" {
		t.Fatalf("reason = %v, want the state type that closed the ticket", reason)
	}
}

// TestWithdrawRunsLeavesAQueuedOrPlannedRunThatAlreadyEnded (AC3): a row that
// still reads queued or planned but carries an outcome or a stop reason is not
// withdrawn as undelegated, and neither is one past waiting for a claim.
func TestWithdrawRunsLeavesAQueuedOrPlannedRunThatAlreadyEnded(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	rows := map[string]map[string]any{
		"queued outcome": {
			stateField:   stateQueued,
			outcomeField: string(runner.OutcomeNoChanges),
		},
		"planned stop reason": {
			stateField:      statePlanned,
			stopReasonField: string(runner.StopWaitingOnOwner),
		},
		"claimed":   {stateField: stateClaimed},
		"waiting":   {stateField: stateWaiting},
		"stopped":   {stateField: stateStopped},
		"abandoned": {stateField: stateAbandoned},
	}
	reasons := make(map[string]string, len(rows))
	ids := make(map[string]string, len(rows))
	for name, row := range rows {
		id := fresh(fmt.Sprintf("ended-withdraw-%s-%d", strings.ReplaceAll(name, " ", "-"), time.Now().UnixNano()))
		row[updatedAtField] = queueAt
		seedRow(t, client, id, row)
		reasons[id] = "undelegated"
		ids[name] = id
	}
	withdrawn, err := q.WithdrawRuns(ctx, reasons, queueAt.Add(time.Minute))
	if err != nil || withdrawn != 0 {
		t.Fatalf("withdrawn = %d, %v, want no ended run withdrawn", withdrawn, err)
	}
	for name, row := range rows {
		if state := readRow(t, client, ids[name])[stateField]; state != row[stateField] {
			t.Fatalf("%s state = %v, want %v", name, state, row[stateField])
		}
	}
}

// TestWithdrawRunsWithdrawsAnEndedQueuedRunForAClosedTicket (AC2): a closed
// ticket's ended queued row is still withdrawn with the state type as its
// reason, as before.
func TestWithdrawRunsWithdrawsAnEndedQueuedRunForAClosedTicket(t *testing.T) {
	q, client := queue(t)
	id := fresh(fmt.Sprintf("ended-closed-%d", time.Now().UnixNano()))
	seedRow(t, client, id, map[string]any{
		stateField:     stateQueued,
		outcomeField:   string(runner.OutcomeNoChanges),
		updatedAtField: queueAt,
	})
	withdrawn, err := q.WithdrawRuns(context.Background(), map[string]string{id: "completed"}, queueAt.Add(time.Minute))
	if err != nil || withdrawn != 1 {
		t.Fatalf("withdrawn = %d, %v, want the ended closed-ticket run withdrawn", withdrawn, err)
	}
	row := readRow(t, client, id)
	if row[stateField] != stateWithdrawn || row[withdrawnReasonField] != "completed" {
		t.Fatalf("state = %v reason = %v, want %v with the closed ticket's state type",
			row[stateField], row[withdrawnReasonField], stateWithdrawn)
	}
}

// TestRequeueReopenedRestoresTheWithdrawnStateAndKeepsARetryNote (AC6): after a
// run is withdrawn as undelegated, a redelegation returns it once to the state
// it was withdrawn from with the owner's retry note kept.
func TestRequeueReopenedRestoresTheWithdrawnStateAndKeepsARetryNote(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	for name, from := range map[string]string{"queued": stateQueued, "planned": statePlanned} {
		t.Run(name, func(t *testing.T) {
			id := fresh(fmt.Sprintf("undelegated-%s-%d", name, time.Now().UnixNano()))
			seedRow(t, client, id, map[string]any{
				stateField:            from,
				operatorNoteField:     "Keep the old flag name.",
				operatorAssistedField: true,
				retriedByField:        "owner@example.test",
				updatedAtField:        queueAt,
			})
			if _, err := q.WithdrawRuns(ctx, map[string]string{id: "undelegated"}, queueAt.Add(time.Minute)); err != nil {
				t.Fatal(err)
			}
			withdrawn := readRow(t, client, id)
			if withdrawn[withdrawnReasonField] != "undelegated" {
				t.Fatalf("reason = %v, want the literal undelegated", withdrawn[withdrawnReasonField])
			}
			if withdrawn[withdrawnStateField] != from {
				t.Fatalf("withdrawn state = %v, want the state it was withdrawn from %s", withdrawn[withdrawnStateField], from)
			}
			reopened, err := q.RequeueReopened(ctx, id, queueAt.Add(2*time.Minute))
			if err != nil || !reopened {
				t.Fatalf("reopened = %v, %v, want the withdrawn run returned to %s", reopened, err, from)
			}
			row := readRow(t, client, id)
			if row[stateField] != from {
				t.Fatalf("state = %v, want %v", row[stateField], from)
			}
			if at, _ := row[reopenedAtField].(time.Time); !at.Equal(queueAt.Add(2 * time.Minute)) {
				t.Fatalf("reopened at = %v, want the poll's own moment", at)
			}
			if row[operatorNoteField] != "Keep the old flag name." || row[operatorAssistedField] != true ||
				row[retriedByField] != "owner@example.test" {
				t.Fatalf("note = %v, assisted = %v, retried_by = %v, want the owner's retry note kept",
					row[operatorNoteField], row[operatorAssistedField], row[retriedByField])
			}
			if v, ok := row[withdrawnStateField]; ok {
				t.Fatalf("withdrawn state = %v, want it cleared", v)
			}
			if again, err := q.RequeueReopened(ctx, id, queueAt.Add(3*time.Minute)); err != nil || again {
				t.Fatalf("second reopen = %v, %v, want the run returned once", again, err)
			}
		})
	}
}

// TestRequeueReopenedResumesTheAttemptOfARunThatHadNotEnded: a withdrawal costs
// a waiting run neither its attempt nor what the attempt recorded, so its one
// rebase-conflict retry is still there; an ended run takes its next attempt.
func TestRequeueReopenedResumesTheAttemptOfARunThatHadNotEnded(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	resetLedger(t, client, 1)
	seed := func(extra map[string]any) string {
		id := fresh("reopened-attempt")
		row := map[string]any{
			stateField: stateWithdrawn, withdrawnStateField: statePlanned, withdrawnReasonField: "undelegated",
			ticketStateField: "state-todo", decisionModeField: "autopilot",
		}
		for k, v := range extra {
			row[k] = v
		}
		seedRow(t, client, id, row)
		if ok, err := q.RequeueReopened(ctx, id, queueAt); err != nil || !ok {
			t.Fatalf("reopened = %v, %v", ok, err)
		}
		return id
	}
	id := seed(nil)
	row := readRow(t, client, id)
	if row[attemptField] != int64(0) || row[ticketStateField] != "state-todo" || row[decisionModeField] != "autopilot" {
		t.Fatalf("attempt = %v, ticket state = %v, decision mode = %v, want the attempt resumed as it was",
			row[attemptField], row[ticketStateField], row[decisionModeField])
	}
	endRun(t, client, id, "")
	if res, err := q.RequeueAfterConflict(ctx, id, queueAt.Add(time.Hour), 1); err != nil || res.TicketState != "state-todo" {
		t.Fatalf("conflict requeue = %+v, %v, want the automatic retry unspent and the ticket's state reported", res, err)
	}
	ended := readRow(t, client, seed(map[string]any{outcomeField: string(runner.OutcomeNoChanges), attemptField: 1}))
	if ended[attemptField] != int64(2) || ended[ticketStateField] != nil {
		t.Fatalf("ended run: attempt = %v, ticket state = %v, want a new attempt 2", ended[attemptField], ended[ticketStateField])
	}
}

func TestRecordWaitingOnWritesOnlyWhileTheRunWaitsForAClaim(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	for state, want := range map[string]any{stateQueued: "delegation-unread", statePlanned: "delegation-unread", stateClaimed: nil} {
		id := fresh("waiting-on-" + state)
		seedRow(t, client, id, map[string]any{stateField: state})
		if err := q.RecordWaitingOn(ctx, id, "delegation-unread"); err != nil {
			t.Fatal(err)
		}
		if got := readRow(t, client, id)[waitingOnField]; got != want {
			t.Errorf("%s run: waiting_on = %v, want %v", state, got, want)
		}
	}
	if err := q.RecordWaitingOn(ctx, fresh("waiting-on-missing"), "delegation-unread"); err != nil {
		t.Errorf("missing run: err = %v, want a no-op", err)
	}
}

func TestAPollWithdrawsARunItRequeuedForAnUndelegatedTicket(t *testing.T) {
	q, client := queue(t)
	resetLedger(t, client, 1)
	id := fresh("undelegated-transient")
	stoppedOnTransient(t, q, client, id, runner.TransientModuleProxy)
	deps := pollReadDeps(q, 0)
	deps.TicketStates = pollClosedTickets{types: map[string]dispatcher.TicketState{id: {StateType: "started"}}}
	if _, err := dispatcher.Poll(context.Background(), deps, pollReadConfig()); err != nil {
		t.Fatal(err)
	}
	row := readRow(t, client, id)
	if len(transientRequeues(row)) != 1 || row[stateField] != stateWithdrawn || row[withdrawnReasonField] != "undelegated" {
		t.Fatalf("requeues = %v, state = %v, reason = %v, want the requeued run withdrawn by the same poll",
			transientRequeues(row), row[stateField], row[withdrawnReasonField])
	}
}

// TestRequeueReopenedReturnsAPreChangeWithdrawnRunToItsPlanState (AC6): a row
// withdrawn before withdrawn_state was recorded still returns to planned when
// its plan stands and queued otherwise.
func TestRequeueReopenedReturnsAPreChangeWithdrawnRunToItsPlanState(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	for name, tc := range map[string]struct {
		row  map[string]any
		want string
	}{
		"no plan": {map[string]any{stateField: stateWithdrawn}, stateQueued},
		"settled plan": {map[string]any{
			stateField: stateWithdrawn, planFilesField: []string{"a.go"}, planSettledAtField: queueAt,
		}, statePlanned},
	} {
		t.Run(name, func(t *testing.T) {
			id := fresh(fmt.Sprintf("pre-change-%s-%d", strings.ReplaceAll(name, " ", "-"), time.Now().UnixNano()))
			seedRow(t, client, id, tc.row)
			reopened, err := q.RequeueReopened(ctx, id, queueAt.Add(time.Minute))
			if err != nil || !reopened {
				t.Fatalf("reopened = %v, %v, want the pre-change withdrawn run returned", reopened, err)
			}
			if state := readRow(t, client, id)[stateField]; state != tc.want {
				t.Fatalf("state = %v, want %v", state, tc.want)
			}
		})
	}
}

// pollIssue is one issue a poll sees in its delegated list.
func pollIssue(id string, labels ...string) dispatcher.Issue {
	return dispatcher.Issue{
		ID:       id,
		Title:    "feat(x): add a file",
		Body:     "Add a file.",
		Priority: 1,
		Labels:   labels,
	}
}

// TestAPollWithdrawsAnUndelegatedQueuedRunAndNeverClaimsIt (AC1): a queued run
// whose ticket is open and undelegated is withdrawn with the literal reason
// undelegated and the same poll never claims it, with or without the hold label.
func TestAPollWithdrawsAnUndelegatedQueuedRunAndNeverClaimsIt(t *testing.T) {
	for name, labels := range map[string][]string{
		"without hold": {"size:M", "repo:octo/scratch"},
		"with hold":    {"size:M", "repo:octo/scratch", "wingman:hold"},
	} {
		t.Run(name, func(t *testing.T) {
			q, client := queue(t)
			resetLedger(t, q.client, 1)
			id := pollCandidates(t, q, 1)[0]
			deps := pollReadDeps(q, 0)
			deps.Source = pollSource{issues: []dispatcher.Issue{pollIssue(id, labels...)}}
			deps.TicketStates = pollClosedTickets{types: map[string]dispatcher.TicketState{
				id: {StateType: "started", Delegated: false},
			}}

			res, err := dispatcher.Poll(context.Background(), deps, pollReadConfig())
			if err != nil {
				t.Fatal(err)
			}
			if slices.Contains(res.Dispatched, id) {
				t.Fatalf("dispatched %v, want the undelegated run never claimed", res.Dispatched)
			}
			row := readRow(t, client, id)
			if row[stateField] != stateWithdrawn || row[withdrawnReasonField] != "undelegated" {
				t.Fatalf("state = %v reason = %v, want %v with the literal reason undelegated",
					row[stateField], row[withdrawnReasonField], stateWithdrawn)
			}
		})
	}
}

// TestAPollWithdrawsAnUndelegatedPlannedRunAndNeverClaimsItsBuildStage (AC1):
// a planned run whose ticket is open and undelegated is withdrawn before the
// claim walk, so the poll never claims its build stage.
func TestAPollWithdrawsAnUndelegatedPlannedRunAndNeverClaimsItsBuildStage(t *testing.T) {
	q, client := queue(t)
	resetLedger(t, q.client, 1)
	id := pollCandidates(t, q, 1)[0]
	if _, err := q.client.Collection(runsCollection).Doc(id).Update(context.Background(), []firestore.Update{
		{Path: stateField, Value: statePlanned},
		{Path: planFilesField, Value: []string{"a.go"}},
		{Path: planSettledAtField, Value: queueAt},
		{Path: planField, Value: "Add a file."},
	}); err != nil {
		t.Fatal(err)
	}
	deps := pollReadDeps(q, 0)
	deps.TicketStates = pollClosedTickets{types: map[string]dispatcher.TicketState{
		id: {StateType: "started", Delegated: false},
	}}

	res, err := dispatcher.Poll(context.Background(), deps, pollReadConfig())
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(res.Dispatched, id) {
		t.Fatalf("dispatched %v, want the undelegated planned run's build stage never claimed", res.Dispatched)
	}
	row := readRow(t, client, id)
	if row[stateField] != stateWithdrawn || row[withdrawnReasonField] != "undelegated" {
		t.Fatalf("state = %v reason = %v, want %v with the literal reason undelegated",
			row[stateField], row[withdrawnReasonField], stateWithdrawn)
	}
}

// TestAPollWithdrawsARunDelegatedInTheListButUndelegatedInTheStateRead (AC1,
// AC5): the state read decides whether a withdrawn run stays withdrawn, so an
// already withdrawn run whose ticket is still in the delegated list but no
// longer delegated in the state read is not left requeued for the claim walk.
func TestAPollWithdrawsARunDelegatedInTheListButUndelegatedInTheStateRead(t *testing.T) {
	q, client := queue(t)
	resetLedger(t, q.client, 1)
	id := pollCandidates(t, q, 1)[0]
	if _, err := q.WithdrawRuns(context.Background(), map[string]string{id: "undelegated"}, pollAt.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	deps := pollReadDeps(q, 0)
	deps.Source = pollSource{issues: []dispatcher.Issue{pollIssue(id, "size:M", "repo:octo/scratch")}}
	deps.TicketStates = pollClosedTickets{types: map[string]dispatcher.TicketState{
		id: {StateType: "started", Delegated: false},
	}}

	res, err := dispatcher.Poll(context.Background(), deps, pollReadConfig())
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(res.Dispatched, id) {
		t.Fatalf("dispatched %v, want the undelegated run never claimed", res.Dispatched)
	}
	row := readRow(t, client, id)
	if row[stateField] != stateWithdrawn || row[withdrawnReasonField] != "undelegated" {
		t.Fatalf("state = %v reason = %v, want %v with the literal reason undelegated",
			row[stateField], row[withdrawnReasonField], stateWithdrawn)
	}
}

// TestAPollSettlesAnEndedQueuedRunOfAnUndelegatedTicket: a queued row that
// already carries an outcome is neither withdrawn nor held for its ticket, so
// the claim walk settles it without building it.
func TestAPollSettlesAnEndedQueuedRunOfAnUndelegatedTicket(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	resetLedger(t, client, 1)
	id := pollCandidates(t, q, 1)[0]
	if _, err := client.Collection(runsCollection).Doc(id).Update(ctx, []firestore.Update{
		{Path: outcomeField, Value: string(runner.OutcomeNoChanges)},
	}); err != nil {
		t.Fatal(err)
	}
	deps := pollReadDeps(q, 0)
	deps.TicketStates = pollClosedTickets{types: map[string]dispatcher.TicketState{id: {StateType: "started"}}}
	res, err := dispatcher.Poll(ctx, deps, pollReadConfig())
	if err != nil {
		t.Fatal(err)
	}
	row := readRow(t, client, id)
	if row[stateField] != stateClaimed || row[withdrawnReasonField] != nil || slices.Contains(res.Dispatched, id) {
		t.Fatalf("state = %v, reason = %v, dispatched %v, want the ended row settled alone",
			row[stateField], row[withdrawnReasonField], res.Dispatched)
	}
}

// TestAWithdrawnPlannedRunSurvivesItsTicketClosingAndReturnsOnceDelegatedAgain:
// a planned run withdrawn as undelegated stays as it is while its ticket closes,
// returns to planned once the ticket is reopened, edited and delegated, and the
// poll after that records the edit its plan was not made from.
func TestAWithdrawnPlannedRunSurvivesItsTicketClosingAndReturnsOnceDelegatedAgain(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	resetLedger(t, client, 1)
	id := pollCandidates(t, q, 1)[0]
	if _, err := client.Collection(runsCollection).Doc(id).Update(ctx, []firestore.Update{
		{Path: stateField, Value: statePlanned},
		{Path: planFilesField, Value: []string{"a.go"}},
		{Path: planSettledAtField, Value: queueAt},
	}); err != nil {
		t.Fatal(err)
	}
	poll := func(state dispatcher.TicketState, issues ...dispatcher.Issue) map[string]any {
		t.Helper()
		deps := pollReadDeps(q, 0)
		deps.Source = pollSource{issues: issues}
		deps.TicketStates = pollClosedTickets{types: map[string]dispatcher.TicketState{id: state}}
		if _, err := dispatcher.Poll(ctx, deps, pollReadConfig()); err != nil {
			t.Fatal(err)
		}
		return readRow(t, client, id)
	}
	if row := poll(dispatcher.TicketState{StateType: "started"}); row[withdrawnReasonField] != "undelegated" {
		t.Fatalf("reason = %v, want the run withdrawn as undelegated", row[withdrawnReasonField])
	}
	closed := poll(dispatcher.TicketState{StateType: "completed"})
	if closed[stateField] != stateWithdrawn || closed[withdrawnReasonField] != "undelegated" {
		t.Fatalf("state = %v, reason = %v, want the withdrawn run left alone", closed[stateField], closed[withdrawnReasonField])
	}
	// The hold label keeps the claim walk off the run, so its row shows what the
	// return alone wrote.
	edited := pollIssue(id, "size:M", "repo:octo/scratch", "wingman:hold")
	edited.Body = "Add a different file."
	open := dispatcher.TicketState{StateType: "started", Delegated: true}
	returned := poll(open, edited)
	if returned[stateField] != statePlanned || returned[withdrawnReasonField] != nil {
		t.Fatalf("state = %v, reason = %v, want the run back in planned", returned[stateField], returned[withdrawnReasonField])
	}
	again := poll(open, edited)
	if again[stateField] != statePlanned || again[attemptField] != returned[attemptField] {
		t.Fatalf("state = %v, attempt = %v, want the run returned once, on attempt %v",
			again[stateField], again[attemptField], returned[attemptField])
	}
	if again[ticketChangedBodyField] != edited.Body {
		t.Fatalf("changed body = %v, want the edit recorded against the old plan", again[ticketChangedBodyField])
	}
}
