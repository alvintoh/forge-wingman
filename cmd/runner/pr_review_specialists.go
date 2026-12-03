package main

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/alvintoh/forge-wingman/internal/runner"
)

const (
	// maxReviewCommentChars is the budget a review comment is cut to fit. GitHub
	// refuses a body over 65,536 characters; the headroom leaves room for what the
	// measuring does not count. The general findings are fitted first, and the
	// specialist sections share what they leave.
	maxReviewCommentChars = 60000
	// findingsCutNote follows a findings block that was shortened to keep the
	// comment inside maxReviewCommentChars. It sits outside the fence, so a
	// reader never takes it for a finding.
	findingsCutNote = "Findings cut here: the comment is at GitHub's size limit."
	// findingsOmittedNote stands for a block with no room left at all.
	findingsOmittedNote = "Findings not shown: the comment is at GitHub's size limit."
)

// specialistHeadingLine is the heading renderSpecialist opens a section with, and
// the only line parseReviewComment reads a section from.
var specialistHeadingLine = regexp.MustCompile("^### Specialist review: ([a-z][a-z0-9-]*)$")

// specialistReasonTokens are the reasons a not-reviewed specialist states; any
// other reads as a failure rather than reaching a comment as free text.
var specialistReasonTokens = map[string]bool{
	runner.SpecialistReasonCancelled:  true,
	runner.SpecialistReasonDeadline:   true,
	runner.SpecialistReasonExhausted:  true,
	runner.SpecialistReasonTimedOut:   true,
	runner.SpecialistReasonUnreadable: true,
	runner.SpecialistReasonFailed:     true,
}

// specialistFindings is what one section of a review comment holds.
type specialistFindings struct {
	Name     string
	Findings string
}

// configuredSpecialists is v's specialists in the order the review areas are
// configured, which is the order their sections render in. An entry naming no
// configured area is left out.
func configuredSpecialists(v runner.PRVerdict) []runner.SpecialistVerdict {
	var out []runner.SpecialistVerdict
	for _, area := range runner.ReviewAreas() {
		for _, s := range v.Specialists {
			if s.Name == area.Name {
				out = append(out, s)
				break
			}
		}
	}
	return out
}

// specialistsWithFindings is the names of the specialists that reported
// findings, in configuration order.
func specialistsWithFindings(v runner.PRVerdict) []string {
	var names []string
	for _, s := range configuredSpecialists(v) {
		if s.HasFindings() {
			names = append(names, s.Name)
		}
	}
	return names
}

// specialistsNotReviewed is the names of the specialists no model reviewed, in
// configuration order.
func specialistsNotReviewed(v runner.PRVerdict) []string {
	var names []string
	for _, s := range configuredSpecialists(v) {
		if s.Outcome != runner.SpecialistReviewed {
			names = append(names, s.Name)
		}
	}
	return names
}

// riskLine is the one line a review comment states its risk on.
func riskLine(r runner.ReviewRisk) string {
	if !r.High() {
		return "Risk: " + runner.RiskLow
	}
	return "Risk: " + runner.RiskHigh + " (" + strings.Join(r.Reasons, "; ") + ")"
}

// reviewStatusDescription is base followed by what the review itself has to say
// about its reading: a high risk, and the specialists that never reviewed. The
// specialists are named last, so a long list is cut first: names are dropped for
// a count until the description fits, and a base too long even for the count is
// cut on its own tail, so the words at the base's start survive whatever the
// model's name is. A review with nothing to add keeps base.
func reviewStatusDescription(base string, v runner.PRVerdict) string {
	risk := ""
	if v.Risk().High() {
		risk = "; risk high"
	}
	names := specialistsNotReviewed(v)
	tails := []string{risk}
	if len(names) > 0 {
		tails = tails[:0]
		for k := len(names); k > 0; k-- {
			tail := risk + "; not reviewed: " + strings.Join(names[:k], ", ")
			if k < len(names) {
				tail += fmt.Sprintf(", +%d more", len(names)-k)
			}
			tails = append(tails, tail)
		}
		tails = append(tails, fmt.Sprintf("%s; not reviewed: %d specialists", risk, len(names)))
	}
	for _, tail := range tails {
		if len(base)+len(tail) <= maxStatusDescription {
			return base + tail
		}
	}
	last := tails[len(tails)-1]
	return truncateRunes(base, maxStatusDescription-len(last)) + last
}

