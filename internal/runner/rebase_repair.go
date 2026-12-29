package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// DefaultRepairRemote and DefaultRepairBase are what a repair fetches and rebases
// onto: the pr job's checkout names its remote origin, and the branch a run
// publishes is rebased onto main.
const (
	DefaultRepairRemote = "origin"
	DefaultRepairBase   = "main"
)

// repairBundleName is the bundle a rebase-repair round writes into its output
// directory: the branch's commits replayed onto the base, named the branch, so
// the job that pushes it pushes that ref. run.yml's pr job reads it by this name.
const repairBundleName = "rebase-repair.bundle"

// rebaseRepairLimit is the repair's own budget for its agent call, measured from
// when the job starts: the fetches and the first rebase come out of it, so the
// round never ends later than this after the job began.
const rebaseRepairLimit = 8 * time.Minute

// rebaseRepairFloor is the least of the budget a round starts with: under it the
// round could not finish its conflict, so none starts.
const rebaseRepairFloor = 2 * time.Minute

// rebaseRepairGatesLimit bounds the repair gates together, after the round. A
// gate still running at it is reported failed, so the repair fails closed rather
// than running into the step's own timeout. From cold build caches, as each gate
// container's are, this repository's vet, build and tests take about 4.6 minutes
// on a laptop, so the limit leaves a slower runner nearly twice that.
const rebaseRepairGatesLimit = 9 * time.Minute

// gateRepairCheckLimit bounds one gate-repair round's checks; a test lowers it
// to exercise the gate timeout branch without waiting the full limit.
var gateRepairCheckLimit = rebaseRepairGatesLimit

// gateRepairDefaultGate is the gate name a prompt and step detail use when the
// caller gave none.
const gateRepairDefaultGate = "gate"

// rebaseRepairGenerateLimit bounds the generate command the repair runs, so a
// mixed clash's agent round, generate and gates stay inside the step's timeout.
const rebaseRepairGenerateLimit = 3 * time.Minute

// rebaseRepairTotalLimit bounds the whole repair, setup and every generate
// included, so it stops with its reason before the step's own timeout kills it.
// It holds the round's budget and the gates' limit whole.
const rebaseRepairTotalLimit = 22 * time.Minute

// gateRepairRounds is the most agent rounds a gate repair takes. Each round
// runs the checks file's format, generate and gates around one agent call.
const gateRepairRounds = 2

// rebaseRepairJobTimeout is rebase-repair.yml's repair job timeout-minutes, which
// must agree with it: the longest a round can run, so a recorded time past it
// is not the round's. The round runs after the build job, outside nfr1RunCap.
const rebaseRepairJobTimeout = 35 * time.Minute

// rebaseRepairFetchTimeout bounds the repair's two fetches. It is short next to
// the pr job's own timeout so a network fault fails the repair with its reason
// instead of the job.
const rebaseRepairFetchTimeout = 2 * time.Minute

// conflictSideLimit bounds each side of a conflicted file the round is shown;
// truncate marks the cut, so an agent never silently loses the rest of a side.
const conflictSideLimit = 8 << 10

// RebaseRepairInput is one rebase-repair job's input: the run's bundle, the
// branch it carries, and the remote base it is rebased onto. OutDir is where the
// resolved bundle is written.
type RebaseRepairInput struct {
	Bundle string
	Branch string
	RunID  string
	Remote string
	Base   string
	OutDir string
	// Gate and GateOutput switch the repair to fixing a failing gate: the gate's
	// name and the output the build left failing. Bundle is optional in that mode
	// when Branch names a local branch in the checkout.
	Gate       string
	GateOutput string
}

// RebaseRepairResult is what a repair hands back: the bundle it wrote, the
// branch's resolved head, and how many conflicted files the repair resolved.
type RebaseRepairResult struct {
	Bundle   string
	Head     string
	Resolved int
	// Rounds is how many repair rounds, each an agent call followed by its
	// format, generate and gates, a gate repair completed; zero for a rebase.
	Rounds int
}

// RebaseRepairJob runs one of the repair's two modes. In rebase mode it rebases
// the run's bundled branch onto the remote's current base and, when the rebase
// conflicts, gives the agent one bounded round to resolve the conflicted files
// from both sides, except those the checks file lists as generated when it
// carries a generate command: a clash only in generated files is settled by
// taking the base's side and running generate, and a mixed clash shows the
// agent only the others and runs generate after its round. In gate mode,
// selected by a failing gate's output, it gives the agent up to two bounded
// rounds to fix the gate, running format, generate and gates after each round.
// Either mode writes the resolved commits as the repair bundle into in.OutDir
// only when the gates pass on the worktree: the checks file's gates and
// services, read from the trusted base commit (the branch's merge base in gate
// mode), or the fixed Go repair gates when the base carries none.
//
// The identity, the ticket, the model and the branch name are checked before
// the branch is fetched or any agent runs; the gate seam is required by the
// checks file the base carries, or by the fixed gates when it carries none. The
// worktree is removed however the job ends, so a failed repair leaves the
// checkout as it found it. A rebase conflict the round resolves but the rebase
// then meets again on a later commit is left to the owner unless the later
// conflict is generated-only: one agent round is all rebase mode runs.
func RebaseRepairJob(ctx context.Context, d BuildDeps, c BuildConfig, in RebaseRepairInput) (RebaseRepairResult, error) {
	return rebaseRepairWithin(ctx, d, c, in, rebaseRepairTotalLimit)
}

// rebaseRepairWithin is RebaseRepairJob under limit: a repair that fails once
// limit has passed says so ahead of whatever the cut-off step reported.
func rebaseRepairWithin(ctx context.Context, d BuildDeps, c BuildConfig, in RebaseRepairInput, limit time.Duration) (RebaseRepairResult, error) {
	spent := fmt.Errorf("the repair ran past its %s limit", limit)
	tctx, cancel := context.WithTimeoutCause(ctx, limit, spent)
	defer cancel()
	res, err := repairRebaseWithLimit(tctx, d, c, in, limit)
	if err != nil && errors.Is(context.Cause(tctx), spent) {
		if in.GateOutput != "" || in.Gate != "" {
			return RebaseRepairResult{}, gateRepairf("%w: %w", spent, err)
		}
		return RebaseRepairResult{}, rebaseConflictf("%w: %w", spent, err)
	}
	return res, err
}

