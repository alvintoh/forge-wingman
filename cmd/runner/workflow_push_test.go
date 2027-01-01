package main

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/alvintoh/forge-wingman/internal/runner"
)

const (
	listedBranch = "wingman/x-1-1"
	listedOrigin = "git init -q --bare -b main origin && git init -q -b main work && cd work && mkdir -p .github/workflows .wingman\n" +
		"echo 'on: push' > .github/workflows/ci.yml && echo 'on: issues' > .github/workflows/notes.yml && echo base > a\n" +
		`echo '{"gates":[{"name":"ok","argv":["true"]}],"held_workflows":[".github/workflows/ci.yml"]}' > .wingman/checks.json` + "\n" +
		"git add . && git commit -qm base && git checkout -q -b " + listedBranch + "\n"
)

func TestWorkflowPushReportsWhatThePushNeeds(t *testing.T) {
	for name, tt := range map[string]struct{ edit, want string }{
		"no workflow edit": {"echo more >> a", "needed=false\n"},
		"an allowed edit":  {"echo more >> .github/workflows/notes.yml", "needed=true\n"},
		"a held edit":      {"echo more >> .github/workflows/ci.yml", "stop_detail=the run's commits change [\".github/workflows/ci.yml\"]\nstop_reason=workflow-change\n"},
		"an unusable list": {"git checkout -q main && echo '{' > .wingman/checks.json && git commit -qam y && git checkout -q -",
			"stop_detail=checks-config-invalid: invalid JSON: unexpected EOF\nstop_reason=checks-config-invalid\n"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			mustRun(t, dir, listedOrigin+tt.edit+"\ngit commit -q --allow-empty -am x")
			t.Chdir(filepath.Join(dir, "work"))
			output := filepath.Join(dir, "output")
			err := run(context.Background(), quietLogger(), []string{"workflow-push", "-base", mustRun(t, ".", "git rev-parse main"), "-head", mustRun(t, ".", "git rev-parse HEAD")},
				outputOnly(output))
			if stopped := strings.Contains(tt.want, "stop_reason"); (err != nil) != stopped {
				t.Fatalf("err = %v, want one: %v", err, stopped)
			}
			lines := strings.SplitAfter(stepOutput(t, output), "\n")
			slices.Sort(lines)
			if got := strings.Join(lines, ""); got != tt.want {
				t.Fatalf("outputs = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestWorkflowPushRefusesAnIncompleteInvocation(t *testing.T) {
	full := []string{"-base", "b", "-head", "x"}
	for name, tt := range map[string]struct {
		output string
		args   []string
	}{"no base": {"o", full[2:]}, "no head": {"o", full[:2]}, "no GITHUB_OUTPUT": {"", full}} {
		if err := workflowPush(context.Background(), quietLogger(), env{output: tt.output}, tt.args); err == nil || !strings.Contains(err.Error(), "workflow-push needs") {
			t.Errorf("%s: err = %v, want it refused", name, err)
		}
	}
}

// Every step between the rebase and the push is skipped for a branch with no
// workflow edit, and the token is minted only once the runner allows the edit.
func TestRunWorkflowMintsTheWorkflowsTokenOnlyAfterTheCheckAllowsIt(t *testing.T) {
	job := workflowJob(t, "run.yml", "pr")
	prev := 0
	for _, tt := range []struct{ marker, want string }{
		{"      - id: rebase\n", `"${main}..${head}" -- .github/workflows`},
		{"      # As above, for a branch that had no screenshots.\n", "- if: steps.rebase.outputs.workflows == 'true' && needs.shots.outputs.captured != 'true'\n"},
		{"      - id: workflows\n", "        if: steps.rebase.outputs.workflows == 'true'\n        env:\n          MAIN: ${{ steps.rebase.outputs.main }}\n          HEAD: ${{ steps.rebase.outputs.head }}\n" +
			`        run: '"$RUNNER_TEMP/runner" workflow-push -base "$MAIN" -head "$HEAD"'`},
		{"      - id: workflows-token\n", "        if: steps.workflows.outputs.needed == 'true'\n        continue-on-error: true\n"},
		{"      - id: push\n", "          HEAD: ${{ steps.rebase.outputs.head }}\n          WORKFLOWS: ${{ steps.workflows.outputs.needed }}\n          TOKEN: ${{ steps.workflows-token.outputs.token }}\n"},
	} {
		at := strings.Index(job, tt.marker)
		if at < prev {
			t.Fatalf("%q is at %d, want it after %d", tt.marker, at, prev)
		}
		prev = at
		if !strings.Contains(stepText(t, job, tt.marker), tt.want) {
			t.Errorf("the step at %q lacks %q", tt.marker, tt.want)
		}
	}
	if n := strings.Count(job, "steps.workflows-token"); n != 1 {
		t.Errorf("the workflows token is read %d times, want the push step's one", n)
	}
	first, second := stepText(t, job, "      - id: app-token\n"), stepText(t, job, "      - id: workflows-token\n")
	for _, same := range []string{"uses: ", "client-id: ", "private-key: "} {
		_, a, _ := strings.Cut(first, same)
		_, b, _ := strings.Cut(second, same)
		a, _, _ = strings.Cut(a, "\n")
		b, _, _ = strings.Cut(b, "\n")
		if a == "" || a != b {
			t.Errorf("%q is %q on the workflows token, want %q", same, b, a)
		}
	}
}

// The push step sends the workflows token in place of the checkout's own, and
// without that token pushes nothing and names the stop.
func TestRunWorkflowPushesAWorkflowEditWithItsOwnToken(t *testing.T) {
	script := stepScript(t, "run.yml", "pr", "      - id: push\n")
	for name, tt := range map[string]struct {
		needed, token string
		pushes        bool
		want          string
	}{
		"the workflows token": {"true", originToken, true, "head_sha=HEAD\n"},
		"no token minted":     {"true", "", false, "stop_reason=workflow-push-refused\nstop_detail=the App gave no token with the Workflows permission"},
		"not needed":          {"", originToken, false, ""},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			url := privateOrigin(t, dir)
			output := filepath.Join(dir, "output")
			mustRun(t, dir, listedOrigin+"git -C ../origin config http.receivepack true && git remote add origin "+url+"/origin\n"+
				`git config "http.`+url+`/.extraheader" "AUTHORIZATION: basic $(printf x-access-token:ordinary | base64)"`)
			head := mustRun(t, filepath.Join(dir, "work"), "git rev-parse HEAD && git commit -q --allow-empty -m later && git tag "+listedBranch)
			out, err := runIn(t, filepath.Join(dir, "work"), script, "", handoffEnv("BRANCH="+listedBranch, "HEAD="+head, "WORKFLOWS="+tt.needed, "TOKEN="+tt.token,
				"GITHUB_SERVER_URL="+url, "RUNNER_TEMP="+dir, "GITHUB_OUTPUT="+output)...)
			if (err == nil) != tt.pushes {
				t.Fatalf("push = %v, want it to pass: %v\n%s", err, tt.pushes, out)
			}
			if got := mustRun(t, filepath.Join(dir, "origin"), "git for-each-ref"); strings.Contains(got, head+" commit\trefs/heads/"+listedBranch) != tt.pushes {
				t.Errorf("origin's branches = %q, want the branch there: %v", got, tt.pushes)
			}
			if got := strings.ReplaceAll(stepOutput(t, output), head, "HEAD"); !strings.HasPrefix(got, tt.want) || tt.want == "" && got != "" {
				t.Errorf("outputs = %q, want %q", got, tt.want)
			}
		})
	}
}

// The rebase step marks a branch that edits a workflow, and takes no repair that
// edits one in a way git's own merge does not.
func TestRunWorkflowRebaseStepReadsWorkflowEdits(t *testing.T) {
	script := stepScript(t, "run.yml", "pr", "      - id: rebase\n")
	const (
		notes    = ".github/workflows/notes.yml"
		commits  = "main=MAIN\nhead=HEAD\n"
		repaired = "rebase_repair=resolved\nrepair_base=MAIN\n" + commits
		rejected = "rebase_repair=rejected\nstop_reason=rebase-conflict\n"
	)
	for name, tt := range map[string]struct{ built, main, repair, want string }{
		"no workflow edit":               {"", "echo moved > b", "", "rebase_repair=\nrepair_base=\n" + commits},
		"a workflow edit":                {"echo x >> " + notes, "echo moved > b", "", "rebase_repair=\nrepair_base=\n" + commits + "workflows=true\n"},
		"a repair that leaves it":        {"echo x >> " + notes, "echo moved > a", "echo both > a && echo x >> " + notes, repaired + "workflows=true\n"},
		"a repair that alters it":        {"echo x >> " + notes, "echo moved > a", "echo both > a && echo y >> " + notes, rejected},
		"a repair that drops it":         {"echo x >> " + notes, "echo moved > a", "echo both > a", rejected},
		"a repair of a changed workflow": {"echo x >> " + notes, "echo moved > a && echo y > " + notes, "echo both > a && echo x > " + notes, rejected},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			output := filepath.Join(dir, "output")
			setup := listedOrigin + "git remote add origin ../origin && git push -q origin main && git clone -q ../origin ../job\n" +
				"echo built > a\n" + tt.built + "\ngit commit -qam built && git bundle create -q ../wingman.bundle main.." + listedBranch + "\n" +
				"git checkout -q main\n" + tt.main + "\ngit add . && git commit -qm moved && git push -q origin main\n"
			conflict := ""
			if tt.repair != "" {
				conflict = "true"
				setup += "git checkout -q -B " + listedBranch + " main\n" + tt.repair + "\ngit commit -qam repaired\n" +
					"mkdir ../rebase-repair && git bundle create -q ../rebase-repair/rebase-repair.bundle main.." + listedBranch + "\n"
			}
			mustRun(t, dir, setup)
			out, err := runIn(t, filepath.Join(dir, "job"), script, "", handoffEnv("BRANCH="+listedBranch, "SEGMENT=x", "CONFLICT="+conflict,
				"GITHUB_RUN_ID=1", "RUNNER_TEMP="+dir, "GITHUB_OUTPUT="+output)...)
			if err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			main := mustRun(t, filepath.Join(dir, "work"), "git rev-parse main")
			head := mustRun(t, filepath.Join(dir, "job"), "git rev-parse refs/heads/"+listedBranch)
			if got := strings.NewReplacer(main, "MAIN", head, "HEAD").Replace(stepOutput(t, output)); got != tt.want {
				t.Errorf("outputs = %q, want %q: %s", got, tt.want, out)
			}
		})
	}
}

