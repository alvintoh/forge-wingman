package runner

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"log/slog"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// maxWriterFindings bounds the writer findings one scan reports, after the
// mutant and boundary findings. The check reads only the files, but a diff
// adding many writers would otherwise bury the findings the probes paid for.
const maxWriterFindings = 3

// maxParsePathDepth bounds how far a parse path follows calls, so a package
// whose functions call each other in a cycle cannot loop.
const maxParsePathDepth = 8

// parsedType is a type one Parse function returns, with every parser of it and
// the cap checks its parse path makes on a value of it.
type parsedType struct {
	name    string
	parsers []*ast.FuncDecl
	caps    []capCheck
	// widened is set when the diff added a line of the parse path that names a
	// cap, so every writer of the type is reported, not only the ones the diff
	// adds or changes.
	widened bool
}

// capCheck is one comparison the parse path makes between a value's length or
// count and a named constant.
type capCheck struct {
	// name is the constant the check names, which the finding reports.
	name string
	// counts is name and every constant its declaration names, transitively.
	counts []string
	// sized is set when the check compares a len or cap call: a list's length,
	// which is the cap a writer overruns, rather than a count of rounds or
	// calls. A sized check is reported first.
	sized bool
}

// packageParse is what one package's sources say about its parsed types: each
// type a Parse function returns, every function and method the package
// declares, and the constants those declarations name.
type packageParse struct {
	// name is the package clause, which an external test qualifies calls by.
	name    string
	logger  *slog.Logger
	fset    *token.FileSet
	files   map[string]*ast.File
	types   map[string]*parsedType
	order   []string
	funcs   map[string][]*ast.FuncDecl
	methods map[string][]*ast.FuncDecl
	consts  map[string]bool
	refs    map[string][]string
}

// writerFindings is one finding for each exported writer the diff adds or
// changes that returns a type a Parse function parses, when the writer neither
// names the cap its parser checks nor passes its output to that parser, and no
// added test builds one from the cap and parses it. It reads only the files, so
// it costs no probe budget and leaves the mutant caps alone; at most
// maxWriterFindings are reported, after the mutants a scan already reported.
func writerFindings(d BuildDeps, root string, added map[string][]int) []pendingFinding {
	dirs := map[string]bool{}
	for name := range added {
		if isGoSource(name) && !goToolIgnored(name) {
			dirs[path.Dir(name)] = true
		}
	}
	var out []pendingFinding
	for _, dir := range slices.Sorted(maps.Keys(dirs)) {
		p := readPackage(d.Logger, root, dir)
		if p == nil {
			d.Logger.Warn("writerScanSkipped", "dir", dir, "reason", "unreadable")
			continue
		}
		p.capPaths(added)
		out = append(out, p.writers(root, dir, added)...)
	}
	if len(out) > maxWriterFindings {
		out = out[:maxWriterFindings]
	}
	return out
}

// readPackage reads the package in dir, under root: every Go source that is not
// a test, parsed into one file set and keyed by the path the diff names it by.
// A file it cannot read or parse is left out and logged, and the package is read
// from the rest.
func readPackage(logger *slog.Logger, root, dir string) *packageParse {
	entries, err := os.ReadDir(filepath.Join(root, dir))
	if err != nil {
		return nil
	}
	p := &packageParse{
		logger:  logger,
		fset:    token.NewFileSet(),
		files:   map[string]*ast.File{},
		types:   map[string]*parsedType{},
		funcs:   map[string][]*ast.FuncDecl{},
		methods: map[string][]*ast.FuncDecl{},
		consts:  map[string]bool{},
		refs:    map[string][]string{},
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file := path.Join(dir, name)
		src, err := readRegularFile(filepath.Join(root, dir, name))
		if err != nil {
			logger.Warn("writerScanSkipped", "file", file, "reason", "unreadable")
			continue
		}
		parsed, err := parser.ParseFile(p.fset, file, src, parser.SkipObjectResolution)
		if err != nil {
			logger.Warn("writerScanSkipped", "file", file, "reason", "unparsable")
			continue
		}
		p.files[file] = parsed
		p.name = parsed.Name.Name
	}
	p.index()
	return p
}

