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

var classRepo = repoFacts{Required: []string{"go", "Types"}}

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
		{"a fixed expression in a run line", []string{"echo done", "echo ${{ github.sha }}"}, WorkflowOrdinary},
		{"a new last step", add(lastStep, "      - name: More\n        run: echo more\n        env: {A: b}\n"), WorkflowOrdinary},
		{"a new first step", []string{lastStep, "      - run: echo first\n" + lastStep}, WorkflowOrdinary},
		{"a new last step in a required job", add(lastGoStep, "      - run: go mod verify\n"), WorkflowOrdinary},
		{"a repeat of an action step", add(lastGoStep, "      - name: Bun\n"+strings.Replace(bunStep, "- uses", "  uses", 1)), WorkflowRequiredCheck},
		{"a new job", add("jobs:\n", newJobHead+"    name: Extra\n    timeout-minutes: 5\n    permissions: {contents: read}\n    steps:\n      - uses: actions/checkout@v7\n      - run: make extra\n"), WorkflowOrdinary},
		{"a later release", []string{"setup-bun@v2.1.0", "setup-bun@v2.2.0"}, WorkflowOrdinary},
		{"a later major with parts", []string{"setup-bun@v2.1.0", "setup-bun@v3.0.0"}, WorkflowOrdinary},
		{"a release's own major", []string{"setup-bun@v2.1.0", "setup-bun@v2"}, WorkflowOrdinary},
		{"a part added to a release", []string{"      - uses: actions/checkout@v7\n" + bunStep, "      - uses: actions/checkout@v7.0.1\n" + bunStep}, WorkflowAction},
		{"a later release in another case", []string{"oven-sh/setup-bun@v2.1.0", "Oven-SH/setup-bun@v2.2.0"}, WorkflowOrdinary},
		{"text that says secrets", []string{"echo done", "echo secrets"}, WorkflowOrdinary},
		{"a document start", []string{"name: ci\n", "---\nname: ci\n", "echo done", "echo ok"}, WorkflowOrdinary},
		{"a later major", []string{"setup-bun@v2.1.0", "setup-bun@v10"}, WorkflowOrdinary},

		{"an action after a required job's last step", add(lastGoStep, "      - uses: actions/checkout@v7\n"), WorkflowRequiredCheck},
		{"a new last step in a required job that may not fail", add(lastGoStep, "      - run: echo\n        continue-on-error: true\n"), WorkflowRequiredCheck},
		{"a new last step in a required job on a failure", add(lastGoStep, "      - run: echo\n        if: failure()\n"), WorkflowRequiredCheck},
		{"a required job's if", add("    needs: setup\n", "    if: false\n"), WorkflowRequiredCheck},
		{"what starts a required job", []string{"  pull_request:\n", ""}, WorkflowRequiredCheck},
		{"defaults for a required job", add("name: ci\n", "defaults: {run: {shell: 'true {0}'}}\n"), WorkflowRequiredCheck},
		{"concurrency for a required job", add("name: ci\n", "concurrency: x\n"), WorkflowRequiredCheck},
		{"a new job named with a space at its end", add("jobs:\n", newJobHead+"    name: 'x '\n    steps:\n      - run: echo\n"), WorkflowRequiredCheck},
		{"a new job named in other letters", add("jobs:\n", newJobHead+"    name: g\u043e\n    steps:\n      - run: echo\n"), WorkflowRequiredCheck},
		{"a new job with a long name", add("jobs:\n", newJobHead+"    name: "+strings.Repeat("x", 101)+"\n    steps:\n      - run: echo\n"), WorkflowRequiredCheck},
		{"a new job with a name of 100", add("jobs:\n", newJobHead+"    name: "+strings.Repeat("x", 100)+"\n    steps:\n      - run: echo\n"), WorkflowOrdinary},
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
		{"narrower permissions", []string{"  contents: read\n", "  contents: none\n"}, WorkflowOrdinary},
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
		{"a call of another repository's workflow", add("jobs:\n", "  call:\n    uses: a/b/.github/workflows/x.yml@v1\n"), WorkflowReusable},
		{"a schedule", add("  pull_request:\n", "  schedule: [{cron: '0 0 * * *'}]\n"), WorkflowTrigger},
		{"a new trigger", []string{"  pull_request:\n", "  pull_request_target:\n"}, WorkflowTrigger},
		{"a trigger's filter", []string{"[main]", "['**']"}, WorkflowTrigger},
		{"a job that calls a workflow", add("jobs:\n", "  call:\n    uses: ./.github/workflows/x.yml\n"), WorkflowOrdinary},
		{"a job that calls one with secrets", add("jobs:\n", "  call:\n    uses: ./.github/workflows/x.yml\n    secrets: inherit\n"), WorkflowSecrets},

		{"a job's if", add(lintJob, "    if: false\n"), WorkflowOrdinary},
		{"a job's continue-on-error", add(lintJob, "    continue-on-error: true\n"), WorkflowGuard},
		{"a job's needs", add(lintJob, "    needs: setup\n"), WorkflowOrdinary},
		{"a job's outputs", add(lintJob, "    outputs: {a: b}\n"), WorkflowOrdinary},
		{"a job's strategy", add(lintJob, "    strategy: {matrix: {a: [1]}}\n"), WorkflowOrdinary},
		{"a job's concurrency", add(lintJob, "    concurrency: x\n"), WorkflowOrdinary},
		{"a job's defaults", add(lintJob, "    defaults: {run: {shell: bash}}\n"), WorkflowOrdinary},
		{"a job's container", add(lintJob, "    container: alpine\n"), WorkflowAction},
		{"a job's services", add(lintJob, "    services: {db: {image: x}}\n"), WorkflowAction},
		{"a job's env", add(lintJob, "    env: {A: b}\n"), WorkflowOrdinary},
		{"a job's name", add(lintJob, "    name: Linting\n"), WorkflowOrdinary},
		{"a job's runner", []string{"ubuntu-24.04-arm", "ubuntu-24.04"}, WorkflowRequiredCheck},
		{"a step's if", add("        run: bun run lint\n", "        if: false\n"), WorkflowOrdinary},
		{"a step's shell", add("        run: bun run lint\n", "        shell: 'true {0}'\n"), WorkflowOrdinary},
		{"a step's continue-on-error", add("        run: bun run lint\n", "        continue-on-error: true\n"), WorkflowOrdinary},
		{"a step's id", add("        run: bun run lint\n", "        id: x\n"), WorkflowOrdinary},
		{"a new step with an if", add(lastStep, "      - run: echo\n        if: always()\n"), WorkflowOrdinary},
		{"a new job with an if", add("jobs:\n", newJobHead+"    if: false\n    steps:\n      - run: echo\n"), WorkflowOrdinary},
		{"the workflow's name", []string{"name: ci\n", "name: other\n"}, WorkflowOrdinary},
		{"the workflow's env", add("name: ci\n", "env: {A: b}\n"), WorkflowRequiredCheck},
		{"no run line", []string{"run: echo done", "run:"}, WorkflowSetting},
		{"env that is a list", []string{"          MODE: strict\n", "          - MODE\n"}, WorkflowOrdinary},
		{"minutes that are text", []string{"timeout-minutes: 10", "timeout-minutes: '10'"}, WorkflowSetting},
		{"a runner GitHub does not host", add("jobs:\n", "  extra:\n    runs-on: self-hosted\n    steps:\n      - run: echo\n"), WorkflowBranchPower},
		{"six hours", []string{"timeout-minutes: 10", "timeout-minutes: 360"}, WorkflowOrdinary},
		{"over six hours", []string{"timeout-minutes: 10", "timeout-minutes: 361"}, WorkflowSetting},
		{"a step over six hours", add("        run: bun run lint\n", "        timeout-minutes: 361\n"), WorkflowSetting},
		{"no minutes at all", []string{"timeout-minutes: 10", "timeout-minutes: 0"}, WorkflowSetting},
		{"minutes in octal", []string{"timeout-minutes: 10", "timeout-minutes: 010"}, WorkflowSetting},
		{"no minutes", []string{"    timeout-minutes: 10\n", ""}, WorkflowOrdinary},
		{"minutes from an expression", []string{"timeout-minutes: 10", "timeout-minutes: ${{ 1 }}"}, WorkflowSetting},
		{"an expression in a run line", []string{"echo done", "echo ${{ github.head_ref }}"}, WorkflowExpression},
		{"an expression in a run block", []string{"run: echo done", "run: |\n          echo\n          echo ${{ github.head_ref }}"}, WorkflowExpression},
		{"an expression in env", []string{"MODE: strict", "MODE: ${{ github.head_ref }}"}, WorkflowOrdinary},
		{"an expression as an env key", []string{"MODE: strict", "${{ insert }}: x"}, WorkflowExpression},
		{"env that is an expression", []string{"env:\n          MODE: strict", "env: ${{ fromJSON('{}') }}"}, WorkflowOrdinary},
		{"an expression in a new step's name", add(lastStep, "      - name: ${{ github.ref }}\n        run: echo\n"), WorkflowOrdinary},
		{"an expression in a repeated step's name", add(lastStep, "      - name: ${{ github.ref }}\n        uses: actions/checkout@v7\n"), WorkflowOrdinary},

		{"a value in a run line", []string{"echo done", "echo ${{ inputs.x }}"}, WorkflowExpression},
		{"a whole context in env", []string{"MODE: strict", "MODE: ${{ toJSON(github) }}"}, WorkflowExpression},
		{"a whole unknown context in env", []string{"MODE: strict", "MODE: ${{ toJSON(vars) }}"}, WorkflowExpression},
		{"an expression that never ends", []string{"MODE: strict", "MODE: '${{ github.sha'"}, WorkflowSecrets},
		{"an expression that ends inside text", []string{"echo done", "echo ${{ '}}' || github.head_ref }}"}, WorkflowExpression},
		{"an outsider's text in PATH", []string{"MODE: strict", "PATH: ${{ github.head_ref }}"}, WorkflowExpression},
		{"an outsider's text as an input", []string{"MODE: strict", "INPUT_REF: ${{ github.head_ref }}"}, WorkflowExpression},
		{"an outsider's text for a script to read by name", []string{"MODE: strict", "SHA: ${{ github.head_ref }}"}, WorkflowExpression},
		{"an outsider's text for a called workflow", add("jobs:\n", "  call:\n    uses: ./.github/workflows/x.yml\n    with: {a: '${{ github.head_ref }}'}\n"), WorkflowExpression},
		{"an expression as a shell", add("        run: bun run lint\n", "        shell: ${{ github.head_ref }}\n"), WorkflowExpression},
		{"an expression as a default shell", add(lintJob, "    defaults: {run: {shell: '${{ github.head_ref }}'}}\n"), WorkflowExpression},
		{"an action's script", add("          no-cache: true\n", "          script: ${{ github.head_ref }}\n"), WorkflowExpression},

		{"a new action", add(lastStep, "      - uses: a/b@v1\n"), WorkflowAction},
		{"a known action with another input", add(lastStep, "      - uses: actions/checkout@v7\n        with: {ref: x}\n"), WorkflowOrdinary},
		{"an action's input", []string{"no-cache: true", "no-cache: false"}, WorkflowOrdinary},
		{"an action's env", add("          no-cache: true\n", "        env: {INPUT_NO-CACHE: x}\n"), WorkflowOrdinary},
		{"a step's setting from a whole context", add("        run: bun run lint\n", "        continue-on-error: ${{ toJSON(vars) }}\n"), WorkflowExpression},
		{"a job's env from a whole context", add(lintJob, "    env: {A: '${{ toJSON(vars) }}'}\n"), WorkflowExpression},
		{"a sign-in to one cloud", add(lastStep, "      - uses: aws-actions/configure-aws-credentials@v4\n"), WorkflowCloudSignIn},
		{"a sign-in to another", add(lastStep, "      - uses: azure/login@v2\n"), WorkflowCloudSignIn},
		{"an image pushed", add(lastStep, "      - uses: docker/build-push-action@v6\n"), WorkflowPublisher},
		{"a release published", add(lastStep, "      - uses: softprops/action-gh-release@v2\n"), WorkflowPublisher},
		{"a package published", add(lastStep, "      - uses: pypa/gh-action-pypi-publish@v1\n"), WorkflowPublisher},
		{"a site published", add(lastStep, "      - uses: actions/deploy-pages@v4\n"), WorkflowPublisher},
		{"one minute", []string{"timeout-minutes: 10", "timeout-minutes: 1"}, WorkflowOrdinary},
		{"another action in its place", []string{"oven-sh/setup-bun@v2.1.0", "evil-sh/setup-bun@v2.1.0"}, WorkflowAction},
		{"a publisher in an action's place", []string{"oven-sh/setup-bun@v2.1.0", "docker/login-action@v4"}, WorkflowPublisher},
		{"a run step made a publisher", []string{"run: echo done", "uses: docker/login-action@v4"}, WorkflowPublisher},
		{"a run step made an action", []string{"run: echo done", "uses: a/b@v1"}, WorkflowAction},
		{"an action made a run step", []string{"uses: some/pinned@" + sha, "run: echo"}, WorkflowOrdinary},
		{"a release made a commit", []string{"setup-bun@v2.1.0", "setup-bun@" + sha}, WorkflowAction},
		{"a commit made another", []string{"some/pinned@" + sha, "some/pinned@" + strings.Repeat("a", 40)}, WorkflowAction},
		{"a commit made a release", []string{"some/pinned@" + sha, "some/pinned@v3"}, WorkflowAction},
		{"a branch", []string{"setup-bun@v2.1.0", "setup-bun@main"}, WorkflowAction},
		{"a short commit of digits", []string{"setup-bun@v2.1.0", "setup-bun@1234567"}, WorkflowAction},
		{"an earlier release", []string{"setup-bun@v2.1.0", "setup-bun@v2.0.9"}, WorkflowAction},
		{"an earlier major", []string{"setup-bun@v2.1.0", "setup-bun@v1.9.9"}, WorkflowAction},

		{"a job removed", []string{"  lint:\n    runs-on: ubuntu-latest\n    timeout-minutes: 10\n    steps:\n      - uses: actions/checkout@v7\n" + bunStep + "      - uses: some/pinned@" + sha + "\n      - name: Lint\n        run: bun run lint\n        working-directory: web\n        env:\n          MODE: strict\n" + lastStep, ""}, WorkflowOrdinary},
		{"a step removed", []string{lastStep, ""}, WorkflowOrdinary},

		{"a comment", add("name: ci\n", "# a comment\n"), WorkflowOrdinary},
		{"quotes", []string{"name: ci\n", "name: 'ci'\n"}, WorkflowOrdinary},
		{"a bare tag", []string{"echo done", "! echo ok"}, WorkflowUnclassified},
		{"a job id with a space", add("jobs:\n", "  'a b':\n    runs-on: ubuntu-latest\n    steps:\n      - run: echo\n"), WorkflowUnclassified},
		{"a job id that starts with a digit", add("jobs:\n", "  1a:\n    runs-on: ubuntu-latest\n    steps:\n      - run: echo\n"), WorkflowUnclassified},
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
			if got := classifyWorkflowEdit(classPath, regular(classBase), regular(after), classRepo); got != tt.want {
				t.Fatalf("class = %q, want %q", got, tt.want)
			}
			// Only a file that cannot be read is unclassified.
			_, err := parseWorkflow([]byte(after))
			if unread := tt.want == WorkflowUnclassified; unread != (err != nil) {
				t.Fatalf("the edited file is read with error %v, want one: %v", err, unread)
			}
			if err != nil {
				if got := classifyWorkflowEdit(classPath, regular(after), regular(edited(t, "echo done", "echo ok")), classRepo); got == WorkflowOrdinary {
					t.Fatal("an edit of a file that cannot be read is ordinary")
				}
			}
		})
	}
}

