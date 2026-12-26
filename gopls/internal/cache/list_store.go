// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package cache

import (
	"context"
	"crypto/sha256"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"golang.org/x/tools/go/packages"
	"golang.org/x/tools/gopls/internal/file"
	"golang.org/x/tools/gopls/internal/protocol"
	"golang.org/x/tools/gopls/internal/util/pathutil"
	"golang.org/x/tools/internal/packagesinternal"
)

// A listStore keeps the package lists of clean module loads by the content
// that decides them, not by directory. A later session uses a list again if
// its module has the same content, in any directory, also after the session
// that ran the go command has ended.
//
// The host of the engine describes the module, see [ListInputs]. The store
// itself checks the directories of the dependencies in the module cache. Like
// the go command, it takes the files in such a directory for immutable.
type listStore struct {
	mu      sync.Mutex
	lists   []*storedList // the last used one comes last
	flights []*listFlight
	private []listID // recent loads whose list only fits their own session
}

const (
	maxStoredLists    = 16
	maxStoredPackages = 1 << 15 // in all lists; about 90 MB
	maxListPackages   = 1 << 15
	maxPrivateLists   = 64
)

// ListInputs returns a digest of everything in the module at root and in the
// Go SDK that decides which packages the go command lists for the pattern
// root/... with tests, and with which files and imports. Two directories with
// the same digest have the same list, except for the path of the root. The
// result is false if there is no such digest.
//
// The digest does not cover directories that the directory filters exclude or
// whose name begins with a period.
type ListInputs func(ctx context.Context, root, sdk string) (digest [32]byte, ok bool)

type listID struct {
	module, sdk, modcache, version string
	mode                           packages.LoadMode
	env                            [32]byte
}

type storedList struct {
	id           listID
	inputs       [32]byte
	root         string
	packages     []*packages.Package
	count        int // packages including dependencies
	dependencies map[string]fs.FileInfo
}

// A listFlight is a load whose list can still become a stored one. The field
// private is set before done is closed.
type listFlight struct {
	id      listID
	inputs  func() ([32]byte, bool)
	done    chan struct{}
	private bool
}

// A ListSource connects the first load of a session with the stored lists.
type ListSource struct {
	store  *listStore
	inputs ListInputs
	shared bool

	mu       sync.Mutex
	loading  int  // loads that use the source
	loaded   bool // one of them has ended
	ended    bool // see EndLoads
	settled  bool
	lists    []*storedList
	flights  []*listFlight
	reused   bool                          // the session has a stored list
	outdated bool                          // the module has changed since the digests
	reported map[protocol.DocumentURI]bool // files that no longer need listOutdated
}

// NewListSource returns the source for one session. The digests of inputs
// describe the module before the session starts. If shared is set, sessions
// that start in the meantime wait for the list instead of loading it, too. The
// caller must call Settle in each case.
func (c *Cache) NewListSource(inputs ListInputs, shared bool) *ListSource {
	return &ListSource{store: &c.lists, inputs: inputs, shared: shared}
}

type listSourceKey struct{}

// WithListSource returns a context for NewSession.
func WithListSource(ctx context.Context, source *ListSource) context.Context {
	return context.WithValue(ctx, listSourceKey{}, source)
}

func listSourceOf(ctx context.Context) *ListSource {
	source, _ := ctx.Value(listSourceKey{}).(*ListSource)
	return source
}

// EndLoads reports whether the session has loaded its packages, and no such load
// is running. Later loads then no longer use the source. A caller that does not
// wait for the load itself needs this: only files that it looks at after
// EndLoads has returned true can show that nothing was written during the load.
func (l *ListSource) EndLoads() bool {
	if l == nil {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ended = l.ended || l.settled || l.loaded && l.loading == 0
	return l.ended
}

// begin reports whether a load can use the source. If so, the caller must call
// end after the load.
func (l *ListSource) begin() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.settled || l.ended {
		return false
	}
	l.loading++
	return true
}

func (l *ListSource) end() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.loading--
	l.loaded = true
}

// Settle ends the use of the source. If nothing was written to the module
// since the digests were taken, other sessions can use the lists. Later loads
// of the session always run the go command, because the digests no longer hold.
func (l *ListSource) Settle(untouched bool) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.settled {
		return
	}
	l.settled = true
	if untouched {
		for _, list := range l.lists {
			// A file that existed only during the load may be in the list.
			if list.filesExist() {
				l.store.put(list)
			}
		}
	}
	l.lists = nil
	l.store.land(l.flights)
	l.flights = nil
}

