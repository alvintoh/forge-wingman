package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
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
	changed := prCheck{Planned: true, Changed: []string{runner.ChecksConfigPath}, OutOfPlan: []string{"stray.go"}}
	if autoMerge(true, prRecord.Ticket(), sum, "", changed, autoMergeHold{}) {
		t.Fatal("auto-merge enabled for a branch that changes the gates file")
	}
	if !autoMerge(true, prRecord.Ticket(), sum, "", prCheck{Planned: true, Changed: []string{"a.go"}, OutOfPlan: []string{"stray.go"}}, autoMergeHold{}) {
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

func TestPRMetaHoldsThePRWhenTheBranchChangesAProtectedPath(t *testing.T) {
	now := time.Now()
	logger := slog.New(slog.DiscardHandler)
	sum := buildSummary(logger, encodedSummary(t, "42-1", now, func(s *runner.Summary) { s.Ready = true }), "42-1", prRecord.Ticket(), now)
	for name, protected := range map[string]runner.ProtectedChange{
		"changed": {Paths: []string{"infra"}},
		"unread":  {Unread: true},
	} {
		t.Run(name, func(t *testing.T) {
			check := prCheck{Planned: true, Changed: []string{"infra/main.tf"}, Protected: protected, OutOfPlan: []string{"stray.go"}}
			if autoMerge(true, prRecord.Ticket(), sum, "", check, autoMergeHold{}) {
				t.Error("auto-merge enabled, want the PR held for the owner")
			}
			if got := prOutputs("feat: x", prRecord.Ticket(), sum, "", false, false, check)["needs_owner"]; got != "true" {
				t.Errorf("needs_owner = %q, want true", got)
			}
			if got := waitReason(sum, check, ""); got != "" {
				t.Errorf("wait reason = %q, want none added", got)
			}
		})
	}
}

func TestProtectedChangeNamesAGitHubFileWithTheChecksFileUnread(t *testing.T) {
	const action = ".github/actions/x/action.yml"
	got := protectedChange(nil, runner.ErrChecksConfigInvalid, []string{"a.go", action})
	if !got.Unread || !slices.Equal(got.Paths, []string{action}) {
		t.Fatalf("protectedChange = %+v, want it unread and naming %s", got, action)
	}
}

// TestPRMetaHoldsABranchThatChangesTheGitHubFolder runs pr-meta over bundled
// branches of a repository with no checks file, a plain one and an invalid one.
func TestPRMetaHoldsABranchThatChangesTheGitHubFolder(t *testing.T) {
	const action = ".github/actions/x/action.yml"
	if os.Getenv("FIRESTORE_EMULATOR_HOST") == "" {
		t.Skip("FIRESTORE_EMULATOR_HOST is not set")
	}
	ctx := context.Background()
	client, err := store.OpenFirestore(ctx, "p")
	if err != nil {
		t.Fatal(err)
	}
	settings := client.Collection("settings").Doc("auto-merge")
	_, _ = settings.Delete(ctx)
	t.Cleanup(func() {
		_, _ = settings.Delete(context.Background())
		_ = client.Close()
	})
	if err := store.NewAutoMergeSwitches(client).SetRepositoryEnabled(ctx, "octo/scratch", true); err != nil {
		t.Fatal(err)
	}
	at := func(work, name string) string { return filepath.Join(work, filepath.FromSlash(name)) }
	for checksName, checks := range map[string]string{"no checks file": "", "a checks file": `{"gates":[{"name":"a","argv":["true"]}]}`, "an invalid one": `{`} {
		for name, tt := range map[string]struct {
			change func(work string) error
			named  string
		}{
			"leaves it":   {func(w string) error { return writeAll(w, map[string]string{"a.go": "x"}) }, ""},
			"adds":        {func(w string) error { return writeAll(w, map[string]string{".github/actions/new/action.yml": "x"}) }, ".github/actions/new/action.yml"},
			"a workflow":  {func(w string) error { return writeAll(w, map[string]string{".github/workflows/ci.yml": "on: push\n"}) }, ".github/workflows/ci.yml"},
			"edits":       {func(w string) error { return writeAll(w, map[string]string{action: "x"}) }, action},
			"deletes":     {func(w string) error { return os.Remove(at(w, action)) }, action},
			"renames out": {func(w string) error { return os.Rename(at(w, action), at(w, "action.yml")) }, action},
			"renames in":  {func(w string) error { return os.Rename(at(w, "a.go"), at(w, ".github/a.go")) }, ".github/a.go"},
		} {
			t.Run(checksName+"/"+name, func(t *testing.T) {
				if tt.named == "" && checks == `{` {
					t.Skip("an invalid checks file holds every branch")
				}
				out := prMetaOutput(t, "a.go", func(w string) error {
					files := map[string]string{action: "runs: {}\n", "a.go": "package a\n"}
					if checks != "" {
						files[runner.ChecksConfigPath] = checks
					}
					return writeAll(w, files)
				}, tt.change)
				if tt.named == "" {
					if !strings.Contains(out, "\nneeds_owner=\n") || !strings.Contains(out, "\nauto_merge=true\n") {
						t.Errorf("GITHUB_OUTPUT = %q, want the pull request eligible", out)
					}
					return
				}
				for _, want := range []string{"\nneeds_owner=true\n", "\nauto_merge=false\n", "\ndraft=false\n", "\nfix_rounds=true\n",
					"the branch changes a file under `.github/`: `" + tt.named + "`"} {
					if !strings.Contains(out, want) {
						t.Errorf("GITHUB_OUTPUT = %q, want %q", out, want)
					}
				}
			})
		}
	}
}

// prMetaOutput runs pr-meta over a bundled branch and returns its step outputs.
// The checkout is on main, which base commits to and change's branch starts from.
func prMetaOutput(t *testing.T, planned string, base, change func(work string) error) string {
	t.Helper()
	return prMetaOutputWithPlan(t, planned, true, base, change)
}

// prMetaOutputWithPlan runs pr-meta over a bundled branch, recording planned as
// the run's plan when recordPlan is set, or carrying it only in the summary when
// it is not.
func prMetaOutputWithPlan(t *testing.T, planned string, recordPlan bool, base, change func(work string) error) string {
	t.Helper()
	if os.Getenv("FIRESTORE_EMULATOR_HOST") == "" {
		t.Skip("FIRESTORE_EMULATOR_HOST is not set")
	}
	template, err := filepath.Abs(filepath.Join("..", "..", runner.DefaultPRTemplate))
	if err != nil {
		t.Fatal(err)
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
	if recordPlan {
		if err := records.WritePlan(ctx, runID, runner.PlanRecord{Files: []string{planned}, BaseSHA: strings.Repeat("a", 40)}); err != nil {
			t.Fatal(err)
		}
	}

	root := t.TempDir()
	work, bundle := filepath.Join(root, "work"), filepath.Join(root, "run.bundle")
	gitIn(t, root, "init", "-q", "-b", "main", work)
	if err := base(work); err != nil {
		t.Fatal(err)
	}
	gitIn(t, work, "add", "-A")
	gitIn(t, work, "commit", "-q", "--allow-empty", "-m", "init")
	gitIn(t, work, "update-ref", "refs/remotes/origin/main", "main")
	branch := runner.BranchName(prRecord.Ticket().BranchSegment(), "42-1")
	gitIn(t, work, "checkout", "-q", "-b", branch)
	if err := change(work); err != nil {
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
		s.Ready, s.EditedFiles = true, []string{planned}
		if !recordPlan {
			s.PlanFiles = []string{planned}
		}
	})
	args := []string{"pr-meta", "-run-id", runID, "-repository", "octo/scratch", "-summary", summary,
		"-bundle", bundle, "-branch", branch, "-template", template}
	if err := run(ctx, slog.New(slog.DiscardHandler), args, func(k string) string { return env[k] }); err != nil {
		t.Fatal(err)
	}
	out, err := os.ReadFile(env["GITHUB_OUTPUT"])
	if err != nil {
		t.Fatal(err)
	}
	return "\n" + string(out)
}

// TestPRMetaNamesAnotherTicketsConcurrentRunAndNeverItsOwn runs pr-meta beside
// a claimed run whose plan names the file the branch changes.
func TestPRMetaNamesAnotherTicketsConcurrentRunAndNeverItsOwn(t *testing.T) {
	const note = "**Concurrent run:**"
	for name, tt := range map[string]struct {
		ticket string
		named  bool
	}{
		"its own ticket's run": {prRecord.Ticket().ID, false},
		"another ticket's run": {"XYZ-9", true},
	} {
		t.Run(name, func(t *testing.T) {
			out := prMetaOutput(t, "shared.go", func(string) error {
				ctx := context.Background()
				client, err := store.OpenFirestore(ctx, "p")
				if err != nil {
					return err
				}
				row := client.Collection("runs").Doc("concurrent-" + strconv.FormatInt(time.Now().UnixNano(), 10))
				t.Cleanup(func() {
					_, _ = row.Delete(context.Background())
					_ = client.Close()
				})
				_, err = row.Set(ctx, map[string]any{"repo": "octo/scratch", "state": "claimed",
					"ticket_id": tt.ticket, "plan_files": []string{"shared.go"}})
				return err
			}, func(work string) error { return writeAll(work, map[string]string{"shared.go": "x"}) })
			if got := strings.Contains(out, note); got != tt.named {
				t.Fatalf("body names a concurrent run = %v, want %v:\n%s", got, tt.named, out)
			}
			if tt.named && !strings.Contains(out, note+" `"+tt.ticket+"`") {
				t.Fatalf("body does not name %s:\n%s", tt.ticket, out)
			}
		})
	}
}

// TestPRMetaHoldsABranchThatChangesAMigration runs pr-meta over bundled
// branches with and without a migrations folder configured.
func TestPRMetaHoldsABranchThatChangesAMigration(t *testing.T) {
	if os.Getenv("FIRESTORE_EMULATOR_HOST") == "" {
		t.Skip("FIRESTORE_EMULATOR_HOST is not set")
	}
	ctx := context.Background()
	client, err := store.OpenFirestore(ctx, "p")
	if err != nil {
		t.Fatal(err)
	}
	settings := client.Collection("settings").Doc("auto-merge")
	_, _ = settings.Delete(ctx)
	t.Cleanup(func() {
		_, _ = settings.Delete(context.Background())
		_ = client.Close()
	})
	if err := store.NewAutoMergeSwitches(client).SetRepositoryEnabled(ctx, "octo/scratch", true); err != nil {
		t.Fatal(err)
	}
	const config = `{"gates":[{"name":"a","argv":["true"]}],"migrations":"db/migrations"}`
	withConfig := func(extra map[string]string) func(work string) error {
		return func(work string) error {
			files := map[string]string{runner.ChecksConfigPath: config}
			for name, body := range extra {
				files[name] = body
			}
			return writeAll(work, files)
		}
	}
	for name, tt := range map[string]struct {
		planned string
		base    func(work string) error
		change  func(work string) error
		owner   bool
		body    []string
		absent  []string
	}{
		"safe new migration": {
			planned: "db/migrations/002.sql",
			base:    withConfig(nil),
			change: func(work string) error {
				return writeAll(work, map[string]string{"db/migrations/002.sql": "CREATE TABLE a (id int);\n"})
			},
			absent: []string{"**Migration waits for the owner:**"},
		},
		"dangerous new migration": {
			planned: "db/migrations/002.sql",
			base:    withConfig(nil),
			change: func(work string) error {
				return writeAll(work, map[string]string{"db/migrations/002.sql": "DROP TABLE users;\n"})
			},
			owner: true,
			body:  []string{"**Migration waits for the owner:**", "`db/migrations/002.sql`", "`DROP TABLE users`"},
		},
		"dangerous statement hidden by comment and case": {
			planned: "db/migrations/002.sql",
			base:    withConfig(nil),
			change: func(work string) error {
				return writeAll(work, map[string]string{"db/migrations/002.sql": "dRoP/* x */tAbLe\nusers;\n"})
			},
			owner: true,
			body:  []string{"`db/migrations/002.sql`", "dRoP/* x */tAbLe users"},
		},
		"down section is not judged": {
			planned: "db/migrations/002.sql",
			base:    withConfig(nil),
			change: func(work string) error {
				return writeAll(work, map[string]string{"db/migrations/002.sql": "CREATE TABLE a (id int);\n-- Down\nDROP TABLE a;\n"})
			},
			absent: []string{"**Migration waits for the owner:**"},
		},
		"existing migration edited": {
			planned: "db/migrations/001.sql",
			base:    withConfig(map[string]string{"db/migrations/001.sql": "CREATE TABLE a (id int);\n"}),
			change: func(work string) error {
				return writeAll(work, map[string]string{"db/migrations/001.sql": "CREATE TABLE a (id int);\nALTER TABLE a ADD COLUMN b text;\n"})
			},
			owner: true,
			body:  []string{"`db/migrations/001.sql`", "already on the default branch"},
		},
		"existing migration deleted": {
			planned: "db/migrations/001.sql",
			base:    withConfig(map[string]string{"db/migrations/001.sql": "CREATE TABLE a (id int);\n"}),
			change: func(work string) error {
				return os.Remove(filepath.Join(work, "db/migrations/001.sql"))
			},
			owner: true,
			body:  []string{"`db/migrations/001.sql`", "already on the default branch"},
		},
		"migration cannot be judged": {
			planned: "db/migrations/002.sql",
			base:    withConfig(nil),
			change: func(work string) error {
				return writeAll(work, map[string]string{"db/migrations/002.sql": "INSERT INTO a VALUES ('x);\n"})
			},
			owner: true,
			body:  []string{"`db/migrations/002.sql`", "could not be judged"},
		},
		"migration is not valid UTF-8": {
			planned: "db/migrations/002.sql",
			base:    withConfig(nil),
			change: func(work string) error {
				return writeAll(work, map[string]string{"db/migrations/002.sql": "DELETE FROM a;\xff"})
			},
			owner: true,
			body:  []string{"`db/migrations/002.sql`", "could not be judged"},
		},
		"no migrations folder keeps today's rules": {
			planned: "db/migrations/002.sql",
			base: func(work string) error {
				return writeAll(work, map[string]string{runner.ChecksConfigPath: `{"gates":[{"name":"a","argv":["true"]}]}`})
			},
			change: func(work string) error {
				return writeAll(work, map[string]string{"db/migrations/002.sql": "DROP TABLE users;\n"})
			},
			absent: []string{"**Migration waits for the owner:**"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			out := prMetaOutput(t, tt.planned, tt.base, tt.change)
			owner := "\nneeds_owner=\n"
			autoMerge := "\nauto_merge=true\n"
			if tt.owner {
				owner = "\nneeds_owner=true\n"
				autoMerge = "\nauto_merge=false\n"
			}
			for _, want := range []string{owner, autoMerge} {
				if !strings.Contains(out, want) {
					t.Errorf("GITHUB_OUTPUT = %q, want %q", out, want)
				}
			}
			for _, want := range tt.body {
				if !strings.Contains(out, want) {
					t.Errorf("GITHUB_OUTPUT = %q, want %q", out, want)
				}
			}
			for _, absent := range tt.absent {
				if strings.Contains(out, absent) {
					t.Errorf("GITHUB_OUTPUT = %q, must not hold %q", out, absent)
				}
			}
		})
	}
}

func TestMigrationNotesNamesEveryWaitAndOnlyWhenHeld(t *testing.T) {
	if got := migrationNotes(runner.MigrationChange{}); got != nil {
		t.Fatalf("migrationNotes with nothing waiting = %q, want nil", got)
	}
	waits := make([]runner.MigrationWait, 11)
	for i := range waits {
		waits[i] = runner.MigrationWait{
			Path:      fmt.Sprintf("db/migrations/%02d.sql", i+1),
			Statement: fmt.Sprintf("DROP TABLE t%d", i+1),
		}
	}
	lines := strings.Join(migrationNotes(runner.MigrationChange{Waits: waits}), "\n")
	for _, w := range waits {
		for _, want := range []string{w.Path, w.Statement} {
			if !strings.Contains(lines, want) {
				t.Errorf("migrationNotes = %q, want %q", lines, want)
			}
		}
	}
	if strings.Contains(lines, "and 1 more") {
		t.Errorf("migrationNotes counted a wait instead of naming it: %q", lines)
	}
	unread := strings.Join(migrationNotes(runner.MigrationChange{Unread: true}), "\n")
	if !strings.Contains(unread, "could not be checked") {
		t.Errorf("migrationNotes for unread = %q, want it to say could not be checked", unread)
	}
}

func TestMigrationChangeForRecordsAnUnreadableMigrationCheck(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))
	got := migrationChangeFor(context.Background(), logger, "run-1", &runner.ChecksConfig{Migrations: "db/migrations"},
		nil, nil, "branch", []string{"db/migrations/001.sql"})
	if !got.Unread || !strings.Contains(buf.String(), "migrationsUnread") {
		t.Fatalf("migrationChangeFor = %+v, log %q; want an unread hold logged", got, buf.String())
	}
}

