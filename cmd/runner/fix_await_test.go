package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/alvintoh/forge-wingman/internal/runner"
)

// awaitClock is a clock a wait drives: Now returns its time and Sleep moves it
// forward, so a deadline is measured without sleeping.
type awaitClock struct {
	now   time.Time
	slept time.Duration
}

func (c *awaitClock) Now() time.Time { return c.now }

func (c *awaitClock) Sleep(_ context.Context, d time.Duration) error {
	c.now, c.slept = c.now.Add(d), c.slept+d
	return nil
}

// awaitStart is the time every wait test measures from.
var awaitStart = time.Date(2026, 11, 13, 10, 0, 0, 0, time.UTC)

// reviewClient starts a fake repository holding one head's statuses and one pull
// request's comments, and returns the client that reads them.
func reviewClient(t *testing.T, statuses []commitStatusEntry, comments []map[string]any) pullRequests {
	t.Helper()
	f := &fakePulls{pull: openPull("t", "", headSHA), statusList: statuses, comments: comments}
	return f.client(f.start(t))
}

// reviewAt is the first poll of the review of sha.
func reviewAt(ctx context.Context, gh pullRequests, number int, sha string) (fixAwaitOutcome, bool, error) {
	return (&reviewReader{gh: gh, number: number, sha: sha, now: time.Now}).read(ctx)
}

// statusOf is one commit status the review posts, created at created.
func statusOf(state, description string, created time.Time) commitStatusEntry {
	return commitStatusEntry{State: state, Description: description, Context: prReviewStatusContext, CreatedAt: created}
}

// reviewCommentOf is the review comment this workflow posts, carrying body.
func reviewCommentOf(body string) map[string]any {
	return map[string]any{"id": 41, "body": body, "user": map[string]string{"login": prReviewCommentAuthor}}
}

// noReview is a read that never reports a verdict, which is a review that never
// posts.
func noReview(context.Context) (fixAwaitOutcome, bool, error) {
	return fixAwaitOutcome{}, false, nil
}

// envFor is a step's environment pointed at the API at url.
func envFor(t *testing.T, url string) func(string) string {
	t.Helper()
	output := filepath.Join(t.TempDir(), "output")
	return func(k string) string {
		switch k {
		case "GITHUB_API_URL":
			return url
		case "GH_TOKEN":
			return "gh-token"
		case "GITHUB_REPOSITORY":
			return "o/r"
		case "GITHUB_OUTPUT":
			return output
		}
		return ""
	}
}

// serveEmptyReview answers every read with an empty status list, so a run that
// reaches GitHub finds no review.
func serveEmptyReview(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "[]")
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestFixAwaitRefusesWhatItCannotRead(t *testing.T) {
	started := time.Now().UTC().Format(time.RFC3339)
	fast := []string{"-timeout", "10ms", "-interval", "1ms", "-started", started}
	for _, tt := range []struct {
		name string
		args []string
		want string
	}{
		{"a pull request that is not a number", append([]string{"-pr", "seven", "-sha", headSHA}, fast...), "invalid value"},
		{"no pull request", append([]string{"-sha", headSHA}, fast...), "needs -pr and a -sha"},
		{"a sha that is not a commit", append([]string{"-pr", "7", "-sha", "abc"}, fast...), "needs -pr and a -sha"},
		{"a timeout of zero", []string{"-pr", "7", "-sha", headSHA, "-timeout", "0", "-started", started}, "positive -timeout"},
		{"an interval of zero", []string{"-pr", "7", "-sha", headSHA, "-interval", "0", "-started", started}, "positive -timeout"},
		{"a start that is not a time", []string{"-pr", "7", "-sha", headSHA, "-started", "yesterday"}, "RFC3339"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			err := fixAwait(context.Background(), logger, envFor(t, serveEmptyReview(t)), tt.args)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestFixAwaitFailsWhenGitHubDoes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	args := []string{"-pr", "7", "-sha", headSHA, "-timeout", "10ms", "-interval", "1ms",
		"-started", time.Now().UTC().Format(time.RFC3339)}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := fixAwait(context.Background(), logger, envFor(t, srv.URL), args); err == nil {
		t.Fatal("a failed read was reported as an outcome")
	}
}

func TestReviewAtFailsWhenTheCommentsCannotBeRead(t *testing.T) {
	statuses := []commitStatusEntry{statusOf("failure", findingsStatusDescription+museModel, awaitStart)}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/comments"):
			w.WriteHeader(http.StatusInternalServerError)
		case strings.Contains(r.URL.Path, "/pulls/"):
			_ = json.NewEncoder(w).Encode(openPull("t", "", headSHA, autoMergeEligibleLabel))
		default:
			_ = json.NewEncoder(w).Encode(statuses)
		}
	}))
	t.Cleanup(srv.Close)
	gh := pullRequests{API: srv.URL, Token: "gh-token", Repo: "o/r"}
	if _, _, err := reviewAt(context.Background(), gh, 7, headSHA); err == nil {
		t.Fatal("a failed comment read was reported as no review yet")
	}
}

