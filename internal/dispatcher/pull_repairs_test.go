package dispatcher

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alvintoh/forge-wingman/internal/providers"
	"github.com/alvintoh/forge-wingman/internal/runner"
)

const conflictURL = "https://github.com/octo/scratch/pull/7"

// ours is a commit as GitHub lists the runner's own.
var ours = PullCommit{SHA: "c1", Login: runner.CommitAuthorLogin, Committer: runner.CommitAuthorLogin}

type fakeConflictedPulls struct {
	commits []PullCommit
	files   []string
	err     error
}

func (f fakeConflictedPulls) PullCommits(context.Context, string, int) ([]PullCommit, error) {
	return f.commits, f.err
}
func (f fakeConflictedPulls) PullFiles(context.Context, string, int) ([]string, error) {
	return f.files, f.err
}

type fakePullRepairs struct {
	runs     map[string]RepairRun
	binding  string
	claims   []PullRepair
	budgets  []BudgetConfig
	facts    []Facts
	reserved []Reservation
	released []Claim
	refused  []string
	running  []RunningRepair
}

func (f *fakePullRepairs) RepairRun(_ context.Context, url string) (RepairRun, bool, error) {
	run, ok := f.runs[url]
	return run, ok, nil
}

func (f *fakePullRepairs) ClaimRepair(_ context.Context, p PullRepair, _ time.Time, cfg BudgetConfig, facts Facts, res Reservation) (bool, string, error) {
	if f.binding != "" {
		return false, f.binding, nil
	}
	if b := HeldBeforeBudget(AdmitInput{Facts: facts, N: 9, Budget: cfg, Candidate: Subject{Repo: p.Repo, Stage: StageRepair}}); b != "" {
		return false, b, nil
	}
	f.claims, f.budgets, f.facts, f.reserved = append(f.claims, p), append(f.budgets, cfg), append(f.facts, facts), append(f.reserved, res)
	return true, "", nil
}

func (f *fakePullRepairs) ReleaseRepair(_ context.Context, c Claim, refused string) error {
	f.released, f.refused = append(f.released, c), append(f.refused, refused)
	return nil
}

func (f *fakePullRepairs) RunningRepairs(context.Context) ([]RunningRepair, error) {
	return f.running, nil
}

type fakeSummaries struct {
	fakeBranches
	summary PullSummary
	err     error
}

func (f fakeSummaries) PullSummaries(_ context.Context, refs []PullRef) (map[PullRef]PullSummary, error) {
	out := map[PullRef]PullSummary{}
	for _, ref := range refs {
		out[ref] = f.summary
	}
	return out, f.err
}

// repairWorld is a poll that finds one ready runner pull request conflicting with main.
type repairWorld struct {
	d       Deps
	repairs *fakePullRepairs
	flow    *fakeWorkflow
	notices *fakeNotices
	runs    *fakeWorkflowRuns
	minutes *fakeMinutes
	logs    *bytes.Buffer
}

func newRepairWorld() *repairWorld {
	w := &repairWorld{repairs: &fakePullRepairs{runs: map[string]RepairRun{conflictURL: {RunID: "ABC-12", Ticket: "ABC-12", Attempt: 1}}},
		flow: &fakeWorkflow{url: "https://github.com/octo/scratch/actions/runs/900"}, notices: &fakeNotices{}, runs: &fakeWorkflowRuns{},
		minutes: &fakeMinutes{}, logs: &bytes.Buffer{}}
	w.d = pollDeps(fakeSource{issues: []Issue{{ID: "ABC-12"}}}, &fakeQueue{}, w.flow)
	w.d.PullRepairs, w.d.Notices, w.d.Runs, w.d.Minutes = w.repairs, w.notices, w.runs, w.minutes
	w.d.ConflictedPulls = fakeConflictedPulls{commits: []PullCommit{ours}, files: []string{"a.go"}}
	w.d.Branches = fakeSummaries{summary: PullSummary{State: PullStateOpen, HeadSHA: "head-7", MergeState: MergeStateConflicting}}
	w.pull(ClosedPR{Number: 7, URL: conflictURL, Head: "wingman/abc-12-100-1", HeadRepo: "octo/scratch"})
	w.d.Logger = slog.New(slog.NewTextHandler(w.logs, nil))
	return w
}

