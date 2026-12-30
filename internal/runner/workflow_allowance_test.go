package runner

import (
	"strings"
	"testing"
)

// allowanceCase is one edit of a base file: from is replaced by to.
type allowanceCase struct {
	name, from, to string
	want           WorkflowClass
}

func checkAllowance(t *testing.T, base string, repo repoFacts, cases []allowanceCase) {
	t.Helper()
	for _, tt := range cases {
		if strings.Count(base, tt.from) != 1 {
			t.Fatalf("%s: %q is in the base %d times", tt.name, tt.from, strings.Count(base, tt.from))
		}
		after := strings.Replace(base, tt.from, tt.to, 1)
		if _, err := parseWorkflow([]byte(after)); err != nil {
			t.Fatalf("%s: %v", tt.name, err)
		}
		if got := classifyWorkflowEdit(classPath, regular(base), regular(after), repo); got != tt.want {
			t.Errorf("%s: class = %q, want %q", tt.name, got, tt.want)
		}
	}
}

const sameRepoIf = "github.event.pull_request.head.repo.full_name == github.repository"

// TestAPullRequestOfThisRepositoryIsNoOutsider edits scripts in a file whose every
// job with power is out of reach of a pull request from a fork.
func TestAPullRequestOfThisRepositoryIsNoOutsider(t *testing.T) {
	const base = `on: pull_request_target
permissions: {}
env: {T: a}
jobs:
  first:
    if: FIRST
    runs-on: ubuntu-latest
    permissions: {issues: write}
    steps: [{run: a}]
  second:
    needs: first
    if: SECOND
    runs-on: ubuntu-latest
    permissions: {issues: write}
    steps: [{run: b}]
  free:
    runs-on: ubuntu-latest
    steps: [{run: c}]
`
	repo := repoFacts{Required: []string{"none"}}
	for _, tt := range []struct {
		name, first, second string
		want                WorkflowClass
	}{
		{"guarded", sameRepoIf + " && vars.x", "needs.first.outputs.a", WorkflowOrdinary},
		{"guarded as one expression", "${{ vars.x && " + sameRepoIf + " }}", "vars.x", WorkflowOrdinary},
		{"no guard", "vars.x", "vars.x", WorkflowOutsiderCode},
		{"a guard or another", sameRepoIf + " || vars.x", "vars.x", WorkflowOutsiderCode},
		{"a guard inside an or", "(" + sameRepoIf + " || vars.x) && vars.y", "vars.x", WorkflowOutsiderCode},
		{"the opposite guard", strings.Replace(sameRepoIf, "==", "!=", 1), "vars.x", WorkflowOutsiderCode},
		{"a guard that is text", "\" ${{ " + sameRepoIf + " }}\"", "vars.x", WorkflowOutsiderCode},
		{"the base's repository", strings.Replace(sameRepoIf, "head", "base", 1), "vars.x", WorkflowOutsiderCode},
		{"a job that always runs", sameRepoIf, "always()", WorkflowOutsiderCode},
		{"a job that runs unless cancelled", sameRepoIf, "\"!cancelled()\"", WorkflowOutsiderCode},
		{"a job that runs after a failure", sameRepoIf, "failure() || vars.x", WorkflowOutsiderCode},
		{"a job that asks whether the guarded one ran", sameRepoIf, "\"!cancelled() && needs.first.result != 'skipped'\"", WorkflowOrdinary},
		{"a job that asks it in an or", sameRepoIf, "\"!cancelled() && needs.first.result != 'skipped' || vars.x\"", WorkflowOutsiderCode},
		{"a job that asks about another", sameRepoIf, "\"!cancelled() && needs.free.result != 'skipped'\"", WorkflowOutsiderCode},
		{"a job that asks about a failure", sameRepoIf, "\"!cancelled() && needs.first.result != 'failure'\"", WorkflowOutsiderCode},
	} {
		file := strings.NewReplacer("FIRST", tt.first, "SECOND", tt.second).Replace(base)
		checkAllowance(t, file, repo, []allowanceCase{
			{tt.name + ": a script", "run: b", "run: d", tt.want},
			{tt.name + ": the workflow's env", "T: a", "T: b", tt.want},
		})
	}
	guarded := strings.NewReplacer("FIRST", sameRepoIf, "SECOND", "vars.x").Replace(base)
	checkAllowance(t, guarded, repo, []allowanceCase{
		{"the guard dropped", "    if: " + sameRepoIf + "\n", "", WorkflowOutsiderCode},
		{"the guard narrowed", sameRepoIf, sameRepoIf + " && vars.x", WorkflowGuard},
		{"the need dropped", "    needs: first\n", "", WorkflowOutsiderCode},
		{"a job that always runs", "if: vars.x", "if: always()", WorkflowOutsiderCode},
		{"code of the pull request", "run: c", "run: gh pr checkout 1", WorkflowOutsiderCode},
	})
	// Someone outside can comment on, or act in another way about, a pull request
	// from here, so the guard holds for what only its author or an insider does.
	for on, want := range map[string]WorkflowClass{
		"pull_request_target": WorkflowOrdinary, "[pull_request, pull_request_target, push]": WorkflowOrdinary,
		"{pull_request_target: {types: [labeled, edited, closed]}}": WorkflowOrdinary,
		"pull_request_review": WorkflowOutsiderCode, "pull_request_review_comment": WorkflowOutsiderCode,
		"[pull_request_target, pull_request_review]": WorkflowOutsiderCode, "[pull_request_target, issue_comment]": WorkflowOutsiderCode,
		"[pull_request_target, not_an_event]": WorkflowOutsiderCode, "workflow_run": WorkflowOutsiderCode,
	} {
		file := strings.NewReplacer("on: pull_request_target", "on: "+on, "permissions: {issues: write}", "environment: one").Replace(guarded)
		checkAllowance(t, file, repoFacts{Required: []string{"none"}, KeysOnMainOnly: true}, []allowanceCase{
			{on + ": the guarded job", "run: a", "run: d", want},
			{on + ": the job that needs it", "run: b", "run: d", want},
		})
	}
	cycle := strings.NewReplacer("    if: FIRST\n", "    needs: second\n", "SECOND", "vars.x").Replace(base)
	checkAllowance(t, cycle, repo, []allowanceCase{{"jobs that need each other", "run: b", "run: d", WorkflowOutsiderCode}})
	unguarded := strings.NewReplacer("FIRST", "vars.x", "SECOND", "vars.x").Replace(base)
	checkAllowance(t, unguarded, repo, []allowanceCase{
		{"a guard the edit adds", "    if: vars.x\n    runs-on: ubuntu-latest\n    permissions: {issues: write}\n    steps: [{run: a}]\n",
			"    if: " + sameRepoIf + "\n    runs-on: ubuntu-latest\n    permissions: {issues: write}\n    steps: [{run: d}]\n", WorkflowOutsiderCode},
	})
}

