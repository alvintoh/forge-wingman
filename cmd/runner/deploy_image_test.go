package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const (
	applied    = "exit 0"
	staleApply = `printf '\nError: Saved plan is stale\n\nThe given plan file can no longer be applied because the state was changed by\nanother operation after the plan was created.\n' >&2; exit 1`
)

// fakeTofu numbers each plan and logs which plan a show or an apply was given.
const fakeTofu = `#!/usr/bin/env bash
set -eu
[ "$1" = -chdir=infra ] || { echo "not run in infra: $1" >&2; exit 9; }
shift
command=$1
last="${!#}"
case "$command" in
plan)
  n=$(($(cat "$FAKE/plans" 2>/dev/null || echo 0) + 1))
  echo "$n" >"$FAKE/plans"
  for arg in "$@"; do case "$arg" in -out=*) echo "$n" >"${arg#-out=}" ;; esac; done
  echo "$*" >>"$FAKE/plan-args"
  echo "plan $n" >>"$FAKE/calls"
  ;;
show) n=$(cat "$last"); echo "check $n" >>"$FAKE/calls"; cat "$FAKE/plan-$n.json" ;;
apply)
  [ "$*" = "apply -input=false -no-color -lock-timeout=5m $last" ] || { echo "unexpected: $*" >&2; exit 9; }
  n=$(cat "$last"); echo "apply $n" >>"$FAKE/calls"; bash "$FAKE/apply-$n.sh"
  ;;
esac
`

type deployable struct {
	name, address string
	// setting is the plan argument that keeps a live value, and env the step's lines
	// that fill it and the image.
	setting string
	env     []string
	// wrap puts a container list where this resource holds it.
	wrap func(containers any) map[string]any
}

var deployables = []deployable{
	{"surface", "google_cloud_run_v2_service.surface", "-var=surface_owner_email=owner@example.com",
		[]string{"IMAGE: ${{ steps.image.outputs.ref }}", "OWNER: ${{ vars.WINGMAN_OWNER_EMAIL }}"}, func(c any) map[string]any {
			return map[string]any{"template": []any{map[string]any{"containers": c}}}
		}},
	{"dispatcher", "google_cloud_run_v2_job.dispatcher", "-var=linear_delegate=live-delegate",
		[]string{"IMAGE: ${{ steps.image.outputs.ref }}", "DELEGATE: ${{ steps.delegate.outputs.value }}"}, func(c any) map[string]any {
			return map[string]any{"template": []any{map[string]any{"template": []any{map[string]any{"containers": c}}}}}
		}},
}

func (d deployable) state(image, env string) map[string]any {
	s := d.wrap([]any{map[string]any{"image": image, "env": env}})
	s["generation"] = "1"
	return s
}

func change(address, action string, before, after, unknown any) map[string]any {
	return map[string]any{"address": address, "change": map[string]any{
		"actions": []string{action}, "before": before, "after": after, "after_unknown": unknown,
	}}
}

func (d deployable) imageOnly() []any {
	after := d.state("new", "same")
	delete(after, "generation")
	return []any{
		change("google_project_service.this", "no-op", nil, nil, map[string]any{}),
		change(d.address, "update", d.state("old", "same"), after, map[string]any{"generation": true}),
	}
}

func (d deployable) imageAndEnv() []any {
	return []any{change(d.address, "update", d.state("old", "same"), d.state("new", "other"), map[string]any{})}
}

type deployRun struct {
	calls, planArgs []string
	output, log     string
	err             error
}

