package runner

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// writerBase is a package whose parser caps a count the diff never touches.
const writerBase = `package x

const maxItems = 2

type Record struct {
	Values []string
}

func ParseRecord(raw string) (Record, error) {
	if len(raw) > maxItems {
		return Record{}, nil
	}
	return Record{}, nil
}
`

// writerChange adds one writer that neither names the cap nor parses its output.
const writerChange = `package x

func NewRecord(values []string) Record {
	return Record{Values: values}
}
`

func TestWriterFindingsReportsAWriterNoAddedTestRoundTrips(t *testing.T) {
	dir := edgeDir(t, map[string]string{"base.go": writerBase, "change.go": writerChange})
	findings := writerFindings(edgeDeps(), dir, edgeAdded(t, dir, "change.go"))
	if len(findings) != 1 {
		t.Fatalf("findings = %+v, want one", findings)
	}
	for _, want := range []string{"function NewRecord in change.go", "parsed by ParseRecord", "over maxItems"} {
		if !strings.Contains(findings[0].text, want) {
			t.Fatalf("finding = %q, want %q", findings[0].text, want)
		}
	}
	if !findings[0].stable || findings[0].key != writerKey("change.go", "NewRecord") {
		t.Fatalf("finding = %+v, want a stable key by file and function", findings[0])
	}
}

func TestWriterFindingsReadsAPointerResultAndAMethod(t *testing.T) {
	const change = `package x

func (r Record) Copy() *Record {
	return &r
}
`
	dir := edgeDir(t, map[string]string{"base.go": writerBase, "change.go": change})
	findings := writerFindings(edgeDeps(), dir, edgeAdded(t, dir, "change.go"))
	if len(findings) != 1 || !strings.Contains(findings[0].text, "function Record.Copy in change.go") {
		t.Fatalf("findings = %+v, want the method returning a pointer reported", findings)
	}
}

// TestWriterFindingsCountsACapTwoCallsFromTheParser covers a cap in a method the
// parser reaches through another call, named by a constant derived from
// another.
func TestWriterFindingsCountsACapTwoCallsFromTheParser(t *testing.T) {
	const src = `package x

const (
	maxItems  = 3
	maxValues = maxItems + 1
)

type Record struct {
	Values []string
}

func ParseRecord(raw string) (Record, error) {
	if raw == "" {
		return Record{}, nil
	}
	return decodeRecord(raw)
}

func decodeRecord(raw string) (Record, error) {
	record := Record{Values: []string{raw}}
	if err := record.check(); err != nil {
		return Record{}, err
	}
	return record, nil
}

func (r Record) check() error {
	if len(r.Values) > maxValues {
		return errOver
	}
	return nil
}

func NewRecord(values []string) Record {
	return Record{Values: values}
}
`
	dir := edgeDir(t, map[string]string{"change.go": src})
	findings := writerFindings(edgeDeps(), dir, edgeAdded(t, dir, "change.go"))
	if len(findings) != 1 {
		t.Fatalf("findings = %+v, want one", findings)
	}
	if !strings.Contains(findings[0].text, "over maxValues") {
		t.Fatalf("finding = %q, want the derived constant the check names", findings[0].text)
	}
}

// TestWriterFindingsReportsAListCapBeforeACount covers the order: a len check
// bounds a list, which is the cap a writer overruns, so it is named before a
// count of rounds.
func TestWriterFindingsReportsAListCapBeforeACount(t *testing.T) {
	const base = `package x

const (
	maxRounds = 2
	maxItems  = 2
)

type Record struct {
	Round  int
	Values []string
}

func ParseRecord(raw string) (Record, error) {
	record := Record{Round: 1, Values: []string{raw}}
	if record.Round > maxRounds {
		return Record{}, nil
	}
	if len(record.Values) > maxItems {
		return Record{}, nil
	}
	return record, nil
}
`
	const change = `package x

func NewRecord(values []string) Record {
	return Record{Values: values}
}
`
	dir := edgeDir(t, map[string]string{"base.go": base, "change.go": change})
	findings := writerFindings(edgeDeps(), dir, edgeAdded(t, dir, "change.go"))
	if len(findings) != 1 || !strings.Contains(findings[0].text, "over maxItems") {
		t.Fatalf("findings = %+v, want the list cap named before the count", findings)
	}
}

func TestWriterFindingsLeavesAWriterThatCapsOrParsesAlone(t *testing.T) {
	const change = `package x

func Capped(values []string) Record {
	if len(values) > maxItems {
		values = values[:maxItems]
	}
	return Record{Values: values}
}

func Parsed(raw string) Record {
	record, _ := ParseRecord(raw)
	return record
}

func Uncapped(values []string) Record {
	return Record{Values: values}
}
`
	dir := edgeDir(t, map[string]string{"base.go": writerBase, "change.go": change})
	findings := writerFindings(edgeDeps(), dir, edgeAdded(t, dir, "change.go"))
	if len(findings) != 1 || !strings.Contains(findings[0].text, "function Uncapped") {
		t.Fatalf("findings = %+v, want only the writer that neither caps nor parses", findings)
	}
}

