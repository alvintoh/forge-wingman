package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/firestore"

	"github.com/alvintoh/forge-wingman/internal/runner"
	"github.com/alvintoh/forge-wingman/internal/store"
)

// ownRunJob is one subcommand that acts only on its own repository's runs.
type ownRunJob struct {
	name string
	args func(t *testing.T, dir, wakeURL string) []string
	// carriedOn reports whether the subcommand did its work.
	carriedOn func(row map[string]any, dir string, err error, log string) bool
	// absentRow reports whether it ended as it does for a run id with no row.
	absentRow func(row map[string]any, err error, log string) bool
	// refusedOutputs is all a refusal may leave in the step's outputs.
	refusedOutputs string
}

// ownRunJobs is every subcommand that must refuse another repository's run.
func ownRunJobs() []ownRunJob {
	recordMissing := func(_ map[string]any, err error, log string) bool {
		return errors.Is(err, errRunFailed) && strings.Contains(log, string(runner.StopRecordMissing))
	}
	return []ownRunJob{
		{
			name: "ticket",
			args: func(_ *testing.T, dir, _ string) []string {
				return []string{"-out", filepath.Join(dir, "ticket.json")}
			},
			carriedOn: func(_ map[string]any, dir string, err error, _ string) bool {
				_, readErr := readTicket(filepath.Join(dir, "ticket.json"))
				return err == nil && readErr == nil
			},
			absentRow: recordMissing,
		},
		{
			name: "pr-meta",
			args: func(*testing.T, string, string) []string {
				return []string{"-repository", "octo/scratch", "-template", filepath.Join("..", "..", runner.DefaultPRTemplate)}
			},
			carriedOn: func(row map[string]any, _ string, err error, _ string) bool {
				return err == nil && row["wait_reason"] == string(runner.WaitDraft)
			},
			absentRow: recordMissing,
		},
		{
			// The ticket job failed, so no build ran: record still starts.
			name: "record",
			args: func(_ *testing.T, _, wakeURL string) []string {
				return []string{"-run-result", "skipped", "-pr-result", "skipped", "-dispatcher-uri", wakeURL}
			},
			carriedOn: func(row map[string]any, _ string, err error, log string) bool {
				return errors.Is(err, errRunFailed) && row["stop_reason"] == string(runner.StopNoBuildRecord) &&
					strings.Contains(log, "dispatcherWake")
			},
			absentRow: func(row map[string]any, err error, _ string) bool {
				return errors.Is(err, errRunFailed) && row["stop_reason"] == string(runner.StopRecordMissing)
			},
			// Without it run.yml's fallback step would start record again.
			refusedOutputs: "started=true\n",
		},
		{
			name: "record-plan-stage",
			args: func(t *testing.T, dir, wakeURL string) []string {
				raw, err := runner.EncodePlanStage(runner.PlanStageResult{Files: []string{"a.go"}, BaseSHA: strings.Repeat("a", 40)})
				if err != nil {
					t.Fatal(err)
				}
				path := filepath.Join(dir, "plan.json")
				if err := os.WriteFile(path, raw, 0o600); err != nil {
					t.Fatal(err)
				}
				return []string{"-plan-file", path, "-plan-stage-result", jobSuccess, "-dispatcher-uri", wakeURL}
			},
			carriedOn: func(row map[string]any, _ string, err error, _ string) bool {
				return row["plan_files"] != nil && err != nil && strings.Contains(err.Error(), "google credentials")
			},
			absentRow: func(row map[string]any, _ error, _ string) bool { return row["plan_files"] != nil },
		},
		{
			name: "record-fix-rounds",
			args: func(*testing.T, string, string) []string { return []string{"-round-stop", string(runner.FixStopCap)} },
			carriedOn: func(row map[string]any, _ string, err error, _ string) bool {
				return err == nil && row["wait_reason"] == string(runner.WaitFixRoundsStopped)
			},
			absentRow: func(_ map[string]any, err error, _ string) bool {
				return err != nil && strings.Contains(err.Error(), "wait reason")
			},
		},
	}
}

// ownRunResult is what one subcommand left behind.
type ownRunResult struct {
	runID         string
	before, after map[string]any
	dir           string
	outputs       string
	log           string
	err           error
}

