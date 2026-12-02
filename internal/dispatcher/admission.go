package dispatcher

import (
	"context"
	"errors"

	"github.com/alvintoh/forge-wingman/internal/runner"
)

// admit queues one issue or records the refusal against it, adding what it did
// to res. A queue error is returned as the queue wrote it: the store already
// names the run, the ticket and the reason, and saying it twice reads as a
// different failure. The repository's visibility is resolved once, at
// creation, and carried on the run record from then on (FR-22) — Exists skips
// that resolution for a ticket already queued, rather than re-checking it on
// every poll the ticket remains undispatched. A ticket already queued has its
// rank, and while the run is still queued its text, size, Linear address and
// blockers, refreshed from the issue instead, and a failed refresh is logged
// and leaves the poll running. The models a ticket names are checked at the
// same point, for the same reason.
//
// A visibility-check or model-lookup failure aborts only this ticket's
// admission, never the poll: an issue not yet enqueued is seen again next poll
// (Delegated still returns it), so nothing is lost, and one flaky check must not
// withhold every other delegated ticket's admission or the ready dispatch that
// follows it.
func admit(ctx context.Context, d Deps, c Config, issue Issue, res *Result) error {
	q, rej := build(issue, c, d.Now())
	if rej.Reason != "" {
		return refuse(ctx, d, rej, res)
	}
	exists, withdrawn, err := d.Queue.Exists(ctx, q.RunID)
	if err != nil {
		return err
	}
	if exists {
		if err := requeueReopened(ctx, d, q, withdrawn); err != nil {
			return err
		}
		if _, err := d.Queue.UpdateQueuedPriority(ctx, q.RunID, q.Priority); err != nil {
			d.Logger.Warn("priorityRefreshFailed", "run", q.RunID, "priority", q.Priority, "err", err.Error())
		}
		if _, err := d.Queue.RefreshQueuedTicket(ctx, q); err != nil {
			d.Logger.Warn("ticketRefreshFailed", "run", q.RunID, "err", err.Error())
		}
		return refreshRetriedModels(ctx, d, c, issue, q.RunID, res)
	}
	q.Models = d.Overrides.Overrides(issue)
	reason, detail, err := checkModels(ctx, d.ModelPlans, q.Models, c.Model, c.Plans)
	if err != nil {
		// A failed read is neither a refusal nor an admission: the ticket is
		// seen again next poll, and admitting it unchecked would let a per-token
		// model through.
		d.Logger.Info("modelConfigLookupFailed", "run", q.RunID, "err", err.Error())
		return nil
	}
	if reason != "" {
		return refuse(ctx, d, rejection(issue, reason, detail, d.Now()), res)
	}
	private, err := d.Visibility.Private(ctx, q.Repo)
	if err != nil {
		d.Logger.Info("visibilityCheckFailed", "run", q.RunID, "repo", q.Repo, "err", err.Error())
		return nil
	}
	q.Private = private
	switch err := d.Queue.Enqueue(ctx, q); {
	case errors.Is(err, ErrAlreadyQueued):
		d.Logger.Info("ticketAlreadyQueued", "run", q.RunID, "repo", q.Repo, "priority", q.Priority)
	case err != nil:
		return err
	default:
		d.Logger.Info("ticketEnqueued", "run", q.RunID, "repo", q.Repo, "size", q.Ticket.Size, "sized_by", q.Ticket.SizedBy, "priority", q.Priority)
		res.Enqueued = append(res.Enqueued, q.RunID)
	}
	return nil
}

// refreshRetriedModels gives a retried run waiting to be claimed the models its
// ticket names now, checked as admission checks them; any other run's plans are
// not read again. Where the ticket names no build model, the one an earlier
// claim chose stays, even for a size the ticket has since changed, as a retry
// keeps its first claim's model; it is checked too, and one admission refuses
// is cleared so the claim chooses again. A refusal of the ticket's own models
// ends that attempt and is recorded against the ticket as admission records
// one; the owner fixes the label and retries again. A failed plan read leaves
// the run's models as they were and holds the run from this poll's claim walk,
// so it never starts on a model its ticket may no longer name; the next poll
// checks it again.
func refreshRetriedModels(ctx context.Context, d Deps, c Config, issue Issue, runID string, res *Result) error {
	retried, err := d.Queue.RetryAwaitingClaim(ctx, runID)
	if err != nil || !retried {
		return err
	}
	models := d.Overrides.Overrides(issue)
	reason, detail, err := checkModels(ctx, d.ModelPlans, models, c.Model, c.Plans)
	if err != nil {
		d.Logger.Warn("retriedModelsUnchecked", "run", runID, "err", err.Error())
		markUnchecked(res, runID)
		return nil
	}
	if reason != "" {
		stopped, err := d.Queue.StopRetried(ctx, runID, runner.StopModelRefused, string(reason)+": "+detail, d.Now())
		if err != nil || !stopped {
			return err
		}
		return refuse(ctx, d, rejection(issue, reason, detail, d.Now()), res)
	}
	effective, changed, err := d.Queue.RefreshRetriedModels(ctx, runID, models)
	if err != nil {
		return err
	}
	if changed {
		d.Logger.Info("retriedModelsRefreshed", "run", runID, "build", effective.Build)
	}
	if models.Build != "" || effective.Build == "" {
		return nil
	}
	// The build model an earlier claim chose is checked as a named one would be;
	// one admission now refuses is dropped, so this claim chooses again.
	reason, detail, err = checkModels(ctx, d.ModelPlans, effective, c.Model, c.Plans)
	if err != nil {
		d.Logger.Warn("retriedModelsUnchecked", "run", runID, "err", err.Error())
		markUnchecked(res, runID)
		return nil
	}
	if reason == "" {
		return nil
	}
	cleared, err := d.Queue.ClearChosenModel(ctx, runID)
	if cleared {
		d.Logger.Info("chosenModelCleared", "run", runID, "model", effective.Build, "reason", string(reason), "detail", detail)
	}
	return err
}

// markUnchecked records runID among the retries whose models could not be
// checked this poll, which the claim walk holds rather than claim on the
// models the run held before.
func markUnchecked(res *Result, runID string) {
	if res.unchecked == nil {
		res.unchecked = map[string]bool{}
	}
	res.unchecked[runID] = true
}

// refuse records the refusal against its ticket.
func refuse(ctx context.Context, d Deps, r Rejection, res *Result) error {
	if err := d.Queue.Reject(ctx, r); err != nil {
		return err
	}
	d.Logger.Warn("ticketRefused", "ticket", r.Ticket, "reason", string(r.Reason), "detail", r.Detail)
	res.Rejections = append(res.Rejections, r)
	return nil
}

// allowlistRead reports whether the poll has an allowlist to admit against. An
// unreadable or empty one fails closed and says why: a refusal is permanent, so
// admitting against nothing would refuse every delegated ticket over one failed
// read, and an empty list counts open PRs as a known zero.
func allowlistRead(d Deps, c Config) bool {
	switch {
	case len(c.Repos) > 0:
		return true
	case c.ReposErr != nil:
		d.Logger.Warn("allowlistUnreadable", "err", c.ReposErr.Error())
	default:
		d.Logger.Warn("allowlistEmpty")
	}
	return false
}
