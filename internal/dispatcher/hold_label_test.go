package dispatcher

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

// holdLabelDeps is pollDeps whose Linear read is issues, with the teller, the
// decision sessions and the holds record the test keeps hold of.
func holdLabelDeps(q *fakeQueue, issues []Issue) (Deps, *fakeTeller, *fakeHolds) {
	teller := &fakeTeller{}
	holds := &fakeHolds{}
	deps := pollDeps(fakeSource{issues: issues}, q, &fakeWorkflow{})
	deps.Teller = teller
	deps.Decisions = &fakeDecisions{sessions: map[string]string{"FRG-1": "session-1"}}
	deps.Holds = holds
	return deps, teller, holds
}

// The label holds a queued run in any letter case, and a queued run is told
// nothing: its ticket is not In Progress.
func TestPollDoesNotClaimAQueuedRunWhoseTicketCarriesTheHoldLabel(t *testing.T) {
	q := &fakeQueue{candidates: []Candidate{{RunID: "FRG-1", Repo: "octo/scratch", Size: "M", Priority: 1}}}
	d, teller, holds := holdLabelDeps(q, []Issue{{ID: "FRG-1", Labels: []string{"Wingman:HOLD"}}})
	logs := captureLogs(&d)
	res, err := Poll(context.Background(), d, buildConfig)
	if err != nil {
		t.Fatal(err)
	}
	if len(q.tryClaims) != 0 || len(q.claimed) != 0 {
		t.Fatalf("tried %d, claimed %+v, want the held run left where it waits", len(q.tryClaims), q.claimed)
	}
	if len(res.Deferrals) != 1 || res.Deferrals[0].Ceiling != "hold-label" {
		t.Fatalf("deferrals = %+v, want the run deferred on its hold label", res.Deferrals)
	}
	// The wait is worded, and only the claim's stage keeps it from being told:
	// a run yet to plan posts nothing.
	const words = "Build held: waiting for the wingman:hold label to be removed."
	if got := res.Deferrals[0]; got.Stage != "" || got.Words != words {
		t.Fatalf("deferral = %+v, want no stage and the hold's words", got)
	}
	if len(teller.calls) != 0 || len(q.tolds) != 0 {
		t.Fatalf("posted %+v, told %+v, want nothing for a run still queued for its plan", teller.calls, q.tolds)
	}
	want := []heldCall{{"FRG-1", "hold-label", "2026-09-27", pollAt}}
	if !slices.Equal(holds.recorded, want) {
		t.Fatalf("recorded %+v, want %+v", holds.recorded, want)
	}
	if !strings.Contains(logs.String(), "runDeferred") || !strings.Contains(logs.String(), "ceiling=hold-label") {
		t.Fatalf("logs = %s, want the hold label named as the deferral's ceiling", logs.String())
	}
}

// A planned run tells its ticket why the build waits, once.
func TestPollTellsAPlannedBuildHeldByTheHoldLabelOnce(t *testing.T) {
	q := &fakeQueue{
		candidates: []Candidate{{RunID: "FRG-1", Repo: "octo/scratch", Size: "M", Stage: StageBuild, Priority: 1}},
	}
	d, teller, _ := holdLabelDeps(q, []Issue{{ID: "FRG-1", Labels: []string{holdTicketLabel}}})
	res, err := Poll(context.Background(), d, plannedConfig())
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Deferrals) != 1 || res.Deferrals[0].Stage != StageBuild || res.Deferrals[0].Ceiling != "hold-label" {
		t.Fatalf("deferrals = %+v, want the build deferred on its hold label", res.Deferrals)
	}
	const want = "Build held: waiting for the wingman:hold label to be removed."
	if len(teller.calls) != 1 || teller.calls[0].sessionID != "session-1" || teller.calls[0].body != want {
		t.Fatalf("told %+v, want %q once in the ticket's session", teller.calls, want)
	}
	if len(q.tolds) != 1 || q.tolds[0] != (deferralToldCall{runID: "FRG-1", condition: "hold-label"}) {
		t.Fatalf("told = %+v, want the hold label recorded as told", q.tolds)
	}
	// The row's record of the condition keeps a later poll from telling it again.
	retold := &fakeQueue{candidates: []Candidate{{
		RunID: "FRG-1", Repo: "octo/scratch", Size: "M", Stage: StageBuild, Priority: 1,
		DeferralTold: ConditionHoldLabel,
	}}}
	d, again, _ := holdLabelDeps(retold, []Issue{{ID: "FRG-1", Labels: []string{holdTicketLabel}}})
	if _, err := Poll(context.Background(), d, plannedConfig()); err != nil {
		t.Fatal(err)
	}
	if len(again.calls) != 0 || len(retold.tolds) != 0 {
		t.Fatalf("posted %+v, told %+v, want the label's wait told once", again.calls, retold.tolds)
	}
}

