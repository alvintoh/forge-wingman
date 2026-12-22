package main

import (
	"context"
	"encoding/json"
	"net/http"
	"os"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
	"github.com/alvintoh/forge-wingman/internal/providers"
	"github.com/alvintoh/forge-wingman/internal/runner"
)

// configResponse is the configuration endpoint's wire shape: the model each run
// phase starts on, the concurrency the dispatcher runs under, and every run
// model's peak window.
type configResponse struct {
	Phases      []configPhase     `json:"phases"`
	Concurrency configConcurrency `json:"concurrency"`
	// PeakWindows has the shape of the models GET /api/peak serves.
	PeakWindows []peakModel `json:"peak_windows"`
	// Markers is each marked model's mark by model id: "new" or "price_changed".
	Markers map[string]string `json:"markers"`
}

type configPhase struct {
	Phase string `json:"phase"`
	Model string `json:"model"`
}

type configConcurrency struct {
	// ReviewWIP is how many open PRs may await review before a run starts.
	ReviewWIP int `json:"review_wip"`
	// PlatformCap is the concurrent jobs the platform allows one account.
	PlatformCap int `json:"platform_cap"`
	// PollMinutes is the interval a scheduled tick waits after the last poll.
	PollMinutes int `json:"poll_minutes"`
}

// config serves GET /api/config. The platform cap is the dispatcher's own
// WINGMAN_ variable, which this service is deployed with too; Review WIP is the
// owner's saved value, that variable's while none is saved; and the poll
// interval is the owner's saved one. A nil Getenv reads the process environment.
func (d Deps) config(w http.ResponseWriter, r *http.Request) {
	getenv := d.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	limits, _, err := dispatcher.ConcurrencySettings(getenv)
	if err != nil {
		d.Logger.Error("configNotRead", "err", err.Error())
		http.Error(w, "reading the configuration", http.StatusInternalServerError)
		return
	}
	limits = limits.OrDefault()
	reviewWIP, err := d.reviewWIPValue(r.Context(), getenv)
	if err != nil {
		d.Logger.Error("reviewWIPEnvNotRead", "err", err.Error())
		http.Error(w, "reading the configuration", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(configResponse{
		Phases: []configPhase{
			{Phase: "plan", Model: runner.DefaultPlanModel()},
			{Phase: "build", Model: runner.DefaultModel()},
			{Phase: "review", Model: runner.DefaultReviewModels()[0]},
		},
		Concurrency: configConcurrency{
			ReviewWIP:   reviewWIP,
			PlatformCap: limits.PlatformCap,
			PollMinutes: d.pollMinutes(r.Context()),
		},
		PeakWindows: peakModels(providers.RunModels()),
		Markers:     d.markers(r.Context()),
	})
}

// pollMinutes is the interval the dispatcher polls on: the owner's saved one,
// or the default it falls back to while there is no store or none can be read.
func (d Deps) pollMinutes(ctx context.Context) int {
	if d.PollInterval == nil {
		return dispatcher.DefaultPollMinutes
	}
	n, err := d.PollInterval.Value(ctx)
	if err != nil {
		d.Logger.Warn("pollIntervalNotRead", "err", err.Error(), "poll_minutes", dispatcher.DefaultPollMinutes)
		return dispatcher.DefaultPollMinutes
	}
	return n
}

// markers is the models' marks, empty while there is no store or none can be read.
func (d Deps) markers(ctx context.Context) map[string]string {
	if d.ModelMarkers == nil {
		return map[string]string{}
	}
	marks, err := d.ModelMarkers.Read(ctx)
	if err != nil {
		d.Logger.Warn("modelMarkersNotRead", "err", err.Error())
		return map[string]string{}
	}
	return marks
}

// ModelMarkerStore reads the models' marks and clears them as a save does.
type ModelMarkerStore interface {
	Read(ctx context.Context) (map[string]string, error)
	ClearOnSave(ctx context.Context, chosen []string) error
}

// clearMarkers clears the price_changed marks and the new mark of each chosen
// model after a save that succeeded. A mark that cannot be cleared is logged and
// stays, since the save itself stands.
func (d Deps) clearMarkers(ctx context.Context, chosen []string) {
	if d.ModelMarkers == nil {
		return
	}
	if err := d.ModelMarkers.ClearOnSave(ctx, chosen); err != nil {
		d.Logger.Error("modelMarkersNotCleared", "err", err.Error())
	}
}

// clearsMarkers is h, clearing the price_changed marks when it answers with a
// success, for the Configuration saves that choose no model.
func (d Deps) clearsMarkers(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		h(rec, r)
		if rec.status >= 200 && rec.status < 300 {
			d.clearMarkers(r.Context(), nil)
		}
	}
}

// statusRecorder remembers the status a handler wrote.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}
