package providers

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"math"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const glm = "opencode-go/glm-5.3"

// fakeSource is a RateSource over memory: docs it holds, the calls it saw, and
// errors to return.
type fakeSource struct {
	mu      sync.Mutex
	docs    []RateDoc
	readErr error
	seedErr error
	reads   int
	seeds   int
	// panics makes a read panic.
	panics bool
	// gate, when set, blocks every read until it is closed.
	gate chan struct{}
	// seedLands is whether a seed leaves the docs it was given in the collection.
	seedLands bool
}

func (f *fakeSource) ReadRates(ctx context.Context) ([]RateDoc, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f.mu.Lock()
	if g := f.gate; g != nil {
		f.mu.Unlock()
		<-g
		f.mu.Lock()
	}
	defer f.mu.Unlock()
	f.reads++
	if f.panics {
		panic("boom")
	}
	if f.readErr != nil {
		return nil, f.readErr
	}
	return slices.Clone(f.docs), nil
}

func (f *fakeSource) SeedRates(_ context.Context, docs []RateDoc) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seeds++
	if f.seedErr != nil {
		return f.seedErr
	}
	if f.seedLands {
		f.docs = slices.Clone(docs)
	}
	return nil
}

// loaderOver returns a Loader over src whose clock the test moves, restoring the
// package's snapshot when the test ends.
func loaderOver(t *testing.T, src RateSource) (*Loader, *time.Time, *bytes.Buffer) {
	t.Helper()
	prior := live.Load()
	t.Cleanup(func() { SetCatalogue(prior) })
	logs := &bytes.Buffer{}
	l := NewLoader(src, slog.New(slog.NewJSONHandler(logs, nil)))
	clock := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	l.now = func() time.Time { return clock }
	return l, &clock, logs
}

// withModel is d re-addressed to model, under that model's own document id.
func withModel(d RateDoc, model string) RateDoc {
	d.Model, d.DocID = model, RateDocID(model)
	return d
}

func floatp(v float64) *float64 { return &v }

func docFor(t *testing.T, model string) RateDoc {
	t.Helper()
	for _, d := range DefaultRateDocs() {
		if d.Model == model {
			return d
		}
	}
	t.Fatalf("the embedded file has no rates for %s", model)
	return RateDoc{}
}

func TestLoadSeedsAnEmptyCollectionFromTheFileAndReadsItBack(t *testing.T) {
	src := &fakeSource{seedLands: true}
	l, _, _ := loaderOver(t, src)
	got := l.Load(context.Background())
	if src.seeds != 1 || src.reads != 2 {
		t.Fatalf("seeds = %d, reads = %d, want 1 seed and a re-read", src.seeds, src.reads)
	}
	if got.Version() != catalogueOf(embeddedConfig).Version() {
		t.Fatalf("seeded version = %s, want the file's", got.Version())
	}
	if _, ok := RatesFor(glm); !ok {
		t.Fatal("the package functions do not read the loaded catalogue")
	}
}

func TestLoadNeverTakesAnEmptyReadForNoRates(t *testing.T) {
	src := &fakeSource{} // a seed that does not land leaves the collection empty
	l, _, logs := loaderOver(t, src)
	l.Load(context.Background())
	if _, ok := RatesFor(glm); !ok {
		t.Fatal("an empty collection priced nothing; want the file's rates")
	}
	if !strings.Contains(logs.String(), `"msg":"modelRatesUnread"`) {
		t.Fatalf("an empty collection after seeding was not reported: %s", logs)
	}
}

func TestLoadKeepsTheLastGoodSnapshotWhenTheReadFails(t *testing.T) {
	src := &fakeSource{docs: []RateDoc{docFor(t, glm)}}
	changed := docFor(t, glm)
	changed.Input = floatp(*changed.Input + 1)
	src.docs = DefaultRateDocs()
	for i := range src.docs {
		if src.docs[i].Model == glm {
			src.docs[i] = changed
		}
	}
	l, clock, _ := loaderOver(t, src)
	good := l.Load(context.Background())
	src.readErr = errors.New("unavailable")
	*clock = clock.Add(ratesHitTTL + time.Second)
	l.Load(context.Background())
	l.inflight.Wait()
	if got := l.Load(context.Background()); got.Version() != good.Version() {
		t.Fatalf("version after a failed read = %s, want the last good %s", got.Version(), good.Version())
	}
	if r, ok := RatesFor(glm); !ok || r.Input != *changed.Input {
		t.Fatalf("rates after a failed read = %+v, %v, want the last good ones", r, ok)
	}
}

