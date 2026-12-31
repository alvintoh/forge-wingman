package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// guardFile is three functions: two whose guard returns on an error, and one
// whose if only increments, so its body leaves the block no earlier than the
// code after it.
const guardFile = `package x

func f(err error) error {
	if err != nil {
		return err
	}
	return nil
}

func g(err error) error {
	if err != nil {
		return err
	}
	return nil
}

func h(n int) int {
	if n > 0 {
		n++
	}
	return n
}
`

// guardedFile is a file whose one guard the worktree adds, which a scan probes.
const guardedFile = "package x\n\nfunc f(err error) error {\n\tif err != nil {\n\t\treturn err\n\t}\n\treturn nil\n}\n"

func TestMutantsInReadsTheGuardsTheDiffAdds(t *testing.T) {
	tests := []struct {
		name  string
		added []int
		want  []int
	}{
		{"an added guard", []int{4}, []int{4}},
		{"a guard on a line the diff leaves alone", []int{11}, []int{11}},
		{"an if whose body does not leave the block", []int{18}, nil},
		{"every added line", []int{3, 4, 5, 6, 7, 8, 11, 18}, []int{4, 11}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			guards, err := mutantsIn("x.go", []byte(guardFile), tt.added)
			if err != nil {
				t.Fatal(err)
			}
			var lines []int
			for _, g := range guards {
				lines = append(lines, g.line)
			}
			if !slices.Equal(lines, tt.want) {
				t.Fatalf("guards at %v, want %v", lines, tt.want)
			}
		})
	}
}

// TestMutantsInIgnoresAnIfWithAnElse covers the break that is not a deletion:
// with an else branch, forcing the condition false runs that branch, so the
// probe would be testing a program the diff never wrote.
func TestMutantsInIgnoresAnIfWithAnElse(t *testing.T) {
	const src = "package x\n\nfunc f(err error) error {\n\tif err != nil {\n\t\treturn err\n\t}\n\treturn nil\n}\n\nfunc g(err error) error {\n\tif err != nil {\n\t\treturn err\n\t} else {\n\t\treturn nil\n\t}\n}\n"
	guards, err := mutantsIn("x.go", []byte(src), []int{4, 11})
	if err != nil {
		t.Fatal(err)
	}
	if len(guards) != 1 || guards[0].line != 4 {
		t.Fatalf("guards = %+v, want the if at 4 alone: the one at 11 has an else branch", guards)
	}
}

func TestBreakMutantReplacesOnlyTheCondition(t *testing.T) {
	guards, err := mutantsIn("a/b/c.go", []byte(guardFile), []int{4})
	if err != nil {
		t.Fatal(err)
	}
	if len(guards) != 1 {
		t.Fatalf("guards = %+v, want the one on line 4", guards)
	}
	if guards[0].pkg != "./a/b" {
		t.Fatalf("pkg = %q, want the go test pattern for the file's own package", guards[0].pkg)
	}
	broken := string(breakMutant([]byte(guardFile), guards[0]))
	if !strings.Contains(broken, "if false && (err != nil) {") {
		t.Fatalf("broken guard = %q, want the condition made false behind false &&", broken)
	}
	if got := strings.Count(broken, "false &&"); got != 1 {
		t.Fatalf("broken guard = %q, has %d broken conditions, want only the probed guard's", broken, got)
	}
}

// TestBreakMutantStillCompiles covers the guards whose condition is the only
// reader of a variable: replacing the condition outright would leave it
// declared and not used, the package would not build, and the probe would read
// that build failure as the guard being covered.
func TestBreakMutantStillCompiles(t *testing.T) {
	const src = "package x\n\nfunc f(s []int, m map[string]int) int {\n\tif n := len(s); n == 0 {\n\t\treturn -1\n\t}\n\tv, ok := m[\"a\"]\n\tif !ok {\n\t\treturn -2\n\t}\n\treturn v\n}\n"
	guards, err := mutantsIn("x.go", []byte(src), []int{4, 8})
	if err != nil {
		t.Fatal(err)
	}
	if len(guards) != 2 {
		t.Fatalf("guards = %+v, want the init-clause guard and the ok guard", guards)
	}
	for _, g := range guards {
		broken := breakMutant([]byte(src), g)
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, "x.go", broken, 0)
		if err != nil {
			t.Fatalf("guard at %d: broken source does not parse: %v\n%s", g.line, err, broken)
		}
		if _, err := (&types.Config{}).Check("x", fset, []*ast.File{file}, nil); err != nil {
			t.Fatalf("guard at %d: broken source does not compile: %v\n%s", g.line, err, broken)
		}
	}
}

