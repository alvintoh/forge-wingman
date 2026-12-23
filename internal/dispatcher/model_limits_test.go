package dispatcher

import (
	"context"
	"math"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/alvintoh/forge-wingman/internal/money"
	"github.com/alvintoh/forge-wingman/internal/runner"
)

const (
	costly   = "p/costly"   // $15 a month
	generous = "p/generous" // $100 a month
	unlisted = "p/unlisted"
)

// planWindows are a $60 plan's own windows, before any per-model limit.
var planWindows = BudgetConfig{
	ProviderWindows: []Window{
		{Name: "5h", Period: 5 * time.Hour, Limit: 20 * money.Dollar},
		{Name: "week", Period: 168 * time.Hour, Limit: 50 * money.Dollar},
		{Name: "month", Period: 720 * time.Hour, Limit: 60 * money.Dollar},
	},
	Cash:   Window{Name: CeilingCash, Calendar: true, Limit: 30 * money.Dollar},
	Runner: RunnerMinutes{FreeMinutes: 2000},
}

func limitedBudget(t *testing.T) BudgetConfig {
	t.Helper()
	cfg, ok := planWindows.WithModelLimits(map[string]money.Micros{costly: 15 * money.Dollar, generous: 100 * money.Dollar})
	if !ok {
		t.Fatal("the limits were not applied")
	}
	return cfg
}

func spent(model string, cost money.Micros) []ModelSpend {
	return []ModelSpend{{Models: []string{model}, Cost: cost}}
}

// settledAgo is a run on plan p that settled for cost on model that long ago.
func settledAgo(at time.Time, ago time.Duration, model string, cost money.Micros) Settlement {
	return Settlement{SettledAt: at.Add(-ago), Plan: "p", Cost: cost, Spends: spent(model, cost)}
}

// admitOn decides one claim of cost on model against history and reserved.
func admitOn(cfg BudgetConfig, h SettledHistory, reserved Totals, model string, cost money.Micros, at time.Time) (bool, string) {
	return Admit(AdmitInput{
		Facts: Facts{Limits: DefaultLimits, Model: model, OpenPRsKnown: true}, N: 5,
		Budget: cfg, Reserved: reserved, Settled: h.Sums(cfg, model, at),
		Reservation: Reservation{ProviderCost: cost, Spends: spent(model, cost)},
	})
}