// A pull request that cannot be read fails the poll rather than reading as no
// review yet: the wait must not carry on over a state it could not read.
func TestReviewAtFailsWhenThePullCannotBeRead(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/pulls/") {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode([]commitStatusEntry{})
	}))
	t.Cleanup(srv.Close)
	gh := pullRequests{API: srv.URL, Token: "gh-token", Repo: "o/r"}
	if _, ok, err := reviewAt(context.Background(), gh, 7, headSHA); err == nil || ok {
		t.Fatalf("ok = %v, err = %v, want the read's error and no outcome", ok, err)
	}
}

// A statuses read that fails also fails the poll, with the pull request itself
// read cleanly: the wait must not carry on over a review it could not read.
func TestReviewAtFailsWhenTheStatusesCannotBeRead(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/pulls/") {
			_ = json.NewEncoder(w).Encode(openPull("t", "", headSHA, autoMergeEligibleLabel))
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	gh := pullRequests{API: srv.URL, Token: "gh-token", Repo: "o/r"}
	if _, ok, err := reviewAt(context.Background(), gh, 7, headSHA); err == nil || ok {
		t.Fatalf("ok = %v, err = %v, want the read's error and no outcome", ok, err)
	}
}

// A pull request that has already merged stops the wait whatever its review says:
// a findings status posted before the merge would otherwise start a round
// against a branch that no longer takes commits.
func TestReviewAtStopsOnAMergedPullRequest(t *testing.T) {
	merged := openPull("t", "", headSHA, autoMergeEligibleLabel)
	merged["merged"] = true
	f := &fakePulls{pull: merged, statusList: []commitStatusEntry{statusOf("failure", findingsStatusDescription+museModel, awaitStart)},
		comments: []map[string]any{reviewCommentOf(renderReviewComment(verdict("findings", "x is missing", museModel), headSHA, "", mergeNote{}))}}
	gh := f.client(f.start(t))
	got, ok, err := reviewAt(context.Background(), gh, 7, headSHA)
	if err != nil {
		t.Fatal(err)
	}
	if !ok || got.Decision != fixAwaitStop || got.Reason != runner.AwaitReasonMerged || got.Findings != "" {
		t.Fatalf("outcome = %+v, ok = %v, want a stop on the merge with no findings", got, ok)
	}
	if !strings.Contains(got.Detail, headSHA[:12]) {
		t.Fatalf("detail = %q, want the merged head named", got.Detail)
	}
}

// The step reports the merged stop as a stop, and names no commit to review.
func TestFixAwaitReportsTheMergedStop(t *testing.T) {
	merged := openPull("t", "", headSHA, autoMergeEligibleLabel)
	merged["merged"] = true
	f := &fakePulls{pull: merged}
	getenv := f.start(t)
	args := []string{"-pr", "7", "-sha", headSHA, "-timeout", "1m", "-interval", "1ms",
		"-started", time.Now().UTC().Format(time.RFC3339)}
	if err := fixAwait(context.Background(), quietLogger(), getenv, args); err != nil {
		t.Fatal(err)
	}
	out := readOutput(t, getenv)
	if !strings.Contains(out, "decision=stop") || !strings.Contains(out, "reason=merged") {
		t.Fatalf("outputs = %q, want a stop on the merge", out)
	}
}

func TestReviewAtStopsOnAFindingsStatusWithNoFindings(t *testing.T) {
	body := renderReviewComment(verdict("findings", "", museModel), headSHA, "", mergeNote{})
	statuses := []commitStatusEntry{statusOf("failure", findingsStatusDescription+museModel, awaitStart)}
	gh := reviewClient(t, statuses, []map[string]any{reviewCommentOf(body)})
	got, ok, err := reviewAt(context.Background(), gh, 7, headSHA)
	if err != nil {
		t.Fatal(err)
	}
	if !ok || got.Decision != fixAwaitStop || got.Reason != fixAwaitReasonError || !strings.Contains(got.Detail, "lists no findings") {
		t.Fatalf("outcome = %+v, ok = %v, want a stop rather than a round with nothing to fix", got, ok)
	}
}

func TestWriteFixAwaitOutputsRefusesADetailThatSpansLines(t *testing.T) {
	path := filepath.Join(t.TempDir(), "output")
	out := fixAwaitOutcome{Decision: fixAwaitStop, Detail: "first line\nsecond line"}
	if err := writeFixAwaitOutputs(path, out); err == nil {
		t.Fatal("a detail spanning lines was written rather than refused")
	}
	if _, err := os.Stat(path); err == nil {
		t.Fatal("a refused write left an output file behind")
	}
}

