package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// maxMigrationBytes is the largest migration the judge reads from git.
const maxMigrationBytes = 1 << 20

// maxMigrationStatementChars bounds an offending statement named by a wait
// before truncate appends its ellipsis, in bytes.
const maxMigrationStatementChars = 200

// MigrationWait is one changed migration that waits for the owner: its path and
// the statement that removes or rewrites existing data, or why it waits.
type MigrationWait struct {
	Path      string
	Statement string
}

// MigrationChange is what a branch changes under a repository's migrations
// folder that waits for the owner: a migration that removes or rewrites existing
// data, one already on the default branch, or one that could not be read or
// judged.
type MigrationChange struct {
	Waits  []MigrationWait
	Unread bool
}

// Held reports whether the change waits for the owner.
func (c MigrationChange) Held() bool { return c.Unread || len(c.Waits) > 0 }

// MigrationFileState is what one revision has at a changed migration path.
type MigrationFileState struct {
	Exists  bool
	Mode    string
	Type    string
	Content []byte
	// Err is a failure to read the entry.
	Err error
	// ReadErr is a failure to read a regular file's content.
	ReadErr error
}

// MigrationWaitFor judges one changed migration path: onBase is its state on
// the default branch (baseErr a failure to read that branch), and branch its
// state on the pull request's head. It returns nil when the migration does not
// wait.
func MigrationWaitFor(p string, onBase MigrationFileState, baseErr error, branch MigrationFileState) *MigrationWait {
	if baseErr != nil {
		return &MigrationWait{Path: p, Statement: "could not be judged: " + baseErr.Error()}
	}
	if onBase.Exists {
		stmt := "changes a migration already on the default branch"
		if branch.Err == nil && branch.ReadErr == nil && branch.Exists && branch.Type == "blob" && branch.Mode != "120000" {
			if s, danger, err := migrationDanger(branch.Content); err == nil && danger {
				stmt = s
			}
		}
		return &MigrationWait{Path: p, Statement: stmt}
	}
	if branch.Err != nil {
		return &MigrationWait{Path: p, Statement: "could not be read from the branch"}
	}
	if !branch.Exists {
		return nil
	}
	if branch.Type != "blob" || branch.Mode == "120000" {
		return &MigrationWait{Path: p, Statement: "could not be read: not a regular file on the branch"}
	}
	if branch.ReadErr != nil {
		return &MigrationWait{Path: p, Statement: "could not be read: " + branch.ReadErr.Error()}
	}
	stmt, danger, err := migrationDanger(branch.Content)
	if err != nil {
		return &MigrationWait{Path: p, Statement: "could not be judged: " + err.Error()}
	}
	if danger {
		return &MigrationWait{Path: p, Statement: stmt}
	}
	return nil
}

