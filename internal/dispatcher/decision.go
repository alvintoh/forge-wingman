package dispatcher

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/alvintoh/forge-wingman/internal/runner"
)

// defaultDecisionTimeout is how long a run waits on an owner decision before
// the dispatcher stops it as waiting-on-owner, used when Config names none.
const defaultDecisionTimeout = 24 * time.Hour

// WaitingRun is one run parked on a decision, as a poll reads it: the last
// decision it has not answered, its session, and what has been said so far.
type WaitingRun struct {
	RunID    string
	Decision runner.Decision
	// SessionID is the session the decision was asked in, empty until posted.
	SessionID string
	AskedAt   time.Time
	PostedAt  time.Time
	// Reply is the owner's latest reply text, empty when none has arrived.
	Reply     string
	RepliedAt time.Time
	RunURL    string
	// Index is the decision's position on the row, 1-based, so a second
	// question on one run names a different notice.
	Index int
}

// ProvisionalRun is a run holding a decision auto-pilot settled whose question
// has not been posted.
type ProvisionalRun struct {
	RunID    string
	Decision runner.Decision
	// Taken is the label of the option auto-pilot took.
	Taken string
	// Index is the decision's position on the row, 1-based.
	Index int
	// Reply is the owner's reply to the posted decision, empty when none has arrived.
	Reply     string
	RepliedAt time.Time
}

// ErrRunNotEnded is what a supersede returns for a run that is still to run or
// in flight, or withdrawn until its ticket is delegated again, which a later
// poll retries.
var ErrRunNotEnded = errors.New("run has not ended")

// ErrReplyUnusable is what a supersede returns for a reply that can never be
// acted on, so the poll clears it instead of failing on it again.
var ErrReplyUnusable = errors.New("the reply cannot be acted on")

// Decisions is the store's decision surface as a poll reads and writes it.
type Decisions interface {
	// Waiting lists the runs parked on a decision.
	Waiting(ctx context.Context) ([]WaitingRun, error)
	// Answer writes the chosen option and returns the run to the queue.
	Answer(ctx context.Context, runID, answer string, at time.Time) error
	// Posted stamps the decision as asked in a session.
	Posted(ctx context.Context, runID, sessionID string, at time.Time) error
	// StopWaiting ends a wait unanswered, recording the waiting-on-owner stop.
	StopWaiting(ctx context.Context, runID string, d runner.Decision, at time.Time) error
	// Session reads the Linear agent session a ticket's delegation marked.
	Session(ctx context.Context, ticketID string) (string, error)
	// ProvisionalUnposted lists the runs holding a provisional decision not yet posted.
	ProvisionalUnposted(ctx context.Context) ([]ProvisionalRun, error)
	// PostedProvisional stamps a run's first unposted provisional decision as asked in a session.
	PostedProvisional(ctx context.Context, runID, sessionID string, at time.Time) error
	// ProvisionalReplied lists the runs whose provisional decision the owner replied to and has not confirmed.
	ProvisionalReplied(ctx context.Context) ([]ProvisionalRun, error)
	// ConfirmProvisional stamps a provisional decision as confirmed by the owner.
	ConfirmProvisional(ctx context.Context, runID string, index int, repliedAt, at time.Time) error
	// ClearProvisionalReply drops a run's replied mark when the reply read at repliedAt is still the latest.
	ClearProvisionalReply(ctx context.Context, runID string, repliedAt time.Time) error
	// Supersede answers a provisional decision with the owner's choice and queues the run again.
	Supersede(ctx context.Context, runID string, index int, repliedAt time.Time, answer string, at time.Time) error
}

// Elicitor asks the owner a decision in a run's Linear agent session.
type Elicitor interface {
	Elicit(ctx context.Context, sessionID string, d runner.Decision) error
	// ElicitProvisional posts a decision auto-pilot already settled, naming the option taken.
	ElicitProvisional(ctx context.Context, sessionID string, d runner.Decision, taken string) error
}

// decisionTimeout is c's configured wait, or the default when unset.
func (c Config) decisionTimeout() time.Duration {
	if c.DecisionTimeout <= 0 {
		return defaultDecisionTimeout
	}
	return c.DecisionTimeout
}

