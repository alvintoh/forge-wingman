package store

import (
	"context"
	"log/slog"
	"os"
	"sync"
	"testing"

	"cloud.google.com/go/firestore"

	prov "github.com/alvintoh/forge-wingman/internal/providers"
)

// modelRatesOver returns a ModelRates over an emptied emulator collection.
func modelRatesOver(t *testing.T) (*ModelRates, *firestore.Client) {
	t.Helper()
	if os.Getenv("FIRESTORE_EMULATOR_HOST") == "" {
		t.Skip("FIRESTORE_EMULATOR_HOST is not set")
	}
	client, err := firestore.NewClient(context.Background(), "forge-wingman-test")
	if err != nil {
		t.Fatal(err)
	}
	clear := func() {
		ctx := context.Background()
		refs, _ := client.Collection(modelRatesCollection).DocumentRefs(ctx).GetAll()
		for _, ref := range refs {
			_, _ = ref.Delete(ctx)
		}
	}
	clear()
	t.Cleanup(func() { clear(); _ = client.Close() })
	return NewModelRates(client), client
}

func TestSeedRatesWritesOneDocumentPerModelUnderItsEscapedID(t *testing.T) {
	m, client := modelRatesOver(t)
	ctx := context.Background()
	if err := m.SeedRates(ctx, prov.DefaultRateDocs()); err != nil {
		t.Fatal(err)
	}
	snap, err := client.Collection(modelRatesCollection).Doc("opencode-go%2Fglm-5.3").Get(ctx)
	if err != nil {
		t.Fatalf("no document under the escaped id: %v", err)
	}
	var d prov.RateDoc
	if err := snap.DataTo(&d); err != nil || d.Model != "opencode-go/glm-5.3" {
		t.Fatalf("document = %+v, %v, want the model in its field", d, err)
	}
	docs, err := m.ReadRates(ctx)
	if err != nil || len(docs) != len(prov.DefaultRateDocs()) {
		t.Fatalf("read %d documents, %v, want %d", len(docs), err, len(prov.DefaultRateDocs()))
	}
}

func TestSeedRatesNeverOverwritesAndNeverDeletes(t *testing.T) {
	m, client := modelRatesOver(t)
	ctx := context.Background()
	if err := m.SeedRates(ctx, prov.DefaultRateDocs()); err != nil {
		t.Fatal(err)
	}
	ref := client.Collection(modelRatesCollection).Doc("opencode-go%2Fglm-5.3")
	if _, err := ref.Update(ctx, []firestore.Update{{Path: "input_usd_per_mtok", Value: 99.0}}); err != nil {
		t.Fatal(err)
	}
	extra := prov.DefaultRateDocs()[0]
	extra.Model = "opencode-go/only-in-firestore"
	if err := m.SeedRates(ctx, []prov.RateDoc{extra}); err != nil {
		t.Fatal(err)
	}
	if err := m.SeedRates(ctx, prov.DefaultRateDocs()); err != nil {
		t.Fatalf("seeding over existing documents failed: %v", err)
	}
	snap, err := ref.Get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var d prov.RateDoc
	if err := snap.DataTo(&d); err != nil || *d.Input != 99 {
		t.Fatalf("input = %v, %v, want the edited 99 kept", d.Input, err)
	}
	docs, _ := m.ReadRates(ctx)
	if want := len(prov.DefaultRateDocs()) + 1; len(docs) != want {
		t.Fatalf("documents = %d, want %d: a model the file does not hold was deleted", len(docs), want)
	}
}

func TestSeedRatesIsSafeWhenSeedersRace(t *testing.T) {
	m, _ := modelRatesOver(t)
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- m.SeedRates(context.Background(), prov.DefaultRateDocs())
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("a racing seeder failed: %v", err)
		}
	}
	if docs, _ := m.ReadRates(context.Background()); len(docs) != len(prov.DefaultRateDocs()) {
		t.Fatalf("documents = %d after the race, want exactly the file's %d", len(docs), len(prov.DefaultRateDocs()))
	}
}

func TestSeedRatesIsAllOrNothing(t *testing.T) {
	m, client := modelRatesOver(t)
	ctx := context.Background()
	held := prov.DefaultRateDocs()[len(prov.DefaultRateDocs())-1]
	if _, err := client.Collection(modelRatesCollection).Doc(prov.RateDocID(held.Model)).Create(ctx, held); err != nil {
		t.Fatal(err)
	}
	if err := m.SeedRates(ctx, prov.DefaultRateDocs()); err != nil {
		t.Fatalf("a seed that lost to another seeder failed: %v", err)
	}
	if docs, _ := m.ReadRates(ctx); len(docs) != 1 {
		t.Fatalf("documents = %d, want only the one already there: a losing seed left the collection partly filled", len(docs))
	}
}

func TestReadRatesReturnsAnUndecodableDocumentWithItsModelFromItsID(t *testing.T) {
	m, client := modelRatesOver(t)
	ctx := context.Background()
	id := prov.RateDocID("opencode-go/glm-5.3")
	if _, err := client.Collection(modelRatesCollection).Doc(id).Set(ctx, map[string]any{"model": "opencode-go/glm-5.3", "input_usd_per_mtok": "free"}); err != nil {
		t.Fatal(err)
	}
	docs, err := m.ReadRates(ctx)
	if err != nil || len(docs) != 1 {
		t.Fatalf("read %d documents, %v, want the one", len(docs), err)
	}
	if d := docs[0]; !d.Undecodable || d.Model != "opencode-go/glm-5.3" || d.DocID != id {
		t.Fatalf("document = %+v, want it marked undecodable with the model taken from its id", d)
	}
}

