package store

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/alvintoh/forge-wingman/internal/runner"
)

func TestRecordTicketsClosedMarksOnlyStoppedRunsOfClosedTicketsOnce(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	prefix := fresh(fmt.Sprintf("ticket-closed-%d", time.Now().UnixNano()))
	stoppedAt := inboxBase.Add(-time.Hour)
	earlier := inboxBase.Add(-30 * time.Minute)
	stopped := func(extra map[string]any) map[string]any {
		row := map[string]any{
			stateField: stateStopped, outcomeField: string(runner.OutcomeStopped),
			stopReasonField: string(runner.StopWaitingOnOwner), updatedAtField: stoppedAt,
		}
		for k, v := range extra {
			row[k] = v
		}
		return row
	}
	rows := map[string]map[string]any{
		"closed":    stopped(nil),
		"open":      stopped(nil),
		"marked":    stopped(map[string]any{ticketClosedAtField: earlier}),
		"cancelled": stopped(map[string]any{cancelledByOwnerAtField: earlier, cancelledByField: "owner@example.com"}),
		"pr open": {
			stateField: stateClaimed, outcomeField: string(runner.OutcomePROpened),
			prURLField: "https://github.com/octo/scratch/pull/7", updatedAtField: stoppedAt,
		},
	}
	id := func(name string) string { return prefix + "-" + name }
	for name, row := range rows {
		row[ticketIDField] = id(name)
		seedRow(t, client, id(name), row)
	}
	closed := []string{id("closed"), id("marked"), id("cancelled"), id("pr open")}

	marked, err := q.RecordTicketsClosed(ctx, closed, nil, inboxBase)
	if err != nil || marked != 1 {
		t.Fatalf("marked = %d, %v, want only the stopped run of a closed ticket", marked, err)
	}
	if at, _ := readRow(t, client, id("closed"))[ticketClosedAtField].(time.Time); !at.Equal(inboxBase) {
		t.Fatalf("closed run's ticket-closed time = %v, want %v", at, inboxBase)
	}
	if row := readRow(t, client, id("closed")); row[cancelledByOwnerAtField] != nil || row[cancelledByField] != nil {
		t.Fatalf("closed run = %v, want no cancel written", row)
	}
	if at, _ := readRow(t, client, id("marked"))[ticketClosedAtField].(time.Time); !at.Equal(earlier) {
		t.Fatalf("marked run's ticket-closed time = %v, want the earlier poll's %v", at, earlier)
	}
	for _, name := range []string{"open", "cancelled", "pr open"} {
		if v, ok := readRow(t, client, id(name))[ticketClosedAtField]; ok {
			t.Fatalf("%s run's ticket-closed time = %v, want none", name, v)
		}
	}
	if marked, err := q.RecordTicketsClosed(ctx, closed, nil, inboxBase.Add(time.Minute)); err != nil || marked != 0 {
		t.Fatalf("second poll marked = %d, %v, want nothing written again", marked, err)
	}

	inbox, err := NewRecords(client).Inbox(ctx, inboxBase.Add(-24*time.Hour), 50)
	if err != nil {
		t.Fatal(err)
	}
	var listed []string
	for _, r := range inbox {
		if r.Stopped {
			listed = append(listed, r.Run)
		}
	}
	if want := []string{id("open")}; !slices.Equal(listed, want) {
		t.Fatalf("stopped runs in the inbox = %v, want only the open ticket's", listed)
	}
}

func TestRecordTicketsClosedLeavesACancelledRunAndAMarkedRunAsTheyWere(t *testing.T) {
	q, client := queue(t)
	prefix := fresh(fmt.Sprintf("ticket-closed-skips-%d", time.Now().UnixNano()))
	earlier := inboxBase.Add(-30 * time.Minute)
	stopped := func(ticket string, extra map[string]any) map[string]any {
		row := map[string]any{
			ticketIDField: ticket, stateField: stateStopped, outcomeField: string(runner.OutcomeStopped),
			stopReasonField: string(runner.StopWaitingOnOwner), updatedAtField: inboxBase.Add(-time.Hour),
		}
		for k, v := range extra {
			row[k] = v
		}
		return row
	}
	cancelled, marked := prefix+"-cancelled", prefix+"-marked"
	seedRow(t, client, cancelled, stopped(cancelled, map[string]any{cancelledByOwnerAtField: earlier, cancelledByField: "owner@example.com"}))
	seedRow(t, client, marked, stopped(marked, map[string]any{ticketClosedAtField: earlier}))

	if n, err := q.RecordTicketsClosed(context.Background(), []string{cancelled, marked}, nil, inboxBase); err != nil || n != 0 {
		t.Fatalf("marked = %d, %v, want nothing written", n, err)
	}
	row := readRow(t, client, cancelled)
	if at, _ := row[cancelledByOwnerAtField].(time.Time); !at.Equal(earlier) || row[cancelledByField] != "owner@example.com" {
		t.Fatalf("cancelled run = %v, want its cancel kept", row)
	}
	if v, ok := row[ticketClosedAtField]; ok {
		t.Fatalf("cancelled run's ticket-closed time = %v, want none", v)
	}
	if at, _ := readRow(t, client, marked)[ticketClosedAtField].(time.Time); !at.Equal(earlier) {
		t.Fatalf("marked run's ticket-closed time = %v, want the earlier %v", at, earlier)
	}
}

