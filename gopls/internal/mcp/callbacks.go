// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package mcp

// This file follows function values. A function that is passed on runs where
// something calls the value, and a call of a value runs one of the functions
// that the program passes for it.

import (
	"context"
	"go/ast"
	"go/token"
	"go/types"
	"slices"
	"strings"

	"golang.org/x/tools/go/ast/edge"
	"golang.org/x/tools/go/ast/inspector"
	"golang.org/x/tools/go/types/typeutil"
	"golang.org/x/tools/gopls/internal/golang"
	"golang.org/x/tools/gopls/internal/protocol"
	"golang.org/x/tools/gopls/internal/util/safetoken"
)

const (
	flowMaxHops    = 8  // from the place that passes a function to its call
	flowMaxDepth   = 4  // functions that hand a value on, from its call back to its source
	flowMaxTargets = 20 // functions that a value can hold
)

// wholeValue returns the expression whose value is the function or variable at
// cur: lib.F for F, and also F[int], (F) and the conversion Handler(F).
func wholeValue(info *types.Info, cur inspector.Cursor) inspector.Cursor {
	for {
		switch cur.ParentEdgeKind() {
		case edge.SelectorExpr_Sel, edge.IndexExpr_X, edge.IndexListExpr_X, edge.ParenExpr_X:
			cur = cur.Parent()
		case edge.CallExpr_Args:
			if !info.Types[cur.Parent().Node().(*ast.CallExpr).Fun].IsType() {
				return cur
			}
			cur = cur.Parent()
		default:
			return cur
		}
	}
}

type valueUse int

const (
	unknownUse    valueUse = iota
	returnedValue          // to an unknown caller
	storedValue            // in a variable or a field
	argumentValue          // of a call
	calledValue
)

// A destination says what an expression does with a function value.
type destination struct {
	use   valueUse
	fn    *types.Func // argumentValue
	index int         // of the argument
	v     *types.Var  // storedValue
	owner string      // of a field, such as lib.T
}

// String describes the function or variable that gets the value.
func (d destination) String() string {
	switch {
	case d.use == argumentValue:
		return functionName(d.fn)
	case d.use != storedValue:
		return ""
	case d.v.IsField() && d.owner != "":
		return "the field " + d.owner + "." + d.v.Name()
	case d.v.IsField():
		return "the field " + d.v.Name()
	}
	return "the variable " + d.v.Name()
}

// destinationOf finds out what happens to the value of the identifier or
// function literal at cur.
func destinationOf(info *types.Info, cur inspector.Cursor) destination {
	cur = wholeValue(info, cur)
	kind, i := cur.ParentEdge()
	switch kind {
	case edge.CallExpr_Fun:
		return destination{use: calledValue}
	case edge.ReturnStmt_Results:
		return destination{use: returnedValue}
	case edge.CallExpr_Args:
		call := cur.Parent().Node().(*ast.CallExpr)
		if fn, ok := typeutil.Callee(info, call).(*types.Func); ok {
			if i = argumentIndex(info, call, i); i >= 0 {
				return destination{use: argumentValue, fn: fn.Origin(), index: i}
			}
		}
	case edge.KeyValueExpr_Value:
		pair := cur.Parent()
		if key, ok := pair.Node().(*ast.KeyValueExpr).Key.(*ast.Ident); ok && pair.ParentEdgeKind() == edge.CompositeLit_Elts {
			if v, ok := info.Uses[key].(*types.Var); ok && v.IsField() {
				return destination{use: storedValue, v: v.Origin(), owner: typeName(info.TypeOf(pair.Parent().Node().(*ast.CompositeLit)))}
			}
		}
	case edge.CompositeLit_Elts:
		t := info.TypeOf(cur.Parent().Node().(*ast.CompositeLit))
		if t == nil {
			break
		}
		if s, ok := deref(t).Underlying().(*types.Struct); ok && i < s.NumFields() {
			return destination{use: storedValue, v: s.Field(i).Origin(), owner: typeName(t)}
		}
	case edge.AssignStmt_Rhs:
		if stmt := cur.Parent().Node().(*ast.AssignStmt); len(stmt.Lhs) == len(stmt.Rhs) {
			return assigned(info, stmt.Lhs[i])
		}
	case edge.ValueSpec_Values:
		if spec := cur.Parent().Node().(*ast.ValueSpec); len(spec.Names) == len(spec.Values) {
			return assigned(info, spec.Names[i])
		}
	}
	return destination{}
}

