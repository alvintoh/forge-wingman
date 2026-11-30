package fixture

import "testing"

// TestRetryRuns is the weak test: every value stays under the maximum, so the
// parameter never crosses it.
func TestRetryRuns(t *testing.T) {
	_ = Retry(1)
}