// repairRebaseWithLimit is the repair itself, stopped when ctx ends, and
// knowing the total limit that bounds it.
func repairRebaseWithLimit(ctx context.Context, d BuildDeps, c BuildConfig, in RebaseRepairInput, limit time.Duration) (RebaseRepairResult, error) {
	if err := ModelJobIdentity(c.Identity); err != nil {
		return RebaseRepairResult{}, err
	}
	if in.OutDir == "" {
		return RebaseRepairResult{}, errors.New("a rebase repair needs a directory to write its bundle to")
	}
	gateRepair := in.GateOutput != "" || in.Gate != ""
	if gateRepair && in.GateOutput == "" {
		return RebaseRepairResult{}, errors.New("a gate repair needs the failing gate's output")
	}
	if in.Bundle == "" && !gateRepair {
		return RebaseRepairResult{}, errors.New("a rebase repair needs the run's bundle")
	}
	failf := rebaseConflictf
	if gateRepair {
		failf = gateRepairf
	}
	if err := c.Ticket.Validate(); err != nil {
		return RebaseRepairResult{}, stopWith(OutcomeStopped, StopTicketMissing, err)
	}
	if !ValidModel(c.Model) {
		return RebaseRepairResult{}, stopWith(OutcomeStopped, StopModelInvalid, errors.New("model is not provider/model"))
	}
	if g, ok := d.Agent.(modelGate); ok {
		if err := gateAgentModel(g, c.Model); err != nil {
			return RebaseRepairResult{}, err
		}
	}
	if !ValidBranch(in.RunID, in.Branch) {
		return RebaseRepairResult{}, fmt.Errorf("%w: %q", errBranchNotOurs, truncate(in.Branch, logErrorLimit))
	}
	if in.Remote == "" {
		in.Remote = DefaultRepairRemote
	}
	if in.Base == "" {
		in.Base = DefaultRepairBase
	}
	started := d.Now()
	if err := os.MkdirAll(in.OutDir, 0o700); err != nil {
		return RebaseRepairResult{}, fmt.Errorf("creating %s: %w", in.OutDir, err)
	}
	bundle := filepath.Join(in.OutDir, repairBundleName)
	// A bundle an earlier run left would be pushed as this round's.
	if err := os.Remove(bundle); err != nil && !errors.Is(err, os.ErrNotExist) {
		return RebaseRepairResult{}, fmt.Errorf("removing a stale bundle: %w", err)
	}

	base, head, err := fetchRepairRefs(ctx, c.Repo, in)
	if err != nil {
		return RebaseRepairResult{}, failf("%s", err.Error())
	}
	mergeBase := ""
	checksRev := base
	if gateRepair {
		mergeBase, err = mergeBaseCommit(ctx, c.Repo, base, head)
		if err != nil {
			return RebaseRepairResult{}, failf("finding the branch's starting commit: %w", err)
		}
		checksRev = mergeBase
	}
	// The checks file always comes from the trusted base commit — the base a
	// rebase runs onto, or the branch's merge base in gate mode — never from the
	// branch or a preset BuildDeps.ChecksConfig, so a branch cannot replace the
	// gates it is checked by.
	cfg, err := loadChecksConfig(ctx, c.Repo, checksRev)
	if err != nil {
		if errors.Is(err, ErrChecksConfigInvalid) {
			if d.Logger != nil {
				d.Logger.Error("checks-config-invalid", "err", truncate(err.Error(), logErrorLimit))
			}
			return RebaseRepairResult{}, stopWith(OutcomeStopped, StopChecksConfigInvalid, err)
		}
		if d.Logger != nil {
			d.Logger.Warn("repairChecksConfigUnread", "err", err.Error())
		}
		return RebaseRepairResult{}, failf("reading the base commit's checks file: %w", err)
	}
	if cfg != nil {
		if d.Checks == nil {
			return RebaseRepairResult{}, failf("the checks file names gates, but no checks runner is configured")
		}
	} else if d.RepairGates == nil {
		return RebaseRepairResult{}, failf("no repair gates are configured, so a resolution could not be verified")
	}
	d.ChecksConfig = cfg
	if needsPostgres(cfg) {
		if err := pullPostgres(ctx, d.postgres.withDefaults()); err != nil {
			return RebaseRepairResult{}, stopWith(OutcomeInfraFailure, StopChecksRun, err)
		}
	}
	if cfg != nil && cfg.Setup != nil {
		start := d.Now()
		remove, err := runSetup(ctx, d, checksRev, *cfg.Setup)
		if err != nil {
			return RebaseRepairResult{}, failf("%w", err)
		}
		started = started.Add(d.Now().Sub(start))
		// runSetup returns a non-nil remover whenever it returns a nil error.
		defer func() {
			if err := remove(); err != nil && d.Logger != nil {
				d.Logger.Warn("setupFolderNotRemoved", "err", truncate(err.Error(), logErrorLimit))
			}
		}()
	}
	dir := filepath.Join(c.TempDir, "rebase-wt")
	// The head is the one this job resolved from the ref it just fetched, so a
	// checkout failure is the worktree's, never a stale head.
	wt, err := CheckoutWorktree(ctx, c.Repo, dir, in.Branch, head)
	if err != nil {
		return RebaseRepairResult{}, failf("cutting the branch's worktree: %w", err)
	}
	defer func() {
		if err := removeWorktree(context.WithoutCancel(ctx), c.Repo, dir); err != nil {
			d.Logger.Warn("rebaseWorktreeNotRemoved", "err", err.Error())
		}
	}()
	if gateRepair {
		res, err := repairGateBranch(ctx, d, c, in, wt, mergeBase, head, started, bundle, limit)
		if err != nil {
			return RebaseRepairResult{}, failf("%w", err)
		}
		return res, nil
	}
	resolved, err := rebaseOnto(ctx, d, c, wt, base, started)
	if err != nil {
		return RebaseRepairResult{}, rebaseConflictf("%w", err)
	}
	// The branch now sits on base, so the checks, the secret scan and the bundle
	// measure from it rather than from the commit the worktree was cut at.
	wt.Base = base
	same, err := wt.sameTree(ctx, base, "HEAD")
	if err != nil {
		return RebaseRepairResult{}, rebaseConflictf("comparing the replayed branch with the base: %w", err)
	}
	if same {
		return RebaseRepairResult{}, rebaseConflictf("the branch changes nothing once replayed onto the base")
	}
	if err := wt.Verify(ctx); err != nil {
		return RebaseRepairResult{}, rebaseConflictf("verifying the worktree: %w", err)
	}
	for _, secret := range c.Secrets {
		// A secret the scan finds is ErrSecretInBranch, which says so in the
		// detail; a scan that cannot run is the same stopped run either way.
		if err := wt.CheckSecret(ctx, secret); err != nil {
			return RebaseRepairResult{}, rebaseConflictf("checking the resolved commits for a secret: %w", err)
		}
	}
	if err := repairGatesWithin(ctx, d, wt.Dir, rebaseRepairGatesLimit); err != nil {
		return RebaseRepairResult{}, err
	}
	head, err = wt.HeadCommit(ctx)
	if err != nil {
		return RebaseRepairResult{}, rebaseConflictf("reading the resolved head: %w", err)
	}
	if err := wt.Bundle(ctx, bundle, in.Branch); err != nil {
		return RebaseRepairResult{}, rebaseConflictf("bundling the resolved commits: %w", err)
	}
	return RebaseRepairResult{Bundle: bundle, Head: head, Resolved: resolved}, nil
}