func TestRequeueClearsTheTicketClosedTime(t *testing.T) {
	q, client := queue(t)
	id := fresh(fmt.Sprintf("ticket-closed-requeue-%d", time.Now().UnixNano()))
	seedRow(t, client, id, map[string]any{
		stateField: stateStopped, outcomeField: string(runner.OutcomeStopped),
		stopReasonField: string(runner.StopWaitingOnOwner), ticketClosedAtField: queueAt,
	})
	if _, err := q.Requeue(context.Background(), id, queueAt.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if v, ok := readRow(t, client, id)[ticketClosedAtField]; ok {
		t.Fatalf("ticket-closed time = %v after a requeue, want it cleared", v)
	}
}

// TestRecordTicketsClosedMarksEachEndedRunOfACompletedTicketDone reads the marks
// back through TicketRuns, the way the poll that would move the ticket does.
func TestRecordTicketsClosedMarksEachEndedRunOfACompletedTicketDone(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	prefix := fresh(fmt.Sprintf("ticket-completed-%d", time.Now().UnixNano()))
	earlier := inboxBase.Add(-time.Hour)
	with := func(row map[string]any, extra map[string]any) map[string]any {
		for k, v := range extra {
			row[k] = v
		}
		return row
	}
	stopped := map[string]any{stateField: stateStopped, outcomeField: string(runner.OutcomeStopped)}
	rows := map[string]struct {
		row    map[string]any
		wantAt time.Time
	}{
		"delivered":     {deliveredRow(), inboxBase},
		"begun":         {with(deliveredRow(), map[string]any{doneBegunAtField: earlier, doneFromField: earlier}), inboxBase},
		"stopped":       {stopped, inboxBase},
		"already-done":  {with(deliveredRow(), map[string]any{doneMarkedAtField: earlier}), earlier},
		"no-outcome":    {map[string]any{stateField: stateClaimed, stopReasonField: string(runner.StopWaitingOnOwner), mergedByOwnerAtField: earlier}, inboxBase},
		"in-flight":     {map[string]any{stateField: stateClaimed}, time.Time{}},
		"waiting":       {map[string]any{stateField: stateWaiting}, time.Time{}},
		"not-completed": {deliveredRow(), time.Time{}},
	}
	var closed, completed []string
	for name, tt := range rows {
		id := prefix + "-" + name
		tt.row[ticketIDField], tt.row[updatedAtField] = id, earlier
		seedRow(t, client, id, tt.row)
		closed = append(closed, id)
		if name != "not-completed" {
			completed = append(completed, id)
		}
	}
	if marked, err := q.RecordTicketsClosed(ctx, closed, completed, inboxBase); err != nil || marked != 1 {
		t.Fatalf("marked = %d, %v, want the stopped run alone counted closed", marked, err)
	}
	for name, tt := range rows {
		id := prefix + "-" + name
		row := readRow(t, client, id)
		if at, _ := row[doneMarkedAtField].(time.Time); !at.Equal(tt.wantAt) {
			t.Errorf("%s: seen done at %v, want %v", name, at, tt.wantAt)
		}
		if at, _ := row[updatedAtField].(time.Time); !at.Equal(earlier) {
			t.Errorf("%s: the row's own time moved to %v", name, at)
		}
		if got := ticketRun(t, q, id); got.MarkedDone != !tt.wantAt.IsZero() || got.DoneBegun {
			t.Errorf("%s: run = %+v, want it done or untouched and no move begun", name, got)
		}
	}
	id := prefix + "-stopped"
	written, err := client.Collection(runsCollection).Doc(id).Get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.RecordTicketsClosed(ctx, closed, completed, inboxBase.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if again, err := client.Collection(runsCollection).Doc(id).Get(ctx); err != nil || !again.UpdateTime.Equal(written.UpdateTime) {
		t.Errorf("a second poll wrote the row again: %v", err)
	}
}
