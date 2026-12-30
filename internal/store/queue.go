package store

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/firestore"
	"cloud.google.com/go/firestore/apiv1/firestorepb"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
	"github.com/alvintoh/forge-wingman/internal/money"
	prov "github.com/alvintoh/forge-wingman/internal/providers"
	"github.com/alvintoh/forge-wingman/internal/runner"
)

const (
	// ledgerDocID is the settings/ledger document adr/0003 describes: the
	// in-flight reservation of every claimed-but-not-yet-settled run.
	ledgerDocID = "ledger"

	// The queue's own fields, kept beside the run record rather than inside it:
	// the runner rewrites the fields a Record names and leaves these alone, so a
	// claim cannot be dropped by the run that finalises the record.
	stateField     = "state"
	priorityField  = "linear_priority"
	repoField      = "repo"
	claimedAtField = "claimed_at"
	updatedAtField = "updated_at"
	// retriedAtField is when an operator returned a terminal run to the queue,
	// and attemptField how many times the ticket has been queued: the run's retry
	// history, kept beside the record a runner job rebuilds.
	retriedAtField = "retried_at"
	// abandonedReasonField and abandonedAtField record why and when the sweep
	// abandoned a claim; a requeue clears them. They sit apart from stop_reason
	// and outcome, which mark a run that reported back.
	abandonedReasonField = "abandoned_reason"
	abandonedAtField     = "abandoned_at"
	attemptField         = "attempt"
	// ticketStateField is the Linear state the ticket held before its claim: the
	// state a requeue or an abandon puts it back to. It sits outside the record,
	// which Finalize rebuilds whole.
	ticketStateField = "ticket_state"
	// queuedAtField is stamped at enqueue and requeue, the tie-break among runs
	// of one priority; an answered or released run keeps its position.
	queuedAtField = "queued_at"
	// startedAtField is Record's own start time, the oldest a legacy row's
	// queue position can be read from.
	startedAtField = "started_at"
	// waitingOnField names the condition that withheld a queued run at its
	// last claim attempt; a claim clears it.
	waitingOnField = "waiting_on"
	// deferralToldField is the deferral condition a run's ticket agent session
	// was last told it waits on, so a later poll does not tell it again. A
	// claim and every requeue clear it.
	deferralToldField = "deferral_told"
	// claimConcurrencyField is how many runs were in flight, this one
	// included, when the run was claimed.
	claimConcurrencyField = "claim_concurrency"
	blockedByField        = "blocked_by"
	blocksField           = "blocks"
	// planFilesField is the write set the run's plan stage recorded, outside
	// Record, read here to build a Candidate without a second query.
	planFilesField = "plan_files"
	// planBaseSHAField is the commit the plan was taken against, written by the
	// plan stage with planFilesField.
	planBaseSHAField = "plan_base_sha"
	// planSettledAtField, planSpendMicrosField and planSpendMinutesField are
	// the plan stage's own settlement: when it settled and what its reserved
	// estimate cost it, summed by the budget windows beside a run's own and
	// kept outside the record Finalize rebuilds whole.
	planSettledAtField    = "plan_settled_at"
	planSpendMicrosField  = "plan_spend_micros"
	planSpendsField       = "plan_spends"
	planSpendMinutesField = "plan_spend_minutes"

	// decisionModeField is how the run's plan decisions are settled, recorded
	// once per attempt, at its first claim.
	decisionModeField = "decision_mode"

	// decisionsField is the list of decisions a run has parked on, written
	// outside runner.Record so Finalize's whole-field rebuild cannot clobber it.
	// stateWaitingField is the pause that accompanies it.
	decisionsField = "decisions"
	// runURLField is the Actions run that recorded the row's outcome: the plan
	// stage's own run while the row waits, later superseded by Finalize.
	runURLField = "run_url"
	// ticketURLField is the ticket's Linear address, written at enqueue and by a
	// queued refresh. It sits outside the record, which Finalize rebuilds whole,
	// so a finalised or requeued run keeps the address it was queued with.
	ticketURLField = "ticket_url"
	// stopReasonField, stopDetailField and buildOutcomeField are Record's own
	// stop fields, written directly by StopWaiting since a parked run never
	// finalizes through a runner job.
	stopReasonField   = "stop_reason"
	stopDetailField   = "stop_detail"
	buildOutcomeField = "build_outcome"

	// workflowRunURLField and workflowRunStageField are the Actions run and
	// stage that ended without recording an outcome, kept for a later resume.
	workflowRunURLField   = "workflow_run_url"
	workflowRunStageField = "workflow_run_stage"
	// resumeURLField is the Actions run whose failed jobs the next claim
	// continues instead of dispatching fresh, cleared when that claim books.
	resumeURLField = "resume_url"
	// resumeNoteField is Record's own rebuild note, outside the record's other
	// fields so the dispatcher can write it before the next attempt builds.
	resumeNoteField = "resume_note"

	// transientField is Record's own transient-fault class, which the runner
	// records from the failing step's log and a requeue clears: a run between
	// attempts carries none.
	transientField = "transient"
	// transientRequeuesField is the automatic requeues a run has already had,
	// each recording the class it was made for and when. It sits outside the
	// record because Finalize rebuilds the record whole, and clearing it on a
	// requeue would lose the count the limit is read from.
	transientRequeuesField = "transient_requeues"

	// sizeField and privateField are Record's own fields (runner.Record),
	// read here to build a Candidate without a second query. modelLabelsField is
	// read for the build model a ticket named, which selects its per-model cap.
	sizeField        = "size"
	privateField     = "private"
	modelLabelsField = "model_labels"
	// chosenModelField is the build model a claim gave a run whose ticket named
	// none, beside the build label it wrote, so a retry that refreshes the
	// ticket's labels keeps it.
	chosenModelField = "chosen_build_model"
	// modelReasonField is why the run builds on the model it does, and
	// ratesVersionField the version of the rate cards a chosen model was ranked
	// by. Both sit outside the record, beside the chosen model.
	modelReasonField  = "build_model_reason"
	ratesVersionField = "build_model_rates_version"
	verdictField      = "provider_verdict"
	ticketIDField     = "ticket_id"
	outcomeField      = "outcome"
	// ticketBodyField, sizedByField and frontEndField are Record's own ticket fields.
	ticketBodyField = "ticket_body"
	sizedByField    = "sized_by"
	frontEndField   = "front_end"
	// ticketChangedAtField and ticketChangedBodyField are the ticket change a
	// poll records on an in-flight run whose Linear description no longer
	// matches the copy it was claimed with. They sit outside the record, which
	// Finalize rebuilds whole.
	ticketChangedAtField   = "ticket_changed_at"
	ticketChangedBodyField = "ticket_changed_body"
	// planField is Record's own, written with the claim.
	planField = "plan"
	// settledAtField, settledProviderCostField and settledRunnerMinutesField
	// are Record's own settlement fields, written once by runner.Finalize and
	// summed here for FR-22's window checks.
	settledAtField            = "settled_at"
	settledProviderCostField  = "settled_provider_cost_micros"
	settledRunnerMinutesField = "settled_runner_minutes"
	// priorSettledCostField and priorSettledMinutesField are what the run's
	// earlier attempts settled, which the next record adds to its own.
	priorSettledCostField    = "prior_settled_provider_cost_micros"
	priorSettledMinutesField = "prior_settled_runner_minutes"
	// candidateScanLimit bounds how many queued runs one Candidates call
	// considers, so a long backlog of deferred tickets costs one bounded scan
	// rather than an unbounded one.
	candidateScanLimit = 25
)

// The states a run holds. A run leaves queued once, and comes back to it when
// the dispatch that claimed it never reached GitHub. A run whose plan stage
// has settled waits in planned for its build to claim; a build-stage claim
// that never reached GitHub returns it there, its plan still standing.
const (
	stateQueued  = "queued"
	statePlanned = "planned"
	stateClaimed = "claimed"
	// stateWaiting is a run parked on an owner decision: it holds no runner
	// and no reservation, and Candidates never lists it.
	stateWaiting = "waiting"
	// stateStopped is a wait that ended unanswered: the run is finished, and
	// nothing lists it as waiting, so a stop cannot hold a slot in the scan
	// that finds the runs still owed a question.
	stateStopped = "stopped"
	// stateAbandoned is a claim whose run never reported back within its
	// window: it holds no reservation, and only an operator's requeue returns it.
	stateAbandoned = "abandoned"
	// stateWithdrawn is a run whose ticket closed or was no longer delegated to
	// the runner while it waited for a claim: it never ran, holds no
	// reservation, and only an operator's requeue or a later delegation returns
	// it.
	stateWithdrawn = "withdrawn"
)

// candidateStates are the states a poll may claim from.
var candidateStates = []string{stateQueued, statePlanned}

// planKeySuffix keys a plan-stage reservation beside the run's own in the
// ledger: the two stages book separate reservations, settled at separate
// times, and the build-stage claim must find the run's own key free.
const planKeySuffix = "#plan"

// attemptKeyMarker joins a run id and its claim's attempt in a ledger key.
const attemptKeyMarker = "#a"

// stageRunURLField is the ledger entry field holding the Actions run a claim's
// dispatch started, which the running view links the stage by.
const stageRunURLField = "stage_run_url"

// reservationKey is the ledger key of runID's claim at attempt: every claim
// books under it, so one attempt's settle never reaches another's entry.
func reservationKey(runID string, attempt int, stage string) string {
	return stageKey(runID+attemptKeyMarker+strconv.Itoa(attempt), stage)
}

// reservationRunID is the run a ledger key belongs to, whether it is attempt-keyed or legacy.
func reservationRunID(key string) string {
	runID, _ := strings.CutSuffix(key, planKeySuffix)
	runID, _, _ = strings.Cut(runID, attemptKeyMarker)
	return runID
}

// legacyReservationKey is the key a claim booked under before attempts were
// part of it. It is read only to settle those claims and can go once the runs
// in flight at that deploy have drained.
func legacyReservationKey(runID, stage string) string {
	return stageKey(runID, stage)
}

// stageKey places a plan-stage claim's key beside the build's.
func stageKey(base, stage string) string {
	if stage == dispatcher.StagePlan {
		return base + planKeySuffix
	}
	return base
}

// rowAttempt is the attempt a run row is on: how many times it has been requeued.
func rowAttempt(row map[string]any) int {
	n, _ := row[attemptField].(int64)
	return int(n)
}

// transientRequeues is the automatic requeues a run has already had, in order,
// each recording the class it was made for and when.
func transientRequeues(row map[string]any) []any {
	list, _ := row[transientRequeuesField].([]any)
	return list
}

// Queue admits runs to the store's queue and claims them off it.
type Queue struct {
	client *firestore.Client
	logger *slog.Logger
}

// NewQueue returns a Queue backed by client, logging to the default logger.
func NewQueue(client *firestore.Client) *Queue {
	return &Queue{client: client, logger: slog.Default()}
}

// WithLogger returns a Queue over the same client that logs to logger.
func (q *Queue) WithLogger(logger *slog.Logger) *Queue {
	return &Queue{client: q.client, logger: logger}
}

