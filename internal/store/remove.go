package store

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"cloud.google.com/go/firestore"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
	"github.com/alvintoh/forge-wingman/internal/runner"
)

// The fields a run row carries while its owner asks for it to be removed from
// the running list. They sit outside runner.Record so Finalize cannot clear
// them; CompleteRemoval deletes them once the slot is free.
const (
	removeStateField       = "remove_state"
	removeRequestedAtField = "remove_requested_at"
	removeRequestedByField = "remove_requested_by"
	removeActedAtField     = "remove_acted_at"
	removeHeldAtField      = "remove_held_at"
	removeCancelledAtField = "remove_cancelled_at"
	removeFailedAtField    = "remove_failed_at"
	removeFailureField     = "remove_failure"
	removedAtField         = "removed_at"
	removedByField         = "removed_by"
	stageRunStateField     = "stage_run_state"
)

// The removal request's states as the row stores them.
const (
	RemoveStateRequested = "requested"
	RemoveStateStopping  = "stopping"
	RemoveStateFailed    = "failed"
)

// The answers RecordRemove gives its caller.
const (
	RemoveRequested        = "requested"
	RemoveAlreadyRequested = "already-requested"
	RemoveAlreadyRemoved   = "already-removed"
)

// RemoveActTimeout is how long a request may wait for the dispatcher to act on
// it before the running view reports it as not removed.
const RemoveActTimeout = 30 * time.Minute

// RemovedNoticeWindow is how long the running view names a run that was
// removed from the list.
const RemovedNoticeWindow = 10 * time.Minute

// The reasons a removal is refused.
var (
	ErrRunNotRunning  = errors.New("run is not running")
	ErrRemovalNotHeld = dispatcher.ErrRemovalNotHeld
)

// RemovedRun is one run recently removed from the running list.
type RemovedRun struct {
	Ticket string
	At     time.Time
}

