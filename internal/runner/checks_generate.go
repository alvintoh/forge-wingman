package runner

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
)

// gateGenerate names the generate command when it fails, so no gate may use it.
const gateGenerate = "generate"

const (
	maxGeneratedEntries    = 50
	maxGeneratedEntryChars = 200
	// maxNamedOutside is how many files one stop's detail names.
	maxNamedOutside = 10
	// compareTimeout bounds one reading of the worktree's files.
	compareTimeout = 2 * time.Minute
)

// GenerateCommand is the command a checks file runs before each round of gates,
// in a gate's container, to rewrite the generated files the repository commits.
type GenerateCommand struct {
	Argv []string `json:"argv"`
}

// OutOfPlanFiles is OutOfPlanFiles without the files a generated entry matches.
// A nil config matches none.
func (c *ChecksConfig) OutOfPlanFiles(edited, planned []string) []string {
	return slices.DeleteFunc(OutOfPlanFiles(edited, planned), c.isGenerated)
}

// UnplannedGenerated is what OutOfPlanFiles leaves out: the edited files absent
// from the plan that a generated entry matches.
func (c *ChecksConfig) UnplannedGenerated(edited, planned []string) []string {
	return slices.DeleteFunc(OutOfPlanFiles(edited, planned), func(name string) bool { return !c.isGenerated(name) })
}

// isGenerated reports whether a generated entry matches name, a path as git
// names it: "*_templ.go" by its ending, "web/static" as itself or a parent.
func (c *ChecksConfig) isGenerated(name string) bool {
	return c != nil && slices.ContainsFunc(c.Generated, func(entry string) bool {
		if suffix, ok := strings.CutPrefix(entry, "*"); ok {
			return strings.HasSuffix(path.Base(name), suffix)
		}
		return name == entry || strings.HasPrefix(name, entry+"/")
	})
}

// FilterGeneratedDiff returns diff without the sections that change only files
// cfg lists as generated, and the names of those sections' files in diff order.
// It keeps a section whose names cannot be read and one whose old or new name is
// not generated, a rename included. A nil config or an empty generated list
// leaves diff whole.
func FilterGeneratedDiff(diff string, cfg *ChecksConfig) (string, []string) {
	var kept strings.Builder
	var omitted []string
	for _, part := range splitDiffParts(diff) {
		if part.file != nil {
			if name, ok := part.file.generatedOmittedName(cfg); ok {
				omitted = append(omitted, name)
				continue
			}
		}
		kept.WriteString(part.text)
	}
	return kept.String(), omitted
}

// generatedOmittedName reports the name a section left out because cfg lists
// it as generated. A move needs both its old and its new name read and
// generated; a part with a name that cannot be read or an empty name is kept.
func (f diffFile) generatedOmittedName(cfg *ChecksConfig) (string, bool) {
	if f.unreadable {
		return "", false
	}
	if len(f.moved) > 0 {
		if len(f.moved) != 2 || f.moved[0] == "" || f.moved[1] == "" {
			return "", false
		}
		if cfg.isGenerated(f.moved[0]) && cfg.isGenerated(f.moved[1]) {
			return f.moved[1], true
		}
		return "", false
	}
	paths := f.paths()
	if len(paths) == 0 || slices.Contains(paths, "") {
		return "", false
	}
	if slices.ContainsFunc(paths, func(p string) bool { return !cfg.isGenerated(p) }) {
		return "", false
	}
	return paths[0], true
}

// parseGenerated reads a checks file's generated list, its paths cleaned as
// protected ones are.
func parseGenerated(raw json.RawMessage) ([]string, error) {
	var entries []string
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, checksConfigErr("generated: %v", err)
	}
	if entries == nil {
		return nil, checksConfigErr("generated must be a list")
	}
	if len(entries) > maxGeneratedEntries {
		return nil, checksConfigErr("generated holds %d entries, want at most %d", len(entries), maxGeneratedEntries)
	}
	var out []string
	for i, e := range entries {
		clean, err := cleanGenerated(e)
		if err != nil {
			return nil, checksConfigErr("generated[%d] %v", i, err)
		}
		if !slices.Contains(out, clean) {
			out = append(out, clean)
		}
	}
	return out, nil
}

// cleanGenerated validates and cleans one generated entry. One that matches the
// whole repository is refused, since it would exempt every file.
func cleanGenerated(entry string) (string, error) {
	suffix, isSuffix := strings.CutPrefix(entry, "*")
	if !isSuffix {
		clean, err := cleanListedPath(entry, maxGeneratedEntryChars)
		if err == nil && clean == "." {
			err = fmt.Errorf("%q matches the whole repository", entry)
		}
		return clean, err
	}
	if err := checkListed(entry, maxGeneratedEntryChars); err != nil {
		return "", err
	}
	switch {
	case suffix == "":
		return "", fmt.Errorf("%q matches the whole repository", entry)
	case strings.TrimSpace(suffix) != suffix:
		return "", fmt.Errorf("%q has whitespace after the * or at the end", entry)
	case strings.ContainsAny(suffix, `\*?/`):
		return "", fmt.Errorf("%q must be one leading * and the end of a file name", entry)
	}
	return entry, nil
}

