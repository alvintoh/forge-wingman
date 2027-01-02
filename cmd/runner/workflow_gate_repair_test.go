package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// A gate repair runs between two calls of one check workflow, and its own word reaches no later job:
// they take its branch only where the second check passed every gate.
func TestAGateRepairIsJudgedByASecondCheck(t *testing.T) {
	first, repair, second := workflowJob(t, "run.yml", "check"), workflowJob(t, "run.yml", "gate-repair"), workflowJob(t, "run.yml", "check-repaired")
	checkYML, gates := stepOutput(t, filepath.Join("..", "..", ".github", "workflows", "check.yml")), workflowJob(t, "check.yml", "gates")
	const branch = "      branch: ${{ needs.model.outputs.branch }}\n"
	for _, check := range []string{first, second} {
		for _, want := range []string{"    uses: ./.github/workflows/check.yml\n", "    permissions: {}\n", branch,
			"      base_sha256: ${{ needs.ticket.outputs.base_sha256 }}\n", "      runner_sha256: ${{ needs.ticket.outputs.runner_sha256 }}\n"} {
			if !strings.Contains(check, want) {
				t.Errorf("a check lacks %q", want)
			}
		}
		if strings.Contains(check, "secrets") {
			t.Error("a check is passed a secret")
		}
	}
	for want, job := range map[string]string{
		"      bundle: bundle\n      bundle_sha256: ${{ needs.model.outputs.bundle_sha256 }}\n      summary: ${{ needs.model.outputs.summary }}":    first,
		"    if: ${{ !cancelled() && needs.check.outputs.repair_gate != '' }}\n":                                                                    repair,
		"    uses: ./.github/workflows/rebase-repair.yml\n":                                                                                         repair,
		"      bundle: bundle\n      bundle_sha256: ${{ needs.model.outputs.bundle_sha256 }}\n      gate: ${{ needs.check.outputs.repair_gate }}\n": repair,
		"    if: ${{ !cancelled() && needs.gate-repair.outputs.outcome == 'resolved' }}\n":                                                          second,
		"      bundle: gate-repair\n":               second,
		"    needs: [ticket, model, gate-repair]\n": second,
		"      failed_gate:\n        value: ${{ jobs.gates.outputs.failed_gate }}\n      repair_gate:\n        value: ${{ jobs.gates.outputs.repair_gate }}\n": checkYML,
		"      failed_gate: ${{ steps.configured.outputs.failed_gate || steps.gate.outputs.failed_gate }}\n":                                                   gates,
		"\n    continue-on-error: true\n":        gates,
		"          name: ${{ inputs.bundle }}\n": gates,
		"      - if: ${{ !cancelled() && inputs.gate != '' && steps.repair.outcome == 'success' }}\n" +
			`        run: cp "$RUNNER_TEMP/rebase-repair/rebase-repair.bundle" "$RUNNER_TEMP/wingman.bundle"` + "\n": workflowJob(t, "rebase-repair.yml", "repair"),
	} {
		if !strings.Contains(job, want) {
			t.Errorf("a workflow lacks %q where it is needed", want)
		}
	}
	if strings.Contains(second, "summary:") {
		t.Error("the second check may ask for a second repair")
	}
	for job, want := range map[string]string{
		"pr-meta":       "          name: ${{ env.GATE_REPAIR == 'resolved' && 'gate-repair' || 'bundle' }}\n",
		"shots":         "          name: ${{ needs.pr-meta.outputs.bundle }}\n",
		"pr":            "          name: ${{ needs.pr-meta.outputs.bundle }}\n",
		"rebase-repair": "      bundle: ${{ needs.pr-meta.outputs.bundle }}\n",
	} {
		text := workflowJob(t, "run.yml", job)
		if !strings.Contains(text, want) || strings.Contains(text, "name: bundle\n") {
			t.Errorf("run.yml's %s job may read a branch other than the one pr-meta judged", job)
		}
	}
	if want := "      bundle: ${{ env.GATE_REPAIR == 'resolved' && 'gate-repair' || 'bundle' }}\n"; !strings.Contains(workflowJob(t, "run.yml", "pr-meta"), want) {
		t.Errorf("pr-meta lacks %q", want)
	}
}

var githubTerm = regexp.MustCompile(`^((?:needs|inputs|github)\.[\w.-]+) (==|!=) '([^']*)'$`)

