package cache

import (
	"context"
	"go/parser"
	"go/token"
	"reflect"
	"sync"
	"testing"

	"golang.org/x/tools/gopls/internal/cache/parsego"
	"golang.org/x/tools/gopls/internal/file"
	"golang.org/x/tools/gopls/internal/protocol"
	"golang.org/x/tools/gopls/internal/util/memoize"
)

// Sharing disk syntax must not couple the two sessions' overlays, their
// file sets, or the lifetimes of their local cache entries.
func TestSessionsShareDiskParses(t *testing.T) {
	skipIfNoParseCache(t)
	previous := sharing.enabled.Load()
	SetSharing(true)
	defer SetSharing(previous)
	cache := New(nil)
	ctx := context.Background()
	start := func(parent *Cache) *Session {
		s := NewSession(ctx, parent)
		t.Cleanup(func() { s.Shutdown(ctx) })
		return s
	}
	first, second := start(cache), start(cache)
	const uri protocol.DocumentURI = "file:///p.go"
	disk := func(name protocol.DocumentURI, text string) *diskFile {
		data := []byte(text)
		return &diskFile{uri: name, content: data, hash: file.HashOf(data)}
	}
	const original = "package p\nfunc F() int { return 1 }\n"
	parse := func(s *Session, fh file.Handle, purge bool) *parsego.File {
		t.Helper()
		set := token.NewFileSet()
		fs, err := s.parseCache.parseFiles(ctx, set, parsego.Full, purge, fh)
		if err != nil {
			t.Fatal(err)
		}
		if len(fs) != 1 || fs[0].URI != fh.URI() || set.File(fs[0].File.Pos()) != fs[0].Tok {
			t.Fatal("missing or misplaced file")
		}
		return fs[0]
	}
	pgf := parse(first, disk(uri, original), false)
	before := GetSharingStats()
	if parse(second, disk(uri, original), false) != pgf {
		t.Fatal("identical saved files were parsed twice")
	}
	if after := GetSharingStats(); after.ParseHits != before.ParseHits+1 || after.Parses != before.Parses {
		t.Fatal("a disk parse hit was not accounted for")
	}
	if parse(start(New(nil)), disk(uri, original), false) == pgf {
		t.Fatal("different engines shared a parse")
	}
	if parse(start(cache), disk("file:///alias.go", original), false) == pgf {
		t.Fatal("different URI reused syntax")
	}
	if parse(first, disk(uri, original), true) == pgf {
		t.Fatal("purged mode reused full syntax")
	}
	if parse(first, disk(uri, "package p\nconst C=2\n"), false) == pgf {
		t.Fatal("changed disk content reused old syntax")
	}
	if parse(start(cache), disk(uri, original), false) != pgf {
		t.Fatal("replacement dropped the other session's result")
	}
	if parse(first, &overlay{uri: uri, content: []byte(original), hash: file.HashOf([]byte(original))}, false) == pgf {
		t.Fatal("a private file imported a disk promise")
	}
	if parse(second, disk(uri, original), false) != pgf {
		t.Fatal("private edit displaced the saved parse")
	}
	SetSharing(false)
	if parse(start(cache), disk(uri, original), false) == pgf {
		t.Fatal("disk sharing active when disabled")
	}
}

func TestSharedParseLifetime(t *testing.T) {
	skipIfNoParseCache(t)
	var store memoize.Store
	first, second := newParseCache(0), newParseCache(0)
	first.disk, second.disk = &store, &store
	count := func(want int) {
		t.Helper()
		if got := store.Stats()[reflect.TypeOf(diskParseKey{})]; got != want {
			t.Fatalf("shared parses = %d, want %d", got, want)
		}
	}
	parse := func(c *parseCache, mode parser.Mode, text string) *parsego.File {
		t.Helper()
		data := []byte(text)
		fh := &diskFile{uri: "file:///p.go", content: data, hash: file.HashOf(data)}
		fs, err := c.parseFiles(t.Context(), token.NewFileSet(), mode, false, fh)
		if err != nil {
			t.Fatal(err)
		}
		return fs[0]
	}
	const src = "package p\nvar A = 1"
	original := parse(first, parsego.Full, src)
	parse(second, parsego.Full, src)
	count(1)
	parse(first, parsego.Full, "package p\nvar B = 2")
	count(2)
	parse(first, parsego.Full, src)
	count(1)
	parse(first, parsego.Header, src)
	count(2)
	if _, err := first.startParse(parsego.Full, false, dummyFileHandles(parseCacheMinFiles)...); err != nil {
		t.Fatal(err)
	}
	first.gcOnce()
	count(1)
	first.stop()
	if parse(second, parsego.Full, src) != original {
		t.Fatal("lost the surviving session's parse")
	}
	second.stop()
	count(0)
	// A snapshot draining after stop can still parse locally.
	parse(second, parsego.Full, "package p\nvar C = 3")
	count(0)
}

func TestConcurrentDiskParses(t *testing.T) {
	skipIfNoParseCache(t)
	var store memoize.Store
	const n = 8
	var files [n]*parsego.File
	data := []byte("package p\nfunc f() int { a := 1; return a }")
	var wg sync.WaitGroup
	for i := range files {
		c := newParseCache(0)
		c.disk = &store
		t.Cleanup(c.stop)
		wg.Go(func() {
			fh := &diskFile{uri: "file:///p.go", content: data, hash: file.HashOf(data)}
			fs, err := c.parseFiles(t.Context(), token.NewFileSet(), parsego.Full, false, fh)
			if err != nil {
				t.Error(err)
				return
			}
			fs[0].Resolve()
			files[i] = fs[0]
		})
	}
	wg.Wait()
	for _, f := range files {
		if f == nil || f != files[0] {
			t.Fatal("independent sessions parsed the same version twice")
		}
	}
}
