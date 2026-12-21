// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package cache

import (
	"context"
	"crypto/sha256"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"golang.org/x/tools/go/packages"
	"golang.org/x/tools/gopls/internal/util/pathutil"
	"golang.org/x/tools/internal/packagesinternal"
)

// initialLists hands the result of a clean module or workspace query from
// a live view to another. Only the read-only outputs of the built-in source
// driver are shared. Each consumer still constructs its own metadata graph,
// file handles, filters and diagnostics. A sibling module also needs
// a verified inventory and a relocated list.
// The same lock tracks editor lifetimes for optional analysis preparation.
type initialLists struct {
	read              func(context.Context, string, string) ([]byte, bool)
	verify, workspace listVerifier
	mu                sync.Mutex
	byRoot            map[string]initialList
	facts             map[string]*factGroup
	preparing         bool // at most one speculative analysis per cache
}

type initialList struct {
	owner     *View
	key       listKey
	packages  []*packages.Package
	inventory listInventory
}

type listKey struct {
	root, module, sdk, modcache, version string
	mode                                 packages.LoadMode
	workspace                            bool
	env, inputs                          [32]byte
}

// SetSourceVerifier configures initial module list handoffs before NewSession.
// A verifier must reject local replacements outside the fingerprinted trees.
func (c *Cache) SetSourceVerifier(verify func(context.Context, string, string, string) (inputs, fence [32]byte, ok bool)) {
	c.initialLists.read = nil
	if verify == nil {
		c.initialLists.verify = nil
		return
	}
	c.initialLists.verify = func(ctx context.Context, root, sdk, mod string) ([32]byte, [32]byte, listInventory, bool) {
		key, fence, ok := verify(ctx, root, sdk, mod)
		return key, fence, listInventory{}, ok
	}
}

func (l *initialLists) forget(v *View) {
	l.mu.Lock()
	defer l.mu.Unlock()
	v.listClosed = true
	l.forgetFacts(v)
	for root, list := range l.byRoot {
		if list.owner == v {
			delete(l.byRoot, root)
		}
	}
}

func (l *initialLists) take(v *View, key listKey) []*packages.Package {
	l.mu.Lock()
	defer l.mu.Unlock()
	list, ok := l.byRoot[key.root]
	if !ok || list.owner == v || v.listClosed {
		return nil
	}
	delete(l.byRoot, key.root)
	if list.key != key {
		return nil
	}
	return list.packages
}

func (l *initialLists) put(v *View, key listKey, pkgs []*packages.Package, inventory listInventory) {
	l.mu.Lock()
	defer l.mu.Unlock()
	// Hold at most one graph per checkout, and never keep a view alive
	// past shutdown, even if a canceled initialization returns late.
	if v.listClosed || len(l.byRoot) >= 16 {
		return
	}
	if l.byRoot == nil {
		l.byRoot = make(map[string]initialList)
	}
	l.byRoot[key.root] = initialList{v, key, pkgs, inventory}
}

// loadPackages returns the packages for this snapshot. If finish is
// non-nil, the caller must call it before releasing the load context.
func (s *Snapshot) loadPackages(cfg *packages.Config, query []string, scopes []loadScope) ([]*packages.Package, func(), error) {
	l := s.view.initialLists
	key, eligible := s.listKey(cfg, query, scopes)
	ctx := cfg.Context
	var fence [32]byte
	var inventory listInventory
	if eligible {
		key.inputs, fence, inventory, eligible = l.verifier(key)(ctx, key.root, key.sdk, key.modcache)
		if eligible && ctx.Err() == nil {
			// A workspace must qualify through its entire inventory.
			// Only the module protocol supports same-root transfers.
			if !key.workspace {
				if result := l.take(s.view, key); result != nil {
					return result, nil, nil
				}
			}
			if pkgs := l.fromSibling(ctx, s.view, key, inventory); pkgs != nil {
				// Don't chain relocations. Only a fresh load surrounded by
				// two matching checks can supply another checkout.
				if !key.workspace {
					l.put(s.view, key, pkgs, listInventory{})
				}
				return pkgs, nil, nil
			}
		}
	}
	pkgs, err := packages.Load(cfg, query...)
	sharing.loads.Add(1)
	sharing.loadedPackages.Add(int64(len(pkgs)))
	if eligible && err == nil && ctx.Err() == nil &&
		(!key.workspace || len(inventory.files) != 0) && key.clean(scopes, pkgs) && key.covers(pkgs) {
		list := initialList{s.view, key, pkgs, inventory}
		return pkgs, l.verifyHandoff(ctx, list, fence), nil
	}
	return pkgs, nil, err
}

// verifyHandoff overlaps the second source walk with building metadata and
// reading files. Only a later consumer needs this check. Publish nothing
// until both walks agree and the caller has joined the worker.
func (l *initialLists) verifyHandoff(ctx context.Context, list initialList, fence [32]byte) func() {
	key := list.key
	var done sync.WaitGroup
	var verified bool
	done.Go(func() {
		after, end, again, ok := l.verifier(key)(ctx, key.root, key.sdk, key.modcache)
		if !ok || key.inputs != after || fence != end {
			return
		}
		if again.external != list.inventory.external || !maps.Equal(again.files, list.inventory.files) {
			if key.workspace {
				return
			}
			list.inventory = listInventory{}
		}
		verified = true
	})
	return func() {
		done.Wait()
		if verified && ctx.Err() == nil {
			l.put(list.owner, key, list.packages, list.inventory)
		}
	}
}

