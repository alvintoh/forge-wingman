package runner

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// pinnedChecksImage is the checks image model.yml pulls and passes to the runner.
func pinnedChecksImage(t *testing.T) string {
	t.Helper()
	yml, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "model.yml"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^\s+CHECKS_IMAGE: (\S+)$`).FindSubmatch(yml)
	if m == nil {
		t.Fatal("model.yml sets no CHECKS_IMAGE")
	}
	return string(m[1])
}

// fakeDocker puts a docker script first on PATH that logs each invocation's
// arguments, one invocation per line, to the returned file. DOCKER_FAKE_FAIL
// names an argument whose run prints "boom", and DOCKER_FAKE_STDERR to stderr,
// and exits DOCKER_FAKE_CODE (1 by default); DOCKER_FAKE_LIST makes gofmt list a file; DOCKER_FAKE_HANG names an
// argument whose run hangs, or is 1 to hang every run; DOCKER_FAKE_FLOOD prints
// that many bytes to stdout and to stderr followed by END, and on a failing run
// prints them to stderr before DOCKER_FAKE_STDERR; DOCKER_FAKE_LOG is what docker logs
// prints; DOCKER_FAKE_FAIL_FETCH fails every package fetch;
// DOCKER_FAKE_SLOW_RM is how many seconds a removal takes; DOCKER_FAKE_NOISE is
// how many bytes a hanging run prints first; DOCKER_FAKE_REMOVE is a path the go
// test gate deletes; DOCKER_FAKE_KILL_ERROR is what a failing docker kill prints. Each invocation's
// environment is appended to logFile+".env".
func fakeDocker(t *testing.T) (logFile string) {
	t.Helper()
	bin := t.TempDir()
	logFile = filepath.Join(t.TempDir(), "docker.log")
	script := `#!/bin/sh
{ printf '%s\037' "$@"; printf '\n'; } >> "` + logFile + `"
env >> "` + logFile + `.env"
[ "$1" = kill ] && [ -n "$DOCKER_FAKE_KILL_ERROR" ] && { echo "$DOCKER_FAKE_KILL_ERROR" >&2; exit 1; }
[ "$1" = kill ] && exit 0
[ -n "$DOCKER_FAKE_REMOVE" ] && case "$*" in *"go test"*) rm -rf "$DOCKER_FAKE_REMOVE";; esac
[ "$1" = rm ] && [ -n "$DOCKER_FAKE_SLOW_RM" ] && sleep "$DOCKER_FAKE_SLOW_RM"
[ "$1" = logs ] && { printf '%s\n' "$DOCKER_FAKE_LOG"; exit 0; }
case "$DOCKER_FAKE_FAIL_FETCH $*" in 1*"--network wingman-egress-net-"*) echo boom; exit 1;; esac
for a in "$@"; do
	if [ -n "$DOCKER_FAKE_FAIL" ] && [ "$a" = "$DOCKER_FAKE_FAIL" ]; then echo boom; [ -n "$DOCKER_FAKE_FLOOD" ] && head -c "$DOCKER_FAKE_FLOOD" /dev/zero | tr '\0' y >&2; printf '%s' "$DOCKER_FAKE_STDERR" >&2; exit "${DOCKER_FAKE_CODE:-1}"; fi
	if [ -n "$DOCKER_FAKE_LIST" ] && [ "$a" = gofmt ]; then echo x.go; exit 0; fi
	if [ -n "$DOCKER_FAKE_HANG" ] && [ "$a" = "$DOCKER_FAKE_HANG" ]; then
		[ -n "$DOCKER_FAKE_NOISE" ] && head -c "$DOCKER_FAKE_NOISE" /dev/zero | tr '\0' x
		exec sleep 30
	fi
done
[ "$DOCKER_FAKE_HANG" = 1 ] && exec sleep 30
[ -n "$DOCKER_FAKE_FLOOD" ] && { head -c "$DOCKER_FAKE_FLOOD" /dev/zero | tr '\0' x; printf END; head -c "$DOCKER_FAKE_FLOOD" /dev/zero | tr '\0' y >&2; printf END >&2; exit 0; }
exit 0
`
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return logFile
}

// dockerCalls reads fakeDocker's log back, one argument list per invocation.
func dockerCalls(t *testing.T, logFile string) [][]string {
	t.Helper()
	raw, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	var calls [][]string
	for line := range strings.Lines(string(raw)) {
		calls = append(calls, strings.Split(strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\x1f"), "\x1f"))
	}
	return calls
}

// isFetch reports whether args is a package fetch: a docker run on an egress
// proxy's internal network.
func isFetch(args []string) bool {
	network := flagValues(args, "--network")
	return args[0] == "run" && len(network) == 1 && strings.HasPrefix(network[0], egressNetworkPrefix)
}

// isGate reports whether args is a gate's run: one given no network.
func isGate(args []string) bool {
	return args[0] == "run" && slices.Equal(flagValues(args, "--network"), []string{"none"})
}

// gateCalls is dockerCalls's gate runs, and the kill that stops one, without the
// package fetches that precede them or a proxy's own calls.
func gateCalls(t *testing.T, logFile string) [][]string {
	t.Helper()
	return slices.DeleteFunc(dockerCalls(t, logFile), func(args []string) bool { return !isGate(args) && args[0] != "kill" })
}

// packageCalls is dockerCalls's gate and fetch runs in the order they started.
func packageCalls(t *testing.T, logFile string) [][]string {
	t.Helper()
	return slices.DeleteFunc(dockerCalls(t, logFile), func(args []string) bool { return !isGate(args) && !isFetch(args) })
}

// fetchCalls is dockerCalls's package fetches alone.
func fetchCalls(t *testing.T, logFile string) [][]string {
	t.Helper()
	return slices.DeleteFunc(dockerCalls(t, logFile), func(args []string) bool { return !isFetch(args) })
}

// testLinter is a golangci-lint binary a test can mount.
func testLinter(t *testing.T) string {
	t.Helper()
	linter := filepath.Join(t.TempDir(), "golangci-lint")
	if err := os.WriteFile(linter, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return linter
}

// testContainerChecks is a valid configuration whose paths exist.
func testContainerChecks(t *testing.T) ContainerChecks {
	t.Helper()
	return ContainerChecks{Image: pinnedChecksImage(t), ModCache: t.TempDir(), Linter: testLinter(t), GitCommonDir: t.TempDir(),
		Bun: fakeBun(t, filepath.Join(t.TempDir(), "bun")), BunCache: t.TempDir(), ProxyBin: "/bin/wingman-runner",
		SetupDir: filepath.Join(t.TempDir(), "setup")}
}

// fakeBun writes a bun script at path that logs each invocation — the path it
// was run as, the working directory it ran in, then its arguments, one
// \x1f-separated line per invocation — to bunLog(path), and that prints "boom",
// exits 1 and logs nothing while bunFails has armed bunFail(path).
//
// A marker file rather than an environment variable, as fakeDocker uses: a gate
// subprocess runs under checkCmdEnv's allow-list, which admits no variable a
// test invents, and the docker CLI is allowed DOCKER_* alone.
func fakeBun(t *testing.T, path string) string {
	t.Helper()
	script := `#!/bin/sh
want=$(cat "` + bunFail(path) + `" 2>/dev/null)
for a in "$@"; do
	if [ -n "$want" ] && [ "$a" = "$want" ]; then echo boom; exit 1; fi
