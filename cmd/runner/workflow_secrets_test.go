package main

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// keyEnvironment is the job block that names the environment holding the keys. Only main may use
// that environment, and deployment: false keeps a job from writing a deployment record.
const keyEnvironment = "\n    environment:\n      name: wingman\n      deployment: false\n"

var (
	workflowComment = regexp.MustCompile(`(?m)^\s*#.*\n`)
	workflowJobKey  = regexp.MustCompile(`^  ([A-Za-z_][\w-]*):\s*$`)
	workflowCall    = regexp.MustCompile(`(?m)^    ["']?uses["']?:\s*["']?([^"'\s#]+)`)
	ownAction       = regexp.MustCompile(`^[.$]/\.github/actions/(.+)$`)
	stepUses        = regexp.MustCompile(`(?m)^\s*["']?uses["']?:\s*["']?([^"'\s#]+)`)
	stepList        = regexp.MustCompile(`(?m)^\s*steps:\s*\n(\s*)- `)
	tokenPermission = regexp.MustCompile(`(?m)^\s*["']?permission-([\w-]+)["']?:\s*["']?(\w*)`)
	blockScalar     = regexp.MustCompile(`(?:^|[:-]\s+)[|>][-+\d]*\s*$`)
	quotedText      = regexp.MustCompile(`"[^"]*"|'[^']*'`)
	yamlAlias       = regexp.MustCompile(`^\s*(?:-\s+)*(?:[\w"<-]+\s*:\s+)?(?:\*[^\s*./]|[\[{](?:.*[\[{,:])?\s*\*[^\s*./])`)
	expression      = regexp.MustCompile(`(?s)\$\{\{.*?\}\}`)
	secretsContext  = regexp.MustCompile(`(?i)\bsecrets\b(?:\s*\.\s*(\w+))?`)
)

// cacheOff is each action a job holding a key may use, with the input that keeps it off the shared
// Actions cache, empty where the action has none. A run dispatched on main can hold agent code
// that writes main's cache, so a job holding a key restores nothing from it.
var cacheOff = map[string]string{
	"actions/checkout":                "",
	"actions/create-github-app-token": "",
	"actions/download-artifact":       "",
	"actions/setup-go":                "cache: false",
	"actions/upload-artifact":         "",
	"google-github-actions/auth":      "",
	"oven-sh/setup-bun":               "no-cache: true",
}

// appPermissions is what a step may ask the App for. Workflows is not among them: with it, a branch
// could carry a workflow that reports the required checks itself and merge. workflowsToken is the
// one step that may ask for it, for a branch whose workflow edits the runner has just allowed.
var appPermissions = []string{"contents", "metadata", "pull-requests"}

const workflowsToken = "id: workflows-token\n        name: Mint the token that pushes a workflow edit\n" +
	"        if: steps.workflows.outputs.needed == 'true'\n"

// workflowsScope is exactly what that step asks for.
var workflowsScope = []string{"repositories: ${{ github.event.repository.name }}", "permission-contents: write", "permission-workflows: write"}

// aliasLines lists the lines that use a YAML alias, whose content this check would not see. A
// block scalar's text, such as a shell script's *) case, is not YAML and is skipped.
func aliasLines(yml string) []string {
	var found []string
	block := -1
	for _, line := range strings.Split(yml, "\n") {
		indent := len(line) - len(strings.TrimLeft(line, " "))
		if block >= 0 && (strings.TrimSpace(line) == "" || indent > block) {
			continue
		}
		block = -1
		if blockScalar.MatchString(line) {
			block = indent
		}
		if yamlAlias.MatchString(quotedText.ReplaceAllString(line, `""`)) {
			found = append(found, strings.TrimSpace(line))
		}
	}
	return found
}

// stepInputs is the text of a step's with: block, empty where it has none, so a name set under env:
// or elsewhere never reads as an input. indent is that of the step's own keys.
func stepInputs(step, indent string) string {
	_, rest, ok := strings.Cut("\n"+indent+step+"\n", "\n"+indent+"with:\n")
	if !ok {
		return ""
	}
	lines := strings.Split(rest, "\n")
	for i, line := range lines {
		if line != "" && !strings.HasPrefix(line, indent+" ") {
			return strings.Join(lines[:i], "\n")
		}
	}
	return rest
}

