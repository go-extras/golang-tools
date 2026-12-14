// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package cache

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/scanner"
	"go/token"
	"go/types"
	"strings"
	"testing"

	"golang.org/x/tools/gopls/internal/cache/parsego"
)

func hintInputs(t testing.TB, srcs ...string) (*token.FileSet, []*parsego.File) {
	t.Helper()
	fset := token.NewFileSet()
	var files []*parsego.File
	for i, src := range srcs {
		f, err := parser.ParseFile(fset, fmt.Sprintf("p%d.go", i), src, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, &parsego.File{File: f, Src: []byte(src)})
	}
	return fset, files
}

func TestTypeInfoHints(t *testing.T) {
	// Equal-size files can require very different maps. Two files
	// together exceed the threshold for a package.
	const n = 10000
	literals := "package p; var _ = []int{" + strings.Repeat("123,", n) + "}"
	identifiers := "package p; const xyz = 1; var _ = []int{" + strings.Repeat("xyz,", n) + "}"
	_, files := hintInputs(t, literals, identifiers)
	if typed, uses := typeInfoHints(files[:1]); typed != 0 || uses != 0 {
		t.Errorf("small package got hints (%d, %d)", typed, uses)
	}
	if typed, uses := typeInfoHints(files); typed < n || typed > 2*n+20 || uses < n/2 || uses > n+20 {
		t.Errorf("dense package got hints (%d, %d)", typed, uses)
	}
	files[1].ParseErr = scanner.ErrorList{new(scanner.Error)}
	if typed, uses := typeInfoHints(files); typed != 0 || uses != 0 {
		t.Errorf("broken package got hints (%d, %d)", typed, uses)
	}

	_, sparse := hintInputs(t, "package p; const x = \""+strings.Repeat("x", 2*len(literals))+"\"")
	if typed, uses := typeInfoHints(sparse); typed > 5 || uses > 5 {
		t.Errorf("sparse package got hints (%d, %d)", typed, uses)
	}
}

// Include the counting pass in the cost of checking the same parsed package.
func BenchmarkTypeInfoHints(b *testing.B) {
	const entries = 32768
	fset, files := hintInputs(b, "package p; const x = 1; var a = []int{"+strings.Repeat("123, x,", entries)+"}")
	syntax := []*ast.File{files[0].File}
	for _, hints := range []bool{false, true} {
		b.Run(fmt.Sprintf("hints=%t", hints), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				var typed, uses int
				if hints {
					typed, uses = typeInfoHints(files)
				}
				info := &types.Info{
					Types: make(map[ast.Expr]types.TypeAndValue, typed),
					Uses:  make(map[*ast.Ident]types.Object, uses),
				}
				var cfg types.Config
				if _, err := cfg.Check("p", fset, syntax, info); err != nil {
					b.Fatal(err)
				}
				if len(info.Types) < 2*entries || len(info.Uses) < entries {
					b.Fatalf("incomplete maps (%d, %d)", len(info.Types), len(info.Uses))
				}
			}
		})
	}
}
