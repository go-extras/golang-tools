package cache

import (
	"crypto/rand"
	"go/types"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/tools/go/types/objectpath"
	"golang.org/x/tools/gopls/internal/cache/methodsets"
	"golang.org/x/tools/gopls/internal/file"
	"golang.org/x/tools/gopls/internal/protocol"
)

func TestMethodSetsReuseSiblingIndexWithoutSyntax(t *testing.T) {
	previous := sharing.enabled.Load()
	SetSharing(true)
	t.Cleanup(func() { SetSharing(previous) })
	cache := newParseCache(0)
	t.Cleanup(cache.stop)

	id := PackageID("example.test/methods-" + rand.Text())
	const decl = "package p\ntype Item struct{}\n"
	const method = "package p\nfunc (Item) Read() {}\n"
	build := func(body string) (*Snapshot, *packageHandle) {
		root := protocol.URIFromPath(t.TempDir())
		uri := func(name string) protocol.DocumentURI {
			return protocol.URIFromPath(filepath.Join(root.Path(), "sub dir", name))
		}
		h := sharedTestHandle(t, root, uri("a.go"), id, "p", []byte(decl), nil)
		h.mp.CompiledGoFiles = []protocol.DocumentURI{uri("a.go"), uri("b.go")}
		h.mp.GoFiles = h.mp.CompiledGoFiles
		inputs := h.localInputs
		inputs.compiledGoFiles = []file.Handle{inputs.goFiles[0], makeFakeFileHandle(uri("b.go"), []byte(body))}
		inputs.goFiles = inputs.compiledGoFiles
		local, ok := sharedLocalPackageKey(inputs, root)
		if !ok {
			t.Fatal("package was not shareable")
		}
		h.key, h.sharedKey = localPackageKey(inputs), sharedPackageKey(local, nil)
		h.sharedResultKey = h.sharedKey
		return sharedTestSnapshot(t, cache, h, nil), h
	}
	first, origin := build(method)
	pkgs, err := first.TypeCheck(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	storePackageResults(t.Context(), origin, pkgs[0], new(objectpath.Encoder))
	// Simulate eviction of this package without depending on GC timing.
	sharing.mu.Lock()
	delete(sharing.cores, origin.sharedKey)
	sharing.mu.Unlock()

	read := types.NewFunc(0, nil, "Read", types.NewSignatureType(nil, nil, nil, nil, nil, false))
	key, ok := methodsets.KeyOf(types.NewInterfaceType([]*types.Func{read}, nil).Complete())
	if !ok {
		t.Fatal("missing interface method")
	}
	load := func(s *Snapshot) *methodsets.Index {
		t.Helper()
		idx, err := s.MethodSets(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		return idx[0]
	}
	check := func(idx *methodsets.Index, ph *packageHandle) {
		t.Helper()
		loc := func(i int, src, name string) methodsets.Location {
			start := strings.Index(src, name)
			return methodsets.Location{Filename: ph.mp.CompiledGoFiles[i].Path(), Start: start, End: start + len(name)}
		}
		items := idx.Search(key, methodsets.Subtype, nil)
		if len(items) != 1 || items[0].Location != loc(0, decl, "Item") {
			t.Fatalf("wrong type in %v: %+v", ph.shareRoot, items)
		}
		methods := idx.Search(key, methodsets.Subtype, read)
		if len(methods) != 1 || methods[0].Location != loc(1, method, "Read") {
			t.Fatalf("wrong method in %v: %+v", ph.shareRoot, methods)
		}
		if pos, ok := idx.LocationOf(methods[0].ObjectPath); !ok || pos != methods[0].Location {
			t.Fatalf("wrong promoted method target in %v: %+v", ph.shareRoot, pos)
		}
	}

	// Alternate between two bindings of the same decoded index. A cached
	// worktree-specific filename would leak one checkout into the other.
	second, b := build(method)
	third, c := build(method)
	before := GetSharingStats()
	ib, ic := load(second), load(third)
	check(ib, b)
	check(ic, c)
	check(ib, b)
	after := GetSharingStats()
	if after.SyntaxChecks != before.SyntaxChecks || after.SharedBinds != before.SharedBinds {
		t.Errorf("sibling method indexes repeated %d checks and %d binds",
			after.SyntaxChecks-before.SyntaxChecks, after.SharedBinds-before.SharedBinds)
	}
	// A live syntax binding should also reuse the extracted fingerprints.
	bound, err := new(typeCheckBatch).bindSharedPackage(t.Context(), pkgs[0].pkg.shared, b)
	if err != nil {
		t.Fatal(err)
	}
	enc := new(objectpath.Encoder)
	if bound.pkg.methodsets(enc) != pkgs[0].pkg.methodsets(enc) {
		t.Error("bound package recomputed method sets")
	}
	check(bound.pkg.methodsets(enc).Bind(b.mp), b)

	changed, _ := build("package p\nfunc (Item) Read(int) {}\n")
	if got := load(changed).Search(key, methodsets.Subtype, read); len(got) != 0 {
		t.Errorf("stale implementations after signature change: %v", got)
	}
}
