package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// The bundles a pull request's repair starts from, named as rebase-repair.yml
// downloads them, and the ref the second carries main as.
const (
	repairBranchBundle = "wingman.bundle"
	repairMainBundle   = "main.bundle"
	repairMainRef      = "refs/remotes/origin/main"
)

// RepairRefusedNote opens the annotation repair-pull leaves for a refusal the same
// head would meet again, followed by its FixPushReason, which the poll reads.
const RepairRefusedNote = "pull request repair refused: "

// symlinkMode is how git records a symbolic link.
const symlinkMode = "120000"

// maxResolvedNamed is how many resolved files the pull request is told by name.
const maxResolvedNamed = 20

var runIDDigits = regexp.MustCompile(`^[0-9]+$`)

// InGitHubFolder reports whether p is .github or under it, in any letter case. A
// repair changes nothing there and leaves a pull request that does to the owner:
// pushing a workflow edit needs a permission a repair never holds.
func InGitHubFolder(p string) bool { return inGitHubDir(p) }

// PullRepairInput is the open pull request a repair starts from. Repo is a whole
// checkout of main whose HEAD is the main the branch is replayed onto.
type PullRepairInput struct {
	Repo     string
	Branch   string
	Expected string
	OutDir   string
	// GitHubMade reports whether GitHub itself made the commit sha: its committer is
	// GitHub's own account and GitHub verified the signature.
	GitHubMade func(ctx context.Context, sha string) (bool, error)
}

// PreparedRepair is what a repair of an open pull request starts from. Conflicts
// is false when the branch already merges cleanly, and nothing is then written.
type PreparedRepair struct {
	Conflicts bool
	// BranchRun is the workflow run named in the branch, which the repair checks it by.
	BranchRun  string
	Bundle     string
	MainBundle string
}

// PreparePullRepair refuses a pull request no repair may push to, then bundles
// its branch and the main it conflicts with for the repair job, which holds no
// GitHub token to fetch either.
func PreparePullRepair(ctx context.Context, in PullRepairInput) (PreparedRepair, error) {
	branchRun := runIDOf(in.Branch)
	if branchRun == "" {
		return PreparedRepair{}, fmt.Errorf("%w: %q", errBranchNotOurs, truncate(in.Branch, logErrorLimit))
	}
	if in.Repo == "" || in.OutDir == "" || !fullSHA.MatchString(in.Expected) {
		return PreparedRepair{}, fmt.Errorf("%w: a repository, an output directory and a full head sha are required", errFixPushInput)
	}
	bin, err := exec.LookPath("git")
	if err != nil {
		return PreparedRepair{}, fmt.Errorf("finding git: %w", err)
	}
	if _, err := readPullBranch(ctx, bin, in.Repo, in.Expected, in.GitHubMade); err != nil {
		return PreparedRepair{}, err
	}
	merged, err := mergeTrees(ctx, bin, in.Repo, "HEAD", in.Expected)
	if err != nil {
		return PreparedRepair{}, err
	}
	if len(merged.conflicts) == 0 {
		return PreparedRepair{BranchRun: branchRun}, nil
	}
	cfg, err := LoadChecksConfig(ctx, in.Repo)
	if err != nil {
		return PreparedRepair{}, fmt.Errorf("reading the protected paths and migrations: %w", err)
	}
	if i := slices.IndexFunc(merged.conflicts, func(p string) bool { return repairLocked(cfg, p) }); i >= 0 {
		return PreparedRepair{}, refuse(FixPushProtectedPath, "the conflict is in the protected path or migration %q", merged.conflicts[i])
	}
	if err := os.MkdirAll(in.OutDir, 0o700); err != nil {
		return PreparedRepair{}, fmt.Errorf("creating %s: %w", in.OutDir, err)
	}
	out := PreparedRepair{Conflicts: true, BranchRun: branchRun,
		Bundle: filepath.Join(in.OutDir, repairBranchBundle), MainBundle: filepath.Join(in.OutDir, repairMainBundle)}
	branchRef := "refs/heads/" + in.Branch
	for _, args := range [][]string{
		{"update-ref", branchRef, in.Expected},
		{"update-ref", repairMainRef, "HEAD"},
		{"bundle", "create", out.Bundle, branchRef, "^HEAD"},
		// The repair's checkout holds main already; a bundle may not be empty.
		{"bundle", "create", out.MainBundle, "-1", repairMainRef},
	} {
		if _, err := runGit(ctx, bin, in.Repo, nil, args...); err != nil {
			return PreparedRepair{}, fmt.Errorf("bundling the pull request's branch: %s", detail(err))
		}
	}
	return out, nil
}

