package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/alvintoh/forge-wingman/internal/runner"
)

func init() {
	registerCommand("check-gates",
		"-branch <name> -checks-image <image> [-logs <dir>]  run the repository's own gates on a branch's head",
		[]string{"RUNNER_TEMP"}, runWithEnv(checkGates))
}

// checkGates runs the repository's own gates on branch's head, writing mode
// and, for a configured repository, failed_gate to $GITHUB_OUTPUT. A check
// failure is reported through failed_gate and exits 0; only an invocation that
// cannot write its outputs exits 1.
func checkGates(ctx context.Context, logger *slog.Logger, e env, args []string) error {
	fs := flag.NewFlagSet("check-gates", flag.ContinueOnError)
	branch := fs.String("branch", "", "the branch to check")
	checksImage := fs.String("checks-image", "", "Go toolchain image, pinned by digest, that the gates run in")
	logs := fs.String("logs", "", "directory to write what a failing gate printed to, as <gate>.log")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *branch == "" {
		return errors.New("check-gates needs -branch")
	}
	if *checksImage == "" {
		return errors.New("check-gates needs -checks-image")
	}
	if e.tempDir == "" {
		return errors.New("check-gates needs RUNNER_TEMP")
	}
	if e.output == "" {
		return errors.New("check-gates needs GITHUB_OUTPUT")
	}
	res := runner.CheckGates(ctx, logger, time.Now, runner.CheckGatesInput{
		Repo:    ".",
		TempDir: e.tempDir,
		Branch:  *branch,
		Image:   *checksImage,
		NewChecks: func(ctx context.Context) (runner.ContainerChecks, error) {
			return containerChecks(ctx, *checksImage, e.tempDir, ".")
		},
	})
	if *logs != "" {
		writeGateLog(logger, *logs, res)
	}
	outputs := map[string]string{"mode": res.Mode}
	if res.Mode != runner.CheckGatesModeDefault {
		outputs["failed_gate"] = res.FailedGate
	}
	return writeOutputs(e.output, outputs)
}

// writeGateLog writes what res's failing gate printed to <gate>.log in dir, if it
// printed anything. The gate is reported without it, so a failed write costs only
// a repair.
func writeGateLog(logger *slog.Logger, dir string, res runner.CheckGatesResult) {
	if res.Output == "" {
		return
	}
	if err := os.WriteFile(filepath.Join(dir, runner.FailedGate(res.FailedGate)+".log"), []byte(res.Output), 0o600); err != nil {
		logger.Warn("gateOutputNotWritten", "gate", res.FailedGate, "err", err.Error())
	}
}
