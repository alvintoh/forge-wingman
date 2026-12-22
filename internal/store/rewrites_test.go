package store

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/firestore"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
	"github.com/alvintoh/forge-wingman/internal/runner"
)

// mergeAt is the merge a rewrite test measures, after noticeAt so a row written
// by another test never sorts ahead of one.
var mergeAt = noticeAt.Add(2 * time.Hour)

func TestRewritesRecordsTheMeasurementOnTheRunRow(t *testing.T) {
	_, client := queue(t)
	ctx := context.Background()
	run := fresh("rewrites-record")
	forget(t, client, run)
	r := NewRewrites(client)
	if err := r.Record(ctx, run, dispatcher.Measured{
		Rewrite: dispatcher.Rewrite{AgentLines: 12, RunnerFixLines: 5, OwnerLines: 4}, MergedAt: mergeAt, MergedBy: "wingman[bot]",
	}); err != nil {
		t.Fatal(err)
	}
	row := readRow(t, client, run)
	if row[rewriteAgentLinesField] != int64(12) || row[rewriteOwnerLinesField] != int64(4) {
		t.Fatalf("row = %v, want 12 agent lines and 4 owner lines", row)
	}
	// The runner's own fix lines are recorded beside the agent's, so the share of
	// the rate they carry stays readable after the merge.
	if row[rewriteRunnerFixField] != int64(5) {
		t.Fatalf("runner fix lines = %v, want the 5 the runner fixed after review", row[rewriteRunnerFixField])
	}
	if at, ok := row[rewriteMergedAtField].(time.Time); !ok || !at.Equal(mergeAt) {
		t.Fatalf("merged at %v, want %v", row[rewriteMergedAtField], mergeAt)
	}
	if row[mergedByField] != "wingman[bot]" {
		t.Fatalf("merged by %v, want the account that merged it kept", row[mergedByField])
	}
}

// unclaimedPR is a pull request number no run row in the suite names, so a read
// by number or by URL reaches the row this test seeded alone: the emulator
// outlives a run, so a query cannot be scoped to one test's rows.
const unclaimedPR = 907_707_001

func TestRewritesFindsTheRunRowByBranch(t *testing.T) {
	_, client := queue(t)
	ctx := context.Background()
	run := fresh("rewrites-branch")
	branch := "wingman/rewrites-9-1"
	seedRow(t, client, run, map[string]any{branchField: branch})
	r := NewRewrites(client)
	if err := r.Record(ctx, run, dispatcher.Measured{MergedAt: mergeAt}); err != nil {
		t.Fatal(err)
	}
	row, ok, err := r.RunForMerged(ctx, "octo/scratch", dispatcher.ClosedPR{
		Number: 7, Head: branch, URL: "https://github.com/octo/scratch/pull/7",
	})
	if err != nil || !ok || row.RunID != run || !row.Measured.Equal(mergeAt) {
		t.Fatalf("RunForMerged by branch = %+v, %v, %v, want %s measured at %v", row, ok, err, run, mergeAt)
	}
	url := fmt.Sprintf("https://github.com/octo/scratch/pull/%d", unclaimedPR)
	if row, ok, err := r.RunForMerged(ctx, "octo/scratch",
		dispatcher.ClosedPR{Number: unclaimedPR, Head: "wingman/rewrites-none-1", URL: url}); err != nil || ok {
		t.Fatalf("RunForMerged of a PR no row names = %+v, %v, %v, want it absent", row, ok, err)
	}
}