// migrationPaths are the changed paths under c's migrations folder.
func (c *ChecksConfig) migrationPaths(changed []string) []string {
	if c == nil || c.Migrations == "" {
		return nil
	}
	var out []string
	for _, p := range changed {
		if (p == c.Migrations || strings.HasPrefix(p, c.Migrations+"/")) && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out
}

// MigrationPaths are the changed paths under c's migrations folder.
func (c *ChecksConfig) MigrationPaths(changed []string) []string { return c.migrationPaths(changed) }

// ChangedMigrations reads the changed files under c's migrations folder from
// repo: base is the default branch and branch the changed branch. A changed
// migration that exists in base always waits; a new one waits when its deploy
// section removes or rewrites existing data or cannot be read or judged.
func (c *ChecksConfig) ChangedMigrations(ctx context.Context, repo, base, branch string, changed []string) (MigrationChange, error) {
	paths := c.migrationPaths(changed)
	if len(paths) == 0 {
		return MigrationChange{}, nil
	}
	bin, err := exec.LookPath("git")
	if err != nil {
		return MigrationChange{Unread: true}, fmt.Errorf("finding git: %w", err)
	}
	var res MigrationChange
	for _, p := range paths {
		bMode, bType, onBase, baseErr := gitPathEntry(ctx, bin, repo, base, p)
		mMode, mType, onBranch, branchErr := gitPathEntry(ctx, bin, repo, branch, p)
		branchState := MigrationFileState{Exists: onBranch, Mode: mMode, Type: mType, Err: branchErr}
		if branchErr == nil && onBranch && mType == "blob" && mMode != "120000" {
			content, rerr := gitBlob(ctx, bin, repo, branch, p)
			if rerr != nil {
				branchState.ReadErr = rerr
			} else {
				branchState.Content = content
			}
		}
		baseState := MigrationFileState{Exists: onBase, Mode: bMode, Type: bType}
		if w := MigrationWaitFor(p, baseState, baseErr, branchState); w != nil {
			if baseErr != nil {
				res.Unread = true
			}
			res.Waits = append(res.Waits, *w)
		}
	}
	return res, nil
}

// gitPathEntry finds the git mode and type of p at rev, absent when the tree
// holds no exact entry for p.
func gitPathEntry(ctx context.Context, bin, repo, rev, p string) (mode, typ string, ok bool, err error) {
	out, err := runGit(ctx, bin, repo, nil, "--literal-pathspecs", "ls-tree", "-z", rev, "--", p)
	if err != nil {
		return "", "", false, fmt.Errorf("reading %s at %s: %s", p, rev, detail(err))
	}
	for _, rec := range splitNUL(out) {
		meta, path, found := strings.Cut(rec, "\t")
		if !found || path != p {
			continue
		}
		fields := strings.Fields(meta)
		if len(fields) >= 2 {
			return fields[0], fields[1], true, nil
		}
	}
	return "", "", false, nil
}

// gitBlob reads p at rev, refusing a file over maxMigrationBytes.
func gitBlob(ctx context.Context, bin, repo, rev, p string) ([]byte, error) {
	sizeOut, err := runGit(ctx, bin, repo, nil, "cat-file", "-s", rev+":"+p)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %s", p, detail(err))
	}
	size, err := strconv.Atoi(strings.TrimSpace(string(sizeOut)))
	if err != nil {
		return nil, fmt.Errorf("reading %s size: %w", p, err)
	}
	if size > maxMigrationBytes {
		return nil, fmt.Errorf("the file is %d bytes, over the %d-byte limit", size, maxMigrationBytes)
	}
	out, err := runGit(ctx, bin, repo, nil, "cat-file", "blob", rev+":"+p)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %s", p, detail(err))
	}
	return out, nil
}

// migrationDanger judges raw migration text: it returns the first deploy
// statement that removes or rewrites existing data, or an error when the file
// cannot be judged. A Down section is not judged.
func migrationDanger(raw []byte) (string, bool, error) {
	if !utf8.Valid(raw) {
		return "", false, errors.New("the file is not valid UTF-8")
	}
	if bytes.IndexByte(raw, 0) >= 0 {
		return "", false, errors.New("the file holds a NUL byte")
	}
	src := string(raw)
	stmts, err := migrationStatements(src)
	if err != nil {
		return "", false, err
	}
	for _, st := range stmts {
		toks, err := normalizeSQLTokens(st.tokens)
		if err != nil {
			return "", false, err
		}
		if dangerInStatement(toks) {
			return migrationStatementText(src[st.start:st.end]), true, nil
		}
	}
	return "", false, nil
}

// sqlTokenKind distinguishes a plain word or punctuation mark from a quoted
// string or number awaiting normalization.
type sqlTokenKind uint8

const (
	tokenPlain sqlTokenKind = iota
	tokenString
	tokenNumber
)

// sqlToken is one word or punctuation mark of a migration's deploy section.
type sqlToken struct {
	text string
	pos  int
	kind sqlTokenKind
}

// sqlStatement is one semicolon-terminated statement's tokens and its span in
// the source.
type sqlStatement struct {
	tokens     []sqlToken
	start, end int
}

