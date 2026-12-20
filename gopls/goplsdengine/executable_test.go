// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package goplsdengine_test

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"

	"golang.org/x/tools/gopls/goplsdengine"
	"golang.org/x/tools/gopls/internal/filecache"
	"golang.org/x/tools/internal/testenv"
)

// The process chooses its cache directory once. Exercise each choice in
// a fresh subprocess with a private cache, including a full digest mismatch
// under the same four-byte directory prefix.
func TestUseExecutableHash(t *testing.T) {
	const env = "GOPLS_TEST_EXECUTABLE_HASH"
	mode := os.Getenv(env)
	if mode == "" {
		testenv.NeedsExec(t)
		for _, test := range []string{"supplied", "fallback", "collision"} {
			t.Run(test, func(t *testing.T) {
				t.Setenv(env, test)
				cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestUseExecutableHash$")
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("%v\n%s", err, out)
				}
			})
		}
		return
	}

	t.Setenv("GOPLSCACHE", t.TempDir())
	if goplsdengine.UseExecutableHash([32]byte{}) {
		t.Fatal("accepted a missing digest")
	}
	sum := [32]byte{1, 2, 3, 4, 5}
	other := sum
	other[31] = 9
	want := sum
	if mode == "fallback" {
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		f, err := os.Open(exe)
		if err != nil {
			t.Fatal(err)
		}
		h := sha256.New()
		_, err = io.Copy(h, f)
		if err := errors.Join(err, f.Close()); err != nil {
			t.Fatal(err)
		}
		h.Sum(want[:0])
	}
	dir := filepath.Join(os.Getenv("GOPLSCACHE"), "gopls", fmt.Sprintf("%x", want[:4]))
	stamp := filepath.Join(dir, "exe.sha256")
	if mode != "fallback" {
		if !goplsdengine.UseExecutableHash(sum) {
			t.Fatal("refused the initial digest")
		}
		if mode == "collision" {
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(stamp, other[:], 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			key := [32]byte{byte(i)}
			_, err := filecache.Get("test", key, filecache.Bytes)
			if mode == "collision" {
				var cacheErr filecache.ErrNoCache
				if !errors.As(err, &cacheErr) {
					t.Errorf("collision error = %v", err)
				}
			} else if !errors.Is(err, filecache.ErrNotFound) {
				t.Errorf("cold read = %v", err)
			}
			if goplsdengine.UseExecutableHash(other) || goplsdengine.UseExecutableHash(sum) != (mode != "fallback") {
				t.Error("changed the executable identity after first use")
			}
		})
	}
	wg.Wait()
	data, err := os.ReadFile(stamp)
	if mode == "collision" {
		want = other
	}
	if err != nil || !bytes.Equal(data, want[:]) {
		t.Fatalf("cache stamp %x, %v, want %x", data, err, want)
	}
}
