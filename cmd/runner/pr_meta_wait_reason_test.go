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

	"cloud.google.com/go/firestore"

	"github.com/alvintoh/forge-wingman/internal/runner"
	"github.com/alvintoh/forge-wingman/internal/store"
)

func TestPRMetaRecordsWhyThePRWaitsForTheOwner(t *testing.T) {
	if os.Getenv("FIRESTORE_EMULATOR_HOST") == "" {
		t.Skip("FIRESTORE_EMULATOR_HOST is not set")
	}
	ctx := context.Background()
	client, err := firestore.NewClient(ctx, "p")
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
	dir := t.TempDir()
	env := map[string]string{"GOOGLE_CLOUD_PROJECT": "p", "RUNNER_TEMP": dir, "GITHUB_RUN_ID": "42", "GITHUB_RUN_ATTEMPT": "1",
		"WINGMAN_ACCOUNT": "octo", "GITHUB_REPOSITORY_OWNER": "octo", "GITHUB_OUTPUT": filepath.Join(dir, "output")}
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

func TestPRMetaOutputsHowManyFindingsTheRunLeftOpen(t *testing.T) {
	if os.Getenv("FIRESTORE_EMULATOR_HOST") == "" {
		t.Skip("FIRESTORE_EMULATOR_HOST is not set")
	}
	tests := []struct {
		name string
		open int
		want string
	}{
		{"findings left open", 2, "findings_open=2\n"},
		{"none left open", 0, "findings_open=\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			client, err := firestore.NewClient(ctx, "p")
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
			dir := t.TempDir()
			env := map[string]string{"GOOGLE_CLOUD_PROJECT": "p", "RUNNER_TEMP": dir, "GITHUB_RUN_ID": "42", "GITHUB_RUN_ATTEMPT": "1",
				"WINGMAN_ACCOUNT": "octo", "GITHUB_REPOSITORY_OWNER": "octo", "GITHUB_OUTPUT": filepath.Join(dir, "output")}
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
			if tt.open > 0 && !strings.Contains(string(out), "review findings still open: 2 | ⏳ 2 |") {
				t.Fatalf("GITHUB_OUTPUT = %q, want the PR body's Verification row to carry the count", out)
			}
		})
	}
}

