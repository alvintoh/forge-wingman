package runner

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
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

// containerKillTimeout bounds the docker kill that stops a timed-out gate.
const containerKillTimeout = 30 * time.Second

// maxContainerOutput bounds what one gate container's stdout, and its stderr,
// keep: a run that prints more loses the tail, so one that never stops printing
// cannot grow the runner's memory.
const maxContainerOutput = 8 << 20

// cappedBuffer collects the first limit bytes written to it and discards the
// rest. It holds its buffer in a field, not by embedding, so io.Copy cannot
// reach the buffer's own ReadFrom and skip the cap.
type cappedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (b *cappedBuffer) String() string { return b.buf.String() }

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if room := b.limit - b.buf.Len(); room > 0 {
		b.buf.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}

// Paths inside the checks container.
const (
	containerWorkDir  = "/work"
	containerModCache = "/gomodcache"
	containerCache    = "/cache"
	containerLinter   = "/usr/local/bin/golangci-lint"
	containerBun      = "/usr/local/bin/bun"
	containerBunCache = "/cache/bun"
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
// on the starting commit replaces the default gates: each configured gate runs
// in that same container with the linter and bun mounted, after bun packages
// are fetched for every directory whose gate runs bun.
type ContainerChecks struct {
	// Image is the Go toolchain image, pinned by digest.
	Image string
	// ModCache is the host module cache the runner fills before each round.
	ModCache string
	// Linter is the host golangci-lint binary; it must run in Image.
	Linter string
	// Bun is the host bun binary the web gates run, and it must run in Image
	// too. The image cannot carry bun: it is the image go.mod's toolchain pins,
	// named by the workflow this repository's App may not push to, so the web
	// steps' interpreter is mounted as the linter is. bun needs nothing beyond
	// glibc to run.
	Bun string
	// BunCache is the host bun cache the runner fills before each round, which
	// the web gates' install resolves from: their containers have no network.
	BunCache string
	// GitCommonDir is the worktree's git common directory, mounted at its own
	// path so the worktree's .git file resolves; resolve it before an agent runs.
	GitCommonDir string
	// GateTimeout bounds one gate; zero means defaultGateTimeout.
	GateTimeout time.Duration
}

// Validate reports a configuration Run cannot use safely: an image not pinned
// by digest, or a path that is not absolute or that a --mount value cannot carry.
func (c ContainerChecks) Validate() error {
	if err := checkPinnedImage("checks", c.Image); err != nil {
		return err
	}
	paths := map[string]string{
		"module cache": c.ModCache, "linter": c.Linter, "bun": c.Bun,
		"bun cache": c.BunCache, "git common dir": c.GitCommonDir,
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
		"module cache": c.ModCache, "linter": c.Linter, "git common dir": c.GitCommonDir,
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
	dir, err := c.gateDir(ctx, dir)
	if err != nil {
		return "", "", err
	}
	cache, cleanup, err := gateCache()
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
			return g.gate, stdout + stderr, nil
		}
	}
	return "", "", nil
}

// Run is a CheckRunner with RunChecks's contract. Before the gates it
// downloads the module's dependencies into ModCache on the host, and — when
// changed touches webDir and no checks file configures the gates — web's
// dependencies into BunCache, running no repository code either way; inside,
// the module proxy is off and an install resolves from that cache, so a
// dependency neither download fetched fails a gate rather than reaching the
// network. A checks file's gates replace the default gates: each runs in a
// fresh container with the worktree, module cache, throwaway cache, linter and
// bun mounted and no network, after bun packages are fetched on the host for
// every directory whose gate runs bun. A gate that times out is killed and
// reported as failed; docker failing to start one is an error.
func (c ContainerChecks) Run(ctx context.Context, dir string, changed []string) (string, string, error) {
	cfg := checksConfigFrom(ctx)
	if cfg != nil {
		return c.runConfigured(ctx, dir, cfg)
	}
	dir, err := c.gateDir(ctx, dir)
	if err != nil {
		return "", "", err
	}
	web := touchesWeb(changed)
	if web {
		if err := c.downloadWebModules(ctx, dir); err != nil {
			return "", "", err
		}
	}
	cache, cleanup, err := gateCache()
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
		stdout, stderr, failed, err := c.runGate(ctx, dir, cache, g.gate, append([]string{g.bin}, g.args...)...)
		if err != nil {
			return "", "", err
		}
		if failed {
			return g.gate, stdout + stderr, nil
		}
	}
	if !web {
		return "", "", nil
	}
	for _, s := range webSteps(true) {
		stdout, stderr, failed, err := c.runWebGate(ctx, dir, s.gate, append([]string{containerBun}, s.args...)...)
		if err != nil {
			return "", "", err
		}
		if failed {
			return s.gate, stdout + stderr, nil
		}
	}
	return "", "", nil
}