func TestReviewAtReadsACleanReview(t *testing.T) {
	gh := reviewClient(t, []commitStatusEntry{statusOf("success", cleanStatusDescription+museModel, awaitStart)}, nil)
	got, ok, err := reviewAt(context.Background(), gh, 7, headSHA)
	if err != nil {
		t.Fatal(err)
	}
	if !ok || got.Decision != fixAwaitStop || got.Reason != fixAwaitReasonClean || got.Findings != "" {
		t.Fatalf("outcome = %+v, ok = %v, want a stop with no findings", got, ok)
	}
}

func TestReviewAtReadsTheFindingsAtTheHeadTheyName(t *testing.T) {
	findings := "the retry never bounds its attempts\nthe timeout is hard-coded"
	body := renderReviewComment(verdict("findings", findings, museModel), headSHA, "", mergeNote{})
	statuses := []commitStatusEntry{statusOf("failure", findingsStatusDescription+museModel+"; see the review comment", awaitStart)}
	gh := reviewClient(t, statuses, []map[string]any{reviewCommentOf(body)})
	got, ok, err := reviewAt(context.Background(), gh, 7, headSHA)
	if err != nil {
		t.Fatal(err)
	}
	if !ok || got.Decision != fixAwaitContinue || got.Reason != fixAwaitReasonFindings || got.Findings != findings {
		t.Fatalf("outcome = %+v, ok = %v, want the findings the comment lists", got, ok)
	}
}

func TestReviewAtKeepsPollingForACommentOfAnotherHead(t *testing.T) {
	body := renderReviewComment(verdict("findings", "x is missing", museModel), movedSHA, "", mergeNote{})
	statuses := []commitStatusEntry{statusOf("failure", findingsStatusDescription+museModel, awaitStart)}
	gh := reviewClient(t, statuses, []map[string]any{reviewCommentOf(body)})
	if got, ok, err := reviewAt(context.Background(), gh, 7, headSHA); err != nil || ok {
		t.Fatalf("outcome = %+v, ok = %v, err = %v, want the poll to continue", got, ok, err)
	}
}

func TestReviewAtKeepsPollingWhenTheCommentNamesNoHead(t *testing.T) {
	body := renderReviewComment(verdict("clean", "", museModel), movedSHA, "", mergeNote{})
	statuses := []commitStatusEntry{statusOf("failure", findingsStatusDescription+museModel, awaitStart)}
	gh := reviewClient(t, statuses, []map[string]any{reviewCommentOf(body)})
	if got, ok, err := reviewAt(context.Background(), gh, 7, headSHA); err != nil || ok {
		t.Fatalf("outcome = %+v, ok = %v, err = %v, want the poll to continue", got, ok, err)
	}
}

func TestReviewAtStopsOnANoVerdict(t *testing.T) {
	for name, description := range map[string]string{
		"an exhausted allowance":             noVerdictAllowanceStatusDescription,
		"an exhausted allowance that merges": noVerdictAllowanceMergeStatusDescription,
		"a failed review":                    noVerdictFailedStatusDescription,
	} {
		t.Run(name, func(t *testing.T) {
			gh := reviewClient(t, []commitStatusEntry{statusOf("failure", description, awaitStart)}, nil)
			got, ok, err := reviewAt(context.Background(), gh, 7, headSHA)
			if err != nil {
				t.Fatal(err)
			}
			if !ok || got.Decision != fixAwaitStop || got.Reason != "no-verdict" || got.Detail != description {
				t.Fatalf("outcome = %+v, ok = %v, want a stop for no verdict", got, ok)
			}
		})
	}
}

func TestReviewAtStopsOnAnErrorStatus(t *testing.T) {
	description := skipDescriptions[skipTicketNotFound]
	gh := reviewClient(t, []commitStatusEntry{statusOf("error", description, awaitStart)}, nil)
	got, ok, err := reviewAt(context.Background(), gh, 7, headSHA)
	if err != nil {
		t.Fatal(err)
	}
	if !ok || got.Decision != fixAwaitStop || got.Reason != fixAwaitReasonError || got.Detail != description {
		t.Fatalf("outcome = %+v, ok = %v, want a stop carrying the status's reason", got, ok)
	}
}

func TestReviewAtKeepsPollingWithoutAVerdictStatus(t *testing.T) {
	for name, statuses := range map[string][]commitStatusEntry{
		"no status at all":  nil,
		"another context":   {{State: "success", Description: cleanStatusDescription + museModel, Context: "go"}},
		"a pending review":  {{State: "pending", Context: prReviewStatusContext}},
		"an unknown status": {statusOf("success", "Reviewed by someone", awaitStart)},
	} {
		t.Run(name, func(t *testing.T) {
			gh := reviewClient(t, statuses, nil)
			if got, ok, err := reviewAt(context.Background(), gh, 7, headSHA); err != nil || ok {
				t.Fatalf("outcome = %+v, ok = %v, err = %v, want the poll to continue", got, ok, err)
			}
		})
	}
}

