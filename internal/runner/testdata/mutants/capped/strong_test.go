package fixture

import "testing"

func TestRetryAtItsEdges(t *testing.T) {
	if got := Retry(0); got != 0 {
		t.Fatalf("Retry(0) = %d, want 0", got)
	}
	if got := Retry(-1); got != -1 {
		t.Fatalf("Retry(-1) = %d, want -1", got)
	}
	if got := Retry(4); got != 3 {
		t.Fatalf("Retry(4) = %d, want 3", got)
	}
}
