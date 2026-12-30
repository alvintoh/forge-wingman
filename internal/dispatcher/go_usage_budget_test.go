package dispatcher

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alvintoh/forge-wingman/internal/money"
)

const (
	goFlash  = GoUsagePlan + "/deepseek-v4.1-flash" // $100 a month
	goCostly = GoUsagePlan + "/glm-5.3"             // $15 a month
)

// ledgerQueue admits as the store does: each claim is judged by Admit against the
// settled history and what the claims before it reserved.
type ledgerQueue struct {
	*fakeQueue
	history  SettledHistory
	reserved Totals
	bound    []string
}

func (q *ledgerQueue) TryClaim(_ context.Context, runID string, at time.Time, cfg BudgetConfig, facts Facts, res Reservation) (bool, string, error) {
	ok, binding := Admit(AdmitInput{Facts: facts, N: 10, Budget: cfg, Reserved: q.reserved, Settled: q.history.Sums(cfg, facts.Model, at), Reservation: res})
	if !ok {
		q.bound = append(q.bound, binding)
		return false, binding, nil
	}
	q.reserved.ProviderCost += res.ProviderCost
	q.reserved.Spends = append(q.reserved.Spends, res.Spends...)
	q.claimed = append(q.claimed, runID)
	return true, "", nil
}

func (q *ledgerQueue) Spend(_ context.Context, cfg BudgetConfig, model string, at time.Time, _ HistoryLoader) (Totals, Settled, error) {
	return q.reserved, q.history.Sums(cfg, model, at), nil
}

// goBudget is the configured plan's budget with two models' published limits.
func goBudget(t *testing.T) BudgetConfig {
	t.Helper()
	cfg, ok := BudgetConfig{
		ProviderWindows: ProviderWindows(GoUsagePlan),
		Cash:            Window{Name: CeilingCash, Calendar: true, Limit: 30 * money.Dollar},
	}.WithModelLimits(map[string]money.Micros{goFlash: 100 * money.Dollar, goCostly: 15 * money.Dollar})
	if !ok {
		t.Fatal("the limits were not applied")
	}
	return cfg
}

// liveUsage is a reading of the three windows at these percents.
func liveUsage(fiveHour, week, month float64) GoUsage {
	return GoUsage{Windows: []GoUsageWindow{
		{Name: "5h", Status: goUsageOKStatus, Percent: fiveHour, ResetsAt: pollAt.Add(time.Hour)},
		{Name: "week", Status: goUsageOKStatus, Percent: week, ResetsAt: pollAt.Add(48 * time.Hour)},
		{Name: "month", Status: goUsageOKStatus, Percent: month, ResetsAt: pollAt.Add(120 * time.Hour)},
	}}
}

// livePoll polls planned builds of $2 each on the $100 model, so each is 2% of the
// month, 4% of the week and 10% of the 5h window.
func livePoll(t *testing.T, q *ledgerQueue, reader GoUsageReader, runs ...string) (res Result, d Deps, logged string) {
	t.Helper()
	q.fakeQueue = &fakeQueue{}
	sessions := map[string]string{}
	var issues []Issue
	for i, id := range runs {
		q.candidates = append(q.candidates, Candidate{RunID: id, Repo: "octo/scratch", Size: "S", Stage: StageBuild, Plan: GoUsagePlan,
			Model: goFlash, ReviewModel: goFlash, Priority: i + 1})
		sessions[id] = "session-" + id
		issues = append(issues, Issue{ID: id, URL: "https://linear.app/octo/issue/" + id})
	}
	d = pollDeps(fakeSource{issues: issues}, q.fakeQueue, &fakeWorkflow{})
	d.Queue = q
	d.GoUsage = reader
	d.Estimator = fakeEstimator{bySize: map[string]Estimate{"S": {ProviderCost: 2 * money.Dollar}}}
	d.Teller, d.Decisions = &fakeTeller{}, &fakeDecisions{sessions: sessions}
	d.Notices, d.Holds = &fakeNotices{}, &fakeHolds{}
	var out bytes.Buffer
	d.Logger = slog.New(slog.NewTextHandler(&out, nil))
	cfg := Config{Repos: buildConfig.Repos, Model: goFlash, Budget: goBudget(t), TwoStage: true, LastResortPlans: [][]string{{"p/free"}}}
	res, err := Poll(context.Background(), d, cfg)
	if err != nil {
		t.Fatal(err)
	}
	return res, d, out.String()
}

