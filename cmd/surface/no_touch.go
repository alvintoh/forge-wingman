package main

import (
	"net/http"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
)

// noTouchRows is how many measured merges, newest first, the no-touch windows
// are counted from.
const noTouchRows = 200

// noTouch serves GET /api/no-touch: the share of back-end PRs that merged with
// no one touching them, over the latest historyLimit counted among the measured
// merges and the same number before them. The figure is pooled across projects.
func (d Deps) noTouch(w http.ResponseWriter, r *http.Request) {
	if d.Measured == nil {
		http.Error(w, "the no-touch rate needs a store", http.StatusServiceUnavailable)
		return
	}
	measured, err := d.Measured.Recent(r.Context(), noTouchRows)
	if err != nil {
		d.Logger.Error("noTouchNotRead", "err", err.Error())
		http.Error(w, "reading the no-touch rate", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, countNoTouch(measured, historyLimit))
}

// noTouchResponse is the no-touch endpoint's wire shape.
type noTouchResponse struct {
	// Recent is the newest window of counted PRs, Previous the window before them.
	Recent   noTouchWindow `json:"recent"`
	Previous noTouchWindow `json:"previous"`
}

// noTouchWindow is one window as a view draws it: the PRs that passed, the PRs
// counted, and the rate between them.
type noTouchWindow struct {
	Passed int `json:"passed"`
	PRs    int `json:"prs"`
	// Rate is Passed/PRs, null while the window counts fewer than rateMinCount.
	Rate *float64 `json:"rate"`
}

// countNoTouch counts the two windows over the first noTouchRows samples, newest
// merge first: the first size counted PRs are Recent, the next size Previous. A
// front-end PR, one with no merge account and one with unmeasured commits are
// skipped and take no slot.
func countNoTouch(samples []dispatcher.Sample, size int) noTouchResponse {
	var out noTouchResponse
	counted := 0
	for _, s := range samples[:min(len(samples), noTouchRows)] {
		if counted == 2*size {
			break
		}
		if s.FrontEnd || s.MergedBy == "" || s.UnmeasuredCommits > 0 {
			continue
		}
		window := &out.Previous
		if counted < size {
			window = &out.Recent
		}
		counted++
		window.PRs++
		if noTouchPassed(s) {
			window.Passed++
		}
	}
	out.Recent.Rate = rateOf(out.Recent.Passed, out.Recent.PRs)
	out.Previous.Rate = rateOf(out.Previous.Passed, out.Previous.PRs)
	return out
}

// noTouchPassed reports whether a counted PR merged untouched: a bot merged it,
// the owner added no line and no revert was opened for it.
func noTouchPassed(s dispatcher.Sample) bool {
	return dispatcher.IsBotLogin(s.MergedBy) && s.OwnerLines == 0 && s.RevertedBy == 0
}
