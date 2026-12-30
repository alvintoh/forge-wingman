package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestParseChecksConfigDefaultsDirAndAcceptsAFile(t *testing.T) {
	cfg, err := ParseChecksConfig([]byte(`{"gates":[{"name":"test","argv":["bun","test"]},{"name":"build","argv":["go","build","./..."],"dir":"web"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Gates) != 2 || cfg.Gates[0].Dir != "." || cfg.Gates[1].Dir != "web" {
		t.Fatalf("gates = %+v, want two gates with dirs . and web", cfg.Gates)
	}
}

func TestParseChecksConfigAllowsLeavingGatesOut(t *testing.T) {
	cfg, err := ParseChecksConfig([]byte(`{"protected":["infra/main.tf"]}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Gates) != 0 || !slices.Equal(cfg.Protected, []string{"infra/main.tf"}) {
		t.Fatalf("cfg = %+v, want the protected list and no configured gates", cfg)
	}
}

func TestParseChecksConfigAcceptsEveryLimitAtItsBound(t *testing.T) {
	base := `{"gates":[{"name":"a","argv":["true"]}]}`
	atSize := []byte(base + strings.Repeat(" ", maxChecksConfigBytes-len(base)))
	if len(atSize) != maxChecksConfigBytes {
		t.Fatalf("fixture is %d bytes, want %d", len(atSize), maxChecksConfigBytes)
	}
	if cfg, err := ParseChecksConfig(atSize); err != nil || len(cfg.Gates) != 1 {
		t.Fatalf("a file at the size limit = %+v, %v; want accepted", cfg, err)
	}
	var gates []string
	for i := range maxChecksGates {
		gates = append(gates, fmt.Sprintf(`{"name":"g%d","argv":["true"]}`, i))
	}
	if cfg, err := ParseChecksConfig([]byte(`{"gates":[` + strings.Join(gates, ",") + `]}`)); err != nil || len(cfg.Gates) != maxChecksGates {
		t.Fatalf("a file at the gate limit = %d gates, %v; want %d accepted", len(cfg.Gates), err, maxChecksGates)
	}
	var argv []string
	for range maxGateArgv {
		argv = append(argv, `"x"`)
	}
	if cfg, err := ParseChecksConfig([]byte(`{"gates":[{"name":"a","argv":[` + strings.Join(argv, ",") + `]}]}`)); err != nil || len(cfg.Gates[0].Argv) != maxGateArgv {
		t.Fatalf("a gate at the argv limit = %v, %v; want %d strings accepted", cfg, err, maxGateArgv)
	}
	long := strings.Repeat("a", maxGateArgChars)
	if cfg, err := ParseChecksConfig([]byte(`{"gates":[{"name":"a","argv":["` + long + `"]}]}`)); err != nil || len(cfg.Gates[0].Argv[0]) != maxGateArgChars {
		t.Fatalf("an argv at the character limit = %v, %v; want %d accepted", cfg, err, maxGateArgChars)
	}
}

func TestParseChecksConfigRejectsEmptyAndOversizeInput(t *testing.T) {
	if _, err := ParseChecksConfig(nil); !errors.Is(err, ErrChecksConfigInvalid) {
		t.Fatalf("ParseChecksConfig(nil) = %v, want ErrChecksConfigInvalid", err)
	}
	if _, err := ParseChecksConfig([]byte{}); !errors.Is(err, ErrChecksConfigInvalid) {
		t.Fatalf("ParseChecksConfig(empty) = %v, want ErrChecksConfigInvalid", err)
	}
	if _, err := ParseChecksConfig(bytes.Repeat([]byte(" "), maxChecksConfigBytes+1)); !errors.Is(err, ErrChecksConfigInvalid) || !strings.Contains(err.Error(), "16384") {
		t.Fatalf("ParseChecksConfig(over maxChecksConfigBytes) = %v, want the size error", err)
	}
}

func TestParseChecksConfigRejectsInvalidFiles(t *testing.T) {
	var manyGates []string
	for i := range maxChecksGates + 1 {
		manyGates = append(manyGates, fmt.Sprintf(`{"name":"g%d","argv":["true"]}`, i))
	}
	var manyArgv []string
	for range maxGateArgv + 1 {
		manyArgv = append(manyArgv, `"x"`)
	}
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{"over the size limit", `{"gates":[{"name":"a","argv":["true"]}]}` + strings.Repeat(" ", maxChecksConfigBytes), "16384"},
		{"malformed JSON", `{"gates":`, "invalid JSON"},
		{"trailing data", `{"gates":[{"name":"a","argv":["true"]}]} {}`, "trailing data"},
		{"unknown field", `{"gates":[{"name":"a","argv":["true"]}],"extra":1}`, "unknown field"},
		{"case-variant top key", `{"Gates":[{"name":"a","argv":["true"]}]}`, "unknown field"},
		{"case-variant gate key", `{"gates":[{"Name":"a","argv":["true"]}]}`, "unknown field"},
		{"case-variant argv", `{"gates":[{"name":"a","ARGV":["true"]}]}`, "unknown field"},
		{"duplicate case-variant key", `{"gates":[{"name":"a","argv":["true"]}],"Gates":[]}`, "unknown field"},
		{"nested unknown field", `{"gates":[{"name":"a","argv":["true"],"timeout":1}]}`, "unknown field"},
		{"no gates", `{"gates":[]}`, "1 to 10"},
		{"gates is not an array", `{"gates":{}}`, "gates: json"},
		{"a gate entry is not JSON-unmarshalable", `{"gates":[5]}`, "gate 0: invalid JSON"},
		{"a gate entry is null", `{"gates":[null]}`, "must be an object"},
		{"a gate name is not a string", `{"gates":[{"name":5,"argv":["true"]}]}`, "gate 0: name:"},
		{"a gate dir is not a string", `{"gates":[{"name":"a","argv":["true"],"dir":5}]}`, "dir: json"},
		{"services without gates", `{"services":["postgres"]}`, "services needs gates"},
		{"setup without gates", `{"setup":{"argv":["make"]}}`, "setup needs gates"},
		{"format without gates", `{"format":{"argv":["make"]}}`, "format needs gates"},
		{"generate without gates", `{"generate":{"argv":["make"]},"generated":["*_gen.go"]}`, "generate needs gates"},
		{"too many gates", `{"gates":[` + strings.Join(manyGates, ",") + `]}`, "1 to 10"},
		{"bad gate name", `{"gates":[{"name":"Bad","argv":["true"]}]}`, "name"},
		{"reserved name none", `{"gates":[{"name":"none","argv":["true"]}]}`, "reserved"},
		{"reserved name check", `{"gates":[{"name":"check","argv":["true"]}]}`, "reserved"},
		{"reserved name unfinished", `{"gates":[{"name":"unfinished","argv":["true"]}]}`, "reserved"},
		{"reserved name generate", `{"gates":[{"name":"generate","argv":["true"]}]}`, "reserved"},
		{"duplicate gate name", `{"gates":[{"name":"a","argv":["true"]},{"name":"a","argv":["false"]}]}`, "unique"},
		{"empty argv", `{"gates":[{"name":"a","argv":[]}]}`, "argv"},
		{"too many argv", `{"gates":[{"name":"a","argv":[` + strings.Join(manyArgv, ",") + `]}]}`, "argv"},
		{"empty argv item", `{"gates":[{"name":"a","argv":[""]}]}`, "argv"},
		{"long argv item", `{"gates":[{"name":"a","argv":["` + strings.Repeat("a", maxGateArgChars+1) + `"]}]}`, "argv"},
		{"argv item with a NUL", `{"gates":[{"name":"a","argv":["true","x\u0000y"]}]}`, "NUL"},
		{"absolute dir", `{"gates":[{"name":"a","argv":["true"],"dir":"/tmp"}]}`, "dir"},
		{"escaping dir", `{"gates":[{"name":"a","argv":["true"],"dir":"../x"}]}`, "dir"},
		{"empty dir", `{"gates":[{"name":"a","argv":["true"],"dir":""}]}`, "dir"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := ParseChecksConfig([]byte(tt.raw)); !errors.Is(err, ErrChecksConfigInvalid) || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want a checks-config-invalid naming %q", err, tt.want)
			}
		})
	}
}

