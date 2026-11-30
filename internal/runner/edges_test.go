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

func F(a int, b uint, c time.Duration, d []string, f string, g float64, h [2]int, e ...int) {}

func G[T any, int any](v T, w int, n uint) {}

func H(_ int, n int) {}

func K(int, int) {}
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
			{name: "e", kind: paramSlice, index: 7, variadic: true},
		}},
		{"G", []edgeParam{{name: "n", kind: paramUnsigned, index: 2}}},
		{"H", []edgeParam{{name: "n", kind: paramInt, index: 1}}},
		{"K", nil},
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
		{"only a make's capacity", "package x\n\nfunc F(n int) []int { return make([]int, 0, n) }", "n", false},
		{"only a map's size", "package x\n\nfunc F(n int) map[int]int { return make(map[int]int, n) }", "n", false},
		{"only a slice's length as a capacity", "package x\n\nfunc F(s []int) map[int]int { return make(map[int]int, len(s)) }", "s", false},
		{"a slice's length as a make's length", "package x\n\nfunc F(s []int) []int { return make([]int, len(s)) }", "s", true},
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
		{"a conversion compared", "package x\n\nfunc F(n int) bool { return float64(n) > 1.5 }", "n", true},
		{"a duration's method compared", "package x\n\nimport \"time\"\n\nfunc F(d time.Duration) bool { return d.Seconds() > 1 }", "d", true},
		{"a call's result compared", "package x\n\nimport \"encoding/json\"\n\nfunc F(b []byte) bool { var s string; return json.Unmarshal(b, &s) == nil }", "b", false},
		{"a negation compared", "package x\n\nfunc F(n int) bool { return -n < 0 }", "n", true},
		{"arithmetic compared", "package x\n\nfunc F(n int) bool { return n+1 > 3 }", "n", true},
		{"an element compared", "package x\n\nfunc F(s []int) bool { return s[0] > 0 }", "s", false},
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