// index reads every declaration the package holds: its types, its constants and
// the constants those are built from, the functions and methods a call reaches
// by name, and the types a Parse function returns.
func (p *packageParse) index() {
	specs := map[string]*ast.TypeSpec{}
	files := slices.Sorted(maps.Keys(p.files))
	for _, name := range files {
		for _, decl := range p.files[name].Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.TYPE {
				continue
			}
			for _, spec := range gd.Specs {
				if ts, ok := spec.(*ast.TypeSpec); ok {
					specs[ts.Name.Name] = ts
				}
			}
		}
	}
	for _, name := range files {
		for _, decl := range p.files[name].Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.CONST {
				continue
			}
			for _, spec := range gd.Specs {
				if vs, ok := spec.(*ast.ValueSpec); ok {
					for _, id := range vs.Names {
						p.consts[id.Name] = true
					}
				}
			}
		}
	}
	for _, name := range files {
		for _, decl := range p.files[name].Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.CONST {
				continue
			}
			last := []ast.Expr(nil)
			for _, spec := range gd.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				values := vs.Values
				if len(values) == 0 {
					values = last
				}
				last = values
				for i, id := range vs.Names {
					if i < len(values) {
						p.refs[id.Name] = p.constNamesIn(values[i])
					}
				}
			}
		}
	}
	for _, name := range files {
		for _, decl := range p.files[name].Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok {
				continue
			}
			if fn.Recv != nil {
				p.methods[fn.Name.Name] = append(p.methods[fn.Name.Name], fn)
				continue
			}
			p.funcs[fn.Name.Name] = append(p.funcs[fn.Name.Name], fn)
		}
	}
	p.parsedTypes(specs)
}

// parsedTypes is each type a Parse function returns beside an error, with every
// parser of it, in the order the parsers are declared.
func (p *packageParse) parsedTypes(specs map[string]*ast.TypeSpec) {
	for _, name := range slices.Sorted(maps.Keys(p.files)) {
		for _, decl := range p.files[name].Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok {
				continue
			}
			name, ok := parsedName(fn, specs)
			if !ok {
				continue
			}
			t, ok := p.types[name]
			if !ok {
				t = &parsedType{name: name}
				p.types[name] = t
				p.order = append(p.order, name)
			}
			t.parsers = append(t.parsers, fn)
		}
	}
}

// parsedName is the type fn parses: the first result that is a type the package
// declares, when fn starts with Parse and also returns an error. A generic type
// is none, so no writer of one is read.
func parsedName(fn *ast.FuncDecl, specs map[string]*ast.TypeSpec) (string, bool) {
	if fn.Body == nil || !strings.HasPrefix(fn.Name.Name, "Parse") || fn.Type.Results == nil {
		return "", false
	}
	name := parsedResult(fn.Type.Results, specs)
	spec, ok := specs[name]
	if !ok {
		return "", false
	}
	if spec.TypeParams != nil || !resultsErr(fn.Type.Results) {
		return "", false
	}
	return name, true
}

// parsedResult is the first result of results that is a type the package
// declares, so a string beside the parsed type is passed over.
func parsedResult(results *ast.FieldList, specs map[string]*ast.TypeSpec) string {
	for _, field := range results.List {
		if n, ok := typeName(field.Type); ok {
			if _, declared := specs[n]; declared {
				return n
			}
		}
	}
	return ""
}

// resultsErr reports whether results names an error.
func resultsErr(results *ast.FieldList) bool {
	for _, field := range results.List {
		if id, ok := field.Type.(*ast.Ident); ok && id.Name == "error" {
			return true
		}
	}
	return false
}

// typeName is the name expr types as: an identifier, or a pointer to one.
func typeName(expr ast.Expr) (string, bool) {
	switch t := ast.Unparen(expr).(type) {
	case *ast.Ident:
		return t.Name, true
	case *ast.StarExpr:
		return typeName(t.X)
	}
	return "", false
}