func TestReviewAtKeepsPollingOnAFailureItDoesNotRecognise(t *testing.T) {
	gh := reviewClient(t, []commitStatusEntry{statusOf("failure", "Something else failed", awaitStart)}, nil)
	if got, ok, err := reviewAt(context.Background(), gh, 7, headSHA); err != nil || ok {
		t.Fatalf("outcome = %+v, ok = %v, err = %v, want the poll to continue", got, ok, err)
	}
}

func TestReviewAtReadsTheMarkedCommentBehindAnUnmarkedOne(t *testing.T) {
	summary := map[string]any{"id": 40, "body": "CI summary", "user": map[string]string{"login": prReviewCommentAuthor}}
	body := renderReviewComment(verdict("findings", "x is missing", museModel), headSHA, "", mergeNote{})
	statuses := []commitStatusEntry{statusOf("failure", findingsStatusDescription+museModel, awaitStart)}
	gh := reviewClient(t, statuses, []map[string]any{summary, reviewCommentOf(body)})
	got, ok, err := reviewAt(context.Background(), gh, 7, headSHA)
	if err != nil {
		t.Fatal(err)
	}
	if !ok || got.Findings != "x is missing" {
		t.Fatalf("outcome = %+v, ok = %v, want the findings of the marked comment", got, ok)
	}
}

func TestReviewAtReadsTheNewestStatus(t *testing.T) {
	body := renderReviewComment(verdict("findings", "x is missing", museModel), headSHA, "", mergeNote{})
	newer := statusOf("failure", findingsStatusDescription+museModel, awaitStart.Add(time.Minute))
	stale := statusOf("success", cleanStatusDescription+museModel, awaitStart)
	gh := reviewClient(t, []commitStatusEntry{newer, stale}, []map[string]any{reviewCommentOf(body)})
	got, ok, err := reviewAt(context.Background(), gh, 7, headSHA)
	if err != nil {
		t.Fatal(err)
	}
	if !ok || got.Reason != fixAwaitReasonFindings || got.Findings != "x is missing" {
		t.Fatalf("outcome = %+v, ok = %v, want the newer failure, never the stale success", got, ok)
	}
}

func TestReviewAtReadsTheNewestStatusWhateverOrderItArrives(t *testing.T) {
	body := renderReviewComment(verdict("findings", "x is missing", museModel), headSHA, "", mergeNote{})
	newer := statusOf("failure", findingsStatusDescription+museModel, awaitStart.Add(time.Minute))
	stale := statusOf("success", cleanStatusDescription+museModel, awaitStart)
	gh := reviewClient(t, []commitStatusEntry{stale, newer}, []map[string]any{reviewCommentOf(body)})
	got, ok, err := reviewAt(context.Background(), gh, 7, headSHA)
	if err != nil {
		t.Fatal(err)
	}
	if !ok || got.Reason != fixAwaitReasonFindings {
		t.Fatalf("outcome = %+v, ok = %v, want the status created last", got, ok)
	}
}

func TestReviewAtReadsTheFirstOfTwoStatusesCreatedTogether(t *testing.T) {
	body := renderReviewComment(verdict("findings", "x is missing", museModel), headSHA, "", mergeNote{})
	failure := statusOf("failure", findingsStatusDescription+museModel, awaitStart)
	clean := statusOf("success", cleanStatusDescription+museModel, awaitStart)
	gh := reviewClient(t, []commitStatusEntry{failure, clean}, []map[string]any{reviewCommentOf(body)})
	got, ok, err := reviewAt(context.Background(), gh, 7, headSHA)
	if err != nil {
		t.Fatal(err)
	}
	if !ok || got.Reason != fixAwaitReasonFindings {
		t.Fatalf("outcome = %+v, ok = %v, want the first answer of the two", got, ok)
	}
}

func TestReviewAtStopsOnAnUnreadableComment(t *testing.T) {
	body := prReviewMarker + "\n### Wingman review: findings\n\nAt `" + headSHA[:12] + "`:\n\n```text\nthe fence never closes\n"
	statuses := []commitStatusEntry{statusOf("failure", findingsStatusDescription+museModel, awaitStart)}
	gh := reviewClient(t, statuses, []map[string]any{reviewCommentOf(body)})
	got, ok, err := reviewAt(context.Background(), gh, 7, headSHA)
	if err != nil {
		t.Fatal(err)
	}
	if !ok || got.Decision != fixAwaitStop || got.Reason != fixAwaitReasonError || !strings.Contains(got.Detail, "unclosed") {
		t.Fatalf("outcome = %+v, ok = %v, want a stop naming the lost block", got, ok)
	}
}

