package dispatcher

import (
	"context"
	"strings"
	"testing"
)

func TestReviewCountCountsEveryPullAwaitingTheOwner(t *testing.T) {
	humans := []ClosedPR{
		{Author: "octocat", Head: "feature/interactive"},
		{Author: "octocat", Head: "hotfix/typo", Draft: true},
		{Author: "forge-wingman-runner[bot]", Head: "wingman/frg-18-1-1"},
		{Head: "feature/no-author"},
	}
	bots := []ClosedPR{
		{Author: "dependabot[bot]", Head: "dependabot/npm/react"},
		{Author: "Renovate[Bot]", Head: "renovate/react"},
		{Author: "octocat", Head: "feature/interactive"},
	}
	for name, tt := range map[string]struct {
		pulls []ClosedPR
		want  int
	}{
		"the humans, the draft, the run's own and one with no author": {humans, 4},
		"a dependency bot's is left out":                              {bots, 1},
	} {
		t.Run(name, func(t *testing.T) {
			if got := reviewCount(tt.pulls); got != tt.want {
				t.Fatalf("reviewCount = %d over %+v, want %d", got, tt.pulls, tt.want)
			}
		})
	}
}

func TestPollNamesTheOpenPRCountItCannotRead(t *testing.T) {
	q := &fakeQueue{candidates: []Candidate{{RunID: "run-a", Repo: "octo/a", Size: "S", Priority: 1}}}
	deps := pollDeps(fakeSource{}, q, &fakeWorkflow{})
	deps.OpenPRs = fakeOpenPRs{err: errFirestore}
	logs := captureLogs(&deps)
	if _, err := Poll(context.Background(), deps, Config{Repos: []string{"octo/a"}}); err != nil {
		t.Fatal(err)
	}
	if len(q.tryClaims) != 1 || q.tryClaims[0].facts.OpenPRsKnown {
		t.Fatalf("facts = %+v, want the count unknown so review WIP holds the run", q.tryClaims)
	}
	if !strings.Contains(logs.String(), "openPRCountFailed") {
		t.Fatalf("logs = %s, want the failed count read named", logs.String())
	}
}

func TestPollKeepsTheCountWholeWhenTheSupersededPRCannotBeRead(t *testing.T) {
	q := &fakeQueue{candidates: []Candidate{{RunID: "run-a", Repo: "octo/a", Priority: 1, SupersededPR: 140}}}
	deps := pollDeps(fakeSource{}, q, &fakeWorkflow{})
	deps.OpenPRs = fakeOpenPRs{open: map[string]int{"octo/a": 3}, pullErr: errFirestore}
	logs := captureLogs(&deps)
	if _, err := Poll(context.Background(), deps, Config{Repos: []string{"octo/a"}}); err != nil {
		t.Fatal(err)
	}
	if len(q.tryClaims) != 1 {
		t.Fatalf("tryClaims = %+v, want the one candidate considered", q.tryClaims)
	}
	if got := q.tryClaims[0].facts; !got.OpenPRsKnown || got.OpenPRs != 3 {
		t.Fatalf("facts = %+v, want the whole count so the run is held", got)
	}
	if !strings.Contains(logs.String(), "supersededPRStateUnread") {
		t.Fatalf("logs = %s, want the unread superseded PR named", logs.String())
	}
}
