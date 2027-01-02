package runner

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/alvintoh/forge-wingman/internal/providers"
)

// egressLeft is the proxies and networks in calls that were started or created
// and not removed after.
func egressLeft(calls [][]string) []string {
	var left []string
	drop := func(name string) { left = slices.DeleteFunc(left, func(l string) bool { return l == name }) }
	for _, args := range calls {
		switch {
		case args[0] == "network" && args[1] == "create", args[0] == "network" && args[1] == "rm":
			name := args[len(args)-1]
			if drop(name); args[1] == "create" {
				left = append(left, name)
			}
		case args[0] == "run" && slices.Contains(args, "--detach"):
			left = append(left, flagValues(args, "--name")...)
		case args[0] == "rm":
			drop(args[len(args)-1])
		}
	}
	return left
}

// everyWayToRunGates is each entry point whose gates follow a package fetch.
func everyWayToRunGates() map[string]func(ctx context.Context, c ContainerChecks, dir string) (string, string, error) {
	return map[string]func(ctx context.Context, c ContainerChecks, dir string) (string, string, error){
		"default": func(ctx context.Context, c ContainerChecks, dir string) (string, string, error) {
			return c.Run(ctx, dir, webTouched)
		},
		"configured": func(ctx context.Context, c ContainerChecks, dir string) (string, string, error) {
			cfg := &ChecksConfig{Gates: []CheckGate{{Name: "go", Argv: []string{"go", "test", "./..."}, Dir: "."}, {Name: "web", Argv: []string{"bun", "run", "check"}, Dir: webDir}}}
			return c.Run(withChecksConfig(ctx, cfg), dir, nil)
		},
		"rebase repair": func(ctx context.Context, c ContainerChecks, dir string) (string, string, error) {
			return c.RunRepairGates(ctx, dir)
		},
	}
}

// TestEveryFetchReachesOnlyItsPackageHostsAndLeavesNothing reads every docker
// call each entry point makes: no container but the proxy itself is on docker's
// default network, and each proxy allows its own fetch's hosts alone.
func TestEveryFetchReachesOnlyItsPackageHostsAndLeavesNothing(t *testing.T) {
	const goHosts, bunHosts = "proxy.golang.org,storage.googleapis.com,sum.golang.org", "registry.npmjs.org"
	want := map[string][]string{"default": {goHosts, bunHosts}, "configured": {goHosts, bunHosts}, "rebase repair": {goHosts}}
	for name, run := range everyWayToRunGates() {
		t.Run(name, func(t *testing.T) {
			logFile := fakeDocker(t)
			if gate, output, err := run(t.Context(), testContainerChecks(t), initWebModule(t)); err != nil || gate != "" {
				t.Fatalf("gates = %q, %q, %v, want a clean pass", gate, output, err)
			}
			calls := dockerCalls(t, logFile)
			var allowed []string
			for _, args := range calls {
				switch {
				case args[0] == "network" && args[1] == "create" && !slices.Contains(args, "--internal"):
					t.Errorf("docker %v creates a network with a way out", args)
				case args[0] != "run", isGate(args), isFetch(args):
				case slices.Contains(args, "--detach"):
					allowed = append(allowed, flagValues(args, "-allow")...)
				default:
					t.Errorf("docker %v is on docker's default network", args)
				}
			}
			if !slices.Equal(allowed, want[name]) {
				t.Errorf("proxies allow %v, want %v", allowed, want[name])
			}
			if left := egressLeft(calls); len(left) != 0 {
				t.Errorf("left %v behind", left)
			}
		})
	}
}

func TestFetchHostsHoldNoModelAPI(t *testing.T) {
	models, err := EgressHosts(providers.RunModels())
	if err != nil {
		t.Fatal(err)
	}
	for _, host := range slices.Concat(goFetchHosts, bunFetchHosts) {
		if slices.Contains(models, host) {
			t.Errorf("a fetch may reach %s, a model API host", host)
		}
	}
}

func TestAProxyThatDoesNotStartIsAnErrorNotAFailedGate(t *testing.T) {
	for name, run := range everyWayToRunGates() {
		t.Run(name, func(t *testing.T) {
			logFile := fakeDocker(t)
			t.Setenv("DOCKER_FAKE_FAIL", "--detach")
			gate, _, err := run(t.Context(), testContainerChecks(t), initWebModule(t))
			if err == nil || gate != "" {
				t.Fatalf("gates = %q, %v, want an error naming no gate", gate, err)
			}
			calls := dockerCalls(t, logFile)
			if left := egressLeft(calls); len(left) != 0 {
				t.Errorf("left %v behind", left)
			}
			if got := packageCalls(t, logFile); len(got) != 0 {
				t.Errorf("containers ran %v with no proxy", got)
			}
		})
	}
}

// TestAFetchRemovesItsProxyAndNetworkHoweverItEnds hangs or fails the fetch
// itself, and cancels the run under it.
func TestAFetchRemovesItsProxyAndNetworkHoweverItEnds(t *testing.T) {
	for name, tt := range map[string]struct {
		env     string
		timeout time.Duration
		cancel  bool
	}{
		"failure":      {env: "DOCKER_FAKE_FAIL"},
		"timeout":      {env: "DOCKER_FAKE_HANG", timeout: time.Second},
		"cancellation": {env: "DOCKER_FAKE_HANG", cancel: true},
	} {
		t.Run(name, func(t *testing.T) {
			logFile := fakeDocker(t)
			t.Setenv(tt.env, "download")
			c := testContainerChecks(t)
			c.GateTimeout = tt.timeout
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tt.cancel {
				go func() {
					for ctx.Err() == nil && !strings.Contains(readIfAny(logFile), "download") {
						time.Sleep(20 * time.Millisecond)
					}
					cancel()
				}()
			}
			_, _ = c.fetchGoModules(ctx, initModule(t))
			calls := dockerCalls(t, logFile)
			if !slices.ContainsFunc(calls, isFetch) {
				t.Fatal("the fetch never ran")
			}
			if left := egressLeft(calls); len(left) != 0 {
				t.Errorf("left %v behind", left)
			}
		})
	}
}

