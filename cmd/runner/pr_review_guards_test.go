package main

import (
	"regexp"
	"strings"
	"testing"
)

// runScripts is the text of every run step in yml, its comments apart.
func runScripts(yml string) string {
	var scripts strings.Builder
	key := regexp.MustCompile(`^( *(?:- )?)["']?run["']?:(.*)$`)
	in, indent := false, 0
	for _, line := range strings.Split(workflowComment.ReplaceAllString(yml, ""), "\n") {
		if m := key.FindStringSubmatch(line); m != nil {
			in, indent = true, len(m[1])
			scripts.WriteString(m[2] + "\n")
			continue
		}
		if in = in && (strings.TrimSpace(line) == "" || len(line)-len(strings.TrimLeft(line, " ")) > indent); in {
			scripts.WriteString(line + "\n")
		}
	}
	return scripts.String()
}

// A caller's fork, draft or event starts these jobs with the caller's keys, so each condition is
// pinned whole. post runs after a failed review, and only the last part of its condition keeps
// it from running where context was skipped.
func TestTheReviewWorkflowsJobsStartOnlyForAPullRequestTheyMayActOn(t *testing.T) {
	for _, tt := range []struct{ file, job, want string }{
		{"pr-review.yml", "context", "github.event.pull_request.draft == false && github.event.pull_request.head.repo.full_name == github.repository && " +
			"github.event.pull_request.base.ref == 'main' && (github.event.action != 'synchronize' || startsWith(github.event.pull_request.head.ref, 'wingman/'))"},
		{"pr-review.yml", "review", "needs.context.outputs.skip == 'false'"},
		{"pr-review.yml", "post", "${{ !cancelled() && needs.context.result != 'skipped' }}"},
		{"automerge-withdraw.yml", "withdraw", "startsWith(github.event.pull_request.head.ref, 'wingman/') && github.event.pull_request.head.repo.full_name == github.repository"},
	} {
		m := regexp.MustCompile(`(?m)^    if: (.*\n(?:      .*\n)*)`).FindStringSubmatch("\n" + workflowJob(t, tt.file, tt.job))
		if m == nil {
			t.Errorf("%s's %s job has no condition", tt.file, tt.job)
			continue
		}
		if got := strings.TrimPrefix(strings.Join(strings.Fields(m[1]), " "), ">- "); got != tt.want {
			t.Errorf("%s's %s job starts if %s, want %s", tt.file, tt.job, got, tt.want)
		}
	}
}

// A pull request's author chooses its title and branch, and an expression is pasted into the
// script before the shell reads it, so a script takes every value from its environment.
func TestTheReviewWorkflowsScriptsHoldNoExpression(t *testing.T) {
	for file, want := range map[string]string{"pr-review.yml": "pr-review-post -pr", "automerge-withdraw.yml": "--disable-auto", "owner-paths.yml": "Re-run failed jobs"} {
		scripts := runScripts(readRepoFile(t, ".github", "workflows", file))
		if !strings.Contains(scripts, want) {
			t.Fatalf("%s's scripts were not read", file)
		}
		if found := expression.FindAllString(scripts, -1); len(found) > 0 {
			t.Errorf("%s puts %q in a script", file, found)
		}
	}
}

// The only git command makes the empty repository the review starts in; any other, or a gh one
// that downloads a repository, could bring in the caller's code or the pull request's. "git/" is
// part of an API path.
func TestTheReviewWorkflowsDownloadNoRepository(t *testing.T) {
	git := regexp.MustCompile(`(?m)^.*\bgit\b(?:[^/].*)?$`)
	download := regexp.MustCompile(`\bgh +(?:repo|pr +checkout)\b|\b(?:tarball|zipball|archive)\b`)
	for file, want := range map[string]string{"pr-review.yml": `git init -q "$RUNNER_TEMP/empty"`, "automerge-withdraw.yml": "", "owner-paths.yml": ""} {
		yml := readRepoFile(t, ".github", "workflows", file)
		scripts := runScripts(yml)
		var got []string
		for _, line := range git.FindAllString(scripts, -1) {
			got = append(got, strings.TrimSpace(line))
		}
		if strings.Join(got, "\n") != want {
			t.Errorf("%s runs git as %q, want %q", file, got, want)
		}
		if found := download.FindString(scripts); found != "" || strings.Contains(yml, "actions/checkout") {
			t.Errorf("%s downloads a repository (%q)", file, found)
		}
	}
}