// guardWorktree is a worktree whose base carries base, with extra written into
// the worktree after it — the pending change a scan reads.
func guardWorktree(t *testing.T, base, extra string) Worktree {
	t.Helper()
	repo := initRepo(t)
	if base != "" {
		if err := os.WriteFile(filepath.Join(repo, "base.go"), []byte(base), 0o600); err != nil {
			t.Fatal(err)
		}
		mustGit(t, repo, "add", "base.go")
		mustGit(t, repo, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "base")
	}
	w, err := AddWorktree(context.Background(), repo, filepath.Join(t.TempDir(), "wt"), "wingman/t-1-1-1")
	if err != nil {
		t.Fatal(err)
	}
	if extra != "" {
		if err := os.WriteFile(filepath.Join(w.Dir, "extra.go"), []byte(extra), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return w
}

// guardDeps are the deps and summary a scan needs: the package-test runner under
// test, a logger that goes nowhere, and a run that started now.
func guardDeps(tests PackageTestRunner) (BuildDeps, *Summary) {
	return BuildDeps{
		PackageTests: tests,
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now:          time.Now,
	}, &Summary{StartedAt: time.Now()}
}

func TestMutantScanReportsAGuardNoTestCovers(t *testing.T) {
	w := guardWorktree(t, "", guardedFile)
	var pkgs []string
	deps, sum := guardDeps(func(_ context.Context, dir, pkg string) (bool, string, error) {
		if dir != w.Dir {
			t.Errorf("probe ran in %q, want the worktree %q", dir, w.Dir)
		}
		pkgs = append(pkgs, pkg)
		return false, "", nil // every test passes: nothing covers the guard
	})
	var logs strings.Builder
	deps.Logger = slog.New(slog.NewTextHandler(&logs, nil))

	findings, _, err := scanMutants(context.Background(), deps, w, sum.StartedAt, nfr1BuildBudget, nil, nil, maxMutantsPerScan)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), "msg=guardFinding file=extra.go line=4") {
		t.Fatalf("logs = %q, want the finding logged by file and line", logs.String())
	}
	if !slices.Equal(pkgs, []string{"."}) {
		t.Fatalf("probed %v, want the file's own package once", pkgs)
	}
	if len(findings) != 1 || !strings.Contains(findings[0].text, "extra.go:4") {
		t.Fatalf("findings = %+v, want the guard at extra.go:4", findings)
	}
	if !strings.Contains(findings[0].text, "can be removed and every test in . still passes") {
		t.Fatalf("finding = %q, want it to say what the probe established", findings[0].text)
	}
	if !findings[0].stable {
		t.Fatalf("finding = %+v, want a guard's finding keyed stably across a rewording", findings[0])
	}
	got, err := os.ReadFile(filepath.Join(w.Dir, "extra.go"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != guardedFile {
		t.Fatalf("extra.go = %q, want the file restored byte for byte", got)
	}
}

// TestMutantScanLogsABreakThatDoesNotBuild covers the probe whose broken tree
// fails to compile: no test ran, so it is neither a finding nor a covered
// guard, and the log has to say why the guard went untested.
func TestMutantScanLogsABreakThatDoesNotBuild(t *testing.T) {
	w := guardWorktree(t, "", guardedFile)
	var logs strings.Builder
	deps, sum := guardDeps(func(context.Context, string, string) (bool, string, error) {
		return true, "FAIL\t. [build failed]\n", nil
	})
	deps.Logger = slog.New(slog.NewTextHandler(&logs, nil))

	findings, _, err := scanMutants(context.Background(), deps, w, sum.StartedAt, nfr1BuildBudget, nil, nil, maxMutantsPerScan)
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 0 {
		t.Fatalf("findings = %+v, want none from a probe that did not build", findings)
	}
	if !strings.Contains(logs.String(), "msg=guardProbeFailed") || !strings.Contains(logs.String(), "reason=build") {
		t.Fatalf("logs = %q, want the guard logged as unprobed because the break did not build", logs.String())
	}
}

func TestMutantScanLogsWhyTheRunnerFailed(t *testing.T) {
	w := guardWorktree(t, "", guardedFile)
	var logs strings.Builder
	deps, sum := guardDeps(func(context.Context, string, string) (bool, string, error) {
		return false, "", errors.New("postgres had exited " + strings.Repeat("x", 2*logErrorLimit))
	})
	deps.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	if _, _, err := scanMutants(context.Background(), deps, w, sum.StartedAt, nfr1BuildBudget, nil, nil, maxMutantsPerScan); err != nil {
		t.Fatal(err)
	}
	line, _, _ := strings.Cut(logs.String(), "\n")
	if !strings.Contains(line, "reason=runner") || !strings.Contains(line, "postgres had exited") || len(line) > 2*logErrorLimit {
		t.Fatalf("log = %q, want the runner's own error, cut", line)
	}
}

// TestMutantScanRestoresTheFileWhateverTheProbeAnswers covers the probe that
// cannot run at all: the file must come back either way, since a mutation left
// behind would corrupt everything the run does next.
func TestMutantScanRestoresTheFileWhateverTheProbeAnswers(t *testing.T) {
	tests := []struct {
		name  string
		tests PackageTestRunner
		want  int
	}{
		{"every test passes", func(context.Context, string, string) (bool, string, error) { return false, "", nil }, 1},
		{"a test fails", func(context.Context, string, string) (bool, string, error) { return true, "boom", nil }, 0},
		{"the runner errors", func(context.Context, string, string) (bool, string, error) {
			return false, "", errors.New("no docker")
		}, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := guardWorktree(t, "", guardedFile)
			deps, sum := guardDeps(tt.tests)
			findings, _, err := scanMutants(context.Background(), deps, w, sum.StartedAt, nfr1BuildBudget, nil, nil, maxMutantsPerScan)
			if err != nil {
				t.Fatal(err)
			}
			if len(findings) != tt.want {
				t.Fatalf("findings = %+v, want %d", findings, tt.want)
			}
			got, err := os.ReadFile(filepath.Join(w.Dir, "extra.go"))
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != guardedFile {
				t.Fatalf("extra.go = %q, want the file restored byte for byte", got)
			}
		})
	}
}

// TestMutantScanProbesEveryGuardTheDiffAdds probes a diff that adds as many
// guards as one scan may try: the cap lets all of them through, and a larger
// diff is cut by maxMutantsPerScan in the test below.
func TestMutantScanProbesEveryGuardTheDiffAdds(t *testing.T) {
	const guards = maxMutantsPerScan
	var src strings.Builder
	src.WriteString("package x\n")
	for i := range guards {
		fmt.Fprintf(&src, "\nfunc f%d(err error) error {\n\tif err != nil {\n\t\treturn err\n\t}\n\treturn nil\n}\n", i)
	}
	w := guardWorktree(t, "", src.String())
	calls := 0
	deps, sum := guardDeps(func(context.Context, string, string) (bool, string, error) {
		calls++
		return true, "", nil
	})

	findings, unprobed, err := scanMutants(context.Background(), deps, w, sum.StartedAt, nfr1BuildBudget, nil, nil, maxMutantsPerScan)
	untested := len(unprobed)
	if err != nil {
		t.Fatal(err)
	}
	if calls != guards {
		t.Fatalf("probed %d guards, want all %d the diff adds", calls, guards)
	}
	if untested != 0 {
		t.Fatalf("untested = %d, want 0: the budget lasted for every guard", untested)
	}
	if len(findings) != 0 {
		t.Fatalf("findings = %+v, want none: every probe was covered", findings)
	}
}

// TestMutantScanProbesInPathThenSourceOrder is AC2: a scan stopped part-way
// probes the same guards first for the same diff, so the order is the paths'
// and then each file's own source order.
func TestMutantScanProbesInPathThenSourceOrder(t *testing.T) {
	const first = "package x\n\nfunc a1(err error) error {\n\tif err != nil {\n\t\treturn err\n\t}\n\treturn nil\n}\n\nfunc a2(err error) error {\n\tif err != nil {\n\t\treturn err\n\t}\n\treturn nil\n}\n"
	const second = "package x\n\nfunc b1(err error) error {\n\tif err != nil {\n\t\treturn err\n\t}\n\treturn nil\n}\n\nfunc b2(err error) error {\n\tif err != nil {\n\t\treturn err\n\t}\n\treturn nil\n}\n"
	w := guardWorktree(t, "", "")
	for name, src := range map[string]string{"b.go": second, "a.go": first} {
		if err := os.WriteFile(filepath.Join(w.Dir, name), []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var probed []string
	deps, sum := guardDeps(func(_ context.Context, dir, _ string) (bool, string, error) {
		for _, name := range []string{"a.go", "b.go"} {
			body, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil {
				return false, "", err
			}
			if i := strings.Index(string(body), "false && ("); i >= 0 {
				line := strings.Count(string(body[:i]), "\n") + 1
				probed = append(probed, fmt.Sprintf("%s:%d", name, line))
				break
			}
		}
		return true, "", nil
	})

	if _, _, err := scanMutants(context.Background(), deps, w, sum.StartedAt, nfr1BuildBudget, nil, nil, maxMutantsPerScan); err != nil {
		t.Fatal(err)
	}
	if want := []string{"a.go:4", "a.go:11", "b.go:4", "b.go:11"}; !slices.Equal(probed, want) {
		t.Fatalf("probed %v, want %v: path order, then each file's own source order", probed, want)
	}
}

// TestMutantScanStopsOnBudgetAndCountsTheGuardsItLeft is AC3: the scan stops
// when the stage's budget runs out and reports how many guards it left; the
// run logs that count once, after the build stage's scan.
func TestMutantScanStopsOnBudgetAndCountsTheGuardsItLeft(t *testing.T) {
	const guards = 4
	var src strings.Builder
	src.WriteString("package x\n")
	for i := range guards {
		fmt.Fprintf(&src, "\nfunc f%d(err error) error {\n\tif err != nil {\n\t\treturn err\n\t}\n\treturn nil\n}\n", i)
	}
	w := guardWorktree(t, "", src.String())
	now := time.Now()
	calls := 0
	deps := BuildDeps{
		// Each probe spends half the stage's budget, so the scan reaches two
		// of the four guards and the others find the budget spent.
		PackageTests: func(context.Context, string, string) (bool, string, error) {
			calls++
			now = now.Add(nfr1BuildBudget / 2)
			return true, "", nil
		},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now:    func() time.Time { return now },
	}

	findings, unprobed, err := scanMutants(context.Background(), deps, w, now, nfr1BuildBudget, nil, nil, maxMutantsPerScan)
	untested := len(unprobed)
	if err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("probed %d guards, want the 2 the budget lasted for", calls)
	}
	if untested != 2 {
		t.Fatalf("untested = %d, want the 2 guards the budget left", untested)
	}
	if len(findings) != 0 {
		t.Fatalf("findings = %+v, want none: every probe was covered", findings)
	}
}

// TestMutantScanSettlesOnlyTheGuardsATestCovers covers the set a
// later scan shares: a covered guard is settled and not probed again, while a
// finding and a guard the budget left stay unsettled so the next scan
// re-probes it.
func TestMutantScanSettlesOnlyTheGuardsATestCovers(t *testing.T) {
	const guards = 3
	var src strings.Builder
	src.WriteString("package x\n")
	for i := range guards {
		fmt.Fprintf(&src, "\nfunc f%d(e%d error) error {\n\tif e%d != nil {\n\t\treturn e%d\n\t}\n\treturn nil\n}\n", i, i, i, i)
	}
	w := guardWorktree(t, "", src.String())
	now := time.Now()
	calls := 0
	deps := BuildDeps{
		// The first probe finds the guard uncovered, the second covered, and
		// together they spend the budget, so the third guard is left.
		PackageTests: func(context.Context, string, string) (bool, string, error) {
			calls++
			now = now.Add(nfr1BuildBudget / 2)
			return calls > 1, "", nil
		},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now:    func() time.Time { return now },
	}
	settled := make(map[string]bool)

	findings, unprobed, err := scanMutants(context.Background(), deps, w, now, nfr1BuildBudget, settled, nil, maxMutantsPerScan)
	untested := len(unprobed)
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 1 || untested != 1 || len(settled) != 1 {
		t.Fatalf("findings = %+v, untested = %d, settled = %d, want 1 finding, 1 untested, 1 settled", findings, untested, len(settled))
	}
	if settled[findings[0].key] || settled[unprobed[0].key] {
		t.Fatalf("settled = %v, want the finding and the unprobed guard left for a later scan to probe", settled)
	}

	calls = 0
	if _, _, err := scanMutants(context.Background(), deps, w, now, nfr1BuildBudget*4, settled, nil, maxMutantsPerScan); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("second scan probed %d guards, want the earlier finding and the guard the budget left", calls)
	}
}

func TestMutantScanProbesNothingOnceTheBudgetIsSpent(t *testing.T) {
	w := guardWorktree(t, "", guardedFile)
	calls := 0
	deps, sum := guardDeps(func(context.Context, string, string) (bool, string, error) {
		calls++
		return false, "", nil
	})
	sum.StartedAt = time.Now().Add(-nfr1BuildBudget - time.Minute)

	findings, unprobed, err := scanMutants(context.Background(), deps, w, sum.StartedAt, nfr1BuildBudget, nil, nil, maxMutantsPerScan)
	untested := len(unprobed)
	if err != nil {
		t.Fatal(err)
	}
	if calls != 0 || len(findings) != 0 {
		t.Fatalf("probed %d guards and found %+v, want neither: the budget was spent", calls, findings)
	}
	if untested != 1 {
		t.Fatalf("untested = %d, want the 1 guard the diff adds", untested)
	}
}

func TestMutantScanReadsOnlyAddedLinesAndSourceFiles(t *testing.T) {
	// base.go's guard is committed, so the diff adds none of its lines; the
	// added file is a test file, which a probe has nothing to say about.
	w := guardWorktree(t, guardedFile, "")
	const testFile = "package x\n\nfunc TestF(t *testing.T) error {\n\tif err := f(nil); err != nil {\n\t\treturn err\n\t}\n\treturn nil\n}\n"
	if err := os.WriteFile(filepath.Join(w.Dir, "extra_test.go"), []byte(testFile), 0o600); err != nil {
		t.Fatal(err)
	}
	calls := 0
	deps, sum := guardDeps(func(context.Context, string, string) (bool, string, error) {
		calls++
		return false, "", nil
	})

	findings, _, err := scanMutants(context.Background(), deps, w, sum.StartedAt, nfr1BuildBudget, nil, nil, maxMutantsPerScan)
	if err != nil {
		t.Fatal(err)
	}
	if calls != 0 || len(findings) != 0 {
		t.Fatalf("probed %d guards and found %+v, want neither: nothing the diff added is a guard", calls, findings)
	}
}

// TestMutantScanKeepsAFindingsKeyUnsettledWhenAnotherGuardSharesIt covers two
// guards in one file with the same header, which share a key: one covered must
// not settle the other's finding, or the re-scan would never re-probe it.
func TestMutantScanKeepsAFindingsKeyUnsettledWhenAnotherGuardSharesIt(t *testing.T) {
	const src = "package x\n\nfunc a(err error) error {\n\tif err != nil {\n\t\treturn err\n\t}\n\treturn nil\n}\n\nfunc b(err error) error {\n\tif err != nil {\n\t\treturn err\n\t}\n\treturn nil\n}\n"
	w := guardWorktree(t, "", src)
	calls := 0
	deps, sum := guardDeps(func(context.Context, string, string) (bool, string, error) {
		calls++
		return calls > 1, "", nil // the first guard is uncovered, the second covered
	})
	settled := make(map[string]bool)

	findings, _, err := scanMutants(context.Background(), deps, w, sum.StartedAt, nfr1BuildBudget, settled, nil, maxMutantsPerScan)
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 1 || settled[findings[0].key] {
		t.Fatalf("findings = %+v, settled = %v, want the finding's shared key left unsettled", findings, settled)
	}
}

// webGuardedFile is a TypeScript source with a braceless guard, a throwing one
// and one with an else, whose first guard follows a two-byte and a four-byte
// character so its offsets only come out right in bytes.
const webGuardedFile = "export function f(a: string, b?: number) {\n" +
	"  const s = \"é😀\"; if (!a) return s;\n" +
	"  if (b === undefined)\n" +
	"    throw new Error(\"no b\");\n" +
	"  if (a === \"x\") { return a; } else { return s; }\n" +
	"  return a;\n" +
	"}\n"

// webWorktree is a worktree that adds the web sources in files.
func webWorktree(t *testing.T, files map[string]string) Worktree {
	t.Helper()
	w := guardWorktree(t, "", "")
	for name, src := range files {
		if err := os.MkdirAll(filepath.Join(w.Dir, filepath.Dir(name)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(w.Dir, name), []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return w
}

// oneWebGuard is a discovery answer naming the first guard of webGuardedFile.
const oneWebGuard = `[{"file":"web/src/f.ts","line":2,"header":"if (!a)","cond":[1,2]}]`

// bunRunSummary is the line bun test ends a run that ran tests with.
const bunRunSummary = " 3 pass\n 0 fail\nRan 3 tests across 1 file. [2.00ms]\n"

// bunInWorktree is a WebBunRunner that runs the host's bun in dir's web
// directory, where the test links the repository's own node_modules: the
// TypeScript compiler the container would use. tests answers a `bun test`.
func bunInWorktree(tests func(dir string) (output string, failed bool)) WebBunRunner {
	return func(ctx context.Context, dir string, args ...string) (string, string, bool, error) {
		if args[0] == "test" {
			out, failed := tests(dir)
			return "", out, failed, nil
		}
		cmd := exec.CommandContext(ctx, "bun", args...)
		cmd.Dir = filepath.Join(dir, webDir)
		out, err := cmd.Output()
		return string(out), "", err != nil, nil
	}
}

// requireWebCompiler skips a test that needs bun and the TypeScript compiler
// installed in web, and links that compiler into the web directory of the
// worktree dir.
func requireWebCompiler(t *testing.T, dir string) {
	t.Helper()
	if _, err := exec.LookPath("bun"); err != nil {
		t.Skip("bun is not installed")
	}
	_, file, _, _ := runtime.Caller(0)
	modules := filepath.Join(filepath.Dir(file), "..", "..", webDir, "node_modules")
	if _, err := os.Stat(filepath.Join(modules, "typescript")); err != nil {
		t.Skip("web's dependencies are not installed")
	}
	if err := os.MkdirAll(filepath.Join(dir, webDir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(modules, filepath.Join(dir, webDir, "node_modules")); err != nil {
		t.Fatal(err)
	}
}

func TestMutantScanBreaksEachTypeScriptGuardTheDiffAddsAtTheCompilersOffsets(t *testing.T) {
	const name = webDir + "/src/f.ts"
	w := webWorktree(t, map[string]string{name: webGuardedFile})
	requireWebCompiler(t, w.Dir)
	var broken []string
	deps, sum := guardDeps(nil)
	deps.WebBun = bunInWorktree(func(dir string) (string, bool) {
		src, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Error(err)
		}
		broken = append(broken, string(src))
		return bunRunSummary, false
	})

	findings, unprobed, err := scanMutants(context.Background(), deps, w, sum.StartedAt, nfr1BuildBudget, nil, nil, maxMutantsPerScan)
	untested := len(unprobed)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		strings.Replace(webGuardedFile, "if (!a)", "if (false && (!a))", 1),
		strings.Replace(webGuardedFile, "if (b === undefined)", "if (false && (b === undefined))", 1),
	}
	if !slices.Equal(broken, want) {
		t.Fatalf("probed %q, want the two guards without an else, each broken in turn", broken)
	}
	if untested != 0 || len(findings) != 2 {
		t.Fatalf("findings = %+v, untested = %d, want both guards reported: every test passed with them broken", findings, untested)
	}
	if want := "guard at " + name + ":2 can be removed and every test in web still passes"; findings[0].text != want {
		t.Fatalf("finding = %q, want %q", findings[0].text, want)
	}
	got, err := os.ReadFile(filepath.Join(w.Dir, name))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != webGuardedFile {
		t.Fatalf("%s = %q, want the file restored byte for byte", name, got)
	}
}

func TestMutantScanReadsOnlyTheTypeScriptLinesTheDiffAdds(t *testing.T) {
	const name = webDir + "/src/f.ts"
	const committed = "export function f(n: number) {\n  if (n < 0) return;\n}\n"
	repo := initRepo(t)
	if err := os.MkdirAll(filepath.Join(repo, webDir, "src"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, name), []byte(committed), 0o600); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", name)
	mustGit(t, repo, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "web")
	w, err := AddWorktree(context.Background(), repo, filepath.Join(t.TempDir(), "wt"), "wingman/t-1-1-1")
	if err != nil {
		t.Fatal(err)
	}
	requireWebCompiler(t, w.Dir)
	added := committed + "export function g(n: number) {\n  if (n > 0) return;\n}\n"
	if err := os.WriteFile(filepath.Join(w.Dir, name), []byte(added), 0o600); err != nil {
		t.Fatal(err)
	}
	deps, sum := guardDeps(nil)
	probes := 0
	deps.WebBun = bunInWorktree(func(string) (string, bool) { probes++; return bunRunSummary, true })

	if _, _, err := scanMutants(context.Background(), deps, w, sum.StartedAt, nfr1BuildBudget, nil, nil, maxMutantsPerScan); err != nil {
		t.Fatal(err)
	}
	if probes != 1 {
		t.Fatalf("probed %d guards, want the one the diff adds", probes)
	}
}

func TestIsWebSourceTakesOnlyTypeScriptSourceUnderWeb(t *testing.T) {
	tests := map[string]bool{
		"web/src/a.ts":         true,
		"web/src/a.tsx":        true,
		"web/src/a.test.ts":    false,
		"web/src/a.test.tsx":   false,
		"web/src/a.spec.ts":    false,
		"web/src/types.d.ts":   false,
		"web/src/a.js":         false,
		"web/src/a.css":        false,
		"tools/shots/main.ts":  false,
		"webx/src/a.ts":        false,
		"internal/runner/a.go": false,
	}
	for name, want := range tests {
		if got := isWebSource(name); got != want {
			t.Errorf("isWebSource(%q) = %v, want %v", name, got, want)
		}
	}
}

// TestMutantScanProbesNoWebGuardWithoutAWebRunner covers a build with no checks
// container: the host never reads or tests a web source, and the Go guards are
// still probed.
func TestMutantScanProbesNoWebGuardWithoutAWebRunner(t *testing.T) {
	w := webWorktree(t, map[string]string{webDir + "/src/f.ts": webGuardedFile, "extra.go": guardedFile})
	var pkgs []string
	deps, sum := guardDeps(func(_ context.Context, _, pkg string) (bool, string, error) {
		pkgs = append(pkgs, pkg)
		return false, "", nil
	})

	if _, _, err := scanMutants(context.Background(), deps, w, sum.StartedAt, nfr1BuildBudget, nil, nil, maxMutantsPerScan); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(pkgs, []string{"."}) {
		t.Fatalf("probed %v, want the Go guard alone", pkgs)
	}
}

// TestMutantScanProbesNoGoGuardWithoutAPackageTestRunner is the converse: a
// build that can run only the web tests reads its web sources and probes no Go
// guard.
func TestMutantScanProbesNoGoGuardWithoutAPackageTestRunner(t *testing.T) {
	w := webWorktree(t, map[string]string{webDir + "/src/f.ts": webGuardedFile, "extra.go": guardedFile})
	var runs [][]string
	deps, sum := guardDeps(nil)
	deps.WebBun = func(_ context.Context, _ string, args ...string) (string, string, bool, error) {
		runs = append(runs, args[2:])
		return "[]", "", false, nil
	}

	if _, _, err := scanMutants(context.Background(), deps, w, sum.StartedAt, nfr1BuildBudget, nil, nil, maxMutantsPerScan); err != nil {
		t.Fatal(err)
	}
	if want := [][]string{{webDir + "/src/f.ts"}}; !slices.EqualFunc(runs, want, slices.Equal) {
		t.Fatalf("the compiler was given %v, want the one web source", runs)
	}
}

// TestMutantScanReadsWebGuardsInOneRunWithTheEmbeddedScript pins what the
// container is asked to run: bun evaluating the embedded script over exactly
// the web sources the diff changed, test files and declaration files left out.
func TestMutantScanReadsWebGuardsInOneRunWithTheEmbeddedScript(t *testing.T) {
	files := map[string]string{}
	for _, name := range []string{"web/src/a.ts", "web/src/b.tsx", "web/src/a.test.ts", "web/src/a.spec.tsx", "web/src/types.d.ts"} {
		files[name] = webGuardedFile
	}
	w := webWorktree(t, files)
	var runs [][]string
	deps, sum := guardDeps(nil)
	deps.WebBun = func(_ context.Context, dir string, args ...string) (string, string, bool, error) {
		if dir != w.Dir {
			t.Errorf("web run in %q, want the worktree %q", dir, w.Dir)
		}
		runs = append(runs, args)
		return "[]", "", false, nil
	}

	if _, _, err := scanMutants(context.Background(), deps, w, sum.StartedAt, nfr1BuildBudget, nil, nil, maxMutantsPerScan); err != nil {
		t.Fatal(err)
	}
	want := [][]string{{"-e", guardsScript, "web/src/a.ts", "web/src/b.tsx"}}
	if !slices.EqualFunc(runs, want, slices.Equal) {
		t.Fatalf("web runs = %q, want one evaluating the script over %v", runs, want[0][2:])
	}
}

// TestMutantScanReadsNoWebGuardFromARunThatCannotBeTrusted covers the answers
// that are not guards inside the files the run was given: each is dropped, and
// a failing run is logged, never probed and never reported.
func TestMutantScanReadsNoWebGuardFromARunThatCannotBeTrusted(t *testing.T) {
	const name = webDir + "/src/f.ts"
	tests := []struct {
		name   string
		stdout string
		failed bool
		err    error
		reason string
	}{
		{"a failing run", oneWebGuard, true, nil, "web-run"},
		{"a run that cannot start", oneWebGuard, false, errors.New("no docker"), "web-run"},
		{"output that is not JSON", "oops", false, nil, "web-output"},
		{"a guard in a file it was not given", `[{"file":"web/src/other.ts","line":2,"header":"if (x)","cond":[1,2]}]`, false, nil, ""},
		{"a guard on a line the diff did not add", `[{"file":"web/src/f.ts","line":99,"header":"if (x)","cond":[1,2]}]`, false, nil, ""},
		{"a condition past the end of the file", `[{"file":"web/src/f.ts","line":2,"header":"if (x)","cond":[1,100000]}]`, false, nil, ""},
		{"an empty condition", `[{"file":"web/src/f.ts","line":2,"header":"if (x)","cond":[5,5]}]`, false, nil, ""},
		{"a negative offset", `[{"file":"web/src/f.ts","line":2,"header":"if (x)","cond":[-1,5]}]`, false, nil, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := webWorktree(t, map[string]string{name: webGuardedFile})
			var logs strings.Builder
			deps, sum := guardDeps(nil)
			deps.Logger = slog.New(slog.NewTextHandler(&logs, nil))
			probes := 0
			deps.WebBun = func(_ context.Context, _ string, args ...string) (string, string, bool, error) {
				if args[0] == "test" {
					probes++
					return "", bunRunSummary, false, nil
				}
				return tt.stdout, "", tt.failed, tt.err
			}

			findings, unprobed, err := scanMutants(context.Background(), deps, w, sum.StartedAt, nfr1BuildBudget, nil, nil, maxMutantsPerScan)
			untested := len(unprobed)
			if err != nil {
				t.Fatal(err)
			}
			if probes != 0 || len(findings) != 0 || untested != 0 {
				t.Fatalf("probed %d, found %+v, left %d, want none of it", probes, findings, untested)
			}
			if tt.reason != "" && !strings.Contains(logs.String(), "reason="+tt.reason) {
				t.Fatalf("logs = %q, want reason=%s", logs.String(), tt.reason)
			}
		})
	}
}

// TestMutantScanAcceptsAConditionSpanningTheWholeFile pins the offsets the run
// may answer with at both ends: a condition from the first byte to the last is
// inside the file.
func TestMutantScanAcceptsAConditionSpanningTheWholeFile(t *testing.T) {
	const name = webDir + "/src/f.ts"
	w := webWorktree(t, map[string]string{name: webGuardedFile})
	deps, sum := guardDeps(nil)
	deps.WebBun = func(_ context.Context, _ string, args ...string) (string, string, bool, error) {
		if args[0] == "test" {
			return "", bunRunSummary, false, nil
		}
		return fmt.Sprintf(`[{"file":%q,"line":2,"header":"if (!a)","cond":[0,%d]}]`, name, len(webGuardedFile)), "", false, nil
	}

	findings, _, err := scanMutants(context.Background(), deps, w, sum.StartedAt, nfr1BuildBudget, nil, nil, maxMutantsPerScan)
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 1 {
		t.Fatalf("findings = %+v, want the one guard whose condition spans the file", findings)
	}
}

// TestMutantScanDoesNotReadWebGuardsOnceTheBudgetIsSpent keeps the discovery
// run inside the stage that owns it, including the instant its budget is
// exactly spent.
func TestMutantScanDoesNotReadWebGuardsOnceTheBudgetIsSpent(t *testing.T) {
	tests := []struct {
		name    string
		elapsed time.Duration
	}{
		{"a budget spent a minute ago", nfr1BuildBudget + time.Minute},
		{"a budget spent this instant", nfr1BuildBudget},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := webWorktree(t, map[string]string{webDir + "/src/f.ts": webGuardedFile})
			deps, sum := guardDeps(nil)
			now := time.Now()
			deps.Now = func() time.Time { return now }
			sum.StartedAt = now.Add(-tt.elapsed)
			runs := 0
			deps.WebBun = func(context.Context, string, ...string) (string, string, bool, error) {
				runs++
				return "[]", "", false, nil
			}

			if _, _, err := scanMutants(context.Background(), deps, w, sum.StartedAt, nfr1BuildBudget, nil, nil, maxMutantsPerScan); err != nil {
				t.Fatal(err)
			}
			if runs != 0 {
				t.Fatalf("web ran %d times, want none: the budget was spent", runs)
			}
		})
	}
}

// TestMutantScanLogsNoWebSkipWhenNoWebSourceChanged keeps a spent budget from
// being logged as a skipped web read when there was no web source to read.
func TestMutantScanLogsNoWebSkipWhenNoWebSourceChanged(t *testing.T) {
	w := guardWorktree(t, "", guardedFile)
	deps, sum := guardDeps(func(context.Context, string, string) (bool, string, error) { return true, "", nil })
	var logs strings.Builder
	deps.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	deps.WebBun = func(context.Context, string, ...string) (string, string, bool, error) {
		t.Error("web ran for a diff that changes no web source")
		return "[]", "", false, nil
	}
	sum.StartedAt = time.Now().Add(-nfr1BuildBudget - time.Minute)

	if _, _, err := scanMutants(context.Background(), deps, w, sum.StartedAt, nfr1BuildBudget, nil, nil, maxMutantsPerScan); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(logs.String(), "guardScanSkipped") {
		t.Fatalf("logs = %q, want no skipped web read", logs.String())
	}
}

// TestMutantScanReadsATypeScriptProbeAsAFindingOnlyWhenTestsRan covers the bun
// answers: a red run proves a test caught the break, a green one that ran
// tests is a finding, and a green one that shows no test ran is neither.
func TestMutantScanReadsATypeScriptProbeAsAFindingOnlyWhenTestsRan(t *testing.T) {
	const name = webDir + "/src/f.ts"
	tests := []struct {
		name   string
		out    string
		failed bool
		err    error
		want   int
		reason string
	}{
		{"every test passes", bunRunSummary, false, nil, 1, ""},
		{"a test fails", "(fail) t [1.00ms]\n 2 pass\n 1 fail\nRan 3 tests across 1 file.\n", true, nil, 0, ""},
		{"a green run with no summary", "", false, nil, 0, "no-tests"},
		{"a green run that ran no test", "Ran 0 tests across 0 files.\n", false, nil, 0, "no-tests"},
		{"a red run with no summary", "error: 0 test files matching\n", true, nil, 0, "no-tests"},
		{"a failing test whose output mentions a failed build", "(fail) t [1.00ms]\n[build failed]\nRan 1 test across 1 file.\n", true, nil, 0, ""},
		{"a red run that failed no test", " 0 pass\n 1 fail\n 1 error\nRan 1 test across 1 file.\n", true, nil, 0, "no-test-failure"},
		{"the runner errors", "", false, errors.New("no docker"), 0, "runner"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := webWorktree(t, map[string]string{name: webGuardedFile})
			var logs strings.Builder
			deps, sum := guardDeps(nil)
			deps.Logger = slog.New(slog.NewTextHandler(&logs, nil))
			deps.WebBun = func(_ context.Context, _ string, args ...string) (string, string, bool, error) {
				if args[0] == "test" {
					return "", tt.out, tt.failed, tt.err
				}
				return oneWebGuard, "", false, nil
			}
			settled := map[string]bool{}

			findings, unprobed, err := scanMutants(context.Background(), deps, w, sum.StartedAt, nfr1BuildBudget, settled, nil, maxMutantsPerScan)
			if err != nil {
				t.Fatal(err)
			}
			if len(findings) != tt.want {
				t.Fatalf("findings = %+v, want %d", findings, tt.want)
			}
			if tt.reason != "" {
				if !strings.Contains(logs.String(), "reason="+tt.reason) || len(unprobed) != 1 || len(settled) != 0 {
					t.Fatalf("logs = %q, unprobed = %d, settled = %d, want reason=%s, one unprobed guard and nothing settled", logs.String(), len(unprobed), len(settled), tt.reason)
				}
			} else if len(unprobed) != 0 || strings.Contains(logs.String(), "guardProbeFailed") {
				t.Fatalf("logs = %q, unprobed = %d, want a probe that ran", logs.String(), len(unprobed))
			}
			got, err := os.ReadFile(filepath.Join(w.Dir, name))
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != webGuardedFile {
				t.Fatalf("%s = %q, want the file restored byte for byte", name, got)
			}
		})
	}
}

