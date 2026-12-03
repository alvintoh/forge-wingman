package main

import (
	"context"
	"net/http"

	"github.com/alvintoh/forge-wingman/internal/store"
)

// rateMinCount is the fewest runs or PRs a window states a rate over; the web's RUN_SUCCESS_MIN_RUNS repeats it.
const rateMinCount = 20

// RunSuccessReader lists the latest settled runs, newest first, the rate is
// counted over: the read the run history makes, twice as deep.
type RunSuccessReader interface {
	RecentSettled(ctx context.Context, limit int) ([]store.SettledRun, error)
}

// runSuccess serves GET /api/run-success: the share of runs whose PR merged
// over the last historyLimit settled runs (the strip's own runs) and the same
// number before them, and the most common way the recent ones did not.
func (d Deps) runSuccess(w http.ResponseWriter, r *http.Request) {
	if d.RunSuccess == nil {
		http.Error(w, "the run success rate needs a run store", http.StatusServiceUnavailable)
		return
	}
	runs, err := d.RunSuccess.RecentSettled(r.Context(), 2*historyLimit)
	if err != nil {
		d.Logger.Error("runSuccessNotRead", "err", err.Error())
		http.Error(w, "reading the run success rate", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, countRunSuccess(runs, historyLimit))
}

// runSuccessResponse is the run success endpoint's wire shape.
type runSuccessResponse struct {
	// Recent is the newest window of settled runs, Previous the window before them.
	Recent   runSuccessWindow `json:"recent"`
	Previous runSuccessWindow `json:"previous"`
	// Failure is how most of the recent window's runs failed, and how many did;
	// omitted when none failed.
	Failure *runSuccessFailure `json:"failure,omitempty"`
}

// runSuccessWindow is one window as a view draws it: the runs that passed, the
// runs counted, and the rate between them.
type runSuccessWindow struct {
	Passed int `json:"passed"`
	Runs   int `json:"runs"`
	// Rate is Passed/Runs, null while the window holds fewer runs than a rate is
	// stated over. The count is always served.
	Rate *float64 `json:"rate"`
}

// runSuccessFailure is the most common failure class and its count.
type runSuccessFailure struct {
	Class string `json:"class"`
	Count int    `json:"count"`
}

// countRunSuccess counts the two windows over runs, newest first: the first size
// are Recent, the next size Previous, and the rest neither. A run passes when
// runKind draws it merged, so a window's passed count is the strip's merged count.
func countRunSuccess(runs []store.SettledRun, size int) runSuccessResponse {
	var out runSuccessResponse
	failures := map[string]int{}
	for i, run := range runs {
		if i == 2*size {
			break
		}
		recent := i < size
		window := &out.Previous
		if recent {
			window = &out.Recent
		}
		window.Runs++
		kind, _ := runKind(run)
		if kind == kindMerged {
			window.Passed++
		} else if recent {
			failures[failureClass(run, kind)]++
		}
	}
	out.Recent.Rate = rateOf(out.Recent.Passed, out.Recent.Runs)
	out.Previous.Rate = rateOf(out.Previous.Passed, out.Previous.Runs)
	out.Failure = mostCommon(failures)
	return out
}

// failureClass names how a run that did not merge ended: the reason that stopped
// it, else the kind the strip draws it as.
func failureClass(run store.SettledRun, kind string) string {
	if run.StopReason != "" {
		return string(run.StopReason)
	}
	return kind
}

// rateOf is a window's pass rate, nil while the window counts fewer than
// rateMinCount.
func rateOf(passed, counted int) *float64 {
	if counted < rateMinCount {
		return nil
	}
	rate := float64(passed) / float64(counted)
	return &rate
}

// mostCommon is the class with the most failures, nil when none failed. A tie
// goes to the class that sorts first, so the answer does not move between two
// reads of the same runs.
func mostCommon(failures map[string]int) *runSuccessFailure {
	var top *runSuccessFailure
	for class, n := range failures {
		if top == nil || n > top.Count || (n == top.Count && class < top.Class) {
			top = &runSuccessFailure{Class: class, Count: n}
		}
	}
	return top
}
