package runner

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func validSummary() Summary {
	return Summary{
		Outcome: OutcomeBuilt,
		Phase:   PhaseCommit,
		Steps: []Step{{
			Phase:             PhaseBuild,
			Round:             1,
			Model:             "opencode-go/x",
			CompletionsObject: completionsObject("1-1", PhaseBuild, 1),
			At:                finalizeNow.Add(-30 * time.Minute),
		}},
		EditedFiles:  []string{"version.go"},
		DurationsMS:  map[string]int64{"build": 10},
		RuleStackSHA: testSHA,
		Branch:       BranchName(testTicket.BranchSegment(), "1-1"),
		StartedAt:    finalizeNow.Add(-time.Hour),
	}
}

func TestParseSummaryAcceptsWhatABuildReports(t *testing.T) {
	raw, err := validSummary().Encode()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParseSummary(raw, "1-1", testTicket, finalizeNow); err != nil {
		t.Fatal(err)
	}
}

func TestParseSummaryAcceptsARepairRun(t *testing.T) {
	for _, phase := range []Phase{PhaseRebase, "gate-repair"} {
		s := validSummary()
		s.Steps = append(s.Steps, Step{Phase: phase, Round: 1, Model: "opencode-go/x",
			CompletionsObject: completionsObject("1-1", phase, 1), At: finalizeNow.Add(-10 * time.Minute)})
		s.DurationsMS[string(phase)] = 10
		s.Cache = map[string]PhaseCache{string(phase): {FirstFresh: 10, FirstCached: 90, CachedShare: 0.9}}
		raw, err := s.Encode()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ParseSummary(raw, "1-1", testTicket, finalizeNow); err != nil {
			t.Fatalf("a %s round's summary was refused: %v", phase, err)
		}
	}
}

func TestParseSummaryAcceptsAFixReviewRun(t *testing.T) {
	s := validSummary()
	s.Steps = append(s.Steps, Step{Phase: PhaseFixReview, Round: 1, Model: "opencode-go/h",
		CompletionsObject: completionsObject("1-1", PhaseFixReview, 1), At: finalizeNow.Add(-20 * time.Minute)})
	s.Cache = map[string]PhaseCache{string(PhaseFixReview): {FirstFresh: 10, FirstCached: 90, CachedShare: 0.9}}
	s.setReviewFindings([]ReviewFinding{{Finding: "f", Resolution: "still open", Source: "opencode-go/h"}})
	raw, err := s.Encode()
	if err != nil {
		t.Fatal(err)
	}
	got, err := ParseSummary(raw, "1-1", testTicket, finalizeNow)
	if err != nil {
		t.Fatal(err)
	}
	if got.ReviewFindings[0].Source != "opencode-go/h" {
		t.Fatalf("findings = %+v, want the source kept", got.ReviewFindings)
	}
}

func TestParseSummaryRejectsAFindingSourceThatIsNotAModel(t *testing.T) {
	s := validSummary()
	s.ReviewFindings = []ReviewFinding{{Finding: "f", Resolution: "still open", Source: "not a model"}}
	s.ReviewFindingsOpen = 1
	raw, err := s.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParseSummary(raw, "1-1", testTicket, finalizeNow); err == nil || !strings.Contains(err.Error(), "source") {
		t.Fatalf("err = %v, want the source rejected", err)
	}
}

// validFixRound is a fix round whose step is this run's own, so a summary
// carrying it is one the record job accepts.
func validFixRound() ReviewFixRound {
	return ReviewFixRound{
		Step: Step{Phase: PhaseFix, Round: 1, Model: "opencode-go/x", CompletionsObject: completionsObject("1-1", PhaseFix, 1),
			At: finalizeNow.Add(-10 * time.Minute)},
		Findings: []string{"a finding"}, Declined: []DeclinedFinding{{Finding: "b", Reason: "why"}}, Resolved: 1, Reviewed: true, Commit: testSHA,
	}
}

func TestParseSummaryKeepsTheFixRounds(t *testing.T) {
	s := validSummary()
	s.FixRounds = []ReviewFixRound{validFixRound()}
	raw, err := s.Encode()
	if err != nil {
		t.Fatal(err)
	}
	got, err := ParseSummary(raw, "1-1", testTicket, finalizeNow)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.FixRounds) != 1 || got.FixRounds[0].Declined[0].Reason != "why" || got.FixRounds[0].Resolved != 1 {
		t.Fatalf("fix rounds = %+v, want the round with its decline and counts", got.FixRounds)
	}
}

// TestEncodeShedsFixRoundsBeforeSteps: a summary over the size limit drops the
// oldest fix rounds first, since each round's step is also in Steps and settles
// the run's cost.
func TestEncodeShedsFixRoundsBeforeSteps(t *testing.T) {
	s := validSummary()
	round := validFixRound()
	round.Findings = []string{strings.Repeat("x", maxFindingBytes)}
	for range 200 {
		s.FixRounds = append(s.FixRounds, round)
	}
	raw, err := s.Encode()
	if err != nil {
		t.Fatal(err)
	}
	var got Summary
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Steps) != 1 || len(got.FixRounds) == 0 || len(got.FixRounds) >= 200 || len(raw) > maxSummaryBytes {
		t.Fatalf("%d steps and %d fix rounds in %d bytes, want the steps kept and some rounds shed to fit", len(got.Steps), len(got.FixRounds), len(raw))
	}
}

func TestParseSummaryAcceptsTheChecksDuration(t *testing.T) {
	s := validSummary()
	s.DurationsMS["checks"] = 4000
	raw, err := s.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParseSummary(raw, "1-1", testTicket, finalizeNow); err != nil {
		t.Fatal(err)
	}
}

// TestParseSummaryKeepsThePhasesCacheFigures asserts a phase's first-request
// fresh and cached tokens and its cached share survive the summary round trip
// (AC1).
func TestParseSummaryKeepsThePhasesCacheFigures(t *testing.T) {
	s := validSummary()
	s.Cache = map[string]PhaseCache{"build": {FirstFresh: 10, FirstCached: 90, CachedShare: 0.9}}
	raw, err := s.Encode()
	if err != nil {
		t.Fatal(err)
	}
	got, err := ParseSummary(raw, "1-1", testTicket, finalizeNow)
	if err != nil {
		t.Fatal(err)
	}
	if want := (PhaseCache{FirstFresh: 10, FirstCached: 90, CachedShare: 0.9}); got.Cache["build"] != want {
		t.Fatalf("cache = %+v, want %+v", got.Cache, want)
	}
}

