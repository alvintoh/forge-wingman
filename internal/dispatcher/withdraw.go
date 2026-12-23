package dispatcher

import "context"

// WithdrawnUndelegated is the withdrawal reason recorded when a ticket is open
// but no longer delegated to the configured agent.
const WithdrawnUndelegated = "undelegated"

// withdrawClosed withdraws every run still waiting for a claim whose ticket
// Linear holds completed or canceled, or open and no longer delegated to the
// configured agent, so a ticket closed or taken back after it was queued is
// never built. A Linear or store read that fails withdraws nothing this poll,
// and a run claimed, waiting on the owner, ended or settled is left as it is,
// whatever its ticket's state. The ticket's delegate comes from the state read
// itself, so a delegation after the earlier list is already seen.
func withdrawClosed(ctx context.Context, d Deps) {
	tickets, err := d.Queue.UnclaimedTickets(ctx)
	if err != nil {
		d.Logger.Warn("unclaimedTicketsUnread", "err", err.Error())
		return
	}
	if len(tickets) == 0 {
		return
	}
	states, err := d.TicketStates.TicketStateTypes(ctx, tickets)
	if err != nil {
		d.Logger.Warn("ticketStatesUnread", "err", err.Error())
		return
	}
	reasons := make(map[string]string, len(tickets))
	for _, ticket := range tickets {
		state, ok := states[ticket]
		if !ok || state.StateType == "" {
			continue
		}
		switch {
		case state.StateType == stateTypeCompleted || state.StateType == stateTypeCanceled:
			reasons[ticket] = state.StateType
		case !state.Delegated:
			reasons[ticket] = WithdrawnUndelegated
		}
	}
	if _, err := d.Queue.WithdrawRuns(ctx, reasons, d.Now()); err != nil {
		d.Logger.Warn("runsNotWithdrawn", "tickets", len(reasons), "err", err.Error())
	}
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
