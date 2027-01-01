package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestRunWorkflowPassesTheBuildSummaryToPRMeta(t *testing.T) {
	yml, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "run.yml"))
	if err != nil {
		t.Fatal(err)
	}
	job, _, _ := strings.Cut(string(yml), "\n  pr:\n")
	_, job, _ = strings.Cut(job, "\n  pr-meta:\n")
	for _, want := range []string{
		"ATTEMPT_ID: ${{ needs.model.outputs.attempt_id }}",
		"SUMMARY: ${{ needs.model.outputs.summary }}",
		`-attempt-id "$ATTEMPT_ID" -summary "$SUMMARY"`,
	} {
		if !strings.Contains(job, want) {
			t.Errorf("run.yml's pr-meta job lacks %q", want)
		}
	}
}

func TestRunWorkflowWordsTheSupersededPRsCloseByWhyItWasReplaced(t *testing.T) {
	yml, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "run.yml"))
	if err != nil {
		t.Fatal(err)
	}
	_, step, _ := strings.Cut(string(yml), "      - name: Close the superseded PR\n")
	step, _, _ = strings.Cut(step, "\n      # Labels the PR")
	for _, want := range []string{
		"if: needs.pr-meta.outputs.superseded_pr != ''",
		"RETRY: ${{ needs.pr-meta.outputs.superseded_by_retry }}",
		`--json state --jq .state)" = OPEN ]`,
		`gh pr close "$OLD" --comment "Superseded by $NEW: $why."`,
	} {
		if !strings.Contains(step, want) {
			t.Errorf("run.yml's close step lacks %q", want)
		}
	}
	if !strings.Contains(string(yml), "superseded_by_retry: ${{ steps.meta.outputs.superseded_by_retry }}") {
		t.Error("run.yml's pr-meta job does not pass superseded_by_retry on")
	}
	// Each reason is the one chosen by RETRY, so a swap of the two wordings is caught too.
	if flat := strings.Join(strings.Fields(step), " "); !strings.Contains(flat,
		`if [ "$RETRY" = true ]; then why="the owner retried this run with a note" else why="the owner chose a different option" fi`) {
		t.Errorf("run.yml's close step does not word a retry by RETRY and an option by its absence: %s", flat)
	}
	if _, script, _ := strings.Cut(step, "run: |"); strings.Contains(script, "${{") {
		t.Error("the close step interpolates an expression into its script; it reads $OLD, $NEW and $RETRY")
	}
}

func TestRunWorkflowMarksAutoMergeEligibilityOnlyOnPRMetasDecision(t *testing.T) {
	yml, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "run.yml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"FRONT_END_PATHS: ${{ vars.WINGMAN_FRONT_END_PATHS }}",
		`-front-end-paths "$FRONT_END_PATHS"`,
		// A PR that needs a review's verdict first must not be eligible without the owner's label.
		"if: needs.pr-meta.outputs.auto_merge == 'true' && steps.owner.outcome != 'failure'\n",
		`gh pr edit "$URL" --add-label ` + autoMergeEligibleLabel,
		"auto_merge: ${{ steps.eligible.outputs.labelled }}",
		"AUTO_MERGE: ${{ needs.pr.outputs.auto_merge == 'true' }}",
		`-auto-merge="$AUTO_MERGE"`,
	} {
		if !strings.Contains(string(yml), want) {
			t.Errorf("run.yml lacks %q", want)
		}
	}
	if strings.Contains(strings.ReplaceAll(string(yml), `gh pr merge "$PR" --disable-auto`, ""), "gh pr merge") {
		t.Error("run.yml requests auto-merge itself; only a clean review may")
	}
	for _, gone := range []string{"WINGMAN_AUTO_MERGE", "auto-merge-switch"} {
		if strings.Contains(string(yml), gone) {
			t.Errorf("run.yml still passes %q; pr-meta reads the auto-merge switch and the rate from the store", gone)
		}
	}
}

// The open step labels a PR from pr-meta's needs_owner alone: a finding graded
// high is pr-review-post's to label, so the two never race, and the label
// never feeds the auto-merge decision.
func TestRunWorkflowLabelsAPRThatNeedsTheOwnerWithoutDecidingAutoMerge(t *testing.T) {
	yml, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "run.yml"))
	if err != nil {
		t.Fatal(err)
	}
	s := string(yml)
	if !strings.Contains(s, "needs_owner: ${{ steps.meta.outputs.needs_owner }}") {
		t.Error("run.yml's pr-meta job does not declare the needs_owner output")
	}
	for _, gone := range []string{"findings_open", "findings-open"} {
		if strings.Contains(s, gone) {
			t.Errorf("run.yml still carries %q; the open step labels from needs_owner alone", gone)
		}
	}
	_, step, ok := strings.Cut(s, "      - id: owner\n        name: Label the PR that needs the owner\n")
	if !ok {
		t.Fatal("run.yml has no step labelling a PR that needs the owner")
	}
	step, after, _ := strings.Cut(step, "\n      # ")
	if !strings.Contains(after, "        name: Mark the PR eligible for auto-merge\n") {
		t.Error("run.yml marks a PR eligible before it carries the owner's label")
	}
	for _, want := range []string{
		"if: needs.pr-meta.outputs.needs_owner == 'true'\n",
		"continue-on-error: true\n",
		"GH_TOKEN: ${{ steps.app-token.outputs.token }}",
		"URL: ${{ steps.open.outputs.url }}",
		`gh pr edit "$URL" --add-label ` + needsOwnerLabel + "\n",
	} {
		if !strings.Contains(step, want) {
			t.Errorf("run.yml's needs-owner step lacks %q", want)
		}
	}
	if strings.Contains(step, "id:") || strings.Contains(step, "GITHUB_OUTPUT") {
		t.Error("run.yml's needs-owner step writes an output, so it could feed AUTO_MERGE")
	}
	// The output's declaration and the label step's condition, and nothing that
	// reaches AUTO_MERGE.
	if n := strings.Count(s, "outputs.needs_owner"); n != 2 {
		t.Errorf("run.yml reads needs_owner %d times, want 2: its declaration and the label step's condition", n)
	}
}

