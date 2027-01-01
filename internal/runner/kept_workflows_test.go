package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const (
	heldCI     = workflowsDir + "/ci.yml"
	calledFile = workflowsDir + "/gates.yml"
	deepFile   = workflowsDir + "/deep.yml"
	freeFile   = workflowsDir + "/notes.yml"
	runFile    = workflowsDir + "/run.yml"
	heldChecks = `{"gates":[{"name":"ok","argv":["true"]}],"held_workflows":["` + heldCI + `"]}`
	openChecks = `{"gates":[{"name":"ok","argv":["true"]}]}`
)

// listedRepo is a repository with checks as its checks file, whose ci.yml calls
// gates.yml, which calls deep.yml, beside a notes.yml nothing calls.
func listedRepo(t *testing.T, checks string) string {
	t.Helper()
	repo := initRepo(t)
	for name, content := range map[string]string{
		heldCI:           "on: push\njobs:\n  a:\n    uses: ./" + calledFile + "\n",
		calledFile:       "on: workflow_call\njobs:\n  a:\n    uses: \"$/" + deepFile + "\"\n",
		deepFile:         "on: workflow_call\n",
		freeFile:         "on: issues\n",
		runFile:          "on: issues\n",
		ChecksConfigPath: checks,
	} {
		writeWorkflowFile(t, repo, name, content)
	}
	if err := os.Chmod(filepath.Join(repo, runFile), 0o755); err != nil {
		t.Fatal(err)
	}
	commitAll(t, repo, "workflows")
	return repo
}

func putFile(name, content string) func(dir string) error {
	return func(dir string) error {
		file := filepath.Join(dir, filepath.FromSlash(name))
		return errors.Join(os.MkdirAll(filepath.Dir(file), 0o755), os.WriteFile(file, []byte(content), 0o644))
	}
}

func inTurn(edits ...func(dir string) error) func(dir string) error {
	return func(dir string) error {
		for _, e := range edits {
			if err := e(dir); err != nil {
				return err
			}
		}
		return nil
	}
}

func droppedNames(sum Summary) []string {
	names := workflowPaths(sum.WorkflowChanges)
	slices.Sort(names)
	return names
}