done
{ printf '%s\037' "$0" "$(pwd)" "$@"; printf '\n'; } >> "` + bunLog(path) + `"
`
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

// bunLog is where the bun script at path logs.
func bunLog(path string) string { return path + ".log" }

// bunFail is the marker the bun script at path reads its failing argument from.
func bunFail(path string) string { return path + ".fail" }

// bunFails arms the bun script at path to fail when one of its arguments is arg.
func bunFails(t *testing.T, path, arg string) {
	t.Helper()
	if err := os.WriteFile(bunFail(path), []byte(arg), 0o600); err != nil {
		t.Fatal(err)
	}
}

// bunCalls reads the log of the bun script at path back, one invocation's path,
// working directory and arguments per entry.
func bunCalls(t *testing.T, path string) [][]string {
	t.Helper()
	return dockerCalls(t, bunLog(path))
}

// webTouched is a run's changed paths for a diff that touches the front end.
var webTouched = []string{"internal/runner/checks.go", webDir + "/src/app.tsx"}

// initWebModule is a module whose web directory exists, as a diff that touches
// web implies, so the bun install's working directory resolves. The path comes
// back fully resolved, since a shell run in it reports the resolved path
// (macOS's temporary directory sits behind a symlink).
func initWebModule(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(initModule(t))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, webDir), 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

// flagValues is every value args gives flag.
func flagValues(args []string, flag string) []string {
	var vals []string
	for i, a := range args {
		if a == flag && i+1 < len(args) {
			vals = append(vals, args[i+1])
		}
	}
	return vals
}

func TestContainerChecksRunEachGateInAContainerWithNoNetworkAndOnlyItsMounts(t *testing.T) {
	logFile := fakeDocker(t)
	c := testContainerChecks(t)
	dir := initModule(t)

	gate, output, err := c.Run(context.Background(), dir, nil)
	if err != nil || gate != "" {
		t.Fatalf("Run = %q, %q, %v, want a clean pass", gate, output, err)
	}
	calls := gateCalls(t, logFile)
	var commands []string
	for _, args := range calls {
		if args[0] != "run" || !slices.Contains(args, "--rm") || !slices.Contains(args, "--init") {
			t.Fatalf("docker %v, want docker run --rm --init", args)
		}
		if got := flagValues(args, "--network"); !slices.Equal(got, []string{"none"}) {
			t.Errorf("--network %v, want none", got)
		}
		if got := flagValues(args, "--tmpfs"); !slices.Equal(got, []string{"/tmp:exec"}) {
			t.Errorf("--tmpfs %v, want /tmp:exec alone", got)
		}
		for _, f := range []string{"-v", "--volume", "--env-file", "--privileged", "--net", "-e"} {
			if slices.Contains(args, f) {
				t.Errorf("docker run carries %s: %v", f, args)
			}
		}
		at := slices.Index(args, c.Image)
		if at < 0 {
			t.Fatalf("docker run %v does not name the configured image", args)
		}
		commands = append(commands, strings.Join(args[at+1:], " "))

		mounts := flagValues(args, "--mount")
		var cache string
		for _, m := range mounts {
			if src, ok := strings.CutSuffix(m, ",dst=/cache"); ok {
				cache = strings.TrimPrefix(src, "type=bind,src=")
			}
		}
		if !strings.HasPrefix(cache, filepath.Join(os.TempDir(), "wingman-checks-")) {
			t.Errorf("build cache at %q, want a throwaway directory", cache)
		}
		wantMounts := []string{
			"type=bind,src=" + dir + ",dst=/work",
			"type=bind,src=" + c.ModCache + ",dst=/gomodcache,readonly",
			"type=bind,src=" + cache + ",dst=/cache",
			"type=bind,src=" + c.Linter + ",dst=/usr/local/bin/golangci-lint,readonly",
			"type=bind,src=" + c.GitCommonDir + ",dst=" + c.GitCommonDir + ",readonly",
		}
		if !slices.Equal(mounts, wantMounts) {
			t.Errorf("mounts = %v, want only %v", mounts, wantMounts)
		}
		if _, err := os.Stat(cache); !os.IsNotExist(err) {
			t.Errorf("build cache %s outlived the round: %v", cache, err)
		}
		goFlags := "GOFLAGS=-mod=readonly -buildvcs=false"
		if slices.Contains(args, "test") {
			goFlags += " -timeout=20m"
		}
		wantEnv := []string{
			"GOMODCACHE=/gomodcache", "GOCACHE=/cache/go-build", "GOLANGCI_LINT_CACHE=/cache/lint",
			"TMPDIR=/tmp", "HOME=/cache/home", "GOPROXY=off", goFlags,
			"GOTOOLCHAIN=local",
		}
		if got := flagValues(args, "--env"); !slices.Equal(got, wantEnv) {
			t.Errorf("env = %v, want %v", got, wantEnv)
		}
	}
	want := []string{"gofmt -l .", "go vet ./...", "golangci-lint run", "go test -race -shuffle=on -cover ./..."}
	if !slices.Equal(commands, want) {
		t.Fatalf("gates ran %q, want %q", commands, want)
	}
}

// A package's own limit names the hung test, so the container's must leave room for it after the
// packages compile; a limit the caller set still holds.
func TestTheDefaultTestGateOutlastsGoTestsLimit(t *testing.T) {
	limit, err := time.ParseDuration(strings.TrimPrefix(goTestTimeoutFlag, "-timeout="))
	if err != nil || limit != 20*time.Minute {
		t.Fatalf("go test's limit is %s, %v, want 20 minutes", limit, err)
	}
	var c ContainerChecks
	if got := c.forDefaultTests().gateTimeout(); got < limit+5*time.Minute {
		t.Errorf("the test gate is stopped at %s, want five minutes past go test's %s", got, limit)
	}
	if got := c.gateTimeout(); got != 15*time.Minute {
		t.Errorf("every other gate is stopped at %s, want 15 minutes", got)
	}
	c.GateTimeout = time.Second
	if got := c.forDefaultTests().gateTimeout(); got != time.Second {
		t.Errorf("a set limit became %s, want it kept", got)
	}
}

// The other containers that run go test keep go's own limit, inside the bounds their callers set.
func TestOnlyTheDefaultTestGateGetsTheLongerLimit(t *testing.T) {
	configured := withChecksConfig(t.Context(), &ChecksConfig{Gates: []CheckGate{{Name: "test", Argv: []string{"go", "test", "./..."}, Dir: "."}}})
	for name, run := range map[string]func(c ContainerChecks, dir string) error{
		"a configured gate": func(c ContainerChecks, dir string) error {
			_, _, err := c.Run(configured, dir, nil)
			return err
		},
		"a repair gate": func(c ContainerChecks, dir string) error {
			_, _, err := c.RunRepairGates(t.Context(), dir)
			return err
		},
		"a guard probe": func(c ContainerChecks, dir string) error {
			_, _, err := c.RunPackageTest(t.Context(), dir, "./...")
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			logFile := fakeDocker(t)
			if err := run(testContainerChecks(t), initModule(t)); err != nil {
				t.Fatal(err)
			}
			tests := 0
			for _, args := range gateCalls(t, logFile) {
				if !slices.Contains(args, "test") {
					continue
				}
				tests++
				if !slices.Contains(args, "GOFLAGS=-mod=readonly -buildvcs=false") {
					t.Errorf("go test runs with %v, want go's own limit", flagValues(args, "--env"))
				}
			}
			if tests != 1 {
				t.Fatalf("%d go test containers, want 1", tests)
			}
		})
	}
}

func TestContainerChecksReportAFailingGateWithItsOutput(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]string
		want string
	}{
		{"gofmt lists a file", map[string]string{"DOCKER_FAKE_LIST": "1"}, checkGofmt},
		{"vet exits non-zero", map[string]string{"DOCKER_FAKE_FAIL": "vet"}, checkVet},
		{"test exits non-zero", map[string]string{"DOCKER_FAKE_FAIL": "-race"}, checkTest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeDocker(t)
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			gate, output, err := testContainerChecks(t).Run(context.Background(), initModule(t), nil)
			if err != nil {
				t.Fatal(err)
			}
			if gate != tt.want || output == "" {
				t.Fatalf("gate = %q, output = %q, want %q with its output", gate, output, tt.want)
			}
		})
	}
}

// TestContainerChecksRunTheWebStepsInFreshContainersOnlyWhenTheDiffTouchesWeb
// is the run's own verdict covering ci.yml's web job: a diff that does not
// touch web runs the Go gates alone and fetches no bun package, and one that does
// runs the web job's steps after them, each in a fresh container of the checks
// image.
func TestContainerChecksRunTheWebStepsInFreshContainersOnlyWhenTheDiffTouchesWeb(t *testing.T) {
	t.Run("a diff that does not touch web", func(t *testing.T) {
		logFile := fakeDocker(t)
		c := testContainerChecks(t)

		gate, output, err := c.Run(context.Background(), initWebModule(t), []string{"internal/runner/checks.go"})
		if err != nil || gate != "" {
			t.Fatalf("Run = %q, %q, %v, want a clean pass", gate, output, err)
		}
		want := []string{"gofmt -l .", "go vet ./...", "golangci-lint run", "go test -race -shuffle=on -cover ./..."}
		if got := imageCommands(t, gateCalls(t, logFile), c.Image); !slices.Equal(got, want) {
			t.Fatalf("a diff that does not touch web ran %q, want the Go gates alone %q", got, want)
		}
		if got := imageCommands(t, fetchCalls(t, logFile), c.Image); !slices.Equal(got, []string{"go mod download"}) {
			t.Errorf("fetches ran %q for a diff that does not touch web, want the Go modules alone", got)
		}
	})

	t.Run("a diff that touches web", func(t *testing.T) {
		logFile := fakeDocker(t)
		c := testContainerChecks(t)
		dir := initWebModule(t)

		gate, output, err := c.Run(context.Background(), dir, webTouched)
		if err != nil || gate != "" {
			t.Fatalf("Run = %q, %q, %v, want a clean pass", gate, output, err)
		}
		calls := gateCalls(t, logFile)
		if len(calls) != 8 {
			t.Fatalf("docker ran %d containers, want the four Go gates then the four web steps: %v", len(calls), calls)
		}
		var commands []string
		for _, args := range calls[4:] {
			if args[0] != "run" || !slices.Contains(args, "--rm") || !slices.Contains(args, "--init") {
				t.Fatalf("docker %v, want docker run --rm --init", args)
			}
			if got := flagValues(args, "--network"); !slices.Equal(got, []string{"none"}) {
				t.Errorf("--network %v, want none", got)
			}
			wantMounts := []string{
				"type=bind,src=" + dir + ",dst=/work",
				"type=bind,src=" + c.Bun + ",dst=" + containerBun + ",readonly",
				"type=bind,src=" + c.BunCache + ",dst=" + containerBunCache,
			}
			if got := flagValues(args, "--mount"); !slices.Equal(got, wantMounts) {
				t.Errorf("mounts = %v, want only %v", got, wantMounts)
			}
			if got := flagValues(args, "--workdir"); !slices.Equal(got, []string{containerWebDir}) {
				t.Errorf("--workdir %v, want %s", got, containerWebDir)
			}
			wantEnv := []string{"TMPDIR=/tmp", "HOME=/tmp", "BUN_INSTALL_CACHE_DIR=" + containerBunCache}
			if got := flagValues(args, "--env"); !slices.Equal(got, wantEnv) {
				t.Errorf("env = %v, want %v", got, wantEnv)
			}
			at := slices.Index(args, c.Image)
			if at < 0 {
				t.Fatalf("docker run %v does not name the configured image", args)
			}
			commands = append(commands, strings.Join(args[at+1:], " "))
		}
		want := []string{
			containerBun + " install --frozen-lockfile --offline",
			containerBun + " run lint",
			containerBun + " run fmt:check",
			containerBun + " run build",
		}
		if !slices.Equal(commands, want) {
			t.Fatalf("the web steps ran %q, want %q", commands, want)
		}

		if calls := packageCalls(t, logFile); !isFetch(calls[0]) || !isFetch(calls[1]) {
			t.Errorf("the first two containers were %v, want the Go and bun fetches ahead of every gate", calls[:2])
		}
	})
}

// TestContainerChecksNameTheFailingWebStep holds the cases the check gate must
// tell apart: each of the steps ci.yml's web job can fail at is named as
// itself, a clean web change passes with the steps run to the end, and a diff
// that does not touch web is left to the Go gates.
func TestContainerChecksNameTheFailingWebStep(t *testing.T) {
	tests := []struct {
		name    string
		changed []string
		failOn  string
		want    string
	}{
		{"an install failure", webTouched, "--frozen-lockfile", checkWebInstall},
		{"a lint failure", webTouched, "lint", checkWebLint},
		{"a fmt:check failure", webTouched, "fmt:check", checkWebFmtCheck},
		{"a build failure", webTouched, "build", checkWebBuild},
		{"a pass", webTouched, "", ""},
		{"a diff with no web change", []string{"internal/runner/checks.go"}, "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logFile := fakeDocker(t)
			if tt.failOn != "" {
				t.Setenv("DOCKER_FAKE_FAIL", tt.failOn)
			}
			gate, output, err := testContainerChecks(t).Run(context.Background(), initWebModule(t), tt.changed)
			if err != nil {
				t.Fatal(err)
			}
			if gate != tt.want {
				t.Fatalf("gate = %q, output = %q, want %q", gate, output, tt.want)
			}
			if tt.want != "" && output == "" {
				t.Fatal("no output captured for the failing step")
			}
			// A clean web change reaches the last of the steps, so this case
			// cannot pass with them skipped.
			if !touchesWeb(tt.changed) || tt.want != "" {
				return
			}
			calls := gateCalls(t, logFile)
			if last := calls[len(calls)-1]; !slices.Contains(last, "build") {
				t.Fatalf("a clean web change ended at %v, want its build step", last)
			}
		})
	}
}

// imageCommands is every docker invocation's argv after the image it names, the
// command each container ran.
func imageCommands(t *testing.T, calls [][]string, image string) []string {
	t.Helper()
	var commands []string
	for _, args := range calls {
		at := slices.Index(args, image)
		if at < 0 {
			t.Fatalf("docker run %v does not name the configured image", args)
		}
		commands = append(commands, strings.Join(args[at+1:], " "))
	}
	return commands
}

func TestContainerChecksFormatRunsTheFixingCommandInOneContainerWithNoNetwork(t *testing.T) {
	tests := []struct {
		gate    string
		command string
		workdir string
		mount   string
		absent  string
	}{
		{checkGofmt, "gofmt -w .", containerWorkDir, "dst=/gomodcache,readonly", ""},
		{checkWebFmtCheck, containerBun + " run fmt", containerWebDir, "dst=" + containerBun + ",readonly", "dst=" + containerBunCache},
	}
	for _, tt := range tests {
		t.Run(tt.gate, func(t *testing.T) {
			logFile := fakeDocker(t)
			c := testContainerChecks(t)
			dir := initWebModule(t)

			if err := c.Format(context.Background(), dir, tt.gate); err != nil {
				t.Fatal(err)
			}
			calls := gateCalls(t, logFile)
			if got := imageCommands(t, calls, c.Image); !slices.Equal(got, []string{tt.command}) {
				t.Fatalf("Format ran %q, want %q alone", got, tt.command)
			}
			args := calls[0]
			if got := flagValues(args, "--network"); !slices.Equal(got, []string{"none"}) {
				t.Errorf("--network %v, want none", got)
			}
			if got := flagValues(args, "--workdir"); !slices.Equal(got, []string{tt.workdir}) {
				t.Errorf("--workdir %v, want %s", got, tt.workdir)
			}
			mounts := flagValues(args, "--mount")
			if mounts[0] != "type=bind,src="+dir+",dst=/work" {
				t.Errorf("mounts = %v, want the worktree writable first", mounts)
			}
			if !slices.ContainsFunc(mounts, func(m string) bool { return strings.HasSuffix(m, tt.mount) }) {
				t.Errorf("mounts = %v, want one ending %s", mounts, tt.mount)
			}
			if tt.absent != "" && slices.ContainsFunc(mounts, func(m string) bool { return strings.HasSuffix(m, tt.absent) }) {
				t.Errorf("mounts = %v, want none ending %s: the fmt script reads no cache", mounts, tt.absent)
			}
		})
	}
}

func TestContainerChecksFormatErrorsOnlyWhenTheFormatterCannotRunAndRefusesAnUnknownGate(t *testing.T) {
	t.Run("a formatter that exits non-zero", func(t *testing.T) {
		fakeDocker(t)
		t.Setenv("DOCKER_FAKE_FAIL", "-w")
		if err := testContainerChecks(t).Format(context.Background(), initModule(t), checkGofmt); err != nil {
			t.Fatalf("Format = %v, want nil: the gate's re-check reports what the formatter could not fix", err)
		}
	})
	t.Run("docker failing to start the formatter", func(t *testing.T) {
		fakeDocker(t)
		t.Setenv("DOCKER_FAKE_FAIL", "-w")
		t.Setenv("DOCKER_FAKE_CODE", "125")
		if err := testContainerChecks(t).Format(context.Background(), initModule(t), checkGofmt); err == nil {
			t.Fatal("Format = nil, want an error for a container docker could not start")
		}
	})
	t.Run("a gate with no formatter", func(t *testing.T) {
		logFile := fakeDocker(t)
		if err := testContainerChecks(t).Format(context.Background(), initModule(t), checkVet); err == nil {
			t.Fatal("Format accepted a gate no formatter fixes")
		}
		if _, err := os.Stat(logFile); !os.IsNotExist(err) {
			t.Fatalf("docker ran for a gate no formatter fixes: %v", err)
		}
	})
}

func TestContainerChecksTreatDockerFailingToStartAGateAsAnError(t *testing.T) {
	fakeDocker(t)
	t.Setenv("DOCKER_FAKE_FAIL", "vet")
	t.Setenv("DOCKER_FAKE_CODE", "125")
	if gate, _, err := testContainerChecks(t).Run(context.Background(), initModule(t), nil); err == nil {
		t.Fatalf("Run reported gate %q, want an error for a container docker could not start", gate)
	}
}

func TestContainerChecksKillAGateThatTimesOutAndReportItFailed(t *testing.T) {
	logFile := fakeDocker(t)
	t.Setenv("DOCKER_FAKE_HANG", "gofmt")
	c := testContainerChecks(t)
	c.GateTimeout = time.Second

	start := time.Now()
	gate, output, err := c.Run(context.Background(), initModule(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	if gate != checkGofmt || !strings.Contains(output, "stopped after 1s") {
		t.Fatalf("gate = %q, output = %q, want gofmt reported stopped", gate, output)
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("Run took %s, want the hung gate killed", elapsed)
	}
	calls := gateCalls(t, logFile)
	if len(calls) != 2 {
		t.Fatalf("docker ran %v, want the gate then a kill", calls)
	}
	if name := flagValues(calls[0], "--name"); len(name) != 1 || !slices.Equal(calls[1], []string{"kill", name[0]}) {
		t.Fatalf("docker %v after a run named %v, want that container killed", calls[1], name)
	}
}

func TestContainerChecksValidate(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*ContainerChecks)
		ok     bool
	}{
		{"a pinned image and absolute paths", func(*ContainerChecks) {}, true},
		{"an image pinned by tag alone", func(c *ContainerChecks) { c.Image = "golang:1.27.1" }, false},
		{"a short digest", func(c *ContainerChecks) { c.Image = "golang@sha256:162be5" }, false},
		{"a relative module cache", func(c *ContainerChecks) { c.ModCache = "modcache" }, false},
		{"a linter path a mount cannot carry", func(c *ContainerChecks) { c.Linter = "/bin/a,b" }, false},
		{"no bun", func(c *ContainerChecks) { c.Bun = "" }, false},
		{"no bun cache", func(c *ContainerChecks) { c.BunCache = "" }, false},
		{"no git common dir", func(c *ContainerChecks) { c.GitCommonDir = "" }, false},
		{"no egress proxy binary", func(c *ContainerChecks) { c.ProxyBin = "" }, false},
		{"no setup folder", func(c *ContainerChecks) { c.SetupDir = "" }, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := ContainerChecks{Image: pinnedChecksImage(t), ModCache: "/modcache", Linter: "/bin/golangci-lint",
				Bun: "/bin/bun", BunCache: "/buncache", GitCommonDir: "/repo/.git", ProxyBin: "/bin/runner", SetupDir: "/setup"}
			tt.mutate(&c)
			if err := c.Validate(); (err == nil) != tt.ok {
				t.Fatalf("Validate() = %v, want ok = %v", err, tt.ok)
			}
		})
	}
}

// TestContainerChecksValidateRepair is the repair's configuration: the image
// pinned, and the paths its Go gates mount — the linter its test gate execs
// included — while the web-only paths are not required.
func TestContainerChecksValidateRepair(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*ContainerChecks)
		ok     bool
	}{
		{"a pinned image and absolute paths", func(*ContainerChecks) {}, true},
		{"no bun or bun cache", func(c *ContainerChecks) { c.Bun, c.BunCache = "", "" }, true},
		{"an image pinned by tag alone", func(c *ContainerChecks) { c.Image = "golang:1.27.1" }, false},
		{"a relative module cache", func(c *ContainerChecks) { c.ModCache = "modcache" }, false},
		{"no linter", func(c *ContainerChecks) { c.Linter = "" }, false},
		{"a linter path a mount cannot carry", func(c *ContainerChecks) { c.Linter = "/bin/a,b" }, false},
		{"no git common dir", func(c *ContainerChecks) { c.GitCommonDir = "" }, false},
		{"no egress proxy binary", func(c *ContainerChecks) { c.ProxyBin = "" }, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := ContainerChecks{Image: pinnedChecksImage(t), ModCache: "/modcache", Linter: "/bin/golangci-lint",
				GitCommonDir: "/repo/.git", ProxyBin: "/bin/runner"}
			tt.mutate(&c)
			if err := c.ValidateRepair(); (err == nil) != tt.ok {
				t.Fatalf("ValidateRepair() = %v, want ok = %v", err, tt.ok)
			}
		})
	}
}

// skipWithoutDocker skips a test that needs a running Docker daemon.
func skipWithoutDocker(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker is not installed")
	}
	if err := exec.Command("docker", "info").Run(); err != nil {
		t.Skip("docker is not running")
	}
}

// TestContainerChecksReachNoHostFileAndNoNetwork runs a real gate in the
// pinned image whose test tries to read a file on the host outside the mounts,
// as a credentials file would be, and to open a connection, then fails so its
// output comes back.
func TestContainerChecksReachNoHostFileAndNoNetwork(t *testing.T) {
	skipWithoutDocker(t)
	secret := filepath.Join(t.TempDir(), "creds.json")
	if err := os.WriteFile(secret, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := initModule(t)
	writeModuleFile(t, dir, "probe_test.go", `package x

