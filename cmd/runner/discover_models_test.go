package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"testing"

	"github.com/alvintoh/forge-wingman/internal/planrefresh"
	"github.com/alvintoh/forge-wingman/internal/providers"
	"github.com/alvintoh/forge-wingman/internal/runner"
)

// countingRates fails every write and counts them.
type countingRates struct{ writes int }

func (c *countingRates) ReadRates(context.Context) ([]providers.RateDoc, error) { return nil, nil }

func (c *countingRates) AddRate(context.Context, providers.RateDoc) (bool, error) {
	c.writes++
	return false, errors.New("write failed")
}

func (c *countingRates) ChangeRate(context.Context, providers.RateDoc) error {
	c.writes++
	return errors.New("write failed")
}

func discovererOver(status int, body string, rates planrefresh.RateStore) planrefresh.Discoverer {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	return planrefresh.Discoverer{
		Vendor: planrefresh.Vendor{HTTP: srv.Client(), Base: func(string) string { return srv.URL }},
		Rates:  rates,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

func TestDiscoverModelsIsNotAFailureWhenTheVendorListCannotBeRead(t *testing.T) {
	rates := &countingRates{}
	d := discovererOver(http.StatusBadGateway, "down", rates)
	if err := discoverModels(context.Background(), slog.New(slog.NewTextHandler(io.Discard, nil)), d, ""); err != nil {
		t.Fatalf("discoverModels = %v, want nil so the plan facts stand", err)
	}
	if rates.writes != 0 {
		t.Fatalf("%d writes from a listing that could not be read", rates.writes)
	}
}

func TestDiscoverModelsReportsACatalogueThatCannotBeWritten(t *testing.T) {
	body := `{"data":[{"id":"glm-9","type":"chat","family":"glm","modalities":{"output":["text"]},"cost":{"text":{"input":{"price":1},"output":{"price":2}}}}]}`
	d := discovererOver(http.StatusOK, body, &countingRates{})
	if err := discoverModels(context.Background(), slog.New(slog.NewTextHandler(io.Discard, nil)), d, "opencode-go"); err == nil {
		t.Fatal("discoverModels = nil, want the failed write")
	}
}

// memRates is a catalogue in memory: a RateStore for discovery and a RateSource for the loader.
type memRates struct{ docs map[string]providers.RateDoc }

func newMemRates() *memRates {
	m := &memRates{docs: map[string]providers.RateDoc{}}
	for _, d := range providers.DefaultRateDocs() {
		d.DocID = providers.RateDocID(d.Model)
		m.docs[d.DocID] = d
	}
	return m
}

func (m *memRates) ReadRates(context.Context) ([]providers.RateDoc, error) {
	var docs []providers.RateDoc
	for _, d := range m.docs {
		docs = append(docs, d)
	}
	return docs, nil
}

func (m *memRates) SeedRates(context.Context, []providers.RateDoc) error { return nil }

func (m *memRates) AddRate(_ context.Context, d providers.RateDoc) (bool, error) {
	d.DocID = providers.RateDocID(d.Model)
	m.docs[d.DocID] = d
	return true, nil
}

func (m *memRates) ChangeRate(context.Context, providers.RateDoc) error { return nil }

func TestADiscoveredModelIsChoosableAndNeverADefault(t *testing.T) {
	body, err := os.ReadFile("../../internal/planrefresh/testdata/opencode-go-models.json")
	if err != nil {
		t.Fatal(err)
	}
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	t.Cleanup(func() { providers.NewLoader(newMemRates(), quiet).Load(context.Background()) })
	plan, build, review := runner.DefaultPlanModel(), runner.DefaultModel(), runner.DefaultReviewModels()

	rates := newMemRates()
	if err := discoverModels(context.Background(), quiet, discovererOver(http.StatusOK, string(body), rates), "opencode-go"); err != nil {
		t.Fatal(err)
	}
	providers.NewLoader(rates, quiet).Load(context.Background())

	if runner.DefaultPlanModel() != plan || runner.DefaultModel() != build || !slices.Equal(runner.DefaultReviewModels(), review) {
		t.Fatal("discovery changed a phase's default model")
	}
	if !slices.Contains(runner.ChoiceModels(), "opencode-go/glm-5.4") {
		t.Fatalf("choices = %v, want the discovered model offered", runner.ChoiceModels())
	}
	if err := runner.ValidateModelChoice(runner.ModelChoice{Build: "opencode-go/glm-5.4"}); err != nil {
		t.Fatalf("choosing the discovered model: %v", err)
	}
}