// githubValue evaluates the &&, ||, comparison and string subset of GitHub's expressions that
// GATE_REPAIR uses, where an empty string is false.
func githubValue(t *testing.T, expr string, values map[string]string) string {
	t.Helper()
	for {
		open := strings.LastIndex(expr, "(")
		if open < 0 {
			break
		}
		end := open + strings.Index(expr[open:], ")")
		expr = expr[:open] + "'" + githubValue(t, expr[open+1:end], values) + "'" + expr[end+1:]
	}
	for _, alternative := range strings.Split(expr, " || ") {
		value := ""
		for _, term := range strings.Split(alternative, " && ") {
			value = strings.Trim(term, "'")
			if m := githubTerm.FindStringSubmatch(term); m != nil {
				value = ""
				if (values[m[1]] == m[3]) == (m[2] == "==") {
					value = "true"
				}
			} else if !strings.HasPrefix(term, "'") {
				t.Fatalf("cannot read %q", term)
			}
			if value == "" {
				break
			}
		}
		if value != "" {
			return value
		}
	}
	return ""
}

// Jobs that ran the branch's code can replace an artifact, so every job that reads a branch first
// checks it against the checksum the job that wrote it reported.
func TestEveryJobReadsTheBranchItsWriterReported(t *testing.T) {
	const forwarded = "${{ needs.pr-meta.outputs.bundle_sha256 }}"
	for _, tt := range []struct{ file, job, sum string }{
		{"check.yml", "gates", "${{ inputs.bundle_sha256 }}"},
		{"rebase-repair.yml", "repair", "${{ inputs.bundle_sha256 }}"},
		{"run.yml", "pr-meta", "${{ env.GATE_REPAIR == 'resolved' && needs.gate-repair.outputs.bundle_sha256 || needs.model.outputs.bundle_sha256 }}"},
		{"run.yml", "shots", forwarded},
		{"run.yml", "pr", forwarded},
	} {
		job := workflowJob(t, tt.file, tt.job)
		step := stepText(t, job, "      - name: Verify the branch's bundle\n")
		if strings.Contains(step, "continue-on-error") || strings.Contains(step, "        if:") || !strings.Contains(step, "          BUNDLE_SHA256: "+tt.sum+"\n") {
			t.Errorf("%s's %s job may read another bundle:\n%s", tt.file, tt.job, step)
		}
		_, script, _ := strings.Cut(step, "        run: ")
		before, after, _ := strings.Cut(job, step)
		if !strings.Contains(before, "bundle' }}\n") && !strings.Contains(before, ".bundle }}\n") || strings.Contains(before, "$RUNNER_TEMP/wingman.bundle") || strings.Contains(after, "name: bundle\n") {
			t.Errorf("%s's %s job does not verify its bundle between the download and the first use", tt.file, tt.job)
		}
		temp := t.TempDir()
		sum := mustRun(t, temp, "echo built > wingman.bundle && sha256sum wingman.bundle | cut -d' ' -f1")
		mustRun(t, temp, script, "RUNNER_TEMP="+temp, "BUNDLE_SHA256="+sum)
		if out, err := runIn(t, temp, script, "", handoffEnv("RUNNER_TEMP="+temp, "BUNDLE_SHA256=")...); err == nil {
			t.Errorf("%s: a bundle with no checksum passed: %s", tt.job, out)
		}
		mustRun(t, temp, "echo forged > wingman.bundle")
		if out, err := runIn(t, temp, script, "", handoffEnv("RUNNER_TEMP="+temp, "BUNDLE_SHA256="+sum)...); err == nil {
			t.Errorf("%s: another bundle passed: %s", tt.job, out)
		}
	}
	read := func(file string) string {
		return stepOutput(t, filepath.Join("..", "..", ".github", "workflows", file))
	}
	const input = "      bundle_sha256:\n        type: string\n        required: true\n"
	for _, tt := range []struct{ name, text, want string }{
		{"model.yml", read("model.yml"), "      bundle_sha256:\n        value: ${{ jobs.build.outputs.bundle_sha256 }}\n"},
		{"model.yml's build", workflowJob(t, "model.yml", "build"), "      bundle_sha256: ${{ steps.bundle.outputs.sha256 }}\n"},
		{"rebase-repair.yml", read("rebase-repair.yml"), "      bundle_sha256:\n        value: ${{ jobs.repair.outputs.bundle_sha256 }}\n"},
		{"rebase-repair.yml's repair", workflowJob(t, "rebase-repair.yml", "repair"), "      bundle_sha256: ${{ steps.outcome.outputs.bundle_sha256 }}\n"},
		{"rebase-repair.yml", read("rebase-repair.yml"), input},
		{"check.yml", read("check.yml"), input},
		{"check", workflowJob(t, "run.yml", "check"), "      bundle_sha256: ${{ needs.model.outputs.bundle_sha256 }}\n"},
		{"gate-repair", workflowJob(t, "run.yml", "gate-repair"), "      bundle_sha256: ${{ needs.model.outputs.bundle_sha256 }}\n"},
		{"check-repaired", workflowJob(t, "run.yml", "check-repaired"), "      bundle_sha256: ${{ needs.gate-repair.outputs.bundle_sha256 }}\n"},
		{"pr-meta", workflowJob(t, "run.yml", "pr-meta"), "      bundle_sha256: ${{ env.GATE_REPAIR == 'resolved' && needs.gate-repair.outputs.bundle_sha256 || needs.model.outputs.bundle_sha256 }}\n"},
		{"rebase-repair", workflowJob(t, "run.yml", "rebase-repair"), "      bundle_sha256: ${{ needs.pr-meta.outputs.bundle_sha256 }}\n"},
	} {
		if !strings.Contains(tt.text, tt.want) {
			t.Errorf("%s lacks %q", tt.name, tt.want)
		}
	}
}

