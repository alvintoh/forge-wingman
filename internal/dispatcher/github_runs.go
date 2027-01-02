package dispatcher

import (
	"context"
	"encoding/json"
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

// minutesRefusalAnnotation is GitHub's check-run annotation, lower-cased, on a job
// it did not start because the account's Actions minutes were used up or a
// payment failed. GitHub writes the same text for both.
const minutesRefusalAnnotation = "the job was not started because recent account payments have failed or your spending limit needs to be increased"

// RunInfo is what a workflow run and its latest attempt's jobs say at one read.
type RunInfo struct {
	Status     string
	Conclusion string
	// LastJobStart is when the newest job after the ticket job began to run, zero
	// when none has. A rerun keeps the start times of the jobs it did not repeat.
	LastJobStart time.Time
	// MinutesRefused is set when GitHub refused to start one of the jobs, and
	// RefusedAt is when.
	MinutesRefused bool
	RefusedAt      time.Time
	ModelSucceeded bool
	CheckSkipped   bool
	PROpened       bool
	// RepairRefused is why a repair refused its pull request, empty when it did not.
	RepairRefused string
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
	if len(parts) != 5 || parts[0] == "" || parts[1] == "" || parts[2] != "actions" || parts[3] != "runs" {
		return workflowRunRef{}, fmt.Errorf("%q is not a GitHub Actions run address", raw)
	}
	gotRepo := parts[0] + "/" + parts[1]
	if !strings.EqualFold(gotRepo, repo) {
		return workflowRunRef{}, fmt.Errorf("%q is not a run of %s", raw, repo)
	}
	id, err := strconv.ParseInt(parts[4], 10, 64)
	if err != nil || id <= 0 {
		return workflowRunRef{}, fmt.Errorf("%q names no run id", raw)
	}
	return workflowRunRef{Repo: gotRepo, ID: id}, nil
}

// InspectRun reads the workflow run that builds runID, and its latest attempt's
// jobs once it has left the queue. A read GitHub refuses or that does not decode
// is an error, so the caller leaves the run alone rather than guessing at its
// ending.
func (g GitHub) InspectRun(ctx context.Context, repo, runURL, runID string) (RunInfo, error) {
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
	info := RunInfo{Status: run.Status, Conclusion: run.Conclusion}
	if run.Status != "completed" && run.Status != "in_progress" {
		return info, nil
	}
	jobs, err := g.workflowJobs(ctx, ref)
	if err != nil {
		return RunInfo{}, err
	}
	for _, job := range jobs {
		name := runnerJob(job.Name, runID)
		if name != "" && name != "ticket" && (len(job.Steps) > 0 || job.Status == "in_progress") && job.StartedAt.After(info.LastJobStart) {
			info.LastJobStart = job.StartedAt
		}
		switch {
		case name == "model" && job.Conclusion == "success":
			info.ModelSucceeded = true
		case name == "check" && job.Conclusion == "skipped":
			info.CheckSkipped = true
		case name == "pr" && job.Conclusion == "success":
			info.PROpened = true
		}
		if name == "repair-pull" && job.Conclusion == "failure" && len(job.Steps) > 0 {
			if info.RepairRefused, err = g.repairRefusal(ctx, ref.Repo, job.ID); err != nil {
				return RunInfo{}, err
			}
		}
		if info.MinutesRefused || run.Status != "completed" || job.Conclusion != "failure" || len(job.Steps) > 0 {
			continue
		}
		// A job is its own check run, under the same id.
		refused, err := g.refusedForMinutes(ctx, ref.Repo, job.ID)
		if err != nil {
			return RunInfo{}, err
		}
		if refused {
			info.MinutesRefused, info.RefusedAt = true, job.CompletedAt
		}
	}
	return info, nil
}

// CancelRun asks GitHub to cancel the workflow run at runURL of repo. GitHub
// answers a run it has already completed with a conflict.
func (g GitHub) CancelRun(ctx context.Context, repo, runURL string) error {
	ref, err := parseWorkflowRunURL(runURL, repo)
	if err != nil {
		return err
	}
	endpoint := fmt.Sprintf("%s/repos/%s/actions/runs/%d/cancel", g.endpoint(), ref.Repo, ref.ID)
	res, err := g.do(ctx, http.MethodPost, endpoint, nil, fmt.Sprintf("cancel workflow run %d of %s", ref.ID, ref.Repo))
	if err != nil {
		return err
	}
	_ = res.Body.Close()
	return nil
}

// runnerJob is which of the run workflow's jobs name is for runID, or "" when it
// is none of them. GitHub joins the names of nested reusable workflows, so the
// build is "model <run id> / build", with the caller's own job before it in a
// repository that calls the workflow.
func runnerJob(name, runID string) string {
	for part := range strings.SplitSeq(name, " / ") {
		if job, ok := strings.CutSuffix(part, " "+runID); ok {
			return job
		}
	}
	return ""
}

type workflowJob struct {
	ID          int64             `json:"id"`
	Name        string            `json:"name"`
	Status      string            `json:"status"`
	Conclusion  string            `json:"conclusion"`
	StartedAt   time.Time         `json:"started_at"`
	CompletedAt time.Time         `json:"completed_at"`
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

// refusedForMinutes reports whether GitHub's annotations on a check run say it
// refused to start the job because the account's Actions minutes are used up or a
// payment failed.
func (g GitHub) refusedForMinutes(ctx context.Context, repo string, checkRunID int64) (bool, error) {
	messages, err := g.annotations(ctx, repo, checkRunID)
	return slices.ContainsFunc(messages, func(m string) bool {
		return strings.Contains(strings.ToLower(m), minutesRefusalAnnotation)
	}), err
}

// repairRefusal is the reason repair-pull's annotation gives for refusing its pull
// request, empty when it failed for another cause.
func (g GitHub) repairRefusal(ctx context.Context, repo string, checkRunID int64) (string, error) {
	messages, err := g.annotations(ctx, repo, checkRunID)
	for _, m := range messages {
		if reason, ok := strings.CutPrefix(m, runner.RepairRefusedNote); ok {
			return reason, nil
		}
	}
	return "", err
}

// annotations are the messages GitHub shows on a check run.
func (g GitHub) annotations(ctx context.Context, repo string, checkRunID int64) ([]string, error) {
	endpoint := fmt.Sprintf("%s/repos/%s/check-runs/%d/annotations?per_page=%d", g.endpoint(), repo, checkRunID, checkRunsPerPage)
	res, err := g.do(ctx, http.MethodGet, endpoint, nil, fmt.Sprintf("read the annotations of check run %d in %s", checkRunID, repo))
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()
	var annotations []struct {
		Message string `json:"message"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, maxPullsResponseBytes)).Decode(&annotations); err != nil {
		return nil, fmt.Errorf("decoding the annotations of check run %d in %s: %w", checkRunID, repo, err)
	}
	messages := make([]string, len(annotations))
	for i, a := range annotations {
		messages[i] = a.Message
	}
	return messages, nil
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
