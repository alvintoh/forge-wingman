package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"strings"

	"cloud.google.com/go/firestore"

	"github.com/alvintoh/forge-wingman/internal/store"
)

func init() {
	registerCommand("firestore-copy",
		"-from <database> -to <database> [-collections a,b] [-dry-run]  copy every document, subcollections included, between two databases of the project",
		envProject, runWithEnv(firestoreCopy))
}

// firestoreCopy copies one database of the project into another — a manual
// operator action, safe to repeat. It writes only the destination.
func firestoreCopy(ctx context.Context, logger *slog.Logger, e env, args []string) error {
	fs := flag.NewFlagSet("firestore-copy", flag.ContinueOnError)
	from := fs.String("from", "", "source database (required); the default database is named (default)")
	to := fs.String("to", "", "destination database (required)")
	collections := fs.String("collections", "", "comma-separated root collections; every root collection of the source when empty")
	dryRun := fs.Bool("dry-run", false, "count the documents and write nothing")
	if err := fs.Parse(args); err != nil {
		return err
	}
	var roots []string
	if *collections != "" {
		roots = strings.Split(*collections, ",")
	}
	opts := store.CopyOptions{From: *from, To: *to, Collections: roots, DryRun: *dryRun}
	if err := opts.Validate(); err != nil {
		return err
	}
	if err := e.identity.CheckAccount(); err != nil {
		return err
	}
	if e.project == "" {
		return errors.New("GOOGLE_CLOUD_PROJECT is not set")
	}
	src, err := firestore.NewClientWithDatabase(ctx, e.project, *from)
	if err != nil {
		return fmt.Errorf("firestore client for %q: %w", *from, err)
	}
	defer func() { _ = src.Close() }()
	dst, err := firestore.NewClientWithDatabase(ctx, e.project, *to)
	if err != nil {
		return fmt.Errorf("firestore client for %q: %w", *to, err)
	}
	defer func() { _ = dst.Close() }()
	res, err := store.CopyDatabase(ctx, src, dst, opts)
	for _, p := range res.Paths {
		logger.Info("firestoreCopyPath", "path", p.Path, "documents", p.Documents)
	}
	if err != nil {
		return err
	}
	logger.Info("firestoreCopied", "from", *from, "to", *to, "collections", len(res.Paths),
		"documents", res.Documents(), "dryRun", *dryRun, "verified", !*dryRun)
	return nil
}