// startOwnRunJob starts job from jobRepository on a seeded row, or on no row when row is nil.
func startOwnRunJob(t *testing.T, job ownRunJob, row map[string]any, jobRepository string) ownRunResult {
	t.Helper()
	if os.Getenv("FIRESTORE_EMULATOR_HOST") == "" {
		t.Skip("FIRESTORE_EMULATOR_HOST is not set")
	}
	ctx := context.Background()
	client, err := store.OpenFirestore(ctx, "p")
	if err != nil {
		t.Fatal(err)
	}
	res := ownRunResult{runID: "own-run-" + strconv.FormatInt(time.Now().UnixNano(), 10), dir: t.TempDir()}
	ref := client.Collection("runs").Doc(res.runID)
	t.Cleanup(func() {
		_, _ = ref.Delete(context.Background())
		_ = client.Close()
	})
	if row != nil {
		if err := store.NewRecords(client).PutRecord(ctx, res.runID, runner.NewRecord(res.runID, prRecord.Ticket(), time.Now())); err != nil {
			t.Fatal(err)
		}
		if _, err := ref.Set(ctx, row, firestore.MergeAll); err != nil {
			t.Fatal(err)
		}
		res.before = replanRowAfter(t, ref)
	}
	// Without credentials a wake is logged as failed and never leaves the test.
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", filepath.Join(res.dir, "absent-credentials.json"))
	env := map[string]string{"GOOGLE_CLOUD_PROJECT": "p", "RUNNER_TEMP": res.dir, "GITHUB_RUN_ID": "42", "GITHUB_RUN_ATTEMPT": "1",
		"WINGMAN_ACCOUNT": "octo", "GITHUB_REPOSITORY_OWNER": "octo", "GITHUB_OUTPUT": filepath.Join(res.dir, "output"),
		"GITHUB_REPOSITORY": jobRepository}
	var logs bytes.Buffer
	args := append([]string{job.name, "-run-id", res.runID}, job.args(t, res.dir, "http://127.0.0.1:1")...)
	res.err = run(ctx, slog.New(slog.NewJSONHandler(&logs, nil)), args, func(k string) string { return env[k] })
	res.log = logs.String()
	outputs, err := os.ReadFile(env["GITHUB_OUTPUT"])
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	res.outputs = string(outputs)
	if snap, err := ref.Get(ctx); err == nil {
		res.after = snap.Data()
	}
	return res
}

// queuedFor is a claimed run's fields, naming repository unless it is empty.
func queuedFor(repository string) map[string]any {
	row := map[string]any{"state": "claimed", "claimed_at": time.Now()}
	if repository != "" {
		row["repo"] = repository
	}
	return row
}

func TestOwnRunJobsRefuseARunTheirRepositoryDoesNotHold(t *testing.T) {
	for name, tt := range map[string]struct{ rowRepository, jobRepository, reason string }{
		"another repository's run": {"octo/elsewhere", "octo/scratch", "repository-mismatch"},
		"a row naming none":        {"", "octo/scratch", "repository-unknown"},
		"a job naming none":        {"octo/elsewhere", "", "repository-unknown"},
	} {
		for _, job := range ownRunJobs() {
			t.Run(job.name+"/"+name, func(t *testing.T) {
				res := startOwnRunJob(t, job, queuedFor(tt.rowRepository), tt.jobRepository)
				if !errors.Is(res.err, errRunFailed) || exitCode(res.err) != 1 {
					t.Errorf("err = %v, exit %d; want errRunFailed, exit 1", res.err, exitCode(res.err))
				}
				if !reflect.DeepEqual(res.after, res.before) {
					t.Errorf("row = %v, want it unchanged from %v", res.after, res.before)
				}
				if _, err := os.Stat(filepath.Join(res.dir, "ticket.json")); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("ticket file: err = %v, want none written", err)
				}
				if strings.Contains(res.log, "dispatcherW") {
					t.Errorf("log %s; want no wake attempted", res.log)
				}
				if res.outputs != job.refusedOutputs {
					t.Errorf("step outputs = %q, want %q", res.outputs, job.refusedOutputs)
				}
				assertRefusalLogged(t, res, tt.reason)
			})
		}
	}
}

// assertRefusalLogged wants one refusal with the run and reason, and no repository name or ticket text.
func assertRefusalLogged(t *testing.T, res ownRunResult, reason string) {
	t.Helper()
	var refusals []map[string]any
	for _, line := range jsonLogLines(t, bytes.NewBufferString(res.log)) {
		if line["msg"] == "runRefused" {
			refusals = append(refusals, line)
		}
	}
	if len(refusals) != 1 || refusals[0]["run"] != res.runID || refusals[0]["reason"] != reason {
		t.Errorf("refusals = %v, want one naming %s and %s", refusals, res.runID, reason)
	}
	ticket, said := prRecord.Ticket(), res.log+fmt.Sprint(res.err)
	for _, private := range []string{"octo/", "elsewhere", "scratch", ticket.ID, ticket.Title, ticket.Body} {
		if strings.Contains(said, private) {
			t.Errorf("log and error %s hold %q", said, private)
		}
	}
}

func TestOwnRunJobsCarryOnWhenTheRepositoryDiffersOnlyInCase(t *testing.T) {
	for _, job := range ownRunJobs() {
		t.Run(job.name, func(t *testing.T) {
			res := startOwnRunJob(t, job, queuedFor("Octo/Scratch"), "octo/scratch")
			if !job.carriedOn(res.after, res.dir, res.err, res.log) {
				t.Fatalf("err = %v, row = %v, log = %s; want the subcommand's work done", res.err, res.after, res.log)
			}
		})
	}
}

func TestOwnRunJobsTreatARunWithNoRowAsBefore(t *testing.T) {
	for _, repository := range []string{"octo/scratch", ""} {
		for _, job := range ownRunJobs() {
			t.Run(job.name+"/from "+strconv.Quote(repository), func(t *testing.T) {
				res := startOwnRunJob(t, job, nil, repository)
				if strings.Contains(res.log, "runRefused") || !job.absentRow(res.after, res.err, res.log) {
					t.Fatalf("err = %v, row = %v, log = %s; want the result of a missing row", res.err, res.after, res.log)
				}
			})
		}
	}
}
