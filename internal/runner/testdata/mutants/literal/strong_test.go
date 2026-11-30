package fixture

import "testing"

func TestBanner(t *testing.T) {
	if got := banner(); got != "---" {
		t.Fatalf("banner = %q, want %q", got, "---")
	}
	if got := ratio(); got != 1.5 {
		t.Fatalf("ratio = %v, want 1.5", got)
	}
}
