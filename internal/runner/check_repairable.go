package runner

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
)

// gateTimedOut matches what a gate stopped on a time limit prints: the checks
// runner's own words for a gate or a package fetch, and go test's.
var gateTimedOut = regexp.MustCompile(`(?m)^[a-z0-9 :-]+ stopped after [0-9a-z.]+: |^panic: test timed out after `)

// CheckRepairableInput is a finished check: the failed_gate it reported and what
// that gate printed, the build's summary, and the checkout holding the starting
// commit Base and Branch.
type CheckRepairableInput struct {
	Reported string
	Output   string
	Summary  string
	Repo     string
	Base     string
	Branch   string
}

// CheckRepairable returns the gate a repair may be asked to fix and the end of
// what it printed, or an error saying why none may. Only a branch whose one
// problem is that gate qualifies: the gate ran, printed something and hit no time
// limit, which its next run would hit too; the build ended with that gate failing or
// would open its pull request ready, with no high finding open; its commit left
// nothing out; and neither the build nor the branch touched a workflow, the checks
// file, a protected path or a migration.
//
// It decides only whether an agent's time is spent. The gates run again on what a
// repair writes, and pr-meta judges that branch as it does any other.
func CheckRepairable(ctx context.Context, in CheckRepairableInput) (gate, output string, err error) {
	gate = FailedGate(in.Reported)
	output = strings.ToValidUTF8(printableTail(in.Output, checkFeedbackLimit), "")
	switch {
	case gate == "" || gate == gateUnnamed:
		return "", "", errors.New("the check named no failing gate")
	case output == "":
		return "", "", errors.New("the gate printed nothing")
	case gateTimedOut.MatchString(in.Output):
		return "", "", errors.New("the gate ran out of time")
	}
	sum, err := decodeSummary(in.Summary)
	switch {
	case err != nil:
		return "", "", err
	case sum.StopReason != "" || (!sum.Ready && !sum.FindingsOnly && !sum.NeedsOwner && !sum.ChecksFailed):
		return "", "", errors.New("the build did not end ready")
	case sum.ReviewFindingsOpenByGrade.High > 0:
		return "", "", errors.New("the review left a high finding open")
	case len(sum.WorkflowChanges) > 0 || sum.WorkflowFilesOmitted > 0:
		return "", "", errors.New("the build's workflow changes were dropped")
	}
	bin, err := exec.LookPath("git")
	if err != nil {
		return "", "", fmt.Errorf("finding git: %w", err)
	}
	changed, err := branchFiles(ctx, bin, in.Repo, in.Base, "refs/heads/"+in.Branch)
	if err != nil {
		return "", "", err
	}
	checks, err := loadChecksConfig(ctx, in.Repo, in.Base)
	switch {
	case err != nil:
		return "", "", err
	case ChangesChecksConfig(changed) || touchesPath(changed, workflowsDir) || len(checks.ProtectedChanged(changed)) > 0:
		return "", "", errors.New("the branch changes a workflow, the checks file, a protected path or a migration")
	}
	return gate, output, nil
}

// GateRepairNote is the PR body's lines saying a repair of gate ran and how it
// ended, none when none ran. A resolved one says no review has read the fix, and,
// where the build ended with its checks failing, that no review ran before opening.
func GateRepairNote(o RebaseRepairOutcome, gate string, checksFailed bool) []string {
	if !o.Valid() {
		return nil
	}
	note := []string{"", "**Gate repair:** the " + codeSpan(FailedGate(gate)) + " gate failed on the finished branch; "}
	if o != RebaseRepairResolved {
		note[1] += "an agent tried to fix it and could not, so this branch is as the build left it"
		return note
	}
	note[1] += "an agent fixed it and every gate then passed. No review has read that fix, so this pull request cannot merge itself until one gives a verdict"
	if checksFailed {
		note = append(note, "", "**Not reviewed before opening:** the build stopped with a gate failing, so the review that comes before opening did not run")
	}
	return note
}