// Exists reports whether a run record already exists for runID, and whether
// that run was withdrawn.
func (q *Queue) Exists(ctx context.Context, runID string) (exists, withdrawn bool, err error) {
	snap, err := q.client.Collection(runsCollection).Doc(runID).Get(ctx)
	if status.Code(err) == codes.NotFound {
		return false, false, nil
	}
	if err != nil {
		return false, false, fmt.Errorf("checking whether run %s exists: %w", runID, err)
	}
	return true, str(snap.Data(), stateField) == stateWithdrawn, nil
}

// Enqueue writes the run record for a delegated ticket, queued, with the
// ticket's Linear address beside it, and clears any refusal an earlier poll
// recorded against the same ticket. It fails with dispatcher.ErrAlreadyQueued
// when the record exists, so neither a repeated poll nor the webhook's own row
// can start a second run of one ticket.
func (q *Queue) Enqueue(ctx context.Context, run dispatcher.Queued) error {
	rec := runner.NewRecord(run.RunID, run.Ticket, run.At)
	rec.Private = run.Private
	rec.ModelLabels = run.Models
	rec.UpdatedAt = run.At
	data := fields(rec)
	delete(data, decisionModeField)
	data[stateField] = stateQueued
	data[priorityField] = run.Priority
	data[queuedAtField] = run.At
	data[repoField] = run.Repo
	if run.TicketURL != "" {
		data[ticketURLField] = run.TicketURL
	}
	if len(run.BlockedBy) > 0 {
		data[blockedByField] = run.BlockedBy
	}
	if len(run.Blocks) > 0 {
		data[blocksField] = run.Blocks
	}
	rejected := q.rejected(run.RunID)
	err := q.client.RunTransaction(ctx, func(ctx context.Context, tx *firestore.Transaction) error {
		// Read before writing: a transaction may not read after it writes, and
		// a ticket refused by no earlier poll is not an error to report.
		if _, err := tx.Get(rejected); err != nil && status.Code(err) != codes.NotFound {
			return err
		}
		if err := tx.Create(q.client.Collection(runsCollection).Doc(run.RunID), data); err != nil {
			return err
		}
		if err := tx.Delete(rejected); err != nil && status.Code(err) != codes.NotFound {
			return err
		}
		return nil
	})
	if status.Code(err) == codes.AlreadyExists {
		return fmt.Errorf("queuing run %s: %w", run.RunID, dispatcher.ErrAlreadyQueued)
	}
	if err != nil {
		return fmt.Errorf("queuing run %s: %w", run.RunID, err)
	}
	return nil
}

// RecordTicketState records the Linear state the run's ticket held before its
// claim, which a requeue or an abandon restores it to. It is written beside the
// run record, so the runner's own Finalize cannot drop it, and it is overwritten
// by the next claim that moves the ticket.
func (q *Queue) RecordTicketState(ctx context.Context, runID, stateID string) error {
	rowRef := q.client.Collection(runsCollection).Doc(runID)
	if _, err := rowRef.Update(ctx, []firestore.Update{{Path: ticketStateField, Value: stateID}}); err != nil {
		return fmt.Errorf("recording the state run %s claimed its ticket in: %w", runID, err)
	}
	return nil
}

// UpdateQueuedPriority sets the priority rank of a queued or planned run — the
// states Candidates orders by it — reporting whether the run holds that rank
// afterwards. A run already at that rank is not written. A run in any other
// state keeps the rank it was claimed under, and a missing run reports false.
func (q *Queue) UpdateQueuedPriority(ctx context.Context, runID string, rank int) (bool, error) {
	rowRef := q.client.Collection(runsCollection).Doc(runID)
	var applied, changed bool
	var from int64
	err := q.client.RunTransaction(ctx, func(ctx context.Context, tx *firestore.Transaction) error {
		applied, changed = false, false
		snap, err := tx.Get(rowRef)
		if status.Code(err) == codes.NotFound {
			return nil
		}
		if err != nil {
			return err
		}
		if !slices.Contains(candidateStates, str(snap.Data(), stateField)) {
			return nil
		}
		applied = true
		stored, ok := snap.Data()[priorityField].(int64)
		if ok && stored == int64(rank) {
			return nil
		}
		changed, from = true, stored
		return tx.Update(rowRef, []firestore.Update{{Path: priorityField, Value: rank}})
	})
	if err != nil {
		return false, fmt.Errorf("updating the priority of run %s: %w", runID, err)
	}
	if changed {
		q.logger.InfoContext(ctx, "queuedPriorityChanged", "run", runID, "from", from, "to", rank)
	}
	return applied, nil
}

// RefreshQueuedTicket sets a queued run's ticket title, body, size, sizing
// source, front-end flag, Linear address and blocker lists to run's, returning
// the names of the fields it changed. A run that is not queued, already holds a
// plan, or does not exist is left untouched, and a run already equal is not
// written.
//
// An emptied blocker list deletes its field, as Enqueue writes one only when
// non-empty. The repository, visibility and model labels are not refreshed.
func (q *Queue) RefreshQueuedTicket(ctx context.Context, run dispatcher.Queued) ([]string, error) {
	rowRef := q.client.Collection(runsCollection).Doc(run.RunID)
	var changed []string
	err := q.client.RunTransaction(ctx, func(ctx context.Context, tx *firestore.Transaction) error {
		changed = nil
		snap, err := tx.Get(rowRef)
		if status.Code(err) == codes.NotFound {
			return nil
		}
		if err != nil {
			return err
		}
		row := snap.Data()
		if str(row, stateField) != stateQueued || len(stringList(row, planFilesField)) > 0 {
			return nil
		}
		var updates []firestore.Update
		set := func(field string, same bool, value any) {
			if !same {
				changed = append(changed, field)
				updates = append(updates, firestore.Update{Path: field, Value: value})
			}
		}
		setList := func(field string, want []string) {
			var value any = want
			if len(want) == 0 {
				value = firestore.Delete
			}
			set(field, sameMembers(stringList(row, field), want), value)
		}
		frontEnd, _ := row[frontEndField].(bool)
		set(ticketTitleField, str(row, ticketTitleField) == run.Ticket.Title, run.Ticket.Title)
		set(ticketBodyField, str(row, ticketBodyField) == run.Ticket.Body, run.Ticket.Body)
		set(sizeField, str(row, sizeField) == run.Ticket.Size, run.Ticket.Size)
		set(sizedByField, str(row, sizedByField) == run.Ticket.SizedBy, run.Ticket.SizedBy)
		set(frontEndField, frontEnd == run.Ticket.FrontEnd, run.Ticket.FrontEnd)
		// An emptied address deletes its field, as Enqueue writes one only when
		// non-empty.
		address := any(run.TicketURL)
		if run.TicketURL == "" {
			address = firestore.Delete
		}
		set(ticketURLField, str(row, ticketURLField) == run.TicketURL, address)
		setList(blockedByField, run.BlockedBy)
		setList(blocksField, run.Blocks)
		// The queued copy is current after a refresh, so a change an earlier
		// attempt recorded no longer differs from it.
		if !ticketChangedAt(row).IsZero() {
			updates = append(updates,
				firestore.Update{Path: ticketChangedAtField, Value: firestore.Delete},
				firestore.Update{Path: ticketChangedBodyField, Value: firestore.Delete})
		}
		if len(updates) == 0 {
			return nil
		}
		return tx.Update(rowRef, updates)
	})
	if err != nil {
		return nil, fmt.Errorf("refreshing the ticket of run %s: %w", run.RunID, err)
	}
	if len(changed) > 0 {
		q.logger.InfoContext(ctx, "queuedTicketRefreshed", "run", run.RunID, "fields", strings.Join(changed, ","))
	}
	return changed, nil
}

// sameMembers reports whether a and b hold the same strings in any order, so a
// relation list Linear returns in another order is not a change.
func sameMembers(a, b []string) bool {
	return slices.Equal(slices.Sorted(slices.Values(a)), slices.Sorted(slices.Values(b)))
}

// BackfillResult is what BackfillQueuedAt did: the rows it stamped, or with
// dryRun would stamp, and the rows it left alone because they changed under it
// or carry no time to stamp from.
type BackfillResult struct {
	Stamped int
	Skipped int
}

// BackfillQueuedAt stamps queued_at on every queued or planned row that lacks
// it, from the row's started_at and else its updated_at, so rows written before
// the field existed keep their relative order. Each row is re-read in its own
// transaction and written only while it is still queued or planned and still
// unstamped, so it cannot overwrite a concurrent Enqueue or requeue. A second
// run stamps nothing; with dryRun it writes nothing.
func (q *Queue) BackfillQueuedAt(ctx context.Context, dryRun bool) (BackfillResult, error) {
	var res BackfillResult
	refs, err := q.unstampedRefs(ctx)
	if err != nil {
		return res, err
	}
	for _, ref := range refs {
		stamped, err := q.stampQueuedAt(ctx, ref, dryRun)
		if err != nil {
			return res, err
		}
		if stamped {
			res.Stamped++
		} else {
			res.Skipped++
		}
	}
	return res, nil
}

// stampQueuedAt stamps one row, reporting whether it did: the row is re-read, so
// a row that was stamped, claimed or settled since it was listed is left alone.
func (q *Queue) stampQueuedAt(ctx context.Context, ref *firestore.DocumentRef, dryRun bool) (bool, error) {
	stamped := false
	err := q.client.RunTransaction(ctx, func(ctx context.Context, tx *firestore.Transaction) error {
		stamped = false
		snap, err := tx.Get(ref)
		if status.Code(err) == codes.NotFound {
			return nil
		}
		if err != nil {
			return err
		}
		row := snap.Data()
		at, ok := queuedAtSource(row)
		if _, has := row[queuedAtField]; has || !ok || !slices.Contains(candidateStates, str(row, stateField)) {
			return nil
		}
		stamped = true
		if dryRun {
			return nil
		}
		return tx.Update(ref, []firestore.Update{{Path: queuedAtField, Value: at}})
	})
	if err != nil {
		return false, fmt.Errorf("stamping queued_at on run %s: %w", ref.ID, err)
	}
	return stamped, nil
}

// unstampedRefs lists the queued and planned rows with no queued_at.
func (q *Queue) unstampedRefs(ctx context.Context) ([]*firestore.DocumentRef, error) {
	iter := q.client.Collection(runsCollection).
		Where(stateField, "in", candidateStates).Documents(ctx)
	defer iter.Stop()
	var refs []*firestore.DocumentRef
	for {
		snap, err := iter.Next()
		if errors.Is(err, iterator.Done) {
			return refs, nil
		}
		if err != nil {
			return nil, fmt.Errorf("listing queued runs: %w", err)
		}
		if _, has := snap.Data()[queuedAtField]; !has {
			refs = append(refs, snap.Ref)
		}
	}
}

// queuedAtSource is the time a row without queued_at is stamped with: when its
// run started, else when its row last changed.
func queuedAtSource(row map[string]any) (time.Time, bool) {
	for _, field := range []string{startedAtField, updatedAtField} {
		if at, ok := row[field].(time.Time); ok && !at.IsZero() {
			return at, true
		}
	}
	return time.Time{}, false
}

