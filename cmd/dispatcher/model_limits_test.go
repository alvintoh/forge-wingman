package main

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
	"github.com/alvintoh/forge-wingman/internal/money"
	"github.com/alvintoh/forge-wingman/internal/providers"
)

const (
	flash = "opencode-go/deepseek-v4.1-flash" // $100 a month below
	haiku = "opencode-go/claude-haiku-5-5"    // $15 a month below
)

// stubFacts holds a plan's facts documents newest first, dated a week apart, and
// records which were read.
type stubFacts struct {
	docs []stubDoc
	err  error
	// hang blocks the listing until its context ends.
	hang  bool
	plans []string
	reads []string
}

type stubDoc struct {
	facts providers.Facts
	err   error
	// gone answers that there is no such document; hang blocks until the context ends.
	gone, hang bool
}

var factsDays = []string{"2026-12-20", "2026-12-13", "2026-12-06", "2026-11-29"}

func (s *stubFacts) FactsDates(ctx context.Context, plan string) ([]string, error) {
	s.plans = append(s.plans, plan)
	if s.hang {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return factsDays[:len(s.docs)], s.err
}

func (s *stubFacts) FactsOn(ctx context.Context, _, date string) (providers.Facts, bool, error) {
	s.reads = append(s.reads, date)
	doc := s.docs[slices.Index(factsDays, date)]
	if doc.hang {
		<-ctx.Done()
		return providers.Facts{}, false, ctx.Err()
	}
	return doc.facts, !doc.gone && doc.err == nil, doc.err
}

func storedFacts(facts ...providers.Facts) stubFacts {
	var s stubFacts
	for _, f := range facts {
		s.docs = append(s.docs, stubDoc{facts: f})
	}
	return s
}

func limitFacts(state providers.ReadState, limits ...providers.ModelLimit) providers.Facts {
	return providers.Facts{ModelLimits: providers.ModelLimitsFacts{
		Source: providers.Source{State: state, LastGoodReadOn: "2026-12-13"}, Limits: limits,
	}}
}

func TestThePollMetersItsPlanByTheStoredModelLimits(t *testing.T) {
	stored := []providers.ModelLimit{
		{Model: "claude-haiku-5-5", Monthly: 15 * money.Dollar},
		{Model: "deepseek-v4.1-flash", Monthly: 100 * money.Dollar},
	}
	good := stubDoc{facts: limitFacts(providers.ReadUnchanged, stored...)}
	shares := []money.Micros{12 * money.Dollar, 30 * money.Dollar, 60 * money.Dollar}
	own := []money.Micros{20 * money.Dollar, 50 * money.Dollar, 60 * money.Dollar}
	for name, tt := range map[string]struct {
		src     stubFacts
		windows []money.Micros
		// fits is the most a first run on haiku may cost.
		fits money.Micros
		log  string
		// reads is how many documents are read when not one; -1 is none.
		reads int
	}{
		"limits read this week": {src: storedFacts(limitFacts(providers.ReadUnchanged, stored...)), windows: shares, fits: 3 * money.Dollar, log: "modelLimitsRead"},
		"a page unread this week keeps the last limits": {
			src: storedFacts(limitFacts(providers.ReadCouldNotRead, stored...)), windows: shares, fits: 3 * money.Dollar, log: "modelLimitsCarriedForward"},
		"a model listed twice takes the lower, and a zero limit none": {
			src: storedFacts(limitFacts(providers.ReadChanged, append([]providers.ModelLimit{
				{Model: "claude-haiku-5-5", Monthly: 30 * money.Dollar}, {Model: "zero"}}, append(stored, providers.ModelLimit{Model: "claude-haiku-5-5", Monthly: 60 * money.Dollar})...)...)),
			windows: shares, fits: 3 * money.Dollar, log: "modelLimitsRead"},
		"an unreadable newest document leaves the one before it": {
			src:     stubFacts{docs: []stubDoc{{err: errors.New("bad document")}, good}},
			windows: shares, fits: 3 * money.Dollar, log: "modelLimitsReadFromEarlierFacts", reads: 2},
		"a third is tried past one gone and one that hangs": {
			src:     stubFacts{docs: []stubDoc{{hang: true}, {gone: true}, good}},
			windows: shares, fits: 3 * money.Dollar, log: "modelLimitsReadFromEarlierFacts", reads: 3},
		"a fourth is not": {
			src:     stubFacts{docs: []stubDoc{{err: errors.New("bad")}, {err: errors.New("bad")}, {err: errors.New("bad")}, good}},
			windows: own, fits: 20 * money.Dollar, log: "modelLimitsNotRead", reads: 3},
		"a listing that cannot be read": {src: stubFacts{docs: []stubDoc{good}, err: errors.New("unavailable")}, windows: own, fits: 20 * money.Dollar, log: "modelLimitsNotRead", reads: -1},
		"a listing that hangs":          {src: stubFacts{docs: []stubDoc{good}, hang: true}, windows: own, fits: 20 * money.Dollar, log: "modelLimitsNotRead", reads: -1},
		"facts never stored":            {windows: own, fits: 20 * money.Dollar, log: "modelLimitsNeverStored", reads: -1},
		"a plan that publishes none":    {src: storedFacts(providers.Facts{}), windows: own, fits: 20 * money.Dollar, log: "modelLimitsRead"},
	} {
		t.Run(name, func(t *testing.T) {
			var logs bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&logs, nil))
			var c dispatcher.Config
			// The bubble's clock passes a read's deadline at once when all are blocked.
			synctest.Test(t, func(t *testing.T) {
				c = pollConfig(t.Context(), logger, &tt.src, config{}, nil, nil, flash,
					[]dispatcher.PaidPlan{{Plan: "opencode-go", Budget: budgetConfig("opencode-go")}})
			})
			if !slices.Equal(tt.src.plans, []string{"opencode-go"}) {
				t.Errorf("read the facts of %v, want the one plan with windows, once", tt.src.plans)
			}
			if want := factsDays[:max(cmp.Or(tt.reads, 1), 0)]; !slices.Equal(tt.src.reads, want) {
				t.Errorf("read the documents of %v, want %v", tt.src.reads, want)
			}
			if !strings.Contains(logs.String(), "msg="+tt.log+" ") {
				t.Errorf("logs = %s, want %s", logs.String(), tt.log)
			}
			if strings.Contains(logs.String(), "modelLimitsNotApplied") {
				t.Errorf("logs = %s, want no limits reported unused", logs.String())
			}
			for which, budget := range map[string]dispatcher.BudgetConfig{"the default plan": c.Budget, "another paid plan": c.PlanBudgets[0].Budget} {
				for i, w := range budget.ProviderWindows {
					if w.Limit != tt.windows[i] {
						t.Errorf("%s holds %s to %d, want %d", which, w.Name, w.Limit, tt.windows[i])
					}
				}
				at := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
				for cost, want := range map[money.Micros]bool{tt.fits: true, tt.fits + 1: false} {
					// Haiku's is the tightest limit, so an unrecorded model counts as it does.
					for _, models := range [][]string{{haiku}, nil} {
						fits, _ := dispatcher.Decide(budget, haiku, dispatcher.Totals{}, dispatcher.SettledHistory{}.Sums(budget, haiku, at),
							dispatcher.Reservation{ProviderCost: cost, Spends: []dispatcher.ModelSpend{{Models: models, Cost: cost}}})
						if fits != want {
							t.Errorf("%s: a $%.6f run on %v fits = %v, want %v", which, cost.USD(), models, fits, want)
						}
					}
				}
			}
		})
	}
}

func TestLimitsABudgetCannotUseAreLogged(t *testing.T) {
	var logs bytes.Buffer
	odd := dispatcher.BudgetConfig{ProviderWindows: []dispatcher.Window{{Name: "day", Period: 24 * time.Hour, Limit: 9 * money.Dollar}}}
	src := storedFacts(limitFacts(providers.ReadUnchanged, providers.ModelLimit{Model: "claude-haiku-5-5", Monthly: 15 * money.Dollar}))
	c := pollConfig(context.Background(), slog.New(slog.NewTextHandler(&logs, nil)), &src, config{}, nil, nil, flash,
		[]dispatcher.PaidPlan{{Plan: "opencode-go", Budget: odd}})
	if got := strings.Count(logs.String(), "msg=modelLimitsNotApplied "); got != 1 {
		t.Errorf("logged %d plans whose limits were not applied, want the one with a day window:\n%s", got, logs.String())
	}
	if got := c.PlanBudgets[0].Budget.ProviderWindows[0].Limit; got != 9*money.Dollar {
		t.Errorf("the day window became %d, want its own $9", got)
	}
}
