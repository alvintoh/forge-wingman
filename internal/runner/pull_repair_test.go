package runner

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const (
	pullRepairChecks     = `{"protected":["locked/"]}`
	githubCommitterEmail = "noreply@github.com"
)

// pullRepairFixture is a pull request that conflicts with main: a checkout of main on
// origin/main, with the branch pushed to origin at expected.
type pullRepairFixture struct {
	origin, work       string
	fork, main, expect string
	// unverified is set when GitHub vouches for no commit, whoever it names.
	unverified bool
}

// newPullRepairFixture builds the pull request's branch with branch on top of the one commit main left, then moves main.
func newPullRepairFixture(t *testing.T, branch, onMain func(work string)) pullRepairFixture {
	t.Helper()
	root := t.TempDir()
	f := pullRepairFixture{origin: filepath.Join(root, "origin.git"), work: filepath.Join(root, "work")}
	mustGit(t, root, "init", "-q", "--bare", "-b", "main", f.origin)
	mustGit(t, root, "init", "-q", "-b", "main", f.work)
	writeRepoFile(t, f.work, "conflict.go", "package a // base\n")
	writeRepoFile(t, f.work, "other.go", "package a\n")
	writeRepoFile(t, f.work, "shared.go", "one\n\n\n\n\nlast\n")
	writeRepoFile(t, f.work, "locked/rule.txt", "one\n\n\n\n\nlast\n")
	writeRepoFile(t, f.work, ".wingman/checks.json", pullRepairChecks)
	writeRepoFile(t, f.work, ".github/workflows/ci.yml", "name: ci\n")
	commitAs(t, f.work, "the owner", "owner@example.com", "init")
	f.fork = rev(t, f.work, "HEAD")
	mustGit(t, f.work, "checkout", "-q", "-b", pushBranch)
	branch(f.work)
	f.expect = rev(t, f.work, "HEAD")
	mustGit(t, f.work, "checkout", "-q", "main")
	onMain(f.work)
	f.main = rev(t, f.work, "HEAD")
	mustGit(t, f.work, "remote", "add", "origin", f.origin)
	mustGit(t, f.work, "push", "-q", "origin", "main", pushBranch)
	mustGit(t, f.work, "branch", "-qD", pushBranch)
	return f
}

func featureBranch(t *testing.T) func(string) {
	return func(work string) {
		writeRepoFile(t, work, "conflict.go", "package a // branch\n")
		writeRepoFile(t, work, "feature.go", "package a\n")
		runnerCommit(t, work, "feature")
	}
}

func conflictingMain(t *testing.T) func(string) {
	return func(work string) {
		writeRepoFile(t, work, "conflict.go", "package a // main\n")
		commitAs(t, work, "the owner", "owner@example.com", "main moves")
	}
}

func conflictedPull(t *testing.T) pullRepairFixture {
	return newPullRepairFixture(t, featureBranch(t), conflictingMain(t))
}

// repaired bundles the commits build makes on base as the repair job bundles its branch.
func (f pullRepairFixture) repaired(t *testing.T, base string, build func(work string)) string {
	t.Helper()
	mustGit(t, f.work, "checkout", "-q", "-B", pushBranch, base)
	build(f.work)
	bundle := filepath.Join(t.TempDir(), "rebase-repair.bundle")
	mustGit(t, f.work, "bundle", "create", bundle, "^"+f.fork, pushBranch)
	mustGit(t, f.work, "checkout", "-q", "main")
	mustGit(t, f.work, "branch", "-qD", pushBranch)
	return bundle
}

func goodRepair(t *testing.T) func(string) {
	return func(work string) {
		writeRepoFile(t, work, "conflict.go", "package a // main and branch\n")
		writeRepoFile(t, work, "feature.go", "package a\n")
		runnerCommit(t, work, "feature")
	}
}

// githubMade is GitHub's answer: what its account committed, which it signed unless f says not.
func (f pullRepairFixture) githubMade(ctx context.Context, sha string) (bool, error) {
	email, err := runGit(ctx, "git", f.work, nil, "log", "-1", "--format=%ce", sha)
	return !f.unverified && strings.TrimSpace(string(email)) == githubCommitterEmail, err
}

