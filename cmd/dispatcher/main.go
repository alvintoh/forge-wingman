// Command dispatcher is the scheduled job that polls Linear and dispatches runs.
//
// It reads the issues Linear has delegated to the configured agent, queues the
// ones it can build, and dispatches the queued runs admission lets start, in
// priority order, each into the repository its ticket names. Everything it
// holds is a reference to a value provisioned with the job: the Linear app's
// client credentials, the GitHub App's private key and the OpenCode Go key
// admission reads the plan's live usage with are read from Secret Manager as
// the run starts, and the allowlist a ticket's repo: label must name is read
// from the owner database. Each poll mints its own Linear token and revokes it
// as the poll ends, and mints its own GitHub App installation token, falling
// back to the personal GitHub token when the App token cannot be minted.
//
// The job runs under its own service account, holds the store, the Linear
// credentials, the GitHub App key (and the personal token it falls back to),
// the OpenCode Go key and the notice webhook, and holds nothing that reaches a
// repository beyond the App's installation scope.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"cloud.google.com/go/firestore"
	secretmanager "cloud.google.com/go/secretmanager/apiv1"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
	"github.com/alvintoh/forge-wingman/internal/linear"
	"github.com/alvintoh/forge-wingman/internal/money"
	"github.com/alvintoh/forge-wingman/internal/providers"
	"github.com/alvintoh/forge-wingman/internal/runner"
	"github.com/alvintoh/forge-wingman/internal/store"
	"github.com/alvintoh/forge-wingman/internal/webhook"
)

const (
	// runWorkflow and runBranch are the workflow a dispatch starts and the ref
	// it starts it from: the runner's federation trusts main only, and run.yml's
	// jobs refuse any other ref.
	runWorkflow = "run.yml"
	runBranch   = "main"
	// githubAppKeySecret names the Secret Manager secret holding the GitHub
	// App's private key, which a poll signs its JWT with and whose installation
	// token every GitHub call uses.
	githubAppKeySecret = "github-app-private-key"
	// githubTokenSecret names the personal token a poll falls back to when the
	// App installation token cannot be minted.
	githubTokenSecret = "github-token"
	// noticeWebhookSecret names the Slack webhook notices are posted to, read
	// only when a notice is waiting.
	noticeWebhookSecret = "notice-webhook-url"
	// goUsageKeySecret names the Secret Manager secret holding the OpenCode Go
	// key the live usage read authenticates with: the same key the runner's
	// model calls bill against, so the windows it reports are the runs' own.
	goUsageKeySecret = "opencode-api-key"
	// requestTimeout bounds one call to Linear or GitHub, so a poll cannot sit
	// on a hung connection until Cloud Run's own deadline.
	requestTimeout = 30 * time.Second
)

// budgetConfig is FR-22's admission ceilings for the provider that serves the
// dispatched model: that provider's own rolling allowance windows and its
// per-model monthly caps, plus the cash ceiling and the GitHub Actions
// free-minutes allowance shared by every provider, all read from provider
// configuration rather than hardcoded. The cash ceiling is a calendar
// month (GitHub's own billing cycle); the runner-minutes ceiling is GitHub
// Actions' free 3,000 minutes/month on a private target repository, which is
// GitHub Pro's $18 of included use at $0.006 a standard Linux minute
// (docs.github.com, "GitHub Actions billing"), hard-stopped there by default (RatePerMinute zero) since no payment method is
// assumed configured. The windows meter SettledProviderCostMicros, which the
// harness's runs do not yet fill; TODO(FRG-47) tracks that. A per-model cap
// binds a run only on the model it names.
func budgetConfig(provider string) dispatcher.BudgetConfig {
	return dispatcher.BudgetConfig{
		ProviderWindows: dispatcher.ProviderWindows(provider),
		ModelCaps:       capWindows(providers.ModelCaps(provider)),
		Cash:            dispatcher.Window{Name: dispatcher.CeilingCash, Calendar: true, Limit: providers.CashLimit()},
		Runner:          dispatcher.RunnerMinutes{FreeMinutes: providers.RunnerFreeMinutes()},
	}
}

