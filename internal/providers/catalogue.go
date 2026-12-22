package providers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/url"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// Catalogue is an immutable snapshot of every rated model's rate card, keyed by
// the full model id. It is the one place rates are read from once a snapshot is
// loaded; providers.json supplies only the first one, the seed and the fallback.
type Catalogue struct {
	rates   map[string]Rates
	version string
}

// NewCatalogue returns a snapshot of rates.
func NewCatalogue(rates map[string]Rates) *Catalogue {
	return &Catalogue{rates: maps.Clone(rates), version: digestRates(rates)}
}

// fileCatalogue is the embedded file's rates as a snapshot, built once.
var fileCatalogue = sync.OnceValue(func() *Catalogue { return catalogueOf(embeddedConfig) })

// catalogueOf is the snapshot of the rate cards cfg itself holds.
func catalogueOf(cfg Config) *Catalogue {
	rates := map[string]Rates{}
	for _, p := range cfg.Providers {
		maps.Copy(rates, p.Rates)
	}
	return NewCatalogue(rates)
}

// RatesFor is the rate card for model, and whether the catalogue prices it.
func (c *Catalogue) RatesFor(model string) (Rates, bool) {
	r, ok := c.rates[model]
	return r, ok
}

// Models are the models the catalogue prices under plan, sorted by id.
func (c *Catalogue) Models(plan string) []string {
	var models []string
	for model := range c.rates {
		if planOf(model) == plan {
			models = append(models, model)
		}
	}
	slices.Sort(models)
	return models
}

// Version identifies the prices the catalogue holds: a digest of the prices
// alone, so a price change gives a new version and nothing else does.
func (c *Catalogue) Version() string { return c.version }

// apply is cfg with every provider's rate cards replaced by the catalogue's, so
// the functions that read a Config's rates read the snapshot.
func (c *Catalogue) apply(cfg Config) Config {
	providers := make(map[string]Provider, len(cfg.Providers))
	for plan, p := range cfg.Providers {
		p.Rates = nil
		for _, model := range c.Models(plan) {
			if p.Rates == nil {
				p.Rates = map[string]Rates{}
			}
			p.Rates[model] = c.rates[model]
		}
		providers[plan] = p
	}
	cfg.Providers = providers
	return cfg
}

// live is the snapshot the package's rate functions read; it starts as the
// embedded file's rates.
var live = func() *atomic.Pointer[Catalogue] {
	p := new(atomic.Pointer[Catalogue])
	p.Store(fileCatalogue())
	return p
}()

// SetCatalogue makes c the snapshot every rate function reads.
func SetCatalogue(c *Catalogue) { live.Store(c) }

// RateDoc is one rated model's document in the model_rates collection. The model
// is a field, never parsed back out of the document id. The rates are pointers,
// so a document that leaves one out is refused rather than read as free.
type RateDoc struct {
	// DocID is the document's own id: RateDocID of the model, which a read checks.
	DocID string `firestore:"-"`
	// Undecodable marks a document a read could not decode, its model taken from its id.
	Undecodable bool         `firestore:"-"`
	Model       string       `firestore:"model"`
	Input       *float64     `firestore:"input_usd_per_mtok"`
	Output      *float64     `firestore:"output_usd_per_mtok"`
	CacheRead   *float64     `firestore:"cache_read_usd_per_mtok"`
	CacheWrite  *float64     `firestore:"cache_write_usd_per_mtok"`
	Peak        *ratePeakDoc `firestore:"peak"`
	Above       *rateTierDoc `firestore:"above"`
}

// ratePeakDoc is a rate card's surcharge: the multiplier and the weekday UTC
// hour ranges it applies in, each [from, to).
type ratePeakDoc struct {
	Multiplier float64       `firestore:"multiplier"`
	Hours      []rateHourDoc `firestore:"weekday_utc_hours"`
}

// rateHourDoc is one hour range of a surcharge.
type rateHourDoc struct {
	From int `firestore:"from"`
	To   int `firestore:"to"`
}