// Candidates lists runs a poll may claim in Linear priority order, oldest
// queued first within a priority, for admission to walk (adr/0003): the queued,
// and with them the planned — a run whose plan stage has settled, waiting for
// its build to be claimed. Bounded by candidateScanLimit, so a long backlog of
// deferred tickets costs one scan rather than an unbounded one.
//
// Firestore drops a document missing an ordered field from the query, so a row
// with no priority or no queued_at is never listed; warnUnlisted logs them.
func (q *Queue) Candidates(ctx context.Context) ([]dispatcher.Candidate, error) {
	q.warnUnlisted(ctx)
	iter := q.client.Collection(runsCollection).
		Where(stateField, "in", candidateStates).
		OrderBy(priorityField, firestore.Asc).
		OrderBy(queuedAtField, firestore.Asc).
		Limit(candidateScanLimit).Documents(ctx)
	defer iter.Stop()
	var out []dispatcher.Candidate
	for {
		snap, err := iter.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("listing queued runs: %w", err)
		}
		data := snap.Data()
		repo, _ := data[repoField].(string)
		size, _ := data[sizeField].(string)
		// A record from before this field existed has no privateField at
		// all — default that to true (private), the safe direction: it
		// counts the run's runner minutes toward NFR-1's ceiling rather than
		// silently zeroing them for a target that may in fact be private.
		private := true
		if v, ok := data[privateField]; ok {
			private, _ = v.(bool)
		}
		priority, _ := data[priorityField].(int64)
		var stage string
		if state, _ := data[stateField].(string); state == statePlanned {
			stage = dispatcher.StageBuild
		}
		named := modelLabelsOf(data)
		cand := dispatcher.Candidate{
			RunID: snap.Ref.ID, Repo: repo, Size: size, Private: private, Priority: int(priority),
			Model:        buildModel(data),
			ReviewModel:  named.Review,
			PlanModels:   named.Plan,
			ModelsNamed:  named.Build != "" || named.Review != "" || len(named.Plan) > 0,
			Stage:        stage,
			PlanFiles:    stringList(data, planFilesField),
			Plan:         str(data, planField),
			Attempt:      rowAttempt(data),
			Held:         heldOn(data),
			DeferralTold: str(data, deferralToldField),
			ResumeURL:    str(data, resumeURLField),
		}
		if n, _ := data[supersededPRField].(int64); n > 0 {
			cand.SupersededPR = int(n)
		}
		out = append(out, cand)
	}
	return out, nil
}

// warnUnlisted logs once when more queued or planned rows exist than the
// ordered query can list. A failed count is logged and left at that: a
// diagnostic must not stop the poll.
func (q *Queue) warnUnlisted(ctx context.Context) {
	queued, listed, err := q.countUnlisted(ctx)
	if err != nil {
		q.logger.WarnContext(ctx, "queuedRowCountFailed", "err", err)
		return
	}
	if queued != listed {
		q.logger.WarnContext(ctx, "queuedRowsNotListed", "queued", queued, "listed", listed)
	}
}

// countUnlisted counts the queued and planned rows, and those among them the
// ordered query lists.
func (q *Queue) countUnlisted(ctx context.Context) (queued, listed int64, err error) {
	rows := q.client.Collection(runsCollection).Where(stateField, "in", candidateStates)
	if queued, err = countRows(ctx, rows); err != nil {
		return 0, 0, err
	}
	listed, err = countRows(ctx, rows.OrderBy(priorityField, firestore.Asc).OrderBy(queuedAtField, firestore.Asc))
	return queued, listed, err
}

// countRows counts the rows query matches without reading them.
func countRows(ctx context.Context, query firestore.Query) (int64, error) {
	res, err := query.NewAggregationQuery().WithCount("n").Get(ctx)
	if err != nil {
		return 0, err
	}
	n, ok := res["n"].(*firestorepb.Value)
	if !ok {
		return 0, fmt.Errorf("count result is %T, not a value", res["n"])
	}
	return n.GetIntegerValue(), nil
}

// Planned lists every run whose plan stage has recorded a write set and whose
// own run has not been recorded yet: the rows in state planned or claimed that
// carry plan_files and no settled_at. A two-stage run waits in planned between
// its plan stage and its build — a window no ledger reservation covers, since
// settling the plan drops it — so a pull request asking what it could collide
// with reads the rows rather than the ledger.
//
// This scans every run row in either state, the way Candidates scans the queued
// ones, and filters in Go: accepted at this project's personal-scale volume,
// same as the settled-cost scans.
func (q *Queue) Planned(ctx context.Context) ([]dispatcher.InFlight, error) {
	iter := q.client.Collection(runsCollection).
		Where(stateField, "in", []string{statePlanned, stateClaimed}).
		Documents(ctx)
	defer iter.Stop()
	var out []dispatcher.InFlight
	for {
		snap, err := iter.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("listing planned runs: %w", err)
		}
		data := snap.Data()
		files := stringList(data, planFilesField)
		if len(files) == 0 || settled(data) {
			continue
		}
		out = append(out, dispatcher.InFlight{
			Ticket: str(data, ticketIDField), Repo: str(data, repoField), Size: str(data, sizeField),
			Files: files,
		})
	}
	return out, nil
}

// settled reports whether row's run has been recorded, which only the record job
// writes. The field is written either way, so a zero time is what an unrecorded
// run holds.
func settled(row map[string]any) bool {
	at, ok := row[settledAtField].(time.Time)
	return ok && !at.IsZero()
}

