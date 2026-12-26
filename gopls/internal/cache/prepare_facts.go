// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package cache

import (
	"context"
	"time"

	"golang.org/x/tools/gopls/internal/cache/metadata"
)

// A module name predicts demand for facts. It is never a cache key. The
// usual analysis driver checks each package and dependency before reuse.
// All fields are guarded by initialLists.mu.
type factGroup struct {
	editors   map[*View]bool
	attempted bool
	cancel    context.CancelFunc
}

func (g *factGroup) multipleRoots() bool {
	var first *View
	for v := range g.editors {
		if first != nil && first.root != v.root {
			return true
		}
		first = v
	}
	return false
}

// A group gets one attempt while its editors remain connected. Never queue
// background work behind another module or restart it after a canceled edit.
func (l *initialLists) joinFacts(ctx context.Context, v *View, module string) (context.Context, func()) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if v.listClosed || ctx.Err() != nil {
		return nil, nil
	}
	if l.facts == nil {
		l.facts = make(map[string]*factGroup)
	}
	g := l.facts[module]
	if g == nil {
		g = &factGroup{editors: make(map[*View]bool)}
		l.facts[module] = g
	}
	g.editors[v] = true
	if g.attempted || l.preparing || !g.multipleRoots() {
		return nil, nil
	}
	g.attempted = true
	l.preparing = true
	// A large graph may exceed the useful window before the first edits.
	// Give up speculative work even if no editor changes its snapshot.
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	g.cancel = cancel
	return ctx, func() {
		cancel()
		l.mu.Lock()
		g.cancel = nil
		l.preparing = false
		l.mu.Unlock()
	}
}

func (l *initialLists) forgetFacts(v *View) {
	for path, g := range l.facts {
		if !g.editors[v] {
			continue
		}
		delete(g.editors, v)
		if g.cancel != nil && !g.multipleRoots() {
			g.cancel()
		}
		if len(g.editors) == 0 {
			delete(l.facts, path)
		}
	}
}

// PrepareDependencyFacts starts an optional background pass when editors
// open separate copies of the same clean module before opening any files.
// It never stores or publishes a diagnostic report for the editor.
// The caller passes the immutable result of WorkspaceMetadata.
func (s *Snapshot) PrepareDependencyFacts(workspace []*metadata.Package) {
	if run := s.dependencyTask(workspace); run != nil {
		go run()
	}
}

func (s *Snapshot) dependencyTask(workspace []*metadata.Package) func() {
	l := s.view.initialLists
	if l == nil || !s.view.handsOverLists() || !sharing.enabled.Load() || !s.CleanInitialModule() || len(s.Overlays()) != 0 {
		return nil
	}
	var module string
	for _, mp := range workspace {
		if m := mp.Module; m != nil && m.Main && m.Dir == s.view.root.Path() {
			module = m.Path
			break
		}
	}
	if module == "" {
		return nil
	}
	ctx, finish := l.joinFacts(s.BackgroundContext(), s.view, module)
	if finish == nil {
		return nil
	}
	release := s.Acquire()
	return func() {
		defer release()
		defer finish()
		// Only imports of ordinary packages need facts. Exclude test variants
		// and packages that no other package in the workspace imports.
		graph := s.MetadataGraph()
		deps := make(map[PackageID]bool)
		var ids []PackageID
		for _, mp := range workspace {
			if ctx.Err() != nil {
				return
			}
			if mp.ForTest != "" {
				continue
			}
			for _, id := range mp.DepsByPkgPath {
				if deps[id] {
					continue
				}
				deps[id] = true
				if dep := graph.Packages[id]; dep != nil && dep.ForTest == "" {
					ids = append(ids, id)
				}
			}
		}
		if len(ids) > 0 {
			_, _ = s.analyze(ctx, ids, nil, nil)
		}
	}
}
