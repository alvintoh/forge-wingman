package runner

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"time"
)

// CheckGatesLimit bounds one check-gates run in all: setup, generate and the
// gates. It is the allowance the check job's step gives the command, replacing
// the build's configuredRoundBudget.
const CheckGatesLimit = 40 * time.Minute

// The modes a check-gates run reports: default when the starting commit has no
// checks file, or a metadata-only file with no gates, services, setup or
// generate; configured for every other case, an unreadable or invalid file
// included.
const (
	CheckGatesModeDefault    = "default"
	CheckGatesModeConfigured = "configured"
)

// CheckGatesInput is one check-gates run's input: the checkout holding the
// starting commit and the branch as a local ref, the temporary directory its
// worktree is cut under, and the branch to check.
type CheckGatesInput struct {
	Repo    string
	TempDir string
	Branch  string
	// Image is the checks image, which must be pinned by digest.
	Image string
	// Limit bounds the whole run; zero uses CheckGatesLimit.
	Limit time.Duration
	// NewChecks builds the checks container once the starting commit is found
	// to carry a valid checks file. It is never called in default mode.
	NewChecks func(context.Context) (ContainerChecks, error)
	// Checks and Setup replace NewChecks in a test that runs no container.
	Checks CheckRunner
	Setup  SetupRunner
}

// CheckGatesResult is what a check-gates run reports: the mode and the first
// failing gate, "none" when every gate passed. Output is what a gate that ran
// and failed printed, empty for any other failure.
type CheckGatesResult struct {
	Mode       string
	FailedGate string
	Output     string
}

// CheckGates checks the branch at its local ref with the repository's own
// gates from the starting commit's .wingman/checks.json: it checks the branch
// out under the temp directory, runs setup over the starting commit's files
// once, runs generate once before the gates when the file has one, and then
// runs the gates in the file's order with its services. The file's format
// command never runs: its edits would not be in the branch. A starting commit
// with no checks file reports default and runs nothing; a file that leaves
// gates out and names no setup, generate or services reports default too, while
// one with any of those still runs through the checks runner. A gates file that
// cannot be read or parsed, an absent branch, an unpinned image, or a failing
// service, setup command or docker reports check and logs why.
func CheckGates(ctx context.Context, logger *slog.Logger, now func() time.Time, in CheckGatesInput) CheckGatesResult {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	if now == nil {
		now = time.Now
	}
	limit := in.Limit
	if limit <= 0 {
		limit = CheckGatesLimit
	}
	runCtx, cancel := context.WithTimeoutCause(ctx, limit,
		fmt.Errorf("the check-gates limit of %s ran out", limit))
	defer cancel()

	cfg, err := LoadChecksConfig(runCtx, in.Repo)
	if err == nil && cfg != nil && len(cfg.Gates) == 0 && cfg.Setup == nil && cfg.Generate == nil &&
		len(cfg.Services) == 0 {
		// Nothing in the file needs this job's runner: the workflow's default
		// gates run exactly as they do with no checks file.
		return CheckGatesResult{Mode: CheckGatesModeDefault}
	}
	if err == nil && cfg == nil {
		return CheckGatesResult{Mode: CheckGatesModeDefault}
	}
	res := CheckGatesResult{Mode: CheckGatesModeConfigured}
	if err != nil {
		return checkGatesFail(logger, res, "checks-file", checkGatesStopCause(runCtx, err))
	}
	runCtx = withChecksConfig(runCtx, cfg)
	if err := checkPinnedImage("checks", in.Image); err != nil {
		return checkGatesFail(logger, res, "checks", err)
	}
	startHead, err := HeadSHA(runCtx, in.Repo)
	if err != nil {
		return checkGatesFail(logger, res, "head", checkGatesStopCause(runCtx, err))
	}
	head, err := checkGatesBranchHead(runCtx, in.Repo, in.Branch)
	if err != nil {
		return checkGatesFail(logger, res, "branch", checkGatesStopCause(runCtx, err))
	}

	checks, setup := in.Checks, in.Setup
	if in.NewChecks != nil {
		c, err := in.NewChecks(runCtx)
		if err == nil {
			err = c.Validate()
		}
		if err != nil {
			return checkGatesFail(logger, res, "checks", checkGatesStopCause(runCtx, err))
		}
		checks, setup = c.Run, c.RunSetup
	}
	if checks == nil {
		return checkGatesFail(logger, res, "checks", errors.New("no checks runner is configured"))
	}

	dir := filepath.Join(in.TempDir, "wt")
	wt, err := CheckoutWorktree(runCtx, in.Repo, dir, in.Branch, head)
	if err != nil {
		return checkGatesFail(logger, res, "worktree", checkGatesStopCause(runCtx, err))
	}
	d := BuildDeps{Checks: checks, Setup: setup, Logger: logger, Now: now}

	if cfg.Setup != nil {
		start := now()
		remove, err := runSetup(runCtx, d, startHead, *cfg.Setup)
		if err != nil {
			return checkGatesFail(logger, res, "setup", checkGatesStopCause(runCtx, err))
		}
		defer func() {
			if rerr := remove(); rerr != nil {
				logger.Warn("setupFolderNotRemoved", "err", truncate(rerr.Error(), logErrorLimit))
			}
		}()
		logger.Info("setupRan", "durationMS", now().Sub(start).Milliseconds())
	}

	if cfg.Generate != nil {
		// The strict comparison rejects any change, whether or not the file's
		// generated list names it, but the package fetch's writes are not the
		// command's.
		gate, output, gerr := runGenerateCompare(runCtx, checks, cfg, nil, wt, true)
		switch {
		case gate != "":
			// A failed generate names itself; a timed-out package fetch keeps
			// the name the build gives it.
			res.FailedGate, res.Output = gate, output
			checkGatesLogGate(logger, gate, output)
			return res
		case gerr != nil:
			if outsideDiff(gerr) || runCtx.Err() != nil {
				res.FailedGate = gateGenerate
				checkGatesLogGate(logger, gateGenerate, detail(checkGatesStopCause(runCtx, gerr)))
				return res
			}
			return checkGatesFail(logger, res, "generate", checkGatesStopCause(runCtx, gerr))
		case runCtx.Err() != nil:
			cause := context.Cause(runCtx)
			if cause == nil {
				cause = runCtx.Err()
			}
			res.FailedGate = gateGenerate
			checkGatesLogGate(logger, gateGenerate, cause.Error())
			return res
		}
	}

	gate, output, err := checks(withChecksConfig(runCtx, cfg), wt.Dir, nil)
	if err != nil {
		return checkGatesFail(logger, res, "gates", checkGatesStopCause(runCtx, err))
	}
	if gate != "" {
		res.FailedGate, res.Output = gate, output
		checkGatesLogGate(logger, gate, output)
		return res
	}
	if runCtx.Err() != nil {
		cause := context.Cause(runCtx)
		if cause == nil {
			cause = runCtx.Err()
		}
		return checkGatesFail(logger, res, "gates", cause)
	}
	res.FailedGate = gateNone
	return res
}