// postDecisions settles every run parked on a decision: the post that asks it,
// the answer that resumes the run, the re-ask of a reply matching no option,
// and the deadline that stops it, then posts each provisional decision once. It
// runs at the poll's end, before the notices, so a stop it raises this poll is
// notified in the same poll.
func postDecisions(ctx context.Context, d Deps, c Config) error {
	waiting, err := d.Decisions.Waiting(ctx)
	if err != nil {
		return err
	}
	at := d.Now()
	var errs []error
	for _, w := range waiting {
		if err := decide(ctx, d, c, w, at); err != nil {
			errs = append(errs, err)
		}
	}
	provisional, err := d.Decisions.ProvisionalUnposted(ctx)
	if err != nil {
		errs = append(errs, err)
	}
	for _, p := range provisional {
		if err := postProvisional(ctx, d, p, at); err != nil {
			errs = append(errs, err)
		}
	}
	replied, err := d.Decisions.ProvisionalReplied(ctx)
	if err != nil {
		errs = append(errs, err)
	}
	for _, p := range replied {
		if err := decideProvisional(ctx, d, p, at); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// decide settles one waiting run, in this order: a stored time more than
// checksStartedInFutureAfter ahead of the clock is bad data, so the run stops
// rather than counting a deadline from it; a reply newer than the post is
// matched (a match resumes, a miss re-asks the same options and never guesses);
// no reply past the deadline stops the run; otherwise an unposted decision is
// posted.
func decide(ctx context.Context, d Deps, c Config, w WaitingRun, at time.Time) error {
	if decisionTimeAhead(w, at) {
		d.Logger.Warn("decisionTimeInFuture", "run", w.RunID,
			"asked_at", w.AskedAt, "posted_at", w.PostedAt, "replied_at", w.RepliedAt)
		return stopWaiting(ctx, d, w, at)
	}
	switch {
	case w.RepliedAt.After(w.PostedAt):
		opt, ok := w.Decision.Match(w.Reply)
		if !ok {
			d.Logger.Info("decisionReplyUnmatched", "run", w.RunID)
			return postDecision(ctx, d, w, at)
		}
		if err := d.Decisions.Answer(ctx, w.RunID, opt.Label, at); err != nil {
			return err
		}
		d.Logger.Info("decisionAnswered", "run", w.RunID, "choice", opt.Value)
		return nil
	case at.After(deadline(w, c.decisionTimeout())):
		return stopWaiting(ctx, d, w, at)
	case w.PostedAt.IsZero():
		return postDecision(ctx, d, w, at)
	}
	return nil
}

// decisionTimeAhead reports whether any stored decision time sits more than
// checksStartedInFutureAfter ahead of now.
func decisionTimeAhead(w WaitingRun, now time.Time) bool {
	return beyondClockTolerance(w.AskedAt, now) ||
		beyondClockTolerance(w.PostedAt, now) ||
		beyondClockTolerance(w.RepliedAt, now)
}

// deadline is when an unanswered run stops: the last thing said — the question
// asked, the question posted, or the owner's latest reply — plus the configured
// wait. Measuring from the last word keeps an owner mid-conversation, and one
// whose question only reached them late, from being cut off by a window that
// began before they or it spoke.
func deadline(w WaitingRun, timeout time.Duration) time.Time {
	from := w.AskedAt
	if w.PostedAt.After(from) {
		from = w.PostedAt
	}
	if w.RepliedAt.After(from) {
		from = w.RepliedAt
	}
	return from.Add(timeout)
}

// postDecision asks the run's decision in its agent session, once. A missing
// session or a refused post leaves it unposted for the next poll; the deadline
// still stops the run, so nothing hangs silently.
func postDecision(ctx context.Context, d Deps, w WaitingRun, at time.Time) error {
	session, err := d.Decisions.Session(ctx, w.RunID)
	if err != nil {
		return err
	}
	if session == "" {
		d.Logger.Warn("decisionSessionMissing", "run", w.RunID)
		return nil
	}
	if err := d.Elicit.Elicit(ctx, session, w.Decision); err != nil {
		d.Logger.Warn("decisionElicitFailed", "run", w.RunID, "err", err.Error())
		return nil
	}
	if err := d.Decisions.Posted(ctx, w.RunID, session, at); err != nil {
		return err
	}
	d.Logger.Info("decisionPosted", "run", w.RunID, "options", len(w.Decision.Options))
	return nil
}

// postProvisional posts a provisional decision in the run's agent session, once.
// A missing session or a refused post leaves it unposted for the next poll.
func postProvisional(ctx context.Context, d Deps, p ProvisionalRun, at time.Time) error {
	session, err := d.Decisions.Session(ctx, p.RunID)
	if err != nil {
		return err
	}
	if session == "" {
		d.Logger.Warn("decisionSessionMissing", "run", p.RunID)
		return nil
	}
	if err := d.Elicit.ElicitProvisional(ctx, session, p.Decision, p.Taken); err != nil {
		d.Logger.Warn("decisionElicitFailed", "run", p.RunID, "err", err.Error())
		return nil
	}
	if err := d.Decisions.PostedProvisional(ctx, p.RunID, session, at); err != nil {
		return err
	}
	d.Logger.Info("decisionPosted", "run", p.RunID, "options", len(p.Decision.Options), "provisional", true)
	return nil
}

// decideProvisional settles the owner's reply to a provisional decision: the
// option auto-pilot took confirms it and starts nothing, another option
// supersedes the run, and a reply naming no option is logged once and left as is. A run still
// in flight keeps its reply for the next poll.
func decideProvisional(ctx context.Context, d Deps, p ProvisionalRun, at time.Time) error {
	opt, ok := p.Decision.Match(p.Reply)
	if !ok {
		d.Logger.Info("provisionalReplyUnmatched", "run", p.RunID)
		return d.Decisions.ClearProvisionalReply(ctx, p.RunID, p.RepliedAt)
	}
	if opt.Label == p.Taken {
		if err := d.Decisions.ConfirmProvisional(ctx, p.RunID, p.Index, p.RepliedAt, at); err != nil {
			return err
		}
		d.Logger.Info("provisionalConfirmed", "run", p.RunID, "choice", opt.Value)
		return nil
	}
	if err := d.Decisions.Supersede(ctx, p.RunID, p.Index, p.RepliedAt, opt.Label, at); err != nil {
		switch {
		case errors.Is(err, ErrRunNotEnded):
			d.Logger.Debug("provisionalSupersedeDeferred", "run", p.RunID)
			return nil
		case errors.Is(err, ErrReplyUnusable):
			d.Logger.Info("provisionalReplyUnusable", "run", p.RunID)
			return d.Decisions.ClearProvisionalReply(ctx, p.RunID, p.RepliedAt)
		}
		return err
	}
	d.Logger.Info("provisionalSuperseded", "run", p.RunID, "choice", opt.Value)
	return nil
}

// stopWaiting ends an unanswered run: it raises one Create-only notice carrying
// the decision, then records the waiting-on-owner stop. The notice's id carries
// the decision, so a second question on one run raises its own. A raise that
// failed leaves the run waiting, so the next poll raises it again rather than
// stopping the run with no notice at all.
func stopWaiting(ctx context.Context, d Deps, w WaitingRun, at time.Time) error {
	n := Notice{ID: waitingNoticeID(w.RunID, w.Index), Class: string(runner.StopWaitingOnOwner), Link: w.RunURL}
	if err := d.Notices.Raise(ctx, n, at); err != nil {
		return fmt.Errorf("raising the waiting-on-owner notice for run %s: %w", w.RunID, err)
	}
	if err := d.Decisions.StopWaiting(ctx, w.RunID, w.Decision, at); err != nil {
		return err
	}
	d.Logger.Info("decisionTimedOut", "run", w.RunID, "notice", n.ID)
	return nil
}

// waitingNoticeID names the one notice a run's nth decision raises when it goes
// unanswered.
func waitingNoticeID(runID string, index int) string {
	return "waiting-" + runID + "#" + strconv.Itoa(index)
}
