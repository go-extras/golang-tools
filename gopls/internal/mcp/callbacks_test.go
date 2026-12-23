// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package mcp

import (
	"context"
	"slices"
	"testing"

	"golang.org/x/tools/gopls/internal/protocol"
)

func TestOutermostFirst(t *testing.T) {
	// The walk goes outward, so the nearest condition comes first.
	got := outermostFirst([]string{"c", "a", "b", "a"})
	if want := []string{"b", "a", "c"}; !slices.Equal(got, want) {
		t.Errorf("outermostFirst = %q, want %q", got, want)
	}
}

func TestPathFilterNames(t *testing.T) {
	f := newPathFilter([]string{" lib.(*T).Method ", "./lib/", "example.com/lib"})
	if want := []string{"lib.T.Method", "lib", "example.com/lib"}; !slices.Equal(f.names, want) {
		t.Errorf("names = %q, want %q", f.names, want)
	}
	if got := f.all(); got != 0b111 {
		t.Errorf("all = %b, want 111", got)
	}
	if got := newPathFilter(nil).all(); got != 0 {
		t.Errorf("all of an empty filter = %b, want 0", got)
	}
}

func TestRouteFilters(t *testing.T) {
	// main calls quick, and also slow through first and second.
	node := func(name string, offset int) *callNode {
		return &callNode{name: name, key: callKey{offset: offset}}
	}
	main, quick, first, second, target := node("main.main", 1), node("lib.quick", 2), node("lib.first", 3), node("lib.second", 4), node("lib.target", 5)
	from := func(nodes ...*callNode) (c calls) {
		for i, n := range nodes {
			c.edges = append(c.edges, callEdge{node: n, sites: []callSite{{uri: protocol.DocumentURI("file:///x.go"), line: uint32(i)}}})
		}
		return c
	}
	for _, test := range []struct {
		name           string
		through, avoid []string
		want           []string
	}{
		{name: "shortest", want: []string{"lib.quick", "lib.target"}},
		{name: "through", through: []string{"second"}, want: []string{"lib.first", "lib.second", "lib.target"}},
		{name: "through two", through: []string{"second", "first"}, want: []string{"lib.first", "lib.second", "lib.target"}},
		{name: "avoid", avoid: []string{"lib.quick"}, want: []string{"lib.first", "lib.second", "lib.target"}},
		{name: "avoid the start", avoid: []string{"main"}, want: []string{"lib.quick", "lib.target"}},
		{name: "contradiction", through: []string{"first"}, avoid: []string{"second"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			w := &callWalker{
				through: newPathFilter(test.through),
				avoid:   newPathFilter(test.avoid),
				callersOf: map[callKey]calls{
					target.key: from(quick, second), second.key: from(first), first.key: from(main), quick.key: from(main),
				},
			}
			// Without a snapshot the names are known from the start.
			for _, f := range []*pathFilter{w.through, w.avoid} {
				for _, n := range []*callNode{main, quick, first, second, target} {
					f.known[n.key] = f.matchName(n.name, n.name)
				}
			}
			path := w.route(context.Background(), []*callNode{main}, target, func(callStep, bool) callCost { return callCost{steps: 1} })
			var got []string
			for _, s := range path {
				got = append(got, s.to.name)
			}
			if !slices.Equal(got, test.want) {
				t.Errorf("route = %q, want %q", got, test.want)
			}
		})
	}
}