// TestPhaseCacheCellPrintsThePhasesSharesOrTheWordForAMissingOne asserts a phase
// reads as the share of its first request and of its whole input, as none for a
// phase the run made no model request in, and as not recorded for a run whose
// figures were never recorded at all, so a view never prints a share that was
// never read.
func TestPhaseCacheCellPrintsThePhasesSharesOrTheWordForAMissingOne(t *testing.T) {
	cache := map[string]PhaseCache{
		string(PhaseBuild): {FirstFresh: 10, FirstCached: 90, CachedShare: 0.75},
	}
	if got, want := PhaseCacheCell(cache, PhaseBuild), "90% first, 75% phase"; got != want {
		t.Errorf("a phase the run recorded = %q, want %q", got, want)
	}
	if got, want := PhaseCacheCell(cache, PhasePlan), PhaseCacheNone; got != want {
		t.Errorf("a phase the run made no request in = %q, want %q", got, want)
	}
	if got, want := PhaseCacheCell(nil, PhaseBuild), PhaseCacheNotRecorded; got != want {
		t.Errorf("a run with no figures recorded = %q, want %q", got, want)
	}
	if got, want := PhaseCacheCell(map[string]PhaseCache{string(PhaseBuild): {}}, PhaseBuild), PhaseCacheNotRecorded; got != want {
		t.Errorf("a phase that read no tokens = %q, want %q, never 0%%", got, want)
	}
}

// TestPhaseCacheFirstShareIsTheFractionThePhaseCellPrints asserts a phase's first
// share is nil exactly where its cell prints a word, a present share of zero is
// a number and not nil, and every present share is the figure the cell prints to
// that figure's own rounding. The boundary rows pin the numbers as the exact
// fractions, 0.625 and 0.375, not the rounded 0.62 and 0.38.
func TestPhaseCacheFirstShareIsTheFractionThePhaseCellPrints(t *testing.T) {
	tests := []struct {
		name  string
		cache map[string]PhaseCache
		phase Phase
		// share is the first-request fraction, read only for a phase that prints
		// figures.
		share float64
		cell  string
	}{
		{"a recorded phase", map[string]PhaseCache{string(PhaseBuild): {FirstFresh: 10, FirstCached: 90, CachedShare: 0.75}},
			PhaseBuild, 0.9, "90% first, 75% phase"},
		{"a first request that read nothing from cache", map[string]PhaseCache{string(PhaseBuild): {FirstFresh: 500, FirstCached: 0, CachedShare: 0}},
			PhaseBuild, 0, "0% first, 0% phase"},
		{"a run with no plan stage", map[string]PhaseCache{string(PhaseBuild): {FirstFresh: 10, FirstCached: 90, CachedShare: 0.75}},
			PhasePlan, 0, PhaseCacheNone},
		{"no cache map", nil, PhaseBuild, 0, PhaseCacheNotRecorded},
		{"an empty cache map", map[string]PhaseCache{}, PhaseBuild, 0, PhaseCacheNotRecorded},
		{"a first request that read no tokens", map[string]PhaseCache{string(PhaseBuild): {FirstFresh: 0, FirstCached: 0, CachedShare: 0.4}},
			PhaseBuild, 0, PhaseCacheNotRecorded},
		{"a share on the boundary that rounds down", map[string]PhaseCache{string(PhaseBuild): {FirstFresh: 3, FirstCached: 5, CachedShare: 0.5}},
			PhaseBuild, 0.625, "62% first, 50% phase"},
		{"a share on the boundary that rounds up", map[string]PhaseCache{string(PhaseBuild): {FirstFresh: 5, FirstCached: 3, CachedShare: 0.5}},
			PhaseBuild, 0.375, "38% first, 50% phase"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			first := PhaseCacheFirstShare(tt.cache, tt.phase)
			cell := PhaseCacheCell(tt.cache, tt.phase)
			if cell != tt.cell {
				t.Fatalf("cell = %q, want %q", cell, tt.cell)
			}
			word := cell == PhaseCacheNone || cell == PhaseCacheNotRecorded
			if word != (first == nil) {
				t.Fatalf("share = %v for the cell %q, want nil exactly when the cell is a word", first, cell)
			}
			if word {
				return
			}
			if *first != tt.share {
				t.Errorf("share = %v, want %v", *first, tt.share)
			}
			var printedFirst, printedWhole float64
			if _, err := fmt.Sscanf(cell, "%f%% first, %f%% phase", &printedFirst, &printedWhole); err != nil {
				t.Fatalf("cell %q does not print two percentages: %v", cell, err)
			}
			if math.Abs(*first*100-printedFirst) > 0.5 {
				t.Errorf("share %v is more than half a point from the cell %q", *first, cell)
			}
		})
	}
}

