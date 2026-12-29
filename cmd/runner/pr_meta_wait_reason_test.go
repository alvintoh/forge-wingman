package main

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/alvintoh/forge-wingman/internal/runner"
	"github.com/alvintoh/forge-wingman/internal/store"
)

// TestPRMetaReadsTheProjectsSavedFrontEndChoice runs the command, so dropping the
// read, or its verdict before the outputs are written, fails it.
func TestPRMetaReadsTheProjectsSavedFrontEndChoice(t *testing.T) {
	if os.Getenv("FIRESTORE_EMULATOR_HOST") == "" {
		t.Skip("FIRESTORE_EMULATOR_HOST is not set")
	}
	for name, tt := range map[string]struct {
		save           func(context.Context, *store.AutoMergeSwitches) error
		wantNeedsOwner string
	}{
		"on merges like any other": {func(ctx context.Context, s *store.AutoMergeSwitches) error {
			return s.SetRepositoryFrontEndEnabled(ctx, "octo/scratch", true)
		}, ""},
		"off waits": {func(ctx context.Context, s *store.AutoMergeSwitches) error {
			return s.SetRepositoryFrontEndEnabled(ctx, "octo/scratch", false)
		}, "true"},
		"never saved waits": {func(context.Context, *store.AutoMergeSwitches) error { return nil }, "true"},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			client, err := store.OpenFirestore(ctx, "p")
			if err != nil {
				t.Fatal(err)
			}
			runID := "pr-meta-" + strconv.FormatInt(time.Now().UnixNano(), 10)
			settings := client.Collection("settings").Doc("auto-merge")
			_, _ = settings.Delete(ctx)
			t.Cleanup(func() {
				_, _ = client.Collection("runs").Doc(runID).Delete(context.Background())
				_, _ = settings.Delete(context.Background())
				_ = client.Close()
			})
			records := store.NewRecords(client)
			tk := prRecord.Ticket()
			tk.Size, tk.FrontEnd = "S", true
			if err := records.PutRecord(ctx, runID, runner.NewRecord(runID, tk, time.Now())); err != nil {
				t.Fatal(err)
			}
			queueRunForScratch(t, client, runID)
			switches := store.NewAutoMergeSwitches(client)
			if err := switches.SetRepositoryEnabled(ctx, "octo/scratch", true); err != nil {
				t.Fatal(err)
			}
			if err := tt.save(ctx, switches); err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			env := map[string]string{"GOOGLE_CLOUD_PROJECT": "p", "RUNNER_TEMP": dir, "GITHUB_RUN_ID": "42", "GITHUB_RUN_ATTEMPT": "1",
				"WINGMAN_ACCOUNT": "octo", "GITHUB_REPOSITORY_OWNER": "octo", "GITHUB_REPOSITORY": "octo/scratch", "GITHUB_OUTPUT": filepath.Join(dir, "output")}
			summary := encodedSummary(t, "42-1", time.Now(), func(s *runner.Summary) { s.Ready = true })
			args := []string{"pr-meta", "-run-id", runID, "-repository", "octo/scratch", "-summary", summary,
				"-template", filepath.Join("..", "..", runner.DefaultPRTemplate)}
			if err := run(ctx, slog.New(slog.NewTextHandler(io.Discard, nil)), args, func(k string) string { return env[k] }); err != nil {
				t.Fatalf("pr-meta failed: %v", err)
			}
			raw, err := os.ReadFile(env["GITHUB_OUTPUT"])
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains("\n"+string(raw), "\nneeds_owner="+tt.wantNeedsOwner+"\n") {
				t.Fatalf("GITHUB_OUTPUT = %q, want needs_owner=%q", raw, tt.wantNeedsOwner)
			}
			if waits := strings.Contains(string(raw), "**Front-end change:**"); waits != (tt.wantNeedsOwner == "true") {
				t.Fatalf("the body says the front-end change waits = %t: %q", waits, raw)
			}
		})
	}
}

