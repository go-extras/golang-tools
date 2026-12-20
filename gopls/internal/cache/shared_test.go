package cache

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"

	"golang.org/x/tools/go/types/objectpath"
	"golang.org/x/tools/gopls/internal/cache/metadata"
	"golang.org/x/tools/gopls/internal/cache/parsego"
	"golang.org/x/tools/gopls/internal/cache/typerefs"
	"golang.org/x/tools/gopls/internal/file"
	"golang.org/x/tools/gopls/internal/filecache"
	"golang.org/x/tools/gopls/internal/protocol"
	"golang.org/x/tools/gopls/internal/util/persistent"
)

func TestSharedTyperefsFollowContentAndImports(t *testing.T) {
	previous := sharing.enabled.Load()
	SetSharing(true)
	t.Cleanup(func() { SetSharing(previous) })

	const path = "example.test/dep"
	id := PackageID("example.test/typerefs-" + rand.Text())
	imports := map[ImportPath]*metadata.Package{path: {ID: path, Name: "dep"}}
	source := []byte("package sample\nimport \"example.test/dep\"\ntype Export = dep.First\n")
	root := t.TempDir()
	from := []file.Handle{makeFakeFileHandle(protocol.URIFromPath(filepath.Join(root, "first", "p.go")), source)}
	to := []file.Handle{makeFakeFileHandle(protocol.URIFromPath(filepath.Join(root, "second", "p.go")), source)}
	firstCache, secondCache := newParseCache(0), newParseCache(0)
	t.Cleanup(firstCache.stop)
	t.Cleanup(secondCache.stop)
	first := &packageHandleBuilder{s: &Snapshot{view: &View{parseCache: firstCache}}}
	second := &packageHandleBuilder{s: &Snapshot{view: &View{parseCache: secondCache}}}
	want, err := first.typerefData(t.Context(), id, imports, from)
	if err != nil {
		t.Fatal(err)
	}
	// Publish the result synchronously so the test doesn't depend on when the
	// first call's background file-cache write finishes.
	if err := filecache.Set(typerefsKind, typerefsKey(id, imports, from), want); err != nil {
		t.Fatal(err)
	}
	before := sharing.parses.Load()
	got, err := second.typerefData(t.Context(), id, imports, to)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("identical sibling type references: equal=%t, err=%v", bytes.Equal(got, want), err)
	}
	if n := sharing.parses.Load() - before; n != 0 {
		t.Errorf("identical sibling parsed %d files; want a cached index", n)
	}
	changedSource := bytes.ReplaceAll(source, []byte("First"), []byte("Second"))
	changedFile := []file.Handle{makeFakeFileHandle(to[0].URI(), changedSource)}
	changedImports := map[ImportPath]*metadata.Package{path: {ID: "example.test/replacement", Name: "dep"}}
	for _, change := range []struct {
		name    string
		imports map[ImportPath]*metadata.Package
		files   []file.Handle
	}{
		{"edited source", imports, changedFile},
		{"different resolved import", changedImports, to},
	} {
		got, err := second.typerefData(t.Context(), id, change.imports, change.files)
		if err != nil || bytes.Equal(got, want) {
			t.Errorf("%s: type references did not change: equal=%t, err=%v", change.name, bytes.Equal(got, want), err)
		}
	}
}

func TestSharedTyperefsReleaseSyntax(t *testing.T) {
	defer SetSharing(sharing.enabled.Load())
	SetSharing(true)
	ctx := t.Context()
	cache := New(nil)
	s := NewSession(ctx, cache)
	defer s.Shutdown(ctx)
	snap := &packageHandleBuilder{s: &Snapshot{view: &View{parseCache: s.parseCache}}}
	id := PackageID("example.test/refs-" + rand.Text())
	const path = "example.test/dep"
	imports := map[ImportPath]*metadata.Package{path: {ID: path, Name: "dep"}}
	files := []file.Handle{}
	for name, src := range map[string]string{
		"a.go": "package a\nimport \"example.test/dep\"\nfunc F() dep.X { panic(1) }\n",
		"b.go": "package a\nimport \"example.test/dep\"\nvar Array = [...]dep.Y{{}, {}}\n",
		"c.go": "package a\nimport \"example.test/dep\"\ntype Broken struct { Z dep.Z; Bad \n",
	} {
		data := []byte(src)
		files = append(files, &diskFile{uri: protocol.DocumentURI("file:///" + name), content: data, hash: file.HashOf(data)})
	}
	got, err := snap.typerefData(ctx, id, imports, files)
	if err != nil {
		t.Fatal(err)
	}
	if len(cache.diskParses.Stats()) != 0 {
		t.Fatal("type reference indexing retained purged syntax")
	}
	SetSharing(false)
	want, err := snap.typerefData(ctx, id, imports, files)
	if err != nil {
		t.Fatal(err)
	}
	// Encoding ranges over a map. Decode into a common index to compare
	// all sorted declarations and their referenced package identities.
	index := typerefs.NewPackageIndex()
	actual, expected := typerefs.Decode(index, got), typerefs.Decode(index, want)
	if len(expected) < 2 || !reflect.DeepEqual(actual, expected) {
		t.Fatalf("got references %v, want %v", actual, expected)
	}
}

