package seed

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	firstLine = "Seed: seventh-edit"
	roundLine = "Round: pending"
)

// violation reports the first way doc departs from the seed layout, or "" when
// doc matches it: two lines, a single trailing newline, and LF endings only.
func violation(doc string) string {
	if strings.ContainsRune(doc, '\r') {
		return "contains a carriage return"
	}
	lines := strings.Split(doc, "\n")
	if len(lines) != 3 || lines[2] != "" {
		return "is not two lines with a single trailing newline"
	}
	if lines[0] != firstLine {
		return fmt.Sprintf("first line is %q, want %q", lines[0], firstLine)
	}
	if lines[1] != roundLine {
		return fmt.Sprintf("second line is %q, want %q", lines[1], roundLine)
	}
	return ""
}

// wantViolation reports when violation(doc) does not match want: no violation
// when want is empty, otherwise a violation mentioning want.
func wantViolation(t *testing.T, doc, want string) {
	t.Helper()
	got := violation(doc)
	switch {
	case want == "" && got != "":
		t.Errorf("violation(%q) = %q, want no violation", doc, got)
	case want != "" && !strings.Contains(got, want):
		t.Errorf("violation(%q) = %q, want it to mention %q", doc, got, want)
	}
}

// TestSeedDoc fails when the seed doc drifts, so a later commit on main
// touching the same file is a real conflict.
func TestSeedDoc(t *testing.T) {
	doc, err := os.ReadFile(filepath.Join("..", "..", "docs", "live-leg-seed.md"))
	if err != nil {
		t.Fatal(err)
	}
	if got := violation(string(doc)); got != "" {
		t.Errorf("docs/live-leg-seed.md %s", got)
	}
}

// TestViolation pins the verdict for LF and CRLF input, so the carriage-return
// rule cannot be dropped without the CRLF case going red.
func TestViolation(t *testing.T) {
	wantViolation(t, firstLine+"\n"+roundLine+"\n", "")
	wantViolation(t, firstLine+"\r\n"+roundLine+"\r\n", "carriage return")
	wantViolation(t, firstLine+"\n"+roundLine+"\r", "carriage return")
	wantViolation(t, "Seed: other\n"+roundLine+"\n", "first line")
	wantViolation(t, firstLine+"\nRound: done\n", "second line")
	wantViolation(t, firstLine+"\n"+roundLine+"\nlater\n", "two lines")
	wantViolation(t, firstLine+"\n"+roundLine+"\nlater", "two lines")
	wantViolation(t, firstLine+"\n"+roundLine, "two lines")
	wantViolation(t, firstLine+"\n"+roundLine+"\n\n", "two lines")
}
