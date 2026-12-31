package main

import (
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/alvintoh/forge-wingman/internal/runner"
)

// startsFromABranch is each event this repository's workflows use, and whether a push or a pull
// request starts the branch's own copy of the file with it. pull_request_target and schedule run
// main's copy, and a dispatch or a call is started by something else.
var startsFromABranch = map[string]bool{
	"pull_request":        true,
	"pull_request_target": false,
	"push":                true,
	"schedule":            false,
	"workflow_call":       false,
	"workflow_dispatch":   false,
}

// ownWorkflowCall matches a call of this repository's own workflow however it is written.
var ownWorkflowCall = regexp.MustCompile(`uses["']?\s*:\s*["']?\./\.github/workflows/[^\s"'}]+`)

// branchStarted is the paths in files, workflow texts by file name, that a push or a pull request
// starts from the branch's copy, with those they call, sorted.
func branchStarted(t *testing.T, files map[string]string) []string {
	t.Helper()
	var started []string
	for name, yml := range files {
		on := yamlUnder(t, yml, "on")
		events := yamlKeys(on)
		// An event yamlKeys cannot read, such as a quoted one, would leave the file out.
		for _, line := range strings.Split(strings.TrimSpace(on), "\n") {
			if line != "" && line[0] != ' ' && !yamlKey.MatchString(line) || len(events) == 0 {
				t.Fatalf("%s: cannot read the events in %q", name, on)
			}
		}
		for _, event := range events {
			starts, known := startsFromABranch[event]
			if !known {
				t.Fatalf("%s: say in startsFromABranch whether %s starts a branch's own copy", name, event)
			}
			if starts && !slices.Contains(started, name) {
				started = append(started, name)
			}
		}
	}
	for i := 0; i < len(started); i++ {
		calls := slices.DeleteFunc(workflowCall.FindAllStringSubmatch(files[started[i]], -1),
			func(call []string) bool { return !strings.HasPrefix(call[1], "./") })
		// A call workflowCall cannot read, such as an inline one, would leave the called file out.
		if own := ownWorkflowCall.FindAllString(workflowComment.ReplaceAllString(files[started[i]], ""), -1); len(own) != len(calls) {
			t.Fatalf("%s: cannot read each of the calls in %q", started[i], own)
		}
		for _, call := range calls {
			called := path.Base(call[1])
			if _, own := files[called]; own && !slices.Contains(started, called) {
				started = append(started, called)
			}
		}
	}
	for i, name := range started {
		started[i] = ".github/workflows/" + name
	}
	slices.Sort(started)
	return started
}

// Once GitHub stops every other workflow from starting on a push or a pull request, a file that
// needs one and is not held stops running, and a held file that needs neither is held for nothing.
func TestTheHeldWorkflowsAreThoseAPushOrAPullRequestStarts(t *testing.T) {
	entries, err := os.ReadDir(filepath.Join("..", "..", ".github", "workflows"))
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	for _, e := range entries {
		if ext := path.Ext(e.Name()); ext == ".yml" || ext == ".yaml" {
			files[e.Name()] = readRepoFile(t, ".github", "workflows", e.Name())
		}
	}
	cfg, err := runner.ParseChecksConfig([]byte(readRepoFile(t, runner.ChecksConfigPath)))
	if err != nil {
		t.Fatal(err)
	}
	held, source := slices.Sorted(slices.Values(cfg.HeldWorkflows)), runner.ChecksConfigPath
	if cfg.HeldWorkflows == nil {
		source = "this test"
		held = []string{
			".github/workflows/agent-image.yml",
			".github/workflows/ci.yml",
			".github/workflows/deploy-dispatcher.yml",
			".github/workflows/deploy-surface.yml",
		}
	}
	if got := branchStarted(t, files); !slices.Equal(got, held) {
		t.Errorf("a push or a pull request starts %q, and %s holds %q", got, source, held)
	}
}

func TestBranchStartedFollowsTheCallsOfAStartedWorkflow(t *testing.T) {
	const jobs = "jobs:\n  a:\n    uses: ./.github/workflows/"
	got := branchStarted(t, map[string]string{
		"push.yml":    "on:\n  push:\n    branches: [main]\n" + jobs + "called.yml\n",
		"called.yml":  "on:\n  workflow_call:\n" + jobs + "nested.yml\n",
		"nested.yml":  "on:\n  workflow_call:\njobs:\n",
		"target.yml":  "on:\n  pull_request_target:\n  workflow_dispatch:\n" + jobs + "unheld.yml\n",
		"unheld.yml":  "on:\n  workflow_call:\njobs:\n",
		"request.yml": "on:\n  workflow_dispatch:\n  pull_request:\njobs:\n",
	})
	want := []string{".github/workflows/called.yml", ".github/workflows/nested.yml", ".github/workflows/push.yml", ".github/workflows/request.yml"}
	if !slices.Equal(got, want) {
		t.Errorf("branchStarted = %q, want %q", got, want)
	}
}