// The hold label outranks a blocker, so a held ticket that is also blocked is
// reported as held on its label rather than on the blocker.
func TestPollReportsAHeldBlockedRunAsHeldOnItsLabel(t *testing.T) {
	q := &fakeQueue{
		candidates: []Candidate{{RunID: "FRG-1", Repo: "octo/scratch", Size: "M", Priority: 1}},
		bindings:   map[string]string{"FRG-1": ConditionBlocked},
	}
	blocked := Issue{ID: "FRG-1", Labels: []string{holdTicketLabel}, BlockedBy: []string{"FRG-9"}, BlockedByOpen: []string{"FRG-9"}}
	d, _, _ := holdLabelDeps(q, []Issue{blocked})
	res, err := Poll(context.Background(), d, buildConfig)
	if err != nil {
		t.Fatal(err)
	}
	if len(q.tryClaims) != 0 {
		t.Fatalf("tried %d claims, want the held run never reaching admission", len(q.tryClaims))
	}
	if len(res.Deferrals) != 1 || res.Deferrals[0].Ceiling != "hold-label" {
		t.Fatalf("deferrals = %+v, want the hold label ahead of the blocker", res.Deferrals)
	}
}

// A held run whose estimate or plan estimate could not be read is reported as
// held on its label, not as a failed read.
func TestPollReportsAHeldRunAsHeldWhenItsEstimateFails(t *testing.T) {
	errUnreachable := errors.New("the estimator is unreachable")
	for name, tt := range map[string]struct {
		cfg       Config
		estimator fakeEstimator
	}{
		"the estimate":      {cfg: buildConfig, estimator: fakeEstimator{err: errUnreachable}},
		"the plan estimate": {cfg: plannedConfig(), estimator: fakeEstimator{planErr: errUnreachable}},
	} {
		t.Run(name, func(t *testing.T) {
			q := &fakeQueue{candidates: []Candidate{{RunID: "FRG-1", Repo: "octo/scratch", Size: "M", Priority: 1}}}
			d, _, _ := holdLabelDeps(q, []Issue{{ID: "FRG-1", Labels: []string{holdTicketLabel}}})
			d.Estimator = tt.estimator
			res, err := Poll(context.Background(), d, tt.cfg)
			if err != nil {
				t.Fatal(err)
			}
			if len(res.Deferrals) != 1 || res.Deferrals[0].Ceiling != "hold-label" {
				t.Fatalf("deferrals = %+v, want the hold label ahead of the failed read", res.Deferrals)
			}
		})
	}
}

