package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	findingRetry   = "the retry never bounds its attempts"
	findingTimeout = "the timeout is hard-coded"
	findingSwallow = "the error is swallowed"
	findingLogLine = "the log line interpolates the id"
)

// fixBranch is the pull request branch every fix-round test commits to.
const fixBranch = "wingman/fix-42-1"

// fixEvents is one round's event stream: a step finish that names the session,
// then the agent's final message.
func fixEvents(text string) string {
	return `{"type":"step_finish","sessionID":"ses_1","part":{"tokens":{"input":3,"output":1}}}` + "\n" +
		`{"type":"text","part":{"type":"text","text":` + strconv.Quote(text) + `}}` + "\n"
}

// fixAgent is the build agent a fix-round test runs: it writes one new file per
// round, so every round has something to commit.
func fixAgent() *fakeAgent {
	a := &fakeAgent{events: fixEvents("")}
	a.edit = func(dir string) error {
		return os.WriteFile(filepath.Join(dir, fmt.Sprintf("fix%d.go", a.calls)), []byte("package x\n"), 0o600)
	}
	return a
}

// fixWorktree checks the pull request's branch out as a worktree of repo.
func fixWorktree(t *testing.T, repo string) Worktree {
	t.Helper()
	wt, err := AddWorktree(context.Background(), repo, filepath.Join(t.TempDir(), "wt"), fixBranch)
	if err != nil {
		t.Fatal(err)
	}
	return wt
}