// capWindows is a plan's per-model caps as the dispatcher meters them, or nil
// when it caps none.
func capWindows(caps map[string]providers.Window) map[string]dispatcher.Window {
	if len(caps) == 0 {
		return nil
	}
	windows := make(map[string]dispatcher.Window, len(caps))
	for model, w := range caps {
		windows[model] = dispatcher.Window{Name: w.Name, Period: w.Period, Limit: w.Limit}
	}
	return windows
}

const (
	// maxFactsTried is how many of a plan's dated facts one poll tries, newest
	// first, before metering the plan by its own windows.
	maxFactsTried = 3
	// factsReadTimeout bounds one read of a plan's facts, so one that hangs leaves
	// the poll time to try the next.
	factsReadTimeout = 5 * time.Second
)

// factsReader reads the dated facts the weekly refresh stored for a plan.
type factsReader interface {
	// FactsDates is the date of each stored document, newest first.
	FactsDates(ctx context.Context, provider string) ([]string, error)
	FactsOn(ctx context.Context, provider, date string) (facts providers.Facts, ok bool, err error)
}

// planModelLimits is one plan's published monthly limit per model, by the full
// model id a run names.
type planModelLimits map[string]money.Micros

// readModelLimits reads each plan's per-model limits once, for the whole poll. A
// refresh that could not read the vendor's page keeps the last good limits in the
// facts, so those stand; a plan whose facts cannot be read, or hold no limits, has
// none here and is metered by its own windows. A plan with no windows is skipped,
// since limits only meter windows.
func readModelLimits(ctx context.Context, logger *slog.Logger, reader factsReader, plans []string) map[string]planModelLimits {
	limits := map[string]planModelLimits{}
	for _, plan := range plans {
		if len(providers.Windows(plan)) == 0 {
			continue
		}
		dates, err := factsDates(ctx, reader, plan)
		if err != nil {
			logger.Warn("modelLimitsNotRead", "plan", plan, "err", err.Error())
			continue
		}
		if len(dates) == 0 {
			logger.Warn("modelLimitsNeverStored", "plan", plan)
			continue
		}
		facts, date, ok := newestReadableFacts(ctx, logger, reader, plan, dates)
		if !ok {
			logger.Warn("modelLimitsNotRead", "plan", plan, "tried", min(len(dates), maxFactsTried))
			continue
		}
		limits[plan] = facts.ModelLimits.ByModel(plan)
		attrs := []any{"plan", plan, "facts", date, "last_good_read_on", facts.ModelLimits.Source.LastGoodReadOn, "models", len(limits[plan])}
		switch {
		case date != dates[0]:
			logger.Warn("modelLimitsReadFromEarlierFacts", attrs...)
		case facts.ModelLimits.Source.State == providers.ReadCouldNotRead:
			logger.Warn("modelLimitsCarriedForward", attrs...)
		default:
			logger.Info("modelLimitsRead", attrs...)
		}
	}
	return limits
}

func factsDates(ctx context.Context, reader factsReader, plan string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, factsReadTimeout)
	defer cancel()
	return reader.FactsDates(ctx, plan)
}

// newestReadableFacts is the newest of plan's facts at dates that reads, and its
// date, trying at most maxFactsTried and logging each that does not.
func newestReadableFacts(ctx context.Context, logger *slog.Logger, reader factsReader, plan string, dates []string) (facts providers.Facts, date string, ok bool) {
	read := func(date string) (providers.Facts, bool, error) {
		ctx, cancel := context.WithTimeout(ctx, factsReadTimeout)
		defer cancel()
		return reader.FactsOn(ctx, plan, date)
	}
	for _, date := range dates[:min(len(dates), maxFactsTried)] {
		facts, ok, err := read(date)
		if err != nil {
			logger.Warn("planFactsNotRead", "plan", plan, "facts", date, "err", err.Error())
			continue
		}
		if ok {
			return facts, date, true
		}
	}
	return providers.Facts{}, "", false
}