// TestAnEnvTakesWhatNoOutsiderWrites: the base branch exists already, and the head
// before a push is a hash.
func TestAnEnvTakesWhatNoOutsiderWrites(t *testing.T) {
	base := "on: schedule\npermissions: {}\njobs:\n  a:\n    runs-on: ubuntu-latest\n    steps:\n      - run: a\n        env: {A: b}\n"
	for value, want := range map[string]WorkflowClass{
		"github.event.before": WorkflowOrdinary, "github.event.pull_request.base.ref": WorkflowOrdinary,
		"github.event.pull_request.head.ref": WorkflowExpression, "github.event.pull_request.base.label": WorkflowExpression,
		"github.event.pull_request.title": WorkflowExpression, "github.event": WorkflowExpression,
		"github.event.before || github.head_ref": WorkflowExpression, "secrets.NEW || github.event.before": WorkflowSecrets,
	} {
		checkAllowance(t, base, repoFacts{Required: []string{"none"}}, []allowanceCase{
			{value, "A: b", "A: '${{ " + value + " }}'", want},
		})
	}
	checkAllowance(t, base, repoFacts{Required: []string{"none"}}, []allowanceCase{
		{"the base branch in a script", "run: a", "run: a ${{ github.event.pull_request.base.ref }}", WorkflowExpression},
		{"it in a loader's variable", "A: b", "BASH_ENV: '${{ github.event.pull_request.base.ref }}'", WorkflowExpression},
	})
}