// unreadableHead breaks the worktree's HEAD, so reading the commit it is at
// fails the way a damaged git directory does.
func unreadableHead(t *testing.T, wt Worktree) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(wt.GitDir, "HEAD"), []byte("garbage\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// fixSeams records the commits the loop published and re-reviewed, and answers
// the re-review from blocks, one per round.
type fixSeams struct {
	t        *testing.T
	blocks   []string
	pushed   []string
	reviewed []string
}

func (s *fixSeams) push(_ context.Context, branch, commit string) error {
	if branch != fixBranch {
		return fmt.Errorf("pushed to branch %q", branch)
	}
	s.pushed = append(s.pushed, commit)
	return nil
}

func (s *fixSeams) review(_ context.Context, branch, commit string) (string, error) {
	if branch != fixBranch {
		return "", fmt.Errorf("re-reviewed branch %q", branch)
	}
	s.reviewed = append(s.reviewed, commit)
	if len(s.reviewed) > len(s.blocks) {
		s.t.Fatalf("the loop re-reviewed %d heads, want %d", len(s.reviewed), len(s.blocks))
	}
	return s.blocks[len(s.reviewed)-1], nil
}

// fixLoop is the loop a test runs over seams, findings and the round cap.
func fixLoop(t *testing.T, wt Worktree, seams *fixSeams, findings string, rounds int) FixRounds {
	t.Helper()
	head, err := wt.HeadCommit(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return FixRounds{
		Branch:   fixBranch,
		Head:     head,
		Session:  "ses_0",
		Rules:    "# Rules\n",
		Findings: findings,
		Rounds:   rounds,
		Push:     seams.push,
		Review:   seams.review,
	}
}

// TestFixRoundsCommitsOneRoundPerReviewOnThePullRequestBranch is AC1: at most the
// cap's rounds, each one commit on the pull request's own branch authored as the
// runner, each fed the findings still open.
func TestFixRoundsCommitsOneRoundPerReviewOnThePullRequestBranch(t *testing.T) {
	repo := initRepo(t)
	wt := fixWorktree(t, repo)
	agent := fixAgent()
	deps, completions, _ := testDeps(validObjects(), agent)
	clock := time.Now()
	deps.Now = func() time.Time { clock = clock.Add(10 * time.Millisecond); return clock }
	seams := &fixSeams{t: t, blocks: []string{findingTimeout, ""}}

	res, err := RunFixRounds(context.Background(), deps, testConfig(t, repo), wt,
		fixLoop(t, wt, seams, findingRetry+"\n"+findingTimeout, 0))
	if err != nil {
		t.Fatal(err)
	}
	if !res.Ready || res.Stop != "" || res.Detail != "" {
		t.Fatalf("result = %+v, want a clean pull request", res)
	}
	if res.Session != "ses_1" {
		t.Fatalf("session = %q, want the last round's", res.Session)
	}
	if len(res.Rounds) != 2 {
		t.Fatalf("%d rounds, want 2", len(res.Rounds))
	}
	if !slices.Equal(res.Rounds[0].Findings, []string{findingRetry, findingTimeout}) || res.Rounds[0].Resolved != 1 || res.Rounds[0].New != 0 {
		t.Fatalf("round 1 = %+v, want the two findings it was given, one resolved", res.Rounds[0])
	}
	if !slices.Equal(res.Rounds[1].Findings, []string{findingTimeout}) || res.Rounds[1].Resolved != 1 || res.Rounds[1].New != 0 {
		t.Fatalf("round 2 = %+v, want only the finding still open, now resolved", res.Rounds[1])
	}
	if len(res.Steps) != 2 || res.Steps[0] != res.Rounds[0].Step || res.Steps[1] != res.Rounds[1].Step {
		t.Fatalf("steps = %+v, want each round's own step for the caller's summary", res.Steps)
	}
	for i, round := range res.Rounds {
		if !round.Reviewed || round.Step.Round != i+1 || round.Commit == "" || round.Step.Tokens.Input != 3 || round.Step.DurationMS <= 0 {
			t.Fatalf("round %d = %+v, want a numbered round with its commit, tokens and duration", i+1, round)
		}
	}
	for _, round := range res.Rounds {
		// The fix phase is what keeps a round's transcript off the build's own
		// object of the same attempt and number, which the bucket refuses to
		// overwrite.
		object := fmt.Sprintf("completions/42-1-fix-%d.jsonl", round.Step.Round)
		if _, ok := completions[object]; !ok {
			t.Fatalf("completions hold no %s, want each round's own transcript", object)
		}
	}
	if !slices.Equal(seams.pushed, []string{res.Rounds[0].Commit, res.Rounds[1].Commit}) {
		t.Fatalf("pushed = %q, want each round's own commit in order", seams.pushed)
	}
	if !slices.Equal(seams.reviewed, seams.pushed) {
		t.Fatalf("re-reviewed = %q, want the heads that were published", seams.reviewed)
	}
	// The base commit plus one per round, the last authored as the runner.
	if got := strings.TrimSpace(mustGit(t, wt.Dir, "rev-list", "--count", "HEAD")); got != "3" {
		t.Fatalf("branch holds %s commits, want the base and one per round", got)
	}
	if got := strings.TrimSpace(mustGit(t, wt.Dir, "log", "-1", "--format=%an <%ae>")); got != CommitAuthorName+" <"+CommitAuthorEmail+">" {
		t.Fatalf("last commit's author = %q, want the runner", got)
	}
	for i, round := range res.Rounds {
		// Each round's commit names its number, which is how the rewrite
		// measurement tells what the runner fixed after review from its build.
		body := strings.TrimSpace(mustGit(t, wt.Dir, "log", "-1", "--format=%B", round.Commit))
		if want := "\n\n" + FixRoundTrailer + strconv.Itoa(i+1); !strings.HasSuffix(body, want) {
			t.Fatalf("round %d commit = %q, want it to end with the trailer as its own paragraph %q", i+1, body, want)
		}
	}
	if got := mustGit(t, wt.Dir, "log", "-1", "--format=%B", "HEAD~2"); strings.Contains(got, FixRoundTrailer) {
		t.Fatalf("the branch's own commit = %q, want only a fix round's commit to carry the trailer", got)
	}
	if agent.calls != 2 {
		t.Fatalf("the agent ran %d rounds, want 2", agent.calls)
	}
	if !slices.Equal(agent.sessions, []string{"ses_0", "ses_1"}) {
		t.Fatalf("sessions = %q, want the caller's, then the loop's own on every round after", agent.sessions)
	}
	for i, rules := range agent.rules {
		if rules != "# Rules\n" {
			t.Fatalf("round %d rules = %q, want the caller's on every round", i+1, rules)
		}
	}
	if !strings.Contains(agent.prompts[0], findingRetry) || !strings.Contains(agent.prompts[0], findingTimeout) {
		t.Fatalf("round 1 prompt = %q, want both findings", agent.prompts[0])
	}
	if strings.Contains(agent.prompts[1], findingRetry) || !strings.Contains(agent.prompts[1], findingTimeout) {
		t.Fatalf("round 2 prompt = %q, want only the finding still open", agent.prompts[1])
	}
	if !strings.Contains(agent.prompts[0], "declined-findings") || !strings.Contains(agent.prompts[0], commitMessageInstruction) {
		t.Fatalf("round 1 prompt = %q, want the decline and commit-message blocks asked for", agent.prompts[0])
	}
}

// TestFixRoundsHandsOverWhenTheReviewReportsTheSameFindings is AC4's unchanged
// half: a round the re-review gained nothing on ends the loop.
func TestFixRoundsHandsOverWhenTheReviewReportsTheSameFindings(t *testing.T) {
	repo := initRepo(t)
	agent := fixAgent()
	deps, _, _ := testDeps(validObjects(), agent)
	seams := &fixSeams{t: t, blocks: []string{findingRetry}}

	wt := fixWorktree(t, repo)
	res, err := RunFixRounds(context.Background(), deps, testConfig(t, repo), wt,
		fixLoop(t, wt, seams, findingRetry, 0))
	if err != nil {
		t.Fatal(err)
	}
	if res.Ready || res.Stop != FixStopUnchanged {
		t.Fatalf("result = %+v, want the pull request handed over with the findings unchanged", res)
	}
	if len(res.Rounds) != 1 || res.Rounds[0].Resolved != 0 || res.Rounds[0].New != 0 {
		t.Fatalf("rounds = %+v, want one round that resolved and added nothing", res.Rounds)
	}
	if agent.calls != 1 {
		t.Fatalf("the agent ran %d rounds, want 1", agent.calls)
	}
	if !strings.Contains(res.Detail, findingRetry) || !strings.Contains(res.Detail, "left the findings unchanged") {
		t.Fatalf("detail = %q, want the finding and why the loop stopped", res.Detail)
	}
}

// TestFixRoundsHandsOverWhenARoundAddsAFinding is AC4's added half: a round that
// makes a new finding ends the loop, whatever it resolved.
func TestFixRoundsHandsOverWhenARoundAddsAFinding(t *testing.T) {
	repo := initRepo(t)
	agent := fixAgent()
	deps, _, _ := testDeps(validObjects(), agent)
	seams := &fixSeams{t: t, blocks: []string{findingTimeout + "\n" + findingSwallow}}

	wt := fixWorktree(t, repo)
	res, err := RunFixRounds(context.Background(), deps, testConfig(t, repo), wt,
		fixLoop(t, wt, seams, findingRetry+"\n"+findingTimeout, 0))
	if err != nil {
		t.Fatal(err)
	}
	if res.Ready || res.Stop != FixStopNew {
		t.Fatalf("result = %+v, want the pull request handed over with a new finding", res)
	}
	if len(res.Rounds) != 1 || res.Rounds[0].Resolved != 1 || res.Rounds[0].New != 1 {
		t.Fatalf("rounds = %+v, want one round that resolved one finding and added one", res.Rounds)
	}
	if !strings.Contains(res.Detail, findingSwallow) {
		t.Fatalf("detail = %q, want the finding the round added", res.Detail)
	}
}

// TestFixRoundsHandsOverWhenARoundChangesNoFile is AC4's empty half: a round that
// edits nothing resolves nothing, so the loop stops without publishing or
// re-reviewing it.
func TestFixRoundsHandsOverWhenARoundChangesNoFile(t *testing.T) {
	repo := initRepo(t)
	agent := &fakeAgent{events: fixEvents("")}
	deps, _, _ := testDeps(validObjects(), agent)
	seams := &fixSeams{t: t}

	wt := fixWorktree(t, repo)
	res, err := RunFixRounds(context.Background(), deps, testConfig(t, repo), wt,
		fixLoop(t, wt, seams, findingRetry, 0))
	if err != nil {
		t.Fatal(err)
	}
	if res.Ready || res.Stop != FixStopNoChange {
		t.Fatalf("result = %+v, want the pull request handed over with no change", res)
	}
	if len(res.Rounds) != 1 || res.Rounds[0].Commit != "" || res.Rounds[0].Resolved != 0 {
		t.Fatalf("rounds = %+v, want one round with no commit", res.Rounds)
	}
	if len(seams.pushed) != 0 || len(seams.reviewed) != 0 {
		t.Fatalf("pushed %q and re-reviewed %q, want neither for a round that changed no file", seams.pushed, seams.reviewed)
	}
	if !strings.Contains(res.Detail, findingRetry) || !strings.Contains(res.Detail, "changed no file") {
		t.Fatalf("detail = %q, want the finding and why the loop stopped", res.Detail)
	}
}

// TestFixRoundsRecordsADeclinedFindingWithItsReason is AC3: the finding the round
// declined is recorded with its reason and left for the owner, and the loop does
// not spend another round on it.
func TestFixRoundsRecordsADeclinedFindingWithItsReason(t *testing.T) {
	const reason = "the caller owns the timeout"
	repo := initRepo(t)
	agent := fixAgent()
	agent.events = fixEvents("```declined-findings\n" + findingTimeout + " — " + reason + "\n```")
	deps, _, _ := testDeps(validObjects(), agent)
	seams := &fixSeams{t: t, blocks: []string{findingTimeout}}

	wt := fixWorktree(t, repo)
	res, err := RunFixRounds(context.Background(), deps, testConfig(t, repo), wt,
		fixLoop(t, wt, seams, findingRetry+"\n"+findingTimeout, 0))
	if err != nil {
		t.Fatal(err)
	}
	if res.Ready || res.Stop != FixStopDeclined {
		t.Fatalf("result = %+v, want the pull request handed over on a decline", res)
	}
	want := []DeclinedFinding{{Finding: findingTimeout, Reason: reason}}
	if len(res.Rounds) != 1 || !slices.Equal(res.Rounds[0].Declined, want) {
		t.Fatalf("rounds = %+v, want the decline with its reason", res.Rounds)
	}
	if agent.calls != 1 {
		t.Fatalf("the agent ran %d rounds, want 1: a declined finding is the owner's", agent.calls)
	}
	if !strings.Contains(res.Detail, findingTimeout) || !strings.Contains(res.Detail, reason) {
		t.Fatalf("detail = %q, want the declined finding and its reason", res.Detail)
	}
}

// TestFixRoundsDoesNotGiveALaterRoundAFindingAnEarlierOneDeclined is AC3 across
// rounds: round 1 declines one finding and fixes another, the re-review reports
// the declined one again, and round 2 is given only what it can act on, with the
// declined one counted as neither resolved nor new.
func TestFixRoundsDoesNotGiveALaterRoundAFindingAnEarlierOneDeclined(t *testing.T) {
	const reason = "the caller owns the retry"
	repo := initRepo(t)
	agent := fixAgent()
	agent.eventsFn = func(call int) string {
		if call == 1 {
			return fixEvents("```declined-findings\n" + findingRetry + " — " + reason + "\n```")
		}
		return fixEvents("")
	}
	deps, _, _ := testDeps(validObjects(), agent)
	seams := &fixSeams{t: t, blocks: []string{findingRetry + "\n" + findingSwallow, findingRetry}}

	wt := fixWorktree(t, repo)
	res, err := RunFixRounds(context.Background(), deps, testConfig(t, repo), wt,
		fixLoop(t, wt, seams, findingRetry+"\n"+findingTimeout+"\n"+findingSwallow, 0))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(agent.prompts[1], findingRetry) || !strings.Contains(agent.prompts[1], findingSwallow) {
		t.Fatalf("round 2 prompt = %q, want only the finding the round can act on", agent.prompts[1])
	}
	if res.Ready || res.Stop != FixStopDeclined || len(res.Rounds) != 2 {
		t.Fatalf("result = %+v, want two rounds and the pull request handed over on the decline", res)
	}
	if !slices.Equal(res.Rounds[1].Findings, []string{findingSwallow}) || res.Rounds[1].Resolved != 1 || res.Rounds[1].New != 0 {
		t.Fatalf("round 2 = %+v, want the one finding it was given, resolved, and nothing new", res.Rounds[1])
	}
	if !strings.Contains(res.Detail, findingRetry) || !strings.Contains(res.Detail, reason) {
		t.Fatalf("detail = %q, want the declined finding and its reason", res.Detail)
	}
}

// TestFixRoundsReturnsTheRoundsAlreadyMadeWhenALaterStepStops: round 1's commit is
// on the branch, so an error in round 2 still returns its record, its decline,
// the steps both rounds ran and the session.
func TestFixRoundsReturnsTheRoundsAlreadyMadeWhenALaterStepStops(t *testing.T) {
	const reason = "the caller owns the retry"
	tests := []struct {
		name       string
		stop       func(agent *fakeAgent, seams *fixSeams, loop *FixRounds, cancel context.CancelFunc)
		wantRounds int
		wantSteps  int
		wantErr    func(error) bool
	}{
		{"the agent fails", func(agent *fakeAgent, _ *fixSeams, _ *FixRounds, _ context.CancelFunc) {
			agent.errFn = func(call int) error {
				if call == 2 {
					return errors.New("exit status 1")
				}
				return nil
			}
		}, 1, 2, func(err error) bool {
			var stop *StopError
			return errors.As(err, &stop) && stop.Reason == StopAgentExit
		}},
		{"the commit is refused", func(agent *fakeAgent, _ *fixSeams, _ *FixRounds, _ context.CancelFunc) {
			edit := agent.edit
			agent.edit = func(dir string) error {
				if agent.calls == 2 {
					checkout := exec.Command("git", "checkout", "-q", "-b", "other")
					checkout.Dir = dir
					if out, err := checkout.CombinedOutput(); err != nil {
						return fmt.Errorf("%w: %s", err, out)
					}
				}
				return edit(dir)
			}
		}, 1, 2, func(err error) bool {
			var stop *StopError
			return errors.As(err, &stop) && stop.Reason == StopHeadMoved
		}},
		{"the push fails", func(_ *fakeAgent, seams *fixSeams, loop *FixRounds, _ context.CancelFunc) {
			loop.Push = func(ctx context.Context, branch, commit string) error {
				if len(seams.pushed) == 1 {
					return errors.New("push refused")
				}
				return seams.push(ctx, branch, commit)
			}
		}, 2, 2, func(err error) bool { return err != nil && strings.Contains(err.Error(), "push refused") }},
		{"the re-review fails", func(_ *fakeAgent, seams *fixSeams, loop *FixRounds, _ context.CancelFunc) {
			loop.Review = func(ctx context.Context, branch, commit string) (string, error) {
				if len(seams.reviewed) == 1 {
					return "", errors.New("review down")
				}
				return seams.review(ctx, branch, commit)
			}
		}, 2, 2, func(err error) bool { return err != nil && strings.Contains(err.Error(), "review down") }},
		{"the context is cancelled", func(_ *fakeAgent, seams *fixSeams, loop *FixRounds, cancel context.CancelFunc) {
			loop.Review = func(ctx context.Context, branch, commit string) (string, error) {
				found, err := seams.review(ctx, branch, commit)
				cancel()
				return found, err
			}
		}, 1, 1, func(err error) bool { return errors.Is(err, context.Canceled) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := initRepo(t)
			agent := fixAgent()
			agent.eventsFn = func(call int) string {
				if call == 1 {
					return fixEvents("```declined-findings\n" + findingRetry + " — " + reason + "\n```")
				}
				return fixEvents("")
			}
			deps, _, _ := testDeps(validObjects(), agent)
			seams := &fixSeams{t: t, blocks: []string{findingRetry + "\n" + findingSwallow, findingRetry}}
			wt := fixWorktree(t, repo)
			loop := fixLoop(t, wt, seams, findingRetry+"\n"+findingTimeout+"\n"+findingSwallow, 0)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			tt.stop(agent, seams, &loop, cancel)

			res, err := RunFixRounds(ctx, deps, testConfig(t, repo), wt, loop)
			if !tt.wantErr(err) {
				t.Fatalf("err = %v, want the stopped step's own error", err)
			}
			if len(res.Rounds) != tt.wantRounds || len(res.Steps) != tt.wantSteps || res.Session != "ses_1" {
				t.Fatalf("result = %+v, want %d rounds, %d steps and round 1's session", res, tt.wantRounds, tt.wantSteps)
			}
			want := []DeclinedFinding{{Finding: findingRetry, Reason: reason}}
			if first := res.Rounds[0]; first.Commit == "" || !slices.Equal(first.Declined, want) || first.Resolved != 1 {
				t.Fatalf("round 1 = %+v, want its commit, its decline and one finding resolved", first)
			}
		})
	}
}

// TestFixRoundsStopsWhenTheWorktreeIsTamperedWith: a round that changed the git
// configuration or moved HEAD off the pull request's branch is stopped before it
// commits, and nothing is published.
func TestFixRoundsStopsWhenTheWorktreeIsTamperedWith(t *testing.T) {
	tests := []struct {
		name   string
		tamper func(t *testing.T, repo, dir string)
		want   StopReason
	}{
		{"the git configuration changes", func(t *testing.T, repo, _ string) {
			appendFile(t, filepath.Join(repo, ".git", "config"), "[core]\n\tfsmonitor = /bin/true\n")
		}, StopGitTampered},
		{"HEAD moves to another branch", func(t *testing.T, _, dir string) {
			mustGit(t, dir, "checkout", "-q", "-b", "other")
		}, StopHeadMoved},
		{"a nested repository appears", func(t *testing.T, _, dir string) {
			mustGit(t, dir, "init", "-q", "nested")
		}, StopGitTampered},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := initRepo(t)
			agent := fixAgent()
			edit := agent.edit
			agent.edit = func(dir string) error {
				tt.tamper(t, repo, dir)
				return edit(dir)
			}
			deps, _, _ := testDeps(validObjects(), agent)
			seams := &fixSeams{t: t}
			wt := fixWorktree(t, repo)

			_, err := RunFixRounds(context.Background(), deps, testConfig(t, repo), wt, fixLoop(t, wt, seams, findingRetry, 0))
			var stop *StopError
			if !errors.As(err, &stop) || stop.Reason != tt.want {
				t.Fatalf("err = %v, want a %s stop", err, tt.want)
			}
			if len(seams.pushed) != 0 {
				t.Fatalf("pushed %q, want nothing published from a tampered worktree", seams.pushed)
			}
		})
	}
}

