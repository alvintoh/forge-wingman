package runner

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alvintoh/forge-wingman/internal/providers"
)

// fakeHarness serves provider "p" — or its own name — through agent, or a fresh
// fakeAgent when unset; it is ready unless a test says otherwise, and
// open-source unless a test makes it proprietary.
type fakeHarness struct {
	name     string
	agent    Agent
	ready    error
	licence  Licence
	classify func(string, error) (Outcome, StopReason)
}

func (h fakeHarness) Name() string {
	if h.name == "" {
		return "p"
	}
	return h.name
}
func (h fakeHarness) Licence() Licence {
	if h.licence == "" {
		return LicenceOpenSource
	}
	return h.licence
}
func (h fakeHarness) Capabilities(string) providers.HarnessCapabilities {
	return providers.HarnessCapabilities{}
}
func (h fakeHarness) Agent(Profile, string) Agent {
	if h.agent == nil {
		return &fakeAgent{}
	}
	return h.agent
}
func (h fakeHarness) Classify(stderrTail string, err error) (Outcome, StopReason) {
	if h.classify != nil {
		return h.classify(stderrTail, err)
	}
	return classifyMarkers(stderrTail)
}
func (h fakeHarness) Ready(string) error { return h.ready }

// planIdentity is the test plan-to-harness resolver: a plan runs the harness
// named after it, so a fake harness named "p" serves a "p/model" without a
// providers.json entry.
func planIdentity(plan string) []string { return []string{plan} }

// testRouter is NewRouter with planIdentity, so a test can bind a router to
// fake harnesses whose plans are not in the embedded configuration.
func testRouter(profile Profile, harnesses ...Harness) Router {
	return newRouter(planIdentity, profile, harnesses...)
}

func TestRouterRunsTheHarnessItsModelNames(t *testing.T) {
	first, other := &fakeAgent{}, &fakeAgent{}
	r := testRouter(ProfileBuild, fakeHarness{name: "q", agent: first}, fakeHarness{agent: other})

	var out, errBuf strings.Builder
	if err := r.WithModel("q/x").Run(context.Background(), t.TempDir(), "", "p", "", &out, &errBuf); err != nil {
		t.Fatal(err)
	}
	if first.calls != 1 || other.calls != 0 {
		t.Fatalf("the q model did not route to the q harness alone")
	}
	if err := r.WithModel("p/y").Run(context.Background(), t.TempDir(), "", "p", "", &out, &errBuf); err != nil {
		t.Fatal(err)
	}
	if first.calls != 1 || other.calls != 1 {
		t.Fatalf("the p model did not route to its own harness alone")
	}
}

func TestRouterRefusesAnUnservedModel(t *testing.T) {
	r := testRouter(ProfileBuild, fakeHarness{agent: &fakeAgent{}})
	if err := r.Gate("other/x"); err == nil {
		t.Fatal("the router served a model no harness serves")
	}
	var out, errBuf strings.Builder
	if err := r.WithModel("other/x").Run(context.Background(), t.TempDir(), "", "p", "", &out, &errBuf); err == nil {
		t.Fatal("the router ran a model no harness serves")
	}
}

func TestRouterRunRefusesAnUnreadyHarness(t *testing.T) {
	r := testRouter(ProfileBuild, fakeHarness{ready: errors.New("the p harness needs its key")})
	var out, errBuf strings.Builder
	err := r.WithModel("p/x").Run(context.Background(), t.TempDir(), "", "p", "", &out, &errBuf)
	if err == nil || !strings.Contains(err.Error(), "needs its key") {
		t.Fatalf("err = %v, want the harness's own refusal", err)
	}
}

