package main

import (
	"encoding/json"
	"io"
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

// repairPullAt serves pull request 7 as change leaves it, open and ready at head to begin with,
// and takes the comments left on it into said, which a nil one refuses.
func repairPullAt(t *testing.T, head string, change func(map[string]any), said *[]string) func(string) string {
	t.Helper()
	body := map[string]any{"state": "open", "draft": false, "base": map[string]any{"ref": "main"},
		"head": map[string]any{"ref": fixPushBranchName, "sha": head, "repo": map[string]any{"full_name": "o/r"}}}
	if change != nil {
		change(body)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/o/r/pulls/7":
			_ = json.NewEncoder(w).Encode(body)
		case r.Method == http.MethodPost && r.URL.Path == "/repos/o/r/issues/7/comments" && said != nil:
			var c struct{ Body string }
			_ = json.NewDecoder(r.Body).Decode(&c)
			*said = append(*said, c.Body)
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte("{}"))
		default:
			http.Error(w, "no", http.StatusForbidden)
		}
	}))
	t.Cleanup(srv.Close)
	return envFor(t, srv.URL)
}

func TestRepairPullHandsTheLaterJobsTheBranchAndItsHead(t *testing.T) {
	s := newRepairSetup(t)
	getenv, out := repairPullAt(t, s.head, nil, nil), filepath.Join(t.TempDir(), "repair")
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
			getenv, url := repairPullAt(t, s.head, tt.change, nil), tt.url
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
		"ready":        {nil, true},
		"a draft":      {func(b map[string]any) { b["draft"] = true }, false},
		"closed":       {func(b map[string]any) { b["state"] = "closed" }, false},
		"merged":       {func(b map[string]any) { b["state"], b["merged"] = "closed", true }, false},
		"another base": {func(b map[string]any) { b["base"] = map[string]any{"ref": "release"} }, false},
		"head moved":   {func(b map[string]any) { b["head"].(map[string]any)["sha"] = strings.Repeat("a", 40) }, false},
	} {
		t.Run(name, func(t *testing.T) {
			s := newRepairSetup(t)
			var said []string
			getenv := repairPullAt(t, s.head, tt.change, &said)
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
			if tt.pushed != (len(said) == 1 && strings.Contains(said[0], "An agent resolved a conflict") && strings.Contains(said[0], "`a.go`")) || len(said) > 1 {
				t.Errorf("comments = %q, want the resolution told only once it is pushed", said)
			}
		})
	}
}

func TestRepairPushFailsOnARefusal(t *testing.T) {
	for want, change := range map[runner.FixPushReason]func(map[string]any){
		runner.FixPushWrongBranch: func(b map[string]any) { b["head"].(map[string]any)["ref"] = "another" },
		runner.FixPushAutoMerge:   func(b map[string]any) { b["auto_merge"] = map[string]any{"merge_method": "squash"} },
	} {
		s := newRepairSetup(t)
		getenv := repairPullAt(t, s.head, change, nil)
		err := runFixPush(t, getenv, []string{"repair-push", "-pr", "7", "-branch", fixPushBranchName, "-expected", s.head, "-bundle", s.bundle, "-repo", s.work})
		if err == nil || exitCode(err) != 1 || !strings.Contains(readOutput(t, getenv), "reason="+string(want)) {
			t.Errorf("err = %v, outputs %q, want a failed step that names %s", err, readOutput(t, getenv), want)
		}
		if got := gitIn(t, s.origin, "rev-parse", "refs/heads/"+fixPushBranchName); got != s.head {
			t.Errorf("origin moved to %s", got)
		}
	}
}

func TestRepairPushFailsWhenItCannotSayWhatItResolved(t *testing.T) {
	s := newRepairSetup(t)
	getenv := repairPullAt(t, s.head, nil, nil)
	err := runFixPush(t, getenv, []string{"repair-push", "-pr", "7", "-branch", fixPushBranchName, "-expected", s.head, "-bundle", s.bundle, "-repo", s.work})
	if err == nil || !strings.Contains(readOutput(t, getenv), "pushed=true") {
		t.Errorf("err = %v, outputs %q, want a failed step after the push", err, readOutput(t, getenv))
	}
}

// The poll reads the refusal from the annotation this line makes.
func TestRepairPullAnnotatesItsRefusal(t *testing.T) {
	s := newRepairSetup(t)
	gitIn(t, s.work, "checkout", "-q", "--detach", s.head)
	gitIn(t, s.work, "-c", "user.name=octocat", "-c", "user.email=octocat@example.com", "commit", "-q", "--allow-empty", "-m", "by hand")
	head := gitIn(t, s.work, "rev-parse", "HEAD")
	gitIn(t, s.work, "checkout", "-q", "main")
	stdout := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	err = runFixPush(t, repairPullAt(t, head, nil, nil), []string{"repair-pull", "-pr-url", "https://github.com/o/r/pull/7", "-out", t.TempDir(), "-repo", s.work})
	os.Stdout = stdout
	_ = w.Close()
	printed, _ := io.ReadAll(r)
	if err == nil || string(printed) != "::error::pull request repair refused: person-commit\n" {
		t.Errorf("err = %v, printed %q", err, printed)
	}
}

func TestGitHubMadeTakesOnlyGitHubsSignedCommit(t *testing.T) {
	for name, tt := range map[string]struct {
		body string
		want bool
	}{
		"GitHub's":         {`{"committer":{"login":"web-flow"},"commit":{"verification":{"verified":true}}}`, true},
		"unsigned":         {`{"committer":{"login":"web-flow"},"commit":{"verification":{"verified":false}}}`, false},
		"a person's":       {`{"committer":{"login":"octocat"},"commit":{"verification":{"verified":true}}}`, false},
		"no known account": {`{"committer":null,"commit":{"verification":{"verified":true}}}`, false},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/repos/o/r/commits/abc" {
				t.Errorf("read %s", r.URL)
			}
			_, _ = io.WriteString(w, tt.body)
		}))
		got, err := jobPullRequests(envFor(t, srv.URL)).githubMade(t.Context(), "abc")
		srv.Close()
		if err != nil || got != tt.want {
			t.Errorf("%s: %v, %v, want %v", name, got, err, tt.want)
		}
	}
}