func TestLoadChecksConfigReadsAFileAtTheSizeLimit(t *testing.T) {
	repo := initRepo(t)
	base := `{"protected":["infra/main.tf"]}`
	raw := base + strings.Repeat(" ", maxChecksConfigBytes-len(base))
	commitChecksFile(t, repo, raw)
	cfg, err := LoadChecksConfig(context.Background(), repo)
	if err != nil || cfg == nil {
		t.Fatalf("LoadChecksConfig at the size limit = %+v, %v; want accepted", cfg, err)
	}
	if !slices.Equal(cfg.Protected, []string{"infra/main.tf"}) {
		t.Fatalf("protected = %q, want the listed path", cfg.Protected)
	}
	if _, err := ParseChecksConfig([]byte(raw)); err != nil {
		t.Fatalf("ParseChecksConfig at the size limit = %v; want accepted", err)
	}
}

func TestLoadChecksConfigReadsTheStartingCommitNotTheWorktree(t *testing.T) {
	repo := initRepo(t)
	cfg, err := LoadChecksConfig(context.Background(), repo)
	if err != nil || cfg != nil {
		t.Fatalf("absent file = %+v, %v; want nil, nil", cfg, err)
	}
	writeRepoFile(t, repo, ChecksConfigPath, `{"gates":[{"name":"main-gate","argv":["true"]}]}`)
	mustGit(t, repo, "add", ChecksConfigPath)
	mustGit(t, repo, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "checks")
	writeRepoFile(t, repo, ChecksConfigPath, `{"gates":[{"name":"worktree-gate","argv":["false"]}]}`)
	cfg, err = LoadChecksConfig(context.Background(), repo)
	if err != nil || cfg == nil || len(cfg.Gates) != 1 || cfg.Gates[0].Name != "main-gate" {
		t.Fatalf("loaded %+v, %v; want the starting commit's main-gate", cfg, err)
	}
}

