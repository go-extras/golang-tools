// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package inspector

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
)

func TestLargePackageEventCapacity(t *testing.T) {
	// A sparse generated file can have a large extent with few nodes.
	// A gap in positions pushes the package above the 1 MiB event
	// threshold even though each file alone is below it.
	var files []*ast.File
	for range 2 {
		f, err := parser.ParseFile(token.NewFileSet(), "p.go", "// Package p.\npackage p\nvar a = []int{1, 2}", parser.ParseComments)
		if err != nil {
			t.Fatal(err)
		}
		f.Decls[0].(*ast.GenDecl).Specs[0].(*ast.ValueSpec).Values[0].(*ast.CompositeLit).Rbrace += 64 << 10
		files = append(files, f)
	}
	var want []ast.Node
	for _, file := range files {
		ast.Inspect(file, func(n ast.Node) bool {
			if n != nil {
				want = append(want, n)
			}
			return true
		})
	}
	events := traverse(files)
	if len(events) != 2*len(want) || cap(events) != len(events) {
		t.Fatalf("got %d events with capacity %d, want %d", len(events), cap(events), 2*len(want))
	}
	for i, ev := range events {
		if ev.index > int32(i) {
			if len(want) == 0 || ev.node != want[0] || events[ev.index].index != int32(i) {
				t.Fatalf("unexpected event or matching pop at %d", i)
			}
			want = want[1:]
		}
	}
	if len(want) != 0 {
		t.Errorf("missing %d push events", len(want))
	}
}
