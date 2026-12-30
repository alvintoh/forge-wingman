package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/fstest"
	"time"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
)

type stubGitHubMinutes struct {
	pauses []dispatcher.GitHubMinutesPause
	err    error
}

func (s *stubGitHubMinutes) Pauses(context.Context) ([]dispatcher.GitHubMinutesPause, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.pauses, nil
}

func TestGitHubMinutesServesOnlyActivePauses(t *testing.T) {
	now := time.Now().UTC()
	future := now.Add(24 * time.Hour)
	past := now.Add(-time.Hour)
	reader := &stubGitHubMinutes{pauses: []dispatcher.GitHubMinutesPause{
		{Account: "octo", Reason: "GitHub Actions minutes are used up", PausedAt: now.Add(-time.Hour), Until: future},
		{Account: "old", Reason: "GitHub Actions minutes are used up", PausedAt: now.Add(-48 * time.Hour), Until: past},
	}}
	mux := newMux(Deps{SPA: fstest.MapFS{}, Logger: discardLogger(), GitHubMinutes: reader})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/github-minutes", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	var got githubMinutesResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Pauses) != 1 || got.Pauses[0].Account != "octo" ||
		got.Pauses[0].Reason != "GitHub Actions minutes are used up" ||
		!got.Pauses[0].Until.Equal(future) {
		t.Fatalf("response = %+v, want only the active pause", got)
	}
}

func TestGitHubMinutesAnswers503WithoutAStoreAnd500OnReadFailure(t *testing.T) {
	for name, deps := range map[string]Deps{
		"no store":    {SPA: fstest.MapFS{}, Logger: discardLogger()},
		"failed read": {
			SPA: fstest.MapFS{}, Logger: discardLogger(),
			GitHubMinutes: &stubGitHubMinutes{err: errors.New("firestore unavailable")},
		},
	} {
		t.Run(name, func(t *testing.T) {
			want := http.StatusInternalServerError
			if name == "no store" {
				want = http.StatusServiceUnavailable
			}
			rec := httptest.NewRecorder()
			newMux(deps).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/github-minutes", nil))
			if rec.Code != want {
				t.Fatalf("status = %d, want %d: %s", rec.Code, want, rec.Body.String())
			}
		})
	}
}