// TestFixRoundsStopsWhenTheCommitIsRefused: a git refusal to write the round's
// commit is an infrastructure failure, so the loop stops instead of reading the
// unchanged branch as a round that changed no file.
func TestFixRoundsStopsWhenTheCommitIsRefused(t *testing.T) {
	repo := initRepo(t)
	wt := fixWorktree(t, repo)
	agent := fixAgent()
	edit := agent.edit
	agent.edit = func(dir string) error {
		if err := edit(dir); err != nil {
			return err
		}
		// A lock git cannot take refuses the round's commit.
		return os.WriteFile(filepath.Join(wt.GitDir, "index.lock"), nil, 0o600)
	}
	deps, _, _ := testDeps(validObjects(), agent)
	seams := &fixSeams{t: t}

	_, err := RunFixRounds(context.Background(), deps, testConfig(t, repo), wt,
		fixLoop(t, wt, seams, findingRetry, 0))
	var stop *StopError
	if !errors.As(err, &stop) || stop.Outcome != OutcomeInfraFailure || stop.Reason != StopCommit {
		t.Fatalf("err = %v, want an infrastructure failure at the commit", err)
	}
	if len(seams.pushed) != 0 || len(seams.reviewed) != 0 {
		t.Fatalf("pushed %q and re-reviewed %q, want neither when the commit is refused", seams.pushed, seams.reviewed)
	}
}

// TestFixRoundsStopsWhenTheAgentMovesTheBranchToAnotherCommit: a round whose
// agent reset the branch would commit its edits onto the wrong base, so it stops
// before committing or publishing, whether the branch is the pull request's head
// or the last round's commit.
func TestFixRoundsStopsWhenTheAgentMovesTheBranchToAnotherCommit(t *testing.T) {
	for _, movedAt := range []int{1, 2} {
		t.Run(fmt.Sprintf("round %d", movedAt), func(t *testing.T) {
			repo := initRepo(t)
			agent := fixAgent()
			edit := agent.edit
			wt := fixWorktree(t, repo)
			mustGit(t, wt.Dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "--allow-empty", "-qm", "pr commit")
			agent.edit = func(dir string) error {
				if agent.calls == movedAt {
					mustGit(t, dir, "reset", "-q", "--hard", "HEAD~1")
				}
				return edit(dir)
			}
			deps, _, _ := testDeps(validObjects(), agent)
			seams := &fixSeams{t: t, blocks: []string{findingSwallow}}

			res, err := RunFixRounds(context.Background(), deps, testConfig(t, repo), wt,
				fixLoop(t, wt, seams, findingRetry+"\n"+findingSwallow, 0))
			var stop *StopError
			if !errors.As(err, &stop) || stop.Reason != StopHeadMoved {
				t.Fatalf("err = %v, want a head-moved stop", err)
			}
			if len(seams.pushed) != movedAt-1 || len(res.Rounds) != movedAt-1 {
				t.Fatalf("pushed %q and %d rounds, want only the rounds before the branch moved", seams.pushed, len(res.Rounds))
			}
		})
	}
}

// TestFixRoundsMarksARoundWhoseReReviewDidNotComplete: counts of zero from a round
// whose re-review failed would read as a round that resolved nothing.
func TestFixRoundsMarksARoundWhoseReReviewDidNotComplete(t *testing.T) {
	repo := initRepo(t)
	deps, _, _ := testDeps(validObjects(), fixAgent())
	seams := &fixSeams{t: t, blocks: []string{findingSwallow}}
	wt := fixWorktree(t, repo)
	loop := fixLoop(t, wt, seams, findingRetry+"\n"+findingSwallow, 0)
	loop.Review = func(ctx context.Context, branch, commit string) (string, error) {
		if len(seams.reviewed) == 1 {
			return "", errors.New("review down")
		}
		return seams.review(ctx, branch, commit)
	}

	res, err := RunFixRounds(context.Background(), deps, testConfig(t, repo), wt, loop)
	if err == nil || len(res.Rounds) != 2 {
		t.Fatalf("err = %v with %d rounds, want the re-review's error and both rounds", err, len(res.Rounds))
	}
	if first := res.Rounds[0]; !first.Reviewed || first.Resolved != 1 {
		t.Fatalf("round 1 = %+v, want a reviewed round with one finding resolved", first)
	}
	if second := res.Rounds[1]; second.Commit == "" || second.Reviewed || second.Resolved != 0 || second.New != 0 {
		t.Fatalf("round 2 = %+v, want its commit, not reviewed and no counts", second)
	}
}

