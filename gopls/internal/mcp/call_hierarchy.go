// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package mcp

import (
	"cmp"
	"container/heap"
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/types"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/tools/go/ast/edge"
	"golang.org/x/tools/go/ast/inspector"
	"golang.org/x/tools/go/types/typeutil"
	"golang.org/x/tools/gopls/internal/cache"
	"golang.org/x/tools/gopls/internal/cache/metadata"
	"golang.org/x/tools/gopls/internal/cache/parsego"
	"golang.org/x/tools/gopls/internal/cache/symbols"
	"golang.org/x/tools/gopls/internal/golang"
	"golang.org/x/tools/gopls/internal/protocol"
	"golang.org/x/tools/gopls/internal/util/safetoken"
)

// Limits of one go_call_hierarchy request. They bound the work of a search in
// a large workspace and the size of the answer.
const (
	callsDefaultDepth = 2
	callsMaxDepth     = 8
	callsMaxTree      = 150              // functions in a tree
	callsMaxSiblings  = 40               // callers or callees of one function
	callsMaxSearch    = 1500             // functions expanded for a path
	callsMaxPaths     = 3                // in an answer
	callsMaxImpls     = 6                // implementations named for an interface method
	callsMaxPackages  = 64               // type-checked packages kept in memory
	callsMaxOutside   = 3                // interfaces of other modules followed to their calls
	callsMaxFilters   = 4                // functions in through or avoid
	callsMaxQuoted    = 30               // callers in a tree with source lines
	callsMaxValues    = 8                // function values explained below an answer
	callsMaxWhen      = 3                // conditions shown for a call
	callsExtra        = 5 * time.Second  // to look for more paths after the first
	callsTimeout      = 18 * time.Second // of a search
	callsExplain      = 4 * time.Second  // of it, to explain the paths
	callsTotal        = 22 * time.Second // of a request, since clients do not wait for long
)

type callHierarchyParams struct {
	Symbol       string `json:"symbol" jsonschema:"the function or method, such as Foo, T.Method or lib.T.Method. Without file, qualify it with its package name or path, such as main.main or example.com/lib.T.Method, unless the name is unique"`
	File         string `json:"file,omitempty" jsonschema:"the absolute path to a file that declares or uses the symbol. Omit it for a package-qualified symbol"`
	Direction    string `json:"direction,omitempty" jsonschema:"callers (default) or callees"`
	Depth        int    `json:"depth,omitempty" jsonschema:"the number of levels, 1 to 8 (default 2)"`
	From         string `json:"from,omitempty" jsonschema:"find call paths from this function to symbol, for example main.main. Direction and depth do not apply"`
	FromFile     string `json:"from_file,omitempty" jsonschema:"the absolute path to a file that declares or uses from"`
	IncludeTests bool   `json:"include_tests,omitempty" jsonschema:"also follow calls in _test.go files"`

	Through []string `json:"through,omitempty" jsonschema:"with from: only paths through these functions, types or packages, such as lib.T.Method, lib.T or lib"`
	Avoid   []string `json:"avoid,omitempty" jsonschema:"with from: no paths through these functions, types or packages. The function in from is always allowed"`
}

// callHierarchyHandler is the handler for the "go_call_hierarchy" tool.
func (h *handler) callHierarchyHandler(ctx context.Context, req *mcp.CallToolRequest, params callHierarchyParams) (*mcp.CallToolResult, any, error) {
	started := time.Now()
	countGoCallHierarchyMCP.Inc()
	switch params.Direction {
	case "", "callers", "callees":
	default:
		return nil, nil, fmt.Errorf("invalid direction %q: use callers or callees", params.Direction)
	}
	if params.Depth < 0 || params.Depth > callsMaxDepth {
		return nil, nil, fmt.Errorf("invalid depth %d: use 1 to %d", params.Depth, callsMaxDepth)
	}
	if params.From == "" && len(params.Through)+len(params.Avoid) > 0 {
		return nil, nil, fmt.Errorf("through and avoid select call paths, so they need from")
	}
	if len(params.Through) > callsMaxFilters || len(params.Avoid) > callsMaxFilters {
		return nil, nil, fmt.Errorf("through and avoid take up to %d functions, types or packages", callsMaxFilters)
	}

	// Both symbols must come from one snapshot. A file brings the changes on
	// disk into the session, so resolve against the snapshot that it returns.
	var (
		snapshot *cache.Snapshot
		release  func()
		err      error
	)
	switch {
	case params.File != "":
		_, snapshot, release, err = h.fileOf(ctx, params.File)
	case params.FromFile != "":
		_, snapshot, release, err = h.fileOf(ctx, params.FromFile)
	default:
		snapshot, release, err = h.snapshot()
	}
	if err != nil {
		return nil, nil, err
	}
	defer release()

	w, err := newCallWalker(ctx, snapshot, params.IncludeTests)
	if err != nil {
		return nil, nil, err
	}
	targets, err := w.resolve(ctx, params.File, params.Symbol)
	if err != nil {
		return nil, nil, err
	}
	if len(targets) > 1 {
		return nil, nil, w.ambiguous(params.Symbol, targets)
	}
	var starts []*callNode
	if params.From != "" {
		if starts, err = w.resolve(ctx, params.FromFile, params.From); err != nil {
			return nil, nil, err
		}
	}
	// Calls of test functions are only in test files.
	for _, n := range append(slices.Clip(starts), targets[0]) {
		w.tests = w.tests || isTestFile(n.loc.URI)
	}

	// In a new workspace the lookup above takes a part of the time.
	search, cancel := context.WithTimeout(ctx, max(callsExplain, min(callsTimeout, callsTotal-time.Since(started))))
	defer cancel()
	var text string
	if params.From != "" {
		w.through, w.avoid = newPathFilter(params.Through), newPathFilter(params.Avoid)
		text, err = w.paths(search, starts, targets[0])
	} else {
		text, err = w.tree(search, targets[0], params.Direction == "callees", cmp.Or(params.Depth, callsDefaultDepth))
	}
	if err != nil {
		return nil, nil, err
	}
	return textResult(text), nil, nil
}

// A callNode is a function, a method, an interface method or a package
// variable whose initializer calls functions.
type callNode struct {
	key     callKey
	name    string // such as (*lib.T).Method
	loc     protocol.Location
	method  bool // concrete method
	iface   bool // interface method
	value   bool // package variable
	entry   bool // called by the runtime: main.main and init
	literal bool // function literal
	dynamic *functionValue
}

// A callKey identifies a declaration by the position of its name.
type callKey struct {
	uri    protocol.DocumentURI
	offset int
}

type callKind int

const (
	plainCall      callKind = iota
	passedValue             // the function is passed on, not called
	variableUse             // the package variable is used
	dynamicCall             // a function value is called
	implementation          // of an interface method
	possibleValue           // the function is passed on as the function value
)

// A callManner says how a function is called.
type callManner struct {
	kind callKind
	via  *callNode // interface method that stands between caller and callee
	to   string    // where a passed value goes
	note string    // such as "go" or "defer"
}

type callSite struct {
	callManner
	uri    protocol.DocumentURI
	line   uint32
	offset int // of the identifier, 0 if there is none
}

// A callEdge leads from a function to one of its callers or callees.
type callEdge struct {
	node  *callNode
	sites []callSite
}

// calls is the result of expanding a node in one direction.
type calls struct {
	edges   []callEdge
	outside []string // functions of other modules, for callees
	note    string
}

