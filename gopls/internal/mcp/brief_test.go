// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package mcp

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/tools/gopls/internal/cache/metadata"
	"golang.org/x/tools/gopls/internal/protocol"
)

func testLocation(line uint32, elem ...string) protocol.Location {
	at := protocol.Position{Line: line}
	return protocol.Location{URI: protocol.URIFromPath(filepath.Join(elem...)), Range: protocol.Range{Start: at, End: at}}
}

func TestAlternatives(t *testing.T) {
	for query, want := range map[string][]string{
		"Open":               {"Open"},
		"Open file":          {"Open file"},
		"Open|Close|Open":    {"Open", "Close"},
		`Open\| T.Close \||`: {"Open", "T.Close"},
		"|":                  {"|"},
	} {
		if got := alternatives(query); !slices.Equal(got, want) {
			t.Errorf("%q: got %q, want %q", query, got, want)
		}
	}
}

func TestBriefSymbols(t *testing.T) {
	root, outside := filepath.Join(t.TempDir(), "root"), filepath.Join(t.TempDir(), "outside")
	symbols := []protocol.SymbolInformation{
		{Name: "lib.NewStore", Kind: protocol.Function, Location: testLocation(21, root, "lib", "store.go")},
		{Name: "NewScore", Kind: protocol.Function, Location: testLocation(2, root, "score.go")},
		{Name: "dep.NewStore.Renew", Kind: protocol.Field, Location: testLocation(8, outside, "dep.go")},
	}
	header := "Symbols that contain the query, the best first. Header.\n"
	want := header + "\tlib.NewStore (function) lib/store.go:22\n" +
		"\tdep.NewStore.Renew (field) " + filepath.ToSlash(filepath.Join(outside, "dep.go")) + ":9\n" +
		"Left out: 1 that match only roughly.\n"
	for _, query := range []string{"newstore", "'NewStore", "store new"} {
		if got := briefSymbols(root, query, " Header.", symbols, briefMaxSymbols); got != want {
			t.Errorf("%q:\ngot  %s\nwant %s", query, got, want)
		}
	}
	// Dependencies help only if the project has nothing similar.
	for _, test := range []struct {
		symbols     []protocol.SymbolInformation
		shown, left int
	}{{symbols, 2, 1}, {symbols[2:], 1, 0}, {slices.Repeat(symbols[:1], briefMaxRough+3), briefMaxRough, 3}} {
		got := briefSymbols(root, "nwstr", "", test.symbols, briefMaxSymbols)
		left := strings.Contains(got, fmt.Sprintf("\nLeft out: %d that match only roughly.\n", test.left))
		if !strings.HasPrefix(got, "No symbol contains the query. ") || strings.Count(got, "\n\t") != test.shown || left != (test.left > 0) {
			t.Errorf("rough matches, want %d and %d left out: %s", test.shown, test.left, got)
		}
	}

	var many []protocol.SymbolInformation
	for i := range briefMaxSymbols + 5 {
		many = append(many, protocol.SymbolInformation{Name: fmt.Sprintf("Item%d", i), Kind: protocol.Class, Location: testLocation(0, root, "a.go")})
	}
	got := briefSymbols(root, "item", "", many, briefMaxSymbols)
	if strings.Count(got, "(type) a.go:1\n") != briefMaxSymbols || !strings.Contains(got, "\nLeft out: 5 more. ") {
		t.Errorf("many matches: %s", got)
	}
}

func TestPackageInDirectory(t *testing.T) {
	root := t.TempDir()
	graph := &metadata.Graph{Packages: make(map[metadata.PackageID]*metadata.Package)}
	for _, mp := range []*metadata.Package{
		{ID: "example.com/m/lib", PkgPath: "example.com/m/lib"},
		{ID: "example.com/m/lib [example.com/m/lib.test]", PkgPath: "example.com/m/lib", ForTest: "example.com/m/lib"},
		{ID: "command-line-arguments", PkgPath: "command-line-arguments"},
		{ID: "example.com/m/empty", PkgPath: "example.com/m/empty"},
	} {
		if mp.PkgPath != "example.com/m/empty" {
			mp.CompiledGoFiles = []protocol.DocumentURI{protocol.URIFromPath(filepath.Join(root, "lib", "lib.go"))}
		}
		graph.Packages[mp.ID] = mp
	}
	for _, dir := range []string{"lib", "./lib", "lib/", filepath.Join(root, "lib")} {
		if mp := packageInDirectory(graph, root, dir); mp == nil || mp.ID != "example.com/m/lib" {
			t.Errorf("%s: got %v", dir, mp)
		}
	}
	for _, dir := range []string{"empty", ".", "example.com/m/other"} {
		if mp := packageInDirectory(graph, root, dir); mp != nil {
			t.Errorf("%s: got %v, want nothing", dir, mp)
		}
	}
}

