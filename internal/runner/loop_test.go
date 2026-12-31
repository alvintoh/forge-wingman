package runner

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// TestReviewRowsDoesNotCallARewordedFindingFixed covers a re-review that words
// the same finding differently: matched by text alone, the first wording would
// read as fixed beside a duplicate still open.
func TestReviewRowsDoesNotCallARewordedFindingFixed(t *testing.T) {
	guard := pendingFinding{key: "a.go\x00if x == nil", text: "guard at a.go:4 can be removed", stable: true}
	first := reviewPending("the retry never bounds its attempts")
	reworded := reviewPending("retries are unbounded")

	got := reviewRows([]fixRoundResult{{
		round:     2,
		issued:    append([]pendingFinding{guard}, first...),
		open:      reworded,
		rechecked: true,
	}}, false)
	want := []ReviewFinding{
		{Finding: guard.text, Resolution: "fixed in round 2"},
		{Finding: "the retry never bounds its attempts", Resolution: "addressed in round 2; the re-review still reported findings"},
		{Finding: "retries are unbounded", Resolution: "still open"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("rows = %+v, want %+v", got, want)
	}
}

// TestReviewRowsCallsAFindingFixedWhenTheReReviewIsClean is the other side: a
// re-review that reports nothing of its own has fixed every earlier finding.
func TestReviewRowsCallsAFindingFixedWhenTheReReviewIsClean(t *testing.T) {
	got := reviewRows([]fixRoundResult{{
		round:     2,
		issued:    reviewPending("the retry never bounds its attempts"),
		rechecked: true,
	}}, false)
	want := []ReviewFinding{{Finding: "the retry never bounds its attempts", Resolution: "fixed in round 2"}}
	if !slices.Equal(got, want) {
		t.Fatalf("rows = %+v, want %+v", got, want)
	}
}

// TestReviewRowsFollowsFindingsThroughBothFixRounds is the second round's own
// report: a finding the first re-check left open and the second fixed names the
// round that closed it, and one the second re-check still reports is marked
// open after that round.
func TestReviewRowsFollowsFindingsThroughBothFixRounds(t *testing.T) {
	guard := pendingFinding{key: "a.go\x00if x == nil", text: "guard at a.go:4 can be removed", stable: true}
	stubborn := reviewPending("the timeout is hard-coded")
	issued := []pendingFinding{guard, stubborn[0]}

	got := reviewRows([]fixRoundResult{
		{round: 2, issued: issued, open: issued, rechecked: true},
		{round: 3, issued: issued, open: stubborn, rechecked: true},
	}, false)
	want := []ReviewFinding{
		{Finding: guard.text, Resolution: "fixed in round 3"},
		{Finding: "the timeout is hard-coded", Resolution: "still open after round 3"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("rows = %+v, want %+v", got, want)
	}
}

// TestReviewRowsNamesTheRoundForAFindingOnlyTheLastReCheckMade covers a finding
// the last re-check reports that no fix round was given: after two rounds it
// reads open after the last one, like the findings a round did try.
func TestReviewRowsNamesTheRoundForAFindingOnlyTheLastReCheckMade(t *testing.T) {
	tried := reviewPending("the timeout is hard-coded")
	newly := reviewPending("the retry never bounds its attempts")

	got := reviewRows([]fixRoundResult{
		{round: 2, issued: tried, open: tried, rechecked: true},
		{round: 3, issued: tried, open: append(slices.Clone(tried), newly...), rechecked: true},
	}, false)
	want := []ReviewFinding{
		{Finding: "the timeout is hard-coded", Resolution: "still open after round 3"},
		{Finding: "the retry never bounds its attempts", Resolution: "still open after round 3"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("rows = %+v, want %+v", got, want)
	}
}

// TestTheStageBudgetsAndTheReserveAreNFR1sShares pins NFR-1's cap and the three
// shares drawn from it.
func TestTheStageBudgetsAndTheReserveAreNFR1sShares(t *testing.T) {
	for _, tt := range []struct {
		name string
		got  time.Duration
		want time.Duration
	}{
		{"nfr1BuildBudget", nfr1BuildBudget, 90 * time.Minute},
		{"nfr1ReviewFloor", nfr1ReviewFloor, 22 * time.Minute},
		{"nfr1CommitReserve", nfr1CommitReserve, 8 * time.Minute},
		{"nfr1RunCap", nfr1RunCap, 120 * time.Minute},
	} {
		if tt.got != tt.want {
			t.Errorf("%s = %s, want %s", tt.name, tt.got, tt.want)
		}
	}
}

// TestReviewBudgetIsTheCapLessWhatTheRunSpentAndTheReserve is AC1's arithmetic:
// the review's budget is what the run cap still leaves once the run's own time
// and the commit reserve are set aside, never below its floor.
func TestReviewBudgetIsTheCapLessWhatTheRunSpentAndTheReserve(t *testing.T) {
	started := time.Date(2026, 11, 10, 9, 0, 0, 0, time.UTC)
	for _, tt := range []struct {
		name    string
		elapsed time.Duration
		want    time.Duration
	}{
		{"a review beginning at once", 0, 112 * time.Minute},
		{"a build that finished 30 minutes in", 30 * time.Minute, 82 * time.Minute},
		{"a build that spent its whole budget", 90 * time.Minute, 22 * time.Minute},
		{"a run already past what the cap leaves", 115 * time.Minute, 22 * time.Minute},
	} {
		if got := reviewBudget(started, started.Add(tt.elapsed)); got != tt.want {
			t.Errorf("%s: review budget = %s, want %s", tt.name, got, tt.want)
		}
	}
}

// TestTheReviewFloorLeavesRoomToStartTheFirstPass holds the invariant the first
// pass relies on: it takes the stage's whole budget rather than the start-floor
// gate, so the floor must be at least the room a call needs or a stage could
// begin unable to start anything.
func TestTheReviewFloorLeavesRoomToStartTheFirstPass(t *testing.T) {
	if nfr1ReviewFloor < reviewStartRoom {
		t.Fatalf("the review floor %s leaves less than the %s a call needs to start", nfr1ReviewFloor, reviewStartRoom)
	}
}

// TestReviewCallTimeoutStartsNothingWithUnderThreeMinutesLeft is AC2's floor:
// three minutes left starts a call bounded by those three, two does not start
// one at all.
func TestReviewCallTimeoutStartsNothingWithUnderThreeMinutesLeft(t *testing.T) {
	started := time.Date(2026, 11, 10, 9, 0, 0, 0, time.UTC)
	budget := nfr1ReviewFloor
	for _, tt := range []struct {
		name       string
		configured time.Duration
		spent      time.Duration
		want       time.Duration
		wantOK     bool
	}{
		{"nothing spent", 0, 0, budget, true},
		{"a shorter agent timeout", 10 * time.Minute, 0, 10 * time.Minute, true},
		{"exactly the start room left", 0, budget - reviewStartRoom, 3 * time.Minute, true},
		{"under the start room left", 0, budget - reviewStartRoom + time.Minute, 0, false},
		{"the whole budget spent", 0, budget, 0, false},
	} {
		got, ok := roundTimeout(tt.configured, started, started.Add(tt.spent), budget, reviewStartRoom)
		if got != tt.want || ok != tt.wantOK {
			t.Errorf("%s: roundTimeout = %s, %v; want %s, %v", tt.name, got, ok, tt.want, tt.wantOK)
		}
	}
}

// TestReviewCallErrorNamesTheBudgetForACallTheStageClamped is AC2's labelling: a
// review call that timed out once the stage's budget was spent reports the
// budget running out, and one that timed out with budget left keeps its timeout.
func TestReviewCallErrorNamesTheBudgetForACallTheStageClamped(t *testing.T) {
	timedOut := stopWith(OutcomeAgentFailed, StopAgentTimeout, errors.New("agent exceeded 3m0s"))
	started := time.Date(2026, 11, 10, 9, 0, 0, 0, time.UTC)
	budget := nfr1ReviewFloor

	got := reviewCallError(timedOut, started.Add(budget), started, budget)
	var s *StopError
	if !errors.As(got, &s) || s.Outcome != OutcomeStopped || s.Reason != StopRunBudget {
		t.Fatalf("call at the stage's end = %v, want the review stage's spent-budget stop", got)
	}
	if want := "the review stage's 22-minute budget was spent"; s.Err.Error() != want {
		t.Fatalf("detail = %q, want %q", s.Err.Error(), want)
	}
	if got := reviewCallError(timedOut, started.Add(budget-time.Second), started, budget); got != timedOut {
		t.Fatalf("call with budget left = %v, want it unchanged", got)
	}
	other := errors.New("exit status 1")
	if got := reviewCallError(other, started.Add(budget), started, budget); got != other {
		t.Fatalf("non-timeout error = %v, want it unchanged", got)
	}
}

func TestRunLimitMinutesByStageWord(t *testing.T) {
	for _, tt := range []struct {
		stage string
		want  int
	}{
		{RunStagePlanning, 90},
		{RunStageBuilding, 120},
		{"", 120},
		{"settled", 120},
	} {
		if got := RunLimitMinutes(tt.stage); got != tt.want {
			t.Errorf("RunLimitMinutes(%q) = %d, want %d", tt.stage, got, tt.want)
		}
	}
}

// TestRunLimitMinutesAreWholeMinutes keeps the minutes the surface shows exact:
// a budget with a stray second would be floored to a limit the runner never stops at.
func TestRunLimitMinutesAreWholeMinutes(t *testing.T) {
	for name, limit := range map[string]time.Duration{"nfr1RunCap": nfr1RunCap, "nfr1BuildBudget": nfr1BuildBudget} {
		if limit%time.Minute != 0 {
			t.Errorf("%s = %s, want a whole number of minutes", name, limit)
		}
	}
}

// TestOpenFindingsCountsEveryWayAFindingCanEndUnfixed reads the count off the
// rows the loop itself writes, so a resolution reworded there is a failure
// here rather than a finding the Verification row stops counting.
func TestOpenFindingsCountsEveryWayAFindingCanEndUnfixed(t *testing.T) {
	reworded := reviewRows([]fixRoundResult{{
		round:     2,
		issued:    []pendingFinding{{key: "a", text: "a"}},
		open:      []pendingFinding{{key: "b", text: "b"}},
		rechecked: true,
	}}, false)
	rows := slices.Concat(reworded, []ReviewFinding{
		{Finding: "c", Resolution: findingResolution("c", map[string]bool{"c": true}, 2, true)},
		{Finding: "d", Resolution: findingResolution("d", nil, noFixRound, false)},
		{Finding: "e", Resolution: findingResolution("e", nil, 2, false)},
		{Finding: "f", Resolution: stillOpenAfter(2)},
		{Finding: "g", Resolution: findingResolution("g", nil, 2, true)},
		{Finding: "h", Resolution: fixedIn(1)},
	})

	if got := openByGrade(rows).total(); got != len(rows)-2 {
		t.Fatalf("open = %d of %d rows (%+v), want every row but the two fixed ones", got, len(rows), rows)
	}
	if got := openByGrade(nil).total(); got != 0 {
		t.Fatalf("openByGrade(nil).total() = %d, want 0", got)
	}
}

func TestRunBudgetLeft(t *testing.T) {
	now := time.Date(2026, 11, 13, 10, 0, 0, 0, time.UTC)
	for _, tt := range []struct {
		name    string
		elapsed time.Duration
		want    time.Duration
	}{
		{"a run just started", 0, 120 * time.Minute},
		{"a run part way through", 118 * time.Minute, 2 * time.Minute},
		{"a run past the cap", 130 * time.Minute, 0},
	} {
		if got := RunBudgetLeft(now.Add(-tt.elapsed), now); got != tt.want {
			t.Errorf("%s: RunBudgetLeft = %s, want %s", tt.name, got, tt.want)
		}
	}
}

// TestFindingsOnlyVerdictNeedsEveryCondition calls the verdict with each of its
// conditions broken in turn: only a stage that is not ready, ended without an
// error, left nothing held for the owner and left a finding open or a round
// unreviewed is held by its findings alone.
func TestFindingsOnlyVerdictNeedsEveryCondition(t *testing.T) {
	for _, tt := range []struct {
		name       string
		ready      bool
		open       int
		held       bool
		unreviewed bool
		err        error
		want       bool
	}{
		{"findings alone", false, 1, false, false, nil, true},
		{"an unreviewed round alone", false, 0, false, true, nil, true},
		{"a ready run", true, 1, false, false, nil, false},
		{"no finding open", false, 0, false, false, nil, false},
		{"a gate still failing", false, 1, true, true, nil, false},
		{"a review that errored", false, 1, false, false, errors.New("exit status 1"), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sum := &Summary{ReviewFindingsOpen: tt.open}
			if got := findingsOnlyVerdict(sum, tt.ready, tt.held, tt.unreviewed, tt.err); got != tt.want {
				t.Fatalf("findingsOnlyVerdict = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestNeedsOwnerVerdictNeedsEveryCondition calls the verdict with each of its
// conditions broken in turn: only a stage that is not ready, ended without an
// error and was held for the owner ends red for the owner.
func TestNeedsOwnerVerdictNeedsEveryCondition(t *testing.T) {
	for _, tt := range []struct {
		name  string
		ready bool
		held  bool
		err   error
		want  bool
	}{
		{"a gate still failing", false, true, nil, true},
		{"a ready run", true, true, nil, false},
		{"nothing held", false, false, nil, false},
		{"a review that errored", false, true, errors.New("exit status 1"), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := needsOwnerVerdict(tt.ready, tt.held, tt.err); got != tt.want {
				t.Fatalf("needsOwnerVerdict = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestLineFindingsKeysAFindingByItsTextWithoutTheGrade: the grade is read off,
// a ticket prefix after it still marks a ticket finding, and a grade with no
// finding after it is dropped.
func TestLineFindingsKeysAFindingByItsTextWithoutTheGrade(t *testing.T) {
	got := lineFindings([]string{"low: the name misleads", "high: ticket: AC3 is wrong", "med:", "the retry is unbounded"})
	want := []pendingFinding{
		{key: "the name misleads", text: "the name misleads", grade: GradeLow},
		{key: "ticket: AC3 is wrong", text: "ticket: AC3 is wrong", grade: GradeHigh, ticket: true},
		{key: "the retry is unbounded", text: "the retry is unbounded", grade: GradeHigh},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("findings = %+v, want %+v", got, want)
	}
}

// TestReviewRowsKeepsOneRowWithTheNewestGrade: a re-review that regrades a
// finding names the same one, so it stays one row, graded as last reported.
func TestReviewRowsKeepsOneRowWithTheNewestGrade(t *testing.T) {
	got := reviewRows([]fixRoundResult{
		{round: 2, issued: reviewPending("low: the timeout is hard-coded"), open: reviewPending("med: the timeout is hard-coded"), rechecked: true},
		{round: 3, issued: reviewPending("med: the timeout is hard-coded"), open: reviewPending("high: the timeout is hard-coded"), rechecked: true},
	}, false)
	want := []ReviewFinding{{Finding: "the timeout is hard-coded", Resolution: "still open after round 3", Grade: GradeHigh}}
	if !slices.Equal(got, want) {
		t.Fatalf("rows = %+v, want %+v", got, want)
	}
}

// TestStillOpenRowsKeepTheGrade: a non-high grade reaches the row when no fix
// round closed its finding.
func TestStillOpenRowsKeepTheGrade(t *testing.T) {
	if rows := stillOpenRows(reviewPending("med: no test covers the cap")); rows[0].Grade != GradeMed {
		t.Fatalf("still-open rows = %+v, want graded med", rows)
	}
}

// TestReviewRowsGradesAFindingOnlyTheLastReCheckMade: a finding first reported
// by the last re-check keeps the grade it was reported with.
func TestReviewRowsGradesAFindingOnlyTheLastReCheckMade(t *testing.T) {
	got := reviewRows([]fixRoundResult{{
		round: 2, issued: reviewPending("the retry is unbounded"), open: reviewPending("low: the name misleads"), rechecked: true,
	}}, false)
	if len(got) != 2 || got[1].Grade != GradeLow {
		t.Fatalf("rows = %+v, want the new finding graded low", got)
	}
}

// TestEveryReportOfAFailingGateHoldsTheEndOfItsOutput: a test runner prints its
// failures last, so a report that kept only the start would show none of them.
func TestEveryReportOfAFailingGateHoldsTheEndOfItsOutput(t *testing.T) {
	const first, failure = "first line", "(fail) the one that matters"
	long := first + "\n" + strings.Repeat("(pass) é\n", checkFeedbackLimit) + failure
	failing := gateFailure{gate: checkWebBuild, output: long}
	for name, report := range map[string]string{
		"a rebuild round":          checkFeedbackPrompt(checkWebBuild, long),
		"a fix round":              fixPrompt([]pendingFinding{{key: "a", text: "a"}}, failing),
		"the loop giving up":       checkGiveUpDetail(checkWebBuild, long, 3),
		"the pull request's notes": gateNote(failing, 1, "round limit"),
		"a round not pushed":       (&fixGateError{gate: checkWebBuild, output: long}).Error(),
	} {
		t.Run(name, func(t *testing.T) {
			if !strings.Contains(report, first) || !strings.Contains(report, failure) || !strings.Contains(report, "is cut") {
				t.Errorf("the report lacks the start, the end or the mark of the cut:\n%.300s", report)
			}
			if len(report) > checkFeedbackLimit+512 || !utf8.ValidString(report) {
				t.Errorf("the report is %d bytes, valid = %v", len(report), utf8.ValidString(report))
			}
		})
	}
}

func TestGateOutputCutsOnlyWhatIsOverTheLimit(t *testing.T) {
	whole := strings.Repeat("x", checkFeedbackLimit)
	if got := gateOutput(whole); got != whole {
		t.Errorf("an output at the limit came back as %d bytes, want it unchanged", len(got))
	}
	// Each length puts the two cuts at another byte of a three-byte rune.
	for pad := range 3 {
		got := gateOutput(strings.Repeat("a", pad) + strings.Repeat("…", checkFeedbackLimit))
		if len(got) > checkFeedbackLimit || !utf8.ValidString(got) {
			t.Errorf("with %d bytes before, %d bytes, valid = %v", pad, len(got), utf8.ValidString(got))
		}
	}
}