// argumentIndex returns the index of the parameter for an argument, or -1. The
// first argument of a method expression, T.Method(t), is the receiver.
func argumentIndex(info *types.Info, call *ast.CallExpr, i int) int {
	if sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr); ok {
		if s := info.Selections[sel]; s != nil && s.Kind() == types.MethodExpr {
			return i - 1
		}
	}
	return i
}

func assigned(info *types.Info, left ast.Expr) destination {
	d := destination{use: storedValue}
	switch left := ast.Unparen(left).(type) {
	case *ast.Ident:
		d.v, _ = info.ObjectOf(left).(*types.Var)
	case *ast.SelectorExpr:
		d.v, _ = info.ObjectOf(left.Sel).(*types.Var)
		if s := info.Selections[left]; s != nil {
			d.owner = typeName(s.Recv())
		}
	}
	if d.v == nil || d.v.Name() == "_" {
		return destination{}
	}
	d.v = d.v.Origin()
	return d
}

func deref(t types.Type) types.Type {
	t = types.Unalias(t)
	if p, ok := t.(*types.Pointer); ok {
		return types.Unalias(p.Elem())
	}
	return t
}

// typeName returns the name of a type with that of its package, or "".
func typeName(t types.Type) string {
	if t == nil {
		return ""
	}
	named, ok := deref(t).(*types.Named)
	if !ok {
		return ""
	}
	if pkg := named.Obj().Pkg(); pkg != nil {
		return pkg.Name() + "." + named.Obj().Name()
	}
	return named.Obj().Name()
}

// A valueSite is an identifier in a type-checked file.
type valueSite struct {
	f   typedFile
	cur inspector.Cursor
}

func (s valueSite) destination() destination { return destinationOf(s.f.pkg.TypesInfo(), s.cur) }

// literal returns the function literal around a use, unless it runs at once.
func (s valueSite) literal() (inspector.Cursor, bool) {
	for lit := range s.cur.Enclosing((*ast.FuncLit)(nil)) {
		if wholeValue(s.f.pkg.TypesInfo(), lit).ParentEdgeKind() != edge.CallExpr_Fun {
			return lit, true
		}
	}
	return inspector.Cursor{}, false
}

// cursorAt returns the syntax at a location of the workspace.
func (w *callWalker) cursorAt(ctx context.Context, loc protocol.Location) (valueSite, bool, error) {
	f, err := w.check(ctx, loc.URI)
	if err != nil {
		return valueSite{}, false, err
	}
	start, end, err := f.pgf.RangePos(loc.Range)
	if err != nil {
		return valueSite{}, false, err
	}
	cur, ok := f.pgf.Cursor().FindByPos(start, end)
	return valueSite{f, cur}, ok, nil
}

// references returns the identifiers in the workspace that refer to the object
// declared at loc.
func (w *callWalker) references(ctx context.Context, loc protocol.Location) ([]valueSite, error) {
	fh, err := w.snapshot.ReadFile(ctx, loc.URI)
	if err != nil {
		return nil, err
	}
	refs, err := golang.References(ctx, w.snapshot, fh, loc.Range, false)
	if err != nil {
		return nil, ctx.Err() // no answer about this object
	}
	var sites []valueSite
	for _, ref := range refs {
		if !w.files[ref.URI] || isTestFile(ref.URI) && !w.tests {
			continue
		}
		site, ok, err := w.cursorAt(ctx, ref)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		if _, ok := site.cur.Node().(*ast.Ident); ok {
			sites = append(sites, site)
		}
	}
	return sites, nil
}

// isLocal reports whether a variable belongs to a function.
func isLocal(v *types.Var) bool {
	return !v.IsField() && v.Pkg() != nil && v.Parent() != v.Pkg().Scope()
}

