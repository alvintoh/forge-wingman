package providers

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/alvintoh/forge-wingman/internal/money"
)

//go:embed providers.json
var configJSON []byte

// Window is one of a provider's own rolling allowance ceilings, as its plan
// states it: the settled cost of runs that ended within Period must not exceed
// Limit.
type Window struct {
	Name   string
	Period time.Duration
	Limit  money.Micros
}

// monthlyPeriod is the window a plan's per-model cap is stated over, matching
// the plan-wide monthly window's own convention: one month, rolling.
const monthlyPeriod = 720 * time.Hour

// HarnessOrder is the harnesses a plan runs through, in selection order: the
// default first, then the ordered fallbacks the router moves to when the one
// before is not registered or not ready.
type HarnessOrder struct {
	Default   string
	Fallbacks []string
}

// Rates is a plan's price for one model, in US dollars per million tokens, by
// token class: the plan's rate card. The runner meters a run from it, so a
// harness whose own cost figure is absent or wrong is still priced (FR-22).
type Rates struct {
	Input      float64
	Output     float64
	CacheRead  float64
	CacheWrite float64
	// Peak is the card's time-of-use surcharge; nil for a card priced the same at every hour.
	Peak *Peak
	// Above is the card's long-context price; nil for a card priced the same at every context size.
	Above *ContextTier
}

// ContextTier is the price of a request whose context is over ContextTokens, in
// US dollars per million tokens, by token class. A request's context is its
// input, cache reads and cache writes together, so a vendor that counts fewer of
// them toward its threshold is over-metered rather than under.
type ContextTier struct {
	ContextTokens int64
	Input         float64
	Output        float64
	CacheRead     float64
	CacheWrite    float64
}

// ForContext returns the rates for one request of context tokens: the tier's,
// with the card's peak, when the card has one and context is over its
// threshold, and the card's own otherwise.
func (r Rates) ForContext(context int64) Rates {
	if r.Above == nil || context <= r.Above.ContextTokens {
		return r
	}
	a := r.Above
	return Rates{Input: a.Input, Output: a.Output, CacheRead: a.CacheRead, CacheWrite: a.CacheWrite, Peak: r.Peak}
}

// Peak is a time-of-use surcharge: Monday to Friday, inside any of Hours (UTC),
// every rate is multiplied by Multiplier. A vendor's off-peak public holidays are
// not modelled, so they meter at peak, never under.
type Peak struct {
	Multiplier float64
	Hours      []HourRange
}

// HourRange is the hours [From, To) of a UTC day.
type HourRange struct {
	From int `json:"from"`
	To   int `json:"to"`
}

// At returns the rates in force at t: the card's own, multiplied when t falls
// inside a peak window. A zero t, a step whose time is unknown, prices at peak,
// so a window is over-metered rather than under.
func (r Rates) At(t time.Time) Rates {
	flat := Rates{Input: r.Input, Output: r.Output, CacheRead: r.CacheRead, CacheWrite: r.CacheWrite}
	if r.Peak == nil || (!t.IsZero() && !r.Peak.Covers(t)) {
		return flat
	}
	m := r.Peak.Multiplier
	return Rates{Input: flat.Input * m, Output: flat.Output * m, CacheRead: flat.CacheRead * m, CacheWrite: flat.CacheWrite * m}
}

// Covers reports whether t falls inside one of the peak windows.
func (p Peak) Covers(t time.Time) bool {
	_, ok := p.windowAt(t)
	return ok
}

// windowAt returns the peak window covering t, and whether one does.
func (p Peak) windowAt(t time.Time) (HourRange, bool) {
	t = t.UTC()
	if wd := t.Weekday(); wd == time.Saturday || wd == time.Sunday {
		return HourRange{}, false
	}
	h := t.Hour()
	for _, w := range p.Hours {
		if h >= w.From && h < w.To {
			return w, true
		}
	}
	return HourRange{}, false
}

// WindowEnd returns the end of the last peak window the span of length d from
// from touches, and whether any part of the span falls in one; a negative
// duration counts as zero. The windows are whole hours, so walking the hours
// the span touches finds each one it crosses and the span's own end, and the
// end is the instant that last window closes.
func (p Peak) WindowEnd(from time.Time, d time.Duration) (time.Time, bool) {
	if from.IsZero() {
		return time.Time{}, false
	}
	if d < 0 {
		d = 0
	}
	end := from.Add(d)
	var last time.Time
	found := false
	for at := from.Truncate(time.Hour); !at.After(end); at = at.Add(time.Hour) {
		w, ok := p.windowAt(at)
		if !ok {
			continue
		}
		u := at.UTC()
		found = true
		last = time.Date(u.Year(), u.Month(), u.Day(), w.To, 0, 0, 0, time.UTC)
	}
	return last, found
}

// Spans reports whether any part of the span of length d from from falls in one
// of the peak windows; a zero from, an unknown time, spans peak, and a
// negative duration counts as zero. The windows are whole hours, so walking the
// hours the span touches is exact, and a span ending on the first instant of a
// window touches it.
func (p Peak) Spans(from time.Time, d time.Duration) bool {
	if from.IsZero() {
		return true
	}
	_, ok := p.WindowEnd(from, d)
	return ok
}

// CostUSD is the USD cost of a usage of tokens at these rates.
func (r Rates) CostUSD(input, output, cacheRead, cacheWrite int64) float64 {
	return (float64(input)*r.Input + float64(output)*r.Output +
		float64(cacheRead)*r.CacheRead + float64(cacheWrite)*r.CacheWrite) / 1_000_000
}

