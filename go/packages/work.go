// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package packages

import (
	"encoding/json"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// canListWork is only called for the shared engine's Go 1.27 pure source
// query. In this profile work names just the main module. In particular,
// vendor mode would also match vendored packages.
func canListWork(cfg *Config, words []string) bool {
	if !cfg.Tests || cfg.Mode&NeedModule == 0 || !filepath.IsAbs(cfg.Dir) || strings.Contains(cfg.Dir, "...") ||
		!slices.Equal(words, []string{filepath.Join(cfg.Dir, "..."), "builtin"}) ||
		!slices.Equal(cfg.BuildFlags, []string{"-mod=readonly"}) {
		return false
	}
	var work, flags, toolchain, modules string
	for _, entry := range cfg.Env {
		switch key, value, _ := strings.Cut(entry, "="); key {
		case "GOWORK":
			work = value
		case "GOFLAGS":
			flags = value
		case "GOTOOLCHAIN":
			toolchain = value
		case "GO111MODULE":
			modules = value
		}
	}
	if work != "off" || flags != "-mod=readonly" || toolchain != "local" || modules == "off" {
		return false
	}
	info, err := os.Lstat(filepath.Join(cfg.Dir, "go.mod"))
	return err == nil && info.Mode().IsRegular()
}

// work avoids resolving each local directory with build.ImportDir before
// loading its package. Its faster scanner can also miss errors, notably a
// directory whose only file has an invalid //go:build expression. Ask the
// same go command to expand the original filesystem pattern in each
// uncovered subtree. Never combine partial answers from the two lists.
func (state *golistState) workCoversModule(seen map[string]*jsonPackage) bool {
	root := state.cfg.Dir
	dirs := make(map[string]bool)
	for _, p := range seen {
		if !p.DepOnly && p.ForTest == "" && p.Module != nil && p.Module.Main && p.Module.Dir == root {
			dirs[p.Dir] = true
		}
	}
	if len(dirs) == 0 {
		return false
	}
	var missing []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := state.cfg.Context.Err(); err != nil {
			return err
		}
		if path == root {
			if !d.IsDir() {
				return fs.ErrInvalid
			}
			return nil
		}
		name := d.Name()
		if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			if name == "testdata" {
				return fs.SkipDir
			}
			if info, err := os.Stat(filepath.Join(path, "go.mod")); err == nil && !info.IsDir() {
				return fs.SkipDir
			} else if err != nil && !os.IsNotExist(err) {
				return err
			}
			return nil
		}
		dir := filepath.Dir(path)
		if !dirs[dir] && strings.HasSuffix(name, ".go") {
			// Bound both the argument list and work on heavily filtered trees.
			if dir == root || len(missing) >= 128 || strings.Contains(dir, "...") {
				return fs.ErrInvalid
			}
			missing = append(missing, filepath.Join(dir, "..."))
			// This pattern also covers all remaining children of dir.
			return fs.SkipDir
		}
		return nil
	})
	if err != nil || len(missing) == 0 {
		return err == nil
	}
	// A failed command cannot prove an empty match, even if go/packages
	// would normally recover some packages from its partial output.
	inv := state.cfgInvocation()
	inv.Verb = "list"
	inv.Args = append([]string{"-e", "-find", "-buildvcs=false", "-json=ImportPath,Dir,Error,Incomplete", "-mod=readonly", "--"}, missing...)
	buf, _, _, err := state.runner.RunRaw(state.cfg.Context, inv)
	if err != nil {
		return false
	}
	dec := json.NewDecoder(buf)
	for {
		var p jsonPackage
		if err := dec.Decode(&p); err == io.EOF {
			return true
		} else if err != nil || p.Error != nil || p.Incomplete {
			return false
		}
		match := seen[p.ImportPath]
		if match == nil || match.DepOnly || p.Dir != match.Dir {
			return false
		}
	}
}