// The revert and the refusal recorded on a row are read back with it, so a later
// poll opens no second revert of the same merge and raises a repeated refusal
// once, and a measurement written after them keeps them.
func TestRewritesRecordsTheRevertOnTheRunRow(t *testing.T) {
	_, client := queue(t)
	ctx := context.Background()
	run := fresh("rewrites-revert")
	branch := "wingman/rewrites-revert-1"
	seedRow(t, client, run, map[string]any{branchField: branch})
	r := NewRewrites(client)
	if err := r.RecordRevert(ctx, run, 12); err != nil {
		t.Fatal(err)
	}
	if err := r.Record(ctx, run, dispatcher.Measured{MergedAt: mergeAt}); err != nil {
		t.Fatal(err)
	}
	if got := readRow(t, client, run)[revertedByField]; got != int64(12) {
		t.Fatalf("reverted_by = %v, want 12", got)
	}
	if err := r.RecordRevertRefusal(ctx, run, "GitHub refused to revert pull request #7: Resource not accessible"); err != nil {
		t.Fatal(err)
	}
	row, ok, err := r.RunForMerged(ctx, "octo/scratch", dispatcher.ClosedPR{Number: 7, Head: branch})
	if err != nil || !ok || row.RevertedBy != 12 || row.RevertRefusal != "GitHub refused to revert pull request #7: Resource not accessible" {
		t.Fatalf("RunForMerged = %+v, %v, %v, want the row naming revert 12 and the refusal kept", row, ok, err)
	}
}

// A run's recorded branches are the field a merge is matched on, so the record
// job's own field name and this store's read of it are one name: a rename of
// either has to fail here.
func TestRewritesFindsTheRunRowByTheBranchesItsRecordCarries(t *testing.T) {
	_, client := queue(t)
	ctx := context.Background()
	run := fresh("rewrites-recorded")
	forget(t, client, run)
	branch := "wingman/rewrites-recorded-1-1"
	if err := NewRecords(client).PutRecord(ctx, run, runner.Record{RunID: run, Branches: []string{branch}}); err != nil {
		t.Fatal(err)
	}
	row, ok, err := NewRewrites(client).RunForMerged(ctx, "octo/scratch",
		dispatcher.ClosedPR{Number: unclaimedPR, Head: branch})
	if err != nil || !ok || row.RunID != run {
		t.Fatalf("RunForMerged on a recorded branch = %+v, %v, %v, want %s", row, ok, err, run)
	}
}

// A merge whose branch an earlier attempt pushed is measured on the run that
// attempted it: the row's own branch names a later attempt.
func TestRewritesFindsTheRunRowByAnEarlierAttemptsBranch(t *testing.T) {
	_, client := queue(t)
	ctx := context.Background()
	run := fresh("rewrites-attempts")
	earlier, later := "wingman/rewrites-attempts-1-1", "wingman/rewrites-attempts-2-1"
	seedRow(t, client, run, map[string]any{branchField: later, branchesField: []string{earlier, later}})
	row, ok, err := NewRewrites(client).RunForMerged(ctx, "octo/scratch",
		dispatcher.ClosedPR{Number: unclaimedPR, Head: earlier})
	if err != nil || !ok || row.RunID != run {
		t.Fatalf("RunForMerged by an earlier attempt's branch = %+v, %v, %v, want %s", row, ok, err, run)
	}
}

// A merge from a pull request whose branch the row no longer carries is measured
// on the run that opened it, read from the row's own pr_url.
func TestRewritesFindsTheRunRowByThePROpened(t *testing.T) {
	_, client := queue(t)
	ctx := context.Background()
	run := fresh("rewrites-opened")
	url := fmt.Sprintf("https://github.com/octo/scratch/pull/%d", unclaimedPR)
	seedRow(t, client, run, map[string]any{branchField: "wingman/rewrites-opened-2-1", prURLField: url})
	row, ok, err := NewRewrites(client).RunForMerged(ctx, "octo/scratch",
		dispatcher.ClosedPR{Number: unclaimedPR, Head: "wingman/rewrites-opened-1-1", URL: url})
	if err != nil || !ok || row.RunID != run {
		t.Fatalf("RunForMerged by the PR a row opened = %+v, %v, %v, want %s", row, ok, err, run)
	}
}

