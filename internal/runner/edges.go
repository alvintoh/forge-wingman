package runner

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// maxEdgeFindings bounds the boundary findings one scan reports, after the
// mutant findings. The scan runs no test, but a diff adding many exported
// functions would otherwise bury the findings the probes paid for.
const maxEdgeFindings = 3

// maxConstDepth bounds reading a constant through the names it is built from,
// so a declaration that refers to itself cannot loop.
const maxConstDepth = 16

// durationUnits is each time package selector that names a Duration unit, by
// the nanoseconds it is worth.
var durationUnits = map[string]time.Duration{
	"Nanosecond":  time.Nanosecond,
	"Microsecond": time.Microsecond,
	"Millisecond": time.Millisecond,
	"Second":      time.Second,
	"Minute":      time.Minute,
	"Hour":        time.Hour,
}

// integerTypes are the integer types whose edge is zero and, when signed, a
// negative value.
var integerTypes = map[string]bool{
	"int": true, "int8": true, "int16": true, "int32": true, "int64": true,
	"uint": true, "uint8": true, "uint16": true, "uint32": true, "uint64": true,
	"uintptr": true, "byte": true, "rune": true,
}

// unsignedTypes are the integer types with no negative value to call.
var unsignedTypes = map[string]bool{
	"uint": true, "uint8": true, "uint16": true, "uint32": true, "uint64": true,
	"uintptr": true, "byte": true,
}

// paramKind is the edge a parameter needs called: zero and a negative value
// for a signed integer or a Duration, zero for an unsigned one, and nil or an
// empty slice for a slice.
type paramKind int

const (
	paramInt paramKind = iota
	paramUnsigned
	paramDuration
	paramSlice
)

// edgeParam is one parameter of an exported function the diff adds, and the
// position it takes among a call's arguments.
type edgeParam struct {
	name     string
	kind     paramKind
	index    int
	variadic bool
}

// edgeState is what the added tests establish about one parameter.
type edgeState struct {
	zero, negative, empty bool
	above                 map[string]bool
}

// edgeCall is one call an added test makes, with the names its own function
// binds, so a value built in a composite literal beside the call still counts.
type edgeCall struct {
	name  string
	args  []ast.Expr
	binds map[string]ast.Expr
}

// edgeFindings is one finding for each exported function the diff adds whose
// parameter is used as a bound and that no added test calls at its edge: zero
// and a negative value for a signed integer or a Duration, zero for an
// unsigned one, nil or an empty slice for a slice, and a value above every
// max…, Max… or Default… constant it is compared with. It reads only the
// files, so it costs no probe budget and leaves the mutant caps alone. At most
// maxEdgeFindings are reported, in path and then source order, after the
// mutants a scan already reported.
func edgeFindings(d BuildDeps, root string, added map[string][]int) []pendingFinding {
	files := make([]string, 0, len(added))
	for name := range added {
		if isGoSource(name) {
			files = append(files, name)
		}
	}
	if len(files) == 0 {
		return nil
	}
	slices.Sort(files)
	consts := map[string]map[string]int64{}
	calls := map[string]map[string][]edgeCall{}
	seen := map[string]bool{}
	var out []pendingFinding
	for _, name := range files {
		if len(out) >= maxEdgeFindings {
			break
		}
		src, err := readRegularFile(filepath.Join(root, name))
		if err != nil {
			d.Logger.Warn("edgeScanSkipped", "file", name, "reason", "unreadable")
			continue
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, name, src, parser.SkipObjectResolution)
		if err != nil {
			d.Logger.Warn("edgeScanSkipped", "file", name, "reason", "unparsable")
			continue
		}
		dir := path.Dir(name)
		if consts[dir] == nil {
			consts[dir] = packageConsts(filepath.Join(root, dir))
		}
		if calls[dir] == nil {
			calls[dir] = testCalls(root, dir, added)
		}
		lines := make(map[int]bool, len(added[name]))
		for _, line := range added[name] {
			lines[line] = true
		}
		for _, decl := range file.Decls {
			if len(out) >= maxEdgeFindings {
				break
			}
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil || !fn.Name.IsExported() || !lines[fset.Position(fn.Pos()).Line] {
				continue
			}
			missing := missingEdges(fn, calls[dir][fn.Name.Name], consts[dir])
			if len(missing) == 0 {
				continue
			}
			named := edgeName(fn)
			key := edgeKey(name, named)
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, pendingFinding{key: key, text: edgeText(name, named, missing), stable: true})
		}
	}
	return out
}

