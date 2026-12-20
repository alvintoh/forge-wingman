package main

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
)

// serveNoTouch serves target through the mux with reader behind it.
func serveNoTouch(reader MeasuredReader, target string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	newMux(Deps{SPA: fstest.MapFS{}, Logger: discardLogger(), Measured: reader}).
		ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
	return rec
}

// getNoTouch serves the endpoint over samples and fails unless it answers 200,
// returning the body as served.
func getNoTouch(t *testing.T, samples []dispatcher.Sample) string {
	t.Helper()
	rec := serveNoTouch(&stubMeasured{merges: samples}, "/api/no-touch")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d: %s", rec.Code, http.StatusOK, rec.Body.String())
	}
	return strings.TrimSpace(rec.Body.String())
}

// merges is n copies of s.
func merges(n int, s dispatcher.Sample) []dispatcher.Sample {
	out := make([]dispatcher.Sample, n)
	for i := range out {
		out[i] = s
	}
	return out
}

var (
	untouched  = dispatcher.Sample{Repo: "octo/api", MergedBy: "forge-wingman[bot]"}
	ownerMerge = dispatcher.Sample{Repo: "octo/api", MergedBy: "alvintoh"}
)

// noTouchBody is the served body for two windows, a rate written as null or its value.
func noTouchBody(recent, baseline string) string {
	return `{"recent":` + recent + `,"baseline":` + baseline + `}`
}

// TestNoTouchCountsTheNewest30AndTheNewest100 asserts Recent is the first 30
// counted PRs, Baseline the first 100 and includes them, and a PR past the
// hundredth is in neither.
func TestNoTouchCountsTheNewest30AndTheNewest100(t *testing.T) {
	samples := append(merges(30, untouched), merges(70, ownerMerge)...)
	samples = append(samples, untouched)
	reader := &stubMeasured{merges: samples}
	rec := serveNoTouch(reader, "/api/no-touch")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d: %s", rec.Code, http.StatusOK, rec.Body.String())
	}
	want := noTouchBody(`{"passed":30,"prs":30,"rate":1}`, `{"passed":30,"prs":100,"rate":0.3}`)
	if got := strings.TrimSpace(rec.Body.String()); got != want {
		t.Errorf("body = %s, want %s", got, want)
	}
	if reader.limit != 200 {
		t.Errorf("read %d measured merges, want 200", reader.limit)
	}
}

// TestNoTouchBaselineCountsWhatExistsUnder100 asserts 45 counted PRs, 40 of them
// untouched, serve Baseline as 40 of 45 with Recent the newest 30.
func TestNoTouchBaselineCountsWhatExistsUnder100(t *testing.T) {
	got := getNoTouch(t, append(merges(40, untouched), merges(5, ownerMerge)...))
	want := noTouchBody(`{"passed":30,"prs":30,"rate":1}`, `{"passed":40,"prs":45,"rate":0.8888888888888888}`)
	if got != want {
		t.Errorf("body = %s, want %s", got, want)
	}
}

// TestNoTouchBaselineEdgeAround100 asserts 99 counted PRs serve a baseline of 99
// and 100 or 101 serve a baseline of 100.
func TestNoTouchBaselineEdgeAround100(t *testing.T) {
	for _, n := range []int{99, 100, 101} {
		want := min(n, 100)
		got := getNoTouch(t, merges(n, untouched))
		wantBody := noTouchBody(`{"passed":30,"prs":30,"rate":1}`,
			fmt.Sprintf(`{"passed":%d,"prs":%d,"rate":1}`, want, want))
		if got != wantBody {
			t.Errorf("%d PRs: body = %s, want %s", n, got, wantBody)
		}
	}
}

// TestNoTouchBaselineStatesNoRateUnder20 asserts 7 counted PRs serve a null rate
// on both windows.
func TestNoTouchBaselineStatesNoRateUnder20(t *testing.T) {
	got := getNoTouch(t, merges(7, untouched))
	want := noTouchBody(`{"passed":7,"prs":7,"rate":null}`, `{"passed":7,"prs":7,"rate":null}`)
	if got != want {
		t.Errorf("body = %s, want %s", got, want)
	}
}

// TestNoTouchCountsOnlyTheFirst200Rows asserts a PR past the two hundredth row
// is left out even when every row before it was skipped.
func TestNoTouchCountsOnlyTheFirst200Rows(t *testing.T) {
	frontEnd := untouched
	frontEnd.FrontEnd = true
	got := getNoTouch(t, append(merges(200, frontEnd), untouched))
	want := noTouchBody(`{"passed":0,"prs":0,"rate":null}`, `{"passed":0,"prs":0,"rate":null}`)
	if got != want {
		t.Errorf("body = %s, want %s", got, want)
	}
}

// TestNoTouchSkipsARowWithoutTakingASlot asserts a front-end PR, one with no
// merge account and one with unmeasured commits are left out of both windows,
// so the 31 PRs behind the skipped one fill Recent and Baseline.
func TestNoTouchSkipsARowWithoutTakingASlot(t *testing.T) {
	frontEnd := untouched
	frontEnd.FrontEnd = true
	unmeasured := untouched
	unmeasured.UnmeasuredCommits = 1
	for name, skipped := range map[string]dispatcher.Sample{
		"front end":          frontEnd,
		"no merge account":   {Repo: "octo/api"},
		"unmeasured commits": unmeasured,
	} {
		t.Run(name, func(t *testing.T) {
			got := getNoTouch(t, append([]dispatcher.Sample{skipped}, merges(31, untouched)...))
			want := noTouchBody(`{"passed":30,"prs":30,"rate":1}`, `{"passed":31,"prs":31,"rate":1}`)
			if got != want {
				t.Errorf("body = %s, want %s", got, want)
			}
		})
	}
}

