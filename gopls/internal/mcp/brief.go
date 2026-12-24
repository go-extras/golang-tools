// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package mcp

// This file defines the short form of some answers. A coding agent pays for
// each byte that it reads, so the short form has the same facts in fewer words
// and says what it leaves out.

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/tools/go/ast/inspector"
	"golang.org/x/tools/gopls/internal/cache"
	"golang.org/x/tools/gopls/internal/cache/metadata"
	"golang.org/x/tools/gopls/internal/golang"
	"golang.org/x/tools/gopls/internal/protocol"
	"golang.org/x/tools/internal/collection/set"
	"golang.org/x/tools/internal/packagepath"
)

// briefKey in the metadata of a call asks for the short form.
const briefKey = "go-extras.github.io/gopls/brief"

const (
	briefSearchLimit   = 100 // of the search itself
	briefMaxSymbols    = 40
	briefMaxRough      = 10  // symbols that do not contain the query
	briefMaxReferences = 100 // with the text of the line
	briefMaxNumbers    = 500 // more references with their line numbers
	briefMaxLine       = 120 // bytes
)

func wantsBrief(req *mcp.CallToolRequest) bool {
	if req == nil || req.Params == nil {
		return false
	}
	brief, _ := req.Params.Meta[briefKey].(bool)
	return brief
}

// shortPath returns the path of a file relative to root, or its full path if
// the file is outside root.
func shortPath(root string, uri protocol.DocumentURI) string {
	path := uri.Path()
	if rel, err := filepath.Rel(root, path); err == nil && filepath.IsLocal(rel) {
		path = rel
	}
	return filepath.ToSlash(path)
}

// packageInDirectory returns the package in a directory, which can be relative
// to root, or nil if there is none. An agent often knows only the directory.
func packageInDirectory(graph *metadata.Graph, root, dir string) *metadata.Package {
	dir = filepath.FromSlash(dir)
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(root, dir)
	}
	dir = filepath.Clean(dir)
	var found *metadata.Package
	for _, mp := range graph.Packages {
		if len(mp.CompiledGoFiles) == 0 || mp.ForTest != "" || metadata.IsCommandLineArguments(mp.ID) || mp.CompiledGoFiles[0].DirPath() != dir {
			continue
		}
		if found == nil || mp.PkgPath < found.PkgPath {
			found = mp
		}
	}
	return found
}

// briefSearch leaves out test files, unless the caller or the query asks for
// them. In a project with many tests, they would displace all other symbols.
func (h *handler) briefSearch(ctx context.Context, params searchParams) (*mcp.CallToolResult, any, error) {
	var snapshots []*cache.Snapshot
	var opts golang.WorkspaceSymbolsOptions
	for _, view := range h.session.Views() {
		snapshot, release, err := view.Snapshot()
		if err != nil {
			continue // snapshot is shutting down
		}
		defer release()
		snapshots = append(snapshots, snapshot)
		opts.Matcher, opts.Style = snapshot.Options().SymbolMatcher, snapshot.Options().SymbolStyle
	}
	if len(snapshots) == 0 {
		return nil, nil, fmt.Errorf("no active builds")
	}
	opts.SkipTests = !params.IncludeTests && !strings.Contains(strings.ToLower(params.Query), "test")
	symbols, err := golang.WorkspaceSymbols(ctx, snapshots, params.Query, opts)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to execute symbol query: %v", err)
	}
	if opts.SkipTests && len(containing(params.Query, symbols)) == 0 {
		opts.SkipTests = false
		all, err := golang.WorkspaceSymbols(ctx, snapshots, params.Query, opts)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to execute symbol query: %v", err)
		}
		if len(symbols) == 0 || len(containing(params.Query, all)) != 0 {
			symbols = all
		} else {
			opts.SkipTests = true
		}
	}
	if len(symbols) == 0 {
		return textResult("No symbols found."), nil, nil
	}
	text := briefSymbols(snapshots[0].Folder().Path(), params.Query, symbols)
	if opts.SkipTests {
		text += "Left out: _test.go files. Set include_tests to search them.\n"
	}
	return textResult(text), nil, nil
}