// edgeName is the name a finding keys and names fn by: its own name, with a
// method's receiver type, so two same-named methods in one file stay apart.
func edgeName(fn *ast.FuncDecl) string {
	if fn.Recv == nil || len(fn.Recv.List) == 0 {
		return fn.Name.Name
	}
	return receiverType(fn.Recv.List[0].Type) + "." + fn.Name.Name
}

// receiverType is the type name a receiver expression names: counter and
// *counter are both counter, and a generic receiver keeps its base name.
func receiverType(expr ast.Expr) string {
	switch t := expr.(type) {
	case *ast.Ident:
		return t.Name
	case *ast.StarExpr:
		return receiverType(t.X)
	case *ast.ParenExpr:
		return receiverType(t.X)
	case *ast.IndexExpr:
		return receiverType(t.X)
	case *ast.IndexListExpr:
		return receiverType(t.X)
	}
	return "?"
}

// edgeKey identifies a boundary finding across scans by file and function,
// never by line, so a fix round that moves the function still matches it.
func edgeKey(file, fn string) string {
	return file + "\x00" + "boundary " + fn
}

// edgeText is the finding a function's missing edges are reported as.
func edgeText(file, fn string, missing []string) string {
	return fmt.Sprintf("function %s in %s: %s", fn, file, strings.Join(missing, "; "))
}

// missingEdges is the phrase for each parameter of fn that its body uses as a
// bound and that no added test calls at its edge.
func missingEdges(fn *ast.FuncDecl, calls []edgeCall, consts map[string]int64) []string {
	var missing []string
	for _, p := range edgeParams(fn) {
		if !boundUse(fn.Body, p) {
			continue
		}
		if text := missingEdgeText(p, edgesMet(calls, p, consts), comparedConsts(fn.Body, p, consts)); text != "" {
			missing = append(missing, text)
		}
	}
	return missing
}

// edgeParams is the parameters of fn a boundary call can be made for, with the
// argument position each takes: the signed and unsigned integers, the
// Durations and the slices, a variadic included, and never a parameter typed by
// one of the function's own type parameters.
func edgeParams(fn *ast.FuncDecl) []edgeParam {
	typeParams := map[string]bool{}
	if fn.Type.TypeParams != nil {
		for _, field := range fn.Type.TypeParams.List {
			for _, name := range field.Names {
				typeParams[name.Name] = true
			}
		}
	}
	var out []edgeParam
	index := 0
	for _, field := range fn.Type.Params.List {
		kind, variadic, ok := paramKindOf(field.Type, typeParams)
		if len(field.Names) == 0 {
			index++
			continue
		}
		for _, name := range field.Names {
			if ok && name.Name != "_" {
				out = append(out, edgeParam{name: name.Name, kind: kind, index: index, variadic: variadic})
			}
			index++
		}
	}
	return out
}

// paramKindOf is the edge expr's type needs, whether it is variadic, and
// whether it is one of the types a boundary call is made for. A parameter typed
// by a type parameter is none: its edge is whatever that parameter is.
func paramKindOf(expr ast.Expr, typeParams map[string]bool) (paramKind, bool, bool) {
	switch t := expr.(type) {
	case *ast.Ellipsis:
		return paramSlice, true, true
	case *ast.ArrayType:
		return paramSlice, false, t.Len == nil
	case *ast.Ident:
		if typeParams[t.Name] || !integerTypes[t.Name] {
			return 0, false, false
		}
		if unsignedTypes[t.Name] {
			return paramUnsigned, false, true
		}
		return paramInt, false, true
	case *ast.SelectorExpr:
		if id, ok := t.X.(*ast.Ident); ok && id.Name == "time" && t.Sel.Name == "Duration" {
			return paramDuration, false, true
		}
	}
	return 0, false, false
}

// comparisonOp reports whether op compares two values.
func comparisonOp(op token.Token) bool {
	return op == token.EQL || op == token.NEQ || op == token.LSS || op == token.LEQ ||
		op == token.GTR || op == token.GEQ
}

// arithmeticOp reports whether op does integer or Duration arithmetic.
func arithmeticOp(op token.Token) bool {
	return op == token.ADD || op == token.SUB || op == token.MUL ||
		op == token.QUO || op == token.REM
}