// stringList is row's field as a string list, empty when it holds none.
func stringList(row map[string]any, field string) []string {
	var out []string
	list, _ := row[field].([]any)
	for _, v := range list {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// str is row's field as a string, empty when it holds none.
func str(row map[string]any, field string) string {
	v, _ := row[field].(string)
	return v
}

// buildModel is the build model a queued run's ticket named, empty when it named
// none and the run's own default applies.
func buildModel(row map[string]any) string {
	labels, _ := row[modelLabelsField].(map[string]any)
	model, _ := labels["build"].(string)
	return model
}

// modelLabelsOf is the model labels row's ticket named, zero when it named none.
func modelLabelsOf(row map[string]any) runner.ModelLabels {
	labels, _ := row[modelLabelsField].(map[string]any)
	return runner.ModelLabels{Build: str(labels, "build"), Review: str(labels, "review"), Plan: stringList(labels, "plan")}
}

// ledgerDoc is the settings/ledger document's own shape (adr/0003): the
// reservation every claimed-but-not-yet-settled run holds, keyed by run id and
// attempt, the owner's concurrency limit N admission claims under, and the N
// the concurrency rule recommends beside it. A ledger written before N existed
// reads as 1.
type ledgerDoc struct {
	Reservations map[string]reservationEntry `firestore:"reservations"`
	// N is the owner's N as the dispatcher last adopted it (AdoptRunsAtOnce).
	N          int `firestore:"n"`
	StableRuns int `firestore:"stable_runs"`
	// Recommended and RecommendBasis are the rule's recommendation at N; zero
	// and empty while nothing has been observed at N.
	Recommended    int    `firestore:"recommended_n"`
	RecommendBasis string `firestore:"recommend_basis"`
	// PlatformCap is the configured cap N may not pass, as the last claim saw it.
	PlatformCap int `firestore:"platform_cap"`
	// ChangedAfter is the latest claim time among the runs in flight when N last
	// moved; a run claimed no later than this ran under the old N.
	ChangedAfter time.Time `firestore:"changed_after"`
	// TuneStableRuns, TuneRiseWithin and TuneHalveBeyond are the rule's numbers as
	// the last claim saw them, for the runner's Settle to apply.
	TuneStableRuns  int     `firestore:"tune_stable_runs"`
	TuneRiseWithin  float64 `firestore:"tune_rise_within"`
	TuneHalveBeyond float64 `firestore:"tune_halve_beyond"`
}

// reservedSpend is one dispatcher.ModelSpend as the ledger stores it.
type reservedSpend struct {
	Models []string     `firestore:"models"`
	Cost   money.Micros `firestore:"cost_micros"`
}

// reservedSpends is spends as the ledger stores them.
func reservedSpends(spends []dispatcher.ModelSpend) []reservedSpend {
	out := make([]reservedSpend, 0, len(spends))
	for _, s := range spends {
		out = append(out, reservedSpend(s))
	}
	return out
}

type reservationEntry struct {
	ProviderCostMicros money.Micros `firestore:"provider_cost_micros"`
	RunnerMinutes      int64        `firestore:"runner_minutes"`
	// Spends is ProviderCostMicros by the models the claim will run; empty on an
	// entry written before they were recorded.
	Spends    []reservedSpend `firestore:"spends"`
	TicketID  string          `firestore:"ticket_id"`
	Repo      string          `firestore:"repo"`
	Size      string          `firestore:"size"`
	ClaimedAt time.Time       `firestore:"claimed_at"`
	Attempt   int             `firestore:"attempt"`
	// Stage is the stage this reserve claimed — plan or build; empty for a
	// single-stage claim, which plans and builds in one job.
	Stage string `firestore:"stage"`
	// Files is the write set this reserve may touch — a build-stage claim's
	// plan — and empty for a plan-stage or single-stage one.
	Files []string `firestore:"files"`
	// StageRunURL is the Actions run this claim's dispatch started, recorded
	// once the dispatch is answered with its address; empty until then and for a
	// reply that carried none.
	StageRunURL string `firestore:"stage_run_url"`
	// StageRunState is what the dispatcher last recorded of the Actions run:
	// "ended" once GitHub reported it completed, empty when unknown or running.
	StageRunState string `firestore:"stage_run_state"`
}

// inFlight lists the runs the ledger holds a reservation for, with the stage
// and write set each reservation carries.
func inFlight(doc ledgerDoc) []dispatcher.InFlight {
	out := make([]dispatcher.InFlight, 0, len(doc.Reservations))
	for _, r := range doc.Reservations {
		out = append(out, dispatcher.InFlight{
			Ticket: r.TicketID, Repo: r.Repo, Size: r.Size, Stage: r.Stage, Files: r.Files,
		})
	}
	return out
}

// RepoLoad is what one repository holds in the queue: the runs the ledger
// reserves for it, and the tickets queued and not yet claimed.
type RepoLoad struct {
	InFlight int
	Held     int
}

// inFlightByRepo counts doc's reservations per lower-cased repository.
func inFlightByRepo(doc ledgerDoc) map[string]int {
	counts := map[string]int{}
	for _, run := range inFlight(doc) {
		counts[strings.ToLower(run.Repo)]++
	}
	return counts
}

// ledgerOutsideTx reads the ledger, which is empty before the first claim.
func (q *Queue) ledgerOutsideTx(ctx context.Context) (ledgerDoc, error) {
	var ledger ledgerDoc
	switch snap, err := q.ledgerRef().Get(ctx); {
	case status.Code(err) == codes.NotFound:
	case err != nil:
		return ledgerDoc{}, fmt.Errorf("reading the ledger: %w", err)
	default:
		if err := snap.DataTo(&ledger); err != nil {
			return ledgerDoc{}, fmt.Errorf("decoding the ledger: %w", err)
		}
	}
	return ledger, nil
}

// Running is one run in flight: a run the ledger holds a reservation for, which
// the dispatcher has claimed and not yet settled.
type Running struct {
	Ticket string
	Repo   string
	// RunID and Attempt are the run row and claim attempt the reservation books.
	RunID   string
	Attempt int
	// Stage is the stage the reservation was claimed for — plan, build, or
	// empty for a single-stage claim, which plans and builds in one job.
	Stage     string
	ClaimedAt time.Time
	// Title is the ticket's title the run row holds, empty when the row holds none.
	Title string
	// TicketURL is the ticket's Linear address the run row holds, empty when the
	// row holds none.
	TicketURL string
	// StageRunURL is the Actions run this claim's dispatch started, empty until
	// that dispatch is answered with its address.
	StageRunURL string
	// RemoveState is the owner's removal request as the row holds it: empty, or
	// requested, stopping or failed.
	RemoveState string
	// RemoveRequestedAt and RemoveActedAt are when the owner asked and when the
	// dispatcher first acted on it, zero before each.
	RemoveRequestedAt time.Time
	RemoveActedAt     time.Time
	// StageEnded is true when the dispatcher or the run's record says the stage
	// has already ended.
	StageEnded bool
}

// Running reads the runs in flight: one entry per reservation, with the title
// and Linear address its run row records. The entries come in no particular
// order, so a view that draws them sorts them itself. A reservation whose row
// is gone, or whose row records no title or address, serves an empty one rather
// than failing the read.
func (q *Queue) Running(ctx context.Context) ([]Running, error) {
	ledger, err := q.ledgerOutsideTx(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Running, 0, len(ledger.Reservations))
	if len(ledger.Reservations) == 0 {
		return out, nil
	}
	refs := make([]*firestore.DocumentRef, 0, len(ledger.Reservations))
	for key := range ledger.Reservations {
		refs = append(refs, q.client.Collection(runsCollection).Doc(reservationRunID(key)))
	}
	snaps, err := q.client.GetAll(ctx, refs)
	if err != nil {
		return nil, fmt.Errorf("reading the runs in flight: %w", err)
	}
	type rowView struct {
		title       string
		url         string
		removeState string
		requestedAt time.Time
		actedAt     time.Time
		ended       bool
	}
	views := make(map[string]rowView, len(snaps))
	for _, snap := range snaps {
		data := snap.Data()
		requestedAt, _ := data[removeRequestedAtField].(time.Time)
		actedAt, _ := data[removeActedAtField].(time.Time)
		views[snap.Ref.ID] = rowView{
			title:       str(data, ticketTitleField),
			url:         str(data, ticketURLField),
			removeState: str(data, removeStateField),
			requestedAt: requestedAt,
			actedAt:     actedAt,
			ended:       hasEnded(data),
		}
	}
	for key, r := range ledger.Reservations {
		runID := reservationRunID(key)
		view := views[runID]
		out = append(out, Running{
			Ticket: r.TicketID, Repo: r.Repo, RunID: runID, Attempt: r.Attempt, Stage: r.Stage,
			ClaimedAt: r.ClaimedAt, Title: view.title, TicketURL: view.url, StageRunURL: r.StageRunURL,
			RemoveState: view.removeState, RemoveRequestedAt: view.requestedAt, RemoveActedAt: view.actedAt,
			StageEnded: view.ended || r.StageRunState == "ended",
		})
	}
	return out, nil
}

// RecordStageRunURL records on the reservation the claim booked the Actions run
// its dispatch started. The entry the write lands on is the claim's own — its
// run, attempt, stage and claim time — so an address is never served for a claim
// other than the one that produced it: a previous claim's address is gone when
// the next claim books the same key, and a reply that arrives after the claim
// was released and re-booked finds a claim time that does not match and writes
// nothing. A claim settled or released since the dispatch leaves no entry, which
// is no error.
func (q *Queue) RecordStageRunURL(ctx context.Context, c dispatcher.Claim, url string) error {
	key := reservationKey(c.RunID, c.Attempt, c.Stage)
	ledgerRef := q.ledgerRef()
	err := q.client.RunTransaction(ctx, func(ctx context.Context, tx *firestore.Transaction) error {
		ledger, err := q.readLedger(tx, ledgerRef)
		if err != nil {
			return err
		}
		entry, has := ledger.Reservations[key]
		if !has {
			return nil
		}
		if !claimTimeMatches(entry.ClaimedAt, c.ClaimedAt) {
			return nil
		}
		return tx.Update(ledgerRef, []firestore.Update{
			{FieldPath: firestore.FieldPath{"reservations", key, stageRunURLField}, Value: url},
		})
	})
	if err != nil {
		return fmt.Errorf("recording the Actions run of claim %s: %w", key, err)
	}
	return nil
}

// claimTimeMatches reports whether a and b name the same claim time at the
// microsecond precision a stored one keeps: Firestore truncates a timestamp, so
// the claim time read back from an entry is a shortened form of the one the
// claim carries.
func claimTimeMatches(a, b time.Time) bool {
	return a.Truncate(time.Microsecond).Equal(b.Truncate(time.Microsecond))
}

// RepoLoads reads each repository's load, keyed by lower-cased repository. A
// planned row is not Held: its plan stage has settled and its build still claims
// while the project is paused.
func (q *Queue) RepoLoads(ctx context.Context) (map[string]RepoLoad, error) {
	loads := map[string]RepoLoad{}
	ledger, err := q.ledgerOutsideTx(ctx)
	if err != nil {
		return nil, err
	}
	for repo, n := range inFlightByRepo(ledger) {
		loads[repo] = RepoLoad{InFlight: n}
	}
	iter := q.client.Collection(runsCollection).Where(stateField, "==", stateQueued).Select(repoField).Documents(ctx)
	defer iter.Stop()
	for {
		snap, err := iter.Next()
		if errors.Is(err, iterator.Done) {
			return loads, nil
		}
		if err != nil {
			return nil, fmt.Errorf("listing queued runs: %w", err)
		}
		repo := strings.ToLower(str(snap.Data(), repoField))
		load := loads[repo]
		load.Held++
		loads[repo] = load
	}
}

// LastActivity is when repository's most recently updated run row was updated,
// zero when it has none.
func (q *Queue) LastActivity(ctx context.Context, repository string) (time.Time, error) {
	iter := q.client.Collection(runsCollection).Where(repoField, "==", repository).
		OrderBy(updatedAtField, firestore.Desc).Limit(1).Select(updatedAtField).Documents(ctx)
	defer iter.Stop()
	snap, err := iter.Next()
	if errors.Is(err, iterator.Done) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("reading the last activity of %s: %w", repository, err)
	}
	at, _ := snap.Data()[updatedAtField].(time.Time)
	return at, nil
}

// TicketRuns reads where each named ticket's run stands; a ticket with no run
// row is absent from the result.
func (q *Queue) TicketRuns(ctx context.Context, tickets []string) (map[string]dispatcher.TicketRun, error) {
	refs := make([]*firestore.DocumentRef, 0, len(tickets))
	for _, id := range tickets {
		refs = append(refs, q.client.Collection(runsCollection).Doc(id))
	}
	snaps, err := q.client.GetAll(ctx, refs)
	if err != nil {
		return nil, fmt.Errorf("reading the run rows: %w", err)
	}
	ledger, err := q.ledgerOutsideTx(ctx)
	if err != nil {
		return nil, err
	}
	stages := map[string]string{}
	for _, run := range inFlight(ledger) {
		stages[run.Ticket] = dispatcher.PhaseStage(run.Stage)
	}
	runs := make(map[string]dispatcher.TicketRun, len(snaps))
	for _, snap := range snaps {
		if !snap.Exists() {
			continue
		}
		row := snap.Data()
		_, notEnded := requeueState(row)
		ended := notEnded == nil
		// The inbox's own test decides whether the owner is offered a retry.
		entry, listed := inboxRun(snap.Ref.ID, row)
		run := dispatcher.TicketRun{
			Ended:      ended,
			Queued:     !ended && slices.Contains(candidateStates, str(row, stateField)),
			Stage:      stages[snap.Ref.ID],
			MarkedDone: row[doneMarkedAtField] != nil,
			Merged:     mergedRow(row),
			AutoMerged: markedToMerge(row),
			Decision:   str(row, stateField) == stateWaiting,
			Retryable:  listed && entry.Stopped,
			Requeues:   ended && requeueDue(row),
			SetAside:   ended && setAside(row),
		}
		run.UpdatedAt, _ = row[updatedAtField].(time.Time)
		if !run.MarkedDone && row[doneBegunAtField] != nil {
			run.DoneBegun = true
			run.DoneFrom, _ = row[doneFromField].(time.Time)
		}
		if str(row, outcomeField) == string(runner.OutcomePROpened) {
			run.PullURL = str(row, prURLField)
		}
		runs[snap.Ref.ID] = run
	}
	return runs, nil
}

// setAside reports whether row, an ended run's, no longer speaks for its ticket: it
// was withdrawn, or its ticket was seen closed after the run was last queued.
func setAside(row map[string]any) bool {
	if str(row, stateField) == stateWithdrawn {
		return true
	}
	queued, _ := row[queuedAtField].(time.Time)
	return slices.ContainsFunc([]string{ticketClosedAtField, doneMarkedAtField}, func(field string) bool {
		at, _ := row[field].(time.Time)
		return at.After(queued)
	})
}

// tuning is the rule's numbers as the ledger holds them, defaulted where unset.
func (d ledgerDoc) tuning() dispatcher.Tuning {
	return dispatcher.Tuning{StableRuns: d.TuneStableRuns, RiseWithin: d.TuneRiseWithin, HalveBeyond: d.TuneHalveBeyond}.OrDefault()
}

// concurrency is the ledger's N and stable count as the rule reads them.
func (d ledgerDoc) concurrency() dispatcher.Concurrency {
	return dispatcher.Concurrency{N: max(d.N, 1), Stable: d.StableRuns}
}

// recommendation is the rule's recommendation at the ledger's N.
func (d ledgerDoc) recommendation() dispatcher.Recommendation {
	return dispatcher.Recommendation{N: d.Recommended, Stable: d.StableRuns, Basis: d.RecommendBasis}
}

// latestClaim is the latest claim time among the runs in flight, and after
// where none is later.
func (d ledgerDoc) latestClaim(after time.Time) time.Time {
	for _, r := range d.Reservations {
		if r.ClaimedAt.After(after) {
			after = r.ClaimedAt
		}
	}
	return after
}

// subject is the candidate a run row describes.
func subject(row map[string]any) dispatcher.Subject {
	return dispatcher.Subject{
		Ticket: str(row, ticketIDField), Repo: str(row, repoField), Size: str(row, sizeField),
		BlockedBy: stringList(row, blockedByField), Blocks: stringList(row, blocksField),
		Files: stringList(row, planFilesField),
	}
}

func (q *Queue) ledgerRef() *firestore.DocumentRef {
	return q.client.Collection(settingsCollection).Doc(ledgerDocID)
}

// reservedTotals sums every in-flight reservation the ledger doc holds.
func reservedTotals(doc ledgerDoc) dispatcher.Totals {
	var t dispatcher.Totals
	for _, r := range doc.Reservations {
		t.ProviderCost += r.ProviderCostMicros
		rest := r.ProviderCostMicros
		for _, s := range r.Spends {
			t.Spends = append(t.Spends, dispatcher.ModelSpend(s))
			rest -= s.Cost
		}
		// Kept as its own spend, so no other entry's split can stand in for it.
		if rest > 0 {
			t.Spends = append(t.Spends, dispatcher.ModelSpend{Cost: rest})
		}
		t.RunnerMinutes += r.RunnerMinutes
	}
	return t
}

// TryClaim attempts to admit run runID: in one transaction, it re-reads the
// row (must still be queued, or planned — waiting for its build) and the
// ledger, sums the ledger's in-flight reservations and the settled cost of
// runs that ended inside each of cfg's windows, and commits — claiming the
// row and adding res to the ledger — only if dispatcher.Admit lets it start
// (adr/0003). The row and the ledger are read here, so two polls cannot both
// claim one run (AC2); the settled cost is summed from facts.History, the
// poll's own snapshot, so a poll reads that history once however many
// candidates it walks (AC1), and a candidate a condition checked ahead of the
// ceilings holds is withheld without reading it at all (AC5). It reports
// (false, "", nil) when another poll already claimed the row, and
// (false, <binding>, nil) when a condition withholds it, which it also records
// on the row. A row still in a dispatchable state that already records an
// outcome or a stop reason has ended without a claim: it is settled to claimed
// and logged instead of claimed for a build, and books no reservation.
//
// The reservation is booked under the key of the row's attempt, a plan-stage
// one beside the build's, so the build stage can claim the run while its plan
// is settled, and the tier a plan-stage claim wrote onto the row stands for the
// whole run: a build-stage claim leaves those fields as its plan stage left them.
func (q *Queue) TryClaim(ctx context.Context, runID string, at time.Time, cfg dispatcher.BudgetConfig, facts dispatcher.Facts, res dispatcher.Reservation) (bool, string, error) {
	rowRef := q.client.Collection(runsCollection).Doc(runID)
	ledgerRef := q.ledgerRef()
	var binding string
	var claimed bool
	var settledRow bool
	var endedOutcome string
	err := q.client.RunTransaction(ctx, func(ctx context.Context, tx *firestore.Transaction) error {
		binding, claimed, settledRow, endedOutcome = "", false, false, ""
		row, err := tx.Get(rowRef)
		if status.Code(err) == codes.NotFound {
			return nil
		}
		if err != nil {
			return err
		}
		data := row.Data()
		state, _ := data[stateField].(string)
		if state != stateQueued && state != statePlanned {
			return nil
		}
		// A row in a dispatchable state that has already ended was left there
		// by a run that recorded its own result without a claim — a manual
		// dispatch — so claiming it would rebuild finished work. Settle it to
		// the state a finished run sits in, clear its wait, and leave the ledger
		// alone.
		if hasEnded(data) {
			settledRow, endedOutcome = true, str(data, outcomeField)
			return tx.Update(rowRef, []firestore.Update{
				{Path: stateField, Value: stateClaimed},
				{Path: updatedAtField, Value: at},
				{Path: waitingOnField, Value: firestore.Delete},
			})
		}

		ledger, err := q.readLedger(tx, ledgerRef)
		if err != nil {
			return err
		}

		running := inFlight(ledger)
		cand := subject(data)
		// The claim's own stage, which the row does not record: admission no
		// longer looks at a candidate's write set, though its row may still
		// carry an earlier plan's files.
		cand.Stage = res.Stage
		if facts.Relations.Known {
			cand.BlockedBy, cand.Blocks = facts.Relations.BlockedBy, facts.Relations.Blocks
			cand.BlockedByOpen = facts.Relations.BlockedByOpen
		}
		input := dispatcher.AdmitInput{
			Facts:       facts,
			N:           ledger.concurrency().N,
			InFlight:    running,
			Candidate:   cand,
			Budget:      cfg,
			Reserved:    reservedTotals(ledger),
			Reservation: res,
		}
		// A condition checked ahead of the ceilings withholds the candidate
		// without reading the settled history its ceilings would be summed from
		// (AC5): a poll the review WIP or the concurrency limit already holds
		// reads no history at all.
		if why := dispatcher.HeldBeforeBudget(input); why != "" {
			binding = why
			return tx.Update(rowRef, []firestore.Update{{Path: waitingOnField, Value: why}})
		}
		settled, err := q.settledFor(tx, cfg, facts.Model, at, facts.History)
		if err != nil {
			return err
		}
		input.Settled = settled
		ok, why := dispatcher.Admit(input)
		if !ok {
			binding = why
			return tx.Update(rowRef, []firestore.Update{{Path: waitingOnField, Value: why}})
		}

		if ledger.Reservations == nil {
			ledger.Reservations = map[string]reservationEntry{}
		}
		attempt := rowAttempt(data)
		ledger.Reservations[reservationKey(runID, attempt, res.Stage)] = reservationEntry{
			ProviderCostMicros: res.ProviderCost,
			RunnerMinutes:      res.RunnerMinutes,
			Spends:             reservedSpends(res.Spends),
			TicketID:           cand.Ticket,
			Repo:               cand.Repo,
			Size:               cand.Size,
			ClaimedAt:          at,
			Attempt:            attempt,
			Stage:              res.Stage,
			Files:              res.Files,
		}
		ledger.N = ledger.concurrency().N
		ledger.PlatformCap = facts.Limits.PlatformCap
		ledger.TuneStableRuns, ledger.TuneRiseWithin, ledger.TuneHalveBeyond = facts.Tuning.StableRuns, facts.Tuning.RiseWithin, facts.Tuning.HalveBeyond
		if err := tx.Set(ledgerRef, ledger); err != nil {
			return err
		}
		updates := []firestore.Update{
			{Path: stateField, Value: stateClaimed},
			{Path: claimedAtField, Value: at},
			{Path: updatedAtField, Value: at},
			{Path: claimConcurrencyField, Value: len(running) + 1},
			{Path: waitingOnField, Value: firestore.Delete},
			{Path: deferralToldField, Value: firestore.Delete},
			{Path: resumeURLField, Value: firestore.Delete},
		}
		if _, recorded := data[decisionModeField]; !recorded {
			updates = append(updates, firestore.Update{Path: decisionModeField, Value: string(facts.DecisionMode)})
		}
		if res.Stage != dispatcher.StageBuild {
			updates = append(updates, firestore.Update{Path: planField, Value: runner.Provider(facts.Model)})
		}
		// A row that already names a build model keeps it: the ticket's own
		// label, recorded as such, or the model an earlier claim of the run
		// chose, with the reason that claim recorded.
		switch build, chosen := buildModel(data), str(data, chosenModelField); {
		case build != "" && build != chosen:
			updates = append(updates, modelReasonUpdates(data, dispatcher.ReasonNamedByTicket, "")...)
		case build != "":
			// An earlier claim chose it, and its reason stands; a row claimed
			// before reasons were recorded gets this claim's.
			if str(data, modelReasonField) == "" {
				updates = append(updates, modelReasonUpdates(data, dispatcher.ChosenReason(cand.Size, at), "")...)
			}
		case res.ChosenModel != "":
			updates = append(updates,
				firestore.Update{FieldPath: firestore.FieldPath{modelLabelsField, "build"}, Value: res.ChosenModel},
				firestore.Update{Path: chosenModelField, Value: res.ChosenModel})
			updates = append(updates, modelReasonUpdates(data, res.ModelReason, res.RatesVersion)...)
		case res.ModelReason != "":
			updates = append(updates, modelReasonUpdates(data, res.ModelReason, "")...)
		}
		if err := tx.Update(rowRef, updates); err != nil {
			return err
		}
		claimed = true
		return nil
	})
	if err != nil {
		return false, "", fmt.Errorf("claiming run %s: %w", runID, err)
	}
	if settledRow {
		q.logger.Warn("queuedRowSettled", "run", runID, "outcome", endedOutcome)
	}
	return claimed, binding, nil
}

// Spend is what the ledger holds reserved now, and the settled cost inside each
// of cfg's windows ending at at: the ledger is read in one read-only
// transaction, and the settled half is summed from history — the poll's own
// snapshot, so a poll reads the settled run history once however many deferrals
// raise a notice (AC1) — or, for a caller holding none, in that transaction
// itself.
func (q *Queue) Spend(ctx context.Context, cfg dispatcher.BudgetConfig, model string, at time.Time, history dispatcher.HistoryLoader) (dispatcher.Totals, dispatcher.Settled, error) {
	var reserved dispatcher.Totals
	var settled dispatcher.Settled
	err := q.client.RunTransaction(ctx, func(ctx context.Context, tx *firestore.Transaction) error {
		ledger, err := q.readLedger(tx, q.ledgerRef())
		if err != nil {
			return err
		}
		reserved = reservedTotals(ledger)
		settled, err = q.settledFor(tx, cfg, model, at, history)
		return err
	}, firestore.ReadOnly)
	if err != nil {
		return dispatcher.Totals{}, dispatcher.Settled{}, fmt.Errorf("reading the spend at %s: %w", at, err)
	}
	return reserved, settled, nil
}

// settledFor is the settled spend a caller's ceilings are checked against: the
// poll's own snapshot of the settled history where the caller carries one — read
// once for the whole poll, however many candidates it walks and however many
// deferrals raise a notice (AC1) — and this transaction's own scan where it
// carries none.
func (q *Queue) settledFor(tx *firestore.Transaction, cfg dispatcher.BudgetConfig, model string, at time.Time, history dispatcher.HistoryLoader) (dispatcher.Settled, error) {
	if history == nil {
		history = func() (dispatcher.SettledHistory, error) {
			return q.settledHistory(cfg.Since(at), func(query firestore.Query) *firestore.DocumentIterator { return tx.Documents(query) })
		}
	}
	rows, err := history()
	if err != nil {
		return dispatcher.Settled{}, err
	}
	return rows.Sums(cfg, model, at), nil
}

// readLedger reads the ledger document within tx, reporting an empty ledger
// when none has been written yet.
func (q *Queue) readLedger(tx *firestore.Transaction, ledgerRef *firestore.DocumentRef) (ledgerDoc, error) {
	snap, err := tx.Get(ledgerRef)
	if status.Code(err) == codes.NotFound {
		return ledgerDoc{Reservations: map[string]reservationEntry{}}, nil
	}
	if err != nil {
		return ledgerDoc{}, err
	}
	var ledger ledgerDoc
	if err := snap.DataTo(&ledger); err != nil {
		return ledgerDoc{}, fmt.Errorf("decoding the ledger: %w", err)
	}
	if ledger.Reservations == nil {
		ledger.Reservations = map[string]reservationEntry{}
	}
	return ledger, nil
}

// SettledHistory reads the settled run history at or after since, once for a
// poll: every run whose settlement, or whose plan stage's settlement, falls in
// that range, projected to the fields the budget ceilings sum. One poll sums
// every candidate's ceilings from the result in memory, so the history costs a
// poll one read however many candidates it walks (AC1).
//
// Two scans, because the two stamps are written independently — a run that
// planned and never built carries plan_settled_at alone — so neither range
// contains the other. A run inside both is read once, under whichever scan
// reached it first, since the rows are keyed by their path.
func (q *Queue) SettledHistory(ctx context.Context, since time.Time) (dispatcher.SettledHistory, error) {
	return q.settledHistory(since, func(query firestore.Query) *firestore.DocumentIterator { return query.Documents(ctx) })
}

// settledHistory is SettledHistory with its scans run by documents, so a caller
// inside a transaction reads the same rows within it.
func (q *Queue) settledHistory(since time.Time, documents func(firestore.Query) *firestore.DocumentIterator) (dispatcher.SettledHistory, error) {
	rows := map[string]dispatcher.Settlement{}
	for _, field := range []string{settledAtField, planSettledAtField} {
		if err := q.settledRows(documents, field, since, rows); err != nil {
			return nil, err
		}
	}
	history := make(dispatcher.SettledHistory, 0, len(rows))
	for _, s := range rows {
		history = append(history, s)
	}
	return history, nil
}

// settledRows adds every run whose field falls at or after since to rows, keyed
// by its document path, reading only the fields the budget ceilings sum.
func (q *Queue) settledRows(documents func(firestore.Query) *firestore.DocumentIterator, field string, since time.Time, rows map[string]dispatcher.Settlement) error {
	iter := documents(q.client.Collection(runsCollection).
		Where(field, ">=", since).
		Select(settledAtField, planSettledAtField, planField, stepsField, planModelField,
			settledProviderCostField, settledRunnerMinutesField, planSpendMicrosField, planSpendsField, planSpendMinutesField))
	defer iter.Stop()
	for {
		snap, err := iter.Next()
		if errors.Is(err, iterator.Done) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("reading the runs settled since %s: %w", since, err)
		}
		row := snap.Data()
		settledAt, _ := row[settledAtField].(time.Time)
		planSettledAt, _ := row[planSettledAtField].(time.Time)
		cost, _ := row[settledProviderCostField].(int64)
		minutes, _ := row[settledRunnerMinutesField].(int64)
		planCost, _ := row[planSpendMicrosField].(int64)
		planMinutes, _ := row[planSpendMinutesField].(int64)
		rows[snap.Ref.Path] = dispatcher.Settlement{
			SettledAt: settledAt, PlanSettledAt: planSettledAt, Plan: str(row, planField),
			Cost: money.Micros(cost), Spends: stepSpends(row), Minutes: minutes,
			PlanCost: money.Micros(planCost), PlanSpends: planSpends(row), PlanMinutes: planMinutes, PlanModel: str(row, planModelField),
		}
	}
}