// withModelLimits is c with every plan's budget counting its models against
// limits, the one set the whole poll is judged by. A plan with no limits keeps
// its budget as it was.
func withModelLimits(logger *slog.Logger, c dispatcher.Config, limits map[string]planModelLimits) dispatcher.Config {
	apply := func(plan string, budget dispatcher.BudgetConfig) dispatcher.BudgetConfig {
		limited, ok := budget.WithModelLimits(limits[plan])
		if !ok && len(limits[plan]) > 0 {
			logger.Warn("modelLimitsNotApplied", "plan", plan, "reason", "windows-without-a-share")
		}
		return limited
	}
	c.Budget = apply(runner.Provider(c.Model), c.Budget)
	c.PlanBudgets = slices.Clone(c.PlanBudgets)
	for i, p := range c.PlanBudgets {
		c.PlanBudgets[i].Budget = apply(p.Plan, p.Budget)
	}
	return c
}

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, logger, os.Getenv)
	stop()
	if err != nil {
		logger.Error("dispatcherFailed", "err", err)
		os.Exit(1)
	}
}

// config is what one poll needs: the project whose store is the queue, the
// Linear agent it acts for, and the optional concurrency limits and tuning,
// where zero means the default. The tokens are not here because a poll reads
// them from Secret Manager.
type config struct {
	project     string
	delegate    string
	githubAppID string
	limits      dispatcher.Limits
	tuning      dispatcher.Tuning
	twoStage    bool
	// decisionTimeout is how long a run waits on an owner decision; zero takes
	// the code default.
	decisionTimeout time.Duration
	// decisionMode is whether a plan's decisions wait for the owner or take the recommended option.
	decisionMode runner.DecisionMode
}

func loadConfig(getenv func(string) string) (config, error) {
	c := config{
		project:     getenv("GOOGLE_CLOUD_PROJECT"),
		delegate:    getenv("LINEAR_DELEGATE"),
		githubAppID: strings.TrimSpace(getenv("GITHUB_APP_ID")),
	}
	var missing []string
	for _, kv := range [][2]string{
		{"GOOGLE_CLOUD_PROJECT", c.project},
		{"LINEAR_DELEGATE", c.delegate},
	} {
		if kv[1] == "" {
			missing = append(missing, kv[0])
		}
	}
	if len(missing) > 0 {
		return config{}, fmt.Errorf("missing environment: %v", missing)
	}
	var err error
	if c.limits, c.tuning, err = dispatcher.ConcurrencySettings(getenv); err != nil {
		return config{}, err
	}
	if c.limits.ReviewWIP, err = dispatcher.EnvironmentReviewWIP(getenv); err != nil {
		return config{}, err
	}
	c.twoStage = dispatcher.TwoStage(getenv)
	if raw := strings.TrimSpace(getenv("WINGMAN_DECISION_TIMEOUT")); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d <= 0 {
			return config{}, fmt.Errorf("WINGMAN_DECISION_TIMEOUT = %q is not a positive duration", raw)
		}
		c.decisionTimeout = d
	}
	if c.decisionMode, err = runner.ParseDecisionMode(getenv("WINGMAN_DECISIONS")); err != nil {
		return config{}, fmt.Errorf("WINGMAN_DECISIONS: %w", err)
	}
	return c, nil
}

// repositoryLister is the owner's project allowlist as the dispatcher reads it.
type repositoryLister interface {
	Repositories(ctx context.Context) ([]string, error)
}

