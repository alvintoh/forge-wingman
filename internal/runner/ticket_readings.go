package runner

import (
	"regexp"
	"strings"
	"unicode"
)

// ticketReadingSeparator divides a ticket-readings line's finding from the
// reading the fix round built, and the PR body's line the same way.
const ticketReadingSeparator = "=>"

// ticketReadingsInstruction is what a fix round given a ticket finding is asked
// for: the reading of the ticket closest to its text, built and then stated in a
// block the run reads back.
const ticketReadingsInstruction = "Each finding above that begins `" + ticketFindingPrefix + "` says the ticket " +
	"itself is wrong or contradicts itself. For each one, build the reading of the ticket closest to its text, " +
	"then, before the commit-message block, give a fenced code block named ticket-readings with one line per such " +
	"finding: the finding exactly as given, `" + ticketReadingSeparator + "`, then the reading you built in one " +
	"sentence:\n\n" +
	"```ticket-readings\n" + ticketFindingPrefix + " AC2 contradicts AC3 " + ticketReadingSeparator +
	" AC3's limit applies only where AC2 does not\n```"

var ticketReadingsBlock = regexp.MustCompile("(?s)```ticket-readings\\s*\\n(.*?)```")

// stateReadings sets, in findings, each ticket finding's reading from the
// last ticket-readings block of reply, the fix round's own answer. A line is
// matched to a finding by its text, its grade if any read off, so a reply that
// repeats the grade still names it; a line goes to one finding at most, the
// longest whose text it begins with, so a finding whose text begins another's
// never takes that other's reading. A finding the block leaves out, or a reply
// with no block, keeps the reading it had. It returns findings.
func stateReadings(reply string, findings []pendingFinding) []pendingFinding {
	matches := ticketReadingsBlock.FindAllStringSubmatch(reply, -1)
	if len(matches) == 0 {
		return findings
	}
	for _, line := range strings.Split(matches[len(matches)-1][1], "\n") {
		_, text := splitGrade(line)
		named := -1
		for i, f := range findings {
			if f.ticket && strings.HasPrefix(text, f.key) && (named < 0 || len(f.key) > len(findings[named].key)) {
				named = i
			}
		}
		if named < 0 {
			continue
		}
		rest := strings.TrimSpace(strings.TrimPrefix(text, findings[named].key))
		if reading, ok := strings.CutPrefix(rest, ticketReadingSeparator); ok {
			if reading = printableLine(reading); reading != "" {
				findings[named].reading = reading
			}
		}
	}
	return findings
}

// printableLine is s as one line a summary accepts: whitespace runs made one
// space and every other character the summary's printable check refuses dropped.
func printableLine(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return -1
	}, oneLine(s))
}
