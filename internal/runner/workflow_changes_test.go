package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func writeWorkflowFile(t *testing.T, dir, name, content string) {
	t.Helper()
	path := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func bodyWithDroppedWorkflows(t *testing.T, sum Summary) string {
	t.Helper()
	body, err := PRBody(repoTemplate(t), testTicket, "", "", testRunURL, "", false, "", nil, false, nil, false,
		nil, 0, nil, 0, 0, nil, 0, false, "", "", nil, false, ProtectedChange{}, nil, sum.WorkflowChangesNote()...)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func TestPRBodyQuotesEachDroppedWorkflowFileInItsOwnFence(t *testing.T) {
	body := bodyWithDroppedWorkflows(t, Summary{WorkflowFilesOmitted: 4, WorkflowChanges: []WorkflowChange{
		{Path: ".github/workflows/ci.yml", Lines: []string{"-on: push", "+  - run: echo ```", "+## Notes @someone"}},
		{Path: ".github/workflows/other.yml", Omitted: 7, Class: WorkflowSecrets}}})
	for _, want := range []string{
		"\n\n`.github/workflows/ci.yml`\n\n````diff\n-on: push\n+  - run: echo ```\n+## Notes @someone\n````\n",
		"\n\n`.github/workflows/other.yml`, class `secrets`\n\nat least 4 more files put back and not named here\n\n7 more lines omitted",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("body lacks %q:\n%s", want, body)
		}
	}
	for _, risk := range []string{"a pull request from a branch of this repository does not count as outside", "make a required check test less", "spotted only by a checkout or a common fetch command"} {
		if !strings.Contains(ordinaryNote, risk) {
			t.Fatalf("the note lacks %q", risk)
		}
	}
	for class, want := range map[WorkflowClass]bool{WorkflowOrdinary: true, WorkflowSecrets: false} {
		body := bodyWithDroppedWorkflows(t, Summary{WorkflowChanges: []WorkflowChange{{Path: ".github/workflows/ci.yml", Class: class}}})
		if got := strings.Contains(body, "It does not mean the edit is safe."); got != want {
			t.Fatalf("a body with class %s states the owner's risks: %t, want %t", class, got, want)
		}
	}
	if strings.Contains(bodyWithDroppedWorkflows(t, Summary{}), "Workflow changes dropped") {
		t.Fatal("body names dropped workflow changes for a run with none")
	}
}

func TestSummaryRoundTripsDroppedWorkflowChanges(t *testing.T) {
	s := validSummary()
	s.WorkflowChanges = []WorkflowChange{{Path: ".github/workflows/ci.yml", Lines: []string{"-old", "+new"}, Omitted: 3, Class: WorkflowTrigger}}
	raw, err := s.Encode()
	if err != nil {
		t.Fatal(err)
	}
	got, err := ParseSummary(raw, "1-1", testTicket, finalizeNow)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.WorkflowChanges, s.WorkflowChanges) {
		t.Fatalf("workflow changes = %+v, want %+v", got.WorkflowChanges, s.WorkflowChanges)
	}
}

func TestParseSummaryRejectsAMalformedWorkflowChange(t *testing.T) {
	tests := []struct {
		name string
		wc   WorkflowChange
	}{
		{"outside the workflows directory", WorkflowChange{Path: "ci.yml"}},
		{"a path that leaves the directory", WorkflowChange{Path: ".github/workflows/../../ci.yml"}},
		{"a path with a newline", WorkflowChange{Path: ".github/workflows/a\nb"}},
		{"an absolute path", WorkflowChange{Path: "/etc/passwd"}},
		{"a line with a newline", WorkflowChange{Path: ".github/workflows/ci.yml", Lines: []string{"+a\nb"}}},
		{"a class there is not", WorkflowChange{Path: ".github/workflows/ci.yml", Class: "fine"}},
		{"a negative omitted count", WorkflowChange{Path: ".github/workflows/ci.yml", Omitted: -1}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := validSummary()
			s.WorkflowChanges = []WorkflowChange{tt.wc}
			raw, err := s.Encode()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := ParseSummary(raw, "1-1", testTicket, finalizeNow); err == nil {
				t.Fatal("ParseSummary accepted a malformed dropped workflow change")
			}
		})
	}
}