func (f pullRepairFixture) input(bundle string) FixPushInput {
	return FixPushInput{GitHubMade: f.githubMade, Repo: f.work, Bundle: bundle, Branch: pushBranch, Expected: f.expect, Remote: "origin",
		Head: func(context.Context) (FixPushHead, error) {
			return FixPushHead{Ref: pushBranch, Base: "main", SHA: f.expect}, nil
		}}
}

func (f pullRepairFixture) wantUnpushed(t *testing.T) {
	t.Helper()
	if got := rev(t, f.origin, "refs/heads/"+pushBranch); got != f.expect {
		t.Errorf("origin's branch moved to %s", got)
	}
	if out := mustGit(t, f.work, "for-each-ref", incomingRef); out != "" {
		t.Errorf("the throwaway ref is left behind: %s", out)
	}
}

func TestPreparePullRepairBundlesTheBranchAndMainARepairStartsFrom(t *testing.T) {
	f := conflictedPull(t)
	out := filepath.Join(t.TempDir(), "repair")
	got, err := PreparePullRepair(context.Background(), PullRepairInput{Repo: f.work, Branch: pushBranch, Expected: f.expect, OutDir: out, GitHubMade: f.githubMade})
	if err != nil {
		t.Fatal(err)
	}
	if !got.Conflicts || got.BranchRun != "100" {
		t.Errorf("prepared = %+v, want a conflict of run 100's branch", got)
	}
	if heads := mustGit(t, f.work, "bundle", "list-heads", got.Bundle); strings.TrimSpace(heads) != f.expect+" refs/heads/"+pushBranch {
		t.Errorf("the branch bundle lists %q", heads)
	}
	// The repair reads both in a shallow checkout of main.
	clone := filepath.Join(t.TempDir(), "clone")
	mustGit(t, t.TempDir(), "clone", "-q", "--depth=1", "file://"+f.origin, clone)
	mustGit(t, clone, "fetch", "-q", got.MainBundle, "+"+repairMainRef+":"+repairMainRef)
	if sha := rev(t, clone, repairMainRef); sha != f.main {
		t.Errorf("the main bundle carries %s, want %s", sha, f.main)
	}
}

func TestPreparePullRepairHasNothingToDoOnceTheConflictIsGone(t *testing.T) {
	f := newPullRepairFixture(t, featureBranch(t), func(string) {})
	out := filepath.Join(t.TempDir(), "repair")
	got, err := PreparePullRepair(context.Background(), PullRepairInput{Repo: f.work, Branch: pushBranch, Expected: f.expect, OutDir: out, GitHubMade: f.githubMade})
	if err != nil || got.Conflicts {
		t.Fatalf("prepared = %+v, %v, want no conflict", got, err)
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Errorf("bundles were written for a branch that merges: %v", err)
	}
}

func TestPreparePullRepairNamesOnlyARunsBranch(t *testing.T) {
	f := conflictedPull(t)
	for _, branch := range []string{"", "feat/x", "wingman/abc-12", "wingman/abc-12-x-1", "other/abc-12-100-1", "wingman/abc-12-100-1\n"} {
		if got, err := PreparePullRepair(context.Background(), PullRepairInput{Repo: f.work, Branch: branch, Expected: f.expect, OutDir: t.TempDir(), GitHubMade: f.githubMade}); err == nil {
			t.Errorf("branch %q was prepared: %+v", branch, got)
		}
	}
}

