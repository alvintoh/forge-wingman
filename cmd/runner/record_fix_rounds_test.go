package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/alvintoh/forge-wingman/internal/runner"
	"github.com/alvintoh/forge-wingman/internal/store"
)

// fakeFixRecorder records what the record step writes, in order.
type fakeFixRecorder struct {
	calls     []string
	reason    runner.WaitReason
	detail    string
	merged    []runner.ReviewFixRound
	waitErr   error
	mergeErr  error
	waitRunID string
}

func (f *fakeFixRecorder) SetWaitReason(_ context.Context, id string, reason runner.WaitReason, detail string) error {
	f.calls = append(f.calls, "wait")
	f.waitRunID, f.reason, f.detail = id, reason, detail
	return f.waitErr
}

func (f *fakeFixRecorder) MergeFixRounds(_ context.Context, _ string, rounds []runner.ReviewFixRound) error {
	f.calls = append(f.calls, "merge")
	f.merged = rounds
	return f.mergeErr
}

func loopRound(n int, at time.Time) runner.ReviewFixRound {
	return runner.ReviewFixRound{
		Step: runner.Step{Phase: runner.PhaseFix, Round: n, Model: "p/m", At: at,
			CompletionsObject: "completions/42-1-fix-" + strconv.Itoa(n) + ".jsonl"},
		Findings: []string{"a finding"}, Reviewed: true, Resolved: 1,
	}
}

func loopState(rounds ...runner.ReviewFixRound) *runner.FixRoundsState {
	s := runner.NewFixRoundsState(len(rounds), len(rounds), time.Now(), "", nil, nil)
	for _, r := range rounds {
		s = s.WithRound(r)
	}
	return &s
}

func TestWriteFixLoopRecordsTheStopAndMergesTheRounds(t *testing.T) {
	now := time.Now()
	rec := &fakeFixRecorder{}
	in := fixLoopRecord{RunID: "run-1", AttemptID: "42-1", State: loopState(loopRound(1, now), loopRound(2, now)),
		End: runner.FixLoopEnd{Stop: runner.FixStopCap}}
	if err := writeFixLoop(context.Background(), quietLogger(), rec, in, now); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(rec.calls, []string{"wait", "merge"}) || rec.waitRunID != "run-1" {
		t.Fatalf("calls %v for run %q, want the wait reason then the merge for run-1", rec.calls, rec.waitRunID)
	}
	if rec.reason != "fix-rounds-stopped" || rec.detail != "fix loop ended: round-cap" {
		t.Fatalf("wait = %q, %q", rec.reason, rec.detail)
	}
	if len(rec.merged) != 2 || rec.merged[1].Step.Round != 2 {
		t.Fatalf("merged %+v, want both rounds", rec.merged)
	}
}

func TestWriteFixLoopWritesNoWaitReasonForALoopThatDidNotStop(t *testing.T) {
	now := time.Now()
	rec := &fakeFixRecorder{}
	in := fixLoopRecord{RunID: "run-1", AttemptID: "42-1", State: loopState(loopRound(1, now)), End: runner.FixLoopEnd{AwaitReason: "clean"}}
	if err := writeFixLoop(context.Background(), quietLogger(), rec, in, now); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(rec.calls, []string{"merge"}) {
		t.Fatalf("calls = %v, want the merge alone", rec.calls)
	}
}

