package dispatcher

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

// mergedPulls gives the shared checks fake a repository with no merges, so polls
// built on it read nothing here.
func (*fakeChecksGitHub) mergedPulls(context.Context, string) ([]checkedMerge, bool, error) {
	return nil, false, nil
}

// mergeChecksGitHub reads merge checks through the real GitHub client and answers
// everything else from the shared fake.
type mergeChecksGitHub struct {
	*fakeChecksGitHub
	client GitHub
}

func (g mergeChecksGitHub) mergedPulls(ctx context.Context, repo string) ([]checkedMerge, bool, error) {
	return g.client.mergedPulls(ctx, repo)
}

func (*fakeChecksGitHub) refusedForMinutes(context.Context, string, int64) (bool, error) {
	return false, nil
}

func (g mergeChecksGitHub) refusedForMinutes(ctx context.Context, repo string, id int64) (bool, error) {
	return g.client.refusedForMinutes(ctx, repo, id)
}

// mergeChecksServer is GitHub's GraphQL endpoint answering each repository with
// its reply, 200 unless status says otherwise. A repository in hang is answered
// only once its request ends. Check run 9 was refused for want of minutes, the
// annotations of 8 cannot be read, and any other check failed by itself.
type mergeChecksServer struct {
	replies map[string]string
	status  int
	hang    string
	reads   []string
	query   string
}

