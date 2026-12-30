package runner

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const checkGatesGatesOnly = `{"gates":[{"name":"a","argv":["true"]}]}`

func checkGatesPinnedImage() string {
	return "golang:1@sha256:" + strings.Repeat("a", 64)
}

// checkGatesBranchRepo is a repo whose HEAD is the starting commit and which
// holds branch at a later commit.
func checkGatesBranchRepo(t *testing.T, checksFile string) (repo, startHead, branch, branchHead string) {
	t.Helper()
	repo = initRepo(t)
	if checksFile != "" {
		commitChecksFile(t, repo, checksFile)
	}
	startHead = strings.TrimSpace(mustGit(t, repo, "rev-parse", "HEAD"))
	branch = "wingman/x"
	mustGit(t, repo, "checkout", "-q", "-b", branch)
	writeRepoFile(t, repo, "branch.txt", "branch\n")
	mustGit(t, repo, "add", "branch.txt")
	mustGit(t, repo, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "branch")
	branchHead = strings.TrimSpace(mustGit(t, repo, "rev-parse", "HEAD"))
	mustGit(t, repo, "checkout", "-q", "main")
	return repo, startHead, branch, branchHead
}

func runCheckGates(t *testing.T, in CheckGatesInput, limit time.Duration) (CheckGatesResult, string) {
	t.Helper()
	var logs bytes.Buffer
	in.Limit = limit
	res := CheckGates(t.Context(), slog.New(slog.NewTextHandler(&logs, nil)), time.Now, in)
	return res, logs.String()
}

func TestCheckGatesDefaultModeRunsNothing(t *testing.T) {
	repo := initRepo(t)
	in := CheckGatesInput{
		Repo: repo, TempDir: t.TempDir(), Branch: "absent",
		NewChecks: func(context.Context) (ContainerChecks, error) {
			t.Error("NewChecks ran in default mode")
			return ContainerChecks{}, nil
		},
		Checks: func(context.Context, string, []string) (string, string, error) {
			t.Error("checks ran in default mode")
			return "", "", nil
		},
		Setup: func(context.Context, string, SetupCommand) (func() error, error) {
			t.Error("setup ran in default mode")
			return nil, nil
		},
	}
	res, logs := runCheckGates(t, in, 0)
	if res.Mode != CheckGatesModeDefault || res.FailedGate != "" || logs != "" {
		t.Fatalf("CheckGates = %+v, logs %q; want default with no failure", res, logs)
	}
	direct := CheckGates(t.Context(), nil, nil, CheckGatesInput{Repo: repo, TempDir: t.TempDir()})
	if direct.Mode != CheckGatesModeDefault || direct.FailedGate != "" {
		t.Fatalf("CheckGates with nil logger and now = %+v, want default", direct)
	}
}