// TestNoTouchPassesABotMergeWithNoOwnerLineAndNoRevert asserts the one case a
// counted PR passes.
func TestNoTouchPassesABotMergeWithNoOwnerLineAndNoRevert(t *testing.T) {
	got := getNoTouch(t, []dispatcher.Sample{untouched})
	if want := noTouchBody(`{"passed":1,"prs":1,"rate":null}`, `{"passed":1,"prs":1,"rate":null}`); got != want {
		t.Errorf("body = %s, want %s", got, want)
	}
}

func TestNoTouchCountsAHumanMergeAsTouched(t *testing.T) {
	assertTouched(t, ownerMerge)
}

func TestNoTouchCountsABotMergeWithOwnerLinesAsTouched(t *testing.T) {
	edited := untouched
	edited.OwnerLines = 1
	assertTouched(t, edited)
}

func TestNoTouchCountsARevertedBotMergeAsTouched(t *testing.T) {
	reverted := untouched
	reverted.RevertedBy = 12
	assertTouched(t, reverted)
}

// assertTouched serves s alone and fails unless it is counted and did not pass.
func assertTouched(t *testing.T, s dispatcher.Sample) {
	t.Helper()
	got := getNoTouch(t, []dispatcher.Sample{s})
	if want := noTouchBody(`{"passed":0,"prs":1,"rate":null}`, `{"passed":0,"prs":1,"rate":null}`); got != want {
		t.Errorf("body = %s, want %s", got, want)
	}
}

func TestNoTouchStatesNoRateAt19PRs(t *testing.T) {
	got := getNoTouch(t, merges(19, untouched))
	if want := noTouchBody(`{"passed":19,"prs":19,"rate":null}`, `{"passed":19,"prs":19,"rate":null}`); got != want {
		t.Errorf("body = %s, want %s", got, want)
	}
}

func TestNoTouchStatesTheRateAt20PRs(t *testing.T) {
	got := getNoTouch(t, append(merges(15, untouched), merges(5, ownerMerge)...))
	if want := noTouchBody(`{"passed":15,"prs":20,"rate":0.75}`, `{"passed":15,"prs":20,"rate":0.75}`); got != want {
		t.Errorf("body = %s, want %s", got, want)
	}
}

func TestNoTouchServesEmptyWindowsWithNoRows(t *testing.T) {
	got := getNoTouch(t, nil)
	if want := noTouchBody(`{"passed":0,"prs":0,"rate":null}`, `{"passed":0,"prs":0,"rate":null}`); got != want {
		t.Errorf("body = %s, want %s", got, want)
	}
}

func TestNoTouchAnswers503WithoutAStore(t *testing.T) {
	if rec := serveNoTouch(nil, "/api/no-touch"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want %d: %s", rec.Code, http.StatusServiceUnavailable, rec.Body.String())
	}
}

func TestNoTouchAnswers500AndLogsWhenTheReadFails(t *testing.T) {
	logger, logs := captureLogger()
	rec := httptest.NewRecorder()
	newMux(Deps{SPA: fstest.MapFS{}, Logger: logger, Measured: &stubMeasured{err: errors.New("firestore unreachable")}}).
		ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/no-touch", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want %d: %s", rec.Code, http.StatusInternalServerError, rec.Body.String())
	}
	if !strings.Contains(logs.String(), "noTouchNotRead") || !strings.Contains(logs.String(), "firestore unreachable") {
		t.Fatalf("log = %q, want noTouchNotRead with the error", logs.String())
	}
}

// TestNoTouchScopedToARepository asserts a repo parameter counts that
// repository's own PRs among the measured merges, matched without regard to
// case; that no parameter pools every repository's; that a repository with no
// merge serves the empty windows; and that a malformed one is a 400 before the
// store is read.
func TestNoTouchScopedToARepository(t *testing.T) {
	touchedWeb := dispatcher.Sample{Repo: "octo/web", MergedBy: "forge-wingman[bot]", OwnerLines: 1}
	var samples []dispatcher.Sample
	for range 20 {
		samples = append(samples, untouched, touchedWeb)
	}
	tests := []struct {
		name   string
		target string
		status int
		read   int
		body   string
	}{
		{"no repo pools every repository", "/api/no-touch", http.StatusOK, noTouchRows,
			noTouchBody(`{"passed":15,"prs":30,"rate":0.5}`, `{"passed":20,"prs":40,"rate":0.5}`)},
		{"a repository in another case", "/api/no-touch?repo=OCTO/Api", http.StatusOK, noTouchRows,
			noTouchBody(`{"passed":20,"prs":20,"rate":1}`, `{"passed":20,"prs":20,"rate":1}`)},
		{"a repository with no merge", "/api/no-touch?repo=octo/missing", http.StatusOK, noTouchRows,
			noTouchBody(`{"passed":0,"prs":0,"rate":null}`, `{"passed":0,"prs":0,"rate":null}`)},
		{"a malformed repository", "/api/no-touch?repo=a/b&repo=c/d", http.StatusBadRequest, 0,
			"repo is not one owner/name repository"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reader := &stubMeasured{merges: samples}
			rec := serveNoTouch(reader, tt.target)
			if rec.Code != tt.status {
				t.Fatalf("status = %d, want %d: %s", rec.Code, tt.status, rec.Body.String())
			}
			if got := strings.TrimSpace(rec.Body.String()); got != tt.body {
				t.Errorf("body = %s, want %s", got, tt.body)
			}
			if reader.limit != tt.read {
				t.Errorf("read %d measured merges, want %d", reader.limit, tt.read)
			}
		})
	}
}