// variableUses returns the uses of a variable or field. Those of a local
// variable are in the declaration around from.
func (w *callWalker) variableUses(ctx context.Context, from valueSite, v *types.Var) ([]valueSite, error) {
	if !isLocal(v) {
		loc, err := golang.ObjectLocation(ctx, from.f.pkg.FileSet(), w.snapshot, v)
		if err != nil {
			return nil, ctx.Err()
		}
		return w.references(ctx, loc)
	}
	var sites []valueSite
	info := from.f.pkg.TypesInfo()
	for decl := range from.cur.Enclosing((*ast.FuncDecl)(nil), (*ast.GenDecl)(nil)) {
		for cur := range decl.Preorder((*ast.Ident)(nil)) {
			if info.Uses[cur.Node().(*ast.Ident)] == v {
				sites = append(sites, valueSite{from.f, cur})
			}
		}
	}
	return sites, nil
}

// parameter returns the parameter of a function in the workspace, and the site
// of its function declaration. An interface method stands for its only
// implementation.
func (w *callWalker) parameter(ctx context.Context, from valueSite, d destination) (valueSite, *types.Var, error) {
	n, err := w.nodeOf(ctx, from.f.pkg, d.fn)
	if err != nil || n == nil {
		return valueSite{}, nil, err
	}
	if n.iface {
		impls, count, err := w.implementations(ctx, n)
		if err != nil || count != 1 {
			return valueSite{}, nil, err
		}
		n = impls[0]
	}
	if !w.files[n.loc.URI] {
		return valueSite{}, nil, nil
	}
	name, ok, err := w.cursorAt(ctx, n.loc)
	if err != nil || !ok {
		return valueSite{}, nil, err
	}
	id, ok := name.cur.Node().(*ast.Ident)
	if !ok {
		return valueSite{}, nil, nil
	}
	fn, ok := name.f.pkg.TypesInfo().Defs[id].(*types.Func)
	if !ok {
		return valueSite{}, nil, nil
	}
	params := fn.Signature().Params()
	if d.index >= params.Len() || fn.Signature().Variadic() && d.index == params.Len()-1 {
		return valueSite{}, nil, nil // one of several values
	}
	return name, params.At(d.index), nil
}

// follow describes the way of the function value at site to its call, one line
// for each place that hands it on.
func (w *callWalker) follow(ctx context.Context, site valueSite) ([]string, error) {
	var lines []string
	subject := "it"
	d := site.destination()
	seen := make(map[*types.Var]bool)
	for range flowMaxHops {
		from, v := site, d.v
		if d.use == argumentValue {
			var err error
			if from, v, err = w.parameter(ctx, site, d); err != nil {
				return lines, err
			}
		} else if d.use != storedValue {
			break
		}
		if v == nil || seen[v] {
			break
		}
		seen[v] = true
		uses, err := w.variableUses(ctx, from, v)
		if err != nil {
			return lines, err
		}
		d = destination{}
		for _, use := range uses {
			if next := use.destination(); next.use > d.use {
				site, d = use, next
			}
		}
		var does string
		switch d.use {
		case calledValue:
			does = "calls " + subject
		case argumentValue:
			does = "passes " + subject + " to " + d.String()
		case storedValue:
			does = "stores " + subject + " in " + d.String()
		case returnedValue:
			does = "returns " + subject
		default:
			return lines, nil
		}
		where := ""
		if n, err := w.enclosing(site.f.pgf, site.cur); err != nil {
			return lines, err
		} else if n != nil {
			where = n.name + " "
		}
		line, err := lineOf(site)
		if err != nil {
			return lines, err
		}
		text := w.position(site.f.pgf.URI, line) + " " + where + does
		lit, inLiteral := site.literal()
		if inLiteral {
			text += ", in a function literal"
			if receiver := destinationOf(site.f.pkg.TypesInfo(), lit).String(); receiver != "" {
				text += " for " + receiver
			}
		}
		lines = append(lines, text)
		if d.use == calledValue {
			if !inLiteral {
				break
			}
			// The call runs when something calls the literal.
			site = valueSite{site.f, lit}
			d, subject = site.destination(), "the literal"
		}
	}
	return lines, nil
}

func lineOf(site valueSite) (uint32, error) {
	rng, err := site.f.pgf.NodeRange(site.cur.Node())
	return rng.Start.Line, err
}

