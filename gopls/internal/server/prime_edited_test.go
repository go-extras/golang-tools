// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package server

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/tools/gopls/internal/cache"
	"golang.org/x/tools/gopls/internal/file"
	"golang.org/x/tools/gopls/internal/protocol"
	"golang.org/x/tools/gopls/internal/settings"
	"golang.org/x/tools/internal/testenv"
)

func TestPrimeEditedPackage(t *testing.T) {
	testenv.NeedsTool(t, "go")
	if runWithPrivateCache(t) {
		return
	}
	defer cache.SetSharing(cache.SharingEnabled())
	cache.SetSharing(true)
	t.Setenv("GOPACKAGESDRIVER", "off")
	t.Setenv("GOWORK", "off")

	ctx := t.Context()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const saved = "package p\nconst X = 1\n"
	for name, src := range map[string]string{
		"go.mod":   "module example.com/prime\ngo 1.26\n",
		"p.go":     saved,
		"other.go": "package p\nconst Y = X\n",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(src), 0600); err != nil {
			t.Fatal(err)
		}
	}
	dir := protocol.URIFromPath(root)
	uri := protocol.URIFromPath(filepath.Join(root, "p.go"))
	other := protocol.URIFromPath(filepath.Join(root, "other.go"))
	opts := settings.DefaultOptions()
	opts.Env = map[string]string{"CGO_ENABLED": "0", "GOENV": "off", "GOTOOLCHAIN": "local", "GOPROXY": "off"}
	env, err := cache.FetchGoEnv(ctx, dir, opts)
	if err != nil {
		t.Fatal(err)
	}
	session := cache.NewSession(ctx, cache.New(nil))
	defer session.Shutdown(context.Background())
	view, initial, release, err := session.NewView(ctx, &cache.Folder{Dir: dir, Name: "test", Env: *env, Options: opts})
	if err != nil {
		t.Fatal(err)
	}
	initial.AwaitInitialized(ctx)
	release()

	editor := New(session, keeperTestClient{}, opts).(*server)
	edit := func(m file.Modification) {
		t.Helper()
		if _, err := session.DidModifyFiles(ctx, []file.Modification{m}); err != nil {
			t.Fatal(err)
		}
	}
	edit(file.Modification{URI: uri, Action: file.Open, Version: 1, LanguageID: "go", Text: []byte(saved)})
	edit(file.Modification{URI: uri, Action: file.Change, Version: 2, Text: []byte("package p\nconst X = missingValue\n")})
	snapshot, release, err := view.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	snapshot.AwaitInitialized(ctx)
	uris := []protocol.DocumentURI{uri}
	// On repeated runs a previous session can supply the exact same
	// overlay. Both a new check and a binding prime this snapshot.
	checks := func() int64 {
		stats := cache.GetSharingStats()
		return stats.OverlayChecks + stats.SharedBinds
	}
	before := checks()
	editor.primeEditedPackage(ctx, snapshot, uris, FromDidOpen, 0)
	editor.primeEditedPackage(ctx, snapshot, uris, FromDidChange, time.Second)
	editor.primeEditedPackage(ctx, snapshot, []protocol.DocumentURI{uri, other}, FromDidChange, 0)
	editor.primeEditedPackage(ctx, snapshot, []protocol.DocumentURI{other}, FromDidChange, 0)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	editor.primeEditedPackage(canceled, snapshot, uris, FromDidChange, 0)
	cache.SetSharing(false)
	editor.primeEditedPackage(ctx, snapshot, uris, FromDidChange, 0)
	cache.SetSharing(true)
	if n := checks() - before; n != 0 {
		t.Fatalf("checked %d overlays without an eligible edit", n)
	}

	editor.primeEditedPackage(ctx, snapshot, uris, FromDidChange, 0)
	if n := checks() - before; n != 1 {
		t.Fatalf("immediate edit checked %d overlays, want 1", n)
	}
	// The editor-facing type check must use the open package. A subsequent
	// full pass must still report errors from the unsaved buffer.
	mp, err := snapshot.NarrowestMetadataForFile(ctx, uri)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := snapshot.TypeCheck(ctx, mp.ID); err != nil {
		t.Fatal(err)
	}
	if n := checks() - before; n != 1 {
		t.Fatalf("editor rechecked the primed overlay (%d checks)", n)
	}
	diags, err := editor.diagnose(ctx, snapshot, true)
	if err != nil || len(diags[uri]) != 1 || !strings.Contains(diags[uri][0].Message, "missingValue") {
		t.Fatalf("diagnosing the broken edit: %v, %v", diags[uri], err)
	}

	edit(file.Modification{URI: uri, Action: file.Change, Version: 3, Text: []byte("package p\nconst X = 2\n")})
	fixed, release, err := view.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	editor.primeEditedPackage(ctx, fixed, uris, FromDidChange, 0)
	diags, err = editor.diagnose(ctx, fixed, true)
	if err != nil || len(diags[uri]) != 0 {
		t.Fatalf("diagnosing the repair: %v, %v", diags[uri], err)
	}
}
