package main

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// reviewWorkflows is the pull request workflows a calling repository runs through a wrapper.
var reviewWorkflows = []string{"pr-review.yml", "automerge-withdraw.yml"}

// pullRequestTypes is the activity each review workflow runs on, here and in a wrapper.
var pullRequestTypes = map[string]string{
	"pr-review.yml":          "[opened, ready_for_review, reopened, synchronize]",
	"automerge-withdraw.yml": "[synchronize]",
}

// workflowParts is a workflow without its comments and blank lines, cut at its jobs.
func workflowParts(t *testing.T, name, yml string) (head, jobs string) {
	t.Helper()
	yml = regexp.MustCompile(`\n{2,}`).ReplaceAllString(workflowComment.ReplaceAllString(yml, ""), "\n")
	head, jobs, ok := strings.Cut(yml, "\njobs:\n")
	if !ok {
		t.Fatalf("%s has no jobs", name)
	}
	return head, jobs
}

// permissionLevels is every permission granted in yml, at its highest level.
func permissionLevels(yml string) map[string]string {
	levels := map[string]string{}
	for _, block := range regexp.MustCompile(`(?m)^    permissions:\n((?:      .*\n)+)`).FindAllStringSubmatch(yml, -1) {
		for _, p := range regexp.MustCompile(`(?m)^      ([\w-]+): (\w+)$`).FindAllStringSubmatch(block[1], -1) {
			if levels[p[1]] != "write" {
				levels[p[1]] = p[2]
			}
		}
	}
	return levels
}

// A caller's event starts these through workflow_call and this repository's through
// pull_request_target, and a key declared but not read, or read but not declared, arrives empty.
func TestTheReviewWorkflowsRunOnOurPullRequestsAndForACaller(t *testing.T) {
	for _, file := range reviewWorkflows {
		head, jobs := workflowParts(t, file, readRepoFile(t, ".github", "workflows", file))
		want := "on:\n  pull_request_target:\n    types: " + pullRequestTypes[file] + "\n  workflow_call:\n    secrets:\n"
		for _, secret := range secretsRead(jobs) {
			want += "      " + secret + ":\n        required: true\n"
		}
		want += "permissions: {}\nconcurrency:\n"
		if !strings.Contains(head, "\n"+want) {
			t.Errorf("%s does not begin with\n%s\nit is\n%s", file, want, head)
		}
	}
}

// github.workflow is the caller's name in a call, so a group built from it would be shared by
// every file one wrapper calls. These are the groups this repository's own runs have always had.
func TestTheReviewWorkflowsNameTheirOwnConcurrencyGroups(t *testing.T) {
	for file, cancel := range map[string]string{"pr-review.yml": "true", "automerge-withdraw.yml": "false"} {
		head, _ := workflowParts(t, file, readRepoFile(t, ".github", "workflows", file))
		want := fmt.Sprintf("\nconcurrency:\n  group: %s-${{ github.event.pull_request.number }}\n  cancel-in-progress: %s", strings.TrimSuffix(file, ".yml"), cancel)
		if !strings.HasSuffix(head, want) {
			t.Errorf("%s's concurrency is not%s", file, want)
		}
	}
}

// A wrapper granting less than a called job asks for fails before any job starts, and one
// granting more gives a caller's token away for nothing.
func TestTheDocumentedWrappersMatchTheWorkflowsTheyCall(t *testing.T) {
	readme := readRepoFile(t, "infra", "README.md")
	for _, file := range reviewWorkflows {
		_, wrapper, ok := strings.Cut(readme, "```yaml\n# .github/workflows/"+file+"\n")
		if !ok {
			t.Errorf("infra/README.md has no wrapper for %s", file)
			continue
		}
		wrapper, _, _ = strings.Cut(wrapper, "```")
		_, called := workflowParts(t, file, readRepoFile(t, ".github", "workflows", file))
		name, granted := strings.TrimSuffix(file, ".yml"), permissionLevels(called)
		if len(granted) == 0 {
			t.Fatalf("%s grants nothing this test can read", file)
		}
		want := "name: " + name + "\non:\n  pull_request_target:\n    types: " + pullRequestTypes[file] + "\npermissions: {}\njobs:\n" +
			"  " + name + ":\n    uses: alvintoh/forge-wingman/.github/workflows/" + file + "@main\n    permissions:\n"
		for _, p := range slices.Sorted(maps.Keys(granted)) {
			want += "      " + p + ": " + granted[p] + "\n"
		}
		want += "    secrets:\n"
		for _, secret := range secretsRead(called) {
			want += "      " + secret + ": ${{ secrets." + secret + " }}\n"
		}
		head, jobs := workflowParts(t, "the wrapper for "+file, wrapper)
		if got := head + "\njobs:\n" + jobs; got != want {
			t.Errorf("the wrapper for %s is\n%s\nwant\n%s", file, got, want)
		}
	}
}
