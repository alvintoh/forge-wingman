package runner

import (
	"slices"
	"strings"
)

// sqlStatement reads one statement's tokens from the front.
type sqlStatement struct {
	toks []sqlToken
	at   int
}

func (s *sqlStatement) done() bool { return s.at == len(s.toks) }

// take moves past words when they come next.
func (s *sqlStatement) take(words ...string) bool {
	left := s.toks[s.at:]
	if len(left) < len(words) || !slices.EqualFunc(left[:len(words)], words, func(t sqlToken, w string) bool { return t.text == w }) {
		return false
	}
	s.at += len(words)
	return true
}

// name moves past a table's or other object's name, with its schema.
func (s *sqlStatement) name() bool {
	for !s.done() && isSQLName(s.toks[s.at].text) {
		s.at++
		if !s.take(".") {
			return true
		}
	}
	return false
}

// isPostgresOwn reports a name with the prefix Postgres keeps for its own tables
// and schemas.
func isPostgresOwn(t sqlToken) bool {
	return strings.HasPrefix(strings.ToUpper(strings.Trim(t.text, `"`)), "PG_")
}

func isSQLName(text string) bool {
	return text[0] == '"' || isSQLWord(text[0])
}

// group moves past a parenthesised group.
func (s *sqlStatement) group() bool {
	if s.done() || s.toks[s.at].text != "(" {
		return false
	}
	for depth := 0; !s.done(); {
		switch s.toks[s.at].text {
		case "(":
			depth++
		case ")":
			depth--
		}
		s.at++
		if depth == 0 {
			return true
		}
	}
	return false
}

// adds reports whether the statement is one of the few shapes that only add
// things, or that touch no data at all.
func (s *sqlStatement) adds() bool {
	switch {
	case s.take("BEGIN"), s.take("COMMIT"):
		return s.done()
	case s.take("SET", "LOCAL"), s.take("SET"):
		return (s.take("LOCK_TIMEOUT") || s.take("STATEMENT_TIMEOUT")) && (s.take("=") || s.take("TO")) && s.at == len(s.toks)-1
	case s.take("CREATE", "TABLE"):
		_ = s.take("IF", "NOT", "EXISTS")
		if !s.name() {
			return false
		}
		from := s.at
		return s.group() && !s.callsUnknown(from) && !s.copiesTable(from) && s.done()
	case s.take("CREATE", "INDEX"), s.take("CREATE", "UNIQUE", "INDEX"):
		return s.addsIndex()
	case s.take("CREATE", "SEQUENCE"), s.take("CREATE", "TYPE"), s.take("COMMENT", "ON"):
		return !s.done()
	case s.take("ALTER", "TYPE"):
		return s.name() && s.take("ADD", "VALUE") && s.addsEnumValue()
	case s.take("INSERT", "INTO"):
		return s.addsRows()
	case s.take("ALTER", "TABLE"):
		return s.addsToTable()
	}
	return false
}

// copiesTable reports whether a new table's columns, from from to here, take in
// another table's with LIKE, whose defaults and checks may call any function.
func (s *sqlStatement) copiesTable(from int) bool {
	for i := from + 1; i < s.at; i++ {
		if before := s.toks[i-1].text; s.toks[i].text == "LIKE" && (before == "(" || before == ",") {
			return true
		}
	}
	return false
}

// addsIndex reads CREATE INDEX's name, table and method, then the rest, which runs
// on every row already there.
func (s *sqlStatement) addsIndex() bool {
	_ = s.take("CONCURRENTLY")
	_ = s.take("IF", "NOT", "EXISTS")
	if !s.take("ON") && (!s.name() || !s.take("ON")) {
		return false
	}
	_ = s.take("ONLY")
	if !s.name() || s.take("USING") && !s.name() {
		return false
	}
	from := s.at
	s.at = len(s.toks)
	return from < s.at && !s.callsUnknown(from)
}

// addsEnumValue reads the new value and where it goes among the others.
func (s *sqlStatement) addsEnumValue() bool {
	_ = s.take("IF", "NOT", "EXISTS")
	return s.text() && (s.done() || (s.take("BEFORE") || s.take("AFTER")) && s.text() && s.done())
}

// text moves past a string.
func (s *sqlStatement) text() bool {
	if s.done() || s.toks[s.at].text[0] != '\'' {
		return false
	}
	s.at++
	return true
}