// renderSpecialists is the sections of v's specialists, one after another, that
// fit in room characters: each takes a fair share of what the sections before it
// left, so one verbose specialist cannot starve the rest.
func renderSpecialists(v runner.PRVerdict, sha string, room int) string {
	specialists := configuredSpecialists(v)
	var b strings.Builder
	for i, s := range specialists {
		section := renderSpecialist(s, sha, room/(len(specialists)-i))
		b.WriteString(section)
		room = max(0, room-utf8.RuneCountInString(section))
	}
	return b.String()
}

// renderSpecialist is one specialist's section: a heading, then its findings
// block, as findingsBlock writes the general one, or the words for no findings
// or for a review that did not happen, then its figures, all in room characters.
func renderSpecialist(s runner.SpecialistVerdict, sha string, room int) string {
	figures := "\n<sub>" + usageLine(s.Model, s.Usage, s.Cost, len(s.Attempts)) + "</sub>\n"
	heading := "\n" + "### Specialist review: " + s.Name + "\n\n"
	switch {
	case s.Outcome != runner.SpecialistReviewed:
		reason := s.Reason
		if !specialistReasonTokens[reason] {
			reason = runner.SpecialistReasonFailed
		}
		return heading + "Not reviewed: " + reason + ".\n" + figures
	case !s.HasFindings():
		return heading + "No findings in this area.\n" + figures
	}
	return heading + findingsBlock(sha, s.Findings, room-utf8.RuneCountInString(heading+figures)) + figures
}

// findingsBlock is findings, each led by its grade, under an At line naming sha
// in a fenced and mention-neutralised block, in at most room characters:
// findings that would not fit are cut at a line, with a note, and a block with
// no room for even one character is the note that the findings are not shown.
func findingsBlock(sha, findings string, room int) string {
	graded, _ := runner.GradedFindings(findings)
	block := func(raw, note string) string {
		body := "At `" + shortSHA(sha) + "`:\n\n" + fenced(neutralise(raw)) + "\n"
		if note != "" {
			body += "\n" + note + "\n"
		}
		return body
	}
	fits := func(raw, note string) bool { return utf8.RuneCountInString(block(raw, note)) <= room }
	if fits(graded, "") {
		return block(graded, "")
	}
	lines := strings.Split(graded, "\n")
	if k := largestFit(len(lines)-1, func(k int) bool { return fits(strings.Join(lines[:k], "\n"), findingsCutNote) }); k > 0 {
		return block(strings.Join(lines[:k], "\n"), findingsCutNote)
	}
	first := []rune(lines[0])
	if m := largestFit(len(first), func(m int) bool { return fits(string(first[:m]), findingsCutNote) }); m > 0 {
		return block(string(first[:m]), findingsCutNote)
	}
	return findingsOmittedNote + "\n"
}

// largestFit is the largest k in [1, n] for which fits holds, or 0 when none
// does. It reads fits as monotone, which a longer prefix of findings is except
// where a backtick run lengthens the fence, so the k it returns always fits.
func largestFit(n int, fits func(k int) bool) int {
	return sort.Search(n, func(i int) bool { return !fits(i + 1) })
}

// usageLine names a model, its tokens and the cost of the attempts that reached
// it, as the review comment's footer and each specialist's figures print them.
func usageLine(model string, usage runner.Usage, cost float64, attempts int) string {
	name := "none"
	if model != "" {
		name = "`" + model + "`"
	}
	return fmt.Sprintf("Model %s · %d in / %d out tokens · $%s across %d attempt(s)",
		name, usage.Input, usage.Output, strconv.FormatFloat(cost, 'f', -1, 64), attempts)
}

// reviewSection is the lines of one specialist's section of a review comment.
type reviewSection struct {
	name  string
	lines []string
	// start is the index of the line after the section's heading.
	start int
}

// readReviewSections splits the lines of a review comment at its specialist
// headings, reading only the headings outside a fence: findings are untrusted,
// and a heading inside one must not open a section. general holds the lines
// before the first heading and each section the lines from its heading to the
// next.
func readReviewSections(lines []string) (general []string, sections []reviewSection) {
	general = lines
	fence := ""
	for i, line := range lines {
		if fence != "" {
			if line == fence {
				fence = ""
			}
			continue
		}
		if m := reviewFenceLine.FindStringSubmatch(line); m != nil {
			fence = m[1]
			continue
		}
		m := specialistHeadingLine.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		if len(sections) == 0 {
			general = lines[:i]
		} else {
			sections[len(sections)-1].lines = lines[sections[len(sections)-1].start:i]
		}
		sections = append(sections, reviewSection{name: m[1], start: i + 1})
	}
	if n := len(sections); n > 0 {
		sections[n-1].lines = lines[sections[n-1].start:]
	}
	return general, sections
}
