package store

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"cloud.google.com/go/firestore"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
	"github.com/alvintoh/forge-wingman/internal/runner"
)

// ClaimedRuns lists claimed runs with no outcome and the Actions run their
// current claim dispatched, read from the ledger beside the row. A run the owner
// is removing is left out: the removal ends it.
func (q *Queue) ClaimedRuns(ctx context.Context) ([]dispatcher.StageRun, error) {
	ledger, err := q.ledgerOutsideTx(ctx)
	if err != nil {
		return nil, err
	}
	byRun := map[string]reservationEntry{}
	for key, entry := range ledger.Reservations {
		if entry.StageRunURL == "" {
			continue
		}
		runID := reservationRunID(key)
		if previous, seen := byRun[runID]; seen && !entry.ClaimedAt.After(previous.ClaimedAt) {
			continue
		}
		byRun[runID] = entry
	}
	if len(byRun) == 0 {
		return nil, nil
	}
	refs := make([]*firestore.DocumentRef, 0, len(byRun))
	for _, id := range slices.Sorted(maps.Keys(byRun)) {
		refs = append(refs, q.client.Collection(runsCollection).Doc(id))
	}
	snaps, err := q.client.GetAll(ctx, refs)
	if err != nil {
		return nil, fmt.Errorf("reading the claimed runs: %w", err)
	}
	out := make([]dispatcher.StageRun, 0, len(snaps))
	for _, snap := range snaps {
		if !snap.Exists() {
			continue
		}
		row := snap.Data()
		entry := byRun[snap.Ref.ID]
		if str(row, stateField) != stateClaimed || str(row, outcomeField) != "" || str(row, stopReasonField) != "" || rowAttempt(row) != entry.Attempt || removing(row) {
			continue
		}
		out = append(out, dispatcher.StageRun{
			RunID: snap.Ref.ID, Ticket: str(row, ticketIDField), Repo: str(row, repoField),
			Stage: entry.Stage, Attempt: entry.Attempt, WorkflowRunURL: entry.StageRunURL,
		})
	}
	return out, nil
}

// SettleWorkflowEnded ends a claimed run whose workflow run completed with no
// outcome recorded: it records the stop, the workflow run URL and its stage,
// frees the claim's ledger reservations, and returns the Linear state the ticket
// held before the claim and whether it settled. A row that moved on, already recorded an outcome, is on another attempt or is
// being removed by the owner is left alone.
func (q *Queue) SettleWorkflowEnded(ctx context.Context, run dispatcher.StageRun, reason runner.StopReason, detail string, at time.Time) (string, bool, error) {
	rowRef := q.client.Collection(runsCollection).Doc(run.RunID)
	ledgerRef := q.ledgerRef()
	var ticketState string
	var settled bool
	err := q.client.RunTransaction(ctx, func(_ context.Context, tx *firestore.Transaction) error {
		ticketState, settled = "", false
		snap, err := tx.Get(rowRef)
		if status.Code(err) == codes.NotFound {
			return nil
		}
		if err != nil {
			return err
		}
		row := snap.Data()
		if str(row, stateField) != stateClaimed || hasEnded(row) || rowAttempt(row) != run.Attempt || removing(row) {
			return nil
		}
		ledger, err := q.readLedger(tx, ledgerRef)
		if err != nil {
			return err
		}
		if err := tx.Update(rowRef, append(workflowEndedUpdates(run, reason, detail, at),
			firestore.Update{Path: updatedAtField, Value: at},
		)); err != nil {
			return err
		}
		ticketState, settled = str(row, ticketStateField), true
		return dropReservations(tx, ledgerRef, ledger, run.RunID, run.Attempt)
	})
	if err != nil {
		return "", false, fmt.Errorf("settling run %s: %w", run.RunID, err)
	}
	return ticketState, settled, nil
}

// workflowEndedUpdates stops a row whose workflow run recorded no outcome.
func workflowEndedUpdates(run dispatcher.StageRun, reason runner.StopReason, detail string, at time.Time) []firestore.Update {
	return []firestore.Update{
		{Path: outcomeField, Value: string(runner.OutcomeStopped)},
		{Path: buildOutcomeField, Value: string(runner.OutcomeStopped)},
		{Path: stopReasonField, Value: string(reason)},
		{Path: stopDetailField, Value: detail},
		{Path: settledAtField, Value: at},
		{Path: workflowRunURLField, Value: run.WorkflowRunURL},
		{Path: workflowRunStageField, Value: run.Stage},
		{Path: ticketStateField, Value: firestore.Delete},
	}
}

