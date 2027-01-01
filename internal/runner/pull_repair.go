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

const (
	// githubFolder is where a repair changes nothing and a pull request that
	// changes anything is the owner's: pushing a workflow edit needs a permission a
	// repair never holds.
	githubFolder = ".github"
	// githubCommitterEmail is the committer GitHub records on a commit it makes itself.
	githubCommitterEmail = "noreply@github.com"
)

var (
	runIDDigits = regexp.MustCompile(`^[0-9]+$`)
	botEmail    = regexp.MustCompile(`^([0-9]+\+)?[A-Za-z0-9-]+\[bot\]@users\.noreply\.github\.com$`)
)

// PullRepairInput is the open pull request a repair starts from. Repo is a whole
// checkout of main whose HEAD is the main the branch is replayed onto.
type PullRepairInput struct {
	Repo     string
	Branch   string
	Expected string
	OutDir   string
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
	if _, err := readPullBranch(ctx, bin, in.Repo, in.Expected); err != nil {
		return PreparedRepair{}, err
	}
	merged, err := mergeTrees(ctx, bin, in.Repo, "HEAD", in.Expected)
	if err != nil {
		return PreparedRepair{}, err
	}
	if len(merged.conflicts) == 0 {
		return PreparedRepair{BranchRun: branchRun}, nil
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

// PullRepairPush pushes a repaired branch onto its open pull request when it
// passes every check, and returns the pushed sha; anything else is refused with a
// *FixPushRefusal and nothing is pushed. in.Repo's HEAD is the main the branch was
// replayed onto. The bundle is untrusted, as FixPush's is: what it may hold is
// bounded by what the pull request already held, read again here from the head
// GitHub names.
func PullRepairPush(ctx context.Context, in FixPushInput) (string, error) {
	if err := in.Validate(); err != nil {
		return "", err
	}
	bin, err := exec.LookPath("git")
	if err != nil {
		return "", fmt.Errorf("finding git: %w", err)
	}
	if err := checkReadyHead(ctx, in); err != nil {
		return "", err
	}
	before, err := readPullBranch(ctx, bin, in.Repo, in.Expected)
	if err != nil {
		return "", err
	}
	tip, err := fetchIncoming(ctx, bin, in)
	if err != nil {
		return "", err
	}
	defer func() { _, _ = runGit(context.WithoutCancel(ctx), bin, in.Repo, nil, "update-ref", "-d", incomingRef) }()
	if err := checkRepaired(ctx, bin, in, before, tip); err != nil {
		return "", err
	}
	if err := checkReadyHead(ctx, in); err != nil {
		return "", err
	}
	if err := push(ctx, bin, in, tip); err != nil {
		return "", err
	}
	return tip, nil
}

// checkReadyHead is checkHead for a repair, which a closed or drafted pull
// request no longer wants.
func checkReadyHead(ctx context.Context, in FixPushInput) error {
	notReady := false
	read := in.Head
	in.Head = func(ctx context.Context) (FixPushHead, error) {
		head, err := read(ctx)
		notReady = head.NotReady && !head.Merged
		return head, err
	}
	if err := checkHead(ctx, in); err != nil {
		return err
	}
	if notReady {
		return refuse(FixPushNotReady, "the pull request is closed or a draft")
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
	// ours is set when both name the runner, and byGitHub when a bot authored it
	// and GitHub committed it.
	ours     bool
	byGitHub bool
}

// readPullBranch reads the branch at head and refuses it unless every commit since
// it left main, which is HEAD, is a bot's and none changes the .github folder.
func readPullBranch(ctx context.Context, bin, repo, head string) (pullBranch, error) {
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
			if err := checkBranchUpdate(ctx, bin, repo, c); err != nil {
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
	if touchesPath(append(slices.Clone(b.touched), b.files...), githubFolder) {
		return pullBranch{}, refuse(FixPushProtectedPath, "the pull request changes a file under %s", githubFolder)
	}
	return b, nil
}

// checkBranchUpdate refuses a merge on the branch that is not GitHub's own update
// of it: a bot's, committed by GitHub, with nothing in its tree that a clean merge
// does not give. What it brings in from elsewhere than main is judged commit by commit.
func checkBranchUpdate(ctx context.Context, bin, repo string, c branchCommit) error {
	if len(c.parents) != 2 || !c.byGitHub {
		return refuse(FixPushPersonCommit, "merge %s is not a branch update GitHub made", c.sha)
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
// only files the pull request changed, nothing under .github, and no protected
// path or migration other than as merging main gives it.
func checkRepaired(ctx context.Context, bin string, in FixPushInput, before pullBranch, tip string) error {
	mainSHA, err := runGit(ctx, bin, in.Repo, nil, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return fmt.Errorf("reading main: %s", detail(err))
	}
	commits, err := commitsSince(ctx, bin, in.Repo, tip)
	if err != nil {
		return err
	}
	if len(commits) == 0 {
		return refuse(FixPushNotOneCommit, "the repaired branch holds no commit")
	}
	parent := strings.TrimSpace(string(mainSHA))
	for _, c := range commits {
		if len(c.parents) != 1 || c.parents[0] != parent {
			return refuse(FixPushWrongParent, "commit %s does not follow %s", c.sha, parent)
		}
		if !c.ours {
			return refuse(FixPushNotRunner, "the author or committer of %s is not the runner's", c.sha)
		}
		if p, ok := firstOutside(c.changed, before.touched); ok {
			return refuse(FixPushOutsidePull, "commit %s changes %q, which no commit of the pull request did", c.sha, p)
		}
		parent = c.sha
	}
	files, err := branchFiles(ctx, bin, in.Repo, "HEAD", tip)
	if err != nil {
		return err
	}
	if p, ok := firstOutside(files, before.files); ok {
		return refuse(FixPushOutsidePull, "the repaired branch changes %q, which the pull request did not", p)
	}
	if err := checkLockedAsMerged(ctx, bin, in, append(files, before.files...), tip); err != nil {
		return err
	}
	if err := RangeSecrets(ctx, in.Repo, "HEAD.."+tip, in.Secrets); err != nil {
		if errors.Is(err, ErrSecretInBranch) || errors.Is(err, ErrTokenShaped) {
			return refuse(FixPushSecret, "%s", err.Error())
		}
		return err
	}
	return nil
}

// checkLockedAsMerged refuses a protected path or a migration the repair resolved
// or altered: each must read exactly as a clean merge of main into the pull
// request leaves it.
func checkLockedAsMerged(ctx context.Context, bin string, in FixPushInput, changed []string, tip string) error {
	cfg, err := LoadChecksConfig(ctx, in.Repo)
	if err != nil {
		return refuse(FixPushProtectedPath, "the protected paths and migrations could not be read: %v", err)
	}
	// Asked file by file, since a protected entry may be the folder above one.
	locked := slices.DeleteFunc(changed, func(p string) bool {
		return len(cfg.RepairLocked([]string{p})) == 0 && !ChangesChecksConfig([]string{p})
	})
	if len(locked) == 0 {
		return nil
	}
	merged, err := mergeTrees(ctx, bin, in.Repo, "HEAD", in.Expected)
	if err != nil {
		return err
	}
	for _, p := range locked {
		want, err := treeEntry(ctx, bin, in.Repo, merged.tree, p)
		if err != nil {
			return err
		}
		got, err := treeEntry(ctx, bin, in.Repo, tip, p)
		if err != nil {
			return err
		}
		if slices.Contains(merged.conflicts, p) || got != want {
			return refuse(FixPushProtectedPath, "the repair changes the protected path or migration %q", p)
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
			ours:     slices.Equal(f[2:], []string{CommitAuthorName, CommitAuthorEmail, CommitAuthorName, CommitAuthorEmail}),
			byGitHub: botEmail.MatchString(f[3]) && f[5] == githubCommitterEmail}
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
