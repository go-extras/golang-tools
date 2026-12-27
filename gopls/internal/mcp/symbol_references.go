// Copyright 2025 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.
package mcp

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"regexp"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/tools/gopls/internal/cache"
	"golang.org/x/tools/gopls/internal/cache/metadata"
	"golang.org/x/tools/gopls/internal/cache/parsego"
	"golang.org/x/tools/gopls/internal/file"
	"golang.org/x/tools/gopls/internal/golang"
	"golang.org/x/tools/gopls/internal/protocol"
)

// symbolReferencesParams defines the parameters for the "go_symbol_references"
// tool.
type symbolReferencesParams struct {
	Symbol string `json:"symbol" jsonschema:"the symbol, such as Foo, T.Method, T.Field or lib.T.Method, or several of them, such as Foo|T.Method. Without file, qualify it with its package name or path, such as lib.Foo or example.com/lib.T.Method, unless the name is unique"`
	File   string `json:"file,omitempty" jsonschema:"the absolute path to a file that declares or uses the symbol. Omit it if you know only the name"`
}

// referencesMaxSame is the number of declarations with the same name that have
// their references in one answer.
const referencesMaxSame = 8

// symbolReferencesHandler is the handler for the "go_symbol_references" tool.
// It finds all references to the requested symbols and describes their
// locations. A symbol without an answer does not hide the others.
func (h *handler) symbolReferencesHandler(ctx context.Context, req *mcp.CallToolRequest, params symbolReferencesParams) (*mcp.CallToolResult, any, error) {
	countGoSymbolReferencesMCP.Inc()
	symbols := alternatives(params.Symbol)
	notLookedUp := ""
	if len(symbols) > briefMaxQueries {
		notLookedUp = fmt.Sprintf("Not looked up, because one call takes %d symbols: %s", briefMaxQueries, strings.Join(symbols[briefMaxQueries:], ", "))
		symbols = symbols[:briefMaxQueries]
	}
	list := referenceList{brief: wantsBrief(req), symbols: len(symbols)}
	if len(symbols) == 1 {
		if err := h.listReferences(ctx, &list, params.File, symbols[0], ""); err != nil {
			return nil, nil, err
		}
		return list.result(), nil, nil
	}
	var failed []error
	for _, symbol := range symbols {
		if err := h.listReferences(ctx, &list, params.File, symbol, symbol+": "); err != nil {
			if ctx.Err() != nil {
				return nil, nil, ctx.Err()
			}
			err = fmt.Errorf("%s: %w", symbol, err)
			failed = append(failed, err)
			list.texts = append(list.texts, err.Error()+"\n")
		}
	}
	if len(failed) == len(symbols) {
		if notLookedUp != "" {
			failed = append(failed, errors.New(notLookedUp))
		}
		return nil, nil, errors.Join(failed...)
	}
	if notLookedUp != "" {
		list.texts = append(list.texts, notLookedUp+"\n")
	}
	return list.result(), nil, nil
}

// A referenceList is an answer with the references of one or more symbols.
type referenceList struct {
	brief   bool
	symbols int    // They share the limits of a brief answer.
	root    string // the directory that the answer has named
	texts   []string
}

func (list *referenceList) result() *mcp.CallToolResult {
	if list.brief {
		return textResult(strings.Join(list.texts, ""))
	}
	result := new(mcp.CallToolResult)
	for _, text := range list.texts {
		result.Content = append(result.Content, &mcp.TextContent{Text: text})
	}
	return result
}

// listReferences adds the references of one symbol after a label. If a few
// declarations have the name, it adds the references of each one.
func (h *handler) listReferences(ctx context.Context, list *referenceList, path, symbol, label string) error {
	snapshot, release, meant, err := h.findSymbols(ctx, path, symbol, func(e *noSymbolError) []named {
		if found := e.closest(); len(found) == 1 {
			return found
		}
		return nil
	})
	if err != nil {
		return err
	}
	defer release()

	found, others := meant.found, meant.others
	label += meant.instead
	root := snapshot.Folder().Path()
	if len(found) > referencesMaxSame {
		return ambiguousError(root, symbol, found)
	}
	var texts []string
	if len(found) > 1 {
		texts = append(texts, fmt.Sprintf("%s%d declarations have the name %s:\n", label, len(found), symbol))
	}
	named := list.root
	listed := make(map[protocol.Location]bool)
	for _, decl := range found {
		declFH, err := snapshot.ReadFile(ctx, decl.loc.URI)
		if err != nil {
			return err
		}
		refs, err := golang.References(ctx, snapshot, declFH, decl.loc.Range, true)
		if err != nil {
			return err
		}
		// Methods that implement the same interface share its uses.
		all := len(refs)
		refs = slices.DeleteFunc(refs, func(ref protocol.Location) bool { return listed[ref] })
		for _, ref := range refs {
			listed[ref] = true
		}
		if len(found) > 1 {
			label = fmt.Sprintf("%s.%s %s:%d: ", decl.pkg.Name, decl.name, shortPath(root, decl.loc.URI), decl.loc.Range.Start.Line+1)
		}
		repeated := all - len(refs)
		if len(refs) == 0 && repeated > 0 {
			texts = append(texts, fmt.Sprintf("%sall %d references are in the list of a declaration above.\n", label, repeated))
			continue
		}
		if list.brief && len(refs) > 0 {
			texts = append(texts, label+briefReferences(ctx, snapshot, refs, list.symbols*len(found), root != named)+throughInterfaces(ctx, snapshot, decl.loc))
			named = root
		} else {
			text, err := formatReferences(ctx, snapshot, refs)
			if err != nil {
				return err
			}
			texts = append(texts, label+text)
		}
		if repeated > 0 {
			texts = append(texts, fmt.Sprintf("%d more of its references are in the list of a declaration above.\n", repeated))
		}
	}
	list.root = named
	list.texts = append(list.texts, texts...)
	if len(others) > 0 {
		list.texts = append(list.texts, "Other symbols have the same name. Their references are not listed:"+listNamed(root, others)+"\n")
	}
	return nil
}

