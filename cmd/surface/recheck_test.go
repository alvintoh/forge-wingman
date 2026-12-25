package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
	"github.com/alvintoh/forge-wingman/internal/webhook"
)

// stubWaker counts the wakes it is asked for and answers with err.
type stubWaker struct {
	wakes int
	err   error
}

func (s *stubWaker) Wake(context.Context) error {
	s.wakes++
	return s.err
}

// stubPollTimes answers with the times it holds and counts its reads.
type stubPollTimes struct {
	times dispatcher.PollTimes
	reads int
}

func (s *stubPollTimes) Times(context.Context) (dispatcher.PollTimes, error) {
	s.reads++
	return s.times, nil
}

// unreachableProjects lists octo/widget, reachable, and octo/gadget, whose last
// read was refused.
func unreachableProjects() *stubProjects {
	s := startableProjects()
	s.listed = append(s.listed, dispatcher.PhaseProject{Repository: "octo/gadget", AddedAt: projectsAt.Add(-time.Hour)})
	s.reaches["octo/gadget"] = dispatcher.RepoReach{Repository: "octo/gadget", Reason: dispatcher.ReachNotFound, CheckedAt: projectsAt}
	return s
}

func serveRecheck(s *stubProjects, recheck Recheck, contentType string) (*httptest.ResponseRecorder, *strings.Builder) {
	logger, logs := captureLogger()
	mux := newMux(Deps{SPA: fstest.MapFS{}, Logger: logger, Recheck: recheck, Projects: ProjectStores{
		Projects: s, Snapshots: s, Reaches: s, Blockers: s, Loads: s, Activity: s, Starts: s, Pauses: s, Adds: s, Removes: s, Names: s,
	}})
	req := httptest.NewRequest(http.MethodPost, "/api/projects/recheck", strings.NewReader("{}"))
	req.Header.Set("Content-Type", contentType)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec, logs
}

func decodeRecheck(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decoding %q: %v", rec.Body.String(), err)
	}
	return out
}

func TestRecheckWithEveryProjectReachableWakesNothing(t *testing.T) {
	waker, polls := &stubWaker{}, &stubPollTimes{}
	rec, _ := serveRecheck(startableProjects(), Recheck{Waker: waker, Polls: polls}, "application/json")
	if got := rec.Body.String(); strings.TrimSpace(got) != `{"woke":false}` {
		t.Fatalf("body = %s, want {\"woke\":false}", got)
	}
	if waker.wakes != 0 || polls.reads != 0 {
		t.Fatalf("wakes = %d, poll reads = %d, want none", waker.wakes, polls.reads)
	}
}

func TestRecheckWithAnUnreachableProjectWakesOnce(t *testing.T) {
	waker := &stubWaker{}
	polls := &stubPollTimes{times: dispatcher.PollTimes{LastPoll: projectsAt, WakeRequested: projectsAt.Add(-time.Minute)}}
	before := time.Now()
	out := decodeRecheck(t, first(serveRecheck(unreachableProjects(), Recheck{Waker: waker, Polls: polls}, "application/json")))
	if out["woke"] != true || out["pending"] != nil {
		t.Fatalf("body = %v, want woke and no pending", out)
	}
	at, err := time.Parse(time.RFC3339Nano, fmt.Sprint(out["wake_at"]))
	if err != nil || at.Before(before) {
		t.Fatalf("wake_at = %v (%v), want a time at or after %v", out["wake_at"], err, before)
	}
	if waker.wakes != 1 {
		t.Fatalf("wakes = %d, want 1", waker.wakes)
	}
}

func TestRecheckOfAProjectStillCheckingWakes(t *testing.T) {
	s := startableProjects()
	s.reaches = map[string]dispatcher.RepoReach{}
	waker := &stubWaker{}
	decodeRecheck(t, first(serveRecheck(s, Recheck{Waker: waker, Polls: &stubPollTimes{}}, "application/json")))
	if waker.wakes != 1 {
		t.Fatalf("wakes = %d, want 1", waker.wakes)
	}
}

