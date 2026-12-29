package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"cloud.google.com/go/storage"

	"github.com/alvintoh/forge-wingman/internal/runner"
)

// rebaseRepairEnv is the environment of a rebase-repair step, with extra set on top.
func rebaseRepairEnv(output string, extra map[string]string) func(string) string {
	base := map[string]string{
		"GOOGLE_CLOUD_PROJECT": "p", "RUNNER_TEMP": "/tmp", "GITHUB_RUN_ID": "7", "GITHUB_RUN_ATTEMPT": "1",
		"WINGMAN_ACCOUNT": "octo", "GITHUB_REPOSITORY_OWNER": "octo", "GITHUB_OUTPUT": output,
	}
	return func(k string) string {
		if v, ok := extra[k]; ok {
			return v
		}
		return base[k]
	}
}

// rebaseRepairArgs is a complete argument set for the step, without extra.
func rebaseRepairArgs(t *testing.T, extra ...string) []string {
	t.Helper()
	dir := t.TempDir()
	ticket, err := runner.Ticket{ID: "ABC-1", Title: "a title", Size: "S", Body: "a body"}.Encode()
	if err != nil {
		t.Fatal(err)
	}
	ticketFile := filepath.Join(dir, "ticket.json")
	if err := os.WriteFile(ticketFile, []byte(ticket), 0o600); err != nil {
		t.Fatal(err)
	}
	return append([]string{"rebase-repair", "-bundle", "run.bundle", "-branch", "wingman/x-7-1",
		"-out", filepath.Join(dir, "out"), "-ticket-file", ticketFile, "-model", "p/m",
		"-agent-image", "agent:1@sha256:" + strings.Repeat("a", 64), "-checks-image", testChecksImage}, extra...)
}

// testChecksImage is a checks image pinned by digest, which the step requires.
var testChecksImage = "golang:1@sha256:" + strings.Repeat("b", 64)

// linterOnPath puts a golangci-lint on PATH and returns its absolute path, the
// binary the repair's gate container mounts.
func linterOnPath(t *testing.T) string {
	t.Helper()
	bin := t.TempDir()
	linter := filepath.Join(bin, "golangci-lint")
	if err := os.WriteFile(linter, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return linter
}

func TestRunDispatchesRebaseRepairAndRefusesAGitHubTokenForEachVariable(t *testing.T) {
	for _, name := range []string{"GH_TOKEN", "GITHUB_TOKEN"} {
		t.Run(name, func(t *testing.T) {
			output := filepath.Join(t.TempDir(), "output")
			err := run(context.Background(), quietLogger(), rebaseRepairArgs(t),
				rebaseRepairEnv(output, map[string]string{name: "ghs_x"}))
			var stop *runner.StopError
			if !errors.As(err, &stop) || stop.Reason != runner.StopIdentityMismatch || !errors.Is(err, errRunFailed) {
				t.Fatalf("err = %v, want the identity-mismatch stop as a failed run", err)
			}
			if code := exitCode(err); code != 1 {
				t.Fatalf("exit code = %d, want the step red", code)
			}
			raw, _ := os.ReadFile(output)
			if got := string(raw); !strings.Contains(got, "stop_reason=identity-mismatch\n") || !strings.Contains(got, "bundle=\n") {
				t.Fatalf("outputs = %q, want stop_reason=identity-mismatch and an empty bundle", got)
			}
		})
	}
}

func TestRunRebaseRepairNeedsTheTierTwoEnvironment(t *testing.T) {
	err := run(context.Background(), quietLogger(), []string{"rebase-repair"}, func(string) string { return "" })
	if err == nil || !strings.Contains(err.Error(), "missing environment") {
		t.Fatalf("err = %v, want the missing environment named", err)
	}
}

// TestRebaseRepairRefusesAnIncompleteInvocation is each flag the step cannot run
// without: the step fails and reports rebase-conflict, so the run keeps its reason.
func TestRebaseRepairRefusesAnIncompleteInvocation(t *testing.T) {
	linterOnPath(t)
	full := func(t *testing.T) []string { return rebaseRepairArgs(t) }
	without := func(t *testing.T, flag string) []string {
		t.Helper()
		args, kept := full(t), []string{}
		skipNext := false
		for i := range args {
			if skipNext {
				skipNext = false
				continue
			}
			if args[i] == flag {
				skipNext = true
				continue
			}
			kept = append(kept, args[i])
		}
		return kept
	}
	tests := []struct {
		name string
		args func(t *testing.T) []string
		want string
	}{
		{"no out directory", func(t *testing.T) []string { return without(t, "-out") }, "-out directory"},
		{"no bundle", func(t *testing.T) []string { return without(t, "-bundle") }, "-bundle"},
		{"no checks image", func(t *testing.T) []string { return without(t, "-checks-image") }, "-checks-image required"},
		{"a checks image not pinned", func(t *testing.T) []string {
			return rebaseRepairArgs(t, "-checks-image", "golang:1")
		}, "not pinned by a sha256 digest"},
		{"a ticket it cannot read", func(t *testing.T) []string {
			return rebaseRepairArgs(t, "-ticket-file", filepath.Join(t.TempDir(), "missing.json"))
		}, "ticket not delivered"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			output := filepath.Join(t.TempDir(), "output")
			err := run(context.Background(), quietLogger(), tt.args(t), rebaseRepairEnv(output, nil))
			if !errors.Is(err, errRunFailed) || exitCode(err) != 1 {
				t.Fatalf("err = %v, want a failed run", err)
			}
			raw, _ := os.ReadFile(output)
			if got := string(raw); !strings.Contains(got, "stop_reason=rebase-conflict\n") || !strings.Contains(got, tt.want) {
				t.Fatalf("outputs = %q, want stop_reason=rebase-conflict and a detail holding %q", got, tt.want)
			}
		})
	}
}

