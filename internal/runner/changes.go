package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// ErrPorcelain reports `git status --porcelain -z` output that does not parse.
var ErrPorcelain = errors.New("malformed porcelain output")

// ParsePorcelain returns every path named by `git status --porcelain=v1 -z`,
// including both sides of a rename or copy.
func ParsePorcelain(out []byte) ([]string, error) {
	var paths []string
	entries := bytes.Split(bytes.TrimSuffix(out, []byte{0}), []byte{0})
	for i := 0; i < len(entries); i++ {
		e := entries[i]
		if len(e) == 0 {
			continue
		}
		if len(e) < 4 || e[2] != ' ' {
			return nil, fmt.Errorf("%w: entry of %d bytes", ErrPorcelain, len(e))
		}
		paths = append(paths, string(e[3:]))
		if e[0] == 'R' || e[0] == 'C' || e[1] == 'R' || e[1] == 'C' {
			i++
			if i >= len(entries) {
				return nil, fmt.Errorf("%w: rename without its source", ErrPorcelain)
			}
			paths = append(paths, string(entries[i]))
		}
	}
	return paths, nil
}

// ignoreDirtySubmodules keeps git from running inside a submodule, where the
// submodule's own configuration decides what executes. It is a flag because
// .gitmodules, which the agent can write, overrides the configuration setting.
const ignoreDirtySubmodules = "--ignore-submodules=dirty"

// gitlinkMode is the mode git gives a path that is a repository of its own.
const gitlinkMode = "160000"

// deletedMode is the mode a raw diff gives a path the worktree no longer holds.
const deletedMode = "000000"

// holdsGit reports whether path holds a .git of its own.
func holdsGit(path string) bool {
	_, err := os.Lstat(filepath.Join(path, ".git"))
	return err == nil
}

// NestedRepositoryError reports git repositories the agent left inside the
// worktree. Each carries git configuration of its own, so it matches
// ErrGitTampered.
type NestedRepositoryError struct{ Paths []string }

func (e *NestedRepositoryError) Error() string {
	// The paths come last: a limit on the message cuts them, never the advice.
	return fmt.Sprintf("the change holds a nested git repository, which cannot be committed: delete it, or only its .git to keep its files; "+
		"if a test creates it, have the test use a temporary directory outside the repository. Found: %q", e.Paths)
}

// Is reports whether target is ErrGitTampered.
func (e *NestedRepositoryError) Is(target error) bool { return target == ErrGitTampered }

// isRepositoryEntry reports whether a path git lists is an untracked nested
// repository: git lists a directory only when it is one.
func isRepositoryEntry(path string) bool { return strings.HasSuffix(path, "/") }

