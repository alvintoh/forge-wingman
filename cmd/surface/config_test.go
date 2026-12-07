package main

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
	"github.com/alvintoh/forge-wingman/internal/runner"
)

// getConfig reads the configuration through the endpoint with env as the
// service's environment.
func getConfig(t *testing.T, env map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	getenv := func(k string) string { return env[k] }
	mux := newMux(Deps{SPA: fstest.MapFS{}, Logger: discardLogger(), Getenv: getenv})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/config", nil))
	return rec
}

func decodeConfig(t *testing.T, rec *httptest.ResponseRecorder) configResponse {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body)
	}
	var got configResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	return got
}

func TestConfigServesTheDefaultsForAnEmptyEnvironment(t *testing.T) {
	got := decodeConfig(t, getConfig(t, nil)).Concurrency
	if want := (configConcurrency{ReviewWIP: 3, PlatformCap: 20, PollMinutes: 15}); got != want {
		t.Fatalf("concurrency = %+v, want %+v", got, want)
	}
}

// configWith reads the configuration through the endpoint with interval as
// the owner's poll interval store.
func configWith(t *testing.T, interval PollIntervalStore) configConcurrency {
	t.Helper()
	mux := newMux(Deps{SPA: fstest.MapFS{}, Logger: discardLogger(), Getenv: func(string) string { return "" }, PollInterval: interval})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/config", nil))
	return decodeConfig(t, rec).Concurrency
}

func TestConfigServesTheSavedPollInterval(t *testing.T) {
	if got := configWith(t, &stubPollInterval{n: 10}).PollMinutes; got != 10 {
		t.Fatalf("poll minutes = %d, want the saved 10", got)
	}
}

// TestConfigServesFifteenWhenThePollIntervalCannotBeRead reports the interval
// the dispatcher falls back to rather than failing the whole configuration.
func TestConfigServesFifteenWhenThePollIntervalCannotBeRead(t *testing.T) {
	if got := configWith(t, &stubPollInterval{readErr: errors.New("no document")}).PollMinutes; got != 15 {
		t.Fatalf("poll minutes = %d, want the fallback 15", got)
	}
}

func TestConfigServesAnOverriddenSetting(t *testing.T) {
	got := decodeConfig(t, getConfig(t, map[string]string{"WINGMAN_REVIEW_WIP": "5"})).Concurrency
	if got.ReviewWIP != 5 || got.PlatformCap != 20 {
		t.Fatalf("concurrency = %+v, want review WIP 5 beside the default platform cap", got)
	}
}

// configWithReviewWIP reads the configuration with store behind the owner's
// saved Review WIP, env as the service's environment, and logger reporting for
// the endpoint.
func configWithReviewWIP(t *testing.T, store ReviewWIPStore, env map[string]string, logger *slog.Logger) configConcurrency {
	t.Helper()
	mux := newMux(Deps{SPA: fstest.MapFS{}, Logger: logger, ReviewWIP: store,
		Getenv: func(k string) string { return env[k] }})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/config", nil))
	return decodeConfig(t, rec).Concurrency
}

func TestConfigServesTheSavedReviewWIP(t *testing.T) {
	got := configWithReviewWIP(t, &stubReviewWIP{n: 8, saved: true}, map[string]string{"WINGMAN_REVIEW_WIP": "5"}, discardLogger())
	if got.ReviewWIP != 8 {
		t.Fatalf("review WIP = %d, want the saved 8 over the environment's 5", got.ReviewWIP)
	}
}

// TestConfigServesASavedReviewWIPDespiteAnUnusableEnvironment: an unusable
// WINGMAN_REVIEW_WIP is only the fallback, so it must not mask a saved value.
func TestConfigServesASavedReviewWIPDespiteAnUnusableEnvironment(t *testing.T) {
	for _, value := range []string{"zero", strconv.Itoa(dispatcher.MaxReviewWIP + 1)} {
		got := configWithReviewWIP(t, &stubReviewWIP{n: 8, saved: true}, map[string]string{"WINGMAN_REVIEW_WIP": value}, discardLogger())
		if got.ReviewWIP != 8 {
			t.Fatalf("%q: review WIP = %d, want the saved 8", value, got.ReviewWIP)
		}
	}
}

