// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package cache

import (
	"context"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/tools/go/packages"
)

// SetWorkspaceVerifier installs the verifier for complete, self-contained
// vendored workspaces. See goplsdengine.Engine.SetWorkspaceVerifier.
func (c *Cache) SetWorkspaceVerifier(verify func(context.Context, string, string, string) ([32]byte, [32]byte, [32]byte, map[string][32]byte, bool), read func(context.Context, string, string) ([]byte, bool)) {
	c.initialLists.read = read
	c.initialLists.workspace = inventoryVerifier(verify)
}

type listVerifier func(context.Context, string, string, string) ([32]byte, [32]byte, listInventory, bool)

func inventoryVerifier(verify func(context.Context, string, string, string) ([32]byte, [32]byte, [32]byte, map[string][32]byte, bool)) listVerifier {
	if verify == nil {
		return nil
	}
	return func(ctx context.Context, root, sdk, mod string) ([32]byte, [32]byte, listInventory, bool) {
		inputs, fence, external, files, ok := verify(ctx, root, sdk, mod)
		return inputs, fence, listInventory{external, files}, ok
	}
}

func (l *initialLists) verifier(k listKey) listVerifier {
	if k.workspace {
		return l.workspace
	}
	return l.verify
}

// workspaceModules binds the exact module directories and module paths.
// The view may discover them in any order. Keep the Go query order,
// including the builtin package, and reject partial or duplicate scopes.
func workspaceModules(root string, query []string, scopes []loadScope) (string, bool) {
	if len(scopes) < 2 || len(scopes) > 257 || len(query) != len(scopes) ||
		scopes[len(scopes)-1] != packageLoadScope("builtin") || query[len(query)-1] != "builtin" {
		return "", false
	}
	byQuery := make(map[string]string, len(scopes)-1)
	for _, scope := range scopes[:len(scopes)-1] {
		m, ok := scope.(moduleLoadScope)
		if !ok || m.modulePath == "" || strings.ContainsAny(m.modulePath, "\x00\r\n") ||
			strings.IndexByte(m.dir, 0) >= 0 || filepath.Clean(m.dir) != m.dir {
			return "", false
		}
		name, err := filepath.Rel(root, m.dir)
		if err != nil || !filepath.IsLocal(name) || strings.Contains(name, "...") {
			return "", false
		}
		byQuery[filepath.Join(m.dir, "...")] = name + "\x00" + m.modulePath + "\x00"
	}
	if len(byQuery) != len(scopes)-1 || !slices.IsSorted(query) {
		return "", false
	}
	var key strings.Builder
	for _, path := range query[:len(query)-1] {
		entry, ok := byQuery[path]
		if !ok {
			return "", false
		}
		key.WriteString(entry)
		delete(byQuery, path)
	}
	return key.String(), true
}

// The common covers check also rejects driver errors and non-source
// dependencies, including those outside the set of top-level packages.
func (k listKey) clean(scopes []loadScope, pkgs []*packages.Package) bool {
	if !k.workspace {
		return cleanModuleSources(k.root, scopes, pkgs)
	}
	var main bool
	for _, p := range pkgs {
		if p.PkgPath == "" {
			return false
		}
		if m := p.Module; m != nil && m.Main && len(p.GoFiles) > 0 {
			main = true
		}
	}
	return main
}