// rateTierDoc is a rate card's long-context price.
type rateTierDoc struct {
	ContextTokens int64    `firestore:"context_tokens"`
	Input         *float64 `firestore:"input_usd_per_mtok"`
	Output        *float64 `firestore:"output_usd_per_mtok"`
	CacheRead     *float64 `firestore:"cache_read_usd_per_mtok"`
	CacheWrite    *float64 `firestore:"cache_write_usd_per_mtok"`
}

// RateDocID is the document id of model's rate card: the model id path-escaped,
// because an id like opencode-go/glm-5.3 carries a slash a document id cannot.
func RateDocID(model string) string { return url.PathEscape(model) }

// RateDocOf is the document that stores model's rate card.
func RateDocOf(model string, r Rates) RateDoc {
	d := RateDoc{DocID: RateDocID(model), Model: model, Input: &r.Input, Output: &r.Output, CacheRead: &r.CacheRead, CacheWrite: &r.CacheWrite}
	if r.Peak != nil {
		d.Peak = &ratePeakDoc{Multiplier: r.Peak.Multiplier}
		for _, h := range r.Peak.Hours {
			d.Peak.Hours = append(d.Peak.Hours, rateHourDoc(h))
		}
	}
	if a := r.Above; a != nil {
		d.Above = &rateTierDoc{ContextTokens: a.ContextTokens, Input: &a.Input, Output: &a.Output, CacheRead: &a.CacheRead, CacheWrite: &a.CacheWrite}
	}
	return d
}

// Rates is the rate card the document holds, refusing one that leaves a rate out.
func (d RateDoc) Rates() (Rates, error) {
	if d.Input == nil || d.Output == nil || d.CacheRead == nil || d.CacheWrite == nil {
		return Rates{}, faultf(reasonMissingRate, "model %s leaves a rate out", d.Model)
	}
	r := Rates{Input: *d.Input, Output: *d.Output, CacheRead: *d.CacheRead, CacheWrite: *d.CacheWrite}
	if d.Peak != nil {
		r.Peak = &Peak{Multiplier: d.Peak.Multiplier}
		for _, h := range d.Peak.Hours {
			r.Peak.Hours = append(r.Peak.Hours, HourRange(h))
		}
	}
	if a := d.Above; a != nil {
		if a.Input == nil || a.Output == nil || a.CacheRead == nil || a.CacheWrite == nil {
			return Rates{}, faultf(reasonIncompleteTier, "model %s above tier leaves a rate out", d.Model)
		}
		r.Above = &ContextTier{ContextTokens: a.ContextTokens, Input: *a.Input, Output: *a.Output, CacheRead: *a.CacheRead, CacheWrite: *a.CacheWrite}
	}
	return r, nil
}

// DefaultRateDocs are the embedded file's rate cards as documents, by model id:
// what an empty model_rates collection is seeded with.
func DefaultRateDocs() []RateDoc {
	var docs []RateDoc
	for _, plan := range Plans() {
		for _, model := range slices.Sorted(maps.Keys(embeddedConfig.Providers[plan].Rates)) {
			docs = append(docs, RateDocOf(model, embeddedConfig.Providers[plan].Rates[model]))
		}
	}
	return docs
}

// RateSource reads and seeds the model_rates collection.
type RateSource interface {
	// ReadRates returns every document in the collection.
	ReadRates(ctx context.Context) ([]RateDoc, error)
	// SeedRates creates every document in one atomic write: all of them or none.
	// A document that already exists means another seeder won, which is success.
	SeedRates(ctx context.Context, docs []RateDoc) error
}

const (
	// ratesHitTTL is how long a good read is kept before the next one.
	ratesHitTTL = 60 * time.Second
	// ratesFailureRetry is how long a failed read is waited out before the next try.
	ratesFailureRetry = 10 * time.Second
	// ratesReadTimeout bounds a background refresh of the collection, with its seed.
	ratesReadTimeout = 15 * time.Second
	// ratesFirstReadTimeout bounds the first read, which a caller waits for.
	ratesFirstReadTimeout = 5 * time.Second
)

