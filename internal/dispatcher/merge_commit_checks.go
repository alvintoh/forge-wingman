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
	mergeCheckClass     = "merge-check-failed:"
	mergeCheckNoticeKey = "merge-check-failed-"
	// mergeChecksTimeout bounds the whole phase, and mergeChecksRepoTimeout one
	// repository's read, so a slow repository leaves time for the next.
	mergeChecksTimeout     = 60 * time.Second
	mergeChecksRepoTimeout = 10 * time.Second
	// mergeCheckLookback is how long after its merge a pull request's checks are
	// followed. It also keeps the first poll that runs this phase from telling the
	// owner about old merges.
	mergeCheckLookback = 24 * time.Hour
	// mergedPullsPerRead is how many merged pull requests one read lists.
	mergedPullsPerRead = 50
)

// failedConclusions are the check run conclusions, in GraphQL's words, that mean
// the check itself failed. A cancelled, skipped or stale run did not fail: a
// newer merge often cancels an older one's deploy.
var failedConclusions = []string{"FAILURE", "TIMED_OUT", "STARTUP_FAILURE"}

// checkedMerge is one merged pull request and the checks on the commit its merge
// made on the base branch, which GitHub names for a squash, a rebase and a merge
// commit alike.
type checkedMerge struct {
	Number      int       `json:"number"`
	URL         string    `json:"url"`
	Head        string    `json:"headRefName"`
	MergedAt    time.Time `json:"mergedAt"`
	UpdatedAt   time.Time `json:"updatedAt"`
	MergeCommit struct {
		SHA    string `json:"oid"`
		Rollup struct {
			Contexts struct {
				Total int          `json:"totalCount"`
				Nodes []mergeCheck `json:"nodes"`
			} `json:"contexts"`
		} `json:"statusCheckRollup"`
	} `json:"mergeCommit"`
}

// mergeCheck is one check run on a merge commit. A commit status decodes to one
// with no conclusion.
type mergeCheck struct {
	ID         int64  `json:"databaseId"`
	Name       string `json:"name"`
	Conclusion string `json:"conclusion"`
	Suite      struct {
		Run struct {
			Workflow struct {
				Name string `json:"name"`
			} `json:"workflow"`
		} `json:"workflowRun"`
	} `json:"checkSuite"`
}

// title is the check's name as GitHub shows it, "workflow / job", since two
// workflows may each have a job of one name.
func (c mergeCheck) title() string {
	if workflow := c.Suite.Run.Workflow.Name; workflow != "" {
		return workflow + " / " + c.Name
	}
	return c.Name
}

// mergeChecksReader reads a repository's merged pull requests, most recently
// updated first, with their merge commits' checks. more reports that older ones
// were left out. Pull requests may come with an error, when GitHub answered only
// part of the read.
type mergeChecksReader interface {
	mergedPulls(ctx context.Context, repo string) (pulls []checkedMerge, more bool, err error)
	refusedForMinutes(ctx context.Context, repo string, checkRunID int64) (bool, error)
}

var _ mergeChecksReader = GitHub{}

// noticeFailedMergeChecks raises one notice for each check that failed on the
// merge commit of a runner pull request merged within mergeCheckLookback. The
// notice's id names the commit and the check, so the store raises it once. A
// check still running is seen by a later poll. A repository that could not be
// read whole is logged with the reason, and what was read still counts. The phase only
// reads GitHub; the error it returns is a notice that could not be stored, which
// the next poll raises again.
func noticeFailedMergeChecks(ctx context.Context, d Deps, repos []string) error {
	reader, ok := d.Checks.GitHub.(mergeChecksReader)
	if !ok {
		d.Logger.Warn("mergeChecksUnread", "reason", "reader-missing")
		return nil
	}
	var errs []error
	for _, repo := range repos {
		readCtx, cancel := context.WithTimeout(ctx, mergeChecksRepoTimeout)
		pulls, more, err := reader.mergedPulls(readCtx, repo)
		cancel()
		if err != nil {
			reason := "read-failed"
			if refused := (*APIError)(nil); errors.As(err, &refused) {
				reason = "refused"
			}
			d.Logger.Warn("mergeChecksUnread", "reason", reason, "repo", repo, "err", err)
		}
		since := d.Now().Add(-mergeCheckLookback)
		if more && len(pulls) > 0 && pulls[len(pulls)-1].UpdatedAt.After(since) {
			d.Logger.Warn("mergeChecksUnread", "reason", "listing-cut", "repo", repo, "read", len(pulls))
		}
		for _, pull := range pulls {
			if !strings.HasPrefix(pull.Head, runner.BranchPrefix) || pull.MergedAt.Before(since) {
				continue
			}
			contexts := pull.MergeCommit.Rollup.Contexts
			if contexts.Total > len(contexts.Nodes) {
				d.Logger.Warn("mergeChecksUnread", "reason", "too-many-checks", "repo", repo, "pr", pull.Number, "checks", contexts.Total)
			}
			for _, check := range failedMergeChecks(contexts.Nodes) {
				// The pause's own notice tells of a check that never started. One
				// that cannot be told apart is raised, so no failure is hidden.
				refused, err := reader.refusedForMinutes(ctx, repo, check.ID)
				if err != nil {
					d.Logger.Warn("mergeCheckRefusalUnread", "repo", repo, "check", check.title(), "err", err.Error())
				}
				if refused {
					continue
				}
				if err := d.Notices.Raise(ctx, mergeCheckNotice(repo, pull, check.title()), d.Now()); err != nil {
					errs = append(errs, err)
				}
			}
		}
	}
	return errors.Join(errs...)
}