func TestSharedTyperefsAcrossVariants(t *testing.T) {
	defer SetSharing(sharing.enabled.Load())
	SetSharing(true)
	const uri = "file:///p.go"
	fh := makeFakeFileHandle(uri, []byte("package p\nvar Shared int\n"))
	byFile := map[protocol.DocumentURI][]*metadata.Package{uri: {{ID: "p"}, {ID: "p [p.test]"}}}
	b := &packageHandleBuilder{byFile: byFile}
	parse := func(b *packageHandleBuilder, fh file.Handle) *parsego.File {
		pgfs, err := b.typerefFiles(t.Context(), []file.Handle{fh})
		if err != nil {
			t.Error(err)
			return nil
		}
		return pgfs[0]
	}
	var group sync.WaitGroup
	var results [8]*parsego.File
	for i := range results {
		group.Go(func() { results[i] = parse(b, fh) })
	}
	group.Wait()
	for _, pgf := range results {
		if pgf == nil || pgf != results[0] {
			t.Fatal("package variants parsed identical source more than once")
		}
	}
	if parse(b, makeFakeFileHandle(uri, []byte("package p\nvar Changed int\n"))) == results[0] ||
		parse(&packageHandleBuilder{byFile: byFile}, fh) == results[0] {
		t.Fatal("syntax crossed a source or traversal boundary")
	}
	single := makeFakeFileHandle("file:///single.go", []byte("package p\n"))
	if parse(b, single) == parse(b, single) {
		t.Fatal("single-use syntax retained")
	}
}

func BenchmarkSiblingTyperefData(b *testing.B) {
	previous := sharing.enabled.Load()
	SetSharing(true)
	b.Cleanup(func() { SetSharing(previous) })

	const path = "example.test/dep"
	id := PackageID("example.test/typerefs-" + rand.Text())
	imports := map[ImportPath]*metadata.Package{path: {ID: path, Name: "dep"}}
	source := []byte("package sample\nimport \"example.test/dep\"\n")
	for i := range 1500 {
		source = fmt.Appendf(source, "type Item%d = dep.Type\n", i)
	}
	root := b.TempDir()
	files := []file.Handle{makeFakeFileHandle(protocol.URIFromPath(filepath.Join(root, "seed.go")), source)}
	cache := newParseCache(0)
	b.Cleanup(cache.stop)
	snapshot := &packageHandleBuilder{s: &Snapshot{view: &View{parseCache: cache}}}
	data, err := snapshot.typerefData(b.Context(), id, imports, files)
	if err != nil {
		b.Fatal(err)
	}
	if err := filecache.Set(typerefsKind, typerefsKey(id, imports, files), data); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for i := 0; b.Loop(); i++ {
		uri := protocol.URIFromPath(filepath.Join(root, fmt.Sprintf("sibling-%d", i), "p.go"))
		if _, err := snapshot.typerefData(b.Context(), id, imports, []file.Handle{makeFakeFileHandle(uri, source)}); err != nil {
			b.Fatal(err)
		}
	}
}

func TestBindSharedPackageReusesOutboundIndex(t *testing.T) {
	core, target := sharedXrefsFixture(t, 2)
	batch := new(typeCheckBatch)
	bound, err := batch.bindSharedPackage(t.Context(), core, target)
	if err != nil {
		t.Fatal(err)
	}
	original, sibling := core.pkg.xrefs(&batch.encoder), bound.pkg.xrefs(&batch.encoder)
	if original != sibling {
		t.Error("binding a worktree rebuilt its outbound cross-reference index")
	}
	targets := map[PackagePath]map[objectpath.Path]struct{}{"example.test/dep": {"Value": {}}}
	locs := sibling.Lookup(bound.Metadata(), targets)
	want := []protocol.Location{
		{URI: target.mp.CompiledGoFiles[0], Range: protocol.Range{Start: protocol.Position{Line: 2, Character: 16}, End: protocol.Position{Line: 2, Character: 21}}},
		{URI: target.mp.CompiledGoFiles[0], Range: protocol.Range{Start: protocol.Position{Line: 3, Character: 16}, End: protocol.Position{Line: 3, Character: 21}}},
	}
	if !slices.Equal(locs, want) {
		t.Errorf("sibling outbound references = %v; want %v", locs, want)
	}
}

func sharedTestHandle(t testing.TB, root, uri protocol.DocumentURI, id PackageID, name PackageName, source []byte, dep *packageHandle) *packageHandle {
	t.Helper()
	mp := &metadata.Package{
		ID: id, PkgPath: PackagePath(id), Name: name,
		GoFiles: []protocol.DocumentURI{uri}, CompiledGoFiles: []protocol.DocumentURI{uri},
	}
	files := []file.Handle{makeFakeFileHandle(uri, source)}
	inputs := &typeCheckInputs{
		id: id, pkgPath: mp.PkgPath, name: mp.Name, goFiles: files, compiledGoFiles: files,
		sizes: types.SizesFor("gc", "amd64"),
	}
	var deps map[PackageID]*handleNode
	if dep != nil {
		inputs.depsByImpPath = map[ImportPath]PackageID{ImportPath(dep.mp.PkgPath): dep.mp.ID}
		mp.DepsByPkgPath = map[PackagePath]PackageID{dep.mp.PkgPath: dep.mp.ID}
		deps = map[PackageID]*handleNode{dep.mp.ID: {ph: dep}}
	}
	local, shareable := sharedLocalPackageKey(inputs, root)
	if !shareable {
		t.Fatal("fixture is not shareable")
	}
	return &packageHandle{
		mp: mp, localInputs: inputs, state: validKey, key: localPackageKey(inputs),
		shareable: true, shareRoot: root, sharedKey: sharedPackageKey(local, deps),
		sharedResultKey: sharedPackageKey(local, deps),
	}
}

