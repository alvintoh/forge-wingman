package fixture_test

import (
	"testing"

	"fixture"
)

// TestTotalAtItsEdge builds the empty slice in a composite literal inside the
// test, which is the edge even though the call passes the name.
func TestTotalAtItsEdge(t *testing.T) {
	empty := []int{}
	if got := fixture.Total(empty); got != 0 {
		t.Fatalf("Total(empty) = %d, want 0", got)
	}
	if got := fixture.Total([]int{4}); got != 4 {
		t.Fatalf("Total([4]) = %d, want 4", got)
	}
}
