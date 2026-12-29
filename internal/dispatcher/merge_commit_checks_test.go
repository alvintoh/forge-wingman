package dispatcher

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

// mergeCommitCheckRuns gives the shared checks fake a no-op reader, so polls
// built on it never warn that the merge-check reader is missing.
func (*fakeChecksGitHub) mergeCommitCheckRuns(context.Context, string, string) ([]checkRun, error) {
	return nil, nil
}

// readerlessChecksGitHub is a ChecksGitHub without the merge-commit reader.
type readerlessChecksGitHub struct{}

func (readerlessChecksGitHub) PullCommits(context.Context, string, int) ([]PullCommit, error) {
	return nil, nil
}

func (readerlessChecksGitHub) RequiredChecks(context.Context, string, string) ([]string, error) {
	return nil, nil
}

func (readerlessChecksGitHub) ChecksOutcome(context.Context, string, string, []string) (string, error) {
	return "", nil
}

// fakeMergeCommitChecks answers each merge commit's check runs from the test's
// fixtures, and records the commits read and each read's deadline.
type fakeMergeCommitChecks struct {
	*fakeChecksGitHub
	runs      map[string][]checkRun
	errs      map[string]error
	calls     []string
	deadlines []time.Time
}

func (f *fakeMergeCommitChecks) mergeCommitCheckRuns(ctx context.Context, repo, sha string) ([]checkRun, error) {
	key := repo + "@" + sha
	f.calls = append(f.calls, key)
	deadline, _ := ctx.Deadline()
	f.deadlines = append(f.deadlines, deadline)
	if err := f.errs[key]; err != nil {
		return nil, err
	}
	return f.runs[key], nil
}

// recordingPullRequests records each closed listing read.
type recordingPullRequests struct {
	*fakePullRequests
	calls []string
}

func (r *recordingPullRequests) Closed(ctx context.Context, repo string) ([]ClosedPR, error) {
	r.calls = append(r.calls, repo)
	return r.fakePullRequests.Closed(ctx, repo)
}

// cancellingPullRequests cancels its context as the closed listing returns.
type cancellingPullRequests struct {
	*fakePullRequests
	cancel func()
	calls  int
}

func (c *cancellingPullRequests) Closed(ctx context.Context, repo string) ([]ClosedPR, error) {
	c.calls++
	c.cancel()
	return c.fakePullRequests.Closed(ctx, repo)
}

// mergeCheckPR is a merged runner pull request with its merge commit.
func mergeCheckPR() ClosedPR {
	return ClosedPR{
		Number: 7, Title: "feat: add a thing", URL: "https://github.com/octo/scratch/pull/7",
		Head: runBranch, MergedAt: pollAt.Add(-time.Hour), MergeCommit: "merge7",
	}
}

// mergeCheckFixture is a poll whose closed listing holds prs and whose GitHub
// answers the merge commit checks from runs and errs.
func mergeCheckFixture(prs []ClosedPR, runs map[string][]checkRun, errs map[string]error) (Deps, *storedNotices, *fakePoster, *bytes.Buffer, *fakeMergeCommitChecks) {
	d := pollDeps(fakeSource{}, &fakeQueue{}, &fakeWorkflow{})
	d.PullRequests = &fakePullRequests{closed: map[string][]ClosedPR{scratch: prs}}
	gh := &fakeMergeCommitChecks{
		fakeChecksGitHub: &fakeChecksGitHub{required: MergeChecks(), outcome: CheckGreen},
		runs:             runs,
		errs:             errs,
	}
	d.Checks.GitHub = gh
	notices := newStoredNotices()
	poster := &fakePoster{}
	d.Notices = notices
	d.OpenPoster = func(context.Context) (Poster, error) { return poster, nil }
	logs := &bytes.Buffer{}
	d.Logger = slog.New(slog.NewTextHandler(logs, nil))
	return d, notices, poster, logs, gh
}