// TestFixRoundsNamesOnlyTheDeclinesTheLastReviewStillReports: a finding an earlier
// round declined that the review no longer reports is not left for the owner.
func TestFixRoundsNamesOnlyTheDeclinesTheLastReviewStillReports(t *testing.T) {
	repo := initRepo(t)
	agent := fixAgent()
	agent.eventsFn = func(call int) string {
		if call == 1 {
			return fixEvents("```declined-findings\n" + findingRetry + " — the caller owns the retry\n```")
		}
		return fixEvents("```declined-findings\n" + findingSwallow + " — reported upstream\n```")
	}
	deps, _, _ := testDeps(validObjects(), agent)
	seams := &fixSeams{t: t, blocks: []string{findingSwallow, findingSwallow}}

	wt := fixWorktree(t, repo)
	res, err := RunFixRounds(context.Background(), deps, testConfig(t, repo), wt,
		fixLoop(t, wt, seams, findingRetry+"\n"+findingTimeout+"\n"+findingSwallow, 0))
	if err != nil {
		t.Fatal(err)
	}
	if res.Stop != FixStopDeclined || len(res.Rounds) != 2 {
		t.Fatalf("result = %+v, want two rounds and the pull request handed over on a decline", res)
	}
	if !strings.Contains(res.Detail, "declined: "+findingSwallow+" — reported upstream") || strings.Contains(res.Detail, "the caller owns the retry") {
		t.Fatalf("detail = %q, want the decline still reported and not the one that went away", res.Detail)
	}
}

// TestFixRoundsStopsOnASecretInTheBranch: a round whose commit carries one of the
// run's secrets never reaches the pull request's branch.
func TestFixRoundsStopsOnASecretInTheBranch(t *testing.T) {
	const secret = "sk-test-0123456789"
	repo := initRepo(t)
	agent := fixAgent()
	agent.edit = func(dir string) error {
		return os.WriteFile(filepath.Join(dir, "leak.go"), []byte("package x\nconst k = \""+secret+"\"\n"), 0o600)
	}
	deps, _, _ := testDeps(validObjects(), agent)
	seams := &fixSeams{t: t}
	wt := fixWorktree(t, repo)
	cfg := testConfig(t, repo)
	cfg.Secrets = []string{secret}

	_, err := RunFixRounds(context.Background(), deps, cfg, wt, fixLoop(t, wt, seams, findingRetry, 0))
	var stop *StopError
	if !errors.As(err, &stop) || stop.Reason != StopSecretInBranch {
		t.Fatalf("err = %v, want a secret-in-branch stop", err)
	}
	if len(seams.pushed) != 0 {
		t.Fatalf("pushed %q, want a commit holding a secret left unpublished", seams.pushed)
	}
}

// TestFixRoundsCapsAtTheDefault is AC1's ceiling: progress on every round still
// stops at DefaultReviewFixRounds, with the last finding left open.
func TestFixRoundsCapsAtTheDefault(t *testing.T) {
	repo := initRepo(t)
	agent := fixAgent()
	deps, _, _ := testDeps(validObjects(), agent)
	seams := &fixSeams{t: t, blocks: []string{
		findingTimeout + "\n" + findingSwallow + "\n" + findingLogLine,
		findingSwallow + "\n" + findingLogLine,
		findingLogLine,
	}}
	findings := strings.Join([]string{findingRetry, findingTimeout, findingSwallow, findingLogLine}, "\n")

	wt := fixWorktree(t, repo)
	res, err := RunFixRounds(context.Background(), deps, testConfig(t, repo), wt,
		fixLoop(t, wt, seams, findings, 0))
	if err != nil {
		t.Fatal(err)
	}
	if res.Ready || res.Stop != FixStopCap {
		t.Fatalf("result = %+v, want the pull request handed over at the cap", res)
	}
	if len(res.Rounds) != DefaultReviewFixRounds || agent.calls != DefaultReviewFixRounds {
		t.Fatalf("%d rounds and %d agent calls, want the default cap of %d", len(res.Rounds), agent.calls, DefaultReviewFixRounds)
	}
	for i, round := range res.Rounds {
		if round.Resolved != 1 || round.New != 0 {
			t.Fatalf("round %d = %+v, want one finding resolved and none added", i+1, round)
		}
	}
	if !strings.Contains(res.Detail, findingLogLine) || !strings.Contains(res.Detail, "cap of 3") {
		t.Fatalf("detail = %q, want the finding left open and the cap", res.Detail)
	}
}

// TestFixRoundsNeverRunsMoreThanTheDefaultRounds: a caller's Rounds only lowers the
// cap, so progress on every round still stops at the default, or below it.
func TestFixRoundsNeverRunsMoreThanTheDefaultRounds(t *testing.T) {
	tests := []struct {
		name   string
		rounds int
		want   int
	}{{"above the default", 5, DefaultReviewFixRounds}, {"below the default", 2, 2}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := initRepo(t)
			agent := fixAgent()
			deps, _, _ := testDeps(validObjects(), agent)
			seams := &fixSeams{t: t, blocks: []string{
				findingTimeout + "\n" + findingSwallow + "\n" + findingLogLine,
				findingSwallow + "\n" + findingLogLine,
				findingLogLine,
			}}
			findings := strings.Join([]string{findingRetry, findingTimeout, findingSwallow, findingLogLine}, "\n")

			wt := fixWorktree(t, repo)
			res, err := RunFixRounds(context.Background(), deps, testConfig(t, repo), wt,
				fixLoop(t, wt, seams, findings, tt.rounds))
			if err != nil {
				t.Fatal(err)
			}
			if res.Stop != FixStopCap || len(res.Rounds) != tt.want || agent.calls != tt.want {
				t.Fatalf("%d rounds and %d agent calls with stop %q, want %d rounds and the cap stop", len(res.Rounds), agent.calls, res.Stop, tt.want)
			}
			// The loop's own cap is what the stop names, so a caller that
			// lowered it is not told about the default it never reached.
			if want := fmt.Sprintf("the cap of %d fix round(s) was reached", tt.want); !strings.Contains(res.Detail, want) {
				t.Fatalf("detail = %q, want it to name %q", res.Detail, want)
			}
		})
	}
}

// TestFixRoundsCountsItsRoundsNotItsAgentCalls: a backup model answering
// advances the agent-call number past its round's. The loop's cap must count
// rounds, or the substitution would end the loop a round early, and the next
// round must continue the call number, or it would reuse a transcript object.
func TestFixRoundsCountsItsRoundsNotItsAgentCalls(t *testing.T) {
	withFallbacks(t, testFallbackModel)
	repo := initRepo(t)
	wt := fixWorktree(t, repo)
	unavailable := exitWith(t, 7)
	base := fixAgent()
	base.errFn = func(call int) error {
		if call == 1 {
			return unavailable
		}
		return nil
	}
	deps, completions, _ := testDeps(validObjects(), base)
	deps.Agent = exitClassifiedAgent{base}
	seams := &fixSeams{t: t, blocks: []string{
		findingTimeout + "\n" + findingSwallow + "\n" + findingLogLine,
		findingSwallow + "\n" + findingLogLine,
		findingLogLine,
	}}
	findings := strings.Join([]string{findingRetry, findingTimeout, findingSwallow, findingLogLine}, "\n")
	cfg := testConfig(t, repo)
	cfg.Model = DefaultModel()

	res, err := RunFixRounds(context.Background(), deps, cfg, wt, fixLoop(t, wt, seams, findings, 0))
	if err != nil {
		t.Fatal(err)
	}
	if res.Stop != FixStopCap || len(res.Rounds) != DefaultReviewFixRounds {
		t.Fatalf("%d rounds with stop %q, want the cap reached after %d rounds: the backup's call is not a round",
			len(res.Rounds), res.Stop, DefaultReviewFixRounds)
	}
	// The first round's own call was refused, so its backup made call 2, and
	// the rounds after it continue the count rather than restart it.
	calls := []int{res.Rounds[0].Step.Round, res.Rounds[1].Step.Round, res.Rounds[2].Step.Round}
	if !slices.Equal(calls, []int{2, 3, 4}) || base.calls != 4 {
		t.Fatalf("rounds' calls = %v with %d agent calls, want [2 3 4] and 4", calls, base.calls)
	}
	for _, round := range calls {
		object := fmt.Sprintf("completions/42-1-fix-%d.jsonl", round)
		if _, ok := completions[object]; !ok {
			t.Fatalf("completions hold no %s, want every attempt's own transcript", object)
		}
	}
}

