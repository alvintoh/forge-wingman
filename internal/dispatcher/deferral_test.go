package dispatcher

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// plannedConfig is buildConfig with two-stage dispatch on, the configuration a
// planned run waits for its build in.
func plannedConfig() Config {
	c := buildConfig
	c.TwoStage = true
	return c
}

// plannedPeakConfig is plannedConfig with a default model that prices peak
// hours.
func plannedPeakConfig() Config {
	c := peakConfig()
	c.TwoStage = true
	return c
}

// deferralPollDeps is pollDeps with a teller and decision store the test keeps
// hold of.
func deferralPollDeps(q *fakeQueue, sessions map[string]string) (Deps, *fakeTeller) {
	teller := &fakeTeller{}
	deps := pollDeps(fakeSource{}, q, &fakeWorkflow{})
	deps.Teller = teller
	deps.Decisions = &fakeDecisions{sessions: sessions}
	return deps, teller
}

func TestPollTellsAPlannedBuildTheCeilingAndRecordsIt(t *testing.T) {
	q := &fakeQueue{
		candidates: []Candidate{{RunID: "FRG-1", Repo: "octo/scratch", Size: "M", Stage: StageBuild, Priority: 1}},
		bindings:   map[string]string{"FRG-1": CeilingCash},
	}
	d, teller := deferralPollDeps(q, map[string]string{"FRG-1": "session-1"})
	res, err := Poll(context.Background(), d, plannedConfig())
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Deferrals) != 1 || res.Deferrals[0].Stage != StageBuild || res.Deferrals[0].Words == "" {
		t.Fatalf("deferrals = %+v, want the build deferred with words", res.Deferrals)
	}
	if len(teller.calls) != 1 || teller.calls[0].sessionID != "session-1" {
		t.Fatalf("told %+v, want one thought in the ticket's session", teller.calls)
	}
	if body := teller.calls[0].body; !strings.Contains(body, "its cash ceiling") {
		t.Fatalf("body = %q, want the ceiling the deferral notice names", body)
	}
	if len(q.tolds) != 1 || q.tolds[0] != (deferralToldCall{runID: "FRG-1", condition: CeilingCash}) {
		t.Fatalf("told = %+v, want the condition recorded once it was told", q.tolds)
	}
	if teller.budget <= 0 || teller.budget > deferralCallTimeout {
		t.Fatalf("the post had %v to run, want it bounded by its own timeout of %v", teller.budget, deferralCallTimeout)
	}
}

func TestPollPostsNothingForARunStillQueuedForItsPlan(t *testing.T) {
	q := &fakeQueue{
		candidates: []Candidate{{RunID: "FRG-1", Repo: "octo/scratch", Size: "M", Priority: 1}},
		bindings:   map[string]string{"FRG-1": CeilingCash},
	}
	d, teller := deferralPollDeps(q, map[string]string{"FRG-1": "session-1"})
	res, err := Poll(context.Background(), d, plannedConfig())
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Deferrals) != 1 || res.Deferrals[0].Stage != StagePlan {
		t.Fatalf("deferrals = %+v, want the plan claim deferred", res.Deferrals)
	}
	if len(teller.calls) != 0 || len(q.tolds) != 0 {
		t.Fatalf("posted %+v, told %+v, want nothing for a ticket not In Progress", teller.calls, q.tolds)
	}
}

// A planned row claimed single-stage withholds no build, so it is not told.
func TestPollPostsNothingForAPlannedRunClaimedSingleStage(t *testing.T) {
	q := &fakeQueue{
		candidates: []Candidate{{RunID: "FRG-1", Repo: "octo/scratch", Size: "M", Stage: StageBuild, Priority: 1}},
		bindings:   map[string]string{"FRG-1": CeilingCash},
	}
	d, teller := deferralPollDeps(q, map[string]string{"FRG-1": "session-1"})
	if _, err := Poll(context.Background(), d, buildConfig); err != nil {
		t.Fatal(err)
	}
	if len(teller.calls) != 0 || len(q.tolds) != 0 {
		t.Fatalf("posted %+v, told %+v, want nothing for a single-stage claim", teller.calls, q.tolds)
	}
}