// capPaths fills each parsed type's caps from the parse path its parsers reach,
// and marks it widened when the diff added a line of that path naming one. A
// type whose path checks no cap is no parsed type and is dropped.
func (p *packageParse) capPaths(added map[string][]int) {
	for _, name := range slices.Clone(p.order) {
		t := p.types[name]
		var path []*ast.FuncDecl
		seen := map[*ast.FuncDecl]bool{}
		var walk func(fn *ast.FuncDecl, depth int)
		walk = func(fn *ast.FuncDecl, depth int) {
			if fn.Body == nil || seen[fn] || depth > maxParsePathDepth {
				return
			}
			seen[fn] = true
			path = append(path, fn)
			for _, called := range p.callsIn(fn.Body) {
				walk(called, depth+1)
			}
		}
		for _, parser := range t.parsers {
			walk(parser, 0)
		}
		named := map[string]bool{}
		for _, fn := range path {
			for _, c := range p.capChecks(fn.Body) {
				if named[c.name] {
					continue
				}
				named[c.name] = true
				t.caps = append(t.caps, c)
			}
		}
		if len(t.caps) == 0 {
			delete(p.types, name)
			continue
		}
		// A list's length is the cap a writer overruns, so it is reported
		// before a count of rounds or calls, and the rest keep path order.
		slices.SortStableFunc(t.caps, func(a, b capCheck) int {
			switch {
			case a.sized == b.sized:
				return 0
			case a.sized:
				return -1
			}
			return 1
		})
		for _, fn := range path {
			file := p.fset.Position(fn.Pos()).Filename
			if p.namedOnAddedLine(fn, added[file], t.caps) {
				t.widened = true
			}
		}
	}
}

// callsIn is every function or method of the package body calls: a bare name
// reaches a function, a selector's field a method, so another package's call
// whose field shares a local function's name reaches nothing.
func (p *packageParse) callsIn(body *ast.BlockStmt) []*ast.FuncDecl {
	var out []*ast.FuncDecl
	ast.Inspect(body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		switch fun := ast.Unparen(call.Fun).(type) {
		case *ast.Ident:
			out = append(out, p.funcs[fun.Name]...)
		case *ast.SelectorExpr:
			out = append(out, p.methods[fun.Sel.Name]...)
		case *ast.IndexExpr, *ast.IndexListExpr:
			if name, ok := callName(fun); ok {
				out = append(out, p.funcs[name]...)
			}
		}
		return true
	})
	return out
}

// bareCallNames is the name of each call body makes by a bare name, in source
// order, a generic instantiation read through to its base. A selector call is
// left out: it names another package's function or a method, never a helper the
// test file declares.
func bareCallNames(body *ast.BlockStmt) []string {
	var out []string
	ast.Inspect(body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if name, ok := bareCallName(call.Fun); ok && !slices.Contains(out, name) {
			out = append(out, name)
		}
		return true
	})
	return out
}

// bareCallName is the name of a callee called by its bare name, read through a
// generic instantiation.
func bareCallName(fun ast.Expr) (string, bool) {
	switch f := ast.Unparen(fun).(type) {
	case *ast.Ident:
		return f.Name, true
	case *ast.IndexExpr:
		return bareCallName(f.X)
	case *ast.IndexListExpr:
		return bareCallName(f.X)
	}
	return "", false
}