func TestWriteFixLoopMergesNothingWhenNoRoundRan(t *testing.T) {
	rec := &fakeFixRecorder{}
	for _, state := range []*runner.FixRoundsState{nil, loopState()} {
		in := fixLoopRecord{RunID: "run-1", AttemptID: "42-1", State: state, End: runner.FixLoopEnd{Stop: runner.FixStopBudget}}
		if err := writeFixLoop(context.Background(), quietLogger(), rec, in, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Equal(rec.calls, []string{"wait", "wait"}) {
		t.Fatalf("calls = %v, want the wait reason twice and no merge", rec.calls)
	}
}

func TestWriteFixLoopRefusesARoundThatIsNotThisRunsAndStillRecordsTheStop(t *testing.T) {
	now := time.Now()
	foreign := loopRound(1, now)
	foreign.Step.CompletionsObject = "completions/42-2-fix-1.jsonl"
	rec := &fakeFixRecorder{}
	in := fixLoopRecord{RunID: "run-1", AttemptID: "42-1", State: loopState(foreign), End: runner.FixLoopEnd{PushReason: "lease-lost"}}
	err := writeFixLoop(context.Background(), quietLogger(), rec, in, now)
	if err == nil || !strings.Contains(err.Error(), "fix round 1") {
		t.Fatalf("err = %v, want the round refused", err)
	}
	if !slices.Equal(rec.calls, []string{"wait"}) || rec.detail != "fix push refused: lease-lost" {
		t.Fatalf("calls %v, detail %q; want the stop recorded and no merge", rec.calls, rec.detail)
	}
}

func TestWriteFixLoopRefusesARoundFromTheFuture(t *testing.T) {
	now := time.Now()
	rec := &fakeFixRecorder{}
	in := fixLoopRecord{RunID: "run-1", AttemptID: "42-1", State: loopState(loopRound(1, now.Add(time.Hour)))}
	if err := writeFixLoop(context.Background(), quietLogger(), rec, in, now); err == nil || len(rec.calls) != 0 {
		t.Fatalf("err = %v, calls = %v; want the round refused before any write", err, rec.calls)
	}
}

func TestWriteFixLoopStopsAtTheFirstWriteThatFails(t *testing.T) {
	now := time.Now()
	boom := errors.New("boom")
	rec := &fakeFixRecorder{waitErr: boom}
	in := fixLoopRecord{RunID: "run-1", AttemptID: "42-1", State: loopState(loopRound(1, now)), End: runner.FixLoopEnd{Stop: runner.FixStopCap}}
	if err := writeFixLoop(context.Background(), quietLogger(), rec, in, now); !errors.Is(err, boom) || len(rec.calls) != 1 {
		t.Fatalf("err = %v, calls = %v; want the wait failure and no merge", err, rec.calls)
	}
	rec = &fakeFixRecorder{mergeErr: boom}
	if err := writeFixLoop(context.Background(), quietLogger(), rec, in, now); !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the merge failure", err)
	}
}

// unreviewedState is a loop state whose one round was given issued and whose
// re-review no fix state could fill.
func unreviewedState(now time.Time, issued ...string) *runner.FixRoundsState {
	r := loopRound(1, now)
	r.Findings, r.Reviewed, r.Resolved, r.New = issued, false, 0, 0
	return loopState(r)
}

// TestWriteFixLoopFillsTheLastRoundsReviewFromTheLastAwait: the re-review after
// the final round reaches no fix state, so the record step fills that round from
// the await, and only when the wait reported a review of the head.
func TestWriteFixLoopFillsTheLastRoundsReviewFromTheLastAwait(t *testing.T) {
	tests := []struct {
		name        string
		reason      string
		findings    string
		reviewed    bool
		resolved    int
		newFindings int
	}{
		{"one finding still open", fixAwaitReasonFindings, "another finding", true, 1, 0},
		{"a finding the round never saw", fixAwaitReasonFindings, "another finding\none nobody raised", true, 1, 1},
		{"clean", fixAwaitReasonClean, "", true, 2, 0},
		{"a findings reason with no text", fixAwaitReasonFindings, "", false, 0, 0},
		{"a wait that timed out", fixAwaitReasonTimeout, "another finding", false, 0, 0},
		{"a wait that saw no verdict", fixAwaitReasonNoVerdict, "another finding", false, 0, 0},
		{"a wait that failed", fixAwaitReasonError, "another finding", false, 0, 0},
		{"no await reason", "", "another finding", false, 0, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			now := time.Now()
			rec := &fakeFixRecorder{}
			in := fixLoopRecord{RunID: "run-1", AttemptID: "42-1", State: unreviewedState(now, "a finding", "another finding"),
				AwaitFindings: tt.findings, End: runner.FixLoopEnd{AwaitReason: tt.reason, Stop: runner.FixStopCap}}
			if err := writeFixLoop(context.Background(), quietLogger(), rec, in, now); err != nil {
				t.Fatal(err)
			}
			if len(rec.merged) != 1 {
				t.Fatalf("merged %+v, want the one round", rec.merged)
			}
			got := rec.merged[0]
			if got.Reviewed != tt.reviewed || got.Resolved != tt.resolved || got.New != tt.newFindings {
				t.Fatalf("round = reviewed %v, %d resolved, %d new; want %v, %d and %d",
					got.Reviewed, got.Resolved, got.New, tt.reviewed, tt.resolved, tt.newFindings)
			}
		})
	}
}