// The plan's month began after the busy days its look-back still counts: $120 on
// the $100 model is past the whole month there, and none of it is in the reading.
func TestPollJudgesThePlansMonthByTheLiveReadingAndFallsBackToTheLookBack(t *testing.T) {
	busy := SettledHistory{{SettledAt: pollAt.Add(-25 * 24 * time.Hour), Plan: GoUsagePlan, Cost: 120 * money.Dollar, Spends: spent(goFlash, 120*money.Dollar)}}
	passed := liveUsage(33, 48, 54)
	passed.Windows[2].ResetsAt = pollAt
	for name, tt := range map[string]struct {
		reader GoUsageReader
		held   []string
		logged string
	}{
		"a live reading": {reader: &fakeGoUsage{usage: liveUsage(33, 48, 54)},
			logged: `msg=goUsageRead judged_by=live windows="5h=33,week=48,month=54" reset_passed=""`},
		"a failed read": {reader: &fakeGoUsage{err: errors.New("no complete month window")}, held: []string{"opencode-go-month"},
			logged: `msg=goUsageNotRead judged_by=estimate err="no complete month window"`},
		"no reader": {held: []string{"opencode-go-month"}, logged: "msg=goUsageNotRead judged_by=estimate"},
		"a month whose reset has passed": {reader: &fakeGoUsage{usage: passed}, held: []string{"opencode-go-month"},
			logged: `windows="5h=33,week=48" reset_passed=month`},
	} {
		t.Run(name, func(t *testing.T) {
			q := &ledgerQueue{history: busy}
			res, _, logged := livePoll(t, q, tt.reader, "FRG-1")
			if !slices.Equal(q.bound, tt.held) || (len(res.Dispatched) == 1) != (tt.held == nil) {
				t.Fatalf("dispatched %v, held on %v, want held on %v", res.Dispatched, q.bound, tt.held)
			}
			if strings.Count(logged, tt.logged) != 1 {
				t.Fatalf("want %q logged once:\n%s", tt.logged, logged)
			}
		})
	}
}

