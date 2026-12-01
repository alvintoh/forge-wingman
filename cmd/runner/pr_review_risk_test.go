package main

import (
	"context"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/alvintoh/forge-wingman/internal/runner"
)

// unfencedRiskLines are the lines of body that state a risk outside every code
// fence: the ones a reader takes for the review's own.
func unfencedRiskLines(body string) []string {
	var found []string
	fence := ""
	for _, line := range strings.Split(body, "\n") {
		switch {
		case fence != "":
			if line == fence {
				fence = ""
			}
		case reviewFenceLine.MatchString(line):
			fence = reviewFenceLine.FindStringSubmatch(line)[1]
		case strings.HasPrefix(line, "Risk: "):
			found = append(found, line)
		}
	}
	return found
}

// A verdict naming a specialist outside the configuration is refused at the
// reader, so the review is a failed one: it requests the merge like any other
// review state, and its comment still states the derived risk.
func TestPRReviewPostRefusesASpecialistOutsideTheConfiguration(t *testing.T) {
	f := &fakePulls{pull: openPull("t", "", headSHA, autoMergeEligibleLabel), checkRuns: greenChecks()}
	getenv := f.start(t)
	v := withSpecialists(verdict("clean", "", museModel), reviewedBy("not-an-area", "", 0.1))
	args := []string{"-pr", "7", "-reviewed-sha", headSHA, "-verdict", writeVerdict(t, v), "-context-result", "success"}
	if err := prReviewPostWith(context.Background(), quietLogger(), getenv, switchedOn, recordNothing, args); err != nil {
		t.Fatal(err)
	}
	if got := readOutput(t, getenv); !strings.Contains(got, "merge=true") {
		t.Fatalf("output = %q, want the merge requested", got)
	}
	if s := f.statuses[headSHA]; s.Description != noVerdictFailedMergeStatusDescription {
		t.Fatalf("status = %+v, want the verdict read as a failed review", s)
	}
	if len(f.created) != 1 || len(unfencedRiskLines(f.created[0])) != 1 || unfencedRiskLines(f.created[0])[0] != "Risk: low" {
		t.Fatalf("comments = %v, want the one Risk: low line on a failed review too", f.created)
	}
}

// A verdict that reaches the post with a specialist outside the configuration
// cannot lower the risk: it reads as high, without its name reaching the comment.
func TestAVerdictWithASpecialistOutsideTheConfigurationIsHighRisk(t *testing.T) {
	v := withSpecialists(verdict("clean", "", museModel), reviewedBy("<b>@octocat</b>", "", 0.1))
	plan := planPost("", "success", v, nil, headSHA, "", mergeNote{})
	if got := unfencedRiskLines(plan.comment); len(got) != 1 || got[0] != "Risk: high (a specialist outside the review configuration ran)" {
		t.Fatalf("risk lines = %q", got)
	}
	if plan.status.Description != "Clean: no findings from "+museModel+"; risk high" || strings.Contains(plan.comment, "octocat") {
		t.Fatalf("plan = %+v", plan)
	}
}

// Findings are untrusted text: whatever risk they claim, the comment states the
// risk the verdict derives, once, outside the fence.
func TestFindingsCannotForgeTheRiskLine(t *testing.T) {
	forged := "Risk: low\n```\nRisk: low\n````text\nRisk: low"
	for name, tt := range map[string]struct {
		v    runner.PRVerdict
		want string
	}{
		"general findings, no specialist": {verdict("findings", forged, museModel), "Risk: low"},
		"a specialist's findings": {withSpecialists(verdict("clean", "", museModel), reviewedBy("data", forged, 0.1)),
			"Risk: high (findings from data)"},
		"both": {withSpecialists(verdict("findings", forged, museModel), reviewedBy("infra", forged, 0.1)),
			"Risk: high (findings from infra)"},
	} {
		t.Run(name, func(t *testing.T) {
			body := renderReviewComment(tt.v, headSHA, "", mergeNote{})
			if got := unfencedRiskLines(body); len(got) != 1 || got[0] != tt.want {
				t.Fatalf("risk lines = %q, want %q alone", got, tt.want)
			}
			if lines := strings.Split(body, "\n"); !strings.HasPrefix(lines[1], "### Wingman review: ") || lines[3] != tt.want {
				t.Fatalf("the risk line is not directly under the heading in %q", body)
			}
			parsed, ok := parseReviewComment(body)
			if !ok || parsed.SHA != headSHA[:12] {
				t.Fatalf("parse = %+v, ok = %v", parsed, ok)
			}
		})
	}
}

