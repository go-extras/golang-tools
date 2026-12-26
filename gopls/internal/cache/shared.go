package cache

// Sharing of type-checked packages between worktrees, for goplsd (#341).
//
// The package key includes absolute file URIs, so the same package checked
// out twice has two keys. A shared key replaces the paths of files under the
// view's folder by their paths relative to it, and combines the shared keys
// of all dependencies. Packages with equal shared keys have the same files,
// contents and dependencies at the same relative locations. A type-checked
// package registered under its shared key is reused by another worktree
// through a binding: the syntax trees and types are shared, and a new
// FileSet names each file under the other worktree's folder at the same
// base, so every position resolves to that worktree's files.

import (
	"bytes"
	"container/list"
	"context"
	"crypto/sha256"
	"fmt"
	"go/token"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"weak"

	"golang.org/x/tools/gopls/internal/cache/parsego"
	"golang.org/x/tools/gopls/internal/file"
	"golang.org/x/tools/gopls/internal/protocol"
)

// SharingStats counts the loading, parsing, type-checking and analysis
// work of the process, and the shared results it retains.
type SharingStats struct {
	// Loads counts go/packages loads, and LoadedPackages the packages they
	// returned.
	Loads          int64
	LoadedPackages int64
	// ReusedLists counts the loads that took the package list of an earlier
	// one instead of running the go command.
	ReusedLists int64
	// Parses counts Go files parsed, and ParseHits the files found in a
	// parse cache instead.
	Parses    int64
	ParseHits int64
	// SyntaxChecks counts packages type-checked from syntax.
	SyntaxChecks int64
	// ImportChecks counts packages type-checked only to be imported.
	ImportChecks int64
	// ExportHits counts imported packages read from cached export data
	// instead of being type-checked.
	ExportHits int64
	// OverlayChecks counts syntax checks of packages that include an
	// unsaved buffer. The buffer changes the package's key, so the package
	// is checked even when the saved package was shared.
	OverlayChecks int64
	// SharedBinds counts syntax packages bound from another session's result
	// instead of being type-checked.
	SharedBinds int64
	// SharedCores is the number of registered shared results still alive.
	SharedCores int64
	// AnalysisRuns counts packages whose analyzers ran because no cached
	// result matched.
	AnalysisRuns int64
	// AnalysisHits counts analysis results read from the cache. With
	// sharing, a worktree reads the results of an identical package that
	// another worktree analyzed.
	AnalysisHits int64
	// Retained is the number of shared results kept alive by the
	// retention limits, whether or not a session still uses them, and
	// RetainedBytes the size of their Go source files.
	Retained      int64
	RetainedBytes int64
}

// DefaultSharingRetention is the number of recently used shared results
// that the process keeps alive.
const DefaultSharingRetention = 1024

// DefaultSharingRetentionBytes bounds the Go source size of the recently
// used shared results that the process keeps alive.
const DefaultSharingRetentionBytes = 8 << 20

var sharing struct {
	enabled      atomic.Bool
	syntaxChecks atomic.Int64
	importChecks atomic.Int64
	sharedBinds  atomic.Int64
	analysisRuns atomic.Int64
	analysisHits atomic.Int64

	loads          atomic.Int64
	loadedPackages atomic.Int64
	reusedLists    atomic.Int64
	parses         atomic.Int64
	parseHits      atomic.Int64
	exportHits     atomic.Int64
	overlayChecks  atomic.Int64

	mu    sync.Mutex
	cores map[file.Hash]weak.Pointer[sharedCore]
	// recent holds strong references to the most recently used results, up
	// to retain. A package that no session holds open is otherwise collected
	// once its session releases it, before another worktree can bind it.
	// Results beyond the limit stay available while a session uses them.
	recent        *list.List
	elements      map[*sharedCore]*list.Element
	retain        int
	retainBytes   int64
	retainedBytes int64

	// checking holds the shared keys being type-checked now. Another batch
	// that needs the same key waits for that check instead of repeating it.
	checking map[file.Hash]chan struct{}
}

func init() {
	sharing.retain = DefaultSharingRetention
	sharing.retainBytes = DefaultSharingRetentionBytes
}

// SetSharingRetention sets how many recently used shared results the
// process keeps alive. Zero keeps only those that sessions still use.
func SetSharingRetention(n int) {
	sharing.mu.Lock()
	defer sharing.mu.Unlock()
	sharing.retain = max(n, 0)
	trimRecentLocked()
}

// SetSharingRetentionBytes bounds the Go source size of the recently used
// shared results that the process keeps alive. Zero keeps only those that
// sessions still use.
func SetSharingRetentionBytes(n int64) {
	sharing.mu.Lock()
	defer sharing.mu.Unlock()
	sharing.retainBytes = max(n, 0)
	trimRecentLocked()
}