// RecordRemove records the owner's request to remove run id from the running
// list, without touching GitHub. The row is read and written in one
// transaction, so a request already under way is kept rather than reset: a
// second press answers already-requested and sends nothing new. A failed
// request, or one the dispatcher has not acted on within RemoveActTimeout, may
// be asked again, which resets its clock for a new attempt. An absent row is
// runner.ErrRecordNotFound; a run holding no reservation is ErrRunNotRunning.
func (q *Queue) RecordRemove(ctx context.Context, id, by string, at time.Time) (string, error) {
	rowRef := q.client.Collection(runsCollection).Doc(id)
	ledgerRef := q.ledgerRef()
	answer := ""
	err := q.client.RunTransaction(ctx, func(ctx context.Context, tx *firestore.Transaction) error {
		answer = ""
		snap, err := tx.Get(rowRef)
		if status.Code(err) == codes.NotFound {
			return fmt.Errorf("%s: %w", id, runner.ErrRecordNotFound)
		}
		if err != nil {
			return err
		}
		row := snap.Data()
		if removedRow(row) {
			answer = RemoveAlreadyRemoved
			return nil
		}
		ledger, err := q.readLedger(tx, ledgerRef)
		if err != nil {
			return err
		}
		_, _, running := ledger.reservation(id, rowAttempt(row))
		state := str(row, removeStateField)
		requestedAt, _ := row[removeRequestedAtField].(time.Time)
		actedAt, _ := row[removeActedAtField].(time.Time)
		stale := state == RemoveStateRequested && actedAt.IsZero() && !requestedAt.IsZero() && at.Sub(requestedAt) > RemoveActTimeout
		switch state {
		case RemoveStateRequested, RemoveStateStopping:
			if !stale {
				answer = RemoveAlreadyRequested
				return nil
			}
		case RemoveStateFailed:
			if !running {
				return fmt.Errorf("run %s is not running: %w", id, ErrRunNotRunning)
			}
		}
		if state == RemoveStateRequested && stale && !running {
			return fmt.Errorf("run %s is not running: %w", id, ErrRunNotRunning)
		}
		if state == "" && !running {
			return fmt.Errorf("run %s is not running: %w", id, ErrRunNotRunning)
		}
		updates := []firestore.Update{
			{Path: removeStateField, Value: RemoveStateRequested},
			{Path: removeRequestedAtField, Value: at},
			{Path: removeRequestedByField, Value: by},
			{Path: removeActedAtField, Value: firestore.Delete},
			{Path: removeCancelledAtField, Value: firestore.Delete},
			{Path: removeFailedAtField, Value: firestore.Delete},
			{Path: removeFailureField, Value: firestore.Delete},
		}
		if state != RemoveStateFailed {
			updates = append(updates, firestore.Update{Path: removeHeldAtField, Value: firestore.Delete})
		}
		if err := tx.Update(rowRef, updates); err != nil {
			return err
		}
		answer = RemoveRequested
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("recording the removal of run %s: %w", id, err)
	}
	return answer, nil
}

// RecordRemovalHeld records that the dispatcher put the ticket's hold on before
// freeing the run's slot, and that it acted on the request at at.
func (q *Queue) RecordRemovalHeld(ctx context.Context, id string, at time.Time) error {
	ref := q.client.Collection(runsCollection).Doc(id)
	return q.client.RunTransaction(ctx, func(_ context.Context, tx *firestore.Transaction) error {
		snap, err := tx.Get(ref)
		if status.Code(err) == codes.NotFound {
			return nil
		}
		if err != nil {
			return err
		}
		row := snap.Data()
		if state := str(row, removeStateField); state != RemoveStateRequested && state != RemoveStateStopping {
			return nil
		}
		updates := []firestore.Update{{Path: removeHeldAtField, Value: at}}
		if actedAt, _ := row[removeActedAtField].(time.Time); actedAt.IsZero() {
			updates = append(updates, firestore.Update{Path: removeActedAtField, Value: at})
		}
		if err := tx.Update(ref, updates); err != nil {
			return err
		}
		return nil
	})
}

// RecordRemovalCancelled records that GitHub accepted the workflow run's
// cancellation and the request is waiting for the run to end.
func (q *Queue) RecordRemovalCancelled(ctx context.Context, id string, at time.Time) error {
	ref := q.client.Collection(runsCollection).Doc(id)
	return q.client.RunTransaction(ctx, func(_ context.Context, tx *firestore.Transaction) error {
		snap, err := tx.Get(ref)
		if status.Code(err) == codes.NotFound {
			return nil
		}
		if err != nil {
			return err
		}
		row := snap.Data()
		if state := str(row, removeStateField); state != RemoveStateRequested && state != RemoveStateStopping {
			return nil
		}
		updates := []firestore.Update{
			{Path: removeStateField, Value: RemoveStateStopping},
			{Path: removeCancelledAtField, Value: at},
		}
		if actedAt, _ := row[removeActedAtField].(time.Time); actedAt.IsZero() {
			updates = append(updates, firestore.Update{Path: removeActedAtField, Value: at})
		}
		if err := tx.Update(ref, updates); err != nil {
			return err
		}
		return nil
	})
}

// FailRemoval marks the request failed while the run keeps its slot, so the
// running view says the build could not be stopped.
func (q *Queue) FailRemoval(ctx context.Context, id, reason string, at time.Time) error {
	ref := q.client.Collection(runsCollection).Doc(id)
	return q.client.RunTransaction(ctx, func(_ context.Context, tx *firestore.Transaction) error {
		snap, err := tx.Get(ref)
		if status.Code(err) == codes.NotFound {
			return nil
		}
		if err != nil {
			return err
		}
		row := snap.Data()
		if state := str(row, removeStateField); state != RemoveStateRequested && state != RemoveStateStopping {
			return nil
		}
		updates := []firestore.Update{
			{Path: removeStateField, Value: RemoveStateFailed},
			{Path: removeFailedAtField, Value: at},
			{Path: removeFailureField, Value: reason},
		}
		if actedAt, _ := row[removeActedAtField].(time.Time); actedAt.IsZero() {
			updates = append(updates, firestore.Update{Path: removeActedAtField, Value: at})
		}
		if err := tx.Update(ref, updates); err != nil {
			return err
		}
		return nil
	})
}

// RecordStageRunState records what the dispatcher last learned of the Actions
// run on the claim's reservation entry. An entry no longer held is left as it is.
func (q *Queue) RecordStageRunState(ctx context.Context, runID string, attempt int, stage, state string) error {
	key := reservationKey(runID, attempt, stage)
	ledgerRef := q.ledgerRef()
	err := q.client.RunTransaction(ctx, func(ctx context.Context, tx *firestore.Transaction) error {
		ledger, err := q.readLedger(tx, ledgerRef)
		if err != nil {
			return err
		}
		if _, ok := ledger.Reservations[key]; !ok {
			return nil
		}
		return tx.Update(ledgerRef, []firestore.Update{
			{FieldPath: firestore.FieldPath{"reservations", key, stageRunStateField}, Value: state},
		})
	})
	if err != nil {
		return fmt.Errorf("recording the stage state of run %s: %w", runID, err)
	}
	return nil
}

// CompleteRemoval frees the run's slot after the owner's hold is recorded on its
// ticket: it drops the ledger reservations and records the removal on the row.
// A run that had already recorded a real result keeps it; one that had none is
// settled as stopped, so the history draws it as removed by the owner. The
// request is cleared. The hold must be recorded first (ErrRemovalNotHeld), so
// the slot can never free before the ticket is held. A row that is absent or
// already removed writes nothing.
func (q *Queue) CompleteRemoval(ctx context.Context, id string, at time.Time) (bool, error) {
	rowRef := q.client.Collection(runsCollection).Doc(id)
	ledgerRef := q.ledgerRef()
	preserved := false
	err := q.client.RunTransaction(ctx, func(ctx context.Context, tx *firestore.Transaction) error {
		preserved = false
		snap, err := tx.Get(rowRef)
		if status.Code(err) == codes.NotFound {
			return nil
		}
		if err != nil {
			return err
		}
		row := snap.Data()
		if removedRow(row) {
			return nil
		}
		if heldAt, _ := row[removeHeldAtField].(time.Time); heldAt.IsZero() {
			return ErrRemovalNotHeld
		}
		ledger, err := q.readLedger(tx, ledgerRef)
		if err != nil {
			return err
		}
		preserved = removalKeepsResult(row)
		updates := []firestore.Update{
			{Path: removedAtField, Value: at},
			{Path: removedByField, Value: str(row, removeRequestedByField)},
			{Path: updatedAtField, Value: at},
			{Path: removeStateField, Value: firestore.Delete},
			{Path: removeRequestedAtField, Value: firestore.Delete},
			{Path: removeRequestedByField, Value: firestore.Delete},
			{Path: removeActedAtField, Value: firestore.Delete},
			{Path: removeHeldAtField, Value: firestore.Delete},
			{Path: removeCancelledAtField, Value: firestore.Delete},
			{Path: removeFailedAtField, Value: firestore.Delete},
			{Path: removeFailureField, Value: firestore.Delete},
		}
		if !preserved {
			updates = append(updates,
				firestore.Update{Path: outcomeField, Value: string(runner.OutcomeStopped)},
				firestore.Update{Path: buildOutcomeField, Value: string(runner.OutcomeStopped)},
				firestore.Update{Path: stopReasonField, Value: firestore.Delete},
				firestore.Update{Path: stopDetailField, Value: firestore.Delete},
			)
		}
		if settledAt, _ := row[settledAtField].(time.Time); settledAt.IsZero() {
			updates = append(updates, firestore.Update{Path: settledAtField, Value: at})
		}
		if err := tx.Update(rowRef, updates); err != nil {
			return err
		}
		return dropReservations(tx, ledgerRef, ledger, id, rowAttempt(row))
	})
	if err != nil {
		return false, fmt.Errorf("completing the removal of run %s: %w", id, err)
	}
	return preserved, nil
}

// Removed lists the runs removed from the running list at or after since, in
// ticket order, for the line under the running heading.
func (q *Queue) Removed(ctx context.Context, since time.Time) ([]RemovedRun, error) {
	iter := q.client.Collection(runsCollection).Where(removedAtField, ">", since).Documents(ctx)
	defer iter.Stop()
	var out []RemovedRun
	for {
		snap, err := iter.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("listing the removed runs: %w", err)
		}
		row := snap.Data()
		at, _ := row[removedAtField].(time.Time)
		out = append(out, RemovedRun{Ticket: str(row, ticketIDField), At: at})
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].At.Equal(out[j].At) {
			return out[i].At.Before(out[j].At)
		}
		return out[i].Ticket < out[j].Ticket
	})
	return out, nil
}

