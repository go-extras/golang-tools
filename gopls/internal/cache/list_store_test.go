// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package cache

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/tools/go/packages"
	"golang.org/x/tools/gopls/internal/file"
	"golang.org/x/tools/gopls/internal/protocol"
	"golang.org/x/tools/gopls/internal/settings"
	"golang.org/x/tools/internal/testenv"
)

// A listFixture opens sessions on modules with the same source. The digest of a
// module is what the test says, so that it controls each decision.
type listFixture struct {
	*testing.T
	cache *Cache
	env   *GoEnv
	opts  *settings.Options

	mu      sync.Mutex
	digests map[string][32]byte
}

func newListFixture(t *testing.T, cgo string) *listFixture {
	testenv.NeedsTool(t, "go")
	enabled := SharingEnabled()
	t.Cleanup(func() { SetSharing(enabled) })
	SetSharing(true)
	t.Setenv("GOPACKAGESDRIVER", "off")
	t.Setenv("GOWORK", "off")
	f := &listFixture{T: t, cache: New(nil), opts: settings.DefaultOptions(), digests: make(map[string][32]byte)}
	f.opts.Env = map[string]string{"CGO_ENABLED": cgo, "GOOS": "darwin", "GOFLAGS": "-mod=readonly", "GOENV": "off", "GOEXPERIMENT": "", "GOTOOLCHAIN": "local", "GOPROXY": "off"}
	f.opts.BuildFlags = []string{"-mod=readonly"}
	env, err := FetchGoEnv(t.Context(), protocol.URIFromPath(t.TempDir()), f.opts)
	if err != nil {
		t.Fatal(err)
	}
	requireListToolchain(t, env)
	f.env = env
	return f
}

func (f *listFixture) module(dir string, digest byte) string {
	f.Helper()
	requireSiblingListRoot(f.T, protocol.URIFromPath(dir))
	for name, content := range map[string]string{
		"go.mod":       "module example.com/m\ngo 1.26\n",
		"p.go":         "package p\n\nimport (\n\t_ \"embed\"\n\n\t\"example.com/m/q\"\n)\n\n//go:embed data\nvar E string\n\nvar Q = q.Q\n",
		"data":         "Hello, world\n",
		"p_test.go":    "package p\n\nimport \"testing\"\n\nfunc Test(t *testing.T) {}\n",
		"q/q.go":       "package q\n\nimport \"net\"\n\nvar Q net.Addr\n",
		"q/ignored.go": "//go:build ignore\n\npackage main\n",
	} {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0777); err != nil {
			f.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0666); err != nil {
			f.Fatal(err)
		}
	}
	f.setDigest(dir, digest)
	return dir
}

func (f *listFixture) setDigest(dir string, digest byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.digests[dir] = [32]byte{digest}
}