// TestPRMetaHoldsAReadyRunWithAnOpenFindingAsADraft: the loop can report a run
// ready while its summary still counts a finding it left unsettled, and that
// count opens the PR as a draft that never marks itself for auto-merge,
// whatever the loop reported.
func TestPRMetaHoldsAReadyRunWithAnOpenFindingAsADraft(t *testing.T) {
	if os.Getenv("FIRESTORE_EMULATOR_HOST") == "" {
		t.Skip("FIRESTORE_EMULATOR_HOST is not set")
	}
	template, err := filepath.Abs(filepath.Join("..", "..", runner.DefaultPRTemplate))
	if err != nil {
		t.Fatal(err)
	}
	bundle, branch, repo := cleanWriteSet(t)
	runID := "pr-meta-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	// An unsampled run: a sampled one waits for the owner anyway, which would
	// make the auto-merge assertion pass whatever the finding counts. Each redraw
	// is an independent 4-in-5, so nine draws leave about a 1-in-2000000 chance
	// of stopping here.
	for i := 0; i < 8 && runner.Sampled(runID); i++ {
		runID += "0"
	}
	if runner.Sampled(runID) {
		t.Skip("could not draw an unsampled run id")
	}
	ctx := context.Background()
	client, err := firestore.NewClient(ctx, "p")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = client.Collection("runs").Doc(runID).Delete(context.Background())
		_ = client.Close()
	})
	if err := store.NewRecords(client).PutRecord(ctx, runID, runner.NewRecord(runID, prRecord.Ticket(), time.Now())); err != nil {
		t.Fatal(err)
	}
	// A recorded plan with the branch's one file: nothing but the open finding
	// is left to hold the run.
	if err := store.NewRecords(client).WritePlan(ctx, runID, runner.PlanRecord{Files: []string{"changed.go"}}); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	env := map[string]string{"GOOGLE_CLOUD_PROJECT": "p", "RUNNER_TEMP": dir, "GITHUB_RUN_ID": "42", "GITHUB_RUN_ATTEMPT": "1",
		"WINGMAN_ACCOUNT": "octo", "GITHUB_REPOSITORY_OWNER": "octo", "GITHUB_OUTPUT": filepath.Join(dir, "output")}
	t.Chdir(repo)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	// The same run with nothing left open opens ready: the harness holds nothing
	// else, and a PR that opens ready names no open finding.
	clean := encodedSummary(t, "42-1", time.Now(), func(s *runner.Summary) {
		s.Ready = true
		s.ReviewFindings = []runner.ReviewFinding{{Finding: "a guard no test breaks", Resolution: "fixed in round 1"}}
	})
	env["GITHUB_OUTPUT"] = filepath.Join(dir, "output-clean")
	if err := run(ctx, logger, []string{"pr-meta", "-run-id", runID, "-repository", "octo/scratch", "-summary", clean,
		"-bundle", bundle, "-branch", branch, "-template", template}, func(k string) string { return env[k] }); err != nil {
		t.Fatal(err)
	}
	out, err := os.ReadFile(env["GITHUB_OUTPUT"])
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"draft=false", "fix_rounds=true"} {
		if !strings.Contains(string(out), want+"\n") {
			t.Fatalf("GITHUB_OUTPUT = %q, want %q for a ready summary with no open finding", out, want)
		}
	}
	if strings.Contains(string(out), "review findings still open") {
		t.Fatalf("GITHUB_OUTPUT = %q, want no open-finding count for a PR that opens ready", out)
	}
	summary := encodedSummary(t, "42-1", time.Now(), func(s *runner.Summary) {
		s.Ready = true
		s.ReviewFindings = []runner.ReviewFinding{{Finding: "a guard no test breaks", Resolution: "not acted on: no fix round had room"}}
		s.ReviewFindingsOpen = 1
	})
	env["GITHUB_OUTPUT"] = filepath.Join(dir, "output")
	args := []string{"pr-meta", "-run-id", runID, "-repository", "octo/scratch", "-summary", summary,
		"-bundle", bundle, "-branch", branch, "-template", template}
	if err := run(ctx, logger, args, func(k string) string { return env[k] }); err != nil {
		t.Fatal(err)
	}
	out, err = os.ReadFile(env["GITHUB_OUTPUT"])
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"draft=true", "auto_merge=false", "fix_rounds=false"} {
		if !strings.Contains(string(out), want+"\n") {
			t.Fatalf("GITHUB_OUTPUT = %q, want %q for a ready summary with one open finding", out, want)
		}
	}
	if strings.Contains(string(out), "**Write set unread:**") {
		t.Fatalf("GITHUB_OUTPUT = %q: the bundle was not read, so a draft proves nothing about the finding", out)
	}
	if !strings.Contains(string(out), "review findings still open: 1 | ⏳ 1 |") {
		t.Fatalf("GITHUB_OUTPUT = %q, want the Verification row to carry the count that held the PR", out)
	}
	// A failing gate prints the same count in the ❌ row and still drafts the PR.
	env["GITHUB_OUTPUT"] = filepath.Join(dir, "output-failing-gate")
	args = append(args, "-failed-gate", "test")
	if err := run(ctx, logger, args, func(k string) string { return env[k] }); err != nil {
		t.Fatal(err)
	}
	out, err = os.ReadFile(env["GITHUB_OUTPUT"])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "draft=true\n") {
		t.Fatalf("GITHUB_OUTPUT = %q, want draft=true with a failing gate and an open finding", out)
	}
	if !strings.Contains(string(out), "review findings still open: 1 | ❌ |") {
		t.Fatalf("GITHUB_OUTPUT = %q, want the failing gate's row to carry the count", out)
	}
	got, err := store.NewRecords(client).GetRecord(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	if got.WaitReason != runner.WaitDraft {
		t.Fatalf("WaitReason = %q, want %q: the open finding holds the PR as a draft", got.WaitReason, runner.WaitDraft)
	}
}

// cleanWriteSet is the repository pr-meta reads its bundle into, and the bundle:
// one branch change against a fetched origin/main and nothing else, so a draft
// here can only come from the build's summary.
func cleanWriteSet(t *testing.T) (bundle, branch, repo string) {
	t.Helper()
	root := t.TempDir()
	repo = filepath.Join(root, "repo")
	gitIn(t, root, "init", "-q", "-b", "main", repo)
	write := func(name string) {
		if err := os.WriteFile(filepath.Join(repo, name), []byte("x\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		gitIn(t, repo, "add", name)
		gitIn(t, repo, "commit", "-qm", name)
	}
	write("base.go")
	base := gitIn(t, repo, "rev-parse", "HEAD")
	gitIn(t, repo, "update-ref", "refs/remotes/origin/main", base)
	branch = runner.BranchName(prRecord.Ticket().BranchSegment(), "42-1")
	gitIn(t, repo, "checkout", "-q", "-b", branch)
	write("changed.go")
	bundle = filepath.Join(root, "run.bundle")
	gitIn(t, repo, "bundle", "create", bundle, "^"+base, branch)
	// pr-meta fetches the branch into refs/heads, which git refuses while it is
	// checked out, so the repository is left on the base it was cut from.
	gitIn(t, repo, "checkout", "-q", "main")
	return bundle, branch, repo
}
