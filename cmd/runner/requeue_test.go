package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/firestore"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
	"github.com/alvintoh/forge-wingman/internal/runner"
	"github.com/alvintoh/forge-wingman/internal/store"
)

func TestRequeueRefusesAMalformedRunIDBeforeOpeningFirestore(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	env := map[string]string{"GOOGLE_CLOUD_PROJECT": "p", "WINGMAN_ACCOUNT": "octo", "GITHUB_REPOSITORY_OWNER": "octo"}
	for _, id := range []string{"", "runs/x", "../x"} {
		err := run(context.Background(), logger, []string{"requeue", "-run-id", id}, func(k string) string { return env[k] })
		if err == nil || !strings.Contains(err.Error(), "cannot name a record") {
			t.Errorf("id %q: err = %v, want refused before opening Firestore", id, err)
		}
	}
}

func TestRequeueRefusesAMismatchedIdentity(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	env := map[string]string{"GOOGLE_CLOUD_PROJECT": "p", "WINGMAN_ACCOUNT": "work-account", "GITHUB_REPOSITORY_OWNER": "octo"}
	err := run(context.Background(), logger, []string{"requeue", "-run-id", "run-1"}, func(k string) string { return env[k] })
	if !errors.Is(err, runner.ErrIdentityMismatch) {
		t.Fatalf("err = %v, want ErrIdentityMismatch", err)
	}
}

// -replan is read before the account is checked, so an unknown flag would stop
// the command with a parse error instead.
func TestRequeueReplanParsesItsFlagBeforeTheAccountCheck(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	env := map[string]string{"GOOGLE_CLOUD_PROJECT": "p", "WINGMAN_ACCOUNT": "work-account", "GITHUB_REPOSITORY_OWNER": "octo"}
	err := run(context.Background(), logger, []string{"requeue", "-run-id", "run-1", "-replan"}, func(k string) string { return env[k] })
	if !errors.Is(err, runner.ErrIdentityMismatch) {
		t.Fatalf("err = %v, want -replan parsed and the account refused", err)
	}
}

func TestRequeueCommandReturnsAnAbandonedRunToTheQueue(t *testing.T) {
	if os.Getenv("FIRESTORE_EMULATOR_HOST") == "" {
		t.Skip("FIRESTORE_EMULATOR_HOST is not set")
	}
	ctx := context.Background()
	client, err := store.OpenFirestore(ctx, "p")
	if err != nil {
		t.Fatal(err)
	}
	runID := "requeue-abandoned-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	ref := client.Collection("runs").Doc(runID)
	t.Cleanup(func() {
		_, _ = ref.Delete(context.Background())
		_ = client.Close()
	})
	if _, err := ref.Set(ctx, map[string]any{"state": "abandoned", "claimed_at": time.Now(), "repo": "octo/scratch"}); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"GOOGLE_CLOUD_PROJECT": "p", "WINGMAN_ACCOUNT": "octo", "GITHUB_REPOSITORY_OWNER": "octo"}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := run(ctx, logger, []string{"requeue", "-run-id", runID}, func(k string) string { return env[k] }); err != nil {
		t.Fatal(err)
	}
	snap, err := ref.Get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := snap.Data()["state"]; got != "queued" {
		t.Fatalf("state = %v, want queued", got)
	}
}

// replanRow is the row a replan test writes: a planned run holding the plan an
// earlier ticket produced. Each test names the fields it changes on top.
func replanRow(overrides map[string]any) map[string]any {
	row := map[string]any{
		"state":                "planned",
		"attempt":              int64(0),
		"ticket_title":         "feat(x): add a file",
		"ticket_body":          "Add a file.",
		"size":                 "M",
		"sized_by":             "linear-label",
		"plan_files":           []string{"a.go"},
		"plan_base_sha":        "abcdef0123456789abcdef0123456789abcdef01",
		"plan_model":           "command-code/x",
		"plan_spend_micros":    int64(250_000),
		"plan_spend_minutes":   int64(4),
		"plan_settled_at":      time.Now().Add(-time.Hour).UTC().Truncate(time.Millisecond),
		"superseded_pr":        int64(7),
		"chosen_build_model":   "command-code/build",
		"decisions":            []any{map[string]any{"question": "which file?", "answer": "a.go"}},
		"provisional_unposted": true,
		"provisional_replied":  true,
	}
	for field, value := range overrides {
		row[field] = value
	}
	return row
}