// What no repair may touch is refused before the agent runs and again before the push.
func TestAPullRequestAPersonOrAWorkflowIsInIsNeverRepaired(t *testing.T) {
	edit := func(work, file string) { writeRepoFile(t, work, file, "changed\n") }
	merge := func(t *testing.T, work, author, email, committer string, touch bool) {
		t.Helper()
		mustGit(t, work, "checkout", "-q", "main")
		writeRepoFile(t, work, "other.go", "package a // moved\n")
		commitAs(t, work, "the owner", "owner@example.com", "main moves once")
		mustGit(t, work, "checkout", "-q", pushBranch)
		mustGit(t, work, "-c", "user.name=x", "-c", "user.email=x@example.com", "merge", "-q", "--no-ff", "--no-commit", "main")
		if touch {
			writeRepoFile(t, work, "feature.go", "package a // slipped in\n")
			mustGit(t, work, "add", "--all")
		}
		mustGit(t, work, "-c", "user.name=GitHub", "-c", "user.email="+committer, "commit", "-q", "--author="+author+" <"+email+">", "-m", "update")
	}
	side := func(commit func(t *testing.T, work string)) func(*testing.T, string) {
		return func(t *testing.T, work string) {
			mustGit(t, work, "checkout", "-q", "-b", "side", "main")
			edit(work, "other.go")
			commit(t, work)
			mustGit(t, work, "checkout", "-q", pushBranch)
			mustGit(t, work, "-c", "user.name=GitHub", "-c", "user.email="+githubCommitterEmail, "merge", "-q", "--no-ff", "-m", "update", "side")
		}
	}
	for name, tt := range map[string]struct {
		then func(t *testing.T, work string)
		want FixPushReason
		// unverified is GitHub vouching for none of it.
		unverified bool
	}{
		"a person's commit": {then: func(t *testing.T, work string) {
			edit(work, "feature.go")
			commitAs(t, work, "the owner", "owner@example.com", "by hand")
		}, want: FixPushPersonCommit},
		"a runner commit a person amended": {then: func(t *testing.T, work string) {
			edit(work, "feature.go")
			mustGit(t, work, "add", "--all")
			mustGit(t, work, "-c", "user.name=the owner", "-c", "user.email=owner@example.com", "commit", "-q",
				"--author="+CommitAuthorName+" <"+CommitAuthorEmail+">", "-m", "amended")
		}, want: FixPushPersonCommit},
		"a person's commit, reverted since": {then: func(t *testing.T, work string) {
			edit(work, "feature.go")
			commitAs(t, work, "the owner", "owner@example.com", "by hand")
			writeRepoFile(t, work, "feature.go", "package a\n")
			runnerCommit(t, work, "back")
		}, want: FixPushPersonCommit},
		"a merge made by hand": {then: func(t *testing.T, work string) {
			merge(t, work, CommitAuthorName, CommitAuthorEmail, "owner@example.com", false)
		}, want: FixPushPersonCommit},
		"a merge naming GitHub its committer": {then: func(t *testing.T, work string) {
			merge(t, work, "the owner", "owner@example.com", githubCommitterEmail, false)
		}, want: FixPushPersonCommit, unverified: true},
		"a branch update edited by hand": {then: func(t *testing.T, work string) {
			merge(t, work, "the owner", "owner@example.com", githubCommitterEmail, true)
		}, want: FixPushPersonCommit},
		"a merge of a person's work main never held": {then: side(func(t *testing.T, work string) {
			commitAs(t, work, "the owner", "owner@example.com", "side")
		}), want: FixPushPersonCommit},
		"a merge of the runner's work main never held": {then: side(func(t *testing.T, work string) {
			runnerCommit(t, work, "side")
		}), want: FixPushPersonCommit},
		"a workflow edit in other letters": {then: func(t *testing.T, work string) {
			edit(work, ".GitHub/workflows/ci.yml")
			runnerCommit(t, work, "ci")
		}, want: FixPushProtectedPath},
		"a workflow edit": {then: func(t *testing.T, work string) { edit(work, ".github/workflows/ci.yml"); runnerCommit(t, work, "ci") }, want: FixPushProtectedPath},
		"a workflow edit taken back": {then: func(t *testing.T, work string) {
			edit(work, ".github/workflows/ci.yml")
			runnerCommit(t, work, "ci")
			writeRepoFile(t, work, ".github/workflows/ci.yml", "name: ci\n")
			runnerCommit(t, work, "back")
		}, want: FixPushProtectedPath},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPullRepairFixture(t, func(work string) { featureBranch(t)(work); tt.then(t, work) }, conflictingMain(t))
			f.unverified = tt.unverified
			_, err := PreparePullRepair(context.Background(), PullRepairInput{Repo: f.work, Branch: pushBranch, Expected: f.expect, OutDir: t.TempDir(), GitHubMade: f.githubMade})
			wantRefusal(t, err, tt.want)
			_, err = PullRepairPush(context.Background(), f.input(f.repaired(t, "main", goodRepair(t))))
			wantRefusal(t, err, tt.want)
			f.wantUnpushed(t)
		})
	}
	for name, by := range map[string][2]string{"the bot": {CommitAuthorName, CommitAuthorEmail}, "the owner": {"the owner", "owner@example.com"}} {
		t.Run("GitHub's branch update asked for by "+name, func(t *testing.T) {
			f := newPullRepairFixture(t, func(work string) {
				featureBranch(t)(work)
				merge(t, work, by[0], by[1], githubCommitterEmail, false)
			}, conflictingMain(t))
			got, err := PreparePullRepair(context.Background(), PullRepairInput{Repo: f.work, Branch: pushBranch, Expected: f.expect, OutDir: t.TempDir(), GitHubMade: f.githubMade})
			if err != nil || !got.Conflicts {
				t.Fatalf("prepared = %+v, %v, want a conflict to repair", got, err)
			}
			if _, err := PullRepairPush(context.Background(), f.input(f.repaired(t, "main", goodRepair(t)))); err != nil {
				t.Errorf("push = %v, want it repaired", err)
			}
		})
	}
}

