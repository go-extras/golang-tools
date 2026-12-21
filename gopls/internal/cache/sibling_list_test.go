// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package cache

import (
	"context"
	"crypto/sha256"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/tools/go/packages"
	"golang.org/x/tools/gopls/internal/protocol"
	"golang.org/x/tools/gopls/internal/settings"
	"golang.org/x/tools/internal/testenv"
)

func TestSiblingListHandoff(t *testing.T) {
	testenv.NeedsTool(t, "go")
	defer SetSharing(SharingEnabled())
	SetSharing(true)
	t.Setenv("GOPACKAGESDRIVER", "off")
	t.Setenv("GOWORK", "off")
	ctx := t.Context()
	opts := settings.DefaultOptions()
	opts.Env = map[string]string{"CGO_ENABLED": "0", "GOFLAGS": "-mod=readonly", "GOENV": "off", "GOEXPERIMENT": "", "GOTOOLCHAIN": "local", "GOPROXY": "off"}
	opts.BuildFlags = []string{"-mod=readonly"}
	c := New(nil)
	read := func(_ context.Context, root, name string) ([]byte, bool) {
		data, err := os.ReadFile(filepath.Join(root, name))
		return data, err == nil
	}
	c.SetModuleVerifier(func(ctx context.Context, root, _, _ string) ([32]byte, [32]byte, [32]byte, map[string][32]byte, bool) {
		files := map[string][32]byte{}
		entries, err := os.ReadDir(root)
		if err != nil {
			t.Error(err)
		}
		for _, entry := range entries {
			data, ok := read(ctx, root, entry.Name())
			if !ok {
				t.Errorf("missing file %s", entry.Name())
			}
			files[entry.Name()] = sha256.Sum256(data)
		}
		return sha256.Sum256([]byte(root)), [32]byte{}, [32]byte{}, files, true
	}, read)
	const module = "example.com/test/sibling"
	const prefix = "package p\nimport _ \"embed\"\n//go:embed data\nvar E string\n"
	open := func(extra string, changeAsset, wantLoad, wantError bool) (*Snapshot, protocol.DocumentURI) {
		t.Helper()
		asset := "one"
		if changeAsset {
			asset = "two"
		}
		root := protocol.URIFromPath(writeFiles(t, map[string]string{
			"go.mod": "module " + module + "\ngo 1.26\n", "p.go": prefix + extra, "data": asset, "p_test.go": "package p\nvar S = E\n",
		}))
		env, err := FetchGoEnv(ctx, root, opts)
		if err != nil {
			t.Fatal(err)
		}
		requireListToolchain(t, env)
		requireSiblingListRoot(t, root)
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
			t.Fatalf("loads = %d, want load = %t", delta, wantLoad)
		}
		name := protocol.URIFromPath(filepath.Join(root.Path(), "p.go"))
		graph := s.MetadataGraph()
		if len(graph.ForFile[name]) != 2 {
			t.Fatalf("lost test variant: %v", graph.ForFile[name])
		}
		mp := graph.Packages[module]
		if mp == nil || mp.Module == nil || mp.Module.Dir != root.Path() || mp.Module.GoMod != filepath.Join(root.Path(), "go.mod") ||
			len(mp.CompiledGoFiles) != 1 || mp.CompiledGoFiles[0] != name {
			t.Fatalf("unrelocated metadata for %s: %+v", name, mp)
		}
		diagnostics, err := s.PackageDiagnostics(ctx, module)
		if err != nil || (len(diagnostics[name]) > 0) != wantError {
			t.Fatalf("diagnostics: %v (%v), want error on %s: %v", diagnostics, err, name, wantError)
		}
		return s, name
	}
	first, donor := open("func Value() int { return 1 }\n", false, true, false)
	second, target := open("func Value() int { return 1 }\n", false, false, false)
	if first.MetadataGraph() == second.MetadataGraph() || len(first.MetadataGraph().ForFile[target]) != 0 || len(second.MetadataGraph().ForFile[donor]) != 0 {
		t.Fatal("the metadata graphs overlap")
	}
	open("func Value() int { return missing }\n", false, false, true)
	open("const V=1\n", true, true, false)
}

func TestSiblingListFileChanges(t *testing.T) {
	const base = "package p\nfunc F() int {return 1}\n"
	const edit = "package p\nfunc F() int {return 2}\n"
	for _, tc := range []struct {
		name, file, a, b string
		want             bool
	}{
		{"body", "p.go", base, edit, true},
		{"declaration", "p.go", base, "package p\nconst V = 1\n", true},
		{"same test", "p_test.go", base, base, true},
		{"test", "p_test.go", base, edit, false},
		{"asset", "p.txt", base, edit, false},
		{"package", "p.go", base, "package other\n", false},
		{"import comment", "p.go", base, "package p // import \"x/y\"\nfunc F() int {return 1}\n", false},
		{"build", "p.go", base, "//go:build custom\n\n" + base, false},
		{"imports", "p.go", base, "package p\nimport _ \"errors\"\n", false},
		{"new embed", "p.go", base, base + "//go:embed app\nvar S string\n", false},
		{"changed embed", "p.go", base + "//go:embed t\r1\n", base + "//go:embed t\r2\n", false},
		{"directive", "p.go", base, base + "//line another.go:234\n", false},
		{"cgo", "p.go", "package p\nimport \"C\"\n", "package p\nimport \"C\"\nconst V=1\n", false},
		{"broken", "p.go", base, base + "func", false},
		{"traversal", "../p.go", base, edit, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := initialLists{read: func(_ context.Context, root, name string) ([]byte, bool) {
				if root == "from" {
					return []byte(tc.a), true
				}
				return []byte(tc.b), true
			}}
			one := map[string][32]byte{tc.file: sha256.Sum256([]byte(tc.a))}
			two := map[string][32]byte{tc.file: sha256.Sum256([]byte(tc.b))}
			if l.sameModuleInventory(t.Context(), "from", "to", one, two) != tc.want || l.sameModuleInventory(t.Context(), "to", "from", two, one) != tc.want {
				t.Fatalf("want compatible = %t in both directions", tc.want)
			}
		})
	}
}

