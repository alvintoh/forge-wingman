package runner

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestCheckRepairable(t *testing.T) {
	const checks = `{"gates":[{"name":"test","argv":["true"]}],"protected":["secure"]}`
	type fixture struct {
		in    *CheckRepairableInput
		sum   *Summary
		file  string
		start string
	}
	for name, tt := range map[string]struct {
		edit func(*fixture)
		want string
	}{
		"red for the owner":                   {func(*fixture) {}, ""},
		"red only in the check job":           {func(f *fixture) { f.sum.NeedsOwner, f.sum.Ready = false, true }, ""},
		"red before any review":               {func(f *fixture) { f.sum.NeedsOwner, f.sum.ChecksFailed = false, true }, ""},
		"a finding below high left open":      {func(f *fixture) { f.sum.ReviewFindingsOpen, f.sum.ReviewFindingsOpenByGrade.Med = 1, 1 }, ""},
		"a checks file and no protected path": {func(f *fixture) { f.start = checks }, ""},

		"every gate passed":               {func(f *fixture) { f.in.Reported = "none" }, "no failing gate"},
		"no gate was reported":            {func(f *fixture) { f.in.Reported = "" }, "no failing gate"},
		"the check stopped before a gate": {func(f *fixture) { f.in.Reported = "unfinished" }, "no failing gate"},
		"the check itself broke":          {func(f *fixture) { f.in.Reported = "check" }, "no failing gate"},
		"a report that is no gate name":   {func(f *fixture) { f.in.Reported = "te st; rm" }, "no failing gate"},
		"nothing printed":                 {func(f *fixture) { f.in.Output = "\x00 \n" }, "printed nothing"},
		"a gate stopped on its limit":     {func(f *fixture) { f.in.Output = "npm test stopped after 10m0s: the gate limit ran out\nok a\n" }, "ran out of time"},
		"a fetch note before that":        {func(f *fixture) { f.in.Output = "fetched\ntest stopped after 10m0s: over\n" }, "ran out of time"},
		"go test's own limit, far from the end": {func(f *fixture) {
			f.in.Output = "panic: test timed out after 20m0s\n" + strings.Repeat("goroutine\n", checkFeedbackLimit)
		}, "ran out of time"},
		"no summary":                          {func(f *fixture) { f.in.Summary = "" }, "summary"},
		"a summary that is not JSON":          {func(f *fixture) { f.in.Summary = "{" }, "summary"},
		"a build that stopped":                {func(f *fixture) { f.sum.StopReason = StopRebaseConflict }, "did not end ready"},
		"a review that errored":               {func(f *fixture) { f.sum.NeedsOwner = false }, "did not end ready"},
		"a high finding left open":            {func(f *fixture) { f.sum.ReviewFindingsOpen, f.sum.ReviewFindingsOpenByGrade.High = 1, 1 }, "high finding"},
		"an open finding with no grade":       {func(f *fixture) { f.sum.ReviewFindingsOpen = 1 }, "high finding"},
		"a workflow change dropped":           {func(f *fixture) { f.sum.WorkflowChanges = []WorkflowChange{{}} }, "workflow changes"},
		"more workflow files than it lists":   {func(f *fixture) { f.sum.WorkflowFilesOmitted = 1 }, "workflow changes"},
		"the branch changes a workflow":       {func(f *fixture) { f.file = ".github/workflows/ci.yml" }, "changes a workflow"},
		"the branch changes the checks":       {func(f *fixture) { f.file = ChecksConfigPath }, "changes a workflow"},
		"the branch changes a protected path": {func(f *fixture) { f.start, f.file = checks, "secure/key.go" }, "changes a workflow"},
		"a checks file that cannot be read":   {func(f *fixture) { f.start = "{" }, "checks"},
		"a branch that is not there":          {func(f *fixture) { f.in.Branch = "wingman/gone" }, "diffing"},
	} {
		t.Run(name, func(t *testing.T) {
			f := fixture{in: &CheckRepairableInput{Reported: "test", Output: "--- FAIL: TestX\n", Summary: "sum"}, sum: &Summary{NeedsOwner: true}, file: "a.go"}
			tt.edit(&f)
			repo := initRepo(t)
			if f.start != "" {
				commitChecksFile(t, repo, f.start)
			}
			f.in.Repo, f.in.Base = repo, strings.TrimSpace(mustGit(t, repo, "rev-parse", "HEAD"))
			mustGit(t, repo, "checkout", "-q", "-b", "wingman/x")
			writeRepoFile(t, repo, f.file, "changed\n")
			mustGit(t, repo, "add", ".")
			mustGit(t, repo, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "branch")
			if f.in.Branch == "" {
				f.in.Branch = "wingman/x"
			}
			if f.in.Summary == "sum" {
				raw, err := json.Marshal(f.sum)
				if err != nil {
					t.Fatal(err)
				}
				f.in.Summary = string(raw)
			}
			gate, output, err := CheckRepairable(t.Context(), *f.in)
			if tt.want == "" {
				if err != nil || gate != "test" || output != "--- FAIL: TestX" {
					t.Fatalf("CheckRepairable = %q, %q, %v; want the test gate and its output", gate, output, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) || gate != "" || output != "" {
				t.Fatalf("CheckRepairable = %q, %q, %v; want it refused naming %q", gate, output, err, tt.want)
			}
		})
	}
}

// The output becomes one command-line argument, which Linux caps at 128 KiB.
func TestCheckRepairableKeepsTheEndOfALongOutput(t *testing.T) {
	repo, base, branch, _ := checkGatesBranchRepo(t, "")
	raw, err := json.Marshal(Summary{Ready: true})
	if err != nil {
		t.Fatal(err)
	}
	_, output, err := CheckRepairable(t.Context(), CheckRepairableInput{Reported: "test", Summary: string(raw), Repo: repo, Base: base, Branch: branch,
		Output: strings.Repeat("é", checkFeedbackLimit) + "\x1b[31mend"})
	if err != nil || len(output) > checkFeedbackLimit || !strings.HasSuffix(output, "é[31mend") || strings.ContainsRune(output, '\uFFFD') {
		t.Fatalf("output is %d bytes ending %q, err %v", len(output), output[max(0, len(output)-12):], err)
	}
}

func TestGateRepairNote(t *testing.T) {
	for outcome, want := range map[RebaseRepairOutcome]string{
		RebaseRepairResolved: "every gate then passed",
		RebaseRepairRejected: "could not",
		RebaseRepairFailed:   "could not",
	} {
		for _, checksFailed := range []bool{false, true} {
			got := strings.Join(GateRepairNote(outcome, "test", checksFailed), "\n")
			if !strings.Contains(got, "**Gate repair:** the `test` gate") || !strings.Contains(got, want) {
				t.Errorf("GateRepairNote(%s) = %q, want it naming the gate and %q", outcome, got, want)
			}
			if resolved := outcome == RebaseRepairResolved; strings.Contains(got, "No review has read") != resolved ||
				strings.Contains(got, "**Not reviewed before opening:**") != (resolved && checksFailed) {
				t.Errorf("GateRepairNote(%s, checks failed %v) = %q, want it to say what no review read", outcome, checksFailed, got)
			}
		}
	}
	for _, none := range []RebaseRepairOutcome{"", "green"} {
		if got := GateRepairNote(none, "test", true); got != nil {
			t.Errorf("GateRepairNote(%q) = %q, want none", none, got)
		}
	}
}