// A review grading a finding high on a PR already set to auto-merge withdraws
// the request with the App token, the PR's author, and a failed withdrawal
// fails the job rather than leaving the request standing unseen.
func TestPRReviewWorkflowWithdrawsAutoMergeWhenThePostAsks(t *testing.T) {
	yml, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "pr-review.yml"))
	if err != nil {
		t.Fatal(err)
	}
	s := string(yml)
	_, mint, ok := strings.Cut(s, "      - id: app-token\n")
	if !ok {
		t.Fatal("pr-review.yml mints no App token")
	}
	mint, _, _ = strings.Cut(mint, "\n\n")
	if !strings.Contains(mint, "        if: ${{ !cancelled() && (steps.post.outputs.disable_auto_merge == 'true' || (success() && steps.post.outputs.merge == 'true')) }}\n") {
		t.Errorf("the App token is not minted for a withdrawal:\n%s", mint)
	}
	if n := strings.Count(s, "actions/create-github-app-token@"); n != 1 {
		t.Errorf("pr-review.yml mints the App token %d times, want once", n)
	}
	_, step, ok := strings.Cut(s, "      - name: Withdraw auto-merge\n")
	if !ok {
		t.Fatal("pr-review.yml has no step withdrawing auto-merge")
	}
	step, _, _ = strings.Cut(step, "\n\n")
	for _, want := range []string{
		"        if: ${{ !cancelled() && steps.post.outputs.disable_auto_merge == 'true' }}\n",
		"GH_TOKEN: ${{ steps.app-token.outputs.token }}",
		"PR: ${{ github.event.pull_request.number }}",
		// A request already gone (withdrawn on a push, or merged) is skipped, not failed.
		`requested="$(gh pr view "$PR" --json autoMergeRequest --jq '.autoMergeRequest != null')"`,
		`[[ "$requested" == true ]] || {`,
		`gh pr merge "$PR" --disable-auto`,
	} {
		if !strings.Contains(step, want) {
			t.Errorf("pr-review.yml's withdraw step lacks %q", want)
		}
	}
	if strings.Contains(step, "continue-on-error") {
		t.Error("pr-review.yml's withdraw step continues on error, so a request left standing shows green")
	}
}

func TestWithdrawWorkflowDisablesAutoMergeOnAPushToARunsBranch(t *testing.T) {
	yml, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "automerge-withdraw.yml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"pull_request_target:\n    types: [synchronize]",
		"startsWith(github.event.pull_request.head.ref, 'wingman/')",
		`requested="$(gh pr view "$PR" --json autoMergeRequest`,
		`gh pr merge "$PR" --disable-auto`,
		`gh pr edit "$PR" --remove-label wingman:auto-merge-eligible`,
		// A fix round's push is the App's, and keeps the label for the re-review.
		"PUSHER: ${{ github.event.sender.login }}",
		"APP_BOT: ${{ steps.app.outputs.app-slug }}[bot]",
		// A failed mint must not skip the withdrawal.
		"      - id: app\n        continue-on-error: true\n",
		`if [[ "$labelled" == true && "$PUSHER" != "$APP_BOT" && "$update" != true ]]; then`,
		// A branch update keeps the label only when it is main's code, byte for byte,
		// and a failed read counts as not an update.
		"BEFORE_SHA: ${{ github.event.before }}",
		`[[ "$BASE_REF" == main ]] || return 1`,
		`[[ -n "$second" && -z "$extra" && "$first" == "$BEFORE_SHA" ]] || return 1`,
		`any($b[]; .filename == $f and .sha == $s)`,
		`.status != "renamed"`,
		"update=false\n          if is_update; then update=true; fi",
		// The App's push pauses the request for the re-review; any other push
		// withdraws it for the owner.
		"elif [[ \"$PUSHER\" == \"$APP_BOT\" ]]; then\n" +
			`            gh pr comment "$PR" --body "Auto-merge paused: ${PUSHER} pushed ${HEAD_SHA:0:12}. The merge request waits until the review of the new head requests it again."` + "\n" +
			"          else\n" +
			`            gh pr comment "$PR" --body "Auto-merge withdrawn: ${PUSHER} pushed ${HEAD_SHA:0:12} after the run requested it. Merge by hand once reviewed."`,
	} {
		if !strings.Contains(string(yml), want) {
			t.Errorf("automerge-withdraw.yml lacks %q", want)
		}
	}
	if strings.Index(string(yml), "--remove-label") > strings.Index(string(yml), "auto-merge is not requested") {
		t.Error("automerge-withdraw.yml can exit before it removes the eligibility label")
	}
	if strings.Contains(string(yml), "actions/checkout") {
		t.Error("automerge-withdraw.yml checks out the branch it runs for")
	}
}