// runDeployStep runs the workflow's own apply step in a clone of a repository, with
// one plan and one apply script per attempt.
func runDeployStep(t *testing.T, d deployable, plans [][]any, applies []string) deployRun {
	t.Helper()
	dir := t.TempDir()
	write := func(name, text string, mode os.FileMode) {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), mode); err != nil {
			t.Fatal(err)
		}
	}
	write("bin/tofu", fakeTofu, 0o755)
	write("origin/infra/apply-image.sh", readRepoFile(t, "infra", "apply-image.sh"), 0o644)
	for i, p := range plans {
		b, err := json.Marshal(map[string]any{"resource_changes": p})
		if err != nil {
			t.Fatal(err)
		}
		write(fmt.Sprintf("fake/plan-%d.json", i+1), string(b), 0o644)
	}
	for i, a := range applies {
		write(fmt.Sprintf("fake/apply-%d.sh", i+1), a, 0o644)
	}

	env := append(os.Environ(),
		"PATH="+filepath.Join(dir, "bin")+string(os.PathListSeparator)+os.Getenv("PATH"),
		"FAKE="+filepath.Join(dir, "fake"), "ORIGIN="+filepath.Join(dir, "origin"),
		"GITHUB_OUTPUT="+filepath.Join(dir, "output"), "GITHUB_STEP_SUMMARY="+filepath.Join(dir, "summary"),
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=x", "GIT_AUTHOR_EMAIL=x@example.com", "GIT_COMMITTER_NAME=x", "GIT_COMMITTER_EMAIL=x@example.com",
		"IMAGE=repo@sha256:new", "OWNER=owner@example.com", "DELEGATE=live-delegate")
	bash := func(cwd, script string, extra ...string) (string, error) {
		cmd := exec.Command("bash", "-e", "-c", script)
		cmd.Dir, cmd.Env = cwd, slices.Concat(env, extra)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	sha, err := bash(dir, `cd origin && git init -q -b main && git add . && git commit -q -m x && cd .. &&
		git clone -q "file://$ORIGIN" work && git -C work rev-parse HEAD`)
	if err != nil {
		t.Fatal(sha)
	}

	yml := readRepoFile(t, ".github", "workflows", "deploy-"+d.name+".yml")
	_, step, found := strings.Cut(yml, "      - id: apply\n")
	if !found {
		t.Fatal("no apply step")
	}
	header, script, _ := strings.Cut(step, "        run: |\n")
	if strings.Contains(header, "continue-on-error") {
		t.Error("the apply step hides its failure")
	}
	for _, line := range d.env {
		if !strings.Contains(header, "          "+line+"\n") {
			t.Errorf("the apply step lacks %q", line)
		}
	}
	script, _, _ = strings.Cut(script, "\n\n")

	var r deployRun
	r.log, r.err = bash(filepath.Join(dir, "work"), script, "GITHUB_SHA="+strings.TrimSpace(sha))
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(b))
	}
	if calls := read("fake/calls"); calls != "" {
		r.calls = strings.Split(calls, "\n")
	}
	r.planArgs = strings.Split(read("fake/plan-args"), "\n")
	r.output = read("output")
	return r
}

func TestDeployPlansAgainOnlyWhenItsPlanWentStale(t *testing.T) {
	requireJQ(t)
	const moveMain = `cd "$ORIGIN" && mkdir -p internal && echo x >internal/new.go && git add . && git commit -q -m newer; `
	const moveDocs = `cd "$ORIGIN" && mkdir -p docs && echo x >docs/new.md && git add . && git commit -q -m docs; `
	for _, d := range deployables {
		only, more := d.imageOnly(), d.imageAndEnv()
		noop := []any{change(d.address, "no-op", d.state("new", "same"), d.state("new", "same"), map[string]any{})}
		for name, tt := range map[string]struct {
			plans      [][]any
			applies    []string
			calls      string
			fails      bool
			says       string
			superseded bool
		}{
			"applied at once": {
				plans: [][]any{only}, applies: []string{applied},
				calls: "plan 1, check 1, apply 1",
			},
			"already deployed": {
				plans: [][]any{noop},
				calls: "plan 1, check 1", says: "nothing to apply",
			},
			"first plan changes more": {
				plans: [][]any{more},
				calls: "plan 1, check 1", fails: true, says: "changes more than the " + d.name + "'s image",
			},
			"stale, then applied": {
				plans: [][]any{only, only}, applies: []string{staleApply, applied},
				calls: "plan 1, check 1, apply 1, plan 2, check 2, apply 2",
			},
			"stale, then the new plan changes more": {
				plans: [][]any{only, more}, applies: []string{staleApply},
				calls: "plan 1, check 1, apply 1, plan 2, check 2", fails: true, says: "changes more than the " + d.name + "'s image",
			},
			"stale while main moved past this commit": {
				plans: [][]any{only}, applies: []string{moveMain + staleApply},
				calls: "plan 1, check 1, apply 1", says: "its run deploys it", superseded: true,
			},
			"stale while main moved elsewhere": {
				plans: [][]any{only, only}, applies: []string{moveDocs + staleApply, applied},
				calls: "plan 1, check 1, apply 1, plan 2, check 2, apply 2",
			},
			"stale while main cannot be fetched": {
				plans: [][]any{only, only}, applies: []string{`mv "$ORIGIN" "$ORIGIN.gone"; ` + staleApply, applied},
				calls: "plan 1, check 1, apply 1", fails: true,
			},
			"another error": {
				plans: [][]any{only}, applies: []string{`echo "Error: Error acquiring the state lock" >&2; exit 1`},
				calls: "plan 1, check 1, apply 1", fails: true, says: "Error acquiring the state lock",
			},
			"another error that mentions a stale plan": {
				plans: [][]any{only}, applies: []string{`printf 'Error: Update failed\nSaved plan is stale\n' >&2; exit 1`},
				calls: "plan 1, check 1, apply 1", fails: true, says: "the apply failed",
			},
			"stale beside another error": {
				plans: [][]any{only}, applies: []string{`echo "Error: Update failed" >&2; ` + staleApply},
				calls: "plan 1, check 1, apply 1", fails: true, says: "the apply failed",
			},
			"stale three times": {
				plans: [][]any{only, only, only}, applies: []string{staleApply, staleApply, staleApply},
				calls: "plan 1, check 1, apply 1, plan 2, check 2, apply 2, plan 3, check 3, apply 3",
				fails: true, says: "went stale 3 times",
			},
		} {
			t.Run(d.name+"/"+name, func(t *testing.T) {
				t.Parallel()
				r := runDeployStep(t, d, tt.plans, tt.applies)
				if got := strings.Join(r.calls, ", "); got != tt.calls {
					t.Errorf("calls = %s, want %s", got, tt.calls)
				}
				if (r.err != nil) != tt.fails {
					t.Errorf("error = %v, want a failure: %t", r.err, tt.fails)
				}
				if !strings.Contains(r.log, tt.says) {
					t.Errorf("the log does not say %q", tt.says)
				}
				if got := r.output == "superseded=true"; got != tt.superseded {
					t.Errorf("output = %q, want superseded: %t", r.output, tt.superseded)
				}
				for _, args := range r.planArgs {
					for _, want := range []string{"-target=" + d.address + " ", "-lock-timeout=5m ", "-var=" + d.name + "_image=repo@sha256:new ", d.setting} {
						if !strings.Contains(args, want) {
							t.Errorf("plan arguments %q lack %q", args, want)
						}
					}
				}
				if t.Failed() {
					t.Log(r.log)
				}
			})
		}
	}
}

