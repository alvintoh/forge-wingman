package dispatcher

import (
	"context"
	"errors"
	"net/http"
	"time"
)

// ErrRemovalNotHeld reports a completion asked for before the ticket's hold was
// recorded.
var ErrRemovalNotHeld = errors.New("removal hold is not recorded")

// Removal is one owner request to take a run off the running list, as the
// sweep reads it before acting.
type Removal struct {
	RunID       string
	Ticket      string
	Repo        string
	Attempt     int
	Stage       string
	StageRunURL string
	RequestedAt time.Time
	RequestedBy string
	State       string
	// Held is whether the ticket's hold is already recorded; Cancelled whether
	// GitHub already accepted the workflow run's cancellation; Ended whether the
	// run row already records an outcome or stop.
	Held      bool
	Cancelled bool
	Ended     bool
}

// sweepRemovals acts on every pending owner removal request: it puts the hold
// on the ticket before freeing the slot, cancels the workflow run when it is
// still going, and completes the removal once GitHub says the run has ended.
// A request that cannot be stopped is failed while keeping the slot.
func sweepRemovals(ctx context.Context, d Deps) error {
	removals, err := d.Queue.Removals(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, r := range removals {
		if err := processRemoval(ctx, d, r); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func processRemoval(ctx context.Context, d Deps, r Removal) error {
	now := d.Now()
	if !r.Held {
		if err := d.TicketStates.HoldTicket(ctx, r.Ticket); err != nil {
			d.Logger.Warn("removalHoldNotAdded", "run", r.RunID, "ticket", r.Ticket, "err", err.Error())
			return nil
		}
		if err := d.Queue.RecordRemovalHeld(ctx, r.RunID, now); err != nil {
			d.Logger.Warn("removalHoldNotRecorded", "run", r.RunID, "err", err.Error())
			return err
		}
		r.Held = true
	}
	if r.Ended {
		return completeRemoval(ctx, d, r, now)
	}
	if r.StageRunURL == "" {
		return failRemoval(ctx, d, r, "no-run-url", now)
	}
	info, err := d.Runs.InspectRun(ctx, r.Repo, r.StageRunURL, r.RunID)
	if err != nil {
		d.Logger.Warn("removalRunUnread", "run", r.RunID, "repo", r.Repo, "err", err.Error())
		return failRemoval(ctx, d, r, "run-unread", now)
	}
	if info.Status == "completed" {
		return finishEndedRemoval(ctx, d, r, now)
	}
	if r.Cancelled {
		return nil
	}
	if err := d.Runs.CancelRun(ctx, r.Repo, r.StageRunURL); err != nil {
		if conflictRefusal(err) {
			info, readErr := d.Runs.InspectRun(ctx, r.Repo, r.StageRunURL, r.RunID)
			if readErr == nil && info.Status == "completed" {
				return finishEndedRemoval(ctx, d, r, now)
			}
		}
		d.Logger.Warn("removalCancelRefused", "run", r.RunID, "repo", r.Repo, "err", err.Error())
		return failRemoval(ctx, d, r, "cancel-refused", now)
	}
	if err := d.Queue.RecordRemovalCancelled(ctx, r.RunID, now); err != nil {
		d.Logger.Warn("removalNotMarkedCancelled", "run", r.RunID, "err", err.Error())
		return err
	}
	d.Logger.Info("runRemovalCancelled", "run", r.RunID, "repo", r.Repo)
	return nil
}

func finishEndedRemoval(ctx context.Context, d Deps, r Removal, now time.Time) error {
	if r.StageRunURL != "" {
		if err := d.Queue.RecordStageRunState(ctx, r.RunID, r.Attempt, r.Stage, "ended"); err != nil {
			d.Logger.Warn("stageRunStateNotRecorded", "run", r.RunID, "err", err.Error())
		}
	}
	return completeRemoval(ctx, d, r, now)
}

func completeRemoval(ctx context.Context, d Deps, r Removal, now time.Time) error {
	preserved, err := d.Queue.CompleteRemoval(ctx, r.RunID, now)
	if err != nil {
		if errors.Is(err, ErrRemovalNotHeld) {
			d.Logger.Warn("removalNotCompleted", "run", r.RunID, "reason", "hold-not-recorded")
			return nil
		}
		d.Logger.Warn("removalNotCompleted", "run", r.RunID, "err", err.Error())
		return err
	}
	d.Logger.Info("runRemovalDone", "run", r.RunID, "ticket", r.Ticket, "repo", r.Repo, "preserved", preserved)
	return nil
}

func failRemoval(ctx context.Context, d Deps, r Removal, reason string, now time.Time) error {
	if err := d.Queue.FailRemoval(ctx, r.RunID, reason, now); err != nil {
		d.Logger.Warn("removalNotFailed", "run", r.RunID, "reason", reason, "err", err.Error())
		return err
	}
	d.Logger.Warn("runRemovalFailed", "run", r.RunID, "ticket", r.Ticket, "repo", r.Repo, "reason", reason)
	return nil
}

// conflictRefusal reports whether GitHub refused a cancellation because the run
// can no longer be cancelled, which a read of the run then tells ended from
// refused.
func conflictRefusal(err error) bool {
	var api *APIError
	return errors.As(err, &api) && api.Status == http.StatusConflict
}