// runIDOf is the workflow run a run's branch names, empty for any other branch.
func runIDOf(branch string) string {
	parts := strings.Split(branch, "-")
	if len(parts) < 3 {
		return ""
	}
	id := parts[len(parts)-2]
	if !runIDDigits.MatchString(id) || !ValidBranch(id, branch) {
		return ""
	}
	return id
}

// PushedRepair is a repaired branch as it was pushed: its tip, the main it sits on,
// and the conflicted files the agent resolved, generated ones left out.
type PushedRepair struct {
	SHA      string
	Main     string
	Resolved []string
}

// Note tells the pull request what the agent resolved, empty when it resolved nothing.
func (p PushedRepair) Note() string {
	if len(p.Resolved) == 0 {
		return ""
	}
	var files []string
	for _, f := range p.Resolved[:min(len(p.Resolved), maxResolvedNamed)] {
		files = append(files, codeSpan(truncate(f, maxProtectedPathChars)))
	}
	named := strings.Join(files, ", ")
	if more := len(p.Resolved) - len(files); more > 0 {
		named += fmt.Sprintf(" and %d more", more)
	}
	return fmt.Sprintf("An agent resolved a conflict with main at %s in %s.", p.Main, named)
}

// PullRepairPush pushes a repaired branch onto its open pull request when it
// passes every check, and returns what it pushed; anything else is refused with a
// *FixPushRefusal and nothing is pushed. in.Repo's HEAD is the main the branch was
// replayed onto. The bundle is untrusted, as FixPush's is: what it may hold is
// bounded by what the pull request already held, read again here from the head
// GitHub names.
func PullRepairPush(ctx context.Context, in FixPushInput) (PushedRepair, error) {
	if err := in.Validate(); err != nil {
		return PushedRepair{}, err
	}
	bin, err := exec.LookPath("git")
	if err != nil {
		return PushedRepair{}, fmt.Errorf("finding git: %w", err)
	}
	if err := checkReadyHead(ctx, in); err != nil {
		return PushedRepair{}, err
	}
	before, err := readPullBranch(ctx, bin, in.Repo, in.Expected, in.GitHubMade)
	if err != nil {
		return PushedRepair{}, err
	}
	tip, err := fetchIncoming(ctx, bin, in)
	if err != nil {
		return PushedRepair{}, err
	}
	defer func() { _, _ = runGit(context.WithoutCancel(ctx), bin, in.Repo, nil, "update-ref", "-d", incomingRef) }()
	pushed, err := checkRepaired(ctx, bin, in, before, tip)
	if err != nil {
		return PushedRepair{}, err
	}
	if err := checkReadyHead(ctx, in); err != nil {
		return PushedRepair{}, err
	}
	if err := push(ctx, bin, in, tip); err != nil {
		return PushedRepair{}, err
	}
	return pushed, nil
}

// checkReadyHead is checkHead for a repair, which a pull request closed, drafted or
// moved to another base no longer wants, and which pushes nothing while auto-merge
// is requested.
func checkReadyHead(ctx context.Context, in FixPushInput) error {
	var head FixPushHead
	read := in.Head
	in.Head = func(ctx context.Context) (_ FixPushHead, err error) {
		head, err = read(ctx)
		return head, err
	}
	if err := checkHead(ctx, in); err != nil {
		return err
	}
	switch {
	case head.NotReady:
		return refuse(FixPushNotReady, "the pull request is closed or a draft")
	case head.Base != DefaultRepairBase:
		return refuse(FixPushNotReady, "the pull request is against %q now, not %s", head.Base, DefaultRepairBase)
	case head.AutoMerge:
		return refuse(FixPushAutoMerge, "auto-merge is still requested")
	}
	return nil
}