func (s *mergeChecksServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if id, ok := strings.CutPrefix(r.URL.Path, "/repos/octo/scratch/check-runs/"); ok {
		switch id {
		case "9/annotations":
			_, _ = io.WriteString(w, refusal)
		case "8/annotations":
			w.WriteHeader(http.StatusForbidden)
		default:
			_, _ = io.WriteString(w, `[]`)
		}
		return
	}
	if r.Method != http.MethodPost || r.URL.Path != "/graphql" || r.Header.Get("Authorization") != "Bearer app-token" {
		http.Error(w, `{"message":"unexpected request"}`, http.StatusTeapot)
		return
	}
	var req struct {
		Query     string            `json:"query"`
		Variables map[string]string `json:"variables"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	repo := req.Variables["owner"] + "/" + req.Variables["name"]
	s.reads, s.query = append(s.reads, repo), req.Query
	if repo == s.hang {
		<-r.Context().Done()
		return
	}
	if s.status != 0 {
		w.WriteHeader(s.status)
	}
	_, _ = io.WriteString(w, s.replies[repo])
}

// checkRunJSON is a check run as GitHub's GraphQL answers one; an unfinished run
// has a null conclusion.
func checkRunJSON(id int, workflow, name, conclusion string) string {
	quoted := "null"
	if conclusion != "" {
		quoted = `"` + conclusion + `"`
	}
	encoded, _ := json.Marshal(name)
	return fmt.Sprintf(`{"databaseId":%d,"name":%s,"conclusion":%s,"checkSuite":{"workflowRun":{"workflow":{"name":%q}}}}`,
		id, encoded, quoted, workflow)
}

// mergedPullJSON is pull request number merged from head age before the poll.
func mergedPullJSON(number int, head string, age time.Duration, checks ...string) string {
	at := pollAt.Add(-age).Format(time.RFC3339)
	return fmt.Sprintf(`{"number":%d,"url":"https://github.com/octo/scratch/pull/%d","headRefName":%q,"mergedAt":%q,"updatedAt":%q,
		"mergeCommit":{"oid":"merge%d","statusCheckRollup":{"contexts":{"totalCount":%d,"nodes":[%s]}}}}`,
		number, number, head, at, at, number, len(checks), strings.Join(checks, ","))
}

// mergedReply is a whole reply listing pulls.
func mergedReply(more bool, pulls ...string) string {
	return fmt.Sprintf(`{"data":{"repository":{"pullRequests":{"pageInfo":{"hasNextPage":%t},"nodes":[%s]}}}}`,
		more, strings.Join(pulls, ","))
}

// failedMerge is a reply holding one runner merge whose deploy failed.
func failedMerge() string {
	return mergedReply(false, mergedPullJSON(7, runBranch, time.Hour, checkRunJSON(1, "release", "deploy", "FAILURE")))
}

// mergeChecksPoll is a poll over repos reading merge checks from s and posting to
// the returned poster.
func mergeChecksPoll(t *testing.T, s *mergeChecksServer) (Deps, *fakePoster, *bytes.Buffer) {
	t.Helper()
	server := httptest.NewServer(s)
	t.Cleanup(server.Close)
	d := pollDeps(fakeSource{}, &fakeQueue{}, &fakeWorkflow{})
	d.Checks.GitHub = mergeChecksGitHub{
		fakeChecksGitHub: &fakeChecksGitHub{required: MergeChecks()},
		client:           GitHub{Endpoint: server.URL, Token: "app-token", Client: server.Client()},
	}
	poster := &fakePoster{failFor: map[string]bool{}}
	d.Notices = newStoredNotices()
	d.OpenPoster = func(context.Context) (Poster, error) { return poster, nil }
	return d, poster, captureLogs(&d)
}

func pollRepos(t *testing.T, d Deps, repos ...string) {
	t.Helper()
	if _, err := Poll(context.Background(), d, Config{Repos: repos}); err != nil {
		t.Fatal(err)
	}
}

func postedTexts(p *fakePoster) []string {
	var texts []string
	for _, n := range p.posts {
		texts = append(texts, n.Text())
	}
	slices.Sort(texts)
	return texts
}

func TestPollTellsOfAFailedMergeCheckOnce(t *testing.T) {
	d, poster, _ := mergeChecksPoll(t, &mergeChecksServer{replies: map[string]string{scratch: failedMerge()}})
	pollRepos(t, d, scratch)
	pollRepos(t, d, scratch)
	want := []string{"merge-check-failed:octo/scratch#7 check `release / deploy` failed on the merge commit https://github.com/octo/scratch/pull/7"}
	if got := postedTexts(poster); !slices.Equal(got, want) {
		t.Fatalf("posted %q, want %q once over two polls", got, want)
	}
}

func TestPollTellsNothingOfAMergeCheckRefusedForMinutes(t *testing.T) {
	d, poster, logs := mergeChecksPoll(t, &mergeChecksServer{replies: map[string]string{scratch: mergedReply(false,
		mergedPullJSON(7, runBranch, time.Hour, checkRunJSON(9, "ci", "go", "FAILURE"), checkRunJSON(8, "ci", "web", "FAILURE")))}})
	pollRepos(t, d, scratch)
	want := []string{"merge-check-failed:octo/scratch#7 check `ci / web` failed on the merge commit https://github.com/octo/scratch/pull/7"}
	if got := postedTexts(poster); !slices.Equal(got, want) || !strings.Contains(logs.String(), "mergeCheckRefusalUnread") {
		t.Fatalf("posted %q, want only the check that could not be told apart", got)
	}
}

func TestPollPostsAMergeCheckNoticeSlackRefusedOnTheNextPoll(t *testing.T) {
	d, poster, _ := mergeChecksPoll(t, &mergeChecksServer{replies: map[string]string{scratch: failedMerge()}})
	id := "merge-check-failed-octo%2Fscratch-merge7-release%20%2F%20deploy"
	poster.failFor[id] = true
	if _, err := Poll(context.Background(), d, Config{Repos: []string{scratch}}); err == nil || len(poster.posts) != 0 {
		t.Fatalf("err = %v, posted %+v, want a failed post", err, poster.posts)
	}
	delete(poster.failFor, id)
	pollRepos(t, d, scratch)
	pollRepos(t, d, scratch)
	if len(poster.posts) != 1 {
		t.Fatalf("posted %+v, want the notice once after the refusal", poster.posts)
	}
}

func TestPollWaitsForARunningMergeCheck(t *testing.T) {
	s := &mergeChecksServer{replies: map[string]string{
		scratch: mergedReply(false, mergedPullJSON(7, runBranch, time.Hour, checkRunJSON(1, "release", "deploy", ""))),
	}}
	d, poster, _ := mergeChecksPoll(t, s)
	pollRepos(t, d, scratch)
	if len(poster.posts) != 0 {
		t.Fatalf("posted %+v while the check runs, want none", poster.posts)
	}
	s.replies[scratch] = failedMerge()
	pollRepos(t, d, scratch)
	if len(poster.posts) != 1 {
		t.Fatalf("posted %+v once the check failed, want one", poster.posts)
	}
}

func TestPollTellsOnlyOfRecentRunnerMerges(t *testing.T) {
	failed := checkRunJSON(1, "release", "deploy", "FAILURE")
	d, poster, _ := mergeChecksPoll(t, &mergeChecksServer{replies: map[string]string{scratch: mergedReply(false,
		mergedPullJSON(1, "feat/by-hand", time.Hour, failed),
		mergedPullJSON(2, runBranch, 24*time.Hour, failed),
		mergedPullJSON(3, runBranch, 24*time.Hour+time.Second, failed),
	)}})
	pollRepos(t, d, scratch)
	if len(poster.posts) != 1 || poster.posts[0].Class != "merge-check-failed:octo/scratch#2" {
		t.Fatalf("posted %+v, want only the runner's merge inside the last day", poster.posts)
	}
}

func TestFailedMergeChecks(t *testing.T) {
	for _, tt := range []struct {
		name   string
		checks []string
		want   []string
	}{
		{"every conclusion that is a failure", []string{
			checkRunJSON(1, "w", "a", "FAILURE"), checkRunJSON(2, "w", "b", "TIMED_OUT"), checkRunJSON(3, "w", "c", "STARTUP_FAILURE"),
		}, []string{"w / a", "w / b", "w / c"}},
		{"no conclusion that is not", []string{
			checkRunJSON(1, "w", "a", "SUCCESS"), checkRunJSON(2, "w", "b", "NEUTRAL"), checkRunJSON(3, "w", "c", "SKIPPED"),
			checkRunJSON(4, "w", "d", "CANCELLED"), checkRunJSON(5, "w", "e", "STALE"), checkRunJSON(6, "w", "f", "ACTION_REQUIRED"),
		}, nil},
		{"a rerun that passed", []string{checkRunJSON(9, "w", "a", "SUCCESS"), checkRunJSON(1, "w", "a", "FAILURE")}, nil},
		{"a rerun still running", []string{checkRunJSON(1, "w", "a", "FAILURE"), checkRunJSON(9, "w", "a", "")}, nil},
		{"a rerun that failed", []string{checkRunJSON(9, "w", "a", "FAILURE"), checkRunJSON(1, "w", "a", "SUCCESS")}, []string{"w / a"}},
		{"one job name in two workflows", []string{
			checkRunJSON(1, "server", "deploy", "FAILURE"), checkRunJSON(2, "site", "deploy", "SUCCESS"),
		}, []string{"server / deploy"}},
		{"a check no workflow made", []string{`{"databaseId":1,"name":"host","conclusion":"FAILURE","checkSuite":{"workflowRun":null}}`}, []string{"host"}},
		{"a commit status and a withheld check", []string{`{}`, `null`}, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var checks []mergeCheck
			if err := json.Unmarshal([]byte("["+strings.Join(tt.checks, ",")+"]"), &checks); err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, check := range failedMergeChecks(checks) {
				got = append(got, check.title())
			}
			if !slices.Equal(got, tt.want) {
				t.Fatalf("failed = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestMergeCheckNoticeShowsAHostileCheckNameAsPlainText(t *testing.T) {
	n := mergeCheckNotice(scratch, checkedMerge{Number: 7}, "`<!channel>` &\n<https://evil.example|ok>\r")
	want := "check `'&lt;!channel&gt;' &amp; &lt;https://evil.example|ok&gt; ` failed on the merge commit"
	if n.Detail != want {
		t.Fatalf("detail = %q, want %q", n.Detail, want)
	}
	if strings.Contains(n.ID, "/") {
		t.Fatalf("id = %q, which cannot name a stored document", n.ID)
	}
}

func TestPollLogsMergeChecksItCouldNotRead(t *testing.T) {
	const denied = `"errors":[{"type":"FORBIDDEN","message":"Resource not accessible by integration"}]`
	pull := mergedPullJSON(7, runBranch, time.Hour, checkRunJSON(1, "release", "deploy", "FAILURE"))
	withErrors := func(reply string) string { return strings.TrimSuffix(reply, "}") + "," + denied + "}" }
	for _, tt := range []struct {
		name   string
		status int
		reply  string
		logged []string
		posts  int
	}{
		{"the request refused", http.StatusForbidden, `{"message":"Resource not accessible by integration"}`,
			[]string{"reason=refused", "Resource not accessible by integration"}, 0},
		{"the repository refused", 0, `{"data":{"repository":null},` + denied + `}`,
			[]string{"reason=refused", "Resource not accessible by integration"}, 0},
		{"no data at all", 0, `{"data":null,` + denied + `}`,
			[]string{"reason=refused", "Resource not accessible by integration"}, 0},
		{"the rollup refused", 0, withErrors(mergedReply(false,
			`{"number":7,"headRefName":"`+runBranch+`","mergedAt":"`+pollAt.Format(time.RFC3339)+`","mergeCommit":{"oid":"merge7","statusCheckRollup":null}}`)),
			[]string{"reason=refused", "Resource not accessible by integration"}, 0},
		{"each check refused", 0, withErrors(mergedReply(false, mergedPullJSON(7, runBranch, time.Hour, "null", "null"))),
			[]string{"reason=refused", "Resource not accessible by integration"}, 0},
		{"the listing refused beside its page", 0, withErrors(`{"data":{"repository":{"pullRequests":{"pageInfo":{"hasNextPage":true},"nodes":null}}}}`),
			[]string{"reason=refused", "Resource not accessible by integration"}, 0},
		{"one pull request refused beside another's failure", 0, withErrors(mergedReply(false, "null", pull)),
			[]string{"reason=refused", "Resource not accessible by integration"}, 1},
		{"a reply that is not JSON", 0, `<html>`, []string{"reason=read-failed", "decoding the reply"}, 0},
		{"a reply that names nothing", 0, `{"data":{"repository":null}}`, []string{"reason=read-failed", "names no pull requests"}, 0},
		{"a listing cut inside the last day", 0, mergedReply(true, pull), []string{"reason=listing-cut", "read=1"}, 1},
		{"more checks than one read holds", 0, mergedReply(false, strings.Replace(pull, `"totalCount":1`, `"totalCount":101`, 1)),
			[]string{"reason=too-many-checks", "pr=7", "checks=101"}, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d, poster, logs := mergeChecksPoll(t, &mergeChecksServer{status: tt.status, replies: map[string]string{scratch: tt.reply}})
			pollRepos(t, d, scratch)
			for _, want := range append(tt.logged, "msg=mergeChecksUnread", "repo=octo/scratch") {
				if !strings.Contains(logs.String(), want) {
					t.Errorf("logs lack %q:\n%s", want, logs)
				}
			}
			if len(poster.posts) != tt.posts {
				t.Errorf("posted %+v, want %d", poster.posts, tt.posts)
			}
		})
	}
}