// TestAJobMovesIntoAKnownEnvironment and changes nothing else about its power.
func TestAJobMovesIntoAKnownEnvironment(t *testing.T) {
	const (
		base  = "on: schedule\npermissions: {}\njobs:\n  a:\n    runs-on: ubuntu-latest\n    permissions: {issues: write}\n    steps:\n      - run: a\n        env: {K: '${{ secrets.K }}'}\n  b:\n    runs-on: ubuntu-latest\n    environment: two\n    steps: [{run: b, env: {L: '${{ secrets.L }}'}}]\n"
		perms = "    permissions: {issues: write}\n"
	)
	repo := repoFacts{Required: []string{"none"}, KeysOnMainOnly: true, Environments: []string{"one", "two"}}
	checkAllowance(t, base, repo, []allowanceCase{
		{"a known one", perms, perms + "    environment: one\n", WorkflowOrdinary},
		{"a known one with no deployment", perms, perms + "    environment: {name: one, deployment: false}\n", WorkflowOrdinary},
		{"one not on main", perms, perms + "    environment: three\n", WorkflowEnvironment},
		{"one named by an expression", perms, perms + "    environment: '${{ vars.x }}'\n", WorkflowEnvironment},
		{"one whose deployment is an expression", perms, perms + "    environment: {name: one, deployment: '${{ vars.x }}'}\n", WorkflowEnvironment},
		{"one with an address", perms, perms + "    environment: {name: one, url: 'https://x'}\n", WorkflowEnvironment},
		{"one for another", "environment: two", "environment: one", WorkflowEnvironment},
		{"none any more", "    environment: two\n", "", WorkflowEnvironment},
		{"a known one and less permission", perms, "    permissions: {}\n    environment: one\n", WorkflowEnvironment},
		{"a known one and more permission", perms, "    permissions: {issues: write, contents: write}\n    environment: one\n", WorkflowPermissions},
		{"a known one and another secret", perms + "    steps:\n      - run: a\n", perms + "    environment: one\n    steps:\n      - run: c\n        env: {L: '${{ secrets.L }}'}\n      - run: a\n", WorkflowEnvironment},
	})
	repo.Environments = nil
	checkAllowance(t, base, repo, []allowanceCase{{"with none known", perms, perms + "    environment: one\n", WorkflowEnvironment}})
	// The environment is power for a job that had none, and its code is judged again.
	repo.Environments = []string{"one"}
	checkAllowance(t, "on: schedule\npermissions: {}\njobs:\n  a:\n    runs-on: ubuntu-latest\n    steps: [{uses: evil/tool@v1}]\n", repo, []allowanceCase{
		{"beside a tag", "    steps:", "    environment: one\n    steps:", WorkflowAction},
	})
}