func TestRebaseRepairRefusesAnUnknownFlag(t *testing.T) {
	output := filepath.Join(t.TempDir(), "output")
	err := run(context.Background(), quietLogger(), rebaseRepairArgs(t, "-no-such-flag", "x"), rebaseRepairEnv(output, nil))
	if err == nil || exitCode(err) != 1 {
		t.Fatalf("err = %v, want the step red", err)
	}
	if raw, _ := os.ReadFile(output); len(raw) != 0 {
		t.Fatalf("outputs = %q, want none for an argument the step could not parse", raw)
	}
}

func TestRebaseRepairRefusesToRunTheAgentOnTheHost(t *testing.T) {
	output := filepath.Join(t.TempDir(), "output")
	err := run(context.Background(), quietLogger(),
		[]string{"rebase-repair", "-bundle", "run.bundle", "-branch", "wingman/x-7-1", "-out", t.TempDir()},
		rebaseRepairEnv(output, nil))
	if !errors.Is(err, errRunFailed) || exitCode(err) != 1 {
		t.Fatalf("err = %v, want a failed run", err)
	}
	raw, _ := os.ReadFile(output)
	if got := string(raw); !strings.Contains(got, "stop_reason=rebase-conflict\n") || !strings.Contains(got, "-agent-image") {
		t.Fatalf("outputs = %q, want stop_reason=rebase-conflict and a detail naming -agent-image", got)
	}
}

// TestRebaseRepairReportsAnAgentSetupItCannotMake is the stage that never ran,
// which must still leave the run's reason on the step's outputs and never reach
// the job.
func TestRebaseRepairReportsAnAgentSetupItCannotMake(t *testing.T) {
	linterOnPath(t)
	orig := rebaseRepairJob
	t.Cleanup(func() { rebaseRepairJob = orig })
	rebaseRepairJob = func(context.Context, runner.BuildDeps, runner.BuildConfig, runner.RebaseRepairInput) (runner.RebaseRepairResult, error) {
		t.Fatal("the job ran without a container to run its agent in")
		return runner.RebaseRepairResult{}, nil
	}
	output := filepath.Join(t.TempDir(), "output")
	args := rebaseRepairArgs(t)
	for i := range args {
		if args[i] == "-agent-image" {
			args[i+1] = "agent:1"
		}
	}
	err := run(context.Background(), quietLogger(), args, rebaseRepairEnv(output, nil))
	if !errors.Is(err, errRunFailed) || exitCode(err) != 1 {
		t.Fatalf("err = %v, want a failed run", err)
	}
	raw, _ := os.ReadFile(output)
	if got := string(raw); !strings.Contains(got, "stop_reason=rebase-conflict\n") || !strings.Contains(got, "not pinned by a sha256 digest") {
		t.Fatalf("outputs = %q, want the reason and the image named", got)
	}
}

