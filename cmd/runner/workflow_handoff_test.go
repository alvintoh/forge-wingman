package main

import (
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const originToken = "ghs_test"

// handoffEnv is the environment the hand-off scripts run in: a git with an identity and no
// configuration or credential of this machine's.
func handoffEnv(extra ...string) []string {
	return append([]string{"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=", "no_proxy=*",
		"GIT_AUTHOR_NAME=x", "GIT_AUTHOR_EMAIL=x@example.com", "GIT_COMMITTER_NAME=x", "GIT_COMMITTER_EMAIL=x@example.com"}, extra...)
}

func mustRun(t *testing.T, dir, script string, env ...string) string {
	t.Helper()
	out, err := runIn(t, dir, script, "", handoffEnv(env...)...)
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	return strings.TrimSpace(out)
}

// privateOrigin serves the repository at root/origin the way GitHub serves a private one: over
// HTTP, only to a request carrying originToken as actions/checkout sends it.
func privateOrigin(t *testing.T, root string) string {
	t.Helper()
	execPath, err := exec.Command("git", "--exec-path").Output()
	if err != nil {
		t.Fatal(err)
	}
	backend := &cgi.Handler{Path: filepath.Join(strings.TrimSpace(string(execPath)), "git-http-backend"),
		Env: []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1"}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if user, token, ok := r.BasicAuth(); !ok || user != "x-access-token" || token != originToken {
			w.Header().Set("WWW-Authenticate", `Basic realm="GitHub"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		backend.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	return server.URL
}

// stepScript is the script of the step of a job that begins with marker.
func stepScript(t *testing.T, file, job, marker string) string {
	t.Helper()
	_, script, ok := strings.Cut(stepText(t, workflowJob(t, file, job), marker), "        run: |\n")
	if !ok {
		t.Fatalf("%s/%s has no script at %q", file, job, marker)
	}
	return script
}

func stepOutput(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(b)
}

// packedCheckout is a shallow, credential-free clone of a one-commit origin, as the ticket job
// checks out, with setup run in it before the pack step's own script.
func packedCheckout(t *testing.T, setup string) (temp, head, sha256 string, err error) {
	t.Helper()
	dir := t.TempDir()
	temp = filepath.Join(dir, "temp")
	mustRun(t, dir, "mkdir temp && git init -q -b main origin && cd origin && echo base > a && git add a && git commit -qm one && "+
		"echo more >> a && git commit -qam two && git clone -q --depth 1 file://$PWD ../work")
	work := filepath.Join(dir, "work")
	head = mustRun(t, work, "git rev-parse HEAD")
	if setup != "" {
		mustRun(t, work, setup)
	}
	output := filepath.Join(dir, "output")
	out, err := runIn(t, work, stepScript(t, "run.yml", "ticket", "      - id: base\n"), "", handoffEnv("RUNNER_TEMP="+temp, "GITHUB_OUTPUT="+output)...)
	t.Logf("%s", out)
	sha256, _ = strings.CutPrefix(strings.TrimSpace(stepOutput(t, output)), "sha256=")
	return temp, head, sha256, err
}

func TestTheCheckJobRestoresTheTicketJobsCheckout(t *testing.T) {
	restore := stepScript(t, "run.yml", "check", "      - name: Restore the checkout\n")
	temp, head, sum, err := packedCheckout(t, "git config extensions.worktreeConfig true && git config --worktree core.sparseCheckout false && git config --unset extensions.worktreeConfig")
	if err != nil || len(sum) != 64 {
		t.Fatalf("packing: %v, sha256 %q", err, sum)
	}
	if names := mustRun(t, temp, "tar -tf base.tar"); strings.Contains(names, "config.worktree") || !strings.Contains(names, ".git/shallow") {
		t.Errorf("the pack holds %s", names)
	}
	for name, tt := range map[string]struct {
		setup, sum, sha string
		pass            bool
	}{
		"the checkout the ticket job packed": {"", sum, head, true},
		"no artifact":                        {"rm base.tar", sum, head, false},
		"another artifact":                   {"echo x >> base.tar", sum, head, false},
		"no checksum":                        {"", "", head, false},
		"a checkout at another commit":       {"", sum, strings.Repeat("0", 40), false},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			workspace, copied := filepath.Join(dir, "workspace"), filepath.Join(dir, "temp")
			mustRun(t, dir, `mkdir workspace && cp -R "$FROM" temp`, "FROM="+temp)
			if tt.setup != "" {
				mustRun(t, copied, tt.setup)
			}
			out, err := runIn(t, workspace, restore, "", handoffEnv("RUNNER_TEMP="+copied, "BASE_SHA256="+tt.sum, "GITHUB_SHA="+tt.sha)...)
			if (err == nil) != tt.pass {
				t.Fatalf("err = %v, want pass %v: %s", err, tt.pass, out)
			}
			if tt.pass {
				if got := mustRun(t, workspace, "git rev-parse HEAD && git status --porcelain && cat a"); got != head+"\nbase\nmore" {
					t.Errorf("restored %q", got)
				}
			}
		})
	}
}

// git-lfs downloads a file as git writes it out unless this is set, and the job has no token to
// download a private repository's with.
func TestTheCheckJobDownloadsNoLFSFile(t *testing.T) {
	job := workflowJob(t, "run.yml", "check")
	for _, name := range []string{"Restore the checkout", "Check out the branch"} {
		if !strings.Contains(stepText(t, job, "      - name: "+name+"\n"), "          GIT_LFS_SKIP_SMUDGE: \"1\"\n") {
			t.Errorf("the check job's %q step may download LFS files", name)
		}
	}
}

// The artifact is readable by whoever can read the repository, and this one is public.
func TestTheTicketJobSharesNoCheckoutThatMayHoldACredential(t *testing.T) {
	for name, setup := range map[string]string{
		"a token header":        "git config http.https://github.com/.extraheader 'AUTHORIZATION: basic eA=='",
		"a credentials file":    "git config includeIf.gitdir:/x/.git.path /nowhere/git-credentials-1.config",
		"an included file":      "git config include.path /nowhere/credentials.config",
		"a credential helper":   "git config credential.helper store",
		"an SSH command":        "git config core.sshCommand 'ssh -i key'",
		"an askpass command":    "git config core.askPass /nowhere/askpass",
		"a rewritten URL":       "git config url.https://x:token@github.com/.insteadOf https://github.com/",
		"a token in the remote": "git remote set-url origin https://x:token@github.com/a/b",
		"no remote to read":     "git remote remove origin",
	} {
		if _, _, sum, err := packedCheckout(t, setup); err == nil || sum != "" {
			t.Errorf("%s: err = %v, sha256 = %q, want a failed step", name, err, sum)
		}
	}
}

// The check job holds no token, and a base it cannot restore leaves the gate unnamed, which
// pr-meta and record report as check rather than as a pass.
func TestACheckWithoutItsBaseNamesNoGate(t *testing.T) {
	check := workflowComment.ReplaceAllString(workflowJob(t, "run.yml", "check"), "")
	for _, bad := range []string{"actions/checkout@", "github.token", "secrets.", "id-token", "vars."} {
		if strings.Contains(check, bad) {
			t.Errorf("the check job holds %q", bad)
		}
	}
	for _, want := range []string{
		"    needs: [ticket, model]\n",
		"    permissions: {}\n",
		"          name: base\n          path: ${{ runner.temp }}\n",
		"          BASE_SHA256: ${{ needs.ticket.outputs.base_sha256 }}\n",
	} {
		if !strings.Contains(check, want) {
			t.Errorf("the check job lacks %q", want)
		}
	}
	before, _, _ := strings.Cut(check, "      - id: gofmt\n")
	_, steps, _ := strings.Cut(before, "    steps:\n")
	if strings.Contains(steps, "continue-on-error") || strings.Contains(steps, "if:") {
		t.Error("a step before the gates may fail or be skipped without stopping the job")
	}
	if gate := stepText(t, check, "      - id: gate\n"); strings.Contains(gate, "if:") {
		t.Errorf("the gate is named after a failed step: %s", gate)
	}
	for job, want := range map[string]string{
		"pr-meta": "FAILED_GATE: ${{ needs.check.outputs.failed_gate || 'unfinished' }}\n",
		"record":  "FAILED_GATE: ${{ needs.check.result != 'skipped' && (needs.check.outputs.failed_gate || 'unfinished') || '' }}\n",
	} {
		if !strings.Contains(workflowJob(t, "run.yml", job), want) {
			t.Errorf("run.yml's %s job lacks %q", job, want)
		}
	}
	ticket := workflowJob(t, "run.yml", "ticket")
	for _, want := range []string{
		"      base_sha256: ${{ steps.base.outputs.sha256 }}\n",
		"          persist-credentials: false\n\n",
		"          name: base\n          path: ${{ runner.temp }}/base.tar\n          if-no-files-found: error\n          retention-days: 1\n",
	} {
		if !strings.Contains(ticket, want) {
			t.Errorf("the ticket job lacks %q", want)
		}
	}
	if strings.Index(ticket, "- id: base\n") > strings.Index(ticket, "- id: source\n") {
		t.Error("the checkout is packed after another step could change it")
	}
}

func TestPRMetaReadsAPrivateMainWithATokenOnlyItsFetchHolds(t *testing.T) {
	dir := t.TempDir()
	mustRun(t, dir, "git init -q -b main origin && cd origin && git commit -q --allow-empty -m one && git clone -q . ../work && git commit -q --allow-empty -m two")
	url, main := privateOrigin(t, dir), mustRun(t, filepath.Join(dir, "origin"), "git rev-parse main")
	work := filepath.Join(dir, "work")
	mustRun(t, work, "git remote set-url origin "+url+"/origin")
	if out, err := runIn(t, work, "git fetch origin main", "", handoffEnv()...); err == nil {
		t.Fatalf("the origin serves a request with no token: %s", out)
	}
	mustRun(t, work, `printf '#!/bin/sh\ntouch "%s"\n' "$RAN" > .git/hooks/reference-transaction && chmod +x .git/hooks/reference-transaction`,
		"RAN="+filepath.Join(dir, "hook-ran"))
	mustRun(t, work, "git update-ref refs/x HEAD && test -f ../hook-ran && rm ../hook-ran && git -c core.hooksPath=/dev/null update-ref -d refs/x")
	script := stepScript(t, "run.yml", "pr-meta", "      - id: main\n")
	if out, err := runIn(t, work, script, "", handoffEnv("GITHUB_SERVER_URL="+url, "TOKEN=wrong")...); err == nil {
		t.Errorf("a refused fetch passed: %s", out)
	}
	config := stepOutput(t, filepath.Join(work, ".git", "config"))
	out := mustRun(t, work, script, "GITHUB_SERVER_URL="+url, "TOKEN="+originToken)
	if got := mustRun(t, work, "git rev-parse origin/main"); got != main {
		t.Errorf("origin/main is %s, want %s", got, main)
	}
	if _, err := os.Stat(filepath.Join(dir, "hook-ran")); err == nil {
		t.Error("the fetch ran the checkout's hook with its token at hand")
	}
	if stepOutput(t, filepath.Join(work, ".git", "config")) != config {
		t.Error("the fetch left its token in the checkout's config")
	}
	if strings.Contains(out, originToken) || strings.Contains(strings.ReplaceAll(out, "::add-mask::", ""), "::") || !strings.HasPrefix(out, "::add-mask::") {
		t.Errorf("the fetch printed %q, want only its mask", out)
	}
	job := workflowJob(t, "run.yml", "pr-meta")
	step := stepText(t, job, "      - id: main\n")
	if strings.Count(job, "github.token") != 1 || !strings.Contains(step, "          TOKEN: ${{ github.token }}\n") {
		t.Error("the job's token reaches another step than the fetch")
	}
	if !strings.Contains(step, "        continue-on-error: true\n") {
		t.Error("a failed fetch fails pr-meta, and with it the PR")
	}
}

// repairFlag is the value rebase-repair.yml passes for one of the runner's flags.
func repairFlag(t *testing.T, name, temp string) string {
	t.Helper()
	m := regexp.MustCompile(` -` + name + ` "?([^"\s]+)`).FindStringSubmatch(workflowJob(t, "rebase-repair.yml", "repair"))
	if m == nil {
		t.Fatalf("rebase-repair.yml passes no -%s", name)
	}
	return strings.ReplaceAll(m[1], "$RUNNER_TEMP", temp)
}

// repairVerifyScript is the one-line script that checks main's bundle.
func repairVerifyScript(t *testing.T) string {
	t.Helper()
	_, script, ok := strings.Cut(stepText(t, workflowJob(t, "rebase-repair.yml", "repair"), "      - name: Verify main's bundle\n"), "        run: ")
	if !ok {
		t.Fatal("the repair job does not verify main's bundle")
	}
	return script
}

// Branch code in the check job can upload a main-bundle of its own before pr-meta does.
func TestTheRepairReadsNoMainBundleButTheTrials(t *testing.T) {
	verify, temp := repairVerifyScript(t), t.TempDir()
	sum := mustRun(t, temp, "echo main > main.bundle && sha256sum main.bundle | cut -d' ' -f1")
	mustRun(t, temp, verify, "RUNNER_TEMP="+temp, "MAIN_SHA256="+sum)
	if out, err := runIn(t, temp, verify, "", handoffEnv("RUNNER_TEMP="+temp, "MAIN_SHA256=")...); err == nil {
		t.Errorf("a bundle with no checksum passed: %s", out)
	}
	mustRun(t, temp, "echo forged > main.bundle")
	if out, err := runIn(t, temp, verify, "", handoffEnv("RUNNER_TEMP="+temp, "MAIN_SHA256="+sum)...); err == nil {
		t.Errorf("another bundle passed: %s", out)
	}
	repair := workflowJob(t, "rebase-repair.yml", "repair")
	step := stepText(t, repair, "      - name: Verify main's bundle\n")
	if strings.Contains(step, "continue-on-error") || strings.Contains(step, "        if:") {
		t.Error("the repair may go on past another bundle")
	}
	download, check, round := strings.Index(repair, "name: main-bundle\n"), strings.Index(repair, step), strings.Index(repair, "- id: repair\n")
	if download < 0 || check < download || round < check {
		t.Error("main's bundle is not verified between its download and the round")
	}
	for where, want := range map[string]string{
		workflowJob(t, "run.yml", "pr-meta"):       "      main_sha256: ${{ steps.trial.outputs.main_sha256 }}\n",
		workflowJob(t, "run.yml", "rebase-repair"): "      main_sha256: ${{ needs.pr-meta.outputs.main_sha256 }}\n",
		step: "          MAIN_SHA256: ${{ inputs.main_sha256 }}\n",
	} {
		if !strings.Contains(where, want) {
			t.Errorf("the trial's checksum does not reach the repair: no %q", want)
		}
	}
}

// The repair checks out the run's commit, then fetches main from the bundle as the runner does,
// with an origin that is gone. A merged side branch older than that commit needs its history.
func TestTheRebaseTrialHandsTheRepairTheMainItConflictedWith(t *testing.T) {
	const branch = "wingman/x-1-1"
	trial := stepScript(t, "run.yml", "pr-meta", "      - id: trial\n")
	verify := repairVerifyScript(t)
	const theirs = "echo theirs > a && git commit -qam theirs\n"
	for name, tt := range map[string]struct {
		moved      string
		conflict   bool
		unwritable bool
	}{
		"main has not moved":                       {"", false, false},
		"main moved elsewhere":                     {"echo x > b && git add b && git commit -qm b\n", false, false},
		"main moved onto the branch's line":        {theirs, true, false},
		"main also merged a branch from before it": {theirs + "git checkout -q -b side HEAD~2 && echo s > s && git add s && git commit -qm s && git checkout -q main && git merge -q --no-edit side\n", true, false},
		"main went back to an older version":       {"echo first > a && git commit -qam back\n", true, false},
		"main's bundle cannot be written":          {theirs, true, true},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			mustRun(t, dir, "mkdir temp && git init -q -b main origin && cd origin\n"+
				"echo first > a && git add a && git commit -qm one && echo base > a && git commit -qam two && git rev-parse HEAD > ../base\n"+
				"git checkout -q -b "+branch+" && echo ours > a && git commit -qam ours && git bundle create -q ../temp/wingman.bundle main.."+branch+"\n"+
				"git checkout -q main && git branch -qD "+branch+" && git clone -q . ../work\n"+tt.moved+"cd ../work && git fetch -q origin main")
			base, temp, output := mustRun(t, dir, "cat base"), filepath.Join(dir, "temp"), filepath.Join(dir, "output")
			if tt.unwritable {
				mustRun(t, temp, "mkdir -p main.bundle/x")
			}
			out, err := runIn(t, filepath.Join(dir, "work"), trial, "", handoffEnv("BRANCH="+branch, "GITHUB_RUN_ID=1", "GITHUB_SHA="+base, "RUNNER_TEMP="+temp, "GITHUB_OUTPUT="+output)...)
			if tt.unwritable {
				if got := stepOutput(t, output); err == nil || got != "" {
					t.Errorf("err = %v, outputs = %q, want a failed step that starts no repair: %s", err, got, out)
				}
				return
			}
			if err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			want := "conflict=false\n"
			if tt.conflict {
				want = "main_sha256=" + mustRun(t, temp, "sha256sum main.bundle | cut -d' ' -f1") + "\nconflict=true\n"
			}
			if got := stepOutput(t, output); got != want {
				t.Fatalf("outputs = %q, want %q", got, want)
			}
			if _, err := os.Stat(filepath.Join(temp, "main.bundle")); (err == nil) != tt.conflict {
				t.Fatalf("main's bundle: %v, want one written %v", err, tt.conflict)
			}
			if !tt.conflict {
				return
			}
			// Only what main gained since the run's commit, never the whole of main.
			if header := mustRun(t, temp, "sed '/^$/q' main.bundle"); !strings.Contains(header, "\n-") {
				t.Errorf("main's bundle builds on no commit: %q", header)
			}
			depth := "--depth 1 "
			if strings.Contains(stepText(t, workflowJob(t, "rebase-repair.yml", "repair"), "      - uses: actions/checkout@"), "          fetch-depth: 0") {
				depth = ""
			}
			_, sum, _ := strings.Cut(strings.Split(want, "\n")[0], "=")
			mustRun(t, dir, verify, "RUNNER_TEMP="+temp, "MAIN_SHA256="+sum)
			main := mustRun(t, filepath.Join(dir, "origin"), "git rev-parse main")
			mustRun(t, dir, "git init -q --bare then && git -C origin push -q ../then "+base+":refs/heads/main && git -C then symbolic-ref HEAD refs/heads/main\n"+
				"git clone -q "+depth+"file://$PWD/then repair && rm -rf then origin")
			got := mustRun(t, filepath.Join(dir, "repair"), `git fetch --quiet "$REMOTE" "$BASE" && git rev-parse FETCH_HEAD && git log --format= FETCH_HEAD`,
				"REMOTE="+repairFlag(t, "remote", temp), "BASE="+repairFlag(t, "base", temp))
			if got != main {
				t.Errorf("the repair rebases onto %s, want the main that conflicted, %s", got, main)
			}
		})
	}
	meta, repair := workflowJob(t, "run.yml", "pr-meta"), workflowJob(t, "rebase-repair.yml", "repair")
	if !strings.Contains(meta, "      - if: steps.trial.outputs.conflict == 'true'\n        continue-on-error: true\n        uses: actions/upload-artifact@") ||
		!strings.Contains(meta, "          name: main-bundle\n          path: ${{ runner.temp }}/main.bundle\n          if-no-files-found: error\n          retention-days: 1\n") {
		t.Error("pr-meta does not upload main's bundle on a conflict alone, or a failed upload fails the PR")
	}
	if !strings.Contains(repair, "          name: main-bundle\n          path: ${{ runner.temp }}\n") {
		t.Error("the repair job does not download main's bundle")
	}
}
