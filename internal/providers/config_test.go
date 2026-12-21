package providers

import (
	"encoding/json"
	"maps"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alvintoh/forge-wingman/internal/money"
)

// providerFacts is a provider entry's required addressing fields, as a case
// below extends with the field it varies.
const providerFacts = `"base_url":"https://v.example/v1","key_secret":"k","harnesses":{"default":"h"}`

// configDoc wraps an entry's own JSON body in a minimal valid document.
func configWith(providerBody string) string {
	return `{"cash_limit_usd":30,"runner_free_minutes":2000,"providers":{"p":{` + providerBody + `}}}`
}

func TestParseConfigRejectsAnInvalidConfig(t *testing.T) {
	for name, tc := range map[string]struct{ doc, want string }{
		"no cash limit":          {`{"cash_limit_usd":0,"runner_free_minutes":2000,"providers":{"p":{}}}`, "cash limit"},
		"negative free minutes":  {`{"cash_limit_usd":30,"runner_free_minutes":-1,"providers":{"p":{}}}`, "runner free minutes"},
		"no provider":            {`{"cash_limit_usd":30,"runner_free_minutes":2000,"providers":{}}`, "no provider"},
		"an empty provider name": {`{"cash_limit_usd":30,"runner_free_minutes":2000,"providers":{"":{}}}`, "empty name"},
		"no base URL":            {configWith(`"key_secret":"k","harnesses":{"default":"h"}`), "base URL"},
		"a non-https base URL":   {configWith(`"base_url":"http://v.example/v1","key_secret":"k","harnesses":{"default":"h"}`), "not an https URL"},
		"no key secret":          {configWith(`"base_url":"https://v.example/v1","harnesses":{"default":"h"}`), "no key secret"},
		"no harness":             {configWith(`"base_url":"https://v.example/v1","key_secret":"k"`), "allows no harness"},
		"fallbacks without a default": {configWith(`"base_url":"https://v.example/v1","key_secret":"k","harnesses":{"fallbacks":["h"]}`),
			"no default"},
		"an empty harness name": {configWith(`"base_url":"https://v.example/v1","key_secret":"k","harnesses":{"default":"h","fallbacks":[" "]}`),
			"harness with no name"},
		"a harness listed twice": {configWith(`"base_url":"https://v.example/v1","key_secret":"k","harnesses":{"default":"h","fallbacks":["h"]}`),
			"lists harness h twice"},
		"a window with no name": {configWith(providerFacts + `,"windows":[{"hours":5,"limit_usd":1}]`), "no name"},
		"a window with no period": {configWith(providerFacts + `,"windows":[{"name":"p-5h","limit_usd":1}]`),
			"no period"},
		"a window with no limit": {configWith(providerFacts + `,"windows":[{"name":"p-5h","hours":5}]`),
			"no limit"},
		"a model cap for another provider": {configWith(providerFacts + `,"model_caps":{"other/model":5}`),
			"not a p model"},
		"a model cap with no limit":   {configWith(providerFacts + `,"model_caps":{"p/model":0}`), "cap has no limit"},
		"a model cap naming no model": {configWith(providerFacts + `,"model_caps":{"p/":5}`), "not a p model"},
		"rates for another provider": {configWith(providerFacts + `,"rates":{"other/model":{"input_usd_per_mtok":1}}`),
			"not a p model"},
		"rates naming no model": {configWith(providerFacts + `,"rates":{"p/":{"input_usd_per_mtok":1}}`),
			"not a p model"},
		"a negative rate": {configWith(providerFacts + `,"rates":{"p/model":{"input_usd_per_mtok":-1}}`),
			"negative rate"},
		"a rate with no rate": {configWith(providerFacts + `,"rates":{"p/model":{}}`), "has no rate"},
		"a peak below 1": {configWith(providerFacts + `,"rates":{"p/model":{"input_usd_per_mtok":1,` +
			`"peak":{"multiplier":0.5,"weekday_utc_hours":[{"from":1,"to":4}]}}}`), "below 1"},
		"a peak with no hours": {configWith(providerFacts + `,"rates":{"p/model":{"input_usd_per_mtok":1,` +
			`"peak":{"multiplier":2}}}`), "no hours"},
		"a peak past midnight": {configWith(providerFacts + `,"rates":{"p/model":{"input_usd_per_mtok":1,` +
			`"peak":{"multiplier":2,"weekday_utc_hours":[{"from":22,"to":25}]}}}`), "not a range"},
		"an empty peak range": {configWith(providerFacts + `,"rates":{"p/model":{"input_usd_per_mtok":1,` +
			`"peak":{"multiplier":2,"weekday_utc_hours":[{"from":4,"to":4}]}}}`), "not a range"},
		"a peak before midnight": {configWith(providerFacts + `,"rates":{"p/model":{"input_usd_per_mtok":1,` +
			`"peak":{"multiplier":2,"weekday_utc_hours":[{"from":-1,"to":4}]}}}`), "not a range"},
		"a tier with no threshold": {configWith(providerFacts + `,"rates":{"p/model":{"input_usd_per_mtok":1,"above":` +
			tierRates(`"context_tokens":0`) + `}}`), "not a positive token count"},
		"a tier with a negative threshold": {configWith(providerFacts + `,"rates":{"p/model":{"input_usd_per_mtok":1,"above":` +
			tierRates(`"context_tokens":-1`) + `}}`), "not a positive token count"},
		"a tier leaving a rate out": {configWith(providerFacts + `,"rates":{"p/model":{"input_usd_per_mtok":1,"above":` +
			`{"context_tokens":100,"input_usd_per_mtok":1,"output_usd_per_mtok":1,"cache_read_usd_per_mtok":1}}}`),
			"leaves a rate out"},
		"a tier with a negative rate": {configWith(providerFacts + `,"rates":{"p/model":{"input_usd_per_mtok":1,"above":` +
			`{"context_tokens":100,"input_usd_per_mtok":-1,"output_usd_per_mtok":1,"cache_read_usd_per_mtok":1,"cache_write_usd_per_mtok":1}}}`),
			"a rate is negative"},
		"a last-resort model with a tier": {configWith(providerFacts + `,"rates":{"p/free":{"above":` + tierRates(`"context_tokens":100`) + `}}` +
			`,"last_resort":{"models":["p/free"],"measured_on":"unmeasured"}`), "not priced $0"},
		"an unknown field": {`{"cash_limit_usd":30,"runner_free_minutes":2000,"providers":{"p":{}},"extra":1}`,
			"unknown field"},
		"a last resort with no models": {configWith(providerFacts + `,"last_resort":{"models":[],"measured_on":"unmeasured"}`),
			"no models"},
		"a last-resort model of another plan": {configWith(providerFacts + `,"last_resort":{"models":["other/free"],"measured_on":"unmeasured"}`),
			"last-resort model \"other/free\", not a p model"},
		"a last-resort model listed twice": {configWith(providerFacts + `,"rates":` + freeRates("p/free") +
			`,"last_resort":{"models":["p/free","p/free"],"measured_on":"2026-10-08"}`), "twice"},
		"a capped last-resort model": {configWith(providerFacts + `,"model_caps":{"p/free":5},"rates":` + freeRates("p/free") +
			`,"last_resort":{"models":["p/free"],"measured_on":"unmeasured"}`), "has a model cap"},
		"an unpriced last-resort model": {configWith(providerFacts + `,"last_resort":{"models":["p/free"],"measured_on":"unmeasured"}`),
			"not priced $0"},
		"a priced last-resort model": {configWith(providerFacts + `,"rates":{"p/free":{"input_usd_per_mtok":1}}` +
			`,"last_resort":{"models":["p/free"],"measured_on":"unmeasured"}`), "not priced $0"},
		"a last-resort model with a peak": {configWith(providerFacts + `,"rates":{"p/free":{"peak":{"multiplier":2,"weekday_utc_hours":[{"from":1,"to":4}]}}}` +
			`,"last_resort":{"models":["p/free"],"measured_on":"unmeasured"}`), "not priced $0"},
		"a last resort measured on no date": {configWith(providerFacts + `,"rates":` + freeRates("p/free") +
			`,"last_resort":{"models":["p/free"],"measured_on":"soon"}`), "not a yyyy-mm-dd date"},
		"an undated two-model last resort": {configWith(providerFacts + `,"rates":` + freeRates("p/free", "p/other") +
			`,"last_resort":{"models":["p/free","p/other"],"measured_on":"unmeasured","smoke_runs":{"p/free":1,"p/other":2}}`), "needs a measured_on date"},
		"a last resort naming no models": {configWith(providerFacts + `,"last_resort":{"measured_on":"unmeasured"}`), "no models"},
		"a free rung with no smoke run": {configWith(providerFacts + paidRates +
			`,"last_resort":{"models":["p/free"],"measured_on":"unmeasured"}`), "no recorded plan-smoke run"},
		"a smoke run for a model off the rung": {configWith(providerFacts + paidRates +
			`,"last_resort":{"models":["p/free"],"measured_on":"unmeasured","smoke_runs":{"p/paid":5}}`), "not a last-resort model"},
		"a smoke run that is not a run id": {configWith(providerFacts + paidRates +
			`,"last_resort":{"models":["p/free"],"measured_on":"unmeasured","smoke_runs":{"p/free":0}}`), "not a run id"},
		"only free-only plans": {configWith(providerFacts + `,"rates":` + freeRates("p/free") +
			`,"last_resort":{"models":["p/free"],"measured_on":"2026-10-08"}`), "every provider is free-only"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := parseConfig([]byte(tc.doc))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want one containing %q", err, tc.want)
			}
		})
	}
}

