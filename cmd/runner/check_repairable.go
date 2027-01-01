package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"

	"github.com/alvintoh/forge-wingman/internal/runner"
)

func init() {
	registerCommand("check-repairable",
		"-failed-gate <name> -gate-log <file> -summary <json> -base <sha> -branch <name> -out <file>  decide whether a repair may be asked to fix the check job's failing gate",
		[]string{"GITHUB_OUTPUT"}, runWithEnv(checkRepairable))
}

// checkRepairable writes gate to $GITHUB_OUTPUT, and the end of what the gate
// printed to -out, when a repair may fix the check job's failing gate. When none
// may it logs why and writes neither.
func checkRepairable(ctx context.Context, logger *slog.Logger, e env, args []string) error {
	fs := flag.NewFlagSet("check-repairable", flag.ContinueOnError)
	failedGate := fs.String("failed-gate", "", "the check's failed_gate")
	gateLog := fs.String("gate-log", "", "file holding what that gate printed")
	summary := fs.String("summary", "", "the build's summary, as JSON")
	base := fs.String("base", "", "the starting commit")
	branch := fs.String("branch", "", "the branch that was checked")
	out := fs.String("out", "", "file to write the end of the gate's output to")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *base == "" || *branch == "" || *out == "" {
		return errors.New("check-repairable needs -base, -branch and -out")
	}
	if e.output == "" {
		return errors.New("check-repairable needs GITHUB_OUTPUT")
	}
	printed, err := os.ReadFile(*gateLog)
	if err != nil {
		logger.Info("gateNotRepairable", "reason", err.Error())
		return nil
	}
	gate, output, err := runner.CheckRepairable(ctx, runner.CheckRepairableInput{Reported: *failedGate, Output: string(printed),
		Summary: *summary, Repo: workRepo, Base: *base, Branch: *branch})
	if err != nil {
		logger.Info("gateNotRepairable", "reason", err.Error())
		return nil
	}
	if err := os.WriteFile(*out, []byte(output), 0o600); err != nil {
		return fmt.Errorf("writing the gate's output: %w", err)
	}
	return writeOutputs(e.output, map[string]string{"gate": gate})
}
