package fixture_test

import (
	"testing"

	"fixture"
)

// TestTotalRuns is the weak test: it calls from the external package but never
// with an empty slice.
func TestTotalRuns(t *testing.T) {
	_ = fixture.Total([]int{1})
}