// TestASecretMainUsesReachesAnotherStep where no outsider's or branch's code can be.
func TestASecretMainUsesReachesAnotherStep(t *testing.T) {
	const (
		known = "a/b@3c5077e51419868618aeaa5fe8019c62421857d6"
		base  = "on: ON\npermissions: {}\njobs:\n  a:\n    runs-on: ubuntu-latest\n    environment: one\n    steps:\n      - run: a\n        env: {A: b}\n      - uses: " + known + "\n        with: {c: d}\n  b:\n    runs-on: ubuntu-latest\n    environment: one\n    steps:\n      - run: gh pr checkout 1\n        if: vars.x\n  c:\n    runs-on: ubuntu-latest\n    steps: [{run: g}]\n  d:\n    runs-on: ubuntu-latest\n    environment: one\n    steps:\n      - uses: a/tag@v1\n        with: {e: f}\n      - run: i\n"
	)
	repo := repoFacts{Required: []string{"none"}, KeysOnMainOnly: true, Secrets: []string{"K"}, Actions: []string{known, "a/tag@v1"}}
	clean := strings.Replace(base, "gh pr checkout 1", "h", 1)
	on := func(base, event string) string { return strings.Replace(base, "ON", event, 1) }
	step := func(want WorkflowClass) []allowanceCase {
		return []allowanceCase{{"a script", "A: b", "A: '${{ secrets.K }}'", want}}
	}
	checkAllowance(t, on(clean, "schedule"), repo, append(step(WorkflowOrdinary), []allowanceCase{
		{"by an index", "A: b", "A: \"${{ secrets['k'] }}\"", WorkflowOrdinary},
		{"another job", "run: g", "run: g, env: {A: '${{ secrets.K }}'}", WorkflowOrdinary},
		{"a known action by its commit", "c: d", "c: '${{ secrets.K }}'", WorkflowOrdinary},
		{"an action by its tag", "e: f", "e: '${{ secrets.K }}'", WorkflowSecrets},
		{"a script beside an action by its tag", "run: i", "run: i\n        env: {A: '${{ secrets.K }}'}", WorkflowAction},
		{"a local action", "      - run: i\n", "      - uses: ./.github/actions/x\n        with: {A: '${{ secrets.K }}'}\n", WorkflowSecrets},
		{"a secret main does not use", "A: b", "A: '${{ secrets.NEW }}'", WorkflowSecrets},
		{"every secret", "A: b", "A: '${{ toJSON(secrets) }}'", WorkflowSecrets},
		{"a job with an action by its tag", "  a:\n    runs-on: ubuntu-latest\n", "  a:\n    runs-on: ubuntu-latest\n    env: {A: '${{ secrets.K }}'}\n", WorkflowSecrets},
		{"a job of scripts", "    steps: [{run: g}]", "    env: {A: '${{ secrets.K }}'}\n    steps: [{run: g}]", WorkflowOrdinary},
	}...))
	for event, want := range map[string]WorkflowClass{
		"[schedule, workflow_run]": WorkflowSecrets, "[schedule, pull_request]": WorkflowSecrets, "workflow_call": WorkflowSecrets, "workflow_dispatch": WorkflowOrdinary,
	} {
		checkAllowance(t, on(clean, event), repo, step(want))
	}
	checkAllowance(t, on(base, "schedule"), repo, []allowanceCase{
		{"a job that runs a pull request's code", "run: gh pr checkout 1\n", "run: gh pr checkout 1\n        env: {A: '${{ secrets.K }}'}\n", WorkflowSecrets},
	})
	token := strings.Replace(on(clean, "schedule"), "permissions: {}", "permissions: {issues: write}", 1) + "  e:\n    runs-on: ubuntu-latest\n    steps: [{run: j, env: {A: '${{ github.token }}'}}]\n"
	checkAllowance(t, token, repo, []allowanceCase{
		{"the write token for a known action", "c: d", "c: '${{ github.token }}'", WorkflowSecrets},
		{"the write token for a script", "A: b", "A: '${{ github.token }}'", WorkflowOrdinary},
	})
	repo.Secrets = nil
	checkAllowance(t, on(clean, "schedule"), repo, step(WorkflowSecrets))
}

