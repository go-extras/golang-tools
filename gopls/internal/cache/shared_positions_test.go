package cache

import (
	"go/token"
	"path/filepath"
	"sync"
	"testing"

	"golang.org/x/tools/gopls/internal/protocol"
)

func TestSharedPositionsWaitForSourceBatch(t *testing.T) {
	core, target, external := sharedBindingFixture(t, 3)
	snapshot := &Snapshot{view: &View{viewDefinition: new(viewDefinition)}}
	source, release := snapshot.acquireTypeChecking()
	_, last := snapshot.acquireTypeChecking()
	core.complete = source.complete
	batch := new(typeCheckBatch)
	first := batch.bindPositions(core, target.shareRoot)
	release()
	second := batch.bindPositions(core, target.shareRoot)
	if first == second {
		t.Fatal("another user is still adding positions")
	}
	late := core.pkg.fset.AddFile(filepath.Join(core.root.Path(), "late.go"), -1, 16)
	late.SetLines([]int{0, 7})
	last()

	// Sibling packages in one source batch use the same source position
	// space. They must converge even if they bind concurrently.
	sibling := &sharedCore{root: core.root, pkg: &syntaxPackage{fset: core.pkg.fset}, complete: core.complete}
	sets := make([]*token.FileSet, 48)
	var wg sync.WaitGroup
	for i := range sets {
		wg.Go(func() {
			src := core
			if i%2 == 1 {
				src = sibling
			}
			sets[i] = batch.bindPositions(src, target.shareRoot)
		})
	}
	wg.Wait()
	for _, fs := range sets {
		if fs != sets[0] || fs == first || fs == second {
			t.Fatal("did not share exactly the completed position space")
		}
		got := fs.Position(late.Pos(8))
		if got.Filename != filepath.Join(target.shareRoot.Path(), "late.go") || got.Line != 2 || got.Column != 2 || fs.File(external.Pos(1)) != external {
			t.Fatalf("position changed or late dependency missing: %v", got)
		}
	}
	other := protocol.URIFromPath(filepath.Join(filepath.Dir(target.shareRoot.Path()), "third"))
	if got := batch.bindPositions(core, other).Position(late.Pos(8)); got.Filename != filepath.Join(other.Path(), "late.go") {
		t.Fatalf("different worktree inherited %v", got)
	}
	foreign := *sibling
	foreign.root = other
	if got := batch.bindPositions(&foreign, target.shareRoot).File(late.Pos(8)); got != late {
		t.Fatal("relocated a file outside the source root")
	}
	clone := *sibling
	clone.pkg = &syntaxPackage{fset: token.NewFileSet()}
	if batch.bindPositions(&clone, target.shareRoot).File(late.Pos(8)) != nil {
		t.Fatal("a different position space inherited the first batch")
	}
	if new(typeCheckBatch).bindPositions(core, target.shareRoot) == sets[0] {
		t.Fatal("position set escaped into the next destination batch")
	}
}

func BenchmarkSharedPositionBatch(b *testing.B) {
	core, target, _ := sharedBindingFixture(b, 2048)
	for range 256 {
		f := core.pkg.fset.AddFile(filepath.Join(core.root.Path(), "member.go"), -1, 200)
		f.SetLines([]int{0, 80, 140})
	}
	for _, finished := range []bool{false, true} {
		name := "active"
		if finished {
			name = "complete"
		}
		b.Run(name, func(b *testing.B) {
			src := newTypeCheckBatch(nil, false)
			src.complete.Store(finished)
			core.complete = src.complete
			b.ReportAllocs()
			for b.Loop() {
				var dst typeCheckBatch
				for range 48 {
					if dst.bindPositions(core, target.shareRoot) == nil {
						b.Fatal("no positions")
					}
				}
			}
		})
	}
}
