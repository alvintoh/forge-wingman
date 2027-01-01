package runner

import (
	"bytes"
	"cmp"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"math"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// guardProbeTimeout bounds one probe, under whatever the run's budget leaves:
// one package's tests, with the module cache warm and the package built from
// scratch inside the checks container.
const guardProbeTimeout = 5 * time.Minute

// guardDiscoveryTimeout bounds the one container run that reads every changed
// web source's guards, under whatever the scan's budget leaves.
const guardDiscoveryTimeout = time.Minute

// maxMutantsPerScan bounds how many mutants one scan tries. Each probe runs a
// package's tests, so a diff adding many of them would spend the stage's whole
// budget: the scan probes this many and reports the rest as unprobed, which the
// PR notes count.
const maxMutantsPerScan = 12

// maxMutantsPerReviewScan bounds the mutants a post-fix scan tries that no scan
// tried before; the findings it re-checks are bounded by withinBudget alone. The
// review stage pays for it: a probe of internal/runner's tests, measured at
// about 180 s, is the slowest, so three spend under half of nfr1ReviewFloor and
// leave the rest for the re-review and a second fix round.
const maxMutantsPerReviewScan = 3

// guardsScript is the program bun runs in the checks container to list the
// guards in the web sources it is given, with the branch's own TypeScript
// compiler.
//
//go:embed guards_ts.js
var guardsScript string

// bunRan matches the summary bun test ends a run that ran tests with.
var bunRan = regexp.MustCompile(`(?m)^Ran [1-9][0-9]* tests? across `)

// bunTestFailed matches the line bun test prints for a test that failed, which
// a file that fails to load does not produce.
var bunTestFailed = regexp.MustCompile(`(?m)^\(fail\) `)

// mutantVerdict is what probing one mutant established.
type mutantVerdict int

const (
	// mutantCovered is a mutant whose break failed a test.
	mutantCovered mutantVerdict = iota
	// mutantUncovered is a mutant whose break every test survived.
	mutantUncovered
	// mutantUnprobed is a mutant no verdict was reached for: its probe could not
	// run, or the budget ran out first.
	mutantUnprobed
)

// mutantKind is the way one mutant breaks an added line.
type mutantKind int

const (
	// mutantGuard makes an if statement's condition false.
	mutantGuard mutantKind = iota
	// mutantCall deletes a call statement whose result nothing uses.
	mutantCall
	// mutantElement drops an element from a slice or map literal.
	mutantElement
	// mutantLiteral changes a number or string literal passed as an argument.
	mutantLiteral
	// mutantOrder swaps two adjacent statements or case clauses.
	mutantOrder
)

// words are what the finding says the mutant broke and how.
func (k mutantKind) words() (noun, verb string) {
	switch k {
	case mutantGuard:
		return "guard", "removed"
	case mutantCall:
		return "call", "removed"
	case mutantElement:
		return "element", "dropped"
	case mutantLiteral:
		return "literal", "changed"
	case mutantOrder:
		return "statements", "swapped"
	}
	panic(fmt.Sprintf("mutant kind %d has no words", k))
}

// mutant is one change the scan makes to a line the diff adds, and the smallest
// such change a test should notice: a guard's condition made false, a call
// statement deleted, a slice or map element dropped, a literal argument
// changed, or two adjacent statements swapped. A mutant every test survives is
// the finding, which the walkthrough finds by breaking the line rather than by
// naming it.
type mutant struct {
	// file is the mutant's path, relative to the worktree.
	file string
	// pkg names the tests that cover it: the go test pattern for the package
	// that holds it, or webDir for a web source.
	pkg string
	// web is set for a TypeScript guard, probed with the web tests.
	web bool
	// line is the line the mutant starts on, in the file as it now stands.
	line int
	// kind is how the mutant breaks the line, which words its finding.
	kind mutantKind
	// detail is the mutated source, which tells two mutants on one line apart;
	// empty where the line alone identifies it.
	detail string
	// header is the mutated source with its whitespace collapsed: it names the
	// mutant across scans, once a fix round has moved its line.
	header string
	// from and to are the byte range replacement overwrites.
	from, to int
	// replacement is the text written over from:to, empty for a deletion.
	replacement string
}

// key identifies the mutant across scans.
func (m mutant) key() string {
	noun, _ := m.kind.words()
	return m.file + "\x00" + noun + " " + m.header
}

// mutantFinding is the finding one uncovered mutant is reported as.
func mutantFinding(m mutant) string {
	noun, verb := m.kind.words()
	if m.detail != "" {
		noun += " " + m.detail
	}
	return fmt.Sprintf("%s at %s:%d can be %s and every test in %s still passes", noun, m.file, m.line, verb, m.pkg)
}

// scanMutants breaks each mutant the diff adds in turn and reports the ones
// whose tests still pass: a line no test covers, which the walkthrough finds by
// breaking it rather than by naming it. Every probe runs in the checks
// container, through d.PackageTests for a Go mutant and d.WebBun for a
// TypeScript guard, so no repository code runs on the host that the checks
// themselves keep off it. The scan is charged to the stage that owns it —
// started and budget — so a scan with no runner, or one whose stage has spent
// its budget, probes nothing.
//
// It breaks every mutant the diff adds while that budget lasts, skipping any
// whose key is in settled: every finding tried records, and at most limit of
// the rest. Two mutants that would be
// reported identically are one mutation, so only the first is probed and
// reported. It probes first the mutants tried records as findings, so a fix
// round's work is re-checked before anything else, then the ones it has never
// tried, so the cap never leaves the same tail unprobed on every scan, and
// within each the guards before the other kinds, in the order changedMutants
// returns them. unprobed is every mutant it reached no verdict for, because the
// budget ran out, the scan reached limit, or its probe could not run, which is
// never read as covered. A covered mutant goes into settled, and a finding or an
// unprobed mutant stays out of it, so a later scan sharing the set probes those
// again and the mutants added since. Two mutants in one file with the same
// header share a key, so a finding keeps both probed. A nil settled or tried
// skips and records nothing.
//
// The findings end with edgeFindings' and writerFindings': one boundary finding
// per exported function the diff adds whose parameter is used as a bound and
// that no added test calls at its edge, and one writer finding per exported
// function that returns a parsed type its own parser may reject and that no
// added test builds at the cap and parses. Those checks run no test, so they are
// bounded on their own and counted neither among the mutants nor among the
// unprobed; a later scan reports one again while the edge or the round trip is
// still missing. They share this scan's early return, so a build configured with
// no probe runner reports neither.
func scanMutants(ctx context.Context, d BuildDeps, wt Worktree, started time.Time, budget time.Duration, settled map[string]bool, tried map[string]mutantVerdict, limit int) (findings, unprobed []pendingFinding, err error) {
	if d.PackageTests == nil && d.WebBun == nil {
		return nil, nil, nil
	}
	added, err := wt.PendingAddedLines(ctx)
	if err != nil {
		return nil, nil, stopWith(OutcomeInfraFailure, StopChecksRun, err)
	}
	maps.DeleteFunc(added, func(name string, _ []int) bool { return d.ChecksConfig.isGenerated(name) })
	mutants := slices.DeleteFunc(changedMutants(ctx, d, wt.Dir, added, budget-d.Now().Sub(started)), func(m mutant) bool {
		return settled[m.key()]
	})
	seen := make(map[string]bool, len(mutants))
	mutants = slices.DeleteFunc(mutants, func(m mutant) bool {
		text := mutantFinding(m)
		if seen[text] {
			return true
		}
		seen[text] = true
		return false
	})
	slices.SortStableFunc(mutants, func(a, b mutant) int {
		return cmp.Or(cmp.Compare(probeRank(tried, a), probeRank(tried, b)), cmp.Compare(kindRank(a), kindRank(b)))
	})
	issued := slices.IndexFunc(mutants, func(m mutant) bool { return probeRank(tried, m) > 0 })
	if issued < 0 {
		issued = len(mutants)
	}
	if keep := issued + limit; len(mutants) > keep {
		for _, rest := range mutants[keep:] {
			unprobed = append(unprobed, mutantPending(rest))
		}
		mutants = mutants[:keep]
	}
	var covered []mutant
	for i, m := range mutants {
		now := d.Now()
		if !withinBudget(started, now, budget) {
			for _, rest := range mutants[i:] {
				unprobed = append(unprobed, mutantPending(rest))
			}
			break
		}
		verdict, err := probeMutant(ctx, d, wt, m, budget-now.Sub(started))
		if err != nil {
			return nil, nil, stopWith(OutcomeInfraFailure, StopChecksRun, err)
		}
		if _, ok := tried[m.key()]; tried != nil && (!ok || verdict != mutantUnprobed) {
			tried[m.key()] = verdict
		}
		switch verdict {
		case mutantCovered:
			covered = append(covered, m)
		case mutantUncovered:
			findings = append(findings, mutantPending(m))
			d.Logger.Info("guardFinding", "file", m.file, "line", m.line)
		case mutantUnprobed:
			unprobed = append(unprobed, mutantPending(m))
		}
	}
	if settled != nil {
		for _, m := range covered {
			settled[m.key()] = true
		}
		for _, f := range slices.Concat(findings, unprobed) {
			delete(settled, f.key)
		}
	}
	// The static checks beside the probes read no test, so they cost no budget
	// and are counted neither among the mutants nor among the guards left
	// untested; their findings come after the mutants' so a fix round sees the
	// probed ones first, and the writer findings after the boundary ones so the
	// cheapest finding a fix round can act on comes first.
	findings = append(findings, edgeFindings(d, wt.Dir, added)...)
	findings = append(findings, writerFindings(d, wt.Dir, added)...)
	return findings, unprobed, nil
}

// probeRank is where m's history puts it in a scan's order: a finding first,
// then a mutant no probe has tried, then one a probe tried without a finding.
func probeRank(tried map[string]mutantVerdict, m mutant) int {
	verdict, ok := tried[m.key()]
	switch {
	case !ok:
		return 1
	case verdict == mutantUncovered:
		return 0
	}
	return 2
}

// kindRank puts a guard ahead of the other kinds, so lines the diff adds around
// a guard never crowd it out of a scan's cap.
func kindRank(m mutant) int {
	if m.kind == mutantGuard {
		return 0
	}
	return 1
}

// mutantPending is the finding m is reported as when it is uncovered, graded
// med as a missing test, and the key a later scan matches it by when it was
// left unprobed.
func mutantPending(m mutant) pendingFinding {
	return pendingFinding{key: m.key(), text: mutantFinding(m), stable: true, grade: GradeMed}
}

// changedMutants is every mutant the changed files add that d can probe, in path
// order and then in source order within a file, so a scan stopped at its budget
// always probes the same ones first. A file it cannot read or parse — a deleted
// one, or one this run never wrote — is skipped and logged. left is what the
// scan's budget has left, which bounds reading the web sources.
func changedMutants(ctx context.Context, d BuildDeps, dir string, added map[string][]int, left time.Duration) []mutant {
	files := make([]string, 0, len(added))
	for name := range added {
		if (d.PackageTests != nil && isGoSource(name)) || (d.WebBun != nil && isWebSource(name)) {
			files = append(files, name)
		}
	}
	slices.Sort(files)
	web := slices.DeleteFunc(slices.Clone(files), func(name string) bool { return !isWebSource(name) })
	webFound := webMutants(ctx, d, dir, web, added, left)
	var mutants []mutant
	for _, name := range files {
		if isWebSource(name) {
			mutants = append(mutants, webFound[name]...)
			continue
		}
		src, err := readRegularFile(filepath.Join(dir, name))
		if err != nil {
			d.Logger.Warn("guardScanSkipped", "file", name, "reason", "unreadable")
			continue
		}
		found, err := mutantsIn(name, src, added[name])
		if err != nil {
			d.Logger.Warn("guardScanSkipped", "file", name, "reason", "unparsable")
			continue
		}
		mutants = append(mutants, found...)
	}
	return mutants
}

// webMutants is every guard the diff adds to the web sources it changed, by
// file. The TypeScript compiler reads them in one container run, so no
// branch code runs on the host; a run that fails, outlasts left or answers with
// anything but guards inside the files it was given yields none, and is logged.
func webMutants(ctx context.Context, d BuildDeps, dir string, files []string, added map[string][]int, left time.Duration) map[string][]mutant {
	if len(files) == 0 {
		return nil
	}
	if left <= 0 {
		d.Logger.Warn("guardScanSkipped", "reason", "budget", "files", len(files))
		return nil
	}
	sources := make(map[string][]byte, len(files))
	args := []string{"-e", guardsScript}
	for _, name := range files {
		src, err := readRegularFile(filepath.Join(dir, name))
		switch {
		case err != nil:
			d.Logger.Warn("guardScanSkipped", "file", name, "reason", "unreadable")
			continue
		case !utf8.Valid(src):
			// The compiler counts offsets in characters, so a byte it cannot
			// decode would put every condition after it in the wrong place.
			d.Logger.Warn("guardScanSkipped", "file", name, "reason", "not-utf8")
			continue
		}
		sources[name] = src
		args = append(args, name)
	}
	if len(sources) == 0 {
		return nil
	}
	dctx, cancel := context.WithTimeout(ctx, min(guardDiscoveryTimeout, left))
	defer cancel()
	stdout, _, failed, err := d.WebBun(dctx, dir, args...)
	var found []struct {
		File   string `json:"file"`
		Line   int    `json:"line"`
		Header string `json:"header"`
		Cond   [2]int `json:"cond"`
	}
	switch {
	case err != nil || failed:
		d.Logger.Warn("guardScanSkipped", "reason", "web-run", "files", len(sources))
		return nil
	case json.Unmarshal([]byte(stdout), &found) != nil:
		d.Logger.Warn("guardScanSkipped", "reason", "web-output", "files", len(sources))
		return nil
	}
	mutants := make(map[string][]mutant)
	for _, f := range found {
		// A file the run was not given has size zero, so no condition fits in it.
		src := sources[f.File]
		if !slices.Contains(added[f.File], f.Line) || f.Cond[0] < 0 || f.Cond[0] >= f.Cond[1] || f.Cond[1] > len(src) {
			continue
		}
		mutants[f.File] = append(mutants[f.File], mutant{
			file:        f.File,
			pkg:         webDir,
			web:         true,
			line:        f.Line,
			kind:        mutantGuard,
			header:      f.Header,
			from:        f.Cond[0],
			to:          f.Cond[1],
			replacement: "false && (" + string(src[f.Cond[0]:f.Cond[1]]) + ")",
		})
	}
	return mutants
}

// mutantsIn is every mutant the diff adds on one of added's lines, in source
// order. It reads a guard — an if with no else whose own last statement leaves
// the block — a deleted call statement, a dropped slice or map element, a
// changed literal argument, and two swapped adjacent statements or case
// clauses.
//
// An if with an else is not a guard: forcing its condition false runs the else
// branch instead of deleting the guard, which is a different program and so
// tests something the diff never wrote. A switch's case clauses are swapped
// only where one falls through, since otherwise a clause's position changes
// nothing a test can observe.
func mutantsIn(name string, src []byte, added []int) ([]mutant, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, name, src, parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	lines := make(map[int]bool, len(added))
	for _, l := range added {
		lines[l] = true
	}
	f := finder{name: name, pkg: mutantPackage(name), src: src, fset: fset, lines: lines, imports: importPaths(file)}
	ast.Inspect(file, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.IfStmt:
			f.ifGuard(node)
		case *ast.SwitchStmt:
			f.caseSwaps(node.Body.List)
		case *ast.BlockStmt:
			f.statements(node.List)
		case *ast.CaseClause:
			f.statements(node.Body)
		case *ast.CompositeLit:
			f.elements(node)
		case *ast.CallExpr:
			f.literals(node)
		}
		return true
	})
	slices.SortStableFunc(f.found, func(a, b mutant) int {
		return a.from - b.from
	})
	return f.found, nil
}

