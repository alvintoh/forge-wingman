package store

import (
	"context"
	"testing"
	"time"

	"cloud.google.com/go/firestore"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
	"github.com/alvintoh/forge-wingman/internal/money"
)

var (
	stuckSince  = time.Date(2021, 3, 1, 0, 0, 0, 0, time.UTC)
	stuckBefore = stuckSince.Add(7 * 24 * time.Hour)
	stuckInside = stuckSince.Add(24 * time.Hour)
)

// stuckRows writes rows under fresh ids, returning each row's id by name.
func stuckRows(t *testing.T, client *firestore.Client, rows map[string]map[string]any) map[string]string {
	t.Helper()
	ids := map[string]string{}
	for name, row := range rows {
		id := fresh("stuck-" + name)
		forget(t, client, id)
		row[ticketIDField] = id
		if _, err := client.Collection(runsCollection).Doc(id).Set(context.Background(), row); err != nil {
			t.Fatal(err)
		}
		ids[name] = id
	}
	return ids
}

func stuckByID(t *testing.T, q *Queue) map[string]dispatcher.Stuck {
	t.Helper()
	got, err := q.StuckRuns(context.Background(), stuckBefore, stuckSince)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]dispatcher.Stuck{}
	for _, s := range got {
		out[s.RunID] = s
	}
	return out
}

func TestStuckRunsReturnsEachStuckRowShapeAndSkipsTheRest(t *testing.T) {
	q, client := queue(t)
	ids := stuckRows(t, client, map[string]map[string]any{
		"queued":       {stateField: stateQueued, queuedAtField: stuckInside, waitingOnField: dispatcher.ConditionBlocked},
		"planned":      {stateField: statePlanned, queuedAtField: stuckInside},
		"no-minutes":   {stateField: stateQueued, queuedAtField: stuckInside, waitingOnField: dispatcher.ConditionGitHubMinutes},
		"min-refused":  {stateField: stateClaimed, outcomeField: "stopped", stopReasonField: "github-minutes", settledAtField: stuckInside},
		"too-new":      {stateField: stateQueued, queuedAtField: stuckBefore},
		"long-queued":  {stateField: stateQueued, queuedAtField: stuckSince.Add(-time.Hour)},
		"just-settled": {stateField: stateClaimed, outcomeField: "agent-failed", settledAtField: stuckBefore},
		"settled-old":  {stateField: stateClaimed, outcomeField: "agent-failed", settledAtField: stuckSince.Add(-time.Hour)},
		"finished":     {stateField: stateClaimed, outcomeField: "agent-failed", stopReasonField: "agent-exit", settledAtField: stuckInside},
		"outcome-only": {stateField: stateClaimed, outcomeField: "no-changes", settledAtField: stuckInside},
		"with-pr":      {stateField: stateClaimed, outcomeField: "built", prURLField: "https://github.com/o/r/pull/1", settledAtField: stuckInside},
		"in-flight":    {stateField: stateClaimed, claimedAtField: stuckInside},
		"reclaimed":    {stateField: stateClaimed, outcomeField: "agent-failed", stopReasonField: "agent-timeout", settledAtField: stuckInside, claimedAtField: stuckInside.Add(time.Hour)},
		"requeued":     {stateField: stateQueued, queuedAtField: stuckBefore, settledAtField: stuckInside, outcomeField: "agent-failed", stopReasonField: "agent-exit"},
		"stopped":      {stateField: stateStopped, stopReasonField: "waiting-on-owner", updatedAtField: stuckInside},
		"abandoned":    {stateField: stateAbandoned, abandonedReasonField: abandonedNoOutcome, abandonedAtField: stuckInside},
	})
	got := stuckByID(t, q)
	want := map[string]dispatcher.Stuck{
		"queued":       {State: "queued", Reason: dispatcher.ConditionBlocked},
		"planned":      {State: "planned"},
		"long-queued":  {State: "queued"},
		"finished":     {State: "stopped", Reason: "agent-exit"},
		"outcome-only": {State: "stopped", Reason: "no-changes"},
		"stopped":      {State: "stopped", Reason: "waiting-on-owner"},
		"abandoned":    {State: "abandoned", Reason: abandonedNoOutcome},
	}
	for name, id := range ids {
		w, listed := want[name]
		s, found := got[id]
		if listed != found {
			t.Errorf("%s: listed = %v, want %v", name, found, listed)
			continue
		}
		if found && (s.State != w.State || s.Reason != w.Reason || s.Ticket != id) {
			t.Errorf("%s: got %+v, want %+v", name, s, w)
		}
	}
}