// ReleaseRetainedPackages drops the strong references held for future
// sessions without changing the configured bounds. A concurrent lookup can
// still find and retain any result in use through its weak registration.
func ReleaseRetainedPackages() {
	sharing.mu.Lock()
	defer sharing.mu.Unlock()
	sharing.recent = nil
	sharing.elements = nil
	sharing.retainedBytes = 0
}

// touchLocked marks core as recently used.
func touchLocked(core *sharedCore) {
	// A core that cannot fit would evict the entire LRU, including itself.
	// Its weak registration still allows sharing while a session holds it.
	if sharing.retain == 0 || sharing.retainBytes == 0 || core.size > sharing.retainBytes {
		return
	}
	if sharing.recent == nil {
		sharing.recent = list.New()
		sharing.elements = make(map[*sharedCore]*list.Element)
	}
	if element, ok := sharing.elements[core]; ok {
		sharing.recent.MoveToBack(element)
	} else {
		sharing.elements[core] = sharing.recent.PushBack(core)
		sharing.retainedBytes += core.size
	}
	trimRecentLocked()
}

func trimRecentLocked() {
	for sharing.recent != nil && sharing.recent.Len() > 0 &&
		(sharing.retainBytes == 0 || sharing.recent.Len() > sharing.retain || sharing.retainedBytes > sharing.retainBytes) {
		oldest := sharing.recent.Front()
		sharing.recent.Remove(oldest)
		core := oldest.Value.(*sharedCore)
		delete(sharing.elements, core)
		sharing.retainedBytes -= core.size
	}
}

// SetSharing enables or disables the reuse of type-checked packages across
// sessions for the whole process.
func SetSharing(enabled bool) { sharing.enabled.Store(enabled) }

// SharingEnabled reports whether sessions can join shared package analysis.
func SharingEnabled() bool { return sharing.enabled.Load() }

// GetSharingStats returns the process-wide counters.
func GetSharingStats() SharingStats {
	sharing.mu.Lock()
	alive := int64(0)
	for key, core := range sharing.cores {
		if core.Value() != nil {
			alive++
		} else {
			delete(sharing.cores, key)
		}
	}
	retained := int64(0)
	if sharing.recent != nil {
		retained = int64(sharing.recent.Len())
	}
	retainedBytes := sharing.retainedBytes
	sharing.mu.Unlock()
	return SharingStats{
		Loads:          sharing.loads.Load(),
		LoadedPackages: sharing.loadedPackages.Load(),
		ReusedLists:    sharing.reusedLists.Load(),
		Parses:         sharing.parses.Load(),
		ParseHits:      sharing.parseHits.Load(),
		ExportHits:     sharing.exportHits.Load(),
		OverlayChecks:  sharing.overlayChecks.Load(),
		RetainedBytes:  retainedBytes,
		Retained:       retained,
		SyntaxChecks:   sharing.syntaxChecks.Load(),
		ImportChecks:   sharing.importChecks.Load(),
		SharedBinds:    sharing.sharedBinds.Load(),
		SharedCores:    alive,
		AnalysisRuns:   sharing.analysisRuns.Load(),
		AnalysisHits:   sharing.analysisHits.Load(),
	}
}

// A sharedCore is a type-checked package that other sessions may bind. It
// lives as long as some package value refers to it.
type sharedCore struct {
	complete *atomic.Bool // all users of the source type-checking batch have released it
	pkg      *syntaxPackage
	root     protocol.DocumentURI // the folder that pkg's file names belong to
	size     int64                // the size of pkg's compiled Go files
}

func registerSharedCore(key file.Hash, pkg *syntaxPackage, root protocol.DocumentURI, complete *atomic.Bool) {
	core := &sharedCore{pkg: pkg, root: root, complete: complete}
	for _, pgf := range pkg.compiledGoFiles {
		core.size += int64(len(pgf.Src))
	}
	pkg.shared = core // the checked package keeps its core alive
	sharing.mu.Lock()
	defer sharing.mu.Unlock()
	if sharing.cores == nil {
		sharing.cores = make(map[file.Hash]weak.Pointer[sharedCore])
	}
	if existing, ok := sharing.cores[key]; !ok || existing.Value() == nil {
		sharing.cores[key] = weak.Make(core)
		touchLocked(core)
	}
}

