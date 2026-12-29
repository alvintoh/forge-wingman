package runner

import (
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

const formatChecksFile = `{` + oneGate + `,"format":{"argv":["fmt-cmd"]},` + generateFields + `}`

func formatConfig(t *testing.T) *ChecksConfig {
	t.Helper()
	cfg, err := ParseChecksConfig([]byte(formatChecksFile))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestParseChecksConfigReadsFormat(t *testing.T) {
	cfg, err := ParseChecksConfig([]byte(`{"gates":[{"name":"format","argv":["make","fmt-check"]}],"format":{"argv":["make","fmt"]}}`))
	if err != nil || !slices.Equal(cfg.Format.Argv, []string{"make", "fmt"}) || cfg.Gates[0].Name != "format" {
		t.Fatalf("parsed %+v, %v, want the command beside a gate of the same name", cfg, err)
	}
	if cfg, err := ParseChecksConfig([]byte(`{` + oneGate + `}`)); err != nil || cfg.Format != nil {
		t.Errorf("a file without the field = %+v, %v", cfg, err)
	}
	for fields, want := range map[string]string{
		`"format":{}`:   "format argv holds 0",
		`"format":null`: "format must be an object",
		`"format":{"argv":` + jsonList(t, numbered(21, 2)) + `}`: "format argv holds 21",
		`"format":{"argv":["f"],"dir":"web"}`:                    `unknown field "dir"`,
		`"format":{"argv":["f"]},"format":{"argv":["f"]}`:        `"format" is repeated`,
		`"format":{"argv":["` + strings.Repeat("a", 201) + `"]}`: "201 characters",
	} {
		if _, err := ParseChecksConfig([]byte(`{` + oneGate + `,` + fields + `}`)); !errors.Is(err, ErrChecksConfigInvalid) || !strings.Contains(err.Error(), want) {
			t.Errorf("%.60s = %v, want checks-config-invalid naming %q", fields, err, want)
		}
	}
}

// TestBuildFormatsBeforeGenerateAndTheGatesInEveryRound has the second round's
// agent leave the file badly formatted again, and the branch name another command.
func TestBuildFormatsBeforeGenerateAndTheGatesInEveryRound(t *testing.T) {
	repo := initRepo(t)
	commitChecksFile(t, repo, formatChecksFile)
	agent := &fakeAgent{edit: func(dir string) error {
		return errors.Join(edit("version.go", "package   x\n")(dir),
			edit(ChecksConfigPath, `{`+oneGate+`,"format":{"argv":["other"]}}`)(dir))
	}}
	deps, _, reported := testDeps(validObjects(), agent)
	review := 0
	deps.ReviewAgent = &fakeAgent{eventsFn: func(int) string {
		if review++; review == 1 {
			return reviewEvent("the retry never bounds its attempts")
		}
		return reviewEvent("")
	}}
	checks := &checkCalls{format: writes(t, map[string]string{"version.go": "package x\n"})}
	checks.generate = func(ctx context.Context, dir string) (bool, string, error) {
		return writes(t, map[string]string{"version_templ.go": readIfAny(filepath.Join(dir, "version.go"))})(ctx, dir)
	}
	checks.gate = func(dir string) bool {
		return readIfAny(filepath.Join(dir, "version.go")) != "package x\n" || readIfAny(filepath.Join(dir, "version_templ.go")) != "package x\n"
	}
	deps.Checks = checks.run
	c := testConfig(t, repo)
	c.Ticket.Size, c.Ticket.PlanFiles = "M", []string{"version.go", ChecksConfigPath}
	if _, err := Build(context.Background(), deps, c); err != nil {
		t.Fatal(err)
	}
	if want := []string{rewriteFormat, "generate", "a", rewriteFormat, "generate", "a"}; !slices.Equal(checks.gates, want) {
		t.Errorf("ran %v, want %v", checks.gates, want)
	}
	if agent.calls != 2 {
		t.Errorf("the build agent ran %d times, want the build and the review's fix round alone", agent.calls)
	}
	if got := mustGit(t, filepath.Join(c.TempDir, "wt"), "show", "HEAD:version.go"); got != "package x\n" {
		t.Errorf("committed %q, want the formatted file", got)
	}
	if rec := reported.last(t); !rec.Ready {
		t.Errorf("the PR is a draft: %s", rec.LoopDetail)
	}
}

func TestBuildStopsWhenFormatLeavesTheDiff(t *testing.T) {
	for name, tt := range map[string]struct {
		stray    string
		failed   bool
		findings string
		round    int
		phase    Phase
	}{
		"in the first round":        {"README.md", false, "", 1, PhaseBuild},
		"with a new file":           {"stray.go", false, "", 1, PhaseBuild},
		"in a generated file":       {"a_templ.go", false, "", 1, PhaseBuild},
		"though the command failed": {"README.md", true, "", 1, PhaseBuild},
		"in a fix round":            {"README.md", false, "the retry never bounds its attempts", 2, PhaseReview},
	} {
		t.Run(name, func(t *testing.T) {
			repo := initRepo(t)
			commitChecksFile(t, repo, formatChecksFile)
			agent := &fakeAgent{edit: edit("version.go", "package   x\n")}
			deps, _, reported := testDeps(validObjects(), agent)
			deps.ReviewAgent = &fakeAgent{events: reviewEvent(tt.findings)}
			checks := &checkCalls{generate: writes(t, nil)}
			checks.format = func(_ context.Context, dir string) (bool, string, error) {
				writeRepoFile(t, dir, "version.go", "package x\n")
				if agent.calls == tt.round {
					writeRepoFile(t, dir, tt.stray, "reformatted\n")
				}
				return tt.failed, "", nil
			}
			deps.Checks = checks.run
			c := testConfig(t, repo)
			res, err := Build(context.Background(), deps, c)
			if !outsideDiff(err) || res.BundlePath != "" {
				t.Fatalf("Build = %+v, %v, want a stop and no bundle", res, err)
			}
			rec := reported.last(t)
			if rec.StopReason != StopFormatterOutsideDiff || rec.Phase != tt.phase ||
				!strings.HasSuffix(rec.StopDetail, `outside the run's diff: "`+tt.stray+`"`) {
				t.Errorf("record = %s at %s, detail %q, want only %s named", rec.StopReason, rec.Phase, rec.StopDetail, tt.stray)
			}
			if last := checks.gates[len(checks.gates)-1]; last != rewriteFormat {
				t.Errorf("%s ran after the stop", last)
			}
		})
	}
}

// TestAFailedFormatLeavesTheVerdictToTheGates has the command write part of its
// work and fail, as one does on a syntax error or at its own limit.
func TestAFailedFormatLeavesTheVerdictToTheGates(t *testing.T) {
	const part = "package x // in part\n"
	for name, fixed := range map[string]bool{"the gate fails": false, "the gate passes": true} {
		t.Run(name, func(t *testing.T) {
			repo := initRepo(t)
			commitChecksFile(t, repo, formatChecksFile)
			agent := &fakeAgent{edit: edit("version.go", "package   x\n")}
			deps, _, reported := testDeps(validObjects(), agent)
			var logs strings.Builder
			deps.Logger = slog.New(slog.NewTextHandler(&logs, nil))
			checks := &checkCalls{generate: writes(t, nil), format: func(_ context.Context, dir string) (bool, string, error) {
				writeRepoFile(t, dir, "version.go", part)
				return true, "version.go:1:9: expected 'IDENT'", nil
			}}
			checks.gate = func(dir string) bool {
				if got := readIfAny(filepath.Join(dir, "version.go")); got != part {
					t.Errorf("the gate saw %q, want what the command left", got)
				}
				return !fixed && agent.calls == 1
			}
			deps.Checks = checks.run
			if _, err := Build(context.Background(), deps, testConfig(t, repo)); err != nil {
				t.Fatal(err)
			}
			if want := []string{rewriteFormat, "generate", "a"}; !slices.Equal(checks.gates[:3], want) {
				t.Errorf("ran %v, want %v first", checks.gates, want)
			}
			if !fixed && (agent.calls != 2 || !strings.Contains(agent.prompts[1], "gate output")) {
				t.Errorf("the agent ran %d times with %q, want the gate's output fed back", agent.calls, agent.prompts)
			}
			if rec := reported.last(t); !rec.Ready {
				t.Errorf("the PR is a draft: %s", rec.LoopDetail)
			}
			if !strings.Contains(logs.String(), "formatFailed") || !strings.Contains(logs.String(), "expected 'IDENT'") {
				t.Errorf("logs do not say why the command failed:\n%s", logs.String())
			}
		})
	}
}

func TestFormatThatCannotRunIsAnInfrastructureFailure(t *testing.T) {
	d := BuildDeps{Now: time.Now, Logger: slog.New(slog.DiscardHandler), ChecksConfig: formatConfig(t)}
	checks := &checkCalls{format: func(context.Context, string) (bool, string, error) { return false, "", errors.New("no docker") }}
	d.Checks = checks.run
	_, _, err := checksFormatted(t.Context(), d, &Summary{DurationsMS: map[string]int64{}}, generateWorktree(t), 1)
	var stop *StopError
	if !errors.As(err, &stop) || stop.Reason != StopChecksRun || !slices.Equal(checks.gates, []string{rewriteFormat}) {
		t.Errorf("checksFormatted = %v after %v, want a checks-run stop", err, checks.gates)
	}
}

// TestARoundThatRunsOutInFormat runs the round's own time out under the command.
func TestARoundThatRunsOutInFormat(t *testing.T) {
	wt, cfg := generateWorktree(t), formatConfig(t)
	synctest.Test(t, func(t *testing.T) {
		checks := &checkCalls{format: func(ctx context.Context, _ string) (bool, string, error) {
			<-ctx.Done()
			return true, "format stopped", nil
		}}
		d := BuildDeps{Now: time.Now, Logger: slog.New(slog.DiscardHandler), Checks: checks.run, ChecksConfig: cfg}
		gate, output, err := timedChecks(t.Context(), d, &Summary{DurationsMS: map[string]int64{}}, wt, 1)
		if gate != "format command" || output != "format stopped" || err != nil || !slices.Equal(checks.gates, []string{rewriteFormat}) {
			t.Errorf("timedChecks = %q, %q, %v after %v, want the command failing and nothing after it", gate, output, err, checks.gates)
		}
	})
}

func TestOnlyFormatGetsAShorterLimit(t *testing.T) {
	limits := map[string]time.Duration{}
	record := func(name string) func(context.Context, string) (bool, string, error) {
		return func(ctx context.Context, _ string) (bool, string, error) {
			limits[name] = checksConfigFrom(ctx).gateLimit
			return false, "", nil
		}
	}
	d := BuildDeps{Now: time.Now, Logger: slog.New(slog.DiscardHandler), ChecksConfig: formatConfig(t)}
	d.Checks = (&checkCalls{format: record("format"), generate: record("generate")}).run
	if gate, _, err := timedChecks(t.Context(), d, &Summary{DurationsMS: map[string]int64{}}, generateWorktree(t), 1); gate != "" || err != nil {
		t.Fatalf("timedChecks = %q, %v", gate, err)
	}
	if limits["format"] != 5*time.Minute || limits["generate"] != 0 || d.ChecksConfig.gateLimit != 0 {
		t.Errorf("limits = %v, the gates' %s, want five minutes for format alone", limits, d.ChecksConfig.gateLimit)
	}
}

func TestAGateLimitStopsTheContainer(t *testing.T) {
	fakeDocker(t)
	t.Setenv("DOCKER_FAKE_HANG", "slow-cmd")
	cfg := &ChecksConfig{Gates: []CheckGate{{Name: "format", Argv: []string{"slow-cmd"}, Dir: "."}}, gateLimit: time.Second}
	gate, output, err := testContainerChecks(t).Run(withChecksConfig(t.Context(), cfg), t.TempDir(), nil)
	if gate != "format" || err != nil || !strings.Contains(output, "format stopped after 1s: its own limit of 1s ran out") {
		t.Errorf("Run = %q, %q, %v", gate, output, err)
	}
}

// TestAFetchThatEndsBeforeFormatIsTheRoundsResult hangs the package fetch ahead
// of the command, which must neither blame the command nor fetch again.
func TestAFetchThatEndsBeforeFormatIsTheRoundsResult(t *testing.T) {
	for name, tt := range map[string]struct{ hang, wantGate, wantOut string }{
		"go modules":   {"download", "format command", "go mod download: stopped after 1s"},
		"bun packages": {"install", "web", "bun install: stopped after 1s"},
	} {
		t.Run(name, func(t *testing.T) {
			wt := generateWorktree(t)
			writeRepoFile(t, wt.Dir, "go.mod", "module x\n")
			writeRepoFile(t, wt.Dir, "web/package.json", "{}")
			logFile := fakeDocker(t)
			t.Setenv("DOCKER_FAKE_HANG", tt.hang)
			c := testContainerChecks(t)
			c.GateTimeout = time.Second
			cfg := formatConfig(t)
			cfg.Gates = []CheckGate{{Name: "web", Argv: []string{"bun", "test"}, Dir: "web"}}
			var logs strings.Builder
			d := BuildDeps{Now: time.Now, Logger: slog.New(slog.NewTextHandler(&logs, nil)), Checks: c.Run, ChecksConfig: cfg}
			gate, out, err := timedChecks(t.Context(), d, &Summary{DurationsMS: map[string]int64{}}, wt, 1)
			if gate != tt.wantGate || err != nil || !strings.Contains(out, tt.wantOut) {
				t.Errorf("timedChecks = %q, %q, %v, want %q with %q", gate, out, err, tt.wantGate, tt.wantOut)
			}
			calls := dockerCalls(t, logFile)
			if n := len(callsRunning(calls, tt.hang)); n != 1 {
				t.Errorf("fetched %d times, want once", n)
			}
			if strings.Contains(logs.String(), "formatFailed") || !strings.Contains(logs.String(), "ran=false") {
				t.Errorf("the log blames a command that never started:\n%s", logs.String())
			}
		})
	}
}

// TestAFormatContainerDockerCannotKillStopsTheRun hangs the command, whose
// container may then outlive the reading of what it changed.
func TestAFormatContainerDockerCannotKillStopsTheRun(t *testing.T) {
	for name, tt := range map[string]struct {
		hang, killError string
		stops           bool
		gate            string
	}{
		"docker cannot kill it":      {"fmt-cmd", "Cannot connect to the Docker daemon", true, ""},
		"it had already gone":        {"fmt-cmd", "Error response from daemon: No such container: x", false, ""},
		"it had already stopped":     {"fmt-cmd", "Error response from daemon: container x is not running", false, ""},
		"generate, judged as before": {"gen-cmd", "Cannot connect to the Docker daemon", false, "generate"},
	} {
		t.Run(name, func(t *testing.T) {
			logFile := fakeDocker(t)
			t.Setenv("DOCKER_FAKE_HANG", tt.hang)
			t.Setenv("DOCKER_FAKE_KILL_ERROR", tt.killError)
			c := testContainerChecks(t)
			c.GateTimeout = time.Second
			cfg := formatConfig(t)
			cfg.Gates[0].Argv = []string{"gate-cmd"}
			d := BuildDeps{Now: time.Now, Logger: slog.New(slog.DiscardHandler), Checks: c.Run, ChecksConfig: cfg}
			gate, _, err := checksFormatted(t.Context(), d, &Summary{DurationsMS: map[string]int64{}}, generateWorktree(t), 1)
			var stop *StopError
			if stopped := errors.As(err, &stop) && stop.Outcome == OutcomeInfraFailure && stop.Reason == StopChecksRun; stopped != tt.stops || gate != tt.gate {
				t.Errorf("checksFormatted = %q, %v, want a stop %v", gate, err, tt.stops)
			}
			if tt.stops && (err == nil || !strings.Contains(err.Error(), tt.killError)) {
				t.Errorf("err = %v, want docker's own reason", err)
			}
			calls := dockerCalls(t, logFile)
			if ran := len(callsRunning(calls, "gate-cmd")) == 1; ran != (!tt.stops && tt.gate == "") {
				t.Errorf("the gate ran %v after %v", ran, calls)
			}
		})
	}
}

// TestNothingIsCommittedWhileFormatMayStillRun has docker lose the command's
// container in each stage, and as the review's time runs out.
func TestNothingIsCommittedWhileFormatMayStillRun(t *testing.T) {
	lost := fmt.Errorf("stopping format command: %w", errContainerNotKilled)
	for round, phase := range map[int]Phase{1: PhaseBuild, 2: PhaseReview} {
		t.Run(string(phase), func(t *testing.T) {
			repo := initRepo(t)
			commitChecksFile(t, repo, formatChecksFile)
			agent := &fakeAgent{edit: edit("version.go", "package x\n")}
			deps, _, reported := testDeps(validObjects(), agent)
			deps.ReviewAgent = &fakeAgent{events: reviewEvent("the retry never bounds its attempts")}
			deps.Checks = (&checkCalls{generate: writes(t, nil), format: func(context.Context, string) (bool, string, error) {
				if agent.calls == round {
					return false, "", lost
				}
				return false, "", nil
			}}).run
			res, err := Build(context.Background(), deps, testConfig(t, repo))
			if !errors.Is(err, errContainerNotKilled) || res.BundlePath != "" {
				t.Errorf("Build = %+v, %v, want a stop and no bundle", res, err)
			}
			if rec := reported.last(t); rec.Outcome != OutcomeInfraFailure || rec.StopReason != StopChecksRun || rec.Phase != phase {
				t.Errorf("record = %s/%s at %s", rec.Outcome, rec.StopReason, rec.Phase)
			}
		})
	}
	t.Run("the budget ran out", func(t *testing.T) {
		wt, cfg := generateWorktree(t), formatConfig(t)
		synctest.Test(t, func(t *testing.T) {
			checks := &checkCalls{format: func(ctx context.Context, _ string) (bool, string, error) {
				<-ctx.Done()
				return false, "", lost
			}}
			d := BuildDeps{Now: time.Now, Logger: slog.New(slog.DiscardHandler), Checks: checks.run, ChecksConfig: cfg}
			_, _, err := checksWithin(t.Context(), d, wt, &Summary{DurationsMS: map[string]int64{}}, time.Now().Add(time.Minute), 1, reviewBudgetSpent(time.Minute))
			if !errors.Is(err, errContainerNotKilled) {
				t.Errorf("checksWithin = %v, want the container that may still run", err)
			}
		})
	})
}

func TestFormatNeverRunsOnTheHost(t *testing.T) {
	wt, cfg := generateWorktree(t), formatConfig(t)
	cfg.Format.Argv, cfg.Generate = []string{"touch", "ran"}, nil
	d := BuildDeps{Now: time.Now, Logger: slog.New(slog.DiscardHandler), Checks: RunChecks, ChecksConfig: cfg}
	if _, _, err := timedChecks(t.Context(), d, &Summary{DurationsMS: map[string]int64{}}, wt, 1); err == nil || !strings.Contains(err.Error(), "a format command, which only the checks container") {
		t.Errorf("timedChecks = %v, want the host refused", err)
	}
	if _, err := os.Lstat(filepath.Join(wt.Dir, "ran")); err == nil {
		t.Error("the command ran on the host")
	}
}

// TestCheckGatesDoNotFormat runs the check job's gates on the fake docker,
// which logs a format command run anywhere.
func TestCheckGatesDoNotFormat(t *testing.T) {
	logFile := fakeDocker(t)
	repo, _, branch, _ := checkGatesBranchRepo(t, formatChecksFile)
	c := testContainerChecks(t)
	res, logs := runCheckGates(t, CheckGatesInput{Repo: repo, TempDir: t.TempDir(), Branch: branch, Image: checkGatesPinnedImage(), Checks: c.Run}, 0)
	if res.FailedGate != gateNone {
		t.Fatalf("CheckGates = %+v: %s", res, logs)
	}
	calls := dockerCalls(t, logFile)
	if len(callsRunning(calls, "gen-cmd")) != 1 || len(callsRunning(calls, "fmt-cmd")) != 0 {
		t.Errorf("docker calls = %v, want generate and no format", calls)
	}
}

func TestLiveFormatRunsInAGatesContainer(t *testing.T) {
	recordRealDocker(t)
	repo := initRepo(t)
	writeRepoFile(t, repo, "go.mod", "module example.com/x\n\ngo 1.22\n")
	mustGit(t, repo, "add", ".")
	mustGit(t, repo, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "files")
	wt, err := AddWorktree(t.Context(), repo, filepath.Join(t.TempDir(), "wt"), "wingman/x")
	if err != nil {
		t.Fatal(err)
	}
	c := liveFetchChecks(t)
	c.GitCommonDir = filepath.Join(repo, ".git")
	cfg := &ChecksConfig{Format: &FormatCommand{Argv: []string{"gofmt", "-w", "."}},
		Gates: []CheckGate{{Name: "format", Argv: []string{"sh", "-c", `out=$(gofmt -l . 2>&1); echo "$out"; test -z "$out"`}, Dir: "."}}}
	d := BuildDeps{Now: time.Now, Logger: slog.New(slog.DiscardHandler), Checks: c.Run, ChecksConfig: cfg}
	round := func() (string, string, error) {
		return checksFormatted(t.Context(), d, &Summary{DurationsMS: map[string]int64{}}, wt, 1)
	}
	writeRepoFile(t, wt.Dir, "x.go", "package   x\n")
	if gate, out, err := round(); gate != "" || err != nil || readIfAny(filepath.Join(wt.Dir, "x.go")) != "package x\n" {
		t.Errorf("a badly formatted file = %q, %q, %v", gate, out, err)
	}
	writeRepoFile(t, wt.Dir, "y.go", "package\n")
	if gate, out, err := round(); gate != "format" || err != nil || !strings.Contains(out, "y.go:1:") {
		t.Errorf("a syntax error = %q, %q, %v, want the gate to report it", gate, out, err)
	}
}
