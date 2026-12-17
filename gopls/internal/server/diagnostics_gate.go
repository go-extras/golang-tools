// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package server

import (
	"context"
	"sync"
)

// Each server runs one live background diagnosis. A canceled pass can be
// stuck inside types.Checker.Files for a large dependency. In shared mode,
// let the next pass reach the same analysis future before that check ends.
// A burst of edits must never pin an unbounded chain of old snapshots.
type diagnosticsGate struct {
	live    chan unit
	running chan unit // optional bound on live plus canceled passes
}

func newDiagnosticsGate(shared bool) diagnosticsGate {
	g := diagnosticsGate{live: make(chan unit, 1)}
	if shared {
		g.running = make(chan unit, 2)
	}
	return g
}

type diagnosticsRun struct {
	release func()
	running chan unit
}

func (g diagnosticsGate) enter(ctx context.Context) (diagnosticsRun, error) {
	select {
	case g.live <- unit{}:
	case <-ctx.Done():
		return diagnosticsRun{}, ctx.Err()
	}
	release := func() { <-g.live }
	if g.running != nil {
		select {
		case g.running <- unit{}:
		case <-ctx.Done():
			release()
			return diagnosticsRun{}, ctx.Err()
		}
		release = sync.OnceFunc(release)
	}
	run := diagnosticsRun{release, g.running}
	if err := ctx.Err(); err != nil {
		run.finish()
		return diagnosticsRun{}, err
	}
	return run, nil
}

// A push for a single open package may coincide with a pull for the
// edited file. Let them share the analysis of that package before checking
// the rest of the workspace. Both results are still required for the push.
// Keep the usual parallel checks for private servers and other workloads.
func (r diagnosticsRun) schedule(ctx context.Context, wg *sync.WaitGroup, prioritizeOpen bool, check, analyze func()) {
	if r.running != nil && prioritizeOpen {
		wg.Go(func() {
			analyze()
			if ctx.Err() == nil {
				check()
			}
		})
		return
	}
	wg.Go(check)
	wg.Go(analyze)
}

// Only the live slot can be handed off. The owner still joins its workers
// and holds the snapshot until they return, including on cancellation.
func (r diagnosticsRun) wait(ctx context.Context, wait func()) {
	if r.running != nil {
		stop := context.AfterFunc(ctx, r.release)
		defer stop()
	}
	wait()
}

func (r diagnosticsRun) finish() {
	r.release()
	if r.running != nil {
		<-r.running
	}
}