func (f *listFixture) inputs(_ context.Context, root, sdk string) ([32]byte, bool) {
	if sdk != f.env.GOROOT {
		f.Errorf("the SDK is in %s, not in %s", f.env.GOROOT, sdk)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	digest, ok := f.digests[root]
	return digest, ok && digest != [32]byte{}
}

type listSession struct {
	source   *ListSource
	session  *Session
	snapshot *Snapshot
	close    func()
}

// open starts a session. It does not settle the source.
func (f *listFixture) open(root string) *listSession {
	f.Helper()
	source := f.cache.NewListSource(f.inputs, true)
	session := NewSession(WithListSource(f.Context(), source), f.cache)
	snapshot, release := f.view(session, root)
	end := sync.OnceFunc(func() {
		source.Settle(false)
		release() // A session cannot end while a snapshot is in use.
		session.Shutdown(context.Background())
	})
	f.Cleanup(end)
	return &listSession{source, session, snapshot, end}
}

func (f *listFixture) view(session *Session, root string) (*Snapshot, func()) {
	f.Helper()
	uri := protocol.URIFromPath(root)
	_, snapshot, release, err := session.NewView(f.Context(), &Folder{Dir: uri, Name: "test", Env: *f.env, Options: f.opts})
	if err != nil {
		f.Fatal(err)
	}
	return snapshot, release
}

// loaded checks how the session got its packages.
func (f *listFixture) loaded(s *Snapshot, before SharingStats, loads, reused int64) {
	f.Helper()
	s.AwaitInitialized(f.Context())
	if !s.CleanInitialSources() {
		f.Fatalf("the first load is not clean: %v", s.InitializationError())
	}
	now := GetSharingStats()
	if now.Loads-before.Loads != loads || now.ReusedLists-before.ReusedLists != reused {
		f.Fatalf("%d loads and %d reused lists, want %d and %d",
			now.Loads-before.Loads, now.ReusedLists-before.ReusedLists, loads, reused)
	}
}

// A host that does not wait for the load must not settle the source before its
// end, and a load that begins later must not add a list.
func TestListSourceEndLoads(t *testing.T) {
	source := New(nil).NewListSource(nil, false)
	if source.EndLoads() {
		t.Error("the loads ended before the first one began")
	}
	if !source.begin() || !source.begin() {
		t.Fatal("a load cannot use the source")
	}
	source.end()
	if source.EndLoads() {
		t.Error("the loads ended while one is running")
	}
	source.end()
	if !source.EndLoads() || !source.EndLoads() {
		t.Error("the loads did not end")
	}
	if source.begin() {
		t.Error("a later load uses the source")
	}

	settled := New(nil).NewListSource(nil, false)
	settled.Settle(false)
	if !settled.EndLoads() || settled.begin() {
		t.Error("a load can use a settled source")
	}
	if none := (*ListSource)(nil); !none.EndLoads() {
		t.Error("a session without a source has loads")
	}

	f := newListFixture(t, "0")
	before := GetSharingStats()
	first := f.open(f.module(t.TempDir(), 1))
	f.loaded(first.snapshot, before, 1, 0)
	if !first.source.EndLoads() {
		t.Fatal("the load of the session did not end")
	}
	first.source.Settle(true)
	before = GetSharingStats()
	f.loaded(f.open(f.module(t.TempDir(), 1)).snapshot, before, 0, 1)
}

func TestStoredPackageList(t *testing.T) {
	for name, cgo := range map[string]string{"without cgo": "0", "with cgo": "1"} {
		t.Run(name, func(t *testing.T) {
			f := newListFixture(t, cgo)
			main := f.module(t.TempDir(), 1)
			before := GetSharingStats()
			first := f.open(main)
			f.loaded(first.snapshot, before, 1, 0)
			first.source.Settle(true)
			first.close()

			// The first session has ended. Other directories have the same
			// content, also one below the first module.
			for _, root := range []string{main, f.module(t.TempDir(), 1), f.module(filepath.Join(main, ".claude", "worktrees", "a"), 1)} {
				before := GetSharingStats()
				s := f.open(root)
				f.loaded(s.snapshot, before, 0, 1)
				checkListPaths(t, s.snapshot, root)
				s.source.Settle(true)
			}

			// Other content needs the go command, and does not replace the list.
			before = GetSharingStats()
			other := f.open(f.module(t.TempDir(), 2))
			f.loaded(other.snapshot, before, 1, 0)
			other.source.Settle(true)
			before = GetSharingStats()
			f.loaded(f.open(main).snapshot, before, 0, 1)

			// So does a module without a digest.
			before = GetSharingStats()
			f.loaded(f.open(f.module(t.TempDir(), 0)).snapshot, before, 1, 0)
		})
	}
}

func checkListPaths(t *testing.T, s *Snapshot, root string) {
	t.Helper()
	graph := s.MetadataGraph()
	for _, name := range []string{"p.go", "p_test.go", "q/q.go"} {
		path := filepath.Join(root, filepath.FromSlash(name))
		if len(graph.ForFile[protocol.URIFromPath(path)]) == 0 {
			t.Errorf("no package has %s", path)
		}
	}
	p := graph.Packages["example.com/m"]
	if p == nil || p.Module == nil || p.Module.Dir != root || p.Module.GoMod != filepath.Join(root, "go.mod") {
		t.Errorf("wrong module of the package: %+v", p)
	}
}

func TestStoredPackageListNeedsAnUnchangedModule(t *testing.T) {
	f := newListFixture(t, "0")
	root := f.module(t.TempDir(), 1)
	first := f.open(root)
	first.snapshot.AwaitInitialized(t.Context())
	first.source.Settle(false)
	before := GetSharingStats()
	second := f.open(root)
	f.loaded(second.snapshot, before, 1, 0)
	second.source.Settle(true)

	// The digest describes the module at the start of the session. A view
	// that the session opens later cannot rely on it.
	before = GetSharingStats()
	view, release := f.view(second.session, f.module(t.TempDir(), 1))
	defer release()
	f.loaded(view, before, 1, 0)
}

// The digest is as old as the inventory of the host. A file can change after
// that and before the session reads it for the first time.
func TestStoredPackageListAfterAnEdit(t *testing.T) {
	for _, test := range []struct{ name, file, old, new string }{
		{"imports", "q/q.go", `import "net"`, "import (\n\t\"net\"\n\t_ \"net/url\"\n)"},
		{"go.mod", "go.mod", "go 1.26", "go 1.27"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newListFixture(t, "0")
			first := f.open(f.module(t.TempDir(), 1))
			first.snapshot.AwaitInitialized(t.Context())
			first.source.Settle(true)

			root := f.module(t.TempDir(), 1)
			path := filepath.Join(root, filepath.FromSlash(test.file))
			content, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			changed := strings.Replace(string(content), test.old, test.new, 1)
			if err := os.WriteFile(path, []byte(changed), 0666); err != nil {
				t.Fatal(err)
			}
			before := GetSharingStats()
			second := f.open(root)
			f.loaded(second.snapshot, before, 0, 1)
			uri := protocol.URIFromPath(path)
			if fh, err := second.snapshot.ReadFile(t.Context(), uri); err != nil {
				t.Fatal(err)
			} else if read, err := fh.Content(); err != nil || string(read) != changed {
				t.Fatalf("the session has not read the new content: %q, %v", read, err)
			}
			second.source.Outdate()

			report := func() *Snapshot {
				if _, err := second.session.DidModifyFiles(t.Context(), []file.Modification{{URI: uri, Action: file.Change, OnDisk: true}}); err != nil {
					t.Fatal(err)
				}
				snapshot, release, err := second.session.SnapshotOf(t.Context(), uri)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(release)
				snapshot.AwaitInitialized(t.Context())
				if _, err := snapshot.WorkspaceMetadata(t.Context()); err != nil {
					t.Fatal(err)
				}
				return snapshot
			}
			graph := report().MetadataGraph()
			if loads := GetSharingStats().Loads - before.Loads; loads == 0 {
				t.Fatal("the packages of the changed file were not loaded again")
			}
			if q := graph.Packages["example.com/m/q"]; q == nil || (q.DepsByImpPath["net/url"] != "") != (test.name == "imports") {
				t.Errorf("wrong imports of the package: %+v", q)
			}
			if p := graph.Packages["example.com/m"]; p == nil || (p.Module.GoVersion == "1.27") != (test.name == "go.mod") {
				t.Errorf("wrong Go version of the module: %+v", p)
			}

			// Only the first report of a file needs this.
			loads := GetSharingStats().Loads
			report()
			if again := GetSharingStats().Loads - loads; again != 0 {
				t.Errorf("%d loads after a second report", again)
			}
		})
	}
}

