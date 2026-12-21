// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package cache

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"golang.org/x/tools/gopls/internal/cache/symbols"
	"golang.org/x/tools/gopls/internal/protocol"
	"golang.org/x/tools/gopls/internal/settings"
	"golang.org/x/tools/internal/gocommand"
	"golang.org/x/tools/internal/testenv"
)

func requireListToolchain(t *testing.T, env *GoEnv) {
	t.Helper()
	version := gocommand.ParseGoVersionOutput(env.GoVersionOutput)
	if version != "go1.27.4" && version != "go1.27.5" {
		t.Skipf("initial list reuse requires Go 1.27.4 or 1.27.5, got %s", version)
	}
}

func requireSiblingListRoot(t *testing.T, root protocol.DocumentURI) {
	t.Helper()
	if path := root.Path(); strings.ContainsAny(path, "@:=\n\r") || strings.Contains(path, "...") {
		t.Skip("temporary directory cannot be used in a relocatable module query")
	}
}

func TestInitialListHandoff(t *testing.T) {
	testenv.NeedsTool(t, "go")
	defer SetSharing(SharingEnabled())
	SetSharing(true)
	t.Setenv("GOPACKAGESDRIVER", "off")
	t.Setenv("GOWORK", "off")
	root := protocol.URIFromPath(writeFiles(t, map[string]string{
		"go.mod":    "module example.com/m\ngo 1.26\n",
		"p.go":      "package p\nimport _ \"embed\"\n//go:embed data\nvar E string\n",
		"data":      "Hello, world\n",
		"p_test.go": "package p\nvar S = E\n",
	}))
	ctx := t.Context()
	opts := settings.DefaultOptions()
	opts.Env = map[string]string{"CGO_ENABLED": "0", "GOFLAGS": "-mod=readonly", "GOENV": "off", "GOEXPERIMENT": "", "GOTOOLCHAIN": "local", "GOPROXY": "off"}
	opts.BuildFlags = []string{"-mod=readonly"}
	env, err := FetchGoEnv(ctx, root, opts)
	if err != nil {
		t.Fatal(err)
	}
	requireListToolchain(t, env)
	c := New(nil)
	var calls atomic.Int32
	var generation atomic.Uint32
	var uncertain, moving atomic.Bool
	var fence atomic.Uint32
	c.SetSourceVerifier(func(_ context.Context, dir, sdk, mod string) ([32]byte, [32]byte, bool) {
		calls.Add(1)
		if dir != root.Path() || sdk != env.GOROOT || mod != env.GOMODCACHE {
			t.Error("wrong tree passed to verifier")
		}
		if moving.Load() {
			fence.Add(1)
		}
		return [32]byte{byte(generation.Load())}, [32]byte{byte(fence.Load())}, !uncertain.Load()
	})
	open := func(wantLoad bool) *Snapshot {
		t.Helper()
		before := sharing.loads.Load()
		session := NewSession(ctx, c)
		t.Cleanup(func() { session.Shutdown(context.Background()) })
		_, s, release, err := session.NewView(ctx, &Folder{Dir: root, Name: "test", Env: *env, Options: opts})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(release)
		s.AwaitInitialized(ctx)
		if !s.CleanInitialSources() {
			t.Fatalf("expected clean load: %v", s.InitializationError())
		}
		if delta := sharing.loads.Load() - before; (delta != 0) != wantLoad {
			t.Fatalf("new lists = %d, want load = %t (verification calls = %d)", delta, wantLoad, calls.Load())
		}
		return s
	}
	donor := open(true)
	file, err := donor.ReadFile(ctx, protocol.URIFromPath(filepath.Join(root.Path(), "p.go")))
	if err != nil {
		t.Fatal(err)
	}
	table, ok := c.symbols.recent.Get(file.Identity().Hash)
	if !ok || len(table.data) != 1 || table.data[0].Name != "E" {
		t.Fatalf("initial symbol table = %v, found = %t", table, ok)
	}
	fence.Add(1) // No input changed since publication.
	consumer := open(false)
	checkDeferredSymbols(t, c, donor, consumer)
	packages, err := consumer.Symbols(ctx, "example.com/m")
	if err != nil || len(packages) != 1 || len(packages[0].Symbols) != 1 ||
		len(packages[0].Symbols[0]) != 1 || &packages[0].Symbols[0][0] != &table.data[0] {
		t.Fatalf("second view did not reuse the saved declaration table: %v", err)
	}
	if calls.Load() != 3 || donor.MetadataGraph() == consumer.MetadataGraph() {
		t.Fatalf("want independent graphs, three verification calls, got %d", calls.Load())
	}
	open(true) // The handoff can be taken only once.
	if err := os.WriteFile(filepath.Join(root.Path(), "new.go"), []byte("package p\n"), 0600); err != nil {
		t.Fatal(err)
	}
	generation.Add(1)
	after := open(true)
	if len(after.MetadataGraph().ForFile[protocol.URIFromPath(filepath.Join(root.Path(), "new.go"))]) == 0 {
		t.Fatal("missed new source")
	}
	uncertain.Store(true)
	open(true)
	uncertain.Store(false)
	generation.Add(1)
	moving.Store(true)
	open(true)
	moving.Store(false)
	open(true)
	opts = opts.Clone()
	opts.Env["GOMAXPROCS"] = "2"
	open(true)
}

