package fixture

import "testing"

func TestBoundsAtItsEdges(t *testing.T) {
	if got := Bounds(-1, 0, 0, []int{1}); got != -1 {
		t.Fatalf("Bounds(-1, ...) = %d, want -1", got)
	}
	if got := Bounds(0, 0, 0, nil); got != -3 {
		t.Fatalf("Bounds(0, 0, 0, nil) = %d, want -3", got)
	}
	if got := Bounds(1, 2, -1, []int{1}); got != -2 {
		t.Fatalf("Bounds(1, 2, -1, [1]) = %d, want -2", got)
	}
	if got := Bounds(1, 2, 0, []int{1}); got != 4 {
		t.Fatalf("Bounds(1, 2, 0, [1]) = %d, want 4", got)
	}
}
