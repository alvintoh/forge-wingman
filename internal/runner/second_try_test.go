package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// buildTry is one call of a scripted build agent.
type buildTry struct {
	edit   func(dir string) error
	events string
	err    error
}

var stalledEvents = readsOnlyEvents(DEFAULT_NO_PROGRESS_STEPS)

// triesAgent runs tries in order and fails the test on a call past them.
func triesAgent(t *testing.T, tries ...buildTry) *fakeAgent {
	t.Helper()
	a := &fakeAgent{}
	try := func(call int) buildTry {
		if call > len(tries) {
			t.Errorf("the build agent ran %d times, want at most %d", call, len(tries))
			return buildTry{}
		}
		return tries[call-1]
	}
	a.edit = func(dir string) error {
		if f := try(a.calls).edit; f != nil {
			return f(dir)
		}
		return nil
	}
	a.eventsFn = func(call int) string { return try(call).events }
	a.errFn = func(call int) error { return try(call).err }
	return a
}

// edits runs each edit in turn.
func edits(fs ...func(dir string) error) func(dir string) error {
	return func(dir string) error {
		for _, f := range fs {
			if err := f(dir); err != nil {
				return err
			}
		}
		return nil
	}
}

// failsAtGateIn is a CheckRunner failing at the gate version.go's last line names,
// and passing when that is "package x".
func failsAtGateIn(_ context.Context, dir string, _ []string) (string, string, error) {
	b, err := os.ReadFile(filepath.Join(dir, "version.go"))
	if err != nil {
		return "", "", err
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if gate, ok := strings.CutPrefix(lines[len(lines)-1], "// fails "); ok {
		return gate, gate + " output", nil
	}
	return "", "", nil
}

func failing(gate string) func(dir string) error {
	return edit("version.go", "package x\n// fails "+gate+"\n")
}

// branchFile is file as the branch holds it.
func branchFile(t *testing.T, repo, branch, file string) string {
	t.Helper()
	return mustGit(t, repo, "show", branch+":"+file)
}

// assertFirstTryKept asserts the build kept its first stop as a draft that no
// path could mark ready, with a second try that ended as want.
func assertFirstTryKept(t *testing.T, c BuildConfig, res BuildResult, sum Summary, want SecondTryEnd) {
	t.Helper()
	if sum.StopReason != StopAgentNoProgress || sum.Outcome != OutcomeAgentFailed || sum.Phase != PhaseBuild {
		t.Fatalf("summary = %s/%s at %s, want the first try's stop", sum.Outcome, sum.StopReason, sum.Phase)
	}
	if sum.Ready || sum.FindingsOnly || sum.NeedsOwner || sum.ChecksFailed {
		t.Fatalf("ready %v, findings only %v, needs owner %v, checks failed %v, want a plain draft",
			sum.Ready, sum.FindingsOnly, sum.NeedsOwner, sum.ChecksFailed)
	}
	if !res.Changed || !strings.Contains(res.LoopDetail, string(StopAgentNoProgress)) {
		t.Fatalf("result = %+v, want the kept draft naming the stop", res)
	}
	if sum.SecondTry == nil || sum.SecondTry.Ended != want {
		t.Fatalf("second try = %+v, want %s", sum.SecondTry, want)
	}
	assertRecordable(t, c, sum)
}

func TestSecondTryFinishesAStalledBuildFromItsEdits(t *testing.T) {
	agent := triesAgent(t,
		buildTry{edit: failing(checkVet), events: `{"type":"session","sessionID":"first"}` + "\n" + stalledEvents},
		buildTry{edit: edits(edit("version.go", "package x\n"), edit("extra.go", "package x\n")),
			events: `{"type":"step_finish","part":{"tokens":{"input":40,"output":7},"cost":0.25}}` + "\n" +
				planEvent(commitBlock("feat(x): ABC-12 finish the file"))},
	)
	deps, _, reported := testDeps(validObjects(), agent)
	deps.Checks = failsAtGateIn
	review := &fakeAgent{events: reviewEvent("")}
	deps.ReviewAgent = review
	c := testConfig(t, initRepo(t))
	c.Ticket.Size = "M"
	c.Ticket.PlanFiles = []string{"version.go", "extra.go"}

	res, err := Build(context.Background(), deps, c)
	if err != nil {
		t.Fatal(err)
	}
	sum := reported.last(t)
	if sum.Outcome != OutcomeBuilt || sum.StopReason != "" || !sum.Ready || review.calls != 1 {
		t.Fatalf("summary = %s/%s, ready %v after %d reviews, want an ordinary reviewed build",
			sum.Outcome, sum.StopReason, sum.Ready, review.calls)
	}
	if !slices.Equal(agent.sessions, []string{"", ""}) {
		t.Fatalf("sessions = %q, want the second try in a fresh one", agent.sessions)
	}
	for _, want := range []string{c.Ticket.Text(), "no file change in", "- extra.go", "+// fails vet", "The vet check fails", "vet output"} {
		if !strings.Contains(agent.prompts[1], want) {
			t.Errorf("second try's prompt does not hold %q:\n%s", want, agent.prompts[1])
		}
	}
	if agent.rules[1] != agent.rules[0] {
		t.Errorf("rules = %q, want the first try's", agent.rules[1])
	}
	if !slices.Equal(sum.EditedFiles, []string{"extra.go", "version.go"}) || sum.CommitSubject != "feat(x): ABC-12 finish the file" {
		t.Errorf("edited %q as %q, want both tries' files under the second's message", sum.EditedFiles, sum.CommitSubject)
	}
	if got := branchFile(t, c.Repo, res.Branch, "version.go"); got != "package x\n" {
		t.Errorf("version.go = %q", got)
	}
	st := sum.SecondTry
	if st == nil || st.Ended != SecondTryFinished || st.Tokens.Input != 40 || st.Tokens.Output != 7 || st.Tokens.Cost != 0.25 {
		t.Fatalf("second try = %+v, want its own spend alone", st)
	}
	if len(sum.Steps) != 3 || sum.Steps[1].Round != 2 || sum.Steps[1].Phase != PhaseBuild {
		t.Fatalf("steps = %+v, want both tries' then the review's", sum.Steps)
	}
	assertRecordable(t, c, sum)
}

func TestSecondTryRunsAfterAStalledRebuildRound(t *testing.T) {
	agent := triesAgent(t,
		buildTry{edit: failing(checkTest)},
		buildTry{events: stalledEvents},
		buildTry{edit: edit("version.go", "package x\n")},
	)
	deps, completions, reported := testDeps(validObjects(), agent)
	deps.Checks = failsAtGateIn
	c := testConfig(t, initRepo(t))
	if _, err := Build(context.Background(), deps, c); err != nil {
		t.Fatal(err)
	}
	sum := reported.last(t)
	if !sum.Ready || sum.SecondTry == nil || sum.SecondTry.Ended != SecondTryFinished || agent.sessions[2] != "" {
		t.Fatalf("ready %v, second try %+v, sessions %q", sum.Ready, sum.SecondTry, agent.sessions)
	}
	if _, ok := completions[completionsObject(c.AttemptID, PhaseBuild, 3)]; !ok {
		t.Fatalf("completions = %v, want the second try's under its own round", len(completions))
	}
}

func TestSecondTryThatStopsKeepsTheFirstTrysEditsAsADraft(t *testing.T) {
	half := edits(edit("version.go", "package half\n"), edit("half.go", "package half\n"))
	for name, tt := range map[string]struct {
		second []buildTry
		detail string
	}{
		"no progress":              {[]buildTry{{edit: half, events: stalledEvents}}, "no file change in"},
		"no progress in a rebuild": {[]buildTry{{edit: edits(half, failing(checkTest))}, {events: stalledEvents}}, "no file change in"},
		"agent failure":            {[]buildTry{{edit: half, err: errors.New("exit status 1")}}, "exit status 1"},
	} {
		t.Run(name, func(t *testing.T) {
			first := buildTry{edit: edit("version.go", "package first\n"), events: stalledEvents}
			agent := triesAgent(t, append([]buildTry{first}, tt.second...)...)
			deps, _, reported := testDeps(validObjects(), agent)
			deps.Checks = failsAtGateIn
			review := &fakeAgent{events: reviewEvent("")}
			deps.ReviewAgent = review
			c := testConfig(t, initRepo(t))

			res, err := Build(context.Background(), deps, c)
			if err != nil {
				t.Fatal(err)
			}
			sum := reported.last(t)
			assertFirstTryKept(t, c, res, sum, SecondTryStopped)
			if agent.calls != 1+len(tt.second) || review.calls != 0 {
				t.Fatalf("%d build and %d review calls, want no third try and no review", agent.calls, review.calls)
			}
			if !strings.Contains(sum.SecondTry.Detail, tt.detail) {
				t.Errorf("second try's detail = %q, want %q", sum.SecondTry.Detail, tt.detail)
			}
			if got := strings.TrimSpace(mustGit(t, c.Repo, "log", "-1", "--format=%s", res.Branch)); got == "" || got != sum.CommitSubject {
				t.Errorf("the draft's commit is %q, want the summary's %q", got, sum.CommitSubject)
			}
			if got := branchFile(t, c.Repo, res.Branch, "version.go"); got != "package first\n" || !slices.Equal(sum.EditedFiles, []string{"version.go"}) {
				t.Errorf("draft holds %q with version.go %q, want the first try's", sum.EditedFiles, got)
			}
		})
	}
}

func TestSecondTryTimeoutKeepsTheFirstTrysEdits(t *testing.T) {
	deps, _, reported := testDeps(validObjects(), nil)
	agent := &stallThenBlockAgent{}
	deps.Agent = agent
	c := testConfig(t, initRepo(t))
	c.AgentTimeout = 500 * time.Millisecond

	res, err := Build(context.Background(), deps, c)
	if err != nil {
		t.Fatal(err)
	}
	sum := reported.last(t)
	assertFirstTryKept(t, c, res, sum, SecondTryStopped)
	if got := branchFile(t, c.Repo, res.Branch, "version.go"); got != "package first\n" || !strings.Contains(sum.SecondTry.Detail, "agent exceeded") {
		t.Fatalf("version.go = %q, second try = %+v", got, sum.SecondTry)
	}
}

// stallThenBlockAgent stalls on its first call and runs to its deadline on the next.
type stallThenBlockAgent struct{ calls int }

func (a *stallThenBlockAgent) Run(ctx context.Context, dir, _, _, _ string, stdout, _ io.Writer) error {
	a.calls++
	if a.calls == 1 {
		_, err := io.WriteString(stdout, stalledEvents)
		return errors.Join(err, edit("version.go", "package first\n")(dir))
	}
	if err := edit("version.go", "package second\n")(dir); err != nil {
		return err
	}
	<-ctx.Done()
	return ctx.Err()
}

func TestSecondTryRestoresTheFirstTrysEditsByteForByte(t *testing.T) {
	repo := initRepo(t)
	for name, content := range map[string]string{"gone.txt": "g\n", "kept.txt": "k\n", "run.sh": "#!/bin/sh\n", "dir/a.txt": "a\n"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(repo, name)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := edit(name, content)(repo); err != nil {
			t.Fatal(err)
		}
	}
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "files")

	const binary = "a\r\nb\x00\xff no newline"
	agent := triesAgent(t,
		buildTry{events: stalledEvents, edit: edits(
			func(dir string) error { return os.Remove(filepath.Join(dir, "gone.txt")) },
			edit("README.md", "first\n"), edit("new.bin", binary), edit(".gitignore", "*.log\n"),
			func(dir string) error {
				return errors.Join(os.Chmod(filepath.Join(dir, "run.sh"), 0o700), os.Symlink("README.md", filepath.Join(dir, "link")))
			})},
		buildTry{events: stalledEvents, edit: edits(
			edit("README.md", "second\n"), edit("gone.txt", "back\n"), edit("kept.txt", "changed\n"), edit("new.bin", "x"),
			edit("extra.go", "package x\n"), edit("hidden.tmp", "h\n"), edit(".gitignore", "*.tmp\n"),
			func(dir string) error {
				mustGit(t, dir, "add", "extra.go")
				mustGit(t, dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "second")
				return errors.Join(
					os.Chmod(filepath.Join(dir, "run.sh"), 0o600), os.Remove(filepath.Join(dir, "link")),
					os.RemoveAll(filepath.Join(dir, "dir")), edit("dir", "a file now\n")(dir),
					os.MkdirAll(filepath.Join(dir, "nested"), 0o700))
			},
			func(dir string) error {
				mustGit(t, filepath.Join(dir, "nested"), "init", "-q")
				return edit("nested/n.txt", "n\n")(dir)
			})},
	)
	deps, _, reported := testDeps(validObjects(), agent)
	c := testConfig(t, repo)
	res, err := Build(context.Background(), deps, c)
	if err != nil {
		t.Fatal(err)
	}
	assertFirstTryKept(t, c, res, reported.last(t), SecondTryStopped)

	tree := strings.Fields(mustGit(t, repo, "ls-tree", "-r", "--format=%(objectmode):%(path)", res.Branch))
	if want := []string{"100644:.gitignore", "100644:README.md", "100644:dir/a.txt", "100644:kept.txt", "120000:link",
		"100644:new.bin", "100755:run.sh"}; !slices.Equal(tree, want) {
		t.Fatalf("draft holds %q, want %q", tree, want)
	}
	for file, want := range map[string]string{"README.md": "first\n", "new.bin": binary, ".gitignore": "*.log\n", "kept.txt": "k\n", "dir/a.txt": "a\n"} {
		if got := branchFile(t, repo, res.Branch, file); got != want {
			t.Errorf("%s = %q, want %q", file, got, want)
		}
	}
	if log := mustGit(t, repo, "log", "--format=%s", "main.."+res.Branch); strings.Contains(log, "second") {
		t.Errorf("draft's commits = %q, want none of the second try's", log)
	}
}

