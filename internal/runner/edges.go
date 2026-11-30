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

// edgeState is what the added tests establish about one parameter: a slice's
// zero is a call with nil or an empty slice.
type edgeState struct {
	zero, negative bool
	above          map[string]bool
}

// edgeCall is one call an added test makes, with the names its own function
// binds, so a value built in a composite literal beside the call still counts.
type edgeCall struct {
	name     string
	args     []ast.Expr
	ellipsis bool
	// method is set for a selector call on anything but an imported package.
	method bool
	binds  map[string]ast.Expr
	tables map[string]edgeTable
}

// edgeTable is the composite literal a range in a test ranges over, so a call
// passing the range's value, or a field of it, counts each row's value: a
// table-driven test's literals sit in its table, not in its call.
type edgeTable struct {
	rows []ast.Expr
	// fields is the row struct's field names in order, when the literal spells
	// its type, so a row written without keys still names its values.
	fields []string
}

// values is every expression arg can stand for: each row's value, or its
// field, when arg is a table's range value, and otherwise arg itself.
func (c edgeCall) values(arg ast.Expr) []ast.Expr {
	switch e := ast.Unparen(arg).(type) {
	case *ast.Ident:
		if t, ok := c.tables[e.Name]; ok {
			return t.rows
		}
	case *ast.SelectorExpr:
		if id, ok := e.X.(*ast.Ident); ok {
			if t, ok := c.tables[id.Name]; ok {
				return t.field(e.Sel.Name)
			}
		}
	}
	return []ast.Expr{arg}
}

// field is the value each row of t gives the named field, by key or, for a
// row written without keys, by the field's position.
func (t edgeTable) field(name string) []ast.Expr {
	at := slices.Index(t.fields, name)
	var out []ast.Expr
	for _, row := range t.rows {
		lit, ok := row.(*ast.CompositeLit)
		if !ok {
			continue
		}
		for i, elt := range lit.Elts {
			if kv, ok := elt.(*ast.KeyValueExpr); ok {
				if key, ok := kv.Key.(*ast.Ident); ok && key.Name == name {
					out = append(out, kv.Value)
				}
			} else if i == at {
				out = append(out, elt)
			}
		}
	}
	return out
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
		if isGoSource(name) && !goToolIgnored(name) {
			files = append(files, name)
		}
	}
	if len(files) == 0 {
		return nil
	}
	slices.Sort(files)
	consts := map[string]map[string]int64{}
	calls := map[string]map[string][]edgeCall{}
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
			missing := missingEdges(fn, calls[dir][callKey(fn.Name.Name, fn.Recv != nil)], consts[dir])
			if len(missing) == 0 {
				continue
			}
			named := edgeName(fn)
			out = append(out, pendingFinding{key: edgeKey(name, named), text: edgeText(name, named, missing), stable: true})
		}
	}
	return out
}

// goToolIgnored reports whether the go tool leaves name's directory out of
// every package: a testdata directory, or one whose name starts with . or _.
// A fixture there is no function a caller can reach, so it needs no edge test.
func goToolIgnored(name string) bool {
	for _, dir := range strings.Split(path.Dir(name), "/") {
		if dir == "testdata" || strings.HasPrefix(dir, "_") || (strings.HasPrefix(dir, ".") && dir != ".") {
			return true
		}
	}
	return false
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

// boundUse reports whether body uses p as a bound: compared, a slice make's
// length, passed to min or max, ranged over as a count, or in Duration arithmetic. Only p itself
// is read that way — p, a slice's len or cap, or a conversion or arithmetic on
// one of those — never a value merely computed from it, so `f(b) == nil` and
// `s[i] > 0` use no bound. A loop's limit is its condition's comparison.
func boundUse(body *ast.BlockStmt, p edgeParam) bool {
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		if found {
			return false
		}
		switch node := n.(type) {
		case *ast.BinaryExpr:
			used := boundOperand(node.X, p) || boundOperand(node.Y, p)
			if comparisonOp(node.Op) {
				found = used
			} else if arithmeticOp(node.Op) {
				found = used && (p.kind == paramDuration || durationish(node.X) || durationish(node.Y))
			}
		case *ast.CallExpr:
			if builtinCall(node, "min", "max") || (p.kind == paramDuration && durationCall(node)) {
				found = slices.ContainsFunc(node.Args, func(arg ast.Expr) bool { return boundOperand(arg, p) })
			} else if builtinCall(node, "make") && len(node.Args) >= 2 {
				// Only a slice's length is a bound: a capacity or a map's size
				// is a hint, which no edge makes safer.
				_, slice := node.Args[0].(*ast.ArrayType)
				found = slice && boundOperand(node.Args[1], p)
			}
		case *ast.RangeStmt:
			// A range over an integer is a loop count; a slice's range is
			// iteration, which no edge makes safer.
			found = p.kind != paramSlice && node.X != nil && boundOperand(node.X, p)
		}
		return !found
	})
	return found
}