// A functionValue is an expression that is called.
type functionValue struct {
	site  valueSite
	in    string // the function that calls it
	found *calls
}

// targets returns the functions that the program passes for a function value.
func (w *callWalker) targets(ctx context.Context, value *functionValue) (calls, error) {
	if value.found != nil {
		return *value.found, nil
	}
	s := sourceSearch{w: w, seen: make(map[*types.Var]bool)}
	if err := s.expression(ctx, value.site, 0); err != nil {
		return calls{}, err
	}
	c := calls{edges: s.edges.list}
	switch {
	case len(c.edges) == 0:
		c.note = "target unknown"
	case s.unknown:
		c.note = "other functions are possible"
	}
	value.found = &c
	return c, nil
}

// A sourceSearch collects the functions that an expression can stand for.
type sourceSearch struct {
	w       *callWalker
	seen    map[*types.Var]bool
	edges   edgeList
	unknown bool // some sources have no known function
}

func (s *sourceSearch) expression(ctx context.Context, site valueSite, depth int) error {
	info := site.f.pkg.TypesInfo()
	cur := site.cur.Unparen()
	id, _ := cur.Node().(*ast.Ident)
	switch node := cur.Node().(type) {
	case *ast.FuncLit:
		n, err := s.w.literal(site.f, cur)
		if err != nil {
			return err
		}
		return s.add(n, valueSite{site.f, cur})
	case *ast.CallExpr:
		if info.Types[node.Fun].IsType() && len(node.Args) == 1 {
			return s.expression(ctx, valueSite{site.f, cur.ChildAt(edge.CallExpr_Args, 0)}, depth)
		}
	case *ast.IndexExpr:
		if info.Types[node.Index].IsType() {
			return s.expression(ctx, valueSite{site.f, cur.ChildAt(edge.IndexExpr_X, -1)}, depth)
		}
	case *ast.IndexListExpr:
		return s.expression(ctx, valueSite{site.f, cur.ChildAt(edge.IndexListExpr_X, -1)}, depth)
	case *ast.SelectorExpr:
		id = node.Sel
	}
	if id == nil {
		s.unknown = true
		return nil
	}
	switch obj := info.ObjectOf(id).(type) {
	case *types.Nil:
		return nil
	case *types.Func:
		n, err := s.w.nodeOf(ctx, site.f.pkg, obj.Origin())
		if err != nil {
			return err
		}
		return s.add(n, valueSite{site.f, cur})
	case *types.Var:
		return s.variable(ctx, valueSite{site.f, cur}, obj.Origin(), depth)
	}
	s.unknown = true
	return nil
}

// add records a function and the place that names it.
func (s *sourceSearch) add(n *callNode, site valueSite) error {
	if n == nil || len(s.edges.list) >= flowMaxTargets {
		s.unknown = true
		return nil
	}
	line, err := lineOf(site)
	if err != nil {
		return err
	}
	s.edges.add(n, callSite{callManner: callManner{kind: possibleValue}, uri: site.f.pgf.URI, line: line})
	return nil
}

func (s *sourceSearch) variable(ctx context.Context, site valueSite, v *types.Var, depth int) error {
	if s.seen[v] {
		return nil
	}
	s.seen[v] = true
	if depth == flowMaxDepth {
		s.unknown = true
		return nil
	}
	if isLocal(v) {
		if index, name, ok := s.parameterOf(site, v); ok {
			return s.arguments(ctx, name, index, depth)
		}
	}
	uses, err := s.w.variableUses(ctx, site, v)
	if err != nil {
		return err
	}
	found := false
	if !v.IsField() {
		// The declaration is not one of the uses.
		if decl, ok, err := s.declaration(ctx, site, v); err != nil {
			return err
		} else if ok {
			uses = append([]valueSite{decl}, uses...)
		}
	}
	for _, use := range uses {
		value, ok := valueFor(use)
		if !ok {
			continue
		}
		found = true
		if err := s.expression(ctx, value, depth); err != nil {
			return err
		}
	}
	s.unknown = s.unknown || !found
	return nil
}

