package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"time"

	"github.com/alvintoh/forge-wingman/internal/runner"
)

func init() {
	registerCommand("fix-push",
		"-pr <n> -branch <b> -expected <sha> -bundle <path> [-repo <dir>] [-remote <name>]  check a fix round's bundle and push its one commit to the PR's branch under a lease",
		nil, runWithGetenv(fixPush))
}

// fixPushTimeout bounds the whole push: the checks, the head read and git.
const fixPushTimeout = 5 * time.Minute

// fixPushReasonError is the reason reported for a failure that is not a refusal.
const fixPushReasonError = "error"

// fixPush pushes a fix round's bundle onto the pull request's branch when it
// passes runner.FixPush's checks, and reports pushed, sha, reason and detail to
// the step. It needs no cloud project: the pull request's head is read from
// GitHub and the push uses the checkout's own credential. A refusal fails the
// step after its outputs are written.
func fixPush(ctx context.Context, logger *slog.Logger, getenv func(string) string, args []string) error {
	return pushChecked(ctx, logger, getenv, "fix-push", args, func(ctx context.Context, _ int, in runner.FixPushInput) (string, error) {
		return runner.FixPush(ctx, in)
	})
}

// pushChecked runs name, a command that pushes a bundle onto an open pull
// request's branch, with the checks push makes.
func pushChecked(ctx context.Context, logger *slog.Logger, getenv func(string) string, name string, args []string,
	push func(ctx context.Context, number int, in runner.FixPushInput) (string, error)) error {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	number := fs.Int("pr", 0, "the pull request the bundle was made for")
	branch := fs.String("branch", "", "the pull request's branch")
	expected := fs.String("expected", "", "the head sha the bundle was made from")
	bundle := fs.String("bundle", "", "the bundle to push")
	repo := fs.String("repo", ".", "the checkout to push from")
	remote := fs.String("remote", "origin", "the remote to push to")
	if err := fs.Parse(args); err != nil {
		return err
	}
	output := getenv("GITHUB_OUTPUT")
	if *number <= 0 {
		return finishFixPush(logger, output, "", fmt.Errorf("%s needs -pr", name))
	}
	gh := jobPullRequests(getenv)
	ctx, cancel := context.WithTimeout(ctx, fixPushTimeout)
	defer cancel()
	sha, err := push(ctx, *number, runner.FixPushInput{
		Repo:     *repo,
		Bundle:   *bundle,
		Branch:   *branch,
		Expected: *expected,
		Remote:   *remote,
		Secrets:  fixPushSecrets(logger, getenv),
		Head: func(ctx context.Context) (runner.FixPushHead, error) {
			p, err := gh.pull(ctx, *number)
			return runner.FixPushHead{Ref: p.Head.Ref, SHA: p.Head.SHA, Merged: p.Merged,
				NotReady: p.State != "open" || p.Draft, Base: p.Base.Ref, AutoMerge: p.AutoMerge != nil}, err
		},
	})
	return finishFixPush(logger, output, sha, err)
}

// fixPushSecrets are the credential values the push job holds: each plan's key
// and its own GitHub token. When none is set only the token shapes are checked,
// which is logged so the gap is visible.
func fixPushSecrets(logger *slog.Logger, getenv func(string) string) []string {
	secrets := append(runner.HarnessSecrets(getenv), getenv("GH_TOKEN"))
	for _, s := range secrets {
		if s != "" {
			return secrets
		}
	}
	logger.Warn("fixPushSecretsUnset", "reason", "no-secret-values")
	return secrets
}

// finishFixPush reports a push to the step that reads it: pushed, the sha when
// pushed, and the reason and detail when it was not. A pull request that merged,
// closed or went back to a draft, or a branch that moved, before the push stops the loop: nothing was pushed, the
// reason stays empty so the record step does not read a refusal, and the detail
// and the log name the stop. Any other failure is a failed step, logged once here.
func finishFixPush(logger *slog.Logger, output, sha string, err error) error {
	var refusal *runner.FixPushRefusal
	if errors.As(err, &refusal) && refusal.Reason == runner.FixPushMerged {
		logger.Info("fixPushMerged", "reason", string(refusal.Reason), "detail", refusal.Detail)
		return writeFixPushOutputs(output, false, "", "", runner.FixPushMergedNote+refusal.Detail)
	}
	if refusal != nil && (refusal.Reason == runner.FixPushHeadMoved || refusal.Reason == runner.FixPushLeaseLost) {
		logger.Info("fixPushBranchMoved", "reason", string(refusal.Reason), "detail", refusal.Detail)
		return writeFixPushOutputs(output, false, "", "", runner.FixPushMovedNote+refusal.Detail)
	}
	if refusal != nil && refusal.Reason == runner.FixPushNotReady {
		logger.Info("fixPushNotReady", "detail", refusal.Detail)
		return writeFixPushOutputs(output, false, "", "", refusal.Detail)
	}
	if err == nil {
		logger.Info("fixPushPushed", "sha", sha)
		return writeFixPushOutputs(output, true, sha, "", "")
	}
	reason, detail := fixPushReasonError, err.Error()
	if refusal != nil {
		reason, detail = string(refusal.Reason), refusal.Detail
	}
	logger.Error("fixPushNotPushed", "reason", reason, "err", err)
	return errors.Join(fmt.Errorf("%w: %w", errRunFailed, err), writeFixPushOutputs(output, false, "", reason, detail))
}

// writeFixPushOutputs writes the push step's outputs in one append: whether it
// pushed, the sha when it did, and the reason and detail when it did not.
func writeFixPushOutputs(output string, pushed bool, sha, reason, detail string) error {
	if output == "" {
		return nil
	}
	return appendFile(output, fmt.Sprintf("pushed=%t\nsha=%s\nreason=%s\n%s", pushed, sha, reason, multilineRecord("detail", detail)))
}