func sharedTestSnapshot(t *testing.T, cache *parseCache, handle, dep *packageHandle) *Snapshot {
	id := handle.mp.ID
	packages := new(persistent.Map[PackageID, *packageHandle])
	t.Cleanup(packages.Destroy)
	packages.Set(id, handle, nil)
	meta := map[PackageID]*metadata.Package{id: handle.mp}
	if dep != nil {
		packages.Set(dep.mp.ID, dep, nil)
		meta[dep.mp.ID] = dep.mp
	}
	return &Snapshot{
		view:     &View{viewDefinition: new(viewDefinition), parseCache: cache, pkgIndex: typerefs.NewPackageIndex()},
		meta:     &metadata.Graph{Packages: meta},
		packages: packages,
	}
}

func TestReferencesReuseSiblingIndexWithoutSyntax(t *testing.T) {
	previous := sharing.enabled.Load()
	SetSharing(true)
	t.Cleanup(func() { SetSharing(previous) })

	core, sibling := sharedXrefsFixture(t, 2)
	cache := newParseCache(0)
	t.Cleanup(cache.stop)
	const depPath = "example.test/dep"
	newDependency := func(root protocol.DocumentURI) *packageHandle {
		uri := protocol.URIFromPath(filepath.Join(root.Path(), "dep", "dep.go"))
		return sharedTestHandle(t, root, uri, depPath, "dep", []byte("package dep\nvar Value int\n"), nil)
	}
	source := core.pkg.compiledGoFiles[0]
	id := sibling.mp.ID
	first := sharedTestHandle(t, core.root, source.URI, id, "sample", source.Src, newDependency(core.root))
	storePackageResults(t.Context(), first, &Package{metadata: first.mp, pkg: core.pkg}, new(objectpath.Encoder))

	siblingFile := sibling.mp.CompiledGoFiles[0]
	targets := map[PackagePath]map[objectpath.Path]struct{}{depPath: {"Value": {}}}
	references := func(handle, dep *packageHandle) []protocol.Location {
		t.Helper()
		snapshot := sharedTestSnapshot(t, cache, handle, dep)
		result, err := snapshot.References(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		return result[0].Lookup(targets)
	}

	dep := newDependency(sibling.shareRoot)
	same := sharedTestHandle(t, sibling.shareRoot, siblingFile, id, "sample", source.Src, dep)
	if same.key == first.key || same.sharedKey != first.sharedKey {
		t.Fatal("sibling did not get a distinct checkout key and a shared content key")
	}
	before := GetSharingStats()
	got := references(same, dep)
	after := GetSharingStats()
	if after.SyntaxChecks != before.SyntaxChecks || after.SharedBinds != before.SharedBinds {
		t.Errorf("sibling read ran %d type checks and %d binds; want zero",
			after.SyntaxChecks-before.SyntaxChecks, after.SharedBinds-before.SharedBinds)
	}
	want := core.pkg.xrefs(new(objectpath.Encoder)).Lookup(same.mp, targets)
	if len(want) != 2 || !slices.Equal(got, want) {
		t.Errorf("sibling references = %v; want %v", got, want)
	}
	changed := sharedTestHandle(t, sibling.shareRoot, siblingFile, id, "sample", []byte("package sample\nvar Idle = 0\n"), nil)
	if got := references(changed, nil); len(got) != 0 {
		t.Errorf("references after removing uses = %v; want none", got)
	}
}

func TestPackageDiagnosticsReuseCleanSibling(t *testing.T) {
	previous := sharing.enabled.Load()
	SetSharing(true)
	t.Cleanup(func() { SetSharing(previous) })
	cache := newParseCache(0)
	t.Cleanup(cache.stop)

	id := PackageID("example.test/client-" + rand.Text())
	const source = "package p\nimport \"example.test/dep\"\nvar _ int = dep.Value\n"
	const good = "package dep\nvar Value int\n"
	build := func(src, dependency string) (*Snapshot, *packageHandle, protocol.DocumentURI) {
		root := protocol.URIFromPath(t.TempDir())
		file := protocol.URIFromPath(filepath.Join(root.Path(), "p.go"))
		depFile := protocol.URIFromPath(filepath.Join(root.Path(), "dep", "dep.go"))
		dep := sharedTestHandle(t, root, depFile, "example.test/dep", "dep", []byte(dependency), nil)
		ph := sharedTestHandle(t, root, file, id, "p", []byte(src), dep)
		return sharedTestSnapshot(t, cache, ph, dep), ph, file
	}

	// Publish synchronously to avoid depending on the background write.
	first, origin, _ := build(source, good)
	pkgs, err := first.TypeCheck(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if got := pkgs[0].pkg.diagnostics; len(got) != 0 {
		t.Fatalf("unexpected diagnostics in first worktree: %v", got)
	}
	storePackageResults(t.Context(), origin, pkgs[0], new(objectpath.Encoder))

	sibling, same, uri := build(source, good)
	local := &Diagnostic{URI: uri, Message: "checkout-specific load error"}
	same.loadDiagnostics = []*Diagnostic{local}
	before := GetSharingStats()
	got, err := sibling.PackageDiagnostics(t.Context(), id)
	if err != nil || len(got) != 1 || !slices.Equal(got[uri], same.loadDiagnostics) {
		t.Fatalf("sibling diagnostics = %v, %v; want only its own load error", got, err)
	}
	after := GetSharingStats()
	if after.SyntaxChecks != before.SyntaxChecks || after.SharedBinds != before.SharedBinds {
		t.Errorf("clean sibling repeated %d checks and %d binds", after.SyntaxChecks-before.SyntaxChecks, after.SharedBinds-before.SharedBinds)
	}
	for _, tc := range []struct{ name, src, dep string }{
		{"parse error", source + "var x =\n", good},
		{"type error", source + "var _ int = false\n", good},
		{"changed dependency", source, "package dep\nvar Value string\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for range 2 {
				broken, _, file := build(tc.src, tc.dep)
				got, err := broken.PackageDiagnostics(t.Context(), id)
				if err != nil || len(got) != 1 || len(got[file]) == 0 || got[file][0].URI != file {
					t.Fatalf("diagnostics = %v, %v; want a current error in %s", got, err, file)
				}
			}
		})
	}
	restored, _, _ := build(source, good)
	if got, err := restored.PackageDiagnostics(t.Context(), id); err != nil || len(got) != 0 {
		t.Fatalf("diagnostics after repair = %v, %v", got, err)
	}
}

