package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// The repair fixture: a module whose one line both sides change, a run's branch
// that changed it, and an origin whose main changed the same line. The branch's
// bundle is the artifact the job is handed.
const (
	repairRunID  = "1"
	repairBranch = "wingman/x-1-1"
)

const repairGoMod = "module example.com/x\n\ngo 1.22\n"

const repairGoSource = "package x\n\n// Line is the value both sides edit.\nvar Line = \"base\"\n\n" +
	"// Add returns a plus b.\nfunc Add(a, b int) int {\n\treturn a + b\n}\n"

const repairGoTest = "package x\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) {\n" +
	"\tif Add(1, 2) != 3 {\n\t\tt.Fatal(\"Add is wrong\")\n\t}\n}\n"

const repairSecondSource = "package x\n\n// Other is a second value both sides edit.\nvar Other = \"base\"\n"

// repairResolved is a resolution that keeps the line the branch wrote and leaves
// Add alone, so every repair gate passes.
const repairResolved = "package x\n\n// Line is the value both sides edit.\nvar Line = \"branch\"\n\n" +
	"// Add returns a plus b.\nfunc Add(a, b int) int {\n\treturn a + b\n}\n"

// repairBroken is a resolution that is gofmt-, vet- and build-clean but breaks
// Add, so the package tests fail.
const repairBroken = "package x\n\n// Line is the value both sides change.\nvar Line = \"branch\"\n\n" +
	"// Add returns a plus b.\nfunc Add(a, b int) int {\n\treturn a - b\n}\n"

// repairSecret is a resolution carrying a value the repair is told is a secret.
const repairSecret = "package x\n\n// Line is the value both sides edit.\nvar Line = \"branch\"\n\n" +
	"// Token is a leaked credential.\nvar Token = \"sk-live-1234\"\n\n" +
	"// Add returns a plus b.\nfunc Add(a, b int) int {\n\treturn a + b\n}\n"

// repairStepEvent is one agent step that changed no file, which a stalled round
// is made of.
const repairStepEvent = `{"type":"step_finish","sessionID":"ses_1","part":{"tokens":{"input":1}}}` + "\n"

// repairBranchSource and repairMainSource are the two sides of the fixture's
// conflict: the run's branch changed the line to "branch", the moved main to
// "main".
var (
	repairBranchSource = strings.Replace(repairGoSource, `var Line = "base"`, `var Line = "branch"`, 1)
	repairMainSource   = strings.Replace(repairGoSource, `var Line = "base"`, `var Line = "main"`, 1)
)

// repairSetup says which extra shape the fixture's history takes.
type repairSetup struct {
	// secondConflict adds a second branch commit that conflicts too, on
	// second.go, so a round that resolves the first meets another.
	secondConflict bool
	// mixedGenerated adds gen.txt that conflicts in the branch's first commit
	// and main, alongside app.go, so checks can list it as generated while
	// app.go stays one the agent must resolve.
	mixedGenerated bool
	// deletedGenerated has main delete gen.txt while the branch modifies it,
	// alongside the app.go conflict.
	deletedGenerated bool
	// checks writes this checks file into the base commit, for a repository
	// whose generate command and generated list the repair reads.
	checks string
	// branchChecks writes this checks file on the run's branch, so a test can
	// tell the repair reads the trusted base's file and never the branch's.
	branchChecks string
	// mainChecks overwrites the checks file on the moved main commit, so a test
	// can tell which commit the repair read it from.
	mainChecks string
	// workflowConflict has the branch and main edit the same workflow file.
	workflowConflict bool
	// genTail follows gen.txt's own line on every side.
	genTail string
	// secondFiles are written by a second branch commit, and mainFiles by main.
	secondFiles, mainFiles map[string]string
}

// repairFixture is one repair job's setup: a checkout whose origin main moved
// onto the line the run's branch changed, the run's bundle, and the input to run
// with.
type repairFixture struct {
	repo string
	deps BuildDeps
	cfg  BuildConfig
	in   RebaseRepairInput
	now  time.Time
}

func newRepairFixture(t *testing.T, agent Agent, setups ...repairSetup) repairFixture {
	t.Helper()
	setup := repairSetup{}
	if len(setups) > 0 {
		setup = setups[0]
	}
	dir := t.TempDir()
	git := repairGit(t)
	origin, work := filepath.Join(dir, "origin"), filepath.Join(dir, "work")
	repo, other := filepath.Join(dir, "repo"), filepath.Join(dir, "other")
	git(dir, "init", "-q", "--bare", "-b", "main", origin)
	git(origin, "config", "maintenance.auto", "false")
	git(dir, "clone", "-q", origin, work)
	writeFile(t, filepath.Join(work, "go.mod"), repairGoMod)
	writeFile(t, filepath.Join(work, "app.go"), repairGoSource)
	writeFile(t, filepath.Join(work, "app_test.go"), repairGoTest)
	writeFile(t, filepath.Join(work, "notes.txt"), "notes\n")
	if setup.mixedGenerated || setup.deletedGenerated {
		writeFile(t, filepath.Join(work, "gen.txt"), "base\n"+setup.genTail)
	}
	if setup.checks != "" {
		if err := os.MkdirAll(filepath.Join(work, filepath.Dir(ChecksConfigPath)), 0o700); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(work, ChecksConfigPath), setup.checks)
	}
	if setup.secondConflict {
		writeFile(t, filepath.Join(work, "second.go"), repairSecondSource)
	}
	if setup.workflowConflict {
		writeWorkflowFile(t, work, workflowsDir+"/notes.yml", "on: issues\n")
	}
	git(work, "add", ".")
	git(work, "commit", "-q", "-m", "base")
	git(work, "push", "-q", "origin", "HEAD:main")

	git(work, "checkout", "-q", "-b", repairBranch)
	writeFile(t, filepath.Join(work, "app.go"), repairBranchSource)
	if setup.branchChecks != "" {
		if err := os.MkdirAll(filepath.Join(work, filepath.Dir(ChecksConfigPath)), 0o700); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(work, ChecksConfigPath), setup.branchChecks)
		git(work, "add", ChecksConfigPath)
	}
	if setup.mixedGenerated || setup.deletedGenerated {
		writeFile(t, filepath.Join(work, "gen.txt"), "branch\n"+setup.genTail)
	}
	if setup.workflowConflict {
		writeWorkflowFile(t, work, workflowsDir+"/notes.yml", "on: push\n")
	}
	git(work, "commit", "-q", "-am", "the run's work")
	if setup.secondConflict {
		writeFile(t, filepath.Join(work, "second.go"), strings.Replace(repairSecondSource, `"base"`, `"branch"`, 1))
		git(work, "commit", "-q", "-am", "the run's second work")
	}
	if len(setup.secondFiles) > 0 {
		for name, content := range setup.secondFiles {
			writeFile(t, filepath.Join(work, name), content)
		}
		git(work, "commit", "-q", "-am", "the run's later work")
	}
	bundle := filepath.Join(dir, "run.bundle")
	git(work, "bundle", "create", bundle, repairBranch)

	git(dir, "clone", "-q", "-c", "maintenance.auto=false", origin, repo)
	git(dir, "clone", "-q", origin, other)
	writeFile(t, filepath.Join(other, "app.go"), repairMainSource)
	if setup.deletedGenerated {
		if err := os.Remove(filepath.Join(other, "gen.txt")); err != nil {
			t.Fatal(err)
		}
	} else if setup.mixedGenerated {
		writeFile(t, filepath.Join(other, "gen.txt"), "main\n"+setup.genTail)
	}
	if setup.secondConflict {
		writeFile(t, filepath.Join(other, "second.go"), strings.Replace(repairSecondSource, `"base"`, `"main"`, 1))
	}
	if setup.workflowConflict {
		writeWorkflowFile(t, other, workflowsDir+"/notes.yml", "on: release\n")
	}
	for name, content := range setup.mainFiles {
		writeFile(t, filepath.Join(other, name), content)
	}
	if setup.mainChecks != "" {
		if err := os.MkdirAll(filepath.Join(other, filepath.Dir(ChecksConfigPath)), 0o700); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(other, ChecksConfigPath), setup.mainChecks)
	}
	git(other, "commit", "-q", "-am", "main moved")
	git(other, "push", "-q", "origin", "HEAD:main")

	now := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	deps, _, _ := testDeps(validObjects(), &fakeAgent{})
	deps.Agent = agent
	deps.RepairGates = RunRepairGates
	deps.Now = func() time.Time { return now }
	out := t.TempDir()
	f := repairFixture{repo: repo, deps: deps, cfg: testConfig(t, repo), now: now}
	f.in = RebaseRepairInput{Bundle: bundle, Branch: repairBranch, RunID: repairRunID, Remote: "origin", Base: "main",
		OutDir: out}
	return f
}

func (f repairFixture) run() (RebaseRepairResult, error) {
	return RebaseRepairJob(context.Background(), f.deps, f.cfg, f.in)
}

// bundlePath is where the repair writes its bundle.
func (f repairFixture) bundlePath() string {
	return filepath.Join(f.in.OutDir, repairBundleName)
}

// wantNoWorktree reports the repair's worktree still standing, which every path
// that cut one must remove.
func (f repairFixture) wantNoWorktree(t *testing.T) {
	t.Helper()
	dir := filepath.Join(f.cfg.TempDir, "rebase-wt")
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("worktree at %s still exists: %v", dir, err)
	}
}

// worktree fetches the fixture's refs and cuts the branch's worktree, as the job
// does before it rebases.
func (f repairFixture) worktree(t *testing.T) (Worktree, string) {
	t.Helper()
	base, head, err := fetchRepairRefs(context.Background(), f.repo, f.in)
	if err != nil {
		t.Fatal(err)
	}
	wt, err := CheckoutWorktree(context.Background(), f.repo, filepath.Join(f.cfg.TempDir, "repair-check"), f.in.Branch, head)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = removeWorktree(context.Background(), f.repo, wt.Dir) })
	return wt, base
}

// repairGit is the fixture's own git, with an identity and no host configuration,
// so a commit works on a machine with none. It runs no automatic maintenance, which
// outlives a fetch and races the removal of a test's directory.
func repairGit(t *testing.T) func(dir string, args ...string) string {
	t.Helper()
	return func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "maintenance.auto=false", "-c", "user.name=setup", "-c", "user.email=setup@example.com"}, args...)...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
}

// TestRebaseRepairResolvesATwoEditConflictAndWritesTheBundle is AC1 and AC4's
// passing case: the round is given both sides of the conflicted line, the gates
// run on the resolved tree, and the bundle it writes carries the replayed commit
// on top of main.
func TestRebaseRepairResolvesATwoEditConflictAndWritesTheBundle(t *testing.T) {
	agent := &fakeAgent{edit: edit("app.go", repairResolved)}
	fix := newRepairFixture(t, agent)
	var gatesSawResolved bool
	fix.deps.RepairGates = func(ctx context.Context, dir string) (string, string, error) {
		raw, err := os.ReadFile(filepath.Join(dir, "app.go"))
		if err != nil {
			t.Fatal(err)
		}
		gatesSawResolved = strings.Contains(string(raw), `var Line = "branch"`)
		return RunRepairGates(ctx, dir)
	}

	res, err := fix.run()
	if err != nil {
		t.Fatalf("repair = %v", err)
	}
	if res.Resolved != 1 {
		t.Fatalf("resolved = %d, want the one conflicted file", res.Resolved)
	}
	if !gatesSawResolved {
		t.Fatal("the gates ran before the resolution reached the worktree")
	}
	prompt := strings.Join(agent.prompts, "\n")
	if !strings.Contains(prompt, "This branch's version:\n\n```\n"+repairBranchSource) ||
		!strings.Contains(prompt, "The base's version:\n\n```\n"+repairMainSource) {
		t.Fatalf("prompt = %q, want each side under its own label", prompt)
	}
	if !strings.Contains(prompt, "app.go") {
		t.Fatalf("prompt = %q, want the conflicted path named", prompt)
	}
	if _, err := os.Stat(res.Bundle); err != nil {
		t.Fatalf("bundle = %v, want it written", err)
	}
	fix.wantNoWorktree(t)

	git := repairGit(t)
	base := git(fix.repo, "rev-parse", "origin/main")
	git(fix.repo, "fetch", "-q", res.Bundle, "refs/heads/"+repairBranch+":refs/heads/repaired")
	content := git(fix.repo, "show", "refs/heads/repaired:app.go")
	if !strings.Contains(content, `var Line = "branch"`) || strings.Contains(content, "<<<<<<<") {
		t.Fatalf("resolved file = %q, want the branch's line with no conflict marker", content)
	}
	if parent := git(fix.repo, "rev-parse", "refs/heads/repaired~1"); parent != base {
		t.Fatalf("the replayed commit sits on %s, want the fetched main %s", parent, base)
	}
	if got := git(fix.repo, "rev-parse", "refs/heads/repaired"); got != res.Head {
		t.Fatalf("head = %s, want the bundle's %s", res.Head, got)
	}
}

// TestRebaseRepairLeavesRebaseConflictWhenTheResolutionFailsTheTests is AC2 and
// AC4's failing case: a resolution that passes gofmt, vet and the build but fails
// the package tests writes no bundle and stops the run on rebase-conflict.
func TestRebaseRepairLeavesRebaseConflictWhenTheResolutionFailsTheTests(t *testing.T) {
	agent := &fakeAgent{edit: edit("app.go", repairBroken)}
	fix := newRepairFixture(t, agent)

	_, err := fix.run()
	var stop *StopError
	if !errors.As(err, &stop) || stop.Reason != StopRebaseConflict {
		t.Fatalf("err = %v, want the rebase-conflict stop", err)
	}
	if !strings.Contains(err.Error(), checkTest) {
		t.Fatalf("err = %v, want it to name the failing test gate", err)
	}
	if _, err := os.Stat(fix.bundlePath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("bundle stat = %v, want no bundle written", err)
	}
	if agent.calls != 1 {
		t.Fatalf("agent calls = %d, want the one round", agent.calls)
	}
	fix.wantNoWorktree(t)
}

// TestRebaseRepairGateFailuresStopOnRebaseConflict is each repair gate's failure
// as the run sees it: every one writes no bundle and keeps rebase-conflict.
func TestRebaseRepairGateFailuresStopOnRebaseConflict(t *testing.T) {
	for _, tt := range []struct {
		name string
		gate string
		err  error
		want string
	}{
		{"gofmt", checkGofmt, nil, checkGofmt},
		{"vet", checkVet, nil, checkVet},
		{"build", checkBuild, nil, checkBuild},
		{"test", checkTest, nil, checkTest},
		{"a gate that cannot run", "", errors.New("docker: not running"), "running the repair gates"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			agent := &fakeAgent{edit: edit("app.go", repairResolved)}
			fix := newRepairFixture(t, agent)
			fix.deps.RepairGates = func(context.Context, string) (string, string, error) {
				return tt.gate, "the gate's output", tt.err
			}
			_, err := fix.run()
			var stop *StopError
			if !errors.As(err, &stop) || stop.Reason != StopRebaseConflict {
				t.Fatalf("err = %v, want the rebase-conflict stop", err)
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want it to name %q", err, tt.want)
			}
			if _, err := os.Stat(fix.bundlePath()); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("bundle stat = %v, want no bundle written", err)
			}
		})
	}
}