func TestBuildKeepsOnlyTheWorkflowEditsTheListAllows(t *testing.T) {
	commits := func(dir string) error {
		mustGit(t, dir, "add", "-A", "-f")
		mustGit(t, dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "own")
		return nil
	}
	rename := func(from, to string) func(string) error {
		return func(dir string) error { return os.Rename(filepath.Join(dir, from), filepath.Join(dir, to)) }
	}
	remove := func(name string) func(string) error {
		return func(dir string) error { return os.Remove(filepath.Join(dir, name)) }
	}
	twin := workflowsDir + "/CI.yml"
	for name, tt := range map[string]struct {
		checks        string
		edit          func(dir string) error
		kept, dropped []string
	}{
		"an unlisted file":                 {heldChecks, putFile(freeFile, "on: push\n"), []string{freeFile}, nil},
		"an unlisted file it committed":    {heldChecks, inTurn(putFile(freeFile, "on: push\n"), commits), []string{freeFile}, nil},
		"a new file":                       {heldChecks, putFile(workflowsDir+"/new.yaml", "on: push\n"), []string{workflowsDir + "/new.yaml"}, nil},
		"a new file git ignores":           {heldChecks, inTurn(putFile(".gitignore", "new.yml\n"), putFile(workflowsDir+"/new.yml", "on: push\n")), []string{workflowsDir + "/new.yml"}, nil},
		"a deleted file":                   {heldChecks, remove(freeFile), []string{freeFile}, nil},
		"a renamed file":                   {heldChecks, rename(freeFile, workflowsDir+"/b.yml"), []string{workflowsDir + "/b.yml", freeFile}, nil},
		"a held file":                      {heldChecks, putFile(heldCI, "on: issues\n"), nil, []string{heldCI}},
		"a held file beside an unlisted":   {heldChecks, inTurn(putFile(heldCI, "on: issues\n"), putFile(freeFile, "on: push\n")), []string{freeFile}, []string{heldCI}},
		"a held file beside a deletion":    {heldChecks, inTurn(putFile(heldCI, "on: issues\n"), remove(freeFile)), []string{freeFile}, []string{heldCI}},
		"a held file deleted":              {heldChecks, remove(heldCI), nil, []string{heldCI}},
		"a held file renamed":              {heldChecks, rename(heldCI, workflowsDir+"/b.yml"), []string{workflowsDir + "/b.yml"}, []string{heldCI}},
		"a held file's letter-case twin":   {heldChecks, putFile(twin, "on: push\n"), nil, []string{twin}},
		"a file a held one calls":          {heldChecks, putFile(calledFile, "on: push\n"), nil, []string{calledFile}},
		"a file called at one remove":      {heldChecks, putFile(deepFile, "on: push\n"), nil, []string{deepFile}},
		"a file the held one stops naming": {heldChecks, inTurn(putFile(heldCI, "on: push\n"), putFile(calledFile, "on: push\n")), nil, []string{heldCI, calledFile}},
		"a subfolder":                      {heldChecks, putFile(workflowsDir+"/sub/a.yml", "on: push\n"), nil, []string{workflowsDir + "/sub/a.yml"}},
		"a name the list cannot hold":      {heldChecks, putFile(workflowsDir+"/a b.yml", "on: push\n"), nil, []string{workflowsDir + "/a b.yml"}},
		"an executable file made plain":    {heldChecks, func(dir string) error { return os.Chmod(filepath.Join(dir, runFile), 0o644) }, nil, []string{runFile}},
		"a file made a folder": {heldChecks, inTurn(remove(freeFile), putFile(freeFile+"/x.yml", "on: push\n")),
			nil, []string{freeFile, freeFile + "/x.yml"}},
		"a file made a folder beside an edit": {heldChecks, inTurn(remove(freeFile), putFile(freeFile+"/x.yml", "on: push\n"), putFile(workflowsDir+"/new.yml", "on: push\n")),
			[]string{workflowsDir + "/new.yml"}, []string{freeFile, freeFile + "/x.yml"}},
		"an executable file": {heldChecks, func(dir string) error { return os.Chmod(filepath.Join(dir, freeFile), 0o755) }, nil, []string{freeFile}},
		"a symlink": {heldChecks, inTurn(remove(freeFile), func(dir string) error { return os.Symlink("ci.yml", filepath.Join(dir, freeFile)) }),
			nil, []string{freeFile}},
		"its own list": {heldChecks, inTurn(putFile(ChecksConfigPath, strings.Replace(heldChecks, heldCI, freeFile, 1)), putFile(heldCI, "on: issues\n")),
			nil, []string{heldCI}},
		"no list": {openChecks, putFile(freeFile, "on: push\n"), nil, []string{freeFile}},
	} {
		t.Run(name, func(t *testing.T) {
			repo := listedRepo(t, tt.checks)
			deps, _, reported := testDeps(validObjects(), &fakeAgent{edit: inTurn(putFile("version.go", "package x\n"), tt.edit)})
			res, err := Build(context.Background(), deps, testConfig(t, repo))
			if err != nil {
				t.Fatal(err)
			}
			changed := strings.Fields(mustGit(t, repo, "diff", "--name-only", "--no-renames", "main", res.Branch, "--", workflowsDir))
			if !slices.Equal(changed, tt.kept) {
				t.Errorf("the branch changes %q, want %q", changed, tt.kept)
			}
			if got := droppedNames(reported.last(t)); !slices.Equal(got, tt.dropped) {
				t.Errorf("dropped %q, want %q", got, tt.dropped)
			}
		})
	}
}

