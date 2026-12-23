package runner

import (
	"context"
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
// names an argument whose run prints "boom" and exits DOCKER_FAKE_CODE (1 by
// default); DOCKER_FAKE_LIST makes gofmt list a file; DOCKER_FAKE_HANG makes
// every run hang; DOCKER_FAKE_FLOOD prints that many bytes to stdout and to
// stderr. Each
// invocation's environment is appended to logFile+".env".
func fakeDocker(t *testing.T) (logFile string) {
	t.Helper()
	bin := t.TempDir()
	logFile = filepath.Join(t.TempDir(), "docker.log")
	script := `#!/bin/sh
{ printf '%s\037' "$@"; printf '\n'; } >> "` + logFile + `"
env >> "` + logFile + `.env"
[ "$1" = kill ] && exit 0
for a in "$@"; do
	if [ -n "$DOCKER_FAKE_FAIL" ] && [ "$a" = "$DOCKER_FAKE_FAIL" ]; then echo boom; exit "${DOCKER_FAKE_CODE:-1}"; fi
	if [ -n "$DOCKER_FAKE_LIST" ] && [ "$a" = gofmt ]; then echo x.go; exit 0; fi
done
[ -n "$DOCKER_FAKE_HANG" ] && exec sleep 30
[ -n "$DOCKER_FAKE_FLOOD" ] && { head -c "$DOCKER_FAKE_FLOOD" /dev/zero | tr '\0' x; head -c "$DOCKER_FAKE_FLOOD" /dev/zero | tr '\0' y >&2; exit 0; }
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
		Bun: fakeBun(t, filepath.Join(t.TempDir(), "bun")), BunCache: t.TempDir()}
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
	calls := dockerCalls(t, logFile)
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
		wantEnv := []string{
			"GOMODCACHE=/gomodcache", "GOCACHE=/cache/go-build", "GOLANGCI_LINT_CACHE=/cache/lint",
			"TMPDIR=/tmp", "HOME=/cache/home", "GOPROXY=off", "GOFLAGS=-mod=readonly -buildvcs=false",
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
// touch web runs the Go gates alone and never the host's bun, and one that does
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
		if got := imageCommands(t, dockerCalls(t, logFile), c.Image); !slices.Equal(got, want) {
			t.Fatalf("a diff that does not touch web ran %q, want the Go gates alone %q", got, want)
		}
		if _, err := os.Stat(bunLog(c.Bun)); !os.IsNotExist(err) {
			t.Errorf("the host's bun ran for a diff that does not touch web: %v", err)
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
		calls := dockerCalls(t, logFile)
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

		// The host filled the cache first, with an install that runs no
		// repository code, where the web job's own install runs.
		warm := bunCalls(t, c.Bun)
		if len(warm) != 1 {
			t.Fatalf("the host's bun ran %v, want one install", warm)
		}
		if got := warm[0][0]; got != c.Bun {
			t.Errorf("the bun install ran as %q, want the binary it mounts %q", got, c.Bun)
		}
		if got := warm[0][1]; got != filepath.Join(dir, webDir) {
			t.Errorf("the bun install ran in %q, want the web directory", got)
		}
		wantWarm := "install --frozen-lockfile --ignore-scripts --cache-dir " + c.BunCache
		if got := strings.Join(warm[0][2:], " "); got != wantWarm {
			t.Errorf("the host's bun ran %q, want %q", got, wantWarm)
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
			calls := dockerCalls(t, logFile)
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
			calls := dockerCalls(t, logFile)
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
	t.Setenv("DOCKER_FAKE_HANG", "1")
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
	calls := dockerCalls(t, logFile)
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
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := ContainerChecks{Image: pinnedChecksImage(t), ModCache: "/modcache", Linter: "/bin/golangci-lint",
				Bun: "/bin/bun", BunCache: "/buncache", GitCommonDir: "/repo/.git"}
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
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := ContainerChecks{Image: pinnedChecksImage(t), ModCache: "/modcache", Linter: "/bin/golangci-lint",
				GitCommonDir: "/repo/.git"}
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
	gate, output, err := testContainerChecks(t).Run(context.Background(), dir, nil)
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
	c.GitCommonDir = wt.CommonDir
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
	if !strings.Contains(yml, "uses: ./.github/actions/golangci-lint\n") {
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

// hangingBun is a bun that never exits, as a registry that never answers.
func hangingBun(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "bun")
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexec sleep 30\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestContainerChecksStopAHungWebDependencyDownloadWithANamedError(t *testing.T) {
	fakeDocker(t)
	c := testContainerChecks(t)
	c.Bun = hangingBun(t)
	c.GateTimeout = time.Second

	start := time.Now()
	gate, _, err := c.Run(context.Background(), initWebModule(t), webTouched)
	if err == nil || !strings.Contains(err.Error(), "bun install: stopped after 1s") {
		t.Fatalf("Run = %q, %v, want a named error for the hung download", gate, err)
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("Run took %s, want the hung download killed", elapsed)
	}
}

func TestContainerChecksReportABunThatCannotStartAndLeaveAFailingInstallToItsGate(t *testing.T) {
	t.Run("bun cannot start", func(t *testing.T) {
		fakeDocker(t)
		c := testContainerChecks(t)
		c.Bun = filepath.Join(t.TempDir(), "missing-bun")

		if _, _, err := c.Run(context.Background(), initWebModule(t), webTouched); err == nil || !strings.Contains(err.Error(), "bun install:") {
			t.Fatalf("Run error = %v, want a bun install error", err)
		}
	})

	t.Run("bun exits non-zero", func(t *testing.T) {
		fakeDocker(t)
		c := testContainerChecks(t)
		bunFails(t, c.Bun, "--frozen-lockfile")

		if err := c.downloadWebModules(context.Background(), initWebModule(t)); err != nil {
			t.Fatalf("downloadWebModules = %v, want a failed install left to the web-install gate", err)
		}
	})
}

func TestContainerChecksRunWebRunsBunInOneContainerOverTheWorktreeWithNoNetwork(t *testing.T) {
	logFile := fakeDocker(t)
	c := testContainerChecks(t)
	dir := initWebModule(t)
	const script = "import ts from \"typescript\"; console.log(1)"

	if _, _, failed, err := c.RunWeb(context.Background(), dir, "-e", script, "web/src/a.ts"); err != nil || failed {
		t.Fatalf("RunWeb = failed %v, %v, want a clean run", failed, err)
	}
	calls := dockerCalls(t, logFile)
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

func TestContainerChecksKeepOnlyTheFirstBytesOfAContainersOutput(t *testing.T) {
	fakeDocker(t)
	t.Setenv("DOCKER_FAKE_FLOOD", strconv.Itoa(maxContainerOutput+1000))
	c := testContainerChecks(t)

	stdout, stderr, failed, err := c.RunWeb(context.Background(), initWebModule(t), "test")
	if err != nil || failed {
		t.Fatalf("RunWeb = failed %v, %v, want a clean run", failed, err)
	}
	if len(stdout) != maxContainerOutput || len(stderr) != maxContainerOutput {
		t.Fatalf("kept %d bytes of stdout and %d of stderr, want the first %d of each", len(stdout), len(stderr), maxContainerOutput)
	}
}

// TestContainerChecksRunRepairGatesInContainersWithNoNetwork is the repair's
// boundary: each gate a fresh container of the checks image with no network,
// mounting the host's linter, in the repair's order.
func TestContainerChecksRunRepairGatesInContainersWithNoNetwork(t *testing.T) {
	logFile := fakeDocker(t)
	c := ContainerChecks{Image: pinnedChecksImage(t), ModCache: t.TempDir(), Linter: testLinter(t), GitCommonDir: t.TempDir()}

	gate, output, err := c.RunRepairGates(context.Background(), initModule(t))
	if err != nil || gate != "" {
		t.Fatalf("RunRepairGates = %q, %q, %v, want a clean pass", gate, output, err)
	}
	wantMount := bindMount(c.Linter, containerLinter, true)
	var commands []string
	for _, args := range dockerCalls(t, logFile) {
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
			c := ContainerChecks{Image: pinnedChecksImage(t), ModCache: t.TempDir(), Linter: testLinter(t), GitCommonDir: t.TempDir()}
			gate, output, err := c.RunRepairGates(context.Background(), initModule(t))
			if err != nil || gate != tt.want || output == "" {
				t.Fatalf("gate = %q, output = %q, err = %v, want %q with its output", gate, output, err, tt.want)
			}
		})
	}
	t.Run("an image not pinned", func(t *testing.T) {
		logFile := fakeDocker(t)
		c := ContainerChecks{Image: "golang:1", ModCache: t.TempDir(), Linter: testLinter(t), GitCommonDir: t.TempDir()}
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
	dir := initWebModule(t)
	c := testContainerChecks(t)
	c.Bun = fakeBun(t, filepath.Join(t.TempDir(), "bun"))
	cfg := &ChecksConfig{Gates: []CheckGate{
		{Name: "one", Argv: []string{"bun", "test"}, Dir: "web"},
		{Name: "two", Argv: []string{"bun", "run", "build"}, Dir: "web"},
		{Name: "three", Argv: []string{"go", "test", "./..."}, Dir: "."},
	}}
	if err := c.downloadConfiguredBunModules(context.Background(), dir, cfg); err != nil {
		t.Fatal(err)
	}
	calls := bunCalls(t, c.Bun)
	if len(calls) != 1 {
		t.Fatalf("bun install ran %d times, want once for web", len(calls))
	}
	if got, want := calls[0][1], filepath.Join(dir, webDir); got != want {
		t.Fatalf("bun install ran in %q, want %q", got, want)
	}
	want := []string{"install", "--frozen-lockfile", "--ignore-scripts", "--cache-dir", c.BunCache}
	if !slices.Equal(calls[0][2:], want) {
		t.Fatalf("bun install args = %v, want %v", calls[0][2:], want)
	}
}

func TestDownloadConfiguredBunModulesRefusesABadDirOrBun(t *testing.T) {
	t.Run("symlink outside the worktree", func(t *testing.T) {
		root := t.TempDir()
		if err := os.Symlink(t.TempDir(), filepath.Join(root, "escape")); err != nil {
			t.Fatal(err)
		}
		c := testContainerChecks(t)
		cfg := &ChecksConfig{Gates: []CheckGate{{Name: "escape", Argv: []string{"bun", "test"}, Dir: "escape"}}}
		if err := c.downloadConfiguredBunModules(context.Background(), root, cfg); err == nil || !strings.Contains(err.Error(), "outside the repository") {
			t.Fatalf("downloadConfiguredBunModules = %v, want a symlink outside the worktree refused", err)
		}
	})
	t.Run("bun missing", func(t *testing.T) {
		dir := initWebModule(t)
		c := testContainerChecks(t)
		c.Bun = filepath.Join(t.TempDir(), "missing-bun")
		cfg := &ChecksConfig{Gates: []CheckGate{{Name: "web", Argv: []string{"bun", "test"}, Dir: webDir}}}
		if err := c.downloadConfiguredBunModules(context.Background(), dir, cfg); err == nil || !strings.Contains(err.Error(), "bun install:") {
			t.Fatalf("downloadConfiguredBunModules = %v, want a bun install error", err)
		}
	})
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
	commands := func(t *testing.T, logFile, image string) []string {
		t.Helper()
		var out []string
		for _, args := range dockerCalls(t, logFile) {
			at := slices.Index(args, image)
			if at < 0 {
				t.Fatalf("docker invocation %v does not name the image", args)
			}
			out = append(out, strings.Join(args[at+1:], " "))
		}
		return out
	}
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
			env:       map[string]string{"DOCKER_FAKE_FAIL": "one-cmd", "DOCKER_FAKE_CODE": "125"},
			gates:     []CheckGate{{Name: "one", Argv: []string{"one-cmd"}, Dir: "."}},
			wantError: "docker run one",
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
			if got := commands(t, logFile, c.Image); !slices.Equal(got, tt.wantCmds) {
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
	t.Run("symlinked dir outside the worktree", func(t *testing.T) {
		root := t.TempDir()
		if err := os.Symlink(t.TempDir(), filepath.Join(root, "escape")); err != nil {
			t.Fatal(err)
		}
		c := testContainerChecks(t)
		ctx := withChecksConfig(context.Background(), &ChecksConfig{Gates: []CheckGate{{Name: "escape", Argv: []string{"true"}, Dir: "escape"}}})
		if _, _, err := c.Run(ctx, root, nil); err == nil || !strings.Contains(err.Error(), "outside the repository") {
			t.Fatalf("Run = %v, want a symlink outside the repository refused", err)
		}
	})
}