// TestRebaseRepairReportsAStorageClientItCannotMake keeps a missing client from
// bypassing the step's outputs.
func TestRebaseRepairReportsAStorageClientItCannotMake(t *testing.T) {
	linterOnPath(t)
	orig := newStorageClient
	t.Cleanup(func() { newStorageClient = orig })
	newStorageClient = func(context.Context) (*storage.Client, error) {
		return nil, errors.New("no credentials")
	}
	output := filepath.Join(t.TempDir(), "output")
	err := run(context.Background(), quietLogger(), rebaseRepairArgs(t), rebaseRepairEnv(output, nil))
	if !errors.Is(err, errRunFailed) || exitCode(err) != 1 {
		t.Fatalf("err = %v, want a failed run", err)
	}
	raw, _ := os.ReadFile(output)
	if got := string(raw); !strings.Contains(got, "stop_reason=rebase-conflict\n") || !strings.Contains(got, "storage client") {
		t.Fatalf("outputs = %q, want the reason and the client named", got)
	}
}

// TestFinishRebaseRepairKeepsTheStopReason is the step's contract: every repair
// failure reports rebase-conflict, so the run keeps the reason it already has,
// while the identity stop reports its own.
func TestFinishRebaseRepairKeepsTheStopReason(t *testing.T) {
	tests := []struct {
		name string
		res  runner.RebaseRepairResult
		err  error
		want []string
	}{
		{"a resolved bundle", runner.RebaseRepairResult{Bundle: "/out/b.bundle", Head: "abc"},
			nil, []string{"stop_reason=\n", "bundle=/out/b.bundle\n", "head=abc\n"}},
		{"a repair that failed", runner.RebaseRepairResult{},
			&runner.StopError{Outcome: runner.OutcomeStopped, Reason: runner.StopRebaseConflict, Err: errors.New("gates")},
			[]string{"stop_reason=rebase-conflict\n", "bundle=\n", "gates"}},
		{"a usage error", runner.RebaseRepairResult{}, errors.New("rebase-repair needs an -out directory"),
			[]string{"stop_reason=rebase-conflict\n", "-out directory"}},
		{"a secret wrapped in the repair's own stop", runner.RebaseRepairResult{},
			&runner.StopError{Outcome: runner.OutcomeStopped, Reason: runner.StopRebaseConflict,
				Err: &runner.StopError{Outcome: runner.OutcomeStopped, Reason: runner.StopSecretInBranch, Err: errors.New("secret")}},
			[]string{"stop_reason=rebase-conflict\n", "secret"}},
		{"the identity stop", runner.RebaseRepairResult{},
			&runner.StopError{Outcome: runner.OutcomeStopped, Reason: runner.StopIdentityMismatch, Err: errors.New("token")},
			[]string{"stop_reason=identity-mismatch\n"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			output := filepath.Join(t.TempDir(), "output")
			err := finishRebaseRepair(quietLogger(), output, tt.res, tt.err)
			if tt.err == nil && err != nil {
				t.Fatal(err)
			}
			if tt.err != nil && !errors.Is(err, errRunFailed) {
				t.Fatalf("err = %v, want a failed step", err)
			}
			raw, _ := os.ReadFile(output)
			for _, w := range tt.want {
				if !strings.Contains(string(raw), w) {
					t.Fatalf("outputs = %q, want %q", raw, w)
				}
			}
		})
	}
}

// TestFinishRebaseRepairFailsOnOutputsItCannotWrite is the guard on the step's
// own outputs: a value that cannot be one line, or a path that cannot be opened,
// fails the step rather than reporting success without them.
func TestFinishRebaseRepairFailsOnOutputsItCannotWrite(t *testing.T) {
	t.Run("a value that cannot be one line", func(t *testing.T) {
		err := finishRebaseRepair(quietLogger(), filepath.Join(t.TempDir(), "output"),
			runner.RebaseRepairResult{Head: "abc\ndef"}, nil)
		if err == nil || !strings.Contains(err.Error(), "spans lines") {
			t.Fatalf("err = %v, want the output refused", err)
		}
	})
	t.Run("an output path that cannot be opened", func(t *testing.T) {
		err := finishRebaseRepair(quietLogger(), t.TempDir(), runner.RebaseRepairResult{Bundle: "b.bundle"}, nil)
		if err == nil || !strings.Contains(err.Error(), "opening") {
			t.Fatalf("err = %v, want the write refused", err)
		}
	})
}