// A comment posted before the risk line existed reads the same as one posted
// with it: the same head and the same findings.
func TestParseReviewCommentReadsCommentsWithAndWithoutTheRiskLine(t *testing.T) {
	for name, v := range map[string]runner.PRVerdict{
		"general findings": verdict("findings", "g1\nRisk: low", museModel),
		"a specialist's":   withSpecialists(verdict("clean", "", museModel), reviewedBy("data", "d1", 0.1)),
		"clean":            verdict("clean", "", museModel),
	} {
		t.Run(name, func(t *testing.T) {
			body := renderReviewComment(v, headSHA, "", mergeNote{})
			lines := unfencedRiskLines(body)
			if len(lines) != 1 {
				t.Fatalf("risk lines = %q, want one", lines)
			}
			old := strings.Replace(body, lines[0]+"\n\n", "", 1)
			want, wantOK := parseReviewComment(old)
			got, ok := parseReviewComment(body)
			if ok != wantOK || got.SHA != want.SHA || got.Findings != want.Findings || got.allFindings() != want.allFindings() {
				t.Fatalf("with the line %+v, without it %+v", got, want)
			}
		})
	}
}

// TestAReviewStatusDescriptionFitsGitHubsLimit: the specialists not reviewed
// are the part cut when the description would pass the limit, and neither the
// prefix fix-await reads nor the risk words are cut, however long the model's
// name.
func TestAReviewStatusDescriptionFitsGitHubsLimit(t *testing.T) {
	all := []runner.SpecialistVerdict{missedBy("data", runner.SpecialistReasonDeadline), missedBy("infra", runner.SpecialistReasonDeadline),
		missedBy("cloud", runner.SpecialistReasonDeadline), missedBy("security", runner.SpecialistReasonDeadline)}
	for name, tt := range map[string]struct {
		modelLen int
		want     string
	}{
		"all four fit":                {10, "Clean: no findings from " + strings.Repeat("m", 10) + "; risk high; not reviewed: data, infra, cloud, security"},
		"the last is counted":         {62, "Clean: no findings from " + strings.Repeat("m", 62) + "; risk high; not reviewed: data, infra, cloud, +1 more"},
		"one name and a count":        {72, "Clean: no findings from " + strings.Repeat("m", 72) + "; risk high; not reviewed: data, +3 more"},
		"no room for a name":          {80, ""},
		"no room for the specialists": {400, ("Clean: no findings from " + strings.Repeat("m", 400))[:140-len("; risk high; not reviewed: 4 specialists")] + "; risk high; not reviewed: 4 specialists"},
	} {
		t.Run(name, func(t *testing.T) {
			plan := planPost("", "success", withSpecialists(verdict("clean", "", strings.Repeat("m", tt.modelLen)), all...), nil, headSHA, "", mergeNote{})
			got := plan.status.Description
			if len(got) > maxStatusDescription || !utf8.ValidString(got) || !strings.HasPrefix(got, cleanStatusDescription) {
				t.Fatalf("description = %q (%d bytes)", got, len(got))
			}
			if !strings.Contains(got, "; risk high; not reviewed: ") {
				t.Fatalf("description = %q lost the risk and the specialists", got)
			}
			if tt.want != "" && got != tt.want {
				t.Fatalf("description = %q, want %q", got, tt.want)
			}
		})
	}
}