// declCalled reports whether call reaches fn of the package named pkg: a
// function by its bare name or qualified by pkg, as an external test calls it,
// and a method through a selector on any other value. Another package's
// function of the same name is no call of fn.
func declCalled(call *ast.CallExpr, fn *ast.FuncDecl, pkg string) bool {
	if name, ok := bareCallName(call.Fun); ok {
		return name == fn.Name.Name
	}
	fun := ast.Unparen(call.Fun)
	switch f := fun.(type) {
	case *ast.IndexExpr:
		fun = f.X
	case *ast.IndexListExpr:
		fun = f.X
	}
	sel, ok := ast.Unparen(fun).(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != fn.Name.Name {
		return false
	}
	if x, ok := sel.X.(*ast.Ident); ok && x.Name == pkg {
		return fn.Recv == nil
	}
	return fn.Recv != nil
}

// callName is the name a callee is declared under: a bare identifier's, or a
// selector's field.
func callName(fun ast.Expr) (string, bool) {
	switch f := ast.Unparen(fun).(type) {
	case *ast.Ident:
		return f.Name, true
	case *ast.SelectorExpr:
		return f.Sel.Name, true
	case *ast.IndexExpr:
		return callName(f.X)
	case *ast.IndexListExpr:
		return callName(f.X)
	}
	return "", false
}

// capChecks is each comparison a branch that leaves the body makes that a
// value's length or count is above a named constant, in source order. A len or
// cap call is a length; a field or element is a count only against a max…, Max…
// or Default… constant, so a status compared with an ordinary constant is no
// cap, and a value below a constant is a floor, not a cap.
func (p *packageParse) capChecks(body *ast.BlockStmt) []capCheck {
	var out []capCheck
	lens := boundLengths(body)
	for _, cond := range rejectingConds(body) {
		ast.Inspect(cond, func(n ast.Node) bool {
			bin, ok := n.(*ast.BinaryExpr)
			if !ok {
				return true
			}
			var value, limit ast.Expr
			switch {
			case countValue(bin.X, lens) && (bin.Op == token.GTR || bin.Op == token.GEQ):
				value, limit = bin.X, bin.Y
			case countValue(bin.Y, lens) && (bin.Op == token.LSS || bin.Op == token.LEQ):
				value, limit = bin.Y, bin.X
			default:
				return true
			}
			names := p.constNamesIn(limit)
			if len(names) == 0 {
				return true
			}
			sized := sizedCall(value, lens)
			if !sized && !slices.ContainsFunc(names, boundConst) {
				return true
			}
			out = append(out, capCheck{name: names[0], counts: p.constClosure(names[0]), sized: sized})
			return true
		})
	}
	return out
}

// rejectingConds is every condition body tests in a branch that rejects: an
// if's condition when its body returns or panics, and each case's when the
// case's body does. A break or continue only skips, so a comparison there, or
// anywhere else in the path, is no cap.
func rejectingConds(body *ast.BlockStmt) []ast.Node {
	var out []ast.Node
	ast.Inspect(body, func(n ast.Node) bool {
		switch s := n.(type) {
		case *ast.IfStmt:
			if blockRejects(s.Body) {
				out = append(out, s.Cond)
			}
		case *ast.CaseClause:
			if blockRejects(&ast.BlockStmt{List: s.Body}) {
				for _, cond := range s.List {
					out = append(out, cond)
				}
			}
		}
		return true
	})
	return out
}

// blockRejects reports whether b's own last statement rejects what reached it:
// a return or a panic call, not a break or continue.
func blockRejects(b *ast.BlockStmt) bool {
	if !blockExits(b) {
		return false
	}
	_, skips := b.List[len(b.List)-1].(*ast.BranchStmt)
	return !skips
}

// boundLengths is each name body binds to a len or cap call.
func boundLengths(body *ast.BlockStmt) map[string]bool {
	lens := map[string]bool{}
	for name, expr := range bindingsIn(body) {
		if call, ok := ast.Unparen(expr).(*ast.CallExpr); ok && builtinCall(call, "len", "cap") {
			lens[name] = true
		}
	}
	return lens
}

// countValue reports whether expr reads a length or a count: len or cap of
// anything, a name bound to one in lens, a field, or an element. Any other
// plain identifier is left out, since a loop's depth counter is compared with a
// constant too and is no part of a value the parser hands on.
func countValue(expr ast.Expr, lens map[string]bool) bool {
	switch e := ast.Unparen(expr).(type) {
	case *ast.CallExpr:
		return builtinCall(e, "len", "cap")
	case *ast.Ident:
		return lens[e.Name]
	case *ast.SelectorExpr, *ast.IndexExpr:
		return true
	}
	return false
}

// sizedCall reports whether expr is a len or cap call, or a name bound to one in
// lens, so the check bounds a list's length rather than a count of rounds or
// calls.
func sizedCall(expr ast.Expr, lens map[string]bool) bool {
	switch e := ast.Unparen(expr).(type) {
	case *ast.CallExpr:
		return builtinCall(e, "len", "cap")
	case *ast.Ident:
		return lens[e.Name]
	}
	return false
}

// constNamesIn is the name of each constant the package declares that expr
// mentions, in source order.
func (p *packageParse) constNamesIn(expr ast.Expr) []string {
	var out []string
	ast.Inspect(expr, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && p.consts[id.Name] && !slices.Contains(out, id.Name) {
			out = append(out, id.Name)
		}
		return true
	})
	return out
}