// TestBuildDropsAReviewFixRoundsWorkflowChangeBeforeChecksAndReview: a fix
// round's workflow edit is put back before the gates and the re-review, while
// its code change stays.
func TestBuildDropsAReviewFixRoundsWorkflowChangeBeforeChecksAndReview(t *testing.T) {
	agent := &fakeAgent{}
	agent.edit = func(dir string) error {
		switch agent.calls {
		case 1:
			return edit("version.go", "package x\n")(dir)
		case 2:
			if err := os.MkdirAll(filepath.Join(dir, ".github", "workflows"), 0o700); err != nil {
				return err
			}
			if err := edit(".github/workflows/ci.yml", "on: push\n")(dir); err != nil {
				return err
			}
			return edit("version.go", "package y\n")(dir)
		}
		return nil
	}
	deps, _, reported := testDeps(validObjects(), agent)
	deps.ReviewAgent = &fakeAgent{eventsFn: func(call int) string {
		if call == 1 {
			return reviewEvent("the retry never bounds its attempts")
		}
		return reviewEvent("")
	}}
	checks := 0
	deps.Checks = func(_ context.Context, dir string, _ []string) (string, string, error) {
		checks++
		if checks >= 2 {
			if _, err := os.Stat(filepath.Join(dir, ".github/workflows/ci.yml")); !os.IsNotExist(err) {
				return "", "", errors.New("workflow file survived into the gates after the fix round")
			}
			got, err := os.ReadFile(filepath.Join(dir, "version.go"))
			if err != nil || string(got) != "package y\n" {
				return "", "", fmt.Errorf("fix edit missing before the gates: %q, %v", got, err)
			}
		}
		return "", "", nil
	}
	repo := initRepo(t)
	res, err := Build(context.Background(), deps, testConfig(t, repo))
	if err != nil {
		t.Fatal(err)
	}
	if !res.Changed || res.BundlePath == "" {
		t.Fatalf("result = %+v, want the build bundled", res)
	}
	if diff := mustGit(t, repo, "diff", "--name-only", "main", res.Branch, "--", workflowsDir); diff != "" {
		t.Fatalf("pushed branch differs under %s: %q", workflowsDir, diff)
	}
	sum := reported.last(t)
	if len(sum.WorkflowChanges) != 1 || sum.WorkflowChanges[0].Path != ".github/workflows/ci.yml" {
		t.Fatalf("dropped workflow changes = %+v, want the fix round's workflow file", sum.WorkflowChanges)
	}
}

// TestBuildDropsAWorkflowChangeAGateWroteAtCommit: a gate that writes a
// workflow file after the round's own drop is caught again at the commit.
func TestBuildDropsAWorkflowChangeAGateWroteAtCommit(t *testing.T) {
	deps, _, reported := testDeps(validObjects(), &fakeAgent{edit: edit("version.go", "package x\n")})
	once := false
	deps.Checks = func(_ context.Context, dir string, _ []string) (string, string, error) {
		if !once {
			once = true
			writeWorkflowFile(t, dir, ".github/workflows/ci.yml", "on: push\n")
		}
		return "", "", nil
	}
	repo := initRepo(t)
	res, err := Build(context.Background(), deps, testConfig(t, repo))
	if err != nil {
		t.Fatal(err)
	}
	if !res.Changed {
		t.Fatal("build did not bundle its code change")
	}
	if diff := mustGit(t, repo, "diff", "--name-only", "main", res.Branch, "--", workflowsDir); diff != "" {
		t.Fatalf("pushed branch differs under %s: %q", workflowsDir, diff)
	}
	sum := reported.last(t)
	if len(sum.WorkflowChanges) != 1 || sum.WorkflowChanges[0].Path != ".github/workflows/ci.yml" {
		t.Fatalf("dropped workflow changes = %+v, want the gate's workflow file", sum.WorkflowChanges)
	}
}

// TestBuildStopsOnAWorkflowChangeTheAgentCommitted: a workflow edit already in
// an agent commit is put back, and with nothing else changed the run stops.
func TestBuildStopsOnAWorkflowChangeTheAgentCommitted(t *testing.T) {
	agent := &fakeAgent{edit: func(dir string) error {
		writeWorkflowFile(t, dir, ".github/workflows/ci.yml", "on: push\n")
		cmd := exec.Command("git", "add", ".github")
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("git add: %v: %s", err, out)
		}
		cmd = exec.Command("git", "-c", "user.name=a", "-c", "user.email=a@a", "commit", "-qm", "workflow")
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("git commit: %v: %s", err, out)
		}
		return nil
	}}
	deps, _, reported := testDeps(validObjects(), agent)
	deps.Checks = func(context.Context, string, []string) (string, string, error) {
		t.Error("the gates ran on a run with nothing left")
		return "", "", nil
	}
	repo := initRepo(t)
	res, err := Build(context.Background(), deps, testConfig(t, repo))
	var stop *StopError
	if !errors.As(err, &stop) || stop.Reason != StopWorkflowChange {
		t.Fatalf("err = %v, want a workflow-change stop", err)
	}
	if res.Changed {
		t.Fatalf("result = %+v, want nothing bundled", res)
	}
	sum := reported.last(t)
	if sum.StopReason != StopWorkflowChange || sum.Phase != PhaseCommit {
		t.Fatalf("summary = %s/%s at %s, want workflow-change at commit", sum.Outcome, sum.StopReason, sum.Phase)
	}
	if len(sum.WorkflowChanges) != 1 || sum.WorkflowChanges[0].Path != ".github/workflows/ci.yml" {
		t.Fatalf("dropped workflow changes = %+v, want the committed workflow file", sum.WorkflowChanges)
	}
}

