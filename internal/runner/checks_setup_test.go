package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

const setupChecksFile = `{"gates":[{"name":"one","argv":["gate-cmd"]}],"setup":{"argv":["setup-cmd","tools"]}}`

var setupTools = SetupCommand{Argv: []string{"setup-cmd", "tools"}}

// setupChecks is testContainerChecks over repo, with a temporary directory of
// its own so what a setup leaves there can be listed.
func setupChecks(t *testing.T, repo string) (c ContainerChecks, tmp string) {
	t.Helper()
	tmp = t.TempDir()
	c = testContainerChecks(t)
	c.GitCommonDir = filepath.Join(repo, ".git")
	t.Setenv("TMPDIR", tmp)
	return c, tmp
}

func headOf(t *testing.T, repo string) string {
	t.Helper()
	return strings.TrimSpace(mustGit(t, repo, "rev-parse", "HEAD"))
}

// wantNoSetupLeft fails when the setup folder or a copy of the files is left.
func wantNoSetupLeft(t *testing.T, c ContainerChecks, tmp string) {
	t.Helper()
	if _, err := os.Lstat(c.SetupDir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the setup folder is still there: %v", err)
	}
	if left, _ := filepath.Glob(filepath.Join(tmp, "wingman-setup-*")); len(left) != 0 {
		t.Errorf("copies left: %v", left)
	}
}

func TestParseChecksConfigSetup(t *testing.T) {
	quoted := func(n int, s string) string {
		return strings.TrimSuffix(strings.Repeat(`"`+s+`",`, n), ",")
	}
	atLimit := `{"argv":["` + strings.Repeat("a", 200) + `",` + quoted(19, "x") + `]}`
	tests := []struct{ name, setup, wantErr string }{
		{"a command", `{"argv":["make","tools"]}`, ""},
		{"every limit at its bound", atLimit, ""},
		{"no argv", `{}`, "setup argv holds 0"},
		{"an empty argv", `{"argv":[]}`, "setup argv holds 0"},
		{"too many strings", `{"argv":[` + quoted(21, "x") + `]}`, "setup argv holds 21"},
		{"an empty string", `{"argv":["make",""]}`, "setup argv[1]"},
		{"a long string", `{"argv":["` + strings.Repeat("a", 201) + `"]}`, "setup argv[0]"},
		{"a NUL", `{"argv":["a\u0000"]}`, "NUL"},
		{"a shell string", `{"argv":"make tools"}`, "setup: argv"},
		{"a dir", `{"argv":["make"],"dir":"web"}`, `unknown field "dir"`},
		{"another case", `{"Argv":["make"]}`, `unknown field "Argv"`},
		{"null", `null`, "must be an object"},
		{"a list", `["make"]`, "setup"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			file := `{"gates":[{"name":"a","argv":["true"]}],"setup":` + tt.setup + `}`
			cfg, err := ParseChecksConfig([]byte(file))
			if tt.wantErr == "" {
				if err != nil || cfg.Setup == nil || len(cfg.Setup.Argv) == 0 {
					t.Fatalf("ParseChecksConfig = %+v, %v", cfg, err)
				}
				return
			}
			if !errors.Is(err, ErrChecksConfigInvalid) || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want checks-config-invalid naming %s", err, tt.wantErr)
			}
		})
	}
	if cfg, err := ParseChecksConfig([]byte(`{"gates":[{"name":"a","argv":["true"]}]}`)); err != nil || cfg.Setup != nil {
		t.Errorf("a file with no setup = %+v, %v", cfg, err)
	}
}

func TestAnInvalidSetupStopsAPlanAndABuildBeforeTheAgent(t *testing.T) {
	const file = `{"gates":[{"name":"a","argv":["true"]}],"setup":{"argv":[]}}`
	agent := &fakeAgent{}
	deps, c := planStageDeps(t, agent)
	commitChecksFile(t, c.Repo, file)
	_, planErr := PlanStage(context.Background(), deps, c)

	repo := initRepo(t)
	commitChecksFile(t, repo, file)
	deps, _, _ = testDeps(validObjects(), agent)
	_, buildErr := Build(context.Background(), deps, testConfig(t, repo))
	for stage, err := range map[string]error{"plan": planErr, "build": buildErr} {
		var stop *StopError
		if !errors.As(err, &stop) || stop.Reason != StopChecksConfigInvalid {
			t.Errorf("%s = %v, want checks-config-invalid", stage, err)
		}
	}
	if agent.calls != 0 {
		t.Errorf("the agent ran %d times", agent.calls)
	}
}