// migrationStatements tokenizes a migration's deploy section: comments are
// stripped, quoted words are kept as tokens, keywords are uppercased, and a
// line-leading Down marker ends the statements judged once an Up marker or
// deploy content came before it. A leading stray Down marker is an ordinary
// comment, so it cannot hide a statement.
func migrationStatements(s string) ([]sqlStatement, error) {
	var stmts []sqlStatement
	var cur []sqlToken
	curStart := -1
	seenUp, seenDeploy := false, false
	add := func(t sqlToken) {
		seenDeploy = true
		if curStart < 0 {
			curStart = t.pos
		}
		cur = append(cur, t)
	}
	flush := func(end int) {
		if len(cur) > 0 && curStart >= 0 {
			stmts = append(stmts, sqlStatement{tokens: cur, start: curStart, end: end})
		}
		cur = nil
		curStart = -1
	}
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if unicode.IsSpace(r) {
			i += size
			continue
		}
		switch {
		case r == '-' && i+1 < len(s) && s[i+1] == '-':
			j := i + 2
			for j < len(s) && s[j] != '\n' && s[j] != '\r' {
				j++
			}
			if lineLeading(s, i) {
				if dir, ok := migrationMarker(s[i+2 : j]); ok {
					if dir == 'u' {
						seenUp = true
					}
					if dir == 'd' && (seenUp || seenDeploy) {
						flush(i)
						return stmts, nil
					}
				}
			}
			i = j
		case r == '/' && i+1 < len(s) && s[i+1] == '*':
			j := i + 2
			closed := false
			for j+1 < len(s) {
				if s[j] == '*' && s[j+1] == '/' {
					j += 2
					closed = true
					break
				}
				_, sz := utf8.DecodeRuneInString(s[j:])
				j += sz
			}
			if !closed {
				return nil, errors.New("unterminated block comment")
			}
			content := s[i+2 : j-2]
			executable := strings.HasPrefix(content, "!") || strings.HasPrefix(content, "M!")
			if executable {
				emitWords(s, i+2, j-2, add)
			}
			if !executable && lineLeading(s, i) {
				if dir := migrationBlockMarker(content); dir == 'u' {
					seenUp = true
				} else if dir == 'd' && (seenUp || seenDeploy) {
					flush(i)
					return stmts, nil
				}
			}
			i = j
		case r == '#':
			return nil, errors.New("'#' is a comment in MySQL and an operator in Postgres; cannot judge the file")
		case r == '\'':
			contentStart := i + 1
			j := contentStart
			closed := false
			for j < len(s) {
				if s[j] == '\\' && j+1 < len(s) {
					j += 2
					continue
				}
				if s[j] == '\'' {
					if j+1 < len(s) && s[j+1] == '\'' {
						j += 2
						continue
					}
					closed = true
					j++
					break
				}
				_, sz := utf8.DecodeRuneInString(s[j:])
				j += sz
			}
			if !closed {
				return nil, errors.New("unterminated quoted text")
			}
			add(sqlToken{text: s[contentStart : j-1], pos: i, kind: tokenString})
			i = j
		case r == '"' || r == '`':
			quote := byte(r)
			j := i + 1
			closed := false
			for j < len(s) {
				if quote == '`' && s[j] == '\\' && j+1 < len(s) {
					j += 2
					continue
				}
				if s[j] == quote {
					if j+1 < len(s) && s[j+1] == quote {
						j += 2
						continue
					}
					closed = true
					j++
					break
				}
				_, sz := utf8.DecodeRuneInString(s[j:])
				j += sz
			}
			if !closed {
				return nil, errors.New("unterminated quoted identifier")
			}
			hasWord := false
			wordSpans(s, i+1, j-1, func(string, int) { hasWord = true })
			if !hasWord {
				return nil, errors.New("quoted identifier holds no words")
			}
			add(sqlToken{text: string(quote) + strings.ToUpper(s[i+1:j-1]) + string(quote), pos: i})
			i = j
		case r == '$':
			if delim, ok := dollarQuoteDelimiter(s[i:]); ok {
				bodyStart := i + len(delim)
				k := strings.Index(s[bodyStart:], delim)
				if k < 0 {
					return nil, errors.New("unterminated dollar-quoted text")
				}
				add(sqlToken{text: s[bodyStart : bodyStart+k], pos: i, kind: tokenString})
				i = bodyStart + k + len(delim)
				continue
			}
			add(sqlToken{text: "$", pos: i})
			i += size
		case unicode.IsLetter(r) || r == '_':
			j := i + size
			for j < len(s) {
				r2, sz2 := utf8.DecodeRuneInString(s[j:])
				if unicode.IsLetter(r2) || unicode.IsDigit(r2) || r2 == '_' || r2 == '$' {
					j += sz2
					continue
				}
				break
			}
			add(sqlToken{text: strings.ToUpper(s[i:j]), pos: i})
			i = j
		case unicode.IsDigit(r):
			j := i + size
			for j < len(s) {
				r2, sz2 := utf8.DecodeRuneInString(s[j:])
				if unicode.IsDigit(r2) || r2 == '_' {
					j += sz2
					continue
				}
				break
			}
			cur = append(cur, sqlToken{text: s[i:j], pos: i, kind: tokenNumber})
			i = j
		case r == ';':
			flush(i)
			i += size
		default:
			add(sqlToken{text: string(r), pos: i})
			i += size
		}
	}
	flush(len(s))
	return stmts, nil
}

