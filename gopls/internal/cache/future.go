// Copyright 2024 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package cache

import (
	"context"
	"sync"
)

// A futureCache is a key-value store of "futures", which are values that might
// not yet be processed. By accessing values using [futureCache.get], the
// caller may share work with other goroutines that require the same key.
//
// This is a relatively common pattern, though this implementation includes the
// following two non-standard additions:
//
//  1. futures are cancellable and retryable. If the context being used to
//     compute the future is cancelled, it will abort the computation. If other
//     goroutes are awaiting the future, they will acquire the right to compute
//     it, and start anew.
//  2. futures may be either persistent or transient. Persistent futures are
//     the standard pattern: the results of the computation are preserved for
//     the lifetime of the cache. However, if the cache is transient
//     (persistent=false), the futures will be discarded once their value has
//     been passed to all awaiting goroutines.
//
// These specific extensions are used to implement the concurrency model of the
// [typeCheckBatch], which allows multiple operations to piggy-back on top of
// an ongoing type checking operation, requesting new packages asynchronously
// without unduly increasing the in-use memory required by the type checking
// pass.
type futureCache[K comparable, V any] struct {
	persistent bool

	mu    sync.Mutex
	cache map[K]*future[V]
}

// newFutureCache returns a futureCache that is ready to coordinate
// computations via [futureCache.get].
//
// If persistent is true, the results of these computations are stored for the
// lifecycle of cache. Otherwise, results are discarded after they have been
// passed to all awaiting goroutines.
func newFutureCache[K comparable, V any](persistent bool) *futureCache[K, V] {
	return &futureCache[K, V]{
		persistent: persistent,
		cache:      make(map[K]*future[V]),
	}
}

type future[V any] struct {
	// refs is the number of goroutines awaiting this future, to be used for
	// cleaning up transient cache entries.
	//
	// Guarded by futureCache.mu.
	refs int

	// work is present only during a demand-driven computation.
	// Guarded by futureCache.mu.
	work *futureWork

	// done is closed when the future has been fully computed.
	done chan unit

	// acquire used to select an awaiting goroutine to run the computation.
	// acquire is 1-buffered, and initialized with one unit, so that the first
	// requester starts a computation. If that computation is cancelled, the
	// requester pushes the unit back to acquire, so that another goroutine may
	// execute the computation.
	acquire chan unit

	// v and err store the result of the computation, guarded by done.
	v   V
	err error
}

// cacheFunc is the type of a future computation function.
type cacheFunc[V any] func(context.Context) (V, error)

// get retrieves or computes the value corresponding to k.
//
// If the cache if persistent and the value has already been computed, get
// returns the result of the previous computation. Otherwise, get either starts
// a computation or joins an ongoing computation. If that computation is
// cancelled, get will reassign the computation to a new goroutine as long as
// there are awaiters.
//
// Once the computation completes, the result is passed to all awaiting
// goroutines. If the cache is transient (persistent=false), the corresponding
// cache entry is removed, and the next call to get will execute a new
// computation.
//
// It is therefore the responsibility of the caller to ensure that the given
// compute function is safely retryable, and always returns the same value.
func (c *futureCache[K, V]) get(ctx context.Context, k K, compute cacheFunc[V]) (V, error) {
	return c.getWithDemand(ctx, k, false, compute)
}

// getWithDemand optionally lets a computation serve waiters even if its
// original caller is canceled. The caller still owns the computation and
// waits for it to finish before releasing any of its inputs.
func (c *futureCache[K, V]) getWithDemand(ctx context.Context, k K, track bool, compute cacheFunc[V]) (V, error) {
	if track && ctx.Err() != nil {
		var zero V
		return zero, ctx.Err()
	}
	c.mu.Lock()
	f, ok := c.cache[k]
	if !ok {
		f = &future[V]{
			done:    make(chan unit),
			acquire: make(chan unit, 1),
		}
		f.acquire <- unit{} // make available for computation
		c.cache[k] = f
	}
	f.refs++
	c.mu.Unlock()

	defer func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		f.refs--
		if f.work != nil {
			f.work.cancelIfIdle()
		}
		if f.refs == 0 && !c.persistent {
			delete(c.cache, k)
		}
	}()

	var zero V
	select {
	case <-ctx.Done():
		return zero, ctx.Err()
	case <-f.done:
		if track && ctx.Err() != nil {
			return zero, ctx.Err()
		}
		return f.v, f.err
	case <-f.acquire:
	}

	workCtx := ctx
	if track && ctx.Done() != nil {
		var cancel context.CancelFunc
		workCtx, cancel = context.WithCancel(context.WithoutCancel(ctx))
		work := &futureWork{mu: &c.mu, owner: ctx, refs: &f.refs, cancel: cancel}
		c.mu.Lock()
		f.work = work
		work.cancelIfIdle()
		c.mu.Unlock()
		stop := context.AfterFunc(ctx, func() {
			c.mu.Lock()
			defer c.mu.Unlock()
			work.cancelIfIdle()
		})
		defer stop()
		defer cancel()
		workCtx = context.WithValue(workCtx, futureWorkKey{}, work)
	}
	v, err := compute(workCtx)
	if track {
		c.mu.Lock()
		f.work = nil
		c.mu.Unlock()
	}
	if workCtx.Err() != nil {
		f.acquire <- unit{}    // hand off work to the next requester
		return zero, ctx.Err() // preserve the caller's deadline error
	}

	f.v = v
	f.err = err
	close(f.done)
	if track && ctx.Err() != nil {
		return zero, ctx.Err()
	}
	return v, err
}

type futureWorkKey struct{}

// A futureWork delays cancellation during synchronous CPU work that
// cannot observe it. A matching request may join before that work returns.
type futureWork struct {
	mu        *sync.Mutex
	owner     context.Context
	refs      *int // includes the owner
	cancel    context.CancelFunc
	computing bool // guarded by mu
}

// Caller holds w.mu.
func (w *futureWork) cancelIfIdle() {
	if !w.computing && *w.refs == 1 && w.owner.Err() != nil {
		w.cancel()
	}
}

// checkWhileNeeded brackets only the noninterruptible part of a check.
// The caller must test ctx.Err() again before using the result.
func checkWhileNeeded(ctx context.Context, check func()) {
	w, _ := ctx.Value(futureWorkKey{}).(*futureWork)
	if w == nil {
		check()
		return
	}
	w.beginComputation()
	if ctx.Err() == nil {
		check()
	}
	w.resumeCancellation()
}

// beginComputation defers cancellation until resumeCancellation or the
// future returns. Callers must check ctx.Err before starting the work
// and resume normal cancellation before any blocking I/O.
func (w *futureWork) beginComputation() {
	w.mu.Lock()
	w.cancelIfIdle()
	w.computing = true
	w.mu.Unlock()
}

func (w *futureWork) resumeCancellation() {
	w.mu.Lock()
	w.computing = false
	w.cancelIfIdle()
	w.mu.Unlock()
}