// Removals lists the run rows carrying a removal request the dispatcher still
// has to act on, with the reservation they hold and what the row already
// records of the run.
func (q *Queue) Removals(ctx context.Context) ([]dispatcher.Removal, error) {
	ledger, err := q.ledgerOutsideTx(ctx)
	if err != nil {
		return nil, err
	}
	iter := q.client.Collection(runsCollection).
		Where(removeStateField, "in", []string{RemoveStateRequested, RemoveStateStopping}).
		Documents(ctx)
	defer iter.Stop()
	var out []dispatcher.Removal
	for {
		snap, err := iter.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("listing the removal requests: %w", err)
		}
		row := snap.Data()
		id := snap.Ref.ID
		attempt := rowAttempt(row)
		_, entry, has := ledger.reservation(id, attempt)
		requestedAt, _ := row[removeRequestedAtField].(time.Time)
		heldAt, _ := row[removeHeldAtField].(time.Time)
		cancelledAt, _ := row[removeCancelledAtField].(time.Time)
		stageURL := entry.StageRunURL
		stage := entry.Stage
		if has {
			attempt = entry.Attempt
		}
		repo := str(row, repoField)
		if repo == "" {
			repo = entry.Repo
		}
		ticket := str(row, ticketIDField)
		if ticket == "" {
			ticket = id
		}
		out = append(out, dispatcher.Removal{
			RunID: id, Ticket: ticket, Repo: repo, Attempt: attempt, Stage: stage,
			StageRunURL: stageURL, RequestedAt: requestedAt, RequestedBy: str(row, removeRequestedByField),
			State: str(row, removeStateField), Held: !heldAt.IsZero(), Cancelled: !cancelledAt.IsZero(),
			Ended: hasEnded(row),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].RunID < out[j].RunID })
	return out, nil
}