// Provider is one vendor plan the runner is configured to use, as
// providers.json describes it: where the plan's OpenAI-compatible API is, the
// secret holding its key, its own rolling allowance windows, the monthly cap it
// sets per model, and the harnesses allowed to run on it.
type Provider struct {
	// BaseURL is the plan's OpenAI-compatible API base.
	BaseURL string
	// KeySecret names the secret holding the plan's API key.
	KeySecret string
	// Windows are the plan-wide rolling allowance ceilings.
	Windows []Window
	// ModelCaps are the plan's own monthly ceilings, keyed by the full model id
	// a run names. A model absent here has no cap of its own and is bounded by
	// Windows alone.
	ModelCaps map[string]money.Micros
	// OutputCaps are the plan's own per-model output-token ceilings, keyed by the
	// full model id a run names. A model absent here is asked for with the
	// harness's own default, which some APIs reject outright.
	OutputCaps map[string]int
	// Harnesses is the plan's harness order: the default first, then its
	// ordered fallbacks.
	Harnesses HarnessOrder
	// Rates is the plan's rate card, keyed by the full model id a run names,
	// in USD per million tokens. A model absent here keeps the harness's own
	// cost figure.
	Rates map[string]Rates
	// LastResort is the plan's own free tier, empty for a plan without one.
	LastResort LastResort
	// Models are the models a run moved onto this plan starts on, empty for a
	// plan no run is moved onto.
	Models Models
	// Escalation is the plan's model tiers, cheapest first: the tier a build
	// that failed its own verification names for the owner to choose next.
	// Empty for a plan with no ladder.
	Escalation []string
}

// Models are the models a run on a plan starts on, every one of the plan's own.
type Models struct {
	Build  string
	Review string
	Plan   []string
}

// LastResort is a plan's free models, in the order a run falls through them
// once every paid ceiling refuses it.
type LastResort struct {
	Models []string
	// MeasuredOn is the yyyy-mm-dd date the order was measured, or unmeasuredOn.
	MeasuredOn string
	// SmokeRuns is the plan-smoke run id recorded for each free model, keyed by
	// the model's full id. A free id without one is not configured
	// (CheckFreeIDs).
	SmokeRuns map[string]int64
}

const unmeasuredOn = "unmeasured"

// freeOnly reports whether the plan serves nothing but its free tier: no
// windows or caps, and every model it prices on the last-resort list.
func (p Provider) freeOnly() bool {
	if len(p.LastResort.Models) == 0 || len(p.Windows) > 0 || len(p.ModelCaps) > 0 {
		return false
	}
	for model := range p.Rates {
		if !slices.Contains(p.LastResort.Models, model) {
			return false
		}
	}
	return true
}

// Config is the runner's provider configuration: the vendor facts that are
// configuration rather than code, so a provider is added or replaced by editing
// configuration, never the Go.
type Config struct {
	// CashLimit is NFR-1's ceiling on provider cost, checked instead of a
	// windowed provider's own windows for a per-token one.
	CashLimit money.Micros
	// RunnerFreeMinutes is NFR-1's free GitHub Actions minutes on a private target.
	RunnerFreeMinutes int64
	// AllowanceMarkers and AvailabilityMarkers are the phrases a failed run's
	// stderr may carry when a provider's own allowance is exhausted and when
	// the requested model is unavailable. Each allowance phrase states its
	// confirmation, or names itself unconfirmed. AvailabilityMarkers remain
	// UNVERIFIED against a live outage: no probe has confirmed a provider's
	// wording.
	AllowanceMarkers    []AllowanceMarker
	AvailabilityMarkers []string
	// SettingMarkers are the phrases a provider refuses a model with until the
	// owner changes one of the plan's own settings.
	SettingMarkers []SettingMarker
	// Providers maps each configured provider name to its plan facts.
	Providers map[string]Provider
	// LastResortPlans are the plans' free tiers, in the order the owner is
	// offered them. Empty for a configuration that names none.
	LastResortPlans []string
	// PaidPlans are the paid plans in the owner's order, the default model's
	// first: runs start there, and a later plan holds only a run whose ticket
	// named its model. Empty for a configuration whose one paid plan is the
	// default model's.
	PaidPlans []string
}

// allowanceUnconfirmed names an allowance phrase no live exhaustion has shown
// yet, so a marker entry always states its confirmation.
const allowanceUnconfirmed = "unconfirmed"

// AllowanceMarker is one phrase a provider's exhausted-allowance message
// carries, and the confirmation for it.
type AllowanceMarker struct {
	// Marker is the phrase, matched case-insensitively.
	Marker string `json:"marker"`
	// Confirmation is allowanceUnconfirmed until a live exhausted-allowance
	// message confirms the phrase, then that message with the provider and date.
	// Every marker providers.json ships is unconfirmed: no live exhaustion has
	// been recorded yet.
	Confirmation string `json:"confirmation"`
}

// allowanceMarkerDoc is an allowance marker as providers.json writes it: its
// phrase, and a confirmation the document must always state.
type allowanceMarkerDoc struct {
	Marker       string  `json:"marker"`
	Confirmation *string `json:"confirmation"`
}

// SettingMarker is a provider's refusal phrase, matched case-insensitively on
// that provider's failures alone, and the plan setting the owner changes to
// lift it.
type SettingMarker struct {
	Provider string `json:"provider"`
	Marker   string `json:"marker"`
	Setting  string `json:"setting"`
}

// configDoc is configJSON's own shape; the parsed Config is the converted one.
type configDoc struct {
	CashLimitUSD        float64                `json:"cash_limit_usd"`
	RunnerFreeMinutes   int64                  `json:"runner_free_minutes"`
	LastResortPlans     []string               `json:"last_resort_plans"`
	PaidPlans           []string               `json:"paid_plans"`
	AllowanceMarkers    []allowanceMarkerDoc   `json:"allowance_markers"`
	AvailabilityMarkers []string               `json:"availability_markers"`
	SettingMarkers      []SettingMarker        `json:"setting_markers"`
	Providers           map[string]providerDoc `json:"providers"`
}