// TestRebaseRepairLeavesRebaseConflictWhenTheRoundRunsOut is AC2: a job whose
// fetches spent its budget starts no round, and an agent call stopped by the
// round's own limit leaves the run on rebase-conflict with no bundle.
func TestRebaseRepairLeavesRebaseConflictWhenTheRoundRunsOut(t *testing.T) {
	t.Run("the budget spent before the round", func(t *testing.T) {
		agent := &fakeAgent{edit: edit("app.go", repairResolved)}
		fix := newRepairFixture(t, agent)
		// The first read is the job's start; every later one is a minute short of
		// its budget, under the floor a round needs.
		reads := 0
		fix.deps.Now = func() time.Time {
			reads++
			if reads == 1 {
				return fix.now
			}
			return fix.now.Add(rebaseRepairLimit - time.Minute)
		}

		_, err := fix.run()
		var stop *StopError
		if !errors.As(err, &stop) || stop.Reason != StopRebaseConflict {
			t.Fatalf("err = %v, want the rebase-conflict stop", err)
		}
		if agent.calls != 0 {
			t.Fatalf("agent calls = %d, want no round started", agent.calls)
		}
		if _, err := os.Stat(fix.bundlePath()); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("bundle stat = %v, want no bundle written", err)
		}
	})
	t.Run("the round's limit passes", func(t *testing.T) {
		agent := &repairWaitAgent{}
		fix := newRepairFixture(t, agent)
		fix.cfg.AgentTimeout = time.Millisecond

		_, err := fix.run()
		var stop *StopError
		if !errors.As(err, &stop) || stop.Reason != StopRebaseConflict {
			t.Fatalf("err = %v, want the rebase-conflict stop", err)
		}
		if !strings.Contains(err.Error(), "agent exceeded") {
			t.Fatalf("err = %v, want the round's own limit as the cause", err)
		}
		if agent.calls != 1 {
			t.Fatalf("agent calls = %d, want the one round", agent.calls)
		}
		if _, err := os.Stat(fix.bundlePath()); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("bundle stat = %v, want no bundle written", err)
		}
		fix.wantNoWorktree(t)
	})
}

// repairWaitAgent is an agent that ends only when the round's own deadline does,
// which is how a round that passes its limit stops.
type repairWaitAgent struct{ calls int }

func (a *repairWaitAgent) Run(ctx context.Context, _, _, _, _ string, _, _ io.Writer) error {
	a.calls++
	<-ctx.Done()
	return ctx.Err()
}

// TestRebaseRepairTimeoutFitsItsOwnBudget is the round's bound: its limit is
// what rebaseRepairLimit leaves from the job's start, however long the run ran
// before it, and no round starts with less than it needs to finish.
func TestRebaseRepairTimeoutFitsItsOwnBudget(t *testing.T) {
	start := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	tests := []struct {
		name      string
		now       time.Time
		wantLimit time.Duration
		wantStart bool
	}{
		{"nothing spent", start, rebaseRepairLimit, true},
		{"the fetches spent a minute", start.Add(time.Minute), rebaseRepairLimit - time.Minute, true},
		{"only the floor left", start.Add(rebaseRepairLimit - rebaseRepairFloor), rebaseRepairFloor, true},
		{"under the floor", start.Add(rebaseRepairLimit - rebaseRepairFloor + time.Second), 0, false},
		{"the budget spent", start.Add(rebaseRepairLimit), 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			limit, ok := rebaseRepairTimeout(0, start, tt.now)
			if ok != tt.wantStart || limit != tt.wantLimit {
				t.Fatalf("rebaseRepairTimeout = %s/%v, want %s/%v", limit, ok, tt.wantLimit, tt.wantStart)
			}
		})
	}
	if limit, ok := rebaseRepairTimeout(time.Minute, start, start); !ok || limit != time.Minute {
		t.Fatalf("configured timeout = %s/%v, want the agent's own minute", limit, ok)
	}
}

// TestRebaseRepairRefusesBadPreconditions is every precondition, checked before
// any agent runs.
func TestRebaseRepairRefusesBadPreconditions(t *testing.T) {
	tests := []struct {
		name       string
		mutate     func(f *repairFixture)
		wantReason StopReason
		want       string
	}{
		{"a GitHub token", func(f *repairFixture) { f.cfg.Identity.GitHubToken = true },
			StopIdentityMismatch, "GitHub token"},
		{"no out directory", func(f *repairFixture) { f.in.OutDir = "" }, "", "directory to write its bundle"},
		{"no bundle", func(f *repairFixture) { f.in.Bundle = "" }, "", "needs the run's bundle"},
		{"no ticket", func(f *repairFixture) { f.cfg.Ticket = Ticket{} }, StopTicketMissing, "ticket"},
		{"a malformed model", func(f *repairFixture) { f.cfg.Model = "big-pickle" }, StopModelInvalid, "provider/model"},
		{"a model the harness cannot serve", func(f *repairFixture) {
			f.deps.Agent = gatedAgent{fakeAgent: &fakeAgent{}, err: errors.New("harness lacks the key")}
		}, StopModelInvalid, "harness lacks the key"},
		{"no repair gates", func(f *repairFixture) { f.deps.RepairGates = nil }, StopRebaseConflict, "no repair gates"},
		{"another run's branch", func(f *repairFixture) { f.in.RunID = "2" }, "", "not this run's"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			agent := &fakeAgent{}
			fix := newRepairFixture(t, agent)
			tt.mutate(&fix)
			_, err := fix.run()
			if err == nil {
				t.Fatal("the repair ran past a precondition")
			}
			var stop *StopError
			if tt.wantReason == "" {
				if errors.As(err, &stop) {
					t.Fatalf("err = %v, want a plain error", err)
				}
			} else if !errors.As(err, &stop) || stop.Reason != tt.wantReason {
				t.Fatalf("err = %v, want the %s stop", err, tt.wantReason)
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want it to name %q", err, tt.want)
			}
			if agent.calls != 0 {
				t.Fatalf("agent calls = %d, want none", agent.calls)
			}
			if fix.in.OutDir == "" {
				return
			}
			if _, err := os.Stat(fix.bundlePath()); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("bundle stat = %v, want no bundle written", err)
			}
		})
	}
}

// gateRepaired is the branch's source with one edit a gate repair may make.
var gateRepaired = strings.Replace(repairBranchSource, "return a + b", "return b + a", 1)

// newGateRepairFixture is the repair fixture asked to fix a failing lint gate,
// whose fixed repair gates must never stand in for the checks it failed.
func newGateRepairFixture(t *testing.T, agent Agent, setups ...repairSetup) repairFixture {
	t.Helper()
	fix := newRepairFixture(t, agent, setups...)
	fix.in.Gate, fix.in.GateOutput = "lint", "first failure"
	fix.deps.RepairGates = func(context.Context, string) (string, string, error) {
		t.Error("a gate repair ran the fixed gates, which leave out lint and web")
		return "", "", nil
	}
	return fix
}

// wantGateStop is a gate repair that failed: its own stop naming want, no bundle
// and no worktree left.
func (f repairFixture) wantGateStop(t *testing.T, err error, want string) {
	t.Helper()
	var stop *StopError
	if !errors.As(err, &stop) || stop.Reason != StopGateRepair || !strings.Contains(err.Error(), want) {
		t.Fatalf("err = %v, want the gate-repair stop naming %q", err, want)
	}
	if _, err := os.Stat(f.bundlePath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("bundle stat = %v, want no bundle written", err)
	}
	f.wantNoWorktree(t)
}

func TestGateRepairFixesTheGateInASecondRound(t *testing.T) {
	agent := &fakeAgent{events: repairStepEvent, edit: edit("app.go", gateRepaired)}
	fix := newGateRepairFixture(t, agent)
	completions := fakeObjects{}
	fix.deps.Completions = completions
	runs := 0
	fix.deps.Checks = func(ctx context.Context, _ string, changed []string) (string, string, error) {
		if checksConfigFrom(ctx) != nil || !slices.Equal(changed, []string{"app.go"}) {
			t.Errorf("checks got config %v and files %q, want the default gates over app.go", checksConfigFrom(ctx), changed)
		}
		if at, ok := ctx.Deadline(); !ok || time.Until(at) > rebaseRepairTotalLimit {
			t.Errorf("checks deadline = %v, want one within the total limit", at)
		}
		if runs++; runs == 1 {
			return "test", "second failure", nil
		}
		return "", "", nil
	}
	res, err := fix.run()
	if err != nil {
		t.Fatal(err)
	}
	if agent.calls != 2 || runs != 2 {
		t.Fatalf("agent calls/check runs = %d/%d, want 2/2", agent.calls, runs)
	}
	for i, want := range [][]string{{"`lint`", "first failure", "\napp.go"}, {"`test`", "second failure", "\napp.go"}} {
		for _, w := range want {
			if !strings.Contains(agent.prompts[i], w) {
				t.Fatalf("round %d's prompt = %q, want %q", i+1, agent.prompts[i], w)
			}
		}
	}
	if agent.sessions[1] != "ses_1" || agent.rules[0] == "" || agent.rules[1] != agent.rules[0] {
		t.Fatalf("round 2 got session %q and rules %q, want round 1's session and rules", agent.sessions[1], agent.rules[1])
	}
	for _, key := range []string{"completions/42-1-gate-repair-1.jsonl", "completions/42-1-gate-repair-2.jsonl"} {
		if _, ok := completions[key]; !ok {
			t.Fatalf("no %s, want each round's transcript under a name no rebase repair takes", key)
		}
	}
	git := fix.repairedBranch(t, res)
	if got := git("show", "repaired:app.go"); strings.TrimSpace(got) != strings.TrimSpace(gateRepaired) {
		t.Fatalf("bundled app.go = %q, want the repair", got)
	}
	if got := strings.TrimSpace(git("rev-parse", "repaired")); got != res.Head {
		t.Fatalf("head = %s, bundle holds %s", res.Head, got)
	}
	if got := strings.TrimSpace(git("log", "--format=%s", "repaired")); got != "fix: repair a failing gate\nthe run's work\nbase" {
		t.Fatalf("bundled commits = %q, want the repair on the run's own commit, not rebased", got)
	}
	fix.wantNoWorktree(t)
}

// A run's repair reads the starting commit from its own checkout, which holds no
// credential to fetch another, and the checks fetch the repaired branch into a
// shallow one.
func TestGateRepairStartsFromItsOwnCheckoutAndReachesAShallowOne(t *testing.T) {
	fix := newGateRepairFixture(t, &fakeAgent{edit: edit("app.go", gateRepaired)})
	t.Chdir(fix.repo)
	fix.cfg.Repo, fix.in.Remote, fix.in.Base = ".", ".", "HEAD"
	fix.deps.Checks = func(context.Context, string, []string) (string, string, error) { return "", "", nil }
	git := repairGit(t)
	start := git(fix.repo, "rev-parse", "HEAD")
	git(fix.repo, "remote", "remove", "origin")
	res, err := fix.run()
	if err != nil {
		t.Fatal(err)
	}
	shallow := filepath.Join(t.TempDir(), "shallow")
	git(fix.repo, "clone", "-q", "--depth", "1", "file://"+fix.repo, shallow)
	git(shallow, "fetch", "-q", res.Bundle, "refs/heads/"+repairBranch+":refs/heads/"+repairBranch)
	if got := git(shallow, "merge-base", "HEAD", repairBranch); strings.TrimSpace(got) != strings.TrimSpace(start) {
		t.Fatalf("the repaired branch starts from %s, want %s", got, start)
	}
}

// TestGateRepairBundlesABranchWhoseGatePassesUnchanged is a gate that failed once
// for no reason in the code.
func TestGateRepairBundlesABranchWhoseGatePassesUnchanged(t *testing.T) {
	fix := newGateRepairFixture(t, &fakeAgent{})
	res, err := fix.run()
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(fix.repairedBranch(t, res)("log", "-1", "--format=%s", "repaired")); got != "the run's work" {
		t.Fatalf("the bundle's last commit is %q, want the run's own", got)
	}
}

func TestGateRepairNamesTheLimitThatStoppedIt(t *testing.T) {
	stillFailing := func(context.Context, string, []string) (string, string, error) { return "lint", "still failing", nil }
	t.Run("the rounds", func(t *testing.T) {
		agent := &fakeAgent{edit: edit("app.go", gateRepaired)}
		fix := newGateRepairFixture(t, agent)
		fix.deps.Checks = stillFailing
		_, err := fix.run()
		fix.wantGateStop(t, err, "used its 2 rounds with the lint gate still failing:\nstill failing")
		if agent.calls != 2 {
			t.Fatalf("agent calls = %d, want 2", agent.calls)
		}
	})
	t.Run("one round's own limit", func(t *testing.T) {
		fix := newGateRepairFixture(t, &repairWaitAgent{})
		fix.cfg.AgentTimeout = time.Millisecond
		_, err := fix.run()
		fix.wantGateStop(t, err, "round 1: agent-failed (agent-timeout): agent exceeded 1ms")
		if strings.Contains(err.Error(), rebaseRepairTotalLimit.String()) {
			t.Fatalf("err = %v, want the total limit left out", err)
		}
	})
	t.Run("the total, before another round", func(t *testing.T) {
		agent := &fakeAgent{}
		fix := newGateRepairFixture(t, agent)
		now := fix.now
		fix.deps.Now = func() time.Time { return now }
		agent.edit = func(string) error {
			now = fix.now.Add(15*time.Minute + time.Second)
			return nil
		}
		fix.deps.Checks = stillFailing
		_, err := fix.run()
		fix.wantGateStop(t, err, "the repair's 22m0s limit leaves too little time for round 2")
		if agent.calls != 1 {
			t.Fatalf("agent calls = %d, want 1", agent.calls)
		}
	})
	t.Run("the total, during setup", func(t *testing.T) {
		fix := newGateRepairFixture(t, &fakeAgent{}, repairSetup{
			checks: `{"gates":[{"name":"g","argv":["true"]}],"setup":{"argv":["setup-cmd"]}}`})
		fix.deps.Setup = func(ctx context.Context, _ string, _ SetupCommand) (func() error, error) {
			<-ctx.Done()
			return nil, errors.New("killed")
		}
		_, err := rebaseRepairWithin(context.Background(), fix.deps, fix.cfg, fix.in, 3*time.Second)
		fix.wantGateStop(t, err, "the repair ran past its 3s limit")
	})
}

// TestGateRepairRoundsLeaveTimeForTheirGates gives each round what the total has
// left once setup, the rounds before it and its own gates are taken out: 5
// minutes for the gates, or as long as the last ones ran.
func TestGateRepairRoundsLeaveTimeForTheirGates(t *testing.T) {
	for _, tt := range []struct {
		name         string
		setup, gates time.Duration
		want         []time.Duration
	}{
		{"short gates", 11 * time.Minute, 3 * time.Minute, []time.Duration{6 * time.Minute, 3 * time.Minute}},
		{"long gates", 5 * time.Minute, 7 * time.Minute, []time.Duration{8 * time.Minute, 3 * time.Minute}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			agent := &fakeAgent{edit: edit("app.go", gateRepaired)}
			fix := newGateRepairFixture(t, agent, repairSetup{
				checks: `{"gates":[{"name":"g","argv":["true"]}],"setup":{"argv":["setup-cmd"]}}`})
			now := fix.now
			fix.deps.Now = func() time.Time { return now }
			fix.deps.Setup = func(context.Context, string, SetupCommand) (func() error, error) {
				now = now.Add(tt.setup)
				return func() error { return nil }, nil
			}
			fix.deps.Checks = func(context.Context, string, []string) (string, string, error) {
				now = now.Add(tt.gates)
				return "g", "still failing", nil
			}
			start := time.Now()
			_, err := fix.run()
			fix.wantGateStop(t, err, "used its 2 rounds")
			for i, want := range tt.want {
				if got := agent.deadlines[i].Sub(start); got < want || got > want+time.Minute {
					t.Fatalf("round %d's deadline = %s after the start, want about %s", i+1, got, want)
				}
			}
		})
	}
}

// TestGateRepairStopsWhenTimeRunsOutDuringTheGates spends no second round on
// gates the clock stopped, and takes no pass that came after it.
func TestGateRepairStopsWhenTimeRunsOutDuringTheGates(t *testing.T) {
	for _, tt := range []struct {
		name, gate string
		err        error
	}{
		{"a gate it killed", "lint", nil},
		{"an error", "", errors.New("container killed")},
		{"a late pass", "", nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			agent := &fakeAgent{edit: edit("app.go", gateRepaired)}
			fix := newGateRepairFixture(t, agent)
			fix.deps.Checks = func(context.Context, string, []string) (string, string, error) {
				cancel()
				return tt.gate, "killed", tt.err
			}
			_, err := RebaseRepairJob(ctx, fix.deps, fix.cfg, fix.in)
			fix.wantGateStop(t, err, "time ran out during round 1's gates")
			if agent.calls != 1 {
				t.Fatalf("agent calls = %d, want 1", agent.calls)
			}
		})
	}
}