// The writers report the checksum of the very file they upload.
func TestTheBundleWritersReportItsChecksum(t *testing.T) {
	dir := t.TempDir()
	mustRun(t, dir, "git init -q -b main . && git -c user.name=t -c user.email=t@example.com commit -q --allow-empty -m a && git bundle create -q wingman.bundle main")
	sum, output := mustRun(t, dir, "sha256sum wingman.bundle | cut -d' ' -f1"), filepath.Join(dir, "output")
	mustRun(t, dir, stepScript(t, "model.yml", "build", "      - id: bundle\n"), "RUNNER_TEMP="+dir, "GITHUB_OUTPUT="+output)
	if got := stepOutput(t, output); got != "sha256="+sum+"\n" {
		t.Errorf("the build reports %q, want its bundle's %s", got, sum)
	}
	for uploaded, want := range map[string]string{
		"success": "outcome=resolved\nbundle_sha256=" + sum + "\n", "failure": "outcome=failed\n", "": "outcome=failed\n",
	} {
		mustRun(t, dir, "rm -f output")
		mustRun(t, dir, stepScript(t, "rebase-repair.yml", "repair", "      - id: outcome\n"),
			"UPLOADED="+uploaded, "BUNDLE="+filepath.Join(dir, "wingman.bundle"), "GITHUB_OUTPUT="+output)
		if got := stepOutput(t, output); got != want {
			t.Errorf("a repair whose upload ended %q reports %q, want %q", uploaded, got, want)
		}
	}
	if step := stepText(t, workflowJob(t, "rebase-repair.yml", "repair"), "      - id: outcome\n"); !strings.Contains(step, "          BUNDLE: ${{ steps.repair.outputs.bundle }}\n") {
		t.Error("the repair hashes a file other than the one it uploads")
	}
}

// The pr job drops a resolved bundle other than the clash repair's own, and then stops on the clash.
func TestThePRJobDropsAResolvedBundleItsRepairDidNotReport(t *testing.T) {
	const marker = "      - name: Verify the resolved bundle\n"
	script, temp := stepScript(t, "run.yml", "pr", marker), t.TempDir()
	file := filepath.Join(temp, "rebase-repair", "rebase-repair.bundle")
	sum := mustRun(t, temp, "mkdir rebase-repair && echo resolved > rebase-repair/rebase-repair.bundle && sha256sum rebase-repair/rebase-repair.bundle | cut -d' ' -f1")
	mustRun(t, temp, script, "RUNNER_TEMP="+temp, "RESOLVED_SHA256="+sum)
	if got := stepOutput(t, file); got != "resolved\n" {
		t.Errorf("the repair's own bundle was dropped, leaving %q", got)
	}
	mustRun(t, temp, "echo forged > rebase-repair/rebase-repair.bundle")
	mustRun(t, temp, script, "RUNNER_TEMP="+temp, "RESOLVED_SHA256="+sum)
	if got := stepOutput(t, file); got != "" {
		t.Errorf("another bundle was kept: %q", got)
	}
	job := workflowJob(t, "run.yml", "pr")
	if step := stepText(t, job, marker); !strings.Contains(step, "        if: needs.rebase-repair.outputs.outcome == 'resolved'\n") ||
		!strings.Contains(step, "          RESOLVED_SHA256: ${{ needs.rebase-repair.outputs.bundle_sha256 }}\n") {
		t.Errorf("the step does not check the repair's checksum:\n%s", step)
	}
	if strings.Index(job, marker) < strings.Index(job, "          name: rebase-repair\n") || strings.Index(job, marker) > strings.Index(job, "      - id: rebase\n") {
		t.Error("the resolved bundle is not verified between its download and the rebase")
	}
}

