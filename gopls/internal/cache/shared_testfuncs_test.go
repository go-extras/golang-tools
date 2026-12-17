package cache

import (
	"crypto/rand"
	"path/filepath"
	"testing"

	"golang.org/x/tools/go/types/objectpath"
	"golang.org/x/tools/gopls/internal/protocol"
)

// Each worktree has different absolute file names. A subtest in a helper
// belongs to the file containing the call, even if its parent is elsewhere.
func TestSharedTestDiscoveryAfterEviction(t *testing.T) {
	previous := sharing.enabled.Load()
	SetSharing(true)
	t.Cleanup(func() { SetSharing(previous) })
	cache := newParseCache(0)
	t.Cleanup(cache.stop)

	id := PackageID("example.test/suite-" + rand.Text())
	const main = "package p\nimport \"testing\"\nfunc TestA(t *testing.T) {\n t.Run(\"one\", helper)\n}\n"
	const helper = "package p\nimport \"testing\"\n\nfunc helper(t *testing.T) {\n t.Run(\"two\", func(t *testing.T) {})\n}\n"
	const support = "package testing\ntype T struct{}\nfunc (*T) Run(string, func(*T)) bool {return true}\n"
	build := func(other string) (*Snapshot, *packageHandle) {
		root := protocol.URIFromPath(t.TempDir())
		uri := func(name string) protocol.DocumentURI {
			return protocol.URIFromPath(filepath.Join(root.Path(), name))
		}
		dep := sharedTestHandle(t, root, uri("testing.go"), "testing", "testing", []byte(support), nil)
		h := sharedTestHandle(t, root, uri("a_test.go"), id, "p", []byte(main), dep)
		h.mp.CompiledGoFiles = append(h.mp.CompiledGoFiles, uri("b_test.go"))
		h.mp.GoFiles = h.mp.CompiledGoFiles
		inputs := h.localInputs
		inputs.compiledGoFiles = append(inputs.compiledGoFiles, makeFakeFileHandle(uri("b_test.go"), []byte(other)))
		inputs.goFiles = inputs.compiledGoFiles
		local, ok := sharedLocalPackageKey(inputs, root)
		if !ok {
			t.Fatal("fixture is not shareable")
		}
		h.key = localPackageKey(inputs)
		h.sharedKey = sharedPackageKey(local, map[PackageID]*handleNode{dep.mp.ID: {ph: dep}})
		h.sharedResultKey = h.sharedKey
		return sharedTestSnapshot(t, cache, h, dep), h
	}

	first, origin := build(helper)
	pkgs, err := first.TypeCheck(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if diags := pkgs[0].pkg.diagnostics; len(diags) != 0 {
		t.Fatal(diags)
	}
	storePackageResults(t.Context(), origin, pkgs[0], new(objectpath.Encoder))
	sibling, local := build(helper)
	bound, err := new(typeCheckBatch).bindSharedPackage(t.Context(), pkgs[0].pkg.shared, local)
	if err != nil {
		t.Fatal(err)
	}
	if bound.pkg.tests() != pkgs[0].pkg.tests() {
		t.Fatal("binding a sibling rebuilt the test index")
	}

	// Simulate eviction so the next lookup must use serialized data.
	sharing.mu.Lock()
	delete(sharing.cores, origin.sharedKey)
	sharing.mu.Unlock()

	check := func(s *Snapshot, h *packageHandle, names []string) {
		t.Helper()
		indexes, err := s.Tests(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		got := indexes[0].All()
		if len(got) != len(names) {
			t.Fatalf("tests: got %v, want %v", got, names)
		}
		for i, test := range got {
			wantFile := h.mp.CompiledGoFiles[0]
			if i == 2 {
				wantFile = h.mp.CompiledGoFiles[1]
			}
			want := protocol.Position{Line: uint32(i + 2)}
			if i > 0 {
				want.Character = 1 // indented t.Run
			}
			if test.Name != names[i] || test.Location.URI != wantFile || test.Location.Range.Start != want {
				t.Errorf("test %d: got %+v, want %s in %s at %v", i, test, names[i], wantFile, want)
			}
		}
	}

	before := GetSharingStats()
	names := []string{"TestA", "TestA/one", "TestA/one/two"}
	check(sibling, local, names)
	after := GetSharingStats()
	if after.SyntaxChecks != before.SyntaxChecks || after.SharedBinds != before.SharedBinds {
		t.Errorf("sibling test discovery ran %d type checks and %d binds, want zero",
			after.SyntaxChecks-before.SyntaxChecks, after.SharedBinds-before.SharedBinds)
	}
	changed, handle := build("package p\nimport \"testing\"\nfunc helper(t *testing.T) {}\n")
	check(changed, handle, names[:2])
	check(first, origin, names)
}