// emitWords adds each word inside an executable comment as a token, so a
// statement it runs is not hidden.
func emitWords(s string, start, end int, add func(sqlToken)) {
	wordSpans(s, start, end, func(word string, pos int) {
		add(sqlToken{text: word, pos: pos})
	})
}

// wordSpans calls fn with each uppercased word in s[start:end].
func wordSpans(s string, start, end int, fn func(word string, pos int)) {
	for i := start; i < end; {
		r, size := utf8.DecodeRuneInString(s[i:end])
		switch {
		case unicode.IsLetter(r) || r == '_':
			j := i + size
			for j < end {
				r2, sz2 := utf8.DecodeRuneInString(s[j:end])
				if unicode.IsLetter(r2) || unicode.IsDigit(r2) || r2 == '_' || r2 == '$' {
					j += sz2
					continue
				}
				break
			}
			fn(strings.ToUpper(s[i:j]), i)
			i = j
		case unicode.IsDigit(r):
			j := i + size
			for j < end {
				r2, sz2 := utf8.DecodeRuneInString(s[j:end])
				if unicode.IsDigit(r2) || r2 == '_' {
					j += sz2
					continue
				}
				break
			}
			i = j
		default:
			i += size
		}
	}
}

// normalizeSQLTokens resolves static string expressions (concatenated quoted
// text, CHR/CHAR calls and CONCAT/CONCAT_WS) into one text, then turns quoted
// text into words. Dynamic text it cannot resolve is an error so the file
// waits; numbers are dropped after CHR uses them.
func normalizeSQLTokens(toks []sqlToken) ([]sqlToken, error) {
	var folded []sqlToken
	for i := 0; i < len(toks); {
		if isStringExprStart(toks, i) {
			val, next, err := evalStringExpr(toks, i)
			if err != nil {
				return nil, err
			}
			folded = append(folded, sqlToken{text: val, pos: toks[i].pos, kind: tokenString})
			i = next
			continue
		}
		if toks[i].kind == tokenNumber {
			i++
			continue
		}
		folded = append(folded, toks[i])
		i++
	}
	for i := 0; i+1 < len(folded); i++ {
		if folded[i].text == "|" && folded[i+1].text == "|" {
			return nil, errors.New("dynamic text joined with || cannot be judged")
		}
	}
	var out []sqlToken
	for _, t := range folded {
		if t.kind == tokenString {
			wordSpans(t.text, 0, len(t.text), func(word string, pos int) {
				out = append(out, sqlToken{text: word, pos: t.pos + pos})
			})
			continue
		}
		t.kind = tokenPlain
		out = append(out, t)
	}
	return out, nil
}

// isStringExprStart reports whether toks[i] begins a static string expression.
func isStringExprStart(toks []sqlToken, i int) bool {
	if toks[i].kind == tokenString {
		return true
	}
	switch toks[i].text {
	case "CHR", "CHAR", "CONCAT", "CONCAT_WS":
		return i+1 < len(toks) && toks[i+1].text == "("
	}
	return false
}

