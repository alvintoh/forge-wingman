package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// fixJob is one fix-round job's setup: a repository holding the pull request's
// branch at its head, the deps and config to run in, and the input to run with.
type fixJob struct {
	repo  string
	head  string
	agent *fakeAgent
	deps  BuildDeps
	cfg   BuildConfig
	in    FixRoundInput
	now   time.Time
}

func newFixJob(t *testing.T, agent *fakeAgent) fixJob {
	t.Helper()
	repo := initRepo(t)
	mustGit(t, repo, "branch", fixBranch)
	head := strings.TrimSpace(mustGit(t, repo, "rev-parse", "HEAD"))
	deps, _, _ := testDeps(validObjects(), agent)
	now := time.Date(2026, 11, 14, 10, 0, 0, 0, time.UTC)
	deps.Now = func() time.Time { return now }
	return fixJob{repo: repo, head: head, agent: agent, deps: deps, cfg: testConfig(t, repo), now: now,
		in: FixRoundInput{Branch: fixBranch, Head: head, Findings: findingRetry + "\n" + findingTimeout, OutDir: t.TempDir()}}
}

func (j fixJob) run() (FixRoundResult, error) {
	return FixRoundJob(context.Background(), j.deps, j.cfg, j.in)
}

// artifactFiles is the names of the files the job wrote to its directory.
func artifactFiles(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func readFixState(t *testing.T, dir string) FixRoundsState {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, FixStateName))
	if err != nil {
		t.Fatal(err)
	}
	s, err := ParseFixRoundsState(string(raw))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestFixRoundJobRefusesAGitHubTokenBeforeAnyWork(t *testing.T) {
	for _, name := range []string{"GH_TOKEN", "GITHUB_TOKEN"} {
		t.Run(name, func(t *testing.T) {
			j := newFixJob(t, fixAgent())
			j.cfg.Identity = IdentityFromEnv(func(k string) string {
				return map[string]string{"WINGMAN_ACCOUNT": "octo", "GITHUB_REPOSITORY_OWNER": "octo", name: "ghs_x"}[k]
			})
			_, err := j.run()
			var stop *StopError
			if !errors.As(err, &stop) || stop.Reason != StopIdentityMismatch || !errors.Is(err, ErrIdentityMismatch) {
				t.Fatalf("err = %v, want the identity-mismatch stop", err)
			}
			if j.agent.calls != 0 {
				t.Fatalf("%d agent calls, want none", j.agent.calls)
			}
			if files := artifactFiles(t, j.in.OutDir); len(files) != 0 {
				t.Fatalf("wrote %v, want no artifact", files)
			}
			if out, _ := os.ReadDir(j.cfg.TempDir); len(out) != 0 {
				t.Fatalf("cut a worktree before the refusal: %v", out)
			}
		})
	}
}

func TestFixRoundJobBundlesTheRoundsOneCommitOnTheHead(t *testing.T) {
	j := newFixJob(t, fixAgent())
	res, err := j.run()
	if err != nil || res.Commit == "" {
		t.Fatalf("res = %+v, err = %v, want a commit", res, err)
	}
	bundle := filepath.Join(j.in.OutDir, FixBundleName)
	heads := strings.Fields(mustGit(t, j.repo, "bundle", "list-heads", bundle))
	if len(heads) != 2 || heads[0] != res.Commit || heads[1] != "refs/heads/"+fixBranch {
		t.Fatalf("bundle heads = %v, want the commit on %s alone", heads, fixBranch)
	}
	mustGit(t, j.repo, "fetch", "-q", bundle, "refs/heads/"+fixBranch+":refs/heads/check")
	if got := strings.TrimSpace(mustGit(t, j.repo, "rev-list", "--count", j.head+"..check")); got != "1" {
		t.Fatalf("bundle holds %s commits on the head, want 1", got)
	}
	if got := strings.Join(artifactFiles(t, j.in.OutDir), ","); got != "fix-state.json,fix.bundle" {
		t.Fatalf("artifact files = %s", got)
	}
}