type providerDoc struct {
	BaseURL    string              `json:"base_url"`
	KeySecret  string              `json:"key_secret"`
	Windows    []windowDoc         `json:"windows"`
	ModelCaps  map[string]float64  `json:"model_caps"`
	OutputCaps map[string]int      `json:"output_caps"`
	Harnesses  harnessDoc          `json:"harnesses"`
	Rates      map[string]ratesDoc `json:"rates"`
	LastResort *lastResortDoc      `json:"last_resort"`
	Models     *modelsDoc          `json:"models"`
	Escalation []string            `json:"escalation"`
}

type modelsDoc struct {
	Build  string   `json:"build"`
	Review string   `json:"review"`
	Plan   []string `json:"plan"`
}

type lastResortDoc struct {
	Models     []string         `json:"models"`
	MeasuredOn string           `json:"measured_on"`
	SmokeRuns  map[string]int64 `json:"smoke_runs"`
}

// harnessDoc is a plan's harness order as providers.json writes it: the default
// harness, then the ordered fallbacks.
type harnessDoc struct {
	Default   string   `json:"default"`
	Fallbacks []string `json:"fallbacks"`
}

// ratesDoc is one model's rate card as providers.json writes it: US dollars per
// million tokens, by token class.
type ratesDoc struct {
	Input      float64  `json:"input_usd_per_mtok"`
	Output     float64  `json:"output_usd_per_mtok"`
	CacheRead  float64  `json:"cache_read_usd_per_mtok"`
	CacheWrite float64  `json:"cache_write_usd_per_mtok"`
	Peak       *peakDoc `json:"peak"`
	Above      *tierDoc `json:"above"`
}

// tierDoc is a rate card's long-context price as providers.json writes it: the
// context-token threshold and the four rates above it. The rates are pointers,
// so one left out is rejected rather than read as free.
type tierDoc struct {
	ContextTokens int64    `json:"context_tokens"`
	Input         *float64 `json:"input_usd_per_mtok"`
	Output        *float64 `json:"output_usd_per_mtok"`
	CacheRead     *float64 `json:"cache_read_usd_per_mtok"`
	CacheWrite    *float64 `json:"cache_write_usd_per_mtok"`
}

// peakDoc is a rate card's surcharge as providers.json writes it: the
// multiplier, and the weekday UTC hour ranges it applies in, each [from, to).
type peakDoc struct {
	Multiplier      float64        `json:"multiplier"`
	WeekdayUTCHours []hourRangeDoc `json:"weekday_utc_hours"`
}

type hourRangeDoc struct {
	From int `json:"from"`
	To   int `json:"to"`
}

// rates converts a rate card from its document shape, refusing a tier that
// leaves a rate out.
func (d ratesDoc) rates() (Rates, error) {
	r := Rates{Input: d.Input, Output: d.Output, CacheRead: d.CacheRead, CacheWrite: d.CacheWrite}
	if d.Peak != nil {
		r.Peak = &Peak{Multiplier: d.Peak.Multiplier}
		for _, h := range d.Peak.WeekdayUTCHours {
			r.Peak.Hours = append(r.Peak.Hours, HourRange(h))
		}
	}
	if a := d.Above; a != nil {
		if a.Input == nil || a.Output == nil || a.CacheRead == nil || a.CacheWrite == nil {
			return Rates{}, errors.New("above tier leaves a rate out")
		}
		r.Above = &ContextTier{ContextTokens: a.ContextTokens, Input: *a.Input, Output: *a.Output,
			CacheRead: *a.CacheRead, CacheWrite: *a.CacheWrite}
	}
	return r, nil
}

type windowDoc struct {
	Name     string  `json:"name"`
	Hours    float64 `json:"hours"`
	LimitUSD float64 `json:"limit_usd"`
}

var embeddedConfig = mustParseConfig(configJSON)