// TestClassifyAgentFailureDispatchesToTheAgentsHarness asserts the failure is
// classified through the harness that ran the model, not the generic markers.
func TestClassifyAgentFailureDispatchesToTheAgentsHarness(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stderr")
	if err := os.WriteFile(path, []byte("no marker matches this"), 0o600); err != nil {
		t.Fatal(err)
	}
	budget := func(string, error) (Outcome, StopReason) { return OutcomeBudgetStop, StopAllowanceExhausted }
	router := testRouter(ProfileBuild, fakeHarness{classify: budget}).WithModel("p/x")
	if outcome, reason, _ := classifyAgentFailure(router, "p", path, errors.New("exit status 5")); outcome != OutcomeBudgetStop || reason != StopAllowanceExhausted {
		t.Fatalf("classifyAgentFailure = %s/%s, want the harness's allowance classification", outcome, reason)
	}
}

// TestBuildRefusesAModelWithoutItsHarnessKey asserts a harness without its key
// stops the run before any agent starts (AC7).
func TestBuildRefusesAModelWithoutItsHarnessKey(t *testing.T) {
	deps, _, reported := testDeps(validObjects(), &fakeAgent{})
	deps.Agent = testRouter(ProfileBuild, fakeHarness{name: "q", ready: errors.New("the q harness needs the Q_KEY secret")}, fakeHarness{})
	c := testConfig(t, initRepo(t))
	c.Model = "q/x"
	c.ReviewModels = []string{"p/r"}

	if _, err := Build(context.Background(), deps, c); err == nil {
		t.Fatal("Build ran a model whose harness has no key")
	}
	rec := reported.last(t)
	if rec.Outcome != OutcomeStopped || rec.StopReason != StopCredentialAbsent {
		t.Fatalf("record = %s/%s, want a credential-absent stop", rec.Outcome, rec.StopReason)
	}
	if !strings.Contains(rec.StopDetail, "Q_KEY") {
		t.Fatalf("stop detail %q does not name the missing key", rec.StopDetail)
	}
}

// TestBuildGatesEveryModelSlotOnTheKey asserts the missing-key gate covers the
// review model and, for a ticket that plans, every plan model (AC7).
func TestBuildGatesEveryModelSlotOnTheKey(t *testing.T) {
	for name, set := range map[string]func(*BuildConfig){
		"review": func(c *BuildConfig) { c.ReviewModels = []string{"q/x"} },
		"plan": func(c *BuildConfig) {
			c.Ticket.Size = "M"
			c.PlanModels = []string{"p/p", "q/x"}
		},
	} {
		t.Run(name, func(t *testing.T) {
			deps, _, reported := testDeps(validObjects(), &fakeAgent{})
			deps.Agent = testRouter(ProfileBuild, fakeHarness{name: "q", ready: errors.New("no key")}, fakeHarness{})
			c := testConfig(t, initRepo(t))
			c.Model = "p/b"
			c.ReviewModels = []string{"p/r"}
			set(&c)
			if _, err := Build(context.Background(), deps, c); err == nil {
				t.Fatal("Build ran with a keyless harness in the slot")
			}
			if rec := reported.last(t); rec.StopReason != StopCredentialAbsent {
				t.Fatalf("stop = %s, want a credential-absent stop", rec.StopReason)
			}
		})
	}
}

// TestRouterClassifiesAnUnservedModelAsAnAgentFailure asserts a model no
// harness serves never reads as a budget or availability stop.
func TestRouterClassifiesAnUnservedModelAsAnAgentFailure(t *testing.T) {
	r := testRouter(ProfileBuild, fakeHarness{}).WithModel("other/x").(Router)
	if outcome, reason := r.Classify("allowance exhausted", nil); outcome != OutcomeAgentFailed || reason != StopAgentExit {
		t.Fatalf("Classify = %s/%s, want the ordinary agent failure", outcome, reason)
	}
}

// TestRouterClassifyReportFailsClosedWithoutAReportingHarness asserts a review
// that routes through a harness with no report classifies as an ordinary
// failure, even with a structured error event and a marker on stderr.
func TestRouterClassifyReportFailsClosedWithoutAReportingHarness(t *testing.T) {
	r := testRouter(ProfileReview, fakeHarness{}).WithModel("p/x").(Router)
	stdout := `{"type":"error","message":"quota exceeded"}` + "\n"
	if outcome, reason := r.ClassifyReport(stdout, errors.New("exit status 1")); outcome != OutcomeAgentFailed || reason != StopAgentExit {
		t.Fatalf("ClassifyReport = %s/%s, want the ordinary agent failure", outcome, reason)
	}
}

