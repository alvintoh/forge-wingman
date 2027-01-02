package runner

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// defaultGateTimeout bounds one containerised gate when ContainerChecks sets
// none: above go test's own 10-minute default, so a hung test fails there first.
const defaultGateTimeout = 15 * time.Minute

// defaultTestGateTimeout is that bound for the default test gate, as far above
// goTestTimeoutFlag's limit, for the packages to compile in.
const defaultTestGateTimeout = 25 * time.Minute

// containerKillTimeout bounds the docker kill that stops a timed-out gate.
const containerKillTimeout = 30 * time.Second

// maxContainerOutput bounds what one gate container's stdout keeps, and what its
// stderr keeps beside it, so one gate can hold twice this: a run that prints more
// loses the head and keeps the last bytes, so one that never stops printing cannot
// grow the runner's memory past that.
const maxContainerOutput = 8 << 20

// cappedBuffer keeps the last limit bytes written to it and discards the rest.
// It holds its buffer in a field, not by embedding, so io.Copy cannot reach the
// buffer's own ReadFrom and skip the cap.
type cappedBuffer struct {
	buf   []byte
	limit int
	pos   int
}

func (b *cappedBuffer) String() string {
	var s strings.Builder
	s.Write(b.buf[b.pos:])
	s.Write(b.buf[:b.pos])
	return s.String()
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if b.limit <= 0 {
		return n, nil
	}
	if len(b.buf) < b.limit {
		room := b.limit - len(b.buf)
		if len(p) <= room {
			b.buf = append(b.buf, p...)
			return n, nil
		}
		b.buf = append(b.buf, p[:room]...)
		p = p[room:]
	}
	if len(p) >= b.limit {
		copy(b.buf[:b.limit], p[len(p)-b.limit:])
		b.pos = 0
		return n, nil
	}
	first := copy(b.buf[b.pos:], p)
	copy(b.buf, p[first:])
	b.pos = (b.pos + len(p)) % b.limit
	return n, nil
}

// Paths inside the checks container.
const (
	containerWorkDir  = "/work"
	containerModCache = "/gomodcache"
	containerCache    = "/cache"
	containerLinter   = "/usr/local/bin/golangci-lint"
	containerBun      = "/usr/local/bin/bun"
	containerBunCache = "/cache/bun"
	containerSetupDir = "/setup"
	containerWebDir   = containerWorkDir + "/" + webDir
)

// checksContainerPrefix begins every gate container's name, so a timed-out gate
// can be killed by it.
const checksContainerPrefix = "wingman-checks-"

// dockerEnvNames are the variables the docker CLI itself runs under; none
// reaches a container, which is given only the --env values its run names.
var dockerEnvNames = slices.Concat(checkEnvNames, []string{"DOCKER_"})

