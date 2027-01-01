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
	maxWorkflowChanges    = 20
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
// wt.Base holds, committed by the agent or not, except an edit wt.heldWorkflows
// lets the build keep, and records on sum what it dropped. It reports whether the
// run has dropped a workflow change and holds no other, which leaves it nothing to
// go on with.
func dropWorkflowChanges(ctx context.Context, d BuildDeps, c BuildConfig, wt Worktree, sum *Summary) (only bool, err error) {
	changes, kept, err := wt.workflowChanges(ctx, c.Secrets)
	if err != nil {
		return false, err
	}
	if len(changes) > 0 {
		if err := wt.restoreWorkflows(ctx, kept); err != nil {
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
// differs from the base, an ignored one included, with the lines that differ. An
// edit the build may keep is in kept instead.
func (w Worktree) workflowChanges(ctx context.Context, secrets []string) (changes []WorkflowChange, kept []string, err error) {
	untracked, err := w.git(ctx, "--literal-pathspecs", "ls-files", "--others", "-z", "--", workflowsDir)
	if err != nil {
		return nil, nil, err
	}
	var files []string
	for _, p := range splitNUL(untracked) {
		if isRepositoryEntry(p) {
			// Never staged, so git never runs inside it.
			changes = append(changes, WorkflowChange{Path: droppedPath(strings.TrimSuffix(p, "/"), secrets), Lines: []string{"(a nested git repository)"}})
			continue
		}
		files = append(files, p)
	}
	if len(files) > 0 {
		// Without the marker a diff omits an untracked file.
		if _, err := w.git(ctx, append([]string{"--literal-pathspecs", "add", "-N", "-f", "--"}, files...)...); err != nil {
			return nil, nil, err
		}
	}
	changed, err := w.git(ctx, "--literal-pathspecs", "diff", "--raw", "-z", "--no-renames", ignoreDirtySubmodules, w.Base, "--", workflowsDir)
	if err != nil {
		return nil, nil, err
	}
	edits, err := parseWorkflowEdits(changed)
	if err != nil {
		return nil, nil, err
	}
	var paths []string
	for _, e := range edits {
		if e.allowed(w.heldWorkflows) && w.fileOrGone(e.path) {
			kept = append(kept, e.path)
		} else {
			paths = append(paths, e.path)
		}
	}
	for i, p := range paths {
		change := WorkflowChange{Path: droppedPath(p, secrets)}
		if i >= maxWorkflowChanges {
			// Past what a summary names, so it is only counted there.
			changes = append(changes, change)
			continue
		}
		if info, err := os.Lstat(filepath.Join(w.Dir, filepath.FromSlash(p))); err == nil && info.Mode()&(os.ModeNamedPipe|os.ModeSocket|os.ModeDevice) != 0 {
			// Git refuses to diff one.
			change.Lines = []string{"(a pipe, socket or device in place of the file)"}
			changes = append(changes, change)
			continue
		}
		// --text: an attribute the run added would otherwise make the file binary and hide its lines.
		out, err := w.git(ctx, "--literal-pathspecs", "diff", "--text", "--unified=0", "--no-renames", "--no-color", "--no-ext-diff",
			"--no-textconv", ignoreDirtySubmodules, w.Base, "--", p)
		if err != nil {
			return nil, nil, err
		}
		// Redacted before the lines are cut, so no cut can leave part of a secret.
		change.Lines = droppedLines(redactedTail(out, len(out), secrets))
		changes = append(changes, change)
	}
	return changes, kept, nil
}

// fileOrGone reports whether p is a regular file in the working tree or absent from
// it: git names a file a folder or a pipe replaced as deleted or changed.
func (w Worktree) fileOrGone(p string) bool {
	info, err := os.Lstat(filepath.Join(w.Dir, filepath.FromSlash(p)))
	return errors.Is(err, os.ErrNotExist) || err == nil && info.Mode().IsRegular()
}

// droppedPath is p, a path isWorkflowPath accepts, as a summary may carry it: a
// file's name can hold a secret or a control character as its lines can.
func droppedPath(p string, secrets []string) string {
	name := []byte(strings.TrimPrefix(p, workflowsDir))
	return workflowsDir + printableText(redactedTail(name, len(name), secrets))
}

// droppedLines is the added and removed lines of one path's zero-context diff.
// A change with none, such as a mode, is named instead.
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
		return []string{"(no lines: an empty file, or its mode)"}
	}
	return lines
}

// restoreWorkflows makes .github/workflows/ in the working tree and the index
// what the base holds, then makes the edits of kept again. Where .github or the
// directory is no longer a real one, those edits are put back as well.
func (w Worktree) restoreWorkflows(ctx context.Context, kept []string) error {
	edits, err := w.readWorkflows(kept)
	if err != nil {
		return err
	}
	if err := w.restoreAllWorkflows(ctx); err != nil {
		return err
	}
	for p, content := range edits {
		file := filepath.Join(w.Dir, filepath.FromSlash(p))
		if content == nil {
			if err := os.Remove(file); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil { //nolint:gosec // as git makes a folder
			return err
		}
		if err := os.WriteFile(file, *content, 0o644); err != nil { //nolint:gosec // the mode of a plain file in git
			return err
		}
		// An ignored file is committed only once the index names it.
		if _, err := w.git(ctx, "--literal-pathspecs", "add", "-N", "-f", "--", p); err != nil {
			return err
		}
	}
	return nil
}

// readWorkflows is the working copy of each of paths, nil for one that is
// deleted, and nothing at all through a link.
func (w Worktree) readWorkflows(paths []string) (map[string]*[]byte, error) {
	for _, dir := range []string{githubDir, workflowsDir} {
		info, err := os.Lstat(filepath.Join(w.Dir, dir))
		if err == nil && !info.IsDir() {
			return nil, nil
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	edits := map[string]*[]byte{}
	for _, p := range paths {
		content, err := os.ReadFile(filepath.Join(w.Dir, filepath.FromSlash(p)))
		switch {
		case err == nil:
			edits[p] = &content
		case errors.Is(err, os.ErrNotExist):
			edits[p] = nil
		default:
			return nil, err
		}
	}
	return edits, nil
}

// restoreAllWorkflows makes .github/workflows/ in the working tree and the index
// what the base holds. The directory is deleted by its own path only where
// .github is a real directory, so a link there leads the deletion nowhere else.
func (w Worktree) restoreAllWorkflows(ctx context.Context) error {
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

// verifyWorkflows stops a run when any commit past the base makes an edit under
// .github/workflows/ it may not keep, even one a later commit undoes.
func (w Worktree) verifyWorkflows(ctx context.Context, secrets []string) error {
	edits, err := committedWorkflowEdits(ctx, w.git, w.Base+"..HEAD")
	if err != nil {
		return stopWith(OutcomeInfraFailure, StopCommit, err)
	}
	return refuseWorkflowEdits(edits, w.heldWorkflows, secrets)
}

// committedWorkflowsError names the workflow files a run's commits change, which
// keeps every one of those commits from being pushed.
type committedWorkflowsError struct {
	paths []string
}

func (e *committedWorkflowsError) Error() string {
	return fmt.Sprintf("the run's commits change %q", e.paths)
}

// changes is each file as a dropped change. The lines are not read back out of
// the commits.
func (e *committedWorkflowsError) changes() []WorkflowChange {
	changes := make([]WorkflowChange, len(e.paths))
	for i, p := range e.paths {
		changes[i] = WorkflowChange{Path: p, Lines: []string{"(changed as the round was committed, so the whole round was dropped)"}}
	}
	return changes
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
// round that made the same edit again adds nothing. Either side may have had its
// lines capped already.
func (s *Summary) addWorkflowChanges(changes []WorkflowChange) {
	for _, c := range changes {
		c.Path = truncate(c.Path, maxPathBytes)
		i := slices.IndexFunc(s.WorkflowChanges, func(have WorkflowChange) bool { return have.Path == c.Path })
		if i < 0 {
			s.WorkflowChanges = append(s.WorkflowChanges, c)
			continue
		}
		have := &s.WorkflowChanges[i]
		shared := min(len(c.Lines), len(have.Lines))
		if len(c.Lines)+c.Omitted == len(have.Lines)+have.Omitted && slices.Equal(c.Lines[:shared], have.Lines[:shared]) {
			continue
		}
		have.Lines = slices.Concat(have.Lines, c.Lines)
		have.Omitted += c.Omitted
	}
	s.WorkflowChanges = capWorkflowLines(s.WorkflowChanges)
}

// capWorkflowFiles leaves out the dropped changes past maxWorkflowChanges,
// counting the files.
func (s *Summary) capWorkflowFiles() {
	if over := len(s.WorkflowChanges) - maxWorkflowChanges; over > 0 {
		s.WorkflowChanges = s.WorkflowChanges[:maxWorkflowChanges]
		s.WorkflowFilesOmitted += over
	}
}

// capWorkflowLines bounds the dropped lines a summary carries, counting on each
// file the ones it leaves out. The run that reports them and the job that reads
// them both apply it.
func capWorkflowLines(changes []WorkflowChange) []WorkflowChange {
	out := slices.Clone(changes)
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
func validateWorkflowChanges(changes []WorkflowChange, filesOmitted int) error {
	if filesOmitted < 0 || int64(filesOmitted) > maxCount {
		return fmt.Errorf("%d omitted workflow files is out of range", filesOmitted)
	}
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

// workflowLinesCapped reports whether changes are within the caps
// capWorkflowLines holds a summary to.
func workflowLinesCapped(changes []WorkflowChange) bool {
	return slices.EqualFunc(changes, capWorkflowLines(changes), func(a, b WorkflowChange) bool {
		return a.Path == b.Path && a.Omitted == b.Omitted && slices.Equal(a.Lines, b.Lines)
	})
}

// WorkflowChangesNote is the PR body's lines naming every workflow file the run
// put back, none when it put none back. It quotes the dropped lines in a fence,
// which renders them literally and keeps the indentation YAML depends on.
func (s Summary) WorkflowChangesNote() []string {
	if len(s.WorkflowChanges) == 0 && s.WorkflowFilesOmitted == 0 {
		return nil
	}
	notes := []string{"", "**Workflow changes dropped:** this run may not push the edits below under `" + workflowsDir +
		"/`, so each was put back; make them by hand"}
	omitted := 0
	for _, c := range s.WorkflowChanges {
		notes = append(notes, "", codeSpan(c.Path))
		omitted += c.Omitted
		if len(c.Lines) > 0 {
			diff := strings.Join(c.Lines, "\n")
			notes = append(notes, "", fence(diff)+"diff", diff, fence(diff))
		}
	}
	if s.WorkflowFilesOmitted > 0 {
		notes = append(notes, "", fmt.Sprintf("at least %d more files put back and not named here", s.WorkflowFilesOmitted))
	}
	if omitted > 0 {
		notes = append(notes, "", fmt.Sprintf("%d more lines omitted: the PR quotes at most %d dropped workflow lines", omitted, maxWorkflowLines))
	}
	return notes
}