// listedRepositories is the repositories the owner listed. An entry that is not
// owner/name fails the read rather than being skipped: a list that cannot be
// trusted whole admits nothing.
func listedRepositories(ctx context.Context, projects repositoryLister) ([]string, error) {
	repos, err := projects.Repositories(ctx)
	if err != nil {
		return nil, err
	}
	for _, repo := range repos {
		if !store.ValidRepository(repo) {
			return nil, fmt.Errorf("listed repository %q is not owner/name", repo)
		}
	}
	return repos, nil
}

// ownerRepositories reads the allowlist from the owner database once, for the
// poll that follows.
func ownerRepositories(ctx context.Context, owner *firestore.Client) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	return listedRepositories(ctx, store.NewProjects(owner))
}

// repositoryOwner returns the GitHub account owning the listed repositories.
// The caller passes the listedRepositories output, so each repo is valid
// owner/name; they must all share one owner since one installation token
// covers only that account.
func repositoryOwner(repos []string) (string, error) {
	if len(repos) == 0 {
		return "", errors.New("no listed repository names the GitHub account owner")
	}
	owner, _, _ := strings.Cut(repos[0], "/")
	for _, repo := range repos[1:] {
		other, _, _ := strings.Cut(repo, "/")
		if !strings.EqualFold(other, owner) {
			return "", fmt.Errorf("listed repositories %s and %s have different owners", repos[0], repo)
		}
	}
	return owner, nil
}

// githubTokenForPoll mints the App's installation token for every GitHub call
// this poll makes. When the allowlist cannot be read or is empty, the listed
// repositories have no single owner, the App id is unset, or the key or
// exchange fails, it falls back to the personal github-token and logs
// githubAppTokenFallback with the reason, so a poll runs whichever of the
// merge and the apply lands first.
func githubTokenForPoll(ctx context.Context, logger *slog.Logger, token func(context.Context, string) (string, error), appID string, repos []string, reposErr error, gh dispatcher.GitHub) (string, error) {
	fallback := func(reason string) (string, error) {
		logger.Warn("githubAppTokenFallback", "reason", reason)
		personal, err := token(ctx, githubTokenSecret)
		if err != nil {
			return "", err
		}
		if personal == "" {
			return "", errors.New("github-token secret is empty")
		}
		return personal, nil
	}
	if reposErr != nil {
		return fallback(reposErr.Error())
	}
	if appID == "" {
		return fallback("GITHUB_APP_ID is not set")
	}
	owner, err := repositoryOwner(repos)
	if err != nil {
		return fallback(err.Error())
	}
	key, err := token(ctx, githubAppKeySecret)
	if err != nil {
		return fallback(err.Error())
	}
	minted, err := gh.InstallationToken(ctx, appID, owner, []byte(key))
	if err != nil {
		return fallback(err.Error())
	}
	return minted, nil
}

// githubClientForPoll adds the token githubTokenForPoll returns to the GitHub
// client one poll uses, so every call it makes carries that poll's credential.
func githubClientForPoll(ctx context.Context, logger *slog.Logger, token func(context.Context, string) (string, error), appID string, repos []string, reposErr error, gh dispatcher.GitHub) (dispatcher.GitHub, error) {
	githubToken, err := githubTokenForPoll(ctx, logger, token, appID, repos, reposErr, gh)
	if err != nil {
		return dispatcher.GitHub{}, err
	}
	gh.Token = githubToken
	return gh, nil
}

// settingReader is one of the owner's whole-number settings as a poll reads it.
type settingReader interface {
	Value(ctx context.Context) (int, error)
}

// ownerRunsPerRepo reads the cap once, for the poll that follows. A cap that
// cannot be read is the default, never no cap at all, and one read outside the
// setting's range is held to the nearest end of it, so the cap is never lifted
// past the maximum nor lowered past the minimum.
func ownerRunsPerRepo(ctx context.Context, logger *slog.Logger, reader settingReader) int {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	n, err := reader.Value(ctx)
	if err != nil {
		logger.Warn("runsPerRepoNotRead", "err", err.Error(), "runs_per_repo", dispatcher.DefaultRunsPerRepo)
		return dispatcher.DefaultRunsPerRepo
	}
	held := min(max(n, dispatcher.MinRunsPerRepo), dispatcher.MaxRunsPerRepo)
	if held != n {
		logger.Warn("runsPerRepoOutOfRange", "runs_per_repo", n, "held_to", held)
	}
	return held
}

