package main

import (
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

var (
	workflowJobName = regexp.MustCompile(`(?m)^  ([\w-]+):\n`)
	workflowNeeds   = regexp.MustCompile(`(?m)^    needs: \[?([\w, -]+)\]?$`)
	workflowIf      = regexp.MustCompile(`(?m)^    if: (.*)$`)
)

// runJobs is run.yml's jobs in file order, each read from the file itself, so a
// job added later is held to the same test.
func runJobs(t *testing.T) []string {
	t.Helper()
	yml, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "run.yml"))
	if err != nil {
		t.Fatal(err)
	}
	_, jobs, found := strings.Cut(string(yml), "\njobs:\n")
	if !found {
		t.Fatal("run.yml holds no jobs")
	}
	var names []string
	for _, m := range workflowJobName.FindAllStringSubmatch(jobs, -1) {
		names = append(names, m[1])
	}
	return names
}

// jobsThatRun names the run.yml jobs GitHub starts at stage, when each job that
// starts ends as results says, success by default, with outputs.
func jobsThatRun(t *testing.T, stage string, outputs, results map[string]string) []string {
	t.Helper()
	values := maps.Clone(outputs)
	values["inputs.stage"], values["github.ref"], values["github.repository"] = stage, "refs/heads/main", "alvintoh/forge-wingman"
	var ran []string
	pending := runJobs(t)
	for len(pending) > 0 {
		waiting := pending[:0:0]
		for _, name := range pending {
			job := workflowJob(t, "run.yml", name)
			var needs []string
			if m := workflowNeeds.FindStringSubmatch(job); m != nil {
				needs = strings.Split(m[1], ", ")
			}
			if slices.ContainsFunc(needs, func(n string) bool { _, done := values["needs."+n+".result"]; return !done }) {
				waiting = append(waiting, name)
				continue
			}
			expr := ""
			if m := workflowIf.FindStringSubmatch(job); m != nil {
				expr = strings.TrimSuffix(strings.TrimPrefix(m[1], "${{ "), " }}")
			}
			pastFailure := strings.Contains(expr, "always()") || strings.Contains(expr, "!cancelled()")
			starts := pastFailure || !slices.ContainsFunc(needs, func(n string) bool { return values["needs."+n+".result"] != "success" })
			expr = strings.NewReplacer("always()", "'true'", "!cancelled()", "'true'").Replace(expr)
			if starts && expr != "" {
				starts = githubValue(t, expr, values) != ""
			}
			result := "skipped"
			if starts {
				ran = append(ran, name)
				if result = results[name]; result == "" {
					result = "success"
				}
			}
			values["needs."+name+".result"] = result
		}
		if len(waiting) == len(pending) {
			t.Fatalf("jobs %q wait on each other", waiting)
		}
		pending = waiting
	}
	return ran
}

