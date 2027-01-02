package store

import (
	"context"
	"fmt"
	"time"

	"cloud.google.com/go/firestore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
	"github.com/alvintoh/forge-wingman/internal/runner"
)

// pullRepairDoc counts the repairs one pull request was given, kept apart from
// its run's row, which a repair never changes.
type pullRepairDoc struct {
	Repo      string    `firestore:"repo"`
	Number    int       `firestore:"number"`
	RunID     string    `firestore:"run_id"`
	Repairs   int       `firestore:"repairs"`
	HeadSHA   string    `firestore:"head_sha"`
	ClaimedAt time.Time `firestore:"claimed_at"`
	// Refused is why the last repair refused HeadSHA, empty when it did not.
	Refused string `firestore:"refused"`
}

func (q *Queue) pullRepairRef(repo string, number int) *firestore.DocumentRef {
	return q.client.Collection(pullRepairsCollection).Doc(unfoundDocID(repo, number))
}

// RepairRun returns the run whose recorded, open pull request is at pullURL, or
// false when no run records it.
func (q *Queue) RepairRun(ctx context.Context, pullURL string) (dispatcher.RepairRun, bool, error) {
	if pullURL == "" {
		return dispatcher.RepairRun{}, false, nil
	}
	snaps, err := q.client.Collection(runsCollection).Where(prURLField, "==", pullURL).Limit(2).Documents(ctx).GetAll()
	if err != nil {
		return dispatcher.RepairRun{}, false, fmt.Errorf("reading the run of %s: %w", pullURL, err)
	}
	if len(snaps) != 1 || !opened(snaps[0].Data(), pullURL) {
		return dispatcher.RepairRun{}, false, nil
	}
	row := snaps[0].Data()
	private, _ := row[privateField].(bool)
	return dispatcher.RepairRun{RunID: snaps[0].Ref.ID, Ticket: str(row, ticketIDField), Attempt: rowAttempt(row),
		Model: buildModel(row), Plan: str(row, planField), Private: private}, true, nil
}

// opened reports whether row ended by opening the pull request at pullURL.
func opened(row map[string]any, pullURL string) bool {
	return str(row, outcomeField) == string(runner.OutcomePROpened) && str(row, prURLField) == pullURL && !removing(row)
}

// ClaimRepair counts a repair of p and reserves its slot in the ledger every
// other claim is admitted by, in one transaction, so two polls cannot both repair
// one pull request. It reads the run's row and never writes it.
func (q *Queue) ClaimRepair(ctx context.Context, p dispatcher.PullRepair, at time.Time, cfg dispatcher.BudgetConfig, facts dispatcher.Facts, res dispatcher.Reservation) (bool, string, error) {
	rowRef, repairRef, ledgerRef := q.client.Collection(runsCollection).Doc(p.Run.RunID), q.pullRepairRef(p.Repo, p.Number), q.ledgerRef()
	var binding string
	err := q.client.RunTransaction(ctx, func(_ context.Context, tx *firestore.Transaction) error {
		binding = ""
		row, err := tx.Get(rowRef)
		if err != nil {
			return err
		}
		if !opened(row.Data(), p.URL) || rowAttempt(row.Data()) != p.Run.Attempt {
			binding = dispatcher.ConditionRepairRunChanged
			return nil
		}
		var counted pullRepairDoc
		switch snap, err := tx.Get(repairRef); {
		case status.Code(err) == codes.NotFound:
		case err != nil:
			return err
		default:
			if err := snap.DataTo(&counted); err != nil {
				return fmt.Errorf("decoding the repairs: %w", err)
			}
		}
		ledger, err := q.readLedger(tx, ledgerRef)
		if err != nil {
			return err
		}
		key := reservationKey(p.Run.RunID, p.Run.Attempt, dispatcher.StageRepair)
		if _, running := ledger.Reservations[key]; running {
			binding = dispatcher.ConditionRepairRunning
			return nil
		}
		if counted.Refused != "" && counted.HeadSHA == p.HeadSHA {
			binding = dispatcher.ConditionRepairRefused + counted.Refused
			return nil
		}
		if counted.Repairs >= dispatcher.MaxPullRepairs {
			binding = dispatcher.ConditionRepairsSpent
			return nil
		}
		input := dispatcher.AdmitInput{
			Facts: facts, N: ledger.concurrency().N, InFlight: inFlight(ledger), Budget: cfg,
			Candidate: dispatcher.Subject{Ticket: p.Run.Ticket, Repo: p.Repo, Stage: dispatcher.StageRepair},
			Reserved:  reservedTotals(ledger), Reservation: res,
		}
		if binding = dispatcher.HeldBeforeBudget(input); binding != "" {
			return nil
		}
		if input.Settled, err = q.settledFor(tx, cfg, facts.Model, at, facts.History); err != nil {
			return err
		}
		ok, why := dispatcher.Admit(input)
		if !ok {
			binding = why
			return nil
		}
		ledger.Reservations[key] = reservationEntry{
			ProviderCostMicros: res.ProviderCost, RunnerMinutes: res.RunnerMinutes, Spends: reservedSpends(res.Spends),
			TicketID: p.Run.Ticket, Repo: p.Repo, ClaimedAt: at, Attempt: p.Run.Attempt, Stage: dispatcher.StageRepair,
		}
		if err := tx.Set(ledgerRef, ledger); err != nil {
			return err
		}
		return tx.Set(repairRef, pullRepairDoc{Repo: p.Repo, Number: p.Number, RunID: p.Run.RunID,
			Repairs: counted.Repairs + 1, HeadSHA: p.HeadSHA, ClaimedAt: at})
	})
	if err != nil {
		return false, "", fmt.Errorf("claiming a repair of %s#%d: %w", p.Repo, p.Number, err)
	}
	return binding == "", binding, nil
}

