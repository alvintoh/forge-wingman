package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Each job builds its own runner, so each finds the source before its first use of it.
func TestEveryReviewJobFindsItsSourceBeforeItUsesIt(t *testing.T) {
	for _, job := range []string{"context", "review", "post"} {
		text := workflowComment.ReplaceAllString(workflowJob(t, "pr-review.yml", job), "")
		found, used := strings.Index(text, sourceAction), strings.Index(text, "steps.source.outputs.dir")
		if found < 0 || used < found {
			t.Errorf("the %s job uses its source before runner-source finds it", job)
		}
		if n := strings.Count(text, "        run: go build -C \"${SOURCE:?}\" -o \"$RUNNER_TEMP/runner\" ./cmd/runner\n"); n != 1 {
			t.Errorf("the %s job builds the runner from its source %d times, want once", job, n)
		}
	}
}

// The agent container mounts the git directory of wherever the review starts, so the step must
// start it in a repository of its own that holds nothing, whatever the workspace is.
func TestTheReviewStartsInAnEmptyRepositoryOfItsOwn(t *testing.T) {
	step := stepText(t, workflowJob(t, "pr-review.yml", "review"), "      - name: Review the diff against the ticket\n")
	_, script, ok := strings.Cut(step, "run: |\n")
	if !ok {
		t.Fatal("the review step has no script")
	}
	const fake = "#!/bin/bash\n{ pwd -P; ls -A; git rev-parse --path-format=absolute --git-common-dir; git rev-parse --verify -q HEAD || echo unborn; } > \"$RUNNER_TEMP/started\" || exit 9\n" +
		"printf '%s\\n' \"$@\" > \"$RUNNER_TEMP/args\"\nexit \"$EXIT\"\n"
	for name, tt := range map[string]struct {
		repository bool
		exit       string
	}{
		"the workspace is not a repository":    {false, "0"},
		"the workspace is a caller's checkout": {true, "0"},
		"the review fails":                     {false, "3"},
	} {
		t.Run(name, func(t *testing.T) {
			workspace, temp := realTempDir(t), realTempDir(t)
			if tt.repository {
				if out, err := exec.Command("git", "init", "-q", workspace).CombinedOutput(); err != nil {
					t.Fatalf("%v: %s", err, out)
				}
				writeTestFile(t, filepath.Join(workspace, "theirs"), "x")
			}
			writeTestFile(t, filepath.Join(temp, "runner"), fake)
			out, err := runIn(t, workspace, script, "", "RUNNER_TEMP="+temp, "MODELS=a/b, c/d", "AGENT_IMAGE=", "EXIT="+tt.exit)
			if (err == nil) != (tt.exit == "0") {
				t.Fatalf("err = %v with the review exiting %s: %s", err, tt.exit, out)
			}
			dir := filepath.Join(temp, "empty")
			if got, _ := os.ReadFile(filepath.Join(temp, "started")); string(got) != dir+"\n.git\n"+dir+"/.git\nunborn\n" {
				t.Errorf("the review started in\n%swant an empty repository at %s", got, dir)
			}
			want := strings.Join([]string{"pr-review", "-context", temp + "/context.json", "-out", temp + "/verdict.json", "-models", "a/b, c/d", "-agent-image", "", ""}, "\n")
			if got, _ := os.ReadFile(filepath.Join(temp, "args")); string(got) != want {
				t.Errorf("the review ran with %q, want %q", got, want)
			}
		})
	}
}