// workflowRepo is a repository whose base holds two workflow files, a file
// beside their directory and a directory a link can name.
func workflowRepo(t *testing.T) string {
	t.Helper()
	repo := initRepo(t)
	writeWorkflowFile(t, repo, ".github/workflows/ci.yml", "on: push\njobs:\n  a: 1\n")
	writeWorkflowFile(t, repo, ".github/workflows/deploy.yml", "on: push\n")
	writeWorkflowFile(t, repo, ".github/CODEOWNERS", "* @x\n")
	writeWorkflowFile(t, repo, "other/workflows/keep.yml", "keep\n")
	commitAll(t, repo, "workflows")
	return repo
}

func commitAll(t *testing.T, dir, subject string) {
	t.Helper()
	mustGit(t, dir, "add", "-A")
	mustGit(t, dir, "-c", "user.name=a", "-c", "user.email=a@example.com", "commit", "-qm", subject)
}

func TestDropWorkflowChangesPutsBackEveryShapeOfChange(t *testing.T) {
	const ci, deploy = ".github/workflows/ci.yml", ".github/workflows/deploy.yml"
	must := func(t *testing.T, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	nested := func(t *testing.T, dir string) {
		t.Helper()
		must(t, os.MkdirAll(dir, 0o700))
		mustGit(t, dir, "init", "-q")
		mustGit(t, dir, "-c", "user.name=a", "-c", "user.email=a@example.com", "commit", "-q", "--allow-empty", "-m", "x")
	}
	tests := []struct {
		name   string
		change func(t *testing.T, dir string)
		want   []WorkflowChange
		only   bool
	}{
		{"an edit", func(t *testing.T, dir string) {
			writeWorkflowFile(t, dir, ci, "on: push\njobs:\n  b: 2\n")
		}, []WorkflowChange{{Path: ci, Lines: []string{"-  a: 1", "+  b: 2"}}}, true},
		{"an edit that is staged", func(t *testing.T, dir string) {
			writeWorkflowFile(t, dir, deploy, "on: pull_request\n")
			mustGit(t, dir, "add", "-A")
		}, []WorkflowChange{{Path: deploy, Lines: []string{"-on: push", "+on: pull_request"}}}, true},
		{"an edit the agent committed", func(t *testing.T, dir string) {
			writeWorkflowFile(t, dir, deploy, "on: pull_request\n")
			commitAll(t, dir, "agent")
		}, []WorkflowChange{{Path: deploy, Lines: []string{"-on: push", "+on: pull_request"}}}, true},
		{"a move out of the directory", func(t *testing.T, dir string) {
			mustGit(t, dir, "mv", deploy, "deploy.yml")
		}, []WorkflowChange{{Path: deploy, Lines: []string{"-on: push"}}}, false},
		{"a move into the directory", func(t *testing.T, dir string) {
			mustGit(t, dir, "mv", "README.md", ".github/workflows/README.md")
		}, []WorkflowChange{{Path: ".github/workflows/README.md", Lines: []string{"+x"}}}, false},
		{"an added file git ignores", func(t *testing.T, dir string) {
			writeWorkflowFile(t, dir, ".github/workflows/.gitignore", "*\n")
			writeWorkflowFile(t, dir, ".github/workflows/sub/new.yml", "on: push\n")
		}, []WorkflowChange{{Path: ".github/workflows/.gitignore", Lines: []string{"+*"}},
			{Path: ".github/workflows/sub/new.yml", Lines: []string{"+on: push"}}}, true},
		{"a mode", func(t *testing.T, dir string) {
			must(t, os.Chmod(filepath.Join(dir, ci), 0o700)) //nolint:gosec // the executable bit is the change
		}, []WorkflowChange{{Path: ci, Lines: []string{"(no lines: an empty file, or its mode)"}}}, true},
		{"a file replaced by a link", func(t *testing.T, dir string) {
			must(t, os.Remove(filepath.Join(dir, deploy)))
			must(t, os.Symlink("../../README.md", filepath.Join(dir, deploy)))
		}, []WorkflowChange{{Path: deploy, Lines: []string{"-on: push", "+../../README.md"}}}, true},
		{"the directory replaced by a link", func(t *testing.T, dir string) {
			must(t, os.RemoveAll(filepath.Join(dir, workflowsDir)))
			must(t, os.Symlink("../other/workflows", filepath.Join(dir, workflowsDir)))
		}, []WorkflowChange{{Path: workflowsDir}, {Path: ci}, {Path: deploy}}, true},
		{"the parent replaced by a link", func(t *testing.T, dir string) {
			must(t, os.RemoveAll(filepath.Join(dir, ".github")))
			must(t, os.Symlink("other", filepath.Join(dir, ".github")))
		}, []WorkflowChange{{Path: ci}, {Path: deploy}}, false},
		{"an edit an added attribute calls binary", func(t *testing.T, dir string) {
			writeWorkflowFile(t, dir, deploy, "on: pull_request\n")
			writeWorkflowFile(t, dir, ".gitattributes", "*.yml binary\n")
		}, []WorkflowChange{{Path: deploy, Lines: []string{"-on: push", "+on: pull_request"}}}, false},
		{"a nested repository", func(t *testing.T, dir string) {
			nested(t, filepath.Join(dir, ".github/workflows/lib"))
		}, []WorkflowChange{{Path: ".github/workflows/lib", Lines: []string{"(a nested git repository)"}, Class: WorkflowFileShape}}, true},
		{"the directory replaced by a staged repository", func(t *testing.T, dir string) {
			must(t, os.RemoveAll(filepath.Join(dir, workflowsDir)))
			nested(t, filepath.Join(dir, workflowsDir))
			mustGit(t, dir, "-c", "advice.addEmbeddedRepo=false", "rm", "-rq", "--cached", workflowsDir)
			mustGit(t, dir, "-c", "advice.addEmbeddedRepo=false", "add", workflowsDir)
		}, []WorkflowChange{{Path: workflowsDir}, {Path: ci}, {Path: deploy}}, true},
		{"no workflow file", func(t *testing.T, dir string) {
			writeWorkflowFile(t, dir, ".github/workflows-old/ci.yml", "x\n")
		}, nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			wt := fixWorktree(t, workflowRepo(t))
			tt.change(t, wt.Dir)
			deps, _, _ := testDeps(validObjects(), &fakeAgent{})
			var sum Summary
			only, err := dropWorkflowChanges(t.Context(), deps, BuildConfig{}, wt, &sum)
			if err != nil {
				t.Fatal(err)
			}
			if only != tt.only {
				t.Fatalf("only = %v, want %v", only, tt.only)
			}
			if len(sum.WorkflowChanges) != len(tt.want) {
				t.Fatalf("dropped %+v, want %+v", sum.WorkflowChanges, tt.want)
			}
			for i, want := range tt.want {
				got := sum.WorkflowChanges[i]
				if got.Class == "" || want.Class != "" && got.Class != want.Class {
					t.Fatalf("class = %q, want %q", got.Class, want.Class)
				}
				if got.Path != want.Path || want.Lines != nil && !slices.Equal(got.Lines, want.Lines) {
					t.Fatalf("dropped %+v, want %+v", got, want)
				}
			}
			if left := mustGit(t, wt.Dir, "diff", wt.Base, "--", workflowsDir); left != "" {
				t.Fatalf("the working tree still differs from the base:\n%s", left)
			}
			if left := mustGit(t, wt.Dir, "diff", "--cached", wt.Base, "--", workflowsDir); left != "" {
				t.Fatalf("the index still differs from the base:\n%s", left)
			}
			if left := mustGit(t, wt.Dir, "ls-files", "--others", "--", workflowsDir); left != "" {
				t.Fatalf("untracked files left: %q", left)
			}
			if _, err := os.Stat(filepath.Join(wt.Dir, "other/workflows/keep.yml")); err != nil {
				t.Fatalf("the restore reached through a link: %v", err)
			}
		})
	}
}

