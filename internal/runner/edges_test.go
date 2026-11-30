package runner

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// edgeDir is a directory holding the named sources, as the boundary check reads
// one.
func edgeDir(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, src := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// edgeAdded is every line of each named file, as the diff would report it.
func edgeAdded(t *testing.T, dir string, names ...string) map[string][]int {
	t.Helper()
	added := map[string][]int{}
	for _, name := range names {
		src, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(string(src), "\n")
		nums := make([]int, 0, len(lines))
		for i := range lines {
			nums = append(nums, i+1)
		}
		added[name] = nums
	}
	return added
}

// edgeDeps are the deps the boundary check needs: a logger that goes nowhere.
func edgeDeps() BuildDeps {
	return BuildDeps{Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: time.Now}
}

func TestEdgeParamsReadsOnlyTheBoundaryTypes(t *testing.T) {
	const src = `package x

import "time"

func F(a int, b uint, c time.Duration, d []string, e ...int, f string, g float64) {}

func G[T any](v T, n int) {}
`
	file, err := parser.ParseFile(token.NewFileSet(), "x.go", src, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	decls := map[string]*ast.FuncDecl{}
	for _, decl := range file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok {
			decls[fn.Name.Name] = fn
		}
	}
	tests := []struct {
		fn   string
		want []edgeParam
	}{
		{"F", []edgeParam{
			{name: "a", kind: paramInt, index: 0},
			{name: "b", kind: paramUnsigned, index: 1},
			{name: "c", kind: paramDuration, index: 2},
			{name: "d", kind: paramSlice, index: 3},
			{name: "e", kind: paramSlice, index: 4, variadic: true},
		}},
		{"G", []edgeParam{{name: "n", kind: paramInt, index: 1}}},
	}
	for _, tt := range tests {
		t.Run(tt.fn, func(t *testing.T) {
			if got := edgeParams(decls[tt.fn]); !slices.Equal(got, tt.want) {
				t.Fatalf("edgeParams(%s) = %+v, want %+v", tt.fn, got, tt.want)
			}
		})
	}
}

func TestBoundUseReadsOnlyABound(t *testing.T) {
	tests := []struct {
		name  string
		src   string
		param string
		want  bool
	}{
		{"a comparison", "package x\n\nfunc F(n int) bool { return n > 0 }", "n", true},
		{"passed to make", "package x\n\nfunc F(n int) []int { return make([]int, n) }", "n", true},
		{"passed to min", "package x\n\nfunc F(n int) int { return min(n, 3) }", "n", true},
		{"passed to max", "package x\n\nfunc F(n int) int { return max(n, 3) }", "n", true},
		{"a loop limit", "package x\n\nfunc F(n int) { for i := 0; i < n; i++ {} }", "n", true},
		{"a range over an integer", "package x\n\nfunc F(n int) { for range n {} }", "n", true},
		{"duration arithmetic", "package x\n\nimport \"time\"\n\nfunc F(n int) time.Duration { return time.Duration(n) * time.Second }", "n", true},
		{"a duration's add", "package x\n\nimport \"time\"\n\nfunc F(d time.Duration) time.Time { return time.Now().Add(d) }", "d", true},
		{"a slice's length compared", "package x\n\nfunc F(s []int) int { if len(s) > 0 { return 1 }; return 0 }", "s", true},
		{"only copied", "package x\n\nfunc F(n int) int { m := n; return m }", "n", false},
		{"only its length returned", "package x\n\nfunc F(s []int) int { return len(s) }", "s", false},
		{"only ranged over", "package x\n\nfunc F(s []int) int { total := 0; for range s { total++ }; return total }", "s", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			file, err := parser.ParseFile(token.NewFileSet(), "x.go", tt.src, parser.SkipObjectResolution)
			if err != nil {
				t.Fatal(err)
			}
			var fn *ast.FuncDecl
			for _, decl := range file.Decls {
				if d, ok := decl.(*ast.FuncDecl); ok && d.Name.Name == "F" {
					fn = d
				}
			}
			if fn == nil {
				t.Fatal("source has no F")
			}
			var p edgeParam
			found := false
			for _, candidate := range edgeParams(fn) {
				if candidate.name == tt.param {
					p, found = candidate, true
				}
			}
			if !found {
				t.Fatalf("F has no boundary parameter %q", tt.param)
			}
			if got := boundUse(fn.Body, p); got != tt.want {
				t.Fatalf("boundUse(%s) = %v, want %v", tt.param, got, tt.want)
			}
		})
	}
}

