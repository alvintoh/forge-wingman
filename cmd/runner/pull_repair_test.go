package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alvintoh/forge-wingman/internal/runner"
)

// repairSetup is a checkout of main that conflicts with the pull request's branch at head, and a
// bundle of that branch replayed onto main.
type repairSetup struct {
	origin, work, head, bundle, tip string
}

func newRepairSetup(t *testing.T) repairSetup {
	t.Helper()
	root := t.TempDir()
	s := repairSetup{origin: filepath.Join(root, "origin.git"), work: filepath.Join(root, "work"), bundle: filepath.Join(root, "repaired.bundle")}
	gitIn(t, root, "init", "-q", "--bare", "-b", "main", s.origin)
	gitIn(t, root, "init", "-q", "-b", "main", s.work)
	commit := func(body string) string {
		if err := os.WriteFile(filepath.Join(s.work, "a.go"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		gitIn(t, s.work, "add", "a.go")
		gitIn(t, s.work, "commit", "-qm", body)
		return gitIn(t, s.work, "rev-parse", "HEAD")
	}
	base := commit("base\n")
	gitIn(t, s.work, "checkout", "-q", "-b", fixPushBranchName)
	s.head = commit("branch\n")
	gitIn(t, s.work, "remote", "add", "origin", s.origin)
	gitIn(t, s.work, "push", "-q", "origin", fixPushBranchName)
	gitIn(t, s.work, "checkout", "-q", "main")
	main := commit("main\n")
	gitIn(t, s.work, "checkout", "-q", "-B", fixPushBranchName, main)
	s.tip = commit("both\n")
	gitIn(t, s.work, "bundle", "create", s.bundle, "^"+base, fixPushBranchName)
	gitIn(t, s.work, "checkout", "-q", "main")
	return s
}

// repairPullAt serves pull request 7 as change leaves it, open and ready at head to begin with.
func repairPullAt(t *testing.T, head string, change func(map[string]any)) func(string) string {
	t.Helper()
	body := map[string]any{"state": "open", "draft": false, "base": map[string]any{"ref": "main"},
		"head": map[string]any{"ref": fixPushBranchName, "sha": head, "repo": map[string]any{"full_name": "o/r"}}}
	if change != nil {
		change(body)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _ = json.NewEncoder(w).Encode(body) }))
	t.Cleanup(srv.Close)
	return envFor(t, srv.URL)
}

func TestRepairPullHandsTheLaterJobsTheBranchAndItsHead(t *testing.T) {
	s := newRepairSetup(t)
	getenv, out := repairPullAt(t, s.head, nil), filepath.Join(t.TempDir(), "repair")
	if err := runFixPush(t, getenv, []string{"repair-pull", "-pr-url", "https://github.com/o/r/pull/7", "-out", out, "-repo", s.work}); err != nil {
		t.Fatal(err)
	}
	got := readOutput(t, getenv)
	for _, want := range []string{"conflict=true\n", "number=7\n", "branch=" + fixPushBranchName + "\n", "branch_run=100\n", "head=" + s.head + "\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("outputs %q lack %q", got, want)
		}
	}
	for _, name := range []string{"wingman.bundle", "main.bundle"} {
		if _, err := os.Stat(filepath.Join(out, name)); err != nil {
			t.Error(err)
		}
	}
}

func TestRepairPullSkipsOrRefusesWhatNeedsNoRepair(t *testing.T) {
	head := func(key string, value any) func(map[string]any) {
		return func(b map[string]any) { b["head"].(map[string]any)[key] = value }
	}
	for name, tt := range map[string]struct {
		url    string
		change func(map[string]any)
		// skipped is a run that ends well with nothing to do; anything else fails.
		skipped bool
	}{
		"closed":                         {change: func(b map[string]any) { b["state"] = "closed" }, skipped: true},
		"a draft":                        {change: func(b map[string]any) { b["draft"] = true }, skipped: true},
		"another repository's branch":    {change: head("repo", map[string]any{"full_name": "fork/r"})},
		"a branch whose repository went": {change: head("repo", nil)},
		"another base":                   {change: func(b map[string]any) { b["base"] = map[string]any{"ref": "release"} }},
		"a branch no run made":           {change: head("ref", "feat/x")},
		"another repository's address":   {url: "https://github.com/o/other/pull/7"},
		"no pull request recorded":       {url: " "},
	} {
		t.Run(name, func(t *testing.T) {
			s := newRepairSetup(t)
			getenv, url := repairPullAt(t, s.head, tt.change), tt.url
			if url == "" {
				url = "https://github.com/o/r/pull/7"
			}
			err := runFixPush(t, getenv, []string{"repair-pull", "-pr-url", url, "-out", t.TempDir(), "-repo", s.work})
			if (err == nil) != tt.skipped {
				t.Errorf("err = %v, want skipped %v", err, tt.skipped)
			}
			if out := readOutput(t, getenv); strings.Contains(out, "conflict=true") || tt.skipped != strings.Contains(out, "conflict=false\n") {
				t.Errorf("outputs = %q", out)
			}
		})
	}
}

func TestRepairPushPushesOnlyWhileThePullRequestIsReady(t *testing.T) {
	for name, tt := range map[string]struct {
		change func(map[string]any)
		pushed bool
	}{
		"ready":      {nil, true},
		"a draft":    {func(b map[string]any) { b["draft"] = true }, false},
		"closed":     {func(b map[string]any) { b["state"] = "closed" }, false},
		"merged":     {func(b map[string]any) { b["state"], b["merged"] = "closed", true }, false},
		"head moved": {func(b map[string]any) { b["head"].(map[string]any)["sha"] = strings.Repeat("a", 40) }, false},
	} {
		t.Run(name, func(t *testing.T) {
			s := newRepairSetup(t)
			getenv := repairPullAt(t, s.head, tt.change)
			// A pull request that no longer wants the repair is a stop, not a failure.
			if err := runFixPush(t, getenv, []string{"repair-push", "-pr", "7", "-branch", fixPushBranchName, "-expected", s.head, "-bundle", s.bundle, "-repo", s.work}); err != nil {
				t.Fatal(err)
			}
			want := s.head
			if tt.pushed {
				want = s.tip
			}
			if got := gitIn(t, s.origin, "rev-parse", "refs/heads/"+fixPushBranchName); got != want {
				t.Errorf("origin at %s, want %s", got, want)
			}
		})
	}
}

func TestRepairPushFailsOnARefusal(t *testing.T) {
	s := newRepairSetup(t)
	getenv := repairPullAt(t, s.head, func(b map[string]any) { b["head"].(map[string]any)["ref"] = "another" })
	err := runFixPush(t, getenv, []string{"repair-push", "-pr", "7", "-branch", fixPushBranchName, "-expected", s.head, "-bundle", s.bundle, "-repo", s.work})
	if err == nil || exitCode(err) != 1 || !strings.Contains(readOutput(t, getenv), "reason="+string(runner.FixPushWrongBranch)) {
		t.Errorf("err = %v, outputs %q, want a failed step that names its reason", err, readOutput(t, getenv))
	}
}
