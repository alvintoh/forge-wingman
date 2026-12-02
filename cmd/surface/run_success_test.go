package main

import (
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"testing/fstest"

	"github.com/alvintoh/forge-wingman/internal/runner"
	"github.com/alvintoh/forge-wingman/internal/store"
)

// runSuccessMux serves the endpoint with reader behind it.
func runSuccessMux(reader RunSuccessReader) *http.ServeMux {
	return newMux(Deps{SPA: fstest.MapFS{}, Logger: discardLogger(), RunSuccess: reader})
}

// getRunSuccess serves the endpoint and fails unless it answers 200, returning
// the body as the JSON object the view reads.
func getRunSuccess(t *testing.T, reader RunSuccessReader) map[string]any {
	t.Helper()
	rec := httptest.NewRecorder()
	runSuccessMux(reader).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/run-success", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d: %s", rec.Code, http.StatusOK, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	return body
}

// settledRuns is n copies of run.
func settledRuns(n int, run store.SettledRun) []store.SettledRun {
	out := make([]store.SettledRun, n)
	for i := range out {
		out[i] = run
	}
	return out
}

var (
	mergedRun  = store.SettledRun{Outcome: runner.OutcomePROpened, Merged: true}
	openPRRun  = store.SettledRun{Outcome: runner.OutcomePROpened, WaitReason: runner.WaitSizeL}
	timeoutRun = store.SettledRun{Outcome: runner.OutcomeStopped, StopReason: runner.StopAgentTimeout}
)

// sixtySettledRuns is two windows of settled runs, newest first. Recent passes
// 24 of 30 and its commonest stop is the two agent timeouts; Previous passes 27
// of 30, and its three no-change runs would outnumber those timeouts if a run
// outside Recent were counted as a stop.
func sixtySettledRuns() []store.SettledRun {
	recent := []store.SettledRun{
		// The settled row carries no checks result, so a merge whose checks
		// failed or never resolved reads as any other merge.
		{Run: "merged, checks failing", Outcome: runner.OutcomePROpened, Merged: true},
		{Run: "merged, checks unresolved", Outcome: runner.OutcomePROpened, Merged: true},
		{Run: "cancelled then merged", Outcome: runner.OutcomePROpened, Merged: true, Cancelled: true},
		openPRRun,
		{Outcome: runner.OutcomePROpened, WaitReason: runner.WaitDraft},
		{Outcome: runner.OutcomeAgentFailed, Cancelled: true},
		{Outcome: runner.OutcomeNoChanges},
		timeoutRun,
		timeoutRun,
	}
	recent = append(recent, settledRuns(21, mergedRun)...)
	previous := append(settledRuns(27, mergedRun), settledRuns(2, store.SettledRun{Outcome: runner.OutcomeNoChanges})...)
	// A requeued run in flight keeps its earlier settlement; the requeue cleared its outcome.
	previous = append(previous, store.SettledRun{Run: "requeued, in flight"})
	return append(recent, previous...)
}

// TestRunSuccessCountsTheMergedRunsOfTheLatestSettled asserts both windows are
// the newest 30 settled runs and the 30 before them, a run passes when it merged
// whatever its checks or a cancel, the top stop is the recent window's commonest
// stop reason or kind, and the wire shape is the one the view reads.
func TestRunSuccessCountsTheMergedRunsOfTheLatestSettled(t *testing.T) {
	reader := &stubHistory{runs: sixtySettledRuns()}
	body := getRunSuccess(t, reader)

	if reader.limit != 60 {
		t.Errorf("read %d settled runs, want 60: two windows of the strip's 30", reader.limit)
	}
	if got, want := slices.Sorted(maps.Keys(body)), []string{"failure", "previous", "recent"}; !slices.Equal(got, want) {
		t.Fatalf("keys = %v, want %v", got, want)
	}
	recent, _ := body["recent"].(map[string]any)
	if got, want := slices.Sorted(maps.Keys(recent)), []string{"passed", "rate", "runs"}; !slices.Equal(got, want) {
		t.Errorf("recent keys = %v, want %v", got, want)
	}
	if recent["passed"] != 24.0 || recent["runs"] != 30.0 || recent["rate"] != 0.8 {
		t.Errorf("recent = %v, want 24 of 30 at 0.8", recent)
	}
	previous, _ := body["previous"].(map[string]any)
	if previous["passed"] != 27.0 || previous["runs"] != 30.0 || previous["rate"] != 0.9 {
		t.Errorf("previous = %v, want 27 of 30 at 0.9", previous)
	}
	failure, _ := body["failure"].(map[string]any)
	if failure["class"] != "agent-timeout" || failure["count"] != 2.0 {
		t.Errorf("failure = %v, want agent-timeout counted twice", failure)
	}
}