func TestDeployRefusesAPlanThatIsNotTheImageAlone(t *testing.T) {
	requireJQ(t)
	for _, d := range deployables {
		before, after := d.state("old", "same"), d.state("new", "same")
		unknownEnv := d.wrap([]any{map[string]any{"env": true}})
		noEnv := d.wrap([]any{map[string]any{"image": "new"}})
		noEnv["generation"] = "1"
		for name, tt := range map[string]struct {
			plan    []any
			refused bool
		}{
			"image alone":           {[]any{change(d.address, "update", before, after, map[string]any{})}, false},
			"another resource":      {[]any{change("google_cloud_run_v2_service.webhook", "update", before, after, map[string]any{})}, true},
			"a second resource":     {append(d.imageOnly(), change("google_storage_bucket.x", "create", nil, map[string]any{}, map[string]any{})), true},
			"a replacement":         {[]any{change(d.address, "delete", before, after, map[string]any{})}, true},
			"a removed value":       {[]any{change(d.address, "update", before, noEnv, map[string]any{})}, true},
			"another value instead": {[]any{change(d.address, "update", before, d.state("old", "other"), map[string]any{})}, true},
			// The service's own check lets an unknown template value through.
			"an unknown template value": {[]any{change(d.address, "update", before, noEnv, unknownEnv)}, d.name == "dispatcher"},
		} {
			t.Run(d.name+"/"+name, func(t *testing.T) {
				t.Parallel()
				r := runDeployStep(t, d, [][]any{tt.plan}, []string{applied})
				want := "plan 1, check 1, apply 1"
				if tt.refused {
					want = "plan 1, check 1"
				}
				if got := strings.Join(r.calls, ", "); got != want || (r.err != nil) != tt.refused {
					t.Errorf("calls = %s, error = %v; want %s, refused: %t\n%s", got, r.err, want, tt.refused, r.log)
				}
			})
		}
	}
}

func TestDeployWorkflowsNeverCancelEachOther(t *testing.T) {
	for _, d := range deployables {
		yml := readRepoFile(t, ".github", "workflows", "deploy-"+d.name+".yml")
		if want := "\nconcurrency:\n  group: deploy-" + d.name + "\n  cancel-in-progress: false\n"; !strings.Contains(yml, want) {
			t.Errorf("deploy-%s.yml does not queue in a group of its own", d.name)
		}
		if strings.Count(yml, "concurrency:") != 1 {
			t.Errorf("deploy-%s.yml has a second concurrency group", d.name)
		}
		_, readBack, found := strings.Cut(yml, "back\n        if: steps.apply.outputs.superseded != 'true'\n")
		if !found || !strings.Contains(readBack, "gcloud run") {
			t.Errorf("deploy-%s.yml does not read back every deploy it was not superseded in", d.name)
		}
	}
}

func TestDeployChecksForNewerCommitsOnThePathsThatStartIt(t *testing.T) {
	script := readRepoFile(t, "infra", "apply-image.sh")
	for _, d := range deployables {
		_, paths, _ := strings.Cut(readRepoFile(t, ".github", "workflows", "deploy-"+d.name+".yml"), "    paths:\n")
		var triggers []string
		for line := range strings.Lines(paths) {
			path, ok := strings.CutPrefix(line, "      - ")
			if !ok {
				break
			}
			triggers = append(triggers, strings.TrimSuffix(strings.TrimSpace(path), "/**"))
		}
		_, arm, _ := strings.Cut(script, "\n"+d.name+")\n")
		if want := "  sources=(" + strings.Join(triggers, " ") + ")\n  ;;\n"; len(triggers) == 0 || !strings.Contains(arm, want) {
			t.Errorf("apply-image.sh does not check %s for %v", d.name, triggers)
		}
	}
}