// TestLoadChecksConfigRefusesAParentThatIsNotADirectory covers a .wingman git
// lists nothing below, which would otherwise read as a repository with no file.
func TestLoadChecksConfigRefusesAParentThatIsNotADirectory(t *testing.T) {
	tests := []struct {
		name   string
		create func(repo string) error
	}{
		{"a symlinked directory", func(repo string) error {
			if err := os.Mkdir(filepath.Join(repo, "real"), 0o700); err != nil {
				return err
			}
			if err := os.WriteFile(filepath.Join(repo, "real", "checks.json"), []byte(`{"gates":[{"name":"a","argv":["true"]}]}`), 0o600); err != nil {
				return err
			}
			return os.Symlink("real", filepath.Join(repo, ".wingman"))
		}},
		{"a file", func(repo string) error { return os.WriteFile(filepath.Join(repo, ".wingman"), nil, 0o600) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := initRepo(t)
			if err := tt.create(repo); err != nil {
				t.Fatal(err)
			}
			mustGit(t, repo, "add", "-A")
			mustGit(t, repo, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "wingman")
			cfg, err := LoadChecksConfig(context.Background(), repo)
			if !errors.Is(err, ErrChecksConfigInvalid) || !strings.Contains(err.Error(), "not a directory") {
				t.Fatalf("LoadChecksConfig = %+v, %v; want checks-config-invalid", cfg, err)
			}
		})
	}
}

func TestSafeGateDirRefusesADirTheBranchChanged(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "apps", "web"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "file"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for link, target := range map[string]string{"inside": "apps", "outside": t.TempDir()} {
		if err := os.Symlink(target, filepath.Join(root, link)); err != nil {
			t.Fatal(err)
		}
	}
	for dir, want := range map[string]string{
		".": "", "apps/web": "",
		"gone": "is missing", "apps/gone": "is missing", "file": "not a directory", "file/x": "not a directory",
		"inside": "symlink", "inside/web": "symlink", "outside": "symlink", "../x": "outside the repository", "": "non-empty",
	} {
		got, err := safeGateDir(root, dir)
		if want == "" {
			if err != nil || got != filepath.Join(root, dir) {
				t.Errorf("safeGateDir(%q) = %q, %v; want it accepted", dir, got, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("safeGateDir(%q) = %q, %v; want an error naming %q", dir, got, err, want)
		}
	}
}

// TestOnlyAConfiguredRoundGetsTheRoundBudget reads the deadline the check runner
// is given: a round with configured gates gets the round's own budget, and the
// default gates — with no checks file or one naming no gates — what the run has
// left before its commit reserve.
func TestOnlyAConfiguredRoundGetsTheRoundBudget(t *testing.T) {
	if worst := nfr1BuildBudget + configuredRoundBudget + nfr1CommitReserve; configuredRoundBudget <= 0 || worst > nfr1RunCap {
		t.Fatalf("a round started at the build budget's end leaves the run at %s, over its %s cap", worst, nfr1RunCap)
	}
	for _, tt := range []struct {
		name string
		file string
		want bool
	}{
		{"configured gates", `{"gates":[{"name":"a","argv":["true"]}]}`, true},
		{"gateless checks file", `{"protected":["infra/main.tf"]}`, false},
		{"no checks file", "", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			repo := initRepo(t)
			if tt.file != "" {
				commitChecksFile(t, repo, tt.file)
			}
			deps, _, _ := testDeps(validObjects(), &fakeAgent{edit: edit("version.go", "package x\n")})
			ran := false
			deps.Checks = func(ctx context.Context, _ string, _ []string) (string, string, error) {
				ran = true
				deadline, ok := ctx.Deadline()
				want := nfr1RunCap - nfr1CommitReserve
				if tt.want {
					want = configuredRoundBudget
				}
				if left := time.Until(deadline); !ok || left > want || left < want-time.Minute {
					t.Errorf("configured %v: deadline in %s (set %v), want %s", tt.want, left, ok, want)
				}
				return "", "", nil
			}
			if _, err := Build(context.Background(), deps, testConfig(t, repo)); err != nil {
				t.Fatal(err)
			}
			if !ran {
				t.Error("the checks never ran")
			}
		})
	}
}

func TestRunChecksRunsOnlyConfiguredGatesInOrderWithoutAShell(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "shell-ran")
	cfg := &ChecksConfig{Gates: []CheckGate{
		{Name: "first", Argv: []string{"echo", "a; touch " + marker}, Dir: "."},
		{Name: "second", Argv: []string{"false"}, Dir: "."},
		{Name: "third", Argv: []string{"true"}, Dir: "."},
	}}
	gate, _, err := RunChecks(withChecksConfig(context.Background(), cfg), dir, []string{"a.go"})
	if err != nil {
		t.Fatal(err)
	}
	if gate != "second" {
		t.Fatalf("gate = %q, want second", gate)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("stat(%s) = %v; argv ran through a shell", marker, err)
	}
}

