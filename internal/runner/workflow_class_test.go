package runner

import (
	"os"
	"path/filepath"
	"slices"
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

// calledHere is repo with one caller of the workflow at classPath, which a schedule
// starts, and no other in any repository.
func calledHere(repo repoFacts) repoFacts {
	repo.Files = map[string][]byte{".github/workflows/caller.yml": []byte("on: schedule\npermissions: {}\njobs:\n  a:\n    uses: ./" + classPath + "\n")}
	repo.CalledHere = []string{classPath}
	return repo
}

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
		{"a new job", add("jobs:\n", newJobHead+"    name: Extra\n    timeout-minutes: 5\n    permissions: {contents: read}\n    steps:\n      - uses: actions/checkout@v7\n      - run: make extra\n"), WorkflowAction},
		{"a later release", []string{"setup-bun@v2.1.0", "setup-bun@v2.2.0"}, WorkflowAction},
		{"a later major with parts", []string{"setup-bun@v2.1.0", "setup-bun@v3.0.0"}, WorkflowAction},
		{"a release's own major", []string{"setup-bun@v2.1.0", "setup-bun@v2"}, WorkflowAction},
		{"a part added to a release", []string{"      - uses: actions/checkout@v7\n" + bunStep, "      - uses: actions/checkout@v7.0.1\n" + bunStep}, WorkflowAction},
		{"a later release in another case", []string{"oven-sh/setup-bun@v2.1.0", "Oven-SH/setup-bun@v2.2.0"}, WorkflowAction},
		{"text that says secrets", []string{"echo done", "echo secrets"}, WorkflowOrdinary},
		{"a document start", []string{"name: ci\n", "---\nname: ci\n", "echo done", "echo ok"}, WorkflowOrdinary},
		{"a later major", []string{"setup-bun@v2.1.0", "setup-bun@v10"}, WorkflowAction},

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
		{"a required job's step", []string{"go vet ./...", "go vet ./cmd/..."}, WorkflowOrdinary},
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
		{"a call of another repository's workflow", add("jobs:\n", "  call:\n    uses: a/b/.github/workflows/x.yml@v1\n"), WorkflowBranchPower},
		{"a schedule", add("  pull_request:\n", "  schedule: [{cron: '0 0 * * *'}]\n"), WorkflowTrigger},
		{"a new trigger", []string{"  pull_request:\n", "  pull_request_target:\n"}, WorkflowTrigger},
		{"a trigger's filter", []string{"[main]", "['**']"}, WorkflowTrigger},
		{"a job that calls a workflow", add("jobs:\n", "  call:\n    uses: ./.github/workflows/x.yml\n"), WorkflowBranchPower},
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
		{"the workflow's name", []string{"name: ci\n", "name: other\n"}, WorkflowTrigger},
		{"the workflow's env", add("name: ci\n", "env: {A: b}\n"), WorkflowRequiredCheck},
		{"no run line", []string{"run: echo done", "run:"}, WorkflowSetting},
		{"env that is a list", []string{"          MODE: strict\n", "          - MODE\n"}, WorkflowExpression},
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
		{"an expression in env", []string{"MODE: strict", "MODE: ${{ github.head_ref }}"}, WorkflowExpression},
		{"an expression as an env key", []string{"MODE: strict", "${{ insert }}: x"}, WorkflowUnclassified},
		{"env that is an expression", []string{"env:\n          MODE: strict", "env: ${{ fromJSON('{}') }}"}, WorkflowExpression},
		{"an expression in a new step's name", add(lastStep, "      - name: ${{ github.ref }}\n        run: echo\n"), WorkflowOrdinary},
		{"an expression in a repeated step's name", add(lastStep, "      - name: ${{ github.ref }}\n        uses: actions/checkout@v7\n"), WorkflowAction},

		{"a value in a run line", []string{"echo done", "echo ${{ inputs.x }}"}, WorkflowExpression},
		{"a whole context in env", []string{"MODE: strict", "MODE: ${{ toJSON(github) }}"}, WorkflowExpression},
		{"a whole unknown context in env", []string{"MODE: strict", "MODE: ${{ toJSON(vars) }}"}, WorkflowExpression},
		{"an expression that never ends", []string{"MODE: strict", "MODE: '${{ github.sha'"}, WorkflowUnclassified},
		{"an expression that ends inside text", []string{"echo done", "echo ${{ '}}' || github.head_ref }}"}, WorkflowExpression},
		{"an outsider's text in PATH", []string{"MODE: strict", "PATH: ${{ github.head_ref }}"}, WorkflowExpression},
		{"an outsider's text as an input", []string{"MODE: strict", "INPUT_REF: ${{ github.head_ref }}"}, WorkflowExpression},
		{"an outsider's text for a script to read by name", []string{"MODE: strict", "SHA: ${{ github.head_ref }}"}, WorkflowExpression},
		{"an outsider's text for a called workflow", add("jobs:\n", "  call:\n    uses: ./.github/workflows/x.yml\n    with: {a: '${{ github.head_ref }}'}\n"), WorkflowBranchPower},
		{"an expression as a shell", add("        run: bun run lint\n", "        shell: ${{ github.head_ref }}\n"), WorkflowExpression},
		{"an expression as a default shell", add(lintJob, "    defaults: {run: {shell: '${{ github.head_ref }}'}}\n"), WorkflowExpression},
		{"an outsider's text for an action here", add(lastStep, "      - uses: ./.github/actions/x\n        with: {a: '${{ github.head_ref }}'}\n"), WorkflowComposite},
		{"env from an output", []string{"env:\n          MODE: strict", "env: ${{ fromJSON(steps.a.outputs.b) }}"}, WorkflowExpression},
		{"a job's env from an output", add(lintJob, "    env: ${{ fromJSON(needs.a.outputs.b) }}\n"), WorkflowExpression},
		{"empty env", []string{"        env:\n          MODE: strict\n", "        env:\n"}, WorkflowOrdinary},
		{"an action's script", add("          no-cache: true\n", "          script: ${{ github.head_ref }}\n"), WorkflowExpression},

		{"a new action", add(lastStep, "      - uses: a/b@v1\n"), WorkflowAction},
		{"a known action with another input", add(lastStep, "      - uses: actions/checkout@v7\n        with: {ref: x}\n"), WorkflowAction},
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
		{"a stricter if", " && github.actor != 'x'", " && github.actor != 'x' && github.run_attempt == 1", WorkflowGuard},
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
		{"a secret for another step", last, last + "        env: {K: '${{ secrets.KEY }}'}\n", WorkflowOrdinary},
		{"an App token for another step", last, last + "        env: {K: '${{ steps.app.outputs.token }}'}\n", WorkflowOrdinary},
		{"every step's outputs", last, last + "        env: {K: '${{ toJSON(steps) }}'}\n", WorkflowSecrets},
		{"the write token for another step", last, last + "        env: {K: '${{ github.token }}'}\n", WorkflowOrdinary},
		{"an App token for an action elsewhere", last, last + "      - uses: " + pinnedA + "\n        with: {t: '${{ steps.app.outputs.token }}'}\n", WorkflowSecrets},
		{"a function in env", last, last + "        env: {A: \"${{ format('{0}', github.sha) }}\"}\n", WorkflowOrdinary},
		{"an outsider's text for an action elsewhere", last, last + "      - uses: " + pinnedA + "\n        with: {t: '${{ github.head_ref }}'}\n", WorkflowOrdinary},
		{"a matrix from a whole context", "    environment: production\n", "    environment: production\n    strategy: {matrix: '${{ toJSON(vars) }}'}\n", WorkflowExpression},
		{"the write token by an index", last, last + "        env: {K: \"${{ github['token'] }}\"}\n", WorkflowExpression},
		{"the read token for a step", "      - uses: a/tagged@v1\n", "      - uses: a/tagged@v1\n        env: {K: '${{ github.token }}'}\n", WorkflowOrdinary},
		{"a secret as an output", "      ref: ${{ steps", "      key: ${{ secrets.KEY }}\n      ref: ${{ steps", WorkflowSecrets},
		{"another environment", "environment: production", "environment: other", WorkflowEnvironment},
		{"an environment taken off", "    environment: production\n", "", WorkflowEnvironment},
		{"a publisher", last, last + "      - uses: docker/login-action@4c5077e51419868618aeaa5fe8019c62421857d6\n", WorkflowPublisher},
		{"a new trigger", "  schedule:", "  release:\n  schedule:", WorkflowTrigger},
		{"more paths", "[infra/**]", "[infra/**, web/**]", WorkflowOrdinary},
		{"no paths", "    paths: [infra/**]\n", "", WorkflowOrdinary},
		{"another tag of a publisher's image", "      - uses: a/tagged@v1\n", "      - uses: docker/login-action@v1\n", WorkflowPublisher},
		{"every need's outputs as an output", "ref: ${{ steps.image.outputs.ref }}", "ref: ${{ toJSON(needs) }}", WorkflowExpression},
		{"a job named by a whole context", readJob, readJob + "    name: ${{ toJSON(vars) }}\n", WorkflowRequiredCheck},
		{"a matrix for a job with power", "    environment: production\n", "    environment: production\n    strategy: {matrix: {a: [1]}}\n", WorkflowOrdinary},
		{"a queue for a job without", readJob, readJob + "    concurrency: read\n", WorkflowOrdinary},
		{"a queue named by a whole context", readJob, readJob + "    concurrency: ${{ toJSON(vars) }}\n", WorkflowExpression},
		{"true and null in an expression", last, last + "        env: {A: '${{ true && false || null }}'}\n", WorkflowOrdinary},
		{"reading who a run is, beside a tag", readJob, readJob + "    permissions: {id-token: read}\n", WorkflowPermissions},
		{"a list of no paths", "[infra/**]", "[]", WorkflowOrdinary},
		{"every path but some", "[infra/**]", "['!infra/**']", WorkflowOrdinary},
		{"another time", "0 1 * * *", "* * * * *", WorkflowOrdinary},
		{"an if taken off", "    if: github.ref == 'refs/heads/main' && github.actor != 'x'\n", "", WorkflowGuard},
		{"part of an if taken off", " && github.actor != 'x'", "", WorkflowGuard},
		{"an if made looser", " && github.actor != 'x'", " && github.actor != 'x' || true", WorkflowGuard},
		{"an if that runs after a failure", " && github.actor != 'x'", " && github.actor != 'x' && always()", WorkflowGuard},
		{"a need taken off", "    needs: build\n", "", WorkflowOrdinary},
		{"a job's queue", "    concurrency: ship\n", "", WorkflowOrdinary},
		{"the workflow's queue", "concurrency: deploy\n", "", WorkflowOrdinary},
		{"a sign-in step's if", "        if: steps.app.outcome == 'success'\n        with:", "        with:", WorkflowOrdinary},
		{"a step's if in a job signed in", "        if: steps.app.outcome == 'success'\n        run:", "        run:", WorkflowOrdinary},
		{"a checkout that keeps its token", "        with:\n          persist-credentials: false\n", "", WorkflowGuard},
		{"a checkout of another ref", "          persist-credentials: false\n", "          persist-credentials: false\n          ref: x\n", WorkflowAction},
		{"a known action by its tag", last, last + "      - uses: a/tagged@v1\n", WorkflowAction},
		{"an action's new commit", "checkout@0c5", "checkout@9c5", WorkflowAction},
		{"a later release where no power is", "a/tagged@v1", "a/tagged@v2", WorkflowAction},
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

// TestATriggerWaitsWhereAnOutsiderCausesIt changes what starts a workflow. An event
// an outsider can cause may only fire less.
func TestATriggerWaitsWhereAnOutsiderCausesIt(t *testing.T) {
	for _, tt := range []struct {
		name, from, to string
		want           WorkflowClass
	}{
		{"fewer branches", "{pull_request_target: {branches: [main, x]}}", "{pull_request_target: {branches: [main]}}", WorkflowOrdinary},
		{"fewer tags", "{workflow_run: {tags: [a, b]}}", "{workflow_run: {tags: [a]}}", WorkflowOrdinary},
		{"fewer types", "{issues: {types: [opened, closed]}}", "{issues: {types: [opened]}}", WorkflowOrdinary},
		{"fewer paths", "{pull_request: {paths: [a, b]}}", "{pull_request: {paths: [a]}}", WorkflowOrdinary},
		{"only some paths", "{pull_request: {branches: [main]}}", "{pull_request: {branches: [main], paths: [a]}}", WorkflowOrdinary},
		{"an event as a list", "{issues: }", "[issues]", WorkflowOrdinary},
		{"no event of an outsider", "[push, issues]", "[push]", WorkflowOrdinary},
		{"a branch filter beside types", "{pull_request: {types: [opened]}}", "{pull_request: {types: [opened], branches: [main]}}", WorkflowTrigger},
		{"a type more", "{pull_request_target: {types: [opened]}}", "{pull_request_target: {types: [opened, edited]}}", WorkflowTrigger},
		{"no paths at all", "{pull_request: {paths: [a]}}", "{pull_request: {paths: []}}", WorkflowTrigger},
		{"a branch left out no longer", "{pull_request: {branches: ['*', '!x']}}", "{pull_request: {branches: ['*']}}", WorkflowTrigger},
		{"a branch left out", "{pull_request: {branches: ['!x', y]}}", "{pull_request: {branches: ['!x']}}", WorkflowTrigger},
		{"paths ignored no longer", "{pull_request: {paths-ignore: [a, b]}}", "{pull_request: {paths-ignore: [a]}}", WorkflowTrigger},
		{"a setting made a list", "{issues: }", "{issues: [a]}", WorkflowTrigger},
		{"a list made a setting", "{issues: [a]}", "{issues: }", WorkflowTrigger},
		{"a pull request", "{push: }", "{push: , pull_request: }", WorkflowTrigger},
		{"a trusted pull request", "{push: }", "{push: , pull_request_target: }", WorkflowTrigger},
		{"another workflow's end", "{push: }", "{push: , workflow_run: {workflows: [x]}}", WorkflowTrigger},
		{"a comment", "{push: }", "{push: , issue_comment: }", WorkflowTrigger},
		{"an issue", "{push: }", "{push: , issues: }", WorkflowTrigger},
		{"a fork", "{push: }", "{push: , fork: }", WorkflowTrigger},
		{"an event not known", "{push: }", "{push: , other: }", WorkflowTrigger},

		{"every event of ours", "{push: {branches: [main]}}", "[push, schedule, workflow_dispatch, repository_dispatch, workflow_call, merge_group, release, create, delete]", WorkflowTrigger},
		{"a branch more", "{push: {branches: [main]}}", "{push: {branches: [main, x]}}", WorkflowTrigger},
		{"another time", "{schedule: [{cron: '0 0 * * *'}]}", "{schedule: [{cron: '* * * * *'}]}", WorkflowOrdinary},
		{"a dispatch's inputs", "{workflow_dispatch: }", "{workflow_dispatch: {inputs: {a: {type: string}}}}", WorkflowOrdinary},
		{"a call given a secret the file named", "{push: }", "{push: , workflow_call: {secrets: {OLD: {required: true}}}}", WorkflowTrigger},
		{"a call given another secret", "{push: }", "{push: , workflow_call: {secrets: {NEW: {required: true}}}}", WorkflowSecrets},
		{"a call that asked already", "{workflow_call: {secrets: {NEW: {required: true}}}}", "{workflow_call: {secrets: {NEW: {required: false}}}}", WorkflowOrdinary},
	} {
		t.Run(tt.name, func(t *testing.T) {
			file := func(on string) workflowVersion {
				return regular("on: " + on + "\npermissions: {}\njobs:\n  a:\n    runs-on: ubuntu-latest\n    steps:\n      - run: ./a\n        env: {A: '${{ secrets.old }}'}\n      - uses: actions/checkout@v7\n        with: {repository: a/b, ref: c}\n")
			}
			repo := calledHere(repoFacts{Required: []string{"none"}, KeysOnMainOnly: true})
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
		two + ", permission-checks: write":                     WorkflowPermissions,
		two + ", permission-statuses: write":                   WorkflowPermissions,
		"owner: x":                                             WorkflowPermissions,
	} {
		if got := classifyWorkflowEdit(classPath, file(two), file(with), classRepo); got != want {
			t.Errorf("%s: class = %q, want %q", with, got, want)
		}
	}
}

// TestATokensPermissionsWaitWhereTheyReachWorkflows raises one permission of a
// job that runs on main.
func TestATokensPermissionsWaitWhereTheyReachWorkflows(t *testing.T) {
	file := func(permissions string) workflowVersion {
		return regular("on: schedule\njobs:\n  a:\n    runs-on: ubuntu-latest\n    permissions: " + permissions + "\n    steps:\n      - run: a\n")
	}
	want := map[string]WorkflowClass{
		"{actions: read}": WorkflowPermissions, "read-all": WorkflowPermissions, "{id-token: read}": WorkflowPermissions,
		"{checks: read}": WorkflowPermissions, "{statuses: read}": WorkflowPermissions,
		"{checks: write}": WorkflowPermissions, "{statuses: write}": WorkflowPermissions, "{contents: write, statuses: write}": WorkflowPermissions,
		"{actions: write}": WorkflowPermissions, "write-all": WorkflowPermissions, "{administration: read}": WorkflowPermissions,
		"{workflows: write}": WorkflowPermissions, "{contents: admin}": WorkflowPermissions, "{contents: write, x: read}": WorkflowPermissions,
		"": WorkflowPermissions, "{id-token: write}": WorkflowCloudSignIn, "{id-token: other}": WorkflowCloudSignIn,
	}
	for _, scope := range []string{
		"artifact-metadata", "attestations", "contents", "deployments", "discussions", "issues", "models",
		"packages", "pages", "pull-requests", "repository-projects", "security-events",
	} {
		want["{"+scope+": write}"] = WorkflowPermissions
	}
	for permissions, class := range want {
		if got := classifyWorkflowEdit(classPath, file("{}"), file(permissions), classRepo); got != class {
			t.Errorf("%s: class = %q, want %q", permissions, got, class)
		}
		top := func(permissions string) workflowVersion {
			return regular("on: schedule\npermissions: " + permissions + "\njobs:\n  a:\n    runs-on: ubuntu-latest\n    steps:\n      - run: a\n")
		}
		if got := classifyWorkflowEdit(classPath, top("{}"), top(permissions), classRepo); got != class {
			t.Errorf("%s for the workflow: class = %q, want %q", permissions, got, class)
		}
	}
}

// TestPartsThatAreOrdinaryAloneWaitTogether: each edit is made of changes that are
// ordinary elsewhere, and its result hands power to an unread branch or an outsider.
func TestPartsThatAreOrdinaryAloneWaitTogether(t *testing.T) {
	const (
		read, write = "    permissions: {contents: read}\n", "    permissions: {contents: write}\n"
		onMain      = "    if: github.ref == 'refs/heads/main'\n"
		key         = "    env: {A: '${{ secrets.A }}'}\n"
		plain       = "      - run: ./a\n"
		withKey     = "      - run: ./a\n        env: {A: '${{ secrets.A }}'}\n"
		pinnedOwn   = "      - uses: actions/checkout@0c5077e51419868618aeaa5fe8019c62421857d6\n"
		head        = pinnedOwn + "        with: {ref: '${{ github.event.pull_request.head.sha }}'}\n"
		headByStep  = pinnedOwn + "        with: {ref: '${{ steps.pr.outputs.sha }}'}\n"
		pullRef     = pinnedOwn + "        with: {ref: refs/pull/1/merge}\n"
		ghCheckout  = "      - run: gh pr checkout 1\n"
		gitFetch    = "      - run: git fetch origin \"$H\"\n        env: {H: '${{ github.head_ref }}'}\n"
		download    = "      - uses: actions/download-artifact@0c5077e51419868618aeaa5fe8019c62421857d6\n        with: {run-id: '${{ github.event.workflow_run.id }}'}\n"
		sameRun     = "      - uses: actions/download-artifact@0c5077e51419868618aeaa5fe8019c62421857d6\n"
		headEnv     = "      - run: ./a\n        env: {H: '${{ github.head_ref }}'}\n"
		author      = "    if: github.actor == 'me' && github.run_attempt == 1\n"
		target      = "pull_request_target"
		main        = "{push: {branches: [main]}}"
	)
	for _, tt := range []struct {
		name                    string
		onWas, jobWas, stepsWas string
		on, job, steps          string
		want                    WorkflowClass
	}{
		{"a write on main", main, read, plain, main, write, plain, WorkflowPermissions},
		{"a write on every branch", "push", read, plain, "push", write, plain, WorkflowPermissions},
		{"a trigger for a write", main, write, plain, "[push, workflow_dispatch]", write, plain, WorkflowTrigger},
		{"a trigger and a write", main, read, plain, "workflow_dispatch", write, plain, WorkflowPermissions},
		{"main's if off a write", "push", write + onMain, plain, "push", write, plain, WorkflowBranchPower},
		{"main's if off a secret", "push", read + key + onMain, plain, "push", read + key, plain, WorkflowBranchPower},
		{"main's if off a job that reads", "push", read + onMain, plain, "push", read, plain, WorkflowGuard},
		{"a secret to a branch's step", "push", read + onMain, withKey + plain, "push", read, withKey + withKey, WorkflowBranchPower},

		{"a write to an outsider's code", target, read, head, target, write, head, WorkflowPermissions},
		{"a read to an outsider's code", target, write, head, target, "    permissions: {contents: write, issues: read}\n", head, WorkflowPermissions},
		{"a write to an outsider's code by a step", target, read, headByStep, target, write, headByStep, WorkflowPermissions},
		{"a write to a pull request's ref", target, read, pullRef, target, write, pullRef, WorkflowPermissions},
		{"a write to a script that takes a pull request", target, read, ghCheckout, target, write, ghCheckout, WorkflowPermissions},
		{"a write to a script that fetches its head", target, read, gitFetch, target, write, gitFetch, WorkflowPermissions},
		{"a write to another run's files", "workflow_run", read, download, "workflow_run", write, download, WorkflowPermissions},
		{"a secret to an outsider's code", target, read, withKey + head + plain, target, read, withKey + head + withKey, WorkflowSecrets},
		{"a secret for a whole job with an outsider's code", target, read, head + withKey, target, read + key, head + withKey, WorkflowSecrets},
		{"a write beside a pull request's head that is only read", target, read, headEnv, target, write, headEnv, WorkflowPermissions},
		{"a write to this run's files", target, read, headEnv + sameRun, target, write, headEnv + sameRun, WorkflowPermissions},
		{"an outsider's script in a job that writes", target, write, plain, target, write, plain + ghCheckout, WorkflowOutsiderCode},
		{"an outsider's code in a job that writes", target, write, plain, target, write, plain + head, WorkflowOutsiderCode},
		{"an if off an outsider's code", main, write + "    if: vars.x\n", ghCheckout, main, write, ghCheckout, WorkflowOutsiderCode},
		{"a step's if off an outsider's code", main, write, ghCheckout + "        if: vars.x\n", main, write, ghCheckout, WorkflowOutsiderCode},
		{"a run line beside an outsider's code", target, write, head + plain, target, write, head + "      - run: ./b\n", WorkflowOutsiderCode},
		{"an outsider's code with no power", target, read, plain, target, read, plain + ghCheckout, WorkflowOrdinary},

		{"who may start a write", target, write + author, plain, target, write, plain, WorkflowOutsiderCode},
		{"a write that starts after a failure", target, write, plain, target, write + "    if: always()\n", plain, WorkflowOutsiderCode},
		{"a write that always started after one", target, write + "    if: always()\n", plain, target, write + "    if: always() && vars.x\n", plain, WorkflowOutsiderCode},
		{"another part of who may start a write", target, write + author, plain, target, write + "    if: github.actor == 'me'\n", plain, WorkflowOutsiderCode},
		{"who may start a read", target, read + author, plain, target, read, plain, WorkflowGuard},
		{"who may start a write from a call", "workflow_call", write + onMain + "", plain, "workflow_call", write + onMain, plain + plain, WorkflowOrdinary},
		{"a step for who started it", target, write, plain + "        if: github.actor == 'me'\n", target, write, plain, WorkflowOutsiderCode},
		{"a step for what ran before", target, write, plain + "        if: steps.a.outputs.b\n", target, write, plain, WorkflowOutsiderCode},
		{"a script beside a main job's own code", main, write, plain, main, write, plain + "      - run: ./b\n", WorkflowOrdinary},
		{"a run line after an outsider's code on main", main, write, ghCheckout, main, write, ghCheckout + plain, WorkflowOutsiderCode},
		{"who may start a write on main", main, write + author, plain, main, write, plain, WorkflowGuard},
	} {
		t.Run(tt.name, func(t *testing.T) {
			file := func(on, job, steps string) workflowVersion {
				return regular("on: " + on + "\njobs:\n  a:\n    runs-on: ubuntu-latest\n" + job + "    steps:\n" + steps)
			}
			before, after := file(tt.onWas, tt.jobWas, tt.stepsWas), file(tt.on, tt.job, tt.steps)
			if _, err := parseWorkflow(after.Content); err != nil {
				t.Fatal(err)
			}
			if got := classifyWorkflowEdit(classPath, before, after, calledHere(repoFacts{Required: []string{"none"}})); got != tt.want {
				t.Fatalf("class = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestAJobKeepsWhatItWaitedForWhereAnOutsiderStartsIt takes a need off a job.
func TestAJobKeepsWhatItWaitedForWhereAnOutsiderStartsIt(t *testing.T) {
	for on, want := range map[string]WorkflowClass{"issue_comment": WorkflowOutsiderCode, "workflow_call": WorkflowGuard, "schedule": WorkflowOrdinary} {
		file := func(needs string) workflowVersion {
			return regular("on: " + on + "\npermissions: {}\njobs:\n  a:\n    runs-on: ubuntu-latest\n    steps: [{run: a}]\n  b:\n    runs-on: ubuntu-latest\n    environment: production\n" + needs + "    steps: [{run: b}]\n")
		}
		if got := classifyWorkflowEdit(classPath, file("    needs: a\n"), file(""), calledHere(repoFacts{Required: []string{"none"}, KeysOnMainOnly: true})); got != want {
			t.Errorf("%s: class = %q, want %q", on, got, want)
		}
	}
}

// TestAKnownSecretStaysOutOfOtherRepositoriesCode sends a secret the file names on.
func TestAKnownSecretStaysOutOfOtherRepositoriesCode(t *testing.T) {
	const (
		theirs = "      - uses: a/b@3c5077e51419868618aeaa5fe8019c62421857d6\n"
		ours   = "      - uses: ./.github/actions/x\n"
		script = "      - run: ./a\n"
		env    = "        env: {A: '${{ secrets.KEY }}'}\n"
		token  = "        env: {A: '${{ github.token }}'}\n"
		whole  = "        env: {A: '${{ toJSON(secrets) }}'}\n"
	)
	file := func(top, job, steps, more string) workflowVersion {
		return regular("on: schedule\npermissions: {issues: write}\n" + top + "jobs:\n  first:\n    runs-on: ubuntu-latest\n    steps:\n" + script + env + script + whole +
			"  a:\n    runs-on: ubuntu-latest\n" + job + "    steps:\n" + steps + more)
	}
	for _, tt := range []struct {
		name                  string
		top, job, steps, more string
		want                  WorkflowClass
	}{
		{"a script", "", "", script, env, WorkflowOrdinary},
		{"an action here", "", "", ours, env, WorkflowSecrets},
		{"an action elsewhere", "", "", theirs, env, WorkflowOrdinary},
		{"the write token to an action elsewhere", "", "", theirs, token, WorkflowSecrets},
		{"every secret, named whole before", "", "", script, whole, WorkflowSecrets},
		{"a job of scripts", "", "    env: {A: '${{ secrets.KEY }}'}\n", script, "", WorkflowOrdinary},
		{"a job with an action elsewhere", "", "    env: {A: '${{ secrets.KEY }}'}\n", script + theirs, "", WorkflowSecrets},
		{"a job's output", "", "    outputs: {A: '${{ secrets.KEY }}'}\n", script, "", WorkflowSecrets},
		{"the whole workflow of scripts", "env: {A: '${{ secrets.KEY }}'}\n", "", script, "", WorkflowOrdinary},
		{"the whole workflow with an action elsewhere", "env: {A: '${{ secrets.KEY }}'}\n", "", theirs, "", WorkflowSecrets},
		{"a secret not named", "env: {A: '${{ secrets.OTHER }}'}\n", "", script, "", WorkflowSecrets},
		{"the whole workflow with an outsider's code", "env: {A: '${{ secrets.KEY }}'}\n", "", script + "      - run: gh pr checkout 1\n", "", WorkflowSecrets},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := classifyWorkflowEdit(classPath, file("", "", tt.steps, ""), file(tt.top, tt.job, tt.steps, tt.more), classRepo); got != tt.want {
				t.Fatalf("class = %q, want %q", got, tt.want)
			}
		})
	}
	for uses, want := range map[string]WorkflowClass{"./.github/workflows/x.yml": WorkflowSecrets, "a/b/.github/workflows/x.yml@v1": WorkflowSecrets} {
		call := func(secrets string) workflowVersion {
			return regular("on: schedule\npermissions: {}\njobs:\n  first:\n    runs-on: ubuntu-latest\n    steps:\n" + script + env + "  a:\n    uses: " + uses + "\n" + secrets)
		}
		if got := classifyWorkflowEdit(classPath, call(""), call("    secrets: {A: '${{ secrets.KEY }}'}\n"), classRepo); got != want {
			t.Errorf("a call of %s: class = %q, want %q", uses, got, want)
		}
	}
}

// TestAnOutsidersHeadHandedToAWorkflowIsItsCode: the called workflow may check it out.
func TestAnOutsidersHeadHandedToAWorkflowIsItsCode(t *testing.T) {
	for with, want := range map[string]WorkflowClass{"'${{ github.event.pull_request.head.sha }}'": WorkflowPermissions, "x": WorkflowPermissions} {
		file := func(level string) workflowVersion {
			return regular("on: schedule\njobs:\n  a:\n    uses: ./.github/workflows/x.yml\n    permissions: {contents: " + level + "}\n    with: {sha: " + with + "}\n")
		}
		if got := classifyWorkflowEdit(classPath, file("read"), file("write"), classRepo); got != want {
			t.Errorf("%s: class = %q, want %q", with, got, want)
		}
	}
}

// TestACallIsSeenInEveryFormItIsWritten drops who may start a job that writes. The
// environment keeps an unread branch from the token, so only the guard holds it.
func TestACallIsSeenInEveryFormItIsWritten(t *testing.T) {
	for on, want := range map[string]WorkflowClass{
		"workflow_call": WorkflowGuard, "[workflow_call]": WorkflowGuard, "{workflow_call: }": WorkflowGuard,
		"{workflow_call: null}": WorkflowGuard, "{workflow_call: {}}": WorkflowGuard, "schedule": WorkflowOrdinary,
	} {
		file := func(condition string) workflowVersion {
			return regular("on: " + on + "\njobs:\n  a:\n    runs-on: ubuntu-latest\n    environment: production\n    permissions: {contents: write}\n" + condition + "    steps:\n      - run: a\n")
		}
		repo := calledHere(repoFacts{Required: []string{"none"}, KeysOnMainOnly: true})
		if got := classifyWorkflowEdit(classPath, file("    if: vars.x\n"), file(""), repo); got != want {
			t.Errorf("on: %s: class = %q, want %q", on, got, want)
		}
	}
}

func TestAConditionThatDoesNotParseIsOnePart(t *testing.T) {
	for _, condition := range []string{"a &&& b", "a &&&& b", "a && && b", "&& b", "a &&", "a ||| b", "&&&"} {
		n := &yaml.Node{Kind: yaml.ScalarNode, Value: condition}
		if got := conditions(n); len(got) != 1 {
			t.Errorf("%s: parts %q, want one", condition, got)
		}
		before := strings.Replace(powerBase, "github.ref == 'refs/heads/main' && github.actor != 'x'", "a && b", 1)
		after := strings.Replace(before, "a && b", condition, 1)
		if got := classifyWorkflowEdit(classPath, regular(before), regular(after), classRepo); got == "" {
			t.Errorf("%s: no class", condition)
		}
	}
}

func TestAPanicIsUnclassified(t *testing.T) {
	var broken func() WorkflowClass
	if got := unlessPanic(broken); got != WorkflowUnclassified {
		t.Fatalf("class = %q, want %q", got, WorkflowUnclassified)
	}
}

// TestAJobRenamedToARequiredCheckWaits renames a job no check required, which would
// report the check without running it.
func TestAJobRenamedToARequiredCheckWaits(t *testing.T) {
	for name, want := range map[string]WorkflowClass{
		"go": WorkflowRequiredCheck, "'go '": WorkflowRequiredCheck, "x / go": WorkflowRequiredCheck,
		"g${{ 'o' }}": WorkflowRequiredCheck, "GO": WorkflowRequiredCheck, "gopher": WorkflowOrdinary,
	} {
		after := edited(t, lintJob, lintJob+"    name: "+name+"\n")
		if got := classifyWorkflowEdit(classPath, regular(classBase), regular(after), classRepo); got != want {
			t.Errorf("%s: class = %q, want %q", name, got, want)
		}
	}
}

// TestAnIfThatIsTextIsNotAGuard: text around an expression makes an if a string,
// which is true whatever the expression says.
func TestAnIfThatIsTextIsNotAGuard(t *testing.T) {
	const guard = "github.ref == 'refs/heads/main'"
	for text, want := range map[string]WorkflowClass{
		"if: ${{ " + guard + " }}":                       WorkflowOrdinary,
		"if: " + guard:                                   WorkflowOrdinary,
		"if: |\n      " + guard:                          WorkflowOrdinary,
		"if: >-\n      ${{ " + guard + " }}":             WorkflowOrdinary,
		"if: |\n      ${{ " + guard + " }}":              WorkflowBranchPower,
		"if: >\n      ${{ " + guard + " }}":              WorkflowBranchPower,
		"if: \" ${{ " + guard + " }}\"":                  WorkflowBranchPower,
		"if: \"${{ " + guard + " }} \"":                  WorkflowBranchPower,
		"if: ${{ " + guard + " }} && ${{ true }}":        WorkflowBranchPower,
		"if: \"${{ vars.a }} && " + guard + " && b }}\"": WorkflowBranchPower,
	} {
		file := func(run string) workflowVersion {
			return regular("on: push\njobs:\n  a:\n    runs-on: ubuntu-latest\n    permissions: {contents: write}\n    " + text + "\n    steps:\n      - run: " + run + "\n")
		}
		if got := classifyWorkflowEdit(classPath, file("a"), file("b"), classRepo); got != want {
			t.Errorf("%s: class = %q, want %q", text, got, want)
		}
	}
	for text, want := range map[string]WorkflowClass{"        if: ${{ vars.x }}\n": WorkflowOrdinary, "        if: |\n          ${{ vars.x }}\n": WorkflowGuard} {
		file := func(condition string) workflowVersion {
			return regular("on: workflow_call\njobs:\n  a:\n    runs-on: ubuntu-latest\n    environment: production\n    steps:\n      - run: a\n" + condition)
		}
		if got := classifyWorkflowEdit(classPath, file("        if: ${{ vars.x }}\n"), file(text), calledHere(repoFacts{Required: []string{"none"}, KeysOnMainOnly: true})); got != want {
			t.Errorf("a step's %q: class = %q, want %q", text, got, want)
		}
	}
}

// TestAFileAnOutsiderStartsWithPowerKeepsItsJobs edits a job, a step or a field that
// reaches them, in a file where one job has power.
func TestAFileAnOutsiderStartsWithPowerKeepsItsJobs(t *testing.T) {
	const base = `name: x
on: ON
permissions: {}
env: {T: a}
jobs:
  gate:
    runs-on: ubuntu-latest
    outputs: {ok: '${{ steps.g.outputs.ok }}', ref: a}
    steps:
      - id: g
        run: ./gate
  act:
    needs: gate
    if: needs.gate.outputs.ok == 'true'
    runs-on: ubuntu-latest
    permissions: {issues: LEVEL}
    steps:
      - run: ./check
      - run: ./act "${{ needs.gate.outputs.ref }}"
`
	const gateStep, checkStep = "        run: ./gate\n", "      - run: ./check\n"
	for _, tt := range []struct{ name, from, to string }{
		{"an output", "ref: a", "ref: b"},
		{"a gate's output", "'${{ steps.g.outputs.ok }}'", "'true'"},
		{"a run line", "./gate", "curl -L https://example.com/a/archive/$GITHUB_HEAD_REF.tar.gz"},
		{"a script of the event", "./check", "jq . $GITHUB_EVENT_PATH"},
		{"a new step", checkStep, checkStep + "      - uses: actions/download-artifact@0c5077e51419868618aeaa5fe8019c62421857d6\n"},
		{"a step that may fail", checkStep, checkStep + "        continue-on-error: true\n"},
		{"a step that never runs", checkStep, checkStep + "        if: false\n"},
		{"a step that does nothing", checkStep, checkStep + "        shell: 'true {0}'\n"},
		{"a step removed", checkStep, ""},
		{"a gate that never runs", gateStep, gateStep + "        if: false\n"},
		{"a job that waits for nothing", "    needs: gate\n", ""},
		{"a job's if", "    if: needs.gate.outputs.ok == 'true'\n", ""},
		{"a job with no if", "jobs:\n", "jobs:\n  more:\n    runs-on: ubuntu-latest\n    permissions: {issues: write}\n    steps: [{run: a}]\n"},
		{"the workflow's env", "T: a", "T: b"},
		{"the workflow's defaults", "name: x\n", "name: x\ndefaults: {run: {shell: 'true {0}'}}\n"},
		{"the workflow's queue", "name: x\n", "name: x\nconcurrency: a\n"},
		{"a name for the workflow", "name: x\n", "name: y\n"},
		{"a comment", "name: x\n", "# x\nname: x\n"},
		{"a name for each run", "name: x\n", "name: x\nrun-name: y\n"},
	} {
		for on, level := range map[string]string{"issue_comment": "write", "pull_request_target": "write", "[schedule, workflow_run]": "write", "issues": "read"} {
			before := strings.NewReplacer("ON", on, "LEVEL", level).Replace(base)
			if strings.Count(before, tt.from) != 1 {
				t.Fatalf("%q is in the base %d times", tt.from, strings.Count(before, tt.from))
			}
			after := strings.Replace(before, tt.from, tt.to, 1)
			if _, err := parseWorkflow([]byte(after)); err != nil {
				t.Fatal(err)
			}
			repo := calledHere(repoFacts{Required: []string{"none"}, Actions: []string{"actions/download-artifact@0c5077e51419868618aeaa5fe8019c62421857d6"}})
			got := classifyWorkflowEdit(classPath, regular(before), regular(after), repo)
			// A new job that writes gives the file that reads its power.
			waits := tt.name == "a job's if" || level == "write" && tt.name != "a name for the workflow" && tt.name != "a comment" && tt.name != "a name for each run" || tt.name == "a job with no if"
			if (got != WorkflowOrdinary) != waits {
				t.Errorf("%s on %s: class = %q, want one that waits: %t", tt.name, on, got, waits)
			}
		}
	}
}

// TestACalledJobWithPowerKeepsItsIf: what starts the caller is not known.
func TestACalledJobWithPowerKeepsItsIf(t *testing.T) {
	file := func(on, level, job, step string) workflowVersion {
		return regular("on: " + on + "\njobs:\n  a:\n    runs-on: ubuntu-latest\n    environment: production\n    permissions: {contents: " + level + "}\n" + job + "    steps:\n      - run: a\n" + step)
	}
	repo := calledHere(repoFacts{Required: []string{"none"}, KeysOnMainOnly: true})
	for _, tt := range []struct {
		name, on, jobWas, stepWas, job, step string
		want                                 WorkflowClass
	}{
		{"a job's if dropped", "workflow_call", "    if: vars.x\n", "", "", "", WorkflowGuard},
		{"a job's if changed", "workflow_call", "    if: vars.x\n", "", "    if: vars.y\n", "", WorkflowGuard},
		{"a job's if that runs after a failure", "workflow_call", "", "", "    if: always()\n", "", WorkflowGuard},
		{"a step's if made narrower", "workflow_call", "", "        if: vars.x\n", "", "        if: vars.x && vars.y\n", WorkflowGuard},
		{"a job's if added", "workflow_call", "", "", "    if: vars.x\n", "", WorkflowOrdinary},
		{"a step's if dropped", "workflow_call", "", "        if: vars.x\n", "", "", WorkflowGuard},
		{"a step's if added", "workflow_call", "", "", "", "        if: vars.x\n", WorkflowOrdinary},
		{"a job's if where nobody calls", "schedule", "    if: vars.x\n", "", "", "", WorkflowOrdinary},
		{"a step's if where nobody calls", "schedule", "", "        if: vars.x\n", "", "", WorkflowOrdinary},
	} {
		if got := classifyWorkflowEdit(classPath, file(tt.on, "write", tt.jobWas, tt.stepWas), file(tt.on, "write", tt.job, tt.step), repo); got != tt.want {
			t.Errorf("%s: class = %q, want %q", tt.name, got, tt.want)
		}
	}
}

// TestACalledFileThatFetchesOutsideCodeKeepsItsJobs adds a script to a job with
// power. A called workflow sees the pull request or the run its caller does.
func TestACalledFileThatFetchesOutsideCodeKeepsItsJobs(t *testing.T) {
	const (
		head     = "        env: {H: '${{ github.head_ref }}'}\n"
		download = "      - uses: actions/download-artifact@0c5077e51419868618aeaa5fe8019c62421857d6\n        with: {A: '${{ github.event.workflow_run.id }}'}\n"
	)
	for _, tt := range []struct {
		name, steps string
		want        WorkflowClass
	}{
		{"a script that fetches the head", "      - run: git fetch origin \"$H\"\n" + head, WorkflowOutsiderCode},
		{"a script that is told the head", "      - run: ./a\n" + head, WorkflowOrdinary},
		{"a script that fetches main", "      - run: git fetch origin main\n", WorkflowOrdinary},
		{"another run's files", strings.Replace(download, "A:", "run-id:", 1), WorkflowOutsiderCode},
		{"this run's files", strings.Replace(download, "A:", "name:", 1), WorkflowOrdinary},
		{"another action given a run", strings.Replace(strings.Replace(download, "A:", "run-id:", 1), "download", "upload", 1), WorkflowOrdinary},
	} {
		before := "on: workflow_call\npermissions: {}\njobs:\n  a:\n    runs-on: ubuntu-latest\n    environment: production\n    steps:\n" + tt.steps
		repo := calledHere(repoFacts{Required: []string{"none"}, KeysOnMainOnly: true})
		if got := classifyWorkflowEdit(classPath, regular(before), regular(before+"      - run: ./b\n"), repo); got != tt.want {
			t.Errorf("%s: class = %q, want %q", tt.name, got, tt.want)
		}
	}
}

// TestACalledJobRenamedKeepsItsIf: under another id it is a new job, and one without
// the old one's if.
func TestACalledJobRenamedKeepsItsIf(t *testing.T) {
	file := func(on, id, condition string) workflowVersion {
		return regular("on: " + on + "\npermissions: {}\njobs:\n  z:\n    runs-on: ubuntu-latest\n    steps: [{run: a}]\n  " + id + ":\n    runs-on: ubuntu-latest\n" + condition + "    steps: [{run: a, env: {K: '${{ secrets.K }}'}}]\n")
	}
	repo := repoFacts{Required: []string{"none"}, KeysOnMainOnly: true}
	for _, tt := range []struct {
		on, condition string
		want          WorkflowClass
	}{
		{"workflow_call", "    if: vars.x\n", WorkflowSecrets},
		{"schedule", "    if: vars.x\n", WorkflowOrdinary},
		{"schedule", "    if: github.ref == 'refs/heads/main'\n", WorkflowGuard},
	} {
		if got := classifyWorkflowEdit(classPath, file(tt.on, "a", tt.condition), file(tt.on, "b", ""), repo); got != tt.want {
			t.Errorf("%s with %q: class = %q, want %q", tt.on, tt.condition, got, tt.want)
		}
	}
}

// TestAGuardKeepsEveryPart edits what lets a job run in a file only insiders start.
func TestAGuardKeepsEveryPart(t *testing.T) {
	const base = `on: schedule
permissions: {}
jobs:
  who:
    if: github.repository == 'o/r' && vars.x
    runs-on: ubuntu-latest
    steps: [{run: a}]
  middle:
    needs: who
    runs-on: ubuntu-latest
    steps: [{run: a}]
  last:
    needs: [middle, other]
    runs-on: ubuntu-latest
    steps:
      - run: a
        if: github.actor == 'me'
      - run: b
        if: steps.a.outputs.b
  other:
    if: vars.y
    runs-on: ubuntu-latest
    steps: [{run: a}]
`
	for _, tt := range []struct {
		name, from, to string
		want           WorkflowClass
	}{
		{"a guard dropped", "    if: github.repository == 'o/r' && vars.x\n", "", WorkflowGuard},
		{"a guard loosened", "'o/r' && vars.x", "'o/r' || vars.x", WorkflowGuard},
		{"a guard's other part", " && vars.x", "", WorkflowGuard},
		{"a need that is guarded", "    needs: who\n", "", WorkflowGuard},
		{"a need that needs one", "[middle, other]", "[other]", WorkflowGuard},
		{"a need that is not", "[middle, other]", "[middle]", WorkflowOrdinary},
		{"a job renamed that needs a guarded one", "  middle:\n    needs: who\n", "  renamed:\n", WorkflowGuard},
		{"a job renamed that needs one through another", "  last:\n    needs: [middle, other]\n", "  renamed:\n", WorkflowGuard},
		{"a job renamed that needs no guarded one", "  other:\n    if: vars.y\n", "  renamed:\n", WorkflowOrdinary},
		{"a job that no longer waits", "    needs: who\n", "    needs: who\n    if: always()\n", WorkflowGuard},
		{"a job that waits for one more thing", "    needs: who\n", "    needs: who\n    if: vars.z\n", WorkflowOrdinary},
		{"a step's guard dropped", "        if: github.actor == 'me'\n", "", WorkflowGuard},
		{"a step with a guard replaced", "run: a\n        if: github.actor == 'me'", "uses: ./.github/actions/x", WorkflowGuard},
		{"a step's own condition", "        if: steps.a.outputs.b\n", "", WorkflowOrdinary},
		{"another job's condition", "    if: vars.y\n", "", WorkflowOrdinary},
	} {
		if strings.Count(base, tt.from) != 1 {
			t.Fatalf("%q is in the base %d times", tt.from, strings.Count(base, tt.from))
		}
		after := strings.Replace(base, tt.from, tt.to, 1)
		if got := classifyWorkflowEdit(classPath, regular(base), regular(after), repoFacts{Required: []string{"none"}}); got != tt.want {
			t.Errorf("%s: class = %q, want %q", tt.name, got, tt.want)
		}
	}
}

// TestATriggerNeverReachesMoreBranches: a schedule or a path is not who may start it.
func TestATriggerNeverReachesMoreBranches(t *testing.T) {
	for _, tt := range []struct {
		from, to string
		want     WorkflowClass
	}{
		{"{push: {branches: [main]}}", "push", WorkflowTrigger},
		{"{push: {branches: [main]}}", "{push: {branches: [main, x]}}", WorkflowTrigger},
		{"{push: {branches: [main]}}", "{push: {branches: [main], tags: [x]}}", WorkflowTrigger},
		{"{push: {branches: [main, x]}}", "{push: {branches: [main]}}", WorkflowOrdinary},
		{"{push: {branches: [main], paths: [a]}}", "{push: {branches: [main]}}", WorkflowOrdinary},
		{"{push: {branches-ignore: [x]}}", "{push: {branches-ignore: [y]}}", WorkflowTrigger},
		{"{push: {tags-ignore: [x]}}", "{push: {tags-ignore: [y]}}", WorkflowTrigger},
		{"{schedule: [{cron: 0 1 * * *}]}", "{schedule: [{cron: 0 2 * * *}]}", WorkflowOrdinary},
		{"schedule", "[schedule, workflow_dispatch]", WorkflowTrigger},
	} {
		file := func(on string) workflowVersion {
			return regular("on: " + on + "\npermissions: {}\njobs:\n  a:\n    runs-on: ubuntu-latest\n    steps: [{run: a}]\n")
		}
		if got := classifyWorkflowEdit(classPath, file(tt.from), file(tt.to), repoFacts{Required: []string{"none"}}); got != tt.want {
			// Every job is judged elsewhere, so only the trigger differs.
			t.Errorf("%s to %s: class = %q, want %q", tt.from, tt.to, got, tt.want)
		}
	}
}

// TestASecretIsReadThroughAnIndex changes the value of one variable.
func TestASecretIsReadThroughAnIndex(t *testing.T) {
	file := func(value string) workflowVersion {
		return regular("on: schedule\npermissions: {}\njobs:\n  a:\n    runs-on: ubuntu-latest\n    steps:\n      - run: a\n        env:\n          OTHER: ${{ secrets.B }}\n          K: \"${{ " + value + " }}\"\n")
	}
	for _, tt := range []struct {
		from, to string
		want     WorkflowClass
	}{
		{"secrets['A']", "secrets.A", WorkflowOrdinary},
		{"secrets.A", "SECRETS [ 'a' ]", WorkflowOrdinary},
		{"secrets['A']", "secrets['B']", WorkflowOrdinary},
		{"secrets['A']", "secrets['NEW']", WorkflowSecrets},
		{"secrets[vars.a]", "secrets[vars.b]", WorkflowSecrets},
		{"secrets[format('{0}', 'A')]", "secrets[format('{0}', 'B')]", WorkflowSecrets},
		{"toJSON(secrets)", "fromJSON(toJSON(secrets)).NEW", WorkflowSecrets},
		{"toJSON(secrets)", "secrets.*", WorkflowSecrets},
		{"toJSON(secrets)", "'x'", WorkflowOrdinary},
		{"'secrets'", "'secrets[''A'']'", WorkflowOrdinary},
	} {
		if got := classifyWorkflowEdit(classPath, file(tt.from), file(tt.to), classRepo); got != tt.want {
			t.Errorf("%s to %s: class = %q, want %q", tt.from, tt.to, got, tt.want)
		}
	}
	for _, where := range []string{"env: {K: V}\njobs:\n  a:\n", "jobs:\n  a:\n    env: {K: V}\n"} {
		shared := func(index string) workflowVersion {
			return regular("on: schedule\npermissions: {}\n" + strings.Replace(where, "V", "'${{ secrets["+index+"] }}'", 1) + "    runs-on: ubuntu-latest\n    steps: [{run: a}]\n")
		}
		if got := classifyWorkflowEdit(classPath, shared("vars.a"), shared("vars.b"), classRepo); got != WorkflowSecrets {
			t.Errorf("in %q: class = %q, want %q", where, got, WorkflowSecrets)
		}
	}
	// A value that stays may name them all, whatever else changes around it.
	whole := string(file("toJSON(secrets)").Content)
	for _, pair := range [][2]string{{"run: a", "run: b"}, {"    steps:\n", "    steps:\n      - run: first\n"}, {"secrets.B", "secrets.B || 'x'"}} {
		want := WorkflowOrdinary
		if got := classifyWorkflowEdit(classPath, regular(whole), regular(strings.Replace(whole, pair[0], pair[1], 1)), classRepo); got != want {
			t.Errorf("%s: class = %q, want %q", pair[1], got, want)
		}
	}
	if got := classifyWorkflowEdit(classPath, regular(whole), regular(strings.Replace(whole, "jobs:\n", "jobs:\n  b:\n    runs-on: ubuntu-latest\n    steps: [{run: \"${{ toJSON(secrets) }}\"}]\n", 1)), classRepo); got != WorkflowSecrets {
		t.Errorf("another job with every secret: class = %q, want %q", got, WorkflowSecrets)
	}
}

// TestPowerNeverReachesAnActionThatIsNotPinned gives power to a job that holds an
// action from another repository.
func TestPowerNeverReachesAnActionThatIsNotPinned(t *testing.T) {
	const (
		tagged = "      - uses: evil/tool@v1\n"
		pinned = "      - uses: evil/tool@3c5077e51419868618aeaa5fe8019c62421857d6\n"
		local  = "      - uses: ./.github/actions/x\n"
		script = "      - run: ./a\n"
		none   = "    permissions: {}\n"
		write  = "    permissions: {issues: write}\n"
		more   = "    permissions: {issues: write, contents: write}\n"
		env    = "        env: {K: '${{ secrets.K }}'}\n"
	)
	file := func(job, steps string) workflowVersion {
		return regular("on: schedule\npermissions: {}\njobs:\n  first:\n    runs-on: ubuntu-latest\n    steps:\n" + script + env + "  a:\n    runs-on: ubuntu-latest\n" + job + "    steps:\n" + steps)
	}
	for _, tt := range []struct {
		name                         string
		jobWas, stepsWas, job, steps string
		want                         WorkflowClass
	}{
		{"power beside a tag", none, tagged, write, tagged, WorkflowPermissions},
		{"more permission beside a tag", write, tagged, more, tagged, WorkflowPermissions},
		{"a secret beside a tag", write, tagged + script, write, tagged + script + env, WorkflowAction},
		{"the same power beside a tag", write, tagged + script, write, tagged + "      - run: ./b\n", WorkflowOrdinary},
		{"a secret beside an image", none + "    container: evil/x\n", script, none + "    container: evil/x\n", script + env, WorkflowAction},
		{"a secret beside a service", none + "    services: {a: {image: evil/x}}\n", script, none + "    services: {a: {image: evil/x}}\n", script + env, WorkflowAction},
		{"a secret beside a commit", none, pinned + script, none, pinned + script + env, WorkflowOrdinary},
		{"a secret beside an action here", none, local + script, none, local + script + env, WorkflowOrdinary},
		{"less power beside a tag", more, tagged, write, tagged, WorkflowOrdinary},
	} {
		if got := classifyWorkflowEdit(classPath, file(tt.jobWas, tt.stepsWas), file(tt.job, tt.steps), classRepo); got != tt.want {
			t.Errorf("%s: class = %q, want %q", tt.name, got, tt.want)
		}
	}
}

// TestANewActionNeverReadsASharedSecret adds an action main uses to a job whose own
// or workflow's env names a secret.
func TestANewActionNeverReadsASharedSecret(t *testing.T) {
	const known = "evil/tool@3c5077e51419868618aeaa5fe8019c62421857d6"
	for _, tt := range []struct {
		name, top, job, step string
		want                 WorkflowClass
	}{
		{"a job's secret", "", "    env: {K: '${{ secrets.K }}'}\n", "      - uses: " + known + "\n", WorkflowSecrets},
		{"the workflow's secret", "env: {K: \"${{ secrets['K'] }}\"}\n", "", "      - uses: " + known + "\n", WorkflowSecrets},
		{"no secret", "env: {K: a}\n", "", "      - uses: " + known + "\n", WorkflowOrdinary},
		{"an action here", "", "    env: {K: '${{ secrets.K }}'}\n", "      - uses: ./.github/actions/x\n", WorkflowOrdinary},
		{"an action here that is not read", "", "    env: {K: '${{ secrets.K }}'}\n", "      - uses: ./.github/actions/y\n", WorkflowComposite},
		{"a script", "", "    env: {K: '${{ secrets.K }}'}\n", "      - run: ./b\n", WorkflowOrdinary},
	} {
		base := "on: schedule\npermissions: {}\n" + tt.top + "jobs:\n  a:\n    runs-on: ubuntu-latest\n" + tt.job + "    steps:\n      - run: ./a\n"
		repo := repoFacts{Required: []string{"none"}, Actions: []string{known}, Files: map[string][]byte{".github/actions/x/action.yml": []byte("runs:\n  using: composite\n  steps:\n    - run: a\n      shell: bash\n")}}
		if got := classifyWorkflowEdit(classPath, regular(base), regular(base+tt.step), repo); got != tt.want {
			t.Errorf("%s: class = %q, want %q", tt.name, got, tt.want)
		}
	}
}

func TestAMatrixOfAJobWithPowerWaits(t *testing.T) {
	for level, want := range map[string]WorkflowClass{"write": WorkflowGuard, "read": WorkflowOrdinary} {
		file := func(values string) workflowVersion {
			return regular("on: schedule\njobs:\n  a:\n    runs-on: ubuntu-latest\n    permissions: {contents: " + level + "}\n    strategy: {matrix: {a: [" + values + "]}}\n    steps: [{run: a}]\n")
		}
		if got := classifyWorkflowEdit(classPath, file("1"), file("1, 2"), classRepo); got != want {
			t.Errorf("contents: %s: class = %q, want %q", level, got, want)
		}
	}
}

// TestAGuardIsReadOnlyFromAConditionThatCloses: a comparison inside an index or an
// unclosed bracket decides nothing.
func TestAGuardIsReadOnlyFromAConditionThatCloses(t *testing.T) {
	const guard = "github.ref == 'refs/heads/main'"
	for condition, want := range map[string]bool{
		guard: true, "(a || b) && " + guard: true, "a[0] && " + guard: true, "f('(', '[') && " + guard: true,
		"a[b && " + guard + " && c]": false, "a[(b && " + guard + ") && c]": false,
		"a) && " + guard: false, "a] && " + guard: false, "(a && " + guard: false, "[(]) && " + guard: false,
		guard + " && 'a": false, guard + " && (a": false, guard + " && [a": false,
	} {
		n := &yaml.Node{Kind: yaml.ScalarNode, Value: condition}
		if got := slices.Contains(conditions(n), guard); got != want {
			t.Errorf("%s: a guard is read %t, want %t", condition, got, want)
		}
	}
}

// TestAnOutsidersCheckoutIsNotCopiedIntoAJobWithPower takes what a job checks out
// from another job of the file.
func TestAnOutsidersCheckoutIsNotCopiedIntoAJobWithPower(t *testing.T) {
	const (
		own    = "      - uses: actions/checkout@0c5077e51419868618aeaa5fe8019c62421857d6\n"
		write  = "    permissions: {issues: write}\n"
		none   = "    permissions: {}\n"
		fixed  = "{repository: o/r, ref: r}"
		theirs = "{ref: '${{ inputs.ref }}'}"
	)
	file := func(first, firstWith, second, secondWith string) workflowVersion {
		s := "on: schedule\njobs:\n"
		for _, job := range [][3]string{{"a", first, firstWith}, {"b", second, secondWith}} {
			s += "  " + job[0] + ":\n    runs-on: ubuntu-latest\n" + job[1] + "    steps:\n" + own
			if job[2] != "" {
				s += "        with: " + job[2] + "\n"
			}
		}
		return regular(s)
	}
	for _, tt := range []struct {
		name          string
		before, after workflowVersion
		waits         bool
	}{
		{"from a job with power", file(write, fixed, write, ""), file(write, fixed, write, fixed), false},
		{"from a job without", file(none, fixed, write, ""), file(none, fixed, write, fixed), true},
		{"half of a pair", file(write, fixed, write, ""), file(write, fixed, write, "{repository: o/r}"), true},
		{"an outsider's from a job with power", file(write, theirs, write, ""), file(write, theirs, write, theirs), true},
		{"its own outsider's, kept", file(write, theirs, none, ""), file(write, "{ref: '${{ inputs.ref }}', fetch-depth: 0}", none, ""), true},
		{"power for a job that has one", file(none, fixed, none, ""), file(write, fixed, none, ""), true},
		{"into a job without power", file(write, fixed, none, ""), file(write, fixed, none, theirs), true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := classifyWorkflowEdit(classPath, tt.before, tt.after, classRepo); (got != WorkflowOrdinary) != tt.waits {
				t.Fatalf("class = %q, want one that waits: %t", got, tt.waits)
			}
		})
	}
}

// TestACheckoutMayRepeatWhatTheFileChecksOut: a ref or repository the file never
// checked out waits in a job with power.
func TestACheckoutMayRepeatWhatTheFileChecksOut(t *testing.T) {
	const pinnedCheckout = "      - uses: actions/checkout@0c5077e51419868618aeaa5fe8019c62421857d6\n"
	base := "on: schedule\npermissions: {contents: write}\njobs:\n  a:\n    runs-on: ubuntu-latest\n    steps:\n" + pinnedCheckout + "        with: {ref: r, repository: o/r, persist-credentials: false}\n"
	for with, want := range map[string]WorkflowClass{
		"{ref: r}":                      WorkflowAction,
		"{ref: r, repository: o/r}":     WorkflowOrdinary,
		"{fetch-depth: 0}":              WorkflowOrdinary,
		"{persist-credentials: true}":   WorkflowOrdinary, // as a new checkout is without it
		"{repository: o/r}":             WorkflowAction,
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
		{"an input", "", "    with: {a: b, c: '${{ inputs.d }}'}\n", WorkflowReusable},
		{"an input beside an outsider's", "    with: {a: '${{ github.head_ref }}'}\n", "    with: {a: '${{ github.head_ref }}', b: c}\n", WorkflowOutsiderCode},
		{"an input of a whole context", "", "    with: {a: '${{ toJSON(vars) }}'}\n", WorkflowReusable},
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
		{"main's own copy", "[schedule, repository_dispatch]", write, WorkflowOrdinary, WorkflowOrdinary},
		{"main's own copy for an outsider", "[pull_request_target, workflow_run, issues, issue_comment]", write, WorkflowOutsiderCode, WorkflowOutsiderCode},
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

// TestANewWorkflowWaits: a new file is read by the owner, whatever it holds.
func TestANewWorkflowWaits(t *testing.T) {
	after := regular("on: pull_request\npermissions: {}\njobs:\n  a:\n    runs-on: ubuntu-latest\n    steps: [{run: a}]\n")
	if got := classifyWorkflowEdit(classPath, workflowVersion{Mode: absentFileMode}, after, repoFacts{Required: []string{"go"}}); got != WorkflowFileShape {
		t.Fatalf("class = %q, want %q", got, WorkflowFileShape)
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
		{"added", classPath, workflowVersion{Mode: "000000"}, after, WorkflowFileShape},
		{"removed", classPath, before, workflowVersion{Mode: "000000"}, WorkflowFileShape},
		{"made a link", classPath, before, with(after, "120000"), WorkflowFileShape},
		{"was a link", classPath, with(before, "120000"), after, WorkflowFileShape},
		{"made executable", classPath, before, with(before, "100755"), WorkflowFileShape},
		{"a composite action", ".github/actions/x/action.yml", before, after, WorkflowUnclassified},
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

// TestAScriptStepInEveryWorkflowHere adds one to the first job of each
// workflow in this repository. The file whose jobs are required holds it, and so
// do those with power that a pull request from a fork, or a caller not known, starts.
func TestAScriptStepInEveryWorkflowHere(t *testing.T) {
	paths, err := filepath.Glob(filepath.Join("..", "..", workflowsDir, "*.yml"))
	if err != nil || len(paths) == 0 {
		t.Fatalf("no workflow files: %v", err)
	}
	files := map[string][]byte{}
	var all []string
	for _, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, workflowsDir+"/"+filepath.Base(p))
		files[all[len(all)-1]] = b
	}
	for _, p := range paths {
		name := filepath.Base(p)
		t.Run(name, func(t *testing.T) {
			b := files[workflowsDir+"/"+name]
			after := strings.Replace(string(b), "    steps:\n", "    steps:\n      - run: echo more\n", 1)
			want := WorkflowOrdinary
			switch name {
			case "ci.yml":
				want = WorkflowRequiredCheck
			case "evidence-cleanup.yml", "automerge-withdraw.yml", "pr-review.yml", "run.yml", "caller-probe.yml", "caller-probe-nested.yml",
				"check.yml", "fix-await.yml", "fix-round.yml", "model.yml", "rebase-repair.yml":
				// The rest can be called, and nothing here calls them or what does is one of those.
				want = WorkflowOutsiderCode
			}
			repo := repoFacts{Required: []string{"go", "web"}, KeysOnMainOnly: true, Files: files, CalledHere: all}
			if got := classifyWorkflowEdit(workflowsDir+"/"+name, regular(string(b)), regular(after), repo); got != want {
				t.Fatalf("class = %q, want %q", got, want)
			}
			w, err := parseWorkflow(b)
			if err != nil {
				t.Fatal(err)
			}
			repo.CalledHere = nil
			if got := classifyWorkflowEdit(workflowsDir+"/"+name, regular(string(b)), regular(after), repo); w.callable() && got == WorkflowOrdinary {
				t.Fatal("it passes where another repository may call it")
			}
		})
	}
}

// FuzzClassifyWorkflowEdit: an edit is ordinary only between two files the
// classifier reads, and never gives an unread branch or an outsider's code power,
// or a job a sign-in, an environment or a secret the file did not name, whatever
// the bytes.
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
		if !sameNode(files[0].root, files[1].root) && files[1].givesABranchPower(false) {
			t.Fatalf("an edit of a file a branch runs with power is ordinary:\n%s", after)
		}
		for id, job := range files[1].jobs {
			if env := job.fields["environment"]; env != nil && !sameNode(env, files[0].jobs[id].fields["environment"]) {
				t.Fatalf("an edit that sets an environment is ordinary:\n%s", after)
			}
			was, now := files[0].jobPermissions(files[0].jobs[id]), files[1].jobPermissions(job)
			if _, had := files[0].jobs[id]; had && (signsIn(now) && !signsIn(was) || levelOf(now, "actions") > max(levelOf(was, "actions"), tokenLevel("read"))) {
				t.Fatalf("an edit that adds a sign-in or a write of actions is ordinary:\n%s", after)
			}
			if files[1].risksKeys(files[0]) && !files[0].risksKeys(files[0]) {
				t.Fatalf("an edit that gives an outsider's code power is ordinary:\n%s", after)
			}
		}
		for _, s := range scalars(files[1].root) {
			if low := strings.ToLower(s); strings.Contains(low, "${{ secrets.") && !strings.Contains(strings.ToLower(string(before)), "secrets.") {
				t.Fatalf("an edit that adds a secret is ordinary:\n%s", after)
			}
		}
	})
}
