package store

import (
	"context"
	"testing"

	"cloud.google.com/go/firestore"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
	"github.com/alvintoh/forge-wingman/internal/money"
	"github.com/alvintoh/forge-wingman/internal/runner"
)

func TestRecordDeferralToldWritesWhileTheRunWaitsForAClaim(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	run := queuedRun(fresh("deferral-told"), 1)
	forget(t, client, run.RunID)
	if err := q.Enqueue(ctx, run); err != nil {
		t.Fatal(err)
	}
	if err := q.RecordDeferralTold(ctx, run.RunID, dispatcher.CeilingCash); err != nil {
		t.Fatal(err)
	}
	if got := readRow(t, client, run.RunID)[deferralToldField]; got != dispatcher.CeilingCash {
		t.Fatalf("recorded %v, want the condition told", got)
	}
	if err := q.RecordDeferralTold(ctx, run.RunID, dispatcher.ConditionReviewWIP); err != nil {
		t.Fatal(err)
	}
	if got := readRow(t, client, run.RunID)[deferralToldField]; got != dispatcher.ConditionReviewWIP {
		t.Fatalf("recorded %v, want the later condition to replace it", got)
	}

	planned := fresh("deferral-told-planned")
	seedRow(t, client, planned, map[string]any{
		stateField: statePlanned, priorityField: int64(1), queuedAtField: queueAt, repoField: "octo/scratch",
	})
	if err := q.RecordDeferralTold(ctx, planned, dispatcher.ConditionPeakHours); err != nil {
		t.Fatal(err)
	}
	if got := readRow(t, client, planned)[deferralToldField]; got != dispatcher.ConditionPeakHours {
		t.Fatalf("planned row recorded %v, want the condition told", got)
	}
}

func TestTryClaimClearsTheDeferralToldAndRefusesALaterOne(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	run := queuedRun(fresh("deferral-told-claim"), 1)
	forget(t, client, run.RunID)
	resetLedger(t, client, 1)
	if err := q.Enqueue(ctx, run); err != nil {
		t.Fatal(err)
	}
	if err := q.RecordDeferralTold(ctx, run.RunID, dispatcher.CeilingCash); err != nil {
		t.Fatal(err)
	}
	ok, binding, err := q.TryClaim(ctx, run.RunID, queueAt, generousBudget, openFacts, dispatcher.Reservation{ProviderCost: money.Dollar})
	if err != nil || !ok {
		t.Fatalf("claim: ok %v, binding %q, err %v", ok, binding, err)
	}
	if _, told := readRow(t, client, run.RunID)[deferralToldField]; told {
		t.Fatal("a claimed row still records the condition it was told")
	}
	if err := q.RecordDeferralTold(ctx, run.RunID, dispatcher.CeilingCash); err != nil {
		t.Fatal(err)
	}
	if _, told := readRow(t, client, run.RunID)[deferralToldField]; told {
		t.Fatal("a claimed row took a deferral told condition")
	}
}

func TestRequeueClearsTheDeferralTold(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	id := fresh("deferral-told-requeue")
	seedRow(t, client, id, map[string]any{
		stateField:        stateClaimed,
		outcomeField:      string(runner.OutcomeBuilt),
		priorityField:     int64(1),
		queuedAtField:     queueAt,
		repoField:         "octo/scratch",
		ticketIDField:     id,
		deferralToldField: dispatcher.CeilingCash,
	})
	resetLedger(t, client, 1)
	if _, err := q.Requeue(ctx, id, queueAt); err != nil {
		t.Fatal(err)
	}
	row := readRow(t, client, id)
	if _, told := row[deferralToldField]; told {
		t.Fatal("a requeued row still records the condition it was told")
	}
	if row[stateField] != stateQueued {
		t.Fatalf("state = %v, want the run requeued", row[stateField])
	}
}

func TestCandidatesReadTheDeferralTold(t *testing.T) {
	q, client := queue(t)
	id := fresh("deferral-told-candidate")
	seedRow(t, client, id, map[string]any{
		stateField:        stateQueued,
		priorityField:     int64(1),
		queuedAtField:     queueAt,
		repoField:         "octo/scratch",
		sizeField:         "M",
		deferralToldField: dispatcher.CeilingCash,
	})
	candidates, err := q.Candidates(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, cand := range candidates {
		if cand.RunID != id {
			continue
		}
		if cand.DeferralTold != dispatcher.CeilingCash {
			t.Fatalf("candidate records %q, want the condition told", cand.DeferralTold)
		}
		return
	}
	t.Fatalf("candidate %s was not listed", id)
}

// A run parked on a decision or withdrawn since the poll read it waits for no
// claim, so it takes no condition.
func TestRecordDeferralToldRefusesARunNotWaitingForAClaim(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	for _, state := range []string{stateWaiting, stateWithdrawn} {
		id := fresh("deferral-told-" + state)
		seedRow(t, client, id, map[string]any{
			stateField: state, priorityField: int64(1), queuedAtField: queueAt, repoField: "octo/scratch",
		})
		if err := q.RecordDeferralTold(ctx, id, dispatcher.CeilingCash); err != nil {
			t.Fatalf("%s: %v", state, err)
		}
		if _, told := readRow(t, client, id)[deferralToldField]; told {
			t.Fatalf("a %s row took a deferral told condition", state)
		}
	}
}

// A run no row exists for is left alone rather than failing the post.
func TestRecordDeferralToldLeavesAMissingRunAlone(t *testing.T) {
	q, _ := queue(t)
	if err := q.RecordDeferralTold(context.Background(), fresh("deferral-told-missing"), dispatcher.CeilingCash); err != nil {
		t.Fatalf("recording a missing run's condition: %v", err)
	}
}

// A store that cannot answer reports the failure, so the poll logs it.
func TestRecordDeferralToldReportsAClosedStore(t *testing.T) {
	q, client := queue(t)
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	if err := q.RecordDeferralTold(context.Background(), fresh("deferral-told-closed"), dispatcher.CeilingCash); err == nil {
		t.Fatal("recorded a condition against a closed store")
	}
}

// TestAnswerClearsTheDeferralTold covers AC4 for the answer that returns a run
// to the queue.
func TestAnswerClearsTheDeferralTold(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	id := parkedRun(t, q, client)
	if _, err := client.Collection(runsCollection).Doc(id).Update(ctx,
		[]firestore.Update{{Path: deferralToldField, Value: dispatcher.CeilingCash}}); err != nil {
		t.Fatal(err)
	}
	if err := q.Answer(ctx, id, "Reuse the existing flag", queueAt); err != nil {
		t.Fatal(err)
	}
	if _, told := readRow(t, client, id)[deferralToldField]; told {
		t.Fatal("an answered run still records the condition it was told")
	}
}

// TestTakeRecommendationClearsTheDeferralTold covers AC4 for the auto-pilot
// recommendation that returns a run to the queue.
func TestTakeRecommendationClearsTheDeferralTold(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	id := parkedRun(t, q, client)
	if _, err := client.Collection(runsCollection).Doc(id).Update(ctx,
		[]firestore.Update{{Path: deferralToldField, Value: dispatcher.CeilingCash}}); err != nil {
		t.Fatal(err)
	}
	if err := q.TakeRecommendation(ctx, id, storeDecision, "https://github.com/o/r/actions/runs/7", queueAt); err != nil {
		t.Fatal(err)
	}
	if _, told := readRow(t, client, id)[deferralToldField]; told {
		t.Fatal("a run whose recommendation was taken still records the condition it was told")
	}
}
