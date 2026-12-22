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
	registerCommand("firestore-reshape",
		"[-dry-run]  copy each document of the dispatch collection to the collection of its kind in the app database, never overwriting or deleting",
		envProject, runWithEnv(firestoreReshape))
}

// firestoreReshape copies the dispatch collection to the paths each kind lives
// at now — a manual operator action, safe to repeat. It writes only new
// documents and deletes nothing.
func firestoreReshape(ctx context.Context, logger *slog.Logger, e env, args []string) error {
	fs := flag.NewFlagSet("firestore-reshape", flag.ContinueOnError)
	dryRun := fs.Bool("dry-run", false, "count what would be copied and write nothing")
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
	res, err := store.ReshapeDispatch(ctx, client, *dryRun)
	kinds := make([]string, 0, len(res.Kinds))
	for kind := range res.Kinds {
		kinds = append(kinds, kind)
	}
	slices.Sort(kinds)
	for _, kind := range kinds {
		c := res.Kinds[kind]
		logger.Info("firestoreReshapeKind", "kind", kind, "found", c.Found, "copied", c.Copied, "present", c.Present, "after", c.After, "dryRun", *dryRun)
	}
	for _, id := range res.Unmapped {
		logger.Info("firestoreReshapeUnmapped", "id", id)
	}
	if err != nil {
		return err
	}
	logger.Info("firestoreReshaped", "kinds", len(kinds), "unmapped", len(res.Unmapped), "dryRun", *dryRun, "verified", !*dryRun)
	return nil
}