func TestParseSummaryRejects(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Summary)
	}{
		{"an outcome only the record job derives", func(s *Summary) { s.Outcome = OutcomePROpened }},
		{"an unknown outcome", func(s *Summary) { s.Outcome = "shipped" }},
		{"a stop reason only the record job derives", func(s *Summary) {
			s.Outcome, s.StopReason = OutcomeInfraFailure, StopNoBuildRecord
		}},
		{"an unknown stop reason", func(s *Summary) { s.Outcome, s.StopReason = OutcomeStopped, "tired" }},
		{"a built run with a stop reason", func(s *Summary) { s.StopReason = StopCommit }},
		{"a stop without a reason", func(s *Summary) { s.Outcome = OutcomeStopped }},
		{"the pr phase", func(s *Summary) { s.Phase = PhasePR }},
		{"no phase", func(s *Summary) { s.Phase = "" }},
		{"a malformed model", func(s *Summary) { s.Steps[0].Model = "big pickle" }},
		{"a step naming a harness this run cannot route to", func(s *Summary) { s.Steps[0].Harness = "no-such-harness" }},
		{"negative tokens", func(s *Summary) { s.Steps[0].Tokens.Input = -1 }},
		{"a negative cost", func(s *Summary) { s.Steps[0].Tokens.Cost = -0.1 }},
		{"negative diff lines", func(s *Summary) { s.DiffLines.Removed = -1 }},
		{"too many diff lines", func(s *Summary) { s.DiffLines.Added = maxCount + 1 }},
		{"an empty edited file", func(s *Summary) { s.EditedFiles = []string{""} }},
		{"an edited file with a NUL", func(s *Summary) { s.EditedFiles = []string{"a\x00b"} }},
		{"an absolute edited file", func(s *Summary) { s.EditedFiles = []string{"/etc/passwd"} }},
		{"an edited file above the repository", func(s *Summary) { s.EditedFiles = []string{"../x"} }},
		{"an edited file through a parent segment", func(s *Summary) { s.EditedFiles = []string{"a/../b"} }},
		{"an edited file ending in a parent segment", func(s *Summary) { s.EditedFiles = []string{"a/.."} }},
		{"an empty plan file", func(s *Summary) { s.PlanFiles = []string{""} }},
		{"a plan file with a NUL", func(s *Summary) { s.PlanFiles = []string{"a\x00b"} }},
		{"an absolute plan file", func(s *Summary) { s.PlanFiles = []string{"/etc/passwd"} }},
		{"a plan file through a parent segment", func(s *Summary) { s.PlanFiles = []string{"a/../b"} }},
		{"an absolute read file", func(s *Summary) { s.ReadFiles = []string{"/etc/passwd"} }},
		{"a read file through a parent segment", func(s *Summary) { s.ReadFiles = []string{"a/../b"} }},
		{"a negative peak context", func(s *Summary) { s.PeakContextTokens = -1 }},
		{"a negative step peak context", func(s *Summary) { s.Steps[0].PeakContextTokens = -1 }},
		{"a step peak context over the ceiling", func(s *Summary) { s.Steps[0].PeakContextTokens = maxCount + 1 }},
		{"a peak context over the ceiling", func(s *Summary) { s.PeakContextTokens = maxCount + 1 }},
		{"a negative omitted review finding count", func(s *Summary) { s.ReviewFindingsOmitted = -1 }},
		{"a ticket reading over two lines", func(s *Summary) {
			s.ReviewFindings = []ReviewFinding{{Finding: "ticket: AC2 is wrong", Resolution: "fixed in round 2", Reading: "AC2\nholds"}}
		}},
		{"a negative open review finding count", func(s *Summary) { s.ReviewFindingsOpen = -1 }},
		{"findings-only beside a ready run", func(s *Summary) {
			s.Ready, s.FindingsOnly = true, true
			s.ReviewFindings = []ReviewFinding{{Finding: "a", Resolution: "still open"}}
			s.ReviewFindingsOpen = 1
		}},
		{"findings-only with no finding open", func(s *Summary) { s.FindingsOnly = true }},
		{"findings-only beside a stop", func(s *Summary) {
			s.FindingsOnly = true
			s.ReviewFindings = []ReviewFinding{{Finding: "a", Resolution: "still open"}}
			s.ReviewFindingsOpen = 1
			s.Outcome, s.StopReason = OutcomeStopped, StopSecretInBranch
		}},
		{"needs-owner beside a ready run", func(s *Summary) { s.Ready, s.NeedsOwner = true, true }},
		{"needs-owner beside findings-only", func(s *Summary) {
			s.FindingsOnly, s.NeedsOwner = true, true
			s.ReviewFindings = []ReviewFinding{{Finding: "a", Resolution: "still open"}}
			s.ReviewFindingsOpen = 1
		}},
		{"needs-owner beside a stop", func(s *Summary) {
			s.NeedsOwner = true
			s.Outcome, s.StopReason = OutcomeStopped, StopSecretInBranch
		}},
		{"more open review findings than findings", func(s *Summary) {
			s.ReviewFindings = []ReviewFinding{{Finding: "a", Resolution: "still open"}}
			s.ReviewFindingsOmitted = 1
			s.ReviewFindingsOpen = 3
		}},
		{"a negative untested guard count", func(s *Summary) { s.GuardsUntested = -1 }},
		{"an untested guard count over the ceiling", func(s *Summary) { s.GuardsUntested = int(maxCount) + 1 }},
		{"a second fix round numbered zero", func(s *Summary) {
			s.ReviewSecondRound = &FixRoundCost{Round: 0, DurationMS: 1}
		}},
		{"a second fix round over the ceiling", func(s *Summary) {
			s.ReviewSecondRound = &FixRoundCost{Round: int(maxCount) + 1, DurationMS: 1}
		}},
		{"a second fix round with negative tokens", func(s *Summary) {
			s.ReviewSecondRound = &FixRoundCost{Round: 3, Tokens: Usage{Input: -1}, DurationMS: 1}
		}},
		{"a second fix round with a negative duration", func(s *Summary) {
			s.ReviewSecondRound = &FixRoundCost{Round: 3, DurationMS: -1}
		}},
		{"a second fix round over the duration ceiling", func(s *Summary) {
			s.ReviewSecondRound = &FixRoundCost{Round: 3, DurationMS: maxPhaseDuration.Milliseconds() + 1}
		}},
		{"a fix round wearing another run's completions", func(s *Summary) {
			r := validFixRound()
			r.Step.CompletionsObject = "completions/1-2-fix-1.jsonl"
			s.FixRounds = []ReviewFixRound{r}
		}},
		{"a fix round with a negative new count", func(s *Summary) {
			r := validFixRound()
			r.New = -1
			s.FixRounds = []ReviewFixRound{r}
		}},
		{"a fix round with counts and no completed re-review", func(s *Summary) {
			r := validFixRound()
			r.Reviewed = false
			s.FixRounds = []ReviewFixRound{r}
		}},
		{"a start time over a week old", func(s *Summary) { s.StartedAt = finalizeNow.Add(-8 * 24 * time.Hour) }},
		{"another run's completions", func(s *Summary) { s.Steps[0].CompletionsObject = "completions/1-2-build-1.jsonl" }},
		{"a completions path escape", func(s *Summary) { s.Steps[0].CompletionsObject = "completions/../x.jsonl" }},
		{"a step wearing another step's completions name", func(s *Summary) {
			s.Steps[0].CompletionsObject = completionsObject("1-1", PhaseBuild, 2)
		}},
		{"another run's branch", func(s *Summary) { s.Branch = "wingman/abc-12-9-1" }},
		{"a duration for another phase", func(s *Summary) { s.DurationsMS = map[string]int64{"pr": 1} }},
		{"a negative duration", func(s *Summary) { s.DurationsMS = map[string]int64{"build": -1} }},
		{"a negative step duration", func(s *Summary) { s.Steps[0].DurationMS = -1 }},
		{"a negative step cost", func(s *Summary) { s.Steps[0].Tokens.Cost = -1 }},
		{"a step cost over the ceiling", func(s *Summary) { s.Steps[0].Tokens.Cost = maxCost + 1 }},
		{"a step duration past the bound", func(s *Summary) {
			s.Steps[0].DurationMS = maxPhaseDuration.Milliseconds() + 1
		}},
		{"cache figures for something that is not a build phase", func(s *Summary) {
			s.Cache = map[string]PhaseCache{"pr": {FirstFresh: 1}}
		}},
		{"a negative first-request token count", func(s *Summary) {
			s.Cache = map[string]PhaseCache{"build": {FirstFresh: -1}}
		}},
		{"a first-request token count over the ceiling", func(s *Summary) {
			s.Cache = map[string]PhaseCache{"build": {FirstCached: maxCount + 1}}
		}},
		{"a cached share above one", func(s *Summary) {
			s.Cache = map[string]PhaseCache{"build": {CachedShare: 1.5}}
		}},
		{"a negative cached share", func(s *Summary) {
			s.Cache = map[string]PhaseCache{"build": {CachedShare: -0.1}}
		}},
		{"a sha that is not one", func(s *Summary) { s.RuleStackSHA = "main" }},
		{"a commit subject over two lines", func(s *Summary) { s.CommitSubject = "feat: ABC-12 x\nmore" }},
		{"a PR summary over two lines", func(s *Summary) { s.PRSummary = "Adds it.\nmore" }},
		{"no start time", func(s *Summary) { s.StartedAt = time.Time{} }},
		{"a start time in the future", func(s *Summary) { s.StartedAt = finalizeNow.Add(time.Hour) }},
		{"a step with no start time", func(s *Summary) { s.Steps[0].At = time.Time{} }},
		{"a step starting before the run", func(s *Summary) { s.Steps[0].At = s.StartedAt.Add(-time.Hour) }},
		{"a step starting in the future", func(s *Summary) { s.Steps[0].At = finalizeNow.Add(time.Hour) }},
		{"a built run with no branch", func(s *Summary) { s.Branch = "" }},
		{"a built run with no model", func(s *Summary) { s.Steps[0].Model = "" }},
		{"a built run with no completions", func(s *Summary) { s.Steps[0].CompletionsObject = "" }},
		{"a built run with no build step", func(s *Summary) { s.Steps = nil }},
		{"an agent failure with no completions", func(s *Summary) {
			s.Outcome, s.StopReason, s.Phase = OutcomeAgentFailed, StopAgentExit, PhaseBuild
			s.Steps[0].CompletionsObject = ""
		}},
		{"a plan stop with no branch", func(s *Summary) {
			s.Outcome, s.StopReason, s.Phase, s.Branch = OutcomeStopped, StopPlanInvalid, PhasePlan, ""
		}},
		{"a plan agent failure with a build-phase step", func(s *Summary) {
			s.Outcome, s.StopReason, s.Phase = OutcomeAgentFailed, StopAgentExit, PhasePlan
		}},
		{"a budget stop with no build step", func(s *Summary) {
			s.Outcome, s.StopReason, s.Phase, s.Steps = OutcomeBudgetStop, StopAllowanceExhausted, PhaseBuild, nil
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := validSummary()
			tt.mutate(&s)
			raw, err := s.Encode()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := ParseSummary(raw, "1-1", testTicket, finalizeNow); err == nil {
				t.Fatalf("accepted %s", raw)
			}
		})
	}
}