// pullBranch is what a pull request's branch changes.
type pullBranch struct {
	// files are what it changes against the commit it left main at, and touched
	// every path any of its own commits changes, which files may leave out.
	files   []string
	touched []string
}

// branchCommit is one commit: the paths it changes, unset for a merge, and who
// its author and committer fields name.
type branchCommit struct {
	sha     string
	parents []string
	changed []string
	// ours is set when both name the runner.
	ours bool
}

// readPullBranch reads the branch at head and refuses it unless every commit since
// it left main, which is HEAD, is the runner's or GitHub's own update of it and none
// changes the .github folder.
func readPullBranch(ctx context.Context, bin, repo, head string, githubMade func(context.Context, string) (bool, error)) (pullBranch, error) {
	commits, err := commitsSince(ctx, bin, repo, head)
	if err != nil {
		return pullBranch{}, err
	}
	if len(commits) == 0 {
		return pullBranch{}, refuse(FixPushPersonCommit, "the branch holds no commit of its own")
	}
	var b pullBranch
	for _, c := range commits {
		if len(c.parents) != 1 {
			if err := checkBranchUpdate(ctx, bin, repo, c, githubMade); err != nil {
				return pullBranch{}, err
			}
			continue
		}
		if !c.ours {
			return pullBranch{}, refuse(FixPushPersonCommit, "commit %s is not the runner's", c.sha)
		}
		b.touched = append(b.touched, c.changed...)
	}
	if b.files, err = branchFiles(ctx, bin, repo, "HEAD", head); err != nil {
		return pullBranch{}, err
	}
	if slices.ContainsFunc(append(slices.Clone(b.touched), b.files...), InGitHubFolder) {
		return pullBranch{}, refuse(FixPushProtectedPath, "the pull request changes a file under %s", githubDir)
	}
	return b, nil
}

// checkBranchUpdate refuses a merge on the branch that is not GitHub's own update
// of it, whoever asked for it: made by GitHub, its second parent on main, and
// nothing in its tree that a clean merge of the two does not give.
func checkBranchUpdate(ctx context.Context, bin, repo string, c branchCommit, githubMade func(context.Context, string) (bool, error)) error {
	if len(c.parents) != 2 || githubMade == nil {
		return refuse(FixPushPersonCommit, "merge %s is not a branch update GitHub made", c.sha)
	}
	// The committer a commit names is forgeable, so only GitHub's word for it counts.
	made, err := githubMade(ctx, c.sha)
	if err != nil {
		return fmt.Errorf("asking GitHub who made %s: %w", c.sha, err)
	}
	if !made {
		return refuse(FixPushPersonCommit, "merge %s is not a branch update GitHub made", c.sha)
	}
	outside, err := runGit(ctx, bin, repo, nil, "rev-list", "-1", c.parents[1], "^HEAD")
	if err != nil {
		return fmt.Errorf("looking for %s on main: %s", c.parents[1], detail(err))
	}
	if len(outside) > 0 {
		return refuse(FixPushPersonCommit, "merge %s brings in %s, which main does not hold", c.sha, c.parents[1])
	}
	merged, err := mergeTrees(ctx, bin, repo, c.parents[0], c.parents[1])
	if err != nil {
		return err
	}
	tree, err := runGit(ctx, bin, repo, nil, "rev-parse", "--verify", c.sha+"^{tree}")
	if err != nil {
		return fmt.Errorf("reading the tree of %s: %s", c.sha, detail(err))
	}
	if len(merged.conflicts) > 0 || merged.tree != strings.TrimSpace(string(tree)) {
		return refuse(FixPushPersonCommit, "merge %s holds more than a clean merge of main", c.sha)
	}
	return nil
}

