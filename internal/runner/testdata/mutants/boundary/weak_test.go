package fixture

import "testing"

// TestBoundsRuns is the weak test: every value stays inside the range, so no
// parameter is called at its edge.
func TestBoundsRuns(t *testing.T) {
	_ = Bounds(1, 2, 0, []int{1})
}