// Both snapshots need complete file maps for watches even when no
// request has asked for a dependency's symbols.
func checkDeferredSymbols(t *testing.T, c *Cache, first, second *Snapshot) {
	t.Helper()
	for _, s := range []*Snapshot{first, second} {
		dep := s.MetadataGraph().Packages["embed"]
		if dep == nil || len(dep.CompiledGoFiles) == 0 {
			t.Fatal("missing source for embed")
		}
		for _, uri := range dep.CompiledGoFiles {
			s.mu.Lock()
			fh, ok := s.files.get(uri)
			s.mu.Unlock()
			if !ok || fh == nil {
				t.Fatalf("%v missing from the initial file map", uri)
			}
			if _, ok := c.symbols.recent.Get(fh.Identity().Hash); ok {
				t.Fatalf("%v was indexed before a symbol query", uri)
			}
		}
	}

	lookup := func(s *Snapshot) *symbols.Symbol {
		t.Helper()
		pkgs, err := s.Symbols(t.Context(), "embed")
		if err != nil || len(pkgs) != 1 {
			t.Fatalf("Symbols(embed) returned %d packages, error %v", len(pkgs), err)
		}
		for _, table := range pkgs[0].Symbols {
			for i := range table {
				if table[i].Name == "FS" {
					return &table[i]
				}
			}
		}
		t.Fatal("missing embed.FS")
		return nil
	}
	if lookup(first) != lookup(second) {
		t.Error("another view rebuilt the external declaration table")
	}
}

func TestInitialListCoverage(t *testing.T) {
	base := t.TempDir()
	key := listKey{
		root: filepath.Join(base, "module"), sdk: filepath.Join(base, "sdk"), modcache: filepath.Join(base, "cache"),
	}
	for _, root := range []string{key.root, key.sdk, key.modcache} {
		if !key.contains(root) || !key.contains(filepath.Join(root, "sub", "p.go")) {
			t.Errorf("missing valid inputs in %s", root)
		}
		for _, path := range []string{
			root + "2", root + filepath.FromSlash("/sub/../f.go"),
			root + filepath.FromSlash("/../outside.go"), "p.go", "",
		} {
			if key.contains(path) {
				t.Errorf("accepted unverified path %q", path)
			}
		}
	}
}

func TestInitialListShutdown(t *testing.T) {
	var lists initialLists
	a, b := new(View), new(View)
	key := listKey{root: "a"}
	lists.put(a, key, nil, listInventory{})
	lists.forget(a)
	lists.put(a, key, nil, listInventory{})
	if len(lists.byRoot) != 0 {
		t.Fatal("retained a closed donor")
	}
	lists.put(b, key, nil, listInventory{})
	lists.forget(a)
	if lists.byRoot[key.root].owner != b {
		t.Fatal("closing an old view dropped another donor")
	}
}
