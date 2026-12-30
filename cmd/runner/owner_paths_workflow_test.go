package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	ownerPathsHead = "1111111111111111111111111111111111111111"
	olderHead      = "2222222222222222222222222222222222222222"
)

// fakeOwnerPathsGH answers the three reads the check makes, each from its file, through the
// real jq, and refuses any other call. A read listed in broken fails that many times first.
const fakeOwnerPathsGH = `#!/usr/bin/env bash
[[ "$1" == api ]] || { echo "unexpected gh $*" >&2; exit 64; }
shift
paginate=false
[[ "$1" == --paginate ]] && { paginate=true; shift; }
[[ "$2" == --jq && $# == 3 ]] || { echo "unexpected gh api $*" >&2; exit 64; }
case "$paginate $1" in
  "true repos/octo/app/pulls/7/files?per_page=100") read=files ;;
  "false repos/octo/app/pulls/7") read=pull ;;
  "true repos/octo/app/pulls/7/reviews?per_page=100") read=reviews ;;
  *) echo "unexpected gh api $*" >&2; exit 64 ;;
esac
echo "$read" >> "$FAKE/calls"
if [[ -s "$FAKE/$read.broken" ]]; then
  # A listing can fail after its first page was printed.
  jq -c "$3" "$FAKE/$read.json"
  sed -i 1d "$FAKE/$read.broken"
  echo "HTTP 502" >&2
  exit 1
fi
jq -c "$3" "$FAKE/$read.json"
`

// ownerPathsPull is a pull request as GitHub answers for it. The zero one is a bot's, into
// main, at the event's head.
type ownerPathsPull struct {
	files   []map[string]string
	changed int
	author  string
	sender  string
	base    string
	head    string
	reviews []map[string]any
	broken  map[string]int
}

func file(name string) map[string]string { return map[string]string{"filename": name} }

func review(login, state, sha string) map[string]any {
	return map[string]any{"user": map[string]string{"login": login}, "state": state, "commit_id": sha}
}

