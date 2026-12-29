package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
)

const (
	workflowsDir = ".github/workflows"
	// maxWorkflowChanges bounds how many dropped files a summary names.
	// maxWorkflowLines and maxWorkflowLinesBytes bound the lines it carries over
	// all of them, which is what the PR body then quotes.
	maxWorkflowChanges    = maxEditedFiles
	maxWorkflowLines      = maxDriftQuoteLines
	maxWorkflowLinesBytes = maxDriftQuoteBytes
)

// WorkflowChange is one path under .github/workflows/ a run put back to its
// base, with the diff lines dropped and how many more the caps left out.
type WorkflowChange struct {
	Path    string   `json:"path"`
	Lines   []string `json:"lines,omitempty"`
	Omitted int      `json:"omitted,omitempty"`
}

// isWorkflowPath reports whether p is the workflows directory or a path under it.
func isWorkflowPath(p string) bool {
	return p == workflowsDir || strings.HasPrefix(p, workflowsDir+"/")
}

// printableText is s with every character the summary's printable check refuses
// made a space, so a dropped line keeps its indentation.
func printableText(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return ' '
	}, strings.ToValidUTF8(s, "\uFFFD"))
}

// dropWorkflowChanges puts every path under .github/workflows/ back to what
// wt.Base holds, committed by the agent or not, and records on sum what it
// dropped. It reports whether the run has dropped a workflow change and holds no
// other, which leaves it nothing to go on with.
func dropWorkflowChanges(ctx context.Context, d BuildDeps, c BuildConfig, wt Worktree, sum *Summary) (only bool, err error) {
	changes, err := wt.workflowChanges(ctx, c.Secrets)
	if err != nil {
		return false, err
	}
	if len(changes) > 0 {
		if err := wt.restoreWorkflows(ctx); err != nil {
			return false, err
		}
		sum.addWorkflowChanges(changes)
		d.Logger.Warn("workflowChangesDropped", "count", len(changes),
			"paths", truncate(fmt.Sprintf("%q", workflowPaths(changes)), logErrorLimit))
	}
	if len(sum.WorkflowChanges) == 0 {
		return false, nil
	}
	return wt.matchesBase(ctx)
}

// matchesBase reports whether the working tree holds what the base does. It
// reads the tree itself, since the index still names a new file the review
// marked and a later round deleted.
func (w Worktree) matchesBase(ctx context.Context) (bool, error) {
	changed, err := w.git(ctx, "diff", "--name-only", "-z", "--no-renames", ignoreDirtySubmodules, w.Base)
	if err != nil || len(changed) > 0 {
		return false, err
	}
	untracked, err := w.git(ctx, "ls-files", "--others", "--exclude-standard", "-z")
	return err == nil && len(untracked) == 0, err
}

// workflowChanges is every path under .github/workflows/ whose working copy
// differs from the base, an ignored one included, with the lines that differ.
func (w Worktree) workflowChanges(ctx context.Context, secrets []string) ([]WorkflowChange, error) {
	untracked, err := w.git(ctx, "--literal-pathspecs", "ls-files", "--others", "-z", "--", workflowsDir)
	if err != nil {
		return nil, err
	}
	var changes []WorkflowChange
	var files []string
	for _, p := range splitNUL(untracked) {
		if isRepositoryEntry(p) {
			// Never staged, so git never runs inside it.
			changes = append(changes, WorkflowChange{Path: printableText(strings.TrimSuffix(p, "/")), Lines: []string{"(a nested git repository)"}})
			continue
		}
		files = append(files, p)
	}
	if len(files) > 0 {
		// Without the marker a diff omits an untracked file.
		if _, err := w.git(ctx, append([]string{"--literal-pathspecs", "add", "-N", "-f", "--"}, files...)...); err != nil {
			return nil, err
		}
	}
	changed, err := w.git(ctx, "--literal-pathspecs", "diff", "--name-only", "-z", "--no-renames", ignoreDirtySubmodules, w.Base, "--", workflowsDir)
	if err != nil {
		return nil, err
	}
	paths := splitNUL(changed)
	for _, p := range paths[:min(len(paths), maxWorkflowChanges)] {
		out, err := w.git(ctx, "--literal-pathspecs", "diff", "--unified=0", "--no-renames", "--no-color", "--no-ext-diff",
			"--no-textconv", ignoreDirtySubmodules, w.Base, "--", p)
		if err != nil {
			return nil, err
		}
		// Redacted before the lines are cut, so no cut can leave part of a secret.
		changes = append(changes, WorkflowChange{Path: printableText(p), Lines: droppedLines(redactedTail(out, len(out), secrets))})
	}
	return changes, nil
}

