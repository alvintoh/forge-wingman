package seed

import (
	"math"
	"testing"
)

// TestPages pins the page count for a whole number of pages, a partial last
// page, and a non-positive total or size.
func TestPages(t *testing.T) {
	cases := []struct {
		total  int
		size   int
		want   int
		reason string
	}{
		{10, 5, 2, "whole pages"},
		{11, 5, 3, "partial last page counts"},
		{0, 5, 0, "empty total"},
		{-3, 5, 0, "negative total"},
		{5, 0, 0, "zero page size"},
		{5, -1, 0, "negative page size"},
	}
	for _, c := range cases {
		if got := Pages(c.total, c.size); got != c.want {
			t.Errorf("Pages(%d, %d) = %d, want %d (%s)",
				c.total, c.size, got, c.want, c.reason)
		}
	}
}

// TestPagesNoOverflow fails when a maximum total overflows the count.
func TestPagesNoOverflow(t *testing.T) {
	if got := Pages(math.MaxInt, 1); got != math.MaxInt {
		t.Errorf("Pages(MaxInt, 1) = %d, want %d", got, math.MaxInt)
	}
}
