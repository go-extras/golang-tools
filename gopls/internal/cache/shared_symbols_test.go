package cache

import (
	"bytes"
	"context"
	"errors"
	"go/token"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"weak"

	"golang.org/x/tools/gopls/internal/cache/metadata"
	"golang.org/x/tools/gopls/internal/cache/parsego"
	"golang.org/x/tools/gopls/internal/file"
	"golang.org/x/tools/gopls/internal/protocol"
)

type symbolFileCounter struct {
	file.Handle
	reads      atomic.Int64
	identities atomic.Int64
}

func TestSharedFileSymbols(t *testing.T) {
	defer SetSharing(SharingEnabled())
	SetSharing(true)
	ctx := t.Context()
	cache := New(nil)
	a, b := NewSession(ctx, cache), NewSession(ctx, cache)
	defer a.Shutdown(ctx)
	defer b.Shutdown(ctx)

	saved := func(uri protocol.DocumentURI, src string) *diskFile {
		data := []byte(src)
		return &diskFile{uri: uri, content: data, hash: file.HashOf(data)}
	}
	const src = "package p\r\n//line other.go:200\r\n/* 🐝 */ type Original struct{ Field int }\r\n"
	left := saved("file:///left/p.go", src)
	right := saved("file:///right/p.go", src)
	// Drive the snapshot API with two independent metadata graphs. Only
	// declarations are shared. Each occurrence has its own file URI.
	snapshot := func(s *Session, fh file.Handle) *Snapshot {
		m := &metadata.Package{ID: "p", PkgPath: "p", GoFiles: []protocol.DocumentURI{fh.URI()}}
		files := newFileMap()
		t.Cleanup(files.destroy)
		files.set(fh.URI(), fh)
		return &Snapshot{view: &View{parseCache: s.parseCache},
			meta: &metadata.Graph{Packages: map[PackageID]*metadata.Package{m.ID: m}}, files: files}
	}
	first, second := snapshot(a, left), snapshot(b, right)
	before := GetSharingStats().Parses
	var wg sync.WaitGroup
	for range 8 {
		for s, fh := range map[*Snapshot]*diskFile{first: left, second: right} {
			wg.Go(func() {
				pkgs, err := s.Symbols(ctx, "p")
				if err != nil {
					t.Error(err)
					return
				}
				pkg := pkgs[0]
				if pkg.Files[0] != fh.uri || len(pkg.Symbols[0]) != 2 || pkg.Symbols[0][0].Name != "Original" {
					t.Errorf("wrong symbols for %s: %v", fh.uri, pkg)
				}
			})
		}
	}
	wg.Wait()
	if n := GetSharingStats().Parses - before; n != 1 {
		t.Fatalf("parsed one file %d times", n)
	}
	changed := saved(right.uri, "package p\nvar Later int")
	edited := &overlay{uri: left.uri, content: changed.content, hash: changed.hash}
	broken := saved(left.uri, "package p\nfunc Broken(")
	for _, fh := range []file.Handle{edited, changed, left, broken, right} {
		got, err := snapshot(a, fh).Symbols(ctx, "p")
		if err != nil {
			t.Fatal(err)
		}
		want, err := a.parseCache.symbolPackage(ctx, []file.Handle{fh})
		if err != nil || !bytes.Equal(got[0].Encode(), want.Encode()) {
			t.Fatalf("symbols for %s = %v, want %v (%v)", fh.URI(), got, want, err)
		}
	}
	unreadable := *left
	unreadable.err = errors.New("unreadable")
	if _, err := snapshot(a, &unreadable).Symbols(ctx, "p"); !errors.Is(err, unreadable.err) {
		t.Fatalf("failed read reused cached symbols: %v", err)
	}
}

