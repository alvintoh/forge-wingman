package runner

import (
	"strings"
	"testing"
)

// TestSuccessTakesOffTheDefaultCheck: an if that calls any status function replaces
// the success() a job with needs has.
func TestSuccessTakesOffTheDefaultCheck(t *testing.T) {
	const base = `on: pull_request_target
permissions: {}
jobs:
  first:
    if: github.event.pull_request.head.repo.full_name == github.repository
    runs-on: ubuntu-latest
    steps: [{run: a}]
  second:
    needs: first
    runs-on: ubuntu-latest
    environment: one
    permissions: {contents: write}
    steps: [{run: b, env: {K: '${{ secrets.K }}'}}]
`
	repo := repoFacts{Required: []string{"none"}, KeysOnMainOnly: true}
	const needs = "    needs: first\n"
	var cases []allowanceCase
	for _, condition := range []string{"success() || true", "success() == false", "\"!success()\"", "SUCCESS() || vars.x", "Always()", "success ()"} {
		cases = append(cases, allowanceCase{condition, needs, needs + "    if: " + condition + "\n", WorkflowOutsiderCode})
	}
	checkAllowance(t, base, repo, append(cases, allowanceCase{"no status", needs, needs + "    if: vars.x\n", WorkflowOrdinary}))
}

// TestACalledWorkflowIsStartedByItsCallers edits a workflow others call. It waits
// unless every caller is known and none lets an outsider in.
func TestACalledWorkflowIsStartedByItsCallers(t *testing.T) {
	const (
		p    = ".github/workflows/called.yml"
		base = `on:
  workflow_call:
    inputs: {x: {type: string, default: a}}
permissions: {}
jobs:
  a:
    if: IF
    runs-on: ubuntu-latest
    environment: one
    steps:
      - run: test -n "$X"
      - run: b
        env: {X: '${{ inputs.x }}'}
  c:
    runs-on: ubuntu-latest
    steps: [{run: d}, {uses: ./.github/actions/x}]
`
		action = "runs:\n  using: composite\n  steps:\n    - run: a\n      shell: bash\n"
	)
	caller := func(on, uses string) string {
		return "on: " + on + "\npermissions: {}\njobs:\n  a:\n    uses: " + uses + "\n"
	}
	const called = "./.github/workflows/called.yml"
	for _, tt := range []struct {
		name, condition string
		files           map[string]string
		unknown         bool
		want            WorkflowClass
	}{
		{name: "an insider's caller", files: map[string]string{"one": caller("schedule", called)}, want: WorkflowOrdinary},
		{name: "from the repository's own root", files: map[string]string{"one": caller("workflow_dispatch", "$/.github/workflows/called.yml")}, want: WorkflowOrdinary},
		{name: "no caller", files: map[string]string{"one": caller("schedule", "./.github/workflows/other.yml")}, want: WorkflowOutsiderCode},
		{name: "no files", want: WorkflowOutsiderCode},
		{name: "a caller elsewhere", files: map[string]string{"one": caller("schedule", called)}, unknown: true, want: WorkflowOutsiderCode},
		{name: "a caller that is not read", files: map[string]string{"one": caller("schedule", called), "two": "on: &a push"}, want: WorkflowOutsiderCode},
		{name: "an outsider's caller", files: map[string]string{"one": caller("schedule", called), "two": caller("issue_comment", called)}, want: WorkflowOutsiderCode},
		{name: "in another case", files: map[string]string{"one": caller("schedule", called), "two": caller("issue_comment", "./.github/workflows/CALLED.yml")}, want: WorkflowOutsiderCode},
		{name: "by this repository's name", files: map[string]string{"one": caller("schedule", called), "two": caller("issue_comment", "o/r/.github/workflows/called.yml@main")}, want: WorkflowOutsiderCode},
		{name: "a caller's caller", files: map[string]string{"one": caller("workflow_call", called), "two": caller("issue_comment", "./.github/workflows/one.yml")}, want: WorkflowOutsiderCode},
		{name: "a caller's insider caller", files: map[string]string{"one": caller("workflow_call", called), "two": caller("schedule", "./.github/workflows/one.yml")}, want: WorkflowOrdinary},
		{name: "a caller with none", files: map[string]string{"one": caller("workflow_call", called)}, want: WorkflowOutsiderCode},
		{name: "callers in a circle", files: map[string]string{"one": caller("workflow_call", called), "two": caller("workflow_call", "./.github/workflows/one.yml"), "three": caller("workflow_call", "./.github/workflows/two.yml")}, want: WorkflowOutsiderCode},
		{name: "callers that call each other", files: map[string]string{"one": caller("workflow_call", called), "two": "on: workflow_call\npermissions: {}\njobs:\n  a:\n    uses: ./.github/workflows/one.yml\n  b:\n    uses: ./.github/workflows/two.yml\n"}, want: WorkflowOutsiderCode},
		{name: "a guard for a pull request", condition: sameRepoIf, files: map[string]string{"one": strings.Replace(caller("pull_request_target", called), "    uses", "    if: "+sameRepoIf+"\n    uses", 1)}, want: WorkflowOrdinary},
		{name: "a caller that runs outside code", files: map[string]string{"one": caller("schedule", called) + "  b:\n    runs-on: ubuntu-latest\n    steps: [{uses: actions/checkout@v7, with: {ref: '${{ github.head_ref }}'}}]\n"}, want: WorkflowOutsiderCode},
		{name: "a guard here alone", condition: sameRepoIf, files: map[string]string{"one": caller("pull_request_target", called)}, want: WorkflowOutsiderCode},
		{name: "a guard for a review", condition: sameRepoIf, files: map[string]string{"one": strings.Replace(caller("pull_request_review", called), "    uses", "    if: "+sameRepoIf+"\n    uses", 1)}, want: WorkflowOutsiderCode},
	} {
		condition := tt.condition
		if condition == "" {
			condition = "vars.x"
		}
		before := strings.Replace(base, "IF", condition, 1)
		for name, edit := range map[string][2]string{
			"a script": {"run: b", "run: e"}, "an input in a script": {"run: b\n", "run: eval \"$X\"\n"}, "a guard step": {"      - run: test -n \"$X\"\n", ""},
			"a script with no key": {"run: d", "run: e"}, "an input's default": {"default: a", "default: b"},
			"a job that gains an environment": {"  c:\n", "  c:\n    environment: one\n"}, "an action it uses": {},
		} {
			repo := repoFacts{Required: []string{"none"}, KeysOnMainOnly: true, Environments: []string{"one"}}
			if tt.files != nil {
				repo.Files = map[string][]byte{}
			}
			after := before
			if edit[0] != "" {
				if after = strings.Replace(before, edit[0], edit[1], 1); after == before {
					t.Fatalf("%s: no %q", name, edit[0])
				}
			}
			for file, content := range tt.files {
				repo.Files[".github/workflows/"+file+".yml"] = []byte(content)
				repo.CalledHere = append(repo.CalledHere, ".github/workflows/"+file+".yml")
			}
			if !tt.unknown {
				repo.CalledHere = append(repo.CalledHere, p)
			}
			at, old, edited, want := p, before, after, tt.want
			if edit[0] == "" {
				at, old, edited = ".github/actions/x/action.yml", action, strings.Replace(action, "run: a", "run: b", 1)
				if tt.files == nil || tt.name == "a caller that is not read" {
					want = WorkflowComposite
				}
			}
			if tt.files != nil {
				repo.Files[p] = []byte(after)
			}
			got := classifyWorkflowEdit(at, regular(old), regular(edited), repo)
			if name == "a job that gains an environment" && (want == WorkflowOutsiderCode || tt.condition != "") {
				if got == WorkflowOrdinary {
					t.Errorf("%s, %s: class = %q, want it to wait", tt.name, name, got)
				}
				continue
			}
			if got != want {
				t.Errorf("%s, %s: class = %q, want %q", tt.name, name, got, want)
			}
		}
	}
}