func TestBuildStopsBeforeTheAgentWhenTheChecksFileIsInvalid(t *testing.T) {
	repo := initRepo(t)
	writeRepoFile(t, repo, ChecksConfigPath, `{"gates":[{"name":"Bad","argv":["true"]}]}`)
	mustGit(t, repo, "add", ChecksConfigPath)
	mustGit(t, repo, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "checks")
	agent := &fakeAgent{}
	deps, _, reported := testDeps(validObjects(), agent)
	var logs bytes.Buffer
	deps.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	_, err := Build(context.Background(), deps, testConfig(t, repo))
	var stop *StopError
	if !errors.As(err, &stop) || stop.Reason != StopChecksConfigInvalid {
		t.Fatalf("Build = %v, want a checks-config-invalid stop", err)
	}
	if agent.calls != 0 {
		t.Fatalf("agent ran %d times, want 0", agent.calls)
	}
	if sum := reported.last(t); sum.Outcome != OutcomeStopped || sum.StopReason != StopChecksConfigInvalid {
		t.Fatalf("summary = %s/%s, want stopped/checks-config-invalid", sum.Outcome, sum.StopReason)
	}
	if out := logs.String(); !strings.Contains(out, "checks-config-invalid") || !strings.Contains(out, "name") {
		t.Fatalf("logs = %s, want checks-config-invalid naming the broken name rule", out)
	}
}

func TestBuildUsesTheStartingCommitsChecksConfigThoughTheAgentEditsIt(t *testing.T) {
	repo := initRepo(t)
	mainCfg := `{"gates":[{"name":"main-gate","argv":["sh","-c","echo main >> gate-ran"]}]}`
	branchCfg := `{"gates":[{"name":"branch-gate","argv":["sh","-c","echo branch >> gate-ran"]}]}`
	writeRepoFile(t, repo, ChecksConfigPath, mainCfg)
	mustGit(t, repo, "add", ChecksConfigPath)
	mustGit(t, repo, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "checks")
	agent := &fakeAgent{edit: func(dir string) error {
		return os.WriteFile(filepath.Join(dir, ChecksConfigPath), []byte(branchCfg), 0o600)
	}}
	deps, _, _ := testDeps(validObjects(), agent)
	deps.Checks = RunChecks
	c := testConfig(t, repo)
	if _, err := Build(context.Background(), deps, c); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(c.TempDir, "wt", "gate-ran"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "main") || strings.Contains(string(got), "branch") {
		t.Fatalf("gates ran %q, want only the starting commit's main gate", got)
	}
}

func TestBuildStopsAsInfraWhenTheChecksConfigCannotBeRead(t *testing.T) {
	deps, _, reported := testDeps(validObjects(), &fakeAgent{})
	var logs bytes.Buffer
	deps.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	_, err := Build(context.Background(), deps, testConfig(t, t.TempDir()))
	var stop *StopError
	if !errors.As(err, &stop) || stop.Outcome != OutcomeInfraFailure || stop.Reason != StopWorktree {
		t.Fatalf("Build = %v, want an infra-failure worktree stop for an unreadable starting commit", err)
	}
	if sum := reported.last(t); sum.Outcome != OutcomeInfraFailure || sum.StopReason != StopWorktree {
		t.Fatalf("summary = %s/%s, want infra-failure/worktree", sum.Outcome, sum.StopReason)
	}
	if strings.Contains(logs.String(), "checks-config-invalid") {
		t.Fatalf("logs = %s, want a git read failure not reported as checks-config-invalid", logs.String())
	}
}