// TestMutantScanBoundsTheWebGuardReadByWhatTheBudgetLeaves pins the deadline of
// the discovery run: a minute at most, and less when the scan's budget leaves
// less.
func TestMutantScanBoundsTheWebGuardReadByWhatTheBudgetLeaves(t *testing.T) {
	tests := []struct {
		name   string
		budget time.Duration
		want   time.Duration
	}{
		{"a budget with plenty left", nfr1BuildBudget, time.Minute},
		{"a budget with twenty seconds left", 20 * time.Second, 20 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := webWorktree(t, map[string]string{webDir + "/src/f.ts": webGuardedFile})
			deps, sum := guardDeps(nil)
			var left time.Duration
			deps.WebBun = func(ctx context.Context, _ string, _ ...string) (string, string, bool, error) {
				deadline, ok := ctx.Deadline()
				if !ok {
					t.Error("the web discovery run has no deadline")
				}
				left = time.Until(deadline)
				return "[]", "", false, nil
			}

			if _, _, err := scanMutants(context.Background(), deps, w, sum.StartedAt, tt.budget, nil, nil, maxMutantsPerScan); err != nil {
				t.Fatal(err)
			}
			if left > tt.want || left < tt.want-5*time.Second {
				t.Fatalf("discovery had %s, want about %s", left, tt.want)
			}
		})
	}
}

