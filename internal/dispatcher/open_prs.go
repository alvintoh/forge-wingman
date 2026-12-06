package dispatcher

import (
	"context"
	"strings"
	"time"

	"github.com/alvintoh/forge-wingman/internal/runner"
)

// openPRCount is the open PR count across the allowlist, whether every read
// behind it succeeded, each repository's open pull requests as that read listed
// them, which later phases consider rather than listing again, and when the read
// began.
type openPRCount struct {
	count  int
	known  bool
	byRepo map[string][]ClosedPR
	readAt time.Time
}

// countOpenPRs reads every listed repository, continuing past a failed read so
// each one's reachability is known, and returns the count admission sees (known
// only when every read succeeded), each repository's open pull requests as it
// listed them, and one RepoReach per repository.
func countOpenPRs(ctx context.Context, d Deps, repos []string) (openPRCount, []RepoReach) {
	total := 0
	known := true
	checkedAt := d.Now()
	reaches := make([]RepoReach, 0, len(repos))
	byRepo := make(map[string][]ClosedPR, len(repos))
	for _, repo := range repos {
		pulls, err := d.OpenPRs.OpenPulls(ctx, repo)
		reaches = append(reaches, classifyReach(repo, err, checkedAt))
		if err != nil {
			d.Logger.Info("openPRCountFailed", "repo", repo, "err", err.Error())
			known = false
			continue
		}
		total += reviewCount(pulls)
		byRepo[repo] = pulls
	}
	out := openPRCount{byRepo: byRepo, readAt: checkedAt}
	if known {
		out.count, out.known = total, true
	}
	return out, reaches
}

// reviewCount is how many of pulls await the owner's review: every open PR,
// drafts and any head branch included, leaving out one a bot account opened
// unless its head branch is one of the runner's own.
func reviewCount(pulls []ClosedPR) int {
	n := 0
	for _, pr := range pulls {
		if IsBotLogin(pr.Author) && !strings.HasPrefix(pr.Head, runner.BranchPrefix) {
			continue
		}
		n++
	}
	return n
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