// TestRunWorkflowGatesTheStageOnTheDispatcher is the regression for the
// two-stage dispatch's dormancy: the stage gate is inert until the dispatcher
// stage=plan, and then the build-side jobs are skipped rather than run against
// a plan-stage branch.
func TestRunWorkflowGatesTheStageOnTheDispatcher(t *testing.T) {
	yml, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "run.yml"))
	if err != nil {
		t.Fatal(err)
	}
	s := string(yml)
	if want := "      stage:\n        description: the stage to run — plan, build or repair\n        type: string\n        default: build\n        required: true\n"; !strings.Contains(s, want) {
		t.Errorf("run.yml lacks the stage input:\n%q", want)
	}
	for _, want := range []string{
		"stage: ${{ inputs.stage }}",
		"if: inputs.stage != 'plan' && needs.model.outputs.changed == 'true'\n",
		"if: always() && inputs.stage != 'plan' && inputs.stage != 'repair' && github.ref == 'refs/heads/main'\n",
		"  record-plan-stage:\n",
		"if: always() && github.ref == 'refs/heads/main' && inputs.stage == 'plan'",
		"record-plan-stage\n          -run-id \"$RUN_ID\" -plan-file \"$RUNNER_TEMP/plan.json\" -dispatcher-uri \"$DISPATCHER_RUN_URI\"",
		"-run-url \"$RUN_URL\" -plan-stage-result \"${{ needs.model.result }}\"",
		"if: needs.model.result == 'success'\n        with:\n          name: plan\n",
		"      - name: Record the plan stage\n        if: always()\n",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("run.yml lacks %q", want)
		}
	}
	if n := strings.Count(s, "inputs.stage != 'plan'"); n != 7 {
		t.Errorf("run.yml gates %d jobs and steps on the stage, want 7 (check, pr-meta, rebase-repair, pr, record and ticket's two base steps)", n)
	}
}

func TestModelWorkflowRunsThePlanStageForThePlanStream(t *testing.T) {
	yml, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "model.yml"))
	if err != nil {
		t.Fatal(err)
	}
	s := string(yml)
	for _, want := range []string{
		"      stage:\n        type: string\n        required: true\n",
		"if: inputs.stage != 'plan'\n",
		`"$RUNNER_TEMP/runner" plan-stage -plan-models "$PLAN_MODELS" -ticket-file "$RUNNER_TEMP/ticket.json" -out "$RUNNER_TEMP/plan.json"`,
		"name: plan\n          path: ${{ runner.temp }}/plan.json\n",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("model.yml lacks %q", want)
		}
	}
}

func TestRunWorkflowStampsTheClaimAttemptOnEverySettlingStep(t *testing.T) {
	yml, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "run.yml"))
	if err != nil {
		t.Fatal(err)
	}
	s := string(yml)
	if want := "      attempt:\n        description: "; !strings.Contains(s, want) {
		t.Errorf("run.yml lacks the attempt input")
	}
	if got := strings.Count(s, `-attempt "$ATTEMPT"`); got != 3 {
		t.Errorf("run.yml passes the claim attempt %d times, want 3: record-plan-stage, record and its unreadable-summary fallback", got)
	}
	if got := strings.Count(s, "ATTEMPT: ${{ inputs.attempt }}"); got != 2 {
		t.Errorf("run.yml reads the attempt input into %d jobs, want 2: record-plan-stage and record", got)
	}
}

func TestModelWorkflowPassesTheRunAndAttemptToTheRunnerAndUploadsNoProgress(t *testing.T) {
	model, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "model.yml"))
	if err != nil {
		t.Fatal(err)
	}
	s := string(model)
	for _, want := range []string{
		"      run_id:\n        type: string\n        required: true\n",
		"      attempt:\n        type: string\n        required: true\n",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("model.yml lacks the input %q", want)
		}
	}
	for want, n := range map[string]int{
		"RUN_ID: ${{ inputs.run_id }}":           2,
		"ATTEMPT: ${{ inputs.attempt }}":         2,
		`-run-id "$RUN_ID" -attempt "$ATTEMPT"'`: 2,
	} {
		if got := strings.Count(s, want); got != n {
			t.Errorf("model.yml has %q %d times, want %d: the build and plan steps", want, got, n)
		}
	}
	for _, line := range strings.Split(s, "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "#") && strings.Contains(line, "progress") {
			t.Errorf("model.yml names progress in %q; the runner writes it to the completions bucket, never an artifact or output", line)
		}
	}

	run, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "run.yml"))
	if err != nil {
		t.Fatal(err)
	}
	_, job, _ := strings.Cut(string(run), "\n  model:\n")
	job, _, _ = strings.Cut(job, "\n    secrets:\n")
	for _, want := range []string{"      run_id: ${{ inputs.run_id }}\n", "      attempt: ${{ inputs.attempt }}\n"} {
		if !strings.Contains(job, want) {
			t.Errorf("run.yml's model job does not pass %q", want)
		}
	}
}