// boundUse reports whether body uses p as a bound: compared, passed to make,
// min or max, a loop's limit, or in Duration arithmetic. A slice is used that
// way through its len or cap, which mentions it like any other read.
func boundUse(body *ast.BlockStmt, p edgeParam) bool {
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		if found {
			return false
		}
		switch node := n.(type) {
		case *ast.BinaryExpr:
			used := mentionsIdent(node.X, p.name) || mentionsIdent(node.Y, p.name)
			if comparisonOp(node.Op) {
				found = used
			} else if arithmeticOp(node.Op) {
				found = used && (p.kind == paramDuration || durationish(node.X) || durationish(node.Y))
			}
		case *ast.CallExpr:
			if builtinCall(node, "make", "min", "max") || (p.kind == paramDuration && durationCall(node)) {
				for _, arg := range node.Args {
					if mentionsIdent(arg, p.name) {
						found = true
					}
				}
			}
		case *ast.ForStmt:
			found = node.Cond != nil && mentionsIdent(node.Cond, p.name)
		case *ast.RangeStmt:
			// A range over an integer is a loop count; a slice's range is
			// iteration, which no edge makes safer.
			found = p.kind != paramSlice && node.X != nil && mentionsIdent(node.X, p.name)
		}
		return !found
	})
	return found
}

// comparedConsts is the name of each max…, Max… or Default… constant of the
// same package that body compares p with, in name order: a call above its value
// is the edge those constants need.
func comparedConsts(body *ast.BlockStmt, p edgeParam, consts map[string]int64) []string {
	if len(consts) == 0 {
		return nil
	}
	names := map[string]bool{}
	ast.Inspect(body, func(n ast.Node) bool {
		bin, ok := n.(*ast.BinaryExpr)
		if !ok {
			return true
		}
		if !comparisonOp(bin.Op) {
			return true
		}
		if mentionsIdent(bin.X, p.name) {
			collectConsts(bin.Y, consts, names)
		}
		if mentionsIdent(bin.Y, p.name) {
			collectConsts(bin.X, consts, names)
		}
		return true
	})
	return slices.Sorted(maps.Keys(names))
}

// collectConsts adds the name of each bound constant n mentions.
func collectConsts(n ast.Node, consts map[string]int64, names map[string]bool) {
	ast.Inspect(n, func(node ast.Node) bool {
		if id, ok := node.(*ast.Ident); ok {
			if _, ok := consts[id.Name]; ok && boundConst(id.Name) {
				names[id.Name] = true
			}
		}
		return true
	})
}

// boundConst reports whether name reads as a limit a test should cross.
func boundConst(name string) bool {
	return strings.HasPrefix(name, "max") || strings.HasPrefix(name, "Max") || strings.HasPrefix(name, "Default")
}

// edgesMet is what the added tests establish about p.
func edgesMet(calls []edgeCall, p edgeParam, consts map[string]int64) edgeState {
	state := edgeState{above: map[string]bool{}}
	for _, call := range calls {
		if p.index >= len(call.args) {
			// A variadic called with no values passes nil, which is its edge.
			if p.variadic {
				state.empty = true
			}
			continue
		}
		arg := call.args[p.index]
		if p.kind == paramSlice {
			if emptySlice(arg, consts, call.binds, 0) {
				state.empty = true
			}
			continue
		}
		v, ok := constValue(arg, consts, call.binds, 0)
		if !ok {
			continue
		}
		if v == 0 {
			state.zero = true
		}
		if v < 0 {
			state.negative = true
		}
		for name, c := range consts {
			if v > c {
				state.above[name] = true
			}
		}
	}
	return state
}

// missingEdgeText is the phrase for p's missing edges, or empty when it has
// every one it needs.
func missingEdgeText(p edgeParam, state edgeState, above []string) string {
	var needs []string
	switch p.kind {
	case paramSlice:
		if !state.empty {
			needs = append(needs, "with nil or an empty slice")
		}
	case paramUnsigned:
		if !state.zero {
			needs = append(needs, "at 0")
		}
	case paramInt, paramDuration:
		if !state.zero {
			needs = append(needs, "at 0")
		}
		if !state.negative {
			needs = append(needs, "with a negative value")
		}
	}
	for _, name := range above {
		if !state.above[name] {
			needs = append(needs, "above "+name)
		}
	}
	if len(needs) == 0 {
		return ""
	}
	return fmt.Sprintf("parameter %s has no added test call %s", p.name, joinNeeds(needs))
}

// joinNeeds is needs as one phrase: "a", "a or b", "a, b, or c".
func joinNeeds(needs []string) string {
	switch len(needs) {
	case 1:
		return needs[0]
	case 2:
		return needs[0] + " or " + needs[1]
	}
	return strings.Join(needs[:len(needs)-1], ", ") + ", or " + needs[len(needs)-1]
}