// ContainerChecks runs RunChecks's gates, in its order and with its commands,
// each in a fresh container with no network whose only mounts are the
// worktree, a read-only module cache, a throwaway build cache, a read-only
// linter binary and the read-only git common directory; its temporary
// directory is the container's own memory. When the run's diff touches webDir
// it runs the web job's steps too, in containers of the same image that hold
// the worktree, the host's bun and a bun cache warmed beforehand. A checks file
// that names gates replaces the default ones: each configured gate runs
// in that same container with the linter and bun mounted, after bun packages
// are fetched for every directory whose gate runs bun.
//
// Packages are fetched in containers too, since the branch's go.mod, lockfile
// and .npmrc steer a fetch and the host holds a credentials file and API keys.
// They alone have a way out, narrowed to the package hosts by an egress proxy.
type ContainerChecks struct {
	// Image is the Go toolchain image, pinned by digest.
	Image string
	// ModCache is the host module cache a fetch container fills before each round.
	ModCache string
	// Linter is the host golangci-lint binary; it must run in Image.
	Linter string
	// Bun is the host bun binary the web gates run, and it must run in Image
	// too. The image cannot carry bun: it is the image go.mod's toolchain pins,
	// named by the workflow this repository's App may not push to, so the web
	// steps' interpreter is mounted as the linter is. bun needs nothing beyond
	// glibc to run.
	Bun string
	// BunCache is the host bun cache a fetch container fills before each round, which
	// the web gates' install resolves from: their containers have no network.
	BunCache string
	// GitCommonDir is the worktree's git common directory, mounted at its own
	// path so the worktree's .git file resolves; resolve it before an agent runs.
	GitCommonDir string
	// GateTimeout bounds one gate; zero means defaultGateTimeout.
	GateTimeout time.Duration
	// postgres is unset outside tests.
	postgres postgresOptions
	// goTestFlag is what GOFLAGS adds for the default test gate, empty for any other.
	goTestFlag string
	// SetupDir is the host folder a checks file's setup command fills, which the
	// gates mount read-only as their home.
	SetupDir string
	// setupTimeout is unset outside tests.
	setupTimeout time.Duration
	// ProxyBin is the runner binary a fetch's egress proxy runs in Image, so it
	// must be static there.
	ProxyBin string
	// EgressLogs receives what that proxy refused or failed, and what a Postgres
	// that exited under a gate printed; nil drops it.
	EgressLogs io.Writer
}

// Validate reports a configuration Run cannot use safely: an image not pinned
// by digest, or a path that is not absolute or that a --mount value cannot carry.
func (c ContainerChecks) Validate() error {
	if err := checkPinnedImage("checks", c.Image); err != nil {
		return err
	}
	paths := map[string]string{
		"module cache": c.ModCache, "linter": c.Linter, "bun": c.Bun,
		"bun cache": c.BunCache, "git common dir": c.GitCommonDir, "egress proxy binary": c.ProxyBin,
		"setup folder": c.SetupDir,
	}
	for name, p := range paths {
		if err := checkMountPath("checks "+name, p); err != nil {
			return err
		}
	}
	return nil
}

// ValidateRepair is Validate for RunRepairGates: the image pinned, and the
// module cache, the linter and the git common directory every Go gate mounts.
// The repair runs no lint gate of its own, but its test gate runs the
// repository's tests, which exec golangci-lint, so the linter is required.
func (c ContainerChecks) ValidateRepair() error {
	if err := checkPinnedImage("checks", c.Image); err != nil {
		return err
	}
	for name, p := range map[string]string{
		"module cache": c.ModCache, "linter": c.Linter, "git common dir": c.GitCommonDir, "egress proxy binary": c.ProxyBin,
	} {
		if err := checkMountPath("checks "+name, p); err != nil {
			return err
		}
	}
	return nil
}

// RunRepairGates is a RepairGateRunner with the host RunRepairGates's contract,
// each gate in a fresh container of the checks image with no network, as Run's
// are: a resolved rebase's tests are code an agent wrote, so they run where no
// credentials file and no API key can be read.
func (c ContainerChecks) RunRepairGates(ctx context.Context, dir string) (string, string, error) {
	if err := c.ValidateRepair(); err != nil {
		return "", "", err
	}
	dir, fetchNote, err := c.gateDir(ctx, dir)
	if err != nil {
		return "", "", err
	}
	cache, cleanup, err := c.gateCache()
	if err != nil {
		return "", "", err
	}
	defer cleanup()

	stdout, stderr, failed, err := c.runGate(ctx, dir, cache, checkGofmt, gofmtArgs...)
	if err != nil {
		return "", "", err
	}
	if failed || gofmtListed([]byte(stdout)) {
		return checkGofmt, stdout + stderr, nil
	}
	for _, g := range repairGates {
		stdout, stderr, failed, err := c.runGate(ctx, dir, cache, g.gate, append([]string{g.bin}, g.args...)...)
		if err != nil {
			return "", "", err
		}
		if failed {
			return g.gate, fetchNote + stdout + stderr, nil
		}
	}
	return "", "", nil
}

