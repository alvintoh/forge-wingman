package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"
)

func init() {
	registerCommand("note-fix-rounds",
		"-pr <n> -author <login> [-state <path>]  name the workflow edits the fix rounds dropped in one PR comment",
		nil, runWithGetenv(noteFixRounds))
}

const (
	// noteFixRoundsTimeout bounds the comment's reads and its write.
	noteFixRoundsTimeout = 2 * time.Minute
	fixRoundsNoteMarker  = "<!-- wingman-fix-rounds-dropped -->"
)

// noteFixRounds comments on the pull request with the workflow edits its fix
// rounds dropped, which the body was written too early to name. author is the
// login the token comments as: only its own marked comment is edited, so a
// marker anyone else posted is left alone. Rounds that dropped nothing, or wrote
// no state, make no request.
func noteFixRounds(ctx context.Context, logger *slog.Logger, getenv func(string) string, args []string) error {
	fs := flag.NewFlagSet("note-fix-rounds", flag.ContinueOnError)
	number := fs.Int("pr", 0, "the pull request the rounds ran on")
	author := fs.String("author", "", "the login the token comments as")
	statePath := fs.String("state", "", "the state the last round wrote, empty when none did")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *number <= 0 {
		return errors.New("note-fix-rounds needs -pr")
	}
	if strings.TrimSuffix(*author, "[bot]") == "" {
		return errors.New("note-fix-rounds needs -author")
	}
	if *statePath == "" {
		logger.Info("fixRoundsNoteSkipped", "pr", *number, "reason", "no-state")
		return nil
	}
	state, err := readFixState(*statePath)
	if err != nil {
		return err
	}
	note := state.WorkflowChangesNote()
	if note == "" {
		logger.Info("fixRoundsNoteSkipped", "pr", *number, "reason", "nothing-dropped")
		return nil
	}
	body := fixRoundsNoteMarker + "\n### Fix rounds dropped workflow edits\n\n" + note

	gh := pullRequests{API: getenv("GITHUB_API_URL"), Token: getenv("GH_TOKEN"), Repo: getenv("GITHUB_REPOSITORY"),
		Client: &http.Client{Timeout: prReviewRequestTimeout}}
	ctx, cancel := context.WithTimeout(ctx, noteFixRoundsTimeout)
	defer cancel()
	comments, err := gh.comments(ctx, *number)
	if err != nil {
		return fmt.Errorf("reading the comments of pull request %d: %w", *number, err)
	}
	i := slices.IndexFunc(comments, func(c comment) bool {
		return c.User.Login == *author && strings.HasPrefix(c.Body, fixRoundsNoteMarker)
	})
	if i >= 0 {
		err = gh.editComment(ctx, comments[i].ID, body)
	} else {
		err = gh.createComment(ctx, *number, body)
	}
	if err != nil {
		return fmt.Errorf("commenting on pull request %d: %w", *number, err)
	}
	logger.Info("fixRoundsNotePosted", "pr", *number, "files", len(state.WorkflowChanges), "edited", i >= 0)
	return nil
}