// TestBuildDropsAWorkflowChangeAfterEveryAgentRound takes the pre-open loop
// through all four kinds of agent round, each making the same workflow edit.
func TestBuildDropsAWorkflowChangeAfterEveryAgentRound(t *testing.T) {
	agent := &fakeAgent{events: `{"type":"step_finish","sessionID":"ses_1","part":{"tokens":{}}}` + "\n"}
	agent.edit = func(dir string) error {
		writeWorkflowFile(t, dir, ".github/workflows/ci.yml", "on: push\n")
		return edit("version.go", fmt.Sprintf("package x%d\n", agent.calls))(dir)
	}
	deps, _, reported := testDeps(validObjects(), agent)
	deps.ReviewAgent = &fakeAgent{eventsFn: func(call int) string {
		if call == 1 {
			return reviewEvent("the retry never bounds its attempts")
		}
		return reviewEvent("")
	}}
	checked := map[int]bool{}
	deps.Checks = func(_ context.Context, dir string, _ []string) (string, string, error) {
		checked[agent.calls] = true
		if _, err := os.Lstat(filepath.Join(dir, workflowsDir)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the gates after agent round %d saw its workflow file", agent.calls)
		}
		if agent.calls == 1 || agent.calls == 3 {
			return checkVet, "does not compile", nil
		}
		return "", "", nil
	}
	if _, err := Build(t.Context(), deps, testConfig(t, initRepo(t))); err != nil {
		t.Fatal(err)
	}
	if agent.calls != 4 || len(checked) != 4 {
		t.Fatalf("%d agent rounds, gates after %v, want build, rebuild, fix and repair rounds each checked", agent.calls, checked)
	}
	want := []WorkflowChange{{Path: ".github/workflows/ci.yml", Lines: []string{"+on: push"}, Class: WorkflowFileShape}}
	if got := reported.last(t).WorkflowChanges; !reflect.DeepEqual(got, want) {
		t.Fatalf("dropped %+v, want the repeated edit named once: %+v", got, want)
	}
}