// stepProblems checks the steps of a job that holds a key, or of a local action one uses, against
// cacheOff and appPermissions. An action not listed there is a problem until it is.
func stepProblems(at, text string, actions map[string]string) []string {
	m := stepList.FindStringSubmatch(text)
	if m == nil {
		return []string{"has no steps this check can read"}
	}
	var problems []string
	add := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
	_, list, _ := strings.Cut(text, "steps:")
	for _, step := range strings.Split(list, "\n"+m[1]+"- ")[1:] {
		if strings.HasPrefix(step, "{") {
			add("has a step this check cannot read: %s", strings.TrimSpace(step))
			continue
		}
		uses := stepUses.FindStringSubmatch(step)
		if uses == nil {
			continue
		}
		if own := ownAction.FindStringSubmatch(uses[1]); own != nil {
			for _, p := range stepProblems(own[1], workflowComment.ReplaceAllString(actions[own[1]], ""), actions) {
				add("uses %s, which %s", own[1], p)
			}
			continue
		}
		name, _, _ := strings.Cut(uses[1], "@")
		inputs := stepInputs(step, m[1]+"  ")
		off, known := cacheOff[name]
		if !known {
			add("uses %s, which may restore a shared cache", name)
		} else if off != "" && !regexp.MustCompile(`(?m)^\s+`+off+`\s*$`).MatchString(inputs) {
			add("uses %s without %s", name, off)
		}
		if name != "actions/create-github-app-token" {
			continue
		}
		asked := tokenPermission.FindAllStringSubmatch(inputs, -1)
		if at == "run.yml/pr" && strings.HasPrefix(step, workflowsToken) {
			for _, want := range workflowsScope {
				if !strings.Contains(inputs, "          "+want+"\n") {
					add("mints the workflows token without %s", want)
				}
			}
			if len(asked) != 2 {
				add("asks for %d permissions on the workflows token, want 2", len(asked))
			}
			continue
		}
		if len(asked) == 0 {
			add("mints an App token holding everything the App does")
		}
		for _, p := range asked {
			if !slices.Contains(appPermissions, p[1]) {
				add("asks the App for %s", p[1])
			}
			if p[2] != "read" && p[2] != "write" {
				add("asks the App for %s without saying read or write", p[1])
			}
		}
	}
	return problems
}

// secretsRead lists the secrets a piece of a workflow reads, GITHUB_TOKEN apart. A read that names
// no secret, such as toJSON(secrets) or secrets['X'], is listed as "every secret".
func secretsRead(yml string) []string {
	read := map[string]bool{}
	for _, e := range expression.FindAllString(yml, -1) {
		for _, m := range secretsContext.FindAllStringSubmatch(e, -1) {
			switch name := strings.ToUpper(m[1]); name {
			case "GITHUB_TOKEN":
			case "":
				read["every secret"] = true
			default:
				read[name] = true
			}
		}
	}
	return slices.Sorted(maps.Keys(read))
}

// workflowSecretProblems checks how a set of workflow files, by name, reaches the keys, given the
// local actions they use, by directory. It returns
// what is wrong and the jobs that read a key, as file/job. A job with steps must name the
// environment. A job that calls a workflow cannot, so it must pass by name every secret the
// called workflow reads: GitHub gives the called job an empty value for one it does not pass.
func workflowSecretProblems(files, actions map[string]string) (problems, keyJobs []string) {
	add := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
	for _, file := range slices.Sorted(maps.Keys(files)) {
		head, body, ok := strings.Cut(workflowComment.ReplaceAllString(files[file], ""), "\njobs:\n")
		if !ok {
			add("%s: no jobs block this check can read", file)
			continue
		}
		for _, line := range aliasLines(head + "\njobs:\n" + body) {
			add("%s: uses a YAML alias this check cannot follow: %s", file, line)
		}
		if read := secretsRead(head); len(read) > 0 {
			add("%s: reads %v outside any job", file, read)
		}
		jobs, name := map[string]string{}, ""
		for _, line := range strings.Split(body, "\n") {
			if m := workflowJobKey.FindStringSubmatch(line); m != nil {
				name = m[1]
				jobs[name] = "\n"
				continue
			}
			if line != "" && !strings.HasPrefix(line, "   ") {
				add("%s: cannot read the line %q as part of a job", file, line)
			}
			jobs[name] += line + "\n"
		}
		for _, job := range slices.Sorted(maps.Keys(jobs)) {
			text, at := jobs[job], file+"/"+job
			read := secretsRead(text)
			call := workflowCall.FindStringSubmatch(text)
			if call == nil {
				if len(read) == 0 {
					continue
				}
				keyJobs = append(keyJobs, at)
				if !strings.Contains(text, keyEnvironment) {
					add("%s: reads %v without naming the wingman environment", at, read)
				}
				for _, p := range stepProblems(at, text, actions) {
					add("%s: %s", at, p)
				}
				continue
			}
			if strings.Contains(text, "\n    secrets: inherit") {
				add("%s: passes every secret with inherit", at)
			}
			called, local := strings.CutPrefix(call[1], "./.github/workflows/")
			if !local {
				if len(read) > 0 {
					add("%s: passes %v to a workflow outside this repository", at, read)
				}
				continue
			}
			for _, secret := range secretsRead(workflowComment.ReplaceAllString(files[called], "")) {
				if !strings.Contains(text, "\n      "+secret+": ${{ secrets."+secret+" }}\n") {
					add("%s: does not pass %s, which %s reads", at, secret, called)
				}
			}
		}
	}
	return problems, keyJobs
}