// finder collects the mutants of one parsed source.
type finder struct {
	name  string
	pkg   string
	src   []byte
	fset  *token.FileSet
	lines map[int]bool
	// imports is each imported package's path by the name the file uses.
	imports map[string]string
	found   []mutant
}

// line is the line n starts on.
func (f *finder) line(n ast.Node) int { return f.fset.Position(n.Pos()).Line }

// ifGuard adds the guard stmt is, when its line is added and its body exits.
func (f *finder) ifGuard(stmt *ast.IfStmt) {
	line := f.line(stmt)
	if !f.lines[line] || stmt.Else != nil || !blockExits(stmt.Body) {
		return
	}
	from, to := int(stmt.Cond.Pos())-1, int(stmt.Cond.End())-1
	f.found = append(f.found, mutant{
		file:        f.name,
		pkg:         f.pkg,
		line:        line,
		kind:        mutantGuard,
		header:      mutantHeader(f.src, int(stmt.If)-1, int(stmt.Body.Lbrace)-1),
		from:        from,
		to:          to,
		replacement: "false && (" + string(f.src[from:to]) + ")",
	})
}

// statements adds the mutants of the statements in one block body: each call
// statement the diff adds is deletable, and each pair of adjacent added
// statements that can be reordered is swappable.
func (f *finder) statements(list []ast.Stmt) {
	for i, stmt := range list {
		if call, ok := stmt.(*ast.ExprStmt); ok && f.lines[f.line(call)] {
			if c, ok := call.X.(*ast.CallExpr); ok && !f.logCall(c) {
				from, to := int(call.Pos())-1, int(call.End())-1
				text := mutantHeader(f.src, from, to)
				f.found = append(f.found, mutant{
					file:   f.name,
					pkg:    f.pkg,
					line:   f.line(call),
					kind:   mutantCall,
					detail: text,
					header: text,
					from:   from,
					to:     to,
				})
			}
		}
		if i+1 == len(list) {
			continue
		}
		next := list[i+1]
		if !f.swappable(stmt) || !f.swappable(next) {
			continue
		}
		if !f.lines[f.line(stmt)] || !f.lines[f.line(next)] {
			continue
		}
		if f.orderMatters(stmt, next) {
			f.found = append(f.found, f.swap(stmt, next))
		}
	}
}

