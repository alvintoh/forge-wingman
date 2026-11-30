package dispatcher

import "context"

// startTicket moves a claimed run's ticket In Progress and records the state the
// ticket held before the claim, which a requeue or an abandon restores it to. A
// failed Linear write is logged here, once, with the reason, and never fails the
// poll or withholds the dispatch: the board's state is not worth a run's start.
func startTicket(ctx context.Context, d Deps, claim Claim) {
	prior, err := d.TicketStates.StartTicket(ctx, claim.RunID)
	if err != nil {
		d.Logger.Warn("ticketStateNotSet", "run", claim.RunID, "err", err.Error())
		return
	}
	if prior == "" {
		return
	}
	if err := d.Queue.RecordTicketState(ctx, claim.RunID, prior); err != nil {
		d.Logger.Warn("ticketStateNotRecorded", "run", claim.RunID, "err", err.Error())
	}
}

// restoreTicket puts a requeued or abandoned ticket back to the state it held
// before its claim. A Linear write that fails is logged here, once, with the
// reason, and never withholds the requeue or the abandon.
func restoreTicket(ctx context.Context, d Deps, ticketID, stateID string) {
	if stateID == "" {
		return
	}
	if err := d.TicketStates.RestoreTicket(ctx, ticketID, stateID); err != nil {
		d.Logger.Warn("ticketStateNotRestored", "ticket", ticketID, "err", err.Error())
	}
}