// ReleaseRepair drops the slot c's repair holds, leaves its count and keeps why it
// refused its pull request, if it did. A slot booked by a later claim is not c's,
// and is left.
func (q *Queue) ReleaseRepair(ctx context.Context, c dispatcher.Claim, refused string) error {
	key := reservationKey(c.RunID, c.Attempt, dispatcher.StageRepair)
	err := q.client.RunTransaction(ctx, func(_ context.Context, tx *firestore.Transaction) error {
		ledger, err := q.readLedger(tx, q.ledgerRef())
		if err != nil {
			return err
		}
		entry, held := ledger.Reservations[key]
		if !held || !claimTimeMatches(entry.ClaimedAt, c.ClaimedAt) {
			return nil
		}
		if refused != "" {
			repairs, err := tx.Documents(q.client.Collection(pullRepairsCollection).Where("run_id", "==", c.RunID)).GetAll()
			if err != nil {
				return err
			}
			for _, r := range repairs {
				if err := tx.Update(r.Ref, []firestore.Update{{Path: "refused", Value: refused}}); err != nil {
					return err
				}
			}
		}
		return tx.Update(q.ledgerRef(), []firestore.Update{{FieldPath: firestore.FieldPath{"reservations", key}, Value: firestore.Delete}})
	})
	if err != nil {
		return fmt.Errorf("releasing the repair of run %s: %w", c.RunID, err)
	}
	return nil
}

// RunningRepairs lists the repairs holding a slot whose workflow run is known.
func (q *Queue) RunningRepairs(ctx context.Context) ([]dispatcher.RunningRepair, error) {
	ledger, err := q.ledgerOutsideTx(ctx)
	if err != nil {
		return nil, err
	}
	var out []dispatcher.RunningRepair
	for key, entry := range ledger.Reservations {
		if entry.Stage != dispatcher.StageRepair || entry.StageRunURL == "" {
			continue
		}
		out = append(out, dispatcher.RunningRepair{
			Claim: dispatcher.Claim{RunID: reservationRunID(key), Repo: entry.Repo, Stage: entry.Stage,
				Attempt: entry.Attempt, ClaimedAt: entry.ClaimedAt},
			WorkflowRunURL: entry.StageRunURL,
		})
	}
	return out, nil
}