// constClosure is name and every constant its declaration names, transitively.
// Each name is added once, so a declaration that refers back to an earlier one
// ends the walk rather than looping.
func (p *packageParse) constClosure(name string) []string {
	out := []string{name}
	for i := 0; i < len(out); i++ {
		for _, ref := range p.refs[out[i]] {
			if !slices.Contains(out, ref) {
				out = append(out, ref)
			}
		}
	}
	return out
}

// namedOnAddedLine reports whether the diff added a line of fn's body naming one
// of caps.
func (p *packageParse) namedOnAddedLine(fn *ast.FuncDecl, lines []int, caps []capCheck) bool {
	if len(lines) == 0 {
		return false
	}
	names := map[string]bool{}
	for _, c := range caps {
		names[c.name] = true
	}
	found := false
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if found {
			return false
		}
		id, ok := n.(*ast.Ident)
		if !ok || !names[id.Name] {
			return true
		}
		found = slices.Contains(lines, p.fset.Position(id.Pos()).Line)
		return !found
	})
	return found
}

// writers is at most maxWriterFindings findings for the package: each exported
// function the diff adds or changes that returns a parsed type, and, for a type
// whose parse path the diff widened, every one the package declares.
func (p *packageParse) writers(root, dir string, added map[string][]int) []pendingFinding {
	if len(p.types) == 0 {
		return nil
	}
	files := slices.Sorted(maps.Keys(p.files))
	type candidate struct {
		file string
		fn   *ast.FuncDecl
	}
	var candidates []candidate
	seen := map[string]bool{}
	add := func(file string, fn *ast.FuncDecl) {
		key := file + "\x00" + edgeName(fn)
		if seen[key] {
			return
		}
		seen[key] = true
		candidates = append(candidates, candidate{file: file, fn: fn})
	}
	for _, file := range files {
		lines := added[file]
		for _, decl := range p.files[file].Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || !writable(fn) || !p.addedInside(fn, lines) {
				continue
			}
			add(file, fn)
		}
	}
	for _, typeName := range p.order {
		t, ok := p.types[typeName]
		if !ok || !t.widened {
			continue
		}
		for _, file := range files {
			for _, decl := range p.files[file].Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || !writable(fn) {
					continue
				}
				if got, ok := p.returnedType(fn); !ok || got != typeName {
					continue
				}
				add(file, fn)
			}
		}
	}
	var out []pendingFinding
	for _, c := range candidates {
		if len(out) >= maxWriterFindings {
			break
		}
		if f, ok := p.writer(root, dir, c.file, c.fn, added); ok {
			out = append(out, f)
		}
	}
	return out
}

// writable reports whether fn can be a writer the check reads: exported, with a
// body, and not generic, since a generic type is out of scope.
func writable(fn *ast.FuncDecl) bool {
	return fn.Body != nil && fn.Name.IsExported() && fn.Type.TypeParams == nil
}

// addedInside reports whether the diff added a line within fn's declaration.
func (p *packageParse) addedInside(fn *ast.FuncDecl, lines []int) bool {
	start := p.fset.Position(fn.Pos()).Line
	end := p.fset.Position(fn.End()).Line
	return slices.ContainsFunc(lines, func(line int) bool { return line >= start && line <= end })
}

// returnedType is the parsed type fn returns, if any of its results is one.
func (p *packageParse) returnedType(fn *ast.FuncDecl) (string, bool) {
	if fn.Type.Results == nil {
		return "", false
	}
	for _, field := range fn.Type.Results.List {
		name, ok := typeName(field.Type)
		if !ok {
			continue
		}
		if _, ok := p.types[name]; ok {
			return name, true
		}
	}
	return "", false
}