// TestWriterFindingsWidensToEveryWriterWhenAPathLineNamingACapChanges covers the
// widened report: a writer the diff never touched is reported too, and a parser
// never is.
func TestWriterFindingsWidensToEveryWriterWhenAPathLineNamingACapChanges(t *testing.T) {
	const base = `package x

type Record struct {
	Values []string
}

func Old(values []string) Record {
	return Record{Values: values}
}
`
	const change = `package x

const maxItems = 2

func ParseRecord(raw string) (Record, error) {
	if len(raw) > maxItems {
		return Record{}, nil
	}
	return Record{}, nil
}

func New(values []string) Record {
	return Record{Values: values}
}
`
	dir := edgeDir(t, map[string]string{"base.go": base, "change.go": change})
	findings := writerFindings(edgeDeps(), dir, edgeAdded(t, dir, "change.go"))
	if len(findings) != 2 {
		t.Fatalf("findings = %+v, want the changed and the untouched writer", findings)
	}
	for _, want := range []string{"function New in change.go", "function Old in base.go"} {
		if !slices.ContainsFunc(findings, func(f pendingFinding) bool { return strings.Contains(f.text, want) }) {
			t.Fatalf("findings = %+v, want one naming %q", findings, want)
		}
	}
	if slices.ContainsFunc(findings, func(f pendingFinding) bool { return strings.Contains(f.text, "ParseRecord in") }) {
		t.Fatalf("findings = %+v, want no parser reported as a writer", findings)
	}
}

// TestPackageParseWritersStopsAtTheCap covers the per-package bound: a package
// with more writers than a scan reports yields no more than the cap.
func TestPackageParseWritersStopsAtTheCap(t *testing.T) {
	const change = `package x

func ARecord(values []string) Record { return Record{Values: values} }

func BRecord(values []string) Record { return Record{Values: values} }

func CRecord(values []string) Record { return Record{Values: values} }

func DRecord(values []string) Record { return Record{Values: values} }
`
	dir := edgeDir(t, map[string]string{"base.go": writerBase, "change.go": change})
	added := edgeAdded(t, dir, "change.go")
	p := readPackage(edgeDeps().Logger, dir, ".")
	p.capPaths(added)
	if got := p.writers(dir, ".", added); len(got) != maxWriterFindings {
		t.Fatalf("findings = %+v, want %d", got, maxWriterFindings)
	}
}

// TestWriterFindingsReportsAtMostThree covers the cap across directories.
func TestWriterFindingsReportsAtMostThree(t *testing.T) {
	const change = `package x

func ARecord(values []string) Record { return Record{Values: values} }

func BRecord(values []string) Record { return Record{Values: values} }

func CRecord(values []string) Record { return Record{Values: values} }

func DRecord(values []string) Record { return Record{Values: values} }
`
	dir := edgeDir(t, map[string]string{"base.go": writerBase, "change.go": change})
	findings := writerFindings(edgeDeps(), dir, edgeAdded(t, dir, "change.go"))
	if len(findings) != maxWriterFindings {
		t.Fatalf("findings = %+v, want %d", findings, maxWriterFindings)
	}
	for i, want := range []string{"ARecord", "BRecord", "CRecord"} {
		if !strings.Contains(findings[i].text, want) {
			t.Fatalf("finding %d = %q, want %s: source order", i, findings[i].text, want)
		}
	}
}

// TestWriterFindingsLeavesOutOfScopeWritersAlone covers what the check never
// reads: a generic type, a writer returning the type inside a slice or a struct,
// and a method returning nothing.
func TestWriterFindingsLeavesOutOfScopeWritersAlone(t *testing.T) {
	const src = `package x

const maxItems = 2

type Record struct {
	Values []string
}

func ParseRecord(raw string) (Record, error) {
	if len(raw) > maxItems {
		return Record{}, nil
	}
	return Record{}, nil
}

type Box[T any] struct {
	Value T
}

func ParseBox[T any](raw string) (Box[T], error) {
	return Box[T]{}, nil
}

func Records(values []string) []Record {
	return []Record{{Values: values}}
}

func Wrapped(values []string) struct{ R Record } {
	return struct{ R Record }{}
}

func (r *Record) Reset() {
	r.Values = nil
}
`
	dir := edgeDir(t, map[string]string{"change.go": src})
	if findings := writerFindings(edgeDeps(), dir, edgeAdded(t, dir, "change.go")); len(findings) != 0 {
		t.Fatalf("findings = %+v, want none: every writer is out of scope", findings)
	}
}

// loggedDeps are the deps the check needs, with a logger that keeps its lines.
func loggedDeps(t *testing.T) (BuildDeps, *strings.Builder) {
	t.Helper()
	logs := &strings.Builder{}
	deps := edgeDeps()
	deps.Logger = slog.New(slog.NewTextHandler(logs, nil))
	return deps, logs
}

func TestWriterFindingsSkipsADirectoryItCannotRead(t *testing.T) {
	deps, logs := loggedDeps(t)
	findings := writerFindings(deps, t.TempDir(), map[string][]int{"gone/change.go": {1}})
	if len(findings) != 0 {
		t.Fatalf("findings = %+v, want none", findings)
	}
	if !strings.Contains(logs.String(), "writerScanSkipped") || !strings.Contains(logs.String(), "reason=unreadable") {
		t.Fatalf("logs = %q, want the directory it could not read logged", logs.String())
	}
}

