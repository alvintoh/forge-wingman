package runner

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"strings"
	"unicode/utf8"
)

// migrationUp and migrationDown are goose's and dbmate's markers, down spelled as
// every version reads it. Any other spelling hides nothing: what follows is judged.
var (
	migrationUp   = regexp.MustCompile(`(?i)^--[ \t]*(\+goose|migrate:)[ \t]*up\b`)
	migrationDown = regexp.MustCompile(`^--[ \t]*(?:(\+goose) Down|(migrate:)down)[ \t]*$`)
)

// migrationUpAgain finds an Up marker below a Down one.
var migrationUpAgain = regexp.MustCompile(`(?im)^[ \t]*--.*(\+goose.*\bup\b|migrate:up)`)

// commentLineWithin finds a line inside quoted text or a block comment that a tool
// reading line by line takes for a comment or a marker of its own.
var commentLineWithin = regexp.MustCompile(`\n[ \t]*--`)

// sqlToken is a word in upper case, a quoted name or string as written, or one
// character of anything else, and where it stands in its file.
type sqlToken struct {
	text       string
	start, end int
}

// notAdditive is the first Postgres statement the migration at p runs on deploy
// that is not known to only add things, "" when there is none. It errors where
// what Postgres would run is not certain.
func notAdditive(p, src string) (string, error) {
	src = strings.ReplaceAll(src, "\r\n", "\n")
	switch {
	case !utf8.ValidString(src):
		return "", errors.New("not valid UTF-8")
	case strings.ContainsAny(src, "\r\x00"):
		return "", errors.New("holds a NUL or a lone carriage return")
	case strings.HasSuffix(p, ".down.sql") && !strings.Contains(src, "+goose") && !strings.Contains(src, "migrate:"):
		return "", nil // golang-migrate runs this file on a rollback only
	}
	// golang-migrate reads no markers, so in its files, which may end in anything
	// after .up, a Down line is a comment.
	stmts, err := deployStatements(src, !strings.Contains(path.Base(p), ".up."))
	for _, toks := range stmts {
		s := sqlStatement{toks: toks}
		if s.adds() {
			continue
		}
		first, last := toks[0].start, toks[len(toks)-1].end
		text := src[first:last]
		// A long ALTER TABLE names its table and the action that waits.
		if s.at < len(toks) && len(text) > maxMigrationWhy && toks[s.at].start-first > maxMigrationWhy/3 {
			text = truncate(text, maxMigrationWhy/3) + " " + src[toks[s.at].start:last]
		}
		return text, nil
	}
	return "", err
}

// deployStatements splits src into the statements run on deploy, up to a Down
// marker when markers is set and its own tool's Up marker came first. With an
// error it returns the statements before it.
func deployStatements(src string, markers bool) ([][]sqlToken, error) {
	var stmts [][]sqlToken
	var cur []sqlToken
	flush := func() {
		if len(cur) > 0 {
			stmts = append(stmts, cur)
		}
		cur = nil
	}
	upTool := ""
	for i := 0; i < len(src); {
		c, rest := src[i], src[i:]
		end := i + 1
		fail := func(why string) ([][]sqlToken, error) {
			return stmts, fmt.Errorf("line %d: %s", 1+strings.Count(src[:i], "\n"), why)
		}
		switch {
		case strings.IndexByte(" \t\n\f\v", c) >= 0:
		case strings.HasPrefix(rest, "--"):
			line, below, _ := strings.Cut(rest, "\n")
			end = i + len(line)
			if strings.Contains(line, "+goose") {
				// goose ends a statement at its own annotations, with no semicolon.
				flush()
				if strings.Contains(strings.ToUpper(line), "ENVSUB") {
					return fail("goose fills in environment variables")
				}
			}
			if !markers || i > 0 && src[i-1] != '\n' {
				break
			}
			if up := migrationUp.FindStringSubmatch(line); up != nil {
				if upTool != "" {
					return fail("more than one Up marker")
				}
				upTool = strings.ToLower(up[1])
			}
			if down := migrationDown.FindStringSubmatch(line); down != nil && down[1]+down[2] == upTool {
				if migrationUpAgain.MatchString(below) {
					return fail("an Up marker follows the Down marker")
				}
				flush()
				return stmts, nil
			}
		case strings.HasPrefix(rest, "/*"):
			n, err := blockComment(rest)
			if err != nil {
				return fail(err.Error())
			}
			end = i + n
		case c == ';':
			flush()
		case c == '\'' || c == '"':
			if c == '\'' && i > 0 && isSQLWord(src[i-1]) {
				return fail("a string with a prefix, such as E''")
			}
			n, err := quoted(rest)
			if err != nil {
				return fail(err.Error())
			}
			end = i + n
			cur = append(cur, sqlToken{src[i:end], i, end})
		case isSQLWord(c):
			for end < len(src) && isSQLWord(src[end]) {
				end++
			}
			cur = append(cur, sqlToken{strings.ToUpper(src[i:end]), i, end})
		case strings.IndexByte("(),.:=<>!+-*/%|&~[]?@^", c) >= 0:
			cur = append(cur, sqlToken{src[i:end], i, end})
		default:
			r, _ := utf8.DecodeRuneInString(rest)
			return fail(fmt.Sprintf("%q outside quotes", r))
		}
		i = end
	}
	flush()
	return stmts, nil
}

// blockComment is the length of the comment s starts with. Postgres nests them.
func blockComment(s string) (int, error) {
	depth := 0
	for i := 0; i+1 < len(s); i++ {
		switch s[i : i+2] {
		case "/*":
			depth++
			i++
		case "*/":
			depth--
			i++
			if depth == 0 {
				if commentLineWithin.MatchString(s[:i+1]) {
					return 0, errors.New("a line starting with -- inside a block comment")
				}
				return i + 1, nil
			}
		}
	}
	return 0, errors.New("a block comment that never ends")
}

// quoted is the length of the string or quoted name s starts with. A backslash
// before a quote ends the string or not by a database setting, so it is refused.
func quoted(s string) (int, error) {
	for i := 1; i < len(s); i++ {
		if s[i] != s[0] {
			continue
		}
		if i+1 < len(s) && s[i+1] == s[0] {
			i++
			continue
		}
		switch text := s[:i+1]; {
		case strings.Contains(text, `\'`):
			return 0, errors.New("a backslash before a quote")
		case commentLineWithin.MatchString(text):
			return 0, errors.New("a line starting with -- inside quoted text")
		}
		return i + 1, nil
	}
	return 0, errors.New("a quote that never ends")
}

func isSQLWord(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}
