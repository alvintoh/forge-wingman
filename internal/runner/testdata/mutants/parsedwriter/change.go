package fixture

// NewRecord is the writer the diff adds: it neither names the cap nor parses
// what it builds.
func NewRecord(values []string) Record {
	return Record{Values: values}
}