func TestSecondTryKeepsItsEditsUnlessTheChecksGotWorse(t *testing.T) {
	web := checkWebLint
	for _, tt := range []struct {
		name, first, second string
		want                SecondTryEnd
	}{
		{"passes where the first failed", checkVet, "", SecondTryFinished},
		{"fails at the same gate", checkTest, checkTest, SecondTryFinished},
		{"fails at a later gate", checkVet, checkTest, SecondTryFinished},
		{"fails at a web gate past the Go ones", checkTest, web, SecondTryFinished},
		{"fails at an earlier gate", checkTest, checkVet, SecondTryWorse},
		{"fails where the first passed", "", checkTest, SecondTryWorse},
		{"runs out of time where the first failed", checkVet, checkRunTime, SecondTryWorse},
	} {
		t.Run(tt.name, func(t *testing.T) {
			state := func(gate string) func(string) error {
				if gate == "" {
					return edit("version.go", "package x\n")
				}
				return failing(gate)
			}
			tries := []buildTry{{edit: state(tt.first), events: stalledEvents},
				{edit: state(tt.second), events: planEvent(commitBlock("feat(x): ABC-12 second try"))}}
			if tt.second != "" {
				tries = append(tries, buildTry{}, buildTry{})
			}
			deps, _, reported := testDeps(validObjects(), triesAgent(t, tries...))
			deps.Checks = failsAtGateIn
			c := testConfig(t, initRepo(t))
			res, err := Build(context.Background(), deps, c)
			if err != nil {
				t.Fatal(err)
			}
			sum := reported.last(t)
			got := branchFile(t, c.Repo, res.Branch, "version.go")
			if tt.want == SecondTryWorse {
				assertFirstTryKept(t, c, res, sum, SecondTryWorse)
				if strings.Contains(got, "// fails "+tt.second) || !strings.Contains(sum.SecondTry.Detail, tt.second) {
					t.Fatalf("version.go = %q, second try = %+v, want the first try's edits", got, sum.SecondTry)
				}
				if strings.Contains(sum.CommitSubject, "second try") {
					t.Fatalf("subject = %q, want none of the dropped try's", sum.CommitSubject)
				}
				return
			}
			if sum.SecondTry == nil || sum.SecondTry.Ended != tt.want || sum.StopReason != "" {
				t.Fatalf("second try = %+v, stop %q", sum.SecondTry, sum.StopReason)
			}
			if sum.Ready != (tt.second == "") || sum.ChecksFailed != (tt.second != "") {
				t.Fatalf("ready %v, checks failed %v, want what the checks say", sum.Ready, sum.ChecksFailed)
			}
			assertRecordable(t, c, sum)
		})
	}
}

