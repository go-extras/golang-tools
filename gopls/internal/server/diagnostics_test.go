// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package server

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

func TestDiagnosticsDelay(t *testing.T) {
	tests := []struct {
		name       string
		configured time.Duration
		cause      ModificationSource
		want       time.Duration
	}{
		{"open/default", time.Second, FromDidOpen, maxDidOpenDiagnosticsDelay},
		{"open/large", time.Hour, FromDidOpen, maxDidOpenDiagnosticsDelay},
		{"open/equal", maxDidOpenDiagnosticsDelay, FromDidOpen, maxDidOpenDiagnosticsDelay},
		{"open/smaller", 10 * time.Millisecond, FromDidOpen, 10 * time.Millisecond},
		{"open/zero", 0, FromDidOpen, 0},
		{"change/default", time.Second, FromDidChange, time.Second},
		{"save/default", time.Second, FromDidSave, time.Second},
		{"close/default", time.Second, FromDidClose, time.Second},
		{"watched/default", time.Second, FromDidChangeWatchedFiles, time.Second},
	}
	for _, tc := range tests {
		if got := diagnosticsDelay(tc.configured, tc.cause); got != tc.want {
			t.Errorf("%s: diagnosticsDelay(%v, %v) = %v, want %v", tc.name, tc.configured, tc.cause, got, tc.want)
		}
	}
}

func TestDiagnosticsHandoff(t *testing.T) {
	for _, shared := range []bool{false, true} {
		t.Run(map[bool]string{false: "ordinary", true: "shared"}[shared], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				gate := newDiagnosticsGate(shared)
				start := func() (cancel context.CancelFunc, entered, check, finish chan struct{}) {
					ctx, cancel := context.WithCancel(t.Context())
					entered, check, finish = make(chan struct{}), make(chan struct{}), make(chan struct{})
					go func() {
						run, err := gate.enter(ctx)
						if err != nil {
							t.Error(err)
							return
						}
						defer run.finish()
						close(entered)
						<-check
						run.wait(ctx, func() { <-finish })
					}()
					synctest.Wait()
					return cancel, entered, check, finish
				}
				assertEntered := func(entered chan struct{}, want bool) {
					t.Helper()
					synctest.Wait()
					select {
					case <-entered:
						if !want {
							t.Fatal("admitted a concurrent diagnosis")
						}
					default:
						if want {
							t.Fatal("the next diagnosis cannot join an in-flight check")
						}
					}
				}
				cancel, first, checking, done := start()
				assertEntered(first, true)
				cancelNext, second, checkingNext, doneNext := start()
				assertEntered(second, false)
				cancel()
				assertEntered(second, false) // status updates still in progress
				close(checking)
				assertEntered(second, shared)
				if !shared {
					close(done)
					assertEntered(second, true)
				}
				close(checkingNext)
				synctest.Wait()
				if len(gate.live) != 1 {
					t.Fatal("gave up the live slot while the current snapshot was still needed")
				}
				cancelNext()
				if shared {
					// Both slots are draining. A canceled waiter must leave
					// the live slot free for the next edit.
					ctx, stop := context.WithCancel(t.Context())
					go func() {
						if _, err := gate.enter(ctx); !errors.Is(err, context.Canceled) {
							t.Errorf("queued diagnosis returned %v", err)
						}
					}()
					synctest.Wait()
					stop()
					synctest.Wait()
					end, third, checkingThird, doneThird := start()
					assertEntered(third, false)
					close(done)
					assertEntered(third, true)
					close(checkingThird)
					close(doneThird)
					synctest.Wait()
					end()
				}
				close(doneNext)
				synctest.Wait()
				if len(gate.live) != 0 || len(gate.running) != 0 {
					t.Fatal("leaked diagnosis slot")
				}
			})
		})
	}
}
