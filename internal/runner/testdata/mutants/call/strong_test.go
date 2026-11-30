package fixture

import "testing"

func TestBumpIncrements(t *testing.T) {
	if got := bump(&counter{}); got != 1 {
		t.Fatalf("bump = %d, want 1", got)
	}
}
