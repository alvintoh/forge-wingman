package dispatcher

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// checksOnGitHub is a fakeChecksGitHub whose outcomes GitHub's real reader decides
// from a server holding runs, the check runs of each commit.
type checksOnGitHub struct {
	*fakeChecksGitHub
	gh GitHub
}

func (c checksOnGitHub) ChecksOutcome(ctx context.Context, repo, sha string, required []string) (string, error) {
	return c.gh.ChecksOutcome(ctx, repo, sha, required)
}

func onGitHub(t *testing.T, fake *fakeChecksGitHub, runs map[string]string) checksOnGitHub {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/status") {
			_, _ = io.WriteString(w, `{"state":"pending","total_count":0,"statuses":[]}`)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/annotations") {
			_, _ = io.WriteString(w, `[]`)
			return
		}
		_, sha, _ := strings.Cut(strings.TrimSuffix(r.URL.Path, "/check-runs"), "/commits/")
		_, _ = io.WriteString(w, `{"check_runs":[`+runs[sha]+`]}`)
	}))
	t.Cleanup(srv.Close)
	return checksOnGitHub{fake, GitHub{Endpoint: srv.URL, Token: "t", Client: srv.Client()}}
}

func finished(name, conclusion string) string {
	return `{"id":1,"name":"` + name + `","status":"completed","conclusion":"` + conclusion + `"}`
}

// ownerPathsNames is the check's name here and in a repository that calls the workflow.
var ownerPathsNames = []string{"owner-paths", "owner-paths / owner-paths"}

// A commit on main never has the owner-paths check, so requiring it must not leave
// main pending for ever, which would stop every revert.
func TestARedMainIsRevertedWhileMainRequiresTheOwnersApproval(t *testing.T) {
	for _, name := range ownerPathsNames {
		t.Run(name, func(t *testing.T) {
			f := redMain()
			f.checks.required = []string{"go", "web", name}
			f.deps.Checks.GitHub = onGitHub(t, f.checks, map[string]string{
				redMergeCommit: finished("go", "failure") + "," + finished("web", "success"),
				greenBase:      finished("go", "success") + "," + finished("web", "success"),
			})
			f.poll(t)
			f.reverted(t, autoMergedPR())
		})
	}
}

// A run's result says whether its code passed. An approval still to come, or a pull
// request opened before the check existed, changes nothing about that.
func TestSettleChecksReadsNothingFromTheOwnersApproval(t *testing.T) {
	code := finished("go", "success") + "," + finished("web", "success")
	for _, name := range ownerPathsNames {
		for state, tt := range map[string]struct{ runs, want string }{
			"not approved":               {code + "," + finished(name, "failure"), CheckGreen},
			"never ran":                  {code, CheckGreen},
			"approved, the code failing": {finished("go", "failure") + "," + finished("web", "success") + "," + finished(name, "success"), CheckFailing},
		} {
			t.Run(name+", "+state, func(t *testing.T) {
				d, store, gh, _ := checksFixture("", UnsettledRun{ID: "run-1", PRURL: checksPR, StartedAt: checksAt.Add(-25 * time.Hour)})
				gh.required = []string{"go", "web", name}
				d.Checks.GitHub = onGitHub(t, gh, map[string]string{"agent1": tt.runs})
				if err := settleChecks(context.Background(), d); err != nil {
					t.Fatal(err)
				}
				if len(store.recorded) != 1 || store.recorded[0].result != tt.want {
					t.Fatalf("recorded = %+v, want one %s", store.recorded, tt.want)
				}
			})
		}
	}
}