func TestParseConfigRejectsAnInvalidEscalationLadder(t *testing.T) {
	const rates = `,"rates":{"p/a":{"input_usd_per_mtok":1},"p/b":{"input_usd_per_mtok":2}}`
	for name, tc := range map[string]struct{ body, want string }{
		"one tier":         {rates + `,"escalation":["p/a"]`, "fewer than two tiers"},
		"no tiers":         {rates + `,"escalation":[]`, "fewer than two tiers"},
		"another plan's":   {rates + `,"escalation":["p/a","other/b"]`, `tier "other/b", not a p model`},
		"a tier twice":     {rates + `,"escalation":["p/a","p/b","p/a"]`, "p/a twice"},
		"an unpriced tier": {rates + `,"escalation":["p/a","p/c"]`, "p/c has no rate"},
		"a free-rung tier": {paidRates + `,"last_resort":{"models":["p/free"],"measured_on":"unmeasured","smoke_runs":{"p/free":1}}` +
			`,"escalation":["p/paid","p/free"]`, "p/free is a last-resort model"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := parseConfig([]byte(configWith(providerFacts + tc.body)))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want one containing %q", err, tc.want)
			}
		})
	}
}

func TestTierOfReadsTheLadder(t *testing.T) {
	cfg, err := parseConfig([]byte(configWith(providerFacts +
		`,"rates":{"p/a":{"input_usd_per_mtok":1},"p/b":{"input_usd_per_mtok":2},"p/c":{"input_usd_per_mtok":3}}` +
		`,"escalation":["p/a","p/b","p/c"]`)))
	if err != nil {
		t.Fatal(err)
	}
	for model, want := range map[string]Tier{
		"p/a":     {Rung: 0, Next: "p/b", Laddered: true},
		"p/b":     {Rung: 1, Next: "p/c", Laddered: true},
		"p/c":     {Rung: 2, Laddered: true},
		"p/other": {Laddered: true},
		"q/a":     {},
	} {
		if got := tierOf(cfg, model); got != want {
			t.Errorf("tierOf(%s) = %+v, want %+v", model, got, want)
		}
	}
}

// TestEmbeddedConfigHasNoCommandCodePlanAndNoLadder asserts the embedded
// configuration names no Command Code plan and no plan escalates, read from
// the document itself so a key the parser ignores still counts.
func TestEmbeddedConfigHasNoCommandCodePlanAndNoLadder(t *testing.T) {
	var doc struct {
		Providers map[string]map[string]json.RawMessage `json:"providers"`
	}
	if err := json.Unmarshal(configJSON, &doc); err != nil {
		t.Fatal(err)
	}
	if _, ok := doc.Providers["command-code"]; ok {
		t.Error("providers.json configures the command-code plan")
	}
	for plan, facts := range doc.Providers {
		if _, ok := facts["escalation"]; ok {
			t.Errorf("plan %s carries an escalation ladder", plan)
		}
	}
	if got := TierOf("opencode-go/deepseek-v4.1-flash"); got != (Tier{}) {
		t.Errorf("TierOf(flash) = %+v, want no next tier", got)
	}
}

// paidRates is a billing plan's window and rates: one model it charges for, and
// its free rung's model at $0, so a run can fall to the rung.
const paidRates = `,"windows":[{"name":"p-5h","hours":5,"limit_usd":14}],"rates":{"p/paid":{"input_usd_per_mtok":1},"p/free":{}}`

// freeRates is a rate card pricing each model at $0.
func freeRates(models ...string) string {
	cards := make([]string, len(models))
	for i, m := range models {
		cards[i] = `"` + m + `":{}`
	}
	return "{" + strings.Join(cards, ",") + "}"
}

func TestParseConfigReadsALastResortBesideThePaidModels(t *testing.T) {
	cfg, err := parseConfig([]byte(configWith(providerFacts +
		`,"windows":[{"name":"p-5h","hours":5,"limit_usd":14}],"rates":{"p/paid":{"input_usd_per_mtok":1},"p/a":{},"p/b":{}}` +
		`,"last_resort":{"models":["p/b","p/a"],"measured_on":"2026-10-08","smoke_runs":{"p/a":7,"p/b":8}}`)))
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Providers["p"].LastResort.Models; !slices.Equal(got, []string{"p/b", "p/a"}) {
		t.Fatalf("last resort = %v, want the configured order", got)
	}
	if got := cfg.Providers["p"].LastResort.SmokeRuns; !maps.Equal(got, map[string]int64{"p/a": 7, "p/b": 8}) {
		t.Fatalf("smoke runs = %v, want each free model's recorded run id", got)
	}
}