// removeActive reports whether row carries a removal request the dispatcher is
// still acting on.
func removeActive(row map[string]any) bool {
	state := str(row, removeStateField)
	return state == RemoveStateRequested || state == RemoveStateStopping
}

// removedRow reports whether the owner's removal completed on row.
func removedRow(row map[string]any) bool {
	at, _ := row[removedAtField].(time.Time)
	return !at.IsZero()
}

// removalKeepsResult reports whether row already carries a result the removal
// must leave in place: a merge, a pull request, a completed build or a real
// stop. A stop the cancellation itself produced, and a row with no outcome, are
// not real results and the history draws them as removed by the owner.
func removalKeepsResult(row map[string]any) bool {
	if mergedRow(row) {
		return true
	}
	switch runner.Outcome(str(row, outcomeField)) {
	case runner.OutcomePROpened, runner.OutcomeNoChanges, runner.OutcomeBuilt,
		runner.OutcomeAgentFailed, runner.OutcomeBudgetStop:
		return true
	case runner.OutcomeStopped, runner.OutcomeInfraFailure:
		switch runner.StopReason(str(row, stopReasonField)) {
		case "", runner.StopWorkflowEnded, runner.StopSummaryInvalid,
			runner.StopSummaryUnreadable, runner.StopNoBuildRecord, runner.StopPRJob:
			return false
		}
		return true
	}
	return false
}