// TestRouterClassifyReportReadsTheOmpHarnessReport asserts a review routed
// through the omp harness reads that harness's structured report, so the
// allowance a merge can rest on reaches the review through the real router.
func TestRouterClassifyReportReadsTheOmpHarnessReport(t *testing.T) {
	r := newRouter(planOrders(map[string][]string{"opencode-go": {"omp"}}), ProfileReview, OmpHarness{}).WithModel(ompTestModel).(Router)
	if outcome, reason := r.ClassifyReport(structuredError("quota exceeded"), errors.New("exit status 1")); outcome != OutcomeBudgetStop || reason != StopAllowanceExhausted {
		t.Fatalf("ClassifyReport = %s/%s, want the reported allowance", outcome, reason)
	}
}

// planOrders is a plan-to-harness resolver a case below varies.
func planOrders(orders map[string][]string) harnessOrder {
	return func(plan string) []string { return orders[plan] }
}

// TestRouterSelectsTheHarnessItsPlanConfigures asserts the harness runs because
// the plan's configuration names it, not because the model's prefix does (AC3).
func TestRouterSelectsTheHarnessItsPlanConfigures(t *testing.T) {
	configured, prefixed := &fakeAgent{}, &fakeAgent{}
	r := newRouter(planOrders(map[string][]string{"plan": {"adapter"}}), ProfileBuild,
		fakeHarness{name: "adapter", agent: configured},
		fakeHarness{name: "plan", agent: prefixed},
	)
	var out, errBuf strings.Builder
	if err := r.WithModel("plan/x").Run(context.Background(), t.TempDir(), "", "p", "", &out, &errBuf); err != nil {
		t.Fatal(err)
	}
	if configured.calls != 1 || prefixed.calls != 0 {
		t.Fatalf("ran the harness named by the prefix (%d) rather than the plan's configuration (%d)", prefixed.calls, configured.calls)
	}
}

// TestRouterFallsBackToThePlansNextHarness asserts the plan's ordered fallback
// runs when its default is not ready (AC3).
func TestRouterFallsBackToThePlansNextHarness(t *testing.T) {
	defaultAgent, fallbackAgent := &fakeAgent{}, &fakeAgent{}
	r := newRouter(planOrders(map[string][]string{"plan": {"default", "fallback"}}), ProfileBuild,
		fakeHarness{name: "default", ready: errors.New("default is unavailable"), agent: defaultAgent},
		fakeHarness{name: "fallback", agent: fallbackAgent},
	)
	var out, errBuf strings.Builder
	if err := r.WithModel("plan/x").Run(context.Background(), t.TempDir(), "", "p", "", &out, &errBuf); err != nil {
		t.Fatal(err)
	}
	if defaultAgent.calls != 0 || fallbackAgent.calls != 1 {
		t.Fatalf("ran default %d times and fallback %d, want the ready fallback alone", defaultAgent.calls, fallbackAgent.calls)
	}
}