func TestLoaderOverTheCollectionSeedsAnEmptyOneAndSkipsABadDocument(t *testing.T) {
	m, client := modelRatesOver(t)
	ctx := context.Background()
	prior, _ := prov.RatesFor("opencode-go/glm-5.3")
	l := prov.NewLoader(m, slog.New(slog.DiscardHandler))
	got := l.Load(ctx)
	if r, ok := got.RatesFor("opencode-go/glm-5.3"); !ok || r.Input != prior.Input {
		t.Fatalf("seeded rates = %+v, %v, want the file's %+v", r, ok, prior)
	}
	if _, err := client.Collection(modelRatesCollection).Doc("opencode-go%2Fglm-5.3").Update(ctx, []firestore.Update{{Path: "output_usd_per_mtok", Value: -1.0}}); err != nil {
		t.Fatal(err)
	}
	l2 := prov.NewLoader(m, slog.New(slog.DiscardHandler))
	if r, _ := l2.Load(ctx).RatesFor("opencode-go/glm-5.3"); r.Output != prior.Output {
		t.Fatalf("output = %v, want the file's %v kept under a refused document", r.Output, prior.Output)
	}
}

func rateDocFor(model string, input, output float64) prov.RateDoc {
	zero := 0.0
	return prov.RateDoc{Model: model, Input: &input, Output: &output, CacheRead: &zero, CacheWrite: &zero}
}

func clearMarkers(t *testing.T, client *firestore.Client) {
	t.Helper()
	_, _ = modelMarkersDoc(client).Delete(context.Background())
}

func TestAddRateCreatesAndMarksNewButNeverOverwrites(t *testing.T) {
	m, client := modelRatesOver(t)
	clearMarkers(t, client)
	t.Cleanup(func() { clearMarkers(t, client) })
	ctx := context.Background()
	created, err := m.AddRate(ctx, rateDocFor("opencode-go/glm-9", 1, 2))
	if err != nil || !created {
		t.Fatalf("AddRate = %v, %v, want created", created, err)
	}
	created, err = m.AddRate(ctx, rateDocFor("opencode-go/glm-9", 7, 9))
	if err != nil || created {
		t.Fatalf("second AddRate = %v, %v, want not created", created, err)
	}
	docs, _ := m.ReadRates(ctx)
	if len(docs) != 1 || *docs[0].Input != 1 {
		t.Fatalf("documents = %+v, want the first one untouched", docs)
	}
	marks, err := NewModelMarkers(client).Read(ctx)
	if err != nil || marks["opencode-go/glm-9"] != prov.MarkNew {
		t.Fatalf("marks = %v, %v, want new", marks, err)
	}
}

func TestChangeRateMarksPriceChangedAndKeepsNew(t *testing.T) {
	m, client := modelRatesOver(t)
	clearMarkers(t, client)
	t.Cleanup(func() { clearMarkers(t, client) })
	ctx := context.Background()
	if _, err := m.AddRate(ctx, rateDocFor("opencode-go/new-1", 1, 2)); err != nil {
		t.Fatal(err)
	}
	if err := m.SeedRates(ctx, []prov.RateDoc{rateDocFor("opencode-go/old-1", 1, 2)}); err != nil {
		t.Fatal(err)
	}
	for _, model := range []string{"opencode-go/new-1", "opencode-go/old-1"} {
		if err := m.ChangeRate(ctx, rateDocFor(model, 3, 4)); err != nil {
			t.Fatal(err)
		}
	}
	marks, _ := NewModelMarkers(client).Read(ctx)
	if marks["opencode-go/new-1"] != prov.MarkNew || marks["opencode-go/old-1"] != prov.MarkPriceChanged {
		t.Fatalf("marks = %v, want new kept and old price_changed", marks)
	}
	docs, _ := m.ReadRates(ctx)
	for _, d := range docs {
		if *d.Input != 3 {
			t.Fatalf("%s input = %v, want the changed rate", d.Model, *d.Input)
		}
	}
}

func TestClearOnSaveClearsPriceChangedAndTheChosenNew(t *testing.T) {
	m, client := modelRatesOver(t)
	clearMarkers(t, client)
	t.Cleanup(func() { clearMarkers(t, client) })
	ctx := context.Background()
	for _, model := range []string{"opencode-go/a-1", "opencode-go/b-1"} {
		if _, err := m.AddRate(ctx, rateDocFor(model, 1, 2)); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.SeedRates(ctx, []prov.RateDoc{rateDocFor("opencode-go/c-1", 1, 2)}); err != nil {
		t.Fatal(err)
	}
	if err := m.ChangeRate(ctx, rateDocFor("opencode-go/c-1", 2, 3)); err != nil {
		t.Fatal(err)
	}
	markers := NewModelMarkers(client)
	if err := markers.ClearOnSave(ctx, []string{"opencode-go/a-1"}); err != nil {
		t.Fatal(err)
	}
	marks, _ := markers.Read(ctx)
	if len(marks) != 1 || marks["opencode-go/b-1"] != prov.MarkNew {
		t.Fatalf("marks = %v, want only the unchosen new mark left", marks)
	}
}