// stepSpends is what each of the row's steps cost and the model it ran. A step
// whose cost does not read is left out, which leaves its cost unaccounted for.
func stepSpends(row map[string]any) []dispatcher.ModelSpend {
	raw, _ := row[stepsField].([]any)
	spends := make([]dispatcher.ModelSpend, 0, len(raw))
	for _, item := range raw {
		step, _ := item.(map[string]any)
		tokens, _ := step["tokens"].(map[string]any)
		if usd, ok := tokens["cost"].(float64); ok {
			spends = append(spends, dispatcher.ModelSpend{Models: []string{str(step, "model")}, Cost: money.FromUSD(usd)})
		}
	}
	return spends
}

// planSpends is what the row's plan stages booked, by model. A part whose cost
// does not read is left out, as a step's is.
func planSpends(row map[string]any) []dispatcher.ModelSpend {
	raw, _ := row[planSpendsField].([]any)
	spends := make([]dispatcher.ModelSpend, 0, len(raw))
	for _, item := range raw {
		part, _ := item.(map[string]any)
		if cost, ok := part["cost_micros"].(int64); ok {
			spends = append(spends, dispatcher.ModelSpend{Models: stringList(part, "models"), Cost: money.Micros(cost)})
		}
	}
	return spends
}

// reservedKeys lists the ledger keys holding runID's reservation at attempt,
// build before plan. The pre-attempt keys count only when none of the attempt's
// own is held, so a legacy entry is never matched once the attempt has one.
func (d ledgerDoc) reservedKeys(runID string, attempt int) []string {
	held := func(keys ...string) []string {
		return slices.DeleteFunc(keys, func(k string) bool { _, has := d.Reservations[k]; return !has })
	}
	if keys := held(reservationKey(runID, attempt, dispatcher.StageBuild), reservationKey(runID, attempt, dispatcher.StagePlan)); len(keys) > 0 {
		return keys
	}
	return held(legacyReservationKey(runID, dispatcher.StageBuild), legacyReservationKey(runID, dispatcher.StagePlan))
}