// claimSharedCheck reports whether the caller should type-check the package
// with key. If another batch is already checking it, claimSharedCheck waits
// for that check and returns the registered result, or nil if that check
// failed or was cancelled, in which case the caller checks it itself. When
// it returns a release function, the caller must call it after
// registering its result or failing.
func claimSharedCheck(ctx context.Context, key file.Hash) (*sharedCore, func(), error) {
	for {
		sharing.mu.Lock()
		if core, ok := sharing.cores[key]; ok {
			if value := core.Value(); value != nil {
				touchLocked(value)
				sharing.mu.Unlock()
				return value, nil, nil
			}
		}
		done, busy := sharing.checking[key]
		if !busy {
			if sharing.checking == nil {
				sharing.checking = make(map[file.Hash]chan struct{})
			}
			done = make(chan struct{})
			sharing.checking[key] = done
			sharing.mu.Unlock()
			return nil, sync.OnceFunc(func() {
				sharing.mu.Lock()
				delete(sharing.checking, key)
				sharing.mu.Unlock()
				close(done)
			}), nil
		}
		sharing.mu.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
	}
}

// mayHaveLineDirective conservatively follows go/scanner's placement rule.
// A //line directive starts a physical line. A /*line directive may start
// anywhere. Keep ambiguous matches (including ones in raw strings) local.
func mayHaveLineDirective(src []byte) bool {
	src = bytes.TrimPrefix(src, []byte("\ufeff"))
	return bytes.HasPrefix(src, []byte("//line ")) ||
		bytes.Contains(src, []byte("\n//line ")) ||
		bytes.Contains(src, []byte("/*line "))
}

// sharedLocalPackageKey hashes inputs with the files under root named by
// their relative paths. It reports false, and returns the ordinary key, if
// the package cannot be relocated: when it has files outside root, cgo or
// assembly files, or an ID that names an absolute path.
func sharedLocalPackageKey(inputs *typeCheckInputs, root protocol.DocumentURI) (file.Hash, bool) {
	prefix := string(root) + "/"
	relocatable := root != "" && inputs.pkgPath != "unsafe" && len(inputs.asmFiles) == 0 &&
		len(inputs.compiledGoFiles) == len(inputs.goFiles) && !strings.Contains(string(inputs.id), root.Path())
	var compiled, gofiles []string
	for _, fh := range inputs.compiledGoFiles {
		compiled = append(compiled, string(fh.URI()))
	}
	for _, fh := range inputs.goFiles {
		gofiles = append(gofiles, string(fh.URI()))
		relocatable = relocatable && strings.HasPrefix(string(fh.URI()), prefix)
	}
	slices.Sort(compiled)
	slices.Sort(gofiles)
	if !relocatable || !slices.Equal(compiled, gofiles) {
		return localPackageKey(inputs), false
	}

	hasher := sha256.New()
	fmt.Fprintf(hasher, "shared package: %s %s %s\n", inputs.id, inputs.name, inputs.pkgPath)
	fmt.Fprintf(hasher, "go %s\n", inputs.goVersion)
	for _, impPath := range slices.Sorted(func(yield func(ImportPath) bool) {
		for path := range inputs.depsByImpPath {
			if !yield(path) {
				return
			}
		}
	}) {
		fmt.Fprintf(hasher, "import %s %s\n", impPath, inputs.depsByImpPath[impPath])
	}
	fmt.Fprintf(hasher, "compiledGoFiles: %d\n", len(inputs.compiledGoFiles))
	for _, fh := range inputs.compiledGoFiles {
		// Relative //line paths depend on the directory that parsed them.
		// Rebinding just the physical token file cannot recover their origin.
		src, err := fh.Content()
		if err != nil || mayHaveLineDirective(src) {
			return localPackageKey(inputs), false
		}
		fmt.Fprintf(hasher, "%s %s\n", strings.TrimPrefix(string(fh.URI()), prefix), fh.Identity().Hash)
	}
	writeSizes(hasher, inputs.sizes)
	fmt.Fprintf(hasher, "relatedInformation: %t\n", inputs.supportsRelatedInformation)
	fmt.Fprintf(hasher, "linkTarget: %s\n", inputs.linkTarget)
	fmt.Fprintf(hasher, "viewType: %d\n", inputs.viewType)
	var hash file.Hash
	hasher.Sum(hash[:0])
	return hash, true
}

// sharedPackageKey combines a package's shared local key with the shared
// keys of its direct dependencies, and so covers its transitive closure.
// Unlike the package key, it does not prune unreachable dependencies: a
// bound package resolves positions of every imported object through the
// binding, so every dependency must be located identically.
func sharedPackageKey(local file.Hash, deps map[PackageID]*handleNode) file.Hash {
	hasher := sha256.New()
	hasher.Write(local[:])
	for _, id := range slices.Sorted(func(yield func(PackageID) bool) {
		for id := range deps {
			if !yield(id) {
				return
			}
		}
	}) {
		fmt.Fprintf(hasher, "dep %s %x\n", id, deps[id].ph.sharedKey)
	}
	var hash file.Hash
	hasher.Sum(hash[:0])
	return hash
}