func TestAPlanOnlyRunDoesNotRunSetup(t *testing.T) {
	deps, c := planStageDeps(t, &fakeAgent{events: planEvent("```plan-files\nREADME.md\n```")})
	commitChecksFile(t, c.Repo, setupChecksFile)
	deps.Setup = func(context.Context, string, SetupCommand) (func() error, error) {
		t.Error("a plan ran setup")
		return nil, errors.New("no")
	}
	if _, err := PlanStage(context.Background(), deps, c); err != nil {
		t.Fatal(err)
	}
}

func TestSetupRunsOnceBeforeTheBuildAgentOnTheStartingCommit(t *testing.T) {
	repo := initRepo(t)
	commitChecksFile(t, repo, setupChecksFile)
	head := headOf(t, repo)
	var order []string
	agent := &fakeAgent{edit: func(dir string) error {
		order = append(order, "agent")
		return os.WriteFile(filepath.Join(dir, "x.go"), fmt.Appendf(nil, "package x // %d\n", len(order)), 0o600)
	}}
	deps, _, _ := testDeps(validObjects(), agent)
	deps.Setup = func(_ context.Context, commit string, setup SetupCommand) (func() error, error) {
		if commit != head || !slices.Equal(setup.Argv, setupTools.Argv) {
			t.Errorf("setup ran %v on %s, want %v on %s", setup.Argv, commit, setupTools.Argv, head)
		}
		order = append(order, "setup")
		return func() error { order = append(order, "remove"); return nil }, nil
	}
	rounds := 0
	deps.Checks = func(context.Context, string, []string) (string, string, error) {
		order = append(order, "gates")
		if rounds++; rounds < 3 {
			return "one", "broken", nil
		}
		return "", "", nil
	}
	if _, err := Build(context.Background(), deps, testConfig(t, repo)); err != nil {
		t.Fatal(err)
	}
	want := []string{"setup", "agent", "gates", "agent", "gates", "agent", "gates", "remove"}
	if !slices.Equal(order, want) {
		t.Fatalf("order = %v, want %v", order, want)
	}
}

func TestSetupsTimeIsPartOfTheBuildBudget(t *testing.T) {
	for _, tt := range []struct {
		name             string
		before, takes    time.Duration
		wantRuns, agents int
	}{
		{"with time left", 0, time.Minute, 1, 1},
		{"spending what is left", nfr1BuildBudget - 5*time.Minute, 5 * time.Minute, 1, 0},
		{"with none left to start", nfr1BuildBudget, 0, 0, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			repo := initRepo(t)
			commitChecksFile(t, repo, setupChecksFile)
			agent := &fakeAgent{}
			deps, _, _ := testDeps(validObjects(), agent)
			now, runs := time.Now(), 0
			deps.Now = func() time.Time { return now }
			deps.AgentProbe = func(context.Context, string) error { now = now.Add(tt.before); return nil }
			deps.Setup = func(context.Context, string, SetupCommand) (func() error, error) {
				runs++
				now = now.Add(tt.takes)
				return func() error { return nil }, nil
			}
			_, err := Build(context.Background(), deps, testConfig(t, repo))
			var stop *StopError
			if tt.agents == 0 && (!errors.As(err, &stop) || stop.Reason != StopRunBudget) {
				t.Errorf("Build = %v, want a run-budget stop", err)
			}
			if runs != tt.wantRuns || agent.calls != tt.agents {
				t.Errorf("setup ran %d times and the agent %d, want %d and %d", runs, agent.calls, tt.wantRuns, tt.agents)
			}
		})
	}
}