// writer is the finding fn is reported as, and whether it is one. A parser is
// never a writer, a function naming a cap its own body is no finding, one
// calling a parser is none either, and neither is one an added test builds at
// the cap and parses.
func (p *packageParse) writer(root, dir, file string, fn *ast.FuncDecl, added map[string][]int) (pendingFinding, bool) {
	typeName, ok := p.returnedType(fn)
	if !ok {
		return pendingFinding{}, false
	}
	t := p.types[typeName]
	if slices.ContainsFunc(t.parsers, func(parser *ast.FuncDecl) bool { return parser == fn }) {
		return pendingFinding{}, false
	}
	var missing *capCheck
	for i := range t.caps {
		if !namesAnyIdent(fn.Body, t.caps[i].counts) {
			missing = &t.caps[i]
			break
		}
	}
	if missing == nil || callsAny(fn.Body, t.parsers, p.name) {
		return pendingFinding{}, false
	}
	if p.roundTripped(root, dir, added, fn, missing.name, t.parsers) {
		return pendingFinding{}, false
	}
	name := edgeName(fn)
	return pendingFinding{key: writerKey(file, name), text: writerText(file, name, t, missing.name), stable: true}, true
}

// namesAnyIdent reports whether n mentions any of names.
func namesAnyIdent(n ast.Node, names []string) bool {
	return slices.ContainsFunc(names, func(name string) bool { return namesIdent(n, name) })
}

// namesIdent reports whether n mentions the identifier name.
func namesIdent(n ast.Node, name string) bool {
	found := false
	ast.Inspect(n, func(node ast.Node) bool {
		if found {
			return false
		}
		if id, ok := node.(*ast.Ident); ok && id.Name == name {
			found = true
		}
		return !found
	})
	return found
}

// callsAny reports whether body calls one of the parsers of the package named
// pkg, so what the function returns already went through their check.
func callsAny(body *ast.BlockStmt, parsers []*ast.FuncDecl, pkg string) bool {
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		if found {
			return false
		}
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		found = slices.ContainsFunc(parsers, func(parser *ast.FuncDecl) bool { return declCalled(call, parser, pkg) })
		return !found
	})
	return found
}

// roundTripped reports whether an added test in dir builds the writer's output
// from capName and passes it to one of parsers, directly or through a name it
// binds and the test-file helpers it calls.
func (p *packageParse) roundTripped(root, dir string, added map[string][]int, writer *ast.FuncDecl, capName string, parsers []*ast.FuncDecl) bool {
	for _, test := range p.testCases(root, dir, added) {
		if test.roundTrips(writer, capName, parsers) {
			return true
		}
	}
	return false
}

// testCase is one Test function of an added test file with the helpers it
// calls, so a value a helper builds counts as built in the test.
type testCase struct {
	// pkg is the package under test, which an external test qualifies calls by.
	pkg   string
	funcs []*ast.FuncDecl
}

// roundTrips reports whether the test passes one of parsers a value the writer
// returned from a call built from capName, directly or through a name it binds
// and the test-file helpers it calls. A call at the cap whose result is never
// parsed, or a parsed result of a call below it, is no round trip.
func (c testCase) roundTrips(writer *ast.FuncDecl, capName string, parsers []*ast.FuncDecl) bool {
	binds := c.binds()
	atCap := func(n ast.Node) bool { return c.writtenAtCap(n, writer, capName, binds, 0) }
	derived := map[string]bool{}
	for progress := true; progress; {
		progress = false
		names := slices.Collect(maps.Keys(derived))
		for name, expr := range binds {
			if derived[name] {
				continue
			}
			if atCap(expr) || namesAnyIdent(expr, names) {
				derived[name] = true
				progress = true
			}
		}
	}
	names := slices.Collect(maps.Keys(derived))
	for _, fn := range c.funcs {
		found := false
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if found {
				return false
			}
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			if !slices.ContainsFunc(parsers, func(parser *ast.FuncDecl) bool { return declCalled(call, parser, c.pkg) }) {
				return true
			}
			found = slices.ContainsFunc(call.Args, func(arg ast.Expr) bool {
				return atCap(arg) || namesAnyIdent(arg, names)
			})
			return !found
		})
		if found {
			return true
		}
	}
	return false
}

// binds is every name the test and its helpers assign one expression to.
func (c testCase) binds() map[string]ast.Expr {
	binds := map[string]ast.Expr{}
	for _, fn := range c.funcs {
		for name, expr := range bindingsIn(fn.Body) {
			binds[name] = expr
		}
	}
	return binds
}

