package main

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
	"github.com/alvintoh/forge-wingman/internal/runner"
	"github.com/alvintoh/forge-wingman/internal/store"
)

// RunningReader lists the runs in flight: one entry per ledger reservation. It
// has no write method — the view reads what the claims already recorded.
type RunningReader interface {
	Running(ctx context.Context) ([]store.Running, error)
	// EndedRemovals lists the removals that ended after since, oldest first.
	EndedRemovals(ctx context.Context, since time.Time) ([]store.EndedRemoval, error)
}

// ProgressReader reads the newest progress of each run in flight. It never
// fails: a run whose progress was not read is absent from the map.
type ProgressReader interface {
	Progress(ctx context.Context, runs []store.Running) map[progressKey]*store.Progress
}

// runningResponse is the running endpoint's wire shape: the runs in flight,
// oldest claim first. It carries no cost, write set or run body.
type runningResponse struct {
	Runs []runningRun `json:"runs"`
	// Removed is the runs the owner lately asked to remove that have left the list.
	Removed []removedRun `json:"removed"`
}

// removedRun is one run that left the list after the owner asked to remove it.
type removedRun struct {
	Ticket string `json:"ticket"`
	Repo   string `json:"repo"`
	// EndedFirst is whether the run ended by itself first, so its result stands.
	EndedFirst bool `json:"ended_first"`
}

// removedShownFor is how long the list says that a run left it.
const removedShownFor = 10 * time.Minute

type runningRun struct {
	// Run and Attempt are what a removal of this row names.
	Run          string `json:"run"`
	Attempt      int    `json:"attempt"`
	Ticket       string `json:"ticket"`
	TicketURL    string `json:"ticket_url"`
	Repo         string `json:"repo"`
	Stage        string `json:"stage"`
	StageRunURL  string `json:"stage_run_url"`
	ClaimedAt    string `json:"claimed_at"`
	Title        string `json:"title"`
	LimitMinutes int    `json:"limit_minutes"`
	// Progress is the run's newest progress report, null when none was read.
	Progress *runningProgress `json:"progress"`
	// Ended is whether the run already recorded how it ended.
	Ended bool `json:"ended"`
	// Removal is how the owner's request to remove the run stands: removalUnderWay,
	// removalFailed, or empty with none.
	Removal string `json:"removal"`
}

// runningProgress is a run's newest progress report: its phase, empty where
// the report named none the runner knows, its step count and diff lines, and
// how long ago Cloud Storage created it.
type runningProgress struct {
	Phase      string `json:"phase"`
	Steps      int64  `json:"steps"`
	Lines      int64  `json:"lines"`
	AgeSeconds int64  `json:"age_seconds"`
}

// running serves GET /api/running: the runs the dispatcher has claimed and not
// yet settled.
func (d Deps) running(w http.ResponseWriter, r *http.Request) {
	if d.Running == nil {
		http.Error(w, "the running view needs a run store", http.StatusServiceUnavailable)
		return
	}
	runs, err := d.Running.Running(r.Context())
	if err != nil {
		d.Logger.Error("runningNotRead", "err", err.Error())
		http.Error(w, "reading the runs in flight", http.StatusInternalServerError)
		return
	}
	now := time.Now()
	removed, err := d.Running.EndedRemovals(r.Context(), now.Add(-removedShownFor))
	if err != nil {
		// The runs are worth serving without the line about those that left.
		d.Logger.Error("endedRemovalsNotRead", "err", err.Error())
	}
	var progress map[progressKey]*store.Progress
	if d.Progress != nil {
		progress = d.Progress.Progress(r.Context(), runs)
	}
	writeJSON(w, http.StatusOK, renderRunning(runs, removed, progress, now))
}