func TestFixRoundJobSeedsTheStateOnTheFirstRound(t *testing.T) {
	j := newFixJob(t, fixAgent())
	res, err := j.run()
	if err != nil {
		t.Fatal(err)
	}
	got := readFixState(t, j.in.OutDir)
	if got.Round != 1 || res.Round != 1 || got.Calls != 1 || got.Session != "ses_1" || !got.StartedAt.Equal(j.now) {
		t.Fatalf("state = %+v, want round 1, 1 call, session ses_1 and a start at now", got)
	}
	if want := []string{findingRetry, findingTimeout}; !slices.Equal(got.Open, want) {
		t.Fatalf("open = %v, want %v", got.Open, want)
	}
	if len(got.Rounds) != 1 || got.Rounds[0].Commit != res.Commit || got.Rounds[0].Reviewed {
		t.Fatalf("rounds = %+v, want this round's own unreviewed record", got.Rounds)
	}
}

func TestFixRoundJobKeepsTheStartAFreshLoopStateCarries(t *testing.T) {
	j := newFixJob(t, fixAgent())
	started := j.now.Add(-45 * time.Minute)
	state := NewFixRoundsState(0, 0, started, "", nil, nil)
	j.in.State = &state
	if _, err := j.run(); err != nil {
		t.Fatal(err)
	}
	if got := readFixState(t, j.in.OutDir); !got.StartedAt.Equal(started) {
		t.Fatalf("started_at = %s, want the start the fresh loop was seeded with, %s",
			got.StartedAt.Format(time.RFC3339), started.Format(time.RFC3339))
	}
}

func TestFixRoundJobRefusesAStateStartedAheadOfItsClock(t *testing.T) {
	j := newFixJob(t, fixAgent())
	state := NewFixRoundsState(0, 0, j.now.Add(time.Hour), "", nil, nil)
	j.in.State = &state
	_, err := j.run()
	var stop *StopError
	if !errors.Is(err, errFixRoundStart) || errors.As(err, &stop) {
		t.Fatalf("err = %v, want an error rather than a stop that leaves the PR to the owner", err)
	}
	if j.agent.calls != 0 {
		t.Fatalf("%d agent calls, want none", j.agent.calls)
	}
	if files := artifactFiles(t, j.in.OutDir); len(files) != 0 {
		t.Fatalf("wrote %v, want no artifact", files)
	}
}

func TestFixRoundJobAcceptsAStateStartInsideTheClockSkew(t *testing.T) {
	j := newFixJob(t, fixAgent())
	state := NewFixRoundsState(0, 0, j.now.Add(FixRoundsClockSkew), "", nil, nil)
	j.in.State = &state
	if _, err := j.run(); err != nil || j.agent.calls != 1 {
		t.Fatalf("err = %v after %d agent calls, want the round to run", err, j.agent.calls)
	}
}

