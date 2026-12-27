// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package cache

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/tools/gopls/internal/protocol"
	"golang.org/x/tools/gopls/internal/settings"
	"golang.org/x/tools/internal/testenv"
)

// A call without the time for all packages keeps the errors of the first ones.
func TestDiagnoseGroups(t *testing.T) {
	testenv.NeedsTool(t, "go")
	t.Setenv("GOPACKAGESDRIVER", "off")
	t.Setenv("GOWORK", "off")
	ctx := t.Context()
	module := "example.test/m" + rand.Text() // no results of an earlier run
	dir := writeFiles(t, map[string]string{
		"go.mod":           "module " + module + "\ngo 1.22\n",
		"base/base.go":     "package base\nconst X = 1\n",
		"broken/broken.go": fmt.Sprintf("package broken\nimport %q\nvar S string = base.X\n", module+"/base"),
		"other/other.go":   "package other\nvar N int = \"\"\n",
	})
	root := protocol.URIFromPath(dir)
	brokenFile := protocol.URIFromPath(filepath.Join(dir, "broken", "broken.go"))
	otherFile := protocol.URIFromPath(filepath.Join(dir, "other", "other.go"))
	session := NewSession(ctx, New(nil))
	t.Cleanup(func() { session.Shutdown(ctx) })
	opts := settings.DefaultOptions()
	env, err := FetchGoEnv(ctx, root, opts)
	if err != nil {
		t.Fatal(err)
	}
	_, snap, release, err := session.NewView(ctx, &Folder{Dir: root, Name: "workspace", Options: opts, Env: *env})
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if _, err := snap.WorkspaceMetadata(ctx); err != nil { // waits for the load
		t.Fatal(err)
	}
	base, broken, other := PackageID(module+"/base"), PackageID(module+"/broken"), PackageID(module+"/other")

	expired, cancel := context.WithDeadline(ctx, time.Now())
	defer cancel()
	found, finished, err := snap.DiagnoseGroups(expired, []PackageID{broken}, []PackageID{base, other})
	if !errors.Is(err, context.DeadlineExceeded) || finished != 0 || len(found) != 0 {
		t.Errorf("without time: got %d packages, %v, %v", finished, found, err)
	}
	// The results of finished packages are kept, so another call needs less time.
	if _, finished, err = snap.DiagnoseGroups(ctx, []PackageID{base, broken}); err != nil || finished != 2 {
		t.Fatalf("one group: got %d packages, %v", finished, err)
	}
	for end := time.Now().Add(30 * time.Second); ; time.Sleep(time.Millisecond) {
		found, finished, err = snap.DiagnoseGroups(expired, []PackageID{base, broken}, []PackageID{other})
		if finished == 2 || time.Now().After(end) { // They are written in the background.
			break
		}
	}
	if !errors.Is(err, context.DeadlineExceeded) || finished != 2 || len(found) != 1 || len(found[brokenFile]) == 0 {
		t.Errorf("without time for the second group: got %d packages, %v, %v", finished, found, err)
	}
	found, finished, err = snap.DiagnoseGroups(ctx, []PackageID{broken}, []PackageID{base, other})
	if err != nil || finished != 3 || len(found[brokenFile]) == 0 || len(found[otherFile]) == 0 {
		t.Errorf("all: got %d packages, %v, %v", finished, found, err)
	}
}
