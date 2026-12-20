package main

import (
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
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

// hundredSettledRuns is a baseline of settled runs, newest first. Recent passes
// 24 of 30 and its commonest stop is the two agent timeouts; the 70 behind it
// pass 64, and its six no-change runs would outnumber those timeouts if a run
// outside Recent were counted as a stop. Baseline is 88 of 100.
func hundredSettledRuns() []store.SettledRun {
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
	older := append(settledRuns(64, mergedRun), settledRuns(5, store.SettledRun{Outcome: runner.OutcomeNoChanges})...)
	// A requeued run in flight keeps its earlier settlement; the requeue cleared its outcome.
	older = append(older, store.SettledRun{Run: "requeued, in flight"})
	return append(recent, older...)
}

// TestRunSuccessCountsTheMergedRunsOfTheLatestSettled asserts Recent is the newest
// 30 settled runs and Baseline the newest 100 including them, a run passes when it
// merged whatever its checks or a cancel, the top stop is the recent window's
// commonest stop reason or kind, and the wire shape is the one the view reads.
func TestRunSuccessCountsTheMergedRunsOfTheLatestSettled(t *testing.T) {
	reader := &stubHistory{runs: hundredSettledRuns()}
	body := getRunSuccess(t, reader)

	if reader.limit != 100 {
		t.Errorf("read %d settled runs, want 100: the baseline", reader.limit)
	}
	if got, want := slices.Sorted(maps.Keys(body)), []string{"baseline", "failure", "recent"}; !slices.Equal(got, want) {
		t.Fatalf("keys = %v, want %v", got, want)
	}
	recent, _ := body["recent"].(map[string]any)
	if got, want := slices.Sorted(maps.Keys(recent)), []string{"passed", "rate", "runs"}; !slices.Equal(got, want) {
		t.Errorf("recent keys = %v, want %v", got, want)
	}
	if recent["passed"] != 24.0 || recent["runs"] != 30.0 || recent["rate"] != 0.8 {
		t.Errorf("recent = %v, want 24 of 30 at 0.8", recent)
	}
	baseline, _ := body["baseline"].(map[string]any)
	if baseline["passed"] != 88.0 || baseline["runs"] != 100.0 || baseline["rate"] != 0.88 {
		t.Errorf("baseline = %v, want 88 of 100 at 0.88", baseline)
	}
	failure, _ := body["failure"].(map[string]any)
	if failure["class"] != "agent-timeout" || failure["count"] != 2.0 {
		t.Errorf("failure = %v, want agent-timeout counted twice", failure)
	}
}

// TestRunSuccessBaselineIncludesRecent asserts 100 runs whose newest 30 merged and
// other 70 failed serve Recent 30 of 30 and Baseline 30 of 100.
func TestRunSuccessBaselineIncludesRecent(t *testing.T) {
	runs := append(settledRuns(30, mergedRun), settledRuns(70, timeoutRun)...)
	body := getRunSuccess(t, &stubHistory{runs: runs})
	recent, _ := body["recent"].(map[string]any)
	baseline, _ := body["baseline"].(map[string]any)
	if recent["passed"] != 30.0 || recent["runs"] != 30.0 {
		t.Errorf("recent = %v, want 30 of 30", recent)
	}
	if baseline["passed"] != 30.0 || baseline["runs"] != 100.0 || baseline["rate"] != 0.3 {
		t.Errorf("baseline = %v, want 30 of 100 at 0.3", baseline)
	}
	if _, present := body["failure"]; present {
		t.Errorf("failure = %v, want none: the failed runs are outside Recent", body["failure"])
	}
}

// TestRunSuccessBaselineCountsWhatExistsUnder100 asserts 45 settled runs, 40 of
// them merged, serve Baseline as 40 of 45, and 7 or 0 serve no rate.
func TestRunSuccessBaselineCountsWhatExistsUnder100(t *testing.T) {
	for name, tc := range map[string]struct {
		runs           []store.SettledRun
		passed, counts float64
		rate           any
	}{
		"45 settled": {append(settledRuns(40, mergedRun), settledRuns(5, timeoutRun)...), 40, 45, 40.0 / 45},
		"7 settled":  {settledRuns(7, mergedRun), 7, 7, nil},
		"none":       {nil, 0, 0, nil},
	} {
		t.Run(name, func(t *testing.T) {
			baseline, _ := getRunSuccess(t, &stubHistory{runs: tc.runs})["baseline"].(map[string]any)
			if baseline["passed"] != tc.passed || baseline["runs"] != tc.counts || baseline["rate"] != tc.rate {
				t.Errorf("baseline = %v, want %v of %v at %v", baseline, tc.passed, tc.counts, tc.rate)
			}
		})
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

// TestRunSuccessLeavesARunPastTheHundredthOutOfBothWindows asserts a reader that
// answers with more runs than asked for counts only the newest 100.
func TestRunSuccessLeavesARunPastTheHundredthOutOfBothWindows(t *testing.T) {
	runs := append(settledRuns(100, mergedRun), timeoutRun)
	body := getRunSuccess(t, &stubHistory{runs: runs})
	baseline, _ := body["baseline"].(map[string]any)
	if baseline["passed"] != 100.0 || baseline["runs"] != 100.0 {
		t.Errorf("baseline = %v, want 100 of 100", baseline)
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

// TestRunSuccessScopedToARepository asserts a repo parameter counts that
// repository's own settled runs, as named, the store matching its case; that no
// parameter counts every repository's; that a repository with no run serves the
// few-runs shape with a count of 0; and that a malformed one is a 400 before the
// store is read.
func TestRunSuccessScopedToARepository(t *testing.T) {
	const fewRuns = `{"recent":{"passed":0,"runs":0,"rate":null},"baseline":{"passed":0,"runs":0,"rate":null}}`
	tests := []struct {
		name   string
		target string
		runs   []store.SettledRun
		status int
		reads  []string
		body   string
	}{
		{"no repo counts every repository", "/api/run-success", settledRuns(20, mergedRun), http.StatusOK, []string{"*"},
			`{"recent":{"passed":20,"runs":20,"rate":1},"baseline":{"passed":20,"runs":20,"rate":1}}`},
		{"a repository in another case", "/api/run-success?repo=OCTO/scratch", append(settledRuns(18, mergedRun), timeoutRun, timeoutRun), http.StatusOK, []string{"OCTO/scratch"},
			`{"recent":{"passed":18,"runs":20,"rate":0.9},"baseline":{"passed":18,"runs":20,"rate":0.9},"failure":{"class":"agent-timeout","count":2}}`},
		{"a repository under the minimum", "/api/run-success?repo=octo/scratch", settledRuns(3, mergedRun), http.StatusOK, []string{"octo/scratch"},
			`{"recent":{"passed":3,"runs":3,"rate":null},"baseline":{"passed":3,"runs":3,"rate":null}}`},
		{"a repository with no run", "/api/run-success?repo=octo/missing", nil, http.StatusOK, []string{"octo/missing"}, fewRuns},
		{"a malformed repository", "/api/run-success?repo=octo/a%20b", settledRuns(20, mergedRun), http.StatusBadRequest, nil,
			"repo is not one owner/name repository"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reader := &stubHistory{runs: tt.runs}
			rec := httptest.NewRecorder()
			runSuccessMux(reader).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tt.target, nil))
			if rec.Code != tt.status {
				t.Fatalf("status = %d, want %d: %s", rec.Code, tt.status, rec.Body.String())
			}
			if got := strings.TrimSpace(rec.Body.String()); got != tt.body {
				t.Errorf("body = %s, want %s", got, tt.body)
			}
			if !slices.Equal(reader.reads, tt.reads) {
				t.Errorf("reads = %q, want %q", reader.reads, tt.reads)
			}
			if tt.reads != nil && reader.limit != baselineLimit {
				t.Errorf("read %d settled runs, want %d", reader.limit, baselineLimit)
			}
		})
	}
}
