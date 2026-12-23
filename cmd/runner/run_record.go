package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"cloud.google.com/go/firestore"

	"github.com/alvintoh/forge-wingman/internal/runner"
	"github.com/alvintoh/forge-wingman/internal/store"
)

// runRecord reads run runID's record, failing the run when the record is
// missing or its ticket cannot be built.
func runRecord(ctx context.Context, logger *slog.Logger, r runner.RecordReader, runID string) (runner.Record, error) {
	rec, err := runner.ReadRun(ctx, r, runID)
	var stopped *runner.StopError
	if errors.As(err, &stopped) {
		logger.Error("ticketUnavailable", "run", runID, "reason", string(stopped.Reason),
			"err", stopped.Err.Error())
		return runner.Record{}, fmt.Errorf("%w: %s", errRunFailed, stopped.Reason)
	}
	if err != nil {
		return runner.Record{}, err
	}
	return rec, nil
}

// Why a workflow job refuses a run row, as its log names it.
const (
	refusedRepositoryMismatch = "repository-mismatch"
	refusedRepositoryUnknown  = "repository-unknown"
)

// runRepositoryReader reads the repository a run was queued for.
type runRepositoryReader interface {
	RunRepository(ctx context.Context, id string) (string, error)
}

// ownRunClient is recordsClient for a job that may act only on its own repository's runs.
func ownRunClient(ctx context.Context, logger *slog.Logger, e env, runID string) (*firestore.Client, error) {
	fsc, err := recordsClient(ctx, e.project, runID)
	if err != nil {
		return nil, err
	}
	if err := checkRunRepository(ctx, logger, store.NewRecords(fsc), runID, e.repository); err != nil {
		_ = fsc.Close()
		return nil, err
	}
	return fsc, nil
}

// checkRunRepository refuses a run whose row does not name repository; each subcommand reports a missing row itself.
func checkRunRepository(ctx context.Context, logger *slog.Logger, runs runRepositoryReader, runID, repository string) error {
	queuedFor, err := runs.RunRepository(ctx, runID)
	if errors.Is(err, runner.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("reading run %s's repository: %w", runID, err)
	}
	var reason string
	switch {
	case queuedFor == "" || repository == "":
		reason = refusedRepositoryUnknown
	case !strings.EqualFold(queuedFor, repository):
		reason = refusedRepositoryMismatch
	default:
		return nil
	}
	logger.Error("runRefused", "run", runID, "reason", reason)
	return fmt.Errorf("%w: %s", errRunFailed, reason)
}

// recordsClient opens Firestore for a subcommand that reads or writes record runID.
func recordsClient(ctx context.Context, project, runID string) (*firestore.Client, error) {
	if !runner.ValidRunID(runID) {
		return nil, fmt.Errorf("run id %q cannot name a record", runID)
	}
	if project == "" {
		return nil, errors.New("GOOGLE_CLOUD_PROJECT is not set")
	}
	fsc, err := store.OpenFirestore(ctx, project)
	if err != nil {
		return nil, fmt.Errorf("firestore client: %w", err)
	}
	return fsc, nil
}