// addsRows reads INSERT INTO's table, columns and VALUES, then at most an
// ON CONFLICT that does nothing. A value read by a query waits: a view it names may
// call any function. So does a row for Postgres's own tables, which can hold a
// function's code.
func (s *sqlStatement) addsRows() bool {
	table := s.at
	if !s.name() || slices.ContainsFunc(s.toks[table:s.at], isPostgresOwn) {
		return false
	}
	_ = s.group()
	from := s.at
	if !s.take("VALUES") {
		return false
	}
	for more := true; more; more = s.take(",") {
		if !s.group() {
			return false
		}
	}
	queries := func(t sqlToken) bool { return t.text == "SELECT" || t.text == "TABLE" }
	if s.callsUnknown(from) || slices.ContainsFunc(s.toks[from:s.at], queries) {
		return false
	}
	if s.take("ON", "CONFLICT") {
		from = s.at
		_ = s.group()
		return !s.callsUnknown(from) && s.take("DO", "NOTHING") && s.done()
	}
	return s.done()
}

// addsToTable reads ALTER TABLE's table, then its actions, each of which must add
// a column or a constraint or set a default. It stops at the first that does not.
// A foreign key whose later deletes or updates reach the rows already there waits.
func (s *sqlStatement) addsToTable() bool {
	_ = s.take("IF", "EXISTS")
	_ = s.take("ONLY")
	if !s.name() {
		return false
	}
	for {
		from, depth, ok := s.at, 0, s.take("ADD")
		if !ok && s.take("ALTER") {
			_ = s.take("COLUMN")
			ok = s.name() && s.take("SET", "DEFAULT")
		}
		for ; !s.done() && (depth > 0 || s.toks[s.at].text != ","); s.at++ {
			switch s.toks[s.at].text {
			case "(", "[":
				depth++
			case ")", "]":
				depth--
			case "CASCADE", "SET":
				ok = false
			}
		}
		if !ok || s.callsUnknown(from) {
			s.at = from
			return false
		}
		if !s.take(",") {
			return s.done()
		}
	}
}

// callsUnknown reports whether a name outside sqlCalls stands before a parenthesis
// between from and here. A function runs on existing rows, or once per row added,
// and may do anything.
func (s *sqlStatement) callsUnknown(from int) bool {
	for i := from + 1; i < s.at; i++ {
		if s.toks[i].text != "(" || !isSQLName(s.toks[i-1].text) {
			continue
		}
		word, before := s.toks[i-1].text, s.toks[i-2].text
		if slices.Contains(sqlCalls, word) && before != "." || slices.Contains(sqlPairs[word], before) {
			continue
		}
		name := i - 1
		for name-2 > from && s.toks[name-1].text == "." {
			name -= 2
		}
		if name == from || s.toks[name-1].text != "REFERENCES" {
			return true
		}
	}
	return false
}

// sqlCalls are the keywords, types and built-in functions that may stand before a
// parenthesis in a value, a default or a constraint. None changes any data.
var sqlCalls = strings.Fields(`
	AND ANY AS BETWEEN CHECK DEFAULT DISTINCT ELSE IN NOT NULL OR THEN UNIQUE VALUES WHEN WHERE WITH
	BIT CHAR CHARACTER DECIMAL FLOAT INTERVAL NUMERIC TIME TIMESTAMP TIMESTAMPTZ VARCHAR VECTOR
	ABS ARRAY_LENGTH BTRIM CARDINALITY CHAR_LENGTH CLOCK_TIMESTAMP COALESCE CURRENT_TIMESTAMP DATE_TRUNC
	EXTRACT GEN_RANDOM_UUID GREATEST JSONB_TYPEOF LEAST LENGTH LOWER MD5 NOW NULLIF NUM_NONNULLS NUM_NULLS OCTET_LENGTH ROUND TO_TSVECTOR TRIM UPPER UUIDV7`)

// sqlPairs are the words that are a keyword only after one of these, and may name a
// function anywhere else.
var sqlPairs = map[string][]string{
	"IDENTITY": {"AS"},
	"INCLUDE":  {")"},
	"KEY":      {"FOREIGN", "PRIMARY"},
	"VARYING":  {"BIT", "CHAR", "CHARACTER"},
}