// TestATargetReadFromElsewhereIsTheInput changes the value an input reads instead of
// the input.
func TestATargetReadFromElsewhereIsTheInput(t *testing.T) {
	const base = `on: schedule
permissions: {}
env: {IMAGE: a, OTHER: a, ACCOUNT: a, DEEP: a}
jobs:
  p:
    runs-on: ubuntu-latest
    env: {FROM: a}
    outputs:
      tag: ${{ steps.s.outputs.tag }}
      account: ${{ steps.s.outputs.account }}
      repos: r
      e: staging
      free: a
    steps:
      - id: s
        run: echo "tag=$DEEP$FROM" >> "$GITHUB_OUTPUT"
      - run: free
  push:
    needs: p
    runs-on: ubuntu-latest
    permissions: {packages: write}
    strategy: {matrix: {m: [a]}}
    steps:
      - id: meta
        run: echo "x=$OTHER" >> "$GITHUB_OUTPUT"
      - run: other
      - uses: docker/build-push-action@v7
        with:
          tags: '${{ env.IMAGE }} ${{ needs.p.outputs.tag }} ${{ steps.meta.outputs.x }} ${{ matrix.m }}'
          context: .
  sign:
    needs: p
    runs-on: ubuntu-latest
    permissions: {id-token: write}
    steps:
      - run: sign
      - uses: google-github-actions/auth@v3
        with: {service_account: '${{ env.ACCOUNT }}${{ needs.p.outputs.account }}'}
  app:
    needs: p
    runs-on: ubuntu-latest
    steps:
      - uses: actions/create-github-app-token@v3
        with: {repositories: '${{ needs.p.outputs.repos }}'}
  env:
    needs: p
    runs-on: ubuntu-latest
    environment: ${{ needs.p.outputs.e }}
    steps: [{run: a}]
  call:
    needs: p
    uses: ./.github/workflows/deploy.yml
    with: {env: staging, other: '${{ needs.p.outputs.e }}'}
`
	const build = "      - uses: docker/build-push-action@v7\n"
	const plain = "      tag:"
	repo := repoFacts{Required: []string{"none"}, KeysOnMainOnly: true}
	checkAllowance(t, base, repo, []allowanceCase{
		{"the workflow's env", "IMAGE: a", "IMAGE: b", WorkflowPublisher},
		{"the job's own", "    strategy: {matrix", "    env: {IMAGE: b}\n    strategy: {matrix", WorkflowPublisher},
		{"the step's own", build, build + "        env: {image: b}\n", WorkflowPublisher},
		{"a script that sets it", "run: other", "run: echo IMAGE=b >> $GITHUB_ENV", WorkflowPublisher},
		{"a matrix", "m: [a]", "m: [b]", WorkflowPublisher},
		{"the step that makes it", "echo \"x=", "echo \"x=b", WorkflowPublisher},
		{"what that step reads", "OTHER: a", "OTHER: b", WorkflowPublisher},
		{"an output it needs", plain + " ${{ steps.s.outputs.tag }}", plain + " b", WorkflowPublisher},
		{"the script of that output", "echo \"tag=", "echo \"tag=b", WorkflowCloudSignIn},
		{"what that script reads", "DEEP: a", "DEEP: b", WorkflowCloudSignIn},
		{"what that script reads in its job", "FROM: a", "FROM: b", WorkflowCloudSignIn},
		{"an account", "ACCOUNT: a", "ACCOUNT: b", WorkflowCloudSignIn},
		{"an account it needs", "account: ${{ steps.s.outputs.account }}", "account: b", WorkflowCloudSignIn},
		{"an App's repositories", "repos: r", "repos: s", WorkflowPermissions},
		{"an environment", "e: staging", "e: production", WorkflowEnvironment},
		{"a caller's input", "with: {env: staging", "with: {env: production", WorkflowReusable},
		{"a caller's new input", "with: {env: staging", "with: {more: a, env: staging", WorkflowReusable},
		{"a script beside it", "run: other", "run: more", WorkflowOrdinary},
		{"a script of the job it needs", "run: free", "run: more", WorkflowOrdinary},
		{"an output nothing reads", "free: a", "free: b", WorkflowOrdinary},
		{"a script before a sign-in", "run: sign", "run: echo A=b >> $GITHUB_OUTPUT", WorkflowOrdinary},
	})
	// A job that publishes hands the workflow's variables to its scripts too.
	const deploy = "on: schedule\npermissions: {}\nenv: {PROJECT: a}\njobs:\n  a:\n    runs-on: ubuntu-latest\n    permissions: {packages: write}\n    steps:\n      - uses: docker/login-action@v4\n      - run: deploy --project=\"$PROJECT\"\n        env: {MORE: a}\n  b:\n    runs-on: ubuntu-latest\n    env: {NOTE: a}\n    steps: [{run: b}]\n"
	checkAllowance(t, deploy, repo, []allowanceCase{
		{"a script's project", "PROJECT: a", "PROJECT: b", WorkflowPublisher},
		{"a script's project over it", "MORE: a", "PROJECT: b, MORE: a", WorkflowPublisher},
		{"a job's project over it", "    permissions: {packages: write}\n", "    permissions: {packages: write}\n    env: {PROJECT: b}\n", WorkflowPublisher},
		{"a new step's project over it", "      - run: deploy", "      - run: x\n        env: {PROJECT: b}\n      - run: deploy", WorkflowPublisher},
		{"a script's own variable", "MORE: a", "MORE: b", WorkflowOrdinary},
		{"another job's", "NOTE: a", "NOTE: b", WorkflowOrdinary},
	})
}

