package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alvintoh/forge-wingman/internal/providers"
	"github.com/alvintoh/forge-wingman/internal/runner"
)

const fixPushBranchName = "wingman/abc-12-100-1"

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=" + runner.CommitAuthorName, "-c", "user.email=" + runner.CommitAuthorEmail}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// pushSetup is a bare origin and a checkout at the expected head, with a bundle
// of one runner commit on it writing name.
type pushSetup struct {
	origin, work, bundle, expected, tip string
}

func newPushSetup(t *testing.T, name, body string) pushSetup {
	t.Helper()
	root := t.TempDir()
	s := pushSetup{origin: filepath.Join(root, "origin.git"), work: filepath.Join(root, "work")}
	gitIn(t, root, "init", "-q", "--bare", "-b", "main", s.origin)
	gitIn(t, root, "init", "-q", "-b", fixPushBranchName, s.work)
	write := func(name, body string) {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(s.work, name)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(s.work, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		gitIn(t, s.work, "add", name)
		gitIn(t, s.work, "commit", "-qm", name)
	}
	write("a.go", "x\n")
	s.expected = gitIn(t, s.work, "rev-parse", "HEAD")
	gitIn(t, s.work, "remote", "add", "origin", s.origin)
	gitIn(t, s.work, "push", "-q", "origin", fixPushBranchName)
	write(name, body)
	s.tip = gitIn(t, s.work, "rev-parse", "HEAD")
	s.bundle = filepath.Join(root, "fix.bundle")
	gitIn(t, s.work, "bundle", "create", s.bundle, "^"+s.expected, fixPushBranchName)
	gitIn(t, s.work, "reset", "-q", "--hard", s.expected)
	return s
}

func (s pushSetup) args() []string {
	return []string{"fix-push", "-pr", "7", "-branch", fixPushBranchName, "-expected", s.expected,
		"-bundle", s.bundle, "-repo", s.work}
}

// pullAt serves pull request 7 at ref and sha, and returns the env pointing at it.
func pullAt(t *testing.T, ref, sha string) func(string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"head": map[string]string{"ref": ref, "sha": sha}})
	}))
	t.Cleanup(srv.Close)
	return envFor(t, srv.URL)
}

func runFixPush(t *testing.T, getenv func(string) string, args []string) error {
	t.Helper()
	return run(context.Background(), slog.New(slog.NewTextHandler(io.Discard, nil)), args, getenv)
}

func TestFixPushPushesWithNoCloudProjectAndReportsIt(t *testing.T) {
	s := newPushSetup(t, "b.go", "x\n")
	getenv := pullAt(t, fixPushBranchName, s.expected)
	if err := runFixPush(t, getenv, s.args()); err != nil {
		t.Fatal(err)
	}
	if got := gitIn(t, s.origin, "rev-parse", "refs/heads/"+fixPushBranchName); got != s.tip {
		t.Fatalf("origin at %s, want %s", got, s.tip)
	}
	out := readOutput(t, getenv)
	for _, want := range []string{"pushed=true\n", "sha=" + s.tip + "\n", "reason=\n", "detail<<"} {
		if !strings.Contains(out, want) {
			t.Fatalf("outputs %q lack %q", out, want)
		}
	}
}

func TestFixPushRefusalFailsTheStepAfterWritingItsOutputs(t *testing.T) {
	s := newPushSetup(t, "b.go", "x\n")
	getenv := pullAt(t, "another", s.expected)
	err := runFixPush(t, getenv, s.args())
	if err == nil || exitCode(err) != 1 {
		t.Fatalf("err = %v, want a failed step", err)
	}
	if got := gitIn(t, s.origin, "rev-parse", "refs/heads/"+fixPushBranchName); got != s.expected {
		t.Fatalf("origin moved to %s", got)
	}
	out := readOutput(t, getenv)
	for _, want := range []string{"pushed=false\n", "sha=\n", "reason=wrong-branch\n", "another"} {
		if !strings.Contains(out, want) {
			t.Fatalf("outputs %q lack %q", out, want)
		}
	}
}

// githubWorkflowRefusalLine is GitHub's reason for refusing a GitHub App's
// push that changes a workflow file.
const githubWorkflowRefusalLine = "refusing to allow a GitHub App to create or update workflow `.github/workflows/ci.yml` without `workflows` permission"