func TestWriterFindingsLeavesTestSourcesOut(t *testing.T) {
	const test = `package x

const maxItems = 2

type Record struct {
	Values []string
}

func ParseRecord(raw string) (Record, error) {
	if len(raw) > maxItems {
		return Record{}, nil
	}
	return Record{}, nil
}
`
	dir := edgeDir(t, map[string]string{"base_test.go": test, "change.go": writerChange})
	if findings := writerFindings(edgeDeps(), dir, edgeAdded(t, dir, "change.go")); len(findings) != 0 {
		t.Fatalf("findings = %+v, want none: a test file is no source the package parses", findings)
	}
}

func TestWriterFindingsLogsASourceItCannotParse(t *testing.T) {
	dir := edgeDir(t, map[string]string{"broken.go": "package x\n\nfunc (\n", "change.go": writerChange})
	deps, logs := loggedDeps(t)
	findings := writerFindings(deps, dir, edgeAdded(t, dir, "change.go"))
	if len(findings) != 0 {
		t.Fatalf("findings = %+v, want none", findings)
	}
	if !strings.Contains(logs.String(), "reason=unparsable") {
		t.Fatalf("logs = %q, want the file it could not parse logged", logs.String())
	}
}

func TestWriterFindingsLogsASourceItCannotRead(t *testing.T) {
	dir := edgeDir(t, map[string]string{"change.go": writerChange})
	if err := os.Symlink("/nonexistent/host/broken.go", filepath.Join(dir, "broken.go")); err != nil {
		t.Fatal(err)
	}
	deps, logs := loggedDeps(t)
	findings := writerFindings(deps, dir, edgeAdded(t, dir, "change.go"))
	if len(findings) != 0 {
		t.Fatalf("findings = %+v, want none", findings)
	}
	if !strings.Contains(logs.String(), "reason=unreadable") {
		t.Fatalf("logs = %q, want the file it could not read logged", logs.String())
	}
}

func TestWriterFindingsLogsATestFileItCannotParse(t *testing.T) {
	dir := edgeDir(t, map[string]string{"base.go": writerBase, "change.go": writerChange, "change_test.go": "package x\n\nfunc (\n"})
	deps, logs := loggedDeps(t)
	findings := writerFindings(deps, dir, edgeAdded(t, dir, "change.go", "change_test.go"))
	if len(findings) != 1 {
		t.Fatalf("findings = %+v, want the writer finding: no test file was read", findings)
	}
	if !strings.Contains(logs.String(), "file=change_test.go") || !strings.Contains(logs.String(), "reason=unparsable") {
		t.Fatalf("logs = %q, want the test file it could not parse logged", logs.String())
	}
}

// chainSource is a package whose parser reaches its cap depth calls on.
func chainSource(depth int) string {
	var b strings.Builder
	b.WriteString("package x\n\nconst maxItems = 2\n\ntype Record struct {\n\tValues []string\n}\n\nfunc ParseRecord(raw string) (Record, error) {\n\treturn step0(raw)\n}\n")
	for i := 0; i < depth; i++ {
		fmt.Fprintf(&b, "\nfunc step%d(raw string) (Record, error) {\n\treturn step%d(raw)\n}\n", i, i+1)
	}
	fmt.Fprintf(&b, "\nfunc step%d(raw string) (Record, error) {\n\tif len(raw) > maxItems {\n\t\treturn Record{}, nil\n\t}\n\treturn Record{}, nil\n}\n", depth)
	b.WriteString("\nfunc NewRecord(values []string) Record {\n\treturn Record{Values: values}\n}\n")
	return b.String()
}

func TestWriterFindingsStopsFollowingCallsAtItsDepth(t *testing.T) {
	tests := []struct {
		depth int
		want  int
	}{
		{2, 1},
		{maxParsePathDepth + 4, 0},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprintf("depth %d", tt.depth), func(t *testing.T) {
			dir := edgeDir(t, map[string]string{"change.go": chainSource(tt.depth)})
			if findings := writerFindings(edgeDeps(), dir, edgeAdded(t, dir, "change.go")); len(findings) != tt.want {
				t.Fatalf("findings = %+v, want %d: the cap sits %d calls from the parser", findings, tt.want, tt.depth)
			}
		})
	}
}

func TestWriterFindingsFollowsARecursivePathOnce(t *testing.T) {
	const src = `package x

const maxItems = 2

type Record struct {
	Values []string
}

func ParseRecord(raw string) (Record, error) {
	return decodeRecord(raw, 0)
}

func decodeRecord(raw string, depth int) (Record, error) {
	if depth > 0 {
		return decodeRecord(raw, depth-1)
	}
	if len(raw) > maxItems {
		return Record{}, nil
	}
	return Record{}, nil
}

func NewRecord(values []string) Record {
	return Record{Values: values}
}
`
	dir := edgeDir(t, map[string]string{"change.go": src})
	if findings := writerFindings(edgeDeps(), dir, edgeAdded(t, dir, "change.go")); len(findings) != 1 {
		t.Fatalf("findings = %+v, want the finding: a recursive path still reaches its cap", findings)
	}
}