func TestPRMetaRecordsWhyThePRWaitsForTheOwner(t *testing.T) {
	if os.Getenv("FIRESTORE_EMULATOR_HOST") == "" {
		t.Skip("FIRESTORE_EMULATOR_HOST is not set")
	}
	ctx := context.Background()
	client, err := store.OpenFirestore(ctx, "p")
	if err != nil {
		t.Fatal(err)
	}
	runID := "pr-meta-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	t.Cleanup(func() {
		_, _ = client.Collection("runs").Doc(runID).Delete(context.Background())
		_ = client.Close()
	})
	records := store.NewRecords(client)
	if err := records.PutRecord(ctx, runID, runner.NewRecord(runID, prRecord.Ticket(), time.Now())); err != nil {
		t.Fatal(err)
	}
	queueRunForScratch(t, client, runID)
	dir := t.TempDir()
	env := map[string]string{"GOOGLE_CLOUD_PROJECT": "p", "RUNNER_TEMP": dir, "GITHUB_RUN_ID": "42", "GITHUB_RUN_ATTEMPT": "1",
		"WINGMAN_ACCOUNT": "octo", "GITHUB_REPOSITORY_OWNER": "octo", "GITHUB_REPOSITORY": "octo/scratch", "GITHUB_OUTPUT": filepath.Join(dir, "output")}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	args := []string{"pr-meta", "-run-id", runID, "-repository", "octo/scratch", "-template", filepath.Join("..", "..", runner.DefaultPRTemplate)}
	if err := run(ctx, logger, args, func(k string) string { return env[k] }); err != nil {
		t.Fatal(err)
	}
	got, err := records.GetRecord(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	if got.WaitReason != runner.WaitDraft {
		t.Fatalf("WaitReason = %q, want %q: a run with no build summary opens as a draft", got.WaitReason, runner.WaitDraft)
	}
}

// TestPRMetaBodyCountsTheFindingsTheRunLeftOpen: findings the pre-open review
// left open are counted in the PR body, mark nothing for the owner and write no
// step output of their own.
func TestPRMetaBodyCountsTheFindingsTheRunLeftOpen(t *testing.T) {
	if os.Getenv("FIRESTORE_EMULATOR_HOST") == "" {
		t.Skip("FIRESTORE_EMULATOR_HOST is not set")
	}
	tests := []struct {
		name string
		open int
		want string
	}{
		{"findings left open", 2, "needs_owner=\n"},
		{"none left open", 0, "needs_owner=\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			client, err := store.OpenFirestore(ctx, "p")
			if err != nil {
				t.Fatal(err)
			}
			runID := "pr-meta-" + strconv.FormatInt(time.Now().UnixNano(), 10)
			t.Cleanup(func() {
				_, _ = client.Collection("runs").Doc(runID).Delete(context.Background())
				_ = client.Close()
			})
			if err := store.NewRecords(client).PutRecord(ctx, runID, runner.NewRecord(runID, prRecord.Ticket(), time.Now())); err != nil {
				t.Fatal(err)
			}
			queueRunForScratch(t, client, runID)
			dir := t.TempDir()
			env := map[string]string{"GOOGLE_CLOUD_PROJECT": "p", "RUNNER_TEMP": dir, "GITHUB_RUN_ID": "42", "GITHUB_RUN_ATTEMPT": "1",
				"WINGMAN_ACCOUNT": "octo", "GITHUB_REPOSITORY_OWNER": "octo", "GITHUB_REPOSITORY": "octo/scratch", "GITHUB_OUTPUT": filepath.Join(dir, "output")}
			summary := encodedSummary(t, "42-1", time.Now(), func(s *runner.Summary) {
				s.ReviewFindings = make([]runner.ReviewFinding, tt.open)
				for i := range s.ReviewFindings {
					s.ReviewFindings[i] = runner.ReviewFinding{Finding: "a finding", Resolution: "still open"}
				}
				s.ReviewFindingsOpen = tt.open
			})
			args := []string{"pr-meta", "-run-id", runID, "-repository", "octo/scratch", "-summary", summary,
				"-template", filepath.Join("..", "..", runner.DefaultPRTemplate)}
			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			if err := run(ctx, logger, args, func(k string) string { return env[k] }); err != nil {
				t.Fatal(err)
			}
			out, err := os.ReadFile(env["GITHUB_OUTPUT"])
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(out), "\n"+tt.want) && !strings.HasPrefix(string(out), tt.want) {
				t.Fatalf("GITHUB_OUTPUT = %q, want a %q line", out, tt.want)
			}
			if strings.Contains(string(out), "findings_open") {
				t.Fatalf("GITHUB_OUTPUT = %q, want no findings_open output", out)
			}
			if tt.open > 0 && !strings.Contains(string(out), "review findings still open: 2 | ⏳ 2 |") {
				t.Fatalf("GITHUB_OUTPUT = %q, want the PR body's Verification row to carry the count", out)
			}
		})
	}
}

