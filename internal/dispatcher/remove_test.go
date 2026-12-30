package dispatcher

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"
)

const removalRunURL = "https://github.com/octo/scratch/actions/runs/7"

func removalDeps(q *fakeQueue, states *fakeTicketStates, runs *fakeWorkflowRuns) Deps {
	return Deps{
		Queue:        q,
		TicketStates: states,
		Runs:         runs,
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now:          func() time.Time { return pollAt },
	}
}

func pendingRemoval(modify func(*Removal)) Removal {
	r := Removal{
		RunID: "FRG-1", Ticket: "FRG-1", Repo: "octo/scratch", Stage: StageBuild,
		StageRunURL: removalRunURL, RequestedAt: pollAt,
	}
	if modify != nil {
		modify(&r)
	}
	return r
}

func TestSweepRemovalsHoldsAndCancelsAndCompletesARunningBuild(t *testing.T) {
	q := &fakeQueue{removals: []Removal{pendingRemoval(nil)}}
	states := &fakeTicketStates{}
	runs := &fakeWorkflowRuns{infos: map[string]RunInfo{removalRunURL: {Status: "in_progress"}}}
	d := removalDeps(q, states, runs)
	if err := sweepRemovals(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	if len(states.held) != 1 || states.held[0] != "FRG-1" {
		t.Fatalf("held = %v, want the ticket held", states.held)
	}
	if len(q.removalHeld) != 1 || len(q.removalCancelled) != 1 {
		t.Fatalf("held/stopping = %v/%v, want the request held and marked stopping", q.removalHeld, q.removalCancelled)
	}
	if len(runs.cancels) != 1 || len(q.removalCompleted) != 0 {
		t.Fatalf("cancels/completed = %v/%v, want the workflow cancelled and the slot still held", runs.cancels, q.removalCompleted)
	}
	// The next poll sees GitHub ended the run and completes the removal.
	r := pendingRemoval(nil)
	r.Held, r.Cancelled = true, true
	q.removals = []Removal{r}
	runs.infos[removalRunURL] = RunInfo{Status: "completed"}
	if err := sweepRemovals(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	if len(q.removalCompleted) != 1 || q.removalCompleted[0] != "FRG-1" {
		t.Fatalf("completed = %v, want the removal completed once ended", q.removalCompleted)
	}
	if len(q.stageStates) != 1 || q.stageStates[0].state != "ended" {
		t.Fatalf("stage states = %+v, want the ended state recorded", q.stageStates)
	}
	if len(runs.cancels) != 1 {
		t.Fatalf("cancels = %v, want no second cancellation", runs.cancels)
	}
}

func TestSweepRemovalsCompletesAnAlreadyEndedRowWithoutTouchingGitHub(t *testing.T) {
	q := &fakeQueue{removals: []Removal{pendingRemoval(func(r *Removal) { r.Ended = true })}}
	states := &fakeTicketStates{}
	runs := &fakeWorkflowRuns{}
	d := removalDeps(q, states, runs)
	if err := sweepRemovals(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	if len(states.held) != 1 || len(q.removalCompleted) != 1 {
		t.Fatalf("held/completed = %v/%v, want the hold and immediate completion", states.held, q.removalCompleted)
	}
	if len(runs.cancels) != 0 {
		t.Fatalf("cancels = %v, want no cancellation of an ended build", runs.cancels)
	}
}

func TestSweepRemovalsCompletesAnEndedWorkflowWithoutCancelling(t *testing.T) {
	q := &fakeQueue{removals: []Removal{pendingRemoval(nil)}}
	states := &fakeTicketStates{}
	runs := &fakeWorkflowRuns{infos: map[string]RunInfo{removalRunURL: {Status: "completed"}}}
	d := removalDeps(q, states, runs)
	if err := sweepRemovals(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	if len(runs.cancels) != 0 || len(q.removalCompleted) != 1 {
		t.Fatalf("cancels/completed = %v/%v, want the ended run completed at once", runs.cancels, q.removalCompleted)
	}
}

func TestSweepRemovalsFailsWithNoRunAddress(t *testing.T) {
	q := &fakeQueue{removals: []Removal{pendingRemoval(func(r *Removal) { r.StageRunURL = "" })}}
	states := &fakeTicketStates{}
	runs := &fakeWorkflowRuns{}
	d := removalDeps(q, states, runs)
	if err := sweepRemovals(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	if len(q.removalFailed) != 1 || q.removalFailed[0].reason != "no-run-url" {
		t.Fatalf("failed = %+v, want no-run-url", q.removalFailed)
	}
	if len(q.removalCompleted) != 0 || len(runs.cancels) != 0 {
		t.Fatalf("completed/cancels = %v/%v, want the slot held and nothing cancelled", q.removalCompleted, runs.cancels)
	}
}

func TestSweepRemovalsFailsWhenGitHubRefusesTheStop(t *testing.T) {
	q := &fakeQueue{removals: []Removal{pendingRemoval(nil)}}
	states := &fakeTicketStates{}
	runs := &fakeWorkflowRuns{
		infos:     map[string]RunInfo{removalRunURL: {Status: "in_progress"}},
		cancelErr: map[string]error{removalRunURL: &APIError{Status: 403, Reason: "forbidden", message: "refused"}},
	}
	d := removalDeps(q, states, runs)
	if err := sweepRemovals(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	if len(q.removalFailed) != 1 || q.removalFailed[0].reason != "cancel-refused" {
		t.Fatalf("failed = %+v, want cancel-refused", q.removalFailed)
	}
	if len(q.removalCompleted) != 0 {
		t.Fatalf("completed = %v, want the slot still held", q.removalCompleted)
	}
}

func TestSweepRemovalsKeepsTheRequestPendingWhenTheHoldFails(t *testing.T) {
	q := &fakeQueue{removals: []Removal{pendingRemoval(nil)}}
	states := &fakeTicketStates{holdErr: errors.New("linear down")}
	runs := &fakeWorkflowRuns{}
	d := removalDeps(q, states, runs)
	if err := sweepRemovals(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	if len(q.removalHeld) != 0 || len(runs.cancels) != 0 || len(q.removalCompleted) != 0 {
		t.Fatalf("held/cancels/completed = %v/%v/%v, want nothing done before the hold", q.removalHeld, runs.cancels, q.removalCompleted)
	}
}