func TestParseConfigAcceptsAFreeOnlyPlanBesideAPaidOne(t *testing.T) {
	doc := `{"cash_limit_usd":30,"runner_free_minutes":2000,"providers":{
		"paid":{` + providerFacts + `,"windows":[{"name":"paid-5h","hours":5,"limit_usd":14}]},
		"gratis":{` + providerFacts + `,"rates":` + freeRates("gratis/a") + `,"last_resort":{"models":["gratis/a"],"measured_on":"2026-10-08"}}}}`
	if _, err := parseConfig([]byte(doc)); err != nil {
		t.Fatal(err)
	}
}

func TestParseConfigCountsAPlanWithAnythingPaidAsPaid(t *testing.T) {
	lastResort := `,"last_resort":{"models":["p/free"],"measured_on":"unmeasured","smoke_runs":{"p/free":11}}`
	for name, facts := range map[string]string{
		"a window":    `,"windows":[{"name":"p-5h","hours":5,"limit_usd":14}],"rates":` + freeRates("p/free"),
		"a model cap": `,"model_caps":{"p/paid":5},"rates":` + freeRates("p/free"),
		"a paid rate": `,"rates":{"p/paid":{"input_usd_per_mtok":1},"p/free":{}}`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := parseConfig([]byte(configWith(providerFacts + facts + lastResort))); err != nil {
				t.Fatalf("err = %v, want the plan's only provider accepted as paid", err)
			}
		})
	}
}

func TestParseConfigConvertsWindowsAndCeilings(t *testing.T) {
	cfg, err := parseConfig([]byte(configWith(providerFacts +
		`,"windows":[{"name":"p-5h","hours":5,"limit_usd":14}],"model_caps":{"p/model":60}`)))
	if err != nil {
		t.Fatal(err)
	}
	w := cfg.Providers["p"].Windows[0]
	if w.Period != 5*time.Hour || w.Limit != 14*money.Dollar {
		t.Fatalf("window = %+v, want 5h/$14", w)
	}
	if got := cfg.Providers["p"].ModelCaps["p/model"]; got != 60*money.Dollar {
		t.Fatalf("model cap = %v, want $60", got)
	}
	if cfg.CashLimit != 30*money.Dollar || cfg.RunnerFreeMinutes != 2000 {
		t.Fatalf("ceilings = %d/%d, want $30/2000", cfg.CashLimit, cfg.RunnerFreeMinutes)
	}
}

func TestParseConfigReadsEveryPlanFact(t *testing.T) {
	cfg, err := parseConfig([]byte(configWith(providerFacts)))
	if err != nil {
		t.Fatal(err)
	}
	p := cfg.Providers["p"]
	if p.BaseURL != "https://v.example/v1" || p.KeySecret != "k" || p.Harnesses.Default != "h" || len(p.Harnesses.Fallbacks) != 0 {
		t.Fatalf("plan = %+v, want the base URL, key secret and harnesses read back", p)
	}
}

func TestWindowsOfAnUnconfiguredProviderAreEmpty(t *testing.T) {
	if got := Windows("nobody"); got != nil {
		t.Fatalf("Windows(nobody) = %v, want none", got)
	}
}

func TestModelCapsOfAnUnconfiguredProviderAreEmpty(t *testing.T) {
	if got := ModelCaps("nobody"); got != nil {
		t.Fatalf("ModelCaps(nobody) = %v, want none", got)
	}
}

