package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/alvintoh/forge-wingman/internal/runner"
)

const noteAuthor = "wingman-app[bot]"

// maxGitHubCommentBody is the longest comment GitHub accepts, in characters.
const maxGitHubCommentBody = 65536

// stateFile is a state holding changes, written as a round writes one.
func stateFile(t *testing.T, changes []runner.WorkflowChange, filesOmitted int) string {
	t.Helper()
	state := runner.NewFixRoundsState(1, 1, time.Date(2026, 11, 14, 10, 0, 0, 0, time.UTC), "", nil, nil)
	state.WorkflowChanges, state.WorkflowFilesOmitted = changes, filesOmitted
	raw, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), runner.FixStateName)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func noteWith(t *testing.T, f *fakePulls, args ...string) error {
	t.Helper()
	return noteFixRounds(context.Background(), slog.New(slog.DiscardHandler), f.start(t), append([]string{"-pr", "7", "-author", noteAuthor}, args...))
}

func commentBy(id int, login, body string) map[string]any {
	return map[string]any{"id": id, "body": body, "user": map[string]string{"login": login}}
}

var oneDrop = []runner.WorkflowChange{{Path: ".github/workflows/ci.yml", Lines: []string{"-on: push", "+on: pull_request"}}}

func TestTheDroppedWorkflowEditsAreNamedInOneComment(t *testing.T) {
	old := fixRoundsNoteMarker + "\nold"
	tests := map[string]struct {
		comments []map[string]any
		created  int
		edited   string
	}{
		"none yet":                         {nil, 1, ""},
		"its own from an earlier run":      {[]map[string]any{commentBy(40, "someone", "hi"), commentBy(41, noteAuthor, old)}, 0, "41"},
		"someone else's marked comment":    {[]map[string]any{commentBy(41, "someone", old)}, 1, ""},
		"another comment of its own":       {[]map[string]any{commentBy(41, noteAuthor, "opened")}, 1, ""},
		"its own that quotes the marker":   {[]map[string]any{commentBy(41, noteAuthor, "see "+old)}, 1, ""},
		"a forged one before its own":      {[]map[string]any{commentBy(41, "someone", old), commentBy(42, noteAuthor, old)}, 0, "42"},
		"the review's bot with the marker": {[]map[string]any{commentBy(41, prReviewCommentAuthor, old)}, 1, ""},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			f := &fakePulls{comments: tt.comments}
			if err := noteWith(t, f, "-state", stateFile(t, oneDrop, 0)); err != nil {
				t.Fatal(err)
			}
			if len(f.created) != tt.created || len(f.edited) != 1-tt.created {
				t.Fatalf("created %q, edited %q, want %d created", f.created, f.edited, tt.created)
			}
			body := f.edited[tt.edited]
			if tt.created == 1 {
				body = f.created[0]
			}
			for _, want := range []string{fixRoundsNoteMarker + "\n", "`.github/workflows/ci.yml`", "```diff\n-on: push\n+on: pull_request\n```"} {
				if !strings.Contains(body, want) {
					t.Errorf("the comment lacks %q:\n%s", want, body)
				}
			}
		})
	}
}

func TestRoundsThatDroppedNothingMakeNoRequest(t *testing.T) {
	for name, args := range map[string][]string{
		"no state":        nil,
		"nothing dropped": {"-state", stateFile(t, nil, 0)},
	} {
		f := &fakePulls{}
		if err := noteWith(t, f, args...); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if len(f.auth) != 0 {
			t.Errorf("%s: %d requests, want none", name, len(f.auth))
		}
	}
}

// The branch's own code can upload a state artifact, so the comment is made only from one a
// round could have written.
func TestAStateNoRoundWroteIsNeverPosted(t *testing.T) {
	many := make([]string, 200)
	for i := range many {
		many[i] = "+x"
	}
	for name, changes := range map[string][]runner.WorkflowChange{
		"a path elsewhere":         {{Path: "README.md", Lines: []string{"+x"}}},
		"a path that climbs out":   {{Path: ".github/workflows/../../x", Lines: []string{"+x"}}},
		"a newline in a path":      {{Path: ".github/workflows/x\n@octocat", Lines: []string{"+x"}}},
		"a newline in a line":      {{Path: ".github/workflows/x.yml", Lines: []string{"+x\n```\n@octocat"}}},
		"more lines than the cap":  {{Path: ".github/workflows/x.yml", Lines: many}},
		"a line longer than a cut": {{Path: ".github/workflows/x.yml", Lines: []string{strings.Repeat("x", 5000)}}},
		"a path longer than a cut": {{Path: ".github/workflows/" + strings.Repeat("x", 5000), Lines: []string{"+x"}}},
	} {
		f := &fakePulls{}
		if err := noteWith(t, f, "-state", stateFile(t, changes, 0)); err == nil || len(f.auth) != 0 {
			t.Errorf("%s: err = %v after %d requests, want a refusal before any", name, err, len(f.auth))
		}
	}
}

