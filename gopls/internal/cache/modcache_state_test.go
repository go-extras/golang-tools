// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package cache

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/tools/internal/modindex"
)

// A view's module cache index is built when the view first asks for it,
// not when the view is created.
func TestModcacheStateBuildsOnFirstUse(t *testing.T) {
	gomodcache := t.TempDir()
	pkg := filepath.Join(gomodcache, "example.com", "m@v1.0.0", "p")
	if err := os.MkdirAll(pkg, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkg, "p.go"), []byte("package p\n\nfunc Exported() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	saved := modindex.IndexDir
	modindex.IndexDir = t.TempDir()
	t.Cleanup(func() { modindex.IndexDir = saved })

	states := []*modcacheState{newModcacheState(gomodcache), newModcacheState(gomodcache)}
	for _, state := range states {
		defer state.stopTimer()
	}
	// Creating the states starts no build, so no index is ever written.
	time.Sleep(100 * time.Millisecond)
	if _, err := modindex.Read(gomodcache); !os.IsNotExist(err) {
		t.Fatalf("index read before first use: %v", err)
	}

	states[0].getIndex()
	// Wait until the first view's refresh has stored the index it built.
	deadline := time.Now().Add(30 * time.Second)
	for {
		states[0].mu.Lock()
		index := states[0].index
		states[0].mu.Unlock()
		if index != nil {
			if len(index.Entries) != 1 || index.Entries[0].ImportPath != "example.com/m/p" {
				t.Fatalf("index entries = %+v", index.Entries)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no index after first use")
		}
		time.Sleep(20 * time.Millisecond)
	}
	// The second view reads the index the first one wrote. Consume its
	// refresh first so that no build outlives the test.
	states[1].refreshOnce.Do(func() {})
	if index, err := states[1].getIndex(); err != nil || len(index.Entries) != 1 {
		t.Fatalf("second view: %v, %v", index, err)
	}
}