// caseSwaps adds a swap for each adjacent pair of added, non-default case
// clauses whose order a test can observe. A switch evaluates its clauses in
// written order, but only a fallthrough makes two adjacent clauses' bodies run
// for one value, so a pair without one is never reported: its swap changes
// nothing a test could catch. A pair with identical source is skipped too,
// since the swap would be the same text.
func (f *finder) caseSwaps(list []ast.Stmt) {
	for i := 0; i+1 < len(list); i++ {
		first, ok := list[i].(*ast.CaseClause)
		if !ok {
			continue
		}
		second, ok := list[i+1].(*ast.CaseClause)
		if !ok || isDefault(first) || isDefault(second) {
			continue
		}
		if !fallsThrough(first) && !fallsThrough(second) {
			continue
		}
		if f.text(first) == f.text(second) {
			continue
		}
		// Swapping leaves first last among the pair, so a fallthrough on it
		// would become the switch's final clause, which does not compile.
		if fallsThrough(first) && i+1 == len(list)-1 {
			continue
		}
		if f.lines[f.line(first)] && f.lines[f.line(second)] {
			f.found = append(f.found, f.swap(first, second))
		}
	}
}

// swap is first and second with their source exchanged.
func (f *finder) swap(first, second ast.Stmt) mutant {
	from, to := int(first.Pos())-1, int(second.End())-1
	firstText := string(f.src[int(first.Pos())-1 : int(first.End())-1])
	between := string(f.src[int(first.End())-1 : int(second.Pos())-1])
	secondText := string(f.src[int(second.Pos())-1 : int(second.End())-1])
	return mutant{
		file:        f.name,
		pkg:         f.pkg,
		line:        f.line(first),
		kind:        mutantOrder,
		detail:      mutantHeader(f.src, int(first.Pos())-1, int(first.End())-1) + " and " + mutantHeader(f.src, int(second.Pos())-1, int(second.End())-1),
		header:      mutantHeader(f.src, from, to),
		from:        from,
		to:          to,
		replacement: secondText + between + firstText,
	}
}

