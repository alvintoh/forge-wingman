package store

import (
	"context"
	"fmt"
	"time"

	"cloud.google.com/go/firestore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/alvintoh/forge-wingman/internal/runner"
)

const ticketClosedAtField = "ticket_closed_at"

// RecordTicketsClosed writes at as the ticket-closed time, the time a poll found
// its ticket closed or delivered by a merged pull request, on each run the inbox
// window holds whose ticket is one of closed, that stopped for the owner, and
// that is neither cancelled nor marked already, and returns how many it marked.
// In the same pass it writes at as the time the ticket was seen closed on each ended
// run of a ticket of settled, those completed or canceled in Linear, that has none.
// The owner's cancel fields are left alone, so a run closed elsewhere stays told
// apart from one the owner cancelled. A row is written only while it is as it was
// read, so a retry landing in between is not marked.
func (q *Queue) RecordTicketsClosed(ctx context.Context, closed, settled []string, at time.Time) (int, error) {
	isClosed, isSettled := stringSet(closed), stringSet(settled)
	snaps, err := allDocs(q.client.Collection(runsCollection).
		Where(updatedAtField, ">", at.Add(-runner.TrailingWindow)).
		Select(ticketIDField, stateField, outcomeField, prURLField, settledAtField, claimedAtField,
			transientField, transientRequeuesField, mergedByOwnerAtField, rewriteMergedAtField,
			cancelledByOwnerAtField, ticketClosedAtField, stopReasonField, doneMarkedAtField).
		Documents(ctx))
	if err != nil {
		return 0, fmt.Errorf("listing the runs whose ticket may have closed: %w", err)
	}
	marked := 0
	for _, snap := range snaps {
		row := snap.Data()
		ticket := str(row, ticketIDField)
		var updates []firestore.Update
		stopped := isClosed[ticket] && !cancelledRow(row) && !ticketClosedRow(row) && stoppedRun(row)
		if stopped {
			updates = append(updates, firestore.Update{Path: ticketClosedAtField, Value: at})
		}
		if _, notEnded := requeueState(row); isSettled[ticket] && notEnded == nil && row[doneMarkedAtField] == nil {
			updates = append(updates, firestore.Update{Path: doneMarkedAtField, Value: at})
		}
		if len(updates) == 0 {
			continue
		}
		_, err := snap.Ref.Update(ctx, updates, firestore.LastUpdateTime(snap.UpdateTime))
		if status.Code(err) == codes.FailedPrecondition {
			continue
		}
		if err != nil {
			return marked, fmt.Errorf("recording run %s's ticket closed: %w", snap.Ref.ID, err)
		}
		if stopped {
			marked++
		}
	}
	return marked, nil
}

// ticketClosedRow reports whether a poll found row's ticket closed or delivered
// by a merged pull request while the run was stopped.
func ticketClosedRow(row map[string]any) bool {
	at, _ := row[ticketClosedAtField].(time.Time)
	return !at.IsZero()
}

func stringSet(values []string) map[string]bool {
	set := make(map[string]bool, len(values))
	for _, v := range values {
		set[v] = true
	}
	return set
}