func BenchmarkBindSharedPackageOutboundIndex(b *testing.B) {
	core, target := sharedXrefsFixture(b, 1500)
	batch := new(typeCheckBatch)
	core.pkg.xrefs(&batch.encoder) // A previously queried worktree already has an index.
	b.ReportAllocs()
	for b.Loop() {
		bound, err := batch.bindSharedPackage(b.Context(), core, target)
		if err != nil {
			b.Fatal(err)
		}
		bound.pkg.xrefs(&batch.encoder).Encode()
	}
}

func sharedXrefsFixture(t testing.TB, references int) (*sharedCore, *packageHandle) {
	t.Helper()
	const id = "example.test/sample"
	root := t.TempDir()
	from := protocol.URIFromPath(filepath.Join(root, "first"))
	to := protocol.URIFromPath(filepath.Join(root, "second"))
	input := []byte("package sample\nimport \"example.test/dep\"\n")
	for i := range references {
		input = fmt.Appendf(input, "var Item%d = dep.Value\n", i)
	}
	fset := token.NewFileSet()
	parsed, _ := parsego.Parse(t.Context(), fset, protocol.URIFromPath(filepath.Join(from.Path(), "p.go")), input, parsego.Full, false)
	dep := types.NewPackage("example.test/dep", "dep")
	dep.Scope().Insert(types.NewVar(token.NoPos, dep, "Value", types.Typ[types.Int]))
	dep.MarkComplete()
	config := types.Config{Importer: importerFunc(func(string) (*types.Package, error) { return dep, nil })}
	info := &types.Info{Defs: make(map[*ast.Ident]types.Object), Uses: make(map[*ast.Ident]types.Object), Implicits: make(map[ast.Node]types.Object)}
	typed, err := config.Check(id, fset, []*ast.File{parsed.File}, info)
	if err != nil {
		t.Fatal(err)
	}
	files := []*parsego.File{parsed}
	core := &sharedCore{root: from, pkg: &syntaxPackage{fset: fset, goFiles: files, compiledGoFiles: files, types: typed, typesInfo: info}}
	core.pkg.shared = core
	targetFile := protocol.URIFromPath(filepath.Join(to.Path(), "p.go"))
	target := &packageHandle{
		mp: &metadata.Package{ID: id, PkgPath: id, CompiledGoFiles: []protocol.DocumentURI{targetFile}}, shareRoot: to,
		localInputs: &typeCheckInputs{id: id, compiledGoFiles: []file.Handle{makeFakeFileHandle(targetFile, input)}},
	}
	return core, target
}

func TestBindSharedPackageKeepsExternalPositions(t *testing.T) {
	core, target, external := sharedBindingFixture(t, 3)
	pkg, err := new(typeCheckBatch).bindSharedPackage(t.Context(), core, target)
	if err != nil {
		t.Fatal(err)
	}
	source := core.pkg.compiledGoFiles[0]
	relocated := pkg.pkg.compiledGoFiles[0]
	wantURI := target.localInputs.compiledGoFiles[0].URI()
	if relocated.URI != wantURI || relocated.Tok.Name() != wantURI.Path() || relocated.File != source.File {
		t.Fatalf("bound Go file resolves to %s (%s); want %s and the original AST", relocated.URI, relocated.Tok.Name(), wantURI)
	}
	position := external.Pos(3)
	want := external.PositionFor(position, true)
	if actual := pkg.pkg.fset.PositionFor(position, true); actual != want {
		t.Errorf("bound dependency position = %v; want %v", actual, want)
	}
	if actual := pkg.pkg.fset.File(position); actual != external {
		t.Error("binding a worktree cloned an unchanged dependency token file")
	}
}

