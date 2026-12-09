package seed

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestSeedDocFirstLine fails when the seed doc's opening line drifts, so a
// later commit on main touching the same file is a real conflict.
func TestSeedDocFirstLine(t *testing.T) {
	doc, err := os.ReadFile(filepath.Join("..", "..", "docs", "live-leg-seed.md"))
	if err != nil {
		t.Fatal(err)
	}
	if first, _, _ := strings.Cut(string(doc), "\n"); first != "Seed: seventh-edit" {
		t.Errorf("docs/live-leg-seed.md first line = %q, want %q", first, "Seed: seventh-edit")
	}
}

// TestSeedDocRoundMarker fails when the seed doc's second line is not the
// pending round marker, so a later live event has a criterion to settle.
func TestSeedDocRoundMarker(t *testing.T) {
	doc, err := os.ReadFile(filepath.Join("..", "..", "docs", "live-leg-seed.md"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(doc), "\n")
	if len(lines) != 3 || lines[2] != "" {
		t.Fatalf("docs/live-leg-seed.md = %q, want two lines and a single trailing newline", doc)
	}
	if lines[1] != "Round: pending" {
		t.Errorf("docs/live-leg-seed.md second line = %q, want %q", lines[1], "Round: pending")
	}
}