// TestAnInputThatDecidesWhatACalledWorkflowDoes changes one of a call's inputs.
func TestAnInputThatDecidesWhatACalledWorkflowDoes(t *testing.T) {
	const (
		base = "on: schedule\npermissions: {}\nenv: {X: a}\njobs:\n  p:\n    runs-on: ubuntu-latest\n    outputs: {o: a}\n    steps: [{run: a}]\n  a:\n    needs: p\n    uses: ./.github/workflows/deploy.yml\n    with: {in: staging, other: '${{ needs.p.outputs.o }}'}\n"
		head = "on:\n  workflow_call:\n    inputs: {in: {type: string}, other: {type: string}}\npermissions: {}\nenv: {V: '${{ inputs.in }}'}\njobs:\n"
		job  = "  b:\n    runs-on: ubuntu-latest\n    steps:\n      - run: echo \"$V\"\n"
	)
	for name, tt := range map[string]struct {
		called string
		want   WorkflowClass
	}{
		"a script": {head + job, WorkflowOrdinary}, "an environment": {head + strings.Replace(job, "    steps", "    environment: '${{ inputs.in }}'\n    steps", 1), WorkflowReusable},
		"through a variable":         {head + job + "      - uses: docker/login-action@v4\n        with: {registry: '${{ env.V }}'}\n", WorkflowReusable},
		"an account":                 {head + job + "      - uses: google-github-actions/auth@v3\n        with: {service_account: \"${{ inputs['in'] }}\"}\n", WorkflowReusable},
		"an account by an index":     {head + job + "      - uses: google-github-actions/auth@v3\n        with: {service_account: '${{ inputs[vars.x] }}'}\n", WorkflowReusable},
		"a checkout":                 {head + job + "      - uses: actions/checkout@v7\n        with: {ref: '${{ INPUTS.IN }}'}\n", WorkflowReusable},
		"a dispatch's":               {head + job + "      - uses: actions/checkout@v7\n        with: {ref: '${{ github.event.inputs.in }}'}\n", WorkflowReusable},
		"the whole event":            {head + job + "      - uses: actions/checkout@v7\n        with: {ref: '${{ toJSON(github.event) }}'}\n", WorkflowReusable},
		"a fixed value":              {head + job + "      - uses: actions/checkout@v7\n        with: {ref: '${{ github.sha }}'}\n", WorkflowOrdinary},
		"a machine":                  {head + strings.Replace(job, "ubuntu-latest", "'${{ inputs.in }}'", 1), WorkflowReusable},
		"a container":                {head + strings.Replace(job, "    steps", "    container: '${{ inputs.in }}'\n    steps", 1), WorkflowReusable},
		"a service":                  {head + strings.Replace(job, "    steps", "    services: {a: {image: '${{ inputs.in }}'}}\n    steps", 1), WorkflowReusable},
		"a matrix":                   {head + strings.Replace(job, "    steps", "    strategy: {matrix: {a: ['${{ inputs.in }}']}}\n    steps", 1), WorkflowReusable},
		"a dispatch's in an if":      {head + job + "        if: github.event.inputs.in\n", WorkflowReusable},
		"every input in an if":       {head + job + "        if: contains(toJSON(inputs), 'x')\n", WorkflowReusable},
		"a job's if":                 {head + strings.Replace(job, "    steps", "    if: inputs.in == 'x'\n    steps", 1), WorkflowReusable},
		"a step's if":                {head + job + "        if: inputs.in\n", WorkflowReusable},
		"another call":               {head + job + "  c:\n    uses: ./.github/workflows/x.yml\n    with: {a: '${{ inputs.in }}'}\n", WorkflowReusable},
		"another call's environment": {head + "  c:\n    uses: ./.github/workflows/target.yml\n    with: {in: '${{ inputs.in }}'}\n", WorkflowReusable},
		"another call's script":      {head + "  c:\n    uses: ./.github/workflows/script.yml\n    with: {in: '${{ inputs.in }}'}\n", WorkflowOrdinary},
		"a call that never ends":     {head + "  c:\n    uses: ./.github/workflows/loop.yml\n    with: {in: '${{ inputs.in }}'}\n", WorkflowReusable},
		"one not read":               {"on: &a push", WorkflowReusable},
		"none":                       {"", WorkflowReusable},
	} {
		repo := repoFacts{Required: []string{"none"}, KeysOnMainOnly: true, Files: map[string][]byte{}}
		other := repoFacts{Required: repo.Required, KeysOnMainOnly: true, Files: map[string][]byte{}}
		if tt.called != "" {
			repo.Files[".github/workflows/deploy.yml"] = []byte(tt.called)
			for _, files := range []map[string][]byte{repo.Files, other.Files} {
				files[".github/workflows/script.yml"] = []byte(strings.ReplaceAll(head, "V:", "W:") + strings.Replace(job, "$V", "$W", 1))
				files[".github/workflows/target.yml"] = []byte(head + strings.Replace(job, "    steps", "    environment: '${{ inputs.in }}'\n    steps", 1))
				files[".github/workflows/loop.yml"] = []byte(head + "  c:\n    uses: ./.github/workflows/loop.yml\n    with: {in: '${{ inputs.in }}'}\n")
			}
			other.Files[".github/workflows/deploy.yml"] = []byte(strings.NewReplacer("inputs.in", "inputs.other", "INPUTS.IN", "inputs.other", "['in']", "['other']").Replace(tt.called))
		}
		checkAllowance(t, base, repo, []allowanceCase{
			{name, "in: staging", "in: production", tt.want}, {name + ", taken off", "in: staging, ", "", tt.want},
		})
		if tt.called != "" {
			checkAllowance(t, base, other, []allowanceCase{{name + ", made elsewhere", "{o: a}", "{o: b}", tt.want}})
		}
	}
}

