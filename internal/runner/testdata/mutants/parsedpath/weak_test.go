package fixture

import "testing"

// TestNewRecordRuns is the weak test: it never parses what the writer builds.
func TestNewRecordRuns(t *testing.T) {
	record := NewRecord([]string{"a"})
	if len(record.Values) != 1 {
		t.Fatalf("NewRecord = %+v", record)
	}
}