func TestPollNoticesAFailedMergeCommitCheckOnceWithThePullRequestAndCheck(t *testing.T) {
	pr := mergeCheckPR()
	key := scratch + "@merge7"
	runs := map[string][]checkRun{
		key: {{ID: 1, Name: "deploy", Status: "completed", Conclusion: "failure"}},
	}
	d, _, poster, _, _ := mergeCheckFixture([]ClosedPR{pr}, runs, nil)
	cfg := Config{Repos: []string{scratch}}
	if _, err := Poll(context.Background(), d, cfg); err != nil {
		t.Fatal(err)
	}
	if len(poster.posts) != 1 {
		t.Fatalf("posted %+v, want one notice", poster.posts)
	}
	got := poster.posts[0]
	if !strings.Contains(got.Text(), "octo/scratch#7") || !strings.Contains(got.Text(), "deploy") {
		t.Fatalf("notice = %q, want the pull request and the check's name", got.Text())
	}
	if got.Class != "merge-check-failed:octo/scratch#7" {
		t.Fatalf("class = %q, want the repository and pull request", got.Class)
	}
	if _, err := Poll(context.Background(), d, cfg); err != nil {
		t.Fatal(err)
	}
	if len(poster.posts) != 1 {
		t.Fatalf("posted %+v on the second poll, want the same failure once", poster.posts)
	}
}

func TestPollNoticesEachFailedMergeCommitCheckSeparately(t *testing.T) {
	pr := mergeCheckPR()
	key := scratch + "@merge7"
	runs := map[string][]checkRun{
		key: {
			{ID: 1, Name: "deploy", Status: "completed", Conclusion: "failure"},
			{ID: 2, Name: "lint", Status: "completed", Conclusion: "failure"},
		},
	}
	d, _, poster, _, _ := mergeCheckFixture([]ClosedPR{pr}, runs, nil)
	if _, err := Poll(context.Background(), d, Config{Repos: []string{scratch}}); err != nil {
		t.Fatal(err)
	}
	if len(poster.posts) != 2 {
		t.Fatalf("posted %+v, want one notice per failed check", poster.posts)
	}
	if poster.posts[0].ID == poster.posts[1].ID {
		t.Fatalf("notice ids = %q and %q, want one per check", poster.posts[0].ID, poster.posts[1].ID)
	}
	text := poster.posts[0].Text() + "\n" + poster.posts[1].Text()
	if !strings.Contains(text, "deploy") || !strings.Contains(text, "lint") {
		t.Fatalf("notices = %q, want both check names", text)
	}
}

func TestPollWaitsForARunningMergeCommitCheck(t *testing.T) {
	pr := mergeCheckPR()
	key := scratch + "@merge7"
	runs := map[string][]checkRun{
		key: {{ID: 1, Name: "deploy", Status: "in_progress"}},
	}
	d, _, poster, _, gh := mergeCheckFixture([]ClosedPR{pr}, runs, nil)
	cfg := Config{Repos: []string{scratch}}
	if _, err := Poll(context.Background(), d, cfg); err != nil {
		t.Fatal(err)
	}
	if len(poster.posts) != 0 {
		t.Fatalf("posted %+v while the check still runs", poster.posts)
	}
	gh.runs[key] = []checkRun{{ID: 1, Name: "deploy", Status: "completed", Conclusion: "failure"}}
	if _, err := Poll(context.Background(), d, cfg); err != nil {
		t.Fatal(err)
	}
	if len(poster.posts) != 1 {
		t.Fatalf("posted %+v after the check failed, want one notice", poster.posts)
	}
}

func TestMergeCommitChecksLogEachRefusedReadWithItsReason(t *testing.T) {
	for name, tt := range map[string]struct {
		readErr error
		want    string
	}{
		"a REST refusal": {
			readErr: &APIError{
				Status:  403,
				Reason:  "Resource not accessible by integration",
				message: "GitHub refused to read the check runs of octo/scratch@merge7: 403 Forbidden: denied",
			},
			want: "Resource not accessible by integration",
		},
		"a GraphQL refusal": {
			readErr: fmt.Errorf("reading the check runs: %w",
				&mergeChecksRefusal{reason: "GraphQL denied"}),
			want: "GraphQL denied",
		},
		"another read failure": {
			readErr: errors.New("socket closed"),
			want:    "socket closed",
		},
		"a REST refusal with no reason": {
			readErr: &APIError{Status: 403, message: "refusal message"},
			want:    "refusal message",
		},
		"a GraphQL refusal with no reason": {
			readErr: &mergeChecksRefusal{},
			want:    "GitHub refused: ",
		},
	} {
		t.Run(name, func(t *testing.T) {
			pr := mergeCheckPR()
			key := scratch + "@merge7"
			d, _, _, logs, _ := mergeCheckFixture([]ClosedPR{pr}, nil, map[string]error{key: tt.readErr})
			if err := noticeFailedMergeCommitChecks(context.Background(), d, []string{scratch}); err != nil {
				t.Fatal(err)
			}
			if noticesRaised(d) != 0 {
				t.Fatalf("raised %d notices, want nothing for an unread check", noticesRaised(d))
			}
			got := logs.String()
			if !strings.Contains(got, "msg=mergeChecksUnread") ||
				!strings.Contains(got, `reason="`+tt.want+`"`) {
				t.Fatalf("log = %q, want the refused read with reason %q", got, tt.want)
			}
		})
	}
}

