// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package mcp

import (
	"cmp"
	"context"
	"fmt"
	"go/ast"
	"go/token"
	"slices"
	"strings"
	"unicode"

	"golang.org/x/tools/gopls/internal/cache"
	"golang.org/x/tools/gopls/internal/cache/metadata"
	"golang.org/x/tools/gopls/internal/cache/parsego"
	"golang.org/x/tools/gopls/internal/cache/symbols"
	"golang.org/x/tools/gopls/internal/protocol"
)

// This file finds declarations by the names that agents write. An agent
// knows the name of a symbol, but often not its file.

const (
	lookupMaxShown   = 40 // declarations in a message
	lookupMaxSimilar = 5  // names in the answer for one that does not exist
	lookupMaxClosest = 3  // declarations shown for a name that does not exist
	lookupMinSimilar = 3  // bytes of a name, because a shorter one is a part of too many
)

// workspacePackages returns the packages of the workspace that have Go files,
// test variants last.
func workspacePackages(ctx context.Context, snapshot *cache.Snapshot) ([]*metadata.Package, error) {
	workspace, err := snapshot.WorkspaceMetadata(ctx)
	if err != nil {
		return nil, err
	}
	packages := slices.DeleteFunc(slices.Clone(workspace), func(mp *metadata.Package) bool { return len(mp.CompiledGoFiles) == 0 })
	slices.SortFunc(packages, func(a, b *metadata.Package) int {
		return cmp.Or(cmp.Compare(a.ForTest, b.ForTest), cmp.Compare(a.ID, b.ID))
	})
	return packages, nil
}

// A named is a declaration with its name, such as T.Method.
type named struct {
	pkg  *metadata.Package
	name string
	loc  protocol.Location
}

// A nameIndex finds the package-level declarations, fields and methods of the
// workspace.
type nameIndex struct {
	snapshot *cache.Snapshot
	packages []*metadata.Package
	symbols  []*symbols.Package // of packages
}

func newNameIndex(ctx context.Context, snapshot *cache.Snapshot, packages []*metadata.Package) (*nameIndex, error) {
	ids := make([]metadata.PackageID, len(packages))
	for i, mp := range packages {
		ids[i] = mp.ID
	}
	index, err := snapshot.Symbols(ctx, ids...)
	if err != nil {
		return nil, err
	}
	return &nameIndex{snapshot, packages, index}, nil
}

// declared returns the declarations of the i'th package that match.
func (x *nameIndex) declared(i int, match func(name string) bool) []named {
	var found []named
	for file, list := range x.symbols[i].Symbols {
		for _, sym := range list {
			if match(sym.Name) {
				found = append(found, named{x.packages[i], sym.Name, x.symbols[i].Files[file].Location(sym.Range)})
			}
		}
	}
	return found
}

// qualified returns the declarations of a symbol that starts with the name of
// its package, its path or the last elements of the path.
func (x *nameIndex) qualified(ctx context.Context, symbol string) ([]named, error) {
	var found []named
	for i, mp := range x.packages {
		name, ok := cutPackage(mp, symbol)
		if !ok {
			continue
		}
		own := x.declared(i, func(s string) bool { return s == name })
		if len(own) == 0 {
			var err error
			if own, err = x.promoted(ctx, i, name); err != nil {
				return nil, err
			}
		}
		found = append(found, own...)
	}
	return distinct(found), nil
}

// promoted returns the field or method that a type of the i'th package has
// from an embedded type.
func (x *nameIndex) promoted(ctx context.Context, i int, symbol string) ([]named, error) {
	mp := x.packages[i]
	typ, _, ok := strings.Cut(symbol, ".")
	if !ok || mp.ForTest != "" || len(x.declared(i, func(s string) bool { return s == typ })) == 0 {
		return nil, nil
	}
	loc, err := symbolLocation(ctx, x.snapshot, mp.CompiledGoFiles[0], symbol)
	if err != nil {
		return nil, ctx.Err()
	}
	return []named{{mp, symbol, loc}}, nil
}

// unqualified returns the declarations with a name in any package. A name
// without its type also stands for fields and methods.
func (x *nameIndex) unqualified(ctx context.Context, symbol string) ([]named, error) {
	var found []named
	for i := range x.packages {
		found = append(found, x.declared(i, func(s string) bool { return s == symbol || strings.HasSuffix(s, "."+symbol) })...)
	}
	if len(found) == 0 {
		for i := range x.packages {
			own, err := x.promoted(ctx, i, symbol)
			if err != nil {
				return nil, err
			}
			found = append(found, own...)
		}
	}
	return distinct(found), nil
}