func TestFixRoundJobContinuesFromTheStateAgainstItsOwnStart(t *testing.T) {
	j := newFixJob(t, fixAgent())
	started := j.now.Add(-20 * time.Minute)
	declined := []DeclinedFinding{{Finding: findingSwallow, Reason: "intended"}}
	prev := NewFixRoundsState(1, 1, started, "ses_0", []string{findingRetry, findingTimeout}, declined).
		WithRound(ReviewFixRound{Step: Step{Phase: PhaseFix, Round: 1}, Findings: []string{findingRetry, findingTimeout}, Commit: "c1"})
	j.in.State = &prev
	j.in.Findings = findingTimeout + "\n" + findingLogLine + "\n" + findingSwallow

	res, err := j.run()
	if err != nil || res.Round != 2 {
		t.Fatalf("res = %+v, err = %v, want round 2", res, err)
	}
	if j.agent.sessions[0] != "ses_0" {
		t.Fatalf("agent resumed %q, want the state's session", j.agent.sessions[0])
	}
	if strings.Contains(j.agent.prompt, findingSwallow) || !strings.Contains(j.agent.prompt, findingLogLine) {
		t.Fatalf("prompt = %q, want the declined finding left out and the new one given", j.agent.prompt)
	}
	got := readFixState(t, j.in.OutDir)
	if !got.StartedAt.Equal(started) || got.Round != 2 || got.Calls != 2 {
		t.Fatalf("state = %+v, want round 2, 2 calls and the first round's start", got)
	}
	if want := []string{findingTimeout, findingLogLine}; !slices.Equal(got.Open, want) {
		t.Fatalf("open = %v, want the findings the round was given %v", got.Open, want)
	}
	if len(got.Declined) != 1 || got.Declined[0] != declined[0] {
		t.Fatalf("declined = %+v, want the earlier decline kept", got.Declined)
	}
	if len(got.Rounds) != 2 || !got.Rounds[0].Reviewed || got.Rounds[0].Resolved != 1 || got.Rounds[0].New != 1 {
		t.Fatalf("rounds = %+v, want the first round filled from the review (1 resolved, 1 new)", got.Rounds)
	}
}

func TestFixRoundJobBudgetPairAroundTheStartRoom(t *testing.T) {
	tests := []struct {
		name  string
		left  time.Duration
		calls int
		stop  FixStop
	}{
		{"2m59s left does not start", 2*time.Minute + 59*time.Second, 0, FixStopBudget},
		{"3m01s left starts", 3*time.Minute + time.Second, 1, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			j := newFixJob(t, fixAgent())
			state := NewFixRoundsState(1, 1, j.now.Add(tt.left-fixRoundsBudget), "ses_0", []string{findingRetry}, nil)
			j.in.State = &state
			res, err := j.run()
			if err != nil || res.Stop != tt.stop || j.agent.calls != tt.calls {
				t.Fatalf("res = %+v, err = %v, %d agent calls, want stop %q and %d calls", res, err, j.agent.calls, tt.stop, tt.calls)
			}
			if tt.calls == 0 {
				if res.Round != 1 || len(artifactFiles(t, j.in.OutDir)) != 0 {
					t.Fatalf("round %d with files %v, want the state's round and no artifact", res.Round, artifactFiles(t, j.in.OutDir))
				}
			}
		})
	}
}

func TestFixRoundJobEndsTheLoopAtTheCap(t *testing.T) {
	j := newFixJob(t, fixAgent())
	state := NewFixRoundsState(DefaultReviewFixRounds, DefaultReviewFixRounds, j.now, "ses_0", []string{findingRetry}, nil)
	j.in.State = &state
	res, err := j.run()
	if err != nil || res.Stop != FixStopCap || res.Round != DefaultReviewFixRounds || j.agent.calls != 0 {
		t.Fatalf("res = %+v, err = %v, %d agent calls, want the cap reached with no round run", res, err, j.agent.calls)
	}
}

func TestFixRoundJobReportsAnEmptyCommitForARoundThatChangesNoFile(t *testing.T) {
	j := newFixJob(t, &fakeAgent{events: fixEvents("")})
	res, err := j.run()
	if err != nil || res.Commit != "" || res.Stop != FixStopNoChange || res.Round != 1 {
		t.Fatalf("res = %+v, err = %v, want no commit, the no-change stop and round 1", res, err)
	}
	if got := strings.Join(artifactFiles(t, j.in.OutDir), ","); got != "fix-state.json" {
		t.Fatalf("artifact files = %s, want the state alone", got)
	}
	if got := readFixState(t, j.in.OutDir); got.Round != 1 || len(got.Rounds) != 1 || got.Rounds[0].Commit != "" {
		t.Fatalf("state = %+v, want round 1 with an empty-commit record", got)
	}
}