// failedMergeChecks returns each check whose newest run failed, in title order. A rerun that is running, or that passed, takes the failed run's place.
func failedMergeChecks(checks []mergeCheck) []mergeCheck {
	newest := make(map[string]mergeCheck, len(checks))
	for _, check := range checks {
		if check.ID >= newest[check.title()].ID {
			newest[check.title()] = check
		}
	}
	var failed []mergeCheck
	for _, check := range newest {
		if slices.Contains(failedConclusions, check.Conclusion) {
			failed = append(failed, check)
		}
	}
	slices.SortFunc(failed, func(a, b mergeCheck) int { return strings.Compare(a.title(), b.title()) })
	return failed
}

// slackText makes a check's name, which a repository's workflows choose, plain
// text in Slack: escaped as Slack asks, so it can mention nobody and link
// nowhere, on one line, and with no backtick to end the code span it is shown in.
var slackText = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", "`", "'", "\n", " ", "\r", " ")

// mergeCheckNotice names repo's pull request and the check that failed on its
// merge commit.
func mergeCheckNotice(repo string, pull checkedMerge, check string) Notice {
	return Notice{
		ID:     mergeCheckNoticeKey + url.PathEscape(repo) + "-" + pull.MergeCommit.SHA + "-" + url.PathEscape(check),
		Class:  mergeCheckClass + repo + "#" + strconv.Itoa(pull.Number),
		Detail: "check `" + slackText.Replace(check) + "` failed on the merge commit",
		Link:   pull.URL,
	}
}

// mergedPullsQuery reads the checks through statusCheckRollup rather than the
// REST listing of a commit's check runs, which also holds the jobs of every
// workflow dispatched or scheduled while that commit was the branch's head.
var mergedPullsQuery = fmt.Sprintf(`query($owner: String!, $name: String!) {
  repository(owner: $owner, name: $name) {
    pullRequests(states: MERGED, first: %d, orderBy: {field: UPDATED_AT, direction: DESC}) {
      pageInfo { hasNextPage }
      nodes {
        number url headRefName mergedAt updatedAt
        mergeCommit { oid statusCheckRollup { contexts(first: %d) { totalCount nodes {
          ... on CheckRun { databaseId name conclusion checkSuite { workflowRun { workflow { name } } } }
        } } } }
      }
    }
  }
}`, mergedPullsPerRead, checkRunsPerPage)

// mergedPulls reads repo's merged pull requests and their merge commits' checks
// with one GraphQL request. Errors GitHub answers beside data come back with that
// data, as an *APIError carrying the first one's message.
func (g GitHub) mergedPulls(ctx context.Context, repo string) ([]checkedMerge, bool, error) {
	owner, name, _ := strings.Cut(repo, "/")
	action := "read the merge checks of " + repo
	// Strings always encode.
	payload, _ := json.Marshal(map[string]any{
		"query": mergedPullsQuery, "variables": map[string]string{"owner": owner, "name": name},
	})
	res, err := g.do(ctx, http.MethodPost, g.endpoint()+"/graphql", bytes.NewReader(payload), action)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = res.Body.Close() }()
	var body struct {
		Data struct {
			Repository struct {
				Pulls *struct {
					PageInfo struct {
						More bool `json:"hasNextPage"`
					} `json:"pageInfo"`
					Nodes []checkedMerge `json:"nodes"`
				} `json:"pullRequests"`
			} `json:"repository"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, maxPullsResponseBytes)).Decode(&body); err != nil {
		return nil, false, fmt.Errorf("%s: decoding the reply: %w", action, err)
	}
	pulls := body.Data.Repository.Pulls
	if len(body.Errors) > 0 {
		reason := body.Errors[0].Message
		err = &APIError{Status: res.StatusCode, Reason: reason, message: "GitHub refused to " + action + ": " + reason}
	} else if pulls == nil {
		err = fmt.Errorf("%s: the reply names no pull requests", action)
	}
	if pulls == nil {
		return nil, false, err
	}
	return pulls.Nodes, pulls.PageInfo.More, err
}
