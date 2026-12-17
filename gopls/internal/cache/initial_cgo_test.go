// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package cache

import (
	"slices"
	"testing"
)

func TestInitialCgoFlags(t *testing.T) {
	env := []string{"CGO_ENABLED=1", "GOPLSD_CGO_COMPILER_CC=adapter"}
	for _, test := range []struct {
		name     string
		procs    int
		implicit string
		explicit []string
		env      []string
		add      string
	}{
		{"default", 6, "-mod=readonly", []string{"-tags=production"}, env, "-p=12"},
		{"cap", 10, "", nil, env, "-p=12"},
		{"no change on large hosts", 12, "", nil, env, ""},
		{"no change on small hosts", 2, "", nil, env, ""},
		{"scaled", 4, "", nil, env, "-p=8"},
		{"profile", 6, "-mod=readonly -p=2", nil, env, ""},
		{"flag", 6, "", []string{"-p=1"}, env, ""},
		{"double dash", 6, "", []string{"--p=2"}, env, ""},
		{"split flag", 6, "", []string{"-p", "1"}, env, ""},
		{"processor limit", 6, "", nil, append(env, "GOMAXPROCS=2"), ""},
		{"disabled", 6, "", nil, append(env, "CGO_ENABLED=0"), ""},
		{"no adapter", 6, "", nil, env[:1], ""},
		{"adapter removed", 6, "", nil, append(env, "GOPLSD_CGO_COMPILER_CC="), ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			want := slices.Clone(test.explicit)
			if test.add != "" {
				want = append(want, test.add)
			}
			got := initialCgoFlags(test.explicit, test.env, test.implicit, test.procs)
			if !slices.Equal(got, want) {
				t.Fatalf("build flags %q, want %q", got, want)
			}
		})
	}
}