// edgeSource is an exported function with one parameter of each boundary kind,
// each used as a bound.
const edgeSource = `package x

import "time"

func Limits(n int, limit uint, d time.Duration, values []int) int {
	if n < 0 {
		return -1
	}
	total := n
	for i := uint(0); i < limit; i++ {
		total++
	}
	if d < 0 {
		return -2
	}
	if len(values) == 0 {
		return -3
	}
	return total + values[0]
}
`

func TestEdgeFindingsNeedsACallAtEachEdge(t *testing.T) {
	const weak = `package x

import "testing"

func TestLimitsRuns(t *testing.T) {
	_ = Limits(1, 2, 0, []int{1})
}
`
	const strong = `package x

import (
	"testing"
	"time"
)

func TestLimitsAtItsEdges(t *testing.T) {
	_ = Limits(-1, 0, 0, []int{1})
	_ = Limits(0, 0, -time.Second, nil)
}
`
	dir := edgeDir(t, map[string]string{"change.go": edgeSource, "change_test.go": weak})
	findings := edgeFindings(edgeDeps(), dir, edgeAdded(t, dir, "change.go", "change_test.go"))
	if len(findings) != 1 {
		t.Fatalf("findings = %+v, want one for the function", findings)
	}
	if !strings.Contains(findings[0].text, "function Limits in change.go") {
		t.Fatalf("finding = %q, want the function named", findings[0].text)
	}
	for _, want := range []string{
		"parameter n has no added test call at 0 or with a negative value",
		"parameter limit has no added test call at 0",
		"parameter d has no added test call with a negative value",
		"parameter values has no added test call with nil or an empty slice",
	} {
		if !strings.Contains(findings[0].text, want) {
			t.Fatalf("finding = %q, want %q", findings[0].text, want)
		}
	}

	dir = edgeDir(t, map[string]string{"change.go": edgeSource, "change_test.go": strong})
	if findings := edgeFindings(edgeDeps(), dir, edgeAdded(t, dir, "change.go", "change_test.go")); len(findings) != 0 {
		t.Fatalf("findings = %+v, want none: every edge is called", findings)
	}
}

func TestEdgeFindingsCountsOnlyAddedTestsInTheFunctionsDirectory(t *testing.T) {
	const src = "package x\n\nfunc Clamp(n int) int {\n\tif n < 0 {\n\t\treturn 0\n\t}\n\treturn n\n}\n"
	const test = "package x\n\nimport \"testing\"\n\nfunc TestClamp(t *testing.T) {\n\t_ = Clamp(0)\n\t_ = Clamp(-1)\n}\n"
	dir := edgeDir(t, map[string]string{"change.go": src, "change_test.go": test, "other/other_test.go": test})
	tests := []struct {
		name  string
		added []string
		want  int
	}{
		{"the test file is untouched", []string{"change.go"}, 1},
		{"a test file in another directory", []string{"change.go", "other/other_test.go"}, 1},
		{"the test file is added", []string{"change.go", "change_test.go"}, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			findings := edgeFindings(edgeDeps(), dir, edgeAdded(t, dir, tt.added...))
			if len(findings) != tt.want {
				t.Fatalf("findings = %+v, want %d", findings, tt.want)
			}
		})
	}
}