// webProject is a worktree whose web directory holds f.ts, with its guard on
// line 2, and the test files in tests, with the repository's TypeScript
// compiler linked in.
func webProject(t *testing.T, source string, tests map[string]string) Worktree {
	t.Helper()
	files := map[string]string{webDir + "/src/f.ts": source}
	for name, src := range tests {
		files[webDir+"/src/"+name] = src
	}
	w := webWorktree(t, files)
	requireWebCompiler(t, w.Dir)
	return w
}

// realBun is a WebBunRunner that runs the host's bun in the worktree's web
// directory with the arguments it is given, for discovery and for the tests alike.
func realBun() WebBunRunner {
	return func(ctx context.Context, dir string, args ...string) (string, string, bool, error) {
		var stdout, stderr strings.Builder
		cmd := exec.CommandContext(ctx, "bun", args...)
		cmd.Dir, cmd.Stdout, cmd.Stderr = filepath.Join(dir, webDir), &stdout, &stderr
		err := cmd.Run()
		return stdout.String(), stderr.String(), err != nil, nil
	}
}

const (
	guardSource = "export function f(a: string) {\n  if (!a) return \"empty\";\n  return a;\n}\n"
	// missTest never reaches the guard, so no test covers it.
	missTest = "import { expect, test } from \"bun:test\";\nimport { f } from \"./f\";\ntest(\"f\", () => { expect(f(\"x\")).toBe(\"x\"); });\n"
	// hitTest reaches the guard, so breaking it fails this test.
	hitTest = "import { expect, test } from \"bun:test\";\nimport { f } from \"./f\";\ntest(\"f\", () => { expect(f(\"\")).toBe(\"empty\"); });\n"
)

// leakTest is a test file that replaces mocked's module and reads read's.
func leakTest(mocked, read string) string {
	return fmt.Sprintf("import { expect, mock, test } from \"bun:test\";\nmock.module(\"./%s\", () => ({ %[1]s: 2 }));\n"+
		"const { %[2]s } = await import(\"./%[2]s\");\ntest(\"%[2]s\", () => { expect(%[2]s).toBe(1); });\n", mocked, read)
}

func TestMutantScanRunsTheRealWebTestsAndReadsTheirAnswerPerGuard(t *testing.T) {
	tests := []struct {
		name      string
		tests     map[string]string
		findings  int
		unprobed  int
		wantInLog string
	}{
		{"a test never reaches the guard", map[string]string{"f.test.ts": missTest}, 1, 0, ""},
		{"a test reaches the guard", map[string]string{"f.test.ts": hitTest}, 0, 0, ""},
		{"no test exists", nil, 0, 1, "reason=no-tests"},
		// Each of a and b replaces the module the other reads, so in one process
		// whichever runs second fails, broken guard or not.
		{"no test reaches the guard and one file's mock breaks another", map[string]string{
			"f.test.ts": missTest, "m.ts": "export const m = 1;\n", "n.ts": "export const n = 1;\n",
			"a.test.ts": leakTest("m", "n"), "b.test.ts": leakTest("n", "m"),
		}, 1, 0, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := webProject(t, guardSource, tt.tests)
			var logs strings.Builder
			deps, sum := guardDeps(nil)
			deps.Logger = slog.New(slog.NewTextHandler(&logs, nil))
			deps.WebBun = realBun()

			findings, unprobed, err := scanMutants(context.Background(), deps, w, sum.StartedAt, nfr1BuildBudget, nil, nil, maxMutantsPerScan)
			if err != nil {
				t.Fatal(err)
			}
			if len(findings) != tt.findings || len(unprobed) != tt.unprobed || !strings.Contains(logs.String(), tt.wantInLog) {
				t.Fatalf("findings = %+v, unprobed = %d, logs = %q, want %d findings, %d unprobed and %q", findings, len(unprobed), logs.String(), tt.findings, tt.unprobed, tt.wantInLog)
			}
		})
	}
}

// TestMutantScanReadsABreakThatLeavesTheFileUnparsableAsUnprobed breaks the guard
// at offsets that make the mutation a syntax error, as a wrong offset would:
// bun fails the run without failing a test, which proves nothing.
func TestMutantScanReadsABreakThatLeavesTheFileUnparsableAsUnprobed(t *testing.T) {
	w := webProject(t, guardSource, map[string]string{"f.test.ts": hitTest})
	start := strings.Index(guardSource, "return")
	discovery := fmt.Sprintf(`[{"file":"web/src/f.ts","line":2,"header":"if (!a)","cond":[%d,%d]}]`, start, start+6)
	real := realBun()
	deps, sum := guardDeps(nil)
	deps.WebBun = func(ctx context.Context, dir string, args ...string) (string, string, bool, error) {
		if args[0] == "test" {
			return real(ctx, dir, args...)
		}
		return discovery, "", false, nil
	}

	findings, unprobed, err := scanMutants(context.Background(), deps, w, sum.StartedAt, nfr1BuildBudget, nil, nil, maxMutantsPerScan)
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 0 || len(unprobed) != 1 {
		t.Fatalf("findings = %+v, unprobed = %d, want the guard left without a verdict, not covered", findings, len(unprobed))
	}
}

func TestMutantScanSkipsAWebSourceThatIsNotValidUTF8(t *testing.T) {
	w := webProject(t, "// \xff\n"+guardSource, map[string]string{"f.test.ts": hitTest})
	var logs strings.Builder
	deps, sum := guardDeps(nil)
	deps.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	deps.WebBun = func(context.Context, string, ...string) (string, string, bool, error) {
		t.Error("bun ran for a source whose offsets cannot be trusted")
		return "", "", false, nil
	}

	findings, unprobed, err := scanMutants(context.Background(), deps, w, sum.StartedAt, nfr1BuildBudget, nil, nil, maxMutantsPerScan)
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 0 || len(unprobed) != 0 || !strings.Contains(logs.String(), "reason=not-utf8") {
		t.Fatalf("findings = %+v, unprobed = %d, logs = %q, want the file skipped as not-utf8", findings, len(unprobed), logs.String())
	}
}