// TestNamesFindingNeedsAnExactMatchOrALongQuote: a short entry names only the
// finding it equals, and one containing the other names it at 24 characters.
func TestNamesFindingNeedsAnExactMatchOrALongQuote(t *testing.T) {
	const long = "the retry never bounds its attempts"
	tests := []struct {
		name        string
		entry, text string
		want        bool
	}{
		{"a short entry inside an unrelated finding", "the retry ", "the retry never bounds its attempts", false},
		{"a short entry equal to a short finding", " Retry ", "retry", true},
		{"a long entry quoting a shorter finding", long + " — see the loop", long, true},
		{"a long entry quoted by a longer finding", long, "review: " + long + " in the client", true},
		{"a one-character entry", "x", long, false},
		{"an empty entry", "", long, false},
		{"an empty finding", long, "  ", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := namesFinding(tt.entry, tt.text); got != tt.want {
				t.Fatalf("namesFinding(%q, %q) = %v, want %v", tt.entry, tt.text, got, tt.want)
			}
		})
	}
}

// TestFixRoundsStopsWithItsFindingsWhenTheBudgetIsSpent is AC2's budget half: no
// round starts once the loop's own share of the run cap is spent.
func TestFixRoundsStopsWithItsFindingsWhenTheBudgetIsSpent(t *testing.T) {
	repo := initRepo(t)
	agent := fixAgent()
	deps, _, _ := testDeps(validObjects(), agent)
	base := time.Now()
	calls := 0
	deps.Now = func() time.Time {
		calls++
		if calls == 1 {
			return base
		}
		return base.Add(fixRoundsBudget + time.Minute)
	}
	seams := &fixSeams{t: t}

	wt := fixWorktree(t, repo)
	res, err := RunFixRounds(context.Background(), deps, testConfig(t, repo), wt,
		fixLoop(t, wt, seams, findingRetry, 0))
	if err != nil {
		t.Fatal(err)
	}
	if res.Ready || res.Stop != FixStopBudget || len(res.Rounds) != 0 {
		t.Fatalf("result = %+v, want no round and the findings left open", res)
	}
	if agent.calls != 0 || len(seams.pushed) != 0 {
		t.Fatalf("the agent ran %d rounds and %d commits were published, want none", agent.calls, len(seams.pushed))
	}
	if !strings.Contains(res.Detail, findingRetry) || !strings.Contains(res.Detail, "budget was spent") {
		t.Fatalf("detail = %q, want the findings and the spent budget", res.Detail)
	}
}

// TestFixRoundsRefusesAWorktreeOnAnotherBranch keeps AC1's one commit on the pull
// request's branch: a worktree on any other branch is refused, with no envelope
// of work behind it, before a round runs.
func TestFixRoundsRefusesAWorktreeOnAnotherBranch(t *testing.T) {
	repo := initRepo(t)
	agent := fixAgent()
	deps, _, _ := testDeps(validObjects(), agent)
	wt := fixWorktree(t, repo)
	loop := fixLoop(t, wt, &fixSeams{t: t}, findingRetry, 0)
	loop.Branch = "wingman/some-other-ticket"

	res, err := RunFixRounds(context.Background(), deps, testConfig(t, repo), wt, loop)
	var stop *StopError
	if !errors.Is(err, ErrBranchMismatch) || !errors.As(err, &stop) || stop.Reason != StopBranchMismatch {
		t.Fatalf("err = %v, want a worktree on another branch refused as a branch-mismatch stop", err)
	}
	if len(res.Rounds) != 0 || len(res.Steps) != 0 || res.Session != "" {
		t.Fatalf("result = %+v, want no envelope for a loop that never started", res)
	}
	if agent.calls != 0 {
		t.Fatalf("the agent ran %d rounds, want 0", agent.calls)
	}
}

// TestFixRoundsRefusesAWorktreeAtAnotherCommit: a worktree reset to some other
// commit is not the pull request's branch, and committing there would lose the
// commits the pull request holds when the round is published. The refusal comes
// before the loop starts, so it returns no envelope for the caller to read as a
// loop that ran.
func TestFixRoundsRefusesAWorktreeAtAnotherCommit(t *testing.T) {
	repo := initRepo(t)
	agent := fixAgent()
	deps, _, _ := testDeps(validObjects(), agent)
	wt := fixWorktree(t, repo)
	loop := fixLoop(t, wt, &fixSeams{t: t}, findingRetry, 0)
	loop.Head = testSHA

	res, err := RunFixRounds(context.Background(), deps, testConfig(t, repo), wt, loop)
	var stop *StopError
	if !errors.Is(err, ErrHeadMoved) || !errors.As(err, &stop) || stop.Reason != StopHeadMoved ||
		!strings.Contains(err.Error(), "not the pull request's head") {
		t.Fatalf("err = %v, want a worktree on another commit refused as a head-moved stop", err)
	}
	if len(res.Rounds) != 0 || len(res.Steps) != 0 || res.Session != "" || res.Ready {
		t.Fatalf("result = %+v, want no envelope for a loop that never started", res)
	}
	if agent.calls != 0 {
		t.Fatalf("the agent ran %d rounds, want 0", agent.calls)
	}
}

// TestFixRoundsStopsWhenTheWorktreeHeadCannotBeRead: a loop that cannot read the
// commit its branch is at refuses before a round, rather than reading the empty
// read as a worktree at another commit.
func TestFixRoundsStopsWhenTheWorktreeHeadCannotBeRead(t *testing.T) {
	repo := initRepo(t)
	agent := fixAgent()
	deps, _, _ := testDeps(validObjects(), agent)
	wt := fixWorktree(t, repo)
	loop := fixLoop(t, wt, &fixSeams{t: t}, findingRetry, 0)
	unreadableHead(t, wt)

	res, err := RunFixRounds(context.Background(), deps, testConfig(t, repo), wt, loop)
	if err == nil || !strings.Contains(err.Error(), "reading the worktree's head") {
		t.Fatalf("err = %v, want the unreadable head named", err)
	}
	if len(res.Rounds) != 0 || res.Session != "" {
		t.Fatalf("result = %+v, want no envelope for a loop that never started", res)
	}
	if agent.calls != 0 {
		t.Fatalf("the agent ran %d rounds, want 0", agent.calls)
	}
}

// TestFixRoundsNeedsBothOfItsSteps: a loop without a way to publish a commit or
// re-review its head would spend rounds on commits nothing reads.
func TestFixRoundsNeedsBothOfItsSteps(t *testing.T) {
	repo := initRepo(t)
	deps, _, _ := testDeps(validObjects(), fixAgent())
	wt := fixWorktree(t, repo)
	both := fixLoop(t, wt, &fixSeams{t: t}, findingRetry, 0)
	noPush, noReview := both, both
	noPush.Push, noReview.Review = nil, nil

	for name, loop := range map[string]FixRounds{"no push": noPush, "no review": noReview} {
		t.Run(name, func(t *testing.T) {
			if _, err := RunFixRounds(context.Background(), deps, testConfig(t, repo), wt, loop); err == nil {
				t.Fatal("err = nil, want the missing step refused")
			}
		})
	}
}

