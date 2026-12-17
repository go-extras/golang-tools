// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package cache

import (
	"context"
	"errors"
	"strconv"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

func TestSharedQuery(t *testing.T) {
	defer SetSharing(SharingEnabled())
	SetSharing(true)
	for _, cancelFirst := range []bool{false, true} {
		t.Run(map[bool]string{true: "cancel", false: "complete"}[cancelFirst], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const n = sharedQueryWorkers*5 + 3
				ids := make([]PackageID, n)
				handles := make(map[PackageID]*packageHandle)
				for i := range ids {
					ids[i] = PackageID(strconv.Itoa(i))
					handles[ids[i]] = &packageHandle{state: validKey}
				}

				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var seen [n]atomic.Bool
				var calls atomic.Int32
				gate := make(chan struct{})
				pre := func(i int, ph *packageHandle) bool {
					if handles[ids[i]] != ph || seen[i].Swap(true) {
						t.Errorf("wrong or repeated request at index %d", i)
					}
					calls.Add(1)
					<-gate
					return false // satisfied by the cache
				}
				done := make(chan error, 1)
				go func() { done <- newTypeCheckBatch(nil, false).query(ctx, ids, pre, nil, handles) }()
				synctest.Wait()
				if got := calls.Load(); got != sharedQueryWorkers {
					t.Errorf("first wave = %d, want %d", got, sharedQueryWorkers)
				}
				if cancelFirst {
					cancel()
				}
				close(gate)
				err := <-done
				if cancelFirst {
					if !errors.Is(err, context.Canceled) || calls.Load() != sharedQueryWorkers {
						t.Errorf("canceled after %d lookups: %v", calls.Load(), err)
					}
				} else if err != nil || calls.Load() != n {
					t.Errorf("completed %d lookups: %v", calls.Load(), err)
				}
			})
		})
	}
}