// The inventories before and after a load do not show a file that existed only
// in between.
func TestStoredPackageListWithATemporaryFile(t *testing.T) {
	f := newListFixture(t, "0")
	root := f.module(t.TempDir(), 1)
	path := filepath.Join(root, "q", "temporary.go")
	if err := os.WriteFile(path, []byte("package q\n"), 0666); err != nil {
		t.Fatal(err)
	}
	first := f.open(root)
	first.snapshot.AwaitInitialized(t.Context())
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	first.source.Settle(true)
	before := GetSharingStats()
	f.loaded(f.open(f.module(t.TempDir(), 1)).snapshot, before, 1, 0)
}

// The host does not describe files that the directory filters exclude.
func TestStoredPackageListLeavesOutFilteredDirectories(t *testing.T) {
	f := newListFixture(t, "0")
	f.opts.DirectoryFilters = []string{"-**/node_modules"}
	withPackage := func() string {
		root := f.module(t.TempDir(), 1)
		dir := filepath.Join(root, "node_modules", "x")
		if err := os.MkdirAll(dir, 0777); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "x.go"), []byte("package x\n"), 0666); err != nil {
			t.Fatal(err)
		}
		return root
	}
	const filtered = "example.com/m/node_modules/x"
	before := GetSharingStats()
	first := f.open(withPackage())
	f.loaded(first.snapshot, before, 1, 0)
	first.source.Settle(true)
	root := f.module(t.TempDir(), 1)
	before = GetSharingStats()
	second := f.open(root)
	f.loaded(second.snapshot, before, 0, 1)
	checkListPaths(t, second.snapshot, root)
	for _, list := range f.cache.lists.lists {
		for _, pkg := range list.packages {
			if strings.HasPrefix(pkg.PkgPath, filtered) {
				t.Errorf("the list has %s", pkg.ID)
			}
		}
	}

	// A module that imports such a package keeps its list.
	root = withPackage()
	f.setDigest(root, 2)
	if err := os.WriteFile(filepath.Join(root, "import.go"), []byte("package p\n\nimport _ \""+filtered+"\"\n"), 0666); err != nil {
		t.Fatal(err)
	}
	third := f.open(root)
	third.snapshot.AwaitInitialized(t.Context())
	third.source.Settle(true)
	before = GetSharingStats()
	fourth := f.open(root)
	f.loaded(fourth.snapshot, before, 1, 0)
}

