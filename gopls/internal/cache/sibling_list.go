// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package cache

import (
	"bytes"
	"context"
	"crypto/sha256"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/tools/go/packages"
	"golang.org/x/tools/gopls/internal/util/pathutil"
)

type listInventory struct {
	external [32]byte
	files    map[string][32]byte
}

// SetModuleVerifier installs the verifier used by the embedding broker.
// See goplsdengine.Engine.SetModuleVerifier.
func (c *Cache) SetModuleVerifier(verify func(context.Context, string, string, string) ([32]byte, [32]byte, [32]byte, map[string][32]byte, bool), read func(context.Context, string, string) ([]byte, bool)) {
	if verify == nil {
		c.SetSourceVerifier(nil)
		return
	}
	c.initialLists.read = read
	c.initialLists.verify = func(ctx context.Context, root, sdk, mod string) ([32]byte, [32]byte, listInventory, bool) {
		inputs, fence, external, files, ok := verify(ctx, root, sdk, mod)
		return inputs, fence, listInventory{external, files}, ok
	}
}

// Two disjoint module directories must agree on every driver input
// outside the checkout. In particular neither can overlap the SDK or
// module cache, and the query must name an ordinary physical directory.
func (k listKey) ordinaryModule() bool {
	name := filepath.Base(k.root)
	if name == "vendor" || name == "testdata" || name == "internal" ||
		strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") ||
		strings.Contains(k.root, "...") || strings.ContainsAny(k.root, "@:=\n\r") {
		return false
	}
	for _, external := range []string{k.sdk, k.modcache} {
		if external == "" || pathutil.InDir(k.root, external) || pathutil.InDir(external, k.root) {
			return false
		}
	}
	return filepath.IsAbs(k.root) && filepath.Clean(k.root) == k.root
}

func (l *initialLists) fromSibling(ctx context.Context, v *View, key listKey, inventory listInventory) []*packages.Package {
	if len(inventory.files) == 0 || !key.ordinaryModule() {
		return nil
	}
	l.mu.Lock()
	var candidates []initialList
	if !v.listClosed {
		for root, entry := range l.byRoot {
			if root == key.root || filepath.Dir(root) != filepath.Dir(key.root) || entry.owner == v ||
				entry.inventory.external != inventory.external || len(entry.inventory.files) != len(inventory.files) {
				continue
			}
			if !entry.key.ordinaryModule() {
				continue
			}
			other := entry.key
			other.root, other.inputs = key.root, key.inputs
			if other == key {
				candidates = append(candidates, entry)
			}
		}
	}
	l.mu.Unlock()
	for _, other := range candidates {
		if l.sameModuleInventory(ctx, other.key.root, key.root, other.inventory.files, inventory.files) {
			return relocateList(other.packages, other.key.root, key.root)
		}
	}
	return nil
}

// The contents of the checkout normally agree byte for byte. Bound
// exceptions to a few changed Go files. Re-read and authenticate both
// versions before comparing the inputs to the source driver. This never
// supplies syntax, exports or type information to another snapshot.
func (l *initialLists) sameModuleInventory(ctx context.Context, from, to string, old, current map[string][32]byte) bool {
	if len(old) != len(current) || len(current) == 0 {
		return false
	}
	var changes []string
	for name, sum := range current {
		previous, ok := old[name]
		if !ok || ctx.Err() != nil {
			return false
		}
		if previous != sum {
			if l.read == nil || len(changes) >= 8 || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") || !filepath.IsLocal(name) {
				return false
			}
			changes = append(changes, name)
		}
	}
	for _, name := range changes {
		a := l.listHeader(ctx, from, name, old[name])
		if a == nil || !bytes.Equal(a, l.listHeader(ctx, to, name, current[name])) {
			return false
		}
	}
	return ctx.Err() == nil
}

// For a regular non-test file in the source driver the go command
// consumes the package clause, import block and build directives. It
// doesn't compile declarations. Keep the entire prefix through the last
// import and directive, including their offsets. Reject syntax errors,
// line directives, and anything that might switch the driver to cgo.
func (l *initialLists) listHeader(ctx context.Context, root, name string, want [32]byte) []byte {
	src, ok := l.read(ctx, root, name)
	if !ok || len(src) > 1<<20 || sha256.Sum256(src) != want || mayHaveLineDirective(src) {
		return nil
	}
	set := token.NewFileSet()
	file, err := parser.ParseFile(set, name, src, parser.SkipObjectResolution)
	if err != nil {
		return nil
	}
	// Include leading comments, any import comment on the package
	// clause and the trivia before the first declaration.
	limit := len(src)
	for _, d := range file.Decls {
		if decl, ok := d.(*ast.GenDecl); !ok || decl.Tok != token.IMPORT {
			limit = set.File(file.Pos()).Offset(d.Pos())
			break
		}
	}
	for _, imp := range file.Imports {
		if path, err := strconv.Unquote(imp.Path.Value); err != nil || path == "C" {
			return nil
		}
	}
	// Use raw bytes: positions in ast.Comment lose carriage returns.
	for _, prefix := range []string{"//go:", "// +build"} {
		if last := bytes.LastIndex(src, []byte(prefix)); last >= limit {
			left, _, _ := bytes.Cut(src[last:], []byte("\n"))
			limit = last + len(left)
		}
	}
	return src[:limit]
}

// relocateList leaves the donor untouched. Preserve cycles and shared
// dependencies, and rebase only paths located below the original root.
func relocateList(pkgs []*packages.Package, from, to string) []*packages.Package {
	path := func(name string) string { return relocateFileName(name, from, to) }
	paths := func(names []string) []string {
		if names == nil {
			return nil
		}
		out := make([]string, len(names))
		for i, name := range names {
			out[i] = path(name)
		}
		return out
	}
	var module func(*packages.Module) *packages.Module
	module = func(m *packages.Module) *packages.Module {
		if m == nil {
			return nil
		}
		clone := *m
		clone.Dir = path(m.Dir)
		clone.GoMod = path(m.GoMod)
		clone.Replace = module(m.Replace)
		return &clone
	}
	seen := make(map[*packages.Package]*packages.Package)
	var visit func(*packages.Package) *packages.Package
	visit = func(pkg *packages.Package) *packages.Package {
		if clone := seen[pkg]; clone != nil {
			return clone
		}
		p := *pkg
		seen[pkg] = &p
		p.Dir = path(pkg.Dir)
		p.GoFiles = paths(pkg.GoFiles)
		p.CompiledGoFiles = paths(pkg.CompiledGoFiles)
		p.OtherFiles = paths(pkg.OtherFiles)
		p.IgnoredFiles = paths(pkg.IgnoredFiles)
		p.EmbedFiles = paths(pkg.EmbedFiles)
		p.EmbedPatterns = paths(pkg.EmbedPatterns)
		p.Target = path(pkg.Target)
		p.ExportFile = path(pkg.ExportFile)
		p.Module = module(pkg.Module)
		p.Imports = make(map[string]*packages.Package, len(pkg.Imports))
		for name, dep := range pkg.Imports {
			p.Imports[name] = visit(dep)
		}
		return &p
	}
	result := make([]*packages.Package, len(pkgs))
	for i, pkg := range pkgs {
		result[i] = visit(pkg)
	}
	return result
}
