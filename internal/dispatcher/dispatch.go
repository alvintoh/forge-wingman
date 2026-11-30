package dispatcher

import (
	"context"
	"errors"
)

// dispatch starts the claimed run, returning it to the queue if GitHub refused
// it. A release that fails too is joined to the dispatch error rather than
// replacing it, so the run is not silently left claimed.
func dispatch(ctx context.Context, d Deps, claim Claim) error {
	recordVerdict(ctx, d, claim)
	err := d.Workflow.Dispatch(ctx, claim)
	if err == nil {
		d.Logger.Info("runDispatched", "run", claim.RunID, "repo", claim.Repo, "priority", claim.Priority, "verdict", string(claim.Verdict))
		return nil
	}
	d.Logger.Error("runDispatchFailed", "run", claim.RunID, "repo", claim.Repo, "err", err)
	if rerr := d.Queue.Release(ctx, claim.RunID, d.Now()); rerr != nil {
		return errors.Join(err, rerr)
	}
	return err
}

// recordVerdict writes the claim's verdict onto its run record. A failed write
// is logged and never blocks the dispatch.
func recordVerdict(ctx context.Context, d Deps, claim Claim) {
	if d.Verdicts == nil || claim.Verdict == "" {
		return
	}
	if err := d.Verdicts.RecordVerdict(ctx, claim.RunID, claim.Verdict); err != nil {
		d.Logger.Warn("verdictRecordFailed", "run", claim.RunID, "err", err.Error())
	}
}