// repairGateBranch is the repair's gate mode: given the branch and the output
// of a failing gate, it gives the agent up to gateRepairRounds rounds, running
// the checks file's format, generate and gates after each, and writes the
// branch's bundle only when every gate passes. A result that changes a file the
// build did not, a protected path or the checks file is refused before any
// bundle is written.
func repairGateBranch(ctx context.Context, d BuildDeps, c BuildConfig, in RebaseRepairInput, wt Worktree,
	mergeBase, head string, started time.Time, bundle string, limit time.Duration) (RebaseRepairResult, error) {
	gateName := in.Gate
	if gateName == "" {
		gateName = gateRepairDefaultGate
	}
	buildChanged, err := changedPathsBetween(ctx, wt, mergeBase, head)
	if err != nil {
		return RebaseRepairResult{}, fmt.Errorf("reading the build's changed files: %w", err)
	}
	wt.Base = mergeBase

	_, rules, _, err := fetchRules(ctx, d, c)
	if err != nil {
		return RebaseRepairResult{}, err
	}
	if d.AgentProbe != nil {
		if err := d.AgentProbe(ctx, wt.Dir); err != nil {
			return RebaseRepairResult{}, stopWith(OutcomeInfraFailure, StopAgentContainer, err)
		}
	}
	sum := Summary{DurationsMS: map[string]int64{}, StartedAt: d.Now()}
	order := buildOrder(c)
	gateOutput := in.GateOutput
	session, rounds, agentRound := "", 0, 0
	for round := 1; round <= gateRepairRounds; round++ {
		now := d.Now()
		remaining := limit - now.Sub(started)
		if remaining < rebaseRepairFloor {
			return RebaseRepairResult{}, gateRepairTimeLimit(limit, rounds)
		}
		roundCap := min(rebaseRepairLimit, remaining)
		timeout, ok := roundTimeout(c.AgentTimeout, now, now, roundCap, rebaseRepairFloor)
		if !ok {
			return RebaseRepairResult{}, gateRepairTimeLimit(limit, rounds)
		}
		agentRound++
		call := agentCall{Phase: PhaseRebase, Round: agentRound, Model: order[0], Session: session, Rules: rules,
			Detail: truncate(gateName, stopDetailLimit), Timeout: timeout}
		_, sess, gotRound, err := runAgentInOrder(ctx, d, c, call, order, d.Agent, wt.Dir,
			gateRepairPrompt(gateName, gateOutput, buildChanged), &sum, now, roundCap, rebaseRepairFloor)
		session = sess
		agentRound = max(agentRound, gotRound)
		if err != nil {
			if ctx.Err() != nil || limit-d.Now().Sub(started) <= 0 {
				return RebaseRepairResult{}, gateRepairTimeLimit(limit, rounds)
			}
			if isAgentTimeout(err) {
				return RebaseRepairResult{}, gateRepairRoundTimeLimit(timeout, rounds)
			}
			return RebaseRepairResult{}, err
		}
		rounds = round
		if err := verifyGateRepairHead(ctx, wt, head); err != nil {
			return RebaseRepairResult{}, err
		}
		if err := verifyGateRepairResult(ctx, d, wt, head, buildChanged); err != nil {
			return RebaseRepairResult{}, err
		}

		gateLimit := gateRepairCheckLimit
		gctx, cancel := context.WithTimeoutCause(ctx, gateLimit,
			fmt.Errorf("the repair gates ran past their %s limit", gateLimit))
		gate, output, gerr := runGateRepairGates(gctx, d, wt, buildChanged)
		gctxErr, gcause := gctx.Err(), context.Cause(gctx)
		cancel()
		if ctx.Err() != nil {
			return RebaseRepairResult{}, gateRepairTimeLimit(limit, rounds)
		}
		if gerr != nil {
			if gctxErr != nil && gcause != nil {
				gerr = fmt.Errorf("%w: %w", gcause, gerr)
			}
			return RebaseRepairResult{}, fmt.Errorf("running the repair gates: %w", gerr)
		}
		if gctxErr != nil && gate == "" {
			if gcause == nil {
				gcause = gctxErr
			}
			return RebaseRepairResult{}, fmt.Errorf("running the repair gates: %w", gcause)
		}
		if err := verifyGateRepairResult(ctx, d, wt, head, buildChanged); err != nil {
			return RebaseRepairResult{}, err
		}
		if gate != "" {
			if round >= gateRepairRounds {
				return RebaseRepairResult{}, fmt.Errorf("the repair stopped at its round limit of %d rounds with the %s gate still failing:\n%s",
					gateRepairRounds, gate, truncate(output, checkFeedbackLimit))
			}
			gateOutput = output
			gateName = gate
			continue
		}
		dirty, err := wt.Dirty(ctx)
		if err != nil {
			return RebaseRepairResult{}, fmt.Errorf("reading the worktree's status: %s", detail(err))
		}
		if dirty {
			if _, err := wt.Commit(ctx, "fix: repair the failing gate"); err != nil && !errors.Is(err, errNothingStaged) {
				return RebaseRepairResult{}, fmt.Errorf("committing the repair: %w", err)
			}
		}
		for _, secret := range c.Secrets {
			if err := wt.CheckSecret(ctx, secret); err != nil {
				return RebaseRepairResult{}, fmt.Errorf("checking the repaired commits for a secret: %w", err)
			}
		}
		newHead, err := wt.HeadCommit(ctx)
		if err != nil {
			return RebaseRepairResult{}, fmt.Errorf("reading the repaired head: %w", err)
		}
		if err := wt.Bundle(ctx, bundle, in.Branch); err != nil {
			return RebaseRepairResult{}, fmt.Errorf("bundling the repaired commits: %w", err)
		}
		return RebaseRepairResult{Bundle: bundle, Head: newHead, Rounds: rounds}, nil
	}
	return RebaseRepairResult{}, fmt.Errorf("the repair stopped at its round limit of %d rounds", gateRepairRounds)
}