// TestASecondPlanIsAddedByConfigurationAlone is the configuration-only
// proof: a whole second plan — its API base, key secret, windows, per-model cap
// and harnesses — is read from a document with no Go change.
func TestASecondPlanIsAddedByConfigurationAlone(t *testing.T) {
	doc := `{"cash_limit_usd":30,"runner_free_minutes":2000,"providers":{
		"first-plan":{"base_url":"https://api.example/v1","key_secret":"first-key","harnesses":{"default":"omp"},
			"windows":[{"name":"first-5h","hours":5,"limit_usd":14}]},
		"another-plan":{"base_url":"https://api.other/v1","key_secret":"other-key","harnesses":{"default":"one","fallbacks":["two"]},
			"windows":[{"name":"other-month","hours":720,"limit_usd":40}],
			"model_caps":{"another-plan/vendor/big":25}}}}`
	cfg, err := parseConfig([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	p, ok := cfg.Providers["another-plan"]
	if !ok {
		t.Fatal("the second plan was not read")
	}
	if p.BaseURL != "https://api.other/v1" || p.KeySecret != "other-key" {
		t.Fatalf("plan = %+v, want its own base URL and secret", p)
	}
	if p.Harnesses.Default != "one" || len(p.Harnesses.Fallbacks) != 1 || p.Harnesses.Fallbacks[0] != "two" {
		t.Fatalf("harnesses = %+v, want one defaulting to one and falling back to two", p.Harnesses)
	}
	if len(p.Windows) != 1 || p.Windows[0].Limit != 40*money.Dollar {
		t.Fatalf("windows = %+v, want the plan's own", p.Windows)
	}
	if p.ModelCaps["another-plan/vendor/big"] != 25*money.Dollar {
		t.Fatalf("model caps = %+v, want the plan's own", p.ModelCaps)
	}
}

func TestEmbeddedConfigIsValid(t *testing.T) {
	if _, err := parseConfig(configJSON); err != nil {
		t.Fatal(err)
	}
}

// TestHarnessesReadsThePlansOrder asserts a plan's harness order reads back with
// its default first, and is empty for a plan that is not configured, so the
// router selects from configuration rather than the model prefix.
func TestHarnessesReadsThePlansOrder(t *testing.T) {
	if got := Harnesses("opencode-go"); !slices.Equal(got, []string{"omp"}) {
		t.Fatalf("Harnesses(opencode-go) = %v, want omp alone", got)
	}
	if got := Harnesses("nobody"); got != nil {
		t.Fatalf("Harnesses(nobody) = %v, want none", got)
	}
}

// TestRatesReadThePlansCard asserts a plan's rate card reads back by full model
// id, and a model the plan does not price has none, so the runner keeps the
// harness's own figure for it (FR-22).
func TestRatesReadThePlansCard(t *testing.T) {
	cfg, err := parseConfig([]byte(configWith(providerFacts +
		`,"rates":{"p/model":{"input_usd_per_mtok":0.28,"output_usd_per_mtok":0.42,"cache_read_usd_per_mtok":0.028}}`)))
	if err != nil {
		t.Fatal(err)
	}
	rates, ok := ratesFor(cfg, "p/model")
	if !ok || rates.Input != 0.28 || rates.Output != 0.42 || rates.CacheRead != 0.028 {
		t.Fatalf("rates = %+v (ok %v), want the plan's card", rates, ok)
	}
	if _, ok := ratesFor(cfg, "p/other"); ok {
		t.Fatal("a model the plan does not price had rates")
	}
	if _, ok := ratesFor(cfg, "nomodel"); ok {
		t.Fatal("a model with no provider had rates")
	}
}

// TestRatesCostMultipliesTokensByRates asserts the rate card prices a usage from
// its tokens: cost is the sum of each token class times its rate (FR-22).
func TestRatesCostMultipliesTokensByRates(t *testing.T) {
	r := Rates{Input: 1, Output: 2, CacheRead: 0.5, CacheWrite: 3}
	if got := r.CostUSD(1_000_000, 1_000_000, 2_000_000, 1_000_000); got != 7 {
		t.Fatalf("CostUSD = %v, want the tokens times the rates", got)
	}
}

// TestRatesAtPricesByTimeOfUse asserts a card with a peak doubles inside each
// weekday window, keeps its own rates outside them and at weekends, and prices
// an unknown time at peak.
func TestRatesAtPricesByTimeOfUse(t *testing.T) {
	card := Rates{Input: 0.15, Output: 0.6, CacheRead: 0.003,
		Peak: &Peak{Multiplier: 2, Hours: []HourRange{{From: 1, To: 4}, {From: 6, To: 10}}}}
	offPeak := Rates{Input: 0.15, Output: 0.6, CacheRead: 0.003}
	peak := Rates{Input: 0.3, Output: 1.2, CacheRead: 0.006}
	// 2026-10-07 is a Wednesday.
	at := func(day, hour, minute int) time.Time { return time.Date(2026, 10, day, hour, minute, 0, 0, time.UTC) }
	for name, tt := range map[string]struct {
		at   time.Time
		want Rates
	}{
		"off-peak":                 {at(7, 23, 0), offPeak},
		"inside the first window":  {at(7, 2, 30), peak},
		"inside the second window": {at(7, 9, 59), peak},
		"a window's first hour":    {at(7, 6, 0), peak},
		"a window's end hour":      {at(7, 10, 0), offPeak},
		"between the windows":      {at(7, 5, 59), offPeak},
		"saturday in a window":     {at(10, 2, 0), offPeak},
		"sunday in a window":       {at(11, 7, 0), offPeak},
		"another zone, same hour":  {at(7, 7, 0).In(time.FixedZone("AEDT", 11*3600)), peak},
		"an unknown time":          {time.Time{}, peak},
	} {
		t.Run(name, func(t *testing.T) {
			if got := card.At(tt.at); got != tt.want {
				t.Fatalf("At = %+v, want %+v", got, tt.want)
			}
		})
	}
	if got := offPeak.At(time.Time{}); got != offPeak {
		t.Fatalf("a card with no peak at an unknown time = %+v, want its own rates", got)
	}
}

// TestPeakSpans asserts a span touches a window when any hour it covers is in
// one, including a span that ends on a window's first instant, and never on a
// weekend.
func TestPeakSpans(t *testing.T) {
	peak := Peak{Multiplier: 2, Hours: []HourRange{{From: 1, To: 4}, {From: 6, To: 10}}}
	// 2026-10-07 is a Wednesday.
	at := func(day, hour, minute int) time.Time { return time.Date(2026, 10, day, hour, minute, 0, 0, time.UTC) }
	for name, tt := range map[string]struct {
		from time.Time
		d    time.Duration
		want bool
	}{
		"inside a window with no duration":    {at(7, 2, 0), 0, true},
		"off-peak with no duration":           {at(7, 5, 0), 0, false},
		"a span opening inside a window":      {at(7, 0, 45), 30 * time.Minute, true},
		"a span ending before the window":     {at(7, 0, 45), 10 * time.Minute, false},
		"a span ending on a window's start":   {at(7, 0, 45), 15 * time.Minute, true},
		"a span ending a minute before it":    {at(7, 0, 45), 14 * time.Minute, false},
		"a span across the gap into a window": {at(7, 4, 0), 2 * time.Hour, true},
		"a span inside the gap":               {at(7, 4, 0), 90 * time.Minute, false},
		"a span out of a window":              {at(7, 3, 30), time.Hour, true},
		"a weekend span over the hours":       {at(10, 0, 0), 12 * time.Hour, false},
		"a Friday span running into Saturday": {at(9, 22, 0), 6 * time.Hour, false},
		"a Sunday span running into a Monday": {at(11, 23, 30), 90 * time.Minute, true},
		"an unknown start":                    {time.Time{}, 0, true},
		"another zone, the same peak instant": {at(7, 7, 0).In(time.FixedZone("AEDT", 11*3600)), 0, true},
	} {
		t.Run(name, func(t *testing.T) {
			if got := peak.Spans(tt.from, tt.d); got != tt.want {
				t.Fatalf("Spans(%v, %v) = %v, want %v", tt.from, tt.d, got, tt.want)
			}
		})
	}
}

// TestPeakWindowEnd asserts a span's end is the hour the last peak window it
// touches closes at: an open window, one reached at its start, a span
// crossing the gap into the next one, and one running through a window into
// the next.
func TestPeakWindowEnd(t *testing.T) {
	peak := Peak{Multiplier: 2, Hours: []HourRange{{From: 1, To: 4}, {From: 6, To: 10}}}
	// 2026-10-07 is a Wednesday.
	at := func(day, hour, minute int) time.Time { return time.Date(2026, 10, day, hour, minute, 0, 0, time.UTC) }
	for name, tt := range map[string]struct {
		from  time.Time
		d     time.Duration
		want  time.Time
		found bool
	}{
		"inside a window":            {at(7, 2, 0), 30 * time.Minute, at(7, 4, 0), true},
		"reaching a window's start":  {at(7, 0, 45), 15 * time.Minute, at(7, 4, 0), true},
		"across the gap into one":    {at(7, 4, 0), 2 * time.Hour, at(7, 10, 0), true},
		"through one into the next":  {at(7, 3, 0), 3 * time.Hour, at(7, 10, 0), true},
		"inside the gap":             {at(7, 4, 0), 90 * time.Minute, time.Time{}, false},
		"a weekend":                  {at(10, 0, 0), 12 * time.Hour, time.Time{}, false},
		"an unknown start":           {time.Time{}, 0, time.Time{}, false},
		"another zone, same instant": {at(7, 7, 0).In(time.FixedZone("AEDT", 11*3600)), 0, at(7, 10, 0), true},
	} {
		t.Run(name, func(t *testing.T) {
			got, found := peak.WindowEnd(tt.from, tt.d)
			if found != tt.found || !got.Equal(tt.want) {
				t.Fatalf("WindowEnd(%v, %v) = %v, %v, want %v, %v", tt.from, tt.d, got, found, tt.want, tt.found)
			}
		})
	}
	// An unknown start names no end even when a window covers midnight, which
	// is what the zero time is if it is walked like any other instant.
	midnight := Peak{Hours: []HourRange{{From: 0, To: 4}}}
	if got, found := midnight.WindowEnd(time.Time{}, time.Hour); found || !got.IsZero() {
		t.Fatalf("WindowEnd(unknown start) = %v, %v, want no end", got, found)
	}
}

// TestPeakNegativeDuration asserts a negative duration counts as zero, so an
// open peak window is never hidden by a span that ends before it starts. Each
// duration is paired with the instant where the clamp changes the answer, and a
// nanosecond needs a window's first instant because anywhere inside the window
// hour it reads the same with or without the clamp.
func TestPeakNegativeDuration(t *testing.T) {
	peak := Peak{Multiplier: 2, Hours: []HourRange{{From: 6, To: 10}}}
	// 2026-12-07 is a Monday.
	at := func(hour, minute int) time.Time {
		return time.Date(2026, 12, 7, hour, minute, 0, 0, time.UTC)
	}
	for name, tt := range map[string]struct {
		from time.Time
		d    time.Duration
	}{
		"an hour below zero, inside the window":        {at(7, 30), -time.Hour},
		"a nanosecond below zero, at the window start": {at(6, 0), -time.Nanosecond},
		"the smallest duration, inside the window":     {at(7, 30), math.MinInt64},
	} {
		t.Run(name, func(t *testing.T) {
			if !peak.Spans(tt.from, tt.d) {
				t.Fatalf("Spans(%v, %v) = false, want true", tt.from, tt.d)
			}
			got, found := peak.WindowEnd(tt.from, tt.d)
			if want := at(10, 0); !found || !got.Equal(want) {
				t.Fatalf("WindowEnd(%v, %v) = %v, %v, want %v, true", tt.from, tt.d, got, found, want)
			}
			if peak.Spans(at(12, 30), tt.d) {
				t.Fatalf("Spans(12:30, %v) = true, want false", tt.d)
			}
			if got, found := peak.WindowEnd(at(12, 30), tt.d); found || !got.IsZero() {
				t.Fatalf("WindowEnd(12:30, %v) = %v, %v, want no end", tt.d, got, found)
			}
		})
	}
	// At 07:30 every negative duration also equals a zero span, which is the
	// open window and its end. A nanosecond here reads the same with or without
	// the clamp; the window's first instant above is where it shows.
	for _, d := range []time.Duration{-time.Hour, -time.Nanosecond, math.MinInt64} {
		if !peak.Spans(at(7, 30), d) {
			t.Fatalf("Spans(07:30, %v) = false, want true", d)
		}
		if got, found := peak.WindowEnd(at(7, 30), d); !found || !got.Equal(at(10, 0)) {
			t.Fatalf("WindowEnd(07:30, %v) = %v, %v, want %v, true", d, got, found, at(10, 0))
		}
	}
}

// TestPeakWindowEndLongSpan asserts the largest duration still names the last
// window it touches, in bounded time.
func TestPeakWindowEndLongSpan(t *testing.T) {
	peak := Peak{Multiplier: 2, Hours: []HourRange{{From: 6, To: 10}}}
	from := time.Date(2026, 12, 7, 7, 30, 0, 0, time.UTC)
	got, found := peak.WindowEnd(from, math.MaxInt64)
	want := time.Date(2319, 3, 19, 10, 0, 0, 0, time.UTC)
	if !found || !got.Equal(want) {
		t.Fatalf("WindowEnd(%v, MaxInt64) = %v, %v, want %v, true", from, got, found, want)
	}
}

// tierRates is an above tier's document with every rate set, after threshold.
func tierRates(threshold string) string {
	return `{` + threshold + `,"input_usd_per_mtok":0.5,"output_usd_per_mtok":2.5,"cache_read_usd_per_mtok":0.05,"cache_write_usd_per_mtok":0.625}`
}

func TestRatesReadTheTier(t *testing.T) {
	cfg, err := parseConfig([]byte(configWith(providerFacts + `,"rates":{"p/model":{"input_usd_per_mtok":1,"above":` +
		tierRates(`"context_tokens":100000`) + `}}`)))
	if err != nil {
		t.Fatal(err)
	}
	rates, _ := ratesFor(cfg, "p/model")
	if want := (ContextTier{ContextTokens: 100000, Input: 0.5, Output: 2.5, CacheRead: 0.05, CacheWrite: 0.625}); rates.Above == nil || *rates.Above != want {
		t.Fatalf("tier = %+v, want %+v", rates.Above, want)
	}
}

func TestEmbeddedCardsCarryATierOnlyForHaiku(t *testing.T) {
	for name, p := range embeddedConfig.Providers {
		for model, r := range p.Rates {
			if (r.Above != nil) != (model == "opencode-go/claude-haiku-5-5") {
				t.Errorf("provider %s model %s tier = %+v", name, model, r.Above)
			}
		}
	}
	h, ok := RatesFor("opencode-go/claude-haiku-5-5")
	want := ContextTier{ContextTokens: 100000, Input: 0.5, Output: 2.5, CacheRead: 0.05, CacheWrite: 0.625}
	if !ok || h.Input != 0.1 || h.Output != 0.5 || h.CacheRead != 0.01 || h.CacheWrite != 0.125 || h.Peak != nil || *h.Above != want {
		t.Fatalf("Haiku card = %+v (ok %v)", h, ok)
	}
}

// TestRatesReadThePeak asserts a card's surcharge reads back from its document.
func TestRatesReadThePeak(t *testing.T) {
	cfg, err := parseConfig([]byte(configWith(providerFacts + `,"rates":{"p/model":{"input_usd_per_mtok":1,` +
		`"peak":{"multiplier":2,"weekday_utc_hours":[{"from":1,"to":4},{"from":6,"to":10}]}}}`)))
	if err != nil {
		t.Fatal(err)
	}
	rates, _ := ratesFor(cfg, "p/model")
	if rates.Peak == nil || rates.Peak.Multiplier != 2 ||
		!slices.Equal(rates.Peak.Hours, []HourRange{{From: 1, To: 4}, {From: 6, To: 10}}) {
		t.Fatalf("peak = %+v, want x2 over 01-04 and 06-10", rates.Peak)
	}
}

// TestParseConfigAcceptsARateCardsBoundaries asserts the limits a card may sit
// on are valid: a cache-write rate alone, a multiplier of exactly 1, and a
// window running to midnight.
func TestParseConfigAcceptsARateCardsBoundaries(t *testing.T) {
	for name, rates := range map[string]string{
		"a cache-write rate alone": `{"cache_write_usd_per_mtok":1}`,
		"a multiplier of 1": `{"input_usd_per_mtok":1,` +
			`"peak":{"multiplier":1,"weekday_utc_hours":[{"from":1,"to":4}]}}`,
		"a window to midnight": `{"input_usd_per_mtok":1,` +
			`"peak":{"multiplier":2,"weekday_utc_hours":[{"from":0,"to":24}]}}`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := parseConfig([]byte(configWith(providerFacts + `,"rates":{"p/model":` + rates + `}`))); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// twoPlanDoc wraps a paid plan and a free-only one in one document, with the
// given last_resort_plans body, so the order's validation is exercised against a
// configuration that has both kinds of plan.
func twoPlanDoc(order string) string {
	return `{"cash_limit_usd":30,"runner_free_minutes":2000,` + order + `"providers":{
		"paid":{` + providerFacts + `,"windows":[{"name":"paid-5h","hours":5,"limit_usd":14}]},
		"gratis":{` + providerFacts + `,"rates":` + freeRates("gratis/a") + `,"last_resort":{"models":["gratis/a"],"measured_on":"2026-10-08"}}}}`
}

// TestParseConfigRejectsAnInvalidLastResortOrder asserts the ordered free-tier
// plans must be configured providers that actually hold a free tier, each named
// once.
func TestParseConfigRejectsAnInvalidLastResortOrder(t *testing.T) {
	for name, tc := range map[string]struct{ order, want string }{
		"an unconfigured plan":     {`"last_resort_plans":["nobody"],`, "not configured"},
		"a plan with no free tier": {`"last_resort_plans":["paid"],`, "no free tier"},
		"a plan named twice":       {`"last_resort_plans":["gratis","gratis"],`, "twice"},
		"an empty plan":            {`"last_resort_plans":[""],`, "empty plan"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := parseConfig([]byte(twoPlanDoc(tc.order)))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want one containing %q", err, tc.want)
			}
		})
	}
}

// TestParseConfigReadsTheLastResortOrder asserts the ordered free-tier plans are
// read back in the order the document names them, so the dispatcher walks the
// configuration rather than a hardcoded sequence.
func TestParseConfigReadsTheLastResortOrder(t *testing.T) {
	cfg, err := parseConfig([]byte(twoPlanDoc(`"last_resort_plans":["gratis"],`)))
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.LastResortPlans; !slices.Equal(got, []string{"gratis"}) {
		t.Fatalf("LastResortPlans = %v, want the configured order", got)
	}
}

// TestEmbeddedConfigNamesTheFreeTierOrder asserts the embedded configuration
// walks the plans' free tiers in the configured order, so a paid plan whose
// allowance is spent falls through to the next plan's free models.
func TestEmbeddedConfigNamesTheFreeTierOrder(t *testing.T) {
	if got := LastResortPlans(); !slices.Equal(got, []string{"gemini"}) {
		t.Fatalf("LastResortPlans() = %v, want gemini alone", got)
	}
	if got := Plans(); !slices.Equal(got, []string{"gemini", "opencode-go"}) {
		t.Fatalf("Plans() = %v, want every configured plan, sorted", got)
	}
}

// TestEmbeddedGeminiIsAFreeTierPlan asserts the second plan is configuration
// alone: its OpenAI-compatible base URL, its own key secret, its omp
// harness and its free models priced $0, all read through the accessors the
// runner and dispatcher use.
func TestEmbeddedGeminiIsAFreeTierPlan(t *testing.T) {
	if got := BaseURL("gemini"); got != "https://generativelanguage.googleapis.com/v1beta/openai/" {
		t.Fatalf("BaseURL(gemini) = %q, want the OpenAI-compatible endpoint", got)
	}
	if got := KeySecret("gemini"); got != "GEMINI_API_KEY" {
		t.Fatalf("KeySecret(gemini) = %q", got)
	}
	if got := Harnesses("gemini"); !slices.Equal(got, []string{"omp"}) {
		t.Fatalf("Harnesses(gemini) = %v, want omp", got)
	}
	models := LastResortModels("gemini")
	if len(models) != 2 || models[0] != "gemini/gemini-3.8-flash" || models[1] != "gemini/gemini-3.5-flash-lite" {
		t.Fatalf("LastResortModels(gemini) = %v, want the two free models", models)
	}
	for _, model := range models {
		rates, ok := RatesFor(model)
		if !ok || rates.Input != 0 || rates.Output != 0 || rates.CacheRead != 0 || rates.CacheWrite != 0 {
			t.Fatalf("RatesFor(%s) = %+v (ok %v), want every rate $0", model, rates, ok)
		}
	}
}

func TestPlansListsEveryConfiguredPlanSorted(t *testing.T) {
	// Map order is random, so one call can come out sorted by chance.
	for range 32 {
		if got, want := Plans(), []string{"gemini", "opencode-go"}; !slices.Equal(got, want) {
			t.Fatalf("Plans() = %q, want %q", got, want)
		}
	}
}

// paidPlanDoc is a document with two paid plans, each carrying its models, and a
// free-only third, with order as the paid-plan order.
func paidPlanDoc(order, firstModels string) string {
	return `{"cash_limit_usd":30,"runner_free_minutes":2000,` + order + `"providers":{
		"alpha":{` + providerFacts + `,"windows":[{"name":"alpha-5h","hours":5,"limit_usd":14}],` + firstModels + `},
		"beta":{` + providerFacts + `,"windows":[{"name":"beta-5h","hours":5,"limit_usd":9}],` +
		`"models":{"build":"beta/big","review":"beta/small","plan":["beta/big","beta/mid"]}},
		"gratis":{` + providerFacts + `,"rates":` + freeRates("gratis/a") + `,"last_resort":{"models":["gratis/a"],"measured_on":"2026-10-08"}}}}`
}

const alphaModels = `"models":{"build":"alpha/big","review":"alpha/small","plan":["alpha/big"]}`

func TestParseConfigRejectsAnInvalidPaidPlanOrder(t *testing.T) {
	for name, tc := range map[string]struct{ order, models, want string }{
		"an unconfigured plan": {`"paid_plans":["nobody"],`, alphaModels, "not configured"},
		"a plan named twice":   {`"paid_plans":["alpha","alpha"],`, alphaModels, "twice"},
		"an empty plan":        {`"paid_plans":[""],`, alphaModels, "empty plan"},
		"a free-only plan":     {`"paid_plans":["gratis"],`, alphaModels, "free-only"},
		"a plan with no models": {`"paid_plans":["alpha"],`, `"windows":[{"name":"alpha-1h","hours":1,"limit_usd":1}]`,
			"needs a build model"},
		"a plan with no review model": {`"paid_plans":["alpha"],`,
			`"models":{"build":"alpha/big","plan":["alpha/big"]}`, "needs a build model"},
		"a plan with no plan models": {`"paid_plans":["alpha"],`,
			`"models":{"build":"alpha/big","review":"alpha/small"}`, "needs a build model"},
		"a review model that is the build model": {`"paid_plans":["alpha"],`,
			`"models":{"build":"alpha/big","review":"alpha/big","plan":["alpha/big"]}`, "reviews with its build model"},
		"a model of another plan": {`"paid_plans":["alpha"],`,
			`"models":{"build":"alpha/big","review":"beta/small","plan":["alpha/big"]}`, "not a alpha model"},
		"a plan model listed twice": {`"paid_plans":["alpha"],`,
			`"models":{"build":"alpha/big","review":"alpha/small","plan":["alpha/big","alpha/big"]}`, "plan model alpha/big twice"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := parseConfig([]byte(paidPlanDoc(tc.order, tc.models)))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want one containing %q", err, tc.want)
			}
		})
	}
}

