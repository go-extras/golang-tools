// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package cache

import (
	"context"
	"errors"
	"testing"

	"golang.org/x/tools/gopls/internal/cache/metadata"
	"golang.org/x/tools/gopls/internal/cache/typerefs"
	"golang.org/x/tools/gopls/internal/util/persistent"
)

func TestWarmHandleGraph(t *testing.T) {
	defer SetSharing(SharingEnabled())
	SetSharing(true)
	// app uses lib and shared. lib also uses shared.
	m := &metadata.Graph{Packages: make(map[PackageID]*metadata.Package)}
	s := &Snapshot{meta: m, view: &View{pkgIndex: typerefs.NewPackageIndex()}, packages: new(persistent.Map[PackageID, *packageHandle])}
	defer s.packages.Destroy()
	for _, id := range []PackageID{"app", "lib", "shared"} {
		mp := &metadata.Package{ID: id, PkgPath: PackagePath(id)}
		m.Packages[id] = mp
		s.packages.Set(id, &packageHandle{mp: mp, state: validKey}, nil)
	}
	m.Packages["app"].DepsByPkgPath = map[PackagePath]PackageID{"lib": "lib", "shared": "shared"}
	m.Packages["lib"].DepsByPkgPath = map[PackagePath]PackageID{"shared": "shared"}
	ids := []PackageID{"app", "lib", "app"}
	collect := func(want ...PackageID) map[PackageID]*handleNode {
		t.Helper()
		b := &packageHandleBuilder{s: s, nodes: make(map[typerefs.IndexID]*handleNode)}
		leaves, err := b.collect(t.Context(), m, ids)
		if err != nil {
			t.Fatal(err)
		}
		if len(leaves) != len(want) {
			t.Fatalf("got %d pending leaves, want %v", len(leaves), want)
		}
		for i, n := range leaves {
			if n.mp.ID != want[i] || n.ph != nil || n.unfinishedSuccs != 0 {
				t.Fatalf("bad pending leaf %s", n.mp.ID)
			}
		}
		graph := make(map[PackageID]*handleNode)
		for _, n := range b.nodes {
			graph[n.mp.ID] = n
		}
		return graph
	}
	graph := collect()
	if len(graph) != 3 || graph["app"].succs["shared"] != graph["lib"].succs["shared"] {
		t.Fatal("incomplete or duplicated dependency")
	}
	for id, n := range graph {
		ph, _ := s.packages.Get(id)
		if n.ph != ph || len(n.preds) != 0 {
			t.Errorf("cached node %s scheduled work", id)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := s.getPackageHandles(ctx, ids); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled graph returned %v", err)
	}
	// The invalidated lib must run before app, even if app has a key.
	s.packages.Set("lib", &packageHandle{mp: m.Packages["lib"], state: validLocalData}, nil)
	graph = collect("lib")
	if graph["app"].ph != nil || graph["app"].unfinishedSuccs != 1 || len(graph["lib"].preds) != 1 || graph["lib"].preds[0] != graph["app"] {
		t.Error("lost dependency on invalidated lib")
	}
	s.packages.Delete("shared")
	graph = collect("shared")
	if graph["app"].unfinishedSuccs != 2 || len(graph["shared"].preds) != 2 {
		t.Error("lost one use of a missing dependency")
	}
}
