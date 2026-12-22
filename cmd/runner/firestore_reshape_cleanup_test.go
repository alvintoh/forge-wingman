package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/alvintoh/forge-wingman/internal/store"
)

func TestCleanupCommandRefusesThenReportsReadyThenDeletes(t *testing.T) {
	if os.Getenv("FIRESTORE_EMULATOR_HOST") == "" {
		t.Skip("needs the Firestore emulator")
	}
	ctx := context.Background()
	project := "cleanup-cmd-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	env := map[string]string{"GOOGLE_CLOUD_PROJECT": project, "WINGMAN_ACCOUNT": "octo", "GITHUB_REPOSITORY_OWNER": "octo"}
	client, err := store.OpenFirestore(ctx, project)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()
	if _, err := client.Collection("dispatch").Doc("notice-n1").Set(ctx, map[string]any{"v": 1}); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&out, nil))
	do := func(args ...string) error {
		out.Reset()
		return run(ctx, logger, append([]string{"firestore-reshape-cleanup"}, args...), func(k string) string { return env[k] })
	}

	if err := do(); !errors.Is(err, store.ErrCleanupRefused) {
		t.Fatalf("err = %v, want ErrCleanupRefused with no counterpart", err)
	}
	if _, err := client.Collection("notices").Doc("n1").Set(ctx, map[string]any{"v": 1}); err != nil {
		t.Fatal(err)
	}
	if err := do("-dry-run"); err != nil || !strings.Contains(out.String(), "firestoreCleanupReady") || strings.Contains(out.String(), "NothingLeftToMove") {
		t.Fatalf("dry run err = %v, log %q; want Ready and not NothingLeftToMove", err, out.String())
	}
	if err := do(); err != nil {
		t.Fatal(err)
	}
	if err := do(); err != nil || !strings.Contains(out.String(), "firestoreCleanupNothingLeftToMove") {
		t.Fatalf("after the cleanup err = %v, log %q; want NothingLeftToMove", err, out.String())
	}
}
