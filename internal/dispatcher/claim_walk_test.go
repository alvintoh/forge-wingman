package dispatcher

import (
	"context"
	"strings"
	"testing"
)

func TestPollHoldsTheWalkWhenTheBreakerCannotBeRead(t *testing.T) {
	q := &fakeQueue{candidates: []Candidate{{RunID: "run-a", Repo: "octo/scratch", Size: "S", Priority: 1}}}
	deps := pollDeps(fakeSource{}, q, &fakeWorkflow{})
	deps.Breaker = fakeBreaker{err: errFirestore}
	logs := captureLogs(&deps)
	if _, err := Poll(context.Background(), deps, buildConfig); err != nil {
		t.Fatal(err)
	}
	if len(q.tryClaims) != 1 || !q.tryClaims[0].facts.BreakerTripped {
		t.Fatalf("tryClaims = %+v, want the walk held as a tripped breaker would", q.tryClaims)
	}
	if !strings.Contains(logs.String(), "breakerCheckFailed") {
		t.Fatalf("logs = %s, want the failed breaker read named", logs.String())
	}
}