// elements adds a mutant that drops each added element of a slice or map
// literal with the comma after it. A last element without one leaves the comma
// before it trailing, which Go accepts.
func (f *finder) elements(lit *ast.CompositeLit) {
	switch lit.Type.(type) {
	case *ast.ArrayType, *ast.MapType:
	default:
		return
	}
	rbrace := int(lit.Rbrace) - 1
	for _, elt := range lit.Elts {
		if !f.lines[f.line(elt)] {
			continue
		}
		from, to := int(elt.Pos())-1, int(elt.End())-1
		if i := bytes.IndexByte(f.src[to:rbrace], ','); i >= 0 {
			to += i + 1
		}
		text := mutantHeader(f.src, int(elt.Pos())-1, int(elt.End())-1)
		f.found = append(f.found, mutant{
			file:   f.name,
			pkg:    f.pkg,
			line:   f.line(elt),
			kind:   mutantElement,
			detail: text,
			header: text,
			from:   from,
			to:     to,
		})
	}
}

// literals adds a mutant that changes each literal call passes as an argument.
// Its detail is the literal's source and its argument's position, and its header
// the call plus that detail, so two equal literals in one call are told apart.
// A literal changedLiteral cannot change is left alone, and so are the
// arguments of a logCall.
func (f *finder) literals(call *ast.CallExpr) {
	if f.logCall(call) {
		return
	}
	for i, arg := range call.Args {
		lit, negated := literalOf(arg)
		if lit == nil || !f.lines[f.line(lit)] {
			continue
		}
		replacement, ok := changedLiteral(lit, negated)
		if !ok {
			continue
		}
		from, to := int(lit.Pos())-1, int(lit.End())-1
		value := lit.Value
		if negated {
			// A negation is part of the value, so the new value replaces the
			// whole expression and carries its own sign.
			from, to = int(arg.Pos())-1, int(arg.End())-1
			value = f.text(arg)
		}
		detail := fmt.Sprintf("%s in argument %d", value, i+1)
		callText := mutantHeader(f.src, int(call.Pos())-1, int(call.End())-1)
		f.found = append(f.found, mutant{
			file:        f.name,
			pkg:         f.pkg,
			line:        f.line(lit),
			kind:        mutantLiteral,
			detail:      detail,
			header:      callText + " " + detail,
			from:        from,
			to:          to,
			replacement: replacement,
		})
	}
}