// Run is a CheckRunner with RunChecks's contract. Before the gates it fetches
// the module's dependencies into ModCache and — when changed touches webDir and
// no checks file configures the gates — web's packages into BunCache, each in a
// container of its own; inside a gate the module proxy is off and an install
// resolves from that cache, so a dependency no fetch brought fails a gate rather
// than reaching the network. A gate that times out is killed and reported as
// failed; docker failing to start one is an error, and so is a fetch that times
// out ahead of the default gates.
func (c ContainerChecks) Run(ctx context.Context, dir string, changed []string) (string, string, error) {
	cfg := checksConfigFrom(ctx)
	if hasConfiguredGates(cfg) {
		return c.runConfigured(ctx, dir, cfg)
	}
	dir, fetchNote, err := c.gateDir(ctx, dir)
	if err != nil {
		return "", "", err
	}
	web, webNote := touchesWeb(changed), ""
	if web {
		// Docker creates a missing workdir, as root, in the mounted worktree.
		if _, err := safeGateDir(dir, webDir); err != nil {
			return checkWebInstall, err.Error(), nil
		}
		if webNote, err = c.fetchBunPackages(ctx, dir, webDir); err != nil {
			return "", "", err
		}
	}
	cache, cleanup, err := c.gateCache()
	if err != nil {
		return "", "", err
	}
	defer cleanup()

	stdout, stderr, failed, err := c.runGate(ctx, dir, cache, checkGofmt, gofmtArgs...)
	if err != nil {
		return "", "", err
	}
	if failed || gofmtListed([]byte(stdout)) {
		return checkGofmt, stdout + stderr, nil
	}
	for _, g := range exitGates {
		gc := c
		if g.gate == checkTest {
			gc = c.forDefaultTests()
		}
		stdout, stderr, failed, err := gc.runGate(ctx, dir, cache, g.gate, append([]string{g.bin}, g.args...)...)
		if err != nil {
			return "", "", err
		}
		if failed {
			return g.gate, fetchNote + stdout + stderr, nil
		}
	}
	if !web {
		return "", "", nil
	}
	for _, s := range webSteps(true) {
		// Again before each step: a test or the step before may have removed it.
		if _, err := safeGateDir(dir, webDir); err != nil {
			return s.gate, err.Error(), nil
		}
		stdout, stderr, failed, err := c.runWebGate(ctx, dir, s.gate, append([]string{containerBun}, s.args...)...)
		if err != nil {
			return "", "", err
		}
		if failed {
			return s.gate, webNote + stdout + stderr, nil
		}
	}
	return "", "", nil
}