func TestPlanStageStopsBeforeTheAgentWhenTheChecksFileIsInvalid(t *testing.T) {
	agent := &fakeAgent{}
	deps, c := planStageDeps(t, agent)
	writeRepoFile(t, c.Repo, ChecksConfigPath, `{"gates":[]}`)
	mustGit(t, c.Repo, "add", ChecksConfigPath)
	mustGit(t, c.Repo, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "checks")
	var logs bytes.Buffer
	deps.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	_, err := PlanStage(context.Background(), deps, c)
	var stop *StopError
	if !errors.As(err, &stop) || stop.Reason != StopChecksConfigInvalid {
		t.Fatalf("PlanStage = %v, want a checks-config-invalid stop", err)
	}
	if agent.calls != 0 {
		t.Fatalf("agent ran %d times, want 0", agent.calls)
	}
	if out := logs.String(); !strings.Contains(out, "checks-config-invalid") || !strings.Contains(out, "gates") {
		t.Fatalf("logs = %s, want checks-config-invalid naming the gates rule", out)
	}
}

func TestPlanStageStopsAsInfraWhenTheChecksConfigCannotBeRead(t *testing.T) {
	agent := &fakeAgent{}
	deps, c := planStageDeps(t, agent)
	c.Repo = t.TempDir()
	var logs bytes.Buffer
	deps.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	_, err := PlanStage(context.Background(), deps, c)
	var stop *StopError
	if !errors.As(err, &stop) || stop.Outcome != OutcomeInfraFailure || stop.Reason != StopWorktree {
		t.Fatalf("PlanStage = %v, want an infra-failure worktree stop for an unreadable starting commit", err)
	}
	if strings.Contains(logs.String(), "checks-config-invalid") {
		t.Fatalf("logs = %s, want the git read failure not reported as checks-config-invalid", logs.String())
	}
}

func TestWithChecksConfigKeepsTheContextWhenThereIsNoConfig(t *testing.T) {
	ctx := context.Background()
	if got := withChecksConfig(ctx, nil); got != ctx {
		t.Fatal("withChecksConfig wrapped a context for a nil config")
	}
	cfg := &ChecksConfig{Gates: []CheckGate{{Name: "a", Argv: []string{"true"}, Dir: "."}}}
	if got := checksConfigFrom(withChecksConfig(ctx, cfg)); got != cfg {
		t.Fatalf("checksConfigFrom = %+v, want the carried config", got)
	}
}

func TestRunChecksConfiguredGateErrors(t *testing.T) {
	dir := t.TempDir()
	t.Run("a gate whose binary cannot start", func(t *testing.T) {
		cfg := &ChecksConfig{Gates: []CheckGate{{Name: "missing", Argv: []string{filepath.Join(dir, "no-such-binary")}, Dir: "."}}}
		gate, _, err := RunChecks(withChecksConfig(context.Background(), cfg), dir, nil)
		if err == nil || !strings.Contains(err.Error(), "running missing") {
			t.Fatalf("RunChecks = %q, %v; want an error naming running missing", gate, err)
		}
	})
	t.Run("empty argv", func(t *testing.T) {
		cfg := &ChecksConfig{Gates: []CheckGate{{Name: "empty", Dir: "."}}}
		if _, _, err := RunChecks(withChecksConfig(context.Background(), cfg), dir, nil); err == nil || !strings.Contains(err.Error(), "has no argv") {
			t.Fatalf("RunChecks = %v, want an empty argv refused", err)
		}
	})
	t.Run("symlinked dir outside the worktree", func(t *testing.T) {
		root := t.TempDir()
		outside := t.TempDir()
		if err := os.Symlink(outside, filepath.Join(root, "escape")); err != nil {
			t.Fatal(err)
		}
		cfg := &ChecksConfig{Gates: []CheckGate{{Name: "escape", Argv: []string{"true"}, Dir: "escape"}}}
		gate, output, err := RunChecks(withChecksConfig(context.Background(), cfg), root, nil)
		if err != nil || gate != "escape" || !strings.Contains(output, "symlink") {
			t.Fatalf("RunChecks = %q, %q, %v; want the symlinked gate failing with why", gate, output, err)
		}
	})
	t.Run("the round's deadline", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		cfg := &ChecksConfig{Gates: []CheckGate{{Name: "slow", Argv: []string{"sleep", "30"}, Dir: "."}}}
		gate, output, err := RunChecks(withChecksConfig(ctx, cfg), dir, nil)
		if err != nil || gate != "slow" || !strings.Contains(output, "slow stopped") {
			t.Fatalf("RunChecks = %q, %q, %v; want the slow gate failing", gate, output, err)
		}
	})
	t.Run("a deadline already spent", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 0)
		defer cancel()
		cfg := &ChecksConfig{Gates: []CheckGate{{Name: "late", Argv: []string{"true"}, Dir: "."}}}
		if gate, _, err := RunChecks(withChecksConfig(ctx, cfg), dir, nil); err != nil || gate != "late" {
			t.Fatalf("RunChecks = %q, %v; want the gate that could not start failing", gate, err)
		}
	})
	t.Run("no gates runs the default gates", func(t *testing.T) {
		dir := initModule(t)
		writeModuleFile(t, dir, "x.go", "package x\nfunc Add(a,b int) int { return a+b }\n")
		gate, _, err := RunChecks(withChecksConfig(context.Background(), &ChecksConfig{}), dir, nil)
		if err != nil || gate != checkGofmt {
			t.Fatalf("RunChecks = %q, %v; want the default gofmt gate", gate, err)
		}
	})
}