// reservation is the entry runID holds at attempt and the ledger key holding it.
func (d ledgerDoc) reservation(runID string, attempt int) (key string, entry reservationEntry, ok bool) {
	keys := d.reservedKeys(runID, attempt)
	if len(keys) == 0 {
		return "", reservationEntry{}, false
	}
	return keys[0], d.Reservations[keys[0]], true
}

// Release returns a claimed run to the queue and drops its ledger
// reservation, for the dispatch that never reached GitHub: the next poll then
// considers it again, at the priority it was queued with, with no stale
// reservation counted against it.
//
// A build-stage claim returns to planned rather than queued — the plan its
// plan stage recorded still stands, so the next poll claims it for its build
// without planning again.
func (q *Queue) Release(ctx context.Context, runID string, at time.Time) error {
	rowRef := q.client.Collection(runsCollection).Doc(runID)
	ledgerRef := q.ledgerRef()
	err := q.client.RunTransaction(ctx, func(ctx context.Context, tx *firestore.Transaction) error {
		ledger, err := q.readLedger(tx, ledgerRef)
		if err != nil {
			return err
		}
		snap, err := tx.Get(rowRef)
		if err != nil {
			return err
		}
		key, entry, has := ledger.reservation(runID, rowAttempt(snap.Data()))
		state := stateQueued
		if has && entry.Stage == dispatcher.StageBuild {
			state = statePlanned
		}
		updates := []firestore.Update{
			{Path: stateField, Value: state},
			{Path: updatedAtField, Value: at},
			{Path: claimedAtField, Value: firestore.Delete},
		}
		if state == stateQueued {
			// The next poll refreshes the queued copy, so a change recorded
			// against the released claim no longer applies.
			updates = append(updates,
				firestore.Update{Path: ticketChangedAtField, Value: firestore.Delete},
				firestore.Update{Path: ticketChangedBodyField, Value: firestore.Delete})
		}
		if err := tx.Update(rowRef, updates); err != nil {
			return err
		}
		if !has {
			return nil
		}
		return tx.Update(ledgerRef, []firestore.Update{
			{FieldPath: firestore.FieldPath{"reservations", key}, Value: firestore.Delete},
		})
	})
	if err != nil {
		return fmt.Errorf("releasing run %s: %w", runID, err)
	}
	return nil
}

// Stop ends a run that will never reach GitHub: its row leaves the queue with
// the reason recorded, and its plan reservation is released, so nothing counts
// a run that will not proceed. It is what a plan stage that stopped before
// writing its artifact needs — otherwise the reservation is held for a run no
// job will ever record. Unlike Release the run does not return to the
// queue: the reason reports a condition no retry changes.
//
// The plan really did spend, so its reserved estimate books onto the row the way
// a settled plan's does, and the settle stamp is written here because a stopped
// plan never reaches WritePlan — the window the cost falls in is the one that
// stamp lies in.
func (q *Queue) Stop(ctx context.Context, runID string, reason runner.StopReason, detail string, at time.Time) error {
	rowRef := q.client.Collection(runsCollection).Doc(runID)
	ledgerRef := q.ledgerRef()
	err := q.client.RunTransaction(ctx, func(ctx context.Context, tx *firestore.Transaction) error {
		ledger, err := q.readLedger(tx, ledgerRef)
		if err != nil {
			return err
		}
		updates := []firestore.Update{
			{Path: stateField, Value: stateStopped},
			{Path: outcomeField, Value: runner.OutcomeStopped},
			{Path: buildOutcomeField, Value: runner.OutcomeStopped},
			{Path: stopReasonField, Value: reason},
			{Path: stopDetailField, Value: detail},
			{Path: updatedAtField, Value: at},
		}
		snap, err := tx.Get(rowRef)
		if err != nil {
			return err
		}
		key, entry, has := ledger.reservation(runID, rowAttempt(snap.Data()))
		if !has {
			return tx.Update(rowRef, updates)
		}
		var row planRow
		if err := snap.DataTo(&row); err != nil {
			return err
		}
		spend, ledgerUpdates := planSettle(key, entry, row)
		updates = append(updates, spend...)
		updates = append(updates, firestore.Update{Path: planSettledAtField, Value: at})
		if err := tx.Update(rowRef, updates); err != nil {
			return err
		}
		return tx.Update(ledgerRef, ledgerUpdates)
	})
	if err != nil {
		return fmt.Errorf("stopping run %s: %w", runID, err)
	}
	return nil
}

// RequeueResult is what a requeue did: the state the run returned to, the
// attempt it was put back as, and the Linear state its ticket held before the
// claim, empty when that claim moved none, which the ticket is put back to.
type RequeueResult struct {
	State       string
	Attempt     int
	TicketState string
}

// The reasons a requeue refuses a run, each reporting a different operator
// action: one already dispatchable needs no help, one waiting on a decision is
// resumed by answering it, and one in flight would run its ticket twice. A run
// the automatic requeues leave to an operator — an abandoned claim, and a run
// withdrawn because its ticket closed or was no longer delegated — is refused
// with the sentinel naming which.
var (
	ErrRunDispatchable = errors.New("run is already dispatchable")
	ErrRunWaiting      = errors.New("run is waiting on a decision")
	ErrRunInFlight     = errors.New("run is still in flight")
	ErrRunAbandoned    = errors.New("run was abandoned and needs an operator's requeue")
	ErrRunWithdrawn    = errors.New("run was withdrawn and needs an operator's requeue or a delegation")
)

// operatorOnlyRefusal is the refusal for a run the automatic requeues leave
// alone: an abandoned claim is the operator's to return, and a withdrawn run is
// the operator's to return or returns when its ticket is delegated again, so a
// poll or a rebase conflict reports which one held it rather than requeueing it.
func operatorOnlyRefusal(row map[string]any) error {
	switch str(row, stateField) {
	case stateAbandoned:
		return ErrRunAbandoned
	case stateWithdrawn:
		return ErrRunWithdrawn
	}
	return nil
}

// Requeue returns a run that has ended — stopped, abandoned, withdrawn, or
// carrying a recorded outcome, whether a claim or a manual run left it — to the
// queue, for an operator asking that its ticket be attempted again: the row
// returns to planned when its plan still stands and queued otherwise, with its
// claim, wait, cancel, ticket-closed, withdrawn and outcome fields cleared and
// its ledger reservations dropped, and records the attempt it was put back as.
// The owner's note from a retry is dropped, since it was written for the attempt
// that ended.
//
// It refuses a run that is still to be dispatched, parked on a decision, or
// still running, so a retry is never anything but the operator's own action.
func (q *Queue) Requeue(ctx context.Context, runID string, at time.Time) (RequeueResult, error) {
	return q.requeue(ctx, runID, at, requeueOptions{}, func(row map[string]any, _ int) (string, []firestore.Update, error) {
		state, err := requeueState(row)
		return state, nil, err
	})
}

// The refusals of a replan for a run whose row names a pull request: one still
// open holds the work the old plan built, and one whose state could not be read
// might.
var (
	ErrPullOpen   = errors.New("run's pull request is still open")
	ErrPullUnread = errors.New("run's pull request state could not be read")
)

