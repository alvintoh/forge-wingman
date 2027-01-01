package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"strconv"

	"github.com/alvintoh/forge-wingman/internal/runner"
)

func init() {
	registerCommand("workflow-push",
		"-base <sha> -head <sha>  decide whether the branch's push needs the App's Workflows permission",
		[]string{"GITHUB_OUTPUT"}, runWithEnv(workflowPush))
}

// workflowPush writes needed to $GITHUB_OUTPUT: whether the branch edits a
// workflow file base's checks file lets a build change, which only a token with
// the App's Workflows permission may push. For an edit it may not change it
// writes the stop's reason and detail and fails.
func workflowPush(ctx context.Context, logger *slog.Logger, e env, args []string) error {
	fs := flag.NewFlagSet("workflow-push", flag.ContinueOnError)
	base := fs.String("base", "", "the main commit the branch was rebased onto")
	head := fs.String("head", "", "the commit to push")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *base == "" || *head == "" {
		return errors.New("workflow-push needs -base and -head")
	}
	if e.output == "" {
		return errors.New("workflow-push needs GITHUB_OUTPUT")
	}
	needed, err := runner.PushesWorkflow(ctx, workRepo, *base, *head)
	var stop *runner.StopError
	if errors.As(err, &stop) {
		return errors.Join(err, writeOutputs(e.output, map[string]string{"stop_reason": string(stop.Reason), "stop_detail": stop.Err.Error()}))
	}
	if err != nil {
		return err
	}
	logger.Info("workflowPushJudged", "needed", needed)
	return writeOutputs(e.output, map[string]string{"needed": strconv.FormatBool(needed)})
}
