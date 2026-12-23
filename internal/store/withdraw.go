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
)

// The fields a withdrawn run records: when a poll found its ticket closed or
// no longer delegated to the runner while the run waited for a claim, the
// reason, and the state it was withdrawn from so a later delegation can return
// it there.
const (
	withdrawnAtField     = "withdrawn_at"
	withdrawnReasonField = "withdrawn_reason"
	withdrawnStateField  = "withdrawn_state"
	// reopenedAtField is when a poll found a withdrawn run's ticket delegated
	// and open again, and requeued the run for it.
	reopenedAtField = "reopened_at"
)

// UnclaimedTickets returns the ticket of every run still waiting for a claim:
// the queued and the planned.
func (q *Queue) UnclaimedTickets(ctx context.Context) ([]string, error) {
	iter := q.client.Collection(runsCollection).
		Where(stateField, "in", candidateStates).
		Select().
		Documents(ctx)
	defer iter.Stop()
	var tickets []string
	for {
		snap, err := iter.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("listing the runs waiting for a claim: %w", err)
		}
		tickets = append(tickets, snap.Ref.ID)
	}
	return tickets, nil
}

// WithdrawRuns withdraws each named ticket's run while it still waits for a
// claim, recording reason and at on its row, and returns how many it withdrew.
// A run claimed, waiting on the owner or settled since the poll read it is left
// as it is, and so is a ticket with no row; a queued or planned run that
// already ended is left as well unless its ticket is closed. Each withdrawal
// is logged once as runWithdrawn, with the run and the reason as separate
// attributes.
func (q *Queue) WithdrawRuns(ctx context.Context, reasons map[string]string, at time.Time) (int, error) {
	withdrawn := 0
	for ticket, reason := range reasons {
		ok, err := q.withdrawRun(ctx, ticket, reason, at)
		if err != nil {
			return withdrawn, err
		}
		if !ok {
			continue
		}
		withdrawn++
		q.logger.InfoContext(ctx, "runWithdrawn", "run", ticket, "reason", reason)
	}
	return withdrawn, nil
}

// withdrawRun moves runID's row to withdrawn while it still waits for a claim,
// recording reason, when and the state it was withdrawn from, and reports
// whether it did. A queued or planned row carrying an outcome or stop reason is
// left when the withdrawal is for an undelegated ticket.
func (q *Queue) withdrawRun(ctx context.Context, runID, reason string, at time.Time) (bool, error) {
	ref := q.client.Collection(runsCollection).Doc(runID)
	withdrawn := false
	err := q.client.RunTransaction(ctx, func(_ context.Context, tx *firestore.Transaction) error {
		snap, err := tx.Get(ref)
		if status.Code(err) == codes.NotFound {
			return nil
		}
		if err != nil {
			return fmt.Errorf("reading run %s: %w", runID, err)
		}
		row := snap.Data()
		state := str(row, stateField)
		ended := hasEnded(row)
		withdrawn = slices.Contains(candidateStates, state) &&
			(reason != dispatcher.WithdrawnUndelegated || !ended)
		if !withdrawn {
			return nil
		}
		return tx.Update(ref, withdrawnUpdates(state, reason, at))
	})
	if err != nil {
		return false, fmt.Errorf("withdrawing run %s: %w", runID, err)
	}
	return withdrawn, nil
}

// withdrawnUpdates are the fields a withdrawal writes: its state, when, reason
// and the state it was withdrawn from.
func withdrawnUpdates(state, reason string, at time.Time) []firestore.Update {
	return []firestore.Update{
		{Path: stateField, Value: stateWithdrawn},
		{Path: updatedAtField, Value: at},
		{Path: withdrawnAtField, Value: at},
		{Path: withdrawnReasonField, Value: reason},
		{Path: withdrawnStateField, Value: state},
	}
}

// reopenedUpdates are the fields a reopened withdrawal writes: when the ticket
// was delegated and open again.
func reopenedUpdates(at time.Time) []firestore.Update {
	return []firestore.Update{{Path: reopenedAtField, Value: at}}
}

// withdrawalClears are the fields a requeue deletes from a run withdrawn or
// reopened earlier.
func withdrawalClears() []firestore.Update {
	return []firestore.Update{
		{Path: withdrawnAtField, Value: firestore.Delete},
		{Path: withdrawnReasonField, Value: firestore.Delete},
		{Path: withdrawnStateField, Value: firestore.Delete},
		{Path: reopenedAtField, Value: firestore.Delete},
	}
}

// errNotWithdrawn reports a ticket's run that is no longer withdrawn when its
// requeue reads it, so there is nothing to return.
var errNotWithdrawn = errors.New("run is not withdrawn")

// RequeueReopened returns a withdrawn run to the queue as its next attempt, for
// a ticket delegated and open again, recording at as when it was delegated
// again, and reports whether it did. The run returns to the state it was
// withdrawn from, queued or planned, with the owner's retry note kept. A run no
// longer withdrawn by then is left as it is.
func (q *Queue) RequeueReopened(ctx context.Context, runID string, at time.Time) (bool, error) {
	_, err := q.requeue(ctx, runID, at, requeueOptions{keepNote: true}, func(row map[string]any, _ int) (string, []firestore.Update, error) {
		if str(row, stateField) != stateWithdrawn {
			return "", nil, errNotWithdrawn
		}
		state := str(row, withdrawnStateField)
		if !slices.Contains(candidateStates, state) {
			// A row withdrawn before withdrawn_state was recorded falls back
			// to its plan: a settled plan returns it to planned, else queued.
			state, _ = requeueState(row)
		}
		return state, reopenedUpdates(at), nil
	})
	if errors.Is(err, errNotWithdrawn) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// overriding is base with every update extra also makes left out, then extra:
// a requeue's own fields win over the clears every requeue makes.
func overriding(base, extra []firestore.Update) []firestore.Update {
	paths := make(map[string]bool, len(extra))
	for _, u := range extra {
		paths[u.Path] = true
	}
	kept := slices.DeleteFunc(slices.Clone(base), func(u firestore.Update) bool { return paths[u.Path] })
	return append(kept, extra...)
}
