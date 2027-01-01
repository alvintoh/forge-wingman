package dispatcher

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/alvintoh/forge-wingman/internal/runner"
)

const (
	githubEndpoint = "https://api.github.com"
	// GitHubAPIVersion is the REST version the workflow-dispatch documentation
	// is written against; GitHub ignores the header's version rather than the
	// shape of the request.
	GitHubAPIVersion = "2026-03-10"
	// maxErrorBytes caps how much of a refusal is kept for the log, since a
	// failure is reported by its message and not by the rest of the body.
	maxErrorBytes = 512
	// maxLinearResponseBytes bounds one Linear page: a page of a hundred
	// oversized descriptions is a ticket the query should not have asked for.
	maxLinearResponseBytes = 4 << 20
	// maxRepoResponseBytes bounds a "get a repository" reply: the field this
	// product reads from it is one boolean.
	maxRepoResponseBytes = 64 << 10
	// maxDispatchReplyBytes bounds a dispatch reply: the field this product
	// reads from it is one address.
	maxDispatchReplyBytes = 8 << 10
	// pullsPerPage is how many open PRs one listing page reads, and maxPullsPages
	// how many pages a count walks.
	pullsPerPage  = 100
	maxPullsPages = 5
	// maxPullsResponseBytes bounds one page of the open-PR listing.
	maxPullsResponseBytes = 4 << 20
	// closedPRsPerPage is how many closed pull requests one rewrite-rate read
	// lists, and how many commits of one pull request it reads.
	closedPRsPerPage = 100
	// maxListPages bounds how many pages a closed-PR or commit listing is
	// followed for; a listing cut there is reported rather than undercounted.
	maxListPages = 10
	// checkRunsPerPage is how many check runs one read of a commit holds.
	checkRunsPerPage = 100
	// pullCommitsCeiling is how many commits GitHub lists for one pull request.
	pullCommitsCeiling = 250
)

// greenConclusions are the check run conclusions that do not hold a merge, as
// the REST API spells them; GraphQL's uppercase is lowered to match.
var greenConclusions = []string{"success", "neutral", "skipped"}

// GitHub starts the run workflow in one repository.
type GitHub struct {
	Endpoint string
	// Token is the credential every call carries: the dispatcher's per-poll App
	// installation token (or its personal fallback), or the surface's merge
	// token.
	Token string
	// Workflow is the run workflow's file name, which the dispatch endpoint
	// accepts in place of its numeric id.
	Workflow string
	// Branch is the ref the workflow is dispatched from: the runner's
	// Workload Identity Federation trusts main only, and run.yml's jobs are
	// gated on it.
	Branch string
	Client *http.Client
	// Models is the owner's saved model for each phase; nil dispatches none.
	Models SavedModels
}

// SavedChoice is the owner's saved models as Dispatch sends them: none where
// there is no reader or the read failed. The reader logs its own failure.
func (g GitHub) SavedChoice(ctx context.Context) runner.ModelChoice {
	if g.Models == nil {
		return runner.ModelChoice{}
	}
	saved, _, err := g.Models.Saved(ctx)
	if err != nil {
		return runner.ModelChoice{}
	}
	return saved
}

// Dispatch starts the run workflow for the claimed run in the repository the
// ticket's repo: label was allowlisted to, and returns the address of the
// Actions run it started, empty when the reply names none.
//
// The endpoint answers 204 with no body unless the request sets
// return_run_details, and answers 200 carrying the workflow run it started when
// it does, whose html_url is that run's address (the REST reference's "Create a
// workflow dispatch event"). The field is asked for rather than assumed, since a
// 204 records nothing to link.
//
// The attempt input carries the attempt the claim booked under, so the run
// settles that reservation and no later one; the workflow must declare the
// input before this sends it, or GitHub answers 422. return_run_details is a
// request field beside ref and inputs, not an input the workflow declares.
//
// The phases the owner saved a model for add that model's input; a phase not
// saved, or a read that failed, adds none. A ticket's own model label still wins
// in the workflow.
//
// A claim of the plan or the repair stage dispatches with that stage, which gates
// the workflows' jobs onto it; every other claim dispatches no stage, which the
// workflows' own default reads as build.
func (g GitHub) Dispatch(ctx context.Context, c Claim) (string, error) {
	if c.ResumeURL != "" {
		if err := g.RerunFailedJobs(ctx, c.Repo, c.ResumeURL); err != nil {
			return "", err
		}
		return c.ResumeURL, nil
	}
	inputs := map[string]string{"run_id": c.RunID, "attempt": strconv.Itoa(c.Attempt)}
	if c.Stage == StagePlan || c.Stage == StageRepair {
		inputs["stage"] = c.Stage
	}
	maps.Copy(inputs, modelInputs(g.SavedChoice(ctx)))
	body, err := json.Marshal(map[string]any{
		"ref":                g.Branch,
		"inputs":             inputs,
		"return_run_details": true,
	})
	if err != nil {
		return "", fmt.Errorf("encoding the dispatch request: %w", err)
	}
	endpoint := fmt.Sprintf("%s/repos/%s/actions/workflows/%s/dispatches",
		g.endpoint(), c.Repo, url.PathEscape(g.Workflow))
	action := fmt.Sprintf("dispatch run %s in %s", c.RunID, c.Repo)
	res, err := g.do(ctx, http.MethodPost, endpoint, bytes.NewReader(body), action)
	if err != nil {
		return "", err
	}
	defer func() { _ = res.Body.Close() }()
	return dispatchRunURL(res.Body), nil
}

// dispatchRunURL is the address a dispatch reply names, empty for a reply that
// names none and for a body that does not decode whole: only a reply read in
// full may be served, since a half-read one can carry a partial address. The
// dispatch stands either way, so a reply without an address is no failure.
func dispatchRunURL(body io.Reader) string {
	var reply struct {
		HTMLURL string `json:"html_url"`
	}
	if err := json.NewDecoder(io.LimitReader(body, maxDispatchReplyBytes)).Decode(&reply); err != nil {
		return ""
	}
	return reply.HTMLURL
}

