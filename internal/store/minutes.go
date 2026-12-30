package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"cloud.google.com/go/firestore"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
	"github.com/alvintoh/forge-wingman/internal/runner"
)

// ClaimedRuns lists claimed runs with no outcome and the Actions run their
// current claim dispatched, read from the ledger beside the row.
func (q *Queue) ClaimedRuns(ctx context.Context) ([]dispatcher.ClaimedRun, error) {
	ledger, err := q.ledgerOutsideTx(ctx)
	if err != nil {
		return nil, err
	}
	type claimedEntry struct {
		entry reservationEntry
	}
	byRun := map[string]claimedEntry{}
	for key, entry := range ledger.Reservations {
		if entry.StageRunURL == "" {
			continue
		}
		runID := reservationRunID(key)
		previous, seen := byRun[runID]
		if seen && !entry.ClaimedAt.After(previous.entry.ClaimedAt) {
			continue
		}
		byRun[runID] = claimedEntry{entry: entry}
	}
	if len(byRun) == 0 {
		return nil, nil
	}
	ids := make([]string, 0, len(byRun))
	for id := range byRun {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	refs := make([]*firestore.DocumentRef, 0, len(ids))
	for _, id := range ids {
		refs = append(refs, q.client.Collection(runsCollection).Doc(id))
	}
	snaps, err := q.client.GetAll(ctx, refs)
	if err != nil {
		return nil, fmt.Errorf("reading the claimed runs: %w", err)
	}
	out := make([]dispatcher.ClaimedRun, 0, len(snaps))
	for _, snap := range snaps {
		if !snap.Exists() {
			continue
		}
		row := snap.Data()
		entry := byRun[snap.Ref.ID].entry
		if str(row, stateField) != stateClaimed || str(row, outcomeField) != "" || str(row, stopReasonField) != "" || rowAttempt(row) != entry.Attempt {
			continue
		}
		out = append(out, dispatcher.ClaimedRun{
			RunID: snap.Ref.ID, Ticket: str(row, ticketIDField), Repo: str(row, repoField),
			Stage: entry.Stage, Attempt: entry.Attempt, WorkflowRunURL: entry.StageRunURL,
		})
	}
	slices.SortFunc(out, func(a, b dispatcher.ClaimedRun) int {
		if a.RunID < b.RunID {
			return -1
		}
		if a.RunID > b.RunID {
			return 1
		}
		return 0
	})
	return out, nil
}

// SettleWorkflowEnded ends a claimed run whose workflow run completed with no
// outcome recorded: it records the stop, the workflow run URL and its stage,
// frees the claim's ledger reservations, and reports whether it settled. A row
// that moved on, already recorded an outcome, or is on another attempt is left
// alone.
func (q *Queue) SettleWorkflowEnded(ctx context.Context, runID string, attempt int, reason runner.StopReason, detail, workflowRunURL, stage string, at time.Time) (dispatcher.WorkflowSettled, bool, error) {
	rowRef := q.client.Collection(runsCollection).Doc(runID)
	ledgerRef := q.ledgerRef()
	var out dispatcher.WorkflowSettled
	var settled bool
	err := q.client.RunTransaction(ctx, func(_ context.Context, tx *firestore.Transaction) error {
		out, settled = dispatcher.WorkflowSettled{}, false
		snap, err := tx.Get(rowRef)
		if status.Code(err) == codes.NotFound {
			return nil
		}
		if err != nil {
			return err
		}
		row := snap.Data()
		if str(row, stateField) != stateClaimed || hasEnded(row) || rowAttempt(row) != attempt {
			return nil
		}
		ledger, err := q.readLedger(tx, ledgerRef)
		if err != nil {
			return err
		}
		out = dispatcher.WorkflowSettled{
			RunID: runID, Ticket: str(row, ticketIDField), Repo: str(row, repoField),
			Stage: stage, Attempt: attempt, TicketState: str(row, ticketStateField),
		}
		if err := tx.Update(rowRef, []firestore.Update{
			{Path: outcomeField, Value: string(runner.OutcomeStopped)},
			{Path: buildOutcomeField, Value: string(runner.OutcomeStopped)},
			{Path: stopReasonField, Value: string(reason)},
			{Path: stopDetailField, Value: detail},
			{Path: settledAtField, Value: at},
			{Path: updatedAtField, Value: at},
			{Path: workflowRunURLField, Value: workflowRunURL},
			{Path: workflowRunStageField, Value: stage},
			{Path: ticketStateField, Value: firestore.Delete},
		}); err != nil {
			return err
		}
		settled = true
		return dropReservations(tx, ledgerRef, ledger, runID, attempt)
	})
	if err != nil {
		return dispatcher.WorkflowSettled{}, false, fmt.Errorf("settling workflow run %s: %w", runID, err)
	}
	return out, settled, nil
}

// MinutesStoppedRuns lists every run stopped with the GitHub minutes reason
// and not yet resumed, in run id order.
func (q *Queue) MinutesStoppedRuns(ctx context.Context) ([]dispatcher.MinutesStoppedRun, error) {
	iter := q.client.Collection(runsCollection).
		Where(stopReasonField, "==", string(runner.StopGitHubMinutes)).
		Select(repoField, ticketIDField, stateField, outcomeField, stopReasonField,
			attemptField, workflowRunURLField, workflowRunStageField,
			cancelledByOwnerAtField, mergedByOwnerAtField, rewriteMergedAtField).
		Documents(ctx)
	defer iter.Stop()
	var out []dispatcher.MinutesStoppedRun
	for {
		snap, err := iter.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("listing the runs stopped for GitHub minutes: %w", err)
		}
		row := snap.Data()
		if str(row, stateField) != stateClaimed || str(row, stopReasonField) != string(runner.StopGitHubMinutes) || cancelledRow(row) || mergedRow(row) {
			continue
		}
		out = append(out, dispatcher.MinutesStoppedRun{
			RunID: snap.Ref.ID, Ticket: str(row, ticketIDField), Repo: str(row, repoField),
			Stage: str(row, workflowRunStageField), Attempt: rowAttempt(row),
			WorkflowRunURL: str(row, workflowRunURLField),
		})
	}
	slices.SortFunc(out, func(a, b dispatcher.MinutesStoppedRun) int {
		if a.RunID < b.RunID {
			return -1
		}
		if a.RunID > b.RunID {
			return 1
		}
		return 0
	})
	return out, nil
}