// runConfigured runs a checks file's gates against dir in its order, stopping
// at the first failure. Bun packages are fetched for every directory whose gate
// runs bun before any gate runs, since an earlier gate may read them. A fetch
// that times out, or a gate directory the branch removed or replaced, is that
// gate failing: the branch caused it, so its next round can fix it. A fetch that
// failed is named ahead of a failing gate's own output.
//
// A listed Postgres starts ahead of the fetches, so a slow one of those cannot
// make the server look unable to start, and serves this round alone.
func (c ContainerChecks) runConfigured(ctx context.Context, dir string, cfg *ChecksConfig) (gate, output string, err error) {
	dir, err = filepath.Abs(dir)
	if err != nil {
		return "", "", err
	}
	if err := cfg.runnable(); err != nil {
		return "", "", err
	}
	pg, err := c.startService(ctx)
	if err != nil {
		return "", "", err
	}
	defer func() {
		if serr := pg.stop(ctx); serr != nil && err == nil {
			gate, output, err = "", "", serr
		}
	}()
	goNote, err := c.fetchGoModules(ctx, dir)
	if errors.Is(err, errFetchTimeout) {
		return cfg.Gates[0].Name, err.Error(), nil
	} else if err != nil {
		return "", "", err
	}
	bunNotes := make(map[string]string)
	fetchNotes := goNote
	for _, g := range slices.Concat(cfg.Gates, cfg.fetchFor) {
		if _, fetched := bunNotes[g.Dir]; fetched || !gateRunsBun(g) {
			continue
		}
		if c.Bun == "" || c.BunCache == "" {
			continue
		}
		if _, err := safeGateDir(dir, g.Dir); err != nil {
			continue // reported when g's turn comes
		}
		note, err := c.fetchBunPackages(ctx, dir, g.Dir)
		if errors.Is(err, errFetchTimeout) {
			return g.Name, err.Error(), nil
		} else if err != nil {
			return "", "", err
		}
		bunNotes[g.Dir] = note
		fetchNotes += note
	}
	cache, cleanup, err := c.gateCache()
	if err != nil {
		return "", "", err
	}
	defer cleanup()
	if cfg.beforeGates != nil {
		if err := cfg.beforeGates(ctx); err != nil {
			return "", "", err
		}
	}
	for _, g := range cfg.Gates {
		if _, err := safeGateDir(dir, g.Dir); err != nil {
			return g.Name, err.Error(), nil
		}
		output, failed, err := c.runConfigGate(ctx, dir, cache, pg, g, cfg.gateLimit)
		if err != nil || failed {
			if lost := c.lostPostgres(ctx, pg, g.Name); lost != nil {
				return "", "", lost
			}
		}
		if err != nil {
			return "", "", err
		}
		if failed {
			if cfg.fetchFor != nil { // it may use any of their packages
				return g.Name, fetchNotes + output, nil
			}
			return g.Name, goNote + bunNotes[g.Dir] + output, nil
		}
	}
	return "", "", nil
}

// RunPackageTest runs one package's tests in a fresh container of the checks
// image: Run's counterpart for the single-package probe the pre-PR loop's
// guard scan makes. It is the same image, the same mounts and no network, so
// the branch's tests run where the gates run them and not on the host; it reads
// the module cache Run filled and fetches nothing itself, and a container of its
// own means a probe never answers from, or leaves anything in, another gate's
// build.
//
// Its caller bounds it: the probe's own context deadline is what stops one, so
// a package whose tests do not finish never spends the run's whole budget.
//
// When ctx's checks file lists Postgres the tests get a server of their own, and
// when it has a setup command they get its folder, as the gates do.
func (c ContainerChecks) RunPackageTest(ctx context.Context, dir, pkg string) (failed bool, output string, err error) {
	dir, err = filepath.Abs(dir)
	if err != nil {
		return false, "", err
	}
	cache, cleanup, err := c.gateCache()
	if err != nil {
		return false, "", err
	}
	defer cleanup()

	pg, err := c.startService(ctx)
	if err != nil {
		return false, "", err
	}
	defer func() {
		if serr := pg.stop(ctx); serr != nil && err == nil {
			failed, output, err = false, "", serr
		}
	}()
	stdout, stderr, failed, err := c.runContainer(ctx, pkg, func(name string) hardenedRun {
		return pg.join(c.withSetup(ctx, c.gateRun(name, dir, cache, []string{"go", "test", pkg})))
	})
	if err != nil || failed {
		if lost := c.lostPostgres(ctx, pg, pkg); lost != nil {
			return false, "", lost
		}
	}
	if err != nil {
		return false, "", err
	}
	return failed, stdout + stderr, nil
}

// RunWeb is a WebBunRunner: bun with args in a fresh container of the checks
// image, over the worktree and with no network, so the branch's web tests and
// the TypeScript compiler in its node_modules run where the gates run them.
// Its caller bounds it, as RunPackageTest's does. The folder of a setup command
// in ctx's checks file is mounted as a gate's is.
func (c ContainerChecks) RunWeb(ctx context.Context, dir string, args ...string) (stdout, stderr string, failed bool, err error) {
	dir, err = filepath.Abs(dir)
	if err != nil {
		return "", "", false, err
	}
	return c.runContainer(ctx, "web-bun", func(name string) hardenedRun {
		return c.withSetup(ctx, c.webBunRun(name, dir, append([]string{containerBun}, args...)))
	})
}