// Outdate ends the use of the source because files of the module are not the
// same as in the digests. The caller must then tell the session about each of
// these files.
func (l *ListSource) Outdate() {
	if l == nil {
		return
	}
	l.Settle(false)
	l.mu.Lock()
	defer l.mu.Unlock()
	l.outdated = l.reused
}

// reuse records that the session gets a stored list.
func (l *ListSource) reuse() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.settled {
		return false
	}
	l.reused = true
	sharing.reusedLists.Add(1)
	return true
}

// listOutdated returns the changed files whose packages have to be loaded
// again in any case. The stored list is as old as the digests, but the session
// may have read a file only after its change. For the session, that file is
// then the same as before. This matters for the first change of each file.
func (l *ListSource) listOutdated(changed map[protocol.DocumentURI]file.Handle) map[protocol.DocumentURI]bool {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.outdated {
		return nil
	}
	if l.reported == nil {
		l.reported = make(map[protocol.DocumentURI]bool)
	}
	files := make(map[protocol.DocumentURI]bool)
	for uri := range changed {
		if !l.reported[uri] {
			l.reported[uri], files[uri] = true, true
		}
	}
	return files
}

func (l *ListSource) propose(list *storedList) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.settled {
		l.lists = append(l.lists, list)
	}
}

// fly announces a load. It reports false if the store has got a candidate that
// the caller has not seen.
func (l *ListSource) fly(flight *listFlight, seen listCandidates) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.settled || !l.shared {
		return true
	}
	flying, ok := l.store.fly(flight, seen)
	if flying {
		l.flights = append(l.flights, flight)
	}
	return ok
}

// private ends the announcement of a load whose list no other session can use.
func (l *ListSource) private(flight *listFlight) {
	l.store.keepPrivate(flight.id)
	l.mu.Lock()
	defer l.mu.Unlock()
	if i := slices.Index(l.flights, flight); i >= 0 {
		l.flights = slices.Delete(l.flights, i, i+1)
		flight.private = true
		l.store.land([]*listFlight{flight})
	}
}

// load returns the packages for the first load of a session. The host does not
// describe the directories that are left out.
func (l *ListSource) load(cfg *packages.Config, id listID, query []string, scopes []loadScope, leftOut func(dir string) bool) ([]*packages.Package, error) {
	ctx, root := cfg.Context, cfg.Dir
	// The digest takes a moment. Only a load that finds a candidate waits
	// for it before it starts the go command.
	inputs := sync.OnceValues(func() ([32]byte, bool) { return l.inputs(ctx, root, id.sdk) })
	var digesting sync.WaitGroup
	defer digesting.Wait()
	digesting.Go(func() { inputs() })
	flight := &listFlight{id: id, inputs: inputs, done: make(chan struct{})}
	for {
		seen := l.store.candidates(id)
		var other *listFlight
		if len(seen.lists)+len(seen.flights) > 0 {
			digest, ok := inputs()
			if !ok || ctx.Err() != nil {
				break
			}
			if pkgs := l.store.use(ctx, seen.lists, digest, root); pkgs != nil {
				if l.reuse() {
					return pkgs, nil
				}
				break
			}
			other = seen.flight(digest)
		}
		if other == nil {
			if l.fly(flight, seen) {
				break
			}
			continue
		}
		select {
		case <-other.done:
		case <-ctx.Done():
		}
		if ctx.Err() != nil || other.private {
			break
		}
	}
	pkgs, err := loadPackageList(cfg, query)
	if err != nil || ctx.Err() != nil {
		return pkgs, err // The end of the session settles the source.
	}
	if cleanModuleSources(root, scopes, pkgs) {
		key := listKey{root: root, sdk: id.sdk, modcache: id.modcache}
		described := slices.DeleteFunc(slices.Clone(pkgs), func(pkg *packages.Package) bool { return leftOut(pkg.Dir) })
		if dependencies, count, ok := key.dependencies(described, leftOut); ok {
			if digest, ok := inputs(); ok {
				l.propose(&storedList{id, digest, root, described, count, dependencies})
				return pkgs, nil
			}
		}
	}
	l.private(flight)
	return pkgs, nil
}

// listCandidates are the stored lists and the loads with the same ID.
type listCandidates struct {
	lists   []*storedList
	flights []*listFlight
}

// flight returns the load of a module with the given content.
func (c listCandidates) flight(digest [32]byte) *listFlight {
	for _, flight := range c.flights {
		if other, ok := flight.inputs(); ok && other == digest {
			return flight
		}
	}
	return nil
}

func (s *listStore) candidates(id listID) listCandidates {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.candidatesLocked(id)
}

