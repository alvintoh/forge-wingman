package main

import (
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

const (
	ownGatesStep = "      - id: configured\n"
	inDefault    = "steps.configured.outputs.mode == 'default'"
	hasFile      = "steps.file.outputs.present == 'true'"
)

// A result comes from one step that finished: the command's own, or the four fixed steps', which
// run only where it answered mode=default. Anything else leaves failed_gate empty.
func TestTheCheckJobNamesAGateOnlyFromAFinishedStep(t *testing.T) {
	job := workflowComment.ReplaceAllString(workflowJob(t, "check.yml", "gates"), "")
	head, steps, _ := strings.Cut(job, "    steps:\n")
	if want := "      failed_gate: ${{ steps.configured.outputs.failed_gate || steps.gate.outputs.failed_gate }}\n"; !strings.Contains(head, want) {
		t.Errorf("the check job lacks %q", want)
	}
	before, after, ok := strings.Cut(steps, ownGatesStep)
	if !ok {
		t.Fatal("the check job runs no gates of the repository's own")
	}
	own, after, _ := strings.Cut(after, "\n      - ")
	// The last steps name a repair, never a gate.
	after, _, _ = strings.Cut(after, "\n      - id: repairable\n")
	condition := regexp.MustCompile(`(?m)^(?:      - |        )if: (.*)$`)
	for _, m := range condition.FindAllStringSubmatch(before, -1) {
		if m[1] != hasFile {
			t.Errorf("a step before the gates runs only if %s", m[1])
		}
	}
	if strings.Contains(before+own, "continue-on-error") || strings.Contains("\n"+own, "\n        if:") {
		t.Error("a step up to the repository's own gates may fail or be skipped without stopping the job")
	}
	if strings.Contains(before, "git checkout") || strings.Contains(before, "go-version-file") {
		t.Error("the starting commit is not what check-gates starts in")
	}
	var tolerated []string
	for _, step := range strings.Split("\n      - "+after, "\n      - ")[1:] {
		m := condition.FindStringSubmatch("      - " + step)
		if m == nil || m[1] != inDefault {
			t.Errorf("a step after the repository's own gates is not limited to mode=default:\n%s", step)
		}
		if strings.Contains(step, "continue-on-error: true") {
			id, _, _ := strings.Cut(strings.TrimPrefix(step, "id: "), "\n")
			tolerated = append(tolerated, id)
		}
	}
	if want := []string{"gofmt", "vet", "lint", "test"}; !slices.Equal(tolerated, want) {
		t.Errorf("the steps that may fail are %v, want %v", tolerated, want)
	}
}

func TestTheCheckJobGivesTheGatesWhatTheBuildDoes(t *testing.T) {
	job := workflowJob(t, "check.yml", "gates")
	for _, want := range []string{
		"      CHECKS_IMAGE: " + checksImage(t) + "\n",
		"    timeout-minutes: 45\n",
		"      - " + "if: " + hasFile + "\n        run: docker pull \"$CHECKS_IMAGE\"\n",
		"      - " + "if: " + hasFile + "\n        uses: oven-sh/setup-bun@",
		`        run: '"$RUNNER_TEMP/runner" check-gates -branch "$BRANCH" -checks-image "$CHECKS_IMAGE" -logs "$RUNNER_TEMP"'` + "\n",
		"          sha256: ${{ inputs.runner_sha256 }}\n",
	} {
		if !strings.Contains(job, want) {
			t.Errorf("the check job lacks %q", want)
		}
	}
}

// The branch can add or delete a checks file; only the starting commit's counts.
func TestTheCheckJobLooksForTheStartingCommitsChecksFile(t *testing.T) {
	script := stepScript(t, "check.yml", "gates", "      - id: file\n")
	const add = "mkdir -p .wingman && echo {} > .wingman/checks.json && git add . && git commit -qm file\n"
	for name, tt := range map[string]struct{ start, branch, want string }{
		"the start has one":      {add, "git rm -q -r .wingman && git commit -qm gone\n", "present=true"},
		"only the branch does":   {"", add, ""},
		"neither does":           {"", "", ""},
		"only the workspace":     {"", "mkdir .wingman && echo {} > .wingman/checks.json\n", ""},
		"the start's, untouched": {add, "", "present=true"},
	} {
		t.Run(name, func(t *testing.T) {
			dir, output := t.TempDir(), filepath.Join(t.TempDir(), "output")
			mustRun(t, dir, "git init -q -b main && git commit -q --allow-empty -m start\n"+tt.start)
			start := mustRun(t, dir, "git rev-parse HEAD")
			mustRun(t, dir, "git checkout -q -b branch\n"+tt.branch)
			if out, err := runIn(t, dir, script, "", handoffEnv("GITHUB_SHA="+start, "GITHUB_OUTPUT="+output)...); err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			if got := strings.TrimSpace(stepOutput(t, output)); got != tt.want {
				t.Fatalf("outputs = %q, want %q", got, tt.want)
			}
		})
	}
}

// Every fixed gate may fail without stopping the job, so only its outcome, never its conclusion,
// says that it did.
func TestTheFixedGatesRunOnTheBranchAndReportTheirOutcomes(t *testing.T) {
	job := workflowJob(t, "check.yml", "gates")
	for marker, want := range map[string]string{
		"name: Check out the branch": "        run: git checkout -q \"$BRANCH\"\n",
		"id: gofmt":                  "        run: test -z \"$(gofmt -l .)\" || { gofmt -l .; exit 1; } | tee \"$RUNNER_TEMP/gofmt.log\"\n",
		"id: vet":                    "        run: go vet ./... 2>&1 | tee \"$RUNNER_TEMP/vet.log\"\n",
		"id: lint":                   "        run: golangci-lint run 2>&1 | tee \"$RUNNER_TEMP/golangci-lint.log\"\n",
		"id: test":                   "        run: go test -race -shuffle=on -cover ./... 2>&1 | tee \"$RUNNER_TEMP/test.log\"\n",
		"id: gate": `          GOFMT: ${{ steps.gofmt.outcome }}
          VET: ${{ steps.vet.outcome }}
          LINT: ${{ steps.lint.outcome }}
          TEST: ${{ steps.test.outcome }}
`,
	} {
		if !strings.Contains(stepText(t, job, "      - "+marker+"\n")+"\n", want) {
			t.Errorf("the step %q lacks %q", marker, want)
		}
	}
}

// The limit travels in GOFLAGS, so the command stays the one every copy of it runs.
func TestEveryCopyOfTheGoTestGateAllowsTwentyMinutes(t *testing.T) {
	const command = "go test -race -shuffle=on -cover ./..."
	for name, tt := range map[string]struct{ text, want string }{
		"ci.yml": {workflowJob(t, "ci.yml", "go"), "      - run: " + command + "\n        env:\n          GOFLAGS: -timeout=20m\n"},
		"check.yml": {stepText(t, workflowJob(t, "check.yml", "gates"), "      - id: test\n") + "\n",
			"        env:\n          GOFLAGS: -timeout=20m\n        run: " + command + " 2>&1 | tee"},
		"Makefile": {readRepoFile(t, "Makefile"), "\tGOFLAGS=\"-timeout=20m $$(go env GOFLAGS)\" " + command + "\n"},
	} {
		if !strings.Contains(tt.text, tt.want) {
			t.Errorf("%s lacks %q", name, tt.want)
		}
	}
}

func TestTheFixedGatesNameTheFirstThatDidNotPass(t *testing.T) {
	script := stepScript(t, "check.yml", "gates", "      - id: gate\n")
	for want, outcomes := range map[string][4]string{
		"none":          {"success", "success", "success", "success"},
		"gofmt":         {"failure", "failure", "success", "success"},
		"vet":           {"success", "skipped", "success", "success"},
		"golangci-lint": {"success", "success", "cancelled", "failure"},
		"test":          {"success", "success", "success", ""},
	} {
		output := filepath.Join(t.TempDir(), "output")
		if out, err := runIn(t, t.TempDir(), script, "", "GITHUB_OUTPUT="+output, "GOFMT="+outcomes[0], "VET="+outcomes[1], "LINT="+outcomes[2], "TEST="+outcomes[3]); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		if got := stepOutput(t, output); got != "failed_gate="+want+"\n" {
			t.Errorf("%v names %q, want %s", outcomes, got, want)
		}
	}
}