// checkGatesStopCause adds ctx's cause to a failure error that does not already
// carry it, so a stopped gate or check-gates run says why it was cut off.
func checkGatesStopCause(ctx context.Context, err error) error {
	if err == nil || ctx.Err() == nil {
		return err
	}
	cause := context.Cause(ctx)
	if cause == nil || cause == ctx.Err() || strings.Contains(err.Error(), cause.Error()) {
		return err
	}
	return fmt.Errorf("%w: %w", err, cause)
}

// checkGatesBranchHead is branch's commit in repo, refusing a branch repo does
// not hold.
func checkGatesBranchHead(ctx context.Context, repo, branch string) (string, error) {
	if branch == "" {
		return "", errors.New("check-gates needs a branch")
	}
	bin, err := lookPath("git")
	if err != nil {
		return "", fmt.Errorf("finding git: %w", err)
	}
	ref := "refs/heads/" + branch
	out, err := runGit(ctx, bin, repo, nil, "rev-parse", "--verify", "--quiet", ref)
	if err != nil {
		return "", fmt.Errorf("%w: %s holds no branch %s: %s", ErrBranchHeadMismatch, repo, branch, detail(err))
	}
	return strings.TrimSpace(string(out)), nil
}

func checkGatesFail(logger *slog.Logger, res CheckGatesResult, reason string, err error) CheckGatesResult {
	res.FailedGate = gateUnnamed
	logger.Error("checkGatesFailed", "failedGate", gateUnnamed, "reason", reason,
		"err", printableTail(detail(err), checkFeedbackLimit))
	return res
}

// checkGatesLogGate logs the end of a failing gate's output, where most tools
// say what failed. Nothing else in the job shows it.
func checkGatesLogGate(logger *slog.Logger, gate, output string) {
	logger.Error("checkGatesFailed", "failedGate", gate, "output", printableTail(output, checkFeedbackLimit))
}
