package fixture

import "testing"

// TestBumpRuns is the weak test: it exercises bump but never reads what the
// call inside it did, so deleting that call changes nothing it checks.
func TestBumpRuns(t *testing.T) {
	_ = bump(&counter{})
}