// readResult is what one read of the collection found: a good snapshot, an empty
// collection, or a failure. It is a closed set so an empty read or a failure
// can never be taken for a catalogue that prices nothing.
type readResult interface{ isReadResult() }

type (
	readHit     struct{ catalogue *Catalogue }
	readMiss    struct{}
	readFailure struct{ err error }
)

func (readHit) isReadResult()     {}
func (readMiss) isReadResult()    {}
func (readFailure) isReadResult() {}

// Loader keeps the catalogue current from a RateSource: a good read is kept for
// ratesHitTTL and a failed one is retried after ratesFailureRetry. Only a
// long-lived process (the surface) has a last good snapshot to fall back on; a
// one-shot process (a dispatcher poll, a runner command) whose first read fails
// starts from the embedded file's rates and retries on its next Load.
type Loader struct {
	src    RateSource
	logger *slog.Logger
	now    func() time.Time

	mu         sync.Mutex
	last       readResult
	at         time.Time
	good       *Catalogue
	refreshing bool
	inflight   sync.WaitGroup
}

// NewLoader returns a Loader reading src.
func NewLoader(src RateSource, logger *slog.Logger) *Loader {
	return &Loader{src: src, logger: logger, now: time.Now}
}

// Load returns the current snapshot and installs it as the one the package's
// rate functions read. The first Load waits, at most ratesFirstReadTimeout, for
// the collection; after that an expired snapshot is served at once while exactly
// one background read refreshes it, so no request waits on Firestore.
func (l *Loader) Load(ctx context.Context) *Catalogue {
	l.mu.Lock()
	defer l.mu.Unlock()
	switch {
	case l.last == nil:
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ratesFirstReadTimeout)
		defer cancel()
		l.apply(l.fetch(rctx))
	case l.now().Sub(l.at) >= ttl(l.last) && !l.refreshing:
		l.refreshing = true
		l.inflight.Add(1)
		go l.refresh(context.WithoutCancel(ctx))
	}
	return l.snapshot()
}