// TestARequiredJobTestsTheSameCode: another checkout would test something else.
func TestARequiredJobTestsTheSameCode(t *testing.T) {
	const (
		checkout = "actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1"
		base     = "on: pull_request\npermissions: {}\njobs:\n  go:\n    runs-on: ubuntu-latest\n    steps:\n      - id: s\n        run: a\n      - uses: " + checkout + "\n        with: {ref: '${{ steps.s.outputs.ref }}', fetch-depth: 1}\n      - run: b\n"
	)
	repo := repoFacts{Required: []string{"go"}, KeysOnMainOnly: true, Actions: []string{checkout}}
	cases := []allowanceCase{
		{"a ref", "'${{ steps.s.outputs.ref }}'", "main", WorkflowRequiredCheck},
		{"no ref", "ref: '${{ steps.s.outputs.ref }}', ", "", WorkflowRequiredCheck},
		{"what its ref reads", "run: a", "run: c", WorkflowRequiredCheck},
		{"a path", "fetch-depth: 1", "path: x, fetch-depth: 1", WorkflowRequiredCheck},
		{"a repository", "fetch-depth: 1", "repository: o/r, fetch-depth: 1", WorkflowRequiredCheck},
		{"its depth", "fetch-depth: 1", "fetch-depth: 0", WorkflowOrdinary},
		{"a second with nothing set", "      - run: b\n", "      - uses: " + checkout + "\n      - run: b\n", WorkflowOrdinary},
	}
	for _, key := range []string{"ref", "repository", "path", "PATH"} {
		cases = append(cases,
			allowanceCase{"another " + key, "      - run: b\n", "      - uses: " + checkout + "\n        with: {fetch-depth: 1, " + key + ": ''}\n      - run: b\n", WorkflowRequiredCheck},
			allowanceCase{"a second with a " + key, "      - run: b\n", "      - uses: " + checkout + "\n        with: {" + key + ": x}\n      - run: b\n", WorkflowRequiredCheck})
	}
	checkAllowance(t, base, repo, cases)
}