// untrackedRepositories is every nested repository the index does not record.
func (w Worktree) untrackedRepositories(ctx context.Context) ([]string, error) {
	untracked, err := w.git(ctx, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(splitNUL(untracked), func(p string) bool { return !isRepositoryEntry(p) }), nil
}

// refuseNested fails with a *NestedRepositoryError when the change adds a git
// repository the base does not hold, an untracked one excepted when w leaves
// those out. It must pass before anything is staged: once the index records
// one, git runs inside it.
func (w Worktree) refuseNested(ctx context.Context) error {
	var nested []string
	if !w.leaveNested {
		var err error
		if nested, err = w.untrackedRepositories(ctx); err != nil {
			return err
		}
	}
	// A repository in place of a tracked file is a type change, not untracked.
	raw, err := w.git(ctx, "diff", "--raw", "-z", "--no-renames", ignoreDirtySubmodules, w.Base)
	if err != nil {
		return err
	}
	entries := splitNUL(raw)
	for i := 0; i+1 < len(entries); i += 2 {
		modes := strings.Fields(strings.TrimPrefix(entries[i], ":"))
		if len(modes) < 2 {
			return fmt.Errorf("unreadable raw diff entry %q", truncate(entries[i], logErrorLimit))
		}
		if modes[0] == gitlinkMode {
			continue
		}
		// One with no commit yet reads as the tracked file's deletion.
		if modes[1] == gitlinkMode || (modes[1] == deletedMode && holdsGit(filepath.Join(w.Dir, entries[i+1]))) {
			nested = append(nested, entries[i+1])
		}
	}
	if len(nested) > 0 {
		return &NestedRepositoryError{Paths: nested}
	}
	return nil
}

// uncommitted is every path git reports as changed and not yet committed, none
// when w's change is its commits alone. It fails when one of them is a nested
// repository, or omits an untracked one when w leaves those out.
func (w Worktree) uncommitted(ctx context.Context) ([]string, error) {
	if w.committedOnly {
		return nil, nil
	}
	if err := w.refuseNested(ctx); err != nil {
		return nil, err
	}
	out, err := w.git(ctx, "status", "--porcelain=v1", "-z", "--untracked-files=all", ignoreDirtySubmodules)
	if err != nil {
		return nil, err
	}
	paths, err := ParsePorcelain(out)
	return slices.DeleteFunc(paths, isRepositoryEntry), err
}

// PendingFiles is every file that differs from the base, committed by the agent
// or not, without committing anything.
func (w Worktree) PendingFiles(ctx context.Context) ([]string, error) {
	paths, err := w.uncommitted(ctx)
	if err != nil {
		return nil, err
	}
	diff, err := w.git(ctx, "diff", "--name-only", "--no-renames", "-z", w.Base, "HEAD")
	if err != nil {
		return nil, err
	}
	all := append(paths, splitNUL(diff)...)
	slices.Sort(all)
	return slices.Compact(all), nil
}

const (
	diffStatTimeout     = 20 * time.Second
	maxCountedFileBytes = 1 << 20
	maxCountedFiles     = 1000
	binarySniffBytes    = 8000
)

// DiffStat counts the lines the worktree adds and removes against the base,
// committed or not, without taking the index lock the agent may hold. An
// untracked file counts as added lines, read up to maxCountedFileBytes; a
// binary file counts as none, and so does a nested repository.
func (w Worktree) DiffStat(ctx context.Context) (DiffLines, error) {
	ctx, cancel := context.WithTimeout(ctx, diffStatTimeout)
	defer cancel()
	out, err := w.git(ctx, "--no-optional-locks", "diff", "--numstat", "-z", ignoreDirtySubmodules, w.Base)
	if err != nil {
		return DiffLines{}, err
	}
	lines := parseNumstat(out)
	untracked, err := w.git(ctx, "--no-optional-locks", "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return DiffLines{}, err
	}
	added, err := countUntracked(ctx, w.Dir, splitNUL(untracked), lines.Added)
	if err != nil {
		return DiffLines{}, err
	}
	lines.Added = added
	return lines, nil
}

// countUntracked adds the lines of the first maxCountedFiles paths under dir to
// total, stopping as soon as ctx is done. The sum saturates as AddTokens does,
// reading a negative total as zero, so no count can wrap it.
func countUntracked(ctx context.Context, dir string, paths []string, total int64) (int64, error) {
	for _, p := range paths[:min(len(paths), maxCountedFiles)] {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		n, err := countFileLines(filepath.Join(dir, p))
		if err != nil {
			return 0, fmt.Errorf("counting an untracked file: %w", err)
		}
		total = AddTokens(total, n)
	}
	return total, nil
}

// parseNumstat sums `git diff --numstat -z`, where a binary file's "-" counts
// as no lines and a rename's two NUL-terminated paths follow its counts. A
// negative count reads as zero and each total saturates as AddTokens does.
func parseNumstat(out []byte) DiffLines {
	var d DiffLines
	for _, e := range bytes.Split(out, []byte{0}) {
		fields := bytes.SplitN(e, []byte{'\t'}, 3)
		if len(fields) < 3 {
			continue
		}
		added, _ := strconv.ParseInt(string(fields[0]), 10, 64)
		removed, _ := strconv.ParseInt(string(fields[1]), 10, 64)
		d.Added, d.Removed = AddTokens(d.Added, added), AddTokens(d.Removed, removed)
	}
	return d
}

// countFileLines counts a regular file's lines as git would, reading at most
// maxCountedFileBytes; anything else, or a binary file, counts as none.
func countFileLines(path string) (int64, error) {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return 0, nil
		}
		return 0, err
	}
	if !info.Mode().IsRegular() {
		return 0, nil
	}
	f, err := openForCount(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ELOOP) {
			return 0, nil
		}
		return 0, err
	}
	defer func() { _ = f.Close() }()
	// The path can change between Lstat and open, so the opened file decides.
	if opened, err := f.Stat(); err != nil || !opened.Mode().IsRegular() {
		return 0, err
	}
	b, err := io.ReadAll(io.LimitReader(f, maxCountedFileBytes))
	if err != nil {
		return 0, err
	}
	if bytes.IndexByte(b[:min(len(b), binarySniffBytes)], 0) >= 0 {
		return 0, nil
	}
	n := int64(bytes.Count(b, []byte{'\n'}))
	if len(b) > 0 && b[len(b)-1] != '\n' {
		n++
	}
	return n, nil
}

// ErrSecretInBranch reports a branch whose objects contain a withheld secret.
var ErrSecretInBranch = errors.New("branch contains a secret value")

