package store

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
	"github.com/alvintoh/forge-wingman/internal/runner"
)

func TestClaimedRunsListsTheActionsRunOfEachOpenClaim(t *testing.T) {
	q, client := queue(t)
	id := fresh("minutes-claimed")
	resetLedger(t, client, 2)
	claimAt(t, q, client, id, dispatcher.StageBuild)
	const runURL = "https://github.com/octo/scratch/actions/runs/42"
	if err := q.RecordStageRunURL(context.Background(), dispatcher.Claim{
		RunID: id, Attempt: 0, Stage: dispatcher.StageBuild, ClaimedAt: sweepClaimedAt,
	}, runURL); err != nil {
		t.Fatal(err)
	}
	got, err := q.ClaimedRuns(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(got, func(r dispatcher.StageRun) bool { return r.RunID == id })
	if i < 0 {
		t.Fatalf("claimed runs = %+v, want %s", got, id)
	}
	if got[i].WorkflowRunURL != runURL || got[i].Repo != "octo/scratch" || got[i].Stage != dispatcher.StageBuild || got[i].Attempt != 0 {
		t.Fatalf("claimed run = %+v", got[i])
	}
}

func TestSettleWorkflowEndedRecordsTheStopAndFreesTheReservation(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	id := fresh("minutes-settle")
	resetLedger(t, client, 2)
	claimAt(t, q, client, id, dispatcher.StageBuild)
	const runURL = "https://github.com/octo/scratch/actions/runs/43"
	if err := q.RecordStageRunURL(ctx, dispatcher.Claim{
		RunID: id, Attempt: 0, Stage: dispatcher.StageBuild, ClaimedAt: sweepClaimedAt,
	}, runURL); err != nil {
		t.Fatal(err)
	}
	if err := q.RecordTicketState(ctx, id, "state-started"); err != nil {
		t.Fatal(err)
	}
	at := sweepClaimedAt.Add(time.Minute)
	if _, ok, err := q.SettleWorkflowEnded(ctx, dispatcher.StageRun{RunID: id, Attempt: 1, Stage: dispatcher.StageBuild, WorkflowRunURL: runURL}, runner.StopGitHubMinutes, "another attempt", at); err != nil || ok {
		t.Fatalf("settling another attempt = %v, %v, want the row left alone", ok, err)
	}
	ticketState, ok, err := q.SettleWorkflowEnded(ctx, dispatcher.StageRun{RunID: id, Stage: dispatcher.StageBuild, WorkflowRunURL: runURL}, runner.StopGitHubMinutes, "GitHub Actions minutes are used up", at)
	if err != nil || !ok {
		t.Fatalf("SettleWorkflowEnded = %v, %v, want settled", ok, err)
	}
	if ticketState != "state-started" {
		t.Fatalf("ticket state = %q, want the one before the claim", ticketState)
	}
	row := readRow(t, client, id)
	if row[stateField] != stateClaimed || str(row, outcomeField) != string(runner.OutcomeStopped) ||
		str(row, stopReasonField) != string(runner.StopGitHubMinutes) || str(row, stopDetailField) != "GitHub Actions minutes are used up" ||
		str(row, workflowRunURLField) != runURL || str(row, workflowRunStageField) != dispatcher.StageBuild {
		t.Fatalf("row = %v, want the minutes stop recorded", row)
	}
	if at2, _ := row[settledAtField].(time.Time); !at2.Equal(at) {
		t.Fatalf("settled_at = %v, want %v", row[settledAtField], at)
	}
	if _, exists := readLedgerDoc(t, client).Reservations[reservationKey(id, 0, dispatcher.StageBuild)]; exists {
		t.Fatal("the reservation was not freed")
	}
	if _, ok, err := q.SettleWorkflowEnded(ctx, dispatcher.StageRun{RunID: id, Stage: dispatcher.StageBuild, WorkflowRunURL: runURL}, runner.StopGitHubMinutes, "again", at); err != nil || ok {
		t.Fatalf("second settle = %v, %v, want the ended run left alone", ok, err)
	}
}

func TestMinutesStoppedRunsListsWaitingRunsAndSkipsMergedOrCancelled(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	id := fresh("minutes-stopped")
	resetLedger(t, client, 2)
	claimAt(t, q, client, id, dispatcher.StageBuild)
	const runURL = "https://github.com/octo/scratch/actions/runs/44"
	if err := q.RecordStageRunURL(ctx, dispatcher.Claim{RunID: id, Attempt: 0, Stage: dispatcher.StageBuild, ClaimedAt: sweepClaimedAt}, runURL); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := q.SettleWorkflowEnded(ctx, dispatcher.StageRun{RunID: id, Stage: dispatcher.StageBuild, WorkflowRunURL: runURL}, runner.StopGitHubMinutes, "minutes", queueAt); err != nil || !ok {
		t.Fatalf("settle = %v, %v", ok, err)
	}
	got, err := q.MinutesStoppedRuns(ctx)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(got, func(r dispatcher.StageRun) bool { return r.RunID == id })
	if i < 0 {
		t.Fatalf("stopped = %+v, want %s", got, id)
	}
	if got[i].WorkflowRunURL != runURL || got[i].Stage != dispatcher.StageBuild || got[i].Attempt != 0 {
		t.Fatalf("stopped run = %+v", got[i])
	}
	cancelled := fresh("minutes-cancelled")
	seedRow(t, client, cancelled, map[string]any{
		stateField: stateClaimed, stopReasonField: string(runner.StopGitHubMinutes), cancelledByOwnerAtField: queueAt,
	})
	got, err = q.MinutesStoppedRuns(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(got, func(r dispatcher.StageRun) bool { return r.RunID == cancelled }) {
		t.Fatalf("stopped = %+v, want a cancelled run left out", got)
	}
}

func TestResumeMinutesStoppedRebuildsAsTheNextAttemptWithItsNote(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	id := fresh("minutes-rebuild")
	resetLedger(t, client, 2)
	claimAt(t, q, client, id, dispatcher.StageBuild)
	if _, ok, err := q.SettleWorkflowEnded(ctx, dispatcher.StageRun{RunID: id, Stage: dispatcher.StageBuild, WorkflowRunURL: "https://github.com/octo/scratch/actions/runs/45"}, runner.StopGitHubMinutes, "minutes", queueAt); err != nil || !ok {
		t.Fatalf("settle = %v, %v", ok, err)
	}
	at := queueAt.Add(time.Hour)
	attempt, err := q.ResumeMinutesStopped(ctx, id, at, "", "the saved result was gone")
	if err != nil {
		t.Fatal(err)
	}
	if attempt != 1 {
		t.Fatalf("attempt = %d, want 1", attempt)
	}
	row := readRow(t, client, id)
	if row[stateField] != stateQueued || str(row, resumeNoteField) != "the saved result was gone" ||
		str(row, stopReasonField) != "" || str(row, outcomeField) != "" || str(row, resumeURLField) != "" {
		t.Fatalf("row = %v, want queued with the rebuild note and no stop", row)
	}
	if got := rowAttempt(row); got != 1 {
		t.Fatalf("row's attempt = %d, want 1", got)
	}
}

func TestResumeMinutesStoppedKeepsTheAttemptForARerunAndCarriesItToTheClaim(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	id := fresh("minutes-rerun")
	resetLedger(t, client, 2)
	claimAt(t, q, client, id, dispatcher.StageBuild)
	const runURL = "https://github.com/octo/scratch/actions/runs/46"
	if _, ok, err := q.SettleWorkflowEnded(ctx, dispatcher.StageRun{RunID: id, Stage: dispatcher.StageBuild, WorkflowRunURL: runURL}, runner.StopGitHubMinutes, "minutes", queueAt); err != nil || !ok {
		t.Fatalf("settle = %v, %v", ok, err)
	}
	attempt, err := q.ResumeMinutesStopped(ctx, id, queueAt.Add(time.Hour), runURL, "")
	if err != nil {
		t.Fatal(err)
	}
	if attempt != 0 {
		t.Fatalf("attempt = %d, want the same one", attempt)
	}
	row := readRow(t, client, id)
	if str(row, resumeURLField) != runURL || str(row, stopReasonField) != "" || row[stateField] != stateQueued {
		t.Fatalf("row = %v, want the rerun address pending its claim", row)
	}
	candidates, err := q.Candidates(ctx)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(candidates, func(c dispatcher.Candidate) bool { return c.RunID == id })
	if i < 0 || candidates[i].ResumeURL != runURL || candidates[i].Attempt != 0 {
		t.Fatalf("candidates = %+v, want %s carrying the rerun address on attempt 0", candidates, id)
	}
}

func TestRebuildClaimMovesTheClaimAndReservationToTheNextAttempt(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	id := fresh("minutes-rebuild-claim")
	resetLedger(t, client, 2)
	claimAt(t, q, client, id, dispatcher.StageBuild)
	at := sweepClaimedAt.Add(time.Minute)
	next, err := q.RebuildClaim(ctx, id, 0, "built again", at)
	if err != nil || next != 1 {
		t.Fatalf("RebuildClaim = %d, %v, want 1", next, err)
	}
	row := readRow(t, client, id)
	if rowAttempt(row) != 1 || str(row, resumeNoteField) != "built again" || row[stateField] != stateClaimed {
		t.Fatalf("row = %v, want claimed on attempt 1 with the note", row)
	}
	reservations := readLedgerDoc(t, client).Reservations
	if _, ok := reservations[reservationKey(id, 0, dispatcher.StageBuild)]; ok {
		t.Fatal("the old attempt's reservation was not dropped")
	}
	entry, ok := reservations[reservationKey(id, 1, dispatcher.StageBuild)]
	if !ok || entry.Attempt != 1 || entry.Stage != dispatcher.StageBuild || !entry.ClaimedAt.Equal(sweepClaimedAt) {
		t.Fatalf("reservation = %+v (held %v), want the claim moved to attempt 1", entry, ok)
	}
}
