package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/storage"

	"github.com/alvintoh/forge-wingman/internal/runner"
	"github.com/alvintoh/forge-wingman/internal/store"
)

func init() {
	registerCommand("build",
		"-model <provider/model>  fetch the projection, run the agent, bundle the branch, emit a summary",
		envStage, runWithEnv(build), onEnvFailure(setupFailed), withRates())
}

func build(ctx context.Context, logger *slog.Logger, e env, args []string) error {
	fs := flag.NewFlagSet("build", flag.ContinueOnError)
	model := fs.String("model", "", "model, as provider/model")
	planModels := fs.String("plan-models", runner.DefaultPlanModel(), "the plan phase's models in order, comma-separated provider/model; later ones are backups")
	reviewModels := fs.String("review-models", strings.Join(runner.DefaultReviewModels(), ","), "the review phase's models in order, comma-separated provider/model; later ones are backups (FR-14)")
	pointer := fs.String("pointer", runner.DefaultPointer, "object naming the current rule-stack sha")
	ticketFile := fs.String("ticket-file", "", "path to the run's ticket, as the ticket subcommand wrote it")
	checksImage := fs.String("checks-image", "", "Go image, pinned by digest, to run the pre-PR checks in; required")
	agentImage := fs.String("agent-image", "", agentImageRequiredUsage)
	agentEgress := fs.String("agent-egress", "", agentEgressUsage)
	runID := fs.String("run-id", "", runIDProgressUsage)
	claimAttempt := fs.String("attempt", "", attemptProgressUsage)
	if err := fs.Parse(args); err != nil {
		return setupFailed(logger, e.output, err)
	}
	if err := requireImages(map[string]string{"agent-image": *agentImage, "checks-image": *checksImage}); err != nil {
		return setupFailed(logger, e.output, err)
	}
	const repo = "."
	checks, packageTests, webBun, setup, err := checkRunners(ctx, *checksImage, e.tempDir, repo)
	if err != nil {
		return setupFailed(logger, e.output, err)
	}
	format, err := checkFormatter(ctx, *checksImage, e.tempDir, repo)
	if err != nil {
		return setupFailed(logger, e.output, err)
	}
	plan := splitModels(*planModels, []string{runner.DefaultPlanModel()})
	review := splitModels(*reviewModels, runner.DefaultReviewModels())
	fixReview := runner.DefaultFixReviewModels()
	started, err := withAgents(ctx, logger, agentSettings{Image: *agentImage, Egress: *agentEgress, Model: *model, Plan: plan,
		Review: review, FixReview: fixReview},
		repo, e.harnesses, func(contained []runner.Harness, probe func(context.Context, string) error) error {
			e.harnesses = contained
			if err := writeOutputs(e.output, map[string]string{"attempt_id": e.attemptID}); err != nil {
				return setupFailed(logger, e.output, err)
			}
			t, err := readTicket(*ticketFile)
			switch {
			case errors.Is(err, errTicketNotDelivered):
				return ticketNotDelivered(logger, e.output, err)
			case err != nil:
				logger.Warn("ticketRejected", "err", err.Error())
			}

			gcs, err := storage.NewClient(ctx)
			if err != nil {
				return setupFailed(logger, e.output, fmt.Errorf("storage client: %w", err))
			}
			defer func() { _ = gcs.Close() }()

			logger = logger.With("attempt", e.attemptID, "ticket", t.ID)
			completions := store.NewBucket(gcs, e.project+"-completions")
			// These routers are given no harness opt-in: a run job holds no plan
			// record, so it runs the plan's next harness rather than one that is
			// not open-source, which only the owner's own commands admit.
			res, err := runner.Build(ctx, runner.BuildDeps{
				Projections:  store.NewBucket(gcs, e.project+"-projections"),
				Completions:  completions,
				Agent:        runner.NewRouter(runner.ProfileBuild, e.harnesses...),
				PlanAgent:    runner.NewRouter(runner.ProfilePlan, e.harnesses...),
				ReviewAgent:  runner.NewRouter(runner.ProfileReview, e.harnesses...),
				Checks:       checks,
				Format:       format,
				PackageTests: packageTests,
				WebBun:       webBun,
				Setup:        setup,
				AgentProbe:   probe,
				Progress:     progressReporter(logger, e, *runID, *claimAttempt, string(runner.PhaseBuild), completions),
				Report:       func(s runner.Summary) error { return writeSummary(e.output, s) },
				Logger:       logger,
				Now:          time.Now,
			}, runner.BuildConfig{
				AttemptID:       e.attemptID,
				Repo:            repo,
				TempDir:         e.tempDir,
				Pointer:         *pointer,
				Model:           *model,
				PlanModels:      plan,
				ReviewModels:    review,
				FixReviewModels: fixReview,
				Secrets:         e.secrets,
				Identity:        e.identity,
				Ticket:          t,
			})
			if err != nil {
				return err
			}
			if err := writeOutputs(e.output, map[string]string{
				"branch":  res.Branch,
				"changed": strconv.FormatBool(res.Changed),
			}); err != nil {
				return err
			}
			return writeMultilineOutput(e.output, "loop_detail", res.LoopDetail)
		})
	if !started {
		return setupFailed(logger, e.output, err)
	}
	return err
}

const (
	runIDProgressUsage   = "run record the build reports progress for, empty to report none"
	attemptProgressUsage = "attempt the dispatcher claimed the run at, empty to report no progress"
)