// imported returns the declarations of a qualified symbol in the packages that
// the workspace imports from other modules and the standard library.
func (x *nameIndex) imported(ctx context.Context, symbol string) ([]named, error) {
	tried := make(map[metadata.PackageID]bool)
	for _, mp := range x.packages {
		tried[mp.ID] = true // of the workspace
	}
	var found []named
	for _, mp := range x.packages {
		for path, id := range mp.DepsByImpPath {
			if tried[id] {
				continue
			}
			tried[id] = true
			dep := x.snapshot.Metadata(id)
			if dep == nil {
				continue // missing
			}
			name, ok := cutPackage(dep, symbol)
			if !ok {
				continue
			}
			loc, err := x.throughImport(ctx, mp, path, dep, name)
			if err != nil {
				return nil, err
			}
			if loc == nil {
				continue
			}
			if symbol == string(dep.PkgPath)+"."+name {
				return []named{{dep, name, *loc}}, nil // errors.New, not github.com/pkg/errors.New
			}
			found = append(found, named{dep, name, *loc})
		}
	}
	slices.SortFunc(found, func(a, b named) int { return cmp.Compare(a.pkg.PkgPath, b.pkg.PkgPath) })
	return distinct(found), nil
}

// throughImport finds a symbol of an imported package from a file of mp that
// imports it. It returns nil if the package has no such symbol.
func (x *nameIndex) throughImport(ctx context.Context, mp *metadata.Package, path metadata.ImportPath, dep *metadata.Package, symbol string) (*protocol.Location, error) {
	for _, uri := range mp.CompiledGoFiles {
		imports, err := x.imports(ctx, uri)
		if err != nil {
			return nil, err
		}
		for _, spec := range imports {
			if metadata.UnquoteImportPath(spec) != path {
				continue
			}
			local := string(dep.Name)
			if spec.Name != nil {
				local = spec.Name.Name
			}
			if local == "_" || local == "." {
				continue
			}
			if loc, err := symbolLocation(ctx, x.snapshot, uri, local+"."+symbol); err == nil {
				return &loc, nil
			}
			return nil, ctx.Err()
		}
	}
	return nil, nil
}

// aliased returns the declarations of a symbol that is qualified with the name
// of an import, such as metav1.ObjectMeta.
func (x *nameIndex) aliased(ctx context.Context, symbol string) ([]named, error) {
	alias, name, ok := strings.Cut(symbol, ".")
	if !ok || !token.IsIdentifier(alias) || alias == "_" {
		return nil, nil
	}
	tried := make(map[metadata.PackageID]bool)
	var found []named
	for _, mp := range x.packages {
		for _, uri := range mp.CompiledGoFiles {
			imports, err := x.imports(ctx, uri)
			if err != nil {
				return nil, err
			}
			for _, spec := range imports {
				if spec.Name == nil || spec.Name.Name != alias {
					continue
				}
				id := mp.DepsByImpPath[metadata.UnquoteImportPath(spec)]
				dep := x.snapshot.Metadata(id)
				if dep == nil || tried[id] {
					continue
				}
				tried[id] = true
				if loc, err := symbolLocation(ctx, x.snapshot, uri, symbol); err == nil {
					found = append(found, named{dep, name, loc})
				} else if ctx.Err() != nil {
					return nil, ctx.Err()
				}
			}
		}
	}
	return distinct(found), nil
}

// imports returns the import declarations of a file, or none if it cannot be
// parsed.
func (x *nameIndex) imports(ctx context.Context, uri protocol.DocumentURI) ([]*ast.ImportSpec, error) {
	fh, err := x.snapshot.ReadFile(ctx, uri)
	if err != nil {
		return nil, err
	}
	pgf, err := x.snapshot.ParseGo(ctx, fh, parsego.Header)
	if err != nil {
		return nil, ctx.Err()
	}
	return pgf.File.Imports, nil
}

// distinct removes the declarations that a test variant repeats.
func distinct(found []named) []named {
	seen := make(map[protocol.Location]bool)
	return slices.DeleteFunc(found, func(n named) bool {
		again := seen[n.loc]
		seen[n.loc] = true
		return again
	})
}