// TestBuildStopsWhenALaterRoundLeavesOnlyAWorkflowChange: each kind of later
// round undoes the code the build made, so no gate or review follows it.
func TestBuildStopsWhenALaterRoundLeavesOnlyAWorkflowChange(t *testing.T) {
	for _, last := range []int{2, 3, 4} {
		t.Run(fmt.Sprintf("agent round %d", last), func(t *testing.T) {
			agent := &fakeAgent{events: `{"type":"step_finish","sessionID":"ses_1","part":{"tokens":{}}}` + "\n"}
			agent.edit = func(dir string) error {
				if agent.calls == last {
					writeWorkflowFile(t, dir, ".github/workflows/ci.yml", "on: push\n")
					return os.Remove(filepath.Join(dir, "version.go"))
				}
				return edit("version.go", fmt.Sprintf("package x%d\n", agent.calls))(dir)
			}
			deps, _, reported := testDeps(validObjects(), agent)
			review := &fakeAgent{events: reviewEvent("the retry never bounds its attempts")}
			deps.ReviewAgent = review
			reviews := 0
			deps.Checks = func(context.Context, string, []string) (string, string, error) {
				if agent.calls == last {
					t.Error("the gates ran on a run with nothing left")
				}
				reviews = review.calls
				if agent.calls == 1 || agent.calls == 3 {
					return checkVet, "does not compile", nil
				}
				return "", "", nil
			}
			_, err := Build(t.Context(), deps, testConfig(t, initRepo(t)))
			var stop *StopError
			if !errors.As(err, &stop) || stop.Reason != StopWorkflowChange {
				t.Fatalf("err = %v, want a workflow-change stop", err)
			}
			if sum := reported.last(t); sum.StopReason != StopWorkflowChange || sum.Phase != PhaseCommit {
				t.Fatalf("summary = %s at %s, want workflow-change at the commit", sum.StopReason, sum.Phase)
			}
			if agent.calls != last || last == 4 && review.calls != reviews {
				t.Fatalf("%d agent rounds and %d reviews, want none after round %d", agent.calls, review.calls, last)
			}
		})
	}
}

// TestBuildStopsWhenACommitTouchesAWorkflow: a run whose own commits carry a
// workflow edit beside code is stopped, even where a later one undid the edit,
// and a file those commits delete is no obstacle.
func TestBuildStopsWhenACommitTouchesAWorkflow(t *testing.T) {
	tests := []struct {
		name  string
		undo  bool
		merge bool
	}{{"an edit still there", false, false}, {"an edit the agent undid", true, false}, {"an edit undone inside a merge", true, true}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			agent := &fakeAgent{edit: func(dir string) error {
				branch := strings.TrimSpace(mustGit(t, dir, "branch", "--show-current"))
				if tt.merge {
					mustGit(t, dir, "checkout", "-qb", "side")
				}
				writeWorkflowFile(t, dir, ".github/workflows/ci.yml", "on: push\n")
				mustGit(t, dir, "mv", "README.md", "moved.md")
				commitAll(t, dir, "agent")
				if tt.undo {
					mustGit(t, dir, "rm", "-q", ".github/workflows/ci.yml")
					commitAll(t, dir, "undo")
				}
				if tt.merge {
					mustGit(t, dir, "checkout", "-q", branch)
					mustGit(t, dir, "-c", "user.name=a", "-c", "user.email=a@example.com", "merge", "-q", "--no-ff", "-m", "merge", "side")
				}
				return nil
			}}
			deps, _, _ := testDeps(validObjects(), agent)
			res, err := Build(t.Context(), deps, testConfig(t, initRepo(t)))
			var stop *StopError
			if !errors.As(err, &stop) || stop.Reason != StopWorkflowChange || !strings.Contains(err.Error(), "ci.yml") {
				t.Fatalf("err = %v, want a workflow-change stop naming the file", err)
			}
			if res.Changed || res.BundlePath != "" {
				t.Fatalf("result = %+v, want nothing bundled", res)
			}
		})
	}
}

// TestTheCommitCheckSeesAWorkflowEditAMergeCarried: the merge matches its second
// parent, so history simplification would leave it out.
func TestTheCommitCheckSeesAWorkflowEditAMergeCarried(t *testing.T) {
	const ci = ".github/workflows/ci.yml"
	repo := initRepo(t)
	writeWorkflowFile(t, repo, ci, "on: push\n")
	commitAll(t, repo, "old")
	writeWorkflowFile(t, repo, ci, "on: pull_request\n")
	commitAll(t, repo, "new")
	wt := fixWorktree(t, repo)
	merge := strings.TrimSpace(mustGit(t, wt.Dir, "-c", "user.name=a", "-c", "user.email=a@example.com",
		"commit-tree", "HEAD~1^{tree}", "-p", "HEAD", "-p", "HEAD~1", "-m", "merge"))
	mustGit(t, wt.Dir, "reset", "-q", "--hard", merge)
	var stop *StopError
	if err := wt.verifyWorkflows(t.Context(), nil); !errors.As(err, &stop) || stop.Reason != StopWorkflowChange {
		t.Fatalf("err = %v, want a workflow-change stop", err)
	}
}