func fakeChecksGit(t *testing.T, script string) {
	t.Helper()
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\n"+script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
}

func TestLoadChecksConfigClassifiesGitFailures(t *testing.T) {
	tests := []struct {
		name     string
		setup    func(t *testing.T) string
		invalid  bool
		wantText string
		forbid   string
	}{
		{"not a git repository", func(t *testing.T) string { return t.TempDir() }, false, "reading the starting commit", ""},
		{"empty repository with no HEAD", func(t *testing.T) string {
			repo := t.TempDir()
			mustGit(t, repo, "init", "-q", "-b", "main")
			return repo
		}, false, "reading the starting commit", ""},
		{"git missing", func(t *testing.T) string {
			t.Setenv("PATH", t.TempDir())
			return t.TempDir()
		}, false, "finding git", ""},
		{"ls-tree fails", func(t *testing.T) string {
			fakeChecksGit(t, "exit 1\n")
			return t.TempDir()
		}, false, "reading the starting commit", ""},
		{"cat-file type fails", func(t *testing.T) string {
			fakeChecksGit(t, "case \"$*\" in *ls-tree*checks.json) echo .wingman/checks.json;; *ls-tree*) echo 040000 tree 1 .wingman;; *) exit 1;; esac\n")
			return t.TempDir()
		}, false, "reading the starting commit", ""},
		{"not a blob", func(t *testing.T) string {
			fakeChecksGit(t, "case \"$*\" in *ls-tree*checks.json) echo .wingman/checks.json;; *ls-tree*) echo 040000 tree 1 .wingman;; *\"cat-file -t\"*) echo tree;; *) exit 1;; esac\n")
			return t.TempDir()
		}, true, "not a file", ""},
		{"cat-file size fails", func(t *testing.T) string {
			fakeChecksGit(t, "case \"$*\" in *ls-tree*checks.json) echo .wingman/checks.json;; *ls-tree*) echo 040000 tree 1 .wingman;; *\"cat-file -t\"*) echo blob;; *) exit 1;; esac\n")
			return t.TempDir()
		}, false, "exit status", " size:"},
		{"size is not a number", func(t *testing.T) string {
			fakeChecksGit(t, "case \"$*\" in *ls-tree*checks.json) echo .wingman/checks.json;; *ls-tree*) echo 040000 tree 1 .wingman;; *\"cat-file -t\"*) echo blob;; *\"cat-file -s\"*) echo nope;; *) exit 1;; esac\n")
			return t.TempDir()
		}, false, "size", ""},
		{"over the size limit", func(t *testing.T) string {
			fakeChecksGit(t, "case \"$*\" in *ls-tree*checks.json) echo .wingman/checks.json;; *ls-tree*) echo 040000 tree 1 .wingman;; *\"cat-file -t\"*) echo blob;; *\"cat-file -s\"*) echo 16385;; *) exit 1;; esac\n")
			return t.TempDir()
		}, true, "16384", ""},
		{"blob read fails", func(t *testing.T) string {
			fakeChecksGit(t, "case \"$*\" in *ls-tree*checks.json) echo .wingman/checks.json;; *ls-tree*) echo 040000 tree 1 .wingman;; *\"cat-file -t\"*) echo blob;; *\"cat-file -s\"*) echo 10;; *) exit 1;; esac\n")
			return t.TempDir()
		}, false, "reading the starting commit", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := tt.setup(t)
			_, err := LoadChecksConfig(context.Background(), repo)
			if err == nil || !strings.Contains(err.Error(), tt.wantText) {
				t.Fatalf("LoadChecksConfig = %v, want an error naming %q", err, tt.wantText)
			}
			if tt.forbid != "" && strings.Contains(err.Error(), tt.forbid) {
				t.Fatalf("LoadChecksConfig = %v, must not name %q", err, tt.forbid)
			}
			if got := errors.Is(err, ErrChecksConfigInvalid); got != tt.invalid {
				t.Fatalf("errors.Is(err, ErrChecksConfigInvalid) = %v, want %v", got, tt.invalid)
			}
		})
	}
}

