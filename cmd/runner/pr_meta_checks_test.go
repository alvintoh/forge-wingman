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

func TestPRMetaHoldsThePRWhenTheBranchChangesTheChecksFile(t *testing.T) {
	now := time.Now()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	raw := encodedSummary(t, "42-1", now, func(s *runner.Summary) { s.Ready = true })
	sum := buildSummary(logger, raw, "42-1", prRecord.Ticket(), now)
	changed := prCheck{Planned: true, Changed: []string{runner.ChecksConfigPath}}
	if autoMerge(true, prRecord.Ticket(), sum, "", changed, autoMergeHold{}) {
		t.Fatal("auto-merge enabled for a branch that changes the gates file")
	}
	if !autoMerge(true, prRecord.Ticket(), sum, "", prCheck{Planned: true, Changed: []string{"a.go"}}, autoMergeHold{}) {
		t.Fatal("auto-merge disabled for a branch that leaves the gates file alone")
	}
	out := prOutputs("feat: ABC-1 x", prRecord.Ticket(), sum, "", true, false, changed)
	if out["needs_owner"] != "true" {
		t.Fatalf("needs_owner = %q, want true for a branch that changes the gates file", out["needs_owner"])
	}
	if got := waitReason(sum, changed, ""); got != "" {
		t.Fatalf("wait reason = %q, want none: a checks file change adds no wait reason", got)
	}
	_, body, err := renderPR(prTemplate(t), prRecord, sum, "", "https://example.test/run", "", changed)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "Gates file changed") || !strings.Contains(body, runner.ChecksConfigPath) {
		t.Fatalf("body = %s, want a note that the gates file changed", body)
	}
}

// TestPRMetaHoldsABranchThatPutsASymlinkAtTheChecksDirectory runs pr-meta over a
// bundled branch: merged, that symlink would stop every later run as invalid.
func TestPRMetaHoldsABranchThatPutsASymlinkAtTheChecksDirectory(t *testing.T) {
	if os.Getenv("FIRESTORE_EMULATOR_HOST") == "" {
		t.Skip("FIRESTORE_EMULATOR_HOST is not set")
	}
	template, err := filepath.Abs(filepath.Join("..", "..", runner.DefaultPRTemplate))
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name, changed string
		add           func(p string) error
		want          string
	}{
		{"a symlink at the directory", ".wingman", func(p string) error { return os.Symlink("elsewhere", p) }, "needs_owner=true\n"},
		{"another file inside it", ".wingman/notes.md", func(p string) error { return os.WriteFile(p, []byte("x"), 0o600) }, "needs_owner=\n"},
	} {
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
			records := store.NewRecords(client)
			if err := records.PutRecord(ctx, runID, runner.NewRecord(runID, prRecord.Ticket(), time.Now())); err != nil {
				t.Fatal(err)
			}
			queueRunForScratch(t, client, runID)
			if err := records.WritePlan(ctx, runID, runner.PlanRecord{Files: []string{tt.changed}, BaseSHA: strings.Repeat("a", 40)}); err != nil {
				t.Fatal(err)
			}

			root := t.TempDir()
			work, bundle := filepath.Join(root, "work"), filepath.Join(root, "run.bundle")
			gitIn(t, root, "init", "-q", "-b", "main", work)
			gitIn(t, work, "commit", "-q", "--allow-empty", "-m", "init")
			gitIn(t, work, "update-ref", "refs/remotes/origin/main", "main")
			branch := runner.BranchName(prRecord.Ticket().BranchSegment(), "42-1")
			gitIn(t, work, "checkout", "-q", "-b", branch)
			if err := os.MkdirAll(filepath.Dir(filepath.Join(work, tt.changed)), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := tt.add(filepath.Join(work, tt.changed)); err != nil {
				t.Fatal(err)
			}
			gitIn(t, work, "add", "-A")
			gitIn(t, work, "commit", "-qm", "change")
			gitIn(t, work, "bundle", "create", bundle, "origin/main.."+branch)
			gitIn(t, work, "checkout", "-q", "main")
			gitIn(t, work, "branch", "-q", "-D", branch)
			t.Chdir(work)

			dir := t.TempDir()
			env := map[string]string{"GOOGLE_CLOUD_PROJECT": "p", "RUNNER_TEMP": dir, "GITHUB_RUN_ID": "42", "GITHUB_RUN_ATTEMPT": "1",
				"WINGMAN_ACCOUNT": "octo", "GITHUB_REPOSITORY_OWNER": "octo", "GITHUB_REPOSITORY": "octo/scratch", "GITHUB_OUTPUT": filepath.Join(dir, "output")}
			summary := encodedSummary(t, "42-1", time.Now(), func(s *runner.Summary) {
				s.Ready, s.EditedFiles = true, []string{tt.changed}
			})
			args := []string{"pr-meta", "-run-id", runID, "-repository", "octo/scratch", "-summary", summary,
				"-bundle", bundle, "-branch", branch, "-template", template}
			if err := run(ctx, slog.New(slog.NewTextHandler(io.Discard, nil)), args, func(k string) string { return env[k] }); err != nil {
				t.Fatal(err)
			}
			out, err := os.ReadFile(env["GITHUB_OUTPUT"])
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains("\n"+string(out), "\n"+tt.want) {
				t.Fatalf("GITHUB_OUTPUT = %q, want a %q line", out, tt.want)
			}
		})
	}
}