// TestRouterPassesOverAProprietaryHarnessThePlanHasNotOptedIn asserts selection
// returns the plan's next harness where its first is proprietary and no opt-in
// admits it, so a run job runs an open-source harness rather than none, and that
// the owner's own opt-in is what selects the proprietary one (AC23).
func TestRouterPassesOverAProprietaryHarnessThePlanHasNotOptedIn(t *testing.T) {
	proprietary, openSource := &fakeAgent{}, &fakeAgent{}
	harnesses := []Harness{
		fakeHarness{name: "vendor-cli", licence: LicenceProprietary, agent: proprietary},
		fakeHarness{name: "open-cli", agent: openSource},
	}
	order := planOrders(map[string][]string{"plan": {"vendor-cli", "open-cli"}})

	r := newRouter(order, ProfileBuild, harnesses...)
	if got := r.HarnessFor("plan/x"); got != "open-cli" {
		t.Fatalf("HarnessFor = %q, want the open-source harness a run may select", got)
	}
	var out, errBuf strings.Builder
	if err := r.WithModel("plan/x").Run(context.Background(), t.TempDir(), "", "p", "", &out, &errBuf); err != nil {
		t.Fatal(err)
	}
	if proprietary.calls != 0 || openSource.calls != 1 {
		t.Fatalf("ran the proprietary harness %d times and the open-source one %d, want the open-source alone",
			proprietary.calls, openSource.calls)
	}

	optedIn := newRouter(order, ProfileBuild, harnesses...).WithOptIn(func(plan, harness string) bool {
		return plan == "plan" && harness == "vendor-cli"
	})
	if got := optedIn.HarnessFor("plan/x"); got != "vendor-cli" {
		t.Fatalf("HarnessFor = %q, want the harness the owner opted in", got)
	}
}

// TestRouterNamesWhyAProprietaryHarnessIsRefused asserts a plan whose only
// harness is proprietary and unopted-in refuses naming the opt-in, rather than
// reporting a plan with no harness at all (AC4).
func TestRouterNamesWhyAProprietaryHarnessIsRefused(t *testing.T) {
	r := newRouter(planOrders(map[string][]string{"plan": {"vendor-cli"}}), ProfileBuild,
		fakeHarness{name: "vendor-cli", licence: LicenceProprietary})
	err := r.Gate("plan/x")
	if err == nil || !strings.Contains(err.Error(), "has not opted it in") {
		t.Fatalf("Gate = %v, want the unopted-in proprietary harness named", err)
	}
	var notReady *harnessNotReadyError
	if errors.As(err, &notReady) {
		t.Fatalf("Gate = %v, want a refusal distinct from a harness that wants a key", err)
	}
}

// TestRouterNamesTheHarnessItPicks asserts HarnessFor names the harness Run
// selects — the plan's default when it is ready, the fallback when it is not,
// and none for a plan no configuration serves (AC1, AC2).
func TestRouterNamesTheHarnessItPicks(t *testing.T) {
	orders := map[string][]string{"plan": {"default", "fallback"}}
	ready := newRouter(planOrders(orders), ProfileBuild,
		fakeHarness{name: "default", agent: &fakeAgent{}}, fakeHarness{name: "fallback", agent: &fakeAgent{}})
	if got := ready.HarnessFor("plan/x"); got != "default" {
		t.Fatalf("HarnessFor = %q, want the plan's ready default", got)
	}
	falling := newRouter(planOrders(orders), ProfileBuild,
		fakeHarness{name: "default", ready: errors.New("the default has no key")}, fakeHarness{name: "fallback", agent: &fakeAgent{}})
	if got := falling.HarnessFor("plan/x"); got != "fallback" {
		t.Fatalf("HarnessFor = %q, want the fallback that ran", got)
	}
	unserved := newRouter(planOrders(nil), ProfileBuild, fakeHarness{name: "adapter"})
	if got := unserved.HarnessFor("plan/x"); got != "" {
		t.Fatalf("HarnessFor = %q, want none for an unconfigured plan", got)
	}
}

// TestRouterRefusesAPlanItHasNoHarnessFor asserts a plan no configuration names
// is refused, so an unregistered model never runs.
func TestRouterRefusesAPlanItHasNoHarnessFor(t *testing.T) {
	r := newRouter(planOrders(nil), ProfileBuild, fakeHarness{name: "adapter"})
	if err := r.Gate("plan/x"); err == nil || !strings.Contains(err.Error(), "no harness is configured") {
		t.Fatalf("Gate = %v, want the unconfigured plan refused", err)
	}
	var out, errBuf strings.Builder
	if err := r.WithModel("plan/x").Run(context.Background(), t.TempDir(), "", "p", "", &out, &errBuf); err == nil {
		t.Fatal("ran a model whose plan names no harness")
	}
}

