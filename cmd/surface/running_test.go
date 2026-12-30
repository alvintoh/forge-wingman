package main

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
	"github.com/alvintoh/forge-wingman/internal/runner"
	"github.com/alvintoh/forge-wingman/internal/store"
)

// stubRunning is a RunningReader answering with the runs it holds, or the error
// it was given.
type stubRunning struct {
	runs       []store.Running
	err        error
	removed    []store.EndedRemoval
	removedErr error
}

func (s *stubRunning) Running(context.Context) ([]store.Running, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.runs, nil
}

func (s *stubRunning) EndedRemovals(context.Context, time.Time) ([]store.EndedRemoval, error) {
	if s.removedErr != nil {
		return nil, s.removedErr
	}
	return s.removed, nil
}

// claimedAt is when an entry of the running view was claimed: minute past 09:00
// UTC on the day the test reads it.
func claimedAt(minute int) time.Time {
	return time.Date(2026, 10, 31, 9, minute, 0, 0, time.UTC)
}

// getRunning serves the endpoint with reader behind it, leaving the status to
// the caller.
func getRunning(t *testing.T, reader RunningReader) *httptest.ResponseRecorder {
	t.Helper()
	mux := newMux(Deps{SPA: fstest.MapFS{}, Logger: discardLogger(), Running: reader})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/running", nil))
	return rec
}

// servedRunning is the endpoint's answer decoded as its wire shape, failing
// unless it answered 200.
func servedRunning(t *testing.T, reader RunningReader) (runningResponse, string) {
	t.Helper()
	rec := getRunning(t, reader)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d: %s", rec.Code, http.StatusOK, rec.Body.String())
	}
	var got runningResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	return got, rec.Body.String()
}

func TestRunningServesTheRunsOldestClaimFirst(t *testing.T) {
	// The ledger holds its reservations in whatever order it holds them, and the
	// tickets' own order is the other way round, so only the claim time can
	// answer this oldest first.
	reader := &stubRunning{runs: []store.Running{
		{Ticket: "FRG-1", Repo: "octo/other", Stage: dispatcher.StagePlan, ClaimedAt: claimedAt(30), Title: "plan a"},
		{Ticket: "FRG-3", Repo: "octo/scratch", Stage: dispatcher.StageBuild, ClaimedAt: claimedAt(10), Title: "build c"},
		{Ticket: "FRG-2", Repo: "octo/scratch", Stage: "", ClaimedAt: claimedAt(20), Title: "build and plan b"},
	}}
	got, _ := servedRunning(t, reader)
	want := []runningRun{
		{Ticket: "FRG-3", Repo: "octo/scratch", Stage: "building", ClaimedAt: "2026-10-31T09:10:00Z", Title: "build c", LimitMinutes: 120},
		{Ticket: "FRG-2", Repo: "octo/scratch", Stage: "building", ClaimedAt: "2026-10-31T09:20:00Z", Title: "build and plan b", LimitMinutes: 120},
		{Ticket: "FRG-1", Repo: "octo/other", Stage: "planning", ClaimedAt: "2026-10-31T09:30:00Z", Title: "plan a", LimitMinutes: 90},
	}
	if !slices.Equal(got.Runs, want) {
		t.Fatalf("runs = %+v, want %+v", got.Runs, want)
	}
}

func TestRunningTiesOnTheTicketWhenTwoClaimsShareATime(t *testing.T) {
	// The ledger can book two claims at one instant: the ticket decides, ahead of
	// the stage that would put them the other way round.
	got, _ := servedRunning(t, &stubRunning{runs: []store.Running{
		{Ticket: "FRG-2", Repo: "octo/scratch", Stage: dispatcher.StageBuild, ClaimedAt: claimedAt(10), Title: "build b"},
		{Ticket: "FRG-1", Repo: "octo/other", Stage: dispatcher.StagePlan, ClaimedAt: claimedAt(10), Title: "plan a"},
	}})
	want := []runningRun{
		{Ticket: "FRG-1", Repo: "octo/other", Stage: "planning", ClaimedAt: "2026-10-31T09:10:00Z", Title: "plan a", LimitMinutes: 90},
		{Ticket: "FRG-2", Repo: "octo/scratch", Stage: "building", ClaimedAt: "2026-10-31T09:10:00Z", Title: "build b", LimitMinutes: 120},
	}
	if !slices.Equal(got.Runs, want) {
		t.Fatalf("runs = %+v, want %+v", got.Runs, want)
	}
}