// A merge of the pull request a supersede replaced is measured on the run that
// replaced it, and a number is read in the repository it was read for.
func TestRewritesFindsTheRunRowByThePRItSuperseded(t *testing.T) {
	_, client := queue(t)
	ctx := context.Background()
	run, elsewhere := fresh("rewrites-superseded"), fresh("rewrites-superseded-other")
	seedRow(t, client, run, map[string]any{repoField: "octo/scratch", supersededPRField: int64(unclaimedPR)})
	seedRow(t, client, elsewhere, map[string]any{repoField: "octo/other", supersededPRField: int64(unclaimedPR + 1)})
	r := NewRewrites(client)
	row, ok, err := r.RunForMerged(ctx, "octo/scratch",
		dispatcher.ClosedPR{Number: unclaimedPR, Head: "wingman/rewrites-superseded-2-1"})
	if err != nil || !ok || row.RunID != run {
		t.Fatalf("RunForMerged by a superseded PR = %+v, %v, %v, want %s", row, ok, err, run)
	}
	if row, ok, err := r.RunForMerged(ctx, "octo/scratch",
		dispatcher.ClosedPR{Number: unclaimedPR + 1, Head: "wingman/rewrites-superseded-2-1"}); err != nil || ok {
		t.Fatalf("RunForMerged on another repository's PR = %+v, %v, %v, want it absent", row, ok, err)
	}
}

// A row a merge already measured names its PR by number alone, and that number is
// read in the repository it was read for.
func TestRewritesFindsTheRunRowByThePRNumberItHolds(t *testing.T) {
	_, client := queue(t)
	ctx := context.Background()
	run, elsewhere := fresh("rewrites-number"), fresh("rewrites-number-other")
	seedRow(t, client, run, map[string]any{repoField: "octo/scratch", prNumberField: int64(unclaimedPR + 2)})
	seedRow(t, client, elsewhere, map[string]any{repoField: "octo/other", prNumberField: int64(unclaimedPR + 3)})
	r := NewRewrites(client)
	row, ok, err := r.RunForMerged(ctx, "octo/scratch",
		dispatcher.ClosedPR{Number: unclaimedPR + 2, Head: "wingman/rewrites-number-3-1"})
	if err != nil || !ok || row.RunID != run {
		t.Fatalf("RunForMerged by a PR number = %+v, %v, %v, want %s", row, ok, err, run)
	}
	if row, ok, err := r.RunForMerged(ctx, "octo/scratch",
		dispatcher.ClosedPR{Number: unclaimedPR + 3, Head: "wingman/rewrites-number-3-1"}); err != nil || ok {
		t.Fatalf("RunForMerged on another repository's PR number = %+v, %v, %v, want it absent", row, ok, err)
	}
}

// A pull request no run row holds is reported by the poll that first finds it:
// every poll after reads the same absence.
func TestMarkUnfoundReportsTheFirstPollAlone(t *testing.T) {
	_, client := queue(t)
	ctx := context.Background()
	repo, other := fresh("rewrites-unfound"), fresh("rewrites-unfound-other")
	t.Cleanup(func() {
		ctx := context.Background()
		for _, name := range []string{repo, other} {
			_, _ = client.Collection(unfoundPRsCollection).Doc(unfoundDocID(name, unclaimedPR)).Delete(ctx)
		}
	})
	r := NewRewrites(client)
	if first, err := r.MarkUnfound(ctx, repo, unclaimedPR, mergeAt); err != nil || !first {
		t.Fatalf("MarkUnfound = %v, %v, want the first poll to report it", first, err)
	}
	if first, err := r.MarkUnfound(ctx, repo, unclaimedPR, mergeAt.Add(time.Minute)); err != nil || first {
		t.Fatalf("MarkUnfound again = %v, %v, want a later poll silent", first, err)
	}
	if first, err := r.MarkUnfound(ctx, other, unclaimedPR, mergeAt); err != nil || !first {
		t.Fatalf("MarkUnfound for another repository = %v, %v, want its own marker", first, err)
	}
}

