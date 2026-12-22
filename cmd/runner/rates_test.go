package main

import (
	"bytes"
	"context"
	"log/slog"
	"slices"
	"strings"
	"testing"
)

func TestOnlyTheCommandsThatPriceRunsLoadTheCatalogue(t *testing.T) {
	var got []string
	for _, c := range registry {
		if c.usesRates {
			got = append(got, c.name)
		}
	}
	slices.Sort(got)
	want := []string{"build", "fix-round", "plan-stage", "plans-refresh", "record", "record-fix-rounds"}
	if !slices.Equal(got, want) {
		t.Fatalf("commands that load the catalogue = %v, want %v", got, want)
	}
}

func TestACommandThatUsesRatesLoadsTheCatalogueFromItsProjectBeforeItRuns(t *testing.T) {
	var order []string
	prior, priorLoader := registry, ratesLoader
	t.Cleanup(func() { registry, ratesLoader = prior, priorLoader })
	ratesLoader = func(_ context.Context, _ *slog.Logger, project string) { order = append(order, "load:"+project) }
	registry = append(slices.Clone(registry),
		command{name: "rates-probe", usesRates: true, run: func(context.Context, *slog.Logger, func(string) string, env, []string) error {
			order = append(order, "run")
			return nil
		}},
		command{name: "plain-probe", run: func(context.Context, *slog.Logger, func(string) string, env, []string) error {
			order = append(order, "plain")
			return nil
		}})
	getenv := func(k string) string {
		if k == "GOOGLE_CLOUD_PROJECT" {
			return "p"
		}
		return ""
	}
	for _, name := range []string{"rates-probe", "plain-probe"} {
		if err := run(context.Background(), slog.New(slog.DiscardHandler), []string{name}, getenv); err != nil {
			t.Fatal(err)
		}
	}
	if want := []string{"load:p", "run", "plain"}; !slices.Equal(order, want) {
		t.Fatalf("order = %v, want %v", order, want)
	}
}

func TestLoadRatesWithoutAProjectSaysSo(t *testing.T) {
	var logs bytes.Buffer
	loadRates(context.Background(), slog.New(slog.NewJSONHandler(&logs, nil)), "")
	if !strings.Contains(logs.String(), `"msg":"modelRatesUnread"`) || !strings.Contains(logs.String(), `"reason":"no-project"`) {
		t.Fatalf("log = %s, want modelRatesUnread reason=no-project", logs.String())
	}
}
