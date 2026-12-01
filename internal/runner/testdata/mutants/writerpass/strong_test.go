package fixture

import (
	"strings"
	"testing"
)

func TestOldRecordAtItsCapParses(t *testing.T) {
	if _, err := ParseRecord(""); err == nil {
		t.Fatal("ParseRecord accepted an empty record")
	}
	_ = CappedRecord(nil)
	if got := CappedRecord([]string{"a", "b", "c"}); len(got.Values) != maxItems {
		t.Fatalf("CappedRecord = %+v, want %d values", got, maxItems)
	}
	record := OldRecord(make([]string, maxItems+1))
	if _, err := ParseRecord(strings.Join(record.Values, ",")); err == nil {
		t.Fatal("ParseRecord accepted a record over maxItems")
	}
}