func commitChecksFile(t *testing.T, repo, content string) {
	t.Helper()
	writeRepoFile(t, repo, ChecksConfigPath, content)
	mustGit(t, repo, "add", ChecksConfigPath)
	mustGit(t, repo, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "checks")
}

func TestBuildNamesAConfiguredFailingGateInPromptsAndLoopDetail(t *testing.T) {
	repo := initRepo(t)
	commitChecksFile(t, repo, `{"gates":[{"name":"custom-gate","argv":["sh","-c","exit 1"]}]}`)
	agent := &fakeAgent{edit: edit("version.go", "package x\n")}
	deps, _, reported := testDeps(validObjects(), agent)
	deps.Checks = RunChecks
	if _, err := Build(context.Background(), deps, testConfig(t, repo)); err != nil {
		t.Fatal(err)
	}
	if len(agent.prompts) < 2 || !strings.Contains(agent.prompts[1], "custom-gate") {
		t.Fatalf("rebuild prompts = %q, want one naming custom-gate", agent.prompts)
	}
	rec := reported.last(t)
	if !strings.Contains(rec.LoopDetail, "checks: custom-gate still failing") {
		t.Fatalf("loop detail = %q, want it naming custom-gate", rec.LoopDetail)
	}
}

func TestBuildUsesStartingGatesWhenTheAgentAddsOrDeletesTheChecksFile(t *testing.T) {
	const mainConfig = `{"gates":[{"name":"main-gate","argv":["true"]}]}`
	tests := []struct {
		name       string
		startWith  bool
		wantConfig bool
		edit       func(t *testing.T, dir string) error
	}{
		{"agent adds the file", false, false, func(t *testing.T, dir string) error {
			if err := os.MkdirAll(filepath.Join(dir, ".wingman"), 0o700); err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(dir, ChecksConfigPath), []byte(`{"gates":[{"name":"branch-gate","argv":["false"]}]}`), 0o600)
		}},
		{"agent deletes the file", true, true, func(t *testing.T, dir string) error {
			return os.Remove(filepath.Join(dir, ChecksConfigPath))
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := initRepo(t)
			if tt.startWith {
				commitChecksFile(t, repo, mainConfig)
			}
			agent := &fakeAgent{edit: func(dir string) error { return tt.edit(t, dir) }}
			deps, _, _ := testDeps(validObjects(), agent)
			checksRan := false
			deps.Checks = func(ctx context.Context, _ string, _ []string) (string, string, error) {
				checksRan = true
				cfg := checksConfigFrom(ctx)
				if tt.wantConfig {
					if cfg == nil || len(cfg.Gates) != 1 || cfg.Gates[0].Name != "main-gate" {
						return "", "", fmt.Errorf("checks saw %+v, want the starting commit's main-gate", cfg)
					}
				} else if cfg != nil {
					return "", "", fmt.Errorf("checks saw %+v, want the default gates", cfg)
				}
				return "", "", nil
			}
			if _, err := Build(context.Background(), deps, testConfig(t, repo)); err != nil {
				t.Fatal(err)
			}
			if !checksRan {
				t.Fatal("the checks never ran")
			}
		})
	}
}

func TestConfiguredGatesGetNoFormatterPass(t *testing.T) {
	repo := initRepo(t)
	commitChecksFile(t, repo, `{"gates":[{"name":"gofmt","argv":["true"]}]}`)
	agent := &fakeAgent{edit: edit("version.go", "package x\n")}
	deps, _, _ := testDeps(validObjects(), agent)
	var formatted []string
	deps.Format = formatterWriting(&formatted, "version.go")
	calls := 0
	deps.Checks = func(context.Context, string, []string) (string, string, error) {
		calls++
		if calls == 1 {
			return checkGofmt, "gofmt lists version.go", nil
		}
		return "", "", nil
	}
	if _, err := Build(context.Background(), deps, testConfig(t, repo)); err != nil {
		t.Fatal(err)
	}
	if len(formatted) != 0 {
		t.Fatalf("formatter ran for %v, want no formatter pass for a configured gate", formatted)
	}
	if calls != 2 {
		t.Fatalf("checks ran %d times, want 2", calls)
	}
}

