package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alvintoh/forge-wingman/internal/runner"
	"github.com/alvintoh/forge-wingman/internal/store"
)

const (
	addNeedsOwner    = "POST /repos/o/r/issues/7/labels"
	removeNeedsOwner = "DELETE /repos/o/r/issues/7/labels/" + needsOwnerLabel
)

// ownerPosted runs pr-review-post on the verdict file at verdictPath for f's
// pull request 7, returning the step outputs and the log.
func ownerPosted(t *testing.T, f *fakePulls, verdictPath string, extra ...string) (output, logs string) {
	t.Helper()
	getenv := f.start(t)
	var buf bytes.Buffer
	args := append([]string{"-pr", "7", "-reviewed-sha", headSHA, "-verdict", verdictPath, "-context-result", "success"}, extra...)
	if err := prReviewPostWith(context.Background(), slog.New(slog.NewTextHandler(&buf, nil)), getenv, switchedOn, recordNothing, args); err != nil {
		t.Fatal(err)
	}
	return readOutput(t, getenv), buf.String()
}

// onBranch is p with its head on ref.
func onBranch(p map[string]any, ref string) map[string]any {
	p["head"] = map[string]string{"sha": p["head"].(map[string]string)["sha"], "ref": ref}
	return p
}

// autoMergeRequested is p with auto-merge already requested on it.
func autoMergeRequested(p map[string]any) map[string]any {
	p["auto_merge"] = map[string]any{"merge_method": "squash"}
	return p
}

// A finding graded high on a run's pull request adds the needs-owner label and
// requests no merge, whether the general review or a specialist graded it, and
// a finding that names no grade counts as high. Findings graded med and low
// request the merge as before, and a pull request on another branch gets no
// label.
func TestPRReviewPostHoldsAHighFindingForTheOwner(t *testing.T) {
	for name, tt := range map[string]struct {
		v          runner.PRVerdict
		pull       map[string]any
		wantLabels []string
		wantMerge  string
	}{
		"a general finding graded high": {verdict("findings", "low: rename x\nhigh: the total is wrong", museModel),
			openPull("t", "", headSHA, autoMergeEligibleLabel), []string{addNeedsOwner}, "merge=false"},
		"a specialist's finding graded high": {withSpecialists(verdict("clean", "", museModel), reviewedBy("data", "high: rows are lost", 0.1)),
			openPull("t", "", headSHA, autoMergeEligibleLabel), []string{addNeedsOwner}, "merge=false"},
		"a front-end run's high finding": {verdict("findings", "high: the total is wrong", museModel),
			openPull("t", "", headSHA), []string{addNeedsOwner}, "merge=false"},
		"findings graded med and low": {withSpecialists(verdict("findings", "med: a test is missing\nlow: rename x", museModel), reviewedBy("data", "low: a comment", 0.1)),
			openPull("t", "", headSHA, autoMergeEligibleLabel), nil, "merge=true"},
		"another branch's high finding": {verdict("findings", "high: the total is wrong", museModel),
			onBranch(openPull("t", "", headSHA, autoMergeEligibleLabel), "feat/owner-work"), nil, "merge=false"},
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakePulls{pull: tt.pull}
			output, logs := ownerPosted(t, f, writeVerdict(t, tt.v))
			if strings.Join(f.labels, ",") != strings.Join(tt.wantLabels, ",") {
				t.Fatalf("label requests = %q, want %q", f.labels, tt.wantLabels)
			}
			if len(tt.wantLabels) > 0 && f.labelBodies[0] != `{"labels":["`+needsOwnerLabel+`"]}` {
				t.Fatalf("label body = %s, want the needs-owner label alone", f.labelBodies[0])
			}
			if !strings.Contains(output, tt.wantMerge+"\n") {
				t.Fatalf("output = %q, want %s", output, tt.wantMerge)
			}
			if len(tt.wantLabels) > 0 && (!strings.Contains(logs, "reason="+highFindingReason) || !strings.Contains(f.created[0], "a finding is graded high.")) {
				t.Fatalf("log = %q, comment = %q, want the high finding named as the hold", logs, f.created[0])
			}
		})
	}
}