// MinutesStoppedRuns lists every run stopped with the GitHub minutes reason
// and not yet resumed, in run id order.
func (q *Queue) MinutesStoppedRuns(ctx context.Context) ([]dispatcher.StageRun, error) {
	iter := q.client.Collection(runsCollection).
		Where(stopReasonField, "==", string(runner.StopGitHubMinutes)).
		Select(repoField, ticketIDField, stateField, outcomeField, stopReasonField,
			attemptField, workflowRunURLField, workflowRunStageField,
			cancelledByOwnerAtField, mergedByOwnerAtField, rewriteMergedAtField, removalField).
		Documents(ctx)
	defer iter.Stop()
	var out []dispatcher.StageRun
	for {
		snap, err := iter.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("listing the runs stopped for GitHub minutes: %w", err)
		}
		row := snap.Data()
		if str(row, stateField) != stateClaimed || str(row, stopReasonField) != string(runner.StopGitHubMinutes) || cancelledRow(row) || mergedRow(row) || removing(row) {
			continue
		}
		out = append(out, dispatcher.StageRun{
			RunID: snap.Ref.ID, Ticket: str(row, ticketIDField), Repo: str(row, repoField),
			Stage: str(row, workflowRunStageField), Attempt: rowAttempt(row),
			WorkflowRunURL: str(row, workflowRunURLField),
		})
	}
	slices.SortFunc(out, func(a, b dispatcher.StageRun) int { return strings.Compare(a.RunID, b.RunID) })
	return out, nil
}

// ResumeMinutesStopped returns a run stopped for GitHub minutes to the queue.
// With rerunURL non-empty it keeps the attempt so a rerun of that workflow run
// settles the same reservation and marks the claim for a rerun; otherwise it is
// the next attempt, recording note on the row so the run says it was rebuilt.
func (q *Queue) ResumeMinutesStopped(ctx context.Context, runID string, at time.Time, rerunURL, note string) (int, error) {
	rowRef := q.client.Collection(runsCollection).Doc(runID)
	ledgerRef := q.ledgerRef()
	var attempt int
	err := q.client.RunTransaction(ctx, func(_ context.Context, tx *firestore.Transaction) error {
		snap, err := tx.Get(rowRef)
		if status.Code(err) == codes.NotFound {
			return runner.ErrRecordNotFound
		}
		if err != nil {
			return err
		}
		row := snap.Data()
		if str(row, stopReasonField) != string(runner.StopGitHubMinutes) {
			return fmt.Errorf("run %s is not waiting on GitHub minutes", runID)
		}
		state, err := requeueState(row)
		if err != nil {
			return err
		}
		ledger, err := q.readLedger(tx, ledgerRef)
		if err != nil {
			return err
		}
		attempt = rowAttempt(row)
		updates := []firestore.Update{
			{Path: stateField, Value: state},
			{Path: updatedAtField, Value: at},
			{Path: claimedAtField, Value: firestore.Delete},
			{Path: waitingOnField, Value: firestore.Delete},
			{Path: deferralToldField, Value: firestore.Delete},
			{Path: outcomeField, Value: firestore.Delete},
			{Path: buildOutcomeField, Value: firestore.Delete},
			{Path: stopReasonField, Value: firestore.Delete},
			{Path: stopDetailField, Value: firestore.Delete},
			{Path: transientField, Value: firestore.Delete},
			{Path: ticketStateField, Value: firestore.Delete},
			{Path: queuedAtField, Value: at},
			{Path: decisionModeField, Value: firestore.Delete},
			{Path: prHeadSHAField, Value: firestore.Delete},
			{Path: checksResultField, Value: firestore.Delete},
			{Path: workflowRunURLField, Value: firestore.Delete},
			{Path: workflowRunStageField, Value: firestore.Delete},
		}
		if state == stateQueued {
			updates = append(updates,
				firestore.Update{Path: ticketChangedAtField, Value: firestore.Delete},
				firestore.Update{Path: ticketChangedBodyField, Value: firestore.Delete})
		}
		if rerunURL != "" {
			updates = append(updates,
				firestore.Update{Path: resumeURLField, Value: rerunURL},
				firestore.Update{Path: resumeNoteField, Value: firestore.Delete})
		} else {
			attempt++
			updates = append(updates,
				firestore.Update{Path: attemptField, Value: attempt},
				firestore.Update{Path: resumeURLField, Value: firestore.Delete})
			if note != "" {
				updates = append(updates, firestore.Update{Path: resumeNoteField, Value: note})
			} else {
				updates = append(updates, firestore.Update{Path: resumeNoteField, Value: firestore.Delete})
			}
		}
		if err := tx.Update(rowRef, updates); err != nil {
			return err
		}
		return dropReservations(tx, ledgerRef, ledger, runID, rowAttempt(row))
	})
	if err != nil {
		return 0, fmt.Errorf("resuming run %s after GitHub minutes: %w", runID, err)
	}
	return attempt, nil
}