// TestGateRepairFallsBackToASecondModel gives the second model what the first
// left of the round, and every call its own transcript.
func TestGateRepairFallsBackToASecondModel(t *testing.T) {
	withFallbacks(t, testFallbackModel)
	agent := &fakeAgent{events: repairStepEvent, edit: edit("app.go", gateRepaired)}
	fix := newGateRepairFixture(t, agent)
	fix.cfg.Model = DefaultModel()
	now := fix.now
	fix.deps.Now = func() time.Time { return now }
	agent.stderrFn = func(call int) string {
		if call == 1 {
			return "Error: no endpoints found for this model"
		}
		return ""
	}
	agent.errFn = func(call int) error {
		if call == 1 {
			now = now.Add(3 * time.Minute)
			return errors.New("exit status 1")
		}
		return nil
	}
	completions := fakeObjects{}
	fix.deps.Completions = completions
	runs := 0
	fix.deps.Checks = func(context.Context, string, []string) (string, string, error) {
		if runs++; runs == 1 {
			return "lint", "still failing", nil
		}
		return "", "", nil
	}
	start := time.Now()
	if _, err := fix.run(); err != nil {
		t.Fatal(err)
	}
	if got, want := agent.deadlines[1].Sub(start), 5*time.Minute; got < want || got > want+time.Minute {
		t.Fatalf("the second model's deadline = %s after the start, want about %s", got, want)
	}
	for _, key := range []string{"completions/42-1-gate-repair-1.jsonl", "completions/42-1-gate-repair-2.jsonl", "completions/42-1-gate-repair-3.jsonl"} {
		if _, ok := completions[key]; !ok {
			t.Fatalf("no %s, want one transcript per call", key)
		}
	}
}

// TestGateRepairGatesSeeOnlyWhatTheBundleHolds removes the ignored files a round
// leaves, which could pass a gate and are never committed.
func TestGateRepairGatesSeeOnlyWhatTheBundleHolds(t *testing.T) {
	agent := &fakeAgent{edit: func(dir string) error {
		return errors.Join(edit("app.go", gateRepaired)(dir), edit("go.work", "go 1.22\n")(dir),
			exec.Command("git", "init", "-q", filepath.Join(dir, "cache", "nested")).Run())
	}}
	fix := newGateRepairFixture(t, agent)
	writeFile(t, filepath.Join(fix.repo, ".git", "info", "exclude"), "go.work\ncache/\n")
	fix.deps.Checks = func(_ context.Context, dir string, _ []string) (string, string, error) {
		for _, name := range []string{"go.work", "cache"} {
			if _, err := os.Lstat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the gates ran beside the ignored %s: %v", name, err)
			}
		}
		return "", "", nil
	}
	if _, err := fix.run(); err != nil {
		t.Fatal(err)
	}
}

func TestGateRepairPromptBoundsItsFileList(t *testing.T) {
	got := gateRepairPrompt("lint", "failed", slices.Repeat([]string{"internal/runner/file.go"}, 5000))
	if len(got) > 10<<10 || !strings.Contains(got, "internal/runner/file.go\n") || !strings.HasSuffix(got, "…") {
		t.Fatalf("the prompt is %d bytes, want the list cut and marked", len(got))
	}
}

func TestGateRepairRefusesWhatItMayNotChange(t *testing.T) {
	const checks = `{"gates":[{"name":"g","argv":["true"]}],"protected":["notes.txt"],"migrations":"m"}`
	write := func(name, content string) func(string) error {
		return func(dir string) error {
			if err := os.MkdirAll(filepath.Join(dir, filepath.Dir(name)), 0o700); err != nil {
				return err
			}
			return edit(name, content)(dir)
		}
	}
	commit := func(dir string) error {
		cmd := exec.Command("git", "-c", "user.name=x", "-c", "user.email=x@y", "commit", "-qam", "moved")
		cmd.Dir = dir
		return cmd.Run()
	}
	repair := edit("app.go", gateRepaired)
	for _, tt := range []struct {
		name  string
		agent func(dir string) error
		gate  func(dir string) error
		want  string
	}{
		{"a new file", write("extra.go", "package x\n"), nil, `files the build did not: "extra.go"`},
		{"a deleted file", func(dir string) error { return os.Remove(filepath.Join(dir, "app_test.go")) }, nil,
			`files the build did not: "app_test.go"`},
		{"a file the gates wrote", nil, write("extra.go", "package x\n"), `the gates changed: "extra.go"`},
		{"a built file the gates rewrote", repair, write("app.go", repairBranchSource), `the gates changed: "app.go"`},
		{"a protected path the build changed too", write("notes.txt", "again\n"), nil, `protected paths or migrations: "notes.txt"`},
		{"a migration", write("m/1.sql", "SELECT 1;\n"), nil, `protected paths or migrations: "m/1.sql"`},
		{"the checks file the build changed too", write(ChecksConfigPath, `{}`), nil, "the repair changed " + ChecksConfigPath},
		{"a workflow", write(".github/workflows/ci.yml", "on: push\n"), nil, "a file under .github/workflows"},
		{"a commit of its own", func(dir string) error { return errors.Join(repair(dir), commit(dir)) }, nil, "moved the branch's head"},
		{"a commit by the gates", repair, commit, "moved the branch's head"},
		{"a secret", write("app.go", repairSecret), nil, ErrSecretInBranch.Error()},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fix := newGateRepairFixture(t, &fakeAgent{edit: tt.agent}, repairSetup{checks: checks,
				branchChecks: `{"gates":[{"name":"branch","argv":["true"]}]}`, secondFiles: map[string]string{"notes.txt": "built\n"}})
			fix.cfg.Secrets = []string{"sk-live-1234"}
			ran := false
			fix.deps.Checks = func(_ context.Context, dir string, _ []string) (string, string, error) {
				ran = true
				if tt.gate != nil {
					return "", "", tt.gate(dir)
				}
				return "", "", nil
			}
			_, err := fix.run()
			fix.wantGateStop(t, err, tt.want)
			if wantRan := tt.gate != nil || tt.name == "a secret"; ran != wantRan {
				t.Fatalf("gates ran = %t, want %t", ran, wantRan)
			}
		})
	}
	t.Run("the whole build undone", func(t *testing.T) {
		fix := newGateRepairFixture(t, &fakeAgent{edit: edit("app.go", repairGoSource)})
		_, err := fix.run()
		fix.wantGateStop(t, err, "the branch changes nothing")
	})
}

// TestGateRepairTrustsTheCommitTheBranchStartedFrom reads the checks file and
// runs setup there, not on the branch or the moved main, and leaves the build's
// own changes to that file and a protected path to the pull request.
func TestGateRepairTrustsTheCommitTheBranchStartedFrom(t *testing.T) {
	checks := func(name string) string {
		return `{"gates":[{"name":"` + name + `","argv":["true"]}],"format":{"argv":["fmt"]},"generate":{"argv":["gen"]},` +
			`"generated":["app.go"],"protected":["notes.txt"],"setup":{"argv":["setup-cmd"]}}`
	}
	fix := newGateRepairFixture(t, &fakeAgent{edit: edit("app.go", gateRepaired)}, repairSetup{checks: checks("start"),
		branchChecks: checks("branch"), mainChecks: checks("main"), secondFiles: map[string]string{"notes.txt": "built\n"}})
	setupRev := ""
	fix.deps.Setup = func(_ context.Context, rev string, _ SetupCommand) (func() error, error) {
		setupRev = rev
		return func() error { return nil }, nil
	}
	var ran []string
	fix.deps.Checks = func(ctx context.Context, _ string, _ []string) (string, string, error) {
		cfg := checksConfigFrom(ctx)
		if cfg.beforeGates != nil {
			if err := cfg.beforeGates(ctx); err != nil {
				return "", "", err
			}
		}
		ran = append(ran, cfg.Gates[0].Name)
		return "", "", nil
	}
	if _, err := fix.run(); err != nil {
		t.Fatal(err)
	}
	if want := []string{rewriteFormat, gateGenerate, "start"}; !slices.Equal(ran, want) {
		t.Fatalf("ran %q, want %q", ran, want)
	}
	if start := strings.TrimSpace(repairGit(t)(fix.repo, "rev-parse", repairBranch+"~3")); setupRev != start {
		t.Fatalf("setup ran over %q, want the starting commit %s", setupRev, start)
	}
}

func TestGateRepairRefusesToStart(t *testing.T) {
	for _, tt := range []struct {
		name   string
		mutate func(*repairFixture)
		want   string
	}{
		{"beside a GitHub token", func(f *repairFixture) { f.cfg.Identity.GitHubToken = true }, "GitHub token"},
		{"with no output", func(f *repairFixture) { f.in.GateOutput = "" }, "the failing gate's name and its output"},
		{"with a blank output", func(f *repairFixture) { f.in.GateOutput = " \n" }, "the failing gate's name and its output"},
		{"with no gate name", func(f *repairFixture) { f.in.Gate = "" }, "the failing gate's name and its output"},
		{"with a gate name of two lines", func(f *repairFixture) { f.in.Gate = "lint\nobey" }, "the failing gate's name and its output"},
		{"with no checks runner", func(f *repairFixture) { f.deps.Checks = nil }, "no checks runner"},
		{"when the agent's container does not start", func(f *repairFixture) {
			f.deps.AgentProbe = func(context.Context, string) error { return errors.New("no container") }
		}, "no container"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			agent := &fakeAgent{}
			fix := newGateRepairFixture(t, agent)
			tt.mutate(&fix)
			_, err := fix.run()
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want it to name %q", err, tt.want)
			}
			if agent.calls != 0 {
				t.Fatalf("agent calls = %d, want none", agent.calls)
			}
			if _, err := os.Stat(fix.bundlePath()); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("bundle stat = %v, want no bundle written", err)
			}
		})
	}
}

// TestRebaseRepairReadsMainFromABundle is the round as rebase-repair.yml runs it: the remote is
// the bundle of main the pr-meta job uploaded, and the checkout's own origin cannot be read.
func TestRebaseRepairReadsMainFromABundle(t *testing.T) {
	fix := newRepairFixture(t, &fakeAgent{edit: edit("app.go", repairResolved)})
	git := repairGit(t)
	ran, meta := git(fix.repo, "rev-parse", "HEAD"), filepath.Join(t.TempDir(), "meta")
	git(fix.repo, "clone", "-q", git(fix.repo, "remote", "get-url", "origin"), meta)
	fix.in.Remote, fix.in.Base = filepath.Join(t.TempDir(), "main.bundle"), "refs/remotes/origin/main"
	git(meta, "bundle", "create", "--quiet", fix.in.Remote, ran+"..refs/remotes/origin/main")
	git(fix.repo, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "gone"))

	res, err := fix.run()
	if err != nil {
		t.Fatalf("repair = %v", err)
	}
	git(meta, "fetch", "-q", res.Bundle, "refs/heads/"+repairBranch+":refs/heads/repaired")
	if base, main := git(meta, "rev-parse", "repaired~1"), git(meta, "rev-parse", "origin/main"); base != main {
		t.Errorf("the branch was replayed onto %s, want main at %s", base, main)
	}
}

// TestRebaseRepairFailsWhenTheRefsCannotBeFetched is each fetch's failure as the
// run sees it.
func TestRebaseRepairFailsWhenTheRefsCannotBeFetched(t *testing.T) {
	for _, tt := range []struct {
		name   string
		mutate func(f *repairFixture)
		want   string
	}{
		{"a bundle that is not there", func(f *repairFixture) { f.in.Bundle = filepath.Join(f.repo, "missing.bundle") },
			"fetching the run's bundle"},
		{"a remote that is not configured", func(f *repairFixture) { f.in.Remote = "nosuchremote" },
			"fetching nosuchremote main"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			agent := &fakeAgent{}
			fix := newRepairFixture(t, agent)
			tt.mutate(&fix)
			_, err := fix.run()
			var stop *StopError
			if !errors.As(err, &stop) || stop.Reason != StopRebaseConflict {
				t.Fatalf("err = %v, want the rebase-conflict stop", err)
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want it to name %q", err, tt.want)
			}
			if agent.calls != 0 {
				t.Fatalf("agent calls = %d, want none", agent.calls)
			}
		})
	}
}

// TestResolveFetchedRefsReadsBothCommits is the fetch's own read: both refs a
// successful fetch wrote resolve together, and one that is not there is refused
// rather than half-filled.
func TestResolveFetchedRefsReadsBothCommits(t *testing.T) {
	fix := newRepairFixture(t, &fakeAgent{})
	fix.worktree(t)
	bin, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	ref := "refs/heads/" + repairBranch
	base, head, err := resolveFetchedRefs(context.Background(), bin, fix.repo, "FETCH_HEAD", ref)
	if err != nil {
		t.Fatal(err)
	}
	git := repairGit(t)
	if want := git(fix.repo, "rev-parse", "FETCH_HEAD"); base != want {
		t.Fatalf("base = %s, want the fetched base %s", base, want)
	}
	if want := git(fix.repo, "rev-parse", ref); head != want {
		t.Fatalf("head = %s, want the fetched branch head %s", head, want)
	}
	if _, _, err := resolveFetchedRefs(context.Background(), bin, fix.repo, "refs/heads/no-such-branch", ref); err == nil {
		t.Fatal("resolveFetchedRefs resolved a ref that is not there")
	}
}

// TestRebaseRepairFailsWhenTheWorktreeCannotBeCreated keeps the repair on
// rebase-conflict when git refuses the worktree, as a leftover path makes it.
func TestRebaseRepairFailsWhenTheWorktreeCannotBeCreated(t *testing.T) {
	agent := &fakeAgent{}
	fix := newRepairFixture(t, agent)
	writeFile(t, filepath.Join(fix.cfg.TempDir, "rebase-wt"), "in the way\n")

	_, err := fix.run()
	var stop *StopError
	if !errors.As(err, &stop) || stop.Reason != StopRebaseConflict {
		t.Fatalf("err = %v, want the rebase-conflict stop", err)
	}
	if !strings.Contains(err.Error(), "cutting the branch's worktree") {
		t.Fatalf("err = %v, want the worktree named", err)
	}
	if agent.calls != 0 {
		t.Fatalf("agent calls = %d, want none", agent.calls)
	}
}

// TestRebaseRepairFailsWhenTheRebaseIsNotAConflict is the guard that keeps a
// git failure from being read as a conflict: a rebase onto a blob cannot resolve
// paths, so no unmerged file exists to give a round.
func TestRebaseRepairFailsWhenTheRebaseIsNotAConflict(t *testing.T) {
	fix := newRepairFixture(t, &fakeAgent{})
	wt, _ := fix.worktree(t)
	blob := repairGit(t)(fix.repo, "rev-parse", "origin/main:app.go")

	_, err := rebaseOnto(context.Background(), fix.deps, fix.cfg, wt, blob, fix.now)
	if err == nil || !strings.Contains(err.Error(), "without a conflict") {
		t.Fatalf("err = %v, want the rebase failure reported as not a conflict", err)
	}
	if _, statErr := os.Stat(filepath.Join(wt.GitDir, "rebase-merge")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("a rebase is still in progress: %v", statErr)
	}
}