// gateRepairTimeLimit is the stop for a gate repair that ran out of its total
// time limit, naming the limit and the completed rounds.
func gateRepairTimeLimit(limit time.Duration, rounds int) error {
	return fmt.Errorf("the repair stopped at its %s time limit after %d round(s)", limit, rounds)
}

// gateRepairRoundTimeLimit is the stop for a gate repair whose agent round hit
// its own per-round deadline while the total repair limit still had time.
func gateRepairRoundTimeLimit(limit time.Duration, rounds int) error {
	return fmt.Errorf("the repair stopped at its round time limit of %s after %d round(s)", limit, rounds)
}

// isAgentTimeout reports whether err is an agent call stopped by its own
// deadline.
func isAgentTimeout(err error) bool {
	var stopped *StopError
	return errors.As(err, &stopped) && stopped.Reason == StopAgentTimeout
}

// mergeBaseCommit resolves the merge base of two commits in repo.
func mergeBaseCommit(ctx context.Context, repo, a, b string) (string, error) {
	bin, err := exec.LookPath("git")
	if err != nil {
		return "", fmt.Errorf("finding git: %w", err)
	}
	out, err := runGit(ctx, bin, repo, nil, "merge-base", a, b)
	if err != nil {
		return "", err
	}
	mb := strings.TrimSpace(string(out))
	if mb == "" {
		return "", fmt.Errorf("no merge base between %s and %s", a, b)
	}
	return mb, nil
}

// changedPathsBetween is every path differing between two commits, sorted.
func changedPathsBetween(ctx context.Context, wt Worktree, from, to string) ([]string, error) {
	out, err := wt.git(ctx, "diff", "--name-only", "--no-renames", "-z", ignoreDirtySubmodules, from, to)
	if err != nil {
		return nil, err
	}
	paths := splitNUL(out)
	slices.Sort(paths)
	return slices.Compact(paths), nil
}

// changedSince is every path differing from rev in the worktree, committed or
// not, including untracked files, sorted.
func (w Worktree) changedSince(ctx context.Context, rev string) ([]string, error) {
	if err := w.refuseNested(ctx); err != nil {
		return nil, err
	}
	diff, err := w.git(ctx, "diff", "--name-only", "--no-renames", "-z", ignoreDirtySubmodules, rev)
	if err != nil {
		return nil, err
	}
	untracked, err := w.git(ctx, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return nil, err
	}
	all := append(splitNUL(diff), splitNUL(untracked)...)
	slices.Sort(all)
	return slices.Compact(all), nil
}

// verifyGateRepairHead refuses an agent round that committed or moved the
// branch's head, since the repair stages and commits its own result.
func verifyGateRepairHead(ctx context.Context, wt Worktree, want string) error {
	if err := wt.Verify(ctx); err != nil {
		return fmt.Errorf("verifying the worktree: %w", err)
	}
	got, err := wt.HeadCommit(ctx)
	if err != nil {
		return fmt.Errorf("reading the branch head: %w", err)
	}
	if got != want {
		return fmt.Errorf("the round moved the branch head from %s to %s", want, got)
	}
	return nil
}

// verifyGateRepairResult refuses a repair result that changes a file the build
// did not, a protected path or the checks file. It judges the repair's own
// changes against the branch's original head, not the build's existing diff:
// the build's own changes are already judged before the pull request opens.
func verifyGateRepairResult(ctx context.Context, d BuildDeps, wt Worktree, originalHead string, buildChanged []string) error {
	changed, err := wt.changedSince(ctx, originalHead)
	if err != nil {
		return fmt.Errorf("reading the repaired files: %w", err)
	}
	if ChangesChecksConfig(changed) {
		return errors.New("the repair changes " + ChecksConfigPath)
	}
	if paths := d.ChecksConfig.ProtectedChanged(changed); len(paths) > 0 {
		return fmt.Errorf("the repair changes protected paths: %q", paths)
	}
	allowed := make(map[string]bool, len(buildChanged))
	for _, p := range buildChanged {
		allowed[p] = true
	}
	var outside []string
	for _, p := range changed {
		if !allowed[p] {
			outside = append(outside, p)
		}
	}
	if len(outside) > 0 {
		return fmt.Errorf("the repair changes files the build did not: %q", outside)
	}
	return nil
}

