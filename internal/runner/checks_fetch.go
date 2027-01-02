package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// goFetchProxy is the only module source a fetch reads. It has no "direct"
// fallback, which would run git against a server go.mod chooses.
const goFetchProxy = "https://proxy.golang.org"

// fetchNoteLimit bounds how much of a failed fetch's output is added ahead of a
// gate's own; the hosts it was refused are named in full.
const fetchNoteLimit = 1000

// The hosts each fetch may reach, apart from the agents' own list. They narrow
// where a branch's files can send data and do not close it: each host sees the
// names asked for, and the module proxy contacts the host a module path names.
// That proxy answers for a large zip with a redirect to storage.googleapis.com.
var (
	goFetchHosts  = []string{"proxy.golang.org", "storage.googleapis.com", "sum.golang.org"}
	bunFetchHosts = []string{"registry.npmjs.org"}
)

// errFetchTimeout reports a package fetch stopped at its deadline.
var errFetchTimeout = errors.New("the package fetch did not finish")

// packageFetch is one fetch: the name it is reported under, the host cache it
// fills, the hosts it may reach, and its container on an egress proxy's network.
type packageFetch struct {
	label string
	cache string
	hosts []string
	build func(name, network, proxyURL string) hardenedRun
}

// fetchGoModules fills ModCache with dir's dependencies, in a container. A
// fetch that runs and fails is not an error: the gates then fail on the same
// missing module, and note says why for that gate's output. A directory with no
// go.mod or go.work fetches nothing.
func (c ContainerChecks) fetchGoModules(ctx context.Context, dir string) (note string, err error) {
	if !slices.ContainsFunc([]string{"go.mod", "go.work"}, func(name string) bool {
		_, err := os.Lstat(filepath.Join(dir, name))
		return err == nil
	}) {
		return "", nil
	}
	return c.fetch(ctx, packageFetch{label: "go mod download", cache: c.ModCache, hosts: goFetchHosts,
		build: func(name, network, proxyURL string) hardenedRun { return c.goFetchRun(name, network, proxyURL, dir) }})
}

// fetchBunPackages installs the packages of the project in root's gateDir, in a
// container, and fills BunCache with them. A fetch that runs and fails is
// reported as fetchGoModules reports one.
func (c ContainerChecks) fetchBunPackages(ctx context.Context, root, gateDir string) (note string, err error) {
	return c.fetch(ctx, packageFetch{label: "bun install", cache: c.BunCache, hosts: bunFetchHosts,
		build: func(name, network, proxyURL string) hardenedRun {
			return c.bunFetchRun(name, network, proxyURL, root, gateDir)
		}})
}

// fetch runs f to completion on an internal network of its own, whose only way
// out is an egress proxy to f's hosts, and removes both however it ends. A
// fetch stopped at its deadline is errFetchTimeout; a proxy that does not start
// is any other error.
func (c ContainerChecks) fetch(ctx context.Context, f packageFetch) (note string, err error) {
	if err := os.MkdirAll(f.cache, 0o700); err != nil {
		return "", err
	}
	timeout := boundedTimeout(ctx, c.gateTimeout())
	fctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	timedOut := func() error {
		err := fmt.Errorf("%s: stopped after %s: %w", f.label, timeout.Round(time.Second), errFetchTimeout)
		if cause := context.Cause(ctx); cause != nil {
			return fmt.Errorf("%w: %w", err, cause)
		}
		return err
	}

	logs := c.EgressLogs
	if logs == nil {
		logs = io.Discard
	}
	var proxyLog bytes.Buffer
	network, proxyURL, teardown, err := startEgressProxy(fctx, c.Image, c.ProxyBin, f.hosts, io.MultiWriter(&proxyLog, logs))
	if err != nil {
		if ctx.Err() != nil {
			return "", timedOut()
		}
		return "", fmt.Errorf("%s: %w", f.label, err)
	}
	stdout, stderr, failed, err := c.runContainer(fctx, f.label, func(name string) hardenedRun {
		return f.build(name, network, proxyURL)
	})
	expired := fctx.Err() != nil // before the teardown, which takes time of its own
	if terr := teardown(ctx); terr != nil {
		slog.New(slog.NewJSONHandler(logs, nil)).Warn("fetchEgressStopFailed", "fetch", f.label, "err", terr.Error())
	}
	switch {
	case expired:
		return "", timedOut()
	case err != nil || !failed:
		return "", err
	}
	refused := ""
	if hosts := refusedHosts(proxyLog.Bytes()); len(hosts) > 0 {
		refused = fmt.Sprintf("refused %s: a fetch reaches only %s\n", strings.Join(hosts, ", "), strings.Join(f.hosts, ", "))
	}
	return fmt.Sprintf("%s failed before this gate:\n%s\n", f.label, refused+truncateTail(strings.TrimSpace(stdout+stderr), fetchNoteLimit)), nil
}

// refusedHosts is the hosts a relayed proxy log's summary says it refused.
func refusedHosts(proxyLog []byte) []string {
	var hosts []string
	for line := range bytes.Lines(proxyLog) {
		var event struct {
			Msg   string   `json:"msg"`
			Hosts []string `json:"firstRefusedHosts"`
		}
		if json.Unmarshal(line, &event) == nil && event.Msg == egressSummaryEvent {
			hosts = event.Hosts
		}
	}
	return hosts
}

// goFetchRun is the hardened container that downloads Go modules. It can send
// data out, so it mounts only the worktree, read-only, and the module cache.
// GOTOOLCHAIN=local keeps go.mod from choosing a toolchain to download and run.
func (c ContainerChecks) goFetchRun(name, network, proxyURL, dir string) hardenedRun {
	return hardenedRun{
		Name:    name,
		Network: network,
		Mounts: []string{
			bindMount(dir, containerWorkDir, true),
			bindMount(c.ModCache, containerModCache, false),
		},
		Workdir: containerWorkDir,
		Env: append([]string{
			"TMPDIR=/tmp",
			"HOME=/tmp",
			"GOMODCACHE=" + containerModCache,
			"GOPROXY=" + goFetchProxy,
			"GOFLAGS=",
			"GOTOOLCHAIN=local",
		}, proxyEnv(proxyURL)...),
		Image: c.Image,
		Argv:  []string{"go", "mod", "download"},
	}
}

// bunFetchRun is the hardened container that installs bun packages. The empty
// --config keeps bun from the branch's bunfig.toml, which can name code to run
// even with --ignore-scripts and another registry. The container can send data
// out, so its mounts are all that anything in it can read. The worktree is
// mounted whole, not gateDir alone, because a workspace's lockfile sits above
// its members.
func (c ContainerChecks) bunFetchRun(name, network, proxyURL, root, gateDir string) hardenedRun {
	return hardenedRun{
		Name:    name,
		Network: network,
		Mounts: []string{
			bindMount(root, containerWorkDir, false),
			bindMount(c.Bun, containerBun, true),
			bindMount(c.BunCache, containerBunCache, false),
		},
		Workdir: path.Join(containerWorkDir, gateDir),
		Env:     append([]string{"TMPDIR=/tmp", "HOME=/tmp"}, proxyEnv(proxyURL)...),
		Image:   c.Image,
		Argv: []string{containerBun, "install", "--config=/dev/null", "--frozen-lockfile", "--ignore-scripts",
			"--cache-dir", containerBunCache},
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