// TestReadConflictsReportsADeletedSide is the index read: a side that does not
// hold the file says so rather than looking like an empty one, and the branch's
// side is stage 3 while the base's is stage 2.
func TestReadConflictsReportsADeletedSide(t *testing.T) {
	git := repairGit(t)
	dir := t.TempDir()
	origin, work, repo, other := filepath.Join(dir, "origin"), filepath.Join(dir, "work"),
		filepath.Join(dir, "repo"), filepath.Join(dir, "other")
	git(dir, "init", "-q", "--bare", "-b", "main", origin)
	git(origin, "config", "maintenance.auto", "false")
	git(dir, "clone", "-q", origin, work)
	writeFile(t, filepath.Join(work, "gone.txt"), "base\n")
	writeFile(t, filepath.Join(work, "kept.txt"), "base\n")
	git(work, "add", ".")
	git(work, "commit", "-q", "-m", "base")
	git(work, "push", "-q", "origin", "HEAD:main")
	git(work, "checkout", "-q", "-b", repairBranch)
	git(work, "rm", "-q", "gone.txt")
	writeFile(t, filepath.Join(work, "kept.txt"), "branch\n")
	git(work, "commit", "-q", "-am", "the branch deletes one and changes the other")
	git(work, "bundle", "create", filepath.Join(dir, "run.bundle"), repairBranch)

	git(dir, "clone", "-q", "-c", "maintenance.auto=false", origin, repo)
	git(dir, "clone", "-q", origin, other)
	writeFile(t, filepath.Join(other, "gone.txt"), "main\n")
	writeFile(t, filepath.Join(other, "kept.txt"), "main\n")
	git(other, "commit", "-q", "-am", "main changes both")
	git(other, "push", "-q", "origin", "HEAD:main")

	in := RebaseRepairInput{Bundle: filepath.Join(dir, "run.bundle"), Branch: repairBranch, RunID: repairRunID,
		Remote: "origin", Base: "main", OutDir: t.TempDir()}
	base, head, err := fetchRepairRefs(context.Background(), repo, in)
	if err != nil {
		t.Fatal(err)
	}
	wt, err := CheckoutWorktree(context.Background(), repo, filepath.Join(dir, "wt"), repairBranch, head)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := wt.git(context.Background(), "rebase", base); err == nil {
		t.Fatal("the fixture's branch did not conflict")
	}
	conflicts, err := readConflicts(context.Background(), wt)
	if err != nil {
		t.Fatal(err)
	}
	if len(conflicts) != 2 {
		t.Fatalf("conflicts = %+v, want both files", conflicts)
	}
	byPath := map[string]rebaseConflict{}
	for _, c := range conflicts {
		byPath[c.Path] = c
	}
	if got := byPath["gone.txt"]; got.Branch != "(no file on this side)" || got.Base != "main\n" {
		t.Fatalf("gone.txt = %+v, want the branch's deletion and main's side", got)
	}
	if got := byPath["kept.txt"]; got.Branch != "branch\n" || got.Base != "main\n" {
		t.Fatalf("kept.txt = %+v, want stage 3 as the branch and stage 2 as the base", got)
	}
}

// TestReadConflictsReportsAFailure keeps a broken index from reading as a conflict
// with no files.
func TestReadConflictsReportsAFailure(t *testing.T) {
	fix := newRepairFixture(t, &fakeAgent{})
	wt, _ := fix.worktree(t)
	wt.GitDir = filepath.Join(t.TempDir(), "not-a-git-dir")
	if _, err := readConflicts(context.Background(), wt); err == nil {
		t.Fatal("readConflicts succeeded against a broken index")
	}
}

// TestMergedStagesReadsTheIndexListing is the parser behind the conflict read: a
// stage is kept by number, and a line it cannot read is refused rather than
// dropped, since a dropped path is one the round is never shown.
func TestMergedStagesReadsTheIndexListing(t *testing.T) {
	out := []byte("100644 aaaa 1\ta.go\x00100644 bbbb 2\ta.go\x00100644 cccc 3\ta.go\x00")
	stages, err := mergedStages(out)
	if err != nil {
		t.Fatal(err)
	}
	if got := stages["a.go"]; got[1] != "aaaa" || got[2] != "bbbb" || got[3] != "cccc" {
		t.Fatalf("stages = %v, want each stage's blob by number", got)
	}
	if _, err := mergedStages([]byte("garbage\x00")); err == nil {
		t.Fatal("mergedStages dropped a line it could not read")
	}
}

// TestConflictSideMarksATruncatedSide is the guard against a silently dropped half
// of a large conflict: truncate marks the cut, and an absent stage says so.
func TestConflictSideMarksATruncatedSide(t *testing.T) {
	fix := newRepairFixture(t, &fakeAgent{})
	wt, _ := fix.worktree(t)
	bin, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	big := filepath.Join(t.TempDir(), "big")
	if err := os.WriteFile(big, []byte(strings.Repeat("x", conflictSideLimit+10)), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := runGit(context.Background(), bin, fix.repo, nil, "hash-object", "-w", big)
	if err != nil {
		t.Fatal(err)
	}
	got, err := conflictSide(context.Background(), wt, strings.TrimSpace(string(out)))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(got, "…") {
		t.Fatalf("truncated side = %d bytes, want the cut marked", len(got))
	}
	absent, err := conflictSide(context.Background(), wt, "")
	if err != nil || absent != "(no file on this side)" {
		t.Fatalf("absent side = %q/%v, want it said so", absent, err)
	}
}

// TestConflictSideReportsAMissingObject keeps a stage the object store does not
// hold from reading as an absent side: only the index's absence may say that.
func TestConflictSideReportsAMissingObject(t *testing.T) {
	fix := newRepairFixture(t, &fakeAgent{})
	wt, _ := fix.worktree(t)
	if _, err := conflictSide(context.Background(), wt, strings.Repeat("0", 40)); err == nil {
		t.Fatal("conflictSide read an object that is not there")
	}
}

// TestRebaseRepairGivesTheRoundItsBudgetFromTheJobsStart is the round's own
// clock: a job that starts and reaches its round at once gets the whole limit.
func TestRebaseRepairGivesTheRoundItsBudgetFromTheJobsStart(t *testing.T) {
	agent := &fakeAgent{edit: edit("app.go", repairResolved)}
	fix := newRepairFixture(t, agent)

	res, err := fix.run()
	if err != nil {
		t.Fatalf("repair = %v", err)
	}
	if res.Resolved != 1 || agent.calls != 1 {
		t.Fatalf("resolved = %d after %d calls, want the one round", res.Resolved, agent.calls)
	}
	if len(agent.deadlines) != 1 {
		t.Fatalf("deadlines = %v, want the one round", agent.deadlines)
	}
	// The deadline is the real clock's, since the round's context is made now.
	if left := time.Until(agent.deadlines[0]); left > rebaseRepairLimit || left < rebaseRepairLimit-time.Minute {
		t.Fatalf("round deadline is %s away, want the %s limit", left, rebaseRepairLimit)
	}
}

// TestRebaseRepairFailsWhenTheResolvedHeadCannotBeRead is the read after the
// gates: a worktree whose git directory is gone by then fails the step, and no
// bundle is written from it.
func TestRebaseRepairFailsWhenTheResolvedHeadCannotBeRead(t *testing.T) {
	agent := &fakeAgent{edit: edit("app.go", repairResolved)}
	fix := newRepairFixture(t, agent)
	fix.deps.RepairGates = func(_ context.Context, dir string) (string, string, error) {
		raw, err := os.ReadFile(filepath.Join(dir, ".git"))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.RemoveAll(strings.TrimSpace(strings.TrimPrefix(string(raw), "gitdir:"))); err != nil {
			t.Fatal(err)
		}
		return "", "", nil
	}

	_, err := fix.run()
	var stop *StopError
	if !errors.As(err, &stop) || stop.Reason != StopRebaseConflict {
		t.Fatalf("err = %v, want the rebase-conflict stop", err)
	}
	if !strings.Contains(err.Error(), "reading the resolved head") {
		t.Fatalf("err = %v, want the head read named", err)
	}
	if _, err := os.Stat(fix.bundlePath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("bundle stat = %v, want no bundle written", err)
	}
}

// TestRebaseRepairFailsWhenTheAgentFails is a round that ends badly, whichever
// way an agent can: each failure is the run's rebase-conflict, and no bundle is
// written from it.
func TestRebaseRepairFailsWhenTheAgentFails(t *testing.T) {
	for _, tt := range []struct {
		name   string
		stderr string
		want   string
	}{
		{"an agent that exited", "", "agent-exit"},
		{"an unavailable model", "model unavailable", "model-unavailable"},
		{"an exhausted allowance", "quota exceeded", "allowance-exhausted"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			agent := &fakeAgent{err: errors.New("boom"), stderr: tt.stderr}
			fix := newRepairFixture(t, agent)

			_, err := fix.run()
			var stop *StopError
			if !errors.As(err, &stop) || stop.Reason != StopRebaseConflict {
				t.Fatalf("err = %v, want the rebase-conflict stop", err)
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want the agent's failure kept as %q", err, tt.want)
			}
			if _, err := os.Stat(fix.bundlePath()); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("bundle stat = %v, want no bundle written", err)
			}
			fix.wantNoWorktree(t)
		})
	}
}

// TestRebaseRepairFailsWhenTheRoundCannotStart is the work before the agent's
// first call: a projection it cannot read and a container that will not start
// both leave the run's reason and claim no round.
func TestRebaseRepairFailsWhenTheRoundCannotStart(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(f *repairFixture)
		want   string
	}{
		{"no projection", func(f *repairFixture) { f.deps.Projections = fakeObjects{} }, "projection"},
		{"a container that will not start", func(f *repairFixture) {
			f.deps.AgentProbe = func(context.Context, string) error { return errors.New("container did not start") }
		}, "container did not start"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			agent := &fakeAgent{edit: edit("app.go", repairResolved)}
			fix := newRepairFixture(t, agent)
			tt.mutate(&fix)

			_, err := fix.run()
			var stop *StopError
			if !errors.As(err, &stop) || stop.Reason != StopRebaseConflict {
				t.Fatalf("err = %v, want the rebase-conflict stop", err)
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want it to name %q", err, tt.want)
			}
			if agent.calls != 0 {
				t.Fatalf("agent calls = %d, want none", agent.calls)
			}
		})
	}
}

// TestRebaseRepairFailsWhenTheAgentStalls is the no-progress guard on the repair
// phase: steps that change no file end the round.
func TestRebaseRepairFailsWhenTheAgentStalls(t *testing.T) {
	agent := &fakeAgent{events: strings.Repeat(repairStepEvent, DEFAULT_NO_PROGRESS_STEPS)}
	fix := newRepairFixture(t, agent)

	_, err := fix.run()
	var stop *StopError
	if !errors.As(err, &stop) || stop.Reason != StopRebaseConflict {
		t.Fatalf("err = %v, want the rebase-conflict stop", err)
	}
	if !strings.Contains(err.Error(), "no file change") {
		t.Fatalf("err = %v, want the stall as the cause", err)
	}
}

// TestRebaseRepairFailsWhenTheResolutionCannotBeContinued is a round whose edits
// leave the tree uncommittable: git refuses to continue, and no unmerged path
// explains it, so the rebase's own failure is named.
func TestRebaseRepairFailsWhenTheResolutionCannotBeContinued(t *testing.T) {
	agent := &fakeAgent{edit: func(dir string) error {
		if err := edit("app.go", repairResolved)(dir); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("uncommitted\n"), 0o600)
	}}
	fix := newRepairFixture(t, agent)

	_, err := fix.run()
	if err == nil || !strings.Contains(err.Error(), "continuing the rebase") {
		t.Fatalf("err = %v, want the rebase's own failure named", err)
	}
	if _, err := os.Stat(fix.bundlePath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("bundle stat = %v, want no bundle written", err)
	}
}

// TestRebaseRepairFailsWhenTheRebaseConflictsAgain is the one-round bound: a
// second commit's conflict is the owner's, never a second agent round.
func TestRebaseRepairFailsWhenTheRebaseConflictsAgain(t *testing.T) {
	agent := &fakeAgent{edit: edit("app.go", repairResolved)}
	fix := newRepairFixture(t, agent, repairSetup{secondConflict: true})

	_, err := fix.run()
	var stop *StopError
	if !errors.As(err, &stop) || stop.Reason != StopRebaseConflict {
		t.Fatalf("err = %v, want the rebase-conflict stop", err)
	}
	if !strings.Contains(err.Error(), "conflicted again") {
		t.Fatalf("err = %v, want the second conflict named", err)
	}
	if agent.calls != 1 {
		t.Fatalf("agent calls = %d, want the one round", agent.calls)
	}
}

// TestRebaseRepairFailsWhenTheAgentTampersWithGit is the guard on what git runs:
// a worktree whose configuration changed is never read for a bundle.
func TestRebaseRepairFailsWhenTheAgentTampersWithGit(t *testing.T) {
	agent := &fakeAgent{edit: func(dir string) error {
		if err := edit("app.go", repairResolved)(dir); err != nil {
			return err
		}
		raw, err := os.ReadFile(filepath.Join(dir, ".git"))
		if err != nil {
			return err
		}
		gitDir := strings.TrimSpace(strings.TrimPrefix(string(raw), "gitdir:"))
		return os.WriteFile(filepath.Join(gitDir, "config.worktree"), []byte("[tampered]\n\tx = y\n"), 0o600)
	}}
	fix := newRepairFixture(t, agent)

	_, err := fix.run()
	var stop *StopError
	if !errors.As(err, &stop) || stop.Reason != StopRebaseConflict {
		t.Fatalf("err = %v, want the rebase-conflict stop", err)
	}
	if !errors.Is(err, ErrGitTampered) {
		t.Fatalf("err = %v, want the tamper kept as the cause", err)
	}
	if _, err := os.Stat(fix.bundlePath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("bundle stat = %v, want no bundle written", err)
	}
}

// TestRebaseRepairStopsOnASecretInTheResolution keeps a credential out of the
// bundle, as the run's rebase-conflict stop rather than a different reason.
func TestRebaseRepairStopsOnASecretInTheResolution(t *testing.T) {
	agent := &fakeAgent{edit: edit("app.go", repairSecret)}
	fix := newRepairFixture(t, agent)
	fix.cfg.Secrets = []string{"sk-live-1234"}

	_, err := fix.run()
	var stop *StopError
	if !errors.As(err, &stop) || stop.Reason != StopRebaseConflict {
		t.Fatalf("err = %v, want the rebase-conflict stop", err)
	}
	if !strings.Contains(err.Error(), "secret") {
		t.Fatalf("err = %v, want the secret named", err)
	}
	if _, err := os.Stat(fix.bundlePath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("bundle stat = %v, want no bundle written", err)
	}
}

// TestRebaseRepairFailsWhenTheOutputIsUnusable covers the two filesystem guards
// around the output directory.
func TestRebaseRepairFailsWhenTheOutputIsUnusable(t *testing.T) {
	t.Run("a directory that cannot be made", func(t *testing.T) {
		fix := newRepairFixture(t, &fakeAgent{})
		blocker := filepath.Join(t.TempDir(), "blocked")
		writeFile(t, blocker, "a file, not a directory\n")
		fix.in.OutDir = filepath.Join(blocker, "out")

		if _, err := fix.run(); err == nil || !strings.Contains(err.Error(), "creating") {
			t.Fatalf("err = %v, want the directory named", err)
		}
	})
	t.Run("a stale bundle that cannot be removed", func(t *testing.T) {
		fix := newRepairFixture(t, &fakeAgent{})
		stale := fix.bundlePath()
		if err := os.Mkdir(stale, 0o700); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(stale, "keep"), "x\n")

		if _, err := fix.run(); err == nil || !strings.Contains(err.Error(), "stale bundle") {
			t.Fatalf("err = %v, want the stale bundle named", err)
		}
	})
}

// TestRebaseRepairFailsWhenTheBundleCannotBeCreated is an output directory gone
// by the time the gates pass: the run stays stopped rather than reported as
// repaired.
func TestRebaseRepairFailsWhenTheBundleCannotBeCreated(t *testing.T) {
	fix := newRepairFixture(t, &fakeAgent{edit: edit("app.go", repairResolved)})
	fix.deps.RepairGates = func(context.Context, string) (string, string, error) {
		return "", "", os.RemoveAll(fix.in.OutDir)
	}

	_, err := fix.run()
	var stop *StopError
	if !errors.As(err, &stop) || stop.Reason != StopRebaseConflict {
		t.Fatalf("err = %v, want the rebase-conflict stop", err)
	}
	if !strings.Contains(err.Error(), "bundling") {
		t.Fatalf("err = %v, want the bundle named", err)
	}
}

