// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package server

import (
	"os"
	"regexp"
	"strings"
	"testing"

	"golang.org/x/tools/internal/testenv"
)

// runWithPrivateCache runs this test in a child and reports whether the
// caller is the parent. The file cache picks a directory once per process.
// A session may shut down while writes are still pending. Let the parent
// remove the directory after all writers have exited.
func runWithPrivateCache(t *testing.T) bool {
	t.Helper()
	const child = "GOPLS_TEST_PRIVATE_CACHE_CASE"
	if test := os.Getenv(child); test != "" {
		if test != t.Name() {
			t.Fatalf("private cache for %q reached %q", test, t.Name())
		}
		return false
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// -run matches each slash-separated subtest name independently.
	name := "^" + strings.ReplaceAll(regexp.QuoteMeta(t.Name()), "/", "$/^") + "$"
	cmd := testenv.CommandContext(t, t.Context(), exe, "-test.run="+name)
	dir := t.TempDir()
	cmd.Env = append(cmd.Environ(), child+"="+t.Name(), "GOPLSCACHE="+dir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("private cache test: %v\n%s", err, out)
	}
	// A mismatched -run pattern also exits successfully.
	if entries, err := os.ReadDir(dir); err != nil || len(entries) == 0 {
		t.Fatalf("private cache was not initialized by %s (ReadDir error: %v)", t.Name(), err)
	}
	return true
}