// PullOpen reports whether the pull request at prURL is open, as GitHub reads
// it now. A closed pull request, merged or not, is not open.
type PullOpen func(ctx context.Context, prURL string) (bool, error)

// RequeueForReplan returns a run to the queue so its plan stage runs again
// against the ticket as it reads now, as the next attempt with the old plan's
// write set, base, model and parked decisions cleared and the cost that plan
// stage booked kept.
//
// Unlike Requeue it also accepts a planned or queued row still to be dispatched,
// the plan it holds being the one replaced. A row naming a pull request is
// replanned only once pullOpen reads that pull request closed or merged: an open
// one is refused naming its URL, and one pullOpen cannot read is refused naming
// the URL and the read's error. The read happens before the transaction, which
// refuses the run if its row has since named another pull request.
func (q *Queue) RequeueForReplan(ctx context.Context, runID string, at time.Time, pullOpen PullOpen) (RequeueResult, error) {
	row, err := q.row(ctx, runID)
	if err != nil {
		return RequeueResult{}, fmt.Errorf("requeueing run %s: %w", runID, err)
	}
	closedURL := ""
	if url := str(row, prURLField); url != "" {
		if err := replanAdmits(row); err != nil {
			return RequeueResult{}, fmt.Errorf("requeueing run %s: %w", runID, err)
		}
		if err := pullClosed(ctx, url, pullOpen); err != nil {
			return RequeueResult{}, fmt.Errorf("requeueing run %s: %w", runID, err)
		}
		closedURL = url
	}
	return q.requeue(ctx, runID, at, requeueOptions{}, func(row map[string]any, _ int) (string, []firestore.Update, error) {
		return replanState(row, closedURL)
	})
}

// pullClosed is nil when pullOpen reads the pull request at url closed or
// merged, and the refusal naming url otherwise.
func pullClosed(ctx context.Context, url string, pullOpen PullOpen) error {
	open, err := pullOpen(ctx, url)
	if err != nil {
		return fmt.Errorf("%w (%s): %w", ErrPullUnread, url, err)
	}
	if open {
		return fmt.Errorf("%w (%s)", ErrPullOpen, url)
	}
	return nil
}

// ErrRetriesExhausted reports that a run has already been put back as many
// times as the automatic retry allows.
var ErrRetriesExhausted = errors.New("run has no automatic retries left")

// RequeueAfterConflict returns a run whose PR rebase conflicted to the queue —
// never to planned, so its plan stage runs again against the new base — as the
// next attempt, and carries what the failed attempt settled into the row's
// prior-settled fields for the next record to add to its own. It refuses the
// runs Requeue refuses, a run the automatic requeues leave to an operator — an
// abandoned claim or a withdrawn run — and a run whose next attempt would pass
// maxAttempts. A retry's note stays, since this is the same attempt tried
// again.
func (q *Queue) RequeueAfterConflict(ctx context.Context, runID string, at time.Time, maxAttempts int) (RequeueResult, error) {
	return q.requeue(ctx, runID, at, requeueOptions{keepNote: true}, func(row map[string]any, attempt int) (string, []firestore.Update, error) {
		if err := operatorOnlyRefusal(row); err != nil {
			return "", nil, err
		}
		if _, err := requeueState(row); err != nil {
			return "", nil, err
		}
		if attempt > maxAttempts {
			return "", nil, ErrRetriesExhausted
		}
		cost, _ := row[settledProviderCostField].(int64)
		minutes, _ := row[settledRunnerMinutesField].(int64)
		return stateQueued, []firestore.Update{
			{Path: priorSettledCostField, Value: cost},
			{Path: priorSettledMinutesField, Value: minutes},
		}, nil
	})
}

// TransientStops lists every run that ended carrying a transient fault class,
// which is what a poll requeues on. It reads the classes one at a time: they
// are a closed list, so the queries are too, and a row carrying anything else
// is never listed. A run the owner cancelled is left out.
func (q *Queue) TransientStops(ctx context.Context) ([]dispatcher.TransientStop, error) {
	var out []dispatcher.TransientStop
	for _, class := range runner.TransientClasses() {
		iter := q.client.Collection(runsCollection).Where(transientField, "==", string(class)).Documents(ctx)
		for {
			snap, err := iter.Next()
			if errors.Is(err, iterator.Done) {
				break
			}
			if err != nil {
				iter.Stop()
				return nil, fmt.Errorf("listing the runs stopped on %s: %w", class, err)
			}
			row := snap.Data()
			if cancelledRow(row) {
				continue
			}
			out = append(out, dispatcher.TransientStop{
				RunID:    snap.Ref.ID,
				Ticket:   str(row, ticketIDField),
				Repo:     str(row, repoField),
				Class:    class,
				Attempts: len(transientRequeues(row)),
			})
		}
		iter.Stop()
	}
	return out, nil
}

// RequeueTransient returns a run that stopped on a transient fault to the queue
// as its next attempt, recording the class the requeue was made for and
// reporting the attempt it is now on beside the state its ticket held before
// the claim, which the ticket is put back to. It refuses the
// runs Requeue refuses — a run still in flight among them — and one that has
// already used max automatic requeues, with ErrRetriesExhausted.
//
// It returns the run to the queue and nothing more: the claim that follows it
// is admitted like any other, so a budget ceiling, the review WIP limit or a
// tripped breaker holds a retry exactly as it holds a first attempt. An owner's
// note from a retry stays, as the attempt is the same one tried again.
func (q *Queue) RequeueTransient(ctx context.Context, runID string, at time.Time, class runner.TransientClass, max int) (dispatcher.TransientRequeue, error) {
	res, err := q.requeue(ctx, runID, at, requeueOptions{keepNote: true}, func(row map[string]any, _ int) (string, []firestore.Update, error) {
		state, err := requeueState(row)
		if err != nil {
			return "", nil, err
		}
		history := transientRequeues(row)
		if len(history) >= max {
			return "", nil, ErrRetriesExhausted
		}
		next := append(slices.Clone(history), map[string]any{"class": string(class), "at": at})
		return state, []firestore.Update{{Path: transientRequeuesField, Value: next}}, nil
	})
	if err != nil {
		return dispatcher.TransientRequeue{}, fmt.Errorf("requeueing run %s after a transient fault: %w", runID, err)
	}
	return dispatcher.TransientRequeue{Attempt: res.Attempt, TicketState: res.TicketState}, nil
}

// requeueOptions is what a requeue does beside the clears every one makes. The
// zero value is the owner's plain requeue: it drops the note a retry left.
type requeueOptions struct {
	// keepNote leaves the owner's note fields as they are, for an automatic
	// requeue of a retry, which keeps its note, and for the retry itself, which
	// writes its own.
	keepNote bool
	// archive first copies the ended attempt's row to runs/<run>/attempts/<n>.
	archive bool
}

// requeue is the transaction every requeue shares: decide names the state the
// run returns to, given the row and the attempt it would be put back as, with any
// fields to write beside the common ones, or the refusal.
func (q *Queue) requeue(ctx context.Context, runID string, at time.Time, opts requeueOptions,
	decide func(row map[string]any, attempt int) (string, []firestore.Update, error)) (RequeueResult, error) {
	rowRef := q.client.Collection(runsCollection).Doc(runID)
	ledgerRef := q.ledgerRef()
	var result RequeueResult
	err := q.client.RunTransaction(ctx, func(ctx context.Context, tx *firestore.Transaction) error {
		snap, err := tx.Get(rowRef)
		if status.Code(err) == codes.NotFound {
			return runner.ErrRecordNotFound
		}
		if err != nil {
			return err
		}
		row := snap.Data()
		attempt := rowAttempt(row) + 1
		state, extra, err := decide(row, attempt)
		if err != nil {
			return err
		}
		ledger, err := q.readLedger(tx, ledgerRef)
		if err != nil {
			return err
		}
		updates := []firestore.Update{
			{Path: stateField, Value: state},
			{Path: updatedAtField, Value: at},
			{Path: claimedAtField, Value: firestore.Delete},
			{Path: waitingOnField, Value: firestore.Delete},
			{Path: deferralToldField, Value: firestore.Delete},
			{Path: outcomeField, Value: firestore.Delete},
			{Path: buildOutcomeField, Value: firestore.Delete},
			{Path: stopReasonField, Value: firestore.Delete},
			{Path: stopDetailField, Value: firestore.Delete},
			{Path: transientField, Value: firestore.Delete},
			{Path: cancelledByOwnerAtField, Value: firestore.Delete},
			{Path: cancelledByField, Value: firestore.Delete},
			{Path: ticketClosedAtField, Value: firestore.Delete},
			{Path: removeStateField, Value: firestore.Delete},
			{Path: removeRequestedAtField, Value: firestore.Delete},
			{Path: removeRequestedByField, Value: firestore.Delete},
			{Path: removeActedAtField, Value: firestore.Delete},
			{Path: removeHeldAtField, Value: firestore.Delete},
			{Path: removeCancelledAtField, Value: firestore.Delete},
			{Path: removeFailedAtField, Value: firestore.Delete},
			{Path: removeFailureField, Value: firestore.Delete},
			{Path: removedAtField, Value: firestore.Delete},
			{Path: removedByField, Value: firestore.Delete},
			{Path: retriedAtField, Value: at},
			{Path: abandonedReasonField, Value: firestore.Delete},
			{Path: abandonedAtField, Value: firestore.Delete},
			{Path: withdrawnAtField, Value: firestore.Delete},
			{Path: withdrawnReasonField, Value: firestore.Delete},
			{Path: withdrawnStateField, Value: firestore.Delete},
			{Path: reopenedAtField, Value: firestore.Delete},
			{Path: ticketStateField, Value: firestore.Delete},
			{Path: queuedAtField, Value: at},
			{Path: attemptField, Value: attempt},
			{Path: decisionModeField, Value: firestore.Delete},
			{Path: prHeadSHAField, Value: firestore.Delete},
			{Path: checksResultField, Value: firestore.Delete},
			{Path: resumeURLField, Value: firestore.Delete},
			{Path: resumeNoteField, Value: firestore.Delete},
		}
		// A queued retry reads a refreshed copy, so a change the prior attempt
		// recorded no longer differs from it. A planned retry keeps its old
		// copy, so its recorded change stands.
		if state == stateQueued {
			updates = append(updates,
				firestore.Update{Path: ticketChangedAtField, Value: firestore.Delete},
				firestore.Update{Path: ticketChangedBodyField, Value: firestore.Delete})
		}
		if !opts.keepNote {
			updates = append(updates, clearNote()...)
		}
		if opts.archive {
			if err := tx.Set(archiveRef(rowRef, rowAttempt(row)), archivedAttempt(row, attempt, at)); err != nil {
				return err
			}
		}
		if err := tx.Update(rowRef, overriding(updates, extra)); err != nil {
			return err
		}
		result = RequeueResult{State: state, Attempt: attempt, TicketState: str(row, ticketStateField)}
		return dropReservations(tx, ledgerRef, ledger, runID, attempt-1)
	})
	if err != nil {
		return RequeueResult{}, fmt.Errorf("requeueing run %s: %w", runID, err)
	}
	return result, nil
}

