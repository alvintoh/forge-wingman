package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"strings"
	"time"
)

// goFetchProxy is the only module source a fetch reads. It has no "direct"
// fallback, which would run git against a server go.mod chooses.
const goFetchProxy = "https://proxy.golang.org"

// errFetchTimeout reports a package fetch stopped at its deadline.
var errFetchTimeout = errors.New("the package fetch did not finish")

// fetchGoModules fills ModCache with dir's dependencies, in a container. A
// fetch that runs and fails is not an error: the gates then fail on the same
// missing module, with output the next round can act on.
func (c ContainerChecks) fetchGoModules(ctx context.Context, dir string) error {
	return c.fetch(ctx, "go mod download", c.ModCache, func(name string) hardenedRun {
		return c.goFetchRun(name, dir)
	})
}

// fetchBunPackages installs the packages of the project in root's gateDir, in a
// container, and fills BunCache with them. A fetch that runs and fails is not
// an error, for the same reason fetchGoModules ignores one.
func (c ContainerChecks) fetchBunPackages(ctx context.Context, root, gateDir string) error {
	return c.fetch(ctx, "bun install", c.BunCache, func(name string) hardenedRun {
		return c.bunFetchRun(name, root, gateDir)
	})
}

// fetch runs one package fetch to completion, creating the host cache it fills
// first. A fetch stopped at its deadline is errFetchTimeout.
func (c ContainerChecks) fetch(ctx context.Context, label, cache string, build func(name string) hardenedRun) error {
	if err := os.MkdirAll(cache, 0o700); err != nil {
		return err
	}
	timeout := boundedTimeout(ctx, c.gateTimeout())
	fctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	_, _, _, err := c.runContainer(fctx, label, build)
	if fctx.Err() != nil {
		return fmt.Errorf("%s: stopped after %s: %w", label, timeout.Round(time.Second), errFetchTimeout)
	}
	return err
}

// goFetchRun is the hardened container that downloads Go modules. It has the
// network, so it mounts only the worktree, read-only, and the module cache.
// GOTOOLCHAIN=local keeps go.mod from choosing a toolchain to download and run.
func (c ContainerChecks) goFetchRun(name, dir string) hardenedRun {
	return hardenedRun{
		Name: name,
		Mounts: []string{
			bindMount(dir, containerWorkDir, true),
			bindMount(c.ModCache, containerModCache, false),
		},
		Workdir: containerWorkDir,
		Env: []string{
			"TMPDIR=/tmp",
			"HOME=/tmp",
			"GOMODCACHE=" + containerModCache,
			"GOPROXY=" + goFetchProxy,
			"GOFLAGS=",
			"GOTOOLCHAIN=local",
		},
		Image: c.Image,
		Argv:  []string{"go", "mod", "download"},
	}
}

// bunFetchRun is the hardened container that installs bun packages. The branch's
// bunfig.toml can name code for bun to run even with --ignore-scripts, and the
// container has the network, so its mounts are all that code can reach. The
// worktree is mounted whole, not gateDir alone, because a workspace's lockfile
// sits above its members.
func (c ContainerChecks) bunFetchRun(name, root, gateDir string) hardenedRun {
	return hardenedRun{
		Name: name,
		Mounts: []string{
			bindMount(root, containerWorkDir, false),
			bindMount(c.Bun, containerBun, true),
			bindMount(c.BunCache, containerBunCache, false),
		},
		Workdir: path.Join(containerWorkDir, gateDir),
		Env:     []string{"TMPDIR=/tmp", "HOME=/tmp"},
		Image:   c.Image,
		Argv:    []string{containerBun, "install", "--frozen-lockfile", "--ignore-scripts", "--cache-dir", containerBunCache},
	}
}

// gateRunsBun reports whether g's argv runs bun itself or names it inside a
// command argument (npx bun, sh -c "bun test").
func gateRunsBun(g CheckGate) bool {
	for _, a := range g.Argv {
		for _, field := range strings.Fields(a) {
			if path.Base(field) == "bun" {
				return true
			}
		}
	}
	return false
}