func (s *listStore) candidatesLocked(id listID) (c listCandidates) {
	for _, list := range s.lists {
		if list.id == id {
			c.lists = append(c.lists, list)
		}
	}
	for _, flight := range s.flights {
		if flight.id == id {
			c.flights = append(c.flights, flight)
		}
	}
	return c
}

// fly adds a load, unless a load with this ID had a private list before. In
// that case nobody should wait for it. The second result is false if there is a
// candidate that is not in seen.
func (s *listStore) fly(flight *listFlight, seen listCandidates) (flying, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.candidatesLocked(flight.id)
	for _, list := range now.lists {
		if !slices.Contains(seen.lists, list) {
			return false, false
		}
	}
	for _, other := range now.flights {
		if !slices.Contains(seen.flights, other) {
			return false, false
		}
	}
	if slices.Contains(s.private, flight.id) {
		return false, true
	}
	s.flights = append(s.flights, flight)
	return true, true
}

func (s *listStore) keepPrivate(id listID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if slices.Contains(s.private, id) {
		return
	}
	if len(s.private) == maxPrivateLists {
		s.private = slices.Delete(s.private, 0, 1)
	}
	s.private = append(s.private, id)
}

func (s *listStore) land(flights []*listFlight) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.flights = slices.DeleteFunc(s.flights, func(f *listFlight) bool { return slices.Contains(flights, f) })
	for _, flight := range flights {
		close(flight.done)
	}
}

func (s *listStore) put(list *storedList) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lists = slices.DeleteFunc(s.lists, func(old *storedList) bool {
		return old.id == list.id && old.inputs == list.inputs
	})
	s.lists = append(s.lists, list)
	s.private = slices.DeleteFunc(s.private, func(id listID) bool { return id == list.id })
	total := 0
	for _, list := range s.lists {
		total += list.count
	}
	for len(s.lists) > maxStoredLists || total > maxStoredPackages && len(s.lists) > 1 {
		total -= s.lists[0].count
		s.lists = slices.Delete(s.lists, 0, 1)
	}
}

func (s *listStore) use(ctx context.Context, lists []*storedList, inputs [32]byte, root string) []*packages.Package {
	for _, list := range lists {
		if list.inputs != inputs {
			continue
		}
		current := list.current()
		s.mu.Lock()
		if i := slices.Index(s.lists, list); i >= 0 {
			s.lists = slices.Delete(s.lists, i, i+1)
			if current {
				s.lists = append(s.lists, list)
			}
		}
		s.mu.Unlock()
		if !current || ctx.Err() != nil {
			return nil
		}
		if list.root == root {
			return list.packages
		}
		return relocateList(list.packages, list.root, root)
	}
	return nil
}

// filesExist reports whether the files in the module are there.
func (l *storedList) filesExist() bool {
	seen := make(map[string]bool)
	for _, pkg := range l.packages {
		if isTestMain(pkg) || !pathutil.InDir(l.root, pkg.Dir) {
			continue
		}
		for _, path := range slices.Concat(pkg.GoFiles, pkg.IgnoredFiles, pkg.OtherFiles, pkg.EmbedFiles) {
			if seen[path] {
				continue
			}
			seen[path] = true
			if _, err := os.Lstat(path); err != nil {
				return false
			}
		}
	}
	return true
}

// current reports whether the module cache still has the dependencies.
func (l *storedList) current() bool {
	for path, before := range l.dependencies {
		after, err := os.Lstat(path)
		if err != nil || !os.SameFile(before, after) || before.Mode() != after.Mode() ||
			before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
			return false
		}
	}
	return true
}

