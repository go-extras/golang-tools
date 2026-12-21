// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package cache

import (
	"context"
	"crypto/sha256"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/tools/gopls/internal/protocol"
	"golang.org/x/tools/gopls/internal/settings"
	"golang.org/x/tools/internal/testenv"
)

// One workspace module imports the other through the main module graph.
// Each snapshot still reads and checks its own files.
func TestWorkspaceListHandoff(t *testing.T) {
	testenv.NeedsTool(t, "go")
	defer SetSharing(SharingEnabled())
	SetSharing(true)
	t.Setenv("GOPACKAGESDRIVER", "off")
	ctx := t.Context()
	read := func(_ context.Context, root, name string) ([]byte, bool) {
		data, err := os.ReadFile(filepath.Join(root, name))
		return data, err == nil
	}
	verify := func(ctx context.Context, root, _, _ string) ([32]byte, [32]byte, [32]byte, map[string][32]byte, bool) {
		inventory := map[string][32]byte{}
		for _, name := range []string{"go.work", "go.mod", "a.go", "other/go.mod", "other/b.go", "vendor/modules.txt"} {
			b, ok := read(ctx, root, name)
			if !ok {
				t.Errorf("missing %s", name)
			}
			inventory[name] = sha256.Sum256(b)
		}
		return sha256.Sum256([]byte(root)), [32]byte{}, [32]byte{}, inventory, true
	}
	open := func(c *Cache, extra, asset string, wantLoad, wantError bool) {
		t.Helper()
		root := protocol.URIFromPath(writeFiles(t, map[string]string{
			"go.work":            "go 1.27.0\nuse (\n.\n./other\n)\n",
			"go.mod":             "module example.com/a\ngo 1.27.0\n",
			"a.go":               "package a\nimport \"example.com/b\"\nvar X = b.F()\n",
			"other/go.mod":       "module example.com/b\ngo 1.27.0\n",
			"other/b.go":         "package b\n" + extra,
			"vendor/modules.txt": "## workspace\n" + asset,
		}))
		opts := settings.DefaultOptions()
		opts.Env = map[string]string{"CGO_ENABLED": "0", "GOFLAGS": "-mod=vendor", "GOENV": "off", "GOEXPERIMENT": "", "GOTOOLCHAIN": "local", "GOPROXY": "off", "GOWORK": filepath.Join(root.Path(), "go.work")}
		opts.BuildFlags = []string{"-mod=vendor"}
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
		if err := s.InitializationError(); err != nil {
			t.Fatalf("workspace load failed: %v", err)
		}
		if delta := sharing.loads.Load() - before; (delta != 0) != wantLoad {
			t.Fatalf("loads = %d, want load = %t", delta, wantLoad)
		}
		for _, m := range []struct {
			id   PackageID
			path string
		}{{"example.com/a", ""}, {"example.com/b", "other"}} {
			pkg := s.MetadataGraph().Packages[m.id]
			dir := filepath.Join(root.Path(), m.path)
			if pkg == nil || pkg.Module == nil || pkg.Module.Dir != dir || pkg.Module.GoMod != filepath.Join(dir, "go.mod") || len(pkg.CompiledGoFiles) != 1 || pkg.CompiledGoFiles[0].Dir().Path() != dir {
				t.Fatalf("incorrect paths for %s: %+v", m.id, pkg)
			}
		}
		d, err := s.PackageDiagnostics(ctx, "example.com/b")
		if err != nil || (len(d[protocol.URIFromPath(filepath.Join(root.Path(), "other/b.go"))]) > 0) != wantError {
			t.Fatalf("diagnostics: %v %v", d, err)
		}
	}
	const original = "func F() int {return 1}\n"
	moduleOnly := New(nil)
	moduleOnly.SetModuleVerifier(verify, read)
	open(moduleOnly, original, "", true, false)
	open(moduleOnly, original, "", true, false)

	c := New(nil)
	c.SetModuleVerifier(verify, read)
	c.SetWorkspaceVerifier(verify)
	open(c, original, "", true, false)
	open(c, original, "", false, false)
	open(c, "func F() int {return missing}\n", "", false, true)
	open(c, original, "\n", true, false)
	open(c, "import _ \"fmt\"\n"+original, "", true, false)
}

func TestWorkspaceListScopes(t *testing.T) {
	dir := t.TempDir()
	main := moduleLoadScope{dir: dir, modulePath: "example.org/main"}
	nested := moduleLoadScope{dir: filepath.Join(dir, "other"), modulePath: "example.org/other"}
	builtin := packageLoadScope("builtin")
	query := []string{filepath.Join(dir, "..."), filepath.Join(nested.dir, "..."), "builtin"}
	key, ok := workspaceModules(dir, query, []loadScope{nested, main, builtin})
	if !ok || key == "" {
		t.Fatal("expected a complete workspace query")
	}
	if got, ok := workspaceModules(dir, query, []loadScope{main, nested, builtin}); !ok || got != key {
		t.Fatal("scope order affected the key")
	}
	renamed := nested
	renamed.modulePath = "example.org/changed"
	if other, ok := workspaceModules(dir, query, []loadScope{main, renamed, builtin}); !ok || other == key {
		t.Fatal("main module names missing from key")
	}
	outside := nested
	outside.dir = filepath.Join(filepath.Dir(dir), "outside")
	for _, row := range []struct {
		name   string
		query  []string
		scopes []loadScope
	}{
		{"external", []string{query[0], filepath.Join(outside.dir, "..."), "builtin"}, []loadScope{main, outside, builtin}},
		{"duplicate", query, []loadScope{main, main, builtin}},
		{"partial", query[1:], []loadScope{main, nested, builtin}},
		{"wrong query", []string{query[0], query[0], "builtin"}, []loadScope{main, nested, builtin}},
		{"package", query, []loadScope{main, packageLoadScope("example.org/other"), builtin}},
		{"no builtin", query, []loadScope{main, nested, main}},
	} {
		t.Run(row.name, func(t *testing.T) {
			if got, ok := workspaceModules(dir, row.query, row.scopes); ok {
				t.Fatalf("unexpected key %q", got)
			}
		})
	}
}

func TestWorkspaceListFences(t *testing.T) {
	for _, name := range []string{"complete", "files", "guard", "inputs", "dependencies", "declined", "closed"} {
		t.Run(name, func(t *testing.T) {
			var l initialLists
			v := new(View)
			key := listKey{workspace: true, root: "target"}
			inventory := listInventory{files: map[string][32]byte{"go.work": {1}}}
			l.workspace = func(context.Context, string, string, string) ([32]byte, [32]byte, listInventory, bool) {
				var inputs, fence [32]byte
				next := inventory
				switch name {
				case "files":
					next.files = map[string][32]byte{"go.work": {2}}
				case "guard":
					fence[0] = 1
				case "inputs":
					inputs[0] = 1
				case "dependencies":
					next.external[0] = 1
				}
				return inputs, fence, next, name != "declined"
			}
			finish := l.verifyHandoff(t.Context(), initialList{owner: v, key: key, inventory: inventory}, [32]byte{})
			if name == "closed" {
				l.forget(v)
			}
			finish()
			if _, ok := l.byRoot[key.root]; ok != (name == "complete") {
				t.Errorf("list published = %t", ok)
			}
		})
	}
}
