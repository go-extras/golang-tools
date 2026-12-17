// Copyright 2023 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package cache

import (
	"go/token"
	"path/filepath"
	"testing"

	"golang.org/x/tools/gopls/internal/cache/parsego"
	"golang.org/x/tools/gopls/internal/protocol"
)

// A checks p, its position set is bound to B and then returns to A. The next
// edit in A can reuse that set and hit A's original parse of an unchanged file.
func TestRecheckAfterSharedPositionsReturnHome(t *testing.T) {
	skipIfNoParseCache(t)
	a := protocol.URIFromPath(t.TempDir())
	b := protocol.URIFromPath(t.TempDir())
	cache := newParseCache(0)
	defer cache.stop()
	uri := protocol.URIFromPath(filepath.Join(a.Path(), "stable.go"))
	stable := makeFakeFileHandle(uri, []byte("package p\nconst C = 42\n"))
	source := fileSetWithBase(reservedForParsing)
	files, err := cache.parseFiles(t.Context(), source, parsego.Full, false, stable)
	if err != nil {
		t.Fatal(err)
	}
	orig := files[0].Tok
	dep := source.AddFile("dependency.go", -1, 25)
	away := relocatePositions(source, a, b)
	back := relocatePositions(away, b, a)
	pos := token.Pos(orig.Base())
	twin := back.File(pos)
	if twin == nil || twin == orig || twin.Name() != orig.Name() {
		t.Fatal("expected a relocated file at the original position")
	}

	edited := protocol.URIFromPath(filepath.Join(a.Path(), "edited.go"))
	ph := sharedTestHandle(t, a, edited, "example.test/p", "p", []byte("package p\nconst D = C + 1\n"), nil)
	ph.mp.GoFiles = append(ph.mp.GoFiles, uri)
	ph.mp.CompiledGoFiles = ph.mp.GoFiles
	ph.localInputs.goFiles = append(ph.localInputs.goFiles, stable)
	ph.localInputs.compiledGoFiles = ph.localInputs.goFiles
	ph.key = localPackageKey(ph.localInputs)
	ph.shareable = false // force a new check, even on a repeated run
	ph.state = validImports
	ph.pkgData = &packageData{fset: back}
	pkg, err := newTypeCheckBatch(cache, false).getPackage(t.Context(), ph)
	if err != nil {
		t.Fatal(err)
	}
	if len(pkg.pkg.typeErrors) != 0 || pkg.Types().Scope().Lookup("D") == nil {
		t.Fatalf("recheck failed: %v", pkg.pkg.typeErrors)
	}
	got := pkg.FileSet()
	if got.File(pos) != orig || got.File(dep.Pos(2)) != dep {
		t.Fatal("recheck lost the cached syntax or an imported position")
	}
	if back.File(pos) != twin || source.File(pos) != orig || away.File(pos).Name() != filepath.Join(b.Path(), "stable.go") {
		t.Fatal("recheck changed an earlier snapshot")
	}
}
