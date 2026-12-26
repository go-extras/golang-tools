// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package mcp

import (
	"strings"
	"testing"

	"golang.org/x/tools/gopls/internal/cache/metadata"
	"golang.org/x/tools/gopls/internal/cache/symbols"
	"golang.org/x/tools/gopls/internal/protocol"
)

func TestCutPackage(t *testing.T) {
	mp := &metadata.Package{Name: "lib", PkgPath: "example.com/m/go-lib"}
	for symbol, want := range map[string]string{
		"lib.T.Method":                  "T.Method",
		"go-lib.T":                      "T",
		"m/go-lib.T":                    "T",
		"example.com/m/go-lib.T.Method": "T.Method",
		"T.Method":                      "",
		"other.T":                       "",
		"com/m/go-lib.T":                "", // not at the start of an element
		"mylib.T":                       "",
	} {
		got, ok := cutPackage(mp, symbol)
		if got != want || ok != (want != "") {
			t.Errorf("%s: got %q, %v, want %q", symbol, got, ok, want)
		}
	}
}

func TestDistinct(t *testing.T) {
	at := func(file string, line uint32) named {
		return named{name: "F", loc: protocol.Location{URI: protocol.DocumentURI("file:///" + file), Range: protocol.Range{Start: protocol.Position{Line: line}}}}
	}
	got := distinct([]named{at("a.go", 1), at("a.go", 2), at("a.go", 1), at("b.go", 1)})
	if len(got) != 3 || got[0] != at("a.go", 1) || got[1] != at("a.go", 2) || got[2] != at("b.go", 1) {
		t.Errorf("got %v", got)
	}
}

func TestSimilar(t *testing.T) {
	declare := func(names ...string) []symbols.Symbol {
		var list []symbols.Symbol
		for i, name := range names {
			list = append(list, symbols.Symbol{Name: name, Range: protocol.Range{Start: protocol.Position{Line: uint32(i)}}})
		}
		return list
	}
	index := &nameIndex{
		packages: []*metadata.Package{{Name: "store", PkgPath: "example.com/store"}, {Name: "store", PkgPath: "example.com/store", ForTest: "example.com/store"}, {Name: "app", PkgPath: "example.com/app"}},
		symbols: []*symbols.Package{
			{Files: []protocol.DocumentURI{"file:///m/store/store.go"}, Symbols: [][]symbols.Symbol{declare("DB", "DB.lockRow", "DB.unlock", "Lock", "Mem.lockRow")}},
			{Files: []protocol.DocumentURI{"file:///m/store/store.go", "file:///m/store/store_test.go"}, Symbols: [][]symbols.Symbol{declare("DB", "DB.lockRow", "DB.unlock", "Lock", "Mem.lockRow"), declare("TestLock", "TestLinkOfFile")}},
			{Files: []protocol.DocumentURI{"file:///m/app/app.go"}, Symbols: [][]symbols.Symbol{declare("lockAll", "Row.Lock", "FileLink")}},
		},
	}
	for symbol, want := range map[string]string{
		"lock":                      "Lock Row.Lock DB.unlock DB.lockRow Mem.lockRow lockAll TestLock",
		"app.Lock":                  "Row.Lock Lock lockAll DB.unlock DB.lockRow Mem.lockRow TestLock", // of the package first
		"Mem.LockRow":               "Mem.lockRow DB.lockRow",                                          // of the type first
		"example.com/app.lockAll.x": "",
		"LinkFile":                  "FileLink", // the same words
		"LockTable":                 "",
		"DB":                        "", // a part of too many names
	} {
		var got []string
		for _, n := range index.similar(symbol) {
			got = append(got, n.name)
		}
		if got := strings.Join(got, " "); got != want {
			t.Errorf("%s: got %q, want %q", symbol, got, want)
		}
	}
}

func TestNameWords(t *testing.T) {
	for name, want := range map[string]string{
		"":                "",
		"lock":            "lock",
		"LinkFile":        "link file",
		"parseHTTPHeader": "parse http header",
		"serveHTTP":       "serve http",
		"APIToken":        "api token",
		"Test_newDB":      "test new db",
		"sha256Sum":       "sha256 sum",
		"ÜberSicht":       "über sicht",
	} {
		if got := strings.Join(nameWords(name), " "); got != want {
			t.Errorf("%s: got %q, want %q", name, got, want)
		}
	}
}

func TestNoFunctionError(t *testing.T) {
	const start = "no function or method lock in the workspace. "
	e := &noFunctionError{symbol: "lock", root: "/m"}
	if got, want := e.Error(), start+"Write it as package.Function or package.Type.Method, or set file"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	e.similar = []named{{pkg: &metadata.Package{Name: "app"}, name: "Row.Lock", loc: protocol.Location{URI: "file:///m/app.go"}}}
	if got, want := e.Error(), start+"Similar names:\n- app.Row.Lock app.go:1"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestNoSymbolError(t *testing.T) {
	const start = "no symbol lock in the workspace or in a package that it imports. "
	near := func(n int) *noSymbolError {
		e := &noSymbolError{symbol: "lock", root: "/m"}
		for range n {
			e.similar = append(e.similar, named{pkg: &metadata.Package{Name: "app"}, name: "Lock", loc: protocol.Location{URI: "file:///m/app.go"}})
		}
		return e
	}
	five := "Similar names:" + strings.Repeat("\n- app.Lock app.go:1", 5)
	for n, want := range map[int]string{
		0: "Write it as package.Name, package.Type.Method or package.Type.Field. go_search finds similar names",
		1: "Similar names:\n- app.Lock app.go:1",
		5: five,
		7: five + "\n- 2 more, which go_search finds",
	} {
		if got := near(n).Error(); got != start+want {
			t.Errorf("%d names: got %q, want %q", n, got, start+want)
		}
	}
}