// RebuildClaim moves a claimed run whose saved-result rerun was refused onto
// its next attempt, rebooking the claim's reservation there and recording note,
// so a fresh dispatch gets a fresh attempt name and completions object. A
// removal under way moves with the claim, keeping its request and hold but
// losing its run address and cancel state to start again for the new attempt.
func (q *Queue) RebuildClaim(ctx context.Context, runID string, attempt int, note string, at time.Time) (int, error) {
	rowRef := q.client.Collection(runsCollection).Doc(runID)
	ledgerRef := q.ledgerRef()
	next := attempt + 1
	err := q.client.RunTransaction(ctx, func(_ context.Context, tx *firestore.Transaction) error {
		snap, err := tx.Get(rowRef)
		if status.Code(err) == codes.NotFound {
			return runner.ErrRecordNotFound
		}
		if err != nil {
			return err
		}
		row := snap.Data()
		if str(row, stateField) != stateClaimed || rowAttempt(row) != attempt || hasEnded(row) {
			return fmt.Errorf("run %s is not on the claimed attempt %d", runID, attempt)
		}
		ledger, err := q.readLedger(tx, ledgerRef)
		if err != nil {
			return err
		}
		keys := ledger.reservedKeys(runID, attempt)
		if len(keys) == 0 {
			return fmt.Errorf("run %s holds no reservation at attempt %d", runID, attempt)
		}
		beingRemoved := removing(row)
		moved := make(map[string]reservationEntry, len(keys))
		for _, key := range keys {
			entry := ledger.Reservations[key]
			delete(ledger.Reservations, key)
			entry.Attempt = next
			if beingRemoved {
				entry.StageRunURL = ""
			}
			moved[reservationKey(runID, next, entry.Stage)] = entry
		}
		for key, entry := range moved {
			ledger.Reservations[key] = entry
		}
		if err := tx.Set(ledgerRef, ledger); err != nil {
			return err
		}
		updates := []firestore.Update{
			{Path: attemptField, Value: next},
			{Path: updatedAtField, Value: at},
			{Path: resumeURLField, Value: firestore.Delete},
		}
		if note != "" {
			updates = append(updates, firestore.Update{Path: resumeNoteField, Value: note})
		} else {
			updates = append(updates, firestore.Update{Path: resumeNoteField, Value: firestore.Delete})
		}
		// The claim is the same one, so a removal asked of it moves with it and
		// starts again for the new attempt with no cancel sent or old address.
		if beingRemoved {
			updates = append(updates,
				firestore.Update{Path: removalField + ".attempt", Value: next},
				firestore.Update{Path: removalField + ".run_url", Value: firestore.Delete},
				firestore.Update{Path: removalField + ".cancel_sent_at", Value: firestore.Delete},
				firestore.Update{Path: removalField + ".cancelled_at", Value: firestore.Delete},
			)
		}
		return tx.Update(rowRef, updates)
	})
	if err != nil {
		return 0, fmt.Errorf("moving run %s to its next rebuild attempt: %w", runID, err)
	}
	return next, nil
}