func TestHostileDroppedTextRendersAsText(t *testing.T) {
	const path = ".github/workflows/`@octocat`.yml"
	f := &fakePulls{}
	changes := []runner.WorkflowChange{{Path: path, Lines: []string{"+````", "+@octocat <img src=x> [x](https://example.com)"}}}
	if err := noteWith(t, f, "-state", stateFile(t, changes, 0)); err != nil {
		t.Fatal(err)
	}
	body := f.created[0]
	if !strings.Contains(body, "`` "+path+" ``") && !strings.Contains(body, "``"+path+"``") {
		t.Errorf("the path is not one code span:\n%s", body)
	}
	fence := regexp.MustCompile("(?s)\n(`{5,})diff\n(.*)\n(`{5,})$").FindStringSubmatch(body)
	if fence == nil || fence[1] != fence[3] || fence[2] != strings.Join(changes[0].Lines, "\n") {
		t.Errorf("the lines are not alone in a fence longer than their own:\n%s", body)
	}
}

func TestTheLongestCommentFitsGitHubsLimit(t *testing.T) {
	var changes []runner.WorkflowChange
	for i := range 20 {
		changes = append(changes, runner.WorkflowChange{Path: ".github/workflows/" + string(rune('a'+i)) + strings.Repeat("`", 493),
			Lines: []string{strings.Repeat("`", 240)}, Omitted: 1 << 20})
	}
	f := &fakePulls{}
	if err := noteWith(t, f, "-state", stateFile(t, changes, 1<<20)); err != nil {
		t.Fatal(err)
	}
	if n := len(f.created[0]); n > maxGitHubCommentBody {
		t.Fatalf("the comment is %d bytes, over GitHub's %d", n, maxGitHubCommentBody)
	}
}

func TestNoteFixRoundsReportsWhatItCannotPost(t *testing.T) {
	path := stateFile(t, oneDrop, 0)
	f := &fakePulls{commentsStatus: http.StatusForbidden}
	if err := noteWith(t, f, "-state", path); err == nil || len(f.created) != 0 {
		t.Errorf("err = %v with %d comments made, want the refused read and none", err, len(f.created))
	}
	for name, args := range map[string][]string{
		"no pull request": {"-author", noteAuthor, "-state", path},
		"no author":       {"-pr", "7", "-state", path},
		"an unnamed app":  {"-pr", "7", "-author", "[bot]", "-state", path},
	} {
		f := &fakePulls{}
		if err := noteFixRounds(context.Background(), slog.New(slog.DiscardHandler), f.start(t), args); err == nil || len(f.auth) != 0 {
			t.Errorf("%s: err = %v after %d requests, want a refusal", name, err, len(f.auth))
		}
	}
}

func TestTheNoteJobHoldsOneCredentialAndCannotFailTheRun(t *testing.T) {
	job := workflowComment.ReplaceAllString(workflowJob(t, "run.yml", "note-fix-rounds"), "")
	for _, want := range []string{
		"    needs: [ticket, pr, round-1, round-2, round-3]\n",
		"    permissions: {}\n",
		"\n    continue-on-error: true\n",
		"          permission-pull-requests: write\n",
		"          AUTHOR: ${{ steps.app-token.outputs.app-slug }}[bot]\n",
		"          pattern: fix-*\n",
		"      - id: states\n        uses: actions/download-artifact@",
		"          DOWNLOAD: ${{ steps.states.outcome }}\n",
	} {
		if !strings.Contains(job, want) {
			t.Errorf("the job lacks %q", want)
		}
	}
	if n := strings.Count(job, "permission-"); n != 1 {
		t.Errorf("the App token names %d permissions, want 1", n)
	}
	for _, bad := range []string{"google-github-actions", "id-token", "github.token", "actions/checkout@", "API_KEY"} {
		if strings.Contains(job, bad) {
			t.Errorf("the job holds %q", bad)
		}
	}
	if m := regexp.MustCompile(`(?m)^    needs:.*note-fix-rounds.*$`).FindString(readRepoFile(t, ".github", "workflows", "run.yml")); m != "" {
		t.Errorf("a job needs the note: %q", m)
	}
}

func TestTheNoteStepHandsOverTheLastRoundsState(t *testing.T) {
	_, script, _ := strings.Cut(stepText(t, workflowJob(t, "run.yml", "note-fix-rounds"), "      - name: Name the dropped workflow edits\n"), "        run: |\n")
	for name, tt := range map[string]struct {
		rounds   []string
		download string
		want     string
	}{
		"no round wrote one": {nil, "success", "note-fix-rounds -pr 7 -author a[bot]"},
		"two rounds did":     {[]string{"fix-1", "fix-2"}, "success", "note-fix-rounds -pr 7 -author a[bot] -state TEMP/fix/fix-2/fix-state.json"},
		"the download failed": {nil, "failure", "::warning::the fix rounds' states did not download, so a workflow edit they dropped may not be named on the PR\n" +
			"note-fix-rounds -pr 7 -author a[bot]"},
	} {
		t.Run(name, func(t *testing.T) {
			temp := t.TempDir()
			for _, r := range tt.rounds {
				mustRun(t, temp, "mkdir -p fix/"+r+" && echo {} > fix/"+r+"/fix-state.json")
			}
			mustRun(t, temp, `printf '#!/bin/sh\necho "$@"\n' > runner && chmod +x runner`)
			out, err := runIn(t, temp, script, "", "RUNNER_TEMP="+temp, "PR=7", "AUTHOR=a[bot]", "DOWNLOAD="+tt.download)
			if got := strings.ReplaceAll(strings.TrimSpace(out), temp, "TEMP"); err != nil || got != tt.want {
				t.Fatalf("ran %q, %v, want %q", got, err, tt.want)
			}
		})
	}
}