// rebaseRepairInput runs the command with the job replaced by one that records
// its input, past the host checks an agent container would otherwise need, and
// returns what the job was handed.
func rebaseRepairInput(t *testing.T, extra ...string) runner.RebaseRepairInput {
	t.Helper()
	return rebaseRepairInputArgs(t, rebaseRepairArgs(t, extra...))
}

// rebaseRepairInputArgs is rebaseRepairInput with the command's arguments given
// whole.
func rebaseRepairInputArgs(t *testing.T, args []string) runner.RebaseRepairInput {
	t.Helper()
	linterOnPath(t)
	var got runner.RebaseRepairInput
	orig := rebaseRepairJob
	t.Cleanup(func() { rebaseRepairJob = orig })
	rebaseRepairJob = func(_ context.Context, _ runner.BuildDeps, _ runner.BuildConfig, in runner.RebaseRepairInput) (runner.RebaseRepairResult, error) {
		got = in
		return runner.RebaseRepairResult{Bundle: in.Bundle, Head: "abc"}, nil
	}
	t.Setenv("STORAGE_EMULATOR_HOST", "localhost:1")
	var logs bytes.Buffer
	if err := run(context.Background(), slog.New(slog.NewTextHandler(&logs, nil)), args,
		rebaseRepairEnv(filepath.Join(t.TempDir(), "output"), nil)); err != nil {
		t.Fatalf("rebase-repair = %v, want the job reached", err)
	}
	return got
}

func TestRebaseRepairHandsTheJobItsRunAndRefs(t *testing.T) {
	in := rebaseRepairInput(t, "-base", "trunk", "-remote", "upstream")
	if in.RunID != "7" || in.Branch != "wingman/x-7-1" || in.Bundle != "run.bundle" {
		t.Fatalf("input = %+v, want the run, branch and bundle from the flags", in)
	}
	if in.Base != "trunk" || in.Remote != "upstream" {
		t.Fatalf("base/remote = %s/%s, want the flags'", in.Base, in.Remote)
	}
}

func TestRebaseRepairDrawsTheBaseDefaults(t *testing.T) {
	in := rebaseRepairInput(t)
	if in.Base != runner.DefaultRepairBase || in.Remote != runner.DefaultRepairRemote {
		t.Fatalf("base/remote = %s/%s, want the repair's defaults", in.Base, in.Remote)
	}
}

// TestRebaseRepairHandsTheGateModeItsOutput covers the second mode: -gate and
// -gate-output reach the job, and the gate output file is read.
func TestRebaseRepairHandsTheGateModeItsOutput(t *testing.T) {
	in := rebaseRepairInput(t, "-gate", "test", "-gate-output", "the gate output")
	if in.Gate != "test" || in.GateOutput != "the gate output" {
		t.Fatalf("input = %+v, want the gate mode flags", in)
	}
	out := filepath.Join(t.TempDir(), "gate-output")
	if err := os.WriteFile(out, []byte("failure from file"), 0o600); err != nil {
		t.Fatal(err)
	}
	in = rebaseRepairInput(t, "-gate", "test", "-gate-output-file", out)
	if in.GateOutput != "failure from file" {
		t.Fatalf("gate output = %q, want the file's contents", in.GateOutput)
	}
}

// TestRebaseRepairGateModeRunsWithoutABundle covers the CLI's bundle-optional
// gate mode.
func TestRebaseRepairGateModeRunsWithoutABundle(t *testing.T) {
	args := rebaseRepairArgs(t, "-gate", "test", "-gate-output", "failing")
	filtered := make([]string, 0, len(args))
	skip := false
	for _, arg := range args {
		if skip {
			skip = false
			continue
		}
		if arg == "-bundle" {
			skip = true
			continue
		}
		filtered = append(filtered, arg)
	}
	in := rebaseRepairInputArgs(t, filtered)
	if in.Bundle != "" || in.Gate != "test" || in.GateOutput != "failing" {
		t.Fatalf("input = %+v, want a gate repair with no bundle", in)
	}
}