// TestPRMetaMarksARedLoopForTheOwner runs pr-meta on a build whose pre-open
// loop ended with a gate still failing, and on a green one: the red run writes
// needs_owner as true, the green one leaves it empty. TestDraftPR holds that the
// red run opens ready.
func TestPRMetaMarksARedLoopForTheOwner(t *testing.T) {
	if os.Getenv("FIRESTORE_EMULATOR_HOST") == "" {
		t.Skip("FIRESTORE_EMULATOR_HOST is not set")
	}
	const note = "checks: test failing after 2 fix rounds (round limit reached)"
	tests := []struct {
		name string
		edit func(*runner.Summary)
		args []string
		want string
		body string
	}{
		{"a gate failing after the round limit", func(s *runner.Summary) { s.NeedsOwner, s.LoopDetail = true, note }, nil, "needs_owner=true\n", ""},
		{"that gate repaired", func(s *runner.Summary) { s.NeedsOwner, s.LoopDetail = true, note },
			[]string{"-failed-gate", "test", "-gate-repair", "resolved", "-loop-detail", note}, "needs_owner=true\n", `before the gate repair\: checks\: test failing`},
		{"a gate failing before any review, repaired", func(s *runner.Summary) { s.ChecksFailed, s.LoopDetail = true, note },
			[]string{"-failed-gate", "test", "-gate-repair", "resolved"}, "needs_owner=true\n", "**Not reviewed before opening:**"},
		{"that gate not repaired", func(s *runner.Summary) { s.NeedsOwner, s.LoopDetail = true, note },
			[]string{"-failed-gate", "test", "-gate-repair", "rejected"}, "needs_owner=true\n", "tried to fix it and could not"},
		{"a green run", func(s *runner.Summary) { s.Ready = true }, nil, "needs_owner=\n", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			client, err := store.OpenFirestore(ctx, "p")
			if err != nil {
				t.Fatal(err)
			}
			runID := "pr-meta-" + strconv.FormatInt(time.Now().UnixNano(), 10)
			t.Cleanup(func() {
				_, _ = client.Collection("runs").Doc(runID).Delete(context.Background())
				_ = client.Close()
			})
			if err := store.NewRecords(client).PutRecord(ctx, runID, runner.NewRecord(runID, prRecord.Ticket(), time.Now())); err != nil {
				t.Fatal(err)
			}
			queueRunForScratch(t, client, runID)
			dir := t.TempDir()
			env := map[string]string{"GOOGLE_CLOUD_PROJECT": "p", "RUNNER_TEMP": dir, "GITHUB_RUN_ID": "42", "GITHUB_RUN_ATTEMPT": "1",
				"WINGMAN_ACCOUNT": "octo", "GITHUB_REPOSITORY_OWNER": "octo", "GITHUB_REPOSITORY": "octo/scratch", "GITHUB_OUTPUT": filepath.Join(dir, "output")}
			sum := encodedSummary(t, "42-1", time.Now(), tt.edit)
			args := []string{"pr-meta", "-run-id", runID, "-repository", "octo/scratch", "-summary", sum,
				"-template", filepath.Join("..", "..", runner.DefaultPRTemplate)}
			args = append(args, tt.args...)
			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			if err := run(ctx, logger, args, func(k string) string { return env[k] }); err != nil {
				t.Fatal(err)
			}
			raw, err := os.ReadFile(env["GITHUB_OUTPUT"])
			if err != nil {
				t.Fatal(err)
			}
			if out := "\n" + string(raw); !strings.Contains(out, "\n"+tt.want) || !strings.Contains(out, tt.body) {
				t.Fatalf("GITHUB_OUTPUT = %q, want a %q line and %q", raw, tt.want, tt.body)
			}
		})
	}
}