func TestFixRoundJobStopsWhenTheBranchIsNotAtTheHead(t *testing.T) {
	j := newFixJob(t, fixAgent())
	j.in.Head = strings.Repeat("a", 40)
	j.deps.Setup = func(context.Context, string, SetupCommand) (func() error, error) {
		t.Error("setup ran for a branch that moved")
		return nil, errors.New("setup ran")
	}
	commitChecksFile(t, j.repo, `{"setup":{"argv":["setup-cmd"]},"gates":[{"name":"a","argv":["true"]}]}`)
	res, err := j.run()
	if err != nil || res.Stop != FixStopHeadMoved || res.Commit != "" || res.Detail == "" || j.agent.calls != 0 {
		t.Fatalf("res = %+v, err = %v with %d agent calls, want the head-moved stop and no agent run", res, err, j.agent.calls)
	}
	if files := artifactFiles(t, j.in.OutDir); len(files) != 0 {
		t.Fatalf("wrote %v, want no artifact", files)
	}
}

// gatedAgent is the build agent with a model gate that answers err.
type gatedAgent struct {
	*fakeAgent
	err error
}

func (g gatedAgent) Gate(string) error { return g.err }

func TestFixRoundJobStopsBeforeAnyWorkOnABadTicketModelOrGate(t *testing.T) {
	tests := []struct {
		name   string
		edit   func(*fixJob)
		reason StopReason
	}{
		{"an invalid ticket", func(j *fixJob) { j.cfg.Ticket = Ticket{} }, StopTicketMissing},
		{"a model that is not provider/model", func(j *fixJob) { j.cfg.Model = "model" }, StopModelInvalid},
		{"a harness with no key", func(j *fixJob) {
			j.deps.Agent = gatedAgent{j.agent, &harnessNotReadyError{Err: errors.New("no key")}}
		}, StopCredentialAbsent},
		{"a model no harness serves", func(j *fixJob) { j.deps.Agent = gatedAgent{j.agent, errors.New("no harness")} }, StopModelInvalid},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			j := newFixJob(t, fixAgent())
			tt.edit(&j)
			_, err := j.run()
			var stop *StopError
			if !errors.As(err, &stop) || stop.Reason != tt.reason || j.agent.calls != 0 {
				t.Fatalf("err = %v with %d agent calls, want the %s stop and no agent run", err, j.agent.calls, tt.reason)
			}
		})
	}
}

func TestFixRoundJobRunsTheAgentProbeOverTheWorktreeAndStopsOnItsFailure(t *testing.T) {
	j := newFixJob(t, fixAgent())
	var probed []string
	j.deps.AgentProbe = func(_ context.Context, dir string) error {
		probed = append(probed, dir)
		return nil
	}
	if _, err := j.run(); err != nil {
		t.Fatal(err)
	}
	if len(probed) != 1 || probed[0] != filepath.Join(j.cfg.TempDir, "wt") {
		t.Fatalf("probed %v, want the round's worktree once", probed)
	}

	j = newFixJob(t, fixAgent())
	j.deps.AgentProbe = func(context.Context, string) error { return errors.New("container did not start") }
	_, err := j.run()
	var stop *StopError
	if !errors.As(err, &stop) || stop.Reason != StopAgentContainer || j.agent.calls != 0 {
		t.Fatalf("err = %v with %d agent calls, want the agent-container stop and no agent run", err, j.agent.calls)
	}
}

func TestFixRoundJobNeedsAnOutDirBeforeAnyWork(t *testing.T) {
	j := newFixJob(t, fixAgent())
	j.in.OutDir = ""
	if _, err := j.run(); err == nil || !strings.Contains(err.Error(), "directory") || j.agent.calls != 0 {
		t.Fatalf("err = %v with %d agent calls, want the directory refused before the agent", err, j.agent.calls)
	}
}

