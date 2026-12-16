// Copyright 2021 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package cache

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"go/parser"
	"go/token"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"weak"

	"golang.org/x/sync/errgroup"
	"golang.org/x/tools/gopls/internal/cache/metadata"
	"golang.org/x/tools/gopls/internal/cache/parsego"
	"golang.org/x/tools/gopls/internal/cache/symbols"
	"golang.org/x/tools/gopls/internal/file"
	"golang.org/x/tools/gopls/internal/filecache"
	"golang.org/x/tools/gopls/internal/protocol"
	"golang.org/x/tools/gopls/internal/settings"
	"golang.org/x/tools/gopls/internal/util/bug"
	"golang.org/x/tools/gopls/internal/util/lru"
	"golang.org/x/tools/internal/collection/set"
	"golang.org/x/tools/internal/event"
)

// The snapshot fixes the contents of every file. The immutable metadata
// fixes which files belong to a package. Borrow a live result without
// extending its lifetime beyond the file cache and active queries.
type snapshotSymbols map[*metadata.Package]weak.Pointer[symbols.Package]

type symbolSearchKey struct {
	query   string
	matcher settings.SymbolMatcher
	style   settings.SymbolStyle
}

type symbolSearchCache = lru.Cache[symbolSearchKey, []protocol.SymbolInformation]

// Keep only a small working set of recent searches per snapshot. Charge
// the query, fixed records and all variable-length data, even for misses.
const symbolSearchBudget = 256 << 10

// SearchSymbols memoizes unfiltered searches of a single snapshot. Load
// metadata first, just as a fresh workspace search would. A concurrent load
// detaches the cache, so a slow search cannot repopulate the next generation.
func (s *Snapshot) SearchSymbols(ctx context.Context, query string, matcher settings.SymbolMatcher, style settings.SymbolStyle, search func() ([]protocol.SymbolInformation, error)) ([]protocol.SymbolInformation, error) {
	if err := s.awaitLoaded(ctx); err != nil {
		return nil, err
	}
	s.mu.Lock()
	if !s.initialized || s.initialErr != nil {
		s.mu.Unlock()
		return search()
	}
	if s.symbolSearches == nil {
		s.symbolSearches = lru.New[symbolSearchKey, []protocol.SymbolInformation](symbolSearchBudget)
	}
	mem := s.symbolSearches
	s.mu.Unlock()

	key := symbolSearchKey{query, matcher, style}
	if res, ok := mem.Get(key); ok {
		return cloneSymbolResults(res), nil
	}
	res, err := search()
	if err == nil && ctx.Err() == nil {
		cost := 192 + len(query)
		for _, sym := range res {
			cost += 128 + len(sym.Name) + len(sym.Location.URI) + len(sym.ContainerName) + 8*len(sym.Tags)
		}
		if cost <= symbolSearchBudget {
			key.query = strings.Clone(query)
			mem.Set(key, cloneSymbolResults(res), cost)
		}
	}
	return res, err
}

func cloneSymbolResults(res []protocol.SymbolInformation) []protocol.SymbolInformation {
	dup := slices.Clone(res)
	for i := range dup {
		dup[i].Tags = slices.Clone(dup[i].Tags)
	}
	return dup
}

// Only the embedded engine opts into verified source list handoffs. Its
// initial file reads can populate the bounded symbol index for both views.
// The caller holds s.mu.
func (s *Snapshot) initialSymbolIndexLocked() bool {
	return s.initialSources && s.view.initialLists != nil && s.view.initialLists.verify != nil &&
		s.view.parseCache != nil && s.view.parseCache.symbols != nil
}

