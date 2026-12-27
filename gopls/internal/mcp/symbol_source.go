// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package mcp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/token"
	"path/filepath"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/tools/go/ast/edge"
	"golang.org/x/tools/go/ast/inspector"
	"golang.org/x/tools/gopls/internal/cache"
	"golang.org/x/tools/gopls/internal/cache/parsego"
	"golang.org/x/tools/gopls/internal/cache/symbols"
	"golang.org/x/tools/gopls/internal/file"
	"golang.org/x/tools/gopls/internal/protocol"
)

const (
	sourceMaxSymbols  = 20
	sourceMaxSame     = 3        // declarations of one name that are shown
	sourceMaxSmall    = 10       // of them, if they are small
	sourceMaxTogether = 8 << 10  // bytes of small declarations
	sourceMaxLines    = 400      // of one declaration
	sourceMaxGroup    = 60       // lines of a const or var group that is shown as a whole
	sourceMaxBytes    = 60 << 10 // of an answer
	sourceMaxMethods  = 100
)

// symbolSourceParams defines the parameters for the "go_symbol_source" tool.
type symbolSourceParams struct {
	Symbols []string `json:"symbols" jsonschema:"the names to read, such as Foo, T.Method or lib.T. Without file, qualify a name with its package name or path, such as lib.Foo or example.com/lib.T.Method, unless it is unique"`
	File    string   `json:"file,omitempty" jsonschema:"the absolute path to a file that declares or uses the symbols. Omit it if you know only the names"`
}

// symbolSourceHandler is the handler for the "go_symbol_source" tool. It
// returns the source code of declarations.
func (h *handler) symbolSourceHandler(ctx context.Context, req *mcp.CallToolRequest, params symbolSourceParams) (*mcp.CallToolResult, any, error) {
	countGoSymbolSourceMCP.Inc()
	if len(params.Symbols) == 0 {
		return nil, nil, fmt.Errorf(`no symbols. Name at least one, as in {"symbols": ["T.Method"]}`)
	}
	if len(params.Symbols) > sourceMaxSymbols {
		return nil, nil, fmt.Errorf("too many symbols: %d. One call shows up to %d", len(params.Symbols), sourceMaxSymbols)
	}
	out := sourceText{shown: make(map[protocol.Location]bool), listed: make(map[protocol.Location]bool)}
	var failed []error
	for _, symbol := range params.Symbols {
		if err := h.writeSource(ctx, &out, params.File, symbol); err != nil {
			if ctx.Err() != nil {
				return nil, nil, ctx.Err()
			}
			failed = append(failed, err)
		}
	}
	if len(out.shown) == 0 {
		return nil, nil, errors.Join(failed...)
	}
	for _, err := range failed {
		fmt.Fprintf(&out.text, "Not shown: %v\n", err)
	}
	return textResult(out.text.String()), nil, nil
}

// A sourceText is an answer with the source code of declarations.
type sourceText struct {
	text   strings.Builder
	root   string
	shown  map[protocol.Location]bool // the ranges of declarations
	listed map[protocol.Location]bool // those of types whose methods are listed too
	full   bool                       // a declaration was left out
}

func (h *handler) writeSource(ctx context.Context, out *sourceText, path, symbol string) error {
	snapshot, release, meant, err := h.findSymbols(ctx, path, symbol, func(e *noSymbolError) []named {
		if found := e.closest(); len(found) > 0 {
			return found
		}
		return e.onlySimilar()
	})
	if err != nil {
		return err
	}
	defer release()
	found, others := meant.found, meant.others
	root := snapshot.Folder().Path()
	if len(found) > sourceMaxSame {
		if small, err := areSmall(ctx, snapshot, found); err != nil {
			return err
		} else if !small {
			return ambiguousError(root, symbol, found)
		}
	}
	if root != out.root {
		out.root = root
		fmt.Fprintf(&out.text, "Paths are relative to %s\n\n", filepath.ToSlash(root))
	}
	if meant.instead != "" {
		out.text.WriteString(meant.instead + "\n")
	}
	for _, n := range found {
		if err := out.write(ctx, snapshot, n.loc); err != nil {
			return fmt.Errorf("reading %s: %w", symbol, err)
		}
	}
	if len(others) > 0 {
		fmt.Fprintf(&out.text, "Other symbols have the name %s:%s\n\n", symbol, listNamed(root, others))
	}
	return nil
}

// areSmall reports whether declarations with the same name fit into a short
// part of an answer.
func areSmall(ctx context.Context, snapshot *cache.Snapshot, found []named) (bool, error) {
	if len(found) > sourceMaxSmall {
		return false, nil
	}
	together := sourceText{shown: make(map[protocol.Location]bool), listed: make(map[protocol.Location]bool)}
	for _, n := range found {
		if err := together.write(ctx, snapshot, n.loc); err != nil {
			return false, err
		}
	}
	return !together.full && together.text.Len() <= sourceMaxTogether, nil
}

