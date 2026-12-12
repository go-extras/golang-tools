// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package gocommand

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestGoBinary(t *testing.T) {
	name := "go"
	if runtime.GOOS == "windows" {
		name = "go.exe"
	}
	empty, sdk, other := t.TempDir(), t.TempDir(), t.TempDir()
	for _, dir := range []string{sdk, other} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if runtime.GOOS != "windows" {
		// A file without execute permission is not a go command.
		if err := os.WriteFile(filepath.Join(empty, name), []byte("#!/bin/sh\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	list := func(dirs ...string) string { return "PATH=" + strings.Join(dirs, string(os.PathListSeparator)) }
	for _, test := range []struct {
		name string
		env  []string
		want string
	}{
		{"no PATH", []string{"HOME=/home"}, "go"},
		{"first SDK on PATH", []string{list(empty, sdk, other)}, filepath.Join(sdk, name)},
		{"last PATH wins", []string{list(other), list(sdk)}, filepath.Join(sdk, name)},
		{"relative entries are skipped", []string{list("relative", sdk)}, filepath.Join(sdk, name)},
		{"no go command on PATH", []string{list(empty)}, "go"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := goBinary(test.env); got != test.want {
				t.Errorf("goBinary(%q) = %q, want %q", test.env, got, test.want)
			}
		})
	}
	if runtime.GOOS == "windows" {
		if got := goBinary([]string{"Path=" + sdk}); got != filepath.Join(sdk, name) {
			t.Errorf("goBinary with a Path key = %q", got)
		}
	}
}