// TestRouterRefusesAPlanWhoseHarnessesAreAllUnready asserts the default's own
// refusal is reported when no harness in the plan can run.
func TestRouterRefusesAPlanWhoseHarnessesAreAllUnready(t *testing.T) {
	r := newRouter(planOrders(map[string][]string{"plan": {"default", "fallback"}}), ProfileBuild,
		fakeHarness{name: "default", ready: errors.New("the default harness has no key")},
		fakeHarness{name: "fallback", ready: errors.New("the fallback harness has no key")},
	)
	err := r.Gate("plan/x")
	if err == nil || !strings.Contains(err.Error(), "default harness has no key") {
		t.Fatalf("Gate = %v, want the default harness's own refusal", err)
	}
}

// TestRouterSelectsFromTheEmbeddedPlanConfiguration asserts the production
// resolver wires a configured plan to its harness, and refuses one it has no
// configuration for (AC3).
func TestRouterSelectsFromTheEmbeddedPlanConfiguration(t *testing.T) {
	bin, attempts := scriptedOmp(t, "normal")
	r := NewRouter(ProfileBuild, OmpHarness{Bin: bin, Key: "k", Home: t.TempDir()})
	if err := r.Gate("opencode-go/x"); err != nil {
		t.Fatalf("Gate = %v, want the plan's configured harness", err)
	}
	var out, errBuf strings.Builder
	if err := r.WithModel("opencode-go/x").Run(context.Background(), t.TempDir(), "", "p", "", &out, &errBuf); err != nil {
		t.Fatal(err)
	}
	if len(attempts()) != 1 {
		t.Fatalf("the configured plan's harness ran %d times, want 1", len(attempts()))
	}
	if err := NewRouter(ProfileBuild, OmpHarness{Bin: bin, Key: "k"}).Gate("unconfigured/x"); err == nil {
		t.Fatal("a plan with no harness configuration was gated in")
	}
}

// TestRouterClassifiesThroughTheHarnessThatRan asserts a failed run is
// classified by the harness Run picked — the fallback when the default was not
// ready — and, when none was ready, by the plan's first registered harness
// rather than a bare agent failure (AC3).
func TestRouterClassifiesThroughTheHarnessThatRan(t *testing.T) {
	budget := func(string, error) (Outcome, StopReason) { return OutcomeBudgetStop, StopAllowanceExhausted }
	infra := func(string, error) (Outcome, StopReason) { return OutcomeInfraFailure, StopModelUnavailable }
	for name, tc := range map[string]struct {
		harnesses  []Harness
		wantReason StopReason
	}{
		"the ready fallback ran": {[]Harness{
			fakeHarness{name: "default", ready: errors.New("no key"), classify: budget},
			fakeHarness{name: "fallback", classify: infra},
		}, StopModelUnavailable},
		"none was ready": {[]Harness{
			fakeHarness{name: "fallback", ready: errors.New("no key"), classify: infra},
		}, StopModelUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRouter(planOrders(map[string][]string{"plan": {"default", "fallback"}}), ProfileBuild,
				tc.harnesses...).WithModel("plan/x").(Router)
			if _, reason := r.Classify("", nil); reason != tc.wantReason {
				t.Fatalf("Classify reason = %s, want %s", reason, tc.wantReason)
			}
		})
	}
}

// TestMeterUsageRepricesFromThePlansRates asserts the runner prices a timed
// run from the plan's rates — tokens times the rates, replacing the harness's
// own figure — and keeps that figure when the plan does not price the model
// (FR-22).
func TestMeterUsageRepricesFromThePlansRates(t *testing.T) {
	wednesday := time.Date(2026, 10, 7, 23, 0, 0, 0, time.UTC).UnixMilli()
	stream := stepFinish(1_000_000, 1_000_000, 2_000_000, 4, wednesday)
	plan := func(model string) (providers.Rates, bool) {
		return providers.Rates{Input: 0.28, Output: 0.42, CacheRead: 0.028}, model == "plan/model"
	}
	if got, _ := meterUsage(strings.NewReader(stream), "plan/model", plan); !approxEqual(got.Cost, 0.756) {
		t.Fatalf("priced cost = %v, want tokens x the plan's rates = 0.756", got.Cost)
	}
	if got, _ := meterUsage(strings.NewReader(stream), "nobody/model", plan); !approxEqual(got.Cost, 4) {
		t.Fatalf("metered cost = %v, want the harness's own figures kept", got.Cost)
	}
}

