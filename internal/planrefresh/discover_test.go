package planrefresh

import (
	"context"
	"encoding/json"
	"fmt"
	"io"

	"log/slog"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/alvintoh/forge-wingman/internal/providers"
)

// fakeRates is an in-memory RateStore that behaves as the store does: AddRate
// creates only an absent document and marks it new, ChangeRate marks price_changed.
type fakeRates struct {
	docs    map[string]providers.RateDoc
	marks   map[string]string
	added   []string
	changed []string
	readErr error
}

func newFakeRates(docs []providers.RateDoc) *fakeRates {
	f := &fakeRates{docs: map[string]providers.RateDoc{}, marks: map[string]string{}}
	for _, d := range docs {
		d.DocID = providers.RateDocID(d.Model)
		f.docs[d.DocID] = d
	}
	return f
}

func (f *fakeRates) ReadRates(context.Context) ([]providers.RateDoc, error) {
	if f.readErr != nil {
		return nil, f.readErr
	}
	var docs []providers.RateDoc
	for _, d := range f.docs {
		docs = append(docs, d)
	}
	return docs, nil
}

func (f *fakeRates) AddRate(_ context.Context, doc providers.RateDoc) (bool, error) {
	id := providers.RateDocID(doc.Model)
	if _, have := f.docs[id]; have {
		return false, nil
	}
	doc.DocID = id
	f.docs[id] = doc
	f.marks[doc.Model] = providers.MarkNew
	f.added = append(f.added, doc.Model)
	return true, nil
}

func (f *fakeRates) ChangeRate(_ context.Context, doc providers.RateDoc) error {
	doc.DocID = providers.RateDocID(doc.Model)
	f.docs[doc.DocID] = doc
	f.marks[doc.Model] = providers.MarkPriceChanged
	f.changed = append(f.changed, doc.Model)
	return nil
}

// discoverFrom runs a discoverer against a server answering body, over store.
func discoverFrom(t *testing.T, status int, body string, store *fakeRates) {
	t.Helper()
	srv := bodyServer(t, status, body)
	d := Discoverer{
		Vendor: Vendor{HTTP: srv.Client(), Base: func(string) string { return srv.URL }},
		Rates:  store,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	if err := d.Discover(context.Background(), "opencode-go"); err != nil {
		t.Fatal(err)
	}
}

// listing is a model list holding one model with the given fields.
func listing(family, kind string, output []string, input, out string) string {
	cost := ""
	if input != "" {
		cost += fmt.Sprintf(`"input":{"price":%s},`, input)
	}
	if out != "" {
		cost += fmt.Sprintf(`"output":{"price":%s}`, out)
	}
	outputs, _ := json.Marshal(output)
	return fmt.Sprintf(`{"data":[{"id":"probe-1","type":%q,"family":%q,"modalities":{"output":%s},"cost":{"text":{%s}}}]}`,
		kind, family, outputs, strings.TrimSuffix(cost, ","))
}

func fixture(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("testdata/opencode-go-models.json")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestDiscoverAddsTheModelsTheFiltersAdmit(t *testing.T) {
	store := newFakeRates(providers.DefaultRateDocs())
	discoverFrom(t, http.StatusOK, fixture(t), store)
	want := []string{
		"opencode-go/deepseek-v4-pro", "opencode-go/deepseek-v4.1-flash-fast", "opencode-go/gemini-4-argon",
		"opencode-go/glm-5.3-fast", "opencode-go/glm-5.3-flash", "opencode-go/glm-5.4",
		"opencode-go/gpt-5.6-luna", "opencode-go/gpt-6-luna", "opencode-go/grok-4.7",
		"opencode-go/hy4", "opencode-go/hy4-flash",
		"opencode-go/kimi-k3", "opencode-go/kimi-k3.1-pro", "opencode-go/kimi-k3.1-pro-fast",
		"opencode-go/longcat-2.5", "opencode-go/mimo-v2.6-flash", "opencode-go/mimo-v2.6-pro",
		"opencode-go/minimax-m3", "opencode-go/minimax-m3.1-flash", "opencode-go/minimax-m4",
		"opencode-go/qwen3.7-plus", "opencode-go/qwen3.8-flash", "opencode-go/qwen3.8-max", "opencode-go/qwen4-max",
		"opencode-go/step-5",
	}
	got := slices.Clone(store.added)
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Fatalf("added %v, want %v", got, want)
	}
	for _, m := range want {
		if store.marks[m] != providers.MarkNew {
			t.Errorf("%s marked %q, want new", m, store.marks[m])
		}
	}
	d := store.docs[providers.RateDocID("opencode-go/glm-5.4")]
	r, err := d.Rates()
	if err != nil || r.Input != 1.4 || r.Output != 4.4 || r.CacheRead != 0.26 || r.CacheWrite != 0 {
		t.Fatalf("glm-5.4 rates = %+v, %v, want the listed cost.text", r, err)
	}
	if len(store.changed) != 0 {
		t.Fatalf("a listing equal to the stored rates changed %v", store.changed)
	}
}

func TestDiscoverFilters(t *testing.T) {
	for _, tt := range []struct {
		name string
		body string
		add  bool
	}{
		{"admitted", listing("glm", "chat", []string{"text"}, "1", "2"), true},
		{"a family never seen before", listing("brand-new", "chat", []string{"text"}, "1", "2"), true},
		{"no family", listing("", "chat", []string{"text"}, "1", "2"), true},
		{"type is not chat", listing("glm", "embedding", []string{"text"}, "1", "2"), false},
		{"output beyond text", listing("glm", "chat", []string{"text", "image"}, "1", "2"), false},
		{"any price", listing("kimi", "chat", []string{"text"}, "4", "20"), true},
		{"zero input", listing("glm", "chat", []string{"text"}, "0", "2"), false},
		{"zero output", listing("glm", "chat", []string{"text"}, "1", "0"), false},
		{"missing input", listing("glm", "chat", []string{"text"}, "", "2"), false},
		{"missing output", listing("glm", "chat", []string{"text"}, "1", ""), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			store := newFakeRates(nil)
			discoverFrom(t, http.StatusOK, tt.body, store)
			if added := len(store.added) == 1; added != tt.add {
				t.Fatalf("added %v, want added=%v", store.added, tt.add)
			}
		})
	}
}

