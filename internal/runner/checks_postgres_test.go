package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// fakePostgresDocker puts a docker script first on PATH that logs each call as
// fakeDocker does and acts out one Postgres container: its run lasts until a
// kill or an rm names it, as docker's attached client does. These variables
// change what it does:
//
//	DOCKER_PG_UNREADY  every readiness probe finds no server
//	DOCKER_PG_DIES     the Postgres run prints this and exits 1 at once
//	DOCKER_PG_ABSENT   the image is not on the host
//	DOCKER_PG_PULL     what docker pull does: fail or hang
//	DOCKER_PG_STUCK    rm fails and the container stays
//	DOCKER_PS_FAIL     docker ps fails
//	DOCKER_GATE        what a gate does: fail, hang, take Postgres with it (kill),
//	                   or fail and leave it refusing connections: until the third
//	                   probe, when it exits (closing), for good (wedged), or with
//	                   docker unable to run a probe (unprobed), or unable once
//	                   and every later probe hanging (stalled)
func fakePostgresDocker(t *testing.T) (logFile string) {
	t.Helper()
	bin, state := t.TempDir(), t.TempDir()
	logFile = filepath.Join(t.TempDir(), "docker.log")
	script := `#!/bin/sh
state="` + state + `"
line=$(for a in "$@"; do printf '%s\037' "$a"; done | tr '\n' ' ')
printf '%s\n' "$line" >> "` + logFile + `"
env >> "` + logFile + `.env"
all="$*"
last=; for a in "$@"; do last="$a"; done
name=; prev=; for a in "$@"; do [ "$prev" = --name ] && name="$a"; prev="$a"; done
case "$1" in
image) [ -z "$DOCKER_PG_ABSENT" ]; exit ;;
pull)
	[ "$DOCKER_PG_PULL" = hang ] && exec sleep 30
	echo x >> "$state.pulls"
	[ "$DOCKER_PG_PULL" = fail ] && { echo "toomanyrequests"; exit 1; }
	[ "$DOCKER_PG_PULL" = third ] && [ "$(wc -l < "$state.pulls")" -lt 3 ] && { echo "503"; exit 1; }
	exit 0 ;;
kill|rm)
	[ -n "$DOCKER_PG_STUCK" ] && { echo "device busy"; exit 1; }
	/bin/rm -f "$state/$last"; exit 0 ;;
ps) [ -n "$DOCKER_PS_FAIL" ] && { echo "daemon busy"; exit 1; }
	for f in "$state"/*; do [ -e "$f" ] && case "$all" in *"$(basename "$f")"*) echo id ;; esac; done; exit 0 ;;
esac
case "$all" in
*pg_isready*)
	[ -n "$DOCKER_PG_UNREADY" ] && exit 1
	set -- "$state"/*; [ -e "$1" ] || exit 1 # the server's own run has not begun
	case "$(cat "$1")" in
	closing) echo closing1 > "$1"; exit 1 ;;
	closing1) echo closing2 > "$1"; exit 1 ;;
	closing2) /bin/rm -f "$1"; exit 1 ;;
	wedged) exit 1 ;;
	unprobed) echo "daemon busy" >&2; exit 125 ;;
	stalled) echo stalled1 > "$1"; echo "daemon busy" >&2; exit 125 ;;
	stalled1) exec sleep 30 ;;
	esac
	exit 0 ;;
*initdb*)
	[ -n "$DOCKER_PG_DIES" ] && { echo "$DOCKER_PG_DIES"; exit 1; }
	echo "written by the branch"
	: > "$state/$name"
	i=0 # bounded, so a test that dies leaves no loop behind
	while [ -e "$state/$name" ] && [ $i -lt 1200 ]; do sleep 0.05; i=$((i+1)); done
	exit 137 ;;
*gate-cmd*|*"go test"*)
	case "$DOCKER_GATE" in
	fail) echo "gate output"; exit 1 ;;
	hang) exec sleep 30 ;;
	closing|wedged|unprobed|stalled)
		for f in "$state"/*; do echo "$DOCKER_GATE" > "$f"; done
		echo "the database system is shutting down"; exit 1 ;;
	kill) /bin/rm -f "$state"/*; echo "connection refused"; exit 1 ;;
	gone) /bin/rm -f "$state"/*
		echo "docker: Error response from daemon: cannot join network namespace of a non running container" >&2
		exit 125 ;;
	esac ;;
esac
exit 0
`
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return logFile
}

// callsRunning is every docker run call whose command line holds text.
func callsRunning(calls [][]string, text string) [][]string {
	return slices.DeleteFunc(slices.Clone(calls), func(args []string) bool {
		return args[0] != "run" || !strings.Contains(strings.Join(args, " "), text)
	})
}

// postgresCtx carries a checks file of one gate per name, listing postgres.
func postgresCtx(names ...string) context.Context {
	cfg := &ChecksConfig{Services: []string{servicePostgres}}
	for _, n := range names {
		cfg.Gates = append(cfg.Gates, CheckGate{Name: n, Argv: []string{"gate-cmd", n}, Dir: "."})
	}
	return withChecksConfig(context.Background(), cfg)
}

