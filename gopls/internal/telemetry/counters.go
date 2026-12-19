// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package telemetry

import (
	"sync"

	"golang.org/x/telemetry/counter"
)

var (
	countersMu sync.Mutex
	counters   = make(map[string]*counter.Counter) // lazily populated
)

// Counter returns the counter with the given name, creating it on first
// use. Later calls with the same name return the same counter.
//
// Use Counter instead of [counter.Inc], [counter.Add] or a [counter.New]
// call that runs more than once. Each of those calls creates a new Counter,
// and x/telemetry links every incremented Counter into a process-wide list
// that it never shrinks. In a process that serves many sessions, counting
// per session or per view would then retain one Counter per increment.
// Counters with fixed names should stay package-level variables initialized
// with [counter.New].
func Counter(name string) *counter.Counter {
	countersMu.Lock()
	defer countersMu.Unlock()

	c, ok := counters[name]
	if !ok {
		c = counter.New(name)
		counters[name] = c
	}
	return c
}
