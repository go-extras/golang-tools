// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package cache

import (
	"context"
	"crypto/rand"
	"errors"
	"go/types"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/gopls/internal/file"
	"golang.org/x/tools/gopls/internal/filecache"
	"golang.org/x/tools/gopls/internal/protocol"
)

// Intercept the representability check on an integer constant. This runs
// inside types.Checker.Files, after all parsing and import work has finished.
type demandSizes struct {
	types.Sizes
	once sync.Once
	hook func()
}

func (s *demandSizes) Sizeof(t types.Type) int64 {
	s.once.Do(s.hook)
	return s.Sizes.Sizeof(t)
}

func TestAnalysisDemandDuringTypeCheck(t *testing.T) {
	testAnalysisDemand(t, "type check")
}

func TestAnalysisDemandDuringAnalyzer(t *testing.T) {
	testAnalysisDemand(t, "analyzer")
}

func TestAnalysisDemandAfterAnalyzer(t *testing.T) {
	testAnalysisDemand(t, "after analysis")
}

func testAnalysisDemand(t *testing.T, join string) {
	t.Helper()
	previous := sharing.enabled.Load()
	SetSharing(true)
	t.Cleanup(func() { SetSharing(previous) })
	root := protocol.URIFromPath(t.TempDir())
	uri := protocol.URIFromPath(filepath.Join(root.Path(), "p.go"))
	id := PackageID("example.test/demand-" + rand.Text())
	node := func() *analysisNode {
		ph := sharedTestHandle(t, root, uri, id, "p", []byte("package p\nvar N int = 1"), nil)
		ph.shareRoot = protocol.URIFromPath(t.TempDir()) // external dependency
		local, ok := sharedLocalPackageKey(ph.localInputs, ph.shareRoot)
		if ok {
			t.Fatal("external package considered relocatable")
		}
		ph.shareable, ph.sharedKey = false, sharedPackageKey(local, nil)
		cache := newParseCache(0)
		t.Cleanup(cache.stop)
		batch := newTypeCheckBatch(cache, false)
		batch.addHandles(map[PackageID]*packageHandle{id: ph})
		return &analysisNode{ph: ph, batch: batch, preds: []*analysisNode{{}}}
	}
	first, next := node(), node()
	var hook func()
	if join != "type check" {
		a := &analysis.Analyzer{Name: "handoff", Run: func(*analysis.Pass) (any, error) {
			hook()
			return nil, nil
		}}
		for _, n := range []*analysisNode{first, next} {
			n.analyzers = []*analysis.Analyzer{a}
			n.stableNames = map[*analysis.Analyzer]string{a: a.Name}
		}
	}
	key := first.cacheKey()
	if next.cacheKey() != key {
		t.Fatal("different keys for the same dependency")
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var wg sync.WaitGroup
	var ran bool
	hook = func() {
		if ran {
			t.Error("ran the same analyzer twice")
			return
		}
		ran = true
		cancel()
		if join == "after analysis" {
			return // the next edit hasn't reached this dependency yet
		}
		wg.Go(func() {
			summary, err := next.runCached(t.Context(), key)
			if err != nil || summary == nil || !summary.Compiles {
				t.Errorf("waiter did not receive a complete analysis: %+v, %v", summary, err)
			}
		})
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
			inFlightAnalyses.mu.Lock()
			f := inFlightAnalyses.cache[key]
			joined := f != nil && f.refs == 2
			inFlightAnalyses.mu.Unlock()
			if joined {
				return
			}
			time.Sleep(time.Millisecond)
		}
		t.Error("second client never joined the pending analysis")
	}
	if join == "type check" {
		first.ph.localInputs.sizes = &demandSizes{Sizes: first.ph.localInputs.sizes, hook: hook}
	}
	next.ph.localInputs.sizes = &demandSizes{Sizes: next.ph.localInputs.sizes, hook: func() {
		t.Error("type-checked the same dependency twice")
	}}
	if join == "after analysis" {
		// Hold every writer slot until the next edit has its result.
		// No disk write can bridge the gap after the future is removed.
		for range cap(cacheLimit) {
			cacheLimit <- unit{}
			defer func() { <-cacheLimit }()
		}
	}
	got, err := first.runCached(ctx, key)
	wg.Wait()
	if !ran || got != nil || !errors.Is(err, context.Canceled) {
		t.Errorf("first client: ran=%v summary=%v err=%v", ran, got, err)
	}
	if join == "after analysis" {
		if _, ok := filecache.GetMemory("analysis", key, analyzeSummaryCodec.Decode); !ok {
			t.Fatal("completed analysis was unavailable while its write waited")
		}
		s, err := next.runCached(t.Context(), key)
		if err != nil || s == nil || !s.Compiles || s.Actions["handoff"] == nil || s.Actions["handoff"].Err != "" {
			t.Errorf("next edit received an incomplete analysis: %+v, %v", s, err)
		}
	}
}

type demandRead struct{ cancel context.CancelFunc }

func (s demandRead) ReadFile(ctx context.Context, _ protocol.DocumentURI) (file.Handle, error) {
	s.cancel()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(5 * time.Second):
		return nil, errors.New("snapshot read outlived its last waiter")
	}
}