// ownerReviewWIP reads the owner's saved Review WIP once, for the poll that
// follows. None saved, one that cannot be read, or one out of range is env, the
// dispatcher's environment value, so a bad stored value never lifts the limit
// nor admits nothing. It is the one place the poll bounds that read.
func ownerReviewWIP(ctx context.Context, logger *slog.Logger, reader dispatcher.ReviewWIPReader, env int) int {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	return dispatcher.EffectiveReviewWIP(ctx, logger, reader, env)
}

// ownerLimits reads the owner's saved caps once, for the poll that follows: the
// runs-per-repo cap and Review WIP, each falling back as its reader does.
func ownerLimits(ctx context.Context, logger *slog.Logger, env dispatcher.Limits, runsPerRepo settingReader, reviewWIP dispatcher.ReviewWIPReader) dispatcher.Limits {
	env.RepoCap = ownerRunsPerRepo(ctx, logger, runsPerRepo)
	env.ReviewWIP = ownerReviewWIP(ctx, logger, reviewWIP, env.OrDefault().ReviewWIP)
	return env
}

// pollClock is the record of the last polls and the last wake request as an
// execution reads and stamps it.
type pollClock interface {
	Times(ctx context.Context) (dispatcher.PollTimes, error)
	MarkPolled(ctx context.Context, scheduled bool) error
}

// ownerPollInterval reads the owner's interval once. One that cannot be read,
// or is not an interval the owner may save, is the default 15 minutes, so the
// dispatcher never polls less often than it did before the setting existed.
func ownerPollInterval(ctx context.Context, logger *slog.Logger, reader settingReader) time.Duration {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	n, err := reader.Value(ctx)
	if err == nil && !dispatcher.ValidPollMinutes(n) {
		err = fmt.Errorf("%d is not an interval the owner may save", n)
	}
	if err != nil {
		logger.Warn("pollIntervalNotRead", "err", err.Error(), "poll_minutes", dispatcher.DefaultPollMinutes)
		n = dispatcher.DefaultPollMinutes
	}
	return time.Duration(n) * time.Minute
}

// decidePoll decides this execution, reading nothing but the owner's interval
// and the poll times. A wake always polls; a scheduled tick polls only once the
// interval has passed since the last scheduled poll. Poll times that cannot be
// read let the execution poll, as every one did before the setting existed, as
// a wake's poll, so it never delays the next tick.
func decidePoll(ctx context.Context, logger *slog.Logger, interval settingReader, clock pollClock, now time.Time) dispatcher.PollStart {
	every := ownerPollInterval(ctx, logger, interval)
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	times, err := clock.Times(ctx)
	start := dispatcher.PollDue(times, every, now)
	if err != nil {
		logger.Warn("pollTimesNotRead", "err", err.Error())
		start = dispatcher.PollStart{Due: true, Reason: "poll-times-unread"}
	}
	minutes := int(every / time.Minute)
	if !start.Due {
		logger.Info("pollSkipped", "reason", start.Reason, "last_scheduled_poll", times.LastScheduled, "poll_minutes", minutes)
		return start
	}
	logger.Info("pollStarting", "reason", start.Reason, "scheduled", start.Scheduled, "poll_minutes", minutes)
	return start
}

// pollSetup readies a poll after the decision to make one: the credentials and
// clients it needs, returning the poll itself.
type pollSetup func(ctx context.Context) (func(ctx context.Context) error, error)