func TestReviewAtIgnoresACommentTheWorkflowDidNotPost(t *testing.T) {
	body := renderReviewComment(verdict("findings", "x is missing", museModel), headSHA, "", mergeNote{})
	forged := map[string]any{"id": 42, "body": body, "user": map[string]string{"login": "mallory"}}
	statuses := []commitStatusEntry{statusOf("failure", findingsStatusDescription+museModel, awaitStart)}
	gh := reviewClient(t, statuses, []map[string]any{forged})
	if got, ok, err := reviewAt(context.Background(), gh, 7, headSHA); err != nil || ok {
		t.Fatalf("outcome = %+v, ok = %v, err = %v, want the poll to continue", got, ok, err)
	}
}

func TestAwaitReviewReturnsTheVerdictItReads(t *testing.T) {
	clock := &awaitClock{now: awaitStart}
	polls := 0
	read := func(context.Context) (fixAwaitOutcome, bool, error) {
		polls++
		if polls < 3 {
			return fixAwaitOutcome{}, false, nil
		}
		return fixAwaitOutcome{Decision: fixAwaitContinue, Reason: fixAwaitReasonFindings, Findings: "x is missing"}, true, nil
	}
	w := fixAwaitWait{Timeout: 5 * time.Minute, Interval: 30 * time.Second, Started: awaitStart}
	got, err := awaitReview(context.Background(), read, w, clock.Now, clock.Sleep)
	if err != nil {
		t.Fatal(err)
	}
	if got.Findings != "x is missing" || polls != 3 || clock.slept != time.Minute {
		t.Fatalf("outcome = %+v after %d polls and %s, want the verdict on the third poll", got, polls, clock.slept)
	}
}

func TestAwaitReviewEndsAtTheTimeoutWithAStopReason(t *testing.T) {
	clock := &awaitClock{now: awaitStart}
	w := fixAwaitWait{Timeout: time.Minute, Interval: 20 * time.Second, Started: awaitStart}
	got, err := awaitReview(context.Background(), noReview, w, clock.Now, clock.Sleep)
	if err != nil {
		t.Fatalf("a review that never posted returned an error: %v", err)
	}
	if got.Decision != fixAwaitStop || got.Reason != fixAwaitReasonTimeout {
		t.Fatalf("outcome = %+v, want a stop for the timeout", got)
	}
	if clock.slept != time.Minute {
		t.Fatalf("the wait lasted %s, want its own minute", clock.slept)
	}
}

func TestAwaitReviewSleepsOnlyTheTimeThatRemains(t *testing.T) {
	clock := &awaitClock{now: awaitStart}
	w := fixAwaitWait{Timeout: 50 * time.Second, Interval: 20 * time.Second, Started: awaitStart}
	if _, err := awaitReview(context.Background(), noReview, w, clock.Now, clock.Sleep); err != nil {
		t.Fatal(err)
	}
	if clock.slept != 50*time.Second {
		t.Fatalf("the wait lasted %s, want 50s", clock.slept)
	}
}

func TestAwaitReviewIsBoundedByTheRunsBudget(t *testing.T) {
	clock := &awaitClock{now: awaitStart}
	w := fixAwaitWait{Timeout: 15 * time.Minute, Interval: 20 * time.Second, Started: awaitStart.Add(-118 * time.Minute)}
	got, err := awaitReview(context.Background(), noReview, w, clock.Now, clock.Sleep)
	if err != nil {
		t.Fatal(err)
	}
	if clock.slept != 2*time.Minute {
		t.Fatalf("the wait lasted %s, want the run's remaining 2 minutes", clock.slept)
	}
	if !strings.Contains(got.Detail, "shared budget") {
		t.Fatalf("detail = %q, want it to name the run's budget", got.Detail)
	}
}

func TestAwaitReviewEndsAtOnceWhenTheBudgetIsSpent(t *testing.T) {
	clock := &awaitClock{now: awaitStart}
	w := fixAwaitWait{Timeout: 15 * time.Minute, Interval: 20 * time.Second, Started: awaitStart.Add(-121 * time.Minute)}
	got, err := awaitReview(context.Background(), noReview, w, clock.Now, clock.Sleep)
	if err != nil {
		t.Fatal(err)
	}
	if got.Reason != fixAwaitReasonTimeout || clock.slept != 0 {
		t.Fatalf("outcome = %+v after %s, want an immediate timeout stop", got, clock.slept)
	}
}