// A repair run that reached the record job would settle the run its pull request came from again.
func TestTheRepairStageRunsNoJobButItsOwn(t *testing.T) {
	conflict := map[string]string{"needs.repair-pull.outputs.conflict": "true"}
	for name, tt := range map[string]struct {
		outputs, results map[string]string
		want             []string
	}{
		"a conflict":             {conflict, nil, []string{"ticket", "repair-pull", "repair-rebase", "repair-push"}},
		"no conflict left":       {map[string]string{"needs.repair-pull.outputs.conflict": "false"}, nil, []string{"ticket", "repair-pull"}},
		"the run cannot be read": {conflict, map[string]string{"ticket": "failure"}, []string{"ticket"}},
		"the pull is refused":    {map[string]string{}, map[string]string{"repair-pull": "failure"}, []string{"ticket", "repair-pull"}},
		"the repair job is lost": {conflict, map[string]string{"repair-rebase": "failure"}, []string{"ticket", "repair-pull", "repair-rebase"}},
		"the push is refused":    {conflict, map[string]string{"repair-push": "failure"}, []string{"ticket", "repair-pull", "repair-rebase", "repair-push"}},
	} {
		t.Run(name, func(t *testing.T) {
			if got := jobsThatRun(t, "repair", tt.outputs, tt.results); !slices.Equal(got, tt.want) {
				t.Errorf("jobs = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestNoOtherStageRunsARepairJob(t *testing.T) {
	built := map[string]string{"needs.model.outputs.changed": "true", "needs.repair-pull.outputs.conflict": ""}
	for stage, want := range map[string][]string{
		"build": {"ticket", "model", "check", "pr-meta", "pr", "record"},
		"plan":  {"ticket", "model", "record-plan-stage"},
	} {
		if got := jobsThatRun(t, stage, built, nil); !slices.Equal(got, want) {
			t.Errorf("%s runs %q, want %q", stage, got, want)
		}
	}
}

// What each repair job may do is its grant: only the push holds a token that writes, and no job
// asks for the one that pushes a workflow edit.
func TestTheRepairJobsHoldNoMoreThanTheyNeed(t *testing.T) {
	pull, rebase, push := workflowJob(t, "run.yml", "repair-pull"), workflowJob(t, "run.yml", "repair-rebase"), workflowJob(t, "run.yml", "repair-push")
	for name, tt := range map[string]struct {
		job  string
		want []string
	}{
		"repair-pull":   {pull, []string{"    name: repair-pull ${{ inputs.run_id }}\n", "    permissions:\n      contents: read\n      pull-requests: read\n    outputs:\n", "          persist-credentials: false\n", "          PR_URL: ${{ needs.ticket.outputs.pr_url }}\n"}},
		"repair-rebase": {rebase, []string{"    permissions:\n      contents: read\n      id-token: write\n    with:\n", "      branch_run: ${{ needs.repair-pull.outputs.branch_run }}\n"}},
		"repair-push": {push, []string{"    permissions: {}\n", "          permission-contents: write\n          permission-pull-requests: write\n",
			"          EXPECTED: ${{ needs.repair-pull.outputs.head }}\n", "sha256sum --check --strict -\n"}},
	} {
		for _, want := range tt.want {
			if !strings.Contains(tt.job, want) {
				t.Errorf("%s lacks %q", name, want)
			}
		}
		if strings.Contains(workflowComment.ReplaceAllString(tt.job, ""), "workflows: write") {
			t.Errorf("%s can push a workflow edit", name)
		}
	}
	for name, job := range map[string]string{"repair-pull": pull, "repair-rebase": rebase} {
		if strings.Contains(job, "WINGMAN_APP_PRIVATE_KEY") || strings.Contains(job, "contents: write") {
			t.Errorf("%s can write to GitHub", name)
		}
	}
	if strings.Index(push, "- name: Stop without a repair\n") > strings.Index(push, "- id: app-token\n") {
		t.Error("the push job mints its token before it knows there is anything to push")
	}
}

// run.yml's own script runs against a gh that holds one auto-merge request, which a failing
// withdrawal leaves standing.
func TestTheRepairPushWithdrawsAutoMergeBeforeItPushes(t *testing.T) {
	push := workflowJob(t, "run.yml", "repair-push")
	withdraw, pushes := strings.Index(push, "- name: Withdraw auto-merge\n"), strings.Index(push, `runner" repair-push -pr`)
	if withdraw < 0 || pushes < withdraw {
		t.Fatal("the push does not wait for the withdrawal")
	}
	script := strings.ReplaceAll(stepScript(t, "run.yml", "repair-push", "- name: Withdraw auto-merge"), "\n          ", "\n")
	const gh = `#!/bin/sh
echo "$*" >> "$LOG"
case "$*" in
"pr view 7 "*) [ -z "$UNREADABLE" ] || exit 1; if [ -e "$REQUEST" ]; then echo true; else echo false; fi ;;
"pr merge 7 --disable-auto") [ -z "$KEPT" ] || exit "$KEPT"; rm "$REQUEST" ;;
*) exit 9 ;;
esac
`
	for name, tt := range map[string]struct {
		requested, passes, asked bool
		env                      string
	}{
		"no request":               {passes: true},
		"a request":                {requested: true, passes: true, asked: true},
		"a withdrawal that fails":  {requested: true, asked: true, env: "KEPT=1"},
		"a withdrawal with no end": {requested: true, asked: true, env: "KEPT=0"},
		"one nobody can read":      {env: "UNREADABLE=1"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			request, log := filepath.Join(dir, "request"), filepath.Join(dir, "log")
			if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(gh), 0o700); err != nil {
				t.Fatal(err)
			}
			if tt.requested {
				if err := os.WriteFile(request, nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.Command("bash", "--noprofile", "--norc", "-eo", "pipefail", "-c", script)
			cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "PR=7", "REQUEST="+request, "LOG="+log, tt.env)
			out, err := cmd.CombinedOutput()
			if (err == nil) != tt.passes {
				t.Errorf("err = %v, want passes %v:\n%s", err, tt.passes, out)
			}
			if calls := stepOutput(t, log); strings.Contains(calls, "--disable-auto") != tt.asked {
				t.Errorf("gh ran:\n%s", calls)
			}
		})
	}
}
