// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package mcp

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"

	"golang.org/x/tools/go/ast/inspector"
)

func TestDescribeReference(t *testing.T) {
	const src = `package p

import "fmt"

type Map[K comparable, V any] struct{ field target }

type Source interface{ Next() target }

var first, second = target(1), target(2)

const size = len([target(3)]int{})

type target int

func (m *Map[K, V]) Get() { func() { _ = target(4) }() }

func (Map[K, V]) Value(arg target) {}

func plain() {
	local := target(5)
	var other = target(6)
	for item := range 3 { fmt.Println(item, local, other) }
}
`
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "p.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	in := inspector.New([]*ast.File{f})
	for _, test := range []struct{ marker, name, want string }{
		{"field target", "field", "the declaration, in type Map of package x/p"},
		{"field target", "target", "in type Map of package x/p"},
		{"Next()", "Next", "the declaration, in type Source of package x/p"},
		{"first, second", "second", "the declaration of package variable second of package x/p"},
		{"target(1)", "target", "in the declaration of package variable first of package x/p"},
		{"target(2)", "target", "in the declaration of package variable second of package x/p"},
		{"target(3)", "target", "in package constant size of package x/p"},
		{"target int", "target", "the declaration of type target of package x/p"},
		{"Get()", "Get", "the declaration of method (*Map).Get of package x/p"},
		{"target(4)", "target", "in method (*Map).Get of package x/p"},
		{"arg target", "target", "in method Map.Value of package x/p"},
		{"plain()", "plain", "the declaration of function plain of package x/p"},
		{"local := ", "local", "the declaration, in function plain of package x/p"},
		{"target(5)", "target", "in function plain of package x/p"},
		{"other = ", "other", "the declaration, in function plain of package x/p"},
		{"item := ", "item", "the declaration, in function plain of package x/p"},
		{"p\n", "p", "the package clause of package x/p"},
	} {
		at := strings.Index(src, test.marker) + strings.Index(test.marker, test.name)
		pos := fset.File(f.Pos()).Pos(at)
		cur, ok := in.Root().FindByPos(pos, pos+token.Pos(len(test.name)))
		if !ok {
			t.Fatalf("no syntax at %q", test.marker)
		}
		if got, want := describeReference("x/p", cur, false), "The reference is "+test.want; got != want {
			t.Errorf("%s in %q:\ngot  %s\nwant %s", test.name, test.marker, got, want)
		}
	}
}

func TestPlainReceiver(t *testing.T) {
	for in, want := range map[string]string{
		"(*T).M":                 "T.M",
		"(*lib.T).M":             "lib.T.M",
		"(T).M":                  "T.M",
		"example.com/lib.(*T).M": "example.com/lib.T.M",
		"lib.T.M":                "lib.T.M",
		"F()":                    "F()",
	} {
		if got := plainReceiver(in); got != want {
			t.Errorf("plainReceiver(%q) = %q, want %q", in, got, want)
		}
	}
}
