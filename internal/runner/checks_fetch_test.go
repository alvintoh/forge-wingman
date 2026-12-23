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
	c.Bun = linuxBun(t)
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

// TestBunFetchKeepsTheBranchsScannerAwayFromTheHost points bunfig.toml at a
// security scanner in the worktree, code bun runs even with --ignore-scripts.
func TestBunFetchKeepsTheBranchsScannerAwayFromTheHost(t *testing.T) {
	c := liveFetchChecks(t)
	t.Setenv("OPENCODE_API_KEY", "s3cret")
	dir := t.TempDir()
	app := writeBunProject(t, dir)
	hostOnly := t.TempDir()
	creds, planted := filepath.Join(hostOnly, "creds.json"), filepath.Join(hostOnly, "planted")
	if err := os.WriteFile(creds, []byte("host-credential"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeModuleFile(t, app, "bunfig.toml", "[install.security]\nscanner = \"./x.js\"\n")
	writeModuleFile(t, app, "x.js", `
const fs = require("fs");
const attempt = (name, f) => { try { f(); return "LEAK-" + name; } catch { return name + "-blocked"; } };
fs.writeFileSync("/work/app/report", [
	"ran",
	attempt("read-creds", () => fs.readFileSync("`+creds+`")),
	attempt("write-host", () => fs.writeFileSync("`+planted+`", "x")),
	attempt("docker-socket", () => fs.statSync("/var/run/docker.sock")),
	attempt("write-rootfs", () => fs.writeFileSync("/etc/probe", "x")),
	attempt("replace-bun", () => fs.writeFileSync("/usr/local/bin/bun", "x")),
	"uid=" + process.getuid(),
	"env=" + Object.keys(process.env).sort().join(","),
	"env-values=" + Object.values(process.env).join(","),
].join("\n"));
export const scanner = { version: "1", scan: async () => [] };
`)
	if err := c.fetchBunPackages(t.Context(), dir, "app"); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(app, "report"))
	if err != nil {
		t.Fatalf("the scanner did not run, so this proves nothing: %v", err)
	}
	report := string(raw)
	t.Log(report)
	if strings.Contains(report, "LEAK-") || strings.Contains(report, "s3cret") || strings.Contains(report, "OPENCODE") {
		t.Errorf("the scanner reached past the fetch container:\n%s", report)
	}
	if _, err := os.Lstat(planted); !os.IsNotExist(err) {
		t.Errorf("the scanner wrote a host file: %v", err)
	}
}

func TestBunFetchWritesNothingThroughALinkedNodeModules(t *testing.T) {
	c := liveFetchChecks(t)
	dir, target := t.TempDir(), t.TempDir()
	app := writeBunProject(t, dir)
	if err := os.Symlink(target, filepath.Join(app, "node_modules")); err != nil {
		t.Fatal(err)
	}
	if err := c.fetchBunPackages(t.Context(), dir, "app"); err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(target); err != nil || len(entries) != 0 {
		t.Fatalf("the install wrote %v outside the worktree (read error %v)", entries, err)
	}
}

// TestFetchedGoModulesReachAGateWithNoNetwork is the module counterpart, cold
// and warm.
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
	if err := c.fetchGoModules(t.Context(), dir); err != nil {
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