func TestParseConfigReadsThePaidPlanOrderAndModels(t *testing.T) {
	cfg, err := parseConfig([]byte(paidPlanDoc(`"paid_plans":["alpha","beta"],`, alphaModels)))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(cfg.PaidPlans, []string{"alpha", "beta"}) {
		t.Fatalf("PaidPlans = %v, want alpha then beta", cfg.PaidPlans)
	}
	want := Models{Build: "beta/big", Review: "beta/small", Plan: []string{"beta/big", "beta/mid"}}
	if got := cfg.Providers["beta"].Models; got.Build != want.Build || got.Review != want.Review || !slices.Equal(got.Plan, want.Plan) {
		t.Fatalf("beta Models = %+v, want %+v", got, want)
	}
}

// TestRunModelsListsEveryModelARunMayUseOnce asserts the models a run may use
// are each plan's build, review and plan models and its free-tier ones, each
// named once.
func TestRunModelsListsEveryModelARunMayUseOnce(t *testing.T) {
	want := []string{
		"gemini/gemini-3.8-flash",
		"gemini/gemini-3.5-flash-lite",
		"opencode-go/deepseek-v4.1-flash",
		"opencode-go/muse-ember-1.1",
	}
	if got := RunModels(); !slices.Equal(got, want) {
		t.Fatalf("RunModels() = %v, want %v", got, want)
	}
}