func TestFormatBriefReferences(t *testing.T) {
	root := t.TempDir()
	first := protocol.URIFromPath(filepath.Join(root, "a", "a.go"))
	second := protocol.URIFromPath(filepath.Join(root, "b.go"))
	last := protocol.URIFromPath(filepath.Join(root, "b_test.go"))
	refs := map[protocol.DocumentURI][]briefReference{
		first: {{line: 2, where: "declaration", text: "func F() {"}, {line: 9, where: "in (*T).M", text: "F(F)"}, {line: 9, where: "in (*T).M", text: "F(F)"}},
		last:  {{line: 0, text: "F()"}},
	}
	for i := range briefMaxReferences - 3 {
		refs[second] = append(refs[second], briefReference{line: uint32(i), text: "F()"})
	}
	got := formatBriefReferences(root, []protocol.DocumentURI{first, second, last}, refs, 1, true)
	want := fmt.Sprintf("References: %d in 3 files, with the declaration. Paths are relative to %s\n", briefMaxReferences+1, filepath.ToSlash(root)) +
		fmt.Sprintf("The source line is shown for about %d of them, the others have only their line numbers.\n", briefMaxReferences) +
		"a/a.go\n\t3 declaration: func F() {\n\t10 in (*T).M: F(F)\nb.go\n\t1: F()\n"
	if !strings.HasPrefix(got, want) {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	// Nothing disappears without a word: the lines of the other files stay.
	if !strings.HasSuffix(got, fmt.Sprintf("\t%d: F()\nb_test.go: 1\n", briefMaxReferences-3)) {
		t.Errorf("end of the list: %s", got[len(got)-80:])
	}
}

func TestFormatManyReferences(t *testing.T) {
	root := t.TempDir()
	refs := make(map[protocol.DocumentURI][]briefReference)
	var files []protocol.DocumentURI
	for i, count := range []int{briefMaxReferences, briefMaxNumbers - 1, 2, 1} {
		file := protocol.URIFromPath(filepath.Join(root, fmt.Sprintf("f%d.go", i)))
		files = append(files, file)
		for line := range count {
			refs[file] = append(refs[file], briefReference{line: uint32(line), text: "F()"})
		}
	}
	got := formatBriefReferences(root, files, refs, 1, true)
	for _, want := range []string{
		"The files at the end have only the number of their references.\n",
		fmt.Sprintf(", %d\nf2.go: 2 references\nf3.go: 1 references\n", briefMaxNumbers-1),
	} {
		if !strings.Contains(got, want) {
			t.Errorf("the answer lacks %q, it ends with %q", want, got[len(got)-120:])
		}
	}

	// Several symbols share the limits. The first file is shown in any case.
	few := map[protocol.DocumentURI][]briefReference{files[2]: refs[files[2]], files[3]: refs[files[3]]}
	got = formatBriefReferences(root, files[2:], few, briefMaxReferences, false)
	want := "References: 3 in 2 files, with the declaration.\n" +
		"The source line is shown for about 1 of them, the others have only their line numbers.\n" +
		"f2.go\n\t1: F()\n\t2: F()\nf3.go: 1\n"
	if got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

func TestBriefLine(t *testing.T) {
	long := strings.Repeat("ж", briefMaxLine)
	content := "one\n\t two \r\n" + long
	for line, want := range []string{"one", "two", strings.Repeat("ж", briefMaxLine/2) + "...", ""} {
		if got := briefLine(content, line); got != want {
			t.Errorf("line %d: got %q, want %q", line, got, want)
		}
	}
}