func TestSharedFileSymbolsHints(t *testing.T) {
	defer SetSharing(SharingEnabled())
	SetSharing(true)
	ctx := t.Context()
	c := New(nil)
	session := NewSession(ctx, c)
	defer session.Shutdown(ctx)

	// Both declarations have SHA-256 prefix d9da. Lookups that race
	// with a slot replacement must still compare the entire digest.
	saved := func(name string) *diskFile {
		data := []byte("package p\nvar " + name + " int\n")
		return &diskFile{uri: "file:///p.go", content: data, hash: file.HashOf(data)}
	}
	left, right := saved("N15"), saved("N36")
	slot := &c.symbols.hints()[0xdad9]
	check := func(f *diskFile, name string) {
		t.Helper()
		got, err := c.symbols.lookup(ctx, session.parseCache, f)
		if err != nil || len(got) != 1 || got[0].Name != name {
			t.Fatalf("want %s, got %v, %v", name, got, err)
		}
	}
	before := GetSharingStats().Parses
	check(left, "N15")
	check(right, "N36")
	entry, ok := c.symbols.recent.Get(right.hash)
	if !ok || slot.Load() == nil || slot.Load().Value() != entry {
		t.Fatal("second table did not occupy the shared hint slot")
	}
	check(left, "N15") // collision, still present in the LRU
	slot.Store(new(weak.Pointer[fileSymbolTable]))
	check(right, "N36") // collected hint
	if n := GetSharingStats().Parses - before; n != 2 {
		t.Fatalf("got %d parses, want 2", n)
	}
	// Keep the table alive while discarding the LRU. A live hint
	// should still return the original immutable declarations.
	ref := weak.Make(entry)
	slot.Store(&ref)
	c.symbols.recent = newFileSymbols().recent
	check(right, "N36")
	runtime.KeepAlive(entry)
	if n := GetSharingStats().Parses - before; n != 2 {
		t.Fatalf("parsed again despite a live hint: %d parses", n)
	}
}

func (h *symbolFileCounter) Identity() file.Identity {
	h.identities.Add(1)
	return h.Handle.Identity()
}

func (h *symbolFileCounter) Content() ([]byte, error) {
	h.reads.Add(1)
	return h.Handle.Content()
}

func TestSharedSymbolsSnapshot(t *testing.T) {
	defer SetSharing(SharingEnabled())
	SetSharing(true)
	t.Run("file index", func(t *testing.T) { checkSnapshotSymbols(t, true) })
	t.Run("package index", func(t *testing.T) { checkSnapshotSymbols(t, false) })
}

func checkSnapshotSymbols(t *testing.T, byFile bool) {
	cache := newParseCache(0)
	defer cache.stop()
	if byFile {
		cache.symbols = newFileSymbols()
	}
	const uri = protocol.DocumentURI("file:///p.go")
	pkg := &metadata.Package{ID: "p", PkgPath: "p", GoFiles: []protocol.DocumentURI{uri}}
	metadataFor := func(mp *metadata.Package) *metadata.Graph {
		return &metadata.Graph{Packages: map[PackageID]*metadata.Package{mp.ID: mp}}
	}
	snapshot := func(fh file.Handle) *Snapshot {
		files := newFileMap()
		t.Cleanup(files.destroy)
		files.set(uri, fh)
		return &Snapshot{view: &View{parseCache: cache}, meta: metadataFor(pkg), files: files}
	}
	saved := &symbolFileCounter{Handle: makeFakeFileHandle(uri, []byte("package p; var Saved int"))}
	s := snapshot(saved)
	first, err := s.Symbols(t.Context(), pkg.ID)
	if err != nil {
		t.Fatal(err)
	}
	accesses := func() int64 { return saved.reads.Load() + saved.identities.Load() }
	before := accesses()
	if n := saved.identities.Load(); (n == 0) != byFile {
		t.Fatalf("file index %v, got %d package key identity reads", byFile, n)
	}
	again, err := s.Symbols(t.Context(), pkg.ID)
	if err != nil || before == 0 || accesses() != before || again[0] != first[0] {
		t.Fatalf("repeated search recomputed a live symbol table: %d -> %d reads, err %v", before, accesses(), err)
	}

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if got, err := s.Symbols(canceled, pkg.ID); got != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled search returned %v, %v", got, err)
	}

	// An edit can produce a new snapshot with the very same metadata.
	edit := []byte("package p; var Typing int")
	next := snapshot(&overlay{uri: uri, content: edit, hash: file.HashOf(edit)})
	got, err := next.Symbols(t.Context(), pkg.ID)
	if err != nil || got[0].Symbols[0][0].Name != "Typing" || first[0].Symbols[0][0].Name != "Saved" {
		t.Fatalf("cross-snapshot symbols: %v, %v", got, err)
	}

	// Within one snapshot, a metadata load can change the set of files.
	other := protocol.DocumentURI("file:///q.go")
	s.files.set(other, makeFakeFileHandle(other, []byte("package p; var Extra int")))
	s.meta = metadataFor(&metadata.Package{ID: pkg.ID, PkgPath: "p", GoFiles: []protocol.DocumentURI{other}})
	got, err = s.Symbols(t.Context(), pkg.ID)
	if err != nil || got[0].Files[0] != other || got[0].Symbols[0][0].Name != "Extra" {
		t.Fatalf("wrong symbols after metadata change: %v, %v", got, err)
	}
	runtime.KeepAlive(first)
}

