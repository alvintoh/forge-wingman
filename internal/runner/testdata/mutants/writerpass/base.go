package fixture

// Record holds the values a parse accepts.
type Record struct {
	Values []string
}

// OldRecord is unchanged by the diff: the widened check reports it until an
// added test builds one at the cap and parses it.
func OldRecord(values []string) Record {
	return Record{Values: values}
}