type typedFile struct {
	pkg *cache.Package
	pgf *parsego.File
}

// A callWalker answers one request. It keeps what it learned about files and
// functions, because a search returns to the same ones.
type callWalker struct {
	snapshot  *cache.Snapshot
	tests     bool
	root      string
	packages  []*metadata.Package           // of the workspace, test variants last
	files     map[protocol.DocumentURI]bool // Go files of the workspace
	workspace map[metadata.PackagePath]bool

	typed     map[protocol.DocumentURI]typedFile
	checked   int // packages in typed
	parsed    map[protocol.DocumentURI]*parsego.File
	nodes     map[callKey]*callNode
	callersOf map[callKey]calls
	impls     map[callKey][]*callNode
	implCount map[callKey]int
	usedIface map[callKey]*callNode // named in the answer
	usedValue []*callNode           // function values in the answer

	through, avoid *pathFilter
	skippedTests   int
}

func newCallWalker(ctx context.Context, snapshot *cache.Snapshot, tests bool) (*callWalker, error) {
	workspace, err := snapshot.WorkspaceMetadata(ctx)
	if err != nil {
		return nil, err
	}
	w := &callWalker{
		snapshot:  snapshot,
		tests:     tests,
		root:      snapshot.Folder().Path(),
		workspace: make(map[metadata.PackagePath]bool),
		files:     make(map[protocol.DocumentURI]bool),
		typed:     make(map[protocol.DocumentURI]typedFile),
		parsed:    make(map[protocol.DocumentURI]*parsego.File),
		nodes:     make(map[callKey]*callNode),
		callersOf: make(map[callKey]calls),
		impls:     make(map[callKey][]*callNode),
		through:   newPathFilter(nil),
		avoid:     newPathFilter(nil),
		implCount: make(map[callKey]int),
		usedIface: make(map[callKey]*callNode),
	}
	for _, mp := range workspace {
		w.workspace[mp.PkgPath] = true
		for _, uri := range mp.CompiledGoFiles {
			w.files[uri] = true
		}
		if len(mp.CompiledGoFiles) > 0 {
			w.packages = append(w.packages, mp)
		}
	}
	slices.SortFunc(w.packages, func(a, b *metadata.Package) int {
		return cmp.Or(cmp.Compare(a.ForTest, b.ForTest), cmp.Compare(a.ID, b.ID))
	})
	return w, nil
}

// resolve finds the functions that a request names. A package-qualified symbol
// without a file can stand for more than one, such as main.main.
func (w *callWalker) resolve(ctx context.Context, path, symbol string) ([]*callNode, error) {
	symbol = plainReceiver(strings.TrimSpace(symbol))
	if path != "" {
		uri := protocol.URIFromPath(path)
		loc, err := symbolLocation(ctx, w.snapshot, uri, symbol)
		if err != nil {
			// The file can also belong to the package that qualifies the
			// symbol, as in main.main.
			if _, name, ok := strings.Cut(symbol, "."); ok {
				if inner, innerErr := symbolLocation(ctx, w.snapshot, uri, name); innerErr == nil {
					loc, err = inner, nil
				}
			}
		}
		if err != nil {
			// The symbol can belong to a package that the file does not import.
			if found, foundErr := w.resolve(ctx, "", symbol); foundErr == nil {
				return found, nil
			}
			return nil, err
		}
		n, err := w.nodeAt(ctx, loc)
		if err != nil {
			return nil, err
		}
		if n == nil || n.value {
			return nil, notFunction(symbol)
		}
		return []*callNode{n}, nil
	}

	ids := make([]metadata.PackageID, len(w.packages))
	for i, mp := range w.packages {
		ids[i] = mp.ID
	}
	index, err := w.snapshot.Symbols(ctx, ids...)
	if err != nil {
		return nil, err
	}
	var found []*callNode
	other := false // the symbol is not a function
	add := func(loc protocol.Location) error {
		n, err := w.nodeAt(ctx, loc)
		if err != nil {
			return err
		}
		if n == nil || n.value {
			other = true
		} else if !slices.Contains(found, n) {
			found = append(found, n)
		}
		return nil
	}
	// declared adds the symbols of a package that match.
	declared := func(pkg *symbols.Package, match func(name string) bool) (bool, error) {
		any := false
		for i, list := range pkg.Symbols {
			for _, sym := range list {
				if match(sym.Name) {
					any = true
					if err := add(pkg.Files[i].Location(sym.Range)); err != nil {
						return any, err
					}
				}
			}
		}
		return any, nil
	}
	for i, mp := range w.packages {
		name, ok := cutPackage(mp, symbol)
		if !ok {
			continue
		}
		any, err := declared(index[i], func(s string) bool { return s == name })
		if err != nil {
			return nil, err
		}
		if !any && mp.ForTest == "" && strings.Contains(name, ".") {
			// The method can come from an embedded type.
			if loc, err := symbolLocation(ctx, w.snapshot, mp.CompiledGoFiles[0], name); err == nil {
				if err := add(loc); err != nil {
					return nil, err
				}
			} else if ctx.Err() != nil {
				return nil, ctx.Err()
			}
		}
	}
	if len(found) > 0 {
		return found, nil
	}
	if other {
		return nil, notFunction(symbol)
	}
	// The package can be missing. Accept the name if it is the only one.
	for i := range w.packages {
		if _, err := declared(index[i], func(s string) bool { return s == symbol || strings.HasSuffix(s, "."+symbol) }); err != nil {
			return nil, err
		}
	}
	if len(found) == 0 {
		return nil, fmt.Errorf("no function or method %s in the workspace. Write it as package.Function or package.Type.Method, or set file", symbol)
	}
	if len(found) == 1 || !slices.ContainsFunc(found, func(n *callNode) bool { return !n.entry }) {
		return found, nil // the entry points are for a request with from=main
	}
	return nil, w.ambiguous(symbol, found)
}

func (w *callWalker) ambiguous(symbol string, nodes []*callNode) error {
	var b strings.Builder
	for _, n := range nodes[:min(len(nodes), callsMaxSiblings)] {
		fmt.Fprintf(&b, "\n- %s %s", n.name, w.position(n.loc.URI, n.loc.Range.Start.Line))
	}
	if more := len(nodes) - callsMaxSiblings; more > 0 {
		fmt.Fprintf(&b, "\n- cut, %d more", more)
	}
	return fmt.Errorf("%s is ambiguous. Qualify it with the package path, or set file:%s", symbol, b.String())
}

func notFunction(symbol string) error {
	return fmt.Errorf("%s is not a function or method. Use go_symbol_references for other symbols", symbol)
}

// cutPackage removes the name, the import path or its last elements from a
// qualified symbol.
func cutPackage(mp *metadata.Package, symbol string) (string, bool) {
	if name, ok := strings.CutPrefix(symbol, string(mp.Name)+"."); ok {
		return name, true
	}
	path := string(mp.PkgPath)
	for {
		if name, ok := strings.CutPrefix(symbol, path+"."); ok {
			return name, true
		}
		_, rest, ok := strings.Cut(path, "/")
		if !ok {
			return "", false
		}
		path = rest
	}
}

func (w *callWalker) position(uri protocol.DocumentURI, line uint32) string {
	return fmt.Sprintf("%s:%d", shortPath(w.root, uri), line+1)
}

func isTestFile(uri protocol.DocumentURI) bool { return strings.HasSuffix(uri.Path(), "_test.go") }

