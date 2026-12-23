// Command runner executes one run inside a repository's GitHub Actions workflow.
//
// Each subcommand registers itself, its usage line and its handler in its own
// file, so `runner` with no arguments prints every subcommand with the flags it
// takes, and adding one edits no other file.
//
// build exits 0 when it stops short of a branch but reported why; ticket, pr-meta
// and record exit 1 for any run that cannot or did not succeed, so the workflow
// stays red. fix-round exits 0 only for a loop that ends (budget, round-cap or a
// round that changed no file) and 1 for any failure, writing its outputs either way;
// fix-push exits 1 for a bundle it refuses or fails to push, and rebase-repair 1 for
// a rebase it cannot resolve, likewise.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/alvintoh/forge-wingman/internal/runner"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, logger, os.Args[1:], os.Getenv)
	stop()
	if printUsage(os.Stderr, err) {
		os.Exit(1)
	}
	code := exitCode(err)
	var stopped *runner.StopError
	if code != 0 && !errors.As(err, &stopped) && !errors.Is(err, errRunFailed) {
		logger.Error("runnerFailed", "err", err)
	}
	os.Exit(code)
}

// printUsage writes err's usage text to w and reports whether err was one, so
// a caller reads the subcommands it does have rather than a log line.
func printUsage(w io.Writer, err error) bool {
	var usage usageError
	if !errors.As(err, &usage) {
		return false
	}
	_, _ = fmt.Fprintln(w, usage)
	return true
}

// errRunFailed is the result of ticket, plan-stage, record-plan-stage, pr-meta,
// record, record-fix-rounds, fix-round, rebase-repair or fix-push for a run that
// cannot or did not succeed.
var errRunFailed = errors.New("run did not succeed")

// exitCode is 0 for a build stop whose summary was reported, which the record
// job then judges, and 1 for every other error. A stage that reports no summary
// wraps its stop in errRunFailed, and that wrapper decides the exit: there is
// nothing for the record job to judge, so the run failed and the job must say so.
func exitCode(err error) int {
	var stopped *runner.StopError
	if err == nil || (errors.As(err, &stopped) && !errors.Is(err, runner.ErrSummaryUnreported) && !errors.Is(err, errRunFailed)) {
		return 0
	}
	return 1
}

// usageError is the result of `runner` with no subcommand, or an unknown one.
// Its message is the usage text, which main prints as-is rather than logging.
type usageError struct {
	msg string
}

func (e usageError) Error() string { return e.msg }

// run dispatches one subcommand: the registry entry decides the environment it
// cannot run without, then its handler runs. A command that declares none is
// handed none, so it reads no environment variable. An unknown name fails with
// the usage text, so the caller sees the subcommands it does have.
func run(ctx context.Context, logger *slog.Logger, args []string, getenv func(string) string) error {
	if len(args) == 0 {
		return usageError{usageText()}
	}
	c, ok := lookupCommand(args[0])
	if !ok {
		return usageError{fmt.Sprintf("unknown subcommand %q\n\n%s", args[0], usageText())}
	}
	var e env
	if c.required != nil {
		loaded, err := loadEnv(getenv, c.required...)
		if err != nil {
			if c.envFailure != nil {
				return c.envFailure(logger, getenv("GITHUB_OUTPUT"), err)
			}
			return err
		}
		e = loaded
	}
	if c.usesRates {
		ratesLoader(ctx, logger, getenv("GOOGLE_CLOUD_PROJECT"))
	}
	return c.run(ctx, logger, getenv, e, args[1:])
}