func (w *repairWorld) pull(pr ClosedPR) {
	w.d.OpenPRs = fakeOpenPRs{pulls: map[string][]ClosedPR{"octo/scratch": {pr}}}
}

func (w *repairWorld) poll(t *testing.T) {
	t.Helper()
	if _, err := Poll(context.Background(), w.d, buildConfig); err != nil {
		t.Fatal(err)
	}
}

func TestPollRepairsAReadyPullRequestThatConflicts(t *testing.T) {
	w := newRepairWorld()
	w.poll(t)
	if len(w.flow.claims) != 1 {
		t.Fatalf("dispatched %+v, want one repair; logs:\n%s", w.flow.claims, w.logs)
	}
	got := w.flow.claims[0]
	if got.Stage != StageRepair || got.RunID != "ABC-12" || got.Attempt != 1 || got.Repo != "octo/scratch" || got.ClaimedAt != pollAt {
		t.Errorf("dispatched %+v, want run ABC-12's repair", got)
	}
	if p := w.repairs.claims; len(p) != 1 || p[0].Number != 7 || p[0].HeadSHA != "head-7" || p[0].URL != conflictURL {
		t.Errorf("claimed %+v, want pull request 7 at head-7", p)
	}
	if r := w.repairs.reserved; len(r) != 1 || r[0].Stage != StageRepair {
		t.Errorf("reserved %+v, want the repair stage", r)
	}
	if len(w.notices.raised) != 0 || len(w.repairs.released) != 0 {
		t.Errorf("raised %+v and released %+v, want neither", w.notices.raised, w.repairs.released)
	}
}

