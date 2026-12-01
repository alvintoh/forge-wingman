package dispatcher

import (
	"context"
	"slices"
	"time"
)

const (
	// pullUpdateTimeout bounds the branch update phase, so a slow GitHub never
	// holds the poll.
	pullUpdateTimeout = 30 * time.Second
	// AutoMergeEligibleLabel is the label pr-review adds to a run's pull request
	// when it requests auto-merge, and the one the withdraw step keeps when a
	// branch update brings the base into the reviewed head.
	// .github/workflows/run.yml and .github/workflows/automerge-withdraw.yml
	// carry the same literal, so a rename is one change across all three.
	AutoMergeEligibleLabel = "wingman:auto-merge-eligible"
)

// BranchUpdater is GitHub as the poll keeps an auto-merge pull request
// mergeable: the merge state of each PR, and the update that brings a branch up
// to date.
type BranchUpdater interface {
	PullSummaries(ctx context.Context, refs []PullRef) (map[PullRef]PullSummary, error)
	UpdateBranch(ctx context.Context, repo string, number int, expectedHeadSHA string) error
}

// bringBehindUpToDate asks GitHub to bring every auto-merge-eligible pull
// request that is still open, not a draft, and behind its base up to date,
// passing the head it read as the expected one, so the checks main requires run
// against the current main. A pull request the listing shows as a draft or
// without the eligibility label is not read, and a summary GitHub reports
// closed, drafted, or not behind is left alone (a conflicting one, DIRTY, cannot
// be updated). A refused update — the head moved, or GitHub's refusal — is
// logged with the pull request and GitHub's reason, and the rest of the phase
// runs; the phase's own budget running out stops it, so that log never carries a
// timeout. Nothing here fails or holds the poll.
func bringBehindUpToDate(ctx context.Context, d Deps, repos []string, byRepo map[string][]ClosedPR) {
	for _, repo := range repos {
		refs := eligiblePulls(repo, byRepo[repo])
		for start := 0; start < len(refs); start += MaxSummaryRefs {
			if stopped(ctx, d) {
				return
			}
			batch := refs[start:min(start+MaxSummaryRefs, len(refs))]
			summaries, err := d.Branches.PullSummaries(ctx, batch)
			if err != nil {
				if stopped(ctx, d) {
					return
				}
				d.Logger.Warn("pullSummariesUnread", "repo", repo, "prs", len(batch), "err", err.Error())
				continue
			}
			for _, ref := range batch {
				if stopped(ctx, d) {
					return
				}
				summary := summaries[ref]
				if summary.State != PullStateOpen || summary.Draft || summary.MergeState != mergeStateBehind {
					continue
				}
				if err := d.Branches.UpdateBranch(ctx, ref.Repo, ref.Number, summary.HeadSHA); err != nil {
					if stopped(ctx, d) {
						return
					}
					d.Logger.Warn("pullUpdateRefused", "repo", ref.Repo, "pr", ref.Number, "err", err.Error())
					continue
				}
				d.Logger.Info("pullUpdated", "repo", ref.Repo, "pr", ref.Number)
			}
		}
	}
}

// stopped reports whether the phase's budget is spent, naming it once so the
// phase returns rather than logging a timeout as a refusal or an unread summary.
// A call that fails because the budget ran out while it waited is checked here
// before its failure is logged.
func stopped(ctx context.Context, d Deps) bool {
	err := ctx.Err()
	if err == nil {
		return false
	}
	d.Logger.Warn("pullUpdatesStopped", "err", err.Error())
	return true
}

// eligiblePulls is the open pull requests of repo an update may be asked for:
// the non-draft ones carrying the auto-merge eligibility label.
func eligiblePulls(repo string, pulls []ClosedPR) []PullRef {
	refs := make([]PullRef, 0, len(pulls))
	for _, pr := range pulls {
		if pr.Draft || !slices.Contains(pr.Labels, AutoMergeEligibleLabel) {
			continue
		}
		refs = append(refs, PullRef{Repo: repo, Number: pr.Number})
	}
	return refs
}
