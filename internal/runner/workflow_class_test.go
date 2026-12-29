package runner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v4"
)

const (
	classPath = ".github/workflows/ci.yml"
	classBase = `name: ci
on:
  pull_request:
  push:
    branches: [main]
permissions:
  contents: read
jobs:
  go:
    needs: setup
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v7
      - run: go vet ./...
      - run: go test ./...
  setup:
    runs-on: ubuntu-latest
    steps:
      - run: make setup
  lint:
    runs-on: ubuntu-latest
    timeout-minutes: 10
    steps:
      - uses: actions/checkout@v7
      - uses: oven-sh/setup-bun@v2.1.0
        with:
          no-cache: true
      - uses: some/pinned@0c5077e51419868618aeaa5fe8019c62421857d6
      - name: Lint
        run: bun run lint
        working-directory: web
        env:
          MODE: strict
      - run: echo done
  titled:
    name: Types
    runs-on: ubuntu-24.04-arm
    permissions: {}
    steps:
      - run: echo "${{ github.sha }}"
`
)

var classRequired = []string{"go", "Types"}

func regular(content string) workflowVersion {
	return workflowVersion{Mode: regularFileMode, Content: []byte(content)}
}

// edited is classBase with the first of each pair replaced by the second.
func edited(t *testing.T, pairs ...string) string {
	t.Helper()
	s := classBase
	for i := 0; i < len(pairs); i += 2 {
		if strings.Count(s, pairs[i]) != 1 {
			t.Fatalf("%q is in the base %d times, want once", pairs[i], strings.Count(s, pairs[i]))
		}
		s = strings.Replace(s, pairs[i], pairs[i+1], 1)
	}
	return s
}

const (
	lastStep   = "      - run: echo done\n"
	lastGoStep = "      - run: go test ./...\n"
	lintJob    = "  lint:\n    runs-on: ubuntu-latest\n"
	bunStep    = "      - uses: oven-sh/setup-bun@v2.1.0\n        with:\n          no-cache: true\n"
	newJobHead = "  extra:\n    runs-on: ubuntu-latest\n"
	sha        = "0c5077e51419868618aeaa5fe8019c62421857d6"
)

