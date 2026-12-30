package dispatcher

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestInspectRunDetectsMinutesRefusalStartedModelAndSkippedCheck(t *testing.T) {
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.Method+" "+r.URL.Path)
		switch r.URL.Path {
		case "/repos/octo/private/actions/runs/42":
			_, _ = io.WriteString(w, `{"status":"completed","conclusion":"failure"}`)
		case "/repos/octo/private/actions/runs/42/jobs":
			_, _ = io.WriteString(w, `{"total_count":2,"jobs":[`+
				`{"id":1,"name":"model FRG-1","status":"completed","conclusion":"success","steps":[{"name":"Build"}]},`+
				`{"id":2,"name":"check FRG-1","status":"completed","conclusion":"failure","steps":[],"check_run_url":"https://api.github.com/repos/octo/private/check-runs/22"}]}`)
		case "/repos/octo/private/check-runs/22/annotations":
			_, _ = io.WriteString(w, `[{"message":"The job was not started because recent account payments have failed or your spending limit needs to be increased."}]`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	info, err := (GitHub{Endpoint: srv.URL, Token: "gh-token", Client: srv.Client()}).
		InspectRun(context.Background(), "octo/private", "https://github.com/octo/private/actions/runs/42")
	if err != nil {
		t.Fatal(err)
	}
	if info.Status != "completed" || info.Conclusion != "failure" || !info.Started || !info.ModelSucceeded || !info.MinutesRefused || info.CheckSkipped {
		t.Fatalf("info = %+v", info)
	}
	for _, want := range []string{
		"GET /repos/octo/private/actions/runs/42",
		"GET /repos/octo/private/actions/runs/42/jobs",
		"GET /repos/octo/private/check-runs/22/annotations",
	} {
		found := false
		for _, path := range paths {
			if path == want {
				found = true
			}
		}
		if !found {
			t.Errorf("requests = %v, want %s", paths, want)
		}
	}
}

func TestInspectRunReadsUnfinishedRunAsStartedOnlyWhenInProgress(t *testing.T) {
	for status, wantStarted := range map[string]bool{"queued": false, "in_progress": true} {
		var jobsAsked bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/jobs") {
				jobsAsked = true
			}
			_, _ = io.WriteString(w, `{"status":"`+status+`","conclusion":null}`)
		}))
		info, err := (GitHub{Endpoint: srv.URL, Token: "gh-token", Client: srv.Client()}).
			InspectRun(context.Background(), "octo/private", "https://github.com/octo/private/actions/runs/42")
		srv.Close()
		if err != nil {
			t.Fatal(err)
		}
		if info.Status != status || info.Started != wantStarted || jobsAsked {
			t.Fatalf("status %s: info %+v jobsAsked %v", status, info, jobsAsked)
		}
	}
}

func TestInspectRunTreatsATicketJobOnlyRunAsNotStarted(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/octo/private/actions/runs/42":
			_, _ = io.WriteString(w, `{"status":"completed","conclusion":"failure"}`)
		case "/repos/octo/private/actions/runs/42/jobs":
			_, _ = io.WriteString(w, `{"total_count":2,"jobs":[`+
				`{"id":1,"name":"ticket FRG-1","status":"completed","conclusion":"success","steps":[{"name":"Pack"}]},`+
				`{"id":2,"name":"model FRG-1","status":"completed","conclusion":"failure","steps":[],"check_run_url":"https://api.github.com/repos/octo/private/check-runs/22"}]}`)
		case "/repos/octo/private/check-runs/22/annotations":
			_, _ = io.WriteString(w, `[{"message":"The job was not started because recent account payments have failed or your spending limit needs to be increased."}]`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	info, err := (GitHub{Endpoint: srv.URL, Token: "gh-token", Client: srv.Client()}).
		InspectRun(context.Background(), "octo/private", "https://github.com/octo/private/actions/runs/42")
	if err != nil {
		t.Fatal(err)
	}
	if info.Started || !info.MinutesRefused || info.ModelSucceeded {
		t.Fatalf("info = %+v, want only the ticket job to have run", info)
	}
}

func TestInspectRunReadsASkippedCheckWithoutMinutes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/octo/private/actions/runs/42":
			_, _ = io.WriteString(w, `{"status":"completed","conclusion":"failure"}`)
		case "/repos/octo/private/actions/runs/42/jobs":
			_, _ = io.WriteString(w, `{"total_count":2,"jobs":[`+
				`{"id":1,"name":"model FRG-1","status":"completed","conclusion":"success","steps":[{"name":"Build"}]},`+
				`{"id":2,"name":"check FRG-1","status":"completed","conclusion":"skipped","steps":[]}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	info, err := (GitHub{Endpoint: srv.URL, Token: "gh-token", Client: srv.Client()}).
		InspectRun(context.Background(), "octo/private", "https://github.com/octo/private/actions/runs/42")
	if err != nil {
		t.Fatal(err)
	}
	if info.MinutesRefused || !info.CheckSkipped || !info.ModelSucceeded || !info.Started {
		t.Fatalf("info = %+v", info)
	}
}

func TestInspectRunReturnsAnAnnotationReadErrorSoTheRunIsLeftAlone(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/octo/private/actions/runs/42":
			_, _ = io.WriteString(w, `{"status":"completed","conclusion":"failure"}`)
		case "/repos/octo/private/actions/runs/42/jobs":
			_, _ = io.WriteString(w, `{"total_count":1,"jobs":[`+
				`{"id":1,"name":"check FRG-1","status":"completed","conclusion":"failure","steps":[],"check_run_url":"https://api.github.com/repos/octo/private/check-runs/22"}]}`)
		case "/repos/octo/private/check-runs/22/annotations":
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"message":"Resource not accessible by integration"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	if _, err := (GitHub{Endpoint: srv.URL, Token: "gh-token", Client: srv.Client()}).
		InspectRun(context.Background(), "octo/private", "https://github.com/octo/private/actions/runs/42"); err == nil {
		t.Fatal("InspectRun hid an unreadable annotation, want the run left alone")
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
