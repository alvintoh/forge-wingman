package runner

import (
	"strings"
	"testing"
)

// TestPostOpenPromptsAskForThePreOpenGrades holds the pull request review and
// each specialist to the pre-open review's grade words and meanings: the
// instruction they carry is the one the pre-open prompt carries.
func TestPostOpenPromptsAskForThePreOpenGrades(t *testing.T) {
	if !strings.Contains(preOpenReviewInstruction, findingGradesInstruction) {
		t.Fatal("the pre-open review grades findings in other words than the post-open review asks for")
	}
	c := PRReviewContext{Diff: "diff --git a/x.go\n+x", Ticket: testTicket}
	for name, prompt := range map[string]string{
		"review":     ReviewPrompt(c.Diff, c.Ticket),
		"specialist": PRSpecialistPromptWithGenerated(ReviewArea{Name: "data", Prompt: "Look at the data."}, c.Diff, c.Ticket, 0, nil),
	} {
		t.Run(name, func(t *testing.T) {
			if !strings.HasSuffix(prompt, "```review-findings\n```\n\n"+findingGradesInstruction) {
				t.Fatalf("prompt = %q, want it to end on the findings block and the grade instruction", prompt)
			}
		})
	}
}

func TestGradedFindings(t *testing.T) {
	for name, tt := range map[string]struct {
		in, want string
		counts   FindingGrades
	}{
		"graded lines keep their grade":  {"med: a test is missing\nlow: rename x", "med: a test is missing\nlow: rename x", FindingGrades{}},
		"an ungraded line is high":       {"the retry is unbounded", "high: the retry is unbounded", FindingGrades{High: 1, Ungraded: 1}},
		"one high before others":         {"High: a wrong total\nlow: rename x", "high: a wrong total\nlow: rename x", FindingGrades{High: 1}},
		"graded and ungraded highs":      {"high: a\n b \nhigh: c", "high: a\nhigh: b\nhigh: c", FindingGrades{High: 3, Ungraded: 1}},
		"blank and grade-only lines go":  {"med: a test\n\n  \nhigh:", "med: a test", FindingGrades{}},
		"another grading is high":        {"critical: data lost", "high: critical: data lost", FindingGrades{High: 1, Ungraded: 1}},
		"no findings is nothing to show": {"", "", FindingGrades{}},
	} {
		t.Run(name, func(t *testing.T) {
			got, counts := GradedFindings(tt.in)
			if got != tt.want || counts != tt.counts {
				t.Fatalf("GradedFindings(%q) = %q, %+v, want %q, %+v", tt.in, got, counts, tt.want, tt.counts)
			}
		})
	}
}

func TestHighFindings(t *testing.T) {
	reviewed := func(findings string) SpecialistVerdict {
		return SpecialistVerdict{Name: "data", Outcome: SpecialistReviewed, Findings: findings}
	}
	for name, tt := range map[string]struct {
		v    PRVerdict
		want FindingGrades
	}{
		"a clean review":                {PRVerdict{Outcome: PRReviewClean}, FindingGrades{}},
		"general findings below high":   {PRVerdict{Outcome: PRReviewFindings, Findings: "med: a\nlow: b"}, FindingGrades{}},
		"a general finding graded high": {PRVerdict{Outcome: PRReviewFindings, Findings: "low: a\nhigh: b"}, FindingGrades{High: 1}},
		"general and specialist highs are summed": {PRVerdict{Outcome: PRReviewFindings, Findings: "high: a",
			Specialists: []SpecialistVerdict{reviewed("low: a"), reviewed("b")}}, FindingGrades{High: 2, Ungraded: 1}},
		"a specialist below high": {PRVerdict{Outcome: PRReviewClean, Specialists: []SpecialistVerdict{reviewed("med: a")}}, FindingGrades{}},
		"no verdict, whatever a specialist found": {PRVerdict{Outcome: PRReviewNoVerdict,
			Specialists: []SpecialistVerdict{reviewed("high: a")}}, FindingGrades{}},
	} {
		t.Run(name, func(t *testing.T) {
			if got := tt.v.HighFindings(); got != tt.want {
				t.Fatalf("HighFindings = %+v, want %+v", got, tt.want)
			}
		})
	}
}
