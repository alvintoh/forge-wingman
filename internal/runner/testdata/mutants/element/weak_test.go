package fixture

import "testing"

// TestValuesRun is the weak test: it builds both literals but never reads what
// they hold, so dropping an element changes nothing it checks.
func TestValuesRun(t *testing.T) {
	_ = values()
	_ = labels()
}
