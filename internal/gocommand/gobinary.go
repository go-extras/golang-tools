// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package gocommand

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// goBinary returns the go command that an invocation with the given
// environment runs.
//
// exec.Command resolves a name without a separator through the PATH of the
// calling process. A PATH in env, which a gopls "env" setting can supply,
// selects the go command found on that PATH instead, so that one process
// can run the go commands of different SDKs. Relative PATH entries are
// skipped, as exec.LookPath refuses their results. If env sets no PATH, or
// its PATH has no go command, the result is "go", resolved as before.
func goBinary(env []string) string {
	path, ok := lastEnv(env, "PATH")
	if !ok {
		return "go"
	}
	name := "go"
	if runtime.GOOS == "windows" {
		name = "go.exe"
	}
	for _, dir := range filepath.SplitList(path) {
		if dir == "" || !filepath.IsAbs(dir) {
			continue
		}
		candidate := filepath.Join(dir, name)
		if isExecutable(candidate) {
			return candidate
		}
	}
	return "go"
}

// lastEnv returns the last value of key in env. Keys are case-insensitive
// on Windows.
func lastEnv(env []string, key string) (string, bool) {
	for i := len(env) - 1; i >= 0; i-- {
		k, v, ok := strings.Cut(env[i], "=")
		if !ok {
			continue
		}
		if k == key || runtime.GOOS == "windows" && strings.EqualFold(k, key) {
			return v, true
		}
	}
	return "", false
}

func isExecutable(path string) bool {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	return runtime.GOOS == "windows" || info.Mode().Perm()&0o111 != 0
}
