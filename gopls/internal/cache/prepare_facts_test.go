// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package cache

import (
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"golang.org/x/tools/gopls/internal/cache/metadata"
	"golang.org/x/tools/gopls/internal/file"
	"golang.org/x/tools/gopls/internal/protocol"
	"golang.org/x/tools/gopls/internal/settings"
	"golang.org/x/tools/internal/testenv"
)

func TestFactPreparationParallelism(t *testing.T) {
	facts := analysisLimiter(nil)
	request := analysisLimiter(map[PackageID]*metadata.Package{"example.com/editor": {}})
	if got := cap(facts); got != 1 {
		t.Fatalf("fact preparation can run %d packages at once, want 1", got)
	}
	if got, want := cap(request), runtime.GOMAXPROCS(0); got != want {
		t.Fatalf("diagnostic limit = %d, want %d", got, want)
	}
	// A full speculative queue must not block a requested analysis,
	// even on a single processor.
	facts <- unit{}
	for range cap(request) {
		select {
		case request <- unit{}:
		default:
			t.Fatal("fact preparation took a slot from the request")
		}
	}
}

func TestFactPreparationLifetime(t *testing.T) {
	var l initialLists
	editor := func(root string) *View {
		return &View{viewDefinition: &viewDefinition{root: protocol.DocumentURI(root)}}
	}
	join := func(v *View, module string, want bool) (context.Context, func()) {
		t.Helper()
		ctx, finish := l.joinFacts(t.Context(), v, module)
		if (finish != nil) != want || (ctx != nil) != want {
			t.Fatalf("join %s at %s: got task=%t, want %t", module, v.root, finish != nil, want)
		}
		return ctx, finish
	}
	a, duplicate, b, c := editor("a"), editor("a"), editor("b"), editor("c")
	join(a, "m", false)
	join(a, "m", false)
	join(duplicate, "m", false)
	join(c, "other", false)
	ctx, finish := join(b, "m", true)
	join(editor("d"), "other", false) // one pass at a time
	join(editor("b"), "m", false)
	l.forget(a)
	if ctx.Err() != nil {
		t.Fatal("canceled while two roots remained")
	}
	l.forget(duplicate)
	if ctx.Err() != context.Canceled {
		t.Fatal("did not cancel after the other checkout closed")
	}
	finish()
	join(a, "m", false)             // the view has shut down
	join(editor("new"), "m", false) // the same group never repeats its pass
	_, done := join(editor("e"), "other", true)
	done()
}

func TestFactPreparationResetsAfterLastEditor(t *testing.T) {
	var l initialLists
	for range 2 {
		a := &View{viewDefinition: &viewDefinition{root: "a"}}
		b := &View{viewDefinition: &viewDefinition{root: "b"}}
		l.joinFacts(t.Context(), a, "m")
		parent, cancel := context.WithCancel(t.Context())
		ctx, finish := l.joinFacts(parent, b, "m")
		if finish == nil {
			cancel()
			t.Fatal("missing task for new pair")
		}
		cancel()
		if ctx.Err() != context.Canceled {
			t.Fatal("task survived snapshot cancellation")
		}
		l.forget(a)
		l.forget(b)
		if len(l.facts) != 0 {
			t.Fatal("kept closed editors")
		}
		finish()
	}
}