func (s *Snapshot) listKey(cfg *packages.Config, query []string, scopes []loadScope) (listKey, bool) {
	v := s.view
	if v.initialLists == nil || !sharing.enabled.Load() || s.sequenceID != 0 || !cfg.Tests || len(cfg.Overlay) != 0 {
		return listKey{}, false
	}
	goenv := v.folder.Env
	version := v.GoVersionString()
	if goenv.EffectiveGOPACKAGESDRIVER != "" || (version != "go1.27.4" && version != "go1.27.5") {
		return listKey{}, false
	}
	key := listKey{
		root: cfg.Dir, mode: cfg.Mode,
		sdk: goenv.GOROOT, modcache: goenv.GOMODCACHE, version: version,
	}
	work, flags := "off", "-mod=readonly"
	switch v.typ {
	case GoModView:
		if v.initialLists.verify == nil || !slices.Equal(query, []string{filepath.Join(cfg.Dir, "..."), "builtin"}) ||
			len(scopes) != 2 || scopes[1] != packageLoadScope("builtin") {
			return listKey{}, false
		}
		mod, ok := scopes[0].(moduleLoadScope)
		if !ok || mod.dir != cfg.Dir || mod.modulePath == "" {
			return listKey{}, false
		}
		key.module = mod.modulePath
	case GoWorkView:
		if v.initialLists.workspace == nil || !key.ordinaryModule() {
			return listKey{}, false
		}
		modules, ok := workspaceModules(cfg.Dir, query, scopes)
		if !ok {
			return listKey{}, false
		}
		key.module, key.workspace = modules, true
		work, flags = filepath.Join(cfg.Dir, "go.work"), "-mod=vendor"
	default:
		return listKey{}, false
	}
	if !slices.Equal(cfg.BuildFlags, []string{flags}) {
		return listKey{}, false
	}
	// The driver passes the effective environment to the go command.
	// EnvSlice order is arbitrary and the last definition of each key wins.
	env := make(map[string]string)
	for _, entry := range cfg.Env {
		k, value, ok := strings.Cut(entry, "=")
		if !ok || k == "" || strings.IndexByte(entry, 0) >= 0 {
			return listKey{}, false
		}
		env[k] = value
	}
	if env["GOWORK"] != work || env["CGO_ENABLED"] != "0" || env["GOTOOLCHAIN"] != "local" ||
		env["GO111MODULE"] == "off" || env["GOFLAGS"] != flags || env["GOENV"] != "off" ||
		env["GOPROXY"] != "off" || env["GOEXPERIMENT"] != "" || env["GOCACHEPROG"] != "" {
		return listKey{}, false
	}
	if key.workspace {
		// This is the one environment value relative to the checkout.
		// Require its exact absolute value above before normalizing it.
		env["GOWORK"] = "go.work"
	}
	h := sha256.New()
	for _, name := range slices.Sorted(maps.Keys(env)) {
		h.Write([]byte(name + "=" + env[name] + "\x00"))
	}
	h.Sum(key.env[:0])
	return key, true
}

// Reject any dependency the proof cannot cover, including synthetic
// sources outside the named trees. buildMetadata discards test mains.
func (k listKey) covers(pkgs []*packages.Package) bool {
	seen := make(map[*packages.Package]bool)
	var visit func(*packages.Package) bool
	visit = func(pkg *packages.Package) bool {
		if seen[pkg] {
			return true
		}
		if len(seen) >= 8192 || len(pkg.Errors) > 0 || len(packagesinternal.GetDepsErrors(pkg)) > 0 ||
			!packagesinternal.FromSourceList(pkg) {
			return false
		}
		seen[pkg] = true
		if !isTestMain(pkg) {
			if !k.contains(pkg.Dir) {
				return false
			}
			for _, group := range [][]string{pkg.GoFiles, pkg.CompiledGoFiles, pkg.IgnoredFiles, pkg.OtherFiles, pkg.EmbedFiles} {
				for _, path := range group {
					if !k.contains(path) {
						return false
					}
				}
			}
			for mod := pkg.Module; mod != nil; mod = mod.Replace {
				if mod.Error != nil || mod.Dir != "" && !k.contains(mod.Dir) || mod.GoMod != "" && !k.contains(mod.GoMod) {
					return false
				}
			}
		}
		for _, dep := range pkg.Imports {
			if !visit(dep) {
				return false
			}
		}
		return true
	}
	for _, pkg := range pkgs {
		if !visit(pkg) {
			return false
		}
	}
	return true
}

func (k listKey) contains(path string) bool {
	if k.root == "" || k.sdk == "" || k.modcache == "" || !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return false
	}
	return pathutil.InDir(k.root, path) || pathutil.InDir(k.sdk, path) || pathutil.InDir(k.modcache, path)
}
