// Command surface serves the embedded SPA and the JSON endpoints under /api.
package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"cloud.google.com/go/storage"
	"golang.org/x/oauth2/google"
	"golang.org/x/sync/singleflight"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
	"github.com/alvintoh/forge-wingman/internal/providers"
	"github.com/alvintoh/forge-wingman/internal/store"
	"github.com/alvintoh/forge-wingman/internal/webhook"
	"github.com/alvintoh/forge-wingman/web"
)

// commitSHA is the git commit the binary was built from, injected at build time
// via -ldflags "-X main.commitSHA=<sha>"; "dev" for a local build.
var commitSHA = "dev"

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))

	if err := run(logger); err != nil {
		logger.Error("server exited", "err", err)
		os.Exit(1)
	}
}

// run wires the server and blocks until the process is signalled, returning the
// first error that is not a clean shutdown.
func run(logger *slog.Logger) error {
	spa, err := fs.Sub(web.Dist, "dist")
	if err != nil {
		return err
	}

	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}

	// The comparison, plans, run history, running, run-success, no-touch, concurrency, autonomy and peak endpoints
	// read past runs, the runs in flight, the measured merges and the peak mode, so
	// they need the store. A local run without GOOGLE_CLOUD_PROJECT has none and serves
	// the SPA alone, answering those endpoints with 503.
	var comparison ComparisonReader
	var measured MeasuredReader
	var openRewrites OpenRewriteReader
	var peak PeakModeStore
	var autoMerge AutoMergeStore
	var projects ProjectStores
	var inbox InboxStore
	var runs MergeRuns
	var cancels CancelRuns
	var removes RemoveRuns
	var history RunHistoryReader
	var success RunSuccessReader
	var running RunningReader
	var progress ProgressReader
	var retries RunRetries
	var runsCap RunsPerRepoStore
	var reviewWIP ReviewWIPStore
	var pollInterval PollIntervalStore
	var modelChoice ModelChoiceStore
	var modelMarkers ModelMarkerStore
	var runsAtOnce RunsAtOnceStore
	var recommender RunsAtOnceRecommender
	var concurrency ConcurrencyReader
	var plans PlanReader
	var shapes RequestShapeReader
	var recheck Recheck
	var githubMinutes GitHubMinutesReader
	var rates *providers.Loader
	if project := os.Getenv("GOOGLE_CLOUD_PROJECT"); project != "" {
		fsc, err := store.OpenFirestore(context.Background(), project)
		if err != nil {
			return fmt.Errorf("firestore client: %w", err)
		}
		defer func() { _ = fsc.Close() }()
		records := store.NewRecords(fsc).WithLogger(logger)
		comparison, inbox, runs, history, success = records, records, records, records, records
		cancels, removes, shapes = records, records, records
		plans = store.NewPlans(fsc)
		githubMinutes = store.NewGitHubMinutes(fsc)
		rates = providers.NewLoader(store.NewModelRates(fsc), logger)
		measured = store.NewRewrites(fsc)
		openRewrites = store.NewOpenRewrites(fsc)
		peak = store.NewPeakModes(fsc)
		switches := store.NewAutoMergeSwitches(fsc)
		autoMerge = switches
		phases, queue, reaches := store.NewPhases(fsc), store.NewQueue(fsc), store.NewReaches(fsc)
		projectList := store.NewProjects(fsc)
		seedFrontEndChoices(context.Background(), logger, phases, switches)
		retries = queue
		recommender = queue
		running = queue
		concurrency = queue
		projects = ProjectStores{
			Projects: phases, Snapshots: store.NewPhaseSnapshots(fsc), Reaches: reaches,
			Loads: queue, Activity: queue, Starts: phases, Pauses: phases,
			Adds: projectList, Removes: projectList, Names: store.NewProjectNames(fsc), Blockers: phases,
		}
		runsCap = store.NewRunsPerRepo(fsc)
		reviewWIP = store.NewReviewWIP(fsc)
		pollInterval = store.NewPollInterval(fsc)
		modelChoice = store.NewModelChoice(fsc)
		modelMarkers = store.NewModelMarkers(fsc)
		runsAtOnce = store.NewRunsAtOnce(fsc)
		gcs, err := storage.NewClient(context.Background())
		if err != nil {
			return fmt.Errorf("storage client: %w", err)
		}
		defer func() { _ = gcs.Close() }()
		progress = newCachedProgress(store.NewProgresses(gcs, project+"-completions"), logger)
		// The recheck wakes the dispatcher job; without its run endpoint the
		// route answers 503.
		if runURI := os.Getenv("DISPATCHER_RUN_URI"); runURI != "" {
			gcp, err := google.DefaultClient(context.Background(), "https://www.googleapis.com/auth/cloud-platform")
			if err != nil {
				return fmt.Errorf("google credentials: %w", err)
			}
			polls := store.NewPollClock(fsc)
			recheck = Recheck{Waker: webhook.Job{RunURI: runURI, Client: gcp, Requests: polls}, Polls: polls}
		}
	}

	// Merging needs the surface's own GitHub token, which no run job holds.
	// Without it the merge route answers 503.
	var merger PRMerger
	var pulls PullLister
	if token := os.Getenv("WINGMAN_MERGE_TOKEN"); token != "" {
		gh := dispatcher.GitHub{Token: token}
		merger, pulls = gh, gh
	}

	deps := Deps{
		SPA:          spa,
		Logger:       logger,
		Comparison:   comparison,
		Measured:     measured,
		OpenRewrites: openRewrites,
		Peak:         peak,
		AutoMerge:    autoMerge,
		Projects:     projects,
		Inbox:        inbox,
		Runs:         runs,
		Cancels:      cancels,
		Removes:      removes,
		History:      history,
		RunSuccess:   success,
		Running:      running,
		Progress:     progress,
		Retries:      retries,
		Merger:       merger,
		Pulls:        pulls,
		RepoCap:      runsCap,
		ReviewWIP:    reviewWIP,
		PollInterval: pollInterval,
		ModelChoice:  modelChoice,
		ModelMarkers: modelMarkers,
		RunsAtOnce:   runsAtOnce,
		Recommend:    recommender,
		Concurrency:  concurrency,
		Plans:        plans,
		Shapes:       shapes,
		Recheck:      recheck,
		// The pause on private builds while Actions minutes are used up.
		GitHubMinutes: githubMinutes,
	}

	handler, err := gate(context.Background(), logger, withRates(rates, newMux(deps)))
	if err != nil {
		return err
	}

	srv := &http.Server{
		Addr:              ":" + port,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errc := make(chan error, 1)
	go func() {
		logger.Info("listening", "addr", srv.Addr)
		errc <- srv.ListenAndServe()
	}()

	select {
	case err := <-errc:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return srv.Shutdown(shutdownCtx)
	}
}