// testCalls is every call the test files of dir that the diff adds lines to
// make, by the name they call, in either package. A file the diff leaves alone
// contributes none — its calls were there before the diff's coverage — and so
// does one it cannot read.
func testCalls(root, dir string, added map[string][]int) map[string][]edgeCall {
	calls := map[string][]edgeCall{}
	for name := range added {
		if !strings.HasSuffix(name, "_test.go") || path.Dir(name) != dir {
			continue
		}
		src, err := readRegularFile(filepath.Join(root, name))
		if err != nil {
			continue
		}
		for _, call := range callsInFile(name, src) {
			calls[call.name] = append(calls[call.name], call)
		}
	}
	return calls
}

// callsInFile is every call one test file makes, each with the names visible
// where it sits.
func callsInFile(name string, src []byte) []edgeCall {
	file, err := parser.ParseFile(token.NewFileSet(), name, src, parser.SkipObjectResolution)
	if err != nil {
		return nil
	}
	var calls []edgeCall
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		binds := bindingsIn(fn.Body)
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			var called string
			switch fun := call.Fun.(type) {
			case *ast.Ident:
				called = fun.Name
			case *ast.SelectorExpr:
				called = fun.Sel.Name
			default:
				return true
			}
			calls = append(calls, edgeCall{name: called, args: call.Args, binds: binds})
			return true
		})
	}
	return calls
}

// bindingsIn is each name body binds to one expression, so a value built in a
// composite literal beside the call counts when the call passes the name.
func bindingsIn(body *ast.BlockStmt) map[string]ast.Expr {
	binds := map[string]ast.Expr{}
	ast.Inspect(body, func(n ast.Node) bool {
		switch s := n.(type) {
		case *ast.AssignStmt:
			if len(s.Lhs) == len(s.Rhs) {
				for i, lhs := range s.Lhs {
					if id, ok := lhs.(*ast.Ident); ok {
						binds[id.Name] = s.Rhs[i]
					}
				}
			}
		case *ast.DeclStmt:
			gd, ok := s.Decl.(*ast.GenDecl)
			if !ok || (gd.Tok != token.CONST && gd.Tok != token.VAR) {
				return true
			}
			for _, spec := range gd.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok || len(vs.Names) != len(vs.Values) {
					continue
				}
				for i, id := range vs.Names {
					binds[id.Name] = vs.Values[i]
				}
			}
		}
		return true
	})
	return binds
}

// emptySlice reports whether expr is nil, an empty slice literal, an empty
// make, or a name bound to one of those.
func emptySlice(expr ast.Expr, consts map[string]int64, binds map[string]ast.Expr, depth int) bool {
	if depth > maxConstDepth {
		return false
	}
	switch e := expr.(type) {
	case *ast.Ident:
		if e.Name == "nil" {
			return true
		}
		if bound, ok := binds[e.Name]; ok {
			return emptySlice(bound, consts, binds, depth+1)
		}
	case *ast.ParenExpr:
		return emptySlice(e.X, consts, binds, depth+1)
	case *ast.CompositeLit:
		_, isSlice := e.Type.(*ast.ArrayType)
		return isSlice && len(e.Elts) == 0
	case *ast.CallExpr:
		if id, ok := e.Fun.(*ast.Ident); ok && id.Name == "make" && len(e.Args) >= 2 {
			n, ok := constValue(e.Args[1], consts, binds, depth+1)
			if !ok || n != 0 {
				return false
			}
			if len(e.Args) == 2 {
				return true
			}
			capacity, ok := constValue(e.Args[2], consts, binds, depth+1)
			return ok && capacity == 0
		}
	}
	return false
}

// packageConsts is the integer value of each constant the package in dir
// declares, by name, so a bound compared with one knows the value a test call
// has to exceed.
func packageConsts(dir string) map[string]int64 {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	consts := map[string]int64{}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := readRegularFile(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), name, src, parser.SkipObjectResolution)
		if err != nil {
			continue
		}
		for _, decl := range file.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.CONST {
				continue
			}
			for _, spec := range gd.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok || len(vs.Names) != len(vs.Values) {
					continue
				}
				for i, id := range vs.Names {
					if v, ok := constValue(vs.Values[i], consts, nil, 0); ok {
						consts[id.Name] = v
					}
				}
			}
		}
	}
	return consts
}

