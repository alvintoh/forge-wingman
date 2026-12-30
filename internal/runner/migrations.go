package runner

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strings"
)

// maxMigrationBytes is the largest migration that is judged. A pull request's file
// is read from GitHub cut at 1 MiB, so one that was cut is over it and waits.
const maxMigrationBytes = 512 << 10

// maxMigrationWhy bounds how much of a statement or an error a wait quotes.
const maxMigrationWhy = 200

// MigrationWait is a changed migration that waits for the owner, and the
// statement it waits for or why it could not be judged.
type MigrationWait struct{ Path, Why string }

// MigrationFile is one changed migration: whether the default branch has it, and
// what the judged commit holds there.
type MigrationFile struct {
	Path    string
	OnMain  bool
	Gone    bool // the judged commit has nothing at Path
	Regular bool // it is a file, not a symlink, folder or submodule
	SQL     []byte
	Err     error // reading either commit failed
}

// JudgeMigration is why f waits for the owner, nil when it only adds things.
func JudgeMigration(f MigrationFile) *MigrationWait {
	var why string
	switch {
	case f.Err != nil:
		why = "could not be read: " + f.Err.Error()
	case f.OnMain:
		why = "changes a migration already on the default branch"
	case f.Gone:
		return nil
	case !f.Regular:
		why = "could not be judged: not a regular file"
	case len(f.SQL) > maxMigrationBytes:
		why = fmt.Sprintf("could not be judged: over %d bytes", maxMigrationBytes)
	default:
		stmt, err := notAdditive(f.Path, string(f.SQL))
		if err != nil {
			stmt = "could not be judged: " + err.Error()
		}
		why = stmt
	}
	if why == "" {
		return nil
	}
	return &MigrationWait{Path: f.Path, Why: truncate(strings.Join(strings.Fields(why), " "), maxMigrationWhy)}
}

// MigrationPaths are the paths of changed in c's migrations folder, or that
// replace a folder above it, sorted. A config that names no folder has none.
func (c *ChecksConfig) MigrationPaths(changed []string) []string {
	if c == nil {
		return nil
	}
	paths := slices.DeleteFunc(slices.Clone(changed), func(p string) bool { return !touchesPath([]string{p}, c.Migrations) })
	slices.Sort(paths)
	return slices.Compact(paths)
}

// RepairLocked is what of changed a fix round or a repair may not touch: the
// protected entries, and every migration, so that neither can remove a wait.
func (c *ChecksConfig) RepairLocked(changed []string) []string {
	return append(c.ProtectedChanged(changed), c.MigrationPaths(changed)...)
}

// ChangedMigrations are the migrations among changed that wait for the owner,
// read from repo at base, the default branch, and at branch.
func (c *ChecksConfig) ChangedMigrations(ctx context.Context, repo, base, branch string, changed []string) []MigrationWait {
	var waits []MigrationWait
	for _, p := range c.MigrationPaths(changed) {
		if w := JudgeMigration(readMigration(ctx, repo, base, branch, p)); w != nil {
			waits = append(waits, *w)
		}
	}
	return waits
}

func readMigration(ctx context.Context, repo, base, branch, p string) MigrationFile {
	f := MigrationFile{Path: p}
	bin, err := exec.LookPath("git")
	if err != nil {
		f.Err = fmt.Errorf("finding git: %w", err)
		return f
	}
	entry := func(rev string) []string {
		out, err := runGit(ctx, bin, repo, nil, "ls-tree", "-z", rev, "--", p)
		if err != nil {
			f.Err = errors.Join(f.Err, errors.New(detail(err)))
		}
		return strings.Fields(string(out)) // mode, type, object, path
	}
	f.OnMain = len(entry(base)) > 0
	head := entry(branch)
	f.Gone = len(head) == 0
	f.Regular = len(head) > 2 && strings.HasPrefix(head[0], "100")
	if f.Err == nil && f.Regular {
		if f.SQL, err = runGit(ctx, bin, repo, nil, "cat-file", "blob", head[2]); err != nil {
			f.Err = errors.New(detail(err))
		}
	}
	return f
}

// maxMigrationNotes caps the migrations named, so the PR body stays in GitHub's limit.
const maxMigrationNotes = 20

// migrationNotes are the PR body's lines naming each migration that waits.
func migrationNotes(waits []MigrationWait) []string {
	if len(waits) == 0 {
		return nil
	}
	lines := []string{"", "**Migration waits for the owner:** it may remove or rewrite existing data, or could not be judged"}
	for i, w := range waits {
		if i == maxMigrationNotes {
			lines = append(lines, fmt.Sprintf("- and %d more", len(waits)-i))
			break
		}
		lines = append(lines, "- "+codeSpan(w.Path)+": "+codeSpan(w.Why))
	}
	return lines
}
