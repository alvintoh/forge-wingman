package dispatcher

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/alvintoh/forge-wingman/internal/runner"
)

// fakeOpenRewrites keeps the open rewrite record as the store does, one list
// per repository, so a poll reads back what the poll before it recorded.
type fakeOpenRewrites struct {
	byRepo      map[string][]OpenRewrite
	readAt      map[string]time.Time
	readErr     error
	recordErr   error
	recordCalls int
}

func (f *fakeOpenRewrites) Fields(_ context.Context) (map[string]OpenRewriteField, error) {
	if f.readErr != nil {
		return nil, f.readErr
	}
	out := make(map[string]OpenRewriteField, len(f.byRepo))
	for repo, prs := range f.byRepo {
		var field OpenRewriteField
		field.ReadAt = f.readAt[repo]
		field.PRs = prs
		out[repo] = field
	}
	return out, nil
}

func (f *fakeOpenRewrites) Read(ctx context.Context) ([]OpenRewrite, error) {
	fields, err := f.Fields(ctx)
	if err != nil {
		return nil, err
	}
	var out []OpenRewrite
	for _, field := range fields {
		out = append(out, field.PRs...)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].OpenedAt.Equal(out[j].OpenedAt) {
			return out[i].OpenedAt.Before(out[j].OpenedAt)
		}
		if out[i].Repo != out[j].Repo {
			return out[i].Repo < out[j].Repo
		}
		return out[i].PR < out[j].PR
	})
	return out, nil
}

func (f *fakeOpenRewrites) Record(_ context.Context, repo string, field OpenRewriteField) error {
	f.recordCalls++
	if f.recordErr != nil {
		return f.recordErr
	}
	if f.byRepo == nil {
		f.byRepo = map[string][]OpenRewrite{}
		f.readAt = map[string]time.Time{}
	}
	f.byRepo[repo] = field.PRs
	f.readAt[repo] = field.ReadAt
	return nil
}

// openRewriteFixture is one repository's open PR, which a good poll records.
func openRewriteFixture() (*fakePullRequests, *fakeOpenRewrites) {
	prs := &fakePullRequests{
		open: map[string][]ClosedPR{scratch: {
			{Number: 1, Title: "a run's PR", Head: "wingman/FRG-1-1-1", HeadRepo: scratch, HeadSHA: "sha-1", CreatedAt: mergedAt.Add(-time.Hour)},
		}},
		commits: map[int][]Commit{1: {{Login: runner.CommitAuthorLogin, Additions: 7}}},
	}
	return prs, &fakeOpenRewrites{}
}

func TestMeasureOpenRewritesRecordsOnlyTheRepositoriesOwnRunPulls(t *testing.T) {
	prs := &fakePullRequests{
		open: map[string][]ClosedPR{scratch: {
			{Number: 1, Title: "a run's PR", Head: "wingman/a", HeadRepo: scratch, HeadSHA: "sha-1", CreatedAt: mergedAt.Add(-time.Hour)},
			{Number: 2, Title: "a run's draft", Head: "wingman/b", HeadRepo: scratch, HeadSHA: "sha-2", CreatedAt: mergedAt.Add(-30 * time.Minute), Draft: true},
			{Number: 3, Title: "the owner's PR", Head: "feature/x", HeadRepo: scratch, HeadSHA: "sha-3"},
			{Number: 4, Title: "a fork's PR", Head: "wingman/c", HeadRepo: "octo/fork", HeadSHA: "sha-4"},
			{Number: 5, Title: "a gone head", Head: "wingman/d", HeadSHA: "sha-5"},
		}},
		commits: map[int][]Commit{
			1: {{Login: runner.CommitAuthorLogin, Additions: 10}},
			2: {{Login: runner.CommitAuthorLogin, Additions: 4}, {Unmeasured: true}},
		},
	}
	opens := &fakeOpenRewrites{}
	deps, _ := rewriteDeps(prs, &fakeRewrites{}, opens)
	if err := measureRewrites(context.Background(), deps, oneRepo); err != nil {
		t.Fatal(err)
	}
	got := opens.byRepo[scratch]
	if len(got) != 2 {
		t.Fatalf("recorded %+v, want the two wingman PRs of the repository", got)
	}
	if got[0].PR != 1 || got[0].AgentLines != 10 || got[0].HeadSHA != "sha-1" {
		t.Fatalf("first entry = %+v, want PR 1 at its 10 measured lines", got[0])
	}
	if got[1].PR != 2 || got[1].AgentLines != 4 || got[1].UnmeasuredCommits != 1 {
		t.Fatalf("second entry = %+v, want the draft measured with its unmeasured commit counted", got[1])
	}
	if want := []int{1, 2}; len(prs.commitCalls) != len(want) || prs.commitCalls[0] != want[0] || prs.commitCalls[1] != want[1] {
		t.Fatalf("commitCalls = %v, want only the qualifying PRs read", prs.commitCalls)
	}
}

