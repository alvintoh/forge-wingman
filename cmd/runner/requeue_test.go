package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"reflect"
	"strconv"
	"strings"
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
	client, err := firestore.NewClient(ctx, "p")
	if err != nil {
		t.Fatal(err)
	}
	runID := "requeue-abandoned-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	ref := client.Collection("runs").Doc(runID)
	t.Cleanup(func() {
		_, _ = ref.Delete(context.Background())
		_ = client.Close()
	})
	if _, err := ref.Set(ctx, map[string]any{"state": "abandoned", "claimed_at": time.Now()}); err != nil {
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
	client, err := firestore.NewClient(ctx, "p")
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

func TestRequeueReplanRefusesARunWithAPRAndNamesIt(t *testing.T) {
	const url = "https://github.com/octo/scratch/pull/7"
	_, ref, env := replanClient(t, map[string]any{"state": "stopped", "pr_url": url})
	before := replanRowAfter(t, ref)
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	err := run(ctx, logger, []string{"requeue", "-run-id", ref.ID, "-replan"}, func(k string) string { return env[k] })
	if !errors.Is(err, store.ErrRunHasPR) {
		t.Fatalf("err = %v, want ErrRunHasPR", err)
	}
	if !strings.Contains(err.Error(), url) {
		t.Fatalf("err = %v, want it to name %s", err, url)
	}
	assertRowUnchanged(t, ref, before)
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