// TestAWorkflowAnotherWaitsForKeepsItsName: a workflow_run names what it follows.
func TestAWorkflowAnotherWaitsForKeepsItsName(t *testing.T) {
	const base = "name: ONE\non: schedule\npermissions: {}\njobs:\n  a:\n    runs-on: ubuntu-latest\n    steps: [{run: a}]\n"
	file := func(on string) map[string][]byte {
		return map[string][]byte{".github/workflows/after.yml": []byte("on: " + on + "\npermissions: {}\njobs:\n  a:\n    runs-on: ubuntu-latest\n    steps: [{run: a}]\n")}
	}
	for _, tt := range []struct {
		name  string
		files map[string][]byte
		want  WorkflowClass
	}{
		{"no other", file("schedule"), WorkflowOrdinary}, {"another's", file("{workflow_run: {workflows: [three]}}"), WorkflowOrdinary},
		{"the old name", file("{workflow_run: {workflows: [ONE]}}"), WorkflowTrigger}, {"the new name", file("{workflow_run: {workflows: [x, two]}}"), WorkflowTrigger},
		{"any name", file("{workflow_run: {workflows: ['*']}}"), WorkflowTrigger}, {"one not read", file("&a push"), WorkflowTrigger}, {"none known", nil, WorkflowTrigger},
	} {
		checkAllowance(t, base, repoFacts{Required: []string{"none"}, Files: tt.files}, []allowanceCase{{tt.name, "ONE", "two", tt.want}})
	}
	// With no name GitHub shows the file's path, which is no other's.
	checkAllowance(t, base, repoFacts{Required: []string{"none"}, Files: file("{workflow_run: {workflows: [three]}}")}, []allowanceCase{{"an unnamed one", "name: ONE\n", "", WorkflowOrdinary}})
	checkAllowance(t, base, repoFacts{Required: []string{"none"}, Files: file("{workflow_run: {workflows: ['" + classPath + "']}}")}, []allowanceCase{{"a name for a path", "ONE", "two", WorkflowOrdinary}})
	checkAllowance(t, base, repoFacts{Required: []string{"none"}, Files: file("{workflow_run: {workflows: ['" + classPath + "']}}")}, []allowanceCase{
		{"a name taken off", "name: ONE\n", "", WorkflowTrigger}, {"a run's name", "name: ONE\n", "name: ONE\nrun-name: x\n", WorkflowOrdinary},
	})
}