// renderRunning orders the runs oldest claim first and renders each as the view
// draws it, with its progress as of now. A tie on the claim time breaks on the
// ticket and then the stage, so every read answers in the same order.
func renderRunning(runs []store.Running, removed []store.EndedRemoval, progress map[progressKey]*store.Progress, now time.Time) runningResponse {
	sorted := slices.Clone(runs)
	slices.SortFunc(sorted, func(a, b store.Running) int {
		if c := a.ClaimedAt.Compare(b.ClaimedAt); c != 0 {
			return c
		}
		if c := strings.Compare(a.Ticket, b.Ticket); c != 0 {
			return c
		}
		return strings.Compare(a.Stage, b.Stage)
	})
	out := runningResponse{Runs: make([]runningRun, 0, len(sorted)), Removed: make([]removedRun, 0, len(removed))}
	for _, r := range removed {
		out.Removed = append(out.Removed, removedRun{Ticket: r.Ticket, Repo: r.Repo, EndedFirst: r.Kept})
	}
	for _, run := range sorted {
		stage := dispatcher.PhaseStage(run.Stage)
		out.Runs = append(out.Runs, runningRun{
			Run:          run.RunID,
			Attempt:      run.Attempt,
			Ticket:       run.Ticket,
			TicketURL:    ticketURL(run.TicketURL, run.Ticket),
			Repo:         run.Repo,
			Stage:        stage,
			StageRunURL:  stageRunURL(run.StageRunURL, run.Repo),
			ClaimedAt:    run.ClaimedAt.UTC().Format(time.RFC3339),
			Title:        run.Title,
			LimitMinutes: runner.RunLimitMinutes(stage),
			Progress:     renderProgress(progress[progressKeyOf(run)], now),
			Ended:        run.Ended,
			Removal:      removalStanding(run, now),
		})
	}
	return out
}

// How a row's removal stands, matched as strings by the page.
const (
	removalUnderWay = "removing"
	removalFailed   = "failed"
)

// removalStanding is how run's removal stands at now: one still under way past
// dispatcher.RemovalTimeout has failed, whether or not the dispatcher said so.
func removalStanding(run store.Running, now time.Time) string {
	switch {
	case run.NotRemoved, run.Removing && now.Sub(run.RemoveRequestedAt) > dispatcher.RemovalTimeout:
		return removalFailed
	case run.Removing:
		return removalUnderWay
	}
	return ""
}

// ticketURL returns raw when it is the Linear issue of ticket —
// https://linear.app/<workspace>/issue/<ticket>, optionally followed by the
// issue's slug — and "" for anything else, so only this ticket's own issue is
// served as a link.
func ticketURL(raw, ticket string) string {
	parts := httpsSegments(raw, "linear.app")
	if ticket == "" {
		return ""
	}
	if len(parts) < 3 || len(parts) > 4 || parts[0] == "" || parts[1] != "issue" || parts[2] != ticket {
		return ""
	}
	if len(parts) == 4 && parts[3] == "" {
		return ""
	}
	return raw
}

// stageRunURL returns raw when it is the Actions run at
// https://github.com/<owner>/<repo>/actions/runs/<digits> for repository — the
// repository compared ignoring case — and "" for anything else, so only an
// address of this run's own repository is served as a link. A repository the row
// does not hold matches nothing, which the comparison already refuses.
func stageRunURL(raw, repository string) string {
	parts := httpsSegments(raw, "github.com")
	if len(parts) != 5 || !strings.EqualFold(parts[0]+"/"+parts[1], repository) ||
		parts[2] != "actions" || parts[3] != "runs" || !digits(parts[4]) {
		return ""
	}
	return raw
}

// httpsSegments returns raw's path segments when it is an https URL on host with
// no userinfo, query or fragment, and nil otherwise: the shape both addresses
// above are read from.
func httpsSegments(raw, host string) []string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host != host || u.User != nil ||
		u.RawQuery != "" || u.Fragment != "" {
		return nil
	}
	return strings.Split(strings.TrimPrefix(u.Path, "/"), "/")
}

// digits reports whether s is one or more decimal digits.
func digits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func renderProgress(p *store.Progress, now time.Time) *runningProgress {
	if p == nil {
		return nil
	}
	return &runningProgress{Phase: string(p.Phase), Steps: p.Steps, Lines: p.Lines,
		AgeSeconds: max(0, int64(now.Sub(p.Created)/time.Second))}
}
