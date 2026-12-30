package store

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"cloud.google.com/go/firestore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
	"github.com/alvintoh/forge-wingman/internal/runner"
)

// The fields a retry records on the run row, outside runner.Record so Finalize
// leaves them: the owner's note for the attempt, that the attempt carries one,
// and who retried it. A requeue that is not the retry or an automatic one drops
// all three.
const (
	operatorNoteField     = "operator_note"
	operatorAssistedField = "operator_assisted"
	retriedByField        = "retried_by"
	// archivedAtField and supersededByAttemptField mark an archived attempt: when it
	// was copied and the attempt that replaced it.
	archivedAtField          = "archived_at"
	supersededByAttemptField = "superseded_by_attempt"
	// attemptsCollection holds a run's ended attempts, one document per attempt
	// numbered as the row's attempt field is, from 0.
	attemptsCollection = "attempts"
)

// The reasons RetryWithNote refuses, beside the ones Requeue has.
var (
	// ErrAttemptMoved reports a run that is no longer on the attempt the owner saw.
	ErrAttemptMoved = errors.New("run is no longer on the attempt it was retried from")
	// ErrRunMerged reports a run whose PR is merged, which a retry cannot replace.
	ErrRunMerged = errors.New("run's PR is already merged")
	// ErrRunNoChanges reports a run that found nothing to change, which a note would not change.
	ErrRunNoChanges = errors.New("run made no changes")
	// ErrNoteInvalid reports a note that is blank, too long, not UTF-8 or holding a NUL.
	ErrNoteInvalid = errors.New("the note is blank or cannot be carried in a ticket")
	// ErrActorMissing reports a retry made with no signed-in owner to record.
	ErrActorMissing = errors.New("a retry records who made it")

	errRetryApplied = errors.New("the retry was already applied")
)

// clearNote deletes the note fields, for every requeue that is not a retry or an
// automatic one.
func clearNote() []firestore.Update {
	return []firestore.Update{
		{Path: operatorNoteField, Value: firestore.Delete},
		{Path: operatorAssistedField, Value: firestore.Delete},
		{Path: retriedByField, Value: firestore.Delete},
	}
}

// archiveRef is the document the ended attempt n of the run at rowRef is archived to.
func archiveRef(rowRef *firestore.DocumentRef, n int) *firestore.DocumentRef {
	return rowRef.Collection(attemptsCollection).Doc(fmt.Sprint(n))
}

// archivedAttempt is the row as the ended attempt left it, marked with the
// attempt that replaces it and when it was archived.
func archivedAttempt(row map[string]any, next int, at time.Time) map[string]any {
	archive := maps.Clone(row)
	archive[supersededByAttemptField] = next
	archive[archivedAtField] = at
	return archive
}

// RetryRequest is an owner's retry of a stopped run. ExpectedAttempt is the
// attempt the owner saw, so a retry of a run that has moved on is refused, and
// SupersedePR the number of the open draft PR the new attempt replaces, zero
// when the ended attempt opened none.
type RetryRequest struct {
	Note            string
	Actor           string
	ExpectedAttempt int
	SupersedePR     int
}

// RetryResult is the attempt a retry put the run back as, and whether the
// request had already been applied.
type RetryResult struct {
	Attempt int
	Already bool
}

