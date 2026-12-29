package runner

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// A default round that reaches the commit reserve fails whatever it was running, and the run
// still bundles its work with the reason in the PR's notes.
func TestARoundOutOfRunTimeKeepsTheWorkAndSaysWhy(t *testing.T) {
	hung := func(t *testing.T) CheckRunner {
		fakeDocker(t)
		t.Setenv("DOCKER_FAKE_HANG", "-race")
		return testContainerChecks(t).Run
	}
	fetching := func(*testing.T) CheckRunner {
		return func(ctx context.Context, _ string, _ []string) (string, string, error) {
			<-ctx.Done()
			return "", "", ctx.Err()
		}
	}
	for name, tt := range map[string]struct {
		checks func(*testing.T) CheckRunner
		gate   string
	}{
		"a hung test":               {hung, checkTest},
		"a fetch, outside any gate": {fetching, checkRunTime},
	} {
		t.Run(name, func(t *testing.T) {
			started := time.Now()
			clock := started
			agent := &fakeAgent{edit: func(dir string) error {
				clock = started.Add(nfr1RunCap - nfr1CommitReserve - 3*time.Second)
				return edit("version.go", "package x\n")(dir)
			}}
			deps, _, reported := testDeps(validObjects(), agent)
			deps.Now = func() time.Time { return clock }
			deps.Checks = tt.checks(t)
			res, err := Build(t.Context(), deps, testConfig(t, initRepo(t)))
			if err != nil {
				t.Fatalf("the run stopped on %v, want its work kept", err)
			}
			if !res.Changed || res.BundlePath == "" || agent.calls != 1 {
				t.Errorf("result = %+v after %d agent calls, want the one round's work bundled", res, agent.calls)
			}
			detail := reported.last(t).LoopDetail
			if !strings.HasPrefix(detail, "checks: "+tt.gate+" ") || !strings.Contains(detail, errChecksTime.Error()) {
				t.Errorf("detail = %q, want %s failing for %q", detail, tt.gate, errChecksTime)
			}
		})
	}
}

// A repair round's checks are paid from the commit reserve, so they keep the bound they came with.
func TestARoundAlreadyBoundedKeepsItsBound(t *testing.T) {
	deps, _, _ := testDeps(validObjects(), &fakeAgent{})
	want := time.Now().Add(time.Minute)
	ctx, cancel := context.WithDeadline(t.Context(), want)
	defer cancel()
	deps.Checks = func(ctx context.Context, _ string, _ []string) (string, string, error) {
		if got, _ := ctx.Deadline(); !got.Equal(want) || ctx.Err() != nil {
			t.Errorf("deadline = %v (%v), want %v", got, ctx.Err(), want)
		}
		return "", "", nil
	}
	sum := &Summary{DurationsMS: map[string]int64{}, StartedAt: deps.Now().Add(-nfr1RunCap + nfr1CommitReserve)}
	if _, _, err := timedChecks(ctx, deps, sum, generateWorktree(t), 1); err != nil {
		t.Fatal(err)
	}
}

func TestAContainerStillRunningAtTheRunTimesEndIsNotCommitted(t *testing.T) {
	deps, _, _ := testDeps(validObjects(), &fakeAgent{})
	deps.Checks = func(ctx context.Context, _ string, _ []string) (string, string, error) {
		<-ctx.Done()
		return "", "", errContainerNotKilled
	}
	sum := &Summary{DurationsMS: map[string]int64{}, StartedAt: deps.Now().Add(-nfr1RunCap + nfr1CommitReserve)}
	if gate, _, err := timedChecks(t.Context(), deps, sum, generateWorktree(t), 1); !errors.Is(err, errContainerNotKilled) {
		t.Fatalf("timedChecks = %q, %v, want the container reported", gate, err)
	}
}