// logMethods are the names of slog's functions and *slog.Logger's methods.
var logMethods = map[string]bool{
	"Debug": true, "DebugContext": true, "Error": true, "ErrorContext": true,
	"Info": true, "InfoContext": true, "Log": true, "LogAttrs": true,
	"Warn": true, "WarnContext": true,
}

// logCall reports whether call writes a log line or builds an error's message:
// a slog function, any of log's, fmt.Errorf, errors.New, or a method named like
// a *slog.Logger's. Tests rarely pin such text, so deleting the call or changing
// its literals would be a finding nobody should fix. Another package's function
// is never one, whatever its name; without type information a method is
// matched by its name alone.
func (f *finder) logCall(call *ast.CallExpr) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	if id, ok := sel.X.(*ast.Ident); ok {
		if pkg, ok := f.imports[id.Name]; ok {
			name := sel.Sel.Name
			return pkg == "log" || pkg == "log/slog" && logMethods[name] ||
				pkg == "fmt" && name == "Errorf" || pkg == "errors" && name == "New"
		}
	}
	return logMethods[sel.Sel.Name]
}

// importPaths is the path of each package file imports, by the name the file
// refers to it with.
func importPaths(file *ast.File) map[string]string {
	paths := make(map[string]string, len(file.Imports))
	for _, spec := range file.Imports {
		p, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			continue
		}
		name := path.Base(p)
		if spec.Name != nil {
			name = spec.Name.Name
		}
		paths[name] = p
	}
	return paths
}

