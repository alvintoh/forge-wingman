package main

import (
	"cmp"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	ownerPathsHead = "1111111111111111111111111111111111111111"
	olderHead      = "2222222222222222222222222222222222222222"
	mainFork       = "3333333333333333333333333333333333333333"
)

// fakeOwnerPathsGH answers each read the check makes from its file, through the real jq, and
// refuses any other call. A read listed in broken fails that many times first.
const fakeOwnerPathsGH = `#!/usr/bin/env bash
[[ "$1" == api ]] || { echo "unexpected gh $*" >&2; exit 64; }
shift
paginate=false
[[ "$1" == --paginate ]] && { paginate=true; shift; }
[[ "$2" == --jq && $# == 3 ]] || { echo "unexpected gh api $*" >&2; exit 64; }
case "$paginate $1" in
  "false repos/octo/app/pulls/7") read=pull ;;
  "false repos/octo/app/compare/refs/heads/main...` + ownerPathsHead + `?per_page=1&page=2") read=compare ;;
  "false repos/octo/app/git/trees/` + mainFork + `") read=old ;;
  "false repos/octo/app/git/trees/` + ownerPathsHead + `") read=new ;;
  "false repos/octo/app/actions/workflows/owner-paths.yml/runs?event=pull_request_target&head_sha=` + olderHead + `&per_page=100") read=runs ;;
  "true repos/octo/app/pulls/7/reviews?per_page=100") read=reviews ;;
  *) echo "unexpected gh api $*" >&2; exit 64 ;;
esac
echo "$read" >> "$FAKE/calls"
if [[ -s "$FAKE/$read.broken" ]]; then
  # A listing can fail after its first page was printed.
  jq -rc "$3" "$FAKE/$read.json"
  sed -i 1d "$FAKE/$read.broken"
  echo "HTTP 502" >&2
  exit 1
fi
jq -rc "$3" "$FAKE/$read.json"
`

// ownerPathsPull is a pull request as GitHub answers for it. The zero one is a bot's, into
// main, just opened at the event's head and changing nothing.
type ownerPathsPull struct {
	// old and new are the root of the tree where the branch left main and at the head.
	old, new []map[string]string
	cut      bool
	unforked bool
	author   string
	sender   string
	action   string
	base     string
	runs     []map[string]any
	reviews  []map[string]any
	broken   map[string]int
}

func entry(path, mode, sha string) map[string]string {
	return map[string]string{"path": path, "mode": mode, "sha": sha}
}

func dir(sha string) []map[string]string {
	return []map[string]string{entry(".github", "040000", sha), entry("cmd", "040000", "c"+sha)}
}

func review(login, state, sha string) map[string]any {
	return map[string]any{"user": map[string]string{"login": login}, "state": state, "commit_id": sha}
}

func workflowRun(id int, conclusion any) map[string]any {
	return map[string]any{"id": id, "conclusion": conclusion}
}

