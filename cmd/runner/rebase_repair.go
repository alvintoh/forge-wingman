package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"cloud.google.com/go/storage"

	"github.com/alvintoh/forge-wingman/internal/runner"
	"github.com/alvintoh/forge-wingman/internal/store"
)

func init() {
	registerCommand("rebase-repair",
		"-bundle <p> -branch <b> [-branch-run <id>] -out <dir> -model <m> -agent-image <ref> -checks-image <ref> [-ticket-file <p>] [-pointer <obj>] [-base <br>] [-remote <name>] [-agent-egress on|off] [-gate <name> -gate-output <text>]  resolve a rebase that conflicts with main in one bounded agent round, or fix a failing gate in up to two (its output cut to under 128 KiB), and write the resolved bundle",
		envStage, runWithEnv(rebaseRepair))
}

// rebaseRepairJob is the job a rebase-repair step runs, a variable so a test can
// see the input the step builds without an agent container.
var rebaseRepairJob = runner.RebaseRepairJob

// newStorageClient is the client the step's buckets come from, a variable so a
// test can fail it without credentials.
var newStorageClient = func(ctx context.Context) (*storage.Client, error) { return storage.NewClient(ctx) }

// rebaseRepair resolves a run's rebase onto current main: it fetches the run's
// bundle and the remote's base, rebases the branch, and when the rebase conflicts
// resolves the conflicted files — an agent round for the others, main's version
// and the checks file's generate command for generated ones — writing the
// resolved commits as a bundle under -out. It never pushes — the job that reads
// the bundle does — and it holds no GitHub token. A repair that cannot finish
// fails the step with stop_reason rebase-conflict, so the run keeps the reason it
// already has.
//
// Given -gate and -gate-output it fixes that failing gate on the branch instead
// of rebasing it, and a failure's stop_reason is gate-repair.
func rebaseRepair(ctx context.Context, logger *slog.Logger, e env, args []string) error {
	fs := flag.NewFlagSet("rebase-repair", flag.ContinueOnError)
	bundle := fs.String("bundle", "", "the run's bundle, which holds the branch's commits")
	branch := fs.String("branch", "", "the branch the bundle carries")
	branchRun := fs.String("branch-run", "", "the workflow run the branch is named after; empty is this one")
	base := fs.String("base", runner.DefaultRepairBase, "the branch on the remote the run is rebased onto")
	remote := fs.String("remote", runner.DefaultRepairRemote, "the remote the base is fetched from")
	model := fs.String("model", "", "model, as provider/model")
	pointer := fs.String("pointer", runner.DefaultPointer, "object naming the current rule-stack sha")
	ticketFile := fs.String("ticket-file", "", "path to the run's ticket, as the ticket subcommand wrote it")
	out := fs.String("out", "", "directory to write the resolved bundle to")
	agentImage := fs.String("agent-image", "", agentImageRequiredUsage)
	agentEgress := fs.String("agent-egress", "", agentEgressUsage)
	checksImage := fs.String("checks-image", "", "Go toolchain image, pinned by digest, that the repair gates run in with no network")
	gate := fs.String("gate", "", "a gate the branch fails, to fix instead of rebasing; needs -gate-output")
	gateOutput := fs.String("gate-output", "", "what the failing gate printed, as text, cut to under 128 KiB")
	if err := fs.Parse(args); err != nil {
		return err
	}
	gateFlags := 0
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "gate" || f.Name == "gate-output" {
			gateFlags++
		}
	})
	// A caller whose gate values came out empty must not get a rebase instead.
	if gateFlags > 0 && (*gate == "" || *gateOutput == "") {
		return finishRebaseRepair(logger, e.output, runner.StopGateRepair, runner.RebaseRepairResult{},
			errors.New("a gate repair needs both -gate and -gate-output"))
	}
	in := runner.RebaseRepairInput{Bundle: *bundle, Branch: *branch, RunID: cmp.Or(*branchRun, e.runID), Remote: *remote, Base: *base, OutDir: *out,
		Gate: *gate, GateOutput: *gateOutput}
	finish := func(log *slog.Logger, res runner.RebaseRepairResult, err error) error {
		return finishRebaseRepair(log, e.output, in.StopReason(), res, err)
	}
	fail := func(err error) error { return finish(logger, runner.RebaseRepairResult{}, err) }
	if err := runner.ModelJobIdentity(e.identity); err != nil {
		return fail(err)
	}
	if *out == "" {
		return fail(errors.New("rebase-repair needs an -out directory"))
	}
	if *bundle == "" {
		return fail(errors.New("rebase-repair needs the run's -bundle"))
	}
	if err := requireImages(map[string]string{"agent-image": *agentImage, "checks-image": *checksImage}); err != nil {
		return fail(err)
	}
	gates, err := repairGateRunner(ctx, *checksImage, e.tempDir, ".")
	if err != nil {
		return fail(err)
	}
	t, err := readTicket(*ticketFile)
	if err != nil {
		return fail(err)
	}
	started, err := withAgents(ctx, logger, agentSettings{Image: *agentImage, Egress: *agentEgress, Model: *model}, ".", e.harnesses,
		func(contained []runner.Harness, probe func(context.Context, string) error) error {
			log := logger.With("attempt", e.attemptID, "ticket", t.ID)
			gcs, err := newStorageClient(ctx)
			if err != nil {
				return finish(log, runner.RebaseRepairResult{}, fmt.Errorf("storage client: %w", err))
			}
			defer func() { _ = gcs.Close() }()
			res, err := rebaseRepairJob(ctx, runner.BuildDeps{
				Projections: store.NewBucket(gcs, e.project+"-projections"),
				Completions: store.NewBucket(gcs, e.project+"-completions"),
				Agent:       runner.NewRouter(runner.ProfileBuild, contained...),
				Checks:      gates.Run,
				Setup:       gates.RunSetup,
				RepairGates: gates.RunRepairGates,
				AgentProbe:  probe,
				Logger:      log,
				Now:         time.Now,
			}, runner.BuildConfig{
				AttemptID: e.attemptID,
				Repo:      ".",
				TempDir:   e.tempDir,
				Pointer:   *pointer,
				Model:     *model,
				Secrets:   e.secrets,
				Identity:  e.identity,
				Ticket:    t,
			}, in)
			return finish(log, res, err)
		})
	if !started {
		return fail(err)
	}
	return err
}