func BenchmarkBindSharedPackagePositions(b *testing.B) {
	core, target, _ := sharedBindingFixture(b, 1024)
	batch := new(typeCheckBatch)
	b.ReportAllocs()
	for b.Loop() {
		if _, err := batch.bindSharedPackage(b.Context(), core, target); err != nil {
			b.Fatal(err)
		}
	}
}

// sharedBindingFixture builds a type checker's source position set with one
// worktree file and external files, including one with adjusted positions.
func sharedBindingFixture(t testing.TB, dependencies int) (*sharedCore, *packageHandle, *token.File) {
	t.Helper()
	root := t.TempDir()
	from := protocol.URIFromPath(filepath.Join(root, "first"))
	to := protocol.URIFromPath(filepath.Join(root, "second"))
	fset := token.NewFileSet()
	name := protocol.URIFromPath(filepath.Join(from.Path(), "p.go"))
	input := []byte("package sample\n")
	parsed, _ := parsego.Parse(t.Context(), fset, name, input, parsego.Full, false)
	if parsed.ParseErr != nil {
		t.Fatal(parsed.ParseErr)
	}
	var external *token.File
	for i := range dependencies {
		// Its directory has the same prefix as the first worktree.
		file := fset.AddFile(filepath.Join(root, "first-cache", fmt.Sprintf("dep%d.go", i)), -1, 150)
		file.SetLines([]int{0, 40, 100})
		if i == 0 {
			external = file
			external.AddLineColumnInfo(1, filepath.Join(root, "schema.txt"), 12, 4)
		}
	}

	const packageID = "example.test/sample"
	target := &packageHandle{
		mp: &metadata.Package{ID: packageID}, shareRoot: to,
		localInputs: &typeCheckInputs{id: packageID, compiledGoFiles: []file.Handle{
			makeFakeFileHandle(protocol.URIFromPath(filepath.Join(to.Path(), "p.go")), input),
		}},
	}
	files := []*parsego.File{parsed}
	core := &sharedCore{root: from, pkg: &syntaxPackage{fset: fset, goFiles: files, compiledGoFiles: files}}
	return core, target, external
}

func TestSharingRetentionBudget(t *testing.T) {
	sharing.mu.Lock()
	retain, retainBytes := sharing.retain, sharing.retainBytes
	sharing.mu.Unlock()
	t.Cleanup(func() {
		SetSharingRetention(0)
		SetSharingRetentionBytes(0)
		SetSharingRetention(retain)
		SetSharingRetentionBytes(retainBytes)
	})
	SetSharingRetention(0)
	SetSharingRetentionBytes(0)

	SetSharingRetention(10)
	SetSharingRetentionBytes(100)
	nonce := rand.Text()      // keys of earlier runs may still be registered
	var pkgs []*syntaxPackage // keep the cores alive while the test inspects them
	for i := range 3 {
		pkg := &syntaxPackage{compiledGoFiles: []*parsego.File{{Src: make([]byte, 30)}, {Src: make([]byte, 10)}}}
		pkgs = append(pkgs, pkg)
		registerSharedCore(file.HashOf([]byte(fmt.Sprintf("%s %d", nonce, i))), pkg, "file:///work/a", nil)
	}
	stats := GetSharingStats()
	if stats.Retained != 2 || stats.RetainedBytes != 80 {
		t.Fatalf("after three cores of 40 bytes with a budget of 100: retained %d, %d bytes; want 2, 80", stats.Retained, stats.RetainedBytes)
	}
	sharing.mu.Lock()
	_, oldest := sharing.elements[pkgs[0].shared]
	sharing.mu.Unlock()
	if oldest {
		t.Error("the oldest core is still retained")
	}

	// A core that cannot enter the LRU can still be bound while a session
	// uses it. Neither registration nor lookup should evict unrelated cores.
	largeKey := file.HashOf([]byte(nonce + " large"))
	large := &syntaxPackage{compiledGoFiles: []*parsego.File{{Src: make([]byte, 101)}}}
	registerSharedCore(largeKey, large, "file:///work/a", nil)
	if stats := GetSharingStats(); stats.Retained != 2 || stats.RetainedBytes != 80 {
		t.Fatalf("registering an oversized core left %d retained cores and %d bytes; want 2 and 80", stats.Retained, stats.RetainedBytes)
	}
	core, release, err := claimSharedCheck(t.Context(), largeKey)
	if err != nil || release != nil || core != large.shared {
		t.Fatalf("claiming an oversized live core returned %v, %t, %v; want the live core", core, release != nil, err)
	}
	if stats := GetSharingStats(); stats.Retained != 2 || stats.RetainedBytes != 80 {
		t.Fatalf("binding an oversized core left %d retained cores and %d bytes; want 2 and 80", stats.Retained, stats.RetainedBytes)
	}

	// Dropping idle references must leave live bindings and both budgets intact.
	ReleaseRetainedPackages()
	if stats := GetSharingStats(); stats.Retained != 0 || stats.RetainedBytes != 0 {
		t.Fatalf("idle release retained %d packages and %d bytes", stats.Retained, stats.RetainedBytes)
	}
	for i, pkg := range pkgs {
		key := file.HashOf([]byte(fmt.Sprintf("%s %d", nonce, i)))
		got, release, err := claimSharedCheck(t.Context(), key)
		if release != nil {
			release()
		}
		if got != pkg.shared || err != nil || release != nil {
			t.Fatalf("live package %d lost on idle release (new check %t, error %v)", i, release != nil, err)
		}
	}
	if stats := GetSharingStats(); stats.Retained != 2 || stats.RetainedBytes != 80 {
		t.Fatalf("after reusing live packages got %d packages and %d bytes, want 2 and 80", stats.Retained, stats.RetainedBytes)
	}

	SetSharingRetention(1)
	if stats := GetSharingStats(); stats.Retained != 1 || stats.RetainedBytes != 40 {
		t.Fatalf("with a count limit of 1: retained %d, %d bytes; want 1, 40", stats.Retained, stats.RetainedBytes)
	}
	SetSharingRetentionBytes(39)
	if stats := GetSharingStats(); stats.Retained != 0 || stats.RetainedBytes != 0 {
		t.Fatalf("with a budget below one core: retained %d, %d bytes; want 0, 0", stats.Retained, stats.RetainedBytes)
	}

	empty := &syntaxPackage{}
	registerSharedCore(file.HashOf([]byte(nonce+" empty")), empty, "file:///work/a", nil)
	if stats := GetSharingStats(); stats.Retained != 1 || stats.RetainedBytes != 0 {
		t.Fatalf("retaining a zero-byte core left %d retained cores and %d bytes; want 1 and 0", stats.Retained, stats.RetainedBytes)
	}
	SetSharingRetentionBytes(0)
	if stats := GetSharingStats(); stats.Retained != 0 || stats.RetainedBytes != 0 {
		t.Fatalf("disabling retention left %d retained cores and %d bytes; want 0 and 0", stats.Retained, stats.RetainedBytes)
	}
}