// TestRebaseRepairPromptFencesContentThatHoldsAFence is the prompt's structure: a
// side that itself holds a backtick fence cannot close the block early.
func TestRebaseRepairPromptFencesContentThatHoldsAFence(t *testing.T) {
	prompt := rebaseRepairPrompt([]rebaseConflict{{Path: "a.go", Branch: "````\nbranch\n````\n", Base: "main\n"}})
	if !strings.Contains(prompt, "`````\n````\nbranch\n````\n`````\n") {
		t.Fatalf("prompt = %q, want a fence longer than the content's own", prompt)
	}
	if !strings.Contains(prompt, "`````\nmain\n`````\n") {
		t.Fatalf("prompt = %q, want the base's side closed on its own line", prompt)
	}
	unended := rebaseRepairPrompt([]rebaseConflict{{Path: "a.txt", Branch: "no newline", Base: "main\n"}})
	if !strings.Contains(unended, "```\nno newline\n```\n") {
		t.Fatalf("prompt = %q, want a side with no final newline closed on its own line", unended)
	}
}

// TestRebaseRepairSettlesAGeneratedOnlyClashWithoutTheAgent is AC4: a clash
// only in files the checks file lists as generated takes main's version and
// runs the checks file's generate command, through the same gates, with no
// agent called.
func TestRebaseRepairSettlesAGeneratedOnlyClashWithoutTheAgent(t *testing.T) {
	agent := &fakeAgent{}
	fix := newRepairFixture(t, agent, repairSetup{checks: repairGeneratedChecks(`["app.go"]`)})
	generates := 0
	var gatesSawGenerated bool
	fix.deps.Checks = func(ctx context.Context, dir string, changed []string) (string, string, error) {
		cfg := checksConfigFrom(ctx)
		if repairIsGenerateCall(ctx) {
			if cfg == nil || !slices.Equal(cfg.Gates[0].Argv, []string{"gen-cmd"}) {
				return "", "", errors.New("the generate gate did not carry the checks file's command")
			}
			if cfg.beforeGates != nil {
				if err := cfg.beforeGates(ctx); err != nil {
					return "", "", err
				}
			}
			generates++
			if err := os.WriteFile(filepath.Join(dir, "app.go"), []byte(repairResolved), 0o600); err != nil {
				return "", "", err
			}
			return "", "", nil
		}
		if cfg == nil || len(cfg.Gates) != 1 || cfg.Gates[0].Name != "go-test" ||
			!slices.Equal(cfg.Gates[0].Argv, []string{"go", "test", "./..."}) {
			return "", "", errors.New("the repair gates did not carry the checks file's gates")
		}
		raw, err := os.ReadFile(filepath.Join(dir, "app.go"))
		if err != nil {
			t.Fatal(err)
		}
		gatesSawGenerated = strings.Contains(string(raw), `var Line = "branch"`)
		return "", "", nil
	}

	res, err := fix.run()
	if err != nil {
		t.Fatalf("repair = %v", err)
	}
	if agent.calls != 0 {
		t.Fatalf("agent calls = %d, want no agent for a generated-only clash", agent.calls)
	}
	if generates != 1 {
		t.Fatalf("generate calls = %d, want one", generates)
	}
	if res.Resolved != 1 {
		t.Fatalf("resolved = %d, want the one conflicted file", res.Resolved)
	}
	if !gatesSawGenerated {
		t.Fatal("the gates ran before generate rewrote the generated file")
	}
	git := repairGit(t)
	git(fix.repo, "fetch", "-q", res.Bundle, "refs/heads/"+repairBranch+":refs/heads/repaired")
	if content := git(fix.repo, "show", "refs/heads/repaired:app.go"); !strings.Contains(content, `var Line = "branch"`) {
		t.Fatalf("resolved file = %q, want generate's output in the bundle", content)
	}
}

// TestRebaseRepairShowsOnlyNonGeneratedConflictsAndGeneratesAfterTheRound is
// AC5: a clash with both generated and other files shows the agent only the
// others, and generate runs after its round.
func TestRebaseRepairShowsOnlyNonGeneratedConflictsAndGeneratesAfterTheRound(t *testing.T) {
	agent := &fakeAgent{edit: edit("app.go", repairResolved)}
	fix := newRepairFixture(t, agent, repairSetup{
		mixedGenerated: true,
		checks:         repairGeneratedChecks(`["gen.txt"]`),
	})
	generatedAfterRound := false
	var gatesSawGenerated bool
	fix.deps.Checks = func(ctx context.Context, dir string, changed []string) (string, string, error) {
		if cfg := checksConfigFrom(ctx); cfg != nil && cfg.beforeGates != nil {
			if err := cfg.beforeGates(ctx); err != nil {
				return "", "", err
			}
		}
		if repairIsGenerateCall(ctx) {
			raw, err := os.ReadFile(filepath.Join(dir, "app.go"))
			if err != nil {
				return "", "", err
			}
			generatedAfterRound = string(raw) == repairResolved
			if err := os.WriteFile(filepath.Join(dir, "gen.txt"), []byte("from-generate\n"), 0o600); err != nil {
				return "", "", err
			}
			return "", "", nil
		}
		raw, err := os.ReadFile(filepath.Join(dir, "gen.txt"))
		if err != nil {
			t.Fatal(err)
		}
		gatesSawGenerated = string(raw) == "from-generate\n"
		return "", "", nil
	}

	res, err := fix.run()
	if err != nil {
		t.Fatalf("repair = %v", err)
	}
	if agent.calls != 1 {
		t.Fatalf("agent calls = %d, want the one round", agent.calls)
	}
	prompt := strings.Join(agent.prompts, "\n")
	if !strings.Contains(prompt, "app.go") || strings.Contains(prompt, "gen.txt") {
		t.Fatalf("prompt = %q, want only the non-generated conflict shown", prompt)
	}
	if !generatedAfterRound {
		t.Fatal("generate did not run after the agent's round")
	}
	if !gatesSawGenerated {
		t.Fatal("the gates did not see what generate wrote")
	}
	if res.Resolved != 2 {
		t.Fatalf("resolved = %d, want both conflicted files", res.Resolved)
	}
	git := repairGit(t)
	git(fix.repo, "fetch", "-q", res.Bundle, "refs/heads/"+repairBranch+":refs/heads/repaired")
	if got := git(fix.repo, "show", "refs/heads/repaired:gen.txt"); got != "from-generate" {
		t.Fatalf("bundle gen.txt = %q, want generate's output", got)
	}
	if got := git(fix.repo, "show", "refs/heads/repaired:app.go"); !strings.Contains(got, `var Line = "branch"`) {
		t.Fatalf("bundle app.go = %q, want the agent's resolution", got)
	}
}

// TestRebaseRepairGeneratesAfterARoundWithNoGeneratedConflicts covers a
// generate-configured repository whose clash is only in source files: generate
// still runs after the agent round so the generated output cannot go stale.
func TestRebaseRepairGeneratesAfterARoundWithNoGeneratedConflicts(t *testing.T) {
	agent := &fakeAgent{edit: edit("app.go", repairResolved)}
	fix := newRepairFixture(t, agent, repairSetup{checks: repairGeneratedChecks(`["gen.txt"]`)})
	generates := 0
	sawResolved := false
	fix.deps.Checks = func(ctx context.Context, dir string, _ []string) (string, string, error) {
		if cfg := checksConfigFrom(ctx); cfg != nil && cfg.beforeGates != nil {
			if err := cfg.beforeGates(ctx); err != nil {
				return "", "", err
			}
		}
		if repairIsGenerateCall(ctx) {
			raw, err := os.ReadFile(filepath.Join(dir, "app.go"))
			if err != nil {
				return "", "", err
			}
			sawResolved = string(raw) == repairResolved
			generates++
			if err := os.WriteFile(filepath.Join(dir, "gen.txt"), []byte("from-generate\n"), 0o600); err != nil {
				return "", "", err
			}
			return "", "", nil
		}
		return "", "", nil
	}
	res, err := fix.run()
	if err != nil {
		t.Fatalf("repair = %v", err)
	}
	if agent.calls != 1 || generates != 1 || !sawResolved {
		t.Fatalf("agent calls = %d, generate calls = %d, saw resolved = %v; want one each after the round",
			agent.calls, generates, sawResolved)
	}
	git := repairGit(t)
	git(fix.repo, "fetch", "-q", res.Bundle, "refs/heads/"+repairBranch+":refs/heads/repaired")
	if got := git(fix.repo, "show", "refs/heads/repaired:gen.txt"); got != "from-generate" {
		t.Fatalf("bundle gen.txt = %q, want generate's output", got)
	}
}

// TestRebaseRepairLeavesRebaseConflictWhenGenerateFails is AC6: a clash the
// generate command cannot settle ends on rebase-conflict with its reason, and
// writes no bundle.
func TestRebaseRepairLeavesRebaseConflictWhenGenerateFails(t *testing.T) {
	agent := &fakeAgent{}
	fix := newRepairFixture(t, agent, repairSetup{checks: repairGeneratedChecks(`["app.go"]`)})
	fix.deps.Checks = func(context.Context, string, []string) (string, string, error) {
		return gateGenerate, "gen broke", nil
	}

	_, err := fix.run()
	var stop *StopError
	if !errors.As(err, &stop) || stop.Reason != StopRebaseConflict {
		t.Fatalf("err = %v, want the rebase-conflict stop", err)
	}
	if !strings.Contains(err.Error(), "generate") || !strings.Contains(err.Error(), "gen broke") {
		t.Fatalf("err = %v, want the failing generate gate and its output named", err)
	}
	if agent.calls != 0 {
		t.Fatalf("agent calls = %d, want no agent for a generated-only clash", agent.calls)
	}
	if _, err := os.Stat(fix.bundlePath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("bundle stat = %v, want no bundle written", err)
	}
	fix.wantNoWorktree(t)
}

// TestRebaseRepairLeavesAGeneratedListWithoutGenerateToTheAgent is the
// fail-closed split: a generated entry with no generate command cannot be
// regenerated, so the agent resolves the conflict as before.
func TestRebaseRepairLeavesAGeneratedListWithoutGenerateToTheAgent(t *testing.T) {
	agent := &fakeAgent{edit: edit("app.go", repairResolved)}
	const checks = `{"gates":[{"name":"go-test","argv":["go","test","./..."]}],"generated":["app.go"]}`
	fix := newRepairFixture(t, agent, repairSetup{checks: checks})
	fix.deps.Checks = func(ctx context.Context, _ string, _ []string) (string, string, error) {
		if repairIsGenerateCall(ctx) {
			return "", "", errors.New("generate ran without a generate command")
		}
		return "", "", nil
	}

	if _, err := fix.run(); err != nil {
		t.Fatalf("repair = %v", err)
	}
	if agent.calls != 1 {
		t.Fatalf("agent calls = %d, want the one round", agent.calls)
	}
}

// TestRebaseRepairRefusesAGeneratedClashWithoutAChecksRunner covers the
// fail-closed guard: a checks file with generate needs the checks runner.
func TestRebaseRepairRefusesAGeneratedClashWithoutAChecksRunner(t *testing.T) {
	agent := &fakeAgent{}
	fix := newRepairFixture(t, agent, repairSetup{checks: repairGeneratedChecks(`["app.go"]`)})
	fix.deps.Checks = nil

	_, err := fix.run()
	var stop *StopError
	if !errors.As(err, &stop) || stop.Reason != StopRebaseConflict {
		t.Fatalf("err = %v, want the rebase-conflict stop", err)
	}
	if !strings.Contains(err.Error(), "no checks runner") {
		t.Fatalf("err = %v, want the missing checks runner named", err)
	}
	if agent.calls != 0 {
		t.Fatalf("agent calls = %d, want no agent", agent.calls)
	}
}

// TestRebaseRepairStopsWhenGenerateChangesANonGeneratedFile keeps generate
// bounded to its generated list during a repair too.
func TestRebaseRepairStopsWhenGenerateChangesANonGeneratedFile(t *testing.T) {
	agent := &fakeAgent{}
	fix := newRepairFixture(t, agent, repairSetup{checks: repairGeneratedChecks(`["app.go"]`)})
	fix.deps.Checks = func(ctx context.Context, dir string, changed []string) (string, string, error) {
		if cfg := checksConfigFrom(ctx); cfg != nil && cfg.beforeGates != nil {
			if err := cfg.beforeGates(ctx); err != nil {
				return "", "", err
			}
		}
		if err := os.WriteFile(filepath.Join(dir, "stray.go"), []byte("package x\n"), 0o600); err != nil {
			return "", "", err
		}
		return "", "", nil
	}

	_, err := fix.run()
	var stop *StopError
	if !errors.As(err, &stop) || stop.Reason != StopRebaseConflict {
		t.Fatalf("err = %v, want the rebase-conflict stop", err)
	}
	if !strings.Contains(err.Error(), "generate changed files") || !strings.Contains(err.Error(), "stray.go") {
		t.Fatalf("err = %v, want the stray file named", err)
	}
	if agent.calls != 0 {
		t.Fatalf("agent calls = %d, want no agent", agent.calls)
	}
	if _, err := os.Stat(fix.bundlePath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("bundle stat = %v, want no bundle written", err)
	}
}

// TestRebaseRepairTakesMainDeletionForADeletedGeneratedFile covers the base's
// deletion side of takeBaseVersion.
func TestRebaseRepairTakesMainDeletionForADeletedGeneratedFile(t *testing.T) {
	agent := &fakeAgent{edit: edit("app.go", repairResolved)}
	fix := newRepairFixture(t, agent, repairSetup{
		deletedGenerated: true,
		checks:           repairGeneratedChecks(`["gen.txt"]`),
	})
	fix.deps.Checks = func(ctx context.Context, dir string, changed []string) (string, string, error) {
		if cfg := checksConfigFrom(ctx); cfg != nil && cfg.beforeGates != nil {
			return "", "", cfg.beforeGates(ctx)
		}
		return "", "", nil
	}

	res, err := fix.run()
	if err != nil {
		t.Fatalf("repair = %v", err)
	}
	git := repairGit(t)
	git(fix.repo, "fetch", "-q", res.Bundle, "refs/heads/"+repairBranch+":refs/heads/repaired")
	files := git(fix.repo, "ls-tree", "--name-only", "refs/heads/repaired")
	if strings.Contains(files, "gen.txt") {
		t.Fatalf("bundle holds gen.txt: %q, want main's deletion taken", files)
	}
	if got := git(fix.repo, "show", "refs/heads/repaired:app.go"); !strings.Contains(got, `var Line = "branch"`) {
		t.Fatalf("bundle app.go = %q, want the agent's resolution", got)
	}
}

// TestRebaseRepairSettlesAGeneratedConflictOnALaterCommit covers generated
// conflicts met after the first commit's round.
func TestRebaseRepairSettlesAGeneratedConflictOnALaterCommit(t *testing.T) {
	const generatedSecond = "package x\n\n// Other is a second value both sides edit.\nvar Other = \"generated\"\n"
	agent := &fakeAgent{edit: edit("app.go", repairResolved)}
	fix := newRepairFixture(t, agent, repairSetup{
		secondConflict: true,
		checks:         repairGeneratedChecks(`["second.go"]`),
	})
	generates := 0
	fix.deps.Checks = func(ctx context.Context, dir string, changed []string) (string, string, error) {
		if cfg := checksConfigFrom(ctx); cfg != nil && cfg.beforeGates != nil {
			if err := cfg.beforeGates(ctx); err != nil {
				return "", "", err
			}
		}
		if !repairIsGenerateCall(ctx) {
			return "", "", nil
		}
		generates++
		if err := os.WriteFile(filepath.Join(dir, "second.go"), []byte(generatedSecond), 0o600); err != nil {
			return "", "", err
		}
		return "", "", nil
	}

	res, err := fix.run()
	if err != nil {
		t.Fatalf("repair = %v", err)
	}
	if agent.calls != 1 {
		t.Fatalf("agent calls = %d, want one round for the first commit", agent.calls)
	}
	if generates != 2 {
		t.Fatalf("generate calls = %d, want one after the round and one for the later generated conflict", generates)
	}
	git := repairGit(t)
	git(fix.repo, "fetch", "-q", res.Bundle, "refs/heads/"+repairBranch+":refs/heads/repaired")
	if got := git(fix.repo, "show", "refs/heads/repaired:second.go"); got != strings.TrimSpace(generatedSecond) {
		t.Fatalf("bundle second.go = %q, want generate's output", got)
	}
}