// Format is a Formatter that runs the gate's fixing command in a fresh
// container of the checks image with no network: gofmt -w for checkGofmt, the
// host's bun running web's fmt script for checkWebFmtCheck. As RunFormat does,
// it reports only a formatter that could not be run, not one that exited
// non-zero.
func (c ContainerChecks) Format(ctx context.Context, dir, gate string) error {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return fmt.Errorf("formatting %s: %w", gate, err)
	}
	switch gate {
	case checkGofmt:
		cache, cleanup, cerr := c.gateCache()
		if cerr != nil {
			return fmt.Errorf("formatting %s: %w", gate, cerr)
		}
		defer cleanup()
		_, _, _, err = c.runGate(ctx, dir, cache, gate, gofmtFixArgs...)
	case checkWebFmtCheck:
		_, _, _, err = c.runContainer(ctx, gate, func(name string) hardenedRun {
			return c.webBunRun(name, dir, append([]string{containerBun}, webFmtFixArgs...))
		})
	default:
		return fmt.Errorf("formatting %s: no formatter for this gate", gate)
	}
	if err != nil {
		return fmt.Errorf("formatting %s: %w", gate, err)
	}
	return nil
}

// gateDir prepares dir for one gate run: absolute, with the module cache
// filled, and what a failed fetch said.
func (c ContainerChecks) gateDir(ctx context.Context, dir string) (abs, fetchNote string, err error) {
	abs, err = filepath.Abs(dir)
	if err != nil {
		return "", "", err
	}
	fetchNote, err = c.fetchGoModules(ctx, abs)
	return abs, fetchNote, err
}

// gateCache makes the throwaway cache one gate run writes to — its compiled
// packages, its lint cache and its home — and returns it with the function
// that removes it. It creates the package caches a gate mounts too: docker
// refuses a mount whose source is missing, and a repository with no
// dependencies fills neither.
func (c ContainerChecks) gateCache() (string, func(), error) {
	for _, dir := range []string{c.ModCache, c.BunCache} {
		if dir == "" {
			continue
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", nil, err
		}
	}
	cache, err := os.MkdirTemp("", "wingman-checks-")
	if err != nil {
		return "", nil, err
	}
	for _, sub := range []string{"go-build", "lint", "home"} {
		if err := os.Mkdir(filepath.Join(cache, sub), 0o700); err != nil {
			_ = os.RemoveAll(cache)
			return "", nil, err
		}
	}
	return cache, func() { _ = os.RemoveAll(cache) }, nil
}

// gateTimeout is the bound on one gate, and on one package fetch.
func (c ContainerChecks) gateTimeout() time.Duration {
	if c.GateTimeout <= 0 {
		return defaultGateTimeout
	}
	return c.GateTimeout
}

// forDefaultTests is c for the default test gate: go test's longer limit, and a
// container that outlasts it.
func (c ContainerChecks) forDefaultTests() ContainerChecks {
	c.goTestFlag = " " + goTestTimeoutFlag
	if c.GateTimeout <= 0 {
		c.GateTimeout = defaultTestGateTimeout
	}
	return c
}

// runGate runs argv in a fresh container against dir, reporting whether it
// exited non-zero or timed out. An exit of 125 to 127 is docker or the
// container failing to start argv, which is an error, not a gate failure.
func (c ContainerChecks) runGate(ctx context.Context, dir, cache, gate string, argv ...string) (stdout, stderr string, failed bool, err error) {
	return c.runContainer(ctx, gate, func(name string) hardenedRun {
		return c.gateRun(name, dir, cache, argv)
	})
}