// TestRebaseRepairRefusesEmptyOrUnreadableGateOutput covers the gate-mode
// preconditions: a missing output file, an empty file and -gate alone all fail
// before the job runs, with the gate-repair stop reason.
func TestRebaseRepairRefusesEmptyOrUnreadableGateOutput(t *testing.T) {
	empty := filepath.Join(t.TempDir(), "empty")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name string
		args []string
		want string
	}{
		{"a missing output file", []string{"-gate", "test", "-gate-output-file", filepath.Join(t.TempDir(), "missing")}, "reading the gate output"},
		{"an empty output file", []string{"-gate", "test", "-gate-output-file", empty}, "failing gate's output"},
		{"-gate alone", []string{"-gate", "test"}, "failing gate's output"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			orig := rebaseRepairJob
			t.Cleanup(func() { rebaseRepairJob = orig })
			rebaseRepairJob = func(context.Context, runner.BuildDeps, runner.BuildConfig, runner.RebaseRepairInput) (runner.RebaseRepairResult, error) {
				t.Fatal("the job ran without a failing gate output")
				return runner.RebaseRepairResult{}, nil
			}
			output := filepath.Join(t.TempDir(), "output")
			err := run(context.Background(), quietLogger(), rebaseRepairArgs(t, tt.args...),
				rebaseRepairEnv(output, nil))
			if !errors.Is(err, errRunFailed) || exitCode(err) != 1 {
				t.Fatalf("err = %v, want a failed run", err)
			}
			raw, _ := os.ReadFile(output)
			if got := string(raw); !strings.Contains(got, "stop_reason=gate-repair\n") || !strings.Contains(got, tt.want) {
				t.Fatalf("outputs = %q, want stop_reason=gate-repair and %q", got, tt.want)
			}
		})
	}
}

// TestFinishGateRepairReportsGateStopAndRounds pins the gate-mode stop reason
// and the rounds output.
func TestFinishGateRepairReportsGateStopAndRounds(t *testing.T) {
	output := filepath.Join(t.TempDir(), "output")
	if err := finishGateRepair(quietLogger(), output, runner.RebaseRepairResult{}, errors.New("failed")); !errors.Is(err, errRunFailed) {
		t.Fatalf("err = %v, want a failed step", err)
	}
	raw, _ := os.ReadFile(output)
	if got := string(raw); !strings.Contains(got, "stop_reason=gate-repair\n") || !strings.Contains(got, "rounds=0\n") {
		t.Fatalf("outputs = %q, want gate-repair and rounds=0", got)
	}
	output = filepath.Join(t.TempDir(), "output")
	if err := finishGateRepair(quietLogger(), output, runner.RebaseRepairResult{Rounds: 2}, nil); err != nil {
		t.Fatal(err)
	}
	raw, _ = os.ReadFile(output)
	if got := string(raw); !strings.Contains(got, "rounds=2\n") || !strings.Contains(got, "stop_reason=\n") {
		t.Fatalf("outputs = %q, want rounds=2 and no stop reason", got)
	}
}