func TestParseChecksConfigServices(t *testing.T) {
	const gates = `"gates":[{"name":"a","argv":["true"]}]`
	tests := []struct {
		name, services string
		want           []string
		wantErr        string
	}{
		{"postgres", `["postgres"]`, []string{"postgres"}, ""},
		{"none", `[]`, []string{}, ""},
		{"another service", `["redis"]`, nil, `"redis"`},
		{"postgres and another", `["postgres","redis"]`, nil, `"redis"`},
		{"another case", `["Postgres"]`, nil, `"Postgres"`},
		{"an image", `["postgres:18"]`, nil, `"postgres:18"`},
		{"twice", `["postgres","postgres"]`, nil, "twice"},
		{"a null entry", `[null]`, nil, `""`},
		{"null", `null`, nil, "must be a list"},
		{"a string", `"postgres"`, nil, "services"},
		{"an object entry", `[{"name":"postgres"}]`, nil, "services"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := ParseChecksConfig([]byte(`{` + gates + `,"services":` + tt.services + `}`))
			if tt.wantErr != "" {
				if !errors.Is(err, ErrChecksConfigInvalid) || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want checks-config-invalid naming %s", err, tt.wantErr)
				}
				return
			}
			if err != nil || !slices.Equal(cfg.Services, tt.want) {
				t.Fatalf("ParseChecksConfig = %+v, %v; want services %v", cfg, err, tt.want)
			}
		})
	}
}

func TestAnUnknownServiceStopsAPlanAndABuildBeforeTheAgent(t *testing.T) {
	for _, services := range []string{`["redis"]`, `["postgres","postgres"]`} {
		file := `{"gates":[{"name":"a","argv":["true"]}],"services":` + services + `}`
		wantStop := func(t *testing.T, err error, agent *fakeAgent) {
			t.Helper()
			var stop *StopError
			if !errors.As(err, &stop) || stop.Reason != StopChecksConfigInvalid || agent.calls != 0 {
				t.Fatalf("err = %v after %d agent calls, want checks-config-invalid after none", err, agent.calls)
			}
		}
		t.Run("build "+services, func(t *testing.T) {
			repo, agent := initRepo(t), &fakeAgent{}
			commitChecksFile(t, repo, file)
			deps, _, _ := testDeps(validObjects(), agent)
			_, err := Build(context.Background(), deps, testConfig(t, repo))
			wantStop(t, err, agent)
		})
		t.Run("plan "+services, func(t *testing.T) {
			agent := &fakeAgent{}
			deps, c := planStageDeps(t, agent)
			commitChecksFile(t, c.Repo, file)
			_, err := PlanStage(context.Background(), deps, c)
			wantStop(t, err, agent)
		})
	}
}

func TestPostgresRunsHardenedWithNoMountNetworkOrJobValue(t *testing.T) {
	logFile := fakePostgresDocker(t)
	t.Setenv("WINGMAN_TEST_SECRET", "s3cret-value")
	t.Setenv("DOCKER_TEST_SECRET", "s3cret-value")
	if gate, _, err := testContainerChecks(t).Run(postgresCtx("one"), initModule(t), nil); err != nil || gate != "" {
		t.Fatalf("Run = %q, %v, want a clean pass", gate, err)
	}
	calls := dockerCalls(t, logFile)
	servers, probes := callsRunning(calls, "initdb"), callsRunning(calls, "pg_isready")
	if len(servers) != 1 || len(probes) == 0 {
		t.Fatalf("docker ran %d Postgres servers and %d probes, want one server and a probe", len(servers), len(probes))
	}
	server, probe := servers[0], probes[0]
	name := flagValues(server, "--name")[0]
	user := strconv.Itoa(os.Getuid()) + ":" + strconv.Itoa(os.Getgid())
	for what, args := range map[string][]string{"server": server, "probe": probe} {
		image := slices.Index(args, postgresImage)
		if image < 0 {
			t.Fatalf("%s run %v does not name the pinned image", what, args)
		}
		flags := args[:image]
		for _, f := range []string{"--rm", "--init", "--read-only"} {
			if !slices.Contains(flags, f) {
				t.Errorf("%s run lacks %s", what, f)
			}
		}
		if !strings.Contains(strings.Join(flags, "\x1f"), strings.Join(hardeningFlags, "\x1f")) {
			t.Errorf("%s run %v lacks the shared hardening flags", what, flags)
		}
		for flag, want := range map[string][]string{
			"--user": {user}, "--tmpfs": {"/tmp:exec", "/var/lib/postgresql"}, "--cap-drop": {"ALL"},
		} {
			if got := flagValues(flags, flag); !slices.Equal(got, want) {
				t.Errorf("%s run %s %v, want %v", what, flag, got, want)
			}
		}
		for _, f := range []string{"--mount", "--volume", "-v", "--publish", "-p", "--publish-all", "-P", "--env", "-e", "--env-file", "--privileged"} {
			if slices.ContainsFunc(flags, func(a string) bool { return a == f || strings.HasPrefix(a, f+"=") }) {
				t.Errorf("%s run carries %s: %v", what, f, flags)
			}
		}
		if strings.Contains(strings.Join(args, " "), "s3cret-value") {
			t.Errorf("%s run carries a value from the job's environment", what)
		}
	}
	if got := flagValues(server, "--network"); !slices.Equal(got, []string{"none"}) {
		t.Errorf("Postgres --network %v, want none", got)
	}
	if got := flagValues(probe, "--network"); !slices.Equal(got, []string{"container:" + name}) {
		t.Errorf("probe --network %v, want Postgres's namespace", got)
	}
	if got := probe[len(probe)-5:]; !slices.Equal(got, []string{"pg_isready", "-h", "127.0.0.1", "-U", "postgres"}) {
		t.Errorf("the probe runs %v", got)
	}
	if script := server[len(server)-1]; !strings.HasSuffix(script, " -c listen_addresses=127.0.0.1") {
		t.Errorf("the server script %q does not listen on loopback alone", script)
	}
	env, err := os.ReadFile(logFile + ".env")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(env), "WINGMAN_TEST_SECRET") {
		t.Error("the docker client inherits a job secret")
	}
}