func TestFixRoundJobFailsFastWithNoFindingToFix(t *testing.T) {
	for name, findings := range map[string]string{"none": "\n", "all declined": findingSwallow} {
		t.Run(name, func(t *testing.T) {
			j := newFixJob(t, fixAgent())
			probed := false
			j.deps.AgentProbe = func(context.Context, string) error { probed = true; return nil }
			state := NewFixRoundsState(1, 1, j.now, "ses_0", nil, []DeclinedFinding{{Finding: findingSwallow, Reason: "intended"}})
			j.in.State, j.in.Findings = &state, findings
			_, err := j.run()
			if err == nil || j.agent.calls != 0 || probed {
				t.Fatalf("err = %v, %d agent calls, probed %v, want a refusal before the probe and agent", err, j.agent.calls, probed)
			}
			if _, statErr := os.Stat(filepath.Join(j.cfg.TempDir, "wt")); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("a worktree was cut: %v", statErr)
			}
		})
	}
}

func TestFixRoundJobRemovesAStaleBundleFromANoChangeRound(t *testing.T) {
	j := newFixJob(t, &fakeAgent{events: fixEvents("")})
	stale := filepath.Join(j.in.OutDir, FixBundleName)
	if err := os.WriteFile(stale, []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	if res, err := j.run(); err != nil || res.Commit != "" {
		t.Fatalf("res = %+v, err = %v, want a round with no commit", res, err)
	}
	if _, err := os.Stat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stat = %v, want the stale bundle removed", err)
	}
}

func TestWriteFixStateLeavesNothingWhenTheNextJobWouldRejectIt(t *testing.T) {
	path := filepath.Join(t.TempDir(), FixStateName)
	err := writeFixState(path, FixRoundsState{Round: DefaultReviewFixRounds + 1, Calls: DefaultReviewFixRounds + 1, StartedAt: time.Now()})
	if !errors.Is(err, ErrFixRoundsState) {
		t.Fatalf("err = %v, want the record rejected", err)
	}
	if _, statErr := os.Stat(path); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("stat = %v, want no file written", statErr)
	}
}

// checkedFixJob is a job whose starting commit holds a checks file with a setup, a
// format, a generate and a gate command, whose agent edits fix.go. Every command
// adds itself to order.
func checkedFixJob(t *testing.T, gateFails bool) (j fixJob, order *[]string, setupAt *string) {
	t.Helper()
	order, setupAt = &[]string{}, new(string)
	agent := &fakeAgent{events: fixEvents(""), edit: func(dir string) error {
		*order = append(*order, "agent")
		return os.WriteFile(filepath.Join(dir, "fix.go"), []byte("package x\n"), 0o600)
	}}
	j = newFixJob(t, agent)
	commitChecksFile(t, j.repo, `{"setup":{"argv":["setup-cmd"]},"format":{"argv":["fmt-cmd"]},
		"generate":{"argv":["gen-cmd"]},"generated":["gen"],"gates":[{"name":"custom-gate","argv":["true"]}]}`)
	j.deps.Setup = func(_ context.Context, commit string, _ SetupCommand) (func() error, error) {
		*order, *setupAt = append(*order, "setup"), commit
		return func() error { *order = append(*order, "setup removed"); return nil }, nil
	}
	calls := &checkCalls{
		format: func(_ context.Context, dir string) (bool, string, error) {
			*order = append(*order, "format")
			return false, "", os.WriteFile(filepath.Join(dir, "fix.go"), []byte("package x // formatted\n"), 0o600)
		},
		generate: func(_ context.Context, dir string) (bool, string, error) {
			*order = append(*order, "generate")
			writeRepoFile(t, dir, "gen/out.go", "package gen\n")
			return false, "", nil
		},
		gate: func(string) bool { *order = append(*order, "gate"); return gateFails },
	}
	j.deps.Checks = calls.run
	return j, order, setupAt
}