// TestRebaseRepairRunsTheGatesInTheChecksImageWithNoNetwork is the boundary the
// job's credentials need: the gates the command hands the job run each in a
// container of -checks-image with no network, never on the host, mounting the
// linter the module's own `go test ./...` execs from internal/runner's tests. A
// docker that logs its calls stands in for the real one.
func TestRebaseRepairRunsTheGatesInTheChecksImageWithNoNetwork(t *testing.T) {
	linter := linterOnPath(t)
	bin := t.TempDir()
	logFile := filepath.Join(t.TempDir(), "docker.log")
	script := "#!/bin/sh\nprintf '%s\\037' \"$@\" >> \"" + logFile + "\"\nprintf '\\n' >> \"" + logFile + "\"\nexit 0\n"
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	module := t.TempDir()
	if err := os.WriteFile(filepath.Join(module, "go.mod"), []byte("module example.com/m\n\ngo 1.22\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	orig := rebaseRepairJob
	t.Cleanup(func() { rebaseRepairJob = orig })
	var gate, output string
	var gateErr error
	rebaseRepairJob = func(ctx context.Context, d runner.BuildDeps, _ runner.BuildConfig, in runner.RebaseRepairInput) (runner.RebaseRepairResult, error) {
		gate, output, gateErr = d.RepairGates(ctx, module)
		return runner.RebaseRepairResult{Bundle: in.Bundle, Head: "abc"}, nil
	}
	t.Setenv("STORAGE_EMULATOR_HOST", "localhost:1")
	if err := run(context.Background(), quietLogger(), rebaseRepairArgs(t),
		rebaseRepairEnv(filepath.Join(t.TempDir(), "output"), map[string]string{"RUNNER_TEMP": t.TempDir()})); err != nil {
		t.Fatalf("rebase-repair = %v, want the job reached", err)
	}
	if gateErr != nil || gate != "" {
		t.Fatalf("gates = %q, %q, %v, want a clean pass", gate, output, gateErr)
	}
	raw, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("docker never ran: %v", err)
	}
	wantMount := "type=bind,src=" + linter + ",dst=/usr/local/bin/golangci-lint,readonly"
	var commands []string
	fetches, proxies := 0, 0
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.Lines(string(raw)) {
		args := strings.Split(strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\x1f"), "\x1f")
		network := slices.Index(args, "--network")
		if strings.HasSuffix(strings.Join(args, " "), testChecksImage+" go mod download") {
			if network < 0 || !strings.HasPrefix(args[network+1], "wingman-egress-net-") {
				t.Fatalf("docker %v, want the module fetch on an egress proxy's network", args)
			}
			fetches++
			continue
		}
		if slices.Contains(args, "--detach") {
			if !slices.Contains(args, "type=bind,src="+self+",dst=/usr/local/bin/wingman-runner,readonly") {
				t.Fatalf("docker %v, want the proxy running this binary, %s", args, self)
			}
			proxies++
			continue
		}
		if args[0] != "run" {
			continue // the proxy's network, readiness and removal
		}
		if network < 0 || args[network+1] != "none" {
			t.Fatalf("docker %v, want docker run --network none", args)
		}
		if !slices.Contains(args, wantMount) {
			t.Fatalf("docker run %v, want the linter mounted as %s", args, wantMount)
		}
		at := slices.Index(args, testChecksImage)
		if at < 0 {
			t.Fatalf("docker run %v does not name the checks image", args)
		}
		commands = append(commands, strings.Join(args[at+1:], " "))
	}
	if want := []string{"gofmt -l .", "go vet ./...", "go build ./...", "go test ./..."}; !slices.Equal(commands, want) {
		t.Fatalf("gates ran %q, want %q in the checks image", commands, want)
	}
	if fetches != 1 || proxies != 1 {
		t.Fatalf("%d module fetches and %d proxies ran in the checks image, want one of each ahead of the gates", fetches, proxies)
	}
}

// TestRepairGateRunnerKeepsItsCachesInTheJobsTemp holds every host folder the
// repair's containers may write to a path of this job's own.
func TestRepairGateRunnerKeepsItsCachesInTheJobsTemp(t *testing.T) {
	linterOnPath(t)
	bin := t.TempDir()
	bun := filepath.Join(bin, "bun")
	if err := os.WriteFile(bun, []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	temp := t.TempDir()
	c, err := repairGateRunner(context.Background(), testChecksImage, temp, ".")
	if err != nil {
		t.Fatal(err)
	}
	if c.Bun != bun {
		t.Errorf("bun = %q, want the host's %q", c.Bun, bun)
	}
	for name, dir := range map[string]string{"module cache": c.ModCache, "bun cache": c.BunCache, "setup folder": c.SetupDir} {
		if filepath.Dir(dir) != temp {
			t.Errorf("%s = %q, want it in the job's temp folder %q", name, dir, temp)
		}
	}
}

// TestRebaseRepairRefusesWhenTheLinterItsTestsExecIsMissing is the binary the
// repair's test gate execs: the step fails naming golangci-lint before any gate
// container or agent starts.
func TestRebaseRepairRefusesWhenTheLinterItsTestsExecIsMissing(t *testing.T) {
	orig := rebaseRepairJob
	t.Cleanup(func() { rebaseRepairJob = orig })
	rebaseRepairJob = func(context.Context, runner.BuildDeps, runner.BuildConfig, runner.RebaseRepairInput) (runner.RebaseRepairResult, error) {
		t.Fatal("the job ran without the linter its test gate execs")
		return runner.RebaseRepairResult{}, nil
	}
	t.Setenv("PATH", t.TempDir())
	output := filepath.Join(t.TempDir(), "output")
	err := run(context.Background(), quietLogger(), rebaseRepairArgs(t), rebaseRepairEnv(output, nil))
	if !errors.Is(err, errRunFailed) || exitCode(err) != 1 {
		t.Fatalf("err = %v, want a failed run", err)
	}
	raw, _ := os.ReadFile(output)
	if got := string(raw); !strings.Contains(got, "stop_reason=rebase-conflict\n") || !strings.Contains(got, "golangci-lint") {
		t.Fatalf("outputs = %q, want stop_reason=rebase-conflict and a detail naming golangci-lint", got)
	}
}
