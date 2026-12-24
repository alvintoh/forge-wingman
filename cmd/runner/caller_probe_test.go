package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

const probeRepository = "alvintoh/forge-wingman"

// probeJobs is every job of the two probe workflows, with the permissions block it must carry.
var probeJobs = map[string]map[string]string{
	"caller-probe.yml": {
		"context":        "    permissions: {}\n",
		"claims":         "    permissions:\n      id-token: write\n    steps:\n",
		"no-permissions": "    permissions: {}\n",
		"nested":         "    permissions:\n      id-token: write\n    secrets:\n",
	},
	"caller-probe-nested.yml": {
		"claims":      "    permissions:\n      id-token: write\n    steps:\n",
		"environment": "    permissions: {}\n",
	},
}

// probeScript returns the script of a job's or an action's last run step.
func probeScript(t *testing.T, text string) string {
	t.Helper()
	at := strings.LastIndex(text, "run: |\n")
	if at < 0 {
		t.Fatal("no run step")
	}
	return text[at+len("run: |\n"):]
}

func runProbeScript(t *testing.T, script string, env ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("bash", "-e", "-o", "pipefail", "-c", script)
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestCallerProbeHoldsNoKeyAndSignsInToNothing(t *testing.T) {
	for file := range probeJobs {
		yml := readRepoFile(t, ".github", "workflows", file)
		for _, secret := range secretsRead(yml) {
			if secret != "PROBE_VALUE" {
				t.Errorf("%s reads %s", file, secret)
			}
		}
		for _, bad := range []string{"service_account", "google-github-actions", "vars.", "github.token", "secrets: inherit", "projects/"} {
			if strings.Contains(yml, bad) {
				t.Errorf("%s holds %q", file, bad)
			}
		}
	}
}

func TestCallerProbeJobsHoldOnlyWhatTheyNeed(t *testing.T) {
	jobKey := regexp.MustCompile(`(?m)^  ([\w-]+):$`)
	permissionsKey := regexp.MustCompile(`(?m)^ +permissions:`)
	for file, want := range probeJobs {
		yml := readRepoFile(t, ".github", "workflows", file)
		if !strings.Contains(yml, "\npermissions: {}\n") {
			t.Errorf("%s does not drop every permission at the top", file)
		}
		_, jobs, _ := strings.Cut(yml, "\njobs:\n")
		for _, m := range jobKey.FindAllStringSubmatch(jobs, -1) {
			block, known := want[m[1]]
			if !known {
				t.Errorf("%s has a job %s this test does not know", file, m[1])
				continue
			}
			job := workflowJob(t, file, m[1])
			if !strings.Contains(job, block) || len(permissionsKey.FindAllString(job, -1)) != 1 {
				t.Errorf("%s/%s does not hold exactly %q", file, m[1], block)
			}
			if !strings.Contains(job, "    uses: ./") && !regexp.MustCompile(`(?m)^    timeout-minutes: \d+$`).MatchString(job) {
				t.Errorf("%s/%s has no timeout", file, m[1])
			}
		}
		for job := range want {
			workflowJob(t, file, job)
		}
	}
}

// Each token check names its own file at main, and mints for an audience no provider has.
func TestCallerProbeExpectsItsOwnFileAtMain(t *testing.T) {
	for file := range probeJobs {
		job := workflowJob(t, file, "claims")
		for _, want := range []string{
			"- uses: $/.github/actions/oidc-claims\n",
			"          workload_identity_provider: probe\n",
			"          expected_job_workflow_ref: " + probeRepository + "/.github/workflows/" + file + "@refs/heads/main\n",
		} {
			if !strings.Contains(job, want) {
				t.Errorf("%s/claims lacks %q", file, want)
			}
		}
	}
}

// A ./ step action resolves in the caller's checkout, and an unpinned one can change under a run.
func TestCallerProbeUsesPinnedOrOwnActions(t *testing.T) {
	run := readRepoFile(t, ".github", "workflows", "run.yml")
	uses := regexp.MustCompile(`(?m)^ +(?:- )?uses: (.+)$`)
	for file := range probeJobs {
		for _, m := range uses.FindAllStringSubmatch(readRepoFile(t, ".github", "workflows", file), -1) {
			if name, own := strings.CutPrefix(m[1], "$/"); own {
				readRepoFile(t, name, "action.yml")
				continue
			}
			if m[1] != "./.github/workflows/caller-probe-nested.yml" && !strings.Contains(run, "uses: "+m[1]+"\n") {
				t.Errorf("%s uses %s, which run.yml does not pin", file, m[1])
			}
		}
	}
	if !strings.Contains(workflowJob(t, "caller-probe.yml", "claims"), "          cache: false\n") {
		t.Error("caller-probe.yml's setup-go may use the shared cache")
	}
}

func TestCallerProbePutsNoExpressionInAScript(t *testing.T) {
	texts := map[string]string{"runner-source": readRepoFile(t, ".github", "actions", "runner-source", "action.yml")}
	for file := range probeJobs {
		texts[file] = readRepoFile(t, ".github", "workflows", file)
	}
	for name, text := range texts {
		scripts, inScript := 0, -1
		for _, line := range strings.Split(text, "\n") {
			key := strings.TrimPrefix(strings.TrimLeft(line, " "), "- ")
			indent := len(line) - len(strings.TrimLeft(line, " "))
			if strings.HasPrefix(key, "run: ") {
				scripts, inScript = scripts+1, indent
			} else if line != "" && indent <= inScript {
				inScript = -1
			}
			if inScript >= 0 && strings.Contains(line, "${{") {
				t.Errorf("%s puts an expression in a script: %s", name, key)
			}
		}
		if scripts == 0 {
			t.Errorf("%s has no script this test can read", name)
		}
	}
}

func TestCallerProbeReportsTheSecretWithoutPrintingIt(t *testing.T) {
	script := probeScript(t, workflowJob(t, "caller-probe-nested.yml", "environment"))
	for value, want := range map[string]string{"dummy-value-1": "PROBE_VALUE: set\n", "": "PROBE_VALUE: empty\n"} {
		if out, err := runProbeScript(t, script, "PROBE_VALUE="+value); err != nil || out != want {
			t.Errorf("with %q the step printed %q (%v), want %q", value, out, err, want)
		}
	}
}

func TestCallerProbeFailsOnTheWrongDefiningRepository(t *testing.T) {
	job := workflowJob(t, "caller-probe.yml", "context")
	if strings.Contains(job, "uses:") {
		t.Error("the context job uses an action, so an unresolved one would hide what it reports")
	}
	for _, want := range []string{"WORKFLOW_REPOSITORY: ${{ job.workflow_repository }}\n", "WORKFLOW_SHA: ${{ job.workflow_sha }}\n"} {
		if !strings.Contains(job, want) {
			t.Errorf("the context job lacks %q", want)
		}
	}
	script := probeScript(t, job)
	for name, tt := range map[string]struct {
		repository, sha string
		pass            bool
	}{
		"this repository": {probeRepository, "abc", true},
		"the caller's":    {"someone/else", "abc", false},
		"no repository":   {"", "abc", false},
		"no commit":       {probeRepository, "", false},
	} {
		out, err := runProbeScript(t, script, "WORKFLOW_REPOSITORY="+tt.repository, "WORKFLOW_SHA="+tt.sha,
			"GITHUB_REPOSITORY=someone/else", "GITHUB_SHA=def")
		if (err == nil) != tt.pass {
			t.Errorf("%s: err = %v, want pass %v", name, err, tt.pass)
		}
		want := "job.workflow_repository: " + tt.repository + "\njob.workflow_sha: " + tt.sha + "\nGITHUB_REPOSITORY: someone/else\nGITHUB_SHA: def\n"
		if out != want {
			t.Errorf("%s: printed %q, want %q", name, out, want)
		}
	}
}

func TestCallerProbeTriesACheckoutWithNoPermissions(t *testing.T) {
	job := workflowJob(t, "caller-probe.yml", "no-permissions")
	for _, want := range []string{
		"        continue-on-error: true\n",
		"          persist-credentials: false\n",
		"          OUTCOME: ${{ steps.checkout.outcome }}\n",
	} {
		if !strings.Contains(job, want) {
			t.Errorf("the no-permissions job lacks %q", want)
		}
	}
	out, err := runProbeScript(t, probeScript(t, job), "PRIVATE=true", "OUTCOME=failure")
	if want := "private repository: true\ncheckout with no permissions: failure\n"; err != nil || out != want {
		t.Errorf("printed %q (%v), want %q", out, err, want)
	}
}

func TestRunnerSourceOutputsOnlyThisModulesDirectory(t *testing.T) {
	script := probeScript(t, readRepoFile(t, ".github", "actions", "runner-source", "action.yml"))
	for name, tt := range map[string]struct {
		gomod string
		pass  bool
	}{
		"this module":      {"module github.com/" + probeRepository + "\n\ngo 1.27\n", true},
		"another module":   {"module github.com/someone/else\n", false},
		"a longer name":    {"module github.com/" + probeRepository + "-fork\n", false},
		"no go.mod at all": {"", false},
	} {
		t.Run(name, func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			action, output := filepath.Join(root, ".github", "actions", "runner-source"), filepath.Join(root, "output")
			if err := os.MkdirAll(action, 0o755); err != nil {
				t.Fatal(err)
			}
			if tt.gomod != "" {
				if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte(tt.gomod), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			out, err := runProbeScript(t, script, "GITHUB_ACTION_PATH="+action, "GITHUB_OUTPUT="+output)
			if (err == nil) != tt.pass {
				t.Fatalf("err = %v, want pass %v: %s", err, tt.pass, out)
			}
			got, err := os.ReadFile(output)
			if err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			want := ""
			if tt.pass {
				want = "dir=" + root + "\n"
			}
			if string(got) != want {
				t.Errorf("outputs = %q, want %q", got, want)
			}
		})
	}
	if mod := strings.Split(readRepoFile(t, "go.mod"), "\n"); !slices.Contains(mod, "module github.com/"+probeRepository) {
		t.Error("go.mod names another module than the action expects")
	}
}

// The build must come from the action's directory, since a caller's workspace holds other code.
func TestCallerProbeBuildsTheRunnerFromItsOwnSource(t *testing.T) {
	job := workflowJob(t, "caller-probe.yml", "claims")
	for _, want := range []string{
		"      - id: source\n        if: ${{ !cancelled() }}\n        uses: $/.github/actions/runner-source\n",
		"          go-version-file: ${{ steps.source.outputs.dir }}/go.mod\n",
		"          DIR: ${{ steps.source.outputs.dir }}\n",
		`go build -C "$DIR" -o "$RUNNER_TEMP/runner" ./cmd/runner` + "\n",
	} {
		if !strings.Contains(job, want) {
			t.Errorf("caller-probe.yml/claims lacks %q", want)
		}
	}
	if strings.Contains(job, "actions/checkout") {
		t.Error("caller-probe.yml/claims checks out the caller's code")
	}
}