// symbolInFile finds a symbol from the point of view of a file. It can also be
// qualified with the package of the file itself, as in main.main.
func symbolInFile(ctx context.Context, snapshot *cache.Snapshot, uri protocol.DocumentURI, symbol string) (protocol.Location, error) {
	loc, err := symbolLocation(ctx, snapshot, uri, symbol)
	if err == nil {
		return loc, nil
	}
	if mp, mpErr := snapshot.NarrowestMetadataForFile(ctx, uri); mpErr == nil {
		if name, ok := cutPackage(mp, symbol); ok {
			if own, ownErr := symbolLocation(ctx, snapshot, uri, name); ownErr == nil {
				return own, nil
			}
		}
	}
	return protocol.Location{}, err
}

// symbolsByName finds the declarations that a symbol can mean, in the
// workspace or in a package that it imports. A package-level declaration goes
// before fields and methods with the same name, which it returns as others.
func symbolsByName(ctx context.Context, snapshot *cache.Snapshot, symbol string) (found, others []named, err error) {
	packages, err := workspacePackages(ctx, snapshot)
	if err != nil {
		return nil, nil, err
	}
	index, err := newNameIndex(ctx, snapshot, packages)
	if err != nil {
		return nil, nil, err
	}
	if found, err = index.qualified(ctx, symbol); err != nil {
		return nil, nil, err
	}
	if len(found) == 0 {
		if found, err = index.unqualified(ctx, symbol); err != nil {
			return nil, nil, err
		}
		exact := func(n named) bool { return n.name == symbol }
		if i := slices.IndexFunc(found, exact); i >= 0 && !slices.ContainsFunc(found[i+1:], exact) {
			return []named{found[i]}, slices.Delete(slices.Clone(found), i, i+1), nil
		}
	}
	for _, find := range []func(context.Context, string) ([]named, error){index.imported, index.aliased} {
		if len(found) > 0 {
			break
		}
		if found, err = find(ctx, symbol); err != nil {
			return nil, nil, err
		}
	}
	if len(found) == 0 {
		return nil, nil, &noSymbolError{symbol: symbol, root: snapshot.Folder().Path(), similar: index.similar(symbol)}
	}
	return found, nil, nil
}

// only returns the declarations that match, or all of them if none does.
func only(found []named, match func(named) bool) []named {
	matching := slices.DeleteFunc(slices.Clone(found), func(n named) bool { return !match(n) })
	if len(matching) == 0 {
		return found
	}
	return matching
}

// similar returns the declarations whose name contains the last element of the
// symbol, without regard to case. The closest names are first, and those in
// test files last. If there are none, it returns those outside of tests that
// contain all words of the symbol, such as FileLink for LinkFile.
func (x *nameIndex) similar(symbol string) []named {
	words := nameWords(symbol[strings.LastIndexByte(symbol, '.')+1:])
	qualifier, want := "", strings.ToLower(symbol)
	if i := strings.LastIndexByte(want, '.'); i >= 0 {
		qualifier, want = want[:i], want[i+1:]
		qualifier = qualifier[strings.LastIndexAny(qualifier, "./")+1:]
	}
	if len(want) < lookupMinSimilar {
		return nil
	}
	last := func(name string) string { return strings.ToLower(name[strings.LastIndexByte(name, '.')+1:]) }
	inTest := func(n named) bool { return strings.HasSuffix(string(n.loc.URI), "_test.go") }
	var found []named
	for i := range x.packages {
		found = append(found, x.declared(i, func(s string) bool { return strings.Contains(last(s), want) })...)
	}
	if len(found) == 0 && len(words) > 1 {
		for i := range x.packages {
			found = append(found, x.declared(i, func(s string) bool {
				name := last(s)
				return !slices.ContainsFunc(words, func(word string) bool { return !strings.Contains(name, word) })
			})...)
		}
		found = slices.DeleteFunc(found, inTest)
	}
	found = distinct(found)

	distance := func(n named) int {
		d := 0
		if inTest(n) {
			d += 4
		}
		if last(n.name) != want {
			d += 2
		}
		if qualifier != "" && !slices.Contains(strings.Split(strings.ToLower(string(n.pkg.Name)+"."+n.name), "."), qualifier) {
			d++
		}
		return d
	}
	slices.SortFunc(found, func(a, b named) int {
		return cmp.Or(
			cmp.Compare(distance(a), distance(b)),
			cmp.Compare(len(last(a.name)), len(last(b.name))),
			cmp.Compare(a.name, b.name),
			protocol.CompareLocation(a.loc, b.loc),
		)
	})
	return found
}