// githubWorkflowHook makes origin refuse, as GitHub refuses a GitHub App
// lacking the workflows permission, any push that touches a workflow file.
func githubWorkflowHook(t *testing.T, origin string) {
	t.Helper()
	hook := "#!/bin/sh\n" +
		"while read old new ref; do\n" +
		"  if git diff --name-only \"$old\" \"$new\" | grep -q '^\\.github/workflows/'; then\n" +
		"    echo '" + githubWorkflowRefusalLine + "' >&2\n" +
		"    exit 1\n" +
		"  fi\n" +
		"done\n"
	if err := os.WriteFile(filepath.Join(origin, "hooks", "pre-receive"), []byte(hook), 0o700); err != nil {
		t.Fatal(err)
	}
}

func TestFixPushPushesAWorkflowChangeGitHubAccepts(t *testing.T) {
	s := newPushSetup(t, ".github/workflows/ci.yml", "on: push\n")
	getenv := pullAt(t, fixPushBranchName, s.expected)
	if err := runFixPush(t, getenv, s.args()); err != nil {
		t.Fatal(err)
	}
	if got := gitIn(t, s.origin, "rev-parse", "refs/heads/"+fixPushBranchName); got != s.tip {
		t.Fatalf("origin at %s, want %s", got, s.tip)
	}
}

func TestFixPushRefusesAWorkflowChangeGitHubRefuses(t *testing.T) {
	s := newPushSetup(t, ".github/workflows/ci.yml", "on: push\n")
	githubWorkflowHook(t, s.origin)
	getenv := pullAt(t, fixPushBranchName, s.expected)
	err := runFixPush(t, getenv, s.args())
	if err == nil || exitCode(err) != 1 {
		t.Fatalf("err = %v, want a failed step", err)
	}
	if got := gitIn(t, s.origin, "rev-parse", "refs/heads/"+fixPushBranchName); got != s.expected {
		t.Fatalf("origin moved to %s, want nothing pushed", got)
	}
	out := readOutput(t, getenv)
	for _, want := range []string{"pushed=false\n", "sha=\n", "reason=workflow-push-refused\n", githubWorkflowRefusalLine} {
		if !strings.Contains(out, want) {
			t.Fatalf("outputs %q lack %q", out, want)
		}
	}
}

func TestFixPushReportsAnotherHookRefusalAsAnError(t *testing.T) {
	s := newPushSetup(t, "b.go", "x\n")
	if err := os.WriteFile(filepath.Join(s.origin, "hooks", "pre-receive"), []byte("#!/bin/sh\necho 'protected branch' >&2\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	getenv := pullAt(t, fixPushBranchName, s.expected)
	if err := runFixPush(t, getenv, s.args()); err == nil {
		t.Fatal("fix-push succeeded against a refusing remote")
	}
	if out := readOutput(t, getenv); !strings.Contains(out, "reason=error\n") {
		t.Fatalf("outputs %q, want a plain error, not a workflow refusal", out)
	}
}

// A pull request that merged before the push stops the loop without failing the
// run: nothing is pushed, the reason stays empty so no wait is recorded, and the
// merge is named in the detail.
func TestFixPushStopsOnAMergedPullRequest(t *testing.T) {
	s := newPushSetup(t, "b.go", "x\n")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := openPull("t", "", s.expected, autoMergeEligibleLabel)
		body["merged"] = true
		_ = json.NewEncoder(w).Encode(body)
	}))
	t.Cleanup(srv.Close)
	getenv := envFor(t, srv.URL)
	if err := runFixPush(t, getenv, s.args()); err != nil {
		t.Fatalf("err = %v, want the merge to stop the step without failing it", err)
	}
	if got := gitIn(t, s.origin, "rev-parse", "refs/heads/"+fixPushBranchName); got != s.expected {
		t.Fatalf("origin moved to %s, want %s", got, s.expected)
	}
	out := readOutput(t, getenv)
	for _, want := range []string{"pushed=false\n", "sha=\n", "reason=\n", "merged: the pull request merged at " + s.expected} {
		if !strings.Contains(out, want) {
			t.Fatalf("outputs %q lack %q", out, want)
		}
	}
}

// A step that cannot write its outputs fails, so a result the workflow never read
// is not taken for a push or a refusal.
func TestFinishFixPushFailsWhenItCannotWriteItsOutputs(t *testing.T) {
	unwritable := filepath.Join(t.TempDir(), "missing", "output")
	refusal := func(reason runner.FixPushReason) error {
		return &runner.FixPushRefusal{Reason: reason, Detail: "the pull request merged at abc"}
	}
	cases := []struct {
		name string
		err  error
	}{
		{"a pushed step", nil},
		{"a refused push", refusal(runner.FixPushSecret)},
		{"a merged stop", refusal(runner.FixPushMerged)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := finishFixPush(quietLogger(), unwritable, "abc", c.err)
			if err == nil || !strings.Contains(err.Error(), "missing") {
				t.Fatalf("err = %v, want the failed write named", err)
			}
		})
	}
}

