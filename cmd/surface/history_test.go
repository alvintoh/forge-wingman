package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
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

// stubHistory is a RunHistoryReader that answers with the runs it holds, scoped
// or not: the store matches the repository, so the runs given are its own.
type stubHistory struct {
	runs  []store.SettledRun
	err   error
	limit int
	// reads is each read asked for, the repository a scoped one named or "*".
	reads []string
}

func (s *stubHistory) RecentSettled(_ context.Context, limit int) ([]store.SettledRun, error) {
	s.reads = append(s.reads, "*")
	return s.answer(limit)
}

func (s *stubHistory) RecentSettledFor(_ context.Context, repo string, limit int) ([]store.SettledRun, error) {
	s.reads = append(s.reads, repo)
	return s.answer(limit)
}

func (s *stubHistory) answer(limit int) ([]store.SettledRun, error) {
	s.limit = limit
	if s.err != nil {
		return nil, s.err
	}
	return s.runs, nil
}

func historyMux(reader RunHistoryReader) *http.ServeMux {
	return newMux(Deps{SPA: fstest.MapFS{}, Logger: discardLogger(), History: reader})
}

// TestRunKindPlacesEveryOutcomeInOneKindWithItsWords asserts each way a run
// settles lands in the kind and words the strip draws and reads.
func TestRunKindPlacesEveryOutcomeInOneKindWithItsWords(t *testing.T) {
	tests := []struct {
		name  string
		run   store.SettledRun
		kind  string
		words string
	}{
		{"merged", store.SettledRun{Merged: true, Outcome: runner.OutcomePROpened}, "merged", "merged"},
		{"merged beats a wait reason", store.SettledRun{Merged: true, Outcome: runner.OutcomePROpened, WaitReason: runner.WaitDraft}, "merged", "merged"},
		{"merged beats the owner's cancel", store.SettledRun{Merged: true, Cancelled: true, Outcome: runner.OutcomePROpened}, "merged", "merged"},
		{"removed by the owner", store.SettledRun{Outcome: runner.OutcomePROpened, WaitReason: runner.WaitSizeL, Cancelled: true}, "cancelled", "removed by you"},
		{"a stopped run removed by the owner", store.SettledRun{Outcome: runner.OutcomeAgentFailed, StopReason: runner.StopAgentExit, Cancelled: true}, "cancelled", "removed by you"},
		{"a running run removed by the owner", store.SettledRun{Outcome: runner.OutcomeStopped, Removed: true}, "cancelled", "removed by you"},
		{"a run removed after it opened a PR keeps its PR", store.SettledRun{Outcome: runner.OutcomePROpened, Removed: true}, "pr-open", "PR open, waiting on you"},
		{"a run removed after it merged stays merged", store.SettledRun{Outcome: runner.OutcomePROpened, Removed: true, Merged: true}, "merged", "merged"},
		{"a run removed after no changes keeps its result", store.SettledRun{Outcome: runner.OutcomeNoChanges, Removed: true}, "no-changes", "ended with no changes"},
		{"open PR on an unconfirmed decision", store.SettledRun{Outcome: runner.OutcomePROpened, WaitReason: runner.WaitUnconfirmedDecision}, "decision", "stopped at an unconfirmed decision"},
		{"open draft PR", store.SettledRun{Outcome: runner.OutcomePROpened, WaitReason: runner.WaitDraft}, "draft", "draft PR with open boxes"},
		{"open PR waiting for review", store.SettledRun{Outcome: runner.OutcomePROpened, WaitReason: runner.WaitSizeL}, "pr-open", "PR open, waiting on you"},
		{"open PR with no reason", store.SettledRun{Outcome: runner.OutcomePROpened}, "pr-open", "PR open, waiting on you"},
		{"budget stop", store.SettledRun{Outcome: runner.OutcomeBudgetStop}, "allowance", "stopped, allowance spent"},
		{"allowance exhausted", store.SettledRun{Outcome: runner.OutcomeStopped, StopReason: runner.StopAllowanceExhausted}, "allowance", "stopped, allowance spent"},
		{"credential absent", store.SettledRun{Outcome: runner.OutcomeStopped, StopReason: runner.StopCredentialAbsent}, "credential", "stopped, credential missing"},
		{"provider setting", store.SettledRun{Outcome: runner.OutcomeStopped, StopReason: runner.StopProviderSetting}, "failed", "stopped, a provider setting refused the model"},
		{"owner never answered", store.SettledRun{Outcome: runner.OutcomeStopped, StopReason: runner.StopWaitingOnOwner}, "decision", "stopped at an unconfirmed decision"},
		{"no changes", store.SettledRun{Outcome: runner.OutcomeNoChanges}, "no-changes", "ended with no changes"},
		{"stopped", store.SettledRun{Outcome: runner.OutcomeStopped, StopReason: runner.StopAgentExit}, "failed", "failed"},
		{"agent failed", store.SettledRun{Outcome: runner.OutcomeAgentFailed}, "failed", "failed"},
		{"infra failure", store.SettledRun{Outcome: runner.OutcomeInfraFailure}, "failed", "failed"},
		{"built with no PR", store.SettledRun{Outcome: runner.OutcomeBuilt}, "other", "ended without a PR"},
		{"unknown outcome", store.SettledRun{Outcome: "something-new"}, "other", "ended without a PR"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			kind, words := runKind(tt.run)
			if kind != tt.kind || words != tt.words {
				t.Errorf("runKind = %q, %q, want %q, %q", kind, words, tt.kind, tt.words)
			}
		})
	}
}

