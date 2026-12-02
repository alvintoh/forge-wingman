package fixture

import "testing"

// TestOldRecordRuns is the weak test: it never parses what OldRecord builds, so
// the widened check reports it, while the writers that cap themselves or parse
// their output are left alone.
func TestOldRecordRuns(t *testing.T) {
	if got := OldRecord([]string{"a"}); len(got.Values) != 1 {
		t.Fatalf("OldRecord = %+v", got)
	}
	_ = CappedRecord([]string{"a", "b", "c"})
	_ = CappedRecord(nil)
	_ = ParsedRecord("a")
}