func TestARunIsHeldOnceTheSharesOfEveryModelPassTheWindow(t *testing.T) {
	at := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	tenDays, twoDays, hour := 240*time.Hour, 48*time.Hour, time.Hour
	for name, tt := range map[string]struct {
		history  SettledHistory
		reserved Totals
		model    string
		cost     money.Micros
		want     string
	}{
		// $9 of $15 is 60% and $30 of $100 is 30%: $1.50 of $15 is the last 10%.
		"the month's last tenth fits": {
			history: SettledHistory{settledAgo(at, tenDays, costly, 9*money.Dollar), settledAgo(at, tenDays, generous, 30*money.Dollar)},
			model:   costly, cost: 1_500_000,
		},
		"a millionth more passes the month": {
			history: SettledHistory{settledAgo(at, tenDays, costly, 9*money.Dollar), settledAgo(at, tenDays, generous, 30*money.Dollar)},
			model:   costly, cost: 1_500_001, want: "month",
		},
		"half the month in a week fits": {
			history: SettledHistory{settledAgo(at, twoDays, costly, 6*money.Dollar)}, model: generous, cost: 10 * money.Dollar,
		},
		"more than half in a week": {
			history: SettledHistory{settledAgo(at, twoDays, costly, 6*money.Dollar)}, model: generous, cost: 10_000_001, want: "week",
		},
		"a fifth of the month in five hours fits": {
			history: SettledHistory{settledAgo(at, hour, generous, 10*money.Dollar)}, model: costly, cost: 1_500_000,
		},
		"more than a fifth in five hours": {
			history: SettledHistory{settledAgo(at, hour, generous, 10*money.Dollar)}, model: costly, cost: 1_500_001, want: "5h",
		},
		"a reservation counts as its model's share": {
			reserved: Totals{ProviderCost: 3 * money.Dollar, Spends: spent(costly, 3*money.Dollar)}, model: generous, cost: 1, want: "5h",
		},
		"a reservation on a generous model leaves the rest of the window": {
			reserved: Totals{ProviderCost: 10 * money.Dollar, Spends: spent(generous, 10*money.Dollar)}, model: generous, cost: 10 * money.Dollar,
		},
		"a model with no limit counts against the plan's $60": {model: unlisted, cost: 12 * money.Dollar},
		"and is held past a fifth of it":                      {model: unlisted, cost: 12_000_001, want: "5h"},
		// Unrecorded, the $15 limit is the only one that cannot undercount.
		"a reservation with no recorded model counts at the tightest limit": {
			reserved: Totals{ProviderCost: 3 * money.Dollar}, model: generous, cost: 1, want: "5h",
		},
		// $2 on the $100 model is 1.20 and the $1 left over 4: 6.80 of 12 remains.
		"what a claim's split leaves out counts at the tightest limit": {
			reserved: Totals{ProviderCost: 3 * money.Dollar, Spends: spent(generous, 2*money.Dollar)}, model: generous, cost: 11_333_334, want: "5h",
		},
		"an earlier attempt's cost no step records counts at the tightest limit": {
			history: SettledHistory{{SettledAt: at.Add(-hour), Plan: "p", Cost: 4 * money.Dollar, Spends: spent(generous, 2*money.Dollar)}},
			model:   generous, cost: 4_666_667, want: "5h",
		},
		"a plan stage counts as its own model's share": {
			history: SettledHistory{{PlanSettledAt: at.Add(-hour), Plan: "p", PlanCost: 3 * money.Dollar, PlanModel: generous}},
			model:   generous, cost: 17 * money.Dollar,
		},
		"a replan leaves the first plan at its own model's share": {
			history: SettledHistory{{PlanSettledAt: at.Add(-hour), Plan: "p", PlanCost: 2 * money.Dollar, PlanModel: generous,
				PlanSpends: slices.Concat(spent(costly, money.Dollar), spent(generous, money.Dollar))}},
			model: costly, cost: 1_850_001, want: "5h",
		},
		"what no plan's record accounts for counts at the tightest limit": {
			history: SettledHistory{{PlanSettledAt: at.Add(-hour), Plan: "p", PlanCost: 2 * money.Dollar, PlanModel: generous, PlanSpends: spent(generous, money.Dollar)}},
			model:   costly, cost: 1_850_001, want: "5h",
		},
		"a spend that may fall back to a tighter model counts at it": {
			reserved: Totals{ProviderCost: 3 * money.Dollar, Spends: []ModelSpend{{[]string{generous, costly}, 3 * money.Dollar}}}, model: generous, cost: 1, want: "5h",
		},
		"and so does one that falls back from it": {
			reserved: Totals{ProviderCost: 3 * money.Dollar, Spends: []ModelSpend{{[]string{costly, generous}, 3 * money.Dollar}}}, model: generous, cost: 1, want: "5h",
		},
		"a plan stage with no recorded model counts at the tightest limit": {
			history: SettledHistory{{PlanSettledAt: at.Add(-hour), Plan: "p", PlanCost: 3 * money.Dollar}},
			model:   generous, cost: 1, want: "5h",
		},
		"an overflowing cost holds rather than wraps": {
			history: SettledHistory{settledAgo(at, hour, costly, math.MaxInt64), settledAgo(at, hour, costly, math.MaxInt64)},
			model:   generous, cost: 1, want: "5h",
		},
	} {
		t.Run(name, func(t *testing.T) {
			ok, binding := admitOn(limitedBudget(t), tt.history, tt.reserved, tt.model, tt.cost, at)
			if ok != (tt.want == "") || binding != tt.want {
				t.Fatalf("ok = %v, binding = %q, want binding %q", ok, binding, tt.want)
			}
		})
	}
}