func TestABuildThatOnlyEditsAnAllowedWorkflowIsNotStopped(t *testing.T) {
	repo := listedRepo(t, heldChecks)
	deps, _, reported := testDeps(validObjects(), &fakeAgent{edit: putFile(freeFile, "on: push\n")})
	res, err := Build(context.Background(), deps, testConfig(t, repo))
	if err != nil {
		t.Fatal(err)
	}
	if got := branchFile(t, repo, res.Branch, freeFile); got != "on: push\n" || len(reported.last(t).WorkflowChanges) != 0 {
		t.Fatalf("%s = %q, dropped %+v", freeFile, got, reported.last(t).WorkflowChanges)
	}
}

func TestSecondTryKeepsAFirstTryThatOnlyEditedAnAllowedWorkflow(t *testing.T) {
	deps, _, reported := testDeps(validObjects(), triesAgent(t,
		buildTry{edit: putFile(freeFile, "on: push\n"), events: stalledEvents},
		buildTry{edit: putFile(freeFile, "on: issues\n")}))
	c := testConfig(t, listedRepo(t, heldChecks))
	res, err := Build(context.Background(), deps, c)
	if err != nil {
		t.Fatal(err)
	}
	assertFirstTryKept(t, c, res, reported.last(t), SecondTryWorse)
	if got := branchFile(t, c.Repo, res.Branch, freeFile); got != "on: push\n" {
		t.Fatalf("%s = %q, want the first try's edit", freeFile, got)
	}
}

func TestAWorkflowsFolderReplacedByALinkKeepsNoEdit(t *testing.T) {
	repo := listedRepo(t, heldChecks)
	wt := fixWorktree(t, repo)
	wt.heldWorkflows = []string{heldCI}
	outside := t.TempDir()
	writeWorkflowFile(t, outside, "notes.yml", "on: push\n")
	folder := filepath.Join(wt.Dir, filepath.FromSlash(workflowsDir))
	if err := errors.Join(os.RemoveAll(folder), os.Symlink(outside, folder)); err != nil {
		t.Fatal(err)
	}
	deps, _, _ := testDeps(validObjects(), &fakeAgent{})
	var sum Summary
	if _, err := dropWorkflowChanges(context.Background(), deps, testConfig(t, repo), wt, &sum); err != nil {
		t.Fatal(err)
	}
	if out := mustGit(t, wt.Dir, "status", "--porcelain"); out != "" {
		t.Fatalf("left %q, want the base's own folder", out)
	}
	if b, err := os.ReadFile(filepath.Join(outside, "notes.yml")); err != nil || string(b) != "on: push\n" {
		t.Fatalf("the link's target = %q, %v, want it untouched", b, err)
	}
}

func TestAnIgnoredWorkflowIsStillCommittedOnceAHeldOneIsPutBack(t *testing.T) {
	repo := listedRepo(t, heldChecks)
	wt := fixWorktree(t, repo)
	wt.heldWorkflows = []string{heldCI}
	added := workflowsDir + "/new.yml"
	if err := inTurn(putFile(".gitignore", "new.yml\n"), putFile(added, "on: push\n"), putFile(heldCI, "on: issues\n"))(wt.Dir); err != nil {
		t.Fatal(err)
	}
	deps, _, _ := testDeps(validObjects(), &fakeAgent{})
	var sum Summary
	if _, err := dropWorkflowChanges(context.Background(), deps, testConfig(t, repo), wt, &sum); err != nil {
		t.Fatal(err)
	}
	changed, err := wt.Commit(context.Background(), "x")
	if err != nil || !slices.Equal(changed, []string{added, ".gitignore"}) {
		t.Fatalf("committed %q, %v, want %s and .gitignore", changed, err, added)
	}
}

