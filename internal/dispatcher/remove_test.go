package dispatcher

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"testing"
	"time"
)

const removalURL = "https://github.com/octo/scratch/actions/runs/7"

// removalDeps polls one removal, asked for a minute ago of a run GitHub reports
// as in progress, and returns the steps the poll takes with it.
func removalDeps(change func(*Removal)) (Deps, *fakeQueue, *fakeWorkflowRuns, *fakeTicketStates, *[]string) {
	r := Removal{RunID: "run-1", Ticket: "ACM-44", Repo: "octo/scratch", Attempt: 2,
		WorkflowRunURL: removalURL, RequestedAt: pollAt.Add(-time.Minute)}
	if change != nil {
		change(&r)
	}
	steps := new([]string)
	q := &fakeQueue{removals: []Removal{r}, steps: steps}
	d := pollDeps(fakeSource{}, q, &fakeWorkflow{})
	runs := &fakeWorkflowRuns{steps: steps, infos: map[string]RunInfo{removalURL: {Status: "in_progress"}}}
	tickets := &fakeTicketStates{steps: steps}
	d.Runs, d.TicketStates = runs, tickets
	return d, q, runs, tickets, steps
}

func wantSteps(t *testing.T, d Deps, steps *[]string, want ...string) {
	t.Helper()
	if err := sweepRemovals(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(*steps, want) {
		t.Fatalf("steps = %q\nwant    %q", *steps, want)
	}
}

const (
	stepHold      = "hold ACM-44"
	stepHeld      = "record-held run-1"
	stepSent      = "record-sent run-1"
	stepCancel    = "cancel octo/scratch " + removalURL
	stepCancelled = "record-cancelled run-1"
	stepComplete  = "complete run-1 {EndedByItself:false PullOpen: PullURL:}"
)

func TestARemovalHoldsTheTicketBeforeItCancelsAndFreesNothingYet(t *testing.T) {
	d, _, _, _, steps := removalDeps(nil)
	wantSteps(t, d, steps, stepHold, stepHeld, stepSent, stepCancel, stepCancelled)
}

func TestARemovalFreesTheSlotOnceGitHubSaysTheRunEnded(t *testing.T) {
	d, q, runs, tickets, steps := removalDeps(func(r *Removal) { r.Held, r.CancelSent, r.Cancelled = true, true, true })
	wantSteps(t, d, steps)
	runs.infos[removalURL] = RunInfo{Status: "completed", Conclusion: "cancelled"}
	q.end = RemovalEnd{TicketState: "state-todo"}
	wantSteps(t, d, steps, stepComplete)
	if want := []restoreCall{{"ACM-44", "state-todo"}}; !slices.Equal(tickets.restored, want) {
		t.Fatalf("restored %v, want %v", tickets.restored, want)
	}
}

func TestARemovalWhoseHoldFailsCancelsAndFreesNothing(t *testing.T) {
	d, _, _, tickets, steps := removalDeps(nil)
	tickets.holdErr = errors.New("linear is down")
	wantSteps(t, d, steps, stepHold)
}

func TestARemovalOfAnEndedRunHoldsThenFreesWithoutAskingGitHub(t *testing.T) {
	d, _, _, _, steps := removalDeps(func(r *Removal) { r.Ended, r.WorkflowRunURL = true, "" })
	wantSteps(t, d, steps, stepHold, stepHeld, stepComplete)
}

func TestARunThatEndsAsTheCancelIsAboutToGoIsNotCancelled(t *testing.T) {
	d, q, _, _, steps := removalDeps(nil)
	q.sentErr = ErrRunEnded
	wantSteps(t, d, steps, stepHold, stepHeld, stepSent, stepComplete)
}

func TestACancelGitHubRefusesLeavesTheRunNotRemoved(t *testing.T) {
	d, _, runs, _, steps := removalDeps(nil)
	runs.cancelErr = &APIError{Status: http.StatusForbidden}
	wantSteps(t, d, steps, stepHold, stepHeld, stepSent, stepCancel, "fail run-1 cancel-refused")
}

// None of these says the run cannot be stopped, so the next poll asks again.
func TestACancelWithNoPlainRefusalIsLeftForTheNextPoll(t *testing.T) {
	for name, err := range map[string]error{
		"no answer":                   errors.New("timed out"),
		"a fault of GitHub's":         &APIError{Status: http.StatusBadGateway},
		"asked too often":             &APIError{Status: http.StatusTooManyRequests},
		"a rate limit sent as a 403":  &APIError{Status: http.StatusForbidden, Reason: "API rate limit exceeded"},
		"the run is still cancelling": &APIError{Status: http.StatusConflict},
	} {
		t.Run(name, func(t *testing.T) {
			d, _, runs, _, steps := removalDeps(func(r *Removal) { r.Held, r.CancelSent = true, true })
			runs.cancelErr = err
			wantSteps(t, d, steps, stepSent, stepCancel)
		})
	}
}

func TestACancelOfARunGitHubHadEndedKeepsWhatTheRunDid(t *testing.T) {
	d, _, runs, _, steps := removalDeps(nil)
	runs.cancelErr = &APIError{Status: http.StatusConflict}
	runs.afterCancel = &RunInfo{Status: "completed", Conclusion: "success", PROpened: true}
	wantSteps(t, d, steps, stepHold, stepHeld, stepSent, stepCancel,
		"complete run-1 {EndedByItself:true PullOpen:the GitHub workflow run ended as success and recorded no outcome; its pull request is open PullURL:}")
}

// A poll that died after asking GitHub to cancel cannot say the run ended by
// itself: its own cancel may be what ended it.
func TestACancelSentAgainDoesNotClaimTheRunEndedByItself(t *testing.T) {
	d, _, runs, _, steps := removalDeps(func(r *Removal) { r.Held, r.CancelSent = true, true })
	runs.cancelErr = &APIError{Status: http.StatusConflict}
	runs.afterCancel = &RunInfo{Status: "completed", Conclusion: "cancelled"}
	wantSteps(t, d, steps, stepSent, stepCancel, stepComplete)
}

func TestARunWithNoRecordedAddressYetIsLeftForTheNextPoll(t *testing.T) {
	d, _, _, _, steps := removalDeps(func(r *Removal) { r.WorkflowRunURL = "" })
	wantSteps(t, d, steps)
}

// The cancel can stop the workflow's pr job after it opened the pull request and
// before it said so, whether or not the run's row has recorded an ending since.
func TestAPullRequestTheCancelledRunOpenedIsFound(t *testing.T) {
	const url = "https://github.com/octo/scratch/pull/12"
	for name, ended := range map[string]bool{"row not recorded": false, "row recorded": true} {
		t.Run(name, func(t *testing.T) {
			d, _, runs, _, steps := removalDeps(func(r *Removal) { r.Held, r.CancelSent, r.Cancelled, r.Ended = true, true, true, ended })
			runs.infos[removalURL] = RunInfo{Status: "completed", Conclusion: "cancelled"}
			d.OpenPRs = fakeOpenPRs{pulls: map[string][]ClosedPR{"octo/scratch": {
				{Head: "wingman/acm-44-17-1", HeadRepo: "octo/scratch", URL: "https://github.com/octo/scratch/pull/11"},
				{Head: "wingman/acm-44-7-1", HeadRepo: "mallory/scratch", URL: "https://github.com/octo/scratch/pull/13"},
				{Head: "someone/acm-44-7-1", HeadRepo: "octo/scratch", URL: "https://github.com/octo/scratch/pull/14"},
				{Head: "wingman/acm-44-7-1", HeadRepo: "octo/scratch", URL: url},
			}}}
			wantSteps(t, d, steps, "complete run-1 {EndedByItself:false PullOpen:the GitHub workflow run ended as cancelled "+
				"and recorded no outcome; its pull request is open PullURL:"+url+"}")
		})
	}
}

func TestARunWhosePullRequestsCannotBeReadKeepsItsSlot(t *testing.T) {
	for name, tc := range map[string]struct {
		asked time.Duration
		want  []string
	}{
		"in time": {time.Minute, nil},
		"late":    {31 * time.Minute, []string{"fail run-1 unanswered"}},
	} {
		t.Run(name, func(t *testing.T) {
			d, _, runs, _, steps := removalDeps(func(r *Removal) {
				r.Held, r.CancelSent, r.RequestedAt = true, true, pollAt.Add(-tc.asked)
			})
			runs.infos[removalURL] = RunInfo{Status: "completed", Conclusion: "cancelled"}
			d.OpenPRs = fakeOpenPRs{err: errors.New("timed out")}
			wantSteps(t, d, steps, tc.want...)
		})
	}
}

func TestARemovedRunGitHubRefusedMinutesPausesItsAccount(t *testing.T) {
	d, _, runs, _, steps := removalDeps(func(r *Removal) { r.Held = true })
	runs.infos[removalURL] = RunInfo{Status: "completed", Conclusion: "failure", MinutesRefused: true, RefusedAt: pollAt}
	minutes := &fakeMinutes{}
	d.Minutes = minutes
	wantSteps(t, d, steps, stepComplete)
	if len(minutes.pauses) != 1 || minutes.pauses[0].Account != "octo" {
		t.Fatalf("pauses = %+v, want octo's", minutes.pauses)
	}
}

func TestARemovalThatFailsDoesNotStopTheNext(t *testing.T) {
	d, q, _, _, steps := removalDeps(nil)
	next := q.removals[0]
	next.RunID, next.Held, next.Ended = "run-2", true, true
	q.removals = append(q.removals, next)
	broken := errors.New("store is down")
	q.heldErr = map[string]error{"run-1": broken}
	if err := sweepRemovals(context.Background(), d); !errors.Is(err, broken) {
		t.Fatalf("err = %v, want run-1's", err)
	}
	if want := "complete run-2 {EndedByItself:false PullOpen: PullURL:}"; !slices.Contains(*steps, want) {
		t.Fatalf("steps = %q, want %q among them", *steps, want)
	}
}

func TestARemovalPastItsTimeoutIsNotRemoved(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*Removal)
		want   []string
	}{
		"nothing done yet":  {func(*Removal) {}, []string{"fail run-1 unanswered"}},
		"no address":        {func(r *Removal) { r.WorkflowRunURL = "" }, []string{"fail run-1 no-run-address"}},
		"still not stopped": {func(r *Removal) { r.Held, r.CancelSent, r.Cancelled = true, true, true }, []string{"fail run-1 still-running"}},
	} {
		t.Run(name, func(t *testing.T) {
			d, _, _, _, steps := removalDeps(func(r *Removal) { tc.change(r); r.RequestedAt = pollAt.Add(-31 * time.Minute) })
			wantSteps(t, d, steps, tc.want...)
		})
	}
	t.Run("exactly at it", func(t *testing.T) {
		d, _, _, _, steps := removalDeps(func(r *Removal) { r.RequestedAt = pollAt.Add(-30 * time.Minute) })
		wantSteps(t, d, steps, stepHold, stepHeld, stepSent, stepCancel, stepCancelled)
	})
}