// nameWords splits a name such as parseHTTPHeader into parse, http and header.
func nameWords(name string) []string {
	var words []string
	runes := []rune(name)
	start := 0
	add := func(end int) {
		if start < end {
			words = append(words, strings.ToLower(string(runes[start:end])))
		}
		start = end
	}
	for i, r := range runes {
		switch {
		case r == '_':
			add(i)
			start = i + 1
		case unicode.IsUpper(r) && i > 0 && (!unicode.IsUpper(runes[i-1]) || i+1 < len(runes) && unicode.IsLower(runes[i+1])):
			add(i)
		}
	}
	add(len(runes))
	return words
}

func ambiguousError(root, symbol string, found []named) error {
	return fmt.Errorf("%s is ambiguous. Qualify it with the package path and the type, or set file:%s", symbol, listNamed(root, found))
}

// A noSymbolError says that no package of the workspace declares a symbol.
type noSymbolError struct {
	symbol  string
	root    string
	similar []named              // the closest first
	home    metadata.PackagePath // of the file in the call, if it has one
}

func (e *noSymbolError) Error() string {
	text := fmt.Sprintf("no symbol %s in the workspace or in a package that it imports. ", e.symbol)
	if names := e.similarNames(); names != "" {
		return text + names
	}
	return text + "Write it as package.Name, package.Type.Method or package.Type.Field. go_search finds similar names"
}

// similarNames lists the closest names, or returns "" if there are none.
func (e *noSymbolError) similarNames() string {
	if len(e.similar) == 0 {
		return ""
	}
	text := "Similar names:" + listNamed(e.root, e.similar[:min(len(e.similar), lookupMaxSimilar)])
	if more := len(e.similar) - lookupMaxSimilar; more > 0 {
		text += fmt.Sprintf("\n- %d more, which go_search finds", more)
	}
	return text
}

// closest returns the few declarations that the symbol probably means. They
// have its name in another case, or it lacks their type. If there are none,
// they have exactly this name in other packages.
func (e *noSymbolError) closest() []named {
	var folded, elsewhere []named
	start := strings.LastIndexByte(e.symbol, '/') + 1
	qualifier, own, qualified := strings.Cut(e.symbol[start:], ".")
	for _, n := range e.similar {
		switch {
		case n.folds(e.symbol):
			folded = append(folded, n)
		case qualified && n.name == own && (start > 0 || !token.IsExported(qualifier)) && !isTestFile(n.loc.URI):
			elsewhere = append(elsewhere, n) // The qualifier is a package, not a type.
		}
	}
	for _, found := range [][]named{folded, elsewhere} {
		found = only(found, e.atHome)
		found = only(found, func(n named) bool { return !strings.Contains(n.name, ".") })
		if len(found) > lookupMaxClosest {
			return nil
		}
		if len(found) > 0 {
			return found
		}
	}
	return nil
}

// onlySimilar returns the similar name if there is only one outside of tests.
func (e *noSymbolError) onlySimilar() []named {
	found := slices.DeleteFunc(slices.Clone(e.similar), func(n named) bool { return isTestFile(n.loc.URI) })
	if !strings.Contains(e.symbol, ".") {
		found = only(found, e.atHome)
	}
	if len(found) != 1 {
		return nil
	}
	return found
}

func (e *noSymbolError) atHome(n named) bool { return n.pkg.PkgPath == e.home }

// instead introduces the declarations that an answer has in place of the
// symbol.
func (e *noSymbolError) instead(found []named) string {
	names := make([]string, len(found))
	for i, n := range found {
		names[i] = string(n.pkg.Name) + "." + n.name
	}
	matches := "match is "
	if len(names) > 1 {
		matches = "matches are "
	}
	return fmt.Sprintf("There is no symbol %s in the workspace or in a package that it imports. The closest %s%s:\n", e.symbol, matches, strings.Join(names, ", "))
}

// folds reports whether a symbol is the name in another case. The symbol can
// lack the type of a field or method.
func (n named) folds(symbol string) bool {
	if own, ok := cutPackage(n.pkg, symbol); ok {
		symbol = own
	}
	return strings.EqualFold(symbol, n.name) || !strings.Contains(symbol, ".") && strings.EqualFold(symbol, n.name[strings.LastIndexByte(n.name, '.')+1:])
}

func listNamed(root string, found []named) string {
	var b strings.Builder
	for _, n := range found[:min(len(found), lookupMaxShown)] {
		fmt.Fprintf(&b, "\n- %s.%s %s:%d", n.pkg.Name, n.name, shortPath(root, n.loc.URI), n.loc.Range.Start.Line+1)
	}
	if more := len(found) - lookupMaxShown; more > 0 {
		fmt.Fprintf(&b, "\n- cut, %d more", more)
	}
	return b.String()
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