// throughInterfaces says that the references of a method include its uses
// through interfaces. An agent that does not know it searches the text for them.
func throughInterfaces(ctx context.Context, snapshot *cache.Snapshot, loc protocol.Location) string {
	if cur, _, ok := referenceCursor(ctx, snapshot, loc); ok {
		switch _, kind := declarationName("", cur); kind {
		case methodDeclaration:
			return "Uses through interfaces of the workspace are included.\n"
		case interfaceMethodDeclaration:
			return "Uses of its implementations in the workspace are included.\n"
		}
	}
	return ""
}

// A meaning has the declarations that a symbol can mean, at least one.
type meaning struct {
	found   []named
	others  []named // fields and methods with the same name
	instead string  // says that found has other names, because none has this one
}

// findSymbols returns the declarations that a symbol can mean and the snapshot
// that has them. The path of a file can be empty. The symbol can also belong to
// a package that the file does not import. For a symbol that does not exist,
// guess selects declarations with a similar name.
func (h *handler) findSymbols(ctx context.Context, path, symbol string, guess func(*noSymbolError) []named) (_ *cache.Snapshot, release func(), _ meaning, err error) {
	symbol = plainReceiver(strings.TrimSpace(symbol))
	if path != "" {
		fh, snapshot, release, err := h.fileOf(ctx, path)
		if err != nil {
			return nil, nil, meaning{}, err
		}
		if snapshot.FileKind(fh) != file.Go {
			release()
			return nil, nil, meaning{}, fmt.Errorf("can't look up symbols in non-Go files")
		}
		loc, err := symbolInFile(ctx, snapshot, fh.URI(), symbol)
		if err == nil {
			return snapshot, release, meaning{found: []named{{name: symbol, loc: loc}}}, nil
		}
		var home metadata.PackagePath
		if mp, mpErr := snapshot.NarrowestMetadataForFile(ctx, fh.URI()); mpErr == nil {
			home = mp.PkgPath
		}
		found, others, byName := symbolsByName(ctx, snapshot, symbol)
		if len(found) > 1 {
			found = slices.DeleteFunc(found, func(n named) bool { return n.pkg.PkgPath != home })
		}
		if len(found) > 0 {
			return snapshot, release, meaning{found: found, others: others}, nil
		}
		// The first error says more about the file.
		if missing, ok := errors.AsType[*noSymbolError](byName); ok && len(missing.similar) > 0 {
			missing.home = home
			if found := guess(missing); len(found) > 0 {
				return snapshot, release, meaning{found: found, instead: missing.instead(found)}, nil
			}
			err = fmt.Errorf("%w. %s", err, missing.similarNames())
		}
		release()
		return nil, nil, meaning{}, err
	}

	err = fmt.Errorf("no active builds")
	var guessed func() (*cache.Snapshot, func(), meaning, error) // of the first view with a similar name
	for _, view := range h.session.Views() {
		snapshot, release, viewErr := view.Snapshot()
		if viewErr != nil {
			continue // snapshot is shutting down
		}
		defer func() {
			if release != nil {
				release()
			}
		}()
		take := func(m meaning) (*cache.Snapshot, func(), meaning, error) {
			taken := release
			release = nil
			return snapshot, taken, m, nil
		}
		found, others, viewErr := symbolsByName(ctx, snapshot, symbol)
		if viewErr == nil {
			return take(meaning{found: found, others: others})
		}
		missing, ok := errors.AsType[*noSymbolError](viewErr)
		if !ok {
			return nil, nil, meaning{}, viewErr
		}
		if first, ok := errors.AsType[*noSymbolError](err); !ok || len(first.similar) == 0 {
			err = viewErr // Another view can have no similar names.
		}
		if found := guess(missing); guessed == nil && len(found) > 0 {
			guessed = func() (*cache.Snapshot, func(), meaning, error) {
				return take(meaning{found: found, instead: missing.instead(found)})
			}
		}
	}
	if guessed != nil {
		return guessed()
	}
	return nil, nil, meaning{}, err
}