// runWebGate runs one of the web job's steps in a fresh container against dir,
// reporting as runGate does.
func (c ContainerChecks) runWebGate(ctx context.Context, dir, gate string, argv ...string) (stdout, stderr string, failed bool, err error) {
	return c.runContainer(ctx, gate, func(name string) hardenedRun {
		return c.webGateRun(name, dir, argv)
	})
}

// runConfigGate runs one checks file gate in a fresh container against dir. A
// command the container cannot find or start is that gate failing, since the
// branch can delete a script or package its argv names, and so is its own exit
// of dockerFailed; docker itself failing is still an error.
func (c ContainerChecks) runConfigGate(ctx context.Context, dir, cache string, pg *postgres, g CheckGate, limit time.Duration) (output string, failed bool, err error) {
	if limit > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeoutCause(ctx, limit, fmt.Errorf("its own limit of %s ran out", limit))
		defer cancel()
	}
	stdout, stderr, failed, killErr, err := c.runKillable(ctx, g.Name, func(name string) hardenedRun {
		return pg.join(c.withSetup(ctx, c.configGateRun(name, dir, cache, g)))
	})
	if limit > 0 && killErr != nil {
		return "", false, fmt.Errorf("stopping %s: %w", g.Name, killErr)
	}
	var start *containerStartError
	if errors.As(err, &start) && (start.code != dockerFailed || !dockerReported(start.stderr)) {
		return start.stdout + start.stderr, true, nil
	}
	return stdout + stderr, failed, err
}

// dockerFailed is docker run's own exit code when docker, not the command,
// failed. dockerCannotRun's other two codes are the command's: not executable
// or not found.
const dockerFailed = 125

// dockerReported reports whether stderr carries docker run's own error: a line
// it prefixes with its name, the pointer to its help, the log line it leaves
// when it loses the daemon mid-run, or one of those error texts at the end
// after tail-kept output glued it to a partial line. A gate can print one of
// them and exit dockerFailed too; that reads as docker's, which ends the
// branch's own run, where the other reading would spend its rounds on a
// failure no edit can fix. Neither reading passes the gate.
func dockerReported(stderr string) bool {
	if strings.HasPrefix(stderr, "docker: ") || strings.Contains(stderr, "\ndocker: ") ||
		strings.Contains(stderr, "'docker run --help'") ||
		strings.Contains(stderr, `level=error msg="error waiting for container`) {
		return true
	}
	// Tail-kept stderr can glue docker's own error to container output that
	// ended without a newline, so the line-prefix tests above miss it.
	end := strings.TrimRight(stderr, "\r\n")
	lastLine := end[strings.LastIndexByte(end, '\n')+1:]
	return strings.Contains(lastLine, "docker: Error response from daemon") ||
		strings.Contains(lastLine, "docker: denied") ||
		strings.Contains(lastLine, "docker: Cannot connect to the Docker daemon")
}

// containerStartError reports a container whose command never ran properly: an
// exit code dockerCannotRun names, with what the run printed.
type containerStartError struct {
	gate           string
	code           int
	stdout, stderr string
}

func (e *containerStartError) Error() string {
	return fmt.Sprintf("docker run %s: exit %d: %s", e.gate, e.code, truncateTail(e.stderr, logErrorLimit))
}

// boundedTimeout is limit, or what ctx's own deadline leaves when that is less.
func boundedTimeout(ctx context.Context, limit time.Duration) time.Duration {
	if deadline, ok := ctx.Deadline(); ok {
		limit = min(limit, max(0, time.Until(deadline)))
	}
	return limit
}

// runContainer runs one hardened gate container to completion, reporting a
// non-zero exit or a timeout as a failure of gate and docker or the container
// failing to start as an error. A timeout is said ahead of the output, whose end
// a prompt cuts off, and names whichever limit ran out.
func (c ContainerChecks) runContainer(ctx context.Context, gate string, build func(name string) hardenedRun) (stdout, stderr string, failed bool, err error) {
	stdout, stderr, failed, _, err = c.runKillable(ctx, gate, build)
	return stdout, stderr, failed, err
}

