package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
)

// reviewWIPTimeout bounds each read of the owner's saved Review WIP, so a store
// that stops answering cannot hold the page.
var reviewWIPTimeout = 5 * time.Second

// ReviewWIPStore reads and sets the owner's Review WIP: how many open pull
// requests may await the owner's review before another run starts.
type ReviewWIPStore interface {
	Saved(ctx context.Context) (int, bool, error)
	Set(ctx context.Context, n int, at time.Time) error
}

// reviewWIPResponse is the review-wip endpoint's wire shape.
type reviewWIPResponse struct {
	ReviewWIP int `json:"review_wip"`
}

// writeReviewWIP answers with n.
func writeReviewWIP(w http.ResponseWriter, n int) {
	writeJSON(w, http.StatusOK, reviewWIPResponse{ReviewWIP: n})
}

// reviewWIPValue is the Review WIP admission holds: the owner's saved value
// while one is saved and in range, or WINGMAN_REVIEW_WIP while none is, which is
// the default when the variable is unset. The save is read first, so a malformed
// environment never masks one, and an out-of-range save falls back as it does in
// the poll.
func (d Deps) reviewWIPValue(ctx context.Context, getenv func(string) string) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, reviewWIPTimeout)
	defer cancel()
	if n, ok := dispatcher.SavedReviewWIP(ctx, d.Logger, d.ReviewWIP); ok {
		return n, nil
	}
	return dispatcher.EnvironmentReviewWIP(getenv)
}

// reviewWIP serves GET /api/review-wip: the saved value, or the dispatcher's
// environment value while none is saved.
func (d Deps) reviewWIP(w http.ResponseWriter, r *http.Request) {
	getenv := d.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	n, err := d.reviewWIPValue(r.Context(), getenv)
	if err != nil {
		d.Logger.Error("reviewWIPEnvNotRead", "err", err.Error())
		http.Error(w, "reading the review WIP", http.StatusInternalServerError)
		return
	}
	writeReviewWIP(w, n)
}

// setReviewWIP serves POST /api/review-wip. It is gated as the runs-per-repo
// cap's write is: a JSON body names the setting and nothing else, which a page
// that is not the surface cannot send cross-origin without a preflight.
func (d Deps) setReviewWIP(w http.ResponseWriter, r *http.Request) {
	if d.ReviewWIP == nil {
		http.Error(w, "the review WIP needs a store", http.StatusServiceUnavailable)
		return
	}
	if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		http.Error(w, "the review WIP is set with a JSON body", http.StatusUnsupportedMediaType)
		return
	}
	var body struct {
		ReviewWIP *int `json:"review_wip"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.ReviewWIP == nil {
		http.Error(w, "the request body is not JSON naming the review WIP", http.StatusBadRequest)
		return
	}
	n := *body.ReviewWIP
	if n < dispatcher.MinReviewWIP || n > dispatcher.MaxReviewWIP {
		http.Error(w, fmt.Sprintf("review WIP %d is not from %d to %d",
			n, dispatcher.MinReviewWIP, dispatcher.MaxReviewWIP), http.StatusBadRequest)
		return
	}
	if err := d.ReviewWIP.Set(r.Context(), n, time.Now()); err != nil {
		d.Logger.Error("reviewWIPNotSet", "err", err.Error())
		http.Error(w, "setting the review WIP", http.StatusInternalServerError)
		return
	}
	d.Logger.Info("reviewWIPSet", "review_wip", n)
	writeReviewWIP(w, n)
}