func TestPostgresImageIsPinned(t *testing.T) {
	if postgresImage != "postgres@sha256:5bf055c7e002b432aea71501b03b09c53097f68e4456a87529efb48637fae579" {
		t.Errorf("image = %s", postgresImage)
	}
	logFile := fakePostgresDocker(t)
	c := testContainerChecks(t)
	c.postgres.image = "postgres:18"
	if _, _, err := c.Run(postgresCtx("one"), initModule(t), nil); err == nil || !strings.Contains(err.Error(), "not pinned") {
		t.Fatalf("Run = %v, want an unpinned image refused", err)
	}
	if raw, err := os.ReadFile(logFile); err == nil && len(raw) != 0 {
		t.Fatalf("docker ran for an unpinned image: %q", raw)
	}
}

// gateFlags is the first docker call running text, without the values that are
// random per container.
func gateFlags(t *testing.T, logFile, text string) []string {
	t.Helper()
	calls := callsRunning(dockerCalls(t, logFile), text)
	if len(calls) == 0 {
		t.Fatalf("no container ran %s", text)
	}
	args := slices.Clone(calls[0])
	for i, a := range args {
		if i > 0 && args[i-1] == "--name" {
			args[i] = "NAME"
		}
		if strings.HasSuffix(a, ",dst=/cache") {
			args[i] = "CACHE"
		}
	}
	return args
}

func TestOnlyTheNetworkAndTheDatabaseURLChangeForAGate(t *testing.T) {
	c := testContainerChecks(t)
	dir := initModule(t)
	runs := map[string]struct {
		text string
		run  func(ctx context.Context) error
	}{
		"a gate": {"gate-cmd", func(ctx context.Context) error { _, _, err := c.Run(ctx, dir, nil); return err }},
		"a package's tests": {"go test", func(ctx context.Context) error {
			_, _, err := c.RunPackageTest(ctx, dir, "./x")
			return err
		}},
	}
	for name, r := range runs {
		t.Run(name, func(t *testing.T) {
			plainLog := fakePostgresDocker(t)
			cfg := &ChecksConfig{Gates: []CheckGate{{Name: "one", Argv: []string{"gate-cmd", "one"}, Dir: "."}}}
			if err := r.run(withChecksConfig(context.Background(), cfg)); err != nil {
				t.Fatal(err)
			}
			if calls := dockerCalls(t, plainLog); len(callsRunning(calls, postgresImage)) != 0 {
				t.Fatalf("docker ran %v with no service listed", calls)
			}
			plain := gateFlags(t, plainLog, r.text)

			withLog := fakePostgresDocker(t)
			if err := r.run(postgresCtx("one")); err != nil {
				t.Fatal(err)
			}
			got := gateFlags(t, withLog, r.text)
			server := flagValues(callsRunning(dockerCalls(t, withLog), "initdb")[0], "--name")[0]

			want := slices.Clone(plain)
			want[slices.Index(want, "--network")+1] = "container:" + server
			at := slices.Index(want, c.Image)
			want = slices.Insert(want, at, "--env", "TEST_DATABASE_URL=postgres://postgres@127.0.0.1:5432/postgres?sslmode=disable")
			if !slices.Equal(got, want) {
				t.Fatalf("with postgres:\n%v\nwant\n%v", got, want)
			}
		})
	}
}

func TestEachRoundAndEachPackageTestGetsItsOwnPostgres(t *testing.T) {
	logFile := fakePostgresDocker(t)
	c, dir := testContainerChecks(t), initModule(t)
	for range 2 {
		if gate, _, err := c.Run(postgresCtx("one", "two"), dir, nil); err != nil || gate != "" {
			t.Fatalf("Run = %q, %v", gate, err)
		}
		if _, _, err := c.RunPackageTest(postgresCtx("one"), dir, "./x"); err != nil {
			t.Fatal(err)
		}
	}
	calls := dockerCalls(t, logFile)
	names := map[string]bool{}
	for _, s := range callsRunning(calls, "initdb") {
		names[flagValues(s, "--name")[0]] = true
	}
	if len(names) != 4 {
		t.Fatalf("Postgres containers = %v, want one for each of two rounds and two package tests", names)
	}
	var joined []string
	for _, g := range callsRunning(calls, "gate-cmd") {
		joined = append(joined, flagValues(g, "--network")[0])
	}
	if len(joined) != 4 || joined[0] != joined[1] || joined[2] != joined[3] || joined[0] == joined[2] {
		t.Fatalf("gates joined %v, want both of a round on one Postgres and each round on its own", joined)
	}
}

