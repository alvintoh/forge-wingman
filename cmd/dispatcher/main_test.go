package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
	"github.com/alvintoh/forge-wingman/internal/money"
	"github.com/alvintoh/forge-wingman/internal/providers"
	"github.com/alvintoh/forge-wingman/internal/runner"
	"github.com/alvintoh/forge-wingman/internal/store"
)

func envOf(kv map[string]string) func(string) string {
	return func(k string) string { return kv[k] }
}

func TestLoadConfigReadsTheBoundaries(t *testing.T) {
	c, err := loadConfig(envOf(map[string]string{
		"GOOGLE_CLOUD_PROJECT": "forge-wingman",
		"LINEAR_DELEGATE":      "agent-1",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if c.project != "forge-wingman" || c.delegate != "agent-1" {
		t.Fatalf("config = %+v", c)
	}
}

func configEnv(extra map[string]string) func(string) string {
	kv := map[string]string{"GOOGLE_CLOUD_PROJECT": "forge-wingman", "LINEAR_DELEGATE": "agent-1"}
	for k, v := range extra {
		kv[k] = v
	}
	return envOf(kv)
}

// TestLoadConfigReadsTheDispatchSettings: the concurrency settings and the
// two-stage switch reach the poll's config, and an unusable one fails the load.
func TestLoadConfigReadsTheDispatchSettings(t *testing.T) {
	c, err := loadConfig(configEnv(map[string]string{"WINGMAN_REVIEW_WIP": "4", "WINGMAN_RISE_WITHIN": "1.1", "WINGMAN_TWO_STAGE": "on"}))
	if err != nil {
		t.Fatal(err)
	}
	if c.limits.ReviewWIP != 4 || c.tuning.RiseWithin != 1.1 || !c.twoStage {
		t.Fatalf("config = %+v, want review WIP 4, rise band 1.1 and two-stage on", c)
	}
	if _, err := loadConfig(configEnv(map[string]string{"WINGMAN_REVIEW_WIP": "many"})); err == nil {
		t.Fatal("an unusable WINGMAN_REVIEW_WIP was accepted")
	}
	if _, err := loadConfig(configEnv(map[string]string{"WINGMAN_REVIEW_WIP": strconv.Itoa(dispatcher.MaxReviewWIP + 1)})); err == nil {
		t.Fatal("a WINGMAN_REVIEW_WIP above the maximum was accepted")
	}
}

func TestLoadConfigRefusesAnUnconfiguredJob(t *testing.T) {
	full := map[string]string{
		"GOOGLE_CLOUD_PROJECT": "forge-wingman",
		"LINEAR_DELEGATE":      "agent-1",
	}
	for _, unset := range []string{"GOOGLE_CLOUD_PROJECT", "LINEAR_DELEGATE"} {
		t.Run(unset, func(t *testing.T) {
			kv := map[string]string{}
			for k, v := range full {
				kv[k] = v
			}
			delete(kv, unset)
			_, err := loadConfig(envOf(kv))
			if err == nil || !strings.Contains(err.Error(), unset) {
				t.Fatalf("err = %v, want it to name %s", err, unset)
			}
		})
	}
}

type fakeLister struct {
	repos []string
	err   error
}

func (f fakeLister) Repositories(context.Context) ([]string, error) { return f.repos, f.err }

func TestListedRepositoriesReturnsTheOwnersList(t *testing.T) {
	got, err := listedRepositories(context.Background(), fakeLister{repos: []string{"AlvinToh/Forge-Wingman", "octo/scratch"}})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, []string{"AlvinToh/Forge-Wingman", "octo/scratch"}) {
		t.Fatalf("repos = %v", got)
	}
}

func TestListedRepositoriesFailsTheWholeListOnOneBadEntry(t *testing.T) {
	for name, bad := range map[string]string{
		"no name":    "octo",
		"no slash":   "scratch",
		"no owner":   "/x",
		"extra path": "octo/a/b",
	} {
		t.Run(name, func(t *testing.T) {
			got, err := listedRepositories(context.Background(), fakeLister{repos: []string{"octo/scratch", bad}})
			if err == nil || !strings.Contains(err.Error(), `"`+bad+`"`) || got != nil {
				t.Fatalf("got %v, %v, want no repositories and an error naming %q", got, err, bad)
			}
		})
	}
}

func TestListedRepositoriesReturnsAReadFailure(t *testing.T) {
	if _, err := listedRepositories(context.Background(), fakeLister{err: errors.New("owner database unreachable")}); err == nil {
		t.Fatal("an unreadable list was returned without an error")
	}
}

func TestSlackPosterReadsTheWebhookSecretTrimmed(t *testing.T) {
	token := func(_ context.Context, name string) (string, error) {
		if name != noticeWebhookSecret {
			t.Fatalf("read secret %q", name)
		}
		return "https://hooks.slack.com/services/T/B/x\n", nil
	}
	poster, err := slackPoster(token, nil)(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := poster.(dispatcher.Slack).Webhook; got != "https://hooks.slack.com/services/T/B/x" {
		t.Fatalf("webhook = %q", got)
	}
}

func TestRunRefusesBeforeReadingTheTokens(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := run(context.Background(), logger, envOf(map[string]string{})); err == nil {
		t.Fatal("polled with nothing configured")
	}
}

// TestBudgetConfigCarriesTheProvidersWindows asserts the dispatcher meters the
// configured provider's own windows, not the cash ceiling alone.
func TestBudgetConfigCarriesTheProvidersWindows(t *testing.T) {
	provider := runner.Provider(runner.DefaultModel())
	want := providers.Windows(provider)
	got := budgetConfig(provider).ProviderWindows
	if len(want) == 0 || len(got) != len(want) {
		t.Fatalf("windows = %+v, want the configured %+v", got, want)
	}
	for i, w := range want {
		if got[i].Name != w.Name || got[i].Period != w.Period || got[i].Limit != w.Limit {
			t.Errorf("window %d = %+v, want %+v", i, got[i], w)
		}
	}
	if b := budgetConfig("nobody"); len(b.ProviderWindows) != 0 || b.Cash.Limit != providers.CashLimit() {
		t.Errorf("unconfigured provider = %+v, want no windows and the cash ceiling", b)
	}
}

// TestBudgetConfigMetersTheFirstPaidPlansWindows asserts a run on the default
// model is held to its plan's stated spend windows.
func TestBudgetConfigMetersTheFirstPaidPlansWindows(t *testing.T) {
	plan := providers.PaidPlans()[0]
	if plan != runner.Provider(runner.DefaultModel()) {
		t.Fatalf("the first paid plan is %s, not the default model's", plan)
	}
	want := []dispatcher.Window{
		{Name: "opencode-go-5h", Period: 5 * time.Hour, Limit: money.FromUSD(20)},
		{Name: "opencode-go-week", Period: 168 * time.Hour, Limit: money.FromUSD(50)},
		{Name: "opencode-go-month", Period: 720 * time.Hour, Limit: money.FromUSD(60)},
	}
	if got := budgetConfig(plan).ProviderWindows; !slices.Equal(got, want) {
		t.Fatalf("windows = %+v, want %+v", got, want)
	}
}

func TestCapWindowsMetersEachModelsCap(t *testing.T) {
	caps := map[string]providers.Window{"p/m": {Name: "p-m-month", Period: 720 * time.Hour, Limit: money.FromUSD(60)}}
	want := map[string]dispatcher.Window{"p/m": {Name: "p-m-month", Period: 720 * time.Hour, Limit: money.FromUSD(60)}}
	if got := capWindows(caps); !maps.Equal(got, want) {
		t.Errorf("capWindows = %+v, want %+v", got, want)
	}
	if got := capWindows(nil); got != nil {
		t.Errorf("capWindows(nil) = %+v, want nil", got)
	}
}

// TestLastResortPlansFollowTheConfiguredOrder asserts the dispatcher is handed
// each configured plan's free models in the configured order, the order a
// deferral notice offers them in.
func TestLastResortPlansFollowTheConfiguredOrder(t *testing.T) {
	order := providers.LastResortPlans()
	rungs := lastResortPlans()
	if len(order) == 0 || len(rungs) != len(order) {
		t.Fatalf("rungs = %v, want one per configured plan %v", rungs, order)
	}
	for i, plan := range order {
		if want := providers.LastResortModels(plan); !slices.Equal(rungs[i], want) {
			t.Errorf("rung %d = %v, want %s's %v", i, rungs[i], plan, want)
		}
	}
}

func TestPlanBudgetsIsEmptyForAnOrderOfOnePlanOrNone(t *testing.T) {
	for name, order := range map[string][]string{"none": nil, "one plan": {"opencode-go"}} {
		t.Run(name, func(t *testing.T) {
			others, err := planBudgets(order, runner.DefaultModel())
			if err != nil || len(others) != 0 {
				t.Fatalf("planBudgets = %v, %v, want none", others, err)
			}
		})
	}
}

func TestPlanBudgetsListsEveryPlanAfterTheDefaultsWithItsOwnBudget(t *testing.T) {
	others, err := planBudgets([]string{"opencode-go", "gemini"}, runner.DefaultModel())
	if err != nil {
		t.Fatal(err)
	}
	if len(others) != 1 || others[0].Plan != "gemini" || others[0].Budget.Cash.Name != dispatcher.CeilingCash || len(others[0].Budget.ProviderWindows) != 0 {
		t.Fatalf("planBudgets = %+v, want gemini with its own budget, not opencode-go's windows", others)
	}
}

func TestPlanBudgetsRefusesAnOrderNotStartingOnTheDefaultModelsPlan(t *testing.T) {
	_, err := planBudgets([]string{"gemini", "opencode-go"}, runner.DefaultModel())
	if err == nil || !strings.Contains(err.Error(), "the first paid plan is gemini, not opencode-go") {
		t.Fatalf("err = %v, want the first paid plan to be refused", err)
	}
}

func TestTheFirstPaidPlansModelsAreTheDefaultModels(t *testing.T) {
	m := providers.PlanModels(providers.PaidPlans()[0])
	if m.Build != runner.DefaultModel() || !slices.Equal(m.Plan, []string{runner.DefaultPlanModel()}) || m.Review != runner.DefaultReviewModels()[0] {
		t.Fatalf("plan models %+v differ from models.json's defaults", m)
	}
}

func TestLoadConfigReadsTheDecisionMode(t *testing.T) {
	for raw, want := range map[string]runner.DecisionMode{"": runner.DecisionGuided, "guided": runner.DecisionGuided, " autopilot ": runner.DecisionAutopilot} {
		c, err := loadConfig(configEnv(map[string]string{"WINGMAN_DECISIONS": raw}))
		if err != nil || c.decisionMode != want {
			t.Errorf("WINGMAN_DECISIONS=%q: mode = %q, err = %v, want %q", raw, c.decisionMode, err, want)
		}
	}
}

func TestLoadConfigRefusesAnUnknownDecisionMode(t *testing.T) {
	if _, err := loadConfig(configEnv(map[string]string{"WINGMAN_DECISIONS": "auto"})); !errors.Is(err, runner.ErrUnknownDecisionMode) {
		t.Fatalf("err = %v, want ErrUnknownDecisionMode", err)
	}
}

// stubRunsPerRepo is one of the owner's whole-number settings as a poll reads it.
type stubRunsPerRepo struct {
	value int
	err   error
}

func (s stubRunsPerRepo) Value(context.Context) (int, error) { return s.value, s.err }

func TestOwnerRunsPerRepoReadsTheSavedCap(t *testing.T) {
	if got := ownerRunsPerRepo(context.Background(), slog.New(slog.NewTextHandler(io.Discard, nil)), stubRunsPerRepo{value: 8}); got != 8 {
		t.Fatalf("cap = %d, want the saved 8", got)
	}
}

// TestOwnerRunsPerRepoFallsBackToTheDefaultWhenItCannotBeRead is the rule that
// an unreadable cap is the default, never no cap at all.
func TestOwnerRunsPerRepoFallsBackToTheDefaultWhenItCannotBeRead(t *testing.T) {
	var logs strings.Builder
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	got := ownerRunsPerRepo(context.Background(), logger, stubRunsPerRepo{err: errors.New("no document")})
	if got != 5 {
		t.Fatalf("cap = %d, want the default 5", got)
	}
	if !strings.Contains(logs.String(), "runsPerRepoNotRead") {
		t.Fatalf("no runsPerRepoNotRead line in:\n%s", logs.String())
	}
}

// TestOwnerRunsPerRepoHoldsAnOutOfRangeCapToTheSettingsRange is the read that
// succeeds with a value the setting cannot hold: clamped to 1..20 rather than
// passed on, so no reader can lift the cap past 20 or leave it at zero or below.
func TestOwnerRunsPerRepoHoldsAnOutOfRangeCapToTheSettingsRange(t *testing.T) {
	for name, tt := range map[string]struct{ read, want int }{
		"zero":            {0, 1},
		"below the range": {-3, 1},
		"above the range": {21, 20},
		"far above":       {1000, 20},
	} {
		t.Run(name, func(t *testing.T) {
			var logs strings.Builder
			logger := slog.New(slog.NewTextHandler(&logs, nil))
			if got := ownerRunsPerRepo(context.Background(), logger, stubRunsPerRepo{value: tt.read}); got != tt.want {
				t.Fatalf("cap = %d for a read of %d, want %d", got, tt.read, tt.want)
			}
			if !strings.Contains(logs.String(), "runsPerRepoOutOfRange") {
				t.Fatalf("no runsPerRepoOutOfRange line in:\n%s", logs.String())
			}
		})
	}
}

// TestOwnerRunsPerRepoLeavesAnInRangeCapAlone checks the ends of the range pass
// through unlogged.
func TestOwnerRunsPerRepoLeavesAnInRangeCapAlone(t *testing.T) {
	for _, n := range []int{1, 20} {
		var logs strings.Builder
		logger := slog.New(slog.NewTextHandler(&logs, nil))
		if got := ownerRunsPerRepo(context.Background(), logger, stubRunsPerRepo{value: n}); got != n || logs.Len() != 0 {
			t.Fatalf("cap = %d for a read of %d, log %q, want it unchanged and silent", got, n, logs.String())
		}
	}
}

// stubReviewWIPSaved is the owner's saved Review WIP as a poll reads it.
type stubReviewWIPSaved struct {
	value int
	saved bool
	err   error
}

func (s stubReviewWIPSaved) Saved(context.Context) (int, bool, error) { return s.value, s.saved, s.err }

// TestOwnerReviewWIPReadsTheSavedValue: the saved value is what the poll admits
// against, with no deploy.
func TestOwnerReviewWIPReadsTheSavedValue(t *testing.T) {
	got := ownerReviewWIP(context.Background(), slog.New(slog.NewTextHandler(io.Discard, nil)), stubReviewWIPSaved{value: 8, saved: true}, 5)
	if got != 8 {
		t.Fatalf("review WIP = %d, want the saved 8", got)
	}
}

// TestOwnerReviewWIPHoldsTheEnvironmentWhileNoneIsSaved: the environment's
// value stands until the owner saves one.
func TestOwnerReviewWIPHoldsTheEnvironmentWhileNoneIsSaved(t *testing.T) {
	got := ownerReviewWIP(context.Background(), slog.New(slog.NewTextHandler(io.Discard, nil)), stubReviewWIPSaved{}, 5)
	if got != 5 {
		t.Fatalf("review WIP = %d, want the environment's 5", got)
	}
}

// TestOwnerReviewWIPFallsBackToTheEnvironmentWhenItCannotBeRead is the rule
// that a value the poll cannot read never lifts the limit nor admits nothing.
func TestOwnerReviewWIPFallsBackToTheEnvironmentWhenItCannotBeRead(t *testing.T) {
	var logs strings.Builder
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	got := ownerReviewWIP(context.Background(), logger, stubReviewWIPSaved{err: errors.New("no document")}, 5)
	if got != 5 {
		t.Fatalf("review WIP = %d, want the environment's 5", got)
	}
	if !strings.Contains(logs.String(), "reviewWIPNotRead") {
		t.Fatalf("no reviewWIPNotRead line in:\n%s", logs.String())
	}
}

// TestOwnerReviewWIPFallsBackToTheEnvironmentForAValueOutOfRange reads a value
// the setting cannot hold as the environment's, logged, rather than adopting
// it.
func TestOwnerReviewWIPFallsBackToTheEnvironmentForAValueOutOfRange(t *testing.T) {
	for name, n := range map[string]int{"zero": 0, "below the range": -3, "above the range": dispatcher.MaxReviewWIP + 1, "far above": 1000} {
		t.Run(name, func(t *testing.T) {
			var logs strings.Builder
			logger := slog.New(slog.NewTextHandler(&logs, nil))
			if got := ownerReviewWIP(context.Background(), logger, stubReviewWIPSaved{value: n, saved: true}, 5); got != 5 {
				t.Fatalf("review WIP = %d for a saved %d, want the environment's 5", got, n)
			}
			if !strings.Contains(logs.String(), "reviewWIPOutOfRange") {
				t.Fatalf("no reviewWIPOutOfRange line in:\n%s", logs.String())
			}
		})
	}
}

// TestOwnerReviewWIPLeavesAnInRangeValueAlone checks the ends of the range pass
// through unlogged.
func TestOwnerReviewWIPLeavesAnInRangeValueAlone(t *testing.T) {
	for _, n := range []int{dispatcher.MinReviewWIP, dispatcher.MaxReviewWIP} {
		var logs strings.Builder
		logger := slog.New(slog.NewTextHandler(&logs, nil))
		if got := ownerReviewWIP(context.Background(), logger, stubReviewWIPSaved{value: n, saved: true}, 5); got != n || logs.Len() != 0 {
			t.Fatalf("review WIP = %d for a saved %d, log %q, want it unchanged and silent", got, n, logs.String())
		}
	}
}

// deadlineReviewWIPSaved records whether the read it served was bounded.
type deadlineReviewWIPSaved struct{ bounded bool }

func (s *deadlineReviewWIPSaved) Saved(ctx context.Context) (int, bool, error) {
	_, s.bounded = ctx.Deadline()
	return 8, true, nil
}

// TestOwnerReviewWIPBoundsTheRead: the owner-database read carries a deadline,
// so a hung store cannot hold the poll.
func TestOwnerReviewWIPBoundsTheRead(t *testing.T) {
	reader := &deadlineReviewWIPSaved{}
	got := ownerReviewWIP(context.Background(), slog.New(slog.NewTextHandler(io.Discard, nil)), reader, 5)
	if got != 8 || !reader.bounded {
		t.Fatalf("review WIP = %d bounded = %v, want the saved 8 read under a deadline", got, reader.bounded)
	}
}

// TestOwnerLimitsReadsTheSavedCapsIntoThePoll is the save-to-poll wiring: the
// saved runs-per-repo cap and Review WIP are the ones the poll admits against.
func TestOwnerLimitsReadsTheSavedCapsIntoThePoll(t *testing.T) {
	got := ownerLimits(context.Background(), slog.New(slog.NewTextHandler(io.Discard, nil)),
		dispatcher.Limits{ReviewWIP: 5}, stubRunsPerRepo{value: 8}, stubReviewWIPSaved{value: 9, saved: true})
	if got.RepoCap != 8 || got.ReviewWIP != 9 {
		t.Fatalf("limits = %+v, want the saved repo cap 8 and review WIP 9", got)
	}
}

// stubAdopter records the N it was asked to adopt.
type stubAdopter struct {
	adopted []int
	err     error
}

func (s *stubAdopter) AdoptRunsAtOnce(_ context.Context, n int) error {
	s.adopted = append(s.adopted, n)
	return s.err
}

// TestAdoptRunsAtOnceAdoptsTheOwnersNHeldToItsMax is AC2's read: the owner's
// saved N is the one the poll claims under, held to 1..15, or to a lower
// platform cap.
func TestAdoptRunsAtOnceAdoptsTheOwnersNHeldToItsMax(t *testing.T) {
	for name, tt := range map[string]struct{ read, platformCap, want int }{
		"the saved N":             {3, 20, 3},
		"the default":             {2, 20, 2},
		"fifteen":                 {15, 20, 15},
		"a saved 20":              {20, 20, 15},
		"zero":                    {0, 20, 1},
		"a platform cap under 15": {15, 12, 12},
	} {
		t.Run(name, func(t *testing.T) {
			adopter := &stubAdopter{}
			adoptRunsAtOnce(context.Background(), slog.New(slog.NewTextHandler(io.Discard, nil)), stubRunsPerRepo{value: tt.read}, adopter, tt.platformCap)
			if len(adopter.adopted) != 1 || adopter.adopted[0] != tt.want {
				t.Fatalf("adopted %v, want [%d]", adopter.adopted, tt.want)
			}
		})
	}
}

// TestAdoptRunsAtOnceKeepsTheLastNWhenTheOwnersCannotBeRead is the rule that an
// unreadable N adopts nothing, so a read failure never raises N.
func TestAdoptRunsAtOnceKeepsTheLastNWhenTheOwnersCannotBeRead(t *testing.T) {
	var logs strings.Builder
	adopter := &stubAdopter{}
	adoptRunsAtOnce(context.Background(), slog.New(slog.NewTextHandler(&logs, nil)), stubRunsPerRepo{err: errors.New("no document")}, adopter, 20)
	if len(adopter.adopted) != 0 {
		t.Fatalf("adopted %v, want nothing", adopter.adopted)
	}
	if !strings.Contains(logs.String(), "runsAtOnceNotRead") {
		t.Fatalf("no runsAtOnceNotRead line in:\n%s", logs.String())
	}
}

func TestAdoptRunsAtOnceLogsAnAdoptionItCouldNotMake(t *testing.T) {
	var logs strings.Builder
	adoptRunsAtOnce(context.Background(), slog.New(slog.NewTextHandler(&logs, nil)), stubRunsPerRepo{value: 3}, &stubAdopter{err: errors.New("aborted")}, 20)
	if !strings.Contains(logs.String(), "runsAtOnceNotAdopted") {
		t.Fatalf("no runsAtOnceNotAdopted line in:\n%s", logs.String())
	}
}

// stubPollInterval is the owner's interval as a tick reads it, in minutes.
type stubPollInterval = stubRunsPerRepo

// fakePollClock is the dispatch/poll document in memory, stamping with the time
// now holds, as Firestore stamps with its own.
type fakePollClock struct {
	now     time.Time
	times   dispatcher.PollTimes
	readErr error
	markErr error
	// marks is each stamp's scheduled flag, in order.
	marks []bool
}

func (f *fakePollClock) Times(context.Context) (dispatcher.PollTimes, error) {
	return f.times, f.readErr
}

func (f *fakePollClock) MarkPolled(_ context.Context, scheduled bool) error {
	f.marks = append(f.marks, scheduled)
	if f.markErr != nil {
		return f.markErr
	}
	f.times.LastPoll = f.now
	if scheduled {
		f.times.LastScheduled = f.now
	}
	return nil
}

var pollT0 = time.Date(2026, 11, 19, 10, 0, 0, 0, time.UTC)

// minutesIn is pollT0 plus m minutes.
func minutesIn(m float64) time.Time { return pollT0.Add(time.Duration(m * float64(time.Minute))) }

// execute starts one execution at at, whose setup succeeds, reporting whether
// it polled and what it logged.
func execute(t *testing.T, clock *fakePollClock, interval settingReader, at time.Time) (bool, string) {
	t.Helper()
	var logs strings.Builder
	clock.now = at
	polled := false
	err := gatedPoll(context.Background(), slog.New(slog.NewTextHandler(&logs, nil)), interval, clock, at,
		func(context.Context) (func(context.Context) error, error) {
			return func(context.Context) error { polled = true; return nil }, nil
		})
	if err != nil {
		t.Fatal(err)
	}
	return polled, logs.String()
}

// execution is one dispatcher execution on a simulated timeline: a scheduled
// tick starting at minute at, or a wake recorded at minute at whose execution
// starts 30 seconds later.
type execution struct {
	at   float64
	wake bool
	want bool
}

// simulate runs every execution in order against one poll clock, failing on
// the first that polls when it should not, or does not when it should.
func simulate(t *testing.T, minutes int, executions []execution) {
	t.Helper()
	clock := &fakePollClock{}
	for _, e := range executions {
		start := minutesIn(e.at)
		if e.wake {
			clock.times.WakeRequested = start
			start = start.Add(30 * time.Second)
		}
		if polled, logs := execute(t, clock, stubPollInterval{value: minutes}, start); polled != e.want {
			t.Fatalf("%+v polled = %v, want %v:\n%s", e, polled, e.want, logs)
		}
	}
}

// TestAFifteenMinuteSettingPollsEveryTickFifteenMinutesApart: a wake poll
// between ticks never delays the next tick, and a tick that starts up slowly
// followed by one that starts up fast still both poll.
func TestAFifteenMinuteSettingPollsEveryTickFifteenMinutesApart(t *testing.T) {
	simulate(t, 15, []execution{
		{at: 0, want: true},
		{at: 5, wake: true, want: true},
		{at: 16, want: true},
		{at: 18, wake: true, want: true},
		{at: 32, want: true},
		{at: 45, want: true},
		{at: 60, wake: true, want: true},
		{at: 60, want: true},
	})
}

// TestATenMinuteSettingPollsEveryTickTenMinutesApart keeps the behaviour of
// ticks as far apart as the interval, start-up jitter and a wake included.
func TestATenMinuteSettingPollsEveryTickTenMinutesApart(t *testing.T) {
	simulate(t, 10, []execution{
		{at: 0, want: true},
		{at: 10.5, want: true},
		{at: 14, wake: true, want: true},
		{at: 19, want: true},
		{at: 30, want: true},
		{at: 41.5, want: true},
		{at: 50, want: true},
	})
}

// TestAFifteenMinuteSettingPollsEveryOtherTickTenMinutesApart: a wake in
// between polls at once and does not move which ticks poll.
func TestAFifteenMinuteSettingPollsEveryOtherTickTenMinutesApart(t *testing.T) {
	simulate(t, 15, []execution{
		{at: 0, want: true},
		{at: 10.5, want: false},
		{at: 12, wake: true, want: true},
		{at: 20, want: true},
		{at: 31, want: false},
		{at: 40, want: true},
		{at: 50, want: false},
	})
}

// TestAnEarlyTickReadsAndStops is a scheduled tick before the interval has
// passed: it reads the interval and the poll times, then neither sets up nor
// stamps.
func TestAnEarlyTickReadsAndStops(t *testing.T) {
	clock := &fakePollClock{times: dispatcher.PollTimes{LastPoll: minutesIn(0), LastScheduled: minutesIn(0)}}
	setups := 0
	err := gatedPoll(context.Background(), slog.New(slog.NewTextHandler(io.Discard, nil)), stubPollInterval{value: 15}, clock, minutesIn(10),
		func(context.Context) (func(context.Context) error, error) {
			setups++
			return func(context.Context) error { return nil }, nil
		})
	if err != nil || setups != 0 || len(clock.marks) != 0 {
		t.Fatalf("err = %v, %d setups, %d stamps, want a stop that sets up and stamps nothing", err, setups, len(clock.marks))
	}
}

// TestAPollWhoseSetupFailsStampsNothing keeps a wake recorded before a failed
// setup pending, so the next execution still polls for it.
func TestAPollWhoseSetupFailsStampsNothing(t *testing.T) {
	clock := &fakePollClock{times: dispatcher.PollTimes{LastPoll: minutesIn(0), LastScheduled: minutesIn(0), WakeRequested: minutesIn(5)}}
	clock.now = minutesIn(5.5)
	err := gatedPoll(context.Background(), slog.New(slog.NewTextHandler(io.Discard, nil)), stubPollInterval{value: 15}, clock, minutesIn(5.5),
		func(context.Context) (func(context.Context) error, error) {
			return nil, errors.New("secret manager unavailable")
		})
	if err == nil || len(clock.marks) != 0 {
		t.Fatalf("err = %v, %d stamps, want the setup's error and no stamp", err, len(clock.marks))
	}
	if polled, _ := execute(t, clock, stubPollInterval{value: 15}, minutesIn(6)); !polled {
		t.Fatal("the next execution did not poll for the pending wake")
	}
}

// TestAPollIsStampedAfterSetupAndBeforeItReads covers the stamp's place and
// kind: a tick's poll is a scheduled one, a wake's is not.
func TestAPollIsStampedAfterSetupAndBeforeItReads(t *testing.T) {
	for name, tt := range map[string]struct {
		times     dispatcher.PollTimes
		scheduled bool
	}{
		"a tick": {dispatcher.PollTimes{LastPoll: minutesIn(0), LastScheduled: minutesIn(0)}, true},
		"a wake": {dispatcher.PollTimes{LastPoll: minutesIn(0), LastScheduled: minutesIn(0), WakeRequested: minutesIn(3)}, false},
	} {
		t.Run(name, func(t *testing.T) {
			clock := &fakePollClock{times: tt.times, now: minutesIn(15)}
			var atSetup, atPoll int
			err := gatedPoll(context.Background(), slog.New(slog.NewTextHandler(io.Discard, nil)), stubPollInterval{value: 15}, clock, minutesIn(15),
				func(context.Context) (func(context.Context) error, error) {
					atSetup = len(clock.marks)
					return func(context.Context) error { atPoll = len(clock.marks); return nil }, nil
				})
			if err != nil || atSetup != 0 || atPoll != 1 || clock.marks[0] != tt.scheduled {
				t.Fatalf("err = %v, stamps at setup %d, at poll %d, marks %v, want 0, 1 and scheduled %v",
					err, atSetup, atPoll, clock.marks, tt.scheduled)
			}
		})
	}
}

// TestAnUnreadableIntervalIsFifteenMinutes covers an interval that cannot be
// read, or reads as one the owner could not save.
func TestAnUnreadableIntervalIsFifteenMinutes(t *testing.T) {
	for name, interval := range map[string]settingReader{
		"unreadable":   stubPollInterval{err: errors.New("no document")},
		"not 10 or 15": stubPollInterval{value: 5},
	} {
		t.Run(name, func(t *testing.T) {
			ten := &fakePollClock{times: dispatcher.PollTimes{LastPoll: minutesIn(0), LastScheduled: minutesIn(0)}}
			if polled, logs := execute(t, ten, interval, minutesIn(10)); polled || !strings.Contains(logs, "pollIntervalNotRead") {
				t.Fatalf("polled = %v ten minutes on, want a stop logged as pollIntervalNotRead:\n%s", polled, logs)
			}
			fifteen := &fakePollClock{times: dispatcher.PollTimes{LastPoll: minutesIn(0), LastScheduled: minutesIn(0)}}
			if polled, _ := execute(t, fifteen, interval, minutesIn(15)); !polled {
				t.Fatal("no poll fifteen minutes on")
			}
		})
	}
}

// TestUnreadablePollTimesPollAsAWake keeps the behaviour from before the
// setting, without letting a poll it cannot classify delay the next tick.
func TestUnreadablePollTimesPollAsAWake(t *testing.T) {
	clock := &fakePollClock{times: dispatcher.PollTimes{LastPoll: minutesIn(0), LastScheduled: minutesIn(0)}, readErr: errors.New("unavailable")}
	polled, logs := execute(t, clock, stubPollInterval{value: 15}, minutesIn(1))
	if !polled || !strings.Contains(logs, "pollTimesNotRead") || len(clock.marks) != 1 || clock.marks[0] {
		t.Fatalf("polled = %v, marks %v, want a poll stamped as not scheduled:\n%s", polled, clock.marks, logs)
	}
}

// TestAPollWhoseStartCannotBeStampedStillPolls: the next tick may then poll
// early, which costs less than a skipped poll.
func TestAPollWhoseStartCannotBeStampedStillPolls(t *testing.T) {
	clock := &fakePollClock{markErr: errors.New("unavailable")}
	if polled, logs := execute(t, clock, stubPollInterval{value: 15}, minutesIn(0)); !polled || !strings.Contains(logs, "pollStartNotRecorded") {
		t.Fatalf("polled = %v, want a poll logged as pollStartNotRecorded:\n%s", polled, logs)
	}
}

func TestPollConfigOffersABuildModelBesideTheDefaultTheReviewerAndTheFreeTier(t *testing.T) {
	model := runner.DefaultModel()
	c := pollConfig(context.Background(), slog.New(slog.DiscardHandler), &stubFacts{}, config{}, nil, nil, model, nil)
	unusable := append([]string{model}, runner.DefaultReviewModels()...)
	for _, free := range c.LastResortPlans {
		unusable = append(unusable, free...)
	}
	if !slices.ContainsFunc(c.BuildCandidates, func(m string) bool { return !slices.Contains(unusable, m) }) {
		t.Fatalf("candidates = %v, want one that is neither the default %s, a review model nor a free one", c.BuildCandidates, model)
	}
}

// TestLoadConfigReadsTheGitHubAppId checks the App id comes from the
// environment and that its absence is allowed so the poll can fall back before
// the apply.
func TestLoadConfigReadsTheGitHubAppId(t *testing.T) {
	c, err := loadConfig(configEnv(map[string]string{"GITHUB_APP_ID": " 5097147 "}))
	if err != nil || c.githubAppID != "5097147" {
		t.Fatalf("githubAppID = %q, err = %v, want 5097147", c.githubAppID, err)
	}
	if c, err := loadConfig(configEnv(nil)); err != nil || c.githubAppID != "" {
		t.Fatalf("missing GITHUB_APP_ID: id = %q, err = %v, want allowed and empty", c.githubAppID, err)
	}
}

func TestRepositoryOwnerRefusesMixedOwners(t *testing.T) {
	for name, tt := range map[string]struct {
		repos   []string
		want    string
		wantErr string
	}{
		"one owner": {
			repos: []string{"octo/a", "octo/b"}, want: "octo",
		},
		"case-insensitive owner": {
			repos: []string{"Octo/a", "octo/b"}, want: "Octo",
		},
		"no repository": {
			wantErr: "no listed repository names the GitHub account owner",
		},
		"mixed owners": {
			repos: []string{"octo/a", "other/b"}, wantErr: "listed repositories octo/a and other/b have different owners",
		},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := repositoryOwner(tt.repos)
			if tt.wantErr != "" {
				if got != "" || err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("repositoryOwner(%v) = %q, %v, want an error containing %q", tt.repos, got, err, tt.wantErr)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Fatalf("repositoryOwner(%v) = %q, %v, want %q", tt.repos, got, err, tt.want)
			}
		})
	}
}

func TestGitHubTokenForPoll(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pemKey := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	ec, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ecDER, err := x509.MarshalPKCS8PrivateKey(ec)
	if err != nil {
		t.Fatal(err)
	}
	ecPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: ecDER}))

	t.Run("mints the App installation token and assigns it to the poll client", func(t *testing.T) {
		var gotRepoAuth string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/users/octo/installation":
				_, _ = io.WriteString(w, `{"id":42,"permissions":{"contents":"write","workflows":"write"}}`)
			case r.Method == http.MethodPost && r.URL.Path == "/app/installations/42/access_tokens":
				_, _ = io.WriteString(w, `{"token":"ghs_minted"}`)
			case r.Method == http.MethodGet && r.URL.Path == "/repos/octo/scratch":
				gotRepoAuth = r.Header.Get("Authorization")
				_, _ = io.WriteString(w, `{"private":false}`)
			default:
				t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()
		var asked []string
		token := func(_ context.Context, name string) (string, error) {
			asked = append(asked, name)
			switch name {
			case githubAppKeySecret:
				return string(pemKey), nil
			case githubTokenSecret:
				return "gh_personal", nil
			default:
				t.Fatalf("read unexpected secret %q", name)
				return "", nil
			}
		}
		var logs strings.Builder
		base := dispatcher.GitHub{Endpoint: srv.URL, Workflow: runWorkflow, Branch: runBranch, Client: srv.Client()}
		gh, err := githubClientForPoll(context.Background(), slog.New(slog.NewTextHandler(&logs, nil)), token,
			"5097147", []string{"octo/scratch"}, nil, base)
		if err != nil {
			t.Fatal(err)
		}
		if gh.Token != "ghs_minted" {
			t.Fatalf("gh.Token = %q, want the installation token", gh.Token)
		}
		private, err := gh.Private(context.Background(), "octo/scratch")
		if err != nil || private {
			t.Fatalf("Private = %v, %v, want false and no error", private, err)
		}
		if gotRepoAuth != "Bearer ghs_minted" {
			t.Fatalf("repo read Authorization = %q, want the installation token", gotRepoAuth)
		}
		if !slices.Equal(asked, []string{githubAppKeySecret}) {
			t.Fatalf("read secrets %v, want only %q", asked, githubAppKeySecret)
		}
		if strings.Contains(logs.String(), "githubAppTokenFallback") {
			t.Fatalf("logged a fallback on the App path:\n%s", logs.String())
		}
	})

	t.Run("falls back to the personal token", func(t *testing.T) {
		for name, tt := range map[string]struct {
			appID          string
			repos          []string
			reposErr       error
			keyText        string
			keyErr         error
			exchangeStatus int
			wantReason     string
		}{
			"the allowlist cannot be read": {
				appID:      "5097147",
				reposErr:   errors.New("firestore unreachable"),
				wantReason: "firestore unreachable",
			},
			"no listed repository": {
				appID:      "5097147",
				wantReason: "no listed repository names the GitHub account owner",
			},
			"no app id": {
				repos:      []string{"octo/scratch"},
				wantReason: "GITHUB_APP_ID is not set",
			},
			"different owners": {
				appID:      "5097147",
				repos:      []string{"octo/a", "other/b"},
				wantReason: "have different owners",
			},
			"the app key cannot be read": {
				appID:      "5097147",
				repos:      []string{"octo/scratch"},
				keyErr:     errors.New("secret github-app-private-key denied"),
				wantReason: "github-app-private-key",
			},
			"the app key is not PEM": {
				appID:      "5097147",
				repos:      []string{"octo/scratch"},
				keyText:    "not a private key",
				wantReason: "not a PEM block",
			},
			"the app key is not RSA": {
				appID:      "5097147",
				repos:      []string{"octo/scratch"},
				keyText:    ecPEM,
				wantReason: "not an RSA private key",
			},
			"the exchange fails": {
				appID:          "5097147",
				repos:          []string{"octo/scratch"},
				exchangeStatus: http.StatusUnauthorized,
				wantReason:     "401",
			},
			"the app is not installed on the owner": {
				appID:          "5097147",
				repos:          []string{"octo/scratch"},
				exchangeStatus: http.StatusNotFound,
				wantReason:     "404",
			},
		} {
			t.Run(name, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if tt.exchangeStatus == 0 {
						t.Errorf("unexpected exchange request %s %s", r.Method, r.URL.Path)
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
					w.WriteHeader(tt.exchangeStatus)
					_, _ = io.WriteString(w, `{"message":"refused"}`)
				}))
				defer srv.Close()
				var asked []string
				token := func(_ context.Context, name string) (string, error) {
					asked = append(asked, name)
					switch name {
					case githubAppKeySecret:
						if tt.keyErr != nil {
							return "", tt.keyErr
						}
						if tt.keyText != "" {
							return tt.keyText, nil
						}
						return string(pemKey), nil
					case githubTokenSecret:
						return "gh_personal", nil
					default:
						t.Fatalf("read unexpected secret %q", name)
						return "", nil
					}
				}
				var logs strings.Builder
				gh := dispatcher.GitHub{Endpoint: srv.URL, Client: srv.Client()}
				got, err := githubTokenForPoll(context.Background(), slog.New(slog.NewTextHandler(&logs, nil)), token,
					tt.appID, tt.repos, tt.reposErr, gh)
				if err != nil || got != "gh_personal" {
					t.Fatalf("token = %q, err = %v, want the fallback personal token", got, err)
				}
				if !slices.Contains(asked, githubTokenSecret) {
					t.Fatalf("secrets read %v, want %q", asked, githubTokenSecret)
				}
				if !strings.Contains(logs.String(), "githubAppTokenFallback") || !strings.Contains(logs.String(), tt.wantReason) {
					t.Fatalf("logs = %q, want githubAppTokenFallback naming %q", logs.String(), tt.wantReason)
				}
			})
		}
	})

	t.Run("returns the github-token read failure", func(t *testing.T) {
		token := func(_ context.Context, name string) (string, error) {
			if name != githubTokenSecret {
				t.Fatalf("read unexpected secret %q", name)
			}
			return "", errors.New("github-token unavailable")
		}
		var logs strings.Builder
		gh, err := githubClientForPoll(context.Background(), slog.New(slog.NewTextHandler(&logs, nil)), token,
			"", []string{"octo/scratch"}, nil, dispatcher.GitHub{})
		if gh.Token != "" || err == nil || !strings.Contains(err.Error(), "github-token unavailable") {
			t.Fatalf("githubClientForPoll = %+v, %v, want the github-token read failure", gh, err)
		}
		if !strings.Contains(logs.String(), "githubAppTokenFallback") {
			t.Fatalf("no githubAppTokenFallback log in:\n%s", logs.String())
		}
	})

	t.Run("fails when the github-token secret is empty", func(t *testing.T) {
		token := func(_ context.Context, name string) (string, error) {
			if name != githubTokenSecret {
				t.Fatalf("read unexpected secret %q", name)
			}
			return "", nil
		}
		var logs strings.Builder
		gh, err := githubClientForPoll(context.Background(), slog.New(slog.NewTextHandler(&logs, nil)), token,
			"", []string{"octo/scratch"}, nil, dispatcher.GitHub{})
		if gh.Token != "" || err == nil || !strings.Contains(err.Error(), "github-token secret is empty") {
			t.Fatalf("githubClientForPoll = %+v, %v, want an empty github-token failure", gh, err)
		}
		if !strings.Contains(logs.String(), "githubAppTokenFallback") {
			t.Fatalf("no githubAppTokenFallback log in:\n%s", logs.String())
		}
	})
}

// TestProjectPhaseDepsWiresEveryDependency: an optional one left unset turns its
// step off without an error, so only this sees it go missing.
func TestProjectPhaseDepsWiresEveryDependency(t *testing.T) {
	deps := reflect.ValueOf(projectPhaseDeps(nil, store.NewQueue(nil), dispatcher.Linear{}))
	for i := range deps.NumField() {
		if deps.Field(i).IsNil() {
			t.Errorf("%s is not wired", deps.Type().Field(i).Name)
		}
	}
}