// TestTheCommitIsCheckedForWorkflowChanges: a .gitattributes the agent adds makes
// git rewrite a workflow file's line endings as it is staged, after it was put back.
func TestTheCommitIsCheckedForWorkflowChanges(t *testing.T) {
	repo := initRepo(t)
	writeWorkflowFile(t, repo, ".github/workflows/ci.yml", "on: push\r\n")
	commitAll(t, repo, "crlf")
	agent := &fakeAgent{events: fixEvents(""), edit: edit(".gitattributes", "*.yml text\n")}
	stopped := func(t *testing.T, err error) {
		t.Helper()
		var stop *StopError
		if !errors.As(err, &stop) || stop.Reason != StopWorkflowChange || !strings.Contains(err.Error(), "commits change") {
			t.Fatalf("err = %v, want the commit refused for its workflow change", err)
		}
	}
	t.Run("build", func(t *testing.T) {
		deps, _, _ := testDeps(validObjects(), agent)
		res, err := Build(t.Context(), deps, testConfig(t, repo))
		stopped(t, err)
		if res.Changed || res.BundlePath != "" {
			t.Fatalf("result = %+v, want nothing bundled", res)
		}
	})
	t.Run("fix round", func(t *testing.T) {
		deps, _, _ := testDeps(validObjects(), agent)
		wt := fixWorktree(t, repo)
		seams := &fixSeams{t: t, blocks: []string{""}}
		_, err := RunFixRounds(t.Context(), deps, testConfig(t, repo), wt, fixLoop(t, wt, seams, findingRetry, 0))
		stopped(t, err)
		if len(seams.pushed) != 0 {
			t.Fatalf("pushed %q, want nothing", seams.pushed)
		}
	})
}

func TestDroppedWorkflowLinesCarryNoSecretOrControlCharacter(t *testing.T) {
	const secret = "sk-0123456789"
	wt := fixWorktree(t, initRepo(t))
	writeWorkflowFile(t, wt.Dir, ".github/workflows/ci.yml",
		strings.Repeat("k", maxDriftLineBytes-5)+secret+"\nkey: "+secret+"\n\ta\x1b[31m\u202eb\r\n")
	deps, _, _ := testDeps(validObjects(), &fakeAgent{})
	var sum Summary
	if _, err := dropWorkflowChanges(t.Context(), deps, BuildConfig{Secrets: []string{secret}}, wt, &sum); err != nil {
		t.Fatal(err)
	}
	got := sum.WorkflowChanges[0].Lines
	if strings.Contains(strings.Join(got, "\n"), "sk-") {
		t.Fatalf("lines carry part of a secret: %q", got)
	}
	if want := []string{"+key: " + redactedMarker, "+ a [31m b"}; !slices.Equal(got[1:], want) {
		t.Fatalf("lines = %q, want %q", got[1:], want)
	}
}

func TestDroppedWorkflowPathsCarryNoSecret(t *testing.T) {
	const secret = "sk-0123456789"
	wt := fixWorktree(t, initRepo(t))
	writeWorkflowFile(t, wt.Dir, ".github/workflows/a-"+secret+".yml", "on: push\n")
	lib := filepath.Join(wt.Dir, ".github/workflows/lib-"+secret)
	if err := os.MkdirAll(lib, 0o700); err != nil {
		t.Fatal(err)
	}
	mustGit(t, lib, "init", "-q")
	mustGit(t, lib, "-c", "user.name=a", "-c", "user.email=a@example.com", "commit", "-q", "--allow-empty", "-m", "x")
	deps, _, _ := testDeps(validObjects(), &fakeAgent{})
	var logged bytes.Buffer
	deps.Logger = slog.New(slog.NewJSONHandler(&logged, nil))
	sum := validSummary()
	if _, err := dropWorkflowChanges(t.Context(), deps, BuildConfig{Secrets: []string{secret}}, wt, &sum); err != nil {
		t.Fatal(err)
	}
	want := []string{".github/workflows/lib-" + redactedMarker, ".github/workflows/a-" + redactedMarker + ".yml"}
	if got := workflowPaths(sum.WorkflowChanges); !slices.Equal(got, want) {
		t.Fatalf("paths = %q, want %q", got, want)
	}
	if !strings.Contains(logged.String(), redactedMarker) || strings.Contains(logged.String(), secret) {
		t.Fatalf("log = %s, want the paths without the secret", logged.String())
	}
	raw, err := sum.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParseSummary(raw, "1-1", testTicket, finalizeNow); err != nil {
		t.Fatalf("the redacted paths are refused: %v", err)
	}

	writeWorkflowFile(t, wt.Dir, ".github/workflows/"+secret+".yml", "on: push\n")
	commitAll(t, wt.Dir, "agent")
	if err := wt.verifyWorkflows(t.Context(), []string{secret}); err == nil || strings.Contains(err.Error(), secret) {
		t.Fatalf("err = %v, want a stop without the secret", err)
	}
}

