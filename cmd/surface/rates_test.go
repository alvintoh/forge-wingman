package main

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/alvintoh/forge-wingman/internal/providers"
)

// countingRates is a RateSource that holds the file's documents and counts reads.
type countingRates struct{ reads int }

func (c *countingRates) ReadRates(context.Context) ([]providers.RateDoc, error) {
	c.reads++
	return providers.DefaultRateDocs(), nil
}

func (c *countingRates) SeedRates(context.Context, []providers.RateDoc) error { return nil }

func TestWithRatesLoadsTheCatalogueForAPIRequestsOnly(t *testing.T) {
	src := &countingRates{}
	h := withRates(providers.NewLoader(src, slog.New(slog.DiscardHandler)), http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if src.reads != 0 {
		t.Fatalf("reads = %d after /healthz, want 0", src.reads)
	}
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/plans", nil))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/peak", nil))
	if src.reads != 1 {
		t.Fatalf("reads = %d after two API requests, want 1: the loader keeps a good read", src.reads)
	}
}