// TestARequiredJobGrowsOrIsReworded with every step still there, able to fail it.
func TestARequiredJobGrowsOrIsReworded(t *testing.T) {
	const (
		known = "a/b@3c5077e51419868618aeaa5fe8019c62421857d6"
		base  = `on: pull_request
permissions: {contents: read}
jobs:
  go:
    runs-on: ubuntu-latest
    steps:
      - uses: a/b@3c5077e51419868618aeaa5fe8019c62421857d6
        with: {c: d}
      - run: |
          set -euo pipefail
          go vet ./...
      - name: Test
        run: go test ./...
        shell: bash
`
		vet, test = "          go vet ./...\n", "        run: go test ./...\n"
		named     = "      - name: Test\n"
	)
	repo := repoFacts{Required: []string{"go"}, KeysOnMainOnly: true, Actions: []string{known, "a/tag@v1"}}
	checkAllowance(t, base, repo, []allowanceCase{
		{"a script before others", named, "      - run: bun install --frozen-lockfile\n        working-directory: web\n" + named, WorkflowOrdinary},
		{"a known action before others", named, "      - uses: " + known + "\n" + named, WorkflowOrdinary},
		{"a line more", vet, vet + "          go build ./...\n", WorkflowOrdinary},
		{"a quoted word", "go vet ./...\n", "go vet \"./...\"\n          go vet './cmd'\n", WorkflowOrdinary},
		{"another command", "go test ./...", "go test -race ./...", WorkflowOrdinary},
		{"an input", "c: d", "c: e", WorkflowOrdinary},
		{"a name", "name: Test", "name: Tests", WorkflowOrdinary},
		{"a script that ends the job", "        shell: bash\n", "        shell: bash\n      - run: a || b\n", WorkflowOrdinary},

		{"a step removed", named + test + "        shell: bash\n", "", WorkflowRequiredCheck},
		{"an if", test, test + "        if: vars.x\n", WorkflowRequiredCheck},
		{"a step that may fail", test, test + "        continue-on-error: true\n", WorkflowRequiredCheck},
		{"another shell", "shell: bash", "shell: 'true {0}'", WorkflowRequiredCheck},
		{"no shell", "        shell: bash\n", "", WorkflowRequiredCheck},
		{"an env", test, test + "        env: {GOFLAGS: -run=none}\n", WorkflowRequiredCheck},
		{"another directory", test, test + "        working-directory: web\n", WorkflowRequiredCheck},
		{"an action by its tag before others", named, "      - uses: a/tag@v1\n" + named, WorkflowRequiredCheck},
		{"an action not known", named, "      - uses: a/c@3c5077e51419868618aeaa5fe8019c62421857d6\n" + named, WorkflowRequiredCheck},
		{"a new step with an if", named, "      - run: a\n        if: vars.x\n" + named, WorkflowRequiredCheck},
		{"a new step with a shell", named, "      - run: a\n        shell: python\n" + named, WorkflowRequiredCheck},
		{"a line that fails the script dropped", "          go vet ./...\n", "", WorkflowOrdinary},
		{"the strict mode dropped", "          set -euo pipefail\n", "", WorkflowRequiredCheck},
	})
	for _, script := range []string{
		"go test ./... || true", "go test ./... | tee log", "go test ./...; true", "go test ./... &", "! go test ./...", "exit 0",
		"set +e", "trap true EXIT", "echo $(go test ./...)", "echo `go test ./...`", "if go test ./...", "echo BASH_ENV=x >> $GITHUB_ENV",
		"exec true", "return", "eval a", "source a", ". a", "alias go=true", "\\", "go() {", "go test && true", "GITHUB_PATH", "until go test", "while go test", "export PATH=x", "builtin exit 0", "PATH=/tmp", "GOFLAGS=-run=none go test", "function go", "declare x", "ls \"", "ls '", "ls \"'\"'", "e''xit 0", "e\"xi\"t 0", "$x 0", "hash -p x go", "enable -n go", "shopt -s x", "typeset x", "readonly x", "local x", "read x", "mapfile x", "command exit", "time exit",
	} {
		checkAllowance(t, base, repo, []allowanceCase{{script, vet, vet + "          " + script + "\n", WorkflowRequiredCheck}})
	}
	const order = "on: pull_request\npermissions: {}\njobs:\n  go:\n    runs-on: ubuntu-latest\n    steps:\n      - run: a\n        id: one\n      - run: b\n        id: two\n"
	const plain = "on: pull_request\npermissions: {}\njobs:\n  go:\n    runs-on: ubuntu-latest\n    steps:\n      - run: a\n      - run: |\n          test -s x || {\n            exit 1\n          }\n      - run: b\n"
	checkAllowance(t, plain, repo, []allowanceCase{
		{"two scripts swapped", "      - run: |\n          test -s x || {\n            exit 1\n          }\n      - run: b\n", "      - run: b\n      - run: |\n          test -s x || {\n            exit 1\n          }\n", WorkflowRequiredCheck},
		{"what ends the script repeated", "            exit 1\n          }\n", "            exit 1\n          }\n            exit 1\n", WorkflowRequiredCheck},
		{"what ends the script dropped", "            exit 1\n", "", WorkflowRequiredCheck},
	})
	checkAllowance(t, order, repo, []allowanceCase{
		{"steps in another order", "      - run: a\n        id: one\n      - run: b\n        id: two\n", "      - run: b\n        id: two\n      - run: a\n        id: one\n", WorkflowRequiredCheck},
	})
	needed := strings.Replace(order, "    runs-on", "    needs: first\n    runs-on", 1) + "  first:\n    runs-on: ubuntu-latest\n    steps: [{run: c}]\n"
	checkAllowance(t, needed, repo, []allowanceCase{{"a job it needs", "run: c", "run: d", WorkflowRequiredCheck}})
}

