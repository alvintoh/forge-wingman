package runner

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// The limits on a checks file's protected and merge_checks lists.
const (
	maxProtectedPaths     = 50
	maxProtectedPathChars = 200
	maxMergeChecks        = 10
	maxMergeCheckChars    = 100
)

// githubDir holds the workflows, and the actions their jobs run beside the keys.
const githubDir = ".github"

// maxGitHubFilesNamed is how many files under githubDir a note names: a branch
// can change enough to pass GitHub's limit on a comment.
const maxGitHubFilesNamed = 20

// ProtectedChange is what a branch changes that waits for the owner: what
// OwnerPaths names, the migrations that wait, and Unread when the starting
// commit's protected list could not be read, which leaves only the files under
// .github/ known.
type ProtectedChange struct {
	Paths      []string
	Unread     bool
	Migrations MigrationChange
}

// Held reports whether the change waits for the owner.
func (c ProtectedChange) Held() bool {
	return c.Unread || len(c.Paths) > 0 || c.Migrations.Held()
}

// ProtectedChanged is the protected entries that changed, a list of
// repository-relative paths as git names them, touches, then the changed files
// under the migrations folder. A fix push or repair may not change a migration,
// so it cannot remove a wait. A nil config has none.
func (c *ChecksConfig) ProtectedChanged(changed []string) []string {
	paths := c.protectedChanged(changed)
	for _, p := range c.migrationPaths(changed) {
		if !slices.Contains(paths, p) {
			paths = append(paths, p)
		}
	}
	return paths
}

// protectedChanged is the protected entries that changed, without migrations.
func (c *ChecksConfig) protectedChanged(changed []string) []string {
	if c == nil {
		return nil
	}
	var touched []string
	for _, p := range c.Protected {
		if touchesPath(changed, p) {
			touched = append(touched, p)
		}
	}
	return touched
}

// OwnerPaths is what in changed makes a pull request wait for the owner's merge:
// the protected entries it touches, then each file under .github/, which waits in
// every repository, with or without a checks file. An entry under .github/ is left
// out, since the files that touch it are named themselves. Migrations are judged
// by their statements, not by this list.
func (c *ChecksConfig) OwnerPaths(changed []string) []string {
	paths := slices.DeleteFunc(c.protectedChanged(changed), inGitHubDir)
	files := slices.DeleteFunc(slices.Clone(changed), func(p string) bool { return !inGitHubDir(p) })
	slices.Sort(files)
	return append(paths, slices.Compact(files)...)
}

// inGitHubDir reports whether p is .github or under it. Any letter case counts,
// since a checkout on a case-insensitive disk puts them all in the one folder.
func inGitHubDir(p string) bool {
	first, _, _ := strings.Cut(p, "/")
	return strings.EqualFold(first, githubDir)
}

// SplitOwnerPaths parts what OwnerPaths names into the protected entries and a
// clause naming the files under .github/, empty when there are none.
func SplitOwnerPaths(paths []string) (protected []string, githubFiles string) {
	var files []string
	for _, p := range paths {
		if inGitHubDir(p) {
			files = append(files, p)
		} else {
			protected = append(protected, p)
		}
	}
	if len(files) == 0 {
		return protected, ""
	}
	named := files[:min(len(files), maxGitHubFilesNamed)]
	spans := make([]string, len(named))
	for i, f := range named {
		spans[i] = codeSpan(truncate(f, maxProtectedPathChars))
	}
	clause := "a file"
	if len(files) > 1 {
		clause = fmt.Sprintf("%d files", len(files))
	}
	clause += " under " + codeSpan(githubDir+"/") + ": " + strings.Join(spans, ", ")
	if more := len(files) - len(named); more > 0 {
		clause += fmt.Sprintf(" and %d more", more)
	}
	return protected, clause
}