func TestAnalysisDemandDuringRead(t *testing.T) {
	previous := sharing.enabled.Load()
	SetSharing(true)
	t.Cleanup(func() { SetSharing(previous) })
	root := protocol.URIFromPath(t.TempDir())
	uri := protocol.URIFromPath(filepath.Join(root.Path(), "p.go"))
	id := PackageID("example.test/read-" + rand.Text())
	ph := sharedTestHandle(t, root, uri, id, "p", []byte("package p"), nil)
	ph.shareable = false
	cache := newParseCache(0)
	t.Cleanup(cache.stop)
	batch := newTypeCheckBatch(cache, false)
	batch.addHandles(map[PackageID]*packageHandle{id: ph})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var readErr error
	a := &analysis.Analyzer{Name: "read", Run: func(pass *analysis.Pass) (any, error) {
		_, readErr = pass.ReadFile(uri.Path())
		return nil, readErr
	}}
	n := &analysisNode{ph: ph, batch: batch, preds: []*analysisNode{{}}, fsource: demandRead{cancel},
		analyzers: []*analysis.Analyzer{a}, stableNames: map[*analysis.Analyzer]string{a: a.Name}}
	got, err := n.runCached(ctx, n.cacheKey())
	if !errors.Is(readErr, context.Canceled) || !errors.Is(err, context.Canceled) || got != nil {
		t.Errorf("read=%v, analysis=%v, summary=%v", readErr, err, got)
	}
}

// Model an edit during types.Checker.Files. Another analysis may request
// the same dependency before the checker has returned, even after the edit.
func TestAnalysisDemandHandoff(t *testing.T) {
	for _, mode := range []string{"before cancel", "after cancel", "different key", "no waiter", "waiter leaves", "ordinary"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := newFutureCache[int, int](false)
				owner, cancel := context.WithCancel(t.Context())
				defer cancel()
				waiter, leave := context.WithCancel(t.Context())
				defer leave()
				started, finish := make(chan struct{}), make(chan struct{})
				track := mode != "ordinary"
				keep := mode == "before cancel" || mode == "after cancel"
				go func() {
					v, err := c.getWithDemand(owner, 1, track, func(ctx context.Context) (int, error) {
						checkWhileNeeded(ctx, func() {
							close(started)
							<-finish
						})
						if (ctx.Err() == nil) != keep {
							t.Errorf("work cancellation after check: %v, want keep=%t", ctx.Err(), keep)
						}
						return 1, ctx.Err()
					})
					if v != 0 || !errors.Is(err, context.Canceled) {
						t.Errorf("canceled owner got %d, %v", v, err)
					}
				}()
				<-started
				if mode != "before cancel" {
					cancel()
					synctest.Wait()
				}
				if mode != "no waiter" {
					go func() {
						key := 1
						if mode == "different key" {
							key = 2
						}
						v, err := c.getWithDemand(waiter, key, track, func(context.Context) (int, error) {
							return 2, nil
						})
						switch {
						case mode == "waiter leaves":
							if v != 0 || !errors.Is(err, context.Canceled) {
								t.Errorf("canceled waiter got %d, %v", v, err)
							}
						case keep:
							if v != 1 || err != nil {
								t.Errorf("same key recomputed: %d, %v", v, err)
							}
						case v != 2 || err != nil:
							t.Errorf("independent result: %d, %v", v, err)
						}
					}()
					synctest.Wait()
				}
				cancel()
				if mode == "waiter leaves" {
					leave()
				}
				synctest.Wait()
				close(finish)
				synctest.Wait()
				if len(c.cache) != 0 {
					t.Fatal("retained a completed analysis")
				}
			})
		})
	}
}

func TestAnalysisDemandDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newFutureCache[int, int](false)
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		_, err := c.getWithDemand(ctx, 1, true, func(ctx context.Context) (int, error) {
			<-ctx.Done() // outside Files, cancellation must reach the operation
			return 0, ctx.Err()
		})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("lost deadline: %v", err)
		}
	})
}

func TestAnalysisDemandCancelsLastWaiter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newFutureCache[int, int](false)
		owner, cancel := context.WithCancel(t.Context())
		defer cancel()
		waiter, leave := context.WithCancel(t.Context())
		defer leave()
		var work context.Context
		go func() {
			_, err := c.getWithDemand(owner, 1, true, func(ctx context.Context) (int, error) {
				work = ctx
				<-ctx.Done()
				return 0, ctx.Err()
			})
			if !errors.Is(err, context.Canceled) {
				t.Errorf("owner: %v", err)
			}
		}()
		synctest.Wait()
		go func() {
			_, err := c.getWithDemand(waiter, 1, true, func(context.Context) (int, error) {
				t.Error("waiter restarted canceled work")
				return 0, nil
			})
			if !errors.Is(err, context.Canceled) {
				t.Errorf("waiter: %v", err)
			}
		}()
		synctest.Wait()
		cancel()
		synctest.Wait()
		if work.Err() != nil {
			t.Error("canceled work still needed by the waiter")
		}
		leave()
		synctest.Wait()
		if !errors.Is(work.Err(), context.Canceled) || len(c.cache) != 0 {
			t.Error("work outlived its last waiter")
		}
	})
}