// runGateRepairGates runs one round of the repair's checks: the checks file's
// format, generate and gates when the starting commit carries one, or the fixed
// Go repair gates when it carries none.
func runGateRepairGates(ctx context.Context, d BuildDeps, wt Worktree, changed []string) (string, string, error) {
	if d.ChecksConfig != nil {
		return generatedChecks(withChecksConfig(ctx, d.ChecksConfig), d, wt, changed)
	}
	return d.RepairGates(ctx, wt.Dir)
}

// gateRepairPrompt is what a gate-repair round receives: the failing gate's
// output and the rule that the round may change only files the build changed.
func gateRepairPrompt(gate, output string, buildChanged []string) string {
	files := "none"
	if len(buildChanged) > 0 {
		files = strings.Join(buildChanged, ", ")
	}
	text := truncate(output, checkFeedbackLimit)
	fence := codeFence(text)
	return fmt.Sprintf("The build ended with the `%s` check failing. Fix the failure shown below. "+
		"Edit only files the build changed (%s) and run no git command.\n\n%s", gate, files, fenced(fence, text))
}

// repairGatesWithin runs the repair gates under limit, naming the limit when
// it runs out and naming a failing gate and its output.
func repairGatesWithin(ctx context.Context, d BuildDeps, dir string, limit time.Duration) error {
	gctx, cancel := context.WithTimeoutCause(ctx, limit,
		fmt.Errorf("the repair gates ran past their %s limit", limit))
	defer cancel()
	gate, output, err := runRepairGates(gctx, d, dir)
	if err != nil {
		return rebaseConflictf("running the repair gates: %w", checkGatesStopCause(gctx, err))
	}
	if gate != "" {
		if cause := context.Cause(gctx); gctx.Err() != nil && cause != nil &&
			!strings.Contains(output, cause.Error()) {
			output = cause.Error() + "\n" + output
		}
		return rebaseConflictf("the %s gate failed on the resolved branch:\n%s", gate, truncate(output, checkFeedbackLimit))
	}
	if gctx.Err() != nil {
		return rebaseConflictf("running the repair gates: %w", checkGatesStopCause(gctx, gctx.Err()))
	}
	return nil
}

// runRepairGates runs the gates a resolved rebase must pass: a checks file's
// gates and services through the checks runner, or the fixed Go repair gates
// when the base carries no checks file.
func runRepairGates(ctx context.Context, d BuildDeps, dir string) (string, string, error) {
	if d.ChecksConfig != nil {
		return d.Checks(withChecksConfig(ctx, d.ChecksConfig), dir, nil)
	}
	return d.RepairGates(ctx, dir)
}

// rebaseConflictf is a repair failure as the stop the run already carries: the
// run stopped on rebase-conflict before the repair began, and a repair that
// cannot finish leaves that reason, so the run is still the owner's to rebase by
// hand or requeue.
func rebaseConflictf(format string, args ...any) error {
	return stopWith(OutcomeStopped, StopRebaseConflict, fmt.Errorf(format, args...))
}

// gateRepairf is a gate-mode repair failure, kept distinct from a rebase
// conflict so the run names the mode that failed.
func gateRepairf(format string, args ...any) error {
	return stopWith(OutcomeStopped, StopGateRepair, fmt.Errorf(format, args...))
}

// rebaseRepairTimeout is the repair round's own deadline: the smaller of the
// agent's configured timeout and what rebaseRepairLimit leaves from the job's
// start, and whether a round may start at all — under rebaseRepairFloor left, it
// could not finish its conflict, so none starts.
func rebaseRepairTimeout(configured time.Duration, started, now time.Time) (time.Duration, bool) {
	return roundTimeout(configured, started, now, rebaseRepairLimit, rebaseRepairFloor)
}

// fetchRepairRefs fetches the run's bundle and the remote's base into repo, and
// returns the base's commit and the branch's head. The bundle and the branch name
// both come from the model job, which is untrusted, and the remote may be a
// bundle another job uploaded, so both fetches check objects as they arrive. With
// no bundle, gate mode reads the branch ref from the job's own checkout, whose
// objects the trusted checkout wrote rather than a model-job artifact. The branch
// was checked against the run before this runs.
func fetchRepairRefs(ctx context.Context, repo string, in RebaseRepairInput) (base, head string, err error) {
	bin, err := exec.LookPath("git")
	if err != nil {
		return "", "", fmt.Errorf("finding git: %w", err)
	}
	fetchCtx, cancel := context.WithTimeout(ctx, rebaseRepairFetchTimeout)
	defer cancel()
	ref := "refs/heads/" + in.Branch
	if in.Bundle != "" {
		if _, err := runGit(fetchCtx, bin, repo, nil, "-c", "transfer.fsckObjects=true", "fetch", in.Bundle, ref+":"+ref); err != nil {
			return "", "", fmt.Errorf("fetching the run's bundle: %s", detail(err))
		}
	} else if _, err := runGit(fetchCtx, bin, repo, nil, "rev-parse", "--verify", "--quiet", ref); err != nil {
		return "", "", fmt.Errorf("reading the branch's local ref: %s", detail(err))
	}
	if _, err := runGit(fetchCtx, bin, repo, nil, "-c", "transfer.fsckObjects=true", "fetch", "--quiet", in.Remote, in.Base); err != nil {
		return "", "", fmt.Errorf("fetching %s %s: %s", in.Remote, in.Base, detail(err))
	}
	return resolveFetchedRefs(fetchCtx, bin, repo, "FETCH_HEAD", ref)
}

// resolveFetchedRefs is the commits the two refs a successful fetch wrote now
// hold. A ref a fetch did not write is that fetch failing, so both are read in one
// call, which git answers with one commit per ref, and its failure is reported as
// the fetch's own.
func resolveFetchedRefs(ctx context.Context, bin, repo, baseRef, ref string) (base, head string, err error) {
	out, err := runGit(ctx, bin, repo, nil, "rev-parse", baseRef, ref)
	if err != nil {
		return "", "", fmt.Errorf("fetching %s: %s", ref, detail(err))
	}
	shas := strings.Fields(string(out))
	if len(shas) != 2 {
		return "", "", fmt.Errorf("fetching %s: git printed %d commits, want %s and %s", ref, len(shas), baseRef, ref)
	}
	return shas[0], shas[1], nil
}