// Symbols returns the read-only symbol tables of the requested packages in order.
func (s *Snapshot) Symbols(ctx context.Context, ids ...PackageID) ([]*symbols.Package, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	shared := SharingEnabled()
	res := make([]*symbols.Package, len(ids))
	s.mu.Lock()
	meta := s.meta
	// Most files in an initial shared module already have declaration
	// tables. Assemble those packages on the caller, avoiding a goroutine
	// and a semaphore handoff for each package in a workspace search.
	serial := shared && s.initialSymbolIndexLocked()
	if shared && s.symbols != nil {
		for i, id := range ids {
			res[i] = s.symbols[meta.Packages[id]].Value()
		}
	}
	s.mu.Unlock()

	var missing []int
	var g errgroup.Group
	g.SetLimit(runtime.GOMAXPROCS(-1)) // symbolizing is cpu bound
	for i, id := range ids {
		if res[i] != nil {
			continue
		}
		if shared {
			missing = append(missing, i)
		}
		resolve := func() error {
			mp := meta.Packages[id]
			if mp == nil {
				return bug.Errorf("missing metadata for %q", id)
			}

			fhs, err := symbolFiles(ctx, mp, s)
			if err != nil {
				return err
			}

			if pc := s.view.parseCache; shared && pc.symbols != nil {
				res[i], err = pc.symbols.forPackage(ctx, pc, fhs)
				return err
			}
			key := symbolKey(mp, fhs)
			if pkg, ok := filecache.GetOrFatal(symbolsKind, key, symbols.Decode); ok {
				res[i] = pkg
				return nil
			}

			pkg, err := s.view.parseCache.symbolPackage(ctx, fhs)
			if err != nil {
				return err
			}

			// Store the resulting data in the cache.
			go func() {
				data := pkg.Encode()
				if err := filecache.Set(symbolsKind, key, data); err != nil {
					event.Error(ctx, fmt.Sprintf("storing symbol data for %s", id), err)
				}
			}()

			res[i] = pkg
			return nil
		}
		if serial {
			if err := resolve(); err != nil {
				return res, err
			}
		} else {
			g.Go(resolve)
		}
	}

	if err := g.Wait(); err != nil {
		return res, err
	}
	if len(missing) > 0 {
		s.mu.Lock()
		if s.symbols == nil {
			s.symbols = make(snapshotSymbols, len(missing))
		}
		for _, i := range missing {
			mp := meta.Packages[ids[i]]
			if s.meta.Packages[ids[i]] == mp {
				s.symbols[mp] = weak.Make(res[i])
			}
		}
		s.mu.Unlock()
	}
	return res, nil
}

// symbolPackage extracts declarations in source order. The package index
// is already cached by content. In a shared process, keeping a second tree
// without comments for every dependency can outlive the entire search.
// Packages are processed concurrently by Symbols. Within one package a
// file's syntax can be released as soon as its symbol ranges are known.
func (c *parseCache) symbolPackage(ctx context.Context, fhs []file.Handle) (*symbols.Package, error) {
	const mode = parsego.Full &^ parser.ParseComments
	if !sharing.enabled.Load() {
		pgfs, err := c.parseFiles(ctx, token.NewFileSet(), mode, false, fhs...)
		if err != nil {
			return nil, err
		}
		return symbols.New(pgfs), nil
	}

	c.mu.Lock()
	store := c.disk
	c.mu.Unlock()
	pkg := new(symbols.Package)
	for _, fh := range fhs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		src, err := fh.Content()
		if err != nil {
			return nil, err
		}
		// Comments don't affect declaration names or ranges in valid
		// syntax. Reuse a completed type-check parse of these exact bytes
		// if a session still holds it. Keep parser recovery on the original
		// mode, and never use a tree with function bodies removed.
		if disk, ok := fh.(*diskFile); ok && store != nil {
			key := diskParseKey{parseKey{uri: disk.uri, mode: parsego.Full}, disk.hash}
			if pgf, _ := store.Cached(key).(*parsego.File); pgf != nil && pgf.ParseErr == nil && !pgf.Fixed() {
				sharing.parseHits.Add(1)
				pkg.AddFile(pgf)
				continue
			}
		}
		// Symbol ranges are relative to the file. No token.Pos escapes.
		// Keep bodies intact so subsequent declarations retain their offsets.
		pgf, _ := parsego.Parse(ctx, token.NewFileSet(), fh.URI(), src, mode, false)
		sharing.parses.Add(1)
		pkg.AddFile(pgf)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return pkg, nil
}

// A symbol table contains only names, kinds and physical ranges within one
// file. Separate the table from the URI so that identical disk files in
// different worktrees can use the same result. A package key includes all
// those URIs, and a cold search otherwise queues thousands of cache reads
// behind export data and diagnostics. Do not retain source bytes or syntax.
type fileSymbols struct {
	recent  *lru.Cache[file.Hash, *fileSymbolTable]
	pending *futureCache[file.Hash, []symbols.Symbol]
	hints   func() *symbolHints
}