// dependencies returns what the module cache has for the modules of a list,
// and the number of packages. It fails if the list has a file or a module
// outside of the module, the Go SDK and the module cache, such as the output of
// cgo in the build cache, or a package in a directory that is left out.
func (k listKey) dependencies(pkgs []*packages.Package, leftOut func(dir string) bool) (map[string]fs.FileInfo, int, bool) {
	paths := make(map[string]fs.FileInfo)
	seen := make(map[*packages.Package]bool)
	var visit func(*packages.Package) bool
	visit = func(pkg *packages.Package) bool {
		if seen[pkg] {
			return true
		}
		if len(seen) >= maxListPackages || !k.coversPackage(pkg) || leftOut(pkg.Dir) {
			return false
		}
		seen[pkg] = true
		if mod := pkg.Module; mod != nil && !mod.Main {
			if mod.Replace != nil {
				mod = mod.Replace
			}
			for _, path := range []string{mod.Dir, mod.GoMod} {
				if path == "" || paths[path] != nil {
					continue
				}
				info, err := os.Lstat(path)
				// On Windows, only this comparison reads the identity of the
				// file. Later it would find that of a replacement.
				if err != nil || !os.SameFile(info, info) {
					return false
				}
				paths[path] = info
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
			return nil, 0, false
		}
	}
	return paths, len(seen), true
}

// listID returns what a list depends on besides the content of the module
// and of the SDK. The result is false for a load that needs the go command.
func (s *Snapshot) listID(cfg *packages.Config, query []string, scopes []loadScope) (listID, bool) {
	v := s.view
	goenv, version := v.folder.Env, v.GoVersionString()
	if !sharing.enabled.Load() || s.sequenceID != 0 || !cfg.Tests || len(cfg.Overlay) != 0 || v.typ != GoModView ||
		goenv.EffectiveGOPACKAGESDRIVER != "" || (version != "go1.27.4" && version != "go1.27.5") ||
		!slices.Equal(query, []string{filepath.Join(cfg.Dir, "..."), "builtin"}) ||
		len(scopes) != 2 || scopes[1] != packageLoadScope("builtin") {
		return listID{}, false
	}
	mod, ok := scopes[0].(moduleLoadScope)
	key := listKey{root: cfg.Dir, sdk: goenv.GOROOT, modcache: goenv.GOMODCACHE}
	if !ok || mod.dir != cfg.Dir || mod.modulePath == "" || !key.ordinaryModule() ||
		!slices.Contains(cfg.BuildFlags, "-mod=readonly") {
		return listID{}, false
	}
	env := make(map[string]string)
	for _, entry := range cfg.Env {
		name, value, ok := strings.Cut(entry, "=")
		if !ok || name == "" || strings.IndexByte(entry, 0) >= 0 {
			return listID{}, false
		}
		env[name] = value
	}
	for _, flag := range slices.Concat(cfg.BuildFlags, strings.Fields(env["GOFLAGS"])) {
		if flag != "-mod=readonly" && !strings.HasPrefix(flag, "-tags=") {
			return listID{}, false
		}
	}
	if env["GOWORK"] != "off" || env["GOTOOLCHAIN"] != "local" || env["GO111MODULE"] == "off" ||
		env["GOENV"] != "off" || env["GOPROXY"] != "off" || env["GOEXPERIMENT"] != "" || env["GOCACHEPROG"] != "" ||
		(env["CGO_ENABLED"] != "0" && env["CGO_ENABLED"] != "1") {
		return listID{}, false
	}
	// A list without compiler inputs depends on no other variables. The place
	// of the build cache differs between sessions.
	h := sha256.New()
	for _, name := range slices.Sorted(maps.Keys(env)) {
		if name == "GOCACHE" || name == "GOTMPDIR" || strings.HasPrefix(name, "GOPLS") ||
			name != "CGO_ENABLED" && !strings.HasPrefix(name, "GO") {
			continue
		}
		h.Write([]byte(name + "=" + env[name] + "\x00"))
	}
	for _, flag := range cfg.BuildFlags {
		h.Write([]byte(flag + "\x00"))
	}
	id := listID{module: mod.modulePath, sdk: goenv.GOROOT, modcache: goenv.GOMODCACHE, version: version, mode: cfg.Mode}
	h.Sum(id.env[:0])
	return id, true
}

func loadPackageList(cfg *packages.Config, query []string) ([]*packages.Package, error) {
	pkgs, err := packages.Load(cfg, query...)
	sharing.loads.Add(1)
	sharing.loadedPackages.Add(int64(len(pkgs)))
	return pkgs, err
}

// coversPackage reports whether a package is free of errors and has only
// files inside the trees of the key.
func (k listKey) coversPackage(pkg *packages.Package) bool {
	if len(pkg.Errors) > 0 || len(packagesinternal.GetDepsErrors(pkg)) > 0 || !packagesinternal.FromSourceList(pkg) {
		return false
	}
	if isTestMain(pkg) {
		return true // buildMetadata discards it.
	}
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
	return true
}

// handsOverLists reports whether the first load of the view can give its list
// to other views, or take one from them.
func (v *View) handsOverLists() bool {
	return v.listSource != nil || v.initialLists != nil && v.initialLists.verify != nil
}

// hiddenBelow reports whether a directory below root has a name that begins
// with a period, or is inside of one that has.
func hiddenBelow(root, dir string) bool {
	rel, err := filepath.Rel(root, dir)
	if err != nil || !filepath.IsLocal(rel) || rel == "." {
		return false
	}
	return slices.ContainsFunc(strings.Split(rel, string(filepath.Separator)), func(name string) bool {
		return strings.HasPrefix(name, ".")
	})
}