// Private reports whether repo is a private repository, read live from
// GitHub's own API (FR-22) rather than a hand-maintained list, which goes
// stale the moment a repository's visibility changes.
func (g GitHub) Private(ctx context.Context, repo string) (bool, error) {
	endpoint := fmt.Sprintf("%s/repos/%s", g.endpoint(), repo)
	res, err := g.do(ctx, http.MethodGet, endpoint, nil, fmt.Sprintf("read repository %s", repo))
	if err != nil {
		return false, err
	}
	defer func() { _ = res.Body.Close() }()
	var body struct {
		Private bool `json:"private"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, maxRepoResponseBytes)).Decode(&body); err != nil {
		return false, fmt.Errorf("decoding repository %s: %w", repo, err)
	}
	return body.Private, nil
}

// PullOpen reports whether pull request number in repo is open.
func (g GitHub) PullOpen(ctx context.Context, repo string, number int) (bool, error) {
	endpoint := fmt.Sprintf("%s/repos/%s/pulls/%d", g.endpoint(), repo, number)
	res, err := g.do(ctx, http.MethodGet, endpoint, nil, fmt.Sprintf("read pull request %d in %s", number, repo))
	if err != nil {
		return false, err
	}
	defer func() { _ = res.Body.Close() }()
	var body struct {
		State string `json:"state"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, maxRepoResponseBytes)).Decode(&body); err != nil {
		return false, fmt.Errorf("decoding pull request %d of %s: %w", number, repo, err)
	}
	return body.State == "open", nil
}

// ErrClosedTruncated is returned with the PRs read when the closed listing runs
// past the page cap, so the caller can tell a window that may hide merges.
var ErrClosedTruncated = errors.New("the closed pull request listing was cut at the page cap")

// Closed returns repo's closed pull requests, most recently updated first, up to
// maxListPages pages: the window a merged PR is first measured in and a revert is
// seen in, both read from the one listing. A listing cut at the cap returns the
// PRs read with ErrClosedTruncated.
func (g GitHub) Closed(ctx context.Context, repo string) ([]ClosedPR, error) {
	endpoint := fmt.Sprintf("%s/repos/%s/pulls?state=closed&sort=updated&direction=desc&per_page=%d",
		g.endpoint(), repo, closedPRsPerPage)
	var out []ClosedPR
	capped, err := g.paged(ctx, endpoint, fmt.Sprintf("list closed pull requests in %s", repo), func(body io.Reader) error {
		page, err := decodeClosedPRs(body, repo)
		out = append(out, page...)
		return err
	})
	if err != nil {
		return nil, err
	}
	if capped {
		return out, ErrClosedTruncated
	}
	return out, nil
}

// paged reads endpoint and every page its Link header names next, up to
// maxListPages, handing each body to each. It reports whether the cap cut the
// listing off. A next link to another host is not followed, so the token goes
// only where it was meant to.
func (g GitHub) paged(ctx context.Context, endpoint, action string, each func(io.Reader) error) (capped bool, err error) {
	for page := 1; endpoint != ""; page++ {
		if page > maxListPages {
			return true, nil
		}
		res, err := g.do(ctx, http.MethodGet, endpoint, nil, action)
		if err != nil {
			return false, err
		}
		next := nextLink(res.Header.Get("Link"))
		err = each(res.Body)
		_ = res.Body.Close()
		if err != nil {
			return false, err
		}
		if next != "" && !strings.HasPrefix(next, g.endpoint()+"/") {
			return false, fmt.Errorf("%s: the next page is on another host", action)
		}
		endpoint = next
	}
	return false, nil
}

// nextLink is the rel="next" target of a Link header, or "".
func nextLink(header string) string {
	for _, part := range strings.Split(header, ",") {
		target, rel, ok := strings.Cut(part, ";")
		if !ok || !strings.Contains(rel, `rel="next"`) {
			continue
		}
		return strings.Trim(strings.TrimSpace(target), "<>")
	}
	return ""
}

// Pull returns one pull request of repo, whatever its state.
func (g GitHub) Pull(ctx context.Context, repo string, number int) (ClosedPR, error) {
	endpoint := fmt.Sprintf("%s/repos/%s/pulls/%d", g.endpoint(), repo, number)
	res, err := g.do(ctx, http.MethodGet, endpoint, nil, fmt.Sprintf("read pull request %s#%d", repo, number))
	if err != nil {
		return ClosedPR{}, err
	}
	defer func() { _ = res.Body.Close() }()
	pulls, err := decodeClosedPRs(res.Body, repo)
	if err != nil {
		return ClosedPR{}, err
	}
	if len(pulls) == 0 {
		return ClosedPR{}, fmt.Errorf("GitHub answered no pull request for %s#%d", repo, number)
	}
	return pulls[0], nil
}

// PullStatus is where one pull request stands: whether it is open, a draft or
// merged, and the commit its head is at.
type PullStatus struct {
	Open    bool
	Draft   bool
	Merged  bool
	HeadSHA string
}