// containing returns the symbols that contain each word of a query. The others
// contain only its letters, with gaps.
func containing(query string, symbols []protocol.SymbolInformation) []protocol.SymbolInformation {
	var words []string
	for word := range strings.FieldsSeq(strings.ToLower(query)) {
		if word = strings.TrimSuffix(strings.TrimLeft(word, "'^"), "$"); word != "" {
			words = append(words, word)
		}
	}
	return slices.DeleteFunc(slices.Clone(symbols), func(symbol protocol.SymbolInformation) bool {
		name := strings.ToLower(symbol.Name)
		return slices.ContainsFunc(words, func(word string) bool { return !strings.Contains(name, word) })
	})
}

// briefSymbols lists the result of a search. Rough matches are left out if
// there are better ones. Without better ones, a few of them can still show a
// misspelled name, first of all one in the project itself.
func briefSymbols(root, query string, symbols []protocol.SymbolInformation) string {
	good := containing(query, symbols)

	var b strings.Builder
	if len(good) == 0 {
		good = slices.DeleteFunc(slices.Clone(symbols), func(symbol protocol.SymbolInformation) bool {
			rel, err := filepath.Rel(root, symbol.Location.URI.Path())
			return err != nil || !filepath.IsLocal(rel)
		})
		if len(good) == 0 {
			good = symbols
		}
		good = good[:min(len(good), briefMaxRough)]
		b.WriteString("No symbol contains the query. These match it roughly, the best first.")
	} else {
		b.WriteString("Symbols that contain the query, the best first.")
	}
	rough := len(symbols) - len(good)
	fmt.Fprintf(&b, " Paths are relative to %s\n", filepath.ToSlash(root))
	shown := good[:min(len(good), briefMaxSymbols)]
	for _, symbol := range shown {
		fmt.Fprintf(&b, "\t%s (%s) %s:%d\n", symbol.Name, strings.ToLower(kindName(symbol.Kind)), shortPath(root, symbol.Location.URI), symbol.Location.Range.Start.Line+1)
	}
	if len(symbols) >= briefSearchLimit {
		fmt.Fprintf(&b, "The search stops at %d matches, so there can be more.\n", briefSearchLimit)
	}
	if hidden := len(good) - len(shown); hidden > 0 {
		fmt.Fprintf(&b, "Left out: %d more. A longer query or a package name, as in \"lib.Name\", finds them.\n", hidden)
	}
	if rough > 0 {
		fmt.Fprintf(&b, "Left out: %d that match only roughly.\n", rough)
	}
	return b.String()
}

// A briefReference is one line of source with references.
type briefReference struct {
	line  uint32
	where string // such as "declaration" or "in (*T).Method"
	text  string
}

