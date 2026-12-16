// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package cache

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
)

func TestSharedAnalysisSlots(t *testing.T) {
	defer SetSharing(SharingEnabled())
	cache := New(nil)
	session := func(c *Cache) analysisSlots {
		s := NewSession(t.Context(), c)
		t.Cleanup(func() { s.Shutdown(context.Background()) })
		return s.parseCache.analysisSlots
	}
	SetSharing(false)
	if session(cache) != nil {
		t.Fatal("private session competes for analysis slots")
	}
	SetSharing(true)
	slots := session(cache)
	if slots == nil || cap(slots) != 3 || session(cache) != slots || session(New(nil)) == slots {
		t.Fatal("analysis limit must be shared only inside one engine")
	}
}

func TestSharedAnalysisCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		slots := make(analysisSlots, 3)
		release := make(chan struct{})
		entered := make(chan struct{}, 10)
		done := make(chan error, 10)
		launch := func(ctx context.Context) {
			go func() {
				_, err := slots.run(ctx, func(context.Context) (*analyzeSummary, error) {
					entered <- struct{}{}
					<-release
					return nil, errors.New("failed analysis")
				})
				done <- err
			}()
		}
		for range cap(slots) {
			launch(t.Context())
		}
		synctest.Wait()
		ctx, cancel := context.WithCancel(t.Context())
		launch(ctx)
		launch(t.Context())
		synctest.Wait()
		if got := len(entered); got != cap(slots) {
			t.Fatalf("started %d package analyses, want %d", got, cap(slots))
		}
		cancel()
		synctest.Wait()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("waiting analysis: %v", err)
			}
		default:
			t.Fatal("canceled analysis still waiting")
		}
		close(release)
		synctest.Wait()
		if got := len(entered); got != cap(slots)+1 || len(done) != got || len(slots) != 0 {
			t.Fatalf("started %d, finished %d, busy slots %d", got, len(done), len(slots))
		}
	})
}