func TestEveryJobReadingAKeyNamesTheMainOnlyEnvironment(t *testing.T) {
	dir := filepath.Join("..", "..", ".github", "workflows")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	for _, e := range entries {
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		files[e.Name()] = string(b)
	}
	actions := map[string]string{}
	paths, err := filepath.Glob(filepath.Join("..", "..", ".github", "actions", "*", "action.y*ml"))
	if err != nil || len(paths) == 0 {
		t.Fatalf("no local actions found: %v", err)
	}
	for _, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		actions[filepath.Base(filepath.Dir(p))] = string(b)
	}
	problems, keyJobs := workflowSecretProblems(files, actions)
	for _, p := range problems {
		t.Error(p)
	}
	for name, text := range map[string]map[string]string{"workflows": files, "actions": actions} {
		asks := 0
		for _, yml := range text {
			asks += strings.Count(workflowComment.ReplaceAllString(yml, ""), "permission-workflows")
		}
		if want := map[string]int{"workflows": 1}[name]; asks != want {
			t.Errorf("%d steps in the %s ask for the Workflows permission, want %d", asks, name, want)
		}
	}
	// Every job that may hold a key. A new one is added here on purpose, not by accident.
	want := []string{
		"automerge-withdraw.yml/withdraw",
		"caller-probe-nested.yml/environment",
		"fix-round.yml/push",
		"fix-round.yml/round",
		"model.yml/build",
		"plan-smoke.yml/smoke",
		"plans-refresh.yml/refresh",
		"pr-review.yml/post",
		"pr-review.yml/review",
		"rebase-repair.yml/repair",
		"review-smoke.yml/smoke",
		"run.yml/note-fix-rounds",
		"run.yml/pr",
		"run.yml/repair-push",
	}
	if !slices.Equal(keyJobs, want) {
		t.Errorf("the jobs reading a key are\n%s\nwant\n%s", strings.Join(keyJobs, "\n"), strings.Join(want, "\n"))
	}
}