func TestFixRoundJobCommitsWhatTheRepositorysChecksPassed(t *testing.T) {
	j, order, setupAt := checkedFixJob(t, false)
	res, err := j.run()
	if err != nil || res.Commit == "" || res.Stop != "" {
		t.Fatalf("res = %+v, err = %v, want a commit", res, err)
	}
	if got := strings.Join(*order, ","); got != "setup,agent,format,generate,gate,setup removed" {
		t.Fatalf("order = %s", got)
	}
	if main := headOf(t, j.repo); *setupAt != main || main == j.head {
		t.Fatalf("setup ran at %s, want the starting commit %s and not the pull request's %s", *setupAt, main, j.head)
	}
	if got := mustGit(t, j.repo, "show", res.Commit+":fix.go"); !strings.Contains(got, "formatted") {
		t.Fatalf("committed fix.go = %q, want what the formatter wrote", got)
	}
	if got := mustGit(t, j.repo, "show", res.Commit+":gen/out.go"); got != "package gen\n" {
		t.Fatalf("committed gen/out.go = %q, want what generate wrote", got)
	}
}

func TestFixRoundJobLeavesARoundThatFailsAGateUncommitted(t *testing.T) {
	j, _, _ := checkedFixJob(t, true)
	res, err := j.run()
	if err != nil || res.Commit != "" || res.Round != 1 || res.Stop != FixStopGate {
		t.Fatalf("res = %+v, err = %v, want no commit and the gate stop", res, err)
	}
	if !strings.Contains(res.Detail, "custom-gate") || !strings.Contains(res.Detail, "gate output") {
		t.Fatalf("detail = %q, want the gate and its output", res.Detail)
	}
	if got := strings.Join(artifactFiles(t, j.in.OutDir), ","); got != "fix-state.json" {
		t.Fatalf("artifact files = %s, want the state alone", got)
	}
	if got := readFixState(t, j.in.OutDir); got.Round != 1 || len(got.Rounds) != 1 || got.Rounds[0].Commit != "" {
		t.Fatalf("state = %+v, want the round recorded with no commit", got)
	}
	if got := strings.TrimSpace(mustGit(t, j.repo, "rev-parse", fixBranch)); got != j.head {
		t.Fatalf("branch at %s, want it left at %s", got, j.head)
	}
}

func TestFixRoundJobChecksNothingForARoundThatChangedNoFile(t *testing.T) {
	j, order, _ := checkedFixJob(t, true)
	j.agent.edit = nil
	if res, err := j.run(); err != nil || res.Stop != FixStopNoChange {
		t.Fatalf("res = %+v, err = %v, want the no-change stop", res, err)
	}
	if got := strings.Join(*order, ","); got != "setup,setup removed" {
		t.Fatalf("order = %s, want no format or gates", got)
	}
}

func TestFixRoundJobStopsOnItsChecksBeforeTheAgent(t *testing.T) {
	for name, tt := range map[string]struct {
		breaks func(t *testing.T, j *fixJob)
		want   StopReason
	}{
		"an invalid checks file": {func(t *testing.T, j *fixJob) { commitChecksFile(t, j.repo, `{"gates":[]}`) }, StopChecksConfigInvalid},
		"a setup that failed": {func(_ *testing.T, j *fixJob) {
			j.deps.Setup = func(context.Context, string, SetupCommand) (func() error, error) {
				return nil, errors.New("setup broke")
			}
		}, StopChecksRun},
	} {
		t.Run(name, func(t *testing.T) {
			j, _, _ := checkedFixJob(t, false)
			tt.breaks(t, &j)
			_, err := j.run()
			var stop *StopError
			if !errors.As(err, &stop) || stop.Reason != tt.want || j.agent.calls != 0 {
				t.Fatalf("err = %v after %d agent calls, want %s after none", err, j.agent.calls, tt.want)
			}
		})
	}
}