func (s *sourceSearch) declaration(ctx context.Context, site valueSite, v *types.Var) (valueSite, bool, error) {
	loc, err := golang.ObjectLocation(ctx, site.f.pkg.FileSet(), s.w.snapshot, v)
	if err != nil || !s.w.files[loc.URI] {
		return valueSite{}, false, ctx.Err()
	}
	return s.w.cursorAt(ctx, loc)
}

// valueFor returns the expression that a statement stores in the variable or
// field at use.
func valueFor(use valueSite) (valueSite, bool) {
	cur := use.cur
	if cur.ParentEdgeKind() == edge.SelectorExpr_Sel {
		cur = cur.Parent()
	}
	kind, i := cur.UnparenEnclosing().ParentEdge()
	parent := cur.UnparenEnclosing().Parent()
	switch kind {
	case edge.KeyValueExpr_Key:
		return valueSite{use.f, parent.ChildAt(edge.KeyValueExpr_Value, -1)}, true
	case edge.AssignStmt_Lhs:
		if stmt := parent.Node().(*ast.AssignStmt); len(stmt.Lhs) == len(stmt.Rhs) && (stmt.Tok == token.ASSIGN || stmt.Tok == token.DEFINE) {
			return valueSite{use.f, parent.ChildAt(edge.AssignStmt_Rhs, i)}, true
		}
	case edge.ValueSpec_Names:
		if spec := parent.Node().(*ast.ValueSpec); len(spec.Names) == len(spec.Values) {
			return valueSite{use.f, parent.ChildAt(edge.ValueSpec_Values, i)}, true
		}
	}
	return valueSite{}, false
}

// parameterOf reports whether v is a parameter of the named function around
// site, and returns its index and the name of the function.
func (s *sourceSearch) parameterOf(site valueSite, v *types.Var) (int, valueSite, bool) {
	for decl := range site.cur.Enclosing((*ast.FuncDecl)(nil)) {
		name := decl.ChildAt(edge.FuncDecl_Name, -1)
		fn, ok := site.f.pkg.TypesInfo().Defs[name.Node().(*ast.Ident)].(*types.Func)
		if !ok {
			break
		}
		params := fn.Signature().Params()
		for i := range params.Len() {
			if params.At(i) == v {
				return i, valueSite{site.f, name}, !fn.Signature().Variadic() || i < params.Len()-1
			}
		}
	}
	return 0, valueSite{}, false
}

// arguments follows the arguments that the callers of a function pass.
func (s *sourceSearch) arguments(ctx context.Context, name valueSite, index, depth int) error {
	n, err := s.w.declared(name.f.pgf, name.cur)
	if err != nil || n == nil {
		s.unknown = true
		return err
	}
	refs, err := s.w.references(ctx, n.loc)
	if err != nil {
		return err
	}
	found := false
	for _, ref := range refs {
		info := ref.f.pkg.TypesInfo()
		fn, ok := info.Uses[ref.cur.Node().(*ast.Ident)].(*types.Func)
		if !ok || !samePosition(ref.f.pkg, fn.Origin(), n) && !isInterfaceMethod(fn) {
			continue // a corresponding method of another type
		}
		found = true
		whole := wholeValue(info, ref.cur)
		if whole.ParentEdgeKind() != edge.CallExpr_Fun {
			s.unknown = true
			continue
		}
		call := whole.Parent()
		argument := index
		if argumentIndex(info, call.Node().(*ast.CallExpr), 0) < 0 {
			argument++
		}
		if argument >= len(call.Node().(*ast.CallExpr).Args) {
			s.unknown = true // the results of another call
			continue
		}
		if err := s.expression(ctx, valueSite{ref.f, call.ChildAt(edge.CallExpr_Args, argument)}, depth+1); err != nil {
			return err
		}
	}
	s.unknown = s.unknown || !found
	return nil
}