// powerBase is a file main runs with keys: each job holds one kind of power.
const powerBase = `name: deploy
on:
  push:
    branches: [main]
    paths: [infra/**]
  schedule:
    - cron: "0 1 * * *"
concurrency: deploy
permissions: {}
jobs:
  build:
    runs-on: ubuntu-latest
    outputs:
      ref: ${{ steps.image.outputs.ref }}
    steps:
      - id: image
        run: echo build
  ship:
    needs: build
    if: github.ref == 'refs/heads/main' && github.actor != 'x'
    runs-on: ubuntu-latest
    environment: production
    concurrency: ship
    permissions:
      contents: read
      issues: write
      id-token: write
    steps:
      - uses: actions/checkout@0c5077e51419868618aeaa5fe8019c62421857d6
        with:
          persist-credentials: false
      - id: app
        uses: actions/create-github-app-token@1c5077e51419868618aeaa5fe8019c62421857d6
        with:
          app-id: "1"
          permission-contents: write
      - uses: google-github-actions/auth@2c5077e51419868618aeaa5fe8019c62421857d6
        if: steps.app.outcome == 'success'
        with:
          service_account: a
      - name: Apply
        if: steps.app.outcome == 'success'
        run: tofu apply
      - name: Tell
        run: ./tell "${{ needs.build.outputs.ref }}"
        env:
          KEY: ${{ secrets.KEY }}
          GH_TOKEN: ${{ steps.app.outputs.token }}
      - run: echo done
  read:
    runs-on: ubuntu-latest
    steps:
      - uses: a/tagged@v1
`