// A held retry whose models could not be checked is reported as held on its
// label, not as unread.
func TestPollReportsAHeldRunAsHeldWhenItsModelsCouldNotBeChecked(t *testing.T) {
	held := admitted("size:S", "repo:octo/scratch", holdTicketLabel)
	held.ID = "FRG-1"
	q := &fakeQueue{
		holds:        map[string]bool{"FRG-1": true},
		retried:      map[string]bool{"FRG-1": true},
		chosenModels: map[string]string{"FRG-1": "chosen/x"},
		candidates:   []Candidate{{RunID: "FRG-1", Repo: "octo/scratch", Size: "S", Priority: 2, Attempt: 1}},
	}
	d, _, _ := holdLabelDeps(q, []Issue{held})
	d.ModelPlans = failPlan{fail: "chosen"}
	logs := captureLogs(&d)
	cfg := planConfig()
	cfg.Plans = slices.Concat(cfg.Plans, []string{"chosen"})
	res, err := Poll(context.Background(), d, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), "retriedModelsUnchecked") {
		t.Fatalf("logs = %s, want the retry's models found unchecked", logs.String())
	}
	if len(res.Deferrals) != 1 || res.Deferrals[0].Ceiling != "hold-label" {
		t.Fatalf("deferrals = %+v, want the hold label ahead of the unread models", res.Deferrals)
	}
}

// The circuit breaker is the one condition ahead of the hold label.
func TestPollLetsTheCircuitBreakerOutrankTheHoldLabel(t *testing.T) {
	q := &fakeQueue{
		candidates: []Candidate{{RunID: "FRG-1", Repo: "octo/scratch", Size: "M", Priority: 1}},
		bindings:   map[string]string{"FRG-1": ConditionCircuitBreaker},
	}
	d, _, holds := holdLabelDeps(q, []Issue{{ID: "FRG-1", Labels: []string{holdTicketLabel}}})
	d.Breaker = fakeBreaker{tripped: true}
	res, err := Poll(context.Background(), d, buildConfig)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Deferrals) != 1 || res.Deferrals[0].Ceiling != ConditionCircuitBreaker {
		t.Fatalf("deferrals = %+v, want the breaker named ahead of the label", res.Deferrals)
	}
	if len(holds.recorded) != 1 || holds.recorded[0].reason != HoldBreaker {
		t.Fatalf("recorded %+v, want the breaker's reason", holds.recorded)
	}
}

// A ticket whose label is gone is claimed by the next poll, with no requeue.
func TestPollClaimsARunWhoseHoldLabelWasRemoved(t *testing.T) {
	q := &fakeQueue{candidates: []Candidate{{
		RunID: "FRG-1", Repo: "octo/scratch", Size: "M", Stage: StageBuild, Priority: 1,
	}}}
	w := &fakeWorkflow{}
	d, teller, holds := holdLabelDeps(q, []Issue{{ID: "FRG-1"}})
	d.Workflow = w
	res, err := Poll(context.Background(), d, plannedConfig())
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Deferrals) != 0 || len(q.claimed) != 1 || len(w.claims) != 1 || len(res.Dispatched) != 1 {
		t.Fatalf("deferrals %+v, claimed %+v, dispatched %+v, want the run claimed and started",
			res.Deferrals, q.claimed, res.Dispatched)
	}
	if len(teller.calls) != 0 || len(holds.recorded) != 0 {
		t.Fatalf("posted %+v, recorded %+v, want nothing told or counted for a run with no hold", teller.calls, holds.recorded)
	}
}

// A run whose ticket was delegated after the poll listed its issues has no label
// to read, so it is claimed and the gap is logged with the run.
func TestPollClaimsARunWhoseHoldLabelWasNotRead(t *testing.T) {
	q := &fakeQueue{candidates: []Candidate{{RunID: "FRG-1", Repo: "octo/scratch", Size: "M", Priority: 1}}}
	d, _, _ := holdLabelDeps(q, nil)
	logs := captureLogs(&d)
	res, err := Poll(context.Background(), d, buildConfig)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Deferrals) != 0 || len(q.claimed) != 1 {
		t.Fatalf("deferrals %+v, claimed %+v, want the run claimed as before", res.Deferrals, q.claimed)
	}
	if !strings.Contains(logs.String(), "holdLabelUnread") || !strings.Contains(logs.String(), "run=FRG-1") {
		t.Fatalf("logs = %s, want the unread label logged with the run", logs.String())
	}
}
