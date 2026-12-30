package dispatcher

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"
)

// RemovalTimeout is how long after the owner asked a removal may still be under
// way: past it the build counts as not removed, and the owner may ask again.
const RemovalTimeout = 30 * time.Minute

// removalsTimeout bounds one poll's removals together.
const removalsTimeout = 60 * time.Second

// Why a removal step did not apply.
var (
	// ErrRemovalMoved reports a removal that ended, or was asked again, since it
	// was read.
	ErrRemovalMoved = errors.New("removal is no longer the one that was read")
	// ErrRemovalNotHeld refuses to free the slot of a run whose ticket's hold is
	// not recorded.
	ErrRemovalNotHeld = errors.New("removal's ticket is not on hold")
	// ErrRunEnded reports a run that recorded how it ended before it was cancelled.
	ErrRunEnded = errors.New("run has already ended")
)

// Why a build was not removed, as its row records it.
const (
	notRemovedUnanswered   = "unanswered"
	notRemovedNoRunAddress = "no-run-address"
	notRemovedRefused      = "cancel-refused"
	notRemovedStillRunning = "still-running"
)

// Removal is the owner's request to remove one running build, and how far the
// dispatcher has got with it.
type Removal struct {
	RunID          string
	Ticket         string
	Repo           string
	Attempt        int
	WorkflowRunURL string
	RequestedAt    time.Time
	// Held is whether the ticket's hold is recorded, CancelSent whether GitHub may
	// have been asked to cancel the run, and Cancelled whether it agreed.
	Held       bool
	CancelSent bool
	Cancelled  bool
	// Ended is whether the run recorded how it ended, or no longer holds a slot.
	Ended bool
}

// RemovalFound is what GitHub said of a run as its removal completes, which the
// run's row may not say.
type RemovalFound struct {
	// EndedByItself is whether GitHub had ended the run before it was first asked
	// to cancel it.
	EndedByItself bool
	// PullOpen is how the run ended when it opened a pull request, for a row that
	// recorded no outcome; empty when it opened none.
	PullOpen string
}

// foundEnded reads info, a completed run's.
func foundEnded(info RunInfo, byItself bool) RemovalFound {
	found := RemovalFound{EndedByItself: byItself}
	if info.PROpened {
		found.PullOpen = unrecordedEnding(info)
	}
	return found
}

// RemovalEnd is how a removal ended: Kept when the run's own result stands, else
// the Linear state to put its ticket back to, empty when the claim moved none.
type RemovalEnd struct {
	Kept        bool
	TicketState string
}

// RemovalStore keeps the owner's removals. Each change applies only to the
// removal it was read as, and fails with ErrRemovalMoved otherwise.
type RemovalStore interface {
	Removals(ctx context.Context) ([]Removal, error)
	RecordRemovalHeld(ctx context.Context, r Removal, at time.Time) error
	RecordRemovalCancelSent(ctx context.Context, r Removal, at time.Time) error
	RecordRemovalCancelled(ctx context.Context, r Removal, at time.Time) error
	FailRemoval(ctx context.Context, r Removal, reason string) error
	CompleteRemoval(ctx context.Context, r Removal, found RemovalFound, at time.Time) (RemovalEnd, error)
}

// sweepRemovals takes each of the owner's removals as far as it goes now. One
// that fails does not stop the rest.
func sweepRemovals(ctx context.Context, d Deps) error {
	removals, err := d.Queue.Removals(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, r := range removals {
		if err := removeRun(ctx, d, r); err != nil && !errors.Is(err, ErrRemovalMoved) {
			errs = append(errs, fmt.Errorf("removing run %s: %w", r.RunID, err))
		}
	}
	return errors.Join(errs...)
}

// removeRun puts r's ticket on hold, asks GitHub to cancel its run, and frees
// its slot once GitHub says the run has ended. Each step is recorded, so a later
// poll takes up where this one stopped. A step that only could not be read or
// written now is left for the next poll until RemovalTimeout.
func removeRun(ctx context.Context, d Deps, r Removal) error {
	now := d.Now()
	late := now.Sub(r.RequestedAt) > RemovalTimeout
	if !r.Ended && r.WorkflowRunURL == "" {
		return notRemoved(ctx, d, r, notRemovedNoRunAddress)
	}
	if !r.Held {
		if late {
			return notRemoved(ctx, d, r, notRemovedUnanswered)
		}
		if err := d.TicketStates.HoldTicket(ctx, r.Ticket); err != nil {
			d.Logger.Warn("removalTicketNotHeld", "run", r.RunID, "ticket", r.Ticket, "err", err.Error())
			return nil
		}
		if err := d.Queue.RecordRemovalHeld(ctx, r, now); err != nil {
			return err
		}
	}
	if r.Ended {
		return removed(ctx, d, r, RemovalFound{})
	}
	info, err := d.Runs.InspectRun(ctx, r.Repo, r.WorkflowRunURL, r.RunID)
	switch {
	case err == nil && info.Status == "completed":
		return removed(ctx, d, r, foundEnded(info, false))
	case late:
		return notRemoved(ctx, d, r, notRemovedStillRunning)
	case err != nil:
		d.Logger.Warn("removalRunUnread", "run", r.RunID, "repo", r.Repo, "err", err.Error())
		return nil
	case r.Cancelled:
		return nil
	}
	switch err := d.Queue.RecordRemovalCancelSent(ctx, r, now); {
	case errors.Is(err, ErrRunEnded):
		return removed(ctx, d, r, RemovalFound{})
	case err != nil:
		return err
	}
	if err := d.Runs.CancelRun(ctx, r.Repo, r.WorkflowRunURL); err != nil {
		var api *APIError
		if errors.As(err, &api) && api.Status == http.StatusConflict {
			if info, readErr := d.Runs.InspectRun(ctx, r.Repo, r.WorkflowRunURL, r.RunID); readErr == nil && info.Status == "completed" {
				return removed(ctx, d, r, foundEnded(info, !r.CancelSent))
			}
		}
		d.Logger.Warn("removalCancelRefused", "run", r.RunID, "repo", r.Repo, "err", err.Error())
		return notRemoved(ctx, d, r, notRemovedRefused)
	}
	d.Logger.Info("removalRunCancelled", "run", r.RunID, "repo", r.Repo)
	return d.Queue.RecordRemovalCancelled(ctx, r, now)
}

// removed frees r's slot and, unless the run's own result stands, puts its
// ticket back to the state it held before the claim.
func removed(ctx context.Context, d Deps, r Removal, found RemovalFound) error {
	end, err := d.Queue.CompleteRemoval(ctx, r, found, d.Now())
	if err != nil {
		return err
	}
	d.Logger.Info("runRemoved", "run", r.RunID, "ticket", r.Ticket, "repo", r.Repo, "resultKept", end.Kept)
	restoreTicket(ctx, d, r.Ticket, end.TicketState)
	return nil
}

func notRemoved(ctx context.Context, d Deps, r Removal, reason string) error {
	if err := d.Queue.FailRemoval(ctx, r, reason); err != nil {
		return err
	}
	d.Logger.Warn("runNotRemoved", "run", r.RunID, "ticket", r.Ticket, "repo", r.Repo, "reason", reason)
	return nil
}
