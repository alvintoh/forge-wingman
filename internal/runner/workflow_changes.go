package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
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
	// Class is what the edit touches, WorkflowUnclassified when the run did not
	// read it. The machine that ran the model reports it, so it permits nothing.
	Class WorkflowClass `json:"class,omitempty"`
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
			changes = append(changes, WorkflowChange{Path: droppedPath(strings.TrimSuffix(p, "/"), secrets), Lines: []string{"(a nested git repository)"}, Class: WorkflowFileShape})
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
	raw, err := w.git(ctx, "--literal-pathspecs", "diff", "--raw", "-z", "--no-renames", ignoreDirtySubmodules, w.Base, "--", workflowsDir)
	if err != nil {
		return nil, err
	}
	// Each entry is ":<old mode> <new mode> <old id> <new id> <status>", then its path.
	entries := splitNUL(raw)
	for i := 0; i+1 < len(entries); i += 2 {
		modes, p := strings.Fields(strings.TrimPrefix(entries[i], ":")), entries[i+1]
		change := WorkflowChange{Path: droppedPath(p, secrets), Class: WorkflowUnclassified}
		if i/2 >= maxWorkflowChanges {
			// Past what a summary names, so it is only counted there.
			changes = append(changes, change)
			continue
		}
		// --text: an attribute the run added would otherwise make the file binary and hide its lines.
		out, err := w.git(ctx, "--literal-pathspecs", "diff", "--text", "--unified=0", "--no-renames", "--no-color", "--no-ext-diff",
			"--no-textconv", ignoreDirtySubmodules, w.Base, "--", p)
		if err != nil {
			return nil, err
		}
		// Redacted before the lines are cut, so no cut can leave part of a secret.
		change.Lines = droppedLines(redactedTail(out, len(out), secrets))
		if change.Class, err = w.workflowClass(ctx, p, modes[0], modes[1]); err != nil {
			return nil, err
		}
		changes = append(changes, change)
	}
	return changes, nil
}

// workflowClass classifies the working tree's edit of the file at p, which git
// lists with mode before in the base and after now. What GitHub holds about the
// repository is not known here, so more edits are held than need be.
func (w Worktree) workflowClass(ctx context.Context, p, before, after string) (WorkflowClass, error) {
	old, edited := workflowVersion{Mode: before}, workflowVersion{Mode: after}
	var err error
	if before == regularFileMode {
		if old.Content, err = w.git(ctx, "cat-file", "blob", w.Base+":"+p); err != nil {
			return "", err
		}
	}
	if after == regularFileMode {
		// Git calls it a regular file, so no link is followed here.
		f, err := os.Open(filepath.Join(w.Dir, p))
		if err != nil {
			return "", err
		}
		defer f.Close() //nolint:errcheck // only read
		// One byte past the limit is enough for the classifier to refuse the file.
		if edited.Content, err = io.ReadAll(io.LimitReader(f, maxWorkflowBytes+1)); err != nil {
			return "", err
		}
	}
	return classifyWorkflowEdit(p, old, edited, repoFacts{}), nil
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

// verifyWorkflows stops a run when any commit past the base touches
// .github/workflows/, even one a later commit undoes: every commit is pushed.
func (w Worktree) verifyWorkflows(ctx context.Context, secrets []string) error {
	// Every commit against each of its parents, a merge that matches one included.
	out, err := w.git(ctx, "log", "-m", "--full-history", "--format=", "--name-only", "-z", "--no-renames", ignoreDirtySubmodules,
		w.Base+"..HEAD", "--", workflowsDir)
	if err != nil {
		return stopWith(OutcomeInfraFailure, StopCommit, err)
	}
	if paths := splitNUL(out); len(paths) > 0 {
		for i, p := range paths {
			paths[i] = droppedPath(p, secrets)
		}
		return stopWith(OutcomeStopped, StopWorkflowChange, &committedWorkflowsError{paths: paths})
	}
	return nil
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
		changes[i] = WorkflowChange{Path: p, Lines: []string{"(changed as the round was committed, so the whole round was dropped)"}, Class: WorkflowUnclassified}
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
		have.Class = firstClass(have.Class, c.Class)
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
		out[i] = WorkflowChange{Path: truncate(c.Path, maxPathBytes), Lines: kept, Omitted: c.Omitted + len(c.Lines) - len(kept), Class: c.Class}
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
		if c.Class != "" && !slices.Contains(workflowClasses, c.Class) {
			return fmt.Errorf("dropped workflow class %q is not one", truncate(string(c.Class), logErrorLimit))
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

// ordinaryNote states the risks the owner accepts in an ordinary edit.
const ordinaryNote = "Class `ordinary` means no rule holds the edit for the owner. It does not mean the edit is safe. " +
	"Scripts are not judged, so a script can misuse any key its job holds, and one that brings in outside code is spotted only by a checkout or a common fetch command. " +
	"Every edit to the jobs of a workflow waits when someone outside the repository can start one that has a key; a pull request from a branch of this repository does not count as outside. " +
	"The edit may also send a secret main already uses to another script or known action, move a job into an environment main already uses, " +
	"make a required check test less, run a schedule more often, or take an `if` that does not ask who started the run, a `needs` or a queue off a job that no required check depends on, a deploy included."

// WorkflowChangesNote is the PR body's lines naming every workflow file the run
// put back, none when it put none back. It quotes the dropped lines in a fence,
// which renders them literally and keeps the indentation YAML depends on.
func (s Summary) WorkflowChangesNote() []string {
	if len(s.WorkflowChanges) == 0 && s.WorkflowFilesOmitted == 0 {
		return nil
	}
	notes := []string{"", "**Workflow changes dropped:** this run may not push a change under `" + workflowsDir +
		"/`, so these files are unchanged on this branch; make the edits by hand"}
	if slices.ContainsFunc(s.WorkflowChanges, func(c WorkflowChange) bool { return c.Class == WorkflowOrdinary }) {
		notes = append(notes, "", ordinaryNote)
	}
	omitted := 0
	for _, c := range s.WorkflowChanges {
		name := codeSpan(c.Path)
		if c.Class != "" {
			name += ", class " + codeSpan(string(c.Class))
		}
		notes = append(notes, "", name)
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