// PullState reads where one pull request of repo stands.
func (g GitHub) PullState(ctx context.Context, repo string, number int) (PullStatus, error) {
	endpoint := fmt.Sprintf("%s/repos/%s/pulls/%d", g.endpoint(), repo, number)
	res, err := g.do(ctx, http.MethodGet, endpoint, nil, fmt.Sprintf("read pull request %s#%d", repo, number))
	if err != nil {
		return PullStatus{}, err
	}
	defer func() { _ = res.Body.Close() }()
	var body struct {
		State  string `json:"state"`
		Draft  bool   `json:"draft"`
		Merged bool   `json:"merged"`
		Head   struct {
			SHA string `json:"sha"`
		} `json:"head"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, maxPullsResponseBytes)).Decode(&body); err != nil {
		return PullStatus{}, fmt.Errorf("decoding pull request %s#%d: %w", repo, number, err)
	}
	return PullStatus{Open: body.State == "open", Draft: body.Draft, Merged: body.Merged, HeadSHA: body.Head.SHA}, nil
}

// mainWalkLimit is how many commits of a branch's first-parent chain a red
// main is traced back through to the commit that turned it red.
const mainWalkLimit = 20

// FirstParents returns branch's first-parent chain, its head first, at most
// mainWalkLimit commits: the commits a branch merged in one by one, with no
// commit a merge brought in beside them.
func (g GitHub) FirstParents(ctx context.Context, repo, branch string) ([]string, error) {
	endpoint := fmt.Sprintf("%s/repos/%s/commits?sha=%s&per_page=%d", g.endpoint(), repo, url.QueryEscape(branch), mainWalkLimit)
	res, err := g.do(ctx, http.MethodGet, endpoint, nil, fmt.Sprintf("list the commits of %s@%s", repo, branch))
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()
	var commits []struct {
		SHA     string `json:"sha"`
		Parents []struct {
			SHA string `json:"sha"`
		} `json:"parents"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, maxPullsResponseBytes)).Decode(&commits); err != nil {
		return nil, fmt.Errorf("decoding the commits of %s@%s: %w", repo, branch, err)
	}
	if len(commits) == 0 || commits[0].SHA == "" {
		return nil, fmt.Errorf("GitHub answered no commit for %s@%s", repo, branch)
	}
	// The listing is newest first, a merge's other parents among it, so the
	// chain follows each commit's first parent rather than the listing's order.
	firstParent := make(map[string]string, len(commits))
	for _, c := range commits {
		if len(c.Parents) > 0 {
			firstParent[c.SHA] = c.Parents[0].SHA
		} else {
			firstParent[c.SHA] = ""
		}
	}
	chain := []string{commits[0].SHA}
	for len(chain) < mainWalkLimit {
		next, listed := firstParent[chain[len(chain)-1]]
		if !listed || next == "" {
			break
		}
		// A parent the listing stops short of is still named; only its own
		// parent is unknown.
		chain = append(chain, next)
	}
	return chain, nil
}

// OpenPulls returns repo's open pull requests, failing rather than returning a
// listing that may be short when they fill maxPullsPages pages.
func (g GitHub) OpenPulls(ctx context.Context, repo string) ([]ClosedPR, error) {
	var out []ClosedPR
	for page := 1; page <= maxPullsPages; page++ {
		endpoint := fmt.Sprintf("%s/repos/%s/pulls?state=open&per_page=%d&page=%d", g.endpoint(), repo, pullsPerPage, page)
		res, err := g.do(ctx, http.MethodGet, endpoint, nil, fmt.Sprintf("list open pull requests in %s", repo))
		if err != nil {
			return nil, err
		}
		pulls, err := decodeClosedPRs(res.Body, repo)
		_ = res.Body.Close()
		if err != nil {
			return nil, err
		}
		out = append(out, pulls...)
		if len(pulls) < pullsPerPage {
			return out, nil
		}
	}
	return nil, fmt.Errorf("%s may hold more than %d open pull requests", repo, maxPullsPages*pullsPerPage)
}

// revertPullMutation opens a revert of a pull request, the way GitHub's Revert
// button does: a branch holding the revert commit, and a pull request from it.
const revertPullMutation = `mutation($id: ID!, $title: String!, $body: String!) {
revertPullRequest(input: {pullRequestId: $id, title: $title, body: $body}) { revertPullRequest { number } }
}`

// RevertPull opens a pull request that reverts pr, titled title with body, and
// returns its number. It needs contents and pull requests write on pr's
// repository; GitHub refuses it inside a 200 reply, which comes back as an error.
func (g GitHub) RevertPull(ctx context.Context, pr ClosedPR, title, body string) (int, error) {
	if pr.NodeID == "" {
		return 0, fmt.Errorf("pull request #%d carries no GraphQL id to revert it by", pr.Number)
	}
	payload, err := json.Marshal(map[string]any{
		"query":     revertPullMutation,
		"variables": map[string]string{"id": pr.NodeID, "title": title, "body": body},
	})
	if err != nil {
		return 0, fmt.Errorf("encoding the revert of #%d: %w", pr.Number, err)
	}
	action := fmt.Sprintf("revert pull request #%d", pr.Number)
	res, err := g.do(ctx, http.MethodPost, g.endpoint()+"/graphql", bytes.NewReader(payload), action)
	if err != nil {
		return 0, err
	}
	defer func() { _ = res.Body.Close() }()
	var reply struct {
		Data *struct {
			Revert *struct {
				PullRequest *struct {
					Number int `json:"number"`
				} `json:"revertPullRequest"`
			} `json:"revertPullRequest"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, maxRepoResponseBytes)).Decode(&reply); err != nil {
		return 0, fmt.Errorf("decoding the revert of #%d: %w", pr.Number, err)
	}
	// A revert GitHub opened is taken even beside an error, since it exists.
	if d := reply.Data; d != nil && d.Revert != nil && d.Revert.PullRequest != nil && d.Revert.PullRequest.Number > 0 {
		return d.Revert.PullRequest.Number, nil
	}
	if len(reply.Errors) > 0 {
		return 0, fmt.Errorf("GitHub refused to %s: %s", action, reply.Errors[0].Message)
	}
	return 0, fmt.Errorf("GitHub answered no revert pull request for #%d", pr.Number)
}

// ChecksGreen reports whether commit sha of repo passes everything that gates
// a merge: every check run completed green, and the combined commit status,
// when the commit has any status, is success.
// A commit with no check run is not green.
func (g GitHub) ChecksGreen(ctx context.Context, repo, sha string) (bool, error) {
	runsGreen, err := g.checkRunsGreen(ctx, repo, sha)
	if err != nil || !runsGreen {
		return false, err
	}
	return g.statusGreen(ctx, repo, sha)
}

// checkRunsGreen reports whether the commit has check runs and every one has
// concluded green.
func (g GitHub) checkRunsGreen(ctx context.Context, repo, sha string) (bool, error) {
	runs, err := g.checkRuns(ctx, repo, sha)
	if err != nil || len(runs) == 0 {
		return false, err
	}
	for _, run := range runs {
		if !slices.Contains(greenConclusions, run.Conclusion) {
			return false, nil
		}
	}
	return true, nil
}

// statusGreen reads the commit's combined status, which holds the legacy
// statuses that check runs do not include. A commit with none is green.
func (g GitHub) statusGreen(ctx context.Context, repo, sha string) (bool, error) {
	combined, err := g.combinedStatus(ctx, repo, sha)
	if err != nil {
		return false, err
	}
	return combined.Total == 0 || combined.State == "success", nil
}

// checkRun is one check run of a commit.
type checkRun struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
}

// checkRuns reads the commit's check runs. More runs than one page holds is an
// error rather than a guess.
func (g GitHub) checkRuns(ctx context.Context, repo, sha string) ([]checkRun, error) {
	endpoint := fmt.Sprintf("%s/repos/%s/commits/%s/check-runs?per_page=%d", g.endpoint(), repo, url.PathEscape(sha), checkRunsPerPage)
	res, err := g.do(ctx, http.MethodGet, endpoint, nil, fmt.Sprintf("read the check runs of %s@%s", repo, sha))
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()
	var body struct {
		Total int        `json:"total_count"`
		Runs  []checkRun `json:"check_runs"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, maxPullsResponseBytes)).Decode(&body); err != nil {
		return nil, fmt.Errorf("decoding the check runs of %s@%s: %w", repo, sha, err)
	}
	if body.Total > len(body.Runs) {
		return nil, fmt.Errorf("%d check runs on %s@%s exceed the %d one read holds", body.Total, repo, sha, checkRunsPerPage)
	}
	return body.Runs, nil
}

