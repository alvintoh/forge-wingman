package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
	"github.com/alvintoh/forge-wingman/internal/runner"
	"github.com/alvintoh/forge-wingman/internal/store"
)

// prRecord is a run record as pr-meta reads it: the ticket, and none of the
// build's fields, which only the record job writes after the PR opens.
var prRecord = runner.Record{TicketID: "ABC-1", TicketTitle: "[BE] Add the widget", Size: "M", SizedBy: "test", TicketBody: "Add it."}

func prTemplate(t *testing.T) string {
	b, err := os.ReadFile(filepath.Join("..", "..", runner.DefaultPRTemplate))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func encodedSummary(t *testing.T, attemptID string, now time.Time, edits ...func(*runner.Summary)) string {
	tk := prRecord.Ticket()
	sum := runner.Summary{
		Outcome: runner.OutcomeBuilt,
		Phase:   runner.PhaseCommit,
		Steps: []runner.Step{{Phase: runner.PhaseBuild, Round: 1, Model: "opencode-go/x",
			CompletionsObject: "completions/" + attemptID + "-build-1.jsonl", At: now.Add(-30 * time.Minute)}},
		EditedFiles:   []string{"widget.go", "extra.go"},
		Branch:        runner.BranchName(tk.BranchSegment(), attemptID),
		CommitSubject: "feat(runner): ABC-1 add the widget",
		PRSummary:     "Adds the widget the runner needs.",
		StartedAt:     now.Add(-time.Hour),
	}
	for _, edit := range edits {
		edit(&sum)
	}
	raw, err := sum.Encode()
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestAutoMerge(t *testing.T) {
	hold := autoMergeHold{Reason: runner.WaitEscapedPR, Detail: "octo/scratch#341 was reverted"}
	findingsOnly := func(s *runner.Summary) {
		s.Ready, s.FindingsOnly, s.ReviewFindingsOpen = false, true, 1
	}
	for _, tt := range []struct {
		name, size, failedGate string
		edit                   func(*runner.Summary)
		check                  prCheck
		hold                   autoMergeHold
		want                   bool
	}{
		{"a ready M run requests it", "M", "", nil, prCheck{Planned: true}, autoMergeHold{}, true},
		{"an unplanned S run requests it", "S", "", nil, prCheck{}, autoMergeHold{}, true},
		{"a run with no recorded plan does not", "M", "", nil, prCheck{}, autoMergeHold{}, false},
		{"a summary-only plan does not", "M", "", nil, prCheck{Planned: true, UnrecordedPlan: true}, autoMergeHold{}, false},
		{"an S run with a summary-only plan does", "S", "", nil, prCheck{Planned: true, UnrecordedPlan: true}, autoMergeHold{}, true},
		{"an unplanned L run does not", "L", "", nil, prCheck{}, autoMergeHold{}, false},
		{"a summary-only L plan does not", "L", "", nil, prCheck{Planned: true, UnrecordedPlan: true}, autoMergeHold{}, false},
		{"an L run requests it", "L", "", nil, prCheck{Planned: true}, autoMergeHold{}, true},
		{"a findings-only run requests it", "M", "", findingsOnly, prCheck{Planned: true}, autoMergeHold{}, true},
		{"a draft does not", "M", "", func(s *runner.Summary) { s.Ready = false }, prCheck{Planned: true}, autoMergeHold{}, false},
		{"an out-of-plan edit requests it", "M", "", nil, prCheck{Planned: true, OutOfPlan: []string{"x.go"}}, autoMergeHold{}, true},
		{"a concurrent run's plan does not hold it", "S", "", nil, prCheck{Planned: true, Overlap: "M-2"}, autoMergeHold{}, true},
		{"an unread bundle does not", "M", "", nil, prCheck{Planned: true, Unread: true}, autoMergeHold{}, false},
		{"front-end paths do not", "M", "", nil, prCheck{Planned: true, FrontEnd: []string{"web/"}}, autoMergeHold{}, false},
		{"the front-end label does not", "S", "", nil, prCheck{Planned: true, FrontEnd: []string{"area:fe"}}, autoMergeHold{}, false},
		{"a file under .github does not", "M", "", nil, prCheck{Planned: true, Protected: protectedChange(nil, nil, []string{".github/actions/x/action.yml"})}, autoMergeHold{}, false},
		{"a failed check gate does not", "M", "test", nil, prCheck{Planned: true}, autoMergeHold{}, false},
		{"a loop that ended red for the owner does not", "M", "", func(s *runner.Summary) { s.Ready, s.NeedsOwner = false, true }, prCheck{Planned: true}, autoMergeHold{}, false},
		{"an unconfirmed provisional decision does not", "M", "", nil, prCheck{Planned: true, Provisional: []runner.Provisional{{Question: "Q?", Choice: "A"}}}, autoMergeHold{}, false},
		{"unreadable provisional decisions do not", "M", "", nil, prCheck{Planned: true, ProvisionalUnread: true}, autoMergeHold{}, false},
		{"a confirmed provisional decision does", "M", "", nil, prCheck{Planned: true, Provisional: []runner.Provisional{{Question: "Q?", Choice: "A", Confirmed: true}}}, autoMergeHold{}, true},
		{"an auto-merge hold does not", "S", "", nil, prCheck{Planned: true}, hold, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sum := runner.Summary{Outcome: runner.OutcomeBuilt, Ready: true}
			if tt.edit != nil {
				tt.edit(&sum)
			}
			tk := prRecord.Ticket()
			tk.Size = tt.size
			if got := autoMerge(true, tk, sum, tt.failedGate, tt.check, tt.hold); got != tt.want {
				t.Fatalf("autoMerge = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestAutoMergeNeedsTheSwitchOn(t *testing.T) {
	sum := runner.Summary{Outcome: runner.OutcomeBuilt, Ready: true}
	clear := prRecord.Ticket()
	if autoMerge(false, clear, sum, "", prCheck{Planned: true}, autoMergeHold{}) {
		t.Error("switch off: autoMerge = true, want false for a run nothing else holds back")
	}
	if !autoMerge(true, clear, sum, "", prCheck{Planned: true}, autoMergeHold{}) {
		t.Error("switch on: autoMerge = false, want true")
	}
}

// TestPRMetaNeverHoldsAPRForItsOpenFindingsOrItsSize holds that a run held back
// by its open findings alone — a ticket finding included — opens ready, requests
// auto-merge and gets fix rounds, and that a size-L run is decided the same.
func TestPRMetaNeverHoldsAPRForItsOpenFindingsOrItsSize(t *testing.T) {
	for _, tt := range []struct {
		name, size string
		sum        runner.Summary
	}{
		{"one open finding", "M", runner.Summary{FindingsOnly: true, ReviewFindingsOpen: 1}},
		{"a ticket finding", "M", runner.Summary{FindingsOnly: true, ReviewFindingsOpen: 1, ReviewFindings: []runner.ReviewFinding{{Finding: "ticket: AC2 is wrong", Resolution: "no reading stated"}}}},
		{"a size-L run", "L", runner.Summary{Ready: true}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tk := prRecord.Ticket()
			tk.Size = tt.size
			check := prCheck{Planned: true}
			if draftPR(tt.sum, check) {
				t.Fatal("draftPR = true, want false: nothing holds this PR but what a ready run carries")
			}
			if !autoMerge(true, tk, tt.sum, "", check, autoMergeHold{}) {
				t.Fatal("autoMerge = false, want true: the PR merges itself")
			}
			if !fixRoundsEligible(tk, tt.sum, "", check) {
				t.Fatal("fixRoundsEligible = false, want true: the PR is fixed like any other")
			}
		})
	}
}

// TestASampledRunIsDecidedLikeAnyOther drives the decision with a run id the
// sample selects, so a sample hold put back anywhere in it turns this red: the
// PR opens ready, merges itself and gets fix rounds like any other.
func TestASampledRunIsDecidedLikeAnyOther(t *testing.T) {
	const sampled = "run-0"
	if !runner.Sampled(sampled) {
		t.Fatalf("Sampled(%q) = false, want the run the sample selects", sampled)
	}
	window := make([]dispatcher.Sample, dispatcher.TrailingPRs)
	for i := range window {
		window[i] = dispatcher.Sample{Rewrite: dispatcher.Rewrite{AgentLines: 100}, MergedBy: "alvintoh"}
	}
	on := &fakeAutoMergeSwitchStore{setting: store.AutoMergeSetting{Enabled: true, Repositories: map[string]bool{"octo/scratch": true}}}
	sum := runner.Summary{Outcome: runner.OutcomeBuilt, Ready: true}
	tk := prRecord.Ticket()
	check := prCheck{Planned: true}
	verdict := decideAutoMerge(context.Background(), slog.New(slog.NewTextHandler(io.Discard, nil)), sampled, "octo/scratch",
		on, fakeRecentRewrites{samples: window}, tk, sum, "", check)
	if !verdict.Merge || verdict.WaitReason != "" {
		t.Fatalf("verdict = %+v, want a sampled run's PR to merge itself with no wait reason", verdict)
	}
	if draftPR(sum, check) {
		t.Fatal("draftPR = true for a ready sampled run, want false")
	}
	if !fixRoundsEligible(tk, sum, "", check) {
		t.Fatal("fixRoundsEligible = false for a sampled run, want true")
	}
}

// TestTheSampleIsReportedAndHoldsNothing: a sampled run logs sampled=true, and
// its verdict and step outputs, which the PR's labels follow, are those of the
// same run outside the sample.
func TestTheSampleIsReportedAndHoldsNothing(t *testing.T) {
	const sampled = "run-0"
	unsampled := "run-1"
	for i := 2; runner.Sampled(unsampled); i++ {
		unsampled = fmt.Sprintf("run-%d", i)
	}
	if !runner.Sampled(sampled) {
		t.Fatalf("Sampled(%q) = false, want the run the sample selects", sampled)
	}
	on := &fakeAutoMergeSwitchStore{setting: store.AutoMergeSetting{Enabled: true, Repositories: map[string]bool{"octo/scratch": true}}}
	sum := runner.Summary{Outcome: runner.OutcomeBuilt, Ready: true, ReviewFindingsOpen: 2}
	tk := prRecord.Ticket()
	check := prCheck{Planned: true}
	decide := func(runID string) (autoMergeVerdict, map[string]string, string) {
		var logs bytes.Buffer
		v := decideAutoMerge(context.Background(), quietLogger(), runID, "octo/scratch", on, fakeRecentRewrites{}, tk, sum, "", check)
		slog.New(slog.NewTextHandler(&logs, nil)).Info("autoMergeDecided", autoMergeDecidedAttrs(v, runID, false, check)...)
		return v, prOutputs("t", tk, sum, "", v.Merge, false, check), logs.String()
	}
	gotV, gotOut, gotLog := decide(sampled)
	wantV, wantOut, _ := decide(unsampled)
	if !reflect.DeepEqual(gotV, wantV) || gotV.Hold.present() {
		t.Fatalf("sampled verdict = %+v, want %+v with no hold", gotV, wantV)
	}
	if !reflect.DeepEqual(gotOut, wantOut) {
		t.Fatalf("sampled outputs = %v, want %v", gotOut, wantOut)
	}
	if !strings.Contains(gotLog, "sampled=true") {
		t.Fatalf("log = %q, want sampled=true", gotLog)
	}
}

func TestWaitReasonPutsTheReasonsThatBlockAMergeFirst(t *testing.T) {
	unconfirmed := []runner.Provisional{{Question: "Q?", Choice: "A"}}
	for _, tt := range []struct {
		name  string
		sum   runner.Summary
		check prCheck
		hold  runner.WaitReason
		want  runner.WaitReason
	}{
		{"nothing holds it", runner.Summary{Ready: true}, prCheck{Planned: true}, "", ""},
		{"a findings-only run names no reason", runner.Summary{FindingsOnly: true, ReviewFindingsOpen: 1}, prCheck{Planned: true}, "", ""},
		{"a decision hides every other reason", runner.Summary{}, prCheck{Planned: true, FrontEnd: []string{"web/"}, Provisional: unconfirmed}, "", runner.WaitUnconfirmedDecision},
		{"unread decisions count as unsettled", runner.Summary{Ready: true}, prCheck{Planned: true, ProvisionalUnread: true}, "", runner.WaitUnconfirmedDecision},
		{"a draft hides front-end", runner.Summary{}, prCheck{Planned: true, FrontEnd: []string{"web/"}}, "", runner.WaitDraft},
		{"an unread bundle makes a draft", runner.Summary{Ready: true}, prCheck{Planned: true, Unread: true}, "", runner.WaitDraft},
		{"front-end names the reason", runner.Summary{Ready: true}, prCheck{Planned: true, FrontEnd: []string{"web/"}}, "", runner.WaitFrontEnd},
		{"front-end hides the hold", runner.Summary{Ready: true}, prCheck{Planned: true, FrontEnd: []string{"web/"}}, runner.WaitEscapedPR, runner.WaitFrontEnd},
		{"the hold names what nothing else does", runner.Summary{Ready: true}, prCheck{}, runner.WaitEscapedPR, runner.WaitEscapedPR},
		{"an unplanned run has no named reason", runner.Summary{Ready: true}, prCheck{}, "", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := waitReason(tt.sum, tt.check, tt.hold); got != tt.want {
				t.Fatalf("waitReason = %q, want %q", got, tt.want)
			}
		})
	}
}

// fakeRecentRewrites returns the samples configured, or fails to read them.
type fakeRecentRewrites struct {
	samples []dispatcher.Sample
	err     error
	limit   *int
	reads   *int
}

func (f fakeRecentRewrites) Recent(_ context.Context, limit int) ([]dispatcher.Sample, error) {
	if f.limit != nil {
		*f.limit, *f.reads = limit, *f.reads+1
	}
	return f.samples, f.err
}

func TestAutoMergeRate(t *testing.T) {
	clean := make([]dispatcher.Sample, dispatcher.TrailingPRs)
	for i := range clean {
		clean[i] = dispatcher.Sample{Rewrite: dispatcher.Rewrite{AgentLines: 100}, MergedBy: "alvintoh"}
	}
	over := make([]dispatcher.Sample, dispatcher.TrailingPRs)
	for i := range over {
		over[i] = dispatcher.Sample{Rewrite: dispatcher.Rewrite{AgentLines: 100, OwnerLines: 30}, MergedBy: "alvintoh"}
	}
	// mixed is eighteen human merges with 30 owner lines each and twelve PRs
	// that merged themselves with none: 18.0% over the thirty.
	mixed := make([]dispatcher.Sample, dispatcher.TrailingPRs)
	for i := range mixed {
		mixed[i] = dispatcher.Sample{Rewrite: dispatcher.Rewrite{AgentLines: 100, OwnerLines: 30}, MergedBy: "alvintoh"}
		if i%5 == 1 || i%5 == 3 {
			mixed[i] = dispatcher.Sample{Rewrite: dispatcher.Rewrite{AgentLines: 100}, MergedBy: "wingman[bot]"}
		}
	}
	atGuideline := make([]dispatcher.Sample, dispatcher.TrailingPRs)
	for i := range atGuideline {
		atGuideline[i] = dispatcher.Sample{Rewrite: dispatcher.Rewrite{AgentLines: 100, OwnerLines: 20}, MergedBy: "alvintoh"}
	}
	for name, tt := range map[string]struct {
		store     fakeRecentRewrites
		want      bool
		reason    string
		wantWarn  bool
		wantReads int
	}{
		"thirty measured PRs under the guideline": {fakeRecentRewrites{samples: clean}, true, "on", false, 1},
		"exactly at the guideline":                {fakeRecentRewrites{samples: atGuideline}, true, "on", false, 1},
		"a rate above the guideline":              {fakeRecentRewrites{samples: over}, false, "above-guideline", false, 1},
		"self-merged PRs count in the window":     {fakeRecentRewrites{samples: mixed}, true, "on", false, 1},
		"too few measured PRs":                    {fakeRecentRewrites{samples: clean[:3]}, false, "too-few-measured", false, 1},
		"an unreadable read":                      {fakeRecentRewrites{samples: clean, err: errors.New("firestore is unreachable")}, false, "evidence-unread", true, 1},
	} {
		t.Run(name, func(t *testing.T) {
			var logs strings.Builder
			var reads, limit int
			tt.store.reads, tt.store.limit = &reads, &limit
			got := autoMergeRate(context.Background(), slog.New(slog.NewTextHandler(&logs, nil)), "run-abc-12", tt.store)
			if got.WithinGuideline != tt.want || got.Reason != tt.reason || strings.Contains(logs.String(), "msg=autoMergeEvidenceUnread") != tt.wantWarn || reads != tt.wantReads {
				t.Fatalf("decision = %+v, log %q, reads %d, want within the guideline = %v, reason %q, warned = %v, reads %d", got, logs.String(), reads, tt.want, tt.reason, tt.wantWarn, tt.wantReads)
			}
			if reads > 0 && limit != dispatcher.TrailingPRs {
				t.Fatalf("Recent limit = %d, want %d", limit, dispatcher.TrailingPRs)
			}
		})
	}
}

// TestAutoMergeIsDecidedByTheSwitchAndTheLatch asserts what has to hold for an
// eligible PR to be marked for auto-merge: the switch on and readable, and no
// escaped PR. The rewrite rate is read beside them and holds nothing, so every
// rate the window can report leaves the PR eligible.
func TestAutoMergeIsDecidedByTheSwitchAndTheLatch(t *testing.T) {
	rated := func(ownerPerPR int64) []dispatcher.Sample {
		window := make([]dispatcher.Sample, 0, dispatcher.TrailingPRs)
		for range dispatcher.TrailingPRs {
			window = append(window, dispatcher.Sample{Rewrite: dispatcher.Rewrite{AgentLines: 1_000, OwnerLines: ownerPerPR}, MergedBy: "alvintoh"})
		}
		return window
	}
	noAgentLines := make([]dispatcher.Sample, dispatcher.TrailingPRs)
	for i := range noAgentLines {
		noAgentLines[i] = dispatcher.Sample{MergedBy: "alvintoh"}
	}
	unreadable := errors.New("firestore is unreachable")
	on := &fakeAutoMergeSwitchStore{setting: store.AutoMergeSetting{Enabled: true, Repositories: map[string]bool{"octo/scratch": true}}}
	off := &fakeAutoMergeSwitchStore{setting: store.AutoMergeSetting{Enabled: false, Repositories: map[string]bool{"octo/scratch": true}}}
	escaped := &fakeAutoMergeSwitchStore{setting: store.AutoMergeSetting{Enabled: true, Repositories: map[string]bool{"octo/scratch": true}}}
	escaped.setting.Escaped = dispatcher.MergeEscape{Repo: "octo/scratch", PR: 341, Reason: dispatcher.EscapeReverted}
	repoOff := &fakeAutoMergeSwitchStore{setting: store.AutoMergeSetting{Enabled: true, Repositories: map[string]bool{"octo/scratch": false}}}
	unsaved := &fakeAutoMergeSwitchStore{setting: store.AutoMergeSetting{Enabled: true}}
	for name, tt := range map[string]struct {
		store    *fakeAutoMergeSwitchStore
		rewrites fakeRecentRewrites
		merge    bool
		switchOn bool
		reason   string
		hold     runner.WaitReason
		warn     bool
	}{
		"the switch on under the guideline":             {on, fakeRecentRewrites{samples: rated(100)}, true, true, "on", "", false},
		"the switch on exactly at the guideline":        {on, fakeRecentRewrites{samples: rated(200)}, true, true, "on", "", false},
		"the switch on above the guideline":             {on, fakeRecentRewrites{samples: rated(201)}, true, true, "above-guideline", "", false},
		"the switch on with fewer than thirty measured": {on, fakeRecentRewrites{samples: rated(0)[:29]}, true, true, "too-few-measured", "", false},
		"the switch on with no agent lines":             {on, fakeRecentRewrites{samples: noAgentLines}, true, true, "no-agent-lines", "", false},
		"the switch on with unreadable evidence":        {on, fakeRecentRewrites{err: unreadable}, true, true, "evidence-unread", "", false},
		"the switch on with an escaped PR":              {escaped, fakeRecentRewrites{samples: rated(0)}, false, true, "on", runner.WaitEscapedPR, false},
		"an escaped PR above the guideline":             {escaped, fakeRecentRewrites{samples: rated(250)}, false, true, "above-guideline", runner.WaitEscapedPR, false},
		"the switch off above the guideline":            {off, fakeRecentRewrites{samples: rated(250)}, false, false, "above-guideline", "", false},
		"the repository choice off":                     {repoOff, fakeRecentRewrites{samples: rated(0)}, false, true, "on", runner.WaitRepositoryOff, false},
		"the repository choice never saved":             {unsaved, fakeRecentRewrites{samples: rated(0)}, false, true, "on", runner.WaitRepositoryOff, false},
		"the switch and the choice both off":            {&fakeAutoMergeSwitchStore{}, fakeRecentRewrites{samples: rated(0)}, false, false, "on", "", false},
		"a settings read that fails":                    {&fakeAutoMergeSwitchStore{readErr: unreadable}, fakeRecentRewrites{samples: rated(0)}, false, false, "on", runner.WaitAutoMergeUnread, true},
	} {
		t.Run(name, func(t *testing.T) {
			var logs strings.Builder
			logger := slog.New(slog.NewTextHandler(&logs, nil))
			sum := runner.Summary{Outcome: runner.OutcomeBuilt, Ready: true}
			got := decideAutoMerge(context.Background(), logger, "run-abc-12", "octo/scratch", tt.store, tt.rewrites, prRecord.Ticket(), sum, "", prCheck{Planned: true})
			if got.Merge != tt.merge || got.SwitchOn != tt.switchOn || got.Rate.Reason != tt.reason || got.Hold.Reason != tt.hold {
				t.Fatalf("verdict = %+v, want merge %v, switch %v, the rate's reason %q and the hold %q", got, tt.merge, tt.switchOn, tt.reason, tt.hold)
			}
			if got.WaitReason != tt.hold {
				t.Fatalf("wait reason = %q, want the hold %q", got.WaitReason, tt.hold)
			}
			if logged := strings.Contains(logs.String(), "msg=autoMergeSettingsUnread"); logged != tt.warn {
				t.Fatalf("log %q, want the unread settings logged = %v", logs.String(), tt.warn)
			}
		})
	}
}

// Another repository's escaped PR, or a row with no repository named, holds
// auto-merge off without naming the escaped PR's repository or number.
func TestDecideAutoMergeHidesAnEscapedPRFromAnotherRepository(t *testing.T) {
	for name, repository := range map[string]string{
		"another repository": "octo/other",
		"no repository":      "",
	} {
		t.Run(name, func(t *testing.T) {
			escaped := &fakeAutoMergeSwitchStore{setting: store.AutoMergeSetting{Enabled: true,
				Repositories: map[string]bool{"octo/other": true},
				Escaped:      dispatcher.MergeEscape{Repo: "octo/scratch", PR: 341, Reason: dispatcher.EscapeReverted}}}
			got := decideAutoMerge(context.Background(), quietLogger(), "run-abc-12", repository, escaped,
				fakeRecentRewrites{}, prRecord.Ticket(), runner.Summary{Outcome: runner.OutcomeBuilt, Ready: true}, "", prCheck{Planned: true})
			if got.Merge || got.Hold.Reason != runner.WaitEscapedPR || got.WaitReason != runner.WaitEscapedPR {
				t.Fatalf("verdict = %+v, want the escaped hold", got)
			}
			if !strings.Contains(got.Hold.Detail, "another repository's pull request") ||
				strings.Contains(got.Hold.Detail, "octo/scratch") || strings.Contains(got.Hold.Detail, "#341") {
				t.Fatalf("detail = %q, want another repository's escaped PR without its repository or number", got.Hold.Detail)
			}
		})
	}
}

// The run's record never keeps the repository's choice, which the owner may turn
// on after; every other hold is kept with its words.
func TestTheRecordedWaitLeavesTheRepositorysChoiceOut(t *testing.T) {
	off := autoMergeHold{runner.WaitRepositoryOff, "the choice is off"}
	latched := autoMergeHold{runner.WaitEscapedPR, "a PR escaped"}
	for name, tt := range map[string]struct {
		verdict    autoMergeVerdict
		wantReason runner.WaitReason
		wantDetail string
	}{
		"the choice alone":          {autoMergeVerdict{Hold: off, WaitReason: runner.WaitRepositoryOff}, "", ""},
		"the choice on a front end": {autoMergeVerdict{Hold: off, WaitReason: runner.WaitFrontEnd}, runner.WaitFrontEnd, ""},
		"an escaped PR":             {autoMergeVerdict{Hold: latched, WaitReason: runner.WaitEscapedPR}, runner.WaitEscapedPR, "a PR escaped"},
	} {
		if reason, detail := tt.verdict.recordedWait(); reason != tt.wantReason || detail != tt.wantDetail {
			t.Errorf("%s: recorded %q, %q, want %q, %q", name, reason, detail, tt.wantReason, tt.wantDetail)
		}
	}
}

func TestDecideAutoMergeHoldsAnUnnamedRepositoryOff(t *testing.T) {
	on := &fakeAutoMergeSwitchStore{setting: store.AutoMergeSetting{Enabled: true}}
	got := decideAutoMerge(context.Background(), quietLogger(), "run-abc-12", "", on,
		fakeRecentRewrites{}, prRecord.Ticket(), runner.Summary{Outcome: runner.OutcomeBuilt, Ready: true}, "", prCheck{Planned: true})
	if got.Merge || got.Hold.Reason != runner.WaitRepositoryOff || got.WaitReason != runner.WaitRepositoryOff {
		t.Fatalf("verdict = %+v, want repository-off for an unnamed repository", got)
	}
}

func TestDecideAutoMergeTreatsAMalformedSavedChoiceAsUnread(t *testing.T) {
	malformed := fmt.Errorf(`%w: the choice for "octo/private" is not a boolean`, store.ErrAutoMergeMalformed)
	var logs strings.Builder
	got := decideAutoMerge(context.Background(), slog.New(slog.NewTextHandler(&logs, nil)), "run-abc-12", "octo/scratch",
		&fakeAutoMergeSwitchStore{readErr: malformed}, fakeRecentRewrites{}, prRecord.Ticket(),
		runner.Summary{Outcome: runner.OutcomeBuilt, Ready: true}, "", prCheck{Planned: true})
	if got.Merge || got.Hold.Reason != runner.WaitAutoMergeUnread || got.WaitReason != runner.WaitAutoMergeUnread {
		t.Fatalf("verdict = %+v, want the unread hold", got)
	}
	if strings.Contains(logs.String(), "octo/private") {
		t.Fatalf("log %q names another repository", logs.String())
	}
	if !strings.Contains(logs.String(), "msg=autoMergeSettingsUnread") {
		t.Fatalf("log = %q, want the unread settings warned", logs.String())
	}
}

// The latch holds auto-merge off and the rate is still worded beside it, so the
// PR body and the run's log carry both facts without the rate holding anything.
func TestDecideAutoMergeHoldsForTheLatchAndStillWordsTheRate(t *testing.T) {
	escaped := &fakeAutoMergeSwitchStore{setting: store.AutoMergeSetting{Enabled: true,
		Repositories: map[string]bool{"octo/scratch": true},
		Escaped:      dispatcher.MergeEscape{Repo: "octo/scratch", PR: 341, Reason: dispatcher.EscapeReverted}}}
	rated := make([]dispatcher.Sample, 0, dispatcher.TrailingPRs)
	for range dispatcher.TrailingPRs {
		rated = append(rated, dispatcher.Sample{Rewrite: dispatcher.Rewrite{AgentLines: 1_000, OwnerLines: 250}, MergedBy: "alvintoh"})
	}
	got := decideAutoMerge(context.Background(), slog.New(slog.NewTextHandler(io.Discard, nil)), "run-abc-12", "octo/scratch",
		escaped, fakeRecentRewrites{samples: rated}, prRecord.Ticket(), runner.Summary{Outcome: runner.OutcomeBuilt, Ready: true}, "", prCheck{Planned: true})
	if got.Merge || got.Hold.Reason != runner.WaitEscapedPR {
		t.Fatalf("verdict = %+v, want the latch holding auto-merge off", got)
	}
	if !strings.Contains(got.Hold.Detail, "until you switch it on again") {
		t.Fatalf("detail = %q, want the latch named", got.Hold.Detail)
	}
	if !strings.Contains(got.RateWords, "25.0%") || !strings.Contains(got.RateWords, "above the 20% guideline") {
		t.Fatalf("rate words = %q, want the rate against the guideline beside the hold", got.RateWords)
	}
}

// TestRateWordsNamesTheRateAgainstTheGuideline asserts what the PR body says
// about the rate: where it sits against the 20% guideline, or which condition
// stopped it being computed. None of it says the rate holds the merge.
func TestRateWordsNamesTheRateAgainstTheGuideline(t *testing.T) {
	for name, tt := range map[string]struct {
		decision dispatcher.AutoMergeDecision
		detail   string
	}{
		"within the guideline": {
			dispatcher.AutoMergeDecision{Reason: dispatcher.AutoMergeReasonOn, WithinGuideline: true, PRs: 30, Rate: 0.1},
			"the trailing rewrite rate is 10.0% over the last 30 merged PRs, within the 20% guideline",
		},
		"above the guideline": {
			dispatcher.AutoMergeDecision{Reason: dispatcher.AutoMergeReasonAboveGuideline, PRs: 30, Rate: 0.234},
			"the trailing rewrite rate is 23.4% over the last 30 merged PRs, above the 20% guideline",
		},
		"too few measured": {
			dispatcher.AutoMergeDecision{Reason: dispatcher.AutoMergeReasonTooFewMeasured, PRs: 9},
			"9 of 30 merged PRs are measured, or one carries an unmeasured commit",
		},
		"no agent lines": {
			dispatcher.AutoMergeDecision{Reason: dispatcher.AutoMergeReasonNoAgentLines, PRs: 30},
			"no agent lines",
		},
		"evidence unread": {
			dispatcher.AutoMergeDecision{Reason: dispatcher.AutoMergeReasonEvidenceUnread},
			"could not be read",
		},
		"a reason this build does not know": {
			dispatcher.AutoMergeDecision{Reason: "reason-from-a-later-build", PRs: 30, Rate: 0.1},
			"could not be read",
		},
	} {
		t.Run(name, func(t *testing.T) {
			words := rateWords(tt.decision)
			if !strings.Contains(words, tt.detail) {
				t.Fatalf("rate words = %q, want them to name %q", words, tt.detail)
			}
			for _, banned := range []string{"hold", "off", "bar"} {
				if strings.Contains(strings.ToLower(words), banned) {
					t.Fatalf("rate words = %q, want them not to say %q", words, banned)
				}
			}
		})
	}
}

func TestRateAttrsEncodeAsJSONAndOmitWhatWasNotMeasured(t *testing.T) {
	for name, tt := range map[string]struct {
		d        dispatcher.AutoMergeDecision
		measured bool
		rate     string
	}{
		"a rate":         {dispatcher.AutoMergeDecision{Reason: dispatcher.AutoMergeReasonAboveGuideline, PRs: dispatcher.TrailingPRs, Rate: 0.12}, true, "12.0%"},
		"no agent lines": {dispatcher.AutoMergeDecision{Reason: dispatcher.AutoMergeReasonNoAgentLines, PRs: dispatcher.TrailingPRs, Rate: math.Inf(1)}, true, "no agent lines"},
		"the switch off": {dispatcher.AutoMergeDecision{Reason: dispatcher.AutoMergeReasonSwitchOff}, false, ""},
		"unreadable":     {dispatcher.AutoMergeDecision{Reason: dispatcher.AutoMergeReasonEvidenceUnread}, false, ""},
	} {
		t.Run(name, func(t *testing.T) {
			var buf strings.Builder
			slog.New(slog.NewJSONHandler(&buf, nil)).Info("autoMergeDecided", rateAttrs(tt.d)...)
			var line map[string]any
			if err := json.Unmarshal([]byte(buf.String()), &line); err != nil {
				t.Fatalf("log %q is not JSON: %v", buf.String(), err)
			}
			if strings.Contains(buf.String(), "!ERROR") {
				t.Fatalf("log %q holds an unencodable value", buf.String())
			}
			_, hasRate := line["rate"]
			_, hasMeasured := line["measured"]
			if hasRate != tt.measured || hasMeasured != tt.measured || line["reason"] != tt.d.Reason || (tt.measured && line["rate"] != tt.rate) {
				t.Fatalf("log %q, want measured = %v, rate %q", buf.String(), tt.measured, tt.rate)
			}
		})
	}
}

func TestAutoMergeVerdictLogsTheGuidelineTheSwitchAndTheHold(t *testing.T) {
	v := autoMergeVerdict{Merge: true, SwitchOn: true,
		Rate: dispatcher.AutoMergeDecision{Reason: dispatcher.AutoMergeReasonAboveGuideline, PRs: dispatcher.TrailingPRs, Rate: 0.153}}
	var buf strings.Builder
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("autoMergeDecided", v.attrs()...)
	var line map[string]any
	if err := json.Unmarshal([]byte(buf.String()), &line); err != nil {
		t.Fatalf("log %q is not JSON: %v", buf.String(), err)
	}
	if line["reason"] != "above-guideline" || line["autoMerge"] != true || line["switchOn"] != true ||
		line["rateGuideline"] != "20%" {
		t.Fatalf("log %q, want the guideline and the rate's reason beside autoMerge true and switchOn true", buf.String())
	}
	if _, held := line["hold"]; held {
		t.Fatalf("log %q, want no hold for a rate above the guideline", buf.String())
	}
	held := v
	held.Hold = autoMergeHold{Reason: runner.WaitEscapedPR, Detail: "octo/scratch#341 was reverted"}
	buf.Reset()
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("autoMergeDecided", held.attrs()...)
	if !strings.Contains(buf.String(), `"hold":"escaped-pr"`) {
		t.Fatalf("log %q, want the escaped PR named as the hold", buf.String())
	}
}

func TestPlanRecorded(t *testing.T) {
	for name, tt := range map[string]struct {
		plan runner.PlanRecord
		want bool
	}{
		"no plan":           {runner.PlanRecord{}, false},
		"an empty plan":     {runner.PlanRecord{Files: []string{}}, false},
		"a plan with files": {runner.PlanRecord{Files: []string{"a.go"}}, true},
	} {
		t.Run(name, func(t *testing.T) {
			if got := planRecorded(tt.plan); got != tt.want {
				t.Fatalf("planRecorded = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestRenderPRFallsBackToTheTicketWithoutAUsableSummary(t *testing.T) {
	now := time.Now()
	for name, tt := range map[string]struct {
		raw     string
		wantLog bool
	}{
		"empty":           {"", false},
		"another attempt": {encodedSummary(t, "42-2", now), true},
		"malformed":       {"{", true},
	} {
		var log strings.Builder
		logger := slog.New(slog.NewTextHandler(&log, nil))
		sum := buildSummary(logger, tt.raw, "42-1", prRecord.Ticket(), now)
		title, body, err := renderPR(prTemplate(t), prRecord, sum, "", "https://example.test/run", "", prCheck{})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if title != "ABC-1 [BE] Add the widget" || !strings.Contains(body, "`ABC-1`: [BE] Add the widget") ||
			strings.Contains(body, "outside the plan") {
			t.Errorf("%s: title %q, want the ticket's subject and summary and no out-of-plan line:\n%s", name, title, body)
		}
		if got := strings.Contains(log.String(), "summaryRejected"); got != tt.wantLog {
			t.Errorf("%s: logged summaryRejected = %v, want %v: %q", name, got, tt.wantLog, log.String())
		}
	}
}

// TestRenderPRNamesWhatPRMetaComputedNotWhatTheModelClaimed is the AC11
// regression: the summary above claims `extra.go` is out of plan, and the branch
// read out of its bundle says nothing is, so the body names what pr-meta
// computed. The model job's own list is the claim under test.
func TestRenderPRNamesWhatPRMetaComputedNotWhatTheModelClaimed(t *testing.T) {
	now := time.Now()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	sum := buildSummary(logger, encodedSummary(t, "42-1", now), "42-1", prRecord.Ticket(), now)
	planned := []string{"widget.go", "extra.go"}
	check := prCheck{
		Changed:   planned,
		OutOfPlan: outOfPlan(nil, runner.PlanRecord{Files: planned}, planned),
		Overlap:   "M-2",
	}
	title, body, err := renderPR(prTemplate(t), prRecord, sum, "", "https://example.test/run", "", check)
	if err != nil {
		t.Fatal(err)
	}
	if title != "feat(runner): ABC-1 add the widget" {
		t.Fatalf("title = %q, want the build's committed subject", title)
	}
	if !strings.Contains(body, "\nAdds the widget the runner needs\\.\n") {
		t.Fatalf("body lacks the build's summary:\n%s", body)
	}
	if !strings.Contains(body, "**Concurrent run:** `M-2` plans to write some of these files") ||
		strings.Contains(body, "kept this a draft — `M-2`") {
		t.Fatalf("body does not name the run whose plan these files touch as information:\n%s", body)
	}
}

// TestAnOutOfPlanEditOpensReadyListingTheFileInTheBody covers a green build
// with an unplanned file: it opens ready, lists the file, and stays eligible
// for auto-merge like any other PR.
func TestAnOutOfPlanEditOpensReadyListingTheFileInTheBody(t *testing.T) {
	now := time.Now()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	sum := buildSummary(logger, encodedSummary(t, "42-1", now), "42-1", prRecord.Ticket(), now)
	sum.Ready = true
	check := prCheck{Planned: true, OutOfPlan: []string{"extra.go"}}
	if draftPR(sum, check) {
		t.Fatal("draftPR = true, want an out-of-plan edit to open ready")
	}
	tk := prRecord.Ticket()
	tk.Size = "M"
	if !autoMerge(true, tk, sum, "", check, autoMergeHold{}) {
		t.Fatal("autoMerge = false, want an out-of-plan edit eligible like any other")
	}
	_, body, err := renderPR(prTemplate(t), prRecord, sum, "", "https://example.test/run", "", check)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "**Edited outside the plan:** `extra.go`") {
		t.Fatalf("body does not list the out-of-plan file:\n%s", body)
	}
	if got := prOutputs("feat: x", tk, sum, "", true, false, check)["fix_rounds"]; got != "true" {
		t.Fatalf("fix_rounds = %q, want true for an out-of-plan edit", got)
	}
}

func TestRenderPRSaysWhyTheRunWasBuiltAgain(t *testing.T) {
	now := time.Now()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	sum := buildSummary(logger, encodedSummary(t, "42-1", now), "42-1", prRecord.Ticket(), now)
	rec := prRecord
	for note, want := range map[string]bool{"": false, "the saved result was gone": true} {
		rec.ResumeNote = note
		_, body, err := renderPR(prTemplate(t), rec, sum, "", "https://example.test/run", "", prCheck{})
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(body, "**Built again:** the saved result was gone") != want || strings.Contains(body, "Built again") != want {
			t.Fatalf("note %q: body says built again, want %v:\n%s", note, want, body)
		}
	}
}

func TestPRMetaTreatsASecondTryByHowItEnded(t *testing.T) {
	now := time.Now()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, tt := range []struct {
		ended     runner.SecondTryEnd
		stopped   bool
		note      string
		wantMerge bool
	}{
		{runner.SecondTryFinished, false, "continued from its edits and finished", true},
		{runner.SecondTryStopped, true, "stopped too", false},
		{runner.SecondTryWorse, true, "left them worse", false},
		{runner.SecondTryNotStarted, true, "no second try started", false},
		// A summary claiming a merge for a try that never finished is refused whole.
		{runner.SecondTryStopped, false, "", false},
	} {
		raw := encodedSummary(t, "42-1", now, func(s *runner.Summary) {
			s.SecondTry = &runner.SecondTry{Ended: tt.ended}
			s.Ready = !tt.stopped
			if tt.stopped {
				s.Outcome, s.StopReason, s.Phase = runner.OutcomeAgentFailed, runner.StopAgentNoProgress, runner.PhaseBuild
			}
		})
		sum := buildSummary(logger, raw, "42-1", prRecord.Ticket(), now)
		check := prCheck{Planned: true}
		if got := autoMerge(true, prRecord.Ticket(), sum, "", check, autoMergeHold{}); got != tt.wantMerge || draftPR(sum, check) == tt.wantMerge {
			t.Errorf("%s: merge %v, draft %v, want merge %v", tt.ended, got, draftPR(sum, check), tt.wantMerge)
		}
		_, body, err := renderPR(prTemplate(t), prRecord, sum, "", "https://example.test/run", "", check)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(body, "**Second try:**") != (tt.note != "") || !strings.Contains(body, tt.note) {
			t.Errorf("%s: body does not say %q:\n%s", tt.ended, tt.note, body)
		}
	}
}

// The body names what holds auto-merge, so a reader sees why a PR that could
// have merged itself did not (AC2, AC8). The words themselves are the hold's;
// prbody escapes punctuation, so this checks the note and its prefix.
func TestRenderPRNamesWhatHoldsAutoMerge(t *testing.T) {
	now := time.Now()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	sum := buildSummary(logger, encodedSummary(t, "42-1", now), "42-1", prRecord.Ticket(), now)
	hold := autoMergeHold{Reason: runner.WaitEscapedPR, Detail: "the latch holds it until you switch it on again"}
	_, body, err := renderPR(prTemplate(t), prRecord, sum, "", "https://example.test/run", "", prCheck{Planned: true, Hold: hold})
	if err != nil {
		t.Fatal(err)
	}
	if want := "**Auto-merge held:** the latch holds it until you switch it on again"; !strings.Contains(body, want) {
		t.Fatalf("body does not name what holds auto-merge:\n%s", body)
	}
}

// A size-S run has no plan stage, so its body does not claim a missing plan
// keeps it from auto-merge, while a size-M run's does (AC1).
func TestRenderPRSaysAMissingPlanHoldsOnlyAnMOrLRun(t *testing.T) {
	now := time.Now()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	sum := buildSummary(logger, encodedSummary(t, "42-1", now), "42-1", prRecord.Ticket(), now)
	s := prRecord
	s.Size = "S"
	_, body, err := renderPR(prTemplate(t), s, sum, "", "https://example.test/run", "", prCheck{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(body, "No recorded plan") {
		t.Fatalf("a size-S body claims a missing plan holds it:\n%s", body)
	}
	_, bodyM, err := renderPR(prTemplate(t), prRecord, sum, "", "https://example.test/run", "", prCheck{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(bodyM, "No recorded plan") {
		t.Fatalf("a size-M body does not name the missing plan:\n%s", bodyM)
	}
}

func TestPRTitlePrefersTheCommittedSubject(t *testing.T) {
	tk := runner.Ticket{ID: "ABC-1", Title: "[BE] Add the widget"}
	if got := prTitle(runner.Summary{}, tk); got != "ABC-1 [BE] Add the widget" {
		t.Fatalf("title without a committed subject = %q, want the ticket's subject", got)
	}
	sum := runner.Summary{CommitSubject: "feat(runner): ABC-1 add the widget"}
	if got := prTitle(sum, tk); got != "feat(runner): ABC-1 add the widget" {
		t.Fatalf("title = %q, want the committed subject", got)
	}
}

func TestPlanOverlapNamesTheRunWhosePlanTheseFilesTouch(t *testing.T) {
	flight := []dispatcher.InFlight{
		{Ticket: "M-1", Repo: "octo/repo", Size: "M", Stage: dispatcher.StageBuild,
			Files: []string{"internal/runner/build.go", "cmd/runner/main.go"}},
		{Ticket: "L-1", Repo: "octo/other", Size: "L", Files: []string{"web/src/app.go"}},
		// A run whose plan has not settled writes an unknown set, not an empty
		// one, so it can touch nothing it could be named for.
		{Ticket: "M-2", Repo: "octo/repo", Size: "M", Stage: dispatcher.StagePlan},
		{Ticket: "M-3", Repo: "octo/repo", Size: "M", Files: []string{"web/src/app.go"}},
	}
	for name, tt := range map[string]struct {
		repository string
		changed    []string
		want       string
	}{
		"a planned file":                {"octo/repo", []string{"cmd/runner/main.go"}, "M-1"},
		"only the first match is named": {"octo/repo", []string{"internal/runner/build.go"}, "M-1"},
		"nothing planned is touched":    {"octo/repo", []string{"docs/readme.md"}, ""},
		"another repository's plan":     {"octo/repo", []string{"web/src/app.go"}, "M-3"},
		"no changed files":              {"octo/repo", nil, ""},
		"an unplanned run is not named": {"octo/repo", []string{"a.go"}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			if got := planOverlap(tt.repository, tt.changed, flight); got != tt.want {
				t.Fatalf("planOverlap = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestOutOfPlanNeedsARecordedPlan holds that a run no plan stage recorded has no
// trusted list to be outside of; autoMerge refuses such a run on its own.
func TestOutOfPlanNeedsARecordedPlan(t *testing.T) {
	changed := []string{"a.go", "b.go"}
	if got := outOfPlan(nil, runner.PlanRecord{}, changed); got != nil {
		t.Fatalf("outOfPlan with no recorded plan = %q, want nothing", got)
	}
	if got := outOfPlan(nil, runner.PlanRecord{Files: []string{"a.go"}}, changed); !slices.Equal(got, []string{"b.go"}) {
		t.Fatalf("outOfPlan = %q, want the unplanned file", got)
	}
}

func TestDraftPR(t *testing.T) {
	for _, tt := range []struct {
		name  string
		sum   runner.Summary
		check prCheck
		want  bool
	}{
		{"a ready run in plan", runner.Summary{Ready: true}, prCheck{Changed: []string{"a.go"}}, false},
		{"no recorded plan", runner.Summary{Ready: true}, prCheck{}, false},
		{"an unready run", runner.Summary{}, prCheck{}, true},
		{"a findings-only run", runner.Summary{FindingsOnly: true, ReviewFindingsOpen: 1}, prCheck{}, false},
		{"a review error", runner.Summary{LoopDetail: "review: agent exit status 1"}, prCheck{}, true},
		{"a gate failing after the fix rounds", runner.Summary{NeedsOwner: true, LoopDetail: "checks: vet failing after 2 fix rounds (round limit reached)"}, prCheck{}, false},
		{"an out-of-plan edit", runner.Summary{Ready: true}, prCheck{OutOfPlan: []string{"b.go"}}, false},
		{"a failing gate with an out-of-plan edit", runner.Summary{NeedsOwner: true}, prCheck{Planned: true, OutOfPlan: []string{"b.go"}}, false},
		{"a concurrent run's plan alone", runner.Summary{Ready: true}, prCheck{Overlap: "M-1"}, false},
		{"an unread write set", runner.Summary{Ready: true}, prCheck{Unread: true}, true},
		{"an out-of-plan edit with an unread write set", runner.Summary{Ready: true}, prCheck{OutOfPlan: []string{"b.go"}, Unread: true}, true},
		{"an out-of-plan edit with a ticket changed mid-run", runner.Summary{Ready: true}, prCheck{OutOfPlan: []string{"b.go"}, TicketChanged: &dispatcher.TicketChange{}}, true},
		{"a front-end change", runner.Summary{Ready: true}, prCheck{FrontEnd: []string{"web/"}}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := draftPR(tt.sum, tt.check); got != tt.want {
				t.Fatalf("draftPR = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestRunWorkflowReadsTheBranchOutOfTheBundle is the credential-free design:
// the pr job has not pushed the branch yet, so pr-meta reads the write set out
// of the bundle the model job uploaded, diffed against the main it checked out.
func TestRunWorkflowReadsTheBranchOutOfTheBundle(t *testing.T) {
	yml, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "run.yml"))
	if err != nil {
		t.Fatal(err)
	}
	_, job, _ := strings.Cut(string(yml), "\n  pr-meta:\n")
	for _, want := range []string{
		"          fetch-depth: 0\n",
		"          name: ${{ env.GATE_REPAIR == 'resolved' && 'gate-repair' || 'bundle' }}\n",
		`-bundle "$RUNNER_TEMP/wingman.bundle" -branch "$BRANCH" -repository "$REPOSITORY"`,
		"BRANCH: ${{ needs.model.outputs.branch }}",
		"REPOSITORY: ${{ github.repository }}",
		"draft: ${{ steps.meta.outputs.draft }}",
	} {
		if !strings.Contains(job, want) {
			t.Errorf("run.yml's pr-meta job lacks %q", want)
		}
	}
}

// TestRunWorkflowOpensTheDraftPRMetasDecisionNames is the draft decision: the
// pr job opens a draft from pr-meta's own decision, which the model job's ready
// output could otherwise override.
func TestRunWorkflowOpensTheDraftPRMetasDecisionNames(t *testing.T) {
	yml, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "run.yml"))
	if err != nil {
		t.Fatal(err)
	}
	s := string(yml)
	if !strings.Contains(s, "DRAFT: ${{ needs.pr-meta.outputs.draft }}") ||
		!strings.Contains(s, `[[ "$DRAFT" != "true" ]] && draft=()`) {
		t.Errorf("run.yml's pr job does not open a draft from pr-meta's decision:\n%s", openStep(s))
	}
	if strings.Contains(s, "needs.model.outputs.ready") {
		t.Error("run.yml still reads the model job's own ready output; pr-meta decides the draft")
	}
}

// openStep is the pr job's open step, for an assertion message that shows it.
func openStep(yml string) string {
	_, after, _ := strings.Cut(yml, "\n  pr:\n")
	_, step, _ := strings.Cut(after, "\n      - id: open\n")
	step, _, _ = strings.Cut(step, "\n\n")
	return step
}

func TestPRBodyNamesAnUnreadWriteSetAsWhyThePRIsADraft(t *testing.T) {
	now := time.Now()
	sum := buildSummary(slog.New(slog.NewTextHandler(io.Discard, nil)),
		encodedSummary(t, "42-1", now), "42-1", prRecord.Ticket(), now)
	_, body, err := renderPR(prTemplate(t), prRecord, sum, "", "https://example.test/run", "",
		prCheck{Unread: true})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "**Write set unread:**") {
		t.Fatalf("body = %q, want the unread write set named as why the PR is a draft", body)
	}
}

// TestRenderPRSaysTheLoopOpenedReadyOnlyWhenNothingElseDrafts is renderPR's own
// decision: a findings-only run whose findings are all that is open says the loop
// opened it ready, while the same run another hold drafts says the loop kept it a
// draft.
func TestRenderPRSaysTheLoopOpenedReadyOnlyWhenNothingElseDrafts(t *testing.T) {
	now := time.Now()
	sum := buildSummary(slog.New(slog.NewTextHandler(io.Discard, nil)),
		encodedSummary(t, "42-1", now), "42-1", prRecord.Ticket(), now)
	sum.Ready, sum.FindingsOnly, sum.ReviewFindingsOpen = false, true, 1
	sum.ReviewFindings = []runner.ReviewFinding{{Finding: "the retry never bounds its attempts", Resolution: "still open"}}
	const loop = "findings open after the fix rounds"
	for name, tt := range map[string]struct {
		check prCheck
		draft bool
	}{
		"its findings alone":            {prCheck{Planned: true}, false},
		"a concurrent run's plan alone": {prCheck{Planned: true, Overlap: "M-2"}, false},
		"a changed ticket":              {prCheck{Planned: true, TicketChanged: &dispatcher.TicketChange{At: now, Body: "new"}}, true},
		"an unread write set":           {prCheck{Planned: true, Unread: true}, true},
	} {
		t.Run(name, func(t *testing.T) {
			_, body, err := renderPR(prTemplate(t), prRecord, sum, "", "https://example.test/run", loop, tt.check)
			if err != nil {
				t.Fatal(err)
			}
			want := "**Pre-PR loop:** this PR opens ready — " + loop
			if tt.draft {
				want = "**Pre-PR loop:** kept this a draft — " + loop
			}
			if got := strings.Count(body, "**Pre-PR loop:**"); got != 1 || !strings.Contains(body, want) {
				t.Fatalf("body carries %d loop notes and lacks %q:\n%s", got, want, body)
			}
		})
	}
}

// TestRenderPRSaysALoopMarkedForTheOwnerOpenedReady is the same decision for a
// loop that ended with a gate still failing: its notes say the PR opens ready
// and name the gate with why the rounds stopped.
func TestRenderPRSaysALoopMarkedForTheOwnerOpenedReady(t *testing.T) {
	now := time.Now()
	sum := buildSummary(slog.New(slog.NewTextHandler(io.Discard, nil)),
		encodedSummary(t, "42-1", now), "42-1", prRecord.Ticket(), now)
	sum.Ready, sum.NeedsOwner = false, true
	const loop = "checks: test failing after 1 fix round (review time spent)"
	_, body, err := renderPR(prTemplate(t), prRecord, sum, "", "https://example.test/run", loop, prCheck{Planned: true})
	if err != nil {
		t.Fatal(err)
	}
	if want := `**Pre-PR loop:** this PR opens ready — checks\: test failing after 1 fix round \(review time spent\)`; !strings.Contains(body, want) {
		t.Fatalf("body lacks %q:\n%s", want, body)
	}
}

// TestRenderPRCarriesTheSummarysGuardAndFindingCounts keeps the summary's
// counts wired to the notes: the guards left unprobed, and the findings the
// cap left out of the list.
func TestRenderPRCarriesTheSummarysGuardAndFindingCounts(t *testing.T) {
	now := time.Now()
	sum := buildSummary(slog.New(slog.NewTextHandler(io.Discard, nil)),
		encodedSummary(t, "42-1", now), "42-1", prRecord.Ticket(), now)
	sum.GuardsUntested = 2
	sum.ReviewFindings = []runner.ReviewFinding{{Finding: "a finding", Resolution: "still open"}}
	sum.ReviewFindingsOmitted = 5
	_, body, err := renderPR(prTemplate(t), prRecord, sum, "", "https://example.test/run", "", prCheck{Planned: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"**Guards unprobed:** 2 of the guards", "\n\n+5 more, not listed"} {
		if !strings.Contains(body, want) {
			t.Fatalf("body lacks %q:\n%s", want, body)
		}
	}
}

func TestRenderPRNamesAMissingPlan(t *testing.T) {
	now := time.Now()
	sum := buildSummary(slog.New(slog.NewTextHandler(io.Discard, nil)),
		encodedSummary(t, "42-1", now), "42-1", prRecord.Ticket(), now)
	_, body, err := renderPR(prTemplate(t), prRecord, sum, "", "https://example.test/run", "", prCheck{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "**No recorded plan:**") {
		t.Fatalf("body = %q, want the missing plan named", body)
	}
	_, body, err = renderPR(prTemplate(t), prRecord, sum, "", "https://example.test/run", "", prCheck{Planned: true})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(body, "No recorded plan") {
		t.Fatalf("body names a missing plan the run has:\n%s", body)
	}
}

func TestRenderPRNamesAnUnrecordedPlanAndListsOutOfPlanFiles(t *testing.T) {
	now := time.Now()
	sum := buildSummary(slog.New(slog.NewTextHandler(io.Discard, nil)),
		encodedSummary(t, "42-1", now), "42-1", prRecord.Ticket(), now)
	check := prCheck{Planned: true, UnrecordedPlan: true, OutOfPlan: []string{"extra.go"}}
	_, body, err := renderPR(prTemplate(t), prRecord, sum, "", "https://example.test/run", "", check)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"**No recorded plan:**", "**Edited outside the plan:** `extra.go`"} {
		if !strings.Contains(body, want) {
			t.Fatalf("body lacks %q:\n%s", want, body)
		}
	}
}

func TestDraftPRNamesEveryReasonTheRunHoldsItBack(t *testing.T) {
	now := time.Now()
	ready := buildSummary(slog.New(slog.NewTextHandler(io.Discard, nil)),
		encodedSummary(t, "42-1", now), "42-1", prRecord.Ticket(), now)
	ready.Ready = true
	for name, tt := range map[string]struct {
		check prCheck
		want  bool
	}{
		"a clear write set":        {prCheck{}, false},
		"no recorded plan":         {prCheck{Planned: false}, false},
		"an unread write set":      {prCheck{Unread: true}, true},
		"an edit outside the plan": {prCheck{OutOfPlan: []string{"a.go"}}, false},
		"a concurrent run's plan":  {prCheck{Overlap: "FRG-79"}, false},
		"a ticket changed mid-run": {prCheck{TicketChanged: &dispatcher.TicketChange{At: now, Body: "new"}}, true},
		"an unread ticket change":  {prCheck{TicketChangedUnread: true}, true},
	} {
		t.Run(name, func(t *testing.T) {
			if got := draftPR(ready, tt.check); got != tt.want {
				t.Fatalf("draftPR = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestRenderPRQuotesTheTicketLinesThatChangedMidRun(t *testing.T) {
	now := time.Now()
	sum := buildSummary(slog.New(slog.NewTextHandler(io.Discard, nil)),
		encodedSummary(t, "42-1", now), "42-1", prRecord.Ticket(), now)
	change := &dispatcher.TicketChange{At: now, Body: prRecord.TicketBody + "\n\nAC5: also do X"}
	_, body, err := renderPR(prTemplate(t), prRecord, sum, "", "https://example.test/run", "",
		prCheck{Planned: true, TicketChanged: change})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "**Ticket changed mid-run:**") {
		t.Fatalf("body does not name the ticket change:\n%s", body)
	}
	if !strings.Contains(body, "+ AC5: also do X") {
		t.Fatalf("body does not quote the line the owner added:\n%s", body)
	}
}

func TestTicketDriftReportsAnUnreadRecord(t *testing.T) {
	if got := (prCheck{TicketChangedUnread: true}).ticketDrift("built"); got == nil || !got.Unread {
		t.Fatalf("ticketDrift = %+v, want an unread drift", got)
	}
	if got := (prCheck{}).ticketDrift("built"); got != nil {
		t.Fatalf("ticketDrift = %+v, want none for a ticket that did not change", got)
	}
	got := (prCheck{TicketChanged: &dispatcher.TicketChange{At: time.Now(), Body: "built\n\nAC5: also do X"}}).ticketDrift("built")
	if got == nil || got.Unread || len(got.Lines) == 0 {
		t.Fatalf("ticketDrift = %+v, want the differing lines", got)
	}
}

func TestRenderPRNamesAnUnreadTicketChange(t *testing.T) {
	now := time.Now()
	sum := buildSummary(slog.New(slog.NewTextHandler(io.Discard, nil)),
		encodedSummary(t, "42-1", now), "42-1", prRecord.Ticket(), now)
	_, body, err := renderPR(prTemplate(t), prRecord, sum, "", "https://example.test/run", "",
		prCheck{Planned: true, TicketChangedUnread: true})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "**Ticket change unread:**") {
		t.Fatalf("body does not name the unread ticket change:\n%s", body)
	}
}

func TestFrontEnd(t *testing.T) {
	const setting = `{"octo/repo":["web/","ui"],"octo/other":["docs/"]}`
	changed := []string{"internal/a.go", "web/src/app.ts", "uikit/x.ts"}
	for name, tt := range map[string]struct {
		labelled           bool
		repository, config string
		changed            []string
		want               []string
	}{
		"a file under a declared prefix":      {false, "octo/repo", setting, changed, []string{"web/"}},
		"a prefix without a trailing slash":   {false, "octo/repo", setting, []string{"ui/x.ts", "ui"}, []string{"ui"}},
		"a file named as the prefix":          {false, "octo/repo", setting, []string{"web"}, []string{"web/"}},
		"a sibling sharing the prefix's name": {false, "octo/repo", setting, []string{"uikit/x.ts"}, nil},
		"webhook is not under web":            {false, "octo/repo", setting, []string{"webhook/x.go"}, nil},
		"a prefix written ./web":              {false, "octo/repo", `{"octo/repo":["./web"]}`, []string{"web/a.ts"}, []string{"./web"}},
		"a rooted changed path":               {false, "octo/repo", setting, []string{"/web/a.ts"}, []string{"web/"}},
		"an empty prefix holds every change":  {false, "octo/repo", `{"octo/repo":[""]}`, []string{"a.go"}, []string{""}},
		"an empty prefix and no change":       {false, "octo/repo", `{"octo/repo":[""]}`, nil, nil},
		"the prefix's case is exact":          {false, "octo/repo", setting, []string{"Web/a.ts"}, nil},
		"an unset setting is not malformed":   {false, "octo/repo", "", []string{"web/a.ts"}, nil},
		"the repository's casing":             {false, "Octo/Repo", setting, changed, []string{"web/"}},
		"a prefix declared for another repo":  {false, "octo/other", setting, changed, nil},
		"no setting and no label":             {false, "octo/repo", "", changed, nil},
		"an empty prefix list":                {false, "octo/repo", `{"octo/repo":[]}`, changed, nil},
		"the label alone":                     {true, "octo/repo", "", []string{"a.go"}, []string{"area:fe"}},
		"the label and a prefix":              {true, "octo/repo", setting, changed, []string{"area:fe", "web/"}},
		"a setting that is not JSON holds":    {false, "octo/repo", "web/", []string{"a.go"}, []string{"WINGMAN_FRONT_END_PATHS"}},
		"a malformed setting keeps suffixes":  {false, "octo/repo", "web/", []string{"web/a.tsx"}, []string{"WINGMAN_FRONT_END_PATHS", ".tsx"}},
		"a front-end suffix":                  {false, "octo/repo", "", []string{"web/a.tsx", "web/b.css"}, []string{".tsx", ".css"}},
		"a front-end suffix in another case":  {false, "octo/repo", "", []string{"web/a.VUE"}, []string{".vue"}},
		"a repeated front-end suffix once":    {false, "octo/repo", "", []string{"a.tsx", "b.tsx"}, []string{".tsx"}},
		"a TypeScript file that is not tsx":   {false, "octo/repo", "", []string{"a.ts"}, nil},
		"no changed files and no label":       {false, "octo/repo", setting, nil, nil},
	} {
		t.Run(name, func(t *testing.T) {
			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			if got := frontEnd(logger, tt.labelled, tt.repository, tt.config, tt.changed); !slices.Equal(got, tt.want) {
				t.Fatalf("frontEnd = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestEveryFrontEndFileTypeMarksAChange(t *testing.T) {
	for _, suffix := range []string{".css", ".html", ".jsx", ".scss", ".svelte", ".templ", ".tsx", ".vue"} {
		if got := frontEnd(quietLogger(), false, "octo/repo", "", []string{"docs/a.md", "app/page" + suffix}); !slices.Equal(got, []string{suffix}) {
			t.Errorf("marks for a %s file = %v, want it named", suffix, got)
		}
	}
}

func TestPRBodyNamesWhatHeldAFrontEndChange(t *testing.T) {
	now := time.Now()
	sum := buildSummary(slog.New(slog.NewTextHandler(io.Discard, nil)),
		encodedSummary(t, "42-1", now), "42-1", prRecord.Ticket(), now)
	_, body, err := renderPR(prTemplate(t), prRecord, sum, "", "https://example.test/run", "",
		prCheck{FrontEnd: []string{"area:fe", "web/"}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "**Front-end change:** waits for the owner — matched `area:fe`, `web/`; run /fe-sweep before reading the diff") {
		t.Fatalf("body = %q, want the front-end marks named", body)
	}
	if !strings.Contains(body, frontEndBodyMarker) {
		t.Fatalf("body = %q, want the front-end marker for pr-review's recheck", body)
	}
}

func TestPRBodyMarksAFrontEndChangeWhoseChoiceIsOnWithoutSayingItWaits(t *testing.T) {
	now := time.Now()
	sum := buildSummary(slog.New(slog.NewTextHandler(io.Discard, nil)),
		encodedSummary(t, "42-1", now), "42-1", prRecord.Ticket(), now)
	_, body, err := renderPR(prTemplate(t), prRecord, sum, "", "https://example.test/run", "",
		prCheck{FrontEnd: []string{"web/"}, FrontEndOn: true})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(body, "**Front-end change:**") {
		t.Fatalf("body = %q, want no wait note while the choice is on", body)
	}
	if !strings.Contains(body, frontEndBodyMarker) {
		t.Fatalf("body = %q, want the front-end marker kept for pr-review's recheck", body)
	}
}

// The screenshots job rewrites everything from its heading to the next one, or to
// the end of a body whose last section it is.
func TestTheFrontEndMarkerOutlivesTheScreenshotsOfATemplateThatEndsWithThem(t *testing.T) {
	now := time.Now()
	sum := buildSummary(quietLogger(), encodedSummary(t, "42-1", now), "42-1", prRecord.Ticket(), now)
	head, rest, _ := strings.Cut(prTemplate(t), "## Screenshots")
	_, notes, _ := strings.Cut(rest, "## Notes")
	_, body, err := renderPR(head+"## Notes"+notes+"\n## Screenshots\n", prRecord, sum, "", "https://example.test/run", "",
		prCheck{FrontEnd: []string{"web/"}, FrontEndOn: true})
	if err != nil {
		t.Fatal(err)
	}
	shot, err := runner.ReplaceScreenshots(body, "## Screenshots\n\nshots")
	if err != nil {
		t.Fatal(err)
	}
	if !frontEndInBody(shot) {
		t.Fatalf("body = %q, want the front-end marker kept", shot)
	}
}

func TestUnreadSettingsStillHoldAFrontEndChange(t *testing.T) {
	check := prCheck{Planned: true, FrontEnd: []string{"web/", ".tsx"}}
	tk := prRecord.Ticket()
	sum := runner.Summary{Outcome: runner.OutcomeBuilt, Ready: true}
	v := decideAutoMerge(context.Background(), quietLogger(), "run-1", "octo/scratch",
		&fakeAutoMergeSwitchStore{readErr: errors.New("firestore is unreachable")}, fakeRecentRewrites{}, tk, sum, "", check)
	if v.Merge || v.FrontEndOn || v.Hold.Reason != runner.WaitAutoMergeUnread || v.WaitReason != runner.WaitFrontEnd {
		t.Fatalf("verdict = %+v, want the unread hold with the front-end wait first", v)
	}
	check.FrontEndOn = v.FrontEndOn
	if got := prOutputs("feat: x", tk, sum, "", v.Merge, false, check); got["needs_owner"] != "true" || got["auto_merge"] != "false" {
		t.Fatalf("outputs = %v, want needs_owner true and auto_merge false", got)
	}
	if fixRoundsEligible(tk, sum, "", check) {
		t.Fatal("fixRoundsEligible = true, want false while the front-end choice is unread")
	}
	_, body, err := renderPR(prTemplate(t), prRecord, sum, "", "https://example.test/run", "", check)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "**Front-end change:** waits for the owner — matched `web/`, `.tsx`") {
		t.Fatalf("body = %q, want the front-end wait with its marks", body)
	}
}

// TestPROutputsMarkAFrontEndPROrARedLoopForTheOwner holds needs_owner true
// for a front-end change, a loop that ended red for the owner, or both, and
// empty otherwise; marking a front-end PR leaves its auto-merge decision as it
// was.
func TestPROutputsMarkAFrontEndPROrARedLoopForTheOwner(t *testing.T) {
	tk := prRecord.Ticket()
	frontEnd := prCheck{Planned: true, FrontEnd: []string{"web/"}}
	for name, tt := range map[string]struct {
		sum   runner.Summary
		check prCheck
		want  string
	}{
		"red for the owner": {runner.Summary{NeedsOwner: true}, prCheck{Planned: true}, "true"},
		"front end":         {runner.Summary{Ready: true}, frontEnd, "true"},
		"front-end label":   {runner.Summary{Ready: true}, prCheck{Planned: true, FrontEnd: []string{"area:fe"}}, "true"},
		"both":              {runner.Summary{NeedsOwner: true}, frontEnd, "true"},
		"green":             {runner.Summary{Ready: true}, prCheck{Planned: true}, ""},
		"findings only":     {runner.Summary{FindingsOnly: true, ReviewFindingsOpen: 1}, prCheck{Planned: true}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			got := prOutputs("feat: x", tk, tt.sum, "", false, false, tt.check)
			if v, ok := got["needs_owner"]; !ok || v != tt.want {
				t.Fatalf("needs_owner = %q (present %v), want %q", v, ok, tt.want)
			}
			if _, ok := got["findings_open"]; ok {
				t.Fatal("prOutputs still writes findings_open, which nothing reads")
			}
		})
	}
	t.Run("a front-end PR's auto-merge decision", func(t *testing.T) {
		on := &fakeAutoMergeSwitchStore{setting: store.AutoMergeSetting{Enabled: true, Repositories: map[string]bool{"octo/scratch": true}}}
		sum := runner.Summary{Outcome: runner.OutcomeBuilt, Ready: true}
		v := decideAutoMerge(context.Background(), quietLogger(), "run-1", "octo/scratch", on, fakeRecentRewrites{}, tk, sum, "", frontEnd)
		if v.Merge || v.WaitReason != runner.WaitFrontEnd {
			t.Fatalf("verdict = %+v, want no merge and the front-end wait", v)
		}
		got := prOutputs("feat: x", tk, sum, "", v.Merge, false, frontEnd)
		if got["auto_merge"] != "false" || got["needs_owner"] != "true" {
			t.Fatalf("auto_merge = %q, needs_owner = %q; want false and true", got["auto_merge"], got["needs_owner"])
		}
	})
}

func TestAFrontEndChoiceThatIsOnMakesAFrontEndChangeEligible(t *testing.T) {
	on := &fakeAutoMergeSwitchStore{setting: store.AutoMergeSetting{
		Enabled:      true,
		Repositories: map[string]bool{"octo/scratch": true},
		FrontEnd:     map[string]bool{"octo/scratch": true},
	}}
	tk := prRecord.Ticket()
	sum := runner.Summary{Outcome: runner.OutcomeBuilt, Ready: true}
	check := prCheck{Planned: true, FrontEnd: []string{"web/"}}
	v := decideAutoMerge(context.Background(), quietLogger(), "run-1", "octo/scratch", on, fakeRecentRewrites{}, tk, sum, "", check)
	if !v.Merge || v.WaitReason != "" || !v.FrontEndOn {
		t.Fatalf("verdict = %+v, want the front-end change to merge with no wait", v)
	}
	check.FrontEndOn = v.FrontEndOn
	if got := prOutputs("feat: x", tk, sum, "", v.Merge, false, check); got["auto_merge"] != "true" || got["needs_owner"] != "" {
		t.Fatalf("auto_merge = %q, needs_owner = %q; want true and empty", got["auto_merge"], got["needs_owner"])
	}
	if !fixRoundsEligible(tk, sum, "", check) {
		t.Fatal("fixRoundsEligible = false, want a front-end change with its choice on fixed like any other PR")
	}
}

func TestSupersededOutputIsEmptyUnlessAPRIsReplaced(t *testing.T) {
	if got := supersededOutput(141); got != "141" {
		t.Fatalf("supersededOutput(141) = %q, want 141", got)
	}
	if got := supersededOutput(0); got != "" {
		t.Fatalf("supersededOutput(0) = %q, want empty", got)
	}
}

func TestRetriedOutputIsSetOnlyWhenARetryReplacedAPR(t *testing.T) {
	for _, tt := range []struct {
		superseded int
		retried    bool
		want       string
	}{{141, true, "true"}, {141, false, ""}, {0, true, ""}, {0, false, ""}} {
		if got := retriedOutput(tt.superseded, tt.retried); got != tt.want {
			t.Errorf("retriedOutput(%d, %v) = %q, want %q", tt.superseded, tt.retried, got, tt.want)
		}
	}
}

func TestPRMetaWordsASupersedeByWhyTheOwnerMadeIt(t *testing.T) {
	for name, tt := range map[string]struct {
		fields      map[string]any
		wantOutput  string
		wantInBody  string
		wantNotBody string
	}{
		"a retry": {
			map[string]any{"superseded_pr": int64(141), "superseded_by_retry": true, "operator_assisted": true, "operator_note": "Keep the old flag name."},
			"superseded_by_retry=true\n", "Supersedes #141: the owner retried this run with a note.", "chose a different option",
		},
		"a requeue after a retry": {
			map[string]any{"superseded_pr": int64(141), "superseded_by_retry": true},
			"superseded_by_retry=true\n", "Supersedes #141: the owner retried this run with a note.", "chose a different option",
		},
		"a chosen option": {
			map[string]any{"superseded_pr": int64(141)},
			"superseded_by_retry=\n", "Supersedes #141: the owner chose a different option.", "retried this run",
		},
		"a retry that replaced no PR": {
			map[string]any{"operator_assisted": true, "operator_note": "Keep the old flag name."},
			"superseded_by_retry=\n", "", "Supersedes",
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, runID, jobs := retriedRun(t, tt.fields)
			out := jobs("pr-meta", "-run-id", runID, "-repository", "octo/scratch", "-template", filepath.Join("..", "..", runner.DefaultPRTemplate))
			if !strings.Contains(out, tt.wantOutput) || !strings.Contains(out, tt.wantInBody) || strings.Contains(out, tt.wantNotBody) {
				t.Fatalf("outputs = %q, want %q and %q, and not %q", out, tt.wantOutput, tt.wantInBody, tt.wantNotBody)
			}
		})
	}
}

func TestFixRoundsEligible(t *testing.T) {
	for _, tt := range []struct {
		name, size, failedGate string
		edit                   func(*runner.Summary)
		check                  prCheck
		want                   bool
	}{
		{"size L is", "L", "", nil, prCheck{Planned: true}, true},
		{"an unplanned L run is not", "L", "", nil, prCheck{}, false},
		{"a draft is not", "M", "", func(s *runner.Summary) { s.Ready = false }, prCheck{Planned: true}, false},
		{"a findings-only run is", "M", "", func(s *runner.Summary) { s.Ready, s.FindingsOnly, s.ReviewFindingsOpen = false, true, 1 }, prCheck{Planned: true}, true},
		{"a failed gate is not", "M", "test", nil, prCheck{Planned: true}, false},
		{"an out-of-plan edit is", "M", "", nil, prCheck{Planned: true, OutOfPlan: []string{"extra.go"}}, true},
		{"a front-end change is not", "M", "", nil, prCheck{Planned: true, FrontEnd: []string{"web/"}}, false},
		{"size M with no plan is not", "M", "", nil, prCheck{}, false},
		{"size M with a plan is", "M", "", nil, prCheck{Planned: true}, true},
		{"size M with a summary-only plan is", "M", "", nil, prCheck{Planned: true, UnrecordedPlan: true}, true},
		{"size S with no plan is", "S", "", nil, prCheck{}, true},
		{"an unconfirmed decision alone is", "M", "", nil, prCheck{Planned: true, Provisional: []runner.Provisional{{Question: "Q?", Choice: "A"}}}, true},
		{"unread decisions alone are", "M", "", nil, prCheck{Planned: true, ProvisionalUnread: true}, true},
		{"a workflow file in the write set is", "M", "", nil, prCheck{Planned: true, Changed: []string{".github/workflows/ci.yml"}}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sum := runner.Summary{Outcome: runner.OutcomeBuilt, Ready: true}
			if tt.edit != nil {
				tt.edit(&sum)
			}
			tk := prRecord.Ticket()
			tk.Size = tt.size
			if got := fixRoundsEligible(tk, sum, tt.failedGate, tt.check); got != tt.want {
				t.Fatalf("fixRoundsEligible = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestFixRoundsEligibleIgnoresTheAutoMergeDecision: a PR that auto-merge refuses
// for its switch, a hold or an unconfirmed decision is still given fix rounds.
func TestFixRoundsEligibleIgnoresTheAutoMergeDecision(t *testing.T) {
	sum := runner.Summary{Outcome: runner.OutcomeBuilt, Ready: true}
	tk := prRecord.Ticket()
	tk.Size = "M"
	check := prCheck{Planned: true}
	hold := autoMergeHold{Reason: runner.WaitEscapedPR, Detail: "octo/scratch#341 was reverted"}
	unconfirmed := prCheck{Planned: true, Provisional: []runner.Provisional{{Question: "Q?", Choice: "A"}}}
	for name, merges := range map[string]bool{
		"the switch off":          autoMerge(false, tk, sum, "", check, autoMergeHold{}),
		"a hold":                  autoMerge(true, tk, sum, "", check, hold),
		"an unconfirmed decision": autoMerge(true, tk, sum, "", unconfirmed, autoMergeHold{}),
	} {
		if merges {
			t.Fatalf("%s: autoMerge = true, want the case where auto-merge refuses", name)
		}
	}
	if !fixRoundsEligible(tk, sum, "", check) || !fixRoundsEligible(tk, sum, "", unconfirmed) {
		t.Fatal("fixRoundsEligible = false for a PR only auto-merge refuses, want true")
	}
}

// TestRenderPRNamesDroppedWorkflowChanges: the PR body carries the dropped
// workflow files and lines from the build's summary.
func TestRenderPRNamesDroppedWorkflowChanges(t *testing.T) {
	now := time.Now()
	sum := buildSummary(slog.New(slog.NewTextHandler(io.Discard, nil)),
		encodedSummary(t, "42-1", now, func(s *runner.Summary) {
			s.Ready = true
			s.WorkflowChanges = []runner.WorkflowChange{{
				Path:  ".github/workflows/ci.yml",
				Lines: []string{"-on: push", "+on: pull_request"},
			}}
		}), "42-1", prRecord.Ticket(), now)
	_, body, err := renderPR(prTemplate(t), prRecord, sum, "", "https://example.test/run", "", prCheck{Planned: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"**Workflow changes dropped:**",
		"`.github/workflows/ci.yml`\n\n```diff\n-on: push\n+on: pull_request\n```",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("body lacks %q:\n%s", want, body)
		}
	}
}

// Only a resolved repair opens a red build ready and eligible to merge. It carries the owner's label
// too, which pr-review-post takes off once a review grades nothing high and which holds the merge
// when one gives no verdict.
func TestAGateRepairReleasesThePROnlyWhenItResolved(t *testing.T) {
	tk := prRecord.Ticket()
	for build, start := range map[string]runner.Summary{"red after its review": {NeedsOwner: true}, "red before any review": {ChecksFailed: true}} {
		for _, outcome := range []runner.RebaseRepairOutcome{runner.RebaseRepairResolved, runner.RebaseRepairRejected, runner.RebaseRepairFailed, ""} {
			resolved := outcome == runner.RebaseRepairResolved
			sum, detail := afterGateRepair(start, "findings open: a; checks: test failing", outcome)
			check, gate := prCheck{Planned: true, Repaired: resolved}, outcome.GateAfter("test")
			got := prOutputs("feat: x", tk, sum, gate, autoMerge(true, tk, sum, gate, check, autoMergeHold{}), draftPR(sum, check), check)
			want := map[string]string{"auto_merge": strconv.FormatBool(resolved), "fix_rounds": strconv.FormatBool(resolved),
				"draft": strconv.FormatBool(!resolved && start.ChecksFailed), "needs_owner": needsOwnerOutput(resolved || start.NeedsOwner)}
			for name, value := range want {
				if got[name] != value {
					t.Errorf("a build %s whose repair ended %q gives %s=%q, want %q", build, outcome, name, got[name], value)
				}
			}
			if want := "findings open: a; checks: test failing"; (detail == "before the gate repair: "+want) != resolved || !strings.HasSuffix(detail, want) {
				t.Errorf("a repair that ended %q words the loop's report as %q", outcome, detail)
			}
		}
	}
	if sum, detail := afterGateRepair(runner.Summary{FindingsOnly: true}, "findings open: a", runner.RebaseRepairResolved); detail != "findings open: a" || !sum.FindingsOnly {
		t.Errorf("a build held by its findings alone became %+v, %q", sum, detail)
	}
	if sum, _ := afterGateRepair(runner.Summary{}, "", runner.RebaseRepairResolved); runReady(sum) {
		t.Error("a repair opened a build whose review errored as ready")
	}
}

func TestRenderPRSaysAGateRepairRan(t *testing.T) {
	check := prCheck{Planned: true, GateRepair: runner.GateRepairNote(runner.RebaseRepairResolved, "test", false)}
	_, body, err := renderPR(prTemplate(t), prRecord, runner.Summary{Ready: true}, "", "https://example.test/run", "", check)
	if err != nil {
		t.Fatal(err)
	}
	if want := "\n\n**Gate repair:** the `test` gate failed on the finished branch; an agent fixed it and every gate then passed. No review has read that fix"; !strings.Contains(body, want) {
		t.Fatalf("body lacks %q:\n%s", want, body)
	}
}

// TestPROutputsFixRoundsFollowEligibilityNotTheMergeDecision: whatever pr-meta
// decided about auto-merge — switch off, a hold or a rate above the guideline all
// leave merge false — the PR's fix_rounds output is its eligibility alone.
func TestPROutputsFixRoundsFollowEligibilityNotTheMergeDecision(t *testing.T) {
	sum := runner.Summary{Outcome: runner.OutcomeBuilt, Ready: true}
	for _, tt := range []struct {
		size string
		want string
	}{{"M", "true"}, {"L", "true"}} {
		for _, merge := range []bool{true, false} {
			tk := prRecord.Ticket()
			tk.Size = tt.size
			got := prOutputs("feat: x", tk, sum, "", merge, !merge, prCheck{Planned: true})
			if got["fix_rounds"] != tt.want || got["auto_merge"] != strconv.FormatBool(merge) {
				t.Fatalf("size %s, merge %v: outputs = %v, want fix_rounds %s", tt.size, merge, got, tt.want)
			}
		}
	}
}