func TestPostgresFailuresStopTheRoundAndNeverNameAGate(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]string
		opts postgresOptions
		want []string
	}{
		{"never ready", map[string]string{"DOCKER_PG_UNREADY": "1"}, postgresOptions{readyTimeout: 300 * time.Millisecond}, []string{"accepted no connection within 300ms"}},
		{"exits at start", map[string]string{"DOCKER_PG_UNREADY": "1", "DOCKER_PG_DIES": "initdb: error: no space"}, postgresOptions{}, []string{"exited before", "exit status 1", "no space"}},
		{"pull fails", map[string]string{"DOCKER_PG_ABSENT": "1", "DOCKER_PG_PULL": "fail"}, postgresOptions{pullPause: time.Millisecond}, []string{"image", "toomanyrequests"}},
		{"pull hangs", map[string]string{"DOCKER_PG_ABSENT": "1", "DOCKER_PG_PULL": "hang"}, postgresOptions{pullTimeout: 300 * time.Millisecond}, []string{"image", "within 300ms"}},
		{"exits while a gate runs", map[string]string{"DOCKER_GATE": "kill"}, postgresOptions{}, []string{"postgres had exited when gate", "exit status 137"}},
		{"has gone before a gate joins it", map[string]string{"DOCKER_GATE": "gone"}, postgresOptions{}, []string{"postgres had exited when gate", "exit status 137"}},
		{"is shutting down while docker lists it", map[string]string{"DOCKER_GATE": "closing"}, postgresOptions{}, []string{"postgres had exited when gate", "exit status 137"}},
		{"neither accepts nor exits", map[string]string{"DOCKER_GATE": "wedged"}, postgresOptions{settleTimeout: 300 * time.Millisecond}, []string{"neither accepted a connection nor exited within 300ms after gate"}},
		{"cannot be probed after a gate", map[string]string{"DOCKER_GATE": "unprobed"}, postgresOptions{settleTimeout: time.Second}, []string{"neither accepted a connection nor exited within 1s after gate", "daemon busy"}},
		{"cannot be probed, then hangs a probe", map[string]string{"DOCKER_GATE": "stalled"}, postgresOptions{settleTimeout: time.Second}, []string{"neither accepted a connection nor exited within 1s after gate", "daemon busy"}},
		{"cannot be listed", map[string]string{"DOCKER_GATE": "fail", "DOCKER_PS_FAIL": "1"}, postgresOptions{removeTimeout: 300 * time.Millisecond}, []string{"not removed", "daemon busy"}},
		{"cannot be removed", map[string]string{"DOCKER_PG_STUCK": "1"}, postgresOptions{removeTimeout: time.Second}, []string{"not removed", "device busy"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakePostgresDocker(t)
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			c := testContainerChecks(t)
			c.postgres = tt.opts
			dir := initModule(t)
			start := time.Now()
			gate, output, err := c.Run(postgresCtx("one"), dir, nil)
			if err == nil || gate != "" || output != "" {
				t.Fatalf("Run = %q, %q, %v; want an error and no gate", gate, output, err)
			}
			failed, _, perr := c.RunPackageTest(postgresCtx("one"), dir, "./x")
			if perr == nil || failed {
				t.Fatalf("RunPackageTest = %v, %v; want an error and no failed test", failed, perr)
			}
			if elapsed := time.Since(start); elapsed > 20*time.Second {
				t.Errorf("both took %s", elapsed)
			}
			for _, want := range append(tt.want, "postgres") {
				for _, err := range []error{err, perr} {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("err = %v, want it naming %q", err, want)
					}
				}
			}
		})
	}
}

// TestAFailedGateIsStillAFailureWithItsDatabaseUp also covers a round with no
// service, whose failed gate must start no probe.
func TestAFailedGateIsStillAFailureWithItsDatabaseUp(t *testing.T) {
	for _, services := range [][]string{{servicePostgres}, nil} {
		t.Run(fmt.Sprint(services), func(t *testing.T) {
			logFile := fakePostgresDocker(t)
			t.Setenv("DOCKER_GATE", "fail")
			c, dir := testContainerChecks(t), initModule(t)
			cfg := &ChecksConfig{Services: services, Gates: []CheckGate{{Name: "one", Argv: []string{"gate-cmd"}, Dir: "."}}}
			ctx := withChecksConfig(context.Background(), cfg)
			if gate, output, err := c.Run(ctx, dir, nil); err != nil || gate != "one" || !strings.Contains(output, "gate output") {
				t.Errorf("Run = %q, %q, %v; want gate one failing", gate, output, err)
			}
			if failed, output, err := c.RunPackageTest(ctx, dir, "./x"); err != nil || !failed || !strings.Contains(output, "gate output") {
				t.Errorf("RunPackageTest = %v, %q, %v; want a failed test", failed, output, err)
			}
			if probes := callsRunning(dockerCalls(t, logFile), "pg_isready"); services == nil && len(probes) != 0 {
				t.Errorf("%d database probes with no service listed", len(probes))
			}
		})
	}
}