// runKillable is runContainer that also reports, as killErr, a stopped container
// docker could not kill, which may still be writing to its mounts.
func (c ContainerChecks) runKillable(ctx context.Context, gate string, build func(name string) hardenedRun) (stdout, stderr string, failed bool, killErr, err error) {
	timeout := boundedTimeout(ctx, c.gateTimeout())
	gctx, cancel := context.WithTimeoutCause(ctx, c.gateTimeout(), fmt.Errorf("its own limit of %s ran out", c.gateTimeout()))
	defer cancel()

	name, err := containerName(checksContainerPrefix)
	if err != nil {
		return "", "", false, nil, err
	}
	outBuf, errBuf := cappedBuffer{limit: maxContainerOutput}, cappedBuffer{limit: maxContainerOutput}
	cmd := hardenedRunCommand(gctx, build(name))
	cmd.Stdout, cmd.Stderr = &outBuf, &errBuf
	stop := cmd.Cancel
	cmd.Cancel = func() error {
		err := stop()
		if errors.Is(err, errContainerNotKilled) {
			killErr = err
		}
		return err
	}
	runErr := cmd.Run()

	stdout, stderr = outBuf.String(), errBuf.String()
	var exitErr *exec.ExitError
	switch {
	case gctx.Err() != nil:
		return fmt.Sprintf("%s stopped after %s: %v\n", gate, timeout.Round(time.Second), context.Cause(gctx)) + stdout, stderr, true, killErr, nil
	case runErr == nil:
		return stdout, stderr, false, nil, nil
	case errors.As(runErr, &exitErr) && dockerCannotRun(exitErr.ExitCode()):
		return "", "", false, nil, &containerStartError{gate: gate, code: exitErr.ExitCode(), stdout: stdout, stderr: stderr}
	case errors.As(runErr, &exitErr):
		return stdout, stderr, true, nil, nil
	default:
		return "", "", false, nil, fmt.Errorf("docker run %s: %w", gate, runErr)
	}
}

// gateRun is the hardened container for one Go gate. The linter is mounted
// when one is configured, as both the checks' lint gate and the repair's test
// gate need it.
func (c ContainerChecks) gateRun(name, dir, cache string, argv []string) hardenedRun {
	run := hardenedRun{
		Name:    name,
		Network: "none",
		Mounts: []string{
			bindMount(dir, containerWorkDir, false),
			bindMount(c.ModCache, containerModCache, true),
			bindMount(cache, containerCache, false),
			bindMount(c.GitCommonDir, c.GitCommonDir, true),
		},
		Workdir: containerWorkDir,
		Env: []string{
			"GOMODCACHE=" + containerModCache,
			"GOCACHE=" + containerCache + "/go-build",
			"GOLANGCI_LINT_CACHE=" + containerCache + "/lint",
			"TMPDIR=/tmp",
			"HOME=" + containerCache + "/home",
			"GOPROXY=off",
			"GOFLAGS=-mod=readonly -buildvcs=false" + c.goTestFlag,
			"GOTOOLCHAIN=local",
		},
		Image: c.Image,
		Argv:  argv,
	}
	if c.Linter != "" {
		run.Mounts = slices.Insert(run.Mounts, 3, bindMount(c.Linter, containerLinter, true))
	}
	return run
}