// Deps are what the surface serves: the SPA it embeds, the stores behind its
// JSON endpoints, and where it reports. A nil store serves every endpoint but
// its own, which answers 503 for want of one.
type Deps struct {
	SPA        fs.FS
	Logger     *slog.Logger
	Comparison ComparisonReader
	Measured   MeasuredReader
	// OpenRewrites reads the open runner PRs the rewrite trend draws them at;
	// nil serves the figures with no open PR.
	OpenRewrites OpenRewriteReader
	Peak         PeakModeStore
	AutoMerge    AutoMergeStore
	Projects     ProjectStores
	Inbox        InboxStore
	Runs         MergeRuns
	Cancels      CancelRuns
	Removes      RemoveRuns
	History      RunHistoryReader
	RunSuccess   RunSuccessReader
	Running      RunningReader
	// Progress reads the runs in flight's progress; nil serves every run's as null.
	Progress ProgressReader
	Retries  RunRetries
	Merger   PRMerger
	Pulls    PullLister
	RepoCap  RunsPerRepoStore
	// ReviewWIP is the owner's saved Review WIP; the configuration and
	// concurrency views fall back to the dispatcher's environment value without
	// it.
	ReviewWIP ReviewWIPStore
	// PollInterval is the owner's poll interval; the configuration endpoint
	// reports the default without it.
	PollInterval PollIntervalStore
	// ModelChoice is the owner's model for each phase.
	ModelChoice ModelChoiceStore
	// ModelMarkers is which models carry a new or price_changed mark.
	ModelMarkers ModelMarkerStore
	RunsAtOnce   RunsAtOnceStore
	Recommend    RunsAtOnceRecommender
	// Concurrency reads the peak in flight and the held runs; the concurrency
	// endpoint needs RepoCap beside it.
	Concurrency ConcurrencyReader
	// Plans and Shapes feed the plans endpoint, which needs both.
	Plans   PlanReader
	Shapes  RequestShapeReader
	Recheck Recheck
	// GitHubMinutes reads the pauses on private-repository dispatch after
	// GitHub Actions minutes ran out.
	GitHubMinutes GitHubMinutesReader
	Getenv        func(string) string
}

