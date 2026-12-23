package runner

import (
	"context"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// bunImage holds the bun version the workflows install, as a Linux binary for a
// host whose own bun cannot run in the checks image.
const bunImage = "oven/bun:1.4.2@sha256:9114c058aeae42162ee16dd5084b95fe9473970bb6bcb5b232ab1630f0546895"

// liveFetchChecks is ContainerChecks over the pinned image with a bun that runs
// in it and with caches nothing has created yet.
func liveFetchChecks(t *testing.T) ContainerChecks {
	t.Helper()
	skipWithoutDocker(t)
	c := testContainerChecks(t)
	c.Bun, c.ProxyBin = linuxBun(t), linuxRunner(t)
	c.EgressLogs = t.Output()
	base := t.TempDir()
	c.ModCache, c.BunCache = filepath.Join(base, "mod"), filepath.Join(base, "bun")
	// Go writes its module cache read-only, which t.TempDir cannot remove.
	t.Cleanup(func() {
		_ = filepath.WalkDir(base, func(p string, d fs.DirEntry, err error) error {
			if err == nil && d.IsDir() {
				_ = os.Chmod(p, 0o700)
			}
			return nil
		})
	})
	return c
}

// linuxRunner builds the runner as the workflows do, static, for the docker host.
func linuxRunner(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "runner")
	cmd := exec.Command("go", "build", "-o", bin, "../../cmd/runner")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("building the runner: %v: %s", err, out)
	}
	return bin
}

func linuxBun(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "linux" {
		if p, err := exec.LookPath("bun"); err == nil {
			if p, err = filepath.EvalSymlinks(p); err == nil {
				return p
			}
		}
	}
	out, err := exec.Command("docker", "create", bunImage).Output()
	if err != nil {
		t.Skipf("no bun that runs in the checks image: %v", err)
	}
	id := strings.TrimSpace(string(out))
	t.Cleanup(func() { _ = exec.Command("docker", "rm", id).Run() })
	bun := filepath.Join(t.TempDir(), "bun")
	if out, err := exec.Command("docker", "cp", id+":/usr/local/bin/bun", bun).CombinedOutput(); err != nil {
		t.Fatalf("docker cp: %v: %s", err, out)
	}
	return bun
}

// writeBunProject makes dir/app a project with one small locked dependency.
func writeBunProject(t *testing.T, dir string) string {
	t.Helper()
	app := filepath.Join(dir, "app")
	if err := os.Mkdir(app, 0o700); err != nil {
		t.Fatal(err)
	}
	writeModuleFile(t, app, "package.json", `{"name":"x","dependencies":{"ms":"2.1.3"}}`)
	writeModuleFile(t, app, "bun.lock", `{
  "lockfileVersion": 2,
  "configVersion": 1,
  "workspaces": {"": {"name": "x", "dependencies": {"ms": "2.1.3"}}},
  "packages": {
    "ms": ["ms@2.1.3", "", {}, "sha512-6FlzubTLZG3J2a/NVCAleEhjzq5oxgHyaCU9yYXvcLsvoVaHJq/s5xXI6/XXP6tz7R9xAOtHnSO/tXtF3WRTlA=="],
  }
}
`)
	return app
}

func gateConfig(ctx context.Context, argv ...string) context.Context {
	return withChecksConfig(ctx, &ChecksConfig{Gates: []CheckGate{{Name: "gate", Argv: argv, Dir: "app"}}})
}

// TestFetchedBunPackagesReachAGateWithNoNetwork runs the fetch cold, then warm,
// then removes the install so the gate's own one resolves from the cache alone.
func TestFetchedBunPackagesReachAGateWithNoNetwork(t *testing.T) {
	c := liveFetchChecks(t)
	dir := t.TempDir()
	writeBunProject(t, dir)
	use := `bun -e 'console.log(require("ms")("1s")); process.exit(require("ms")("1s") === 1000 ? 0 : 1)'`
	for _, run := range []string{"cold", "warm"} {
		if gate, output, err := c.Run(gateConfig(t.Context(), "sh", "-c", use), dir, nil); err != nil || gate != "" {
			t.Fatalf("%s: Run = %q, %q, %v, want the gate to use the fetched package", run, gate, output, err)
		}
	}
	offline := "rm -rf node_modules && bun install --frozen-lockfile --ignore-scripts --cache-dir " + containerBunCache + " && " + use
	if gate, output, err := c.Run(gateConfig(t.Context(), "sh", "-c", offline), dir, nil); err != nil || gate != "" {
		t.Fatalf("offline: Run = %q, %q, %v, want an install from the cache alone", gate, output, err)
	}
}

