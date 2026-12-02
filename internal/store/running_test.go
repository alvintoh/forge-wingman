package store

import (
	"context"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/firestore"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
	"github.com/alvintoh/forge-wingman/internal/money"
	"github.com/alvintoh/forge-wingman/internal/runner"
)

// bookedReservations keys each claim the way a claim books its reservation.
func bookedReservations(claims ...reservationEntry) map[string]reservationEntry {
	reservations := make(map[string]reservationEntry, len(claims))
	for _, claim := range claims {
		reservations[reservationKey(claim.TicketID, claim.Attempt, claim.Stage)] = claim
	}
	return reservations
}

// seedRunRow writes a run row in state, holding title unless it is empty.
func seedRunRow(t *testing.T, client *firestore.Client, id, state, title string) {
	t.Helper()
	row := map[string]any{ticketIDField: id, repoField: "octo/scratch", stateField: state}
	if title != "" {
		row[ticketTitleField] = title
	}
	if _, err := client.Collection(runsCollection).Doc(id).Set(context.Background(), row); err != nil {
		t.Fatal(err)
	}
}

func TestRunningListsOneEntryPerReservationWithItsRowsTitle(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	plan, single, build := fresh("running-plan"), fresh("running-single"), fresh("running-build")
	untitled := fresh("running-untitled")
	forget(t, client, plan, single, build, untitled)
	seedRunRow(t, client, plan, stateClaimed, "Plan the widget")
	seedRunRow(t, client, single, stateClaimed, "Build the widget")
	seedRunRow(t, client, build, stateClaimed, "Build the gadget")
	seedRunRow(t, client, untitled, stateClaimed, "")
	seedLedger(t, client, 4, bookedReservations(
		reservationEntry{TicketID: plan, Repo: "octo/scratch", Stage: dispatcher.StagePlan, ClaimedAt: queueAt},
		reservationEntry{TicketID: single, Repo: "octo/scratch", ClaimedAt: queueAt.Add(time.Minute), Attempt: 2},
		reservationEntry{TicketID: build, Repo: "octo/scratch", Stage: dispatcher.StageBuild, ClaimedAt: queueAt.Add(2 * time.Minute)},
		reservationEntry{TicketID: untitled, Repo: "octo/scratch", Stage: dispatcher.StageBuild, ClaimedAt: queueAt.Add(3 * time.Minute)},
	))
	runs, err := q.Running(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]Running{
		plan:     {Ticket: plan, Repo: "octo/scratch", RunID: plan, Stage: "plan", ClaimedAt: queueAt, Title: "Plan the widget"},
		single:   {Ticket: single, Repo: "octo/scratch", RunID: single, Attempt: 2, ClaimedAt: queueAt.Add(time.Minute), Title: "Build the widget"},
		build:    {Ticket: build, Repo: "octo/scratch", RunID: build, Stage: "build", ClaimedAt: queueAt.Add(2 * time.Minute), Title: "Build the gadget"},
		untitled: {Ticket: untitled, Repo: "octo/scratch", RunID: untitled, Stage: "build", ClaimedAt: queueAt.Add(3 * time.Minute)},
	}
	if len(runs) != len(want) {
		t.Fatalf("runs = %+v, want one entry per reservation", runs)
	}
	for _, run := range runs {
		entry, ok := want[run.Ticket]
		if !ok {
			t.Errorf("unexpected entry %+v", run)
			continue
		}
		if run.Repo != entry.Repo || run.RunID != entry.RunID || run.Attempt != entry.Attempt || run.Stage != entry.Stage ||
			run.Title != entry.Title || !run.ClaimedAt.Equal(entry.ClaimedAt) {
			t.Errorf("entry %s = %+v, want %+v", run.Ticket, run, entry)
		}
	}
}