// ResumeMinutesStopped returns a run stopped for GitHub minutes to the queue.
// With rerunURL non-empty it keeps the attempt so a rerun of that workflow run
// settles the same reservation and marks the claim for a rerun; otherwise it is
// the next attempt, recording note on the row so the run says it was rebuilt.
func (q *Queue) ResumeMinutesStopped(ctx context.Context, runID string, at time.Time, rerunURL, note string) (dispatcher.MinutesResumed, error) {
	rowRef := q.client.Collection(runsCollection).Doc(runID)
	ledgerRef := q.ledgerRef()
	var result dispatcher.MinutesResumed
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
		attempt := rowAttempt(row)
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
		result = dispatcher.MinutesResumed{State: state, Attempt: attempt, TicketState: str(row, ticketStateField)}
		return dropReservations(tx, ledgerRef, ledger, runID, rowAttempt(row))
	})
	if err != nil {
		return dispatcher.MinutesResumed{}, fmt.Errorf("resuming run %s after GitHub minutes: %w", runID, err)
	}
	return result, nil
}

// RebuildClaim moves a claimed run whose saved-result rerun was refused onto
// its next attempt, rebooking the claim's reservation there and recording note,
// so a fresh dispatch gets a fresh attempt name and completions object.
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
		moved := make(map[string]reservationEntry, len(keys))
		for _, key := range keys {
			entry := ledger.Reservations[key]
			delete(ledger.Reservations, key)
			entry.Attempt = next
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
		return tx.Update(rowRef, updates)
	})
	if err != nil {
		return 0, fmt.Errorf("moving run %s to its next rebuild attempt: %w", runID, err)
	}
	return next, nil
}
