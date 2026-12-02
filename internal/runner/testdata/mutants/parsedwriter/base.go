package fixture

import (
	"errors"
	"strings"
)

const maxItems = 2

var errOver = errors.New("over")

type Record struct {
	Values []string
}

// ParseRecord is unchanged by the diff, so the check reads it as the parser.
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

// OldRecord is unchanged too, so the narrow check leaves it alone.
func OldRecord(values []string) Record {
	return Record{Values: values}
}
