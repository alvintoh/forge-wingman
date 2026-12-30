package store

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"cloud.google.com/go/firestore"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
	"github.com/alvintoh/forge-wingman/internal/money"
	"github.com/alvintoh/forge-wingman/internal/runner"
)

func seedRemovable(t *testing.T, client *firestore.Client, id string) {
	t.Helper()
	seedRow(t, client, id, map[string]any{
		ticketIDField: id, repoField: "octo/scratch", stateField: stateClaimed,
		ticketTitleField: "Build the widget",
	})
	seedLedger(t, client, 1, bookedReservations(reservationEntry{
		TicketID: id, Repo: "octo/scratch", Stage: dispatcher.StageBuild, ClaimedAt: queueAt,
		ProviderCostMicros: money.Dollar, RunnerMinutes: 4,
		StageRunURL: "https://github.com/octo/scratch/actions/runs/7",
	}))
}

func TestRecordRemoveRecordsOnceAndKeepsAnActiveRequest(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	id := fresh("remove-request")
	forget(t, client, id)
	seedRemovable(t, client, id)
	at := queueAt.Add(time.Minute)
	status, err := q.RecordRemove(ctx, id, "owner@example.com", at)
	if err != nil || status != RemoveRequested {
		t.Fatalf("RecordRemove = %q, %v, want requested", status, err)
	}
	second, err := q.RecordRemove(ctx, id, "other@example.com", at.Add(time.Minute))
	if err != nil || second != RemoveAlreadyRequested {
		t.Fatalf("second RecordRemove = %q, %v, want already-requested", second, err)
	}
	row := readRow(t, client, id)
	if row[removeStateField] != RemoveStateRequested || row[removeRequestedByField] != "owner@example.com" {
		t.Fatalf("row removal = %v/%v, want the first owner's request", row[removeStateField], row[removeRequestedByField])
	}
	if got, _ := row[removeRequestedAtField].(time.Time); !got.Equal(at) {
		t.Fatalf("requested_at = %v, want %v", got, at)
	}
}

