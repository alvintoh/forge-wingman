package main

import (
	"context"
	"flag"
	"log/slog"
	"time"

	"github.com/alvintoh/forge-wingman/internal/store"
)

func init() {
	registerCommand("requeue",
		"-run-id <id> [-replan]  return a stopped, abandoned or withdrawn run to the queue for another attempt; with -replan a planned or queued run still to be dispatched is accepted too, and the run is planned again from the ticket as it reads now",
		envProject, runWithEnv(requeue))
}

// requeue returns a run that has ended to the queue, so its ticket is attempted
// again — a manual operator action, never automatic. With -replan it returns a
// run to be planned again, discarding the plan its old ticket produced. Its
// account check only guards against a run on the wrong account by mistake:
// Firestore IAM decides who may requeue.
func requeue(ctx context.Context, logger *slog.Logger, e env, args []string) error {
	fs := flag.NewFlagSet("requeue", flag.ContinueOnError)
	runID := fs.String("run-id", "", "run to return to the queue")
	replan := fs.Bool("replan", false, "plan the run again from the ticket as it reads now")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := e.identity.CheckAccount(); err != nil {
		return err
	}
	fsc, err := recordsClient(ctx, e.project, *runID)
	if err != nil {
		return err
	}
	defer func() { _ = fsc.Close() }()
	queue := store.NewQueue(fsc)
	requeueRun := queue.Requeue
	if *replan {
		requeueRun = queue.RequeueForReplan
	}
	res, err := requeueRun(ctx, *runID, time.Now())
	if err != nil {
		return err
	}
	logger.Info("runRequeued", "run", *runID, "attempt", res.Attempt, "state", res.State, "replan", *replan)
	restoreTicketState(ctx, logger, e.project, *runID, res.TicketState)
	return nil
}