// removeWorktree drops the repair's worktree from repo, so a failed repair leaves
// the checkout as it found it.
func removeWorktree(ctx context.Context, repo, dir string) error {
	bin, err := exec.LookPath("git")
	if err != nil {
		return fmt.Errorf("finding git: %w", err)
	}
	if _, err := runGit(ctx, bin, repo, nil, "worktree", "remove", "--force", dir); err != nil {
		return fmt.Errorf("removing %s: %s", dir, detail(err))
	}
	return nil
}

// rebaseOnto replays wt's branch onto base and, when the rebase stops on a
// conflict, gives the agent its one round to resolve the conflicted files, then
// continues the rebase to its end. It returns how many files the round resolved,
// zero when the branch needed none.
//
// A rebase that fails without unmerged paths is git's own failure rather than a
// conflict, and is reported as such. A rebase still in progress is aborted on
// every path that leaves it unfinished, so nothing downstream reads a half-applied
// rebase.
func rebaseOnto(ctx context.Context, d BuildDeps, c BuildConfig, wt Worktree, base string, started time.Time) (int, error) {
	// runGit already supplies the run's committer identity; the editor setting
	// is what keeps `rebase --continue` off an interactive editor. The status its
	// commit would put in the message runs git inside submodules.
	editor := []string{"-c", "core.editor=true", "-c", "commit.status=false"}
	// A repository main added since the branch was cut is not the agent's.
	wt.Base = base
	done := false
	defer func() {
		if !done {
			_, _ = wt.git(context.WithoutCancel(ctx), "rebase", "--abort")
		}
	}()
	_, err := wt.git(ctx, append(slices.Clone(editor), "rebase", base)...)
	if err == nil {
		done = true
		return 0, nil
	}
	conflicts, cerr := readConflicts(ctx, wt)
	if cerr != nil {
		return 0, fmt.Errorf("reading the conflicted files: %w", cerr)
	}
	if len(conflicts) == 0 {
		return 0, fmt.Errorf("the rebase failed without a conflict: %s", detail(err))
	}
	if err := resolveConflicts(ctx, d, c, wt, conflicts, editor, started); err != nil {
		return 0, err
	}
	done = true
	return len(conflicts), nil
}

// resolveConflicts settles the conflicted files and continues the rebase to its
// end. A conflict only in files the checks file lists as generated is settled
// without an agent: main's version is taken and the checks file's generate
// command rewrites it. A conflict with both generated and other files shows the
// agent only the others, then runs generate after its round. Every conflicted
// path the agent resolved is checked for a conflict marker and staged, and the
// rebase is continued leaving nothing uncommitted. A rebase that stops on another
// commit's non-generated conflict after this round is left for the owner, since
// one agent round is all the job runs; a later generated-only conflict is
// settled the same way without an agent. Once the rebase ends, generate runs
// again if commits were replayed over what it last wrote.
func resolveConflicts(ctx context.Context, d BuildDeps, c BuildConfig, wt Worktree, conflicts []rebaseConflict, editor []string, started time.Time) error {
	generated, others := splitGeneratedConflicts(d.ChecksConfig, conflicts)
	agentRound := false
	gen := repairGenerator{d: d}
	for {
		if len(generated) > 0 {
			if err := takeBaseVersion(ctx, wt, conflictPaths(generated)); err != nil {
				return err
			}
		}
		if len(others) > 0 {
			if agentRound {
				return fmt.Errorf("the rebase conflicted again after the round resolved %d file(s)", len(conflicts))
			}
			if err := resolveAgentConflicts(ctx, d, c, wt, others, started); err != nil {
				return err
			}
			agentRound = true
		}
		if len(generated) > 0 {
			if err := gen.run(ctx, wt); err != nil {
				return err
			}
		}
		if _, err := wt.git(ctx, append(slices.Clone(editor), "rebase", "--continue")...); err != nil {
			again, cerr := readConflicts(ctx, wt)
			if cerr != nil {
				return fmt.Errorf("reading the conflicted files: %w", cerr)
			}
			if len(again) == 0 {
				return fmt.Errorf("continuing the rebase: %s", detail(err))
			}
			nextGenerated, nextOthers := splitGeneratedConflicts(d.ChecksConfig, again)
			if agentRound && len(nextOthers) > 0 {
				return fmt.Errorf("the rebase conflicted again after the round resolved %d file(s)", len(conflicts))
			}
			generated, others = nextGenerated, nextOthers
			continue
		}
		break
	}
	// The gates run on the worktree and the bundle carries only the commits, so a
	// change the round left uncommitted would pass the gates without reaching the
	// bundle they vouch for.
	dirty, err := wt.Dirty(ctx)
	if err != nil {
		return fmt.Errorf("reading the worktree's status: %s", detail(err))
	}
	if dirty {
		return errors.New("the round left changes outside the conflicted files, so the gates would not test what is bundled")
	}
	return gen.finish(ctx, wt, editor)
}

