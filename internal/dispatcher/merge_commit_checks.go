package dispatcher

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/alvintoh/forge-wingman/internal/runner"
)

const (
	mergeCommitCheckClass     = "merge-check-failed:"
	mergeCommitCheckNoticeKey = "merge-check-failed-"
	mergeCommitChecksTimeout  = 30 * time.Second
	mergeCommitCheckLookback  = 7 * 24 * time.Hour
	mergeCommitChecksPerPoll  = 50
)

// mergeCommitCheckReader reads a commit's check runs for the failed
// merge-commit notice. GitHub implements it through GraphQL's
// statusCheckRollup, which works on a private repository as PullSummaries does.
type mergeCommitCheckReader interface {
	mergeCommitCheckRuns(ctx context.Context, repo, sha string) ([]checkRun, error)
}

var _ mergeCommitCheckReader = GitHub{}

// mergeChecksRefusal is a check-runs read GitHub refused in a GraphQL reply,
// carrying GitHub's own reason for the log.
type mergeChecksRefusal struct{ reason string }

func (e *mergeChecksRefusal) Error() string { return "GitHub refused: " + e.reason }

// cachedPullRequests serves each repository's closed listing from one
// usable read in a poll, so the phases that read it share that listing. A
// truncated listing is usable and cached with its sentinel error; another
// failure is not cached, so another phase still tries it.
type cachedPullRequests struct {
	PullRequests
	closed map[string]closedPullListing
}

type closedPullListing struct {
	prs []ClosedPR
	err error
}

// withCachedClosedPullRequests wraps p so its usable closed listings are
// shared across one poll.
func withCachedClosedPullRequests(p PullRequests) PullRequests {
	return &cachedPullRequests{PullRequests: p, closed: map[string]closedPullListing{}}
}

func (c *cachedPullRequests) Closed(ctx context.Context, repo string) ([]ClosedPR, error) {
	if listing, ok := c.closed[repo]; ok {
		return listing.prs, listing.err
	}
	prs, err := c.PullRequests.Closed(ctx, repo)
	if err != nil && !errors.Is(err, ErrClosedTruncated) {
		return prs, err
	}
	c.closed[repo] = closedPullListing{prs: prs, err: err}
	return prs, err
}

// mergeCommitCandidate is one merged runner pull request whose merge commit's
// checks the notice phase reads.
type mergeCommitCandidate struct {
	repo string
	pr   ClosedPR
}

// noticeFailedMergeCommitChecks raises one notice for each check run that has
// completed outside greenConclusions on a merged runner pull request's merge
// commit, naming the pull request and the check. Only merges inside
// mergeCommitCheckLookback are considered, newest first, and at most
// mergeCommitChecksPerPoll are read per poll; the rest are logged as skipped.
// A check still running waits for the next poll, and a notice keeps an id
// naming the repository, pull request, merge commit and check, so the store
// raises the same failure once. A listing or check read that fails is logged
// with GitHub's reason and skipped; the phase reverts, blocks and retries
// nothing.
func noticeFailedMergeCommitChecks(ctx context.Context, d Deps, repos []string) error {
	reader, ok := d.Checks.GitHub.(mergeCommitCheckReader)
	if !ok {
		d.Logger.Warn("mergeChecksUnavailable", "reason", "check-run reader not implemented")
		return nil
	}
	now := d.Now()
	var errs []error
	var candidates []mergeCommitCandidate
	for _, repo := range repos {
		if err := ctx.Err(); err != nil {
			d.Logger.Warn("mergeChecksStopped", "err", err.Error())
			return errors.Join(append(errs, err)...)
		}
		prs, err := d.PullRequests.Closed(ctx, repo)
		if err != nil && !errors.Is(err, ErrClosedTruncated) {
			d.Logger.Warn("mergeChecksListingFailed", "repo", repo,
				"reason", mergeChecksUnreadReason(err), "err", err.Error())
			continue
		}
		for _, pr := range prs {
			if mergedRunnerPull(pr, now) {
				candidates = append(candidates, mergeCommitCandidate{repo: repo, pr: pr})
			}
		}
	}
	slices.SortStableFunc(candidates, func(a, b mergeCommitCandidate) int {
		return b.pr.MergedAt.Compare(a.pr.MergedAt)
	})
	if len(candidates) > mergeCommitChecksPerPoll {
		d.Logger.Info("mergeChecksSkipped", "count", len(candidates)-mergeCommitChecksPerPoll,
			"limit", mergeCommitChecksPerPoll)
		candidates = candidates[:mergeCommitChecksPerPoll]
	}
	for i, cand := range candidates {
		if err := ctx.Err(); err != nil {
			d.Logger.Warn("mergeChecksStopped", "err", err.Error(), "remaining", len(candidates)-i)
			return errors.Join(append(errs, err)...)
		}
		runs, err := reader.mergeCommitCheckRuns(ctx, cand.repo, cand.pr.MergeCommit)
		if err != nil {
			logMergeCommitChecksUnread(d, cand.repo, cand.pr, err)
			continue
		}
		for _, check := range failedMergeCommitChecks(runs) {
			n := failedMergeCommitNotice(cand.repo, cand.pr, check)
			if err := d.Notices.Raise(ctx, n, d.Now()); err != nil {
				d.Logger.Warn("mergeChecksNoticeNotRaised", "repo", cand.repo, "pr", cand.pr.Number,
					"check", check, "err", err.Error())
				errs = append(errs, err)
				continue
			}
		}
	}
	return errors.Join(errs...)
}