func TestSessionsWaitForTheSamePackageList(t *testing.T) {
	for _, test := range []struct {
		name          string
		unchanged     bool
		loads, reused int64
	}{
		{"unchanged", true, 1, 2},
		{"changed", false, 2, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newListFixture(t, "0")
			before := GetSharingStats()
			first := f.open(f.module(t.TempDir(), 1))
			f.loaded(first.snapshot, before, 1, 0)
			waiting := []*listSession{f.open(f.module(t.TempDir(), 1)), f.open(f.module(t.TempDir(), 1))}
			// Another module does not wait.
			f.loaded(f.open(f.module(t.TempDir(), 2)).snapshot, before, 2, 0)
			ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
			defer cancel()
			for _, s := range waiting {
				if s.snapshot.AwaitInitialized(ctx); s.snapshot.CleanInitialSources() {
					t.Fatal("a session did not wait")
				}
			}
			first.source.Settle(test.unchanged)
			var done sync.WaitGroup
			for _, s := range waiting {
				done.Go(func() {
					s.snapshot.AwaitInitialized(t.Context())
					s.source.Settle(true)
				})
			}
			done.Wait()
			for _, s := range waiting {
				f.loaded(s.snapshot, before, 1+test.loads, test.reused)
			}
		})
	}
}

func TestNobodyWaitsForAPrivatePackageList(t *testing.T) {
	f := newListFixture(t, "0")
	broken := func() string {
		root := f.module(t.TempDir(), 1)
		if err := os.WriteFile(filepath.Join(root, "q", "broken.go"), []byte("package q\n\nimport _ \"example.com/missing\"\n"), 0666); err != nil {
			t.Fatal(err)
		}
		return root
	}
	before := GetSharingStats()
	// None of the sessions settles its source. Each of them has to end.
	for i := range 3 {
		s := f.open(broken())
		s.snapshot.AwaitInitialized(t.Context())
		if s.snapshot.CleanInitialSources() || GetSharingStats().Loads-before.Loads < int64(i+1) {
			t.Fatal("a list with an error was used again")
		}
	}
	if n := len(f.cache.lists.flights); n != 0 {
		t.Errorf("%d loads are still announced", n)
	}
}

