// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package cache

import (
	"os"
	"os/exec"
	"testing"
)

// A process that links this package but never creates a cache, such as a
// goplsd relay, holds no ballast. The first cache allocates it, and a host
// that released it keeps later caches from allocating it again. The state is
// process-wide, so the check runs in a new process.
func TestBallastIsAllocatedByTheFirstCache(t *testing.T) {
	if os.Getenv("GOPLS_BALLAST_CHILD") == "1" {
		if ballast != nil {
			t.Fatal("package initialization allocated the ballast")
		}
		New(nil)
		if len(ballast) != 100*1e6 {
			t.Fatalf("New left a %d-byte ballast, want 100 MB", len(ballast))
		}
		ReleaseBallast()
		New(nil)
		if ballast != nil {
			t.Fatal("New allocated the ballast again after ReleaseBallast")
		}
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestBallastIsAllocatedByTheFirstCache$", "-test.count=1")
	cmd.Env = append(os.Environ(), "GOPLS_BALLAST_CHILD=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("child test failed: %v\n%s", err, out)
	}
}