func TestClaimSharedCheck(t *testing.T) {
	key := file.HashOf([]byte(rand.Text())) // keys of earlier runs may still be registered
	ctx := t.Context()

	core, release, err := claimSharedCheck(ctx, key)
	if core != nil || release == nil || err != nil {
		t.Fatalf("first claim = %v, %v, %v; want a claim", core, release != nil, err)
	}

	// A waiter whose context ends stops waiting; the claim is unaffected.
	cancelled, cancel := context.WithCancel(ctx)
	waited := make(chan error, 1)
	go func() {
		_, _, err := claimSharedCheck(cancelled, key)
		waited <- err
	}()
	cancel()
	select {
	case err := <-waited:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled waiter: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a cancelled waiter kept waiting")
	}

	// When the check fails or is cancelled, the claimant releases without
	// registering a result, and a waiter checks the package itself.
	type claim struct {
		core    *sharedCore
		release func()
		err     error
	}
	next := make(chan claim, 1)
	go func() {
		core, release, err := claimSharedCheck(ctx, key)
		next <- claim{core, release, err}
	}()
	release()
	release() // a second release has no effect
	var second claim
	select {
	case second = <-next:
	case <-time.After(10 * time.Second):
		t.Fatal("a waiter did not take over a released claim")
	}
	if second.core != nil || second.release == nil || second.err != nil {
		t.Fatalf("claim after release = %+v; want a claim", second)
	}

	// A registered result is returned to later callers without a claim.
	pkg := &syntaxPackage{}
	registerSharedCore(key, pkg, "file:///work/a", nil)
	second.release()
	got, release3, err := claimSharedCheck(ctx, key)
	if got != pkg.shared || release3 != nil || err != nil {
		t.Fatalf("claim after registration = %p, %v, %v; want the registered core", got, release3 != nil, err)
	}
	runtime.KeepAlive(pkg)
}

// A trailing zero-size field occupies space in gc even when gccgo has the
// same word size and alignment. A clean marker must respect that difference.
func TestDiagnosticsRespectCompilerLayout(t *testing.T) {
	previous := sharing.enabled.Load()
	SetSharing(true)
	t.Cleanup(func() { SetSharing(previous) })
	cache := newParseCache(0)
	t.Cleanup(cache.stop)
	id := PackageID("example.test/size-" + rand.Text())
	const source = "package p\nimport \"unsafe\"\nvar _ [unsafe.Sizeof(struct{ a int64; b struct{} }{}) - 16]byte\n"
	dep := &packageHandle{mp: &metadata.Package{ID: "unsafe", PkgPath: "unsafe", Name: "unsafe"}, state: validKey}
	build := func(root protocol.DocumentURI, compiler string) (*Snapshot, *packageHandle) {
		file := protocol.URIFromPath(filepath.Join(root.Path(), "p.go"))
		ph := sharedTestHandle(t, root, file, id, "p", []byte(source), dep)
		ph.localInputs.sizes = types.SizesFor(compiler, "amd64")
		ph.key = localPackageKey(ph.localInputs)
		local, ok := sharedLocalPackageKey(ph.localInputs, root)
		if !ok {
			t.Fatal("package should be shareable")
		}
		ph.sharedKey = sharedPackageKey(local, map[PackageID]*handleNode{"unsafe": {ph: dep}})
		ph.sharedResultKey = ph.sharedKey
		return sharedTestSnapshot(t, cache, ph, dep), ph
	}
	root := protocol.URIFromPath(t.TempDir())
	first, origin := build(root, "gc")
	pkgs, err := first.TypeCheck(t.Context(), id)
	if err != nil || len(pkgs[0].pkg.typeErrors) != 0 {
		t.Fatalf("gc should accept the array bound: %v", err)
	}
	storePackageResults(t.Context(), origin, pkgs[0], new(objectpath.Encoder))
	_, local := build(root, "gccgo")
	if local.key == origin.key {
		t.Error("checkout-local keys conflate gc and gccgo")
	}
	second, other := build(protocol.URIFromPath(t.TempDir()), "gccgo")
	diags, err := second.PackageDiagnostics(t.Context(), id)
	if err != nil || len(diags[other.mp.CompiledGoFiles[0]]) == 0 {
		t.Fatalf("expected a gccgo array bound error, got %v, %v", diags, err)
	}
}