import (
	"net"
	"os"
	"testing"
	"time"
)

func TestProbe(t *testing.T) {
	if _, err := os.ReadFile(`+"`"+secret+"`"+`); err != nil {
		t.Log("read-blocked")
	}
	if _, err := net.DialTimeout("tcp", "1.1.1.1:443", 5*time.Second); err != nil {
		t.Log("dial-blocked")
	}
	t.Fatal("probe done")
}
`)
	c := testContainerChecks(t)
	c.ProxyBin = linuxRunner(t)
	gate, output, err := c.Run(context.Background(), dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if gate != checkTest || !strings.Contains(output, "probe done") {
		t.Fatalf("gate = %q, output = %q, want the probe test to have run", gate, output)
	}
	for _, want := range []string{"read-blocked", "dial-blocked"} {
		if !strings.Contains(output, want) {
			t.Errorf("output lacks %q:\n%s", want, output)
		}
	}
}

// TestContainerChecksRunGitInAWorktreeButCannotWriteItsGitDir runs a real gate
// in a git worktree whose test lists the tracked files and tries to write into
// the mounted git common directory, then fails so its output comes back.
func TestContainerChecksRunGitInAWorktreeButCannotWriteItsGitDir(t *testing.T) {
	skipWithoutDocker(t)
	repo := initRepo(t)
	writeModuleFile(t, repo, "go.mod", "module example.com/x\n\ngo 1.22\n")
	writeModuleFile(t, repo, "x.go", cleanGoSource)
	mustGit(t, repo, "add", "go.mod", "x.go")
	mustGit(t, repo, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "module")
	wt, err := AddWorktree(context.Background(), repo, filepath.Join(t.TempDir(), "wt"), "wingman/x")
	if err != nil {
		t.Fatal(err)
	}
	writeModuleFile(t, wt.Dir, "git_test.go", `package x

