package runner

import (
	"errors"
	"fmt"
	"html"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// DefaultPRTemplate is the pull request template the pr job renders.
const DefaultPRTemplate = ".github/pull_request_template.md"

const (
	templateTicketLine   = "**Ticket:** closes <TEAM-n>"
	templateSummary      = "## Summary"
	templateVerification = "## Verification"
	templateTableRule    = "|---|---|---|"
	templateScreens      = "## Screenshots"
	templateNotes        = "## Notes"
)

// screenshotsHeading heads the section every rendered body carries, so the
// section is found by its heading whatever it holds.
const screenshotsHeading = "## Screenshots (fixture data)"

// noScreenshots is the one line a body carries for a run that captured none.
const noScreenshots = "No screenshots: this run captured none."

// shotWidthPx is the width every screenshot is shown at in the table.
const shotWidthPx = 200

// errTemplate reports a pull request template missing a line PRBody fills in.
var errTemplate = errors.New("pull request template lacks the ticket line, summary, verification table or notes")

// ErrNoScreenshotsSection reports a pull request body with no screenshots
// section to replace, which a body written before the section existed has.
var ErrNoScreenshotsSection = errors.New("pull request body has no screenshots section")

// OpenFindings is how many of a run's review findings it left unfixed, a type of
// its own so PRBody's two counts cannot be passed in each other's place.
type OpenFindings int

// PRBody renders the pull request template for a run of ticket t: `ref` to the
// ticket, prSummary as the summary (or `ID`: title when it is empty), the
// check job's report in place of the example rows, and runURL and the ticket's
// body, fenced, in the notes. The screenshots section becomes the one line a
// run that captured none says, which the pr step replaces with the shots it
// pushed. failedGate is empty when the check reported a pass. loopDetail is the
// pre-PR loop's report of what it left open (FR-5), empty when nothing. overlap
// names the in-flight run whose plan these files touch, named in the notes as
// information, empty when none does. outOfPlan are the edited files the run's
// plan did not name,
// which also keep it a draft. frontEnd names what held a front-end change for
// the owner, empty when nothing did. noPlan is set for a run no plan stage
// recorded a write set for, which waits for the owner rather than merging
// itself. review is what the pre-open review found and how the run left it,
// listed in the notes and empty for a run whose review found nothing, and
// reviewOmitted is how many more findings the summary's cap left out of it.
// secondRound is what the review's one extra fix round cost, nil for a run that
// never took one. guardsUntested is how many guards the guard scan reached no
// verdict for because its budget or its per-run cap ran out or a probe could
// not run, zero for a run that gave every guard one. findingsOpen is
// how many of the review's findings the run left unfixed, the ones reviewOmitted
// counts included, which the Verification row reports. loopReady is set when
// the PR opens ready with what the loop left open — findings, or a gate the
// owner must look at — so the notes say so rather than claiming the loop kept
// it a draft. provisional are
// the decisions auto-pilot took the recommended option on, empty for a run that
// took none. supersedes is the number of the PR an owner's choice replaced, zero
// when none, and retried says that choice was a retry with a note. autoMergeHold
// names what keeps auto-merge off — the owner's switch, its settings unread or
// the escaped PR — and is empty while auto-merge is on. rate is the trailing
// rewrite rate's standing against the fixed guideline, which the body shows and
// which holds nothing. drift is the
// ticket change the run found after it read its ticket, nil when the ticket did
// not change. checksConfigChanged notes that the branch changes the checks file,
// which holds the PR for the owner. protected names the protected paths the
// branch changes, or that they could not be read, which holds it too.
// unplannedGenerated are the changed files the plan does not name that the
// checks file calls generated, which hold nothing. workflowChanges, when given,
// are the dropped .github/workflows/ changes the notes name with their lines.
func PRBody(template string, t Ticket, prSummary, failedGate, runURL, loopDetail string, loopReady bool, overlap string, outOfPlan []string, writeSetUnread bool, frontEnd []string, noPlan bool, review []ReviewFinding, reviewOmitted int, secondRound *FixRoundCost, guardsUntested int, findingsOpen OpenFindings, provisional []Provisional, supersedes int, retried bool, rate, autoMergeHold string, drift *TicketDrift, checksConfigChanged bool, protected ProtectedChange, unplannedGenerated []string, workflowChanges ...[]WorkflowChange) (string, error) {
	var droppedWorkflows []WorkflowChange
	if len(workflowChanges) > 0 {
		droppedWorkflows = workflowChanges[0]
	}
	summary := plainText(prSummary)
	if summary == "" {
		summary = "`" + t.ID + "`: " + t.Title
	}
	lines := strings.Split(strings.ReplaceAll(template, "\r\n", "\n"), "\n")
	var out []string
	var section string
	filled := map[string]bool{}
	for i, line := range lines {
		if strings.HasPrefix(line, "## ") {
			section = strings.TrimSpace(line)
		}
		switch {
		case strings.HasPrefix(line, templateTicketLine):
			out = append(out, "**Ticket:** ref "+t.ID)
			filled[templateTicketLine] = true
		case section == templateScreens && line == templateScreens:
			out = append(out, screenshotsHeading, noScreenshots, "")
		case section == templateScreens:
		case section == templateSummary && commentEnds(lines, i):
			out = append(out, line, summary)
			filled[templateSummary] = true
		case line == templateTableRule:
			out = append(out, line, gateRow(failedGate, findingsOpen))
			filled[templateTableRule] = true
		case strings.HasPrefix(line, "| ") && filled[templateTableRule] && section == templateVerification:
		case line == templateNotes:
			notes := []string{line, "Built unattended by forge-wingman. Run: " + runURL}
			if drift != nil {
				if drift.Unread {
					notes = append(notes, "", "**Ticket change unread:** this run could not check whether its ticket changed after it read it, so this PR opens as a draft. Compare the ticket in Linear with the copy under \"The ticket as built\" before merging")
				} else {
					intro := "**Ticket changed mid-run:** this ticket changed after the build read it, so this PR opens as a draft"
					if len(drift.Lines) == 0 {
						notes = append(notes, "", intro)
					} else {
						quoted, omitted := CapDriftLines(drift.Lines)
						diff := strings.Join(quoted, "\n")
						notes = append(notes, "", intro+" — the lines that differ:", "", fence(diff)+"\n"+diff+"\n"+fence(diff))
						if omitted > 0 {
							notes = append(notes, "", fmt.Sprintf("%d more lines omitted: the PR quotes at most %d lines of the difference", omitted, maxDriftQuoteLines))
						}
					}
				}
			}
			if loopDetail != "" {
				note := "**Pre-PR loop:** kept this a draft — " + plainText(loopDetail)
				if loopReady {
					note = "**Pre-PR loop:** this PR opens ready — " + plainText(loopDetail)
				}
				notes = append(notes, "", note)
			}
			if overlap != "" {
				notes = append(notes, "", "**Concurrent run:** "+
					codeSpan(overlap)+" plans to write some of these files")
			}
			if writeSetUnread {
				notes = append(notes, "", "**Write set unread:** kept this a draft — the files this run changed could not be read from its bundle, so nothing about its write set is known")
			}
			if len(outOfPlan) > 0 {
				spans := make([]string, len(outOfPlan))
				for i, f := range outOfPlan {
					spans[i] = codeSpan(f)
				}
				notes = append(notes, "", "**Edited outside the plan:** "+strings.Join(spans, ", "))
			}
			if len(unplannedGenerated) > 0 {
				notes = append(notes, "", unplannedGeneratedNote(unplannedGenerated))
			}
			if len(frontEnd) > 0 {
				spans := make([]string, len(frontEnd))
				for i, m := range frontEnd {
					spans[i] = codeSpan(m)
				}
				notes = append(notes, "", "**Front-end change:** waits for the owner — matched "+strings.Join(spans, ", ")+"; run /fe-sweep before reading the diff")
			}
			if checksConfigChanged {
				notes = append(notes, "", "**Gates file changed:** the branch's gates file changed at "+codeSpan(ChecksConfigPath)+
					", so this waits for the owner — the pre-PR gates come from the starting commit's copy")
			}
			if protected.Unread {
				notes = append(notes, "", "**Protected paths unread:** the starting commit's "+codeSpan(ChecksConfigPath)+
					" could not be read, so this waits for the owner — whether the branch changes a protected path is unknown")
			}
			if len(protected.Paths) > 0 {
				spans := make([]string, len(protected.Paths))
				for i, p := range protected.Paths {
					spans[i] = codeSpan(p)
				}
				notes = append(notes, "", "**Protected path changed:** the branch changes "+strings.Join(spans, ", ")+
					", so this waits for the owner — the starting commit's "+codeSpan(ChecksConfigPath)+" protects it")
			}
			if len(droppedWorkflows) > 0 {
				notes = append(notes, "")
				notes = append(notes, workflowChangesNote(droppedWorkflows)...)
			}
			if noPlan {
				notes = append(notes, "", "**No recorded plan:** not eligible for auto-merge, so this waits for the owner — no plan stage recorded a write set for this run, so nothing it changed could be checked against one")
			}
			if autoMergeHold != "" {
				notes = append(notes, "", "**Auto-merge held:** "+plainText(autoMergeHold))
			}
			if rate != "" {
				notes = append(notes, "", "**Rewrite rate:** "+plainText(rate))
			}
			if supersedes > 0 {
				notes = append(notes, "", "Supersedes #"+strconv.Itoa(supersedes)+": "+supersedeReason(retried))
			}
			if len(provisional) > 0 {
				notes = append(notes, "", "**Provisional decisions:** auto-pilot took the recommended option on each, so this waits for the owner")
				for _, p := range provisional {
					notes = append(notes, "- "+plainText(p.Question)+" — took "+codeSpan(p.Choice)+", "+plainText(p.Cost))
				}
			}
			if len(review) > 0 || reviewOmitted > 0 {
				notes = append(notes, "", "**Pre-open review:** every finding it made, and how the run left it")
				notes = append(notes, reviewNotes(review)...)
				if reviewOmitted > 0 {
					notes = append(notes, "", fmt.Sprintf("+%d more, not listed: the run's summary carries at most %d", reviewOmitted, maxReviewFindings))
				}
				if readings := ticketReadingLines(review); len(readings) > 0 {
					notes = append(notes, "", "**Ticket readings:** the reading of the ticket a fix round built where the review disputed it")
					notes = append(notes, readings...)
				}
			}
			if guardsUntested > 0 {
				notes = append(notes, "", guardsNote(guardsUntested))
			}
			if secondRound != nil {
				notes = append(notes, "", secondRoundNote(secondRound))
			}
			notes = append(notes, "", "The ticket as built:", "", fence(t.Body), t.Body, fence(t.Body), "")
			out = append(out, notes...)
			filled[templateNotes] = true
		default:
			out = append(out, line)
		}
	}
	if len(filled) != 4 {
		return "", errTemplate
	}
	return strings.Join(out, "\n"), nil
}

// maxWorkflowQuoteLines, maxWorkflowQuoteBytes and maxWorkflowQuoteLineBytes
// bound what the PR quotes of dropped workflow lines, keeping the body under
// GitHub's limit beside the ticket it copies.
const (
	maxWorkflowQuoteLines     = maxDriftQuoteLines
	maxWorkflowQuoteBytes     = maxDriftQuoteBytes
	maxWorkflowQuoteLineBytes = maxWorkflowLineBytes
)

// workflowChangesNote names every workflow file put back and quotes the dropped
// lines, escaped and shortened like the body's other agent text.
func workflowChangesNote(changes []WorkflowChange) []string {
	out := []string{"**Workflow changes dropped:** the branch's changes under `" + workflowsDir +
		"` were put back to its base commit, so make them by hand"}
	quoted, used, omitted := 0, 0, 0
	for _, c := range changes {
		if c.Path == "" {
			continue
		}
		out = append(out, "- "+codeSpan(c.Path))
		for _, line := range c.Lines {
			line = workflowMarkdownLine(line)
			if quoted == maxWorkflowQuoteLines || used+len(line)+1 > maxWorkflowQuoteBytes {
				omitted++
				continue
			}
			quoted++
			used += len(line) + 1
			out = append(out, "  - "+line)
		}
	}
	if omitted > 0 {
		out = append(out, "", fmt.Sprintf("%d more lines omitted: the PR quotes at most %d lines of the dropped workflow changes", omitted, maxWorkflowQuoteLines))
	}
	return out
}

// workflowMarkdownLine renders one dropped diff line: a leading + or - stays a
// diff marker while the agent's text is escaped and shortened.
func workflowMarkdownLine(line string) string {
	line = workflowDiffLine(line)
	var out string
	if len(line) > 0 && (line[0] == '+' || line[0] == '-') {
		out = line[:1] + plainText(line[1:])
	} else {
		out = plainText(line)
	}
	return truncate(out, maxWorkflowQuoteLineBytes)
}

// maxGeneratedNamed is how many generated files a PR's notes name: a generated
// directory can hold enough to pass GitHub's limit on a body.
const maxGeneratedNamed = 50

func unplannedGeneratedNote(files []string) string {
	named := files[:min(len(files), maxGeneratedNamed)]
	spans := make([]string, len(named))
	for i, f := range named {
		spans[i] = codeSpan(f)
	}
	note := "**Generated files the plan does not name**, matched by file name only: " + strings.Join(spans, ", ")
	if more := len(files) - len(named); more > 0 {
		note += fmt.Sprintf(" and %d more", more)
	}
	return note
}

// reviewNotes is the pre-open review's findings as the notes list them: the
// fixed ones first, then the open ones under a heading per grade, highest
// first, leaving out a grade with none open.
func reviewNotes(review []ReviewFinding) []string {
	var out []string
	for _, f := range review {
		if !f.open() {
			out = append(out, reviewLine(f))
		}
	}
	for _, g := range grades {
		heading := false
		for _, f := range review {
			if !f.open() || f.Grade != g {
				continue
			}
			if !heading {
				w := g.String()
				out = append(out, "", "**"+strings.ToUpper(w[:1])+w[1:]+"**")
				heading = true
			}
			out = append(out, reviewLine(f))
		}
	}
	return out
}

// ticketReadingLines is each reading a fix round stated as the notes list it:
// the finding, the separator, then the reading.
func ticketReadingLines(review []ReviewFinding) []string {
	var out []string
	for _, f := range review {
		if f.Reading != "" {
			out = append(out, "- "+plainText(f.Finding)+" "+ticketReadingSeparator+" "+plainText(f.Reading))
		}
	}
	return out
}

// reviewLine is one finding's list item: the finding, whether it disputes the
// ticket, how the run left it and the model that reported it.
func reviewLine(f ReviewFinding) string {
	line := "- " + plainText(f.Finding)
	if strings.HasPrefix(f.Finding, ticketFindingPrefix) {
		line += " (disputes the ticket)"
	}
	line += " — " + plainText(f.Resolution)
	if f.Source != "" {
		line += " (" + codeSpan(f.Source) + ")"
	}
	return line
}

// Screenshots renders the pull request body's screenshots section: the heading
// naming the sha the shots were taken at, then one row per route with a 200px
// image per viewport, each at its raw URL on the evidence branch. A route the
// run captured at only some viewports leaves the others empty.
func Screenshots(ev Evidence, repository string) string {
	var b strings.Builder
	b.WriteString(screenshotsHeading + " — shot at `" + ev.SHA + "`\n\n")
	b.WriteString("| Route | " + strings.Join(shotWidths, " | ") + " |\n")
	b.WriteString("|" + strings.Repeat("---|", len(shotWidths)+1) + "\n")
	for _, row := range screenshotRows(ev.Files) {
		b.WriteString("| " + codeSpan(row.route))
		for _, width := range shotWidths {
			b.WriteString(" | ")
			if file, ok := row.shots[width]; ok {
				b.WriteString(screenshot(file, repository))
			} else {
				b.WriteString("—")
			}
		}
		b.WriteString(" |\n")
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// screenshotRow is one route's row of the screenshots section: the page it
// shows, and each viewport it was captured at.
type screenshotRow struct {
	route string
	shots map[string]EvidenceFile
}

// screenshotRows groups files into one row per route, ordered by route. Every
// file PlaceShots places has its own route and viewport, so no width is written
// twice.
func screenshotRows(files []EvidenceFile) []screenshotRow {
	var rows []screenshotRow
	byRoute := map[string]int{}
	for _, f := range files {
		i, ok := byRoute[f.Route]
		if !ok {
			i = len(rows)
			byRoute[f.Route] = i
			rows = append(rows, screenshotRow{route: f.Route, shots: map[string]EvidenceFile{}})
		}
		rows[i].shots[f.Width] = f
	}
	slices.SortFunc(rows, func(a, b screenshotRow) int { return strings.Compare(a.route, b.route) })
	return rows
}

// screenshot renders one image of file, shown at its URL on the evidence
// branch.
func screenshot(file EvidenceFile, repository string) string {
	return fmt.Sprintf("<img width=\"%d\" alt=\"%s\" src=\"%s\">", shotWidthPx,
		html.EscapeString(file.Route+" at "+file.Width), evidenceURL(repository, file.Path))
}

// ReplaceScreenshots replaces the body's screenshots section with section, in
// place, so a push never adds a second copy. A body with no section is refused,
// and a heading quoted inside a code fence is not the section.
func ReplaceScreenshots(body, section string) (string, error) {
	lines := strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n")
	fenced := fenceMask(lines)
	start := -1
	for i, line := range lines {
		if !fenced[i] && strings.HasPrefix(line, screenshotsHeading) {
			start = i
			break
		}
	}
	if start < 0 {
		return "", ErrNoScreenshotsSection
	}
	end := len(lines)
	for i := start + 1; i < len(lines); i++ {
		if !fenced[i] && strings.HasPrefix(lines[i], "## ") {
			end = i
			break
		}
	}
	out := make([]string, 0, len(lines)+len(section))
	out = append(out, lines[:start]...)
	out = append(out, strings.Split(section, "\n")...)
	out = append(out, "")
	out = append(out, lines[end:]...)
	return strings.Join(out, "\n"), nil
}

// AppendScreenshots is body with section after its sections: what a body written
// before the section existed gains.
func AppendScreenshots(body, section string) string {
	trimmed := strings.TrimRight(strings.ReplaceAll(body, "\r\n", "\n"), "\n")
	if trimmed == "" {
		return section + "\n"
	}
	return trimmed + "\n\n" + section + "\n"
}

// fenceMask reports which lines of a body sit in a code fence, so a heading
// quoted there is not the body's own.
func fenceMask(lines []string) []bool {
	mask := make([]bool, len(lines))
	fence := 0
	for i, line := range lines {
		ticks := leadingTicks(line)
		switch {
		case fence == 0 && ticks >= 3:
			fence, mask[i] = ticks, true
		case fence > 0:
			mask[i] = true
			if ticks >= fence {
				fence = 0
			}
		}
	}
	return mask
}

// leadingTicks counts the backticks a line opens a code fence with, after at
// most three spaces of indentation, and 0 for a line that opens none.
func leadingTicks(line string) int {
	indented := len(line) - len(strings.TrimLeft(line, " "))
	if indented > 3 {
		return 0
	}
	rest := line[indented:]
	return len(rest) - len(strings.TrimLeft(rest, "`"))
}

// supersedeReason is why the owner replaced a PR: a retry with a note, or a
// different option chosen on a decision.
func supersedeReason(retried bool) string {
	if retried {
		return "the owner retried this run with a note."
	}
	return "the owner chose a different option."
}

// guardsNote is the PR notes' report of the guards the scan reached no verdict
// for, so the owner knows which part of the diff no probe proved.
func guardsNote(n int) string {
	return fmt.Sprintf("**Guards unprobed:** %d of the guards this diff adds went untested — the scan's budget ran out before they were broken, or a probe could not run", n)
}

// secondRoundNote is the PR notes' report of the pre-open review's one extra
// fix round: the round it ran as, what that step spent and how long it took, so
// the owner prices the round from the run itself.
func secondRoundNote(c *FixRoundCost) string {
	took := (time.Duration(c.DurationMS) * time.Millisecond).Round(time.Second)
	return fmt.Sprintf("**Second fix round:** round %d cost %d input and %d output tokens over %s, inside the review stage's budget",
		c.Round, c.Tokens.Input, c.Tokens.Output, took)
}

// commentEnds reports whether line i closes the first HTML comment of its section.
func commentEnds(lines []string, i int) bool {
	if !strings.HasSuffix(strings.TrimSpace(lines[i]), "-->") {
		return false
	}
	for j := i - 1; j >= 0 && !strings.HasPrefix(lines[j], "## "); j-- {
		if strings.HasSuffix(strings.TrimSpace(lines[j]), "-->") {
			return false
		}
	}
	return true
}

// plainText renders model-written text literally: every ASCII punctuation mark
// is backslash-escaped, so it forms no image, link, heading or emphasis, and
// every @ is followed by a zero-width space, so it notifies no one.
func plainText(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r < utf8.RuneSelf && (unicode.IsPunct(r) || unicode.IsSymbol(r)) {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
		if r == '@' {
			b.WriteRune('\u200b')
		}
	}
	return b.String()
}

// codeSpan renders a build-chosen path as one inline code span, escaped so a
// newline cannot end the line, so the path cannot add a mention, link or heading.
func codeSpan(s string) string {
	q := strconv.Quote(s)
	q = q[1 : len(q)-1]
	longest, run := 0, 0
	for _, r := range q {
		if r == '`' {
			run++
			longest = max(longest, run)
		} else {
			run = 0
		}
	}
	tick := strings.Repeat("`", longest+1)
	if strings.HasPrefix(q, "`") || strings.HasSuffix(q, "`") {
		q = " " + q + " "
	}
	return tick + q + tick
}

// fence is a code fence longer than any run of backticks in s.
func fence(s string) string {
	longest, run := 0, 0
	for _, r := range s {
		if r == '`' {
			run++
			longest = max(longest, run)
		} else {
			run = 0
		}
	}
	return strings.Repeat("`", max(3, longest+1))
}

func gateRow(failedGate string, findingsOpen OpenFindings) string {
	open := ""
	if findingsOpen > 0 {
		open = fmt.Sprintf("; review findings still open: %d", findingsOpen)
	}
	switch {
	case failedGate != "":
		return "| `check` job · " + failedGate + " | the check job reports the " + failedGate +
			" gate failing, over the branch's own code: not proof" + open + " | ❌ |"
	case findingsOpen > 0:
		return fmt.Sprintf("| `check` job | the check job reports every gate passing, over the branch's own code: not proof%s | ⏳ %d |", open, findingsOpen)
	}
	return "| `check` job | the check job reports every gate passing, over the branch's own code: not proof | ✅ |"
}
