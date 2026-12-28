package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

const (
	workflowsDir = ".github/workflows"
	// maxWorkflowChanges, maxWorkflowChangeLines and maxWorkflowLineBytes bound
	// what a summary carries of the workflow changes a run put back.
	maxWorkflowChanges     = 50
	maxWorkflowChangeLines = 200
	maxWorkflowLineBytes   = maxDriftLineBytes
	// maxWorkflowFileBytes bounds how much of an untracked workflow file is read
	// for its dropped lines.
	maxWorkflowFileBytes = 64 << 10
)

// WorkflowChange is one path under .github/workflows/ a run put back to its
// base, with the lines the agent's change would have added or removed.
type WorkflowChange struct {
	Path  string   `json:"path"`
	Lines []string `json:"lines,omitempty"`
}

// isWorkflowPath reports whether p is the workflows directory or a path under it.
func isWorkflowPath(p string) bool {
	return p == workflowsDir || strings.HasPrefix(p, workflowsDir+"/")
}

// workflowDiffLine is one dropped diff line from an agent: non-printable
// runes are made spaces, invalid UTF-8 replaced, and the line cut to
// maxWorkflowLineBytes.
func workflowDiffLine(line string) string {
	return capLine(workflowDisplayPath(line))
}

// workflowDisplayPath makes a workflow path or line printable for the summary
// and PR body.
func workflowDisplayPath(p string) string {
	p = strings.ToValidUTF8(p, "\uFFFD")
	return strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return ' '
		}
		return r
	}, p)
}

// workflowChanges reads every difference under .github/workflows/ from wt.Base
// to the working tree, including untracked files, as one entry per path with its
// dropped diff lines.
func workflowChanges(ctx context.Context, wt Worktree) ([]WorkflowChange, error) {
	tracked, err := wt.git(ctx, "-c", "core.quotePath=false", "--literal-pathspecs", "diff", "--no-renames",
		"--no-color", "--no-ext-diff", "--unified=0", wt.Base, "--", workflowsDir)
	if err != nil {
		return nil, err
	}
	byPath, paths := parseWorkflowDiff(string(tracked))
	untracked, err := wt.git(ctx, "--literal-pathspecs", "ls-files", "--others", "-z", "--", workflowsDir)
	if err != nil {
		return nil, err
	}
	for _, p := range splitNUL(untracked) {
		if isRepositoryEntry(p) {
			addWorkflowLines(byPath, &paths, p, []string{"(nested git repository)"})
			continue
		}
		lines, err := untrackedWorkflowLines(filepath.Join(wt.Dir, filepath.FromSlash(p)))
		if err != nil {
			return nil, err
		}
		addWorkflowLines(byPath, &paths, p, lines)
	}
	slices.Sort(paths)
	out := make([]WorkflowChange, 0, len(paths))
	for _, p := range paths {
		lines := byPath[p]
		if len(lines) > maxWorkflowChangeLines {
			lines = lines[:maxWorkflowChangeLines]
		}
		clean := make([]string, len(lines))
		for i, line := range lines {
			clean[i] = workflowDiffLine(line)
		}
		out = append(out, WorkflowChange{Path: workflowDisplayPath(p), Lines: clean})
	}
	return out, nil
}

func addWorkflowLines(byPath map[string][]string, paths *[]string, path string, lines []string) {
	if _, ok := byPath[path]; !ok {
		byPath[path] = nil
		*paths = append(*paths, path)
	}
	byPath[path] = append(byPath[path], lines...)
}

// parseWorkflowDiff reads a zero-context git diff into each path's + and - lines.
func parseWorkflowDiff(diff string) (map[string][]string, []string) {
	byPath := map[string][]string{}
	var paths []string
	oldPath, current := "", ""
	inHunk := false
	ensure := func(p string) {
		if p == "" || !isWorkflowPath(p) {
			return
		}
		addWorkflowLines(byPath, &paths, p, nil)
	}
	for _, line := range strings.Split(diff, "\n") {
		if strings.HasPrefix(line, "diff --git ") {
			oldPath, current, inHunk = "", diffGitPath(line), false
			ensure(current)
			continue
		}
		if !inHunk {
			switch {
			case strings.HasPrefix(line, "--- "):
				oldPath = parseDiffPath(strings.TrimPrefix(line, "--- "))
				ensure(oldPath)
			case strings.HasPrefix(line, "+++ "):
				p := parseDiffPath(strings.TrimPrefix(line, "+++ "))
				if p != "" {
					current = p
					ensure(p)
				} else {
					current = oldPath
				}
			case strings.HasPrefix(line, "@@"):
				inHunk = true
			case strings.HasPrefix(line, "Binary files "):
				ensure(current)
				if current != "" {
					byPath[current] = append(byPath[current], "(binary file changed)")
				}
			}
			continue
		}
		switch {
		case strings.HasPrefix(line, "+++ "), strings.HasPrefix(line, "--- "):
			// A content line whose first byte was + or - can look like a header;
			// inside a hunk it is content unless the hunk ended (there is no
			// context line in a zero-context diff, so only diff --git ends it).
			if current != "" {
				byPath[current] = append(byPath[current], line)
			}
		case strings.HasPrefix(line, "+"), strings.HasPrefix(line, "-"):
			if current != "" {
				byPath[current] = append(byPath[current], line)
			}
		}
	}
	return byPath, paths
}