// briefReferences lists references by file, tests last.
func briefReferences(ctx context.Context, snapshot *cache.Snapshot, refs []protocol.Location) string {
	byFile := make(map[protocol.DocumentURI][]briefReference)
	var files []protocol.DocumentURI
	for _, ref := range refs {
		earlier, known := byFile[ref.URI]
		if !known {
			files = append(files, ref.URI)
		}
		found := briefReference{line: ref.Range.Start.Line}
		if cur, _, ok := referenceCursor(ctx, snapshot, ref); ok {
			found.where = briefPlace(cur, known)
		}
		if fh, err := snapshot.ReadFile(ctx, ref.URI); err == nil {
			if content, err := fh.Content(); err == nil {
				found.text = briefLine(string(content), int(found.line))
			}
		}
		byFile[ref.URI] = append(earlier, found)
	}
	slices.SortStableFunc(files, func(a, b protocol.DocumentURI) int {
		return cmp.Compare(btoi(isTestFile(a)), btoi(isTestFile(b)))
	})
	return formatBriefReferences(snapshot.Folder().Path(), files, byFile)
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

func formatBriefReferences(root string, files []protocol.DocumentURI, byFile map[protocol.DocumentURI][]briefReference) string {
	total := 0
	for _, refs := range byFile {
		total += len(refs)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "References: %d in %d files, with the declaration. Paths are relative to %s\n", total, len(files), filepath.ToSlash(root))
	if total > briefMaxReferences {
		fmt.Fprintf(&b, "The source line is shown for about %d of them, the others have only their line numbers.\n", briefMaxReferences)
	}
	if total > briefMaxReferences+briefMaxNumbers {
		b.WriteString("The files at the end have only the number of their references.\n")
	}
	left, numbers := briefMaxReferences, briefMaxNumbers
	for _, file := range files {
		refs := byFile[file]
		if left < len(refs) && left < briefMaxReferences {
			left = 0
		}
		if left == 0 {
			if numbers < len(refs) {
				numbers = 0
				fmt.Fprintf(&b, "%s: %d references\n", shortPath(root, file), len(refs))
				continue
			}
			numbers -= len(refs)
			lines := make([]string, len(refs))
			for i, ref := range refs {
				lines[i] = fmt.Sprint(ref.line + 1)
			}
			fmt.Fprintf(&b, "%s: %s\n", shortPath(root, file), strings.Join(slices.Compact(lines), ", "))
			continue
		}
		left = max(0, left-len(refs))
		fmt.Fprintf(&b, "%s\n", shortPath(root, file))
		for i, ref := range refs {
			if i > 0 && ref.line == refs[i-1].line {
				continue // The text shows both.
			}
			fmt.Fprintf(&b, "\t%d", ref.line+1)
			if ref.where != "" {
				fmt.Fprintf(&b, " %s", ref.where)
			}
			fmt.Fprintf(&b, ": %s\n", ref.text)
		}
	}
	return b.String()
}

// briefPlace names the declaration around a reference.
func briefPlace(cur inspector.Cursor, earlier bool) string {
	name, ok := enclosingDeclaration(cur)
	if !ok {
		return ""
	}
	declares := isDeclaringName(cur, earlier)
	if name == cur && declares {
		return "declaration"
	}
	text, _ := declarationName("", name)
	if declares {
		return "declaration in " + text // of a field, an interface method or a local name
	}
	return "in " + text
}

// briefLine returns a line of a file without its indentation.
func briefLine(content string, line int) string {
	for range line {
		_, rest, ok := strings.Cut(content, "\n")
		if !ok {
			return ""
		}
		content = rest
	}
	text, _, _ := strings.Cut(content, "\n")
	return shorten(strings.TrimSpace(text))
}

func shorten(text string) string {
	if len(text) <= briefMaxLine {
		return text
	}
	end := briefMaxLine
	for !utf8.RuneStart(text[end]) {
		end--
	}
	return text[:end] + "..."
}

// briefFileContext prints the declarations of the project and of its
// dependencies. An agent knows the standard library, so names are enough for it.
func briefFileContext(ctx context.Context, snapshot *cache.Snapshot, own string, used map[protocol.DocumentURI]set.Set[string], out *strings.Builder) error {
	root := snapshot.Folder().Path()
	fmt.Fprintf(out, "It uses these declarations from other files. Paths are relative to %s\n", filepath.ToSlash(root))
	type source struct {
		uri     protocol.DocumentURI
		path    string // of the file
		pkgPath string
		order   int
	}
	var sources []source
	standard := make(map[string]set.Set[string])
	for uri, names := range used {
		s := source{uri: uri, path: shortPath(root, uri), pkgPath: "UNKNOWN", order: 1}
		md, err := snapshot.NarrowestMetadataForFile(ctx, uri)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
		} else {
			s.pkgPath = string(md.PkgPath)
			if md.Module == nil && s.pkgPath != own && packagepath.MaybeStdPackage(s.pkgPath) {
				if standard[s.pkgPath] == nil {
					standard[s.pkgPath] = make(set.Set[string])
				}
				standard[s.pkgPath].UnionWith(names)
				continue
			}
		}
		switch {
		case s.pkgPath == own:
			s.order = 0
		case filepath.IsAbs(filepath.FromSlash(s.path)):
			s.order = 2
		}
		sources = append(sources, s)
	}
	slices.SortFunc(sources, func(a, b source) int {
		return cmp.Or(cmp.Compare(a.order, b.order), cmp.Compare(a.path, b.path))
	})
	for _, s := range sources {
		fmt.Fprintf(out, "Referenced declarations from %s (package %q):\n```go\n", s.path, s.pkgPath)
		if err := writeFileSummary(ctx, snapshot, s.uri, out, false, used[s.uri]); err != nil {
			return err
		}
		out.WriteString("```\n\n")
	}
	if len(standard) > 0 {
		out.WriteString("Names used from the standard library:\n")
		for _, pkgPath := range slices.Sorted(maps.Keys(standard)) {
			fmt.Fprintf(out, "\t%s: %s\n", pkgPath, strings.Join(slices.Sorted(standard[pkgPath].All()), ", "))
		}
	}
	return nil
}
