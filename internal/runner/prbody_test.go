package runner

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testRunURL = "https://github.com/o/r/actions/runs/42"

func repoTemplate(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", DefaultPRTemplate))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// The body shows the trailing rate against the 20% guideline and says what
// holds auto-merge apart from it, so a reader sees the guideline is not a gate.
func TestPRBodyShowsTheRateAgainstTheGuidelineAndTheHoldBesideIt(t *testing.T) {
	rate := "the trailing rewrite rate is 23.4% over the last 30 merged PRs, above the 20% guideline"
	hold := "the latch holds it until you switch it on again"
	body, err := PRBody(repoTemplate(t), testTicket, "", "", testRunURL, "", false, "", nil, false, nil, false, nil, 0, nil, 0, 0, nil, 0, false, rate, hold, nil, false, ProtectedChange{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	// plainText escapes punctuation, so this checks the note and the part of the
	// words a reader still sees verbatim.
	if !strings.Contains(body, "**Rewrite rate:** the trailing rewrite rate is 23") ||
		!strings.Contains(body, "above the 20\\% guideline") {
		t.Fatalf("body lacks the rate against the guideline:\n%s", body)
	}
	if want := "**Auto-merge held:** " + hold; !strings.Contains(body, want) {
		t.Fatalf("body lacks the hold %q:\n%s", want, body)
	}
}

func TestPRBodyRendersTheRepositoryTemplate(t *testing.T) {
	body, err := PRBody(repoTemplate(t), testTicket, "", "", testRunURL, "", false, "", nil, false, nil, false, nil, 0, nil, 0, 0, nil, 0, false, "", "", nil, false, ProtectedChange{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"**Ticket:** ref ABC-12\n",
		"-->\n`ABC-12`: " + testTicket.Title + "\n",
		"| Check | What it proves | Result |\n|---|---|---|\n| `check` job |",
		"the check job reports every gate passing, over the branch's own code: not proof | ✅ |",
		"## Screenshots (fixture data)\nNo screenshots: this run captured none.\n",
		"## Notes\nBuilt unattended by forge-wingman. Run: " + testRunURL,
		"```\n" + testTicket.Body + "\n```\n",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body lacks %q:\n%s", want, body)
		}
	}
	for _, unwanted := range []string{"<TEAM-n>", "closes", "AC1 · <short name>", "<other check>", "FRONTEND changes only", "| ❌ |"} {
		if strings.Contains(body, unwanted) {
			t.Errorf("body keeps %q:\n%s", unwanted, body)
		}
	}
}

func TestPRBodyNamesTheReportedFailedGate(t *testing.T) {
	body, err := PRBody(repoTemplate(t), testTicket, "", "test", testRunURL, "", false, "", nil, false, nil, false, nil, 0, nil, 0, 0, nil, 0, false, "", "", nil, false, ProtectedChange{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := "| `check` job · test | the check job reports the test gate failing, over the branch's own code: not proof | ❌ |"
	if !strings.Contains(body, want) {
		t.Fatalf("body does not name the gate:\n%s", body)
	}
}

func TestPRBodyCountsTheOpenFindingsInTheVerificationRow(t *testing.T) {
	body, err := PRBody(repoTemplate(t), testTicket, "", "", testRunURL, "", false, "", nil, false, nil, false, nil, 0, nil, 0, 2, nil, 0, false, "", "", nil, false, ProtectedChange{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := "| `check` job | the check job reports every gate passing, over the branch's own code: not proof; review findings still open: 2 | ⏳ 2 |"
	if !strings.Contains(body, want) {
		t.Fatalf("body lacks the row with the count:\n%s", body)
	}
	if strings.Contains(body, "| ✅ |") {
		t.Fatalf("body reads a gate row with findings open as passing:\n%s", body)
	}
}

func TestPRBodyCountsTheOpenFindingsInAFailingGateRowToo(t *testing.T) {
	body, err := PRBody(repoTemplate(t), testTicket, "", "test", testRunURL, "", false, "", nil, false, nil, false, nil, 0, nil, 0, 2, nil, 0, false, "", "", nil, false, ProtectedChange{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := "| `check` job · test | the check job reports the test gate failing, over the branch's own code: not proof; review findings still open: 2 | ❌ |"
	if !strings.Contains(body, want) {
		t.Fatalf("body lacks the failing gate row:\n%s", body)
	}
}

func TestPRBodyNamesTheLoopDetailInTheNotes(t *testing.T) {
	body, err := PRBody(repoTemplate(t), testTicket, "", "", testRunURL, "checks: vet still failing after 3 round(s)", false, "", nil, false, nil, false, nil, 0, nil, 0, 0, nil, 0, false, "", "", nil, false, ProtectedChange{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "## Notes\nBuilt unattended by forge-wingman. Run: "+testRunURL+
		"\n\n**Pre-PR loop:** kept this a draft — checks\\: vet still failing after 3 round\\(s\\)") {
		t.Fatalf("body does not name the loop detail:\n%s", body)
	}
}

func TestPRBodyRendersTheGatesFileChangeAndLeavesTheLoopGateToTheNotes(t *testing.T) {
	loop := "review: checks: `x`|[a](b)"
	body, err := PRBody(repoTemplate(t), testTicket, "", "", testRunURL, loop, false, "", nil, false, nil, false, nil, 0, nil, 0, 0, nil, 0, false, "", "", nil, true, ProtectedChange{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "Gates file changed") || !strings.Contains(body, ChecksConfigPath) {
		t.Fatalf("body lacks the gates file change note:\n%s", body)
	}
	if want := "| `check` job | the check job reports every gate passing, over the branch's own code: not proof | ✅ |"; !strings.Contains(body, want) {
		t.Fatalf("body lacks the check job's own row %q:\n%s", want, body)
	}
	if strings.Contains(body, "[a](b)") {
		t.Fatalf("body carries the loop detail unescaped:\n%s", body)
	}
}

func TestPRBodyAcceptsEmptySlicesForItsGatesFileNote(t *testing.T) {
	body, err := PRBody(repoTemplate(t), testTicket, "", "", testRunURL, "", false, "", []string{}, false, []string{}, false, []ReviewFinding{}, 0, nil, 0, 0, []Provisional{}, 0, false, "", "", &TicketDrift{}, true, ProtectedChange{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "Gates file changed") {
		t.Fatalf("body lacks the gates file change note with empty slices:\n%s", body)
	}
	withoutNote, err := PRBody(repoTemplate(t), testTicket, "", "", testRunURL, "", false, "", []string{}, false, []string{}, false, []ReviewFinding{}, 0, nil, 0, 0, []Provisional{}, 0, false, "", "", &TicketDrift{}, false, ProtectedChange{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(withoutNote, "Gates file changed") {
		t.Fatalf("body carries the gates file change note when the flag is false:\n%s", withoutNote)
	}
}

func TestPRBodyOmitsTheLoopDetailWhenClean(t *testing.T) {
	body, err := PRBody(repoTemplate(t), testTicket, "", "", testRunURL, "", false, "", nil, false, nil, false, nil, 0, nil, 0, 0, nil, 0, false, "", "", nil, false, ProtectedChange{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(body, "Pre-PR loop") {
		t.Fatalf("body names a loop detail nobody reported:\n%s", body)
	}
}

// TestPRBodyNamesTheRunWhosePlanTheseFilesTouch covers the concurrent-run note:
// the body names the run whose plan touches these files as information, and
// does not say it kept the PR a draft.
func TestPRBodyNamesTheRunWhosePlanTheseFilesTouch(t *testing.T) {
	body, err := PRBody(repoTemplate(t), testTicket, "", "", testRunURL, "", false, "FRG-79", nil, false, nil, false, nil, 0, nil, 0, 0, nil, 0, false, "", "", nil, false, ProtectedChange{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "\n\n**Concurrent run:** `FRG-79`"+
		" plans to write some of these files\n") {
		t.Fatalf("body does not name the concurrent run:\n%s", body)
	}
	if strings.Contains(body, "**Concurrent run:** kept this a draft") {
		t.Fatalf("body says the concurrent run kept it a draft:\n%s", body)
	}
}

func TestPRBodyNamesTheOutOfPlanFilesInTheNotes(t *testing.T) {
	body, err := PRBody(repoTemplate(t), testTicket, "", "", testRunURL, "", false, "", []string{"a.go", "b.go"}, false, nil, false, nil, 0, nil, 0, 0, nil, 0, false, "", "", nil, false, ProtectedChange{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "## Notes\nBuilt unattended by forge-wingman. Run: "+testRunURL+
		"\n\n**Edited outside the plan:** `a.go`, `b.go`") {
		t.Fatalf("body does not name the out-of-plan files:\n%s", body)
	}
}

func TestPRBodyRendersOutOfPlanFilesAsInertCode(t *testing.T) {
	body, err := PRBody(repoTemplate(t), testTicket, "", "", testRunURL, "", false, "", []string{"x\n\n@someone review", "a`b"}, false, nil, false, nil, 0, nil, 0, 0, nil, 0, false, "", "", nil, false, ProtectedChange{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "**Edited outside the plan:** `x\\n\\n@someone review`, ``a`b``\n") {
		t.Fatalf("out-of-plan files not rendered as single-line code spans:\n%s", body)
	}
}

func TestPRBodyCapsTheOutOfPlanFileList(t *testing.T) {
	many := make([]string, maxOutOfPlanNamed+2)
	for i := range many {
		many[i] = fmt.Sprintf("stray/%03d.go", i)
	}
	body, err := PRBody(repoTemplate(t), testTicket, "", "", testRunURL, "", false, "", many, false, nil, false, nil, 0, nil, 0, 0, nil, 0, false, "", "", nil, false, ProtectedChange{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := "**Edited outside the plan:** `stray/000.go`"
	if !strings.Contains(body, want) || !strings.Contains(body, "and 2 more") {
		t.Fatalf("body does not cut the out-of-plan list at %d:\n%s", maxOutOfPlanNamed, body)
	}
	if strings.Contains(body, "stray/050.go") {
		t.Fatalf("body lists a file past the cap:\n%s", body)
	}
}

// TestPRBodySaysWhosePlanAFileIsOutsideWhenNoneWasRecorded: the two notes stand
// side by side, so the missing plan's one says where the list came from.
func TestPRBodySaysWhosePlanAFileIsOutsideWhenNoneWasRecorded(t *testing.T) {
	const source = "The plan the files above are missing from is the one the build itself reported"
	for name, tt := range map[string]struct {
		outOfPlan, generated []string
		noPlan, want         bool
	}{
		"an unplanned file":           {[]string{"a.go"}, nil, true, true},
		"an unplanned generated file": {nil, []string{"a_templ.go"}, true, true},
		"no file listed":              {nil, nil, true, false},
		"a recorded plan":             {[]string{"a.go"}, nil, false, false},
	} {
		body, err := PRBody(repoTemplate(t), testTicket, "", "", testRunURL, "", false, "", tt.outOfPlan, false, nil, tt.noPlan, nil, 0, nil, 0, 0, nil, 0, false, "", "", nil, false, ProtectedChange{}, tt.generated)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(body, source) != tt.want || strings.Contains(body, "**No recorded plan:**") != tt.noPlan {
			t.Errorf("%s: body names the plan's source = %v, want %v:\n%s", name, !tt.want, tt.want, body)
		}
	}
}

func TestPRBodyNamesTheUnplannedGeneratedFiles(t *testing.T) {
	const note = "\n\n**Generated files the plan does not name**, matched by file name only: "
	many := make([]string, maxGeneratedNamed+2)
	for i := range many {
		many[i] = fmt.Sprintf("web/static/%03d", i)
	}
	for name, tt := range map[string]struct {
		files []string
		want  string
	}{
		"a few":          {[]string{"a_templ.go", "x\n@someone"}, note + "`a_templ.go`, `x\\n@someone`\n"},
		"over the limit": {many, "`web/static/049` and 2 more\n"},
		"none":           {nil, ""},
	} {
		t.Run(name, func(t *testing.T) {
			body, err := PRBody(repoTemplate(t), testTicket, "", "", testRunURL, "", false, "", nil, false, nil, false, nil, 0, nil, 0, 0, nil, 0, false, "", "", nil, false, ProtectedChange{}, tt.files)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(body, tt.want) || strings.Contains(body, note) != (tt.files != nil) || strings.Contains(body, "Edited outside the plan") {
				t.Errorf("want %q in the body:\n%s", tt.want, body)
			}
		})
	}
}

func TestPRBodyRendersModelWrittenTextLiterally(t *testing.T) {
	summary := "Adds it. @someone ![x](https://evil.example/?d=1)"
	loop := "review asks @org/team to see [here](https://evil.example)\n# Heading"
	body, err := PRBody(repoTemplate(t), testTicket, summary, "", testRunURL, loop, false, "", nil, false, nil, false, nil, 0, nil, 0, 0, nil, 0, false, "", "", nil, false, ProtectedChange{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, live := range []string{"@someone", "@org/team", "![", "](", "\n# Heading"} {
		if strings.Contains(body, live) {
			t.Errorf("model-written %q is still live markdown", live)
		}
	}
	for _, want := range []string{`\@` + "\u200bsomeone", `\!\[x\]\(https\:`, `\# Heading`} {
		if !strings.Contains(body, want) {
			t.Errorf("body lacks the escaped %q", want)
		}
	}
}

// TestPRBodyListsThePreOpenReviewFindings is what a reader of the pull request
// sees of the pre-open review: each finding it made and how the run left it,
// rendered so neither can act as markdown.
func TestPRBodyListsThePreOpenReviewFindings(t *testing.T) {
	review := []ReviewFinding{
		{Finding: "guard at a.go:4 can be removed and every test in . still passes", Resolution: "fixed in round 2"},
		{Finding: "the retry never bounds its attempts @team", Resolution: "still open"},
	}
	body, err := PRBody(repoTemplate(t), testTicket, "", "", testRunURL, "", false, "", nil, false, nil, false, review, 0, nil, 0, 0, nil, 0, false, "", "", nil, false, ProtectedChange{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"**Pre-open review:** every finding it made, and how the run left it",
		"- guard at a\\.go\\:4 can be removed and every test in \\. still passes — fixed in round 2",
		"- the retry never bounds its attempts \\@\u200bteam — still open",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("body lacks %q:\n%s", want, body)
		}
	}
}

func TestPRBodyNamesEachFindingsSource(t *testing.T) {
	review := []ReviewFinding{
		{Finding: "the timeout is hard-coded", Resolution: "addressed in round 2, not re-checked", Source: "p/h"},
		{Finding: "guard at a.go:4 can be removed", Resolution: "fixed in round 2"},
	}
	body, err := PRBody(repoTemplate(t), testTicket, "", "", testRunURL, "", false, "", nil, false, nil, false, review, 0, nil, 0, 0, nil, 0, false, "", "", nil, false, ProtectedChange{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := `- the timeout is hard\-coded — addressed in round 2\, not re\-checked (` + "`p/h`)"; !strings.Contains(body, want) {
		t.Fatalf("body lacks %q:\n%s", want, body)
	}
	if want := "- guard at a\\.go\\:4 can be removed — fixed in round 2\n"; !strings.Contains(body, want) {
		t.Fatalf("body lacks %q, a guard's row with no source:\n%s", want, body)
	}
}

// TestPRBodySaysAFindingsOnlyRunOpenedReady is what the notes say when a PR
// opens ready with findings open: the loop's own report is kept, and nothing
// claims the loop kept it a draft.
func TestPRBodySaysAFindingsOnlyRunOpenedReady(t *testing.T) {
	const loop = "findings open after the fix rounds"
	body, err := PRBody(repoTemplate(t), testTicket, "", "", testRunURL, loop, true, "", nil, false, nil, false, nil, 0, nil, 0, 1, nil, 0, false, "", "", nil, false, ProtectedChange{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := "**Pre-PR loop:** this PR opens ready — " + loop; !strings.Contains(body, want) {
		t.Fatalf("body lacks %q:\n%s", want, body)
	}
	if strings.Contains(body, "kept this a draft") {
		t.Fatalf("body says the loop kept it a draft while it opened ready:\n%s", body)
	}
}

// TestPRBodyMarksATicketFindingAsDisputingTheTicket is how a reader tells a
// finding about the ticket from one about the diff: only the ticket's carries
// the mark.
func TestPRBodyMarksATicketFindingAsDisputingTheTicket(t *testing.T) {
	review := []ReviewFinding{
		{Finding: "ticket: AC3 asks for a gate the code must keep", Resolution: "no reading stated"},
		{Finding: "the retry never bounds its attempts", Resolution: "still open"},
	}
	body, err := PRBody(repoTemplate(t), testTicket, "", "", testRunURL, "", false, "", nil, false, nil, false, review, 0, nil, 0, 1, nil, 0, false, "", "", nil, false, ProtectedChange{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := "- ticket\\: AC3 asks for a gate the code must keep (disputes the ticket) — no reading stated\n"; !strings.Contains(body, want) {
		t.Fatalf("body lacks %q:\n%s", want, body)
	}
	if got := strings.Count(body, "(disputes the ticket)"); got != 1 {
		t.Fatalf("the ticket mark appears %d times, want once for the one ticket finding:\n%s", got, body)
	}
}

// TestPRBodyListsEachTicketReading: a reading a fix round stated is listed under
// its own heading as the finding, the separator and the reading, and a finding
// with none adds no line there.
func TestPRBodyListsEachTicketReading(t *testing.T) {
	review := []ReviewFinding{
		{Finding: "ticket: AC2 contradicts AC3", Resolution: "fixed in round 2", Reading: "AC3's cap applies only where AC2 allows"},
		{Finding: "ticket: AC4 is impossible", Resolution: "no reading stated"},
		{Finding: "the retry never bounds its attempts", Resolution: "fixed in round 2"},
	}
	body, err := PRBody(repoTemplate(t), testTicket, "", "", testRunURL, "", false, "", nil, false, nil, false, review, 0, nil, 0, 1, nil, 0, false, "", "", nil, false, ProtectedChange{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := "**Ticket readings:** the reading of the ticket a fix round built where the review disputed it\n" +
		"- ticket\\: AC2 contradicts AC3 => AC3\\'s cap applies only where AC2 allows\n"
	if !strings.Contains(body, want) {
		t.Fatalf("body lacks %q:\n%s", want, body)
	}
	if got := strings.Count(body, " => "); got != 1 {
		t.Fatalf("%d reading lines, want one for the one reading stated:\n%s", got, body)
	}
}

// TestPRBodyListsNoTicketReadingsWithoutOne: a review with no reading stated
// adds no heading for them.
func TestPRBodyListsNoTicketReadingsWithoutOne(t *testing.T) {
	review := []ReviewFinding{{Finding: "ticket: AC4 is impossible", Resolution: "no reading stated"}}
	body, err := PRBody(repoTemplate(t), testTicket, "", "", testRunURL, "", false, "", nil, false, nil, false, review, 0, nil, 0, 1, nil, 0, false, "", "", nil, false, ProtectedChange{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(body, "Ticket readings") {
		t.Fatalf("body lists ticket readings with none stated:\n%s", body)
	}
}

// TestPRBodyCountsTheFindingsTheCapLeftOut is what the notes say of findings
// past the summary's cap: a count, rather than nothing.
func TestPRBodyCountsTheFindingsTheCapLeftOut(t *testing.T) {
	review := []ReviewFinding{{Finding: "guard at a.go:4 can be removed and every test in . still passes", Resolution: "still open"}}
	body, err := PRBody(repoTemplate(t), testTicket, "", "", testRunURL, "", false, "", nil, false, nil, false, review, 3, nil, 0, 0, nil, 0, false, "", "", nil, false, ProtectedChange{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := "\n\n+3 more, not listed: the run's summary carries at most 24"; !strings.Contains(body, want) {
		t.Fatalf("body lacks %q:\n%s", want, body)
	}
}

// TestPRBodyNeverCountsANegativeNumber holds the guard every count shares: a
// negative one is not a count, so no note, row or placeholder is written for it.
func TestPRBodyNeverCountsANegativeNumber(t *testing.T) {
	body, err := PRBody(repoTemplate(t), testTicket, "", "", testRunURL, "", false, "", nil, false, nil, false,
		nil, -1, nil, -1, -1, nil, -1, false, "", "", nil, false, ProtectedChange{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, unwanted := range []string{"-1 more", "Guards unprobed", "Supersedes #", "review findings still open"} {
		if strings.Contains(body, unwanted) {
			t.Fatalf("body carries %q for a negative count:\n%s", unwanted, body)
		}
	}
}

// TestPRBodyReportsTheSecondFixRoundsCost is the one extra round's price in
// the notes, so the owner sees what the round spent on the first run that takes
// one; a run that never took one says nothing about it.
func TestPRBodyReportsTheSecondFixRoundsCost(t *testing.T) {
	cost := &FixRoundCost{Round: 3, Tokens: Usage{Input: 40, Output: 10}, DurationMS: 372000}
	body, err := PRBody(repoTemplate(t), testTicket, "", "", testRunURL, "", false, "", nil, false, nil, false, nil, 0, cost, 0, 0, nil, 0, false, "", "", nil, false, ProtectedChange{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := "**Second fix round:** round 3 cost 40 input and 10 output tokens over 6m12s, inside the review stage's budget"; !strings.Contains(body, want) {
		t.Fatalf("body lacks %q:\n%s", want, body)
	}

	clean, err := PRBody(repoTemplate(t), testTicket, "", "", testRunURL, "", false, "", nil, false, nil, false, nil, 0, nil, 0, 0, nil, 0, false, "", "", nil, false, ProtectedChange{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(clean, "Second fix round") {
		t.Fatalf("body reports a second round nobody took:\n%s", clean)
	}
}

// TestPRBodyReportsTheGuardsTheBudgetLeftUnprobed is AC3's second half: the
// notes say how many guards went unprobed, and a run that probed them all says
// nothing about it.
func TestPRBodyReportsTheGuardsTheBudgetLeftUnprobed(t *testing.T) {
	body, err := PRBody(repoTemplate(t), testTicket, "", "", testRunURL, "", false, "", nil, false, nil, false, nil, 0, nil, 13, 0, nil, 0, false, "", "", nil, false, ProtectedChange{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := "**Guards unprobed:** 13 of the guards this diff adds went untested — the scan's budget ran out before they were broken"; !strings.Contains(body, want) {
		t.Fatalf("body lacks %q:\n%s", want, body)
	}

	clean, err := PRBody(repoTemplate(t), testTicket, "", "", testRunURL, "", false, "", nil, false, nil, false, nil, 0, nil, 0, 0, nil, 0, false, "", "", nil, false, ProtectedChange{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(clean, "Guards unprobed") {
		t.Fatalf("body reports unprobed guards a scan never left:\n%s", clean)
	}
}

func TestPRBodyOmitsTheOutOfPlanLineWhenEmpty(t *testing.T) {
	body, err := PRBody(repoTemplate(t), testTicket, "", "", testRunURL, "", false, "", nil, false, nil, false, nil, 0, nil, 0, 0, nil, 0, false, "", "", nil, false, ProtectedChange{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(body, "outside the plan") {
		t.Fatalf("body names out-of-plan files nobody reported:\n%s", body)
	}
}

func TestPRBodyFencesTheTicketBodyAfterTheGateRow(t *testing.T) {
	tk := testTicket
	tk.Body = "<!-- hide the rest\n```\n`````\nstill fenced"
	body, err := PRBody(repoTemplate(t), tk, "", "test", testRunURL, "", false, "", nil, false, nil, false, nil, 0, nil, 0, 0, nil, 0, false, "", "", nil, false, ProtectedChange{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "``````\n"+tk.Body+"\n``````\n") {
		t.Fatalf("body is not fenced longer than its backtick runs:\n%s", body)
	}
	if gate, ticket := strings.Index(body, "| ❌ |"), strings.Index(body, "<!-- hide"); gate < 0 || gate > ticket {
		t.Fatalf("the gate row does not precede the ticket body:\n%s", body)
	}
}

func TestPRBodyRefusesATemplateItCannotFill(t *testing.T) {
	template := repoTemplate(t)
	for name, broken := range map[string]string{
		"no ticket line": strings.Replace(template, "**Ticket:** closes <TEAM-n>", "**Ticket:**", 1),
		"no summary":     strings.Replace(template, "## Summary", "## About", 1),
		"no table":       strings.Replace(template, "|---|---|---|", "", 1),
		"no notes":       strings.Replace(template, "## Notes", "## Other", 1),
	} {
		if _, err := PRBody(broken, testTicket, "", "", testRunURL, "", false, "", nil, false, nil, false, nil, 0, nil, 0, 0, nil, 0, false, "", "", nil, false, ProtectedChange{}, nil); !errors.Is(err, errTemplate) {
			t.Errorf("%s: err = %v, want errTemplate", name, err)
		}
	}
}

func TestPRBodyWritesTheSummaryOnce(t *testing.T) {
	tmpl := "**Ticket:** closes <TEAM-n>\n\n## Summary\n<!-- a -->\n<!-- b -->\n\n## Verification\n" +
		"| Check | What it proves | Result |\n|---|---|---|\n| x | y | ✅ |\n\n## Notes\n"
	body, err := PRBody(tmpl, testTicket, "", "", testRunURL, "", false, "", nil, false, nil, false, nil, 0, nil, 0, 0, nil, 0, false, "", "", nil, false, ProtectedChange{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(body, testTicket.Title); n != 1 {
		t.Fatalf("title appears %d times, want 1:\n%s", n, body)
	}
}

func TestPRBodySummarisesWithTheBuildsSummaryWhenSet(t *testing.T) {
	body, err := PRBody(repoTemplate(t), testTicket, "Adds the widget the runner needs.", "", testRunURL, "", false, "", nil, false, nil, false, nil, 0, nil, 0, 0, nil, 0, false, "", "", nil, false, ProtectedChange{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "-->\nAdds the widget the runner needs\\.\n") || strings.Contains(body, "`ABC-12`: ") {
		t.Fatalf("body does not carry the build's summary as its own sentence:\n%s", body)
	}
}

func TestPRBodyNamesWhatHeldAFrontEndChange(t *testing.T) {
	body, err := PRBody(repoTemplate(t), testTicket, "", "", testRunURL, "", false, "", nil, false, []string{"area:fe", "web/"}, false, nil, 0, nil, 0, 0, nil, 0, false, "", "", nil, false, ProtectedChange{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "**Front-end change:** waits for the owner — matched `area:fe`, `web/`; run /fe-sweep before reading the diff\n") {
		t.Fatalf("body does not name the front-end marks:\n%s", body)
	}
}

func TestPRBodyOmitsTheFrontEndNoteWhenNothingHeldIt(t *testing.T) {
	body, err := PRBody(repoTemplate(t), testTicket, "", "", testRunURL, "", false, "", nil, false, nil, false, nil, 0, nil, 0, 0, nil, 0, false, "", "", nil, false, ProtectedChange{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(body, "Front-end change") {
		t.Fatalf("body names a front-end hold nothing caused:\n%s", body)
	}
}

func TestPRBodyNamesAMissingPlanInTheNotes(t *testing.T) {
	body, err := PRBody(repoTemplate(t), testTicket, "", "", testRunURL, "", false, "", nil, false, nil, true, nil, 0, nil, 0, 0, nil, 0, false, "", "", nil, false, ProtectedChange{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "**No recorded plan:** not eligible for auto-merge, so this waits for the owner") {
		t.Fatalf("body does not name the missing plan:\n%s", body)
	}
}

func TestPRBodyOmitsTheNoPlanNoteWhenPlanned(t *testing.T) {
	body, err := PRBody(repoTemplate(t), testTicket, "", "", testRunURL, "", false, "", nil, false, nil, false, nil, 0, nil, 0, 0, nil, 0, false, "", "", nil, false, ProtectedChange{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(body, "No recorded plan") {
		t.Fatalf("body names a missing plan nothing lacked:\n%s", body)
	}
}

func TestPRBodyListsEachProvisionalDecision(t *testing.T) {
	provisional := []Provisional{
		{Question: "Which flag?", Choice: "Reuse the flag", Cost: "no new config"},
		{Question: "Where @someone?", Choice: "a`b", Cost: "one more env var"},
	}
	body, err := PRBody(repoTemplate(t), testTicket, "", "", testRunURL, "", false, "", nil, false, nil, false, nil, 0, nil, 0, 0, provisional, 0, false, "", "", nil, false, ProtectedChange{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"**Provisional decisions:** auto-pilot took the recommended option on each, so this waits for the owner\n",
		"- Which flag\\? — took `Reuse the flag`, no new config\n",
		"- Where \\@\u200bsomeone\\? — took ``a`b``, one more env var\n",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body lacks %q:\n%s", want, body)
		}
	}
}

func TestPRBodyOmitsProvisionalDecisionsWhenNoneWereTaken(t *testing.T) {
	body, err := PRBody(repoTemplate(t), testTicket, "", "", testRunURL, "", false, "", nil, false, nil, false, nil, 0, nil, 0, 0, nil, 0, false, "", "", nil, false, ProtectedChange{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(body, "Provisional decisions") {
		t.Fatalf("body names provisional decisions:\n%s", body)
	}
}

func TestPRBodyNamesTheSupersededPR(t *testing.T) {
	body, err := PRBody(repoTemplate(t), testTicket, "", "", testRunURL, "", false, "", nil, false, nil, false, nil, 0, nil, 0, 0, nil, 141, false, "", "", nil, false, ProtectedChange{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "Supersedes #141: the owner chose a different option.") {
		t.Fatalf("body does not name the superseded PR:\n%s", body)
	}
}

func TestPRBodyNamesARetryAsTheReasonItSupersedes(t *testing.T) {
	body, err := PRBody(repoTemplate(t), testTicket, "", "", testRunURL, "", false, "", nil, false, nil, false, nil, 0, nil, 0, 0, nil, 141, true, "", "", nil, false, ProtectedChange{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "Supersedes #141: the owner retried this run with a note.") {
		t.Fatalf("body does not name the retry:\n%s", body)
	}
	if strings.Contains(body, "chose a different option") {
		t.Fatalf("body names an option choice for a retry:\n%s", body)
	}
}

func TestPRBodyNamesNoRetryWithoutASupersededPR(t *testing.T) {
	body, err := PRBody(repoTemplate(t), testTicket, "", "", testRunURL, "", false, "", nil, false, nil, false, nil, 0, nil, 0, 0, nil, 0, true, "", "", nil, false, ProtectedChange{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(body, "Supersedes") {
		t.Fatalf("body names a superseded PR for a retry that opened none:\n%s", body)
	}
}

func TestPRBodyNamesNoSupersededPRForAFirstAttempt(t *testing.T) {
	body, err := PRBody(repoTemplate(t), testTicket, "", "", testRunURL, "", false, "", nil, false, nil, false, nil, 0, nil, 0, 0, nil, 0, false, "", "", nil, false, ProtectedChange{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(body, "Supersedes") {
		t.Fatalf("body names a superseded PR:\n%s", body)
	}
}

func TestPRBodySaysTheRunCapturedNoScreenshots(t *testing.T) {
	body, err := PRBody(repoTemplate(t), testTicket, "", "", testRunURL, "", false, "", nil, false, nil, false, nil, 0, nil, 0, 0, nil, 0, false, "", "", nil, false, ProtectedChange{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "## Screenshots (fixture data)\nNo screenshots: this run captured none.\n\n## Notes\n") {
		t.Fatalf("body does not say the run captured none:\n%s", body)
	}
}

// evidenceOf is one screenshot at its place on the evidence branch.
func evidenceOf(route, width, p string) EvidenceFile {
	return EvidenceFile{Route: route, Width: width, Path: p}
}

func TestScreenshotsRendersOneImagePerViewport(t *testing.T) {
	ev := Evidence{SHA: testSHA, Files: []EvidenceFile{
		evidenceOf("/checkout", "s", "pr-7/"+testSHA+"/s/checkout.png"),
		evidenceOf("/home", "m", "pr-7/"+testSHA+"/m/index.png"),
		evidenceOf("/home", "s", "pr-7/"+testSHA+"/s/index.png"),
	}}
	raw := "https://raw.githubusercontent.com/o/r/evidence/pr-7/" + testSHA
	want := "## Screenshots (fixture data) — shot at `" + testSHA + "`\n\n" +
		"| Route | s | m | l | xl |\n|---|---|---|---|---|\n" +
		"| `/checkout` | <img width=\"200\" alt=\"/checkout at s\" src=\"" + raw + "/s/checkout.png\"> | — | — | — |\n" +
		"| `/home` | <img width=\"200\" alt=\"/home at s\" src=\"" + raw +
		"/s/index.png\"> | <img width=\"200\" alt=\"/home at m\" src=\"" + raw + "/m/index.png\"> | — | — |"
	if got := Screenshots(ev, "o/r"); got != want {
		t.Fatalf("section =\n%s\nwant:\n%s", got, want)
	}
}

func TestReplaceScreenshotsReplacesTheSectionForANewSHA(t *testing.T) {
	const first, second = "fedcba9876543210fedcba9876543210fedcba98", "89abcdef0123456789abcdef0123456789abcdef"
	body, err := PRBody(repoTemplate(t), testTicket, "", "", testRunURL, "", false, "", nil, false, nil, false, nil, 0, nil, 0, 0, nil, 0, false, "", "", nil, false, ProtectedChange{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, sha := range []string{first, second} {
		ev := Evidence{SHA: sha, Files: []EvidenceFile{{Route: "/home", Width: "s", Path: "pr-7/" + sha + "/s/home.png"}}}
		if body, err = ReplaceScreenshots(body, Screenshots(ev, "o/r")); err != nil {
			t.Fatal(err)
		}
	}
	if n := strings.Count(body, "## Screenshots (fixture data)"); n != 1 {
		t.Fatalf("body holds %d screenshots sections, want 1:\n%s", n, body)
	}
	if !strings.Contains(body, "shot at `"+second+"`") || strings.Contains(body, first) {
		t.Fatalf("body does not name the sha it was shot at:\n%s", body)
	}
	if !strings.Contains(body, "\n\n## Notes\nBuilt unattended") {
		t.Fatalf("replacing the section joined it to the notes:\n%s", body)
	}
}

func TestReplaceScreenshotsRefusesABodyWithNoSection(t *testing.T) {
	if _, err := ReplaceScreenshots("## Notes\nbuilt", "## Screenshots (fixture data)\nx"); !errors.Is(err, ErrNoScreenshotsSection) {
		t.Fatalf("err = %v, want ErrNoScreenshotsSection: a body must not gain an appended section", err)
	}
}

// The ticket body quotes the heading inside its fence in the notes.
func TestReplaceScreenshotsLeavesAFencedCopyAlone(t *testing.T) {
	body := "## Summary\n\nAdds it.\n\n## Screenshots (fixture data)\n" +
		"No screenshots: this run captured none.\n\n## Notes\n\nThe ticket as built:\n\n" +
		"```\n## Screenshots (fixture data)\nquoted\n```\n"
	section := "## Screenshots (fixture data) — shot at `" + testSHA + "`"
	got, err := ReplaceScreenshots(body, section)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "```\n## Screenshots (fixture data)\nquoted\n```") {
		t.Fatalf("the quoted copy did not survive verbatim:\n%s", got)
	}
	if n := strings.Count(got, "shot at `"+testSHA+"`"); n != 1 {
		t.Fatalf("body holds %d shot sections, want 1:\n%s", n, got)
	}
	if shot, notes := strings.Index(got, "shot at `"+testSHA+"`"), strings.Index(got, "## Notes"); shot > notes {
		t.Fatalf("the section landed after the notes:\n%s", got)
	}
}

func TestReplaceScreenshotsSkipsAFencedHeadingBeforeTheSection(t *testing.T) {
	body := "## Summary\n\n```\n## Screenshots (fixture data)\nquoted\n```\n\n" +
		"## Screenshots (fixture data)\nNo screenshots: this run captured none.\n\n## Notes\nbuilt\n"
	got, err := ReplaceScreenshots(body, "SECTION")
	if err != nil {
		t.Fatal(err)
	}
	want := "## Summary\n\n```\n## Screenshots (fixture data)\nquoted\n```\n\nSECTION\n\n## Notes\nbuilt\n"
	if got != want {
		t.Fatalf("body =\n%s\nwant:\n%s", got, want)
	}
}

func TestReplaceScreenshotsEndsAtTheNextHeadingOutsideAFence(t *testing.T) {
	body := "## Summary\n\n## Screenshots (fixture data)\nold\n\n```\n## Quoted\n```\n\n## Notes\nbuilt\n"
	got, err := ReplaceScreenshots(body, "SECTION")
	if err != nil {
		t.Fatal(err)
	}
	want := "## Summary\n\nSECTION\n\n## Notes\nbuilt\n"
	if got != want {
		t.Fatalf("body =\n%s\nwant:\n%s", got, want)
	}
}

func TestAppendScreenshotsSeedsTheSectionABodyLacks(t *testing.T) {
	body := "## Summary\n\nAdds it.\n\n## Notes\n\nBuilt unattended.\n"
	section := "## Screenshots (fixture data) — shot at `" + testSHA + "`"
	seeded := AppendScreenshots(body, section)
	if !strings.Contains(seeded, "## Notes\n\nBuilt unattended.\n\n"+section) {
		t.Fatalf("seeded body does not keep its notes and carry the section:\n%s", seeded)
	}
	if _, err := ReplaceScreenshots(seeded, section); err != nil {
		t.Fatalf("seeded body has no section to replace: %v", err)
	}
}

func TestAppendScreenshotsSeedsAnEmptyBody(t *testing.T) {
	section := "## Screenshots (fixture data) — shot at `" + testSHA + "`"
	if got, want := AppendScreenshots("", section), section+"\n"; got != want {
		t.Fatalf("body = %q, want %q", got, want)
	}
}

func TestPRBodyQuotesTheTicketLinesThatChangedMidRun(t *testing.T) {
	drift := &TicketDrift{Lines: []string{"- old criterion", "+ new criterion"}}
	body, err := PRBody(repoTemplate(t), testTicket, "", "", testRunURL, "", false, "", nil, false, nil, false, nil, 0, nil, 0, 0, nil, 0, false, "", "", drift, false, ProtectedChange{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "**Ticket changed mid-run:**") {
		t.Fatalf("body does not name the ticket change:\n%s", body)
	}
	if !strings.Contains(body, "- old criterion\n+ new criterion") {
		t.Fatalf("body does not quote the lines that differ:\n%s", body)
	}
}

func TestPRBodyNamesAnUnreadTicketChange(t *testing.T) {
	body, err := PRBody(repoTemplate(t), testTicket, "", "", testRunURL, "", false, "", nil, false, nil, false, nil, 0, nil, 0, 0, nil, 0, false, "", "", &TicketDrift{Unread: true}, false, ProtectedChange{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "**Ticket change unread:**") {
		t.Fatalf("body does not name the unread ticket change:\n%s", body)
	}
}

func TestPRBodyNamesAChangeWithNoDifferingLines(t *testing.T) {
	body, err := PRBody(repoTemplate(t), testTicket, "", "", testRunURL, "", false, "", nil, false, nil, false, nil, 0, nil, 0, 0, nil, 0, false, "", "", &TicketDrift{}, false, ProtectedChange{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "**Ticket changed mid-run:**") {
		t.Fatalf("body does not name the ticket change:\n%s", body)
	}
	if strings.Contains(body, "the lines that differ") {
		t.Fatalf("body claims lines differ when none do:\n%s", body)
	}
}

func TestPRBodyCapsTheQuotedTicketLines(t *testing.T) {
	lines := make([]string, maxDriftQuoteLines+5)
	for i := range lines {
		lines[i] = "+ " + strings.Repeat("z", maxDriftLineBytes*2)
	}
	body, err := PRBody(repoTemplate(t), testTicket, "", "", testRunURL, "", false, "", nil, false, nil, false, nil, 0, nil, 0, 0, nil, 0, false, "", "", &TicketDrift{Lines: lines}, false, ProtectedChange{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "more lines omitted") {
		t.Fatalf("body does not say lines were omitted:\n%s", body)
	}
	if len(body) > 20_000 {
		t.Fatalf("body is %d bytes for a %d-line difference, want the quote bounded", len(body), len(lines))
	}
}

func TestPRBodyAsksToCompareAnUnreadTicketChange(t *testing.T) {
	body, err := PRBody(repoTemplate(t), testTicket, "", "", testRunURL, "", false, "", nil, false, nil, false, nil, 0, nil, 0, 0, nil, 0, false, "", "", &TicketDrift{Unread: true}, false, ProtectedChange{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "before merging") {
		t.Fatalf("body does not tell the reviewer what to compare:\n%s", body)
	}
}

// TestPRBodyListsOpenFindingsUnderTheirGrade: the open findings sit under High,
// Med and Low in that order, and a fixed finding is listed before any heading.
func TestPRBodyListsOpenFindingsUnderTheirGrade(t *testing.T) {
	review := []ReviewFinding{
		{Finding: "the name misleads", Resolution: "still open", Grade: GradeLow},
		{Finding: "the comment is stale", Resolution: "fixed in round 2", Grade: GradeLow},
		{Finding: "no test covers the cap", Resolution: "still open", Grade: GradeMed},
		{Finding: "the retry is unbounded", Resolution: "still open", Grade: GradeHigh},
		{Finding: "the timeout is hard-coded", Resolution: "fixed in round 2", Grade: GradeHigh},
	}
	body, err := PRBody(repoTemplate(t), testTicket, "", "", testRunURL, "", false, "", nil, false, nil, false, review, 0, nil, 0, 3, nil, 0, false, "", "", nil, false, ProtectedChange{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := "**Pre-open review:** every finding it made, and how the run left it\n" +
		"- the comment is stale — fixed in round 2\n" +
		"- the timeout is hard\\-coded — fixed in round 2\n" +
		"\n**High**\n" +
		"- the retry is unbounded — still open\n" +
		"\n**Med**\n" +
		"- no test covers the cap — still open\n" +
		"\n**Low**\n" +
		"- the name misleads — still open\n"
	if !strings.Contains(body, want) {
		t.Fatalf("body lacks\n%s\nin:\n%s", want, body)
	}
}

// TestPRBodyLeavesOutAGradeWithNoOpenFinding: a grade whose findings were all
// fixed, or that has none, gets no heading.
func TestPRBodyLeavesOutAGradeWithNoOpenFinding(t *testing.T) {
	review := []ReviewFinding{
		{Finding: "the name misleads", Resolution: "still open", Grade: GradeLow},
		{Finding: "the retry is unbounded", Resolution: "fixed in round 2", Grade: GradeHigh},
	}
	body, err := PRBody(repoTemplate(t), testTicket, "", "", testRunURL, "", false, "", nil, false, nil, false, review, 0, nil, 0, 1, nil, 0, false, "", "", nil, false, ProtectedChange{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "\n**Low**\n- the name misleads — still open") {
		t.Fatalf("body lacks the Low heading:\n%s", body)
	}
	for _, heading := range []string{"**High**", "**Med**"} {
		if strings.Contains(body, heading) {
			t.Fatalf("body has %s with no such finding open:\n%s", heading, body)
		}
	}
}

// TestPRBodyHeadsEachGradeOnce: two open findings at one grade share a heading.
func TestPRBodyHeadsEachGradeOnce(t *testing.T) {
	review := []ReviewFinding{
		{Finding: "the retry is unbounded", Resolution: "still open"},
		{Finding: "the cap is unchecked", Resolution: "still open"},
	}
	body, err := PRBody(repoTemplate(t), testTicket, "", "", testRunURL, "", false, "", nil, false, nil, false, review, 0, nil, 0, 2, nil, 0, false, "", "", nil, false, ProtectedChange{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(body, "**High**"); n != 1 {
		t.Fatalf("High heading appears %d times, want once:\n%s", n, body)
	}
}

func TestPRBodyNamesTheProtectedPathsTheBranchChanges(t *testing.T) {
	render := func(p ProtectedChange) string {
		t.Helper()
		body, err := PRBody(repoTemplate(t), testTicket, "", "", testRunURL, "", false, "", nil, false, nil, false, nil, 0, nil, 0, 0, nil, 0, false, "", "", nil, false, p, nil)
		if err != nil {
			t.Fatal(err)
		}
		return body
	}
	want := "**Protected path changed:** the branch changes `infra`, ``a`b\\u202e``, so this waits for the owner"
	if body := render(ProtectedChange{Paths: []string{"infra", "a`b\u202e"}}); !strings.Contains(body, want) || strings.Contains(body, "paths unread") {
		t.Fatalf("body lacks %q alone:\n%s", want, body)
	}
	if body := render(ProtectedChange{Unread: true}); !strings.Contains(body, "**Protected paths unread:**") || strings.Contains(body, "path changed") {
		t.Fatalf("body does not say the list could not be read:\n%s", body)
	}
	const action = ".github/actions/setup/action.yml"
	want = "**GitHub folder changed:** the branch changes a file under `.github/`: `" + action + "`, so this waits for the owner"
	for name, p := range map[string]ProtectedChange{"alone": {Paths: []string{action}}, "with the list unread": {Paths: []string{action}, Unread: true}} {
		body := render(p)
		if !strings.Contains(body, want) || strings.Contains(body, "Protected path changed") || strings.Contains(body, "**Protected paths unread:**") != p.Unread {
			t.Fatalf("%s: body lacks %q:\n%s", name, want, body)
		}
	}
	if body := render(ProtectedChange{Paths: []string{"infra", action}}); !strings.Contains(body, want) || !strings.Contains(body, "the branch changes `infra`, so") {
		t.Fatalf("body does not name the entry and the file apart:\n%s", body)
	}
	if body := render(ProtectedChange{}); strings.Contains(body, "Protected path") || strings.Contains(body, "GitHub folder") {
		t.Fatalf("body names a protected path for a branch that changes none:\n%s", body)
	}
}