func TestRunningTiesOnTheStageWhenOneTicketHoldsTwoClaimsAtOneTime(t *testing.T) {
	// The stage is the last key, so it orders the claims however the reader
	// listed them: here the plan comes first and the build sorts ahead of it.
	got, _ := servedRunning(t, &stubRunning{runs: []store.Running{
		{Ticket: "FRG-1", Repo: "octo/scratch", Stage: dispatcher.StagePlan, ClaimedAt: claimedAt(10), Title: "the widget"},
		{Ticket: "FRG-1", Repo: "octo/scratch", Stage: dispatcher.StageBuild, ClaimedAt: claimedAt(10), Title: "the widget"},
	}})
	want := []runningRun{
		{Ticket: "FRG-1", Repo: "octo/scratch", Stage: "building", ClaimedAt: "2026-10-31T09:10:00Z", Title: "the widget", LimitMinutes: 120},
		{Ticket: "FRG-1", Repo: "octo/scratch", Stage: "planning", ClaimedAt: "2026-10-31T09:10:00Z", Title: "the widget", LimitMinutes: 90},
	}
	if !slices.Equal(got.Runs, want) {
		t.Fatalf("runs = %+v, want %+v", got.Runs, want)
	}
}

func TestRunningServesTheClaimTimeInUTC(t *testing.T) {
	// 19:10 at +11:00 is 08:10 UTC, which the view reads with a Z suffix whatever
	// zone the reader's time carries.
	aedt := time.FixedZone("AEDT", 11*60*60)
	got, _ := servedRunning(t, &stubRunning{runs: []store.Running{{
		Ticket: "FRG-1", Repo: "octo/scratch", Stage: dispatcher.StageBuild,
		ClaimedAt: time.Date(2026, 10, 31, 19, 10, 0, 0, aedt), Title: "build a",
	}}})
	want := []runningRun{
		{Ticket: "FRG-1", Repo: "octo/scratch", Stage: "building", ClaimedAt: "2026-10-31T08:10:00Z", Title: "build a", LimitMinutes: 120},
	}
	if !slices.Equal(got.Runs, want) {
		t.Fatalf("runs = %+v, want %+v", got.Runs, want)
	}
}

func TestRunningServesHowEachRemovalStands(t *testing.T) {
	now := time.Now()
	for name, tc := range map[string]struct {
		run  store.Running
		want string
	}{
		"never asked":              {store.Running{}, ""},
		"asked a minute ago":       {store.Running{Removing: true, RemoveRequestedAt: now.Add(-time.Minute)}, "removing"},
		"unanswered past its time": {store.Running{Removing: true, RemoveRequestedAt: now.Add(-31 * time.Minute)}, "failed"},
		"failed":                   {store.Running{NotRemoved: true, RemoveRequestedAt: now}, "failed"},
	} {
		t.Run(name, func(t *testing.T) {
			tc.run.Ticket, tc.run.RunID, tc.run.Attempt, tc.run.Ended = "FRG-1", "run-1", 2, true
			got, _ := servedRunning(t, &stubRunning{runs: []store.Running{tc.run}})
			if run := got.Runs[0]; run.Removal != tc.want || run.Run != "run-1" || run.Attempt != 2 || !run.Ended {
				t.Fatalf("run = %+v, want removal %q of attempt 2 of run-1, ended", run, tc.want)
			}
		})
	}
}