// runConfigured runs a checks file's gates against dir in its order, stopping
// at the first failure. The host module download is best effort so a bun-only
// configured repository does not depend on the host carrying a Go toolchain.
func (c ContainerChecks) runConfigured(ctx context.Context, dir string, cfg *ChecksConfig) (string, string, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return "", "", err
	}
	for _, g := range cfg.Gates {
		if _, err := safeGateDir(dir, g.Dir); err != nil {
			return "", "", fmt.Errorf("gate %s: %w", g.Name, err)
		}
	}
	_ = c.downloadModules(ctx, dir)
	if err := c.downloadConfiguredBunModules(ctx, dir, cfg); err != nil {
		return "", "", err
	}
	if c.BunCache != "" {
		if err := os.MkdirAll(c.BunCache, 0o700); err != nil {
			return "", "", err
		}
	}
	cache, cleanup, err := gateCache()
	if err != nil {
		return "", "", err
	}
	defer cleanup()
	for _, g := range cfg.Gates {
		stdout, stderr, failed, err := c.runConfigGate(ctx, dir, cache, g)
		if err != nil {
			return "", "", err
		}
		if failed {
			return g.Name, stdout + stderr, nil
		}
	}
	return "", "", nil
}

// RunPackageTest runs one package's tests in a fresh container of the checks
// image: Run's counterpart for the single-package probe the pre-PR loop's
// guard scan makes. It is the same image, the same mounts and no network, so
// the branch's tests run where the gates run them and not on the host; the
// module cache is the one Run fills, and a container of its own means a probe
// never answers from, or leaves anything in, another gate's build.
//
// Its caller bounds it: the probe's own context deadline is what stops one, so
// a package whose tests do not finish never spends the run's whole budget.
func (c ContainerChecks) RunPackageTest(ctx context.Context, dir, pkg string) (bool, string, error) {
	dir, err := c.gateDir(ctx, dir)
	if err != nil {
		return false, "", err
	}
	cache, cleanup, err := gateCache()
	if err != nil {
		return false, "", err
	}
	defer cleanup()

	stdout, stderr, failed, err := c.runGate(ctx, dir, cache, pkg, "go", "test", pkg)
	if err != nil {
		return false, "", err
	}
	return failed, stdout + stderr, nil
}

