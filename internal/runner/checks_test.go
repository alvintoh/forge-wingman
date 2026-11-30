package runner

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const cleanGoSource = "package x\n\n// Add returns a plus b.\nfunc Add(a, b int) int {\n\treturn a + b\n}\n"

const cleanGoTest = "package x\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) {\n\tif Add(1, 2) != 3 {\n\t\tt.Fatal(\"wrong\")\n\t}\n}\n"

// initModule creates a minimal Go module at a temp directory whose gofmt, go
// vet, golangci-lint and go test all pass untouched.
func initModule(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	writeModuleFile(t, dir, "go.mod", "module example.com/x\n\ngo 1.22\n")
	writeModuleFile(t, dir, "x.go", cleanGoSource)
	writeModuleFile(t, dir, "x_test.go", cleanGoTest)
	return dir
}

func writeModuleFile(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestRunChecksPassesOnACleanModule(t *testing.T) {
	dir := initModule(t)
	gate, output, err := RunChecks(context.Background(), dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if gate != "" || output != "" {
		t.Fatalf("gate = %q, output = %q, want a clean pass", gate, output)
	}
}

func TestRunChecksNamesTheFirstFailingGate(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(dir string)
		want   string
	}{
		{"gofmt", func(dir string) {
			writeModuleFile(t, dir, "x.go", "package x\nfunc Add(a,b int) int { return a+b }\n")
		}, checkGofmt},
		{"vet", func(dir string) {
			writeModuleFile(t, dir, "x.go", "package x\n\nimport \"fmt\"\n\n// Add returns a plus b.\nfunc Add(a, b int) int {\n\treturn a + b\n}\n\n"+
				"// Bad has a printf mismatch.\nfunc Bad() {\n\tfmt.Printf(\"%d\", \"oops\")\n}\n")
		}, checkVet},
		{"golangci-lint", func(dir string) {
			writeModuleFile(t, dir, "x.go", "package x\n\nimport \"os\"\n\n// Add returns a plus b.\nfunc Add(a, b int) int {\n\treturn a + b\n}\n\n"+
				"// Bad ignores an error.\nfunc Bad() {\n\tos.Open(\"x\")\n}\n")
		}, checkLint},
		{"test", func(dir string) {
			writeModuleFile(t, dir, "x_test.go", "package x\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) {\n\tt.Fatal(\"boom\")\n}\n")
		}, checkTest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := initModule(t)
			tt.mutate(dir)
			gate, output, err := RunChecks(context.Background(), dir, nil)
			if err != nil {
				t.Fatal(err)
			}
			if gate != tt.want {
				t.Fatalf("gate = %q, want %q (output: %s)", gate, tt.want, output)
			}
			if output == "" {
				t.Fatal("no output captured for the failing gate")
			}
		})
	}
}

// TestRunChecksStopsAtTheFirstFailure is the regression test for a module
// broken at more than one gate: only the earliest — gofmt — is reported.
func TestRunChecksStopsAtTheFirstFailure(t *testing.T) {
	dir := initModule(t)
	writeModuleFile(t, dir, "x.go", "package x\nfunc Add(a,b int) int { return a+b }\n") // gofmt AND vet would both fail
	writeModuleFile(t, dir, "x_test.go", "package x\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) {\n\tt.Fatal(\"boom\")\n}\n")
	gate, _, err := RunChecks(context.Background(), dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if gate != checkGofmt {
		t.Fatalf("gate = %q, want %q", gate, checkGofmt)
	}
}

func TestRunChecksFailsClosedWhenAGateCannotRunAtAll(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "does-not-exist")
	if _, _, err := RunChecks(context.Background(), dir, nil); err == nil {
		t.Fatal("RunChecks succeeded against a directory that does not exist")
	}
}