func TestCheckGatesReportsCheckForCannotRun(t *testing.T) {
	pinned := checkGatesPinnedImage()
	valid := checkGatesGatesOnly
	withSetup := `{"gates":[{"name":"a","argv":["true"]}],"setup":{"argv":["s"]}}`
	tests := []struct {
		name  string
		setup func(t *testing.T) CheckGatesInput
		want  string
	}{
		{"invalid checks file", func(t *testing.T) CheckGatesInput {
			repo := initRepo(t)
			commitChecksFile(t, repo, `{"gates":`)
			return CheckGatesInput{Repo: repo, TempDir: t.TempDir(), Branch: "absent", Image: pinned}
		}, "invalid JSON"},
		{"unpinned image", func(t *testing.T) CheckGatesInput {
			repo, _, branch, _ := checkGatesBranchRepo(t, valid)
			return CheckGatesInput{Repo: repo, TempDir: t.TempDir(), Branch: branch, Image: "golang:1"}
		}, "not pinned"},
		{"empty image", func(t *testing.T) CheckGatesInput {
			repo, _, branch, _ := checkGatesBranchRepo(t, valid)
			return CheckGatesInput{Repo: repo, TempDir: t.TempDir(), Branch: branch}
		}, "not pinned"},
		{"missing branch", func(t *testing.T) CheckGatesInput {
			repo, _, _, _ := checkGatesBranchRepo(t, valid)
			checks := func(context.Context, string, []string) (string, string, error) { return "", "", nil }
			return CheckGatesInput{Repo: repo, TempDir: t.TempDir(), Branch: "wingman/absent", Image: pinned, Checks: checks}
		}, "holds no branch"},
		{"unreadable head", func(t *testing.T) CheckGatesInput {
			fakeChecksGit(t, `case "$*" in
*"ls-tree --name-only HEAD -- .wingman/checks.json"*) echo .wingman/checks.json;;
*"ls-tree HEAD -- .wingman"*) echo "040000 tree 1 .wingman";;
*"cat-file -t HEAD:.wingman/checks.json"*) echo blob;;
*"cat-file -s HEAD:.wingman/checks.json"*) echo 39;;
*"cat-file blob HEAD:.wingman/checks.json"*) printf '%s' '`+valid+`';;
*"rev-parse HEAD"*) exit 1;;
*) exit 1;;
esac
`)
			return CheckGatesInput{Repo: t.TempDir(), TempDir: t.TempDir(), Branch: "wingman/x", Image: pinned}
		}, "reason=head"},
		{"container cannot be built", func(t *testing.T) CheckGatesInput {
			repo, _, branch, _ := checkGatesBranchRepo(t, valid)
			return CheckGatesInput{Repo: repo, TempDir: t.TempDir(), Branch: branch, Image: pinned,
				NewChecks: func(context.Context) (ContainerChecks, error) {
					return ContainerChecks{}, errors.New("no checks container")
				}}
		}, "no checks container"},
		{"container is invalid", func(t *testing.T) CheckGatesInput {
			repo, _, branch, _ := checkGatesBranchRepo(t, valid)
			return CheckGatesInput{Repo: repo, TempDir: t.TempDir(), Branch: branch, Image: pinned,
				NewChecks: func(context.Context) (ContainerChecks, error) { return ContainerChecks{}, nil }}
		}, "not pinned"},
		{"no checks runner", func(t *testing.T) CheckGatesInput {
			repo, _, branch, _ := checkGatesBranchRepo(t, valid)
			return CheckGatesInput{Repo: repo, TempDir: t.TempDir(), Branch: branch, Image: pinned}
		}, "no checks runner"},
		{"worktree checkout fails", func(t *testing.T) CheckGatesInput {
			repo, _, branch, _ := checkGatesBranchRepo(t, valid)
			temp := t.TempDir()
			if err := os.MkdirAll(filepath.Join(temp, "wt"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(temp, "wt", "taken"), []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			checks := func(context.Context, string, []string) (string, string, error) { return "", "", nil }
			return CheckGatesInput{Repo: repo, TempDir: temp, Branch: branch, Image: pinned, Checks: checks}
		}, "git worktree"},
		{"setup fails", func(t *testing.T) CheckGatesInput {
			repo, _, branch, _ := checkGatesBranchRepo(t, withSetup)
			checks := func(context.Context, string, []string) (string, string, error) { return "", "", nil }
			setup := func(context.Context, string, SetupCommand) (func() error, error) {
				return nil, errors.New("setup broke")
			}
			return CheckGatesInput{Repo: repo, TempDir: t.TempDir(), Branch: branch, Image: pinned,
				Checks: checks, Setup: setup}
		}, "setup broke"},
		{"gate runner errors", func(t *testing.T) CheckGatesInput {
			repo, _, branch, _ := checkGatesBranchRepo(t, valid)
			checks := func(context.Context, string, []string) (string, string, error) {
				return "", "", errors.New("docker down")
			}
			return CheckGatesInput{Repo: repo, TempDir: t.TempDir(), Branch: branch, Image: pinned, Checks: checks}
		}, "docker down"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, logs := runCheckGates(t, tt.setup(t), 0)
			if res.Mode != CheckGatesModeConfigured || res.FailedGate != gateUnnamed {
				t.Fatalf("CheckGates = %+v, want configured/check", res)
			}
			if !strings.Contains(logs, "checkGatesFailed") || !strings.Contains(logs, tt.want) {
				t.Fatalf("logs = %q, want checkGatesFailed naming %q", logs, tt.want)
			}
		})
	}
}

// TestCheckGatesWithoutGatesAndNothingElseRunsInDefaultMode leaves the
// workflow's default steps to check a file that only carries metadata such as
// protected paths.
func TestCheckGatesWithoutGatesAndNothingElseRunsInDefaultMode(t *testing.T) {
	repo, _, branch, _ := checkGatesBranchRepo(t, `{"protected":["infra"]}`)
	checks := func(context.Context, string, []string) (string, string, error) {
		t.Error("checks ran for a metadata-only checks file")
		return "", "", nil
	}
	res, logs := runCheckGates(t, CheckGatesInput{
		Repo: repo, TempDir: t.TempDir(), Branch: branch, Image: checkGatesPinnedImage(), Checks: checks,
	}, 0)
	if res.Mode != CheckGatesModeDefault || res.FailedGate != "" {
		t.Fatalf("CheckGates = %+v, logs %q; want default with no failure", res, logs)
	}
}

// TestCheckGatesWithoutGatesStillRunsItsOtherSections covers a checks file
// that leaves gates out: setup and generate run as configured, and the checks
// runner is asked for the default gates.
func TestCheckGatesWithoutGatesStillRunsItsOtherSections(t *testing.T) {
	repo, _, branch, _ := checkGatesBranchRepo(t, `{"protected":["infra"],"generate":{"argv":["gen-cmd"]},"generated":["*_gen.go"]}`)
	var ran []string
	checks := func(ctx context.Context, _ string, _ []string) (string, string, error) {
		cfg := checksConfigFrom(ctx)
		if cfg == nil || len(cfg.Gates) != 1 || cfg.Gates[0].Name != gateGenerate {
			ran = append(ran, "gates")
			return "", "", nil
		}
		if err := cfg.beforeGates(ctx); err != nil {
			return "", "", err
		}
		ran = append(ran, "generate")
		return "", "", nil
	}
	res, logs := runCheckGates(t, CheckGatesInput{
		Repo: repo, TempDir: t.TempDir(), Branch: branch, Image: checkGatesPinnedImage(), Checks: checks,
	}, 0)
	if res.Mode != CheckGatesModeConfigured || res.FailedGate != gateNone {
		t.Fatalf("CheckGates = %+v, logs %q; want configured/none", res, logs)
	}
	if !slices.Equal(ran, []string{"generate", "gates"}) {
		t.Fatalf("ran = %v, want generate then the default gates", ran)
	}
}

func TestCheckGatesRunsSetupGenerateAndGatesInOrder(t *testing.T) {
	const file = `{"gates":[{"name":"first","argv":["true"]},{"name":"second","argv":["false"]}],"setup":{"argv":["setup-cmd"]},"generate":{"argv":["gen-cmd"]},"generated":["*_gen.go"]}`
	repo, startHead, branch, branchHead := checkGatesBranchRepo(t, file)
	if startHead == branchHead {
		t.Fatal("fixture branch is at the starting commit")
	}
	var order []string
	var setupCommit string
	removed := false
	setup := func(_ context.Context, commit string, _ SetupCommand) (func() error, error) {
		order = append(order, "setup")
		setupCommit = commit
		return func() error { removed = true; return nil }, nil
	}
	var gateDir string
	checks := func(ctx context.Context, dir string, _ []string) (string, string, error) {
		cfg := checksConfigFrom(ctx)
		if cfg == nil {
			t.Error("checks config was not carried")
			return "", "", nil
		}
		if len(cfg.Gates) == 1 && cfg.Gates[0].Name == gateGenerate {
			order = append(order, "generate")
			if err := cfg.beforeGates(ctx); err != nil {
				return "", "", err
			}
			return "", "", nil
		}
		order = append(order, "gates")
		gateDir = dir
		if len(cfg.Gates) != 2 || cfg.Gates[0].Name != "first" || cfg.Gates[1].Name != "second" {
			t.Errorf("gates = %+v, want first then second", cfg.Gates)
		}
		return "second", "second failed output", nil
	}
	temp := t.TempDir()
	res, logs := runCheckGates(t, CheckGatesInput{
		Repo: repo, TempDir: temp, Branch: branch, Image: checkGatesPinnedImage(), Checks: checks, Setup: setup,
	}, 0)
	if res.Mode != CheckGatesModeConfigured || res.FailedGate != "second" {
		t.Fatalf("CheckGates = %+v, want configured/second", res)
	}
	if want := []string{"setup", "generate", "gates"}; !slices.Equal(order, want) {
		t.Fatalf("order = %v, want %v", order, want)
	}
	if setupCommit != startHead || setupCommit == branchHead {
		t.Fatalf("setup commit = %q, want the starting head %q (not the branch's %q)", setupCommit, startHead, branchHead)
	}
	if !removed {
		t.Error("the setup folder was not removed")
	}
	if want := filepath.Join(temp, "wt"); gateDir != want {
		t.Errorf("gates ran in %q, want the worktree %q", gateDir, want)
	}
	if !strings.Contains(logs, "second failed output") || !strings.Contains(logs, "failedGate=second") {
		t.Fatalf("logs = %q, want the failing gate and its output", logs)
	}
}

func TestCheckGatesReportsNoneWhenEveryGatePasses(t *testing.T) {
	repo, _, branch, _ := checkGatesBranchRepo(t, checkGatesGatesOnly)
	checks := func(ctx context.Context, _ string, _ []string) (string, string, error) {
		if cfg := checksConfigFrom(ctx); cfg == nil || len(cfg.Gates) != 1 || cfg.Gates[0].Name != "a" {
			t.Errorf("checks config = %+v, want gate a", cfg)
		}
		return "", "", nil
	}
	res, logs := runCheckGates(t, CheckGatesInput{
		Repo: repo, TempDir: t.TempDir(), Branch: branch, Image: checkGatesPinnedImage(), Checks: checks,
	}, 0)
	if res.Mode != CheckGatesModeConfigured || res.FailedGate != gateNone {
		t.Fatalf("CheckGates = %+v, want configured/none", res)
	}
	if strings.Contains(logs, "checkGatesFailed") {
		t.Fatalf("logs = %q, want no failure", logs)
	}
}

func TestCheckGatesGenerateStrictDiff(t *testing.T) {
	const file = `{"gates":[{"name":"a","argv":["true"]}],"generate":{"argv":["gen-cmd"]},"generated":["*_gen.go"]}`
	t.Run("a listed file changed is still generate", func(t *testing.T) {
		repo, _, branch, _ := checkGatesBranchRepo(t, file)
		gatesRan := 0
		checks := func(ctx context.Context, dir string, _ []string) (string, string, error) {
			cfg := checksConfigFrom(ctx)
			if cfg != nil && len(cfg.Gates) == 1 && cfg.Gates[0].Name == gateGenerate {
				if err := cfg.beforeGates(ctx); err != nil {
					return "", "", err
				}
				writeRepoFile(t, dir, "x_gen.go", "changed\n")
				return "", "", nil
			}
			gatesRan++
			return "", "", nil
		}
		res, logs := runCheckGates(t, CheckGatesInput{
			Repo: repo, TempDir: t.TempDir(), Branch: branch, Image: checkGatesPinnedImage(), Checks: checks,
		}, 0)
		if res.FailedGate != gateGenerate || gatesRan != 0 {
			t.Fatalf("CheckGates = %+v, gates ran %d; want generate and no gate", res, gatesRan)
		}
		if !strings.Contains(logs, "x_gen.go") {
			t.Fatalf("logs = %q, want the changed file named", logs)
		}
	})
	t.Run("fetch writes before generate are not its change", func(t *testing.T) {
		repo, _, branch, _ := checkGatesBranchRepo(t, file)
		gatesRan := 0
		checks := func(ctx context.Context, dir string, _ []string) (string, string, error) {
			cfg := checksConfigFrom(ctx)
			if cfg != nil && len(cfg.Gates) == 1 && cfg.Gates[0].Name == gateGenerate {
				// What a package fetch writes before the generate command starts.
				writeRepoFile(t, dir, "node_modules/pkg.js", "fetched\n")
				if err := cfg.beforeGates(ctx); err != nil {
					return "", "", err
				}
				return "", "", nil
			}
			gatesRan++
			return "", "", nil
		}
		res, logs := runCheckGates(t, CheckGatesInput{
			Repo: repo, TempDir: t.TempDir(), Branch: branch, Image: checkGatesPinnedImage(), Checks: checks,
		}, 0)
		if res.FailedGate != gateNone || gatesRan != 1 {
			t.Fatalf("CheckGates = %+v, gates ran %d, logs %q; want none and one gate run", res, gatesRan, logs)
		}
	})
	t.Run("generate failure names generate and does not run gates", func(t *testing.T) {
		repo, _, branch, _ := checkGatesBranchRepo(t, file)
		gatesRan := 0
		checks := func(ctx context.Context, _ string, _ []string) (string, string, error) {
			cfg := checksConfigFrom(ctx)
			if cfg != nil && len(cfg.Gates) == 1 && cfg.Gates[0].Name == gateGenerate {
				if err := cfg.beforeGates(ctx); err != nil {
					return "", "", err
				}
				return gateGenerate, "gen broke", nil
			}
			gatesRan++
			return "", "", nil
		}
		res, logs := runCheckGates(t, CheckGatesInput{
			Repo: repo, TempDir: t.TempDir(), Branch: branch, Image: checkGatesPinnedImage(), Checks: checks,
		}, 0)
		if res.FailedGate != gateGenerate || gatesRan != 0 || !strings.Contains(logs, "gen broke") || res.Output != "gen broke" {
			t.Fatalf("CheckGates = %+v, gates ran %d, logs %q; want generate, no gate, output logged", res, gatesRan, logs)
		}
	})
	t.Run("a generate runner error is check", func(t *testing.T) {
		repo, _, branch, _ := checkGatesBranchRepo(t, file)
		checks := func(ctx context.Context, _ string, _ []string) (string, string, error) {
			cfg := checksConfigFrom(ctx)
			if cfg != nil && len(cfg.Gates) == 1 && cfg.Gates[0].Name == gateGenerate {
				if err := cfg.beforeGates(ctx); err != nil {
					return "", "", err
				}
				return "", "", errors.New("generate docker failed")
			}
			t.Error("a gate ran after generate failed")
			return "", "", nil
		}
		res, logs := runCheckGates(t, CheckGatesInput{
			Repo: repo, TempDir: t.TempDir(), Branch: branch, Image: checkGatesPinnedImage(), Checks: checks,
		}, 0)
		if res.FailedGate != gateUnnamed || !strings.Contains(logs, "generate docker failed") {
			t.Fatalf("CheckGates = %+v, logs %q; want check naming the error", res, logs)
		}
	})
	t.Run("a read failure after generate is generate", func(t *testing.T) {
		repo, _, branch, _ := checkGatesBranchRepo(t, file)
		gatesRan := 0
		checks := func(ctx context.Context, dir string, _ []string) (string, string, error) {
			cfg := checksConfigFrom(ctx)
			if cfg != nil && len(cfg.Gates) == 1 && cfg.Gates[0].Name == gateGenerate {
				if err := cfg.beforeGates(ctx); err != nil {
					return "", "", err
				}
				if err := os.RemoveAll(dir); err != nil {
					return "", "", err
				}
				return "", "", nil
			}
			gatesRan++
			return "", "", nil
		}
		res, logs := runCheckGates(t, CheckGatesInput{
			Repo: repo, TempDir: t.TempDir(), Branch: branch, Image: checkGatesPinnedImage(), Checks: checks,
		}, 0)
		if res.FailedGate != gateGenerate || gatesRan != 0 || !strings.Contains(logs, "cannot tell") {
			t.Fatalf("CheckGates = %+v, gates ran %d, logs %q; want generate and no gate", res, gatesRan, logs)
		}
	})
}

func TestCheckGatesTimeoutNamesTheRunningStep(t *testing.T) {
	const withSetup = `{"gates":[{"name":"a","argv":["true"]}],"setup":{"argv":["s"]}}`
	const withGenerate = `{"gates":[{"name":"a","argv":["true"]}],"generate":{"argv":["g"]},"generated":["*_g"]}`

	t.Run("setup timeout is check", func(t *testing.T) {
		repo, _, branch, _ := checkGatesBranchRepo(t, withSetup)
		setup := func(ctx context.Context, _ string, _ SetupCommand) (func() error, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		checks := func(context.Context, string, []string) (string, string, error) { return "", "", nil }
		res, logs := runCheckGates(t, CheckGatesInput{
			Repo: repo, TempDir: t.TempDir(), Branch: branch, Image: checkGatesPinnedImage(), Checks: checks, Setup: setup,
		}, time.Second)
		if res.FailedGate != gateUnnamed || !strings.Contains(logs, "check-gates limit") {
			t.Fatalf("CheckGates = %+v, logs %q; want check naming the limit", res, logs)
		}
	})
	t.Run("gate timeout names the gate", func(t *testing.T) {
		repo, _, branch, _ := checkGatesBranchRepo(t, checkGatesGatesOnly)
		checks := func(ctx context.Context, _ string, _ []string) (string, string, error) {
			<-ctx.Done()
			return "slow", context.Cause(ctx).Error(), nil
		}
		res, logs := runCheckGates(t, CheckGatesInput{
			Repo: repo, TempDir: t.TempDir(), Branch: branch, Image: checkGatesPinnedImage(), Checks: checks,
		}, time.Second)
		if res.FailedGate != "slow" || !strings.Contains(logs, "failedGate=slow") || !strings.Contains(logs, "check-gates limit") {
			t.Fatalf("CheckGates = %+v, logs %q; want slow naming the limit", res, logs)
		}
	})
	t.Run("generate timeout before its command names generate", func(t *testing.T) {
		repo, _, branch, _ := checkGatesBranchRepo(t, withGenerate)
		checks := func(ctx context.Context, _ string, _ []string) (string, string, error) {
			cfg := checksConfigFrom(ctx)
			if cfg != nil && len(cfg.Gates) == 1 && cfg.Gates[0].Name == gateGenerate {
				<-ctx.Done()
				return "", "", ctx.Err()
			}
			t.Error("a gate ran after generate timed out")
			return "", "", nil
		}
		res, logs := runCheckGates(t, CheckGatesInput{
			Repo: repo, TempDir: t.TempDir(), Branch: branch, Image: checkGatesPinnedImage(), Checks: checks,
		}, time.Second)
		if res.FailedGate != gateGenerate || !strings.Contains(logs, "check-gates limit") {
			t.Fatalf("CheckGates = %+v, logs %q; want generate naming the limit", res, logs)
		}
	})
	t.Run("gate timeout without a name is check", func(t *testing.T) {
		repo, _, branch, _ := checkGatesBranchRepo(t, checkGatesGatesOnly)
		checks := func(ctx context.Context, _ string, _ []string) (string, string, error) {
			<-ctx.Done()
			return "", "", nil
		}
		res, logs := runCheckGates(t, CheckGatesInput{
			Repo: repo, TempDir: t.TempDir(), Branch: branch, Image: checkGatesPinnedImage(), Checks: checks,
		}, time.Second)
		if res.FailedGate != gateUnnamed || !strings.Contains(logs, "check-gates limit") {
			t.Fatalf("CheckGates = %+v, logs %q; want check naming the limit", res, logs)
		}
	})
	t.Run("generate timeout names generate", func(t *testing.T) {
		repo, _, branch, _ := checkGatesBranchRepo(t, withGenerate)
		checks := func(ctx context.Context, _ string, _ []string) (string, string, error) {
			cfg := checksConfigFrom(ctx)
			if cfg != nil && len(cfg.Gates) == 1 && cfg.Gates[0].Name == gateGenerate {
				if err := cfg.beforeGates(ctx); err != nil {
					return "", "", err
				}
				<-ctx.Done()
				return gateGenerate, context.Cause(ctx).Error(), nil
			}
			t.Error("a gate ran after generate timed out")
			return "", "", nil
		}
		res, logs := runCheckGates(t, CheckGatesInput{
			Repo: repo, TempDir: t.TempDir(), Branch: branch, Image: checkGatesPinnedImage(), Checks: checks,
		}, time.Second)
		if res.FailedGate != gateGenerate || !strings.Contains(logs, "failedGate=generate") {
			t.Fatalf("CheckGates = %+v, logs %q; want generate naming the timeout", res, logs)
		}
	})
}

func TestCheckGatesReadsItsFileFromTheStartingCommit(t *testing.T) {
	for _, tt := range []struct {
		name   string
		change func(t *testing.T, repo string)
	}{
		{"a branch that deletes the file", func(t *testing.T, repo string) {
			mustGit(t, repo, "rm", "-q", ChecksConfigPath)
		}},
		{"a branch that names another gate", func(t *testing.T, repo string) {
			writeRepoFile(t, repo, ChecksConfigPath, `{"gates":[{"name":"easy","argv":["true"]}]}`)
			mustGit(t, repo, "add", ChecksConfigPath)
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			repo, _, branch, _ := checkGatesBranchRepo(t, checkGatesGatesOnly)
			mustGit(t, repo, "checkout", "-q", branch)
			tt.change(t, repo)
			mustGit(t, repo, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "checks")
			mustGit(t, repo, "checkout", "-q", "main")
			var ran []string
			checks := func(ctx context.Context, _ string, _ []string) (string, string, error) {
				for _, g := range checksConfigFrom(ctx).Gates {
					ran = append(ran, g.Name)
				}
				return "a", "broken", nil
			}
			res, _ := runCheckGates(t, CheckGatesInput{
				Repo: repo, TempDir: t.TempDir(), Branch: branch, Image: checkGatesPinnedImage(), Checks: checks,
			}, 0)
			if res.Mode != CheckGatesModeConfigured || res.FailedGate != "a" || !slices.Equal(ran, []string{"a"}) {
				t.Fatalf("CheckGates = %+v after running %v, want the starting commit's gate a", res, ran)
			}
		})
	}
}

func TestCheckGatesRunsSetupAndServicesInContainers(t *testing.T) {
	logFile := fakePostgresDocker(t)
	repo, _, branch, _ := checkGatesBranchRepo(t, `{"gates":[{"name":"one","argv":["gate-cmd"]}],`+
		`"services":["postgres"],"setup":{"argv":["setup-cmd"]}}`)
	c, _ := setupChecks(t, repo)
	res, logs := runCheckGates(t, CheckGatesInput{
		Repo: repo, TempDir: t.TempDir(), Branch: branch, Image: checkGatesPinnedImage(),
		NewChecks: func(context.Context) (ContainerChecks, error) { return c, nil },
	}, 0)
	if res.FailedGate != gateNone {
		t.Fatalf("CheckGates = %+v, logs %q; want every gate passing", res, logs)
	}
	calls := dockerCalls(t, logFile)
	server, gate := callsRunning(calls, "initdb"), callsRunning(calls, "gate-cmd")
	if len(callsRunning(calls, "setup-cmd")) != 1 || len(server) != 1 || len(gate) != 1 {
		t.Fatalf("docker calls = %v, want one setup, one Postgres and one gate", calls)
	}
	if want := "container:" + flagValues(server[0], "--name")[0]; flagValues(gate[0], "--network")[0] != want {
		t.Errorf("the gate's network = %v, want %s", flagValues(gate[0], "--network"), want)
	}
}

func TestCheckGatesLogsWhatFailed(t *testing.T) {
	t.Run("the end of a long gate output", func(t *testing.T) {
		repo, _, branch, _ := checkGatesBranchRepo(t, checkGatesGatesOnly)
		checks := func(context.Context, string, []string) (string, string, error) {
			return "a", "FIRST" + strings.Repeat("ok pkg\n", 4000) + "--- FAIL: TestReal", nil
		}
		res, logs := runCheckGates(t, CheckGatesInput{
			Repo: repo, TempDir: t.TempDir(), Branch: branch, Image: checkGatesPinnedImage(), Checks: checks,
		}, 0)
		if !strings.Contains(logs, "--- FAIL: TestReal") || strings.Contains(logs, "FIRST") || len(logs) > 2*checkFeedbackLimit {
			t.Fatalf("logged %d bytes, want a bounded end of the output naming TestReal", len(logs))
		}
		if !strings.HasPrefix(res.Output, "FIRST") || !strings.HasSuffix(res.Output, "--- FAIL: TestReal") {
			t.Fatalf("the result carries %d bytes of output, want all of it", len(res.Output))
		}
	})
	t.Run("the limit after a long setup command", func(t *testing.T) {
		repo, _, branch, _ := checkGatesBranchRepo(t, `{"gates":[{"name":"a","argv":["true"]}],"setup":{"argv":["`+
			strings.Repeat("s", maxGateArgChars)+`"]}}`)
		setup := func(ctx context.Context, _ string, _ SetupCommand) (func() error, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		checks := func(context.Context, string, []string) (string, string, error) { return "", "", nil }
		_, logs := runCheckGates(t, CheckGatesInput{
			Repo: repo, TempDir: t.TempDir(), Branch: branch, Image: checkGatesPinnedImage(), Checks: checks, Setup: setup,
		}, time.Second)
		if !strings.Contains(logs, "check-gates limit") {
			t.Fatalf("logs = %q, want the limit named", logs)
		}
	})
}

func TestCheckGatesLimitIsFortyMinutes(t *testing.T) {
	if CheckGatesLimit != 40*time.Minute {
		t.Errorf("limit = %s", CheckGatesLimit)
	}
}
