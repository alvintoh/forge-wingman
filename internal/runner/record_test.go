package runner

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/alvintoh/forge-wingman/internal/money"
	"github.com/alvintoh/forge-wingman/internal/providers"
)

var finalizeNow = time.Date(2026, 9, 25, 12, 0, 0, 0, time.UTC)

const (
	testRunID = "run-abc-12"
	// overflowDurationMS is one millisecond past the largest a step's recorded
	// duration can span without the milliseconds-to-duration multiplication
	// wrapping negative.
	overflowDurationMS = math.MaxInt64/int64(time.Millisecond) + 1
)

func TestCheckWorkflowRunsTheRunnersGates(t *testing.T) {
	yml, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "check.yml"))
	if err != nil {
		t.Fatal(err)
	}
	loop := regexp.MustCompile(`for g in ((?:"[a-z-]+:\$[A-Z]+" ?)+);`).FindSubmatch(yml)
	if loop == nil {
		t.Fatal("check.yml has no gate loop")
	}
	var got []string
	for _, m := range regexp.MustCompile(`"([a-z-]+):`).FindAllSubmatch(loop[1], -1) {
		got = append(got, string(m[1]))
	}
	if !slices.Equal(got, gates) {
		t.Fatalf("check.yml runs gates %v, want %v", got, gates)
	}
}

func encoded(t *testing.T, s Summary) string {
	t.Helper()
	if s.StartedAt.IsZero() {
		s.StartedAt = finalizeNow.Add(-time.Hour)
	}
	if s.Phase == "" && s.StopReason == "" {
		s.Phase = PhaseCommit
		s.Branch = BranchName(testTicket.BranchSegment(), "1-1")
		s.Steps = []Step{{
			Phase: PhaseBuild, Round: 1, Model: "opencode-go/x",
			CompletionsObject: completionsObject("1-1", PhaseBuild, 1),
			At:                finalizeNow.Add(-30 * time.Minute),
		}}
	}
	raw, err := s.Encode()
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

var seededAt = finalizeNow.Add(-2 * time.Hour)

// seeded is a store holding the record the dispatcher writes for testTicket.
func seeded(t *testing.T) fakeRecords {
	t.Helper()
	return fakeRecords{testRunID: NewRecord(testRunID, testTicket, seededAt)}
}

// fakeLedger is a Ledger that records every run it was asked to settle.
type fakeLedger struct {
	settled  []string
	attempts []*int
	err      error
}

func (l *fakeLedger) Settle(_ context.Context, runID string, attempt *int) error {
	if l.err != nil {
		return l.err
	}
	l.settled = append(l.settled, runID)
	l.attempts = append(l.attempts, attempt)
	return nil
}

func TestFinalize(t *testing.T) {
	tests := []struct {
		name        string
		summary     func(t *testing.T) string
		in          FinalizeInput
		wantOutcome Outcome
		wantReason  StopReason
		wantBuild   Outcome
	}{
		{"built and PR opened", func(t *testing.T) string { return encoded(t, Summary{Outcome: OutcomeBuilt}) },
			FinalizeInput{PRURL: "https://github.com/o/r/pull/1", RunResult: "success", PRResult: "success"},
			OutcomePROpened, "", OutcomeBuilt},
		{"built but the PR job failed", func(t *testing.T) string { return encoded(t, Summary{Outcome: OutcomeBuilt}) },
			FinalizeInput{RunResult: "success", PRResult: "failure"}, OutcomeInfraFailure, StopPRJob, OutcomeBuilt},
		{"built but the pr job refused a workflow edit", func(t *testing.T) string { return encoded(t, Summary{Outcome: OutcomeBuilt}) },
			FinalizeInput{RunResult: "success", PRResult: "failure", PRStopReason: string(StopWorkflowChange)},
			OutcomeInfraFailure, StopWorkflowChange, OutcomeBuilt},
		{"built but the pr job could not use main's checks file", func(t *testing.T) string { return encoded(t, Summary{Outcome: OutcomeBuilt}) },
			FinalizeInput{RunResult: "success", PRResult: "failure", PRStopReason: string(StopChecksConfigInvalid), PRStopDetail: "d"},
			OutcomeInfraFailure, StopChecksConfigInvalid, OutcomeBuilt},
		{"built but the rebase conflicted", func(t *testing.T) string { return encoded(t, Summary{Outcome: OutcomeBuilt}) },
			FinalizeInput{RunResult: "success", PRResult: "failure", PRStopReason: string(StopRebaseConflict)},
			OutcomeInfraFailure, StopRebaseConflict, OutcomeBuilt},
		{"built but GitHub refused its workflow push", func(t *testing.T) string { return encoded(t, Summary{Outcome: OutcomeBuilt}) },
			FinalizeInput{RunResult: "success", PRResult: "failure", PRStopReason: string(StopWorkflowPushRefused), PRStopDetail: "refused"},
			OutcomeInfraFailure, StopWorkflowPushRefused, OutcomeBuilt},
		{"built but the PR job failed for an unrecognised reason", func(t *testing.T) string { return encoded(t, Summary{Outcome: OutcomeBuilt}) },
			FinalizeInput{RunResult: "success", PRResult: "failure", PRStopReason: "something-else"},
			OutcomeInfraFailure, StopPRJob, OutcomeBuilt},
		{"a stop is kept", func(t *testing.T) string {
			return encoded(t, Summary{Outcome: OutcomeStopped, StopReason: StopProjectionMissing, Phase: PhaseProjection})
		}, FinalizeInput{RunResult: "failure", PRResult: "skipped"}, OutcomeStopped, StopProjectionMissing, OutcomeStopped},
		{"no changes is kept", func(t *testing.T) string { return encoded(t, Summary{Outcome: OutcomeNoChanges}) },
			FinalizeInput{RunResult: "success", PRResult: "skipped"}, OutcomeNoChanges, "", OutcomeNoChanges},
		{"no summary", func(*testing.T) string { return "" },
			FinalizeInput{RunResult: "failure", PRResult: "skipped"}, OutcomeInfraFailure, StopNoBuildRecord, OutcomeInfraFailure},
		{"a stop reported by a model job that succeeded", func(t *testing.T) string {
			return encoded(t, Summary{Outcome: OutcomeStopped, StopReason: StopProjectionMissing, Phase: PhaseProjection})
		}, FinalizeInput{RunResult: "success", PRResult: "skipped"}, OutcomeStopped, StopProjectionMissing, OutcomeStopped},
		{"an identity mismatch is kept", func(t *testing.T) string {
			return encoded(t, Summary{Outcome: OutcomeStopped, StopReason: StopIdentityMismatch})
		}, FinalizeInput{RunResult: "success", PRResult: "skipped"}, OutcomeStopped, StopIdentityMismatch, OutcomeStopped},
		{"a secret stop at commit is kept", func(t *testing.T) string {
			return encoded(t, Summary{Outcome: OutcomeStopped, StopReason: StopSecretInBranch, Phase: PhaseCommit,
				Branch: BranchName(testTicket.BranchSegment(), "1-1"),
				Steps: []Step{{Phase: PhaseBuild, Round: 1, Model: "opencode-go/x",
					CompletionsObject: completionsObject("1-1", PhaseBuild, 1), At: finalizeNow.Add(-30 * time.Minute)}}})
		}, FinalizeInput{RunResult: "success", PRResult: "skipped"}, OutcomeStopped, StopSecretInBranch, OutcomeStopped},
		{"an invalid summary", func(*testing.T) string { return `{"outcome":"pr-opened"}` },
			FinalizeInput{RunResult: "success", PRResult: "success", PRURL: "https://github.com/o/r/pull/1"},
			OutcomeInfraFailure, StopSummaryInvalid, OutcomeInfraFailure},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := seeded(t)
			in := tt.in
			in.RunID, in.AttemptID = testRunID, "1-1"
			in.Identity = testIdentity
			in.Summary = tt.summary(t)
			in.PRDuration = 3 * time.Second

			if _, err := Finalize(context.Background(), store, &fakeLedger{}, nil, in, finalizeNow); err != nil {
				t.Fatal(err)
			}
			got := store[testRunID]
			if got.Outcome != tt.wantOutcome || got.StopReason != tt.wantReason || got.BuildOutcome != tt.wantBuild {
				t.Fatalf("outcome = %s/%s (build %s), want %s/%s (build %s)",
					got.Outcome, got.StopReason, got.BuildOutcome, tt.wantOutcome, tt.wantReason, tt.wantBuild)
			}
			if got.JobResults["run"] != in.RunResult || got.JobResults["pr"] != in.PRResult {
				t.Fatalf("job results = %v", got.JobResults)
			}
			if got.DurationsMS["pr"] != 3000 || !got.UpdatedAt.Equal(finalizeNow) || got.PRURL != in.PRURL {
				t.Fatalf("record = %+v", got)
			}
			if got.RunID != testRunID || !reflect.DeepEqual(got.Ticket(), testTicket) {
				t.Fatalf("record lost the run or ticket: %+v", got)
			}
		})
	}
}