// Nothing a repair may not resolve is handed to an agent to try.
func TestPreparePullRepairRefusesAConflictInAProtectedPath(t *testing.T) {
	f := newPullRepairFixture(t, func(work string) {
		writeRepoFile(t, work, "locked/rule.txt", "branch\n")
		featureBranch(t)(work)
	}, func(work string) {
		writeRepoFile(t, work, "locked/rule.txt", "main\n")
		conflictingMain(t)(work)
	})
	out := filepath.Join(t.TempDir(), "repair")
	_, err := PreparePullRepair(context.Background(), PullRepairInput{Repo: f.work, Branch: pushBranch, Expected: f.expect, OutDir: out, GitHubMade: f.githubMade})
	wantRefusal(t, err, FixPushProtectedPath)
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Errorf("bundles were written for it: %v", err)
	}
}

func TestPullRepairPushPushesTheRepairedBranchUnderALease(t *testing.T) {
	f := conflictedPull(t)
	pushed, err := PullRepairPush(context.Background(), f.input(f.repaired(t, "main", goodRepair(t))))
	if err != nil {
		t.Fatal(err)
	}
	sha := pushed.SHA
	if want := "An agent resolved a conflict with main at " + f.main + " in `conflict.go`."; pushed.Note() != want {
		t.Errorf("note = %q, want %q", pushed.Note(), want)
	}
	if got := rev(t, f.origin, "refs/heads/"+pushBranch); got != sha {
		t.Errorf("origin at %s, want the pushed %s", got, sha)
	}
	if parent := rev(t, f.origin, sha+"^"); parent != f.main {
		t.Errorf("the repaired branch starts from %s, want main %s", parent, f.main)
	}
	if out := mustGit(t, f.work, "for-each-ref", incomingRef); out != "" {
		t.Errorf("the throwaway ref is left behind: %s", out)
	}
}