// TestWriteFixLoopLeavesALastRoundWithNoCommitUnreviewed: the workflow's await
// reason falls back through earlier rounds, so a last round that changed no file
// or failed a gate, whose push was refused, or whose pull request merged before the push must not
// be filled from an await that reviewed another. A merge is recorded as the stop
// that ended the loop.
func TestWriteFixLoopLeavesALastRoundWithNoCommitUnreviewed(t *testing.T) {
	for name, end := range map[string]runner.FixLoopEnd{
		"a round that changed no file":  {Stop: runner.FixStopNoChange, AwaitReason: fixAwaitReasonFindings},
		"a round that failed a gate":    {Stop: runner.FixStopGate, AwaitReason: fixAwaitReasonFindings},
		"a push that was refused":       {PushReason: "lease-lost", AwaitReason: fixAwaitReasonFindings},
		"a push after the branch moved": {PushNote: runner.FixPushMovedNote + "at abc", AwaitReason: fixAwaitReasonFindings},
		"a push after the merge":        {PushNote: runner.FixPushMergedNote + "the pull request merged at abc", AwaitReason: fixAwaitReasonFindings},
	} {
		t.Run(name, func(t *testing.T) {
			now := time.Now()
			rec := &fakeFixRecorder{}
			in := fixLoopRecord{RunID: "run-1", AttemptID: "42-1", State: unreviewedState(now, "a finding", "another finding"),
				AwaitFindings: "b", End: end}
			if err := writeFixLoop(context.Background(), quietLogger(), rec, in, now); err != nil {
				t.Fatal(err)
			}
			if len(rec.merged) != 1 {
				t.Fatalf("merged %+v, want the one round", rec.merged)
			}
			if got := rec.merged[0]; got.Reviewed || got.Resolved != 0 || got.New != 0 {
				t.Fatalf("round = reviewed %v, %d resolved, %d new; want it left unreviewed", got.Reviewed, got.Resolved, got.New)
			}
			if name == "a push after the merge" && (rec.reason != runner.WaitFixRoundsStopped || !strings.Contains(rec.detail, "the pull request merged")) {
				t.Fatalf("wait = %q %q, want the merge named as the stop", rec.reason, rec.detail)
			}
		})
	}
}

func writeState(t *testing.T, s *runner.FixRoundsState) string {
	t.Helper()
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "fix-state.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestReadFixStateParsesWhatTheLastRoundWrote(t *testing.T) {
	got, err := readFixState(writeState(t, loopState(loopRound(1, time.Now()))))
	if err != nil || len(got.Rounds) != 1 || got.Round != 1 {
		t.Fatalf("state = %+v, err = %v, want the one round", got, err)
	}
}