// diffGitPath reads the right-hand path of a `diff --git a/... b/...` header,
// which is the only place an empty added or deleted file names its path.
func diffGitPath(line string) string {
	rest := strings.TrimPrefix(line, "diff --git ")
	if i := strings.LastIndex(rest, " b/"); i >= 0 {
		return parseDiffPath(rest[i+1:])
	}
	if i := strings.LastIndex(rest, ` "b/`); i >= 0 {
		return parseDiffPath(rest[i+1:])
	}
	return ""
}

// parseDiffPath reads a ---/+++ path, returning "" for /dev/null and stripping
// git's a/ or b/ prefix.
func parseDiffPath(raw string) string {
	raw = strings.TrimSuffix(raw, "\r")
	if raw == "/dev/null" {
		return ""
	}
	if strings.HasPrefix(raw, `"`) {
		if unquoted, err := strconv.Unquote(raw); err == nil {
			raw = unquoted
		}
	}
	for _, prefix := range []string{"a/", "b/"} {
		if strings.HasPrefix(raw, prefix) {
			return strings.TrimPrefix(raw, prefix)
		}
	}
	return raw
}

// untrackedWorkflowLines reads an added workflow file as + lines, bounded, with
// a binary file named rather than decoded.
func untrackedWorkflowLines(path string) ([]string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	switch {
	case info.Mode()&os.ModeSymlink != 0:
		target, err := os.Readlink(path)
		if err != nil {
			return nil, err
		}
		return []string{"+ (symlink to " + target + ")"}, nil
	case !info.Mode().IsRegular():
		return []string{"(not a regular file)"}, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, maxWorkflowFileBytes))
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	sniff := b[:min(len(b), binarySniffBytes)]
	if slices.Contains(sniff, 0) {
		return []string{"(binary file changed)"}, nil
	}
	text := string(b)
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.TrimSuffix(text, "\n")
	if text == "" {
		return nil, nil
	}
	lines := strings.Split(text, "\n")
	for i := range lines {
		lines[i] = "+ " + lines[i]
	}
	return lines, nil
}

// dropWorkflowChanges puts every path under .github/workflows/ back to what
// wt.Base holds, recording the dropped lines on sum, and reports whether
// anything there differed.
func dropWorkflowChanges(ctx context.Context, wt Worktree, sum *Summary) (bool, error) {
	changes, err := workflowChanges(ctx, wt)
	if err != nil {
		return false, err
	}
	if len(changes) == 0 {
		return false, nil
	}
	if err := restoreWorkflows(ctx, wt); err != nil {
		return false, err
	}
	if sum != nil {
		sum.addWorkflowChanges(changes)
	}
	return true, nil
}

// restoreWorkflows removes every current workflow path and checks out wt.Base's
// own under .github/workflows/.
func restoreWorkflows(ctx context.Context, wt Worktree) error {
	base, err := wt.git(ctx, "--literal-pathspecs", "ls-tree", "-r", "-z", "--name-only", wt.Base, "--", workflowsDir)
	if err != nil {
		return err
	}
	hasBase := len(splitNUL(base)) > 0
	if _, err := wt.git(ctx, "--literal-pathspecs", "clean", "-ffdx", "-q", "--", workflowsDir); err != nil {
		return err
	}
	if _, err := wt.git(ctx, "--literal-pathspecs", "rm", "-r", "-f", "--ignore-unmatch", "-q", "--", workflowsDir); err != nil {
		return err
	}
	if hasBase {
		if _, err := wt.git(ctx, "--literal-pathspecs", "checkout", wt.Base, "--", workflowsDir); err != nil {
			return err
		}
	}
	return nil
}

