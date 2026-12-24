package dispatcher

import (
	"context"
	"strings"
	"time"

	"github.com/alvintoh/forge-wingman/internal/providers"
)

// deferralCallTimeout bounds one call a deferred run's ticket post makes: the
// session read, the thought and the record each get their own, so a slow call
// spends only its own budget. deferralPhaseTimeout bounds the phase as a whole,
// so a backlog of deferred runs holds later phase work to a known wait; a run
// the phase does not reach is told on a later poll.
const (
	deferralCallTimeout  = 5 * time.Second
	deferralPhaseTimeout = 30 * time.Second
)

// Teller tells a run's Linear agent session something in words, as a thought
// activity the owner reads on the ticket.
type Teller interface {
	Tell(ctx context.Context, sessionID, body string) error
}

// conditionWords names, in the ticket's words, a condition that withholds a
// build and is not a budget ceiling. A failed read and a blocker are answered
// before the lookup, so neither has an entry, and neither has a paused project,
// which never holds a planned ticket's build.
var conditionWords = map[string]string{
	ConditionCircuitBreaker: "the circuit breaker to clear",
	ConditionConcurrency:    "a concurrency slot",
	ConditionLargeCap:       "a size-L run slot",
	ConditionPlatformCap:    "the platform's concurrent-job limit to free up",
	ConditionPrivateOptIn:   "the plan's private-repository opt-in to be granted",
	ConditionRepoCap:        "a run slot in its repository",
	ConditionRepoOverlap:    "a run in flight to stop writing the same files",
	ConditionReviewWIP:      "the review queue to empty",
	CeilingGoUsage:          "the plan's usage window to reset",
	CeilingProviderHalted:   "the provider to be enabled",
}

// tellDeferrals tells each run whose build this poll deferred why, in its
// ticket's agent session: a ceiling as the Slack deferral notice names it, a
// blocker by its ticket, and peak hours by the UTC hour the run's peak window
// ends. A run yet to plan posts nothing, since its ticket is not In Progress;
// neither does a failed read. A condition already told posts nothing, and the
// condition told is recorded on the run row. The posts run serially after the
// poll's dispatch, each call bounded on its own and the phase bounded as a
// whole, so a slow one delays later phase work by at most that budget and never
// a claim's dispatch; a failed post or record is logged with the run and the
// condition.
func tellDeferrals(ctx context.Context, d Deps, deferrals []Deferral) {
	for _, dfr := range deferrals {
		if dfr.Stage != StageBuild || dfr.Words == "" || dfr.Ceiling == dfr.Told {
			continue
		}
		if ctx.Err() != nil {
			// The phase's budget is spent: this run is told on a later poll.
			d.Logger.Info("deferralUntold", "run", dfr.RunID, "condition", dfr.Ceiling)
			continue
		}
		tellDeferral(ctx, d, dfr)
	}
}

// tellDeferral tells one deferred run's ticket what it waits for. Each call it
// makes is bounded on its own, so a slow post never starves the record that
// follows it and makes the ticket be told twice.
func tellDeferral(ctx context.Context, d Deps, dfr Deferral) {
	session, ok := deferralSession(ctx, d, dfr)
	if !ok {
		return
	}
	if session == "" {
		// Nothing to post in, and no reason to ask every poll: the condition is
		// recorded as handled, so it is logged once.
		if recordDeferralTold(ctx, d, dfr) {
			d.Logger.Info("deferralSessionMissing", "run", dfr.RunID, "condition", dfr.Ceiling)
		}
		return
	}
	postCtx, cancel := context.WithTimeout(ctx, deferralCallTimeout)
	err := d.Teller.Tell(postCtx, session, dfr.Words)
	cancel()
	if err != nil {
		d.Logger.Warn("deferralTellFailed", "run", dfr.RunID, "condition", dfr.Ceiling, "err", err.Error())
		return
	}
	if !recordDeferralTold(ctx, d, dfr) {
		return
	}
	d.Logger.Info("deferralTold", "run", dfr.RunID, "condition", dfr.Ceiling)
}

// deferralSession reads the run's agent session, bounded, reporting ok false
// when the read failed: the condition is then left untold for a later poll.
func deferralSession(ctx context.Context, d Deps, dfr Deferral) (session string, ok bool) {
	readCtx, cancel := context.WithTimeout(ctx, deferralCallTimeout)
	defer cancel()
	session, err := d.Decisions.Session(readCtx, dfr.RunID)
	if err != nil {
		d.Logger.Warn("deferralSessionUnread", "run", dfr.RunID, "condition", dfr.Ceiling, "err", err.Error())
		return "", false
	}
	return session, true
}

// recordDeferralTold records the condition as told, bounded, reporting whether
// it was: a failed record is logged and the run may be told once more.
func recordDeferralTold(ctx context.Context, d Deps, dfr Deferral) bool {
	writeCtx, cancel := context.WithTimeout(ctx, deferralCallTimeout)
	defer cancel()
	if err := d.Queue.RecordDeferralTold(writeCtx, dfr.RunID, dfr.Ceiling); err != nil {
		d.Logger.Warn("deferralToldNotRecorded", "run", dfr.RunID, "condition", dfr.Ceiling, "err", err.Error())
		return false
	}
	return true
}

// holdLabelWords is what a build waiting for the owner's hold label to be
// removed is told.
const holdLabelWords = "Build held: waiting for the " + holdTicketLabel + " label to be removed."

// deferralBody is what a ticket's session is told the run waits for, empty for
// a deferral nothing is to be told about.
func deferralBody(binding string, tier claimTier, rel Relations, model string, now time.Time, minutes int64) string {
	switch binding {
	case ConditionEstimateFailed, ConditionModelsUnchecked, ConditionDelegationUnread:
		return ""
	case ConditionBlocked:
		return blockerWords(rel)
	case ConditionPeakHours:
		if end, ok := peakWindowEnd(model, now, minutes); ok {
			return "Build held: waiting for peak hours to end at " + end.UTC().Format("15:04") + " UTC."
		}
		return "Build held: waiting for peak hours to pass."
	}
	if name := ceilingName(tier.budget, binding); name != "" {
		return "Build held: waiting for " + name + " to reset."
	}
	if words, ok := conditionWords[binding]; ok {
		return "Build held: waiting for " + words + "."
	}
	return "Build held: waiting on " + binding + "."
}

// blockerWords names what blocks the build: the open blocked-by issues when the
// poll read them, else the related tickets, in either direction, one of whose
// runs is in flight and holds it.
func blockerWords(rel Relations) string {
	if len(rel.BlockedByOpen) > 0 {
		return "Build held: blocked by " + strings.Join(rel.BlockedByOpen, ", ") + "."
	}
	if ids := append(append([]string{}, rel.BlockedBy...), rel.Blocks...); len(ids) > 0 {
		return "Build held: waiting for the run in flight on a related ticket (" + strings.Join(ids, ", ") + ") to finish."
	}
	return "Build held: waiting for the run in flight on a related ticket to finish."
}

// peakWindowEnd is the end of the last peak window the run's estimate touches,
// read for its own model's rate card.
func peakWindowEnd(model string, now time.Time, minutes int64) (time.Time, bool) {
	rates, _ := providers.RatesFor(model)
	if rates.Peak == nil {
		return time.Time{}, false
	}
	return rates.Peak.WindowEnd(now, time.Duration(minutes)*time.Minute)
}