// judge runs the check's own script and returns what it printed, whether it passed and the reads
// it made.
func (p ownerPathsPull) judge(t *testing.T) (out string, passed bool, calls []string) {
	t.Helper()
	requireJQ(t)
	dir := t.TempDir()
	or := func(v, fallback string) string {
		if v == "" {
			return fallback
		}
		return v
	}
	if p.changed == 0 {
		p.changed = len(p.files)
	}
	write := func(name string, v any) {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, filepath.Join(dir, name), string(b))
	}
	write("files.json", p.files)
	write("reviews.json", append([]map[string]any{}, p.reviews...))
	write("pull.json", map[string]any{
		"base": map[string]string{"ref": or(p.base, "main")}, "head": map[string]string{"sha": or(p.head, ownerPathsHead)},
		"user": map[string]string{"login": or(p.author, "wingman[bot]")}, "changed_files": p.changed,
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
	script := stepScript(t, "owner-paths.yml", "owner-paths", "      - name: Require the owner's approval")
	out, err := runIn(t, dir, script, bin, "FAKE="+dir, "PULL=repos/octo/app/pulls/7", "HEAD_SHA="+ownerPathsHead,
		"OWNER=octo", "SENDER="+or(p.sender, or(p.author, "wingman[bot]")))
	return out, err == nil, strings.Fields(stepOutput(t, filepath.Join(dir, "calls")))
}

func TestOwnerPathsPassesOnlyWhatTheOwnerApprovedUnderGitHubDir(t *testing.T) {
	ci := []map[string]string{file("a.go"), file(".github/workflows/ci.yml")}
	many := make([]map[string]string, 3000)
	for i := range many {
		many[i] = file(fmt.Sprintf("f%d", i))
	}
	const (
		approve  = "octo must approve its newest commit, 111111111111."
		press    = "press Re-run jobs, then Re-run failed jobs"
		untouch  = "nothing under .github/ changes"
		approved = "octo approved " + ownerPathsHead
	)
	for name, tt := range map[string]struct {
		pull ownerPathsPull
		pass bool
		want string
	}{
		"an ordinary change":           {ownerPathsPull{files: []map[string]string{file("a.go"), file("docs/.github/x")}}, true, untouch},
		"a name that only starts so":   {ownerPathsPull{files: []map[string]string{file(".github-old/x"), file(".githubx")}}, true, untouch},
		"a file added":                 {ownerPathsPull{files: []map[string]string{{"filename": ".github/workflows/new.yml", "status": "added"}}}, false, approve},
		"a file edited":                {ownerPathsPull{files: ci}, false, approve},
		"a file deleted":               {ownerPathsPull{files: []map[string]string{{"filename": ".github/CODEOWNERS", "status": "removed"}}}, false, approve},
		"a file renamed in":            {ownerPathsPull{files: []map[string]string{{"filename": ".github/x.yml", "previous_filename": "x.yml", "status": "renamed"}}}, false, approve},
		"a file renamed out":           {ownerPathsPull{files: []map[string]string{{"filename": "x.yml", "previous_filename": ".github/x.yml", "status": "renamed"}}}, false, approve},
		"another letter case":          {ownerPathsPull{files: []map[string]string{file(".GitHub/workflows/ci.yml")}}, false, approve},
		"the folder itself, a symlink": {ownerPathsPull{files: []map[string]string{file(".github")}}, false, approve},

		"approved":                            {ownerPathsPull{files: ci, reviews: []map[string]any{review("octo", "APPROVED", ownerPathsHead)}}, true, approved},
		"approved, then commented":            {ownerPathsPull{files: ci, reviews: []map[string]any{review("octo", "APPROVED", ownerPathsHead), review("octo", "COMMENTED", ownerPathsHead)}}, true, approved},
		"approved after asking for changes":   {ownerPathsPull{files: ci, reviews: []map[string]any{review("octo", "CHANGES_REQUESTED", olderHead), review("octo", "APPROVED", ownerPathsHead)}}, true, approved},
		"approved at an older head":           {ownerPathsPull{files: ci, reviews: []map[string]any{review("octo", "APPROVED", olderHead)}}, false, press},
		"the approval was dismissed":          {ownerPathsPull{files: ci, reviews: []map[string]any{review("octo", "DISMISSED", ownerPathsHead)}}, false, press},
		"approved twice, the later dismissed": {ownerPathsPull{files: ci, reviews: []map[string]any{review("octo", "APPROVED", ownerPathsHead), review("octo", "DISMISSED", ownerPathsHead)}}, false, press},
		"changes requested after approving":   {ownerPathsPull{files: ci, reviews: []map[string]any{review("octo", "APPROVED", ownerPathsHead), review("octo", "CHANGES_REQUESTED", ownerPathsHead)}}, false, press},
		"approved by someone else":            {ownerPathsPull{files: ci, reviews: []map[string]any{review("other", "APPROVED", ownerPathsHead)}}, false, press},
		"a deleted account's review":          {ownerPathsPull{files: ci, reviews: []map[string]any{{"user": nil, "state": "APPROVED", "commit_id": ownerPathsHead}}}, false, press},
		"the owner pushed to a bot's":         {ownerPathsPull{files: ci, sender: "octo"}, false, approve},
		"the owner's own":                     {ownerPathsPull{files: ci, author: "octo"}, true, "octo opened this pull request and made its last change"},
		"a bot pushed to the owner's":         {ownerPathsPull{files: ci, author: "octo", sender: "wingman[bot]"}, false, "wingman[bot] pushed to your pull request"},
		"a bot pushed, nothing under it":      {ownerPathsPull{files: []map[string]string{file("a.go")}, author: "octo", sender: "wingman[bot]"}, true, untouch},
		"into another branch":                 {ownerPathsPull{files: []map[string]string{file("a.go")}, base: "wingman/x"}, false, "only a pull request into main"},
		"the head moved":                      {ownerPathsPull{files: []map[string]string{file("a.go")}, head: olderHead}, false, "This run is for an older commit."},
		"the head moved, the owner's own":     {ownerPathsPull{files: ci, author: "octo", head: olderHead}, false, "This run is for an older commit."},
		"a list GitHub cut":                   {ownerPathsPull{files: many, changed: 3001}, false, "GitHub listed 3000 of the 3001 files"},
		"as long a list as GitHub gives":      {ownerPathsPull{files: many}, true, untouch},
		"a file listed twice hides one":       {ownerPathsPull{files: []map[string]string{file("a.go"), file("a.go")}}, false, "GitHub listed 1 of the 2 files"},
		"no files":                            {ownerPathsPull{files: []map[string]string{}}, false, "GitHub listed 0 of the 0 files"},
		"the file list fails":                 {ownerPathsPull{files: []map[string]string{file("a.go")}, broken: map[string]int{"files": 3}}, false, "could not list the files"},
		"the pull request fails":              {ownerPathsPull{files: []map[string]string{file("a.go")}, broken: map[string]int{"pull": 3}}, false, "could not read this pull request"},
		"the reviews fail":                    {ownerPathsPull{files: ci, reviews: []map[string]any{review("octo", "APPROVED", ownerPathsHead)}, broken: map[string]int{"reviews": 3}}, false, "could not list the reviews"},
		"each read fails twice, then answers": {ownerPathsPull{files: ci, reviews: []map[string]any{review("octo", "APPROVED", ownerPathsHead)}, broken: map[string]int{"files": 2, "pull": 2, "reviews": 2}}, true, approved},
	} {
		t.Run(name, func(t *testing.T) {
			out, passed, _ := tt.pull.judge(t)
			if passed != tt.pass || !strings.Contains(out, tt.want) {
				t.Fatalf("passed = %v, want %v with %q:\n%s", passed, tt.pass, tt.want, out)
			}
			if !passed && !strings.Contains(out, "\n::error title=owner-paths::") && !strings.HasPrefix(out, "::error title=owner-paths::") {
				t.Fatalf("the failure is not an annotation:\n%s", out)
			}
		})
	}
}

// Most pull requests change nothing there, so they cost two reads and no wait.
func TestOwnerPathsReadsNoReviewsForAnOrdinaryChange(t *testing.T) {
	_, _, calls := ownerPathsPull{files: []map[string]string{file("a.go")}}.judge(t)
	if got := strings.Join(calls, " "); got != "files pull" {
		t.Fatalf("reads = %q, want the files, then the pull request", got)
	}
}

// The runner reads a line that begins with "::" as a command, and a branch chooses its file names.
func TestOwnerPathsPrintsAFileNameOnlyQuoted(t *testing.T) {
	out, _, _ := ownerPathsPull{files: []map[string]string{file(".github/x\n::stop-commands::y")}}.judge(t)
	if strings.Contains(out, "\n::stop-commands") || !strings.Contains(out, `".github/x\n::stop-commands::y"`) {
		t.Fatalf("a file name starts a line:\n%s", out)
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
	if want := "  owner-paths:\n    runs-on: ubuntu-latest\n    timeout-minutes: 5\n    permissions:\n      pull-requests: read\n    steps:\n      - name: "; !strings.HasPrefix(jobs, want) {
		t.Errorf("owner-paths.yml's job is\n%s\nwant it to begin with\n%s", jobs, want)
	}
	for _, want := range []string{
		"GH_TOKEN: ${{ github.token }}\n",
		"PULL: repos/${{ github.repository }}/pulls/${{ github.event.pull_request.number }}\n",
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