func TestLoadFallsBackToTheFileWhenTheFirstReadFails(t *testing.T) {
	src := &fakeSource{readErr: errors.New("unavailable")}
	l, _, _ := loaderOver(t, src)
	got := l.Load(context.Background())
	if got.Version() != catalogueOf(embeddedConfig).Version() {
		t.Fatalf("version = %s, want the file's", got.Version())
	}
	if _, ok := RatesFor(glm); !ok {
		t.Fatal("a failed read made a priced model unpriced")
	}
}

func TestLoadRetriesAFailureWithinTheRetryWindowAndNotBefore(t *testing.T) {
	src := &fakeSource{readErr: errors.New("unavailable")}
	l, clock, _ := loaderOver(t, src)
	ctx := context.Background()
	l.Load(ctx)
	*clock = clock.Add(ratesFailureRetry - time.Second)
	l.Load(ctx)
	if src.reads != 1 {
		t.Fatalf("reads = %d inside the failure window, want the failure kept", src.reads)
	}
	*clock = clock.Add(2 * time.Second)
	src.readErr = nil
	src.docs = DefaultRateDocs()
	l.Load(ctx)
	l.inflight.Wait()
	if src.reads != 2 {
		t.Fatalf("reads = %d after the retry window, want a second read", src.reads)
	}
	if ratesFailureRetry > time.Minute {
		t.Fatalf("a failed read waits %v, want at most a minute", ratesFailureRetry)
	}
}

func TestLoadKeepsAGoodReadForItsTTL(t *testing.T) {
	src := &fakeSource{docs: DefaultRateDocs()}
	l, clock, _ := loaderOver(t, src)
	ctx := context.Background()
	l.Load(ctx)
	*clock = clock.Add(ratesHitTTL - time.Second)
	l.Load(ctx)
	if src.reads != 1 {
		t.Fatalf("reads = %d inside the TTL, want 1", src.reads)
	}
	*clock = clock.Add(2 * time.Second)
	l.Load(ctx)
	l.inflight.Wait()
	if src.reads != 2 {
		t.Fatalf("reads = %d after the TTL, want 2", src.reads)
	}
}

func TestLoadSkipsADocumentTheRulesRefuseAndKeepsTheModelsLastRates(t *testing.T) {
	tests := map[string]struct {
		reason string
		doc    func(RateDoc) RateDoc
	}{
		"negative rate":    {"negative-rate", func(d RateDoc) RateDoc { d.Output = floatp(-1); return d }},
		"missing rate":     {"missing-rate", func(d RateDoc) RateDoc { d.CacheWrite = nil; return d }},
		"nan rate":         {"non-finite-rate", func(d RateDoc) RateDoc { d.Input = floatp(math.NaN()); return d }},
		"empty model name": {"plan-mismatch", func(d RateDoc) RateDoc { d.Model = "opencode-go/"; return d }},
		"unknown plan":     {"unknown-plan", func(d RateDoc) RateDoc { d.Model = "opencode-go-x/glm-5.3"; return d }},
		"paid, all zero": {"no-rate", func(d RateDoc) RateDoc {
			z := floatp(0)
			d.Input, d.Output, d.CacheRead, d.CacheWrite = z, z, z, z
			return d
		}},
		"bad peak":        {"bad-peak", func(d RateDoc) RateDoc { d.Peak = &ratePeakDoc{Multiplier: 2}; return d }},
		"incomplete tier": {"incomplete-tier", func(d RateDoc) RateDoc { d.Above = &rateTierDoc{ContextTokens: 1000}; return d }},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			bad := tt.doc(docFor(t, glm))
			bad.DocID = RateDocID(bad.Model)
			docs := slices.DeleteFunc(DefaultRateDocs(), func(d RateDoc) bool { return d.Model == glm })
			src := &fakeSource{docs: append(docs, bad)}
			l, _, logs := loaderOver(t, src)
			l.Load(context.Background())
			if !strings.Contains(logs.String(), `"msg":"modelRateSkipped"`) || !strings.Contains(logs.String(), `"reason":"`+tt.reason+`"`) {
				t.Fatalf("no modelRateSkipped reason=%s line: %s", tt.reason, logs)
			}
			if want, _ := catalogueOf(embeddedConfig).RatesFor(glm); tt.reason != "plan-mismatch" && tt.reason != "unknown-plan" {
				if got, ok := RatesFor(glm); !ok || got.Input != want.Input || got.Output != want.Output {
					t.Fatalf("rates = %+v, %v, want the model's last good %+v", got, ok, want)
				}
			}
		})
	}
}