func TestWorkflowSecretProblemsNamesEachUnsafeRead(t *testing.T) {
	const (
		step   = "    steps:\n      - run: x\n        env:\n          K: ${{ secrets.K }}\n"
		callee = "on:\n  workflow_call:\n    secrets:\n      K:\n        required: true\n\njobs:\n  b:\n    runs-on: x" + keyEnvironment + step
		caller = "on: push\n\njobs:\n  a:\n    uses: ./.github/workflows/callee.yml\n"
	)
	job := func(body string) map[string]string {
		return map[string]string{"w.yml": "on: push\n\njobs:\n  a:\n    runs-on: x" + body}
	}
	withStep := func(body string) map[string]string { return job(keyEnvironment + step + body) }
	actions := map[string]string{
		"clean":  "runs:\n  steps:\n    - uses: actions/setup-go@v7\n      with:\n        cache: false\n",
		"cached": "runs:\n  steps:\n    - run: x\n    - uses: actions/setup-go@v7\n",
	}
	for name, tt := range map[string]struct {
		files map[string]string
		want  string // empty when the files are safe
	}{
		"names the environment":        {job(keyEnvironment + step), ""},
		"names none":                   {job("\n" + step), "w.yml/a: reads [K] without naming the wingman environment"},
		"names another":                {job(strings.Replace(keyEnvironment, "wingman", "copilot", 1) + step), "w.yml/a: reads [K] without naming"},
		"records a deployment":         {job("\n    environment: wingman\n" + step), "w.yml/a: reads [K] without naming"},
		"names it in a comment":        {job("\n    # environment:\n    #   name: wingman\n" + step), "w.yml/a: reads [K] without naming"},
		"another job names it":         {job(keyEnvironment + step + "  c:\n    runs-on: x\n" + step), "w.yml/c: reads [K] without naming"},
		"reads by index":               {job("\n    env:\n      K: ${{ secrets['K'] }}\n"), "w.yml/a: reads [every secret] without naming"},
		"reads all of them":            {job("\n    env:\n      K: ${{ toJSON(secrets) }}\n"), "w.yml/a: reads [every secret] without naming"},
		"reads in another case":        {job("\n    env:\n      K: ${{ Secrets.k }}\n"), "w.yml/a: reads [K] without naming"},
		"reads the job's own token":    {job("\n    env:\n      K: ${{ secrets.GITHUB_TOKEN }}\n"), ""},
		"reads above the jobs":         {map[string]string{"w.yml": "env:\n  K: ${{ secrets.K }}\n\njobs:\n  a:\n    runs-on: x\n"}, "w.yml: reads [K] outside any job"},
		"a job key it cannot read":     {map[string]string{"w.yml": "on: push\n\njobs:\n  \"a\":\n    runs-on: x\n"}, "w.yml: cannot read the line"},
		"no jobs block":                {map[string]string{"w.yml": "on: push\n"}, "w.yml: no jobs block"},
		"a caller passes the key":      {map[string]string{"callee.yml": callee, "w.yml": caller + "    secrets:\n      K: ${{ secrets.K }}\n"}, ""},
		"a caller passes nothing":      {map[string]string{"callee.yml": callee, "w.yml": caller}, "w.yml/a: does not pass K, which callee.yml reads"},
		"a caller passes all it holds": {map[string]string{"callee.yml": callee, "w.yml": caller + "    secrets: inherit\n"}, "w.yml/a: passes every secret with inherit"},
		"a caller passes it elsewhere": {map[string]string{"w.yml": "on: push\n\njobs:\n  a:\n    uses: o/r/.github/workflows/x.yml@v1\n    secrets:\n      K: ${{ secrets.K }}\n"}, "w.yml/a: passes [K] to a workflow outside"},
		"a quoted call passes the key": {map[string]string{"callee.yml": callee, "w.yml": strings.Replace(caller, "./.github/workflows/callee.yml", `"./.github/workflows/callee.yml"`, 1) + "    secrets:\n      K: ${{ secrets.K }}\n"}, ""},
		"a quoted call passes nothing": {map[string]string{"callee.yml": callee, "w.yml": strings.Replace(caller, "uses: ./.github/workflows/callee.yml", `"uses": './.github/workflows/callee.yml'`, 1)}, "w.yml/a: does not pass K, which callee.yml reads"},
		"an alias for a value":         {job("\n    env: *shared\n"), "w.yml: uses a YAML alias this check cannot follow: env: *shared"},
		"an alias for a step":          {job("\n    steps:\n      - *step\n"), "w.yml: uses a YAML alias"},
		"an alias in a merge key":      {job("\n    env:\n      <<: *shared\n"), "w.yml: uses a YAML alias"},
		"an alias in a flow list":      {job("\n    needs: [b, *shared]\n"), "w.yml: uses a YAML alias"},
		"globs, cron and shell stars":  {map[string]string{"w.yml": "on:\n  push:\n    paths: ['**/*.go', '{a,*b}/x', \"*.md\"]\n    branches:\n      - '*'\n  schedule:\n    - cron: 0 */5 * * *\n\njobs:\n  a:\n    runs-on: x\n    steps:\n      - run: rm -f *.tmp\n      - run: |\n          case $x in\n            *foo) ;;\n          esac\n"}, ""},
		"bun without its cache":        {withStep("      - uses: oven-sh/setup-bun@v2\n        with:\n          no-cache: true\n"), ""},
		"bun with its cache":           {withStep("      - uses: oven-sh/setup-bun@v2\n        with:\n          bun-version: 1\n"), "w.yml/a: uses oven-sh/setup-bun without no-cache: true"},
		"go with its cache":            {withStep("      - name: go\n        uses: \"actions/setup-go@v7\"\n"), "w.yml/a: uses actions/setup-go without cache: false"},
		"the next step's cache input":  {withStep("      - uses: actions/setup-go@v7\n      - run: x\n        env:\n          cache: false\n"), "w.yml/a: uses actions/setup-go without cache: false"},
		"an action not listed":         {withStep("      - uses: actions/cache@v5\n"), "w.yml/a: uses actions/cache, which may restore a shared cache"},
		"a local action without cache": {withStep("      - uses: ./.github/actions/clean\n"), ""},
		"a local action with a cache":  {withStep("      - uses: ./.github/actions/cached\n"), "w.yml/a: uses cached, which uses actions/setup-go without cache: false"},
		"a $/ action without cache":    {withStep("      - uses: $/.github/actions/clean\n"), ""},
		"a $/ action with a cache":     {withStep("      - uses: $/.github/actions/cached\n"), "w.yml/a: uses cached, which uses actions/setup-go without cache: false"},
		"a $/ action not found":        {withStep("      - uses: $/.github/actions/gone\n"), "w.yml/a: uses gone, which has no steps"},
		"a local action not found":     {withStep("      - uses: ./.github/actions/gone\n"), "w.yml/a: uses gone, which has no steps"},
		"a step written inline":        {withStep("      - {uses: actions/cache@v5}\n"), "w.yml/a: has a step this check cannot read"},
		"an App token for contents":    {withStep("      - uses: actions/create-github-app-token@v3\n        with:\n          permission-contents: write\n"), ""},
		"an App token for everything":  {withStep("      - uses: actions/create-github-app-token@v3\n"), "w.yml/a: mints an App token holding everything the App does"},
		"an App token for workflows":   {withStep("      - uses: actions/create-github-app-token@v3\n        with:\n          permission-workflows: write\n"), "w.yml/a: asks the App for workflows"},
		"its token elsewhere":          {withStep("      - " + workflowsToken + "        uses: actions/create-github-app-token@v3\n        with:\n          permission-workflows: write\n"), "w.yml/a: asks the App for workflows"},
		"the pr job's, ungated":        {map[string]string{"run.yml": "on: push\n\njobs:\n  pr:\n    runs-on: x" + keyEnvironment + step + "      - id: workflows-token\n        uses: actions/create-github-app-token@v3\n        with:\n          permission-workflows: write\n"}, "run.yml/pr: asks the App for workflows"},
		"the pr job's, unscoped":       {map[string]string{"run.yml": "on: push\n\njobs:\n  pr:\n    runs-on: x" + keyEnvironment + step + "      - " + workflowsToken + "        uses: actions/create-github-app-token@v3\n        with:\n          permission-contents: write\n          permission-workflows: write\n"}, "run.yml/pr: mints the workflows token without repositories"},
		"a quoted App permission":      {withStep("      - uses: actions/create-github-app-token@v3\n        with:\n          \"permission-workflows\": write\n"), "w.yml/a: asks the App for workflows"},
		"an empty App permission":      {withStep("      - uses: actions/create-github-app-token@v3\n        with:\n          permission-contents: ''\n"), "w.yml/a: asks the App for contents without saying read or write"},
		"an App permission under env":  {withStep("      - uses: actions/create-github-app-token@v3\n        with:\n          client-id: x\n        env:\n          permission-contents: write\n"), "w.yml/a: mints an App token holding everything the App does"},
		"bun's cache input under env":  {withStep("      - uses: oven-sh/setup-bun@v2\n        env:\n          no-cache: true\n"), "w.yml/a: uses oven-sh/setup-bun without no-cache: true"},
		"inputs written first":         {withStep("      - with:\n          no-cache: true\n        uses: oven-sh/setup-bun@v2\n"), ""},
	} {
		t.Run(name, func(t *testing.T) {
			problems, _ := workflowSecretProblems(tt.files, actions)
			if tt.want == "" {
				if len(problems) > 0 {
					t.Fatalf("problems = %q, want none", problems)
				}
				return
			}
			if len(problems) == 0 || !strings.HasPrefix(problems[0], tt.want) {
				t.Fatalf("problems = %q, want the first to start %q", problems, tt.want)
			}
		})
	}
}
