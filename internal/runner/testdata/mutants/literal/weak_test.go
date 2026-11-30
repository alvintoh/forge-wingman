package fixture

import "testing"

// TestBannerRuns is the weak test: it calls both functions but never reads the
// values they were given, so changing an argument changes nothing it checks.
func TestBannerRuns(t *testing.T) {
	_ = banner()
	_ = ratio()
}
