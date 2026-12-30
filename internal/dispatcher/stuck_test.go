package dispatcher

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/alvintoh/forge-wingman/internal/runner"
)

func stuckDeps(runs ...Stuck) (Deps, *fakeQueue, *fakeNotices) {
	q, n := &fakeQueue{stuck: runs}, &fakeNotices{}
	d := pollDeps(fakeSource{}, q, &fakeWorkflow{})
	d.Notices = n
	return d, q, n
}

var stoppedRun = Stuck{RunID: "ABC-7", Ticket: "ABC-7", State: StuckStopped, Reason: string(runner.StopAgentExit)}

func TestNoticeStuckNamesTheRunStateReasonAndTheRequeueCommand(t *testing.T) {
	d, q, n := stuckDeps(stoppedRun)
	if err := noticeStuck(context.Background(), d, nil); err != nil {
		t.Fatal(err)
	}
	if len(n.raised) != 1 {
		t.Fatalf("raised %d notices, want 1", len(n.raised))
	}
	text := n.raised[0].Text()
	for _, want := range []string{"ABC-7", "stopped", "agent-exit", "runner requeue -run-id ABC-7"} {
		if !strings.Contains(text, want) {
			t.Errorf("notice %q lacks %q", text, want)
		}
	}
	if got := q.stuckWindow[0]; !got.Equal(pollAt.Add(-DefaultStuckRunAfter)) {
		t.Errorf("before = %v, want the limit back from now", got)
	}
	if got := q.stuckWindow[1]; !got.Equal(pollAt.Add(-DefaultStuckLookback)) {
		t.Errorf("since = %v, want the lookback from now", got)
	}
}

func TestNoticeStuckRaisesNothingWhenTheStoreListsNoRun(t *testing.T) {
	d, _, n := stuckDeps()
	if err := noticeStuck(context.Background(), d, nil); err != nil {
		t.Fatal(err)
	}
	if len(n.raised) != 0 {
		t.Fatalf("raised %+v, want none", n.raised)
	}
}

func TestNoticeStuckNamesAQueuedRunsOpenBlockerAndItsState(t *testing.T) {
	run := Stuck{RunID: "ABC-8", Ticket: "ABC-8", State: StuckQueued, Reason: ConditionBlocked}
	issue := Issue{ID: "ABC-8", URL: "https://linear.app/t/issue/ABC-8", BlockedByOpen: []string{"ABC-9"}, BlockerStates: map[string]string{"ABC-9": "started"}}
	d, _, n := stuckDeps(run)
	if err := noticeStuck(context.Background(), d, []Issue{issue}); err != nil {
		t.Fatal(err)
	}
	text := n.raised[0].Text()
	if !strings.Contains(text, "blocked by ABC-9 (started)") || !strings.HasSuffix(text, issue.URL) {
		t.Fatalf("notice = %q", text)
	}
}

func TestNoticeStuckIDChangesWithTheReasonAndIsStableAcrossPolls(t *testing.T) {
	ids := func(r Stuck) string {
		d, _, n := stuckDeps(r)
		if err := noticeStuck(context.Background(), d, nil); err != nil {
			t.Fatal(err)
		}
		return n.raised[0].ID
	}
	changed := stoppedRun
	changed.Reason = string(runner.StopAgentTimeout)
	first := ids(stoppedRun)
	if first != ids(stoppedRun) {
		t.Error("a repeat poll changed the id")
	}
	if first == ids(changed) {
		t.Error("a changed reason kept the id")
	}
}

// An unstarted 5h window's reset moves with every read, so it must not make each
// poll's notice a new one; the owner still reads the reset.
func TestNoticeStuckIDLeavesOutALiveHoldsReset(t *testing.T) {
	d, q, n := stuckDeps()
	for _, reason := range []string{"go-usage 5h resets 2026-12-30T05:00:00Z", "go-usage 5h resets 2026-12-30T05:15:00Z", "opencode-go-5h", "go-usage month resets 2027-01-05T00:00:00Z"} {
		q.stuck = []Stuck{{RunID: "ABC-7", Ticket: "ABC-7", State: StuckQueued, Reason: reason}}
		if err := noticeStuck(context.Background(), d, nil); err != nil {
			t.Fatal(err)
		}
		if got := n.raised[len(n.raised)-1].Detail; !strings.Contains(got, "held by "+reason) {
			t.Errorf("detail = %q, want the whole reason", got)
		}
	}
	if n.raised[0].ID != n.raised[1].ID || n.raised[0].ID != n.raised[2].ID {
		t.Errorf("ids = %q, %q, %q, want one for the 5h window", n.raised[0].ID, n.raised[1].ID, n.raised[2].ID)
	}
	if n.raised[0].ID == n.raised[3].ID {
		t.Error("another window kept the id")
	}
}