// RunWeb is a WebBunRunner: bun with args in a fresh container of the checks
// image, over the worktree and with no network, so the branch's web tests and
// the TypeScript compiler in its node_modules run where the gates run them.
// Its caller bounds it, as RunPackageTest's does.
func (c ContainerChecks) RunWeb(ctx context.Context, dir string, args ...string) (stdout, stderr string, failed bool, err error) {
	dir, err = filepath.Abs(dir)
	if err != nil {
		return "", "", false, err
	}
	return c.runContainer(ctx, "web-bun", func(name string) hardenedRun {
		return c.webBunRun(name, dir, append([]string{containerBun}, args...))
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
		cache, cleanup, cerr := gateCache()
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
// filled. A download that runs and fails is not an error there — the gate then
// fails on the same missing module, with output the next round can act on.
func (c ContainerChecks) gateDir(ctx context.Context, dir string) (string, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	if err := c.downloadModules(ctx, dir); err != nil {
		return "", err
	}
	return dir, nil
}

// gateCache makes the throwaway cache one gate run writes to — its compiled
// packages, its lint cache and its home — and returns it with the function
// that removes it.
func gateCache() (string, func(), error) {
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

// gateTimeout is the bound on one gate, and on the web dependency download.
func (c ContainerChecks) gateTimeout() time.Duration {
	if c.GateTimeout <= 0 {
		return defaultGateTimeout
	}
	return c.GateTimeout
}

// downloadModules fills ModCache with dir's dependencies. A download that runs
// and fails is not an error: the gates then fail on the same missing module,
// with output the next round can act on.
func (c ContainerChecks) downloadModules(ctx context.Context, dir string) error {
	cmd := exec.CommandContext(ctx, "go", "mod", "download")
	cmd.Dir = dir
	cmd.Env = append(checkCmdEnv(), "GOMODCACHE="+c.ModCache)
	err := cmd.Run()
	var exitErr *exec.ExitError
	if err != nil && !errors.As(err, &exitErr) {
		return fmt.Errorf("go mod download: %w", err)
	}
	return nil
}

// downloadWebModules fills BunCache with web's dependencies before the web
// gates, installing where the web job's install does but with --ignore-scripts:
// an install runs the project's lifecycle scripts, which are the branch's code
// and would otherwise run on the host rather than in the container every gate
// runs in. A download that runs and fails is not an error: the web-install gate
// then fails on the same problem, with output the next round can act on. The
// host install has network, so it is bounded like a gate; a hung one is an
// error, since killing it leaves nothing for a gate to fail on.
func (c ContainerChecks) downloadWebModules(ctx context.Context, dir string) error {
	return c.downloadBunModules(ctx, filepath.Join(dir, webDir))
}

// downloadBunModules fills BunCache with the dependencies of the project in
// dir, with lifecycle scripts disabled so the branch's code never runs on the
// host. A download that runs and fails is not an error, for the same reason
// downloadWebModules ignores one; a hung download is an error.
func (c ContainerChecks) downloadBunModules(ctx context.Context, dir string) error {
	if err := os.MkdirAll(c.BunCache, 0o700); err != nil {
		return err
	}
	timeout := c.gateTimeout()
	ictx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ictx, c.Bun, "install", "--frozen-lockfile", "--ignore-scripts", "--cache-dir", c.BunCache)
	cmd.Dir = dir
	cmd.Env = checkCmdEnv()
	var exitErr *exec.ExitError
	err := cmd.Run()
	switch {
	case ictx.Err() != nil && ctx.Err() == nil:
		return fmt.Errorf("bun install: stopped after %s: %w", timeout, ictx.Err())
	case err != nil && !errors.As(err, &exitErr):
		return fmt.Errorf("bun install: %w", err)
	}
	return nil
}

// downloadConfiguredBunModules fetches packages once for each directory a
// checks file gate that runs bun names, in the order the gates name them.
func (c ContainerChecks) downloadConfiguredBunModules(ctx context.Context, dir string, cfg *ChecksConfig) error {
	seen := make(map[string]bool)
	for _, g := range cfg.Gates {
		if !gateRunsBun(g) {
			continue
		}
		workDir, err := safeGateDir(dir, g.Dir)
		if err != nil {
			return fmt.Errorf("gate %s: %w", g.Name, err)
		}
		if seen[workDir] {
			continue
		}
		seen[workDir] = true
		if err := c.downloadBunModules(ctx, workDir); err != nil {
			return err
		}
	}
	return nil
}

// gateRunsBun reports whether g's argv runs bun itself or names it inside a
// command argument (npx bun, sh -c "bun test").
func gateRunsBun(g CheckGate) bool {
	for _, a := range g.Argv {
		for _, field := range strings.Fields(a) {
			if filepath.Base(field) == "bun" {
				return true
			}
		}
	}
	return false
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

// runConfigGate runs one checks file gate in a fresh container against dir,
// reporting as runGate does.
func (c ContainerChecks) runConfigGate(ctx context.Context, dir, cache string, g CheckGate) (stdout, stderr string, failed bool, err error) {
	if len(g.Argv) == 0 {
		return "", "", false, fmt.Errorf("gate %s has no argv", g.Name)
	}
	return c.runContainer(ctx, g.Name, func(name string) hardenedRun {
		return c.configGateRun(name, dir, cache, g)
	})
}

// runContainer runs one hardened gate container to completion, reporting a
// non-zero exit or a timeout as a failure of gate and docker or the container
// failing to start as an error.
func (c ContainerChecks) runContainer(ctx context.Context, gate string, build func(name string) hardenedRun) (stdout, stderr string, failed bool, err error) {
	timeout := c.gateTimeout()
	gctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	name, err := containerName(checksContainerPrefix)
	if err != nil {
		return "", "", false, err
	}
	outBuf, errBuf := cappedBuffer{limit: maxContainerOutput}, cappedBuffer{limit: maxContainerOutput}
	cmd := hardenedRunCommand(gctx, build(name))
	cmd.Stdout, cmd.Stderr = &outBuf, &errBuf
	runErr := cmd.Run()

	stdout, stderr = outBuf.String(), errBuf.String()
	var exitErr *exec.ExitError
	switch {
	case gctx.Err() != nil:
		return stdout, stderr + fmt.Sprintf("\n%s stopped after %s: %v\n", gate, timeout, gctx.Err()), true, nil
	case runErr == nil:
		return stdout, stderr, false, nil
	case errors.As(runErr, &exitErr) && dockerCannotRun(exitErr.ExitCode()):
		return "", "", false, fmt.Errorf("docker run %s: exit %d: %s", gate, exitErr.ExitCode(), truncate(stderr, logErrorLimit))
	case errors.As(runErr, &exitErr):
		return stdout, stderr, true, nil
	default:
		return "", "", false, fmt.Errorf("docker run %s: %w", gate, runErr)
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
			"GOFLAGS=-mod=readonly -buildvcs=false",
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
	workDir := path.Join(containerWorkDir, strings.TrimPrefix(g.Dir, "./"))
	return hardenedRun{
		Name:    name,
		Network: "none",
		Mounts:  mounts,
		Workdir: workDir,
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

// killContainer stops a gate's container, on a context of its own since the
// gate's has already ended.
func killContainer(ctx context.Context, name string) error {
	kctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), containerKillTimeout)
	defer cancel()
	cmd := exec.CommandContext(kctx, "docker", "kill", name)
	cmd.Env = filterEnv(os.Environ(), dockerEnvNames)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("docker kill %s: %w: %s", name, err, strings.TrimSpace(string(out)))
	}
	return nil
}
