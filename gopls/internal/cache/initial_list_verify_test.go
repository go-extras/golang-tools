// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package cache

import (
	"context"
	"testing"
	"testing/synctest"

	"golang.org/x/tools/go/packages"
)

func TestInitialListVerification(t *testing.T) {
	for _, test := range []struct {
		name                    string
		wantList, wantInventory bool
	}{
		{"matching", true, true},
		{"changed inputs", false, false},
		{"changed fence", false, false},
		{"unavailable", false, false},
		{"canceled", false, false},
		{"closed", false, false},
		{"changed inventory", true, false},
		{"changed SDK", true, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				key := listKey{root: "root", sdk: "sdk", modcache: "modules", inputs: [32]byte{1}}
				fence := [32]byte{2}
				list := initialList{
					owner:     new(View),
					key:       key,
					packages:  []*packages.Package{{ID: "p"}},
					inventory: listInventory{files: map[string][32]byte{"p.go": {3}}},
				}
				started, resume := make(chan struct{}), make(chan struct{})
				var lists initialLists
				lists.verify = func(_ context.Context, root, sdk, mod string) ([32]byte, [32]byte, listInventory, bool) {
					if root != key.root || sdk != key.sdk || mod != key.modcache {
						t.Error("verified different sources")
					}
					close(started)
					<-resume
					inputs, end, inventory := key.inputs, fence, list.inventory
					switch test.name {
					case "changed inputs":
						inputs[0]++
					case "changed fence":
						end[0]++
					case "changed inventory":
						inventory.files = map[string][32]byte{"p.go": {4}}
					case "changed SDK":
						inventory.external[0]++
					}
					return inputs, end, inventory, test.name != "unavailable"
				}

				finish := lists.verifyHandoff(ctx, list, fence)
				<-started
				// The loading view may work with its own packages, but no
				// other view may consume a list while the fence is pending.
				if lists.take(new(View), key) != nil {
					t.Fatal("published before verification")
				}
				if test.name == "closed" {
					lists.forget(list.owner)
				}
				if test.name == "canceled" {
					cancel()
				}
				joined := make(chan struct{})
				go func() { finish(); close(joined) }()
				synctest.Wait()
				select {
				case <-joined:
					t.Fatal("finish returned with the verifier still running")
				default:
				}
				close(resume)
				<-joined
				got, ok := lists.byRoot[key.root]
				if ok != test.wantList || (got.inventory.files != nil) != test.wantInventory {
					t.Fatalf("published = %v, inventory = %v", ok, got.inventory.files != nil)
				}
				if ok {
					if got.owner != list.owner || got.key != key || len(got.packages) != 1 || got.packages[0] != list.packages[0] {
						t.Error("published the wrong list")
					}
					if !test.wantInventory && got.inventory.external != ([32]byte{}) {
						t.Error("retained a partial inventory")
					}
				}
			})
		})
	}
}