// check returns the type-checked package of a file.
func (w *callWalker) check(ctx context.Context, uri protocol.DocumentURI) (typedFile, error) {
	if f, ok := w.typed[uri]; ok {
		return f, nil
	}
	pkg, pgf, err := golang.NarrowestPackageForFile(ctx, w.snapshot, uri)
	if err != nil {
		return typedFile{}, err
	}
	if w.checked++; w.checked > callsMaxPackages {
		clear(w.typed)
		clear(w.parsed)
		w.checked = 1
	}
	// The other files of the package need no second check.
	for _, other := range pkg.CompiledGoFiles() {
		if _, ok := w.typed[other.URI]; !ok && isTestFile(other.URI) == isTestFile(uri) {
			w.typed[other.URI] = typedFile{pkg, other}
		}
	}
	f := typedFile{pkg, pgf}
	w.typed[uri] = f
	return f, nil
}

func (w *callWalker) parse(ctx context.Context, uri protocol.DocumentURI) (*parsego.File, error) {
	if f, ok := w.typed[uri]; ok {
		return f.pgf, nil
	}
	if pgf, ok := w.parsed[uri]; ok {
		return pgf, nil
	}
	fh, err := w.snapshot.ReadFile(ctx, uri)
	if err != nil {
		return nil, err
	}
	pgf, err := w.snapshot.ParseGo(ctx, fh, parsego.Full)
	if err != nil {
		return nil, err
	}
	w.parsed[uri] = pgf
	return pgf, nil
}

// nodeAt returns the function or package variable whose name is declared at
// loc. It returns nil for any other declaration.
func (w *callWalker) nodeAt(ctx context.Context, loc protocol.Location) (*callNode, error) {
	pgf, err := w.parse(ctx, loc.URI)
	if err != nil {
		return nil, err
	}
	start, end, err := pgf.RangePos(loc.Range)
	if err != nil {
		return nil, err
	}
	cur, ok := pgf.Cursor().FindByPos(start, end)
	if !ok {
		return nil, nil
	}
	return w.declared(pgf, cur)
}

// declared returns the node whose name is at cur.
func (w *callWalker) declared(pgf *parsego.File, cur inspector.Cursor) (*callNode, error) {
	id, ok := cur.Node().(*ast.Ident)
	if !ok {
		return nil, nil
	}
	offset, err := safetoken.Offset(pgf.Tok, id.Pos())
	if err != nil {
		return nil, err
	}
	key := callKey{pgf.URI, offset}
	if n, ok := w.nodes[key]; ok {
		return n, nil
	}
	name, kind := declarationName(pgf.File.Name.Name, cur)
	n := &callNode{key: key}
	switch kind {
	case funcDeclaration:
		n.entry = id.Name == "init" || id.Name == "main" && pgf.File.Name.Name == "main"
	case methodDeclaration:
		n.method = true
	case interfaceMethodDeclaration:
		n.iface = true
	case variableDeclaration:
		n.value = true
		n.entry = id.Name == "_"
	default:
		return nil, nil
	}
	n.name = name
	n.loc, err = pgf.NodeLocation(id)
	if err != nil {
		return nil, err
	}
	w.nodes[key] = n
	return n, nil
}

// use describes the role of an identifier that refers to a function.
func use(cur inspector.Cursor) (kind callKind, note string) {
	kind = passedValue
climb:
	for {
		switch cur.ParentEdgeKind() {
		case edge.SelectorExpr_Sel, edge.IndexExpr_X, edge.IndexListExpr_X, edge.ParenExpr_X:
			cur = cur.Parent()
		case edge.CallExpr_Fun:
			kind = plainCall
			cur = cur.Parent()
			break climb
		default:
			break climb
		}
	}
	if kind == plainCall {
		note = startedBy(cur)
	}
	// A function literal belongs to the named function around it, but it can
	// run at another time.
	for lit := range cur.Enclosing((*ast.FuncLit)(nil)) {
		if note != "" {
			break
		}
		note = "in a function literal"
		if lit.ParentEdgeKind() == edge.CallExpr_Fun {
			switch startedBy(lit.Parent()) {
			case "go":
				note = "in a goroutine"
			case "defer":
				note = "deferred"
			default:
				note = "" // called at once
			}
		}
	}
	return kind, note
}

func startedBy(call inspector.Cursor) string {
	switch call.ParentEdgeKind() {
	case edge.GoStmt_Call:
		return "go"
	case edge.DeferStmt_Call:
		return "defer"
	}
	return ""
}

// callers returns the uses of a function, grouped by the function that
// contains them.
func (w *callWalker) callers(ctx context.Context, n *callNode) (calls, error) {
	if c, ok := w.callersOf[n.key]; ok {
		return c, nil
	}
	var c calls
	if !n.entry {
		var err error
		if c.edges, err = w.uses(ctx, n, n); err != nil {
			return calls{}, err
		}
		// The references of a method include calls through interfaces of the
		// workspace. Follow the interfaces of other modules, such as
		// http.Handler, only where the chain would end otherwise.
		if len(c.edges) == 0 && n.method {
			supers, _, err := w.implementations(ctx, n)
			if err != nil {
				return calls{}, err
			}
			var names []string
			for _, super := range supers {
				if len(names) == callsMaxOutside {
					break
				}
				names = append(names, super.name)
				edges, err := w.uses(ctx, n, super)
				if err != nil {
					return calls{}, err
				}
				c.edges = append(c.edges, edges...)
			}
			if len(names) > 0 {
				c.note = "implements " + strings.Join(names, ", ") + ", code outside the workspace can call it"
			}
		}
	}
	w.callersOf[n.key] = c
	return c, nil
}

// uses finds the calls that can reach n in the references to queried, which is
// n itself or an interface method that n implements.
func (w *callWalker) uses(ctx context.Context, n, queried *callNode) ([]callEdge, error) {
	fh, err := w.snapshot.ReadFile(ctx, queried.loc.URI)
	if err != nil {
		return nil, err
	}
	refs, err := golang.References(ctx, w.snapshot, fh, queried.loc.Range, false)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("references to %s: %w", queried.name, err)
	}
	var edges edgeList
	for _, ref := range refs {
		if isTestFile(ref.URI) && !w.tests {
			w.skippedTests++
			continue
		}
		site := callSite{uri: ref.URI, line: ref.Range.Start.Line}
		if !strings.HasSuffix(ref.URI.Path(), ".go") {
			edges.add(&callNode{key: callKey{uri: ref.URI}, name: "assembly", loc: protocol.Location{URI: ref.URI}, entry: true}, site)
			continue
		}
		if !w.files[ref.URI] {
			continue // in the module that declares an interface
		}
		f, err := w.check(ctx, ref.URI)
		if err != nil {
			return nil, err
		}
		start, end, err := f.pgf.RangePos(ref.Range)
		if err != nil {
			return nil, err
		}
		cur, ok := f.pgf.Cursor().FindByPos(start, end)
		if !ok {
			continue
		}
		id, ok := cur.Node().(*ast.Ident)
		if !ok {
			continue
		}
		if fn, ok := f.pkg.TypesInfo().Uses[id].(*types.Func); ok {
			fn = fn.Origin()
			site.kind, site.note = use(cur)
			if site.kind == passedValue {
				site.to = destinationOf(f.pkg.TypesInfo(), cur).String()
			}
			if site.offset, err = safetoken.Offset(f.pgf.Tok, id.Pos()); err != nil {
				return nil, err
			}
			if !samePosition(f.pkg, fn, n) {
				if !isInterfaceMethod(fn) {
					continue // a corresponding method of another type
				}
				if site.via, err = w.nodeOf(ctx, f.pkg, fn); err != nil {
					return nil, err
				}
				if site.via == nil {
					continue
				}
			}
		} else if n.value {
			site.kind = variableUse
		} else {
			continue
		}
		caller, err := w.enclosing(f.pgf, cur)
		if err != nil {
			return nil, err
		}
		if caller != nil { // not in a type or constant declaration
			edges.add(caller, site)
		}
	}
	return edges.list, nil
}