func TestSetupContainersDockerCommand(t *testing.T) {
	logFile := fakeDocker(t)
	t.Setenv("WINGMAN_TEST_SECRET", "s3cret-value")
	repo := initRepo(t)
	c, tmp := setupChecks(t, repo)
	writeRepoFile(t, c.SetupDir, "stale", "from another run")
	remove, err := c.RunSetup(t.Context(), headOf(t, repo), setupTools)
	if err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(c.SetupDir); err != nil || info.Mode().Perm() != 0o700 {
		t.Errorf("setup folder is %v, %v; want it closed to other users", info, err)
	}
	if entries, err := os.ReadDir(c.SetupDir); err != nil || len(entries) != 0 {
		t.Errorf("setup folder holds %v, %v; want it new and empty", entries, err)
	}
	calls := dockerCalls(t, logFile)
	if len(calls) != 1 {
		t.Fatalf("docker calls = %v, want one run", calls)
	}
	got := calls[0]
	mounts := flagValues(got, "--mount")
	files, ok := strings.CutSuffix(strings.TrimPrefix(mounts[0], "type=bind,src="), ",dst=/work,readonly")
	if !ok || filepath.Dir(filepath.Dir(files)) != tmp {
		t.Errorf("first mount = %s, want a read-only copy under %s", mounts[0], tmp)
	}
	want := []string{"run", "--rm", "--name", flagValues(got, "--name")[0], "--init",
		"--read-only", "--tmpfs", "/tmp:exec", "--cap-drop", "ALL", "--security-opt", "no-new-privileges",
		"--mount", "type=bind,src=" + files + ",dst=/work,readonly",
		"--mount", "type=bind,src=" + c.SetupDir + ",dst=/setup",
		"--workdir", "/work", "--user", strconv.Itoa(os.Getuid()) + ":" + strconv.Itoa(os.Getgid()),
		"--env", "TMPDIR=/tmp", "--env", "HOME=/setup", c.Image, "setup-cmd", "tools"}
	if !slices.Equal(got, want) {
		t.Errorf("docker\n%v\nwant\n%v", got, want)
	}
	if env := readIfAny(logFile + ".env"); strings.Contains(env, "s3cret-value") {
		t.Error("the docker client inherits a job secret")
	}
	if err := remove(); err != nil {
		t.Error(err)
	}
	wantNoSetupLeft(t, c, tmp)
}

func TestRunSetupRefusesWhatItCannotRunSafely(t *testing.T) {
	logFile := fakeDocker(t)
	repo := initRepo(t)
	unpinned, _ := setupChecks(t, repo)
	unpinned.Image = "golang:1.27.1"
	if _, err := unpinned.RunSetup(t.Context(), headOf(t, repo), setupTools); err == nil || !strings.Contains(err.Error(), "not pinned") {
		t.Errorf("an unpinned image = %v", err)
	}
	c, _ := setupChecks(t, repo)
	if _, err := c.RunSetup(t.Context(), headOf(t, repo), SetupCommand{}); err == nil {
		t.Error("a command with no argv ran, which would run the image's own")
	}
	if log := readIfAny(logFile); log != "" {
		t.Errorf("docker ran: %s", log)
	}
}

// TestSetupChangesOnlyAGatesHome holds each container that runs the repository's
// tests to its command without a setup, but for HOME and the read-only folder.
func TestSetupChangesOnlyAGatesHome(t *testing.T) {
	c, dir := testContainerChecks(t), initWebModule(t)
	runs := map[string]struct {
		text string
		run  func(ctx context.Context) error
	}{
		"a gate": {"gate-cmd", func(ctx context.Context) error { _, _, err := c.Run(ctx, dir, nil); return err }},
		"a package's tests": {"go test", func(ctx context.Context) error {
			_, _, err := c.RunPackageTest(ctx, dir, "./x")
			return err
		}},
		"the web tests": {"bun test", func(ctx context.Context) error {
			_, _, _, err := c.RunWeb(ctx, dir, "test")
			return err
		}},
	}
	for name, r := range runs {
		for _, services := range [][]string{nil, {servicePostgres}} {
			t.Run(name+" with services "+strings.Join(services, ","), func(t *testing.T) {
				flags := func(setup *SetupCommand) []string {
					logFile := fakePostgresDocker(t)
					cfg := &ChecksConfig{Gates: []CheckGate{{Name: "one", Argv: []string{"gate-cmd"}, Dir: "."}}, Services: services, Setup: setup}
					if err := r.run(withChecksConfig(context.Background(), cfg)); err != nil {
						t.Fatal(err)
					}
					args := gateFlags(t, logFile, r.text)
					network := slices.Index(args, "--network") + 1
					if joined := strings.HasPrefix(args[network], "container:"+postgresPrefix); joined {
						args[network] = "POSTGRES"
					} else if args[network] != "none" {
						t.Errorf("network = %s", args[network])
					}
					return args
				}
				want := flags(nil)
				if strings.Contains(strings.Join(want, " "), "/setup") {
					t.Fatalf("with no setup the command names its folder: %v", want)
				}
				home := slices.IndexFunc(want, func(a string) bool { return strings.HasPrefix(a, "HOME=") })
				want[home] = "HOME=/setup"
				want = slices.Insert(want, slices.Index(want, "--workdir"), "--mount", "type=bind,src="+c.SetupDir+",dst=/setup,readonly")
				if got := flags(&setupTools); !slices.Equal(got, want) {
					t.Errorf("with a setup\n%v\nwant\n%v", got, want)
				}
			})
		}
	}
}