// TestRunPassesTheGoKeyToTheModelJob asserts run.yml hands the model job the Go
// plan's key, model.yml declares it as a required secret, and both of the
// model job's agent steps read it.
func TestRunPassesTheGoKeyToTheModelJob(t *testing.T) {
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	_, secrets, _ := strings.Cut(read("run.yml"), "\n  model:\n")
	_, secrets, _ = strings.Cut(secrets, "\n    secrets:\n")
	secrets, _, _ = strings.Cut(secrets, "\n\n")
	if !strings.Contains(secrets, "\n      OPENCODE_API_KEY: ${{ secrets.OPENCODE_API_KEY }}") {
		t.Errorf("run.yml's model job does not pass OPENCODE_API_KEY:\n%s", secrets)
	}
	model := read("model.yml")
	if !strings.Contains(model, "      OPENCODE_API_KEY:\n        required: true\n") {
		t.Error("model.yml does not declare OPENCODE_API_KEY as a required secret")
	}
	if got := strings.Count(model, "          OPENCODE_API_KEY: ${{ secrets.OPENCODE_API_KEY }}\n"); got != 2 {
		t.Errorf("model.yml passes OPENCODE_API_KEY to %d steps, want 2: the build and plan steps", got)
	}
}

// TestNoWorkflowReachesCommandCode asserts no workflow passes the retired
// plan's key, and the egress probe expects the proxy to refuse its API host.
func TestNoWorkflowReachesCommandCode(t *testing.T) {
	dir := filepath.Join("..", "..", ".github", "workflows")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), "COMMANDCODE_API_KEY") {
			t.Errorf("%s passes COMMANDCODE_API_KEY", e.Name())
		}
	}
	probe, err := os.ReadFile(filepath.Join(dir, "agent-probe.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(probe), "for host in api.commandcode.ai example.com 169.254.169.254; do") {
		t.Error("agent-probe.yml does not expect the proxy to refuse api.commandcode.ai")
	}
}

// workflowJob returns one job of a workflow file: from its key to the next job's key.
func workflowJob(t *testing.T, file, job string) string {
	t.Helper()
	yml, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", file))
	if err != nil {
		t.Fatal(err)
	}
	_, rest, ok := strings.Cut(string(yml), "\n  "+job+":\n")
	if !ok {
		t.Fatalf("%s has no %s job", file, job)
	}
	lines := strings.Split(rest, "\n")
	for i, l := range lines {
		if len(l) > 2 && l[:2] == "  " && l[2] != ' ' && l[2] != '#' {
			return strings.Join(lines[:i], "\n")
		}
	}
	return rest
}

func TestRunWorkflowChainsTheFixRoundsOnEachReview(t *testing.T) {
	for job, want := range map[string][]string{
		"pr-meta": {"fix_rounds: ${{ steps.meta.outputs.fix_rounds }}"},
		"pr": {
			"number: ${{ steps.open.outputs.number }}",
			"head_sha: ${{ steps.push.outputs.head_sha }}",
			`echo "head_sha=${HEAD}" >> "$GITHUB_OUTPUT"`,
		},
		"await-0": {
			"needs.pr-meta.outputs.fix_rounds == 'true'",
			"uses: ./.github/workflows/fix-await.yml",
			"sha: ${{ needs.pr.outputs.head_sha }}",
		},
		"round-1": {
			"if: ${{ !cancelled() && needs.await-0.outputs.decision == 'continue' }}",
			"head: ${{ needs.pr.outputs.head_sha }}",
			"findings: ${{ needs.await-0.outputs.findings }}",
		},
		"round-2": {
			"if: ${{ !cancelled() && needs.round-1.outputs.decision == 'continue' }}",
			"state_artifact: fix-1",
			"head: ${{ needs.round-1.outputs.sha }}",
			"findings: ${{ needs.round-1.outputs.findings }}",
		},
		"round-3": {
			"if: ${{ !cancelled() && needs.round-2.outputs.decision == 'continue' }}",
			"state_artifact: fix-2",
			"head: ${{ needs.round-2.outputs.sha }}",
			"findings: ${{ needs.round-2.outputs.findings }}",
		},
		"record-fix-rounds": {
			"if: always() && github.ref == 'refs/heads/main' && needs.await-0.result != 'skipped'",
			"needs: [ticket, model, record, await-0, round-1, round-2, round-3]",
			`[[ -n "$ROUND_REASON" || -n "$PUSH_REASON" || "$AWAIT_REASON" == error ]] || exit 0`,
			"ROUND_STOP: ${{ needs.round-3.outputs.decision == 'continue' && 'round-cap' ||",
			"|| needs.await-0.outputs.reason }}",
			`"$RUNNER_TEMP/runner" record-fix-rounds`,
		},
	} {
		got := workflowJob(t, "run.yml", job)
		for _, w := range want {
			if !strings.Contains(got, w) {
				t.Errorf("run.yml's %s job lacks %q", job, w)
			}
		}
	}
}