// replanClient opens the emulator and writes one replan row, returning the
// client, the row's reference and the environment the command reads.
func replanClient(t *testing.T, overrides map[string]any) (*firestore.Client, *firestore.DocumentRef, map[string]string) {
	t.Helper()
	if os.Getenv("FIRESTORE_EMULATOR_HOST") == "" {
		t.Skip("FIRESTORE_EMULATOR_HOST is not set")
	}
	ctx := context.Background()
	client, err := store.OpenFirestore(ctx, "p")
	if err != nil {
		t.Fatal(err)
	}
	runID := "requeue-replan-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	ref := client.Collection("runs").Doc(runID)
	t.Cleanup(func() {
		_, _ = ref.Delete(context.Background())
		_ = client.Close()
	})
	if _, err := ref.Set(ctx, replanRow(overrides)); err != nil {
		t.Fatal(err)
	}
	return client, ref, map[string]string{
		"GOOGLE_CLOUD_PROJECT": "p", "WINGMAN_ACCOUNT": "octo", "GITHUB_REPOSITORY_OWNER": "octo",
	}
}

func TestRequeueReplanPlansTheRunAgainFromTheCurrentTicket(t *testing.T) {
	client, ref, env := replanClient(t, nil)
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := run(ctx, logger, []string{"requeue", "-run-id", ref.ID, "-replan"}, func(k string) string { return env[k] }); err != nil {
		t.Fatal(err)
	}
	// The next poll refreshes a queued run's ticket, which it skips while a plan
	// is on the row: the replan has to have cleared it.
	body := "Add a file, and its test."
	changed, err := store.NewQueue(client).RefreshQueuedTicket(ctx, dispatcher.Queued{
		RunID: ref.ID,
		Ticket: runner.Ticket{
			ID: ref.ID, Title: "feat(x): add a file and its test", Body: body, Size: "M", SizedBy: "linear-label",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(changed) == 0 {
		t.Fatalf("changed = %v, want the refreshed ticket fields", changed)
	}
	snap, err := ref.Get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	data := snap.Data()
	if data["state"] != "queued" {
		t.Fatalf("state = %v, want queued", data["state"])
	}
	if data["ticket_body"] != body {
		t.Fatalf("ticket_body = %v, want the new body", data["ticket_body"])
	}
	if data["attempt"] != int64(1) {
		t.Fatalf("attempt = %v, want the next attempt, 1", data["attempt"])
	}
	for _, field := range []string{
		"plan_files", "plan_base_sha", "plan_model",
		"decisions", "provisional_unposted", "provisional_replied",
	} {
		if _, ok := data[field]; ok {
			t.Errorf("field %s survived the replan: %v", field, data[field])
		}
	}
	kept := map[string]any{
		"plan_spend_micros":  int64(250_000),
		"plan_spend_minutes": int64(4),
		"superseded_pr":      int64(7),
		"chosen_build_model": "command-code/build",
	}
	for field, want := range kept {
		if data[field] != want {
			t.Errorf("%s = %v, want %v kept", field, data[field], want)
		}
	}
	if stamped, ok := data["plan_settled_at"].(time.Time); !ok || stamped.IsZero() {
		t.Errorf("plan_settled_at = %v, want the plan stage's stamp kept", data["plan_settled_at"])
	}
}

func TestRequeueReplanRefusesARunWaitingOnADecision(t *testing.T) {
	_, ref, env := replanClient(t, map[string]any{"state": "waiting"})
	before := replanRowAfter(t, ref)
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	err := run(ctx, logger, []string{"requeue", "-run-id", ref.ID, "-replan"}, func(k string) string { return env[k] })
	if !errors.Is(err, store.ErrRunWaiting) {
		t.Fatalf("err = %v, want ErrRunWaiting", err)
	}
	assertRowUnchanged(t, ref, before)
}

func TestRequeueReplanRefusesARunStillInFlight(t *testing.T) {
	_, ref, env := replanClient(t, map[string]any{
		"state": "claimed", "claimed_at": time.Now().UTC(),
	})
	before := replanRowAfter(t, ref)
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	err := run(ctx, logger, []string{"requeue", "-run-id", ref.ID, "-replan"}, func(k string) string { return env[k] })
	if !errors.Is(err, store.ErrRunInFlight) {
		t.Fatalf("err = %v, want ErrRunInFlight", err)
	}
	assertRowUnchanged(t, ref, before)
}

// replanPR is the pull request a replan test's row names, and replanPullPath
// the exact REST path a replan must read its state at.
const (
	replanPR       = "https://github.com/octo/scratch/pull/7"
	replanPullPath = "/repos/octo/scratch/pulls/7"
)

// fakePull serves one pull request's state at replanPullPath, answering status
// with body, and fails the test on any other request. It returns the API root
// and a count of the reads it served.
func fakePull(t *testing.T, status int, body string) (string, *atomic.Int32) {
	t.Helper()
	var reads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != replanPullPath || r.URL.RawQuery != "" {
			t.Errorf("request %s %s, want GET %s", r.Method, r.URL.RequestURI(), replanPullPath)
			http.NotFound(w, r)
			return
		}
		if got := r.Header.Get("Authorization"); got != "Bearer gh-token" {
			t.Errorf("Authorization = %q, want the GH_TOKEN bearer", got)
		}
		reads.Add(1)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, &reads
}

// A replan of a run naming a pull request reads its state from GitHub: it
// proceeds when the pull request is closed or merged.
func TestRequeueReplanProceedsOnceTheRunsPRIsClosedOrMerged(t *testing.T) {
	for _, tt := range []struct{ name, body string }{
		{"closed", `{"state":"closed","merged":false}`},
		{"merged", `{"state":"closed","merged":true}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, ref, env := replanClient(t, map[string]any{"state": "stopped", "pr_url": replanPR})
			api, reads := fakePull(t, http.StatusOK, tt.body)
			env["GITHUB_API_URL"], env["GH_TOKEN"] = api, "gh-token"
			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			if err := run(context.Background(), logger, []string{"requeue", "-run-id", ref.ID, "-replan"}, func(k string) string { return env[k] }); err != nil {
				t.Fatal(err)
			}
			if reads.Load() != 1 {
				t.Fatalf("reads = %d, want one", reads.Load())
			}
			data := replanRowAfter(t, ref)
			if data["state"] != "queued" || data["plan_files"] != nil {
				t.Fatalf("state = %v, plan_files = %v, want queued with the plan cleared", data["state"], data["plan_files"])
			}
		})
	}
}

// An open pull request, one GitHub will not answer for, and a missing token each
// refuse the replan naming the URL, and leave the row as it was.
func TestRequeueReplanRefusesWhileTheRunsPRIsOpenOrUnread(t *testing.T) {
	for _, tt := range []struct {
		name   string
		status int
		body   string
		token  string
		want   error
		detail string
	}{
		{"open", http.StatusOK, `{"state":"open"}`, "gh-token", store.ErrPullOpen, ""},
		{"unreadable", http.StatusBadGateway, `{"message":"upstream down"}`, "gh-token", store.ErrPullUnread, "upstream down"},
		{"no token", http.StatusOK, `{"state":"closed"}`, "", store.ErrPullUnread, "GH_TOKEN is not set"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, ref, env := replanClient(t, map[string]any{"state": "stopped", "pr_url": replanPR})
			api, _ := fakePull(t, tt.status, tt.body)
			env["GITHUB_API_URL"], env["GH_TOKEN"] = api, tt.token
			before := replanRowAfter(t, ref)
			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			err := run(context.Background(), logger, []string{"requeue", "-run-id", ref.ID, "-replan"}, func(k string) string { return env[k] })
			if !errors.Is(err, tt.want) {
				t.Fatalf("err = %v, want %v", err, tt.want)
			}
			if !strings.Contains(err.Error(), replanPR) || !strings.Contains(err.Error(), tt.detail) {
				t.Fatalf("err = %v, want it to name %s and %q", err, replanPR, tt.detail)
			}
			assertRowUnchanged(t, ref, before)
		})
	}
}

// A GitHub that never answers refuses within the deadline rather than holding
// the operator's command.
func TestPullOpenGivesUpAtItsDeadline(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(srv.Close)
	// Cleanups run last-in first, so a read that ignored its deadline is let go
	// before the server waits on it.
	t.Cleanup(func() { close(release) })
	read := pullOpen(srv.URL, "gh-token", 50*time.Millisecond)
	done := make(chan error, 1)
	go func() {
		_, err := read(context.Background(), replanPR)
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want the deadline", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the read outlived its deadline")
	}
}

// A row whose pr_url names no pull request is refused as unread, with no
// request sent.
func TestPullOpenRefusesAURLNamingNoPullRequest(t *testing.T) {
	api, reads := fakePull(t, http.StatusOK, `{"state":"closed"}`)
	_, err := pullOpen(api, "gh-token", time.Second)(context.Background(), "https://github.com/octo/scratch/issues/7")
	if err == nil {
		t.Fatal("err = nil, want a refusal of a URL naming no pull request")
	}
	if reads.Load() != 0 {
		t.Fatalf("reads = %d, want none", reads.Load())
	}
}

// replanRowAfter reads the row a replan test wrote.
func replanRowAfter(t *testing.T, ref *firestore.DocumentRef) map[string]any {
	t.Helper()
	snap, err := ref.Get(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return snap.Data()
}

// assertRowUnchanged fails unless the row still reads as it did before a refused
// replan, plan_files included.
func assertRowUnchanged(t *testing.T, ref *firestore.DocumentRef, before map[string]any) {
	t.Helper()
	after := replanRowAfter(t, ref)
	if after["plan_files"] == nil {
		t.Fatalf("plan_files = %v, want it left on the row", after["plan_files"])
	}
	if !reflect.DeepEqual(after, before) {
		t.Fatalf("row = %v, want it unchanged from %v", after, before)
	}
}

// Without -replan a stopped run whose plan settled returns to planned with its
// plan, as it did before -replan existed.
func TestRequeueWithoutReplanKeepsASettledPlan(t *testing.T) {
	_, ref, env := replanClient(t, map[string]any{"state": "stopped"})
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := run(ctx, logger, []string{"requeue", "-run-id", ref.ID}, func(k string) string { return env[k] }); err != nil {
		t.Fatal(err)
	}
	data := replanRowAfter(t, ref)
	if data["state"] != "planned" {
		t.Fatalf("state = %v, want planned", data["state"])
	}
	if data["plan_files"] == nil || data["decisions"] == nil {
		t.Fatalf("plan_files = %v, decisions = %v, want the plan kept", data["plan_files"], data["decisions"])
	}
}

// Without -replan a planned run still to be dispatched is refused as before, so
// the flag is what admits it.
func TestRequeueWithoutReplanRefusesAPlannedRun(t *testing.T) {
	_, ref, env := replanClient(t, nil)
	before := replanRowAfter(t, ref)
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	err := run(ctx, logger, []string{"requeue", "-run-id", ref.ID}, func(k string) string { return env[k] })
	if !errors.Is(err, store.ErrRunDispatchable) {
		t.Fatalf("err = %v, want ErrRunDispatchable", err)
	}
	assertRowUnchanged(t, ref, before)
}