// TestAnExpressionThatDoesNotParse breaks the whole file for GitHub.
func TestAnExpressionThatDoesNotParse(t *testing.T) {
	const base = "on: schedule\npermissions: {}\njobs:\n  a:\n    if: vars.x\n    runs-on: ubuntu-latest\n    steps: [{run: a, env: {A: b}}]\n"
	at := func(from, e string) WorkflowClass {
		return classifyWorkflowEdit(classPath, regular(base), regular(strings.Replace(base, from, e, 1)), repoFacts{Required: []string{"none"}})
	}
	for _, e := range []string{
		"a &&& b", "vars.x &&", "vars.x vars.y", "(vars.x", "vars.x)", "vars.x || || vars.y", "vars.", "vars..x", "vars[", "vars['x'", "'x", "vars.x = 1", "vars.x & 1", "nope.x", "nope()", "contains(vars.x,)",
		"contains(,vars.x)", "contains(vars.x,", "contains(vars.x", "\"x\"", "vars.x == ", "!", "vars.x ? 1", "()", "-", "vars.x + 1", "true.x.", "contains",
	} {
		if got := at("if: vars.x", "if: >-\n      "+e); got != WorkflowUnclassified {
			t.Errorf("if: %s: class = %q, want %q", e, got, WorkflowUnclassified)
		}
		if got := at("A: b", "A: >-\n      ${{ "+strings.ReplaceAll(e, "}}", "")+" }}"); got != WorkflowUnclassified {
			t.Errorf("env: %s: class = %q, want %q", e, got, WorkflowUnclassified)
		}
	}
	for _, e := range []string{"${{ }}", "${{ vars.x", "${{ " + strings.Repeat("(", 20000) + "1" + strings.Repeat(")", 20000) + " }}"} {
		if got := at("A: b", "A: >-\n      "+e); got != WorkflowUnclassified {
			t.Errorf("%.20s: class = %q, want %q", e, got, WorkflowUnclassified)
		}
	}
	for _, e := range []string{
		"!vars.x && (vars.y || vars['z'].a) && vars.n >= -1.5", "contains(fromJSON('[\"a\"]'), vars.x) == true", "format('it''s {0}', vars.x) != ''", "vars.a-b < 0x1F", "startsWith( vars.x , 'a' )",
		"fromJSON(vars.x).a[0]", "endsWith(join(vars.*, ','), 'a')", "strategy.job-index == NaN || Infinity", "vars.x\n      && vars.y", "1", "null", "toJSON(vars.x)", "hashFiles('a', 'b')", "!!vars.x",
	} {
		if err := checkExpression(e); err != nil {
			t.Errorf("%s: %v", e, err)
		}
	}
	const action = "runs:\n  using: composite\n  steps:\n    - run: a\n      shell: bash\n"
	broken := strings.Replace(action, "run: a", "if: a &&& b\n      run: a", 1)
	if got := classifyWorkflowEdit(".github/actions/x/action.yml", regular(action), regular(broken), repoFacts{}); got != WorkflowUnclassified {
		t.Errorf("an action: class = %q, want %q", got, WorkflowUnclassified)
	}
}

// TestAScriptBesideAnOutsidersTextWaits where the job has power: its scripts ask
// GitHub for text anyone can write.
func TestAScriptBesideAnOutsidersTextWaits(t *testing.T) {
	const base = "on: schedule\npermissions: {}\njobs:\n  a:\n    runs-on: ubuntu-latest\n    environment: one\n    steps:\n      - run: |\n          READ\n      - run: b\n"
	repo := repoFacts{Required: []string{"none"}, KeysOnMainOnly: true}
	for read, want := range map[string]WorkflowClass{
		"gh pr view 1 --json comments": WorkflowOutsiderCode, "gh pr view 1 --json state,reviews --jq .x": WorkflowOutsiderCode, "gh pr view 1": WorkflowOutsiderCode,
		"gh issue view 1": WorkflowOutsiderCode, "gh issue list": WorkflowOutsiderCode, "gh api repos/o/r/issues/1/comments": WorkflowOutsiderCode, "curl https://api/pulls/1/reviews": WorkflowOutsiderCode,
		"gh pr view 1 \\\n            --json title": WorkflowOutsiderCode, "gh api graphql -f query='{comments(first: 1)}'": WorkflowOutsiderCode, "gh pr list --json body": WorkflowOutsiderCode,
		"gh pr view 1 --json state": WorkflowOrdinary, "gh pr view 1 \\\n            --json labels": WorkflowOrdinary, "gh pr comment 1": WorkflowOrdinary, "echo comments": WorkflowOrdinary,
	} {
		file := strings.Replace(base, "READ", read, 1)
		checkAllowance(t, file, repo, []allowanceCase{{read + ": beside it", "run: b", "run: c", want}})
		checkAllowance(t, base, repo, []allowanceCase{{read + ": added", "READ", read, want}})
		checkAllowance(t, strings.Replace(file, "    environment: one\n", "", 1), repo, []allowanceCase{{read + ": with no power", "run: b", "run: c", WorkflowOrdinary}})
	}
}