func TestRunningServesTheRunsLatelyRemoved(t *testing.T) {
	got, _ := servedRunning(t, &stubRunning{removed: []store.EndedRemoval{
		{Ticket: "FRG-8", Repo: "octo/scratch"}, {Ticket: "FRG-9", Repo: "octo/scratch", Kept: true},
	}})
	want := []removedRun{{Ticket: "FRG-8", Repo: "octo/scratch"}, {Ticket: "FRG-9", Repo: "octo/scratch", EndedFirst: true}}
	if !slices.Equal(got.Removed, want) {
		t.Fatalf("removed = %+v, want %+v", got.Removed, want)
	}
}

func TestRunningIsServedWhenTheRemovedRunsCannotBeRead(t *testing.T) {
	got, _ := servedRunning(t, &stubRunning{removedErr: errors.New("firestore unreachable"),
		runs: []store.Running{{Ticket: "FRG-1", RunID: "run-1"}}})
	if len(got.Runs) != 1 || got.Removed == nil || len(got.Removed) != 0 {
		t.Fatalf("answer = %+v, want the run and no removed ones", got)
	}
}

func TestRunningServesAnEmptyTitleForARowWithoutOne(t *testing.T) {
	// A run row that holds no title serves an empty one.
	got, _ := servedRunning(t, &stubRunning{runs: []store.Running{{
		Ticket: "FRG-1", Repo: "octo/other", Stage: dispatcher.StageBuild, ClaimedAt: claimedAt(10),
	}}})
	want := []runningRun{
		{Ticket: "FRG-1", Repo: "octo/other", Stage: "building", ClaimedAt: "2026-10-31T09:10:00Z", LimitMinutes: 120},
	}
	if !slices.Equal(got.Runs, want) {
		t.Fatalf("runs = %+v, want %+v", got.Runs, want)
	}
}

func TestRunningServesAnEmptyListForAnEmptyLedger(t *testing.T) {
	_, raw := servedRunning(t, &stubRunning{})
	if trimmed := strings.TrimSpace(raw); trimmed != `{"runs":[],"removed":[]}` {
		t.Fatalf("answered %s, want an empty runs list", trimmed)
	}
}

func TestRunningAnswersNoCostOrWriteSet(t *testing.T) {
	rec := getRunning(t, &stubRunning{runs: []store.Running{
		{Ticket: "FRG-1", Repo: "octo/other", Stage: dispatcher.StagePlan, ClaimedAt: claimedAt(10), Title: "plan c"},
		{Ticket: "FRG-2", Repo: "octo/other", Stage: dispatcher.StageBuild, ClaimedAt: claimedAt(20), Title: "build d"},
	}})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d: %s", rec.Code, http.StatusOK, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	runs, _ := body["runs"].([]any)
	if len(runs) != 2 {
		t.Fatalf("runs = %v, want the two reservations", body["runs"])
	}
	for _, run := range runs {
		entry, _ := run.(map[string]any)
		keys := make([]string, 0, len(entry))
		for key := range entry {
			keys = append(keys, key)
		}
		slices.Sort(keys)
		if want := []string{"attempt", "claimed_at", "ended", "limit_minutes", "progress", "removal", "repo", "run", "stage", "stage_run_url", "ticket", "ticket_url", "title"}; !slices.Equal(keys, want) {
			t.Fatalf("an entry carries %v, want %v", keys, want)
		}
		if limit, ok := entry["limit_minutes"].(float64); !ok || limit != math.Trunc(limit) {
			t.Fatalf("limit_minutes = %v, want a whole number", entry["limit_minutes"])
		}
	}
}

func TestRunningServesEachRunsOwnLimit(t *testing.T) {
	for _, tt := range []struct {
		name  string
		stage string
		want  int
	}{
		{"a plan-stage reservation", dispatcher.StagePlan, 90},
		{"a build-stage reservation", dispatcher.StageBuild, 120},
		{"a single-stage claim", "", 120},
		{"a stage the ledger does not name", "settled", 120},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, _ := servedRunning(t, &stubRunning{runs: []store.Running{{
				Ticket: "FRG-1", Repo: "octo/other", Stage: tt.stage, ClaimedAt: claimedAt(10),
			}}})
			if len(got.Runs) != 1 || got.Runs[0].LimitMinutes != tt.want {
				t.Fatalf("runs = %+v, want one run limited to %d minutes", got.Runs, tt.want)
			}
		})
	}
}