// TestPRMetaFailsWhenTheStepOutputsCannotBeWritten is the outputs write's own
// error path: a file the step cannot write fails the run naming the outputs, so
// the pr job never reads a half-written file.
func TestPRMetaFailsWhenTheStepOutputsCannotBeWritten(t *testing.T) {
	if os.Getenv("FIRESTORE_EMULATOR_HOST") == "" {
		t.Skip("FIRESTORE_EMULATOR_HOST is not set")
	}
	ctx := context.Background()
	client, err := store.OpenFirestore(ctx, "p")
	if err != nil {
		t.Fatal(err)
	}
	runID := "pr-meta-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	t.Cleanup(func() {
		_, _ = client.Collection("runs").Doc(runID).Delete(context.Background())
		_ = client.Close()
	})
	if err := store.NewRecords(client).PutRecord(ctx, runID, runner.NewRecord(runID, prRecord.Ticket(), time.Now())); err != nil {
		t.Fatal(err)
	}
	queueRunForScratch(t, client, runID)
	dir := t.TempDir()
	unwritable := filepath.Join(dir, "missing", "output")
	env := map[string]string{"GOOGLE_CLOUD_PROJECT": "p", "RUNNER_TEMP": dir, "GITHUB_RUN_ID": "42", "GITHUB_RUN_ATTEMPT": "1",
		"WINGMAN_ACCOUNT": "octo", "GITHUB_REPOSITORY_OWNER": "octo", "GITHUB_REPOSITORY": "octo/scratch", "GITHUB_OUTPUT": unwritable}
	args := []string{"pr-meta", "-run-id", runID, "-repository", "octo/scratch",
		"-template", filepath.Join("..", "..", runner.DefaultPRTemplate)}
	err = run(ctx, slog.New(slog.NewTextHandler(io.Discard, nil)), args, func(k string) string { return env[k] })
	if err == nil {
		t.Fatal("pr-meta succeeded with a step-output file it could not write")
	}
	if !strings.Contains(err.Error(), "writing the step outputs") || !strings.Contains(err.Error(), unwritable) {
		t.Fatalf("err = %v, want the step outputs named with their file %q", err, unwritable)
	}
}

