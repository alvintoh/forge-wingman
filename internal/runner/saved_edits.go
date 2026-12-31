package runner

import (
	"context"
	"errors"
	"strings"
)

// savedEdits is the worktree's pending change as saveEdits found it: the commit
// its branch was on and the tree committing the change would have made.
type savedEdits struct {
	head string
	tree string
}

// saveEdits stores the worktree's pending change in the object database, leaving
// the files as they are and the index at HEAD. The worktree must pass Verify.
func (w Worktree) saveEdits(ctx context.Context) (savedEdits, error) {
	head, err := w.HeadCommit(ctx)
	if err != nil {
		return savedEdits{}, err
	}
	paths, err := w.uncommitted(ctx)
	if err != nil {
		return savedEdits{}, err
	}
	var tree []byte
	if err = w.stage(ctx, paths); err == nil {
		tree, err = w.git(ctx, "write-tree")
	}
	if _, rerr := w.git(ctx, "read-tree", "HEAD"); rerr != nil {
		err = errors.Join(err, rerr)
	}
	return savedEdits{head: head, tree: strings.TrimSpace(string(tree))}, err
}

// restoreEdits puts the branch and the files back to what s saved, dropping every
// commit, edit and new file made since. It fails unless saving the result gives s
// again, so what it leaves is s's change byte for byte.
func (w Worktree) restoreEdits(ctx context.Context, s savedEdits) error {
	if err := w.verifyGit(ctx); err != nil {
		return err
	}
	for _, args := range [][]string{
		{"update-ref", "refs/heads/" + w.Branch, s.head},
		{"read-tree", "--reset", "-u", s.tree},
		// Run after the saved .gitignore is back, so a new one hides nothing.
		{"clean", "-ffdq"},
		{"read-tree", "HEAD"},
	} {
		if _, err := w.git(ctx, args...); err != nil {
			return err
		}
	}
	now, err := w.saveEdits(ctx)
	if err != nil {
		return err
	}
	if now != s {
		return errors.New("the worktree does not match the saved edits")
	}
	return nil
}