func TestAwaitReviewReturnsTheContextError(t *testing.T) {
	clock := &awaitClock{now: awaitStart}
	w := fixAwaitWait{Timeout: time.Minute, Interval: 20 * time.Second, Started: awaitStart}
	cancelled := func(context.Context, time.Duration) error { return context.Canceled }
	if _, err := awaitReview(context.Background(), noReview, w, clock.Now, cancelled); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want the context's cancellation", err)
	}
}

func TestAwaitReviewReturnsAReadError(t *testing.T) {
	clock := &awaitClock{now: awaitStart}
	failing := func(context.Context) (fixAwaitOutcome, bool, error) {
		return fixAwaitOutcome{}, false, errors.New("github is down")
	}
	w := fixAwaitWait{Timeout: time.Minute, Interval: 20 * time.Second, Started: awaitStart}
	if _, err := awaitReview(context.Background(), failing, w, clock.Now, clock.Sleep); err == nil {
		t.Fatal("a failed read was swallowed")
	}
}

func TestFixAwaitWritesTheFindingsItParsed(t *testing.T) {
	findings := "the retry never bounds its attempts"
	body := renderReviewComment(verdict("findings", findings, museModel), headSHA, "", mergeNote{})
	statuses := []commitStatusEntry{statusOf("failure", findingsStatusDescription+museModel+"; see the review comment", awaitStart)}
	f := &fakePulls{pull: openPull("t", "", headSHA), statusList: statuses, comments: []map[string]any{reviewCommentOf(body)}}
	env := f.start(t)
	args := []string{"-pr", "7", "-sha", headSHA, "-started", time.Now().UTC().Format(time.RFC3339)}
	if err := fixAwait(context.Background(), slog.New(slog.NewTextHandler(io.Discard, nil)), env, args); err != nil {
		t.Fatal(err)
	}
	output := env("GITHUB_OUTPUT")
	if got := outputValue(t, output, "decision"); got != fixAwaitContinue {
		t.Fatalf("decision = %q, want the loop to continue", got)
	}
	if got := outputValue(t, output, "findings"); got != findings {
		t.Fatalf("findings = %q, want %q", got, findings)
	}
	if got := outputValue(t, output, "findings_omitted"); got != "0" {
		t.Fatalf("findings_omitted = %q, want 0", got)
	}
	for _, got := range f.auth {
		if got != "Bearer gh-token" {
			t.Fatalf("Authorization = %q, want the token the step was given", got)
		}
	}
	if len(f.statusQueries) == 0 || f.statusQueries[0] != "per_page=100" {
		t.Fatalf("statuses queries = %q, want per_page=100", f.statusQueries)
	}
}

func TestFixAwaitCapsTheFindingsTheLoopIsHanded(t *testing.T) {
	lines := []string{strings.Repeat("a", 600)}
	for i := 2; i <= 30; i++ {
		lines = append(lines, "finding "+strconv.Itoa(i))
	}
	body := renderReviewComment(verdict("findings", strings.Join(lines, "\n"), museModel), headSHA, "", mergeNote{})
	statuses := []commitStatusEntry{statusOf("failure", findingsStatusDescription+museModel, awaitStart)}
	f := &fakePulls{pull: openPull("t", "", headSHA), statusList: statuses, comments: []map[string]any{reviewCommentOf(body)}}
	env := f.start(t)
	args := []string{"-pr", "7", "-sha", headSHA, "-started", time.Now().UTC().Format(time.RFC3339)}
	if err := fixAwait(context.Background(), slog.New(slog.NewTextHandler(io.Discard, nil)), env, args); err != nil {
		t.Fatal(err)
	}
	output := env("GITHUB_OUTPUT")
	got := strings.Split(outputValue(t, output, "findings"), "\n")
	if len(got) != 24 {
		t.Fatalf("findings = %d lines, want 24", len(got))
	}
	if want := strings.Repeat("a", 512) + "…"; got[0] != want {
		t.Fatalf("first finding = %d bytes, want it cut to 512 and an ellipsis", len(got[0]))
	}
	if v := outputValue(t, output, "findings_omitted"); v != "6" {
		t.Fatalf("findings_omitted = %q, want 6", v)
	}
	if v := outputValue(t, output, "findings_cut"); v != "1" {
		t.Fatalf("findings_cut = %q, want 1", v)
	}
}

func TestRunRoutesFixAwait(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	err := run(context.Background(), logger, []string{"fix-await"}, func(string) string { return "" })
	if err == nil || !strings.Contains(err.Error(), "fix-await needs -pr and a -sha") {
		t.Fatalf("err = %v, want fix-await's own refusal", err)
	}
}

