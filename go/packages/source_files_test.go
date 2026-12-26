// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package packages

import (
	"slices"
	"testing"

	"golang.org/x/tools/internal/packagesinternal"
)

func TestSourceFileSelection(t *testing.T) {
	const mode = LoadImports | NeedDeps | NeedTypesSizes | needInternalDepsErrors | trySourceFiles
	needsCompiler.Store("/needs/cgo", true)
	defer needsCompiler.Delete("/needs/cgo")
	base := []string{"CGO_ENABLED=1", "GOENV=off", "CGO_ENABLED=0", "GOFLAGS=-mod=readonly"}
	for _, test := range []struct {
		name   string
		change func(*Config)
		want   bool
	}{
		{"pure Go profile", func(*Config) {}, true},
		{"vendor and tags", func(c *Config) {
			c.Env = append(c.Env, "GOFLAGS=-mod=vendor")
			c.BuildFlags = []string{"-tags=netgo,other"}
		}, true},
		{"not shared", func(c *Config) { c.Mode &^= trySourceFiles }, false},
		{"implicit target", func(c *Config) { c.Env = nil }, false},
		{"cgo on Linux", func(c *Config) { c.Env = append(c.Env, "CGO_ENABLED=1", "GOOS=linux") }, false},
		{"cgo for an unknown target", func(c *Config) { c.Env = append(c.Env, "CGO_ENABLED=1") }, false},
		{"cgo on macOS", func(c *Config) { c.Env = append(c.Env, "GOOS=darwin", "CGO_ENABLED=1") }, true},
		{"cgo after a failed attempt", func(c *Config) {
			c.Env = append(c.Env, "GOOS=darwin", "CGO_ENABLED=1")
			c.Dir = "/needs/cgo"
		}, false},
		{"go env file", func(c *Config) { c.Env = append(c.Env, "GOENV=/some/file") }, false},
		{"experiment", func(c *Config) { c.Env = append(c.Env, "GOEXPERIMENT=simd") }, false},
		{"coverage", func(c *Config) { c.Env = append(c.Env, "GOFLAGS=-cover") }, false},
		{"compiler", func(c *Config) { c.BuildFlags = []string{"-compiler=gccgo"} }, false},
		{"unsaved buffer", func(c *Config) { c.Overlay = map[string][]byte{"p.go": []byte("package p")} }, false},
		{"export", func(c *Config) { c.Mode |= NeedExportFile }, false},
		{"partial graph", func(c *Config) { c.Mode &^= NeedDeps }, false},
		{"syntax", func(c *Config) { c.Mode |= NeedSyntax }, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := &Config{Mode: mode, Env: slices.Clone(base)}
			test.change(cfg)
			if got := canUseSourceFiles(cfg, 27); got != test.want {
				t.Errorf("canUseSourceFiles = %v, want %v", got, test.want)
			}
			for _, version := range []int{26, 28} {
				if canUseSourceFiles(cfg, version) {
					t.Errorf("shortcut on Go 1.%d", version)
				}
			}
		})
	}
}

func TestSourceFilesRetry(t *testing.T) {
	for _, test := range []struct {
		name string
		pkg  jsonPackage
		want bool
	}{
		{"normal", jsonPackage{GoFiles: []string{"p.go"}, SFiles: []string{"func.s"}}, false},
		{"ignored cgo", jsonPackage{IgnoredGoFiles: []string{"c.go"}}, false},
		{"incomplete", jsonPackage{Incomplete: true}, true},
		{"load error", jsonPackage{Error: &packagesinternal.PackageError{}}, true},
		{"dependency", jsonPackage{DepsErrors: []*packagesinternal.PackageError{{}}}, true},
		{"cgo", jsonPackage{CgoFiles: []string{"c.go"}}, true},
		{"swig", jsonPackage{SwigFiles: []string{"c.swig"}}, true},
		{"swig cxx", jsonPackage{SwigCXXFiles: []string{"c.swigcxx"}}, true},
		{"simd", jsonPackage{Imports: []string{"simd"}}, true},
		{"simd test", jsonPackage{TestImports: []string{"simd"}}, true},
		{"simd external test", jsonPackage{XTestImports: []string{"simd"}}, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := test.pkg.needsCompilerInputs(); got != test.want {
				t.Errorf("retry = %v, want %v", got, test.want)
			}
		})
	}
}