func TestClassifyWorkflowEdit(t *testing.T) {
	add := func(at, text string) []string { return []string{at, at + text} }
	tests := []struct {
		name  string
		edits []string
		want  WorkflowClass
	}{
		{"a run line", []string{"bun run lint", "bun run lint --fix"}, WorkflowOrdinary},
		{"a run block", []string{"run: bun run lint", "run: |\n          bun run lint\n          bun run fmt"}, WorkflowOrdinary},
		{"a step's name", []string{"name: Lint", "name: Lint web"}, WorkflowOrdinary},
		{"a step's name removed", []string{"name: Lint\n        run: bun", "run: bun"}, WorkflowOrdinary},
		{"a working directory", []string{"working-directory: web", "working-directory: app"}, WorkflowOrdinary},
		{"literal env", []string{"MODE: strict", "MODE: loose"}, WorkflowOrdinary},
		{"env removed", []string{"        env:\n          MODE: strict\n", ""}, WorkflowOrdinary},
		{"a job's minutes", []string{"timeout-minutes: 10", "timeout-minutes: 25"}, WorkflowOrdinary},
		{"a required job's minutes", add("    needs: setup\n", "    timeout-minutes: 30\n"), WorkflowOrdinary},
		{"a step's minutes", add("        run: bun run lint\n", "        timeout-minutes: 5\n"), WorkflowOrdinary},
		{"an expression removed", []string{"echo done", "echo ok", "echo \"${{ github.sha }}\"", "echo \"${{ github.sha }}\""}, WorkflowOrdinary},
		{"a new last step", add(lastStep, "      - name: More\n        run: echo more\n        env: {A: b}\n"), WorkflowOrdinary},
		{"a new first step", []string{lastStep, "      - run: echo first\n" + lastStep}, WorkflowOrdinary},
		{"a new last step in a required job", add(lastGoStep, "      - run: go mod verify\n"), WorkflowOrdinary},
		{"a repeat of an action step", add(lastGoStep, "      - name: Bun\n"+strings.Replace(bunStep, "- uses", "  uses", 1)), WorkflowOrdinary},
		{"a new job", add("jobs:\n", newJobHead+"    name: Extra\n    timeout-minutes: 5\n    permissions: {contents: read}\n    steps:\n      - uses: actions/checkout@v7\n      - run: make extra\n"), WorkflowOrdinary},
		{"a later release", []string{"setup-bun@v2.1.0", "setup-bun@v2.2.0"}, WorkflowOrdinary},
		{"a later major with parts", []string{"setup-bun@v2.1.0", "setup-bun@v3.0.0"}, WorkflowOrdinary},
		{"a release's own major", []string{"setup-bun@v2.1.0", "setup-bun@v2"}, WorkflowOrdinary},
		{"a part added to a release", []string{"      - uses: actions/checkout@v7\n" + bunStep, "      - uses: actions/checkout@v7.0.1\n" + bunStep}, WorkflowOrdinary},
		{"a later release in another case", []string{"oven-sh/setup-bun@v2.1.0", "Oven-SH/setup-bun@v2.2.0"}, WorkflowOrdinary},
		{"text that says secrets", []string{"echo done", "echo secrets"}, WorkflowOrdinary},
		{"a document start", []string{"name: ci\n", "---\nname: ci\n", "echo done", "echo ok"}, WorkflowOrdinary},
		{"a later major", []string{"setup-bun@v2.1.0", "setup-bun@v10"}, WorkflowOrdinary},

		{"a required job's step", []string{"go vet ./...", "go vet ./cmd/..."}, WorkflowRequiredCheck},
		{"a required job's step removed", []string{lastGoStep, ""}, WorkflowRequiredCheck},
		{"a required job's steps reordered", []string{"      - run: go vet ./...\n" + lastGoStep, lastGoStep + "      - run: go vet ./...\n"}, WorkflowRequiredCheck},
		{"a new step before a required job's last", []string{lastGoStep, "      - run: echo\n" + lastGoStep}, WorkflowRequiredCheck},
		{"a version in a required job", []string{"      - uses: actions/checkout@v7\n      - run: go vet", "      - uses: actions/checkout@v8\n      - run: go vet"}, WorkflowRequiredCheck},
		{"a step of a job a required one needs", []string{"make setup", "exit 1"}, WorkflowRequiredCheck},
		{"a new last step in a job a required one needs", add("      - run: make setup\n", "      - run: exit 1\n"), WorkflowRequiredCheck},
		{"the minutes of a job a required one needs", add("  setup:\n", "    timeout-minutes: 1\n"), WorkflowRequiredCheck},
		{"a step of a job required by its name", []string{"echo \"${{ github.sha }}\"", "true"}, WorkflowRequiredCheck},
		{"a required job removed", []string{"  titled:\n    name: Types\n    runs-on: ubuntu-24.04-arm\n    permissions: {}\n    steps:\n      - run: echo \"${{ github.sha }}\"\n", ""}, WorkflowRequiredCheck},
		{"a new job with a required name", add("jobs:\n", newJobHead+"    name: GO\n    steps:\n      - run: echo\n"), WorkflowRequiredCheck},
		{"a new job named by an expression", add("jobs:\n", newJobHead+"    name: g${{ 'o' }}\n    steps:\n      - run: echo\n"), WorkflowRequiredCheck},

		{"wider permissions", []string{"  contents: read\n", "  contents: write\n"}, WorkflowPermissions},
		{"narrower permissions", []string{"  contents: read\n", "  contents: none\n"}, WorkflowPermissions},
		{"permissions removed", []string{"permissions:\n  contents: read\n", ""}, WorkflowPermissions},
		{"a job's permissions", add(lintJob, "    permissions: write-all\n"), WorkflowPermissions},
		{"a new job with write", add("jobs:\n", newJobHead+"    permissions: {packages: write}\n    steps:\n      - run: echo\n"), WorkflowPermissions},
		{"a cloud sign-in", add(lintJob, "    permissions: {contents: read, id-token: write}\n"), WorkflowCloudSignIn},
		{"a sign-in with write", add(lintJob, "    permissions: {contents: write, id-token: write}\n"), WorkflowPermissions},
		{"a sign-in action", add(lastStep, "      - uses: Google-GitHub-Actions/auth@v3\n"), WorkflowCloudSignIn},
		{"a publisher", add(lastStep, "      - uses: docker/login-action@v4\n"), WorkflowPublisher},
		{"a secret in a run line", []string{"echo done", "echo ${{ secrets.KEY }}"}, WorkflowSecrets},
		{"a secret in another case", []string{"echo done", "echo ${{ toJSON(SeCrEtS) }}"}, WorkflowSecrets},
		{"a secret by an escape", []string{"echo done", `"echo ${{ \x73ecrets['K'] }}"`}, WorkflowSecrets},
		{"a secret on a later line", []string{"run: echo done", "run: |\n          echo\n          ${{\n          secrets.KEY }}"}, WorkflowSecrets},
		{"a secret in step env", []string{"MODE: strict", "MODE: ${{ secrets.KEY }}"}, WorkflowSecrets},
		{"a secret in job env", add(lintJob, "    env: {A: '${{ secrets.KEY }}'}\n"), WorkflowSecrets},
		{"a secret as an input", []string{"no-cache: true", "no-cache: ${{ secrets.KEY }}"}, WorkflowSecrets},
		{"a secret for a new action", add(lastStep, "      - uses: a/b@v1\n        with: {k: '${{ secrets.KEY }}'}\n"), WorkflowSecrets},
		{"a secret for an action's env", add("          no-cache: true\n", "        env: {K: '${{ secrets.KEY }}'}\n"), WorkflowSecrets},
		{"an environment", add(lintJob, "    environment: production\n"), WorkflowEnvironment},
		{"a new trigger", []string{"  pull_request:\n", "  pull_request_target:\n"}, WorkflowTrigger},
		{"a trigger's filter", []string{"[main]", "['**']"}, WorkflowTrigger},
		{"a job that calls a workflow", add("jobs:\n", "  call:\n    uses: ./.github/workflows/x.yml\n"), WorkflowReusable},
		{"a job that calls one with secrets", add("jobs:\n", "  call:\n    uses: ./.github/workflows/x.yml\n    secrets: inherit\n"), WorkflowSecrets},

		{"a job's if", add(lintJob, "    if: false\n"), WorkflowSetting},
		{"a job's continue-on-error", add(lintJob, "    continue-on-error: true\n"), WorkflowSetting},
		{"a job's needs", add(lintJob, "    needs: setup\n"), WorkflowSetting},
		{"a job's outputs", add(lintJob, "    outputs: {a: b}\n"), WorkflowSetting},
		{"a job's strategy", add(lintJob, "    strategy: {matrix: {a: [1]}}\n"), WorkflowSetting},
		{"a job's concurrency", add(lintJob, "    concurrency: x\n"), WorkflowSetting},
		{"a job's defaults", add(lintJob, "    defaults: {run: {shell: bash}}\n"), WorkflowSetting},
		{"a job's container", add(lintJob, "    container: alpine\n"), WorkflowSetting},
		{"a job's services", add(lintJob, "    services: {db: {image: x}}\n"), WorkflowSetting},
		{"a job's env", add(lintJob, "    env: {A: b}\n"), WorkflowSetting},
		{"a job's name", add(lintJob, "    name: Linting\n"), WorkflowSetting},
		{"a job's runner", []string{"ubuntu-24.04-arm", "ubuntu-24.04"}, WorkflowSetting},
		{"a step's if", add("        run: bun run lint\n", "        if: false\n"), WorkflowSetting},
		{"a step's shell", add("        run: bun run lint\n", "        shell: 'true {0}'\n"), WorkflowSetting},
		{"a step's continue-on-error", add("        run: bun run lint\n", "        continue-on-error: true\n"), WorkflowSetting},
		{"a step's id", add("        run: bun run lint\n", "        id: x\n"), WorkflowSetting},
		{"a new step with an if", add(lastStep, "      - run: echo\n        if: always()\n"), WorkflowSetting},
		{"a new job with an if", add("jobs:\n", newJobHead+"    if: false\n    steps:\n      - run: echo\n"), WorkflowSetting},
		{"the workflow's name", []string{"name: ci\n", "name: other\n"}, WorkflowSetting},
		{"the workflow's env", add("name: ci\n", "env: {A: b}\n"), WorkflowSetting},
		{"no run line", []string{"run: echo done", "run:"}, WorkflowSetting},
		{"env that is a list", []string{"          MODE: strict\n", "          - MODE\n"}, WorkflowSetting},
		{"minutes that are text", []string{"timeout-minutes: 10", "timeout-minutes: '10'"}, WorkflowSetting},
		{"minutes in octal", []string{"timeout-minutes: 10", "timeout-minutes: 010"}, WorkflowSetting},
		{"no minutes", []string{"    timeout-minutes: 10\n", ""}, WorkflowSetting},
		{"minutes from an expression", []string{"timeout-minutes: 10", "timeout-minutes: ${{ 1 }}"}, WorkflowSetting},
		{"an expression in a run line", []string{"echo done", "echo ${{ github.head_ref }}"}, WorkflowExpression},
		{"an expression in a run block", []string{"run: echo done", "run: |\n          echo\n          echo ${{ github.head_ref }}"}, WorkflowExpression},
		{"an expression in env", []string{"MODE: strict", "MODE: ${{ github.head_ref }}"}, WorkflowExpression},
		{"an expression as an env key", []string{"MODE: strict", "${{ insert }}: x"}, WorkflowExpression},
		{"env that is an expression", []string{"env:\n          MODE: strict", "env: ${{ fromJSON('{}') }}"}, WorkflowExpression},
		{"an expression in a new step's name", add(lastStep, "      - name: ${{ github.ref }}\n        run: echo\n"), WorkflowExpression},
		{"an expression in a repeated step's name", add(lastStep, "      - name: ${{ github.ref }}\n        uses: actions/checkout@v7\n"), WorkflowExpression},

		{"a new action", add(lastStep, "      - uses: a/b@v1\n"), WorkflowAction},
		{"a known action with another input", add(lastStep, "      - uses: actions/checkout@v7\n        with: {ref: x}\n"), WorkflowAction},
		{"an action's input", []string{"no-cache: true", "no-cache: false"}, WorkflowAction},
		{"an action's env", add("          no-cache: true\n", "        env: {INPUT_NO-CACHE: x}\n"), WorkflowAction},
		{"another action in its place", []string{"oven-sh/setup-bun@v2.1.0", "evil-sh/setup-bun@v2.1.0"}, WorkflowAction},
		{"a publisher in an action's place", []string{"oven-sh/setup-bun@v2.1.0", "docker/login-action@v4"}, WorkflowPublisher},
		{"a run step made a publisher", []string{"run: echo done", "uses: docker/login-action@v4"}, WorkflowPublisher},
		{"a run step made an action", []string{"run: echo done", "uses: a/b@v1"}, WorkflowAction},
		{"an action made a run step", []string{"uses: some/pinned@" + sha, "run: echo"}, WorkflowAction},
		{"a release made a commit", []string{"setup-bun@v2.1.0", "setup-bun@" + sha}, WorkflowAction},
		{"a commit made another", []string{"some/pinned@" + sha, "some/pinned@" + strings.Repeat("a", 40)}, WorkflowAction},
		{"a commit made a release", []string{"some/pinned@" + sha, "some/pinned@v3"}, WorkflowAction},
		{"a branch", []string{"setup-bun@v2.1.0", "setup-bun@main"}, WorkflowAction},
		{"a short commit of digits", []string{"setup-bun@v2.1.0", "setup-bun@1234567"}, WorkflowAction},
		{"an earlier release", []string{"setup-bun@v2.1.0", "setup-bun@v2.0.9"}, WorkflowAction},
		{"an earlier major", []string{"setup-bun@v2.1.0", "setup-bun@v1.9.9"}, WorkflowAction},

		{"a job removed", []string{"  lint:\n    runs-on: ubuntu-latest\n    timeout-minutes: 10\n    steps:\n      - uses: actions/checkout@v7\n" + bunStep + "      - uses: some/pinned@" + sha + "\n      - name: Lint\n        run: bun run lint\n        working-directory: web\n        env:\n          MODE: strict\n" + lastStep, ""}, WorkflowRemoved},
		{"a step removed", []string{lastStep, ""}, WorkflowRemoved},

		{"a comment", add("name: ci\n", "# a comment\n"), WorkflowUnclassified},
		{"quotes", []string{"name: ci\n", "name: 'ci'\n"}, WorkflowUnclassified},
		{"an anchor", []string{"MODE: strict", "MODE: &a strict"}, WorkflowUnclassified},
		{"an alias", []string{"name: Lint", "name: &a Lint", "echo done", "*a"}, WorkflowUnclassified},
		{"a merge key", []string{"MODE: strict", "<<: {MODE: x}"}, WorkflowUnclassified},
		{"a tag", []string{"echo done", "!!str echo ok"}, WorkflowUnclassified},
		{"a repeated key", add("        run: bun run lint\n", "        run: echo\n"), WorkflowUnclassified},
		{"a key repeated in another case", add("          MODE: strict\n", "          mode: x\n"), WorkflowUnclassified},
		{"a key in another case", []string{"timeout-minutes: 10", "Timeout-Minutes: 20"}, WorkflowUnclassified},
		{"a compound key", []string{"MODE: strict", "[a, b]: x"}, WorkflowUnclassified},
		{"a second document", add("      - run: echo \"${{ github.sha }}\"\n", "---\nname: x\n"), WorkflowUnclassified},
		{"a directive", []string{"name: ci\n", "%YAML 1.1\n---\nname: ci\n"}, WorkflowUnclassified},
		{"a tab", []string{"echo done", "echo\tok"}, WorkflowUnclassified},
		{"a bare carriage return", []string{"echo done", "echo ok # x\r        if: false"}, WorkflowUnclassified},
		{"a next-line character", []string{"echo done", "echo ok # x\u0085        if: false"}, WorkflowUnclassified},
		{"a line separator", []string{"echo done", "echo ok # x\u2028        if: false"}, WorkflowUnclassified},
		{"a paragraph separator", []string{"echo done", "echo ok # x\u2029        if: false"}, WorkflowUnclassified},
		{"a byte order mark", []string{"name: ci\n", "\uFEFFname: ci\n", "echo done", "echo ok"}, WorkflowUnclassified},
		{"invalid text", []string{"echo done", "echo \xff"}, WorkflowUnclassified},
		{"an unknown workflow key", add("name: ci\n", "extra: x\n"), WorkflowUnclassified},
		{"an unknown job key", add(lintJob, "    extra: x\n"), WorkflowUnclassified},
		{"an unknown step key", add("        run: bun run lint\n", "        extra: x\n"), WorkflowUnclassified},
		{"on written as a boolean", []string{"on:\n", "true:\n"}, WorkflowUnclassified},
		{"a step with run and uses", add("      - run: echo done\n", "        uses: a/b@v1\n"), WorkflowUnclassified},
		{"a job with no steps", add("jobs:\n", newJobHead), WorkflowUnclassified},
		{"steps that are a mapping", add("jobs:\n", newJobHead+"    steps: {run: echo}\n"), WorkflowUnclassified},
		{"steps that are text", add("jobs:\n", newJobHead+"    steps: x\n"), WorkflowUnclassified},
		{"a step that is a list", add(lastStep, "      - [run, echo]\n"), WorkflowUnclassified},
		{"jobs that are a list", []string{"jobs:\n", "jobs: [x]\nenv:\n"}, WorkflowUnclassified},
		{"a job that is text", add("jobs:\n", "  extra: x\n"), WorkflowUnclassified},
		{"unclosed text", []string{"echo done", "'echo"}, WorkflowUnclassified},
		{"deep nesting", []string{"MODE: strict", "MODE: " + strings.Repeat("[", 40) + strings.Repeat("]", 40)}, WorkflowUnclassified},
		{"a file over the limit", []string{"echo done", "echo " + strings.Repeat("x", maxWorkflowBytes)}, WorkflowUnclassified},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			after := edited(t, tt.edits...)
			if got := classifyWorkflowEdit(classPath, regular(classBase), regular(after), classRequired); got != tt.want {
				t.Fatalf("class = %q, want %q", got, tt.want)
			}
			// Only an edit no value shows is unclassified between files that are read.
			_, err := parseWorkflow([]byte(after))
			if unread := tt.want == WorkflowUnclassified && tt.name != "a comment" && tt.name != "quotes"; unread != (err != nil) {
				t.Fatalf("the edited file is read with error %v, want one: %v", err, unread)
			}
			if err != nil {
				if got := classifyWorkflowEdit(classPath, regular(after), regular(edited(t, "echo done", "echo ok")), classRequired); got == WorkflowOrdinary {
					t.Fatal("an edit of a file that cannot be read is ordinary")
				}
			}
		})
	}
}

