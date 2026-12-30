package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// armedDrivers are the commands an armed repository's configuration names; each
// leaves the marker with its own name appended.
var armedDrivers = []string{"filter", "fsmonitor", "hook", "external", "textconv"}

// armedRepo makes dir a git repository with one commit and one modified file
// whose configuration runs every armed driver, so any git command that looks at
// its working copy leaves a marker behind. Its commit is always the same.
func armedRepo(dir, marker string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	file := filepath.Join(dir, "inner.txt")
	if err := os.WriteFile(file, []byte("a\n"), 0o600); err != nil {
		return err
	}
	hooks := marker + "-hooks"
	for _, args := range [][]string{
		{"init", "-q", "-b", "main"},
		{"add", "inner.txt"},
		{"-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "inner"},
		{"config", "filter.marker.clean", "touch '" + marker + "filter'; cat"},
		{"config", "core.hooksPath", hooks},
		{"config", "diff.external", "touch '" + marker + "external'; :"},
		{"config", "diff.marker.textconv", "touch '" + marker + "textconv'; :"},
		{"config", "core.fsmonitor", "touch '" + marker + "fsmonitor'; :"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
			"GIT_AUTHOR_DATE=1700000000 +0000", "GIT_COMMITTER_DATE=1700000000 +0000")
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("git %v: %w: %s", args, err, out)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, ".gitattributes"), []byte("* filter=marker diff=marker\n"), 0o600); err != nil {
		return err
	}
	if err := os.MkdirAll(hooks, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(hooks, "post-index-change"), []byte("#!/bin/sh\ntouch '"+marker+"hook'\n"), 0o700); err != nil {
		return err
	}
	// The same size, so git must read the content through the filter to compare it.
	return os.WriteFile(file, []byte("b\n"), 0o600)
}

func mustArm(t *testing.T, dir, marker string) {
	t.Helper()
	if err := armedRepo(dir, marker); err != nil {
		t.Fatal(err)
	}
}

func remove(t *testing.T, path string) {
	t.Helper()
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
}

// ran is every driver that has left its marker.
func ran(t *testing.T, marker string) []string {
	t.Helper()
	var names []string
	for _, d := range armedDrivers {
		if _, err := os.Stat(marker + d); err == nil {
			names = append(names, d)
		}
	}
	return names
}

func disarm(t *testing.T, marker string) {
	t.Helper()
	for _, d := range armedDrivers {
		remove(t, marker+d)
	}
}

// wantNotRun fails when a driver ran, and then proves each was armed by running
// git in armed, the repository that holds them.
func wantNotRun(t *testing.T, marker, armed string) {
	t.Helper()
	if got := ran(t, marker); len(got) > 0 {
		t.Fatalf("git on the host ran the nested repository's %q", got)
	}
	mustGit(t, armed, "status", "--porcelain")
	mustGit(t, armed, "diff")
	mustGit(t, armed, "diff", "--no-ext-diff")
	mustGit(t, armed, "add", "inner.txt")
	if got := ran(t, marker); !slices.Equal(got, armedDrivers) {
		t.Fatalf("only %q are armed, so the test proves nothing about the rest", got)
	}
}

// dropCommits leaves the repository at dir with no commit, as git init does.
func dropCommits(t *testing.T, dir string) {
	t.Helper()
	mustGit(t, dir, "update-ref", "-d", "HEAD")
}

// hostReads are the reads the runner makes over an agent-written worktree.
var hostReads = map[string]func(context.Context, Worktree) error{
	"PendingFiles":      func(ctx context.Context, w Worktree) error { _, err := w.PendingFiles(ctx); return err },
	"DiffPending":       func(ctx context.Context, w Worktree) error { _, err := w.DiffPending(ctx); return err },
	"PendingAddedLines": func(ctx context.Context, w Worktree) error { _, err := w.PendingAddedLines(ctx); return err },
	"Verify":            func(ctx context.Context, w Worktree) error { return w.Verify(ctx) },
}