func TestLoadLogsOneSkipLinePerRefusedDocumentPerRead(t *testing.T) {
	bad := docFor(t, glm)
	bad.Output = floatp(-1)
	docs := slices.DeleteFunc(DefaultRateDocs(), func(d RateDoc) bool { return d.Model == glm })
	l, _, logs := loaderOver(t, &fakeSource{docs: append(docs, bad)})
	l.Load(context.Background())
	if n := strings.Count(logs.String(), "modelRateSkipped"); n != 1 {
		t.Fatalf("skip lines = %d, want 1: %s", n, logs)
	}
}

func TestLoadAddsAModelThatOnlyTheCollectionHolds(t *testing.T) {
	extra := withModel(docFor(t, glm), "opencode-go/new-model-9")
	l, _, _ := loaderOver(t, &fakeSource{docs: append(DefaultRateDocs(), extra)})
	l.Load(context.Background())
	if !slices.Contains(RatedModels("opencode-go"), "opencode-go/new-model-9") {
		t.Fatalf("RatedModels = %v, want the model the collection added", RatedModels("opencode-go"))
	}
}

func TestEveryRateReaderSeesAModelOnlyTheCollectionHolds(t *testing.T) {
	extra := withModel(docFor(t, glm), "opencode-go/new-model-9")
	l, _, _ := loaderOver(t, &fakeSource{docs: append(DefaultRateDocs(), extra)})
	l.Load(context.Background())
	if !slices.Contains(BuildCandidates(), extra.Model) {
		t.Errorf("BuildCandidates = %v, want the added model", BuildCandidates())
	}
	if !slices.Contains(RateCardModels("opencode-go"), "new-model-9") {
		t.Errorf("RateCardModels = %v, want the added model", RateCardModels("opencode-go"))
	}
	priced := false
	for _, c := range ComparePlans(ComparisonInput{}) {
		for _, m := range c.Models {
			priced = priced || m.Model == extra.Model
		}
	}
	if !priced {
		t.Error("ComparePlans does not list the added model")
	}
}

func TestLoadRecomputesTheVersionFromTheSnapshot(t *testing.T) {
	before := RatesVersion()
	changed := docFor(t, glm)
	changed.Input = floatp(*changed.Input + 1)
	docs := slices.DeleteFunc(DefaultRateDocs(), func(d RateDoc) bool { return d.Model == glm })
	l, _, _ := loaderOver(t, &fakeSource{docs: append(docs, changed)})
	snap := l.Load(context.Background())
	if RatesVersion() == before || RatesVersion() != snap.Version() {
		t.Fatalf("version = %s, was %s, snapshot %s: want the snapshot's, changed", RatesVersion(), before, snap.Version())
	}
}

