package store

import (
	"cmp"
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

// removalField is the owner's request to remove a running build, one map on the
// run row. It sits outside runner.Record, so Finalize leaves it, and names the
// attempt it was made for, so it never reaches a later one.
const removalField = "removal"

// The states of a removal. The dispatcher acts on a requested or stopping one;
// a failed one waits for the owner to ask again.
const (
	removalRequested = "requested"
	removalStopping  = "stopping"
	removalFailed    = "failed"
	removalDone      = "done"
)

// The answers RecordRemove gives.
const (
	RemoveRequested        = "requested"
	RemoveAlreadyRequested = "already-requested"
	RemoveAlreadyRemoved   = "already-removed"
)

// ErrRunNotRunning refuses to remove a run that holds no slot.
var ErrRunNotRunning = errors.New("run is not running")

// removal is removalField's value.
type removal struct {
	State       string    `firestore:"state"`
	Attempt     int       `firestore:"attempt"`
	RequestedAt time.Time `firestore:"requested_at"`
	RequestedBy string    `firestore:"requested_by"`
	// HeldAt is when the ticket's hold was confirmed, which nothing frees the
	// slot without.
	HeldAt time.Time `firestore:"held_at"`
	// CancelSentAt is written before GitHub is asked to cancel and CancelledAt
	// once it agreed, so a poll that died between the two asks again.
	CancelSentAt time.Time `firestore:"cancel_sent_at"`
	CancelledAt  time.Time `firestore:"cancelled_at"`
	// RunURL is the workflow run the cancel was sent to. Its slot carries the
	// address too, and the run's own record may free that first.
	RunURL  string    `firestore:"run_url"`
	Failure string    `firestore:"failure"`
	DoneAt  time.Time `firestore:"done_at"`
	// Kept is set when the run ended by itself first and its result stands.
	Kept bool `firestore:"kept"`
}

// active reports whether the dispatcher still has the removal to act on.
func (r removal) active() bool {
	return r.State == removalRequested || r.State == removalStopping
}

// removalOf reads the removal made for row's own attempt, zero when it has none.
func removalOf(row map[string]any) removal {
	m, _ := row[removalField].(map[string]any)
	at := func(field string) time.Time { t, _ := m[field].(time.Time); return t }
	attempt, _ := m["attempt"].(int64)
	if m == nil || int(attempt) != rowAttempt(row) {
		return removal{}
	}
	kept, _ := m["kept"].(bool)
	return removal{
		State: str(m, "state"), Attempt: int(attempt), RequestedAt: at("requested_at"), RequestedBy: str(m, "requested_by"),
		HeldAt: at("held_at"), CancelSentAt: at("cancel_sent_at"), CancelledAt: at("cancelled_at"),
		RunURL: str(m, "run_url"), Failure: str(m, "failure"), DoneAt: at("done_at"), Kept: kept,
	}
}

// removing reports whether the owner's removal of row's attempt is under way:
// until it ends, nothing else frees the run's slot, claims it or requeues it.
func removing(row map[string]any) bool {
	return removalOf(row).active()
}

// RecordRemove records the owner's request to remove run id at attempt, for the
// dispatcher to act on. A request under way is kept, so a second press changes
// nothing; one that failed, or that passed dispatcher.RemovalTimeout, is made
// anew. It refuses a run on another attempt with ErrAttemptMoved, one holding no
// slot with ErrRunNotRunning and an absent one with runner.ErrRecordNotFound.
func (q *Queue) RecordRemove(ctx context.Context, id string, attempt int, by string, at time.Time) (string, error) {
	rowRef := q.client.Collection(runsCollection).Doc(id)
	var answer string
	err := q.client.RunTransaction(ctx, func(_ context.Context, tx *firestore.Transaction) error {
		snap, err := tx.Get(rowRef)
		if status.Code(err) == codes.NotFound {
			return runner.ErrRecordNotFound
		}
		if err != nil {
			return err
		}
		row := snap.Data()
		if rowAttempt(row) != attempt {
			return ErrAttemptMoved
		}
		last := removalOf(row)
		switch {
		case last.State == removalDone:
			answer = RemoveAlreadyRemoved
			return nil
		case last.active() && at.Sub(last.RequestedAt) <= dispatcher.RemovalTimeout:
			answer = RemoveAlreadyRequested
			return nil
		}
		ledger, err := q.readLedger(tx, q.ledgerRef())
		if err != nil {
			return err
		}
		if _, _, holds := ledger.reservation(id, attempt); !holds {
			return ErrRunNotRunning
		}
		answer = RemoveRequested
		return tx.Update(rowRef, []firestore.Update{{Path: removalField, Value: removal{
			State: removalRequested, Attempt: attempt, RequestedAt: at, RequestedBy: by,
			// A cancel an earlier request sent may still be what ends the run.
			CancelSentAt: last.CancelSentAt, RunURL: last.RunURL,
		}}})
	})
	if err != nil {
		return "", fmt.Errorf("recording the removal of run %s: %w", id, err)
	}
	return answer, nil
}

// Removals lists the removals the dispatcher has to act on, in run id order.
func (q *Queue) Removals(ctx context.Context) ([]dispatcher.Removal, error) {
	snaps, err := allDocs(q.client.Collection(runsCollection).
		Where(removalField+".state", "in", []string{removalRequested, removalStopping}).Documents(ctx))
	if err != nil {
		return nil, fmt.Errorf("listing the removals: %w", err)
	}
	if len(snaps) == 0 {
		return nil, nil
	}
	ledger, err := q.ledgerOutsideTx(ctx)
	if err != nil {
		return nil, err
	}
	var out []dispatcher.Removal
	for _, snap := range snaps {
		row, id := snap.Data(), snap.Ref.ID
		r := removalOf(row)
		if !r.active() {
			continue
		}
		_, entry, holds := ledger.reservation(id, r.Attempt)
		out = append(out, dispatcher.Removal{
			RunID: id, Ticket: str(row, ticketIDField), Repo: str(row, repoField), Attempt: r.Attempt,
			WorkflowRunURL: cmp.Or(entry.StageRunURL, r.RunURL), RequestedAt: r.RequestedAt,
			Held: !r.HeldAt.IsZero(), CancelSent: !r.CancelSentAt.IsZero(), Cancelled: !r.CancelledAt.IsZero(),
			Ended: hasEnded(row) || !holds,
		})
	}
	slices.SortFunc(out, func(a, b dispatcher.Removal) int { return cmp.Compare(a.RunID, b.RunID) })
	return out, nil
}

// changeRemoval applies change to the removal r was read from and writes it back
// with the updates change returns, in one transaction. A removal that has since
// ended, or been replaced by a newer request or attempt, is left alone.
func (q *Queue) changeRemoval(ctx context.Context, r dispatcher.Removal, change func(tx *firestore.Transaction, snap *firestore.DocumentSnapshot, now *removal) ([]firestore.Update, error)) error {
	ref := q.client.Collection(runsCollection).Doc(r.RunID)
	err := q.client.RunTransaction(ctx, func(_ context.Context, tx *firestore.Transaction) error {
		snap, err := tx.Get(ref)
		if err != nil {
			return err
		}
		now := removalOf(snap.Data())
		if !now.active() || now.Attempt != r.Attempt || !now.RequestedAt.Equal(r.RequestedAt) {
			return dispatcher.ErrRemovalMoved
		}
		updates, err := change(tx, snap, &now)
		if err != nil {
			return err
		}
		return tx.Update(ref, append(updates, firestore.Update{Path: removalField, Value: now}))
	})
	if err != nil {
		return fmt.Errorf("changing the removal of run %s: %w", r.RunID, err)
	}
	return nil
}

// RecordRemovalHeld records that r's ticket carries the hold.
func (q *Queue) RecordRemovalHeld(ctx context.Context, r dispatcher.Removal, at time.Time) error {
	return q.changeRemoval(ctx, r, func(_ *firestore.Transaction, _ *firestore.DocumentSnapshot, now *removal) ([]firestore.Update, error) {
		now.State, now.HeldAt = removalStopping, at
		return nil, nil
	})
}

// RecordRemovalCancelSent records that GitHub is about to be asked to cancel r's
// run, or refuses with dispatcher.ErrRunEnded when the run has ended by itself.
func (q *Queue) RecordRemovalCancelSent(ctx context.Context, r dispatcher.Removal, at time.Time) error {
	return q.changeRemoval(ctx, r, func(_ *firestore.Transaction, snap *firestore.DocumentSnapshot, now *removal) ([]firestore.Update, error) {
		if hasEnded(snap.Data()) {
			return nil, dispatcher.ErrRunEnded
		}
		now.CancelSentAt, now.RunURL = at, r.WorkflowRunURL
		return nil, nil
	})
}

// RecordRemovalCancelled records that GitHub agreed to cancel r's run.
func (q *Queue) RecordRemovalCancelled(ctx context.Context, r dispatcher.Removal, at time.Time) error {
	return q.changeRemoval(ctx, r, func(_ *firestore.Transaction, _ *firestore.DocumentSnapshot, now *removal) ([]firestore.Update, error) {
		now.CancelledAt = at
		return nil, nil
	})
}

// FailRemoval records why r's run was not removed. The run keeps its slot. A
// refused cancel is forgotten, so a run that later ends by itself keeps its result.
func (q *Queue) FailRemoval(ctx context.Context, r dispatcher.Removal, reason string) error {
	return q.changeRemoval(ctx, r, func(_ *firestore.Transaction, _ *firestore.DocumentSnapshot, now *removal) ([]firestore.Update, error) {
		now.State, now.Failure = removalFailed, reason
		if reason == dispatcher.NotRemovedRefused {
			now.CancelSentAt, now.RunURL = time.Time{}, ""
		}
		return nil, nil
	})
}

// CompleteRemoval ends r and frees its run's slot, once the ticket's hold is
// recorded. A run that merged, opened a pull request or found nothing to change
// keeps that result, and so does one that ended by itself before GitHub was asked
// to cancel it. One that opened a pull request and recorded no outcome is settled
// as SettleWorkflowEnded settles it. Any other is recorded as the owner's cancel,
// with the cost its record job wrote left in place.
func (q *Queue) CompleteRemoval(ctx context.Context, r dispatcher.Removal, found dispatcher.RemovalFound, at time.Time) (dispatcher.RemovalEnd, error) {
	var end dispatcher.RemovalEnd
	err := q.changeRemoval(ctx, r, func(tx *firestore.Transaction, snap *firestore.DocumentSnapshot, now *removal) ([]firestore.Update, error) {
		row := snap.Data()
		if now.HeldAt.IsZero() {
			return nil, dispatcher.ErrRemovalNotHeld
		}
		ledgerRef := q.ledgerRef()
		ledger, err := q.readLedger(tx, ledgerRef)
		if err != nil {
			return nil, err
		}
		outcome := runner.Outcome(str(row, outcomeField))
		now.State, now.DoneAt = removalDone, at
		// A pull request of its own stands whatever the ending beside it: a cancel
		// can stop the job that opened it before it finished.
		now.Kept = mergedRow(row) || outcome == runner.OutcomeNoChanges || found.PullOpen != "" ||
			hasEnded(row) && (openedPull(row) || found.EndedByItself || now.CancelSentAt.IsZero())
		end = dispatcher.RemovalEnd{Kept: now.Kept}
		// The owner's hold ends the automatic retries whichever way the run ended.
		updates := []firestore.Update{{Path: updatedAtField, Value: at}, {Path: transientField, Value: firestore.Delete}}
		if found.PullURL != "" {
			updates = append(updates, firestore.Update{Path: prURLField, Value: found.PullURL})
		}
		key, entry, holds := ledger.reservation(r.RunID, r.Attempt)
		switch {
		case !now.Kept:
			end.TicketState = str(row, ticketStateField)
			updates = append(updates, removedUpdates(row, *now, at)...)
		case !hasEnded(row) && !mergedRow(row):
			end.TicketState = str(row, ticketStateField)
			run := dispatcher.StageRun{WorkflowRunURL: r.WorkflowRunURL, Stage: entry.Stage}
			updates = append(updates, workflowEndedUpdates(run, runner.StopWorkflowEnded, found.PullOpen, at)...)
		}
		if holds && entry.Stage == dispatcher.StagePlan {
			var spent planRow
			if err := snap.DataTo(&spent); err != nil {
				return nil, err
			}
			spend, ledgerUpdates := planSettle(key, entry, spent)
			updates = append(updates, spend...)
			updates = append(updates, firestore.Update{Path: planSettledAtField, Value: at})
			return updates, tx.Update(ledgerRef, ledgerUpdates)
		}
		return updates, dropReservations(tx, ledgerRef, ledger, r.RunID, r.Attempt)
	})
	return end, err
}

// openedPull reports whether row's attempt recorded a pull request. A rebuild
// leaves the address of the one it replaces on the row.
func openedPull(row map[string]any) bool {
	replaced, _ := row[supersededPRField].(int64)
	url := str(row, prURLField)
	return url != "" && int64(pullNumber(url)) != replaced
}

// removedUpdates stops row as the owner's cancel does, so every reader of a
// cancelled run reads a removed one the same way.
func removedUpdates(row map[string]any, r removal, at time.Time) []firestore.Update {
	updates := []firestore.Update{
		{Path: stateField, Value: stateStopped},
		{Path: outcomeField, Value: string(runner.OutcomeStopped)},
		{Path: buildOutcomeField, Value: string(runner.OutcomeStopped)},
		{Path: stopReasonField, Value: firestore.Delete},
		{Path: stopDetailField, Value: firestore.Delete},
		{Path: waitingOnField, Value: firestore.Delete},
		{Path: ticketStateField, Value: firestore.Delete},
		{Path: cancelledByOwnerAtField, Value: at},
		{Path: cancelledByField, Value: r.RequestedBy},
	}
	if !settled(row) {
		updates = append(updates, firestore.Update{Path: settledAtField, Value: at})
	}
	return updates
}

// EndedRemoval is one removal that ended: Kept when the run ended by itself
// first, so its own result stands.
type EndedRemoval struct {
	Ticket string
	Repo   string
	Kept   bool
	At     time.Time
}

// EndedRemovals lists the removals that ended after since, oldest first.
func (q *Queue) EndedRemovals(ctx context.Context, since time.Time) ([]EndedRemoval, error) {
	iter := q.client.Collection(runsCollection).Where(removalField+".done_at", ">", since).
		OrderBy(removalField+".done_at", firestore.Asc).Select(ticketIDField, repoField, removalField, attemptField).Documents(ctx)
	defer iter.Stop()
	var out []EndedRemoval
	for {
		snap, err := iter.Next()
		if errors.Is(err, iterator.Done) {
			return out, nil
		}
		if err != nil {
			return nil, fmt.Errorf("listing the ended removals: %w", err)
		}
		row := snap.Data()
		if r := removalOf(row); r.State == removalDone {
			out = append(out, EndedRemoval{Ticket: str(row, ticketIDField), Repo: str(row, repoField), Kept: r.Kept, At: r.DoneAt})
		}
	}
}