func TestWriterFindingsNeedsALimitConstantForACount(t *testing.T) {
	const src = `package x

const kindHigh = 2

type Record struct {
	Kind int
}

func ParseRecord(raw string) (Record, error) {
	record := Record{Kind: 1}
	if record.Kind > kindHigh {
		return Record{}, nil
	}
	return record, nil
}

func NewRecord(values []string) Record {
	return Record{Kind: 1}
}
`
	dir := edgeDir(t, map[string]string{"change.go": src})
	if findings := writerFindings(edgeDeps(), dir, edgeAdded(t, dir, "change.go")); len(findings) != 0 {
		t.Fatalf("findings = %+v, want none: a field over an ordinary constant is no cap", findings)
	}
}

func TestWriterFindingsNeedsAnErrorResult(t *testing.T) {
	const src = `package x

const maxItems = 2

type Record struct {
	Values []string
}

func ParseRecord(raw string) Record {
	if len(raw) > maxItems {
		return Record{}
	}
	return Record{}
}

func NewRecord(values []string) Record {
	return Record{Values: values}
}
`
	dir := edgeDir(t, map[string]string{"change.go": src})
	if findings := writerFindings(edgeDeps(), dir, edgeAdded(t, dir, "change.go")); len(findings) != 0 {
		t.Fatalf("findings = %+v, want none: a function with no error result parses nothing", findings)
	}
}

func TestWriterFindingsReadsANamedResultBesideAString(t *testing.T) {
	const src = `package x

const maxItems = 2

type Record struct {
	Values []string
}

func ParseRecord(raw string) (Record, string, error) {
	if len(raw) > maxItems {
		return Record{}, "", nil
	}
	return Record{}, raw, nil
}

func NewRecord(values []string) Record {
	return Record{Values: values}
}
`
	dir := edgeDir(t, map[string]string{"change.go": src})
	findings := writerFindings(edgeDeps(), dir, edgeAdded(t, dir, "change.go"))
	if len(findings) != 1 || !strings.Contains(findings[0].text, "parsed by ParseRecord") {
		t.Fatalf("findings = %+v, want the Record result read past the string", findings)
	}
}

func TestWriterFindingsLeavesAnotherPackagesCallOutOfThePath(t *testing.T) {
	const src = `package x

import "errors"

const maxCalls = 2

type Record struct {
	Values []string
	Kind   int
}

func ParseRecord(raw string) (Record, error) {
	if raw == "" {
		return Record{}, errors.New("empty")
	}
	return Record{}, nil
}

func New(record Record) error {
	if record.Kind > maxCalls {
		return nil
	}
	return nil
}

func NewRecord(values []string) Record {
	return Record{Values: values}
}
`
	dir := edgeDir(t, map[string]string{"change.go": src})
	if findings := writerFindings(edgeDeps(), dir, edgeAdded(t, dir, "change.go")); len(findings) != 0 {
		t.Fatalf("findings = %+v, want none: errors.New reaches no local New", findings)
	}
}

func TestWriterFindingsNeedsTheCapInTheWriterCall(t *testing.T) {
	const test = `package x

import (
	"strings"
	"testing"
)

func TestNewRecordRuns(t *testing.T) {
	limit := maxItems + 1
	_ = limit
	record := NewRecord([]string{"a"})
	if _, err := ParseRecord(strings.Join(record.Values, ",")); err != nil {
		t.Fatalf("ParseRecord = %v", err)
	}
}
`
	dir := edgeDir(t, map[string]string{"base.go": writerBase, "change.go": writerChange, "change_test.go": test})
	findings := writerFindings(edgeDeps(), dir, edgeAdded(t, dir, "change.go", "change_test.go"))
	if len(findings) != 1 {
		t.Fatalf("findings = %+v, want the finding: the cap is no part of the writer's input", findings)
	}
}

func TestWriterFindingsFollowsAHelperChain(t *testing.T) {
	const test = `package x

import (
	"strings"
	"testing"
)

func recordAtCap() Record {
	return innerRecordAtCap()
}

func innerRecordAtCap() Record {
	return NewRecord(make([]string, maxItems+1))
}

func TestNewRecordAtItsCapParses(t *testing.T) {
	if _, err := ParseRecord(strings.Join(recordAtCap().Values, ",")); err == nil {
		t.Fatal("ParseRecord accepted a record over maxItems")
	}
}
`
	dir := edgeDir(t, map[string]string{"base.go": writerBase, "change.go": writerChange, "change_test.go": test})
	if findings := writerFindings(edgeDeps(), dir, edgeAdded(t, dir, "change.go", "change_test.go")); len(findings) != 0 {
		t.Fatalf("findings = %+v, want none: the second helper builds one at the cap", findings)
	}
}

// TestWriterFindingsReadsTheRoundTripThroughATestHelper covers a test that
// builds the writer's output at the cap in a helper and parses it.
func TestWriterFindingsReadsTheRoundTripThroughATestHelper(t *testing.T) {
	const test = `package x

import (
	"strings"
	"testing"
)

func recordAtCap() Record {
	return NewRecord(make([]string, maxItems+1))
}

func TestNewRecordAtItsCapParses(t *testing.T) {
	if _, err := ParseRecord(strings.Join(recordAtCap().Values, ",")); err == nil {
		t.Fatal("ParseRecord accepted a record over maxItems")
	}
}
`
	dir := edgeDir(t, map[string]string{"base.go": writerBase, "change.go": writerChange, "change_test.go": test})
	if findings := writerFindings(edgeDeps(), dir, edgeAdded(t, dir, "change.go", "change_test.go")); len(findings) != 0 {
		t.Fatalf("findings = %+v, want none: the helper builds one at the cap", findings)
	}
}