// symbolLocation returns the protocol.Location of the given symbol within the file uri, or an error if it cannot be located.
func symbolLocation(ctx context.Context, snapshot *cache.Snapshot, uri protocol.DocumentURI, symbol string) (protocol.Location, error) {
	// Parse and extract names before type checking, to fail fast in the case of
	// invalid inputs.
	e, err := parser.ParseExpr(plainReceiver(symbol))
	if err != nil {
		return protocol.Location{}, fmt.Errorf("\"symbol\" failed to parse: %v", err)
	}
	path, err := extractPath(e)
	if err != nil {
		return protocol.Location{}, err
	}

	pkg, pgf, err := golang.NarrowestPackageForFile(ctx, snapshot, uri)
	if err != nil {
		return protocol.Location{}, err
	}

	target, err := resolveSymbol(path, pkg, pgf)
	if err != nil {
		return protocol.Location{}, err
	}

	loc, err := golang.ObjectLocation(ctx, pkg.FileSet(), snapshot, target)
	if err != nil {
		return protocol.Location{}, fmt.Errorf("finding symbol location: %v", err)
	}
	return loc, nil
}

// extractPath extracts the 'path' of names from e, which must be of the form
// a, a.b, or a.b.c.
//
// If a nil error is returned, the resulting path is either length 1, 2, or 3.
func extractPath(e ast.Expr) ([]string, error) {
	switch e := e.(type) {
	case *ast.Ident:
		return []string{e.Name}, nil
	case *ast.SelectorExpr:
		switch x := e.X.(type) {
		case *ast.Ident:
			// Qualified identifier 'a.b', where a is a package or receiver.
			return []string{x.Name, e.Sel.Name}, nil
		case *ast.SelectorExpr:
			// Imported field or method a.b.c: a must be a package name.
			if x2, ok := x.X.(*ast.Ident); ok {
				return []string{x2.Name, x.Sel.Name, e.Sel.Name}, nil
			}
		}
	}
	return nil, fmt.Errorf("invalid qualified symbol: expected a.b or a.b.c")
}

// resolveSymbol resolves the types.Object for the given qualified path, which
// must be of length 1, 2, or 3:
//   - For length 1 paths, the symbol is a name in the file scope.
//   - For length 2 paths, the symbol is either field, method, or imported symbol.
//   - For length 3 paths, the symbol is a field or method on an important object.
func resolveSymbol(path []string, pkg *cache.Package, pgf *parsego.File) (types.Object, error) {
	fileScope, ok := pkg.TypesInfo().Scopes[pgf.File]
	if !ok {
		return nil, fmt.Errorf("internal error: no scope for file")
	}

	switch len(path) {
	case 1:
		_, target := fileScope.LookupParent(path[0], token.NoPos)
		if target == nil {
			return nil, fmt.Errorf("failed to resolve name %q", path[0])
		}
		return target, nil
	case 2:
		switch _, obj := fileScope.LookupParent(path[0], token.NoPos); obj := obj.(type) {
		case *types.PkgName:
			target := obj.Imported().Scope().Lookup(path[1])
			if target == nil {
				return nil, fmt.Errorf("failed to resolve member %q of %q", path[1], path[0])
			}
			return target, nil
		case nil:
			return nil, fmt.Errorf("failed to resolve name %q", path[0])
		default:
			target, _, _ := types.LookupFieldOrMethod(obj.Type(), true, pkg.Types(), path[1])
			if target == nil {
				return nil, fmt.Errorf("failed to resolve member %q of %q", path[1], path[0])
			}
			return target, nil
		}
	case 3:
		// Imported field or method a.b.c: a must be a package name.
		obj := fileScope.Lookup(path[0])
		p, ok := obj.(*types.PkgName)
		if !ok {
			return nil, fmt.Errorf("invalid qualified symbol: %q must be a package (got %T)", path[0], obj)
		}
		recv := p.Imported().Scope().Lookup(path[1])
		if recv == nil {
			return nil, fmt.Errorf("invalid qualified symbol: could not find %q in package %q", path[1], path[0])
		}
		target, _, _ := types.LookupFieldOrMethod(recv.Type(), true, pkg.Types(), path[2])
		if target == nil {
			return nil, fmt.Errorf("failed to resolve member %q of %q", path[2], path[1])
		}
		return target, nil
	}
	panic("unreachable")
}

var receiverPattern = regexp.MustCompile(`\(\*?([\pL\pN_./-]+)\)\.`)

// plainReceiver turns the method names that tools print, such as (*T).Method,
// into the form that they accept, T.Method.
func plainReceiver(symbol string) string {
	return receiverPattern.ReplaceAllString(symbol, "$1.")
}
