package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
	"github.com/alvintoh/forge-wingman/internal/runner"
)

func init() {
	registerCommand("repair-pull",
		"-pr-url <url> -out <dir> [-repo <dir>]  check an open pull request may be repaired and bundle its branch and main for rebase-repair",
		nil, runWithGetenv(repairPull))
	registerCommand("repair-push",
		"-pr <n> -branch <b> -expected <sha> -bundle <path> [-repo <dir>] [-remote <name>]  check a repaired branch and push it to its open pull request under a lease",
		nil, runWithGetenv(repairPush))
}

// repairPull checks the run's open pull request and bundles what its repair
// starts from. One that closed, went back to a draft or no longer conflicts needs
// no repair: the step succeeds with conflict=false, which skips the later jobs.
func repairPull(ctx context.Context, logger *slog.Logger, getenv func(string) string, args []string) error {
	fs := flag.NewFlagSet("repair-pull", flag.ContinueOnError)
	prURL := fs.String("pr-url", "", "the page of the pull request, as the run recorded it")
	out := fs.String("out", "", "directory to write the bundles to")
	repo := fs.String("repo", ".", "a whole checkout of main")
	if err := fs.Parse(args); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, fixPushTimeout)
	defer cancel()
	gh := jobPullRequests(getenv)
	owner, number, err := dispatcher.ParsePullURL(*prURL)
	if err != nil {
		return fmt.Errorf("the run records no pull request to repair: %w", err)
	}
	if !strings.EqualFold(owner, gh.Repo) {
		return fmt.Errorf("the run's pull request is in %s, not %s", owner, gh.Repo)
	}
	p, err := gh.pull(ctx, number)
	if err != nil {
		return err
	}
	unneeded := func(reason string) error {
		logger.Info("pullRepairUnneeded", "pr", number, "reason", reason)
		return writeOutputs(getenv("GITHUB_OUTPUT"), map[string]string{"conflict": "false"})
	}
	switch {
	case p.State != "open" || p.Draft:
		return unneeded("not-ready")
	case p.Head.Repo == nil || !strings.EqualFold(p.Head.Repo.FullName, gh.Repo):
		return errors.New("the pull request's branch is in another repository")
	case p.Base.Ref != runner.DefaultRepairBase:
		return fmt.Errorf("the pull request is against %s, not %s", p.Base.Ref, runner.DefaultRepairBase)
	}
	prepared, err := runner.PreparePullRepair(ctx, runner.PullRepairInput{Repo: *repo, Branch: p.Head.Ref, Expected: p.Head.SHA, OutDir: *out, GitHubMade: gh.githubMade})
	if err != nil {
		if refusal := (*runner.FixPushRefusal)(nil); errors.As(err, &refusal) {
			// An annotation is the one thing this job leaves that the poll reads back.
			_, _ = fmt.Fprintf(os.Stdout, "::error::%s%s\n", runner.RepairRefusedNote, refusal.Reason)
		}
		logger.Error("pullRepairRefused", "pr", number, "err", err)
		return fmt.Errorf("%w: %w", errRunFailed, err)
	}
	if !prepared.Conflicts {
		return unneeded("no-conflict")
	}
	logger.Info("pullRepairReady", "pr", number, "head", p.Head.SHA)
	return writeOutputs(getenv("GITHUB_OUTPUT"), map[string]string{
		"conflict": "true", "number": strconv.Itoa(number), "branch": p.Head.Ref, "branch_run": prepared.BranchRun, "head": p.Head.SHA,
	})
}

// repairPush pushes a repaired branch when it passes runner.PullRepairPush's
// checks, and reports as fix-push does. It then says on the pull request which
// files an agent resolved.
func repairPush(ctx context.Context, logger *slog.Logger, getenv func(string) string, args []string) error {
	var noteErr error
	err := pushChecked(ctx, logger, getenv, "repair-push", args, func(ctx context.Context, number int, in runner.FixPushInput) (string, error) {
		gh := jobPullRequests(getenv)
		in.GitHubMade = gh.githubMade
		pushed, err := runner.PullRepairPush(ctx, in)
		if note := pushed.Note(); err == nil && note != "" {
			if noteErr = gh.createComment(ctx, number, note); noteErr != nil {
				logger.Error("pullRepairNotNoted", "pr", number, "sha", pushed.SHA, "err", noteErr)
				noteErr = fmt.Errorf("%w: saying what the repair resolved: %w", errRunFailed, noteErr)
			}
		}
		return pushed.SHA, err
	})
	return errors.Join(err, noteErr)
}

func jobPullRequests(getenv func(string) string) pullRequests {
	return pullRequests{API: getenv("GITHUB_API_URL"), Token: getenv("GH_TOKEN"), Repo: getenv("GITHUB_REPOSITORY"),
		Client: &http.Client{Timeout: prReviewRequestTimeout}}
}