func TestEdgeFindingsCountsATableDrivenTestsRows(t *testing.T) {
	const src = "package x\n\nfunc Clamp(n int, values []int) int {\n\tif n < 0 || len(values) == 0 {\n\t\treturn 0\n\t}\n\treturn n\n}\n"
	tests := []struct {
		name  string
		test  string
		count int
	}{
		{"keyed rows", "package x\n\nimport \"testing\"\n\nfunc TestClamp(t *testing.T) {\n\ttests := []struct {\n\t\tn      int\n\t\tvalues []int\n\t}{\n\t\t{n: 0, values: nil},\n\t\t{n: -1, values: []int{1}},\n\t}\n\tfor _, tt := range tests {\n\t\tt.Run(\"\", func(t *testing.T) { _ = Clamp(tt.n, tt.values) })\n\t}\n}\n", 0},
		{"rows without keys", "package x\n\nimport \"testing\"\n\nfunc TestClamp(t *testing.T) {\n\tfor _, tt := range []struct {\n\t\tn      int\n\t\tvalues []int\n\t}{{0, []int{}}, {-1, []int{1}}} {\n\t\t_ = Clamp(tt.n, tt.values)\n\t}\n}\n", 0},
		{"a map of rows", "package x\n\nimport \"testing\"\n\nfunc TestClamp(t *testing.T) {\n\ttests := map[string]struct {\n\t\tn      int\n\t\tvalues []int\n\t}{\"zero\": {n: 0}, \"negative\": {n: -1, values: []int{}}}\n\tfor _, tt := range tests {\n\t\t_ = Clamp(tt.n, tt.values)\n\t}\n}\n", 0},
		{"a map of rows without keys", "package x\n\nimport \"testing\"\n\nfunc TestClamp(t *testing.T) {\n\tfor _, tt := range map[string]struct {\n\t\tn      int\n\t\tvalues []int\n\t}{\"zero\": {0, nil}, \"negative\": {-1, nil}} {\n\t\t_ = Clamp(tt.n, tt.values)\n\t}\n}\n", 0},
		{"a range over values", "package x\n\nimport \"testing\"\n\nfunc TestClamp(t *testing.T) {\n\tfor _, n := range []int{0, -1} {\n\t\t_ = Clamp(n, nil)\n\t}\n}\n", 0},
		{"a range over slices", "package x\n\nimport \"testing\"\n\nfunc TestClamp(t *testing.T) {\n\tfor _, vs := range [][]int{{}} {\n\t\t_ = Clamp(0, vs)\n\t\t_ = Clamp(-1, vs)\n\t}\n}\n", 0},
		{"rows inside the range", "package x\n\nimport \"testing\"\n\nfunc TestClamp(t *testing.T) {\n\tfor _, tt := range []struct {\n\t\tn      int\n\t\tvalues []int\n\t}{{n: 1, values: []int{1}}, {n: 2, values: []int{2}}} {\n\t\t_ = Clamp(tt.n, tt.values)\n\t}\n}\n", 1},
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

func TestEdgeFindingsCountsEveryEmptySlice(t *testing.T) {
	const src = "package x\n\nfunc Total(values []int) int {\n\tif len(values) == 0 {\n\t\treturn 0\n\t}\n\treturn values[0]\n}\n"
	for _, arg := range []string{"nil", "[]int{}", "[]int(nil)", "make([]int, 0, 4)", "empty"} {
		t.Run(arg, func(t *testing.T) {
			test := "package x\n\nimport \"testing\"\n\nfunc TestTotal(t *testing.T) {\n\tempty := []int{}\n\t_ = empty\n\t_ = Total(" + arg + ")\n}\n"
			dir := edgeDir(t, map[string]string{"change.go": src, "change_test.go": test})
			if findings := edgeFindings(edgeDeps(), dir, edgeAdded(t, dir, "change.go", "change_test.go")); len(findings) != 0 {
				t.Fatalf("findings = %+v, want none: %s is empty", findings, arg)
			}
		})
	}
	test := "package x\n\nimport \"testing\"\n\nfunc TestTotal(t *testing.T) {\n\t_ = Total(make([]int, 1))\n}\n"
	dir := edgeDir(t, map[string]string{"change.go": src, "change_test.go": test})
	if findings := edgeFindings(edgeDeps(), dir, edgeAdded(t, dir, "change.go", "change_test.go")); len(findings) != 1 {
		t.Fatalf("findings = %+v, want one: a slice of length 1 is no edge", findings)
	}
}

func TestEdgeFindingsNeedsASliceLongerThanAComparedMaximum(t *testing.T) {
	const base = "package x\n\nconst maxItems = 2\n"
	const src = "package x\n\nfunc Take(values []int) []int {\n\tif len(values) > maxItems {\n\t\treturn values[:maxItems]\n\t}\n\treturn values\n}\n"
	tests := []struct {
		name  string
		long  string
		count int
	}{
		{"at the maximum", "[]int{1, 2}", 1},
		{"a literal above it", "[]int{1, 2, 3}", 0},
		{"a make above it", "make([]int, maxItems+1)", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			test := "package x\n\nimport \"testing\"\n\nfunc TestTake(t *testing.T) {\n\t_ = Take(nil)\n\t_ = Take(" + tt.long + ")\n}\n"
			dir := edgeDir(t, map[string]string{"base.go": base, "change.go": src, "change_test.go": test})
			findings := edgeFindings(edgeDeps(), dir, edgeAdded(t, dir, "change.go", "change_test.go"))
			if len(findings) != tt.count {
				t.Fatalf("findings = %+v, want %d", findings, tt.count)
			}
			if tt.count > 0 && !strings.Contains(findings[0].text, "parameter values has no added test call above maxItems") {
				t.Fatalf("finding = %q, want the maximum named", findings[0].text)
			}
		})
	}
}

func TestEdgeFindingsReadsAConstantBuiltFromOneDeclaredLater(t *testing.T) {
	files := map[string]string{
		"a.go":           "package x\n\nconst maxRetries = baseRetries + 1\n",
		"b.go":           "package x\n\nconst baseRetries = firstRetries + 1\n",
		"c.go":           "package x\n\nconst firstRetries = 1\n",
		"change.go":      "package x\n\nfunc Retry(n int) int {\n\tif n > maxRetries {\n\t\treturn maxRetries\n\t}\n\treturn n\n}\n",
		"change_test.go": "package x\n\nimport \"testing\"\n\nfunc TestRetry(t *testing.T) {\n\t_ = Retry(0)\n\t_ = Retry(-1)\n\t_ = Retry(3)\n}\n",
	}
	dir := edgeDir(t, files)
	findings := edgeFindings(edgeDeps(), dir, edgeAdded(t, dir, "change.go", "change_test.go"))
	if len(findings) != 1 || !strings.Contains(findings[0].text, "above maxRetries") {
		t.Fatalf("findings = %+v, want maxRetries read as 3, so a call at 3 is not above it", findings)
	}
}

func TestEdgeFindingsSkipsADirectoryTheGoToolIgnores(t *testing.T) {
	const src = "package x\n\nfunc Clamp(n int) int {\n\tif n < 0 {\n\t\treturn 0\n\t}\n\treturn n\n}\n"
	for _, name := range []string{"testdata/fixture/change.go", "_scratch/change.go", ".cache/change.go", "pkg/change.go"} {
		t.Run(name, func(t *testing.T) {
			dir := edgeDir(t, map[string]string{name: src})
			want := 0
			if name == "pkg/change.go" {
				want = 1
			}
			if findings := edgeFindings(edgeDeps(), dir, edgeAdded(t, dir, name)); len(findings) != want {
				t.Fatalf("findings = %+v, want %d", findings, want)
			}
		})
	}
}

// TestPrePRLoopReChecksABoundaryFindingAfterEachFixRound runs the boundary
// finding through the real pre-PR loop: the build's scan reports it, the fix
// round is given it, and the post-fix scan re-checks it — open while the edge
// is still uncalled, fixed once a fix round adds the test that calls it.
func TestPrePRLoopReChecksABoundaryFindingAfterEachFixRound(t *testing.T) {
	const src = "package x\n\nfunc Clamp(n int) int {\n\tif n < 0 {\n\t\treturn 0\n\t}\n\treturn n\n}\n"
	const test = "package x\n\nimport \"testing\"\n\nfunc TestClamp(t *testing.T) {\n\t_ = Clamp(0)\n\t_ = Clamp(-1)\n}\n"
	tests := []struct {
		name        string
		fixAddsTest bool
		want        string
	}{
		{"the fix round adds the test", true, fixedIn(2)},
		{"no fix round adds it", false, stillOpenAfter(3)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			agent := &fakeAgent{}
			agent.edit = func(dir string) error {
				if tt.fixAddsTest && strings.Contains(agent.prompt, "function Clamp in a.go") {
					if err := os.WriteFile(filepath.Join(dir, "a_test.go"), []byte(test), 0o600); err != nil {
						return err
					}
				}
				return os.WriteFile(filepath.Join(dir, "a.go"), []byte(src), 0o600)
			}
			deps, _, reported := testDeps(validObjects(), agent)

			if _, err := Build(context.Background(), deps, testConfig(t, initRepo(t))); err != nil {
				t.Fatal(err)
			}
			rec := reported.last(t)
			if len(rec.ReviewFindings) != 1 || !strings.Contains(rec.ReviewFindings[0].Finding, "function Clamp in a.go") {
				t.Fatalf("findings = %+v, want the boundary finding alone", rec.ReviewFindings)
			}
			if got := rec.ReviewFindings[0].Resolution; got != tt.want {
				t.Fatalf("resolution = %q, want %q", got, tt.want)
			}
			if rec.GuardsUntested != 0 {
				t.Fatalf("guards untested = %d, want 0: a boundary finding is no guard", rec.GuardsUntested)
			}
		})
	}
}