// parseConfig decodes and validates a providers.json document, converting
// every dollar figure to Micros and every window length to a Duration.
//
// Unknown fields are rejected, since the file is this repository's own contract.
func parseConfig(b []byte) (Config, error) {
	var doc configDoc
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil {
		return Config{}, fmt.Errorf("decoding providers: %w", err)
	}
	cfg := Config{
		CashLimit:           money.FromUSD(doc.CashLimitUSD),
		RunnerFreeMinutes:   doc.RunnerFreeMinutes,
		LastResortPlans:     doc.LastResortPlans,
		PaidPlans:           doc.PaidPlans,
		AvailabilityMarkers: doc.AvailabilityMarkers,
		SettingMarkers:      doc.SettingMarkers,
		Providers:           make(map[string]Provider, len(doc.Providers)),
	}
	for _, m := range doc.AllowanceMarkers {
		if m.Confirmation == nil {
			return Config{}, fmt.Errorf("allowance marker %q does not name its confirmation", m.Marker)
		}
		cfg.AllowanceMarkers = append(cfg.AllowanceMarkers, AllowanceMarker{Marker: m.Marker, Confirmation: *m.Confirmation})
	}
	for name, p := range doc.Providers {
		provider := Provider{
			BaseURL:    p.BaseURL,
			KeySecret:  p.KeySecret,
			Harnesses:  HarnessOrder{Default: p.Harnesses.Default, Fallbacks: p.Harnesses.Fallbacks},
			Escalation: p.Escalation,
		}
		for _, w := range p.Windows {
			provider.Windows = append(provider.Windows, Window{
				Name:   w.Name,
				Period: time.Duration(w.Hours * float64(time.Hour)),
				Limit:  money.FromUSD(w.LimitUSD),
			})
		}
		if len(p.ModelCaps) > 0 {
			provider.ModelCaps = make(map[string]money.Micros, len(p.ModelCaps))
			for model, limitUSD := range p.ModelCaps {
				provider.ModelCaps[model] = money.FromUSD(limitUSD)
			}
		}
		if len(p.OutputCaps) > 0 {
			provider.OutputCaps = make(map[string]int, len(p.OutputCaps))
			for model, maxTokens := range p.OutputCaps {
				provider.OutputCaps[model] = maxTokens
			}
		}
		if len(p.Rates) > 0 {
			provider.Rates = make(map[string]Rates, len(p.Rates))
			for model, r := range p.Rates {
				rates, err := r.rates()
				if err != nil {
					return Config{}, fmt.Errorf("provider %s model %s: %w", name, model, err)
				}
				provider.Rates[model] = rates
			}
		}
		if p.LastResort != nil {
			provider.LastResort = LastResort{Models: p.LastResort.Models, MeasuredOn: p.LastResort.MeasuredOn, SmokeRuns: p.LastResort.SmokeRuns}
			if provider.LastResort.Models == nil {
				provider.LastResort.Models = []string{}
			}
		}
		if p.Models != nil {
			provider.Models = Models{Build: p.Models.Build, Review: p.Models.Review, Plan: p.Models.Plan}
		}
		cfg.Providers[name] = provider
	}
	if err := cfg.validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func mustParseConfig(b []byte) Config {
	cfg, err := parseConfig(b)
	if err != nil {
		panic(err)
	}
	return cfg
}

func (c Config) validate() error {
	if c.CashLimit <= 0 {
		return errors.New("cash limit is not a positive amount")
	}
	if c.RunnerFreeMinutes < 0 {
		return errors.New("runner free minutes is negative")
	}
	if len(c.Providers) == 0 {
		return errors.New("no provider is configured")
	}
	for _, m := range c.AllowanceMarkers {
		switch {
		case strings.TrimSpace(m.Marker) == "":
			return errors.New("an allowance marker names no phrase")
		case m.Marker != strings.ToLower(m.Marker):
			return fmt.Errorf("allowance marker %q is not lower case, so it would never match", m.Marker)
		case strings.TrimSpace(m.Confirmation) == "":
			return fmt.Errorf("allowance marker %q names no confirmation", m.Marker)
		case m.Confirmation != allowanceUnconfirmed &&
			!strings.Contains(strings.ToLower(m.Confirmation), strings.ToLower(m.Marker)):
			return fmt.Errorf("allowance marker %q is confirmed by %q, which does not carry it", m.Marker, m.Confirmation)
		}
	}
	for _, m := range c.SettingMarkers {
		if strings.TrimSpace(m.Marker) == "" || strings.TrimSpace(m.Setting) == "" {
			return fmt.Errorf("setting marker %q names no phrase or no setting", m.Marker)
		}
		if _, ok := c.Providers[m.Provider]; !ok {
			return fmt.Errorf("setting marker %q names provider %q, which is not configured", m.Marker, m.Provider)
		}
	}
	paid := false
	for name, p := range c.Providers {
		paid = paid || !p.freeOnly()
		if name == "" {
			return errors.New("a provider has an empty name")
		}
		if err := checkURL(p.BaseURL); err != nil {
			return fmt.Errorf("provider %s base URL: %w", name, err)
		}
		if p.KeySecret == "" {
			return fmt.Errorf("provider %s has no key secret", name)
		}
		if err := checkHarnessOrder(name, p.Harnesses); err != nil {
			return err
		}
		for _, w := range p.Windows {
			switch {
			case w.Name == "":
				return fmt.Errorf("provider %s has a window with no name", name)
			case w.Period <= 0:
				return fmt.Errorf("provider %s window %s has no period", name, w.Name)
			case w.Limit <= 0:
				return fmt.Errorf("provider %s window %s has no limit", name, w.Name)
			}
		}
		for model, limit := range p.ModelCaps {
			switch {
			case !isPlanModel(name, model):
				return fmt.Errorf("provider %s has a model cap for %q, not a %s model", name, model, name)
			case limit <= 0:
				return fmt.Errorf("provider %s model %s cap has no limit", name, model)
			}
		}
		if err := c.checkLastResort(name, p); err != nil {
			return err
		}
		if err := checkEscalation(name, p); err != nil {
			return err
		}
		for model, r := range p.Rates {
			if err := validateRates(name, model, r, slices.Contains(p.LastResort.Models, model)); err != nil {
				return err
			}
		}
	}
	if !paid {
		return errors.New("every provider is free-only")
	}
	seen := map[string]bool{}
	for _, plan := range c.LastResortPlans {
		switch {
		case plan == "":
			return errors.New("the last-resort order names an empty plan")
		case seen[plan]:
			return fmt.Errorf("the last-resort order names %s twice", plan)
		}
		seen[plan] = true
		p, ok := c.Providers[plan]
		if !ok {
			return fmt.Errorf("the last-resort order names %s, which is not configured", plan)
		}
		if len(p.LastResort.Models) == 0 {
			return fmt.Errorf("the last-resort order names %s, which has no free tier", plan)
		}
	}
	return c.checkPaidPlans()
}

// checkPaidPlans reports whether the paid-plan order is usable: each plan named
// once, configured, paid, and carrying the models a run moved onto it starts on.
func (c Config) checkPaidPlans() error {
	seen := map[string]bool{}
	for _, plan := range c.PaidPlans {
		switch {
		case plan == "":
			return errors.New("the paid-plan order names an empty plan")
		case seen[plan]:
			return fmt.Errorf("the paid-plan order names %s twice", plan)
		}
		seen[plan] = true
		p, ok := c.Providers[plan]
		switch {
		case !ok:
			return fmt.Errorf("the paid-plan order names %s, which is not configured", plan)
		case p.freeOnly():
			return fmt.Errorf("the paid-plan order names %s, which is free-only", plan)
		}
		if err := checkPaidModels(plan, p.Models); err != nil {
			return err
		}
	}
	return nil
}

// checkPaidModels reports whether a paid plan's models are usable: a build model, a
// different review model and one or more distinct plan models, all the plan's own.
func checkPaidModels(provider string, m Models) error {
	if m.Build == "" || m.Review == "" || len(m.Plan) == 0 {
		return fmt.Errorf("paid plan %s needs a build model, a review model and a plan model", provider)
	}
	if m.Build == m.Review {
		return fmt.Errorf("paid plan %s reviews with its build model %s", provider, m.Build)
	}
	seen := map[string]bool{}
	for _, model := range append([]string{m.Build, m.Review}, m.Plan...) {
		if !isPlanModel(provider, model) {
			return fmt.Errorf("paid plan %s has a model %q, not a %s model", provider, model, provider)
		}
	}
	for _, model := range m.Plan {
		if seen[model] {
			return fmt.Errorf("paid plan %s lists plan model %s twice", provider, model)
		}
		seen[model] = true
	}
	return nil
}

// checkEscalation reports whether a plan's ladder is usable: when present, two
// or more distinct tiers, each a model the plan admits — its own, on its rate
// card, and not on its free tier, which leaves it priced above $0.
func checkEscalation(provider string, p Provider) error {
	if p.Escalation == nil {
		return nil
	}
	if len(p.Escalation) < 2 {
		return fmt.Errorf("provider %s has an escalation ladder of fewer than two tiers", provider)
	}
	seen := map[string]bool{}
	for _, model := range p.Escalation {
		_, priced := p.Rates[model]
		switch {
		case !isPlanModel(provider, model):
			return fmt.Errorf("provider %s has an escalation tier %q, not a %s model", provider, model, provider)
		case seen[model]:
			return fmt.Errorf("provider %s lists escalation tier %s twice", provider, model)
		case slices.Contains(p.LastResort.Models, model):
			return fmt.Errorf("provider %s escalation tier %s is a last-resort model", provider, model)
		case !priced:
			return fmt.Errorf("provider %s escalation tier %s has no rate", provider, model)
		}
		seen[model] = true
	}
	return nil
}

// checkLastResort reports whether a plan's free tier is usable: when present,
// one or more distinct models of the plan's own, each priced $0 and none
// carrying a model cap, a measured date or unmeasuredOn, a recorded smoke run
// for every free id it names, and a smoke run only for a model on the rung.
func (c Config) checkLastResort(provider string, p Provider) error {
	lr := p.LastResort
	if lr.Models == nil {
		return nil
	}
	if len(lr.Models) == 0 {
		return fmt.Errorf("provider %s has a last resort with no models", provider)
	}
	if _, err := time.Parse(dateLayout, lr.MeasuredOn); err != nil && lr.MeasuredOn != unmeasuredOn {
		return fmt.Errorf("provider %s last resort measured_on %q is not a yyyy-mm-dd date or %q", provider, lr.MeasuredOn, unmeasuredOn)
	}
	if len(lr.Models) >= 2 && lr.MeasuredOn == unmeasuredOn {
		return fmt.Errorf("provider %s last resort of %d models needs a measured_on date: its order is the decision", provider, len(lr.Models))
	}
	for model, run := range lr.SmokeRuns {
		switch {
		case !slices.Contains(lr.Models, model):
			return fmt.Errorf("provider %s records a smoke run for %s, not a last-resort model", provider, model)
		case run <= 0:
			return fmt.Errorf("provider %s last-resort model %s has a smoke run that is not a run id", provider, model)
		}
	}
	seen := map[string]bool{}
	for _, model := range lr.Models {
		_, capped := p.ModelCaps[model]
		_, priced := p.Rates[model]
		switch {
		case !isPlanModel(provider, model):
			return fmt.Errorf("provider %s has a last-resort model %q, not a %s model", provider, model, provider)
		case seen[model]:
			return fmt.Errorf("provider %s lists last-resort model %s twice", provider, model)
		case capped:
			return fmt.Errorf("provider %s last-resort model %s has a model cap", provider, model)
		case !priced:
			return fmt.Errorf("provider %s last-resort model %s is not priced $0", provider, model)
		}
		seen[model] = true
	}
	if err := c.checkFreeIDs(lr.Models); err != nil {
		return fmt.Errorf("provider %s: %w", provider, err)
	}
	return nil
}

// CheckFreeIDs reports whether every free id among models records the run of
// the plan-smoke dispatch that proved it serves a run: a vendor's listing names
// a free id whether or not it can serve one, so the smoke is what decides.
// ModelSet.Validate reads it for models.json's models; providers.json's own
// validation reads the same rule for each plan's free rung.
//
// A free id is a model whose own name carries a vendor's free marker, or one a
// plan that bills runs at $0 on its free rung — a free alternative to a model
// the plan charges for. A free-only plan's models are its whole inventory
// rather than a rung to fall to, so they are not free ids.
func CheckFreeIDs(models []string) error { return embeddedConfig.checkFreeIDs(models) }

// checkFreeIDs is CheckFreeIDs against c, so a configuration is checked against
// itself rather than against the embedded one while it is still being built.
func (c Config) checkFreeIDs(models []string) error {
	for _, model := range models {
		if c.freeID(model) && c.freeSmokeRun(model) == 0 {
			return fmt.Errorf("free model %s has no recorded plan-smoke run", model)
		}
	}
	return nil
}

// freeID reports whether model is a free id c requires a smoke run for.
func (c Config) freeID(model string) bool {
	if hasFreeMarker(model) {
		return true
	}
	p, ok := c.Providers[planOf(model)]
	return ok && !p.freeOnly() && slices.Contains(p.LastResort.Models, model)
}

// freeSmokeRun is the plan-smoke run id c records for model, 0 when none is.
func (c Config) freeSmokeRun(model string) int64 {
	return c.Providers[planOf(model)].LastResort.SmokeRuns[model]
}

// hasFreeMarker reports whether model's own name marks it free: the ":free"
// suffix a vendor's listing uses, or the "-free" a model name carries.
func hasFreeMarker(model string) bool {
	return strings.HasSuffix(model, ":free") || strings.HasSuffix(model, "-free")
}

// planOf is the plan prefix of model, empty for an id carrying no prefix.
func planOf(model string) string {
	plan, _, _ := strings.Cut(model, "/")
	return plan
}

// checkPeak reports whether a surcharge is usable: a multiplier of at least 1
// and one or more non-empty hour ranges within a day.
func checkPeak(p *Peak) error {
	if p == nil {
		return nil
	}
	if !(p.Multiplier >= 1) || math.IsInf(p.Multiplier, 0) {
		return fmt.Errorf("multiplier %v is below 1 or not a number", p.Multiplier)
	}
	if len(p.Hours) == 0 {
		return errors.New("no hours")
	}
	for _, h := range p.Hours {
		if h.From < 0 || h.To > 24 || h.From >= h.To {
			return fmt.Errorf("hours %d-%d are not a range within a day", h.From, h.To)
		}
	}
	return nil
}

// checkTier reports whether a long-context tier is usable: a positive threshold
// and no negative rate.
func checkTier(a *ContextTier) error {
	switch {
	case a == nil:
		return nil
	case a.ContextTokens <= 0:
		return fmt.Errorf("threshold %d is not a positive token count", a.ContextTokens)
	case !finite(a.Input, a.Output, a.CacheRead, a.CacheWrite):
		return errors.New("a rate is not a number")
	case min(a.Input, a.Output, a.CacheRead, a.CacheWrite) < 0:
		return errors.New("a rate is negative")
	}
	return nil
}

// Reasons a rate card is refused, each a stable kebab token the catalogue's log
// line carries.
const (
	reasonPlanMismatch     = "plan-mismatch"
	reasonNonFinite        = "non-finite-rate"
	reasonNegative         = "negative-rate"
	reasonFreePriced       = "free-model-priced"
	reasonNoRate           = "no-rate"
	reasonBadPeak          = "bad-peak"
	reasonBadTier          = "bad-tier"
	reasonMissingRate      = "missing-rate"
	reasonIDMismatch       = "id-mismatch"
	reasonTierModelMissing = "tier-model-missing"
	reasonUndecodable      = "undecodable"
	reasonUnknownPlan      = "unknown-plan"
	reasonNoModel          = "no-model"
	reasonIncompleteTier   = "incomplete-tier"
)

// rateFault is why a rate card is refused: Reason is a stable token for a log
// aggregator, and the message names the plan and model.
type rateFault struct {
	Reason string
	msg    string
}

func (f *rateFault) Error() string { return f.msg }

func faultf(reason, format string, args ...any) error {
	return &rateFault{Reason: reason, msg: fmt.Sprintf(format, args...)}
}

// finite reports whether every value is a real number, which a comparison with
// zero cannot show: NaN is neither below nor above it.
func finite(vs ...float64) bool {
	for _, v := range vs {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return false
		}
	}
	return true
}