// TestBunFetchIgnoresTheBranchsBunfig gives bunfig.toml a security scanner,
// code bun runs even with --ignore-scripts, and another registry.
func TestBunFetchIgnoresTheBranchsBunfig(t *testing.T) {
	c := liveFetchChecks(t)
	dir := t.TempDir()
	app := writeBunProject(t, dir)
	writeModuleFile(t, app, "bunfig.toml", "[install]\nregistry = \"https://example.com/\"\n[install.security]\nscanner = \"./x.js\"\n")
	writeModuleFile(t, app, "x.js", `require("fs").writeFileSync("/work/app/ran", "1"); export const scanner = { version: "1", scan: async () => [] };`)
	if note, err := c.fetchBunPackages(t.Context(), dir, "app"); err != nil || note != "" {
		t.Fatalf("fetch = %q, %v, want a clean install", note, err)
	}
	if _, err := os.Stat(filepath.Join(app, "node_modules", "ms")); err != nil {
		t.Errorf("the package was not installed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(app, "ran")); !os.IsNotExist(err) {
		t.Errorf("the branch's scanner ran: %v", err)
	}
}

// TestCodeInAFetchContainerReachesNothingElse runs a script where each fetch's
// own command would run, as a branch that found a way to run code in one would.
func TestCodeInAFetchContainerReachesNothingElse(t *testing.T) {
	c := liveFetchChecks(t)
	t.Setenv("OPENCODE_API_KEY", "s3cret")
	hostOnly := t.TempDir()
	creds, planted := filepath.Join(hostOnly, "creds.json"), filepath.Join(hostOnly, "planted")
	if err := os.WriteFile(creds, []byte("host-credential"), 0o600); err != nil {
		t.Fatal(err)
	}
	probe := `
reach() { name=$1; shift; if curl -sS -m 10 -o /dev/null "$@" 2>/dev/null; then echo "reached-$name"; else echo "blocked-$name"; fi; }
reach allowed "$1"
reach unlisted-by-proxy https://example.com/
reach unlisted-direct --noproxy '*' https://example.com/
reach address-direct --noproxy '*' https://1.1.1.1/
reach model-api https://opencode.ai/
reach metadata-by-proxy http://169.254.169.254/latest/meta-data/ --fail
reach metadata-tunnel https://169.254.169.254/
reach metadata-direct --noproxy '*' http://169.254.169.254/latest/meta-data/
try() { name=$1; shift; if "$@" >/dev/null 2>&1; then echo "reached-$name"; else echo "blocked-$name"; fi; }
try dns getent hosts example.com
try creds cat "` + creds + `"
try host-write sh -c 'echo x > "` + planted + `"'
try docker-socket test -e /var/run/docker.sock
try rootfs sh -c 'echo x > /etc/probe'
env | cut -d= -f1 | sort | tr '\n' ' '
`
	dir := t.TempDir()
	writeBunProject(t, dir)
	for _, f := range []struct {
		packageFetch
		allowed string
	}{
		{packageFetch{label: "go", cache: c.ModCache, hosts: goFetchHosts, build: func(name, network, proxyURL string) hardenedRun {
			return c.goFetchRun(name, network, proxyURL, dir)
		}}, "https://proxy.golang.org/"},
		{packageFetch{label: "bun", cache: c.BunCache, hosts: bunFetchHosts, build: func(name, network, proxyURL string) hardenedRun {
			return c.bunFetchRun(name, network, proxyURL, dir, "app")
		}}, "https://registry.npmjs.org/"},
	} {
		t.Run(f.label, func(t *testing.T) {
			// The probe exits non-zero so its output comes back as the fetch's note.
			build, used := f.build, []string(nil)
			f.build = func(name, network, proxyURL string) hardenedRun {
				used = []string{network, strings.TrimSuffix(strings.TrimPrefix(proxyURL, "http://"), ":"+egressProxyPort)}
				r := build(name, network, proxyURL)
				r.Argv = []string{"sh", "-c", probe + "exit 1", "sh", f.allowed}
				return r
			}
			note, err := c.fetch(t.Context(), f.packageFetch)
			if err != nil {
				t.Fatal(err)
			}
			t.Log(note)
			if !strings.Contains(note, "reached-allowed") {
				t.Error("the package host was not reached, so the rest proves nothing")
			}
			if n := strings.Count(note, "reached-"); n != 1 {
				t.Errorf("%d things reached, want the package host alone", n)
			}
			if n := strings.Count(note, "blocked-"); n != 12 {
				t.Errorf("%d attempts blocked, want 12", n)
			}
			if !strings.Contains(note, "refused ") || !strings.Contains(note, "example.com") {
				t.Error("the note does not name the refused host")
			}
			if strings.Contains(note, "s3cret") || strings.Contains(note, "OPENCODE") {
				t.Error("the container holds the model key")
			}
			if _, err := os.Lstat(planted); !os.IsNotExist(err) {
				t.Errorf("a host file was written: %v", err)
			}
			for _, name := range used {
				if out, err := dockerOutput(context.Background(), "inspect", name); err == nil {
					t.Errorf("%s is still there: %s", name, out)
				}
			}
		})
	}
}

// TestARedirectedRegistryFailsItsGateNamingTheFetch points .npmrc at a host the
// fetch may not reach.
func TestARedirectedRegistryFailsItsGateNamingTheFetch(t *testing.T) {
	c := liveFetchChecks(t)
	dir := t.TempDir()
	app := writeBunProject(t, dir)
	writeModuleFile(t, app, ".npmrc", "registry=https://example.com/\n")
	gate, output, err := c.Run(gateConfig(t.Context(), "bun", "-e", `require("ms")`), dir, nil)
	if err != nil || gate != "gate" {
		t.Fatalf("Run = %q, %q, %v, want the gate failing", gate, output, err)
	}
	for _, want := range []string{"bun install failed before this gate", "refused example.com", "registry.npmjs.org"} {
		if !strings.Contains(output, want) {
			t.Errorf("output lacks %q:\n%s", want, output)
		}
	}
}

func TestBunFetchWritesNothingThroughALinkedNodeModules(t *testing.T) {
	c := liveFetchChecks(t)
	dir, target := t.TempDir(), t.TempDir()
	app := writeBunProject(t, dir)
	if err := os.Symlink(target, filepath.Join(app, "node_modules")); err != nil {
		t.Fatal(err)
	}
	if _, err := c.fetchBunPackages(t.Context(), dir, "app"); err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(target); err != nil || len(entries) != 0 {
		t.Fatalf("the install wrote %v outside the worktree (read error %v)", entries, err)
	}
}

// TestFetchedGoModulesReachAGateWithNoNetwork is the module counterpart, cold
// and warm, then cold for the default and the repair gates.
func TestFetchedGoModulesReachAGateWithNoNetwork(t *testing.T) {
	c := liveFetchChecks(t)
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "app"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeModuleFile(t, dir, "go.mod", "module example.com/x\n\ngo 1.22\n\nrequire github.com/pkg/errors v0.9.1\n")
	writeModuleFile(t, dir, "go.sum", "github.com/pkg/errors v0.9.1 h1:FEBLx1zS214owpjy7qsBeixbURkuhQAwrK5UwLGTwt4=\n"+
		"github.com/pkg/errors v0.9.1/go.mod h1:bwawxfHBFNV+L2hUp1rHADufV3IMtnDRdf1r5NINEl0=\n")
	writeModuleFile(t, dir, "x.go", "package x\n\nimport _ \"github.com/pkg/errors\"\n")
	for _, run := range []string{"cold", "warm"} {
		if gate, output, err := c.Run(gateConfig(t.Context(), "sh", "-c", "cd .. && go build ./..."), dir, nil); err != nil || gate != "" {
			t.Fatalf("%s: Run = %q, %q, %v, want a build from the fetched module", run, gate, output, err)
		}
	}
	for name, run := range map[string]func(ContainerChecks) (string, string, error){
		"default":       func(c ContainerChecks) (string, string, error) { return c.Run(t.Context(), dir, nil) },
		"rebase repair": func(c ContainerChecks) (string, string, error) { return c.RunRepairGates(t.Context(), dir) },
	} {
		cold := c
		cold.ModCache = filepath.Join(filepath.Dir(c.ModCache), name)
		if gate, output, err := run(cold); err != nil || gate != "" {
			t.Errorf("%s gates = %q, %q, %v, want a pass from the fetched module", name, gate, output, err)
		}
	}
}

// TestGoFetchNeitherSwitchesToolchainNorWritesOutsideItsCache gives go.mod a
// newer toolchain to download and links go.sum to a host path go would create.
func TestGoFetchNeitherSwitchesToolchainNorWritesOutsideItsCache(t *testing.T) {
	c := liveFetchChecks(t)
	dir, hostOnly := t.TempDir(), t.TempDir()
	planted := filepath.Join(hostOnly, "planted")
	writeModuleFile(t, dir, "go.mod", "module example.com/x\n\ngo 1.16\n\ntoolchain go1.27.2\n\nrequire github.com/pkg/errors v0.9.1\n")
	if err := os.Symlink(planted, filepath.Join(dir, "go.sum")); err != nil {
		t.Fatal(err)
	}
	if _, err := c.fetchGoModules(t.Context(), dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(c.ModCache, "cache", "download", "github.com", "pkg", "errors")); err != nil {
		t.Fatalf("the fetch did not run, so this proves nothing: %v", err)
	}
	if found, err := filepath.Glob(filepath.Join(c.ModCache, "golang.org", "toolchain*")); err != nil || len(found) != 0 {
		t.Errorf("the fetch downloaded a toolchain: %v (%v)", found, err)
	}
	if _, err := os.Lstat(planted); !os.IsNotExist(err) {
		t.Errorf("the fetch wrote through go.sum's link: %v", err)
	}
}

// TestConfiguredGateRunsInARepositoryWithNothingToFetch starts from caches that
// do not exist, in a repository with no go.mod and no package.
func TestConfiguredGateRunsInARepositoryWithNothingToFetch(t *testing.T) {
	c := liveFetchChecks(t)
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "app"), 0o700); err != nil {
		t.Fatal(err)
	}
	if gate, output, err := c.Run(gateConfig(t.Context(), "true"), dir, nil); err != nil || gate != "" {
		t.Fatalf("Run = %q, %q, %v, want a pass", gate, output, err)
	}
	gate, output, err := c.Run(gateConfig(t.Context(), "no-such-command"), dir, nil)
	if err != nil || gate != "gate" || !strings.Contains(output, "no-such-command") {
		t.Fatalf("Run = %q, %q, %v, want the missing command to fail its gate", gate, output, err)
	}
}