// TestAnEditOfAFileThatIsNotPlainWaits makes one ordinary edit to files that
// each hold one thing CI does not give a pull request's code.
func TestAnEditOfAFileThatIsNotPlainWaits(t *testing.T) {
	for name, edits := range map[string][]string{
		"write in the workflow":     {"  contents: read\n", "  contents: write\n"},
		"read of something else":    {"  contents: read\n", "  issues: read\n"},
		"every read":                {"permissions:\n  contents: read\n", "permissions: read-all\n"},
		"permissions left empty":    {"permissions:\n  contents: read\n", "permissions:\n"},
		"permissions in capitals":   {"  contents: read\n", "  Contents: read\n"},
		"no permissions":            {"permissions:\n  contents: read\n", ""},
		"write in one job":          {"    permissions: {}\n", "    permissions: {contents: write}\n"},
		"a sign-in in one job":      {"    permissions: {}\n", "    permissions: {id-token: write}\n"},
		"an environment":            {lintJob, lintJob + "    environment: production\n"},
		"a secret":                  {"MODE: strict", "MODE: ${{ Secrets.KEY }}"},
		"a secret for the workflow": {"name: ci\n", "name: ci\nenv: {A: \"${{ secrets['A'] }}\"}\n"},
		"a called workflow":         {"jobs:\n", "jobs:\n  call:\n    runs-on: ubuntu-latest\n    uses: ./.github/workflows/x.yml\n"},
		"secrets for a job":         {lintJob, lintJob + "    secrets: inherit\n"},
		"another machine":           {"ubuntu-24.04-arm", "self-hosted"},
		"a runner from a value":     {"ubuntu-24.04-arm", "${{ vars.RUNNER }}"},
		"a list of labels":          {"ubuntu-24.04-arm", "[ubuntu-latest, big]"},
		"no runner":                 {"    runs-on: ubuntu-24.04-arm\n", ""},
		"a trusted trigger":         {"  pull_request:\n", "  pull_request_target:\n"},
		"a trusted trigger alone":   {"on:\n  pull_request:\n  push:\n    branches: [main]\n", "on: workflow_run\n"},
		"a trusted trigger listed":  {"on:\n  pull_request:\n  push:\n    branches: [main]\n", "on: [push, issue_comment]\n"},
		"no trigger":                {"on:\n  pull_request:\n  push:\n    branches: [main]\n", ""},
		"a list of no triggers":     {"on:\n  pull_request:\n  push:\n    branches: [main]\n", "on: []\n"},
	} {
		t.Run(name, func(t *testing.T) {
			before := edited(t, edits...)
			if after := strings.Replace(before, "MODE: ${{ Secrets.KEY }}", "MODE: strict", 1); after != before {
				if got := classifyWorkflowEdit(classPath, regular(before), regular(after), classRequired); got != WorkflowPrivileged {
					t.Fatalf("class = %q with the secret taken out, want %q", got, WorkflowPrivileged)
				}
			}
			after := strings.Replace(before, "echo done", "echo ok", 1)
			if got := classifyWorkflowEdit(classPath, regular(before), regular(after), classRequired); got != WorkflowPrivileged {
				t.Fatalf("class = %q, want %q", got, WorkflowPrivileged)
			}
		})
	}
}