func TestSecondTryOrdersARepositorysOwnGates(t *testing.T) {
	cfg := &ChecksConfig{Gates: []CheckGate{{Name: "unit"}, {Name: "lint"}}}
	if !failsEarlier(cfg, "unit", "lint") || failsEarlier(cfg, "lint", "unit") {
		t.Error("the file's order does not decide which gate is earlier")
	}
	if !failsEarlier(cfg, gateGenerate, "unit") {
		t.Error("generate does not come before the gates")
	}
	if !failsEarlier(cfg, checkNestedRepository, gateGenerate) || failsEarlier(cfg, "unit", checkNestedRepository) {
		t.Error("a failure outside the gates' order is not the earliest")
	}
}

func TestSecondTryLeavingNothingToCheckKeepsTheFirstTrysEdits(t *testing.T) {
	for name, second := range map[string]func(dir string) error{
		"reverts every edit": func(dir string) error { return os.Remove(filepath.Join(dir, "version.go")) },
		"commits every edit": func(dir string) error {
			mustGit(t, dir, "add", "-A")
			mustGit(t, dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "second")
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			deps, _, reported := testDeps(validObjects(), triesAgent(t,
				buildTry{edit: edit("version.go", "package first\n"), events: stalledEvents}, buildTry{edit: second}))
			c := testConfig(t, initRepo(t))
			res, err := Build(context.Background(), deps, c)
			if err != nil {
				t.Fatal(err)
			}
			assertFirstTryKept(t, c, res, reported.last(t), SecondTryWorse)
			if got := branchFile(t, c.Repo, res.Branch, "version.go"); got != "package first\n" {
				t.Fatalf("version.go = %q", got)
			}
		})
	}
}