func TestPollLeavesAPullRequestItMayNotRepair(t *testing.T) {
	person := PullCommit{SHA: "c2", Login: "octocat", Committer: "octocat"}
	commits := func(c ...PullCommit) func(*repairWorld) {
		return func(w *repairWorld) { w.d.ConflictedPulls = fakeConflictedPulls{commits: c, files: []string{"a.go"}} }
	}
	summary := func(s PullSummary) func(*repairWorld) {
		return func(w *repairWorld) { w.d.Branches = fakeSummaries{summary: s} }
	}
	for name, tt := range map[string]struct {
		set func(*repairWorld)
		// notice is the class raised, empty for none, and log what the poll says.
		notice, log string
	}{
		"a person's commit":             {commits(ours, person), "repair-person:octo/scratch#7", "person-commit c2"},
		"a person's commit, bot pushed": {commits(PullCommit{SHA: "c3", Login: "octocat", Committer: ours.Login}), "repair-person:octo/scratch#7", "person-commit c3"},
		"a commit a person amended":     {commits(PullCommit{SHA: "c4", Login: ours.Login, Committer: "octocat"}), "repair-person:octo/scratch#7", "person-commit c4"},
		"a commit with no account":      {commits(PullCommit{SHA: "c5"}), "repair-person:octo/scratch#7", "person-commit c5"},
		"a merge naming GitHub":         {commits(ours, PullCommit{SHA: "c6", Login: "octocat", Committer: "web-flow", Merge: true}), "repair-person:octo/scratch#7", "person-commit c6"},
		"a merge made by hand":          {commits(ours, PullCommit{SHA: "c7", Login: ours.Login, Committer: "octocat", Merge: true, Verified: true}), "repair-person:octo/scratch#7", "person-commit c7"},
		"no commits listed":             {commits(), "repair-person:octo/scratch#7", "person-commit"},
		"a workflow edit": {func(w *repairWorld) {
			w.d.ConflictedPulls = fakeConflictedPulls{commits: []PullCommit{ours}, files: []string{"a.go", ".github/workflows/ci.yml"}}
		}, "repair-github-folder:octo/scratch#7", "github-folder"},
		"a workflow edit in other letters": {func(w *repairWorld) {
			w.d.ConflictedPulls = fakeConflictedPulls{commits: []PullCommit{ours}, files: []string{".GitHub/workflows/ci.yml"}}
		}, "repair-github-folder:octo/scratch#7", "github-folder"},
		"the last repair refused this head": {func(w *repairWorld) { w.repairs.binding = ConditionRepairRefused + string(runner.FixPushProtectedPath) },
			"repair-refused:octo/scratch#7", "repair-refused-protected-path"},
		"the repairs are spent":       {func(w *repairWorld) { w.repairs.binding = ConditionRepairsSpent }, "repairs-spent:octo/scratch#7", ConditionRepairsSpent},
		"a repair is running":         {func(w *repairWorld) { w.repairs.binding = ConditionRepairRunning }, "", ConditionRepairRunning},
		"the commits cannot be read":  {func(w *repairWorld) { w.d.ConflictedPulls = fakeConflictedPulls{err: errors.New("github is down")} }, "", "pullRepairFailed"},
		"no run records it":           {func(w *repairWorld) { w.repairs.runs = nil }, "", "no-run"},
		"its ticket is not delegated": {func(w *repairWorld) { w.d.Source = fakeSource{} }, "", "not-delegated"},
		"its project is paused":       {func(w *repairWorld) { w.d.Phases = fakePhases{paused: map[string]bool{"octo/scratch": true}} }, "", ConditionOwnerPaused},
		"the breaker is tripped":      {func(w *repairWorld) { w.d.Breaker = fakeBreaker{tripped: true} }, "", ConditionCircuitBreaker},
		"it merges cleanly":           {summary(PullSummary{State: PullStateOpen, HeadSHA: "h", MergeState: "CLEAN"}), "", ""},
		"it was made a draft":         {summary(PullSummary{State: PullStateOpen, HeadSHA: "h", MergeState: MergeStateConflicting, Draft: true}), "", ""},
		"it closed":                   {summary(PullSummary{State: "CLOSED", HeadSHA: "h", MergeState: MergeStateConflicting}), "", ""},
		"its head is unknown":         {summary(PullSummary{State: PullStateOpen, MergeState: MergeStateConflicting}), "", ""},
		"the summary cannot be read":  {func(w *repairWorld) { w.d.Branches = fakeSummaries{err: errors.New("github is down")} }, "", "pullConflictsUnread"},
		"the listing shows a draft": {func(w *repairWorld) {
			w.pull(ClosedPR{Number: 7, URL: conflictURL, Head: "wingman/abc-12-100-1", HeadRepo: "octo/scratch", Draft: true})
		}, "", ""},
		"another repository's branch": {func(w *repairWorld) {
			w.pull(ClosedPR{Number: 7, URL: conflictURL, Head: "wingman/abc-12-100-1", HeadRepo: "fork/scratch"})
		}, "", ""},
		"a branch the runner never made": {func(w *repairWorld) {
			w.pull(ClosedPR{Number: 7, URL: conflictURL, Head: "feat/x", HeadRepo: "octo/scratch"})
		}, "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			w := newRepairWorld()
			tt.set(w)
			w.poll(t)
			if len(w.flow.claims) != 0 || len(w.repairs.claims) != 0 {
				t.Errorf("claimed %+v and dispatched %+v, want nothing", w.repairs.claims, w.flow.claims)
			}
			var classes []string
			for _, n := range w.notices.raised {
				classes = append(classes, n.Class)
				if n.Link != conflictURL || n.ID == "" || strings.Contains(n.ID, "/") {
					t.Errorf("notice %+v, want the pull request's link and an id Firestore takes", n)
				}
			}
			if want := slices.DeleteFunc([]string{tt.notice}, func(s string) bool { return s == "" }); !slices.Equal(classes, want) {
				t.Errorf("notices = %q, want %q", classes, want)
			}
			if tt.log != "" && !strings.Contains(w.logs.String(), tt.log) {
				t.Errorf("logs lack %q:\n%s", tt.log, w.logs)
			}
		})
	}
}

func TestPollRepairsABranchGitHubUpdated(t *testing.T) {
	for _, by := range []string{ours.Login, "octocat"} {
		w := newRepairWorld()
		w.d.ConflictedPulls = fakeConflictedPulls{commits: []PullCommit{ours, {SHA: "m", Login: by, Committer: WebFlowLogin, Merge: true, Verified: true}}}
		w.poll(t)
		if len(w.flow.claims) != 1 {
			t.Errorf("an update %s asked for: dispatched %+v, want one repair", by, w.flow.claims)
		}
	}
}