func TestParseSummaryRejectsMalformedJSON(t *testing.T) {
	good, err := validSummary().Encode()
	if err != nil {
		t.Fatal(err)
	}
	for name, raw := range map[string]string{
		"not json":      "outcome=built",
		"unknown field": strings.Replace(good, `{"outcome"`, `{"record_id":"x","outcome"`, 1),
		"trailing data": good + good,
		"oversized":     strings.Repeat(" ", maxSummaryBytes+1),
		"too many edited files": strings.Replace(good, `"edited_files":["version.go"]`,
			`"edited_files":[`+strings.Repeat(`"a",`, maxEditedFiles)+`"a"]`, 1),
		"too many plan files": strings.Replace(good, `"edited_files":["version.go"]`,
			`"edited_files":["version.go"],"plan_files":[`+strings.Repeat(`"a",`, maxEditedFiles)+`"a"]`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseSummary(raw, "1-1", testTicket, finalizeNow); err == nil {
				t.Fatal("accepted")
			}
		})
	}
}

func TestParseSummaryCapsAndCleansStrings(t *testing.T) {
	s := validSummary()
	s.Outcome, s.StopReason = OutcomeInfraFailure, StopCommit
	s.StopDetail = strings.Repeat("x", 3*stopDetailLimit) + "\xff"
	raw, err := s.Encode()
	if err != nil {
		t.Fatal(err)
	}
	got, err := ParseSummary(raw, "1-1", testTicket, finalizeNow)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.StopDetail) > stopDetailLimit+len("…") || !utf8.ValidString(got.StopDetail) {
		t.Fatalf("stop detail of %d bytes, valid %v", len(got.StopDetail), utf8.ValidString(got.StopDetail))
	}
}

func TestParseSummaryCapsTheCommitFields(t *testing.T) {
	s := validSummary()
	s.CommitSubject = strings.Repeat("s", 2*stopDetailLimit)
	s.PRSummary = strings.Repeat("p", 2*stopDetailLimit)
	s.CommitBody = strings.Repeat("b", maxTicketBodyBytes+1)
	raw, err := s.Encode()
	if err != nil {
		t.Fatal(err)
	}
	got, err := ParseSummary(raw, "1-1", testTicket, finalizeNow)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.CommitSubject) > stopDetailLimit+len("…") || len(got.PRSummary) > stopDetailLimit+len("…") ||
		len(got.CommitBody) > maxTicketBodyBytes+len("…") {
		t.Fatalf("commit fields of %d, %d and %d bytes", len(got.CommitSubject), len(got.PRSummary), len(got.CommitBody))
	}
}

func TestParseSummaryCapsEveryFilePath(t *testing.T) {
	s := validSummary()
	long := strings.Repeat("a", 3*maxPathBytes)
	s.EditedFiles = []string{long}
	s.PlanFiles = []string{long}
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	got, err := ParseSummary(string(b), "1-1", testTicket, finalizeNow)
	if err != nil {
		t.Fatal(err)
	}
	for _, files := range [][]string{got.EditedFiles, got.PlanFiles} {
		if len(files) != 1 {
			t.Fatalf("files = %v, want one", files)
		}
		for _, f := range files {
			if len(f) > maxPathBytes+len("…") {
				t.Fatalf("file path of %d bytes survived the cap", len(f))
			}
		}
	}
}

