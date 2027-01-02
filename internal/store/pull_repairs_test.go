package store

import (
	"context"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/firestore"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
)

const repairRunURL = "https://github.com/octo/scratch/actions/runs/900"

var repairReservation = dispatcher.Reservation{Stage: dispatcher.StageRepair}

// openedRun seeds a run that opened a pull request, and returns that pull request as a poll that
// read its conflict would name it.
func openedRun(t *testing.T, q *Queue, client *firestore.Client, number int, change map[string]any) dispatcher.PullRepair {
	t.Helper()
	id := fresh("FRG-582")
	p := dispatcher.PullRepair{Repo: "octo/scratch", Number: number, URL: "https://github.com/octo/scratch/pull/" + id, HeadSHA: "h1",
		Run: dispatcher.RepairRun{RunID: id, Ticket: id, Attempt: 1}}
	row := map[string]any{stateField: stateClaimed, ticketIDField: id, repoField: p.Repo, attemptField: int64(1), outcomeField: "pr-opened",
		prURLField: p.URL, claimedAtField: queueAt}
	maps.Copy(row, change)
	seedRow(t, client, id, row)
	t.Cleanup(func() { _, _ = q.pullRepairRef(p.Repo, number).Delete(context.Background()) })
	return p
}

func repairClaim(p dispatcher.PullRepair, at time.Time) dispatcher.Claim {
	return dispatcher.Claim{RunID: p.Run.RunID, Repo: p.Repo, Stage: dispatcher.StageRepair, Attempt: p.Run.Attempt, ClaimedAt: at}
}

func claimRepair(t *testing.T, q *Queue, p dispatcher.PullRepair, at time.Time) string {
	t.Helper()
	ok, binding, err := q.ClaimRepair(context.Background(), p, at, generousBudget, openFacts, repairReservation)
	if err != nil || ok != (binding == "") {
		t.Fatalf("ClaimRepair = %v, %q, %v", ok, binding, err)
	}
	return binding
}

func TestAPullRequestIsGivenTwoRepairsWhateverBecomesOfThem(t *testing.T) {
	q, client := queue(t)
	resetLedger(t, client, 5)
	p := openedRun(t, q, client, 501, nil)
	// A time finer than the store keeps, as the poll's clock gives.
	at := queueAt.Add(123 * time.Nanosecond)
	for i := range dispatcher.MaxPullRepairs {
		if b := claimRepair(t, q, p, at); b != "" {
			t.Fatalf("repair %d withheld by %q", i+1, b)
		}
		if b := claimRepair(t, q, p, at.Add(time.Minute)); b != dispatcher.ConditionRepairRunning {
			t.Errorf("a second repair while one runs: %q, want %q", b, dispatcher.ConditionRepairRunning)
		}
		if err := q.ReleaseRepair(context.Background(), repairClaim(p, at), ""); err != nil {
			t.Fatal(err)
		}
		at = at.Add(time.Hour)
	}
	if b := claimRepair(t, q, p, at); b != dispatcher.ConditionRepairsSpent {
		t.Errorf("a third repair: %q, want %q", b, dispatcher.ConditionRepairsSpent)
	}
	if n := len(readLedgerDoc(t, client).Reservations); n != 0 {
		t.Errorf("%d slots are held after every repair ended", n)
	}
}

func TestTwoPollsClaimOneRepairBetweenThem(t *testing.T) {
	q, client := queue(t)
	resetLedger(t, client, 5)
	p := openedRun(t, q, client, 502, nil)
	var wg sync.WaitGroup
	claimed := make([]bool, 4)
	for i := range claimed {
		wg.Go(func() {
			ok, _, err := q.ClaimRepair(context.Background(), p, queueAt.Add(time.Duration(i)*time.Second), generousBudget, openFacts, repairReservation)
			if err != nil {
				t.Error(err)
			}
			claimed[i] = ok
		})
	}
	wg.Wait()
	n := 0
	for _, ok := range claimed {
		if ok {
			n++
		}
	}
	if n != 1 {
		t.Errorf("%d of 4 polls claimed the repair, want 1", n)
	}
}