// Three thirds of a micro-dollar each count as a whole one, never as none.
func TestAShareIsRoundedUp(t *testing.T) {
	at := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	cfg, _ := planWindows.WithModelLimits(map[string]money.Micros{generous: 180 * money.Dollar})
	h := SettledHistory{settledAgo(at, time.Hour, generous, 1), settledAgo(at, time.Hour, generous, 4)}
	if got := h.Sums(cfg, generous, at).Windows[0]; got != 3 {
		t.Fatalf("charged %d micros, want 1/3 and 4/3 rounded up to 3", got)
	}
}

func TestABudgetWithoutUsableLimitsIsUnchanged(t *testing.T) {
	oddWindow := planWindows
	oddWindow.ProviderWindows = append(slices.Clone(planWindows.ProviderWindows), Window{Name: "day", Period: 24 * time.Hour, Limit: 9 * money.Dollar})
	noMonth := planWindows
	noMonth.ProviderWindows = planWindows.ProviderWindows[:2]
	limits := map[string]money.Micros{costly: 15 * money.Dollar}
	for name, tt := range map[string]struct {
		cfg    BudgetConfig
		limits map[string]money.Micros
	}{
		"no limits":                    {cfg: planWindows},
		"a window of no known share":   {cfg: oddWindow, limits: limits},
		"no month to take a share of":  {cfg: noMonth, limits: limits},
		"no windows, billed per token": {cfg: BudgetConfig{Cash: planWindows.Cash}, limits: limits},
	} {
		t.Run(name, func(t *testing.T) {
			if got, ok := tt.cfg.WithModelLimits(tt.limits); ok || !reflect.DeepEqual(got, tt.cfg) {
				t.Fatalf("ok = %v, budget = %+v, want %+v", ok, got, tt.cfg)
			}
		})
	}
}

// Per-model limits meter the plan's windows alone: a model cap, and cash for a
// run on the free tier, still hold plain dollars.
func TestModelLimitsLeaveTheModelCapAndCashInDollars(t *testing.T) {
	at := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	cfg := limitedBudget(t)
	cfg.ModelCaps = map[string]Window{costly: {Name: costly, Period: 720 * time.Hour, Limit: 3 * money.Dollar}}
	h := SettledHistory{settledAgo(at, time.Hour, costly, 2*money.Dollar)}
	if got := h.Sums(cfg, costly, at); got.ModelCap != 2*money.Dollar || got.CashCost != 2*money.Dollar {
		t.Fatalf("model cap holds %d and cash %d, want $2 each", got.ModelCap, got.CashCost)
	}
	if ok, binding := admitOn(cfg, h, Totals{}, costly, money.Dollar, at); !ok {
		t.Fatalf("held on %q, want the last dollar of a $3 cap to fit", binding)
	}
	if free := cfg.lastResort(); free.Limits.month != 0 {
		t.Fatalf("the free tier carries limits %+v, want none", free.Limits)
	}
}

// The budget keeps its own copy, so a refresh landing mid-poll changes nothing.
func TestABudgetKeepsTheLimitsItWasGiven(t *testing.T) {
	at := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	limits := map[string]money.Micros{costly: 15 * money.Dollar}
	cfg, _ := planWindows.WithModelLimits(limits)
	limits[costly] = 1000 * money.Dollar
	if ok, binding := admitOn(cfg, nil, Totals{}, costly, 3_000_001, at); ok || binding != "5h" {
		t.Fatalf("ok = %v, binding = %q, want the $15 the poll started with to hold", ok, binding)
	}
	if planWindows.ProviderWindows[0].Limit != 20*money.Dollar {
		t.Fatalf("the plan's own window became %d", planWindows.ProviderWindows[0].Limit)
	}
}