// addWorkflowChanges merges changes into sum in first-seen path order.
func (s *Summary) addWorkflowChanges(changes []WorkflowChange) {
	at := map[string]int{}
	for i, c := range s.WorkflowChanges {
		at[c.Path] = i
	}
	for _, c := range changes {
		if !repoRelative(c.Path) || !isWorkflowPath(c.Path) {
			continue
		}
		if i, ok := at[c.Path]; ok {
			lines := append(slices.Clone(s.WorkflowChanges[i].Lines), c.Lines...)
			if len(lines) > maxWorkflowChangeLines {
				lines = lines[:maxWorkflowChangeLines]
			}
			s.WorkflowChanges[i].Lines = lines
			continue
		}
		if len(s.WorkflowChanges) >= maxWorkflowChanges {
			continue
		}
		at[c.Path] = len(s.WorkflowChanges)
		lines := slices.Clone(c.Lines)
		if len(lines) > maxWorkflowChangeLines {
			lines = lines[:maxWorkflowChangeLines]
		}
		s.WorkflowChanges = append(s.WorkflowChanges, WorkflowChange{Path: c.Path, Lines: lines})
	}
}

// dropRoundWorkflows puts workflow changes back after a round and reports
// whether that leaves the run with nothing else changed.
func dropRoundWorkflows(ctx context.Context, wt Worktree, sum *Summary) (only, dropped bool, err error) {
	dropped, err = dropWorkflowChanges(ctx, wt, sum)
	if err != nil || !dropped {
		return false, dropped, err
	}
	other, err := hasNonWorkflowChanges(ctx, wt)
	if err != nil {
		return false, true, err
	}
	return !other, true, nil
}

// workflowChangeDetail describes the workflow paths a run dropped when nothing
// else changed.
func workflowChangeDetail(changes []WorkflowChange) string {
	var paths []string
	for _, c := range changes {
		if c.Path != "" && !slices.Contains(paths, c.Path) {
			paths = append(paths, c.Path)
		}
	}
	slices.Sort(paths)
	if len(paths) == 0 {
		return fmt.Sprintf("the run touched %s, which was put back to the base commit", workflowsDir)
	}
	return fmt.Sprintf("the run touched %s; the change was put back to the base commit", strings.Join(paths, ", "))
}

// workflowStop is the StopWorkflowChange stop for changes already put back.
func workflowStop(changes []WorkflowChange) error {
	return stopWith(OutcomeStopped, StopWorkflowChange, errors.New(workflowChangeDetail(changes)))
}

// workflowPathsStop is the StopWorkflowChange stop for a branch still
// differing from its base under .github/workflows/ at the commit.
func workflowPathsStop(paths []string) error {
	sorted := slices.Clone(paths)
	slices.Sort(sorted)
	return stopWith(OutcomeStopped, StopWorkflowChange,
		fmt.Errorf("the branch changes %s; .github/workflows must match its base", strings.Join(sorted, ", ")))
}

// pendingPaths is every path the branch would carry from base to its current
// working tree, without refusing a nested repository the commit will handle.
func pendingPaths(ctx context.Context, wt Worktree) ([]string, error) {
	out, err := wt.git(ctx, "status", "--porcelain=v1", "-z", "--untracked-files=all", ignoreDirtySubmodules)
	if err != nil {
		return nil, err
	}
	paths, err := ParsePorcelain(out)
	if err != nil {
		return nil, err
	}
	diff, err := wt.git(ctx, "diff", "--name-only", "--no-renames", "-z", wt.Base, "HEAD")
	if err != nil {
		return nil, err
	}
	all := append(paths, splitNUL(diff)...)
	slices.Sort(all)
	return slices.Compact(all), nil
}

// hasNonWorkflowChanges reports whether anything outside .github/workflows/
// differs from base.
func hasNonWorkflowChanges(ctx context.Context, wt Worktree) (bool, error) {
	paths, err := pendingPaths(ctx, wt)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(paths, func(p string) bool { return !isWorkflowPath(p) }), nil
}

// workflowPathsChanged lists the paths under .github/workflows/ that differ
// between two revisions.
func workflowPathsChanged(ctx context.Context, wt Worktree, from, to string) ([]string, error) {
	out, err := wt.git(ctx, "--literal-pathspecs", "diff", "--name-only", "--no-renames", "-z", from, to, "--", workflowsDir)
	if err != nil {
		return nil, err
	}
	return splitNUL(out), nil
}

// capWorkflowChanges bounds each list and line as the summary's writer and
// reader both accept, leaving sanitising to the build that captured the lines.
func capWorkflowChanges(changes []WorkflowChange) []WorkflowChange {
	if len(changes) > maxWorkflowChanges {
		changes = changes[:maxWorkflowChanges]
	}
	out := make([]WorkflowChange, len(changes))
	for i, c := range changes {
		lines := slices.Clone(c.Lines)
		if len(lines) > maxWorkflowChangeLines {
			lines = lines[:maxWorkflowChangeLines]
		}
		for j := range lines {
			lines[j] = truncate(lines[j], maxWorkflowLineBytes)
		}
		out[i] = WorkflowChange{Path: truncate(c.Path, maxPathBytes), Lines: lines}
	}
	return out
}
