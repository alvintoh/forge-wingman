package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func cmdGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return string(out)
}

func checkGatesTestRepo(t *testing.T, checksFile string) (repo, branch string) {
	t.Helper()
	repo = t.TempDir()
	cmdGit(t, repo, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if checksFile != "" {
		if err := os.MkdirAll(filepath.Join(repo, ".wingman"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, ".wingman", "checks.json"), []byte(checksFile), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cmdGit(t, repo, "add", ".")
	cmdGit(t, repo, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "start")
	branch = "wingman/x"
	cmdGit(t, repo, "branch", branch)
	return repo, branch
}

func TestCheckGatesRefusesAnIncompleteInvocation(t *testing.T) {
	pinned := "golang:1@sha256:" + strings.Repeat("a", 64)
	tests := []struct {
		name   string
		envFor func(output string) env
		args   []string
		want   string
	}{
		{"unknown flag", func(output string) env { return env{tempDir: t.TempDir(), output: output} },
			[]string{"-no-such-flag"}, "flag provided but not defined"},
		{"no branch", func(output string) env { return env{tempDir: t.TempDir(), output: output} },
			[]string{"-checks-image", pinned}, "-branch"},
		{"no checks image", func(output string) env { return env{tempDir: t.TempDir(), output: output} },
			[]string{"-branch", "main"}, "-checks-image"},
		{"no RUNNER_TEMP", func(output string) env { return env{output: output} },
			[]string{"-branch", "main", "-checks-image", pinned}, "RUNNER_TEMP"},
		{"no GITHUB_OUTPUT", func(string) env { return env{tempDir: t.TempDir()} },
			[]string{"-branch", "main", "-checks-image", pinned}, "GITHUB_OUTPUT"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			output := filepath.Join(t.TempDir(), "out")
			e := tt.envFor(output)
			err := checkGates(context.Background(), quietLogger(), e, tt.args)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want it naming %q", err, tt.want)
			}
			if e.output != "" {
				if _, statErr := os.Stat(output); !errors.Is(statErr, os.ErrNotExist) {
					t.Fatalf("output written for a refused invocation: %v", statErr)
				}
			}
		})
	}
}

func TestCheckGatesNeedsRunnerTempThroughDispatch(t *testing.T) {
	pinned := "golang:1@sha256:" + strings.Repeat("a", 64)
	err := run(context.Background(), quietLogger(),
		[]string{"check-gates", "-branch", "main", "-checks-image", pinned},
		func(k string) string {
			if k == "GITHUB_OUTPUT" {
				return filepath.Join(t.TempDir(), "out")
			}
			return ""
		})
	if err == nil || !strings.Contains(err.Error(), "RUNNER_TEMP") || exitCode(err) != 1 {
		t.Fatalf("err = %v (exit %d), want the missing RUNNER_TEMP refused", err, exitCode(err))
	}
}

func TestCheckGatesDefaultModeWritesModeOnly(t *testing.T) {
	repo, branch := checkGatesTestRepo(t, "")
	t.Chdir(repo)
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	if err := os.Symlink(gitBin, filepath.Join(bin, "git")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	output := filepath.Join(t.TempDir(), "out")
	err = checkGates(context.Background(), quietLogger(),
		env{tempDir: t.TempDir(), output: output},
		[]string{"-branch", branch, "-checks-image", "not-pinned"})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(output)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(raw); got != "mode=default\n" {
		t.Fatalf("output = %q, want only mode=default", got)
	}
}

func TestCheckGatesFailsWhenOutputCannotBeWritten(t *testing.T) {
	repo, branch := checkGatesTestRepo(t, "")
	t.Chdir(repo)
	output := filepath.Join(t.TempDir(), "missing", "out")
	err := checkGates(context.Background(), quietLogger(),
		env{tempDir: t.TempDir(), output: output},
		[]string{"-branch", branch, "-checks-image", "not-pinned"})
	if err == nil || exitCode(err) != 1 {
		t.Fatalf("err = %v (exit %d), want the failed write to fail the step", err, exitCode(err))
	}
}

func TestCheckGatesConfiguredInvalidFileWritesCheck(t *testing.T) {
	repo, branch := checkGatesTestRepo(t, `{"gates":`)
	t.Chdir(repo)
	output := filepath.Join(t.TempDir(), "out")
	err := checkGates(context.Background(), quietLogger(),
		env{tempDir: t.TempDir(), output: output},
		[]string{"-branch", branch, "-checks-image", "golang:1@sha256:" + strings.Repeat("a", 64)})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(output)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(raw); !strings.Contains(got, "mode=configured\n") || !strings.Contains(got, "failed_gate=check\n") {
		t.Fatalf("output = %q, want mode=configured and failed_gate=check", got)
	}
}

func TestCheckGatesConfiguredWritesNoneWhenGatesPass(t *testing.T) {
	repo, branch := checkGatesTestRepo(t, `{"gates":[{"name":"a","argv":["true"]}]}`)
	t.Chdir(repo)
	pinnedImagesOnPath(t)
	output := filepath.Join(t.TempDir(), "out")
	err := checkGates(context.Background(), quietLogger(),
		env{tempDir: t.TempDir(), output: output},
		[]string{"-branch", branch, "-checks-image", "golang:1@sha256:" + strings.Repeat("a", 64)})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(output)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(raw); !strings.Contains(got, "mode=configured\n") || !strings.Contains(got, "failed_gate=none\n") {
		t.Fatalf("output = %q, want mode=configured and failed_gate=none", got)
	}
}