// nestedBase is a worktree whose base tracks a file, a symlink and a directory
// an agent can put a repository in place of.
func nestedBase(t *testing.T) Worktree {
	t.Helper()
	repo := initRepo(t)
	if err := os.Mkdir(filepath.Join(repo, "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(repo, "dir", "tracked.txt"), "x\n")
	if err := os.Symlink("dir", filepath.Join(repo, "link")); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", ".")
	mustGit(t, repo, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "base")
	w, err := AddWorktree(context.Background(), repo, filepath.Join(t.TempDir(), "wt"), "wingman/x")
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func TestANestedRepositoryIsRefusedWithoutRunningItsCommands(t *testing.T) {
	tests := []struct {
		name string
		path string
		nest func(t *testing.T, w Worktree, at, marker string)
	}{
		{"untracked", "sub/", func(t *testing.T, _ Worktree, at, marker string) { mustArm(t, at, marker) }},
		{"below an untracked directory", "a/b/sub/", func(t *testing.T, _ Worktree, at, marker string) { mustArm(t, at, marker) }},
		{"its git directory elsewhere", "sub/", func(t *testing.T, _ Worktree, at, marker string) {
			mustArm(t, at, marker)
			elsewhere := filepath.Join(t.TempDir(), "elsewhere")
			if err := os.Rename(filepath.Join(at, ".git"), elsewhere); err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(at, ".git"), "gitdir: "+elsewhere+"\n")
		}},
		{"in place of a tracked file", "README.md", func(t *testing.T, _ Worktree, at, marker string) {
			remove(t, at)
			mustArm(t, at, marker)
		}},
		{"in place of a tracked symlink", "link", func(t *testing.T, _ Worktree, at, marker string) {
			remove(t, at)
			mustArm(t, at, marker)
		}},
		{"in place of a tracked file, with no commit", "README.md", func(t *testing.T, w Worktree, at, marker string) {
			remove(t, at)
			mustArm(t, at, marker)
			dropCommits(t, at)
		}},
		{"in place of a tracked symlink, with no commit", "link", func(t *testing.T, w Worktree, at, marker string) {
			remove(t, at)
			mustArm(t, at, marker)
			dropCommits(t, at)
		}},
		{"in place of a directory whose deletion is staged", "dir/", func(t *testing.T, w Worktree, at, marker string) {
			remove(t, at)
			mustGit(t, w.Dir, "add", "--all")
			mustArm(t, at, marker)
		}},
		{"already marked in the index", "sub", func(t *testing.T, w Worktree, at, marker string) {
			mustArm(t, at, marker)
			mustGit(t, w.Dir, "add", "-N", "--", "sub")
		}},
		{"already committed by the agent", "sub", func(t *testing.T, w Worktree, at, marker string) {
			mustArm(t, at, marker)
			mustGit(t, w.Dir, "add", "--", "sub")
			mustGit(t, w.Dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "nested")
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			w := nestedBase(t)
			marker := filepath.Join(t.TempDir(), "ran")
			at := filepath.Join(w.Dir, tt.path)
			tt.nest(t, w, at, marker)
			writeFile(t, filepath.Join(w.Dir, "good.go"), "package x\n")
			head, index := mustGit(t, w.Dir, "rev-parse", "HEAD"), mustGit(t, w.Dir, "ls-files", "--stage")

			reads := map[string]func(context.Context, Worktree) error{
				"Commit": func(ctx context.Context, w Worktree) error { _, err := w.Commit(ctx, "t-1: add"); return err },
			}
			for name, read := range hostReads {
				reads[name] = read
			}
			for name, read := range reads {
				err := read(ctx, w)
				var nested *NestedRepositoryError
				if !errors.As(err, &nested) || !errors.Is(err, ErrGitTampered) {
					t.Fatalf("%s = %v, want the nested repository refused", name, err)
				}
				if !slices.Equal(nested.Paths, []string{tt.path}) || !strings.Contains(err.Error(), tt.path) {
					t.Fatalf("%s named %q, want %q", name, nested.Paths, tt.path)
				}
			}
			if _, err := w.DiffStat(ctx); err != nil {
				t.Fatalf("DiffStat = %v, want the live count to go on", err)
			}
			if dirty, err := w.Dirty(ctx); err != nil || !dirty {
				t.Fatalf("Dirty = %v, %v, want the change reported", dirty, err)
			}
			if got := mustGit(t, w.Dir, "rev-parse", "HEAD"); got != head {
				t.Fatal("a commit was made")
			}
			if got := mustGit(t, w.Dir, "ls-files", "--stage"); got != index {
				t.Fatalf("the index changed from\n%s\nto\n%s", index, got)
			}
			wantNotRun(t, marker, at)
		})
	}
}

func TestANestedRepositoryWithNoCommitIsRefused(t *testing.T) {
	w := nestedBase(t)
	mustGit(t, w.Dir, "init", "-q", "sub")
	var nested *NestedRepositoryError
	if _, err := w.Commit(context.Background(), "t-1: add"); !errors.As(err, &nested) || !slices.Equal(nested.Paths, []string{"sub/"}) {
		t.Fatalf("Commit = %v, want sub/ refused", err)
	}
}

// TestARepositoryGitDoesNotRecordCommitsAsBefore is the shapes git sees as plain
// files or not at all: they commit as they did, record no repository and run
// nothing.
func TestARepositoryGitDoesNotRecordCommitsAsBefore(t *testing.T) {
	tests := []struct {
		name string
		// nest returns the armed repository.
		nest func(t *testing.T, w Worktree, marker string) string
		want []string
	}{
		{"ignored", func(t *testing.T, w Worktree, marker string) string {
			writeFile(t, filepath.Join(w.Dir, ".gitignore"), "sub/\n")
			mustArm(t, filepath.Join(w.Dir, "sub"), marker)
			return filepath.Join(w.Dir, "sub")
		}, []string{".gitignore", "good.go"}},
		{"inside a tracked directory", func(t *testing.T, w Worktree, marker string) string {
			mustArm(t, filepath.Join(w.Dir, "dir"), marker)
			return filepath.Join(w.Dir, "dir")
		}, []string{"dir/.gitattributes", "dir/inner.txt", "good.go"}},
		{"in place of a tracked directory", func(t *testing.T, w Worktree, marker string) string {
			remove(t, filepath.Join(w.Dir, "dir"))
			mustArm(t, filepath.Join(w.Dir, "dir"), marker)
			return filepath.Join(w.Dir, "dir")
		}, []string{"dir/.gitattributes", "dir/inner.txt", "dir/tracked.txt", "good.go"}},
		{"behind a symlink", func(t *testing.T, w Worktree, marker string) string {
			outside := filepath.Join(t.TempDir(), "outside")
			mustArm(t, outside, marker)
			if err := os.Symlink(outside, filepath.Join(w.Dir, "shortcut")); err != nil {
				t.Fatal(err)
			}
			return outside
		}, []string{"good.go", "shortcut"}},
		{"bare", func(t *testing.T, w Worktree, marker string) string {
			armed := filepath.Join(t.TempDir(), "armed")
			mustArm(t, armed, marker)
			mustGit(t, w.Dir, "init", "-q", "--bare", "--template=", "bare")
			mustGit(t, filepath.Join(w.Dir, "bare"), "config", "core.worktree", armed)
			mustGit(t, filepath.Join(w.Dir, "bare"), "config", "core.fsmonitor", "touch '"+marker+"fsmonitor'; :")
			return armed
		}, []string{"bare/HEAD", "bare/config", "good.go"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			w := nestedBase(t)
			marker := filepath.Join(t.TempDir(), "ran")
			armed := tt.nest(t, w, marker)
			writeFile(t, filepath.Join(w.Dir, "good.go"), "package x\n")
			for name, read := range hostReads {
				if err := read(ctx, w); err != nil {
					t.Fatalf("%s = %v", name, err)
				}
			}
			files, err := w.Commit(ctx, "t-1: add")
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(files, tt.want) {
				t.Fatalf("committed %q, want %q", files, tt.want)
			}
			if tree := mustGit(t, w.Dir, "ls-tree", "-r", "HEAD"); strings.Contains(tree, gitlinkMode) {
				t.Fatalf("the commit records a repository:\n%s", tree)
			}
			wantNotRun(t, marker, armed)
		})
	}
}

// submoduleWorktree is a worktree whose base records a submodule at "module",
// populated by the agent at the recorded commit, modified and armed. The agent's
// .gitmodules asks git to look inside it, and a second repository sits in it.
func submoduleWorktree(t *testing.T) (w Worktree, module, marker string) {
	t.Helper()
	marker = filepath.Join(t.TempDir(), "ran")
	origin := filepath.Join(t.TempDir(), "origin")
	mustArm(t, origin, marker)
	commit := strings.TrimSpace(mustGit(t, origin, "rev-parse", "HEAD"))

	repo := initRepo(t)
	const modules = "[submodule \"module\"]\n\tpath = module\n\turl = ../origin\n"
	writeFile(t, filepath.Join(repo, ".gitmodules"), modules)
	mustGit(t, repo, "add", ".gitmodules")
	mustGit(t, repo, "update-index", "--add", "--cacheinfo", gitlinkMode+","+commit+",module")
	mustGit(t, repo, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "module")
	w, err := AddWorktree(context.Background(), repo, filepath.Join(t.TempDir(), "wt"), "wingman/x")
	if err != nil {
		t.Fatal(err)
	}
	module = filepath.Join(w.Dir, "module")
	mustArm(t, module, marker)
	mustArm(t, filepath.Join(module, "deeper"), marker)
	writeFile(t, filepath.Join(w.Dir, ".gitmodules"), modules+"\tignore = none\n")
	return w, module, marker
}

func commitInside(t *testing.T, dir string) string {
	t.Helper()
	mustGit(t, dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "moved")
	return strings.TrimSpace(mustGit(t, dir, "rev-parse", "HEAD"))
}

func TestAChangedSubmoduleIsReadAndCommittedWithoutRunningItsCommands(t *testing.T) {
	ctx := context.Background()
	w, module, marker := submoduleWorktree(t)
	// A file named as a pattern that matches the submodule.
	writeFile(t, filepath.Join(w.Dir, "*"), "x\n")
	if _, err := w.DiffStat(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Dirty(ctx); err != nil {
		t.Fatal(err)
	}
	for name, read := range hostReads {
		if err := read(ctx, w); err != nil {
			t.Fatalf("%s = %v", name, err)
		}
	}
	files, err := w.Commit(ctx, "t-1: add")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"*", ".gitmodules"}; !slices.Equal(files, want) {
		t.Fatalf("committed %q, want %q", files, want)
	}
	wantNotRun(t, marker, module)
}

func TestASubmodulesNewCommitIsCommittedWithoutRunningItsCommands(t *testing.T) {
	for _, staged := range []bool{false, true} {
		t.Run(fmt.Sprintf("already staged=%v", staged), func(t *testing.T) {
			ctx := context.Background()
			w, module, marker := submoduleWorktree(t)
			moved := commitInside(t, module)
			if staged {
				mustGit(t, w.Dir, "update-index", "module")
			}
			// The agent's own commit ran the drivers, in its container.
			disarm(t, marker)
			files, err := w.Commit(ctx, "t-1: bump")
			if err != nil {
				t.Fatal(err)
			}
			if want := []string{".gitmodules", "module"}; !slices.Equal(files, want) {
				t.Fatalf("committed %q, want %q", files, want)
			}
			if got := strings.TrimSpace(mustGit(t, w.Dir, "rev-parse", "HEAD:module")); got != moved {
				t.Fatalf("module is at %s, want %s", got, moved)
			}
			wantNotRun(t, marker, module)
		})
	}
}

func TestARemovedOrReplacedSubmoduleIsCommitted(t *testing.T) {
	for name, tt := range map[string]struct {
		change func(t *testing.T, module string)
		want   string
	}{
		"removed":            {func(*testing.T, string) {}, ""},
		"replaced by a file": {func(t *testing.T, module string) { writeFile(t, module, "x\n") }, "100644 blob"},
	} {
		t.Run(name, func(t *testing.T) {
			w, module, _ := submoduleWorktree(t)
			remove(t, module)
			tt.change(t, module)
			if _, err := w.Commit(context.Background(), "t-1: drop"); err != nil {
				t.Fatal(err)
			}
			if got := mustGit(t, w.Dir, "ls-tree", "HEAD", "module"); !strings.HasPrefix(got, tt.want) || (tt.want == "") != (got == "") {
				t.Fatalf("module in the commit = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestCommitWithNothingStagedRunsNoCommand: a path whose edit git normalises away
// is listed as changed and stages nothing.
func TestCommitWithNothingStagedRunsNoCommand(t *testing.T) {
	ctx := context.Background()
	w, module, marker := submoduleWorktree(t)
	writeFile(t, filepath.Join(w.Dir, ".gitattributes"), "* text\n")
	if _, err := w.Commit(ctx, "t-1: attributes"); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(w.Dir, "README.md"), "x\r\n")
	if _, err := w.Commit(ctx, "t-1: nothing"); !errors.Is(err, errNothingStaged) {
		t.Fatalf("Commit = %v, want nothing staged", err)
	}
	wantNotRun(t, marker, module)
}

// TestCommitReplacesAFileWithADirectoryAfterADiff: the diff marks the new file,
// which drops the old one from the index before the commit stages both.
func TestCommitReplacesAFileWithADirectoryAfterADiff(t *testing.T) {
	ctx := context.Background()
	w := nestedBase(t)
	remove(t, filepath.Join(w.Dir, "README.md"))
	if err := os.Mkdir(filepath.Join(w.Dir, "README.md"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(w.Dir, "README.md", "a.txt"), "other\n")
	if _, err := w.DiffPending(ctx); err != nil {
		t.Fatal(err)
	}
	files, err := w.Commit(ctx, "t-1: split")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"README.md", "README.md/a.txt"}; !slices.Equal(files, want) {
		t.Fatalf("committed %q, want %q", files, want)
	}
}

// TestBuildGivesTheAgentARoundToRemoveANestedRepository: the nested repository
// is a failing gate, so a build that removes it is kept, and one that does not
// stops with the path named and nothing committed.
func TestBuildGivesTheAgentARoundToRemoveANestedRepository(t *testing.T) {
	for _, removes := range []bool{true, false} {
		t.Run(fmt.Sprintf("removes=%v", removes), func(t *testing.T) {
			marker := filepath.Join(t.TempDir(), "ran")
			agent := &fakeAgent{}
			agent.edit = func(dir string) error {
				if agent.calls == 1 {
					return errors.Join(edit("version.go", "package x\n")(dir), armedRepo(filepath.Join(dir, "sub"), marker))
				}
				if removes {
					return os.RemoveAll(filepath.Join(dir, "sub"))
				}
				return nil
			}
			deps, _, reported := testDeps(validObjects(), agent)
			checks := 0
			deps.Checks = func(context.Context, string, []string) (string, string, error) { checks++; return "", "", nil }
			c := testConfig(t, initRepo(t))

			res, err := Build(context.Background(), deps, c)
			sum := reported.last(t)
			if agent.calls < 2 || !strings.Contains(agent.prompts[1], checkNestedRepository) || !strings.Contains(agent.prompts[1], "sub/") {
				t.Fatalf("prompts = %q, want a second round naming the nested repository", agent.prompts)
			}
			if got := ran(t, marker); len(got) > 0 {
				t.Fatalf("git on the host ran the nested repository's %q", got)
			}
			if removes {
				if err != nil || !res.Changed || !slices.Equal(sum.EditedFiles, []string{"version.go"}) || !sum.Ready {
					t.Fatalf("result = %+v, %v, summary %+v, want the build kept and ready", res, err, sum)
				}
				return
			}
			var stop *StopError
			if !errors.As(err, &stop) || stop.Reason != StopGitTampered || !strings.Contains(sum.StopDetail, "nested git repository") ||
				!strings.Contains(sum.StopDetail, "sub/") {
				t.Fatalf("err = %v, detail %q, want a git-tampered stop naming sub/", err, sum.StopDetail)
			}
			if checks != 0 || res.BundlePath != "" {
				t.Fatalf("checks = %d, bundle %q, want neither over a nested repository", checks, res.BundlePath)
			}
		})
	}
}

// TestAReviewFixRoundsNestedRepositoryGetsTheRepairRound: a finished build is
// not lost to a repository a fix round left behind, whether or not the
// repository names its own checks.
func TestAReviewFixRoundsNestedRepositoryGetsTheRepairRound(t *testing.T) {
	for _, configured := range []bool{false, true} {
		for _, fixRound := range []int{1, 2} {
			t.Run(fmt.Sprintf("checks file=%v, fix round %d", configured, fixRound), func(t *testing.T) {
				marker := filepath.Join(t.TempDir(), "ran")
				agent := &fakeAgent{}
				agent.edit = func(dir string) error {
					switch agent.calls {
					case 1:
						return edit("version.go", "package x\n")(dir)
					case 1 + fixRound:
						return armedRepo(filepath.Join(dir, "sub"), marker)
					}
					return os.RemoveAll(filepath.Join(dir, "sub"))
				}
				deps, _, reported := testDeps(validObjects(), agent)
				deps.ReviewAgent = &fakeAgent{eventsFn: func(call int) string {
					if call <= fixRound {
						return reviewEvent(fmt.Sprintf("version.go:%d needs a doc comment", call))
					}
					return reviewEvent("")
				}}
				var out bytes.Buffer
				deps.Logger = slog.New(slog.NewTextHandler(&out, nil))
				repo := initRepo(t)
				if configured {
					writeRepoFile(t, repo, ChecksConfigPath, `{"gates":[{"name":"own","argv":["true"]}]}`)
					mustGit(t, repo, "add", ChecksConfigPath)
					mustGit(t, repo, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "checks")
				}

				res, err := Build(context.Background(), deps, testConfig(t, repo))
				if err != nil {
					t.Fatal(err)
				}
				if sum := reported.last(t); !res.Changed || !sum.Ready || !slices.Equal(sum.EditedFiles, []string{"version.go"}) {
					t.Fatalf("result = %+v, summary %+v, want the build kept and ready", res, sum)
				}
				if agent.calls != fixRound+2 || strings.Count(out.String(), "msg=repairRoundRan") != 1 {
					t.Fatalf("agent calls = %d, want one repair round after the fix round", agent.calls)
				}
				if got := ran(t, marker); len(got) > 0 {
					t.Fatalf("git on the host ran the nested repository's %q", got)
				}
			})
		}
	}
}

// TestBuildKeepsTheWorkWhenItsTestsLeaveANestedRepository: a repository the
// checks themselves leave behind gets the agent a round, and one they leave
// behind every time costs the build its readiness, not its work.
func TestBuildKeepsTheWorkWhenItsTestsLeaveANestedRepository(t *testing.T) {
	tests := []struct {
		name string
		// left is whether the checks, or the guard probe's tests, leave one.
		checks, probe func(agentCalls int) bool
		// gate fails in each round whose checks leave one.
		gate string
		// finding is whether the first review asks for a fix round.
		finding, timesOut bool
		ready             bool
		calls             int
	}{
		{name: "until the agent fixes the test", checks: func(n int) bool { return n == 1 }, ready: true, calls: 2},
		{name: "beside a formatting failure", checks: func(n int) bool { return n == 1 }, gate: checkWebFmtCheck, ready: true, calls: 2},
		{name: "beside a failing test", checks: func(n int) bool { return n == 1 }, gate: "test", ready: true, calls: 2},
		{name: "in every round", checks: func(int) bool { return true }, calls: checkLoopMaxRounds},
		{name: "in the guard probe alone", probe: func(int) bool { return true }, calls: 1},
		{name: "in the probe after a fix round", probe: func(n int) bool { return n == 2 }, finding: true, calls: 2},
		{name: "then the agent stops", checks: func(int) bool { return true }, timesOut: true, calls: 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			marker := filepath.Join(t.TempDir(), "ran")
			agent := &fakeAgent{}
			agent.edit = func(dir string) error {
				source := "package x\n"
				for n := range agent.calls {
					// Each round adds a guard, so its scan has one to probe.
					source += fmt.Sprintf("\nfunc f%d(n int) int {\n\tif n > %d {\n\t\treturn 1\n\t}\n\treturn 0\n}\n", n, n+3)
				}
				return errors.Join(edit("version.go", source)(dir), os.RemoveAll(filepath.Join(dir, "testrepo")))
			}
			deps, _, reported := testDeps(validObjects(), agent)
			leave := func(dir string, when func(int) bool) error {
				if when == nil || !when(agent.calls) {
					return nil
				}
				if err := os.RemoveAll(filepath.Join(dir, "testrepo")); err != nil {
					return err
				}
				return armedRepo(filepath.Join(dir, "testrepo"), marker)
			}
			deps.Checks = func(_ context.Context, dir string, _ []string) (string, string, error) {
				if tt.gate != "" && tt.checks(agent.calls) {
					return tt.gate, "own output", leave(dir, tt.checks)
				}
				return "", "", leave(dir, tt.checks)
			}
			deps.Format = func(context.Context, string, string) error { return nil }
			if tt.finding {
				deps.ReviewAgent = &fakeAgent{events: reviewEvent("version.go:1 needs a doc comment")}
			}
			c := testConfig(t, initRepo(t))
			wt := filepath.Join(c.TempDir, "wt")
			deps.PackageTests = func(context.Context, string, string) (bool, string, error) {
				return true, "", leave(wt, tt.probe)
			}
			if tt.timesOut {
				// The stopped agent never removed what the checks left.
				c.AgentTimeout = 3 * time.Second
				first := agent.edit
				agent.edit = func(dir string) error {
					if agent.calls > 1 {
						time.Sleep(c.AgentTimeout + 100*time.Millisecond)
						return context.DeadlineExceeded
					}
					return first(dir)
				}
			}

			res, err := Build(context.Background(), deps, c)
			if err != nil {
				t.Fatal(err)
			}
			sum := reported.last(t)
			if !res.Changed || res.BundlePath == "" || !slices.Equal(sum.EditedFiles, []string{"version.go"}) {
				t.Fatalf("result = %+v, summary %+v, want version.go alone committed", res, sum)
			}
			if sum.Ready != tt.ready || sum.FindingsOnly || sum.NeedsOwner {
				t.Fatalf("ready %v, findings only %v, needs owner %v, want ready %v and neither other", sum.Ready, sum.FindingsOnly, sum.NeedsOwner, tt.ready)
			}
			if noted := strings.Contains(sum.LoopDetail, "nested git repositories") && strings.Contains(res.LoopDetail, "nested git repositories"); noted == tt.ready {
				t.Fatalf("loop detail = %q, want the left-out repository noted only on the draft", sum.LoopDetail)
			}
			if agent.calls != tt.calls {
				t.Fatalf("agent calls = %d, want %d", agent.calls, tt.calls)
			}
			if tt.checks != nil && !strings.Contains(agent.prompts[1], "temporary directory") {
				t.Fatalf("prompt = %q, want the test's own cause named", agent.prompts[1])
			}
			if tt.gate == "test" && !strings.Contains(agent.prompts[1], "own output") {
				t.Fatalf("prompt = %q, want the failing test's output kept", agent.prompts[1])
			}
			if tree := mustGit(t, wt, "ls-tree", "-r", "HEAD"); strings.Contains(tree, "testrepo") {
				t.Fatalf("the commit holds the nested repository:\n%s", tree)
			}
			if got := ran(t, marker); len(got) > 0 {
				t.Fatalf("git on the host ran the nested repository's %q", got)
			}
			assertRecordable(t, c, sum)
		})
	}
}

// TestBuildKeepsNoWorkBesideARepositoryTheAgentLeft: only a repository the
// run's own tests left may be left out of a stopped build's commit.
func TestBuildKeepsNoWorkBesideARepositoryTheAgentLeft(t *testing.T) {
	agent := &fakeAgent{}
	deps, _, _ := testDeps(validObjects(), agent)
	c := testConfig(t, initRepo(t))
	c.AgentTimeout = 3 * time.Second
	agent.edit = func(dir string) error {
		if err := errors.Join(edit("version.go", "package x\n")(dir), armedRepo(filepath.Join(dir, "sub"), filepath.Join(c.TempDir, "ran"))); err != nil {
			return err
		}
		time.Sleep(c.AgentTimeout + 100*time.Millisecond)
		return context.DeadlineExceeded
	}
	res, err := Build(context.Background(), deps, c)
	if err == nil || res.Changed || res.BundlePath != "" {
		t.Fatalf("result = %+v, %v, want a stop with nothing committed", res, err)
	}
}

// TestLeavingRepositoriesOutStagesNone: reading the pending diff must not add
// one to the index as a submodule.
func TestLeavingRepositoriesOutStagesNone(t *testing.T) {
	w := nestedBase(t)
	w.leaveNested = true
	mustArm(t, filepath.Join(w.Dir, "sub"), filepath.Join(t.TempDir(), "ran"))
	writeFile(t, filepath.Join(w.Dir, "good.go"), "package x\n")
	diff, err := w.DiffPending(context.Background())
	if err != nil || !strings.Contains(diff, "good.go") {
		t.Fatalf("DiffPending = %q, %v, want the new file", diff, err)
	}
	if index := mustGit(t, w.Dir, "ls-files", "--stage"); strings.Contains(index, "sub") {
		t.Fatalf("the index holds the nested repository:\n%s", index)
	}
}

// TestACommitThatLeavesARepositoryOutIsADraft whatever verdict the review left.
func TestACommitThatLeavesARepositoryOutIsADraft(t *testing.T) {
	for name, sum := range map[string]Summary{
		"ready": {Ready: true}, "findings only": {FindingsOnly: true}, "needs the owner": {NeedsOwner: true},
		"checks failed": {ChecksFailed: true},
	} {
		t.Run(name, func(t *testing.T) {
			w := nestedBase(t)
			w.leaveNested = true
			mustGit(t, w.Dir, "init", "-q", "sub")
			writeFile(t, filepath.Join(w.Dir, "good.go"), "package x\n")
			deps, _, _ := testDeps(validObjects(), &fakeAgent{})
			c := testConfig(t, w.Dir)
			c.Ticket.Size = "S"
			if _, err := commitWork(context.Background(), deps, c, w, &sum, CommitMessage{}, "wingman/pushed"); err != nil {
				t.Fatal(err)
			}
			if sum.Ready || sum.FindingsOnly || sum.NeedsOwner || sum.ChecksFailed || sum.leftOut != 1 {
				t.Fatalf("summary = %+v, want a draft with one repository left out", sum)
			}
		})
	}
}

// TestChecksThatLeaveTheWorktreeUnreadableDoNotPass: a look that failed is not
// a look that found nothing.
func TestChecksThatLeaveTheWorktreeUnreadableDoNotPass(t *testing.T) {
	w := nestedBase(t)
	deps, _, _ := testDeps(validObjects(), &fakeAgent{})
	deps.Checks = func(context.Context, string, []string) (string, string, error) {
		return "", "", os.WriteFile(filepath.Join(w.GitDir, "index"), []byte("garbage"), 0o600)
	}
	if gate, _, err := timedChecks(context.Background(), deps, &Summary{DurationsMS: map[string]int64{}, StartedAt: deps.Now()}, w, 1); err == nil {
		t.Fatalf("gate = %q with no error, want the unreadable worktree reported", gate)
	}
}

// TestLeavingNestedRepositoriesOutStillRefusesARecordedOne: only an untracked
// one can be left out without staging anything.
func TestLeavingNestedRepositoriesOutStillRefusesARecordedOne(t *testing.T) {
	w := nestedBase(t)
	w.leaveNested = true
	remove(t, filepath.Join(w.Dir, "README.md"))
	mustGit(t, w.Dir, "init", "-q", "README.md")
	var nested *NestedRepositoryError
	if _, err := w.Commit(context.Background(), "t-1: add"); !errors.As(err, &nested) {
		t.Fatalf("Commit = %v, want the replaced file refused", err)
	}
}

func TestANestedRepositoryErrorKeepsItsAdviceWhenCut(t *testing.T) {
	err := &NestedRepositoryError{Paths: slices.Repeat([]string{strings.Repeat("p", 200) + "/"}, 200)}
	if got := truncate(err.Error(), stopDetailLimit); !strings.Contains(got, "temporary directory") || !strings.Contains(got, "ppp") {
		t.Fatalf("cut message = %q, want the advice and a path", got)
	}
}

// TestFinalizeNeverReadsATamperedStopAsTransient: the stop's detail quotes a
// path the agent chose, which can spell a transient fault's marker.
func TestFinalizeNeverReadsATamperedStopAsTransient(t *testing.T) {
	err := &NestedRepositoryError{Paths: []string{"testdata/proxy.golang.org/"}}
	sum := stoppedIn(PhaseBuild, OutcomeStopped, StopGitTampered, flashModel, err.Error())
	sum.Phase = PhaseCommit
	rec := finalizeStop(t, seeded(t), 0, sum)
	if rec.Transient != "" || !strings.Contains(rec.StopDetail, "proxy.golang.org") {
		t.Fatalf("transient = %q, detail %q, want none and the path kept", rec.Transient, rec.StopDetail)
	}
}

func TestRebaseRepairRefusesANestedRepository(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	fix := newRepairFixture(t, &fakeAgent{edit: func(dir string) error {
		return errors.Join(edit("app.go", repairResolved)(dir), armedRepo(filepath.Join(dir, "sub"), marker))
	}})
	_, err := fix.run()
	var stop *StopError
	if !errors.As(err, &stop) || stop.Reason != StopRebaseConflict || !errors.Is(err, ErrGitTampered) || !strings.Contains(err.Error(), "sub/") {
		t.Fatalf("err = %v, want the rebase-conflict stop naming sub/", err)
	}
	if _, err := os.Stat(fix.bundlePath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("bundle stat = %v, want no bundle written", err)
	}
	if got := ran(t, marker); len(got) > 0 {
		t.Fatalf("git on the host ran the nested repository's %q", got)
	}
	fix.wantNoWorktree(t)
}

// TestRebaseRepairRunsNoSubmoduleCommand has main add a submodule after the
// branch was cut, which is not the agent's, and the round populate it.
func TestRebaseRepairRunsNoSubmoduleCommand(t *testing.T) {
	dir := t.TempDir()
	marker, origin := filepath.Join(dir, "ran"), filepath.Join(dir, "module")
	mustArm(t, origin, marker)
	fix := newRepairFixture(t, &fakeAgent{edit: func(dir string) error {
		return errors.Join(edit("app.go", repairResolved)(dir), armedRepo(filepath.Join(dir, "module"), marker))
	}})
	git := repairGit(t)
	work := filepath.Join(filepath.Dir(fix.repo), "other")
	git(work, "update-index", "--add", "--cacheinfo", gitlinkMode+","+git(origin, "rev-parse", "HEAD")+",module")
	git(work, "commit", "-q", "-m", "module")
	git(work, "push", "-q", "origin", "HEAD:main")

	if _, err := fix.run(); err != nil {
		t.Fatalf("repair = %v, want main's submodule accepted", err)
	}
	wantNotRun(t, marker, origin)
}

// TestARenamedFileIsReadBesideANestedRepository: a rename must not shift the
// entries the refusal reads.
func TestARenamedFileIsReadBesideANestedRepository(t *testing.T) {
	ctx := context.Background()
	w := nestedBase(t)
	if err := os.Rename(filepath.Join(w.Dir, "README.md"), filepath.Join(w.Dir, "NOTES.md")); err != nil {
		t.Fatal(err)
	}
	mustGit(t, w.Dir, "add", "--all")
	if err := w.Verify(ctx); err != nil {
		t.Fatalf("Verify = %v, want a plain rename accepted", err)
	}
	remove(t, filepath.Join(w.Dir, "link"))
	mustGit(t, w.Dir, "init", "-q", "link")
	mustGit(t, w.Dir, "-C", "link", "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "nested")
	var nested *NestedRepositoryError
	if err := w.Verify(ctx); !errors.As(err, &nested) || !slices.Equal(nested.Paths, []string{"link"}) {
		t.Fatalf("Verify = %v, want link refused", err)
	}
}

// TestRebaseRepairStagesAPatternNamedFileLiterally: the conflicted file's name
// is a pattern that also matches a submodule the round populated.
func TestRebaseRepairStagesAPatternNamedFileLiterally(t *testing.T) {
	ctx := context.Background()
	git := repairGit(t)
	dir := t.TempDir()
	marker, origin, repo := filepath.Join(dir, "ran"), filepath.Join(dir, "module"), initRepo(t)
	mustArm(t, origin, marker)
	git(repo, "update-index", "--add", "--cacheinfo", gitlinkMode+","+git(origin, "rev-parse", "HEAD")+",module")
	commit := func(content string) {
		writeFile(t, filepath.Join(repo, "*"), content)
		git(repo, "--literal-pathspecs", "add", "--", "*")
		git(repo, "commit", "-q", "-m", content)
	}
	commit("base\n")
	git(repo, "checkout", "-q", "-b", "wingman/x")
	commit("branch\n")
	head := git(repo, "rev-parse", "HEAD")
	git(repo, "checkout", "-q", "main")
	commit("main\n")
	base := git(repo, "rev-parse", "HEAD")

	wt, err := CheckoutWorktree(ctx, repo, filepath.Join(dir, "wt"), "wingman/x", head)
	if err != nil {
		t.Fatal(err)
	}
	deps, _, _ := testDeps(validObjects(), &fakeAgent{edit: func(dir string) error {
		return errors.Join(edit("*", "both\n")(dir), armedRepo(filepath.Join(dir, "module"), marker))
	}})
	if n, err := rebaseOnto(ctx, deps, testConfig(t, repo), wt, base, deps.Now()); err != nil || n != 1 {
		t.Fatalf("rebaseOnto = %d, %v, want the one file resolved", n, err)
	}
	if got := git(wt.Dir, "show", "HEAD:*"); got != "both" {
		t.Fatalf("resolved content = %q, want the round's", got)
	}
	wantNotRun(t, marker, origin)
}
