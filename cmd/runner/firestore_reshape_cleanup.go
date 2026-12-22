package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"slices"

	"github.com/alvintoh/forge-wingman/internal/store"
)

func init() {
	registerCommand("firestore-reshape-cleanup",
		"[-dry-run]  delete the old dispatch collection once every document has its counterpart at its new path, refusing otherwise",
		envProject, runWithEnv(firestoreReshapeCleanup))
}

// firestoreReshapeCleanup deletes the old dispatch collection — a manual
// operator action. It deletes only when every old document is present at its
// new path, and a dry run deletes nothing.
func firestoreReshapeCleanup(ctx context.Context, logger *slog.Logger, e env, args []string) error {
	fs := flag.NewFlagSet("firestore-reshape-cleanup", flag.ContinueOnError)
	dryRun := fs.Bool("dry-run", false, "report what a live run would delete and delete nothing")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := e.identity.CheckAccount(); err != nil {
		return err
	}
	if e.project == "" {
		return errors.New("GOOGLE_CLOUD_PROJECT is not set")
	}
	client, err := store.OpenFirestore(ctx, e.project)
	if err != nil {
		return fmt.Errorf("firestore client: %w", err)
	}
	defer func() { _ = client.Close() }()
	res, err := store.CleanupDispatch(ctx, client, *dryRun)
	kinds := make([]string, 0, len(res.Kinds))
	old := 0
	for kind, c := range res.Kinds {
		kinds = append(kinds, kind)
		old += c.Old
	}
	slices.Sort(kinds)
	for _, kind := range kinds {
		c := res.Kinds[kind]
		logger.Info("firestoreCleanupKind", "kind", kind, "old", c.Old, "atNew", c.AtNew, "dryRun", *dryRun)
	}
	for _, id := range res.Retired {
		logger.Info("firestoreCleanupRetired", "id", id, "dryRun", *dryRun)
	}
	for _, id := range res.Unmapped {
		logger.Info("firestoreCleanupUnmapped", "id", id)
	}
	if err != nil {
		return err
	}
	if n := res.OldCount(); n == 0 {
		logger.Info("firestoreCleanupNothingLeftToMove", "dryRun", *dryRun)
	} else if *dryRun {
		logger.Info("firestoreCleanupReady", "wouldDelete", n)
	}
	logger.Info("firestoreCleaned", "old", old, "retired", len(res.Retired), "deleted", res.Deleted, "dryRun", *dryRun)
	return nil
}
