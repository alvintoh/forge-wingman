package fixture

import (
	"strings"
	"testing"
)

func TestNewRecordAtItsCapParses(t *testing.T) {
	if _, err := ParseRecord(""); err == nil {
		t.Fatal("ParseRecord accepted an empty record")
	}
	full := NewRecord(make([]string, maxValues))
	if _, err := ParseRecord(strings.Join(full.Values, ",")); err != nil {
		t.Fatalf("ParseRecord rejected a record at maxValues: %v", err)
	}
	record := NewRecord(make([]string, maxValues+1))
	if _, err := ParseRecord(strings.Join(record.Values, ",")); err == nil {
		t.Fatal("ParseRecord accepted a record over maxValues")
	}
}