// gatedPoll runs one execution: decide, set up, stamp, poll. The stamp comes
// after setup and just before the poll's first read, so a poll whose setup
// fails stamps nothing and leaves every wake recorded before it pending for the
// next execution, while a wake recorded before the stamp is one the poll's reads
// cover. A stamp that cannot be written is logged and the poll goes ahead.
func gatedPoll(ctx context.Context, logger *slog.Logger, interval settingReader, clock pollClock, now time.Time, setup pollSetup) error {
	start := decidePoll(ctx, logger, interval, clock, now)
	if !start.Due {
		return nil
	}
	poll, err := setup(ctx)
	if err != nil {
		return err
	}
	stampCtx, cancel := context.WithTimeout(ctx, requestTimeout)
	err = clock.MarkPolled(stampCtx, start.Scheduled)
	cancel()
	if err != nil {
		logger.Warn("pollStartNotRecorded", "err", err.Error())
	}
	return poll(ctx)
}

// runsAtOnceAdopter makes the owner's N the one admission claims under.
type runsAtOnceAdopter interface {
	AdoptRunsAtOnce(ctx context.Context, n int) error
}

// adoptRunsAtOnce reads the owner's N once and makes it the N the poll that
// follows claims under, held to 1..RunsAtOnceMax(platformCap). An N that
// cannot be read, or cannot be adopted, leaves the N the last poll adopted
// rather than guess one, which could raise it past what the owner set.
func adoptRunsAtOnce(ctx context.Context, logger *slog.Logger, reader settingReader, adopter runsAtOnceAdopter, platformCap int) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	n, err := reader.Value(ctx)
	if err != nil {
		logger.Warn("runsAtOnceNotRead", "err", err.Error())
		return
	}
	held := min(max(n, dispatcher.MinRunsAtOnce), dispatcher.RunsAtOnceMax(platformCap))
	if held != n {
		logger.Warn("runsAtOnceOutOfRange", "runs_at_once", n, "held_to", held)
	}
	if err := adopter.AdoptRunsAtOnce(ctx, held); err != nil {
		logger.Warn("runsAtOnceNotAdopted", "err", err.Error(), "runs_at_once", held)
	}
}

// slackPoster opens the Slack poster from the webhook secret, trimmed of the
// newline a value added with echo carries, which no URL parses with.
func slackPoster(token func(context.Context, string) (string, error), client *http.Client) func(context.Context) (dispatcher.Poster, error) {
	return func(ctx context.Context) (dispatcher.Poster, error) {
		webhook, err := token(ctx, noticeWebhookSecret)
		if err != nil {
			return nil, err
		}
		return dispatcher.Slack{Webhook: strings.TrimSpace(webhook), Client: client}, nil
	}
}

