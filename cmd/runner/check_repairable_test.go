package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alvintoh/forge-wingman/internal/runner"
)

// checkRepairableRun runs check-repairable on a red build whose gate log is what
// check-gates left, and returns what it wrote.
func checkRepairableRun(t *testing.T, gate, summary, printed string) (outputs, gateOutput string) {
	t.Helper()
	repo, branch := checkGatesTestRepo(t, "")
	base := strings.TrimSpace(cmdGit(t, repo, "rev-parse", "HEAD"))
	t.Chdir(repo)
	dir := t.TempDir()
	writeGateLog(quietLogger(), dir, runner.CheckGatesResult{FailedGate: "test", Output: printed})
	out := filepath.Join(dir, "gate-output.txt")
	err := run(context.Background(), quietLogger(),
		[]string{"check-repairable", "-failed-gate", gate, "-gate-log", filepath.Join(dir, gate+".log"), "-summary", summary, "-base", base, "-branch", branch, "-out", out},
		outputOnly(filepath.Join(dir, "outputs")))
	if err != nil {
		t.Fatal(err)
	}
	return stepOutput(t, filepath.Join(dir, "outputs")), stepOutput(t, out)
}

func TestCheckRepairableNamesTheGateAndItsOutput(t *testing.T) {
	if outputs, printed := checkRepairableRun(t, "test", `{"needs_owner":true}`, "--- FAIL: TestX\n"); outputs != "gate=test\n" || printed != "--- FAIL: TestX" {
		t.Fatalf("outputs %q, gate output %q; want the test gate and what it printed", outputs, printed)
	}
}

func TestCheckRepairableTakesABuildWhoseOwnChecksNeverPassed(t *testing.T) {
	if outputs, _ := checkRepairableRun(t, "test", `{"checks_failed":true}`, "--- FAIL: TestX\n"); outputs != "gate=test\n" {
		t.Fatalf("outputs %q, want the test gate", outputs)
	}
}

func TestCheckRepairableWritesNothingForAGateNoRepairMayFix(t *testing.T) {
	for name, tt := range map[string]struct{ gate, summary, printed string }{
		"a build that did not end ready": {"test", "{}", "--- FAIL: TestX\n"},
		"a gate with no log":             {"vet", `{"needs_owner":true}`, "--- FAIL: TestX\n"},
		"a gate that printed nothing":    {"test", `{"needs_owner":true}`, ""},
	} {
		t.Run(name, func(t *testing.T) {
			if outputs, printed := checkRepairableRun(t, tt.gate, tt.summary, tt.printed); outputs != "" || printed != "" {
				t.Fatalf("outputs %q, gate output %q; want neither", outputs, printed)
			}
		})
	}
}

func TestCheckRepairableRefusesAnIncompleteInvocation(t *testing.T) {
	full := []string{"-base", "b", "-branch", "x", "-out", "o"}
	for name, tt := range map[string]struct {
		output string
		args   []string
	}{
		"no base": {"o", full[2:]}, "no out": {"o", full[:4]}, "no branch": {"o", append(full[:2:2], full[4:]...)}, "no GITHUB_OUTPUT": {"", full},
	} {
		if err := checkRepairable(context.Background(), quietLogger(), env{output: tt.output}, tt.args); err == nil || !strings.Contains(err.Error(), "check-repairable needs") {
			t.Errorf("%s: err = %v, want it refused", name, err)
		}
	}
	if _, err := os.Stat("o"); err == nil {
		t.Error("a refused invocation wrote a file")
	}
}