type unreadableInput struct{ file.Handle }

func (unreadableInput) Content() ([]byte, error) { return nil, errors.New("temporary read failure") }

func TestFailedImportStaysInItsBatch(t *testing.T) {
	previous := sharing.enabled.Load()
	SetSharing(true)
	t.Cleanup(func() { SetSharing(previous) })
	cache := newParseCache(0)
	t.Cleanup(cache.stop)
	for _, nested := range []bool{false, true} {
		t.Run(fmt.Sprintf("nested=%t", nested), func(t *testing.T) {
			id := PackageID("example.test/client-" + rand.Text())
			build := func(fail bool) *Package {
				root := protocol.URIFromPath(t.TempDir())
				makeHandle := func(name string, src string, dep *packageHandle) *packageHandle {
					uri := protocol.URIFromPath(filepath.Join(root.Path(), name, "p.go"))
					return sharedTestHandle(t, root, uri, id+"/"+PackageID(name), PackageName(name), []byte(src), dep)
				}
				leaf := makeHandle("leaf", "package leaf\nconst Value = 1", nil)
				if fail {
					files := leaf.localInputs.compiledGoFiles
					files[0] = unreadableInput{files[0]}
				}
				handles := map[PackageID]*packageHandle{leaf.mp.ID: leaf}
				importing := func(name string, dep *packageHandle) *packageHandle {
					src := fmt.Sprintf("package %s\nimport %q\nconst Value = %s.Value", name, dep.mp.PkgPath, dep.mp.Name)
					ph := makeHandle(name, src, dep)
					handles[ph.mp.ID] = ph
					return ph
				}
				dep := leaf
				if nested {
					dep = importing("middle", leaf)
				}
				client := importing("client", dep)
				b := newTypeCheckBatch(cache, false)
				b.addHandles(handles)
				p, err := b.getPackage(t.Context(), client)
				if err != nil {
					t.Fatal(err)
				}
				return p
			}
			broken := build(true)
			if broken.pkg.shared != nil {
				t.Error("published a shared core after a dependency read failed")
			}
			recovered := build(false)
			if got := recovered.pkg.typeErrors; len(got) != 0 {
				t.Fatalf("healthy sibling inherited import errors: %v", got)
			}
			if got := recovered.Types().Scope().Lookup("Value").Type(); got == types.Typ[types.Invalid] {
				t.Fatal("healthy sibling inherited an invalid exported constant")
			}
			runtime.KeepAlive(broken)
		})
	}
}

func TestSharedKeyKeepsLineDirectivesLocal(t *testing.T) {
	root := protocol.URIFromPath(t.TempDir())
	uri := protocol.URIFromPath(filepath.Join(root.Path(), "generated.go"))
	for _, src := range []string{
		"//line schema.proto:10\npackage sample\n",
		"\ufeff//line schema.proto:10\npackage sample\n",
		"package sample\n//line schema.proto:10\nvar Value int\n",
		"package sample\r\n//line schema.proto:10\r\nvar Value int\r\n",
		"package sample\n/*line schema.proto:10*/\nvar Value int\n",
		"package sample\nvar /*line schema.proto:10*/ Value int\n",
		"package sample\nconst example = `raw\n//line schema.proto:10\n`\n",
	} {
		input := makeFakeFileHandle(uri, []byte(src))
		files := []file.Handle{input}
		inputs := &typeCheckInputs{id: "sample", pkgPath: "sample", name: "sample",
			sizes: types.SizesFor("gc", "amd64"), goFiles: files, compiledGoFiles: files}
		if key, ok := sharedLocalPackageKey(inputs, root); ok || key != localPackageKey(inputs) {
			t.Errorf("shared %q across worktrees", src)
		}
	}
}

func TestSharedPackageMentionsLineDirective(t *testing.T) {
	const src = "package p\n" +
		"// Emit a //line directive for each input.\n" +
		"const prefix = \"//line schema.proto:10\" //line ignored.go:1\n" +
		"\t//line indented.go:5\n" +
		"var _ int = prefix\n"
	pkg, origin, sibling := sharedPublicationFixture(t, src)
	if origin.key == sibling.key || origin.sharedKey != sibling.sharedKey {
		t.Fatal("only the shared keys should match across checkouts")
	}
	bound, err := new(typeCheckBatch).bindSharedPackage(t.Context(), pkg.pkg.shared, sibling)
	if err != nil {
		t.Fatal(err)
	}
	if bound.Syntax()[0] != pkg.Syntax()[0] {
		t.Error("binding a sibling replaced the original syntax tree")
	}
	want := sibling.mp.CompiledGoFiles[0]
	if got := bound.pkg.diagnostics; len(got) != 1 || got[0].URI != want || got[0].Range.Start.Line != 4 {
		t.Errorf("diagnostics = %v, want one type error in %s on line 5", got, want)
	}
}