// TestRunHistoryListsTheRunsOldestFirstWithKindWordsAndTheMergedCount asserts
// the endpoint reverses the store's newest-first rows into the strip's order,
// counts the merged ones from those same rows and asks for twenty.
func TestRunHistoryListsTheRunsOldestFirstWithKindWordsAndTheMergedCount(t *testing.T) {
	at := time.Date(2026, 10, 20, 9, 0, 0, 0, time.UTC)
	reader := &stubHistory{runs: []store.SettledRun{
		{Run: "run-3", Ticket: "ABC-3", Repo: "octo/scratch", Outcome: runner.OutcomePROpened, Merged: true, SettledAt: at.Add(2 * time.Hour)},
		{Run: "run-2", Ticket: "ABC-2", Repo: "octo/other", Outcome: runner.OutcomeBudgetStop, SettledAt: at.Add(time.Hour)},
		{Run: "run-1", Ticket: "ABC-1", Outcome: runner.OutcomePROpened, Merged: true, SettledAt: at},
	}}
	rec := httptest.NewRecorder()
	historyMux(reader).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/run-history", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d: %s", rec.Code, http.StatusOK, rec.Body.String())
	}
	if reader.limit != 30 {
		t.Errorf("asked for %d runs, want 30", reader.limit)
	}

	var body struct {
		Runs   []map[string]any `json:"runs"`
		Merged int              `json:"merged"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Merged != 2 {
		t.Errorf("merged = %d, want 2", body.Merged)
	}
	var order, repos []string
	for _, run := range body.Runs {
		order = append(order, fmt.Sprint(run["run"], ":", run["kind"], ":", run["words"]))
		repos = append(repos, fmt.Sprint(run["repo"]))
	}
	want := "run-1:merged:merged run-2:allowance:stopped, allowance spent run-3:merged:merged"
	if got := strings.Join(order, " "); got != want {
		t.Errorf("runs = %q, want %q", got, want)
	}
	if wantRepos := []string{"", "octo/other", "octo/scratch"}; !slices.Equal(repos, wantRepos) {
		t.Errorf("repos = %q, want %q", repos, wantRepos)
	}
	if body.Runs[0]["ticket"] != "ABC-1" || body.Runs[0]["settled_at"] != "2026-10-20T09:00:00Z" {
		t.Errorf("first run = %v, want its ticket and settlement time", body.Runs[0])
	}
	// Only these keys can reach a reader; ticket text is not among them.
	for _, run := range body.Runs {
		if gotKeys, wantKeys := slices.Sorted(maps.Keys(run)), []string{"kind", "repo", "run", "settled_at", "ticket", "words"}; !slices.Equal(gotKeys, wantKeys) {
			t.Errorf("run keys = %v, want %v", gotKeys, wantKeys)
		}
	}
}

// TestRunHistoryServesAnEmptyRepoForARowThatRecordsNone asserts a run with no
// repository is still listed, carrying an empty repo rather than no key.
func TestRunHistoryServesAnEmptyRepoForARowThatRecordsNone(t *testing.T) {
	reader := &stubHistory{runs: []store.SettledRun{
		{Run: "r1", Ticket: "ABC-1", Outcome: runner.OutcomeNoChanges, SettledAt: time.Date(2026, 10, 20, 9, 0, 0, 0, time.UTC)},
	}}
	rec := httptest.NewRecorder()
	historyMux(reader).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/run-history", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	want := `{"runs":[{"run":"r1","ticket":"ABC-1","repo":"","kind":"no-changes","words":"ended with no changes","settled_at":"2026-10-20T09:00:00Z"}],"merged":0}` + "\n"
	if got := rec.Body.String(); got != want {
		t.Errorf("body = %s, want %s", got, want)
	}
}

func TestRunHistoryRefusesAWriteMethod(t *testing.T) {
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		rec := httptest.NewRecorder()
		historyMux(&stubHistory{}).ServeHTTP(rec, httptest.NewRequest(method, "/api/run-history", strings.NewReader(`{}`)))
		if rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s = %d, want %d", method, rec.Code, http.StatusMethodNotAllowed)
		}
	}
}

func TestRunHistoryWithoutAStoreIsUnavailable(t *testing.T) {
	rec := httptest.NewRecorder()
	historyMux(nil).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/run-history", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusServiceUnavailable)
	}
}

// TestRunHistoryWithNoSettledRunListsNone asserts an empty history answers with
// an empty list and a zero count rather than a null.
func TestRunHistoryWithNoSettledRunListsNone(t *testing.T) {
	rec := httptest.NewRecorder()
	historyMux(&stubHistory{}).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/run-history", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	if got, want := rec.Body.String(), "{\"runs\":[],\"merged\":0}\n"; got != want {
		t.Errorf("body = %q, want %q", got, want)
	}
}

func TestRunHistoryReportsAStoreItCannotRead(t *testing.T) {
	var log strings.Builder
	mux := newMux(Deps{
		SPA:     fstest.MapFS{},
		Logger:  slog.New(slog.NewTextHandler(&log, nil)),
		History: &stubHistory{err: errors.New("firestore unreachable")},
	})

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/run-history", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusInternalServerError)
	}
	if strings.Contains(rec.Body.String(), "firestore unreachable") {
		t.Errorf("body leaks the store's error: %q", rec.Body.String())
	}
	if !strings.Contains(log.String(), "runHistoryNotRead") || !strings.Contains(log.String(), "firestore unreachable") {
		t.Errorf("log = %q, want the token and the error", log.String())
	}
}

// TestRunHistoryScopedToARepository asserts a repo parameter reads that
// repository's own settled runs, as named, the store matching its case; that no
// parameter reads every repository's; that a repository with no run lists none;
// and that a malformed one is a 400 before the store is read.
func TestRunHistoryScopedToARepository(t *testing.T) {
	at := time.Date(2026, 10, 20, 9, 0, 0, 0, time.UTC)
	scratch := []store.SettledRun{
		{Run: "run-2", Ticket: "ABC-2", Repo: "octo/scratch", Outcome: runner.OutcomePROpened, Merged: true, SettledAt: at.Add(time.Hour)},
		{Run: "run-1", Ticket: "ABC-1", Repo: "octo/scratch", Outcome: runner.OutcomeNoChanges, SettledAt: at},
	}
	tests := []struct {
		name   string
		target string
		runs   []store.SettledRun
		status int
		reads  []string
		body   string
	}{
		{"no repo reads every repository", "/api/run-history", scratch, http.StatusOK, []string{"*"},
			`{"runs":[{"run":"run-1","ticket":"ABC-1","repo":"octo/scratch","kind":"no-changes","words":"ended with no changes","settled_at":"2026-10-20T09:00:00Z"},{"run":"run-2","ticket":"ABC-2","repo":"octo/scratch","kind":"merged","words":"merged","settled_at":"2026-10-20T10:00:00Z"}],"merged":1}`},
		{"a repository in another case", "/api/run-history?repo=Octo/Scratch", scratch, http.StatusOK, []string{"Octo/Scratch"},
			`{"runs":[{"run":"run-1","ticket":"ABC-1","repo":"octo/scratch","kind":"no-changes","words":"ended with no changes","settled_at":"2026-10-20T09:00:00Z"},{"run":"run-2","ticket":"ABC-2","repo":"octo/scratch","kind":"merged","words":"merged","settled_at":"2026-10-20T10:00:00Z"}],"merged":1}`},
		{"a repository with no run", "/api/run-history?repo=octo/missing", nil, http.StatusOK, []string{"octo/missing"},
			`{"runs":[],"merged":0}`},
		{"a malformed repository", "/api/run-history?repo=widget", scratch, http.StatusBadRequest, nil,
			"repo is not one owner/name repository"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reader := &stubHistory{runs: tt.runs}
			rec := httptest.NewRecorder()
			historyMux(reader).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tt.target, nil))
			if rec.Code != tt.status {
				t.Fatalf("status = %d, want %d: %s", rec.Code, tt.status, rec.Body.String())
			}
			if got := strings.TrimSpace(rec.Body.String()); got != tt.body {
				t.Errorf("body = %s, want %s", got, tt.body)
			}
			if !slices.Equal(reader.reads, tt.reads) {
				t.Errorf("reads = %q, want %q", reader.reads, tt.reads)
			}
			if tt.reads != nil && reader.limit != historyLimit {
				t.Errorf("asked for %d runs, want %d", reader.limit, historyLimit)
			}
		})
	}
}