// mergedRunnerPull reports whether pr is a runner pull request that merged
// recently enough, with a merge commit to read its checks from.
func mergedRunnerPull(pr ClosedPR, now time.Time) bool {
	if pr.MergedAt.IsZero() || pr.MergeCommit == "" || !strings.HasPrefix(pr.Head, runner.BranchPrefix) {
		return false
	}
	age := now.Sub(pr.MergedAt)
	return age >= 0 && age <= mergeCommitCheckLookback
}

// failedMergeCommitChecks returns the names of the check runs whose newest run
// on the commit is CheckFailing, in name order.
func failedMergeCommitChecks(runs []checkRun) []string {
	states := newestRunStates(runs)
	var failed []string
	for name, state := range states {
		if name != "" && state == CheckFailing {
			failed = append(failed, name)
		}
	}
	slices.Sort(failed)
	return failed
}

// failedMergeCommitNotice names repo's pull request pr and the check that
// failed on its merge commit.
func failedMergeCommitNotice(repo string, pr ClosedPR, check string) Notice {
	link := pr.URL
	if link == "" {
		link = fmt.Sprintf("https://github.com/%s/pull/%d", repo, pr.Number)
	}
	id := mergeCommitCheckNoticeKey + url.PathEscape(repo) + "-" +
		strconv.Itoa(pr.Number) + "-" + url.PathEscape(pr.MergeCommit) + "-" + url.PathEscape(check)
	return Notice{
		ID:     id,
		Class:  mergeCommitCheckClass + repo + "#" + strconv.Itoa(pr.Number),
		Detail: "check " + check + " failed on the merge commit of " + repo + "#" + strconv.Itoa(pr.Number),
		Link:   link,
	}
}

// logMergeCommitChecksUnread logs a merge commit's check read that failed,
// naming GitHub's own reason when it gave one.
func logMergeCommitChecksUnread(d Deps, repo string, pr ClosedPR, err error) {
	d.Logger.Warn("mergeChecksUnread", "repo", repo, "pr", pr.Number, "sha", pr.MergeCommit,
		"reason", mergeChecksUnreadReason(err), "err", err.Error())
}

// mergeChecksUnreadReason is GitHub's own reason when err carries one, and
// err's message otherwise.
func mergeChecksUnreadReason(err error) string {
	var refused *APIError
	if errors.As(err, &refused) && refused.Reason != "" {
		return refused.Reason
	}
	var graphql *mergeChecksRefusal
	if errors.As(err, &graphql) && graphql.reason != "" {
		return graphql.reason
	}
	return err.Error()
}

