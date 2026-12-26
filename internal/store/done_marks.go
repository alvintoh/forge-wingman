package store

import (
	"context"
	"fmt"
	"time"

	"cloud.google.com/go/firestore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// The times a poll began to move the run's ticket to Done and Linear confirmed
// it. They sit outside runner.Record, and a requeue keeps them, so neither a
// later attempt nor Finalize lets a poll move the ticket again.
const (
	doneBegunAtField  = "ticket_done_begun_at"
	doneMarkedAtField = "ticket_done_at"
)

// BeginDone records on run runID, at at, that a poll is about to move its ticket
// to Done. It reports false, and writes nothing, when a move was ever begun or
// made, when the run is not ended, or when there is no such run.
func (q *Queue) BeginDone(ctx context.Context, runID string, at time.Time) (bool, error) {
	ref := q.client.Collection(runsCollection).Doc(runID)
	begun := false
	err := q.client.RunTransaction(ctx, func(_ context.Context, tx *firestore.Transaction) error {
		begun = false
		snap, err := tx.Get(ref)
		if status.Code(err) == codes.NotFound {
			return nil
		}
		if err != nil {
			return err
		}
		row := snap.Data()
		if _, notEnded := requeueState(row); notEnded != nil || doneMarked(row) {
			return nil
		}
		begun = true
		return tx.Update(ref, []firestore.Update{{Path: doneBegunAtField, Value: at}})
	})
	if err != nil {
		return false, fmt.Errorf("recording the start of run %s's ticket's move to Done: %w", runID, err)
	}
	return begun, nil
}

// ConfirmDone records on run runID that Linear confirmed its ticket's move to
// Done at at.
func (q *Queue) ConfirmDone(ctx context.Context, runID string, at time.Time) error {
	return q.updateDone(ctx, runID, firestore.Update{Path: doneMarkedAtField, Value: at})
}

// DropDone takes back the move BeginDone recorded on run runID, so a later poll
// may try it again.
func (q *Queue) DropDone(ctx context.Context, runID string) error {
	return q.updateDone(ctx, runID, firestore.Update{Path: doneBegunAtField, Value: firestore.Delete})
}

func (q *Queue) updateDone(ctx context.Context, runID string, update firestore.Update) error {
	if _, err := q.client.Collection(runsCollection).Doc(runID).Update(ctx, []firestore.Update{update}); err != nil {
		return fmt.Errorf("writing %s on run %s: %w", update.Path, runID, err)
	}
	return nil
}

// doneMarked reports whether a poll moved row's ticket to Done, or began to and
// never learned that it had not.
func doneMarked(row map[string]any) bool {
	return row[doneBegunAtField] != nil || row[doneMarkedAtField] != nil
}