// touchesPath reports whether changed holds protected, a path under it or one of
// its parents, comparing bytes as git does. Git names a parent only when a
// symlink, file or submodule stands there, which replaces everything below it.
func touchesPath(changed []string, protected string) bool {
	return slices.ContainsFunc(changed, func(p string) bool {
		return protected == "." || p == protected ||
			strings.HasPrefix(p, protected+"/") || strings.HasPrefix(protected, p+"/")
	})
}

// parseProtected reads a checks file's protected list, each entry cleaned to the
// form git names a path in, so "./infra/" is "infra".
func parseProtected(raw json.RawMessage) ([]string, error) {
	var entries []string
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, checksConfigErr("protected: %v", err)
	}
	if entries == nil {
		return nil, checksConfigErr("protected must be a list")
	}
	if len(entries) > maxProtectedPaths {
		return nil, checksConfigErr("protected holds %d entries, want at most %d", len(entries), maxProtectedPaths)
	}
	var out []string
	for i, e := range entries {
		clean, err := cleanListedPath(e, maxProtectedPathChars)
		if err != nil {
			return nil, checksConfigErr("protected[%d] %v", i, err)
		}
		if !slices.Contains(out, clean) {
			out = append(out, clean)
		}
	}
	return out, nil
}

// repeatedField is the first top-level field raw, a valid JSON object, holds
// twice, or "". Decoding keeps only the last one, so a second list would
// silently replace the first.
func repeatedField(raw []byte) string {
	dec := json.NewDecoder(bytes.NewReader(raw))
	seen := map[string]bool{}
	_, err := dec.Token()
	for err == nil && dec.More() {
		var tok json.Token
		if tok, err = dec.Token(); err != nil {
			break
		}
		k, _ := tok.(string)
		if seen[k] {
			return k
		}
		seen[k] = true
		var value json.RawMessage
		err = dec.Decode(&value)
	}
	return ""
}

// cleanListedPath validates and cleans one listed path. An entry is matched
// literally, so a backslash, a "*", a "?" or whitespace at either end is refused:
// it would most likely match nothing. A "[" is legal, since real paths hold it.
func cleanListedPath(entry string, limit int) (string, error) {
	if err := checkListed(entry, limit); err != nil {
		return "", err
	}
	if strings.TrimSpace(entry) != entry {
		return "", fmt.Errorf("%q starts or ends with whitespace", entry)
	}
	if strings.ContainsAny(entry, `\*?`) {
		return "", fmt.Errorf("%q must be a plain path with forward slashes, not a pattern", entry)
	}
	if path.IsAbs(entry) {
		return "", fmt.Errorf("%q must be relative", entry)
	}
	clean := path.Clean(entry)
	if clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("%q leaves the repository", entry)
	}
	return clean, nil
}

// parseMergeChecks reads a checks file's merge_checks list of check names.
func parseMergeChecks(raw json.RawMessage) ([]string, error) {
	var names []string
	if err := json.Unmarshal(raw, &names); err != nil {
		return nil, checksConfigErr("merge_checks: %v", err)
	}
	if len(names) < 1 || len(names) > maxMergeChecks {
		return nil, checksConfigErr("merge_checks must hold 1 to %d names, got %d", maxMergeChecks, len(names))
	}
	for i, n := range names {
		if err := checkListed(n, maxMergeCheckChars); err != nil {
			return nil, checksConfigErr("merge_checks[%d] %v", i, err)
		}
		if slices.Contains(names[:i], n) {
			return nil, checksConfigErr("merge_checks holds %q twice; every name must be unique", n)
		}
	}
	return names, nil
}

// checkListed checks one listed string's length and characters. JSON decoding
// turns bytes that are not UTF-8 into U+FFFD, which would match nothing.
func checkListed(s string, limit int) error {
	if n := utf8.RuneCountInString(s); n < 1 || n > limit {
		return fmt.Errorf("is %d characters, want 1 to %d", n, limit)
	}
	if strings.ContainsFunc(s, func(r rune) bool { return unicode.IsControl(r) || r == utf8.RuneError }) {
		return fmt.Errorf("%q holds a control character or invalid UTF-8", s)
	}
	return nil
}