// newMux claims /api/ explicitly so an unknown endpoint 404s instead of
// falling through to the SPA's index.html.
func newMux(d Deps) *http.ServeMux {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /healthz", healthz)
	mux.HandleFunc("GET /api/version", version)
	mux.HandleFunc("GET /api/me", me)
	mux.HandleFunc("GET /api/comparison", d.comparison)
	mux.HandleFunc("GET /api/plans", d.plans)
	mux.HandleFunc("GET /api/run-history", d.runHistory)
	mux.HandleFunc("GET /api/run-success", d.runSuccess)
	mux.HandleFunc("GET /api/no-touch", d.noTouch)
	mux.HandleFunc("GET /api/running", d.running)
	mux.HandleFunc("GET /api/autonomy", d.autonomy)
	mux.HandleFunc("GET /api/config", d.config)
	mux.HandleFunc("GET /api/concurrency", d.concurrency)
	mux.HandleFunc("GET /api/peak", d.peak)
	mux.HandleFunc("POST /api/peak", d.clearsMarkers(d.setPeak))
	mux.HandleFunc("POST /api/auto-merge", d.clearsMarkers(d.setAutoMerge))
	mux.HandleFunc("GET /api/runs-per-repo", d.runsPerRepo)
	mux.HandleFunc("POST /api/runs-per-repo", d.clearsMarkers(d.setRunsPerRepo))
	mux.HandleFunc("GET /api/review-wip", d.reviewWIP)
	mux.HandleFunc("POST /api/review-wip", d.clearsMarkers(d.setReviewWIP))
	mux.HandleFunc("GET /api/poll-interval", d.pollInterval)
	mux.HandleFunc("POST /api/poll-interval", d.clearsMarkers(d.setPollInterval))
	mux.HandleFunc("GET /api/model-choice", d.modelChoice)
	mux.HandleFunc("POST /api/model-choice", d.setModelChoice)
	mux.HandleFunc("GET /api/runs-at-once", d.runsAtOnce)
	mux.HandleFunc("POST /api/runs-at-once", d.clearsMarkers(d.setRunsAtOnce))
	mux.HandleFunc("GET /api/projects", d.projects)
	mux.HandleFunc("POST /api/projects/start", d.startProject)
	mux.HandleFunc("POST /api/projects/stop", d.stopProject)
	mux.HandleFunc("POST /api/projects/resume", d.resumeProject)
	mux.HandleFunc("POST /api/projects/add", d.addProject)
	mux.HandleFunc("POST /api/projects/remove", d.removeProject)
	mux.HandleFunc("POST /api/projects/settings", d.clearsMarkers(d.setProjectSettings))
	mux.HandleFunc("POST /api/projects/recheck", d.recheckProjects)
	mux.HandleFunc("GET /api/projects/options", d.projectOptions)
	mux.HandleFunc("GET /api/github-minutes", d.githubMinutes)
	var inboxFlight singleflight.Group
	mux.HandleFunc("GET /api/inbox", d.inbox(&inboxFlight))
	mux.HandleFunc("POST /api/runs/{run}/merge", d.mergeRun)
	mux.HandleFunc("POST /api/runs/{run}/retry", d.retryRun)
	mux.HandleFunc("POST /api/runs/{run}/cancel", d.cancelRun)
	mux.HandleFunc("POST /api/runs/{run}/remove", d.removeRun)
	mux.Handle("GET /api/", http.NotFoundHandler())
	mux.Handle("GET /", spaHandler(d.SPA))

	return mux
}