// Concurrent searches read many of the same files at once. A successful
// hint avoids taking the LRU lock and skips the recency update. Only the
// LRU owns the tables. A collision, a cleared weak pointer, or a cache
// eviction may cost a lookup or a parse, but cannot select another file.
type symbolHints [1 << 16]atomic.Pointer[weak.Pointer[fileSymbolTable]]

type fileSymbolTable struct {
	hash file.Hash
	data []symbols.Symbol
}

func newFileSymbols() *fileSymbols {
	return &fileSymbols{
		recent:  lru.New[file.Hash, *fileSymbolTable](32 << 20),
		pending: newFutureCache[file.Hash, []symbols.Symbol](false),
		hints:   sync.OnceValue(func() *symbolHints { return new(symbolHints) }),
	}
}

func (s *fileSymbols) forPackage(ctx context.Context, pc *parseCache, files []file.Handle) (*symbols.Package, error) {
	pkg := &symbols.Package{
		Files:   make([]protocol.DocumentURI, len(files)),
		Symbols: make([][]symbols.Symbol, len(files)),
	}
	for i, fh := range files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		table, err := s.lookup(ctx, pc, fh)
		if err != nil {
			return nil, err
		}
		pkg.Files[i], pkg.Symbols[i] = fh.URI(), table
	}
	return pkg, ctx.Err()
}

func (s *fileSymbols) lookup(ctx context.Context, pc *parseCache, fh file.Handle) ([]symbols.Symbol, error) {
	compute := func(ctx context.Context) ([]symbols.Symbol, error) {
		pkg, err := pc.symbolPackage(ctx, []file.Handle{fh})
		if err != nil {
			return nil, err
		}
		return pkg.Symbols[0], nil
	}
	// Keep overlays session-local. A failed disk read can have the same
	// hash as a successful read of an empty file.
	disk, ok := fh.(*diskFile)
	if !ok || disk.err != nil {
		return compute(ctx)
	}
	slot := &s.hints()[binary.LittleEndian.Uint16(disk.hash[:])]
	if hint := slot.Load(); hint != nil {
		if table := hint.Value(); table != nil && table.hash == disk.hash {
			return table.data, nil
		}
	}
	if table, ok := s.recent.Get(disk.hash); ok {
		return table.data, nil
	}
	return s.pending.get(ctx, disk.hash, func(ctx context.Context) ([]symbols.Symbol, error) {
		if table, ok := s.recent.Get(disk.hash); ok {
			return table.data, nil
		}
		table, err := compute(ctx)
		if err != nil {
			return nil, err
		}
		// Charge the key and cache entry even for files with no declarations.
		size := 256 + cap(table)*40
		for _, sym := range table {
			size += len(sym.Name)
		}
		entry := &fileSymbolTable{disk.hash, table}
		hint := weak.Make(entry)
		s.recent.Set(disk.hash, entry, size)
		slot.Store(&hint)
		return table, nil
	})
}

func symbolFiles(ctx context.Context, mp *metadata.Package, fs file.Source) ([]file.Handle, error) {
	seen := make(set.Set[protocol.DocumentURI])
	var fhs []file.Handle
	for _, list := range [][]protocol.DocumentURI{mp.GoFiles, mp.CompiledGoFiles} {
		for _, uri := range list {
			if seen.Insert(uri) {
				fh, err := fs.ReadFile(ctx, uri)
				if err != nil {
					return nil, err // context canceled
				}
				fhs = append(fhs, fh)
			}
		}
	}

	return fhs, nil
}

// Only the persistent package index is keyed by the paths of all its files.
// The shared in-memory index uses each disk file's content hash directly.
func symbolKey(mp *metadata.Package, fhs []file.Handle) file.Hash {
	hasher := sha256.New()
	fmt.Fprintf(hasher, "symbols: %s\n", mp.PkgPath)
	fmt.Fprintf(hasher, "files: %d\n", len(fhs))
	for _, fh := range fhs {
		fmt.Fprintln(hasher, fh.Identity())
	}
	var hash file.Hash
	hasher.Sum(hash[:0])
	return hash
}