// writtenAtCap reports whether n calls the writer with an input built from
// capName, or calls a helper of the test whose body does. A method writer's
// receiver is its input too. depth bounds a helper that calls itself.
func (c testCase) writtenAtCap(n ast.Node, writer *ast.FuncDecl, capName string, binds map[string]ast.Expr, depth int) bool {
	if depth > len(c.funcs) {
		return false
	}
	found := false
	ast.Inspect(n, func(node ast.Node) bool {
		if found {
			return false
		}
		call, ok := node.(*ast.CallExpr)
		if !ok {
			return true
		}
		if declCalled(call, writer, c.pkg) {
			found = calledAtCap(call, capName, binds)
			return !found
		}
		name, ok := bareCallName(call.Fun)
		if !ok {
			return true
		}
		found = slices.ContainsFunc(c.funcs, func(fn *ast.FuncDecl) bool {
			return fn.Name.Name == name && c.writtenAtCap(fn.Body, writer, capName, binds, depth+1)
		})
		return !found
	})
	return found
}

// calledAtCap reports whether one of call's arguments, or the receiver of a
// method call, is built from capName.
func calledAtCap(call *ast.CallExpr, capName string, binds map[string]ast.Expr) bool {
	if slices.ContainsFunc(call.Args, func(arg ast.Expr) bool { return fromCap(arg, capName, binds) }) {
		return true
	}
	sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	return ok && fromCap(sel.X, capName, binds)
}

// fromCap reports whether expr is built from capName: it mentions it, or names a
// value that does.
func fromCap(expr ast.Expr, capName string, binds map[string]ast.Expr) bool {
	if namesIdent(expr, capName) {
		return true
	}
	found := false
	ast.Inspect(expr, func(n ast.Node) bool {
		if found {
			return false
		}
		id, ok := n.(*ast.Ident)
		if !ok {
			return true
		}
		if bound, ok := binds[id.Name]; ok && namesIdent(bound, capName) {
			found = true
		}
		return !found
	})
	return found
}

// testCases is every Test function of the test files in dir the diff adds or
// changes, each with the helpers it calls. A file it cannot read or parse is
// left out and logged, and the rest are read.
func (p *packageParse) testCases(root, dir string, added map[string][]int) []testCase {
	var files []*ast.File
	helpers := map[string]*ast.FuncDecl{}
	for _, name := range slices.Sorted(maps.Keys(added)) {
		if !strings.HasSuffix(name, "_test.go") || path.Dir(name) != dir {
			continue
		}
		src, err := readRegularFile(filepath.Join(root, name))
		if err != nil {
			p.logger.Warn("writerScanSkipped", "file", name, "reason", "unreadable")
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), name, src, parser.SkipObjectResolution)
		if err != nil {
			p.logger.Warn("writerScanSkipped", "file", name, "reason", "unparsable")
			continue
		}
		files = append(files, file)
		for _, decl := range file.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Body != nil {
				helpers[fn.Name.Name] = fn
			}
		}
	}
	var out []testCase
	for _, file := range files {
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil || !strings.HasPrefix(fn.Name.Name, "Test") {
				continue
			}
			test := testCase{pkg: p.name, funcs: []*ast.FuncDecl{fn}}
			seen := map[*ast.FuncDecl]bool{fn: true}
			for i := 0; i < len(test.funcs); i++ {
				for _, called := range bareCallNames(test.funcs[i].Body) {
					helper := helpers[called]
					if helper == nil || seen[helper] {
						continue
					}
					seen[helper] = true
					test.funcs = append(test.funcs, helper)
				}
			}
			out = append(out, test)
		}
	}
	return out
}

// writerKey identifies a writer finding across scans by file and function,
// never by line, so a fix round that moves the function still matches it.
func writerKey(file, fn string) string {
	return file + "\x00" + "writer " + fn
}

// writerText is the finding a writer that never round-trips at its cap is
// reported as.
func writerText(file, fn string, t *parsedType, capName string) string {
	parsers := make([]string, 0, len(t.parsers))
	for _, parser := range t.parsers {
		parsers = append(parsers, parser.Name.Name)
	}
	return fmt.Sprintf("function %s in %s: the %s it returns is parsed by %s, which rejects one over %s, and no added test builds one from %s and parses it",
		fn, file, t.name, strings.Join(parsers, ", "), capName, capName)
}