func TestConstValueReadsIntegerConstants(t *testing.T) {
	binds := map[string]ast.Expr{}
	self, err := parser.ParseExpr("loop + 1")
	if err != nil {
		t.Fatal(err)
	}
	binds["loop"] = self
	consts := map[string]int64{"maxItems": 4}
	tests := []struct {
		expr string
		want int64
		ok   bool
	}{
		{"1_000", 1000, true},
		{"0x10", 16, true},
		{"1.5", 0, false},
		{"-(2)", -2, true},
		{"+2", 2, true},
		{"!maxItems", 0, false},
		{"maxItems + 1", 5, true},
		{"maxItems - 5", -1, true},
		{"maxItems * 2", 8, true},
		{"maxItems / 3", 1, true},
		{"maxItems % 3", 1, true},
		{"7 / 0", 0, false},
		{"7 % 0", 0, false},
		{"1 << 20", 1 << 20, true},
		{"64 >> 2", 16, true},
		{"1 << 63", 0, false},
		{"1 << -1", 0, false},
		{"6 & 3", 2, true},
		{"6 | 1", 7, true},
		{"6 ^ 3", 5, true},
		{"6 &^ 3", 0, false},
		{"unknown + 1", 0, false},
		{"1 + unknown", 0, false},
		{"int64(5)", 5, true},
		{"uint(5, 6)", 0, false},
		{"time.Duration(3)", 3, true},
		{"2 * time.Second", int64(2 * time.Second), true},
		{"time.Fortnight", 0, false},
		{"other.Second", 0, false},
		{"f(1)", 0, false},
		{"loop", 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.expr, func(t *testing.T) {
			expr, err := parser.ParseExpr(tt.expr)
			if err != nil {
				t.Fatal(err)
			}
			got, ok := constValue(expr, consts, binds, 0)
			if ok != tt.ok || (ok && got != tt.want) {
				t.Fatalf("constValue(%s) = %d, %v, want %d, %v", tt.expr, got, ok, tt.want, tt.ok)
			}
		})
	}
}