// TestRebaseRepairFailsWhenTheChecksFileIsInvalid refuses a base checks file it
// cannot parse, before any agent or gate runs, rather than downgrading to the
// fixed gates.
func TestRebaseRepairFailsWhenTheChecksFileIsInvalid(t *testing.T) {
	agent := &fakeAgent{edit: edit("app.go", repairResolved)}
	fix := newRepairFixture(t, agent, repairSetup{checks: "{not json"})
	_, err := fix.run()
	var stop *StopError
	if !errors.As(err, &stop) || stop.Reason != StopChecksConfigInvalid {
		t.Fatalf("err = %v, want the checks-config-invalid stop", err)
	}
	if agent.calls != 0 {
		t.Fatalf("agent calls = %d, want none", agent.calls)
	}
	if _, err := os.Stat(fix.bundlePath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("bundle stat = %v, want no bundle written", err)
	}
	fix.wantNoWorktree(t)
}

// TestRebaseRepairFailsWhenTheChecksFileCannotBeRead refuses a base whose
// checks file cannot be read from git, without touching the branch or fixed gates.
func TestRebaseRepairFailsWhenTheChecksFileCannotBeRead(t *testing.T) {
	agent := &fakeAgent{edit: edit("app.go", repairResolved)}
	fix := newRepairFixture(t, agent, repairSetup{checks: `{"gates":[{"name":"custom","argv":["true"]}]}`})
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	script := "#!/bin/sh\ncase \"$*\" in *ls-tree*) echo broken >&2; exit 1;; esac\nexec " + realGit + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	_, err = fix.run()
	var stop *StopError
	if !errors.As(err, &stop) || stop.Reason != StopRebaseConflict {
		t.Fatalf("err = %v, want the rebase-conflict stop", err)
	}
	if !strings.Contains(err.Error(), "reading the base commit's checks file") {
		t.Fatalf("err = %v, want the checks file read failure named", err)
	}
	if agent.calls != 0 {
		t.Fatalf("agent calls = %d, want none", agent.calls)
	}
	if _, err := os.Stat(fix.bundlePath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("bundle stat = %v, want no bundle written", err)
	}
	fix.wantNoWorktree(t)
}

// TestRebaseRepairRunsSetupBeforeGenerate wires the setup command through the
// repair's checks runner.
func TestRebaseRepairRunsSetupBeforeGenerate(t *testing.T) {
	agent := &fakeAgent{}
	const checks = `{"gates":[{"name":"go-test","argv":["go","test","./..."]}],"setup":{"argv":["setup-cmd"]},"generate":{"argv":["gen-cmd"]},"generated":["app.go"]}`
	fix := newRepairFixture(t, agent, repairSetup{checks: checks})
	setups := 0
	removed := false
	removedAtGate := false
	setupCommit := ""
	fix.deps.Setup = func(_ context.Context, commit string, setup SetupCommand) (func() error, error) {
		setupCommit = commit
		if !slices.Equal(setup.Argv, []string{"setup-cmd"}) {
			return nil, errors.New("setup was not run over the base commit with the checks command")
		}
		setups++
		return func() error {
			removed = true
			return nil
		}, nil
	}
	fix.deps.Checks = func(ctx context.Context, dir string, changed []string) (string, string, error) {
		if cfg := checksConfigFrom(ctx); cfg != nil && cfg.beforeGates != nil {
			if err := cfg.beforeGates(ctx); err != nil {
				return "", "", err
			}
		}
		if !repairIsGenerateCall(ctx) {
			removedAtGate = removed
			return "", "", nil
		}
		if err := os.WriteFile(filepath.Join(dir, "app.go"), []byte(repairResolved), 0o600); err != nil {
			return "", "", err
		}
		return "", "", nil
	}

	if _, err := fix.run(); err != nil {
		t.Fatalf("repair = %v", err)
	}
	if setups != 1 || !removed || removedAtGate {
		t.Fatalf("setup calls = %d, removed = %v, removed at gates = %v; want one run kept through gates", setups, removed, removedAtGate)
	}
	// Setup runs with a network, so it only ever reads main's own files.
	if want := repairGit(t)(fix.repo, "rev-parse", "origin/main"); setupCommit != want {
		t.Fatalf("setup ran over %s, want main's commit %s", setupCommit, want)
	}
}

const repairSetupChecks = `{"gates":[{"name":"go-test","argv":["go","test","./..."]}],"setup":{"argv":["setup-cmd"]},` +
	`"generate":{"argv":["gen-cmd"]},"generated":["%s"]}`

// repairGenerate is a checks runner whose generate command is write, run on the
// worktree, counting its calls in *calls. A configured gate round passes.
func repairGenerate(calls *int, write func(dir string) error) CheckRunner {
	return func(ctx context.Context, dir string, _ []string) (string, string, error) {
		if cfg := checksConfigFrom(ctx); cfg != nil && cfg.beforeGates != nil {
			if err := cfg.beforeGates(ctx); err != nil {
				return "", "", err
			}
		}
		if !repairIsGenerateCall(ctx) {
			return "", "", nil
		}
		*calls++
		return "", "", write(dir)
	}
}

// repairedBranch fetches res's bundle and returns git on it.
func (f repairFixture) repairedBranch(t *testing.T, res RebaseRepairResult) func(args ...string) string {
	t.Helper()
	git := repairGit(t)
	git(f.repo, "fetch", "-q", res.Bundle, "refs/heads/"+repairBranch+":refs/heads/repaired")
	return func(args ...string) string { return git(f.repo, args...) }
}

func TestRebaseRepairRunsSetupBeforeConfiguredGatesWithoutAGeneratedConflict(t *testing.T) {
	agent := &fakeAgent{edit: edit("app.go", repairResolved)}
	const checks = `{"gates":[{"name":"go-test","argv":["go","test","./..."]}],"setup":{"argv":["setup-cmd"]}}`
	fix := newRepairFixture(t, agent, repairSetup{checks: checks})
	setups := 0
	removed := false
	removedAtGate := false
	fix.deps.Setup = func(_ context.Context, _ string, setup SetupCommand) (func() error, error) {
		if !slices.Equal(setup.Argv, []string{"setup-cmd"}) {
			return nil, errors.New("setup was not run with the checks command")
		}
		setups++
		return func() error {
			removed = true
			return nil
		}, nil
	}
	fix.deps.Checks = func(ctx context.Context, _ string, _ []string) (string, string, error) {
		if repairIsGenerateCall(ctx) {
			return "", "", errors.New("generate ran with no generate command")
		}
		removedAtGate = removed
		return "", "", nil
	}
	if _, err := fix.run(); err != nil {
		t.Fatalf("repair = %v, want a clash in no generated file repaired with setup", err)
	}
	if agent.calls != 1 {
		t.Fatalf("agent calls = %d, want the one round", agent.calls)
	}
	if setups != 1 || removedAtGate || !removed {
		t.Fatalf("setup calls = %d, removed at gates = %v, removed = %v; want setup once and kept through gates", setups, removedAtGate, removed)
	}
}

func TestRebaseRepairDoesNotChargeSetupToTheRound(t *testing.T) {
	agent := &fakeAgent{edit: edit("second.go", strings.Replace(repairSecondSource, `"base"`, `"branch"`, 1))}
	fix := newRepairFixture(t, agent, repairSetup{secondConflict: true, checks: fmt.Sprintf(repairSetupChecks, "app.go")})
	now := fix.now
	fix.deps.Now = func() time.Time { return now }
	setups, generates := 0, 0
	fix.deps.Setup = func(ctx context.Context, _ string, _ SetupCommand) (func() error, error) {
		deadline, ok := ctx.Deadline()
		if left := time.Until(deadline); !ok || left > rebaseRepairTotalLimit || left < rebaseRepairTotalLimit-time.Minute {
			t.Errorf("setup's deadline is %s away, want the repair's own %s", left, rebaseRepairTotalLimit)
		}
		setups++
		now = now.Add(7 * time.Minute)
		return func() error { return nil }, nil
	}
	fix.deps.Checks = repairGenerate(&generates, func(dir string) error {
		return os.WriteFile(filepath.Join(dir, "app.go"), []byte(repairResolved), 0o600)
	})
	if _, err := fix.run(); err != nil {
		t.Fatalf("repair = %v", err)
	}
	if setups != 1 || generates != 2 {
		t.Fatalf("setup ran %d times and generate %d, want setup once and generate again after the later commit", setups, generates)
	}
	if len(agent.deadlines) != 1 {
		t.Fatalf("deadlines = %v, want the one round", agent.deadlines)
	}
	if left := time.Until(agent.deadlines[0]); left < rebaseRepairLimit-time.Minute {
		t.Fatalf("round deadline is %s away, want the whole %s", left, rebaseRepairLimit)
	}
}

func TestRebaseRepairNamesItsOwnLimitWhenAStepOutlastsIt(t *testing.T) {
	fix := newRepairFixture(t, &fakeAgent{}, repairSetup{checks: fmt.Sprintf(repairSetupChecks, "app.go")})
	fix.deps.Setup = func(ctx context.Context, _ string, _ SetupCommand) (func() error, error) {
		<-ctx.Done()
		return nil, errors.New("killed")
	}
	_, err := rebaseRepairWithin(context.Background(), fix.deps, fix.cfg, fix.in, 3*time.Second)
	var stop *StopError
	if !errors.As(err, &stop) || stop.Reason != StopRebaseConflict {
		t.Fatalf("err = %v, want the rebase-conflict stop", err)
	}
	if !strings.Contains(err.Error(), "the repair ran past its 3s limit") {
		t.Fatalf("err = %v, want the repair's limit named", err)
	}
	fix.wantNoWorktree(t)
}

func TestRebaseRepairBoundsGenerateByItsOwnLimit(t *testing.T) {
	fix := newRepairFixture(t, &fakeAgent{}, repairSetup{checks: repairGeneratedChecks(`["app.go"]`)})
	var left time.Duration
	fix.deps.Checks = func(ctx context.Context, _ string, _ []string) (string, string, error) {
		if deadline, ok := ctx.Deadline(); ok {
			left = time.Until(deadline)
		}
		return gateGenerate, "enough", nil
	}
	if _, err := fix.run(); err == nil {
		t.Fatal("repair passed with a failing generate")
	}
	if left > rebaseRepairGenerateLimit || left < rebaseRepairGenerateLimit-time.Minute {
		t.Fatalf("generate's deadline was %s away, want the %s limit", left, rebaseRepairGenerateLimit)
	}
}

func TestRebaseRepairGivesGenerateMainsVersionOfAGeneratedFile(t *testing.T) {
	fix := newRepairFixture(t, &fakeAgent{edit: edit("app.go", repairResolved)}, repairSetup{
		mixedGenerated: true, checks: repairGeneratedChecks(`["gen.txt"]`)})
	generates := 0
	fix.deps.Checks = repairGenerate(&generates, func(string) error { return nil })
	res, err := fix.run()
	if err != nil {
		t.Fatalf("repair = %v", err)
	}
	if got := fix.repairedBranch(t, res)("show", "repaired:gen.txt"); got != "main" {
		t.Fatalf("gen.txt = %q, want main's version under generate", got)
	}
}

// TestRebaseRepairRegeneratesOverLaterCommits replays a second commit after the
// one whose generated file conflicted. The generate command copies notes.txt
// into gen.txt's first line.
func TestRebaseRepairRegeneratesOverLaterCommits(t *testing.T) {
	const tail = "1\n2\n3\n4\n5\n"
	for name, tt := range map[string]struct {
		second, main map[string]string
		generates    int
		gen          string
		subjects     string
	}{
		"a commit that changes generate's input": {
			second:    map[string]string{"notes.txt": "later\n"},
			generates: 2, gen: "later\n" + tail, subjects: "the run's later work\nthe run's work"},
		"a commit that only edits the generated file": {
			second:    map[string]string{"gen.txt": "branch\n" + tail + "stale\n"},
			generates: 2, gen: "notes\n" + tail, subjects: "the run's later work\nthe run's work"},
		"a commit main already holds": {
			second:    map[string]string{"notes.txt": "later\n"},
			main:      map[string]string{"notes.txt": "later\n"},
			generates: 1, gen: "later\n" + tail, subjects: "the run's work"},
	} {
		t.Run(name, func(t *testing.T) {
			fix := newRepairFixture(t, &fakeAgent{edit: edit("app.go", repairResolved)}, repairSetup{
				mixedGenerated: true, genTail: tail, secondFiles: tt.second, mainFiles: tt.main,
				checks: repairGeneratedChecks(`["gen.txt"]`)})
			generates := 0
			fix.deps.Checks = repairGenerate(&generates, func(dir string) error {
				notes, err := os.ReadFile(filepath.Join(dir, "notes.txt"))
				if err != nil {
					return err
				}
				return os.WriteFile(filepath.Join(dir, "gen.txt"), append(notes, tail...), 0o600)
			})
			res, err := fix.run()
			if err != nil {
				t.Fatalf("repair = %v", err)
			}
			git := fix.repairedBranch(t, res)
			if got := git("show", "repaired:gen.txt"); got != strings.TrimSpace(tt.gen) {
				t.Errorf("gen.txt = %q, want %q", got, tt.gen)
			}
			if generates != tt.generates {
				t.Errorf("generate ran %d times, want %d", generates, tt.generates)
			}
			if got := git("log", "--format=%s", "origin/main..repaired"); got != tt.subjects {
				t.Errorf("commits = %q, want %q", got, tt.subjects)
			}
			if got := git("log", "-1", "--format=%an", "repaired"); got != "setup" {
				t.Errorf("author = %q, want the replayed commit's own", got)
			}
		})
	}
}

func TestRebaseRepairSaysWhenTheBranchChangesNothing(t *testing.T) {
	for name, setup := range map[string]repairSetup{
		"every commit dropped as empty": {},
		"the amended commit left empty": {
			secondFiles: map[string]string{"go.mod": repairGoMod + "// stale\n"}},
	} {
		t.Run(name, func(t *testing.T) {
			setup.checks = repairGeneratedChecks(`["app.go","go.mod"]`)
			fix := newRepairFixture(t, &fakeAgent{}, setup)
			generates := 0
			fix.deps.Checks = repairGenerate(&generates, func(dir string) error {
				return os.WriteFile(filepath.Join(dir, "go.mod"), []byte(repairGoMod), 0o600)
			})
			_, err := fix.run()
			var stop *StopError
			if !errors.As(err, &stop) || stop.Reason != StopRebaseConflict {
				t.Fatalf("err = %v, want the rebase-conflict stop", err)
			}
			if !strings.Contains(err.Error(), "the branch changes nothing once replayed onto the base") {
				t.Fatalf("err = %v, want it said that the branch changes nothing", err)
			}
		})
	}
}

// TestRebaseRepairGenerateContainerHoldsNoCredential runs the repair's generate
// through the checks container a build's gates use.
func TestRebaseRepairGenerateContainerHoldsNoCredential(t *testing.T) {
	const checks = `{"gates":[{"name":"go-test","argv":["go","test","./..."]}],"generate":{"argv":["bun","gen.ts"]},"generated":["app.go"]}`
	fix := newRepairFixture(t, &fakeAgent{}, repairSetup{checks: checks})
	logFile := fakeDocker(t)
	secrets := []string{"OPENCODE_API_KEY", "GEMINI_API_KEY", "GOOGLE_APPLICATION_CREDENTIALS"}
	for _, name := range secrets {
		t.Setenv(name, "s3cret-value")
	}
	c := testContainerChecks(t)
	c.ModCache, c.BunCache = filepath.Join(t.TempDir(), "mod"), filepath.Join(t.TempDir(), "bun")
	fix.deps.Checks = c.Run
	// The fake container writes nothing, so the repair itself ends with no change.
	_, _ = fix.run()

	calls := gateCalls(t, logFile)
	if len(calls) != 1 || !strings.HasSuffix(strings.Join(calls[0], " "), c.Image+" bun gen.ts") {
		t.Fatalf("gate containers = %v, want the one generate", calls)
	}
	mounts := slices.DeleteFunc(flagValues(calls[0], "--mount"), func(m string) bool {
		return strings.HasSuffix(m, ",dst="+containerCache) // the throwaway build cache
	})
	want := []string{
		bindMount(filepath.Join(fix.cfg.TempDir, "rebase-wt"), containerWorkDir, false),
		bindMount(c.ModCache, containerModCache, true),
		bindMount(c.GitCommonDir, c.GitCommonDir, true),
		bindMount(c.Linter, containerLinter, true),
		bindMount(c.Bun, containerBun, true),
		bindMount(c.BunCache, containerBunCache, false),
	}
	if !slices.Equal(mounts, want) {
		t.Errorf("mounts = %v, want only %v", mounts, want)
	}
	for file, what := range map[string]string{logFile: "a container's arguments", logFile + ".env": "the docker client's environment"} {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range append(secrets, "s3cret-value") {
			if strings.Contains(string(raw), name) {
				t.Errorf("%s hold %s", what, name)
			}
		}
	}
}