// A ref beside the branch in either bundle is refused, and a tag the checkout
// already holds changes neither the commits judged nor the ones named for the push.
func TestRunWorkflowRebaseStepTakesNoRefButTheBranch(t *testing.T) {
	script := stepScript(t, "run.yml", "pr", "      - id: rebase\n")
	const clean = "$(git commit-tree -p main -m clean 'main^{tree}')"
	refs := map[string]string{
		"a tag named as the branch": "git tag " + listedBranch + " " + clean + " && extra=refs/tags/" + listedBranch + "\n",
		"a tag named origin/main":   "git tag origin/main refs/heads/" + listedBranch + " && extra=refs/tags/origin/main\n",
		"another branch":            "git branch other " + clean + " && extra=refs/heads/other\n",
	}
	for name, ref := range refs {
		for _, where := range []string{"built", "repaired", "checkout"} {
			t.Run(name+"/"+where, func(t *testing.T) {
				dir := t.TempDir()
				output := filepath.Join(dir, "output")
				bundle := func(in, file string) string {
					add := "extra=\n"
					if in == where {
						add = ref
					}
					return add + "git bundle create -q " + file + " refs/heads/main..refs/heads/" + listedBranch + " $extra\n"
				}
				moved, conflict := "b", ""
				repaired := ""
				if where == "repaired" {
					moved, conflict = "a", "true"
					repaired = "git checkout -q -B " + listedBranch + " main && echo both > a && echo x >> .github/workflows/ci.yml && git commit -qam repaired && mkdir ../rebase-repair\n" +
						bundle("repaired", "../rebase-repair/rebase-repair.bundle")
				}
				mustRun(t, dir, listedOrigin+"git remote add origin ../origin && git push -q origin main && git clone -q ../origin ../job\n"+
					"echo built > a && echo x >> .github/workflows/ci.yml && git commit -qam built\n"+bundle("built", "../wingman.bundle")+
					"git checkout -q main && echo moved > "+moved+" && git add . && git commit -qm moved && git push -q origin main\n"+repaired)
				if where == "checkout" {
					mustRun(t, filepath.Join(dir, "job"), "git fetch -q --no-tags ../work refs/heads/"+listedBranch+" && git branch tmp FETCH_HEAD\n"+
						strings.ReplaceAll(ref, "refs/heads/"+listedBranch, "tmp")+"git branch -qD tmp")
				}
				out, err := runIn(t, filepath.Join(dir, "job"), script, "", handoffEnv("BRANCH="+listedBranch, "SEGMENT=x", "CONFLICT="+conflict,
					"GITHUB_RUN_ID=1", "RUNNER_TEMP="+dir, "GITHUB_OUTPUT="+output)...)
				if where == "built" {
					if got := stepOutput(t, output); err == nil || got != "" || !strings.Contains(out, "does not list the branch alone") {
						t.Fatalf("err = %v, outputs = %q, want the bundle refused: %s", err, got, out)
					}
					return
				}
				if err != nil {
					t.Fatalf("%v: %s", err, out)
				}
				want := "rebase_repair=rejected\nstop_reason=rebase-conflict\n"
				if where == "checkout" {
					main := mustRun(t, filepath.Join(dir, "work"), "git rev-parse refs/heads/main")
					head := mustRun(t, filepath.Join(dir, "job"), "git rev-parse refs/heads/"+listedBranch)
					if parent := mustRun(t, filepath.Join(dir, "job"), "git rev-parse "+head+"~1 && git show "+head+":a"); parent != main+"\nbuilt" {
						t.Errorf("the branch holds %q, want the built commit on main %s", parent, main)
					}
					want = "rebase_repair=\nrepair_base=\nmain=" + main + "\nhead=" + head + "\nworkflows=true\n"
				}
				if got := stepOutput(t, output); got != want {
					t.Errorf("outputs = %q, want %q: %s", got, want, out)
				}
			})
		}
	}
}