// Each admission reserves before the next is judged, so a poll cannot start more
// than fits, and the held run names the window and its own reset everywhere.
func TestSeveralAdmissionsInOnePollCannotPassALiveWindow(t *testing.T) {
	for name, tt := range map[string]struct {
		usage    GoUsage
		reserved money.Micros
		started  int
		window   string
		reset    time.Time
	}{
		"the month":                  {usage: liveUsage(0, 0, 96), started: 2, window: "month", reset: pollAt.Add(120 * time.Hour)},
		"the week":                   {usage: liveUsage(0, 92, 0), started: 2, window: "week", reset: pollAt.Add(48 * time.Hour)},
		"the 5h window":              {usage: liveUsage(80, 0, 0), started: 2, window: "5h", reset: pollAt.Add(time.Hour)},
		"a run already in flight":    {usage: liveUsage(0, 0, 96), reserved: 2 * money.Dollar, started: 1, window: "month", reset: pollAt.Add(120 * time.Hour)},
		"the one that resets last":   {usage: liveUsage(80, 92, 96), started: 2, window: "month", reset: pollAt.Add(120 * time.Hour)},
		"a part of a point is spent": {usage: liveUsage(0, 0, 96.1), started: 1, window: "month", reset: pollAt.Add(120 * time.Hour)},
	} {
		t.Run(name, func(t *testing.T) {
			q := &ledgerQueue{reserved: Totals{ProviderCost: tt.reserved, Spends: spent(goFlash, tt.reserved)}}
			res, d, logged := livePoll(t, q, &fakeGoUsage{usage: tt.usage}, "FRG-1", "FRG-2", "FRG-3")
			if len(res.Dispatched) != tt.started {
				t.Fatalf("dispatched %v, want %d", res.Dispatched, tt.started)
			}
			resets := tt.reset.UTC().Format(time.RFC3339)
			if want := "go-usage " + tt.window + " resets " + resets; q.bound[0] != want {
				t.Fatalf("waiting on %q, want %q", q.bound[0], want)
			}
			if got := res.Deferrals[0].Ceiling; got != "opencode-go-"+tt.window {
				t.Fatalf("deferred on %q, want the %s window", got, tt.window)
			}
			if line := "ceiling=go-usage window=" + tt.window + " resets=" + resets; !strings.Contains(logged, line) {
				t.Fatalf("want %q logged:\n%s", line, logged)
			}
			words := "Build held: waiting for the plan's " + tt.window + " usage window to reset at " + tt.reset.UTC().Format("2006-01-02 15:04") + " UTC."
			if told := d.Teller.(*fakeTeller).calls; len(told) == 0 || told[0].body != words {
				t.Fatalf("told %+v, want %q", told, words)
			}
			if got := heldReasons(d.Holds.(*fakeHolds).recorded); !slices.Equal(got, slices.Repeat([]string{HoldBudget}, 3-tt.started)) {
				t.Fatalf("recorded holds under %v, want each under %q", got, HoldBudget)
			}
			var want []Notice
			if tt.window != "5h" {
				want = []Notice{{ID: "deferral-opencode-go-" + tt.window, Class: "deferral:opencode-go-" + tt.window, Until: tt.reset,
					Link: "https://linear.app/octo/issue/" + res.Deferrals[0].RunID,
					Detail: "plan opencode-go: wait for its opencode-go-" + tt.window + " window to reset, or name free build and review models on a ticket: p/free" +
						optInNote + "; it resets at " + tt.reset.UTC().Format("2006-01-02 15:04") + " UTC"}}
			}
			if raised := d.Notices.(*fakeNotices).raised; !slices.Equal(raised, want) {
				t.Fatalf("raised %+v, want %+v", raised, want)
			}
		})
	}
}

// A 5h hold clears within hours, and a week about to reset clears by the next poll.
func TestAShortLiveHoldRaisesNoNotice(t *testing.T) {
	soon := liveUsage(0, 99, 0)
	soon.Windows[1].ResetsAt = pollAt.Add(PollInterval)
	for name, usage := range map[string]GoUsage{"the 5h window": liveUsage(99, 0, 0), "a week resetting by the next poll": soon} {
		_, d, _ := livePoll(t, &ledgerQueue{}, &fakeGoUsage{usage: usage}, "FRG-1")
		if raised := d.Notices.(*fakeNotices).raised; len(raised) != 0 {
			t.Errorf("%s raised %+v, want none", name, raised)
		}
	}
}

// The look-back's notice is the live one's, standing for a whole period since the
// reset is unknown, so a reading that comes and goes raises one between them.
func TestTheLookBackSharesTheLiveHoldsNotice(t *testing.T) {
	q := &ledgerQueue{history: SettledHistory{{SettledAt: pollAt.Add(-25 * 24 * time.Hour), Plan: GoUsagePlan, Cost: 120 * money.Dollar, Spends: spent(goFlash, 120*money.Dollar)}}}
	_, d, _ := livePoll(t, q, nil, "FRG-1")
	raised := d.Notices.(*fakeNotices).raised
	if len(raised) != 1 || raised[0].ID != "deferral-opencode-go-month" || !raised[0].Until.Equal(pollAt.Add(720*time.Hour)) {
		t.Fatalf("raised %+v, want the month's one notice for a whole period", raised)
	}
}