// run polls once, unless a scheduled tick comes before the owner's interval has
// passed: the schedule and every wake start the job, and one execution is at
// most one poll.
func run(ctx context.Context, logger *slog.Logger, getenv func(string) string) error {
	started := time.Now()
	logger.Info("dispatcherStarted")
	c, err := loadConfig(getenv)
	if err != nil {
		return err
	}
	fsc, err := store.OpenFirestore(ctx, c.project)
	if err != nil {
		return fmt.Errorf("firestore client: %w", err)
	}
	defer func() { _ = fsc.Close() }()
	// The setup's clients outlive it, into the poll, so they close as run returns.
	var secretsClient *secretmanager.Client
	defer func() {
		if secretsClient != nil {
			_ = secretsClient.Close()
		}
	}()
	var tokens *linear.PollSource
	defer func() {
		if tokens != nil {
			start := time.Now()
			linear.RevokeAll(ctx, tokens, logger)
			dispatcher.LogPhase(logger, "revoke", start, time.Now())
		}
	}()
	return gatedPoll(ctx, logger, store.NewPollInterval(fsc), store.NewPollClock(fsc), started, func(ctx context.Context) (func(context.Context) error, error) {
		installRates(ctx, logger, store.NewModelRates(fsc))
		var err error
		if secretsClient, err = secretmanager.NewClient(ctx); err != nil {
			return nil, fmt.Errorf("secret manager client: %w", err)
		}
		secrets := dispatcher.NewSecrets(c.project, secretsClient)
		client := &http.Client{Timeout: requestTimeout}
		creds, err := linear.ReadCredentials(ctx, linear.DispatchApp, secrets.Token, client)
		if err != nil {
			return nil, err
		}
		tokens = linear.NewPollSource(creds)
		repos, reposErr := ownerRepositories(ctx, fsc)
		gh := dispatcher.GitHub{Workflow: runWorkflow, Branch: runBranch, Client: client,
			Models: dispatcher.NewModelChoiceReader(store.NewModelChoice(fsc), logger)}
		gh, err = githubClientForPoll(ctx, logger, secrets.Token, c.githubAppID, repos, reposErr, gh)
		if err != nil {
			return nil, err
		}
		c.limits = ownerLimits(ctx, logger, c.limits, store.NewRunsPerRepo(fsc), store.NewReviewWIP(fsc))
		dispatcher.LogPhase(logger, "setup", started, time.Now())
		queue := store.NewQueue(fsc).WithLogger(logger)
		adoptRunsAtOnce(ctx, logger, store.NewRunsAtOnce(fsc), queue, c.limits.OrDefault().PlatformCap)
		plans := store.NewPlans(fsc)
		model := runner.DefaultModel()
		others, err := planBudgets(providers.PaidPlans(), model)
		if err != nil {
			return nil, err
		}
		pollWith := pollConfig(ctx, logger, plans, c, repos, reposErr, model, others)
		tickets := dispatcher.Linear{Tokens: tokens, Delegate: c.delegate, Client: client}
		return func(ctx context.Context) error {
			_, err := dispatcher.Poll(ctx, dispatcher.Deps{
				Source: tickets,
				// The same client moves a claimed ticket In Progress and puts it back
				// when a requeue or an abandon undoes the claim.
				TicketStates: tickets,
				Queue:        queue,
				Verdicts:     queue,
				Reach:        store.NewReaches(fsc),
				Holds:        queue,
				// The projects the owner may add are read as the agent the poll acts for,
				// and recorded where the surface reads them without a Linear credential.
				LinearProjects: tickets,
				ProjectRecords: store.NewProjectNames(fsc),
				ProjectPhases:  projectPhaseDeps(fsc, queue, tickets),
				Estimator:      store.NewEstimates(fsc),
				Visibility:     gh,
				Providers:      store.NewProviders(fsc),
				// Admission reads the OpenCode Go plan's live windows with the key the
				// runs bill against, held in Secret Manager rather than the environment.
				GoUsage: dispatcher.GoUsageClient{
					Token:  func(ctx context.Context) (string, error) { return secrets.Token(ctx, goUsageKeySecret) },
					Client: client,
				},
				Breaker:    store.NewBreaker(fsc),
				Phases:     store.NewPhases(fsc),
				PeakModes:  store.NewPeakModes(fsc),
				Notices:    store.NewNotices(fsc),
				OpenPoster: slackPoster(secrets.Token, client),
				Plans:      plans,
				ModelPlans: plans,
				// An unlabelled run is given the cheapest model whose settled runs of
				// its size have passed the bar, read from the same records the
				// surface's model comparison reads.
				ModelRecords: store.NewRecords(fsc).WithLogger(logger),
				Overrides:    dispatcher.LabelOverrides{},
				Workflow:     gh,
				OpenPRs:      gh,
				Branches:     gh,
				// The rewrite rate is measured from the same GitHub the dispatch uses,
				// and recorded on the run rows the queue holds.
				PullRequests: gh,
				Rewrites:     store.NewRewrites(fsc),
				OpenRewrites: store.NewOpenRewrites(fsc),
				Escapes:      store.NewAutoMergeSwitches(fsc),
				Reverts:      gh,
				Checks:       dispatcher.ChecksDeps{Runs: store.NewChecks(fsc), GitHub: gh, Branch: runBranch},
				RulesetMarks: store.NewRulesetMarks(fsc),
				Runs:         gh,
				Minutes:      store.NewGitHubMinutes(fsc),
				// A repair's slot is a reservation in the queue's own ledger.
				ConflictedPulls: gh,
				PullRepairs:     queue,
				Decisions:       queue,
				Elicit:          webhook.Linear{Tokens: tokens},
				Teller:          webhook.Linear{Tokens: tokens},
				Logger:          logger,
				Now:             time.Now,
			}, pollWith)
			return err
		}, nil
	})
}

