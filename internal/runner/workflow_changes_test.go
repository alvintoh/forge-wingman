package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func writeWorkflowFile(t *testing.T, dir, name, content string) {
	t.Helper()
	path := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestPRBodyNamesEveryDroppedWorkflowFileAndShortensAndEscapesItsLines(t *testing.T) {
	long := "+ " + strings.Repeat("z", maxWorkflowQuoteLineBytes*2)
	changes := []WorkflowChange{
		{Path: ".github/workflows/ci.yml", Lines: []string{
			"- on: push",
			"+ [link](http://example.test) @someone",
			long,
		}},
		{Path: ".github/workflows/other.yml", Lines: []string{"+ name: other"}},
	}
	body, err := PRBody(repoTemplate(t), testTicket, "", "", testRunURL, "", false, "", nil, false, nil, false,
		nil, 0, nil, 0, 0, nil, 0, false, "", "", nil, false, ProtectedChange{}, nil, changes)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"**Workflow changes dropped:**",
		"- `.github/workflows/ci.yml`",
		"- `.github/workflows/other.yml`",
		"- on\\: push",
		"+ \\[link\\]\\(http\\:\\/\\/example\\.test\\) \\@\u200bsomeone",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("body lacks %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "[link](http") || strings.Contains(body, "@someone") {
		t.Fatalf("body carries a dropped line unescaped:\n%s", body)
	}
	if !strings.Contains(body, "…") || len(body) > 20_000 {
		t.Fatalf("body is %d bytes, want the long dropped line shortened and bounded:\n%s", len(body), body)
	}
}

func TestPRBodyCapsTheQuotedDroppedWorkflowLines(t *testing.T) {
	lines := make([]string, maxWorkflowQuoteLines+5)
	for i := range lines {
		lines[i] = "+ " + strings.Repeat("z", maxWorkflowQuoteLineBytes)
	}
	body, err := PRBody(repoTemplate(t), testTicket, "", "", testRunURL, "", false, "", nil, false, nil, false,
		nil, 0, nil, 0, 0, nil, 0, false, "", "", nil, false, ProtectedChange{}, nil,
		[]WorkflowChange{{Path: ".github/workflows/ci.yml", Lines: lines}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "more lines omitted") {
		t.Fatalf("body does not say dropped lines were omitted:\n%s", body)
	}
	if len(body) > 20_000 {
		t.Fatalf("body is %d bytes for %d dropped lines, want the quote bounded", len(body), len(lines))
	}
}

func TestSummaryRoundTripsDroppedWorkflowChanges(t *testing.T) {
	s := validSummary()
	s.WorkflowChanges = []WorkflowChange{{Path: ".github/workflows/ci.yml", Lines: []string{"- old", "+ new"}}}
	raw, err := s.Encode()
	if err != nil {
		t.Fatal(err)
	}
	got, err := ParseSummary(raw, "1-1", testTicket, finalizeNow)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.WorkflowChanges, s.WorkflowChanges) {
		t.Fatalf("workflow changes = %+v, want %+v", got.WorkflowChanges, s.WorkflowChanges)
	}
}

func TestParseSummaryRejectsAMalformedWorkflowChange(t *testing.T) {
	tests := []struct {
		name string
		wc   WorkflowChange
	}{
		{"outside the workflows directory", WorkflowChange{Path: "ci.yml"}},
		{"an absolute path", WorkflowChange{Path: "/etc/passwd"}},
		{"a line with a newline", WorkflowChange{Path: ".github/workflows/ci.yml", Lines: []string{"+ a\nb"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := validSummary()
			s.WorkflowChanges = []WorkflowChange{tt.wc}
			raw, err := s.Encode()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := ParseSummary(raw, "1-1", testTicket, finalizeNow); err == nil {
				t.Fatal("ParseSummary accepted a malformed dropped workflow change")
			}
		})
	}
}

// TestBuildDropsAReviewFixRoundsWorkflowChangeBeforeChecksAndReview: a fix
// round's workflow edit is put back before the gates and the re-review, while
// its code change stays.
func TestBuildDropsAReviewFixRoundsWorkflowChangeBeforeChecksAndReview(t *testing.T) {
	agent := &fakeAgent{}
	agent.edit = func(dir string) error {
		switch agent.calls {
		case 1:
			return edit("version.go", "package x\n")(dir)
		case 2:
			if err := os.MkdirAll(filepath.Join(dir, ".github", "workflows"), 0o700); err != nil {
				return err
			}
			if err := edit(".github/workflows/ci.yml", "on: push\n")(dir); err != nil {
				return err
			}
			return edit("version.go", "package y\n")(dir)
		}
		return nil
	}
	deps, _, reported := testDeps(validObjects(), agent)
	deps.ReviewAgent = &fakeAgent{eventsFn: func(call int) string {
		if call == 1 {
			return reviewEvent("the retry never bounds its attempts")
		}
		return reviewEvent("")
	}}
	checks := 0
	deps.Checks = func(_ context.Context, dir string, _ []string) (string, string, error) {
		checks++
		if checks >= 2 {
			if _, err := os.Stat(filepath.Join(dir, ".github/workflows/ci.yml")); !os.IsNotExist(err) {
				return "", "", errors.New("workflow file survived into the gates after the fix round")
			}
			got, err := os.ReadFile(filepath.Join(dir, "version.go"))
			if err != nil || string(got) != "package y\n" {
				return "", "", fmt.Errorf("fix edit missing before the gates: %q, %v", got, err)
			}
		}
		return "", "", nil
	}
	repo := initRepo(t)
	res, err := Build(context.Background(), deps, testConfig(t, repo))
	if err != nil {
		t.Fatal(err)
	}
	if !res.Changed || res.BundlePath == "" {
		t.Fatalf("result = %+v, want the build bundled", res)
	}
	if diff := mustGit(t, repo, "diff", "--name-only", "main", res.Branch, "--", workflowsDir); diff != "" {
		t.Fatalf("pushed branch differs under %s: %q", workflowsDir, diff)
	}
	sum := reported.last(t)
	if len(sum.WorkflowChanges) != 1 || sum.WorkflowChanges[0].Path != ".github/workflows/ci.yml" {
		t.Fatalf("dropped workflow changes = %+v, want the fix round's workflow file", sum.WorkflowChanges)
	}
}

// TestBuildDropsAWorkflowChangeAGateWroteAtCommit: a gate that writes a
// workflow file after the round's own drop is caught again at the commit.
func TestBuildDropsAWorkflowChangeAGateWroteAtCommit(t *testing.T) {
	deps, _, reported := testDeps(validObjects(), &fakeAgent{edit: edit("version.go", "package x\n")})
	once := false
	deps.Checks = func(_ context.Context, dir string, _ []string) (string, string, error) {
		if !once {
			once = true
			writeWorkflowFile(t, dir, ".github/workflows/ci.yml", "on: push\n")
		}
		return "", "", nil
	}
	repo := initRepo(t)
	res, err := Build(context.Background(), deps, testConfig(t, repo))
	if err != nil {
		t.Fatal(err)
	}
	if !res.Changed {
		t.Fatal("build did not bundle its code change")
	}
	if diff := mustGit(t, repo, "diff", "--name-only", "main", res.Branch, "--", workflowsDir); diff != "" {
		t.Fatalf("pushed branch differs under %s: %q", workflowsDir, diff)
	}
	sum := reported.last(t)
	if len(sum.WorkflowChanges) != 1 || sum.WorkflowChanges[0].Path != ".github/workflows/ci.yml" {
		t.Fatalf("dropped workflow changes = %+v, want the gate's workflow file", sum.WorkflowChanges)
	}
}

// TestBuildStopsOnAWorkflowChangeTheAgentCommitted: a workflow edit already in
// an agent commit is put back, and with nothing else changed the run stops.
func TestBuildStopsOnAWorkflowChangeTheAgentCommitted(t *testing.T) {
	agent := &fakeAgent{edit: func(dir string) error {
		writeWorkflowFile(t, dir, ".github/workflows/ci.yml", "on: push\n")
		cmd := exec.Command("git", "add", ".github")
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("git add: %v: %s", err, out)
		}
		cmd = exec.Command("git", "-c", "user.name=a", "-c", "user.email=a@a", "commit", "-qm", "workflow")
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("git commit: %v: %s", err, out)
		}
		return nil
	}}
	deps, _, reported := testDeps(validObjects(), agent)
	repo := initRepo(t)
	res, err := Build(context.Background(), deps, testConfig(t, repo))
	var stop *StopError
	if !errors.As(err, &stop) || stop.Reason != StopWorkflowChange {
		t.Fatalf("err = %v, want a workflow-change stop", err)
	}
	if res.Changed {
		t.Fatalf("result = %+v, want nothing bundled", res)
	}
	sum := reported.last(t)
	if sum.StopReason != StopWorkflowChange || sum.Phase != PhaseCommit {
		t.Fatalf("summary = %s/%s at %s, want workflow-change at commit", sum.Outcome, sum.StopReason, sum.Phase)
	}
	if len(sum.WorkflowChanges) != 1 || sum.WorkflowChanges[0].Path != ".github/workflows/ci.yml" {
		t.Fatalf("dropped workflow changes = %+v, want the committed workflow file", sum.WorkflowChanges)
	}
}
