package main

import (
	"regexp"
	"slices"
	"strings"
	"testing"
)

// yamlUnder is the lines below a key, comments removed, with their own indent taken off. Path names
// the keys from the document's top.
func yamlUnder(t *testing.T, text string, path ...string) string {
	t.Helper()
	text = workflowComment.ReplaceAllString(text, "")
	for _, key := range path {
		_, rest, ok := strings.Cut("\n"+text, "\n"+key+":\n")
		if !ok {
			t.Fatalf("no %s of %v", key, path)
		}
		var under []string
		for _, line := range strings.Split(rest, "\n") {
			if line != "" && line[0] != ' ' {
				break
			}
			under = append(under, strings.TrimPrefix(line, "  "))
		}
		text = strings.TrimRight(strings.Join(under, "\n"), "\n") + "\n"
	}
	return text
}

var yamlKey = regexp.MustCompile(`(?m)^([\w-]+):`)

// yamlKeys is the keys at a text's first level, sorted.
func yamlKeys(text string) []string {
	var keys []string
	for _, m := range yamlKey.FindAllStringSubmatch(text, -1) {
		keys = append(keys, m[1])
	}
	slices.Sort(keys)
	return keys
}

// callerWrapper is the run.yml infra/README.md gives a calling repository to copy.
func callerWrapper(t *testing.T) string {
	t.Helper()
	_, section, _ := strings.Cut(readRepoFile(t, "infra", "README.md"), "\n## A second repository\n")
	_, wrapper, ok := strings.Cut(section, "\n```yaml\n")
	if !ok {
		t.Fatal("infra/README.md gives no wrapper")
	}
	wrapper, _, _ = strings.Cut(wrapper, "```\n")
	return wrapper
}

// An input only one trigger declares is a dispatch or a call GitHub refuses.
func TestRunTakesTheSameInputsDispatchedAndCalled(t *testing.T) {
	run := readRepoFile(t, ".github", "workflows", "run.yml")
	dispatched, called := yamlUnder(t, run, "on", "workflow_dispatch", "inputs"), yamlUnder(t, run, "on", "workflow_call", "inputs")
	if dispatched != called {
		t.Errorf("run.yml takes\n%s\ndispatched, and\n%s\ncalled", dispatched, called)
	}
	if n := len(yamlKeys(called)); n != 6 {
		t.Errorf("run.yml takes %d inputs, want the 6 the dispatcher and the wrapper know", n)
	}
	const want = "GEMINI_API_KEY:\n  required: false\nOPENCODE_API_KEY:\n  required: true\nWINGMAN_APP_PRIVATE_KEY:\n  required: true\n"
	if got := yamlUnder(t, run, "on", "workflow_call", "secrets"); got != want {
		t.Errorf("a caller must pass\n%s\nwant\n%s", got, want)
	}
}

func TestTheDocumentedWrapperCallsRunAsItIsDeclared(t *testing.T) {
	run, wrapper := readRepoFile(t, ".github", "workflows", "run.yml"), callerWrapper(t)
	inputs, secrets := yamlUnder(t, run, "on", "workflow_call", "inputs"), yamlUnder(t, run, "on", "workflow_call", "secrets")
	if got := yamlKeys(yamlUnder(t, wrapper, "on", "workflow_dispatch", "inputs")); !slices.Equal(got, yamlKeys(inputs)) {
		t.Errorf("the wrapper is dispatched with %v, want %v", got, yamlKeys(inputs))
	}
	for block, declared := range map[string]string{"with": inputs, "secrets": secrets} {
		context := map[string]string{"with": "inputs", "secrets": "secrets"}[block]
		var want string
		for _, m := range yamlKey.FindAllStringSubmatch(declared, -1) {
			want += m[1] + ": ${{ " + context + "." + m[1] + " }}\n"
		}
		if got := yamlUnder(t, wrapper, "jobs", "run", block); got != want {
			t.Errorf("the wrapper passes %s\n%s\nwant\n%s", block, got, want)
		}
	}
	for _, want := range []string{
		"\n    uses: alvintoh/forge-wingman/.github/workflows/run.yml@main\n",
		"\npermissions: {}\n",
		"\nrun-name: " + regexp.MustCompile(`(?m)^run-name: (.*)$`).FindStringSubmatch(run)[1] + "\n",
	} {
		if !strings.Contains(wrapper, want) {
			t.Errorf("the wrapper lacks %q", want)
		}
	}
	if strings.Contains(wrapper, "concurrency:") {
		t.Error("the wrapper sets a concurrency group, which can hold the one its own call waits for")
	}
}

