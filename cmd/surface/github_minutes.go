package main

import (
	"context"
	"net/http"
	"time"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
)

// GitHubMinutesReader reads the per-account GitHub Actions minutes pauses.
type GitHubMinutesReader interface {
	Pauses(ctx context.Context) ([]dispatcher.GitHubMinutesPause, error)
}

type githubMinutesResponse struct {
	Pauses []githubMinutesPause `json:"pauses"`
}

type githubMinutesPause struct {
	Account  string    `json:"account"`
	Reason   string    `json:"reason"`
	PausedAt time.Time `json:"paused_at"`
	Until    time.Time `json:"until"`
}

// githubMinutes serves GET /api/github-minutes: every pause that still holds,
// with why private builds are paused and when it ends.
func (d Deps) githubMinutes(w http.ResponseWriter, r *http.Request) {
	if d.GitHubMinutes == nil {
		http.Error(w, "the GitHub minutes view needs its store", http.StatusServiceUnavailable)
		return
	}
	pauses, err := d.GitHubMinutes.Pauses(r.Context())
	if err != nil {
		d.Logger.Error("githubMinutesNotRead", "err", err.Error())
		http.Error(w, "reading the GitHub minutes pauses", http.StatusInternalServerError)
		return
	}
	now := time.Now()
	out := githubMinutesResponse{Pauses: []githubMinutesPause{}}
	for _, p := range pauses {
		if !p.Active(now) {
			continue
		}
		reason := p.Reason
		if reason == "" {
			reason = "GitHub Actions minutes are used up"
		}
		out.Pauses = append(out.Pauses, githubMinutesPause{
			Account: p.Account, Reason: reason, PausedAt: p.PausedAt, Until: p.Until,
		})
	}
	writeJSON(w, http.StatusOK, out)
}
