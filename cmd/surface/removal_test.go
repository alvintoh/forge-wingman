package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/alvintoh/forge-wingman/internal/runner"
	"github.com/alvintoh/forge-wingman/internal/store"
)

// stubRemoves answers a removal as the store does: each known run records the
// request unless the error it holds refuses it, and an unknown run is absent.
type stubRemoves struct {
	runs     map[string]error
	byStatus map[string]string
	removals []string
}

func (s *stubRemoves) RecordRemove(_ context.Context, id string, attempt int, by string, _ time.Time) (string, error) {
	err, ok := s.runs[id]
	if !ok {
		return "", runner.ErrRecordNotFound
	}
	if err != nil {
		return "", err
	}
	s.removals = append(s.removals, fmt.Sprintf("%s#%d@%s", id, attempt, by))
	if status, ok := s.byStatus[id]; ok {
		return status, nil
	}
	return store.RemoveRequested, nil
}

func postRemoval(t *testing.T, d Deps, run, contentType, body, email string) *httptest.ResponseRecorder {
	t.Helper()
	d.SPA, d.Logger = fstest.MapFS{}, cmp.Or(d.Logger, discardLogger())
	req := httptest.NewRequest(http.MethodPost, "/api/runs/"+run+"/remove", strings.NewReader(body))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if email != "" {
		req = withEmail(req, email)
	}
	rec := httptest.NewRecorder()
	newMux(d).ServeHTTP(rec, req)
	return rec
}

const removeBody = `{"attempt":2}`

func TestRemoveRecordsTheRequestAndTheSignedInOwner(t *testing.T) {
	removes := &stubRemoves{runs: map[string]error{"r1": nil}}
	rec := postRemoval(t, Deps{Removes: removes}, "r1", "application/json", removeBody, "owner@example.com")
	if rec.Code != http.StatusOK || rec.Body.String() != "{\"status\":\"requested\"}\n" {
		t.Fatalf("answer = %d %s, want the request recorded", rec.Code, rec.Body.String())
	}
	if want := []string{"r1#2@owner@example.com"}; !slices.Equal(removes.removals, want) {
		t.Fatalf("removals = %v, want %v", removes.removals, want)
	}
}

func TestRemoveRecordsTheAssertionsOwnerNotTheBodys(t *testing.T) {
	removes := &stubRemoves{runs: map[string]error{"r1": nil}}
	rec := postRemoval(t, Deps{Removes: removes}, "r1", "application/json",
		`{"attempt":2,"by":"someone@evil.example"}`, "owner@example.com")
	if rec.Code != http.StatusOK {
		t.Fatalf("answer = %d %s", rec.Code, rec.Body.String())
	}
	if want := []string{"r1#2@owner@example.com"}; !slices.Equal(removes.removals, want) {
		t.Fatalf("removals = %v, want the assertion's address and not the body's", removes.removals)
	}
}

func TestRemoveWithoutASignedInOwnerIsRefusedAndWritesNothing(t *testing.T) {
	removes := &stubRemoves{runs: map[string]error{"r1": nil}}
	rec := postRemoval(t, Deps{Removes: removes}, "r1", "application/json", removeBody, "")
	if rec.Code != http.StatusUnauthorized || len(removes.removals) != 0 {
		t.Fatalf("answer = %d %s, removals %v, want a 401 and no request", rec.Code, rec.Body.String(), removes.removals)
	}
}

func TestRemoveWithoutAJSONBodyIsRefused(t *testing.T) {
	removes := &stubRemoves{runs: map[string]error{"r1": nil}}
	rec := postRemoval(t, Deps{Removes: removes}, "r1", "application/x-www-form-urlencoded", "", "owner@example.com")
	if rec.Code != http.StatusUnsupportedMediaType || len(removes.removals) != 0 {
		t.Fatalf("answer = %d %s, removals %v, want a 415 and no request", rec.Code, rec.Body.String(), removes.removals)
	}
}

func TestRemoveAnswersAlreadyRequestedAndAlreadyRemoved(t *testing.T) {
	for status, want := range map[string]string{
		store.RemoveAlreadyRequested: "already-requested",
		store.RemoveAlreadyRemoved:   "already-removed",
	} {
		removes := &stubRemoves{
			runs:     map[string]error{"r1": nil},
			byStatus: map[string]string{"r1": status},
		}
		rec := postRemoval(t, Deps{Removes: removes}, "r1", "application/json", removeBody, "owner@example.com")
		if rec.Code != http.StatusOK || rec.Body.String() != "{\"status\":\""+want+"\"}\n" {
			t.Fatalf("answer = %d %s, want %s", rec.Code, rec.Body.String(), want)
		}
	}
}