func TestAGateRepairEndsAsTheSecondCheckSays(t *testing.T) {
	line := regexp.MustCompile(`(?m)^      GATE_REPAIR: \$\{\{ (.*) \}\}$`)
	meta, record := line.FindStringSubmatch(workflowJob(t, "run.yml", "pr-meta")), line.FindStringSubmatch(workflowJob(t, "run.yml", "record"))
	if meta == nil || record == nil || meta[1] != record[1] {
		t.Fatalf("pr-meta reads the repair as %q and record as %q", meta, record)
	}
	for name, tt := range map[string]struct{ result, outcome, second, want string }{
		"no repair ran":                    {"skipped", "", "", ""},
		"every gate then passed":           {"success", "resolved", "none", "resolved"},
		"a gate still fails":               {"success", "resolved", "test", "rejected"},
		"the second check never finished":  {"success", "resolved", "", "rejected"},
		"the second check itself broke":    {"success", "resolved", "check", "rejected"},
		"the repair wrote no bundle":       {"success", "failed", "", "failed"},
		"the repair job reported nothing":  {"success", "", "", "failed"},
		"the repair job broke or was shut": {"failure", "", "", "failed"},
		"the repair was cancelled":         {"cancelled", "", "", ""},
	} {
		got := githubValue(t, meta[1], map[string]string{"needs.gate-repair.result": tt.result,
			"needs.gate-repair.outputs.outcome": tt.outcome, "needs.check-repaired.outputs.failed_gate": tt.second})
		if got != tt.want {
			t.Errorf("%s: the repair ended %q, want %q", name, got, tt.want)
		}
	}
	if n := strings.Count(workflowJob(t, "run.yml", "record"), `-gate-repair "$GATE_REPAIR" -gate-repair-s "$GATE_REPAIR_S"`); n != 2 {
		t.Errorf("record passes the gate repair in %d of its 2 calls", n)
	}
	for job, wants := range map[string][]string{
		"pr-meta": {"    needs: [ticket, model, check, gate-repair, check-repaired]\n    if: ${{ !cancelled() && ", `          -gate-repair "$GATE_REPAIR"` + "\n"},
		"record": {"    needs: [ticket, model, check, gate-repair, check-repaired, pr-meta, rebase-repair, pr]\n    if: always() && ",
			"      GATE_REPAIR_S: ${{ needs.gate-repair.outputs.duration_s || '0' }}\n", `          -gate-repair "$GATE_REPAIR" -gate-repair-s "$GATE_REPAIR_S"` + "\n"},
	} {
		for _, want := range wants {
			if !strings.Contains(workflowJob(t, "run.yml", job), want) {
				t.Errorf("run.yml's %s job lacks %q", job, want)
			}
		}
	}
}

// Only the first check can start a repair, and only for a gate it named; an error deciding, or
// uploading what the gate printed, starts none and leaves the check's own report alone.
func TestTheCheckAsksForARepairOnlyWithTheGatesOutputUploaded(t *testing.T) {
	job := workflowJob(t, "check.yml", "gates")
	for marker, wants := range map[string][]string{
		"      - id: repairable\n": {
			"        if: inputs.summary != '' && (steps.configured.outputs.failed_gate || steps.gate.outputs.failed_gate || 'none') != 'none'\n",
			"        continue-on-error: true\n", "          SUMMARY: ${{ inputs.summary }}\n"},
		"      - id: output\n": {"        if: steps.repairable.outputs.gate != ''\n", "        continue-on-error: true\n", "          name: gate-output\n"},
	} {
		for _, want := range wants {
			if step := stepText(t, job, marker); !strings.Contains(step, want) {
				t.Errorf("the step %q lacks %q", marker, want)
			}
		}
	}
	if want := "      repair_gate: ${{ steps.output.outcome == 'success' && steps.repairable.outputs.gate || '' }}\n"; !strings.Contains(job, want) {
		t.Errorf("the check job lacks %q", want)
	}
	if !strings.Contains(job, "    defaults:\n      run:\n") || !strings.Contains(job, "        shell: bash\n") {
		t.Error("a gate piped to its log passes whatever it returned")
	}
	out := filepath.Join(t.TempDir(), "args")
	temp := t.TempDir()
	writeTestFile(t, filepath.Join(temp, "runner"), "#!/bin/bash\nprintf '%s\\n' \"$@\" > \"$ARGS\"\n")
	if err := os.Chmod(filepath.Join(temp, "runner"), 0o700); err != nil {
		t.Fatal(err)
	}
	mustRun(t, temp, stepScript(t, "check.yml", "gates", "      - id: repairable\n"),
		"RUNNER_TEMP="+temp, "ARGS="+out, "GATE=vet", "SUMMARY={}", "BRANCH=b", "GITHUB_SHA=s")
	want := fmt.Sprintf("check-repairable\n-failed-gate\nvet\n-gate-log\n%[1]s/vet.log\n-summary\n{}\n-base\ns\n-branch\nb\n-out\n%[1]s/gate-output.txt\n", temp)
	if got := stepOutput(t, out); got != want {
		t.Errorf("the step runs\n%s\nwant\n%s", got, want)
	}
}