func TestABuildStopsOnPostgresWithoutTellingTheAgentAGateFailed(t *testing.T) {
	fakePostgresDocker(t)
	t.Setenv("DOCKER_GATE", "kill")
	repo := initRepo(t)
	commitChecksFile(t, repo, `{"gates":[{"name":"one","argv":["gate-cmd"]}],"services":["postgres"]}`)
	agent := &fakeAgent{edit: edit("version.go", "package x\n")}
	deps, _, reported := testDeps(validObjects(), agent)
	deps.Checks = testContainerChecks(t).Run
	_, err := Build(context.Background(), deps, testConfig(t, repo))
	var stop *StopError
	if !errors.As(err, &stop) || stop.Reason != StopChecksRun || stop.Outcome != OutcomeInfraFailure {
		t.Fatalf("Build = %v, want an infra-failure checks-run stop", err)
	}
	if rec := reported.last(t); rec.StopReason != StopChecksRun || !strings.Contains(rec.StopDetail, "postgres had exited when gate one failed") {
		t.Errorf("summary = %s %q, want checks-run naming postgres", rec.StopReason, rec.StopDetail)
	}
	if agent.calls != 1 {
		t.Errorf("the build agent ran %d times, want no rebuild round", agent.calls)
	}
}

// TestTheRoundsOwnDeadlineIsStillTheGateFailing holds a hung gate apart from a
// lost Postgres: the round's deadline must not end the server as well.
func TestTheRoundsOwnDeadlineIsStillTheGateFailing(t *testing.T) {
	fakePostgresDocker(t)
	t.Setenv("DOCKER_GATE", "hang")
	ctx, cancel := context.WithTimeout(postgresCtx("one"), 4*time.Second)
	defer cancel()
	gate, output, err := testContainerChecks(t).Run(ctx, initModule(t), nil)
	if err != nil || gate != "one" || !strings.Contains(output, "one stopped after") {
		t.Fatalf("Run = %q, %q, %v; want the hung gate failing", gate, output, err)
	}
}

func TestARoundKeepsAWholeGatesTimeAfterTheSlowestPostgresStart(t *testing.T) {
	if left := configuredRoundBudget - postgresPullTimeout - postgresReadyTimeout; left < defaultGateTimeout {
		t.Fatalf("a round has %s left after a slow pull and start, under one gate's %s", left, defaultGateTimeout)
	}
	if postgresReadyTimeout != time.Minute {
		t.Errorf("ready timeout = %s, want 1m", postgresReadyTimeout)
	}
	if postgresSettleTimeout != 30*time.Second {
		t.Errorf("settle timeout = %s, want 30s", postgresSettleTimeout)
	}
}

func TestPostgresIsRemovedHoweverTheRoundEnds(t *testing.T) {
	tests := []struct {
		name, gate string
		cancel     bool
		unready    bool
	}{
		{name: "passes"},
		{name: "fails", gate: "fail"},
		{name: "times out", gate: "hang"},
		{name: "is cancelled in a gate", gate: "hang", cancel: true},
		{name: "is cancelled while Postgres starts", unready: true, cancel: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logFile := fakePostgresDocker(t)
			t.Setenv("DOCKER_GATE", tt.gate)
			until := "gate-cmd"
			if tt.unready {
				t.Setenv("DOCKER_PG_UNREADY", "1")
				until = "pg_isready"
			}
			c := testContainerChecks(t)
			if !tt.cancel {
				c.GateTimeout = 2 * time.Second
			}
			ctx, cancel := context.WithCancel(postgresCtx("one"))
			defer cancel()
			if tt.cancel {
				go cancelOnceRunning(ctx, cancel, logFile, until)
			}
			_, _, err := c.Run(ctx, initModule(t), nil)
			if tt.unready && (err == nil || !strings.Contains(err.Error(), "the round ended while postgres was starting")) {
				t.Errorf("err = %v, want it saying the round ended", err)
			}
			calls := dockerCalls(t, logFile)
			name := flagValues(callsRunning(calls, "initdb")[0], "--name")[0]
			if !slices.ContainsFunc(calls, func(a []string) bool { return slices.Equal(a, []string{"rm", "--force", name}) }) {
				t.Errorf("docker never removed %s: %v", name, calls)
			}
			out, err := exec.Command("docker", "ps", "--all", "--filter", "name="+name).Output()
			if err != nil || len(bytes.TrimSpace(out)) != 0 {
				t.Errorf("%s still exists: %s %v", name, out, err)
			}
		})
	}
}