// commitStatus is the combined state of a commit's legacy statuses and the
// latest status of each context.
type commitStatus struct {
	State    string `json:"state"`
	Total    int    `json:"total_count"`
	Statuses []struct {
		Context string `json:"context"`
		State   string `json:"state"`
	} `json:"statuses"`
}

// combinedStatus reads the commit's combined status.
func (g GitHub) combinedStatus(ctx context.Context, repo, sha string) (commitStatus, error) {
	endpoint := fmt.Sprintf("%s/repos/%s/commits/%s/status?per_page=%d", g.endpoint(), repo, url.PathEscape(sha), checkRunsPerPage)
	res, err := g.do(ctx, http.MethodGet, endpoint, nil, fmt.Sprintf("read the status of %s@%s", repo, sha))
	if err != nil {
		return commitStatus{}, err
	}
	defer func() { _ = res.Body.Close() }()
	var body commitStatus
	if err := json.NewDecoder(io.LimitReader(res.Body, maxPullsResponseBytes)).Decode(&body); err != nil {
		return commitStatus{}, fmt.Errorf("decoding the status of %s@%s: %w", repo, sha, err)
	}
	return body, nil
}

// ErrNoRequiredChecks reports branch rules that were read and require no status
// check, which a caller asking what is missing reads as every check missing.
var ErrNoRequiredChecks = errors.New("requires no status checks")

// RequiredChecks lists the status check contexts the branch rules of repo
// require on branch; a branch that requires none is ErrNoRequiredChecks.
func (g GitHub) RequiredChecks(ctx context.Context, repo, branch string) ([]string, error) {
	endpoint := fmt.Sprintf("%s/repos/%s/rules/branches/%s", g.endpoint(), repo, url.PathEscape(branch))
	res, err := g.do(ctx, http.MethodGet, endpoint, nil, fmt.Sprintf("read the rules of %s@%s", repo, branch))
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()
	var rules []struct {
		Type       string `json:"type"`
		Parameters struct {
			Checks []struct {
				Context string `json:"context"`
			} `json:"required_status_checks"`
		} `json:"parameters"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, maxPullsResponseBytes)).Decode(&rules); err != nil {
		return nil, fmt.Errorf("decoding the rules of %s@%s: %w", repo, branch, err)
	}
	var contexts []string
	for _, rule := range rules {
		if rule.Type != "required_status_checks" {
			continue
		}
		for _, c := range rule.Parameters.Checks {
			if c.Context != "" && !slices.Contains(contexts, c.Context) {
				contexts = append(contexts, c.Context)
			}
		}
	}
	if len(contexts) == 0 {
		return nil, fmt.Errorf("%s@%s: %w", repo, branch, ErrNoRequiredChecks)
	}
	return contexts, nil
}

// ChecksOutcome is where the required checks of commit sha stand: CheckPending
// until every required context has finished, then CheckFailing if any finished
// outside greenConclusions, else CheckGreen. A context takes its newest check
// run; one with no run takes its legacy status, and one with neither is pending.
// A run GitHub refused to start for want of Actions minutes says nothing about
// the commit, so it is pending unless another required context failed.
// An empty required list is an error rather than green.
func (g GitHub) ChecksOutcome(ctx context.Context, repo, sha string, required []string) (string, error) {
	if len(required) == 0 {
		return "", fmt.Errorf("no required checks named for %s@%s", repo, sha)
	}
	runs, err := g.checkRuns(ctx, repo, sha)
	if err != nil {
		return "", err
	}
	states, ids := newestRunStates(runs)
	var unrun []string
	for _, name := range required {
		if _, ok := states[name]; !ok {
			unrun = append(unrun, name)
		}
	}
	if len(unrun) > 0 {
		combined, err := g.combinedStatus(ctx, repo, sha)
		if err != nil {
			return "", err
		}
		if combined.Total > len(combined.Statuses) {
			return "", fmt.Errorf("%d statuses on %s@%s exceed the %d one read holds", combined.Total, repo, sha, checkRunsPerPage)
		}
		for _, s := range combined.Statuses {
			if _, hasRun := states[s.Context]; !hasRun {
				states[s.Context] = rollupChecks(strings.ToUpper(s.State))
			}
		}
	}
	var failing []string
	for _, name := range required {
		state, ok := states[name]
		if !ok || state == CheckPending {
			return CheckPending, nil
		}
		if state == CheckFailing {
			failing = append(failing, name)
		}
	}
	for _, name := range failing {
		id, hasRun := ids[name]
		if !hasRun {
			return CheckFailing, nil
		}
		refused, err := g.refusedForMinutes(ctx, repo, id)
		if err != nil {
			return "", err
		}
		if !refused {
			return CheckFailing, nil
		}
	}
	if len(failing) > 0 {
		return CheckPending, nil
	}
	return CheckGreen, nil
}

// newestRunStates is the state and the id of each name's newest check run.
func newestRunStates(runs []checkRun) (map[string]string, map[string]int64) {
	newest := make(map[string]int64, len(runs))
	states := make(map[string]string, len(runs))
	for _, run := range runs {
		if id, seen := newest[run.Name]; seen && id > run.ID {
			continue
		}
		newest[run.Name] = run.ID
		switch {
		case run.Status != "completed":
			states[run.Name] = CheckPending
		case slices.Contains(greenConclusions, run.Conclusion):
			states[run.Name] = CheckGreen
		default:
			states[run.Name] = CheckFailing
		}
	}
	return states, newest
}

// Merge squash-merges pull request number of repo if its head is still at sha,
// and returns the commit the merge made. A merge GitHub will not make comes back
// as a *APIError.
func (g GitHub) Merge(ctx context.Context, repo string, number int, sha string) (string, error) {
	body, err := json.Marshal(map[string]string{"merge_method": "squash", "sha": sha})
	if err != nil {
		return "", fmt.Errorf("encoding the merge request: %w", err)
	}
	endpoint := fmt.Sprintf("%s/repos/%s/pulls/%d/merge", g.endpoint(), repo, number)
	res, err := g.do(ctx, http.MethodPut, endpoint, bytes.NewReader(body), fmt.Sprintf("merge pull request %s#%d", repo, number))
	if err != nil {
		return "", err
	}
	defer func() { _ = res.Body.Close() }()
	var merged struct {
		SHA string `json:"sha"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, maxRepoResponseBytes)).Decode(&merged); err != nil {
		return "", fmt.Errorf("decoding the merge of %s#%d: %w", repo, number, err)
	}
	return merged.SHA, nil
}