// noticesRaised counts the notices the fixture's store was asked to raise.
func noticesRaised(d Deps) int {
	return len(d.Notices.(*storedNotices).raised)
}

func TestPollChecksOnlyMergedRunnerMergeCommits(t *testing.T) {
	merged := pollAt.Add(-time.Hour)
	prs := []ClosedPR{
		{Number: 1, Head: runBranch, MergedAt: merged, MergeCommit: "m1"},
		{Number: 2, Head: runBranch, MergeCommit: "m2"},
		{Number: 3, Head: "feature/x", MergedAt: merged, MergeCommit: "m3"},
		{Number: 4, Head: runBranch, MergedAt: merged},
	}
	key := scratch + "@m1"
	runs := map[string][]checkRun{
		key: {{ID: 1, Name: "deploy", Status: "in_progress"}},
	}
	d, _, _, _, gh := mergeCheckFixture(prs, runs, nil)
	if _, err := Poll(context.Background(), d, Config{Repos: []string{scratch}}); err != nil {
		t.Fatal(err)
	}
	if want := []string{key}; !slices.Equal(gh.calls, want) {
		t.Fatalf("read %v, want only %v", gh.calls, want)
	}
}

func TestPollIgnoresMergeCommitChecksOlderThanTheLookback(t *testing.T) {
	pr := mergeCheckPR()
	pr.MergeCommit = "old"
	pr.MergedAt = pollAt.Add(-mergeCommitCheckLookback - time.Hour)
	key := scratch + "@old"
	runs := map[string][]checkRun{
		key: {{ID: 1, Name: "deploy", Status: "completed", Conclusion: "failure"}},
	}
	d, _, _, _, gh := mergeCheckFixture([]ClosedPR{pr}, runs, nil)
	if err := noticeFailedMergeCommitChecks(context.Background(), d, []string{scratch}); err != nil {
		t.Fatal(err)
	}
	if len(gh.calls) != 0 || noticesRaised(d) != 0 {
		t.Fatalf("read %v and raised %d notices, want old merge ignored", gh.calls, noticesRaised(d))
	}
}

func TestMergeCommitChecksIgnoreAFutureMergeTime(t *testing.T) {
	pr := mergeCheckPR()
	pr.MergeCommit = "future"
	pr.MergedAt = pollAt.Add(time.Hour)
	key := scratch + "@future"
	runs := map[string][]checkRun{
		key: {{ID: 1, Name: "deploy", Status: "completed", Conclusion: "failure"}},
	}
	d, _, _, _, gh := mergeCheckFixture([]ClosedPR{pr}, runs, nil)
	if err := noticeFailedMergeCommitChecks(context.Background(), d, []string{scratch}); err != nil {
		t.Fatal(err)
	}
	if len(gh.calls) != 0 || noticesRaised(d) != 0 {
		t.Fatalf("read %v and raised %d notices, want a future merge ignored", gh.calls, noticesRaised(d))
	}
}