// The run's record is what its pull request came from, so no step of a repair writes it, and
// nothing that reads the runs in flight takes the repair for one.
func TestARepairLeavesItsRunAsItWas(t *testing.T) {
	q, client := queue(t)
	resetLedger(t, client, 5)
	ctx := context.Background()
	p := openedRun(t, q, client, 503, nil)
	rowRef := client.Collection(runsCollection).Doc(p.Run.RunID)
	before, err := rowRef.Get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if b := claimRepair(t, q, p, queueAt); b != "" {
		t.Fatalf("withheld by %q", b)
	}
	if err := q.RecordStageRunURL(ctx, repairClaim(p, queueAt), repairRunURL); err != nil {
		t.Fatal(err)
	}
	repairing, err := q.RunningRepairs(ctx)
	if err != nil || len(repairing) != 1 || repairing[0].WorkflowRunURL != repairRunURL || repairing[0].Claim.RunID != p.Run.RunID || !repairing[0].Claim.ClaimedAt.Equal(queueAt) {
		t.Errorf("RunningRepairs = %+v, %v, want this one", repairing, err)
	}
	if runs, err := q.ClaimedRuns(ctx); err != nil || len(runs) != 0 {
		t.Errorf("ClaimedRuns = %+v, %v, want none", runs, err)
	}
	if runs, err := q.Running(ctx); err != nil || len(runs) != 0 {
		t.Errorf("Running = %+v, %v, want none", runs, err)
	}
	if runs, err := q.TicketRuns(ctx, []string{p.Run.RunID}); err != nil || runs[p.Run.RunID].Stage != "" {
		t.Errorf("TicketRuns = %+v, %v, want no stage", runs, err)
	}
	key := reservationKey(p.Run.RunID, 1, dispatcher.StageRepair)
	// The sweep frees the slot of a repair nobody heard of again, and only once its window is past.
	for _, tt := range []struct {
		after time.Duration
		held  bool
	}{{time.Hour, true}, {3 * time.Hour, false}} {
		if _, err := q.SweepAbandoned(ctx, queueAt.Add(tt.after), dispatcher.AbandonWindows{Plan: 6 * time.Hour, Build: 6 * time.Hour, Repair: 2 * time.Hour}); err != nil {
			t.Fatal(err)
		}
		if got := holds(t, client, key); got != tt.held {
			t.Errorf("slot held %v after %v, want %v", got, tt.after, tt.held)
		}
	}
	after, err := rowRef.Get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !after.UpdateTime.Equal(before.UpdateTime) || !reflect.DeepEqual(after.Data(), before.Data()) {
		t.Errorf("the run's row changed from %v to %v", before.Data(), after.Data())
	}
}

func TestARepairTakesASlotLikeAnyOtherRun(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	resetLedger(t, client, 1)
	p, other := openedRun(t, q, client, 504, nil), openedRun(t, q, client, 505, nil)
	if b := claimRepair(t, q, p, queueAt); b != "" {
		t.Fatalf("withheld by %q", b)
	}
	if b := claimRepair(t, q, other, queueAt); b != dispatcher.ConditionConcurrency {
		t.Errorf("a second repair at one run at once: %q, want %q", b, dispatcher.ConditionConcurrency)
	}
	build := fresh("FRG-582")
	forget(t, client, build)
	if err := q.Enqueue(ctx, queuedRun(build, 1)); err != nil {
		t.Fatal(err)
	}
	if ok, b, err := q.TryClaim(ctx, build, queueAt, generousBudget, openFacts, dispatcher.Reservation{Stage: dispatcher.StageBuild}); err != nil || ok {
		t.Errorf("a build was claimed over a running repair: %v, %q, %v", ok, b, err)
	}
	// A claim withheld is no repair, so it is not counted.
	if snap, err := q.pullRepairRef(other.Repo, other.Number).Get(ctx); err == nil {
		t.Errorf("a withheld repair was counted: %v", snap.Data())
	}
}

func TestARepairIsHeldWhereAnyDispatchIs(t *testing.T) {
	q, client := queue(t)
	resetLedger(t, client, 5)
	p := openedRun(t, q, client, 506, nil)
	paused, tripped := openFacts, openFacts
	paused.OwnerPaused, tripped.BreakerTripped = true, true
	spent := generousBudget
	spent.ProviderWindows = []dispatcher.Window{{Name: "5h", Period: 5 * time.Hour}}
	for want, tt := range map[string]struct {
		facts  dispatcher.Facts
		budget dispatcher.BudgetConfig
		cost   dispatcher.Reservation
	}{
		dispatcher.ConditionOwnerPaused:    {paused, generousBudget, repairReservation},
		dispatcher.ConditionCircuitBreaker: {tripped, generousBudget, repairReservation},
		"5h":                               {openFacts, spent, dispatcher.Reservation{Stage: dispatcher.StageRepair, ProviderCost: 1}},
	} {
		ok, binding, err := q.ClaimRepair(context.Background(), p, queueAt, tt.budget, tt.facts, tt.cost)
		if err != nil || ok || !strings.Contains(binding, want) {
			t.Errorf("ClaimRepair = %v, %q, %v, want it held by %q", ok, binding, err, want)
		}
	}
}

func TestARepairIsClaimedOnlyForTheRunItWasReadFor(t *testing.T) {
	q, client := queue(t)
	resetLedger(t, client, 5)
	for name, change := range map[string]map[string]any{
		"requeued since":       {outcomeField: "", attemptField: int64(2)},
		"on another attempt":   {attemptField: int64(2)},
		"superseded since":     {prURLField: "https://github.com/octo/scratch/pull/9999"},
		"ended with no branch": {outcomeField: "no-changes"},
	} {
		p := openedRun(t, q, client, 507, change)
		if b := claimRepair(t, q, p, queueAt); b != dispatcher.ConditionRepairRunChanged {
			t.Errorf("%s: %q, want %q", name, b, dispatcher.ConditionRepairRunChanged)
		}
	}
}

