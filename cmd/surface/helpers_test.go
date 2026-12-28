package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
	"github.com/alvintoh/forge-wingman/internal/store"
)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// captureLogger is a logger whose output the caller reads from the builder
// returned beside it.
func captureLogger() (*slog.Logger, *strings.Builder) {
	var logs strings.Builder
	return slog.New(slog.NewTextHandler(&logs, nil)), &logs
}

// stubMeasured is a MeasuredReader that answers with the merges it holds, or the
// error it was given.
type stubMeasured struct {
	merges []dispatcher.Sample
	err    error
	// limit is the cap the last read asked for.
	limit int
}

func (s *stubMeasured) Recent(_ context.Context, limit int) ([]dispatcher.Sample, error) {
	s.limit = limit
	if s.err != nil {
		return nil, s.err
	}
	return s.merges, nil
}

// stubOpenRewrites is an OpenRewriteReader that answers with the PRs it holds,
// or the error it was given.
type stubOpenRewrites struct {
	prs []dispatcher.OpenRewrite
	err error
}

func (s *stubOpenRewrites) Read(context.Context) ([]dispatcher.OpenRewrite, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.prs, nil
}

// getAutonomyWithOpen serves target over the open record given and fails unless
// it answers 200.
func getAutonomyWithOpen(t *testing.T, reader MeasuredReader, open OpenRewriteReader, target string) *httptest.ResponseRecorder {
	t.Helper()
	mux := newMux(Deps{
		SPA: fstest.MapFS{}, Logger: discardLogger(), Measured: reader, OpenRewrites: open,
	})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("%s = %d, want %d: %s", target, rec.Code, http.StatusOK, rec.Body.String())
	}
	return rec
}

// serveAutonomy serves target through the mux and leaves the status to the caller.
func serveAutonomy(reader MeasuredReader, switches AutoMergeStore, target string) *httptest.ResponseRecorder {
	mux := newMux(Deps{SPA: fstest.MapFS{}, Logger: discardLogger(), Measured: reader, AutoMerge: switches})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
	return rec
}

// getAutonomyAt serves target and fails unless it answers 200.
func getAutonomyAt(t *testing.T, reader MeasuredReader, switches AutoMergeStore, target string) *httptest.ResponseRecorder {
	t.Helper()
	rec := serveAutonomy(reader, switches, target)
	if rec.Code != http.StatusOK {
		t.Fatalf("%s = %d, want %d: %s", target, rec.Code, http.StatusOK, rec.Body.String())
	}
	return rec
}

// getAutonomy serves the unscoped endpoint and fails unless it answers 200.
func getAutonomy(t *testing.T, reader *stubMeasured) *httptest.ResponseRecorder {
	t.Helper()
	return getAutonomyAt(t, reader, nil, "/api/autonomy")
}

// stubAutoMerge is an AutoMergeStore that answers with the settings it holds,
// recording what a write set them to.
type stubAutoMerge struct {
	enabled        bool
	escaped        dispatcher.MergeEscape
	repositories   map[string]bool
	frontEnd       map[string]bool
	frontEndSeeded bool
	readErr        error
	setErr         error
	// choices is each repository auto-merge choice a write saved, as repository:choice.
	choices   []string
	choiceErr error
	// frontEnds is each repository front-end choice a write saved, as repository:choice.
	frontEnds   []string
	frontEndErr error
	// seeded is each surface seed call, as repositories|paths.
	seeded []string
	// reads is how many times the settings were read.
	reads int
	// setAt is when the last write happened, zero while none did.
	setAt time.Time
}

func (s *stubAutoMerge) Read(context.Context) (store.AutoMergeSetting, error) {
	s.reads++
	if s.readErr != nil {
		return store.AutoMergeSetting{}, s.readErr
	}
	return store.AutoMergeSetting{
		Enabled:        s.enabled,
		Escaped:        s.escaped,
		Repositories:   s.repositories,
		FrontEnd:       s.frontEnd,
		FrontEndSeeded: s.frontEndSeeded,
	}, nil
}

func (s *stubAutoMerge) SetEnabled(_ context.Context, enabled bool, at time.Time) error {
	if s.setErr != nil {
		return s.setErr
	}
	s.enabled, s.setAt = enabled, at
	if enabled {
		s.escaped = dispatcher.MergeEscape{}
	}
	return nil
}

// SetRepositoryEnabled saves the choice under the lower-case repository, as the store does.
func (s *stubAutoMerge) SetRepositoryEnabled(_ context.Context, repository string, enabled bool) error {
	if s.choiceErr != nil {
		return s.choiceErr
	}
	if s.repositories == nil {
		s.repositories = map[string]bool{}
	}
	s.repositories[strings.ToLower(repository)] = enabled
	s.choices = append(s.choices, fmt.Sprintf("%s:%t", repository, enabled))
	return nil
}

// SeedFrontEndChoices records the seed call the surface makes.
func (s *stubAutoMerge) SeedFrontEndChoices(_ context.Context, repositories []string, frontEndPaths string) error {
	if s.frontEndErr != nil {
		return s.frontEndErr
	}
	s.seeded = append(s.seeded, fmt.Sprintf("%v|%s", repositories, frontEndPaths))
	return nil
}

// SetRepositoryFrontEndEnabled saves the front-end choice under the lower-case repository.
func (s *stubAutoMerge) SetRepositoryFrontEndEnabled(_ context.Context, repository string, enabled bool) error {
	if s.frontEndErr != nil {
		return s.frontEndErr
	}
	if s.choiceErr != nil {
		return s.choiceErr
	}
	if s.frontEnd == nil {
		s.frontEnd = map[string]bool{}
	}
	s.frontEnd[strings.ToLower(repository)] = enabled
	s.frontEnds = append(s.frontEnds, fmt.Sprintf("%s:%t", repository, enabled))
	return nil
}

// measuredAt is when the merges the auto-merge tests read merged.
func measuredAt() time.Time { return time.Date(2026, 10, 18, 9, 0, 0, 0, time.UTC) }

// withoutEnv unsets key for the test and restores its previous value.
func withoutEnv(t *testing.T, key string) {
	t.Helper()
	previous, had := os.LookupEnv(key)
	if err := os.Unsetenv(key); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if had {
			_ = os.Setenv(key, previous)
		} else {
			_ = os.Unsetenv(key)
		}
	})
}