func isInterfaceMethod(fn *types.Func) bool {
	recv := fn.Signature().Recv()
	return recv != nil && types.IsInterface(recv.Type())
}

func samePosition(pkg *cache.Package, fn *types.Func, n *callNode) bool {
	if !fn.Pos().IsValid() {
		return false
	}
	posn := safetoken.StartPosition(pkg.FileSet(), fn.Pos())
	return posn.Offset == n.key.offset && protocol.URIFromPath(posn.Filename) == n.key.uri
}

// nodeOf returns the node of a function that is used in pkg. It returns nil
// for functions without a declaration in Go source, such as error.Error.
func (w *callWalker) nodeOf(ctx context.Context, pkg *cache.Package, fn *types.Func) (*callNode, error) {
	if !fn.Pos().IsValid() {
		return nil, nil
	}
	posn := safetoken.StartPosition(pkg.FileSet(), fn.Pos())
	if n, ok := w.nodes[callKey{protocol.URIFromPath(posn.Filename), posn.Offset}]; ok {
		return n, nil
	}
	loc, err := golang.ObjectLocation(ctx, pkg.FileSet(), w.snapshot, fn)
	if err != nil {
		return nil, err
	}
	return w.nodeAt(ctx, loc)
}

// enclosing returns the named function or the package variable that contains
// cur. Function literals belong to the declaration around them.
func (w *callWalker) enclosing(pgf *parsego.File, cur inspector.Cursor) (*callNode, error) {
	decl, ok := enclosingDeclaration(cur)
	if !ok {
		return nil, nil
	}
	return w.declared(pgf, decl)
}

// implementations returns the methods that implement an interface method, or
// the interface methods that a concrete method implements. The second result
// counts all of them.
func (w *callWalker) implementations(ctx context.Context, n *callNode) ([]*callNode, int, error) {
	if nodes, ok := w.impls[n.key]; ok {
		return nodes, w.implCount[n.key], nil
	}
	fh, err := w.snapshot.ReadFile(ctx, n.loc.URI)
	if err != nil {
		return nil, 0, err
	}
	locs, err := golang.Implementation(ctx, w.snapshot, fh, n.loc.Range)
	if err != nil {
		if ctx.Err() != nil {
			return nil, 0, ctx.Err()
		}
		locs = nil // no method set, for example in a package with errors
	}
	locs = slices.DeleteFunc(locs, func(loc protocol.Location) bool { return isTestFile(loc.URI) && !w.tests })
	slices.SortStableFunc(locs, func(a, b protocol.Location) int {
		switch {
		case w.files[a.URI] && !w.files[b.URI]:
			return -1
		case !w.files[a.URI] && w.files[b.URI]:
			return 1
		}
		return 0
	})
	var nodes []*callNode
	count := 0
	for _, loc := range locs {
		if len(nodes) == callsMaxSiblings {
			count++
			continue
		}
		impl, err := w.nodeAt(ctx, loc)
		if err != nil {
			return nil, 0, err
		}
		// The query also returns interfaces that extend an interface.
		if impl == nil || impl.iface == n.iface {
			continue
		}
		count++
		nodes = append(nodes, impl)
	}
	w.impls[n.key], w.implCount[n.key] = nodes, count
	return nodes, count, nil
}

// callees returns the functions that a function calls or passes on, in source
// order. For an interface method these are its implementations.
func (w *callWalker) callees(ctx context.Context, n *callNode) (calls, error) {
	var c calls
	if n.iface {
		impls, count, err := w.implementations(ctx, n)
		if err != nil {
			return c, err
		}
		for _, impl := range impls {
			site := callSite{uri: impl.loc.URI, line: impl.loc.Range.Start.Line}
			site.kind = implementation
			c.edges = append(c.edges, callEdge{impl, []callSite{site}})
		}
		if count == 0 {
			c.note = "no implementation in the loaded packages"
		} else if more := count - len(impls); more > 0 {
			c.note = fmt.Sprintf("cut, %d more implementations", more)
		}
		return c, nil
	}
	if n.dynamic != nil {
		return w.targets(ctx, n.dynamic)
	}
	if !w.files[n.loc.URI] {
		c.note = "outside the workspace"
		return c, nil
	}
	f, err := w.check(ctx, n.loc.URI)
	if err != nil {
		return c, err
	}
	start, end, err := f.pgf.RangePos(n.loc.Range)
	if err != nil {
		return c, err
	}
	decl, ok := f.pgf.Cursor().FindByPos(start, end)
	if !ok {
		return c, nil
	}
	if !n.literal {
		if decl.ParentEdgeKind() != edge.FuncDecl_Name {
			return c, nil
		}
		decl = decl.Parent()
		if decl.Node().(*ast.FuncDecl).Body == nil {
			c.note = "implemented outside Go"
			return c, nil
		}
	}
	info := f.pkg.TypesInfo()
	var edges edgeList
	outside := make(map[string]bool)
	for cur := range decl.Preorder((*ast.CallExpr)(nil), (*ast.Ident)(nil)) {
		line := func() (callSite, error) {
			rng, err := f.pgf.NodeRange(cur.Node())
			return callSite{uri: f.pgf.URI, line: rng.Start.Line}, err
		}
		switch node := cur.Node().(type) {
		case *ast.CallExpr:
			fun := ast.Unparen(node.Fun)
			if _, ok := fun.(*ast.FuncLit); ok || info.Types[fun].IsType() {
				continue
			}
			switch typeutil.Callee(info, node).(type) {
			case *types.Func, *types.Builtin:
				continue
			}
			if t := info.TypeOf(fun); t == nil || !isFuncType(t) {
				continue
			}
			site, err := line()
			if err != nil {
				return c, err
			}
			site.kind, site.note = dynamicCall, startedBy(cur)
			text := types.ExprString(fun)
			if len(text) > 60 {
				text = text[:57] + "..."
			}
			value := &functionValue{site: valueSite{f, cur.ChildAt(edge.CallExpr_Fun, -1)}, in: n.name}
			edges.add(&callNode{key: callKey{uri: protocol.DocumentURI(text + " in " + string(f.pgf.URI)), offset: n.key.offset}, name: text, dynamic: value}, site)
		case *ast.Ident:
			fn, ok := info.Uses[node].(*types.Func)
			if !ok {
				continue
			}
			fn = fn.Origin()
			if fn.Pkg() == nil || !w.workspace[metadata.PackagePath(fn.Pkg().Path())] {
				outside[functionName(fn)] = true
				continue
			}
			callee, err := w.nodeOf(ctx, f.pkg, fn)
			if err != nil {
				return c, err
			}
			if callee == nil {
				continue
			}
			site, err := line()
			if err != nil {
				return c, err
			}
			site.kind, site.note = use(cur)
			if site.kind == passedValue {
				site.to = destinationOf(info, cur).String()
			}
			edges.add(callee, site)
		}
	}
	c.edges = edges.list
	c.outside = slices.Sorted(maps.Keys(outside))
	return c, nil
}

