// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package astutil_test

import (
	"go/ast"
	"testing"

	"golang.org/x/tools/internal/astutil"
)

// gopls may resolve identifiers while a refactoring clones a declaration.
// Run with -race to detect even reads of the fields omitted by CloneNode.
func TestCloneNodeDuringObjectResolution(t *testing.T) {
	file := &ast.File{Name: ast.NewIdent("example")}
	done := make(chan struct{})
	go func() {
		defer close(done)
		file.Name.Obj = ast.NewObj(ast.Pkg, "example")
		file.Scope = ast.NewScope(nil)
		file.Unresolved = []*ast.Ident{ast.NewIdent("other")}
	}()
	cloned := astutil.CloneNode(file)
	<-done
	if cloned.Name == file.Name || cloned.Name.Name != file.Name.Name {
		t.Fatal("package identifier was not copied independently")
	}
	if cloned.Name.Obj != nil || cloned.Scope != nil || cloned.Unresolved != nil {
		t.Fatal("the clone retained object resolution state")
	}
}