func TestSecondTryDropsWhatItsWorkflowEditsAddedToTheNote(t *testing.T) {
	deps, _, reported := testDeps(validObjects(), triesAgent(t,
		buildTry{edit: edit("version.go", "package first\n"), events: stalledEvents},
		buildTry{edit: func(dir string) error {
			return errors.Join(os.MkdirAll(filepath.Join(dir, ".github", "workflows"), 0o700),
				edit(".github/workflows/ci.yml", "on: push\n")(dir), failing(checkVet)(dir))
		}}, buildTry{}, buildTry{}))
	deps.Checks = failsAtGateIn
	c := testConfig(t, initRepo(t))
	res, err := Build(context.Background(), deps, c)
	if err != nil {
		t.Fatal(err)
	}
	sum := reported.last(t)
	assertFirstTryKept(t, c, res, sum, SecondTryWorse)
	if len(sum.WorkflowChanges) != 0 {
		t.Fatalf("workflow changes = %+v, want none of the dropped try's", sum.WorkflowChanges)
	}
}

func TestBuildGivesNoSecondTryForAnotherStop(t *testing.T) {
	for name, tt := range map[string]struct {
		try  buildTry
		want StopReason
	}{
		"agent exit":    {buildTry{edit: edit("version.go", "package x\n"), err: errors.New("exit status 1")}, StopAgentExit},
		"nothing saved": {buildTry{events: stalledEvents}, StopAgentNoProgress},
	} {
		t.Run(name, func(t *testing.T) {
			deps, _, reported := testDeps(validObjects(), triesAgent(t, tt.try))
			if _, err := Build(context.Background(), deps, testConfig(t, initRepo(t))); err == nil {
				t.Fatal("Build succeeded")
			}
			if sum := reported.last(t); sum.StopReason != tt.want || sum.SecondTry != nil {
				t.Fatalf("stop %q, second try %+v, want %q and none", sum.StopReason, sum.SecondTry, tt.want)
			}
		})
	}
	t.Run("agent timeout", func(t *testing.T) {
		deps, _, reported := testDeps(validObjects(), nil)
		deps.Agent = editingBlockingAgent{}
		c := testConfig(t, initRepo(t))
		c.AgentTimeout = 100 * time.Millisecond
		if _, err := Build(context.Background(), deps, c); err != nil {
			t.Fatal(err)
		}
		if sum := reported.last(t); sum.StopReason != StopAgentTimeout || sum.SecondTry != nil || len(sum.Steps) != 1 {
			t.Fatalf("stop %q, second try %+v, %d steps", sum.StopReason, sum.SecondTry, len(sum.Steps))
		}
	})
	t.Run("a stall in a review's fix round", func(t *testing.T) {
		deps, _, reported := testDeps(validObjects(), triesAgent(t,
			buildTry{edit: edit("version.go", "package x\n")}, buildTry{events: stalledEvents}))
		deps.ReviewAgent = &fakeAgent{events: reviewEvent("the ticket also asks for a second file")}
		if _, err := Build(context.Background(), deps, testConfig(t, initRepo(t))); err != nil {
			t.Fatal(err)
		}
		if sum := reported.last(t); sum.Ready || sum.SecondTry != nil {
			t.Fatalf("ready %v, second try %+v, want a draft and none", sum.Ready, sum.SecondTry)
		}
	})
}