func isFuncType(t types.Type) bool {
	_, ok := t.Underlying().(*types.Signature)
	return ok
}

// functionName names a function that has no node.
func functionName(fn *types.Func) string {
	name := fn.Name()
	if recv := fn.Signature().Recv(); recv != nil {
		t := types.Unalias(recv.Type())
		pointer := ""
		if p, ok := t.(*types.Pointer); ok {
			t, pointer = types.Unalias(p.Elem()), "*"
		}
		typeName := "interface"
		if named, ok := t.(*types.Named); ok {
			typeName = named.Obj().Name()
			if pkg := named.Obj().Pkg(); pkg != nil {
				typeName = pkg.Name() + "." + typeName
			}
		}
		if pointer != "" {
			typeName = "(*" + typeName + ")"
		}
		return typeName + "." + name
	}
	if fn.Pkg() != nil {
		return fn.Pkg().Name() + "." + name
	}
	return name
}

// An edgeList has one edge for each function.
type edgeList struct {
	list  []callEdge
	index map[callKey]int
}

func (l *edgeList) add(n *callNode, site callSite) {
	if i, ok := l.index[n.key]; ok {
		l.list[i].sites = append(l.list[i].sites, site)
		return
	}
	if l.index == nil {
		l.index = make(map[callKey]int)
	}
	l.index[n.key] = len(l.list)
	l.list = append(l.list, callEdge{n, []callSite{site}})
}

// A siteGroup holds calls of the same manner.
type siteGroup struct {
	callManner
	sites []callSite
}

func groupSites(sites []callSite) []siteGroup {
	var groups []siteGroup
	for _, s := range sites {
		i := slices.IndexFunc(groups, func(g siteGroup) bool { return g.callManner == s.callManner })
		if i < 0 {
			i = len(groups)
			groups = append(groups, siteGroup{callManner: s.callManner})
		}
		groups[i].sites = append(groups[i].sites, s)
	}
	return groups
}

// positions prints the sites of a group, each file only once.
func (w *callWalker) positions(g siteGroup) string {
	const most = 8
	var b strings.Builder
	for i, s := range g.sites {
		switch {
		case i == most:
			fmt.Fprintf(&b, " and %d more", len(g.sites)-most)
			return b.String()
		case i > 0 && s.uri == g.sites[i-1].uri:
			fmt.Fprintf(&b, ",%d", s.line+1)
			continue
		case i > 0:
			b.WriteString(", ")
		}
		b.WriteString(w.position(s.uri, s.line))
	}
	return b.String()
}

// marks describes everything about a call except a plain, direct one.
func (w *callWalker) marks(m callManner, callee *callNode) []string {
	var marks []string
	switch m.kind {
	case passedValue:
		if m.to != "" {
			marks = append(marks, "passed to "+m.to)
		} else {
			marks = append(marks, "passed as a value")
		}
	case variableUse:
		marks = append(marks, "uses the variable")
	case dynamicCall:
		if !slices.Contains(w.usedValue, callee) {
			w.usedValue = append(w.usedValue, callee)
		}
		marks = append(marks, "function value")
	case implementation:
		marks = append(marks, "implementation")
	case possibleValue:
		marks = append(marks, "possible function")
	}
	if m.via != nil {
		w.usedIface[m.via.key] = m.via
		marks = append(marks, "through interface "+m.via.name)
	} else if callee.iface && m.kind != implementation {
		w.usedIface[callee.key] = callee
		marks = append(marks, "interface call")
	}
	if m.note != "" {
		marks = append(marks, m.note)
	}
	return marks
}

func bracket(marks []string) string {
	if len(marks) == 0 {
		return ""
	}
	return " [" + strings.Join(marks, "; ") + "]"
}

// A treeNode is one line of the answer.
type treeNode struct {
	edge     callEdge
	parent   *treeNode
	children []*treeNode
	marks    []string
	cut      int // children that are not listed
	outside  []string
	depth    int
}

// tree prints the callers or callees of a function to the given depth.
func (w *callWalker) tree(ctx context.Context, n *callNode, down bool, depth int) (string, error) {
	expand, title, others := w.callers, "Callers", "callers"
	if down {
		expand, title, others = w.callees, "Callees", "callees"
	}
	root := &treeNode{edge: callEdge{node: n}}
	queue := []*treeNode{root}
	expanded := make(map[callKey]bool)
	size, stopped := 0, ""
	// waiting counts the functions that a limit leaves unexpanded.
	waiting := func() int {
		count := 1
		for _, t := range queue {
			if t.depth < depth {
				count++
			}
		}
		return count
	}
	// Expand level by level, so that a limit cuts the far end of the tree.
	for len(queue) > 0 {
		t := queue[0]
		queue = queue[1:]
		node := t.edge.node
		recursive := false
		for p := t.parent; p != nil; p = p.parent {
			recursive = recursive || p.edge.node.key == node.key
		}
		if recursive {
			t.marks = append(t.marks, "recursive")
			continue
		}
		if t.depth >= depth || !down && node.entry {
			continue
		}
		if expanded[node.key] {
			t.marks = append(t.marks, "repeated, see its other entry")
			continue
		}
		if size >= callsMaxTree {
			stopped = fmt.Sprintf("Cut after %d functions, %d more were not expanded.", size, waiting())
			break
		}
		c, err := expand(ctx, node)
		if err != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				stopped = fmt.Sprintf("Cut after %v, %d more functions were not expanded.", callsTimeout, waiting())
				break
			}
			return "", err
		}
		expanded[node.key] = true
		if c.note != "" {
			t.marks = append(t.marks, c.note)
		} else if len(c.edges) == 0 && !down {
			t.marks = append(t.marks, "no callers")
		}
		t.outside = c.outside
		for _, e := range c.edges {
			if len(t.children) == callsMaxSiblings || size >= callsMaxTree {
				t.cut = len(c.edges) - len(t.children)
				break
			}
			child := &treeNode{edge: e, parent: t, depth: t.depth + 1}
			t.children = append(t.children, child)
			queue = append(queue, child)
			size++
		}
	}

	var b strings.Builder
	fmt.Fprintf(&b, "%s of %s, declared at %s, depth %d.\n", title, n.name, w.position(n.loc.URI, n.loc.Range.Start.Line), depth)
	w.legend(&b)
	b.WriteString("\n")
	var write func(t *treeNode)
	write = func(t *treeNode) {
		indent := strings.Repeat("  ", t.depth)
		for _, child := range t.children {
			quote := ""
			if !down && size <= callsMaxQuoted && ctx.Err() == nil {
				if source := w.source(ctx, child.edge.sites[0]); source != "" {
					quote = ": " + source
				}
			}
			fmt.Fprintf(&b, "%s- %s%s%s\n", indent, child.edge.node.name, w.suffix(child, down), quote)
			write(child)
		}
		if t.cut > 0 {
			fmt.Fprintf(&b, "%s- cut, %d more %s\n", indent, t.cut, others)
		}
		if len(t.outside) > 0 {
			fmt.Fprintf(&b, "%s- outside the workspace: %s\n", indent, joinSome(t.outside, 25))
		}
	}
	if n.entry && !down {
		fmt.Fprintf(&b, "%s is called by the runtime.\n", n.name)
	} else if len(root.marks) > 0 {
		fmt.Fprintf(&b, "%s: %s\n", n.name, strings.Join(root.marks, ", "))
	} else if len(root.children) == 0 && len(root.outside) == 0 {
		fmt.Fprintf(&b, "No %s.\n", others)
	}
	write(root)
	// The tree already has the functions behind these values.
	w.usedValue = slices.DeleteFunc(w.usedValue, func(n *callNode) bool { return expanded[n.key] })
	if stopped != "" {
		fmt.Fprintf(&b, "\n%s Ask for a function above to continue from there.\n", stopped)
	}
	if err := w.footnotes(ctx, &b); err != nil {
		return "", err
	}
	return b.String(), nil
}

