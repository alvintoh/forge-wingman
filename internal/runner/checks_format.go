package runner

import (
	"context"
	"slices"
	"time"
)

// rewriteFormat names the format command when it is the failing gate. Its space
// keeps it apart from a gate named format, since no gate's name may hold one.
const rewriteFormat = "format command"

// formatLimit bounds the format command, so one that hangs leaves the round's
// gates their time.
const formatLimit = 5 * time.Minute

// FormatCommand is the command a checks file runs before generate and the gates
// of each round, in a gate's container, to format the files the run changed.
type FormatCommand struct {
	Argv []string `json:"argv"`
}

// runFormat runs cfg's format command on wt, whose pending files are changed.
// One that changed any other file is a StopFormatterOutsideDiff stop. One that
// failed only logs, since the gates report what it could not fix; it is the
// failing gate when it left the round no time for them. What failed before the
// command started, a package fetch, is returned as the round's result.
func runFormat(ctx context.Context, d BuildDeps, wt Worktree, changed []string) (string, string, error) {
	start := d.Now()
	gate, output, started, err := runRewrite(ctx, d.Checks, d.ChecksConfig, rewrite{
		name: rewriteFormat, argv: d.ChecksConfig.Format.Argv, limit: formatLimit,
		mayChange: func(name string) bool { return slices.Contains(changed, name) },
		outside:   "the format command changed files outside the run's diff",
	}, wt, false)
	d.Logger.Info("formatRan", "failed", gate != "", "durationMS", d.Now().Sub(start).Milliseconds(), "ran", started && err == nil)
	if gate == "" || err != nil || !started || ctx.Err() != nil {
		return gate, output, err
	}
	d.Logger.Warn("formatFailed", "output", printableTail(output, checkFeedbackLimit))
	return "", "", nil
}