// TestSummaryCountsTheDroppedWorkflowFilesItDoesNotName: files past the cap are
// counted once however many rounds drop them again.
func TestSummaryCountsTheDroppedWorkflowFilesItDoesNotName(t *testing.T) {
	const over = 3
	wt := fixWorktree(t, initRepo(t))
	deps, _, _ := testDeps(validObjects(), &fakeAgent{})
	sum := validSummary()
	for range 2 {
		for i := range maxWorkflowChanges + over {
			writeWorkflowFile(t, wt.Dir, fmt.Sprintf(".github/workflows/%03d.yml", i), "on: push\n")
		}
		if _, err := dropWorkflowChanges(t.Context(), deps, BuildConfig{}, wt, &sum); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := sum.Encode()
	if err != nil {
		t.Fatal(err)
	}
	got, err := ParseSummary(raw, "1-1", testTicket, finalizeNow)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.WorkflowChanges) != maxWorkflowChanges || got.WorkflowFilesOmitted != over {
		t.Fatalf("%d files named and %d counted, want %d and %d", len(got.WorkflowChanges), got.WorkflowFilesOmitted, maxWorkflowChanges, over)
	}
	if note := strings.Join(got.WorkflowChangesNote(), "\n"); !strings.Contains(note, "3 more files put back") {
		t.Fatalf("note lacks the count:\n%s", note)
	}
	got.WorkflowFilesOmitted = -1
	if raw, err = got.Encode(); err != nil {
		t.Fatal(err)
	}
	if _, err := ParseSummary(raw, "1-1", testTicket, finalizeNow); err == nil {
		t.Fatal("ParseSummary accepted a negative count")
	}
}

func TestSummaryBoundsTheDroppedWorkflowLinesAndCountsTheRest(t *testing.T) {
	var sum Summary
	short := slices.Repeat([]string{"+a"}, maxWorkflowLines-1)
	sum.addWorkflowChanges([]WorkflowChange{{Path: ".github/workflows/a.yml", Lines: short}})
	sum.addWorkflowChanges([]WorkflowChange{{Path: ".github/workflows/b.yml", Lines: []string{"+1", "+2", "+3"}}})
	sum.addWorkflowChanges([]WorkflowChange{{Path: ".github/workflows/b.yml", Lines: []string{"+1", "+2", "+3"}}})
	want := []WorkflowChange{{Path: ".github/workflows/a.yml", Lines: short},
		{Path: ".github/workflows/b.yml", Lines: []string{"+1"}, Omitted: 2}}
	if !reflect.DeepEqual(sum.WorkflowChanges, want) {
		t.Fatalf("changes = %+v, want %+v", sum.WorkflowChanges, want)
	}
	sum.addWorkflowChanges([]WorkflowChange{{Path: ".github/workflows/b.yml", Lines: []string{"+4"}}})
	sum.addWorkflowChanges([]WorkflowChange{{Path: ".github/workflows/b.yml", Lines: []string{"+1", "+2"}}})
	if got := sum.WorkflowChanges[1]; got.Omitted != 5 {
		t.Fatalf("change = %+v, want each different edit counted too", got)
	}

	long := capWorkflowLines([]WorkflowChange{{Path: ".github/workflows/a.yml",
		Lines: slices.Repeat([]string{"+" + strings.Repeat("z", maxDriftLineBytes*2)}, maxWorkflowLines)}})
	if size := len(strings.Join(long[0].Lines, "\n")); size > maxWorkflowLinesBytes || long[0].Omitted == 0 {
		t.Fatalf("lines take %d bytes with %d omitted, want at most %d", size, long[0].Omitted, maxWorkflowLinesBytes)
	}
}

// TestSummaryLimitsDroppedWorkflowChangesItIsHanded: the writer and the reader
// each hold the limits, whatever built the summary they are given.
func TestSummaryLimitsDroppedWorkflowChangesItIsHanded(t *testing.T) {
	const over = 3
	s := validSummary()
	s.WorkflowChanges = []WorkflowChange{{Path: ".github/workflows/ci.yml", Lines: slices.Repeat([]string{"+a"}, maxWorkflowLines+over)}}
	want := []WorkflowChange{{Path: ".github/workflows/ci.yml", Lines: slices.Repeat([]string{"+a"}, maxWorkflowLines), Omitted: over}}
	encoded, err := s.Encode()
	if err != nil {
		t.Fatal(err)
	}
	var written Summary
	if err := json.Unmarshal([]byte(encoded), &written); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(written.WorkflowChanges, want) {
		t.Fatalf("written %+v, want %+v", written.WorkflowChanges, want)
	}
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	read, err := ParseSummary(string(raw), "1-1", testTicket, finalizeNow)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(read.WorkflowChanges, want) {
		t.Fatalf("read %+v, want %+v", read.WorkflowChanges, want)
	}

	s.WorkflowChanges = slices.Repeat([]WorkflowChange{{Path: ".github/workflows/ci.yml"}}, maxWorkflowChanges+1)
	if raw, err = json.Marshal(s); err != nil {
		t.Fatal(err)
	}
	if _, err := ParseSummary(string(raw), "1-1", testTicket, finalizeNow); err == nil {
		t.Fatal("ParseSummary accepted more dropped files than a run reports")
	}
}