func TestFinalizeWritesTheSeededRecordKeepingItsTicketAndStart(t *testing.T) {
	store := seeded(t)
	in := FinalizeInput{Identity: testIdentity, RunID: testRunID, AttemptID: "1-1", Summary: encoded(t, Summary{Outcome: OutcomeBuilt}),
		RunResult: "success", PRResult: "success", PRURL: "https://github.com/o/r/pull/1"}
	if _, err := Finalize(context.Background(), store, &fakeLedger{}, nil, in, finalizeNow); err != nil {
		t.Fatal(err)
	}
	if len(store) != 1 {
		t.Fatalf("store holds %d records, want the seeded one only", len(store))
	}
	got := store[testRunID]
	if !reflect.DeepEqual(got.Ticket(), testTicket) || got.Branch != "wingman/abc-12-1-1" || got.Outcome != OutcomePROpened ||
		!got.StartedAt.Equal(seededAt) {
		t.Fatalf("record = %+v", got)
	}
}

func TestFinalizeRecordsWhyThereWasNoTicket(t *testing.T) {
	ticketless := Record{RunID: testRunID, TicketID: "ABC-12", TicketTitle: "a title and nothing else"}
	for _, tt := range []struct {
		name  string
		store fakeRecords
		want  StopReason
	}{
		{"no record", fakeRecords{}, StopRecordMissing},
		{"a record without a buildable ticket", fakeRecords{testRunID: ticketless}, StopTicketMissing},
	} {
		t.Run(tt.name, func(t *testing.T) {
			in := FinalizeInput{Identity: testIdentity, RunID: testRunID, AttemptID: "1-1", RunResult: "skipped", PRResult: "skipped"}
			rec, err := Finalize(context.Background(), tt.store, &fakeLedger{}, nil, in, finalizeNow)
			if err != nil {
				t.Fatal(err)
			}
			got := tt.store[testRunID]
			if got.Outcome != OutcomeStopped || got.StopReason != tt.want || got.StopDetail == "" || rec.Succeeded() {
				t.Fatalf("record = %s/%s %q", got.Outcome, got.StopReason, got.StopDetail)
			}
			if tt.want == StopTicketMissing && (got.TicketID != ticketless.TicketID || got.TicketTitle != ticketless.TicketTitle) {
				t.Fatalf("the ticket as read was not kept: %+v", got)
			}
		})
	}
}

// TestFinalizeNeverSettlesARunThatNeverReachedAnAgent is the regression test
// for a stop that happens before any agent runs (identity/ticket/projection
// checks) being marked settled anyway, at zero cost — which would otherwise
// enter the estimator's mean as a genuine zero-cost sample and silently pull
// every future estimate of that size down.
func TestFinalizeNeverSettlesARunThatNeverReachedAnAgent(t *testing.T) {
	ticketless := Record{RunID: testRunID, TicketID: "ABC-12", TicketTitle: "a title and nothing else"}
	in := FinalizeInput{Identity: testIdentity, RunID: testRunID, AttemptID: "1-1", RunResult: "skipped", PRResult: "skipped"}
	rec, err := Finalize(context.Background(), fakeRecords{testRunID: ticketless}, &fakeLedger{}, nil, in, finalizeNow)
	if err != nil {
		t.Fatal(err)
	}
	if rec.StopReason != StopTicketMissing {
		t.Fatalf("stop reason = %q, want %q", rec.StopReason, StopTicketMissing)
	}
	if !rec.SettledAt.IsZero() {
		t.Fatalf("settled at %v, want zero — no agent ran, so no cost could have been incurred", rec.SettledAt)
	}
}

func TestFinalizeFailsWhenTheRecordCannotBeRead(t *testing.T) {
	in := FinalizeInput{Identity: testIdentity, RunID: testRunID, AttemptID: "1-1"}
	if _, err := Finalize(context.Background(), unreadableRecords{}, &fakeLedger{}, nil, in, finalizeNow); err == nil {
		t.Fatal("Finalize wrote a record it could not read")
	}
}

type unreadableRecords struct{ fakeRecords }

func (unreadableRecords) GetRecord(context.Context, string) (Record, error) {
	return Record{}, errors.New("unavailable")
}

func TestFinalizeRecordsTheFailedGateOfAnOpenedPR(t *testing.T) {
	for report, want := range map[string]string{
		"":              "",
		"none":          "",
		"test":          "test",
		"gofmt":         "gofmt",
		"custom-gate":   "custom-gate",
		"unfinished":    gateUnnamed,
		"rm -rf":        gateUnnamed,
		"golangci-lint": "golangci-lint",
	} {
		t.Run(report, func(t *testing.T) {
			store := seeded(t)
			in := FinalizeInput{Identity: testIdentity, RunID: testRunID, AttemptID: "1-1", Summary: encoded(t, Summary{Outcome: OutcomeBuilt}),
				RunResult: "success", PRResult: "success", PRURL: "https://github.com/o/r/pull/1", CheckReport: report}
			if _, err := Finalize(context.Background(), store, &fakeLedger{}, nil, in, finalizeNow); err != nil {
				t.Fatal(err)
			}
			got := store[testRunID]
			if got.FailedGate != want || got.Outcome != OutcomePROpened {
				t.Fatalf("failed gate %q, outcome %s; want %q, pr-opened", got.FailedGate, got.Outcome, want)
			}
		})
	}
}