// TestRunningServesOnlyTheRunsOwnActionsAddress decides which stage address is a
// link: one that names another repository, another shape or another scheme is
// served as none, so the view cannot be sent anywhere else.
func TestRunningServesOnlyTheRunsOwnActionsAddress(t *testing.T) {
	for _, tt := range []struct {
		name string
		raw  string
		repo string
		want string
	}{
		{"the run's own actions run", "https://github.com/octo/scratch/actions/runs/42", "octo/scratch", "https://github.com/octo/scratch/actions/runs/42"},
		{"the repository in another case", "https://github.com/Octo/Scratch/actions/runs/42", "octo/scratch", "https://github.com/Octo/Scratch/actions/runs/42"},
		{"another repository's run", "https://github.com/octo/other/actions/runs/42", "octo/scratch", ""},
		{"a row that holds no repository", "https://github.com/octo/scratch/actions/runs/42", "", ""},
		{"a run id that is not digits", "https://github.com/octo/scratch/actions/runs/abc", "octo/scratch", ""},
		{"no run id at all", "https://github.com/octo/scratch/actions/runs/", "octo/scratch", ""},
		{"a deeper path", "https://github.com/octo/scratch/actions/runs/42/jobs", "octo/scratch", ""},
		{"another scheme", "http://github.com/octo/scratch/actions/runs/42", "octo/scratch", ""},
		{"userinfo on the host", "https://user@github.com/octo/scratch/actions/runs/42", "octo/scratch", ""},
		{"a query", "https://github.com/octo/scratch/actions/runs/42?x=1", "octo/scratch", ""},
		{"a fragment", "https://github.com/octo/scratch/actions/runs/42#x", "octo/scratch", ""},
		{"a pull request", "https://github.com/octo/scratch/pull/42", "octo/scratch", ""},
		{"another section's runs", "https://github.com/octo/scratch/deployments/runs/42", "octo/scratch", ""},
		{"another actions resource", "https://github.com/octo/scratch/actions/workflows/42", "octo/scratch", ""},
		{"an address that does not parse", "://github.com/octo/scratch/actions/runs/42", "octo/scratch", ""},
		{"an empty address", "", "octo/scratch", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := stageRunURL(tt.raw, tt.repo); got != tt.want {
				t.Fatalf("served %q, want %q", got, tt.want)
			}
		})
	}
}

// TestRunningServesOnlyTheTicketsOwnLinearAddress decides which ticket address is
// a link: one that names another issue or another host is served as none.
func TestRunningServesOnlyTheTicketsOwnLinearAddress(t *testing.T) {
	for _, tt := range []struct {
		name   string
		raw    string
		ticket string
		want   string
	}{
		{"the ticket's own issue", "https://linear.app/octo/issue/DEMO-1", "DEMO-1", "https://linear.app/octo/issue/DEMO-1"},
		{"the issue and its slug", "https://linear.app/octo/issue/DEMO-1/a-running-run", "DEMO-1", "https://linear.app/octo/issue/DEMO-1/a-running-run"},
		{"another ticket's issue", "https://linear.app/octo/issue/DEMO-2", "DEMO-1", ""},
		{"an issue without its workspace", "https://linear.app/issue/DEMO-1", "DEMO-1", ""},
		{"an issue under an empty workspace", "https://linear.app//issue/DEMO-1", "DEMO-1", ""},
		{"an issue with an empty slug", "https://linear.app/octo/issue/DEMO-1/", "DEMO-1", ""},
		{"a deeper path", "https://linear.app/octo/issue/DEMO-1/a/b", "DEMO-1", ""},
		{"another resource", "https://linear.app/octo/project/DEMO-1", "DEMO-1", ""},
		{"a query on the issue", "https://linear.app/octo/issue/DEMO-1?focus=1", "DEMO-1", ""},
		{"a fragment on the issue", "https://linear.app/octo/issue/DEMO-1#x", "DEMO-1", ""},
		{"userinfo on the host", "https://user@linear.app/octo/issue/DEMO-1", "DEMO-1", ""},
		{"another scheme", "http://linear.app/octo/issue/DEMO-1", "DEMO-1", ""},
		{"another host", "https://linear.example/octo/issue/DEMO-1", "DEMO-1", ""},
		{"an address that does not parse", "://linear.app/octo/issue/DEMO-1", "DEMO-1", ""},
		{"a row that holds no ticket", "https://linear.app/octo/issue/", "", ""},
		{"an empty address", "", "DEMO-1", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := ticketURL(tt.raw, tt.ticket); got != tt.want {
				t.Fatalf("served %q, want %q", got, tt.want)
			}
		})
	}
}