func (w *callWalker) legend(b *strings.Builder) {
	fmt.Fprintf(b, "Positions are those of the calls, relative to %s\n", filepath.ToSlash(w.root))
}

func joinSome(names []string, most int) string {
	if len(names) <= most {
		return strings.Join(names, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(names[:most], ", "), len(names)-most)
}

// suffix prints the calls and the marks of one line of a tree.
func (w *callWalker) suffix(t *treeNode, down bool) string {
	n, callee := t.edge.node, t.parent.edge.node
	if down {
		callee = n
	}
	var calls []string
	for _, g := range groupSites(t.edge.sites) {
		calls = append(calls, w.positions(g)+bracket(w.marks(g.callManner, callee)))
	}
	text := " " + strings.Join(calls, ", ")
	marks := t.marks
	if n.value {
		marks = append([]string{"package variable"}, marks...)
	} else if n.entry && n.name != "assembly" {
		marks = append([]string{"called by the runtime"}, marks...)
	}
	return text + bracket(marks)
}

// footnotes lists the implementations behind the interface calls of an answer.
func (w *callWalker) footnotes(ctx context.Context, b *strings.Builder) error {
	ifaces := slices.SortedFunc(maps.Values(w.usedIface), func(x, y *callNode) int { return cmp.Compare(x.name, y.name) })
	if len(ifaces) > 0 {
		b.WriteString("\nA call through an interface can run any implementation:\n")
	}
	for _, n := range ifaces {
		impls, count, err := w.implementations(ctx, n)
		if err != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				b.WriteString("- cut, no time left to list the implementations\n")
				return nil
			}
			return err
		}
		names := make([]string, 0, callsMaxImpls)
		for _, impl := range impls[:min(len(impls), callsMaxImpls)] {
			name := impl.name
			if w.files[impl.loc.URI] {
				name += " " + w.position(impl.loc.URI, impl.loc.Range.Start.Line)
			}
			names = append(names, name)
		}
		text := strings.Join(names, ", ")
		if more := count - len(names); more > 0 {
			text += fmt.Sprintf(" and %d more", more)
		}
		fmt.Fprintf(b, "- %s: %s\n", n.name, cmp.Or(text, "none in the loaded packages"))
	}
	if err := w.valueNotes(ctx, b); err != nil {
		return err
	}
	if w.skippedTests > 0 {
		fmt.Fprintf(b, "\nReferences in test files left out: %d. Set include_tests to follow them.\n", w.skippedTests)
	}
	return nil
}

// valueNotes lists the functions behind the function values of an answer.
func (w *callWalker) valueNotes(ctx context.Context, b *strings.Builder) error {
	if len(w.usedValue) == 0 {
		return nil
	}
	b.WriteString("\nA function value can be any function that the program passes for it:\n")
	for i, n := range w.usedValue {
		if i == callsMaxValues {
			fmt.Fprintf(b, "- cut, %d more function values\n", len(w.usedValue)-i)
			break
		}
		c, err := w.targets(ctx, n.dynamic)
		if err != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				b.WriteString("- cut, no time left to look for them\n")
				return nil
			}
			return err
		}
		var names []string
		for _, e := range c.edges[:min(len(c.edges), callsMaxImpls)] {
			names = append(names, e.node.name+" "+w.position(e.sites[0].uri, e.sites[0].line))
		}
		text := strings.Join(names, ", ")
		if more := len(c.edges) - len(names); more > 0 {
			text += fmt.Sprintf(" and %d more", more)
		}
		if c.note != "" {
			text += bracket([]string{c.note})
		}
		fmt.Fprintf(b, "- %s in %s: %s\n", n.name, n.dynamic.in, strings.TrimSpace(text))
	}
	return nil
}

// A pathFilter names functions, types or packages.
type pathFilter struct {
	names   []string
	matched []bool
	known   map[callKey]uint8
}

func newPathFilter(names []string) *pathFilter {
	f := &pathFilter{matched: make([]bool, len(names)), known: make(map[callKey]uint8)}
	for _, name := range names {
		f.names = append(f.names, strings.Trim(plainReceiver(strings.TrimSpace(name)), "./"))
	}
	return f
}

// all has one bit for each name.
func (f *pathFilter) all() uint8 { return 1<<len(f.names) - 1 }

// unmatched returns the names that match no function of the search.
func (f *pathFilter) unmatched() (names []string) {
	for i, matched := range f.matched {
		if !matched {
			names = append(names, f.names[i])
		}
	}
	return names
}

// match returns a bit for each name of a filter that n, its type or its
// package has. A name with a slash includes the path of the package.
func (w *callWalker) match(ctx context.Context, f *pathFilter, n *callNode) uint8 {
	if len(f.names) == 0 {
		return 0
	}
	if bits, ok := f.known[n.key]; ok {
		return bits
	}
	name := plainReceiver(n.name)
	full := name
	if mp, err := w.snapshot.NarrowestMetadataForFile(ctx, n.loc.URI); err == nil {
		if _, own, ok := strings.Cut(name, "."); ok {
			full = string(mp.PkgPath) + "." + own
		}
	}
	bits := f.matchName(name, full)
	f.known[n.key] = bits
	return bits
}

// matchName is match for a plain name, and the same with the package path.
func (f *pathFilter) matchName(name, full string) (bits uint8) {
	for i, want := range f.names {
		if want == "" {
			continue
		}
		if strings.Contains(want, "/") && strings.Contains("/"+full+".", "/"+want+".") || strings.Contains("."+name+".", "."+want+".") {
			bits |= 1 << i
			f.matched[i] = true
		}
	}
	return bits
}

// rivals returns the other types that implement the interface through which
// target is called. A path that begins with a method of such a type probably
// calls the method of that type and not target.
func (w *callWalker) rivals(ctx context.Context, target *callNode) (map[string]string, error) {
	rivals := make(map[string]string)
	if !target.method {
		return rivals, nil
	}
	own, _ := receiverOf(target)
	for _, e := range w.callersOf[target.key].edges {
		for _, s := range e.sites {
			if s.via == nil {
				continue
			}
			impls, _, err := w.implementations(ctx, s.via)
			if err != nil {
				return nil, err
			}
			for _, impl := range impls {
				if key, name := receiverOf(impl); key != own {
					rivals[key] = name
				}
			}
		}
	}
	return rivals, nil
}

// receiverOf returns a key and the name of the type of a method, or "".
func receiverOf(n *callNode) (key, name string) {
	if !n.method {
		return "", ""
	}
	name = plainReceiver(n.name)
	name = name[:strings.LastIndexByte(name, '.')]
	return n.loc.URI.DirPath() + " " + name, name
}

// A callCost orders the functions of a search. A call through an interface is
// less certain than a direct one, so functions that need fewer of them come
// first, then those with fewer steps.
type callCost struct{ interfaces, steps int }