func TestEncodeFitsTheLimitAndStaysOnOneLine(t *testing.T) {
	s := validSummary()
	s.EditedFiles = make([]string, 5*maxEditedFiles)
	for i := range s.EditedFiles {
		s.EditedFiles[i] = strings.Repeat("\n", 2*maxPathBytes)
	}
	s.PlanFiles = s.EditedFiles
	raw, err := s.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) > maxSummaryBytes || strings.ContainsAny(raw, "\r\n") {
		t.Fatalf("summary of %d bytes, multiline %v", len(raw), strings.ContainsAny(raw, "\r\n"))
	}
	var encoded Summary
	if err := json.Unmarshal([]byte(raw), &encoded); err != nil {
		t.Fatal(err)
	}
	if len(encoded.Steps) != 1 {
		t.Fatalf("steps = %d, want the build step its ending requires kept before edited files shrink", len(encoded.Steps))
	}
	for _, files := range [][]string{encoded.EditedFiles, encoded.PlanFiles} {
		for _, f := range files {
			if len(f) > maxPathBytes+len("…") {
				t.Fatalf("encoded a file path of %d bytes", len(f))
			}
		}
	}
	if _, err := ParseSummary(raw, "1-1", testTicket, finalizeNow); err != nil {
		t.Fatal(err)
	}
}

func TestParseSummaryAcceptsEveryBuildEnding(t *testing.T) {
	for e := range buildEndings {
		s := Summary{Outcome: e.outcome, StopReason: e.reason, Phase: e.phase, StartedAt: finalizeNow}
		if e.phase == PhasePlan || e.phase == PhaseBuild || e.phase == PhaseReview || e.phase == PhaseCommit {
			s.Branch = BranchName(testTicket.BranchSegment(), "1-1")
		}
		agentPhase := e.phase
		if e.phase == PhaseCommit {
			agentPhase = PhaseBuild
		}
		if e.phase == PhaseCommit || e.outcome == OutcomeAgentFailed || e.outcome == OutcomeBudgetStop {
			s.Steps = []Step{{
				Phase: agentPhase, Round: 1, Model: "opencode-go/x",
				CompletionsObject: completionsObject("1-1", agentPhase, 1),
				At:                finalizeNow.Add(-time.Minute),
			}}
		}
		raw, err := s.Encode()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ParseSummary(raw, "1-1", testTicket, finalizeNow); err != nil {
			t.Errorf("%s/%s at %q: %v", e.outcome, e.reason, e.phase, err)
		}
	}
}

func TestParseSummaryRejectsEndingsABuildCannotReach(t *testing.T) {
	for _, e := range []ending{
		{OutcomeStopped, StopProjectionMissing, PhaseCommit},
		{OutcomeInfraFailure, StopProjectionMissing, PhaseProjection},
		{OutcomeAgentFailed, StopAgentExit, PhaseCommit},
		{OutcomeAgentFailed, StopCommit, PhaseCommit},
		{OutcomeInfraFailure, "", PhaseCommit},
		{OutcomeBuilt, "", PhaseBuild},
		{OutcomeNoChanges, "", PhaseProjection},
		{OutcomeInfraFailure, StopSetup, PhaseProjection},
		{OutcomeInfraFailure, StopPanic, ""},
		{OutcomeStopped, StopWorktree, PhaseWorktree},
		// A review-phase failure other than a formatter leaving the run's diff
		// forces a draft and the build proceeds to PhaseCommit instead (FR-5).
		{OutcomeStopped, StopReviewInvalid, PhaseReview},
		{OutcomeInfraFailure, StopChecksRun, PhaseReview},
		// A stop reason the build never defines is rejected at commit.
		{OutcomeStopped, "out-of-plan", PhaseCommit},
	} {
		s := Summary{Outcome: e.outcome, StopReason: e.reason, Phase: e.phase, StartedAt: finalizeNow}
		raw, err := s.Encode()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ParseSummary(raw, "1-1", testTicket, finalizeNow); err == nil {
			t.Errorf("accepted %s/%s at %q", e.outcome, e.reason, e.phase)
		}
	}
}

func TestParseSummaryAcceptsSeveralStepsEachUnderItsOwnCompletionsName(t *testing.T) {
	s := validSummary()
	s.Steps = append(s.Steps, Step{
		Phase: PhaseBuild, Round: 2, Model: "opencode-go/x",
		CompletionsObject: completionsObject("1-1", PhaseBuild, 2),
		At:                finalizeNow.Add(-29 * time.Minute),
	})
	raw, err := s.Encode()
	if err != nil {
		t.Fatal(err)
	}
	got, err := ParseSummary(raw, "1-1", testTicket, finalizeNow)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Steps) != 2 || got.Steps[0].CompletionsObject == got.Steps[1].CompletionsObject {
		t.Fatalf("steps = %+v", got.Steps)
	}
}

func TestEncodeDropsTheOldestStepsWhenEditedFilesAloneIsNotEnough(t *testing.T) {
	s := validSummary()
	s.EditedFiles = nil
	for i := range 700 {
		s.Steps = append(s.Steps, Step{
			Phase: PhaseBuild, Round: i + 2, Model: "opencode-go/x",
			CompletionsObject: completionsObject("1-1", PhaseBuild, i+2),
		})
	}
	want := len(s.Steps)

	raw, err := s.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) > maxSummaryBytes {
		t.Fatalf("summary is %d bytes, over %d", len(raw), maxSummaryBytes)
	}
	var got Summary
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Steps) == 0 || len(got.Steps) >= want {
		t.Fatalf("kept %d of %d steps, want some trimmed", len(got.Steps), want)
	}
	if got.Steps[0].Round != s.Steps[want-len(got.Steps)].Round {
		t.Fatalf("kept steps do not start where the oldest were dropped: first round %d", got.Steps[0].Round)
	}
}

func TestStepRejectsAModelTooLongToRecord(t *testing.T) {
	step := Step{Phase: PhaseBuild, Round: 1, Model: overLongModel, CompletionsObject: completionsObject("1-1", PhaseBuild, 1)}
	if err := step.validate("1-1"); err == nil {
		t.Fatal("a step recorded a model past the length limit")
	}
	step.Model = "p/" + strings.Repeat("a", maxModelBytes-2)
	if err := step.validate("1-1"); err != nil {
		t.Fatal(err)
	}
}

