// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package lru_test

import (
	"encoding/binary"
	"math/rand/v2"
	"slices"
	"testing"

	"golang.org/x/tools/gopls/internal/util/lru"
)

// Compare the cache with an ordered slice. Updates can unlink any entry,
// including the only entry, then evict several more to fit the new value.
func TestWeightedEvictionOrder(t *testing.T) {
	type item struct{ key, value, size int }
	const capacity = 32
	for _, keyCount := range []int{1, 2, 8, 64} {
		c := lru.New[int, int](capacity)
		r := rand.New(rand.NewPCG(12, uint64(keyCount)))
		var order []item
		used := 0
		for step := range 10_000 {
			key := r.IntN(keyCount)
			i := slices.IndexFunc(order, func(e item) bool { return e.key == key })
			if r.IntN(2) == 0 || step >= 9900 {
				v, ok := c.Get(key)
				if ok != (i >= 0) || ok && v != order[i].value {
					t.Fatalf("keys=%d step=%d Get(%d)=(%d,%t) with oldest to newest %v", keyCount, step, key, v, ok, order)
				}
				if ok {
					e := order[i]
					order = append(slices.Delete(order, i, i+1), e)
				}
				continue
			}
			size := r.IntN(2 + capacity)
			c.Set(key, step, size)
			if size > capacity {
				continue
			}
			if i >= 0 {
				used -= order[i].size
				order = slices.Delete(order, i, i+1)
			}
			for used+size > capacity {
				used -= order[0].size
				order = order[1:]
			}
			order = append(order, item{key, step, size})
			used += size
		}
	}
}

// BenchmarkResidentLookup cycles through a working set of file cache keys.
// Every lookup hits, but typically the previous hit is far back in the list.
func BenchmarkResidentLookup(b *testing.B) {
	type key struct {
		kind string
		hash [32]byte
	}
	const n = 1 << 15
	keys := make([]key, n)
	c := lru.New[key, any](100_000_000)
	for i := range keys {
		keys[i].kind = "diagnostics"
		binary.LittleEndian.PutUint64(keys[i].hash[:], uint64(i))
		c.Set(keys[i], i, 2000)
	}
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		var i int
		for pb.Next() {
			i = (i + 7919) & (n - 1)
			if v, ok := c.Get(keys[i]); !ok || v.(int) != i {
				b.Errorf("incorrect value %v, %v", v, ok)
				return
			}
		}
	})
}