// TestRunChecksStripsSensitiveEnvFromItsSubprocesses is the regression for
// RunChecks executing arbitrary agent-written code (an init() or TestMain)
// with the model job's full environment inherited — OPENCODE_API_KEY and the
// workload-identity credentials among it. It sets both in the test process's
// own environment, the same way the model job's steps do, and has the
// module's own test assert neither reached it: if checks.go ever stops
// filtering the subprocess environment, this module's own gate fails, which
// RunChecks reports as gate == checkTest rather than a clean pass.
func TestRunChecksStripsSensitiveEnvFromItsSubprocesses(t *testing.T) {
	t.Setenv("OPENCODE_API_KEY", "should-not-leak")
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "/should/not/leak.json")
	dir := initModule(t)
	writeModuleFile(t, dir, "leak_test.go", `package x

import (
	"os"
	"testing"
)

func TestNoSecretLeaked(t *testing.T) {
	for _, k := range []string{"OPENCODE_API_KEY", "GOOGLE_APPLICATION_CREDENTIALS"} {
		if v := os.Getenv(k); v != "" {
			t.Fatalf("%s leaked into the check subprocess: %q", k, v)
		}
	}
}
`)
	gate, output, err := RunChecks(context.Background(), dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if gate != "" {
		t.Fatalf("gate = %q, output = %q, want a clean pass with the secrets stripped", gate, output)
	}
}

func TestTouchesWeb(t *testing.T) {
	tests := []struct {
		name    string
		changed []string
		want    bool
	}{
		{"a file under web", []string{"internal/a.go", "web/src/app.tsx"}, true},
		{"the web directory itself", []string{"web"}, true},
		{"a sibling whose name begins with web", []string{"webx/app.tsx", "internal/web.go"}, false},
		{"nothing changed", nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := touchesWeb(tt.changed); got != tt.want {
				t.Fatalf("touchesWeb(%q) = %v, want %v", tt.changed, got, tt.want)
			}
		})
	}
}

// TestRunChecksRunsTheWebStepsOnTheHostOnlyWhenTheDiffTouchesWeb holds the
// no-container path to the same gate set the container runs: with a diff that
// touches web the web job's steps run there with the bun on PATH, one step's
// failure is named as itself, and a diff that does not touch web runs none.
func TestRunChecksRunsTheWebStepsOnTheHostOnlyWhenTheDiffTouchesWeb(t *testing.T) {
	t.Run("a diff that does not touch web", func(t *testing.T) {
		bun := fakeBun(t, filepath.Join(t.TempDir(), "bun"))
		t.Setenv("PATH", filepath.Dir(bun)+string(os.PathListSeparator)+os.Getenv("PATH"))

		gate, output, err := RunChecks(context.Background(), initWebModule(t), []string{"internal/runner/checks.go"})
		if err != nil || gate != "" {
			t.Fatalf("RunChecks = %q, %q, %v, want a clean pass", gate, output, err)
		}
		if _, err := os.Stat(bunLog(bun)); !os.IsNotExist(err) {
			t.Errorf("bun ran for a diff that does not touch web: %v", err)
		}
	})

	t.Run("a diff that touches web", func(t *testing.T) {
		bun := fakeBun(t, filepath.Join(t.TempDir(), "bun"))
		t.Setenv("PATH", filepath.Dir(bun)+string(os.PathListSeparator)+os.Getenv("PATH"))
		dir := initWebModule(t)

		gate, output, err := RunChecks(context.Background(), dir, webTouched)
		if err != nil || gate != "" {
			t.Fatalf("RunChecks = %q, %q, %v, want a clean pass", gate, output, err)
		}
		var commands []string
		for _, call := range bunCalls(t, bun) {
			if call[0] != bun {
				t.Errorf("a web step ran as %q, want the bun on PATH", call[0])
			}
			if call[1] != filepath.Join(dir, webDir) {
				t.Errorf("a web step ran in %q, want the web directory", call[1])
			}
			commands = append(commands, filepath.Base(call[0])+" "+strings.Join(call[2:], " "))
		}
		want := []string{"bun install --frozen-lockfile", "bun run lint", "bun run fmt:check", "bun run build"}
		if !slices.Equal(commands, want) {
			t.Fatalf("the web steps ran %q, want %q", commands, want)
		}

		bunFails(t, bun, "fmt:check")
		gate, output, err = RunChecks(context.Background(), dir, webTouched)
		if err != nil {
			t.Fatal(err)
		}
		if gate != checkWebFmtCheck || output == "" {
			t.Fatalf("gate = %q, output = %q, want %q with its output", gate, output, checkWebFmtCheck)
		}
	})
}