func TestFixRoundWorkflowGivesEachJobOneCredential(t *testing.T) {
	round := workflowJob(t, "fix-round.yml", "round")
	if strings.Contains(round, "GH_TOKEN") || strings.Contains(round, "app-token") ||
		!strings.Contains(round, "persist-credentials: false") {
		t.Error("the round job can reach a GitHub token")
	}
	for _, w := range []string{
		"id-token: write",
		"service_account: ${{ vars.GCP_MODEL_SERVICE_ACCOUNT }}",
		// A branch deleted by a merge is left to fix-round, which stops on it.
		`! git show-ref --verify --quiet "refs/remotes/origin/${BRANCH}" || git branch "$BRANCH" "refs/remotes/origin/${BRANCH}"`,
		`[[ -z "$STATE_ARTIFACT" ]] || state=(-state "$RUNNER_TEMP/previous/fix-state.json")`,
		"name: fix-${{ inputs.round }}",
		// The gates run in model.yml's checks image, pulled before the round, with the linter they mount.
		"CHECKS_IMAGE: " + checksImage(t) + "\n",
		"uses: $/.github/actions/golangci-lint\n",
		`docker pull "$CHECKS_IMAGE"`,
		// Both pulls are waited for before either failure ends the step.
		"          failed=0\n          wait \"$checks\" || failed=1\n          wait \"$agent\" || failed=1\n          exit \"$failed\"\n",
		`-checks-image "$CHECKS_IMAGE"`,
		"--filter name=^wingman-checks- --filter name=^wingman-postgres-",
		// hashFiles cannot see RUNNER_TEMP, so the state is tested in the shell.
		`[[ -f "$state" ]] || exit 0`,
		"if: ${{ !cancelled() && steps.state.outputs.written == 'true' }}",
	} {
		if !strings.Contains(round, w) {
			t.Errorf("the round job lacks %q", w)
		}
	}
	push := workflowJob(t, "fix-round.yml", "push")
	if strings.Contains(push, "google-github-actions/auth") || !strings.Contains(push, "permissions: {}") {
		t.Error("the push job holds a cloud identity")
	}
	for _, w := range []string{
		"if: ${{ !cancelled() && needs.round.outputs.commit != '' }}",
		"permission-contents: write",
		"permission-pull-requests: read",
		"OPENCODE_API_KEY: ${{ secrets.OPENCODE_API_KEY }}",
		`-expected "$EXPECTED"`,
	} {
		if !strings.Contains(push, w) {
			t.Errorf("the push job lacks %q", w)
		}
	}
	await := workflowJob(t, "fix-round.yml", "await")
	for _, w := range []string{
		"if: ${{ !cancelled() && needs.push.outputs.pushed == 'true' }}",
		"sha: ${{ needs.push.outputs.sha }}",
		"started: ${{ needs.round.outputs.started_at }}",
		// The called job checks out; a nested job may not ask for more than this grants.
		"    permissions:\n      contents: read\n      pull-requests: read\n      statuses: read\n",
	} {
		if !strings.Contains(await, w) {
			t.Errorf("the await job lacks %q", w)
		}
	}
}