// repairGateRunner is the repair gates and checks runner in a container of
// image with no network: the resolved branch's tests are code an agent wrote,
// and this job holds the model identity's credentials file and the API keys.
// A rebase's gates run no lint gate and no web step of their own, but the default
// repair gates' `go test ./...` runs the whole module's tests, internal/runner's
// among them, and those exec golangci-lint, so the host's linter is mounted
// into the container; it needs the module cache and the repo's git common
// directory too, resolved now, before any agent runs. Bun is mounted only when
// the host has it, so a generated-only repair needs no bun for a Go generate
// command, and a checks file's gates get it when they run.
func repairGateRunner(ctx context.Context, image, tempDir, repo string) (runner.ContainerChecks, error) {
	linter, err := hostLinter()
	if err != nil {
		return runner.ContainerChecks{}, err
	}
	gitDir, err := runner.GitCommonDir(ctx, repo)
	if err != nil {
		return runner.ContainerChecks{}, fmt.Errorf("checks git common dir: %w", err)
	}
	modCache, err := filepath.Abs(filepath.Join(tempDir, "checks-modcache"))
	if err != nil {
		return runner.ContainerChecks{}, fmt.Errorf("checks module cache: %w", err)
	}
	self, err := proxyBinary()
	if err != nil {
		return runner.ContainerChecks{}, err
	}
	c := runner.ContainerChecks{Image: image, ModCache: modCache, Linter: linter, GitCommonDir: gitDir,
		SetupDir: filepath.Join(tempDir, "checks-setup"),
		ProxyBin: self, EgressLogs: os.Stderr}
	if bun, err := exec.LookPath("bun"); err == nil {
		if abs, err := filepath.Abs(bun); err == nil {
			c.Bun = abs
			c.BunCache = filepath.Join(tempDir, "checks-bun-cache")
		}
	}
	if err := c.ValidateRepair(); err != nil {
		return runner.ContainerChecks{}, err
	}
	return c, nil
}

// finishRebaseRepair reports a repair to the step that reads it: the bundle and
// head it wrote, and on failure the stop reason the run keeps — unfinished, the
// input's StopReason, for every repair failure, so the run stays repairable by
// hand or requeue, and its own reason for a refusal before the repair starts
// (identity, ticket, model). A failed repair is a failed step, logged once here.
func finishRebaseRepair(logger *slog.Logger, output string, unfinished runner.StopReason, res runner.RebaseRepairResult, err error) error {
	reason, detail := "", ""
	if err != nil {
		reason, detail = string(unfinished), err.Error()
		var stopped *runner.StopError
		if errors.As(err, &stopped) && stopped.Reason != unfinished {
			reason = string(stopped.Reason)
		}
		logger.Error("rebaseRepairFailed", "reason", reason, "err", err)
	} else {
		logger.Info("rebaseRepairResolved", "bundle", res.Bundle, "head", res.Head, "resolved", res.Resolved)
	}
	if werr := writeOutputs(output, map[string]string{
		"stop_reason": reason,
		"bundle":      res.Bundle,
		"head":        res.Head,
	}); werr != nil {
		return errors.Join(err, werr)
	}
	if werr := writeMultilineOutput(output, "detail", detail); werr != nil {
		return errors.Join(err, werr)
	}
	if err != nil {
		return fmt.Errorf("%w: %w", errRunFailed, err)
	}
	return nil
}