func TestCheckEnvNamesExcludeTheModelJobsSecretsButKeepTheGoToolchain(t *testing.T) {
	got := filterEnv([]string{
		"OPENCODE_API_KEY=k",
		"GOOGLE_APPLICATION_CREDENTIALS=/tmp/creds.json",
		"GOOGLE_GHA_CREDS_PATH=/tmp/creds.json",
		"PATH=/usr/bin",
		"GOPATH=/home/runner/go",
	}, checkEnvNames)
	joined := strings.Join(got, "\n")
	for _, withheld := range []string{"OPENCODE_API_KEY", "GOOGLE_APPLICATION_CREDENTIALS", "GOOGLE_GHA_CREDS_PATH"} {
		if strings.Contains(joined, withheld) {
			t.Fatalf("checkEnvNames allows %s through: %v", withheld, got)
		}
	}
	for _, kept := range []string{"PATH=/usr/bin", "GOPATH=/home/runner/go"} {
		if !slices.Contains(got, kept) {
			t.Fatalf("checkEnvNames dropped %s: %v", kept, got)
		}
	}
}

func TestRunChecksFailsClosedWithoutBunForADiffThatTouchesWeb(t *testing.T) {
	dir := initWebModule(t)
	real := lookPath
	lookPath = func(name string) (string, error) {
		if name == "bun" {
			return "", exec.ErrNotFound
		}
		return real(name)
	}
	t.Cleanup(func() { lookPath = real })

	gate, _, err := RunChecks(context.Background(), dir, webTouched)
	if err == nil || !strings.Contains(err.Error(), checkWebInstall) {
		t.Fatalf("RunChecks = %q, %v, want an error naming %s", gate, err, checkWebInstall)
	}
}

func TestRunFormatFixesGofmtInPlaceAndRunsBunsFmtScriptInWeb(t *testing.T) {
	t.Run("gofmt", func(t *testing.T) {
		dir := initModule(t)
		writeModuleFile(t, dir, "x.go", "package x\nfunc Add(a,b int) int { return a+b }\n")

		if err := RunFormat(context.Background(), dir, checkGofmt); err != nil {
			t.Fatal(err)
		}
		if failed, output, err := runGofmt(context.Background(), dir); err != nil || failed {
			t.Fatalf("gofmt still lists %q after RunFormat, err %v", output, err)
		}
	})

	t.Run("web-fmt-check", func(t *testing.T) {
		bun := fakeBun(t, filepath.Join(t.TempDir(), "bun"))
		t.Setenv("PATH", filepath.Dir(bun)+string(os.PathListSeparator)+os.Getenv("PATH"))
		dir := initWebModule(t)

		if err := RunFormat(context.Background(), dir, checkWebFmtCheck); err != nil {
			t.Fatal(err)
		}
		calls := bunCalls(t, bun)
		if len(calls) != 1 || calls[0][1] != filepath.Join(dir, webDir) || strings.Join(calls[0][2:], " ") != "run fmt" {
			t.Fatalf("bun ran %v, want one `run fmt` in the web directory", calls)
		}

		bunFails(t, bun, "fmt")
		if err := RunFormat(context.Background(), dir, checkWebFmtCheck); err != nil {
			t.Fatalf("RunFormat = %v, want nil for a formatter that exits non-zero", err)
		}
	})

	t.Run("a gofmt that exits non-zero on a syntax error", func(t *testing.T) {
		dir := initModule(t)
		writeModuleFile(t, dir, "x.go", "package x\nfunc (\n")

		if err := RunFormat(context.Background(), dir, checkGofmt); err != nil {
			t.Fatalf("RunFormat = %v, want nil: the gate's re-check reports the syntax error", err)
		}
	})

	t.Run("a bun that cannot be found", func(t *testing.T) {
		real := lookPath
		lookPath = func(string) (string, error) { return "", exec.ErrNotFound }
		t.Cleanup(func() { lookPath = real })

		if err := RunFormat(context.Background(), initWebModule(t), checkWebFmtCheck); err == nil {
			t.Fatal("RunFormat = nil, want an error for a formatter that could not be run")
		}
	})
}

