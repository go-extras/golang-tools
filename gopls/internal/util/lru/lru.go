// Copyright 2023 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// The lru package implements a fixed-size in-memory LRU cache.
package lru

import (
	"fmt"
	"sync"
)

// A Cache is a fixed-size in-memory LRU cache, storing values of type V keyed
// by keys of type K.
type Cache[K comparable, V any] struct {
	impl *cache
}

// Get retrieves the value for the specified key.
// If the key is found, its access time is updated.
//
// The second result reports whether the key was found.
func (c *Cache[K, V]) Get(key K) (V, bool) {
	v, ok := c.impl.get(key)
	if !ok {
		var zero V
		return zero, false
	}
	// Handle untyped nil explicitly to avoid a panic in the type assertion
	// below.
	if v == nil {
		var zero V
		return zero, true
	}
	return v.(V), true
}

// Set stores a value for the specified key, using its given size to update the
// current cache size, evicting old entries as necessary to fit in the cache
// capacity.
//
// Size must be a non-negative value. If size is larger than the cache
// capacity, the value is not stored and the cache is not modified.
func (c *Cache[K, V]) Set(key K, value V, size int) {
	c.impl.set(key, value, size)
}

// Clear drops the cached values without changing the capacity or
// invalidating values already returned by Get.
func (c *Cache[K, V]) Clear() {
	impl := c.impl
	impl.mu.Lock()
	defer impl.mu.Unlock()
	impl.m = make(map[any]*entry)
	impl.oldest, impl.newest = nil, nil
	impl.used = 0
}

// New creates a new Cache with the given capacity, which must be positive.
//
// The cache capacity uses arbitrary units, which are specified during the Set
// operation.
func New[K comparable, V any](capacity int) *Cache[K, V] {
	if capacity == 0 {
		panic("zero capacity")
	}

	return &Cache[K, V]{&cache{
		capacity: capacity,
		m:        make(map[any]*entry),
	}}
}

// cache is the non-generic implementation of [Cache].
//
// (Using a generic wrapper around a non-generic impl avoids unnecessary
// "stenciling" or code duplication.)
type cache struct {
	capacity int

	mu   sync.Mutex
	used int            // used capacity, in user-specified units
	m    map[any]*entry // k/v lookup
	// A hit or insertion moves one entry to the end. Keep entries in
	// recency order so even a hit on the oldest entry takes constant
	// time under the lock, independent of the number of cached keys.
	oldest, newest *entry
}

type entry struct {
	key          any
	value        any
	size         int // caller-specified size
	older, newer *entry
}

func (c *cache) get(key any) (any, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if e, ok := c.m[key]; ok { // cache hit
		if e != c.newest {
			c.unlink(e)
			c.appendRecent(e)
		}
		return e.value, true
	}

	return nil, false
}

func (c *cache) set(key, value any, size int) {
	if size < 0 {
		panic(fmt.Sprintf("size must be non-negative, got %d", size))
	}
	if size > c.capacity {
		return // uncacheable
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	// Remove the existing cache entry for key, if it exists.
	e, ok := c.m[key]
	if ok {
		c.used -= e.size
		c.unlink(e)
		delete(c.m, key)
	}

	// Evict entries until the new value will fit.
	newUsed := c.used + size
	if newUsed < 0 {
		return // integer overflow; return silently
	}
	c.used = newUsed
	for c.used > c.capacity {
		// evict oldest entry
		e = c.oldest
		c.unlink(e)
		c.used -= e.size
		delete(c.m, e.key)
	}

	// Store the new value.
	// Opt: e is evicted, so it can be reused to reduce allocation.
	if e == nil {
		e = new(entry)
	}
	e.key = key
	e.value = value
	e.size = size
	c.m[e.key] = e
	c.appendRecent(e)
}

func (c *cache) unlink(e *entry) {
	if e.older != nil {
		e.older.newer = e.newer
	} else {
		c.oldest = e.newer
	}
	if e.newer != nil {
		e.newer.older = e.older
	} else {
		c.newest = e.older
	}
	e.newer = nil
	e.older = nil
}

func (c *cache) appendRecent(e *entry) {
	e.older = c.newest
	if c.newest != nil {
		c.newest.newer = e
	} else {
		c.oldest = e
	}
	c.newest = e
}