func TestPullRepairPushRefusesWhatThePullRequestDidNotHold(t *testing.T) {
	good := goodRepair(t)
	also := func(file, body string) func(string) {
		return func(work string) { writeRepoFile(t, work, file, body); good(work) }
	}
	const key = "sk-provider-key-0123456789"
	for name, tt := range map[string]struct {
		base  string
		build func(work string)
		set   func(*FixPushInput)
		want  FixPushReason
	}{
		"another file":    {build: also("other.go", "package a // also\n"), want: FixPushOutsidePull},
		"a new file":      {build: also("new.go", "package a\n"), want: FixPushOutsidePull},
		"a workflow edit": {build: also(".github/workflows/ci.yml", "name: mine\n"), want: FixPushOutsidePull},
		"the checks file": {build: also(".wingman/checks.json", "{}"), want: FixPushOutsidePull},
		"a deleted file":  {build: func(work string) { _ = os.Remove(filepath.Join(work, "other.go")); good(work) }, want: FixPushOutsidePull},
		"a file added then taken back": {build: func(work string) {
			also(".github/workflows/new.yml", "name: new\n")(work)
			_ = os.RemoveAll(filepath.Join(work, ".github/workflows/new.yml"))
			runnerCommit(t, work, "back")
		}, want: FixPushOutsidePull},
		"a person's name": {build: func(work string) {
			writeRepoFile(t, work, "feature.go", "package a\n")
			commitAs(t, work, "the owner", "owner@example.com", "feature")
		}, want: FixPushNotRunner},
		"another base": {base: "main~1", build: good, want: FixPushWrongParent},
		"a merge": {build: func(work string) {
			good(work)
			mustGit(t, work, "checkout", "-q", "-b", "side", "main")
			writeRepoFile(t, work, "feature.go", "package a\n")
			runnerCommit(t, work, "side")
			mustGit(t, work, "checkout", "-q", pushBranch)
			mustGit(t, work, "-c", "user.name="+CommitAuthorName, "-c", "user.email="+CommitAuthorEmail, "merge", "-q", "--no-ff", "-m", "merge", "side")
		}, want: FixPushWrongParent},
		"no commit":    {base: "main", build: func(work string) { mustGit(t, work, "reset", "-q", "--hard", "main") }, want: FixPushNotOneCommit},
		"a secret":     {build: also("feature.go", ""), set: func(in *FixPushInput) { in.Secrets = []string{key} }, want: FixPushSecret},
		"another ref":  {build: good, set: func(in *FixPushInput) { in.Branch = "wingman/abc-12-100-2" }, want: FixPushWrongBranch},
		"a moved head": {build: good, set: headAt(FixPushHead{Ref: pushBranch, Base: "main", SHA: strings.Repeat("a", 40)}), want: FixPushHeadMoved},
		"a merged pull request": {build: good, set: func(in *FixPushInput) {
			headAt(FixPushHead{Ref: pushBranch, Base: "main", SHA: in.Expected, Merged: true, NotReady: true})(in)
		},
			want: FixPushMerged},
		"another base now": {build: good, set: func(in *FixPushInput) {
			headAt(FixPushHead{Ref: pushBranch, Base: "release", SHA: in.Expected})(in)
		}, want: FixPushNotReady},
		"auto-merge requested": {build: good, set: func(in *FixPushInput) {
			headAt(FixPushHead{Ref: pushBranch, Base: "main", SHA: in.Expected, AutoMerge: true})(in)
		}, want: FixPushAutoMerge},
		"a symlink": {build: func(work string) {
			_ = os.Remove(filepath.Join(work, "conflict.go"))
			if err := os.Symlink("feature.go", filepath.Join(work, "conflict.go")); err != nil {
				t.Error(err)
			}
			writeRepoFile(t, work, "feature.go", "package a\n")
			runnerCommit(t, work, "feature")
		}, want: FixPushAlteredMerge},
		"a submodule": {build: func(work string) {
			writeRepoFile(t, work, "feature.go", "package a\n")
			mustGit(t, work, "add", "feature.go")
			mustGit(t, work, "update-index", "--cacheinfo", gitlinkMode+","+rev(t, work, "HEAD")+",conflict.go")
			mustGit(t, work, "-c", "user.name="+CommitAuthorName, "-c", "user.email="+CommitAuthorEmail, "commit", "-qm", "feature")
			mustGit(t, work, "reset", "-q", "--hard")
		}, want: FixPushAlteredMerge},
		"a draft": {build: good, set: func(in *FixPushInput) {
			headAt(FixPushHead{Ref: pushBranch, Base: "main", SHA: in.Expected, NotReady: true})(in)
		}, want: FixPushNotReady},
	} {
		t.Run(name, func(t *testing.T) {
			f := conflictedPull(t)
			build := tt.build
			if name == "a secret" {
				build = func(work string) {
					writeRepoFile(t, work, "feature.go", "package a\n")
					writeRepoFile(t, work, "conflict.go", "package a // "+key+"\n")
					runnerCommit(t, work, "feature")
				}
			}
			base := tt.base
			if base == "" {
				base = "main"
			}
			in := f.input(f.repaired(t, base, build))
			if tt.set != nil {
				tt.set(&in)
			}
			pushes := gitPushes(t)
			_, err := PullRepairPush(context.Background(), in)
			wantRefusal(t, err, tt.want)
			if n := pushes(); n != 0 {
				t.Errorf("git pushed %d times", n)
			}
			f.wantUnpushed(t)
		})
	}
}

