package dispatcher

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/alvintoh/forge-wingman/internal/runner"
)

// OpenRewritesKept is the most open PRs the record keeps across every
// repository: the oldest opened are dropped first, so the record stays within
// one document's size as the repositories it covers change.
const OpenRewritesKept = 20

// openRewriteTimeout bounds one repository's open-PR read: its listing, and the
// commits of every head that changed since the recorded one.
const openRewriteTimeout = 60 * time.Second

// OpenRewrite is one open runner PR as the rewrite record keeps it: the lines
// measured up to its head, which the Autonomy trend draws it at while it is
// still open.
type OpenRewrite struct {
	// Repo is the repository the PR lives in, which the record keys it by.
	Repo     string
	PR       int
	Title    string
	URL      string
	OpenedAt time.Time
	// HeadSHA is the head commit the lines below were measured at.
	HeadSHA           string
	AgentLines        int64
	OwnerLines        int64
	UnmeasuredCommits int64
}

// OpenRewriteField is one repository's field of the open rewrite record: the
// PRs its last read found, and when that read happened.
type OpenRewriteField struct {
	ReadAt time.Time
	PRs    []OpenRewrite
}

// OpenRewriteStore keeps each repository's open runner PRs as measured so far,
// one field per repository of one document.
type OpenRewriteStore interface {
	// Read returns every kept PR, oldest opened first, each naming its
	// repository.
	Read(ctx context.Context) ([]OpenRewrite, error)
	// Fields returns each repository's field, its PRs and when it was read, so
	// a reader can tell how old the entries are.
	Fields(ctx context.Context) (map[string]OpenRewriteField, error)
	// Record replaces repo's own field of the record with field, keeping every
	// other repository's field and at most OpenRewritesKept PRs overall. A
	// repository the allowlist no longer lists keeps its field until age trims
	// it.
	Record(ctx context.Context, repo string, field OpenRewriteField) error
}

// measureOpenRewrites records every open runner PR's lines so far, repository
// by repository: each repository is replaced on its own, so a listing that
// fails, times out or names fewer PRs than the last poll changes that
// repository alone. A head unchanged since the recorded one keeps its lines and
// asks GitHub for no commit, which is what keeps a poll's reads to the heads
// that moved.
//
// This is the record's own read, bounded by openRewriteTimeout; the open-PR
// count admission reads is a separate listing and its pages are not counted
// here.
func measureOpenRewrites(ctx context.Context, d Deps, c Config) error {
	fields, err := d.OpenRewrites.Fields(ctx)
	if err != nil {
		return err
	}
	before := make(map[string]map[int]OpenRewrite, len(fields))
	for repo, field := range fields {
		byNumber := make(map[int]OpenRewrite, len(field.PRs))
		for _, pr := range field.PRs {
			byNumber[pr.PR] = pr
		}
		before[repo] = byNumber
	}
	var errs []error
	for _, repo := range c.Repos {
		readCtx, cancel := context.WithTimeout(ctx, openRewriteTimeout)
		pulls, err := d.OpenPRs.OpenPulls(readCtx, repo)
		if err != nil {
			cancel()
			d.Logger.Warn("openRewriteListingFailed", "repo", repo, "err", err.Error())
			continue
		}
		kept := make([]OpenRewrite, 0, len(pulls))
		for _, pr := range pulls {
			if !strings.HasPrefix(pr.Head, runner.BranchPrefix) || !strings.EqualFold(pr.HeadRepo, repo) {
				continue
			}
			entry, ok := openRewriteOf(readCtx, d, repo, pr, before[repo][pr.Number])
			if ok {
				kept = append(kept, entry)
			}
		}
		cancel()
		if err := d.OpenRewrites.Record(ctx, repo, OpenRewriteField{ReadAt: d.Now(), PRs: kept}); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// openRewriteOf measures pr, a run's open PR, keeping prev's lines and reading
// no commit when the head is the one they were measured at. A commit read that
// fails keeps prev whole, so the next poll retries it; with no prev to keep the
// PR is left out of this read rather than recorded unmeasured.
func openRewriteOf(ctx context.Context, d Deps, repo string, pr ClosedPR, prev OpenRewrite) (OpenRewrite, bool) {
	var entry OpenRewrite
	entry.Repo = repo
	entry.PR = pr.Number
	entry.Title = pr.Title
	entry.URL = pr.URL
	entry.OpenedAt = pr.CreatedAt
	entry.HeadSHA = pr.HeadSHA
	recorded := prev.PR == pr.Number && prev.Repo == repo
	if recorded && prev.HeadSHA != "" && prev.HeadSHA == pr.HeadSHA {
		entry.AgentLines, entry.OwnerLines, entry.UnmeasuredCommits = prev.AgentLines, prev.OwnerLines, prev.UnmeasuredCommits
		return entry, true
	}
	commits, err := d.PullRequests.Commits(ctx, repo, pr.Number)
	if err != nil {
		d.Logger.Warn("openRewriteCommitUnread", "repo", repo, "pr", pr.Number, "err", err.Error())
		return prev, recorded
	}
	r := RewriteOf(commits)
	entry.AgentLines, entry.OwnerLines, entry.UnmeasuredCommits = r.AgentLines, r.OwnerLines, r.UnmeasuredCommits
	return entry, true
}
