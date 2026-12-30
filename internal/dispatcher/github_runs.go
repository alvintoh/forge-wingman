package dispatcher

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// minutesRefusalAnnotation is GitHub's check-run annotation on a job it did not
// start because the account's Actions minutes were used up.
const minutesRefusalAnnotation = "the job was not started because recent account payments have failed or your spending limit needs to be increased"

// RunInfo is what a workflow run and its jobs say at one read.
type RunInfo struct {
	Repo           string
	Status         string
	Conclusion     string
	Started        bool
	MinutesRefused bool
	ModelSucceeded bool
	CheckSkipped   bool
}

// RunArtifact is one artifact a workflow run holds.
type RunArtifact struct {
	Name      string
	Expired   bool
	ExpiresAt time.Time
}

// workflowRunRef is a workflow run's repository and numeric id, read from its
// HTML address.
type workflowRunRef struct {
	Repo string
	ID   int64
}

// parseWorkflowRunURL reads owner/name and the numeric run id from an Actions
// run's https address, refusing one for another repository or another shape.
func parseWorkflowRunURL(raw, repo string) (workflowRunRef, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host != "github.com" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return workflowRunRef{}, fmt.Errorf("%q is not a GitHub Actions run address", raw)
	}
	parts := strings.Split(strings.TrimPrefix(u.Path, "/"), "/")
	if len(parts) != 5 || parts[0] == "" || parts[1] == "" || parts[2] != "actions" || parts[3] != "runs" || !allDigits(parts[4]) {
		return workflowRunRef{}, fmt.Errorf("%q is not a GitHub Actions run address", raw)
	}
	gotRepo := parts[0] + "/" + parts[1]
	if repo != "" && !strings.EqualFold(gotRepo, repo) {
		return workflowRunRef{}, fmt.Errorf("%q is not a run of %s", raw, repo)
	}
	id, err := strconv.ParseInt(parts[4], 10, 64)
	if err != nil || id <= 0 {
		return workflowRunRef{}, fmt.Errorf("%q names no run id", raw)
	}
	return workflowRunRef{Repo: gotRepo, ID: id}, nil
}

func allDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// InspectRun reads a workflow run and its latest attempt's jobs: whether it
// has started, whether it completed, whether a refused job carries GitHub's
// minutes annotation, whether the model job succeeded, and whether the check
// job was skipped. A read GitHub refuses or that does not decode is an error,
// so the caller leaves the run alone rather than guessing at its ending.
func (g GitHub) InspectRun(ctx context.Context, repo, runURL string) (RunInfo, error) {
	ref, err := parseWorkflowRunURL(runURL, repo)
	if err != nil {
		return RunInfo{}, err
	}
	endpoint := fmt.Sprintf("%s/repos/%s/actions/runs/%d", g.endpoint(), ref.Repo, ref.ID)
	res, err := g.do(ctx, http.MethodGet, endpoint, nil, fmt.Sprintf("read workflow run %d of %s", ref.ID, ref.Repo))
	if err != nil {
		return RunInfo{}, err
	}
	defer func() { _ = res.Body.Close() }()
	var run struct {
		Status     string `json:"status"`
		Conclusion string `json:"conclusion"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, maxPullsResponseBytes)).Decode(&run); err != nil {
		return RunInfo{}, fmt.Errorf("decoding workflow run %d of %s: %w", ref.ID, ref.Repo, err)
	}
	info := RunInfo{Repo: ref.Repo, Status: run.Status, Conclusion: run.Conclusion}
	if run.Status != "completed" {
		info.Started = run.Status == "in_progress"
		return info, nil
	}
	jobs, err := g.workflowJobs(ctx, ref)
	if err != nil {
		return RunInfo{}, err
	}
	type refusedJob struct {
		id  int64
		url string
	}
	var candidates []refusedJob
	for _, job := range jobs {
		name := strings.ToLower(strings.TrimSpace(job.Name))
		isTicket := name == "ticket" || strings.HasPrefix(name, "ticket ")
		if !isTicket && (len(job.Steps) > 0 || job.Status == "in_progress") {
			info.Started = true
		}
		if strings.HasPrefix(name, "model ") && job.Conclusion == "success" {
			info.ModelSucceeded = true
			info.Started = true
		}
		if strings.HasPrefix(name, "check ") && job.Conclusion == "skipped" {
			info.CheckSkipped = true
		}
		if job.Conclusion == "failure" && len(job.Steps) == 0 {
			candidates = append(candidates, refusedJob{id: job.ID, url: job.CheckRunURL})
		}
	}
	for _, job := range candidates {
		messages, err := g.checkRunAnnotations(ctx, ref.Repo, job.url, job.id)
		if err != nil {
			return RunInfo{}, err
		}
		for _, message := range messages {
			if strings.Contains(strings.ToLower(message), minutesRefusalAnnotation) {
				info.MinutesRefused = true
				return info, nil
			}
		}
	}
	return info, nil
}

type workflowJob struct {
	ID          int64             `json:"id"`
	Name        string            `json:"name"`
	Status      string            `json:"status"`
	Conclusion  string            `json:"conclusion"`
	CheckRunURL string            `json:"check_run_url"`
	Steps       []json.RawMessage `json:"steps"`
}

// workflowJobs reads the latest attempt's jobs of ref. More jobs than one page
// holds is an error rather than a guess.
func (g GitHub) workflowJobs(ctx context.Context, ref workflowRunRef) ([]workflowJob, error) {
	endpoint := fmt.Sprintf("%s/repos/%s/actions/runs/%d/jobs?filter=latest&per_page=%d",
		g.endpoint(), ref.Repo, ref.ID, checkRunsPerPage)
	res, err := g.do(ctx, http.MethodGet, endpoint, nil, fmt.Sprintf("list the jobs of workflow run %d of %s", ref.ID, ref.Repo))
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()
	var body struct {
		Total int           `json:"total_count"`
		Jobs  []workflowJob `json:"jobs"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, maxPullsResponseBytes)).Decode(&body); err != nil {
		return nil, fmt.Errorf("decoding the jobs of workflow run %d of %s: %w", ref.ID, ref.Repo, err)
	}
	if body.Total > len(body.Jobs) {
		return nil, fmt.Errorf("%d jobs on workflow run %d of %s exceed the %d one read holds", body.Total, ref.ID, ref.Repo, checkRunsPerPage)
	}
	return body.Jobs, nil
}

