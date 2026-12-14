package cache

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"golang.org/x/tools/gopls/internal/file"
)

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
