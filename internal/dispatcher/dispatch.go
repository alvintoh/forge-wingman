package dispatcher

import (
	"context"
	"errors"
)

// dispatch starts the claimed run, returning the Actions run address, and
// returns the run to the queue if GitHub refused it. A rerun of a saved model
// result that GitHub refuses falls back to a fresh dispatch and records why the
// run was built again. A release that fails too is joined to the dispatch error
// rather than replacing it, so the run is not silently left claimed.
func dispatch(ctx context.Context, d Deps, claim Claim) (string, error) {
	recordVerdict(ctx, d, claim)
	stageURL, err := d.Workflow.Dispatch(ctx, claim)
	if err != nil && claim.ResumeURL != "" {
		d.Logger.Warn("runRerunFailed", "run", claim.RunID, "repo", claim.Repo, "err", err.Error())
		fallback := claim
		fallback.ResumeURL = ""
		next, rerr := d.Queue.RebuildClaim(ctx, claim.RunID, claim.Attempt, minutesRebuildRerunFailed, d.Now())
		if rerr != nil {
			d.Logger.Warn("runRebuildAttemptFailed", "run", claim.RunID, "err", rerr.Error())
		} else {
			fallback.Attempt = next
			stageURL, err = d.Workflow.Dispatch(ctx, fallback)
			if err == nil {
				claim = fallback
			}
		}
	}
	if err == nil {
		d.Logger.Info("runDispatched", "run", claim.RunID, "repo", claim.Repo, "priority", claim.Priority, "verdict", string(claim.Verdict))
		recordStageRunURL(ctx, d, claim, stageURL)
		return stageURL, nil
	}
	d.Logger.Error("runDispatchFailed", "run", claim.RunID, "repo", claim.Repo, "err", err)
	if rerr := d.Queue.Release(ctx, claim.RunID, d.Now()); rerr != nil {
		return "", errors.Join(err, rerr)
	}
	return "", err
}

// recordStageRunURL records the Actions run a claim's dispatch started on that
// claim's own reservation entry, which the running view links the stage by. An
// address the reply did not carry is logged at info and a refused write at warn;
// both leave the entry without one, and neither fails the dispatch nor releases
// the run, which has started either way.
func recordStageRunURL(ctx context.Context, d Deps, claim Claim, stageURL string) {
	if stageURL == "" {
		d.Logger.Info("stageRunURLUnread", "run", claim.RunID, "repo", claim.Repo,
			"attempt", claim.Attempt, "stage", claim.Stage)
		return
	}
	if err := d.Queue.RecordStageRunURL(ctx, claim, stageURL); err != nil {
		d.Logger.Warn("stageRunURLWriteFailed", "run", claim.RunID, "repo", claim.Repo,
			"attempt", claim.Attempt, "stage", claim.Stage, "err", err.Error())
	}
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
