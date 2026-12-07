package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
)

// stubReviewWIP is a ReviewWIPStore answering with the value it holds, and
// recording what it was set to.
type stubReviewWIP struct {
	n       int
	saved   bool
	setAt   time.Time
	readErr error
	setErr  error
}

func (s *stubReviewWIP) Saved(context.Context) (int, bool, error) {
	if s.readErr != nil {
		return 0, false, s.readErr
	}
	return s.n, s.saved, nil
}

func (s *stubReviewWIP) Set(_ context.Context, n int, at time.Time) error {
	if s.setErr != nil {
		return s.setErr
	}
	s.n, s.saved, s.setAt = n, true, at
	return nil
}

// hangingReviewWIP is a store whose read hangs until its context is done, the
// shape a store that stops answering takes.
type hangingReviewWIP struct{}

func (hangingReviewWIP) Saved(ctx context.Context) (int, bool, error) {
	<-ctx.Done()
	return 0, false, ctx.Err()
}

func (hangingReviewWIP) Set(context.Context, int, time.Time) error { return nil }

// reviewWIPMux serves the mux with store behind the review-wip endpoint, env as
// the dispatcher settings the fallback reads, and logger where the handler
// reports.
func reviewWIPMux(store ReviewWIPStore, env map[string]string, logger *slog.Logger) *http.ServeMux {
	return newMux(Deps{SPA: fstest.MapFS{}, Logger: logger, ReviewWIP: store,
		Getenv: func(key string) string { return env[key] }})
}

// getReviewWIP reads the endpoint and leaves the status to the caller.
func getReviewWIP(t *testing.T, store ReviewWIPStore, env map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	return getReviewWIPWithLogger(t, store, env, discardLogger())
}

// getReviewWIPWithLogger reads the endpoint with logger reporting for it.
func getReviewWIPWithLogger(t *testing.T, store ReviewWIPStore, env map[string]string, logger *slog.Logger) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	reviewWIPMux(store, env, logger).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/review-wip", nil))
	return rec
}

// postReviewWIP posts body to the endpoint under contentType, empty for a
// request carrying no content type at all.
func postReviewWIP(t *testing.T, mux *http.ServeMux, contentType, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/review-wip", strings.NewReader(body))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

// decodeReviewWIP reads the value an answered endpoint carries, failing unless
// it answered 200.
func decodeReviewWIP(t *testing.T, rec *httptest.ResponseRecorder) int {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d: %s", rec.Code, http.StatusOK, rec.Body.String())
	}
	var got reviewWIPResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	return got.ReviewWIP
}

func TestReviewWIPServesTheSavedValue(t *testing.T) {
	store := &stubReviewWIP{n: 8, saved: true}
	if got := decodeReviewWIP(t, getReviewWIP(t, store, nil)); got != 8 {
		t.Fatalf("review WIP = %d, want the saved 8", got)
	}
}

// TestReviewWIPServesTheEnvironmentWhileNoneIsSaved: the environment's value
// stands until the owner saves one.
func TestReviewWIPServesTheEnvironmentWhileNoneIsSaved(t *testing.T) {
	env := map[string]string{"WINGMAN_REVIEW_WIP": "7"}
	if got := decodeReviewWIP(t, getReviewWIP(t, &stubReviewWIP{}, env)); got != 7 {
		t.Fatalf("review WIP = %d, want the environment's 7", got)
	}
}

func TestReviewWIPServesTheDefaultWhileNoneIsSaved(t *testing.T) {
	if got := decodeReviewWIP(t, getReviewWIP(t, &stubReviewWIP{}, nil)); got != 3 {
		t.Fatalf("review WIP = %d, want the default 3", got)
	}
}

// TestReviewWIPServesTheEnvironmentWithoutAStore: the environment's value is
// the effective one, so the endpoint answers it without a store as the views do.
func TestReviewWIPServesTheEnvironmentWithoutAStore(t *testing.T) {
	env := map[string]string{"WINGMAN_REVIEW_WIP": "7"}
	if got := decodeReviewWIP(t, getReviewWIP(t, nil, env)); got != 7 {
		t.Fatalf("review WIP = %d, want the environment's 7", got)
	}
}

// TestReviewWIPFallsBackToTheEnvironmentWhenTheSavedValueCannotBeRead: a read
// the endpoint cannot answer leaves the environment's value standing, logged.
func TestReviewWIPFallsBackToTheEnvironmentWhenTheSavedValueCannotBeRead(t *testing.T) {
	logger, logs := captureLogger()
	store := &stubReviewWIP{readErr: errors.New("no document")}
	env := map[string]string{"WINGMAN_REVIEW_WIP": "7"}
	if got := decodeReviewWIP(t, getReviewWIPWithLogger(t, store, env, logger)); got != 7 {
		t.Fatalf("review WIP = %d, want the environment's 7", got)
	}
	if !strings.Contains(logs.String(), "reviewWIPNotRead") {
		t.Fatalf("no reviewWIPNotRead line in:\n%s", logs.String())
	}
}

