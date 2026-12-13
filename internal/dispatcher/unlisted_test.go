package dispatcher

import (
	"context"
	"slices"
	"strings"
	"testing"
)

// unlistedQueue queues a run in a listed repository spelled in other casing, a
// new claim and a planned build in a repository no project lists.
func unlistedQueue() *fakeQueue {
	return &fakeQueue{candidates: []Candidate{
		{RunID: "listed", Repo: "Octo/Scratch", Size: "M", Priority: 1},
		{RunID: "removed", Repo: "octo/gone", Size: "M", Priority: 2},
		{RunID: "removed-build", Repo: "octo/gone", Size: "M", Stage: StageBuild, Priority: 3},
	}}
}

func triedClaims(q *fakeQueue) []string {
	out := make([]string, 0, len(q.tryClaims))
	for _, call := range q.tryClaims {
		out = append(out, call.runID)
	}
	return out
}

func TestPollHoldsANewClaimWhoseRepositoryIsNoLongerListed(t *testing.T) {
	q := unlistedQueue()
	d := pollDeps(fakeSource{}, q, &fakeWorkflow{})
	logs := captureLogs(&d)
	cfg := Config{Repos: []string{"octo/scratch"}, TwoStage: true}
	if _, err := Poll(context.Background(), d, cfg); err != nil {
		t.Fatal(err)
	}
	// The planned build's plan was claimed while the project was listed, so it
	// runs to its end; only the new claim is held.
	if got, want := triedClaims(q), []string{"listed", "removed-build"}; !slices.Equal(got, want) {
		t.Fatalf("tried claims = %v, want %v", got, want)
	}
	if !strings.Contains(logs.String(), "msg=runHeldUnlisted run=removed repo=octo/gone") {
		t.Fatalf("logs = %s, want the held run logged with its repository", logs.String())
	}
	if strings.Contains(logs.String(), "runHeldUnlisted run=listed") || strings.Contains(logs.String(), "runHeldUnlisted run=removed-build") {
		t.Fatalf("logs = %s, want only the new claim of the removed project held", logs.String())
	}
}

func TestPollClaimsAHeldRunOnceItsProjectIsListedAgain(t *testing.T) {
	q := unlistedQueue()
	d := pollDeps(fakeSource{}, q, &fakeWorkflow{})
	cfg := Config{Repos: []string{"octo/scratch"}, TwoStage: true}
	if _, err := Poll(context.Background(), d, cfg); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(triedClaims(q), "removed") {
		t.Fatalf("tried claims = %v, want the removed project's run held", triedClaims(q))
	}
	q.tryClaims = nil
	cfg.Repos = []string{"octo/scratch", "octo/gone"}
	if _, err := Poll(context.Background(), d, cfg); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(triedClaims(q), "removed") {
		t.Fatalf("tried claims = %v, want the run claimed once its project is listed again", triedClaims(q))
	}
}

func TestPollMatchesAListedRepositoryWhateverItsCase(t *testing.T) {
	q := &fakeQueue{candidates: []Candidate{{RunID: "listed", Repo: "octo/scratch", Size: "M", Priority: 1}}}
	d := pollDeps(fakeSource{}, q, &fakeWorkflow{})
	cfg := Config{Repos: []string{"Octo/Scratch"}, TwoStage: true}
	if _, err := Poll(context.Background(), d, cfg); err != nil {
		t.Fatal(err)
	}
	if got := triedClaims(q); !slices.Equal(got, []string{"listed"}) {
		t.Fatalf("tried claims = %v, want the run of a project listed in other casing claimed", got)
	}
}