func TestNoticeStuckRaisesOneNoticePerWithdrawalOfARetry(t *testing.T) {
	retry := Stuck{RunID: "ABC-7", Ticket: "ABC-7", State: "withdrawn", Reason: "undelegated", WithdrawnAt: pollAt.Add(-9 * time.Hour)}
	again := retry
	again.WithdrawnAt = pollAt.Add(-5 * time.Hour)
	d, q, n := stuckDeps()
	for _, run := range []Stuck{retry, retry, again, stoppedRun} {
		q.stuck = []Stuck{run}
		if err := noticeStuck(context.Background(), d, nil); err != nil {
			t.Fatal(err)
		}
	}
	if len(n.raised) != 4 || n.raised[0].ID != n.raised[1].ID || n.raised[1].ID == n.raised[2].ID {
		t.Fatalf("raised %+v, want one id across polls and a new one for the second withdrawal", n.raised)
	}
	if got, want := n.raised[3].ID, "stuck-ABC-7-stopped-agent-exit"; got != want {
		t.Fatalf("stopped run's id = %q, want %q unchanged", got, want)
	}
	if got, want := n.raised[0].Detail, "withdrawn (undelegated); delegate the ticket to return it, or ignore this if the ticket is finished"; got != want {
		t.Fatalf("detail = %q, want %q", got, want)
	}
}

func TestNoticeStuckReturnsTheStoreReadError(t *testing.T) {
	d, q, n := stuckDeps(stoppedRun)
	q.stuckErr = errors.New("read failed")
	if err := noticeStuck(context.Background(), d, nil); err == nil || len(n.raised) != 0 {
		t.Fatalf("err = %v, raised %d", err, len(n.raised))
	}
}

func TestNoticeStuckReturnsAFailedRaise(t *testing.T) {
	d, _, n := stuckDeps(stoppedRun)
	n.raiseErr = errors.New("write failed")
	if err := noticeStuck(context.Background(), d, nil); err == nil {
		t.Fatal("a failed raise was swallowed")
	}
}

func TestPollRaisesTheStuckNoticeBeforePostingNotices(t *testing.T) {
	d, _, n := stuckDeps(stoppedRun)
	if _, err := Poll(context.Background(), d, Config{}); err != nil {
		t.Fatal(err)
	}
	if len(n.raised) != 1 {
		t.Fatalf("raised %d, want 1", len(n.raised))
	}
}

func TestPollReturnsTheStuckReadError(t *testing.T) {
	d, q, _ := stuckDeps()
	q.stuckErr = errors.New("read failed")
	if _, err := Poll(context.Background(), d, Config{}); !errors.Is(err, q.stuckErr) {
		t.Fatalf("err = %v, want the stuck read error", err)
	}
}

func TestStuckDetailSaysWhatHoldsAWaitingRun(t *testing.T) {
	for _, tc := range []struct {
		run  Stuck
		want string
	}{
		{Stuck{RunID: "ABC-8", State: StuckQueued, Reason: ConditionReviewWIP}, "queued, held by review-wip; clears when that condition lifts"},
		{Stuck{RunID: "ABC-8", State: StuckPlanned}, "planned, not yet claimed"},
		{Stuck{RunID: "ABC-8", State: StuckAbandoned}, "abandoned; requeue with: runner requeue -run-id ABC-8"},
	} {
		if got := stuckDetail(tc.run, Issue{}); got != tc.want {
			t.Errorf("stuckDetail(%+v) = %q, want %q", tc.run, got, tc.want)
		}
	}
}

func TestBlockerListNamesBlockersInIdentifierOrder(t *testing.T) {
	issue := Issue{BlockedByOpen: []string{"ABC-9", "ABC-10"}, BlockerStates: map[string]string{"ABC-9": "started", "ABC-10": "unstarted"}}
	if got, want := blockerList(issue), "ABC-10 (unstarted), ABC-9 (started)"; got != want {
		t.Fatalf("blockerList = %q, want %q", got, want)
	}
}

func TestPollNamesTheBlockerOfAStuckRunFromItsDelegatedIssue(t *testing.T) {
	run := Stuck{RunID: "ABC-8", Ticket: "ABC-8", State: StuckQueued, Reason: ConditionBlocked}
	issue := Issue{ID: "ABC-8", URL: "https://linear.app/t/issue/ABC-8", BlockedByOpen: []string{"ABC-9"}, BlockerStates: map[string]string{"ABC-9": "started"}}
	d, _, n := stuckDeps(run)
	d.Source = fakeSource{issues: []Issue{issue}}
	if _, err := Poll(context.Background(), d, Config{}); err != nil {
		t.Fatal(err)
	}
	if len(n.raised) != 1 || !strings.Contains(n.raised[0].Text(), "blocked by ABC-9 (started)") {
		t.Fatalf("raised %+v, want one notice naming the blocker", n.raised)
	}
}
