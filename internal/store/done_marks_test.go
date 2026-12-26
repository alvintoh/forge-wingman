package store

import (
	"context"
	"testing"
	"time"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
	"github.com/alvintoh/forge-wingman/internal/runner"
)

const donePull = "https://github.com/octo/widget/pull/7"

// ticketFrom is when Linear last changed the ticket, to the millisecond it answers with.
var ticketFrom = time.Date(2026, 10, 4, 9, 30, 0, 123_000_000, time.UTC)

// deliveredRow is a run that ended by opening its pull request.
func deliveredRow() map[string]any {
	return map[string]any{stateField: stateClaimed, outcomeField: string(runner.OutcomePROpened), prURLField: donePull}
}

func ticketRun(t *testing.T, q *Queue, id string) dispatcher.TicketRun {
	t.Helper()
	runs, err := q.TicketRuns(context.Background(), []string{id})
	if err != nil {
		t.Fatal(err)
	}
	return runs[id]
}

func TestADoneMoveIsBegunConfirmedAndKeptThroughARequeue(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	id := fresh("done")
	seedRow(t, client, id, deliveredRow())
	if got, want := ticketRun(t, q, id), (dispatcher.TicketRun{Ended: true, PullURL: donePull}); got != want {
		t.Fatalf("run = %+v, want %+v", got, want)
	}

	if begun, err := q.BeginDone(ctx, id, ticketFrom, queueAt); err != nil || !begun {
		t.Fatalf("BeginDone = %v, %v, want it begun", begun, err)
	}
	if got := ticketRun(t, q, id); got.MarkedDone || !got.DoneBegun || !got.DoneFrom.Equal(ticketFrom) {
		t.Errorf("run = %+v, want a move begun from %v and not confirmed", got, ticketFrom)
	}
	if err := q.ConfirmDone(ctx, id, queueAt.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	row := readRow(t, client, id)
	begunAt, _ := row[doneBegunAtField].(time.Time)
	doneAt, _ := row[doneMarkedAtField].(time.Time)
	if !begunAt.Equal(queueAt) || !doneAt.Equal(queueAt.Add(time.Second)) || row[outcomeField] != string(runner.OutcomePROpened) {
		t.Errorf("row = %v, want both times beside the run's own fields", row)
	}

	if _, err := q.Requeue(ctx, id, queueAt.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if got := ticketRun(t, q, id); !got.MarkedDone || got.DoneBegun {
		t.Errorf("run = %+v, want a requeue to keep it done", got)
	}
}

// TestAMoveBegunAndNotConfirmedBeginsAgainOnlyFromTheSameTime is a move whose
// outcome was lost: only a ticket unchanged since may be moved again.
func TestAMoveBegunAndNotConfirmedBeginsAgainOnlyFromTheSameTime(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	for name, tt := range map[string]struct {
		first, second time.Time
		after         time.Duration
		want          bool
	}{
		"unchanged":          {ticketFrom, ticketFrom, 61 * time.Second, true},
		"another poll's now": {ticketFrom, ticketFrom, time.Minute, false},
		"changed":            {ticketFrom, ticketFrom.Add(time.Millisecond), time.Hour, false},
		"now unreadable":     {ticketFrom, time.Time{}, time.Hour, false},
		"never readable":     {time.Time{}, time.Time{}, time.Hour, false},
	} {
		t.Run(name, func(t *testing.T) {
			id := fresh("done-again")
			seedRow(t, client, id, deliveredRow())
			if begun, err := q.BeginDone(ctx, id, tt.first, queueAt); err != nil || !begun {
				t.Fatalf("BeginDone = %v, %v, want it begun", begun, err)
			}
			if begun, err := q.BeginDone(ctx, id, tt.second, queueAt.Add(tt.after)); err != nil || begun != tt.want {
				t.Errorf("a second BeginDone = %v, %v, want %v", begun, err, tt.want)
			}
		})
	}
}

func TestADroppedDoneMoveMayBeginAgain(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	id := fresh("done-dropped")
	seedRow(t, client, id, deliveredRow())
	for i := range 2 {
		if begun, err := q.BeginDone(ctx, id, ticketFrom.Add(time.Duration(i)*time.Hour), queueAt); err != nil || !begun {
			t.Fatalf("BeginDone = %v, %v, want it begun", begun, err)
		}
		if err := q.DropDone(ctx, id); err != nil {
			t.Fatal(err)
		}
		if got := ticketRun(t, q, id); got.DoneBegun || got.MarkedDone || !got.DoneFrom.IsZero() {
			t.Fatalf("run = %+v, want a dropped move to leave nothing", got)
		}
		if from, ok := readRow(t, client, id)[doneFromField]; ok {
			t.Fatalf("a dropped move left the ticket's last change %v", from)
		}
	}
}

func TestBeginDoneRefusesARunThatHasNotEndedOrIsAlreadyMarked(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	for name, row := range map[string]map[string]any{
		"queued":              {stateField: stateQueued},
		"in-flight":           {stateField: stateClaimed},
		"waiting":             {stateField: stateWaiting},
		"confirmed-not-begun": {stateField: stateClaimed, outcomeField: string(runner.OutcomePROpened), doneMarkedAtField: queueAt},
	} {
		t.Run(name, func(t *testing.T) {
			id := fresh("done-" + name)
			seedRow(t, client, id, row)
			if begun, err := q.BeginDone(ctx, id, ticketFrom, queueAt); err != nil || begun {
				t.Errorf("BeginDone = %v, %v, want it refused", begun, err)
			}
			if at := readRow(t, client, id)[doneBegunAtField]; at != nil {
				t.Errorf("a refused move was recorded at %v", at)
			}
		})
	}
	if begun, err := q.BeginDone(ctx, fresh("done-absent"), ticketFrom, queueAt); err != nil || begun {
		t.Errorf("BeginDone of an absent run = %v, %v, want it refused", begun, err)
	}
}

func TestSettlingADoneMoveOfAnAbsentRunFailsAndWritesNoRow(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	id := fresh("done-absent")
	if q.ConfirmDone(ctx, id, queueAt) == nil || q.DropDone(ctx, id) == nil {
		t.Error("settling an absent run's move reported success")
	}
	if snap, err := client.Collection(runsCollection).Doc(id).Get(ctx); err == nil && snap.Exists() {
		t.Error("settling an absent run's move created a row")
	}
}

func TestTicketRunsNamesAPullRequestOnlyForARunThatEndedByOpeningOne(t *testing.T) {
	q, client := queue(t)
	id := fresh("done-stopped")
	row := deliveredRow()
	row[stateField], row[outcomeField] = stateStopped, string(runner.OutcomeStopped)
	seedRow(t, client, id, row)
	if got, want := ticketRun(t, q, id), (dispatcher.TicketRun{Ended: true, Retryable: true}); got != want {
		t.Errorf("run = %+v, want %+v", got, want)
	}
}

func TestARecordWriteKeepsTheDoneMarks(t *testing.T) {
	q, client := queue(t)
	id := fresh("done-rewritten")
	row := deliveredRow()
	row[doneMarkedAtField] = queueAt
	seedRow(t, client, id, row)
	if err := NewRecords(client).PutRecord(context.Background(), id, runner.NewRecord(id, runner.Ticket{}, queueAt)); err != nil {
		t.Fatal(err)
	}
	if !ticketRun(t, q, id).MarkedDone {
		t.Error("a rebuilt record dropped the mark")
	}
}
