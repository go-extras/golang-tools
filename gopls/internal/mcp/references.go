// Copyright 2025 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.
package mcp

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/tools/go/ast/inspector"
	"golang.org/x/tools/gopls/internal/cache"
	"golang.org/x/tools/gopls/internal/cache/parsego"
	"golang.org/x/tools/gopls/internal/file"
	"golang.org/x/tools/gopls/internal/golang"
	"golang.org/x/tools/gopls/internal/protocol"
)

type findReferencesParams struct {
	Location protocol.Location `json:"location"`
}

func (h *handler) referencesHandler(ctx context.Context, req *mcp.CallToolRequest, params findReferencesParams) (*mcp.CallToolResult, any, error) {
	countGoReferencesMCP.Inc()
	fh, snapshot, release, err := h.session.FileOf(ctx, params.Location.URI)
	if err != nil {
		return nil, nil, err
	}
	defer release()
	pos := params.Location.Range.Start
	refs, err := golang.References(ctx, snapshot, fh, protocol.Range{Start: pos, End: pos}, true)
	if err != nil {
		return nil, nil, err
	}
	text, err := formatReferences(ctx, snapshot, refs)
	if err != nil {
		return nil, nil, err
	}
	return textResult(text), nil, nil
}

func formatReferences(ctx context.Context, snapshot *cache.Snapshot, refs []protocol.Location) (string, error) {
	if len(refs) == 0 {
		return "", fmt.Errorf("no references found")
	}
	var builder strings.Builder
	fmt.Fprintf(&builder, "The object has %v references. Their locations are listed below\n", len(refs))
	seen := make(map[protocol.DocumentURI]bool)
	for i, r := range refs {
		fmt.Fprintf(&builder, "Reference %d\n", i+1)
		fmt.Fprintf(&builder, "Located in the file: %s\n", filepath.ToSlash(r.URI.Path()))
		refFh, err := snapshot.ReadFile(ctx, r.URI)
		// If for some reason there is an error reading the file content, we should still
		// return the references URIs.
		if err != nil {
			continue
		}
		content, err := refFh.Content()
		if err != nil {
			continue
		}
		lines := strings.Split(string(content), "\n")
		var lineContent string
		if int(r.Range.Start.Line) < len(lines) {
			lineContent = strings.TrimLeftFunc(lines[r.Range.Start.Line], unicode.IsSpace)
		} else {
			continue
		}
		fmt.Fprintf(&builder, "The reference is located on line %v, which has content `%s`\n", r.Range.Start.Line+1, lineContent)
		if where := referenceContext(ctx, snapshot, r, seen[r.URI]); where != "" {
			builder.WriteString(where + "\n")
		}
		seen[r.URI] = true
		builder.WriteString("\n")
	}
	return builder.String(), nil
}

// referenceContext describes the declaration around a reference, or returns ""
// if the file is not Go source. The earlier flag says that the list already
// has a reference in the same file.
func referenceContext(ctx context.Context, snapshot *cache.Snapshot, ref protocol.Location, earlier bool) string {
	cur, pkgPath, ok := referenceCursor(ctx, snapshot, ref)
	if !ok {
		return ""
	}
	return describeReference(pkgPath, cur, earlier)
}

// referenceCursor returns the syntax at a reference in a Go file, and the path
// of its package if it is known.
func referenceCursor(ctx context.Context, snapshot *cache.Snapshot, ref protocol.Location) (cur inspector.Cursor, pkgPath string, ok bool) {
	fh, err := snapshot.ReadFile(ctx, ref.URI)
	if err != nil || snapshot.FileKind(fh) != file.Go {
		return cur, "", false
	}
	pgf, err := snapshot.ParseGo(ctx, fh, parsego.Full)
	if err != nil {
		return cur, "", false
	}
	start, end, err := pgf.RangePos(ref.Range)
	if err != nil {
		return cur, "", false
	}
	if cur, ok = pgf.Cursor().FindByPos(start, end); !ok {
		return cur, "", false
	}
	if mp, err := snapshot.NarrowestMetadataForFile(ctx, ref.URI); err == nil {
		pkgPath = string(mp.PkgPath)
	}
	return cur, pkgPath, true
}