// TestMutantScanCountsLinesTheWayGitDoes covers the separators git does not
// break a line on: U+2028 and a lone carriage return sit in line 1, so the
// guard is on line 3.
func TestMutantScanCountsLinesTheWayGitDoes(t *testing.T) {
	const source = "const s = \"a\u2028b\r\";\nexport function f(a: string) {\n  if (!a) return s;\n  return a;\n}\n"
	w := webProject(t, source, nil)
	deps, sum := guardDeps(nil)
	deps.WebBun = bunInWorktree(func(string) (string, bool) { return bunRunSummary, false })

	findings, _, err := scanMutants(context.Background(), deps, w, sum.StartedAt, nfr1BuildBudget, nil, nil, maxMutantsPerScan)
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 1 || !strings.Contains(findings[0].text, "f.ts:3 ") {
		t.Fatalf("findings = %+v, want the guard on line 3", findings)
	}
}

// TestMutantScanReadsTheFilesAroundOneTheContainerCannotRead covers a symlink
// whose target the container lacks: the guard in the readable file is still
// found, and the link itself is never read or written on the host. The target
// holds a guard on its first line, the line the diff adds for the link, so a
// read through the link would find it.
func TestMutantScanReadsTheFilesAroundOneTheContainerCannotRead(t *testing.T) {
	const outsideSource = "if (!a) return 1;\n"
	w := webProject(t, guardSource, nil)
	outside := filepath.Join(t.TempDir(), "outside.ts")
	if err := os.WriteFile(outside, []byte(outsideSource), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(w.Dir, webDir, "src", "link.ts")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/nonexistent/host/path.ts", filepath.Join(w.Dir, webDir, "src", "dangling.ts")); err != nil {
		t.Fatal(err)
	}
	deps, sum := guardDeps(nil)
	bun := bunInWorktree(func(dir string) (string, bool) {
		if got, _ := os.ReadFile(outside); string(got) != outsideSource {
			t.Errorf("the probe wrote through a symlink: %q", got)
		}
		return bunRunSummary, false
	})
	var read []string
	deps.WebBun = func(ctx context.Context, dir string, args ...string) (string, string, bool, error) {
		if args[0] == "-e" {
			read = args[2:]
		}
		return bun(ctx, dir, args...)
	}

	findings, unprobed, err := scanMutants(context.Background(), deps, w, sum.StartedAt, nfr1BuildBudget, nil, nil, maxMutantsPerScan)
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 1 || !strings.Contains(findings[0].text, "f.ts:2 ") || len(unprobed) != 0 {
		t.Fatalf("findings = %+v, unprobed = %d, want the one guard in the regular file and none through a link", findings, len(unprobed))
	}
	if want := []string{webDir + "/src/f.ts"}; !slices.Equal(read, want) {
		t.Fatalf("the compiler was given %v, want %v: a link is never read on the host", read, want)
	}
}

// TestMutantScanReadsAMissingFileThroughTheScriptWithoutLosingTheRest runs the
// real script over a path the container cannot read next to one it can.
func TestMutantScanReadsAMissingFileThroughTheScriptWithoutLosingTheRest(t *testing.T) {
	w := webProject(t, guardSource, nil)
	cmd := exec.Command("bun", "-e", guardsScript, "web/src/missing.ts", "web/src/f.ts")
	cmd.Dir = filepath.Join(w.Dir, webDir)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("the script failed over an unreadable file: %v", err)
	}
	if !strings.Contains(string(out), `"file":"web/src/f.ts"`) {
		t.Fatalf("script output = %q, want the readable file's guard", out)
	}
}

// scriptGuardSource has a guard of each exit kind, an empty block, a guard with
// an else and a guard whose header spans lines; the guards are on lines 3, 4, 5,
// 8 and 10.
const scriptGuardSource = "export function f(xs: number[], a: string) {\n" +
	"  for (const x of xs) {\n" +
	"    if (x < 0) continue;\n" +
	"    if (x > 9) { break; }\n" +
	"    if (x === 5) { const y = x; return y; }\n" +
	"  }\n" +
	"  if (!a) {}\n" +
	"  if (a === \"x\") throw new Error(\"x\");\n" +
	"  if (a === \"y\") { return 1; } else { return 2; }\n" +
	"  if (\n" +
	"    a === \"z\"\n" +
	"  ) return 3;\n" +
	"  return 0;\n" +
	"}\n"

// TestGuardsScriptReadsEveryGuardWithItsHeaderAndCondition runs the real script:
// a return, a throw, a break and a continue each make a guard whether the body
// is braced or not, an empty block and an else do not, and each guard's header
// has its whitespace collapsed and its condition offsets cover the condition
// alone.
func TestGuardsScriptReadsEveryGuardWithItsHeaderAndCondition(t *testing.T) {
	w := webProject(t, scriptGuardSource, nil)
	cmd := exec.Command("bun", "-e", guardsScript, webDir+"/src/f.ts")
	cmd.Dir = filepath.Join(w.Dir, webDir)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("the script failed: %v", err)
	}
	var found []struct {
		Line   int
		Header string
		Cond   [2]int
	}
	if err := json.Unmarshal(out, &found); err != nil {
		t.Fatalf("script output = %q: %v", out, err)
	}
	type guardRead struct {
		line         int
		header, cond string
	}
	var got []guardRead
	for _, f := range found {
		got = append(got, guardRead{f.Line, f.Header, scriptGuardSource[f.Cond[0]:f.Cond[1]]})
	}
	want := []guardRead{
		{3, "if (x < 0)", "x < 0"},
		{4, "if (x > 9)", "x > 9"},
		{5, "if (x === 5)", "x === 5"},
		{8, `if (a === "x")`, `a === "x"`},
		{10, `if ( a === "z" )`, `a === "z"`},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("script read %+v, want %+v", got, want)
	}
}

// oneLineGuarded is a Go source whose guard is on its first line, the line the
// diff adds for a symlink to it.
const oneLineGuarded = "package x; func f(err error) error { if err != nil { return err }; return nil }\n"

func TestMutantScanDoesNotReadOrProbeThroughASymlink(t *testing.T) {
	w := guardWorktree(t, "", "")
	outside := filepath.Join(t.TempDir(), "x.go")
	if err := os.WriteFile(outside, []byte(oneLineGuarded), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(w.Dir, "linked.go")); err != nil {
		t.Fatal(err)
	}
	deps, sum := guardDeps(func(context.Context, string, string) (bool, string, error) {
		t.Error("a package's tests ran for a symlinked source")
		return false, "", nil
	})

	findings, unprobed, err := scanMutants(context.Background(), deps, w, sum.StartedAt, nfr1BuildBudget, nil, nil, maxMutantsPerScan)
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 0 || len(unprobed) != 0 {
		t.Fatalf("findings = %+v, unprobed = %+v, want the link never read as a source", findings, unprobed)
	}
	if got, _ := os.ReadFile(outside); string(got) != oneLineGuarded {
		t.Fatalf("outside file = %q, want it untouched", got)
	}
}

func TestProbeMutantRefusesASymlinkedSourceWithoutWritingThroughIt(t *testing.T) {
	w := guardWorktree(t, "", "")
	outside := filepath.Join(t.TempDir(), "x.go")
	if err := os.WriteFile(outside, []byte(guardedFile), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(w.Dir, "linked.go")); err != nil {
		t.Fatal(err)
	}
	deps, _ := guardDeps(func(context.Context, string, string) (bool, string, error) {
		t.Error("a package's tests ran for a symlinked source")
		return false, "", nil
	})
	guards, err := mutantsIn("linked.go", []byte(guardedFile), []int{4})
	if err != nil {
		t.Fatal(err)
	}

	verdict, err := probeMutant(context.Background(), deps, w, guards[0], time.Minute)
	if err != nil || verdict != mutantUnprobed {
		t.Fatalf("probeMutant = %v, %v, want the symlinked guard left unprobed", verdict, err)
	}
	if got, _ := os.ReadFile(outside); string(got) != guardedFile {
		t.Fatalf("outside file = %q, want it untouched", got)
	}
}

func TestMutantScanLeavesAGuardWhoseProbeCannotRunUnprobedAndUnsettled(t *testing.T) {
	w := guardWorktree(t, "", guardedFile)
	deps, sum := guardDeps(func(context.Context, string, string) (bool, string, error) {
		return false, "", errors.New("no docker")
	})
	settled := map[string]bool{}

	findings, unprobed, err := scanMutants(context.Background(), deps, w, sum.StartedAt, nfr1BuildBudget, settled, nil, maxMutantsPerScan)
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 0 || len(unprobed) != 1 || len(settled) != 0 {
		t.Fatalf("findings = %+v, unprobed = %d, settled = %v, want one unprobed guard and nothing settled", findings, len(unprobed), settled)
	}
}

func TestCappedBufferKeepsOnlyTheFirstBytesAndReportsEveryWrite(t *testing.T) {
	b := cappedBuffer{limit: 5}
	for _, chunk := range []string{"abc", "defgh", "ijk"} {
		if n, err := b.Write([]byte(chunk)); n != len(chunk) || err != nil {
			t.Fatalf("Write(%q) = %d, %v, want the whole chunk reported written", chunk, n, err)
		}
	}
	if b.String() != "abcde" {
		t.Fatalf("kept %q, want the first 5 bytes", b.String())
	}
}

// TestMutantScanKeepsAnUnprobedGuardsKeyUnsettledWhenAnotherGuardSharesIt is the
// same sharing for a guard left without a verdict: a covered guard with its
// key must not hide it from the next scan.
func TestMutantScanKeepsAnUnprobedGuardsKeyUnsettledWhenAnotherGuardSharesIt(t *testing.T) {
	const src = "package x\n\nfunc a(err error) error {\n\tif err != nil {\n\t\treturn err\n\t}\n\treturn nil\n}\n\nfunc b(err error) error {\n\tif err != nil {\n\t\treturn err\n\t}\n\treturn nil\n}\n"
	w := guardWorktree(t, "", src)
	calls := 0
	deps, sum := guardDeps(func(context.Context, string, string) (bool, string, error) {
		calls++
		if calls == 1 {
			return true, "", nil // the first guard is covered
		}
		return false, "", errors.New("no docker") // the second cannot be probed
	})
	settled := make(map[string]bool)

	_, unprobed, err := scanMutants(context.Background(), deps, w, sum.StartedAt, nfr1BuildBudget, settled, nil, maxMutantsPerScan)
	if err != nil {
		t.Fatal(err)
	}
	if len(unprobed) != 1 || settled[unprobed[0].key] {
		t.Fatalf("unprobed = %+v, settled = %v, want the shared key left unsettled", unprobed, settled)
	}
}

// mutantFixture is the worktree a fixture diff is read in: its base carries the
// fixture's base.go under a module of its own, and the branch adds change.go
// and the test file test names, so the scan probes the fixture's mutants with a
// real `go test`.
func mutantFixture(t *testing.T, kind, test string) Worktree {
	t.Helper()
	dir := filepath.Join("testdata", "mutants", kind)
	repo := initRepo(t)
	writeFile(t, filepath.Join(repo, "go.mod"), "module fixture\n\ngo 1.22\n")
	writeFile(t, filepath.Join(repo, "base.go"), readFixture(t, dir, "base.go"))
	mustGit(t, repo, "add", "go.mod", "base.go")
	mustGit(t, repo, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "base")
	w, err := AddWorktree(context.Background(), repo, filepath.Join(t.TempDir(), "wt"), "wingman/t-1-1-1")
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(w.Dir, "change.go"), readFixture(t, dir, "change.go"))
	writeFile(t, filepath.Join(w.Dir, "fixture_test.go"), readFixture(t, dir, test))
	return w
}