// TestMutantScanReportsWriterFindingsAfterTheMutantsWithoutCountingThem is AC5:
// the writer findings come after the mutants, take no probe, and leave the
// mutant cap and the untested count alone.
func TestMutantScanReportsWriterFindingsAfterTheMutantsWithoutCountingThem(t *testing.T) {
	// One guard short of the cap, plus ParseRecord's, fills the cap exactly, so a
	// writer finding that took a probe slot would leave a mutant unprobed.
	var src strings.Builder
	src.WriteString("package x\n")
	for i := range maxMutantsPerScan - 1 {
		fmt.Fprintf(&src, "\nfunc f%d(err error) error {\n\tif err != nil {\n\t\treturn err\n\t}\n\treturn nil\n}\n", i)
	}
	src.WriteString(`
const maxItems = 2

type Record struct {
	Values []string
}

func ParseRecord(raw string) (Record, error) {
	if len(raw) > maxItems {
		return Record{}, nil
	}
	return Record{}, nil
}

func NewRecord(values []string) Record {
	return Record{Values: values}
}
`)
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
		t.Fatalf("probed %d mutants, want %d: the writer finding takes no probe", calls, maxMutantsPerScan)
	}
	if len(unprobed) != 0 {
		t.Fatalf("unprobed = %+v, want none: the writer finding is no mutant", unprobed)
	}
	// Every mutant the fixture adds is probed once, so the findings are those
	// mutants and the writer finding alone.
	if len(findings) != calls+1 {
		t.Fatalf("findings = %d for %d probes, want the mutants and the writer finding", len(findings), calls)
	}
	last := findings[len(findings)-1]
	if !strings.Contains(last.text, "function NewRecord in extra.go") {
		t.Fatalf("last finding = %q, want the writer finding after the mutants", last.text)
	}
}