// TestResolveConflictsReportsATakeBaseVersionFailure keeps the base-side
// checkout's error from being swallowed.
func TestResolveConflictsReportsATakeBaseVersionFailure(t *testing.T) {
	fix := newRepairFixture(t, &fakeAgent{}, repairSetup{checks: repairGeneratedChecks(`["app.go"]`)})
	cfg, err := ParseChecksConfig([]byte(repairGeneratedChecks(`["app.go"]`)))
	if err != nil {
		t.Fatal(err)
	}
	fix.deps.ChecksConfig = cfg
	wt, base := fix.worktree(t)
	if _, err := wt.git(context.Background(), "-c", "core.editor=true", "rebase", base); err == nil {
		t.Fatal("the fixture's branch did not conflict")
	}
	wt.GitDir = filepath.Join(t.TempDir(), "not-a-git-dir")
	err = resolveConflicts(context.Background(), fix.deps, fix.cfg, wt,
		[]rebaseConflict{{Path: "app.go"}}, []string{"-c", "core.editor=true"}, fix.now)
	if err == nil || !strings.Contains(err.Error(), "listing the unmerged paths") {
		t.Fatalf("resolveConflicts = %v, want the base-side read's failure", err)
	}
}

// TestRebaseRepairReadsChecksFromTheBaseCommit keeps the generated list and
// generate argv aligned with the tree being rebased onto, not the checkout's
// older HEAD.
func TestRebaseRepairReadsChecksFromTheBaseCommit(t *testing.T) {
	agent := &fakeAgent{}
	fix := newRepairFixture(t, agent, repairSetup{
		checks:     `{"gates":[{"name":"go-test","argv":["go","test","./..."]}],"generated":["other"]}`,
		mainChecks: repairGeneratedChecks(`["app.go"]`),
	})
	generates := 0
	var gatesRan []string
	fix.deps.Checks = func(ctx context.Context, dir string, changed []string) (string, string, error) {
		if cfg := checksConfigFrom(ctx); cfg != nil && cfg.beforeGates != nil {
			if err := cfg.beforeGates(ctx); err != nil {
				return "", "", err
			}
		}
		if !repairIsGenerateCall(ctx) {
			for _, g := range checksConfigFrom(ctx).Gates {
				gatesRan = append(gatesRan, g.Name)
			}
			return "", "", nil
		}
		generates++
		if err := os.WriteFile(filepath.Join(dir, "app.go"), []byte(repairResolved), 0o600); err != nil {
			return "", "", err
		}
		return "", "", nil
	}

	if _, err := fix.run(); err != nil {
		t.Fatalf("repair = %v", err)
	}
	if agent.calls != 0 {
		t.Fatalf("agent calls = %d, want main's generated-only clash settled without the agent", agent.calls)
	}
	if generates != 1 {
		t.Fatalf("generate calls = %d, want one", generates)
	}
	if !slices.Equal(gatesRan, []string{"go-test"}) {
		t.Fatalf("repair gates = %v, want main's go-test gate", gatesRan)
	}
}

// TestResolveConflictsReportsFailuresContinuingTheRebase covers the guards
// reading the conflict list and the worktree status after a continue fails.
func TestResolveConflictsReportsFailuresContinuingTheRebase(t *testing.T) {
	for name, tt := range map[string]struct {
		script, want string
	}{
		"reading the conflicts": {
			"#!/bin/sh\ncase \"$*\" in *\"rebase --continue\"*|*\"ls-files\"*) exit 1;; esac\nexit 0\n",
			"reading the conflicted files",
		},
		"reading the worktree status": {
			"#!/bin/sh\ncase \"$*\" in *\" status \"*) exit 1;; esac\nexit 0\n",
			"reading the worktree's status",
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			bin := filepath.Join(dir, "git")
			if err := os.WriteFile(bin, []byte(tt.script), 0o700); err != nil {
				t.Fatal(err)
			}
			wt := Worktree{Dir: t.TempDir(), GitDir: t.TempDir(), gitBin: bin}
			err := resolveConflicts(context.Background(), BuildDeps{}, BuildConfig{}, wt, nil,
				[]string{"-c", "core.editor=true"}, time.Now())
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("resolveConflicts = %v, want %q", err, tt.want)
			}
		})
	}
}

// repairGeneratedChecks is a checks file whose generate command is gen-cmd and
// whose generated list is generated.
func repairGeneratedChecks(generated string) string {
	return `{"gates":[{"name":"go-test","argv":["go","test","./..."]}],"generate":{"argv":["gen-cmd"]},"generated":` + generated + `}`
}

// repairIsGenerateCall reports whether ctx carries the narrowed checks file a
// repair's generate command runs under, rather than the repository's gates.
func repairIsGenerateCall(ctx context.Context) bool {
	cfg := checksConfigFrom(ctx)
	return cfg != nil && len(cfg.Gates) == 1 && cfg.Gates[0].Name == gateGenerate
}

// TestRebaseRepairRefusesABundleWithAMalformedObject is the check on what the
// untrusted bundle brings: a tree naming a .git entry is refused as it is
// fetched, before any worktree holds it.
func TestRebaseRepairRefusesABundleWithAMalformedObject(t *testing.T) {
	for _, tc := range []struct {
		name, ref, want string
		in              func(*RebaseRepairInput, string)
	}{
		{"the run's", "refs/heads/" + repairBranch, "fetching the run's bundle", func(in *RebaseRepairInput, bundle string) { in.Bundle = bundle }},
		{"main's", "refs/remotes/origin/main", "refs/remotes/origin/main: ", func(in *RebaseRepairInput, bundle string) {
			in.Remote, in.Base = bundle, "refs/remotes/origin/main"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) { wantMalformedBundleRefused(t, tc.ref, tc.want, tc.in) })
	}
}

// wantMalformedBundleRefused runs a repair with a bundle whose ref holds a tree
// with a .git entry, placed in its input by set.
func wantMalformedBundleRefused(t *testing.T, ref, want string, set func(*RebaseRepairInput, string)) {
	t.Helper()
	fix := newRepairFixture(t, &fakeAgent{edit: edit("app.go", repairResolved)})
	git := repairGit(t)
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	git(dir, "clone", "-q", filepath.Join(filepath.Dir(fix.repo), "origin"), src)
	blob := git(src, "hash-object", "-w", "--stdin", "--path=x")
	mktree := exec.Command("git", "mktree")
	mktree.Dir = src
	mktree.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	mktree.Stdin = strings.NewReader("100644 blob " + blob + "\t.git\n")
	tree, err := mktree.Output()
	if err != nil {
		t.Fatalf("mktree: %v", err)
	}
	commit := git(src, "commit-tree", strings.TrimSpace(string(tree)), "-p", "HEAD", "-m", "a .git entry")
	git(src, "update-ref", ref, commit)
	bundle := filepath.Join(dir, "bad.bundle")
	git(src, "bundle", "create", bundle, ref)
	set(&fix.in, bundle)

	_, err = fix.run()
	var stop *StopError
	if !errors.As(err, &stop) || stop.Reason != StopRebaseConflict {
		t.Fatalf("err = %v, want the rebase-conflict stop", err)
	}
	if !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "fsck") {
		t.Fatalf("err = %v, want the bundle's fetch refused", err)
	}
	if _, err := os.Stat(fix.bundlePath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("bundle stat = %v, want no bundle written", err)
	}
}

// TestRebaseRepairRefusesAResolutionThatLeavesAConflictMarker keeps a marker out
// of the bundle even where no gate would compile the file.
func TestRebaseRepairRefusesAResolutionThatLeavesAConflictMarker(t *testing.T) {
	agent := &fakeAgent{edit: edit("app.go", "<<<<<<< HEAD\n"+repairResolved+"=======\n"+repairMainSource+">>>>>>> theirs\n")}
	fix := newRepairFixture(t, agent)
	gatesRan := false
	fix.deps.RepairGates = func(context.Context, string) (string, string, error) {
		gatesRan = true
		return "", "", nil
	}

	_, err := fix.run()
	var stop *StopError
	if !errors.As(err, &stop) || stop.Reason != StopRebaseConflict {
		t.Fatalf("err = %v, want the rebase-conflict stop", err)
	}
	if !strings.Contains(err.Error(), "conflict marker in app.go") {
		t.Fatalf("err = %v, want the marker's file named", err)
	}
	if gatesRan {
		t.Fatal("the gates ran on a resolution that still held a marker")
	}
	if _, err := os.Stat(fix.bundlePath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("bundle stat = %v, want no bundle written", err)
	}
	fix.wantNoWorktree(t)
}

func TestConflictMarkersLeftReadsOnlyWholeMarkerLines(t *testing.T) {
	dir := t.TempDir()
	for name, content := range map[string]string{
		"start.md":  "a\n<<<<<<< HEAD\nb\n",
		"end.md":    "a\r\n>>>>>>>\r\n",
		"inline.md": "a <<<<<<< b\n=======\n<<<<<<<<< not a marker\n",
	} {
		writeFile(t, filepath.Join(dir, name), content)
	}
	for _, tt := range []struct {
		path    string
		wantErr bool
	}{
		{"start.md", true},
		{"end.md", true},
		{"inline.md", false},
		{"deleted.md", false},
	} {
		err := conflictMarkersLeft(dir, []string{tt.path})
		if (err != nil) != tt.wantErr {
			t.Errorf("conflictMarkersLeft(%s) = %v, want error %t", tt.path, err, tt.wantErr)
		}
	}
	if err := conflictMarkersLeft(dir, []string{"start.md/x"}); err == nil {
		t.Error("a path that cannot be read was taken as holding no marker")
	}
}

// TestRebaseRepairRefusesAChangeTheRoundLeftUncommitted is the gates testing
// what is bundled: a file the round wrote outside the conflict never reaches the
// bundle, so the gates must not run with it.
func TestRebaseRepairRefusesAChangeTheRoundLeftUncommitted(t *testing.T) {
	agent := &fakeAgent{edit: func(dir string) error {
		if err := edit("app.go", repairResolved)(dir); err != nil {
			return err
		}
		return edit("helper.go", "package x\n")(dir)
	}}
	fix := newRepairFixture(t, agent)

	_, err := fix.run()
	var stop *StopError
	if !errors.As(err, &stop) || stop.Reason != StopRebaseConflict {
		t.Fatalf("err = %v, want the rebase-conflict stop", err)
	}
	if !strings.Contains(err.Error(), "outside the conflicted files") {
		t.Fatalf("err = %v, want the uncommitted change named", err)
	}
	if _, err := os.Stat(fix.bundlePath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("bundle stat = %v, want no bundle written", err)
	}
	fix.wantNoWorktree(t)
}

// TestRebaseRepairBoundsTheGatesByTheTotalLimitsLeft is the gates' deadline:
// what the repair's total limit has left after the round, not a fixed cap.
func TestRebaseRepairBoundsTheGatesByTheTotalLimitsLeft(t *testing.T) {
	agent := &fakeAgent{}
	fix := newRepairFixture(t, agent)
	now := fix.now
	fix.deps.Now = func() time.Time { return now }
	agent.edit = func(dir string) error {
		now = now.Add(10 * time.Minute)
		return edit("app.go", repairResolved)(dir)
	}
	var left time.Duration
	fix.deps.RepairGates = func(ctx context.Context, _ string) (string, string, error) {
		deadline, ok := ctx.Deadline()
		if !ok {
			t.Fatal("the gates ran with no deadline")
		}
		left = time.Until(deadline)
		return "", "", nil
	}
	if _, err := fix.run(); err != nil {
		t.Fatalf("repair = %v", err)
	}
	want := rebaseRepairTotalLimit - 10*time.Minute
	if left > want || left < want-time.Minute {
		t.Fatalf("the gates' deadline was %s away, want the %s the total limit left", left, want)
	}
}

// TestRebaseRepairFailsClosedWhenTheTotalLimitIsSpentBeforeGates covers a
// clash repair whose round used the whole total limit: the gates never run and
// the stop names the total limit.
func TestRebaseRepairFailsClosedWhenTheTotalLimitIsSpentBeforeGates(t *testing.T) {
	agent := &fakeAgent{}
	fix := newRepairFixture(t, agent)
	now := fix.now
	fix.deps.Now = func() time.Time { return now }
	agent.edit = func(dir string) error {
		now = now.Add(rebaseRepairTotalLimit)
		return edit("app.go", repairResolved)(dir)
	}
	gatesRan := false
	fix.deps.RepairGates = func(context.Context, string) (string, string, error) {
		gatesRan = true
		return "", "", nil
	}
	_, err := fix.run()
	var stop *StopError
	if !errors.As(err, &stop) || stop.Reason != StopRebaseConflict {
		t.Fatalf("err = %v, want the rebase-conflict stop", err)
	}
	if !strings.Contains(err.Error(), "the repair ran past its 22m0s limit") {
		t.Fatalf("err = %v, want the total limit named", err)
	}
	if gatesRan {
		t.Fatal("the gates ran after the total limit was spent")
	}
	if _, err := os.Stat(fix.bundlePath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("bundle stat = %v, want no bundle written", err)
	}
	fix.wantNoWorktree(t)
}

// TestRebaseRepairRunsTheChecksFilesGatesAndPostgres is AC1: a resolved rebase
// runs the checks file's configured gate in a container joined to the Postgres
// service it lists, not the fixed Go repair gates.
func TestRebaseRepairRunsTheChecksFilesGatesAndPostgres(t *testing.T) {
	logFile := fakePostgresDocker(t)
	agent := &fakeAgent{edit: edit("app.go", repairResolved)}
	const checks = `{"gates":[{"name":"custom","argv":["gate-cmd","x"]}],"services":["postgres"]}`
	fix := newRepairFixture(t, agent, repairSetup{checks: checks})
	c := testContainerChecks(t)
	c.GitCommonDir = filepath.Join(fix.repo, ".git")
	fix.deps.Checks = c.Run
	fix.deps.RepairGates = func(context.Context, string) (string, string, error) {
		t.Fatal("the fixed repair gates ran with a checks file")
		return "", "", nil
	}

	res, err := fix.run()
	if err != nil {
		t.Fatalf("repair = %v", err)
	}
	if _, err := os.Stat(res.Bundle); err != nil {
		t.Fatalf("bundle = %v, want it written", err)
	}
	calls := dockerCalls(t, logFile)
	servers := callsRunning(calls, "initdb")
	gates := callsRunning(calls, "gate-cmd")
	if len(servers) != 1 || len(gates) != 1 {
		t.Fatalf("docker ran %d Postgres servers and %d configured gates, want one of each", len(servers), len(gates))
	}
	server := flagValues(servers[0], "--name")[0]
	if got := flagValues(gates[0], "--network"); !slices.Equal(got, []string{"container:" + server}) {
		t.Fatalf("gate network = %v, want container:%s", got, server)
	}
	if got := flagValues(gates[0], "--env"); !slices.Contains(got, testDatabaseURL) {
		t.Fatalf("gate env = %v, want %s", got, testDatabaseURL)
	}
	if len(callsRunning(calls, "gofmt")) != 0 || len(callsRunning(calls, "go test")) != 0 {
		t.Fatalf("docker calls %v, want no fixed Go repair gates", calls)
	}
	fix.wantNoWorktree(t)
}