// literalOf is the literal expr holds and whether a negation precedes it, or
// nil when expr is not a literal. A unary plus is not a
// negation, so it is left alone.
func literalOf(expr ast.Expr) (lit *ast.BasicLit, negated bool) {
	switch e := expr.(type) {
	case *ast.BasicLit:
		return e, false
	case *ast.UnaryExpr:
		if e.Op == token.SUB {
			lit, _ := e.X.(*ast.BasicLit)
			return lit, lit != nil
		}
	}
	return nil, false
}

// changedLiteral is lit's value plus one, or a string with an x on the end;
// negated says the value carries a minus sign, which the replacement then
// includes. A literal it cannot change — a rune, an imaginary number, or a
// number one more than which int64 or float64 cannot hold — is skipped, never
// probed with a wrong value. A negated string does not
// compile, so no diff that passed the checks holds one.
func changedLiteral(lit *ast.BasicLit, negated bool) (string, bool) {
	if lit.Kind == token.STRING {
		s, err := strconv.Unquote(lit.Value)
		if err != nil {
			return "", false
		}
		return strconv.Quote(s + "x"), true
	}
	if lit.Kind == token.FLOAT {
		v, err := strconv.ParseFloat(lit.Value, 64)
		if err != nil || v+1 == v {
			return "", false
		}
		if negated {
			v = -v
		}
		return strconv.FormatFloat(v+1, 'g', -1, 64), true
	}
	if lit.Kind != token.INT {
		return "", false
	}
	n, err := strconv.ParseInt(lit.Value, 0, 64)
	if err != nil {
		return "", false
	}
	if negated {
		n = -n
	}
	if n == math.MaxInt64 {
		return "", false
	}
	return strconv.FormatInt(n+1, 10), true
}

// swappable reports whether stmt can be reordered at all: a declaration or a
// side-effecting statement, never a jump, a started goroutine or a
// control-flow block, whose movement would mostly just stop the code compiling
// or is nondeterministic, and never a logCall, whose position only its text
// shows.
func (f *finder) swappable(stmt ast.Stmt) bool {
	switch s := stmt.(type) {
	case *ast.ExprStmt:
		call, ok := s.X.(*ast.CallExpr)
		return !ok || !f.logCall(call)
	case *ast.AssignStmt, *ast.DeclStmt, *ast.DeferStmt, *ast.IncDecStmt, *ast.SendStmt:
		return true
	}
	return false
}

