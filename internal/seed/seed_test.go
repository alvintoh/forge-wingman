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