// jobPermissions is each job's own permissions, by job name; a job that states none has nil.
func jobPermissions(t *testing.T, yml string) map[string]map[string]string {
	t.Helper()
	jobs := yamlUnder(t, yml, "jobs")
	out := map[string]map[string]string{}
	for _, name := range yamlKeys(jobs) {
		job := yamlUnder(t, jobs, name)
		if strings.Contains(job, "\npermissions: {}\n") {
			out[name] = map[string]string{}
			continue
		}
		if !strings.Contains("\n"+job, "\npermissions:\n") {
			out[name] = nil
			continue
		}
		perms := map[string]string{}
		for _, line := range strings.Split(strings.TrimSpace(yamlUnder(t, job, "permissions")), "\n") {
			scope, level, _ := strings.Cut(line, ": ")
			perms[scope] = level
		}
		out[name] = perms
	}
	return out
}

// GitHub refuses the whole call when any job in it, skipped or not, asks for more than its caller
// grants.
func TestNoJobOfARunAsksForMoreThanItsCallerGrants(t *testing.T) {
	level := map[string]int{"": 0, "none": 0, "read": 1, "write": 2}
	files := runWorkflows(t)
	var check func(file string, granted map[string]string)
	check = func(file string, granted map[string]string) {
		jobs := yamlUnder(t, files[file], "jobs")
		for name, perms := range jobPermissions(t, files[file]) {
			if perms == nil {
				t.Errorf("%s/%s states no permissions", file, name)
			}
			for scope, want := range perms {
				if n, known := level[want]; !known || n > level[granted[scope]] {
					t.Errorf("%s/%s asks for %s: %s, and its caller grants %q", file, name, scope, want, granted[scope])
				}
			}
			if m := workflowCall.FindStringSubmatch("\n    " + strings.ReplaceAll(yamlUnder(t, jobs, name), "\n", "\n    ")); m != nil {
				check(strings.TrimPrefix(m[1], "./.github/workflows/"), perms)
			}
		}
	}
	granted := jobPermissions(t, callerWrapper(t))["run"]
	want := map[string]string{"actions": "write", "contents": "read", "id-token": "write", "pull-requests": "read", "statuses": "read"}
	if len(granted) != len(want) {
		t.Errorf("the wrapper grants %v, want %v", granted, want)
	}
	for scope, l := range want {
		if granted[scope] != l {
			t.Errorf("the wrapper grants %s: %q, want %s", scope, granted[scope], l)
		}
	}
	check("run.yml", granted)
}

// A called run's github.workflow is the caller's, so a group named with it is another repository's
// choice.
func TestARunIsSerialisedByItsRunAlone(t *testing.T) {
	run := readRepoFile(t, ".github", "workflows", "run.yml")
	if got := yamlUnder(t, run, "concurrency"); got != "group: wingman-run-${{ inputs.run_id }}\ncancel-in-progress: false\n" {
		t.Errorf("run.yml's concurrency is %q", got)
	}
}

// The shots tool exists in this repository only, and skipping it must leave the pr and record jobs
// running. The fix rounds follow the pull request in whichever repository the run is for.
func TestShotsRunInThisRepositoryAloneAndFixRoundsInEveryOne(t *testing.T) {
	condition := regexp.MustCompile(`(?m)^    if: (.*)$`)
	for job, want := range map[string]string{
		"shots":   "${{ !cancelled() && github.repository == 'alvintoh/forge-wingman' && needs.pr-meta.result == 'success' && needs.pr-meta.outputs.front_end == 'true' }}",
		"await-0": "${{ !cancelled() && needs.pr.result == 'success' && needs.pr-meta.outputs.fix_rounds == 'true' && needs.pr.outputs.number != '' }}",
		// Each runs past a skipped job through !cancelled() or always(), and names what it does need.
		"pr":                "${{ !cancelled() && inputs.stage != 'plan' && needs.model.result == 'success' && needs.model.outputs.changed == 'true' && needs.pr-meta.result == 'success' }}",
		"record":            "always() && inputs.stage != 'plan' && inputs.stage != 'repair' && github.ref == 'refs/heads/main'",
		"round-1":           "${{ !cancelled() && needs.await-0.outputs.decision == 'continue' }}",
		"round-2":           "${{ !cancelled() && needs.round-1.outputs.decision == 'continue' }}",
		"round-3":           "${{ !cancelled() && needs.round-2.outputs.decision == 'continue' }}",
		"record-fix-rounds": "always() && github.ref == 'refs/heads/main' && needs.await-0.result != 'skipped'",
		"note-fix-rounds":   "always() && needs.round-1.result != 'skipped'",
	} {
		if got := condition.FindStringSubmatch(workflowJob(t, "run.yml", job)); got == nil || got[1] != want {
			t.Errorf("run.yml's %s job runs if %q, want %q", job, got, want)
		}
	}
}