// TestRunModelsWalksAPlansPlanModels asserts a plan's own plan models are walked
// beside its build and review models, from a plan the embedded config does not
// hold: there the one plan model is also that plan's build model, so dropping
// the walk over them changes nothing the embedded config can show. The plan
// names its build model too, so the walk names it once (AC1).
func TestRunModelsWalksAPlansPlanModels(t *testing.T) {
	cfg, err := parseConfig([]byte(configWith(providerFacts +
		`,"models":{"build":"p/build","review":"p/review","plan":["p/build","p/plan"]}}`)))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"p/build", "p/review", "p/plan"}
	if got := runModels(cfg.Providers, []string{"p"}); !slices.Equal(got, want) {
		t.Fatalf("runModels = %v, want %v", got, want)
	}
}

// TestEmbeddedGoCarriesItsPlanFacts asserts the OpenCode Go plan is the only
// paid plan, with its endpoint, key, harness, windows, models and rate cards,
// Flash's carrying the weekday peak.
func TestEmbeddedGoCarriesItsPlanFacts(t *testing.T) {
	const plan, flash, muse = "opencode-go", "opencode-go/deepseek-v4.1-flash", "opencode-go/muse-ember-1.1"
	if got := PaidPlans(); !slices.Equal(got, []string{plan}) {
		t.Fatalf("PaidPlans() = %v, want %s alone", got, plan)
	}
	if BaseURL(plan) != "https://opencode.ai/zen/go/v1" || KeySecret(plan) != "OPENCODE_API_KEY" || !slices.Equal(Harnesses(plan), []string{"omp"}) {
		t.Fatalf("plan = %q, %q, %v", BaseURL(plan), KeySecret(plan), Harnesses(plan))
	}
	windows := Windows(plan)
	if len(windows) != 3 || windows[0].Period != 5*time.Hour || windows[0].Limit != 20*money.Dollar ||
		windows[1].Period != 168*time.Hour || windows[1].Limit != 50*money.Dollar ||
		windows[2].Period != 720*time.Hour || windows[2].Limit != 60*money.Dollar {
		t.Fatalf("windows = %+v, want $20/5h, $50/week and $60/month", windows)
	}
	if m := PlanModels(plan); m.Build != flash || m.Review != muse || !slices.Equal(m.Plan, []string{flash}) {
		t.Fatalf("PlanModels(%s) = %+v", plan, m)
	}
	f, ok := RatesFor(flash)
	if !ok || f.Input != 0.15 || f.Output != 0.6 || f.CacheRead != 0.003 || f.Peak == nil || f.Peak.Multiplier != 2 ||
		!slices.Equal(f.Peak.Hours, []HourRange{{From: 1, To: 4}, {From: 6, To: 10}}) {
		t.Fatalf("RatesFor(%s) = %+v (ok %v)", flash, f, ok)
	}
	if m, ok := RatesFor(muse); !ok || m.Input != 0.07 || m.Output != 0.35 || m.CacheRead != 0.002 || m.Peak != nil {
		t.Fatalf("RatesFor(%s) = %+v (ok %v)", muse, m, ok)
	}
}