func TestFixAwaitReportsACleanReviewWithNoFindings(t *testing.T) {
	statuses := []commitStatusEntry{statusOf("success", cleanStatusDescription+museModel, awaitStart)}
	f := &fakePulls{pull: openPull("t", "", headSHA), statusList: statuses}
	env := f.start(t)
	args := []string{"-pr", "7", "-sha", headSHA, "-started", time.Now().UTC().Format(time.RFC3339)}
	if err := fixAwait(context.Background(), slog.New(slog.NewTextHandler(io.Discard, nil)), env, args); err != nil {
		t.Fatal(err)
	}
	output := env("GITHUB_OUTPUT")
	if got := outputValue(t, output, "decision"); got != fixAwaitStop {
		t.Fatalf("decision = %q, want the loop to stop", got)
	}
	if got := outputValue(t, output, "reason"); got != fixAwaitReasonClean {
		t.Fatalf("reason = %q, want a clean review", got)
	}
	if got := outputValue(t, output, "findings"); got != "" {
		t.Fatalf("findings = %q, want none", got)
	}
}

func TestFixAwaitEndsAtTheTimeoutWithoutAnError(t *testing.T) {
	f := &fakePulls{pull: openPull("t", "", headSHA)}
	env := f.start(t)
	args := []string{"-pr", "7", "-sha", headSHA, "-timeout", "5ms", "-interval", "1ms", "-started", time.Now().UTC().Format(time.RFC3339)}
	if err := fixAwait(context.Background(), slog.New(slog.NewTextHandler(io.Discard, nil)), env, args); err != nil {
		t.Fatalf("a review that never posted returned an error: %v", err)
	}
	if got := outputValue(t, env("GITHUB_OUTPUT"), "reason"); got != fixAwaitReasonTimeout {
		t.Fatalf("reason = %q, want the timeout", got)
	}
}

func TestFixAwaitKeepsPollingToTheTimeoutOnAnUnrecognisedFailure(t *testing.T) {
	f := &fakePulls{pull: openPull("t", "", headSHA), statusList: []commitStatusEntry{statusOf("failure", "Something else failed", awaitStart)}}
	env := f.start(t)
	args := []string{"-pr", "7", "-sha", headSHA, "-timeout", "5ms", "-interval", "1ms", "-started", time.Now().UTC().Format(time.RFC3339)}
	if err := fixAwait(context.Background(), slog.New(slog.NewTextHandler(io.Discard, nil)), env, args); err != nil {
		t.Fatal(err)
	}
	if got := outputValue(t, env("GITHUB_OUTPUT"), "reason"); got != fixAwaitReasonTimeout {
		t.Fatalf("reason = %q, want the poll to run to the timeout", got)
	}
}

// outputValue is what a step wrote to $GITHUB_OUTPUT under key, single-line or
// between the delimiters a multiline output uses.
func outputValue(t *testing.T, path, key string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(raw), "\n")
	for i, line := range lines {
		if v, ok := strings.CutPrefix(line, key+"="); ok {
			return v
		}
		delim, ok := strings.CutPrefix(line, key+"<<")
		if !ok {
			continue
		}
		var out []string
		for _, l := range lines[i+1:] {
			if l == delim {
				return strings.Join(out, "\n")
			}
			out = append(out, l)
		}
	}
	t.Fatalf("no %s in %q", key, raw)
	return ""
}

// headRead is one poll's answer for the pull request: its head, and whether
// auto-merge is set or it merged.
type headRead struct {
	sha       string
	autoMerge bool
	merged    bool
}

// readHeads polls a reader of headSHA's review once per head, each interval
// apart, and returns the last poll's answer. The last head repeats up to polls.
func readHeads(t *testing.T, statuses []commitStatusEntry, comment string, polls int, heads ...headRead) (got fixAwaitOutcome, ok bool, asked int) {
	t.Helper()
	f := &fakePulls{statusList: statuses}
	if comment != "" {
		f.comments = []map[string]any{reviewCommentOf(comment)}
	}
	gh := f.client(f.start(t))
	clock := &awaitClock{now: awaitStart}
	r := &reviewReader{gh: gh, number: 7, sha: headSHA, now: clock.Now}
	for i := range polls {
		h := heads[min(i, len(heads)-1)]
		p := openPull("t", "", h.sha)
		if h.autoMerge {
			p = autoMergeRequested(p)
		}
		p["merged"] = h.merged
		f.mu.Lock()
		f.pull = p
		f.mu.Unlock()
		var err error
		if got, ok, err = r.read(context.Background()); err != nil {
			t.Fatal(err)
		}
		if asked = i + 1; ok {
			break
		}
		clock.now = clock.now.Add(defaultFixAwaitInterval)
	}
	return got, ok, asked
}

func findingsPosted(note mergeNote) ([]commitStatusEntry, string) {
	return []commitStatusEntry{statusOf("failure", findingsStatusDescription+museModel, awaitStart)},
		renderReviewComment(verdict("findings", "x is missing", museModel), headSHA, "", note)
}