// resolveAgentConflicts runs the agent's one bounded round for the conflicted
// files it must resolve, checks them for conflict markers and stages them.
func resolveAgentConflicts(ctx context.Context, d BuildDeps, c BuildConfig, wt Worktree, conflicts []rebaseConflict, started time.Time) error {
	now := d.Now()
	timeout, ok := rebaseRepairTimeout(c.AgentTimeout, started, now)
	if !ok {
		return errors.New("the run has too little time left for a repair round")
	}
	_, rules, _, err := fetchRules(ctx, d, c)
	if err != nil {
		return err
	}
	if d.AgentProbe != nil {
		if err := d.AgentProbe(ctx, wt.Dir); err != nil {
			return stopWith(OutcomeInfraFailure, StopAgentContainer, err)
		}
	}
	sum := Summary{DurationsMS: map[string]int64{}, StartedAt: now}
	order := buildOrder(c)
	call := agentCall{Phase: PhaseRebase, Round: 1, Model: order[0], Rules: rules,
		Detail: truncate(conflictPathsText(conflicts), stopDetailLimit), Timeout: timeout}
	if _, _, _, err := runAgentInOrder(ctx, d, c, call, order, d.Agent, wt.Dir, rebaseRepairPrompt(conflicts), &sum,
		now, timeout, rebaseRepairFloor); err != nil {
		return err
	}
	paths := conflictPaths(conflicts)
	if err := conflictMarkersLeft(wt.Dir, paths); err != nil {
		return err
	}
	if err := wt.refuseNested(ctx); err != nil {
		return err
	}
	if err := wt.stage(ctx, paths); err != nil {
		return fmt.Errorf("staging the resolved files: %s", detail(err))
	}
	return nil
}

// splitGeneratedConflicts separates the conflicted paths the checks file's
// generated list matches from the rest, when it carries a generate command. A
// generated list without a generate command cannot regenerate the branch's
// output, so those files are left for the agent like any other conflict.
func splitGeneratedConflicts(cfg *ChecksConfig, conflicts []rebaseConflict) (generated, other []rebaseConflict) {
	if cfg == nil || cfg.Generate == nil {
		return nil, conflicts
	}
	for _, cf := range conflicts {
		if cfg.isGenerated(cf.Path) {
			generated = append(generated, cf)
		} else {
			other = append(other, cf)
		}
	}
	return generated, other
}

// takeBaseVersion settles each path with the base's side of the conflict and
// stages the result: the base's file when it has one, or its deletion when the
// base removed the file.
func takeBaseVersion(ctx context.Context, wt Worktree, paths []string) error {
	out, err := wt.git(ctx, "ls-files", "--unmerged", "-z")
	if err != nil {
		return fmt.Errorf("listing the unmerged paths: %w", err)
	}
	stages, err := mergedStages(out)
	if err != nil {
		return err
	}
	var keep []string
	for _, p := range paths {
		if stages[p][2] != "" {
			if _, err := wt.git(ctx, "--literal-pathspecs", "checkout", "--ours", "--", p); err != nil {
				return fmt.Errorf("taking the base's version of %s: %s", p, detail(err))
			}
			keep = append(keep, p)
			continue
		}
		if _, err := wt.git(ctx, "--literal-pathspecs", "rm", "--force", "--ignore-unmatch", "--", p); err != nil {
			return fmt.Errorf("taking the base's deletion of %s: %s", p, detail(err))
		}
	}
	if len(keep) > 0 {
		if err := wt.stage(ctx, keep); err != nil {
			return fmt.Errorf("staging the generated files: %s", detail(err))
		}
	}
	return nil
}

// repairGenerator runs the checks file's generate command for one repair.
type repairGenerator struct {
	d BuildDeps
	// tree is the index the last generate left; empty when none ran.
	tree string
}

// run runs generate over the worktree and stages what it changed in the
// generated files.
func (g *repairGenerator) run(ctx context.Context, wt Worktree) error {
	cfg := g.d.ChecksConfig
	if g.d.Checks == nil {
		return errors.New("the checks file has a generate command, but no checks runner is configured")
	}
	gctx, cancel := context.WithTimeout(ctx, rebaseRepairGenerateLimit)
	defer cancel()
	gate, output, err := runGenerateCompare(gctx, g.d.Checks, cfg, cfg, wt, true)
	if err != nil {
		return fmt.Errorf("running the generate command: %w", err)
	}
	if gate != "" {
		return fmt.Errorf("the %s gate failed on the resolved branch:\n%s", gate, truncate(output, checkFeedbackLimit))
	}
	paths, err := wt.uncommitted(ctx)
	if err != nil {
		return fmt.Errorf("reading what generate changed: %s", detail(err))
	}
	changed := slices.DeleteFunc(paths, func(p string) bool { return !cfg.isGenerated(p) })
	if len(changed) > 0 {
		if err := wt.stage(ctx, changed); err != nil {
			return fmt.Errorf("staging the generated files: %s", detail(err))
		}
	}
	tree, err := wt.git(ctx, "write-tree")
	if err != nil {
		return fmt.Errorf("reading the generated tree: %s", detail(err))
	}
	g.tree = strings.TrimSpace(string(tree))
	return nil
}

// finish runs generate over the rebased branch when a commit was replayed over
// what it last wrote, and amends the last commit with what it changed. A
// rebase that dropped every commit left the tree generate last wrote, so the
// base's own commit is never amended.
func (g *repairGenerator) finish(ctx context.Context, wt Worktree, editor []string) error {
	if g.tree == "" {
		return nil
	}
	if same, err := wt.sameTree(ctx, "HEAD", g.tree); err != nil || same {
		return err
	}
	if err := g.run(ctx, wt); err != nil {
		return err
	}
	if same, err := wt.sameTree(ctx, "HEAD", g.tree); err != nil || same {
		return err
	}
	// The regenerated files can undo all the last commit did, which git refuses
	// to amend without --allow-empty.
	if _, err := wt.git(ctx, append(slices.Clone(editor), "commit", "--amend", "--no-edit", "--no-verify", "--allow-empty")...); err != nil {
		return fmt.Errorf("amending the last commit with the generated files: %s", detail(err))
	}
	return nil
}

// sameTree reports whether two commits or trees hold the same files.
func (w Worktree) sameTree(ctx context.Context, a, b string) (bool, error) {
	out, err := w.git(ctx, "rev-parse", a+"^{tree}", b+"^{tree}")
	if err != nil {
		return false, fmt.Errorf("reading the trees of %s and %s: %s", a, b, detail(err))
	}
	trees := strings.Fields(string(out))
	return len(trees) == 2 && trees[0] == trees[1], nil
}

