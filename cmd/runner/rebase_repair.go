package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"time"

	"cloud.google.com/go/storage"

	"github.com/alvintoh/forge-wingman/internal/runner"
	"github.com/alvintoh/forge-wingman/internal/store"
)

func init() {
	registerCommand("rebase-repair",
		"-bundle <p> -branch <b> -out <dir> -started <RFC3339> -model <m> -agent-image <ref> [-ticket-file <p>] [-pointer <obj>] [-base <br>] [-remote <name>] [-agent-egress on|off]  resolve a rebase that conflicts with main in one bounded agent round and write the resolved bundle",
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
// gives the agent one bounded round to resolve the conflicted files, writing the
// resolved commits as a bundle under -out. It never pushes — the job that reads
// the bundle does — and it holds no GitHub token. A repair that cannot finish
// fails the step with stop_reason rebase-conflict, so the run keeps the reason it
// already has.
func rebaseRepair(ctx context.Context, logger *slog.Logger, e env, args []string) error {
	fs := flag.NewFlagSet("rebase-repair", flag.ContinueOnError)
	bundle := fs.String("bundle", "", "the run's bundle, which holds the branch's commits")
	branch := fs.String("branch", "", "the branch the bundle carries")
	base := fs.String("base", runner.DefaultRepairBase, "the branch on the remote the run is rebased onto")
	remote := fs.String("remote", runner.DefaultRepairRemote, "the remote the base is fetched from")
	startedAt := fs.String("started", "", "when the run started, RFC3339: the round's limit is clamped to what the run's cap leaves from it")
	model := fs.String("model", "", "model, as provider/model")
	pointer := fs.String("pointer", runner.DefaultPointer, "object naming the current rule-stack sha")
	ticketFile := fs.String("ticket-file", "", "path to the run's ticket, as the ticket subcommand wrote it")
	out := fs.String("out", "", "directory to write the resolved bundle to")
	agentImage := fs.String("agent-image", "", agentImageRequiredUsage)
	agentEgress := fs.String("agent-egress", "", agentEgressUsage)
	if err := fs.Parse(args); err != nil {
		return err
	}
	fail := func(err error) error { return finishRebaseRepair(logger, e.output, runner.RebaseRepairResult{}, err) }
	if err := runner.ModelJobIdentity(e.identity); err != nil {
		return fail(err)
	}
	if *out == "" {
		return fail(errors.New("rebase-repair needs an -out directory"))
	}
	if *bundle == "" {
		return fail(errors.New("rebase-repair needs the run's -bundle"))
	}
	runStart, err := rebaseRepairStart(*startedAt, time.Now())
	if err != nil {
		return fail(err)
	}
	if err := requireImages(map[string]string{"agent-image": *agentImage}); err != nil {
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
				return finishRebaseRepair(log, e.output, runner.RebaseRepairResult{}, fmt.Errorf("storage client: %w", err))
			}
			defer func() { _ = gcs.Close() }()
			res, err := rebaseRepairJob(ctx, runner.BuildDeps{
				Projections: store.NewBucket(gcs, e.project+"-projections"),
				Completions: store.NewBucket(gcs, e.project+"-completions"),
				Agent:       runner.NewRouter(runner.ProfileBuild, contained...),
				RepairGates: runner.RunRepairGates,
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
			}, runner.RebaseRepairInput{Bundle: *bundle, Branch: *branch, RunID: e.runID,
				Remote: *remote, Base: *base, OutDir: *out, StartedAt: runStart})
			return finishRebaseRepair(log, e.output, res, err)
		})
	if !started {
		return fail(err)
	}
	return err
}

// rebaseRepairStart is when the run began, from -started: the round's limit is
// clamped to what the run's cap leaves from it, so a step that does not say when
// the run began cannot measure the limit and is refused. A start it cannot read,
// the zero time or one ahead of its clock is refused too.
func rebaseRepairStart(started string, now time.Time) (time.Time, error) {
	if started == "" {
		return time.Time{}, errors.New("rebase-repair needs -started, when the run began")
	}
	start, err := time.Parse(time.RFC3339, started)
	if err != nil {
		return time.Time{}, fmt.Errorf("rebase-repair needs -started as an RFC3339 time: %w", err)
	}
	if start.IsZero() {
		return time.Time{}, errors.New("rebase-repair's -started is the zero time")
	}
	if start.After(now) {
		return time.Time{}, errors.New("rebase-repair's -started is ahead of this step's clock")
	}
	return start, nil
}

// finishRebaseRepair reports a repair to the step that reads it: the bundle and
// head it wrote, and on failure the stop reason the run keeps — rebase-conflict
// for every repair failure, so the run stays repairable by hand or requeue, and
// its own reason for a refusal before the repair starts (identity, ticket,
// model). A failed repair is a failed step, logged once here.
func finishRebaseRepair(logger *slog.Logger, output string, res runner.RebaseRepairResult, err error) error {
	reason, detail := "", ""
	if err != nil {
		reason, detail = string(runner.StopRebaseConflict), err.Error()
		var stopped *runner.StopError
		if errors.As(err, &stopped) && stopped.Reason != runner.StopRebaseConflict {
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