// Each thing that holds a build of the same model and repository holds its repair, and the
// control shows it is that thing alone.
func TestPollHoldsARepairOnWhatHoldsABuildOfItsModel(t *testing.T) {
	const free = "p/free"
	freeConfig := buildConfig
	freeConfig.LastResortPlans = [][]string{{free}}
	run := func(private bool, model string) func(*repairWorld) {
		return func(w *repairWorld) {
			r := w.repairs.runs[conflictURL]
			r.Private, r.Model = private, model
			w.repairs.runs[conflictURL] = r
			w.d.Estimator = fakeEstimator{bySize: map[string]Estimate{"S": {Minutes: 30}}}
		}
	}
	for name, tt := range map[string]struct {
		cfg         Config
		world       func(*repairWorld)
		hold, allow func(*repairWorld)
		want        string
	}{
		"a private repository's free model with no opt-in": {cfg: freeConfig, world: run(true, free), want: ConditionPrivateOptIn,
			allow: func(w *repairWorld) {
				w.d.ModelPlans = &fakeModelPlans{plans: map[string]providers.Plan{"p": {PrivateOptIn: true}}}
			}},
		"a halted provider": {cfg: peakConfig(), world: run(false, ""), want: CeilingProviderHalted,
			hold: func(w *repairWorld) {
				w.d.Providers = fakeProviders{halted: map[string]bool{runner.Provider(peakModel): true}}
			}},
		"the model's peak hours": {cfg: peakConfig(), world: run(false, ""), want: ConditionPeakHours,
			hold: func(w *repairWorld) { w.d.Now = func() time.Time { return monday(2, 0) } }},
		"a spent OpenCode Go window": {cfg: goPollConfig, world: run(false, ""), want: "reason=\"go-usage week",
			hold: func(w *repairWorld) {
				w.d.GoUsage = &fakeGoUsage{usage: GoUsage{Windows: []GoUsageWindow{
					{Name: "5h", Status: goUsageOKStatus, Percent: 40, ResetsAt: pollAt.Add(time.Hour)},
					{Name: "week", Status: GoUsageRateLimited, Percent: 100, ResetsAt: pollAt.Add(3 * time.Hour)},
					{Name: "month", Status: goUsageOKStatus, Percent: 60, ResetsAt: pollAt.Add(20 * 24 * time.Hour)},
				}}}
			}},
	} {
		t.Run(name, func(t *testing.T) {
			for _, held := range []bool{true, false} {
				w := newRepairWorld()
				tt.world(w)
				if change := map[bool]func(*repairWorld){true: tt.hold, false: tt.allow}[held]; change != nil {
					change(w)
				}
				if _, err := Poll(context.Background(), w.d, tt.cfg); err != nil {
					t.Fatal(err)
				}
				if (len(w.repairs.claims) == 0) != held || strings.Contains(w.logs.String(), tt.want) != held {
					t.Errorf("held = %v: claimed %+v, want %s to decide it\n%s", held, w.repairs.claims, tt.want, w.logs)
				}
			}
		})
	}
	for private, want := range map[bool]int64{true: 30, false: 0} {
		w := newRepairWorld()
		run(private, "")(w)
		if _, err := Poll(context.Background(), w.d, buildConfig); err != nil {
			t.Fatal(err)
		}
		if r := w.repairs.reserved; len(r) != 1 || r[0].RunnerMinutes != want {
			t.Errorf("private %v reserved %+v, want %d minutes", private, r, want)
		}
	}
}

func TestPollHoldsARepairOnTheHoldLabelAndGitHubMinutes(t *testing.T) {
	w := newRepairWorld()
	w.d.Source = fakeSource{issues: []Issue{{ID: "ABC-12", Labels: []string{holdTicketLabel}}}}
	w.poll(t)
	if len(w.repairs.claims) != 0 || !strings.Contains(w.logs.String(), "reason="+ConditionHoldLabel) {
		t.Errorf("a held ticket's repair was claimed: %+v\n%s", w.repairs.claims, w.logs)
	}
	w = newRepairWorld()
	run := w.repairs.runs[conflictURL]
	run.Private = true
	w.repairs.runs[conflictURL] = run
	w.minutes.pauses = []GitHubMinutesPause{{Account: "octo", PausedAt: pollAt, Until: pollAt.Add(time.Hour)}}
	w.poll(t)
	if len(w.repairs.claims) != 0 {
		t.Errorf("a repair was claimed with no GitHub minutes: %+v", w.repairs.claims)
	}
}