func TestStoredPackageListChecksTheModuleCache(t *testing.T) {
	dir := t.TempDir()
	info, err := os.Lstat(dir)
	if err != nil {
		t.Fatal(err)
	}
	pkgs := []*packages.Package{{ID: "p"}}
	list := &storedList{id: listID{module: "m"}, inputs: [32]byte{1}, root: "/a", packages: pkgs, count: 1}
	list.dependencies = map[string]os.FileInfo{dir: info}
	var store listStore
	store.put(list)
	use := func() []*packages.Package {
		return store.use(t.Context(), store.candidates(list.id).lists, list.inputs, list.root)
	}
	if !slices.Equal(use(), pkgs) {
		t.Fatal("the list was not used")
	}
	if err := os.WriteFile(filepath.Join(dir, "new.go"), nil, 0666); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(dir, time.Time{}, info.ModTime().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if use() != nil || len(store.lists) != 0 {
		t.Error("the list was kept after a change of a dependency")
	}
	store.put(list)
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if use() != nil {
		t.Error("the list was used without the dependency")
	}
}

func TestStoredPackageListLimits(t *testing.T) {
	var store listStore
	put := func(i, count int) {
		store.put(&storedList{id: listID{module: "m"}, inputs: [32]byte{byte(i)}, count: count})
	}
	for i := range maxStoredLists + 3 {
		put(i, 1)
	}
	if len(store.lists) != maxStoredLists || store.lists[0].inputs[0] != 3 {
		t.Errorf("%d lists, the first with %d", len(store.lists), store.lists[0].inputs[0])
	}
	put(3, 1) // This one is now the last.
	put(100, maxStoredPackages-2)
	if len(store.lists) != 3 || store.lists[1].inputs[0] != 3 {
		t.Errorf("%d lists after a large one", len(store.lists))
	}
	put(101, maxStoredPackages+1)
	if len(store.lists) != 1 || store.lists[0].inputs[0] != 101 {
		t.Errorf("%d lists after one above the limit", len(store.lists))
	}
}

func TestPackageListID(t *testing.T) {
	f := newListFixture(t, "0")
	root := f.module(t.TempDir(), 1)
	s := f.open(root).snapshot
	s.AwaitInitialized(t.Context())
	base, err := s.config(t.Context(), NoNetwork)
	if err != nil {
		t.Fatal(err)
	}
	query := []string{filepath.Join(root, "..."), "builtin"}
	scopes := []loadScope{moduleLoadScope{dir: root, modulePath: "example.com/m"}, packageLoadScope("builtin")}
	id := func(change func(*packages.Config)) (listID, bool) {
		cfg := *base
		cfg.Env, cfg.BuildFlags = slices.Clone(cfg.Env), slices.Clone(cfg.BuildFlags)
		change(&cfg)
		return s.listID(&cfg, query, scopes)
	}
	want, ok := id(func(*packages.Config) {})
	if !ok {
		t.Fatal("the usual load has no ID")
	}
	setenv := func(entries ...string) func(*packages.Config) {
		return func(cfg *packages.Config) { cfg.Env = append(cfg.Env, entries...) }
	}
	for name, test := range map[string]struct {
		change     func(*packages.Config)
		same, some bool
	}{
		"build cache":     {setenv("GOCACHE=/other", "GOTMPDIR=/tmp"), true, true},
		"compiler":        {setenv("CC=/other/cc", "CGO_CFLAGS=-O1", "PATH=/other"), true, true},
		"cgo":             {setenv("CGO_ENABLED=1"), false, true},
		"target":          {setenv("GOARCH=386"), false, true},
		"module cache":    {setenv("GOMODCACHE=/other"), false, true},
		"debug setting":   {setenv("GODEBUG=x=1"), false, true},
		"tags":            {func(cfg *packages.Config) { cfg.BuildFlags = append(cfg.BuildFlags, "-tags=x") }, false, true},
		"another flag":    {func(cfg *packages.Config) { cfg.BuildFlags = append(cfg.BuildFlags, "-race") }, false, false},
		"flag in GOFLAGS": {setenv("GOFLAGS=-mod=readonly -overlay=/x"), false, false},
		"no mod flag":     {func(cfg *packages.Config) { cfg.BuildFlags = nil }, false, false},
		"workspace":       {setenv("GOWORK=" + filepath.Join(root, "go.work")), false, false},
		"proxy":           {setenv("GOPROXY=https://example.com"), false, false},
		"go env file":     {setenv("GOENV=/x"), false, false},
		"no cgo setting":  {setenv("CGO_ENABLED="), false, false},
		"unsaved buffer":  {func(cfg *packages.Config) { cfg.Overlay = map[string][]byte{"p.go": nil} }, false, false},
	} {
		got, ok := id(test.change)
		if ok != test.some || ok && (got == want) != test.same {
			t.Errorf("%s: ID %t, the same %t", name, ok, got == want)
		}
	}
	if _, ok := s.listID(base, []string{"./..."}, scopes); ok {
		t.Error("another query has the ID")
	}
}