func TestEdgeFindingsNeedsACallAboveAComparedMaximum(t *testing.T) {
	const src = "package x\n\nfunc Retry(n int) int {\n\tif n > maxRetries {\n\t\treturn maxRetries\n\t}\n\treturn n\n}\n"
	const base = "package x\n\nconst maxRetries = 3\n"
	const atMost = "package x\n\nimport \"testing\"\n\nfunc TestRetry(t *testing.T) {\n\t_ = Retry(0)\n\t_ = Retry(-1)\n\t_ = Retry(3)\n}\n"
	const above = "package x\n\nimport \"testing\"\n\nfunc TestRetry(t *testing.T) {\n\t_ = Retry(0)\n\t_ = Retry(-1)\n\t_ = Retry(4)\n}\n"
	tests := []struct {
		name  string
		test  string
		want  string
		count int
	}{
		{"at the maximum", atMost, "parameter n has no added test call above maxRetries", 1},
		{"above it", above, "", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := edgeDir(t, map[string]string{"base.go": base, "change.go": src, "change_test.go": tt.test})
			findings := edgeFindings(edgeDeps(), dir, edgeAdded(t, dir, "change.go", "change_test.go"))
			if len(findings) != tt.count {
				t.Fatalf("findings = %+v, want %d", findings, tt.count)
			}
			if tt.want != "" && !strings.Contains(findings[0].text, tt.want) {
				t.Fatalf("finding = %q, want %q", findings[0].text, tt.want)
			}
		})
	}
}

func TestEdgeFindingsCountsAnOmittedVariadicAsAnEmptySlice(t *testing.T) {
	const src = "package x\n\nfunc Sum(extra ...int) int {\n\tif len(extra) == 0 {\n\t\treturn 0\n\t}\n\treturn extra[0]\n}\n"
	const weak = "package x\n\nimport \"testing\"\n\nfunc TestSum(t *testing.T) {\n\t_ = Sum(1)\n}\n"
	const strong = "package x\n\nimport \"testing\"\n\nfunc TestSum(t *testing.T) {\n\t_ = Sum()\n}\n"
	tests := []struct {
		name  string
		test  string
		count int
	}{
		{"called with a value", weak, 1},
		{"called with none", strong, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := edgeDir(t, map[string]string{"change.go": src, "change_test.go": tt.test})
			findings := edgeFindings(edgeDeps(), dir, edgeAdded(t, dir, "change.go", "change_test.go"))
			if len(findings) != tt.count {
				t.Fatalf("findings = %+v, want %d", findings, tt.count)
			}
		})
	}
}

func TestEdgeFindingsNeedsACallAboveADefaultDuration(t *testing.T) {
	const base = "package x\n\nimport \"time\"\n\nconst DefaultTimeout = 30 * time.Second\n"
	const src = "package x\n\nimport \"time\"\n\nfunc Wait(d time.Duration) time.Duration {\n\tif d > DefaultTimeout {\n\t\treturn DefaultTimeout\n\t}\n\treturn d\n}\n"
	const atMost = "package x\n\nimport (\n\t\"testing\"\n\t\"time\"\n)\n\nfunc TestWait(t *testing.T) {\n\t_ = Wait(0)\n\t_ = Wait(-time.Second)\n\t_ = Wait(DefaultTimeout)\n}\n"
	const above = "package x\n\nimport (\n\t\"testing\"\n\t\"time\"\n)\n\nfunc TestWait(t *testing.T) {\n\t_ = Wait(0)\n\t_ = Wait(-time.Second)\n\t_ = Wait(DefaultTimeout + time.Second)\n}\n"
	tests := []struct {
		name  string
		test  string
		want  string
		count int
	}{
		{"at the default", atMost, "parameter d has no added test call above DefaultTimeout", 1},
		{"above it", above, "", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := edgeDir(t, map[string]string{"base.go": base, "change.go": src, "change_test.go": tt.test})
			findings := edgeFindings(edgeDeps(), dir, edgeAdded(t, dir, "change.go", "change_test.go"))
			if len(findings) != tt.count {
				t.Fatalf("findings = %+v, want %d", findings, tt.count)
			}
			if tt.want != "" && !strings.Contains(findings[0].text, tt.want) {
				t.Fatalf("finding = %q, want %q", findings[0].text, tt.want)
			}
		})
	}
}