func TestLoadKeepsAModelTheLastResortListNamesPricedWhenTheCollectionOmitsIt(t *testing.T) {
	const missing = "gemini/gemini-3.8-flash"
	edited := docFor(t, glm)
	edited.Input = floatp(*edited.Input + 1)
	added := withModel(docFor(t, glm), "opencode-go/new-model-9")
	docs := slices.DeleteFunc(DefaultRateDocs(), func(d RateDoc) bool { return d.Model == missing || d.Model == glm })
	l, _, logs := loaderOver(t, &fakeSource{docs: append(docs, edited, added)})
	l.Load(context.Background())
	if want, _ := catalogueOf(embeddedConfig).RatesFor(missing); true {
		if got, ok := RatesFor(missing); !ok || got != want {
			t.Fatalf("rates of the omitted model = %+v, %v, want the file's", got, ok)
		}
	}
	if r, _ := RatesFor(glm); r.Input != *edited.Input {
		t.Fatalf("glm input = %v, want the edited %v: one omitted model failed the whole read", r.Input, *edited.Input)
	}
	if _, ok := RatesFor("opencode-go/new-model-9"); !ok {
		t.Fatal("a new model in the collection was dropped with the omission")
	}
	if !strings.Contains(logs.String(), `"reason":"tier-model-missing"`) || !strings.Contains(logs.String(), `"model":"`+missing+`"`) {
		t.Fatalf("no tier-model-missing line naming the model: %s", logs)
	}
}

func TestFillTierModelsKeepsAnEscalationNamedModelPriced(t *testing.T) {
	cfg := Config{Providers: map[string]Provider{"p": {Escalation: []string{"p/a", "p/b"}}}}
	l, _, logs := loaderOver(t, &fakeSource{})
	rates := map[string]Rates{"p/a": {Input: 1}}
	l.good = NewCatalogue(map[string]Rates{"p/b": {Input: 2}})
	l.fillTierModels(cfg, rates)
	if rates["p/b"].Input != 2 || rates["p/a"].Input != 1 {
		t.Fatalf("rates = %+v, want p/b carried from the last good and p/a left alone", rates)
	}
	if n := strings.Count(logs.String(), "tier-model-missing"); n != 1 {
		t.Fatalf("tier-model-missing lines = %d, want 1: %s", n, logs)
	}
}

func TestLoadKeepsTheLastRatesOfTheModelTheDocumentIDNames(t *testing.T) {
	for name, bad := range map[string]RateDoc{
		"model field disagrees": {DocID: RateDocID(glm), Model: "opencode-go/impostor"},
		"model field empty":     {DocID: RateDocID(glm)},
	} {
		t.Run(name, func(t *testing.T) {
			docs := slices.DeleteFunc(DefaultRateDocs(), func(d RateDoc) bool { return d.Model == glm })
			l, _, _ := loaderOver(t, &fakeSource{docs: append(docs, bad)})
			l.Load(context.Background())
			want, _ := catalogueOf(embeddedConfig).RatesFor(glm)
			if got, ok := RatesFor(glm); !ok || got != want {
				t.Fatalf("rates = %+v, %v, want the id-named model's last good", got, ok)
			}
			if _, ok := RatesFor("opencode-go/impostor"); ok {
				t.Fatal("the model field of a refused document priced a model")
			}
		})
	}
}

func TestFirstLoadCompletesItsReadWhenTheRequestIsCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	src := &fakeSource{docs: DefaultRateDocs()}
	l, _, _ := loaderOver(t, src)
	l.Load(ctx)
	if _, hit := l.last.(readHit); !hit {
		t.Fatalf("first read = %T, want a hit: a client disconnect was recorded as a failure", l.last)
	}
}

func TestARefreshThatPanicsIsRecoveredAndRetried(t *testing.T) {
	src := &fakeSource{docs: DefaultRateDocs()}
	l, clock, logs := loaderOver(t, src)
	ctx := context.Background()
	l.Load(ctx)
	src.mu.Lock()
	src.panics = true
	src.mu.Unlock()
	*clock = clock.Add(ratesHitTTL + time.Second)
	l.Load(ctx)
	l.inflight.Wait()
	l.mu.Lock()
	stuck := l.refreshing
	l.mu.Unlock()
	if stuck || !strings.Contains(logs.String(), "modelRatesRefreshPanicked") {
		t.Fatalf("refreshing = %v, logs %s: want the panic logged and the flag cleared", stuck, logs)
	}
	src.mu.Lock()
	src.panics = false
	src.mu.Unlock()
	l.Load(ctx)
	l.inflight.Wait()
	if src.reads != 3 {
		t.Fatalf("reads = %d, want a refresh after the panic", src.reads)
	}
}

