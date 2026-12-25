package runner

import (
	"strconv"
	"strings"
)

// diffFile is what one file's section of a unified diff says about its path.
type diffFile struct {
	// named is the one path the `diff --git` header names for both sides.
	named string
	// moved are the sources and destinations of a rename or copy.
	moved []string
	// marked are the paths the `---` and `+++` lines name, kept for a header
	// that does not read.
	marked []string
	// unreadable is set when a marker line names a path that cannot be read.
	unreadable bool
	inHunk     bool
}

// paths are the repository paths the section touches, the most exact source
// first: a rename's two sides, then the header's path, then the marker lines.
func (f diffFile) paths() []string {
	switch {
	case len(f.moved) > 0:
		return f.moved
	case f.named != "":
		return []string{f.named}
	}
	return f.marked
}

var diffMovedPrefixes = []string{"rename from ", "rename to ", "copy from ", "copy to "}

// diffPart is one file's section of a unified diff, or the text before the
// first section, whose file is nil.
type diffPart struct {
	text string
	file *diffFile
}

// splitDiffParts splits diff at its `diff --git` headers, keeping each
// section's original text. Text before the first header is a part of its own.
func splitDiffParts(diff string) []diffPart {
	var parts []diffPart
	start := 0
	var cur *diffFile
	flush := func(end int) {
		if end > start {
			parts = append(parts, diffPart{text: diff[start:end], file: cur})
		}
	}
	for i := 0; i < len(diff); {
		end := len(diff)
		if nl := strings.IndexByte(diff[i:], '\n'); nl >= 0 {
			end = i + nl + 1
		}
		line := strings.TrimSuffix(diff[i:end], "\n")
		if rest, ok := strings.CutPrefix(line, "diff --git "); ok {
			flush(i)
			start = i
			cur = &diffFile{}
			cur.named, _ = headerPath(rest)
		} else {
			cur = parseDiffLine(cur, line)
		}
		i = end
	}
	flush(len(diff))
	return parts
}

// parseDiffLine feeds line to cur's metadata, unless it is a hunk line or a
// section has not started. Hunk lines start with a space, + or -, so a metadata
// line is only read ahead of a section's first hunk.
func parseDiffLine(cur *diffFile, line string) *diffFile {
	if cur == nil || cur.inHunk {
		return cur
	}
	switch {
	case strings.HasPrefix(line, "@@"):
		cur.inHunk = true
	case strings.HasPrefix(line, "--- "):
		cur.addMarked(strings.TrimPrefix(line, "--- "), "a/")
	case strings.HasPrefix(line, "+++ "):
		cur.addMarked(strings.TrimPrefix(line, "+++ "), "b/")
	default:
		for _, prefix := range diffMovedPrefixes {
			if p, ok := strings.CutPrefix(line, prefix); ok {
				path, ok := unquotePath(p)
				if !ok {
					cur.unreadable = true
					continue
				}
				cur.moved = append(cur.moved, path)
			}
		}
	}
	return cur
}

// diffPaths returns every repository path a unified diff touches, both sides of
// a rename or copy included. A path git quoted, for a quote, backslash, control
// character or non-ASCII byte, is returned as the real path.
func diffPaths(diff string) []string {
	var paths []string
	for _, part := range splitDiffParts(diff) {
		if part.file != nil {
			paths = append(paths, part.file.paths()...)
		}
	}
	return paths
}

// addMarked records the path a `---` or `+++` line names.
func (f *diffFile) addMarked(p, prefix string) {
	if strings.HasPrefix(p, `"`) {
		// git adds a tab after a quoted name too when the line carries a timestamp.
		p = strings.TrimRight(p, "\t")
	} else {
		// A name holding a space is followed by a tab and a timestamp or nothing.
		p, _, _ = strings.Cut(p, "\t")
	}
	path, ok := unquotePath(p)
	if !ok {
		f.unreadable = true
		return
	}
	if path == "/dev/null" {
		return
	}
	// A marker line that does not carry the side's prefix names no path, and is
	// kept rather than read as a different one.
	path, ok = strings.CutPrefix(path, prefix)
	if !ok {
		f.unreadable = true
		return
	}
	f.marked = append(f.marked, path)
}

// headerPath reads the path from the text after `diff --git `, which names the
// same path on both sides unless the file moved. A name with a space makes an
// unquoted header ambiguous, so the split taken is the one whose two sides name
// the same path.
func headerPath(rest string) (string, bool) {
	if strings.HasPrefix(rest, `"`) {
		end := quotedEnd(rest)
		if end < 0 || end+1 >= len(rest) || rest[end+1] != ' ' {
			return "", false
		}
		return samePath(rest[:end+1], rest[end+2:])
	}
	for i := 0; i < len(rest); i++ {
		if rest[i] != ' ' {
			continue
		}
		if p, ok := samePath(rest[:i], rest[i+1:]); ok {
			return p, true
		}
	}
	return "", false
}

// samePath reports the path two header halves name when it is the same: a/<p>
// and b/<p>, each possibly quoted.
func samePath(a, b string) (string, bool) {
	aPath, aOK := unquotePath(a)
	bPath, bOK := unquotePath(b)
	if !aOK || !bOK {
		return "", false
	}
	aPath, aOK = strings.CutPrefix(aPath, "a/")
	bPath, bOK = strings.CutPrefix(bPath, "b/")
	if !aOK || !bOK || aPath != bPath {
		return "", false
	}
	return aPath, true
}

// quotedEnd is the index of the quote closing the quoted name s starts with, or
// -1 when it never closes.
func quotedEnd(s string) int {
	for i := 1; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
		case '"':
			return i
		}
	}
	return -1
}

// unquotePath reads a name git wrote: a quoted one is C-style escaped, with
// non-ASCII bytes as octal escapes, and a bare one is itself. A quoted name
// must be the whole of s.
func unquotePath(s string) (string, bool) {
	if !strings.HasPrefix(s, `"`) {
		return s, s != ""
	}
	p, err := strconv.Unquote(s)
	return p, err == nil
}