// validateRates reports whether a rate card is usable for model under plan: the
// model carries the plan's prefix, no rate is negative or not a number, a free
// model is priced $0 and any other has a rate, and a surcharge and a tier are
// well formed. The embedded file and every catalogue document are judged by it.
func validateRates(plan, model string, r Rates, free bool) error {
	switch {
	case !isPlanModel(plan, model):
		return faultf(reasonPlanMismatch, "provider %s has rates for %q, not a %s model", plan, model, plan)
	case !finite(r.Input, r.Output, r.CacheRead, r.CacheWrite):
		return faultf(reasonNonFinite, "provider %s model %s has a rate that is not a number", plan, model)
	case min(r.Input, r.Output, r.CacheRead, r.CacheWrite) < 0:
		return faultf(reasonNegative, "provider %s model %s has a negative rate", plan, model)
	case free && (r.Peak != nil || r.Above != nil || max(r.Input, r.Output, r.CacheRead, r.CacheWrite) > 0):
		return faultf(reasonFreePriced, "provider %s last-resort model %s is not priced $0", plan, model)
	case !free && max(r.Input, r.Output, r.CacheRead, r.CacheWrite) == 0:
		return faultf(reasonNoRate, "provider %s model %s has no rate", plan, model)
	}
	if err := checkPeak(r.Peak); err != nil {
		return faultf(reasonBadPeak, "provider %s model %s peak: %v", plan, model, err)
	}
	if err := checkTier(r.Above); err != nil {
		return faultf(reasonBadTier, "provider %s model %s above tier: %v", plan, model, err)
	}
	return nil
}