// TestFixRoundsDoesNothingOnACleanReview: findings are the only input, so a
// review that made none opens no round.
func TestFixRoundsDoesNothingOnACleanReview(t *testing.T) {
	repo := initRepo(t)
	agent := fixAgent()
	deps, _, _ := testDeps(validObjects(), agent)
	wt := fixWorktree(t, repo)

	res, err := RunFixRounds(context.Background(), deps, testConfig(t, repo), wt,
		fixLoop(t, wt, &fixSeams{t: t}, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	if !res.Ready || len(res.Rounds) != 0 || agent.calls != 0 {
		t.Fatalf("result = %+v with %d agent calls, want a clean review and no round", res, agent.calls)
	}
}

// TestFixRoundsStopsOnAnAgentFailure: a round the agent could not finish stops
// the loop with the agent's own classification, as a build does.
func TestFixRoundsStopsOnAnAgentFailure(t *testing.T) {
	repo := initRepo(t)
	agent := fixAgent()
	agent.err = errors.New("exit status 1")
	deps, _, _ := testDeps(validObjects(), agent)
	wt := fixWorktree(t, repo)

	_, err := RunFixRounds(context.Background(), deps, testConfig(t, repo), wt,
		fixLoop(t, wt, &fixSeams{t: t}, findingRetry, 0))
	var stop *StopError
	if !errors.As(err, &stop) || stop.Reason != StopAgentExit {
		t.Fatalf("err = %v, want an agent-exit stop", err)
	}
}

// TestFixRoundsStopsOnAWorkflowOnlyChange: a round that touches only a
// workflow file puts it back and stops the loop with workflow-change.
func TestFixRoundsStopsOnAWorkflowOnlyChange(t *testing.T) {
	repo := initRepo(t)
	agent := fixAgent()
	agent.edit = func(dir string) error {
		if err := os.MkdirAll(filepath.Join(dir, ".github", "workflows"), 0o700); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dir, ".github", "workflows", "ci.yml"), []byte("name: ci\n"), 0o600)
	}
	deps, _, _ := testDeps(validObjects(), agent)
	seams := &fixSeams{t: t, blocks: []string{""}}

	wt := fixWorktree(t, repo)
	head, err := wt.HeadCommit(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	res, err := RunFixRounds(context.Background(), deps, testConfig(t, repo), wt,
		fixLoop(t, wt, seams, findingRetry, 0))
	var stop *StopError
	if !errors.As(err, &stop) || stop.Reason != StopWorkflowChange {
		t.Fatalf("err = %v, want a workflow-change stop", err)
	}
	if len(res.Rounds) != 0 || len(seams.pushed) != 0 {
		t.Fatalf("result = %+v, pushed %q, want no round and no push", res, seams.pushed)
	}
	if got, err := wt.HeadCommit(context.Background()); err != nil || got != head {
		t.Fatalf("worktree head = %q (%v), want unchanged %q", got, err, head)
	}
	if _, err := os.Stat(filepath.Join(wt.Dir, ".github", "workflows", "ci.yml")); !os.IsNotExist(err) {
		t.Fatalf("workflow file still present: %v", err)
	}
}

// TestFixRoundsDropsAWorkflowChangeAndCommitsTheRest: a round that changes a
// workflow file and other code puts the workflow back and commits only the code.
func TestFixRoundsDropsAWorkflowChangeAndCommitsTheRest(t *testing.T) {
	repo := initRepo(t)
	agent := fixAgent()
	agent.edit = func(dir string) error {
		if err := os.MkdirAll(filepath.Join(dir, ".github", "workflows"), 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, ".github", "workflows", "ci.yml"), []byte("name: ci\n"), 0o600); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dir, fmt.Sprintf("fix%d.go", agent.calls)), []byte("package x\n"), 0o600)
	}
	deps, _, _ := testDeps(validObjects(), agent)
	seams := &fixSeams{t: t, blocks: []string{""}}

	wt := fixWorktree(t, repo)
	res, err := RunFixRounds(context.Background(), deps, testConfig(t, repo), wt,
		fixLoop(t, wt, seams, findingRetry, 0))
	if err != nil {
		t.Fatalf("err = %v, want the round's code committed", err)
	}
	if len(res.Rounds) != 1 || res.Rounds[0].Commit == "" {
		t.Fatalf("result = %+v, want one commit", res)
	}
	files := mustGit(t, repo, "show", "--name-only", "--format=", res.Rounds[0].Commit)
	if strings.Contains(files, ".github/workflows") || !strings.Contains(files, "fix1.go") {
		t.Fatalf("round commit holds %q, want only the code change", files)
	}
	if diff := mustGit(t, wt.Dir, "diff", "--name-only", "HEAD~1", "HEAD", "--", workflowsDir); diff != "" {
		t.Fatalf("round commit differs under %s: %q", workflowsDir, diff)
	}
}

// TestParseFixDeclinesRecordsEveryDecline: a line the model wrote with a plain
// hyphen or with no reason is still the owner's to read, never dropped.
func TestParseFixDeclinesRecordsEveryDecline(t *testing.T) {
	texts := []string{
		"the code is fixed",
		"```declined-findings\n\n```",
		"```declined-findings\n" + findingTimeout + " — the caller owns it\n```",
		"```declined-findings\n" + findingSwallow + " - reported upstream\n```",
		"```declined-findings\n" + findingLogLine + "\n```",
		"```declined-findings\n" + findingTimeout + " — the caller owns it\n" + findingSwallow + " — reported upstream\n```",
	}
	want := [][]DeclinedFinding{
		nil,
		nil,
		{{Finding: findingTimeout, Reason: "the caller owns it"}},
		{{Finding: findingSwallow, Reason: "reported upstream"}},
		{{Finding: findingLogLine, Reason: noDeclineReason}},
		{
			{Finding: findingTimeout, Reason: "the caller owns it"},
			{Finding: findingSwallow, Reason: "reported upstream"},
		},
	}
	for i := range texts {
		if got := parseFixDeclines(texts[i]); !slices.Equal(got, want[i]) {
			t.Errorf("declines of %q = %+v, want %+v", texts[i], got, want[i])
		}
	}
}