// checksImage is the checks image model.yml pulls and passes to the runner.
func checksImage(t *testing.T) string {
	t.Helper()
	yml, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "model.yml"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^\s+CHECKS_IMAGE: (\S+)$`).FindSubmatch(yml)
	if m == nil {
		t.Fatal("model.yml sets no CHECKS_IMAGE")
	}
	return string(m[1])
}

func TestRebaseRepairWorkflowRunsTheRoundUnderTheModelIdentityAlone(t *testing.T) {
	repair := workflowJob(t, "rebase-repair.yml", "repair")
	if strings.Contains(repair, "GH_TOKEN") || strings.Contains(repair, "app-token") ||
		!strings.Contains(repair, "persist-credentials: false") {
		t.Error("the repair job can reach a GitHub token")
	}
	for _, w := range []string{
		"id-token: write",
		"service_account: ${{ vars.GCP_MODEL_SERVICE_ACCOUNT }}",
		// The gates run in model.yml's checks image, pulled before the round.
		`docker pull "$CHECKS_IMAGE"`,
		`-checks-image "$CHECKS_IMAGE"`,
		"name: Run the repair round\n        continue-on-error: true\n        timeout-minutes: ",
		"if: ${{ !cancelled() && steps.repair.outcome == 'success' && steps.repair.outputs.bundle != '' }}",
		"name: ${{ inputs.gate != '' && 'gate-repair' || 'rebase-repair' }}\n",
		// The report runs after a failed round, so it still says failed.
		"name: Report the round\n        if: ${{ !cancelled() }}\n",
		`[[ "$UPLOADED" == success ]] && outcome=resolved`,
	} {
		if !strings.Contains(repair, w) {
			t.Errorf("the repair job lacks %q", w)
		}
	}
	if want := checksImage(t); !strings.Contains(repair, "CHECKS_IMAGE: "+want+"\n") {
		t.Errorf("the repair job's CHECKS_IMAGE is not model.yml's %s", want)
	}
	if strings.Contains(repair, "-started") {
		t.Error("the repair round's budget runs from the build's start, not its own")
	}
	caller := workflowJob(t, "run.yml", "rebase-repair")
	for _, w := range []string{
		"uses: ./.github/workflows/rebase-repair.yml",
		// No round starts unless pr-meta's trial rebase conflicted.
		"&& needs.pr-meta.outputs.conflict == 'true' }}",
		"OPENCODE_API_KEY: ${{ secrets.OPENCODE_API_KEY }}",
	} {
		if !strings.Contains(caller, w) {
			t.Errorf("run.yml's rebase-repair job lacks %q", w)
		}
	}
	if strings.Contains(caller, "WINGMAN_APP_PRIVATE_KEY") {
		t.Error("run.yml hands the repair round the App's key")
	}
	meta := workflowJob(t, "run.yml", "pr-meta")
	for _, w := range []string{
		"conflict: ${{ steps.trial.outputs.conflict }}",
		"name: Try the rebase onto current main\n        if: steps.main.outcome == 'success'\n        continue-on-error: true\n",
		"GIT_COMMITTER_NAME: github-actions[bot]",
		`[[ -n "$conflicted" ]] || { echo "rebase failed without a conflict"; exit 1; }`,
		`echo "conflict=${conflict}" >> "$GITHUB_OUTPUT"`,
		`if ! git -C "$trial" rebase --quiet refs/remotes/origin/main; then`,
		"GIT_CONFIG_NOSYSTEM: \"1\"",
		"GIT_CONFIG_KEY_0: core.hooksPath\n          GIT_CONFIG_VALUE_0: /dev/null\n",
		"GIT_CONFIG_KEY_1: core.fsmonitor\n          GIT_CONFIG_VALUE_1: \"false\"\n",
		"GIT_LFS_SKIP_SMUDGE: \"1\"",
	} {
		if !strings.Contains(meta, w) {
			t.Errorf("pr-meta's trial lacks %q", w)
		}
	}
}

func TestRunWorkflowPushesARepairedBundleOnlyWithinTheBuiltWriteSet(t *testing.T) {
	pr := workflowJob(t, "run.yml", "pr")
	for _, w := range []string{
		"needs: [ticket, model, pr-meta, shots, rebase-repair]",
		"if: needs.rebase-repair.outputs.outcome == 'resolved'",
		// main first: the repaired bundle's base is a main this checkout lacks.
		"set -o pipefail\n          git fetch --quiet --no-tags origin main\n",
		`&& git merge-base --is-ancestor HEAD "$base" \`,
		`git diff --no-renames --ignore-submodules=none --name-only HEAD...refs/repair/built`,
		`git diff --no-renames --ignore-submodules=none --name-only "$base" refs/repair/resolved`,
		`git log --format= --name-only --no-renames --ignore-submodules=none "$base"..refs/repair/resolved`,
		`&& widened="$(comm -13 "$files.built" "$files.resolved")" \`,
		`&& widened_commits="$(comm -13 "$files.built-commits" "$files.resolved-commits")" \`,
		`&& [[ -z "$widened$widened_commits" ]] \`,
		"GIT_CONFIG_KEY_0: core.hooksPath\n          GIT_CONFIG_VALUE_0: /dev/null\n",
		`git -c transfer.fsckObjects=true fetch --no-tags "$bundle" "refs/heads/${BRANCH}:refs/heads/${BRANCH}"`,
		`echo "stop_reason=rebase-conflict" >> "$GITHUB_OUTPUT"`,
		"if: steps.rebase.outputs.stop_reason == ''",
		"rebase_repair: ${{ steps.rebase.outputs.rebase_repair }}",
		"REPAIR_BASE: ${{ steps.rebase.outputs.repair_base }}",
		`printf '\nAn agent resolved a rebase conflict with main at %s.\n' "$REPAIR_BASE" >> "$RUNNER_TEMP/pr-body.md"`,
	} {
		if !strings.Contains(pr, w) {
			t.Errorf("the pr job lacks %q", w)
		}
	}
	record := workflowJob(t, "run.yml", "record")
	for _, w := range []string{
		// The pr job's verdict, which knows whether the bundle was taken.
		"REBASE_REPAIR: ${{ needs.pr.outputs.rebase_repair }}",
		"REBASE_REPAIR_JOB: ${{ needs.rebase-repair.result }}",
		`-rebase-repair "$REBASE_REPAIR" -rebase-repair-job "$REBASE_REPAIR_JOB" -rebase-repair-s "$REBASE_REPAIR_S"`,
	} {
		if !strings.Contains(record, w) {
			t.Errorf("the record job lacks %q", w)
		}
	}
}

func TestFixAwaitWorkflowReportsAnErrorItsCommandDidNot(t *testing.T) {
	job := workflowJob(t, "fix-await.yml", "await")
	for _, w := range []string{
		"GH_TOKEN: ${{ github.token }}",
		"-timeout 45m",
		"if: steps.await.outcome == 'failure' && steps.await.outputs.decision == ''",
		"reason: ${{ steps.await.outputs.reason || steps.failed.outputs.reason }}",
	} {
		if !strings.Contains(job, w) {
			t.Errorf("fix-await.yml's await job lacks %q", w)
		}
	}
	if strings.Contains(job, "id-token") || strings.Contains(job, "secrets.") {
		t.Error("fix-await.yml's await job holds more than the run's read token")
	}
}

func TestFixLoopWorkflowCommandStepsReportBeforeTheyFail(t *testing.T) {
	for file, step := range map[string]string{
		"fix-round.yml": "        name: Run the fix round\n        continue-on-error: true\n",
		"fix-await.yml": "        name: Await the review\n        continue-on-error: true\n",
	} {
		yml, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", file))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(yml), step) {
			t.Errorf("%s lets a failed command step drop its outputs: %q", file, step)
		}
	}
	if !strings.Contains(workflowJob(t, "fix-round.yml", "push"),
		"        name: Push the round's commit\n        continue-on-error: true\n") {
		t.Error("fix-round.yml's push step drops its refusal when fix-push fails")
	}
}

func TestRunWorkflowRecordsAWorkflowPushGitHubRefuses(t *testing.T) {
	pr := workflowJob(t, "run.yml", "pr")
	for _, w := range []string{
		"stop_reason: ${{ steps.rebase.outputs.stop_reason || steps.workflows.outputs.stop_reason || steps.push.outputs.stop_reason }}",
		"stop_detail: ${{ steps.workflows.outputs.stop_detail || steps.push.outputs.stop_detail }}",
		`if ! git push origin "${HEAD:?}:refs/heads/${BRANCH}" 2>"$RUNNER_TEMP/push.err"; then`,
		`refusal="$(grep -m1 -F "refusing to allow a GitHub App to create or update workflow" "$RUNNER_TEMP/push.err" || true)"`,
		`echo "stop_reason=workflow-push-refused" >> "$GITHUB_OUTPUT"`,
	} {
		if !strings.Contains(pr, w) {
			t.Errorf("run.yml's pr job lacks %q", w)
		}
	}
	record := workflowJob(t, "run.yml", "record")
	for _, w := range []string{
		"PR_STOP_DETAIL: ${{ needs.pr.outputs.stop_detail }}",
		`-pr-stop-detail "$PR_STOP_DETAIL"`,
	} {
		if !strings.Contains(record, w) {
			t.Errorf("run.yml's record job lacks %q", w)
		}
	}
}

// TestRunWorkflowPushStepNamesGitHubsWorkflowRefusal runs run.yml's own push script against a
// remote that refuses the push. Only GitHub's refusal of a workflow edit may be named, and the
// step fails either way.
func TestRunWorkflowPushStepNamesGitHubsWorkflowRefusal(t *testing.T) {
	const branch = "wingman/x-1-1"
	_, step, ok := strings.Cut(workflowJob(t, "run.yml", "pr"), "      - id: push\n")
	if !ok {
		t.Fatal("run.yml's pr job has no push step")
	}
	_, script, ok := strings.Cut(step, "        run: |\n")
	if !ok {
		t.Fatal("run.yml's push step has no script")
	}
	script, _, _ = strings.Cut(script, "\n\n")
	refusal := strings.ReplaceAll(githubWorkflowRefusalLine, "`", "'")
	for name, tt := range map[string]struct{ says, want string }{
		"a workflow edit GitHub refuses": {refusal, "stop_reason=workflow-push-refused\nstop_detail=remote: " + refusal},
		"any other refusal":              {"the branch is protected", ""},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			origin, work, output := filepath.Join(dir, "origin"), filepath.Join(dir, "work"), filepath.Join(dir, "output")
			bash := func(cwd, script string) error {
				cmd := exec.Command("bash", "-e", "-c", script)
				cmd.Dir = cwd
				cmd.Env = append(os.Environ(), "BRANCH="+branch, "HEAD=refs/heads/"+branch, "RUNNER_TEMP="+dir, "GITHUB_OUTPUT="+output,
					"GIT_CONFIG_GLOBAL="+testGitConfig, "GIT_CONFIG_NOSYSTEM=1")
				out, err := cmd.CombinedOutput()
				t.Logf("%s", out)
				return err
			}
			hook := "#!/bin/sh\necho \"" + tt.says + "\" >&2\nexit 1\n"
			if err := bash(dir, "git init -q --bare origin && git init -q -b "+branch+" work && cd work && git remote add origin "+origin+
				" && git -c user.name=x -c user.email=x@example.com commit -q --allow-empty -m x"); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(origin, "hooks"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(origin, "hooks", "pre-receive"), []byte(hook), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := bash(work, script); err == nil {
				t.Fatal("a refused push passed")
			}
			got, err := os.ReadFile(output)
			if err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			if strings.TrimSpace(string(got)) != tt.want {
				t.Fatalf("outputs = %q, want %q", got, tt.want)
			}
		})
	}
}

