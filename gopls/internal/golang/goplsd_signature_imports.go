// Copyright 2026 The goplsd Authors. All rights reserved.
// Use of this source code is governed by the goplsd repository MIT license.

package golang

import (
	"context"
	"os"

	"golang.org/x/tools/gopls/internal/cache"
	"golang.org/x/tools/gopls/internal/cache/parsego"
	goimports "golang.org/x/tools/imports"
	"golang.org/x/tools/internal/imports"
)

// signatureImports returns the import step for a declaring file whose
// signature was rewritten. Upstream calls golang.org/x/tools/imports.Process,
// which builds its own Go command runner from the process environment and
// working directory and runs go env before it looks at the file. A managed
// backend keeps the same fixer and formatter but takes package names from the
// type-checked package, so the step runs no Go command and resolves no new
// import. Removing or reordering parameters can only make imports unused.
func signatureImports(ctx context.Context, snapshot *cache.Snapshot, pkg *cache.Package, pgf *parsego.File) func([]byte) ([]byte, error) {
	if os.Getenv("GOPLSD_MCP_TOKEN_FILE") == "" {
		return func(src []byte) ([]byte, error) { return goimports.Process("output", src, nil) }
	}
	source := signatureImportSource{names: make(map[imports.ImportPath]imports.PackageName)}
	for path, id := range pkg.Metadata().DepsByImpPath {
		if id == "" {
			continue
		}
		if dependency := snapshot.Metadata(id); dependency != nil {
			source.names[string(path)] = string(dependency.Name)
		}
	}
	filename := pgf.URI.Path()
	goroot := snapshot.View().Folder().Env.GOROOT
	return func(src []byte) ([]byte, error) {
		fixes, err := imports.FixImports(ctx, filename, src, goroot, nil, source)
		if err != nil {
			return nil, err
		}
		// The options of the upstream call with nil options.
		return imports.ApplyFixes(fixes, filename, src, &imports.Options{Comments: true, TabIndent: true, TabWidth: 8}, 0)
	}
}

// signatureImportSource answers from the type-checked dependencies of the
// declaring package and offers no candidate for a missing reference.
type signatureImportSource struct {
	names map[imports.ImportPath]imports.PackageName
}

func (s signatureImportSource) LoadPackageNames(_ context.Context, _ string, paths []imports.ImportPath) (map[imports.ImportPath]imports.PackageName, error) {
	result := make(map[imports.ImportPath]imports.PackageName, len(paths))
	for _, path := range paths {
		if name, ok := s.names[path]; ok {
			result[path] = name
		}
	}
	return result, nil
}

func (signatureImportSource) ResolveReferences(context.Context, string, imports.References) ([]*imports.Result, error) {
	return nil, nil
}
