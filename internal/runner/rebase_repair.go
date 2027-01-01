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

// rebaseRepairGenerateLimit bounds the generate command the repair runs, so a
// mixed clash's agent round, generate and gates stay inside the step's timeout.
const rebaseRepairGenerateLimit = 3 * time.Minute

// rebaseRepairTotalLimit bounds the whole repair, setup and every generate
// included, so it stops with its reason before the step's own timeout kills it.
// A clash repair's gates may use whatever it has left, and it is a gate
// repair's only limit on its gates.
const rebaseRepairTotalLimit = 22 * time.Minute

// gateRepairRounds is the most agent rounds a gate repair takes.
const gateRepairRounds = 2

// gateRepairGatesReserve is the least of the total limit a gate repair holds back
// for a round's gates before its agent starts. A second round holds back the time
// the first round's gates took, so gates as slow as this repository's, whose race
// tests alone take about 10 minutes on a runner, leave the limit room for one.
const gateRepairGatesReserve = 5 * time.Minute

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
// resolved bundle is written. Gate and GateOutput, a gate the branch fails and
// what it printed, make the job a gate repair, which rebases nothing.
type RebaseRepairInput struct {
	Bundle string
	Branch string
	RunID  string
	Remote string
	Base   string
	OutDir string

	Gate       string
	GateOutput string
}

// repairsGate reports whether the job fixes a failing gate, not a rebase. Either
// field selects it, so a caller that lost one is refused rather than given a rebase.
func (in RebaseRepairInput) repairsGate() bool { return in.Gate != "" || in.GateOutput != "" }

// StopReason is the stop a repair that cannot finish reports: a gate repair was
// never a rebase, so it does not report a conflict.
func (in RebaseRepairInput) StopReason() StopReason {
	if in.repairsGate() {
		return StopGateRepair
	}
	return StopRebaseConflict
}

// RebaseRepairResult is what a repair hands back: the bundle it wrote, the
// branch's resolved head, and how many conflicted files the repair resolved.
type RebaseRepairResult struct {
	Bundle   string
	Head     string
	Resolved int
}

// RebaseRepairJob rebases the run's bundled branch onto the remote's current
// base and, when the rebase conflicts, gives the agent one bounded round to
// resolve the conflicted files from both sides, except those the checks file
// lists as generated when it carries a generate command: a clash only in
// generated files is settled by taking the base's side and running generate,
// and a mixed clash shows the agent only the others and runs generate after
// its round. The resolved commits are written as the repair bundle into
// in.OutDir only when the gates pass on the worktree: the checks file's gates
// and services, read from the base commit, or the fixed Go repair gates when
// the base carries none. Every failure that leaves the rebase unresolved is
// the run's own rebase-conflict stop, so a repair that cannot finish leaves
// the run where it was.
//
// The identity, the ticket, the model and the branch name are checked before
// the branch is fetched or any agent runs; the gate seam is required by the
// checks file the base carries, or by the fixed gates when it carries none. The
// worktree is removed however the job ends, so a failed repair leaves the
// checkout as it found it. A conflict the round resolves but the rebase then
// meets again on a later commit is left to the owner unless the later conflict
// is generated-only: one agent round is all a rebase gets.
//
// Given a failing gate, the job repairs that instead: repairGate's rounds run on
// the branch where it stands, under the same refusals, limits and bundle, and a
// failure is a gate-repair stop. Its checks file, setup, protected paths and
// migrations folder come from the commit the branch started from on the base,
// whose gates it was built to.
func RebaseRepairJob(ctx context.Context, d BuildDeps, c BuildConfig, in RebaseRepairInput) (RebaseRepairResult, error) {
	return rebaseRepairWithin(ctx, d, c, in, rebaseRepairTotalLimit)
}

