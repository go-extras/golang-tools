// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package server

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/tools/gopls/internal/cache"
	"golang.org/x/tools/gopls/internal/file"
	"golang.org/x/tools/gopls/internal/protocol"
	"golang.org/x/tools/gopls/internal/settings"
	"golang.org/x/tools/internal/testenv"
)

type keeperTestClient struct{ protocol.ClientCloser }

func (keeperTestClient) PublishDiagnostics(context.Context, *protocol.PublishDiagnosticsParams) error {
	return nil
}

// A clean package list does not imply a clean type check. A code action may
// need the full pushed diagnostic even after a successful keeper handshake.
func TestKeeperDiagnostics(t *testing.T) {
	t.Run("source", func(t *testing.T) { testKeeperDiagnostics(t, "0") })
	t.Run("compiled", func(t *testing.T) { testKeeperDiagnostics(t, "1") })
}

func testKeeperDiagnostics(t *testing.T, cgo string) {
	testenv.NeedsTool(t, "go")
	if runWithPrivateCache(t) {
		return
	}
	defer cache.SetSharing(cache.SharingEnabled())
	cache.SetSharing(true)
	t.Setenv("GOPACKAGESDRIVER", "off")
	t.Setenv("GOWORK", "off")
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for name, src := range map[string]string{
		"go.mod": "module example.com/keeper\ngo 1.26\n",
		"p.go":   "package p\nvar _ = doesNotExist\n",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(src), 0600); err != nil {
			t.Fatal(err)
		}
	}
	ctx := t.Context()
	opts := settings.DefaultOptions()
	opts.ClientInfo.Name = "goplsd-keeper"
	opts.Env = map[string]string{"CGO_ENABLED": cgo, "GOFLAGS": "-mod=readonly", "GOENV": "off", "GOEXPERIMENT": "", "GOTOOLCHAIN": "local", "GOPROXY": "off"}
	opts.BuildFlags = []string{"-mod=readonly"}
	dir := protocol.URIFromPath(root)
	env, err := cache.FetchGoEnv(ctx, dir, opts)
	if err != nil {
		t.Fatal(err)
	}
	if env.GoVersion != 27 {
		t.Skip("requires Go 1.27")
	}
	session := cache.NewSession(ctx, cache.New(nil))
	defer session.Shutdown(context.Background())
	_, snapshot, release, err := session.NewView(ctx, &cache.Folder{Dir: dir, Name: "test", Env: *env, Options: opts})
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	snapshot.AwaitInitialized(ctx)
	if !snapshot.CleanInitialModule() || snapshot.CleanInitialSources() != (cgo == "0") {
		t.Fatalf("initial module=%t, sources=%t, err=%v", snapshot.CleanInitialModule(), snapshot.CleanInitialSources(), snapshot.InitializationError())
	}
	file := protocol.URIFromPath(filepath.Join(root, "p.go"))
	// Even when the client supplies the keeper name an editor gets the error.
	editor := New(session, keeperTestClient{}, opts).(*server)
	diags, err := editor.diagnose(ctx, snapshot, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(diags[file]) != 1 {
		t.Fatalf("editor diagnostics = %v", diags[file])
	}
	pd := cache.ToProtocolDiagnostics(diags[file]...)[0]
	pd.Data = nil
	saved := NewKeeper(session, keeperTestClient{}, opts).(*server)
	saved.diagnoseSnapshot(ctx, snapshot, nil, 0)
	if len(saved.findMatchingDiagnostics(file, pd)) != 0 {
		t.Fatal("keeper eagerly checked packages")
	}
	_, err = saved.codeActionsMatchingDiagnostics(ctx, file, snapshot, []protocol.Diagnostic{pd}, func(protocol.CodeActionKind) bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	if len(saved.findMatchingDiagnostics(file, pd)) != 1 {
		t.Fatal("unbundled lookup did not recover the diagnostic")
	}
}

// After a saved edit, the keeper prepares the affected packages if there are
// few. It does not check a whole module that imports the edited package.
func TestKeeperPreparesFewPackages(t *testing.T) {
	testenv.NeedsTool(t, "go")
	if runWithPrivateCache(t) {
		return
	}
	defer cache.SetSharing(cache.SharingEnabled())
	cache.SetSharing(true)
	t.Setenv("GOPACKAGESDRIVER", "off")
	t.Setenv("GOWORK", "off")
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	write := func(name, src string) protocol.DocumentURI {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(src), 0600); err != nil {
			t.Fatal(err)
		}
		return protocol.URIFromPath(path)
	}
	write("go.mod", "module example.com/keeper\ngo 1.26\n")
	wide := write("wide/p.go", "package wide\n\nconst C = 1\n")
	narrow := write("narrow/p.go", "package narrow\n\nconst C = 1\n")
	write("user/p.go", "package user\n\nimport \"example.com/keeper/narrow\"\n\nconst C = narrow.C\n")
	for i := range maxPreparedPackages {
		write(fmt.Sprintf("many/p%d/p.go", i), "package p\n\nimport \"example.com/keeper/wide\"\n\nconst C = wide.C\n")
	}
	ctx := t.Context()
	opts := settings.DefaultOptions()
	opts.Env = map[string]string{"CGO_ENABLED": "0", "GOFLAGS": "-mod=readonly", "GOENV": "off", "GOEXPERIMENT": "", "GOTOOLCHAIN": "local", "GOPROXY": "off"}
	opts.BuildFlags = []string{"-mod=readonly"}
	dir := protocol.URIFromPath(root)
	env, err := cache.FetchGoEnv(ctx, dir, opts)
	if err != nil {
		t.Fatal(err)
	}
	session := cache.NewSession(ctx, cache.New(nil))
	defer session.Shutdown(context.Background())
	view, _, release, err := session.NewView(ctx, &cache.Folder{Dir: dir, Name: "test", Env: *env, Options: opts})
	if err != nil {
		t.Fatal(err)
	}
	release()
	saved := NewKeeper(session, keeperTestClient{}, opts).(*server)
	for _, test := range []struct {
		edited protocol.DocumentURI
		want   int64
	}{{narrow, 2}, {wide, 0}} {
		if err := os.WriteFile(test.edited.Path(), []byte("package "+filepath.Base(filepath.Dir(test.edited.Path()))+"\n\nconst C = 2\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := session.DidModifyFiles(ctx, []file.Modification{{URI: test.edited, Action: file.Change, OnDisk: true}}); err != nil {
			t.Fatal(err)
		}
		snapshot, release, err := view.Snapshot()
		if err != nil {
			t.Fatal(err)
		}
		snapshot.AwaitInitialized(ctx)
		before := cache.GetSharingStats()
		saved.diagnoseSnapshot(ctx, snapshot, []protocol.DocumentURI{test.edited}, 0)
		after := cache.GetSharingStats()
		release()
		if got := after.SyntaxChecks - before.SyntaxChecks; got != test.want {
			t.Errorf("an edit of %s checked %d packages, want %d", test.edited, got, test.want)
		}
	}
}