func TestMergeCommitChecksBoundTheReadsPerPollNewestFirst(t *testing.T) {
	const other = "octo/other"
	var scratchPRs, otherPRs []ClosedPR
	for i := range 26 {
		scratchPRs = append(scratchPRs, ClosedPR{
			Number:      i + 1,
			Head:        runBranch,
			MergeCommit: fmt.Sprintf("s%d", i),
			MergedAt:    pollAt.Add(-time.Duration(100+i) * time.Minute),
		})
		otherPRs = append(otherPRs, ClosedPR{
			Number:      i + 1,
			Head:        runBranch,
			MergeCommit: fmt.Sprintf("o%d", i),
			MergedAt:    pollAt.Add(-time.Duration(i) * time.Minute),
		})
	}
	slices.Reverse(scratchPRs)
	slices.Reverse(otherPRs)
	d, _, _, logs, gh := mergeCheckFixture(scratchPRs, nil, nil)
	d.PullRequests.(*fakePullRequests).closed[other] = otherPRs
	if err := noticeFailedMergeCommitChecks(context.Background(), d, []string{scratch, other}); err != nil {
		t.Fatal(err)
	}
	if len(gh.calls) != mergeCommitChecksPerPoll {
		t.Fatalf("read %d commits, want %d", len(gh.calls), mergeCommitChecksPerPoll)
	}
	var want []string
	for i := range 26 {
		want = append(want, other+"@"+fmt.Sprintf("o%d", i))
	}
	for i := range 24 {
		want = append(want, scratch+"@"+fmt.Sprintf("s%d", i))
	}
	if !slices.Equal(gh.calls, want) {
		t.Fatalf("reads %v, want the newest commits across repositories first", gh.calls)
	}
	got := logs.String()
	if !strings.Contains(got, "msg=mergeChecksSkipped") || !strings.Contains(got, "count=2") {
		t.Fatalf("log = %q, want the two skipped merges counted", got)
	}
}

func TestFailedMergeCommitChecksNamesCompletedFailuresOnly(t *testing.T) {
	runs := []checkRun{
		{ID: 1, Name: "go", Status: "completed", Conclusion: "success"},
		{ID: 2, Name: "web", Status: "completed", Conclusion: "skipped"},
		{ID: 3, Name: "deploy", Status: "in_progress"},
		{ID: 4, Name: "lint", Status: "completed", Conclusion: "failure"},
		{ID: 5, Name: "fmt", Status: "completed", Conclusion: "neutral"},
		{ID: 6, Name: "test", Status: "completed", Conclusion: "cancelled"},
		{ID: 7, Name: "old", Status: "completed", Conclusion: "failure"},
		{ID: 8, Name: "old", Status: "completed", Conclusion: "success"},
		{ID: 9, Name: "rerun", Status: "completed", Conclusion: "success"},
		{ID: 10, Name: "rerun", Status: "completed", Conclusion: "timed_out"},
		{ID: 11, Name: "again", Status: "completed", Conclusion: "failure"},
		{ID: 12, Name: "again", Status: "in_progress"},
		{ID: 13, Name: "", Status: "completed", Conclusion: "failure"},
	}
	if got, want := failedMergeCommitChecks(runs), []string{"lint", "rerun", "test"}; !slices.Equal(got, want) {
		t.Fatalf("failed checks = %v, want %v", got, want)
	}
}

func TestFailedMergeCommitNoticeFallsBackToThePullRequestURL(t *testing.T) {
	pr := mergeCheckPR()
	pr.URL = ""
	n := failedMergeCommitNotice(scratch, pr, "deploy")
	if n.Link != "https://github.com/octo/scratch/pull/7" {
		t.Fatalf("link = %q, want the pull request's URL", n.Link)
	}
}

func TestFailedMergeCommitCheckNeverRevertsLatchesOrRetries(t *testing.T) {
	pr := mergeCheckPR()
	key := scratch + "@merge7"
	runs := map[string][]checkRun{
		key: {{ID: 1, Name: "deploy", Status: "completed", Conclusion: "failure"}},
	}
	d, _, poster, _, _ := mergeCheckFixture([]ClosedPR{pr}, runs, nil)
	escapes := &fakeEscapes{}
	reverts := &fakeReverts{}
	q := &fakeQueue{}
	d.Escapes = escapes
	d.Reverts = reverts
	d.Queue = q
	if _, err := Poll(context.Background(), d, Config{Repos: []string{scratch}}); err != nil {
		t.Fatal(err)
	}
	if len(poster.posts) != 1 {
		t.Fatalf("posted %+v, want the notice sent", poster.posts)
	}
	if len(escapes.escapes) != 0 || len(reverts.reverts) != 0 ||
		len(q.requeued) != 0 || len(q.released) != 0 || len(q.tryClaims) != 0 {
		t.Fatalf("escapes %v, reverts %v, requeued %v, released %v, claims %v, want no action",
			escapes.escapes, reverts.reverts, q.requeued, q.released, q.tryClaims)
	}
}