func TestSetupMountsForGatelessDefaultGates(t *testing.T) {
	logFile := fakeDocker(t)
	c, dir := testContainerChecks(t), initModule(t)
	cfg := &ChecksConfig{Setup: &setupTools}
	if gate, output, err := c.Run(withChecksConfig(context.Background(), cfg), dir, nil); err != nil || gate != "" {
		t.Fatalf("Run = %q, %q, %v; want the default gates passing", gate, output, err)
	}
	calls := gateCalls(t, logFile)
	if len(calls) == 0 {
		t.Fatal("no default gate ran")
	}
	mount := bindMount(c.SetupDir, containerSetupDir, true)
	for _, args := range calls {
		if !slices.Contains(flagValues(args, "--mount"), mount) {
			t.Errorf("gate mounts = %v, want the setup folder %s", flagValues(args, "--mount"), mount)
		}
		if !slices.Contains(flagValues(args, "--env"), "HOME="+containerSetupDir) {
			t.Errorf("gate env = %v, want HOME=%s", flagValues(args, "--env"), containerSetupDir)
		}
	}
}

func TestAGuardProbeCarriesTheChecksFileToTheWebTests(t *testing.T) {
	cfg := &ChecksConfig{Setup: &setupTools}
	var got *ChecksConfig
	d := BuildDeps{ChecksConfig: cfg, WebBun: func(ctx context.Context, _ string, _ ...string) (string, string, bool, error) {
		got = checksConfigFrom(ctx)
		return "", "", false, nil
	}}
	if _, _, err := runMutantTests(t.Context(), d, t.TempDir(), mutant{web: true}); err != nil || got != cfg {
		t.Fatalf("the web tests saw %+v, %v; want the starting commit's checks file", got, err)
	}
}

func TestAFailedSetupStopsTheRunBeforeTheAgent(t *testing.T) {
	const noise = "reading https://proxy.golang.org/x: I/O timeout, unexpected EOF"
	tests := []struct {
		name string
		env  map[string]string
		want []string
	}{
		{"exits non-zero", map[string]string{"DOCKER_FAKE_FAIL": "setup-cmd", "DOCKER_FAKE_STDERR": noise}, []string{"exit status 1", "boom", "reading https://"}},
		{"cannot start", map[string]string{"DOCKER_FAKE_FAIL": "setup-cmd", "DOCKER_FAKE_CODE": "127"}, []string{"exit status 127"}},
		{"runs too long", map[string]string{"DOCKER_FAKE_HANG": "setup-cmd", "DOCKER_FAKE_NOISE": "5000"}, []string{"it ran past 1s", "xxx"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logFile := fakeDocker(t)
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			repo := initRepo(t)
			commitChecksFile(t, repo, setupChecksFile)
			c, tmp := setupChecks(t, repo)
			if tt.env["DOCKER_FAKE_HANG"] != "" {
				c.setupTimeout = time.Second
			}
			agent := &fakeAgent{}
			deps, _, reported := testDeps(validObjects(), agent)
			deps.Setup = c.RunSetup
			_, err := Build(context.Background(), deps, testConfig(t, repo))
			var stop *StopError
			if !errors.As(err, &stop) || stop.Reason != StopChecksRun || agent.calls != 0 {
				t.Fatalf("Build = %v after %d agent calls, want checks-run after none", err, agent.calls)
			}
			d := reported.last(t).StopDetail
			for _, want := range append(tt.want, `the setup command "setup-cmd tools" failed`) {
				if !strings.Contains(d, want) {
					t.Errorf("detail %q lacks %q", d, want)
				}
			}
			if len(d) > 1300 {
				t.Errorf("detail is %d bytes", len(d))
			}
			if class := ClassifyTransient(d); class != "" {
				t.Errorf("detail %q reads as the transient fault %s", d, class)
			}
			wantNoSetupLeft(t, c, tmp)
			calls := dockerCalls(t, logFile)
			if killed := calls[len(calls)-1][0] == "kill"; killed != (tt.env["DOCKER_FAKE_HANG"] != "") {
				t.Errorf("docker calls = %v", calls)
			}
		})
	}
}

func TestALongSetupCommandLeavesRoomForItsOutput(t *testing.T) {
	argv := slices.Repeat([]string{strings.Repeat("a", maxGateArgChars)}, maxGateArgv)
	d := BuildDeps{Setup: func(context.Context, string, SetupCommand) (func() error, error) {
		return nil, errors.New("exit status 1: " + strings.Repeat("x", setupOutputTail-3) + "end")
	}}
	_, err := runSetup(t.Context(), d, "HEAD", SetupCommand{Argv: argv})
	if err == nil || !strings.HasSuffix(truncate(err.Error(), stopDetailLimit), "end") {
		t.Fatalf("the detail loses the end of the output: %v", err)
	}
}

