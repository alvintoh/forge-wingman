package dispatcher

import (
	"math"
	"testing"
)

func TestAutoMergeOn(t *testing.T) {
	// rated is thirty PRs of 1000 agent lines each, ownerPerPR of them rewritten.
	rated := func(ownerPerPR int64) []Sample { return samples(scratch, 30, 1000, ownerPerPR) }
	// mixed is eighteen human merges, 100 agent and 30 owner lines each, between
	// which twelve merged by mergedBy add 100 agent lines and none of the owner's.
	mixed := func(mergedBy string) []Sample {
		human := samples(scratch, 18, 100, 30)
		other := sample(scratch, 100, 0, mergedBy)
		var out []Sample
		for i, h := range human {
			out = append(out, h)
			if i < 12 {
				out = append(out, other)
			}
		}
		return out
	}
	for name, tt := range map[string]struct {
		trailing []Sample
		want     AutoMergeDecision
	}{
		"9.8% over thirty is within the guideline": {rated(98), AutoMergeDecision{WithinGuideline: true, Reason: "on", PRs: 30, Rate: 0.098}},
		"exactly the guideline is within it":       {rated(200), AutoMergeDecision{WithinGuideline: true, Reason: "on", PRs: 30, Rate: 0.2}},
		"20.1% is above the guideline":             {rated(201), AutoMergeDecision{Reason: "above-guideline", PRs: 30, Rate: 0.201}},
		"no merged PRs is unmeasured":              {nil, AutoMergeDecision{Reason: "too-few-measured", PRs: 0}},
		"twenty-nine measured PRs is unmeasured":   {samples(scratch, 29, 1000, 0), AutoMergeDecision{Reason: "too-few-measured", PRs: 29}},
		"thirty-one merges read the newest thirty": {joined(rated(0), samples(scratch, 1, 100, 100)), AutoMergeDecision{WithinGuideline: true, Reason: "on", PRs: 30}},
		"self-merged PRs count in the window":      {mixed("wingman[bot]"), AutoMergeDecision{WithinGuideline: true, Reason: "on", PRs: 30, Rate: 0.18}},
		"an unknown merge account counts too":      {mixed(""), AutoMergeDecision{WithinGuideline: true, Reason: "on", PRs: 30, Rate: 0.18}},
		"no agent lines has no rate":               {samples(scratch, 30, 0, 0), AutoMergeDecision{Reason: "no-agent-lines", PRs: 30}},
		"an older PR is not consulted":             {joined(rated(0), samples(scratch, 5, 100, 100)), AutoMergeDecision{WithinGuideline: true, Reason: "on", PRs: 30}},
		"the order is newest first":                {joined(rated(0), []Sample{sample(scratch, 1000, 0, "alvintoh")}), AutoMergeDecision{WithinGuideline: true, Reason: "on", PRs: 30}},
		"the pooled rate weighs lines not PRs":     {joined(samples(scratch, 29, 100, 0), []Sample{sample(scratch, 10000, 1000, "alvintoh")}), AutoMergeDecision{WithinGuideline: true, Reason: "on", PRs: 30, Rate: 1000.0 / 12900}},
	} {
		t.Run(name, func(t *testing.T) {
			got := AutoMergeOn(Evidence{Trailing: tt.trailing})
			if got.WithinGuideline != tt.want.WithinGuideline || got.Reason != tt.want.Reason || got.PRs != tt.want.PRs ||
				math.Abs(got.Rate-tt.want.Rate) > 1e-9 {
				t.Fatalf("AutoMergeOn = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestAutoMergeOnThirtyMergesWithAnUnmeasuredCommitIsTooFewMeasured(t *testing.T) {
	window := samples(scratch, 30, 1000, 0)
	window[3].UnmeasuredCommits = 1
	if got := AutoMergeOn(Evidence{Trailing: window}); got.Reason != AutoMergeReasonTooFewMeasured || got.PRs != 30 || got.WithinGuideline {
		t.Fatalf("AutoMergeOn = %+v, want too-few-measured over 30 PRs", got)
	}
}

func TestAutoMergeDecisionLogsOnlyWhatWasMeasured(t *testing.T) {
	for name, tt := range map[string]struct {
		d         AutoMergeDecision
		evaluated bool
		rate      string
	}{
		"a rate":                           {AutoMergeDecision{Reason: AutoMergeReasonAboveGuideline, Rate: 0.1234}, true, "12.3%"},
		"no agent lines":                   {AutoMergeDecision{Reason: AutoMergeReasonNoAgentLines, Rate: math.Inf(1)}, true, "no agent lines"},
		"too few measured, no agent lines": {AutoMergeDecision{Reason: AutoMergeReasonTooFewMeasured, Rate: math.Inf(1)}, true, "no agent lines"},
		"the switch off":                   {AutoMergeDecision{Reason: AutoMergeReasonSwitchOff}, false, "0.0%"},
		"a switch that cannot be read":     {AutoMergeDecision{Reason: AutoMergeReasonSwitchUnread}, false, "0.0%"},
		"unreadable":                       {AutoMergeDecision{Reason: AutoMergeReasonEvidenceUnread}, false, "0.0%"},
	} {
		t.Run(name, func(t *testing.T) {
			if got := tt.d.Evaluated(); got != tt.evaluated {
				t.Errorf("Evaluated = %v, want %v", got, tt.evaluated)
			}
			if got := tt.d.RateText(); got != tt.rate {
				t.Errorf("RateText = %q, want %q", got, tt.rate)
			}
		})
	}
}