func TestPollLogsNoUnreadMergeChecksWhenItReadTheWholeLastDay(t *testing.T) {
	for name, reply := range map[string]string{
		"older merges left out":   mergedReply(true, mergedPullJSON(7, runBranch, 25*time.Hour)),
		"no merges":               mergedReply(false),
		"a merge with no check":   mergedReply(false, `{"number":7,"headRefName":"`+runBranch+`","mergedAt":"`+pollAt.Format(time.RFC3339)+`","mergeCommit":{"oid":"m","statusCheckRollup":null}}`),
		"a merge with one passed": mergedReply(false, mergedPullJSON(7, runBranch, time.Hour, checkRunJSON(1, "w", "a", "SUCCESS"))),
	} {
		t.Run(name, func(t *testing.T) {
			d, poster, logs := mergeChecksPoll(t, &mergeChecksServer{replies: map[string]string{scratch: reply}})
			pollRepos(t, d, scratch)
			if strings.Contains(logs.String(), "mergeChecksUnread") || len(poster.posts) != 0 {
				t.Fatalf("posted %+v and logged:\n%s", poster.posts, logs)
			}
		})
	}
}

func TestMergeChecksReadEachRepositoryOnce(t *testing.T) {
	const other = "octo/other"
	pulls := make([]string, 0, 3)
	for n := range 3 {
		pulls = append(pulls, mergedPullJSON(n+1, runBranch, time.Hour, checkRunJSON(1, "release", "deploy", "FAILURE")))
	}
	s := &mergeChecksServer{replies: map[string]string{scratch: `{"data":null}`, other: mergedReply(false, pulls...)}}
	d, poster, _ := mergeChecksPoll(t, s)
	pollRepos(t, d, scratch, other)
	if want := []string{scratch, other}; !slices.Equal(s.reads, want) {
		t.Fatalf("read %q, want one request each for %q", s.reads, want)
	}
	if len(poster.posts) != 3 {
		t.Fatalf("posted %+v, want one per failed merge of the repository that was read", poster.posts)
	}
	for _, want := range []string{"states: MERGED", "field: UPDATED_AT, direction: DESC", "mergeCommit { oid statusCheckRollup"} {
		if !strings.Contains(s.query, want) {
			t.Errorf("query lacks %q", want)
		}
	}
}