// Commit stages exactly the paths git reports as changed, commits them, and
// returns every file that differs from the base, the agent's own commits included.
func (w Worktree) Commit(ctx context.Context, message string) ([]string, error) {
	paths, err := w.uncommitted(ctx)
	if err != nil {
		return nil, err
	}
	if len(paths) > 0 {
		if err := w.stage(ctx, paths); err != nil {
			return nil, err
		}
		staged, err := w.git(ctx, "diff", "--cached", "--name-only", "-z", ignoreDirtySubmodules, "HEAD")
		if err != nil {
			return nil, err
		}
		// git commit with nothing staged prints a status, which runs git inside submodules.
		if len(staged) == 0 {
			return nil, errNothingStaged
		}
		if _, err := w.git(ctx, "commit", "--no-verify", "-m", message); err != nil {
			return nil, err
		}
	}
	diff, err := w.git(ctx, "diff", "--name-only", "--no-renames", "-z", w.Base, "HEAD")
	if err != nil {
		return nil, err
	}
	return splitNUL(diff), nil
}

// errNothingStaged reports changed paths whose staging changed nothing.
var errNothingStaged = errors.New("the changed files staged no change")

// stage adds exactly paths to the index, a deleted one included. A submodule is
// staged by update-index, because git add runs git inside it, and a path is
// literal so that a file named as a pattern matches no submodule.
func (w Worktree) stage(ctx context.Context, paths []string) error {
	index, err := w.git(ctx, "ls-files", "--stage", "-z")
	if err != nil {
		return err
	}
	links := map[string]bool{}
	for _, e := range splitNUL(index) {
		if meta, path, ok := strings.Cut(e, "\t"); ok && strings.HasPrefix(meta, gitlinkMode+" ") {
			links[path] = true
		}
	}
	var files, submodules []string
	for _, p := range paths {
		if links[p] {
			submodules = append(submodules, p)
		} else {
			files = append(files, p)
		}
	}
	if len(files) > 0 {
		if _, err := w.git(ctx, append([]string{"--literal-pathspecs", "add", "--all", "--"}, files...)...); err != nil {
			return err
		}
	}
	if len(submodules) > 0 {
		if _, err := w.git(ctx, append([]string{"update-index", "--add", "--remove", "--"}, submodules...)...); err != nil {
			return err
		}
	}
	return nil
}