func TestDiscoverTakesTheAboveTierFromTheContextOverride(t *testing.T) {
	store := newFakeRates(nil)
	discoverFrom(t, http.StatusOK, fixture(t), store)
	r, err := store.docs[providers.RateDocID("opencode-go/claude-haiku-5-5")].Rates()
	if err != nil || r.Above == nil {
		t.Fatalf("rates = %+v, %v, want an above tier", r, err)
	}
	if got := *r.Above; got != (providers.ContextTier{ContextTokens: 100000, Input: 0.5, Output: 2.5, CacheRead: 0.05, CacheWrite: 0.625}) {
		t.Fatalf("above = %+v", got)
	}
	if r.CacheWrite != 0.125 {
		t.Fatalf("cache write = %v, want the listed 0.125", r.CacheWrite)
	}
}

func TestDiscoverStoresAChangedPriceAndKeepsTheSurcharge(t *testing.T) {
	docs := providers.DefaultRateDocs()
	store := newFakeRates(docs)
	body := strings.Replace(fixture(t), `"output":{"price":0.6}`, `"output":{"price":0.9}`, 1)
	discoverFrom(t, http.StatusOK, body, store)
	if !slices.Equal(store.changed, []string{"opencode-go/deepseek-v4.1-flash"}) {
		t.Fatalf("changed %v, want deepseek-v4.1-flash", store.changed)
	}
	if store.marks["opencode-go/deepseek-v4.1-flash"] != providers.MarkPriceChanged {
		t.Fatalf("marks = %v", store.marks)
	}
	r, err := store.docs[providers.RateDocID("opencode-go/deepseek-v4.1-flash")].Rates()
	if err != nil || r.Output != 0.9 || r.Peak == nil {
		t.Fatalf("stored = %+v, %v, want the listed output and the stored surcharge", r, err)
	}
}

func TestDiscoverLeavesAnEqualPriceUnmarked(t *testing.T) {
	store := newFakeRates(providers.DefaultRateDocs())
	discoverFrom(t, http.StatusOK, fixture(t), store)
	store.added, store.marks = nil, map[string]string{}
	discoverFrom(t, http.StatusOK, fixture(t), store)
	if len(store.changed) != 0 || len(store.marks) != 0 {
		t.Fatalf("a second read of the same prices changed %v and marked %v", store.changed, store.marks)
	}
}