func TestReadFixStateRefusesWhatItCannotTrust(t *testing.T) {
	dir := t.TempDir()
	big := filepath.Join(dir, "big.json")
	valid, err := os.ReadFile(writeState(t, loopState()))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(big, append(valid, strings.Repeat(" ", maxFixStateBytes)...), 0o600); err != nil {
		t.Fatal(err)
	}
	unknown := filepath.Join(dir, "unknown.json")
	if err := os.WriteFile(unknown, []byte(`{"round":0,"started_at":"2026-11-14T00:00:00Z","extra":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, path := range map[string]string{"missing": filepath.Join(dir, "none.json"), "over the size cap": big, "a field the runner does not write": unknown} {
		if _, err := readFixState(path); err == nil {
			t.Errorf("%s: readFixState accepted it", name)
		}
	}
}

func recordFixEnv(output string, extra map[string]string) func(string) string {
	base := map[string]string{"GOOGLE_CLOUD_PROJECT": "p", "GITHUB_RUN_ID": "42", "GITHUB_RUN_ATTEMPT": "1",
		"WINGMAN_ACCOUNT": "octo", "GITHUB_REPOSITORY_OWNER": "octo", "GITHUB_REPOSITORY": "octo/scratch", "GITHUB_OUTPUT": output}
	return func(k string) string {
		if v, ok := extra[k]; ok {
			return v
		}
		return base[k]
	}
}

func TestRunDispatchesRecordFixRoundsAndNeedsTheRunsEnvironment(t *testing.T) {
	err := run(context.Background(), quietLogger(), []string{"record-fix-rounds"}, func(string) string { return "" })
	if err == nil || !strings.Contains(err.Error(), "missing environment") {
		t.Fatalf("err = %v, want the missing environment named", err)
	}
	err = run(context.Background(), quietLogger(), []string{"record-fix-rounds"}, recordFixEnv("", nil))
	if err == nil || !strings.Contains(err.Error(), "-run-id") {
		t.Fatalf("err = %v, want the missing -run-id named", err)
	}
}

func TestParseRecordFixRoundsReadsEachJobsOutput(t *testing.T) {
	e, err := loadEnv(recordFixEnv("", nil))
	if err != nil {
		t.Fatal(err)
	}
	in, state, err := parseRecordFixRounds(quietLogger(), e, []string{"-run-id", "run-1", "-state", "s.json",
		"-round-reason", "commit", "-round-stop", "round-cap", "-round-detail", "rd",
		"-push-reason", "lease-lost", "-push-detail", "pd", "-await-reason", "timeout", "-await-detail", "ad",
		"-await-findings", "a finding"})
	if err != nil {
		t.Fatal(err)
	}
	want := fixLoopRecord{RunID: "run-1", AttemptID: "42-1", AwaitFindings: "a finding", End: runner.FixLoopEnd{
		RoundReason: "commit", Stop: runner.FixStopCap, RoundNote: "rd", PushReason: "lease-lost", PushNote: "pd", AwaitReason: "timeout", AwaitNote: "ad"}}
	if state != "s.json" || in != want {
		t.Fatalf("state %q, record %+v; want s.json and %+v", state, in, want)
	}
}

func TestRecordFixRoundsRefusesAnotherAccountsIdentity(t *testing.T) {
	err := run(context.Background(), quietLogger(), []string{"record-fix-rounds", "-run-id", "run-1"},
		recordFixEnv("", map[string]string{"WINGMAN_ACCOUNT": "mallory"}))
	if err == nil || strings.Contains(err.Error(), "-run-id") || strings.Contains(err.Error(), "firestore") {
		t.Fatalf("err = %v, want the identity refused before anything is read or written", err)
	}
}

func TestRecordFixRoundsRefusesAnUnreadableStateBeforeWriting(t *testing.T) {
	err := run(context.Background(), quietLogger(), []string{"record-fix-rounds", "-run-id", "run-1", "-state", filepath.Join(t.TempDir(), "none.json")},
		recordFixEnv("", nil))
	if err == nil || !strings.Contains(err.Error(), "fix-round state") {
		t.Fatalf("err = %v, want the state refused", err)
	}
}

func TestRecordFixRoundsWritesTheStopAndMergesTheRoundsAgainstTheEmulator(t *testing.T) {
	if os.Getenv("FIRESTORE_EMULATOR_HOST") == "" {
		t.Skip("FIRESTORE_EMULATOR_HOST is not set")
	}
	ctx := context.Background()
	client, err := store.OpenFirestore(ctx, "p")
	if err != nil {
		t.Fatal(err)
	}
	runID := "record-fix-rounds-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	t.Cleanup(func() {
		_, _ = client.Collection("runs").Doc(runID).Delete(context.Background())
		_ = client.Close()
	})
	records := store.NewRecords(client)
	seed := runner.NewRecord(runID, runner.Ticket{ID: "ABC-12"}, time.Now().Add(-time.Hour))
	seed.SettledAt = time.Now()
	if err := records.PutRecord(ctx, runID, seed); err != nil {
		t.Fatal(err)
	}
	queueRunForScratch(t, client, runID)
	round := loopRound(1, time.Now())
	round.Step.Tokens = runner.Usage{Input: 10, Steps: 1}
	round.Findings, round.Reviewed, round.Resolved = []string{"a finding", "another finding"}, false, 0
	state := writeState(t, loopState(round))
	args := []string{"record-fix-rounds", "-run-id", runID, "-state", state, "-round-stop", "round-cap",
		"-await-reason", fixAwaitReasonFindings, "-await-findings", "another finding"}
	var rows []runner.Record
	for range 2 {
		if err := run(ctx, quietLogger(), args, recordFixEnv("", nil)); err != nil {
			t.Fatal(err)
		}
		row, err := records.GetRecord(ctx, runID)
		if err != nil {
			t.Fatal(err)
		}
		rows = append(rows, row)
	}
	got := rows[1]
	if !reflect.DeepEqual(rows[0], rows[1]) {
		t.Fatalf("the second run changed the row:\nfirst  = %+v\nsecond = %+v", rows[0], rows[1])
	}
	if got.WaitReason != "fix-rounds-stopped" || got.WaitDetail != "fix loop ended: round-cap" {
		t.Fatalf("wait = %q, %q", got.WaitReason, got.WaitDetail)
	}
	if len(got.FixRounds) != 1 || len(got.Steps) != 1 || got.Tokens.Input != 10 {
		t.Fatalf("%d rounds, %d steps, tokens %+v after running twice; want 1, 1 and 10 input", len(got.FixRounds), len(got.Steps), got.Tokens)
	}
	if r := got.FixRounds[0]; !r.Reviewed || r.Resolved != 1 || r.New != 0 {
		t.Fatalf("round = reviewed %v, %d resolved, %d new; want the await's review: reviewed, 1 resolved and no new finding",
			r.Reviewed, r.Resolved, r.New)
	}
}