// HeadCommit is the worktree's current HEAD commit, which a caller compares
// around a commit to learn whether it made one.
func (w Worktree) HeadCommit(ctx context.Context) (string, error) {
	out, err := w.git(ctx, "rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// splitNUL splits NUL-terminated git output into its non-empty entries.
func splitNUL(out []byte) []string {
	var entries []string
	for _, e := range bytes.Split(bytes.TrimSuffix(out, []byte{0}), []byte{0}) {
		if len(e) > 0 {
			entries = append(entries, string(e))
		}
	}
	return entries
}

var (
	insertionsPattern = regexp.MustCompile(`(\d+) insertions?\(\+\)`)
	deletionsPattern  = regexp.MustCompile(`(\d+) deletions?\(-\)`)
)

// DiffLines measures the branch's diff against the base.
func (w Worktree) DiffLines(ctx context.Context) (DiffLines, error) {
	out, err := w.git(ctx, "diff", "--shortstat", w.Base, "HEAD")
	if err != nil {
		return DiffLines{}, err
	}
	return parseShortstat(out), nil
}

// parseShortstat reads `git diff --shortstat`, which omits a side with no lines.
func parseShortstat(out []byte) DiffLines {
	count := func(p *regexp.Regexp) int64 {
		m := p.FindSubmatch(out)
		if m == nil {
			return 0
		}
		n, _ := strconv.ParseInt(string(m[1]), 10, 64)
		return n
	}
	return DiffLines{Added: count(insertionsPattern), Removed: count(deletionsPattern)}
}

// CheckSecret fails if any object the branch adds since the base contains secret.
func (w Worktree) CheckSecret(ctx context.Context, secret string) error {
	if secret == "" {
		return nil
	}
	list, err := w.git(ctx, "rev-list", "--objects", w.Base+".."+w.Branch)
	if err != nil {
		return err
	}
	var ids bytes.Buffer
	for _, line := range bytes.Split(list, []byte{'\n'}) {
		if id, _, _ := bytes.Cut(line, []byte{' '}); len(id) > 0 {
			ids.Write(id)
			ids.WriteByte('\n')
		}
	}
	if ids.Len() == 0 {
		return nil
	}
	objects, err := w.gitStdin(ctx, &ids, "cat-file", "--batch")
	if err != nil {
		return err
	}
	if bytes.Contains(objects, []byte(secret)) {
		return ErrSecretInBranch
	}
	return nil
}

// Dirty reports whether the worktree holds any uncommitted change, a nested
// repository included.
func (w Worktree) Dirty(ctx context.Context) (bool, error) {
	out, err := w.git(ctx, "status", "--porcelain=v1", "-z", "--untracked-files=all", ignoreDirtySubmodules)
	if err != nil {
		return false, err
	}
	return len(bytes.TrimSpace(out)) > 0, nil
}

// maxReviewDiffBytes bounds how much of the branch's diff the review prompt
// carries, since an unbounded diff would make the review call arbitrarily
// expensive.
const maxReviewDiffBytes = 200 << 10

// DiffPending returns the branch's diff against its base including the
// current working tree — staged and unstaged, but not yet committed —
// truncated to maxReviewDiffBytes. Used by the pre-PR loop's review pass
// (FR-28), which runs before PhaseCommit while HEAD has not moved yet, so a
// diff against HEAD would always be empty.
//
// A new, untracked file is marked intent-to-add first: plain `git diff`
// otherwise omits an untracked path entirely, and Commit's later `git add
// --all` stages its real content regardless of this marker.
func (w Worktree) DiffPending(ctx context.Context) (string, error) {
	if err := w.intentToAdd(ctx); err != nil {
		return "", err
	}
	out, err := w.git(ctx, "diff", ignoreDirtySubmodules, w.Base)
	if err != nil {
		return "", err
	}
	return truncate(string(out), maxReviewDiffBytes), nil
}

// PendingAddedLines is the line numbers each changed file adds, as they stand
// in that file, including the current working tree. Its keys are the files the
// diff adds lines to: a file the branch only deletes is not one.
func (w Worktree) PendingAddedLines(ctx context.Context) (map[string][]int, error) {
	if err := w.intentToAdd(ctx); err != nil {
		return nil, err
	}
	out, err := w.git(ctx, "diff", "--unified=0", "--no-color", ignoreDirtySubmodules, w.Base)
	if err != nil {
		return nil, err
	}
	return parseAddedLines(string(out)), nil
}

// intentToAdd marks every untracked file intent-to-add, so a plain `git diff`
// carries it: without the marker an untracked path is omitted entirely. It fails
// on a nested repository before marking anything.
func (w Worktree) intentToAdd(ctx context.Context) error {
	if err := w.refuseNested(ctx); err != nil {
		return err
	}
	untracked, err := w.git(ctx, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return err
	}
	paths := slices.DeleteFunc(splitNUL(untracked), isRepositoryEntry)
	if len(paths) == 0 {
		return nil
	}
	_, err = w.git(ctx, append([]string{"--literal-pathspecs", "add", "-N", "--"}, paths...)...)
	return err
}

// parseAddedLines reads a unified diff for the lines it adds to each file. A
// hunk header resets the file's new-side line counter, an added line records
// where it landed and advances it, and a context line only advances it — so a
// file with no added lines has no entry.
func parseAddedLines(diff string) map[string][]int {
	added := map[string][]int{}
	file, line := "", 0
	for _, l := range strings.Split(diff, "\n") {
		switch {
		case strings.HasPrefix(l, "+++ "):
			file, line = diffPath(l), 0
		case strings.HasPrefix(l, "@@"):
			start, ok := hunkStart(l)
			if !ok {
				file, line = "", 0
				continue
			}
			line = start
		case file == "":
		case strings.HasPrefix(l, "+"):
			added[file] = append(added[file], line)
			line++
		case strings.HasPrefix(l, "-"):
		case strings.HasPrefix(l, " "):
			line++
		}
	}
	return added
}

// diffPath is the path a `+++` line names, empty for /dev/null.
func diffPath(l string) string {
	p := strings.TrimSpace(strings.TrimPrefix(l, "+++ "))
	if p == "/dev/null" {
		return ""
	}
	return strings.TrimPrefix(p, "b/")
}

// hunkStart is the first line the hunk's new side covers, from `@@ -a,b +c,d @@`.
func hunkStart(l string) (int, bool) {
	_, after, ok := strings.Cut(l, "+")
	if !ok {
		return 0, false
	}
	end := strings.IndexAny(after, ", ")
	if end < 0 {
		return 0, false
	}
	n, err := strconv.Atoi(after[:end])
	if err != nil {
		return 0, false
	}
	return n, true
}

// Bundle writes the branch's commits since the base to a git bundle at path,
// naming them ref so the bundle carries the branch a run pushes — not the
// worktree's own fixed local branch — then verifies it.
func (w Worktree) Bundle(ctx context.Context, path, ref string) error {
	if _, err := w.git(ctx, "update-ref", "refs/heads/"+ref, w.Branch); err != nil {
		return err
	}
	if _, err := w.git(ctx, "bundle", "create", path, w.Base+".."+ref); err != nil {
		return err
	}
	_, err := w.git(ctx, "bundle", "verify", "--quiet", path)
	return err
}