func TestSummaryKeepsDroppedWorkflowPathsWhenItMustShrink(t *testing.T) {
	s := validSummary()
	s.setReviewFindings(slices.Repeat([]ReviewFinding{{Finding: strings.Repeat("<", maxFindingBytes)}}, maxReviewFindings/2))
	s.WorkflowChanges = []WorkflowChange{{Path: ".github/workflows/ci.yml",
		Lines: slices.Repeat([]string{"+" + strings.Repeat("<", 150)}, maxWorkflowLines)}}
	raw, err := s.Encode()
	if err != nil {
		t.Fatal(err)
	}
	got, err := ParseSummary(raw, "1-1", testTicket, finalizeNow)
	if err != nil {
		t.Fatal(err)
	}
	want := []WorkflowChange{{Path: ".github/workflows/ci.yml", Omitted: maxWorkflowLines}}
	if !reflect.DeepEqual(got.WorkflowChanges, want) || len(got.ReviewFindings) != maxReviewFindings/2 {
		t.Fatalf("changes = %+v with %d findings, want the lines given up first and counted", got.WorkflowChanges, len(got.ReviewFindings))
	}
}

// TestDroppedWorkflowChangesNameTheirClass drops edits git lists in every form:
// changed, added, removed, linked, given a mode, and past what a summary names.
func TestDroppedWorkflowChangesNameTheirClass(t *testing.T) {
	repo := initRepo(t)
	for _, name := range []string{"added-to", "guarded", "linked", "mode", "removed", "signed"} {
		writeWorkflowFile(t, repo, workflowsDir+"/"+name+".yml", classBase)
	}
	commitAll(t, repo, "workflows")
	wt := fixWorktree(t, repo)
	at := func(name string) string { return filepath.Join(wt.Dir, workflowsDir, name+".yml") }
	writeWorkflowFile(t, wt.Dir, workflowsDir+"/added-to.yml", edited(t, lastGoStep, lastGoStep+"      - run: echo more\n"))
	writeWorkflowFile(t, wt.Dir, workflowsDir+"/guarded.yml", edited(t, "echo done", "echo ok"))
	writeWorkflowFile(t, wt.Dir, workflowsDir+"/signed.yml", edited(t, "contents: read", "id-token: write"))
	writeWorkflowFile(t, wt.Dir, workflowsDir+"/new.yml", classBase)
	for _, err := range []error{
		os.Chmod(at("mode"), 0o700), //nolint:gosec // the executable bit is the change
		os.Remove(at("removed")), os.Remove(at("linked")), os.Symlink("signed.yml", at("linked")),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	for i := range maxWorkflowChanges {
		writeWorkflowFile(t, wt.Dir, fmt.Sprintf("%s/z%02d.yml", workflowsDir, i), classBase)
	}
	changes, err := wt.workflowChanges(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]WorkflowClass{}
	for _, c := range changes {
		got[strings.TrimSuffix(filepath.Base(c.Path), ".yml")] = c.Class
	}
	for name, want := range map[string]WorkflowClass{
		"added-to": WorkflowOrdinary, "guarded": WorkflowRequiredCheck, "signed": WorkflowCloudSignIn, "new": WorkflowFileShape,
		"mode": WorkflowFileShape, "removed": WorkflowFileShape, "linked": WorkflowFileShape,
		"z00": WorkflowFileShape, "z19": WorkflowUnclassified,
	} {
		if got[name] != want {
			t.Errorf("%s: class = %q, want %q", name, got[name], want)
		}
	}
}

// TestALaterRoundsClassNeverHidesAnEarlierOne: a summary names the most serious
// class any round's edit of the file had, a repeat of the same lines included.
func TestALaterRoundsClassNeverHidesAnEarlierOne(t *testing.T) {
	const p = ".github/workflows/ci.yml"
	for _, tt := range []struct {
		first, later, want WorkflowClass
	}{
		{WorkflowPermissions, WorkflowOrdinary, WorkflowPermissions},
		{WorkflowOrdinary, WorkflowSecrets, WorkflowSecrets},
		{WorkflowOrdinary, WorkflowUnclassified, WorkflowUnclassified},
	} {
		var sum Summary
		sum.addWorkflowChanges([]WorkflowChange{{Path: p, Lines: []string{"+a"}, Class: tt.first}})
		sum.addWorkflowChanges([]WorkflowChange{{Path: p, Lines: []string{"+a"}, Class: tt.later}})
		if got := sum.WorkflowChanges[0].Class; got != tt.want {
			t.Errorf("%s then %s: class = %q, want %q", tt.first, tt.later, got, tt.want)
		}
	}
	committed := (&committedWorkflowsError{paths: []string{p}}).changes()
	if committed[0].Class != WorkflowUnclassified {
		t.Errorf("class = %q for a file read only by name, want %q", committed[0].Class, WorkflowUnclassified)
	}
}