// TestRunSuccessNamesAStoplessRunByItsStripKind asserts a run with no stop
// reason is classed as the kind the strip draws it, here an open PR.
func TestRunSuccessNamesAStoplessRunByItsStripKind(t *testing.T) {
	runs := append(settledRuns(2, openPRRun), timeoutRun)
	failure, _ := getRunSuccess(t, &stubHistory{runs: runs})["failure"].(map[string]any)
	if failure["class"] != "pr-open" || failure["count"] != 2.0 {
		t.Errorf("failure = %v, want pr-open counted twice", failure)
	}
}

// TestRunSuccessLeavesARunPastTheSixtiethOutOfBothWindows asserts a reader that
// answers with more runs than asked for counts only the newest 60.
func TestRunSuccessLeavesARunPastTheSixtiethOutOfBothWindows(t *testing.T) {
	runs := append(settledRuns(60, mergedRun), timeoutRun)
	body := getRunSuccess(t, &stubHistory{runs: runs})
	previous, _ := body["previous"].(map[string]any)
	if previous["passed"] != 30.0 || previous["runs"] != 30.0 {
		t.Errorf("previous = %v, want 30 of 30", previous)
	}
}

// TestRunSuccessStatesNoRateUnderTheMinimumRuns asserts a window under 20 runs
// serves its counts with a null rate rather than an omitted one, and the
// failure key is left out when no recent run failed.
func TestRunSuccessStatesNoRateUnderTheMinimumRuns(t *testing.T) {
	body := getRunSuccess(t, &stubHistory{runs: settledRuns(19, mergedRun)})
	recent, _ := body["recent"].(map[string]any)
	if served, present := recent["rate"]; !present || served != nil || recent["passed"] != 19.0 || recent["runs"] != 19.0 {
		t.Errorf("recent = %v, want 19 of 19 with a null rate", recent)
	}
	if failure, present := body["failure"]; present {
		t.Errorf("failure = %v, want the key left out when no run failed", failure)
	}
}

// TestMostCommonTieGoesToTheFirstClassByName calls mostCommon many times because
// a map ranges in a random order, so one call can pass by luck.
func TestMostCommonTieGoesToTheFirstClassByName(t *testing.T) {
	failures := map[string]int{"pr-open": 2, "agent-exit": 2, "no-changes": 2, "rebase-conflict": 2, "cancelled": 1}
	for range 64 {
		got := mostCommon(failures)
		if got == nil || got.Class != "agent-exit" || got.Count != 2 {
			t.Fatalf("mostCommon = %+v, want agent-exit=2", got)
		}
	}
}

func TestRunSuccessAnswers503WithoutAStore(t *testing.T) {
	rec := httptest.NewRecorder()
	runSuccessMux(nil).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/run-success", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want %d: %s", rec.Code, http.StatusServiceUnavailable, rec.Body.String())
	}
}

func TestRunSuccessAnswers500WhenTheReadFails(t *testing.T) {
	rec := httptest.NewRecorder()
	reader := &stubHistory{err: errors.New("the store is down")}
	runSuccessMux(reader).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/run-success", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want %d: %s", rec.Code, http.StatusInternalServerError, rec.Body.String())
	}
}