func TestRecentReturnsTheMeasuredMergesNewestFirst(t *testing.T) {
	_, client := queue(t)
	ctx := context.Background()
	r := NewRewrites(client)
	ids := []string{fresh("rewrites-oldest"), fresh("rewrites-middle"), fresh("rewrites-newest")}
	unmeasured := fresh("rewrites-unmeasured")
	forget(t, client, ids[0], ids[1], ids[2])
	// A row no merge has reached carries no measurement, so it is not a sample.
	seedRow(t, client, unmeasured, map[string]any{repoField: "octo/scratch"})
	// Merge times are this run's own, so rows an earlier run left in the shared
	// emulator sort behind them.
	at := time.Now().UTC()
	for i, id := range ids {
		err := r.Record(ctx, id, dispatcher.Measured{
			Rewrite:  dispatcher.Rewrite{AgentLines: int64(100 + i), OwnerLines: 1},
			MergedAt: at.Add(time.Duration(i) * time.Minute),
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	// The oldest row carries the fields the sample reads beside the measurement,
	// and merged itself; the other two carry the owner's login. The read takes
	// all three, the self-merged one included.
	if _, err := client.Collection(runsCollection).Doc(ids[0]).Set(ctx, map[string]any{
		repoField: "octo/scratch", mergedByField: "wingman[bot]",
		prURLField: "https://github.com/octo/scratch/pull/7",
	}, firestore.MergeAll); err != nil {
		t.Fatal(err)
	}
	for _, id := range ids[1:] {
		if _, err := client.Collection(runsCollection).Doc(id).Set(ctx,
			map[string]any{mergedByField: "alvintoh"}, firestore.MergeAll); err != nil {
			t.Fatal(err)
		}
	}
	samples, err := r.Recent(ctx, 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(samples) != 3 {
		t.Fatalf("Recent(3) = %+v, want three samples", samples)
	}
	for i, want := range []int64{102, 101, 100} {
		if samples[i].AgentLines != want {
			t.Fatalf("Recent(3) = %+v, want the newest merge first, %d agent lines at %d", samples, want, i)
		}
	}
	if oldest := samples[2]; oldest.Repo != "octo/scratch" || !dispatcher.IsBotLogin(oldest.MergedBy) ||
		oldest.PRURL != "https://github.com/octo/scratch/pull/7" {
		t.Fatalf("oldest = %+v, want its repo, the account that merged it and PR read with it", oldest)
	}
	if newest := samples[0]; dispatcher.IsBotLogin(newest.MergedBy) || newest.PRURL != "" {
		t.Fatalf("newest = %+v, want only the fields that row carries", newest)
	}
	if one, err := r.Recent(ctx, 1); err != nil || len(one) != 1 || one[0].AgentLines != 102 {
		t.Fatalf("Recent(1) = %+v, %v, want the newest merge alone", one, err)
	}
}

// Recent projects each row to the fields a sample reads, so a row carrying more
// than that reads the same, the phase models come off its steps and its
// plan_model, and a row with no front_end or reverted_by reads false and 0.
func TestRecentReadsTheModelsAndTheWholeProjection(t *testing.T) {
	_, client := queue(t)
	ctx := context.Background()
	whole, switched := fresh("rewrites-whole"), fresh("rewrites-switched")
	at := time.Now().UTC().Add(time.Hour).Truncate(time.Millisecond)
	seedRow(t, client, whole, map[string]any{
		sizeField: "M", repoField: "octo/scratch", prURLField: "https://github.com/octo/scratch/pull/7",
		prTitleField: "feat: add the widget", mergedByField: "wingman[bot]", prNumberField: int64(7),
		rewriteMergedAtField:   at,
		rewriteAgentLinesField: int64(100), rewriteRunnerFixField: int64(8), rewriteOwnerLinesField: int64(20),
		rewriteReviewFoundField: int64(15), rewriteOwnerChangeField: int64(3), rewriteUnlabelledField: int64(2),
		rewriteUnmeasuredField: int64(1), planModelField: "p/plan", frontEndField: true, revertedByField: int64(12),
		stepsField: []runner.Step{
			{Phase: runner.PhaseBuild, Model: "p/build"},
			{Phase: runner.PhaseBuild, Round: 2, Model: "p/build"},
			{Phase: runner.PhaseReview, Model: "p/review"},
		},
		"ticket_body": strings.Repeat("a long body the sample never reads ", 100),
	})
	// A run whose build moved to another model part way has no one build model.
	seedRow(t, client, switched, map[string]any{
		rewriteMergedAtField: at.Add(-time.Minute), prNumberField: int64(6),
		stepsField: []runner.Step{
			{Phase: runner.PhaseBuild, Model: "p/build"},
			{Phase: runner.PhaseBuild, Round: 2, Model: "p/fallback"},
		},
	})

	got, err := NewRewrites(client).Recent(ctx, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Run != whole || got[1].Run != switched {
		t.Fatalf("Recent(2) = %+v, want the two rows this test seeded, newest first", got)
	}
	if !got[0].MergedAt.Equal(at) {
		t.Fatalf("merged at = %v, want %v", got[0].MergedAt, at)
	}
	want := dispatcher.Sample{
		Run: whole, Size: "M", Repo: "octo/scratch", PRURL: "https://github.com/octo/scratch/pull/7",
		MergedAt: got[0].MergedAt, PR: 7, Title: "feat: add the widget",
		PlanModel: "p/plan", BuildModel: "p/build", ReviewModel: "p/review",
		Rewrite: dispatcher.Rewrite{
			AgentLines: 100, RunnerFixLines: 8, OwnerLines: 20,
			ReviewFoundLines: 15, OwnerChangeLines: 3, UnlabelledLines: 2,
			UnmeasuredCommits: 1,
		},
		MergedBy: "wingman[bot]", FrontEnd: true, RevertedBy: 12,
	}
	if !reflect.DeepEqual(got[0], want) {
		t.Fatalf("sample = %+v, want %+v", got[0], want)
	}
	if got[1].BuildModel != "" || got[1].PlanModel != "" || got[1].ReviewModel != "" {
		t.Fatalf("switched = %+v, want no phase model for a build that moved models", got[1])
	}
	if got[1].FrontEnd || got[1].RevertedBy != 0 {
		t.Fatalf("switched = %+v, want a row with no front_end or reverted_by read as back end and not reverted", got[1])
	}
}

// A malformed step costs a measured PR its model and nothing else: the read
// succeeds, and a field the models do not use cannot spoil them.
func TestRecentReadsAMalformedStepAsNoModel(t *testing.T) {
	_, client := queue(t)
	ctx := context.Background()
	at := time.Now().UTC().Add(time.Hour)
	build := map[string]any{"phase": "build", "model": "p/build"}
	with := func(field string, value any) map[string]any {
		step := map[string]any{"phase": "build", "model": "p/build"}
		step[field] = value
		return step
	}
	cases := []struct {
		name  string
		steps any
		want  string
	}{
		{"steps a string", "not a list", ""},
		{"a step that is not an object", []any{"x", int64(5)}, ""},
		{"a model that is a number", []any{with("model", int64(7))}, ""},
		{"a phase that is a number", []any{with("phase", int64(9))}, ""},
		{"a fractional round", []any{with("round", 1.5)}, "p/build"},
		{"a fractional duration_ms", []any{with("duration_ms", 12.5)}, "p/build"},
		{"tokens a string", []any{with("tokens", "x")}, "p/build"},
		{"one bad step beside a good one", []any{"x", build}, "p/build"},
	}
	for i, tc := range cases {
		id := fresh("rewrites-malformed")
		seedRow(t, client, id, map[string]any{
			rewriteMergedAtField: at.Add(-time.Duration(i) * time.Minute), stepsField: tc.steps,
		})
	}
	got, err := NewRewrites(client).Recent(ctx, len(cases))
	if err != nil {
		t.Fatalf("Recent = %v, want a malformed step never to fail the read", err)
	}
	if len(got) != len(cases) {
		t.Fatalf("Recent = %+v, want the %d rows this test seeded", got, len(cases))
	}
	for i, tc := range cases {
		if got[i].BuildModel != tc.want {
			t.Errorf("%s: build model = %q, want %q", tc.name, got[i].BuildModel, tc.want)
		}
	}
}

// A row carrying no plan_model and no steps reads every phase model as empty,
// and the plan model never stands in for another phase's.
func TestSampleReadsTheModelsOffTheRow(t *testing.T) {
	if s := sample("run-1", map[string]any{}); s.PlanModel != "" || s.BuildModel != "" || s.ReviewModel != "" {
		t.Fatalf("sample = %+v, want no model on a row that names none", s)
	}
	s := sample("run-2", map[string]any{planModelField: "p/plan"})
	if s.PlanModel != "p/plan" || s.BuildModel != "" || s.ReviewModel != "" {
		t.Fatalf("sample = %+v, want the plan model on the plan phase alone", s)
	}
}

// A newly measured PR's title is written on its run row as pr_title, on one
// line.
func TestRewritesRecordsThePRTitleOnTheRunRow(t *testing.T) {
	_, client := queue(t)
	ctx := context.Background()
	run := fresh("rewrites-title")
	forget(t, client, run)
	if err := NewRewrites(client).Record(ctx, run,
		dispatcher.Measured{MergedAt: mergeAt, PR: 7, Title: "FRG-1 add a\nwidget"}); err != nil {
		t.Fatal(err)
	}
	if got := readRow(t, client, run)[prTitleField]; got != "FRG-1 add a widget" {
		t.Fatalf("pr_title = %v, want the PR's title on one line", got)
	}
}

// The title a row holds is read with the rest of the measurement, and a row
// measured before the title was kept reads as an empty one.
func TestSampleReadsThePRTitleOffTheRow(t *testing.T) {
	row := map[string]any{prTitleField: "feat(runner): FRG-1 add the widget"}
	if got, want := sample("run-1", row).Title, "feat(runner): FRG-1 add the widget"; got != want {
		t.Fatalf("title = %q, want %q", got, want)
	}
	// A row measured before this change carries the measurement and no title.
	before := map[string]any{rewriteMergedAtField: mergeAt, rewriteAgentLinesField: int64(3)}
	if got := sample("run-old", before).Title; got != "" {
		t.Fatalf("title = %q, want a row with no pr_title read as empty", got)
	}
}

// titleText keeps a title on one line and within the limit, cutting a longer
// one back to a character boundary.
func TestTitleTextKeepsATitleToOneLineWithinTheLimit(t *testing.T) {
	limit := strings.Repeat("x", prTitleLimit)
	// 67 three-byte characters are 201 bytes, so a cut at the 200th byte splits
	// one: the stored title stops at the 66 that fill 198.
	euro := strings.Repeat("€", 67)
	// 50 four-byte characters are exactly the limit, so a cut one byte further
	// lands on a boundary and keeps all 50.
	emoji := strings.Repeat("🙂", 50)
	for _, tt := range []struct {
		name  string
		title string
		want  string
	}{
		{"a plain title is kept", "FRG-1 add the widget", "FRG-1 add the widget"},
		{"a newline becomes a space", "FRG-1 add a\nwidget", "FRG-1 add a widget"},
		{"a carriage return becomes a space", "FRG-1 a\rb", "FRG-1 a b"},
		{"a tab becomes a space", "FRG-1\ta b", "FRG-1 a b"},
		{"a NUL becomes a space", "FRG-1 a\x00b", "FRG-1 a b"},
		{"a title of the limit is kept whole", limit, limit},
		{"a title over the limit is cut to it", limit + "x", limit},
		{"a cut steps back to the character boundary", euro, strings.Repeat("€", 66)},
		{"a cut landing on a boundary keeps it whole", emoji + "x", emoji},
	} {
		if got := titleText(tt.title); got != tt.want {
			t.Errorf("%s: titleText(%q) = %q, want %q", tt.name, tt.title, got, tt.want)
		}
	}
}
