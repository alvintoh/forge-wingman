package dispatcher

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/alvintoh/forge-wingman/internal/runner"
)

const tableHead = "## Verification\n\n| Check | What it proves | Result |\n|---|---|---|\n"

// TestPollReadsWhatAMergedPullRequestLeaves gives the merged pull request each
// shape of body and reads whether the poll moved its ticket, and why not.
func TestPollReadsWhatAMergedPullRequestLeaves(t *testing.T) {
	template, err := os.ReadFile("../../.github/pull_request_template.md")
	if err != nil {
		t.Fatal(err)
	}
	if hidden, _, _ := strings.Cut(string(template), "| Check |"); !strings.Contains(hidden, "❌ or ⏳") {
		t.Fatal("the template's hidden comment no longer holds both marks")
	}
	const (
		green    = "| AC1 · the widget | `TestWidget` | ✅ |\n"
		findings = "| `check` job | the check job reports every gate passing, over the branch's own code: not proof; review findings still open: 2 | ⏳ 2 |\n"
	)
	for name, tt := range map[string]struct {
		body string
		want string
	}{
		"a clean table":                          {tableHead + green, ""},
		"the template, filled":                   {string(template), ""},
		"CRLF line endings":                      {strings.ReplaceAll(tableHead+green, "\n", "\r\n"), ""},
		"a four column table":                    {"## Verification\n| Area / AC | Proven | Evidence | ✅ |\n|:--|:-:|---|--:|\n| AC1 | x | y | ✅ |\n", ""},
		"open findings on the check job":         {tableHead + green + findings, ""},
		"open findings on make check":            {tableHead + "| `make check` | the check job reports every gate passing, by the branch's own config: not proof; review findings still open: 26 | ⏳ 26 |\n", ""},
		"a mark outside the section":             {"## Summary\nRemoves the ⏳ mark.\n" + tableHead + green + "\n## Notes\n| x | ❌ |\n", ""},
		"marks and a box in a comment":           {tableHead + green + "\n<!-- - [ ] later\n\n| x | ⏳ |\n-->\n", ""},
		"marks and a box in a fence":             {tableHead + green + "\n````\n- [ ] an example\n```\n| x | ❌ |\n````\n", ""},
		"a tilde fence":                          {tableHead + green + "\n~~~md\n- [ ] an example\n```\n~~~\n", ""},
		"a ticked box":                           {tableHead + green + "\n- [x] read back\n", ""},
		"brackets that are no box":               {tableHead + green + "\nReturns `[ ]string`.\n", ""},
		"a one-line comment, then a box":         {tableHead + green + "\n<!-->\n- [ ] live\n", leftUntickedBox},
		"text after a comment closes":            {tableHead + "<!-- a\nb --> | AC1 | x | ⏳ |\n" + green, leftUnprovenRow},
		"a live row":                             {tableHead + green + "| Live: the inbox after the deploy | the deployed surface lists it | ⏳ after merge |\n", leftUnprovenRow},
		"a failed row":                           {tableHead + "| AC1 | x | ❌ |\n", leftUnprovenRow},
		"an unticked row":                        {tableHead + "| AC1 | x | [ ] |\n", leftUnprovenRow},
		"an unticked row with a note":            {tableHead + "| AC1 | x | [ ] after merge |\n", leftUnprovenRow},
		"an unticked first cell":                 {"## Verification\nDone | Check\n---|---\n[ ] | AC1\n", leftUnprovenRow},
		"a row pending in words":                 {tableHead + "| AC1 | x | **Pending** the deploy |\n", leftUnprovenRow},
		"a ticked row":                           {tableHead + "| AC1 | a pending run is listed, `[ ]string` | [x] |\n", ""},
		"a mark before the last cell":            {tableHead + "| AC1 | ⏳ | after the apply |\n", leftUnprovenRow},
		"a failing gate":                         {tableHead + "| `check` job · test | the check job reports the test gate failing, over the branch's own code: not proof; review findings still open: 2 | ❌ |\n", leftUnprovenRow},
		"a checks row failed over findings":      {tableHead + "| `check` job | the check job reports every gate passing; review findings still open: 2 | ❌ 2 |\n", leftUnprovenRow},
		"a checks row pending more":              {tableHead + "| `check` job | the check job reports every gate passing; review findings still open: 2 | ⏳ 2, live after merge |\n", leftUnprovenRow},
		"a checks row with another count":        {tableHead + "| `check` job | review findings still open: 2 | ⏳ 3 |\n", leftUnprovenRow},
		"another row naming findings":            {tableHead + "| AC2 | review findings still open: 2 | ⏳ 2 |\n", leftUnprovenRow},
		"a mark in a subsection":                 {tableHead + green + "\n### Live\n| AC2 | ⏳ |\n", leftUnprovenRow},
		"an unticked box anywhere":               {"- [ ] deploy\n\n" + tableHead + green, leftUntickedBox},
		"a numbered, quoted box":                 {tableHead + green + "\n> 1. [ ] deploy\n", leftUntickedBox},
		"no body":                                {"", leftNoTable},
		"a section with no table":                {"## Verification\n`make check` passed.\n", leftNoTable},
		"a table with no rows":                   {tableHead + "| | | |\n", leftNoTable},
		"a table in another section":             {"## Notes\n| a | b |\n|---|---|\n| c | ✅ |\n", leftNoTable},
		"a table after the section ends":         {"## Verification\nSee below.\n# Notes\n| a | b |\n|---|---|\n| c | ✅ |\n", leftNoTable},
		"a table hidden in a comment":            {"<!--\n" + tableHead + green + "-->\n", leftNoTable},
		"a table inside a fence":                 {"```\n" + tableHead + green + "```\n", leftNoTable},
		"a comment that never closes":            {tableHead + green + "\n<!-- - [ ] live\n", leftBodyUnreadable},
		"a fence that never closes":              {tableHead + green + "\n```\n- [ ] live\n``\n", leftBodyUnreadable},
		"fences nested in a list, a box between": {tableHead + green + "\n1. ```\n   x\n   ```\n- [ ] live\n2. ```\n   y\n   ```\n", leftBodyUnreadable},
		"a fence opener in a comment":            {tableHead + green + "\n<!--\n```\n-->\n- [ ] live\n", leftUntickedBox},
		"a mid-line comment past a blank":        {tableHead + green + "\ntext <!-- a\n\n- [ ] live\n-->\n", leftBodyUnreadable},
		"a comment opener in code":               {tableHead + green + "\nWrites `<!-- mark` and\n- [ ] live\n-->\n", leftUntickedBox},
		"lone CR line endings":                   {strings.ReplaceAll(tableHead+green, "\n", "\r"), ""},
		"a mark after a lone CR":                 {strings.ReplaceAll(tableHead+green+"| Live | x | ⏳ |\n", "\n", "\r"), leftUnprovenRow},
		"a heading with a mark":                  {tableHead + green + "\n### Live ⏳\n", leftUnprovenRow},
		"a mark in the next section's heading":   {tableHead + green + "\n## Later ⏳\n", ""},
		"a box in a nested list item":            {tableHead + green + "\n- - [ ] deploy\n", leftUntickedBox},
		"a box in a quoted, nested list item":    {tableHead + green + "\n- > 1. * [ ] deploy\n", leftUntickedBox},
		"a fence in a nested list item":          {tableHead + green + "\n- - ```\n- [ ] live\n- - ```\n", leftBodyUnreadable},
		"a failed row by shortcode":              {tableHead + "| AC1 | x | :x: |\n", leftUnprovenRow},
		"a pending row by shortcode":             {tableHead + "| AC1 | x | :hourglass_flowing_sand: |\n", leftUnprovenRow},
		"a checks row with a shortcode beside":   {tableHead + "| `check` job | lint :x:; review findings still open: 2 | ⏳ 2 |\n", leftUnprovenRow},
		"a comment after a stray backtick":       {tableHead + green + "\na ` b <!-- ⏳ -->\n", leftBodyUnreadable},
		"a comment after a code span":            {tableHead + green + "\n`` a ` b `` <!-- ⏳ -->\n", ""},
		"a comment opener in a double code span": {tableHead + green + "\n`` <!-- `` and\n- [ ] live\n-->\n", leftUntickedBox},
		"an escaped comment opener":              {tableHead + green + "\n\\<!-- a\n- [ ] live\n-->\n", leftBodyUnreadable},
		"an escaped comment on one line":         {tableHead + green + "| AC2 | x | \\<!-- ⏳ --> |\n", leftBodyUnreadable},
		"an indented comment":                    {tableHead + green + "\n    <!-- a\n- [ ] live\n    -->\n", leftBodyUnreadable},
		"an indented comment on one line":        {tableHead + green + "\n    <!-- ⏳ -->\n", leftBodyUnreadable},
		"a tab-indented comment on one line":     {tableHead + green + "\n\t<!-- ⏳ -->\n", leftBodyUnreadable},
		"a comment in a list item past its end":  {tableHead + green + "\n- <!-- a\n- [ ] live\n-->\n", leftBodyUnreadable},
		"a second comment past its line":         {tableHead + green + "\n<!-- a --><!-- b\n- [ ] live\n-->\n", leftBodyUnreadable},
		"a comment under a list item":            {tableHead + green + "\n- x\n  <!-- a\n- [ ] live\n-->\n", leftBodyUnreadable},
	} {
		t.Run(name, func(t *testing.T) {
			c := newClearing(t)
			c.merged().Body = tt.body
			c.poll(t, context.Background())
			if tt.want == "" {
				if c.board.state != "state-done" {
					t.Errorf("the ticket is in %s, want it done; logs %s", c.board.state, c.logs)
				}
				return
			}
			if want := "reason=" + tt.want + "\n"; len(c.board.bodies) != 0 || !strings.Contains(c.logs.String(), want) {
				t.Errorf("Linear received %d requests, logs %s, want none and %q", len(c.board.bodies), c.logs, want)
			}
		})
	}
}