func TestPollNamesTheWindowAModelsShareHoldsARunOn(t *testing.T) {
	q, notices, d, cfg := deferralPoll("week", 0)
	cfg.Budget = limitedBudget(t)
	// $28 of the week's $30 is spent: the $1 estimate alone would fit it.
	q.settled = Settled{Windows: []money.Micros{0, 28 * money.Dollar, 28 * money.Dollar}}
	q.candidates[0].Model, q.candidates[0].ReviewModel = costly, generous
	if _, err := Poll(context.Background(), d, cfg); err != nil {
		t.Fatal(err)
	}
	if len(notices.raised) != 1 || notices.raised[0].Class != "deferral:week" {
		t.Fatalf("raised %+v, want one naming the week", notices.raised)
	}
}

// Past runs say what each role costs; the claim's own models say what it counts as.
func TestAClaimSplitsItsEstimateOverTheModelsItWillRun(t *testing.T) {
	const (
		flash = "opencode-go/deepseek-v4.1-flash"
		haiku = "opencode-go/claude-haiku-5-5"
		ember = "opencode-go/muse-ember-1.1"
	)
	saved := runner.ModelChoice{Plan: "s/plan", Build: "s/build", Review: "s/review"}
	named := Candidate{Size: "M", Model: "p/build", ReviewModel: "p/review", PlanModels: []string{"p/plan", "p/plan-2"}}
	// 100 in all, 20 of it in no role.
	split := Estimate{ProviderCost: 100, Roles: RoleCosts{Plan: 5, Build: 50, Review: 15, FixReview: 10}}
	unsplit := Estimate{ProviderCost: 100}
	spends := func(plan []string, build string, review ...string) []ModelSpend {
		return []ModelSpend{{plan, 5}, {[]string{build}, 50}, {review, 15}, {[]string{haiku}, 10}}
	}
	for name, tt := range map[string]struct {
		cand     Candidate
		est      Estimate
		saved    runner.ModelChoice
		twoStage bool
		want     []ModelSpend
	}{
		"the defaults":            {cand: Candidate{Size: "M"}, est: split, want: spends([]string{flash}, flash, ember)},
		"the ticket's over saved": {cand: named, est: split, saved: saved, want: spends([]string{"p/plan", "p/plan-2"}, "p/build", "p/review")},
		// The dispatch sends the default review model behind the saved one.
		"the owner's saved": {cand: Candidate{Size: "M"}, est: split, saved: saved, want: spends([]string{"s/plan"}, "s/build", "s/review", ember)},
		"a saved build that is the default review leaves no fallback": {cand: Candidate{Size: "M"}, est: split,
			saved: runner.ModelChoice{Build: ember, Review: "s/review"}, want: spends([]string{flash}, ember, "s/review")},
		"a history of no steps is the build's":           {cand: named, est: unsplit, want: spent("p/build", 100)},
		"a plan stage is the plan's":                     {cand: named, est: unsplit, twoStage: true, want: []ModelSpend{{named.PlanModels, 100}}},
		"a run with nothing to estimate from is unspent": {cand: named},
	} {
		t.Run(name, func(t *testing.T) {
			tt.cand.RunID, tt.cand.Repo = "ABC-18", "octo/scratch"
			q := &fakeQueue{candidates: []Candidate{tt.cand}}
			d := pollDeps(fakeSource{}, q, &fakeWorkflow{saved: tt.saved})
			d.Estimator = fakeEstimator{bySize: map[string]Estimate{"M": tt.est}}
			if _, err := Poll(context.Background(), d, Config{Repos: buildConfig.Repos, Model: flash, TwoStage: tt.twoStage}); err != nil {
				t.Fatal(err)
			}
			if len(q.tryClaims) != 1 {
				t.Fatalf("claims = %+v, want one", q.tryClaims)
			}
			got := q.tryClaims[0].res
			if len(got.Spends) != len(tt.want) || (len(tt.want) > 0 && !reflect.DeepEqual(got.Spends, tt.want)) {
				t.Fatalf("spends = %v, want %v", got.Spends, tt.want)
			}
			if got.ProviderCost != tt.est.ProviderCost {
				t.Fatalf("cost = %d, want the whole %d", got.ProviderCost, tt.est.ProviderCost)
			}
		})
	}
}