import (
	"os"
	"os/exec"
	"testing"
)

func TestGit(t *testing.T) {
	out, err := exec.Command("git", "ls-files").CombinedOutput()
	t.Logf("ls-files err=%v\n%s", err, out)
	if err := os.WriteFile(`+"`"+filepath.Join(wt.CommonDir, "probe")+"`"+`, nil, 0o600); err != nil {
		t.Log("write-blocked")
	}
	t.Fatal("probe done")
}
`)
	c := testContainerChecks(t)
	c.GitCommonDir, c.ProxyBin = wt.CommonDir, linuxRunner(t)
	gate, output, err := c.Run(context.Background(), wt.Dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if gate != checkTest || !strings.Contains(output, "probe done") {
		t.Fatalf("gate = %q, output = %q, want the probe test to have run", gate, output)
	}
	for _, want := range []string{"ls-files err=<nil>", "x.go", "write-blocked"} {
		if !strings.Contains(output, want) {
			t.Errorf("output lacks %q:\n%s", want, output)
		}
	}
}

func TestModelWorkflowRunsTheChecksInGoModsToolchainImage(t *testing.T) {
	mod, err := os.ReadFile(filepath.Join("..", "..", "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	toolchain := regexp.MustCompile(`(?m)^toolchain go(\S+)$`).FindSubmatch(mod)
	if toolchain == nil {
		t.Fatal("go.mod names no toolchain")
	}
	image := pinnedChecksImage(t)
	if !strings.HasPrefix(image, "golang:"+string(toolchain[1])+"@sha256:") || !pinnedImage.MatchString(image) {
		t.Errorf("checks image %q, want golang:%s pinned by digest", image, toolchain[1])
	}
	raw, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "model.yml"))
	if err != nil {
		t.Fatal(err)
	}
	yml := string(raw)
	pull := strings.Index(yml, `docker pull "$CHECKS_IMAGE"`)
	build := strings.Index(yml, `-checks-image "$CHECKS_IMAGE"`)
	if pull < 0 || build < pull {
		t.Errorf("model.yml pulls the checks image at %d and passes it to the build at %d, want the pull first", pull, build)
	}
	if !strings.Contains(yml, "uses: $/.github/actions/golangci-lint\n") {
		t.Error("model.yml does not install golangci-lint through the pinned action the checks container mounts it from")
	}
	action, err := os.ReadFile(filepath.Join("..", "..", ".github", "actions", "golangci-lint", "action.yml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"-linux-amd64", "sha256sum --check --strict"} {
		if !strings.Contains(string(action), want) {
			t.Errorf("the golangci-lint action lacks %q: it must install the static linux release and verify its checksum", want)
		}
	}
}

// TestContainerChecksFetchPackagesInHardenedContainersThatHoldNothingElse is the
// boundary of the only containers with a network: every hardening flag, the
// caller's own user, and no mount or variable beyond what the fetch needs.
func TestContainerChecksFetchPackagesInHardenedContainersThatHoldNothingElse(t *testing.T) {
	logFile := fakeDocker(t)
	t.Setenv("OPENCODE_API_KEY", "k")
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "/creds.json")
	c := testContainerChecks(t)
	c.ModCache, c.BunCache = filepath.Join(t.TempDir(), "mod"), filepath.Join(t.TempDir(), "bun")
	dir := initWebModule(t)

	if gate, output, err := c.Run(context.Background(), dir, webTouched); err != nil || gate != "" {
		t.Fatalf("Run = %q, %q, %v, want a clean pass", gate, output, err)
	}
	calls := fetchCalls(t, logFile)
	if len(calls) != 2 {
		t.Fatalf("%d fetches ran, want the Go modules and the bun packages: %v", len(calls), calls)
	}
	user := strconv.Itoa(os.Getuid()) + ":" + strconv.Itoa(os.Getgid())
	networks := map[string]bool{}
	for i, want := range []struct {
		mounts, env []string
		workdir     string
		command     string
	}{
		{
			mounts:  []string{bindMount(dir, "/work", true), bindMount(c.ModCache, "/gomodcache", false)},
			env:     []string{"TMPDIR=/tmp", "HOME=/tmp", "GOMODCACHE=/gomodcache", "GOPROXY=https://proxy.golang.org", "GOFLAGS=", "GOTOOLCHAIN=local"},
			workdir: "/work",
			command: "go mod download",
		},
		{
			mounts:  []string{bindMount(dir, "/work", false), bindMount(c.Bun, "/usr/local/bin/bun", true), bindMount(c.BunCache, "/cache/bun", false)},
			env:     []string{"TMPDIR=/tmp", "HOME=/tmp"},
			workdir: "/work/web",
			command: "/usr/local/bin/bun install --config=/dev/null --frozen-lockfile --ignore-scripts --cache-dir /cache/bun",
		},
	} {
		args := calls[i]
		if got := flagValues(args, "--mount"); !slices.Equal(got, want.mounts) {
			t.Errorf("mounts = %v, want only %v", got, want.mounts)
		}
		network := flagValues(args, "--network")
		if len(network) != 1 || !strings.HasPrefix(network[0], egressNetworkPrefix) || networks[network[0]] {
			t.Errorf("--network %v, want one internal network no other fetch shares", network)
		}
		networks[network[0]] = true
		env := flagValues(args, "--env")
		proxy, ok := strings.CutPrefix(env[len(want.env)], "HTTPS_PROXY=")
		if !ok || !strings.HasPrefix(proxy, "http://"+egressProxyPrefix) || !slices.Equal(env, append(want.env, proxyEnv(proxy)...)) {
			t.Errorf("env = %v, want only %v and the proxy's", env, want.env)
		}
		if got := flagValues(args, "--workdir"); !slices.Equal(got, []string{want.workdir}) {
			t.Errorf("--workdir %v, want %s", got, want.workdir)
		}
		if got := flagValues(args, "--user"); !slices.Equal(got, []string{user}) {
			t.Errorf("--user %v, want %s", got, user)
		}
		if flags := strings.Join(args, " "); !strings.Contains(flags, strings.Join(hardeningFlags, " ")) {
			t.Errorf("docker %s, want every hardening flag", flags)
		}
		for _, f := range []string{"-v", "--volume", "--env-file", "--privileged", "--net", "-e"} {
			if slices.Contains(args, f) {
				t.Errorf("docker run carries %s: %v", f, args)
			}
		}
	}
	if got := imageCommands(t, calls, c.Image); got[0] != "go mod download" ||
		got[1] != "/usr/local/bin/bun install --config=/dev/null --frozen-lockfile --ignore-scripts --cache-dir /cache/bun" {
		t.Errorf("fetches ran %q", got)
	}
	if env, err := os.ReadFile(logFile + ".env"); err != nil || strings.Contains(string(env), "OPENCODE_API_KEY") || strings.Contains(string(env), "GOOGLE_") {
		t.Errorf("the docker client ran with a credential in its environment (read error %v)", err)
	}
}

func TestContainerChecksStopAHungFetchAheadOfTheDefaultGatesWithANamedError(t *testing.T) {
	for argument, want := range map[string]string{
		"install":  "bun install: stopped after 1s",
		"download": "go mod download: stopped after 1s",
	} {
		t.Run(argument, func(t *testing.T) {
			fakeDocker(t)
			t.Setenv("DOCKER_FAKE_HANG", argument)
			c := testContainerChecks(t)
			c.GateTimeout = time.Second

			start := time.Now()
			gate, _, err := c.Run(context.Background(), initWebModule(t), webTouched)
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("Run = %q, %v, want the error %q", gate, err, want)
			}
			if elapsed := time.Since(start); elapsed > 10*time.Second {
				t.Fatalf("Run took %s, want the hung fetch killed", elapsed)
			}
		})
	}
}

func TestContainerChecksReportAFetchThatCannotStartAndLeaveAFailingOneToItsGate(t *testing.T) {
	for _, argument := range []string{"--ignore-scripts", "download"} {
		t.Run(argument+" cannot start", func(t *testing.T) {
			fakeDocker(t)
			t.Setenv("DOCKER_FAKE_FAIL", argument)
			t.Setenv("DOCKER_FAKE_CODE", "125")
			if gate, _, err := testContainerChecks(t).Run(context.Background(), initWebModule(t), webTouched); err == nil {
				t.Fatalf("Run = %q, want an error for a fetch docker could not start", gate)
			}
		})
		t.Run(argument+" exits non-zero", func(t *testing.T) {
			fakeDocker(t)
			t.Setenv("DOCKER_FAKE_FAIL", argument)
			if gate, _, err := testContainerChecks(t).Run(context.Background(), initWebModule(t), webTouched); err != nil || gate != "" {
				t.Fatalf("Run = %q, %v, want the failed fetch left to the gates", gate, err)
			}
		})
	}
}

// TestContainerChecksCreateTheCachesTheyMount covers a repository that fetches
// nothing: docker refuses a mount whose source is missing.
func TestContainerChecksCreateTheCachesTheyMount(t *testing.T) {
	missing := func(t *testing.T) ContainerChecks {
		c := testContainerChecks(t)
		c.ModCache, c.BunCache = filepath.Join(t.TempDir(), "mod"), filepath.Join(t.TempDir(), "bun")
		return c
	}
	cfg := &ChecksConfig{Gates: []CheckGate{{Name: "one", Argv: []string{"true"}, Dir: "."}}}
	for name, run := range map[string]func(c ContainerChecks) error{
		"configured gates": func(c ContainerChecks) error {
			_, _, err := c.Run(withChecksConfig(context.Background(), cfg), t.TempDir(), nil)
			return err
		},
		"one package's tests": func(c ContainerChecks) error {
			_, _, err := c.RunPackageTest(context.Background(), t.TempDir(), "./x")
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			fakeDocker(t)
			c := missing(t)
			if err := run(c); err != nil {
				t.Fatal(err)
			}
			for _, dir := range []string{c.ModCache, c.BunCache} {
				if info, err := os.Stat(dir); err != nil || !info.IsDir() {
					t.Errorf("%s was not created: %v", dir, err)
				}
			}
		})
	}
}

func TestContainerChecksRunPackageTestFetchesNothing(t *testing.T) {
	logFile := fakeDocker(t)
	if _, _, err := testContainerChecks(t).RunPackageTest(context.Background(), initModule(t), "./x"); err != nil {
		t.Fatal(err)
	}
	if got := fetchCalls(t, logFile); len(got) != 0 {
		t.Fatalf("a package test fetched %v, want it to read the cache the gates filled", got)
	}
}

func TestContainerChecksRunWebRunsBunInOneContainerOverTheWorktreeWithNoNetwork(t *testing.T) {
	logFile := fakeDocker(t)
	c := testContainerChecks(t)
	dir := initWebModule(t)
	const script = "import ts from \"typescript\"; console.log(1)"

	if _, _, failed, err := c.RunWeb(context.Background(), dir, "-e", script, "web/src/a.ts"); err != nil || failed {
		t.Fatalf("RunWeb = failed %v, %v, want a clean run", failed, err)
	}
	calls := gateCalls(t, logFile)
	if len(calls) != 1 {
		t.Fatalf("docker ran %d containers, want one: %v", len(calls), calls)
	}
	args := calls[0]
	if tail := args[slices.Index(args, c.Image)+1:]; !slices.Equal(tail, []string{containerBun, "-e", script, "web/src/a.ts"}) {
		t.Fatalf("container ran %q, want bun given the script and the file as separate arguments", tail)
	}
	if got := flagValues(args, "--network"); !slices.Equal(got, []string{"none"}) {
		t.Errorf("--network %v, want none", got)
	}
	if got := flagValues(args, "--workdir"); !slices.Equal(got, []string{containerWebDir}) {
		t.Errorf("--workdir %v, want %s", got, containerWebDir)
	}
	wantMounts := []string{
		"type=bind,src=" + dir + ",dst=/work",
		"type=bind,src=" + c.Bun + ",dst=" + containerBun + ",readonly",
	}
	if got := flagValues(args, "--mount"); !slices.Equal(got, wantMounts) {
		t.Errorf("mounts = %v, want the worktree and the host's bun alone %v", got, wantMounts)
	}
}

func TestContainerChecksRunWebReportsANonZeroExitAsFailedAndADockerFailureAsAnError(t *testing.T) {
	fakeDocker(t)
	t.Setenv("DOCKER_FAKE_FAIL", "test")
	c := testContainerChecks(t)
	dir := initWebModule(t)

	stdout, _, failed, err := c.RunWeb(context.Background(), dir, "test")
	if err != nil || !failed || !strings.Contains(stdout, "boom") {
		t.Fatalf("RunWeb = %q, failed %v, %v, want the failing run's output", stdout, failed, err)
	}

	t.Setenv("DOCKER_FAKE_CODE", "125")
	if _, _, _, err := c.RunWeb(context.Background(), dir, "test"); err == nil {
		t.Fatal("RunWeb reported a container docker could not start as a failing run, want an error")
	}
}

func TestContainerChecksKeepOnlyTheLastBytesOfAContainersOutput(t *testing.T) {
	fakeDocker(t)
	t.Setenv("DOCKER_FAKE_FLOOD", strconv.Itoa(maxContainerOutput+1000))
	c := testContainerChecks(t)

	stdout, stderr, failed, err := c.RunWeb(context.Background(), initWebModule(t), "test")
	if err != nil || failed {
		t.Fatalf("RunWeb = failed %v, %v, want a clean run", failed, err)
	}
	if len(stdout) != maxContainerOutput || len(stderr) != maxContainerOutput {
		t.Fatalf("kept %d bytes of stdout and %d of stderr, want the last %d of each", len(stdout), len(stderr), maxContainerOutput)
	}
	suffix := func(s string) string {
		if len(s) <= 3 {
			return s
		}
		return s[len(s)-3:]
	}
	if !strings.HasSuffix(stdout, "END") || !strings.HasSuffix(stderr, "END") {
		t.Fatalf("stdout ends %q and stderr ends %q, want each to end with the tail marker", suffix(stdout), suffix(stderr))
	}
}

func TestCappedBufferKeepsTheLastBytes(t *testing.T) {
	tests := []struct {
		name   string
		limit  int
		writes []string
		want   string
	}{
		{name: "under the limit", limit: 5, writes: []string{"ab", "c"}, want: "abc"},
		{name: "at the limit", limit: 5, writes: []string{"ab", "cde"}, want: "abcde"},
		{name: "over the limit", limit: 5, writes: []string{"abc", "defgh", "ijk"}, want: "ghijk"},
		{name: "one write larger than the limit", limit: 5, writes: []string{"abcdefghijklmnopqrstuvwxyz"}, want: "vwxyz"},
		{name: "zero limit", limit: 0, writes: []string{"abc"}, want: ""},
		{name: "negative limit", limit: -1, writes: []string{"abc"}, want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := cappedBuffer{limit: tt.limit}
			for _, chunk := range tt.writes {
				if n, err := b.Write([]byte(chunk)); n != len(chunk) || err != nil {
					t.Fatalf("Write(%q) = %d, %v, want the whole chunk reported written", chunk, n, err)
				}
			}
			if got := b.String(); got != tt.want {
				t.Fatalf("kept %q, want %q", got, tt.want)
			}
		})
	}
}

func TestCappedBufferHoldsAtMostTwiceTheLimitAfterContinuousWrites(t *testing.T) {
	tests := []struct {
		name   string
		limit  int
		chunk  int
		writes int
	}{
		{name: "one byte at a time", limit: 1000, chunk: 1, writes: 2000},
		{name: "chunked writes", limit: 1000, chunk: 7, writes: 300},
		{name: "production size", limit: maxContainerOutput, chunk: 64 << 10, writes: 2*maxContainerOutput/(64<<10) + 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := cappedBuffer{limit: tt.limit}
			chunk := make([]byte, tt.chunk)
			for i := range chunk {
				chunk[i] = byte('a' + i%26)
			}
			for i := range tt.writes {
				if _, err := b.Write(chunk); err != nil {
					t.Fatal(err)
				}
				if cap(b.buf) > 2*tt.limit || len(b.buf) > tt.limit {
					t.Fatalf("after %d writes held len %d, cap %d, want at most %d bytes", i+1, len(b.buf), cap(b.buf), 2*tt.limit)
				}
			}
			if len(b.buf) != tt.limit {
				t.Fatalf("held %d bytes, want the full limit of %d", len(b.buf), tt.limit)
			}
		})
	}
}

func TestTruncateTailKeepsTheEndOnACharacterBoundary(t *testing.T) {
	tests := []struct {
		name string
		in   string
		n    int
		want string
	}{
		{name: "fits", in: "abc", n: 5, want: "abc"},
		{name: "keeps the end", in: "abcdef", n: 3, want: "…def"},
		{name: "skips a split rune", in: "éé", n: 3, want: "…é"},
		{name: "replaces invalid utf8", in: "a\xffb", n: 2, want: "…b"},
		{name: "zero limit", in: "abc", n: 0, want: "…"},
		{name: "negative limit", in: "abc", n: -1, want: "…"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := truncateTail(tt.in, tt.n); got != tt.want {
				t.Fatalf("truncateTail(%q, %d) = %q, want %q", tt.in, tt.n, got, tt.want)
			}
		})
	}
}

// TestContainerChecksRunRepairGatesInContainersWithNoNetwork is the repair's
// boundary: each gate a fresh container of the checks image with no network,
// mounting the host's linter, in the repair's order.
func TestContainerChecksRunRepairGatesInContainersWithNoNetwork(t *testing.T) {
	logFile := fakeDocker(t)
	c := ContainerChecks{Image: pinnedChecksImage(t), ModCache: t.TempDir(), Linter: testLinter(t), GitCommonDir: t.TempDir(), ProxyBin: "/bin/wingman-runner"}

	gate, output, err := c.RunRepairGates(context.Background(), initModule(t))
	if err != nil || gate != "" {
		t.Fatalf("RunRepairGates = %q, %q, %v, want a clean pass", gate, output, err)
	}
	wantMount := bindMount(c.Linter, containerLinter, true)
	var commands []string
	for _, args := range gateCalls(t, logFile) {
		if got := flagValues(args, "--network"); !slices.Equal(got, []string{"none"}) {
			t.Errorf("--network %v, want none", got)
		}
		if mounts := flagValues(args, "--mount"); !slices.Contains(mounts, wantMount) {
			t.Errorf("--mount %v, want the linter mounted read-only as %s", mounts, wantMount)
		}
		at := slices.Index(args, c.Image)
		if at < 0 {
			t.Fatalf("docker run %v does not name the configured image", args)
		}
		commands = append(commands, strings.Join(args[at+1:], " "))
	}
	if want := []string{"gofmt -l .", "go vet ./...", "go build ./...", "go test ./..."}; !slices.Equal(commands, want) {
		t.Fatalf("gates ran %q, want %q", commands, want)
	}
	if got := imageCommands(t, fetchCalls(t, logFile), c.Image); !slices.Equal(got, []string{"go mod download"}) {
		t.Errorf("fetches ran %q, want the Go modules in one container", got)
	}
}

func TestContainerChecksRunRepairGatesNameTheFailingGateAndRefuseAnUnpinnedImage(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]string
		want string
	}{
		{"gofmt lists a file", map[string]string{"DOCKER_FAKE_LIST": "1"}, checkGofmt},
		{"vet exits non-zero", map[string]string{"DOCKER_FAKE_FAIL": "vet"}, checkVet},
		{"the build exits non-zero", map[string]string{"DOCKER_FAKE_FAIL": "build"}, checkBuild},
		{"test exits non-zero", map[string]string{"DOCKER_FAKE_FAIL": "test"}, checkTest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeDocker(t)
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			c := ContainerChecks{Image: pinnedChecksImage(t), ModCache: t.TempDir(), Linter: testLinter(t), GitCommonDir: t.TempDir(), ProxyBin: "/bin/wingman-runner"}
			gate, output, err := c.RunRepairGates(context.Background(), initModule(t))
			if err != nil || gate != tt.want || output == "" {
				t.Fatalf("gate = %q, output = %q, err = %v, want %q with its output", gate, output, err, tt.want)
			}
		})
	}
	t.Run("an image not pinned", func(t *testing.T) {
		logFile := fakeDocker(t)
		c := ContainerChecks{Image: "golang:1", ModCache: t.TempDir(), Linter: testLinter(t), GitCommonDir: t.TempDir(), ProxyBin: "/bin/wingman-runner"}
		if _, _, err := c.RunRepairGates(context.Background(), initModule(t)); err == nil {
			t.Fatal("RunRepairGates ran with an image not pinned by digest")
		}
		if _, err := os.Stat(logFile); !os.IsNotExist(err) {
			t.Fatalf("docker ran for a refused configuration: %v", err)
		}
	})
}

func TestConfigGateRunMountsLinterAndBunWithNoNetwork(t *testing.T) {
	c := testContainerChecks(t)
	g := CheckGate{Name: "custom", Argv: []string{"bun", "test"}, Dir: "web"}
	run := c.configGateRun("gate", "/worktree", "/cache-custom", g)
	if run.Network != "none" {
		t.Fatalf("network = %q, want none", run.Network)
	}
	if run.Workdir != "/work/web" {
		t.Fatalf("workdir = %q, want /work/web", run.Workdir)
	}
	if !slices.Equal(run.Argv, g.Argv) {
		t.Fatalf("argv = %v, want %v", run.Argv, g.Argv)
	}
	mounts := strings.Join(run.Mounts, "\n")
	for _, want := range []string{
		bindMount(c.Linter, containerLinter, true),
		bindMount(c.Bun, containerBun, true),
		bindMount(c.BunCache, containerBunCache, false),
	} {
		if !strings.Contains(mounts, want) {
			t.Errorf("mounts = %v, want %s", run.Mounts, want)
		}
	}
}

func TestContainerChecksFetchesBunPackagesOncePerConfiguredBunDir(t *testing.T) {
	logFile := fakeDocker(t)
	c := testContainerChecks(t)
	cfg := &ChecksConfig{Gates: []CheckGate{
		{Name: "go", Argv: []string{"go", "test", "./..."}, Dir: "."},
		{Name: "one", Argv: []string{"bun", "test"}, Dir: "web"},
		{Name: "two", Argv: []string{"bun", "run", "build"}, Dir: "web"},
	}}
	if gate, _, err := c.Run(withChecksConfig(context.Background(), cfg), initWebModule(t), nil); err != nil || gate != "" {
		t.Fatalf("Run = %q, %v, want a clean pass", gate, err)
	}
	fetches := fetchCalls(t, logFile)
	if len(fetches) != 2 || !slices.Equal(flagValues(fetches[1], "--workdir"), []string{"/work/web"}) {
		t.Fatalf("fetches = %v, want the Go modules, then bun's once in web", fetches)
	}
	if first := packageCalls(t, logFile)[:2]; !isFetch(first[0]) || !isFetch(first[1]) {
		t.Fatalf("the first two containers were %v, want both fetches ahead of every gate", first)
	}
}

// TestConfiguredGateFailsForWhatTheBranchDidToIt covers failures the build agent
// caused and can fix: each is its gate failing, never a run stopped as an
// infrastructure failure.
func TestConfiguredGateFailsForWhatTheBranchDidToIt(t *testing.T) {
	web := []CheckGate{{Name: "first", Argv: []string{"true"}, Dir: "."}, {Name: "web", Argv: []string{"bun", "test"}, Dir: webDir}}
	tests := []struct {
		name       string
		env        map[string]string
		change     func(t *testing.T, web string)
		wantGate   string
		wantOutput string
	}{
		{"its directory deleted", nil, func(t *testing.T, web string) {
			if err := os.Remove(web); err != nil {
				t.Fatal(err)
			}
		}, "web", `"web" is missing`},
		{"its directory linked outside the worktree", nil, func(t *testing.T, web string) {
			if err := errors.Join(os.Remove(web), os.Symlink(t.TempDir(), web)); err != nil {
				t.Fatal(err)
			}
		}, "web", "symlink"},
		{"its command not found", map[string]string{"DOCKER_FAKE_FAIL": "test", "DOCKER_FAKE_CODE": "127"}, nil, "web", "boom"},
		{"its command not executable", map[string]string{"DOCKER_FAKE_FAIL": "test", "DOCKER_FAKE_CODE": "126"}, nil, "web", "boom"},
		{"its package fetch hung", map[string]string{"DOCKER_FAKE_HANG": "install"}, nil, "web", "bun install: stopped after 1s"},
		{"the module fetch hung", map[string]string{"DOCKER_FAKE_HANG": "download"}, nil, "first", "go mod download: stopped after 1s"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logFile := fakeDocker(t)
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			c := testContainerChecks(t)
			if tt.env["DOCKER_FAKE_HANG"] != "" {
				c.GateTimeout = time.Second
			}
			dir := initWebModule(t)
			if tt.change != nil {
				tt.change(t, filepath.Join(dir, webDir))
			}
			gate, output, err := c.Run(withChecksConfig(context.Background(), &ChecksConfig{Gates: web}), dir, nil)
			if err != nil || gate != tt.wantGate || !strings.Contains(output, tt.wantOutput) {
				t.Fatalf("Run = %q, %q, %v; want gate %s failing with %q", gate, output, err, tt.wantGate, tt.wantOutput)
			}
			if tt.change == nil {
				return
			}
			if got := fetchCalls(t, logFile); len(got) != 1 {
				t.Errorf("fetches = %v, want none in a directory the branch replaced", got)
			}
			if got := imageCommands(t, gateCalls(t, logFile), c.Image); !slices.Equal(got, []string{"true"}) {
				t.Errorf("gates ran %q, want the one before the replaced directory", got)
			}
		})
	}
}

func TestDefaultWebGateFailsWhenTheBranchDeletedWeb(t *testing.T) {
	logFile := fakeDocker(t)
	gate, output, err := testContainerChecks(t).Run(context.Background(), initModule(t), webTouched)
	if err != nil || gate != checkWebInstall || !strings.Contains(output, `"web" is missing`) {
		t.Fatalf("Run = %q, %q, %v; want the web install failing for the missing directory", gate, output, err)
	}
	if got := imageCommands(t, packageCalls(t, logFile), pinnedChecksImage(t)); !slices.Equal(got, []string{"go mod download"}) {
		t.Errorf("containers ran %q, want none in the missing directory", got)
	}
}

// TestWebRemovedByAnEarlierGateFailsTheWebStep has the fake docker's go test
// delete web/, as a branch's own test could.
func TestWebRemovedByAnEarlierGateFailsTheWebStep(t *testing.T) {
	logFile := fakeDocker(t)
	dir := initWebModule(t)
	t.Setenv("DOCKER_FAKE_REMOVE", filepath.Join(dir, webDir))
	gate, output, err := testContainerChecks(t).Run(context.Background(), dir, webTouched)
	if err != nil || gate != checkWebInstall || !strings.Contains(output, `"web" is missing`) {
		t.Fatalf("Run = %q, %q, %v; want the web install failing for the removed directory", gate, output, err)
	}
	if got := imageCommands(t, gateCalls(t, logFile), pinnedChecksImage(t)); slices.ContainsFunc(got, func(c string) bool { return strings.Contains(c, "bun") }) {
		t.Errorf("gates ran %q, want no web step in the removed directory", got)
	}
}

// TestAStoppedGatesNoticeSurvivesThePromptsCut has a gate print past what a
// rebuild prompt keeps, then hang.
func TestAStoppedGatesNoticeSurvivesThePromptsCut(t *testing.T) {
	fakeDocker(t)
	t.Setenv("DOCKER_FAKE_NOISE", strconv.Itoa(2*checkFeedbackLimit))
	t.Setenv("DOCKER_FAKE_HANG", "slow-cmd")
	cfg := &ChecksConfig{Gates: []CheckGate{{Name: "slow", Argv: []string{"slow-cmd"}, Dir: "."}}}
	for name, tt := range map[string]struct {
		gate, round time.Duration
		want        string
	}{
		"the gate's own limit": {time.Second, time.Minute, "slow stopped after 1s: its own limit of 1s ran out"},
		"the round's limit":    {time.Minute, 2 * time.Second, errRoundLimit.Error()},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeoutCause(withChecksConfig(t.Context(), cfg), tt.round, errRoundLimit)
			defer cancel()
			c := testContainerChecks(t)
			c.GateTimeout = tt.gate
			gate, output, err := c.Run(ctx, t.TempDir(), nil)
			if err != nil || gate != "slow" {
				t.Fatalf("Run = %q, %v, want the hung gate failing", gate, err)
			}
			if len(output) <= checkFeedbackLimit {
				t.Fatalf("the gate printed %d bytes, too few for the prompt to cut", len(output))
			}
			if prompt := checkFeedbackPrompt(gate, output); !strings.Contains(prompt, "slow stopped after") || !strings.Contains(prompt, tt.want) {
				t.Errorf("the prompt does not say %q: %.300s", tt.want, prompt)
			}
		})
	}
}

func TestConfiguredRoundPastItsDeadlineFailsTheRunningGate(t *testing.T) {
	fakeDocker(t)
	t.Setenv("DOCKER_FAKE_HANG", "slow-cmd")
	cfg := &ChecksConfig{Gates: []CheckGate{{Name: "slow", Argv: []string{"slow-cmd"}, Dir: "."}}}
	ctx, cancel := context.WithTimeout(withChecksConfig(context.Background(), cfg), 3*time.Second)
	defer cancel()
	gate, output, err := testContainerChecks(t).Run(ctx, t.TempDir(), nil)
	if err != nil || gate != "slow" || !strings.Contains(output, "slow stopped after") || strings.Contains(output, "15m") {
		t.Fatalf("Run = %q, %q, %v; want the running gate failing at the round's own deadline", gate, output, err)
	}
}

func TestGateRunsBunMatchesBunAnywhereInArgv(t *testing.T) {
	tests := []struct {
		name string
		argv []string
		want bool
	}{
		{"bun itself", []string{"bun", "test"}, true},
		{"npx bun", []string{"npx", "bun", "test"}, true},
		{"sh -c bun", []string{"sh", "-c", "bun test"}, true},
		{"absolute bun", []string{"/usr/local/bin/bun", "test"}, true},
		{"go test", []string{"go", "test", "./..."}, false},
		{"empty", nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := gateRunsBun(CheckGate{Name: "g", Argv: tt.argv}); got != tt.want {
				t.Fatalf("gateRunsBun(%v) = %v, want %v", tt.argv, got, tt.want)
			}
		})
	}
}

func TestContainerChecksRunConfiguredGatesEndToEnd(t *testing.T) {
	for _, tt := range []struct {
		name       string
		env        map[string]string
		gates      []CheckGate
		wantGate   string
		wantError  string
		wantOutput string
		wantCmds   []string
	}{
		{
			name: "runs in order",
			gates: []CheckGate{
				{Name: "one", Argv: []string{"one-cmd"}, Dir: "."},
				{Name: "two", Argv: []string{"two-cmd"}, Dir: "."},
				{Name: "three", Argv: []string{"three-cmd"}, Dir: "."},
			},
			wantCmds: []string{"one-cmd", "two-cmd", "three-cmd"},
		},
		{
			name:       "stops at the first failure",
			env:        map[string]string{"DOCKER_FAKE_FAIL": "two-cmd"},
			gates:      []CheckGate{{Name: "one", Argv: []string{"one-cmd"}, Dir: "."}, {Name: "two", Argv: []string{"two-cmd"}, Dir: "."}, {Name: "three", Argv: []string{"three-cmd"}, Dir: "."}},
			wantGate:   "two",
			wantOutput: "boom",
			wantCmds:   []string{"one-cmd", "two-cmd"},
		},
		{
			name:      "docker start failure",
			env:       map[string]string{"DOCKER_FAKE_FAIL": "one-cmd", "DOCKER_FAKE_CODE": "125", "DOCKER_FAKE_STDERR": "docker: Error response from daemon: no such network\n"},
			gates:     []CheckGate{{Name: "one", Argv: []string{"one-cmd"}, Dir: "."}},
			wantError: "docker run one",
		},
		{
			name:      "docker refusing after a pull's progress",
			env:       map[string]string{"DOCKER_FAKE_FAIL": "one-cmd", "DOCKER_FAKE_CODE": "125", "DOCKER_FAKE_STDERR": "Unable to find image locally\ndocker: denied\n"},
			gates:     []CheckGate{{Name: "one", Argv: []string{"one-cmd"}, Dir: "."}},
			wantError: "docker run one",
		},
		{
			name:      "docker refusing a flag",
			env:       map[string]string{"DOCKER_FAKE_FAIL": "one-cmd", "DOCKER_FAKE_CODE": "125", "DOCKER_FAKE_STDERR": "unknown flag: --x\n\nRun 'docker run --help' for more information\n"},
			gates:     []CheckGate{{Name: "one", Argv: []string{"one-cmd"}, Dir: "."}},
			wantError: "docker run one",
		},
		{
			name:      "docker losing its daemon",
			env:       map[string]string{"DOCKER_FAKE_FAIL": "one-cmd", "DOCKER_FAKE_CODE": "125", "DOCKER_FAKE_STDERR": "time=\"x\" level=error msg=\"error waiting for container: unexpected EOF\"\n"},
			gates:     []CheckGate{{Name: "one", Argv: []string{"one-cmd"}, Dir: "."}},
			wantError: "docker run one",
		},
		{
			name: "docker start failure after a flooded stderr",
			env: map[string]string{
				"DOCKER_FAKE_FAIL":   "one-cmd",
				"DOCKER_FAKE_CODE":   "125",
				"DOCKER_FAKE_FLOOD":  strconv.Itoa(maxContainerOutput + 1000),
				"DOCKER_FAKE_STDERR": "docker: Error response from daemon: no such network\n",
			},
			gates:     []CheckGate{{Name: "one", Argv: []string{"one-cmd"}, Dir: "."}},
			wantError: "docker: Error response from daemon: no such network",
		},
		{
			name:       "a gate's own 125",
			env:        map[string]string{"DOCKER_FAKE_FAIL": "one-cmd", "DOCKER_FAKE_CODE": "125", "DOCKER_FAKE_STDERR": "bisect: skip, see docker: notes\n"},
			gates:      []CheckGate{{Name: "one", Argv: []string{"one-cmd"}, Dir: "."}},
			wantGate:   "one",
			wantOutput: "boom",
			wantCmds:   []string{"one-cmd"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			logFile := fakeDocker(t)
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			c := testContainerChecks(t)
			ctx := withChecksConfig(context.Background(), &ChecksConfig{Gates: tt.gates})
			gate, output, err := c.Run(ctx, initModule(t), nil)
			if tt.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantError) {
					t.Fatalf("Run = %q, %q, %v; want an error naming %q", gate, output, err, tt.wantError)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if gate != tt.wantGate {
				t.Fatalf("gate = %q, want %q", gate, tt.wantGate)
			}
			if tt.wantOutput != "" && !strings.Contains(output, tt.wantOutput) {
				t.Fatalf("output = %q, want %q", output, tt.wantOutput)
			}
			if got := imageCommands(t, gateCalls(t, logFile), c.Image); !slices.Equal(got, tt.wantCmds) {
				t.Fatalf("commands = %v, want %v", got, tt.wantCmds)
			}
		})
	}
	t.Run("empty argv", func(t *testing.T) {
		c := testContainerChecks(t)
		ctx := withChecksConfig(context.Background(), &ChecksConfig{Gates: []CheckGate{{Name: "empty"}}})
		if _, _, err := c.Run(ctx, t.TempDir(), nil); err == nil || !strings.Contains(err.Error(), "has no argv") {
			t.Fatalf("Run = %v, want an empty argv refused", err)
		}
	})
}

// TestAGatelessChecksFileRunsTheDefaultContainers compares the gates' commands
// with those of a run that has no checks file.
func TestAGatelessChecksFileRunsTheDefaultContainers(t *testing.T) {
	var ran [2][]string
	for i, ctx := range []context.Context{
		context.Background(),
		withChecksConfig(context.Background(), &ChecksConfig{Protected: []string{"infra"}}),
	} {
		logFile := fakeDocker(t)
		if gate, output, err := testContainerChecks(t).Run(ctx, initModule(t), nil); err != nil || gate != "" {
			t.Fatalf("Run = %q, %q, %v; want the default gates passing", gate, output, err)
		}
		for _, args := range gateCalls(t, logFile) {
			ran[i] = append(ran[i], args[len(args)-1])
		}
	}
	if len(ran[0]) == 0 || !slices.Equal(ran[0], ran[1]) {
		t.Fatalf("gates with a gateless file end %q, want %q", ran[1], ran[0])
	}
}
