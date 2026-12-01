package fixture

import (
	"strings"
	"testing"
)

// TestNewRecordRuns is the weak test: it parses the writer's output, but never
// one at the cap.
func TestNewRecordRuns(t *testing.T) {
	record := NewRecord([]string{"a", "b"})
	if _, err := ParseRecord(strings.Join(record.Values, ",")); err != nil {
		t.Fatalf("ParseRecord = %v", err)
	}
}