// rebaseRepairWithin is RebaseRepairJob under limit: a repair that fails once
// limit has passed says so ahead of whatever the cut-off step reported.
func rebaseRepairWithin(ctx context.Context, d BuildDeps, c BuildConfig, in RebaseRepairInput, limit time.Duration) (RebaseRepairResult, error) {
	spent := fmt.Errorf("the repair ran past its %s limit", limit)
	tctx, cancel := context.WithTimeoutCause(ctx, limit, spent)
	defer cancel()
	res, err := repairRebase(tctx, d, c, in, limit)
	if err != nil && errors.Is(context.Cause(tctx), spent) {
		return RebaseRepairResult{}, stopWith(OutcomeStopped, in.StopReason(), fmt.Errorf("%w: %w", spent, err))
	}
	return res, err
}

// repairRebase is the repair itself, stopped when ctx ends, which is limit after
// it began.
func repairRebase(ctx context.Context, d BuildDeps, c BuildConfig, in RebaseRepairInput, limit time.Duration) (RebaseRepairResult, error) {
	if err := ModelJobIdentity(c.Identity); err != nil {
		return RebaseRepairResult{}, err
	}
	if in.OutDir == "" {
		return RebaseRepairResult{}, errors.New("a rebase repair needs a directory to write its bundle to")
	}
	if in.Bundle == "" {
		return RebaseRepairResult{}, errors.New("a rebase repair needs the run's bundle")
	}
	if in.repairsGate() && (!gateNamePattern.MatchString(in.Gate) || strings.TrimSpace(in.GateOutput) == "") {
		return RebaseRepairResult{}, errors.New("a gate repair needs the failing gate's name and its output")
	}
	failf := func(format string, args ...any) error {
		return stopWith(OutcomeStopped, in.StopReason(), fmt.Errorf(format, args...))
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
	began := d.Now()
	started := began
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
	if in.repairsGate() {
		// This commit is on the base too, so the branch cannot have written it.
		if base, err = mergeBase(ctx, c.Repo, base, head); err != nil {
			return RebaseRepairResult{}, failf("finding the commit the branch started from: %s", detail(err))
		}
	}
	// The checks file always comes from the trusted base, never from the branch
	// or a preset BuildDeps.ChecksConfig, so a branch cannot replace the gates
	// it is checked by.
	cfg, err := loadChecksConfig(ctx, c.Repo, base)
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
	switch {
	case d.Checks == nil && in.repairsGate():
		return RebaseRepairResult{}, failf("no checks runner is configured, so the gate could not be run again")
	case d.Checks == nil && hasConfiguredGates(cfg):
		return RebaseRepairResult{}, failf("the checks file names gates, but no checks runner is configured")
	case d.RepairGates == nil && !hasConfiguredGates(cfg) && !in.repairsGate():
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
		remove, err := runSetup(ctx, d, base, *cfg.Setup)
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
	resolved := 0
	if in.repairsGate() {
		err = repairGate(ctx, d, c, in, wt, base, began, limit)
	} else {
		resolved, err = rebaseOnto(ctx, d, c, wt, base, started)
	}
	if err != nil {
		return RebaseRepairResult{}, failf("%w", err)
	}
	// The branch now sits on base, so the checks, the secret scan and the bundle
	// measure from it rather than from the commit the worktree was cut at.
	wt.Base = base
	same, err := wt.sameTree(ctx, base, "HEAD")
	if err != nil {
		return RebaseRepairResult{}, failf("comparing the replayed branch with the base: %w", err)
	}
	if same {
		return RebaseRepairResult{}, failf("the branch changes nothing once replayed onto the base")
	}
	if err := wt.Verify(ctx); err != nil {
		return RebaseRepairResult{}, failf("verifying the worktree: %w", err)
	}
	for _, secret := range c.Secrets {
		// A secret the scan finds is ErrSecretInBranch, which says so in the
		// detail; a scan that cannot run is the same stopped run either way.
		if err := wt.CheckSecret(ctx, secret); err != nil {
			return RebaseRepairResult{}, failf("checking the resolved commits for a secret: %w", err)
		}
	}
	// A gate repair ends on the round whose gates passed.
	if !in.repairsGate() {
		left := limit - d.Now().Sub(began)
		if left <= 0 {
			return RebaseRepairResult{}, failf("the repair ran past its %s limit", limit)
		}
		if err := repairGatesWithin(ctx, d, wt.Dir, left); err != nil {
			return RebaseRepairResult{}, err
		}
	}
	head, err = wt.HeadCommit(ctx)
	if err != nil {
		return RebaseRepairResult{}, failf("reading the resolved head: %w", err)
	}
	if err := wt.Bundle(ctx, bundle, in.Branch); err != nil {
		return RebaseRepairResult{}, failf("bundling the resolved commits: %w", err)
	}
	return RebaseRepairResult{Bundle: bundle, Head: head, Resolved: resolved}, nil
}

// repairGate gives the agent up to gateRepairRounds rounds to fix the failing
// gate on wt, cut at the branch's head, and commits what they changed once every
// gate passes. After each round it runs repairChecks, with base's checks file or
// the default gates when it has none, since the fixed repair gates leave out lint
// and web, which may be what failed. The repair's total limit, counted from
// began, bounds the rounds and their gates; no round starts without
// gateRepairGatesReserve, or the time the last gates took, left for its own.
func repairGate(ctx context.Context, d BuildDeps, c BuildConfig, in RebaseRepairInput, wt Worktree, base string, began time.Time, limit time.Duration) error {
	build := wt
	build.Base = base
	built, err := build.PendingFiles(ctx)
	if err != nil {
		return fmt.Errorf("reading the files the build changed: %w", err)
	}
	rules, err := readyRepairAgent(ctx, d, c, wt.Dir)
	if err != nil {
		return err
	}
	sum := Summary{DurationsMS: map[string]int64{}, StartedAt: began}
	order := buildOrder(c)
	gate, output, session, step := in.Gate, in.GateOutput, "", 0
	reserve := gateRepairGatesReserve
	for round := 1; gate != ""; round++ {
		if round > gateRepairRounds {
			return fmt.Errorf("the repair used its %d rounds with the %s gate still failing:\n%s",
				gateRepairRounds, gate, gateOutput(output))
		}
		now := d.Now()
		budget := min(rebaseRepairLimit, limit-now.Sub(began)-reserve)
		timeout, ok := roundTimeout(c.AgentTimeout, now, now, budget, rebaseRepairFloor)
		if !ok {
			return fmt.Errorf("the repair's %s limit leaves too little time for round %d and its gates", limit, round)
		}
		call := agentCall{Phase: PhaseGateRepair, Round: step + 1, Model: order[0], Session: session, Rules: rules,
			Detail: truncate(gate, stopDetailLimit), Timeout: timeout}
		if _, session, step, err = runAgentInOrder(ctx, d, c, call, order, d.Agent, wt.Dir, gateRepairPrompt(gate, output, built),
			&sum, now, budget, rebaseRepairFloor); err != nil {
			return fmt.Errorf("round %d: %w", round, err)
		}
		// An ignored file is never committed, so a gate must not pass because of one.
		if _, err := wt.git(ctx, "clean", "-ffdXq"); err != nil {
			return fmt.Errorf("removing the ignored files round %d left: %w", round, err)
		}
		if err := checkGateRepair(ctx, d, wt, built); err != nil {
			return err
		}
		start := d.Now()
		gate, output, err = repairChecks(withChecksConfig(ctx, d.ChecksConfig), d, wt, built)
		if ctx.Err() != nil {
			return fmt.Errorf("time ran out during round %d's gates: %w", round, ctx.Err())
		}
		if err != nil {
			return fmt.Errorf("running round %d's gates: %w", round, err)
		}
		reserve = max(reserve, d.Now().Sub(start))
		// Format, generate and the branch's own tests write to the worktree too.
		if err := checkGateRepair(ctx, d, wt, built); err != nil {
			return err
		}
	}
	if _, err := wt.Commit(ctx, "fix: repair a failing gate"); err != nil {
		return fmt.Errorf("committing the repair: %w", err)
	}
	return nil
}

// repairChecks runs the format, generate and gates a build round does. A pass
// whose gates changed a file is an error: they did not all see what is committed.
func repairChecks(ctx context.Context, d BuildDeps, wt Worktree, changed []string) (gate, output string, err error) {
	if gate, output, err = rewriteBeforeChecks(ctx, d, wt, changed); gate != "" || err != nil {
		return gate, output, err
	}
	before, err := wt.fileStates(ctx)
	if err != nil {
		return "", "", fmt.Errorf("reading the worktree before the gates: %w", err)
	}
	if gate, output, err = d.Checks(ctx, wt.Dir, changed); gate != "" || err != nil {
		return gate, output, err
	}
	after, err := wt.fileStates(ctx)
	if err != nil {
		return "", "", fmt.Errorf("reading the worktree after the gates: %w", err)
	}
	if names := changedOutside(func(string) bool { return false }, before, after); len(names) > 0 {
		return "", "", fmt.Errorf("the gates passed on files the gates changed: %s", namedFiles(names))
	}
	return "", "", nil
}

// checkGateRepair refuses a repair that moved the branch off wt.Base, the head it
// was cut at, or changed the checks file, a workflow, a protected path, a
// migration or a file outside built. It reads only the repair's own changes: the
// build's are judged where its pull request opens.
func checkGateRepair(ctx context.Context, d BuildDeps, wt Worktree, built []string) error {
	if err := wt.Verify(ctx); err != nil {
		return fmt.Errorf("verifying the worktree: %w", err)
	}
	head, err := wt.HeadCommit(ctx)
	if err != nil {
		return fmt.Errorf("reading the branch's head: %w", err)
	}
	if head != wt.Base {
		return errors.New("the repair moved the branch's head")
	}
	changed, err := wt.PendingFiles(ctx)
	if err != nil {
		return fmt.Errorf("reading the files the repair changed: %w", err)
	}
	if ChangesChecksConfig(changed) {
		return errors.New("the repair changed " + ChecksConfigPath)
	}
	if touchesPath(changed, workflowsDir) {
		return errors.New("the repair changed a file under " + workflowsDir)
	}
	if paths := d.ChecksConfig.RepairLocked(changed); len(paths) > 0 {
		return fmt.Errorf("the repair changed protected paths or migrations: %s", namedFiles(paths))
	}
	outside := slices.DeleteFunc(changed, func(p string) bool { return slices.Contains(built, p) })
	if len(outside) > 0 {
		return fmt.Errorf("the repair changed files the build did not: %s", namedFiles(outside))
	}
	return nil
}

// gateRepairPrompt is what a gate-repair round receives: the failing gate and its
// output, as a build's own rebuild round gets them, and the files it may edit.
func gateRepairPrompt(gate, output string, built []string) string {
	return checkFeedbackPrompt(gate, output) + "\n\nRun no git command, and edit only these files, which the build changed:\n\n" +
		truncate(strings.Join(built, "\n"), checkFeedbackLimit)
}

// mergeBase is the commit a and b both build on.
func mergeBase(ctx context.Context, repo, a, b string) (string, error) {
	bin, err := exec.LookPath("git")
	if err != nil {
		return "", fmt.Errorf("finding git: %w", err)
	}
	out, err := runGit(ctx, bin, repo, nil, "merge-base", a, b)
	return strings.TrimSpace(string(out)), err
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
		return rebaseConflictf("the %s gate failed on the resolved branch:\n%s", gate, gateOutput(output))
	}
	if gctx.Err() != nil {
		return rebaseConflictf("running the repair gates: %w", checkGatesStopCause(gctx, gctx.Err()))
	}
	return nil
}

// runRepairGates runs the gates a resolved rebase must pass: a checks file's
// gates and services through the checks runner, or the fixed Go repair gates
// when the base carries no checks file or a file naming no gates.
func runRepairGates(ctx context.Context, d BuildDeps, dir string) (string, string, error) {
	if hasConfiguredGates(d.ChecksConfig) {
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
// bundle another job uploaded, so both fetches check objects as they arrive. The
// branch was checked against the run before this runs.
func fetchRepairRefs(ctx context.Context, repo string, in RebaseRepairInput) (base, head string, err error) {
	bin, err := exec.LookPath("git")
	if err != nil {
		return "", "", fmt.Errorf("finding git: %w", err)
	}
	fetchCtx, cancel := context.WithTimeout(ctx, rebaseRepairFetchTimeout)
	defer cancel()
	ref := "refs/heads/" + in.Branch
	if _, err := runGit(fetchCtx, bin, repo, nil, "-c", "transfer.fsckObjects=true", "fetch", "--no-tags", in.Bundle, ref+":"+ref); err != nil {
		return "", "", fmt.Errorf("fetching the run's bundle: %s", detail(err))
	}
	if _, err := runGit(fetchCtx, bin, repo, nil, "-c", "transfer.fsckObjects=true", "fetch", "--quiet", "--no-tags", in.Remote, in.Base); err != nil {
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
// agent only the others, then runs generate after its round; any round the
// agent runs ends with generate when the file has one. Every conflicted path
// the agent resolved is checked for a conflict marker and staged, and the rebase
// is continued leaving nothing uncommitted. A rebase that stops on another
// commit's non-generated conflict after this round is left for the owner, since
// one agent round is all the job runs; a later generated-only conflict is
// settled the same way without an agent. Once the rebase ends, generate runs
// again if commits were replayed over what it last wrote.
func resolveConflicts(ctx context.Context, d BuildDeps, c BuildConfig, wt Worktree, conflicts []rebaseConflict, editor []string, started time.Time) error {
	generated, others := splitGeneratedConflicts(d.ChecksConfig, conflicts)
	agentRound := false
	hasGenerate := d.ChecksConfig != nil && d.ChecksConfig.Generate != nil
	gen := repairGenerator{d: d}
	for {
		if len(generated) > 0 {
			if err := takeBaseVersion(ctx, wt, conflictPaths(generated)); err != nil {
				return err
			}
		}
		ranRound := false
		if len(others) > 0 {
			if agentRound {
				return fmt.Errorf("the rebase conflicted again after the round resolved %d file(s)", len(conflicts))
			}
			if slices.ContainsFunc(others, func(cf rebaseConflict) bool { return isWorkflowPath(cf.Path) }) {
				return errors.New("a file under " + workflowsDir + " conflicts with main, and a repair may not edit one")
			}
			if err := resolveAgentConflicts(ctx, d, c, wt, others, started); err != nil {
				return err
			}
			agentRound, ranRound = true, true
		}
		if len(generated) > 0 || (ranRound && hasGenerate) {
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
	rules, err := readyRepairAgent(ctx, d, c, wt.Dir)
	if err != nil {
		return err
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

// readyRepairAgent is the rules a repair's rounds carry, once the agent's
// container is seen to start on dir.
func readyRepairAgent(ctx context.Context, d BuildDeps, c BuildConfig, dir string) (string, error) {
	_, rules, _, err := fetchRules(ctx, d, c)
	if err != nil {
		return "", err
	}
	if d.AgentProbe != nil {
		if err := d.AgentProbe(ctx, dir); err != nil {
			return "", stopWith(OutcomeInfraFailure, StopAgentContainer, err)
		}
	}
	return rules, nil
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
		return fmt.Errorf("the %s gate failed on the resolved branch:\n%s", gate, gateOutput(output))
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