// CheckDiscoveredRates reports whether rates a vendor listed for model are
// usable as a stored card, by the rules every stored document is judged by.
func CheckDiscoveredRates(model string, r Rates) error {
	return validateRates(planOf(model), model, r, false)
}

// isPlanModel reports whether model is a full model id under plan: the plan's
// prefix followed by a non-empty model name.
func isPlanModel(plan, model string) bool {
	rest, ok := strings.CutPrefix(model, plan+"/")
	return ok && rest != ""
}

// checkHarnessOrder reports whether a plan's harness order is usable: a default
// plus fallbacks, each named, and no harness listed twice.
func checkHarnessOrder(provider string, order HarnessOrder) error {
	switch {
	case order.Default == "" && len(order.Fallbacks) == 0:
		return fmt.Errorf("provider %s allows no harness", provider)
	case strings.TrimSpace(order.Default) == "":
		return fmt.Errorf("provider %s has fallback harnesses but no default", provider)
	}
	seen := map[string]bool{order.Default: true}
	for _, h := range order.Fallbacks {
		switch {
		case strings.TrimSpace(h) == "":
			return fmt.Errorf("provider %s has a harness with no name", provider)
		case seen[h]:
			return fmt.Errorf("provider %s lists harness %s twice", provider, h)
		}
		seen[h] = true
	}
	return nil
}

