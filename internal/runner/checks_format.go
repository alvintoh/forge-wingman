package runner

import (
	"context"
	"slices"
	"time"
)

// rewriteFormat names the format command in its own output. A gate may use it too.
const rewriteFormat = "format"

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
// failing gate when it left the round no time for them.
func runFormat(ctx context.Context, d BuildDeps, wt Worktree, changed []string) (gate, output string, err error) {
	start := d.Now()
	gate, output, err = runRewrite(ctx, d.Checks, d.ChecksConfig, rewrite{
		name: rewriteFormat, argv: d.ChecksConfig.Format.Argv, limit: formatLimit,
		mayChange: func(name string) bool { return slices.Contains(changed, name) },
		outside:   "the format command changed files outside the run's diff",
	}, wt, false)
	d.Logger.Info("formatRan", "failed", gate != "", "durationMS", d.Now().Sub(start).Milliseconds(), "ran", err == nil)
	if gate == "" || err != nil || ctx.Err() != nil {
		return gate, output, err
	}
	d.Logger.Warn("formatFailed", "output", printableTail(output, checkFeedbackLimit))
	return "", "", nil
}