// TestRunningReadsOnlyDigitRunIDs covers the run id's own shape, which the empty
// id a trailing slash leaves is the case a link must refuse.
func TestRunningReadsOnlyDigitRunIDs(t *testing.T) {
	for _, tt := range []struct {
		in   string
		want bool
	}{
		{"", false},
		{"0", true},
		{"42", true},
		{"4a", false},
		{"-1", false},
		{"4 2", false},
	} {
		if got := digits(tt.in); got != tt.want {
			t.Errorf("digits(%q) = %v, want %v", tt.in, got, tt.want)
		}
	}
}

// TestRunningServesTheRowsOwnAddresses is the endpoint's own check: the handler
// hands the view each row's addresses once they are that row's own, and none of
// a row whose address names somewhere else.
func TestRunningServesTheRowsOwnAddresses(t *testing.T) {
	stage := "https://github.com/octo/scratch/actions/runs/42"
	got, _ := servedRunning(t, &stubRunning{runs: []store.Running{
		{Ticket: "DEMO-1", Repo: "octo/scratch", Stage: dispatcher.StageBuild, ClaimedAt: claimedAt(10),
			TicketURL: "https://linear.app/octo/issue/DEMO-1", StageRunURL: stage},
		{Ticket: "DEMO-2", Repo: "octo/scratch", Stage: dispatcher.StageBuild, ClaimedAt: claimedAt(20),
			TicketURL: "https://linear.app/octo/issue/DEMO-9", StageRunURL: "https://github.com/octo/other/actions/runs/42"},
	}})
	want := []runningRun{
		{Ticket: "DEMO-1", TicketURL: "https://linear.app/octo/issue/DEMO-1", Repo: "octo/scratch",
			Stage: "building", StageRunURL: stage, ClaimedAt: "2026-10-31T09:10:00Z", LimitMinutes: 120},
		{Ticket: "DEMO-2", Repo: "octo/scratch", Stage: "building", ClaimedAt: "2026-10-31T09:20:00Z", LimitMinutes: 120},
	}
	if !slices.Equal(got.Runs, want) {
		t.Fatalf("runs = %+v, want the row's own addresses served and the others as none", got.Runs)
	}
}