// TestParseSummaryKeepsTheAgentsReadsAndPeakContext asserts the files an agent
// read and the largest context a request read survive the summary round trip.
func TestParseSummaryKeepsTheAgentsReadsAndPeakContext(t *testing.T) {
	s := validSummary()
	s.ReadFiles = []string{"a.go", "b.go"}
	s.PeakContextTokens = 480000
	raw, err := s.Encode()
	if err != nil {
		t.Fatal(err)
	}
	got, err := ParseSummary(raw, "1-1", testTicket, finalizeNow)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got.ReadFiles, s.ReadFiles) || got.PeakContextTokens != s.PeakContextTokens {
		t.Fatalf("read files %q, peak context %d, want %q and %d",
			got.ReadFiles, got.PeakContextTokens, s.ReadFiles, s.PeakContextTokens)
	}
}

// TestParseSummaryRejectsTooManyReadFiles covers a summary that did not come
// through Encode, which is what caps a build's own list: a run reports the
// files it read, never an unbounded pile of them.
func TestParseSummaryRejectsTooManyReadFiles(t *testing.T) {
	s := validSummary()
	s.ReadFiles = make([]string, maxEditedFiles+1)
	for i := range s.ReadFiles {
		s.ReadFiles[i] = "a.go"
	}
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParseSummary(string(raw), "1-1", testTicket, finalizeNow); err == nil {
		t.Fatal("a summary carrying more read files than a run can report was accepted")
	}
}

// TestParseSummaryKeepsTheReviewFindings asserts the pre-open review's findings
// and how the run left them survive the trip to the job that renders the PR.
func TestParseSummaryKeepsTheReviewFindings(t *testing.T) {
	s := validSummary()
	s.setReviewFindings([]ReviewFinding{
		{Finding: "guard at a.go:4 can be removed and every test in . still passes", Resolution: "fixed in round 2", Grade: GradeMed},
		{Finding: "the retry never bounds its attempts", Resolution: "still open"},
	})
	raw, err := s.Encode()
	if err != nil {
		t.Fatal(err)
	}
	got, err := ParseSummary(raw, "1-1", testTicket, finalizeNow)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got.ReviewFindings, s.ReviewFindings) {
		t.Fatalf("findings = %+v, want %+v", got.ReviewFindings, s.ReviewFindings)
	}
}

// TestSetReviewFindingsCountsWhatTheCapLeavesOut keeps the findings past the
// cap as a count that reaches the job rendering the PR.
func TestSetReviewFindingsCountsWhatTheCapLeavesOut(t *testing.T) {
	s := validSummary()
	rows := make([]ReviewFinding, maxReviewFindings+3)
	for i := range rows {
		rows[i] = ReviewFinding{Finding: "a finding", Resolution: "still open"}
	}
	s.setReviewFindings(rows)
	raw, err := s.Encode()
	if err != nil {
		t.Fatal(err)
	}
	got, err := ParseSummary(raw, "1-1", testTicket, finalizeNow)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.ReviewFindings) != maxReviewFindings || got.ReviewFindingsOmitted != 3 {
		t.Fatalf("findings = %d, omitted = %d, want %d and 3", len(got.ReviewFindings), got.ReviewFindingsOmitted, maxReviewFindings)
	}
}

// TestSetReviewFindingsCountsTheOpenFindingsBeforeTheCapAndEncodeKeepsThem
// covers the count the PR's Verification row reads: it counts every row the
// run left unfixed, including the ones the cap and Encode's halving drop from
// the list.
func TestSetReviewFindingsCountsTheOpenFindingsBeforeTheCapAndEncodeKeepsThem(t *testing.T) {
	s := validSummary()
	rows := make([]ReviewFinding, maxReviewFindings+3)
	for i := range rows {
		rows[i] = ReviewFinding{Finding: strings.Repeat("<", maxFindingBytes), Resolution: "fixed in round 2"}
	}
	rows[0].Resolution = "still open"
	rows[1].Resolution = "addressed in round 2, not re-checked"
	rows[len(rows)-1].Resolution = stillOpenAfter(2)
	s.setReviewFindings(rows)
	if s.ReviewFindingsOpen != 3 {
		t.Fatalf("open = %d, want the 3 unfixed rows, the one past the cap included", s.ReviewFindingsOpen)
	}
	raw, err := s.Encode()
	if err != nil {
		t.Fatal(err)
	}
	var got Summary
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.ReviewFindings) >= maxReviewFindings {
		t.Fatalf("Encode kept %d findings, want it to have halved them to fit", len(got.ReviewFindings))
	}
	if got.ReviewFindingsOpen != 3 || len(got.ReviewFindings)+got.ReviewFindingsOmitted != len(rows) {
		t.Fatalf("open = %d, listed %d, omitted %d, want 3 open of %d rows however many Encode dropped",
			got.ReviewFindingsOpen, len(got.ReviewFindings), got.ReviewFindingsOmitted, len(rows))
	}
}

// TestEncodeCountsTheFindingsItDropsToFit covers the last thing Encode trims:
// findings it halves to fit the limit are counted, not lost.
func TestEncodeCountsTheFindingsItDropsToFit(t *testing.T) {
	s := validSummary()
	// JSON escapes each "<" to six bytes, so the full set cannot fit.
	s.ReviewFindings = make([]ReviewFinding, maxReviewFindings)
	for i := range s.ReviewFindings {
		s.ReviewFindings[i] = ReviewFinding{Finding: strings.Repeat("<", maxFindingBytes), Resolution: "still open"}
	}
	raw, err := s.Encode()
	if err != nil {
		t.Fatal(err)
	}
	var got Summary
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatal(err)
	}
	if kept := len(got.ReviewFindings); kept == maxReviewFindings || kept+got.ReviewFindingsOmitted != maxReviewFindings {
		t.Fatalf("kept %d, omitted %d, want some dropped and all %d accounted for", kept, got.ReviewFindingsOmitted, maxReviewFindings)
	}
}

// TestParseSummaryKeepsTheFindingsOnlyVerdict holds the flag a PR opens ready
// from: a run whose open findings alone hold it records the flag, and the parse
// hands it back beside the findings, never as ready.
func TestParseSummaryKeepsTheFindingsOnlyVerdict(t *testing.T) {
	s := validSummary()
	s.FindingsOnly = true
	s.ReviewFindings = []ReviewFinding{{Finding: "the retry never bounds its attempts", Resolution: "still open"}}
	s.ReviewFindingsOpen = 1
	raw, err := s.Encode()
	if err != nil {
		t.Fatal(err)
	}
	got, err := ParseSummary(raw, "1-1", testTicket, finalizeNow)
	if err != nil {
		t.Fatalf("a run held by its findings alone was refused: %v", err)
	}
	if !got.FindingsOnly || got.Ready {
		t.Fatalf("findings only = %v, ready = %v, want the flag kept beside a run that is not ready",
			got.FindingsOnly, got.Ready)
	}
}