// RetryWithNote returns a run that ended, or whose PR is a draft, to the queue as
// its next attempt for the owner's note. The attempt that ended is archived
// first, in the same transaction, and the new one is queued rather than planned,
// so its plan is made again with the note in view.
//
// It refuses what Requeue refuses, and an abandoned run, a merged one, one the
// owner cancelled, one that made no changes and one that has moved off
// req.ExpectedAttempt. Repeating a retry already applied (same attempt, note and
// actor) reports it as such, so a request the owner's client sent twice moves the
// run once.
func (q *Queue) RetryWithNote(ctx context.Context, runID string, req RetryRequest, at time.Time) (RetryResult, error) {
	if strings.TrimSpace(req.Note) == "" || !runner.ValidNote(req.Note) {
		return RetryResult{}, ErrNoteInvalid
	}
	if strings.TrimSpace(req.Actor) == "" {
		return RetryResult{}, ErrActorMissing
	}
	res, err := q.requeue(ctx, runID, at, requeueOptions{keepNote: true, archive: true},
		func(row map[string]any, attempt int) (string, []firestore.Update, error) {
			if rowAttempt(row) == req.ExpectedAttempt+1 && str(row, operatorNoteField) == req.Note && str(row, retriedByField) == req.Actor {
				return "", nil, errRetryApplied
			}
			switch {
			case rowAttempt(row) != req.ExpectedAttempt:
				return "", nil, ErrAttemptMoved
			case mergedRow(row):
				return "", nil, ErrRunMerged
			case cancelledRow(row), removedRow(row):
				return "", nil, ErrRunCancelled
			case str(row, outcomeField) == string(runner.OutcomeNoChanges):
				return "", nil, ErrRunNoChanges
			case str(row, stateField) == stateAbandoned:
				return "", nil, ErrRunAbandoned
			}
			if _, err := requeueState(row); err != nil {
				return "", nil, err
			}
			return stateQueued, append([]firestore.Update{
				{Path: operatorNoteField, Value: req.Note},
				{Path: operatorAssistedField, Value: true},
				{Path: retriedByField, Value: req.Actor},
			}, supersedeUpdates(row, attempt, req.SupersedePR, true)...), nil
		})
	if errors.Is(err, errRetryApplied) {
		return RetryResult{Attempt: req.ExpectedAttempt + 1, Already: true}, nil
	}
	if err != nil {
		return RetryResult{}, fmt.Errorf("retrying run %s with a note: %w", runID, err)
	}
	return RetryResult{Attempt: res.Attempt}, nil
}

// OperatorNote reads the owner's note for runID's current attempt, empty when it
// carries none.
func (q *Queue) OperatorNote(ctx context.Context, runID string) (string, error) {
	row, err := q.row(ctx, runID)
	if err != nil {
		return "", err
	}
	return str(row, operatorNoteField), nil
}

// row reads runID's whole row.
func (q *Queue) row(ctx context.Context, runID string) (map[string]any, error) {
	snap, err := q.client.Collection(runsCollection).Doc(runID).Get(ctx)
	if status.Code(err) == codes.NotFound {
		return nil, fmt.Errorf("%s: %w", runID, runner.ErrRecordNotFound)
	}
	if err != nil {
		return nil, err
	}
	return snap.Data(), nil
}

// retriedAwaitingClaim reports whether row is an owner's retry whose attempt
// still waits to be claimed: the retry's actor is on it, and it is in a state a
// poll claims from. Whether it holds a plan does not matter.
func retriedAwaitingClaim(row map[string]any) bool {
	return str(row, retriedByField) != "" && slices.Contains(candidateStates, str(row, stateField))
}

// RetryAwaitingClaim reports whether runID is an owner's retry whose attempt
// still waits to be claimed; an absent run is not.
func (q *Queue) RetryAwaitingClaim(ctx context.Context, runID string) (bool, error) {
	snap, err := q.client.Collection(runsCollection).Doc(runID).Get(ctx)
	if status.Code(err) == codes.NotFound {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("reading whether run %s is a retry: %w", runID, err)
	}
	return retriedAwaitingClaim(snap.Data()), nil
}