// writeAll writes files, by path under work, making their directories.
func writeAll(work string, files map[string]string) error {
	for name, content := range files {
		p := filepath.Join(work, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			return err
		}
	}
	return nil
}

// TestPRMetaHoldsABranchThatPutsASymlinkAtTheChecksDirectory runs pr-meta over a
// bundled branch: merged, that symlink would stop every later run as invalid.
func TestPRMetaHoldsABranchThatPutsASymlinkAtTheChecksDirectory(t *testing.T) {
	for _, tt := range []struct {
		name, changed string
		add           func(work string) error
		want          string
	}{
		{"a symlink at the directory", ".wingman", func(work string) error {
			return os.Symlink("elsewhere", filepath.Join(work, ".wingman"))
		}, "needs_owner=true\n"},
		{"another file inside it", ".wingman/notes.md", func(work string) error {
			return writeAll(work, map[string]string{".wingman/notes.md": "x"})
		}, "needs_owner=\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			out := prMetaOutput(t, tt.changed, func(string) error { return nil }, tt.add)
			if !strings.Contains(out, "\n"+tt.want) {
				t.Fatalf("GITHUB_OUTPUT = %q, want a %q line", out, tt.want)
			}
		})
	}
}

// TestPRMetaReadsTheProtectedPathsFromItsOwnCheckout runs pr-meta over bundled
// branches, one of which also drops the path from its own copy of the list.
func TestPRMetaReadsTheProtectedPathsFromItsOwnCheckout(t *testing.T) {
	const gates = `{"gates":[{"name":"a","argv":["true"]}]`
	const changed, unread = "**Protected path changed:** the branch changes `infra`", "**Protected paths unread:**"
	for _, tt := range []struct {
		name, mainFile string
		change         func(work string) error
		note           string
	}{
		{"adds a file", gates + `,"protected":["infra"]}`, func(work string) error {
			return writeAll(work, map[string]string{"infra/new.tf": "x"})
		}, changed},
		{"moves a file out", gates + `,"protected":["infra"]}`, func(work string) error {
			return os.Rename(filepath.Join(work, "infra", "main.tf"), filepath.Join(work, "main.tf"))
		}, changed},
		{"edits a file and drops the path from the list", gates + `,"protected":["infra"]}`, func(work string) error {
			return writeAll(work, map[string]string{"infra/main.tf": "x", runner.ChecksConfigPath: gates + `}`})
		}, changed},
		{"a list with no gates, dropped by the branch", `{"protected":["infra"]}`, func(work string) error {
			return writeAll(work, map[string]string{"infra/main.tf": "x", runner.ChecksConfigPath: `{}`})
		}, changed},
		{"a list with no gates", `{"protected":["infra"]}`, func(work string) error {
			return writeAll(work, map[string]string{"infra/main.tf": "x"})
		}, changed},
		{"changes a sibling", gates + `,"protected":["infra"]}`, func(work string) error {
			return writeAll(work, map[string]string{"infrastructure/main.tf": "x"})
		}, ""},
		{"no protected list", gates + `}`, func(work string) error {
			return writeAll(work, map[string]string{"infra/main.tf": "x"})
		}, ""},
		{"an unreadable checks file", `{`, func(work string) error {
			return writeAll(work, map[string]string{"b.go": "x"})
		}, unread},
	} {
		t.Run(tt.name, func(t *testing.T) {
			out := prMetaOutput(t, "infra/main.tf", func(work string) error {
				return writeAll(work, map[string]string{"infra/main.tf": "resource {}\n", runner.ChecksConfigPath: tt.mainFile})
			}, tt.change)
			needsOwner := "\nneeds_owner=\n"
			if tt.note != "" {
				needsOwner = "\nneeds_owner=true\n"
			}
			if !strings.Contains(out, needsOwner) {
				t.Errorf("GITHUB_OUTPUT = %q, want a %q line", out, needsOwner)
			}
			for _, note := range []string{changed, unread} {
				if got := strings.Contains(out, note); got != (note == tt.note) {
					t.Errorf("body holds %q = %v, want %v:\n%s", note, got, !got, out)
				}
			}
		})
	}
}

