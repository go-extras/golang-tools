// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package mcp

import (
	"testing"

	"golang.org/x/tools/gopls/internal/cache/metadata"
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
