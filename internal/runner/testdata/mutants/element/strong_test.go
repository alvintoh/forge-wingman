package fixture

import "testing"

func TestValues(t *testing.T) {
	got := values()
	if len(got) != 2 || got[0] != 3 || got[1] != 8 {
		t.Fatalf("values = %v, want [3 8]", got)
	}
	if got := labels()["a"]; got != 1 {
		t.Fatalf("labels[a] = %d, want 1", got)
	}
}