// TestParseSummaryKeepsTheNeedsOwnerVerdict holds the flag a red pre-open loop
// opens its PR ready from: the parse hands it back with no finding open, never
// as ready.
func TestParseSummaryKeepsTheNeedsOwnerVerdict(t *testing.T) {
	s := validSummary()
	s.NeedsOwner = true
	s.LoopDetail = "checks: test failing after 2 fix rounds (round limit reached)"
	raw, err := s.Encode()
	if err != nil {
		t.Fatal(err)
	}
	got, err := ParseSummary(raw, "1-1", testTicket, finalizeNow)
	if err != nil {
		t.Fatalf("a run marked for the owner was refused: %v", err)
	}
	if !got.NeedsOwner || got.Ready || got.FindingsOnly {
		t.Fatalf("needs owner = %v, ready = %v, findings only = %v, want the flag alone kept",
			got.NeedsOwner, got.Ready, got.FindingsOnly)
	}
}

// TestParseSummaryTakesChecksFailedOnItsOwn: no review ran on such a build, so a
// summary that also claims a verdict or a stop is refused.
func TestParseSummaryTakesChecksFailedOnItsOwn(t *testing.T) {
	for name, tt := range map[string]struct {
		edit func(*Summary)
		ok   bool
	}{
		"alone":              {func(*Summary) {}, true},
		"with ready":         {func(s *Summary) { s.Ready = true }, false},
		"with needs owner":   {func(s *Summary) { s.NeedsOwner = true }, false},
		"with a stop reason": {func(s *Summary) { s.Outcome, s.StopReason = OutcomeStopped, StopSecretInBranch }, false},
		"with findings only": {func(s *Summary) {
			s.FindingsOnly, s.ReviewFindingsOpen = true, 1
			s.ReviewFindings = []ReviewFinding{{Finding: "a finding", Resolution: "still open"}}
		}, false},
	} {
		s := validSummary()
		s.ChecksFailed = true
		tt.edit(&s)
		raw, err := s.Encode()
		if err != nil {
			t.Fatal(err)
		}
		if got, err := ParseSummary(raw, "1-1", testTicket, finalizeNow); (err == nil) != tt.ok || got.ChecksFailed != tt.ok {
			t.Errorf("%s: checks failed = %v, err = %v, want accepted %v", name, got.ChecksFailed, err, tt.ok)
		}
	}
}

// TestParseSummaryRejectsTooManyReviewFindings is the same boundary for the
// pre-open review's findings: a run reports what a review found, never an
// unbounded pile of findings.
func TestParseSummaryRejectsTooManyReviewFindings(t *testing.T) {
	s := validSummary()
	s.ReviewFindings = make([]ReviewFinding, maxReviewFindings+1)
	for i := range s.ReviewFindings {
		s.ReviewFindings[i] = ReviewFinding{Finding: "a finding", Resolution: "still open"}
	}
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParseSummary(string(raw), "1-1", testTicket, finalizeNow); err == nil {
		t.Fatal("a summary carrying more review findings than a run can make was accepted")
	}
}

// TestEncodeTrimsFilesReadBeforeSteps keeps the run's own steps, which say what
// the agent did, over a list of read files too large to carry whole.
func TestEncodeTrimsFilesReadBeforeSteps(t *testing.T) {
	s := validSummary()
	s.EditedFiles = nil
	s.ReadFiles = make([]string, maxEditedFiles)
	for i := range s.ReadFiles {
		s.ReadFiles[i] = strings.Repeat("a", maxPathBytes)
	}
	raw, err := s.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) > maxSummaryBytes {
		t.Fatalf("summary is %d bytes, over %d", len(raw), maxSummaryBytes)
	}
	var got Summary
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Steps) != len(s.Steps) {
		t.Fatalf("kept %d of %d steps, want every step kept", len(got.Steps), len(s.Steps))
	}
	if len(got.ReadFiles) == 0 || len(got.ReadFiles) >= maxEditedFiles {
		t.Fatalf("kept %d read files, want some trimmed", len(got.ReadFiles))
	}
}

// TestEncodeKeepsEditedFilesOverOtherLists asserts a summary over the size limit
// sheds its read and plan lists before the run's edited files.
func TestEncodeKeepsEditedFilesOverOtherLists(t *testing.T) {
	s := validSummary()
	long := strings.Repeat("d/", 200)
	for i := range maxEditedFiles {
		s.ReadFiles = append(s.ReadFiles, fmt.Sprintf("%sr%03d.go", long, i))
		s.PlanFiles = append(s.PlanFiles, fmt.Sprintf("%sp%03d.go", long, i))
	}
	for i := range 40 {
		s.EditedFiles = append(s.EditedFiles, fmt.Sprintf("%se%03d.go", long, i))
	}
	s.EditedFiles = append(s.EditedFiles, "version.go")
	edited := len(s.EditedFiles)
	raw, err := s.Encode()
	if err != nil {
		t.Fatal(err)
	}
	var got Summary
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.EditedFiles) != edited {
		t.Fatalf("edited files = %d, want all %d kept while read and plan files could go", len(got.EditedFiles), edited)
	}
}

// TestEncodeDropsReadFilesBeforeEditedFiles asserts an oversize summary gives up the read list first.
func TestEncodeDropsReadFilesBeforeEditedFiles(t *testing.T) {
	s := validSummary()
	long := strings.Repeat("d/", 200)
	for i := range maxEditedFiles {
		s.ReadFiles = append(s.ReadFiles, fmt.Sprintf("%sr%03d.go", long, i))
	}
	for i := range 40 {
		s.EditedFiles = append(s.EditedFiles, fmt.Sprintf("%se%03d.go", long, i))
	}
	s.EditedFiles = append(s.EditedFiles, "version.go")
	edited := len(s.EditedFiles)
	raw, err := s.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) > maxSummaryBytes {
		t.Fatalf("encoded %d bytes, over %d", len(raw), maxSummaryBytes)
	}
	var got Summary
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.ReadFiles) >= maxEditedFiles {
		t.Fatalf("read files = %d, want some dropped", len(got.ReadFiles))
	}
	if len(got.EditedFiles) != edited {
		t.Fatalf("edited files = %d, want all %d kept while read files could still go", len(got.EditedFiles), edited)
	}
}