func TestEveryWorkflowFetchesABundleWithoutItsTags(t *testing.T) {
	fetches := regexp.MustCompile(`(?m)^.*\bfetch .*(bundle|repaired)".*$`)
	found := 0
	for _, name := range []string{"check.yml", "run.yml"} {
		yml, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", name))
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range fetches.FindAllString(string(yml), -1) {
			found++
			if !strings.Contains(line, " --no-tags ") {
				t.Errorf("%s fetches the bundle's tags: %s", name, strings.TrimSpace(line))
			}
		}
	}
	if found != 7 {
		t.Errorf("found %d bundle fetches, want 7", found)
	}
}

func TestPRBodyNamesTheWorkflowEditsTheBranchKeeps(t *testing.T) {
	cfg := &runner.ChecksConfig{HeldWorkflows: []string{".github/workflows/ci.yml"}}
	check := prCheck{KeptWorkflows: cfg.KeptWorkflowsNote([]string{".github/workflows/notes.yml"}, mergeChecks(cfg))}
	_, body, err := renderPR(prTemplate(t), prRecord, runner.Summary{Outcome: runner.OutcomeBuilt}, "", "https://example.test/run", "", check)
	if err != nil {
		t.Fatal(err)
	}
	want := "\n**Workflow edits kept:** this branch changes a file under `.github/`: `.github/workflows/notes.yml`. `go` and `web` run `main`'s own `.github/workflows/ci.yml`, so a pass says nothing about this edit. The edit has not been run: read it before you merge.\n"
	if !strings.Contains(body, want) {
		t.Fatalf("body lacks %q:\n%s", want, body)
	}
	meta, err := os.ReadFile("pr_meta.go")
	if err != nil || !strings.Contains(string(meta), "checks.KeptWorkflowsNote(changed, mergeChecks(checks))") {
		t.Fatalf("pr-meta does not build the note from the branch's write set: %v", err)
	}
}