// A fix round drops every workflow edit it makes, on a repository whose list
// allows a build the same one, and leaves the one the branch already carries.
func TestAFixRoundLeavesTheBranchsWorkflowEditAndAddsNone(t *testing.T) {
	const carried = "on: pull_request\n"
	j := newFixJob(t, &fakeAgent{events: fixEvents(""), edit: inTurn(putFile("fix.go", "package x\n"), putFile(freeFile, "on: push\n"))})
	mustGit(t, j.repo, "checkout", "-q", "main")
	writeWorkflowFile(t, j.repo, heldCI, "on: push\n")
	writeWorkflowFile(t, j.repo, ChecksConfigPath, heldChecks)
	commitAll(t, j.repo, "list")
	mustGit(t, j.repo, "checkout", "-q", fixBranch)
	mustGit(t, j.repo, "-c", "user.name=t", "-c", "user.email=t@example.com", "merge", "-q", "--no-edit", "main")
	writeWorkflowFile(t, j.repo, freeFile, carried)
	commitAll(t, j.repo, "workflow")
	j.head = strings.TrimSpace(mustGit(t, j.repo, "rev-parse", "HEAD"))
	j.in.Head = j.head
	mustGit(t, j.repo, "checkout", "-q", "--detach")
	res, err := j.run()
	if err != nil || res.Commit == "" {
		t.Fatalf("round: %+v, %v", res, err)
	}
	if changed := mustGit(t, j.repo, "diff", "--name-only", j.head, res.Commit); strings.TrimSpace(changed) != "fix.go" {
		t.Errorf("the round's commit changes %q, want fix.go alone", changed)
	}
	if got := mustGit(t, j.repo, "show", res.Commit+":"+freeFile); got != carried {
		t.Errorf("%s = %q, want the branch's own edit", freeFile, got)
	}
	if got := readFixState(t, j.in.OutDir).WorkflowChanges; len(got) != 1 || got[0].Path != freeFile {
		t.Errorf("dropped = %+v, want %s named", got, freeFile)
	}
}

func TestPushesWorkflowJudgesEveryCommitAgainstTheTrustedList(t *testing.T) {
	commit := func(t *testing.T, repo, name, content string) {
		writeWorkflowFile(t, repo, name, content)
		commitAll(t, repo, name)
	}
	for name, tt := range map[string]struct {
		checks string
		branch func(t *testing.T, repo string)
		want   bool
		stops  []string
	}{
		"no workflow edit": {heldChecks, func(t *testing.T, repo string) { commit(t, repo, "a.go", "package a\n") }, false, nil},
		"an allowed edit":  {heldChecks, func(t *testing.T, repo string) { commit(t, repo, freeFile, "on: push\n") }, true, nil},
		"an allowed edit undone": {heldChecks, func(t *testing.T, repo string) {
			commit(t, repo, freeFile, "on: push\n")
			commit(t, repo, freeFile, "on: issues\n")
		}, true, nil},
		"a held edit": {heldChecks, func(t *testing.T, repo string) { commit(t, repo, heldCI, "on: issues\n") }, false, []string{heldCI}},
		"a held edit undone": {heldChecks, func(t *testing.T, repo string) {
			before := mustGit(t, repo, "show", "main:"+heldCI)
			commit(t, repo, heldCI, "on: issues\n")
			commit(t, repo, heldCI, before)
		}, false, []string{heldCI}},
		"a called file": {heldChecks, func(t *testing.T, repo string) { commit(t, repo, deepFile, "on: push\n") }, false, []string{deepFile}},
		"the branch's list": {heldChecks, func(t *testing.T, repo string) {
			commit(t, repo, ChecksConfigPath, strings.Replace(heldChecks, heldCI, freeFile, 1))
			commit(t, repo, heldCI, "on: issues\n")
		}, false, []string{heldCI}},
		"no list": {openChecks, func(t *testing.T, repo string) { commit(t, repo, freeFile, "on: push\n") }, false, nil},
	} {
		t.Run(name, func(t *testing.T) {
			repo := listedRepo(t, tt.checks)
			mustGit(t, repo, "checkout", "-q", "-b", fixBranch)
			tt.branch(t, repo)
			needed, err := PushesWorkflow(context.Background(), repo, strings.TrimSpace(mustGit(t, repo, "rev-parse", "main")), strings.TrimSpace(mustGit(t, repo, "rev-parse", "HEAD")))
			if tt.stops == nil {
				if err != nil || needed != tt.want {
					t.Fatalf("needed = %v, %v, want %v", needed, err, tt.want)
				}
				return
			}
			stoppedOnWorkflow(t, err)
			for _, p := range tt.stops {
				if !strings.Contains(err.Error(), p) {
					t.Errorf("err = %v, want it to name %s", err, p)
				}
			}
		})
	}
}