// TestMutantScanReportsAWriterNoAddedTestRoundTripsAtItsCap is AC6: each of the
// criteria has a fixture beside the mutation probe's own, whose weak test
// produces the writer finding and whose strong test leaves none.
func TestMutantScanReportsAWriterNoAddedTestRoundTripsAtItsCap(t *testing.T) {
	tests := []struct {
		kind string
		want []string
		not  []string
	}{
		{"parsedpath", []string{"function NewRecord in change.go", "parsed by ParseRecord", "over maxValues"}, nil},
		{"parsedwriter", []string{"function NewRecord in change.go", "parsed by ParseRecord", "over maxItems"}, []string{"OldRecord"}},
		{"writerpass", []string{"function OldRecord in base.go", "parsed by ParseRecord", "over maxItems"},
			[]string{"CappedRecord", "ParsedRecord", "ParseRecord in"}},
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
				return strings.Contains(f.text, "no added test builds one")
			})
			if at < 0 {
				t.Fatalf("findings = %+v, want the writer finding", findings)
			}
			for _, want := range tt.want {
				if !strings.Contains(findings[at].text, want) {
					t.Fatalf("finding = %q, want %q", findings[at].text, want)
				}
			}
			for _, not := range tt.not {
				if slices.ContainsFunc(findings, func(f pendingFinding) bool { return strings.Contains(f.text, not) }) {
					t.Fatalf("findings = %+v, want none naming %q", findings, not)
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

// scanWriters is the writer findings for files, with every line of each named
// file added.
func scanWriters(t *testing.T, files map[string]string, changed ...string) []pendingFinding {
	t.Helper()
	dir := edgeDir(t, files)
	return writerFindings(edgeDeps(), dir, edgeAdded(t, dir, changed...))
}

func TestWriterFindingsReportsAtMostThreeAcrossDirectories(t *testing.T) {
	const change = `package x

func ARecord(values []string) Record { return Record{Values: values} }

func BRecord(values []string) Record { return Record{Values: values} }
`
	findings := scanWriters(t, map[string]string{
		"a/base.go": writerBase, "a/change.go": change,
		"b/base.go": writerBase, "b/change.go": change,
	}, "a/change.go", "b/change.go")
	if len(findings) != maxWriterFindings {
		t.Fatalf("findings = %+v, want %d: two per directory, capped across them", findings, maxWriterFindings)
	}
}

func TestWriterFindingsReadsACapDeclaredByAnImplicitRepeat(t *testing.T) {
	const src = `package x

const maxItems = 2

const (
	maxValues = maxItems + 1
	maxCopies
)

type Record struct {
	Values []string
}

func ParseRecord(raw string) (Record, error) {
	if len(raw) > maxCopies {
		return Record{}, nil
	}
	return Record{}, nil
}

func NewRecord(values []string) Record {
	if len(values) > maxItems {
		values = values[:maxItems]
	}
	return Record{Values: values}
}
`
	if findings := scanWriters(t, map[string]string{"change.go": src}, "change.go"); len(findings) != 0 {
		t.Fatalf("findings = %+v, want none: maxCopies repeats maxItems + 1, which NewRecord names", findings)
	}
}

func TestWriterFindingsReadsAConstantListShorterThanItsNames(t *testing.T) {
	const src = `package x

const maxItems, maxCopies = 2

type Record struct {
	Values []string
}

func ParseRecord(raw string) (Record, error) {
	if len(raw) > maxItems {
		return Record{}, nil
	}
	return Record{}, nil
}

func NewRecord(values []string) Record {
	return Record{Values: values}
}
`
	if findings := scanWriters(t, map[string]string{"change.go": src}, "change.go"); len(findings) != 1 {
		t.Fatalf("findings = %+v, want the finding from source that does not compile", findings)
	}
}

func TestWriterFindingsEndsAConstantCycle(t *testing.T) {
	const src = `package x

const (
	maxItems  = maxValues
	maxValues = maxItems
)

type Record struct {
	Values []string
}

func ParseRecord(raw string) (Record, error) {
	if len(raw) > maxItems {
		return Record{}, nil
	}
	return Record{}, nil
}

func NewRecord(values []string) Record {
	return Record{Values: values}
}
`
	if findings := scanWriters(t, map[string]string{"change.go": src}, "change.go"); len(findings) != 1 {
		t.Fatalf("findings = %+v, want the finding: a cycle in source that does not compile ends", findings)
	}
}

func TestWriterFindingsFollowsAGenericCallOnThePath(t *testing.T) {
	const src = `package x

const maxItems = 2

type Record struct {
	Values []string
}

func ParseRecord(raw string) (Record, error) {
	return check[string](raw)
}

func check[T any](raw string) (Record, error) {
	if len(raw) > maxItems {
		return Record{}, nil
	}
	return Record{}, nil
}

func NewRecord(values []string) Record {
	return Record{Values: values}
}
`
	if findings := scanWriters(t, map[string]string{"change.go": src}, "change.go"); len(findings) != 1 {
		t.Fatalf("findings = %+v, want the finding: the cap sits in a generic function the parser calls", findings)
	}
}

func TestWriterFindingsReadsOnlyACapAboveANamedConstant(t *testing.T) {
	tests := []struct {
		name, check string
		want        int
	}{
		{"above", "len(raw) > maxItems", 1},
		{"above, reversed", "maxItems < len(raw)", 1},
		{"a literal", "len(raw) > 5", 0},
		{"a floor", "len(raw) < maxItems", 0},
		{"a floor, reversed", "maxItems >= len(raw)", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			src := "package x\n\nconst maxItems = 2\n\ntype Record struct {\n\tValues []string\n}\n\n" +
				"func ParseRecord(raw string) (Record, error) {\n\tif " + tt.check + " {\n\t\treturn Record{}, nil\n\t}\n\treturn Record{}, nil\n}\n\n" +
				"func NewRecord(values []string) Record {\n\treturn Record{Values: values}\n}\n"
			if findings := scanWriters(t, map[string]string{"change.go": src}, "change.go"); len(findings) != tt.want {
				t.Fatalf("findings = %+v, want %d for %s", findings, tt.want, tt.check)
			}
		})
	}
}

func TestWriterFindingsReadsACapInASwitchCase(t *testing.T) {
	const src = `package x

const maxItems = 2

type Record struct {
	Values []string
}

func ParseRecord(raw string) (Record, error) {
	switch {
	case raw == "":
		return Record{}, nil
	case len(raw) > maxItems:
		return Record{}, nil
	}
	return Record{}, nil
}

func NewRecord(values []string) Record {
	return Record{Values: values}
}
`
	findings := scanWriters(t, map[string]string{"change.go": src}, "change.go")
	if len(findings) != 1 || !strings.Contains(findings[0].text, "over maxItems") {
		t.Fatalf("findings = %+v, want the cap a case rejects", findings)
	}
}

func TestWriterFindingsWidensOnlyTheTypeWhosePathChanged(t *testing.T) {
	const base = `package x

const maxNotes = 2

type Note struct {
	Lines []string
}

func ParseNote(raw string) (Note, error) {
	if len(raw) > maxNotes {
		return Note{}, nil
	}
	return Note{}, nil
}

func OldNote(lines []string) Note {
	return Note{Lines: lines}
}

type Record struct {
	Values []string
}

func OldRecord(values []string) Record {
	return Record{Values: values}
}
`
	const change = `package x

const maxItems = 2

func ParseRecord(raw string) (Record, error) {
	if len(raw) > maxItems {
		return Record{}, nil
	}
	return Record{}, nil
}
`
	findings := scanWriters(t, map[string]string{"base.go": base, "change.go": change}, "change.go")
	if len(findings) != 1 || !strings.Contains(findings[0].text, "function OldRecord") {
		t.Fatalf("findings = %+v, want only OldRecord: Note's path is unchanged", findings)
	}
}

// writerRoundTrip is the finding count for writerBase and writerChange with an
// added test file holding test.
func writerRoundTrip(t *testing.T, test string) int {
	t.Helper()
	return len(scanWriters(t, map[string]string{"base.go": writerBase, "change.go": writerChange, "change_test.go": test}, "change.go", "change_test.go"))
}

func TestWriterFindingsNeedsTheParsedValueToComeFromTheCall(t *testing.T) {
	tests := []struct {
		name, body string
		want       int
	}{
		{"parsed at the cap", `record := NewRecord(make([]string, maxItems+1))
	_, _ = ParseRecord(strings.Join(record.Values, ","))`, 0},
		{"through a bound input", `values := make([]string, maxItems+1)
	record := NewRecord(values)
	_, _ = ParseRecord(strings.Join(record.Values, ","))`, 0},
		{"the cap call discarded", `_ = NewRecord(make([]string, maxItems+1))
	record := NewRecord(nil)
	_, _ = ParseRecord(strings.Join(record.Values, ","))`, 1},
		{"the cap in another call", `_ = make([]string, maxItems+1)
	record := NewRecord(nil)
	_, _ = ParseRecord(strings.Join(record.Values, ","))`, 1},
		{"handed to no parser", `record := NewRecord(make([]string, maxItems+1))
	_ = strings.Join(record.Values, ",")`, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			test := "package x\n\nimport (\n\t\"strings\"\n\t\"testing\"\n)\n\nfunc TestNewRecord(t *testing.T) {\n\t" + tt.body + "\n}\n"
			if got := writerRoundTrip(t, test); got != tt.want {
				t.Fatalf("findings = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestWriterFindingsReadsAMethodWritersReceiverAsItsInput(t *testing.T) {
	const change = `package x

func (r Record) Copy() Record {
	return Record{Values: append([]string(nil), r.Values...)}
}
`
	const test = `package x

import (
	"strings"
	"testing"
)

func TestCopyAtItsCap(t *testing.T) {
	big := Record{Values: make([]string, maxItems+1)}
	copied := big.Copy()
	if _, err := ParseRecord(strings.Join(copied.Values, ",")); err == nil {
		t.Fatal("ParseRecord accepted a copy over maxItems")
	}
}
`
	findings := scanWriters(t, map[string]string{"base.go": writerBase, "change.go": change, "change_test.go": test}, "change.go", "change_test.go")
	if len(findings) != 0 {
		t.Fatalf("findings = %+v, want none: the receiver is built at the cap", findings)
	}
}

func TestWriterFindingsEndsAHelperThatCallsItself(t *testing.T) {
	const test = `package x

import (
	"strings"
	"testing"
)

func again(n int) Record {
	if n > 0 {
		return again(n - 1)
	}
	return Record{}
}

func TestNewRecord(t *testing.T) {
	_, _ = ParseRecord(strings.Join(again(1).Values, ","))
}
`
	if got := writerRoundTrip(t, test); got != 1 {
		t.Fatalf("findings = %d, want the finding: a recursive helper never reaches the writer", got)
	}
}

func TestWriterFindingsLogsATestFileItCannotRead(t *testing.T) {
	dir := edgeDir(t, map[string]string{"base.go": writerBase, "change.go": writerChange})
	if err := os.Symlink("/nonexistent/host/change_test.go", filepath.Join(dir, "change_test.go")); err != nil {
		t.Fatal(err)
	}
	added := edgeAdded(t, dir, "change.go")
	added["change_test.go"] = []int{1}
	deps, logs := loggedDeps(t)
	if findings := writerFindings(deps, dir, added); len(findings) != 1 {
		t.Fatalf("findings = %+v, want the writer finding: no test file was read", findings)
	}
	if !strings.Contains(logs.String(), "file=change_test.go") || !strings.Contains(logs.String(), "reason=unreadable") {
		t.Fatalf("logs = %q, want the test file it could not read logged", logs.String())
	}
}

func TestWriterFindingsMatchesAParserCallByWhatItCalls(t *testing.T) {
	tests := []struct {
		name, writer string
		want         int
	}{
		{"another package's parser", "r, _ := other.ParseRecord(\"\")\n\treturn r", 1},
		{"the package's own parser", "r, _ := ParseRecord(\"\")\n\treturn r", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			change := "package x\n\nimport \"example.com/other\"\n\nfunc NewRecord() Record {\n\t" + tt.writer + "\n}\n"
			if got := scanWriters(t, map[string]string{"base.go": writerBase, "change.go": change}, "change.go"); len(got) != tt.want {
				t.Fatalf("findings = %+v, want %d", got, tt.want)
			}
		})
	}
}

func TestWriterFindingsReadsAMethodParserCalledOnAValue(t *testing.T) {
	const src = `package x

const maxItems = 2

type Record struct {
	Values []string
}

type Decoder struct{}

func (Decoder) ParseRecord(raw string) (Record, error) {
	if len(raw) > maxItems {
		return Record{}, nil
	}
	return Record{}, nil
}

func NewRecord(d Decoder) Record {
	r, _ := d.ParseRecord("")
	return r
}

func (Decoder) check(raw string) (Record, error) {
	return Record{}, nil
}

func CheckedRecord(d Decoder) Record {
	r, _ := d.check("")
	return r
}
`
	got := scanWriters(t, map[string]string{"change.go": src}, "change.go")
	if len(got) != 1 || !strings.Contains(got[0].text, "function CheckedRecord") {
		t.Fatalf("findings = %+v, want only CheckedRecord: NewRecord parses its output through the method", got)
	}
}

func TestWriterFindingsMatchesATestsCallsByPackage(t *testing.T) {
	tests := []struct {
		name, pkg, qual string
		want            int
	}{
		{"an external test of the package", "x_test", "x.", 0},
		{"another package's same names", "x", "other.", 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			test := "package " + tt.pkg + "\n\nimport (\n\t\"strings\"\n\t\"testing\"\n)\n\n" +
				"func TestNewRecord(t *testing.T) {\n\trecord := " + tt.qual + "NewRecord(make([]string, maxItems+1))\n" +
				"\t_, _ = " + tt.qual + "ParseRecord(strings.Join(record.Values, \",\"))\n}\n"
			if got := writerRoundTrip(t, test); got != tt.want {
				t.Fatalf("findings = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestWriterFindingsReadsOnlyHelpersTheTestCallsByName(t *testing.T) {
	tests := []struct{ name, helper, call string }{
		{"a helper that builds at the cap", "func Join(_ []string, _ string) string {\n\treturn strings.Join(NewRecord(make([]string, maxItems+1)).Values, \",\")\n}\n", ""},
		{"a helper that round-trips", "func Join(_ []string, _ string) string {\n\tr := NewRecord(make([]string, maxItems+1))\n\t_, _ = ParseRecord(strings.Join(r.Values, \",\"))\n\treturn \"\"\n}\n", ""},
		{"a helper also called by name", "func Join(_ []string, _ string) string {\n\treturn strings.Join(NewRecord(make([]string, maxItems+1)).Values, \",\")\n}\n", "\t_ = Join(nil, \"\")\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			test := "package x\n\nimport (\n\t\"strings\"\n\t\"testing\"\n)\n\n" + tt.helper +
				"\nfunc TestNewRecord(t *testing.T) {\n" + tt.call + "\trecord := NewRecord(nil)\n\t_, _ = ParseRecord(strings.Join(record.Values, \",\"))\n}\n"
			if got := writerRoundTrip(t, test); got != 1 {
				t.Fatalf("findings = %d, want the finding: strings.Join is no call of the test's Join", got)
			}
		})
	}
}

func TestWriterFindingsReadsALengthBoundToAName(t *testing.T) {
	tests := []struct {
		name, body string
		want       int
	}{
		{"a bound length", "n := len(raw)\n\tif n > maxItems {\n\t\treturn Record{}, nil\n\t}", 1},
		{"a plain counter", "if depth > maxItems {\n\t\treturn Record{}, nil\n\t}", 0},
		{"a bound result of another call", "n := score(raw)\n\tif n > threshold {\n\t\treturn Record{}, nil\n\t}", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			src := "package x\n\nconst (\n\tmaxItems  = 2\n\tthreshold = 2\n)\n\nfunc score(raw string) int { return len(raw) }\n\ntype Record struct {\n\tValues []string\n}\n\n" +
				"func ParseRecord(raw string, depth int) (Record, error) {\n\t" + tt.body + "\n\treturn Record{}, nil\n}\n\n" +
				"func NewRecord(values []string) Record {\n\treturn Record{Values: values}\n}\n"
			if got := scanWriters(t, map[string]string{"change.go": src}, "change.go"); len(got) != tt.want {
				t.Fatalf("findings = %+v, want %d", got, tt.want)
			}
		})
	}
}

func TestWriterFindingsNeedsTheBranchToReturn(t *testing.T) {
	tests := []struct {
		name, body string
		want       int
	}{
		{"a case that returns", "switch {\n\tcase len(raw) > maxItems:\n\t\treturn Record{}, nil\n\t}", 1},
		{"a case that breaks", "switch {\n\tcase len(raw) > maxItems:\n\t\tbreak\n\t}", 0},
		{"a loop that skips", "for range 2 {\n\t\tif len(raw) > maxItems {\n\t\t\tcontinue\n\t\t}\n\t}", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			src := "package x\n\nconst maxItems = 2\n\ntype Record struct {\n\tValues []string\n}\n\n" +
				"func ParseRecord(raw string) (Record, error) {\n\t" + tt.body + "\n\treturn Record{}, nil\n}\n\n" +
				"func NewRecord(values []string) Record {\n\treturn Record{Values: values}\n}\n"
			if got := scanWriters(t, map[string]string{"change.go": src}, "change.go"); len(got) != tt.want {
				t.Fatalf("findings = %+v, want %d", got, tt.want)
			}
		})
	}
}

func TestWriterFindingsReportsABoundLengthBeforeACount(t *testing.T) {
	const src = `package x

const (
	maxRounds = 2
	maxItems  = 2
)

type Record struct {
	Round  int
	Values []string
}

func ParseRecord(raw string) (Record, error) {
	record := Record{Round: 1, Values: []string{raw}}
	if record.Round > maxRounds {
		return Record{}, nil
	}
	n := len(record.Values)
	if n > maxItems {
		return Record{}, nil
	}
	return record, nil
}

func NewRecord(values []string) Record {
	return Record{Values: values}
}
`
	findings := scanWriters(t, map[string]string{"change.go": src}, "change.go")
	if len(findings) != 1 || !strings.Contains(findings[0].text, "over maxItems") {
		t.Fatalf("findings = %+v, want the bound length named before the count", findings)
	}
}