func TestEdgeFindingsKeysAFunctionByFileAndNameNotLine(t *testing.T) {
	const src = "package x\n\nfunc Clamp(n int) int {\n\tif n < 0 {\n\t\treturn 0\n\t}\n\treturn n\n}\n"
	const moved = "package x\n\n// Clamp keeps n in range.\nfunc Clamp(n int) int {\n\tif n < 0 {\n\t\treturn 0\n\t}\n\treturn n\n}\n"
	var keys []string
	for _, body := range []string{src, moved} {
		dir := edgeDir(t, map[string]string{"change.go": body})
		findings := edgeFindings(edgeDeps(), dir, edgeAdded(t, dir, "change.go"))
		if len(findings) != 1 {
			t.Fatalf("findings = %+v, want one", findings)
		}
		keys = append(keys, findings[0].key)
	}
	if keys[0] != keys[1] {
		t.Fatalf("keys = %v, want the same key after the function moved line", keys)
	}
}

func TestEdgeFindingsReadsOnlyExportedAddedFunctions(t *testing.T) {
	const src = "package x\n\nfunc clamp(n int) int {\n\tif n < 0 {\n\t\treturn 0\n\t}\n\treturn n\n}\n\nfunc Clamp(n int) int {\n\tif n < 0 {\n\t\treturn 0\n\t}\n\treturn n\n}\n"
	dir := edgeDir(t, map[string]string{"change.go": src})
	findings := edgeFindings(edgeDeps(), dir, edgeAdded(t, dir, "change.go"))
	if len(findings) != 1 || !strings.Contains(findings[0].text, "function Clamp") {
		t.Fatalf("findings = %+v, want the exported function alone", findings)
	}
	if findings := edgeFindings(edgeDeps(), dir, map[string][]int{"change.go": {4, 11}}); len(findings) != 0 {
		t.Fatalf("findings = %+v, want none: neither func line is added", findings)
	}
}

func TestEdgeFindingsReportsEachMethodUnderItsReceiver(t *testing.T) {
	const src = "package x\n\ntype a struct{}\n\ntype b struct{}\n\nfunc (x a) Reset(n int) int {\n\tif n < 0 {\n\t\treturn 0\n\t}\n\treturn n\n}\n\nfunc (x b) Reset(n int) int {\n\tif n < 0 {\n\t\treturn 0\n\t}\n\treturn n\n}\n"
	dir := edgeDir(t, map[string]string{"change.go": src})
	findings := edgeFindings(edgeDeps(), dir, edgeAdded(t, dir, "change.go"))
	if len(findings) != 2 {
		t.Fatalf("findings = %+v, want one for each Reset", findings)
	}
	for i, want := range []string{"a.Reset", "b.Reset"} {
		if !strings.Contains(findings[i].text, "function "+want+" in change.go") {
			t.Fatalf("finding %d = %q, want %s", i, findings[i].text, want)
		}
	}
	if findings[0].key == findings[1].key {
		t.Fatalf("keys = %q, want each method its own", findings[0].key)
	}
}

func TestEdgeFindingsReportsAtMostThree(t *testing.T) {
	files := map[string]string{}
	var names []string
	for _, name := range []string{"a.go", "b.go", "c.go", "d.go"} {
		files[name] = fmt.Sprintf("package x\n\nfunc %sClamp(n int) int {\n\tif n < 0 {\n\t\treturn 0\n\t}\n\treturn n\n}\n", strings.ToUpper(name[:1]))
		names = append(names, name)
	}
	dir := edgeDir(t, files)
	findings := edgeFindings(edgeDeps(), dir, edgeAdded(t, dir, names...))
	if len(findings) != maxEdgeFindings {
		t.Fatalf("findings = %+v, want %d", findings, maxEdgeFindings)
	}
	for i, want := range []string{"AClamp", "BClamp", "CClamp"} {
		if !strings.Contains(findings[i].text, want) {
			t.Fatalf("finding %d = %q, want %s: path order", i, findings[i].text, want)
		}
	}
}