// conflictMarkersLeft fails for a conflicted path the round left a conflict
// marker in: a repository's configured gates may not read every file, so a
// marker left in any of them would be bundled as resolved. A path the round
// deleted holds none.
func conflictMarkersLeft(dir string, paths []string) error {
	for _, p := range paths {
		raw, err := os.ReadFile(filepath.Join(dir, p))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("reading %s: %w", p, err)
		}
		for line := range strings.Lines(string(raw)) {
			line = strings.TrimRight(line, "\r\n")
			for _, marker := range []string{"<<<<<<<", ">>>>>>>"} {
				if line == marker || strings.HasPrefix(line, marker+" ") {
					return fmt.Errorf("the round left a conflict marker in %s", p)
				}
			}
		}
	}
	return nil
}

// rebaseConflict is one path the rebase left unmerged, with the content each side
// brought to it: the commit being replayed and the base it is replayed onto.
type rebaseConflict struct {
	Path   string
	Branch string
	Base   string
}

// readConflicts reads the worktree's unmerged paths and both sides of each, in
// path order so the prompt is the same for the same conflict. A rebase merges the
// commit being replayed into the base it is replayed onto, so the index's stage 3
// is the branch's side and stage 2 the base's — the reverse of a merge's own
// naming — and each side is read by its stage. A stage the index does not hold, as
// when one side deleted the file, is reported as such rather than as an empty file.
func readConflicts(ctx context.Context, wt Worktree) ([]rebaseConflict, error) {
	out, err := wt.git(ctx, "ls-files", "--unmerged", "-z")
	if err != nil {
		return nil, fmt.Errorf("listing the unmerged paths: %w", err)
	}
	stages, err := mergedStages(out)
	if err != nil {
		return nil, err
	}
	paths := make([]string, 0, len(stages))
	for p := range stages {
		paths = append(paths, p)
	}
	slices.Sort(paths)
	conflicts := make([]rebaseConflict, len(paths))
	for i, p := range paths {
		branch, err := conflictSide(ctx, wt, stages[p][3])
		if err != nil {
			return nil, fmt.Errorf("%s's branch side: %w", p, err)
		}
		base, err := conflictSide(ctx, wt, stages[p][2])
		if err != nil {
			return nil, fmt.Errorf("%s's base side: %w", p, err)
		}
		conflicts[i] = rebaseConflict{Path: p, Branch: branch, Base: base}
	}
	return conflicts, nil
}

// mergedStages maps each unmerged path to the blob each index stage holds, from
// `git ls-files --unmerged -z`'s "mode object stage<TAB>path" entries. A stage the
// index does not hold is absent from the map, which is how a side that deleted
// the file is told from a side that holds an empty one. A line the parser cannot
// read is an error, never a skip: a dropped path would be one the round is never
// shown.
func mergedStages(out []byte) (map[string]map[int]string, error) {
	stages := map[string]map[int]string{}
	for _, entry := range splitNUL(out) {
		meta, path, found := strings.Cut(entry, "\t")
		fields := strings.Fields(meta)
		if !found || len(fields) != 3 {
			return nil, unreadableEntry(entry)
		}
		stage, err := strconv.Atoi(fields[2])
		if err != nil {
			return nil, unreadableEntry(entry)
		}
		if stages[path] == nil {
			stages[path] = map[int]string{}
		}
		stages[path][stage] = fields[1]
	}
	return stages, nil
}

// unreadableEntry is the error for an index listing line the parser cannot read.
func unreadableEntry(entry string) error {
	return fmt.Errorf("unreadable unmerged entry %q", truncate(entry, logErrorLimit))
}

// conflictSide is one index stage as text: an empty object — a stage the index
// does not hold — says so, a binary one is named rather than read, and the rest is
// bounded by conflictSideLimit with the cut marked.
func conflictSide(ctx context.Context, wt Worktree, object string) (string, error) {
	if object == "" {
		return "(no file on this side)", nil
	}
	raw, err := wt.git(ctx, "cat-file", "blob", object)
	if err != nil {
		return "", err
	}
	if bytes.IndexByte(raw, 0) >= 0 {
		return "(binary file)", nil
	}
	return truncate(string(raw), conflictSideLimit), nil
}

// conflictPaths names each conflicted path once, in path order.
func conflictPaths(conflicts []rebaseConflict) []string {
	paths := make([]string, len(conflicts))
	for i, cf := range conflicts {
		paths[i] = cf.Path
	}
	return paths
}

// conflictPathsText names the conflicted paths on one line each, which the
// round's step carries.
func conflictPathsText(conflicts []rebaseConflict) string {
	return strings.Join(conflictPaths(conflicts), "\n")
}

// rebaseRepairPrompt is what the repair round receives: the conflicted files,
// each with both sides, and the one instruction that resolves them. It asks for
// no git command because the job stages the files and continues the rebase
// itself, so the round's own edits are the whole of its effect on the branch.
func rebaseRepairPrompt(conflicts []rebaseConflict) string {
	var b strings.Builder
	b.WriteString("This run's commits conflict with the base they are replayed onto. Resolve every conflict in the working " +
		"tree, replacing each conflict with a merged file that keeps both sides' changes; where both edited the same " +
		"line, keep the branch's change applied to the base's version. Edit only the files below and run no git command.\n")
	for _, cf := range conflicts {
		fence := codeFence(cf.Path, cf.Branch, cf.Base)
		fmt.Fprintf(&b, "\n## %s\n\nThis branch's version:\n\n%s\nThe base's version:\n\n%s", cf.Path,
			fenced(fence, cf.Branch), fenced(fence, cf.Base))
	}
	return b.String()
}

// fenced is text inside fence, its last line ended once so the closing fence
// follows the content directly.
func fenced(fence, text string) string {
	if !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	return fence + "\n" + text + fence + "\n\n"
}

// codeFence is a backtick fence longer than any run of backticks in texts, so
// content that itself holds a fence cannot close the block early.
func codeFence(texts ...string) string {
	longest, run := 0, 0
	for _, text := range texts {
		for _, r := range text {
			if r == '`' {
				run++
				longest = max(longest, run)
				continue
			}
			run = 0
		}
		run = 0
	}
	return strings.Repeat("`", max(3, longest+1))
}