// TestMeterUsagePricesEachStepAtItsOwnTime asserts a run crossing into a peak
// window prices each step at the rates in force when it was made, and that an
// untimed step prices at peak in place of the harness's own figure.
func TestMeterUsagePricesEachStepAtItsOwnTime(t *testing.T) {
	plan := func(string) (providers.Rates, bool) {
		return providers.Rates{Input: 1, Output: 1, Peak: &providers.Peak{Multiplier: 2,
			Hours: []providers.HourRange{{From: 6, To: 10}}}}, true
	}
	// A Wednesday, a minute either side of 06:00 UTC.
	before := time.Date(2026, 10, 7, 5, 59, 0, 0, time.UTC).UnixMilli()
	after := time.Date(2026, 10, 7, 6, 1, 0, 0, time.UTC).UnixMilli()
	for name, tt := range map[string]struct {
		stream string
		want   float64
	}{
		"crossing 06:00":  {stepFinish(1_000_000, 0, 0, 0, before) + stepFinish(1_000_000, 0, 0, 0, after), 1 + 2},
		"an untimed step": {stepFinish(1_000_000, 0, 0, 0, before) + stepFinish(1_000_000, 0, 0, 0.5, 0), 1 + 2},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := meterUsage(strings.NewReader(tt.stream), "plan/model", plan)
			if err != nil {
				t.Fatal(err)
			}
			if !approxEqual(got.Cost, tt.want) || got.Steps != 2 || got.Input != 2_000_000 {
				t.Fatalf("usage = %+v, want cost %v over 2 steps", got, tt.want)
			}
		})
	}
}

// requestEvent is one step_finish event carrying every token class, at timeMS
// epoch milliseconds, or untimed when zero.
func requestEvent(input, output, cacheRead, cacheWrite, timeMS int64) string {
	var e event
	e.Type = "step_finish"
	e.Part.Tokens.Input, e.Part.Tokens.Output = input, output
	e.Part.Tokens.Cache.Read, e.Part.Tokens.Cache.Write = cacheRead, cacheWrite
	e.Part.Time = timeMS
	b, _ := json.Marshal(e)
	return string(b) + "\n"
}

func TestMeterUsagePricesEachRequestByItsOwnContext(t *testing.T) {
	flat := providers.Rates{Input: 1, Output: 2, CacheRead: 0.5, CacheWrite: 4}
	tiered := flat
	tiered.Above = &providers.ContextTier{ContextTokens: 100, Input: 10, Output: 20, CacheRead: 5, CacheWrite: 40}
	peaked := tiered
	peaked.Peak = &providers.Peak{Multiplier: 2, Hours: []providers.HourRange{{From: 6, To: 10}}}
	offPeak := time.Date(2026, 10, 7, 23, 0, 0, 0, time.UTC).UnixMilli()
	for name, tt := range map[string]struct {
		card   providers.Rates
		stream string
		want   float64
	}{
		"exactly at the threshold":     {tiered, requestEvent(60, 5, 30, 10, offPeak), (60 + 10 + 15 + 40) / 1e6},
		"a cache write over it":        {tiered, requestEvent(60, 5, 30, 11, offPeak), (600 + 100 + 150 + 440) / 1e6},
		"a cache read over it":         {tiered, requestEvent(60, 5, 41, 0, offPeak), (600 + 100 + 205) / 1e6},
		"no tier":                      {flat, requestEvent(60, 5, 30, 11, offPeak), (60 + 10 + 15 + 44) / 1e6},
		"over it, untimed, with peak":  {peaked, requestEvent(60, 5, 30, 11, 0), 2 * (600 + 100 + 150 + 440) / 1e6},
		"each request on its own size": {tiered, requestEvent(60, 0, 0, 0, offPeak) + requestEvent(101, 0, 0, 0, offPeak), (60 + 1010) / 1e6},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := meterUsage(strings.NewReader(tt.stream), "plan/model", func(string) (providers.Rates, bool) { return tt.card, true })
			if err != nil {
				t.Fatal(err)
			}
			if !approxEqual(got.Cost, tt.want) {
				t.Fatalf("cost = %v, want %v", got.Cost, tt.want)
			}
		})
	}
}