func TestCachedPullRequestsServesOneSuccessfulListing(t *testing.T) {
	base := &fakePullRequests{closed: map[string][]ClosedPR{scratch: {{Number: 7}}}}
	cached := withCachedClosedPullRequests(base)
	first, err := cached.Closed(context.Background(), scratch)
	if err != nil || len(first) != 1 || first[0].Number != 7 {
		t.Fatalf("first listing = %v, err = %v, want #7", first, err)
	}
	base.closed[scratch] = []ClosedPR{{Number: 8}}
	second, err := cached.Closed(context.Background(), scratch)
	if err != nil || len(second) != 1 || second[0].Number != 7 {
		t.Fatalf("second listing = %v, err = %v, want the first cached listing", second, err)
	}
}

func TestCachedPullRequestsRetriesAFailedListing(t *testing.T) {
	base := &fakePullRequests{
		closed:     map[string][]ClosedPR{scratch: {{Number: 7}}},
		closedErr:  context.Canceled,
		failClosed: scratch,
	}
	cached := withCachedClosedPullRequests(base)
	if _, err := cached.Closed(context.Background(), scratch); !errors.Is(err, context.Canceled) {
		t.Fatalf("first listing err = %v, want the failure", err)
	}
	base.closedErr = nil
	prs, err := cached.Closed(context.Background(), scratch)
	if err != nil || len(prs) != 1 || prs[0].Number != 7 {
		t.Fatalf("second listing = %v, err = %v, want a retried read", prs, err)
	}
}

func TestCachedPullRequestsCachesATruncatedListing(t *testing.T) {
	base := &fakePullRequests{
		closed:    map[string][]ClosedPR{scratch: {{Number: 7}}},
		closedErr: ErrClosedTruncated,
		keepOnErr: true,
	}
	cached := withCachedClosedPullRequests(base)
	prs, err := cached.Closed(context.Background(), scratch)
	if !errors.Is(err, ErrClosedTruncated) || len(prs) != 1 || prs[0].Number != 7 {
		t.Fatalf("first listing = %v, err = %v, want #7 truncated", prs, err)
	}
	base.closed[scratch] = []ClosedPR{{Number: 8}}
	base.closedErr = nil
	prs, err = cached.Closed(context.Background(), scratch)
	if !errors.Is(err, ErrClosedTruncated) || len(prs) != 1 || prs[0].Number != 7 {
		t.Fatalf("second listing = %v, err = %v, want the cached truncated listing", prs, err)
	}
}

func TestMergeCommitChecksLogListingFailureWithReason(t *testing.T) {
	d, _, _, logs, gh := mergeCheckFixture(nil, nil, nil)
	d.PullRequests = &fakePullRequests{
		closedErr:  &APIError{Status: 403, Reason: "Repository access blocked", message: "GitHub refused: blocked"},
		failClosed: scratch,
	}
	if err := noticeFailedMergeCommitChecks(context.Background(), d, []string{scratch}); err != nil {
		t.Fatal(err)
	}
	if len(gh.calls) != 0 {
		t.Fatalf("read %v, want no check read after a listing failure", gh.calls)
	}
	got := logs.String()
	if !strings.Contains(got, "msg=mergeChecksListingFailed") ||
		!strings.Contains(got, `reason="Repository access blocked"`) {
		t.Fatalf("log = %q, want the listing failure with GitHub's reason", got)
	}
}