func TestFinalizeKeepsTheDetailOfAKeptPRJobStopOnly(t *testing.T) {
	for _, tt := range []struct {
		reason, detail, want string
	}{
		{string(StopWorkflowPushRefused), "refusing to allow a GitHub App", "refusing to allow a GitHub App"},
		{string(StopRebaseConflict), "", ""},
		{"lease-lost", "lost", ""},
	} {
		t.Run(tt.reason, func(t *testing.T) {
			store := seeded(t)
			in := FinalizeInput{Identity: testIdentity, RunID: testRunID, AttemptID: "1-1", Summary: encoded(t, Summary{Outcome: OutcomeBuilt}),
				RunResult: "success", PRResult: "failure", PRStopReason: tt.reason, PRStopDetail: tt.detail}
			if _, err := Finalize(context.Background(), store, &fakeLedger{}, nil, in, finalizeNow); err != nil {
				t.Fatal(err)
			}
			if got := store[testRunID].StopDetail; got != tt.want {
				t.Fatalf("stop detail = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestFinalizeWritesTheWholeRecordFromTheSummary(t *testing.T) {
	started := finalizeNow.Add(-10 * time.Minute)
	sum := Summary{
		Outcome: OutcomeBuilt,
		Phase:   PhaseCommit,
		Steps: []Step{{
			Phase:             PhaseBuild,
			Round:             1,
			Model:             "opencode-go/x",
			Harness:           "omp",
			Tokens:            Usage{Input: 10, Output: 2, CacheRead: 90, Cost: 0.5, Steps: 1},
			DurationMS:        1200,
			CompletionsObject: completionsObject("1-1", PhaseBuild, 1),
			At:                finalizeNow.Add(-5 * time.Minute),
		}},
		EditedFiles:   []string{"version.go"},
		DiffLines:     DiffLines{Added: 3},
		DurationsMS:   map[string]int64{"build": 1200},
		Cache:         map[string]PhaseCache{"build": {FirstFresh: 10, FirstCached: 90, CachedShare: 0.9}},
		RuleStackSHA:  testSHA,
		Branch:        BranchName(testTicket.BranchSegment(), "1-1"),
		CommitSubject: "feat(x): ABC-12 add a file",
		CommitBody:    "- add version.go",
		PRSummary:     "Adds a file.",
		StartedAt:     started,
		// The files the agent read and the largest context a request read.
		ReadFiles:         []string{"version.go", "main.go"},
		PeakContextTokens: 480000,
	}
	store := seeded(t)
	in := FinalizeInput{Identity: testIdentity, RunID: testRunID, AttemptID: "1-1", Summary: encoded(t, sum), RunResult: "success",
		PRResult: "success", PRURL: "https://github.com/o/r/pull/1"}
	if _, err := Finalize(context.Background(), store, &fakeLedger{}, nil, in, finalizeNow); err != nil {
		t.Fatal(err)
	}
	got := store[testRunID]
	if len(got.Steps) != 1 || got.Steps[0] != sum.Steps[0] || got.Tokens != sum.Steps[0].Tokens ||
		got.DiffLines != sum.DiffLines || got.RuleStackSHA != testSHA || got.Branch != sum.Branch ||
		got.DurationsMS["build"] != 1200 || !got.StartedAt.Equal(seededAt) || len(got.EditedFiles) != 1 ||
		got.Phase != PhasePR || got.CommitSubject != sum.CommitSubject || got.CommitBody != sum.CommitBody ||
		got.PRSummary != sum.PRSummary || got.Cache["build"] != sum.Cache["build"] ||
		!slices.Equal(got.ReadFiles, sum.ReadFiles) || got.PeakContextTokens != sum.PeakContextTokens {
		t.Fatalf("record = %+v", got)
	}
}

func TestFinalizeRecordsTheFixRoundsWithTheirSteps(t *testing.T) {
	round := validFixRound()
	round.Step.Tokens = Usage{Input: 7, Output: 1, Steps: 1}
	sum := validSummary()
	sum.Steps = append(sum.Steps, round.Step)
	sum.FixRounds = []ReviewFixRound{round}
	store := seeded(t)
	in := FinalizeInput{Identity: testIdentity, RunID: testRunID, AttemptID: "1-1", Summary: encoded(t, sum), RunResult: "success",
		PRResult: "success", PRURL: "https://github.com/o/r/pull/1"}
	if _, err := Finalize(context.Background(), store, &fakeLedger{}, nil, in, finalizeNow); err != nil {
		t.Fatal(err)
	}
	got := store[testRunID]
	if !reflect.DeepEqual(got.FixRounds, sum.FixRounds) || got.Tokens.Input != 7 {
		t.Fatalf("record fix rounds = %+v, tokens = %+v; want the round with its decline and counts, and its step's tokens", got.FixRounds, got.Tokens)
	}
}

func TestFinalizeSumsTokensAcrossSteps(t *testing.T) {
	sum := Summary{
		Outcome: OutcomeBuilt,
		Phase:   PhaseCommit,
		Branch:  BranchName(testTicket.BranchSegment(), "1-1"),
		Steps: []Step{
			{Phase: PhaseBuild, Round: 1, Model: "opencode-go/x", Tokens: Usage{Input: 10, Output: 2, Steps: 1},
				CompletionsObject: completionsObject("1-1", PhaseBuild, 1), At: finalizeNow.Add(-30 * time.Minute)},
			{Phase: PhaseBuild, Round: 2, Model: "opencode-go/x", Tokens: Usage{Input: 5, Output: 1, Steps: 1},
				CompletionsObject: completionsObject("1-1", PhaseBuild, 2), At: finalizeNow.Add(-20 * time.Minute)},
		},
	}
	store := seeded(t)
	in := FinalizeInput{Identity: testIdentity, RunID: testRunID, AttemptID: "1-1", Summary: encoded(t, sum),
		RunResult: "success", PRResult: "success", PRURL: "https://github.com/o/r/pull/1"}
	if _, err := Finalize(context.Background(), store, &fakeLedger{}, nil, in, finalizeNow); err != nil {
		t.Fatal(err)
	}
	got := store[testRunID]
	if want := (Usage{Input: 15, Output: 3, Steps: 2}); got.Tokens != want {
		t.Fatalf("tokens = %+v, want %+v", got.Tokens, want)
	}
}

func TestSumStepsClampsTokens(t *testing.T) {
	steps := []Step{
		{Tokens: Usage{Input: math.MaxInt64, Output: 11, Reasoning: 13, CacheRead: 17, CacheWrite: 19,
			Cost: 1.5, Steps: 2}},
		{Tokens: Usage{Input: 10, Output: -1, Reasoning: 3, CacheRead: -4, CacheWrite: 5, Cost: 0.5, Steps: 1}},
	}
	want := Usage{Input: math.MaxInt64, Output: 11, Reasoning: 16, CacheRead: 17, CacheWrite: 24,
		Cost: 2, Steps: 3}
	if got := sumSteps(steps); got != want {
		t.Fatalf("sumSteps = %+v, want %+v: a negative count reads as zero and a total saturates", got, want)
	}
}

func TestFinalizeConvergesWhenTheFailedJobIsRerun(t *testing.T) {
	store := seeded(t)
	raw := encoded(t, Summary{Outcome: OutcomeBuilt})
	steps := []struct {
		in          FinalizeInput
		wantOutcome Outcome
		wantReason  StopReason
	}{
		{FinalizeInput{RunResult: "success", PRResult: "failure"}, OutcomeInfraFailure, StopPRJob},
		{FinalizeInput{RunResult: "success", PRResult: "success", PRURL: "https://github.com/o/r/pull/2"}, OutcomePROpened, ""},
		{FinalizeInput{RunResult: "success", PRResult: "success", PRURL: "https://github.com/o/r/pull/2"}, OutcomePROpened, ""},
	}
	for i, s := range steps {
		s.in.RunID, s.in.AttemptID, s.in.Identity = testRunID, "1-1", testIdentity
		s.in.Summary = raw
		if _, err := Finalize(context.Background(), store, &fakeLedger{}, nil, s.in, finalizeNow); err != nil {
			t.Fatal(err)
		}
		got := store[testRunID]
		if got.Outcome != s.wantOutcome || got.StopReason != s.wantReason || got.BuildOutcome != OutcomeBuilt {
			t.Fatalf("step %d: %s/%s (build %s), want %s/%s", i, got.Outcome, got.StopReason, got.BuildOutcome,
				s.wantOutcome, s.wantReason)
		}
	}
}

func TestFinalizeRecordsAnUnreadableSummary(t *testing.T) {
	store := seeded(t)
	in := FinalizeInput{Identity: testIdentity, RunID: testRunID, AttemptID: "1-1", SummaryUnreadable: true, RunResult: "success", PRResult: "skipped"}
	rec, err := Finalize(context.Background(), store, &fakeLedger{}, nil, in, finalizeNow)
	if err != nil {
		t.Fatal(err)
	}
	if got := store[testRunID]; got.Outcome != OutcomeInfraFailure || got.StopReason != StopSummaryUnreadable {
		t.Fatalf("record = %s/%s", got.Outcome, got.StopReason)
	}
	if rec.Succeeded() {
		t.Fatal("an unreadable summary counted as success")
	}
}

func TestRecordSucceeded(t *testing.T) {
	for o, want := range map[Outcome]bool{
		OutcomePROpened: true, OutcomeNoChanges: true, OutcomeBuilt: false,
		OutcomeStopped: false, OutcomeAgentFailed: false, OutcomeInfraFailure: false,
	} {
		if got := (Record{Outcome: o}).Succeeded(); got != want {
			t.Errorf("%s: %v, want %v", o, got, want)
		}
	}
}

func TestReadRun(t *testing.T) {
	store := seeded(t)
	got, err := ReadRun(context.Background(), store, testRunID)
	if err != nil || !reflect.DeepEqual(got.Ticket(), testTicket) {
		t.Fatalf("ticket %+v, err %v", got.Ticket(), err)
	}
	var stopped *StopError
	if _, err := ReadRun(context.Background(), store, "another-run"); !errors.As(err, &stopped) ||
		stopped.Reason != StopRecordMissing {
		t.Fatalf("err = %v, want a record-missing stop", err)
	}
}

func TestFinalizeSettlesTheLedgerWithTheRunsActualCost(t *testing.T) {
	store := seeded(t)
	rec := store[testRunID]
	rec.Private = true
	store[testRunID] = rec

	sum := Summary{
		Outcome: OutcomeBuilt,
		Phase:   PhaseCommit,
		Branch:  BranchName(testTicket.BranchSegment(), "1-1"),
		Steps: []Step{{
			Phase: PhaseBuild, Round: 1, Model: "opencode-go/x",
			Tokens:            Usage{Input: 10, Output: 2, Cost: 0.123456, Steps: 1},
			CompletionsObject: completionsObject("1-1", PhaseBuild, 1),
			At:                finalizeNow.Add(-30 * time.Minute),
		}},
		DurationsMS: map[string]int64{"build": 90_000}, // 1.5 minutes, rounds up to 2
	}
	ledger := &fakeLedger{}
	in := FinalizeInput{Identity: testIdentity, RunID: testRunID, AttemptID: "1-1", Summary: encoded(t, sum),
		RunResult: "success", PRResult: "success", PRURL: "https://github.com/o/r/pull/1"}
	if _, err := Finalize(context.Background(), store, ledger, nil, in, finalizeNow); err != nil {
		t.Fatal(err)
	}
	got := store[testRunID]
	if !got.SettledAt.Equal(finalizeNow) {
		t.Fatalf("settled at %v, want %v", got.SettledAt, finalizeNow)
	}
	if got.SettledProviderCostMicros != 123456 {
		t.Fatalf("settled cost = %d micros, want 123456", got.SettledProviderCostMicros)
	}
	if got.SettledRunnerMinutes != 2 {
		t.Fatalf("settled minutes = %d, want 2 (90s rounds up)", got.SettledRunnerMinutes)
	}
	if !got.Private {
		t.Fatal("private was not carried from the existing record")
	}
	if !slices.Equal(ledger.settled, []string{testRunID}) {
		t.Fatalf("ledger.Settle was called with %v, want [%s]", ledger.settled, testRunID)
	}
}

func TestFinalizeSettlesTheAttemptTheRunWasClaimedAt(t *testing.T) {
	attempt := 3
	ledger := &fakeLedger{}
	in := FinalizeInput{Identity: testIdentity, RunID: testRunID, SummaryUnreadable: true, Attempt: &attempt}
	if _, err := Finalize(context.Background(), seeded(t), ledger, nil, in, finalizeNow); err != nil {
		t.Fatal(err)
	}
	if len(ledger.attempts) != 1 || ledger.attempts[0] == nil || *ledger.attempts[0] != 3 {
		t.Fatalf("settled attempts = %v, want the claim's attempt 3", ledger.attempts)
	}
}

func TestFinalizeAddsWhatEarlierAttemptsSettledToTheSettledTotals(t *testing.T) {
	store := seeded(t)
	rec := store[testRunID]
	rec.Private = true
	rec.PriorSettledProviderCostMicros, rec.PriorSettledRunnerMinutes = 1_000_000, 3
	store[testRunID] = rec
	sum := settledOn("opencode-go/x", 0.5)
	sum.DurationsMS = map[string]int64{"build": 90_000}
	in := FinalizeInput{Identity: testIdentity, RunID: testRunID, AttemptID: "1-1", Summary: encoded(t, sum),
		RunResult: "success", PRResult: "success", PRURL: "https://github.com/o/r/pull/1"}
	for range 2 {
		if _, err := Finalize(context.Background(), store, &fakeLedger{}, nil, in, finalizeNow); err != nil {
			t.Fatal(err)
		}
		got := store[testRunID]
		if got.SettledProviderCostMicros != 1_500_000 || got.SettledRunnerMinutes != 5 {
			t.Fatalf("settled = %d micros, %d minutes, want 1500000 and 5 on every finalize", got.SettledProviderCostMicros, got.SettledRunnerMinutes)
		}
		if got.PriorSettledProviderCostMicros != 1_000_000 || got.PriorSettledRunnerMinutes != 3 {
			t.Fatalf("prior = %d micros, %d minutes, want 1000000 and 3 kept", got.PriorSettledProviderCostMicros, got.PriorSettledRunnerMinutes)
		}
	}
}

// Every attempt's branch is kept on the row, so a merged PR is matched to its
// run by the branch of whichever attempt opened it: the row's own branch names
// only the latest one.
func TestFinalizeKeepsEveryAttemptsBranch(t *testing.T) {
	store := seeded(t)
	first := BranchName(testTicket.BranchSegment(), "1-1")
	second := BranchName(testTicket.BranchSegment(), "2-1")
	in := FinalizeInput{Identity: testIdentity, RunID: testRunID, AttemptID: "1-1",
		Summary: encoded(t, Summary{Outcome: OutcomeBuilt}), RunResult: "success", PRResult: "success",
		PRURL: "https://github.com/o/r/pull/1"}
	if _, err := Finalize(context.Background(), store, &fakeLedger{}, nil, in, finalizeNow); err != nil {
		t.Fatal(err)
	}
	if got := store[testRunID].Branches; !slices.Equal(got, []string{first}) {
		t.Fatalf("branches = %v, want the first attempt's %v", got, first)
	}
	sum := Summary{
		Outcome: OutcomeBuilt, Phase: PhaseCommit, Branch: second,
		Steps: []Step{{Phase: PhaseBuild, Round: 1, Model: "opencode-go/x",
			CompletionsObject: completionsObject("2-1", PhaseBuild, 1), At: finalizeNow.Add(-30 * time.Minute)}},
	}
	in = FinalizeInput{Identity: testIdentity, RunID: testRunID, AttemptID: "2-1",
		Summary: encoded(t, sum), RunResult: "success", PRResult: "success",
		PRURL: "https://github.com/o/r/pull/2"}
	for range 2 {
		// Finalized twice: a rerun of the same attempt adds its branch once.
		if _, err := Finalize(context.Background(), store, &fakeLedger{}, nil, in, finalizeNow); err != nil {
			t.Fatal(err)
		}
		got := store[testRunID]
		if !slices.Equal(got.Branches, []string{first, second}) {
			t.Fatalf("branches = %v, want both attempts' %v and %v", got.Branches, first, second)
		}
		if got.Branch != second {
			t.Fatalf("branch = %q, want the latest attempt's %q", got.Branch, second)
		}
	}
	// An attempt that pushed no branch of its own keeps the ones the row holds.
	in = FinalizeInput{Identity: testIdentity, RunID: testRunID, AttemptID: "3-1",
		SummaryUnreadable: true, RunResult: "failure"}
	if _, err := Finalize(context.Background(), store, &fakeLedger{}, nil, in, finalizeNow); err != nil {
		t.Fatal(err)
	}
	if got := store[testRunID].Branches; !slices.Equal(got, []string{first, second}) {
		t.Fatalf("branches = %v, want a stopped attempt to keep the branches the row holds", got)
	}
}

func TestFinalizeKeepsEarlierAttemptsSpendInTheWindowsWhenTheRetryNeverReachedAnAgent(t *testing.T) {
	for name, tt := range map[string]struct {
		cost    money.Micros
		minutes int64
		stamped bool
	}{
		"with earlier cost":    {cost: 1_000_000, stamped: true},
		"with earlier minutes": {minutes: 3, stamped: true},
		"with none":            {},
	} {
		t.Run(name, func(t *testing.T) {
			store := seeded(t)
			rec := store[testRunID]
			rec.PriorSettledProviderCostMicros, rec.PriorSettledRunnerMinutes = tt.cost, tt.minutes
			store[testRunID] = rec
			in := FinalizeInput{Identity: testIdentity, RunID: testRunID, AttemptID: "1-1", SummaryUnreadable: true, RunResult: "failure"}
			if _, err := Finalize(context.Background(), store, &fakeLedger{}, nil, in, finalizeNow); err != nil {
				t.Fatal(err)
			}
			got := store[testRunID]
			if got.SettledAt.IsZero() == tt.stamped {
				t.Fatalf("SettledAt = %v, want it stamped only when earlier spend is carried (%v)", got.SettledAt, tt.stamped)
			}
			if got.SettledProviderCostMicros != tt.cost || got.SettledRunnerMinutes != tt.minutes {
				t.Fatalf("settled = %d micros, %d minutes, want the carried %d and %d", got.SettledProviderCostMicros, got.SettledRunnerMinutes, tt.cost, tt.minutes)
			}
		})
	}
}

func TestBillableMinutesLeavesOutTheChecksThePhasesAlreadyHold(t *testing.T) {
	if got := BillableMinutes(map[string]int64{"build": 90_000, "checks": 60_000}); got != 2 {
		t.Fatalf("billable minutes = %d, want 2 from the build's 90s alone", got)
	}
}

func TestBillableMinutesBoundsAHugeOrNegativePhase(t *testing.T) {
	tests := []struct {
		name        string
		durationsMS map[string]int64
		want        int64
	}{
		{"one maximum phase", map[string]int64{"build": math.MaxInt64}, 100000000},
		{"two maximum phases", map[string]int64{"build": math.MaxInt64, "pr": math.MaxInt64}, 100000000},
		{"a negative phase counts as zero", map[string]int64{"build": -120_000, "pr": 60_000}, 1},
		{"a minimum phase", map[string]int64{"build": math.MinInt64}, 0},
		{"a huge checks entry", map[string]int64{"build": 60_000, "checks": math.MaxInt64}, 1},
		{"one millisecond", map[string]int64{"build": 1}, 1},
		{"one minute", map[string]int64{"build": 60_000}, 1},
		{"one minute and a millisecond", map[string]int64{"build": 60_001}, 2},
		{"no phases", map[string]int64{}, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := BillableMinutes(tt.durationsMS); got != tt.want {
				t.Fatalf("billable minutes = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestDurationsInRangeRejectsACorruptPhase(t *testing.T) {
	tests := []struct {
		name        string
		durationsMS map[string]int64
		want        bool
	}{
		{"within the bound", map[string]int64{"build": maxPhaseDuration.Milliseconds()}, true},
		{"zero", map[string]int64{"build": 0}, true},
		{"a negative phase", map[string]int64{"build": -1}, false},
		{"past the bound", map[string]int64{"build": maxPhaseDuration.Milliseconds() + 1}, false},
		{"no phases", map[string]int64{}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := DurationsInRange(tt.durationsMS); got != tt.want {
				t.Fatalf("durations in range = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestWithStopLineBoundsACorruptPhase(t *testing.T) {
	rec := Record{Phase: PhaseBuild, DurationsMS: map[string]int64{"build": math.MaxInt64}}
	want := "Stopped in build at 100000000 min, diff 0 lines."
	if got := withStopLine("", rec); got != want {
		t.Fatalf("stop line = %q, want %q", got, want)
	}
	rec.DurationsMS = map[string]int64{"build": -120_000, "projection": 60_000}
	want = "Stopped in build at 1 min, diff 0 lines."
	if got := withStopLine("", rec); got != want {
		t.Fatalf("stop line with a negative phase = %q, want %q", got, want)
	}
}

func TestWithStopLineBoundsACorruptDiff(t *testing.T) {
	rec := Record{Phase: PhaseBuild, DiffLines: DiffLines{Added: math.MaxInt64, Removed: 5}}
	want := "Stopped in build at 0 min, diff 9223372036854775807 lines."
	if got := withStopLine("", rec); got != want {
		t.Fatalf("stop line = %q, want %q", got, want)
	}
	rec.DiffLines = DiffLines{Added: -3, Removed: 1}
	want = "Stopped in build at 0 min, diff 1 line."
	if got := withStopLine("", rec); got != want {
		t.Fatalf("stop line with a negative side = %q, want %q", got, want)
	}
}

// timedStop is a build stop that ran 12.5 minutes besides its 10 minutes of
// checks, with a 30-line diff.
func timedStop(outcome Outcome, reason StopReason, detail string) Summary {
	s := stoppedIn(PhaseBuild, outcome, reason, flashModel, detail)
	s.DurationsMS = map[string]int64{"projection": 30_000, "build": 720_000, checksDuration: 600_000}
	s.DiffLines = DiffLines{Added: 20, Removed: 10}
	return s
}

const timedStopLine = "Stopped in build at 12 min, diff 30 lines."

func TestFinalizeClosesAStoppedRunsDetailWithWhereItStopped(t *testing.T) {
	tests := []struct {
		name string
		sum  Summary
		want string
	}{
		{"after an escalation detail", timedStop(OutcomeAgentFailed, StopAgentTimeout, "agent exceeded 50m0s"),
			"Next model tier: " + mimoModel + ". A `model:" + mimoModel +
				"` label on the ticket chooses it, and a retry then runs once on that tier.\n\nagent exceeded 50m0s\n\n" + timedStopLine},
		{"as the whole detail", timedStop(OutcomeStopped, StopRunBudget, ""), timedStopLine},
		{"with a one-line diff", func() Summary {
			s := timedStop(OutcomeStopped, StopRunBudget, "")
			s.DiffLines = DiffLines{Added: 1}
			return s
		}(), "Stopped in build at 12 min, diff 1 line."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if rec := finalizeStop(t, seeded(t), 0, tt.sum); rec.StopDetail != tt.want {
				t.Fatalf("stop detail = %q, want %q", rec.StopDetail, tt.want)
			}
		})
	}
}

func TestFinalizeCutsALongDetailToKeepTheStopLine(t *testing.T) {
	rec := finalizeStop(t, seeded(t), 0, timedStop(OutcomeStopped, StopRunBudget, strings.Repeat("é", stopDetailLimit)))
	if !strings.HasSuffix(rec.StopDetail, "\n\n"+timedStopLine) || len(rec.StopDetail) > stopDetailLimit ||
		!utf8.ValidString(rec.StopDetail) {
		t.Fatalf("stop detail ends %q (%d bytes), want the stop line within the limit", rec.StopDetail[len(rec.StopDetail)-60:], len(rec.StopDetail))
	}
}

func TestFinalizeAddsNoStopLineWithoutABuildThatStopped(t *testing.T) {
	durations := map[string]int64{"build": 720_000}
	tests := []struct {
		name string
		raw  func(t *testing.T) string
		pr   string
	}{
		{"no summary", func(*testing.T) string { return "" }, "skipped"},
		{"a built run whose PR job failed", func(t *testing.T) string {
			return encoded(t, Summary{Outcome: OutcomeBuilt, DurationsMS: durations})
		}, "failure"},
		{"a run with no changes", func(t *testing.T) string {
			return encoded(t, Summary{Outcome: OutcomeNoChanges, DurationsMS: durations})
		}, "skipped"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := FinalizeInput{Identity: testIdentity, RunID: testRunID, AttemptID: "1-1", Summary: tt.raw(t),
				RunResult: "success", PRResult: tt.pr}
			rec, err := Finalize(context.Background(), seeded(t), &fakeLedger{}, nil, in, finalizeNow)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(rec.StopDetail, "Stopped in") {
				t.Fatalf("stop detail = %q, want no stop line", rec.StopDetail)
			}
		})
	}
}

func TestFinalizeZeroesSettledRunnerMinutesForAPublicTarget(t *testing.T) {
	store := seeded(t) // Private defaults to false
	sum := Summary{
		Outcome: OutcomeBuilt, Phase: PhaseCommit, Branch: BranchName(testTicket.BranchSegment(), "1-1"),
		Steps: []Step{{Phase: PhaseBuild, Round: 1, Model: "opencode-go/x", Tokens: Usage{Cost: 1},
			CompletionsObject: completionsObject("1-1", PhaseBuild, 1), At: finalizeNow.Add(-30 * time.Minute)}},
		DurationsMS: map[string]int64{"build": 120_000},
	}
	in := FinalizeInput{Identity: testIdentity, RunID: testRunID, AttemptID: "1-1", Summary: encoded(t, sum),
		RunResult: "success", PRResult: "success", PRURL: "https://github.com/o/r/pull/1"}
	if _, err := Finalize(context.Background(), store, &fakeLedger{}, nil, in, finalizeNow); err != nil {
		t.Fatal(err)
	}
	if got := store[testRunID].SettledRunnerMinutes; got != 0 {
		t.Fatalf("settled runner minutes = %d, want 0 for a public target", got)
	}
}

func TestFinalizeFailsWhenTheLedgerCannotBeSettled(t *testing.T) {
	store := seeded(t)
	in := FinalizeInput{Identity: testIdentity, RunID: testRunID, AttemptID: "1-1", Summary: encoded(t, Summary{Outcome: OutcomeBuilt}),
		RunResult: "success", PRResult: "success", PRURL: "https://github.com/o/r/pull/1"}
	ledger := &fakeLedger{err: errors.New("firestore unreachable")}
	if _, err := Finalize(context.Background(), store, ledger, nil, in, finalizeNow); err == nil {
		t.Fatal("Finalize succeeded despite the ledger failing to settle")
	}
}

func TestFinalizeRecordsAnIdentityMismatchAheadOfEverythingElse(t *testing.T) {
	for _, tt := range []struct {
		name  string
		store fakeRecords
		in    FinalizeInput
	}{
		{"the model job never ran", seeded(t), FinalizeInput{RunResult: "skipped", PRResult: "skipped"}},
		{"no record either", fakeRecords{}, FinalizeInput{RunResult: "skipped", PRResult: "skipped"}},
		{"a build that opened a PR", seeded(t), FinalizeInput{Summary: encoded(t, Summary{Outcome: OutcomeBuilt}),
			RunResult: "success", PRResult: "success", PRURL: "https://github.com/o/r/pull/1"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			in := tt.in
			in.RunID, in.AttemptID = testRunID, "1-1"
			in.Identity = Identity{Account: "work-account", Owner: "octo"}
			rec, err := Finalize(context.Background(), tt.store, &fakeLedger{}, nil, in, finalizeNow)
			if err != nil {
				t.Fatal(err)
			}
			got := tt.store[testRunID]
			if got.Outcome != OutcomeStopped || got.StopReason != StopIdentityMismatch || rec.Succeeded() {
				t.Fatalf("record = %s/%s", got.Outcome, got.StopReason)
			}
		})
	}
}

func TestFinalizeCarriesTheModelLabelsFromTheExistingRecord(t *testing.T) {
	store := seeded(t)
	rec := store[testRunID]
	rec.ModelLabels = ModelLabels{Build: "p/a", Review: "p/b", Plan: []string{"p/c", "p/d"}}
	rec.Plan = "p"
	store[testRunID] = rec
	in := FinalizeInput{Identity: testIdentity, RunID: testRunID, AttemptID: "1-1", Summary: "",
		RunResult: "failure", PRResult: "skipped"}
	if _, err := Finalize(context.Background(), store, &fakeLedger{}, nil, in, finalizeNow); err != nil {
		t.Fatal(err)
	}
	if got := store[testRunID].ModelLabels; got.Build != "p/a" || got.Review != "p/b" || !slices.Equal(got.Plan, []string{"p/c", "p/d"}) {
		t.Fatalf("model labels = %+v, want the ticket's carried through finalize", got)
	}
	if got := store[testRunID].Plan; got != "p" {
		t.Fatalf("plan %q, want the claim's carried through finalize", got)
	}
}

func TestFinalizeCarriesTheDecisionModeTheRunWasClaimedWith(t *testing.T) {
	store := seeded(t)
	rec := store[testRunID]
	rec.DecisionMode = DecisionAutopilot
	store[testRunID] = rec
	in := FinalizeInput{Identity: testIdentity, RunID: testRunID, AttemptID: "1-1", Summary: "",
		RunResult: "failure", PRResult: "skipped"}
	if _, err := Finalize(context.Background(), store, &fakeLedger{}, nil, in, finalizeNow); err != nil {
		t.Fatal(err)
	}
	if got := store[testRunID].DecisionMode; got != "autopilot" {
		t.Fatalf("decision mode = %q, want autopilot carried through finalize", got)
	}
}

func TestFinalizeCarriesWhyTheRunWasBuiltAgain(t *testing.T) {
	store := seeded(t)
	rec := store[testRunID]
	rec.ResumeNote = "built again"
	store[testRunID] = rec
	in := FinalizeInput{Identity: testIdentity, RunID: testRunID, AttemptID: "1-1", RunResult: "failure", PRResult: "skipped"}
	if _, err := Finalize(context.Background(), store, &fakeLedger{}, nil, in, finalizeNow); err != nil {
		t.Fatal(err)
	}
	if got := store[testRunID].ResumeNote; got != "built again" {
		t.Fatalf("resume note = %q, want it carried through finalize", got)
	}
}

func TestFinalizeKeepsTheWaitReasonAndTheOwnersMerge(t *testing.T) {
	store := seeded(t)
	rec := store[testRunID]
	rec.WaitReason, rec.MergedSHA, rec.MergedByOwnerAt = WaitFrontEnd, "abc123", finalizeNow
	store[testRunID] = rec
	in := FinalizeInput{Identity: testIdentity, RunID: testRunID, AttemptID: "1-1", Summary: "",
		RunResult: "failure", PRResult: "skipped"}
	if _, err := Finalize(context.Background(), store, &fakeLedger{}, nil, in, finalizeNow); err != nil {
		t.Fatal(err)
	}
	got := store[testRunID]
	if got.WaitReason != WaitFrontEnd || got.MergedSHA != "abc123" || !got.MergedByOwnerAt.Equal(finalizeNow) {
		t.Fatalf("wait reason %q, merged %q at %v, want all three carried through finalize", got.WaitReason, got.MergedSHA, got.MergedByOwnerAt)
	}
}

func TestFinalizeKeepsTheOwnersCancel(t *testing.T) {
	store := seeded(t)
	rec := store[testRunID]
	rec.CancelledByOwnerAt, rec.CancelledBy = finalizeNow, "owner@example.com"
	store[testRunID] = rec
	in := FinalizeInput{Identity: testIdentity, RunID: testRunID, AttemptID: "1-1", Summary: "",
		RunResult: "failure", PRResult: "skipped"}
	if _, err := Finalize(context.Background(), store, &fakeLedger{}, nil, in, finalizeNow); err != nil {
		t.Fatal(err)
	}
	got := store[testRunID]
	if got.CancelledBy != "owner@example.com" || !got.CancelledByOwnerAt.Equal(finalizeNow) {
		t.Fatalf("cancelled by %q at %v, want both carried through finalize", got.CancelledBy, got.CancelledByOwnerAt)
	}
}

func TestFinalizeRecordsTheSampleAndTheAutoMergeRequest(t *testing.T) {
	for _, tt := range []struct {
		runID              string
		autoMerge, sampled bool
	}{
		{testRunID, true, false},
		{"run-0", false, true},
	} {
		store := fakeRecords{tt.runID: NewRecord(tt.runID, testTicket, seededAt)}
		in := FinalizeInput{Identity: testIdentity, RunID: tt.runID, AttemptID: "1-1", Summary: "",
			RunResult: "failure", PRResult: "skipped", AutoMerge: tt.autoMerge}
		if _, err := Finalize(context.Background(), store, &fakeLedger{}, nil, in, finalizeNow); err != nil {
			t.Fatal(err)
		}
		if got := store[tt.runID]; got.Sampled != tt.sampled || got.AutoMerge != tt.autoMerge {
			t.Errorf("%s: sampled %v, auto-merge %v, want %v, %v", tt.runID, got.Sampled, got.AutoMerge, tt.sampled, tt.autoMerge)
		}
	}
}

func TestPhaseModelIsTheOneModelOfThePhase(t *testing.T) {
	for name, tt := range map[string]struct {
		steps []Step
		want  string
	}{
		"one model on every round":           {[]Step{{Phase: PhaseBuild, Model: "p/a"}, {Phase: PhaseBuild, Round: 2, Model: "p/a"}}, "p/a"},
		"two models, as after a fallback":    {[]Step{{Phase: PhaseBuild, Model: "p/a"}, {Phase: PhaseBuild, Round: 2, Model: "p/b"}}, ""},
		"no step of the phase":               {[]Step{{Phase: PhaseReview, Model: "p/r"}}, ""},
		"steps of another phase are ignored": {[]Step{{Phase: PhasePlan, Model: "p/p"}, {Phase: PhaseBuild, Model: "p/a"}, {Phase: PhaseReview, Model: "p/r"}}, "p/a"},
		"a step with no model is skipped":    {[]Step{{Phase: PhaseBuild}, {Phase: PhaseBuild, Round: 2, Model: "p/a"}}, "p/a"},
		"a later step with no model":         {[]Step{{Phase: PhaseBuild, Model: "p/a"}, {Phase: PhaseBuild, Round: 2}}, "p/a"},
		"no steps":                           {nil, ""},
	} {
		if got := PhaseModel(tt.steps, PhaseBuild); got != tt.want {
			t.Errorf("%s: PhaseModel = %q, want %q", name, got, tt.want)
		}
	}
}

func TestFinalizeCarriesTheProviderVerdictFromTheExistingRecord(t *testing.T) {
	store := seeded(t)
	rec := store[testRunID]
	rec.ProviderVerdict = providers.VerdictRestricted
	store[testRunID] = rec
	in := FinalizeInput{Identity: testIdentity, RunID: testRunID, AttemptID: "1-1", Summary: "",
		RunResult: "failure", PRResult: "skipped"}
	if _, err := Finalize(context.Background(), store, &fakeLedger{}, nil, in, finalizeNow); err != nil {
		t.Fatal(err)
	}
	if got := store[testRunID].ProviderVerdict; got != "restricted" {
		t.Fatalf("provider verdict = %q, want restricted carried from the record, not the summary", got)
	}
}

func TestFinalizeRecordsTheRunURL(t *testing.T) {
	store := seeded(t)
	in := FinalizeInput{Identity: testIdentity, RunID: testRunID, AttemptID: "1-1", Summary: "",
		RunResult: "failure", PRResult: "skipped", RunURL: "https://github.com/o/r/actions/runs/7"}
	if _, err := Finalize(context.Background(), store, &fakeLedger{}, nil, in, finalizeNow); err != nil {
		t.Fatal(err)
	}
	if got := store[testRunID].RunURL; got != "https://github.com/o/r/actions/runs/7" {
		t.Fatalf("run url = %q", got)
	}
}

// fakeTrailing is a ProviderCostReader that answers with a fixed mean and
// sample, recording what it was asked.
type fakeTrailing struct {
	mean   money.Micros
	sample int
	err    error
	calls  []trailingCall
}

// trailingCall is one ProviderTrailingCost call's arguments.
type trailingCall struct {
	plan    string
	since   time.Time
	exclude string
}

func (f *fakeTrailing) ProviderTrailingCost(_ context.Context, plan string, since time.Time, excludeRunID string) (money.Micros, int, error) {
	f.calls = append(f.calls, trailingCall{plan: plan, since: since, exclude: excludeRunID})
	if f.err != nil {
		return 0, 0, f.err
	}
	return f.mean, f.sample, nil
}

// settledOn is a built run whose one step, on model, cost cost.
func settledOn(model string, cost float64) Summary {
	return Summary{
		Outcome: OutcomeBuilt,
		Phase:   PhaseCommit,
		Branch:  BranchName(testTicket.BranchSegment(), "1-1"),
		Steps: []Step{{
			Phase: PhaseBuild, Round: 1, Model: model, Tokens: Usage{Cost: cost, Steps: 1},
			CompletionsObject: completionsObject("1-1", PhaseBuild, 1),
			At:                finalizeNow.Add(-30 * time.Minute),
		}},
	}
}

// seededOn is seeded, with the run's provider plan named.
func seededOn(t *testing.T, plan string) fakeRecords {
	t.Helper()
	store := seeded(t)
	rec := store[testRunID]
	rec.Plan = plan
	store[testRunID] = rec
	return store
}

// finalizeRun is Finalize with the identity, run and attempt every test here
// names, so only the case under test is spelled out.
func finalizeRun(t *testing.T, store fakeRecords, reader ProviderCostReader, raw string, now time.Time) Record {
	t.Helper()
	in := FinalizeInput{Identity: testIdentity, RunID: testRunID, AttemptID: "1-1", Summary: raw,
		RunResult: "success", PRResult: "success", PRURL: "https://github.com/o/r/pull/1"}
	rec, err := Finalize(context.Background(), store, &fakeLedger{}, reader, in, now)
	if err != nil {
		t.Fatal(err)
	}
	return rec
}

func TestFinalizeFlagsARunCostingWellAboveItsProvidersTrailingAverage(t *testing.T) {
	store := seededOn(t, "opencode-go")
	reader := &fakeTrailing{mean: money.Dollar, sample: 10}

	rec := finalizeRun(t, store, reader, encoded(t, settledOn("opencode-go/x", 2)), finalizeNow)
	want := "cost $2.0000 is 100% above the $1.0000 average of 10 of this provider's runs"
	if rec.CostDrift != want || store[testRunID].CostDrift != want {
		t.Fatalf("cost drift = %q (record %q), want %q", rec.CostDrift, store[testRunID].CostDrift, want)
	}
	if len(reader.calls) != 1 {
		t.Fatalf("the provider was asked %d times, want once", len(reader.calls))
	}
	call := reader.calls[0]
	if call.plan != "opencode-go" || call.exclude != testRunID || !call.since.Equal(finalizeNow.Add(-TrailingWindow)) {
		t.Fatalf("asked for %+v, want this run's plan over the trailing window with the run itself left out", call)
	}
}

// TestFinalizeFlagsOnlyARunPastTheDriftThreshold pins the 25% band itself, at
// its own boundary: a run exactly a quarter above the average is not flagged,
// and one cent of a micro past it is.
func TestFinalizeFlagsOnlyARunPastTheDriftThreshold(t *testing.T) {
	for name, tt := range map[string]struct {
		cost      float64
		wantDrift bool
	}{
		"well above the average": {2, true},
		"just past the band":     {1.2501, true},
		"exactly at the band":    {1.25, false},
		"inside the band":        {1.1, false},
		"below the average":      {0.5, false},
	} {
		t.Run(name, func(t *testing.T) {
			store := seededOn(t, "opencode-go")
			reader := &fakeTrailing{mean: money.Dollar, sample: 10}

			rec := finalizeRun(t, store, reader, encoded(t, settledOn("opencode-go/x", tt.cost)), finalizeNow)
			if got := rec.CostDrift != ""; got != tt.wantDrift {
				t.Fatalf("cost drift = %q at $%v against a $1 average, want flagged %v", rec.CostDrift, tt.cost, tt.wantDrift)
			}
			if store[testRunID].CostDrift != rec.CostDrift {
				t.Fatalf("recorded %q, want the returned %q", store[testRunID].CostDrift, rec.CostDrift)
			}
		})
	}
}

func TestFinalizeLeavesTheDriftFlagEmptyWithoutEnoughOfTheProvidersHistory(t *testing.T) {
	store := seededOn(t, "opencode-go")
	reader := &fakeTrailing{mean: money.Dollar, sample: minDriftSample - 1}

	rec := finalizeRun(t, store, reader, encoded(t, settledOn("opencode-go/x", 10)), finalizeNow)
	if rec.CostDrift != "" {
		t.Fatalf("cost drift = %q over %d settled runs, want none under %d", rec.CostDrift, reader.sample, minDriftSample)
	}
	if len(reader.calls) != 1 {
		t.Fatalf("the provider was asked %d times, want the mean to be what withheld the flag", len(reader.calls))
	}
}

func TestFinalizeLeavesTheDriftFlagEmptyWithoutAProviderToAsk(t *testing.T) {
	for name, tt := range map[string]struct {
		plan       string
		trail      *fakeTrailing
		wantAsked  bool
		wantUnread bool
	}{
		"no reader":                          {plan: "opencode-go"},
		"a history that cannot be read":      {plan: "opencode-go", trail: &fakeTrailing{err: errors.New("firestore unreachable")}, wantAsked: true, wantUnread: true},
		"no provider on the record":          {trail: &fakeTrailing{mean: money.Dollar, sample: 10}},
		"a provider history holding no cost": {plan: "opencode-go", trail: &fakeTrailing{sample: 10}, wantAsked: true},
	} {
		t.Run(name, func(t *testing.T) {
			store := seededOn(t, tt.plan)
			var reader ProviderCostReader
			if tt.trail != nil {
				reader = tt.trail
			}

			rec := finalizeRun(t, store, reader, encoded(t, settledOn("opencode-go/x", 10)), finalizeNow)
			if rec.CostDrift != "" {
				t.Fatalf("cost drift = %q, want none", rec.CostDrift)
			}
			if rec.CostDriftUnread != tt.wantUnread {
				t.Fatalf("cost drift unread = %v, want %v", rec.CostDriftUnread, tt.wantUnread)
			}
			if !rec.SettledAt.Equal(finalizeNow) {
				t.Fatalf("settled at %v, want the run still settled with the comparison withheld", rec.SettledAt)
			}
			if tt.trail != nil && (len(tt.trail.calls) > 0) != tt.wantAsked {
				t.Fatalf("the provider was asked %d times, want asked %v", len(tt.trail.calls), tt.wantAsked)
			}
		})
	}
}

func TestFinalizeNeverComparesARunThatNeverReachedAnAgent(t *testing.T) {
	store := seededOn(t, "opencode-go")
	reader := &fakeTrailing{mean: money.Dollar, sample: 10}

	in := FinalizeInput{Identity: testIdentity, RunID: testRunID, AttemptID: "1-1", RunResult: "failure", PRResult: "skipped"}
	rec, err := Finalize(context.Background(), store, &fakeLedger{}, reader, in, finalizeNow)
	if err != nil {
		t.Fatal(err)
	}
	if rec.CostDrift != "" || len(reader.calls) != 0 {
		t.Fatalf("cost drift = %q over %d reads, want a run with no cost left out of the comparison", rec.CostDrift, len(reader.calls))
	}
}

func TestFinalizeTagsTheRunWithTheTimeOfUseItsStepsFellIn(t *testing.T) {
	const priced, free = "opencode-go/deepseek-v4.1-flash", "gemini/gemini-3.8-flash"
	// A Monday, inside the priced card's own 01:00-04:00 UTC window.
	peak := time.Date(2026, 9, 28, 2, 0, 0, 0, time.UTC)
	// The same Monday, outside every window.
	offPeak := time.Date(2026, 9, 28, 5, 0, 0, 0, time.UTC)
	for name, tt := range map[string]struct {
		model string
		at    time.Time
		want  string
	}{
		"a step priced at peak":                  {priced, peak, TimeOfUsePeak},
		"a step priced off peak":                 {priced, offPeak, TimeOfUseOffPeak},
		"a plan that does not price by the hour": {free, peak, ""},
	} {
		t.Run(name, func(t *testing.T) {
			started, now := tt.at.Add(-time.Hour), tt.at.Add(time.Hour)
			store := fakeRecords{testRunID: NewRecord(testRunID, testTicket, started)}
			sum := Summary{
				Outcome: OutcomeBuilt, Phase: PhaseCommit, Branch: BranchName(testTicket.BranchSegment(), "1-1"),
				Steps: []Step{{
					Phase: PhaseBuild, Round: 1, Model: tt.model, Tokens: Usage{Cost: 1, Steps: 1},
					CompletionsObject: completionsObject("1-1", PhaseBuild, 1), At: tt.at,
				}},
				StartedAt: started,
			}

			rec := finalizeRun(t, store, nil, encoded(t, sum), now)
			if rec.TimeOfUse != tt.want {
				t.Fatalf("time of use = %q, want %q", rec.TimeOfUse, tt.want)
			}
			if store[testRunID].TimeOfUse != tt.want {
				t.Fatalf("recorded %q, want %q", store[testRunID].TimeOfUse, tt.want)
			}
		})
	}
}

func TestTimeOfUseIsTheBucketTheRunsOwnStepsFellIn(t *testing.T) {
	const priced = "opencode-go/deepseek-v4.1-flash"
	peak := time.Date(2026, 9, 28, 2, 0, 0, 0, time.UTC)    // a Monday, inside the card's 01:00-04:00 window
	offPeak := time.Date(2026, 9, 28, 5, 0, 0, 0, time.UTC) // the same Monday, outside every window
	weekend := time.Date(2026, 9, 26, 2, 0, 0, 0, time.UTC) // a Saturday, inside the hours but never at peak
	// Ten minutes before the same Monday's 01:00 window opens, so a step that
	// starts here and runs on is charged at peak for the part inside it.
	beforePeak := time.Date(2026, 9, 28, 0, 50, 0, 0, time.UTC)
	for name, tt := range map[string]struct {
		steps []Step
		want  string
	}{
		"a step priced at peak":                       {[]Step{{Model: priced, At: peak}}, TimeOfUsePeak},
		"a step priced off peak":                      {[]Step{{Model: priced, At: offPeak}}, TimeOfUseOffPeak},
		"a step that runs into a peak window":         {[]Step{{Model: priced, At: beforePeak, DurationMS: 20 * 60 * 1000}}, TimeOfUsePeak},
		"a step that ends before the window opens":    {[]Step{{Model: priced, At: beforePeak, DurationMS: 5 * 60 * 1000}}, TimeOfUseOffPeak},
		"a step whose duration overflows at peak":     {[]Step{{Model: priced, At: peak, DurationMS: overflowDurationMS}}, TimeOfUsePeak},
		"a step whose duration overflows off peak":    {[]Step{{Model: priced, At: offPeak, DurationMS: overflowDurationMS}}, TimeOfUseOffPeak},
		"a weekend step inside the hours":             {[]Step{{Model: priced, At: weekend}}, TimeOfUseOffPeak},
		"any peak step wins over the rest":            {[]Step{{Model: priced, At: offPeak}, {Model: priced, At: peak}}, TimeOfUsePeak},
		"a plan that does not price by the hour":      {[]Step{{Model: "gemini/gemini-3.8-flash", At: peak}}, ""},
		"a model no plan prices":                      {[]Step{{Model: "nowhere/nothing", At: peak}}, ""},
		"a step whose time is unknown prices at peak": {[]Step{{Model: priced}}, TimeOfUsePeak},
		"no steps at all":                             {nil, ""},
	} {
		t.Run(name, func(t *testing.T) {
			if got := timeOfUse(tt.steps); got != tt.want {
				t.Fatalf("time of use = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestSystemicClassifiesEveryStopReason reads every StopReason record.go
// declares, so a new one cannot go unclassified.
func TestSystemicClassifiesEveryStopReason(t *testing.T) {
	src, err := os.ReadFile("record.go")
	if err != nil {
		t.Fatal(err)
	}
	want := map[StopReason][2]bool{
		"credential-absent":   {true, true},
		"identity-mismatch":   {true, true},
		"allowance-exhausted": {true, true},
		"model-unavailable":   {true, false},
		"provider-setting":    {true, true},
	}
	declared := regexp.MustCompile(`Stop\w+\s+StopReason = "([a-z-]+)"`).FindAllSubmatch(src, -1)
	if len(declared) < len(want) {
		t.Fatalf("found %d stop reasons in record.go", len(declared))
	}
	for _, m := range declared {
		reason := StopReason(m[1])
		notify, trips := Record{StopReason: reason}.Systemic()
		if w := want[reason]; notify != w[0] || trips != w[1] {
			t.Errorf("%s: notify %v, trips %v; want %v, %v", reason, notify, trips, w[0], w[1])
		}
	}
	if notify, trips := (Record{}).Systemic(); notify || trips {
		t.Fatal("a run with no stop notified")
	}
}

func TestTheFrontEndLabelSurvivesTheRecordAndItsFinalization(t *testing.T) {
	tk := testTicket
	tk.FrontEnd = true
	rec := NewRecord(testRunID, tk, seededAt)
	if !rec.Ticket().FrontEnd {
		t.Fatal("a new record dropped the ticket's front-end label")
	}
	store := fakeRecords{testRunID: rec}
	in := FinalizeInput{Identity: testIdentity, RunID: testRunID, AttemptID: "1-1", Summary: encoded(t, Summary{Outcome: OutcomeBuilt}),
		RunResult: "success", PRResult: "success", PRURL: "https://github.com/o/r/pull/1"}
	if _, err := Finalize(context.Background(), store, &fakeLedger{}, nil, in, finalizeNow); err != nil {
		t.Fatal(err)
	}
	if !store[testRunID].Ticket().FrontEnd {
		t.Fatal("finalizing the record dropped the ticket's front-end label")
	}
}

func TestKnownPhase(t *testing.T) {
	for _, p := range []Phase{PhaseProjection, PhaseWorktree, PhaseAgentStart, PhasePlan, PhaseBuild, PhaseReview, PhaseFixReview, PhaseFix,
		PhaseRebase, "gate-repair", PhaseCommit, PhasePR, PhaseHandoff} {
		if !KnownPhase(p) {
			t.Errorf("KnownPhase(%q) = false, want true", p)
		}
	}
	for _, p := range []Phase{"", "hacking", "Build"} {
		if KnownPhase(p) {
			t.Errorf("KnownPhase(%q) = true, want false", p)
		}
	}
}

func TestFinalizeRecordsTheRebaseRepairRound(t *testing.T) {
	tests := []struct {
		name        string
		outcome     RebaseRepairOutcome
		took        time.Duration
		wantOutcome RebaseRepairOutcome
		wantMS      int64
		wantTime    bool
	}{
		{"a resolved round and its time", RebaseRepairResolved, 95 * time.Second, RebaseRepairResolved, 95_000, true},
		{"a failed round and its time", RebaseRepairFailed, 8 * time.Minute, RebaseRepairFailed, 480_000, true},
		{"a rejected round and its time", RebaseRepairRejected, 3 * time.Minute, RebaseRepairRejected, 180_000, true},
		{"a round at the repair job's timeout", RebaseRepairFailed, 35 * time.Minute, RebaseRepairFailed, 2_100_000, true},
		{"no round", "", 95 * time.Second, "", 0, false},
		{"an outcome outside the set", "merged", 95 * time.Second, "", 0, false},
		{"a round with no time", RebaseRepairFailed, 0, RebaseRepairFailed, 0, false},
		{"a negative time", RebaseRepairResolved, -time.Second, RebaseRepairResolved, 0, false},
		{"a time past the repair job's timeout", RebaseRepairResolved, 35*time.Minute + time.Second, RebaseRepairResolved, 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := seeded(t)
			in := FinalizeInput{RunID: testRunID, AttemptID: "1-1", Identity: testIdentity,
				Summary: encoded(t, Summary{Outcome: OutcomeBuilt}), RunResult: "success", PRResult: "failure",
				PRStopReason: string(StopRebaseConflict), RebaseRepair: tt.outcome, RebaseRepairDuration: tt.took}
			if _, err := Finalize(context.Background(), store, &fakeLedger{}, nil, in, finalizeNow); err != nil {
				t.Fatal(err)
			}
			got := store[testRunID]
			if got.RebaseRepair != tt.wantOutcome {
				t.Fatalf("rebase repair = %q, want %q", got.RebaseRepair, tt.wantOutcome)
			}
			ms, ok := got.DurationsMS[string(PhaseRebase)]
			if ok != tt.wantTime || ms != tt.wantMS {
				t.Fatalf("durations_ms.rebase = %d (set %v), want %d (set %v)", ms, ok, tt.wantMS, tt.wantTime)
			}
		})
	}
}

func TestFinalizeRecordsTheGateRepair(t *testing.T) {
	for name, tt := range map[string]struct {
		outcome  RebaseRepairOutcome
		took     time.Duration
		wantGate string
		want     RebaseRepairOutcome
		wantMS   int64
	}{
		"resolved leaves no failed gate": {RebaseRepairResolved, 95 * time.Second, "", RebaseRepairResolved, 95_000},
		"rejected keeps it":              {RebaseRepairRejected, 95 * time.Second, "test", RebaseRepairRejected, 95_000},
		"failed keeps it":                {RebaseRepairFailed, 35 * time.Minute, "test", RebaseRepairFailed, 2_100_000},
		"none ran":                       {"", 0, "test", "", 0},
		"an outcome outside the set":     {"green", time.Minute, "test", "", 0},
		"a time past the job's timeout":  {RebaseRepairFailed, 36 * time.Minute, "test", RebaseRepairFailed, 0},
	} {
		t.Run(name, func(t *testing.T) {
			store := seeded(t)
			in := FinalizeInput{RunID: testRunID, AttemptID: "1-1", Identity: testIdentity,
				Summary: encoded(t, Summary{Outcome: OutcomeBuilt}), RunResult: "success", PRResult: "success", PRURL: "https://github.com/octo/scratch/pull/1",
				CheckReport: "test", GateRepair: tt.outcome, GateRepairDuration: tt.took}
			if _, err := Finalize(context.Background(), store, &fakeLedger{}, nil, in, finalizeNow); err != nil {
				t.Fatal(err)
			}
			got := store[testRunID]
			if got.GateRepair != tt.want || got.FailedGate != tt.wantGate || got.DurationsMS["gate-repair"] != tt.wantMS || got.RebaseRepair != "" {
				t.Fatalf("gate_repair %q, failed_gate %q, durations %v, rebase_repair %q; want %q, %q and %d ms",
					got.GateRepair, got.FailedGate, got.DurationsMS, got.RebaseRepair, tt.want, tt.wantGate, tt.wantMS)
			}
		})
	}
}

func TestRebaseRepairOutcomeValid(t *testing.T) {
	for _, o := range []RebaseRepairOutcome{RebaseRepairResolved, RebaseRepairRejected, RebaseRepairFailed} {
		if !o.Valid() {
			t.Errorf("%q.Valid() = false, want true", o)
		}
	}
	for _, o := range []RebaseRepairOutcome{"", "Resolved", "skipped", "resolved ", "rejected\n"} {
		if o.Valid() {
			t.Errorf("%q.Valid() = true, want false", o)
		}
	}
}

// TestRebaseRepairOutcomeFromFallsBackToTheRound is the run whose pr job never
// reached its rebase: a round that ran records failed, since nothing it wrote was
// pushed, and the pr job's own verdict always wins.
func TestRebaseRepairOutcomeFromFallsBackToTheRound(t *testing.T) {
	tests := []struct {
		pr   RebaseRepairOutcome
		job  string
		want RebaseRepairOutcome
	}{
		{"", "success", RebaseRepairFailed},
		{"", "failure", RebaseRepairFailed},
		{"", "skipped", ""},
		{"", "", ""},
		{"", "cancelled", ""},
		{RebaseRepairResolved, "success", RebaseRepairResolved},
		{RebaseRepairRejected, "success", RebaseRepairRejected},
		{RebaseRepairFailed, "failure", RebaseRepairFailed},
	}
	for _, tt := range tests {
		if got := RebaseRepairOutcomeFrom(tt.pr, tt.job); got != tt.want {
			t.Errorf("RebaseRepairOutcomeFrom(%q, %q) = %q, want %q", tt.pr, tt.job, got, tt.want)
		}
	}
}