// TestMeterUsageKeepsEveryTierlessCardsPricing asserts each embedded card with
// no tier prices any context, however large, exactly as its time-of-use rates
// did before cards had tiers.
func TestMeterUsageKeepsEveryTierlessCardsPricing(t *testing.T) {
	compared := 0
	// A Wednesday, inside and outside the Go plan's peak hours.
	for _, at := range []time.Time{time.Date(2026, 10, 7, 7, 0, 0, 0, time.UTC), time.Date(2026, 10, 7, 23, 0, 0, 0, time.UTC)} {
		for _, model := range providers.RunModels() {
			card, ok := providers.RatesFor(model)
			if !ok || card.Above != nil {
				continue
			}
			got, err := meterUsage(strings.NewReader(requestEvent(900_000, 50_000, 900_000, 1_000, at.UnixMilli())), model, providers.RatesFor)
			if err != nil {
				t.Fatal(err)
			}
			if want := card.At(at).CostUSD(900_000, 50_000, 900_000, 1_000); got.Cost != want {
				t.Errorf("%s at %v: cost = %v, want %v", model, at, got.Cost, want)
			}
			compared++
		}
	}
	if compared == 0 {
		t.Fatal("no embedded card without a tier was compared")
	}
}

func approxEqual(a, b float64) bool { return math.Abs(a-b) < 1e-12 }

// stepFinish is one step_finish event in the runner's own shape, at timeMS
// epoch milliseconds, or untimed when zero.
func stepFinish(input, output, cacheRead int64, cost float64, timeMS int64) string {
	var e event
	e.Type = "step_finish"
	e.Part.Tokens.Input, e.Part.Tokens.Output, e.Part.Tokens.Cache.Read = input, output, cacheRead
	e.Part.Cost, e.Part.Time = cost, timeMS
	b, err := json.Marshal(e)
	if err != nil {
		panic(err)
	}
	return string(b) + "\n"
}

// TestFilterEnvMatchesAPrefixOnlyForAnUnderscoreName asserts a plain allowed
// name admits that variable alone, never one it happens to prefix.
func TestFilterEnvMatchesAPrefixOnlyForAnUnderscoreName(t *testing.T) {
	got := filterEnv([]string{"CI=true", "CI_JOB_TOKEN=t", "HOME=/h", "HOMEBREW_GITHUB_API_TOKEN=t", "LC_ALL=C"},
		[]string{"CI", "HOME", "LC_"})
	if want := []string{"CI=true", "HOME=/h", "LC_ALL=C"}; !slices.Equal(got, want) {
		t.Fatalf("filterEnv = %v, want %v", got, want)
	}
}