func headAt(head FixPushHead) func(*FixPushInput) {
	return func(in *FixPushInput) {
		in.Head = func(context.Context) (FixPushHead, error) { return head, nil }
	}
}

// The head is read again just before the push, and the lease covers what is left.
func TestPullRepairPushLeavesAHeadThatMovedDuringTheRepair(t *testing.T) {
	f := conflictedPull(t)
	for want, then := range map[FixPushReason]FixPushHead{
		FixPushHeadMoved: {Ref: pushBranch, Base: "main", SHA: f.main},
		FixPushNotReady:  {Ref: pushBranch, Base: "release", SHA: f.expect},
		FixPushAutoMerge: {Ref: pushBranch, Base: "main", SHA: f.expect, AutoMerge: true},
	} {
		in, reads := f.input(f.repaired(t, "main", goodRepair(t))), 0
		in.Head = func(context.Context) (FixPushHead, error) {
			if reads++; reads > 1 {
				return then, nil
			}
			return FixPushHead{Ref: pushBranch, Base: "main", SHA: f.expect}, nil
		}
		_, err := PullRepairPush(context.Background(), in)
		wantRefusal(t, err, want)
		f.wantUnpushed(t)
	}

	in := f.input(f.repaired(t, "main", goodRepair(t)))
	mustGit(t, f.origin, "update-ref", "refs/heads/"+pushBranch, f.main)
	_, err := PullRepairPush(context.Background(), in)
	wantRefusal(t, err, FixPushLeaseLost)
	if got := rev(t, f.origin, "refs/heads/"+pushBranch); got != f.main {
		t.Errorf("the other push was overwritten with %s", got)
	}
}

// A protected path the pull request edits reads after a repair as a plain merge leaves it.
func TestPullRepairPushTakesAProtectedPathOnlyAsAMergeGivesIt(t *testing.T) {
	edits := func(work string) {
		writeRepoFile(t, work, "locked/rule.txt", "branch\n\n\n\n\nlast\n")
		featureBranch(t)(work)
	}
	repair := func(rule string) func(string) {
		return func(work string) { writeRepoFile(t, work, "locked/rule.txt", rule); goodRepair(t)(work) }
	}
	for name, tt := range map[string]struct {
		mainRule, rule string
		refused        bool
	}{
		"as merged":                {"one\n\n\n\n\nmain\n", "branch\n\n\n\n\nmain\n", false},
		"with more in it":          {"one\n\n\n\n\nmain\n", "branch\n\nmore\n\n\nmain\n", true},
		"the pull's edit dropped":  {"one\n\n\n\n\nmain\n", "one\n\n\n\n\nmain\n", true},
		"resolved by the repair":   {"main\n\n\n\n\nlast\n", "branch and main\n\n\n\n\nlast\n", true},
		"kept where main drops it": {"", "branch\n\n\n\n\nlast\n", true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPullRepairFixture(t, edits, func(work string) {
				if writeRepoFile(t, work, "locked/rule.txt", tt.mainRule); tt.mainRule == "" {
					mustGit(t, work, "rm", "-q", "-f", "locked/rule.txt")
				}
				conflictingMain(t)(work)
			})
			_, err := PullRepairPush(context.Background(), f.input(f.repaired(t, "main", repair(tt.rule))))
			if !tt.refused {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			wantRefusal(t, err, FixPushProtectedPath)
			f.wantUnpushed(t)
		})
	}
}

