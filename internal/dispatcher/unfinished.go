package dispatcher

import (
	"regexp"
	"strings"
)

// Why a pull request's body leaves its ticket something to check.
const (
	leftBodyUnreadable = "body-unreadable"
	leftUntickedBox    = "unticked-box"
	leftUnprovenRow    = "unproven-row"
	leftNoTable        = "no-verification-table"
)

var (
	fenceOpen = regexp.MustCompile("^ {0,3}(`{3,}[^`]*|~{3,}.*)$")
	// nestedFence matches a fence line inside a quote, a list item or a deeper
	// indent, whose end follows the container's rules rather than fenceOpen's.
	nestedFence = regexp.MustCompile("^[ \\t>]*(?:(?:[-*+]|\\d{1,9}[.)])[ \\t>]+)*(?:`{3,}[^`]*|~{3,}.*)$")
	heading     = regexp.MustCompile(`^ {0,3}(#{1,6})[ \t]+(.*?)[ \t#]*$`)
	// untickedBox matches a list item, quoted or nested or not, that opens with an
	// empty checkbox.
	untickedBox = regexp.MustCompile(`^[ \t>]*(?:(?:[-*+]|\d{1,9}[.)])[ \t>]+)+\[[ \t]\](?:[ \t]|$)`)
	// unprovenCell matches a table row with a cell that opens with an empty checkbox,
	// or whose last cell opens with the word pending.
	unprovenCell = regexp.MustCompile(`(?i)(?:^|\|)[ \t]*\[[ \t]\](?:[ \t|]|$)|\|[ \t*_]*pending\b[^|]*\|?[ \t]*$`)
	tableRule    = regexp.MustCompile(`^[ \t]*\|?[ \t]*:?-+:?[ \t]*(?:\|[ \t]*:?-+:?[ \t]*)*\|?[ \t]*$`)
	// openFindingsRow is the whole checks row a runner's pull request carries when
	// every gate passed and its review left findings open, with both counts.
	openFindingsRow = regexp.MustCompile("^\\|[ \t]*`(?:check` job|make check`)[ \t]*\\|[^|⏳❌]*review findings still open: (\\d+)[ \t]*\\|[ \t]*⏳ (\\d+)[ \t]*\\|[ \t]*$")
	// markCodes turns GitHub's shortcodes for the two marks into the marks.
	markCodes = strings.NewReplacer(":x:", "❌", ":hourglass_flowing_sand:", "⏳")
)

// leftToCheck is why a merged pull request's body still leaves something to
// check, or empty: an unticked checkbox, a line of its Verification section
// marked ⏳, ❌, unticked or pending, or no Verification table at all. The checks
// row marked ⏳ for open review findings alone leaves nothing. HTML comments and
// code fences are not read, and a body whose comments or fences do not close
// cleanly leaves something, since what it shows cannot be told.
func leftToCheck(body string) string {
	lines, ok := visibleLines(body)
	if !ok {
		return leftBodyUnreadable
	}
	level, table := 0, false
	for i, line := range lines {
		if untickedBox.MatchString(line) {
			return leftUntickedBox
		}
		if m := heading.FindStringSubmatch(line); m != nil {
			switch {
			case strings.EqualFold(m[2], "Verification"):
				level = len(m[1])
			case len(m[1]) <= level:
				level = 0
			}
		}
		if level == 0 {
			continue
		}
		marked := markCodes.Replace(line)
		if unprovenCell.MatchString(line) || strings.ContainsAny(marked, "⏳❌") && !onlyOpenFindings(marked) {
			return leftUnprovenRow
		}
		if tableRule.MatchString(line) && i > 0 && strings.Contains(lines[i-1], "|") &&
			i+1 < len(lines) && strings.Contains(lines[i+1], "|") && strings.Trim(lines[i+1], "| \t") != "" {
			table = true
		}
	}
	if !table {
		return leftNoTable
	}
	return ""
}

// onlyOpenFindings reports whether line is the checks row, marked ⏳ for the
// number of open review findings it names and for nothing else.
func onlyOpenFindings(line string) bool {
	m := openFindingsRow.FindStringSubmatch(line)
	return m != nil && m[1] == m[2]
}

// visibleLines is body's lines without its HTML comments and code fences, and
// false when what GitHub shows cannot be told: one of them never closes, a fence
// is nested in a list or a quote, or a comment's opening is in doubt.
func visibleLines(body string) ([]string, bool) {
	body = strings.ReplaceAll(strings.ReplaceAll(body, "\r\n", "\n"), "\r", "\n")
	var out []string
	fence, comment := "", false
	for _, line := range strings.Split(body, "\n") {
		if fence != "" {
			if closesFence(line, fence) {
				fence = ""
			}
			continue
		}
		if !comment && fenceOpen.MatchString(line) {
			fence = fenceRun(line)
			continue
		}
		if !comment && nestedFence.MatchString(line) {
			return nil, false
		}
		shown, rest := "", line
		for {
			if comment {
				i := strings.Index(rest, "-->")
				if i < 0 {
					rest = ""
					break
				}
				rest, comment = rest[i+len("-->"):], false
			}
			i, ok := commentStart(rest)
			if !ok {
				return nil, false
			}
			if i < 0 {
				break
			}
			opensLine := i == 0 && len(rest) == len(line)
			shown += rest[:i]
			// "<!-->" and "<!--->" are whole comments, so the closing marker may
			// share the opening one's dashes.
			rest, comment = rest[i+len("<!"):], true
			// Only a comment opening its line runs on whatever follows: any other
			// ends early at a list item, a quote or a blank line.
			if !opensLine && !strings.Contains(rest, "-->") {
				return nil, false
			}
		}
		out = append(out, shown+rest)
	}
	return out, fence == "" && !comment
}

// commentStart is where s opens an HTML comment outside its code spans, or -1,
// and false when it may not be one: escaped, indented as code, or after a run of
// backticks its line never closes.
func commentStart(s string) (int, bool) {
	stray := false
	for i := 0; i < len(s); {
		switch {
		case s[i] == '`':
			run := len(s[i:]) - len(strings.TrimLeft(s[i:], "`"))
			if n := codeSpan(s[i:], run); n > 0 {
				i += n
			} else {
				stray = true
				i += run
			}
		case strings.HasPrefix(s[i:], "<!--"):
			before := s[:i]
			indented := strings.TrimSpace(before) == "" && (len(before) > 3 || strings.Contains(before, "\t"))
			return i, !stray && !indented && !strings.HasSuffix(before, `\`)
		default:
			i++
		}
	}
	return -1, true
}

// codeSpan is the length of the code span s opens with a run of run backticks, or
// 0 when no run as long closes it.
func codeSpan(s string, run int) int {
	for i := run; i < len(s); {
		n := len(s[i:]) - len(strings.TrimLeft(s[i:], "`"))
		if n == run {
			return i + n
		}
		i += max(n, 1)
	}
	return 0
}

// fenceRun is the run of backticks or tildes a fence line opens with.
func fenceRun(line string) string {
	line = strings.TrimLeft(line, " ")
	return line[:len(line)-len(strings.TrimLeft(line, line[:1]))]
}

// closesFence reports whether line closes the fence opened with run: at least as
// many of the same character, and nothing after them.
func closesFence(line, run string) bool {
	text := strings.TrimRight(strings.TrimLeft(line, " "), " \t")
	return len(line)-len(strings.TrimLeft(line, " ")) <= 3 && len(text) >= len(run) && strings.Trim(text, run[:1]) == ""
}
