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

// openRewriteTimeout bounds the open-PR read of one poll: the commits of every
// head that changed since the recorded one, across every repository.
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
	// other repository's field and at most OpenRewritesKept PRs overall. A field
	// already read later than field.ReadAt is kept, so an overlapping poll's
	// older listing cannot replace a newer one.
	Record(ctx context.Context, repo string, field OpenRewriteField) error
	// Prune drops the field of every repository repos does not name, so a
	// repository taken off the allowlist stops reading as open. An empty repos
	// drops nothing.
	Prune(ctx context.Context, repos []string) error
}

// measureOpenRewrites records every open runner PR's lines so far from listed,
// the open pull requests the poll's count read at listedAt, so a poll lists each
// repository once. Each repository is replaced on its own: one absent from listed
// failed to list and keeps its previous entries, while one repos no longer names
// loses its field. The commit reads share one
// deadline of timeout while the record's own read and writes do not, so what was
// read before it expired is still recorded. A head unchanged since the recorded
// one keeps its lines and asks GitHub for no commit.
func measureOpenRewrites(ctx context.Context, d Deps, repos []string, listed map[string][]ClosedPR, listedAt time.Time, timeout time.Duration) error {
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
	readCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var errs []error
	for _, repo := range repos {
		pulls, ok := listed[repo]
		if !ok {
			continue
		}
		kept := make([]OpenRewrite, 0, len(pulls))
		for _, pr := range pulls {
			if !strings.HasPrefix(pr.Head, runner.BranchPrefix) || !strings.EqualFold(pr.HeadRepo, repo) {
				continue
			}
			prev, recorded := before[repo][pr.Number]
			if entry, ok := openRewriteOf(readCtx, d, repo, pr, prev, recorded); ok {
				kept = append(kept, entry)
			}
		}
		if err := d.OpenRewrites.Record(ctx, repo, OpenRewriteField{ReadAt: listedAt, PRs: kept}); err != nil {
			errs = append(errs, err)
		}
	}
	if err := d.OpenRewrites.Prune(ctx, repos); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// openRewriteOf measures pr, a run's open PR, keeping prev's lines and reading
// no commit when the head is the one they were measured at. A commit read that
// fails keeps prev whole, so the next poll retries it; with nothing recorded the
// PR is left out of this read rather than recorded unmeasured. An opening time
// ahead of the clock, or missing, is recorded as the clock, so the trim neither
// keeps that PR forever nor drops it first.
func openRewriteOf(ctx context.Context, d Deps, repo string, pr ClosedPR, prev OpenRewrite, recorded bool) (OpenRewrite, bool) {
	var entry OpenRewrite
	entry.Repo = repo
	entry.PR = pr.Number
	entry.Title = pr.Title
	entry.URL = pr.URL
	entry.OpenedAt = pr.CreatedAt
	if now := d.Now(); entry.OpenedAt.IsZero() || entry.OpenedAt.After(now) {
		entry.OpenedAt = now
	}
	entry.HeadSHA = pr.HeadSHA
	if prev.HeadSHA != "" && prev.HeadSHA == pr.HeadSHA {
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