func TestEdgeFindingsSkipsACallWithFewerArguments(t *testing.T) {
	const src = "package x\n\nfunc Clamp(n int) int {\n\tif n < 0 {\n\t\treturn 0\n\t}\n\treturn n\n}\n"
	// The check reads the test statically, so a call it cannot type still
	// reaches it: one with too few arguments must not be read past its end.
	const test = "package x\n\nimport \"testing\"\n\nfunc TestClamp(t *testing.T) {\n\t_ = Clamp()\n\t_ = Clamp(0)\n\t_ = Clamp(-1)\n}\n"
	dir := edgeDir(t, map[string]string{"change.go": src, "change_test.go": test})
	if findings := edgeFindings(edgeDeps(), dir, edgeAdded(t, dir, "change.go", "change_test.go")); len(findings) != 0 {
		t.Fatalf("findings = %+v, want none: the call with no argument is read past no end", findings)
	}
}

func TestEdgeNameKeepsAGenericReceiversBaseName(t *testing.T) {
	const src = "package x\n\ntype Set[T any] struct{}\n\ntype Pair[K, V any] struct{}\n\nfunc (s *Set[T]) Add(n int) {}\n\nfunc (p (Pair[K, V])) Put(n int) {}\n\nfunc (func()) Odd() {}\n"
	file, err := parser.ParseFile(token.NewFileSet(), "x.go", src, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, decl := range file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok {
			got = append(got, edgeName(fn))
		}
	}
	if want := []string{"Set.Add", "Pair.Put", "?.Odd"}; !slices.Equal(got, want) {
		t.Fatalf("names = %v, want %v", got, want)
	}
}