// checkRepaired refuses a repaired branch that is not the pull request's own
// commits replayed onto main: one line of the runner's commits on HEAD, changing
// only files the pull request changed, and reading exactly as a clean merge of main
// does outside the files that conflicted.
func checkRepaired(ctx context.Context, bin string, in FixPushInput, before pullBranch, tip string) (PushedRepair, error) {
	mainSHA, err := runGit(ctx, bin, in.Repo, nil, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return PushedRepair{}, fmt.Errorf("reading main: %s", detail(err))
	}
	commits, err := commitsSince(ctx, bin, in.Repo, tip)
	if err != nil {
		return PushedRepair{}, err
	}
	if len(commits) == 0 {
		return PushedRepair{}, refuse(FixPushNotOneCommit, "the repaired branch holds no commit")
	}
	parent := strings.TrimSpace(string(mainSHA))
	for _, c := range commits {
		if len(c.parents) != 1 || c.parents[0] != parent {
			return PushedRepair{}, refuse(FixPushWrongParent, "commit %s does not follow %s", c.sha, parent)
		}
		if !c.ours {
			return PushedRepair{}, refuse(FixPushNotRunner, "the author or committer of %s is not the runner's", c.sha)
		}
		if p, ok := firstOutside(c.changed, before.touched); ok {
			return PushedRepair{}, refuse(FixPushOutsidePull, "commit %s changes %q, which no commit of the pull request did", c.sha, p)
		}
		parent = c.sha
	}
	files, err := branchFiles(ctx, bin, in.Repo, "HEAD", tip)
	if err != nil {
		return PushedRepair{}, err
	}
	if p, ok := firstOutside(files, before.files); ok {
		return PushedRepair{}, refuse(FixPushOutsidePull, "the repaired branch changes %q, which the pull request did not", p)
	}
	resolved, err := checkOutsideConflict(ctx, bin, in, tip)
	if err != nil {
		return PushedRepair{}, err
	}
	if err := checkModes(ctx, bin, in, files, tip); err != nil {
		return PushedRepair{}, err
	}
	if err := RangeSecrets(ctx, in.Repo, "HEAD.."+tip, in.Secrets); err != nil {
		if errors.Is(err, ErrSecretInBranch) || errors.Is(err, ErrTokenShaped) {
			return PushedRepair{}, refuse(FixPushSecret, "%s", err.Error())
		}
		return PushedRepair{}, err
	}
	return PushedRepair{SHA: tip, Main: strings.TrimSpace(string(mainSHA)), Resolved: resolved}, nil
}

// checkOutsideConflict refuses a repaired branch that differs from a clean merge of
// main into the pull request anywhere but in a file that conflicted or one the checks
// file generates, or that differs in a protected path or a migration at all. It
// returns the files the agent had to resolve.
func checkOutsideConflict(ctx context.Context, bin string, in FixPushInput, tip string) ([]string, error) {
	cfg, err := LoadChecksConfig(ctx, in.Repo)
	if err != nil {
		return nil, refuse(FixPushProtectedPath, "the protected paths and migrations could not be read: %v", err)
	}
	merged, err := mergeTrees(ctx, bin, in.Repo, "HEAD", in.Expected)
	if err != nil {
		return nil, err
	}
	generated := func(p string) bool { return cfg != nil && cfg.Generate != nil && cfg.isGenerated(p) }
	out, err := runGit(ctx, bin, in.Repo, nil, "diff-tree", "-r", "-z", "--name-only", "--no-renames", "--ignore-submodules=none", merged.tree, tip)
	if err != nil {
		return nil, fmt.Errorf("comparing the repair with a clean merge: %s", detail(err))
	}
	differs := splitNUL(out)
	for _, p := range append(slices.Clone(merged.conflicts), differs...) {
		if repairLocked(cfg, p) {
			return nil, refuse(FixPushProtectedPath, "the repair changes the protected path or migration %q", p)
		}
	}
	for _, p := range differs {
		if !slices.Contains(merged.conflicts, p) && !generated(p) {
			return nil, refuse(FixPushAlteredMerge, "the repair changes %q, which merges without a conflict", p)
		}
	}
	return slices.DeleteFunc(merged.conflicts, generated), nil
}

// repairLocked reports whether p is a protected path, a migration or the checks file.
func repairLocked(cfg *ChecksConfig, p string) bool {
	return len(cfg.RepairLocked([]string{p})) > 0 || ChangesChecksConfig([]string{p})
}