func TestFinishFixPushEndsTheLoopWithoutFailingWhenTheBranchMoved(t *testing.T) {
	for _, reason := range []runner.FixPushReason{runner.FixPushHeadMoved, runner.FixPushLeaseLost} {
		t.Run(string(reason), func(t *testing.T) {
			output := filepath.Join(t.TempDir(), "output")
			if err := finishFixPush(quietLogger(), output, "", &runner.FixPushRefusal{Reason: reason, Detail: "at abc"}); err != nil {
				t.Fatalf("err = %v, want a stop and not a failure", err)
			}
			raw, _ := os.ReadFile(output)
			for _, want := range []string{"pushed=false\n", "sha=\n", "reason=\n", runner.FixPushMovedNote + "at abc"} {
				if !strings.Contains(string(raw), want) {
					t.Fatalf("outputs %q lack %q", raw, want)
				}
			}
		})
	}
}

// A step with no $GITHUB_OUTPUT reports nothing and is not failed by it: outside
// Actions there is no file to write.
func TestFinishFixPushAcceptsNoOutputFile(t *testing.T) {
	if err := finishFixPush(quietLogger(), "", "abc", nil); err != nil {
		t.Fatalf("err = %v, want a pushed step with no output file to succeed", err)
	}
	if err := finishFixPush(quietLogger(), "", "abc", &runner.FixPushRefusal{Reason: runner.FixPushSecret, Detail: "a secret"}); err == nil {
		t.Fatal("a refused push with no output file was reported as a success")
	}
}

func TestFixPushNeedsAPullRequest(t *testing.T) {
	s := newPushSetup(t, "b.go", "x\n")
	getenv := pullAt(t, fixPushBranchName, s.expected)
	err := runFixPush(t, getenv, append(s.args()[:1], s.args()[3:]...))
	if err == nil || !strings.Contains(err.Error(), "needs -pr") {
		t.Fatalf("err = %v, want it to name -pr", err)
	}
	if out := readOutput(t, getenv); !strings.Contains(out, "reason=error\n") {
		t.Fatalf("outputs %q lack the error reason", out)
	}
}

func TestFixPushRefusesTheSecretsTheJobHolds(t *testing.T) {
	plan := providers.Plans()[0]
	s := newPushSetup(t, "b.go", "key = plan-key-value\n")
	getenv := pullAt(t, fixPushBranchName, s.expected)
	holding := func(k string) string {
		if k == providers.KeySecret(plan) {
			return "plan-key-value"
		}
		return getenv(k)
	}
	if err := runFixPush(t, holding, s.args()); err == nil {
		t.Fatal("a commit holding the job's secret was pushed")
	}
	if out := readOutput(t, getenv); !strings.Contains(out, "reason=secret\n") {
		t.Fatalf("outputs %q lack the secret reason", out)
	}
}

func TestFixPushRefusesTheJobsOwnGitHubToken(t *testing.T) {
	s := newPushSetup(t, "b.go", "token = gh-token\n")
	getenv := pullAt(t, fixPushBranchName, s.expected)
	if err := runFixPush(t, getenv, s.args()); err == nil {
		t.Fatal("a commit holding the job's GitHub token was pushed")
	}
	if out := readOutput(t, getenv); !strings.Contains(out, "reason=secret\n") {
		t.Fatalf("outputs %q lack the secret reason", out)
	}
}

func TestFixPushLogsWhenNoSecretValueIsSet(t *testing.T) {
	s := newPushSetup(t, "b.go", "x\n")
	getenv := pullAt(t, fixPushBranchName, s.expected)
	for _, tt := range []struct {
		name, token string
		wantLog     bool
	}{
		{"no token", "", true},
		{"a token", "gh-token", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var logs bytes.Buffer
			env := func(k string) string {
				if k == "GH_TOKEN" {
					return tt.token
				}
				return getenv(k)
			}
			_ = run(context.Background(), slog.New(slog.NewTextHandler(&logs, nil)), s.args(), env)
			if got := strings.Contains(logs.String(), "msg=fixPushSecretsUnset"); got != tt.wantLog {
				t.Fatalf("logged fixPushSecretsUnset = %v, want %v: %s", got, tt.wantLog, logs.String())
			}
		})
	}
}