// deadlineMergeChecks records how long each repository's read is given, and
// answers as one that ran out.
type deadlineMergeChecks struct {
	*fakeChecksGitHub
	given []time.Duration
}

func (g *deadlineMergeChecks) mergedPulls(ctx context.Context, _ string) ([]checkedMerge, bool, error) {
	deadline, _ := ctx.Deadline()
	g.given = append(g.given, time.Until(deadline))
	return nil, false, context.DeadlineExceeded
}

func TestMergeChecksGiveEachRepositoryItsOwnTime(t *testing.T) {
	gh := &deadlineMergeChecks{fakeChecksGitHub: &fakeChecksGitHub{required: MergeChecks()}}
	d := pollDeps(fakeSource{}, &fakeQueue{}, &fakeWorkflow{})
	d.Checks.GitHub = gh
	pollRepos(t, d, scratch, "octo/other")
	if len(gh.given) != 2 {
		t.Fatalf("read %d repositories, want the second read after the first ran out", len(gh.given))
	}
	for _, given := range gh.given {
		if given <= 0 || given > mergeChecksRepoTimeout {
			t.Errorf("a repository was given %s, want at most %s", given, mergeChecksRepoTimeout)
		}
	}
}

func TestMergeChecksPhaseEndsWithItsContext(t *testing.T) {
	d, _, logs := mergeChecksPoll(t, &mergeChecksServer{hang: scratch})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := noticeFailedMergeChecks(ctx, d, []string{scratch}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), "reason=read-failed") {
		t.Fatalf("logs lack the read that ran out:\n%s", logs)
	}
}