// The gates run the branch's own code, which could move the branch under the round.
func TestFixRoundJobRefusesABranchItsGatesMoved(t *testing.T) {
	j, _, _ := checkedFixJob(t, false)
	checks := j.deps.Checks
	j.deps.Checks = func(ctx context.Context, dir string, changed []string) (string, string, error) {
		if checksConfigFrom(ctx).Gates[0].Name != "custom-gate" {
			return checks(ctx, dir, changed)
		}
		mustGit(t, dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "moved")
		return "", "", nil
	}
	_, err := j.run()
	var stop *StopError
	if !errors.As(err, &stop) || stop.Reason != StopHeadMoved {
		t.Fatalf("err = %v, want the head-moved stop", err)
	}
	if files := artifactFiles(t, j.in.OutDir); len(files) != 0 {
		t.Fatalf("wrote %v, want nothing to push", files)
	}
}

func TestFixRoundJobEndsTheLoopWhenTheBudgetRunsOutUnderTheChecks(t *testing.T) {
	j, _, _ := checkedFixJob(t, false)
	start := j.now
	late := false
	j.deps.Now = func() time.Time {
		if late {
			return start.Add(fixRoundsBudget - time.Millisecond)
		}
		return start
	}
	edit := j.agent.edit
	j.agent.edit = func(dir string) error { late = true; return edit(dir) }
	j.deps.Checks = func(ctx context.Context, _ string, _ []string) (string, string, error) {
		<-ctx.Done()
		return "", "", ctx.Err()
	}
	res, err := j.run()
	if err != nil || res.Commit != "" || res.Stop != FixStopGate || !strings.Contains(res.Detail, "budget") {
		t.Fatalf("res = %+v, err = %v, want the gate stop naming the budget", res, err)
	}
}

func TestFixRoundJobPutsWorkflowEditsBackBeforeItsChecks(t *testing.T) {
	j, order, _ := checkedFixJob(t, false)
	j.agent.edit = func(dir string) error {
		writeRepoFile(t, dir, ".github/workflows/ci.yml", "name: agent\n")
		return nil
	}
	_, err := j.run()
	var stop *StopError
	if !errors.As(err, &stop) || stop.Reason != StopWorkflowChange {
		t.Fatalf("err = %v, want the workflow-change stop", err)
	}
	if got := strings.Join(*order, ","); got != "setup,setup removed" {
		t.Fatalf("order = %s, want no check of an edit the round may not keep", got)
	}
}

func TestFixRoundJobStopsBeforeTheAgentWithoutTheListedPostgres(t *testing.T) {
	fakePostgresDocker(t)
	t.Setenv("DOCKER_PG_ABSENT", "1")
	t.Setenv("DOCKER_PG_PULL", "fail")
	j, _, _ := checkedFixJob(t, false)
	commitChecksFile(t, j.repo, `{"gates":[{"name":"custom-gate","argv":["true"]}],"services":["postgres"]}`)
	j.deps.postgres.pullPause = time.Millisecond
	_, err := j.run()
	var stop *StopError
	if !errors.As(err, &stop) || stop.Reason != StopChecksRun || !strings.Contains(err.Error(), "postgres image") || j.agent.calls != 0 {
		t.Fatalf("err = %v after %d agent calls, want the image named after none", err, j.agent.calls)
	}
}

func TestFixRoundJobRunsNoSetupForARoundItsBudgetHasNoRoomFor(t *testing.T) {
	j, order, _ := checkedFixJob(t, false)
	state := NewFixRoundsState(1, 1, j.now.Add(-fixRoundsBudget+time.Second), "ses_1", nil, nil)
	j.in.State = &state
	res, err := j.run()
	if err != nil || res.Stop != FixStopBudget || res.Round != 1 {
		t.Fatalf("res = %+v, err = %v, want the budget stop", res, err)
	}
	if len(*order) != 0 {
		t.Fatalf("ran %v, want nothing", *order)
	}
}