// judge runs the check's own script and returns what it printed, whether it passed and the reads
// it made.
func (p ownerPathsPull) judge(t *testing.T) (out string, passed bool, calls []string) {
	t.Helper()
	requireJQ(t)
	dir := t.TempDir()
	write := func(name string, v any) {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, filepath.Join(dir, name), string(b))
	}
	author := cmp.Or(p.author, "wingman[bot]")
	fork := map[string]any{"merge_base_commit": map[string]string{"sha": mainFork}}
	if p.unforked {
		fork = map[string]any{}
	}
	write("compare.json", fork)
	write("old.json", map[string]any{"truncated": false, "tree": append([]map[string]string{}, p.old...)})
	write("new.json", map[string]any{"truncated": p.cut, "tree": append([]map[string]string{}, p.new...)})
	write("runs.json", map[string]any{"workflow_runs": append([]map[string]any{}, p.runs...)})
	write("reviews.json", append([]map[string]any{}, p.reviews...))
	// The files GitHub lists for the pull request itself, which name nothing under .github/.
	write("files.json", []map[string]string{{"filename": "a.go"}})
	write("pull.json", map[string]any{
		"base": map[string]string{"ref": cmp.Or(p.base, "main")},
		"user": map[string]string{"login": author}, "changed_files": 1,
	})
	for read, times := range p.broken {
		writeTestFile(t, filepath.Join(dir, read+".broken"), strings.Repeat("x\n", times))
	}
	bin := filepath.Join(dir, "bin")
	writeTestFile(t, filepath.Join(bin, "gh"), fakeOwnerPathsGH)
	writeTestFile(t, filepath.Join(bin, "sleep"), "#!/usr/bin/env bash\n")
	for _, name := range []string{"gh", "sleep"} {
		if err := os.Chmod(filepath.Join(bin, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	before := ""
	if p.action == "synchronize" {
		before = olderHead
	}
	script := stepScript(t, "owner-paths.yml", "owner-paths", "      - name: Require the owner's approval")
	out, err := runIn(t, dir, script, bin, "FAKE="+dir, "REPO=repos/octo/app", "PR=7", "HEAD_SHA="+ownerPathsHead, "BEFORE_SHA="+before,
		"ACTION="+cmp.Or(p.action, "opened"), "OWNER=octo", "SENDER="+cmp.Or(p.sender, author))
	return out, err == nil, strings.Fields(stepOutput(t, filepath.Join(dir, "calls")))
}

func TestOwnerPathsPassesOnlyWhatTheOwnerApprovedUnderGitHubDir(t *testing.T) {
	was, is := dir("a"), dir("b")
	const (
		approve  = "octo must approve its newest commit, 111111111111."
		press    = "press Re-run jobs, then Re-run failed jobs"
		untouch  = "nothing under .github/ changes"
		approved = "octo approved " + ownerPathsHead
		owns     = "octo opened this pull request and made its last change"
		unread   = "This check has not passed on 222222222222, the commit before your push."
	)
	reviewed := func(reviews ...map[string]any) ownerPathsPull {
		return ownerPathsPull{old: was, new: is, reviews: reviews}
	}
	pushed := func(runs ...map[string]any) ownerPathsPull {
		return ownerPathsPull{old: was, new: is, author: "octo", action: "synchronize", runs: runs}
	}
	ok := review("octo", "APPROVED", ownerPathsHead)
	for name, tt := range map[string]struct {
		pull ownerPathsPull
		pass bool
		want string
	}{
		"an ordinary change":           {ownerPathsPull{old: was, new: append(dir("a")[:1], entry("cmd", "040000", "new"))}, true, untouch},
		"no .github at all":            {ownerPathsPull{}, true, untouch},
		"a name that only starts so":   {ownerPathsPull{old: was, new: append(dir("a"), entry(".github-old", "040000", "x"), entry(".githubx", "100644", "y"))}, true, untouch},
		"a file under it changed":      {reviewed(), false, approve},
		"the folder added":             {ownerPathsPull{new: is}, false, approve},
		"the folder deleted":           {ownerPathsPull{old: was}, false, approve},
		"another letter case added":    {ownerPathsPull{old: was, new: append(dir("a"), entry(".GitHub", "040000", "x"))}, false, approve},
		"renamed to another case":      {ownerPathsPull{old: was, new: []map[string]string{entry(".GitHub", "040000", "a")}}, false, approve},
		"the same bytes, a new mode":   {ownerPathsPull{old: was, new: []map[string]string{entry(".github", "120000", "a")}}, false, approve},
		"a tree GitHub cut":            {ownerPathsPull{old: was, new: was, cut: true}, false, "could not read .github/"},
		"no commit in common":          {ownerPathsPull{old: was, new: was, unforked: true}, false, "could not find where this branch left main"},
		"into another branch":          {ownerPathsPull{old: was, new: was, base: "wingman/x"}, false, "only a pull request into main"},
		"the pull request fails":       {ownerPathsPull{old: was, new: was, broken: map[string]int{"pull": 3}}, false, "could not read this pull request"},
		"the comparison fails":         {ownerPathsPull{old: was, new: was, broken: map[string]int{"compare": 3}}, false, "could not find where this branch left main"},
		"main's tree fails":            {ownerPathsPull{old: was, new: was, broken: map[string]int{"old": 3}}, false, "could not read .github/"},
		"the head's tree fails":        {ownerPathsPull{old: was, new: was, broken: map[string]int{"new": 3}}, false, "could not read .github/"},
		"every read fails twice first": {ownerPathsPull{old: was, new: is, reviews: []map[string]any{ok}, broken: map[string]int{"pull": 2, "compare": 2, "old": 2, "new": 2, "reviews": 2}}, true, approved},

		"approved":                            {reviewed(ok), true, approved},
		"approved, then commented":            {reviewed(ok, review("octo", "COMMENTED", ownerPathsHead)), true, approved},
		"approved after asking for changes":   {reviewed(review("octo", "CHANGES_REQUESTED", olderHead), ok), true, approved},
		"approved at an older head":           {reviewed(review("octo", "APPROVED", olderHead)), false, press},
		"the approval was dismissed":          {reviewed(review("octo", "DISMISSED", ownerPathsHead)), false, press},
		"approved twice, the later dismissed": {reviewed(ok, review("octo", "DISMISSED", ownerPathsHead)), false, press},
		"changes requested after approving":   {reviewed(ok, review("octo", "CHANGES_REQUESTED", ownerPathsHead)), false, press},
		"approved by someone else":            {reviewed(review("other", "APPROVED", ownerPathsHead)), false, press},
		"a deleted account's review":          {reviewed(map[string]any{"user": nil, "state": "APPROVED", "commit_id": ownerPathsHead}), false, press},
		"the reviews fail":                    {ownerPathsPull{old: was, new: is, reviews: []map[string]any{ok}, broken: map[string]int{"reviews": 3}}, false, "could not list the reviews"},
		"the owner pushed to a bot's":         {ownerPathsPull{old: was, new: is, sender: "octo", action: "synchronize", runs: []map[string]any{workflowRun(1, "success")}}, false, approve},

		"the owner's own, opened":            {ownerPathsPull{old: was, new: is, author: "octo"}, true, owns},
		"the owner's own, reopened":          {ownerPathsPull{old: was, new: is, author: "octo", action: "reopened"}, true, owns},
		"a bot reopened the owner's":         {ownerPathsPull{old: was, new: is, author: "octo", action: "reopened", sender: "wingman[bot]"}, false, "wingman[bot] made the last change to your pull request"},
		"a bot pushed to the owner's":        {ownerPathsPull{old: was, new: is, author: "octo", action: "synchronize", sender: "wingman[bot]", runs: []map[string]any{workflowRun(1, "success")}}, false, "wingman[bot] made the last change to your pull request"},
		"a bot pushed, nothing under it":     {ownerPathsPull{old: was, new: was, author: "octo", action: "synchronize", sender: "wingman[bot]"}, true, untouch},
		"the owner pushed on a passed head":  {pushed(workflowRun(1, "success")), true, owns},
		"the owner pushed on a bot's commit": {pushed(workflowRun(1, "failure")), false, unread},
		"on one passed after a reopen":       {pushed(workflowRun(2, "success"), workflowRun(1, "failure")), true, owns},
		"on one that failed later":           {pushed(workflowRun(1, "success"), workflowRun(2, "failure")), false, unread},
		"on one still running":               {pushed(workflowRun(1, "success"), workflowRun(2, nil)), false, unread},
		"on one with no run":                 {pushed(), false, unread},
		"that run cannot be read":            {ownerPathsPull{old: was, new: is, author: "octo", action: "synchronize", runs: []map[string]any{workflowRun(1, "success")}, broken: map[string]int{"runs": 3}}, false, "could not read this check's run"},
	} {
		t.Run(name, func(t *testing.T) {
			out, passed, _ := tt.pull.judge(t)
			if passed != tt.pass || !strings.Contains(out, tt.want) {
				t.Fatalf("passed = %v, want %v with %q:\n%s", passed, tt.pass, tt.want, out)
			}
			if !passed && !strings.Contains("\n"+out, "\n::error title=owner-paths::") {
				t.Fatalf("the failure is not an annotation:\n%s", out)
			}
		})
	}
}

// GitHub lists a pull request's files against the base it has at that moment, which a bot can
// change, so the two trees decide even where that list names nothing under .github/.
func TestOwnerPathsReadsTheTreesAndNeverThePullRequestsFiles(t *testing.T) {
	out, passed, calls := ownerPathsPull{old: dir("a"), new: dir("b")}.judge(t)
	if got := strings.Join(calls, " "); passed || got != "pull compare old new reviews" {
		t.Fatalf("passed = %v, reads = %q, want it held on the trees:\n%s", passed, got, out)
	}
	_, passed, calls = ownerPathsPull{old: dir("a"), new: dir("a")}.judge(t)
	if got := strings.Join(calls, " "); !passed || got != "pull compare old new" {
		t.Fatalf("passed = %v, reads = %q, want no more for an ordinary change", passed, got)
	}
}

// The job has no condition, since GitHub counts a skipped required check as passed, and its name
// is the one main's rules require and the dispatcher leaves out of a commit's result.
func TestOwnerPathsWorkflowRunsMainsCopyWithAReadOnlyToken(t *testing.T) {
	head, jobs := workflowParts(t, "owner-paths.yml", readRepoFile(t, ".github", "workflows", "owner-paths.yml"))
	if want := "name: owner-paths\non:\n  pull_request_target:\n    types: [opened, synchronize, reopened]\n  workflow_call:\npermissions: {}\n" +
		"concurrency:\n  group: owner-paths-${{ github.event.pull_request.number }}\n  cancel-in-progress: false"; strings.TrimSpace(head) != want {
		t.Errorf("owner-paths.yml begins with\n%s\nwant\n%s", head, want)
	}
	if want := "  owner-paths:\n    runs-on: ubuntu-latest\n    timeout-minutes: 5\n    permissions:\n      actions: read\n      contents: read\n      pull-requests: read\n    steps:\n      - name: "; !strings.HasPrefix(jobs, want) {
		t.Errorf("owner-paths.yml's job is\n%s\nwant it to begin with\n%s", jobs, want)
	}
	for _, want := range []string{
		"GH_TOKEN: ${{ github.token }}\n",
		"REPO: repos/${{ github.repository }}\n",
		"PR: ${{ github.event.pull_request.number }}\n",
		"ACTION: ${{ github.event.action }}\n",
		"BEFORE_SHA: ${{ github.event.before }}\n",
		"HEAD_SHA: ${{ github.event.pull_request.head.sha }}\n",
		"OWNER: ${{ github.repository_owner }}\n",
		"SENDER: ${{ github.event.sender.login }}\n",
	} {
		if !strings.Contains(jobs, want) {
			t.Errorf("owner-paths.yml lacks %q", want)
		}
	}
	if strings.Count(jobs, "      - ") != 1 || strings.Contains(jobs, "secrets.") || strings.Contains(jobs, "uses:") {
		t.Error("owner-paths.yml does more than its one step")
	}
}