// literal returns the node of a function literal.
func (w *callWalker) literal(f typedFile, cur inspector.Cursor) (*callNode, error) {
	offset, err := safetoken.Offset(f.pgf.Tok, cur.Node().Pos())
	if err != nil {
		return nil, err
	}
	key := callKey{f.pgf.URI, offset}
	if n, ok := w.nodes[key]; ok {
		return n, nil
	}
	n := &callNode{key: key, name: "function literal", literal: true}
	if outer, err := w.enclosing(f.pgf, cur); err != nil {
		return nil, err
	} else if outer != nil {
		n.name += " in " + outer.name
	}
	if n.loc, err = f.pgf.NodeLocation(cur.Node()); err != nil {
		return nil, err
	}
	w.nodes[key] = n
	return n, nil
}

// conditions returns the conditions around the call at cur, and those that end
// the function or the step of a loop before it.
func conditions(f typedFile, cur inspector.Cursor) (when, unless []string) {
	info := f.pkg.TypesInfo()
	text := func(n ast.Node) string {
		source, err := f.pgf.NodeText(n)
		if err != nil {
			return "?"
		}
		return shorten(strings.Join(strings.Fields(string(source)), " "))
	}
	guards := func(before []ast.Stmt) {
		for _, stmt := range slices.Backward(before) {
			if guard, ok := stmt.(*ast.IfStmt); ok && guard.Else == nil && leaves(guard.Body) && !isErrorCheck(info, guard.Cond) {
				unless = append(unless, text(guard.Cond))
			}
		}
	}
	for {
		kind, i := cur.ParentEdge()
		parent := cur.Parent()
		switch kind {
		case edge.IfStmt_Body:
			when = append(when, text(parent.Node().(*ast.IfStmt).Cond))
		case edge.IfStmt_Else:
			unless = append(unless, text(parent.Node().(*ast.IfStmt).Cond))
		case edge.BlockStmt_List:
			guards(parent.Node().(*ast.BlockStmt).List[:i])
		case edge.CommClause_Body:
			guards(parent.Node().(*ast.CommClause).Body[:i])
		case edge.CaseClause_Body:
			clause := parent.Node().(*ast.CaseClause)
			guards(clause.Body[:i])
			when = append(when, caseText(clause, parent.Parent().Parent().Node(), text))
		case edge.FuncDecl_Body, edge.FuncLit_Body, edge.Invalid:
			return outermostFirst(when), outermostFirst(unless)
		}
		cur = parent
	}
}

// outermostFirst reverses conditions, and keeps the nearest of equal ones.
func outermostFirst(conditions []string) []string {
	var unique []string
	for _, c := range conditions {
		if !slices.Contains(unique, c) {
			unique = append(unique, c)
		}
	}
	slices.Reverse(unique)
	return unique
}

func caseText(clause *ast.CaseClause, statement ast.Node, text func(ast.Node) string) string {
	var values []string
	for _, value := range clause.List {
		values = append(values, text(value))
	}
	list := strings.Join(values, ", ")
	if len(values) == 0 {
		list = "default"
	}
	switch statement := statement.(type) {
	case *ast.SwitchStmt:
		if statement.Tag != nil {
			return "case " + list + " of " + text(statement.Tag)
		}
		if len(values) != 0 {
			return list
		}
	case *ast.TypeSwitchStmt:
		return "case " + list + " of " + text(statement.Assign)
	}
	return "case " + list
}

// leaves reports whether the statements after a block do not run.
func leaves(block *ast.BlockStmt) bool {
	if len(block.List) == 0 {
		return false
	}
	switch last := block.List[len(block.List)-1].(type) {
	case *ast.ReturnStmt:
		return true
	case *ast.BranchStmt:
		return last.Tok != token.FALLTHROUGH
	case *ast.ExprStmt:
		if call, ok := last.X.(*ast.CallExpr); ok {
			id, ok := call.Fun.(*ast.Ident)
			return ok && id.Name == "panic"
		}
	}
	return false
}

// isErrorCheck reports whether a condition is only err != nil. Almost every
// call has one before it.
func isErrorCheck(info *types.Info, cond ast.Expr) bool {
	check, ok := ast.Unparen(cond).(*ast.BinaryExpr)
	if !ok || check.Op != token.NEQ || !info.Types[check.Y].IsNil() {
		return false
	}
	t := info.TypeOf(check.X)
	return t != nil && types.Implements(t, types.Universe.Lookup("error").Type().Underlying().(*types.Interface))
}