// generatedChecks runs d's checks on wt after the starting commit's format and
// generate commands, for each it has. A generate that failed is the failing
// gate, and the checks do not run.
func generatedChecks(ctx context.Context, d BuildDeps, wt Worktree, changed []string) (gate, output string, err error) {
	if gate, output, err = rewriteBeforeChecks(ctx, d, wt, changed); gate != "" || err != nil {
		return gate, output, err
	}
	return d.Checks(ctx, wt.Dir, changed)
}

// rewriteBeforeChecks runs the starting commit's format and generate commands on
// wt, for each it has, and returns the one that failed.
func rewriteBeforeChecks(ctx context.Context, d BuildDeps, wt Worktree, changed []string) (gate, output string, err error) {
	if d.ChecksConfig != nil && d.ChecksConfig.Format != nil {
		if gate, output, err = runFormat(ctx, d, wt, changed); gate != "" || err != nil {
			return gate, output, err
		}
	}
	if cfg := d.ChecksConfig; cfg != nil && cfg.Generate != nil {
		start := d.Now()
		gate, output, err = runGenerate(ctx, d.Checks, cfg, wt)
		d.Logger.Info("generateRan", "failed", gate != "", "durationMS", d.Now().Sub(start).Milliseconds(), "ran", err == nil)
		if gate != "" || err != nil {
			return gate, output, err
		}
	}
	return "", "", nil
}

// runGenerate runs cfg's generate command on wt as checks runs a gate, and
// returns what checks does. A file the command changed that no generated entry
// matches is a StopFormatterOutsideDiff stop, however the command ended. The
// gates' packages are fetched first, and what a fetch writes is not the command's.
func runGenerate(ctx context.Context, checks CheckRunner, cfg *ChecksConfig, wt Worktree) (gate, output string, err error) {
	return runGenerateCompare(ctx, checks, cfg, cfg, wt, false)
}

// runGenerateCompare is runGenerate comparing before and after against allowed
// instead of cfg, and when bounded is true judging the after read under ctx's
// own deadline rather than WithoutCancel.
func runGenerateCompare(ctx context.Context, checks CheckRunner, cfg, allowed *ChecksConfig, wt Worktree, bounded bool) (gate, output string, err error) {
	outside := "generate changed files its generated list does not match"
	if allowed == nil {
		outside = "generate changed files"
	}
	gate, output, _, err = runRewrite(ctx, checks, cfg, rewrite{name: gateGenerate, argv: cfg.Generate.Argv,
		mayChange: allowed.isGenerated, outside: outside}, wt, bounded)
	return gate, output, err
}

// rewrite is a checks file's command that edits the worktree: the files it may
// change, what a stop says of any other, and its own limit, zero for a gate's.
type rewrite struct {
	name      string
	argv      []string
	limit     time.Duration
	mayChange func(name string) bool
	outside   string
}

// runRewrite runs r on wt as checks runs a gate, and stops the run when it
// changed a file it may not. The before snapshot is taken after the gates'
// packages are fetched, so a fetch's writes are not the command's. started is
// false when what came before the command, such as a fetch, ended the step.
func runRewrite(ctx context.Context, checks CheckRunner, cfg *ChecksConfig, r rewrite, wt Worktree, bounded bool) (gate, output string, started bool, err error) {
	var before map[string]fileState
	only := *cfg
	only.Gates = []CheckGate{{Name: r.name, Argv: r.argv, Dir: "."}}
	only.gateLimit = r.limit
	only.fetchFor = cfg.Gates
	only.beforeGates = func(ctx context.Context) error {
		bctx, cancel := context.WithTimeout(ctx, compareTimeout)
		defer cancel()
		states, err := wt.fileStates(bctx)
		if err != nil {
			return fmt.Errorf("reading the worktree before %s: %w", r.name, err)
		}
		before = states
		return nil
	}
	gate, output, err = checks(withChecksConfig(ctx, &only), wt.Dir, nil)
	if before == nil {
		if gate == "" && err == nil {
			err = fmt.Errorf("%s ran with the worktree unread", r.name)
		}
		return gate, output, false, err
	}

	// The command may have used up ctx, and its changes still have to be judged
	// unless the caller's deadline must bound that read too.
	parent := context.WithoutCancel(ctx)
	if bounded {
		parent = ctx
	}
	actx, cancel := context.WithTimeout(parent, compareTimeout)
	defer cancel()
	after, aerr := wt.fileStates(actx)
	if aerr != nil {
		return "", "", true, stopWith(OutcomeStopped, StopFormatterOutsideDiff,
			fmt.Errorf("cannot tell which files %s changed: %w", r.name, aerr))
	}
	if outside := changedOutside(r.mayChange, before, after); len(outside) > 0 {
		return "", "", true, stopWith(OutcomeStopped, StopFormatterOutsideDiff,
			fmt.Errorf("%s: %s", r.outside, namedFiles(outside)))
	}
	return gate, output, true, err
}