func TestPrintableTail(t *testing.T) {
	for _, tt := range []struct {
		name, in, want string
		n              int
	}{
		{"newlines and tabs stay", "a\n\tb\n", "a\n\tb", 9},
		{"other control characters go", "\x1b[31mé\r\x00\u009b\x7f!", "[31mé!", 9},
		{"they take none of the tail", "why" + strings.Repeat("\x00", 9), "why", 3},
		{"the end is what is kept", "first last", "last", 4},
	} {
		if got := printableTail(tt.in, tt.n); got != tt.want {
			t.Errorf("%s: printableTail(%q, %d) = %q, want %q", tt.name, tt.in, tt.n, got, tt.want)
		}
	}
}

func TestAFailedSetupQuotesNoControlCharacters(t *testing.T) {
	fakeDocker(t)
	t.Setenv("DOCKER_FAKE_FAIL", "setup-cmd")
	t.Setenv("DOCKER_FAKE_STDERR", "\x1b[2Jwhy"+strings.Repeat("\a", setupOutputTail))
	repo := initRepo(t)
	c, _ := setupChecks(t, repo)
	_, err := c.RunSetup(t.Context(), headOf(t, repo), setupTools)
	if err == nil || !strings.HasSuffix(err.Error(), "boom\n[2Jwhy") {
		t.Fatalf("RunSetup = %q, want the output without its control characters", err)
	}
}

func TestABuildThatCannotRunItsSetupStops(t *testing.T) {
	repo := initRepo(t)
	commitChecksFile(t, repo, setupChecksFile)
	agent := &fakeAgent{}
	deps, _, _ := testDeps(validObjects(), agent)
	_, err := Build(context.Background(), deps, testConfig(t, repo))
	var stop *StopError
	if !errors.As(err, &stop) || stop.Reason != StopChecksRun || agent.calls != 0 {
		t.Fatalf("Build = %v after %d agent calls, want checks-run after none", err, agent.calls)
	}
	cfg := &ChecksConfig{Gates: []CheckGate{{Name: "a", Argv: []string{"true"}, Dir: "."}}, Setup: &setupTools}
	if gate, _, err := RunChecks(withChecksConfig(t.Context(), cfg), t.TempDir(), nil); err == nil || gate != "" {
		t.Errorf("host gates = %q, %v, want a refusal", gate, err)
	}
}

func TestACancelledSetupLeavesNothing(t *testing.T) {
	logFile := fakeDocker(t)
	t.Setenv("DOCKER_FAKE_HANG", "setup-cmd")
	repo := initRepo(t)
	c, tmp := setupChecks(t, repo)
	head := headOf(t, repo)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go cancelOnceRunning(ctx, cancel, logFile, "setup-cmd")
	if _, err := c.RunSetup(ctx, head, setupTools); !errors.Is(err, context.Canceled) {
		t.Fatalf("RunSetup = %v, want the cancellation", err)
	}
	if calls := dockerCalls(t, logFile); calls[len(calls)-1][0] != "kill" {
		t.Errorf("docker calls = %v, want a kill last", calls)
	}
	wantNoSetupLeft(t, c, tmp)
}

func TestSetupLimitIsTenMinutes(t *testing.T) {
	if defaultSetupTimeout != 10*time.Minute {
		t.Errorf("limit = %s", defaultSetupTimeout)
	}
}

func TestABuildWithNoSetupStartsNoSetupContainer(t *testing.T) {
	logFile := fakeDocker(t)
	repo := initRepo(t)
	commitChecksFile(t, repo, `{"gates":[{"name":"one","argv":["gate-cmd"]}]}`)
	c, _ := setupChecks(t, repo)
	deps, _, _ := testDeps(validObjects(), &fakeAgent{edit: edit("x.txt", "x\n")})
	deps.Setup, deps.Checks = c.RunSetup, c.Run
	if _, err := Build(context.Background(), deps, testConfig(t, repo)); err != nil {
		t.Fatal(err)
	}
	calls := dockerCalls(t, logFile)
	if len(calls) != 1 || !isGate(calls[0]) || slices.ContainsFunc(calls[0], func(a string) bool { return strings.Contains(a, "/setup") }) {
		t.Fatalf("docker calls = %v, want the gate alone, with no setup folder", calls)
	}
}