// cancelOnceRunning cancels once docker's log shows a call holding text.
func cancelOnceRunning(ctx context.Context, cancel context.CancelFunc, logFile, text string) {
	for ctx.Err() == nil {
		if raw, _ := os.ReadFile(logFile); bytes.Contains(raw, []byte(text)) {
			cancel()
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestAPresentImageIsNotPulled(t *testing.T) {
	for _, absent := range []string{"", "1"} {
		logFile := fakePostgresDocker(t)
		t.Setenv("DOCKER_PG_ABSENT", absent)
		if _, _, err := testContainerChecks(t).Run(postgresCtx("one"), initModule(t), nil); err != nil {
			t.Fatal(err)
		}
		pulled := slices.ContainsFunc(dockerCalls(t, logFile), func(a []string) bool { return a[0] == "pull" })
		if pulled != (absent != "") {
			t.Errorf("image absent %q: pulled = %v", absent, pulled)
		}
	}
}

func TestHostGatesRefuseAServiceTheyCannotStart(t *testing.T) {
	cfg := &ChecksConfig{Gates: []CheckGate{{Name: "a", Argv: []string{"true"}, Dir: "."}}, Services: []string{servicePostgres}}
	gate, _, err := RunChecks(withChecksConfig(context.Background(), cfg), t.TempDir(), nil)
	if err == nil || gate != "" || !strings.Contains(err.Error(), "postgres") {
		t.Fatalf("RunChecks = %q, %v; want an error naming postgres", gate, err)
	}
}

func TestContainerDefaultGatesRefuseServicesWithoutGates(t *testing.T) {
	cfg := &ChecksConfig{Services: []string{servicePostgres}}
	gate, _, err := testContainerChecks(t).Run(withChecksConfig(context.Background(), cfg), initModule(t), nil)
	if err == nil || gate != "" || !strings.Contains(err.Error(), "needs gates") {
		t.Fatalf("Run = %q, %v; want an error naming gates", gate, err)
	}
}

func TestAGuardProbeCarriesTheChecksFileToThePackageTest(t *testing.T) {
	cfg := &ChecksConfig{Services: []string{servicePostgres}}
	var got *ChecksConfig
	d := BuildDeps{ChecksConfig: cfg, Logger: slog.New(slog.DiscardHandler),
		PackageTests: func(ctx context.Context, _, _ string) (bool, string, error) {
			got = checksConfigFrom(ctx)
			return false, "", nil
		}}
	if _, _, err := runMutantTests(context.Background(), d, t.TempDir(), mutant{pkg: "./x"}); err != nil || got != cfg {
		t.Fatalf("the package test saw %+v, %v; want the starting commit's checks file", got, err)
	}
}

func TestTailBufferKeepsTheLastBytes(t *testing.T) {
	b := tailBuffer{limit: 4}
	for _, s := range []string{"ab", "cde", "", "f"} {
		if n, err := b.Write([]byte(s)); n != len(s) || err != nil {
			t.Fatalf("Write(%q) = %d, %v", s, n, err)
		}
	}
	if got := b.String(); got != "cdef" {
		t.Fatalf("tail = %q, want cdef", got)
	}
}

// requireImage pulls image when the host has none, so that no run a test reads
// the output of prints the pull's progress.
func requireImage(t *testing.T, docker, image string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	if exec.CommandContext(ctx, docker, "image", "inspect", image).Run() == nil {
		return
	}
	if out, err := exec.CommandContext(ctx, docker, "pull", "--quiet", image).CombinedOutput(); err != nil {
		t.Fatalf("pulling the checks image %s: %v (%v)\n%s", image, err, ctx.Err(), out)
	}
}

// recordRealDocker puts a docker first on PATH that logs each call and then
// runs the real one, so a live test can name the containers a round started.
func recordRealDocker(t *testing.T) (logFile string) {
	t.Helper()
	skipWithoutDocker(t)
	docker, err := exec.LookPath("docker")
	if err != nil {
		t.Fatal(err)
	}
	requireImage(t, docker, pinnedChecksImage(t))
	bin := t.TempDir()
	logFile = filepath.Join(t.TempDir(), "docker.log")
	script := `#!/bin/sh
line=$(for a in "$@"; do printf '%s\037' "$a"; done | tr '\n' ' ')
printf '%s\n' "$line" >> "` + logFile + `"
exec "` + docker + `" "$@"
`
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return logFile
}

// livePostgresModule is a module whose tests create a table with lib/pq through
// TEST_DATABASE_URL, which fails if the table is already there, and dial out.
func livePostgresModule(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	writeModuleFile(t, dir, "go.mod", "module example.com/x\n\ngo 1.22\n\nrequire github.com/lib/pq v1.10.9\n")
	writeModuleFile(t, dir, "go.sum", `github.com/lib/pq v1.10.9 h1:YXG7RB+JIjhP29X+OtkiDnYaXQwpS4JEWq7dtCCRUEw=
github.com/lib/pq v1.10.9/go.mod h1:AlVN5x4E4T544tWzH6hKfbfQvm3HdbOxrmggDNAPY9o=
`)
	writeModuleFile(t, dir, "db_test.go", `package x

import (
	"database/sql"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	_ "github.com/lib/pq"
)

func open(t *testing.T) *sql.DB {
	db, err := sql.Open("postgres", os.Getenv("TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func TestCreate(t *testing.T) {
	db := open(t)
	var version string
	if err := db.QueryRow("SHOW server_version").Scan(&version); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(version, "18.") {
		t.Fatalf("server is %s", version)
	}
	if _, err := db.Exec("CREATE TABLE once (id int)"); err != nil {
		t.Fatal(err)
	}
	for _, addr := range []string{"1.1.1.1:443", "172.17.0.1:22", "192.168.65.254:80", "169.254.169.254:80", "[2606:4700:4700::1111]:443"} {
		if conn, err := net.DialTimeout("tcp", addr, 3*time.Second); err == nil {
			conn.Close()
			t.Errorf("reached %s", addr)
		}
	}
	if _, err := net.LookupHost("example.com"); err == nil {
		t.Error("resolved a name")
	}
}

func TestStillThere(t *testing.T) {
	if _, err := open(t).Exec("INSERT INTO once VALUES (1)"); err != nil {
		t.Fatal(err)
	}
}

func TestFail(t *testing.T) { t.Fatal("on purpose") }

func TestHang(t *testing.T) { time.Sleep(time.Hour) }

func TestStopServer(t *testing.T) {
	_, err := open(t).Exec("COPY (SELECT 1) TO PROGRAM 'pg_ctl stop -D /tmp/pg -m immediate'")
	t.Fatal("server stopped:", err)
}
`)
	return dir
}

func goTestGate(name string) CheckGate {
	return CheckGate{Name: strings.ToLower(name), Argv: []string{"go", "test", "-count=1", "-run", "^Test" + name + "$", "."}, Dir: "."}
}

// containerExists reports whether docker still lists name in any state.
func containerExists(t *testing.T, name string) bool {
	t.Helper()
	out, err := exec.Command("docker", "ps", "--all", "--quiet", "--filter", "name=^"+name+"$").Output()
	if err != nil {
		t.Fatal(err)
	}
	return len(bytes.TrimSpace(out)) > 0
}

func TestLivePostgresServesEachRoundAFreshDatabaseAndIsRemoved(t *testing.T) {
	logFile := recordRealDocker(t)
	c, dir := liveFetchChecks(t), livePostgresModule(t)
	round := func(ctx context.Context, tests ...string) (string, string, error) {
		cfg := &ChecksConfig{Services: []string{servicePostgres}}
		for _, n := range tests {
			cfg.Gates = append(cfg.Gates, goTestGate(n))
		}
		return c.Run(withChecksConfig(ctx, cfg), dir, nil)
	}
	if gate, out, err := round(context.Background(), "Create", "StillThere"); err != nil || gate != "" {
		t.Fatalf("first round = %q, %v, want a pass:\n%s", gate, err, out)
	}
	// Create passing again is the first round's table gone.
	if gate, out, err := round(context.Background(), "Create", "StopServer"); err == nil || gate != "" || !strings.Contains(err.Error(), "postgres had exited when gate stopserver failed") {
		t.Errorf("round that stops the server = %q, %v, want a postgres error:\n%s", gate, err, out)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	seen, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for ctx.Err() == nil {
			if raw, _ := os.ReadFile(logFile); bytes.Contains(raw[min(len(seen), len(raw)):], []byte("^TestHang$")) {
				time.Sleep(time.Second)
				cancel()
			}
			time.Sleep(50 * time.Millisecond)
		}
	}()
	_, _, _ = round(ctx, "Hang")

	servers := callsRunning(dockerCalls(t, logFile), "initdb")
	if len(servers) != 3 {
		t.Fatalf("%d Postgres containers for three rounds", len(servers))
	}
	for _, s := range servers {
		if name := flagValues(s, "--name")[0]; containerExists(t, name) {
			t.Errorf("%s still exists", name)
		}
	}
}

func TestLivePostgresServesEachPackageTestItsOwnDatabase(t *testing.T) {
	recordRealDocker(t)
	c, dir := liveFetchChecks(t), livePostgresModule(t)
	src, err := os.ReadFile(filepath.Join(dir, "db_test.go"))
	if err != nil {
		t.Fatal(err)
	}
	head, _, _ := strings.Cut(string(src), "func TestStillThere")
	writeModuleFile(t, dir, "db_test.go", head)
	if _, err := c.fetchGoModules(context.Background(), dir); err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		if failed, out, err := c.RunPackageTest(postgresCtx("one"), dir, "."); err != nil || failed {
			t.Fatalf("package test %d = %v, %v:\n%s", i, failed, err, out)
		}
	}
}

func TestLivePostgresContainerHoldsNoMountPortNetworkOrJobValue(t *testing.T) {
	recordRealDocker(t)
	t.Setenv("DOCKER_TEST_SECRET", "s3cret-value")
	pg, err := testContainerChecks(t).startPostgres(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := pg.stop(context.Background()); err != nil {
			t.Error(err)
		}
		if containerExists(t, pg.name) {
			t.Errorf("%s still exists", pg.name)
		}
	}()
	raw, err := exec.Command("docker", "inspect", pg.name).Output()
	if err != nil {
		t.Fatal(err)
	}
	var got []struct {
		Mounts     []any
		HostConfig struct {
			NetworkMode    string
			ReadonlyRootfs bool
			CapDrop        []string
			SecurityOpt    []string
			PortBindings   map[string]any
		}
		Config struct {
			User  string
			Image string
		}
	}
	if err := json.Unmarshal(raw, &got); err != nil || len(got) != 1 {
		t.Fatalf("docker inspect: %v, %d containers", err, len(got))
	}
	h := got[0].HostConfig
	if len(got[0].Mounts) != 0 {
		t.Errorf("mounts = %v, want none", got[0].Mounts)
	}
	if h.NetworkMode != "none" || !h.ReadonlyRootfs || !slices.Equal(h.CapDrop, []string{"ALL"}) || !slices.Equal(h.SecurityOpt, []string{"no-new-privileges"}) || len(h.PortBindings) != 0 {
		t.Errorf("host config = %+v", h)
	}
	if want := fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()); got[0].Config.User != want || got[0].Config.Image != postgresImage {
		t.Errorf("config = %+v, want user %s and the pinned image", got[0].Config, want)
	}
	if bytes.Contains(raw, []byte("s3cret-value")) {
		t.Error("the container holds a value from the job's environment")
	}
}

// TestAnExitedServersOutputGoesToTheJobLogAlone covers output a branch can
// write: in an error it could make a stop read as one worth trying again.
func TestAnExitedServersOutputGoesToTheJobLogAlone(t *testing.T) {
	fakePostgresDocker(t)
	t.Setenv("DOCKER_GATE", "kill")
	var logs bytes.Buffer
	c := testContainerChecks(t)
	c.EgressLogs = &logs
	_, _, err := c.Run(postgresCtx("one"), initModule(t), nil)
	if err == nil || strings.Contains(err.Error(), "written by the branch") {
		t.Errorf("err = %v, want one without the server's output", err)
	}
	if got := logs.String(); !strings.Contains(got, `"msg":"postgresExited","gate":"one"`) || !strings.Contains(got, "written by the branch") {
		t.Errorf("job log = %q, want the server's output", got)
	}
}

func dockerPulls(calls [][]string) int {
	n := 0
	for _, a := range calls {
		if a[0] == "pull" {
			n++
		}
	}
	return n
}

func TestAFailedPullIsTriedThreeTimes(t *testing.T) {
	for pull, wantErr := range map[string]bool{"third": false, "fail": true} {
		logFile := fakePostgresDocker(t)
		t.Setenv("DOCKER_PG_ABSENT", "1")
		t.Setenv("DOCKER_PG_PULL", pull)
		err := pullPostgres(context.Background(), postgresOptions{pullPause: time.Millisecond}.withDefaults())
		if (err != nil) != wantErr {
			t.Errorf("%s: err = %v, want an error %v", pull, err, wantErr)
		}
		if n := dockerPulls(dockerCalls(t, logFile)); n != 3 {
			t.Errorf("%s: %d pulls, want 3", pull, n)
		}
	}
}

func TestThePullLimitCoversThePauses(t *testing.T) {
	fakePostgresDocker(t)
	t.Setenv("DOCKER_PG_ABSENT", "1")
	t.Setenv("DOCKER_PG_PULL", "fail")
	start := time.Now()
	err := pullPostgres(context.Background(), postgresOptions{pullTimeout: time.Second, pullPause: time.Minute}.withDefaults())
	if err == nil || !strings.Contains(err.Error(), "within 1s") || !strings.Contains(err.Error(), "toomanyrequests") {
		t.Errorf("err = %v, want the limit and the last pull's own failure", err)
	}
	if took := time.Since(start); took > 20*time.Second {
		t.Errorf("took %s", took)
	}
}

func TestACancelledPullSaysTheRoundEnded(t *testing.T) {
	logFile := fakePostgresDocker(t)
	t.Setenv("DOCKER_PG_ABSENT", "1")
	t.Setenv("DOCKER_PG_PULL", "hang")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go cancelOnceRunning(ctx, cancel, logFile, "--quiet")
	err := pullPostgres(ctx, postgresOptions{}.withDefaults())
	if err == nil || !strings.Contains(err.Error(), "the round ended") || strings.Contains(err.Error(), "within") {
		t.Errorf("err = %v, want the round ending, not a timeout", err)
	}
}

func TestABuildPullsPostgresBeforeAnyAgentRuns(t *testing.T) {
	const listed = `{"gates":[{"name":"one","argv":["gate-cmd"]}],"services":["postgres"]}`
	for _, tt := range []struct {
		name, file, pull string
		wantPulls        int
	}{
		{"listed", listed, "", 1},
		{"listed and unavailable", listed, "fail", 3},
		{"not listed", `{"gates":[{"name":"one","argv":["gate-cmd"]}]}`, "fail", 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			logFile := fakePostgresDocker(t)
			t.Setenv("DOCKER_PG_ABSENT", "1")
			t.Setenv("DOCKER_PG_PULL", tt.pull)
			repo := initRepo(t)
			commitChecksFile(t, repo, tt.file)
			before := -1
			agent := &fakeAgent{edit: func(string) error {
				before = 0
				if _, err := os.Stat(logFile); err == nil {
					before = dockerPulls(dockerCalls(t, logFile))
				}
				return errors.New("far enough")
			}}
			deps, _, reported := testDeps(validObjects(), agent)
			deps.postgres.pullPause = time.Millisecond
			_, err := Build(context.Background(), deps, testConfig(t, repo))
			if tt.wantPulls != 3 {
				if before != tt.wantPulls {
					t.Errorf("%d pulls before the agent (-1: it never ran), want %d; err %v", before, tt.wantPulls, err)
				}
				return
			}
			var stop *StopError
			if !errors.As(err, &stop) || stop.Reason != StopChecksRun || agent.calls != 0 {
				t.Fatalf("Build = %v after %d agent calls, want checks-run after none", err, agent.calls)
			}
			rec := reported.last(t)
			if !buildEndings[ending{rec.Outcome, rec.StopReason, rec.Phase}] || !strings.Contains(rec.StopDetail, "postgres image") {
				t.Errorf("summary = %s/%s at %s: %q, want an ending the record accepts, naming the image", rec.Outcome, rec.StopReason, rec.Phase, rec.StopDetail)
			}
			if n := dockerPulls(dockerCalls(t, logFile)); n != 3 {
				t.Errorf("%d pulls, want 3", n)
			}
		})
	}
}

func TestAPlanPullsNothing(t *testing.T) {
	logFile := fakePostgresDocker(t)
	deps, c := planStageDeps(t, &fakeAgent{})
	commitChecksFile(t, c.Repo, `{"gates":[{"name":"one","argv":["gate-cmd"]}],"services":["postgres"]}`)
	_, _ = PlanStage(context.Background(), deps, c)
	if _, err := os.Stat(logFile); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a plan ran docker: %v", dockerCalls(t, logFile))
	}
}