func TestSecondTryIsBoundedByTheBuildBudget(t *testing.T) {
	const noRoom = "starts none at the room, and runs no checks"
	for _, tt := range []struct {
		name        string
		firstTook   time.Duration
		checksTook  time.Duration
		wantCalls   int
		wantAtMost  time.Duration
		wantEnd     SecondTryEnd
		wantDetails string
	}{
		{"gets what the first left", 60 * time.Minute, 0, 2, 30 * time.Minute, SecondTryFinished, ""},
		{"starts with exactly over the room", nfr1BuildBudget - secondTryRoom - time.Second, 0, 2, secondTryRoom + time.Second, SecondTryFinished, ""},
		{noRoom, nfr1BuildBudget - secondTryRoom, 0, 1, 0, SecondTryNotStarted, "under 15 minutes of the build stage's 90"},
		{"starts none once the checks took the room", 60 * time.Minute, 20 * time.Minute, 1, 0, SecondTryNotStarted, "under 15 minutes"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			started := time.Now()
			clock := started
			agent := triesAgent(t,
				buildTry{edit: func(dir string) error {
					clock = started.Add(tt.firstTook)
					return edit("version.go", "package first\n")(dir)
				}, events: stalledEvents},
				buildTry{edit: edit("version.go", "package second\n")})
			deps, _, reported := testDeps(validObjects(), agent)
			deps.Now = func() time.Time { return clock }
			checks := 0
			deps.Checks = func(context.Context, string, []string) (string, string, error) {
				checks++
				clock = clock.Add(tt.checksTook)
				return "", "", nil
			}
			c := testConfig(t, initRepo(t))
			res, err := Build(context.Background(), deps, c)
			if err != nil {
				t.Fatal(err)
			}
			sum := reported.last(t)
			if agent.calls != tt.wantCalls || sum.SecondTry == nil || sum.SecondTry.Ended != tt.wantEnd ||
				!strings.Contains(sum.SecondTry.Detail, tt.wantDetails) {
				t.Fatalf("%d calls, second try %+v", agent.calls, sum.SecondTry)
			}
			if tt.name == noRoom && checks != 0 {
				t.Fatalf("the checks ran %d times with no time for a try", checks)
			}
			if tt.wantEnd == SecondTryNotStarted {
				assertFirstTryKept(t, c, res, sum, SecondTryNotStarted)
				return
			}
			if left := time.Until(agent.deadlines[1]); left > tt.wantAtMost || left < tt.wantAtMost-time.Minute {
				t.Fatalf("second try had %s, want what the budget left, %s", left, tt.wantAtMost)
			}
		})
	}
}

func TestSecondTryWhoseChecksCannotRun(t *testing.T) {
	for _, tt := range []struct {
		name     string
		failOn   int
		err      error
		wantCall int
		wantEnd  SecondTryEnd
	}{
		{"before it", 1, errors.New("docker is down"), 1, SecondTryNotStarted},
		{"after it", 2, errors.New("docker is down"), 2, SecondTryStopped},
		{"before it, one still running", 1, errContainerNotKilled, 1, SecondTryNotStarted},
		{"after it, one still running", 2, errContainerNotKilled, 2, SecondTryStopped},
	} {
		t.Run(tt.name, func(t *testing.T) {
			agent := triesAgent(t, buildTry{edit: edit("version.go", "package first\n"), events: stalledEvents},
				buildTry{edit: edit("version.go", "package second\n")})
			deps, _, reported := testDeps(validObjects(), agent)
			checks := 0
			deps.Checks = func(context.Context, string, []string) (string, string, error) {
				if checks++; checks == tt.failOn {
					return "", "", tt.err
				}
				return "", "", nil
			}
			c := testConfig(t, initRepo(t))
			res, err := Build(context.Background(), deps, c)
			sum := reported.last(t)
			if agent.calls != tt.wantCall {
				t.Fatalf("%d calls, want %d", agent.calls, tt.wantCall)
			}
			if err != nil {
				t.Fatal(err)
			}
			assertFirstTryKept(t, c, res, sum, tt.wantEnd)
			if got := branchFile(t, c.Repo, res.Branch, "version.go"); got != "package first\n" {
				t.Fatalf("version.go = %q", got)
			}
		})
	}
}

