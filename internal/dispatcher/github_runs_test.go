package dispatcher

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alvintoh/forge-wingman/internal/runner"
)

// refusal is GitHub's annotation on a job it did not start.
const refusal = `[{"message":"The job was not started because recent account payments have failed or your spending limit needs to be increased. Please check the 'Billing & plans' section in your settings"}]`

// The jobs of a run as GitHub lists them, one name to a job.
const (
	jobRan     = `{"id":%d,"name":%q,"status":"completed","conclusion":"success","started_at":%q,"completed_at":%q,"steps":[{"name":"Set up job"}]}`
	jobRunning = `{"id":%d,"name":%q,"status":"in_progress","conclusion":null,"started_at":%q,"completed_at":null,"steps":[{"name":"Set up job"}]}`
	jobQueued  = `{"id":%d,"name":%q,"status":"queued","conclusion":null,"started_at":%q,"completed_at":null,"steps":[]}`
	jobRefused = `{"id":%d,"name":%q,"status":"completed","conclusion":"failure","started_at":%q,"completed_at":%q,"steps":[]}`
	jobSkipped = `{"id":%d,"name":%q,"status":"completed","conclusion":"skipped","started_at":%q,"completed_at":%q,"steps":[]}`
)

func TestInspectRunReadsTheRunnersJobsWhoeverCallsTheWorkflow(t *testing.T) {
	type job struct{ shape, name string }
	start := time.Date(2026, 9, 27, 8, 0, 0, 0, time.UTC)
	// Job i starts i minutes after start and ends 30 seconds later.
	at := func(i int) time.Time { return start.Add(time.Duration(i) * time.Minute) }
	for _, caller := range []string{"", "run / ", "Build tickets / "} {
		for name, tt := range map[string]struct {
			status string
			jobs   []job
			want   RunInfo
		}{
			"refused after the model job": {"completed", []job{
				{jobRan, "ticket FRG-1"}, {jobRan, "model FRG-1 / build"}, {jobRefused, "check FRG-1 / gates"}, {jobRefused, "record FRG-1"},
			}, RunInfo{LastJobStart: at(1), ModelSucceeded: true, MinutesRefused: true, RefusedAt: at(2).Add(30 * time.Second)}},
			"refused before the model job": {"completed", []job{
				{jobRan, "ticket FRG-1"}, {jobRefused, "model FRG-1 / build"}, {jobSkipped, "check FRG-1"},
			}, RunInfo{CheckSkipped: true, MinutesRefused: true, RefusedAt: at(1).Add(30 * time.Second)}},
			"only the record refused": {"completed", []job{
				{jobRan, "ticket FRG-1"}, {jobRan, "model FRG-1 / build"}, {jobRan, "check FRG-1 / gates"}, {jobRan, "pr FRG-1"}, {jobRefused, "record FRG-1"},
			}, RunInfo{LastJobStart: at(3), ModelSucceeded: true, PROpened: true, MinutesRefused: true, RefusedAt: at(4).Add(30 * time.Second)}},
			"a build that changed nothing": {"completed", []job{
				{jobRan, "model FRG-1 / build"}, {jobSkipped, "check FRG-1"}, {jobSkipped, "pr FRG-1"},
			}, RunInfo{LastJobStart: at(0), ModelSucceeded: true, CheckSkipped: true}},
			"model still queued": {"in_progress", []job{
				{jobRan, "ticket FRG-1"}, {jobQueued, "model FRG-1 / build"},
			}, RunInfo{}},
			"model running": {"in_progress", []job{
				{jobRan, "ticket FRG-1"}, {jobRunning, "model FRG-1 / build"},
			}, RunInfo{LastJobStart: at(1)}},
			"another run's jobs": {"completed", []job{
				{jobRan, "model FRG-12 / build"}, {jobRan, "pr FRG-12"},
			}, RunInfo{}},
		} {
			t.Run(caller+name, func(t *testing.T) {
				var jobs []string
				for i, j := range tt.jobs {
					args := []any{i + 1, caller + j.name, at(i).Format(time.RFC3339), at(i).Add(30 * time.Second).Format(time.RFC3339)}
					jobs = append(jobs, fmt.Sprintf(j.shape, args[:strings.Count(j.shape, "%")]...))
				}
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch path, refused := r.URL.Path, strings.HasSuffix(r.URL.Path, "/annotations"); {
					case path == "/repos/octo/private/actions/runs/42":
						_, _ = fmt.Fprintf(w, `{"status":%q,"conclusion":"failure"}`, tt.status)
					case path == "/repos/octo/private/actions/runs/42/jobs" && r.URL.Query().Get("filter") == "latest":
						_, _ = fmt.Fprintf(w, `{"total_count":%d,"jobs":[%s]}`, len(jobs), strings.Join(jobs, ","))
					case refused && strings.HasPrefix(path, "/repos/octo/private/check-runs/"):
						_, _ = io.WriteString(w, refusal)
					default:
						t.Errorf("request = %s", r.URL)
						http.NotFound(w, r)
					}
				}))
				defer srv.Close()
				tt.want.Status, tt.want.Conclusion = tt.status, "failure"
				got, err := (GitHub{Endpoint: srv.URL, Token: "gh-token", Client: srv.Client()}).
					InspectRun(context.Background(), "octo/private", minutesRunURL, "FRG-1")
				if err != nil || got != tt.want {
					t.Fatalf("InspectRun = %+v, %v\nwant %+v", got, err, tt.want)
				}
			})
		}
	}
}