// orderMatters reports whether swapping first and second could change what the
// code does. Two statements that both have a side effect — a call, a send, a
// deferred call — are reorderable by a test, and so are two where one writes a
// name the other mentions. A pair with neither, such as a declaration beside a
// call that does not read it, is not: no test could catch their swap, so it
// would be a finding the diff cannot fix. Two
// statements with identical source are skipped for the same reason: the swap
// changes nothing. A pair whose first declares a name the second mentions is
// skipped too, since the swap would use the name before it exists and not
// compile.
func (f *finder) orderMatters(first, second ast.Stmt) bool {
	if f.text(first) == f.text(second) || declaresName(first, second) {
		return false
	}
	if sideEffect(first) && sideEffect(second) {
		return true
	}
	return writesName(first, second) || writesName(second, first)
}

// text is n's source.
func (f *finder) text(n ast.Node) string {
	return string(f.src[int(n.Pos())-1 : int(n.End())-1])
}

// sideEffect reports whether stmt does something a reordering can observe: a
// call or channel receive, a send, or a deferred call. A started goroutine is
// not one: two of them race, so no test can pin the order they were started in.
func sideEffect(stmt ast.Stmt) bool {
	switch stmt.(type) {
	case *ast.ExprStmt, *ast.SendStmt, *ast.DeferStmt:
		return true
	}
	return false
}

// declaresName reports whether a declares a name b mentions.
func declaresName(a, b ast.Stmt) bool {
	switch s := a.(type) {
	case *ast.AssignStmt:
		if s.Tok != token.DEFINE {
			return false
		}
	case *ast.DeclStmt:
	default:
		return false
	}
	return writesName(a, b)
}

// writesName reports whether a writes a name b mentions, so their order is
// observable.
func writesName(a, b ast.Stmt) bool {
	written := namesIn(a, true)
	for name := range namesIn(b, false) {
		if written[name] {
			return true
		}
	}
	return false
}

// namesIn is the names n writes, or every name it mentions. A selector counts
// its base name, which over-approximates what is written and so never hides an
// order that matters.
func namesIn(root ast.Node, writes bool) map[string]bool {
	names := map[string]bool{}
	add := func(node ast.Node) {
		ast.Inspect(node, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok {
				names[id.Name] = true
			}
			return true
		})
	}
	if !writes {
		add(root)
		return names
	}
	switch s := root.(type) {
	case *ast.AssignStmt:
		for _, lhs := range s.Lhs {
			add(lhs)
		}
	case *ast.IncDecStmt:
		add(s.X)
	case *ast.DeclStmt:
		if decl, ok := s.Decl.(*ast.GenDecl); ok {
			for _, spec := range decl.Specs {
				if vs, ok := spec.(*ast.ValueSpec); ok {
					for _, name := range vs.Names {
						names[name.Name] = true
					}
				}
			}
		}
	}
	return names
}

// isDefault reports whether clause is a switch's default clause.
func isDefault(clause *ast.CaseClause) bool { return len(clause.List) == 0 }

// fallsThrough reports whether clause ends in a fallthrough statement.
func fallsThrough(clause *ast.CaseClause) bool {
	if len(clause.Body) == 0 {
		return false
	}
	branch, ok := clause.Body[len(clause.Body)-1].(*ast.BranchStmt)
	return ok && branch.Tok == token.FALLTHROUGH
}

// blockExits reports whether the block's own last statement leaves it: a
// return, a break, a continue or a panic call. What the guard protects is then
// invisible to the flow through it, which is what makes deleting the guard
// something only a test can catch.
func blockExits(b *ast.BlockStmt) bool {
	if len(b.List) == 0 {
		return false
	}
	switch last := b.List[len(b.List)-1].(type) {
	case *ast.ReturnStmt:
		return true
	case *ast.BranchStmt:
		return last.Tok == token.BREAK || last.Tok == token.CONTINUE
	case *ast.ExprStmt:
		call, ok := last.X.(*ast.CallExpr)
		if !ok {
			return false
		}
		fn, ok := call.Fun.(*ast.Ident)
		return ok && fn.Name == "panic"
	}
	return false
}

// mutantHeader is src's start to end with its whitespace collapsed.
func mutantHeader(src []byte, start, end int) string {
	if start < 0 || end > len(src) || start >= end {
		return ""
	}
	return strings.Join(strings.Fields(string(src[start:end])), " ")
}

// mutantPackage is the go test pattern for the package that holds name: the
// directory the file sits in, as `go test` takes it.
func mutantPackage(name string) string {
	dir := path.Dir(name)
	if dir == "." {
		return "."
	}
	return "./" + dir
}

// isGoSource reports whether name is Go source a probe can test: a .go file
// that is not a test file, since the mutant has to be code the tests exercise.
func isGoSource(name string) bool {
	return strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, "_test.go")
}