// A canceled import future hands its computation to a live caller. The
// cancellation must not veto an otherwise complete result in that batch.
func TestCanceledImportDoesNotTaintRetry(t *testing.T) {
	b := newTypeCheckBatch(nil, false)
	b.addHandles(map[PackageID]*packageHandle{
		"unsafe": {mp: &metadata.Package{ID: "unsafe", PkgPath: "unsafe", Name: "unsafe"}, state: validKey},
	})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := b.importFor(ctx, "client", "unsafe"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled import: %v", err)
	}
	if pkg, err := b.importFor(t.Context(), "client", "unsafe"); err != nil || pkg != types.Unsafe {
		t.Fatalf("retry: %v, %v", pkg, err)
	}
	if err := b.importFailure("client"); err != nil {
		t.Fatalf("retry retained a canceled import: %v", err)
	}
}

// Publish synchronously to inspect the cache in both possible orders.
func sharedPublicationFixture(t testing.TB, source string) (*Package, *packageHandle, *packageHandle) {
	t.Helper()
	previous := sharing.enabled.Load()
	SetSharing(true)
	t.Cleanup(func() { SetSharing(previous) })
	id := PackageID("example.test/publish-" + rand.Text())
	handle := func() *packageHandle {
		root := protocol.URIFromPath(t.TempDir())
		uri := protocol.URIFromPath(filepath.Join(root.Path(), "p.go"))
		return sharedTestHandle(t, root, uri, id, "p", []byte(source), nil)
	}

	cache := newParseCache(0)
	t.Cleanup(cache.stop)
	batch := newTypeCheckBatch(cache, false)
	origin, sibling := handle(), handle()
	pkg, err := batch.checkPackage(t.Context(), batch.fset, origin, nil)
	if err != nil {
		t.Fatal(err)
	}
	registerSharedCore(origin.sharedKey, pkg.pkg, origin.shareRoot, nil)
	return pkg, origin, sibling
}

func TestBoundPackagePublishesOnlyLocalDiagnostics(t *testing.T) {
	for _, test := range []struct {
		name, source string
		broken       bool
	}{
		{"clean", "package p\ntype T int\n", false},
		{"type error", "package p\ntype T int\nvar _ T = false\n", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			pkg, origin, sibling := sharedPublicationFixture(t, test.source)
			// A real leaf has identical core and result keys. Distinguish
			// them here to catch accidental publication under the core key.
			origin.sharedResultKey[0] ^= 1
			sibling.sharedResultKey = origin.sharedResultKey
			batch := new(typeCheckBatch)
			bound, err := batch.bindSharedPackage(t.Context(), pkg.pkg.shared, sibling)
			if err != nil {
				t.Fatal(err)
			}
			publish := func() { storePackageResults(t.Context(), sibling, bound, &batch.encoder) }
			publish()
			if pkg.pkg._xrefs != nil || pkg.pkg._methodsets != nil || pkg.pkg._tests != nil {
				t.Error("a binding computed indexes before the original batch")
			}
			if _, ok := filecache.GetOrFatal(sharedExportKind, sibling.sharedResultKey, filecache.Bytes); ok {
				t.Error("a binding published a duplicate export")
			}
			if _, ok := filecache.GetOrFatal(sharedCleanKind, sibling.sharedResultKey, decodeDiagnostics); ok {
				t.Error("a binding published the shared clean result")
			}
			diags, ok := filecache.GetOrFatal(diagnosticsKind, sibling.key, decodeDiagnostics)
			if ok != test.broken || test.broken && (len(diags) != 1 || diags[0].URI != sibling.mp.CompiledGoFiles[0]) {
				t.Fatalf("bound diagnostics = %v, hit %t", diags, ok)
			}
			storePackageResults(t.Context(), origin, pkg, &batch.encoder)
			publish()
			record, ok := filecache.GetOrFatal(sharedExportKind, sibling.sharedResultKey, filecache.Bytes)
			if !ok || !bytes.HasPrefix(record, []byte(origin.shareRoot.Path()+"\x00")) {
				t.Error("shared export lost its original checkout")
			}
			if _, ok := filecache.GetOrFatal(sharedCleanKind, sibling.sharedResultKey, decodeDiagnostics); ok == test.broken {
				t.Errorf("wrong clean result after publication: hit %t", ok)
			}
		})
	}
}

func BenchmarkBindSharedPackagePublication(b *testing.B) {
	source := []byte("package p\n")
	for i := range 100 {
		source = fmt.Appendf(source, "type Item%d struct{ Value int }\nfunc (v Item%d) IsSet() bool { return v.Value != 0 }\n", i, i)
	}
	pkg, origin, sibling := sharedPublicationFixture(b, string(source))
	batch := new(typeCheckBatch)
	storePackageResults(b.Context(), origin, pkg, &batch.encoder)
	b.ReportAllocs()
	for b.Loop() {
		bound, err := batch.bindSharedPackage(b.Context(), pkg.pkg.shared, sibling)
		if err != nil {
			b.Fatal(err)
		}
		storePackageResults(b.Context(), sibling, bound, &batch.encoder)
	}
}