// stepText returns the step of text that begins with marker, up to the blank line that ends it.
func stepText(t *testing.T, text, marker string) string {
	t.Helper()
	_, rest, ok := strings.Cut(text, marker)
	if !ok {
		t.Fatalf("no step %q", marker)
	}
	step, _, _ := strings.Cut(rest, "\n\n")
	return marker + step
}

// runIn runs a step's script in dir, as the runner does, with fakes ahead of PATH.
func runIn(t *testing.T, dir, script, fakes string, env ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("bash", "-e", "-c", script)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "PATH="+fakes+string(os.PathListSeparator)+os.Getenv("PATH"))
	cmd.Env = append(cmd.Env, env...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// TestRunWorkflowRebaseStepRefusesARepairThatMovesASubmodule runs run.yml's own rebase script over a
// repository whose .gitmodules tells git to ignore its submodule. The repair may move it only where
// the build did, whether the move shows in the net change, in one commit or in a merge alone.
func TestRunWorkflowRebaseStepRefusesARepairThatMovesASubmodule(t *testing.T) {
	const branch = "wingman/x-1-1"
	_, script, ok := strings.Cut(stepText(t, workflowJob(t, "run.yml", "pr"), "      - id: rebase\n"), "        run: |\n")
	if !ok {
		t.Fatal("run.yml's rebase step has no script")
	}
	const (
		pin      = `pin() { git update-index --add --cacheinfo "160000,$(printf "$1%.0s" {1..40}),sub"; }` + "\n"
		commit   = "git add a && git commit -qm x\n"
		resolve  = "echo both > a && " + commit
		rejected = "rebase_repair=rejected\nstop_reason=rebase-conflict\n"
	)
	for name, tt := range map[string]struct{ built, repaired, want string }{
		"no submodule moved":           {"", resolve, "rebase_repair=resolved\nrepair_base=MAIN\nmain=MAIN\nhead=MAIN\n"},
		"moved by both":                {"pin 2\n", "pin 2\n" + resolve, "rebase_repair=resolved\nrepair_base=MAIN\nmain=MAIN\nhead=MAIN\n"},
		"moved by the repair":          {"", "pin 2\n" + resolve, rejected},
		"moved and moved back":         {"", "pin 2\n" + resolve + "pin 1\ngit commit -qm x\n", rejected},
		"moved in a merge commit only": {"", resolve + "pin 2\ngit reset -q --hard \"$(git commit-tree -p HEAD -p main -m x \"$(git write-tree)\")\"\n", rejected},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			output := filepath.Join(dir, "output")
			env := []string{"BRANCH=" + branch, "SEGMENT=x", "CONFLICT=true", "GITHUB_RUN_ID=1", "RUNNER_TEMP=" + dir, "GITHUB_OUTPUT=" + output,
				"GIT_CONFIG_GLOBAL=" + testGitConfig, "GIT_CONFIG_NOSYSTEM=1", "GIT_AUTHOR_NAME=x", "GIT_AUTHOR_EMAIL=x@example.com",
				"GIT_COMMITTER_NAME=x", "GIT_COMMITTER_EMAIL=x@example.com"}
			setup := pin + "git init -q -b main origin && cd origin\n" +
				"printf '[submodule \"sub\"]\\n\\tpath = sub\\n\\turl = ./sub\\n\\tignore = all\\n' > .gitmodules\n" +
				"echo base > a && git add . && pin 1 && " + commit +
				"git clone -q . ../work\n" +
				"git checkout -q -b " + branch + "\n" + tt.built + "echo built > a && " + commit +
				"git bundle create -q ../wingman.bundle main.." + branch + "\n" +
				"git checkout -q main && echo moved > a && " + commit +
				"git checkout -q -B " + branch + " main\n" + tt.repaired +
				"mkdir ../rebase-repair && git bundle create -q ../rebase-repair/rebase-repair.bundle main.." + branch + "\n" +
				"git checkout -q main && git branch -qD " + branch + "\n"
			if out, err := runIn(t, dir, setup, "", env...); err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			out, err := runIn(t, filepath.Join(dir, "work"), script, "", env...)
			if err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			got, err := os.ReadFile(output)
			if err != nil {
				t.Fatal(err)
			}
			if text := regexp.MustCompile(`[0-9a-f]{40}`).ReplaceAllString(string(got), "MAIN"); text != tt.want {
				t.Errorf("outputs = %q, want %q: %s", text, tt.want, out)
			}
		})
	}
}
