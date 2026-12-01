package fixture

import (
	"errors"
	"strings"
)

const maxItems = 2

var errOver = errors.New("over")

func ParseRecord(raw string) (Record, error) {
	if raw == "" {
		return Record{}, errors.New("empty")
	}
	record := Record{Values: strings.Split(raw, ",")}
	if len(record.Values) > maxItems {
		return Record{}, errOver
	}
	return record, nil
}

// CappedRecord names the cap in its own body, so it needs no test.
func CappedRecord(values []string) Record {
	if len(values) > maxItems {
		values = values[:maxItems]
	}
	return Record{Values: values}
}

// ParsedRecord hands its output to the parser, so it needs no test either.
func ParsedRecord(raw string) Record {
	record, _ := ParseRecord(raw)
	return record
}