func TestDiscoverAddsNothingFromAListingItCannotUse(t *testing.T) {
	for _, tt := range []struct {
		name   string
		status int
		body   string
	}{
		{"unreadable", http.StatusInternalServerError, "oops"},
		{"empty", http.StatusOK, `{"data":[]}`},
		{"malformed", http.StatusOK, `{"data":[`},
		{"oversized", http.StatusOK, `{"data":[],"pad":"` + strings.Repeat("x", maxModelsBytes) + `"}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			store := newFakeRates(providers.DefaultRateDocs())
			discoverFrom(t, tt.status, tt.body, store)
			if len(store.added)+len(store.changed)+len(store.marks) != 0 {
				t.Fatalf("added %v, changed %v, marked %v", store.added, store.changed, store.marks)
			}
		})
	}
}

func TestDiscoverKeepsAModelTheListingDropped(t *testing.T) {
	store := newFakeRates(providers.DefaultRateDocs())
	discoverFrom(t, http.StatusOK, listing("glm", "chat", []string{"text"}, "1", "2"), store)
	if _, ok := store.docs[providers.RateDocID("opencode-go/glm-5.3")]; !ok {
		t.Fatal("a model the listing no longer holds lost its document")
	}
}

// withCost is a one-model list whose cost object is the given JSON text.
func withCost(id, family, cost string) string {
	return fmt.Sprintf(`{"data":[{"id":%q,"type":"chat","family":%q,"modalities":{"output":["text"]},"cost":%s}]}`, id, family, cost)
}

// storedCard is a catalogued model priced as given, with a cache write rate and an above tier.
func storedCard(model string) providers.RateDoc {
	r := providers.Rates{
		Input: 1, Output: 2, CacheRead: 0.1, CacheWrite: 0.25,
		Above: &providers.ContextTier{ContextTokens: 100000, Input: 2, Output: 4, CacheRead: 0.2, CacheWrite: 0.5},
	}
	return providers.RateDocOf(model, r)
}

func TestDiscoverGivesDeepseekModelsTheExistingPeak(t *testing.T) {
	store := newFakeRates(providers.DefaultRateDocs())
	discoverFrom(t, http.StatusOK, fixture(t), store)
	want, err := store.docs[providers.RateDocID("opencode-go/deepseek-v4.1-flash")].Rates()
	if err != nil || want.Peak == nil {
		t.Fatalf("existing card = %+v, %v", want, err)
	}
	for _, m := range []string{"opencode-go/deepseek-v4-pro", "opencode-go/deepseek-v4.1-flash-fast"} {
		r, err := store.docs[providers.RateDocID(m)].Rates()
		if err != nil || !reflect.DeepEqual(r.Peak, want.Peak) {
			t.Fatalf("%s peak = %+v, %v, want %+v", m, r.Peak, err, want.Peak)
		}
	}
}

func TestDiscoverSkipsASurchargeItCannotMap(t *testing.T) {
	for _, tt := range []struct{ name, multipliers string }{
		{"other days", `[{"when":{"utc_days":{"in":["sat"]},"any":[{"all":[{"utc_hours":{"gte":"01:00"}},{"utc_hours":{"lt":"04:00"}}]}]},"factor":2}]`},
		{"an unknown condition", `[{"when":{"region":"eu","utc_days":{"in":["mon","tue","wed","thu","fri"]},"any":[{"all":[{"utc_hours":{"gte":"01:00"}},{"utc_hours":{"lt":"04:00"}}]}]},"factor":2}]`},
		{"two multipliers", `[{"when":{"utc_days":{"in":["mon","tue","wed","thu","fri"]},"any":[{"all":[{"utc_hours":{"gte":"01:00"}},{"utc_hours":{"lt":"04:00"}}]}]},"factor":2},{"when":{"utc_days":{"in":["mon","tue","wed","thu","fri"]},"any":[{"all":[{"utc_hours":{"gte":"01:00"}},{"utc_hours":{"lt":"04:00"}}]}]},"factor":2}]`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			store := newFakeRates(nil)
			cost := `{"text":{"input":{"price":1},"output":{"price":2}},"multipliers":` + tt.multipliers + `}`
			discoverFrom(t, http.StatusOK, withCost("probe-1", "deepseek-flash", cost), store)
			if len(store.added) != 0 {
				t.Fatalf("added %v without its peak", store.added)
			}
		})
	}
}

func TestDiscoverNeverDegradesAStoredCard(t *testing.T) {
	const model = "opencode-go/probe-1"
	store := newFakeRates([]providers.RateDoc{storedCard(model)})
	// The same input and output prices, and no cache or tier to state.
	discoverFrom(t, http.StatusOK, withCost("probe-1", "glm", `{"text":{"input":{"price":1,"cache":{"write":{"5m":1}}},"output":{"price":2}}}`), store)
	if len(store.changed) != 0 || len(store.marks) != 0 {
		t.Fatalf("changed %v, marked %v, want nothing", store.changed, store.marks)
	}
	// A new input price changes it and keeps what the listing does not state.
	discoverFrom(t, http.StatusOK, withCost("probe-1", "glm", `{"text":{"input":{"price":1.5},"output":{"price":2}}}`), store)
	r, err := store.docs[providers.RateDocID(model)].Rates()
	if err != nil || r.Input != 1.5 || r.CacheRead != 0.1 || r.CacheWrite != 0.25 || r.Above == nil || r.Above.Output != 4 {
		t.Fatalf("stored = %+v, %v, want the new input and the stored cache and tier", r, err)
	}
}

func TestDiscoverLeavesACataloguedModelOfAnotherTypeAlone(t *testing.T) {
	store := newFakeRates([]providers.RateDoc{storedCard("opencode-go/probe-1")})
	discoverFrom(t, http.StatusOK, listing("kimi", "embedding", []string{"text"}, "9", "9"), store)
	if len(store.changed) != 0 {
		t.Fatalf("changed %v, want the hand-added model left alone", store.changed)
	}
}

func TestDiscoverUpdatesAStoredPeakOnlyWhenTheListingStatesADifferentOne(t *testing.T) {
	const model = "opencode-go/probe-1"
	peak := func(hours string) string {
		return `{"text":{"input":{"price":1},"output":{"price":2}},"multipliers":[{"when":{"utc_days":{"in":["mon","tue","wed","thu","fri"]},"any":[{"all":[{"utc_hours":{"gte":"01:00"}},{"utc_hours":{"lt":"` + hours + `"}}]}]},"factor":2}]}`
	}
	card := providers.RateDocOf(model, providers.Rates{Input: 1, Output: 2, Peak: &providers.Peak{Multiplier: 2, Hours: []providers.HourRange{{From: 1, To: 4}}}})
	store := newFakeRates([]providers.RateDoc{card})
	discoverFrom(t, http.StatusOK, withCost("probe-1", "deepseek-flash", peak("04:00")), store)
	if len(store.changed) != 0 {
		t.Fatalf("an equal peak changed %v", store.changed)
	}
	discoverFrom(t, http.StatusOK, withCost("probe-1", "deepseek-flash", peak("05:00")), store)
	r, _ := store.docs[providers.RateDocID(model)].Rates()
	if len(store.changed) != 1 || r.Peak == nil || r.Peak.Hours[0].To != 5 {
		t.Fatalf("changed %v, peak %+v, want the listed peak stored", store.changed, r.Peak)
	}
}

func TestDiscoverKeepsAStoredPeakAndTierTheListingDoesNotState(t *testing.T) {
	const model = "opencode-go/probe-1"
	card := storedCard(model)
	peaked := providers.Rates{Input: 1, Output: 2, CacheRead: 0.1, CacheWrite: 0.25, Peak: &providers.Peak{Multiplier: 2, Hours: []providers.HourRange{{From: 1, To: 4}}}}
	store := newFakeRates([]providers.RateDoc{providers.RateDocOf(model, peaked)})
	discoverFrom(t, http.StatusOK, withCost("probe-1", "glm", `{"text":{"input":{"price":1.5},"output":{"price":2}}}`), store)
	r, _ := store.docs[providers.RateDocID(model)].Rates()
	if r.Input != 1.5 || r.Peak == nil || r.Peak.Multiplier != 2 {
		t.Fatalf("stored = %+v, want the new input and the stored peak", r)
	}
	// A tier stated by price alone keeps the stored tier's cache rates.
	store = newFakeRates([]providers.RateDoc{card})
	tier := `{"text":{"input":{"price":1,"overrides":[{"when":{"context":{"gt":100000}},"price":3}]},"output":{"price":2}}}`
	discoverFrom(t, http.StatusOK, withCost("probe-1", "glm", tier), store)
	r, _ = store.docs[providers.RateDocID(model)].Rates()
	if r.Above == nil || r.Above.Input != 3 || r.Above.CacheRead != 0.2 || r.Above.CacheWrite != 0.5 || r.Above.Output != 4 {
		t.Fatalf("above = %+v, want the listed input over the stored tier's other rates", r.Above)
	}
}

func TestDiscoverFollowsACataloguedModelOfAnyFamilyAndPrice(t *testing.T) {
	const model = "opencode-go/probe-1"
	store := newFakeRates([]providers.RateDoc{providers.RateDocOf(model, providers.Rates{Input: 1, Output: 4})})
	discoverFrom(t, http.StatusOK, withCost("probe-1", "kimi", `{"text":{"input":{"price":1},"output":{"price":20}}}`), store)
	r, _ := store.docs[providers.RateDocID(model)].Rates()
	if r.Output != 20 || store.marks[model] != providers.MarkPriceChanged {
		t.Fatalf("stored output %v, marks %v, want 20 and price_changed", r.Output, store.marks)
	}
}

func TestDiscoverLeavesAStoredFreeModelAlone(t *testing.T) {
	store := newFakeRates([]providers.RateDoc{providers.RateDocOf("opencode-go/probe-1", providers.Rates{})})
	discoverFrom(t, http.StatusOK, withCost("probe-1", "glm", `{"text":{"input":{"price":1},"output":{"price":2}}}`), store)
	if len(store.changed) != 0 {
		t.Fatalf("changed %v, want the free-tier card left alone", store.changed)
	}
}