func (c callCost) compare(o callCost) int {
	return cmp.Or(cmp.Compare(c.interfaces, o.interfaces), cmp.Compare(c.steps, o.steps))
}

type searchItem struct {
	node   *callNode
	passed uint8 // functions of the through filter on the way to the target
	cost   callCost
	seq    int // keeps the order stable
}

func (i searchItem) state() pathState { return pathState{i.node.key, i.passed} }

// A pathState tells apart the ways to a function that pass different functions
// of the through filter.
type pathState struct {
	key    callKey
	passed uint8
}

type searchQueue []searchItem

func (q searchQueue) Len() int { return len(q) }
func (q searchQueue) Less(i, j int) bool {
	return cmp.Or(q[i].cost.compare(q[j].cost), cmp.Compare(q[i].seq, q[j].seq)) < 0
}
func (q searchQueue) Swap(i, j int) { q[i], q[j] = q[j], q[i] }
func (q *searchQueue) Push(x any)   { *q = append(*q, x.(searchItem)) }
func (q *searchQueue) Pop() any {
	old := *q
	x := old[len(old)-1]
	*q = old[:len(old)-1]
	return x
}

// A callStep is one call of a path.
type callStep struct {
	from, to *callNode
	sites    []callSite // the most direct ones
}

// step returns the call of n by the function of e. Direct calls come first if
// the function also calls through an interface.
func step(n *callNode, e callEdge) (s callStep, direct bool) {
	sites := slices.DeleteFunc(slices.Clone(e.sites), func(s callSite) bool { return s.via != nil })
	if len(sites) == 0 {
		return callStep{e.node, n, e.sites}, false
	}
	return callStep{e.node, n, sites}, true
}

// route finds the cheapest path from one of starts to target among the callers
// that the search has seen. The cost of a call must not be negative.
func (w *callWalker) route(ctx context.Context, starts []*callNode, target *callNode, cost func(s callStep, direct bool) callCost) []callStep {
	type link struct {
		step callStep
		to   pathState
	}
	first := searchItem{node: target, passed: w.match(ctx, w.through, target)}
	best := map[pathState]callCost{first.state(): {}}
	next := make(map[pathState]link)
	done := make(map[pathState]bool)
	queue := searchQueue{first}
	seq := 0
	for queue.Len() > 0 {
		item := heap.Pop(&queue).(searchItem)
		n, state := item.node, item.state()
		if done[state] {
			continue
		}
		done[state] = true
		if slices.Contains(starts, n) {
			if item.passed != w.through.all() {
				continue
			}
			var path []callStep
			for state != first.state() {
				l := next[state]
				path = append(path, l.step)
				state = l.to
			}
			return path
		}
		for _, e := range w.callersOf[n.key].edges {
			if !w.allowed(ctx, starts, e.node) {
				continue
			}
			s, direct := step(n, e)
			c := cost(s, direct)
			c.interfaces += item.cost.interfaces
			c.steps += item.cost.steps
			to := searchItem{node: e.node, passed: item.passed | w.match(ctx, w.through, e.node), cost: c}
			if old, ok := best[to.state()]; done[to.state()] || ok && c.compare(old) >= 0 {
				continue
			}
			best[to.state()], next[to.state()] = c, link{s, state}
			seq++
			to.seq = seq
			heap.Push(&queue, to)
		}
	}
	return nil
}

// allowed reports whether a path may use a function. The avoid filter does not
// apply to the start.
func (w *callWalker) allowed(ctx context.Context, starts []*callNode, n *callNode) bool {
	return slices.Contains(starts, n) || w.match(ctx, w.avoid, n) == 0
}

// explore looks up the callers of target, their callers and so on. It goes on
// for a while after it finds one of starts, to learn about other paths.
func (w *callWalker) explore(ctx context.Context, starts []*callNode, target *callNode) (*exploration, error) {
	x := new(exploration)
	var extra time.Time
	first := searchItem{node: target, passed: w.match(ctx, w.through, target)}
	best := map[pathState]callCost{first.state(): {}}
	done := make(map[pathState]bool)
	seen := make(map[callKey]bool)
	queue := searchQueue{first}
	seq := 0
	for queue.Len() > 0 {
		item := heap.Pop(&queue).(searchItem)
		n := item.node
		if done[item.state()] {
			continue
		}
		done[item.state()] = true
		if slices.Contains(starts, n) {
			if !x.found && item.passed == w.through.all() {
				x.found = true
				extra = time.Now().Add(callsExtra)
			}
			continue
		}
		if x.searched >= callsMaxSearch || x.found && time.Now().After(extra) {
			x.waiting = queue.Len() + 1
			break
		}
		c, err := w.callers(ctx, n)
		if err != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				x.waiting = queue.Len() + 1
				x.late = true
				break
			}
			return nil, err
		}
		if !seen[n.key] {
			seen[n.key] = true
			x.searched++
			if len(c.edges) == 0 {
				end := n.name + " " + w.position(n.loc.URI, n.loc.Range.Start.Line)
				if c.note != "" {
					end += " [" + c.note + "]"
				}
				x.ends = append(x.ends, end)
			}
		}
		for _, e := range c.edges {
			if !w.allowed(ctx, starts, e.node) {
				continue
			}
			to := searchItem{node: e.node, passed: item.passed | w.match(ctx, w.through, e.node), cost: callCost{item.cost.interfaces, item.cost.steps + 1}}
			if _, direct := step(n, e); !direct {
				to.cost.interfaces++
			}
			if old, ok := best[to.state()]; done[to.state()] || ok && to.cost.compare(old) >= 0 {
				continue
			}
			best[to.state()] = to.cost
			seq++
			to.seq = seq
			heap.Push(&queue, to)
		}
	}
	return x, nil
}

type exploration struct {
	found    bool
	searched int      // functions whose callers are known
	waiting  int      // functions that a limit left out
	ends     []string // functions without callers
	late     bool     // no time left
}