func TestMergeCommitChecksReadsATruncatedListing(t *testing.T) {
	pr := mergeCheckPR()
	key := scratch + "@merge7"
	runs := map[string][]checkRun{
		key: {{ID: 1, Name: "deploy", Status: "completed", Conclusion: "failure"}},
	}
	d, _, _, _, gh := mergeCheckFixture([]ClosedPR{pr}, runs, nil)
	pulls := d.PullRequests.(*fakePullRequests)
	pulls.closedErr, pulls.keepOnErr = ErrClosedTruncated, true
	if err := noticeFailedMergeCommitChecks(context.Background(), d, []string{scratch}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(gh.calls, []string{key}) || noticesRaised(d) != 1 {
		t.Fatalf("read %v and raised %d notices, want the truncated listing still read", gh.calls, noticesRaised(d))
	}
}

func TestMergeCommitChecksLogsWhenTheReaderIsNotImplemented(t *testing.T) {
	d := pollDeps(fakeSource{}, &fakeQueue{}, &fakeWorkflow{})
	d.Checks.GitHub = readerlessChecksGitHub{}
	var logs bytes.Buffer
	d.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	if err := noticeFailedMergeCommitChecks(context.Background(), d, []string{scratch}); err != nil {
		t.Fatal(err)
	}
	got := logs.String()
	if !strings.Contains(got, "msg=mergeChecksUnavailable") || !strings.Contains(got, "reason=") {
		t.Fatalf("log = %q, want the missing reader logged", got)
	}
}

func TestMergeCommitChecksStopOnACancelledContextBeforeListing(t *testing.T) {
	pr := mergeCheckPR()
	d, _, _, logs, gh := mergeCheckFixture([]ClosedPR{pr}, nil, nil)
	pulls := &recordingPullRequests{fakePullRequests: d.PullRequests.(*fakePullRequests)}
	d.PullRequests = pulls
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := noticeFailedMergeCommitChecks(ctx, d, []string{scratch})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want the context error returned", err)
	}
	if len(pulls.calls) != 0 || len(gh.calls) != 0 {
		t.Fatalf("listed %v and read %v, want nothing under a cancelled context", pulls.calls, gh.calls)
	}
	if !strings.Contains(logs.String(), "msg=mergeChecksStopped") {
		t.Fatalf("log = %q, want the stop logged", logs.String())
	}
}

func TestMergeCommitChecksStopWhenTheContextEndsMidListing(t *testing.T) {
	pr := mergeCheckPR()
	d, _, _, logs, gh := mergeCheckFixture([]ClosedPR{pr}, nil, nil)
	ctx, cancel := context.WithCancel(context.Background())
	pulls := &cancellingPullRequests{fakePullRequests: d.PullRequests.(*fakePullRequests), cancel: cancel}
	d.PullRequests = pulls
	err := noticeFailedMergeCommitChecks(ctx, d, []string{scratch})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want the context error returned", err)
	}
	if pulls.calls != 1 || len(gh.calls) != 0 {
		t.Fatalf("listed %d and read %v, want the listing read and no check read", pulls.calls, gh.calls)
	}
	if !strings.Contains(logs.String(), "msg=mergeChecksStopped") {
		t.Fatalf("log = %q, want the stop logged", logs.String())
	}
}

func TestMergeCommitChecksReportANoticeThatCouldNotBeRaised(t *testing.T) {
	pr := mergeCheckPR()
	key := scratch + "@merge7"
	runs := map[string][]checkRun{
		key: {{ID: 1, Name: "deploy", Status: "completed", Conclusion: "failure"}},
	}
	d, notices, _, logs, _ := mergeCheckFixture([]ClosedPR{pr}, runs, nil)
	storeErr := errors.New("store unavailable")
	notices.raiseErr = storeErr
	err := noticeFailedMergeCommitChecks(context.Background(), d, []string{scratch})
	if !errors.Is(err, storeErr) {
		t.Fatalf("err = %v, want the store failure returned", err)
	}
	got := logs.String()
	if !strings.Contains(got, "msg=mergeChecksNoticeNotRaised") ||
		!strings.Contains(got, "store unavailable") {
		t.Fatalf("log = %q, want the raise failure logged", got)
	}
}

func TestPollLogsTheMergeCommitChecksPhase(t *testing.T) {
	d, _, _, logs, _ := mergeCheckFixture(nil, nil, nil)
	if _, err := Poll(context.Background(), d, Config{Repos: []string{scratch}}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), "msg=pollPhase phase=mergeCommitChecks ms=") {
		t.Fatalf("log = %q, want the mergeCommitChecks phase timed", logs.String())
	}
}