// TestRunningMatchesTheFixture holds the page's fixture to what the endpoint
// serves: the claims and progress behind the fixture's runs, rendered, give the
// fixture back.
func TestRunningMatchesTheFixture(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "web", "fixtures", "running.json"))
	if err != nil {
		t.Fatal(err)
	}
	var fixture runningResponse
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	claims := make([]store.Running, 0, len(fixture.Runs))
	reader := stubProgress{}
	for _, run := range fixture.Runs {
		claimed, err := time.Parse(time.RFC3339, run.ClaimedAt)
		if err != nil {
			t.Fatal(err)
		}
		stage := dispatcher.StageBuild
		if run.Stage == "planning" {
			stage = dispatcher.StagePlan
		}
		claim := store.Running{Ticket: run.Ticket, Repo: run.Repo, RunID: "run-" + run.Ticket, Stage: stage, ClaimedAt: claimed,
			Title: run.Title, TicketURL: run.TicketURL, StageRunURL: run.StageRunURL}
		claims = append(claims, claim)
		if p := run.Progress; p != nil {
			reader[progressKeyOf(claim)] = &store.Progress{Phase: runner.Phase(p.Phase), Steps: p.Steps, Lines: p.Lines,
				Created: now.Add(-time.Duration(p.AgeSeconds) * time.Second)}
		}
	}
	// The fixture carries both addresses, so a render that dropped or rewrote
	// one shows here rather than passing against a fixture without them.
	if len(fixture.Runs) == 0 || fixture.Runs[0].TicketURL == "" || fixture.Runs[0].StageRunURL == "" {
		t.Fatalf("fixture run = %+v, want the ticket and stage addresses", fixture.Runs)
	}
	got := renderRunning(claims, nil, reader.Progress(context.Background(), claims), now)
	if !reflect.DeepEqual(got, fixture) {
		t.Fatalf("the claims serve %s, want the fixture's", mustJSON(t, got))
	}
}

func TestRunningNeedsAStore(t *testing.T) {
	if rec := getRunning(t, nil); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusServiceUnavailable)
	}
}

func TestRunningReportsAReadFailure(t *testing.T) {
	if rec := getRunning(t, &stubRunning{err: errors.New("the ledger is unreadable")}); rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusInternalServerError)
	}
}

// stubProgress is a ProgressReader answering with the progress it holds.
type stubProgress map[progressKey]*store.Progress

func (s stubProgress) Progress(_ context.Context, runs []store.Running) map[progressKey]*store.Progress {
	out := map[progressKey]*store.Progress{}
	for _, run := range runs {
		if p, ok := s[progressKeyOf(run)]; ok {
			out[progressKeyOf(run)] = p
		}
	}
	return out
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestRunningServesEachRunsProgressAsOfNow(t *testing.T) {
	now := claimedAt(40)
	build := store.Running{Ticket: "DEMO-1", Repo: "octo/other", RunID: "run-1", Attempt: 2, Stage: dispatcher.StageBuild, ClaimedAt: claimedAt(10)}
	ahead := store.Running{Ticket: "DEMO-2", Repo: "octo/other", RunID: "run-2", Stage: dispatcher.StagePlan, ClaimedAt: claimedAt(20)}
	none := store.Running{Ticket: "DEMO-3", Repo: "octo/other", RunID: "run-3", ClaimedAt: claimedAt(30)}
	reader := stubProgress{
		progressKeyOf(build): {Phase: runner.PhaseBuild, Steps: 5, Lines: 12, Created: now.Add(-95 * time.Second)},
		// A clock ahead of the server's reads as just written, never a negative age.
		progressKeyOf(ahead): {Created: now.Add(time.Minute)},
	}
	runs := []store.Running{build, ahead, none}
	got := renderRunning(runs, nil, reader.Progress(context.Background(), runs), now)
	want := []*runningProgress{
		{Phase: "build", Steps: 5, Lines: 12, AgeSeconds: 95},
		{AgeSeconds: 0},
		nil,
	}
	for i, run := range got.Runs {
		if !reflect.DeepEqual(run.Progress, want[i]) {
			t.Fatalf("run %s progress = %s, want %s", run.Ticket, mustJSON(t, run.Progress), mustJSON(t, want[i]))
		}
	}
}

func TestRunningServesNullProgressWithoutAReader(t *testing.T) {
	_, raw := servedRunning(t, &stubRunning{runs: []store.Running{
		{Ticket: "DEMO-1", Repo: "octo/other", RunID: "run-1", Stage: dispatcher.StageBuild, ClaimedAt: claimedAt(10)},
	}})
	if !strings.Contains(raw, `"progress":null`) {
		t.Fatalf("answered %s, want a null progress", raw)
	}
}