func TestEdgeFindingsMatchesAFunctionOnlyByAFunctionCall(t *testing.T) {
	const fn = "package x\n\nfunc Reset(n int) int {\n\tif n < 0 {\n\t\treturn 0\n\t}\n\treturn n\n}\n"
	const method = "package x\n\ntype counter struct{}\n\nfunc (counter) Reset(n int) int {\n\tif n < 0 {\n\t\treturn 0\n\t}\n\treturn n\n}\n"
	tests := []struct {
		name, src, call string
		count           int
	}{
		{"a function called bare", fn, "Reset(%s)", 0},
		{"a function called through its package", fn, "x.Reset(%s)", 0},
		{"a function called as a method", fn, "c.Reset(%s)", 1},
		{"a method called on a value", method, "c.Reset(%s)", 0},
		{"a method called bare", method, "Reset(%s)", 1},
		{"a method called through a package", method, "x.Reset(%s)", 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			test := "package x_test\n\nimport (\n\t\"testing\"\n\n\t\"example.com/x\"\n)\n\nfunc TestReset(t *testing.T) {\n\t_ = " +
				fmt.Sprintf(tt.call, "0") + "\n\t_ = " + fmt.Sprintf(tt.call, "-1") + "\n}\n"
			dir := edgeDir(t, map[string]string{"change.go": tt.src, "change_test.go": test})
			if findings := edgeFindings(edgeDeps(), dir, edgeAdded(t, dir, "change.go", "change_test.go")); len(findings) != tt.count {
				t.Fatalf("findings = %+v, want %d", findings, tt.count)
			}
		})
	}
}

func TestEdgeFindingsCountsOnlyCallsInsideTestFunctions(t *testing.T) {
	const src = "package x\n\nfunc Clamp(n int) int {\n\tif n < 0 {\n\t\treturn 0\n\t}\n\treturn n\n}\n"
	tests := []struct {
		name, test string
		count      int
	}{
		{"a helper's calls", "package x\n\nfunc clampEdges() {\n\t_ = Clamp(0)\n\t_ = Clamp(-1)\n}\n", 1},
		{"a test's closure", "package x\n\nimport \"testing\"\n\nfunc TestClamp(t *testing.T) {\n\tt.Run(\"edges\", func(t *testing.T) {\n\t\t_ = Clamp(0)\n\t\t_ = Clamp(-1)\n\t})\n}\n", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := edgeDir(t, map[string]string{"change.go": src, "change_test.go": tt.test})
			if findings := edgeFindings(edgeDeps(), dir, edgeAdded(t, dir, "change.go", "change_test.go")); len(findings) != tt.count {
				t.Fatalf("findings = %+v, want %d", findings, tt.count)
			}
		})
	}
}

func TestEdgeFindingsReportsNoFunctionATestFileDeclares(t *testing.T) {
	const helper = "package x\n\nfunc Clamp(n int) int {\n\tif n < 0 {\n\t\treturn 0\n\t}\n\treturn n\n}\n"
	dir := edgeDir(t, map[string]string{"helper_test.go": helper})
	if findings := edgeFindings(edgeDeps(), dir, edgeAdded(t, dir, "helper_test.go")); len(findings) != 0 {
		t.Fatalf("findings = %+v, want none: a test file is no source of findings", findings)
	}
}

func TestEdgeFindingsReadsAnAliasedImportAsAPackage(t *testing.T) {
	const src = "package x\n\nfunc Reset(n int) int {\n\tif n < 0 {\n\t\treturn 0\n\t}\n\treturn n\n}\n"
	const test = "package x_test\n\nimport (\n\t\"testing\"\n\n\ty \"example.com/x\"\n)\n\nfunc TestReset(t *testing.T) {\n\t_ = y.Reset(0)\n\t_ = y.Reset(-1)\n}\n"
	dir := edgeDir(t, map[string]string{"change.go": src, "change_test.go": test})
	if findings := edgeFindings(edgeDeps(), dir, edgeAdded(t, dir, "change.go", "change_test.go")); len(findings) != 0 {
		t.Fatalf("findings = %+v, want none: y names the package", findings)
	}
}