// checkModes refuses a changed file the repair leaves as a symlink or a submodule,
// unless the pull request's head holds it as the same.
func checkModes(ctx context.Context, bin string, in FixPushInput, files []string, tip string) error {
	for _, p := range files {
		got, err := treeEntry(ctx, bin, in.Repo, tip, p)
		if err != nil {
			return err
		}
		mode, _, _ := strings.Cut(got, " ")
		if mode != symlinkMode && mode != gitlinkMode {
			continue
		}
		was, err := treeEntry(ctx, bin, in.Repo, in.Expected, p)
		if err != nil {
			return err
		}
		if !strings.HasPrefix(was, mode+" ") {
			return refuse(FixPushAlteredMerge, "the repair turns %q into a symlink or a submodule", p)
		}
	}
	return nil
}

func firstOutside(files, allowed []string) (string, bool) {
	i := slices.IndexFunc(files, func(p string) bool { return !slices.Contains(allowed, p) })
	if i < 0 {
		return "", false
	}
	return files[i], true
}

func treeEntry(ctx context.Context, bin, repo, tree, path string) (string, error) {
	out, err := runGit(ctx, bin, repo, nil, "--literal-pathspecs", "ls-tree", "-z", tree, "--", path)
	if err != nil {
		return "", fmt.Errorf("reading %q: %s", path, detail(err))
	}
	return string(out), nil
}

// commitsSince are the commits of head that HEAD does not hold, parents first.
func commitsSince(ctx context.Context, bin, repo, head string) ([]branchCommit, error) {
	out, err := runGit(ctx, bin, repo, nil, "log", "-z", "--topo-order", "--reverse", "--format=%H%n%P%n%an%n%ae%n%cn%n%ce", "HEAD.."+head)
	if err != nil {
		return nil, fmt.Errorf("listing the branch's commits: %s", detail(err))
	}
	var commits []branchCommit
	for _, entry := range splitNUL(out) {
		f := strings.Split(strings.TrimSuffix(entry, "\n"), "\n")
		if len(f) != 6 {
			return nil, fmt.Errorf("listing the branch's commits: %d fields in one entry, want 6", len(f))
		}
		c := branchCommit{sha: f[0], parents: strings.Fields(f[1]),
			ours: slices.Equal(f[2:], []string{CommitAuthorName, CommitAuthorEmail, CommitAuthorName, CommitAuthorEmail})}
		if len(c.parents) == 1 {
			changed, err := runGit(ctx, bin, repo, nil, "diff-tree", "-r", "-z", "--no-commit-id", "--name-only", "--no-renames", "--ignore-submodules=none", c.sha)
			if err != nil {
				return nil, fmt.Errorf("listing the files of %s: %s", c.sha, detail(err))
			}
			c.changed = splitNUL(changed)
		}
		commits = append(commits, c)
	}
	return commits, nil
}

// mergedTrees is a merge git made without touching any worktree: its tree, and
// the paths it could not settle.
type mergedTrees struct {
	tree      string
	conflicts []string
}

func mergeTrees(ctx context.Context, bin, repo, ours, theirs string) (mergedTrees, error) {
	out, err := runGit(ctx, bin, repo, nil, "merge-tree", "--write-tree", "--name-only", "--no-messages", "-z", ours, theirs)
	conflicted := false
	if err != nil {
		// Exit 1 is a merge with conflicts, whose tree and paths are on stdout.
		var g *GitError
		var exit *exec.ExitError
		if !errors.As(err, &g) || !errors.As(err, &exit) || exit.ExitCode() != 1 {
			return mergedTrees{}, fmt.Errorf("merging %s and %s: %s", ours, theirs, detail(err))
		}
		out, conflicted = []byte(g.Stdout), true
	}
	fields := splitNUL(out)
	if len(fields) == 0 || !fullSHA.MatchString(fields[0]) || conflicted != (len(fields) > 1) {
		return mergedTrees{}, fmt.Errorf("merging %s and %s: git's answer could not be read", ours, theirs)
	}
	return mergedTrees{tree: fields[0], conflicts: fields[1:]}, nil
}