// TestConfigFallsBackToTheEnvironmentWhenTheSavedReviewWIPCannotBeRead: the
// read failure is logged and the environment's value served.
func TestConfigFallsBackToTheEnvironmentWhenTheSavedReviewWIPCannotBeRead(t *testing.T) {
	logger, logs := captureLogger()
	got := configWithReviewWIP(t, &stubReviewWIP{readErr: errors.New("no document")}, map[string]string{"WINGMAN_REVIEW_WIP": "5"}, logger)
	if got.ReviewWIP != 5 {
		t.Fatalf("review WIP = %d, want the environment's 5", got.ReviewWIP)
	}
	if !strings.Contains(logs.String(), "reviewWIPNotRead") {
		t.Fatalf("no reviewWIPNotRead line in:\n%s", logs.String())
	}
}

// TestConfigFallsBackToTheEnvironmentWhenTheSaveReadHangs: a store that stops
// answering is cut off by the read's timeout, and the page still serves the
// environment's value.
func TestConfigFallsBackToTheEnvironmentWhenTheSaveReadHangs(t *testing.T) {
	previous := reviewWIPTimeout
	reviewWIPTimeout = 20 * time.Millisecond
	t.Cleanup(func() { reviewWIPTimeout = previous })
	logger, logs := captureLogger()
	got := configWithReviewWIP(t, hangingReviewWIP{}, map[string]string{"WINGMAN_REVIEW_WIP": "5"}, logger)
	if got.ReviewWIP != 5 {
		t.Fatalf("review WIP = %d, want the environment's 5", got.ReviewWIP)
	}
	if !strings.Contains(logs.String(), "reviewWIPNotRead") {
		t.Fatalf("no reviewWIPNotRead line in:\n%s", logs.String())
	}
}

func TestConfigReadsTheProcessEnvironmentWithoutAnInjectedReader(t *testing.T) {
	t.Setenv("WINGMAN_REVIEW_WIP", "7")
	mux := newMux(Deps{SPA: fstest.MapFS{}, Logger: discardLogger()})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/config", nil))
	if got := decodeConfig(t, rec).Concurrency.ReviewWIP; got != 7 {
		t.Fatalf("review WIP = %d, want 7 from the process environment", got)
	}
}

func TestConfigAnswers500ForAnUnusableSetting(t *testing.T) {
	for _, value := range []string{"many", strconv.Itoa(dispatcher.MaxReviewWIP + 1)} {
		if rec := getConfig(t, map[string]string{"WINGMAN_REVIEW_WIP": value}); rec.Code != http.StatusInternalServerError {
			t.Fatalf("%q: status = %d, want 500", value, rec.Code)
		}
	}
}

func TestConfigNamesEachPhasesDefaultModel(t *testing.T) {
	got := decodeConfig(t, getConfig(t, nil)).Phases
	want := []configPhase{
		{Phase: "plan", Model: runner.DefaultPlanModel()},
		{Phase: "build", Model: runner.DefaultModel()},
		{Phase: "review", Model: runner.DefaultReviewModels()[0]},
	}
	if len(got) != len(want) {
		t.Fatalf("phases = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("phases = %+v, want %+v", got, want)
		}
	}
}

func TestConfigHasAPeakWindowEntryForEachPhasesModel(t *testing.T) {
	got := decodeConfig(t, getConfig(t, nil))
	for _, phase := range got.Phases {
		if !slices.ContainsFunc(got.PeakWindows, func(m peakModel) bool { return m.Model == phase.Model }) {
			t.Errorf("no peak window entry for the %s phase's model %s", phase.Phase, phase.Model)
		}
	}
}

func TestConfigCarriesThePeakWindowOfAModelThatPricesPeak(t *testing.T) {
	for _, m := range decodeConfig(t, getConfig(t, nil)).PeakWindows {
		if m.Model != peakModelID {
			continue
		}
		if !m.Priced || m.Peak == nil || m.Peak.Multiplier != 2 || len(m.Peak.Hours) == 0 {
			t.Fatalf("%s = %+v, want a priced peak window at twice the price", peakModelID, m)
		}
		return
	}
	t.Fatalf("no peak window for %s", peakModelID)
}