// TestPRMetaOpensAWorkflowChangeLikeAnyOther: a branch whose write set touches
// a workflow file neither fails pr-meta nor holds its PR.
func TestPRMetaOpensAWorkflowChangeLikeAnyOther(t *testing.T) {
	if os.Getenv("FIRESTORE_EMULATOR_HOST") == "" {
		t.Skip("FIRESTORE_EMULATOR_HOST is not set")
	}
	const workflow = ".github/workflows/ci.yml"
	ctx := context.Background()
	client, err := store.OpenFirestore(ctx, "p")
	if err != nil {
		t.Fatal(err)
	}
	runID := "pr-meta-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	t.Cleanup(func() {
		_, _ = client.Collection("runs").Doc(runID).Delete(context.Background())
		_ = client.Close()
	})
	records := store.NewRecords(client)
	if err := records.PutRecord(ctx, runID, runner.NewRecord(runID, prRecord.Ticket(), time.Now())); err != nil {
		t.Fatal(err)
	}
	queueRunForScratch(t, client, runID)
	if err := records.WritePlan(ctx, runID, runner.PlanRecord{Files: []string{workflow}, BaseSHA: strings.Repeat("a", 40)}); err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	origin, work := filepath.Join(root, "origin.git"), filepath.Join(root, "work")
	gitIn(t, root, "init", "-q", "--bare", "-b", "main", origin)
	gitIn(t, root, "init", "-q", "-b", "main", work)
	gitIn(t, work, "commit", "-q", "--allow-empty", "-m", "init")
	gitIn(t, work, "remote", "add", "origin", origin)
	gitIn(t, work, "push", "-q", "origin", "main")
	gitIn(t, work, "fetch", "-q", "origin")
	branch := runner.BranchName(prRecord.Ticket().BranchSegment(), "42-1")
	gitIn(t, work, "checkout", "-q", "-b", branch)
	if err := os.MkdirAll(filepath.Join(work, ".github", "workflows"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, workflow), []byte("on: push\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitIn(t, work, "add", workflow)
	gitIn(t, work, "commit", "-qm", "ci")
	bundle := filepath.Join(root, "run.bundle")
	gitIn(t, work, "bundle", "create", bundle, "origin/main.."+branch)
	gitIn(t, work, "checkout", "-q", "main")
	gitIn(t, work, "branch", "-q", "-D", branch)
	template, err := filepath.Abs(filepath.Join("..", "..", runner.DefaultPRTemplate))
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(work)

	settings := client.Collection("settings").Doc("auto-merge")
	t.Cleanup(func() { _, _ = settings.Delete(context.Background()) })
	if err := store.NewAutoMergeSwitches(client).SetRepositoryEnabled(ctx, "octo/scratch", true); err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	env := map[string]string{"GOOGLE_CLOUD_PROJECT": "p", "RUNNER_TEMP": dir, "GITHUB_RUN_ID": "42", "GITHUB_RUN_ATTEMPT": "1",
		"WINGMAN_ACCOUNT": "octo", "GITHUB_REPOSITORY_OWNER": "octo", "GITHUB_REPOSITORY": "octo/scratch", "GITHUB_OUTPUT": filepath.Join(dir, "output")}
	summary := encodedSummary(t, "42-1", time.Now(), func(s *runner.Summary) {
		s.Ready, s.EditedFiles = true, []string{workflow}
	})
	args := []string{"pr-meta", "-run-id", runID, "-repository", "octo/scratch", "-summary", summary,
		"-bundle", bundle, "-branch", branch, "-template", template}
	if err := run(ctx, slog.New(slog.NewTextHandler(io.Discard, nil)), args, func(k string) string { return env[k] }); err != nil {
		t.Fatalf("pr-meta failed on a workflow change: %v", err)
	}
	out, err := os.ReadFile(env["GITHUB_OUTPUT"])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "draft=false\n") || !strings.Contains(string(out), "auto_merge=true\n") {
		t.Fatalf("GITHUB_OUTPUT = %q, want a ready PR marked eligible on its repository's choice", out)
	}
	got, err := records.GetRecord(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	if got.WaitReason != "" {
		t.Fatalf("WaitReason = %q, want nothing holding the PR", got.WaitReason)
	}

	if err := store.NewAutoMergeSwitches(client).SetRepositoryEnabled(ctx, "octo/scratch", false); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(env["GITHUB_OUTPUT"])
	if err := run(ctx, slog.New(slog.NewTextHandler(io.Discard, nil)), args, func(k string) string { return env[k] }); err != nil {
		t.Fatalf("pr-meta failed with the repository's choice off: %v", err)
	}
	out, err = os.ReadFile(env["GITHUB_OUTPUT"])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "auto_merge=false\n") {
		t.Fatalf("GITHUB_OUTPUT = %q, want auto_merge=false for the repository's choice off", out)
	}
	got, err = records.GetRecord(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	if got.WaitReason != "" || got.WaitDetail != "" {
		t.Fatalf("stored %q, %q, want the choice left for the inbox to read live", got.WaitReason, got.WaitDetail)
	}
}
