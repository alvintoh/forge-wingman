package main

import (
	"context"
	"log/slog"
	"slices"
	"testing"

	"github.com/alvintoh/forge-wingman/internal/providers"
	"github.com/alvintoh/forge-wingman/internal/runner"
)

// oneModelAdded is a RateSource holding the file's documents and one model more.
type oneModelAdded struct{}

func (oneModelAdded) ReadRates(context.Context) ([]providers.RateDoc, error) {
	docs := providers.DefaultRateDocs()
	extra := docs[0]
	for _, d := range docs {
		if d.Model == "opencode-go/glm-5.3" {
			extra = d
		}
	}
	extra.Model = "opencode-go/new-model-9"
	extra.DocID = providers.RateDocID(extra.Model)
	return append(docs, extra), nil
}

func (oneModelAdded) SeedRates(context.Context, []providers.RateDoc) error { return nil }

func TestInstalledRatesReachThePollConfigsBuildCandidates(t *testing.T) {
	rates := map[string]providers.Rates{}
	for _, plan := range providers.Plans() {
		for _, model := range providers.RatedModels(plan) {
			rates[model], _ = providers.RatesFor(model)
		}
	}
	file := providers.NewCatalogue(rates)
	t.Cleanup(func() { providers.SetCatalogue(file) })
	installRates(context.Background(), slog.New(slog.DiscardHandler), oneModelAdded{})
	c := pollConfig(context.Background(), slog.New(slog.DiscardHandler), &stubFacts{}, config{}, nil, nil, runner.DefaultModel(), nil)
	if !slices.Contains(c.BuildCandidates, "opencode-go/new-model-9") {
		t.Fatalf("BuildCandidates = %v, want the model the collection added", c.BuildCandidates)
	}
}