func TestSecondTryThatTampersWithGitCommitsNothing(t *testing.T) {
	deps, _, reported := testDeps(validObjects(), triesAgent(t,
		buildTry{edit: edit("version.go", "package first\n"), events: stalledEvents},
		buildTry{edit: func(dir string) error {
			mustGit(t, dir, "config", "core.pager", "sh -c true")
			return nil
		}, events: stalledEvents}))
	res, err := Build(context.Background(), deps, testConfig(t, initRepo(t)))
	if sum := reported.last(t); err == nil || res.Changed || sum.StopReason != StopGitTampered {
		t.Fatalf("result %+v, %v, stop %q, want the tampering named and nothing committed", res, err, sum.StopReason)
	}
}

func TestSecondTryKeepsReportingProgress(t *testing.T) {
	creator := newRecordingCreator(nil)
	clock := newManualClock(time.Unix(1762400000, 0))
	r := testReporter(t, creator, io.Discard, clock)
	deps, _, _ := testDeps(validObjects(), triesAgent(t,
		buildTry{edit: edit("version.go", "package first\n"), events: stalledEvents},
		buildTry{edit: func(string) error {
			for len(creator.created) > 0 {
				<-creator.created
			}
			clock.set(clock.now().Add(progressInterval))
			clock.ticks <- clock.now()
			waitCreated(t, creator)
			return nil
		}}))
	deps.Progress = r
	if _, err := Build(context.Background(), deps, testConfig(t, initRepo(t))); err != nil {
		t.Fatal(err)
	}
}

func TestSecondTryPromptCutsALongDiff(t *testing.T) {
	p := secondTryPrompt("ticket", nil, strings.Repeat("+x\n", secondTryDiffLimit), "stalled", "", "")
	if len(p) > secondTryDiffLimit+2048 || !strings.Contains(p, "The diff is cut here") || !strings.Contains(p, "Every check passes") {
		t.Fatalf("prompt is %d bytes ending %q", len(p), p[len(p)-200:])
	}
}

func TestSecondTryNote(t *testing.T) {
	if got := (Summary{}).SecondTryNote(); got != nil {
		t.Fatalf("note = %q, want none", got)
	}
	spent := SecondTry{Tokens: Usage{Input: 1200, Output: 34, Cost: 0.419}, DurationMS: 95_000}
	const cost = "It cost $0.42, 1200 input and 34 output tokens over 1m35s"
	for ended, want := range map[SecondTryEnd][]string{
		SecondTryFinished:   {"continued from its edits and finished", cost},
		SecondTryStopped:    {"stopped too, so this holds the first try's edits: why \\@", cost},
		SecondTryWorse:      {"left them worse, so this holds the first try's edits: why \\@", cost},
		SecondTryNotStarted: {"no second try started, so this holds the first try's edits: why \\@"},
	} {
		s := spent
		s.Ended = ended
		if ended != SecondTryFinished {
			s.Detail = "why @x"
		}
		got := strings.Join(Summary{SecondTry: &s}.SecondTryNote(), "\n")
		for _, w := range want {
			if !strings.Contains(got, w) {
				t.Errorf("%s: note = %q, want %q", ended, got, w)
			}
		}
		if ended == SecondTryNotStarted && strings.Contains(got, "cost") {
			t.Errorf("note = %q, want no cost for a try that never started", got)
		}
	}
}

func TestParseSummaryHoldsASecondTryToHowItEnded(t *testing.T) {
	for _, tt := range []struct {
		name string
		edit func(*Summary)
		ok   bool
	}{
		{"finished and ready", func(s *Summary) { s.Ready, s.SecondTry.Ended = true, SecondTryFinished }, true},
		{"stopped on a stopped run", func(s *Summary) {
			s.Outcome, s.StopReason, s.Phase, s.SecondTry.Ended = OutcomeAgentFailed, StopAgentNoProgress, PhaseBuild, SecondTryStopped
		}, true},
		{"stopped on a built run", func(s *Summary) { s.SecondTry.Ended = SecondTryStopped }, false},
		{"worse on a built run", func(s *Summary) { s.SecondTry.Ended = SecondTryWorse }, false},
		{"not started on a built run", func(s *Summary) { s.SecondTry.Ended = SecondTryNotStarted }, false},
		{"stopped but ready", func(s *Summary) {
			s.Outcome, s.StopReason, s.Phase, s.SecondTry.Ended = OutcomeAgentFailed, StopAgentNoProgress, PhaseBuild, SecondTryStopped
			s.Ready = true
		}, false},
		{"unknown ending", func(s *Summary) { s.SecondTry.Ended = "green" }, false},
		{"negative duration", func(s *Summary) { s.SecondTry.Ended, s.SecondTry.DurationMS = SecondTryFinished, -1 }, false},
		{"negative tokens", func(s *Summary) { s.SecondTry.Ended, s.SecondTry.Tokens.Input = SecondTryFinished, -1 }, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := validSummary()
			s.SecondTry = &SecondTry{}
			tt.edit(&s)
			raw, err := s.Encode()
			if err != nil {
				t.Fatal(err)
			}
			got, err := ParseSummary(raw, "1-1", testTicket, finalizeNow)
			if (err == nil) != tt.ok {
				t.Fatalf("err = %v, want accepted %v", err, tt.ok)
			}
			if tt.ok {
				var rec Record
				rec.DurationsMS, rec.Cache = map[string]int64{}, map[string]PhaseCache{}
				got.apply(&rec)
				if fmt.Sprint(rec.SecondTry) != fmt.Sprint(s.SecondTry) {
					t.Fatalf("record's second try = %+v, want the summary's", rec.SecondTry)
				}
			}
		})
	}
}

