// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build !openbsd && !js && !wasip1 && !solaris && !android && !386 && !plan9

package telemetry_test

import (
	"sync"
	"testing"

	"golang.org/x/telemetry/counter"
	"golang.org/x/telemetry/counter/countertest"
	"golang.org/x/tools/gopls/internal/telemetry"
)

func TestCounterReusesCounters(t *testing.T) {
	const name = "gopls/test/counter-reuse"

	first := telemetry.Counter(name)
	if got := telemetry.Counter(name); got != first {
		t.Fatalf("Counter(%q) returned %p, then %p; want the same counter", name, first, got)
	}
	if other := telemetry.Counter(name + "-other"); other == first {
		t.Fatalf("Counter returned the same counter for %q and %q", name, name+"-other")
	}

	// A repeated lookup must not allocate: a new Counter per call is what
	// x/telemetry would retain for the life of the process.
	const runs = 100
	if allocs := testing.AllocsPerRun(runs, func() {
		telemetry.Counter(name)
	}); allocs != 0 {
		t.Errorf("Counter(%q) allocated %v times per call, want 0", name, allocs)
	}

	// Increments through the shared counter are all recorded.
	first.Inc() // register the counter and map it in the counter file
	before, err := countertest.ReadCounter(first)
	if err != nil {
		t.Fatal(err)
	}
	for range runs {
		telemetry.Counter(name).Inc()
	}
	after, err := countertest.ReadCounter(first)
	if err != nil {
		t.Fatal(err)
	}
	if got := after - before; got != runs {
		t.Errorf("counter %q grew by %d, want %d", name, got, runs)
	}
}

func TestCounterConcurrentFirstUse(t *testing.T) {
	const name = "gopls/test/counter-concurrent"

	got := make([]*counter.Counter, 8)
	var wg sync.WaitGroup
	for i := range got {
		wg.Go(func() {
			got[i] = telemetry.Counter(name)
		})
	}
	wg.Wait()
	for i, c := range got {
		if c != got[0] {
			t.Errorf("goroutine %d got counter %p, goroutine 0 got %p", i, c, got[0])
		}
	}
}