// TestReviewWIPFallsBackToTheEnvironmentForAValueOutOfRange reports a stored
// value the setting cannot hold as the environment's, never as written, logged.
func TestReviewWIPFallsBackToTheEnvironmentForAValueOutOfRange(t *testing.T) {
	logger, logs := captureLogger()
	env := map[string]string{"WINGMAN_REVIEW_WIP": "7"}
	for _, n := range []int{0, -3, dispatcher.MaxReviewWIP + 1} {
		store := &stubReviewWIP{n: n, saved: true}
		if got := decodeReviewWIP(t, getReviewWIPWithLogger(t, store, env, logger)); got != 7 {
			t.Fatalf("review WIP = %d for a saved %d, want the environment's 7", got, n)
		}
	}
	if !strings.Contains(logs.String(), "reviewWIPOutOfRange") {
		t.Fatalf("no reviewWIPOutOfRange line in:\n%s", logs.String())
	}
}

// TestReviewWIPServesASaveDespiteAnUnusableEnvironment: an unusable
// WINGMAN_REVIEW_WIP is only the fallback, so it must not mask a saved value.
func TestReviewWIPServesASaveDespiteAnUnusableEnvironment(t *testing.T) {
	store := &stubReviewWIP{n: 8, saved: true}
	for _, value := range []string{"zero", strconv.Itoa(dispatcher.MaxReviewWIP + 1)} {
		env := map[string]string{"WINGMAN_REVIEW_WIP": value}
		if got := decodeReviewWIP(t, getReviewWIP(t, store, env)); got != 8 {
			t.Fatalf("%q: review WIP = %d, want the saved 8", value, got)
		}
	}
}

func TestReviewWIPReportsAnUnusableEnvironment(t *testing.T) {
	for _, value := range []string{"zero", strconv.Itoa(dispatcher.MaxReviewWIP + 1)} {
		env := map[string]string{"WINGMAN_REVIEW_WIP": value}
		if rec := getReviewWIP(t, &stubReviewWIP{}, env); rec.Code != http.StatusInternalServerError {
			t.Fatalf("%q: status = %d, want %d", value, rec.Code, http.StatusInternalServerError)
		}
	}
}

func TestSetReviewWIPNeedsAStore(t *testing.T) {
	rec := postReviewWIP(t, reviewWIPMux(nil, nil, discardLogger()), "application/json", `{"review_wip": 8}`)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusServiceUnavailable)
	}
}

func TestSetReviewWIPSavesAWholeNumberInRange(t *testing.T) {
	store := &stubReviewWIP{}
	mux := reviewWIPMux(store, nil, discardLogger())
	for _, n := range []int{dispatcher.MinReviewWIP, 8, dispatcher.MaxReviewWIP} {
		rec := postReviewWIP(t, mux, "application/json", fmt.Sprintf(`{"review_wip": %d}`, n))
		if got := decodeReviewWIP(t, rec); got != n || store.n != n || !store.saved {
			t.Fatalf("answered %d, stored %d saved %v, want %d", got, store.n, store.saved, n)
		}
		if store.setAt.IsZero() {
			t.Fatalf("%d was saved without recording when", n)
		}
	}
}

// TestSetReviewWIPIsWhatTheGetServes reads a save back through the endpoint the
// views read.
func TestSetReviewWIPIsWhatTheGetServes(t *testing.T) {
	store := &stubReviewWIP{}
	if rec := postReviewWIP(t, reviewWIPMux(store, nil, discardLogger()), "application/json", `{"review_wip": 9}`); rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d: %s", rec.Code, http.StatusOK, rec.Body.String())
	}
	if got := decodeReviewWIP(t, getReviewWIP(t, store, nil)); got != 9 {
		t.Fatalf("review WIP = %d, want the saved 9", got)
	}
}

func TestSetReviewWIPRefusesAValueOutsideTheRange(t *testing.T) {
	for _, n := range []int{0, -1, dispatcher.MaxReviewWIP + 1} {
		body := fmt.Sprintf(`{"review_wip": %d}`, n)
		store := &stubReviewWIP{}
		rec := postReviewWIP(t, reviewWIPMux(store, nil, discardLogger()), "application/json", body)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s = %d, want %d", body, rec.Code, http.StatusBadRequest)
		}
		if store.saved || !store.setAt.IsZero() {
			t.Fatalf("%s saved %d at %v, want nothing written", body, store.n, store.setAt)
		}
	}
}

// TestSetReviewWIPRefusesABodyThatNamesNothing: a body that is not JSON naming
// the value answers 400, and a non-JSON content type is refused as every
// sibling write is.
func TestSetReviewWIPRefusesABodyThatNamesNothing(t *testing.T) {
	for _, body := range []string{`{}`, `{"review_wip": "eight"}`, `{"review_wip": 1.5}`, `not json`} {
		if rec := postReviewWIP(t, reviewWIPMux(&stubReviewWIP{}, nil, discardLogger()), "application/json", body); rec.Code != http.StatusBadRequest {
			t.Fatalf("%s = %d, want %d", body, rec.Code, http.StatusBadRequest)
		}
	}
	rec := postReviewWIP(t, reviewWIPMux(&stubReviewWIP{}, nil, discardLogger()), "text/plain", `{"review_wip": 8}`)
	if rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("a text body = %d, want %d", rec.Code, http.StatusUnsupportedMediaType)
	}
}

func TestSetReviewWIPReportsAWriteFailure(t *testing.T) {
	store := &stubReviewWIP{setErr: errors.New("the write failed")}
	rec := postReviewWIP(t, reviewWIPMux(store, nil, discardLogger()), "application/json", `{"review_wip": 8}`)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusInternalServerError)
	}
}