func TestAwaitStopsOnAMovedHeadOnlyAfterThreeReadsInARow(t *testing.T) {
	posted, comment := findingsPosted(mergeNote{})
	moved, right := headRead{sha: movedSHA}, headRead{sha: headSHA}
	for name, tt := range map[string]struct {
		statuses []commitStatusEntry
		comment  string
		heads    []headRead
		want     string
		asked    int
	}{
		"moved with no review":                   {nil, "", []headRead{moved}, runner.AwaitReasonHeadMoved, 3},
		"moved over a head with findings":        {posted, comment, []headRead{moved}, runner.AwaitReasonHeadMoved, 3},
		"a read behind our own push":             {posted, comment, []headRead{moved, right}, fixAwaitReasonFindings, 2},
		"reads that are not in a row start over": {nil, "", []headRead{moved, moved, right, moved}, runner.AwaitReasonHeadMoved, 6},
	} {
		t.Run(name, func(t *testing.T) {
			got, ok, asked := readHeads(t, tt.statuses, tt.comment, 10, tt.heads...)
			if !ok || got.Reason != tt.want || asked != tt.asked {
				t.Fatalf("outcome = %+v, ok = %v after %d polls, want %s after %d", got, ok, asked, tt.want, tt.asked)
			}
			if got.Reason == runner.AwaitReasonHeadMoved && (got.Decision != fixAwaitStop || got.Findings != "") {
				t.Fatalf("outcome = %+v, want a stop with nothing to fix", got)
			}
		})
	}
}

func TestAwaitHoldsFindingsOnAPullRequestSetToMerge(t *testing.T) {
	setToMerge := mergeNote{Requested: true, Checks: []string{"go"}}
	still := headRead{sha: headSHA}
	for name, tt := range map[string]struct {
		note  mergeNote
		heads []headRead
		want  string
		asked int
	}{
		"the request lands":         {setToMerge, []headRead{still, {sha: headSHA, autoMerge: true}}, runner.AwaitReasonMerged, 2},
		"it merges at once":         {setToMerge, []headRead{still, {sha: headSHA, merged: true}}, runner.AwaitReasonMerged, 2},
		"the request never lands":   {setToMerge, []headRead{still}, fixAwaitReasonFindings, 4},
		"no merge is requested":     {mergeNote{Words: "held"}, []headRead{still}, fixAwaitReasonFindings, 1},
		"a request being withdrawn": {mergeNote{Words: "high", Withdraw: true}, []headRead{{sha: headSHA, autoMerge: true}}, fixAwaitReasonFindings, 1},
	} {
		t.Run(name, func(t *testing.T) {
			statuses, comment := findingsPosted(tt.note)
			got, ok, asked := readHeads(t, statuses, comment, 10, tt.heads...)
			if !ok || got.Reason != tt.want || asked != tt.asked {
				t.Fatalf("outcome = %+v, ok = %v after %d polls, want %s after %d", got, ok, asked, tt.want, tt.asked)
			}
			if wantFindings := tt.want == fixAwaitReasonFindings; (got.Findings != "") != wantFindings || (got.Decision == fixAwaitContinue) != wantFindings {
				t.Fatalf("outcome = %+v, want findings and a round: %v", got, wantFindings)
			}
		})
	}
}

// A finding may quote the comment's own words, which decide nothing.
func TestAwaitReadsTheMergeWordsOutsideTheFindings(t *testing.T) {
	statuses := []commitStatusEntry{statusOf("failure", findingsStatusDescription+museModel, awaitStart)}
	comment := renderReviewComment(verdict("findings", "says "+setToMergeWords+"checks pass", museModel), headSHA, "", mergeNote{Words: "held"})
	if got, ok, asked := readHeads(t, statuses, comment, 5, headRead{sha: headSHA}); !ok || got.Reason != fixAwaitReasonFindings || asked != 1 {
		t.Fatalf("outcome = %+v, ok = %v after %d polls, want the findings at once", got, ok, asked)
	}
}

func TestAwaitReviewEndingUnderAHeldReviewReportsIt(t *testing.T) {
	clock := &awaitClock{now: awaitStart}
	held := func(context.Context) (fixAwaitOutcome, bool, error) {
		return fixAwaitOutcome{Decision: fixAwaitContinue, Reason: fixAwaitReasonFindings, Findings: "x"}, false, nil
	}
	w := fixAwaitWait{Timeout: 30 * time.Second, Interval: 20 * time.Second, Started: awaitStart}
	got, err := awaitReview(context.Background(), held, w, clock.Now, clock.Sleep)
	if err != nil || got.Reason != fixAwaitReasonFindings {
		t.Fatalf("outcome = %+v, err = %v, want the posted findings rather than a timeout", got, err)
	}
}