// TestAFailedFetchIsNamedAheadOfItsGatesOutput has the proxy refuse a host and
// the fetch fail; a gate that passes without the package still passes.
func TestAFailedFetchIsNamedAheadOfItsGatesOutput(t *testing.T) {
	const refusal = `{"msg":"egressSummary","refused":1,"firstRefusedHosts":["evil.example.com"]}`
	for name, tt := range map[string]struct{ entry, fail, gate, want string }{
		"default go":     {"default", "./...", checkVet, "go mod download failed before this gate:\nrefused evil.example.com: a fetch reaches only proxy.golang.org"},
		"default web":    {"default", "--frozen-lockfile", checkWebInstall, "bun install failed before this gate:\nrefused evil.example.com: a fetch reaches only registry.npmjs.org"},
		"configured go":  {"configured", "./...", "go", "go mod download failed before this gate:\nrefused evil.example.com"},
		"configured bun": {"configured", "check", "web", "bun install failed before this gate:\nrefused evil.example.com"},
		"rebase repair":  {"rebase repair", "./...", checkVet, "go mod download failed before this gate:\nrefused evil.example.com"},
	} {
		t.Run(name, func(t *testing.T) {
			fakeDocker(t)
			t.Setenv("DOCKER_FAKE_LOG", refusal)
			t.Setenv("DOCKER_FAKE_FAIL", tt.fail)
			t.Setenv("DOCKER_FAKE_FAIL_FETCH", "1")
			gate, output, err := everyWayToRunGates()[tt.entry](t.Context(), testContainerChecks(t), initWebModule(t))
			if err != nil || gate != tt.gate || !strings.Contains(output, tt.want) {
				t.Fatalf("gates = %q, %q, %v; want %s failing with %q", gate, output, err, tt.gate, tt.want)
			}
		})
	}
	t.Run("a long output keeps the refusal and its own end", func(t *testing.T) {
		fakeDocker(t)
		t.Setenv("DOCKER_FAKE_LOG", refusal)
		t.Setenv("DOCKER_FAKE_FAIL", "download")
		t.Setenv("DOCKER_FAKE_FLOOD", strconv.Itoa(2*fetchNoteLimit))
		t.Setenv("DOCKER_FAKE_STDERR", "the last line")
		note, err := testContainerChecks(t).fetchGoModules(t.Context(), initModule(t))
		if err != nil || !strings.Contains(note, "refused evil.example.com: ") || !strings.HasSuffix(note, "the last line\n") {
			t.Fatalf("fetch = %q, %v, want the refused host and the output's last line", note, err)
		}
	})
	t.Run("a gate that needs nothing passes", func(t *testing.T) {
		fakeDocker(t)
		t.Setenv("DOCKER_FAKE_LOG", refusal)
		t.Setenv("DOCKER_FAKE_FAIL_FETCH", "1")
		if gate, output, err := everyWayToRunGates()["configured"](t.Context(), testContainerChecks(t), initWebModule(t)); err != nil || gate != "" {
			t.Fatalf("gates = %q, %q, %v, want a pass", gate, output, err)
		}
	})
}

func TestARoundsDeadlineDuringTheProxysStartFailsTheGate(t *testing.T) {
	fakeDocker(t)
	t.Setenv("DOCKER_FAKE_HANG", "--detach")
	ctx, cancel := context.WithTimeoutCause(t.Context(), 500*time.Millisecond, errRoundLimit)
	defer cancel()
	gate, output, err := everyWayToRunGates()["configured"](ctx, testContainerChecks(t), initWebModule(t))
	if err != nil || gate != "go" || !strings.Contains(output, "go mod download: stopped after") || !strings.Contains(output, errRoundLimit.Error()) {
		t.Fatalf("gates = %q, %q, %v, want the first gate failing at the round's deadline", gate, output, err)
	}
}

func TestAFetchThatFinishedIsNotTimedOutByItsTeardown(t *testing.T) {
	fakeDocker(t)
	t.Setenv("DOCKER_FAKE_SLOW_RM", "4")
	c := testContainerChecks(t)
	c.GateTimeout = 3 * time.Second
	if note, err := c.fetchGoModules(t.Context(), initModule(t)); err != nil || note != "" {
		t.Fatalf("fetch = %q, %v, want a clean fetch", note, err)
	}
}

func TestARepositoryWithNoGoModuleFetchesNone(t *testing.T) {
	logFile := fakeDocker(t)
	cfg := &ChecksConfig{Gates: []CheckGate{{Name: "one", Argv: []string{"true"}, Dir: "."}}}
	if _, _, err := testContainerChecks(t).Run(withChecksConfig(t.Context(), cfg), t.TempDir(), nil); err != nil {
		t.Fatal(err)
	}
	if got := dockerCalls(t, logFile); len(got) != 1 {
		t.Fatalf("docker ran %v, want the gate alone", got)
	}
}