func TestPollPostsNothingWhenTheEstimateCouldNotBeRead(t *testing.T) {
	q := &fakeQueue{
		candidates: []Candidate{{RunID: "FRG-1", Repo: "octo/scratch", Size: "M", Stage: StageBuild, Priority: 1}},
	}
	d, teller := deferralPollDeps(q, map[string]string{"FRG-1": "session-1"})
	d.Estimator = fakeEstimator{err: errors.New("the estimator is unreachable")}
	res, err := Poll(context.Background(), d, plannedConfig())
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Deferrals) != 1 || res.Deferrals[0].Ceiling != ConditionEstimateFailed {
		t.Fatalf("deferrals = %+v, want the failed read recorded", res.Deferrals)
	}
	if len(teller.calls) != 0 || len(q.tolds) != 0 {
		t.Fatalf("posted %+v, told %+v, want nothing told about a failed read", teller.calls, q.tolds)
	}
}

// TestDeferralBody covers every wording deferralBody produces: each entry of
// conditionWords, and the fallbacks — a ceiling, a model with no peak card, an
// unmapped condition and a blocker the poll cannot name by ticket. A condition
// whose wording is fixed (the hold label's) is asserted where it is deferred.
func TestDeferralBody(t *testing.T) {
	open := Relations{Known: true, BlockedByOpen: []string{"FRG-9"}, BlockedBy: []string{"FRG-9"}}
	for name, tt := range map[string]struct {
		binding string
		rel     Relations
		model   string
		minutes int64
		want    string
	}{
		"a failed estimate":                       {binding: ConditionEstimateFailed, want: ""},
		"an unread retry":                         {binding: ConditionModelsUnchecked, want: ""},
		"an unread delegation":                    {binding: ConditionDelegationUnread, want: ""},
		"a ceiling":                               {binding: CeilingCash, want: "Build held: waiting for its cash ceiling to reset."},
		"the circuit breaker":                     {binding: ConditionCircuitBreaker, want: "Build held: waiting for the circuit breaker to clear."},
		"a concurrency slot":                      {binding: ConditionConcurrency, want: "Build held: waiting for a concurrency slot."},
		"a size-L run slot":                       {binding: ConditionLargeCap, want: "Build held: waiting for a size-L run slot."},
		"the platform job limit":                  {binding: ConditionPlatformCap, want: "Build held: waiting for the platform's concurrent-job limit to free up."},
		"a private opt-in":                        {binding: ConditionPrivateOptIn, want: "Build held: waiting for the plan's private-repository opt-in to be granted."},
		"a repository run slot":                   {binding: ConditionRepoCap, want: "Build held: waiting for a run slot in its repository."},
		"overlapping files":                       {binding: ConditionRepoOverlap, want: "Build held: waiting for a run in flight to stop writing the same files."},
		"the review queue":                        {binding: ConditionReviewWIP, want: "Build held: waiting for the review queue to empty."},
		"the go usage window":                     {binding: CeilingGoUsage, want: "Build held: waiting for the plan's usage window to reset."},
		"a halted provider":                       {binding: CeilingProviderHalted, want: "Build held: waiting for the provider to be enabled."},
		"a blocker with the ticket the poll read": {binding: ConditionBlocked, rel: open, want: "Build held: blocked by FRG-9."},
		"a blocker held by an in-flight run":      {binding: ConditionBlocked, rel: Relations{Known: true, BlockedBy: []string{"FRG-2"}, Blocks: []string{"FRG-3"}}, want: "Build held: waiting for the run in flight on a related ticket (FRG-2, FRG-3) to finish."},
		"a blocker it cannot name":                {binding: ConditionBlocked, rel: Relations{Known: true}, want: "Build held: waiting for the run in flight on a related ticket to finish."},
		"a peak window it reaches":                {binding: ConditionPeakHours, model: peakModel, minutes: 15, want: "Build held: waiting for peak hours to end at 04:00 UTC."},
		"a peak with no rate card":                {binding: ConditionPeakHours, model: flatModel, minutes: 15, want: "Build held: waiting for peak hours to pass."},
		"a peak estimate too large to hold":       {binding: ConditionPeakHours, model: peakModel, minutes: overflowMinutes, want: "Build held: waiting for peak hours to end at 04:00 UTC."},
		"an unmapped condition":                   {binding: "mystery", want: "Build held: waiting on mystery."},
	} {
		t.Run(name, func(t *testing.T) {
			if got := deferralBody(tt.binding, claimTier{}, tt.rel, tt.model, monday(2, 0), tt.minutes); got != tt.want {
				t.Fatalf("deferralBody = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestPollTellsThePeakWindowEndOfTheModelsItWaitsOn(t *testing.T) {
	q := &fakeQueue{candidates: []Candidate{{RunID: "FRG-1", Repo: "octo/scratch", Size: "M", Stage: StageBuild, Priority: 1}}}
	d, teller := deferralPollDeps(q, map[string]string{"FRG-1": "session-1"})
	d.PeakModes = fakePeakModes{mode: PeakOffPeakOnly}
	d.Estimator = fakeEstimator{bySize: map[string]Estimate{"M": {Minutes: 15}}}
	d.Now = func() time.Time { return monday(2, 0) }
	if _, err := Poll(context.Background(), d, plannedPeakConfig()); err != nil {
		t.Fatal(err)
	}
	if len(teller.calls) != 1 {
		t.Fatalf("told %+v, want one thought", teller.calls)
	}
	if body := teller.calls[0].body; !strings.Contains(body, "peak hours to end at 04:00 UTC") {
		t.Fatalf("body = %q, want the UTC hour the peak window ends", body)
	}
}

func TestPollTellsABlockerByItsTicket(t *testing.T) {
	q := &fakeQueue{
		candidates: []Candidate{{RunID: "FRG-1", Repo: "octo/scratch", Size: "M", Stage: StageBuild, Priority: 1}},
		bindings:   map[string]string{"FRG-1": ConditionBlocked},
	}
	deps, teller := deferralPollDeps(q, map[string]string{"FRG-1": "session-1"})
	deps.Source = fakeSource{issues: []Issue{{ID: "FRG-1", BlockedByOpen: []string{"FRG-9"}}}}
	if _, err := Poll(context.Background(), deps, plannedConfig()); err != nil {
		t.Fatal(err)
	}
	if len(teller.calls) != 1 {
		t.Fatalf("told %+v, want one thought", teller.calls)
	}
	if body := teller.calls[0].body; !strings.Contains(body, "blocked by FRG-9") {
		t.Fatalf("body = %q, want the blocking ticket named", body)
	}
}

func TestPollTellsEachDeferredRunInItsOwnSession(t *testing.T) {
	q := &fakeQueue{
		candidates: []Candidate{
			{RunID: "FRG-1", Repo: "octo/scratch", Size: "M", Stage: StageBuild, Priority: 1},
			{RunID: "FRG-2", Repo: "octo/scratch", Size: "M", Stage: StageBuild, Priority: 2},
		},
		bindings: map[string]string{"FRG-1": CeilingCash, "FRG-2": ConditionReviewWIP},
	}
	d, teller := deferralPollDeps(q, map[string]string{"FRG-1": "session-1", "FRG-2": "session-2"})
	if _, err := Poll(context.Background(), d, plannedConfig()); err != nil {
		t.Fatal(err)
	}
	if len(teller.calls) != 2 || teller.calls[0].sessionID != "session-1" || teller.calls[1].sessionID != "session-2" {
		t.Fatalf("told %+v, want one thought per ticket in its own session", teller.calls)
	}
}

func TestPollTellsNoConditionAlreadyTold(t *testing.T) {
	q := &fakeQueue{
		candidates: []Candidate{{
			RunID: "FRG-1", Repo: "octo/scratch", Size: "M", Stage: StageBuild, Priority: 1,
			DeferralTold: CeilingCash,
		}},
		bindings: map[string]string{"FRG-1": CeilingCash},
	}
	d, teller := deferralPollDeps(q, map[string]string{"FRG-1": "session-1"})
	if _, err := Poll(context.Background(), d, plannedConfig()); err != nil {
		t.Fatal(err)
	}
	if len(teller.calls) != 0 || len(q.tolds) != 0 {
		t.Fatalf("posted %+v, told %+v, want the condition already told to post nothing again", teller.calls, q.tolds)
	}
}

func TestPollTellsADifferentConditionOnceMore(t *testing.T) {
	q := &fakeQueue{
		candidates: []Candidate{{
			RunID: "FRG-1", Repo: "octo/scratch", Size: "M", Stage: StageBuild, Priority: 1,
			DeferralTold: ConditionReviewWIP,
		}},
		bindings: map[string]string{"FRG-1": CeilingCash},
	}
	d, teller := deferralPollDeps(q, map[string]string{"FRG-1": "session-1"})
	if _, err := Poll(context.Background(), d, plannedConfig()); err != nil {
		t.Fatal(err)
	}
	if len(teller.calls) != 1 || len(q.tolds) != 1 || q.tolds[0].condition != CeilingCash {
		t.Fatalf("posted %+v, told %+v, want a different condition told once more", teller.calls, q.tolds)
	}
}

func TestPollRecordsTheConditionWhenTheTicketHasNoSession(t *testing.T) {
	q := &fakeQueue{
		candidates: []Candidate{{RunID: "FRG-1", Repo: "octo/scratch", Size: "M", Stage: StageBuild, Priority: 1}},
		bindings:   map[string]string{"FRG-1": CeilingCash},
	}
	d, teller := deferralPollDeps(q, nil)
	logs := captureLogs(&d)
	if _, err := Poll(context.Background(), d, plannedConfig()); err != nil {
		t.Fatal(err)
	}
	if len(teller.calls) != 0 {
		t.Fatalf("told %+v, want nothing posted", teller.calls)
	}
	if len(q.tolds) != 1 || q.tolds[0].condition != CeilingCash {
		t.Fatalf("told = %+v, want the condition recorded as handled", q.tolds)
	}
	if !strings.Contains(logs.String(), "deferralSessionMissing") || !strings.Contains(logs.String(), "condition="+CeilingCash) {
		t.Fatalf("logs = %s, want the missing session logged with the condition", logs.String())
	}
}

func TestPollLeavesTheConditionUntoldWhenTheSessionCannotBeRead(t *testing.T) {
	q := &fakeQueue{
		candidates: []Candidate{{RunID: "FRG-1", Repo: "octo/scratch", Size: "M", Stage: StageBuild, Priority: 1}},
		bindings:   map[string]string{"FRG-1": CeilingCash},
	}
	d, teller := deferralPollDeps(q, map[string]string{"FRG-1": "session-1"})
	d.Decisions = &fakeDecisions{sessionErr: errors.New("Linear is unreachable")}
	logs := captureLogs(&d)
	if _, err := Poll(context.Background(), d, plannedConfig()); err != nil {
		t.Fatal(err)
	}
	if len(teller.calls) != 0 || len(q.tolds) != 0 {
		t.Fatalf("posted %+v, told %+v, want the failed read to leave the condition alone", teller.calls, q.tolds)
	}
	if !strings.Contains(logs.String(), "deferralSessionUnread") ||
		!strings.Contains(logs.String(), "run=FRG-1") || !strings.Contains(logs.String(), "condition="+CeilingCash) {
		t.Fatalf("logs = %s, want the failed session read logged with the run and the condition", logs.String())
	}
}

func TestPollLogsAFailedRecordWhenTheTicketHasNoSession(t *testing.T) {
	q := &fakeQueue{
		candidates: []Candidate{{RunID: "FRG-1", Repo: "octo/scratch", Size: "M", Stage: StageBuild, Priority: 1}},
		bindings:   map[string]string{"FRG-1": CeilingCash},
		toldsErr:   errors.New("firestore is unreachable"),
	}
	d, teller := deferralPollDeps(q, nil)
	logs := captureLogs(&d)
	if _, err := Poll(context.Background(), d, plannedConfig()); err != nil {
		t.Fatal(err)
	}
	if len(teller.calls) != 0 {
		t.Fatalf("told %+v, want nothing posted", teller.calls)
	}
	if !strings.Contains(logs.String(), "deferralToldNotRecorded") {
		t.Fatalf("logs = %s, want the failed record logged", logs.String())
	}
	if strings.Contains(logs.String(), "deferralSessionMissing") {
		t.Fatalf("logs = %s, want the missing session not reported as handled", logs.String())
	}
}

func TestPollSurvivesAFailedTellAndStillDispatches(t *testing.T) {
	q := &fakeQueue{
		candidates: []Candidate{
			{RunID: "FRG-1", Repo: "octo/scratch", Size: "M", Stage: StageBuild, Priority: 1},
			{RunID: "FRG-2", Repo: "octo/scratch", Size: "M", Stage: StageBuild, Priority: 2},
		},
		bindings: map[string]string{"FRG-1": CeilingCash},
	}
	w := &fakeWorkflow{}
	d, teller := deferralPollDeps(q, map[string]string{"FRG-1": "session-1", "FRG-2": "session-2"})
	d.Workflow = w
	teller.err = errors.New("Linear refused the thought")
	posts := 0
	teller.before = func() {
		posts++
		if len(w.claims) != 1 || w.claims[0].RunID != "FRG-2" {
			t.Errorf("claims at the post = %+v, want the poll's dispatch already done", w.claims)
		}
	}
	logs := captureLogs(&d)
	res, err := Poll(context.Background(), d, plannedConfig())
	if err != nil {
		t.Fatalf("err = %v, want a failed post to fail no poll", err)
	}
	if len(w.claims) != 1 || w.claims[0].RunID != "FRG-2" {
		t.Fatalf("dispatched %+v, want the claim dispatched despite the failed post", w.claims)
	}
	if len(res.Dispatched) != 1 || res.Dispatched[0] != "FRG-2" {
		t.Fatalf("dispatched %q, want FRG-2", res.Dispatched)
	}
	if posts != 1 {
		t.Fatalf("posted %d times, want only the deferred build told", posts)
	}
	if !strings.Contains(logs.String(), "deferralTellFailed") ||
		!strings.Contains(logs.String(), "run=FRG-1") || !strings.Contains(logs.String(), "condition="+CeilingCash) {
		t.Fatalf("logs = %s, want the failed post logged with the run and the condition", logs.String())
	}
	if len(q.tolds) != 0 {
		t.Fatalf("told = %+v, want no condition recorded for a post that failed", q.tolds)
	}
}

func TestPollRepeatsAPostWhoseRecordFailed(t *testing.T) {
	q := &fakeQueue{
		candidates: []Candidate{{RunID: "FRG-1", Repo: "octo/scratch", Size: "M", Stage: StageBuild, Priority: 1}},
		bindings:   map[string]string{"FRG-1": CeilingCash},
		toldsErr:   errors.New("firestore is unreachable"),
	}
	d, teller := deferralPollDeps(q, map[string]string{"FRG-1": "session-1"})
	logs := captureLogs(&d)
	if _, err := Poll(context.Background(), d, plannedConfig()); err != nil {
		t.Fatal(err)
	}
	if len(teller.calls) != 1 {
		t.Fatalf("told %+v, want the post made before the record that failed", teller.calls)
	}
	if !strings.Contains(logs.String(), "deferralToldNotRecorded") {
		t.Fatalf("logs = %s, want the failed record logged", logs.String())
	}
	// The row kept no condition, so a later poll tells the ticket again.
	if _, err := Poll(context.Background(), d, plannedConfig()); err != nil {
		t.Fatal(err)
	}
	if len(teller.calls) != 2 {
		t.Fatalf("told %d times, want the post repeated while the condition is unrecorded", len(teller.calls))
	}
}

// A phase whose budget is spent posts nothing more, and the runs it did not
// reach are told on a later poll.
func TestTellDeferralsStopsOnceItsBudgetIsSpent(t *testing.T) {
	q := &fakeQueue{}
	d, teller := deferralPollDeps(q, map[string]string{"FRG-1": "session-1"})
	logs := captureLogs(&d)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	tellDeferrals(ctx, d, []Deferral{{RunID: "FRG-1", Ceiling: CeilingCash, Stage: StageBuild, Words: "Build held."}})
	if len(teller.calls) != 0 || len(q.tolds) != 0 {
		t.Fatalf("posted %+v, told %+v, want nothing once the phase's budget is spent", teller.calls, q.tolds)
	}
	if !strings.Contains(logs.String(), "deferralUntold") ||
		!strings.Contains(logs.String(), "run=FRG-1") || !strings.Contains(logs.String(), "condition="+CeilingCash) {
		t.Fatalf("logs = %s, want the untold run logged with its condition", logs.String())
	}
}