func TestPushesWorkflowTakesOnlyCommitSHAs(t *testing.T) {
	repo := listedRepo(t, heldChecks)
	sha := strings.TrimSpace(mustGit(t, repo, "rev-parse", "HEAD"))
	for _, rev := range []string{"main", "HEAD", "refs/heads/main", sha[:12], sha + "^", ""} {
		for _, pair := range [][2]string{{rev, sha}, {sha, rev}} {
			if _, err := PushesWorkflow(context.Background(), repo, pair[0], pair[1]); err == nil || !strings.Contains(err.Error(), "full commit SHAs") {
				t.Errorf("%q: err = %v, want it refused", pair, err)
			}
		}
	}
}

func TestPushesWorkflowNamesAnUnusableChecksFile(t *testing.T) {
	repo := listedRepo(t, "{")
	sha := strings.TrimSpace(mustGit(t, repo, "rev-parse", "HEAD"))
	_, err := PushesWorkflow(context.Background(), repo, sha, sha)
	var stop *StopError
	if !errors.As(err, &stop) || stop.Reason != StopChecksConfigInvalid {
		t.Fatalf("err = %v, want a %s stop", err, StopChecksConfigInvalid)
	}
}

func TestTheDroppedNoteHoldsBesideAKeptWorkflowEdit(t *testing.T) {
	note := strings.Join(Summary{WorkflowChanges: []WorkflowChange{{Path: heldCI}}}.WorkflowChangesNote(), "\n")
	if !strings.Contains(note, "may not push the edits below") || !strings.Contains(note, heldCI) || strings.Contains(note, "may not push a change under") {
		t.Fatalf("note = %q, want it to speak of the edits it names alone", note)
	}
}

func TestKeptWorkflowsNoteSaysWhatTheChecksRan(t *testing.T) {
	changed := []string{"a.go", freeFile}
	for name, tt := range map[string]struct {
		held    []string
		changed []string
		want    []string
	}{
		"ci.yml is held":     {[]string{heldCI}, changed, []string{"`" + freeFile + "`", "`go` and `web` run `main`'s own `" + heldCI + "`", "has not been run"}},
		"ci.yml is not held": {[]string{deepFile}, changed, []string{"`" + freeFile + "`", "may run this branch's own copy", "has not been run"}},
		"no workflow edit":   {[]string{heldCI}, changed[:1], nil},
		"no list":            {nil, changed, nil},
	} {
		got := strings.Join((&ChecksConfig{HeldWorkflows: tt.held}).KeptWorkflowsNote(tt.changed, []string{"go", "web"}), "\n")
		if tt.want == nil && got != "" {
			t.Errorf("%s: note = %q, want none", name, got)
		}
		for _, want := range tt.want {
			if !strings.Contains(got, want) {
				t.Errorf("%s: note = %q, want %q in it", name, got, want)
			}
		}
	}
	if got := (*ChecksConfig)(nil).KeptWorkflowsNote(changed, nil); got != nil {
		t.Errorf("no checks file: note = %q, want none", got)
	}
}

func TestRebaseRepairRefusesAConflictedWorkflowFile(t *testing.T) {
	agent := &fakeAgent{edit: edit("app.go", repairResolved)}
	fix := newRepairFixture(t, agent, repairSetup{checks: openChecks, workflowConflict: true})
	_, err := fix.run()
	var stop *StopError
	if !errors.As(err, &stop) || stop.Reason != StopRebaseConflict || !strings.Contains(err.Error(), workflowsDir) {
		t.Fatalf("err = %v, want a rebase-conflict stop naming %s", err, workflowsDir)
	}
	if agent.calls != 0 {
		t.Fatalf("agent ran %d times, want none", agent.calls)
	}
}
