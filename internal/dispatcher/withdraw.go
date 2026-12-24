package dispatcher

import "context"

// WithdrawnUndelegated is the withdrawal reason recorded when a ticket is open
// but no longer delegated to the configured agent.
const WithdrawnUndelegated = "undelegated"

// withdrawWaiting withdraws every run still waiting for a claim whose ticket
// Linear holds completed or canceled, or open and no longer delegated to the
// configured agent. The delegate comes from the state read itself, so a ticket
// delegated after the poll listed its issues keeps its run. A read that fails
// withdraws nothing.
//
// It reports what the claim walk may act on: true for a run whose ticket was
// read, false for one whose withdrawal could not be written. A run whose ticket
// was not read is absent.
func withdrawWaiting(ctx context.Context, d Deps) map[string]bool {
	tickets, err := d.Queue.UnclaimedTickets(ctx)
	if err != nil {
		d.Logger.Warn("unclaimedTicketsUnread", "err", err.Error())
		return nil
	}
	if len(tickets) == 0 {
		return nil
	}
	states, err := d.TicketStates.TicketStateTypes(ctx, tickets)
	if err != nil {
		d.Logger.Warn("ticketStatesUnread", "err", err.Error())
		return nil
	}
	cleared := make(map[string]bool, len(tickets))
	reasons := make(map[string]string, len(tickets))
	for _, ticket := range tickets {
		state := states[ticket]
		if state.StateType == "" {
			continue
		}
		cleared[ticket] = true
		switch {
		case state.StateType == stateTypeCompleted || state.StateType == stateTypeCanceled:
			reasons[ticket] = state.StateType
		case !state.Delegated:
			reasons[ticket] = WithdrawnUndelegated
		}
	}
	if len(reasons) == 0 {
		return cleared
	}
	if _, err := d.Queue.WithdrawRuns(ctx, reasons, d.Now()); err != nil {
		d.Logger.Warn("runsNotWithdrawn", "tickets", len(reasons), "err", err.Error())
		for ticket := range reasons {
			cleared[ticket] = false
		}
	}
	return cleared
}

// requeueReopened returns the run of an already-queued ticket to the queue
// when that run was withdrawn: Delegated lists only open tickets, so a withdrawn
// run's ticket in the list was delegated and open again. Any other run is
// logged as already queued.
func requeueReopened(ctx context.Context, d Deps, q Queued, withdrawn bool) error {
	if withdrawn {
		requeued, err := d.Queue.RequeueReopened(ctx, q.RunID, d.Now())
		if err != nil {
			return err
		}
		if requeued {
			d.Logger.Info("withdrawnRunRequeued", "run", q.RunID)
			return nil
		}
	}
	d.Logger.Info("ticketAlreadyQueued", "run", q.RunID, "repo", q.Repo, "priority", q.Priority)
	return nil
}