// TestNoHarnessIsNamedOutsideItsAdapter keeps the vendor vocabulary inside its
// adapter, so no provider or plan is named in the runner's or dispatcher's Go
// logic and a provider is swapped by a configuration edit alone (AC5).
func TestNoHarnessIsNamedOutsideItsAdapter(t *testing.T) {
	root := filepath.Join("..", "..")
	var offenders []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if name := d.Name(); name == ".git" || name == "node_modules" {
				return fs.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if harnessNameAllowed(rel) {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		lower := strings.ToLower(string(b))
		if strings.Contains(lower, "commandcode") || strings.Contains(lower, "command-code") ||
			strings.Contains(lower, "command code") || ompVocabulary.MatchString(lower) {
			offenders = append(offenders, rel)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(offenders) > 0 {
		t.Fatalf("a harness is named outside its adapter: %v", offenders)
	}
}

// ompVocabulary matches omp's names as words, so "compile" is not one.
var ompVocabulary = regexp.MustCompile(`oh-my-pi|\bomp\b`)

// harnessNameAllowed lists where a harness name may appear: its own adapter
// alone, so every provider fact elsewhere is read from configuration.
func harnessNameAllowed(rel string) bool {
	return rel == "internal/runner/harness_omp.go"
}

// TestNoRetiredModelSetIsNamed asserts no tracked file outside the vault copies
// and the historical probe results names the retired free model set, bar a
// path segment of a vendor URL such as the Go plan's endpoint.
func TestNoRetiredModelSetIsNamed(t *testing.T) {
	root := filepath.Join("..", "..")
	// Copies stamped from elsewhere are exempt: the vault's docs, the agents
	// /repo-init composes from poly-mind's stack packs, and the closed tickets
	// the sizer is measured against, quoted as they were written.
	cmd := exec.Command("git", "ls-files", "-z", "--cached", "--others", "--exclude-standard", "--", ".",
		":!docs/adr", ":!docs/tech-design-v1.md", ":!probe/results", ":!.claude/agents",
		":!internal/dispatcher/testdata/sized_tickets.json")
	cmd.Dir = root
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git ls-files: %v", err)
	}
	retired := regexp.MustCompile(`(?i:(?:^|[^/])\bz[e]n\b)`)
	var offenders []string
	for _, rel := range strings.Split(strings.TrimRight(string(out), "\x00"), "\x00") {
		b, err := os.ReadFile(filepath.Join(root, rel))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if retired.Match(b) {
			offenders = append(offenders, rel)
		}
	}
	if len(offenders) > 0 {
		t.Fatalf("the retired model set is named in: %v", offenders)
	}
}

// TestRegistrationRefusesADuplicateName asserts a harness name, or a
// conformance case, registered a second time panics rather than shadowing the
// first.
func TestRegistrationRefusesADuplicateName(t *testing.T) {
	for name, register := range map[string]func(){
		"harness": func() {
			registerHarness(harnessRegistry[0].name, harnessRegistry[0].build)
		},
		"conformance case": func() {
			for _, hc := range conformanceCases {
				addConformanceCase(hc)
				return
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatal("a duplicate registration did not panic")
				}
			}()
			register()
		})
	}
}

// TestRouterTypesOnlyAnUnreadyRefusal asserts a plan whose harnesses are all
// unready refuses as harnessNotReadyError, and a plan naming no registered
// harness does not.
func TestRouterTypesOnlyAnUnreadyRefusal(t *testing.T) {
	var notReady *harnessNotReadyError
	unready := newRouter(planOrders(map[string][]string{"plan": {"default"}}), ProfileBuild,
		fakeHarness{name: "default", ready: errors.New("no key")})
	if err := unready.Gate("plan/x"); !errors.As(err, &notReady) {
		t.Fatalf("Gate = %v, want a harnessNotReadyError", err)
	}
	unregistered := newRouter(planOrders(map[string][]string{"plan": {"missing"}}), ProfileBuild, fakeHarness{name: "default"})
	if err := unregistered.Gate("plan/x"); err == nil || errors.As(err, &notReady) {
		t.Fatalf("Gate = %v, want an untyped refusal", err)
	}
}

// TestEveryRegisteredHarnessDeclaresItsLicence asserts every adapter records one
// of the two licences, so a harness added without one is caught here rather than
// reaching selection as a licence nothing admits.
func TestEveryRegisteredHarnessDeclaresItsLicence(t *testing.T) {
	if len(harnessRegistry) == 0 {
		t.Fatal("no harness is registered")
	}
	for _, h := range Harnesses(func(string) string { return "" }) {
		switch h.Licence() {
		case LicenceOpenSource, LicenceProprietary:
		default:
			t.Errorf("harness %s declares licence %q, want %q or %q", h.Name(), h.Licence(), LicenceOpenSource, LicenceProprietary)
		}
	}
}