func TestSecondTryLeavingAReadOnlyDirectoryKeepsTheFirstTrysEdits(t *testing.T) {
	agent := triesAgent(t, buildTry{edit: edit("version.go", "package first\n"), events: stalledEvents},
		buildTry{edit: func(dir string) error {
			cache := filepath.Join(dir, "modcache")
			t.Cleanup(func() { _ = os.Chmod(cache, 0o700) })
			return errors.Join(os.Mkdir(cache, 0o700), edit("modcache/m.go", "package m\n")(dir),
				edit("version.go", "package second\n")(dir), os.Chmod(cache, 0o500))
		}, events: stalledEvents})
	deps, _, reported := testDeps(validObjects(), agent)
	c := testConfig(t, initRepo(t))
	res, err := Build(context.Background(), deps, c)
	if err != nil {
		t.Fatal(err)
	}
	sum := reported.last(t)
	assertFirstTryKept(t, c, res, sum, SecondTryStopped)
	if got := branchFile(t, c.Repo, res.Branch, "version.go"); got != "package first\n" || !slices.Equal(sum.EditedFiles, []string{"version.go"}) {
		t.Fatalf("draft holds %q with version.go %q", sum.EditedFiles, got)
	}
}

func TestSecondTryWhoseFirstEditsCannotBeOpenedCommitsNothing(t *testing.T) {
	c := testConfig(t, initRepo(t))
	deps, _, reported := testDeps(validObjects(), triesAgent(t,
		buildTry{edit: edit("version.go", "package first\n"), events: stalledEvents},
		buildTry{edit: func(dir string) error {
			return errors.Join(edit("version.go", "package second\n")(dir), os.WriteFile(filepath.Join(c.TempDir, "wt-first"), nil, 0o600))
		}, events: stalledEvents}))
	res, err := Build(context.Background(), deps, c)
	sum := reported.last(t)
	if err == nil || res.Changed || sum.StopReason != StopWorktree || sum.Outcome != OutcomeInfraFailure || sum.Ready {
		t.Fatalf("result %+v, %v, stop %q, want nothing committed", res, err, sum.StopReason)
	}
	assertRecordable(t, c, sum)
}

// A file changed in the opened worktree, by a filter or a process still running,
// is not part of what was saved.
func TestSavedEditsAreTheWholeChange(t *testing.T) {
	ctx := context.Background()
	repo, temp := initRepo(t), t.TempDir()
	w, err := AddWorktree(ctx, repo, filepath.Join(temp, "wt"), localBranch)
	if err != nil {
		t.Fatal(err)
	}
	if err := edit("a.txt", "saved\n")(w.Dir); err != nil {
		t.Fatal(err)
	}
	commit, err := w.saveEdits(ctx, "feat: saved")
	if err != nil {
		t.Fatal(err)
	}
	if head, err := w.HeadCommit(ctx); err != nil || head != w.Base {
		t.Fatalf("HEAD = %s, %v, want saving to leave the branch at its base", head, err)
	}
	saved, err := w.openSaved(ctx, repo, filepath.Join(temp, "wt-first"), commit)
	if err != nil {
		t.Fatal(err)
	}
	if err := edits(edit("a.txt", "later\n"), edit("b.txt", "later\n"))(saved.Dir); err != nil {
		t.Fatal(err)
	}
	files, err := saved.Commit(ctx, "feat: later")
	if err != nil || !slices.Equal(files, []string{"a.txt"}) {
		t.Fatalf("change = %q, %v, want the saved file alone", files, err)
	}
	if got := branchFile(t, repo, firstTryBranch, "a.txt"); got != "saved\n" {
		t.Fatalf("a.txt = %q, want what was saved", got)
	}
}

func TestSecondTryDraftIsCheckedForSecrets(t *testing.T) {
	c := testConfig(t, initRepo(t))
	c.Secrets = []string{"s3cret-value"}
	deps, _, reported := testDeps(validObjects(), triesAgent(t,
		buildTry{edit: edit("version.go", "package x // s3cret-value\n"), events: stalledEvents},
		buildTry{edit: edit("version.go", "package x\n"), events: stalledEvents}))
	res, err := Build(context.Background(), deps, c)
	if sum := reported.last(t); err == nil || res.Changed || sum.StopReason != StopSecretInBranch {
		t.Fatalf("result %+v, %v, stop %q, want the secret refused", res, err, sum.StopReason)
	}
}