// TestAnEditOfAFileWithPowerIsJudgedByWhatItChanges: the file's own keys hold
// nothing back; power added and guards taken off do.
func TestAnEditOfAFileWithPowerIsJudgedByWhatItChanges(t *testing.T) {
	const (
		pinnedA = "a/b@3c5077e51419868618aeaa5fe8019c62421857d6"
		last    = "      - run: echo done\n"
		readJob = "  read:\n    runs-on: ubuntu-latest\n"
	)
	for _, tt := range []struct {
		name, from, to string
		want           WorkflowClass
	}{
		{"a run line beside a key", "run: tofu apply", "run: tofu apply -no-color", WorkflowOrdinary},
		{"a script that already read a value", "./tell \"", "./tell -v \"${{ needs.build.outputs.ref }}\" \"", WorkflowOrdinary},
		{"literal env beside a key", "          KEY: ", "          MODE: x\n          KEY: ", WorkflowOrdinary},
		{"a comment", "name: deploy\n", "name: deploy # x\n", WorkflowOrdinary},
		{"a new step", last, last + "      - run: echo more\n", WorkflowOrdinary},
		{"a repeat of a pinned action", last, last + "      - uses: actions/checkout@0c5077e51419868618aeaa5fe8019c62421857d6\n", WorkflowOrdinary},
		{"an action pinned elsewhere on main", last, last + "      - uses: " + pinnedA + "\n", WorkflowOrdinary},
		{"a secret taken out", "          KEY: ${{ secrets.KEY }}\n", "", WorkflowOrdinary},
		{"a permission taken out", "      issues: write\n", "", WorkflowOrdinary},
		{"a permission lowered", "issues: write", "issues: read", WorkflowOrdinary},
		{"a stricter if", " && github.actor != 'x'", " && github.actor != 'x' && github.run_attempt == 1", WorkflowOrdinary},
		{"another need", "needs: build", "needs: [build, read]", WorkflowOrdinary},
		{"an App token narrowed", "permission-contents: write", "permission-contents: read", WorkflowOrdinary},
		{"a trigger taken out", "  schedule:\n    - cron: \"0 1 * * *\"\n", "", WorkflowOrdinary},
		{"a new job that reads", "jobs:\n", "jobs:\n  extra:\n    runs-on: ubuntu-latest\n    permissions: {contents: read}\n    steps:\n      - run: echo\n", WorkflowOrdinary},

		{"a permission", "      issues: write\n", "      issues: write\n      checks: read\n", WorkflowPermissions},
		{"a permission raised", "contents: read", "contents: write", WorkflowPermissions},
		{"a new job with every read", "jobs:\n", "jobs:\n  extra:\n    runs-on: ubuntu-latest\n    permissions: read-all\n    steps:\n      - run: echo\n", WorkflowPermissions},
		{"a job's permissions left to the default", "permissions: {}\n", "", WorkflowPermissions},
		{"an App token widened", "          permission-contents: write\n", "          permission-contents: write\n          permission-issues: write\n", WorkflowPermissions},
		{"an App token with every permission", "          permission-contents: write\n", "", WorkflowPermissions},
		{"another App", "app-id: \"1\"", "app-id: \"2\"", WorkflowPermissions},
		{"another App token", last, last + "      - uses: actions/create-github-app-token@1c5077e51419868618aeaa5fe8019c62421857d6\n", WorkflowPermissions},
		{"a sign-in for another job", readJob, readJob + "    permissions: {id-token: write}\n", WorkflowCloudSignIn},
		{"another identity", "service_account: a", "service_account: b", WorkflowCloudSignIn},
		{"a second sign-in", last, last + "      - uses: google-github-actions/auth@2c5077e51419868618aeaa5fe8019c62421857d6\n", WorkflowCloudSignIn},
		{"a new secret", "secrets.KEY", "secrets.OTHER", WorkflowSecrets},
		{"a secret for another step", last, last + "        env: {K: '${{ secrets.KEY }}'}\n", WorkflowSecrets},
		{"an App token for another step", last, last + "        env: {K: '${{ steps.app.outputs.token }}'}\n", WorkflowSecrets},
		{"every step's outputs", last, last + "        env: {K: '${{ toJSON(steps) }}'}\n", WorkflowSecrets},
		{"the write token for another step", last, last + "        env: {K: '${{ github.token }}'}\n", WorkflowSecrets},
		{"the write token by an index", last, last + "        env: {K: \"${{ github['token'] }}\"}\n", WorkflowSecrets},
		{"the read token for a step", "      - uses: a/tagged@v1\n", "      - uses: a/tagged@v1\n        env: {K: '${{ github.token }}'}\n", WorkflowOrdinary},
		{"a secret as an output", "      ref: ${{ steps", "      key: ${{ secrets.KEY }}\n      ref: ${{ steps", WorkflowSecrets},
		{"another environment", "environment: production", "environment: other", WorkflowEnvironment},
		{"an environment taken off", "    environment: production\n", "", WorkflowEnvironment},
		{"a publisher", last, last + "      - uses: docker/login-action@4c5077e51419868618aeaa5fe8019c62421857d6\n", WorkflowPublisher},
		{"a new trigger", "  schedule:", "  release:\n  schedule:", WorkflowTrigger},
		{"more paths", "[infra/**]", "[infra/**, web/**]", WorkflowTrigger},
		{"no paths", "    paths: [infra/**]\n", "", WorkflowTrigger},
		{"another tag of a publisher's image", "      - uses: a/tagged@v1\n", "      - uses: docker/login-action@v1\n", WorkflowPublisher},
		{"every need's outputs as an output", "ref: ${{ steps.image.outputs.ref }}", "ref: ${{ toJSON(needs) }}", WorkflowExpression},
		{"a job named by a whole context", readJob, readJob + "    name: ${{ toJSON(vars) }}\n", WorkflowExpression},
		{"a matrix for a job with power", "    environment: production\n", "    environment: production\n    strategy: {matrix: {a: [1]}}\n", WorkflowOrdinary},
		{"a queue for a job without", readJob, readJob + "    concurrency: read\n", WorkflowOrdinary},
		{"a queue named by a whole context", readJob, readJob + "    concurrency: ${{ toJSON(vars) }}\n", WorkflowExpression},
		{"true and null in an expression", last, last + "        env: {A: '${{ true && false || null }}'}\n", WorkflowOrdinary},
		{"reading who a run is", readJob, readJob + "    permissions: {id-token: read}\n", WorkflowCloudSignIn},
		{"a list of no paths", "[infra/**]", "[]", WorkflowTrigger},
		{"every path but some", "[infra/**]", "['!infra/**']", WorkflowTrigger},
		{"another time", "0 1 * * *", "* * * * *", WorkflowTrigger},
		{"an if taken off", "    if: github.ref == 'refs/heads/main' && github.actor != 'x'\n", "", WorkflowGuard},
		{"part of an if taken off", " && github.actor != 'x'", "", WorkflowGuard},
		{"an if made looser", " && github.actor != 'x'", " && github.actor != 'x' || true", WorkflowGuard},
		{"an if that runs after a failure", " && github.actor != 'x'", " && github.actor != 'x' && always()", WorkflowGuard},
		{"a need taken off", "    needs: build\n", "", WorkflowGuard},
		{"a job's queue", "    concurrency: ship\n", "", WorkflowGuard},
		{"the workflow's queue", "concurrency: deploy\n", "", WorkflowGuard},
		{"a sign-in step's if", "        if: steps.app.outcome == 'success'\n        with:", "        with:", WorkflowGuard},
		{"a step's if in a job signed in", "        if: steps.app.outcome == 'success'\n        run:", "        run:", WorkflowGuard},
		{"a checkout that keeps its token", "        with:\n          persist-credentials: false\n", "", WorkflowGuard},
		{"a checkout of another ref", "          persist-credentials: false\n", "          persist-credentials: false\n          ref: x\n", WorkflowAction},
		{"a known action by its tag", last, last + "      - uses: a/tagged@v1\n", WorkflowAction},
		{"an action's new commit", "checkout@0c5", "checkout@9c5", WorkflowAction},
		{"a later release where no power is", "a/tagged@v1", "a/tagged@v2", WorkflowOrdinary},
		{"another machine", readJob, "  read:\n    runs-on: self-hosted\n", WorkflowSetting},
		{"an outsider's text in a script", "echo done", "echo ${{ github.event.head_commit.message }}", WorkflowExpression},
		{"an outsider's text as an output a script reads", "ref: ${{ steps.image.outputs.ref }}", "ref: ${{ github.head_ref }}", WorkflowExpression},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if strings.Count(powerBase, tt.from) != 1 {
				t.Fatalf("%q is in the base %d times, want once", tt.from, strings.Count(powerBase, tt.from))
			}
			after := strings.Replace(powerBase, tt.from, tt.to, 1)
			if _, err := parseWorkflow([]byte(after)); err != nil {
				t.Fatal(err)
			}
			repo := repoFacts{Required: []string{"none"}, Actions: []string{pinnedA}}
			if got := classifyWorkflowEdit(classPath, regular(powerBase), regular(after), repo); got != tt.want {
				t.Fatalf("class = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestATriggerMayOnlyFireLess changes one event's settings.
func TestATriggerMayOnlyFireLess(t *testing.T) {
	for _, tt := range []struct {
		name, from, to string
		want           WorkflowClass
	}{
		{"fewer branches", "{push: {branches: [main, x]}}", "{push: {branches: [main]}}", WorkflowOrdinary},
		{"fewer tags", "{push: {tags: [a, b]}}", "{push: {tags: [a]}}", WorkflowOrdinary},
		{"fewer types", "{issues: {types: [opened, closed]}}", "{issues: {types: [opened]}}", WorkflowOrdinary},
		{"fewer paths", "{push: {paths: [a, b]}}", "{push: {paths: [a]}}", WorkflowOrdinary},
		{"only some paths", "{push: {branches: [main]}}", "{push: {branches: [main], paths: [a]}}", WorkflowOrdinary},
		{"a branch filter beside tags", "{push: {tags: [a]}}", "{push: {tags: [a], branches: [main]}}", WorkflowTrigger},
		{"a branch more", "{push: {branches: [main]}}", "{push: {branches: [main, x]}}", WorkflowTrigger},
		{"a branch left out no longer", "{push: {branches: ['*', '!x']}}", "{push: {branches: ['*']}}", WorkflowTrigger},
		{"paths ignored no longer", "{push: {paths-ignore: [a, b]}}", "{push: {paths-ignore: [a]}}", WorkflowTrigger},
		{"another event", "{push: }", "{push: , pull_request: }", WorkflowTrigger},
		{"an event as a list", "{push: }", "[push]", WorkflowOrdinary},
		{"a dispatch's inputs", "{workflow_dispatch: }", "{workflow_dispatch: {inputs: {a: {type: string}}}}", WorkflowOrdinary},
		{"inputs where there are none", "{push: }", "{push: {inputs: {a: b}}}", WorkflowTrigger},
		{"a schedule made a setting", "{schedule: [{cron: '0 0 * * *'}]}", "{schedule: }", WorkflowTrigger},
		{"a call", "{push: }", "{push: , workflow_call: {inputs: {a: {type: string}}}}", WorkflowOrdinary},
		{"a call given a secret the file named", "{push: }", "{push: , workflow_call: {secrets: {OLD: {required: true}}}}", WorkflowOrdinary},
		{"a call given another secret", "{push: }", "{push: , workflow_call: {secrets: {NEW: {required: true}}}}", WorkflowSecrets},
		{"a call that asked already", "{workflow_call: {secrets: {NEW: {required: true}}}}", "{workflow_call: {secrets: {NEW: {required: false}}}}", WorkflowOrdinary},
	} {
		t.Run(tt.name, func(t *testing.T) {
			file := func(on string) workflowVersion {
				return regular("on: " + on + "\npermissions: {}\njobs:\n  a:\n    runs-on: ubuntu-latest\n    steps:\n      - run: ./a\n        env: {A: '${{ secrets.old }}'}\n      - uses: actions/checkout@v7\n        with: {repository: a/b, ref: c}\n")
			}
			repo := repoFacts{Required: []string{"none"}, KeysOnMainOnly: true}
			if got := classifyWorkflowEdit(classPath, file(tt.from), file(tt.to), repo); got != tt.want {
				t.Fatalf("class = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestAPublishersInputsWaitWhereItHasPower: what is published, and where, is an input.
func TestAPublishersInputsWaitWhereItHasPower(t *testing.T) {
	for level, want := range map[string]WorkflowClass{"write": WorkflowPublisher, "none": WorkflowOrdinary} {
		file := func(tag string) workflowVersion {
			return regular("on: schedule\njobs:\n  a:\n    runs-on: ubuntu-latest\n    permissions: {packages: " + level + "}\n    steps:\n      - uses: docker/build-push-action@v6\n        with: {tags: " + tag + "}\n")
		}
		if got := classifyWorkflowEdit(classPath, file("a"), file("b"), classRepo); got != want {
			t.Errorf("packages: %s: class = %q, want %q", level, got, want)
		}
	}
}

func TestAnAppTokensPermissionsMayOnlyFall(t *testing.T) {
	file := func(with string) workflowVersion {
		return regular("on: schedule\npermissions: {}\njobs:\n  a:\n    runs-on: ubuntu-latest\n    steps:\n      - uses: actions/create-github-app-token@v3\n        with: {" + with + "}\n")
	}
	const two = "permission-contents: read, permission-issues: write"
	for with, want := range map[string]WorkflowClass{
		"permission-contents: read":                            WorkflowOrdinary,
		"permission-contents: read, permission-issues: read":   WorkflowOrdinary,
		"permission-contents: write, permission-issues: write": WorkflowPermissions,
		"permission-contents: read, permission-checks: read":   WorkflowPermissions,
		two + ", repositories: other":                          WorkflowPermissions,
		"owner: x":                                             WorkflowPermissions,
	} {
		if got := classifyWorkflowEdit(classPath, file(two), file(with), classRepo); got != want {
			t.Errorf("%s: class = %q, want %q", with, got, want)
		}
	}
}

// TestACheckoutMayRepeatWhatTheFileChecksOut: a ref or repository the file never
// checked out waits in a job with power.
func TestACheckoutMayRepeatWhatTheFileChecksOut(t *testing.T) {
	const pinnedCheckout = "      - uses: actions/checkout@0c5077e51419868618aeaa5fe8019c62421857d6\n"
	base := "on: schedule\npermissions: {contents: write}\njobs:\n  a:\n    runs-on: ubuntu-latest\n    steps:\n" + pinnedCheckout + "        with: {ref: r, repository: o/r, persist-credentials: false}\n"
	for with, want := range map[string]WorkflowClass{
		"{ref: r}":                      WorkflowOrdinary,
		"{ref: r, repository: o/r}":     WorkflowOrdinary,
		"{fetch-depth: 0}":              WorkflowOrdinary,
		"{persist-credentials: true}":   WorkflowOrdinary, // as a new checkout is without it
		"{ref: r, repository: other/r}": WorkflowAction,
		"{ref: s, repository: o/r}":     WorkflowAction,
	} {
		if got := classifyWorkflowEdit(classPath, regular(base), regular(base+pinnedCheckout+"        with: "+with+"\n"), classRepo); got != want {
			t.Errorf("%s: class = %q, want %q", with, got, want)
		}
	}
}

// TestACalledWorkflowsSecretsAreCounted passes secrets to a workflow in this repository.
func TestACalledWorkflowsSecretsAreCounted(t *testing.T) {
	file := func(rest string) workflowVersion {
		return regular("on: schedule\npermissions: {}\njobs:\n  a:\n    uses: ./.github/workflows/x.yml\n" + rest)
	}
	for _, tt := range []struct {
		name, from, to string
		want           WorkflowClass
	}{
		{"every secret", "", "    secrets: inherit\n", WorkflowSecrets},
		{"every secret for one", "    secrets: {A: '${{ secrets.A }}'}\n", "    secrets: inherit\n", WorkflowSecrets},
		{"one for another", "    secrets: {A: '${{ secrets.A }}'}\n", "    secrets: {A: '${{ secrets.B }}'}\n", WorkflowSecrets},
		{"one fewer", "    secrets: {A: '${{ secrets.A }}', B: '${{ secrets.B }}'}\n", "    secrets: {A: '${{ secrets.A }}'}\n", WorkflowOrdinary},
		{"an input", "", "    with: {a: b, c: '${{ inputs.d }}'}\n", WorkflowOrdinary},
		{"an input beside an outsider's", "    with: {a: '${{ github.head_ref }}'}\n", "    with: {a: '${{ github.head_ref }}', b: c}\n", WorkflowOrdinary},
		{"an input of a whole context", "", "    with: {a: '${{ toJSON(vars) }}'}\n", WorkflowExpression},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := classifyWorkflowEdit(classPath, file(tt.from), file(tt.to), classRepo); got != tt.want {
				t.Fatalf("class = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestAFileABranchCanRunWithPowerWaits makes one ordinary edit to files that
// differ in what starts them and what they hold.
func TestAFileABranchCanRunWithPowerWaits(t *testing.T) {
	const (
		write  = "    permissions: {contents: write}\n"
		secret = "    permissions: {}\n    env: {A: '${{ secrets.A }}'}\n"
		signIn = "    permissions: {id-token: write}\n"
		inEnv  = "    permissions: {}\n    environment: production\n"
		guard  = "    if: github.ref == 'refs/heads/main'\n"
	)
	for _, tt := range []struct {
		name, on, job string
		told, want    WorkflowClass // told is with keys known to be refused off main
	}{
		{"a read token", "pull_request", "    permissions: {contents: read}\n", WorkflowOrdinary, WorkflowOrdinary},
		{"a write token", "pull_request", write, WorkflowBranchPower, WorkflowBranchPower},
		{"the default token", "push", "", WorkflowBranchPower, WorkflowBranchPower},
		{"a dispatch", "workflow_dispatch", write, WorkflowBranchPower, WorkflowBranchPower},
		{"a call", "workflow_call", write, WorkflowBranchPower, WorkflowBranchPower},
		{"an event not known", "release", write, WorkflowBranchPower, WorkflowBranchPower},
		{"every push", "{push: }", write, WorkflowBranchPower, WorkflowBranchPower},
		{"pushes to main and others", "{push: {branches: [main, x]}}", write, WorkflowBranchPower, WorkflowBranchPower},
		{"pushes to main and tags", "{push: {branches: [main], tags: ['*']}}", write, WorkflowBranchPower, WorkflowBranchPower},
		{"pushes to main and all but some tags", "{push: {branches: [main], tags-ignore: [x]}}", write, WorkflowBranchPower, WorkflowBranchPower},
		{"pushes to main", "{push: {branches: [main]}}", write, WorkflowOrdinary, WorkflowOrdinary},
		{"main's own copy", "[schedule, pull_request_target, workflow_run, issues, issue_comment, repository_dispatch]", write, WorkflowOrdinary, WorkflowOrdinary},
		{"main's own copy and a branch's", "[schedule, push]", write, WorkflowBranchPower, WorkflowBranchPower},
		{"a job for main only", "push", write + guard, WorkflowOrdinary, WorkflowOrdinary},
		{"a job for main or others", "push", write + "    if: github.ref == 'refs/heads/main' || true\n", WorkflowBranchPower, WorkflowBranchPower},
		{"a job for main in part of an or", "push", write + "    if: github.ref == 'refs/heads/main' && true || true\n", WorkflowBranchPower, WorkflowBranchPower},
		{"a job for main and one of two", "push", write + "    if: ${{ (github.actor == 'a' || true) && github.ref == 'refs/heads/main' }}\n", WorkflowOrdinary, WorkflowOrdinary},
		{"a job for text that starts with an expression", "push", write + "    if: ${{ false }} && github.ref == 'refs/heads/main'\n", WorkflowBranchPower, WorkflowBranchPower},
		{"a job for text that is never empty", "push", write + "    if: ${{ false }} && github.ref == 'refs/heads/main' && ${{ false }}\n", WorkflowBranchPower, WorkflowBranchPower},
		{"a secret", "push", secret, WorkflowOrdinary, WorkflowBranchPower},
		{"a sign-in", "push", signIn, WorkflowOrdinary, WorkflowBranchPower},
		{"an environment", "push", inEnv, WorkflowOrdinary, WorkflowBranchPower},
		{"a write token in an environment", "push", write + "    environment: production\n", WorkflowOrdinary, WorkflowBranchPower},
	} {
		t.Run(tt.name, func(t *testing.T) {
			file := func(run string) workflowVersion {
				return regular("on: " + tt.on + "\njobs:\n  a:\n    runs-on: ubuntu-latest\n" + tt.job + "    steps:\n      - run: " + run + "\n")
			}
			for _, told := range []bool{true, false} {
				want := tt.want
				if told {
					want = tt.told
				}
				repo := repoFacts{Required: []string{"none"}, KeysOnMainOnly: told}
				if got := classifyWorkflowEdit(classPath, file("a"), file("b"), repo); got != want {
					t.Fatalf("class = %q with keys on main only %t, want %q", got, told, want)
				}
			}
		})
	}
}

// TestANewWorkflowPassesTheSameRules starts from no file.
func TestANewWorkflowPassesTheSameRules(t *testing.T) {
	for _, tt := range []struct {
		name, on, job, step string
		want                WorkflowClass
	}{
		{"one that reads", "pull_request", "    permissions: {contents: read}\n", "run: echo", WorkflowOrdinary},
		{"one main's actions build", "push", "    permissions: {}\n", "uses: a/b@v1", WorkflowOrdinary},
		{"one that takes calls", "{workflow_call: {inputs: {a: {type: string}}}}", "    permissions: {}\n", "run: echo", WorkflowOrdinary},
		{"one that asks for a secret", "{workflow_call: {secrets: {A: {required: true}}}}", "    permissions: {}\n", "run: echo", WorkflowSecrets},
		{"one a person starts", "workflow_dispatch", "    permissions: {}\n", "run: echo", WorkflowOrdinary},
		{"one the clock starts", "schedule", "    permissions: {}\n", "run: echo", WorkflowOrdinary},
		{"another action", "push", "    permissions: {}\n", "uses: a/c@v1", WorkflowAction},
		{"the default token", "push", "", "run: echo", WorkflowPermissions},
		{"a write token", "schedule", "    permissions: {issues: write}\n", "run: echo", WorkflowPermissions},
		{"a secret", "schedule", "    permissions: {}\n", "run: echo ${{ secrets.A }}", WorkflowSecrets},
		{"an environment", "schedule", "    permissions: {}\n    environment: x\n", "run: echo", WorkflowEnvironment},
		{"an outsider's event", "issue_comment", "    permissions: {}\n", "run: echo", WorkflowTrigger},
		{"a required name", "push", "    permissions: {}\n    name: go\n", "run: echo", WorkflowRequiredCheck},
	} {
		t.Run(tt.name, func(t *testing.T) {
			after := regular("on: " + tt.on + "\njobs:\n  a:\n    runs-on: ubuntu-latest\n" + tt.job + "    steps:\n      - " + tt.step + "\n")
			repo := repoFacts{Required: []string{"go"}, Actions: []string{"a/b@v1"}}
			if got := classifyWorkflowEdit(classPath, workflowVersion{Mode: absentFileMode}, after, repo); got != tt.want {
				t.Fatalf("class = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestAnUnknownCheckListNeverHidesTheRealReason: every job counts as required
// then, which is named only when nothing else holds the edit.
func TestAnUnknownCheckListNeverHidesTheRealReason(t *testing.T) {
	for _, tt := range []struct {
		from, to string
		want     WorkflowClass
	}{
		{"bun run lint", "true", WorkflowRequiredCheck},
		{"some/pinned@" + sha, "some/other@v1", WorkflowAction},
		{"echo done", "echo ${{ github.head_ref }}", WorkflowExpression},
	} {
		if got := classifyWorkflowEdit(classPath, regular(classBase), regular(edited(t, tt.from, tt.to)), repoFacts{}); got != tt.want {
			t.Errorf("%s: class = %q, want %q", tt.to, got, tt.want)
		}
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
		{"write from the workflow", "permissions: write-all\n", "", WorkflowBranchPower},
		{"read over write", "permissions: write-all\n", "    permissions: {contents: read}\n", WorkflowOrdinary},
		{"write over read", "permissions: {contents: read}\n", "    permissions: {contents: write}\n", WorkflowBranchPower},
		{"neither", "", "", WorkflowBranchPower},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := classifyWorkflowEdit(classPath, file(tt.top, tt.own, "a"), file(tt.top, tt.own, "b"), classRepo); got != tt.want {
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
		{"added", classPath, workflowVersion{Mode: "000000"}, after, WorkflowRequiredCheck},
		{"removed", classPath, before, workflowVersion{Mode: "000000"}, WorkflowFileShape},
		{"made a link", classPath, before, with(after, "120000"), WorkflowFileShape},
		{"was a link", classPath, with(before, "120000"), after, WorkflowFileShape},
		{"made executable", classPath, before, with(before, "100755"), WorkflowFileShape},
		{"a composite action", ".github/actions/x/action.yml", before, after, WorkflowComposite},
		{"another kind of file", ".github/workflows/ci.json", before, after, WorkflowUnclassified},
		{"an extension in capitals", ".github/workflows/ci.YML", before, after, WorkflowUnclassified},
		{"a directory below", ".github/workflows/sub/ci.yml", before, after, WorkflowUnclassified},
		{"elsewhere", "web/ci.yml", before, after, WorkflowUnclassified},
		{"nothing changed", classPath, before, before, WorkflowOrdinary},
		{"empty", classPath, before, regular(""), WorkflowUnclassified},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := classifyWorkflowEdit(tt.path, tt.before, tt.after, classRepo); got != tt.want {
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
		{"a job that calls this file", []string{"ci / lint"}, WorkflowRequiredCheck},
		{"an unknown list", nil, WorkflowRequiredCheck},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := classifyWorkflowEdit(classPath, regular(classBase), regular(after), repoFacts{Required: tt.required}); got != tt.want {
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
			if got := classifyWorkflowEdit(classPath, regular(before), after(before), repoFacts{Required: []string{"go"}}); got != WorkflowRequiredCheck {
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
			if got := classifyWorkflowEdit(classPath, regular(classBase), regular(content), classRepo); got != WorkflowUnclassified {
				t.Fatalf("class = %q, want %q", got, WorkflowUnclassified)
			}
			if took := time.Since(start); took > 10*time.Second {
				t.Fatalf("took %s", took)
			}
		})
	}
}

// TestAScriptStepInEveryWorkflowHereIsOrdinary adds one to the first job of each
// workflow in this repository. Only the file whose jobs are required holds it.
func TestAScriptStepInEveryWorkflowHereIsOrdinary(t *testing.T) {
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
			after := strings.Replace(string(b), "    steps:\n", "    steps:\n      - run: echo more\n", 1)
			want := WorkflowOrdinary
			if name == "ci.yml" {
				want = WorkflowRequiredCheck
			}
			repo := repoFacts{Required: []string{"go", "web"}, KeysOnMainOnly: true}
			if got := classifyWorkflowEdit(workflowsDir+"/"+name, regular(string(b)), regular(after), repo); got != want {
				t.Fatalf("class = %q, want %q", got, want)
			}
		})
	}
}

// FuzzClassifyWorkflowEdit: an edit is ordinary only between two files the
// classifier reads, and never gives a job a level, an environment or a secret name
// the file did not hold, whatever the bytes.
func FuzzClassifyWorkflowEdit(f *testing.F) {
	f.Add([]byte(classBase), []byte(strings.Replace(classBase, "echo done", "echo ok", 1)))
	f.Add([]byte(powerBase), []byte(strings.Replace(powerBase, "echo done", "echo ok", 1)))
	f.Add([]byte(powerBase), []byte(strings.Replace(powerBase, "issues: write", "issues: read", 1)))
	f.Add([]byte(classBase), []byte("a: &a [*a]\n"))
	f.Add([]byte("on: push\n"), []byte("? [a]\n: !!binary x\n"))
	f.Fuzz(func(t *testing.T, before, after []byte) {
		if classifyWorkflowEdit(classPath, workflowVersion{regularFileMode, before}, workflowVersion{regularFileMode, after}, classRepo) != WorkflowOrdinary {
			return
		}
		var files [2]workflow
		for i, b := range [][]byte{before, after} {
			w, err := parseWorkflow(b)
			if err != nil {
				t.Fatalf("an edit of a file that is not read is ordinary: %v\n%s", err, b)
			}
			var v map[string]any
			if err := yaml.Load(b, &v); err != nil {
				t.Fatalf("an edit of a file that does not decode is ordinary: %v\n%s", err, b)
			}
			files[i] = w
		}
		held := map[string]bool{}
		for _, s := range scalars(files[0].root) {
			held[strings.ToLower(s)] = true
		}
		for id, job := range files[1].jobs {
			if env := job.fields["environment"]; env != nil && !sameNode(env, files[0].jobs[id].fields["environment"]) {
				t.Fatalf("an edit that sets an environment is ordinary:\n%s", after)
			}
			for _, level := range scalars(job.fields["permissions"]) {
				if strings.HasPrefix(level, "write") && !held[level] {
					t.Fatalf("an edit that adds a write is ordinary:\n%s", after)
				}
			}
		}
		for _, s := range scalars(files[1].root) {
			if low := strings.ToLower(s); strings.Contains(low, "${{ secrets.") && !strings.Contains(strings.ToLower(string(before)), "secrets.") {
				t.Fatalf("an edit that adds a secret is ordinary:\n%s", after)
			}
		}
	})
}