func TestRunFormatRefusesAGateNoFormatterFixes(t *testing.T) {
	if err := RunFormat(context.Background(), initModule(t), checkVet); err == nil {
		t.Fatal("RunFormat accepted a gate no formatter fixes")
	}
}

// TestRunRepairGatesPassesOnACleanModule is the resolved rebase that may be
// handed back: gofmt, vet, the build and the package tests all pass.
func TestRunRepairGatesPassesOnACleanModule(t *testing.T) {
	gate, output, err := RunRepairGates(context.Background(), initModule(t))
	if err != nil {
		t.Fatal(err)
	}
	if gate != "" || output != "" {
		t.Fatalf("gate = %q, output = %q, want a clean pass", gate, output)
	}
}

func TestRunRepairGatesNamesTheFailingGate(t *testing.T) {
	tests := []struct {
		name       string
		mutate     func(dir string)
		want       string
		wantOutput string
	}{
		{"gofmt", func(dir string) {
			writeModuleFile(t, dir, "x.go", "package x\nfunc Add(a,b int) int { return a+b }\n")
		}, checkGofmt, "x.go"},
		{"vet", func(dir string) {
			writeModuleFile(t, dir, "x.go", "package x\n\nimport \"fmt\"\n\n// Add returns a plus b.\nfunc Add(a, b int) int {\n\treturn a + b\n}\n\n"+
				"// Bad has a printf mismatch.\nfunc Bad() {\n\tfmt.Printf(\"%d\", \"oops\")\n}\n")
		}, checkVet, "x.go"},
		{"test", func(dir string) {
			writeModuleFile(t, dir, "x_test.go", "package x\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) {\n\tt.Fatal(\"boom\")\n}\n")
		}, checkTest, "boom"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := initModule(t)
			tt.mutate(dir)
			gate, output, err := RunRepairGates(context.Background(), dir)
			if err != nil {
				t.Fatal(err)
			}
			if gate != tt.want {
				t.Fatalf("gate = %q, want %q (output: %s)", gate, tt.want, output)
			}
			if !strings.Contains(output, tt.wantOutput) {
				t.Fatalf("output = %q, want the failing %s named", output, tt.want)
			}
		})
	}
}

// TestRunRepairGatesRunsTheBuildGate is what a compile error cannot prove on its
// own — vet usually reports it first — so the gate is made to fail itself.
func TestRunRepairGatesRunsTheBuildGate(t *testing.T) {
	orig := repairGates
	t.Cleanup(func() { repairGates = orig })
	repairGates = []struct {
		gate string
		bin  string
		args []string
	}{
		{checkVet, "go", []string{"vet", "./..."}},
		{checkBuild, "go", []string{"env", "-not-a-flag"}},
		{checkTest, "go", []string{"test", "./..."}},
	}
	gate, _, err := RunRepairGates(context.Background(), initModule(t))
	if err != nil {
		t.Fatal(err)
	}
	if gate != checkBuild {
		t.Fatalf("gate = %q, want %q", gate, checkBuild)
	}
}

// TestRepairGatesRunVetTheBuildAndTheTestsInOrder pins the production table the
// gate loop reads, which the build-gate test above replaces.
func TestRepairGatesRunVetTheBuildAndTheTestsInOrder(t *testing.T) {
	var got []string
	for _, g := range repairGates {
		got = append(got, g.gate+": "+g.bin+" "+strings.Join(g.args, " "))
	}
	want := []string{"vet: go vet ./...", "build: go build ./...", "test: go test ./..."}
	if !slices.Equal(got, want) {
		t.Fatalf("repair gates = %q, want %q", got, want)
	}
}