// TestARowHeldOnARetiredConditionReadsAndClears is a waiting row whose stored
// condition no code names any more.
func TestARowHeldOnARetiredConditionReadsAndClears(t *testing.T) {
	const retired = "repo-overlap"
	q, client := queue(t)
	run := queuedRun(fresh("stuck-retired"), 1)
	forget(t, client, run.RunID)
	resetLedger(t, client, 5)
	if err := q.Enqueue(context.Background(), run); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Collection(runsCollection).Doc(run.RunID).Update(context.Background(), []firestore.Update{
		{Path: queuedAtField, Value: stuckInside}, {Path: waitingOnField, Value: retired}, {Path: deferralToldField, Value: retired},
	}); err != nil {
		t.Fatal(err)
	}
	if got, ok := stuckByID(t, q)[run.RunID]; !ok || got.Reason != retired {
		t.Fatalf("stuck run = %+v, %v, want it listed with the stored condition", got, ok)
	}
	ok, binding, err := q.TryClaim(context.Background(), run.RunID, queueAt, generousBudget, openFacts,
		dispatcher.Reservation{ProviderCost: money.Dollar})
	if err != nil || !ok {
		t.Fatalf("claim: ok %v, held by %q, err %v", ok, binding, err)
	}
	row := readRow(t, client, run.RunID)
	for _, field := range []string{waitingOnField, deferralToldField} {
		if held, present := row[field]; present {
			t.Errorf("%s = %v survived the claim", field, held)
		}
	}
}

func TestStuckRunsSkipsAStoppedRunTheOwnerCancelled(t *testing.T) {
	q, client := queue(t)
	cancel := func(row map[string]any) map[string]any {
		row[cancelledByOwnerAtField], row[cancelledByField] = stuckInside, "owner@example.com"
		return row
	}
	finished := func() map[string]any {
		return map[string]any{stateField: stateClaimed, outcomeField: "agent-failed", stopReasonField: "agent-exit", settledAtField: stuckInside}
	}
	stopped := func() map[string]any {
		return map[string]any{stateField: stateStopped, stopReasonField: "waiting-on-owner", updatedAtField: stuckInside}
	}
	unset := finished()
	unset[cancelledByOwnerAtField] = time.Time{}
	ids := stuckRows(t, client, map[string]map[string]any{
		"finished":           finished(),
		"finished-cancelled": cancel(finished()),
		"finished-unset":     unset,
		"stopped":            stopped(),
		"stopped-cancelled":  cancel(stopped()),
	})
	got := stuckByID(t, q)
	for name, listed := range map[string]bool{
		"finished": true, "finished-cancelled": false, "finished-unset": true, "stopped": true, "stopped-cancelled": false,
	} {
		if _, found := got[ids[name]]; found != listed {
			t.Errorf("%s: listed = %v, want %v", name, found, listed)
		}
	}
}

func TestStuckRunsListsAnUndelegatedRetryUntilItReturns(t *testing.T) {
	q, client := queue(t)
	withdrawn := func(reason, retriedBy string, at time.Time) map[string]any {
		row := map[string]any{stateField: stateWithdrawn, withdrawnReasonField: reason, withdrawnAtField: at}
		if retriedBy != "" {
			row[retriedByField] = retriedBy
		}
		return row
	}
	const owner = "owner@example.test"
	ids := stuckRows(t, client, map[string]map[string]any{
		"retry":         withdrawn("undelegated", owner, stuckInside),
		"not-a-retry":   withdrawn("undelegated", "", stuckInside),
		"closed-ticket": withdrawn("completed", owner, stuckInside),
		"too-new":       withdrawn("undelegated", owner, stuckBefore),
	})
	got := stuckByID(t, q)
	want := dispatcher.Stuck{RunID: ids["retry"], Ticket: ids["retry"], State: "withdrawn", Reason: "undelegated", WithdrawnAt: stuckInside}
	if got[ids["retry"]] != want {
		t.Errorf("retry: got %+v, want %+v", got[ids["retry"]], want)
	}
	for _, name := range []string{"not-a-retry", "closed-ticket", "too-new"} {
		if s, found := got[ids[name]]; found {
			t.Errorf("%s: listed as %+v, want it left out", name, s)
		}
	}
	if _, err := q.RequeueReopened(context.Background(), ids["retry"], stuckBefore); err != nil {
		t.Fatal(err)
	}
	if s, found := stuckByID(t, q)[ids["retry"]]; found {
		t.Errorf("returned retry: listed as %+v, want it left out", s)
	}
}

func TestStuckRunsChangesNoRow(t *testing.T) {
	q, client := queue(t)
	ids := stuckRows(t, client, map[string]map[string]any{
		"queued": {stateField: stateQueued, queuedAtField: stuckInside},
	})
	ref := client.Collection(runsCollection).Doc(ids["queued"])
	before, err := ref.Get(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	stuckByID(t, q)
	after, err := ref.Get(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !after.UpdateTime.Equal(before.UpdateTime) {
		t.Fatalf("update time moved from %v to %v", before.UpdateTime, after.UpdateTime)
	}
}
