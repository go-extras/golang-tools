// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package golang

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"golang.org/x/tools/gopls/internal/cache"
	"golang.org/x/tools/gopls/internal/protocol"
)

func TestRenameDocumentOrder(t *testing.T) {
	ctx := t.Context()
	session := cache.NewSession(ctx, cache.New(nil))
	defer session.Shutdown(ctx)
	root := t.TempDir()
	edits := make(map[protocol.DocumentURI][]protocol.TextEdit)
	for i := 15; i >= 0; i-- {
		path := filepath.Join(root, fmt.Sprintf("f%02d.go", i))
		if err := os.WriteFile(path, []byte("package p\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		// Insertion order at the same offset matters.
		edits[protocol.URIFromPath(path)] = []protocol.TextEdit{
			{NewText: fmt.Sprintf("// file %d\n", i)}, {NewText: "// end\n"},
		}
	}
	changes, err := editsToDocChanges(ctx, session, edits)
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != len(edits) {
		t.Fatalf("got %d files, want %d", len(changes), len(edits))
	}
	for i, change := range changes {
		doc := change.TextDocumentEdit
		want := protocol.URIFromPath(filepath.Join(root, fmt.Sprintf("f%02d.go", i)))
		if doc == nil || doc.TextDocument.URI != want || !slices.Equal(protocol.AsTextEdits(doc.Edits), edits[want]) {
			t.Fatalf("change %d = %+v, want edits for %s in original order", i, doc, want)
		}
	}
}
