// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package mcp

import (
	"go/token"
	"strings"
	"testing"

	"golang.org/x/tools/gopls/internal/cache/parsego"
)

func TestSourceRange(t *testing.T) {
	many := strings.Repeat("\tfiller\n", sourceMaxGroup)
	src := `package p

// F has a comment.
func F() {
	type local struct{ «inLocal» int }
}

func (T) «Method»() {}

type (
	// T has a comment.
	T struct {
		«Field» struct{ «Inner» int }
	}

	Other int
)

// Alone has a comment.
type Alone interface{ «Do»() }

// Small group.
const (
	A = iota
	«B»
)

// Large group.
const (
	C = iota
	// D has a comment.
	«D»
` + many + `)

var «E», G = 1, 2
`
	var want = []string{
		"// F has a comment.\nfunc F() {\n\ttype local struct{ inLocal int }\n}",
		"func (T) Method() {}",
		"// T has a comment.\n\tT struct {\n\t\tField struct{ Inner int }\n\t}",
		"// T has a comment.\n\tT struct {\n\t\tField struct{ Inner int }\n\t}",
		"// Alone has a comment.\ntype Alone interface{ Do() }",
		"// Small group.\nconst (\n\tA = iota\n\tB\n)",
		"// D has a comment.\n\tD",
		"var E, G = 1, 2",
	}
	// The marks are not part of the file.
	var marks [][2]int
	var plain strings.Builder
	for _, r := range src {
		switch r {
		case '«':
			marks = append(marks, [2]int{plain.Len(), 0})
		case '»':
			marks[len(marks)-1][1] = plain.Len()
		default:
			plain.WriteRune(r)
		}
	}
	if len(marks) != len(want) {
		t.Fatalf("%d marks, want %d", len(marks), len(want))
	}
	pgf, _ := parsego.Parse(t.Context(), token.NewFileSet(), "file:///p.go", []byte(plain.String()), parsego.Full, false)
	if pgf.ParseErr != nil {
		t.Fatal(pgf.ParseErr)
	}
	for i, mark := range marks {
		name := plain.String()[mark[0]:mark[1]]
		cur, ok := pgf.Cursor().FindByPos(pgf.Tok.Pos(mark[0]), pgf.Tok.Pos(mark[1]))
		if !ok {
			t.Fatalf("%s: no node", name)
		}
		from, to := sourceRange(pgf, cur)
		got, err := pgf.PosText(from, to)
		if err != nil || string(got) != want[i] {
			t.Errorf("%s: got %q, %v, want %q", name, got, err, want[i])
		}
	}
}