func TestInspectRunTellsAnotherFailureFromARefusalAndFailsWhenItCannot(t *testing.T) {
	for name, tt := range map[string]struct {
		status  int
		body    string
		wantErr bool
	}{
		"another annotation":  {http.StatusOK, `[{"message":"The self-hosted runner lost communication with the server."}]`, false},
		"annotations refused": {http.StatusForbidden, `{"message":"Resource not accessible by integration"}`, true},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/repos/octo/private/actions/runs/42":
					_, _ = io.WriteString(w, `{"status":"completed","conclusion":"failure"}`)
				case "/repos/octo/private/actions/runs/42/jobs":
					_, _ = io.WriteString(w, `{"total_count":1,"jobs":[{"id":22,"name":"check FRG-1 / gates","status":"completed","conclusion":"failure","steps":[]}]}`)
				case "/repos/octo/private/check-runs/22/annotations":
					w.WriteHeader(tt.status)
					_, _ = io.WriteString(w, tt.body)
				}
			}))
			defer srv.Close()
			info, err := (GitHub{Endpoint: srv.URL, Token: "gh-token", Client: srv.Client()}).
				InspectRun(context.Background(), "octo/private", minutesRunURL, "FRG-1")
			if (err != nil) != tt.wantErr || info.MinutesRefused {
				t.Fatalf("InspectRun = %+v, %v, want error %v and no refusal", info, err, tt.wantErr)
			}
		})
	}
}

func TestInspectRunReadsWhyARepairRefusedItsPullRequest(t *testing.T) {
	const annotation = `[{"message":"Process completed with exit code 1."},{"message":"` + runner.RepairRefusedNote + `person-commit"}]`
	for name, tt := range map[string]struct {
		job, body string
		want      string
		wantErr   bool
	}{
		"refused":                 {`"name":"repair-pull FRG-1","conclusion":"failure"`, annotation, "person-commit", false},
		"failed another way":      {`"name":"repair-pull FRG-1","conclusion":"failure"`, `[{"message":"Process completed with exit code 1."}]`, "", false},
		"another job saying so":   {`"name":"repair-rebase FRG-1","conclusion":"failure"`, annotation, "", false},
		"one that went well":      {`"name":"repair-pull FRG-1","conclusion":"success"`, annotation, "", false},
		"one that cannot be read": {`"name":"repair-pull FRG-1","conclusion":"failure"`, `{`, "", true},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/repos/octo/private/actions/runs/42":
					_, _ = io.WriteString(w, `{"status":"completed","conclusion":"failure"}`)
				case "/repos/octo/private/actions/runs/42/jobs":
					_, _ = io.WriteString(w, `{"total_count":1,"jobs":[{"id":22,"status":"completed","steps":[{}],`+tt.job+`}]}`)
				case "/repos/octo/private/check-runs/22/annotations":
					_, _ = io.WriteString(w, tt.body)
				}
			}))
			defer srv.Close()
			info, err := (GitHub{Endpoint: srv.URL, Token: "gh-token", Client: srv.Client()}).
				InspectRun(context.Background(), "octo/private", minutesRunURL, "FRG-1")
			if (err != nil) != tt.wantErr || info.RepairRefused != tt.want {
				t.Errorf("InspectRun = %+v, %v, want refused %q, error %v", info, err, tt.want, tt.wantErr)
			}
		})
	}
}

