package dispatcher

import (
	"fmt"
	"math"
)

// The reasons the switch and the rate report, stable so a log line and a view
// can be counted by them. The rate's own reasons are information: the rate is a
// guideline and holds nothing.
const (
	// AutoMergeReasonOn is a rate at or under the guideline over a full measured
	// window of merged PRs.
	AutoMergeReasonOn = "on"
	// AutoMergeReasonSwitchOff is the owner's switch being off.
	AutoMergeReasonSwitchOff = "switch-off"
	// AutoMergeReasonRepositoryOff is the owner's choice for the repository
	// being off or never saved, while the switch is on. The Autonomy view, which
	// covers every repository, reports it when no repository's choice is on.
	AutoMergeReasonRepositoryOff = "repository-off"
	// AutoMergeReasonSwitchUnread is the owner's switch being unreadable. pr-meta
	// takes the switch as a boolean and reports a failed read as a warning before
	// it reads the rate; the surface, which reads the switch itself, reports it
	// as the reason auto-merge is off.
	AutoMergeReasonSwitchUnread = "switch-unread"
	// AutoMergeReasonEscaped is an auto-merged PR the owner's review never read: one
	// a later merge reverted or named as fixed, which holds auto-merge off until the
	// owner switches it on again.
	AutoMergeReasonEscaped = "escaped"
	// AutoMergeReasonTooFewMeasured is fewer than TrailingPRs merged PRs, or one with an unmeasured commit.
	AutoMergeReasonTooFewMeasured = "too-few-measured"
	// AutoMergeReasonNoAgentLines is a window whose PRs carry no agent lines, so no rate exists.
	AutoMergeReasonNoAgentLines = "no-agent-lines"
	// AutoMergeReasonAboveGuideline is a rewrite rate over the guideline, which is
	// shown and holds nothing.
	AutoMergeReasonAboveGuideline = "above-guideline"
	// AutoMergeReasonEvidenceUnread is evidence that could not be read.
	AutoMergeReasonEvidenceUnread = "evidence-unread"
)

// RepositoryOffWords says a repository's choice is off, in the PR body, the
// review comment and the inbox alike.
const RepositoryOffWords = "the owner's auto-merge choice for this repository is off"

// AutoMergeDecision is the rewrite rate's standing over the trailing window:
// where it sits against the guideline and what it was read from.
type AutoMergeDecision struct {
	// WithinGuideline is whether the rate is at or under the guideline: exactly at
	// it counts as within.
	WithinGuideline bool
	// Reason is one of the AutoMerge reason tokens, the rate's own where it was read.
	Reason string
	// PRs is how many merged PRs the window held.
	PRs  int
	Rate float64
}

// Evaluated reports whether the rate was read from evidence: a switch that was
// off, a switch that could not be read and evidence that could not be read leave
// it unread.
func (d AutoMergeDecision) Evaluated() bool {
	switch d.Reason {
	case AutoMergeReasonSwitchOff, AutoMergeReasonSwitchUnread, AutoMergeReasonEvidenceUnread:
		return false
	}
	return true
}

// RateText is the rate as a percentage, or "no agent lines" where the window has
// none.
func (d AutoMergeDecision) RateText() string {
	if d.Reason == AutoMergeReasonNoAgentLines || math.IsInf(d.Rate, 0) {
		return "no agent lines"
	}
	return fmt.Sprintf("%.1f%%", d.Rate*100)
}

// AutoMergeOn reads the rate's standing over the newest TrailingPRs merged PRs,
// newest first, whoever merged them: whether they are all measured and carry
// agent lines, and whether they rewrite at most the guideline.
func AutoMergeOn(ev Evidence) AutoMergeDecision {
	window := ev.Window(TrailingPRs)
	lines := Lines(window)
	d := AutoMergeDecision{PRs: len(window), Rate: lines.Rate()}
	switch {
	case !allMeasured(window) || len(window) < TrailingPRs:
		d.Reason = AutoMergeReasonTooFewMeasured
	case lines.AgentLines <= 0:
		d.Reason = AutoMergeReasonNoAgentLines
	case d.Rate > RateGuideline:
		d.Reason = AutoMergeReasonAboveGuideline
	default:
		d.Reason, d.WithinGuideline = AutoMergeReasonOn, true
	}
	return d
}

// allMeasured reports whether every PR of window has all its commits measured: a
// PR with an unmeasured commit undercounts the rate, so a window holding one
// measures nothing.
func allMeasured(window []Sample) bool {
	for _, s := range window {
		if s.UnmeasuredCommits > 0 {
			return false
		}
	}
	return true
}