// droppedLines is the added and removed lines of one path's zero-context diff.
// A change with none, such as a mode or a binary file, is named instead.
func droppedLines(diff string) []string {
	var lines []string
	inHunk := false
	for _, line := range strings.Split(diff, "\n") {
		switch {
		case strings.HasPrefix(line, "diff --git "):
			// A file whose type changed has a second header, for what replaced it.
			inHunk = false
		case strings.HasPrefix(line, "@@"):
			inHunk = true
		case inHunk && (strings.HasPrefix(line, "+") || strings.HasPrefix(line, "-")):
			lines = append(lines, capLine(printableText(strings.TrimSuffix(line, "\r"))))
		}
	}
	if len(lines) == 0 {
		return []string{"(no text lines: an empty or binary file, or its mode)"}
	}
	return lines
}

// restoreWorkflows makes .github/workflows/ in the working tree and the index
// what the base holds. The directory is deleted by its own path only where
// .github is a real directory, so a link there leads the deletion nowhere else.
func (w Worktree) restoreWorkflows(ctx context.Context) error {
	info, err := os.Lstat(filepath.Join(w.Dir, ".github"))
	switch {
	case err == nil && info.IsDir():
		if err := os.RemoveAll(filepath.Join(w.Dir, workflowsDir)); err != nil {
			return err
		}
	case err != nil && !errors.Is(err, os.ErrNotExist):
		return err
	}
	if _, err := w.git(ctx, "--literal-pathspecs", "rm", "-r", "-f", "-q", "--cached", "--ignore-unmatch", "--", workflowsDir); err != nil {
		return err
	}
	held, err := w.git(ctx, "--literal-pathspecs", "ls-tree", "--name-only", "-z", w.Base, "--", workflowsDir)
	if err != nil || len(held) == 0 {
		return err
	}
	_, err = w.git(ctx, "--literal-pathspecs", "checkout", w.Base, "--", workflowsDir)
	return err
}

// foldWorkflowCommits turns the agent's own commits back into uncommitted
// changes when any of them touches .github/workflows/: every commit is pushed, so
// one the next commit undoes would still carry the change to GitHub.
func (w Worktree) foldWorkflowCommits(ctx context.Context) error {
	touching, err := w.git(ctx, "rev-list", "--full-history", "--max-count=1", w.Base+"..HEAD", "--", workflowsDir)
	if err != nil || len(touching) == 0 {
		return err
	}
	_, err = w.git(ctx, "reset", "--soft", w.Base)
	return err
}

// verifyWorkflows stops a run whose commit still differs from the base under
// .github/workflows/, whatever put the difference there.
func (w Worktree) verifyWorkflows(ctx context.Context) error {
	out, err := w.git(ctx, "diff", "--name-only", "--no-renames", "-z", w.Base, "HEAD", "--", workflowsDir)
	if err != nil {
		return stopWith(OutcomeInfraFailure, StopCommit, err)
	}
	if paths := splitNUL(out); len(paths) > 0 {
		return stopWith(OutcomeStopped, StopWorkflowChange, fmt.Errorf("the commit still changes %q", paths))
	}
	return nil
}

// workflowStop is the stop for a run whose only changes were put back.
func workflowStop(changes []WorkflowChange) error {
	return stopWith(OutcomeStopped, StopWorkflowChange,
		fmt.Errorf("the run changed only workflow files, which were put back: %q", workflowPaths(changes)))
}

func workflowPaths(changes []WorkflowChange) []string {
	paths := make([]string, len(changes))
	for i, c := range changes {
		paths[i] = c.Path
	}
	return paths
}