// configGateRun is the hardened container for one checks file gate: the same
// image, mounts and no network as a Go gate, with bun and its cache mounted too
// and the gate's own dir as the working directory.
func (c ContainerChecks) configGateRun(name, dir, cache string, g CheckGate) hardenedRun {
	mounts := []string{
		bindMount(dir, containerWorkDir, false),
		bindMount(c.ModCache, containerModCache, true),
		bindMount(cache, containerCache, false),
		bindMount(c.GitCommonDir, c.GitCommonDir, true),
	}
	if c.Linter != "" {
		mounts = append(mounts, bindMount(c.Linter, containerLinter, true))
	}
	if c.Bun != "" {
		mounts = append(mounts, bindMount(c.Bun, containerBun, true))
	}
	if c.BunCache != "" {
		mounts = append(mounts, bindMount(c.BunCache, containerBunCache, false))
	}
	return hardenedRun{
		Name:    name,
		Network: "none",
		Mounts:  mounts,
		Workdir: path.Join(containerWorkDir, g.Dir),
		Env: []string{
			"GOMODCACHE=" + containerModCache,
			"GOCACHE=" + containerCache + "/go-build",
			"GOLANGCI_LINT_CACHE=" + containerCache + "/lint",
			"TMPDIR=/tmp",
			"HOME=" + containerCache + "/home",
			"GOPROXY=off",
			"GOFLAGS=-mod=readonly -buildvcs=false",
			"GOTOOLCHAIN=local",
			"BUN_INSTALL_CACHE_DIR=" + containerBunCache,
		},
		Image: c.Image,
		Argv:  g.Argv,
	}
}

// webGateRun is the hardened container for one of the web job's steps: the
// worktree, the host's bun mounted as the linter is, and the cache its install
// resolves from, with webDir as the working directory. It mounts no Go cache
// and no linter — a web step runs none of the repository's Go code.
func (c ContainerChecks) webGateRun(name, dir string, argv []string) hardenedRun {
	return hardenedRun{
		Name:    name,
		Network: "none",
		Mounts: []string{
			bindMount(dir, containerWorkDir, false),
			bindMount(c.Bun, containerBun, true),
			bindMount(c.BunCache, containerBunCache, false),
		},
		Workdir: containerWebDir,
		Env: []string{
			"TMPDIR=/tmp",
			"HOME=/tmp",
			"BUN_INSTALL_CACHE_DIR=" + containerBunCache,
		},
		Image: c.Image,
		Argv:  argv,
	}
}

// webBunRun is webGateRun without the bun cache, which the fmt script, the web
// tests and the guard reader never read: the worktree and the host's bun alone.
func (c ContainerChecks) webBunRun(name, dir string, argv []string) hardenedRun {
	return hardenedRun{
		Name:    name,
		Network: "none",
		Mounts: []string{
			bindMount(dir, containerWorkDir, false),
			bindMount(c.Bun, containerBun, true),
		},
		Workdir: containerWebDir,
		Env:     []string{"TMPDIR=/tmp", "HOME=/tmp"},
		Image:   c.Image,
		Argv:    argv,
	}
}

// bindMount is a --mount value binding host src at dst.
func bindMount(src, dst string, readOnly bool) string {
	m := "type=bind,src=" + src + ",dst=" + dst
	if readOnly {
		m += ",readonly"
	}
	return m
}

// containerName is a name unique to one container, beginning prefix, so a
// timeout can kill it by name.
func containerName(prefix string) (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return prefix + hex.EncodeToString(b), nil
}

// errContainerNotKilled reports a container that may still be running after
// docker was told to kill it.
var errContainerNotKilled = errors.New("the container may still be running")

// killContainer stops a gate's container, on a context of its own since the
// gate's has already ended. One that had already ended is not an error.
func killContainer(ctx context.Context, name string) error {
	kctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), containerKillTimeout)
	defer cancel()
	cmd := exec.CommandContext(kctx, "docker", "kill", name)
	cmd.Env = filterEnv(os.Environ(), dockerEnvNames)
	if out, err := cmd.CombinedOutput(); err != nil {
		text := strings.TrimSpace(string(out))
		if strings.Contains(text, "No such container") || strings.Contains(text, "is not running") {
			return nil
		}
		return fmt.Errorf("docker kill %s: %w: %w: %s", name, errContainerNotKilled, err, text)
	}
	return nil
}