func TestMeasureOpenRewritesReusesTheRecordedLinesOfAnUnchangedHead(t *testing.T) {
	prs := &fakePullRequests{
		open: map[string][]ClosedPR{scratch: {
			{Number: 1, Title: "unchanged", Head: "wingman/a", HeadRepo: scratch, HeadSHA: "sha-1", CreatedAt: mergedAt.Add(-time.Hour)},
			{Number: 2, Title: "changed", Head: "wingman/b", HeadRepo: scratch, HeadSHA: "sha-2", CreatedAt: mergedAt.Add(-30 * time.Minute)},
		}},
		commits: map[int][]Commit{
			1: {{Login: runner.CommitAuthorLogin, Additions: 10}},
			2: {{Login: runner.CommitAuthorLogin, Additions: 3}},
		},
	}
	opens := &fakeOpenRewrites{}
	deps, _ := rewriteDeps(prs, &fakeRewrites{}, opens)
	if err := measureRewrites(context.Background(), deps, oneRepo); err != nil {
		t.Fatal(err)
	}
	if want := []int{1, 2}; fmt.Sprint(prs.commitCalls) != fmt.Sprint(want) {
		t.Fatalf("commitCalls = %v, want both heads read once", prs.commitCalls)
	}
	// Only the second head moved, so only its commits are read again.
	prs.open[scratch][1].HeadSHA = "sha-3"
	prs.commits[2] = []Commit{{Login: runner.CommitAuthorLogin, Additions: 8}}
	if err := measureRewrites(context.Background(), deps, oneRepo); err != nil {
		t.Fatal(err)
	}
	if want := []int{1, 2, 2}; fmt.Sprint(prs.commitCalls) != fmt.Sprint(want) {
		t.Fatalf("commitCalls = %v, want the changed head read again and the unchanged one not", prs.commitCalls)
	}
	for _, pr := range opens.byRepo[scratch] {
		switch pr.PR {
		case 1:
			if pr.AgentLines != 10 || pr.HeadSHA != "sha-1" {
				t.Fatalf("unchanged PR = %+v, want its recorded lines kept", pr)
			}
		case 2:
			if pr.AgentLines != 8 || pr.HeadSHA != "sha-3" {
				t.Fatalf("changed PR = %+v, want the lines at its new head", pr)
			}
		}
	}
}

func TestMeasureOpenRewritesKeepsARepositoryWhoseListingFailsOrTimesOut(t *testing.T) {
	prs, opens := openRewriteFixture()
	deps, _ := rewriteDeps(prs, &fakeRewrites{}, opens)
	before := time.Now()
	if err := measureRewrites(context.Background(), deps, oneRepo); err != nil {
		t.Fatal(err)
	}
	if len(opens.byRepo[scratch]) != 1 || opens.byRepo[scratch][0].AgentLines != 7 {
		t.Fatalf("recorded %+v, want the good poll's one PR", opens.byRepo[scratch])
	}
	if prs.openDeadline.IsZero() || prs.openDeadline.Before(before.Add(openRewriteTimeout-time.Minute)) ||
		prs.openDeadline.After(time.Now().Add(openRewriteTimeout+time.Second)) {
		t.Fatalf("the open listing was read under deadline %v, want about %v from the poll", prs.openDeadline, openRewriteTimeout)
	}
	prs.openErr, prs.failOpen = errFirestore, scratch
	writes := opens.recordCalls
	if err := measureRewrites(context.Background(), deps, oneRepo); err != nil {
		t.Fatalf("err = %v, want a failed listing to change that repository only", err)
	}
	if len(opens.byRepo[scratch]) != 1 || opens.byRepo[scratch][0].AgentLines != 7 || opens.byRepo[scratch][0].HeadSHA != "sha-1" {
		t.Fatalf("after a failed listing = %+v, want the previous entries kept", opens.byRepo[scratch])
	}
	if opens.recordCalls != writes {
		t.Fatalf("record wrote %d times, want the failed listing to write none", opens.recordCalls-writes)
	}
	// An expired poll leaves the repository's listing waiting past its deadline,
	// the read the phase ends before the next repository.
	prs.openErr, prs.failOpen, prs.openBlock = nil, "", true
	timeoutCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := measureRewrites(timeoutCtx, deps, oneRepo); err != nil {
		t.Fatalf("err = %v, want a timed-out listing to change that repository only", err)
	}
	if len(opens.byRepo[scratch]) != 1 || opens.byRepo[scratch][0].AgentLines != 7 || opens.byRepo[scratch][0].HeadSHA != "sha-1" {
		t.Fatalf("after a timed-out listing = %+v, want the previous entries kept", opens.byRepo[scratch])
	}
}