// evalStringExpr resolves a static string expression at i, joining fragments
// with || or adjacent quoted literals, and returns the next token index.
func evalStringExpr(toks []sqlToken, i int) (string, int, error) {
	val, next, err := evalStringPrimary(toks, i)
	if err != nil {
		return "", i, err
	}
	for next < len(toks) {
		if toks[next].kind == tokenString {
			rhs, n2, err := evalStringPrimary(toks, next)
			if err != nil {
				return "", i, err
			}
			val += rhs
			next = n2
			continue
		}
		if toks[next].text == "|" && next+1 < len(toks) && toks[next+1].text == "|" {
			j := next + 2
			if j >= len(toks) || !isStringExprStart(toks, j) {
				return "", i, errors.New("dynamic text joined with || cannot be judged")
			}
			rhs, n2, err := evalStringExpr(toks, j)
			if err != nil {
				return "", i, err
			}
			val += rhs
			next = n2
			continue
		}
		break
	}
	return val, next, nil
}

// evalStringPrimary resolves one quoted literal, CHR/CHAR call or
// CONCAT/CONCAT_WS call.
func evalStringPrimary(toks []sqlToken, i int) (string, int, error) {
	t := toks[i]
	if t.kind == tokenString || t.kind == tokenNumber {
		return t.text, i + 1, nil
	}
	switch t.text {
	case "CHR", "CHAR":
		j := i + 2
		if j+1 >= len(toks) || toks[j].kind != tokenNumber || toks[j+1].text != ")" {
			return "", i, errors.New("dynamic text built with " + t.text + " cannot be judged")
		}
		n, err := strconv.Atoi(toks[j].text)
		if err != nil || n <= 0 || n > unicode.MaxRune || !utf8.ValidRune(rune(n)) {
			return "", i, errors.New("dynamic text built with " + t.text + " cannot be judged")
		}
		return string(rune(n)), j + 2, nil
	case "CONCAT", "CONCAT_WS":
		j := i + 2
		if j >= len(toks) || toks[j].text == ")" {
			return "", i, errors.New("dynamic text built with " + t.text + " cannot be judged")
		}
		var args []string
		for {
			arg, next, err := evalStringArg(toks, j)
			if err != nil {
				return "", i, err
			}
			args = append(args, arg)
			j = next
			if j >= len(toks) {
				return "", i, errors.New("dynamic text built with " + t.text + " cannot be judged")
			}
			if toks[j].text == ")" {
				j++
				break
			}
			if toks[j].text != "," {
				return "", i, errors.New("dynamic text built with " + t.text + " cannot be judged")
			}
			j++
		}
		if t.text == "CONCAT" {
			return strings.Join(args, ""), j, nil
		}
		if len(args) < 2 {
			return "", i, errors.New("dynamic text built with CONCAT_WS cannot be judged")
		}
		return strings.Join(args[1:], args[0]), j, nil
	}
	return "", i, errors.New("dynamic text cannot be judged")
}

// evalStringArg resolves one CONCAT/CONCAT_WS argument.
func evalStringArg(toks []sqlToken, i int) (string, int, error) {
	if i < len(toks) && toks[i].kind == tokenNumber {
		return toks[i].text, i + 1, nil
	}
	if i < len(toks) && isStringExprStart(toks, i) {
		return evalStringExpr(toks, i)
	}
	return "", i, errors.New("dynamic text built with CONCAT cannot be judged")
}

// expandQuoted turns each quoted identifier token into its words, so a
// statement written inside double quotes or backticks is not hidden.
func expandQuoted(toks []sqlToken) []sqlToken {
	var out []sqlToken
	for _, t := range toks {
		if len(t.text) >= 2 && (t.text[0] == '"' || t.text[0] == '`') && t.text[len(t.text)-1] == t.text[0] {
			wordSpans(t.text, 1, len(t.text)-1, func(word string, _ int) {
				out = append(out, sqlToken{text: word})
			})
			continue
		}
		out = append(out, t)
	}
	return out
}

// lineLeading reports whether only spaces or tabs stand before i on its line.
func lineLeading(s string, i int) bool {
	for j := i - 1; j >= 0; j-- {
		switch s[j] {
		case '\n', '\r':
			return true
		case ' ', '\t':
			continue
		default:
			return false
		}
	}
	return true
}