// constValue is the integer value expr evaluates to, reading names through the
// constants and bindings in scope: a literal, a parenthesised or negated one,
// integer arithmetic, a Duration unit or conversion, or an integer conversion.
func constValue(expr ast.Expr, consts map[string]int64, binds map[string]ast.Expr, depth int) (int64, bool) {
	if depth > maxConstDepth {
		return 0, false
	}
	switch e := expr.(type) {
	case *ast.BasicLit:
		if e.Kind != token.INT {
			return 0, false
		}
		v, err := strconv.ParseInt(strings.ReplaceAll(e.Value, "_", ""), 0, 64)
		return v, err == nil
	case *ast.ParenExpr:
		return constValue(e.X, consts, binds, depth+1)
	case *ast.UnaryExpr:
		v, ok := constValue(e.X, consts, binds, depth+1)
		if e.Op == token.SUB {
			return -v, ok
		}
		if e.Op == token.ADD {
			return v, ok
		}
	case *ast.Ident:
		if bound, ok := binds[e.Name]; ok {
			return constValue(bound, consts, binds, depth+1)
		}
		v, ok := consts[e.Name]
		return v, ok
	case *ast.SelectorExpr:
		if id, ok := e.X.(*ast.Ident); ok && id.Name == "time" {
			unit, ok := durationUnits[e.Sel.Name]
			return int64(unit), ok
		}
	case *ast.CallExpr:
		if len(e.Args) != 1 {
			return 0, false
		}
		if sel, ok := e.Fun.(*ast.SelectorExpr); ok {
			if id, ok := sel.X.(*ast.Ident); ok && id.Name == "time" && sel.Sel.Name == "Duration" {
				return constValue(e.Args[0], consts, binds, depth+1)
			}
		}
		if id, ok := e.Fun.(*ast.Ident); ok && integerTypes[id.Name] {
			return constValue(e.Args[0], consts, binds, depth+1)
		}
	case *ast.BinaryExpr:
		x, ok := constValue(e.X, consts, binds, depth+1)
		if !ok {
			return 0, false
		}
		y, ok := constValue(e.Y, consts, binds, depth+1)
		if !ok {
			return 0, false
		}
		if e.Op == token.ADD {
			return x + y, true
		}
		if e.Op == token.SUB {
			return x - y, true
		}
		if e.Op == token.MUL {
			return x * y, true
		}
		if e.Op == token.QUO {
			if y == 0 {
				return 0, false
			}
			return x / y, true
		}
		if e.Op == token.REM {
			if y == 0 {
				return 0, false
			}
			return x % y, true
		}
		if e.Op == token.SHL || e.Op == token.SHR {
			if y < 0 || y > 62 {
				return 0, false
			}
			if e.Op == token.SHL {
				return x << uint(y), true
			}
			return x >> uint(y), true
		}
		if e.Op == token.AND {
			return x & y, true
		}
		if e.Op == token.OR {
			return x | y, true
		}
		if e.Op == token.XOR {
			return x ^ y, true
		}
	}
	return 0, false
}

// mentionsIdent reports whether n mentions name as an identifier of its own. A
// selector's field name is not one: `cfg.limit` mentions cfg, never the
// parameter called limit.
func mentionsIdent(n ast.Node, name string) bool {
	found := false
	ast.Inspect(n, func(node ast.Node) bool {
		if found {
			return false
		}
		switch e := node.(type) {
		case *ast.SelectorExpr:
			found = mentionsIdent(e.X, name)
			return false
		case *ast.Ident:
			if e.Name == name {
				found = true
			}
		}
		return !found
	})
	return found
}

// durationish reports whether n is a Duration unit or a Duration conversion, so
// an integer multiplied by one is a Duration's bound.
func durationish(n ast.Node) bool {
	switch e := n.(type) {
	case *ast.SelectorExpr:
		if id, ok := e.X.(*ast.Ident); ok && id.Name == "time" {
			_, ok := durationUnits[e.Sel.Name]
			return ok
		}
	case *ast.CallExpr:
		if sel, ok := e.Fun.(*ast.SelectorExpr); ok {
			if id, ok := sel.X.(*ast.Ident); ok && id.Name == "time" && sel.Sel.Name == "Duration" {
				return true
			}
		}
	}
	return false
}

// builtinCall reports whether call invokes one of the named builtins.
func builtinCall(call *ast.CallExpr, names ...string) bool {
	id, ok := call.Fun.(*ast.Ident)
	return ok && slices.Contains(names, id.Name)
}

// durationCall reports whether call is a Duration's Add or Sub, whose argument
// is arithmetic on the Duration it is called on.
func durationCall(call *ast.CallExpr) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	return ok && (sel.Sel.Name == "Add" || sel.Sel.Name == "Sub")
}