func TestRemoveOfARunNotRunningIsRefused(t *testing.T) {
	removes := &stubRemoves{runs: map[string]error{"r1": fmt.Errorf("wrapping: %w", store.ErrRunNotRunning)}}
	rec := postRemoval(t, Deps{Removes: removes}, "r1", "application/json", removeBody, "owner@example.com")
	if rec.Code != http.StatusConflict || rec.Body.String() != "{\"reason\":\"not-running\"}\n" {
		t.Fatalf("answer = %d %s, want a not-running refusal", rec.Code, rec.Body.String())
	}
}

func TestRemoveOfARunOnALaterAttemptIsRefused(t *testing.T) {
	removes := &stubRemoves{runs: map[string]error{"r1": store.ErrAttemptMoved}}
	rec := postRemoval(t, Deps{Removes: removes}, "r1", "application/json", removeBody, "owner@example.com")
	if rec.Code != http.StatusConflict || rec.Body.String() != "{\"reason\":\"attempt-moved\"}\n" {
		t.Fatalf("answer = %d %s, want an attempt-moved refusal", rec.Code, rec.Body.String())
	}
}

func TestRemoveWithoutTheAttemptItSawIsRefused(t *testing.T) {
	for _, body := range []string{"", "{}", `{"attempt":-1}`, `{"attempt":"2"}`} {
		removes := &stubRemoves{runs: map[string]error{"r1": nil}}
		rec := postRemoval(t, Deps{Removes: removes}, "r1", "application/json", body, "owner@example.com")
		if rec.Code != http.StatusBadRequest || len(removes.removals) != 0 {
			t.Fatalf("body %q: answer = %d, removals %v, want a 400 and no request", body, rec.Code, removes.removals)
		}
	}
}

func TestRemoveWakesTheDispatcherOnceForANewRequest(t *testing.T) {
	for _, tc := range []struct {
		status  string
		wakeErr error
		wakes   int
	}{
		{store.RemoveRequested, nil, 1},
		{store.RemoveRequested, errors.New("cloud run is down"), 1},
		{store.RemoveAlreadyRequested, nil, 0},
	} {
		waker := &stubWaker{err: tc.wakeErr}
		removes := &stubRemoves{runs: map[string]error{"r1": nil}, byStatus: map[string]string{"r1": tc.status}}
		rec := postRemoval(t, Deps{Removes: removes, Recheck: Recheck{Waker: waker}}, "r1", "application/json", removeBody, "owner@example.com")
		if rec.Code != http.StatusOK || waker.wakes != tc.wakes {
			t.Fatalf("%s, wake error %v: answer = %d with %d wakes, want 200 with %d", tc.status, tc.wakeErr, rec.Code, waker.wakes, tc.wakes)
		}
	}
}

func TestRemoveOfAnUnknownRunIsNotFound(t *testing.T) {
	rec := postRemoval(t, Deps{Removes: &stubRemoves{}}, "absent", "application/json", removeBody, "owner@example.com")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("answer = %d %s, want a 404", rec.Code, rec.Body.String())
	}
}

func TestRemoveWithoutAStoreIsUnavailable(t *testing.T) {
	rec := postRemoval(t, Deps{}, "r1", "application/json", removeBody, "owner@example.com")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("answer = %d %s, want a 503", rec.Code, rec.Body.String())
	}
}

func TestRemoveReportsAStoreItCannotWrite(t *testing.T) {
	var log strings.Builder
	removes := &stubRemoves{runs: map[string]error{"r1": errors.New("firestore unreachable")}}
	rec := postRemoval(t, Deps{Removes: removes, Logger: slog.New(slog.NewTextHandler(&log, nil))},
		"r1", "application/json", removeBody, "owner@example.com")
	if rec.Code != http.StatusInternalServerError || !strings.Contains(log.String(), "ownerRemoveNotRecorded") {
		t.Fatalf("answer = %d %s, log = %q, want a 500 naming ownerRemoveNotRecorded", rec.Code, rec.Body.String(), log.String())
	}
}

func TestRemoveStatusesAreTheStringsThePageSwitchesOn(t *testing.T) {
	for got, want := range map[string]string{
		store.RemoveRequested:        "requested",
		store.RemoveAlreadyRequested: "already-requested",
		store.RemoveAlreadyRemoved:   "already-removed",
		refusedNotRunning:            "not-running",
	} {
		if got != want {
			t.Errorf("status %q, want %q", got, want)
		}
	}
}