// TestRunFixRoundCommitsOneRoundAndReadsNoReview is AC1: one round runs the
// agent and then the local commit, returning the round's record and its commit
// with no push and no review step of its own.
func TestRunFixRoundCommitsOneRoundAndReadsNoReview(t *testing.T) {
	repo := initRepo(t)
	wt := fixWorktree(t, repo)
	agent := fixAgent()
	deps, completions, _ := testDeps(validObjects(), agent)
	head, err := wt.HeadCommit(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	sum := Summary{DurationsMS: map[string]int64{}}

	round, sha, err := RunFixRound(context.Background(), deps, testConfig(t, repo), wt, &sum, FixRound{
		Branch: fixBranch, Head: head, Session: "ses_0", Rules: "# Rules\n",
		Findings: []string{findingRetry, findingTimeout}, StartedAt: time.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if sha == "" || round.Commit != sha {
		t.Fatalf("commit %q and record commit %q, want the round's own commit on both", sha, round.Commit)
	}
	if got, err := wt.HeadCommit(context.Background()); err != nil || got != sha {
		t.Fatalf("worktree head = %q (%v), want the round's commit %q", got, err, sha)
	}
	if round.Step.Round != 1 || round.Session != "ses_1" || round.Step.Phase != PhaseFix {
		t.Fatalf("round = %+v, want agent call 1 in the session it reported", round)
	}
	if round.Reviewed || !slices.Equal(round.Findings, []string{findingRetry, findingTimeout}) {
		t.Fatalf("round = %+v, want the findings it was given and no review read", round)
	}
	if len(sum.Steps) != 1 || sum.Steps[0] != round.Step {
		t.Fatalf("steps = %+v, want the round's own call in the caller's summary", sum.Steps)
	}
	if _, ok := completions["completions/42-1-fix-1.jsonl"]; !ok {
		t.Fatalf("completions = %v, want the round's own transcript", completions)
	}
	if body := mustGit(t, wt.Dir, "log", "-1", "--format=%B", sha); !strings.Contains(body, FixRoundTrailer+"1") {
		t.Fatalf("commit body = %q, want the round's trailer", body)
	}
	if agent.calls != 1 || !slices.Equal(agent.sessions, []string{"ses_0"}) {
		t.Fatalf("%d agent calls with sessions %q, want one round resuming the caller's session", agent.calls, agent.sessions)
	}
	if !strings.Contains(agent.prompts[0], findingRetry) || !strings.Contains(agent.prompts[0], commitMessageInstruction) {
		t.Fatalf("prompt = %q, want the findings and the commit-message block", agent.prompts[0])
	}
}

// TestRunFixRoundReportsARoundThatChangedNoFile: a round whose agent edited
// nothing returns its record with no commit, and the loop publishes nothing for
// it.
func TestRunFixRoundReportsARoundThatChangedNoFile(t *testing.T) {
	repo := initRepo(t)
	wt := fixWorktree(t, repo)
	agent := &fakeAgent{events: fixEvents("")}
	deps, _, _ := testDeps(validObjects(), agent)
	head, err := wt.HeadCommit(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	sum := Summary{DurationsMS: map[string]int64{}}

	round, sha, err := RunFixRound(context.Background(), deps, testConfig(t, repo), wt, &sum, FixRound{
		Branch: fixBranch, Head: head, Findings: []string{findingRetry}, StartedAt: time.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if sha != "" || round.Commit != "" {
		t.Fatalf("commit %q and record commit %q, want none for a round that changed no file", sha, round.Commit)
	}
	if !slices.Equal(round.Findings, []string{findingRetry}) || round.Step.Round != 1 {
		t.Fatalf("round = %+v, want the findings it was given and its own call", round)
	}
	if got, err := wt.HeadCommit(context.Background()); err != nil || got != head {
		t.Fatalf("worktree head = %q (%v), want the base %q left alone", got, err, head)
	}
}

// TestRunFixRoundRefusesWhatItCannotCommitOn keeps AC1's one commit on the pull
// request's branch and head: each refusal happens before the agent spends a call.
// A branch, head or configuration refusal is a stop of its own reason.
func TestRunFixRoundRefusesWhatItCannotCommitOn(t *testing.T) {
	tests := []struct {
		name   string
		adjust func(t *testing.T, repo string, wt Worktree, r *FixRound)
		want   error
		reason StopReason
		text   string
	}{
		{
			"another branch",
			func(_ *testing.T, _ string, _ Worktree, r *FixRound) { r.Branch = "wingman/some-other-ticket" },
			ErrBranchMismatch, StopBranchMismatch, `it is on "` + fixBranch + `"`,
		},
		{
			"another head",
			func(_ *testing.T, _ string, _ Worktree, r *FixRound) { r.Head = testSHA },
			ErrHeadMoved, StopHeadMoved, "not the head",
		},
		{
			"a detached HEAD at the right commit",
			func(t *testing.T, _ string, wt Worktree, _ *FixRound) {
				mustGit(t, wt.Dir, "checkout", "-q", "--detach")
			},
			ErrHeadMoved, StopHeadMoved, "HEAD is not the branch",
		},
		{
			"a changed git configuration",
			func(t *testing.T, repo string, _ Worktree, _ *FixRound) {
				appendFile(t, filepath.Join(repo, ".git", "config"), "[core]\n\tfsmonitor = /bin/true\n")
			},
			ErrGitTampered, StopGitTampered, "",
		},
		{
			"a nested repository",
			func(t *testing.T, _ string, wt Worktree, _ *FixRound) { mustGit(t, wt.Dir, "init", "-q", "nested") },
			ErrGitTampered, StopGitTampered, "nested/",
		},
		{
			"no findings",
			func(_ *testing.T, _ string, _ Worktree, r *FixRound) { r.Findings = nil },
			nil, "", "needs the findings",
		},
		{
			"a head it cannot read",
			func(t *testing.T, _ string, wt Worktree, _ *FixRound) { unreadableHead(t, wt) },
			nil, "", "reading the worktree's head",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := initRepo(t)
			wt := fixWorktree(t, repo)
			agent := fixAgent()
			deps, _, _ := testDeps(validObjects(), agent)
			head, err := wt.HeadCommit(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			round := FixRound{Branch: fixBranch, Head: head, Findings: []string{findingRetry}, StartedAt: time.Now()}
			tt.adjust(t, repo, wt, &round)

			sum := Summary{DurationsMS: map[string]int64{}}
			_, _, err = RunFixRound(context.Background(), deps, testConfig(t, repo), wt, &sum, round)
			if err == nil || (tt.want != nil && !errors.Is(err, tt.want)) {
				t.Fatalf("err = %v, want %v", err, tt.want)
			}
			var stop *StopError
			if errors.As(err, &stop) != (tt.reason != "") || (tt.reason != "" && (stop.Outcome != OutcomeStopped || stop.Reason != tt.reason)) {
				t.Fatalf("err = %v, want a stopped/%s classification", err, tt.reason)
			}
			if !strings.Contains(err.Error(), tt.text) {
				t.Fatalf("err = %v, want it to name %q", err, tt.text)
			}
			if agent.calls != 0 || len(sum.Steps) != 0 {
				t.Fatalf("%d agent calls and %d steps, want none", agent.calls, len(sum.Steps))
			}
		})
	}
}

// TestRunFixRoundReportsAnUnverifiableWorktreeAsInfrastructure: a check that
// could not run is not read as the agent having moved HEAD.
func TestRunFixRoundReportsAnUnverifiableWorktreeAsInfrastructure(t *testing.T) {
	repo := initRepo(t)
	wt := fixWorktree(t, repo)
	deps, _, _ := testDeps(validObjects(), fixAgent())
	head, err := wt.HeadCommit(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(wt.GitDir, "index"), "garbage")
	_, _, err = RunFixRound(context.Background(), deps, testConfig(t, repo), wt, &Summary{DurationsMS: map[string]int64{}}, FixRound{
		Branch: fixBranch, Head: head, Findings: []string{findingRetry}, StartedAt: time.Now()})
	var stop *StopError
	if !errors.As(err, &stop) || stop.Outcome != OutcomeInfraFailure || stop.Reason != StopCommit {
		t.Fatalf("err = %v, want an infrastructure stop at the commit", err)
	}
}

// TestFixRoundsRefusalsOnTheEmptyBranchAreMismatches: the empty branch a zero
// worktree and a zero round both name is not a branch to commit to.
func TestFixRoundsRefusalsOnTheEmptyBranchAreMismatches(t *testing.T) {
	deps, _, _ := testDeps(validObjects(), fixAgent())
	cfg := testConfig(t, t.TempDir())

	_, _, err := RunFixRound(context.Background(), deps, cfg, Worktree{}, &Summary{}, FixRound{Findings: []string{findingRetry}})
	if !errors.Is(err, ErrBranchMismatch) {
		t.Fatalf("RunFixRound err = %v, want the empty branch refused", err)
	}
	_, err = RunFixRounds(context.Background(), deps, cfg, Worktree{}, FixRounds{Findings: findingRetry})
	if !errors.Is(err, ErrBranchMismatch) {
		t.Fatalf("RunFixRounds err = %v, want the empty branch refused", err)
	}
}

// TestRunFixRoundStopsBeforeASpentContext: a cancelled run spends no agent call,
// and the round reports the cancellation rather than a fake agent failure.
func TestRunFixRoundStopsBeforeASpentContext(t *testing.T) {
	repo := initRepo(t)
	wt := fixWorktree(t, repo)
	agent := fixAgent()
	deps, _, _ := testDeps(validObjects(), agent)
	head, err := wt.HeadCommit(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	sum := Summary{DurationsMS: map[string]int64{}}
	_, sha, err := RunFixRound(ctx, deps, testConfig(t, repo), wt, &sum, FixRound{
		Branch: fixBranch, Head: head, Findings: []string{findingRetry}, StartedAt: time.Now(),
	})
	if !errors.Is(err, context.Canceled) || sha != "" {
		t.Fatalf("err = %v with commit %q, want the cancellation and no commit", err, sha)
	}
	if agent.calls != 0 || len(sum.Steps) != 0 {
		t.Fatalf("%d agent calls and %d steps, want none", agent.calls, len(sum.Steps))
	}
}

// TestRunFixRoundReportsItsStopWithNoRound is AC1's failure half: an agent or
// commit failure carries the build's own stop and returns no round record, so a
// caller cannot publish what the round did not finish.
func TestRunFixRoundReportsItsStopWithNoRound(t *testing.T) {
	tests := []struct {
		name    string
		fail    func(t *testing.T, wt Worktree, agent *fakeAgent)
		outcome Outcome
		reason  StopReason
	}{
		{
			"the agent fails",
			func(_ *testing.T, _ Worktree, agent *fakeAgent) { agent.err = errors.New("exit status 1") },
			OutcomeAgentFailed, StopAgentExit,
		},
		{
			"the commit is refused",
			func(t *testing.T, wt Worktree, agent *fakeAgent) {
				edit := agent.edit
				agent.edit = func(dir string) error {
					if err := edit(dir); err != nil {
						return err
					}
					return os.WriteFile(filepath.Join(wt.GitDir, "index.lock"), nil, 0o600)
				}
			},
			OutcomeInfraFailure, StopCommit,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := initRepo(t)
			wt := fixWorktree(t, repo)
			agent := fixAgent()
			deps, _, _ := testDeps(validObjects(), agent)
			head, err := wt.HeadCommit(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			tt.fail(t, wt, agent)

			sum := Summary{DurationsMS: map[string]int64{}}
			round, sha, err := RunFixRound(context.Background(), deps, testConfig(t, repo), wt, &sum, FixRound{
				Branch: fixBranch, Head: head, Findings: []string{findingRetry}, StartedAt: time.Now(),
			})
			var stop *StopError
			if !errors.As(err, &stop) || stop.Outcome != tt.outcome || stop.Reason != tt.reason {
				t.Fatalf("err = %v, want a %s/%s stop", err, tt.outcome, tt.reason)
			}
			if round.Step != (Step{}) || round.Findings != nil || round.Commit != "" || sha != "" {
				t.Fatalf("round = %+v with commit %q, want no round record", round, sha)
			}
			if got, err := wt.HeadCommit(context.Background()); err != nil || got != head {
				t.Fatalf("worktree head = %q (%v), want the base %q left alone", got, err, head)
			}
		})
	}
}

// TestRunFixRoundStopsWithoutABudget: no round starts with under the review's
// room left of the loop's budget, and the caller learns no round ran.
func TestRunFixRoundStopsWithoutABudget(t *testing.T) {
	repo := initRepo(t)
	wt := fixWorktree(t, repo)
	agent := fixAgent()
	deps, _, _ := testDeps(validObjects(), agent)
	head, err := wt.HeadCommit(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	sum := Summary{DurationsMS: map[string]int64{}}

	_, _, err = RunFixRound(context.Background(), deps, testConfig(t, repo), wt, &sum, FixRound{
		Branch: fixBranch, Head: head, Findings: []string{findingRetry},
		StartedAt: time.Now().Add(-fixRoundsBudget - time.Minute),
	})
	if !errors.Is(err, ErrFixRoundsBudget) {
		t.Fatalf("err = %v, want the budget spent", err)
	}
	if agent.calls != 0 || len(sum.Steps) != 0 {
		t.Fatalf("%d agent calls and %d steps, want none", agent.calls, len(sum.Steps))
	}
}

// runOneFixRound runs one round of a fix-round test with started as the loop's
// start and now as the clock, returning the agent's call count and the error.
func runOneFixRound(t *testing.T, started time.Time, now func() time.Time) (int, error) {
	t.Helper()
	repo := initRepo(t)
	wt := fixWorktree(t, repo)
	agent := fixAgent()
	deps, _, _ := testDeps(validObjects(), agent)
	deps.Now = now
	head, err := wt.HeadCommit(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = RunFixRound(context.Background(), deps, testConfig(t, repo), wt, &Summary{DurationsMS: map[string]int64{}}, FixRound{
		Branch: fixBranch, Head: head, Findings: []string{findingRetry}, StartedAt: started,
	})
	return agent.calls, err
}

// TestRunFixRoundFailsClosedOnAStartAheadOfTheClock: a start further ahead than
// the clock skew allows would read as a budget that never runs out, so the round
// is refused as a spent budget and the agent does not run.
func TestRunFixRoundFailsClosedOnAStartAheadOfTheClock(t *testing.T) {
	now := time.Now()
	calls, err := runOneFixRound(t, now.Add(365*24*time.Hour), func() time.Time { return now })
	if !errors.Is(err, ErrFixRoundsBudget) {
		t.Fatalf("err = %v, want the budget refused", err)
	}
	if calls != 0 {
		t.Fatalf("%d agent calls, want none", calls)
	}
}

// TestRunFixRoundAllowsAStartWithinTheClockSkew: a record another machine wrote
// may run a little ahead of this clock, and its round still runs.
func TestRunFixRoundAllowsAStartWithinTheClockSkew(t *testing.T) {
	now := time.Now()
	calls, err := runOneFixRound(t, now.Add(30*time.Second), func() time.Time { return now })
	if err != nil || calls != 1 {
		t.Fatalf("err = %v with %d agent calls, want the round run once", err, calls)
	}
}

// TestRunFixRoundWithNoStartBeginsAFreshBudget pins the documented zero
// StartedAt: each such round starts its own clock at the time it runs, however
// late that is.
func TestRunFixRoundWithNoStartBeginsAFreshBudget(t *testing.T) {
	late := time.Now().Add(100 * fixRoundsBudget)
	calls, err := runOneFixRound(t, time.Time{}, func() time.Time { return late })
	if err != nil || calls != 1 {
		t.Fatalf("err = %v with %d agent calls, want the round run once", err, calls)
	}
}

// TestDecideFixRoundHoldsTheLoopsRules is AC2: the decision alone says continue,
// ready, or why the loop stops, and each case is one rule the loop applies.
func TestDecideFixRoundHoldsTheLoopsRules(t *testing.T) {
	const reason = "the caller owns the retry"
	decline := DeclinedFinding{Finding: findingRetry, Reason: reason}
	tests := []struct {
		name     string
		issued   []string
		after    []string
		declined []DeclinedFinding
		round    int
		capped   int
		want     FixRoundDecision
	}{
		{
			name:   "the re-review reports nothing",
			issued: []string{findingRetry},
			round:  1,
			capped: DefaultReviewFixRounds,
			want:   FixRoundDecision{Ready: true},
		},
		{
			name:     "only a declined finding is left",
			issued:   []string{findingRetry},
			after:    []string{findingRetry},
			declined: []DeclinedFinding{decline},
			round:    1,
			capped:   DefaultReviewFixRounds,
			want:     FixRoundDecision{Stop: FixStopDeclined, Detail: "declined: " + findingRetry + " — " + reason},
		},
		{
			name:   "the re-review adds a finding",
			issued: []string{findingRetry, findingTimeout},
			after:  []string{findingTimeout, findingSwallow},
			round:  2,
			capped: DefaultReviewFixRounds,
			want:   FixRoundDecision{Stop: FixStopNew, Detail: "round 2 added findings"},
		},
		{
			name:   "the re-review reports them unchanged",
			issued: []string{findingRetry},
			after:  []string{findingRetry},
			round:  1,
			capped: DefaultReviewFixRounds,
			want:   FixRoundDecision{Stop: FixStopUnchanged, Detail: "round 1 left the findings unchanged"},
		},
		{
			name:   "a round that resolves one with room left",
			issued: []string{findingRetry, findingTimeout},
			after:  []string{findingTimeout},
			round:  1,
			capped: DefaultReviewFixRounds,
			want:   FixRoundDecision{Continue: true},
		},
		{
			name:   "the last round of the cap with findings left",
			issued: []string{findingRetry, findingTimeout},
			after:  []string{findingTimeout},
			round:  DefaultReviewFixRounds,
			capped: DefaultReviewFixRounds,
			want:   FixRoundDecision{Stop: FixStopCap, Detail: "the cap of 3 fix round(s) was reached"},
		},
		{
			name:   "a cap above the default is the default",
			issued: []string{findingRetry, findingTimeout},
			after:  []string{findingTimeout},
			round:  DefaultReviewFixRounds,
			capped: 10,
			want:   FixRoundDecision{Stop: FixStopCap, Detail: "the cap of 3 fix round(s) was reached"},
		},
		{
			name:   "a zero cap is the default, which leaves room in round one",
			issued: []string{findingRetry, findingTimeout},
			after:  []string{findingTimeout},
			round:  1,
			capped: 0,
			want:   FixRoundDecision{Continue: true},
		},
		{
			name:   "a zero cap is the default, which ends at round three",
			issued: []string{findingRetry, findingTimeout},
			after:  []string{findingTimeout},
			round:  DefaultReviewFixRounds,
			capped: 0,
			want:   FixRoundDecision{Stop: FixStopCap, Detail: "the cap of 3 fix round(s) was reached"},
		},
		{
			name:   "the last round of a cap the caller lowered",
			issued: []string{findingRetry, findingTimeout},
			after:  []string{findingTimeout},
			round:  2,
			capped: 2,
			want:   FixRoundDecision{Stop: FixStopCap, Detail: "the cap of 2 fix round(s) was reached"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := DecideFixRound(tt.issued, tt.after, tt.declined, tt.round, tt.capped); got != tt.want {
				t.Fatalf("DecideFixRound = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestCapReviewFindingsCutsAndCounts(t *testing.T) {
	lines := make([]string, maxReviewFindings+2)
	for i := range lines {
		lines[i] = fmt.Sprintf("finding %d", i+1)
	}
	lines[0] = strings.Repeat("a", maxFindingBytes+100)
	capped, omitted, cut := CapReviewFindings(strings.Join(lines, "\n"))
	if omitted != 2 || cut != 1 {
		t.Fatalf("omitted = %d, cut = %d, want the 2 over the count and the 1 over the length", omitted, cut)
	}
	got := strings.Split(capped, "\n")
	if len(got) != maxReviewFindings {
		t.Fatalf("capped %d findings, want %d", len(got), maxReviewFindings)
	}
	if !strings.HasPrefix(got[0], "aaaa") || !strings.HasSuffix(got[0], "…") || len(got[0]) != maxFindingBytes+len("…") {
		t.Fatalf("the long finding is not kept and cut: %d bytes, %q", len(got[0]), got[0])
	}
	if got[1] != "finding 2" {
		t.Fatalf("the order is not kept: %q", got[1])
	}
}

func TestCapReviewFindingsLeavesAFittingListAlone(t *testing.T) {
	capped, omitted, cut := CapReviewFindings("a is missing\n\n  b is wrong  \n")
	if capped != "a is missing\nb is wrong" || omitted != 0 || cut != 0 {
		t.Fatalf("capped = %q, omitted = %d, cut = %d, want both findings untouched", capped, omitted, cut)
	}
}

func TestFixRoundsHandsOverARoundThatFailsAGate(t *testing.T) {
	repo := initRepo(t)
	agent := fixAgent()
	deps, _, _ := testDeps(validObjects(), agent)
	deps.Checks = func(context.Context, string, []string) (string, string, error) { return "test", "FAIL", nil }
	seams := &fixSeams{t: t}
	wt := fixWorktree(t, repo)
	res, err := RunFixRounds(context.Background(), deps, testConfig(t, repo), wt, fixLoop(t, wt, seams, findingRetry, 0))
	if err != nil {
		t.Fatal(err)
	}
	if res.Ready || res.Stop != FixStopGate || len(res.Rounds) != 1 || len(seams.pushed) != 0 || agent.calls != 1 {
		t.Fatalf("result = %+v after %d agent calls and pushes %v, want one unpushed round ending on its gate", res, agent.calls, seams.pushed)
	}
}