// A finding that names no grade counts as high and holds the merge, and the
// cause is visible: the decline logs how many findings named no grade, and the
// comment says so when only those hold it. A graded high among them is named
// as one.
func TestPRReviewPostNamesAHoldFromUngradedFindings(t *testing.T) {
	for name, tt := range map[string]struct {
		findings     string
		wantWords    string
		wantUngraded string
	}{
		"only ungraded":          {"the total is wrong\nmed: a test", "a finding names no grade, which counts as high.", "ungraded=1"},
		"ungraded beside graded": {"the total is wrong\nhigh: rows are lost", "a finding is graded high.", "ungraded=1"},
		"graded alone":           {"high: rows are lost", "a finding is graded high.", "ungraded=0"},
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakePulls{pull: openPull("t", "", headSHA, autoMergeEligibleLabel)}
			output, logs := ownerPosted(t, f, writeVerdict(t, verdict("findings", tt.findings, museModel)))
			if strings.Join(f.labels, ",") != addNeedsOwner || !strings.Contains(output, "merge=false\n") {
				t.Fatalf("label requests = %q, output = %q, want the label added and no merge", f.labels, output)
			}
			if !strings.Contains(f.created[0], "waits for the owner: "+tt.wantWords) {
				t.Fatalf("comment = %q, want %q", f.created[0], tt.wantWords)
			}
			if !strings.Contains(logs, "msg=prReviewMergeDeclined") || !strings.Contains(logs, tt.wantUngraded) {
				t.Fatalf("log = %q, want the decline with %s", logs, tt.wantUngraded)
			}
		})
	}
}

// A review grading nothing high takes the needs-owner label off a pull request
// pr-meta marked eligible, at the reviewed head, and only when it carries it; a
// pull request without the eligible label, as a front-end one is, keeps it. A
// removal GitHub answers 404 has nothing left to remove.
func TestPRReviewPostTakesTheNeedsOwnerLabelOffAnEligiblePullRequest(t *testing.T) {
	med := verdict("findings", "med: a test is missing", museModel)
	for name, tt := range map[string]struct {
		v           runner.PRVerdict
		pull        map[string]any
		labelStatus int
		wantLabels  []string
		wantMerge   string
	}{
		"clean, with the label": {verdict("clean", "", museModel),
			openPull("t", "", headSHA, autoMergeEligibleLabel, needsOwnerLabel), 0, []string{removeNeedsOwner}, "merge=true"},
		"findings below high, with the label": {med,
			openPull("t", "", headSHA, autoMergeEligibleLabel, needsOwnerLabel), 0, []string{removeNeedsOwner}, "merge=true"},
		"without the label": {verdict("clean", "", museModel),
			openPull("t", "", headSHA, autoMergeEligibleLabel), 0, nil, "merge=true"},
		"front-end, with the label": {verdict("clean", "", museModel),
			openPull("t", "", headSHA, needsOwnerLabel), 0, nil, "merge=false"},
		"a removal answered 404": {verdict("clean", "", museModel),
			openPull("t", "", headSHA, autoMergeEligibleLabel, needsOwnerLabel), http.StatusNotFound, []string{removeNeedsOwner}, "merge=true"},
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakePulls{pull: tt.pull, labelStatus: tt.labelStatus}
			output, logs := ownerPosted(t, f, writeVerdict(t, tt.v))
			if strings.Join(f.labels, ",") != strings.Join(tt.wantLabels, ",") {
				t.Fatalf("label requests = %q, want %q", f.labels, tt.wantLabels)
			}
			if !strings.Contains(output, tt.wantMerge+"\n") {
				t.Fatalf("output = %q, want %s", output, tt.wantMerge)
			}
			if strings.Contains(logs, "needsOwnerLabelFailed") {
				t.Fatalf("log = %q, want no failed label request", logs)
			}
		})
	}
}

