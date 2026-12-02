package fixture

import (
	"strings"
	"testing"
)

func TestNewRecordAtItsCapParses(t *testing.T) {
	if _, err := ParseRecord(""); err == nil {
		t.Fatal("ParseRecord accepted an empty record")
	}
	record := NewRecord(make([]string, maxItems+1))
	if _, err := ParseRecord(strings.Join(record.Values, ",")); err == nil {
		t.Fatal("ParseRecord accepted a record over maxItems")
	}
}
