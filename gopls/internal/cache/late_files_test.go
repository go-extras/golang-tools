// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package cache

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	"golang.org/x/tools/gopls/internal/file"
	"golang.org/x/tools/gopls/internal/protocol"
	"golang.org/x/tools/gopls/internal/settings"
	"golang.org/x/tools/internal/testenv"
)

// Opening a test file with an extra import must invalidate the test variant
// without discarding the metadata for the ordinary package.
func TestLateTestFileOverlay(t *testing.T) {
	testenv.NeedsTool(t, "go")
	t.Setenv("GOPACKAGESDRIVER", "off")
	t.Setenv("GOWORK", "off")
	ctx := t.Context()
	dir := writeFiles(t, map[string]string{
		"go.mod":    "module example.test/p\ngo 1.22\n",
		"p.go":      "package p\n",
		"p_test.go": "package p\n",
	})
	path := filepath.Join(dir, "p_test.go")
	// Force the uncertain timestamp even when the initial load takes a while.
	recent := time.Now().Add(time.Minute)
	if err := os.Chtimes(path, recent, recent); err != nil {
		t.Fatal(err)
	}
	root, uri := protocol.URIFromPath(dir), protocol.URIFromPath(path)
	session := NewSession(ctx, New(nil))
	t.Cleanup(func() { session.Shutdown(ctx) })
	opts := settings.DefaultOptions()
	env, err := FetchGoEnv(ctx, root, opts)
	if err != nil {
		t.Fatal(err)
	}
	view, snap, release, err := session.NewView(ctx, &Folder{Dir: root, Name: "workspace", Options: opts, Env: *env})
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if _, err := snap.WorkspaceMetadata(ctx); err != nil {
		t.Fatal(err)
	}
	const pkg = "example.test/p"
	const variant = "example.test/p [example.test/p.test]"
	if !snap.lateFiles[uri] || snap.Metadata(pkg) == nil || snap.Metadata(variant) == nil {
		t.Fatal("expected a recent test file and both variants")
	}
	if _, err := session.DidModifyFiles(ctx, []file.Modification{{
		URI: uri, Action: file.Open, Version: 1, LanguageID: "go",
		Text: []byte("package p\nimport _ \"fmt\"\n"),
	}}); err != nil {
		t.Fatal(err)
	}
	edited, release, err := view.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if edited.Metadata(pkg) == nil {
		t.Error("opening a test file invalidated the ordinary package")
	}
	if edited.Metadata(variant) != nil {
		t.Error("the test variant kept stale imports")
	}
}

// The go command lists the packages, and then the session reads their files. In
// between, files can change. The session learns about them only after it has
// read the new state, but it has to list their packages again.
func TestFilesThatChangeDuringALoad(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs a shell script")
	}
	testenv.NeedsTool(t, "go")
	goCommand, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOPACKAGESDRIVER", "off")
	t.Setenv("GOWORK", "off")
	ctx := t.Context()
	dir := writeFiles(t, map[string]string{
		"go.mod":         "module example.test/m\ngo 1.22\n",
		"a/a.go":         "package a\n\nfunc A() {}\n",
		"a/gone.go":      "package a\n\nfunc Gone() {}\n",
		"a/gone_test.go": "package a\n\nfunc helper() {}\n",
		"b/b.go":         "package b\n",
		"c/c.go":         "package c\n",
	})
	in := func(name string) string { return filepath.Join(dir, filepath.FromSlash(name)) }
	// The two files that receive no notification must predate the listing
	// even on a filesystem that rounds the modification time to a second.
	old := time.Now().Add(-time.Minute)
	for _, name := range []string{"a/a.go", "c/c.go"} {
		if err := os.Chtimes(in(name), old, old); err != nil {
			t.Fatal(err)
		}
	}
	script := fmt.Sprintf("#!/bin/sh\n%q \"$@\"\ncode=$?\ncase \"$*\" in\n*...*)\n\tif [ ! -e %[2]q ]; then\n\t\ttouch %[2]q\n\t\trm %q %q\n\t\tprintf 'package b\\n\\nimport \"example.test/m/a\"\\n\\nvar _ = a.A\\n' > %q\n\tfi\nesac\nexit $code\n",
		goCommand, filepath.Join(t.TempDir(), "done"), in("a/gone.go"), in("a/gone_test.go"), in("b/b.go"))
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "go"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(filepath.ListSeparator)+os.Getenv("PATH"))

	root := protocol.URIFromPath(dir)
	session := NewSession(ctx, New(nil))
	t.Cleanup(func() { session.Shutdown(ctx) })
	opts := settings.DefaultOptions()
	env, err := FetchGoEnv(ctx, root, opts)
	if err != nil {
		t.Fatal(err)
	}
	view, snap, release, err := session.NewView(ctx, &Folder{Dir: root, Name: "workspace", Options: opts, Env: *env})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := snap.WorkspaceMetadata(ctx); err != nil { // waits for the load
		t.Fatal(err)
	}
	release()
	if _, err := os.Stat(in("a/gone.go")); err == nil {
		t.Fatal("the load has not used the script")
	}

	gone := []protocol.DocumentURI{protocol.URIFromPath(in("a/gone.go")), protocol.URIFromPath(in("a/gone_test.go"))}
	changes := []file.Modification{
		{URI: gone[0], Action: file.Delete, OnDisk: true}, {URI: gone[1], Action: file.Delete, OnDisk: true},
		{URI: protocol.URIFromPath(in("b/b.go")), Action: file.Change, OnDisk: true},
	}
	if _, err := session.DidModifyFiles(ctx, changes); err != nil {
		t.Fatal(err)
	}
	snap, release, err = view.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	packages, err := snap.WorkspaceMetadata(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, mp := range packages {
		for _, uri := range gone {
			if slices.Contains(mp.CompiledGoFiles, uri) {
				t.Errorf("%s still has %s", mp.ID, uri.Base())
			}
		}
		if _, err := snap.Symbols(ctx, mp.ID); err != nil {
			t.Errorf("symbols of %s: %v", mp.ID, err)
		}
		if mp.ID == "example.test/m/b" && len(mp.DepsByImpPath) != 1 {
			t.Errorf("imports of b: %v", mp.DepsByImpPath)
		}
	}
	if len(snap.lateFiles) != 0 {
		t.Errorf("files that would be listed again: %v", snap.lateFiles)
	}
}