func TestPollReadsTheClosedListingOnceForMergeCommitChecks(t *testing.T) {
	pr := mergeCheckPR()
	key := scratch + "@merge7"
	runs := map[string][]checkRun{
		key: {{ID: 1, Name: "deploy", Status: "completed", Conclusion: "failure"}},
	}
	d, _, poster, _, _ := mergeCheckFixture([]ClosedPR{pr}, runs, nil)
	rec := &recordingPullRequests{fakePullRequests: d.PullRequests.(*fakePullRequests)}
	d.PullRequests = rec
	if _, err := Poll(context.Background(), d, Config{Repos: []string{scratch}}); err != nil {
		t.Fatal(err)
	}
	if want := []string{scratch}; !slices.Equal(rec.calls, want) {
		t.Fatalf("closed listings read = %v, want %v once through the poll", rec.calls, want)
	}
	if len(poster.posts) != 1 {
		t.Fatalf("posted %+v, want the notice sent", poster.posts)
	}
}

func TestPollBoundsTheMergeCommitCheckPhase(t *testing.T) {
	pr := mergeCheckPR()
	key := scratch + "@merge7"
	runs := map[string][]checkRun{
		key: {{ID: 1, Name: "deploy", Status: "in_progress"}},
	}
	d, _, _, _, gh := mergeCheckFixture([]ClosedPR{pr}, runs, nil)
	if _, err := Poll(context.Background(), d, Config{Repos: []string{scratch}}); err != nil {
		t.Fatal(err)
	}
	if len(gh.deadlines) != 1 {
		t.Fatalf("deadlines = %v, want one check read", gh.deadlines)
	}
	left := time.Until(gh.deadlines[0])
	if gh.deadlines[0].IsZero() || left > mergeCommitChecksTimeout || left < 20*time.Second {
		t.Fatalf("phase deadline = %v away, want %v", left, mergeCommitChecksTimeout)
	}
}

func TestGitHubMergeCommitCheckRunsReadsStatusCheckRollup(t *testing.T) {
	var calls int
	var path, auth string
	var req struct {
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables"`
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		path, auth = r.URL.Path, r.Header.Get("Authorization")
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decoding the request: %v", err)
		}
		_, _ = io.WriteString(w, `{"data":{"repository":{"object":{"statusCheckRollup":{"contexts":{"totalCount":4,"nodes":[
			{"__typename":"CheckRun","databaseId":10,"name":"go","status":"COMPLETED","conclusion":"SUCCESS"},
			{"__typename":"CheckRun","databaseId":11,"name":"deploy","status":"COMPLETED","conclusion":"FAILURE"},
			{"__typename":"CheckRun","databaseId":12,"name":"web","status":"IN_PROGRESS","conclusion":null},
			{"__typename":"StatusContext","context":"lint","state":"ERROR"}]}}}}}}`)
	}))
	defer srv.Close()

	got, err := (GitHub{Endpoint: srv.URL, Token: "t", Client: srv.Client()}).
		mergeCommitCheckRuns(context.Background(), "octo/private", "abc123")
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 || path != "/graphql" || auth != "Bearer t" {
		t.Fatalf("%d requests to %s with %q, want one to /graphql", calls, path, auth)
	}
	if req.Variables["owner"] != "octo" || req.Variables["name"] != "private" ||
		req.Variables["oid"] != "abc123" || strings.Contains(req.Query, "octo/private") {
		t.Fatalf("variables = %v, query %q, want the repository and commit passed as variables", req.Variables, req.Query)
	}
	for _, want := range []string{"statusCheckRollup", "contexts(first: 100)", "totalCount", "databaseId", "CheckRun"} {
		if !strings.Contains(req.Query, want) {
			t.Fatalf("query %q, want %q read", req.Query, want)
		}
	}
	want := []checkRun{
		{ID: 10, Name: "go", Status: "completed", Conclusion: "success"},
		{ID: 11, Name: "deploy", Status: "completed", Conclusion: "failure"},
		{ID: 12, Name: "web", Status: "in_progress"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("check runs = %+v, want %+v", got, want)
	}
}