// changedOutside is every path that differs between before and after and that
// mayChange refuses, sorted. A new git repository is always refused, and a file
// after could not read counts as different.
func changedOutside(mayChange func(string) bool, before, after map[string]fileState) []string {
	var outside []string
	for name, now := range after {
		changed := now != before[name] || now.kind == kindUnreadable
		if changed && (now.kind == kindRepository || !mayChange(name)) {
			outside = append(outside, name)
		}
	}
	for name := range before {
		if _, ok := after[name]; !ok && !mayChange(name) {
			outside = append(outside, name)
		}
	}
	slices.Sort(outside)
	return outside
}

// namedFiles is names quoted for a stop detail, cut to maxNamedOutside.
func namedFiles(names []string) string {
	quoted := make([]string, 0, maxNamedOutside)
	for _, n := range names[:min(len(names), maxNamedOutside)] {
		quoted = append(quoted, strconv.Quote(n))
	}
	list := strings.Join(quoted, ", ")
	if more := len(names) - len(quoted); more > 0 {
		list += fmt.Sprintf(" and %d more", more)
	}
	return breakTransientMarkers(list)
}

type fileKind int

const (
	_ fileKind = iota
	kindMissing
	kindRegular
	kindSymlink
	kindDirectory
	kindRepository
	kindOther
	kindUnreadable
)

// fileState is what a commit would hold for one path: a regular file's exec bit
// and content hash, or a symlink's target.
type fileState struct {
	kind    fileKind
	exec    bool
	content string
}

// fileStates is the state of every path a commit of w could take: tracked, or
// untracked and not ignored. A nested repository is one path, its files unread.
func (w Worktree) fileStates(ctx context.Context) (map[string]fileState, error) {
	out, err := w.git(ctx, "ls-files", "--cached", "--others", "--exclude-standard", "-z")
	if err != nil {
		return nil, err
	}
	// The command may leave a symlink that points outside; a Root never follows it there.
	root, err := os.OpenRoot(w.Dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	states := map[string]fileState{}
	for _, name := range splitNUL(out) {
		name = strings.TrimSuffix(name, "/")
		if states[name], err = readFileState(ctx, root, name); err != nil {
			return nil, err
		}
	}
	return states, nil
}

// readFileState is name's state in root. Its only error is ctx's own.
func readFileState(ctx context.Context, root *os.Root, name string) (fileState, error) {
	if err := ctx.Err(); err != nil {
		return fileState{}, err
	}
	info, err := root.Lstat(name)
	switch {
	case errors.Is(err, os.ErrNotExist), parentReplaced(root, name):
		return fileState{kind: kindMissing}, nil
	case err != nil:
		return fileState{kind: kindUnreadable}, nil
	case info.Mode()&os.ModeSymlink != 0:
		target, err := root.Readlink(name)
		if err != nil {
			return fileState{kind: kindUnreadable}, nil
		}
		return fileState{kind: kindSymlink, content: target}, nil
	case info.IsDir():
		if _, err := root.Lstat(name + "/.git"); err == nil {
			return fileState{kind: kindRepository}, nil
		}
		return fileState{kind: kindDirectory}, nil
	case !info.Mode().IsRegular():
		return fileState{kind: kindOther}, nil
	}
	return hashRegular(ctx, root, name, info)
}

// parentReplaced reports whether a symlink or a file stands where one of name's
// directories was: git then holds name deleted, whatever a link leads to.
func parentReplaced(root *os.Root, name string) bool {
	for dir := path.Dir(name); dir != "."; dir = path.Dir(dir) {
		if info, err := root.Lstat(dir); err == nil && !info.IsDir() {
			return true
		}
	}
	return false
}

// hashRegular is the state of the regular file info describes. One swapped for
// anything else since is unreadable.
func hashRegular(ctx context.Context, root *os.Root, name string, info os.FileInfo) (fileState, error) {
	f, err := openInRoot(root, name)
	if err != nil {
		return fileState{kind: kindUnreadable}, nil
	}
	defer func() { _ = f.Close() }()
	if opened, err := f.Stat(); err != nil || !os.SameFile(info, opened) {
		return fileState{kind: kindUnreadable}, nil
	}
	h := sha256.New()
	if _, err := io.Copy(h, ctxReader{ctx, f}); ctx.Err() != nil {
		return fileState{}, ctx.Err()
	} else if err != nil {
		return fileState{kind: kindUnreadable}, nil
	}
	return fileState{kind: kindRegular, exec: info.Mode()&0o100 != 0, content: string(h.Sum(nil))}, nil
}

// ctxReader is r until ctx ends.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}
