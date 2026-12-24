package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"time"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
	"github.com/alvintoh/forge-wingman/internal/store"
)

// pullReadTimeout bounds the one GitHub read a replan of a run naming a pull
// request makes, so an unanswered read refuses the replan instead of hanging it.
const pullReadTimeout = 15 * time.Second

func init() {
	registerCommand("requeue",
		"-run-id <id> [-replan]  return a stopped, abandoned or withdrawn run to the queue for another attempt; a requeued run whose ticket is not delegated to the runner is withdrawn again by the next poll, so delegate the ticket first; with -replan a planned or queued run still to be dispatched is accepted too, the run is planned again from the ticket as it reads now, and a run naming a pull request is replanned only once GH_TOKEN reads it closed or merged",
		envProject, requeue)
}

// requeue returns a run that has ended to the queue, so its ticket is attempted
// again — a manual operator action, never automatic. With -replan it returns a
// run to be planned again, discarding the plan its old ticket produced. Its
// account check only guards against a run on the wrong account by mistake:
// Firestore IAM decides who may requeue.
func requeue(ctx context.Context, logger *slog.Logger, getenv func(string) string, e env, args []string) error {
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
	var res store.RequeueResult
	if *replan {
		read := pullOpen(getenv("GITHUB_API_URL"), getenv("GH_TOKEN"), pullReadTimeout)
		res, err = queue.RequeueForReplan(ctx, *runID, time.Now(), read)
	} else {
		res, err = queue.Requeue(ctx, *runID, time.Now())
	}
	if err != nil {
		return err
	}
	logger.Info("runRequeued", "run", *runID, "attempt", res.Attempt, "state", res.State, "replan", *replan)
	restoreTicketState(ctx, logger, e.project, *runID, res.TicketState)
	return nil
}

// errNoGitHubToken reports a replan that has to read a pull request with no
// token to read it with.
var errNoGitHubToken = errors.New("GH_TOKEN is not set")

// pullOpen reads, within timeout, whether the pull request a run's row names is
// open, through the REST root api with token.
func pullOpen(api, token string, timeout time.Duration) store.PullOpen {
	return func(ctx context.Context, prURL string) (bool, error) {
		if token == "" {
			return false, errNoGitHubToken
		}
		repo, number, err := dispatcher.ParsePullURL(prURL)
		if err != nil {
			return false, err
		}
		ctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		p, err := pullRequests{API: api, Token: token, Repo: repo}.pull(ctx, number)
		if err != nil {
			return false, err
		}
		return p.State == "open", nil
	}
}
