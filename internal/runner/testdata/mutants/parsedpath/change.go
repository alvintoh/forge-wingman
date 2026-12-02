package fixture

import (
	"errors"
	"strings"
)

var (
	errEmpty = errors.New("empty")
	errOver  = errors.New("over")
)

type Record struct {
	Values []string
}

// ParseRecord reaches its cap two calls on, in Record.check.
func ParseRecord(raw string) (Record, error) {
	if raw == "" {
		return Record{}, errEmpty
	}
	return decodeRecord(raw)
}

func decodeRecord(raw string) (Record, error) {
	record := Record{Values: strings.Split(raw, ",")}
	if err := record.check(); err != nil {
		return Record{}, err
	}
	return record, nil
}

// check names a constant its own declaration derives from another.
func (r Record) check() error {
	if len(r.Values) > maxValues {
		return errOver
	}
	return nil
}

func NewRecord(values []string) Record {
	return Record{Values: values}
}
