package cache

import (
	"crypto/rand"
	"fmt"
	"go/token"
	"go/types"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"golang.org/x/tools/gopls/internal/protocol"
)

// Sequential diagnostic requests commonly check different roots with
// overlapping imports. Only an unchanged snapshot can reuse those imports.
func TestSnapshotImports(t *testing.T) {
	skipIfNoParseCache(t)
	previous := sharing.enabled.Load()
	SetSharing(true)
	t.Cleanup(func() { SetSharing(previous) })
	root := protocol.URIFromPath(t.TempDir())
	id := PackageID("example.org/p" + rand.Text())
	uri := protocol.URIFromPath(filepath.Join(root.Path(), "dep.go"))
	dep := sharedTestHandle(t, root, uri, id, "dep", []byte("package dep\ntype Item int\n"), nil)
	s := &Snapshot{view: &View{viewDefinition: new(viewDefinition)}}
	first, release := s.acquireTypeChecking()
	first.addHandles(map[PackageID]*packageHandle{id: dep})
	pkg, err := first.getImportPackage(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	item := pkg.Scope().Lookup("Item")
	if item == nil || first.fset.Position(item.Pos()).Filename != uri.Path() {
		t.Fatal("missing dependency positions")
	}
	syntax := token.NewFileSet().AddFile("old.go", 2, 10)
	first.fset.AddExistingFiles(syntax)
	base := first.fset.Base()
	release()
	defer runtime.KeepAlive(first) // Ensure a hit even if the test triggers a GC.

	// A result-cache hit in between need not consult or replace the imports.
	_, release = s.acquireTypeChecking()
	release()
	second, release := s.acquireTypeChecking()
	extra := sharedTestHandle(t, root, protocol.URIFromPath(filepath.Join(root.Path(), "extra.go")), id+"/extra", "extra",
		fmt.Appendf(nil, "package extra\nimport %q\nvar T dep.Item\n", id), dep)
	second.addHandles(map[PackageID]*packageHandle{id: dep, extra.mp.ID: extra})
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			got, err := second.getImportPackage(t.Context(), id)
			if err != nil || got != pkg {
				t.Errorf("repeated import = %p, %v, want %p", got, err, pkg)
			}
		})
	}
	wg.Wait()
	child, err := second.getImportPackage(t.Context(), extra.mp.ID)
	if err != nil {
		t.Fatal(err)
	}
	if obj := child.Scope().Lookup("T"); obj == nil || !types.Identical(obj.Type(), item.Type()) {
		t.Fatal("mixed instances of the same named type")
	}
	release()
	if second.fset == first.fset || first.fset.Base() != base || second.fset.Base() <= base {
		t.Fatal("extending the import graph changed the completed file set")
	}
	if got := second.fset.Position(item.Pos()); got != first.fset.Position(item.Pos()) || second.fset.File(syntax.Pos(1)) != nil {
		t.Fatal("lost an import position or carried syntax across requests")
	}
	defer runtime.KeepAlive(second)

	// The next snapshot may use the very same ID and source path.
	next := &Snapshot{view: s.view}
	changed := sharedTestHandle(t, root, uri, id, "dep", []byte("package dep\ntype Item string\n"), nil)
	third, release := next.acquireTypeChecking()
	third.addHandles(map[PackageID]*packageHandle{id: changed})
	other, err := third.getImportPackage(t.Context(), id)
	release()
	if err != nil || other == pkg || other.Scope().Lookup("Item").Type().Underlying() != types.Typ[types.String] {
		t.Fatalf("new snapshot served an obsolete import: %v, %v", other, err)
	}
}

func TestSnapshotImportsRetryAfterFailure(t *testing.T) {
	previous := sharing.enabled.Load()
	SetSharing(true)
	t.Cleanup(func() { SetSharing(previous) })
	root := protocol.URIFromPath(t.TempDir())
	id := PackageID("example.org/p" + rand.Text())
	uri := protocol.URIFromPath(filepath.Join(root.Path(), "dep.go"))
	handle := sharedTestHandle(t, root, uri, id, "dep", []byte("package dep\ntype T int\n"), nil)
	s := &Snapshot{view: &View{viewDefinition: new(viewDefinition)}}
	run := func(ph *packageHandle) (*typeCheckBatch, *types.Package, error) {
		b, release := s.acquireTypeChecking()
		defer release()
		b.addHandles(map[PackageID]*packageHandle{ph.mp.ID: ph})
		pkg, err := b.getImportPackage(t.Context(), ph.mp.ID)
		return b, pkg, err
	}
	broken := sharedTestHandle(t, root, uri, id, "dep", []byte("package dep\ntype T int\n"), nil)
	files := broken.localInputs.compiledGoFiles
	files[0] = unreadableInput{files[0]}
	first, _, err := run(broken)
	if err == nil {
		t.Fatal("missing import error")
	}
	second, healthy, err := run(handle)
	if err != nil || healthy.Scope().Lookup("T") == nil {
		t.Fatalf("transient error survived into the next batch: %v", err)
	}
	runtime.KeepAlive(first)
	SetSharing(false)
	_, other, err := run(handle)
	if err != nil || other == healthy {
		t.Fatalf("unshared request reused an import: %v", err)
	}
	runtime.KeepAlive(second)
}
