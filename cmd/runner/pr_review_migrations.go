package main

import (
	"context"
	"strings"

	"github.com/alvintoh/forge-wingman/internal/runner"
)

const migrationWaitReason = "migration-wait"

// judgeMigrations holds a pull request for each migration it changes that waits,
// read at head, the reviewed commit, and on main.
func (m *mainGate) judgeMigrations(ctx context.Context, gh pullRequests, cfg *runner.ChecksConfig, head string) {
	for _, p := range cfg.MigrationPaths(m.Changed) {
		if w := runner.JudgeMigration(readMigration(ctx, gh, head, p)); w != nil {
			m.Protected = append(m.Protected, w.Path)
			m.hold(migrationWaitReason, "its migration "+codeSpan(w.Path)+" waits for the owner: "+codeSpan(w.Why), nil)
		}
	}
}

func readMigration(ctx context.Context, gh pullRequests, head, p string) runner.MigrationFile {
	f := runner.MigrationFile{Path: p}
	onMain, err := pathEntry(ctx, gh, mainBranchRef, p)
	if err != nil {
		f.Err = err
		return f
	}
	f.OnMain = onMain != nil
	entry, err := pathEntry(ctx, gh, head, p)
	if err != nil || entry == nil {
		f.Gone, f.Err = err == nil, err
		return f
	}
	if f.Regular = entry.Type == "blob" && strings.HasPrefix(entry.Mode, "100"); f.Regular {
		f.SQL, f.Err = gh.blob(ctx, entry.SHA)
	}
	return f
}

// pathEntry is the entry at p in ref's tree, nil when there is none.
func pathEntry(ctx context.Context, gh pullRequests, ref, p string) (*treeEntry, error) {
	dir, rest, below := strings.Cut(p, "/")
	entry, err := treeEntryAt(ctx, gh, ref, dir)
	if err != nil || entry == nil || !below {
		return entry, err
	}
	if entry.Type != "tree" {
		return nil, nil
	}
	return pathEntry(ctx, gh, entry.SHA, rest)
}