func TestChecksOutcomeReadsACheckRefusedForMinutesAsUnknown(t *testing.T) {
	for name, tt := range map[string]struct {
		required []string
		status   int
		want     string
		wantErr  bool
	}{
		"only a refused check":            {[]string{"go"}, http.StatusOK, CheckPending, false},
		"a refused and a failing check":   {[]string{"go", "web"}, http.StatusOK, CheckFailing, false},
		"annotations that cannot be read": {[]string{"go"}, http.StatusForbidden, "", true},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/repos/octo/private/commits/abc123/check-runs":
					_, _ = io.WriteString(w, `{"total_count":2,"check_runs":[
						{"id":7,"name":"go","status":"completed","conclusion":"failure"},
						{"id":8,"name":"web","status":"completed","conclusion":"failure"}]}`)
				case "/repos/octo/private/check-runs/7/annotations":
					w.WriteHeader(tt.status)
					_, _ = io.WriteString(w, refusal)
				case "/repos/octo/private/check-runs/8/annotations":
					_, _ = io.WriteString(w, `[{"message":"Process completed with exit code 1."}]`)
				default:
					t.Errorf("request = %s", r.URL)
				}
			}))
			defer srv.Close()
			got, err := (GitHub{Endpoint: srv.URL, Token: "t", Client: srv.Client()}).
				ChecksOutcome(context.Background(), "octo/private", "abc123", tt.required)
			if (err != nil) != tt.wantErr || got != tt.want {
				t.Fatalf("outcome = %q, %v, want %q, error %v", got, err, tt.want, tt.wantErr)
			}
		})
	}
}

func TestGitHubRerunFailedJobsPostsTheExactRunPath(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Method + " " + r.URL.Path
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()
	if err := (GitHub{Endpoint: srv.URL, Token: "gh-token", Client: srv.Client()}).
		RerunFailedJobs(context.Background(), "octo/private", "https://github.com/octo/private/actions/runs/42"); err != nil {
		t.Fatal(err)
	}
	if got != "POST /repos/octo/private/actions/runs/42/rerun-failed-jobs" {
		t.Fatalf("request = %q", got)
	}
}

func TestGitHubRunArtifactsReadsNamesAndExpiry(t *testing.T) {
	var query string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.RawQuery
		_, _ = io.WriteString(w, `{"total_count":2,"artifacts":[`+
			`{"name":"bundle","expired":false,"expires_at":"2026-10-16T00:00:00Z"},`+
			`{"name":"ticket","expired":true,"expires_at":"2026-10-15T00:00:00Z"}]}`)
	}))
	defer srv.Close()
	artifacts, err := (GitHub{Endpoint: srv.URL, Token: "gh-token", Client: srv.Client()}).
		RunArtifacts(context.Background(), "octo/private", "https://github.com/octo/private/actions/runs/42")
	if err != nil {
		t.Fatal(err)
	}
	if query != "per_page=100" || len(artifacts) != 2 || artifacts[0].Name != "bundle" || artifacts[0].Expired ||
		artifacts[1].Name != "ticket" || !artifacts[1].Expired ||
		!artifacts[0].ExpiresAt.Equal(time.Date(2026, 10, 16, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("artifacts = %+v, query = %q", artifacts, query)
	}
}

func TestCancelRunPostsToTheRunsOwnCancelEndpoint(t *testing.T) {
	var method, path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method, path = r.Method, r.URL.Path
		w.WriteHeader(http.StatusAccepted)
		_, _ = io.WriteString(w, `{}`)
	}))
	defer srv.Close()
	err := (GitHub{Endpoint: srv.URL, Token: "gh-token", Client: srv.Client()}).
		CancelRun(context.Background(), "octo/private", "https://github.com/octo/private/actions/runs/42")
	if err != nil {
		t.Fatal(err)
	}
	if method != http.MethodPost || path != "/repos/octo/private/actions/runs/42/cancel" {
		t.Fatalf("request = %s %s, want POST to the run's cancel endpoint", method, path)
	}
}

func TestParseWorkflowRunURLRefusesAnotherRepositoryAndOtherShapes(t *testing.T) {
	ref, err := parseWorkflowRunURL("https://github.com/octo/private/actions/runs/42", "Octo/Private")
	if err != nil || ref.Repo != "octo/private" || ref.ID != 42 {
		t.Fatalf("ref = %+v, err = %v", ref, err)
	}
	for _, raw := range []string{
		"https://github.com/other/private/actions/runs/42",
		"http://github.com/octo/private/actions/runs/42",
		"https://github.com/octo/private/actions/runs/not-a-number",
		"https://github.com/octo/private/actions/runs/42?x=1",
	} {
		if _, err := parseWorkflowRunURL(raw, "octo/private"); err == nil {
			t.Errorf("parseWorkflowRunURL(%q) succeeded, want an error", raw)
		}
	}
}