// TestPRMetaHoldsAnMOrLRunWithoutARecordedPlan covers a single-stage build,
// which plans in its own job and records no plan on the run: the summary's plan
// still lists unplanned files and keeps fix rounds, while the PR is not
// eligible for auto-merge and says so.
func TestPRMetaHoldsAnMOrLRunWithoutARecordedPlan(t *testing.T) {
	if os.Getenv("FIRESTORE_EMULATOR_HOST") == "" {
		t.Skip("FIRESTORE_EMULATOR_HOST is not set")
	}
	ctx := context.Background()
	client, err := store.OpenFirestore(ctx, "p")
	if err != nil {
		t.Fatal(err)
	}
	settings := client.Collection("settings").Doc("auto-merge")
	_, _ = settings.Delete(ctx)
	t.Cleanup(func() {
		_, _ = settings.Delete(context.Background())
		_ = client.Close()
	})
	if err := store.NewAutoMergeSwitches(client).SetRepositoryEnabled(ctx, "octo/scratch", true); err != nil {
		t.Fatal(err)
	}
	const gates = `{"gates":[{"name":"a","argv":["true"]}]}`
	out := prMetaOutputWithPlan(t, "planned.go", false,
		func(work string) error { return writeAll(work, map[string]string{runner.ChecksConfigPath: gates}) },
		func(work string) error { return writeAll(work, map[string]string{"planned.go": "x", "extra.go": "x"}) })
	for _, want := range []string{"\ndraft=false\n", "\nauto_merge=false\n", "\nfix_rounds=true\n",
		"**No recorded plan:**", "**Edited outside the plan:** `extra.go`"} {
		if !strings.Contains(out, want) {
			t.Errorf("GITHUB_OUTPUT = %q, want %q", out, want)
		}
	}
}