// progressReporter writes the progress of run runID at the claim attempt in
// stage to objects, or is nil, logged, when the workflow named no run or an
// unusable one.
func progressReporter(logger *slog.Logger, e env, runID, claimAttempt, stage string, objects runner.ObjectCreator) *runner.ProgressReporter {
	attempt, err := parseClaimAttempt(claimAttempt)
	if err != nil {
		logger.Warn("progressOff", "err", err.Error())
		return nil
	}
	if attempt == nil {
		logger.Warn("progressOff", "reason", "no claim attempt")
		return nil
	}
	r, err := runner.NewProgressReporter(runner.ProgressRun{RunID: runID, Attempt: *attempt, Stage: stage}, e.attemptID, objects, logger)
	if err != nil {
		logger.Warn("progressOff", "err", err.Error())
		return nil
	}
	return r
}

// checkRunners are the pre-PR loop's checks: the repository's own gates, one
// package's tests, which the guard probe breaks a changed Go line against, and
// bun for the web tests and the web guards. All run in a container of image
// when one is given, with the module cache under tempDir and repo's git common
// directory resolved now, before any agent runs; else on the host, where bun is
// left nil so the probe skips web guards rather than run the branch's web code
// there, and so is the setup command's runner, which never runs on the host.
func checkRunners(ctx context.Context, image, tempDir, repo string) (runner.CheckRunner, runner.PackageTestRunner, runner.WebBunRunner, runner.SetupRunner, error) {
	if image == "" {
		return runner.RunChecks, runner.RunPackageTest, nil, nil, nil
	}
	c, err := containerChecks(ctx, image, tempDir, repo)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	return c.Run, c.RunPackageTest, c.RunWeb, c.RunSetup, nil
}

// checkFormatter is the pre-PR loop's formatter, running where checkRunners's
// gates do: in a container of image when one is given, else on the host.
func checkFormatter(ctx context.Context, image, tempDir, repo string) (runner.Formatter, error) {
	if image == "" {
		return runner.RunFormat, nil
	}
	c, err := containerChecks(ctx, image, tempDir, repo)
	if err != nil {
		return nil, err
	}
	return c.Format, nil
}

// containerChecks is the validated container configuration the checks and the
// formatter share.
func containerChecks(ctx context.Context, image, tempDir, repo string) (runner.ContainerChecks, error) {
	linter, err := hostLinter()
	if err != nil {
		return runner.ContainerChecks{}, err
	}
	// The checks image pins a Go toolchain alone, so the web gates run on the
	// bun model.yml installs for its harnesses, mounted into their container.
	bun, err := exec.LookPath("bun")
	if err != nil {
		return runner.ContainerChecks{}, fmt.Errorf("checks bun: %w", err)
	}
	if bun, err = filepath.Abs(bun); err != nil {
		return runner.ContainerChecks{}, fmt.Errorf("checks bun: %w", err)
	}
	gitDir, err := runner.GitCommonDir(ctx, repo)
	if err != nil {
		return runner.ContainerChecks{}, fmt.Errorf("checks git common dir: %w", err)
	}
	self, err := proxyBinary()
	if err != nil {
		return runner.ContainerChecks{}, err
	}
	c := runner.ContainerChecks{Image: image, ModCache: filepath.Join(tempDir, "checks-modcache"), Linter: linter,
		Bun: bun, BunCache: filepath.Join(tempDir, "checks-bun-cache"), GitCommonDir: gitDir,
		SetupDir: filepath.Join(tempDir, "checks-setup"),
		ProxyBin: self, EgressLogs: os.Stderr}
	if err := c.Validate(); err != nil {
		return runner.ContainerChecks{}, err
	}
	return c, nil
}

// hostLinter is the golangci-lint on PATH: the checks run it as their lint
// gate, and the repair's `go test ./...` execs it from internal/runner's tests.
func hostLinter() (string, error) {
	linter, err := exec.LookPath("golangci-lint")
	if err != nil {
		return "", fmt.Errorf("checks linter: %w", err)
	}
	return linter, nil
}

// setupFailed reports a build that could not start, so the record says why.
func setupFailed(logger *slog.Logger, output string, err error) error {
	return reportStop(logger, output, "setupFailed", runner.SetupSummary(err, time.Now()), err)
}

// ticketNotDelivered reports a build the ticket job handed no ticket, so the
// record blames the hand-off rather than the ticket.
func ticketNotDelivered(logger *slog.Logger, output string, err error) error {
	return reportStop(logger, output, "ticketNotDelivered",
		runner.StoppedSummary(runner.StopTicketNotDelivered, err, time.Now()), err)
}

// reportStop writes sum to $GITHUB_OUTPUT and returns the StopError it reports.
// The returned StopError exits 0 only when that report was written.
func reportStop(logger *slog.Logger, output, event string, sum runner.Summary, err error) error {
	logger.Error(event, "err", err)
	stopped := &runner.StopError{Outcome: sum.Outcome, Reason: sum.StopReason, Err: err}
	if output == "" {
		return errors.Join(stopped, runner.ErrSummaryUnreported)
	}
	if werr := writeSummary(output, sum); werr != nil {
		return errors.Join(stopped, fmt.Errorf("%w: %w", runner.ErrSummaryUnreported, werr))
	}
	return stopped
}