// Harnesses is a plan's harness order: the default harness first, then its
// ordered fallbacks. Empty for a plan that is not configured.
func Harnesses(plan string) []string {
	order := embeddedConfig.Providers[plan].Harnesses
	if order.Default == "" {
		return nil
	}
	return append([]string{order.Default}, order.Fallbacks...)
}

// KeySecret names the secret holding the plan's API key, empty for a plan that is not configured.
func KeySecret(plan string) string { return embeddedConfig.Providers[plan].KeySecret }

// BaseURL is the plan's OpenAI-compatible API base, empty for a plan that is not configured.
func BaseURL(plan string) string { return embeddedConfig.Providers[plan].BaseURL }

// RatesFor returns the plan's rate card for model, and whether the plan prices
// it. A model the plan does not price keeps the harness's own cost figure.
func RatesFor(model string) (Rates, bool) { return live.Load().RatesFor(model) }

// RatesVersion identifies the prices every plan's rate cards set: a digest of
// the prices alone, so a price change gives a new version and an edit to
// anything else in providers.json, or a new field on Rates, does not.
func RatesVersion() string { return live.Load().Version() }

// priceDigest is one model's prices as the rates version hashes them. Its tags
// fix the encoding, so a field added to Rates moves the version only once it
// is projected here.
type priceDigest struct {
	Plan           string      `json:"plan"`
	Model          string      `json:"model"`
	Input          float64     `json:"input"`
	Output         float64     `json:"output"`
	CacheRead      float64     `json:"cache_read"`
	CacheWrite     float64     `json:"cache_write"`
	PeakMultiplier float64     `json:"peak_multiplier,omitempty"`
	PeakHours      [][2]int    `json:"peak_hours,omitempty"`
	Above          *tierDigest `json:"above,omitempty"`
}

// tierDigest is a card's long-context prices as the rates version hashes them.
type tierDigest struct {
	ContextTokens int64   `json:"context_tokens"`
	Input         float64 `json:"input"`
	Output        float64 `json:"output"`
	CacheRead     float64 `json:"cache_read"`
	CacheWrite    float64 `json:"cache_write"`
}

// ratesVersion is the rates version of cfg's own rate cards.
func ratesVersion(cfg Config) string { return catalogueOf(cfg).Version() }

// digestRates is "sha256:" and the first 12 hex digits of the SHA-256 of the
// prices, listed by plan then model so the digest does not depend on map order.
func digestRates(rates map[string]Rates) string {
	byPlan := map[string][]string{}
	for model := range rates {
		plan := planOf(model)
		byPlan[plan] = append(byPlan[plan], model)
	}
	var prices []priceDigest
	for _, plan := range slices.Sorted(maps.Keys(byPlan)) {
		for _, model := range slices.Sorted(slices.Values(byPlan[plan])) {
			r := rates[model]
			d := priceDigest{Plan: plan, Model: model, Input: r.Input, Output: r.Output, CacheRead: r.CacheRead, CacheWrite: r.CacheWrite}
			if r.Peak != nil {
				d.PeakMultiplier = r.Peak.Multiplier
				for _, h := range r.Peak.Hours {
					d.PeakHours = append(d.PeakHours, [2]int{h.From, h.To})
				}
			}
			if a := r.Above; a != nil {
				d.Above = &tierDigest{ContextTokens: a.ContextTokens, Input: a.Input, Output: a.Output, CacheRead: a.CacheRead, CacheWrite: a.CacheWrite}
			}
			prices = append(prices, d)
		}
	}
	b, err := json.Marshal(prices)
	if err != nil {
		panic(fmt.Sprintf("encoding the prices: %v", err))
	}
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:6])
}

// ratesFor returns cfg's rate card for model: the plan the model's provider
// prefix names holds it, keyed by the full model id.
func ratesFor(cfg Config, model string) (Rates, bool) {
	plan, _, _ := strings.Cut(model, "/")
	rates, ok := cfg.Providers[plan].Rates[model]
	return rates, ok
}

// Windows are a provider's own rolling allowance ceilings, in the order the plan
// states them; empty for a provider configured without any, whose cost is then
// checked against CashLimit.
func Windows(provider string) []Window {
	return slices.Clone(embeddedConfig.Providers[provider].Windows)
}

// ModelCaps are a provider's own monthly ceilings per model, keyed by the full
// model id a run names, each over a rolling month; empty for a provider
// configured without any, whose runs are then bounded by its Windows alone.
func ModelCaps(provider string) map[string]Window {
	caps := embeddedConfig.Providers[provider].ModelCaps
	if len(caps) == 0 {
		return nil
	}
	out := make(map[string]Window, len(caps))
	for model, limit := range caps {
		out[model] = Window{Name: model, Period: monthlyPeriod, Limit: limit}
	}
	return out
}

// OutputCaps are a provider's own per-model output-token ceilings, keyed by the
// full model id a run names; empty for a provider configured without any, whose
// harnesses are then asked for their own default.
func OutputCaps(provider string) map[string]int {
	caps := embeddedConfig.Providers[provider].OutputCaps
	if len(caps) == 0 {
		return nil
	}
	out := make(map[string]int, len(caps))
	for model, maxTokens := range caps {
		out[model] = maxTokens
	}
	return out
}

// Tier is where a model sits on its plan's escalation ladder.
type Tier struct {
	// Rung is the model's place on the ladder, 0 for the cheapest tier and for a
	// model off the ladder, which Next tells apart.
	Rung int
	// Next is the tier above the model's, empty at the top or off the ladder.
	Next string
	// Laddered is whether the model's plan has a ladder at all.
	Laddered bool
}

// TierOf is where model sits on its plan's escalation ladder.
func TierOf(model string) Tier { return tierOf(embeddedConfig, model) }

func tierOf(cfg Config, model string) Tier {
	ladder := cfg.Providers[planOf(model)].Escalation
	i := slices.Index(ladder, model)
	if i < 0 {
		return Tier{Laddered: len(ladder) > 0}
	}
	t := Tier{Rung: i, Laddered: true}
	if i+1 < len(ladder) {
		t.Next = ladder[i+1]
	}
	return t
}

