package dispatcher

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/alvintoh/forge-wingman/internal/providers"
)

// failPlan is ModelPlans whose read fails for one provider only, so a test can
// fail the chosen-model check after the ticket's own models checked clean.
type failPlan struct {
	plans map[string]providers.Plan
	fail  string
}

func (p failPlan) Plan(_ context.Context, provider string) (providers.Plan, bool, error) {
	if provider == p.fail {
		return providers.Plan{}, false, errors.New("firestore down")
	}
	plan, ok := p.plans[provider]
	return plan, ok, nil
}

func TestPollHoldsARetriedRunWhoseChosenModelCannotBeChecked(t *testing.T) {
	q := &fakeQueue{
		holds:        map[string]bool{"FRG-18": true},
		retried:      map[string]bool{"FRG-18": true},
		chosenModels: map[string]string{"FRG-18": "chosen/x"},
		candidates:   []Candidate{{RunID: "FRG-18", Repo: "octo/scratch", Size: "S", Priority: 2, Attempt: 1}},
	}
	deps := pollDeps(fakeSource{issues: []Issue{admitted("size:S", "repo:octo/scratch")}}, q, &fakeWorkflow{})
	deps.ModelPlans = failPlan{fail: "chosen"}
	logs := captureLogs(&deps)
	cfg := planConfig()
	cfg.Plans = slices.Concat(cfg.Plans, []string{"chosen"})
	res, err := Poll(context.Background(), deps, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(q.tryClaims) != 0 || len(res.Deferrals) != 1 || res.Deferrals[0].Ceiling != ConditionModelsUnchecked {
		t.Fatalf("claims %d, deferrals %+v, want the retry held on %s", len(q.tryClaims), res.Deferrals, ConditionModelsUnchecked)
	}
	if !strings.Contains(logs.String(), "retriedModelsUnchecked") {
		t.Fatalf("logs = %s, want the unread chosen model named", logs.String())
	}
}

func TestPollReturnsAFailedRetriedModelRefresh(t *testing.T) {
	q := &fakeQueue{holds: map[string]bool{"FRG-18": true}, retried: map[string]bool{"FRG-18": true}, refreshRetriedErr: errFirestore}
	deps := pollDeps(fakeSource{issues: []Issue{admitted("size:S", "repo:octo/scratch", "model:allowance/a")}}, q, &fakeWorkflow{})
	deps.ModelPlans = &fakeModelPlans{plans: modelPlans}
	if _, err := Poll(context.Background(), deps, planConfig()); !errors.Is(err, errFirestore) {
		t.Fatalf("err = %v, want the failed model refresh returned", err)
	}
	if len(q.tryClaims) != 0 {
		t.Fatalf("tryClaims = %+v, want the poll stopped before the claim walk", q.tryClaims)
	}
}