// TestPollReadsTheBodyARunnerWrites builds the body the way a run's own pull
// request is, so a change to what it writes is seen here.
func TestPollReadsTheBodyARunnerWrites(t *testing.T) {
	template, err := os.ReadFile("../../.github/pull_request_template.md")
	if err != nil {
		t.Fatal(err)
	}
	ticket := runner.Ticket{ID: "FRG-1", Title: "add the widget",
		Body: "## Verification\n- [ ] an example box\n```\n| a row | ⏳ |\n```\n<!-- a comment\n"}
	for name, tt := range map[string]struct {
		failedGate string
		findings   runner.OpenFindings
		want       string
	}{
		"every gate passed":            {"", 0, "state-done"},
		"review findings left open":    {"", 29, "state-done"},
		"a gate failing with findings": {"test", 29, "state-review"},
	} {
		t.Run(name, func(t *testing.T) {
			body, err := runner.PRBody(string(template), ticket, "Adds the widget.", tt.failedGate, "https://github.com/octo/widget/actions/runs/1",
				"", false, "", nil, false, nil, false, nil, 0, nil, 0, tt.findings, nil, 0, false, "", "", nil, false, runner.ProtectedChange{}, nil)
			if err != nil {
				t.Fatal(err)
			}
			c := newClearing(t)
			c.merged().Body = body
			c.poll(t, context.Background())
			if c.board.state != tt.want {
				t.Errorf("the ticket is in %s, want %s; logs %s\n%s", c.board.state, tt.want, c.logs, body)
			}
		})
	}
}