// readFixture is the contents of name under a fixture directory.
func readFixture(t *testing.T, dir, name string) string {
	t.Helper()
	src, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(src)
}

// runGoTests runs one package's tests on the host, which a fixture needs to
// prove its weak test survives a mutant and its strong test kills it.
func runGoTests(ctx context.Context, dir, pkg string) (bool, string, error) {
	cmd := exec.CommandContext(ctx, "go", "test", "-count=1", pkg)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			return false, string(out), err
		}
		// A run that exited non-zero without naming a failed test — a build or
		// vet failure — proves no test caught the mutant, so it is no verdict.
		if !strings.Contains(string(out), "--- FAIL:") {
			return false, string(out), fmt.Errorf("go test exited without a failing test: %s", out)
		}
		return true, string(out), nil
	}
	return false, string(out), nil
}

// TestMutantScanBreaksEachAddedShapeAndAStrongTestKillsIt covers every shape: each
// fixture diff adds one shape the scan breaks, and its weak test leaves the
// mutant alive so the scan reports it while its strong test kills every mutant
// the fixture adds.
func TestMutantScanBreaksEachAddedShapeAndAStrongTestKillsIt(t *testing.T) {
	tests := []struct {
		kind string
		want string
	}{
		{"call", "call c.inc() at change.go:"},
		{"element", "element 3 at change.go:"},
		{"literal", "literal \"-\" in argument 1 at change.go:"},
		{"order", "statements ch <- 1 and ch <- 2 at change.go:"},
	}
	for _, tt := range tests {
		t.Run(tt.kind, func(t *testing.T) {
			w := mutantFixture(t, tt.kind, "weak_test.go")
			deps, sum := guardDeps(runGoTests)
			findings, unprobed, err := scanMutants(context.Background(), deps, w, sum.StartedAt, nfr1BuildBudget, nil, nil, maxMutantsPerScan)
			if err != nil {
				t.Fatal(err)
			}
			if len(unprobed) != 0 {
				t.Fatalf("unprobed = %+v, want every mutant the fixture adds probed", unprobed)
			}
			if !slices.ContainsFunc(findings, func(f pendingFinding) bool { return strings.Contains(f.text, tt.want) }) {
				t.Fatalf("findings = %+v, want one naming %q: the weak test survives it", findings, tt.want)
			}
		})
		t.Run(tt.kind+" killed", func(t *testing.T) {
			w := mutantFixture(t, tt.kind, "strong_test.go")
			deps, sum := guardDeps(runGoTests)
			findings, unprobed, err := scanMutants(context.Background(), deps, w, sum.StartedAt, nfr1BuildBudget, nil, nil, maxMutantsPerScan)
			if err != nil {
				t.Fatal(err)
			}
			if len(findings) != 0 || len(unprobed) != 0 {
				t.Fatalf("findings = %+v, unprobed = %+v, want every mutant killed by the strong test", findings, unprobed)
			}
		})
	}
}

// TestMutantsInDropsACallStatementWhoseResultIsUnused covers the read behind a
// deleted call: a call the diff adds as a statement is deletable, while a call
// whose result is returned is not a statement and is left alone.
func TestMutantsInDropsACallStatementWhoseResultIsUnused(t *testing.T) {
	const src = "package x\n\nfunc f(c func()) int {\n\tc()\n\treturn 0\n}\n\nfunc g(c func() int) int {\n\treturn c()\n}\n"
	mutants, err := mutantsIn("x.go", []byte(src), []int{4, 9})
	if err != nil {
		t.Fatal(err)
	}
	if len(mutants) != 1 || mutants[0].kind != mutantCall || mutants[0].line != 4 {
		t.Fatalf("mutants = %+v, want the call statement on line 4 alone", mutants)
	}
	broken := breakMutant([]byte(src), mutants[0])
	if strings.Contains(string(broken), "c()\n\treturn") {
		t.Fatalf("broken source still holds the call:\n%s", broken)
	}
	if _, err := parser.ParseFile(token.NewFileSet(), "x.go", broken, 0); err != nil {
		t.Fatalf("broken source does not parse: %v\n%s", err, broken)
	}
}

// TestMutantsInDropsSliceAndMapElementsOnly covers the read behind a dropped
// element: every element of a slice or map literal is droppable and the literal
// still parses, while a struct literal's elements are not, since the type
// cannot be told apart without the type checker.
func TestMutantsInDropsSliceAndMapElementsOnly(t *testing.T) {
	const src = "package x\n\ntype point struct{ x, y int }\n\nvar a = []int{3, 8}\n\nvar b = map[string]int{\"a\": 1}\n\nvar c = point{1, 2}\n"
	mutants, err := mutantsIn("x.go", []byte(src), []int{5, 7, 9})
	if err != nil {
		t.Fatal(err)
	}
	if len(mutants) != 3 {
		t.Fatalf("mutants = %+v, want the two slice elements and the one map element", mutants)
	}
	for _, m := range mutants {
		if m.kind != mutantElement {
			t.Fatalf("mutant = %+v, want an element", m)
		}
		if _, err := parser.ParseFile(token.NewFileSet(), "x.go", breakMutant([]byte(src), m), 0); err != nil {
			t.Fatalf("dropping the element at %d does not parse: %v", m.line, err)
		}
	}
}

// TestMutantsInChangesOnlyLiteralArguments covers the read behind a changed
// literal: a number in an argument becomes one more, a string one with an x on
// the end, a negated number and its sign are replaced by its value plus one, and
// a unary plus and a literal that is not an argument are left alone.
func TestMutantsInChangesOnlyLiteralArguments(t *testing.T) {
	const src = "package x\n\nfunc f(s string, n int) {}\n\nfunc g(x int) {\n\tf(\"a\", 3)\n\tf(\"b\", -1)\n\tf(\"c\", +1)\n\tf(\"d\", -5)\n\tf(\"e\", -1.5)\n\tn := 5\n\t_ = n\n}\n"
	mutants, err := mutantsIn("x.go", []byte(src), []int{6, 7, 8, 9, 10})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, m := range mutants {
		if m.kind != mutantLiteral {
			continue
		}
		got = append(got, m.replacement)
		if _, err := parser.ParseFile(token.NewFileSet(), "x.go", breakMutant([]byte(src), m), 0); err != nil {
			t.Fatalf("changing the literal at %d does not parse: %v", m.line, err)
		}
	}
	if want := []string{"\"ax\"", "4", "\"bx\"", "0", "\"cx\"", "\"dx\"", "-4", "\"ex\"", "-0.5"}; !slices.Equal(got, want) {
		t.Fatalf("replacements = %v, want %v", got, want)
	}
}

// TestMutantsInSwapsOnlyOrderSensitivePairs covers the read behind a swap: two
// statements that write and read a common name swap, a case clause swaps only
// with a fallthrough neighbour, and the pair it lands last in must not leave a
// fallthrough final. Independent declarations, identical statements or clauses,
// started goroutines, a default clause and an empty clause are skipped, since no
// test could catch their swap, and so is a declaration and a use of its name,
// whose swap does not compile.
func TestMutantsInSwapsOnlyOrderSensitivePairs(t *testing.T) {
	const src = "package x\n\nfunc f(x int) int {\n\tx = 1\n\tx = x + 1\n\treturn x\n}\n\n" +
		"func d(a, b int) int {\n\tx := a\n\ty := b\n\treturn x + y\n}\n\n" +
		"func g(v int) int {\n\tswitch {\n\tcase v > 10:\n\t\treturn 1\n\tcase v > 0:\n\t\treturn 2\n\t}\n\treturn 0\n}\n\n" +
		"func h(v int) int {\n\tswitch v {\n\tcase 1:\n\t\treturn 1\n\tcase 2:\n\t\treturn 2\n\t}\n\treturn 0\n}\n\n" +
		"func j(v int) int {\n\tswitch v {\n\tcase 1:\n\t\treturn 1\n\tcase 2:\n\t\tfallthrough\n\tcase 3:\n\t\treturn 3\n\t}\n\treturn 0\n}\n\n" +
		"func k(v int) int {\n\tswitch v {\n\tcase 1:\n\t\treturn 1\n\tdefault:\n\t\tfallthrough\n\tcase 2:\n\t\treturn 2\n\t}\n\treturn 0\n}\n\n" +
		"func q(v int) int {\n\tswitch v {\n\tcase 1:\n\t\tfallthrough\n\tcase 2:\n\t\treturn 2\n\t}\n\treturn 0\n}\n\n" +
		"func m(ch chan int) {\n\tch <- 1\n\tch <- 1\n}\n\n" +
		"func s(v int) int {\n\tswitch v {\n\tcase 1:\n\tcase 2:\n\t\treturn 2\n\t}\n\treturn 0\n}\n\n" +
		"func r(a, b int) int {\n\tx := a\n\tb = x\n\treturn b\n}\n\n" +
		"func c(x int) int {\n\tx = 1\n\t// the comment stays between the swapped pair\n\tx = x + 1\n\treturn x\n}\n\n" +
		"func t(v int) int {\n\tswitch {\n\tcase v > 0:\n\t\tfallthrough\n\tcase v > 0:\n\t\tfallthrough\n\tdefault:\n\t\treturn 1\n\t}\n}\n\n" +
		"func n(a, b func()) {\n\tgo a()\n\tgo b()\n}\n"
	added := make([]int, strings.Count(src, "\n"))
	for i := range added {
		added[i] = i + 1
	}
	mutants, err := mutantsIn("x.go", []byte(src), added)
	if err != nil {
		t.Fatal(err)
	}
	var order []mutant
	for _, m := range mutants {
		if m.kind == mutantOrder {
			order = append(order, m)
		}
	}
	if len(order) != 3 {
		t.Fatalf("order mutants = %+v, want the shared-name pair, the fallthrough pair and the commented pair", order)
	}
	for _, m := range order {
		if _, err := parser.ParseFile(token.NewFileSet(), "x.go", breakMutant([]byte(src), m), 0); err != nil {
			t.Fatalf("swapping at %d does not parse: %v", m.line, err)
		}
	}
}

// TestMutantsInSwapsOnlyAPairTheDiffAddsBoth covers a pair whose first
// statement the diff left: swapping it would move a line the diff never wrote,
// so no swap is made.
func TestMutantsInSwapsOnlyAPairTheDiffAddsBoth(t *testing.T) {
	const src = "package x\n\nfunc f(x int) int {\n\tx = 1\n\tx = x + 1\n\treturn x\n}\n"
	mutants, err := mutantsIn("x.go", []byte(src), []int{5})
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(mutants, func(m mutant) bool { return m.kind == mutantOrder }) {
		t.Fatalf("mutants = %+v, want no swap of a pair the diff added only half of", mutants)
	}
}