// TestAJobTakesTheWorkflowsPermissionsOnlyWithoutItsOwn: a job's own key
// replaces the workflow's, whichever is wider.
func TestAJobTakesTheWorkflowsPermissionsOnlyWithoutItsOwn(t *testing.T) {
	file := func(top, own, run string) workflowVersion {
		return regular("on: [push, pull_request]\n" + top + "jobs:\n  a:\n    runs-on: ubuntu-latest\n" + own + "    steps:\n      - run: " + run + "\n")
	}
	for _, tt := range []struct {
		name, top, own string
		want           WorkflowClass
	}{
		{"read from the workflow", "permissions: {contents: read}\n", "", WorkflowOrdinary},
		{"nothing else named", "permissions: {contents: read, issues: none}\n", "", WorkflowOrdinary},
		{"write from the workflow", "permissions: write-all\n", "", WorkflowPrivileged},
		{"read over write", "permissions: write-all\n", "    permissions: {contents: read}\n", WorkflowOrdinary},
		{"write over read", "permissions: {contents: read}\n", "    permissions: {contents: write}\n", WorkflowPrivileged},
		{"neither", "", "", WorkflowPrivileged},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := classifyWorkflowEdit(classPath, file(tt.top, tt.own, "a"), file(tt.top, tt.own, "b"), classRequired); got != tt.want {
				t.Fatalf("class = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestAWorkflowsFileItselfDecidesFirst(t *testing.T) {
	before, after := regular(classBase), regular(edited(t, "echo done", "echo ok"))
	with := func(v workflowVersion, mode string) workflowVersion { v.Mode = mode; return v }
	for _, tt := range []struct {
		name, path    string
		before, after workflowVersion
		want          WorkflowClass
	}{
		{"yml", classPath, before, after, WorkflowOrdinary},
		{"yaml", ".github/workflows/ci.yaml", before, after, WorkflowOrdinary},
		{"added", classPath, workflowVersion{Mode: "000000"}, after, WorkflowFileShape},
		{"removed", classPath, before, workflowVersion{Mode: "000000"}, WorkflowFileShape},
		{"made a link", classPath, before, with(after, "120000"), WorkflowFileShape},
		{"was a link", classPath, with(before, "120000"), after, WorkflowFileShape},
		{"made executable", classPath, before, with(before, "100755"), WorkflowFileShape},
		{"a composite action", ".github/actions/x/action.yml", before, after, WorkflowComposite},
		{"another kind of file", ".github/workflows/ci.json", before, after, WorkflowUnclassified},
		{"an extension in capitals", ".github/workflows/ci.YML", before, after, WorkflowUnclassified},
		{"a directory below", ".github/workflows/sub/ci.yml", before, after, WorkflowUnclassified},
		{"elsewhere", "web/ci.yml", before, after, WorkflowUnclassified},
		{"nothing changed", classPath, before, before, WorkflowUnclassified},
		{"empty", classPath, before, regular(""), WorkflowUnclassified},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := classifyWorkflowEdit(tt.path, tt.before, tt.after, classRequired); got != tt.want {
				t.Fatalf("class = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestRequiredChecksAreMatchedAsGitHubNamesThem(t *testing.T) {
	after := edited(t, "bun run lint", "true")
	for _, tt := range []struct {
		name     string
		required []string
		want     WorkflowClass
	}{
		{"another job", []string{"go"}, WorkflowOrdinary},
		{"a longer name", []string{"linter"}, WorkflowOrdinary},
		{"the job", []string{"go", "Lint"}, WorkflowRequiredCheck},
		{"the job with matrix values", []string{"lint (1.2)"}, WorkflowRequiredCheck},
		{"the job calling another", []string{"lint / go"}, WorkflowRequiredCheck},
		{"an unknown list", nil, WorkflowRequiredCheck},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := classifyWorkflowEdit(classPath, regular(classBase), regular(after), tt.required); got != tt.want {
				t.Fatalf("class = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestJobsARequiredOneNeedsAreHeldThroughEveryLink writes needs as a list, in
// another case, and in a circle.
func TestJobsARequiredOneNeedsAreHeldThroughEveryLink(t *testing.T) {
	after := func(s string) workflowVersion { return regular(strings.Replace(s, "bun run lint", "true", 1)) }
	for name, edits := range map[string][]string{
		"a list":       {"needs: setup", "needs: [setup, lint]"},
		"another case": {"needs: setup", "needs: LINT"},
		"two links":    {"  setup:\n", "  setup:\n    needs: lint\n"},
		"a circle":     {"  setup:\n", "  setup:\n    needs: [go, lint]\n"},
	} {
		t.Run(name, func(t *testing.T) {
			before := edited(t, edits...)
			if got := classifyWorkflowEdit(classPath, regular(before), after(before), []string{"go"}); got != WorkflowRequiredCheck {
				t.Fatalf("class = %q, want %q", got, WorkflowRequiredCheck)
			}
		})
	}
}

// TestHostileYAMLIsRefusedQuickly bounds the time a file built to be slow takes.
func TestHostileYAMLIsRefusedQuickly(t *testing.T) {
	bomb := "a: &a [x, x, x, x, x, x, x, x, x]\n"
	for c := 'b'; c <= 'z'; c++ {
		bomb += string(c) + ": &" + string(c) + " [" + strings.TrimSuffix(strings.Repeat("*"+string(c-1)+", ", 9), ", ") + "]\n"
	}
	for name, content := range map[string]string{
		"an alias bomb":      bomb,
		"nested lists":       strings.Repeat("[", maxWorkflowBytes-1),
		"nested mappings":    strings.Repeat("{a: ", maxWorkflowBytes/4-1),
		"nested block lists": strings.Repeat("- ", maxWorkflowBytes/2-1),
		"many keys":          strings.Repeat("? ", maxWorkflowBytes/2-1),
	} {
		t.Run(name, func(t *testing.T) {
			start := time.Now()
			if got := classifyWorkflowEdit(classPath, regular(classBase), regular(content), classRequired); got != WorkflowUnclassified {
				t.Fatalf("class = %q, want %q", got, WorkflowUnclassified)
			}
			if took := time.Since(start); took > 10*time.Second {
				t.Fatalf("took %s", took)
			}
		})
	}
}

// TestEveryWorkflowHereIsReadAndOnlyTwoArePlain adds a step to one job of each
// workflow in this repository, in a job no check requires.
func TestEveryWorkflowHereIsReadAndOnlyTwoArePlain(t *testing.T) {
	paths, err := filepath.Glob(filepath.Join("..", "..", workflowsDir, "*.yml"))
	if err != nil || len(paths) == 0 {
		t.Fatalf("no workflow files: %v", err)
	}
	for _, p := range paths {
		name := filepath.Base(p)
		t.Run(name, func(t *testing.T) {
			b, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := parseWorkflow(b); err != nil {
				t.Fatalf("not read: %v", err)
			}
			after := strings.Replace(string(b), "    steps:\n", "    steps:\n      - run: echo more\n", 1)
			want := WorkflowPrivileged
			if name == "ci.yml" || name == "agent-probe.yml" {
				want = WorkflowOrdinary
			}
			if name == "run.yml" {
				// An expression names the job, so its check may be any.
				want = WorkflowRequiredCheck
			}
			if got := classifyWorkflowEdit(workflowsDir+"/"+name, regular(string(b)), regular(after), []string{"none"}); got != want {
				t.Fatalf("class = %q, want %q", got, want)
			}
			if got := classifyWorkflowEdit(workflowsDir+"/"+name, regular(string(b)), regular(after), []string{"go", "web"}); name == "ci.yml" && got != WorkflowRequiredCheck {
				t.Fatalf("class = %q with its job required, want %q", got, WorkflowRequiredCheck)
			}
		})
	}
}

// FuzzClassifyWorkflowEdit: an edit is ordinary only between two files the
// classifier reads as plain, whatever the bytes.
func FuzzClassifyWorkflowEdit(f *testing.F) {
	f.Add([]byte(classBase), []byte(strings.Replace(classBase, "echo done", "echo ok", 1)))
	f.Add([]byte(classBase), []byte("a: &a [*a]\n"))
	f.Add([]byte("on: push\n"), []byte("? [a]\n: !!binary x\n"))
	f.Fuzz(func(t *testing.T, before, after []byte) {
		if classifyWorkflowEdit(classPath, workflowVersion{regularFileMode, before}, workflowVersion{regularFileMode, after}, classRequired) != WorkflowOrdinary {
			return
		}
		for _, b := range [][]byte{before, after} {
			if w, err := parseWorkflow(b); err != nil || !w.plain() {
				t.Fatalf("an edit of a file that is not plain is ordinary: %v\n%s", err, b)
			}
			var v map[string]any
			if err := yaml.Load(b, &v); err != nil {
				t.Fatalf("an edit of a file that does not decode is ordinary: %v\n%s", err, b)
			}
		}
		if string(before) == string(after) {
			t.Fatal("no edit is ordinary")
		}
	})
}