func TestRecordRemoveRetriesAFailedOrStaleRequest(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	id := fresh("remove-retry")
	forget(t, client, id)
	seedRemovable(t, client, id)
	at := queueAt.Add(time.Minute)
	if _, err := q.RecordRemove(ctx, id, "owner@example.com", at); err != nil {
		t.Fatal(err)
	}
	if err := q.FailRemoval(ctx, id, "cancel-refused", at.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	status, err := q.RecordRemove(ctx, id, "owner@example.com", at.Add(2*time.Minute))
	if err != nil || status != RemoveRequested {
		t.Fatalf("retry after failure = %q, %v, want requested", status, err)
	}
	row := readRow(t, client, id)
	if row[removeStateField] != RemoveStateRequested || row[removeFailedAtField] != nil {
		t.Fatalf("row after retry = %v/%v, want the failure cleared", row[removeStateField], row[removeFailedAtField])
	}
	// A request nobody acted on within the timeout may be asked again too.
	longAgo := queueAt.Add(-2 * RemoveActTimeout)
	if _, err := client.Collection(runsCollection).Doc(id).Update(ctx, []firestore.Update{
		{Path: removeRequestedAtField, Value: longAgo},
	}); err != nil {
		t.Fatal(err)
	}
	status, err = q.RecordRemove(ctx, id, "owner@example.com", at.Add(3*time.Minute))
	if err != nil || status != RemoveRequested {
		t.Fatalf("retry after timeout = %q, %v, want requested", status, err)
	}
}

func TestRecordRemoveRefusesARunNotRunning(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	id := fresh("remove-not-running")
	forget(t, client, id)
	seedRow(t, client, id, map[string]any{ticketIDField: id, repoField: "octo/scratch", stateField: stateClaimed})
	resetLedger(t, client, 1)
	_, err := q.RecordRemove(ctx, id, "owner@example.com", queueAt)
	if !errors.Is(err, ErrRunNotRunning) {
		t.Fatalf("RecordRemove = %v, want ErrRunNotRunning", err)
	}
	if _, err := q.RecordRemove(ctx, fresh("remove-absent"), "owner@example.com", queueAt); !errors.Is(err, runner.ErrRecordNotFound) {
		t.Fatalf("RecordRemove of an absent run = %v, want ErrRecordNotFound", err)
	}
}

func TestCompleteRemovalNeedsTheHoldAndFreesTheSlot(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	id := fresh("remove-complete")
	forget(t, client, id)
	seedRemovable(t, client, id)
	at := queueAt.Add(time.Minute)
	if _, err := q.RecordRemove(ctx, id, "owner@example.com", at); err != nil {
		t.Fatal(err)
	}
	if _, err := q.CompleteRemoval(ctx, id, at.Add(time.Second)); !errors.Is(err, ErrRemovalNotHeld) {
		t.Fatalf("CompleteRemoval before hold = %v, want ErrRemovalNotHeld", err)
	}
	if err := q.RecordRemovalHeld(ctx, id, at.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	preserved, err := q.CompleteRemoval(ctx, id, at.Add(2*time.Second))
	if err != nil || preserved {
		t.Fatalf("CompleteRemoval = %v, %v, want no preserved result", preserved, err)
	}
	row := readRow(t, client, id)
	if row[removedAtField] == nil || row[removedByField] != "owner@example.com" {
		t.Fatalf("removed = %v/%v, want the removal recorded", row[removedAtField], row[removedByField])
	}
	if row[removeStateField] != nil {
		t.Fatalf("remove_state = %v, want the request cleared", row[removeStateField])
	}
	if str(row, outcomeField) != string(runner.OutcomeStopped) || str(row, stopReasonField) != "" {
		t.Fatalf("outcome/stop = %v/%v, want a stopped run drawn as removed", row[outcomeField], row[stopReasonField])
	}
	if got, _ := row[settledAtField].(time.Time); !got.Equal(at.Add(2 * time.Second)) {
		t.Fatalf("settled_at = %v, want the removal's moment", got)
	}
	if _, ok := readLedgerDoc(t, client).Reservations[reservationKey(id, 0, dispatcher.StageBuild)]; ok {
		t.Fatal("the removal left the reservation holding its slot")
	}
	removed, err := q.Removed(ctx, queueAt.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(removed, func(r RemovedRun) bool { return r.Ticket == id }) {
		t.Fatalf("removed = %+v, want %s named", removed, id)
	}
}

func TestCompleteRemovalKeepsARealResult(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	id := fresh("remove-preserve")
	forget(t, client, id)
	seedRow(t, client, id, map[string]any{
		ticketIDField: id, repoField: "octo/scratch", stateField: stateClaimed,
		outcomeField: string(runner.OutcomePROpened), settledProviderCostField: int64(1234),
		settledRunnerMinutesField: int64(7),
	})
	seedLedger(t, client, 1, bookedReservations(reservationEntry{
		TicketID: id, Repo: "octo/scratch", Stage: dispatcher.StageBuild, ClaimedAt: queueAt,
	}))
	at := queueAt.Add(time.Minute)
	if _, err := q.RecordRemove(ctx, id, "owner@example.com", at); err != nil {
		t.Fatal(err)
	}
	if err := q.RecordRemovalHeld(ctx, id, at); err != nil {
		t.Fatal(err)
	}
	preserved, err := q.CompleteRemoval(ctx, id, at.Add(time.Second))
	if err != nil || !preserved {
		t.Fatalf("CompleteRemoval = %v, %v, want the real result preserved", preserved, err)
	}
	row := readRow(t, client, id)
	if str(row, outcomeField) != string(runner.OutcomePROpened) {
		t.Fatalf("outcome = %v, want the opened PR kept", row[outcomeField])
	}
	if row[settledProviderCostField] != int64(1234) || row[settledRunnerMinutesField] != int64(7) {
		t.Fatalf("cost = %v/%v, want the run's cost kept", row[settledProviderCostField], row[settledRunnerMinutesField])
	}
}

func TestFailRemovalMarksItWhileKeepingTheSlot(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	id := fresh("remove-failed")
	forget(t, client, id)
	seedRemovable(t, client, id)
	at := queueAt.Add(time.Minute)
	if _, err := q.RecordRemove(ctx, id, "owner@example.com", at); err != nil {
		t.Fatal(err)
	}
	if err := q.FailRemoval(ctx, id, "cancel-refused", at.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	row := readRow(t, client, id)
	if row[removeStateField] != RemoveStateFailed || row[removeFailureField] != "cancel-refused" {
		t.Fatalf("row = %v/%v, want the failure recorded", row[removeStateField], row[removeFailureField])
	}
	if _, ok := readLedgerDoc(t, client).Reservations[reservationKey(id, 0, dispatcher.StageBuild)]; !ok {
		t.Fatal("a failed removal dropped the run's slot")
	}
}

func TestRemovalsListsPendingRequestsWithTheirReservation(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	id := fresh("remove-list")
	forget(t, client, id)
	seedRemovable(t, client, id)
	at := queueAt.Add(time.Minute)
	if _, err := q.RecordRemove(ctx, id, "owner@example.com", at); err != nil {
		t.Fatal(err)
	}
	if err := q.RecordRemovalHeld(ctx, id, at.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	got, err := q.Removals(ctx)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(got, func(r dispatcher.Removal) bool { return r.RunID == id })
	if i < 0 {
		t.Fatalf("removals = %+v, want %s", got, id)
	}
	r := got[i]
	if r.Ticket != id || r.Repo != "octo/scratch" || !r.Held || r.Cancelled || r.Ended ||
		r.StageRunURL != "https://github.com/octo/scratch/actions/runs/7" {
		t.Fatalf("removal = %+v, want the held request with its reservation's run", r)
	}
}