// TestAnActionByItsTagGetsNoOutput: a step's output may hold what the job reads.
func TestAnActionByItsTagGetsNoOutput(t *testing.T) {
	const (
		known = "a/b@3c5077e51419868618aeaa5fe8019c62421857d6"
		base  = "on: schedule\npermissions: {}\njobs:\n  a:\n    runs-on: ubuntu-latest\n    steps:\n      - id: s\n        run: a\n        env: {K: '${{ secrets.K }}'}\n      - uses: a/tag@v1\n        with: {c: d}\n      - uses: " + known + "\n        with: {e: f}\n"
	)
	repo := repoFacts{Required: []string{"none"}, KeysOnMainOnly: true}
	var cases []allowanceCase
	for _, ref := range []string{"steps.s.outputs.x", "env.x", "needs.s.outputs.x"} {
		cases = append(cases, allowanceCase{ref, "c: d", "c: '${{ " + ref + " }}'", WorkflowAction}, allowanceCase{ref + " as a variable", "with: {c: d}", "with: {c: d}\n        env: {A: '${{ " + ref + " }}'}", WorkflowAction})
	}
	checkAllowance(t, base, repo, append(cases,
		allowanceCase{"text", "c: d", "c: e", WorkflowOrdinary}, allowanceCase{"to a commit", "e: f", "e: '${{ steps.s.outputs.x }}'", WorkflowOrdinary}))
	checkAllowance(t, strings.Replace(base, "        env: {K: '${{ secrets.K }}'}\n", "", 1), repo, []allowanceCase{{"with no secret", "c: d", "c: '${{ steps.s.outputs.x }}'", WorkflowOrdinary}})
}

// TestAnActionThatMakesATargetIsTheInput edits a local action whose output another
// step or job signs in, publishes or picks its environment by.
func TestAnActionThatMakesATargetIsTheInput(t *testing.T) {
	const (
		action = "outputs:\n  o:\n    value: ${{ steps.s.outputs.o }}\nruns:\n  using: composite\n  steps:\n    - id: s\n      run: echo o=a >> $GITHUB_OUTPUT\n      shell: bash\n"
		base   = "on: schedule\npermissions: {}\njobs:\n  p:\n    runs-on: ubuntu-latest\n    outputs: {o: '${{ steps.x.outputs.o }}'}\n    steps: [{id: x, uses: ./.github/actions/x}]\n  a:\n    needs: p\n    runs-on: ubuntu-latest\n    permissions: {id-token: write}\n"
		auth   = "      - uses: google-github-actions/auth@v3\n        with: {service_account: '"
		same   = "    steps:\n      - {id: x, uses: ./.github/actions/x}\n"
	)
	for name, tt := range map[string]struct {
		job  string
		want WorkflowClass
	}{
		"another job's sign-in": {"    steps:\n" + auth + "${{ needs.p.outputs.o }}'}\n", WorkflowCloudSignIn},
		"its own job's sign-in": {same + auth + "${{ steps.x.outputs.o }}'}\n", WorkflowCloudSignIn},
		"an environment":        {"    environment: ${{ needs.p.outputs.o }}\n    steps: [{run: a}]\n", WorkflowEnvironment},
		"a script":              {"    steps: [{run: a, env: {O: '${{ needs.p.outputs.o }}'}}]\n", WorkflowOrdinary},
		"a fixed account":       {same + auth + "a'}\n", WorkflowOrdinary},
	} {
		repo := repoFacts{Required: []string{"none"}, KeysOnMainOnly: true, Files: map[string][]byte{classPath: []byte(base + tt.job)}}
		if got := classifyWorkflowEdit(".github/actions/x/action.yml", regular(action), regular(strings.Replace(action, "o=a", "o=b", 1)), repo); got != tt.want {
			t.Errorf("%s: class = %q, want %q", name, got, tt.want)
		}
	}
}

// TestAnActionsInputsBesideATarget changes the default of an action's input in a job
// that signs in or publishes.
func TestAnActionsInputsBesideATarget(t *testing.T) {
	const action = "inputs:\n  i:\n    default: a\nruns:\n  using: composite\n  steps:\n    - run: a\n      shell: bash\n"
	for uses, want := range map[string]WorkflowClass{
		"google-github-actions/auth@v3": WorkflowCloudSignIn, "docker/build-push-action@v7": WorkflowPublisher, "actions/cache@v5": WorkflowOrdinary,
	} {
		repo := repoFacts{Required: []string{"none"}, KeysOnMainOnly: true, Files: map[string][]byte{
			classPath: []byte("on: schedule\npermissions: {}\njobs:\n  a:\n    runs-on: ubuntu-latest\n    steps: [{uses: ./.github/actions/x}, {uses: " + uses + "}]\n"),
		}}
		if got := classifyWorkflowEdit(".github/actions/x/action.yml", regular(action), regular(strings.Replace(action, "default: a", "default: b", 1)), repo); got != want {
			t.Errorf("%s: class = %q, want %q", uses, got, want)
		}
	}
}