// write adds the declaration around a name.
func (out *sourceText) write(ctx context.Context, snapshot *cache.Snapshot, loc protocol.Location) error {
	fh, err := snapshot.ReadFile(ctx, loc.URI)
	if err != nil {
		return err
	}
	if snapshot.FileKind(fh) != file.Go {
		return fmt.Errorf("it is not declared in a Go file")
	}
	pgf, err := snapshot.ParseGo(ctx, fh, parsego.Full)
	if err != nil {
		return err
	}
	start, end, err := pgf.RangePos(loc.Range)
	if err != nil {
		return err
	}
	cur, ok := pgf.Cursor().FindByPos(start, end)
	if !ok {
		return fmt.Errorf("no declaration at %s:%d", shortPath(out.root, loc.URI), loc.Range.Start.Line+1)
	}
	from, to := sourceRange(pgf, cur)
	rng, err := pgf.PosRange(from, to)
	if err != nil {
		return err
	}
	rng.Start.Character, rng.End.Character = 0, 0 // whole lines
	whole := protocol.Location{URI: loc.URI, Range: rng}
	first, last := int(rng.Start.Line), int(rng.End.Line)
	place := fmt.Sprintf("%s:%d", shortPath(out.root, loc.URI), first+1)
	if last > first {
		place += fmt.Sprintf("-%d", last+1)
	}
	methods := ""
	if spec, ok := cur.Parent().Node().(*ast.TypeSpec); ok && cur.ParentEdgeKind() == edge.TypeSpec_Name && !out.listed[whole] {
		out.listed[whole] = true
		methods = methodPositions(ctx, snapshot, spec.Name.Name, whole)
	}
	if out.shown[whole] {
		// The code was shown for a field of the type.
		if methods != "" {
			fmt.Fprintf(&out.text, "%s\n%s\n", place, methods)
		}
		return nil
	}
	out.shown[whole] = true

	lines := bytes.SplitAfter(pgf.Src, []byte("\n"))
	lines = lines[first:min(last+1, len(lines))]
	cut := 0
	if len(lines) > sourceMaxLines {
		cut = first + sourceMaxLines + 1
		lines = lines[:sourceMaxLines]
	}
	code := bytes.Join(lines, nil)
	if out.text.Len()+len(code) > sourceMaxBytes {
		out.full = true
		fmt.Fprintf(&out.text, "%s\nLeft out, because the answer is long. Ask for it in another call.\n\n", place)
		return nil
	}
	fmt.Fprintf(&out.text, "%s\n```go\n%s", place, code)
	if !bytes.HasSuffix(code, []byte("\n")) {
		out.text.WriteString("\n")
	}
	out.text.WriteString("```\n")
	if cut != 0 {
		fmt.Fprintf(&out.text, "Cut. The rest is in the lines %d-%d of the file.\n", cut, last+1)
	}
	out.text.WriteString(methods + "\n")
	return nil
}

// sourceRange returns the package-level declaration around a node, with its
// comment. In a group of types it is only the type. The constants of a small
// group stay together, because the value of one can come from another.
func sourceRange(pgf *parsego.File, cur inspector.Cursor) (from, to token.Pos) {
	node, doc := cur.Node(), (*ast.CommentGroup)(nil)
	for decl := range cur.Enclosing((*ast.FuncDecl)(nil), (*ast.GenDecl)(nil)) {
		if decl.ParentEdgeKind() != edge.File_Decls {
			continue // local
		}
		if fn, ok := decl.Node().(*ast.FuncDecl); ok {
			node, doc = fn, fn.Doc
			break
		}
		group := decl.Node().(*ast.GenDecl)
		node, doc = group, group.Doc
		lines := pgf.Tok.Line(group.End()) - pgf.Tok.Line(group.Pos())
		if !group.Lparen.IsValid() || group.Tok != token.TYPE && lines < sourceMaxGroup {
			break
		}
		for spec := range cur.Enclosing((*ast.TypeSpec)(nil), (*ast.ValueSpec)(nil)) {
			if spec.ParentEdgeKind() != edge.GenDecl_Specs || spec.Parent() != decl {
				continue // local
			}
			switch spec := spec.Node().(type) {
			case *ast.TypeSpec:
				node, doc = spec, spec.Doc
			case *ast.ValueSpec:
				node, doc = spec, spec.Doc
			}
		}
		break
	}
	from, to = node.Pos(), node.End()
	if doc != nil {
		from = doc.Pos()
	}
	return from, to
}

// methodPositions lists the methods of a type that its declaration does not
// show, with their lines.
func methodPositions(ctx context.Context, snapshot *cache.Snapshot, typ string, declaration protocol.Location) string {
	mp, err := snapshot.NarrowestMetadataForFile(ctx, declaration.URI)
	if err != nil {
		return ""
	}
	index, err := snapshot.Symbols(ctx, mp.ID)
	if err != nil {
		return ""
	}
	var b strings.Builder
	left := sourceMaxMethods
	for i, uri := range index[0].Files {
		list := slices.Clone(index[0].Symbols[i])
		slices.SortFunc(list, func(a, b symbols.Symbol) int { return protocol.ComparePosition(a.Range.Start, b.Range.Start) })
		var methods []string
		for _, sym := range list {
			name, ok := strings.CutPrefix(sym.Name, typ+".")
			line := sym.Range.Start.Line
			if !ok || sym.Kind != protocol.Method ||
				uri == declaration.URI && declaration.Range.Start.Line <= line && line <= declaration.Range.End.Line {
				continue
			}
			methods = append(methods, fmt.Sprintf("%s:%d", name, line+1))
		}
		if len(methods) == 0 {
			continue
		}
		if left < len(methods) {
			fmt.Fprintf(&b, "Methods in %s: %d\n", uri.Base(), len(methods))
			continue
		}
		left -= len(methods)
		fmt.Fprintf(&b, "Methods in %s: %s\n", uri.Base(), strings.Join(methods, ", "))
	}
	return b.String()
}
