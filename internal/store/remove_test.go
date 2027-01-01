package store

import (
	"context"
	"errors"
	"maps"
	"reflect"
	"slices"
	"testing"
	"time"

	"cloud.google.com/go/firestore"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
	"github.com/alvintoh/forge-wingman/internal/runner"
)

const (
	removeOwner = "owner@example.com"
	removeURL   = "https://github.com/octo/scratch/actions/runs/7"
	keptPull    = "https://github.com/octo/scratch/pull/12"
)

// removeAt is when the owner asks in these tests.
var removeAt = sweepClaimedAt.Add(20 * time.Minute)

// askedRun claims a fresh run for stage, then records the owner's request to
// remove it, and returns the removal as the dispatcher reads it.
func askedRun(t *testing.T, q *Queue, client *firestore.Client, name, stage string) dispatcher.Removal {
	t.Helper()
	id := fresh(name)
	resetLedger(t, client, 3)
	claimAt(t, q, client, id, stage)
	if err := q.RecordStageRunURL(context.Background(), dispatcher.Claim{RunID: id, Stage: stage, ClaimedAt: sweepClaimedAt}, removeURL); err != nil {
		t.Fatal(err)
	}
	if got, err := q.RecordRemove(context.Background(), id, 0, removeOwner, removeAt); err != nil || got != "requested" {
		t.Fatalf("RecordRemove = %q, %v, want requested", got, err)
	}
	return listedRemoval(t, q, id)
}

