package runner

import (
	"context"
	"errors"
	"strings"
)

// firstTryBranch is the local branch a first try's saved commit is opened on.
const firstTryBranch = "wingman-first-try"

// saveEdits commits the worktree's pending change under message and returns the
// commit, leaving the branch and the files as they are and the index at HEAD. The
// worktree must pass Verify.
func (w Worktree) saveEdits(ctx context.Context, message string) (commit string, err error) {
	paths, err := w.uncommitted(ctx)
	if err != nil {
		return "", err
	}
	var tree []byte
	if err = w.stage(ctx, paths); err == nil {
		tree, err = w.git(ctx, "write-tree")
	}
	if _, rerr := w.git(ctx, "read-tree", "HEAD"); rerr != nil {
		err = errors.Join(err, rerr)
	}
	if err != nil {
		return "", err
	}
	out, err := w.git(ctx, "commit-tree", strings.TrimSpace(string(tree)), "-p", "HEAD", "-m", message)
	return strings.TrimSpace(string(out)), err
}

// openSaved checks commit, one saveEdits made in w, out as a worktree of its own
// at dir. Its change is that commit alone, so nothing left in w, or still being
// written there, reaches it.
func (w Worktree) openSaved(ctx context.Context, repo, dir, commit string) (Worktree, error) {
	if err := w.verifyConfig(); err != nil {
		return Worktree{}, err
	}
	saved, err := addWorktree(ctx, w.gitBin, repo, dir, firstTryBranch, "-B", firstTryBranch, dir, commit)
	if err != nil {
		return Worktree{}, err
	}
	saved.Base, saved.committedOnly, saved.heldWorkflows = w.Base, true, w.heldWorkflows
	// Again, since saved trusts the configuration it was opened under.
	return saved, w.verifyConfig()
}
