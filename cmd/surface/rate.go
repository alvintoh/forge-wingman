package main

import (
	"math"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
)

// rateNoAgentLines is what a rate over none of the agent's lines prints as.
const rateNoAgentLines = "no agent lines"

// rateNoRate is what a window prints where it holds fewer PRs than it asks for:
// the trailing rate is not shown until its window is full.
const rateNoRate = "no rate"

// linesRateText is rateText for a rate pooled over agentLines of the agent's:
// with none there is nothing measured, whatever the rate reads.
func linesRateText(agentLines int64, rate float64) string {
	if agentLines <= 0 {
		return rateNoAgentLines
	}
	return rateText(rate)
}

// rateText is the rewrite rate as the endpoint prints it: a percentage, or the
// words for a rate measured over none of the agent's lines at all, which is
// +Inf and has no percentage to print.
func rateText(rate float64) string {
	if math.IsInf(rate, 1) {
		return rateNoAgentLines
	}
	return dispatcher.PercentText(rate) + "%"
}

// rateUnmeasuredCommit is what an open PR's rate reads while a commit of its
// head has no line count, since the lines it holds would undercount the change.
const rateUnmeasuredCommit = "unmeasured commit"

// openPRRate is an open PR's rate as the view serves it: the merged helpers'
// rate from the lines measured so far, or the unmeasured words with no value
// while a commit of its head has none.
func openPRRate(pr dispatcher.OpenRewrite) (string, *float64) {
	if pr.UnmeasuredCommits > 0 {
		return rateUnmeasuredCommit, nil
	}
	rate := dispatcher.Rewrite{AgentLines: pr.AgentLines, OwnerLines: pr.OwnerLines}.Rate()
	return linesRateText(pr.AgentLines, rate), linesRateNumber(pr.AgentLines, rate)
}

// linesRateNumber is linesRateText as the fraction a chart plots, null for no agent lines.
func linesRateNumber(agentLines int64, rate float64) *float64 {
	if agentLines <= 0 {
		return nil
	}
	return rateNumber(rate)
}

// rateNumber is rateText as the fraction a chart plots (0.582 for "58.2%"), null for +Inf.
func rateNumber(rate float64) *float64 {
	if math.IsInf(rate, 1) {
		return nil
	}
	return &rate
}
