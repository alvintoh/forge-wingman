package main

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

// commandFunc runs a subcommand's arguments. It is handed the logger, the
// environment lookup and the workflow context the command declared it needs.
type commandFunc func(ctx context.Context, logger *slog.Logger, getenv func(string) string, e env, args []string) error

// command is one runner subcommand: the name dispatch matches, the usage line
// printed for it, the environment it cannot run without (nil when it reads no
// environment, so none is loaded), its handler and the file that registered
// it. Each subcommand's file registers its own, so adding one touches nothing
// else.
type command struct {
	name     string
	usage    string
	required []string
	run      commandFunc
	source   string
	// envFailure handles a failed environment load where returning the error is
	// not enough: build reports it as a setup failure its record job judges.
	envFailure func(logger *slog.Logger, output string, err error) error
	// usesRates marks a command that prices a run or ranks models, so it reads
	// the rate catalogue before it starts.
	usesRates bool
}

// The environment a subcommand declares it cannot run without. A command that
// acts on a workflow run needs that run's identity; a stage that writes
// bundles needs the job's temp directory too; an owner command needs the
// project alone.
var (
	envProject = []string{"GOOGLE_CLOUD_PROJECT"}
	envRun     = []string{"GOOGLE_CLOUD_PROJECT", "GITHUB_RUN_ID", "GITHUB_RUN_ATTEMPT"}
	envStage   = []string{"GOOGLE_CLOUD_PROJECT", "RUNNER_TEMP", "GITHUB_RUN_ID", "GITHUB_RUN_ATTEMPT"}
)

// registry holds every subcommand, in the order the files registered them.
var registry []command

// registerCommand adds a subcommand. The common case passes no option; one
// that handles its own failed environment load passes onEnvFailure. A second
// registration of a name is recorded with its file rather than refused, so the
// registry test can name both files.
func registerCommand(name, usage string, required []string, run commandFunc, opts ...commandOption) {
	c := command{name: name, usage: usage, required: required, run: run}
	if _, file, _, ok := runtime.Caller(1); ok {
		c.source = filepath.Base(file)
	}
	for _, opt := range opts {
		opt(&c)
	}
	registry = append(registry, c)
}

// commandOption adjusts a registration that is not the common case.
type commandOption func(*command)

// onEnvFailure maps a failed environment load, so a command reports it the way
// its own reader expects instead of returning it.
func onEnvFailure(fn func(logger *slog.Logger, output string, err error) error) commandOption {
	return func(c *command) { c.envFailure = fn }
}

// withRates marks a command that reads the model rate catalogue.
func withRates() commandOption { return func(c *command) { c.usesRates = true } }

// lookupCommand finds the subcommand named name.
func lookupCommand(name string) (command, bool) {
	for _, c := range registry {
		if c.name == name {
			return c, true
		}
	}
	return command{}, false
}

// sortedCommands is every subcommand ordered by name, so the usage text reads
// the same whatever order the files registered in.
func sortedCommands() []command {
	cs := slices.Clone(registry)
	slices.SortFunc(cs, func(a, b command) int { return cmp.Compare(a.name, b.name) })
	return cs
}

// usageText is the usage message: every subcommand, then each one's usage line.
func usageText() string {
	cs := sortedCommands()
	names := make([]string, len(cs))
	lines := make([]string, len(cs))
	for i, c := range cs {
		names[i] = c.name
		lines[i] = fmt.Sprintf("  %-20s %s", c.name, c.usage)
	}
	return "usage: runner " + strings.Join(names, "|") + " [flags]\n\n" + strings.Join(lines, "\n")
}

// runWithEnv adapts a handler that reads the workflow context.
func runWithEnv(fn func(context.Context, *slog.Logger, env, []string) error) commandFunc {
	return func(ctx context.Context, logger *slog.Logger, _ func(string) string, e env, args []string) error {
		return fn(ctx, logger, e, args)
	}
}

// runWithGetenv adapts a handler that reads its environment itself.
func runWithGetenv(fn func(context.Context, *slog.Logger, func(string) string, []string) error) commandFunc {
	return func(ctx context.Context, logger *slog.Logger, getenv func(string) string, _ env, args []string) error {
		return fn(ctx, logger, getenv, args)
	}
}

// runBare adapts a handler that needs only the logger.
func runBare(fn func(context.Context, *slog.Logger, []string) error) commandFunc {
	return func(ctx context.Context, logger *slog.Logger, _ func(string) string, _ env, args []string) error {
		return fn(ctx, logger, args)
	}
}

// runToStdout adapts a handler that writes to stdout.
func runToStdout(fn func(io.Writer, []string) error) commandFunc {
	return func(_ context.Context, _ *slog.Logger, _ func(string) string, _ env, args []string) error {
		return fn(os.Stdout, args)
	}
}

// runWithStdio adapts a handler that writes to both stdout and stderr.
func runWithStdio(fn func(context.Context, io.Writer, io.Writer, []string) error) commandFunc {
	return func(ctx context.Context, _ *slog.Logger, _ func(string) string, _ env, args []string) error {
		return fn(ctx, os.Stdout, os.Stderr, args)
	}
}