// TestMutantScanCapsTheMutantsOneScanTries covers the cap: a diff adding more
// mutants than maxMutantsPerScan has only the first cap probed, and the rest
// are reported unprobed so the run's notes count them.
func TestMutantScanCapsTheMutantsOneScanTries(t *testing.T) {
	var src strings.Builder
	src.WriteString("package x\n")
	for i := range maxMutantsPerScan + 1 {
		fmt.Fprintf(&src, "\nfunc f%d(err error) error {\n\tif err != nil {\n\t\treturn err\n\t}\n\treturn nil\n}\n", i)
	}
	w := guardWorktree(t, "", src.String())
	calls := 0
	deps, sum := guardDeps(func(context.Context, string, string) (bool, string, error) {
		calls++
		return true, "", nil
	})

	findings, unprobed, err := scanMutants(context.Background(), deps, w, sum.StartedAt, nfr1BuildBudget, nil, nil, maxMutantsPerScan)
	if err != nil {
		t.Fatal(err)
	}
	if calls != maxMutantsPerScan {
		t.Fatalf("probed %d mutants, want the cap of %d", calls, maxMutantsPerScan)
	}
	if len(findings) != 0 || len(unprobed) != 1 {
		t.Fatalf("findings = %+v, unprobed = %d, want the one mutant past the cap left unprobed", findings, len(unprobed))
	}
}

// TestMutantsInSkipsAnElementOnALineTheDiffLeaves covers a multi-line slice
// literal whose second element the diff did not add: only the added element is
// a mutant.
func TestMutantsInSkipsAnElementOnALineTheDiffLeaves(t *testing.T) {
	const src = "package x\n\nvar a = []int{\n\t1,\n\t2,\n}\n"
	mutants, err := mutantsIn("x.go", []byte(src), []int{4})
	if err != nil {
		t.Fatal(err)
	}
	if len(mutants) != 1 || mutants[0].kind != mutantElement || mutants[0].line != 4 {
		t.Fatalf("mutants = %+v, want the element on line 4 alone", mutants)
	}

	// With both elements added, each drop keeps the literal parseable: the first
	// takes the comma after it and the last the trailing one.
	both, err := mutantsIn("x.go", []byte(src), []int{4, 5})
	if err != nil {
		t.Fatal(err)
	}
	if len(both) != 2 {
		t.Fatalf("mutants = %+v, want both elements", both)
	}
	for _, m := range both {
		if _, err := parser.ParseFile(token.NewFileSet(), "x.go", breakMutant([]byte(src), m), 0); err != nil {
			t.Fatalf("dropping the element at %d does not parse: %v", m.line, err)
		}
	}
}

// TestMutantsInSkipsALiteralItCannotSafelyChange covers the arguments no
// mutant is made for: an identifier, a rune, a number outside int64, int64's
// largest value, a float one more than which is the same float, a unary plus
// and a literal on a line the diff leaves. Only the string on line 6 changes.
func TestMutantsInSkipsALiteralItCannotSafelyChange(t *testing.T) {
	const src = "package x\n\nfunc f(s string, n int) {}\n\nfunc g(n int) {\n\tf(\"a\", n)\n\tf('b', 18446744073709551616)\n\tf(n, +1)\n\tf(9223372036854775807, 1e300)\n\tf(\n\t\t\"c\",\n\t\t2,\n\t)\n}\n"
	mutants, err := mutantsIn("x.go", []byte(src), []int{6, 7, 8, 9})
	if err != nil {
		t.Fatal(err)
	}
	var literals []mutant
	for _, m := range mutants {
		if m.kind == mutantLiteral {
			literals = append(literals, m)
		}
	}
	if len(literals) != 1 || literals[0].replacement != "\"ax\"" {
		t.Fatalf("literal mutants = %+v, want the string on line 6 alone", literals)
	}
}

// TestMutantScanLeavesALiteralItCannotChangeUncounted covers what the PR notes
// count: a literal no value one away can be written for is neither probed nor
// counted as unprobed, since the owner could do nothing about it.
func TestMutantScanLeavesALiteralItCannotChangeUncounted(t *testing.T) {
	w := guardWorktree(t, "", "package x\n\nfunc f(r rune) {}\n\nfunc g() {\n\tf('b')\n}\n")
	calls := 0
	deps, sum := guardDeps(func(context.Context, string, string) (bool, string, error) {
		calls++
		return true, "", nil
	})

	findings, unprobed, err := scanMutants(context.Background(), deps, w, sum.StartedAt, nfr1BuildBudget, nil, nil, maxMutantsPerScan)
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 || len(findings) != 0 || len(unprobed) != 0 {
		t.Fatalf("probed %d, findings = %+v, unprobed = %+v, want only the call's deletion probed and the rune not counted", calls, findings, unprobed)
	}
}

// TestMutantScanProbesEachEqualLiteralInOneCall covers two equal literals in one
// call: changing the first and changing the second are different programs, so
// each is probed and named apart, and a test that catches only the second
// leaves the first a finding.
func TestMutantScanProbesEachEqualLiteralInOneCall(t *testing.T) {
	w := guardWorktree(t, "", "package x\n\nfunc f(a, b int) {}\n\nfunc g() {\n\tf(1, 1)\n}\n")
	var probed []string
	deps, sum := guardDeps(func(_ context.Context, dir, _ string) (bool, string, error) {
		body, err := os.ReadFile(filepath.Join(dir, "extra.go"))
		if err != nil {
			return false, "", err
		}
		probed = append(probed, string(body))
		return strings.Contains(string(body), "f(1, 2)"), "", nil
	})

	findings, _, err := scanMutants(context.Background(), deps, w, sum.StartedAt, nfr1BuildBudget, nil, nil, maxMutantsPerScan)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(probed, func(b string) bool { return strings.Contains(b, "f(1, 2)") }) {
		t.Fatalf("no probe changed the second literal: %q", probed)
	}
	var literals []string
	for _, f := range findings {
		if strings.HasPrefix(f.text, "literal ") {
			literals = append(literals, f.text)
		}
	}
	if len(literals) != 1 || !strings.Contains(literals[0], "literal 1 in argument 1 at") {
		t.Fatalf("literal findings = %q, want the first literal alone", literals)
	}
}

// TestMutantScanReportsOneFindingForOneMutation covers two occurrences of one
// mutation on one line, which share a finding: only one is probed.
func TestMutantScanReportsOneFindingForOneMutation(t *testing.T) {
	w := guardWorktree(t, "", "package x\n\nfunc f() {}\n\nfunc g() {\n\tf(); f()\n}\n")
	calls := 0
	deps, sum := guardDeps(func(context.Context, string, string) (bool, string, error) {
		calls++
		return false, "", nil
	})

	findings, unprobed, err := scanMutants(context.Background(), deps, w, sum.StartedAt, nfr1BuildBudget, nil, nil, maxMutantsPerScan)
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 || len(findings) != 1 || len(unprobed) != 0 {
		t.Fatalf("probed %d, findings = %+v, unprobed = %+v, want the mutation probed and reported once", calls, findings, unprobed)
	}
}

// TestMutantScanTriesTheMutantsItLeftLastTimeFirst covers the cap's fairness: a
// scan records what it probed, and a later scan reaches the mutant the cap left
// rather than the same first ones again.
func TestMutantScanTriesTheMutantsItLeftLastTimeFirst(t *testing.T) {
	const total = maxMutantsPerScan + 1
	w := guardWorktree(t, "", guardsSource(total))
	tried := make(map[string]mutantVerdict)
	var probed []string
	deps, sum := guardDeps(func(_ context.Context, dir, _ string) (bool, string, error) {
		body, err := os.ReadFile(filepath.Join(dir, "extra.go"))
		if err != nil {
			return false, "", err
		}
		_, rest, ok := strings.Cut(string(body), "false && (")
		if !ok {
			t.Fatal("a probe ran with no condition broken")
		}
		cond, _, _ := strings.Cut(rest, ")")
		probed = append(probed, cond)
		return true, "", nil
	})

	if _, unprobed, err := scanMutants(context.Background(), deps, w, sum.StartedAt, nfr1BuildBudget, nil, tried, maxMutantsPerScan); err != nil {
		t.Fatal(err)
	} else if len(unprobed) != 1 || len(tried) != maxMutantsPerScan {
		t.Fatalf("unprobed = %d, tried = %d, want one left and %d tried", len(unprobed), len(tried), maxMutantsPerScan)
	}
	probed = nil
	if _, unprobed, err := scanMutants(context.Background(), deps, w, sum.StartedAt, nfr1BuildBudget, nil, tried, maxMutantsPerScan); err != nil {
		t.Fatal(err)
	} else if len(unprobed) != 1 || len(probed) != maxMutantsPerScan {
		t.Fatalf("unprobed = %d, probed = %d, want one left and %d probed", len(unprobed), len(probed), maxMutantsPerScan)
	}
	if want := fmt.Sprintf("e%d != nil", total-1); probed[0] != want {
		t.Fatalf("first re-probe = %q, want the mutant the cap left, %q", probed[0], want)
	}
}

// TestProbeMutantLeavesAMissingFileUnprobed covers a mutant whose file the
// worktree does not hold: it is unprobed and the tests are never run.
func TestProbeMutantLeavesAMissingFileUnprobed(t *testing.T) {
	w := guardWorktree(t, "", "")
	deps, _ := guardDeps(func(context.Context, string, string) (bool, string, error) {
		t.Error("tests ran for a file the worktree does not hold")
		return false, "", nil
	})

	verdict, err := probeMutant(context.Background(), deps, w, mutant{file: "missing.go"}, time.Minute)
	if err != nil || verdict != mutantUnprobed {
		t.Fatalf("probeMutant = %v, %v, want a missing file left unprobed", verdict, err)
	}
}

// TestMutantHeaderCollapsesSpacesAndRefusesBadOffsets covers the header a
// mutant is keyed by: its source with whitespace runs made one space, and an
// empty header for offsets outside the file or in the wrong order.
func TestMutantHeaderCollapsesSpacesAndRefusesBadOffsets(t *testing.T) {
	const src = "if  x {\n"
	if got := mutantHeader([]byte(src), 0, 5); got != "if x" {
		t.Fatalf("header = %q, want the source with its spaces collapsed", got)
	}
	for _, r := range [][2]int{{-1, 2}, {1, 1}, {0, len(src) + 1}} {
		if got := mutantHeader([]byte(src), r[0], r[1]); got != "" {
			t.Fatalf("header for %v = %q, want empty", r, got)
		}
	}
}

// TestMutantScanSharesASettledKeyAcrossIdenticalCalls covers the key two
// identical calls on different lines share: covered once, both keys are
// settled and a later scan probes neither.
func TestMutantScanSharesASettledKeyAcrossIdenticalCalls(t *testing.T) {
	w := guardWorktree(t, "", "package x\n\nfunc f(n int) {}\n\nfunc g() {\n\tf(1)\n}\n\nfunc h() {\n\tf(1)\n}\n")
	calls := 0
	deps, sum := guardDeps(func(context.Context, string, string) (bool, string, error) {
		calls++
		return true, "", nil
	})
	settled := make(map[string]bool)

	if _, _, err := scanMutants(context.Background(), deps, w, sum.StartedAt, nfr1BuildBudget, settled, nil, maxMutantsPerScan); err != nil {
		t.Fatal(err)
	}
	if calls != 4 {
		t.Fatalf("probed %d mutants, want the two calls and their two literals", calls)
	}
	calls = 0
	if _, _, err := scanMutants(context.Background(), deps, w, sum.StartedAt, nfr1BuildBudget, settled, nil, maxMutantsPerScan); err != nil {
		t.Fatal(err)
	}
	if calls != 0 {
		t.Fatalf("second scan probed %d, want none: the shared keys settled", calls)
	}
}