func TestBreakTransientMarkersBreaksEveryMarker(t *testing.T) {
	for _, sig := range transientSignatures {
		for _, m := range sig.markers {
			// U+0130 and U+212A lowercase to an ASCII i and k.
			odd := strings.NewReplacer("i", "\u0130", "k", "\u212a").Replace(m)
			for _, s := range []string{m, "a " + strings.ToUpper(m) + " b " + m, "é" + odd} {
				if ClassifyTransient(s) == "" {
					t.Errorf("%q is no marker, so it tests nothing", s)
				}
				got := breakTransientMarkers(s)
				if ClassifyTransient(got) != "" || strings.ReplaceAll(got, "·", "") != s {
					t.Errorf("breakTransientMarkers(%q) = %q", s, got)
				}
			}
		}
	}
	if got := breakTransientMarkers("make: *** [tools] Error 1"); got != "make: *** [tools] Error 1" {
		t.Errorf("text with no marker became %q", got)
	}
}

// TestExportCommitWritesTheCommittedBytes gives the repository every attribute
// that changes a checkout or an archive, and a filter that would run a command.
func TestExportCommitWritesTheCommittedBytes(t *testing.T) {
	repo, ran := initRepo(t), filepath.Join(t.TempDir(), "ran")
	want := map[string]string{
		"a.txt":        "one\ntwo\n$Id$\n",
		"a.bin":        "pointer\n",
		"hidden":       "kept\n",
		"subst":        "$Format:%H$\n",
		"wide":         "narrow\n",
		"crlf":         "a\r\nb\r\n",
		"dir/run.sh":   "#!/bin/sh\n",
		"dir/ünï code": "x\n",
	}
	for name, body := range want {
		writeRepoFile(t, repo, name, body)
	}
	if err := os.Chmod(filepath.Join(repo, "dir/run.sh"), 0o700); err != nil {
		t.Fatal(err)
	}
	for link, target := range map[string]string{"out": "/etc/passwd", "outdir": "../..", "in": "a.txt"} {
		if err := os.Symlink(target, filepath.Join(repo, link)); err != nil {
			t.Fatal(err)
		}
	}
	// The attributes come after the files, so git stores each file as written.
	mustGit(t, repo, "add", ".")
	const attributes = "* text=auto eol=crlf ident\n*.bin filter=evil\nhidden export-ignore\nsubst export-subst\nwide working-tree-encoding=UTF-16\n"
	want[".gitattributes"] = attributes
	writeRepoFile(t, repo, ".gitattributes", attributes)
	mustGit(t, repo, "add", ".gitattributes")
	mustGit(t, repo, "update-index", "--add", "--cacheinfo", "160000,"+strings.Repeat("1", 40)+",sub")
	mustGit(t, repo, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "files")
	head := headOf(t, repo)
	mustGit(t, repo, "config", "filter.evil.smudge", "touch "+ran)
	mustGit(t, repo, "config", "filter.evil.required", "true")
	mustGit(t, repo, "config", "core.autocrlf", "true")
	writeRepoFile(t, repo, ".git/hooks/post-checkout", "#!/bin/sh\ntouch "+ran+"\n")
	if err := os.Chmod(filepath.Join(repo, ".git/hooks/post-checkout"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeRepoFile(t, repo, "a.txt", "edited, not committed\n")
	writeRepoFile(t, repo, "gha-creds.json", "secret")

	tmp := t.TempDir()
	files := filepath.Join(tmp, "files")
	if err := exportCommit(t.Context(), filepath.Join(repo, ".git"), head, filepath.Join(tmp, "git"), files); err != nil {
		t.Fatal(detail(err))
	}
	for name, body := range want {
		if got, err := os.ReadFile(filepath.Join(files, name)); err != nil || string(got) != body {
			t.Errorf("%s = %q, %v, want %q", name, got, err, body)
		}
	}
	for link, target := range map[string]string{"out": "/etc/passwd", "outdir": "../..", "in": "a.txt"} {
		if got, err := os.Readlink(filepath.Join(files, link)); err != nil || got != target {
			t.Errorf("%s links to %q, %v, want %q", link, got, err, target)
		}
	}
	entries, err := os.ReadDir(files)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if wantNames := []string{".gitattributes", "README.md", "a.bin", "a.txt", "crlf", "dir", "hidden", "in", "out", "outdir", "sub", "subst", "wide"}; !slices.Equal(names, wantNames) {
		t.Errorf("copied %v, want %v", names, wantNames)
	}
	for name, exec := range map[string]bool{"dir/run.sh": true, "a.txt": false} {
		if info, err := os.Stat(filepath.Join(files, name)); err != nil || (info.Mode()&0o100 != 0) != exec {
			t.Errorf("%s: %v, %v, want executable = %v", name, info, err, exec)
		}
	}
	if _, err := os.Stat(ran); err == nil {
		t.Error("a filter or hook of the repository ran on the host")
	}
}

func TestRemoveTreeRemovesReadOnlyDirectoriesAndFollowsNoLink(t *testing.T) {
	outside := t.TempDir()
	if err := os.Chmod(outside, 0o500); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "setup")
	writeRepoFile(t, dir, "mod/x@v1/go.mod", "module x\n")
	if err := os.Symlink(outside, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"mod/x@v1", "mod"} {
		if err := os.Chmod(filepath.Join(dir, d), 0o500); err != nil {
			t.Fatal(err)
		}
	}
	if err := removeTree(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("%s remains: %v", dir, err)
	}
	if info, err := os.Stat(outside); err != nil || info.Mode().Perm() != 0o500 {
		t.Errorf("the link's target became %v, %v", info, err)
	}
	if err := removeTree(dir); err != nil {
		t.Errorf("a missing folder = %v", err)
	}
}

// liveSetupScript records what the setup container can see and leaves a tool,
// and a read-only directory that a plain removal would fail on.
const liveSetupScript = `set -eu
[ "$(cat VERSION)" = 1 ]
[ ! -e .git ] && [ ! -e untracked ]
! touch /work/x 2>/dev/null
[ "$HOME" = /setup ] && [ "$TMPDIR" = /tmp ]
grep -E ' /(work|setup) | /var/run/docker' /proc/self/mounts | cut -d' ' -f2 > /setup/mounts
env | cut -d= -f1 | sort > /setup/env
curl -fsS -o /setup/sum https://sum.golang.org/latest
mkdir -p "$HOME/bin" "$HOME/ro"
printf '#!/bin/sh\necho tool-ran\n' > "$HOME/bin/tool"
chmod 700 "$HOME/bin/tool"
touch "$HOME/ro/f"
chmod 500 "$HOME/ro"
`

func TestLiveSetupFillsAFolderTheGatesReadAndCannotWrite(t *testing.T) {
	logFile := recordRealDocker(t)
	repo := initRepo(t)
	writeRepoFile(t, repo, "VERSION", "1\n")
	writeRepoFile(t, repo, "setup.sh", liveSetupScript)
	writeRepoFile(t, repo, "go.mod", "module example.com/x\n\ngo 1.22\n")
	writeRepoFile(t, repo, "x_test.go", "package x\n\nimport \"testing\"\n\nfunc TestX(t *testing.T) { t.Log(\"ran\") }\n")
	writeRepoFile(t, repo, "x.test.ts", "import { expect, test } from \"bun:test\";\ntest(\"x\", () => expect(1).toBe(1));\n")
	mustGit(t, repo, "add", ".")
	mustGit(t, repo, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "files")
	head := headOf(t, repo)
	writeRepoFile(t, repo, "VERSION", "2\n")
	writeRepoFile(t, repo, "untracked", "x")

	c := liveFetchChecks(t)
	tmp := t.TempDir()
	c.GitCommonDir = filepath.Join(repo, ".git")
	t.Setenv("TMPDIR", tmp)
	setup := SetupCommand{Argv: []string{"sh", "setup.sh"}}
	remove, err := c.RunSetup(t.Context(), head, setup)
	if err != nil {
		t.Fatal(err)
	}
	if got := readIfAny(filepath.Join(c.SetupDir, "mounts")); got != "/work\n/setup\n" && got != "/setup\n/work\n" {
		t.Errorf("mounts seen by setup = %q", got)
	}
	if env := strings.Fields(readIfAny(filepath.Join(c.SetupDir, "env"))); slices.ContainsFunc(env, func(n string) bool {
		// The image's own, docker's HOSTNAME and the shell's PWD and SHLVL.
		return !slices.Contains([]string{"HOME", "TMPDIR", "PATH", "HOSTNAME", "PWD", "OLDPWD", "SHLVL", "_", "GOLANG_VERSION", "GOPATH", "GOTOOLCHAIN"}, n)
	}) {
		t.Errorf("environment seen by setup = %v", env)
	}

	sh := func(name, script string) CheckGate {
		return CheckGate{Name: name, Argv: []string{"sh", "-c", script}, Dir: "."}
	}
	cfg := &ChecksConfig{Setup: &setup, Gates: []CheckGate{
		sh("tool", `[ "$(/setup/bin/tool)" = tool-ran ] && [ "$HOME" = /setup ]`),
		sh("no-write", `! touch "$HOME/new" && ! rm "$HOME/bin/tool" && ! chmod 755 "$HOME/bin/tool"`),
		sh("no-network", `! curl -sS -m 5 https://sum.golang.org/latest`),
		{Name: "vet", Argv: []string{"go", "vet", "./..."}, Dir: "."},
		{Name: "test", Argv: []string{"go", "test", "-race", "./..."}, Dir: "."},
		{Name: "bun", Argv: []string{"bun", "test"}, Dir: "."},
	}}
	ctx := withChecksConfig(t.Context(), cfg)
	writeRepoFile(t, repo, "package.json", `{"name":"x"}`)
	writeRepoFile(t, repo, "bun.lock", "{\n  \"lockfileVersion\": 1,\n  \"workspaces\": {\"\": {\"name\": \"x\"}},\n  \"packages\": {}\n}\n")
	if gate, out, err := c.Run(ctx, repo, nil); err != nil || gate != "" {
		t.Fatalf("Run = %q, %v:\n%s", gate, err, out)
	}
	if failed, out, err := c.RunPackageTest(ctx, repo, "."); err != nil || failed {
		t.Errorf("package test = %v, %v:\n%s", failed, err, out)
	}

	var names []string
	for _, call := range callsRunning(dockerCalls(t, logFile), "setup.sh") {
		names = append(names, flagValues(call, "--name")...)
	}
	if err := remove(); err != nil {
		t.Error(err)
	}
	wantNoSetupLeft(t, c, tmp)
	if len(names) != 1 || containerExists(t, names[0]) {
		t.Errorf("setup containers = %v, want one, gone", names)
	}
}

func TestLiveSetupThatFailsLeavesNoContainerOrFolder(t *testing.T) {
	logFile := recordRealDocker(t)
	repo := initRepo(t)
	c, tmp := setupChecks(t, repo)
	for _, tt := range []struct {
		argv  []string
		limit time.Duration
		want  string
	}{
		{[]string{"sh", "-c", "echo why >&2; mkdir -p $HOME/a; chmod 500 $HOME/a; exit 3"}, time.Minute, "exit status 3: why"},
		{[]string{"no-such-command"}, time.Minute, "no-such-command"},
		{[]string{"sh", "-c", "while :; do date > $HOME/$(date +%N); done"}, 3 * time.Second, "ran past 3s"},
	} {
		c.setupTimeout = tt.limit
		if _, err := c.RunSetup(t.Context(), headOf(t, repo), SetupCommand{Argv: tt.argv}); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%v = %v, want %q", tt.argv, err, tt.want)
		}
		wantNoSetupLeft(t, c, tmp)
	}
	runs := callsRunning(dockerCalls(t, logFile), "dst=/setup")
	if len(runs) != 3 {
		t.Fatalf("%d setup containers", len(runs))
	}
	for _, r := range runs {
		if name := flagValues(r, "--name")[0]; containerExists(t, name) {
			t.Errorf("%s still exists", name)
		}
	}
}