func TestRecheckWithAWakePendingDoesNotWakeAgain(t *testing.T) {
	waker := &stubWaker{}
	wakeAt := projectsAt.Add(time.Minute)
	polls := &stubPollTimes{times: dispatcher.PollTimes{LastPoll: projectsAt, WakeRequested: wakeAt}}
	recheck := Recheck{Waker: waker, Polls: polls, Now: func() time.Time { return wakeAt.Add(time.Minute) }}
	out := decodeRecheck(t, first(serveRecheck(unreachableProjects(), recheck, "application/json")))
	if out["woke"] != false || out["pending"] != true || out["wake_at"] != wakeAt.Format(time.RFC3339Nano) {
		t.Fatalf("body = %v, want pending since %v", out, wakeAt)
	}
	if waker.wakes != 0 {
		t.Fatalf("wakes = %d, want 0", waker.wakes)
	}
}

func TestRecheckPendingWakeLastsFiveMinutes(t *testing.T) {
	now := projectsAt.Add(time.Hour)
	for _, tc := range []struct {
		name      string
		requested time.Duration
		wantWakes int
	}{
		{"requested 1m ago stays pending", time.Minute, 0},
		{"requested 6m ago is stale and wakes again", 6 * time.Minute, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			waker := &stubWaker{}
			polls := &stubPollTimes{times: dispatcher.PollTimes{LastPoll: projectsAt, WakeRequested: now.Add(-tc.requested)}}
			recheck := Recheck{Waker: waker, Polls: polls, Now: func() time.Time { return now }}
			out := decodeRecheck(t, first(serveRecheck(unreachableProjects(), recheck, "application/json")))
			if waker.wakes != tc.wantWakes || (out["woke"] == true) != (tc.wantWakes == 1) {
				t.Fatalf("wakes = %d, body = %v, want %d wakes", waker.wakes, out, tc.wantWakes)
			}
			if tc.wantWakes == 1 && out["wake_at"] != now.Format(time.RFC3339Nano) {
				t.Fatalf("wake_at = %v, want %v", out["wake_at"], now)
			}
		})
	}
}

func TestRecheckWhoseWakeWasNotRecordedStillReportsTheWake(t *testing.T) {
	waker := &stubWaker{err: fmt.Errorf("%w: deadline", webhook.ErrWakeNotRecorded)}
	rec, logs := serveRecheck(unreachableProjects(), Recheck{Waker: waker, Polls: &stubPollTimes{}}, "application/json")
	if out := decodeRecheck(t, rec); out["woke"] != true {
		t.Fatalf("body = %v, want woke", out)
	}
	if !strings.Contains(logs.String(), "msg=recheckWakeNotRecorded") {
		t.Fatalf("logs = %q, want recheckWakeNotRecorded", logs.String())
	}
}

func TestRecheckWhoseWakeFailedAnswers502(t *testing.T) {
	waker := &stubWaker{err: errors.New("starting the dispatcher: Cloud Run answered 403 Forbidden")}
	rec, logs := serveRecheck(unreachableProjects(), Recheck{Waker: waker, Polls: &stubPollTimes{}}, "application/json")
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(logs.String(), "msg=recheckWakeFailed") {
		t.Fatalf("logs = %q, want recheckWakeFailed", logs.String())
	}
}

func TestRecheckRefusals(t *testing.T) {
	for _, tc := range []struct {
		name        string
		recheck     Recheck
		contentType string
		want        int
	}{
		{"no run endpoint", Recheck{}, "application/json", http.StatusServiceUnavailable},
		{"not JSON", Recheck{Waker: &stubWaker{}, Polls: &stubPollTimes{}}, "text/plain", http.StatusUnsupportedMediaType},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec, _ := serveRecheck(unreachableProjects(), tc.recheck, tc.contentType)
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d: %s", rec.Code, tc.want, rec.Body.String())
			}
			if w, ok := tc.recheck.Waker.(*stubWaker); ok && w.wakes != 0 {
				t.Fatalf("wakes = %d, want 0", w.wakes)
			}
		})
	}
}

// first drops the logs serveRecheck returns beside the response.
func first(rec *httptest.ResponseRecorder, _ *strings.Builder) *httptest.ResponseRecorder {
	return rec
}
