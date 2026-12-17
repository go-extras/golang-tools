// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package packages

import (
	"fmt"
	"go/build"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

func TestWorkSelector(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/m\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := &Config{Dir: root, Mode: NeedModule, Tests: true, BuildFlags: []string{"-mod=readonly"},
		Env: []string{"GOWORK=off", "GOFLAGS=-mod=readonly", "GOTOOLCHAIN=local"}}
	words := []string{filepath.Join(root, "..."), "builtin"}
	if !canListWork(cfg, words) {
		t.Fatal("single explicit read-only module rejected")
	}
	for _, override := range []string{"GOWORK=auto", "GOFLAGS=-mod=vendor", "GOFLAGS=", "GOTOOLCHAIN=auto", "GO111MODULE=off"} {
		other := *cfg
		other.Env = append(slices.Clone(cfg.Env), override)
		if canListWork(&other, words) {
			t.Errorf("accepted %s", override)
		}
	}
	for _, bad := range [][]string{words[:1], {"./...", "builtin"}, {filepath.Join(root, "sub", "..."), "builtin"}} {
		if canListWork(cfg, bad) {
			t.Errorf("accepted %q", bad)
		}
	}
	cfg.BuildFlags = []string{"-mod=vendor"}
	if canListWork(cfg, words) {
		t.Fatal("accepted explicit vendor mode")
	}
}

func TestWorkCoversLocalPattern(t *testing.T) {
	if tags := build.Default.ReleaseTags; tags[len(tags)-1] != "go1.27" {
		t.Skip("the source loader is specific to Go 1.27")
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	write := func(name, text string) {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module example.com/m\n\ngo 1.27\n")
	write("a.go", "package m\n")
	write("tagged/a.go", "//go:build notenabled\n\npackage tagged\n")
	write("tagged/child/a.go", "package child\n")
	write("tests/a_test.go", "package tests_test\n")
	write("nested/go.mod", "module example.com/nested\n")
	write("nested/bad.go", "//go:build invalid &&\n\npackage bad\n")
	write("testdata/bad.go", "//go:build invalid &&\n\npackage bad\n")
	const mode = LoadImports | NeedDeps | NeedModule | NeedTypesSizes | NeedForTest | needInternalDepsErrors
	cfg := &Config{Context: t.Context(), Dir: dir, Tests: true, BuildFlags: []string{"-mod=readonly"},
		Env: append(os.Environ(), "GOPACKAGESDRIVER=off", "CGO_ENABLED=0", "GOENV=off", "GOPROXY=off",
			"GOEXPERIMENT=", "GO111MODULE=on", "GOWORK=off", "GOFLAGS=-mod=readonly", "GOTOOLCHAIN=local")}
	for _, broken := range []bool{false, true} {
		if broken {
			write("broken/a.go", "//go:build invalid &&\n\npackage broken\n")
		}
		load := func(shared bool) []string {
			var mu sync.Mutex
			var log strings.Builder
			cfg.Logf = func(format string, args ...any) {
				mu.Lock()
				defer mu.Unlock()
				fmt.Fprintf(&log, format, args...)
			}
			cfg.Mode = mode
			if shared {
				cfg.Mode |= trySourceFiles
			}
			pkgs, err := Load(cfg, filepath.Join(dir, "..."), "builtin")
			if err != nil {
				t.Fatal(err)
			}
			if shared && (!strings.Contains(log.String(), "work builtin") || !strings.Contains(log.String(), "-find ")) {
				t.Fatal("missing whole-module query or uncovered directory check")
			}
			var got []string
			for _, pkg := range pkgs {
				if want := shared && !broken; pkg.sourceList != want {
					t.Fatalf("%s source list = %v, want %v", pkg.ID, pkg.sourceList, want)
				}
				got = append(got, fmt.Sprint(pkg.ID, pkg.GoFiles, pkg.Errors))
			}
			slices.Sort(got)
			return got
		}
		got, want := load(true), load(false)
		if !slices.Equal(got, want) || strings.Contains(strings.Join(got, "\n"), "parsing //go:build") != broken {
			t.Errorf("broken=%v: got %q, ordinary load %q", broken, got, want)
		}
	}
}