func TestGitHubMergeCommitCheckRunsTakesAPartialReplyWithData(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"data":{"repository":{"object":{"statusCheckRollup":{"contexts":{"totalCount":1,"nodes":[
			{"__typename":"CheckRun","databaseId":1,"name":"deploy","status":"COMPLETED","conclusion":"FAILURE"}]}}}}},
			"errors":[{"message":"partial data"}]}`)
	}))
	defer srv.Close()
	got, err := (GitHub{Endpoint: srv.URL, Token: "t", Client: srv.Client()}).
		mergeCommitCheckRuns(context.Background(), "octo/private", "abc123")
	want := []checkRun{{ID: 1, Name: "deploy", Status: "completed", Conclusion: "failure"}}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("check runs = %+v, err = %v, want %+v from the partial reply", got, err, want)
	}
}

func TestGitHubMergeCommitCheckRunsReturnsNoneWhenTheCommitHasNoRollup(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"data":{"repository":{"object":{"statusCheckRollup":null}}}}`)
	}))
	defer srv.Close()
	got, err := (GitHub{Endpoint: srv.URL, Token: "t", Client: srv.Client()}).
		mergeCommitCheckRuns(context.Background(), "octo/private", "abc123")
	if err != nil || len(got) != 0 {
		t.Fatalf("check runs = %v, err = %v, want none and no error", got, err)
	}
}

func TestGitHubMergeCommitCheckRunsReportsGitHubRefusal(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"errors":[{"message":"Resource not accessible by integration"}]}`)
	}))
	defer srv.Close()
	_, err := (GitHub{Endpoint: srv.URL, Token: "t", Client: srv.Client()}).
		mergeCommitCheckRuns(context.Background(), "octo/private", "abc123")
	var refused *mergeChecksRefusal
	if err == nil || !errors.As(err, &refused) || refused.reason != "Resource not accessible by integration" {
		t.Fatalf("err = %v, want GitHub's refusal reason", err)
	}
}

func TestGitHubMergeCommitCheckRunsReportsAMissingRepositoryOrCommit(t *testing.T) {
	for name, tt := range map[string]struct {
		reply string
		want  string
	}{
		"no repository": {
			reply: `{"data":{"repository":null}}`,
			want:  "no repository",
		},
		"no commit": {
			reply: `{"data":{"repository":{"object":null}}}`,
			want:  "no commit",
		},
		"a refusal, no data": {
			reply: `{"data":{"repository":null},"errors":[{"message":"Could not resolve to a Repository"}]}`,
			want:  "Could not resolve to a Repository",
		},
		"a refusal, no commit": {
			reply: `{"data":{"repository":{"object":null}},"errors":[{"message":"Could not resolve to a Commit"}]}`,
			want:  "Could not resolve to a Commit",
		},
		"empty data envelope": {
			reply: `{}`,
			want:  "no repository",
		},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, tt.reply)
			}))
			defer srv.Close()
			_, err := (GitHub{Endpoint: srv.URL, Token: "t", Client: srv.Client()}).
				mergeCommitCheckRuns(context.Background(), "octo/private", "abc123")
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestGitHubMergeCommitCheckRunsReportsAReplyThatDoesNotDecode(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "not json")
	}))
	defer srv.Close()
	_, err := (GitHub{Endpoint: srv.URL, Token: "t", Client: srv.Client()}).
		mergeCommitCheckRuns(context.Background(), "octo/private", "abc123")
	if err == nil || !strings.Contains(err.Error(), "decoding") {
		t.Fatalf("err = %v, want the decoding failure", err)
	}
}

func TestGitHubMergeCommitCheckRunsRefusesAMalformedRepository(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { calls++ }))
	defer srv.Close()
	_, err := (GitHub{Endpoint: srv.URL, Token: "t", Client: srv.Client()}).
		mergeCommitCheckRuns(context.Background(), "octo", "abc123")
	if err == nil || !strings.Contains(err.Error(), "owner/name") || calls != 0 {
		t.Fatalf("err = %v after %d requests, want a malformed repository refused", err, calls)
	}
}

func TestGitHubMergeCommitCheckRunsRefusesMoreChecksThanOneReadHolds(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"data":{"repository":{"object":{"statusCheckRollup":{"contexts":{"totalCount":101,"nodes":[
			{"__typename":"CheckRun","databaseId":1,"name":"go","status":"COMPLETED","conclusion":"SUCCESS"}]}}}}}}`)
	}))
	defer srv.Close()
	_, err := (GitHub{Endpoint: srv.URL, Token: "t", Client: srv.Client()}).
		mergeCommitCheckRuns(context.Background(), "octo/private", "abc123")
	if err == nil || !strings.Contains(err.Error(), "exceed") {
		t.Fatalf("err = %v, want the checks over one read reported", err)
	}
}
