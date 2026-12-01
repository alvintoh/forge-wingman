package dispatcher

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

// updateCall is one branch update the fake GitHub received.
type updateCall struct {
	method, path, body string
}

// branchAnswers is the fake GitHub's answers for one poll: the summary of each
// pull request, the reason it refuses an update, whether the summary read fails,
// and whether it answers no summary at all.
type branchAnswers struct {
	summaries func(number int) PullSummary
	refusals  map[int]string
	graphErr  bool
	omitAll   bool
}

// openBehind is an open, non-draft pull request behind its base at its own head.
func openBehind(number int) PullSummary {
	return PullSummary{State: PullStateOpen, HeadSHA: fmt.Sprintf("sha-%d", number), MergeState: "BEHIND"}
}

// withMergeState is openBehind with another merge state.
func withMergeState(state string) func(number int) PullSummary {
	return func(number int) PullSummary {
		summary := openBehind(number)
		summary.MergeState = state
		return summary
	}
}

// branchPull polls once with pulls as the repository's open listing and answers
// as GitHub's, returning the update requests, the pull requests whose summaries
// were read, the number of summary reads, and the poll's logs.
func branchPull(t *testing.T, pulls []ClosedPR, answers branchAnswers) (updates []updateCall, read []int, summaryReads int, logs string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/graphql":
			summaryReads++
			var req struct {
				Variables map[string]any `json:"variables"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decoding the summary request: %v", err)
			}
			data := map[string]any{}
			for i := 0; ; i++ {
				value, ok := req.Variables[fmt.Sprintf("p%d", i)]
				if !ok {
					break
				}
				number := int(value.(float64))
				read = append(read, number)
				if answers.omitAll {
					continue
				}
				summary := answers.summaries(number)
				pr := map[string]any{"state": summary.State, "isDraft": summary.Draft, "headRefOid": summary.HeadSHA, "mergeStateStatus": summary.MergeState}
				data[fmt.Sprintf("r%d", i)] = map[string]any{"pullRequest": pr}
			}
			if answers.graphErr {
				_, _ = io.WriteString(w, `{"errors":[{"message":"Bad credentials"}]}`)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/repos/octo/scratch/pulls/"):
			body, _ := io.ReadAll(r.Body)
			updates = append(updates, updateCall{r.Method, r.URL.Path, string(body)})
			var number int
			_, _ = fmt.Sscanf(r.URL.Path, "/repos/octo/scratch/pulls/%d/update-branch", &number)
			if reason := answers.refusals[number]; reason != "" {
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = io.WriteString(w, `{"message":"`+reason+`"}`)
				return
			}
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, `{"message":"Updating pull request branch."}`)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	deps := pollDeps(fakeSource{}, &fakeQueue{}, &fakeWorkflow{})
	deps.OpenPRs = fakeOpenPRs{pulls: map[string][]ClosedPR{scratch: pulls}}
	deps.Branches = GitHub{Endpoint: srv.URL, Token: "t", Client: srv.Client()}
	buf := captureLogs(&deps)
	if _, err := Poll(context.Background(), deps, Config{Repos: []string{scratch}}); err != nil {
		t.Fatalf("Poll = %v, want no failure from a branch update", err)
	}
	return updates, read, summaryReads, buf.String()
}

// assertBranchUpdates asserts every update's exact path, method and body, each
// body carrying that pull request's own head.
func assertBranchUpdates(t *testing.T, updates []updateCall, want []int) {
	t.Helper()
	if len(updates) != len(want) {
		t.Fatalf("updates = %+v, want %v", updates, want)
	}
	for i, number := range want {
		got := updates[i]
		wantPath := fmt.Sprintf("/repos/octo/scratch/pulls/%d/update-branch", number)
		if got.method != http.MethodPut || got.path != wantPath {
			t.Fatalf("request %d = %s %s, want PUT %s", i, got.method, got.path, wantPath)
		}
		wantBody := fmt.Sprintf(`{"expected_head_sha":"sha-%d"}`, number)
		if got.body != wantBody {
			t.Fatalf("request %d body = %s, want %s", i, got.body, wantBody)
		}
	}
}

func TestPollBringsEligiblePullsBehindTheirBaseUpToDate(t *testing.T) {
	behind := []ClosedPR{
		{Number: 7, Labels: []string{AutoMergeEligibleLabel}},
		{Number: 8, Labels: []string{AutoMergeEligibleLabel, "size:S"}},
	}
	drafted := append([]ClosedPR{{Number: 9, Draft: true, Labels: []string{AutoMergeEligibleLabel}}}, behind...)
	unlabelled := append([]ClosedPR{{Number: 9, Labels: []string{"size:S"}}}, behind...)
	turnedDraft := func(number int) PullSummary {
		if number != 7 {
			return openBehind(number)
		}
		summary := openBehind(number)
		summary.Draft = true
		return summary
	}
	closed := func(number int) PullSummary {
		if number != 7 {
			return openBehind(number)
		}
		return PullSummary{State: PullStateClosed, HeadSHA: "sha-7", MergeState: "BEHIND"}
	}
	refused := branchAnswers{summaries: openBehind, refusals: map[int]string{7: "expected_head_sha does not match the current head"}}
	refusal := []string{"pullUpdateRefused", "pr=7", "expected_head_sha does not match the current head"}

	for name, tt := range map[string]struct {
		pulls       []ClosedPR
		answers     branchAnswers
		wantUpdates []int
		wantRead    []int
		wantLogs    []string
	}{
		"eligible and behind its base":      {behind, branchAnswers{summaries: openBehind}, []int{7, 8}, []int{7, 8}, nil},
		"up to date":                        {behind, branchAnswers{summaries: withMergeState("CLEAN")}, nil, []int{7, 8}, nil},
		"conflicting with its base":         {behind, branchAnswers{summaries: withMergeState("DIRTY")}, nil, []int{7, 8}, nil},
		"a draft in the listing":            {drafted, branchAnswers{summaries: openBehind}, []int{7, 8}, []int{7, 8}, nil},
		"without the label":                 {unlabelled, branchAnswers{summaries: openBehind}, []int{7, 8}, []int{7, 8}, nil},
		"turned a draft while the poll ran": {behind, branchAnswers{summaries: turnedDraft}, []int{8}, []int{7, 8}, nil},
		"closed while the poll ran":         {behind, branchAnswers{summaries: closed}, []int{8}, []int{7, 8}, nil},
		"a refused update":                  {behind, refused, []int{7, 8}, []int{7, 8}, refusal},
		"a summary read GitHub refuses":     {behind, branchAnswers{summaries: openBehind, graphErr: true}, nil, []int{7, 8}, []string{"pullSummariesUnread", "Bad credentials"}},
		"no summary answered":               {behind, branchAnswers{summaries: openBehind, omitAll: true}, nil, []int{7, 8}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			updates, read, summaryReads, logs := branchPull(t, tt.pulls, tt.answers)
			assertBranchUpdates(t, updates, tt.wantUpdates)
			if !slices.Equal(read, tt.wantRead) {
				t.Fatalf("summaries read = %v, want only the eligible pulls %v", read, tt.wantRead)
			}
			if summaryReads != 1 {
				t.Fatalf("summary reads = %d, want one batch", summaryReads)
			}
			for _, want := range tt.wantLogs {
				if !strings.Contains(logs, want) {
					t.Fatalf("logs = %s, want %q", logs, want)
				}
			}
			if len(tt.wantLogs) == 0 && (strings.Contains(logs, "pullUpdateRefused") || strings.Contains(logs, "pullSummariesUnread")) {
				t.Fatalf("logs = %s, want no refusal or unread summary", logs)
			}
		})
	}
}

func TestPollBatchesBranchUpdatesPastOneSummaryRead(t *testing.T) {
	var pulls []ClosedPR
	for number := 1; number <= MaxSummaryRefs+1; number++ {
		pulls = append(pulls, ClosedPR{Number: number, Labels: []string{AutoMergeEligibleLabel}})
	}
	updates, read, summaryReads, _ := branchPull(t, pulls, branchAnswers{summaries: openBehind})
	if summaryReads != 2 {
		t.Fatalf("summary reads = %d, want the %d refs read in two", summaryReads, len(pulls))
	}
	if len(read) != len(pulls) {
		t.Fatalf("summaries read for %d pulls, want %d", len(read), len(pulls))
	}
	want := make([]int, len(pulls))
	for i := range want {
		want[i] = i + 1
	}
	assertBranchUpdates(t, updates, want)
}

// branchRecorder records the calls a branch update makes, and can spend the
// phase's budget from inside a summary read.
type branchRecorder struct {
	summaries    map[PullRef]PullSummary
	onSummaries  func()
	summaryCalls int
	updates      int
}

func (b *branchRecorder) PullSummaries(context.Context, []PullRef) (map[PullRef]PullSummary, error) {
	b.summaryCalls++
	if b.onSummaries != nil {
		b.onSummaries()
	}
	return b.summaries, nil
}

func (b *branchRecorder) UpdateBranch(context.Context, string, int, string) error {
	b.updates++
	return nil
}

func TestBringBehindUpToDateStopsWhenItsBudgetIsSpent(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	branches := &branchRecorder{}
	logs := &bytes.Buffer{}
	bringBehindUpToDate(ctx, Deps{Branches: branches, Logger: slog.New(slog.NewTextHandler(logs, nil))},
		[]string{scratch}, map[string][]ClosedPR{scratch: {{Number: 7, Labels: []string{AutoMergeEligibleLabel}}}})
	if branches.summaryCalls != 0 || branches.updates != 0 {
		t.Fatalf("branches = %+v, want no read or update once the budget is spent", branches)
	}
	if !strings.Contains(logs.String(), "pullUpdatesStopped") {
		t.Fatalf("logs = %s, want the spent budget named", logs.String())
	}
}

func TestBringBehindUpToDateStopsBetweenPullsWhenTheBudgetRunsOut(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	branches := &branchRecorder{
		onSummaries: cancel,
		summaries: map[PullRef]PullSummary{
			{scratch, 7}: {State: PullStateOpen, HeadSHA: "sha-7", MergeState: "BEHIND"},
			{scratch, 8}: {State: PullStateOpen, HeadSHA: "sha-8", MergeState: "BEHIND"},
		},
	}
	logs := &bytes.Buffer{}
	bringBehindUpToDate(ctx, Deps{Branches: branches, Logger: slog.New(slog.NewTextHandler(logs, nil))},
		[]string{scratch}, map[string][]ClosedPR{scratch: {
			{Number: 7, Labels: []string{AutoMergeEligibleLabel}},
			{Number: 8, Labels: []string{AutoMergeEligibleLabel}},
		}})
	if branches.updates != 0 {
		t.Fatalf("updates = %d, want none after the budget ran out", branches.updates)
	}
	if !strings.Contains(logs.String(), "pullUpdatesStopped") || strings.Contains(logs.String(), "pullUpdateRefused") {
		t.Fatalf("logs = %s, want the spent budget named and no refusal", logs.String())
	}
}
