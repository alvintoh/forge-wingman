package dispatcher

import (
	"context"
	"strconv"
	"time"
)

// The windows after which a claim that has reported nothing is abandoned. Each
// must exceed the sum of timeout-minutes across that stage's whole workflow
// chain, never just the model job's, or the sweep abandons a run still live in
// check or pr. Build: ticket 10 + model 120 + check 45 + gate repair 35 + second
// check 45 + pr-meta 10 + clash repair 35, which the shots job's 15 runs beside +
// pr 10 + record 10 = 320. Plan: ticket 10 + model 120 + record-plan-stage 10 =
// 140. Repair: ticket 10 + repair-pull 10 + clash repair 35 + repair-push 10 = 65,
// and run.yml's concurrency group keeps a second repair of a pull request from
// running beside a first that outlived its slot. Each adds 30 minutes for Actions
// queueing; detection lags by up to the gap between scheduled polls on top: at most
// PollInterval on this schedule.
const (
	buildAbandonWindow  = 350 * time.Minute
	planAbandonWindow   = 170 * time.Minute
	repairAbandonWindow = 95 * time.Minute

	abandonedClass     = "abandoned:"
	abandonedNoticeKey = "abandoned-"
)

// AbandonWindows is how long a claim of each stage may go unrecorded before the
// sweep abandons it. A single-stage claim, which plans and builds in one job,
// takes the build window.
type AbandonWindows struct {
	Plan   time.Duration
	Build  time.Duration
	Repair time.Duration
}

// For is the window of a claim at stage.
func (w AbandonWindows) For(stage string) time.Duration {
	switch stage {
	case StagePlan:
		return w.Plan
	case StageRepair:
		return w.Repair
	}
	return w.Build
}

// Abandoned is a claim the sweep flipped: a run whose dispatch reached GitHub
// and never reported back.
type Abandoned struct {
	RunID  string
	Ticket string
	Repo   string
	Stage  string
	// Attempt is how many times the ticket had been requeued when it was claimed.
	Attempt int
	// TicketState is the Linear state the ticket held before the claim, empty
	// when the claim moved none, which the sweep puts the ticket back to.
	TicketState string
}

// Sweeper flips claims that outlived their stage's window to abandoned,
// dropping their ledger reservations, and reports each one it flipped. A claim
// whose run recorded an outcome is left alone, and a run already flipped is not
// reported again. It also drops, without flipping any row, every reservation
// past its window whose run row has settled.
type Sweeper interface {
	SweepAbandoned(ctx context.Context, now time.Time, w AbandonWindows) ([]Abandoned, error)
}

// sweepAbandoned abandons every claim past its window, which also raises the
// run's notice in the same transaction. The notice is not counted toward the
// circuit breaker: a dead runner is not a credential or allowance fault. Each
// abandoned ticket is put back to the state it held before the claim, since the
// run it was claimed for will not report anything more.
func sweepAbandoned(ctx context.Context, d Deps) error {
	abandoned, err := d.Queue.SweepAbandoned(ctx, d.Now(), AbandonWindows{Plan: planAbandonWindow, Build: buildAbandonWindow, Repair: repairAbandonWindow})
	for _, a := range abandoned {
		d.Logger.Warn("runAbandoned", "run", a.RunID, "stage", a.Stage, "attempt", a.Attempt)
		restoreTicket(ctx, d, a.Ticket, a.TicketState)
	}
	return err
}

// Notice is the notice the sweep raises for the run, keyed by run and attempt so
// a run is announced once. Its class names the run and, when it is a different
// string, the ticket, then the command that requeues the run; all of it is ids,
// never text a ticket wrote.
func (a Abandoned) Notice() Notice {
	class := abandonedClass + a.RunID
	if a.Ticket != a.RunID {
		class += " ticket " + a.Ticket
	}
	class += " requeue with: runner requeue -run-id " + a.RunID
	return Notice{ID: abandonedNoticeKey + a.RunID + "-" + strconv.Itoa(a.Attempt), Class: class, Link: a.link()}
}

// link is the repository's Actions page: a claimed row's run_url names the run
// that recorded an earlier outcome, never the one in flight, whose address is
// kept on the ledger's reservation entry and nowhere on the row.
func (a Abandoned) link() string {
	if a.Repo == "" {
		return ""
	}
	return "https://github.com/" + a.Repo + "/actions"
}