// An ended run holds no slot, so the owner could not ask for its removal again.
func TestAnEndedRunGitHubNeverAnswersForIsRemovedAtTheTimeout(t *testing.T) {
	unread := errors.New("timed out")
	for name, tc := range map[string]struct {
		asked      time.Duration
		run, pulls error
		want       []string
	}{
		"its run, in time":           {time.Minute, unread, nil, nil},
		"its run, late":              {31 * time.Minute, unread, nil, []string{stepComplete}},
		"its pull requests, in time": {time.Minute, nil, unread, nil},
		"its pull requests, late":    {31 * time.Minute, nil, unread, []string{stepComplete}},
	} {
		t.Run(name, func(t *testing.T) {
			d, _, runs, _, steps := removalDeps(func(r *Removal) {
				r.Held, r.CancelSent, r.Ended, r.RequestedAt = true, true, true, pollAt.Add(-tc.asked)
			})
			runs.infos[removalURL] = RunInfo{Status: "completed", Conclusion: "cancelled"}
			runs.infoErr = map[string]error{removalURL: tc.run}
			d.OpenPRs = fakeOpenPRs{err: tc.pulls}
			wantSteps(t, d, steps, tc.want...)
		})
	}
}

func TestARunThatCannotBeReadIsLeftForTheNextPoll(t *testing.T) {
	d, _, runs, _, steps := removalDeps(nil)
	runs.infoErr = map[string]error{removalURL: errors.New("timed out")}
	wantSteps(t, d, steps, stepHold, stepHeld)
}

func TestAPollRemovesBeforeItClaims(t *testing.T) {
	d, _, _, _, steps := removalDeps(nil)
	d.Source = stepSource{steps: steps}
	if _, err := Poll(context.Background(), d, Config{Repos: []string{"octo/scratch"}}); err != nil {
		t.Fatal(err)
	}
	if want := []string{stepHold, stepHeld, stepSent, stepCancel, stepCancelled, "read-tickets"}; !slices.Equal(*steps, want) {
		t.Fatalf("steps = %q\nwant    %q", *steps, want)
	}
}

// stepSource records when a poll reads the delegated tickets its claims are made of.
type stepSource struct {
	fakeSource
	steps *[]string
}

func (s stepSource) Delegated(ctx context.Context) ([]Issue, error) {
	step(s.steps, "read-tickets")
	return s.fakeSource.Delegated(ctx)
}
