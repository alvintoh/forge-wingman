package dispatcher

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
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
	pruneErr    error
	pruneCalls  int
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

// Record fails on an ended context as the store's write would, so a write made
// under the read's expired deadline is caught.
func (f *fakeOpenRewrites) Record(ctx context.Context, repo string, field OpenRewriteField) error {
	f.recordCalls++
	if f.recordErr != nil {
		return f.recordErr
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if f.byRepo == nil {
		f.byRepo = map[string][]OpenRewrite{}
		f.readAt = map[string]time.Time{}
	}
	f.byRepo[repo] = field.PRs
	f.readAt[repo] = field.ReadAt
	return nil
}

// Prune drops every repository repos does not name, as the store does.
func (f *fakeOpenRewrites) Prune(_ context.Context, repos []string) error {
	f.pruneCalls++
	if f.pruneErr != nil {
		return f.pruneErr
	}
	if len(repos) == 0 {
		return nil
	}
	for repo := range f.byRepo {
		if !slices.Contains(repos, repo) {
			delete(f.byRepo, repo)
			delete(f.readAt, repo)
		}
	}
	return nil
}

// openRewriteDeps is the deps the open rewrite record reads, its clock at
// mergedAt.
func openRewriteDeps(prs *fakePullRequests, opens *fakeOpenRewrites) Deps {
	return Deps{
		PullRequests: prs,
		OpenRewrites: opens,
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now:          func() time.Time { return mergedAt },
	}
}

// measureOpen records scratch's open PRs from listed, as the poll's count read
// them at listedAt.
func measureOpen(d Deps, listed map[string][]ClosedPR, listedAt time.Time) error {
	return measureOpenRewrites(context.Background(), d, []string{scratch}, listed, listedAt, openRewriteTimeout)
}

// runPull is an open PR of scratch on a runner branch, opened an hour before
// mergedAt.
func runPull(number int, head string) ClosedPR {
	return ClosedPR{
		Number: number, Title: fmt.Sprintf("run PR %d", number), Head: runner.BranchPrefix + fmt.Sprint(number),
		HeadRepo: scratch, HeadSHA: head, CreatedAt: mergedAt.Add(-time.Hour),
	}
}

func TestMeasureOpenRewritesRecordsOnlyTheRepositoriesOwnRunPulls(t *testing.T) {
	listed := map[string][]ClosedPR{scratch: {
		{Number: 1, Title: "a run's PR", Head: "wingman/a", HeadRepo: scratch, HeadSHA: "sha-1", CreatedAt: mergedAt.Add(-time.Hour)},
		{Number: 2, Title: "a run's draft", Head: "wingman/b", HeadRepo: scratch, HeadSHA: "sha-2", CreatedAt: mergedAt.Add(-30 * time.Minute), Draft: true},
		{Number: 3, Title: "the owner's PR", Head: "feature/x", HeadRepo: scratch, HeadSHA: "sha-3"},
		{Number: 4, Title: "a fork's PR", Head: "wingman/c", HeadRepo: "octo/fork", HeadSHA: "sha-4"},
		{Number: 5, Title: "a gone head", Head: "wingman/d", HeadSHA: "sha-5"},
		// GitHub may name the head repository in another case than the allowlist.
		{Number: 6, Title: "a run's PR, cased", Head: "wingman/e", HeadRepo: "Octo/Scratch", HeadSHA: "sha-6", CreatedAt: mergedAt.Add(-10 * time.Minute)},
	}}
	prs := &fakePullRequests{commits: map[int][]Commit{
		1: {{Login: runner.CommitAuthorLogin, Additions: 10}},
		2: {{Login: runner.CommitAuthorLogin, Additions: 4}, {Unmeasured: true}},
		6: {{Login: runner.CommitAuthorLogin, Additions: 1}},
	}}
	opens := &fakeOpenRewrites{}
	if err := measureOpen(openRewriteDeps(prs, opens), listed, mergedAt); err != nil {
		t.Fatal(err)
	}
	got := opens.byRepo[scratch]
	if len(got) != 3 {
		t.Fatalf("recorded %+v, want the three wingman PRs of the repository", got)
	}
	if got[0].PR != 1 || got[0].AgentLines != 10 || got[0].HeadSHA != "sha-1" {
		t.Fatalf("first entry = %+v, want PR 1 at its 10 measured lines", got[0])
	}
	if got[1].PR != 2 || got[1].AgentLines != 4 || got[1].UnmeasuredCommits != 1 {
		t.Fatalf("second entry = %+v, want the draft measured with its unmeasured commit counted", got[1])
	}
	if got[2].PR != 6 || got[2].AgentLines != 1 {
		t.Fatalf("third entry = %+v, want the PR whose head repository differs only in case", got[2])
	}
	if want := []int{1, 2, 6}; fmt.Sprint(prs.commitCalls) != fmt.Sprint(want) {
		t.Fatalf("commitCalls = %v, want only the qualifying PRs read", prs.commitCalls)
	}
}

func TestMeasureOpenRewritesReusesTheRecordedLinesOfAnUnchangedHead(t *testing.T) {
	listed := map[string][]ClosedPR{scratch: {runPull(1, "sha-1"), runPull(2, "sha-2")}}
	prs := &fakePullRequests{commits: map[int][]Commit{
		1: {{Login: runner.CommitAuthorLogin, Additions: 10}},
		2: {{Login: runner.CommitAuthorLogin, Additions: 3}},
	}}
	opens := &fakeOpenRewrites{}
	deps := openRewriteDeps(prs, opens)
	if err := measureOpen(deps, listed, mergedAt); err != nil {
		t.Fatal(err)
	}
	if want := []int{1, 2}; fmt.Sprint(prs.commitCalls) != fmt.Sprint(want) {
		t.Fatalf("commitCalls = %v, want both heads read once", prs.commitCalls)
	}
	// Only the second head moved, so only its commits are read again.
	listed[scratch][1].HeadSHA = "sha-3"
	prs.commits[2] = []Commit{{Login: runner.CommitAuthorLogin, Additions: 8}}
	if err := measureOpen(deps, listed, mergedAt.Add(time.Minute)); err != nil {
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

// An entry recorded with no head sha cannot show its head unchanged, so a
// listing with none either reads the commits again.
func TestMeasureOpenRewritesRereadsAnEntryRecordedWithNoHead(t *testing.T) {
	prs := &fakePullRequests{commits: map[int][]Commit{1: {{Login: runner.CommitAuthorLogin, Additions: 5}}}}
	opens := &fakeOpenRewrites{byRepo: map[string][]OpenRewrite{scratch: {{Repo: scratch, PR: 1, AgentLines: 99}}}, readAt: map[string]time.Time{}}
	if err := measureOpen(openRewriteDeps(prs, opens), map[string][]ClosedPR{scratch: {runPull(1, "")}}, mergedAt); err != nil {
		t.Fatal(err)
	}
	if got := opens.byRepo[scratch]; len(got) != 1 || got[0].AgentLines != 5 {
		t.Fatalf("recorded %+v, want the commits read again", got)
	}
}

// A good poll, one whose listing failed, and one whose commit reads outlast the
// read's own deadline, in order: the failed listing writes nothing, and the
// timed-out read keeps the previous entry while its repository is still written.
func TestMeasureOpenRewritesKeepsARepositoryWhoseListingFailsOrTimesOut(t *testing.T) {
	listed := map[string][]ClosedPR{scratch: {runPull(1, "sha-1")}}
	prs := &fakePullRequests{commits: map[int][]Commit{1: {{Login: runner.CommitAuthorLogin, Additions: 7}}}}
	opens := &fakeOpenRewrites{}
	deps := openRewriteDeps(prs, opens)
	if err := measureOpen(deps, listed, mergedAt); err != nil {
		t.Fatal(err)
	}
	if len(opens.byRepo[scratch]) != 1 || opens.byRepo[scratch][0].AgentLines != 7 {
		t.Fatalf("recorded %+v, want the good poll's one PR", opens.byRepo[scratch])
	}
	writes := opens.recordCalls
	if err := measureOpen(deps, map[string][]ClosedPR{}, mergedAt.Add(time.Minute)); err != nil {
		t.Fatalf("err = %v, want a failed listing to change that repository only", err)
	}
	if opens.recordCalls != writes {
		t.Fatalf("record wrote %d times, want the failed listing to write none", opens.recordCalls-writes)
	}
	listed[scratch][0].HeadSHA = "sha-2"
	prs.commitBlock = true
	timedOutAt := mergedAt.Add(2 * time.Minute)
	if err := measureOpenRewrites(context.Background(), deps, []string{scratch}, listed, timedOutAt, 20*time.Millisecond); err != nil {
		t.Fatalf("err = %v, want a timed-out read to keep that PR's entry", err)
	}
	if prs.commitOutlasted {
		t.Fatal("the commit read waited past the read's deadline, want it ended by that deadline")
	}
	if got := opens.byRepo[scratch]; len(got) != 1 || got[0].AgentLines != 7 || got[0].HeadSHA != "sha-1" {
		t.Fatalf("after a timed-out read = %+v, want the previous entry kept", got)
	}
	if !opens.readAt[scratch].Equal(timedOutAt) {
		t.Fatalf("read at %v, want the repository written at %v after its read timed out", opens.readAt[scratch], timedOutAt)
	}
}

// A repository listed with no open PR is written empty, so a PR closed since the
// last read is gone.
func TestMeasureOpenRewritesEmptiesARepositoryListedWithNoOpenPR(t *testing.T) {
	prs := &fakePullRequests{commits: map[int][]Commit{1: {{Login: runner.CommitAuthorLogin, Additions: 7}}}}
	opens := &fakeOpenRewrites{}
	deps := openRewriteDeps(prs, opens)
	if err := measureOpen(deps, map[string][]ClosedPR{scratch: {runPull(1, "sha-1")}}, mergedAt); err != nil {
		t.Fatal(err)
	}
	if err := measureOpen(deps, map[string][]ClosedPR{scratch: nil}, mergedAt.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if got := opens.byRepo[scratch]; len(got) != 0 {
		t.Fatalf("recorded %+v, want the closed PR gone", got)
	}
}

// An opening time ahead of the clock is recorded as the clock, so the trim, which
// keeps the newest opened, does not keep that PR forever.
func TestMeasureOpenRewritesClampsAnOpeningTimeAheadOfTheClock(t *testing.T) {
	pr := runPull(1, "sha-1")
	pr.CreatedAt = mergedAt.Add(365 * 24 * time.Hour)
	prs := &fakePullRequests{commits: map[int][]Commit{1: {{Login: runner.CommitAuthorLogin, Additions: 7}}}}
	opens := &fakeOpenRewrites{}
	if err := measureOpen(openRewriteDeps(prs, opens), map[string][]ClosedPR{scratch: {pr}}, mergedAt); err != nil {
		t.Fatal(err)
	}
	if got := opens.byRepo[scratch]; len(got) != 1 || !got[0].OpenedAt.Equal(mergedAt) {
		t.Fatalf("recorded %+v, want its opening time clamped to %v", got, mergedAt)
	}
}

func TestMeasureOpenRewritesRecordsAMissingOpeningTimeAsTheClock(t *testing.T) {
	pr := runPull(1, "sha-1")
	pr.CreatedAt = time.Time{}
	prs := &fakePullRequests{commits: map[int][]Commit{1: {{Login: runner.CommitAuthorLogin, Additions: 7}}}}
	opens := &fakeOpenRewrites{}
	if err := measureOpen(openRewriteDeps(prs, opens), map[string][]ClosedPR{scratch: {pr}}, mergedAt); err != nil {
		t.Fatal(err)
	}
	if got := opens.byRepo[scratch]; len(got) != 1 || !got[0].OpenedAt.Equal(mergedAt) {
		t.Fatalf("recorded %+v, want a missing opening time recorded as %v", got, mergedAt)
	}
}

func TestMeasureOpenRewritesKeepsAPRWhoseCommitsCannotBeRead(t *testing.T) {
	listed := map[string][]ClosedPR{scratch: {runPull(1, "sha-1"), runPull(2, "sha-2")}}
	prs := &fakePullRequests{commits: map[int][]Commit{
		1: {{Login: runner.CommitAuthorLogin, Additions: 10}},
		2: {{Login: runner.CommitAuthorLogin, Additions: 3}},
	}}
	opens := &fakeOpenRewrites{}
	deps := openRewriteDeps(prs, opens)
	if err := measureOpen(deps, listed, mergedAt); err != nil {
		t.Fatal(err)
	}
	// Both heads moved, and only the second PR's commits can be read.
	listed[scratch][0].HeadSHA = "sha-3"
	listed[scratch][1].HeadSHA = "sha-4"
	prs.commits[2] = []Commit{{Login: runner.CommitAuthorLogin, Additions: 9}}
	prs.commitErr, prs.failCommit = errFirestore, 1
	if err := measureOpen(deps, listed, mergedAt.Add(time.Minute)); err != nil {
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
	prs := &fakePullRequests{commits: map[int][]Commit{1: {{Login: runner.CommitAuthorLogin, Additions: 7}}}}
	opens := &fakeOpenRewrites{readErr: errFirestore}
	err := measureOpen(openRewriteDeps(prs, opens), map[string][]ClosedPR{scratch: {runPull(1, "sha-1")}}, mergedAt)
	if !errors.Is(err, errFirestore) {
		t.Fatalf("err = %v, want the record's read failure", err)
	}
	if len(prs.commitCalls) != 0 {
		t.Fatalf("commits read for %v, want none before the record could be read", prs.commitCalls)
	}
	if opens.recordCalls != 0 {
		t.Fatalf("record wrote %d times, want none after the record could not be read", opens.recordCalls)
	}
}

func TestMeasureOpenRewritesFailsWhenARepositoryCannotBeRecorded(t *testing.T) {
	prs := &fakePullRequests{commits: map[int][]Commit{1: {{Login: runner.CommitAuthorLogin, Additions: 7}}}}
	opens := &fakeOpenRewrites{recordErr: errFirestore}
	err := measureOpen(openRewriteDeps(prs, opens), map[string][]ClosedPR{scratch: {runPull(1, "sha-1")}}, mergedAt)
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
	prs := &fakePullRequests{commitErr: errFirestore, failCommit: 1}
	opens := &fakeOpenRewrites{}
	deps := openRewriteDeps(prs, opens)
	var logs bytes.Buffer
	deps.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	if err := measureOpen(deps, map[string][]ClosedPR{scratch: {runPull(1, "sha-1")}}, mergedAt); err != nil {
		t.Fatal(err)
	}
	if len(opens.byRepo[scratch]) != 0 {
		t.Fatalf("recorded %+v, want the unreadable first seen PR left out", opens.byRepo[scratch])
	}
	if !strings.Contains(logs.String(), "openRewriteCommitUnread") {
		t.Fatalf("logs = %q, want the unreadable commit named", logs.String())
	}
}

// A poll records the open runner PRs from the listing its count read, listing
// each repository once, and reads their commits under the record's own
// 60-second deadline.
func TestPollRecordsOpenRewritesFromItsOneListingUnderTheReadDeadline(t *testing.T) {
	deps := pollDeps(fakeSource{}, &fakeQueue{}, &fakeWorkflow{})
	calls := map[string]int{}
	deps.OpenPRs = fakeOpenPRs{pulls: map[string][]ClosedPR{scratch: {runPull(1, "sha-1")}}, calls: calls}
	prs := &fakePullRequests{commits: map[int][]Commit{1: {{Login: runner.CommitAuthorLogin, Additions: 7}}}}
	opens := &fakeOpenRewrites{}
	deps.PullRequests, deps.OpenRewrites = prs, opens
	before := time.Now()
	if _, err := Poll(context.Background(), deps, oneRepo); err != nil {
		t.Fatal(err)
	}
	after := time.Now()
	if calls[scratch] != 1 {
		t.Fatalf("listed %s %d times, want once", scratch, calls[scratch])
	}
	if got := opens.byRepo[scratch]; len(got) != 1 || got[0].AgentLines != 7 {
		t.Fatalf("recorded %+v, want the listed run PR measured", got)
	}
	if !opens.readAt[scratch].Equal(pollAt) {
		t.Fatalf("read at %v, want the listing's time %v", opens.readAt[scratch], pollAt)
	}
	const deadline = 60 * time.Second
	if prs.commitDeadline.Before(before.Add(deadline)) || prs.commitDeadline.After(after.Add(deadline)) {
		t.Fatalf("commits read under deadline %v, want %v after the read began", prs.commitDeadline, deadline)
	}
}

// A poll prunes once, after recording: a repository it no longer lists loses its
// field, while a listed one whose listing failed keeps its previous entries.
func TestPollPrunesTheRepositoriesItNoLongerLists(t *testing.T) {
	deps := pollDeps(fakeSource{}, &fakeQueue{}, &fakeWorkflow{})
	deps.OpenPRs = fakeOpenPRs{pulls: map[string][]ClosedPR{scratch: nil}, err: errFirestore, failOnly: "octo/failed"}
	kept := []OpenRewrite{{Repo: "octo/failed", PR: 4, HeadSHA: "sha-4", AgentLines: 3}}
	opens := &fakeOpenRewrites{
		byRepo: map[string][]OpenRewrite{"octo/failed": kept, "octo/gone": {{Repo: "octo/gone", PR: 9}}},
		readAt: map[string]time.Time{"octo/failed": mergedAt, "octo/gone": mergedAt},
	}
	deps.OpenRewrites = opens
	if _, err := Poll(context.Background(), deps, Config{Repos: []string{scratch, "octo/failed"}}); err != nil {
		t.Fatal(err)
	}
	if opens.pruneCalls != 1 {
		t.Fatalf("pruned %d times, want once per poll", opens.pruneCalls)
	}
	if _, ok := opens.byRepo["octo/gone"]; ok {
		t.Fatalf("record = %+v, want the unlisted repository's field gone", opens.byRepo)
	}
	if got := opens.byRepo["octo/failed"]; len(got) != 1 || got[0].PR != 4 || got[0].AgentLines != 3 {
		t.Fatalf("failed listing's field = %+v, want its previous entries kept", got)
	}
}

func TestMeasureOpenRewritesFailsWhenTheRecordCannotBePruned(t *testing.T) {
	opens := &fakeOpenRewrites{pruneErr: errFirestore}
	err := measureOpen(openRewriteDeps(&fakePullRequests{}, opens), map[string][]ClosedPR{scratch: nil}, mergedAt)
	if !errors.Is(err, errFirestore) {
		t.Fatalf("err = %v, want the prune's failure", err)
	}
}