// mergeCommitCheckQuery reads a commit's check runs through GraphQL's
// statusCheckRollup, the read that works on a private repository where the REST
// checks endpoint is refused.
var mergeCommitCheckQuery = fmt.Sprintf(`query($owner: String!, $name: String!, $oid: GitObjectID!) {
  repository(owner: $owner, name: $name) {
    object(oid: $oid) {
      ... on Commit {
        statusCheckRollup {
          contexts(first: %d) {
            totalCount
            nodes {
              __typename
              ... on CheckRun { databaseId name status conclusion }
            }
          }
        }
      }
    }
  }
}`, checkRunsPerPage)

// mergeCommitCheckRuns reads sha's check runs of repo through GraphQL's
// statusCheckRollup, which works on a private repository. More checks than one
// read holds is an error rather than a guess. A partial reply with data is
// taken, as PullSummaries takes one; a refusal with no data carries GitHub's
// reason.
func (g GitHub) mergeCommitCheckRuns(ctx context.Context, repo, sha string) ([]checkRun, error) {
	owner, name, ok := strings.Cut(repo, "/")
	if !ok {
		return nil, fmt.Errorf("%q is not an owner/name repository", repo)
	}
	payload, err := json.Marshal(map[string]any{
		"query":     mergeCommitCheckQuery,
		"variables": map[string]string{"owner": owner, "name": name, "oid": sha},
	})
	if err != nil {
		return nil, fmt.Errorf("encoding the check runs read of %s@%s: %w", repo, sha, err)
	}
	res, err := g.do(ctx, http.MethodPost, g.endpoint()+"/graphql", bytes.NewReader(payload),
		fmt.Sprintf("read the check runs of %s@%s", repo, sha))
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()
	var body struct {
		Data *struct {
			Repository *struct {
				Object *struct {
					StatusCheckRollup *struct {
						Contexts struct {
							TotalCount int `json:"totalCount"`
							Nodes      []struct {
								Type       string `json:"__typename"`
								DatabaseID int64  `json:"databaseId"`
								Name       string `json:"name"`
								Status     string `json:"status"`
								Conclusion string `json:"conclusion"`
							} `json:"nodes"`
						} `json:"contexts"`
					} `json:"statusCheckRollup"`
				} `json:"object"`
			} `json:"repository"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, maxPullsResponseBytes)).Decode(&body); err != nil {
		return nil, fmt.Errorf("decoding the check runs of %s@%s: %w", repo, sha, err)
	}
	refusal := func() error {
		return fmt.Errorf("reading the check runs of %s@%s: %w", repo, sha,
			&mergeChecksRefusal{reason: body.Errors[0].Message})
	}
	if body.Data == nil || body.Data.Repository == nil {
		if len(body.Errors) > 0 {
			return nil, refusal()
		}
		return nil, fmt.Errorf("GitHub returned no repository for the check runs of %s@%s", repo, sha)
	}
	if body.Data.Repository.Object == nil {
		if len(body.Errors) > 0 {
			return nil, refusal()
		}
		return nil, fmt.Errorf("GitHub returned no commit %s in %s for its check runs", sha, repo)
	}
	rollup := body.Data.Repository.Object.StatusCheckRollup
	if rollup == nil {
		return nil, nil
	}
	if rollup.Contexts.TotalCount > len(rollup.Contexts.Nodes) {
		return nil, fmt.Errorf("%d checks on %s@%s exceed the %d one read holds",
			rollup.Contexts.TotalCount, repo, sha, checkRunsPerPage)
	}
	runs := make([]checkRun, 0, len(rollup.Contexts.Nodes))
	for _, node := range rollup.Contexts.Nodes {
		if node.Type != "CheckRun" {
			continue
		}
		runs = append(runs, checkRun{
			ID:         node.DatabaseID,
			Name:       node.Name,
			Status:     strings.ToLower(node.Status),
			Conclusion: strings.ToLower(node.Conclusion),
		})
	}
	return runs, nil
}