// TestAWholeContextIsEverythingInIt reads a target from all of a kind at once.
func TestAWholeContextIsEverythingInIt(t *testing.T) {
	const base = "on: {workflow_dispatch: {inputs: {i: {default: a}}}}\npermissions: {}\nenv: {V: a}\njobs:\n" +
		"  p:\n    uses: ./.github/workflows/p.yml\n    with: {w: a}\n" +
		"  a:\n    needs: p\n    runs-on: ubuntu-latest\n    permissions: {id-token: write}\n    steps:\n      - id: s\n        uses: actions/cache@v5\n        with: {key: a}\n      - uses: google-github-actions/auth@v3\n        with: {service_account: 'READ'}\n"
	repo := repoFacts{Required: []string{"none"}, KeysOnMainOnly: true, Files: map[string][]byte{
		".github/workflows/p.yml": []byte("on: {workflow_call: {inputs: {w: {type: string}}}}\npermissions: {}\njobs:\n  a:\n    runs-on: ubuntu-latest\n    steps: [{run: a}]\n"),
	}}
	for _, tt := range []struct{ from, to, one, all string }{
		{"V: a", "V: b", "env.V", "toJSON(env)"}, {"key: a", "key: b", "steps.s.outputs.x", "toJSON(steps)"},
		{"w: a", "w: b", "needs.p.outputs.x", "toJSON(needs)"}, {"default: a", "default: b", "inputs.i", "toJSON(inputs)"},
		{"default: a", "default: b", "github.event.inputs.i", "toJSON(github)"},
	} {
		for read, want := range map[string]WorkflowClass{tt.one: WorkflowCloudSignIn, tt.all: WorkflowCloudSignIn, "vars.x": WorkflowOrdinary} {
			checkAllowance(t, strings.Replace(base, "READ", "${{ "+read+" }}", 1), repo, []allowanceCase{{tt.from + " by " + read, tt.from, tt.to, want}})
		}
	}
	// The one called may be another.
	checkAllowance(t, strings.Replace(strings.Replace(base, "    with: {w: a}\n", "", 1), "READ", "${{ needs.p.outputs.x }}", 1), repo, []allowanceCase{
		{"the workflow called", "workflows/p.yml", "workflows/q.yml", WorkflowCloudSignIn},
	})
}

// TestAnInputOfAnActionThatHoldsATarget changes what a step gives a local action, or
// what that is made from.
func TestAnInputOfAnActionThatHoldsATarget(t *testing.T) {
	const (
		base = "on: schedule\npermissions: {}\nenv: {V: a}\njobs:\n  a:\n    runs-on: ubuntu-latest\n    permissions: {id-token: write}\n    steps:\n      - uses: ./.github/actions/x\n        with: {i: one, j: '${{ env.V }}'}\n"
		head = "inputs: {i: {default: a}, j: {default: a}}\nruns:\n  using: composite\n  steps:\n"
	)
	for name, tt := range map[string]struct {
		steps string
		want  WorkflowClass
	}{
		"a script":       {"    - run: a\n      shell: bash\n", WorkflowOrdinary},
		"a sign-in":      {"    - uses: google-github-actions/auth@v3\n      with: {service_account: '${{ inputs.i }}${{ inputs.j }}'}\n", WorkflowComposite},
		"a publisher":    {"    - uses: docker/build-push-action@v7\n      with: {tags: '${{ inputs.i }}${{ inputs.j }}'}\n", WorkflowComposite},
		"a checkout":     {"    - uses: actions/checkout@v7\n      with: {ref: '${{ inputs.i }}${{ inputs.j }}'}\n", WorkflowComposite},
		"another action": {"    - uses: ./.github/actions/y\n      with: {i: '${{ inputs.i }}${{ inputs.j }}'}\n", WorkflowComposite},
		"one not read":   {"    - &a x\n", WorkflowComposite},
	} {
		repo := repoFacts{Required: []string{"none"}, KeysOnMainOnly: true, Files: map[string][]byte{".github/actions/x/action.yml": []byte(head + tt.steps)}}
		checkAllowance(t, base, repo, []allowanceCase{{name, "i: one", "i: two", tt.want}, {name + ", through a variable", "V: a", "V: b", tt.want}})
	}
	checkAllowance(t, base, repoFacts{Required: []string{"none"}, KeysOnMainOnly: true}, []allowanceCase{
		{"none known", "i: one", "i: two", WorkflowComposite}, {"another step", "      - uses: ./", "      - uses: ./.github/actions/x\n      - uses: ./", WorkflowComposite},
	})
}