// installRates loads the rate catalogue once for the poll, so the rates a claim
// records its version from are the rates it was chosen by. It runs before
// pollConfig, which reads the snapshot for the build candidates.
func installRates(ctx context.Context, logger *slog.Logger, src providers.RateSource) {
	providers.NewLoader(src, logger).Load(ctx)
}

// pollConfig is the boundary one poll admits inside: the owner's repositories,
// the default model's budget and plans, each metered by the model limits facts
// holds, and the models an unlabelled run may be given at claim.
func pollConfig(ctx context.Context, logger *slog.Logger, facts factsReader, c config, repos []string, reposErr error, model string, others []dispatcher.PaidPlan) dispatcher.Config {
	limits := readModelLimits(ctx, logger, facts, providers.PaidPlans())
	return withModelLimits(logger, dispatcher.Config{Repos: repos, ReposErr: reposErr, Budget: budgetConfig(runner.Provider(model)), Model: model,
		Plans: providers.Plans(), BuildCandidates: providers.BuildCandidates(), PlanBudgets: others, Limits: c.limits,
		Tuning: c.tuning, LastResortPlans: lastResortPlans(), TwoStage: c.twoStage, DecisionTimeout: c.decisionTimeout,
		DecisionMode: c.decisionMode}, limits)
}

// planBudgets is every paid plan after the default model's in order, each with
// its own budget and models, which judge a run already claimed on it. The first
// plan in order must be the default model's, since that is where every run starts.
func planBudgets(order []string, model string) ([]dispatcher.PaidPlan, error) {
	if len(order) == 0 {
		return nil, nil
	}
	if first := runner.Provider(model); order[0] != first {
		return nil, fmt.Errorf("the first paid plan is %s, not %s, the default model's", order[0], first)
	}
	var others []dispatcher.PaidPlan
	for _, plan := range order[1:] {
		m := providers.PlanModels(plan)
		others = append(others, dispatcher.PaidPlan{
			Plan: plan, Budget: budgetConfig(plan),
			Models: runner.ModelLabels{Build: m.Build, Review: m.Review, Plan: m.Plan},
		})
	}
	return others, nil
}

// lastResortPlans is each configured plan's own free models, in the order the
// configuration names them.
func lastResortPlans() [][]string {
	var rungs [][]string
	for _, plan := range providers.LastResortPlans() {
		rungs = append(rungs, providers.LastResortModels(plan))
	}
	return rungs
}

// projectPhaseDeps wires the phase poll: the run rows and their marks to queue,
// and the tickets read, moved and cancelled to tickets.
func projectPhaseDeps(fsc *firestore.Client, queue *store.Queue, tickets dispatcher.Linear) dispatcher.ProjectPhaseDeps {
	return dispatcher.ProjectPhaseDeps{
		Projects:  store.NewPhases(fsc),
		Snapshots: store.NewPhaseSnapshots(fsc),
		Runs:      queue,
		Issues:    tickets,
		Closures:  queue,
		Archived:  tickets,
		Completer: tickets,
		DoneMarks: queue,
		Starts:    store.NewBlockerStarts(fsc),
		AutoMerge: store.NewAutoMergeSwitches(fsc),
	}
}