// A review of a head the pull request has moved past, or one that returned no
// verdict or a verdict that could not be read, changes no label. It decides the
// merge as before, except that one that graded nothing requests no merge of a
// pull request still carrying the needs-owner label. A label request that fails
// for any other reason than a 404 on a removal requests no merge.
func TestPRReviewPostChangesNoLabelWithoutAGradedReviewOfTheHead(t *testing.T) {
	unreadable := func(t *testing.T) string {
		path := filepath.Join(t.TempDir(), "verdict.json")
		if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	highSpecialist := withSpecialists(noVerdict(attempted(museModel, runner.AttemptTimedOut)), reviewedBy("data", "high: rows are lost", 0.1))
	for name, tt := range map[string]struct {
		verdict     func(*testing.T) string
		pull        map[string]any
		labelStatus int
		wantLabels  []string
		wantMerge   string
		wantFailed  bool
	}{
		"a high finding on a moved head": {func(t *testing.T) string { return writeVerdict(t, verdict("findings", "high: x", museModel)) },
			openPull("t", "", movedSHA, autoMergeEligibleLabel, needsOwnerLabel), 0, nil, "merge=false", false},
		"a clean review of a moved head": {func(t *testing.T) string { return writeVerdict(t, verdict("clean", "", museModel)) },
			openPull("t", "", movedSHA, autoMergeEligibleLabel, needsOwnerLabel), 0, nil, "merge=false", false},
		"a review that timed out, with the label": {func(t *testing.T) string { return writeVerdict(t, highSpecialist) },
			openPull("t", "", headSHA, autoMergeEligibleLabel, needsOwnerLabel), 0, nil, "merge=false", false},
		"a verdict that could not be read, with the label": {unreadable,
			openPull("t", "", headSHA, autoMergeEligibleLabel, needsOwnerLabel), 0, nil, "merge=false", false},
		"a review that timed out, without the label": {func(t *testing.T) string { return writeVerdict(t, highSpecialist) },
			openPull("t", "", headSHA, autoMergeEligibleLabel), 0, nil, "merge=true", false},
		"a verdict that could not be read, without the label": {unreadable,
			openPull("t", "", headSHA, autoMergeEligibleLabel), 0, nil, "merge=true", false},
		"an add that fails": {func(t *testing.T) string { return writeVerdict(t, verdict("findings", "high: x", museModel)) },
			openPull("t", "", headSHA, autoMergeEligibleLabel), http.StatusInternalServerError, []string{addNeedsOwner}, "merge=false", true},
		"a removal that fails": {func(t *testing.T) string { return writeVerdict(t, verdict("clean", "", museModel)) },
			openPull("t", "", headSHA, autoMergeEligibleLabel, needsOwnerLabel), http.StatusForbidden, []string{removeNeedsOwner}, "merge=false", true},
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakePulls{pull: tt.pull, labelStatus: tt.labelStatus}
			output, logs := ownerPosted(t, f, tt.verdict(t))
			if strings.Join(f.labels, ",") != strings.Join(tt.wantLabels, ",") {
				t.Fatalf("label requests = %q, want %q", f.labels, tt.wantLabels)
			}
			if !strings.Contains(output, tt.wantMerge+"\n") {
				t.Fatalf("output = %q, want %s", output, tt.wantMerge)
			}
			if failed := strings.Contains(logs, "msg=needsOwnerLabelFailed"); failed != tt.wantFailed {
				t.Fatalf("log = %q, want needsOwnerLabelFailed logged %v", logs, tt.wantFailed)
			}
			if tt.wantFailed && !strings.Contains(logs, "reason="+labelFailedReason) {
				t.Fatalf("log = %q, want the failed label request named as the hold", logs)
			}
			if strings.HasSuffix(name, ", with the label") && (!strings.Contains(logs, "reason="+needsOwnerHeldReason) ||
				!strings.Contains(f.created[0], "it carries `"+needsOwnerLabel+"` and this review graded no findings")) {
				t.Fatalf("log = %q, comment = %q, want the label named as the hold", logs, f.created[0])
			}
		})
	}
}