// RefreshRetriedModels sets the model labels of a run the owner retried to m
// while its attempt waits to be claimed, so the claim and the run's ticket job
// read the models the ticket names now. Where m names no build model, the one
// an earlier claim chose for the run stays with its reason, even if the
// ticket's size has since changed: a retry keeps its first claim's model. Where
// m names one, the chosen model is forgotten, so a later retry with no label
// chooses again, and the reason becomes dispatcher.ReasonNamedByTicket. A run
// left with no build model drops the label's reason for the claim to give its
// own. It returns the labels the run then holds, zero for any other run, and
// whether it changed the row; a run already naming them is left untouched.
func (q *Queue) RefreshRetriedModels(ctx context.Context, runID string, m runner.ModelLabels) (runner.ModelLabels, bool, error) {
	var effective runner.ModelLabels
	changed, err := q.updateRetried(ctx, runID, func(row map[string]any) []firestore.Update {
		effective = m
		chosen := str(row, chosenModelField)
		var updates []firestore.Update
		if effective.Build == "" {
			effective.Build = chosen
		} else if chosen != "" {
			updates = append(updates, firestore.Update{Path: chosenModelField, Value: firestore.Delete})
		}
		if !sameModels(modelLabelsOf(row), effective) {
			updates = append(updates, firestore.Update{Path: modelLabelsField, Value: effective})
		}
		switch {
		case m.Build != "":
			updates = append(updates, modelReasonUpdates(row, dispatcher.ReasonNamedByTicket, "")...)
		case effective.Build == "":
			updates = append(updates, modelReasonUpdates(row, "", "")...)
		}
		return updates
	})
	if err != nil {
		return runner.ModelLabels{}, false, fmt.Errorf("refreshing the models of retried run %s: %w", runID, err)
	}
	return effective, changed, nil
}

// ClearChosenModel drops the build model a claim chose for a run the owner
// retried, while its attempt waits to be claimed, so the next claim chooses
// again and records its own reason. The build label goes with it only while it
// is still that model; the chosen model's reason and rates version always do.
// It reports whether the run held a chosen model; any other run is left
// untouched.
func (q *Queue) ClearChosenModel(ctx context.Context, runID string) (bool, error) {
	cleared, err := q.updateRetried(ctx, runID, func(row map[string]any) []firestore.Update {
		chosen := str(row, chosenModelField)
		if chosen == "" {
			return nil
		}
		updates := append([]firestore.Update{{Path: chosenModelField, Value: firestore.Delete}}, modelReasonUpdates(row, "", "")...)
		if buildModel(row) == chosen {
			updates = append(updates, firestore.Update{FieldPath: firestore.FieldPath{modelLabelsField, "build"}, Value: firestore.Delete})
		}
		return updates
	})
	if err != nil {
		return false, fmt.Errorf("clearing the chosen model of retried run %s: %w", runID, err)
	}
	return cleared, nil
}

// StopRetried ends the attempt of a run the owner retried, while it waits to be
// claimed, on reason with detail, and reports whether it did. The run is left
// stopped for the owner, who can retry it again; any other run is left untouched.
func (q *Queue) StopRetried(ctx context.Context, runID string, reason runner.StopReason, detail string, at time.Time) (bool, error) {
	stopped, err := q.updateRetried(ctx, runID, func(map[string]any) []firestore.Update {
		return []firestore.Update{
			{Path: stateField, Value: stateStopped},
			{Path: outcomeField, Value: string(runner.OutcomeStopped)},
			{Path: buildOutcomeField, Value: string(runner.OutcomeStopped)},
			{Path: stopReasonField, Value: string(reason)},
			{Path: stopDetailField, Value: detail},
			{Path: updatedAtField, Value: at},
		}
	})
	if err != nil {
		return false, fmt.Errorf("stopping retried run %s: %w", runID, err)
	}
	return stopped, nil
}

// updateRetried applies the updates decide returns to runID's row in one
// transaction, only while the row is a retry waiting to be claimed, and reports
// whether it wrote them. An absent row, any other row, and no updates write
// nothing.
func (q *Queue) updateRetried(ctx context.Context, runID string, decide func(row map[string]any) []firestore.Update) (bool, error) {
	rowRef := q.client.Collection(runsCollection).Doc(runID)
	var wrote bool
	err := q.client.RunTransaction(ctx, func(ctx context.Context, tx *firestore.Transaction) error {
		wrote = false
		snap, err := tx.Get(rowRef)
		if status.Code(err) == codes.NotFound {
			return nil
		}
		if err != nil {
			return err
		}
		if !retriedAwaitingClaim(snap.Data()) {
			return nil
		}
		updates := decide(snap.Data())
		if len(updates) == 0 {
			return nil
		}
		wrote = true
		return tx.Update(rowRef, updates)
	})
	return wrote, err
}

// sameModels reports whether a and b name the same models.
func sameModels(a, b runner.ModelLabels) bool {
	return a.Build == b.Build && a.Review == b.Review && slices.Equal(a.Plan, b.Plan)
}