// addWorkflowChanges adds what one round dropped, in first-seen path order. A
// round that made the same edit again adds nothing.
func (s *Summary) addWorkflowChanges(changes []WorkflowChange) {
	for _, c := range changes {
		c.Path = truncate(c.Path, maxPathBytes)
		i := slices.IndexFunc(s.WorkflowChanges, func(have WorkflowChange) bool { return have.Path == c.Path })
		if i < 0 {
			s.WorkflowChanges = append(s.WorkflowChanges, c)
			continue
		}
		have := &s.WorkflowChanges[i]
		if len(c.Lines) == len(have.Lines)+have.Omitted && slices.Equal(c.Lines[:len(have.Lines)], have.Lines) {
			continue
		}
		have.Lines = slices.Concat(have.Lines, c.Lines)
	}
	s.WorkflowChanges = capWorkflowChanges(s.WorkflowChanges)
}

// capWorkflowChanges bounds what a summary carries of the dropped changes,
// counting on each file the lines it leaves out. The run that reports them and
// the job that reads them both apply it.
func capWorkflowChanges(changes []WorkflowChange) []WorkflowChange {
	out := slices.Clone(changes[:min(len(changes), maxWorkflowChanges)])
	lines, size := 0, 0
	for i, c := range out {
		var kept []string
		for _, line := range c.Lines {
			line = capLine(line)
			if lines == maxWorkflowLines || size+len(line)+1 > maxWorkflowLinesBytes {
				break
			}
			kept = append(kept, line)
			lines++
			size += len(line) + 1
		}
		out[i] = WorkflowChange{Path: truncate(c.Path, maxPathBytes), Lines: kept, Omitted: c.Omitted + len(c.Lines) - len(kept)}
	}
	return out
}

// omitLastWorkflowLines leaves out the lines of the last change that has any,
// counting them, and reports whether there was one.
func omitLastWorkflowLines(changes []WorkflowChange) bool {
	for i := len(changes) - 1; i >= 0; i-- {
		if n := len(changes[i].Lines); n > 0 {
			changes[i].Lines, changes[i].Omitted = nil, changes[i].Omitted+n
			return true
		}
	}
	return false
}

// validateWorkflowChanges checks the dropped changes a summary carries against
// what a run could have reported.
func validateWorkflowChanges(changes []WorkflowChange) error {
	if len(changes) > maxWorkflowChanges {
		return fmt.Errorf("%d dropped workflow changes, over %d", len(changes), maxWorkflowChanges)
	}
	for _, c := range changes {
		if !repoRelative(c.Path) || !isWorkflowPath(c.Path) || !printable(c.Path) {
			return fmt.Errorf("dropped workflow path %q is not one under %s", truncate(c.Path, logErrorLimit), workflowsDir)
		}
		if c.Omitted < 0 || int64(c.Omitted) > maxCount {
			return fmt.Errorf("%d omitted workflow lines is out of range", c.Omitted)
		}
		if slices.ContainsFunc(c.Lines, func(line string) bool { return !printable(line) }) {
			return errors.New("a dropped workflow line is not one printable line")
		}
	}
	return nil
}

// workflowChangesNote names every workflow file put back and quotes its dropped
// lines in a fence, which renders them literally and keeps the indentation YAML
// depends on.
func workflowChangesNote(changes []WorkflowChange) []string {
	notes := []string{"", "**Workflow changes dropped:** this run may not push a change under `" + workflowsDir +
		"/`, so these files are unchanged on this branch; make the edits by hand"}
	omitted := 0
	for _, c := range changes {
		notes = append(notes, "", codeSpan(c.Path))
		omitted += c.Omitted
		if len(c.Lines) > 0 {
			diff := strings.Join(c.Lines, "\n")
			notes = append(notes, "", fence(diff)+"diff", diff, fence(diff))
		}
	}
	if omitted > 0 {
		notes = append(notes, "", fmt.Sprintf("%d more lines omitted: the PR quotes at most %d dropped workflow lines", omitted, maxWorkflowLines))
	}
	return notes
}