// TestMutantScanProbesAGuardWithinTheCapWhateverPrecedesIt covers the cap's
// order: calls the diff adds above a guard, more than the cap holds, never push
// the guard out of the scan.
func TestMutantScanProbesAGuardWithinTheCapWhateverPrecedesIt(t *testing.T) {
	var src strings.Builder
	src.WriteString("package x\n\nfunc c() {}\n\nfunc f(err error) error {\n")
	for range maxMutantsPerScan + 1 {
		src.WriteString("\tc()\n")
	}
	src.WriteString("\tif err != nil {\n\t\treturn err\n\t}\n\treturn nil\n}\n")
	w := guardWorktree(t, "", src.String())
	guardProbed := false
	deps, sum := guardDeps(func(_ context.Context, dir, _ string) (bool, string, error) {
		body, err := os.ReadFile(filepath.Join(dir, "extra.go"))
		if err != nil {
			return false, "", err
		}
		guardProbed = guardProbed || strings.Contains(string(body), "false && (")
		return true, "", nil
	})

	if _, _, err := scanMutants(context.Background(), deps, w, sum.StartedAt, nfr1BuildBudget, nil, nil, maxMutantsPerScan); err != nil {
		t.Fatal(err)
	}
	if !guardProbed {
		t.Fatal("the guard was not probed: the calls above it took the cap")
	}
}

// TestMutantScanMakesNoMutantOfALogLineOrAnErrorMessage covers the calls whose
// text tests rarely pin: a slog call, a logger's method, fmt.Errorf and
// errors.New give no deleted call and no changed literal.
func TestMutantScanMakesNoMutantOfALogLineOrAnErrorMessage(t *testing.T) {
	const src = "package x\n\nimport (\n\t\"errors\"\n\t\"fmt\"\n\t\"log/slog\"\n)\n\n" +
		"func f(l *slog.Logger, n int) (error, error) {\n\tslog.Info(\"start\", \"n\", 1)\n\tl.Warn(\"late\", \"n\", 2)\n" +
		"\treturn fmt.Errorf(\"bad %d\", 3), errors.New(\"worse\")\n}\n"
	w := guardWorktree(t, "", src)
	calls := 0
	deps, sum := guardDeps(func(context.Context, string, string) (bool, string, error) {
		calls++
		return false, "", nil
	})

	findings, unprobed, err := scanMutants(context.Background(), deps, w, sum.StartedAt, nfr1BuildBudget, nil, nil, maxMutantsPerScan)
	if err != nil {
		t.Fatal(err)
	}
	if calls != 0 || len(findings) != 0 || len(unprobed) != 0 {
		t.Fatalf("probed %d, findings = %+v, unprobed = %+v, want no mutant", calls, findings, unprobed)
	}
}

// TestMutantScanMakesNoSwapThatCannotCompile covers a declaration and a use of
// its name: swapping them would use the name before it exists, so no swap is
// made and nothing is probed.
func TestMutantScanMakesNoSwapThatCannotCompile(t *testing.T) {
	w := guardWorktree(t, "", "package x\n\nfunc f(s string) int {\n\tx := len(s)\n\ty := x + 1\n\treturn y\n}\n")
	calls := 0
	deps, sum := guardDeps(func(context.Context, string, string) (bool, string, error) {
		calls++
		return false, "", nil
	})

	if _, _, err := scanMutants(context.Background(), deps, w, sum.StartedAt, nfr1BuildBudget, nil, nil, maxMutantsPerScan); err != nil {
		t.Fatal(err)
	}
	if calls != 0 {
		t.Fatalf("probed %d mutants, want none", calls)
	}
}

// TestMutantScanReprobesAFindingBeforeAnythingNew covers a post-fix scan: the
// finding the fix round addressed is re-probed first, ahead of a mutant no scan
// has tried yet.
func TestMutantScanReprobesAFindingBeforeAnythingNew(t *testing.T) {
	const total = maxMutantsPerScan + 1
	w := guardWorktree(t, "", guardsSource(total))
	settled := make(map[string]bool)
	tried := make(map[string]mutantVerdict)
	var probed []string
	deps, sum := guardDeps(func(_ context.Context, dir, _ string) (bool, string, error) {
		body, err := os.ReadFile(filepath.Join(dir, "extra.go"))
		if err != nil {
			return false, "", err
		}
		_, rest, _ := strings.Cut(string(body), "false && (")
		cond, _, _ := strings.Cut(rest, ")")
		probed = append(probed, cond)
		return cond != "e1 != nil", "", nil // e1 is the finding
	})

	if _, _, err := scanMutants(context.Background(), deps, w, sum.StartedAt, nfr1BuildBudget, settled, tried, maxMutantsPerScan); err != nil {
		t.Fatal(err)
	}
	probed = nil
	if _, _, err := scanMutants(context.Background(), deps, w, sum.StartedAt, nfr1BuildBudget, settled, tried, 1); err != nil {
		t.Fatal(err)
	}
	if len(probed) == 0 || probed[0] != "e1 != nil" {
		t.Fatalf("re-probed %q, want the finding e1 first", probed)
	}
}

// TestMutantsInDeletesOnlyACallStatementTheDiffAdds covers a call statement on
// a line the diff leaves: it is no mutant.
func TestMutantsInDeletesOnlyACallStatementTheDiffAdds(t *testing.T) {
	const src = "package x\n\nfunc f(c func()) {\n\tc()\n\tc()\n}\n"
	mutants, err := mutantsIn("x.go", []byte(src), []int{5})
	if err != nil {
		t.Fatal(err)
	}
	if len(mutants) != 1 || mutants[0].kind != mutantCall || mutants[0].line != 5 {
		t.Fatalf("mutants = %+v, want the call on line 5 alone", mutants)
	}
}

// TestMutantScanTreatsOnlyLogAndErrorPackagesAsLogCalls covers a package
// function named like a log method: http.Error is still deleted and its
// literals changed, while slog.Info, a logger's Error, fmt.Errorf and
// errors.New make no mutant.
func TestMutantScanTreatsOnlyLogAndErrorPackagesAsLogCalls(t *testing.T) {
	const src = "package x\n\nimport (\n\t\"errors\"\n\t\"fmt\"\n\t\"log/slog\"\n\t\"net/http\"\n)\n\n" +
		"func f(w http.ResponseWriter, l *slog.Logger) (error, error) {\n\tslog.Info(\"a\", \"n\", 1)\n\tl.Error(\"b\", \"n\", 2)\n" +
		"\thttp.Error(w, \"forbidden\", 403)\n\treturn fmt.Errorf(\"c %d\", 3), errors.New(\"d\")\n}\n"
	w := guardWorktree(t, "", src)
	deps, sum := guardDeps(func(context.Context, string, string) (bool, string, error) {
		return false, "", nil
	})

	findings, _, err := scanMutants(context.Background(), deps, w, sum.StartedAt, nfr1BuildBudget, nil, nil, maxMutantsPerScan)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, f := range findings {
		got = append(got, strings.SplitN(f.text, " at ", 2)[0])
	}
	want := []string{`call http.Error(w, "forbidden", 403)`, `literal "forbidden" in argument 2`, "literal 403 in argument 3"}
	if !slices.Equal(got, want) {
		t.Fatalf("mutants = %q, want %q", got, want)
	}
}

// TestMutantScanReprobesEveryFindingPastTheCap covers a post-fix scan holding
// more findings than its cap: every one is re-probed, so each fixed one is
// settled, and the cap bounds only the mutants no scan tried.
func TestMutantScanReprobesEveryFindingPastTheCap(t *testing.T) {
	const findings, fresh = maxMutantsPerReviewScan + 2, maxMutantsPerReviewScan + 1
	w := guardWorktree(t, "", guardsSource(findings+fresh))
	settled := make(map[string]bool)
	tried := make(map[string]mutantVerdict)
	fixed := false
	probes := 0
	deps, sum := guardDeps(func(context.Context, string, string) (bool, string, error) {
		probes++
		return fixed, "", nil
	})

	if _, _, err := scanMutants(context.Background(), deps, w, sum.StartedAt, nfr1BuildBudget, settled, tried, findings); err != nil {
		t.Fatal(err)
	}
	fixed, probes = true, 0
	_, unprobed, err := scanMutants(context.Background(), deps, w, sum.StartedAt, nfr1BuildBudget, settled, tried, maxMutantsPerReviewScan)
	if err != nil {
		t.Fatal(err)
	}
	if probes != findings+maxMutantsPerReviewScan || len(settled) != findings+maxMutantsPerReviewScan || len(unprobed) != fresh-maxMutantsPerReviewScan {
		t.Fatalf("probed %d, settled %d, unprobed %d, want every finding and %d new ones probed and settled", probes, len(settled), len(unprobed), maxMutantsPerReviewScan)
	}
}

// TestMutantScanKeepsAFindingWhoseReprobeCannotRun covers the history a probe
// that could not run leaves: the earlier finding still counts as one, so the
// next scan re-probes it ahead of its cap.
func TestMutantScanKeepsAFindingWhoseReprobeCannotRun(t *testing.T) {
	w := guardWorktree(t, "", guardsSource(2))
	tried := make(map[string]mutantVerdict)
	broken := false
	var probed []string
	deps, sum := guardDeps(func(_ context.Context, dir, _ string) (bool, string, error) {
		if broken {
			return false, "", errors.New("no docker")
		}
		body, err := os.ReadFile(filepath.Join(dir, "extra.go"))
		if err != nil {
			return false, "", err
		}
		_, rest, _ := strings.Cut(string(body), "false && (")
		cond, _, _ := strings.Cut(rest, ")")
		probed = append(probed, cond)
		return cond != "e0 != nil", "", nil // e0 is the finding
	})

	for _, run := range []struct {
		broken bool
		limit  int
	}{{false, maxMutantsPerScan}, {true, maxMutantsPerScan}, {false, 0}} {
		broken, probed = run.broken, nil
		if _, _, err := scanMutants(context.Background(), deps, w, sum.StartedAt, nfr1BuildBudget, nil, tried, run.limit); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Equal(probed, []string{"e0 != nil"}) {
		t.Fatalf("last scan probed %q, want the finding e0 alone", probed)
	}
}

// TestMutantScanSwapsOnlyAPairWhoseOrderAStatementCanSee covers which adjacent
// pairs swap: two prints, two sends and a write then a read of one name do,
// while a declaration beside a print that never reads it does not.
func TestMutantScanSwapsOnlyAPairWhoseOrderAStatementCanSee(t *testing.T) {
	const src = "package x\n\nimport \"fmt\"\n\n" +
		"func a() int {\n\tx := 5\n\tfmt.Println(\"hi\")\n\treturn x\n}\n\n" +
		"func b() {\n\tfmt.Println(\"a\")\n\tfmt.Println(\"b\")\n}\n\n" +
		"func c(ch chan int) {\n\tch <- 1\n\tch <- 2\n}\n\n" +
		"func d(x, y int) int {\n\tx = 1\n\ty = x\n\treturn y\n}\n"
	w := guardWorktree(t, "", src)
	deps, sum := guardDeps(func(context.Context, string, string) (bool, string, error) {
		return false, "", nil
	})

	findings, unprobed, err := scanMutants(context.Background(), deps, w, sum.StartedAt, nfr1BuildBudget, nil, nil, maxMutantsPerScan)
	if err != nil {
		t.Fatal(err)
	}
	if len(unprobed) != 0 {
		t.Fatalf("unprobed = %+v, want every mutant probed", unprobed)
	}
	var swaps []string
	for _, f := range findings {
		if strings.HasPrefix(f.text, "statements ") {
			swaps = append(swaps, strings.SplitN(f.text, " at ", 2)[0])
		}
	}
	want := []string{`statements fmt.Println("a") and fmt.Println("b")`, "statements ch <- 1 and ch <- 2", "statements x = 1 and y = x"}
	if !slices.Equal(swaps, want) {
		t.Fatalf("swaps = %q, want %q", swaps, want)
	}
}