// TestSettingForNamesTheSettingEachRefusalAsksFor asserts each embedded
// refusal phrase, in any case, names the plan setting that lifts it on the Go
// plan's own failures, and an ordinary failure, or another plan's failure
// carrying the phrase, names none.
func TestSettingForNamesTheSettingEachRefusalAsksFor(t *testing.T) {
	for _, tt := range []struct{ provider, stderr, want string }{
		{"opencode-go", `400 {"error":"This Go model is hosted outside Europe and the United States."}`, "Privacy > Regions: Global"},
		{"opencode-go", "error: THIS GO MODEL TRAINS ON REQUEST DATA", "Privacy > Allow paid endpoints that train on request data"},
		{"opencode-go", "panic: nil pointer", ""},
		{"gemini", "error: This Go model trains on request data", ""},
	} {
		if got, ok := SettingFor(tt.provider, tt.stderr); got != tt.want || ok != (tt.want != "") {
			t.Errorf("SettingFor(%s, %q) = %q, %v, want %q", tt.provider, tt.stderr, got, ok, tt.want)
		}
	}
}

func TestParseConfigRejectsAnIncompleteSettingMarker(t *testing.T) {
	for name, tc := range map[string]struct{ marker, want string }{
		"no phrase":           {`{"provider":"p","marker":" ","setting":"Privacy"}`, "names no phrase or no setting"},
		"no setting":          {`{"provider":"p","marker":"refused","setting":""}`, "names no phrase or no setting"},
		"no provider":         {`{"marker":"refused","setting":"Privacy"}`, `names provider "", which is not configured`},
		"an unknown provider": {`{"provider":"q","marker":"refused","setting":"Privacy"}`, `names provider "q", which is not configured`},
	} {
		doc := strings.Replace(configWith(providerFacts+`,"rates":{"p/m":{"input_usd_per_mtok":1}}`), `"providers"`, `"setting_markers":[`+tc.marker+`],"providers"`, 1)
		if _, err := parseConfig([]byte(doc)); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: parseConfig = %v, want %q", name, err, tc.want)
		}
	}
}

// TestCheckFreeIDsRefusesAMarkedFreeIDWithNoSmokeRun asserts an id whose own
// name marks it free is refused until a smoke run is recorded for it, even when
// no plan names it on a free rung, while a proven rung model and a paid model
// pass.
func TestCheckFreeIDsRefusesAMarkedFreeIDWithNoSmokeRun(t *testing.T) {
	for _, id := range []string{"opencode-go/vendor/model:free", "opencode-go/vendor/model-free"} {
		if err := CheckFreeIDs([]string{id}); err == nil || !strings.Contains(err.Error(), "no recorded plan-smoke run") {
			t.Fatalf("CheckFreeIDs(%s) = %v, want it refused for having no smoke run", id, err)
		}
	}
	cfg, err := parseConfig([]byte(configWith(providerFacts + paidRates +
		`,"last_resort":{"models":["p/free"],"measured_on":"unmeasured","smoke_runs":{"p/free":11}}`)))
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.checkFreeIDs([]string{"p/free", "p/paid"}); err != nil {
		t.Fatalf("checkFreeIDs = %v, want a proven free model and a paid model accepted", err)
	}
}

func TestBuildCandidatesArePaidPlansRateCardedModelsOffTheFreeTier(t *testing.T) {
	cfg := Config{
		PaidPlans: []string{"paid", "unrun"},
		Providers: map[string]Provider{
			"paid": {
				Harnesses:  HarnessOrder{Default: "omp"},
				Rates:      map[string]Rates{"paid/b": {}, "paid/a": {}, "paid/free": {}},
				LastResort: LastResort{Models: []string{"paid/free"}},
			},
			"unrun": {Rates: map[string]Rates{"unrun/a": {}}},
			"other": {Harnesses: HarnessOrder{Default: "omp"}, Rates: map[string]Rates{"other/a": {Input: 1}}},
		},
	}
	if got, want := buildCandidates(cfg), []string{"paid/a", "paid/b"}; !slices.Equal(got, want) {
		t.Fatalf("candidates = %v, want %v", got, want)
	}
}