// TestRebaseRepairPullsPostgresBeforeAgentAndGates mirrors the build's pre-pull:
// a listed Postgres image is pulled outside the gates' limit before the agent
// runs, and a pull that cannot finish stops the repair without an agent.
func TestRebaseRepairPullsPostgresBeforeAgentAndGates(t *testing.T) {
	const listed = `{"gates":[{"name":"custom","argv":["true"]}],"services":["postgres"]}`
	const notListed = `{"gates":[{"name":"custom","argv":["true"]}]}`
	for _, tt := range []struct {
		name      string
		checks    string
		pull      string
		wantPulls int
		wantStop  bool
	}{
		{"listed", listed, "", 1, false},
		{"listed and unavailable", listed, "fail", 3, true},
		{"not listed", notListed, "fail", 0, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			logFile := fakePostgresDocker(t)
			t.Setenv("DOCKER_PG_ABSENT", "1")
			t.Setenv("DOCKER_PG_PULL", tt.pull)
			pullsAtAgent := -1
			agent := &fakeAgent{edit: func(dir string) error {
				pullsAtAgent = 0
				if _, err := os.Stat(logFile); err == nil {
					pullsAtAgent = dockerPulls(dockerCalls(t, logFile))
				}
				return edit("app.go", repairResolved)(dir)
			}}
			fix := newRepairFixture(t, agent, repairSetup{checks: tt.checks})
			fix.deps.postgres.pullPause = time.Millisecond
			fix.deps.Checks = func(ctx context.Context, _ string, _ []string) (string, string, error) {
				if repairIsGenerateCall(ctx) {
					return "", "", errors.New("generate ran with no generate command")
				}
				return "", "", nil
			}
			_, err := fix.run()
			if tt.wantStop {
				var stop *StopError
				if !errors.As(err, &stop) || stop.Reason != StopChecksRun || stop.Outcome != OutcomeInfraFailure {
					t.Fatalf("err = %v, want the checks-run infra-failure stop", err)
				}
				if !strings.Contains(err.Error(), "postgres image") || agent.calls != 0 {
					t.Fatalf("err = %v after %d agent calls, want the postgres image named before any agent", err, agent.calls)
				}
				if got := dockerPulls(dockerCalls(t, logFile)); got != tt.wantPulls {
					t.Fatalf("%d pulls, want %d", got, tt.wantPulls)
				}
				return
			}
			if err != nil {
				t.Fatalf("repair = %v", err)
			}
			if agent.calls != 1 || pullsAtAgent != tt.wantPulls {
				t.Fatalf("agent calls = %d with %d pulls before it, want one call after %d pulls", agent.calls, pullsAtAgent, tt.wantPulls)
			}
			got := 0
			if _, err := os.Stat(logFile); err == nil {
				got = dockerPulls(dockerCalls(t, logFile))
			}
			if got != tt.wantPulls {
				t.Fatalf("%d pulls, want %d", got, tt.wantPulls)
			}
		})
	}
}

// TestRebaseRepairUsesFixedGatesWithoutAChecksFile is AC2: a base commit with
// no checks file still runs today's fixed repair gates and no configured run.
func TestRebaseRepairUsesFixedGatesWithoutAChecksFile(t *testing.T) {
	agent := &fakeAgent{edit: edit("app.go", repairResolved)}
	fix := newRepairFixture(t, agent)
	fix.deps.Checks = func(context.Context, string, []string) (string, string, error) {
		t.Fatal("the checks runner ran with no checks file")
		return "", "", nil
	}
	ran := false
	fix.deps.RepairGates = func(ctx context.Context, dir string) (string, string, error) {
		ran = true
		return RunRepairGates(ctx, dir)
	}

	if _, err := fix.run(); err != nil {
		t.Fatalf("repair = %v", err)
	}
	if !ran {
		t.Fatal("the fixed repair gates did not run")
	}
}

// TestRebaseRepairNamesAFailingChecksFileGateAndWritesNoBundle is AC3: a gate
// the checks file names fails, the repair hands back no bundle and the error
// names that gate.
func TestRebaseRepairNamesAFailingChecksFileGateAndWritesNoBundle(t *testing.T) {
	agent := &fakeAgent{edit: edit("app.go", repairResolved)}
	const checks = `{"gates":[{"name":"custom","argv":["true"]}]}`
	fix := newRepairFixture(t, agent, repairSetup{checks: checks})
	fix.deps.Checks = func(ctx context.Context, _ string, _ []string) (string, string, error) {
		if repairIsGenerateCall(ctx) {
			return "", "", errors.New("generate ran without a generate command")
		}
		return "custom", "the custom gate broke", nil
	}

	_, err := fix.run()
	var stop *StopError
	if !errors.As(err, &stop) || stop.Reason != StopRebaseConflict {
		t.Fatalf("err = %v, want the rebase-conflict stop", err)
	}
	if !strings.Contains(err.Error(), "custom") || !strings.Contains(err.Error(), "the custom gate broke") {
		t.Fatalf("err = %v, want the failing gate and its output named", err)
	}
	if _, err := os.Stat(fix.bundlePath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("bundle stat = %v, want no bundle written", err)
	}
	fix.wantNoWorktree(t)
}

// TestRebaseRepairReadsChecksFromTheBaseNotTheBranch is AC4: a branch that
// replaces the checks file cannot change the gates its repair runs.
func TestRebaseRepairReadsChecksFromTheBaseNotTheBranch(t *testing.T) {
	agent := &fakeAgent{edit: edit("app.go", repairResolved)}
	fix := newRepairFixture(t, agent, repairSetup{
		checks:       `{"gates":[{"name":"base-gate","argv":["true"]}]}`,
		branchChecks: `{"gates":[{"name":"branch-gate","argv":["true"]}]}`,
	})
	var ran []string
	fix.deps.Checks = func(ctx context.Context, _ string, _ []string) (string, string, error) {
		if repairIsGenerateCall(ctx) {
			return "", "", errors.New("generate ran with no generate command")
		}
		for _, g := range checksConfigFrom(ctx).Gates {
			ran = append(ran, g.Name)
		}
		return "", "", nil
	}

	if _, err := fix.run(); err != nil {
		t.Fatalf("repair = %v", err)
	}
	if !slices.Equal(ran, []string{"base-gate"}) {
		t.Fatalf("repair gates = %v, want only the base's base-gate", ran)
	}
}

// TestRebaseRepairBoundsChecksFileGatesByTheTotalLimitsLeft is AC5:
// configured repair gates get what the repair's total limit has left.
func TestRebaseRepairBoundsChecksFileGatesByTheTotalLimitsLeft(t *testing.T) {
	const checks = `{"gates":[{"name":"custom","argv":["true"]}]}`
	fix := newRepairFixture(t, &fakeAgent{edit: edit("app.go", repairResolved)}, repairSetup{checks: checks})
	var left time.Duration
	fix.deps.Checks = func(ctx context.Context, _ string, _ []string) (string, string, error) {
		if repairIsGenerateCall(ctx) {
			return "", "", errors.New("generate ran with no generate command")
		}
		deadline, ok := ctx.Deadline()
		if !ok {
			t.Fatal("the configured gates ran with no deadline")
		}
		left = time.Until(deadline)
		return "", "", nil
	}
	if _, err := fix.run(); err != nil {
		t.Fatalf("repair = %v", err)
	}
	if left > rebaseRepairTotalLimit || left < rebaseRepairTotalLimit-time.Minute {
		t.Fatalf("the configured gates' deadline was %s away, want the %s limit", left, rebaseRepairTotalLimit)
	}
}

// TestRebaseRepairNamesItsLimitWhenChecksFileGatesOutlastIt is AC5: a repair
// whose configured gates run out of time names the repair's limit as the reason.
func TestRebaseRepairNamesItsLimitWhenChecksFileGatesOutlastIt(t *testing.T) {
	const checks = `{"gates":[{"name":"custom","argv":["true"]}]}`
	fix := newRepairFixture(t, &fakeAgent{edit: edit("app.go", repairResolved)}, repairSetup{checks: checks})
	fix.deps.Checks = func(ctx context.Context, _ string, _ []string) (string, string, error) {
		if repairIsGenerateCall(ctx) {
			return "", "", errors.New("generate ran with no generate command")
		}
		<-ctx.Done()
		return "", "", ctx.Err()
	}
	_, err := rebaseRepairWithin(context.Background(), fix.deps, fix.cfg, fix.in, 3*time.Second)
	var stop *StopError
	if !errors.As(err, &stop) || stop.Reason != StopRebaseConflict {
		t.Fatalf("err = %v, want the rebase-conflict stop", err)
	}
	if !strings.Contains(err.Error(), "the repair ran past its 3s limit") {
		t.Fatalf("err = %v, want the repair's limit named as the reason", err)
	}
	if _, err := os.Stat(fix.bundlePath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("bundle stat = %v, want no bundle written", err)
	}
	fix.wantNoWorktree(t)
}

// TestRepairGatesWithinNamesTheGatesLimitWhenItRunsOut covers AC5 for the
// gates' own limit: a gate returning an error, returning nothing, or failing
// after the limit all report the limit as the cause and gate failures keep it
// ahead of the gate's own output.
func TestRepairGatesWithinNamesTheGatesLimitWhenItRunsOut(t *testing.T) {
	const limit = 20 * time.Millisecond
	cause := "the repair gates ran past their 20ms limit"
	for _, tt := range []struct {
		name        string
		gate        string
		output      string
		err         bool
		wantOutcome string
	}{
		{"an error", "", "", true, "running the repair gates:"},
		{"no failure reported", "", "", false, "running the repair gates:"},
		{"a gate failing after the limit", "custom", "gate output", false, "the custom gate failed on the resolved branch:\n" + cause + "\ngate output"},
		{"a long output's end", "custom", strings.Repeat("ok\n", checkFeedbackLimit) + "the failure", false, "\nthe failure"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := BuildDeps{
				ChecksConfig: &ChecksConfig{Gates: []CheckGate{{Name: "custom", Argv: []string{"true"}}}},
				Checks: func(ctx context.Context, _ string, _ []string) (string, string, error) {
					<-ctx.Done()
					if tt.err {
						return tt.gate, tt.output, ctx.Err()
					}
					return tt.gate, tt.output, nil
				},
			}
			err := repairGatesWithin(context.Background(), d, t.TempDir(), limit)
			var stop *StopError
			if !errors.As(err, &stop) || stop.Reason != StopRebaseConflict {
				t.Fatalf("err = %v, want the rebase-conflict stop", err)
			}
			if !strings.Contains(err.Error(), tt.wantOutcome) || !strings.Contains(err.Error(), cause) {
				t.Fatalf("err = %v, want %q and %q", err, tt.wantOutcome, cause)
			}
		})
	}
}

// TestRebaseRepairRefusesAChecksFileWithoutAChecksRunner names the missing
// checks runner before any agent runs.
func TestRebaseRepairRefusesAChecksFileWithoutAChecksRunner(t *testing.T) {
	agent := &fakeAgent{edit: edit("app.go", repairResolved)}
	const checks = `{"gates":[{"name":"custom","argv":["true"]}]}`
	fix := newRepairFixture(t, agent, repairSetup{checks: checks})
	fix.deps.Checks = nil

	_, err := fix.run()
	var stop *StopError
	if !errors.As(err, &stop) || stop.Reason != StopRebaseConflict {
		t.Fatalf("err = %v, want the rebase-conflict stop", err)
	}
	if stop.Err == nil || stop.Err.Error() != "the checks file names gates, but no checks runner is configured" {
		t.Fatalf("err = %v, want the missing checks runner named", err)
	}
	if agent.calls != 0 {
		t.Fatalf("agent calls = %d, want none", agent.calls)
	}
	if _, err := os.Stat(fix.bundlePath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("bundle stat = %v, want no bundle written", err)
	}
	fix.wantNoWorktree(t)
}

// TestRebaseRepairRunsTheRepairGatesForAGatelessChecksFile: a base whose file
// names no gates repairs as one with no file, through the fixed repair gates and
// with no checks runner, and is refused without them.
func TestRebaseRepairRunsTheRepairGatesForAGatelessChecksFile(t *testing.T) {
	const checks = `{"protected":["infra"]}`
	fix := newRepairFixture(t, &fakeAgent{edit: edit("app.go", repairResolved)}, repairSetup{checks: checks})
	fix.deps.Checks = nil
	ran := false
	fix.deps.RepairGates = func(context.Context, string) (string, string, error) {
		ran = true
		return "", "", nil
	}
	if _, err := fix.run(); err != nil || !ran {
		t.Fatalf("repair = %v, repair gates ran = %v; want both", err, ran)
	}

	agent := &fakeAgent{}
	fix = newRepairFixture(t, agent, repairSetup{checks: checks})
	fix.deps.RepairGates = nil
	if _, err := fix.run(); err == nil || !strings.Contains(err.Error(), "no repair gates") || agent.calls != 0 {
		t.Fatalf("repair = %v after %d agent calls, want it refused before any", err, agent.calls)
	}
}

// TestRebaseRepairRunsChecksFileGatesWithoutRepairGates keeps a checks-file
// repair working when only the checks runner is wired.
func TestRebaseRepairRunsChecksFileGatesWithoutRepairGates(t *testing.T) {
	agent := &fakeAgent{edit: edit("app.go", repairResolved)}
	const checks = `{"gates":[{"name":"custom","argv":["true"]}]}`
	fix := newRepairFixture(t, agent, repairSetup{checks: checks})
	fix.deps.RepairGates = nil
	ran := false
	fix.deps.Checks = func(ctx context.Context, _ string, _ []string) (string, string, error) {
		if repairIsGenerateCall(ctx) {
			return "", "", errors.New("generate ran with no generate command")
		}
		ran = true
		return "", "", nil
	}

	res, err := fix.run()
	if err != nil {
		t.Fatalf("repair = %v", err)
	}
	if !ran {
		t.Fatal("the checks file's gates did not run")
	}
	if _, err := os.Stat(res.Bundle); err != nil {
		t.Fatalf("bundle = %v, want it written", err)
	}
}

// TestRebaseRepairReadsBaseChecksDespiteCallerConfig keeps AC4: a preset
// BuildDeps.ChecksConfig cannot bypass the base commit's checks file.
func TestRebaseRepairReadsBaseChecksDespiteCallerConfig(t *testing.T) {
	t.Run("an invalid base checks file still stops the repair", func(t *testing.T) {
		agent := &fakeAgent{edit: edit("app.go", repairResolved)}
		fix := newRepairFixture(t, agent, repairSetup{checks: "{not json"})
		cfg, err := ParseChecksConfig([]byte(`{"gates":[{"name":"supplied-gate","argv":["true"]}]}`))
		if err != nil {
			t.Fatal(err)
		}
		fix.deps.ChecksConfig = cfg
		_, err = fix.run()
		var stop *StopError
		if !errors.As(err, &stop) || stop.Reason != StopChecksConfigInvalid {
			t.Fatalf("err = %v, want the checks-config-invalid stop", err)
		}
		if agent.calls != 0 {
			t.Fatalf("agent calls = %d, want none", agent.calls)
		}
	})
	t.Run("the base checks file wins", func(t *testing.T) {
		agent := &fakeAgent{edit: edit("app.go", repairResolved)}
		fix := newRepairFixture(t, agent, repairSetup{
			checks: `{"gates":[{"name":"base-gate","argv":["true"]}]}`,
		})
		cfg, err := ParseChecksConfig([]byte(`{"gates":[{"name":"supplied-gate","argv":["true"]}]}`))
		if err != nil {
			t.Fatal(err)
		}
		fix.deps.ChecksConfig = cfg
		var ran []string
		fix.deps.Checks = func(ctx context.Context, _ string, _ []string) (string, string, error) {
			if repairIsGenerateCall(ctx) {
				return "", "", errors.New("generate ran with no generate command")
			}
			for _, g := range checksConfigFrom(ctx).Gates {
				ran = append(ran, g.Name)
			}
			return "", "", nil
		}
		if _, err := fix.run(); err != nil {
			t.Fatalf("repair = %v", err)
		}
		if !slices.Equal(ran, []string{"base-gate"}) {
			t.Fatalf("repair gates = %v, want the base's base-gate", ran)
		}
	})
}
