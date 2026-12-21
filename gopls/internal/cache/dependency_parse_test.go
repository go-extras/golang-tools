// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package cache

import (
	"crypto/rand"
	"go/parser"
	"go/token"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/gopls/internal/cache/parsego"
	"golang.org/x/tools/gopls/internal/file"
	"golang.org/x/tools/gopls/internal/protocol"
	"golang.org/x/tools/gopls/internal/util/memoize"
)

func TestDependencyAnalysisReleasesSyntax(t *testing.T) {
	skipIfNoParseCache(t)
	defer SetSharing(SharingEnabled())
	SetSharing(true)
	var store memoize.Store
	c := newParseCache(time.Hour)
	c.disk = &store
	t.Cleanup(c.stop)

	root := protocol.URIFromPath(t.TempDir())
	uri := protocol.URIFromPath(filepath.Join(root.Path(), "p.go"))
	src := []byte("package p; const X = 1")
	disk := &diskFile{uri: uri, content: src, hash: file.HashOf(src)}
	key := diskParseKey{parseKey{uri: uri, mode: parsego.Full}, disk.hash}
	for _, transient := range []bool{false, true} {
		id := PackageID("example.test/analysis-" + rand.Text())
		ph := sharedTestHandle(t, root, uri, id, "p", src, nil)
		ph.localInputs.goFiles[0], ph.localInputs.compiledGoFiles[0] = disk, disk
		ph.shareable = false
		batch := newTypeCheckBatch(c, false)
		batch.addHandles(map[PackageID]*packageHandle{id: ph})
		a := &analysis.Analyzer{Name: "checksyntax", Run: func(pass *analysis.Pass) (any, error) {
			f, ok := store.Cached(key).(*parsego.File)
			if !ok || f.File != pass.Files[0] {
				t.Error("lost the parse before the analyzer finished")
			}
			return nil, nil
		}}
		node := &analysisNode{ph: ph, batch: batch, analyzers: []*analysis.Analyzer{a},
			stableNames: map[*analysis.Analyzer]string{a: a.Name}}
		if transient {
			node.transientParses = c
		}
		summary, err := node.run(t.Context())
		if err != nil || !summary.Compiles || summary.Actions[a.Name] == nil {
			t.Fatalf("analysis failed: %v, %v", summary, err)
		}
		if retained := store.Cached(key) != nil; retained == transient {
			t.Fatalf("transient=%t, retained=%t", transient, retained)
		}
	}
}

func TestDependencyParseOwnership(t *testing.T) {
	skipIfNoParseCache(t)
	var store memoize.Store
	c, peer := newParseCache(time.Hour), newParseCache(time.Hour)
	c.disk, peer.disk = &store, &store
	t.Cleanup(c.stop)
	t.Cleanup(peer.stop)
	const uri protocol.DocumentURI = "file:///p.go"
	parse := func(c *parseCache, fh file.Handle, mode parser.Mode) *parsego.File {
		t.Helper()
		files, err := c.parseFiles(t.Context(), token.NewFileSet(), mode, false, fh)
		if err != nil {
			t.Fatal(err)
		}
		return files[0]
	}
	src := []byte("package p; const X = 1")
	disk := &diskFile{uri: uri, content: src, hash: file.HashOf(src)}
	old := parse(c, disk, parsego.Full)
	header := parse(c, disk, parsego.Header)
	if parse(peer, disk, parsego.Full) != old {
		t.Fatal("expected a shared disk parse")
	}
	c.releaseDiskFiles([]*parsego.File{old, old})
	if parse(peer, disk, parsego.Full) != old || parse(c, disk, parsego.Header) != header {
		t.Fatal("eviction crossed sessions or parse modes")
	}

	changed := []byte("package p; const X = 2")
	newer := &diskFile{uri: uri, content: changed, hash: file.HashOf(changed)}
	current := parse(c, newer, parsego.Full)
	c.releaseDiskFiles([]*parsego.File{old})
	if parse(c, newer, parsego.Full) != current {
		t.Fatal("an earlier analysis evicted a newer parse")
	}

	edit := &overlay{uri: uri, content: src, hash: file.HashOf(src)}
	buffer := parse(c, edit, parsego.Full)
	c.releaseDiskFiles([]*parsego.File{old, current, buffer})
	if parse(c, edit, parsego.Full) != buffer {
		t.Fatal("evicted an editor overlay")
	}
}

// A closed package already has a reusable core. Its disk parse should
// not keep the syntax alive after the core itself is evicted.
func TestClosedSharedPackageReleasesDiskParse(t *testing.T) {
	skipIfNoParseCache(t)
	defer SetSharing(SharingEnabled())
	for _, tc := range []struct {
		name                               string
		enabled, shareable, open, retained bool
	}{
		{"closed", true, true, false, false},
		{"open", true, true, true, true},
		{"private", true, false, false, true},
		{"standalone", false, true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			SetSharing(tc.enabled)
			var store memoize.Store
			c := newParseCache(time.Hour)
			c.disk = &store
			t.Cleanup(c.stop)
			id := PackageID("example.test/syntax-" + rand.Text())
			src := []byte("package p; const X = 1")
			check := func() (*Package, diskParseKey) {
				t.Helper()
				root := protocol.URIFromPath(t.TempDir())
				uri := protocol.URIFromPath(filepath.Join(root.Path(), "p.go"))
				disk := &diskFile{uri: uri, content: src, hash: file.HashOf(src)}
				ph := sharedTestHandle(t, root, uri, id, "p", src, nil)
				ph.localInputs.goFiles[0], ph.localInputs.compiledGoFiles[0] = disk, disk
				ph.isOpen, ph.shareable = tc.open, tc.shareable
				batch := newTypeCheckBatch(c, false)
				batch.addHandles(map[PackageID]*packageHandle{id: ph})
				pkg, err := batch.getPackage(t.Context(), ph)
				if err != nil {
					t.Fatal(err)
				}
				obj := pkg.Types().Scope().Lookup("X")
				if obj == nil || pkg.FileSet().Position(obj.Pos()).Filename != uri.Path() || pkg.CompiledGoFiles()[0].URI != uri {
					t.Fatalf("wrong syntax or type position in %s", uri)
				}
				return pkg, diskParseKey{parseKey{uri: uri, mode: parsego.Full}, disk.hash}
			}
			first, key := check()
			if got := store.Cached(key) != nil; got != tc.retained {
				t.Errorf("retained disk parse = %t, want %t", got, tc.retained)
			}
			if !tc.retained {
				second, _ := check()
				if first.Types() != second.Types() {
					t.Fatal("sibling did not reuse the checked package")
				}
			}
		})
	}
}