// TestALocalActionIsJudgedByTheJobsThatUseIt edits one action in a repository whose
// workflow gives it a job.
func TestALocalActionIsJudgedByTheJobsThatUseIt(t *testing.T) {
	const (
		p     = ".github/actions/x/action.yml"
		known = "a/b@3c5077e51419868618aeaa5fe8019c62421857d6"
		base  = `name: x
description: y
inputs:
  sum: {description: z, required: true}
outputs:
  dir: {description: z, value: '${{ steps.s.outputs.dir }}'}
runs:
  using: composite
  steps:
    - id: s
      if: inputs.sum
      shell: bash
      run: a
    - uses: a/b@3c5077e51419868618aeaa5fe8019c62421857d6
      with: {c: d}
`
		reads  = "on: schedule\npermissions: {}\njobs:\n  a:\n    runs-on: ubuntu-latest\n    steps: [{uses: ./.github/actions/x}]\n"
		writes = "on: schedule\npermissions: {contents: write}\njobs:\n  a:\n    runs-on: ubuntu-latest\n    steps: [{run: a}, {uses: $/.github/actions/x}]\n"
	)
	repoOf := func(files ...string) repoFacts {
		repo := repoFacts{Required: []string{"go"}, KeysOnMainOnly: true, Actions: []string{known}, Files: map[string][]byte{}}
		for i, f := range files {
			repo.Files[".github/workflows/"+string(rune('a'+i))+".yml"] = []byte(f)
		}
		return repo
	}
	classOf := func(path, before, after string, repo repoFacts) WorkflowClass {
		return classifyWorkflowEdit(path, regular(before), regular(after), repo)
	}
	for _, tt := range []allowanceCase{
		{"a script", "run: a", "run: b", WorkflowOrdinary},
		{"a comment", "name: x\n", "# c\nname: x\n", WorkflowOrdinary},
		{"a description", "description: y", "description: w", WorkflowOrdinary},
		{"a new script", "    - uses:", "    - shell: bash\n      run: c\n      env: {D: '${{ steps.s.outputs.dir }}'}\n    - uses:", WorkflowOrdinary},
		{"an output", "outputs.dir }}", "outputs.other }}", WorkflowOrdinary},
		{"an action not known", "    - uses:", "    - uses: a/c@v1\n    - uses:", WorkflowAction},
		{"an input into a script", "run: a", "run: a ${{ inputs.sum }}", WorkflowExpression},
		{"an outsider's text in a script", "run: a", "run: a ${{ github.head_ref }}", WorkflowExpression},
		{"an outsider's text as an output", "steps.s.outputs.dir }}", "github.head_ref }}", WorkflowExpression},
		{"a whole context as an output", "steps.s.outputs.dir }}", "toJSON(vars) }}", WorkflowExpression},
		{"an input that holds the token", "required: true}", "default: '${{ github.token }}'}", WorkflowSecrets},
		{"a sign-in", "    - uses:", "    - uses: google-github-actions/auth@7c6bc770dae815cd3e89ee6cdf493a5fab2cc093\n    - uses:", WorkflowCloudSignIn},
		{"a container", "using: composite", "using: docker", WorkflowUnclassified},
		{"a key not known", "description: y", "description: y\npre: z", WorkflowUnclassified},
		{"a step key not known", "      run: a\n", "      run: a\n      timeout-minutes: 5\n", WorkflowUnclassified},
	} {
		if strings.Count(base, tt.from) != 1 {
			t.Fatalf("%s: %q is in the base %d times", tt.name, tt.from, strings.Count(base, tt.from))
		}
		if got := classOf(p, base, strings.Replace(base, tt.from, tt.to, 1), repoOf(writes)); got != tt.want {
			t.Errorf("%s: class = %q, want %q", tt.name, got, tt.want)
		}
	}

	script := strings.Replace(base, "run: a", "run: b", 1)
	replaced := func(old, edited string) string { return strings.Replace(writes, old, edited, 1) }
	nested := repoOf(writes)
	nested.Files[".github/actions/y/action.yml"] = []byte("runs: {using: composite, steps: [{uses: ./.github/actions/x}]}")
	alone := repoOf(writes)
	alone.Files[p] = []byte(script)
	beside := repoOf(writes)
	beside.Files[".github/actions/y/action.yml"] = []byte("runs: {using: composite, steps: [{run: a, shell: bash}]}")
	itself := repoOf(writes)
	itself.Files[p] = []byte("# .github/actions/x\n" + script)
	for _, tt := range []struct {
		name string
		repo repoFacts
		want WorkflowClass
	}{
		{"beside another action", beside, WorkflowOrdinary},
		{"beside its own file, which names it", itself, WorkflowOrdinary},
		{"a job that reads", repoOf(reads), WorkflowOrdinary},
		{"both", repoOf(reads, writes), WorkflowOrdinary},
		{"beside its own file", alone, WorkflowOrdinary},
		{"no files known", repoFacts{Required: []string{"go"}}, WorkflowComposite},
		{"a job that uses another", repoOf(replaced("actions/x", "actions/xy")), WorkflowComposite},
		{"a checkout below", repoOf(reads, replaced("$/.github", "./sub/.github")), WorkflowOrdinary},
		{"a file that is not read", repoOf(writes, "on: &a push"), WorkflowComposite},
		{"another action that uses it", nested, WorkflowComposite},
		{"a job an outsider starts", repoOf(reads, replaced("schedule", "issue_comment")), WorkflowOutsiderCode},
		{"a job a branch starts", repoOf(reads, replaced("schedule", "push")), WorkflowBranchPower},
		{"a required job", repoOf(reads, replaced("  a:", "  go:")), WorkflowOrdinary},
		{"a job for a pull request here", repoOf(replaced("schedule", "pull_request_target"), reads), WorkflowOutsiderCode},
		{"a guarded job for one", repoOf(strings.Replace(replaced("schedule", "pull_request_target"), "    runs-on", "    if: "+sameRepoIf+"\n    runs-on", 1)), WorkflowOrdinary},
	} {
		if got := classOf(p, base, strings.Replace(script, "description: y", "description: w", 1), tt.repo); got != tt.want {
			t.Errorf("%s: class = %q, want %q", tt.name, got, tt.want)
		}
	}
	if got := classOf(p, base, strings.Replace(base, "run: a", "run: a || true", 1), repoOf(replaced("  a:", "  go:"))); got != WorkflowRequiredCheck {
		t.Errorf("a required job's script that hides a failure: class = %q, want %q", got, WorkflowRequiredCheck)
	}
	// What a required job reads from the action must not change either.
	output := strings.Replace(base, "outputs.dir }}", "outputs.other }}", 1)
	if got := classOf(p, base, output, repoOf(replaced("  a:", "  go:"))); got != WorkflowRequiredCheck {
		t.Errorf("a required job's output: class = %q, want %q", got, WorkflowRequiredCheck)
	}
	whole := strings.Replace(base, "steps.s.outputs.dir }}", "secrets[inputs.a] }}", 1)
	if got := classOf(p, whole, strings.Replace(whole, "inputs.a]", "inputs.b]", 1), repoOf(writes)); got != WorkflowSecrets {
		t.Errorf("an output of any secret: class = %q, want %q", got, WorkflowSecrets)
	}
	for name, got := range map[string]WorkflowClass{
		"a script beside it": classOf(".github/actions/x/run.sh", "a", "b", repoOf(writes)),
		"a file below":       classOf(".github/actions/x/sub/action.yml.txt", base, script, repoOf(writes)),
	} {
		if got != WorkflowComposite {
			t.Errorf("%s: class = %q, want %q", name, got, WorkflowComposite)
		}
	}
	if got := classifyWorkflowEdit(p, workflowVersion{Mode: absentFileMode}, regular(base), repoOf(writes)); got != WorkflowFileShape {
		t.Errorf("a new action: class = %q, want %q", got, WorkflowFileShape)
	}
}