func TestGatelessChecksFileGetsFormatterPass(t *testing.T) {
	repo := initRepo(t)
	commitChecksFile(t, repo, `{"protected":["infra/main.tf"]}`)
	agent := &fakeAgent{edit: edit("version.go", "package x\n")}
	deps, _, _ := testDeps(validObjects(), agent)
	var formatted []string
	deps.Format = formatterWriting(&formatted, "version.go")
	calls := 0
	deps.Checks = func(context.Context, string, []string) (string, string, error) {
		calls++
		if calls == 1 {
			return checkGofmt, "gofmt lists version.go", nil
		}
		return "", "", nil
	}
	if _, err := Build(context.Background(), deps, testConfig(t, repo)); err != nil {
		t.Fatal(err)
	}
	if len(formatted) != 1 {
		t.Fatalf("formatter ran %d times, want one default formatter pass", len(formatted))
	}
	if calls != 2 {
		t.Fatalf("checks ran %d times, want 2", calls)
	}
}

// TestAGatelessChecksFileGetsTheCompileRepairRound: a fix round that leaves vet
// failing gets the repair round a repository with no checks file gets, rather
// than spending its next fix round on it.
func TestAGatelessChecksFileGetsTheCompileRepairRound(t *testing.T) {
	repo := initRepo(t)
	commitChecksFile(t, repo, `{"protected":["infra"]}`)
	agent := &fakeAgent{
		edit:   edit("version.go", "package x\n"),
		events: `{"type":"step_finish","sessionID":"ses_1","part":{"tokens":{}}}` + "\n",
	}
	deps, _, _ := testDeps(validObjects(), agent)
	var logs strings.Builder
	deps.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	deps.ReviewAgent = &fakeAgent{eventsFn: func(call int) string {
		if call == 1 {
			return reviewEvent("the retry never bounds its attempts")
		}
		return reviewEvent("")
	}}
	deps.Checks = func(context.Context, string, []string) (string, string, error) {
		if agent.calls == 2 {
			return checkVet, "vet failed: bad format", nil
		}
		return "", "", nil
	}
	if _, err := Build(context.Background(), deps, testConfig(t, repo)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), "msg=repairRoundRan gate=vet") {
		t.Fatalf("logs = %q, want the repair round for vet", logs.String())
	}
}

func TestConfiguredGatesGetNoCompileRepairRound(t *testing.T) {
	repo := initRepo(t)
	commitChecksFile(t, repo, `{"gates":[{"name":"vet","argv":["true"]}]}`)
	agent := &fakeAgent{
		edit:   edit("version.go", "package x\n"),
		events: `{"type":"step_finish","sessionID":"ses_1","part":{"tokens":{}}}` + "\n",
	}
	deps, _, reported := testDeps(validObjects(), agent)
	review := &fakeAgent{eventsFn: func(call int) string {
		if call == 1 {
			return reviewEvent("the retry never bounds its attempts")
		}
		return reviewEvent("")
	}}
	deps.ReviewAgent = review
	deps.Checks = func(context.Context, string, []string) (string, string, error) {
		if agent.calls >= 2 {
			return checkVet, "vet failed: bad format", nil
		}
		return "", "", nil
	}
	if _, err := Build(context.Background(), deps, testConfig(t, repo)); err != nil {
		t.Fatal(err)
	}
	if agent.calls != 3 {
		t.Fatalf("build agent ran %d times, want the initial and two fix rounds with no repair round", agent.calls)
	}
	if want := checkFeedbackPrompt(checkVet, "vet failed: bad format"); len(agent.prompts) < 3 || !strings.Contains(agent.prompts[2], want) {
		t.Fatalf("fix prompt = %q, want it naming the failing configured gate", agent.prompts)
	}
	rec := reported.last(t)
	if !strings.Contains(rec.LoopDetail, "checks: vet failing after 2 fix rounds") {
		t.Fatalf("loop detail = %q, want the failing gate named after the fix rounds", rec.LoopDetail)
	}
}

// TestAConfiguredRoundThatRunsOutSaysSo runs the round's clock out in fake time.
func TestAConfiguredRoundThatRunsOutSaysSo(t *testing.T) {
	wt, err := AddWorktree(t.Context(), initRepo(t), filepath.Join(t.TempDir(), "wt"), "wingman/x")
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		deps := BuildDeps{Now: time.Now, Logger: slog.New(slog.DiscardHandler),
			ChecksConfig: &ChecksConfig{Gates: []CheckGate{{Name: "a", Argv: []string{"true"}}}}}
		deps.Checks = func(ctx context.Context, _ string, _ []string) (string, string, error) {
			<-ctx.Done()
			return "g", context.Cause(ctx).Error(), nil
		}
		_, output, err := timedChecks(t.Context(), deps, &Summary{DurationsMS: map[string]int64{}}, wt, 1)
		if err != nil || output != "the round's limit of 22m0s for all its gates ran out" {
			t.Fatalf("round = %q, %v, want its own limit named", output, err)
		}
	})
}