// TestMutantScanReportsBoundaryFindingsAfterTheMutantsWithoutCountingThem is
// AC4: the boundary findings come after the mutants, take no probe, and leave
// the mutant cap and the untested count alone.
func TestMutantScanReportsBoundaryFindingsAfterTheMutantsWithoutCountingThem(t *testing.T) {
	var src strings.Builder
	src.WriteString("package x\n")
	for i := range maxMutantsPerScan - 1 {
		fmt.Fprintf(&src, "\nfunc f%d(err error) error {\n\tif err != nil {\n\t\treturn err\n\t}\n\treturn nil\n}\n", i)
	}
	src.WriteString("\nfunc Clamp(n int) int {\n\tif n < 0 {\n\t\treturn 0\n\t}\n\treturn n\n}\n")
	w := guardWorktree(t, "", src.String())
	calls := 0
	deps, sum := guardDeps(func(context.Context, string, string) (bool, string, error) {
		calls++
		return false, "", nil // every mutant is uncovered
	})

	findings, unprobed, err := scanMutants(context.Background(), deps, w, sum.StartedAt, nfr1BuildBudget, nil, nil, maxMutantsPerScan)
	if err != nil {
		t.Fatal(err)
	}
	if calls != maxMutantsPerScan {
		t.Fatalf("probed %d mutants, want %d: the boundary finding takes no probe", calls, maxMutantsPerScan)
	}
	if len(unprobed) != 0 {
		t.Fatalf("unprobed = %+v, want none: the boundary finding is no mutant", unprobed)
	}
	if len(findings) != maxMutantsPerScan+1 {
		t.Fatalf("findings = %d, want the %d mutants and the boundary finding", len(findings), maxMutantsPerScan)
	}
	last := findings[len(findings)-1]
	if !strings.Contains(last.text, "function Clamp in extra.go") {
		t.Fatalf("last finding = %q, want the boundary finding after the mutants", last.text)
	}
}

// TestMutantScanReportsABoundaryParameterNoAddedTestCalls is AC5: each of the
// criteria has a fixture beside the mutation probe's own, whose weak test
// produces the boundary finding and whose strong test leaves none.
func TestMutantScanReportsABoundaryParameterNoAddedTestCalls(t *testing.T) {
	tests := []struct {
		kind string
		want []string
	}{
		{"boundary", []string{
			"parameter n has no added test call at 0 or with a negative value",
			"parameter limit has no added test call at 0",
			"parameter d has no added test call with a negative value",
			"parameter values has no added test call with nil or an empty slice",
		}},
		{"scoped", []string{"parameter values has no added test call with nil or an empty slice"}},
		{"capped", []string{"parameter n has no added test call at 0, with a negative value, or above maxRetries"}},
	}
	for _, tt := range tests {
		t.Run(tt.kind, func(t *testing.T) {
			w := mutantFixture(t, tt.kind, "weak_test.go")
			deps, sum := guardDeps(runGoTests)
			findings, _, err := scanMutants(context.Background(), deps, w, sum.StartedAt, nfr1BuildBudget, nil, nil, maxMutantsPerScan)
			if err != nil {
				t.Fatal(err)
			}
			at := slices.IndexFunc(findings, func(f pendingFinding) bool {
				return strings.Contains(f.text, "has no added test call")
			})
			if at < 0 {
				t.Fatalf("findings = %+v, want the boundary finding", findings)
			}
			for _, want := range tt.want {
				if !strings.Contains(findings[at].text, want) {
					t.Fatalf("finding = %q, want %q", findings[at].text, want)
				}
			}
		})
		t.Run(tt.kind+" passed", func(t *testing.T) {
			w := mutantFixture(t, tt.kind, "strong_test.go")
			deps, sum := guardDeps(runGoTests)
			findings, unprobed, err := scanMutants(context.Background(), deps, w, sum.StartedAt, nfr1BuildBudget, nil, nil, maxMutantsPerScan)
			if err != nil {
				t.Fatal(err)
			}
			if len(findings) != 0 || len(unprobed) != 0 {
				t.Fatalf("findings = %+v, unprobed = %+v, want the strong test to leave nothing", findings, unprobed)
			}
		})
	}
}