// The reading is a share of one allowance every model draws on at its own limit,
// so 90% leaves $1.50 of a $15 model and $10 of a $100 one, and no less.
func TestALiveWindowCountsEachModelsLimitOnce(t *testing.T) {
	cfg := goBudget(t).WithGoUsage(liveUsage(0, 0, 90), pollAt)
	settled := SettledHistory{{SettledAt: pollAt.Add(-time.Hour), Plan: GoUsagePlan, Cost: 14 * money.Dollar, Spends: spent(goCostly, 14*money.Dollar)}}
	for _, tt := range []struct {
		model string
		cost  money.Micros
		want  bool
	}{
		{goCostly, 1_500_000, true}, {goCostly, 1_500_001, false},
		{goFlash, 10_000_000, true}, {goFlash, 10_000_001, false},
	} {
		if ok, binding := admitOn(cfg, settled, Totals{}, tt.model, tt.cost, pollAt); ok != tt.want {
			t.Errorf("%s at %d: ok = %v on %q, want %v", tt.model, tt.cost, ok, binding, tt.want)
		}
	}
}

// A cap the plan meters apart from its windows is not in the reading.
func TestALiveWindowLeavesAModelsOwnCap(t *testing.T) {
	cfg := goBudget(t).WithGoUsage(liveUsage(0, 0, 10), pollAt)
	cfg.ModelCaps = map[string]Window{goCostly: {Name: "costly-month", Period: 720 * time.Hour, Limit: money.Dollar}}
	if ok, binding := admitOn(cfg, nil, Totals{}, goCostly, 1_000_001, pollAt); ok || binding != "costly-month" {
		t.Fatalf("ok = %v, binding = %q, want the model's own cap", ok, binding)
	}
	if ok, binding := admitOn(cfg, nil, Totals{}, goFlash, 1_000_001, pollAt); !ok {
		t.Fatalf("held on %q, want another model admitted", binding)
	}
}

// A renamed window in the provider configuration would silently go back to the
// look-back, so every configured one must be one the route reports.
func TestEveryConfiguredWindowOfThePlanHasALiveReading(t *testing.T) {
	usage, err := parseGoUsage([]byte(goUsageBody))
	if err != nil {
		t.Fatal(err)
	}
	cfg := goBudget(t).WithGoUsage(usage, time.Date(2026, 11, 9, 11, 0, 0, 0, time.UTC))
	for _, w := range cfg.ProviderWindows {
		if _, ok := cfg.Live[w.Name]; !ok {
			t.Errorf("window %q has no live reading in %v", w.Name, cfg.Live)
		}
	}
}

// A ticket told it waits for one window is told again once another holds it, and
// not again for the same one.
func TestARunIsToldAgainOnlyWhenAnotherWindowHoldsIt(t *testing.T) {
	for told, want := range map[string]int{"opencode-go-5h": 1, "opencode-go-month": 0} {
		q := &fakeQueue{candidates: []Candidate{{RunID: "FRG-1", Repo: "octo/scratch", Size: "S", Stage: StageBuild, Plan: GoUsagePlan, Priority: 1, DeferralTold: told}}}
		d, teller := deferralPollDeps(q, map[string]string{"FRG-1": "session-1"})
		d.GoUsage = &fakeGoUsage{usage: liveUsage(0, 0, 98)}
		cfg := goPollConfig
		cfg.TwoStage = true
		if _, err := Poll(context.Background(), d, cfg); err != nil {
			t.Fatal(err)
		}
		if len(teller.calls) != want {
			t.Errorf("told of %q before: told %+v, want %d", told, teller.calls, want)
		}
	}
}

// The reader accepts any percent, so one too large to convert must not wrap to
// an empty window.
func TestAnOverageFillsALiveWindowWhateverItsSize(t *testing.T) {
	for _, percent := range []float64{100, 140, 1e300} {
		cfg := goBudget(t).WithGoUsage(liveUsage(0, 0, percent), pollAt)
		if ok, _ := admitOn(cfg, nil, Totals{}, goFlash, 1, pollAt); ok {
			t.Errorf("admitted at %v percent, want held", percent)
		}
	}
}