func TestValidateRatesRefusesWhatTheFileAndADocumentBothRefuse(t *testing.T) {
	base := Rates{Input: 1, Output: 1, CacheRead: 1, CacheWrite: 1}
	nan := base
	nan.Output = math.NaN()
	if err := validateRates("p", "p/m", nan, false); err == nil {
		t.Fatal("a NaN rate was accepted")
	}
	if err := validateRates("p", "q/m", base, false); err == nil {
		t.Fatal("a model under another plan's prefix was accepted")
	}
	if err := validateRates("p", "p/m", base, true); err == nil {
		t.Fatal("a priced last-resort model was accepted")
	}
}

func TestLoadRefusesADocumentUnderAnotherModelsID(t *testing.T) {
	other := withModel(docFor(t, glm), "opencode-go/impostor")
	other.DocID = RateDocID("opencode-go/deepseek-v4.1-flash")
	docs := slices.DeleteFunc(DefaultRateDocs(), func(d RateDoc) bool { return d.Model == "opencode-go/deepseek-v4.1-flash" })
	l, _, logs := loaderOver(t, &fakeSource{docs: append(docs, other)})
	l.Load(context.Background())
	if !strings.Contains(logs.String(), `"reason":"id-mismatch"`) {
		t.Fatalf("no id-mismatch line: %s", logs)
	}
	if _, ok := RatesFor("opencode-go/impostor"); ok {
		t.Fatal("a document under another model's id priced a model")
	}
}

func TestLoadKeepsTheRatesOfAModelWhoseDocumentCannotBeDecoded(t *testing.T) {
	docs := slices.DeleteFunc(DefaultRateDocs(), func(d RateDoc) bool { return d.Model == glm })
	broken := RateDoc{DocID: RateDocID(glm), Model: glm, Undecodable: true}
	l, _, logs := loaderOver(t, &fakeSource{docs: append(docs, broken)})
	l.Load(context.Background())
	want, _ := catalogueOf(embeddedConfig).RatesFor(glm)
	if got, ok := RatesFor(glm); !ok || got.Input != want.Input {
		t.Fatalf("rates = %+v, %v, want the model's last good", got, ok)
	}
	if !strings.Contains(logs.String(), `"reason":"undecodable"`) || !strings.Contains(logs.String(), `"doc":"`+RateDocID(glm)+`"`) {
		t.Fatalf("no undecodable line carrying the doc id: %s", logs)
	}
}

func TestLoadServesTheCurrentSnapshotWhileOneRefreshReads(t *testing.T) {
	src := &fakeSource{docs: DefaultRateDocs()}
	l, clock, _ := loaderOver(t, src)
	good := l.Load(context.Background())
	src.mu.Lock()
	src.gate = make(chan struct{})
	gate := src.gate
	src.mu.Unlock()
	*clock = clock.Add(ratesHitTTL + time.Second)
	done := make(chan *Catalogue, 2)
	for range 2 {
		go func() { done <- l.Load(context.Background()) }()
	}
	for range 2 {
		select {
		case got := <-done:
			if got != good {
				t.Fatal("a Load during a refresh returned another snapshot")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("a Load waited on the refresh's read")
		}
	}
	close(gate)
	l.inflight.Wait()
	if src.reads != 2 {
		t.Fatalf("reads = %d, want exactly one refresh", src.reads)
	}
}

func TestAFreshLoaderWhoseFirstReadFailsStartsFromTheFileAndRetries(t *testing.T) {
	src := &fakeSource{readErr: errors.New("unavailable")}
	l, clock, _ := loaderOver(t, src)
	if got := l.Load(context.Background()); got.Version() != catalogueOf(embeddedConfig).Version() {
		t.Fatalf("version = %s, want the file's", got.Version())
	}
	src.readErr, src.docs = nil, DefaultRateDocs()
	*clock = clock.Add(ratesFailureRetry + time.Second)
	l.Load(context.Background())
	l.inflight.Wait()
	if src.reads != 2 {
		t.Fatalf("reads = %d, want the failed first read retried", src.reads)
	}
}
