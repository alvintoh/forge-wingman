package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// updateGolden rewrites the golden files under testdata, which a usage line's
// or a subcommand's change needs.
var updateGolden = flag.Bool("update", false, "rewrite the golden files under testdata")

// TestCommandsRegisterOnceWithAUsageLine guards the registry: two files
// claiming one name would leave dispatch answering for only one of them, and a
// command with no usage line would print as a blank entry.
func TestCommandsRegisterOnceWithAUsageLine(t *testing.T) {
	for _, problem := range registryProblems(registry) {
		t.Error(problem)
	}
}

// TestRegistryProblemsNameBothFiles asserts a duplicate is reported with the
// two files that registered it, and a blank usage line with its file.
func TestRegistryProblemsNameBothFiles(t *testing.T) {
	got := registryProblems([]command{
		{name: "ticket", usage: "-run-id <id>", source: "ticket.go"},
		{name: "size", usage: "  ", source: "size.go"},
		{name: "ticket", usage: "-out <path>", source: "other.go"},
	})
	want := []string{
		`"size" in size.go has no usage line`,
		`"ticket" is registered by both ticket.go and other.go`,
	}
	if !slices.Equal(got, want) {
		t.Errorf("problems = %q, want %q", got, want)
	}
	if got := registryProblems([]command{{name: "ticket", usage: "-run-id <id>", source: "ticket.go"}}); len(got) != 0 {
		t.Errorf("problems = %q for a sound registry", got)
	}
}

// TestRegisterCommandRecordsItsFile asserts a registration carries the file
// that made it, which the duplicate report names.
func TestRegisterCommandRecordsItsFile(t *testing.T) {
	c, ok := lookupCommand("ticket")
	if !ok {
		t.Fatal("ticket is not registered")
	}
	if c.source != "ticket.go" {
		t.Errorf("source = %q, want ticket.go", c.source)
	}
}

// registryProblems names each subcommand registered twice, with both files,
// and each with no usage line.
func registryProblems(cs []command) []string {
	first := make(map[string]string, len(cs))
	var problems []string
	for _, c := range cs {
		if src, dup := first[c.name]; dup {
			problems = append(problems, fmt.Sprintf("%q is registered by both %s and %s", c.name, src, c.source))
		} else {
			first[c.name] = c.source
		}
		if strings.TrimSpace(c.usage) == "" {
			problems = append(problems, fmt.Sprintf("%q in %s has no usage line", c.name, c.source))
		}
	}
	return problems
}