// hasEnded reports whether row carries an outcome or a stop reason — what a
// finished run records — which is how a row left in a dispatchable state is
// told from one that has not run yet. It reads the run's own result rather than
// settled's record stamp, so a claim and a requeue agree on which rows ended.
func hasEnded(row map[string]any) bool {
	return str(row, outcomeField) != "" || str(row, stopReasonField) != ""
}

// requeueState is the state a requeue of row returns the run to, or the refusal
// that reports why it will not: a settled plan (a recorded write set and the
// plan stage's own stamp) sends the run to planned, the way a released
// build-stage claim returns there, and every other run returns to queued.
//
// A queued or planned row still to be dispatched is refused; one that has ended
// without a claim is requeued instead, so a manual run's result never strands
// its row. A withdrawn run is requeued the same way, so a ticket the owner
// reopened or delegated again has a way back to the queue.
func requeueState(row map[string]any) (string, error) {
	state := str(row, stateField)
	switch state {
	case stateQueued, statePlanned:
		if !hasEnded(row) {
			return "", ErrRunDispatchable
		}
	case stateWaiting:
		return "", ErrRunWaiting
	case stateClaimed:
		if !hasEnded(row) {
			return "", ErrRunInFlight
		}
	case stateStopped, stateAbandoned, stateWithdrawn:
	default:
		return "", fmt.Errorf("run is in state %q, which cannot be requeued", state)
	}
	if len(stringList(row, planFilesField)) > 0 && planStamped(row) {
		return statePlanned, nil
	}
	return stateQueued, nil
}

// planStamped reports whether row's plan stage settled: the stamp is written
// when the plan settles, so a zero time is a plan still to come.
func planStamped(row map[string]any) bool {
	at, ok := row[planSettledAtField].(time.Time)
	return ok && !at.IsZero()
}

// replanAdmits is nil for every run Requeue takes and for a planned or queued
// run still to be dispatched, and Requeue's own refusal for any other.
func replanAdmits(row map[string]any) error {
	if _, err := requeueState(row); err != nil && !errors.Is(err, ErrRunDispatchable) {
		return err
	}
	return nil
}

// replanState is the state RequeueForReplan returns the run to — always queued —
// with the plan fields it clears, or the refusal that says why it will not: any
// replanAdmits gives, and for a row naming a pull request other than closedURL,
// the one read closed before the transaction, that the pull request is still
// open.
func replanState(row map[string]any, closedURL string) (string, []firestore.Update, error) {
	if err := replanAdmits(row); err != nil {
		return "", nil, err
	}
	if url := str(row, prURLField); url != "" && url != closedURL {
		return "", nil, fmt.Errorf("%w (%s)", ErrPullOpen, url)
	}
	return stateQueued, replanClears(), nil
}

// replanClears deletes what a replan replaces — the plan's write set, base and
// model, and the decisions parked on it — but not its settle stamp or spend,
// which keep the cost the stage already booked in the budget windows.
func replanClears() []firestore.Update {
	return []firestore.Update{
		{Path: planFilesField, Value: firestore.Delete},
		{Path: planBaseSHAField, Value: firestore.Delete},
		{Path: planModelField, Value: firestore.Delete},
		{Path: decisionsField, Value: firestore.Delete},
		{Path: provisionalUnpostedField, Value: firestore.Delete},
		{Path: provisionalRepliedField, Value: firestore.Delete},
	}
}

// dropReservations removes the ledger reservations runID holds at attempt, in
// one write; a run that holds none is left alone.
func dropReservations(tx *firestore.Transaction, ledgerRef *firestore.DocumentRef, ledger ledgerDoc, runID string, attempt int) error {
	var updates []firestore.Update
	for _, key := range ledger.reservedKeys(runID, attempt) {
		updates = append(updates, firestore.Update{
			FieldPath: firestore.FieldPath{"reservations", key},
			Value:     firestore.Delete,
		})
	}
	if len(updates) == 0 {
		return nil
	}
	return tx.Update(ledgerRef, updates)
}

// RecordVerdict writes the provider plan verdict onto run runID, touching no
// other field of its record.
func (q *Queue) RecordVerdict(ctx context.Context, runID string, verdict prov.Verdict) error {
	_, err := q.client.Collection(runsCollection).Doc(runID).Update(ctx, []firestore.Update{{Path: verdictField, Value: verdict}})
	if err != nil {
		return fmt.Errorf("recording the provider verdict on run %s: %w", runID, err)
	}
	return nil
}

// RecordDeferralTold records on runID's row the deferral condition its ticket's
// agent session was told, so a later poll tells it no more. It writes only while
// the row waits for a claim: a run claimed or requeued since the poll read it is
// left as it is, its claim having cleared the condition.
func (q *Queue) RecordDeferralTold(ctx context.Context, runID, condition string) error {
	if err := q.recordWhileWaiting(ctx, runID, deferralToldField, condition); err != nil {
		return fmt.Errorf("recording what run %s was told: %w", runID, err)
	}
	return nil
}

// RecordWaitingOn records the condition that held runID ahead of TryClaim, which
// records its own, and only while the row waits for a claim.
func (q *Queue) RecordWaitingOn(ctx context.Context, runID, condition string) error {
	if err := q.recordWhileWaiting(ctx, runID, waitingOnField, condition); err != nil {
		return fmt.Errorf("recording what run %s waits on: %w", runID, err)
	}
	return nil
}

// recordWhileWaiting sets field on runID's row while the run waits for a claim,
// and leaves any other row, or none, as it is.
func (q *Queue) recordWhileWaiting(ctx context.Context, runID, field, value string) error {
	rowRef := q.client.Collection(runsCollection).Doc(runID)
	return q.client.RunTransaction(ctx, func(_ context.Context, tx *firestore.Transaction) error {
		snap, err := tx.Get(rowRef)
		if status.Code(err) == codes.NotFound {
			return nil
		}
		if err != nil {
			return err
		}
		if !slices.Contains(candidateStates, str(snap.Data(), stateField)) {
			return nil
		}
		return tx.Update(rowRef, []firestore.Update{{Path: field, Value: value}})
	})
}

// Settle removes the reservation runID holds at attempt from the
// ledger, once its record carries its actual cost (runner.Finalize), and in
// the same transaction updates the N recommended by what the settled run
// showed; it never moves the owner's N. It is a no-op
// when that attempt holds no reservation, so a record job that runs more than
// once settles exactly once, and a late job never reaches a later attempt's
// entry (adr/0003).
//
// A nil attempt is a run claimed before attempts were stamped: it settles the
// pre-attempt key.
//
// A plan-stage reservation, settled by SettlePlan, differs: the plan stage
// ran no build, so it says nothing about running at N and is not observed. Its
// reserved estimate accumulates onto the plan spend already on the run row — a
// run that plans again after being suspended counts every plan — since the plan
// job reports no summary; that figure is summed by the budget windows beside a
// run's own settlement, and the row moves to planned for its build to claim.
func (q *Queue) Settle(ctx context.Context, runID string, attempt *int) error {
	return q.settle(ctx, runID, attempt, dispatcher.StageBuild)
}

// SettlePlan settles the plan-stage reservation runID holds at attempt, the way
// Settle does a build's.
func (q *Queue) SettlePlan(ctx context.Context, runID string, attempt *int) error {
	return q.settle(ctx, runID, attempt, dispatcher.StagePlan)
}

func (q *Queue) settle(ctx context.Context, runID string, attempt *int, stage string) error {
	ledgerRef := q.ledgerRef()
	rowRef := q.client.Collection(runsCollection).Doc(runID)
	key := legacyReservationKey(runID, stage)
	if attempt != nil {
		key = reservationKey(runID, *attempt, stage)
	}
	err := q.client.RunTransaction(ctx, func(ctx context.Context, tx *firestore.Transaction) error {
		ledger, err := q.readLedger(tx, ledgerRef)
		if err != nil {
			return err
		}
		entry, has := ledger.Reservations[key]
		if !has {
			return nil
		}
		if entry.Stage == dispatcher.StagePlan {
			var row planRow
			snap, err := tx.Get(rowRef)
			if err != nil {
				return err
			}
			if err := snap.DataTo(&row); err != nil {
				return err
			}
			updates, ledgerUpdates := planSettle(key, entry, row)
			updates = append(updates, firestore.Update{Path: stateField, Value: statePlanned})
			if err := tx.Update(rowRef, updates); err != nil {
				return err
			}
			return tx.Update(ledgerRef, ledgerUpdates)
		}
		obs, err := q.observe(tx, rowRef, ledger)
		if err != nil {
			return err
		}
		platformCap := cmp.Or(ledger.PlatformCap, dispatcher.DefaultLimits.PlatformCap)
		rec := dispatcher.Recommend(ledger.recommendation(), ledger.concurrency().N, obs, ledger.tuning(), platformCap)
		return tx.Update(ledgerRef, []firestore.Update{
			{FieldPath: firestore.FieldPath{"reservations", key}, Value: firestore.Delete},
			{Path: "stable_runs", Value: rec.Stable},
			{Path: "recommended_n", Value: rec.N},
			{Path: "recommend_basis", Value: rec.Basis},
		})
	})
	if err != nil {
		return fmt.Errorf("settling run %s: %w", runID, err)
	}
	return nil
}

// planRow is the row state a plan-stage reservation settles onto: the plan
// spend it accumulates, which a run that plans more than once (suspended, then
// resumed) sums rather than overwrites.
type planRow struct {
	PlanSpendMicros  int64           `firestore:"plan_spend_micros"`
	PlanSpends       []reservedSpend `firestore:"plan_spends"`
	PlanSpendMinutes int64           `firestore:"plan_spend_minutes"`
}

// planSettle books a plan-stage reservation as settled: its reserved estimate
// accumulates onto the row's plan spend, each plan's kept by its own models so a
// replan on another re-prices none of it, and the ledger key is dropped. Settle
// and Suspend share it so the two cannot drift on what a settled plan costs.
func planSettle(key string, entry reservationEntry, row planRow) ([]firestore.Update, []firestore.Update) {
	rowUpdates := []firestore.Update{
		{Path: planSpendMicrosField, Value: row.PlanSpendMicros + int64(entry.ProviderCostMicros)},
		{Path: planSpendMinutesField, Value: row.PlanSpendMinutes + entry.RunnerMinutes},
	}
	if len(entry.Spends) > 0 {
		rowUpdates = append(rowUpdates, firestore.Update{Path: planSpendsField, Value: slices.Concat(row.PlanSpends, entry.Spends)})
	}
	ledgerUpdates := []firestore.Update{
		{FieldPath: firestore.FieldPath{"reservations", key}, Value: firestore.Delete},
	}
	return rowUpdates, ledgerUpdates
}

// Reject records why the queue would not admit a ticket, replacing any earlier
// refusal of the same ticket.
func (q *Queue) Reject(ctx context.Context, r dispatcher.Rejection) error {
	if _, err := q.rejected(r.Ticket).Set(ctx, map[string]any{
		"reason": string(r.Reason),
		"detail": r.Detail,
		"at":     r.At,
	}); err != nil {
		return fmt.Errorf("recording %s for %s: %w", r.Reason, r.Ticket, err)
	}
	return nil
}

// rejected is the document one ticket's refusal is kept in.
func (q *Queue) rejected(ticketID string) *firestore.DocumentRef {
	return q.client.Collection(rejectedTicketsCollection).Doc(ticketID)
}