func TestReleaseRepairLeavesALaterClaimsSlot(t *testing.T) {
	q, client := queue(t)
	resetLedger(t, client, 5)
	p := openedRun(t, q, client, 508, nil)
	if b := claimRepair(t, q, p, queueAt); b != "" {
		t.Fatalf("withheld by %q", b)
	}
	if err := q.ReleaseRepair(context.Background(), repairClaim(p, queueAt.Add(-time.Hour)), "person-commit"); err != nil {
		t.Fatal(err)
	}
	if !holds(t, client, reservationKey(p.Run.RunID, 1, dispatcher.StageRepair)) {
		t.Error("an earlier claim released a later one's slot")
	}
	if snap, err := q.pullRepairRef(p.Repo, p.Number).Get(context.Background()); err != nil || snap.Data()["refused"] != "" {
		t.Errorf("an earlier claim's refusal was kept on a later one: %v, %v", snap.Data(), err)
	}
}

// A head a repair refused is not tried again; one pushed since is, and its claim forgets the refusal.
func TestARefusedHeadIsGivenNoOtherRepair(t *testing.T) {
	q, client := queue(t)
	resetLedger(t, client, 5)
	p := openedRun(t, q, client, 510, nil)
	if b := claimRepair(t, q, p, queueAt); b != "" {
		t.Fatalf("withheld by %q", b)
	}
	if err := q.ReleaseRepair(context.Background(), repairClaim(p, queueAt), "person-commit"); err != nil {
		t.Fatal(err)
	}
	if holds(t, client, reservationKey(p.Run.RunID, 1, dispatcher.StageRepair)) {
		t.Error("the refused repair kept its slot")
	}
	later := queueAt.Add(time.Hour)
	if b := claimRepair(t, q, p, later); b != dispatcher.ConditionRepairRefused+"person-commit" {
		t.Errorf("the same head: %q", b)
	}
	p.HeadSHA = "h2"
	if b := claimRepair(t, q, p, later); b != "" {
		t.Errorf("a new head was withheld by %q", b)
	}
	if err := q.ReleaseRepair(context.Background(), repairClaim(p, later), ""); err != nil {
		t.Fatal(err)
	}
	if b := claimRepair(t, q, p, later.Add(time.Hour)); b != dispatcher.ConditionRepairsSpent {
		t.Errorf("after a repair that refused nothing: %q, want %q", b, dispatcher.ConditionRepairsSpent)
	}
}

func TestUnsettledRunsSaysWhichPullRequestsWereRepaired(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	resetLedger(t, client, 5)
	p := openedRun(t, q, client, 511, nil)
	// Its recorded address names the pull request its repair is counted under.
	p.URL = "https://github.com/octo/scratch/pull/511"
	rows := map[string]string{p.Run.RunID: p.URL, fresh("other"): "https://github.com/octo/scratch/pull/512", fresh("other"): "https://example.com/none"}
	for id, url := range rows {
		seedRow(t, client, id, map[string]any{stateField: stateClaimed, ticketIDField: id, repoField: p.Repo, attemptField: int64(1), outcomeField: "pr-opened",
			prURLField: url, claimedAtField: queueAt})
	}
	read := func() map[string]bool {
		t.Helper()
		runs, err := NewChecks(client).UnsettledRuns(ctx, 1000)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]bool{}
		for _, r := range runs {
			if _, ours := rows[r.ID]; ours {
				got[r.ID] = r.Repaired
			}
		}
		return got
	}
	for _, want := range []bool{false, true} {
		if got := read(); len(got) != len(rows) || got[p.Run.RunID] != want || slices.Contains(slices.Collect(maps.Values(got)), true) != want {
			t.Errorf("repaired = %v, want %v for %s alone", got, want, p.Run.RunID)
		}
		if b := claimRepair(t, q, p, queueAt); !want && b != "" {
			t.Fatalf("withheld by %q", b)
		}
	}
}

func TestRepairRunReadsTheRunThatOpenedThePullRequest(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	p := openedRun(t, q, client, 509, map[string]any{privateField: true})
	got, ok, err := q.RepairRun(ctx, p.URL)
	if err != nil || !ok || got.RunID != p.Run.RunID || got.Ticket != p.Run.Ticket || got.Attempt != 1 || !got.Private {
		t.Errorf("RepairRun = %+v, %v, %v, want run %s", got, ok, err, p.Run.RunID)
	}
	for _, url := range []string{"", p.URL + "0"} {
		if _, ok, err := q.RepairRun(ctx, url); ok || err != nil {
			t.Errorf("RepairRun(%q) = %v, %v, want none", url, ok, err)
		}
	}
	twin := openedRun(t, q, client, 509, map[string]any{prURLField: p.URL})
	if _, ok, err := q.RepairRun(ctx, twin.URL); ok || err != nil {
		t.Errorf("an unrecorded address = %v, %v, want none", ok, err)
	}
	if _, ok, err := q.RepairRun(ctx, p.URL); ok || err != nil {
		t.Errorf("an address two runs record = %v, %v, want none", ok, err)
	}
}