// paths finds call paths from one of starts to target. It walks from the
// target to its callers, because a function has few callers and can have many
// callees.
func (w *callWalker) paths(ctx context.Context, starts []*callNode, target *callNode) (string, error) {
	if slices.Contains(starts, target) {
		return "", fmt.Errorf("from and symbol are the same function %s", target.name)
	}
	if w.match(ctx, w.avoid, target) != 0 {
		return "", fmt.Errorf("avoid excludes %s itself", target.name)
	}
	exploring := ctx
	if end, ok := ctx.Deadline(); ok {
		var stop context.CancelFunc
		exploring, stop = context.WithTimeout(ctx, max(callsExplain/2, time.Until(end)-callsExplain))
		defer stop()
	}
	x, err := w.explore(exploring, starts, target)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	from := starts[0].name
	filter := ""
	if len(w.through.names) > 0 {
		filter += " through " + strings.Join(w.through.names, " and ")
	}
	if len(w.avoid.names) > 0 {
		filter += " without " + strings.Join(w.avoid.names, " and ")
	}
	if !x.found {
		if x.waiting > 0 {
			fmt.Fprintf(&b, "No call path from %s to %s%s found so far. The search was cut after %d functions, %d more were waiting.\n", from, target.name, filter, x.searched, x.waiting)
			if x.late {
				b.WriteString("There was no more time. Repeat the call, which gets farther because the project is warm now.\n")
			}
			b.WriteString("Try a function between them, or ask for the callers of one of them.\n")
		} else {
			fmt.Fprintf(&b, "No call path from %s to %s%s. %d functions can reach it.\n", from, target.name, filter, x.searched-1)
		}
		if names := w.through.unmatched(); len(names) > 0 {
			fmt.Fprintf(&b, "No function that can reach it matches %s. A function that only hands on a callback is not a part of a path.\n", strings.Join(names, " or "))
		}
		w.legend(&b)
		if len(x.ends) > 0 {
			const most = 12
			b.WriteString("Functions without a caller where the search ended:\n")
			for _, end := range x.ends[:min(len(x.ends), most)] {
				fmt.Fprintf(&b, "- %s\n", end)
			}
			if more := len(x.ends) - most; more > 0 {
				fmt.Fprintf(&b, "- cut, %d more\n", more)
			}
		}
		if err := w.footnotes(ctx, &b); err != nil {
			return "", err
		}
		return b.String(), nil
	}

	rivals, err := w.rivals(ctx, target)
	if err != nil {
		return "", err
	}
	doubt := func(n *callNode) string {
		key, _ := receiverOf(n)
		return rivals[key]
	}
	// The first path is the most direct one. The others avoid the calls of
	// the paths before them, because paths that differ in one call say little
	// about the ways to reach the target.
	const (
		interfaceSteps = 4 // a call through an interface counts as so many steps
		reuseSteps     = 6 // and a call of an earlier path as so many more
		rivalSteps     = 6 // and a method of a type that has a method in place of target
	)
	type call struct{ from, to callKey }
	used := make(map[call]int)
	var paths [][]callStep
	for len(paths) < callsMaxPaths {
		path := w.route(ctx, starts, target, func(s callStep, direct bool) callCost {
			c := callCost{steps: 1}
			if doubt(s.from) != "" {
				c.steps += rivalSteps
			}
			if !direct {
				c.interfaces = 1
			}
			if len(paths) > 0 {
				c = callCost{steps: c.steps + interfaceSteps*c.interfaces + reuseSteps*used[call{s.from.key, s.to.key}]}
			}
			return c
		})
		isNew := false
		for _, s := range path {
			c := call{s.from.key, s.to.key}
			isNew = isNew || used[c] == 0
			used[c]++
		}
		if !isNew {
			break
		}
		paths = append(paths, path)
	}
	doubtful := func(path []callStep) (through, rival string) {
		for _, s := range path {
			if rival := doubt(s.from); rival != "" {
				return s.from.name, rival
			}
		}
		return "", ""
	}
	slices.SortStableFunc(paths, func(x, y []callStep) int {
		_, first := doubtful(x)
		_, second := doubtful(y)
		return cmp.Compare(btoi(first != ""), btoi(second != ""))
	})

	fmt.Fprintf(&b, "Call paths from %s to %s%s, declared at %s.\n", from, target.name, filter, w.position(target.loc.URI, target.loc.Range.Start.Line))
	w.legend(&b)
	b.WriteString("Below a call are its source line and the conditions around it.\n")
	explained := make(map[call]bool)
	for i, path := range paths {
		title := "Another path"
		if i == 0 {
			title = "Most direct path"
			if slices.ContainsFunc(paths, func(other []callStep) bool { return len(other) < len(path) }) {
				title = "Most likely path"
			}
		}
		n := path[0].from
		fmt.Fprintf(&b, "\n%s, %d steps:\n", title, len(path))
		if through, rival := doubtful(path); rival != "" {
			fmt.Fprintf(&b, "(Perhaps impossible: it goes through %s, but %s has its own %s.)\n", through, rival, target.name[strings.LastIndexByte(target.name, '.')+1:])
		}
		fmt.Fprintf(&b, "%s, declared at %s\n", n.name, w.position(n.loc.URI, n.loc.Range.Start.Line))
		for _, s := range path {
			fmt.Fprintf(&b, "  %s\n", w.action(s.sites, s.to))
			c := call{s.from.key, s.to.key}
			if explained[c] {
				continue // in an earlier path
			}
			explained[c] = true
			lines, err := w.explain(ctx, s.sites[0])
			if err != nil && ctx.Err() == nil {
				return "", err
			}
			for _, line := range lines {
				fmt.Fprintf(&b, "      %s\n", line)
			}
		}
	}
	b.WriteString("\nDirect calls are preferred to calls through interfaces.")
	if len(paths) == callsMaxPaths {
		b.WriteString(" More paths can exist: set through or avoid to see others.")
	}
	if names := w.avoid.unmatched(); len(names) > 0 {
		fmt.Fprintf(&b, " No function that can reach %s matches %s.", target.name, strings.Join(names, " or "))
	}
	if x.waiting > 0 {
		fmt.Fprintf(&b, " The search for other paths was cut after %d functions, %d more were waiting.", x.searched, x.waiting)
	}
	b.WriteString("\n")
	if err := w.footnotes(ctx, &b); err != nil {
		return "", err
	}
	return b.String(), nil
}

// at returns the identifier of a call.
func (w *callWalker) at(ctx context.Context, s callSite) (valueSite, bool, error) {
	if s.offset == 0 {
		return valueSite{}, false, nil
	}
	f, err := w.check(ctx, s.uri)
	if err != nil {
		return valueSite{}, false, err
	}
	pos, err := safetoken.Pos(f.pgf.Tok, s.offset)
	if err != nil {
		return valueSite{}, false, err
	}
	cur, ok := f.pgf.Cursor().FindByPos(pos, pos)
	return valueSite{f, cur}, ok, nil
}

// source returns the first line of a call, or "" if it is not known.
func (w *callWalker) source(ctx context.Context, s callSite) string {
	site, ok, err := w.at(ctx, s)
	if err != nil || !ok {
		return ""
	}
	return briefLine(string(site.f.pgf.Src), int(s.line))
}

// explain returns the source line of a call, its conditions, and the way of a
// function that is passed on.
func (w *callWalker) explain(ctx context.Context, s callSite) ([]string, error) {
	site, ok, err := w.at(ctx, s)
	if err != nil || !ok {
		return nil, err
	}
	lines := []string{briefLine(string(site.f.pgf.Src), int(s.line))}
	when, unless := conditions(site.f, site.cur)
	for _, c := range []struct {
		title string
		list  []string
	}{{"if", when}, {"not if", unless}} {
		if len(c.list) == 0 {
			continue
		}
		text := c.title + ": " + strings.Join(c.list[max(0, len(c.list)-callsMaxWhen):], "; ")
		if more := len(c.list) - callsMaxWhen; more > 0 {
			text += fmt.Sprintf(" (%d more farther away)", more)
		}
		lines = append(lines, text)
	}
	if s.kind == passedValue {
		way, err := w.follow(ctx, site)
		lines = append(lines, way...)
		if err != nil {
			return append(lines, "(no time left to follow the function to its call)"), err
		}
	}
	return lines, nil
}

// action describes one step of a path.
func (w *callWalker) action(sites []callSite, to *callNode) string {
	groups := groupSites(sites)
	first := groups[0]
	text := w.positions(first)
	switch first.kind {
	case passedValue:
		if first.to != "" {
			text += " passes " + to.name + " to " + first.to
		} else {
			text += " passes " + to.name + " as a value"
		}
	case variableUse:
		text += " uses the variable " + to.name
	default:
		text += " calls " + to.name
	}
	marks := w.marks(first.callManner, to)
	if first.kind != plainCall {
		marks = marks[1:] // said above
	}
	text += bracket(marks)
	for _, g := range groups[1:] {
		text += ", also " + w.positions(g) + bracket(w.marks(g.callManner, to))
	}
	return text
}