// nestIn leaves a git repository in the worktree, as a test may.
func nestIn(t *testing.T, dir string) {
	t.Helper()
	mustGit(t, dir, "init", "-q", "nested")
}

func unnest(dir string) error { return os.RemoveAll(filepath.Join(dir, "nested")) }

func TestSecondTryStartsWithARepositoryTheTestsLeft(t *testing.T) {
	deps, _, reported := testDeps(validObjects(), triesAgent(t,
		buildTry{edit: edit("version.go", "package x\n")},
		buildTry{events: stalledEvents},
		buildTry{edit: unnest}))
	checks := 0
	deps.Checks = func(_ context.Context, dir string, _ []string) (string, string, error) {
		if checks++; checks == 1 {
			nestIn(t, dir)
		}
		return "", "", nil
	}
	c := testConfig(t, initRepo(t))
	if _, err := Build(context.Background(), deps, c); err != nil {
		t.Fatal(err)
	}
	if sum := reported.last(t); !sum.Ready || sum.SecondTry == nil || sum.SecondTry.Ended != SecondTryFinished {
		t.Fatalf("ready %v, stop %q, second try %+v", sum.Ready, sum.StopReason, sum.SecondTry)
	}
}

func TestSecondTryIsToldOfARepositoryItsTestsLeave(t *testing.T) {
	agent := triesAgent(t,
		buildTry{edit: edit("version.go", "package x\n"), events: stalledEvents},
		buildTry{edit: edits(unnest, edit("extra.go", "package x\n"))},
		buildTry{edit: unnest})
	deps, _, reported := testDeps(validObjects(), agent)
	checks := 0
	deps.Checks = func(_ context.Context, dir string, _ []string) (string, string, error) {
		if checks++; checks <= 2 {
			nestIn(t, dir)
		}
		return "", "", nil
	}
	c := testConfig(t, initRepo(t))
	if _, err := Build(context.Background(), deps, c); err != nil {
		t.Fatal(err)
	}
	sum := reported.last(t)
	if agent.calls != 3 || !strings.Contains(agent.prompts[2], checkNestedRepository) {
		t.Fatalf("%d calls, want a rebuild round naming the repository", agent.calls)
	}
	if !sum.Ready || sum.SecondTry == nil || sum.SecondTry.Ended != SecondTryFinished {
		t.Fatalf("ready %v, stop %q, second try %+v", sum.Ready, sum.StopReason, sum.SecondTry)
	}
}

func TestSecondTryThatCannotReadTheFirstTrysEditsSaysSo(t *testing.T) {
	deps, _, reported := testDeps(validObjects(), triesAgent(t,
		buildTry{edit: edits(edit("version.go", "package x\n"), func(dir string) error { nestIn(t, dir); return nil }), events: stalledEvents}))
	if _, err := Build(context.Background(), deps, testConfig(t, initRepo(t))); err == nil {
		t.Fatal("Build committed a nested repository")
	}
	if sum := reported.last(t); sum.SecondTry == nil || sum.SecondTry.Ended != SecondTryNotStarted || !strings.Contains(sum.SecondTry.Detail, "nested") {
		t.Fatalf("second try = %+v, want why none started", sum.SecondTry)
	}
}

func TestSavedEditsAreNotOpenedUnderAChangedConfiguration(t *testing.T) {
	ctx := context.Background()
	repo, temp := initRepo(t), t.TempDir()
	w, err := AddWorktree(ctx, repo, filepath.Join(temp, "wt"), localBranch)
	if err != nil {
		t.Fatal(err)
	}
	if err := edits(edit("a.txt", "saved\n"), edit(".gitattributes", "*.txt filter=x\n"))(w.Dir); err != nil {
		t.Fatal(err)
	}
	commit, err := w.saveEdits(ctx, "feat: saved")
	if err != nil {
		t.Fatal(err)
	}
	ran := filepath.Join(temp, "ran")
	mustGit(t, repo, "config", "filter.x.smudge", "touch "+ran+"; cat")
	if _, err := w.openSaved(ctx, repo, filepath.Join(temp, "wt-first"), commit); !errors.Is(err, ErrGitTampered) {
		t.Fatalf("err = %v, want the changed configuration refused", err)
	}
	if _, err := os.Stat(ran); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the filter's marker: %v, want its command never run", err)
	}
}

func TestSecondTryFinishesAfterTheFirstDeletedAFile(t *testing.T) {
	deps, _, reported := testDeps(validObjects(), triesAgent(t,
		buildTry{edit: edits(func(dir string) error { return os.Remove(filepath.Join(dir, "README.md")) }, edit("version.go", "package x\n")), events: stalledEvents},
		buildTry{edit: edit("extra.go", "package x\n")}))
	if _, err := Build(context.Background(), deps, testConfig(t, initRepo(t))); err != nil {
		t.Fatal(err)
	}
	if sum := reported.last(t); !sum.Ready || !slices.Equal(sum.EditedFiles, []string{"README.md", "extra.go", "version.go"}) {
		t.Fatalf("ready %v, stop %q, edited %q, want both tries' changes", sum.Ready, sum.StopReason, sum.EditedFiles)
	}
}