// A dispatch GitHub plainly refused started nothing; one whose answer was lost may have.
func TestAFailedRepairDispatchKeepsItsSlotUnlessPlainlyRefused(t *testing.T) {
	for name, tt := range map[string]struct {
		err      error
		released int
	}{
		"refused":     {&APIError{Status: http.StatusUnprocessableEntity}, 1},
		"answer lost": {errors.New("timed out"), 0},
	} {
		t.Run(name, func(t *testing.T) {
			w := newRepairWorld()
			w.flow.err = tt.err
			w.poll(t)
			if len(w.repairs.claims) != 1 || len(w.repairs.released) != tt.released {
				t.Errorf("claimed %d and released %d, want 1 and %d", len(w.repairs.claims), len(w.repairs.released), tt.released)
			}
		})
	}
}

func TestPollFreesTheSlotOfARepairThatEnded(t *testing.T) {
	claim := func(id string) Claim {
		return Claim{RunID: id, Repo: "octo/scratch", Stage: StageRepair, ClaimedAt: pollAt}
	}
	w := newRepairWorld()
	w.pull(ClosedPR{})
	w.repairs.running = []RunningRepair{{claim("DONE-1"), "u/done"}, {claim("LIVE-1"), "u/live"}, {claim("LOST-1"), "u/lost"}, {claim("MIN-1"), "u/min"}}
	w.runs.infos = map[string]RunInfo{"u/done": {Status: "completed", Conclusion: "failure", RepairRefused: string(runner.FixPushPersonCommit)}, "u/live": {Status: "in_progress"},
		"u/min": {Status: "completed", MinutesRefused: true, RefusedAt: pollAt, RepairRefused: "anything else"}}
	w.runs.infoErr = map[string]error{"u/lost": errors.New("github is down")}
	w.poll(t)
	var freed []string
	for _, c := range w.repairs.released {
		freed = append(freed, c.RunID)
	}
	if !slices.Equal(freed, []string{"DONE-1", "MIN-1"}) {
		t.Errorf("freed %q, want DONE-1 and MIN-1", freed)
	}
	if want := []string{string(runner.FixPushPersonCommit), ""}; !slices.Equal(w.repairs.refused, want) {
		t.Errorf("kept refusals %q, want %q: only a reason the poll knows", w.repairs.refused, want)
	}
	if w.minutes.started != 1 {
		t.Errorf("paused %+v, want the account GitHub refused minutes", w.minutes.pauses)
	}
}

func TestPullFilesNamesBothSidesOfARenameAndRefusesAPartialListing(t *testing.T) {
	pages := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pages++
		if strings.HasSuffix(r.URL.Path, "/8/files") {
			w.Header().Set("Link", `<http://`+r.Host+r.URL.Path+`?page=2>; rel="next"`)
			_, _ = io.WriteString(w, `[`+strings.TrimSuffix(strings.Repeat(`{"filename":"a"},`, 100), ",")+`]`)
			return
		}
		_, _ = io.WriteString(w, `[{"filename":"b.yml","previous_filename":".github/b.yml"},{"filename":"a.go"}]`)
	}))
	defer srv.Close()
	g := GitHub{Endpoint: srv.URL, Client: srv.Client(), Token: "t"}
	got, err := g.PullFiles(context.Background(), "octo/scratch", 7)
	if err != nil || !slices.Equal(got, []string{"b.yml", ".github/b.yml", "a.go"}) {
		t.Errorf("PullFiles = %q, %v", got, err)
	}
	if _, err := g.PullFiles(context.Background(), "octo/scratch", 8); err == nil {
		t.Errorf("a listing cut at its page cap was read as whole after %d pages", pages)
	}
}