// TestMergePathsDropsPathsOutsideTheRepository asserts absolute and escaping paths are left out.
func TestMergePathsDropsPathsOutsideTheRepository(t *testing.T) {
	got := mergePaths([]string{"a.go"}, []string{"/etc/passwd", "../x.go", "", "b.go", "a.go"})
	if want := []string{"a.go", "b.go"}; !slices.Equal(got, want) {
		t.Fatalf("paths = %q, want %q", got, want)
	}
}

func TestParseSummaryAcceptsAStoredWorkflowChangeStop(t *testing.T) {
	for _, phase := range []Phase{PhasePlan, PhaseCommit} {
		raw := encoded(t, Summary{Outcome: OutcomeStopped, StopReason: StopWorkflowChange, Phase: phase,
			Branch: BranchName(testTicket.BranchSegment(), "1-1"),
			Steps: []Step{{Phase: PhaseBuild, Round: 1, Model: "opencode-go/x",
				CompletionsObject: completionsObject("1-1", PhaseBuild, 1), At: finalizeNow.Add(-30 * time.Minute)}}})
		if _, err := ParseSummary(raw, "1-1", testTicket, finalizeNow); err != nil {
			t.Fatalf("%s: %v", phase, err)
		}
	}
}

// TestSummaryRoundTripsTheOpenFindingsByGrade: what setReviewFindings and
// Encode write, ParseSummary reads back, with every grade's count summing to the
// open count and at least its listed open rows, the rows the cap left out
// included.
func TestSummaryRoundTripsTheOpenFindingsByGrade(t *testing.T) {
	overCap := make([]ReviewFinding, maxReviewFindings+5)
	for i := range overCap {
		overCap[i] = ReviewFinding{Finding: fmt.Sprintf("finding %d", i), Resolution: "still open", Grade: grades[i%len(grades)]}
	}
	overCap[0].Resolution = "fixed in round 2"
	tests := []struct {
		name string
		rows []ReviewFinding
		want GradeCounts
	}{
		{"zero findings", nil, GradeCounts{}},
		{"only low findings", []ReviewFinding{
			{Finding: "the name misleads", Resolution: "still open", Grade: GradeLow},
			{Finding: "the comment is stale", Resolution: "fixed in round 2", Grade: GradeLow},
		}, GradeCounts{Low: 1}},
		{"more findings than the row cap", overCap, GradeCounts{High: 9, Med: 10, Low: 9}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := validSummary()
			s.setReviewFindings(tt.rows)
			raw, err := s.Encode()
			if err != nil {
				t.Fatal(err)
			}
			got, err := ParseSummary(raw, "1-1", testTicket, finalizeNow)
			if err != nil {
				t.Fatal(err)
			}
			if got.ReviewFindingsOpenByGrade != tt.want || got.ReviewFindingsOpen != tt.want.High+tt.want.Med+tt.want.Low {
				t.Fatalf("open = %d, by grade %+v, want %+v", got.ReviewFindingsOpen, got.ReviewFindingsOpenByGrade, tt.want)
			}
			if !slices.Equal(got.ReviewFindings, capFindings(tt.rows)) {
				t.Fatalf("rows = %+v, want each kept with its grade", got.ReviewFindings)
			}
		})
	}
}

// TestParseSummaryReadsAnUngradedSummaryAsHigh: a summary written before
// grades, its rows and its counts carrying none, still parses, every open
// finding high.
func TestParseSummaryReadsAnUngradedSummaryAsHigh(t *testing.T) {
	s := validSummary()
	s.setReviewFindings([]ReviewFinding{
		{Finding: "the retry never bounds its attempts", Resolution: "still open", Grade: GradeLow},
		{Finding: "the timeout is hard-coded", Resolution: "fixed in round 2", Grade: GradeLow},
	})
	s.ReviewFindingsOmitted = 2
	s.ReviewFindingsOpen = 3
	s.ReviewFindingsOpenByGrade = GradeCounts{}
	raw, err := s.Encode()
	if err != nil {
		t.Fatal(err)
	}
	raw = strings.ReplaceAll(raw, `,"grade":"low"`, "")
	if strings.Contains(raw, "grade") {
		t.Fatalf("raw = %s, want no grade anywhere", raw)
	}
	got, err := ParseSummary(raw, "1-1", testTicket, finalizeNow)
	if err != nil {
		t.Fatal(err)
	}
	if got.ReviewFindings[0].Grade != GradeHigh || got.ReviewFindingsOpenByGrade != (GradeCounts{High: 3}) {
		t.Fatalf("rows = %+v, by grade %+v, want every open finding high", got.ReviewFindings, got.ReviewFindingsOpenByGrade)
	}
}

func TestParseSummaryRejectsOpenCountsByGradeTheRowsCannotHave(t *testing.T) {
	open := []ReviewFinding{
		{Finding: "the name misleads", Resolution: "still open", Grade: GradeLow},
		{Finding: "the retry is unbounded", Resolution: "still open", Grade: GradeHigh},
	}
	tests := []struct {
		name    string
		mutate  func(*Summary)
		replace [2]string
	}{
		{name: "a sum over the open count", mutate: func(s *Summary) { s.ReviewFindingsOpenByGrade.Med = 1 }},
		{name: "a grade counting fewer than its listed rows", mutate: func(s *Summary) {
			s.ReviewFindingsOpenByGrade = GradeCounts{High: 2}
		}},
		{name: "counts whose sum wraps to the open count", mutate: func(s *Summary) {
			s.ReviewFindingsOpenByGrade = GradeCounts{High: math.MaxInt, Med: math.MaxInt, Low: 4}
		}},
		{name: "a grade outside the three", replace: [2]string{`"grade":"low"`, `"grade":"urgent"`}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := validSummary()
			s.setReviewFindings(open)
			if tt.mutate != nil {
				tt.mutate(&s)
			}
			raw, err := json.Marshal(s)
			if err != nil {
				t.Fatal(err)
			}
			if tt.replace[0] != "" {
				raw = []byte(strings.Replace(string(raw), tt.replace[0], tt.replace[1], 1))
			}
			if _, err := ParseSummary(string(raw), "1-1", testTicket, finalizeNow); err == nil {
				t.Fatalf("a summary with %s was accepted", tt.name)
			}
		})
	}
}