// UpdateBranch asks GitHub to bring pull request number's branch up to date with
// its base, and refuses when the head is no longer expectedHeadSHA. An update
// GitHub will not make comes back as a *APIError.
func (g GitHub) UpdateBranch(ctx context.Context, repo string, number int, expectedHeadSHA string) error {
	body, _ := json.Marshal(map[string]string{"expected_head_sha": expectedHeadSHA})
	endpoint := fmt.Sprintf("%s/repos/%s/pulls/%d/update-branch", g.endpoint(), repo, number)
	res, err := g.do(ctx, http.MethodPut, endpoint, bytes.NewReader(body), fmt.Sprintf("update the branch of %s#%d", repo, number))
	if res != nil {
		_ = res.Body.Close()
	}
	return err
}

// PullRef names one pull request of a repository.
type PullRef struct {
	Repo   string
	Number int
}

// Check states of a pull request's head commit.
const (
	CheckGreen   = "green"
	CheckFailing = "failing"
	CheckPending = "pending"
)

// States of a pull request, in GitHub's GraphQL PullRequestState words.
const (
	PullStateClosed = "CLOSED"
	PullStateMerged = "MERGED"
	PullStateOpen   = "OPEN"
)

// mergeStateBehind is GitHub's mergeStateStatus for a pull request whose base
// moved on since its head.
const mergeStateBehind = "BEHIND"

// MergeStateConflicting is GitHub's mergeStateStatus for a pull request that
// conflicts with its base, which GitHub never merges.
const MergeStateConflicting = "DIRTY"

// PullSummary is what a list of pull requests shows of one: its title, whether
// it is open and a draft, the commit its head is at, how that commit's checks
// stand, and whether the pull request is behind its base or conflicts with it.
type PullSummary struct {
	Title   string
	Draft   bool
	HeadSHA string
	// State is one of PullStateOpen, PullStateClosed and PullStateMerged.
	State string
	// Checks is one of CheckGreen, CheckFailing and CheckPending; a head with
	// no check yet is pending.
	Checks string
	// ChecksSummary names the checks in that state, like "go and web".
	ChecksSummary string
	// MergeState is GitHub's mergeStateStatus: "BEHIND" when the base moved on,
	// MergeStateConflicting when the branch conflicts with it.
	MergeState string
	// AutoMergeRequested is whether GitHub shows an auto-merge request standing,
	// false when it does not say.
	AutoMergeRequested bool
	// MergeCheckFailed is whether a check of MergeChecks, or ownerPathsCheck, failed on
	// the head commit, which Checks does not say: a review's failing status merges all
	// the same.
	MergeCheckFailed bool
	// ReviewRunning is whether a job of the pr-review workflow is unfinished on the
	// head commit. Its last job requests the merge.
	ReviewRunning bool
}

// reviewJobs are the pr-review workflow's jobs, as their checks are named.
var reviewJobs = []string{"context", "review", "post"}

const (
	// summaryContexts is how many checks of a head commit one read lists.
	summaryContexts = 50
	// summaryNames is how many check names a summary spells out.
	summaryNames = 4
	// MaxSummaryRefs bounds one batched read.
	MaxSummaryRefs = 100
)

// pullSummaryFields is read from every pull request of a batched read.
var pullSummaryFields = fmt.Sprintf(`title state isDraft headRefOid mergeStateStatus autoMergeRequest { enabledAt }
commits(last: 1) { nodes { commit { statusCheckRollup { state contexts(first: %d) { nodes {
__typename
... on CheckRun { name status conclusion }
... on StatusContext { context state }
} } } } } }`, summaryContexts)