// isWebSource reports whether name is a TypeScript source under webDir that a
// probe can test: not a test file or a declaration file, since the guard has to
// be code the tests exercise.
func isWebSource(name string) bool {
	if !strings.HasPrefix(name, webDir+"/") || strings.HasSuffix(name, ".d.ts") {
		return false
	}
	base := path.Base(name)
	if !strings.HasSuffix(base, ".ts") && !strings.HasSuffix(base, ".tsx") {
		return false
	}
	return !strings.Contains(base, ".test.") && !strings.Contains(base, ".spec.")
}

// breakMutant is src with m's byte range replaced, so the line the diff adds is
// broken the way m describes. A guard's condition is kept behind `false &&`
// rather than replaced: a variable only the condition reads (an init clause's,
// or `ok` from a map lookup) would otherwise be declared and not used, the
// package would not build, and the guard would read as covered.
//
// For example, `if n := len(s); n == 0 {` becomes `if n := len(s); false && (n == 0) {`.
func breakMutant(src []byte, m mutant) []byte {
	out := make([]byte, 0, len(src)-m.to+m.from+len(m.replacement))
	out = append(out, src[:m.from]...)
	out = append(out, m.replacement...)
	return append(out, src[m.to:]...)
}

// runMutantTests runs the tests that cover m under dir: its package's for a Go
// mutant, the web tests for a TypeScript guard, each file on its own so that one
// file's leftovers cannot fail another and read as this mutant's coverage.
func runMutantTests(ctx context.Context, d BuildDeps, dir string, m mutant) (failed bool, output string, err error) {
	ctx = withChecksConfig(ctx, d.ChecksConfig)
	if !m.web {
		return d.PackageTests(ctx, dir, m.pkg)
	}
	stdout, stderr, failed, err := d.WebBun(ctx, dir, "test", "--isolate")
	return failed, stdout + stderr, err
}

// readRegularFile is the contents of name, refusing anything but a regular
// file: a symlink in the worktree is the branch's own and could point outside it.
func readRegularFile(name string) ([]byte, error) {
	info, err := os.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", name)
	}
	return os.ReadFile(name)
}

// probeMutant breaks m in the worktree, runs the tests that cover it, and
// restores the file — always, even on error: a probe that left the mutation
// behind would corrupt the run. left is what the owning stage's budget had left
// when the scan reached this mutant, so the probe can never outlast that
// stage's own budget. It reports mutantUncovered when every test still passed
// with it broken, which is the finding, mutantCovered when breaking it failed a
// test, and mutantUnprobed when the probe could not run or its failure shows no
// test failed.
func probeMutant(ctx context.Context, d BuildDeps, wt Worktree, m mutant, left time.Duration) (verdict mutantVerdict, err error) {
	name := filepath.Join(wt.Dir, m.file)
	src, err := readRegularFile(name)
	if err != nil {
		d.Logger.Warn("guardProbeFailed", "file", m.file, "line", m.line, "reason", "unreadable")
		return mutantUnprobed, nil
	}
	if err := os.WriteFile(name, breakMutant(src, m), 0o600); err != nil {
		return mutantUnprobed, fmt.Errorf("breaking the mutant at %s:%d: %w", m.file, m.line, err)
	}
	defer func() {
		if rerr := os.WriteFile(name, src, 0o600); rerr != nil && err == nil {
			err = fmt.Errorf("restoring %s: %w", m.file, rerr)
		}
	}()

	timeout := guardProbeTimeout
	if left < timeout {
		timeout = left
	}
	tctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	failed, output, perr := runMutantTests(tctx, d, wt.Dir, m)
	reason := ""
	switch {
	case perr != nil:
		reason = "runner"
	case tctx.Err() != nil:
		reason = "timeout"
	case !m.web && failed && strings.Contains(output, "[build failed]"):
		// A break that does not build failed no test, so it proves nothing
		// either way.
		reason = "build"
	case m.web && !bunRan.MatchString(output):
		reason = "no-tests"
	case m.web && failed && !bunTestFailed.MatchString(output):
		// A file that no longer loads fails the run without failing a test.
		reason = "no-test-failure"
	}
	if reason != "" {
		attrs := []any{"file", m.file, "line", m.line, "reason", reason}
		if perr != nil {
			attrs = append(attrs, "err", truncate(perr.Error(), logErrorLimit))
		}
		d.Logger.Warn("guardProbeFailed", attrs...)
		return mutantUnprobed, nil
	}
	if failed {
		return mutantCovered, nil
	}
	return mutantUncovered, nil
}