// Each fixed gate leaves what it printed under its own gate name and still fails.
func TestTheFixedGatesLeaveWhatTheyPrinted(t *testing.T) {
	for id, gate := range map[string]string{"gofmt": "gofmt", "vet": "vet", "lint": "golangci-lint", "test": "test"} {
		step := stepText(t, workflowJob(t, "check.yml", "gates"), "      - id: "+id+"\n")
		_, script, _ := strings.Cut(step, "        run: ")
		temp, fakes := t.TempDir(), t.TempDir()
		for _, tool := range []string{"gofmt", "go", "golangci-lint"} {
			writeTestFile(t, filepath.Join(fakes, tool), "#!/bin/bash\necho broken\nexit 1\n")
			if err := os.Chmod(filepath.Join(fakes, tool), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		if out, err := runIn(t, temp, "set -o pipefail\n"+script, fakes, "RUNNER_TEMP="+temp); err == nil || out != "broken\n" {
			t.Errorf("the %s step printed %q with err %v, want it failed", id, out, err)
		}
		if got := stepOutput(t, filepath.Join(temp, gate+".log")); got != "broken\n" {
			t.Errorf("%s.log holds %q", gate, got)
		}
	}
}

// What a gate printed comes from code the model wrote: it reaches the runner as one argument, with
// nothing in it run, and only a gate repair passes it.
func TestTheRepairPassesTheGatesOutputAsOneArgument(t *testing.T) {
	repair := workflowJob(t, "rebase-repair.yml", "repair")
	script := stepScript(t, "rebase-repair.yml", "repair", "      - id: repair\n")
	if strings.Contains(script, "${{") {
		t.Error("the repair's script is written with an expression in it")
	}
	temp, args := t.TempDir(), filepath.Join(t.TempDir(), "args")
	writeTestFile(t, filepath.Join(temp, "runner"), "#!/bin/bash\nprintf '[%s]' \"$@\" > \"$ARGS\"\n")
	if err := os.Chmod(filepath.Join(temp, "runner"), 0o700); err != nil {
		t.Fatal(err)
	}
	const hostile = "a \" $(touch owned) `touch owned`\n' -branch main"
	writeTestFile(t, filepath.Join(temp, "gate-output.txt"), hostile)
	for gate, want := range map[string]string{
		"test": "[-remote][.][-base][HEAD][-gate][test][-gate-output][" + hostile + "][-out]",
		"":     "[-remote][" + temp + "/main.bundle][-base][refs/remotes/origin/main][-out]",
	} {
		mustRun(t, temp, script, "RUNNER_TEMP="+temp, "ARGS="+args, "GATE="+gate, "BRANCH=b", "MODEL=m", "AGENT_IMAGE=a", "CHECKS_IMAGE=c", "AGENT_EGRESS=on")
		if got := stepOutput(t, args); !strings.Contains(got, want) {
			t.Errorf("with gate %q the runner gets %s\nwant %s", gate, got, want)
		}
	}
	if _, err := os.Stat(filepath.Join(temp, "owned")); err == nil {
		t.Error("the gate's output ran as a command")
	}
	for _, want := range []string{
		"      - if: inputs.gate == ''\n        uses: actions/download-artifact@",
		"      - if: inputs.gate != ''\n        uses: actions/download-artifact@",
		"          name: gate-output\n",
		"          name: ${{ inputs.bundle }}\n",
		"          GATE: ${{ inputs.gate }}\n",
		"          path: ${{ inputs.gate != '' && format('{0}/wingman.bundle', runner.temp) || steps.repair.outputs.bundle }}\n",
	} {
		if !strings.Contains(repair, want) {
			t.Errorf("the repair job lacks %q", want)
		}
	}
}
