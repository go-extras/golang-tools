package cache

import (
	"crypto/rand"
	"go/types"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/tools/gopls/internal/cache/metadata"
	"golang.org/x/tools/gopls/internal/file"
	"golang.org/x/tools/gopls/internal/filecache"
	"golang.org/x/tools/gopls/internal/protocol"
)

func TestImportUsesSiblingExportAndLocalPositions(t *testing.T) {
	previous := sharing.enabled.Load()
	SetSharing(true)
	t.Cleanup(func() { SetSharing(previous) })

	root := t.TempDir()
	id := PackageID("example.test/import-" + rand.Text())
	build := func(checkout, source string) (*typeCheckBatch, protocol.DocumentURI) {
		root := protocol.URIFromPath(filepath.Join(root, checkout))
		uri := protocol.URIFromPath(filepath.Join(root.Path(), "p.go"))
		input := makeFakeFileHandle(uri, []byte(source))
		mp := &metadata.Package{ID: id, PkgPath: PackagePath(id), Name: "p", CompiledGoFiles: []protocol.DocumentURI{uri}}
		files := []file.Handle{input}
		inputs := &typeCheckInputs{
			id: id, pkgPath: mp.PkgPath, name: mp.Name, goFiles: files, compiledGoFiles: files,
			sizes: types.SizesFor("gc", "amd64"),
		}
		local, shareable := sharedLocalPackageKey(inputs, root)
		if !shareable {
			t.Fatal("fixture is not shareable")
		}
		batch := newTypeCheckBatch(nil, false)
		batch.addHandles(map[PackageID]*packageHandle{id: {
			mp: mp, state: validKey, key: localPackageKey(inputs),
			shareable: true, shareRoot: root, sharedKey: sharedPackageKey(local, nil),
			sharedResultKey: sharedPackageKey(local, nil), localInputs: inputs,
		}})
		return batch, uri
	}
	const source = "package p\n\ntype Export string\n"
	first, _ := build("first", source)
	resultKey := first.getHandle(id).sharedResultKey
	if _, err := first.getImportPackage(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	// The importer publishes its export asynchronously.
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, ok := filecache.GetOrFatal(sharedExportKind, resultKey, filecache.Bytes); ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("first checkout did not publish a shared export")
		}
		time.Sleep(time.Millisecond)
	}

	for _, test := range []struct {
		name, source, wantType string
		checks                 int64
	}{
		{"identical", source, "string", 0},
		{"divergent", "package p\n\ntype Export int\n", "int", 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			batch, uri := build(test.name, test.source)
			before := sharing.importChecks.Load()
			pkg, err := batch.getImportPackage(t.Context(), id)
			if err != nil {
				t.Fatal(err)
			}
			obj := pkg.Scope().Lookup("Export")
			if obj == nil || obj.Type().Underlying().String() != test.wantType {
				t.Fatalf("Export = %v; want underlying type %s", obj, test.wantType)
			}
			pos := batch.fset.Position(obj.Pos())
			if pos.Filename != uri.Path() || pos.Line != 3 || pos.Column != 6 {
				t.Errorf("Export position = %v; want %s:3:6", pos, uri.Path())
			}
			if got := sharing.importChecks.Load() - before; got != test.checks {
				t.Errorf("import checks = %d; want %d", got, test.checks)
			}
		})
	}
}