func TestRunningLeavesOutARunWhosePlanHasSettled(t *testing.T) {
	q, client := queue(t)
	planned, building := fresh("running-planned"), fresh("running-claimed")
	forget(t, client, planned, building)
	seedRunRow(t, client, planned, statePlanned, "Plan the widget")
	seedRunRow(t, client, building, stateClaimed, "Build the gadget")
	// A planned run holds no reservation: its plan stage released it and its
	// build has not claimed one yet.
	seedLedger(t, client, 1, bookedReservations(
		reservationEntry{TicketID: building, Repo: "octo/scratch", Stage: dispatcher.StageBuild, ClaimedAt: queueAt},
	))
	runs, err := q.Running(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1 || runs[0].Ticket != building {
		t.Fatalf("runs = %+v, want only the run that holds a reservation, %s", runs, building)
	}
}

func TestRunningServesAnEmptyLedgerAsNoEntries(t *testing.T) {
	q, client := queue(t)
	resetLedger(t, client, 1)
	runs, err := q.Running(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if runs == nil || len(runs) != 0 {
		t.Fatalf("runs = %v, want an empty list", runs)
	}
}

func TestRunningServesAnEmptyTitleForAReservationWithNoRow(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	gone := fresh("running-gone")
	// A reservation the ledger holds for a row that is not there, which a suite
	// run interrupted before its cleanup could also leave behind.
	if _, err := client.Collection(runsCollection).Doc(gone).Delete(ctx); err != nil {
		t.Fatal(err)
	}
	seedLedger(t, client, 1, bookedReservations(
		reservationEntry{TicketID: gone, Repo: "octo/scratch", Stage: dispatcher.StageBuild, ClaimedAt: queueAt},
	))
	runs, err := q.Running(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1 {
		t.Fatalf("runs = %+v, want the one reservation", runs)
	}
	got := runs[0]
	if got.Ticket != gone || got.Repo != "octo/scratch" || got.Stage != "build" || got.Title != "" || !got.ClaimedAt.Equal(queueAt) {
		t.Fatalf("entry = %+v, want the reservation with an empty title", got)
	}
}

// TestRunningServesTheTicketsAddressAndTheClaimsActionsRun reads the two
// addresses the running view links by: the Linear issue the run row holds, and
// the Actions run the claim's own dispatch started.
func TestRunningServesTheTicketsAddressAndTheClaimsActionsRun(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	linked, bare := fresh("running-linked"), fresh("running-bare")
	forget(t, client, linked, bare)
	address := "https://linear.app/octo/issue/" + linked
	seedRow(t, client, linked, map[string]any{
		ticketIDField: linked, repoField: "octo/scratch", stateField: stateClaimed,
		ticketTitleField: "Build the widget", ticketURLField: address,
	})
	seedRunRow(t, client, bare, stateClaimed, "Build the gadget")
	runURL := "https://github.com/octo/scratch/actions/runs/7"
	seedLedger(t, client, 2, bookedReservations(
		reservationEntry{TicketID: linked, Repo: "octo/scratch", Stage: dispatcher.StageBuild, ClaimedAt: queueAt, StageRunURL: runURL},
		reservationEntry{TicketID: bare, Repo: "octo/scratch", Stage: dispatcher.StageBuild, ClaimedAt: queueAt},
	))
	runs, err := q.Running(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]Running{
		linked: {Ticket: linked, Repo: "octo/scratch", RunID: linked, Stage: "build", ClaimedAt: queueAt,
			Title: "Build the widget", TicketURL: address, StageRunURL: runURL},
		bare: {Ticket: bare, Repo: "octo/scratch", RunID: bare, Stage: "build", ClaimedAt: queueAt, Title: "Build the gadget"},
	}
	if len(runs) != len(want) {
		t.Fatalf("runs = %+v, want one entry per reservation", runs)
	}
	for _, run := range runs {
		entry, ok := want[run.Ticket]
		if !ok {
			t.Errorf("unexpected entry %+v", run)
			continue
		}
		if run.Repo != entry.Repo || run.RunID != entry.RunID || run.Stage != entry.Stage || run.Title != entry.Title ||
			run.TicketURL != entry.TicketURL || run.StageRunURL != entry.StageRunURL || !run.ClaimedAt.Equal(entry.ClaimedAt) {
			t.Errorf("entry %s = %+v, want %+v", run.Ticket, run, entry)
		}
	}
}

// TestRunningServesOnlyTheCurrentClaimsStageAddress is the view's link to a
// stage. A claim books its entry afresh, so an address an earlier claim wrote is
// never served for the one now running: here a plan is reclaimed at the same
// attempt and stage after the dispatch that started it never reached GitHub.
func TestRunningServesOnlyTheCurrentClaimsStageAddress(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	run := queuedRun(fresh("running-stage-url"), 1)
	forget(t, client, run.RunID)
	resetLedger(t, client, 1)
	if err := q.Enqueue(ctx, run); err != nil {
		t.Fatal(err)
	}
	plan := dispatcher.Reservation{ProviderCost: money.FromUSD(0.05), Stage: dispatcher.StagePlan}
	claim := func(at time.Time) dispatcher.Claim {
		t.Helper()
		if ok, binding, err := q.TryClaim(ctx, run.RunID, at, generousBudget, openFacts, plan); err != nil || !ok {
			t.Fatalf("claim: ok %v, binding %q, err %v", ok, binding, err)
		}
		return dispatcher.Claim{RunID: run.RunID, Stage: dispatcher.StagePlan, ClaimedAt: at}
	}
	firstClaim := claim(queueAt)
	first := "https://github.com/octo/scratch/actions/runs/1"
	if err := q.RecordStageRunURL(ctx, firstClaim, first); err != nil {
		t.Fatal(err)
	}
	if served, ok := servedRun(t, q, run.RunID); !ok || served.StageRunURL != first {
		t.Fatalf("entry = %+v (found %v), want the stage address %q", served, ok, first)
	}
	if err := q.Release(ctx, run.RunID, queueAt.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	// A dispatch answers after its claim was released: there is no entry left to
	// write, which is no error and leaves the ledger without one.
	if err := q.RecordStageRunURL(ctx, firstClaim, first); err != nil {
		t.Fatalf("recording against a released claim: %v", err)
	}
	if _, has := readLedgerDoc(t, client).Reservations[reservationKey(run.RunID, 0, dispatcher.StagePlan)]; has {
		t.Fatal("recording against a released claim booked a reservation again")
	}
	if served, ok := servedRun(t, q, run.RunID); ok {
		t.Fatalf("entry = %+v, want none for a released claim", served)
	}
	// A claim that carries no booked time cannot be told from the entry a claim
	// of its own would book, so it writes nothing either rather than create one.
	if err := q.RecordStageRunURL(ctx, dispatcher.Claim{RunID: run.RunID, Stage: dispatcher.StagePlan}, first); err != nil {
		t.Fatalf("recording a claim with no booked time: %v", err)
	}
	if _, has := readLedgerDoc(t, client).Reservations[reservationKey(run.RunID, 0, dispatcher.StagePlan)]; has {
		t.Fatal("recording a claim with no booked time booked a reservation again")
	}
	// The next poll books the same attempt and stage again, at its own claim
	// time; the released claim's reply landing now must not reach it.
	secondClaim := claim(queueAt.Add(2 * time.Minute))
	if served, ok := servedRun(t, q, run.RunID); !ok || served.StageRunURL != "" {
		t.Fatalf("entry = %+v (found %v), want no address until this claim's own dispatch", served, ok)
	}
	if err := q.RecordStageRunURL(ctx, firstClaim, first); err != nil {
		t.Fatalf("recording a released claim's reply onto the claim booked since: %v", err)
	}
	if served, ok := servedRun(t, q, run.RunID); !ok || served.StageRunURL != "" {
		t.Fatalf("entry = %+v (found %v), want the re-booked claim left without the old claim's address", served, ok)
	}
	second := "https://github.com/octo/scratch/actions/runs/2"
	if err := q.RecordStageRunURL(ctx, secondClaim, second); err != nil {
		t.Fatal(err)
	}
	if served, ok := servedRun(t, q, run.RunID); !ok || served.StageRunURL != second {
		t.Fatalf("entry = %+v (found %v), want this claim's own %q", served, ok, second)
	}
}

// TestRecordStageRunURLLeavesAnEarlierAttemptsClaimAlone books the run's next
// attempt under its own ledger key, so a reply for the attempt that ended is
// never served for the one now running — the attempt is part of the identity
// beside the claim time.
func TestRecordStageRunURLLeavesAnEarlierAttemptsClaimAlone(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	run := queuedRun(fresh("running-stage-attempt"), 1)
	forget(t, client, run.RunID)
	resetLedger(t, client, 1)
	if err := q.Enqueue(ctx, run); err != nil {
		t.Fatal(err)
	}
	plan := dispatcher.Reservation{ProviderCost: money.FromUSD(0.05), Stage: dispatcher.StagePlan}
	claim := func(attempt int, at time.Time) dispatcher.Claim {
		t.Helper()
		if ok, binding, err := q.TryClaim(ctx, run.RunID, at, generousBudget, openFacts, plan); err != nil || !ok {
			t.Fatalf("claim: ok %v, binding %q, err %v", ok, binding, err)
		}
		return dispatcher.Claim{RunID: run.RunID, Stage: dispatcher.StagePlan, Attempt: attempt, ClaimedAt: at}
	}
	firstClaim := claim(0, queueAt)
	first := "https://github.com/octo/scratch/actions/runs/1"
	if err := q.RecordStageRunURL(ctx, firstClaim, first); err != nil {
		t.Fatal(err)
	}
	// The attempt ends without recording, so the owner's requeue books the next.
	if _, err := client.Collection(runsCollection).Doc(run.RunID).Update(ctx,
		[]firestore.Update{{Path: outcomeField, Value: string(runner.OutcomeAgentFailed)}}); err != nil {
		t.Fatal(err)
	}
	if _, err := q.Requeue(ctx, run.RunID, queueAt.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if res, has := readLedgerDoc(t, client).Reservations[reservationKey(run.RunID, 0, dispatcher.StagePlan)]; has {
		t.Fatalf("reservation %+v, want the ended attempt's entry dropped", res)
	}
	// The requeue moved the run to its next attempt, which the new claim books under.
	secondClaim := claim(1, queueAt.Add(2*time.Minute))
	// The ended attempt's reply lands now, naming a key no claim holds.
	if err := q.RecordStageRunURL(ctx, firstClaim, first); err != nil {
		t.Fatalf("recording the ended attempt's reply: %v", err)
	}
	// A claim naming the ended attempt, at the claim time the new one booked, is
	// still another claim: the attempt decides, whatever the time says.
	if err := q.RecordStageRunURL(ctx, dispatcher.Claim{RunID: run.RunID, Stage: dispatcher.StagePlan, ClaimedAt: secondClaim.ClaimedAt}, first); err != nil {
		t.Fatalf("recording the ended attempt's claim time onto the new attempt: %v", err)
	}
	if served, ok := servedRun(t, q, run.RunID); !ok || served.StageRunURL != "" {
		t.Fatalf("entry = %+v (found %v), want no address from the ended attempt", served, ok)
	}
	second := "https://github.com/octo/scratch/actions/runs/2"
	if err := q.RecordStageRunURL(ctx, secondClaim, second); err != nil {
		t.Fatal(err)
	}
	if served, ok := servedRun(t, q, run.RunID); !ok || served.StageRunURL != second {
		t.Fatalf("entry = %+v (found %v), want the new attempt's own %q", served, ok, second)
	}
	// The claim this test ended on leaves no reservation behind for the suite.
	if err := q.Release(ctx, run.RunID, queueAt.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
}

// TestRunningServesNoPlanAddressForTheBuildThatFollows books a run's plan,
// records its Actions run, settles it and books the build: the build is another
// claim, so the plan's address is never served for it, and a plan reply that
// lands late reaches nothing the build holds.
func TestRunningServesNoPlanAddressForTheBuildThatFollows(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	run := queuedRun(fresh("running-stage-build"), 1)
	forget(t, client, run.RunID)
	resetLedger(t, client, 1)
	if err := q.Enqueue(ctx, run); err != nil {
		t.Fatal(err)
	}
	plan := dispatcher.Reservation{ProviderCost: money.FromUSD(0.05), Stage: dispatcher.StagePlan}
	if ok, binding, err := q.TryClaim(ctx, run.RunID, queueAt, generousBudget, openFacts, plan); err != nil || !ok {
		t.Fatalf("plan claim: ok %v, binding %q, err %v", ok, binding, err)
	}
	planClaim := dispatcher.Claim{RunID: run.RunID, Stage: dispatcher.StagePlan, ClaimedAt: queueAt}
	planURL := "https://github.com/octo/scratch/actions/runs/1"
	if err := q.RecordStageRunURL(ctx, planClaim, planURL); err != nil {
		t.Fatal(err)
	}
	if served, ok := servedRun(t, q, run.RunID); !ok || served.StageRunURL != planURL {
		t.Fatalf("entry = %+v (found %v), want the plan's own %q", served, ok, planURL)
	}
	if err := q.SettlePlan(ctx, run.RunID, attemptOf(0)); err != nil {
		t.Fatal(err)
	}
	build := dispatcher.Reservation{ProviderCost: money.Dollar, Stage: dispatcher.StageBuild}
	buildAt := queueAt.Add(time.Hour)
	if ok, binding, err := q.TryClaim(ctx, run.RunID, buildAt, generousBudget, openFacts, build); err != nil || !ok {
		t.Fatalf("build claim: ok %v, binding %q, err %v", ok, binding, err)
	}
	if served, ok := servedRun(t, q, run.RunID); !ok || served.Stage != dispatcher.StageBuild || served.StageRunURL != "" {
		t.Fatalf("entry = %+v (found %v), want the build served with no address until its own dispatch", served, ok)
	}
	// The plan's reply lands only now: its claim is gone, so the build keeps none.
	if err := q.RecordStageRunURL(ctx, planClaim, planURL); err != nil {
		t.Fatalf("recording the settled plan's reply: %v", err)
	}
	if served, ok := servedRun(t, q, run.RunID); !ok || served.StageRunURL != "" {
		t.Fatalf("entry = %+v (found %v), want the build left without the plan's address", served, ok)
	}
	buildURL := "https://github.com/octo/scratch/actions/runs/2"
	if err := q.RecordStageRunURL(ctx, dispatcher.Claim{RunID: run.RunID, Stage: dispatcher.StageBuild, ClaimedAt: buildAt}, buildURL); err != nil {
		t.Fatal(err)
	}
	if served, ok := servedRun(t, q, run.RunID); !ok || served.StageRunURL != buildURL {
		t.Fatalf("entry = %+v (found %v), want the build's own %q", served, ok, buildURL)
	}
	// The claim this test ended on leaves no reservation behind for the suite.
	if err := q.Release(ctx, run.RunID, queueAt.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
}

// TestRunningServesNoAddressForAResumedPlanUntilItsOwnDispatch suspends a plan
// on a decision and resumes it once answered: the resumed plan books the same
// attempt and stage again, and is served without the suspended claim's address
// until its own dispatch records one.
func TestRunningServesNoAddressForAResumedPlanUntilItsOwnDispatch(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	run := queuedRun(fresh("running-stage-resumed"), 1)
	forget(t, client, run.RunID)
	resetLedger(t, client, 1)
	if err := q.Enqueue(ctx, run); err != nil {
		t.Fatal(err)
	}
	plan := dispatcher.Reservation{ProviderCost: money.FromUSD(0.05), Stage: dispatcher.StagePlan}
	claim := func(at time.Time) dispatcher.Claim {
		t.Helper()
		if ok, binding, err := q.TryClaim(ctx, run.RunID, at, generousBudget, openFacts, plan); err != nil || !ok {
			t.Fatalf("claim: ok %v, binding %q, err %v", ok, binding, err)
		}
		return dispatcher.Claim{RunID: run.RunID, Stage: dispatcher.StagePlan, ClaimedAt: at}
	}
	suspended := claim(queueAt)
	first := "https://github.com/octo/scratch/actions/runs/1"
	if err := q.RecordStageRunURL(ctx, suspended, first); err != nil {
		t.Fatal(err)
	}
	if err := q.Suspend(ctx, run.RunID, storeDecision, first, queueAt.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := q.Answer(ctx, run.RunID, storeDecision.Options[0].Label, queueAt.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	resumed := claim(queueAt.Add(3 * time.Minute))
	if served, ok := servedRun(t, q, run.RunID); !ok || served.StageRunURL != "" {
		t.Fatalf("entry = %+v (found %v), want the resumed plan served with no address", served, ok)
	}
	// The suspended plan's reply lands late, on the key the resumed plan booked.
	if err := q.RecordStageRunURL(ctx, suspended, first); err != nil {
		t.Fatalf("recording the suspended plan's reply: %v", err)
	}
	if served, ok := servedRun(t, q, run.RunID); !ok || served.StageRunURL != "" {
		t.Fatalf("entry = %+v (found %v), want the resumed plan left without the suspended one's address", served, ok)
	}
	second := "https://github.com/octo/scratch/actions/runs/2"
	if err := q.RecordStageRunURL(ctx, resumed, second); err != nil {
		t.Fatal(err)
	}
	if served, ok := servedRun(t, q, run.RunID); !ok || served.StageRunURL != second {
		t.Fatalf("entry = %+v (found %v), want the resumed plan's own %q", served, ok, second)
	}
	// The claim this test ended on leaves no reservation behind for the suite.
	if err := q.Release(ctx, run.RunID, queueAt.Add(4*time.Minute)); err != nil {
		t.Fatal(err)
	}
}

// TestRecordStageRunURLReportsAClosedStore proves the failure the dispatcher
// logs, wrapped so the log names what it was recording.
func TestRecordStageRunURLReportsAClosedStore(t *testing.T) {
	q, client := queue(t)
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	c := dispatcher.Claim{RunID: fresh("running-stage-url-closed"), Stage: dispatcher.StagePlan, ClaimedAt: queueAt}
	err := q.RecordStageRunURL(context.Background(), c, "https://github.com/octo/scratch/actions/runs/1")
	if err == nil {
		t.Fatal("recorded an Actions run against a closed store")
	}
	if !strings.Contains(err.Error(), "recording the Actions run") {
		t.Fatalf("err = %q, want it to name the write", err)
	}
}

// TestRecordStageRunURLReportsALedgerItCannotRead proves a ledger this build
// cannot decode fails the write rather than reading as "no claim", which is the
// deploy-skew shape: a newer dispatcher writes an entry shape this build does
// not know.
func TestRecordStageRunURLReportsALedgerItCannotRead(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	resetLedger(t, client, 1)
	if _, err := client.Collection(dispatchCollection).Doc(ledgerDocID).Update(ctx,
		[]firestore.Update{{Path: "reservations", Value: "not a reservation map"}}); err != nil {
		t.Fatal(err)
	}
	c := dispatcher.Claim{RunID: fresh("running-stage-url-unreadable"), Stage: dispatcher.StagePlan, ClaimedAt: queueAt}
	err := q.RecordStageRunURL(ctx, c, "https://github.com/octo/scratch/actions/runs/1")
	if err == nil {
		t.Fatal("recorded an Actions run into a ledger it could not read")
	}
	if !strings.Contains(err.Error(), "decoding the ledger") || !strings.Contains(err.Error(), "recording the Actions run") {
		t.Fatalf("err = %q, want the ledger read and the write named", err)
	}
}

// TestClaimTimeMatchesKeepsWhatAStoredTimeKeeps pins the comparison to the
// microsecond: a stored claim time loses whatever the claim carried below it,
// and a different microsecond is still a different claim.
func TestClaimTimeMatchesKeepsWhatAStoredTimeKeeps(t *testing.T) {
	booked := queueAt.Add(1500*time.Microsecond + 123*time.Nanosecond)
	stored := queueAt.Add(1500 * time.Microsecond)
	if !claimTimeMatches(stored, booked) {
		t.Fatal("a claim time the store truncated did not match the one that booked it")
	}
	if claimTimeMatches(stored.Add(time.Microsecond), booked) {
		t.Fatal("a claim time a microsecond later matched")
	}
}

// TestRecordStageRunURLMatchesTheClaimItBooked keeps the claim identity through
// the store's own precision: a claim time of sub-microsecond precision is kept
// truncated, and the claim that booked it still matches the entry it reads back.
func TestRecordStageRunURLMatchesTheClaimItBooked(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	run := queuedRun(fresh("running-stage-nanos"), 1)
	forget(t, client, run.RunID)
	resetLedger(t, client, 1)
	if err := q.Enqueue(ctx, run); err != nil {
		t.Fatal(err)
	}
	at := queueAt.Add(1500*time.Microsecond + 123*time.Nanosecond)
	plan := dispatcher.Reservation{ProviderCost: money.FromUSD(0.05), Stage: dispatcher.StagePlan}
	if ok, binding, err := q.TryClaim(ctx, run.RunID, at, generousBudget, openFacts, plan); err != nil || !ok {
		t.Fatalf("claim: ok %v, binding %q, err %v", ok, binding, err)
	}
	c := dispatcher.Claim{RunID: run.RunID, Stage: dispatcher.StagePlan, ClaimedAt: at}
	stage := "https://github.com/octo/scratch/actions/runs/3"
	if err := q.RecordStageRunURL(ctx, c, stage); err != nil {
		t.Fatal(err)
	}
	if served, ok := servedRun(t, q, run.RunID); !ok || served.StageRunURL != stage {
		t.Fatalf("entry = %+v (found %v), want the address of the claim that booked a sub-second time", served, ok)
	}
}

// TestRunningKeepsTheTicketsAddressThroughFinalizeAndRequeue holds the address
// outside the record: the record job's whole-field write and a requeue both
// leave it, and the next claim still serves it.
func TestRunningKeepsTheTicketsAddressThroughFinalizeAndRequeue(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	run := queuedRun(fresh("running-ticket-url"), 1)
	run.TicketURL = "https://linear.app/octo/issue/" + run.RunID
	forget(t, client, run.RunID)
	resetLedger(t, client, 1)
	if err := q.Enqueue(ctx, run); err != nil {
		t.Fatal(err)
	}
	res := dispatcher.Reservation{ProviderCost: money.Dollar}
	if ok, binding, err := q.TryClaim(ctx, run.RunID, queueAt, generousBudget, openFacts, res); err != nil || !ok {
		t.Fatalf("claim: ok %v, binding %q, err %v", ok, binding, err)
	}
	recs := NewRecords(client)
	in := runner.FinalizeInput{RunID: run.RunID, AttemptID: "1-1", Attempt: attemptOf(0), RunResult: "failure", PRResult: "skipped",
		Identity: runner.Identity{Account: "octo", Owner: "octo"}}
	if _, err := runner.Finalize(ctx, recs, q, recs, in, queueAt.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	// The address sits outside the record, so the record write leaves it: moved
	// inside runner.Record, Finalize's whole-field write would zero it here.
	if got := str(readRow(t, client, run.RunID), ticketURLField); got != run.TicketURL {
		t.Fatalf("ticket_url after the record write = %q, want %q", got, run.TicketURL)
	}
	if _, err := q.Requeue(ctx, run.RunID, queueAt.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if ok, binding, err := q.TryClaim(ctx, run.RunID, queueAt.Add(3*time.Hour), generousBudget, openFacts, res); err != nil || !ok {
		t.Fatalf("claim after the requeue: ok %v, binding %q, err %v", ok, binding, err)
	}
	if served, ok := servedRun(t, q, run.RunID); !ok || served.TicketURL != run.TicketURL {
		t.Fatalf("entry = %+v (found %v), want the ticket address %q", served, ok, run.TicketURL)
	}
	// The claim this test ended on leaves no reservation behind for the suite.
	if err := q.Release(ctx, run.RunID, queueAt.Add(4*time.Hour)); err != nil {
		t.Fatal(err)
	}
}

// servedRun is the entry the view serves for runID's claim.
func servedRun(t *testing.T, q *Queue, runID string) (Running, bool) {
	t.Helper()
	runs, err := q.Running(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, run := range runs {
		if run.RunID == runID {
			return run, true
		}
	}
	return Running{}, false
}