// migrationBlockMarker reports the direction of a section marker on a line of
// a block comment.
func migrationBlockMarker(content string) byte {
	var up bool
	for line := range strings.Lines(content) {
		line = strings.TrimLeft(line, " \t*")
		if dir, ok := migrationMarker(line); ok {
			if dir == 'd' {
				return 'd'
			}
			up = true
		}
	}
	if up {
		return 'u'
	}
	return 0
}

// migrationMarker reads a comment's section marker, such as "Down",
// "+goose Down", "+migrate Up" or "migrate:down".
func migrationMarker(comment string) (byte, bool) {
	var words []string
	var b strings.Builder
	flush := func() {
		if b.Len() > 0 {
			words = append(words, b.String())
			b.Reset()
		}
	}
	for _, r := range strings.ToLower(comment) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		} else {
			flush()
		}
	}
	flush()
	for len(words) > 0 && (migrationMarkerPrefix(words[0]) || allDigits(words[0])) {
		words = words[1:]
	}
	if len(words) != 1 {
		return 0, false
	}
	switch words[0] {
	case "up":
		return 'u', true
	case "down":
		return 'd', true
	}
	return 0, false
}

func migrationMarkerPrefix(w string) bool {
	switch w {
	case "goose", "migrate", "migration", "migrations", "dbmate", "atlas", "wingman", "sql", "schema":
		return true
	}
	return false
}

func allDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !unicode.IsDigit(r) {
			return false
		}
	}
	return true
}

// dollarQuoteDelimiter returns the Postgres dollar-quote delimiter s starts
// with, such as $$ or $tag$.
func dollarQuoteDelimiter(s string) (string, bool) {
	if !strings.HasPrefix(s, "$") || len(s) < 2 {
		return "", false
	}
	if s[1] == '$' {
		return "$$", true
	}
	r, sz := utf8.DecodeRuneInString(s[1:])
	if !unicode.IsLetter(r) && r != '_' {
		return "", false
	}
	j := 1 + sz
	for j < len(s) {
		r2, sz2 := utf8.DecodeRuneInString(s[j:])
		if unicode.IsLetter(r2) || unicode.IsDigit(r2) || r2 == '_' {
			j += sz2
			continue
		}
		break
	}
	if j < len(s) && s[j] == '$' {
		return s[:j+1], true
	}
	return "", false
}

func keyword(t sqlToken, want string) bool { return t.text == want }

// dangerInStatement reports whether toks is a statement that removes or
// rewrites existing data: dropping a table, column, schema or type, deleting,
// truncating or updating rows, or changing a column's type.
func dangerInStatement(toks []sqlToken) bool {
	if len(toks) == 0 {
		return false
	}
	expanded := expandQuoted(toks)
	if len(expanded) == 0 {
		return false
	}
	first := expanded[0].text
	switch first {
	case "DELETE", "TRUNCATE", "UPDATE", "REPLACE":
		return true
	}
	for i, t := range expanded {
		switch t.text {
		case "TRUNCATE":
			return true
		case "DELETE":
			if first == "WITH" || (i > 0 && expanded[i-1].text == "THEN") || deleteFrom(expanded, i) {
				return true
			}
		case "UPDATE":
			if i == 0 {
				return true
			}
			if i > 1 && expanded[i-1].text == "KEY" && expanded[i-2].text == "DUPLICATE" {
				return true
			}
			if expanded[i-1].text == "ON" || expanded[i-1].text == "FOR" || expanded[i-1].text == "KEY" {
				continue
			}
			if updateSets(expanded, i) {
				return true
			}
		case "DROP":
			if dropsDataObject(expanded, i) {
				return true
			}
		}
	}
	return alterTableDanger(toks) || alterTableDanger(expanded)
}

// deleteFrom reports whether the DELETE at i is a DELETE FROM statement.
func deleteFrom(toks []sqlToken, i int) bool {
	for j := i + 1; j < len(toks) && j <= i+4; j++ {
		switch toks[j].text {
		case "FROM":
			return true
		case "LOW_PRIORITY", "QUICK", "IGNORE":
			continue
		default:
			return false
		}
	}
	return false
}