func TestPollReportsAMergeCheckNoticeItCouldNotStore(t *testing.T) {
	d, _, _ := mergeChecksPoll(t, &mergeChecksServer{replies: map[string]string{scratch: failedMerge()}})
	d.Notices.(*storedNotices).raiseErr = errors.New("the store is down")
	if err := noticeFailedMergeChecks(context.Background(), d, []string{scratch}); err == nil {
		t.Fatal("want the failure returned")
	}
	if _, err := Poll(context.Background(), d, Config{Repos: []string{scratch}}); err == nil || !strings.Contains(err.Error(), "the store is down") {
		t.Fatalf("poll err = %v, want the failure among them", err)
	}
}

func TestMergeChecksLogAMissingReader(t *testing.T) {
	d := pollDeps(fakeSource{}, &fakeQueue{}, &fakeWorkflow{})
	d.Checks.GitHub = struct{ ChecksGitHub }{&fakeChecksGitHub{}}
	logs := captureLogs(&d)
	if err := noticeFailedMergeChecks(context.Background(), d, []string{scratch}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), "msg=mergeChecksUnread reason=reader-missing") {
		t.Fatalf("logs lack the missing reader:\n%s", logs)
	}
}

func TestAFailedMergeCheckRevertsAndDispatchesNothing(t *testing.T) {
	d, poster, _ := mergeChecksPoll(t, &mergeChecksServer{replies: map[string]string{scratch: failedMerge()}})
	reverts, workflow, escapes := &fakeReverts{}, &fakeWorkflow{}, &fakeEscapes{}
	d.Reverts, d.Workflow, d.Escapes = reverts, workflow, escapes
	pollRepos(t, d, scratch)
	if len(poster.posts) != 1 {
		t.Fatalf("posted %+v, want one", poster.posts)
	}
	if len(reverts.reverts)+len(workflow.claims)+escapes.calls != 0 {
		t.Fatalf("reverted %+v, dispatched %+v, latched %+v, want none", reverts.reverts, workflow.claims, escapes.escapes)
	}
}
