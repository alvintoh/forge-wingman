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
		return s.name() && s.group() && s.done()
	case s.take("CREATE", "SCHEMA"):
		_ = s.take("IF", "NOT", "EXISTS")
		return s.name() && s.done()
	case s.take("CREATE", "INDEX"), s.take("CREATE", "UNIQUE", "INDEX"), s.take("CREATE", "SEQUENCE"),
		s.take("CREATE", "TYPE"), s.take("CREATE", "EXTENSION"), s.take("CREATE", "VIEW"), s.take("COMMENT", "ON"):
		return !s.done()
	case s.take("ALTER", "TYPE"):
		return s.name() && s.take("ADD", "VALUE")
	case s.take("INSERT", "INTO"):
		return s.addsRows()
	case s.take("ALTER", "TABLE"):
		return s.addsToTable()
	}
	return false
}

// addsRows reads INSERT INTO's table, columns and VALUES, then at most an
// ON CONFLICT that does nothing.
func (s *sqlStatement) addsRows() bool {
	if !s.name() {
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
	if s.callsUnknown(from) {
		return false
	}
	if s.take("ON", "CONFLICT") {
		_ = s.group()
		return s.take("DO", "NOTHING") && s.done()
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
		if s.toks[i].text != "(" || !isSQLName(s.toks[i-1].text) || slices.Contains(sqlCalls, s.toks[i-1].text) && s.toks[i-2].text != "." {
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
	AND ANY AS CHECK DEFAULT DISTINCT IDENTITY IN KEY NOT OR UNIQUE VALUES
	BIT CHAR CHARACTER DECIMAL INTERVAL NUMERIC TIME TIMESTAMP TIMESTAMPTZ VARCHAR VARYING VECTOR
	ABS BTRIM CARDINALITY CHAR_LENGTH COALESCE CURRENT_TIMESTAMP GEN_RANDOM_UUID GREATEST JSONB_TYPEOF
	LEAST LENGTH LOWER NOW NULLIF NUM_NONNULLS NUM_NULLS OCTET_LENGTH ROUND TRIM UPPER`)