// updateSets reports whether the UPDATE at i is followed by SET before a
// top-level comma.
func updateSets(toks []sqlToken, i int) bool {
	depth := 0
	for j := i + 1; j < len(toks); j++ {
		switch toks[j].text {
		case "(":
			depth++
		case ")":
			if depth > 0 {
				depth--
			}
		case "SET":
			if depth == 0 {
				return true
			}
		case ",":
			if depth == 0 {
				return false
			}
		}
	}
	return false
}

// dropsDataObject reports whether the DROP at i drops a table, column, schema or
// type.
func dropsDataObject(toks []sqlToken, i int) bool {
	j := i + 1
	for j < len(toks) && (keyword(toks[j], "TEMPORARY") || keyword(toks[j], "TEMP") ||
		keyword(toks[j], "UNLOGGED") || keyword(toks[j], "EXTERNAL")) {
		j++
	}
	if j >= len(toks) {
		return false
	}
	return keyword(toks[j], "TABLE") || keyword(toks[j], "COLUMN") ||
		keyword(toks[j], "SCHEMA") || keyword(toks[j], "TYPE")
}

// alterTableDanger reports whether a statement or quoted text changes a
// column's type or drops a column, including the shorthand DROP without COLUMN.
func alterTableDanger(toks []sqlToken) bool {
	for start := 0; start+1 < len(toks); start++ {
		if keyword(toks[start], "ALTER") && keyword(toks[start+1], "TABLE") && alterTableAt(toks, start) {
			return true
		}
	}
	return false
}

// alterTableAt reports whether the ALTER TABLE starting at start changes a
// column's type or drops a column.
func alterTableAt(toks []sqlToken, start int) bool {
	i := start + 2
	if i+1 < len(toks) && keyword(toks[i], "IF") && keyword(toks[i+1], "EXISTS") {
		i += 2
	}
	if i < len(toks) && keyword(toks[i], "ONLY") {
		i++
	}
	if i >= len(toks) {
		return false
	}
	i++
	for i+1 < len(toks) && toks[i].text == "." {
		i += 2
	}
	subStart, depth := i, 0
	for j := i; j <= len(toks); j++ {
		if j == len(toks) || (depth == 0 && toks[j].text == ",") {
			if subcommandDanger(toks[subStart:j]) {
				return true
			}
			subStart = j + 1
			continue
		}
		switch toks[j].text {
		case "(":
			depth++
		case ")":
			if depth > 0 {
				depth--
			}
		}
	}
	return false
}

// subcommandDanger reports whether one ALTER TABLE subcommand changes a
// column's type or drops a column.
func subcommandDanger(sub []sqlToken) bool {
	if len(sub) == 0 {
		return false
	}
	if keyword(sub[0], "MODIFY") || keyword(sub[0], "CHANGE") {
		return true
	}
	if keyword(sub[0], "ALTER") {
		k := 1
		if k < len(sub) && keyword(sub[k], "COLUMN") {
			k++
		}
		if k >= len(sub) {
			return false
		}
		k++
		if k >= len(sub) {
			return false
		}
		switch sub[k].text {
		case "TYPE":
			return true
		case "SET":
			return k+2 < len(sub) && keyword(sub[k+1], "DATA") && keyword(sub[k+2], "TYPE")
		case "DROP", "ADD", "RESET", "RESTART":
			return false
		}
		return true
	}
	if keyword(sub[0], "DROP") {
		if len(sub) < 2 {
			return false
		}
		if keyword(sub[1], "COLUMN") || keyword(sub[1], "IF") {
			return true
		}
		switch sub[1].text {
		case "CONSTRAINT", "DEFAULT", "NOT", "EXPRESSION", "IDENTITY", "TRIGGER", "POLICY", "RULE",
			"INDEX", "STATISTICS", "REPLICA", "OIDS", "INHERIT":
			return false
		}
		return true
	}
	return false
}

// migrationStatementText cleans a statement's source span for the pull request
// to name.
func migrationStatementText(raw string) string {
	cleaned := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, raw)
	return truncate(strings.Join(strings.Fields(cleaned), " "), maxMigrationStatementChars)
}