// checkRunAnnotations reads one job's check-run annotations.
func (g GitHub) checkRunAnnotations(ctx context.Context, repo, checkRunURL string, jobID int64) ([]string, error) {
	id := checkRunIDFromURL(checkRunURL)
	if id == 0 {
		id = jobID
	}
	if id <= 0 {
		return nil, fmt.Errorf("job of %s names no check run to read annotations from", repo)
	}
	endpoint := fmt.Sprintf("%s/repos/%s/check-runs/%d/annotations?per_page=%d", g.endpoint(), repo, id, checkRunsPerPage)
	res, err := g.do(ctx, http.MethodGet, endpoint, nil, fmt.Sprintf("read the annotations of check run %d in %s", id, repo))
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()
	var annotations []struct {
		Message string `json:"message"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, maxPullsResponseBytes)).Decode(&annotations); err != nil {
		return nil, fmt.Errorf("decoding the annotations of check run %d in %s: %w", id, repo, err)
	}
	messages := make([]string, 0, len(annotations))
	for _, a := range annotations {
		messages = append(messages, a.Message)
	}
	return messages, nil
}

// checkRunIDFromURL reads the numeric id at the end of a check run's API url.
func checkRunIDFromURL(raw string) int64 {
	if raw == "" {
		return 0
	}
	u, err := url.Parse(raw)
	if err != nil {
		return 0
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) == 0 || !allDigits(parts[len(parts)-1]) {
		return 0
	}
	id, err := strconv.ParseInt(parts[len(parts)-1], 10, 64)
	if err != nil {
		return 0
	}
	return id
}

// RunArtifacts lists a workflow run's artifacts. More than one page holds is an
// error rather than an incomplete availability check.
func (g GitHub) RunArtifacts(ctx context.Context, repo, runURL string) ([]RunArtifact, error) {
	ref, err := parseWorkflowRunURL(runURL, repo)
	if err != nil {
		return nil, err
	}
	endpoint := fmt.Sprintf("%s/repos/%s/actions/runs/%d/artifacts?per_page=%d",
		g.endpoint(), ref.Repo, ref.ID, checkRunsPerPage)
	res, err := g.do(ctx, http.MethodGet, endpoint, nil, fmt.Sprintf("list the artifacts of workflow run %d of %s", ref.ID, ref.Repo))
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()
	var body struct {
		Total     int `json:"total_count"`
		Artifacts []struct {
			Name      string    `json:"name"`
			Expired   bool      `json:"expired"`
			ExpiresAt time.Time `json:"expires_at"`
		} `json:"artifacts"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, maxPullsResponseBytes)).Decode(&body); err != nil {
		return nil, fmt.Errorf("decoding the artifacts of workflow run %d of %s: %w", ref.ID, ref.Repo, err)
	}
	if body.Total > len(body.Artifacts) {
		return nil, fmt.Errorf("%d artifacts on workflow run %d of %s exceed the %d one read holds", body.Total, ref.ID, ref.Repo, checkRunsPerPage)
	}
	out := make([]RunArtifact, 0, len(body.Artifacts))
	for _, a := range body.Artifacts {
		out = append(out, RunArtifact{Name: a.Name, Expired: a.Expired, ExpiresAt: a.ExpiresAt})
	}
	return out, nil
}

// RerunFailedJobs asks GitHub to re-run a workflow run's failed jobs, keeping
// the jobs that succeeded and the outputs and artifacts they produced.
func (g GitHub) RerunFailedJobs(ctx context.Context, repo, runURL string) error {
	ref, err := parseWorkflowRunURL(runURL, repo)
	if err != nil {
		return err
	}
	endpoint := fmt.Sprintf("%s/repos/%s/actions/runs/%d/rerun-failed-jobs", g.endpoint(), ref.Repo, ref.ID)
	res, err := g.do(ctx, http.MethodPost, endpoint, nil, fmt.Sprintf("re-run failed jobs of workflow run %d in %s", ref.ID, ref.Repo))
	if err != nil {
		return err
	}
	_ = res.Body.Close()
	return nil
}