// A type-checking batch uses one position space for many syntax packages.
// Package IDs alone cannot identify it: reused imports may have cloned sets.
type positionKey struct {
	source   *token.FileSet
	from, to protocol.DocumentURI
}

func (b *typeCheckBatch) bindPositions(core *sharedCore, to protocol.DocumentURI) *token.FileSet {
	key := positionKey{core.pkg.fset, core.root, to}
	build := func() *token.FileSet { return relocatePositions(key.source, key.from, key.to) }
	// A concurrent check can still add files to its set, even below Base().
	// Give each binding its own snapshot until the last source user leaves.
	if core.complete == nil || !core.complete.Load() {
		return build()
	}
	// Limit reuse to this destination batch. Concurrent bindings share the
	// finished set, but keep their own AST views and diagnostics.
	once, _ := b.relocated.LoadOrStore(key, sync.OnceValue(build))
	return once.(func() *token.FileSet)()
}

func relocatePositions(src *token.FileSet, from, to protocol.DocumentURI) *token.FileSet {
	fromPath, toPath := from.Path(), to.Path()
	fset := token.NewFileSet()
	var unchanged []*token.File
	src.Iterate(func(f *token.File) bool {
		name := relocateFileName(f.Name(), fromPath, toPath)
		if name == f.Name() {
			unchanged = append(unchanged, f)
			return true
		}
		twin := fset.AddFile(name, f.Base(), f.Size())
		twin.SetLines(f.Lines())
		return true
	})
	// Iteration visits disjoint position ranges in order. Install the original
	// dependency files after AddFile so their bases don't constrain the twins.
	// Reusing these files also preserves their line directives.
	fset.AddExistingFiles(unchanged...)
	return fset
}

// bindSharedPackage presents core under ph's folder without type checking.
func (b *typeCheckBatch) bindSharedPackage(ctx context.Context, core *sharedCore, ph *packageHandle) (*Package, error) {
	src := core.pkg
	fromURI, toURI := string(core.root), string(ph.shareRoot)
	fset := b.bindPositions(core, ph.shareRoot)

	inputs := map[protocol.DocumentURI]bool{}
	for _, fh := range ph.localInputs.compiledGoFiles {
		inputs[fh.URI()] = true
	}
	rebind := func(files []*parsego.File) ([]*parsego.File, error) {
		bound := make([]*parsego.File, len(files))
		for i, pgf := range files {
			rest, ok := strings.CutPrefix(string(pgf.URI), fromURI)
			if !ok {
				return nil, fmt.Errorf("shared file %s is outside %s", pgf.URI, fromURI)
			}
			uri := protocol.DocumentURI(toURI + rest)
			if !inputs[uri] {
				return nil, fmt.Errorf("shared file %s is not an input of %s", uri, ph.mp.ID)
			}
			tok := fset.File(token.Pos(pgf.Tok.Base()))
			if tok == nil || tok.Size() != pgf.Tok.Size() {
				return nil, fmt.Errorf("shared file %s has no twin", pgf.URI)
			}
			bound[i] = pgf.Rebind(uri, tok)
		}
		return bound, nil
	}
	pkg := &syntaxPackage{
		id:         ph.localInputs.id,
		fset:       fset,
		types:      src.types,
		typesInfo:  src.typesInfo,
		typesSizes: src.typesSizes,
		importMap:  src.importMap,
		shared:     core,
	}
	var err error
	if pkg.goFiles, err = rebind(src.goFiles); err != nil {
		return nil, err
	}
	if pkg.compiledGoFiles, err = rebind(src.compiledGoFiles); err != nil {
		return nil, err
	}
	for _, pgf := range pkg.compiledGoFiles {
		if pgf.ParseErr != nil {
			pkg.parseErrors = append(pkg.parseErrors, pgf.ParseErr)
		}
	}
	for _, e := range src.typeErrors {
		e.Fset = fset
		pkg.typeErrors = append(pkg.typeErrors, e)
	}
	pkg.diagnostics = packageDiagnostics(ctx, pkg, ph.localInputs)
	sharing.sharedBinds.Add(1)
	return &Package{ph.mp, ph.loadDiagnostics, pkg}, nil
}

// relocateFileName rebinds paths in a shared checkout while preserving
// paths outside it, including siblings with a common directory prefix.
func relocateFileName(name, from, to string) string {
	if rest, ok := strings.CutPrefix(name, from); ok && (rest == "" || os.IsPathSeparator(rest[0])) {
		return to + rest
	}
	return name
}