// boundOperand reports whether expr reads p as a bound reads it: p itself, a
// slice's len or cap, a method on p (only a Duration has any), or a numeric
// conversion, negation or arithmetic on one of those.
func boundOperand(expr ast.Expr, p edgeParam) bool {
	switch e := ast.Unparen(expr).(type) {
	case *ast.Ident:
		return e.Name == p.name
	case *ast.UnaryExpr:
		return (e.Op == token.SUB || e.Op == token.ADD) && boundOperand(e.X, p)
	case *ast.BinaryExpr:
		return arithmeticOp(e.Op) && (boundOperand(e.X, p) || boundOperand(e.Y, p))
	case *ast.CallExpr:
		if sel, ok := e.Fun.(*ast.SelectorExpr); ok {
			if id, ok := ast.Unparen(sel.X).(*ast.Ident); ok && id.Name == p.name {
				return true
			}
		}
		if len(e.Args) != 1 {
			return false
		}
		if builtinCall(e, "len", "cap") {
			id, ok := ast.Unparen(e.Args[0]).(*ast.Ident)
			return ok && id.Name == p.name
		}
		if numericConversion(e) {
			return boundOperand(e.Args[0], p)
		}
	}
	return false
}

// numericConversion reports whether call converts its one argument to an
// integer, a float or a Duration.
func numericConversion(call *ast.CallExpr) bool {
	if durationish(call) {
		return true
	}
	id, ok := call.Fun.(*ast.Ident)
	return ok && (integerTypes[id.Name] || id.Name == "float32" || id.Name == "float64")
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
		if boundOperand(bin.X, p) {
			collectConsts(bin.Y, consts, names)
		}
		if boundOperand(bin.Y, p) {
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

// edgesMet is what the added tests establish about p. A slice's value is its
// length, so a slice compared with a maximum needs a call longer than it.
func edgesMet(calls []edgeCall, p edgeParam, consts map[string]int64) edgeState {
	state := edgeState{above: map[string]bool{}}
	note := func(v int64) {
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
	for _, call := range calls {
		if p.variadic && !call.ellipsis {
			// A variadic gets the values after its position, and none — nil,
			// its edge — when the call passes nothing there.
			note(int64(max(len(call.args)-p.index, 0)))
			continue
		}
		if p.index >= len(call.args) {
			continue
		}
		for _, arg := range call.values(call.args[p.index]) {
			var v int64
			var ok bool
			if p.kind == paramSlice {
				v, ok = sliceLen(arg, consts, call.binds, 0)
			} else {
				v, ok = constValue(arg, consts, call.binds, 0)
			}
			if ok {
				note(v)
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
		if !state.zero {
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
			key := callKey(call.name, call.method)
			calls[key] = append(calls[key], call)
		}
	}
	return calls
}

// callKey is the key a call is filed under: a package function by its name,
// a method by its name behind a dot, so neither stands in for the other.
func callKey(name string, method bool) string {
	if method {
		return "." + name
	}
	return name
}

// callsInFile is every call one test file's Test functions make (a suite's
// Test methods too), closures within them included, each with the names visible where it sits. A helper's
// calls are not a test's. A bare call or one qualified by an imported package
// is a function's; any other selector call is a method's, on whatever receiver,
// since nothing here knows a receiver's type.
func callsInFile(name string, src []byte) []edgeCall {
	file, err := parser.ParseFile(token.NewFileSet(), name, src, parser.SkipObjectResolution)
	if err != nil {
		return nil
	}
	imports := map[string]bool{}
	for _, spec := range file.Imports {
		pkg, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			continue
		}
		if spec.Name != nil {
			pkg = spec.Name.Name
		}
		imports[path.Base(pkg)] = true
	}
	var calls []edgeCall
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil || !strings.HasPrefix(fn.Name.Name, "Test") {
			continue
		}
		binds := bindingsIn(fn.Body)
		tables := tablesIn(fn.Body, binds)
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			var called string
			method := false
			switch fun := call.Fun.(type) {
			case *ast.Ident:
				called = fun.Name
			case *ast.SelectorExpr:
				called = fun.Sel.Name
				pkg, ok := fun.X.(*ast.Ident)
				method = !ok || !imports[pkg.Name]
			default:
				return true
			}
			calls = append(calls, edgeCall{name: called, method: method, args: call.Args, ellipsis: call.Ellipsis.IsValid(), binds: binds, tables: tables})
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

// tablesIn is the table each range in body ranges over by its value's name:
// a composite literal, written in the range or bound to the name it ranges
// over. A map's rows are its values.
func tablesIn(body *ast.BlockStmt, binds map[string]ast.Expr) map[string]edgeTable {
	tables := map[string]edgeTable{}
	ast.Inspect(body, func(n ast.Node) bool {
		r, ok := n.(*ast.RangeStmt)
		if !ok || r.Value == nil {
			return true
		}
		value, ok := r.Value.(*ast.Ident)
		if !ok {
			return true
		}
		x := ast.Unparen(r.X)
		if id, ok := x.(*ast.Ident); ok && binds[id.Name] != nil {
			x = ast.Unparen(binds[id.Name])
		}
		lit, ok := x.(*ast.CompositeLit)
		if !ok {
			return true
		}
		var row ast.Expr
		switch t := lit.Type.(type) {
		case *ast.ArrayType:
			row = t.Elt
		case *ast.MapType:
			row = t.Value
		}
		table := edgeTable{fields: structFields(row)}
		for _, elt := range lit.Elts {
			if kv, ok := elt.(*ast.KeyValueExpr); ok {
				elt = kv.Value
			}
			table.rows = append(table.rows, elt)
		}
		tables[value.Name] = table
		return true
	})
	return tables
}

// structFields is the field names of a struct type spelled in place, in order,
// an embedded field by its type's name; nil for any other type.
func structFields(expr ast.Expr) []string {
	st, ok := expr.(*ast.StructType)
	if !ok {
		return nil
	}
	var names []string
	for _, field := range st.Fields.List {
		if len(field.Names) == 0 {
			names = append(names, receiverType(field.Type))
		}
		for _, name := range field.Names {
			names = append(names, name.Name)
		}
	}
	return names
}

// sliceLen is the length expr has: 0 for nil or a nil conversion, the element
// count of a slice literal, the length a make is given, or that of the
// expression a name is bound to.
func sliceLen(expr ast.Expr, consts map[string]int64, binds map[string]ast.Expr, depth int) (int64, bool) {
	if depth > maxConstDepth {
		return 0, false
	}
	switch e := ast.Unparen(expr).(type) {
	case *ast.Ident:
		if e.Name == "nil" {
			return 0, true
		}
		if bound, ok := binds[e.Name]; ok {
			return sliceLen(bound, consts, binds, depth+1)
		}
	case *ast.CompositeLit:
		// A row's untyped literal takes the slice type of the field it fills.
		if t, ok := e.Type.(*ast.ArrayType); (ok && t.Len == nil) || e.Type == nil {
			return int64(len(e.Elts)), true
		}
	case *ast.CallExpr:
		if builtinCall(e, "make") && len(e.Args) >= 2 {
			return constValue(e.Args[1], consts, binds, depth+1)
		}
		if t, ok := e.Fun.(*ast.ArrayType); ok && t.Len == nil && len(e.Args) == 1 {
			return sliceLen(e.Args[0], consts, binds, depth+1)
		}
	}
	return 0, false
}

// packageConsts is the integer value of each constant the package in dir
// declares, by name, so a bound compared with one knows the value a test call
// has to exceed. A constant built from one declared later, or in another file,
// is read once that one is known.
func packageConsts(dir string) map[string]int64 {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	exprs := map[string]ast.Expr{}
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
					exprs[id.Name] = vs.Values[i]
				}
			}
		}
	}
	consts := map[string]int64{}
	for progress := true; progress; {
		progress = false
		for name, expr := range exprs {
			if v, ok := constValue(expr, consts, nil, 0); ok {
				consts[name] = v
				delete(exprs, name)
				progress = true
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
