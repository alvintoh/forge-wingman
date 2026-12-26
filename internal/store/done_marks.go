package store

import (
	"context"
	"fmt"
	"time"

	"cloud.google.com/go/firestore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// The time a poll began to move the run's ticket to Done, the ticket's last change
// as read before that, and the time a poll saw it completed or canceled, whoever
// closed it. They sit outside runner.Record, and a requeue keeps them, so neither a
// later attempt nor Finalize lets a poll move the ticket again.
const (
	doneBegunAtField  = "ticket_done_begun_at"
	doneMarkedAtField = "ticket_done_at"
	doneFromField     = "ticket_done_from"
)

// doneRetryAfter is how long a begun move is another poll's to settle: longer than
// one poll spends on it.
const doneRetryAfter = time.Minute

// BeginDone records on run runID, at at, that a poll is about to move its ticket,
// last changed at from, to Done. It reports false, and writes nothing, when the
// ticket was ever seen closed, when a move was begun from any other time or within
// doneRetryAfter, when the run is not ended, or when there is no such run.
func (q *Queue) BeginDone(ctx context.Context, runID string, from, at time.Time) (bool, error) {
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
		if _, notEnded := requeueState(row); notEnded != nil || !mayBeginDone(row, from, at) {
			return nil
		}
		begun = true
		return tx.Update(ref, []firestore.Update{{Path: doneBegunAtField, Value: at}, {Path: doneFromField, Value: from}})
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
	return q.updateDone(ctx, runID, firestore.Update{Path: doneBegunAtField, Value: firestore.Delete},
		firestore.Update{Path: doneFromField, Value: firestore.Delete})
}

func (q *Queue) updateDone(ctx context.Context, runID string, updates ...firestore.Update) error {
	if _, err := q.client.Collection(runsCollection).Doc(runID).Update(ctx, updates); err != nil {
		return fmt.Errorf("writing %s on run %s: %w", updates[0].Path, runID, err)
	}
	return nil
}

// mayBeginDone reports whether row's ticket, last changed at from, may be moved to
// Done at at: no poll ever saw it closed, and a move already begun was begun from
// that same time, so it never landed, and long enough ago to be no other poll's.
func mayBeginDone(row map[string]any, from, at time.Time) bool {
	if row[doneMarkedAtField] != nil {
		return false
	}
	if row[doneBegunAtField] == nil {
		return true
	}
	begunAt, _ := row[doneBegunAtField].(time.Time)
	was, _ := row[doneFromField].(time.Time)
	return !was.IsZero() && was.Equal(from) && at.Sub(begunAt) > doneRetryAfter
}
