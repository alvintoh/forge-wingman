package dispatcher

import "context"

// openPRCount is the open PR count across the allowlist, and whether
// every read behind it succeeded.
type openPRCount struct {
	count int
	known bool
}

// countOpenPRs reads every listed repository, continuing past a failed read so
// each one's reachability is known, and returns the count admission sees (known
// only when every read succeeded) with one RepoReach per repository.
func countOpenPRs(ctx context.Context, d Deps, repos []string) (openPRCount, []RepoReach) {
	total := 0
	known := true
	checkedAt := d.Now()
	reaches := make([]RepoReach, 0, len(repos))
	for _, repo := range repos {
		n, err := d.OpenPRs.OpenReviewPRs(ctx, repo)
		reaches = append(reaches, classifyReach(repo, err, checkedAt))
		if err != nil {
			d.Logger.Info("openPRCountFailed", "repo", repo, "err", err.Error())
			known = false
			continue
		}
		total += n
	}
	if !known {
		return openPRCount{}, reaches
	}
	return openPRCount{count: total, known: true}, reaches
}

// reviewWIPFor is the open PR count a candidate is admitted against. The
// PR a run supersedes is its own predecessor and closes when the replacement
// opens its PR, so while it is open it does not hold the replacement back. A
// state that cannot be read leaves the count whole, which holds the run, and a
// count of zero (none open, or not known) has nothing to take it from.
func reviewWIPFor(ctx context.Context, d Deps, cand Candidate, prs openPRCount) int {
	if cand.SupersededPR <= 0 || prs.count == 0 {
		return prs.count
	}
	open, err := d.OpenPRs.PullOpen(ctx, cand.Repo, cand.SupersededPR)
	if err != nil {
		d.Logger.Info("supersededPRStateUnread", "run", cand.RunID, "pr", cand.SupersededPR, "err", err.Error())
		return prs.count
	}
	if open {
		return prs.count - 1
	}
	return prs.count
}
