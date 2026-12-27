// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package mcp

import (
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/tools/gopls/internal/cache"
	"golang.org/x/tools/gopls/internal/protocol"
	"golang.org/x/tools/gopls/internal/settings"
	"golang.org/x/tools/internal/testenv"
)

// diagnosticsSession loads a module in which b imports a, and c imports b.
func diagnosticsSession(t *testing.T) (session *cache.Session, dir, module string) {
	t.Helper()
	testenv.NeedsTool(t, "go")
	t.Setenv("GOPACKAGESDRIVER", "off")
	t.Setenv("GOWORK", "off")
	ctx := t.Context()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	module = "example.test/m" + rand.Text() // no results of an earlier run
	for name, content := range map[string]string{
		"go.mod":      "module " + module + "\ngo 1.22\n",
		"a/a.go":      "package a\nconst X = 1\n",
		"a/a_test.go": "package a\nvar _ = X\n",
		"b/b.go":      fmt.Sprintf("package b\nimport %q\nvar S string = a.X\n", module+"/a"),
		"c/c.go":      fmt.Sprintf("package c\nimport %q\nvar _ = b.S\n", module+"/b"),
		"d/d.go":      "package d\n",
	} {
		name = filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(name), 0o777); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte(content), 0o666); err != nil {
			t.Fatal(err)
		}
	}
	session = cache.NewSession(ctx, cache.New(nil))
	t.Cleanup(func() { session.Shutdown(ctx) })
	root, opts := protocol.URIFromPath(dir), settings.DefaultOptions()
	env, err := cache.FetchGoEnv(ctx, root, opts)
	if err != nil {
		t.Fatal(err)
	}
	_, snapshot, release, err := session.NewView(ctx, &cache.Folder{Dir: root, Name: "workspace", Options: opts, Env: *env})
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if _, err := snapshot.WorkspaceMetadata(ctx); err != nil { // waits for the load
		t.Fatal(err)
	}
	return session, dir, module
}

func TestDiagnosticOrder(t *testing.T) {
	session, dir, module := diagnosticsSession(t)
	snapshot, release, err := session.Views()[0].Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	for _, test := range []struct {
		files []string
		want  string
	}{
		{nil, "[[a a [a.test] b c d]]"},
		{[]string{"a/a.go"}, "[[a a [a.test]] [b] [c d]]"},
		{[]string{"a/a.go", "b/b.go"}, "[[a a [a.test] b] [c] [d]]"},
		{[]string{"d/d.go", "missing.go"}, "[[d] [a a [a.test] b c]]"},
	} {
		var files []string
		for _, name := range test.files {
			files = append(files, filepath.Join(dir, filepath.FromSlash(name)))
		}
		got := fmt.Sprint(diagnosticOrder(t.Context(), snapshot, files))
		if got = strings.ReplaceAll(got, module+"/", ""); got != test.want {
			t.Errorf("%v: got %s, want %s", test.files, got, test.want)
		}
	}
}

func TestDiagnosticsWithinTheTime(t *testing.T) {
	session, dir, _ := diagnosticsSession(t)
	h := &handler{session: session}
	ask := func(ctx context.Context, deadline time.Time) (string, error) {
		t.Helper()
		req := &mcp.CallToolRequest{Params: &mcp.CallToolParamsRaw{Meta: mcp.Meta{deadlineKey: float64(deadline.UnixMilli())}}}
		result, _, err := h.workspaceDiagnosticsHandler(ctx, req, workspaceDiagnosticsParams{})
		if err != nil {
			return "", err
		}
		return result.Content[0].(*mcp.TextContent).Text, nil
	}
	const none = "INCOMPLETE: there was time for 0 of 5 packages. The others can have errors, too. Repeat the call: the finished ones are kept.\n"
	if got, err := ask(t.Context(), time.Now().Add(-time.Second)); err != nil || got != none {
		t.Errorf("without time: got %q, %v, want %q", got, err, none)
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if got, err := ask(canceled, time.Now().Add(-time.Second)); err == nil {
		t.Errorf("a canceled call has an answer: %q", got)
	}
	got, err := ask(t.Context(), time.Now().Add(time.Hour))
	if want := "File `" + filepath.Join(dir, "b", "b.go") + "` has the following diagnostics:"; err != nil || !strings.HasPrefix(got, want) {
		t.Errorf("with time: got %q, %v, want %q", got, err, want)
	}
}

func TestIncompleteCheck(t *testing.T) {
	const want = "INCOMPLETE: there was time for 3 of 20 packages. Those with the files and those that import them came first. The others can have errors, too. Repeat the call: the finished ones are kept."
	if got := incompleteCheck(3, 20, true); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}