func TestPrepareDependencyFacts(t *testing.T) {
	testenv.NeedsTool(t, "go")
	defer SetSharing(SharingEnabled())
	SetSharing(true)
	t.Setenv("GOPACKAGESDRIVER", "off")
	t.Setenv("GOWORK", "off")
	ctx := t.Context()
	module := "example.test/m" + rand.Text()
	files := map[string]string{
		"go.mod":       "module " + module + "\ngo 1.26\n",
		"base/base.go": "package base\nfunc Value() int {return 1;return 0}\n",
		"lib/lib.go":   fmt.Sprintf("package lib\nimport %q\nvar Number=base.Value()\n", module+"/base"),
		"app/app.go":   fmt.Sprintf("package app\nimport %q\nvar Result=lib.Number\n", module+"/lib"),
	}
	a, b := writeFiles(t, files), writeFiles(t, files)
	c := New(nil)
	c.SetSourceVerifier(func(_ context.Context, _, _, _ string) ([32]byte, [32]byte, bool) {
		return [32]byte{}, [32]byte{}, false
	})
	open := func(dir string) (*Session, *Snapshot, []*metadata.Package) {
		t.Helper()
		root := protocol.URIFromPath(dir)
		opts := settings.DefaultOptions()
		opts.Env = map[string]string{"CGO_ENABLED": "0", "GOFLAGS": "-mod=readonly", "GOENV": "off", "GOTOOLCHAIN": "local", "GOPROXY": "off"}
		opts.BuildFlags = []string{"-mod=readonly"}
		env, err := FetchGoEnv(ctx, root, opts)
		if err != nil {
			t.Fatal(err)
		}
		session := NewSession(ctx, c)
		t.Cleanup(func() { session.Shutdown(context.Background()) })
		_, s, release, err := session.NewView(ctx, &Folder{Dir: root, Name: "workspace", Options: opts, Env: *env})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(release)
		s.AwaitInitialized(ctx)
		ws, err := s.WorkspaceMetadata(ctx)
		if err != nil || !s.CleanInitialModule() || len(ws) != 3 {
			t.Fatalf("workspace load: packages=%d error=%v initial=%v", len(ws), err, s.InitializationError())
		}
		return session, s, ws
	}
	noTask := func(s *Snapshot, ws []*metadata.Package) {
		t.Helper()
		if run := s.dependencyTask(ws); run != nil {
			run()
			t.Fatal("unexpected analysis")
		}
	}
	_, first, ws := open(a)
	noTask(first, ws)
	_, other, ws := open(a)
	noTask(other, ws)
	// An editor that's already typing does its foreground analysis
	// directly. It must not consume the group's single warmup.
	thirdDir := writeFiles(t, files)
	third, before, _ := open(thirdDir)
	if _, err := third.DidModifyFiles(ctx, []file.Modification{{
		URI:    protocol.URIFromPath(filepath.Join(thirdDir, "base", "base.go")),
		Action: file.Open, Version: 1, LanguageID: "go", Text: []byte("package base\nfunc Value() int {return 2}\n"),
	}}); err != nil {
		t.Fatal(err)
	}
	typed, releaseTyped, err := before.View().Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	defer releaseTyped()
	typedMeta, err := typed.WorkspaceMetadata(ctx)
	if err != nil {
		t.Fatal(err)
	}
	noTask(typed, typedMeta)

	session, s, ws := open(b)
	SetSharing(false)
	noTask(s, ws)
	SetSharing(true)
	run := s.dependencyTask(ws)
	if run == nil {
		t.Fatal("second checkout did not prepare facts")
	}
	run()
	noTask(s, ws)
	s.mu.Lock()
	for _, mp := range ws {
		if _, ok := s.factyAnalysisKeys.Get(mp.ID); ok != (mp.Name != "app") {
			t.Errorf("fact key for %v: got %t", mp.ID, ok)
		}
		if _, ok := s.fullAnalysisKeys.Get(mp.ID); ok {
			t.Errorf("full key for %v", mp.ID)
		}
	}
	s.mu.Unlock()
	// A warm dependency must still be diagnosed when it becomes a root.
	base := PackageID(module + "/base")
	diagnose := func(s *Snapshot, want bool) {
		t.Helper()
		mp := s.Metadata(base)
		if mp == nil {
			t.Fatalf("no metadata for %s after loading the workspace", base)
		}
		ds, err := s.Analyze(ctx, map[PackageID]*metadata.Package{base: mp}, nil)
		if err != nil {
			t.Fatal(err)
		}
		seen := false
		for _, d := range ds {
			if d.Message == "unreachable code" {
				if d.URI != protocol.URIFromPath(filepath.Join(s.Folder().Path(), "base/base.go")) {
					t.Fatalf("diagnostic in another checkout: %v", d)
				}
				seen = true
			}
		}
		if seen != want {
			t.Fatalf("unreachable=%t, want %t; diagnostics=%v", seen, want, ds)
		}
	}
	diagnose(s, true)
	path := filepath.Join(b, "base", "base.go")
	if err := os.WriteFile(path, []byte("package base\nfunc Value() int {return 1}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := session.DidModifyFiles(ctx, []file.Modification{{URI: protocol.URIFromPath(path), Action: file.Change, OnDisk: true}}); err != nil {
		t.Fatal(err)
	}
	edited, release, err := s.View().Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	// This file was created just before the load, so its first change
	// notification may invalidate the package list. Use the edited
	// snapshot's workspace, as a diagnostic request does.
	editedWS, err := edited.WorkspaceMetadata(ctx)
	if err != nil {
		t.Fatal(err)
	}
	noTask(edited, editedWS)
	diagnose(edited, false)
	diagnose(first, true)
}
