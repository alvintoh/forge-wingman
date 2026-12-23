package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/alvintoh/forge-wingman/internal/store"
)

func init() {
	registerCommand("auto-merge",
		"[-repo <owner/name>] [-mode on|off]  print the auto-merge switch and every saved repository choice, or set one",
		envProject, runWithEnv(autoMergeSwitch))
}

const (
	modeOn  = "on"
	modeOff = "off"
)

// autoMergeSwitchStore is the stored auto-merge settings the subcommand reads and sets.
type autoMergeSwitchStore interface {
	Read(ctx context.Context) (store.AutoMergeSetting, error)
	SetEnabled(ctx context.Context, enabled bool, at time.Time) error
	SetRepositoryEnabled(ctx context.Context, repository string, enabled bool, at time.Time) error
}

// autoMergeSwitch prints the auto-merge settings, or with -mode sets the switch
// or, with -repo, that repository's choice for the next pr-meta. Its account
// check only guards against a run on the wrong account by mistake: Firestore IAM
// decides who may set it.
func autoMergeSwitch(ctx context.Context, logger *slog.Logger, e env, args []string) error {
	fs := flag.NewFlagSet("auto-merge", flag.ContinueOnError)
	mode := fs.String("mode", "", "on or off; omitted, the switch is left as it is")
	repo := fs.String("repo", "", "the repository, as owner/name, whose choice is set")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q: use -mode %s or -mode %s", fs.Arg(0), modeOn, modeOff)
	}
	modeGiven, repoGiven := false, false
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "mode":
			modeGiven = true
		case "repo":
			repoGiven = true
		}
	})
	if err := e.identity.CheckAccount(); err != nil {
		return err
	}
	if modeGiven && *mode != modeOn && *mode != modeOff {
		return fmt.Errorf("-mode %q is not %s or %s", *mode, modeOn, modeOff)
	}
	if repoGiven && !store.ValidRepository(*repo) {
		return fmt.Errorf("-repo %q is not owner/name", *repo)
	}
	if repoGiven && !modeGiven {
		return errors.New("-repo needs -mode on or off")
	}
	if e.project == "" {
		return errors.New("GOOGLE_CLOUD_PROJECT is not set")
	}
	fsc, err := store.OpenFirestore(ctx, e.project)
	if err != nil {
		return fmt.Errorf("firestore client: %w", err)
	}
	defer func() { _ = fsc.Close() }()
	repository := ""
	if repoGiven {
		repository = *repo
	}
	return runAutoMergeSwitch(ctx, logger, os.Stdout, store.NewAutoMergeSwitches(fsc), *mode, modeGiven, time.Now(), repository)
}

// runAutoMergeSwitch sets the switch or one repository's choice when given, and
// otherwise prints the settings as stored.
func runAutoMergeSwitch(ctx context.Context, logger *slog.Logger, out io.Writer, s autoMergeSwitchStore, mode string, modeGiven bool, at time.Time, repository ...string) error {
	if !modeGiven {
		setting, err := s.Read(ctx)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(out, autoMergeSettingWords(setting))
		return err
	}
	if len(repository) > 0 && repository[0] != "" {
		if err := s.SetRepositoryEnabled(ctx, repository[0], mode == modeOn, at); err != nil {
			return err
		}
		logger.Info("autoMergeSwitchSet", "mode", mode, "repo", repository[0])
		return nil
	}
	if err := s.SetEnabled(ctx, mode == modeOn, at); err != nil {
		return err
	}
	logger.Info("autoMergeSwitchSet", "mode", mode)
	return nil
}

// autoMergeSettingWords prints the settings as the command's one line: the
// switch, every saved repository choice sorted by repository, and the escaped
// PR while one holds auto-merge off.
func autoMergeSettingWords(s store.AutoMergeSetting) string {
	word := modeOff
	if s.Enabled {
		word = modeOn
	}
	line := word
	repositories := make([]string, 0, len(s.Repositories))
	for repo := range s.Repositories {
		repositories = append(repositories, repo)
	}
	slices.SortFunc(repositories, func(a, b string) int {
		return strings.Compare(repositoryName(a), repositoryName(b))
	})
	for _, key := range repositories {
		choice := modeOff
		if s.Repositories[key] {
			choice = modeOn
		}
		line += fmt.Sprintf(", %s %s", repositoryName(key), choice)
	}
	if s.Escaped.PR > 0 {
		line += fmt.Sprintf(", escaped %s#%d until switched on again", s.Escaped.Repo, s.Escaped.PR)
	}
	return line
}

// repositoryName is a repository as the command prints it from its settings key.
func repositoryName(key string) string {
	return strings.ReplaceAll(key, "~", "/")
}