// A finding graded high on a pull request whose auto-merge is already requested
// asks for the request to be withdrawn, even when the label request fails, and
// the comment says the request is to be withdrawn rather than that none was
// made; one with no request asks for nothing, and neither does a review below
// high.
func TestPRReviewPostWithdrawsAnAutoMergeRequestOnAHighFinding(t *testing.T) {
	high := verdict("findings", "high: the total is wrong", museModel)
	const (
		withdrawn  = "Auto-merge was already requested and is to be withdrawn, so this pull request waits for the owner: a finding is graded high."
		notAsked   = "Auto-merge is not requested, so this pull request waits for the owner: a finding is graded high."
		setToMerge = "This pull request is set to merge"
	)
	for name, tt := range map[string]struct {
		v           runner.PRVerdict
		pull        map[string]any
		labelStatus int
		want        string
		wantComment string
	}{
		"high, auto-merge requested":     {high, autoMergeRequested(openPull("t", "", headSHA, autoMergeEligibleLabel)), 0, "disable_auto_merge=true\n", withdrawn},
		"high, auto-merge not requested": {high, openPull("t", "", headSHA, autoMergeEligibleLabel), 0, "disable_auto_merge=\n", notAsked},
		"high, requested, label failed": {high, autoMergeRequested(openPull("t", "", headSHA, autoMergeEligibleLabel)), http.StatusInternalServerError,
			"disable_auto_merge=true\n", "Auto-merge was already requested and is to be withdrawn"},
		"med, auto-merge requested": {verdict("findings", "med: a test is missing", museModel),
			autoMergeRequested(openPull("t", "", headSHA, autoMergeEligibleLabel)), 0, "disable_auto_merge=\n", setToMerge},
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakePulls{pull: tt.pull, labelStatus: tt.labelStatus}
			output, _ := ownerPosted(t, f, writeVerdict(t, tt.v))
			if !strings.Contains(output, tt.want) {
				t.Fatalf("output = %q, want %q", output, tt.want)
			}
			if !strings.Contains(f.created[0], tt.wantComment) {
				t.Fatalf("comment = %q, want %q", f.created[0], tt.wantComment)
			}
		})
	}
}

// Settings that hold auto-merge withdraw a request already made on an eligible
// PR, so the comment is true; one on a PR without the label is left alone.
func TestPRReviewPostWithdrawsAnAutoMergeRequestTheSettingsHold(t *testing.T) {
	on := map[string]bool{"o/r": true}
	for name, tt := range map[string]struct {
		setting     store.AutoMergeSetting
		readErr     error
		label       string
		want        string
		unrequested bool
	}{
		"the repository's choice is off": {store.AutoMergeSetting{Enabled: true}, nil, autoMergeEligibleLabel, "disable_auto_merge=true\n", false},
		"the switch is off":              {store.AutoMergeSetting{Repositories: on}, nil, autoMergeEligibleLabel, "disable_auto_merge=true\n", false},
		"the settings are unread":        {store.AutoMergeSetting{}, errors.New("down"), autoMergeEligibleLabel, "disable_auto_merge=true\n", false},
		"both on":                        {store.AutoMergeSetting{Enabled: true, Repositories: on}, nil, autoMergeEligibleLabel, "disable_auto_merge=\n", false},
		"nothing requested":              {store.AutoMergeSetting{Enabled: true}, nil, autoMergeEligibleLabel, "disable_auto_merge=\n", true},
		"a request without the label":    {store.AutoMergeSetting{Enabled: true}, nil, "size:M", "disable_auto_merge=\n", false},
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakePulls{pull: openPull("t", "", headSHA, tt.label)}
			if !tt.unrequested {
				f.pull = autoMergeRequested(f.pull)
			}
			getenv := f.start(t)
			read := func(context.Context) (store.AutoMergeSetting, error) { return tt.setting, tt.readErr }
			args := []string{"-pr", "7", "-reviewed-sha", headSHA, "-verdict", writeVerdict(t, spentAllowance()), "-context-result", "success"}
			if err := prReviewPostWith(context.Background(), quietLogger(), getenv, read, recordNothing, args); err != nil {
				t.Fatal(err)
			}
			if got := readOutput(t, getenv); !strings.Contains(got, tt.want) {
				t.Fatalf("output = %q, want %q", got, tt.want)
			}
			if withdrawn := strings.Contains(f.created[0], "is to be withdrawn"); withdrawn != strings.Contains(tt.want, "true") {
				t.Fatalf("comment = %q, want it to match the output %q", f.created[0], tt.want)
			}
		})
	}
}