func TestSiblingListBindsEveryInput(t *testing.T) {
	dir := t.TempDir()
	donor := listKey{root: filepath.Join(dir, "one"), modcache: filepath.Join(dir, "mods"), sdk: filepath.Join(dir, "sdk")}
	consumer := donor
	consumer.root = filepath.Join(dir, "two")
	file := filepath.Join(donor.root, "p.go")
	pkg := &packages.Package{ID: "x/p", Dir: donor.root, Module: &packages.Module{Dir: donor.root, GoMod: filepath.Join(donor.root, "go.mod")}, GoFiles: []string{file}, EmbedFiles: []string{filepath.Join(donor.root, "data")}}
	dep := &packages.Package{ID: "x/q", Dir: filepath.Join(donor.root, "q"), GoFiles: []string{filepath.Join(donor.root, "q", "q.go")}, IgnoredFiles: []string{filepath.Join(donor.root+"-other", "ignored.go")}, Module: &packages.Module{Replace: &packages.Module{Dir: donor.modcache}}}
	pkg.Module.Replace = &packages.Module{Path: filepath.Join(donor.root, "local")}
	pkg.Imports = map[string]*packages.Package{"x/q": dep}
	inv := listInventory{external: [32]byte{3}, files: map[string][32]byte{"p.go": {7}, "go.mod": {8}}}
	var l initialLists
	v1, v2 := new(View), new(View)
	l.put(v1, donor, []*packages.Package{pkg, dep}, inv)
	moved := l.fromSibling(t.Context(), v2, consumer, inv)
	if len(moved) != 2 || moved[0] == pkg || moved[1] == dep || moved[0].Imports["x/q"] != moved[1] ||
		moved[0].Module == pkg.Module || moved[0].Module.GoMod != filepath.Join(consumer.root, "go.mod") ||
		moved[0].Module.Replace.Path != filepath.Join(consumer.root, "local") ||
		pkg.Module.Replace.Path != filepath.Join(donor.root, "local") ||
		moved[0].GoFiles[0] != filepath.Join(consumer.root, "p.go") ||
		moved[0].EmbedFiles[0] != filepath.Join(consumer.root, "data") ||
		moved[1].IgnoredFiles[0] != dep.IgnoredFiles[0] || moved[1].Module.Replace == dep.Module.Replace ||
		moved[1].Module.Replace.Dir != donor.modcache || pkg.Dir != donor.root || pkg.GoFiles[0] != file {
		t.Fatalf("wrong relocation: %v", moved)
	}
	moved[0].GoFiles[0] = "changed"
	delete(moved[0].Imports, "x/q")
	if pkg.GoFiles[0] != file || pkg.Imports["x/q"] != dep {
		t.Fatal("relocation mutated the donor")
	}
	reject := func(ctx context.Context, k listKey, i listInventory) {
		t.Helper()
		if l.fromSibling(ctx, v2, k, i) != nil {
			t.Fatalf("accepted key %+v with inventory %+v", k, i)
		}
	}
	reject(t.Context(), donor, inv)
	for _, field := range []string{"env", "version", "module", "sdk", "cache", "mode", "parent", "wildcard", "vendor", "hidden"} {
		k := consumer
		switch field {
		case "env":
			k.env[1]++
		case "version":
			k.version = "other"
		case "module":
			k.module = "other"
		case "sdk":
			k.sdk += "-other"
		case "cache":
			k.modcache += "-other"
		case "mode":
			k.mode ^= packages.NeedTypes
		case "parent":
			k.root = filepath.Join(k.root, "nested")
		case "wildcard":
			k.root += "..."
		case "vendor":
			k.root = filepath.Join(dir, "vendor")
		case "hidden":
			k.root = filepath.Join(dir, ".hidden")
		}
		reject(t.Context(), k, inv)
	}
	i := inv
	i.external[0]++
	reject(t.Context(), consumer, i)
	for _, key := range []string{"p.go", "go.mod", "new.go", "new/"} {
		i = inv
		i.files = maps.Clone(inv.files)
		i.files[key] = [32]byte{9}
		reject(t.Context(), consumer, i)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	reject(ctx, consumer, inv)
	l.forget(v1)
	reject(t.Context(), consumer, inv)
}

func TestSiblingListReadsAreBounded(t *testing.T) {
	src := []byte("package p\nconst X=1\n")
	dst := []byte("package p\nconst X=2\n")
	one, two := map[string][32]byte{}, map[string][32]byte{}
	calls := 0
	var l initialLists
	fakeSource := false
	l.read = func(_ context.Context, root, name string) ([]byte, bool) {
		calls++
		if root == "from" || fakeSource {
			return src, true
		}
		return dst, true
	}
	for n := range 9 {
		name := strings.Repeat("x", n+1) + ".go"
		one[name], two[name] = sha256.Sum256(src), sha256.Sum256(dst)
		calls = 0
		if ok := l.sameModuleInventory(t.Context(), "from", "to", one, two); ok != (n < 8) || calls > 16 {
			t.Fatalf("changes %d, ok %t, reads %d", n+1, ok, calls)
		}
		fakeSource = true
		if l.sameModuleInventory(t.Context(), "from", "to", one, two) {
			t.Fatal("unverified source accepted")
		}
		fakeSource = false
	}
}