// PullSummaries reads title, state, draft, head, merge state, auto-merge request
// and check state of every pull request in refs with ONE GraphQL request. A pull request GitHub does
// not return is absent from the result. It is a read for display and for the
// branch update: a merge reads the pull request again.
func (g GitHub) PullSummaries(ctx context.Context, refs []PullRef) (map[PullRef]PullSummary, error) {
	if len(refs) == 0 {
		return nil, nil
	}
	if len(refs) > MaxSummaryRefs {
		return nil, fmt.Errorf("%d pull requests exceed the %d one read holds", len(refs), MaxSummaryRefs)
	}
	var decl, selection strings.Builder
	vars := make(map[string]any, 3*len(refs))
	for i, ref := range refs {
		owner, name, ok := strings.Cut(ref.Repo, "/")
		if !ok {
			return nil, fmt.Errorf("%q is not an owner/name repository", ref.Repo)
		}
		fmt.Fprintf(&decl, "$o%[1]d: String!, $n%[1]d: String!, $p%[1]d: Int!, ", i)
		fmt.Fprintf(&selection, "r%[1]d: repository(owner: $o%[1]d, name: $n%[1]d) { pullRequest(number: $p%[1]d) { %[2]s } }\n", i, pullSummaryFields)
		vars[fmt.Sprintf("o%d", i)], vars[fmt.Sprintf("n%d", i)], vars[fmt.Sprintf("p%d", i)] = owner, name, ref.Number
	}
	payload, err := json.Marshal(map[string]any{"query": fmt.Sprintf("query(%s) {\n%s}", strings.TrimSuffix(decl.String(), ", "), selection.String()), "variables": vars})
	if err != nil {
		return nil, fmt.Errorf("encoding the pull request read: %w", err)
	}
	res, err := g.do(ctx, http.MethodPost, g.endpoint()+"/graphql", bytes.NewReader(payload), "read the pull requests")
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()
	var body struct {
		Data map[string]*struct {
			PullRequest *struct {
				Title            string    `json:"title"`
				State            string    `json:"state"`
				IsDraft          bool      `json:"isDraft"`
				HeadRefOid       string    `json:"headRefOid"`
				MergeStateStatus string    `json:"mergeStateStatus"`
				AutoMergeRequest *struct{} `json:"autoMergeRequest"`
				Commits          struct {
					Nodes []struct {
						Commit struct {
							Rollup *struct {
								State    string `json:"state"`
								Contexts struct {
									Nodes []summaryContext `json:"nodes"`
								} `json:"contexts"`
							} `json:"statusCheckRollup"`
						} `json:"commit"`
					} `json:"nodes"`
				} `json:"commits"`
			} `json:"pullRequest"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, maxPullsResponseBytes)).Decode(&body); err != nil {
		return nil, fmt.Errorf("decoding the pull requests: %w", err)
	}
	if len(body.Data) == 0 && len(body.Errors) > 0 {
		return nil, fmt.Errorf("GitHub refused to read the pull requests: %s", body.Errors[0].Message)
	}
	out := make(map[PullRef]PullSummary, len(refs))
	for i, ref := range refs {
		repo := body.Data[fmt.Sprintf("r%d", i)]
		if repo == nil || repo.PullRequest == nil {
			continue
		}
		pr := repo.PullRequest
		sum := PullSummary{Title: pr.Title, State: pr.State, Draft: pr.IsDraft, HeadSHA: pr.HeadRefOid, MergeState: pr.MergeStateStatus,
			AutoMergeRequested: pr.AutoMergeRequest != nil, Checks: CheckPending, ChecksSummary: "no checks yet"}
		if len(pr.Commits.Nodes) > 0 && pr.Commits.Nodes[0].Commit.Rollup != nil {
			rollup := pr.Commits.Nodes[0].Commit.Rollup
			sum.Checks = rollupChecks(rollup.State)
			sum.ChecksSummary = namesInState(rollup.Contexts.Nodes, sum.Checks)
			sum.MergeCheckFailed = slices.ContainsFunc(rollup.Contexts.Nodes, func(c summaryContext) bool {
				return c.state() == CheckFailing && (slices.Contains(MergeChecks(), c.name()) || isOwnerPathsCheck(c.name()))
			})
			sum.ReviewRunning = slices.ContainsFunc(rollup.Contexts.Nodes, func(c summaryContext) bool {
				return c.Status != "COMPLETED" && slices.Contains(reviewJobs, c.Name)
			})
		}
		out[ref] = sum
	}
	return out, nil
}

// summaryContext is one check run or commit status of a head commit.
type summaryContext struct {
	Type       string `json:"__typename"`
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	Context    string `json:"context"`
	State      string `json:"state"`
}

// state is the context's own state, in the CheckGreen, CheckFailing and
// CheckPending words.
func (c summaryContext) state() string {
	if c.Type == "StatusContext" {
		return rollupChecks(c.State)
	}
	if c.Status != "COMPLETED" {
		return CheckPending
	}
	if slices.Contains(greenConclusions, strings.ToLower(c.Conclusion)) {
		return CheckGreen
	}
	return CheckFailing
}

func (c summaryContext) name() string {
	if c.Type == "StatusContext" {
		return c.Context
	}
	return c.Name
}

// rollupChecks maps GitHub's StatusState onto the three check states; a state
// it does not know is not green.
func rollupChecks(state string) string {
	switch state {
	case "SUCCESS":
		return CheckGreen
	case "PENDING", "EXPECTED":
		return CheckPending
	}
	return CheckFailing
}

// namesInState spells out the checks in state, like "go and web".
func namesInState(contexts []summaryContext, state string) string {
	var names []string
	for _, c := range contexts {
		if n := c.name(); c.state() == state && n != "" && !slices.Contains(names, n) {
			names = append(names, n)
		}
	}
	more := 0
	if len(names) > summaryNames {
		more = len(names) - summaryNames
		names = names[:summaryNames]
	}
	switch {
	case len(names) == 0:
		return ""
	case more > 0:
		return fmt.Sprintf("%s and %d more", strings.Join(names, ", "), more)
	case len(names) == 1:
		return names[0]
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}

// closedPR is one entry of a pull request listing or read, as the rewrite rate
// needs it.
type closedPR struct {
	Number   int        `json:"number"`
	Title    string     `json:"title"`
	Body     string     `json:"body"`
	URL      string     `json:"html_url"`
	MergedAt *time.Time `json:"merged_at"`
	// MergedBy is present on a single pull request's reply; a listing may omit
	// it, and the caller reads the PR again for it.
	MergedBy *struct {
		Login string `json:"login"`
	} `json:"merged_by"`
	// User is the account that opened the PR.
	User *struct {
		Login string `json:"login"`
	} `json:"user"`
	Draft  bool `json:"draft"`
	Labels []struct {
		Name string `json:"name"`
	} `json:"labels"`
	Head struct {
		Ref string `json:"ref"`
		SHA string `json:"sha"`
		// Repo is null when the head's repository was deleted.
		Repo *struct {
			FullName string `json:"full_name"`
		} `json:"repo"`
	} `json:"head"`
	CreatedAt   *time.Time `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
	NodeID      string     `json:"node_id"`
	MergeCommit string     `json:"merge_commit_sha"`
}

// decodeClosedPRs reads a pull request reply — a listing, or one pull request
// answered on its own — into the fields the rewrite rate is measured from. A
// reply that is neither is an error rather than a zero-valued pull request, so a
// shape GitHub changed is seen rather than measured over.
func decodeClosedPRs(body io.Reader, repo string) ([]ClosedPR, error) {
	raw, err := io.ReadAll(io.LimitReader(body, maxPullsResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("reading the pull requests of %s: %w", repo, err)
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, nil
	}
	var pulls []closedPR
	switch trimmed[0] {
	case '[':
		if err := json.Unmarshal(trimmed, &pulls); err != nil {
			return nil, fmt.Errorf("decoding the pull requests of %s: %w", repo, err)
		}
	case '{':
		var one closedPR
		if err := json.Unmarshal(trimmed, &one); err != nil {
			return nil, fmt.Errorf("decoding the pull request of %s: %w", repo, err)
		}
		pulls = []closedPR{one}
	default:
		return nil, fmt.Errorf("decoding the pull requests of %s: the reply is neither a listing nor a pull request", repo)
	}
	out := make([]ClosedPR, 0, len(pulls))
	for _, p := range pulls {
		pr := ClosedPR{Number: p.Number, Title: p.Title, Body: p.Body, Head: p.Head.Ref, HeadSHA: p.Head.SHA, URL: p.URL, NodeID: p.NodeID, UpdatedAt: p.UpdatedAt}
		if p.CreatedAt != nil {
			pr.CreatedAt = *p.CreatedAt
		}
		if p.Head.Repo != nil {
			pr.HeadRepo = p.Head.Repo.FullName
		}
		if p.MergedAt != nil {
			pr.MergedAt = *p.MergedAt
			// GitHub fills merge_commit_sha before a merge with a test merge it
			// discards, so it names main's commit only once the PR merged.
			pr.MergeCommit = p.MergeCommit
		}
		if p.MergedBy != nil {
			pr.MergedBy = p.MergedBy.Login
		}
		if p.User != nil {
			pr.Author = p.User.Login
		}
		pr.Draft = p.Draft
		for _, label := range p.Labels {
			pr.Labels = append(pr.Labels, label.Name)
		}
		out = append(out, pr)
	}
	return out, nil
}

// PullCommit is one entry of a pull request's commit listing: the commit, who
// GitHub resolves its author to, and the free text git recorded.
type PullCommit struct {
	SHA string
	// Login is the account GitHub resolved the author to, empty when it resolved none.
	Login string
	// Committer is the account GitHub resolved the committer to, empty when it resolved none.
	Committer string
	Name      string
	Email     string
	Message   string
	// Merge is set for a commit with more than one parent.
	Merge bool
	// Verified is set when GitHub verified the commit's signature.
	Verified bool
}

// PullCommits lists the commits of pull request number in oldest-first order,
// failing rather than returning a listing that reaches GitHub's ceiling, which
// may have dropped the newest.
func (g GitHub) PullCommits(ctx context.Context, repo string, number int) ([]PullCommit, error) {
	commits, _, err := g.listPullCommits(ctx, repo, number)
	if err != nil {
		return nil, err
	}
	if len(commits) >= pullCommitsCeiling {
		return nil, fmt.Errorf("%s#%d lists %d commits, GitHub's ceiling, so the newest may be missing", repo, number, len(commits))
	}
	return commits, nil
}

// listPullCommits reads the commit listing of a pull request, and whether the
// page cap cut it off.
func (g GitHub) listPullCommits(ctx context.Context, repo string, number int) ([]PullCommit, bool, error) {
	endpoint := fmt.Sprintf("%s/repos/%s/pulls/%d/commits?per_page=%d",
		g.endpoint(), repo, number, closedPRsPerPage)
	var out []PullCommit
	capped, err := g.paged(ctx, endpoint, fmt.Sprintf("list the commits of %s#%d", repo, number), func(body io.Reader) error {
		var commits []struct {
			SHA     string `json:"sha"`
			Parents []struct {
				SHA string `json:"sha"`
			} `json:"parents"`
			Author *struct {
				Login string `json:"login"`
			} `json:"author"`
			Committer *struct {
				Login string `json:"login"`
			} `json:"committer"`
			Commit struct {
				Message string `json:"message"`
				Author  struct {
					Name  string `json:"name"`
					Email string `json:"email"`
				} `json:"author"`
				Verification struct {
					Verified bool `json:"verified"`
				} `json:"verification"`
			} `json:"commit"`
		}
		if err := json.NewDecoder(io.LimitReader(body, maxPullsResponseBytes)).Decode(&commits); err != nil {
			return fmt.Errorf("decoding the commits of %s#%d: %w", repo, number, err)
		}
		for _, c := range commits {
			commit := PullCommit{SHA: c.SHA, Name: c.Commit.Author.Name, Email: c.Commit.Author.Email, Message: c.Commit.Message, Merge: len(c.Parents) > 1,
				Verified: c.Commit.Verification.Verified}
			if c.Author != nil {
				commit.Login = c.Author.Login
			}
			if c.Committer != nil {
				commit.Committer = c.Committer.Login
			}
			out = append(out, commit)
		}
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return out, capped, nil
}

// PullFiles lists every path pull request number changes, a rename under both its
// names, failing rather than returning a listing that may have been cut off.
func (g GitHub) PullFiles(ctx context.Context, repo string, number int) ([]string, error) {
	endpoint := fmt.Sprintf("%s/repos/%s/pulls/%d/files?per_page=%d", g.endpoint(), repo, number, closedPRsPerPage)
	var paths []string
	capped, err := g.paged(ctx, endpoint, fmt.Sprintf("list the files of %s#%d", repo, number), func(body io.Reader) error {
		var page []struct {
			Filename string `json:"filename"`
			Previous string `json:"previous_filename"`
		}
		if err := json.NewDecoder(io.LimitReader(body, maxPullsResponseBytes)).Decode(&page); err != nil {
			return fmt.Errorf("decoding the files of %s#%d: %w", repo, number, err)
		}
		for _, f := range page {
			paths = append(paths, f.Filename)
			if f.Previous != "" {
				paths = append(paths, f.Previous)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if capped {
		return nil, fmt.Errorf("%s#%d changes more files than a listing of %d pages holds", repo, number, maxListPages)
	}
	return paths, nil
}

// Commits returns the commits of pull request number, each with who GitHub
// resolves its author to and how many lines it changed. The listing carries no
// line counts, so each commit is read once. A listing cut at the page cap ends in
// an unmeasured commit, so a window holding it measures nothing for the
// rewrite rate.
//
// A merge commit is left out: GitHub counts its lines against the first parent,
// so a merge of main into the branch reports every line main brought in.
func (g GitHub) Commits(ctx context.Context, repo string, number int) ([]Commit, error) {
	listed, capped, err := g.listPullCommits(ctx, repo, number)
	if err != nil {
		return nil, err
	}
	out := make([]Commit, 0, len(listed)+1)
	for _, c := range listed {
		if c.Merge {
			continue
		}
		added, removed, measured, err := g.commitLines(ctx, repo, c.SHA)
		if err != nil {
			return nil, err
		}
		out = append(out, Commit{
			Name:       c.Name,
			Email:      c.Email,
			Login:      c.Login,
			Message:    c.Message,
			Unmeasured: !measured,
			Additions:  added,
			Deletions:  removed,
		})
	}
	if capped {
		out = append(out, Commit{Unmeasured: true})
	}
	return out, nil
}

// commitLines reads one commit's own line counts. GitHub answers null for a
// commit of more than 300 files, which is reported as unmeasured rather than as
// no lines, so the PR measures nothing rather than a rate from a number it does
// not have.
func (g GitHub) commitLines(ctx context.Context, repo, sha string) (added, removed int64, measured bool, err error) {
	endpoint := fmt.Sprintf("%s/repos/%s/commits/%s", g.endpoint(), repo, url.PathEscape(sha))
	res, err := g.do(ctx, http.MethodGet, endpoint, nil, fmt.Sprintf("read commit %s of %s", sha, repo))
	if err != nil {
		return 0, 0, false, err
	}
	defer func() { _ = res.Body.Close() }()
	var body struct {
		Stats *struct {
			Additions int64 `json:"additions"`
			Deletions int64 `json:"deletions"`
		} `json:"stats"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, maxPullsResponseBytes)).Decode(&body); err != nil {
		return 0, 0, false, fmt.Errorf("decoding commit %s of %s: %w", sha, repo, err)
	}
	if body.Stats == nil {
		return 0, 0, false, nil
	}
	return body.Stats.Additions, body.Stats.Deletions, true, nil
}

// do sends an authenticated GitHub API request and returns its response on
// any 2xx — the caller closes its body. reqBody may be nil for a GET. action
// names what the call was trying to do, for both the request-build error and
// a refusal's message.
func (g GitHub) do(ctx context.Context, method, endpoint string, reqBody io.Reader, action string) (*http.Response, error) {
	return g.doWithToken(ctx, g.Token, method, endpoint, reqBody, action)
}

// doWithToken sends a GitHub API request authenticated with token and returns
// its response on any 2xx — the caller closes its body. It is what do uses,
// and what the App's JWT uses before an installation token exists.
func (g GitHub) doWithToken(ctx context.Context, token, method, endpoint string, reqBody io.Reader, action string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, endpoint, reqBody)
	if err != nil {
		return nil, fmt.Errorf("building the request to %s: %w", action, err)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", "Bearer "+token)
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("X-GitHub-Api-Version", GitHubAPIVersion)
	client := g.Client
	if client == nil {
		client = http.DefaultClient
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", action, err)
	}
	if res.StatusCode >= 200 && res.StatusCode < 300 {
		return res, nil
	}
	defer func() { _ = res.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, maxErrorBytes))
	return nil, &APIError{Status: res.StatusCode, Reason: refusalReason(raw), message: fmt.Sprintf("GitHub refused to %s: %s: %s", action, res.Status, snippet(raw))}
}

// refusalReason is the message of GitHub's JSON error body, or the body itself
// when it holds none.
func refusalReason(raw []byte) string {
	var body struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(raw, &body) == nil && body.Message != "" {
		return body.Message
	}
	return snippet(raw)
}

// APIError is a GitHub refusal, carrying the HTTP status so a caller can
// classify it without reading the message.
type APIError struct {
	Status int
	// Reason is the message GitHub gave, or its body where it gave none.
	Reason  string
	message string
}

func (e *APIError) Error() string { return e.message }

func (g GitHub) endpoint() string {
	if g.Endpoint == "" {
		return githubEndpoint
	}
	return g.Endpoint
}

// snippet renders a reply's body for a log line, on one line and truncated.
func snippet(raw []byte) string {
	s := strings.TrimSpace(string(raw))
	if len(s) > maxErrorBytes {
		s = s[:maxErrorBytes] + "…"
	}
	return strings.ReplaceAll(strings.ReplaceAll(s, "\n", " "), "\r", "")
}
