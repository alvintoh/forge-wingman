package main

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The withdraw step runs after a failed post, so what it reads must already be
// written when GitHub refuses the comment or the status.
func TestAWithdrawalIsWrittenWhenThePostFails(t *testing.T) {
	for name, f := range map[string]*fakePulls{
		"the comment": {commentsStatus: http.StatusBadGateway},
		"the status":  {postStatus: http.StatusBadGateway},
	} {
		t.Run(name, func(t *testing.T) {
			f.pull = autoMergeRequested(eligible())
			f.main = map[string]mainReply{rulesURI: requiring("go")}
			getenv := f.start(t)
			args := []string{"-pr", "7", "-reviewed-sha", headSHA, "-verdict", writeVerdict(t, verdict("clean", "", museModel)), "-context-result", "success"}
			if err := prReviewPostWith(context.Background(), quietLogger(), getenv, switchedOn, recordNothing, args); err == nil {
				t.Fatal("a post GitHub refused passed")
			}
			if got := readOutput(t, getenv); !strings.Contains(got, "disable_auto_merge=true\n") || !strings.Contains(got, "merge=false\n") {
				t.Fatalf("output = %q, want the withdrawal asked for", got)
			}
		})
	}
}

func TestThePostNamesTheChecksARequestedMergeWaitsFor(t *testing.T) {
	for name, tt := range map[string]struct {
		main map[string]mainReply
		want string
	}{
		"no checks file": {nil, `merge_checks=["go","web"]` + "\n"},
		"a file naming one": {mainWith(`{`+oneGate+`,"merge_checks":["check"]}`, map[string]mainReply{rulesURI: requiring("check")}),
			`merge_checks=["check"]` + "\n"},
		"no request": {map[string]mainReply{rulesURI: requiring("go")}, "merge_checks=\n"},
	} {
		t.Run(name, func(t *testing.T) {
			out, _ := ownerPosted(t, &fakePulls{pull: eligible(), main: tt.main}, writeVerdict(t, verdict("clean", "", museModel)))
			if !strings.Contains(out, tt.want) {
				t.Fatalf("output = %q, want %q", out, tt.want)
			}
		})
	}
}

// The step looks at main's rules again, with the checks the review named.
func TestTheRequestStepWaitsForEveryCheckTheReviewNamed(t *testing.T) {
	requireJQ(t)
	step := stepText(t, workflowJob(t, "pr-review.yml", "post"), "      - name: Request auto-merge\n")
	_, script, ok := strings.Cut(step, "        run: |\n")
	if !ok {
		t.Fatal("the request step has no script")
	}
	for name, tt := range map[string]struct {
		checks, rules string
		asks          bool
	}{
		"both required":           {`["go","web"]`, goAndWebRule, true},
		"another check, required": {`["check"]`, requiring("check").body, true},
		"one not required":        {`["go","web"]`, requiring("go").body, false},
		"another check, not":      {`["check"]`, goAndWebRule, false},
		"no rule":                 {`["go"]`, `[{"type":"deletion"}]`, false},
		"no check named":          {`[]`, goAndWebRule, false},
		"no list":                 {``, goAndWebRule, false},
		"an empty answer":         {`["go","web"]`, "", false},
		"a check named all":       {`["all"]`, goAndWebRule, false},
	} {
		t.Run(name, func(t *testing.T) {
			dir, fakes := t.TempDir(), t.TempDir()
			asked := filepath.Join(dir, "asked")
			gh := "#!/bin/sh\ncase \"$1\" in api) printf '%s' \"$RULES\" ;; *) echo \"$*\" > " + asked + " ;; esac\n"
			if err := os.WriteFile(filepath.Join(fakes, "gh"), []byte(gh), 0o700); err != nil {
				t.Fatal(err)
			}
			out, err := runIn(t, dir, script, fakes, "RULES="+tt.rules, "CHECKS="+tt.checks, "PR=7", "REVIEWED_SHA="+headSHA, "GITHUB_REPOSITORY=o/r")
			got := readIfPresent(t, asked)
			if want := "pr merge 7 --auto --squash --match-head-commit " + headSHA + "\n"; (got == want) != tt.asks || !tt.asks && got != "" {
				t.Fatalf("gh was asked %q (%v): %s", got, err, out)
			}
		})
	}
}

func readIfPresent(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(b)
}