func TestSharedSymbolsReuseCleanDiskSyntax(t *testing.T) {
	skipIfNoParseCache(t)
	defer SetSharing(sharing.enabled.Load())
	SetSharing(true)
	ctx := t.Context()
	cache := New(nil)
	writer, reader := NewSession(ctx, cache), NewSession(ctx, cache)
	defer reader.Shutdown(ctx)

	saved := func(src string) *diskFile {
		data := []byte(src)
		return &diskFile{uri: "file:///p.go", content: data, hash: file.HashOf(data)}
	}
	disk := saved("package p\r\n//line other.go:200\r\n/* 🐝 */ type T struct { S /* tag */; V int }\r\nfunc (*T) F() {}\r\n")
	broken := saved("package p\nfunc Broken(\n")
	broken.uri = "file:///broken.go"
	files, err := writer.parseCache.parseFiles(ctx, token.NewFileSet(), parsego.Full, false, disk, broken)
	if err != nil {
		t.Fatal(err)
	}
	if files[0].ParseErr != nil || files[1].ParseErr == nil {
		t.Fatal("invalid parse fixtures")
	}
	check := func(fh file.Handle, wantParses int64) {
		t.Helper()
		SetSharing(false)
		control := newParseCache(0)
		defer control.stop()
		want, err := control.symbolPackage(ctx, []file.Handle{fh})
		if err != nil {
			t.Fatal(err)
		}
		SetSharing(true)
		before := GetSharingStats()
		got, err := reader.parseCache.symbolPackage(ctx, []file.Handle{fh})
		if err != nil || !bytes.Equal(got.Encode(), want.Encode()) {
			t.Fatalf("got %v, %v, want %v", got, err, want)
		}
		after := GetSharingStats()
		if n := after.Parses - before.Parses; n != wantParses || after.ParseHits-before.ParseHits != 1-wantParses {
			t.Fatalf("got %d new parses and %d hits, want %d new parses", n, after.ParseHits-before.ParseHits, wantParses)
		}
	}
	check(disk, 0)
	check(broken, 1)
	check(saved("package p\nvar Replace int\n"), 1)
	check(&overlay{uri: disk.uri, content: disk.content, hash: disk.hash}, 1)
	other := *disk
	other.uri = "file:///copy.go"
	check(&other, 1)
	writer.Shutdown(ctx)
	check(disk, 1) // symbol lookup must not keep the parse alive
}

func TestSharedSymbolsDropSyntax(t *testing.T) {
	skipIfNoParseCache(t)
	previous := sharing.enabled.Load()
	defer SetSharing(previous)
	const text = "package p\r\n" +
		"func Before() {\r\n println(\"🧭\")\r\n}\r\n" +
		"/* 🧭 */ type T struct { Field int; Nested struct { Value string } }\r\n" +
		"func (*T) Method() {}\r\n"
	src := []byte(text)
	files := []file.Handle{
		&diskFile{uri: "file:///a.go", content: src, hash: file.HashOf(src)},
		makeFakeFileHandle("file:///b.go", []byte("package p\ntype I interface { M() }\n")),
		makeFakeFileHandle("file:///broken.go", []byte("package p\nvar Last =\n")),
	}
	SetSharing(false)
	original := newParseCache(0)
	defer original.stop()
	want, err := original.symbolPackage(t.Context(), files)
	if err != nil {
		t.Fatal(err)
	}
	if len(want.Symbols) != len(files) || len(want.Symbols[0]) < 5 || len(want.Symbols[2]) == 0 {
		t.Fatal("incomplete reference symbol table")
	}

	SetSharing(true)
	cache := New(nil)
	s := NewSession(t.Context(), cache)
	defer s.Shutdown(t.Context())
	got, err := s.parseCache.symbolPackage(t.Context(), files)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got.Encode(), want.Encode()) {
		t.Fatalf("symbol names, kinds, or ranges changed: got %v, want %v", got, want)
	}
	if len(cache.diskParses.Stats()) != 0 {
		t.Fatal("search retained shared syntax")
	}
	s.parseCache.mu.Lock()
	n := len(s.parseCache.m)
	s.parseCache.mu.Unlock()
	if n != 0 {
		t.Fatalf("search left %d files in the session parse cache", n)
	}

	failure := errors.New("unreadable symbol file")
	files[1] = &diskFile{uri: "file:///b.go", err: failure}
	if partial, err := s.parseCache.symbolPackage(t.Context(), files); partial != nil || !errors.Is(err, failure) {
		t.Fatalf("unreadable file returned %v, %v", partial, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if partial, err := s.parseCache.symbolPackage(ctx, files); partial != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled search returned %v, %v", partial, err)
	}
}