// TestEverySubcommandAWorkflowInvokesIsRegistered reads the names the workflow
// steps run, so a subcommand they call cannot be unregistered or renamed
// without a test failing.
func TestEverySubcommandAWorkflowInvokesIsRegistered(t *testing.T) {
	paths, err := filepath.Glob(filepath.Join("..", "..", ".github", "workflows", "*.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) == 0 {
		t.Fatal("no workflow files found")
	}
	invoked := regexp.MustCompile(`"\$RUNNER_TEMP/runner" ([a-z][a-z-]*)`)
	calls := 0
	for _, path := range paths {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range invoked.FindAllStringSubmatch(string(raw), -1) {
			calls++
			if _, ok := lookupCommand(m[1]); !ok {
				t.Errorf("%s invokes %q, which no file registers", filepath.Base(path), m[1])
			}
		}
	}
	if calls == 0 {
		t.Fatal("no workflow step invokes a subcommand")
	}
}

// A command registered with no required variable is handed an empty env, so one that reads env
// would find every field blank in a workflow while its own tests pass.
func TestNoCommandReadsAnEnvItIsNotHanded(t *testing.T) {
	paths, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	reads := regexp.MustCompile(`(nil|\[\]string\{[^}]*\}),\s*runWithEnv\((\w+)\)`)
	handlers := 0
	for _, path := range paths {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range reads.FindAllStringSubmatch(string(raw), -1) {
			handlers++
			if m[1] == "nil" {
				t.Errorf("%s registers %s with no required variable, so its env is empty", path, m[2])
			}
		}
	}
	if handlers == 0 {
		t.Fatal("no command reads an env")
	}
}

// TestUsageText pins the text a user reads: every subcommand with the flags it
// takes and what it does, in one fixed order. A usage line, a subcommand or the
// order that changes must change with it; `go test ./cmd/runner -run
// TestUsageText -update` rewrites it.
func TestUsageText(t *testing.T) {
	golden := filepath.Join("testdata", "usage.txt")
	if *updateGolden {
		if err := os.WriteFile(golden, []byte(usageText()+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if got := usageText() + "\n"; got != string(want) {
		t.Errorf("usage text differs from %s; re-run with -update:\n%s", golden, got)
	}
}

// TestUnknownSubcommandPrintsUsage asserts an unknown name fails with the
// usage text, so the caller sees the subcommands it does have.
func TestUnknownSubcommandPrintsUsage(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	err := run(context.Background(), logger, []string{"no-such-subcommand"}, func(string) string { return "" })
	if err == nil {
		t.Fatal("an unknown subcommand was dispatched")
	}
	if want := `unknown subcommand "no-such-subcommand"`; !strings.Contains(err.Error(), want) {
		t.Errorf("err = %v, want it to contain %q", err, want)
	}
	if !strings.Contains(err.Error(), "usage: runner ") {
		t.Errorf("err = %v, want it to carry the usage text", err)
	}
}

// TestNoSubcommandPrintsUsage asserts a bare invocation reports the usage
// rather than an unknown name.
func TestNoSubcommandPrintsUsage(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	err := run(context.Background(), logger, nil, func(string) string { return "" })
	if err == nil || !strings.HasPrefix(err.Error(), "usage: runner ") {
		t.Fatalf("err = %v, want the usage text", err)
	}
}

// TestPrintUsageWritesTheUsageText asserts the answer a caller reads: the
// usage a command line can act on, not a log line.
func TestPrintUsageWritesTheUsageText(t *testing.T) {
	var out bytes.Buffer
	if !printUsage(&out, usageError{msg: "usage: runner ticket [flags]"}) {
		t.Fatal("a usage error was not reported as one")
	}
	if got, want := out.String(), "usage: runner ticket [flags]\n"; got != want {
		t.Errorf("wrote %q, want %q", got, want)
	}
}

// TestPrintUsageLeavesACommandsFailureUnprinted asserts a command's own
// failure is left for the caller to log, so a run's failure keeps its exit
// code and its error rather than being answered with the usage.
func TestPrintUsageLeavesACommandsFailureUnprinted(t *testing.T) {
	var out bytes.Buffer
	if printUsage(&out, errors.New("boom")) {
		t.Fatal("a command's own failure was reported as a usage error")
	}
	if out.Len() != 0 {
		t.Errorf("wrote %q for a failure that is not a usage error", out.String())
	}
}

// TestBuildReportsAFailedEnvironmentAsASetupFailure runs build through dispatch
// with no environment: it cannot start, so it must still write the summary the
// record job judges, and that stop exits 0.
func TestBuildReportsAFailedEnvironmentAsASetupFailure(t *testing.T) {
	output := filepath.Join(t.TempDir(), "output")
	getenv := func(k string) string {
		if k == "GITHUB_OUTPUT" {
			return output
		}
		return ""
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	err := run(context.Background(), logger, []string{"build", "-model", "provider/model"}, getenv)
	if err == nil {
		t.Fatal("build ran with no environment")
	}
	if got := exitCode(err); got != 0 {
		t.Fatalf("exit %d for a build whose setup failure was reported: %v", got, err)
	}
	raw, err := os.ReadFile(output)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "summary=") {
		t.Fatalf("no summary reached GITHUB_OUTPUT: %q", raw)
	}
}

// TestACommandMissingItsEnvironmentFailsThroughDispatch asserts a command that
// is not build returns the missing-environment error, so its job goes red
// instead of reporting a setup summary nothing asked for.
func TestACommandMissingItsEnvironmentFailsThroughDispatch(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	err := run(context.Background(), logger, []string{"record", "-run-id", "42"}, func(string) string { return "" })
	if err == nil || !strings.Contains(err.Error(), "missing environment") {
		t.Fatalf("err = %v, want the missing environment", err)
	}
	if got := exitCode(err); got != 1 {
		t.Fatalf("exit %d for a command that could not start, want the job red", got)
	}
}

// TestEachSubcommandRequiresItsEnvironment pins the environment every
// subcommand loads before its handler runs: an owner command needs the project
// alone, a record command the run's identity, a stage the temp directory too,
// and the rest none, so they run with no environment at all.
func TestEachSubcommandRequiresItsEnvironment(t *testing.T) {
	project := []string{"GOOGLE_CLOUD_PROJECT"}
	run := []string{"GOOGLE_CLOUD_PROJECT", "GITHUB_RUN_ID", "GITHUB_RUN_ATTEMPT"}
	stage := []string{"GOOGLE_CLOUD_PROJECT", "RUNNER_TEMP", "GITHUB_RUN_ID", "GITHUB_RUN_ATTEMPT"}
	want := map[string][]string{
		"agent-probe": nil, "egress-proxy": nil, "fix-await": nil, "fix-push": nil, "note-fix-rounds": nil, "plan-smoke": nil,
		"pr": nil, "pr-review": nil, "pr-review-context": nil, "pr-review-post": nil, "repair-pull": nil, "repair-push": nil, "review-smoke": nil, "size": nil,
		"auto-merge": project, "backfill-queued-at": project, "enable-provider": project, "firestore-copy": project, "firestore-reshape-cleanup": project, "peak-mode": project,
		"plan-define": project, "plan-list": project, "plan-optin": project, "plan-reply": project,
		"plan-verdict": project, "plans-refresh": project, "pr-meta": project, "project-add": project,
		"project-remove": project, "project-resume": project, "project-stop": project, "requeue": project,
		"reset-breaker": project, "ticket": project,
		"record": run, "record-fix-rounds": run, "record-plan-stage": run,
		"build": stage, "fix-round": stage, "plan-stage": stage, "rebase-repair": stage,
		"check-gates": []string{"RUNNER_TEMP"}, "check-repairable": []string{"GITHUB_OUTPUT"}, "workflow-push": []string{"GITHUB_OUTPUT"},
	}
	if len(registry) != len(want) {
		t.Errorf("%d subcommands registered, want %d", len(registry), len(want))
	}
	for _, c := range registry {
		w, ok := want[c.name]
		if !ok {
			t.Errorf("%q is registered but has no expected environment here", c.name)
			continue
		}
		if !slices.Equal(c.required, w) || (c.required == nil) != (w == nil) {
			t.Errorf("%q requires %q, want %q", c.name, c.required, w)
		}
	}
}