// refresh reads the collection off the caller's path and installs the result.
func (l *Loader) refresh(ctx context.Context) {
	defer l.inflight.Done()
	defer func() {
		if r := recover(); r != nil {
			l.logger.Error("modelRatesRefreshPanicked", "panic", fmt.Sprint(r))
			l.mu.Lock()
			l.refreshing = false
			l.mu.Unlock()
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, ratesReadTimeout)
	defer cancel()
	res := l.fetch(ctx)
	l.mu.Lock()
	defer l.mu.Unlock()
	l.apply(res)
	l.refreshing = false
	l.snapshot()
}

// apply records a read's outcome. The caller holds the lock.
func (l *Loader) apply(res readResult) {
	switch r := res.(type) {
	case readHit:
		l.good = r.catalogue
	case readFailure:
		l.logger.Warn("modelRatesUnread", "err", r.err.Error(), "kept", l.keptSource())
	}
	l.last, l.at = res, l.now()
}

// fetch reads the collection, seeding it first when it is empty.
func (l *Loader) fetch(ctx context.Context) readResult {
	res := l.read(ctx)
	if _, empty := res.(readMiss); empty {
		res = l.seedAndRead(ctx)
	}
	return res
}

func ttl(r readResult) time.Duration {
	if _, ok := r.(readHit); ok {
		return ratesHitTTL
	}
	return ratesFailureRetry
}

func (l *Loader) keptSource() string {
	if l.good != nil {
		return "last-good-snapshot"
	}
	return "providers-file"
}

// snapshot is the last good catalogue, or the embedded file's rates before one.
func (l *Loader) snapshot() *Catalogue {
	c := l.good
	if c == nil {
		c = fileCatalogue()
	}
	SetCatalogue(c)
	return c
}

func (l *Loader) read(ctx context.Context) readResult {
	docs, err := l.src.ReadRates(ctx)
	switch {
	case err != nil:
		return readFailure{fmt.Errorf("reading model_rates: %w", err)}
	case len(docs) == 0:
		return readMiss{}
	}
	return readHit{l.build(docs)}
}

// seedAndRead fills the empty collection from the file and reads it again. A
// collection still empty afterwards is a failure, never a catalogue of nothing.
func (l *Loader) seedAndRead(ctx context.Context) readResult {
	if err := l.src.SeedRates(ctx, DefaultRateDocs()); err != nil {
		return readFailure{fmt.Errorf("seeding model_rates: %w", err)}
	}
	res := l.read(ctx)
	if _, empty := res.(readMiss); empty {
		return readFailure{errors.New("model_rates is still empty after seeding")}
	}
	return res
}

// build judges every document and returns the catalogue of the ones that pass.
// A model whose document is refused keeps its last good rates, or the file's,
// and each refusal is logged once for this read. So does a model the last-resort
// and escalation lists name that the collection leaves out, which must stay priced.
func (l *Loader) build(docs []RateDoc) *Catalogue {
	rates := map[string]Rates{}
	var refused []string
	for _, d := range docs {
		model, r, err := l.accept(d)
		if err != nil {
			var fault *rateFault
			reason := "unreadable"
			if errors.As(err, &fault) {
				reason = fault.Reason
			}
			l.logger.Warn("modelRateSkipped", "reason", reason, "model", d.Model, "doc", d.DocID, "err", err.Error())
			refused = append(refused, idModel(d))
			continue
		}
		rates[model] = r
	}
	for _, model := range refused {
		l.keepLastGood(model, rates)
	}
	l.fillTierModels(embeddedConfig, rates)
	return NewCatalogue(rates)
}

// fillTierModels keeps every model cfg's last-resort and escalation lists name
// priced, from the last good snapshot or the file, when the collection omits it.
func (l *Loader) fillTierModels(cfg Config, rates map[string]Rates) {
	for _, plan := range slices.Sorted(maps.Keys(cfg.Providers)) {
		p := cfg.Providers[plan]
		for _, model := range slices.Concat(p.LastResort.Models, p.Escalation) {
			if _, have := rates[model]; !have {
				l.logger.Warn("modelRateSkipped", "reason", reasonTierModelMissing, "model", model)
				l.keepLastGood(model, rates)
			}
		}
	}
}

// idModel is the model a document's id names, which is the one a refused
// document's last good rates belong to; its model field may disagree or be empty.
func idModel(d RateDoc) string {
	if model, err := url.PathUnescape(d.DocID); err == nil && model != "" {
		return model
	}
	return d.Model
}

// accept judges one document against the plan its model names. A document whose
// id is not its model's id is refused, so two documents can never name one model.
func (l *Loader) accept(d RateDoc) (string, Rates, error) {
	plan := planOf(d.Model)
	provider, ok := embeddedConfig.Providers[plan]
	switch {
	case d.Undecodable:
		return "", Rates{}, faultf(reasonUndecodable, "document %s cannot be decoded", d.DocID)
	case d.Model == "":
		return "", Rates{}, faultf(reasonNoModel, "document %s names no model", d.DocID)
	case !ok:
		return "", Rates{}, faultf(reasonUnknownPlan, "model %s names plan %q, which is not configured", d.Model, plan)
	case d.DocID != RateDocID(d.Model):
		return "", Rates{}, faultf(reasonIDMismatch, "document %s is not the id of model %s", d.DocID, d.Model)
	}
	r, err := d.Rates()
	if err != nil {
		return "", Rates{}, err
	}
	if err := validateRates(plan, d.Model, r, slices.Contains(provider.LastResort.Models, d.Model)); err != nil {
		return "", Rates{}, err
	}
	return d.Model, r, nil
}

// keepLastGood carries model's rates over from the last good snapshot, or the
// file, into rates, unless a document already supplied them.
func (l *Loader) keepLastGood(model string, rates map[string]Rates) {
	if _, have := rates[model]; have || model == "" {
		return
	}
	prior := l.good
	if prior == nil {
		prior = fileCatalogue()
	}
	if r, ok := prior.RatesFor(model); ok {
		rates[model] = r
	}
}
