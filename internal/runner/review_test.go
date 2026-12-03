package runner

import (
	"errors"
	"strings"
	"testing"
)

func TestReviewPromptCarriesTheDiffAndTheTicket(t *testing.T) {
	got := ReviewPrompt("diff --git a/x.go\n+x", testTicket)
	if !strings.Contains(got, "```diff\ndiff --git a/x.go\n+x\n```") || !strings.Contains(got, testTicket.Text()) ||
		!strings.HasSuffix(got, "```review-findings\n```\n\n"+findingGradesInstruction) {
		t.Fatalf("prompt = %q", got)
	}
}

// TestPreOpenReviewPromptAsksForWhatAWalkthroughChecks is what the pre-open
// review pass is held to: the checks the runner cannot make mechanically, which
// a walkthrough makes by reading around the change.
func TestPreOpenReviewPromptAsksForWhatAWalkthroughChecks(t *testing.T) {
	got := PreOpenReviewPrompt("diff --git a/x.go\n+x", testTicket)
	if !strings.Contains(got, "```diff\ndiff --git a/x.go\n+x\n```") || !strings.Contains(got, testTicket.Text()) {
		t.Fatalf("prompt = %q, want the diff and the ticket", got)
	}
	for _, want := range []string{
		"caller", "early return", "rule in force", "fail-closed path", "```review-findings\n```",
		"acceptance criteria are wrong, contradict each other, or contradict code the change must keep",
		"list it in the same review-findings block, as its own line with `" + ticketFindingPrefix + "` right after its grade",
		"no list marker",
		"that prefix for nothing else",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("prompt = %q, want it to ask for %q", got, want)
		}
	}
	if strings.Contains(got, "run any shell commands") {
		t.Fatalf("prompt = %q, want the review able to read and search the repository", got)
	}
}

func TestParseReviewFindings(t *testing.T) {
	tests := []struct {
		name string
		text string
		want string
	}{
		{"clean", "```review-findings\n```", ""},
		{"one finding", "```review-findings\nthe retry never bounds its attempts\n```", "the retry never bounds its attempts"},
		{"only the last block counts", "```review-findings\nstale\n```\n\nmore reasoning\n\n```review-findings\n```", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseReviewFindings(tt.text)
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Fatalf("findings = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestParseReviewFindingsRejectsAResponseWithNoBlock(t *testing.T) {
	if _, err := ParseReviewFindings("looks fine to me"); !errors.Is(err, errReviewFindings) {
		t.Fatalf("err = %v, want errReviewFindings", err)
	}
}

// TestReviewPromptsAskForAGradeBeforeTheTicketPrefix holds both pre-open
// instructions to the three grades, their meanings, and the ticket prefix after
// the grade.
func TestReviewPromptsAskForAGradeBeforeTheTicketPrefix(t *testing.T) {
	for name, got := range map[string]string{
		"pre-open":   PreOpenReviewPrompt("diff --git a/x.go\n+x", testTicket),
		"fix-review": fixReviewPrompt("diff --git a/x.go\n+x", testTicket),
	} {
		for _, want := range []string{
			"`high:` when the change gives a wrong result, loses or exposes data, or leaves an acceptance criterion unmet",
			"`med:` for a missing test or an unhandled edge the ticket does not name",
			"`low:` for naming, comments, wording or style",
			"`ticket:` right after its grade, as in `high: ticket: …`",
			"its grade, spelled exactly as one of these three",
		} {
			if !strings.Contains(got, want) {
				t.Fatalf("%s prompt = %q, want it to ask for %q", name, got, want)
			}
		}
	}
}

func TestSplitGrade(t *testing.T) {
	tests := []struct {
		line      string
		wantGrade Grade
		wantText  string
	}{
		{"med: x", GradeMed, "x"},
		{"x", GradeHigh, "x"},
		{"urgent: x", GradeHigh, "urgent: x"},
		{"  LOW:  x ", GradeLow, "x"},
		{"high: ticket: AC3 is wrong", GradeHigh, "ticket: AC3 is wrong"},
		{"low:", GradeLow, ""},
	}
	for _, tt := range tests {
		t.Run(tt.line, func(t *testing.T) {
			grade, text := splitGrade(tt.line)
			if grade != tt.wantGrade || text != tt.wantText {
				t.Fatalf("splitGrade(%q) = %v, %q, want %v, %q", tt.line, grade, text, tt.wantGrade, tt.wantText)
			}
		})
	}
}

// TestGradeTextAcceptsOnlyTheThreeGrades: a record carries a grade's word,
// and reading back anything else, or writing a grade outside the three, fails.
func TestGradeTextAcceptsOnlyTheThreeGrades(t *testing.T) {
	for _, g := range grades {
		b, err := g.MarshalText()
		if err != nil {
			t.Fatal(err)
		}
		var got Grade
		if err := got.UnmarshalText(b); err != nil || got != g {
			t.Fatalf("%s read back as %v, %v", b, got, err)
		}
	}
	var g Grade
	if err := g.UnmarshalText([]byte("urgent")); err == nil {
		t.Fatal("grade urgent was read")
	}
	if _, err := Grade(3).MarshalText(); err == nil {
		t.Fatal("grade 3 was written")
	}
}