// TestPRMetaExemptsGeneratedFilesFromThePlan runs pr-meta over bundled branches
// whose plan names one file.
func TestPRMetaExemptsGeneratedFilesFromThePlan(t *testing.T) {
	const gates = `{"gates":[{"name":"a","argv":["true"]}]`
	const generated = gates + `,"generated":["*_templ.go"]}`
	change := func(files map[string]string) func(work string) error {
		return func(work string) error { return writeAll(work, files) }
	}
	for _, tt := range []struct {
		name, mainFile string
		change         map[string]string
		draft, owner   bool
		named          string
		outside        string
	}{
		{"a generated file", generated, map[string]string{"a_templ.go": "x"}, false, false, "`a_templ.go`", ""},
		{"another file beside it", generated, map[string]string{"a_templ.go": "x", "stray.go": "x"}, false, false, "`a_templ.go`", "`stray.go`"},
		{"a list only the branch has", gates + `}`, map[string]string{"a_templ.go": "x", runner.ChecksConfigPath: generated}, false, true, "", "`a_templ.go`"},
		{"a file that cannot be read", `{`, map[string]string{"a_templ.go": "x"}, false, true, "", "`a_templ.go`"},
		{"a protected generated file", gates + `,"generated":["infra"],"protected":["infra"]}`, map[string]string{"infra/main.tf": "x"}, false, true, "`infra/main.tf`", ""},
		{"the checks file, listed as generated", gates + `,"generated":[".wingman"]}`,
			map[string]string{runner.ChecksConfigPath: generated}, false, true, "`.wingman/checks.json`", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			files := map[string]string{"planned.go": "x"}
			for name, content := range tt.change {
				files[name] = content
			}
			out := prMetaOutput(t, "planned.go", change(map[string]string{runner.ChecksConfigPath: tt.mainFile}), change(files))
			owner := "\nneeds_owner=\n"
			if tt.owner {
				owner = "\nneeds_owner=true\n"
			}
			for _, want := range []string{owner, "\ndraft=" + strconv.FormatBool(tt.draft) + "\n"} {
				if !strings.Contains(out, want) {
					t.Errorf("GITHUB_OUTPUT = %q, want a %q line", out, want)
				}
			}
			_, named, _ := strings.Cut(out, "**Generated files the plan does not name**, matched by file name only: ")
			if named, _, _ = strings.Cut(named, "\n"); named != tt.named {
				t.Errorf("the body names %q as generated, want %q", named, tt.named)
			}
			if tt.outside != "" {
				_, line, found := strings.Cut(out, "**Edited outside the plan:** ")
				if !found {
					t.Errorf("body lacks the Edited outside the plan line:\n%s", out)
				} else if line, _, _ = strings.Cut(line, "\n"); !strings.Contains(line, tt.outside) {
					t.Errorf("Edited outside the plan line = %q, want it to name %s", line, tt.outside)
				}
			} else if strings.Contains(out, "**Edited outside the plan:**") {
				t.Errorf("body names an out-of-plan file where none was expected:\n%s", out)
			}
		})
	}
}