func listedRemoval(t *testing.T, q *Queue, id string) dispatcher.Removal {
	t.Helper()
	all, err := q.Removals(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(all, func(r dispatcher.Removal) bool { return r.RunID == id })
	if i < 0 {
		t.Fatalf("removals = %+v, want %s listed", all, id)
	}
	return all[i]
}

// writeRow writes fields to a run row as another writer of it would.
func writeRow(t *testing.T, client *firestore.Client, id string, fields map[string]any) {
	t.Helper()
	if _, err := client.Collection(runsCollection).Doc(id).Set(context.Background(), fields, firestore.MergeAll); err != nil {
		t.Fatal(err)
	}
}

func holdsSlot(t *testing.T, client *firestore.Client, id string) bool {
	t.Helper()
	for _, entry := range readLedgerDoc(t, client).Reservations {
		if entry.TicketID == id {
			return true
		}
	}
	return false
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestARemovalIsRecordedOnceHoweverOftenItIsPressed(t *testing.T) {
	q, client := queue(t)
	r := askedRun(t, q, client, "remove-twice", dispatcher.StageBuild)
	got, err := q.RecordRemove(context.Background(), r.RunID, 0, removeOwner, removeAt.Add(29*time.Minute))
	if err != nil || got != "already-requested" {
		t.Fatalf("second press = %q, %v, want already-requested", got, err)
	}
	want := dispatcher.Removal{RunID: r.RunID, Ticket: r.RunID, Repo: "octo/scratch", WorkflowRunURL: removeURL, RequestedAt: removeAt}
	if now := listedRemoval(t, q, r.RunID); now != want {
		t.Fatalf("removal = %+v, want %+v unchanged", now, want)
	}
}

func TestARemovalThatFailedOrTimedOutCanBeAskedAgain(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	r := askedRun(t, q, client, "remove-again", dispatcher.StageBuild)
	must(t, q.RecordRemovalHeld(ctx, r, removeAt))
	must(t, q.RecordRemovalCancelSent(ctx, r, removeAt))
	must(t, q.FailRemoval(ctx, r, "cancel-refused"))
	if !holdsSlot(t, client, r.RunID) {
		t.Fatal("a run that was not removed lost its slot")
	}
	again := removeAt.Add(time.Minute)
	if got, err := q.RecordRemove(ctx, r.RunID, 0, removeOwner, again); err != nil || got != "requested" {
		t.Fatalf("after a failure = %q, %v, want requested", got, err)
	}
	// The hold is confirmed again, and the refused cancel cannot be what ends the run.
	if now := listedRemoval(t, q, r.RunID); now.Held || now.CancelSent || now.Cancelled || !now.RequestedAt.Equal(again) {
		t.Fatalf("removal = %+v, want a new request with no cancel sent", now)
	}
	// A poll still working from the first request changes nothing.
	if err := q.FailRemoval(ctx, r, "cancel-refused"); !errors.Is(err, dispatcher.ErrRemovalMoved) {
		t.Fatalf("err = %v, want ErrRemovalMoved", err)
	}
	late := again.Add(31 * time.Minute)
	if got, err := q.RecordRemove(ctx, r.RunID, 0, removeOwner, late); err != nil || got != "requested" {
		t.Fatalf("after the timeout = %q, %v, want requested", got, err)
	}
	// One that did not stop the run in time may still end it.
	r = listedRemoval(t, q, r.RunID)
	must(t, q.RecordRemovalCancelSent(ctx, r, late))
	must(t, q.FailRemoval(ctx, r, "still-running"))
	if _, err := q.RecordRemove(ctx, r.RunID, 0, removeOwner, late.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if now := listedRemoval(t, q, r.RunID); !now.CancelSent {
		t.Fatalf("removal = %+v, want the sent cancel remembered", now)
	}
}

func TestARemovalReadBeforeItsRunWasBuiltAgainChangesNothing(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	r := askedRun(t, q, client, "remove-stale", dispatcher.StageBuild)
	if _, err := q.RebuildClaim(ctx, r.RunID, 0, "", removeAt); err != nil {
		t.Fatal(err)
	}
	if err := q.RecordRemovalHeld(ctx, r, removeAt); !errors.Is(err, dispatcher.ErrRemovalMoved) {
		t.Fatalf("err = %v, want ErrRemovalMoved", err)
	}
}

func TestARemovedRunBuiltAnotherTimeIsNoLongerSaidToBeRemoved(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	r := askedRun(t, q, client, "remove-retried", dispatcher.StageBuild)
	must(t, q.RecordRemovalHeld(ctx, r, removeAt))
	if _, err := q.CompleteRemoval(ctx, r, dispatcher.RemovalFound{}, removeAt); err != nil {
		t.Fatal(err)
	}
	if _, err := q.Requeue(ctx, r.RunID, removeAt); err != nil {
		t.Fatal(err)
	}
	ended, err := q.EndedRemovals(ctx, removeAt.Add(-time.Minute))
	if err != nil || slices.ContainsFunc(ended, func(e EndedRemoval) bool { return e.Ticket == r.RunID }) {
		t.Fatalf("ended = %+v, %v, want the run back in the queue left out", ended, err)
	}
}

// A plan that settles during a removal frees its slot and records no ending.
func TestAPlanThatFinishesDuringItsRemovalHasEnded(t *testing.T) {
	q, client := queue(t)
	r := askedRun(t, q, client, "remove-planned", dispatcher.StagePlan)
	resetLedger(t, client, 3)
	writeRow(t, client, r.RunID, map[string]any{stateField: "planned"})
	if now := listedRemoval(t, q, r.RunID); !now.Ended {
		t.Fatalf("removal = %+v, want it ended", now)
	}
}

func TestARemovalIsRefusedForAnotherAttemptAnIdleRunAndAnUnknownOne(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	id := fresh("remove-refused")
	resetLedger(t, client, 3)
	claimAt(t, q, client, id, dispatcher.StageBuild)
	if _, err := q.RecordRemove(ctx, id, 1, removeOwner, removeAt); !errors.Is(err, ErrAttemptMoved) {
		t.Fatalf("another attempt: err = %v, want ErrAttemptMoved", err)
	}
	must(t, q.Settle(ctx, id, attemptOf(0)))
	if _, err := q.RecordRemove(ctx, id, 0, removeOwner, removeAt); !errors.Is(err, ErrRunNotRunning) {
		t.Fatalf("no slot: err = %v, want ErrRunNotRunning", err)
	}
	if _, err := q.RecordRemove(ctx, fresh("remove-unknown"), 0, removeOwner, removeAt); !errors.Is(err, runner.ErrRecordNotFound) {
		t.Fatalf("no row: err = %v, want ErrRecordNotFound", err)
	}
	if _, asked := readRow(t, client, id)[removalField]; asked {
		t.Fatal("a refused removal was recorded")
	}
}

func TestASlotIsNotFreedBeforeTheHoldIsRecorded(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	r := askedRun(t, q, client, "remove-hold-first", dispatcher.StageBuild)
	if _, err := q.CompleteRemoval(ctx, r, dispatcher.RemovalFound{}, removeAt); !errors.Is(err, dispatcher.ErrRemovalNotHeld) {
		t.Fatalf("err = %v, want ErrRemovalNotHeld", err)
	}
	if !holdsSlot(t, client, r.RunID) {
		t.Fatal("the slot was freed before the hold")
	}
}

func TestARemovedRunIsStoppedAsTheOwnersCancelWithItsCostAndFreesItsSlot(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	r := askedRun(t, q, client, "remove-done", dispatcher.StageBuild)
	writeRow(t, client, r.RunID, map[string]any{ticketStateField: "state-todo"})
	must(t, q.RecordRemovalHeld(ctx, r, removeAt))
	must(t, q.RecordRemovalCancelSent(ctx, r, removeAt))
	must(t, q.RecordRemovalCancelled(ctx, r, removeAt))
	// The cancelled workflow's own record job then writes how it stopped, and its cost.
	writeRow(t, client, r.RunID, map[string]any{outcomeField: "agent-failed", stopReasonField: "agent-exit",
		transientField: "lost-runner", "total_cost_micros": 1234})
	doneAt := removeAt.Add(2 * time.Minute)
	end, err := q.CompleteRemoval(ctx, r, dispatcher.RemovalFound{}, doneAt)
	if err != nil || end != (dispatcher.RemovalEnd{TicketState: "state-todo"}) {
		t.Fatalf("end = %+v, %v, want not kept and the ticket's old state", end, err)
	}
	row := readRow(t, client, r.RunID)
	if row[stateField] != "stopped" || row[outcomeField] != "stopped" || row[cancelledByField] != removeOwner ||
		!cancelledRow(row) || row["total_cost_micros"] != int64(1234) || !settled(row) {
		t.Fatalf("row = %v, want the owner's cancel, settled, with its cost", row)
	}
	for _, gone := range []string{stopReasonField, transientField, ticketStateField} {
		if _, has := row[gone]; has {
			t.Fatalf("row still has %s", gone)
		}
	}
	if holdsSlot(t, client, r.RunID) {
		t.Fatal("the removed run still holds its slot")
	}
	ended, err := q.EndedRemovals(ctx, doneAt.Add(-time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	want := EndedRemoval{Ticket: r.RunID, Repo: "octo/scratch", At: doneAt}
	if !slices.Contains(ended, want) {
		t.Fatalf("ended = %+v, want %+v", ended, want)
	}
	if later, err := q.EndedRemovals(ctx, doneAt); err != nil || slices.Contains(later, want) {
		t.Fatalf("ended since then = %+v, %v, want it no longer listed", later, err)
	}
	if got, err := q.RecordRemove(ctx, r.RunID, 0, removeOwner, doneAt); err != nil || got != "already-removed" {
		t.Fatalf("a press after it = %q, %v, want already-removed", got, err)
	}
	history, err := NewRecords(client).RecentSettled(ctx, 10_000)
	if err != nil {
		t.Fatal(err)
	}
	if i := slices.IndexFunc(history, func(s SettledRun) bool { return s.Ticket == r.RunID }); i < 0 || !history[i].Cancelled {
		t.Fatalf("history does not list the removed run as cancelled")
	}
}

func TestAPlanStageRemovedKeepsWhatItSpent(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	r := askedRun(t, q, client, "remove-plan", dispatcher.StagePlan)
	must(t, q.RecordRemovalHeld(ctx, r, removeAt))
	if _, err := q.CompleteRemoval(ctx, r, dispatcher.RemovalFound{}, removeAt); err != nil {
		t.Fatal(err)
	}
	row := readRow(t, client, r.RunID)
	if row[planSpendMicrosField] != int64(1_000_000) || row[planSettledAtField] == nil || !cancelledRow(row) || holdsSlot(t, client, r.RunID) {
		t.Fatalf("row = %v, want the plan's dollar booked and the slot freed", row)
	}
}

func TestARunThatFinishedWhileBeingRemovedKeepsItsResult(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	stopped := map[string]any{outcomeField: "stopped", stopReasonField: "agent-timeout", transientField: "lost-runner"}
	unfinished := map[string]any{outcomeField: "infra-failure", stopReasonField: "pr-job"}
	for name, tc := range map[string]struct {
		fields     map[string]any
		cancelSent bool
		found      dispatcher.RemovalFound
		kept       bool
	}{
		"opened a pull request":                    {map[string]any{outcomeField: "pr-opened", prURLField: keptPull}, true, dispatcher.RemovalFound{}, true},
		"cancelled once its pull request was open": {map[string]any{outcomeField: "infra-failure", stopReasonField: "pr-job", prURLField: keptPull}, true, dispatcher.RemovalFound{}, true},
		"rebuilt after an earlier pull request":    {map[string]any{outcomeField: "stopped", stopReasonField: "plan-stage-failed", prURLField: keptPull, supersededPRField: int64(pullNumber(keptPull))}, true, dispatcher.RemovalFound{}, false},
		"cancelled as its pull request opened":     {unfinished, true, dispatcher.RemovalFound{PullOpen: "its pull request is open", PullURL: keptPull}, true},
		"cancelled before its pull request":        {unfinished, true, dispatcher.RemovalFound{}, false},
		"found nothing to change":                  {map[string]any{outcomeField: "no-changes"}, true, dispatcher.RemovalFound{}, true},
		"merged":                                   {map[string]any{outcomeField: "pr-opened", mergedByOwnerAtField: queueAt}, true, dispatcher.RemovalFound{}, true},
		"stopped before it was cancelled":          {stopped, false, dispatcher.RemovalFound{}, true},
		"GitHub had ended it first":                {stopped, true, dispatcher.RemovalFound{EndedByItself: true}, true},
		"stopped by the cancel":                    {stopped, true, dispatcher.RemovalFound{}, false},
		"opened a pull request and not record":     {nil, true, dispatcher.RemovalFound{PullOpen: "its pull request is open", PullURL: keptPull}, true},
	} {
		t.Run(name, func(t *testing.T) {
			r := askedRun(t, q, client, "remove-kept", dispatcher.StageBuild)
			must(t, q.RecordRemovalHeld(ctx, r, removeAt))
			if tc.cancelSent {
				must(t, q.RecordRemovalCancelSent(ctx, r, removeAt))
			}
			writeRow(t, client, r.RunID, map[string]any{ticketStateField: "state-todo"})
			if tc.fields != nil {
				writeRow(t, client, r.RunID, tc.fields)
			}
			end, err := q.CompleteRemoval(ctx, r, tc.found, removeAt)
			if err != nil || end.Kept != tc.kept {
				t.Fatalf("end = %+v, %v, want kept %v", end, err, tc.kept)
			}
			row := readRow(t, client, r.RunID)
			if cancelledRow(row) == tc.kept || holdsSlot(t, client, r.RunID) {
				t.Fatalf("row = %v, want cancelled %v and its slot freed", row, !tc.kept)
			}
			if _, retried := row[transientField]; retried {
				t.Fatal("the run is still due an automatic retry")
			}
			if want, given := tc.fields[outcomeField]; given && tc.kept && row[outcomeField] != want {
				t.Fatalf("outcome = %v, want %v kept", row[outcomeField], want)
			}
			if tc.found.PullURL != "" && row[prURLField] != tc.found.PullURL {
				t.Fatalf("pull request = %v, want %s", row[prURLField], tc.found.PullURL)
			}
			if tc.fields == nil {
				_, held := row[ticketStateField]
				if row[stopReasonField] != "workflow-ended" || row[stopDetailField] != "its pull request is open" ||
					row[workflowRunURLField] != removeURL || row[workflowRunStageField] != dispatcher.StageBuild || held || end.TicketState != "state-todo" {
					t.Fatalf("row = %v, end = %+v, want it settled as a workflow that recorded no outcome", row, end)
				}
			}
		})
	}
}

// The record job frees the slot of a cancelled run, and the slot's address with it.
func TestACancelledRunIsStillFoundOnceItsSlotIsFreed(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	r := askedRun(t, q, client, "remove-settled", dispatcher.StageBuild)
	must(t, q.RecordRemovalHeld(ctx, r, removeAt))
	must(t, q.RecordRemovalCancelSent(ctx, r, removeAt))
	writeRow(t, client, r.RunID, map[string]any{outcomeField: "infra-failure"})
	must(t, q.Settle(ctx, r.RunID, &r.Attempt))
	all, err := q.Removals(ctx)
	i := slices.IndexFunc(all, func(x dispatcher.Removal) bool { return x.RunID == r.RunID })
	if err != nil || i < 0 || !all[i].Ended || all[i].WorkflowRunURL != removeURL {
		t.Fatalf("removals = %+v, %v, want the run ended with its address kept", all, err)
	}
}

func TestARunThatEndedIsNotAskedToBeCancelled(t *testing.T) {
	q, client := queue(t)
	r := askedRun(t, q, client, "remove-ended", dispatcher.StageBuild)
	writeRow(t, client, r.RunID, map[string]any{outcomeField: "pr-opened"})
	if err := q.RecordRemovalCancelSent(context.Background(), r, removeAt); !errors.Is(err, dispatcher.ErrRunEnded) {
		t.Fatalf("err = %v, want ErrRunEnded", err)
	}
}

// While a removal is under way nothing else may free the slot, claim the run or
// return it to the queue: each would let the ticket start before its hold is on.
func TestNothingElseMovesARunBeingRemoved(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	for name, tc := range map[string]struct {
		fields map[string]any
		try    func(t *testing.T, id string)
	}{
		"the abandon sweep": {nil, func(t *testing.T, id string) {
			if swept(t, q, id, sweepClaimedAt.Add(3*time.Hour)) {
				t.Fatal("abandoned")
			}
		}},
		"the settled-reservation sweep": {map[string]any{outcomeField: "stopped", settledAtField: queueAt}, func(t *testing.T, id string) {
			swept(t, q, id, sweepClaimedAt.Add(3*time.Hour))
		}},
		"a claim": {map[string]any{stateField: "planned"}, func(t *testing.T, id string) {
			if ok, _, err := q.TryClaim(ctx, id, queueAt, generousBudget, openFacts, dispatcher.Reservation{Stage: dispatcher.StageBuild}); err != nil || ok {
				t.Fatalf("claimed %v, %v", ok, err)
			}
		}},
		"a transient retry": {map[string]any{outcomeField: "stopped", transientField: "lost-runner"}, func(t *testing.T, id string) {
			stops, err := q.TransientStops(ctx)
			if err != nil || slices.ContainsFunc(stops, func(s dispatcher.TransientStop) bool { return s.RunID == id }) {
				t.Fatalf("listed for a retry: %v", err)
			}
		}},
		"an operator's requeue": {map[string]any{outcomeField: "stopped"}, func(t *testing.T, id string) {
			if _, err := q.Requeue(ctx, id, queueAt); !errors.Is(err, ErrRunInFlight) {
				t.Fatalf("err = %v, want ErrRunInFlight", err)
			}
		}},
		"the workflow-ended settle": {nil, func(t *testing.T, id string) {
			runs, err := q.ClaimedRuns(ctx)
			if err != nil || slices.ContainsFunc(runs, func(r dispatcher.StageRun) bool { return r.RunID == id }) {
				t.Fatalf("listed as claimed: %v", err)
			}
			_, applied, err := q.SettleWorkflowEnded(ctx, dispatcher.StageRun{RunID: id, Stage: dispatcher.StageBuild}, "workflow-ended", "x", queueAt)
			if err != nil || applied {
				t.Fatalf("settled %v, %v", applied, err)
			}
		}},
		"the GitHub minutes resume": {map[string]any{outcomeField: "stopped", stopReasonField: "github-minutes"}, func(t *testing.T, id string) {
			runs, err := q.MinutesStoppedRuns(ctx)
			if err != nil || slices.ContainsFunc(runs, func(r dispatcher.StageRun) bool { return r.RunID == id }) {
				t.Fatalf("listed to resume: %v", err)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			r := askedRun(t, q, client, "remove-guard", dispatcher.StageBuild)
			if tc.fields != nil {
				writeRow(t, client, r.RunID, tc.fields)
			}
			before := readRow(t, client, r.RunID)
			tc.try(t, r.RunID)
			if !holdsSlot(t, client, r.RunID) {
				t.Fatal("the slot was freed")
			}
			after := readRow(t, client, r.RunID)
			if !maps.EqualFunc(before, after, reflect.DeepEqual) {
				t.Fatalf("row = %v\nwant  %v", after, before)
			}
		})
	}
}

// A failed removal stays on the row, and the claim after it starts without one.
func TestALaterClaimOfTheTicketCarriesNoOldRemoval(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	r := askedRun(t, q, client, "remove-later", dispatcher.StageBuild)
	must(t, q.FailRemoval(ctx, r, "cancel-refused"))
	if run := runningOf(t, q, r.RunID); !run.NotRemoved || run.Removing {
		t.Fatalf("running = %+v, want not removed", run)
	}
	resetLedger(t, client, 3)
	writeRow(t, client, r.RunID, map[string]any{stateField: "queued"})
	ok, _, err := q.TryClaim(ctx, r.RunID, queueAt, generousBudget, openFacts, dispatcher.Reservation{Stage: dispatcher.StageBuild})
	if err != nil || !ok {
		t.Fatalf("claimed %v, %v", ok, err)
	}
	if run := runningOf(t, q, r.RunID); run.NotRemoved || run.Removing {
		t.Fatalf("running = %+v, want no removal on the new claim", run)
	}
}

func TestARemovalMovesWithAClaimBuiltAgain(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	r := askedRun(t, q, client, "remove-rebuilt", dispatcher.StageBuild)
	must(t, q.RecordRemovalHeld(ctx, r, removeAt))
	must(t, q.RecordRemovalCancelSent(ctx, r, removeAt))
	must(t, q.RecordRemovalCancelled(ctx, r, removeAt))
	if _, err := q.RebuildClaim(ctx, r.RunID, 0, "", removeAt.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	now := listedRemoval(t, q, r.RunID)
	if now.Attempt != 1 || now.Ended || !now.Held || now.CancelSent || now.Cancelled ||
		now.WorkflowRunURL != "" || !now.RequestedAt.Equal(removeAt) {
		t.Fatalf("removal = %+v, want it on attempt 1, held, with no cancel sent or address", now)
	}
	rem, _ := readRow(t, client, r.RunID)[removalField].(map[string]any)
	if rem["requested_by"] != removeOwner {
		t.Fatalf("removal = %v, want its requester kept", rem)
	}
	for _, gone := range []string{"run_url", "cancel_sent_at", "cancelled_at"} {
		if _, has := rem[gone]; has {
			t.Fatalf("removal still has %s: %v", gone, rem)
		}
	}
	nextURL := "https://github.com/octo/scratch/actions/runs/8"
	claim := dispatcher.Claim{RunID: r.RunID, Stage: dispatcher.StageBuild, Attempt: 1, ClaimedAt: sweepClaimedAt}
	must(t, q.RecordStageRunURL(ctx, claim, nextURL))
	if now := listedRemoval(t, q, r.RunID); now.WorkflowRunURL != nextURL {
		t.Fatalf("removal = %+v, want the new dispatch's address %s", now, nextURL)
	}
}

func TestARequestedOnlyRemovalRebuiltClearsItsAbsentCancelFields(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	r := askedRun(t, q, client, "remove-rebuilt-requested", dispatcher.StageBuild)
	if _, err := q.RebuildClaim(ctx, r.RunID, 0, "", removeAt.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	now := listedRemoval(t, q, r.RunID)
	if now.Attempt != 1 || now.Ended || now.Held || now.CancelSent || now.Cancelled ||
		now.WorkflowRunURL != "" || !now.RequestedAt.Equal(removeAt) {
		t.Fatalf("removal = %+v, want it requested on attempt 1 with no address or cancel", now)
	}
	rem, _ := readRow(t, client, r.RunID)[removalField].(map[string]any)
	if rem["state"] != removalRequested || rem["requested_by"] != removeOwner {
		t.Fatalf("removal = %v, want its requested state and requester kept", rem)
	}
	for _, gone := range []string{"run_url", "cancel_sent_at", "cancelled_at"} {
		if _, has := rem[gone]; has {
			t.Fatalf("removal still has %s: %v", gone, rem)
		}
	}
	entry, ok := readLedgerDoc(t, client).Reservations[reservationKey(r.RunID, 1, dispatcher.StageBuild)]
	if !ok || entry.StageRunURL != "" {
		t.Fatalf("reservation = %+v (held %v), want the old address cleared", entry, ok)
	}
}

func TestAPlanStageRemovalRebuiltClearsItsDispatchAddress(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	r := askedRun(t, q, client, "remove-rebuilt-plan", dispatcher.StagePlan)
	must(t, q.RecordRemovalHeld(ctx, r, removeAt))
	must(t, q.RecordRemovalCancelSent(ctx, r, removeAt))
	must(t, q.RecordRemovalCancelled(ctx, r, removeAt))
	if _, err := q.RebuildClaim(ctx, r.RunID, 0, "", removeAt.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	now := listedRemoval(t, q, r.RunID)
	if now.Attempt != 1 || now.Ended || !now.Held || now.CancelSent || now.Cancelled ||
		now.WorkflowRunURL != "" || !now.RequestedAt.Equal(removeAt) {
		t.Fatalf("removal = %+v, want it held on attempt 1 with no cancel sent or address", now)
	}
	ledger := readLedgerDoc(t, client).Reservations
	if _, ok := ledger[reservationKey(r.RunID, 0, dispatcher.StagePlan)]; ok {
		t.Fatal("the old plan reservation was not dropped")
	}
	entry, ok := ledger[reservationKey(r.RunID, 1, dispatcher.StagePlan)]
	if !ok || entry.Stage != dispatcher.StagePlan || entry.Attempt != 1 || entry.StageRunURL != "" {
		t.Fatalf("reservation = %+v (held %v), want the plan claim moved with no address", entry, ok)
	}
}

func TestARemovalRebuiltClearsEveryReservationsDispatchAddress(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	r := askedRun(t, q, client, "remove-rebuilt-multi", dispatcher.StageBuild)
	ledger := readLedgerDoc(t, client)
	ledger.Reservations[reservationKey(r.RunID, 0, dispatcher.StagePlan)] = reservationEntry{
		TicketID: r.RunID, Repo: "octo/scratch", Stage: dispatcher.StagePlan, Attempt: 0,
		ClaimedAt: sweepClaimedAt, StageRunURL: "https://github.com/octo/scratch/actions/runs/9",
	}
	if _, err := client.Collection(settingsCollection).Doc(ledgerDocID).Set(ctx, ledger); err != nil {
		t.Fatal(err)
	}
	if _, err := q.RebuildClaim(ctx, r.RunID, 0, "", removeAt.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	moved := readLedgerDoc(t, client).Reservations
	for _, stage := range []string{dispatcher.StageBuild, dispatcher.StagePlan} {
		if _, ok := moved[reservationKey(r.RunID, 0, stage)]; ok {
			t.Fatalf("the old %s reservation was not dropped", stage)
		}
		entry, ok := moved[reservationKey(r.RunID, 1, stage)]
		if !ok || entry.Stage != stage || entry.Attempt != 1 || entry.StageRunURL != "" {
			t.Fatalf("%s reservation = %+v (held %v), want it moved with no address", stage, entry, ok)
		}
	}
}

func TestARemovalRebuiltThenEndedByItselfKeepsItsResult(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	r := askedRun(t, q, client, "remove-rebuilt-ended", dispatcher.StageBuild)
	must(t, q.RecordRemovalHeld(ctx, r, removeAt))
	must(t, q.RecordRemovalCancelSent(ctx, r, removeAt))
	if _, err := q.RebuildClaim(ctx, r.RunID, 0, "", removeAt); err != nil {
		t.Fatal(err)
	}
	now := listedRemoval(t, q, r.RunID)
	nextURL := "https://github.com/octo/scratch/actions/runs/8"
	claim := dispatcher.Claim{RunID: r.RunID, Stage: dispatcher.StageBuild, Attempt: 1, ClaimedAt: sweepClaimedAt}
	must(t, q.RecordStageRunURL(ctx, claim, nextURL))
	writeRow(t, client, r.RunID, map[string]any{outcomeField: "stopped", stopReasonField: "agent-timeout"})
	end, err := q.CompleteRemoval(ctx, now, dispatcher.RemovalFound{}, removeAt)
	if err != nil || !end.Kept {
		t.Fatalf("end = %+v, %v, want the new attempt's own result kept", end, err)
	}
	if row := readRow(t, client, r.RunID); cancelledRow(row) || holdsSlot(t, client, r.RunID) {
		t.Fatalf("row = %v, want the run kept and its slot freed", row)
	}
}

func TestARunNotBeingRemovedKeepsItsDispatchAddressWhenBuiltAgain(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	id := fresh("rebuild-not-removed")
	resetLedger(t, client, 3)
	claimAt(t, q, client, id, dispatcher.StageBuild)
	claim := dispatcher.Claim{RunID: id, Stage: dispatcher.StageBuild, ClaimedAt: sweepClaimedAt}
	must(t, q.RecordStageRunURL(ctx, claim, removeURL))
	if _, err := q.RebuildClaim(ctx, id, 0, "", removeAt); err != nil {
		t.Fatal(err)
	}
	entry, ok := readLedgerDoc(t, client).Reservations[reservationKey(id, 1, dispatcher.StageBuild)]
	if !ok || entry.StageRunURL != removeURL {
		t.Fatalf("reservation = %+v (held %v), want the dispatch address kept", entry, ok)
	}
	if _, asked := readRow(t, client, id)[removalField]; asked {
		t.Fatal("a run not being removed gained a removal")
	}
}

func TestRunningSaysWhichRunsEndedAndWhichAreBeingRemoved(t *testing.T) {
	q, client := queue(t)
	r := askedRun(t, q, client, "remove-running", dispatcher.StageBuild)
	if run := runningOf(t, q, r.RunID); !run.Removing || !run.RemoveRequestedAt.Equal(removeAt) || run.Ended || run.NotRemoved {
		t.Fatalf("running = %+v, want it being removed and not ended", run)
	}
	writeRow(t, client, r.RunID, map[string]any{outcomeField: "stopped"})
	if run := runningOf(t, q, r.RunID); !run.Ended {
		t.Fatalf("running = %+v, want it ended", run)
	}
}

func runningOf(t *testing.T, q *Queue, id string) Running {
	t.Helper()
	all, err := q.Running(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(all, func(r Running) bool { return r.RunID == id })
	if i < 0 {
		t.Fatalf("running = %+v, want %s", all, id)
	}
	return all[i]
}