func TestMeasureOpenRewritesKeepsAPRWhoseCommitsCannotBeRead(t *testing.T) {
	prs := &fakePullRequests{
		open: map[string][]ClosedPR{scratch: {
			{Number: 1, Title: "unread", Head: "wingman/a", HeadRepo: scratch, HeadSHA: "sha-1", CreatedAt: mergedAt.Add(-time.Hour)},
			{Number: 2, Title: "read", Head: "wingman/b", HeadRepo: scratch, HeadSHA: "sha-2", CreatedAt: mergedAt.Add(-30 * time.Minute)},
		}},
		commits: map[int][]Commit{
			1: {{Login: runner.CommitAuthorLogin, Additions: 10}},
			2: {{Login: runner.CommitAuthorLogin, Additions: 3}},
		},
	}
	opens := &fakeOpenRewrites{}
	deps, _ := rewriteDeps(prs, &fakeRewrites{}, opens)
	if err := measureRewrites(context.Background(), deps, oneRepo); err != nil {
		t.Fatal(err)
	}
	// Both heads moved, and only the second PR's commits can be read.
	prs.open[scratch][0].HeadSHA = "sha-3"
	prs.open[scratch][1].HeadSHA = "sha-4"
	prs.commits[2] = []Commit{{Login: runner.CommitAuthorLogin, Additions: 9}}
	prs.commitErr, prs.failCommit = errFirestore, 1
	if err := measureRewrites(context.Background(), deps, oneRepo); err != nil {
		t.Fatal(err)
	}
	got := opens.byRepo[scratch]
	if len(got) != 2 {
		t.Fatalf("recorded %+v, want the rest of the read replaced beside the failed PR", got)
	}
	if got[0].PR != 1 || got[0].AgentLines != 10 || got[0].HeadSHA != "sha-1" {
		t.Fatalf("unreadable PR = %+v, want its previous entry kept", got[0])
	}
	if got[1].PR != 2 || got[1].AgentLines != 9 || got[1].HeadSHA != "sha-4" {
		t.Fatalf("readable PR = %+v, want the lines at its new head", got[1])
	}
}

func TestMeasureOpenRewritesFailsWhenTheRecordCannotBeRead(t *testing.T) {
	prs, _ := openRewriteFixture()
	opens := &fakeOpenRewrites{readErr: errFirestore}
	deps, _ := rewriteDeps(prs, &fakeRewrites{}, opens)
	err := measureRewrites(context.Background(), deps, oneRepo)
	if !errors.Is(err, errFirestore) {
		t.Fatalf("err = %v, want the record's read failure", err)
	}
	if !prs.openDeadline.IsZero() {
		t.Fatalf("a listing was read at %v, want none before the record could be read", prs.openDeadline)
	}
	if opens.recordCalls != 0 {
		t.Fatalf("record wrote %d times, want none after the record could not be read", opens.recordCalls)
	}
}

func TestMeasureOpenRewritesFailsWhenARepositoryCannotBeRecorded(t *testing.T) {
	prs, _ := openRewriteFixture()
	opens := &fakeOpenRewrites{recordErr: errFirestore}
	deps, _ := rewriteDeps(prs, &fakeRewrites{}, opens)
	err := measureRewrites(context.Background(), deps, oneRepo)
	if !errors.Is(err, errFirestore) {
		t.Fatalf("err = %v, want the repository's write failure", err)
	}
	if opens.recordCalls != 1 {
		t.Fatalf("record wrote %d times, want the one failed write", opens.recordCalls)
	}
}

// A PR the record has never held and whose commits cannot be read has no entry
// to keep, so it is left out of the read with a warning and retried next poll.
func TestMeasureOpenRewritesLeavesOutAFirstSeenPRWhoseCommitsCannotBeRead(t *testing.T) {
	prs := &fakePullRequests{
		open: map[string][]ClosedPR{scratch: {
			{Number: 1, Title: "a run's PR", Head: "wingman/a", HeadRepo: scratch, HeadSHA: "sha-1", CreatedAt: mergedAt.Add(-time.Hour)},
		}},
		commitErr:  errFirestore,
		failCommit: 1,
	}
	opens := &fakeOpenRewrites{}
	deps, _ := rewriteDeps(prs, &fakeRewrites{}, opens)
	var logs bytes.Buffer
	deps.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	if err := measureRewrites(context.Background(), deps, oneRepo); err != nil {
		t.Fatal(err)
	}
	if len(opens.byRepo[scratch]) != 0 {
		t.Fatalf("recorded %+v, want the unreadable first seen PR left out", opens.byRepo[scratch])
	}
	if !strings.Contains(logs.String(), "openRewriteCommitUnread") {
		t.Fatalf("logs = %q, want the unreadable commit named", logs.String())
	}
}
