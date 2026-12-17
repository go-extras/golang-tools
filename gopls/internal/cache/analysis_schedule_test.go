// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package cache

import (
	"crypto/rand"
	"errors"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/gopls/internal/protocol"
)

// The diamond shares one prerequisite. One intermediate result is
// requested directly and the other is needed only by the join.
func TestAnalysisReadyActions(t *testing.T) {
	c := newParseCache(time.Hour)
	t.Cleanup(c.stop)
	for _, fail := range []bool{false, true} {
		root := protocol.URIFromPath(t.TempDir())
		uri := protocol.URIFromPath(filepath.Join(root.Path(), "p.go"))
		id := PackageID("example.test/schedule-" + rand.Text())
		ph := sharedTestHandle(t, root, uri, id, "p", []byte("package p; const X=1"), nil)
		ph.shareable = false
		batch := newTypeCheckBatch(c, false)
		batch.addHandles(map[PackageID]*packageHandle{id: ph})
		calls := make(map[*analysis.Analyzer]*atomic.Int32)
		names := make(map[*analysis.Analyzer]string)
		prerequisiteError := errors.New("bad input")
		analyzer := func(name string, deps ...*analysis.Analyzer) *analysis.Analyzer {
			a := &analysis.Analyzer{Name: name, Requires: deps, ResultType: reflect.TypeFor[string]()}
			names[a] = a.Name
			calls[a] = new(atomic.Int32)
			a.Run = func(pass *analysis.Pass) (any, error) {
				calls[a].Add(1)
				for _, dep := range deps {
					if got := pass.ResultOf[dep]; got != dep.Name {
						t.Errorf("%s input %s = %v", name, dep.Name, got)
					}
				}
				if fail && name == "left" {
					return nil, prerequisiteError
				}
				return name, nil
			}
			return a
		}
		base := analyzer("base")
		left, right := analyzer("left", base), analyzer("right", base)
		join := analyzer("join", left, right)
		independent := analyzer("independent", right)
		node := &analysisNode{ph: ph, batch: batch, analyzers: []*analysis.Analyzer{join, independent, right}, stableNames: names}
		summary, err := node.run(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		for a, n := range calls {
			want := int32(1)
			if a == join && fail {
				want = 0
			}
			if got := n.Load(); got != want {
				t.Errorf("%s (fail=%t) ran %d times, want %d", a.Name, fail, got, want)
			}
		}
		for _, a := range node.analyzers {
			want := ""
			if a == join && fail {
				want = prerequisiteError.Error()
			}
			if got := summary.Actions[a.Name]; got == nil || got.Err != want {
				t.Errorf("%s (fail=%t) summary = %v, want error %q", a.Name, fail, got, want)
			}
		}
	}
}