func TestBuildCandidatesOfferMoreThanTheDefaultBuildModel(t *testing.T) {
	got := BuildCandidates()
	if !slices.ContainsFunc(got, func(m string) bool { return m != PlanModels(PaidPlans()[0]).Build }) {
		t.Fatalf("candidates = %v, want a model other than the default build model", got)
	}
}

func TestRateCardModelsAreTheVendorsIDsForThePlansRateCard(t *testing.T) {
	cfg := Config{Providers: map[string]Provider{
		"p":     {Rates: map[string]Rates{"p/b": {}, "p/vendor/a:free": {}}},
		"other": {Rates: map[string]Rates{"other/c": {}}},
	}}
	if got, want := rateCardModels(cfg, "p"), []string{"b", "vendor/a:free"}; !slices.Equal(got, want) {
		t.Fatalf("ids = %v, want %v", got, want)
	}
	if got := rateCardModels(cfg, "unpriced"); len(got) != 0 {
		t.Fatalf("ids = %v, want none for a plan that prices nothing", got)
	}
}

func TestRatesVersionChangesWithAPriceAndNothingElse(t *testing.T) {
	doc := func(cashLimit, input, other string) Config {
		t.Helper()
		cfg, err := parseConfig([]byte(`{"cash_limit_usd":` + cashLimit + `,"runner_free_minutes":2000,"providers":{"p":{` +
			providerFacts + `,"rates":{"p/model":{"input_usd_per_mtok":` + input + `,"output_usd_per_mtok":2}}}` + other + `}}`))
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	base := ratesVersion(doc("30", "1", ""))
	if !strings.HasPrefix(base, "sha256:") || len(base) != len("sha256:")+12 {
		t.Fatalf("version %q, want sha256: and 12 hex digits", base)
	}
	if got := ratesVersion(doc("40", "1", "")); got != base {
		t.Errorf("a cash limit edit moved the version from %s to %s", base, got)
	}
	for name, other := range map[string]string{
		"a plan with no rate cards": `,"q":{` + providerFacts + `}`,
		"a plan's model caps":       `,"q":{` + providerFacts + `,"model_caps":{"q/model":5}}`,
	} {
		if got := ratesVersion(doc("30", "1", other)); got != base {
			t.Errorf("%s moved the version from %s to %s", name, base, got)
		}
	}
	withCap := doc("30", "1", "")
	p := withCap.Providers["p"]
	p.OutputCaps = map[string]int{"p/model": 4096}
	p.KeySecret = "other"
	withCap.Providers["p"] = p
	if got := ratesVersion(withCap); got != base {
		t.Errorf("a non-price field beside the card moved the version from %s to %s", base, got)
	}
	peak := doc("30", "1", "")
	card := peak.Providers["p"].Rates["p/model"]
	card.Peak = &Peak{Multiplier: 2, Hours: []HourRange{{From: 6, To: 10}}}
	peak.Providers["p"].Rates["p/model"] = card
	if got := ratesVersion(peak); got == base {
		t.Errorf("a peak surcharge kept the version %s", got)
	}
	if got := ratesVersion(doc("30", "1.5", "")); got == base {
		t.Errorf("a price edit kept the version %s", got)
	}
	if got := ratesVersion(mustParseConfig(configJSON)); got != RatesVersion() {
		t.Errorf("parsing providers.json again gives %s, want the embedded %s", got, RatesVersion())
	}
}

// TestParseConfigReadsAllowanceConfirmations: an entry's live message is kept,
// and one that names no phrase is refused.
func TestParseConfigReadsAllowanceConfirmations(t *testing.T) {
	const live = "2026-12-10 gemini: 429 RESOURCE_EXHAUSTED: quota exceeded"
	doc := `{"cash_limit_usd":30,"runner_free_minutes":2000,"allowance_markers":[{"marker":"quota exceeded","confirmation":"` + live + `"}],` +
		`"providers":{"p":{` + providerFacts + `}}}`
	cfg, err := parseConfig([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.AllowanceMarkers; len(got) != 1 || got[0].Marker != "quota exceeded" || got[0].Confirmation != live {
		t.Fatalf("markers = %+v, want the confirmed entry", got)
	}
	bad := strings.Replace(doc, `"marker":"quota exceeded"`, `"marker":" "`, 1)
	if _, err := parseConfig([]byte(bad)); err == nil || !strings.Contains(err.Error(), "names no phrase") {
		t.Fatalf("err = %v, want a refusal of the empty phrase", err)
	}
	upper := strings.Replace(doc, `"marker":"quota exceeded"`, `"marker":"Quota exceeded"`, 1)
	if _, err := parseConfig([]byte(upper)); err == nil || !strings.Contains(err.Error(), "not lower case") {
		t.Fatalf("err = %v, want a refusal of a marker that could never match", err)
	}
	unnamed := strings.Replace(doc, `,"confirmation":"`+live+`"`, "", 1)
	if _, err := parseConfig([]byte(unnamed)); err == nil || !strings.Contains(err.Error(), "does not name its confirmation") {
		t.Fatalf("err = %v, want a refusal of a marker that names no confirmation", err)
	}
	blank := strings.Replace(doc, `"confirmation":"`+live+`"`, `"confirmation":""`, 1)
	if _, err := parseConfig([]byte(blank)); err == nil || !strings.Contains(err.Error(), "names no confirmation") {
		t.Fatalf("err = %v, want a refusal of an empty confirmation", err)
	}
	wrong := strings.Replace(doc, `"confirmation":"`+live+`"`, `"confirmation":"a different message"`, 1)
	if _, err := parseConfig([]byte(wrong)); err == nil || !strings.Contains(err.Error(), "does not carry it") {
		t.Fatalf("err = %v, want a refusal of a message that does not carry the phrase", err)
	}
}

// TestEmbeddedAllowanceMarkersPassValidation: the shipped configuration names
// allowance phrases and every entry states a confirmation the validator accepts.
func TestEmbeddedAllowanceMarkersPassValidation(t *testing.T) {
	if len(embeddedConfig.AllowanceMarkers) == 0 {
		t.Fatal("no allowance marker is configured")
	}
	if err := embeddedConfig.validate(); err != nil {
		t.Fatalf("embedded configuration is invalid: %v", err)
	}
}

func TestRatedModelsAreAPlansRateCardIDsSorted(t *testing.T) {
	want := []string{"opencode-go/claude-haiku-5-5", "opencode-go/deepseek-v4.1-flash", "opencode-go/glm-5.3", "opencode-go/muse-ember-1.1"}
	if got := RatedModels("opencode-go"); !slices.Equal(got, want) {
		t.Fatalf("RatedModels = %v, want %v", got, want)
	}
	if got := RatedModels("no-such-plan"); len(got) != 0 {
		t.Fatalf("RatedModels of an unconfigured plan = %v, want none", got)
	}
}