// Escalation is plan's escalation ladder, cheapest tier first, empty for a plan
// with no ladder or one that is not configured.
func Escalation(plan string) []string {
	return slices.Clone(embeddedConfig.Providers[plan].Escalation)
}

// LastResortModels are a plan's free models in fall-through order, empty for a
// plan with no free tier.
func LastResortModels(plan string) []string {
	return slices.Clone(embeddedConfig.Providers[plan].LastResort.Models)
}

// LastResortPlans are the plans' free tiers in the order the owner is offered
// them, empty for a configuration that names none.
func LastResortPlans() []string {
	return slices.Clone(embeddedConfig.LastResortPlans)
}

// PaidPlans are the paid plans in the owner's order, the default model's
// first, empty for a configuration that names none.
func PaidPlans() []string {
	return slices.Clone(embeddedConfig.PaidPlans)
}

// PlanModels are the models a run moved onto plan starts on, empty for a plan
// that is not configured.
func PlanModels(plan string) Models {
	m := embeddedConfig.Providers[plan].Models
	m.Plan = slices.Clone(m.Plan)
	return m
}

// RatedModels are the models plan's rate card prices, by id, empty for a plan
// that is not configured.
func RatedModels(plan string) []string { return live.Load().Models(plan) }

// RunModels are the models a run may use, each named once: every configured
// plan in name order, and within a plan its build, review and plan models, then
// its free-tier models. They come from the file, not the catalogue, which prices them.
func RunModels() []string { return runModels(embeddedConfig.Providers, Plans()) }

// runModels is RunModels over a providers map and the plan names to walk, so a
// test can hand it a plan whose plan model is neither its build nor its review
// model. The embedded config names no such plan, so the loop below is otherwise
// indistinguishable from dropping it.
func runModels(providers map[string]Provider, plans []string) []string {
	var models []string
	seen := make(map[string]bool)
	add := func(model string) {
		if model == "" || seen[model] {
			return
		}
		seen[model] = true
		models = append(models, model)
	}
	for _, plan := range plans {
		p := providers[plan]
		add(p.Models.Build)
		add(p.Models.Review)
		for _, model := range p.Models.Plan {
			add(model)
		}
		for _, model := range p.LastResort.Models {
			add(model)
		}
	}
	return models
}

// BuildCandidates are the models a claim may build an unlabelled run on: each
// paid plan's rate-carded models that are not on its free tier, for a plan that
// names a harness to run them through, in paid-plan order and by id within a
// plan.
func BuildCandidates() []string { return buildCandidates(live.Load().apply(embeddedConfig)) }

func buildCandidates(cfg Config) []string {
	var models []string
	for _, plan := range cfg.PaidPlans {
		p := cfg.Providers[plan]
		if p.Harnesses.Default == "" {
			continue
		}
		priced := slices.Sorted(maps.Keys(p.Rates))
		models = append(models, slices.DeleteFunc(priced, func(m string) bool {
			return slices.Contains(p.LastResort.Models, m)
		})...)
	}
	return models
}

// RateCardModels are the ids plan's vendor states for each model on the plan's
// rate card: each full model id with the plan's own prefix cut off, sorted.
// Empty for a plan that prices nothing.
func RateCardModels(plan string) []string {
	return rateCardModels(live.Load().apply(embeddedConfig), plan)
}

func rateCardModels(cfg Config, plan string) []string {
	var ids []string
	for model := range cfg.Providers[plan].Rates {
		if isPlanModel(plan, model) {
			ids = append(ids, strings.TrimPrefix(model, plan+"/"))
		}
	}
	slices.Sort(ids)
	return ids
}

// Plans are every configured plan's name, sorted, so a caller can iterate the
// configuration rather than picking one by name.
func Plans() []string {
	plans := make([]string, 0, len(embeddedConfig.Providers))
	for name := range embeddedConfig.Providers {
		plans = append(plans, name)
	}
	slices.Sort(plans)
	return plans
}

// CashLimit is NFR-1's cash ceiling on provider cost.
func CashLimit() money.Micros { return embeddedConfig.CashLimit }

// RunnerFreeMinutes is NFR-1's free GitHub Actions minutes on a private target.
func RunnerFreeMinutes() int64 { return embeddedConfig.RunnerFreeMinutes }

// AllowanceMarkerPhrases are the configured allowance phrases, matched
// case-insensitively against a failed run's own error report.
func AllowanceMarkerPhrases() []string {
	phrases := make([]string, len(embeddedConfig.AllowanceMarkers))
	for i, m := range embeddedConfig.AllowanceMarkers {
		phrases[i] = m.Marker
	}
	return phrases
}

// AvailabilityMarkers are the phrases a failed run's stderr may carry when the
// requested model is unavailable.
func AvailabilityMarkers() []string { return embeddedConfig.AvailabilityMarkers }

// SettingFor is the plan setting whose refusal phrase, one of provider's own,
// stderrTail carries, and whether it carries one.
func SettingFor(provider, stderrTail string) (string, bool) {
	return embeddedConfig.settingFor(provider, stderrTail)
}

// NamedSetting is the configured plan setting text names, and whether it names
// one.
func NamedSetting(text string) (string, bool) { return embeddedConfig.namedSetting(text) }

func (c Config) namedSetting(text string) (string, bool) {
	for _, m := range c.SettingMarkers {
		if strings.Contains(text, m.Setting) {
			return m.Setting, true
		}
	}
	return "", false
}

func (c Config) settingFor(provider, stderrTail string) (string, bool) {
	lower := strings.ToLower(stderrTail)
	for _, m := range c.SettingMarkers {
		if m.Provider == provider && strings.Contains(lower, strings.ToLower(m.Marker)) {
			return m.Setting, true
		}
	}
	return "", false
}