// Main's own edit of a file that merges cleanly is not the repair's to undo; a generated file is
// written again by the gates, as in any repair.
func TestPullRepairPushLeavesWhatMergesCleanlyAsTheMergeGivesIt(t *testing.T) {
	const generates = `{"protected":["locked/"],"gates":[{"name":"g","argv":["true"]}],"generate":{"argv":["gen"]},"generated":["shared.go"]}`
	for name, tt := range map[string]struct {
		shared, checks string
		want           FixPushReason
	}{
		"as merged":               {shared: "branch\n\n\n\n\nmain\n", checks: pullRepairChecks},
		"main's edit undone":      {shared: "branch\n\n\n\n\nlast\n", checks: pullRepairChecks, want: FixPushAlteredMerge},
		"something more in it":    {shared: "branch\n\nmore\n\n\nmain\n", checks: pullRepairChecks, want: FixPushAlteredMerge},
		"the pull's edit dropped": {shared: "one\n\n\n\n\nmain\n", checks: pullRepairChecks, want: FixPushAlteredMerge},
		"a generated file":        {shared: "generated\n", checks: generates},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPullRepairFixture(t, func(work string) {
				writeRepoFile(t, work, "shared.go", "branch\n\n\n\n\nlast\n")
				featureBranch(t)(work)
			}, func(work string) {
				writeRepoFile(t, work, "shared.go", "one\n\n\n\n\nmain\n")
				writeRepoFile(t, work, ".wingman/checks.json", tt.checks)
				conflictingMain(t)(work)
			})
			_, err := PullRepairPush(context.Background(), f.input(f.repaired(t, "main", func(work string) {
				writeRepoFile(t, work, "shared.go", tt.shared)
				goodRepair(t)(work)
			})))
			if tt.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			wantRefusal(t, err, tt.want)
			f.wantUnpushed(t)
		})
	}
}

func TestPullRepairPushKeepsASymlinkThePullRequestHeld(t *testing.T) {
	link := func(work, to string) {
		_ = os.Remove(filepath.Join(work, "link"))
		if err := os.Symlink(to, filepath.Join(work, "link")); err != nil {
			t.Fatal(err)
		}
	}
	f := newPullRepairFixture(t, func(work string) { link(work, "conflict.go"); featureBranch(t)(work) },
		func(work string) { link(work, "other.go"); conflictingMain(t)(work) })
	if _, err := PullRepairPush(context.Background(), f.input(f.repaired(t, "main", func(work string) {
		link(work, "feature.go")
		goodRepair(t)(work)
	}))); err != nil {
		t.Error(err)
	}
}

func TestAPushedRepairNamesOnlySoManyFiles(t *testing.T) {
	if got := (PushedRepair{Main: "m"}).Note(); got != "" {
		t.Errorf("note = %q with nothing resolved", got)
	}
	got := PushedRepair{Main: "m", Resolved: slices.Repeat([]string{"a.go"}, maxResolvedNamed+2)}.Note()
	if strings.Count(got, "`a.go`") != maxResolvedNamed || !strings.HasSuffix(got, " and 2 more.") {
		t.Errorf("note = %q", got)
	}
}

// What the pull request took back is no longer its change, and the checks file is the owner's whoever edited it.
func TestPullRepairPushBoundsTheRepairByTheWholePullRequest(t *testing.T) {
	for name, tt := range map[string]struct {
		file, edited, left, repaired string
		want                         FixPushReason
	}{
		"a file the pull request put back": {"other.go", "package a // tried\n", "package a\n", "package a // again\n", FixPushOutsidePull},
		"its edit of the checks file":      {ChecksConfigPath, `{"protected":["locked/","app/"]}`, `{"protected":["locked/","app/"]}`, `{"protected":["app/"]}`, FixPushProtectedPath},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPullRepairFixture(t, func(work string) {
				writeRepoFile(t, work, tt.file, tt.edited)
				featureBranch(t)(work)
				writeRepoFile(t, work, tt.file, tt.left)
				writeRepoFile(t, work, "feature.go", "package a // done\n")
				runnerCommit(t, work, "done")
			}, conflictingMain(t))
			_, err := PullRepairPush(context.Background(), f.input(f.repaired(t, "main", func(work string) {
				writeRepoFile(t, work, tt.file, tt.repaired)
				goodRepair(t)(work)
			})))
			wantRefusal(t, err, tt.want)
			f.wantUnpushed(t)
		})
	}
}