func TestLiveSetupContainerIsHardenedOnTheDefaultNetwork(t *testing.T) {
	recordRealDocker(t)
	c, _ := setupChecks(t, initRepo(t))
	files := t.TempDir()
	if err := os.Mkdir(c.SetupDir, 0o700); err != nil {
		t.Fatal(err)
	}
	name, err := containerName(checksContainerPrefix)
	if err != nil {
		t.Fatal(err)
	}
	cmd := hardenedRunCommand(t.Context(), c.setupRun(name, files, []string{"sh", "-c", "touch /setup/up; sleep 60"}))
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = killContainer(t.Context(), name); _ = cmd.Wait() }()
	for i := 0; i < 300 && readUp(c.SetupDir) != nil; i++ {
		time.Sleep(100 * time.Millisecond)
	}
	raw, err := dockerOutput(t.Context(), "inspect", name)
	if err != nil {
		t.Fatal(err)
	}
	var got []struct {
		Mounts []struct {
			Destination string
			RW          bool
		}
		HostConfig struct {
			NetworkMode    string
			ReadonlyRootfs bool
			CapDrop        []string
			SecurityOpt    []string
		}
	}
	if err := json.Unmarshal([]byte(raw), &got); err != nil || len(got) != 1 {
		t.Fatalf("docker inspect: %v", err)
	}
	h := got[0].HostConfig
	if (h.NetworkMode != "bridge" && h.NetworkMode != "default") || !h.ReadonlyRootfs || !slices.Equal(h.CapDrop, []string{"ALL"}) || !slices.Equal(h.SecurityOpt, []string{"no-new-privileges"}) {
		t.Errorf("host config = %+v", h)
	}
	rw := map[string]bool{}
	for _, m := range got[0].Mounts {
		rw[m.Destination] = m.RW
	}
	if work, ok := rw["/work"]; len(rw) != 2 || !ok || work || !rw["/setup"] {
		t.Errorf("mounts = %v, want /work read-only and /setup writable", rw)
	}
}

func readUp(dir string) error {
	_, err := os.Stat(filepath.Join(dir, "up"))
	return err
}