// A bundle may list more than it should, and a tag in it never reaches the checkout.
func TestPullRepairPushTakesOneHeadAndNoTags(t *testing.T) {
	f := conflictedPull(t)
	bundle := f.repaired(t, "main", goodRepair(t))
	mustGit(t, f.work, "fetch", "-q", bundle, "refs/heads/"+pushBranch+":refs/heads/"+pushBranch)
	mustGit(t, f.work, "-c", "user.name=x", "-c", "user.email=x@example.com", "tag", "-a", "-m", "x", "v9", pushBranch)
	two := filepath.Join(t.TempDir(), "two.bundle")
	mustGit(t, f.work, "bundle", "create", two, "^"+f.fork, pushBranch, "v9")
	mustGit(t, f.work, "tag", "-d", "v9")
	mustGit(t, f.work, "branch", "-qD", pushBranch)
	if _, err := PullRepairPush(context.Background(), f.input(two)); err == nil {
		t.Error("a bundle of two heads was pushed")
	}
	f.wantUnpushed(t)
	if tags := mustGit(t, f.work, "tag"); tags != "" {
		t.Errorf("the bundle's tags reached the checkout: %s", tags)
	}
}

// The prepared bundles and the repair's own job fit together.
func TestThePreparedBundlesAreTheOnesTheRepairReads(t *testing.T) {
	yml, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "rebase-repair.yml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{repairBranchBundle, repairMainBundle, repairMainRef} {
		if !strings.Contains(string(yml), want) {
			t.Errorf("rebase-repair.yml never reads %q", want)
		}
	}
	if !slices.Contains(strings.Fields(string(yml)), `"$BRANCH_RUN"`) {
		t.Error("rebase-repair.yml does not pass the branch's own run")
	}
}

// The three jobs hold one branch between them: what the first bundles the repair resolves, and what
// the repair writes the push takes.
func TestAConflictingPullRequestIsPreparedResolvedAndPushed(t *testing.T) {
	// The second commit does not conflict, so the repair replays it unread.
	f := newPullRepairFixture(t, func(work string) {
		featureBranch(t)(work)
		writeRepoFile(t, work, "feature.go", "package a // more\n")
		runnerCommit(t, work, "more")
	}, conflictingMain(t))
	prepared, err := PreparePullRepair(context.Background(), PullRepairInput{Repo: f.work, Branch: pushBranch, Expected: f.expect, OutDir: t.TempDir(), GitHubMade: f.githubMade})
	if err != nil {
		t.Fatal(err)
	}
	// The repair's own checkout is another job's, and never held the branch.
	checkout := filepath.Join(t.TempDir(), "checkout")
	mustGit(t, t.TempDir(), "clone", "-q", "--single-branch", "-b", "main", f.origin, checkout)
	deps, _, _ := testDeps(validObjects(), &fakeAgent{})
	deps.Agent = &fakeAgent{edit: edit("conflict.go", "package a // main and branch\n")}
	deps.RepairGates = func(context.Context, string) (string, string, error) { return "", "", nil }
	res, err := RebaseRepairJob(context.Background(), deps, testConfig(t, checkout), RebaseRepairInput{Bundle: prepared.Bundle, Branch: pushBranch,
		RunID: prepared.BranchRun, Remote: prepared.MainBundle, Base: repairMainRef, OutDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	pushed, err := PullRepairPush(context.Background(), f.input(res.Bundle))
	if err != nil {
		t.Fatal(err)
	}
	if got := mustGit(t, f.origin, "log", "--format=%s %ae %ce", f.main+".."+pushBranch); got !=
		"more "+CommitAuthorEmail+" "+CommitAuthorEmail+"\nfeature "+CommitAuthorEmail+" "+CommitAuthorEmail+"\n" {
		t.Errorf("the pushed branch %s holds:\n%s", pushed.SHA, got)
	}
	if got := mustGit(t, f.origin, "show", pushBranch+":conflict.go"); got != "package a // main and branch\n" {
		t.Errorf("conflict.go = %q, want the resolution", got)
	}
}
