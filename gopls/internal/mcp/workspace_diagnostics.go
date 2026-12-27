// Copyright 2025 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package mcp

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/tools/gopls/internal/cache"
	"golang.org/x/tools/gopls/internal/cache/metadata"
	"golang.org/x/tools/gopls/internal/protocol"
)

// deadlineKey in the metadata of a call has the Unix time in milliseconds at
// which the host needs an answer, even if it is not complete.
const deadlineKey = "go-extras.github.io/gopls/deadline"

type workspaceDiagnosticsParams struct {
	Files []string `json:"files,omitempty" jsonschema:"absolute paths to active files, if any"`
}

func (h *handler) workspaceDiagnosticsHandler(ctx context.Context, req *mcp.CallToolRequest, params workspaceDiagnosticsParams) (*mcp.CallToolResult, any, error) {
	countGoDiagnosticsMCP.Inc()
	var (
		snapshot *cache.Snapshot
		release  func()
		err      error
	)
	if len(params.Files) > 0 {
		// This assumes that all files belong to the same view.
		_, snapshot, release, err = h.fileOf(ctx, params.Files[0])
		if err != nil {
			return nil, nil, err
		}
	} else {
		views := h.session.Views()
		if len(views) == 0 {
			return nil, nil, fmt.Errorf("No active builds.")
		}
		snapshot, release, err = views[0].Snapshot()
		if err != nil {
			return nil, nil, err
		}
	}
	defer release()

	inTime, cancel := beforeDeadline(ctx, req)
	defer cancel()
	late := func() bool { return inTime.Err() != nil && ctx.Err() == nil }
	incomplete := ""
	groups := diagnosticOrder(inTime, snapshot, params.Files)
	diagnostics, checked, err := snapshot.DiagnoseGroups(inTime, groups...)
	if err != nil {
		if !late() {
			return nil, nil, fmt.Errorf("diagnostics failed: %v", err)
		}
		incomplete = incompleteCheck(checked, len(slices.Concat(groups...)), len(params.Files) > 0)
	}

	fixes := make(map[*cache.Diagnostic]*protocol.CodeAction)
	for _, file := range params.Files {
		if incomplete != "" {
			break
		}
		uri := protocol.URIFromPath(file)
		// Get more specific diagnostics for the file in question.
		fileDiagnostics, fileFixes, err := h.diagnoseFile(inTime, snapshot, uri)
		if err != nil && late() {
			incomplete = "INCOMPLETE: the compiler errors are complete, but there was no time for the other checks of the files. Repeat the call for them."
			break
		}
		if err != nil {
			return nil, nil, fmt.Errorf("diagnostics failed: %v", err)
		}
		diagnostics[uri] = fileDiagnostics
		maps.Copy(fixes, fileFixes)
	}

	var b strings.Builder
	for _, uri := range slices.Sorted(maps.Keys(diagnostics)) {
		diags := diagnostics[uri]
		if len(diags) > 0 {
			fmt.Fprintf(&b, "File `%s` has the following diagnostics:\n", uri.Path())
			if err := summarizeDiagnostics(ctx, snapshot, &b, diags, fixes); err != nil {
				return nil, nil, err
			}
			fmt.Fprintln(&b)
		}
	}
	if incomplete != "" {
		if b.Len() == 0 {
			return textResult(incomplete + "\n"), nil, nil
		}
		return textResult(incomplete + "\n\n" + b.String()), nil, nil
	}
	if b.Len() == 0 {
		return textResult("No diagnostics."), nil, nil
	}

	return textResult(b.String()), nil, nil
}

// beforeDeadline returns a context that ends at the deadline of a call, if it
// has one. The answer has to be sent afterward, so it is not the context of the
// call.
func beforeDeadline(ctx context.Context, req *mcp.CallToolRequest) (context.Context, context.CancelFunc) {
	if req != nil && req.Params != nil {
		if at, ok := req.Params.Meta[deadlineKey].(float64); ok {
			return context.WithDeadline(ctx, time.UnixMilli(int64(at)))
		}
	}
	return ctx, func() {}
}

// diagnosticOrder returns the packages of the workspace in the order of the
// check: those with the files, those that import them, and the others. An edit
// of the files breaks the first ones most often.
func diagnosticOrder(ctx context.Context, snapshot *cache.Snapshot, files []string) [][]metadata.PackageID {
	left := make(map[metadata.PackageID]bool)
	for id := range snapshot.WorkspacePackages().Keys() {
		left[id] = true
	}
	var groups [][]metadata.PackageID
	add := func(ids []metadata.PackageID) {
		ids = slices.DeleteFunc(ids, func(id metadata.PackageID) bool {
			first := left[id]
			delete(left, id)
			return !first
		})
		if len(ids) > 0 {
			groups = append(groups, ids)
		}
	}
	var own, importers []metadata.PackageID
	for _, file := range files {
		// An error is no reason for no answer. The order is only a preference.
		packages, _ := snapshot.MetadataForFile(ctx, protocol.URIFromPath(file), false)
		for _, mp := range packages {
			own = append(own, mp.ID)
			direct, _ := snapshot.ReverseDependencies(ctx, mp.ID, false)
			importers = append(importers, slices.Sorted(maps.Keys(direct))...)
		}
	}
	add(own)
	add(importers)
	add(slices.Sorted(maps.Keys(left)))
	return groups
}

// incompleteCheck begins an answer without some of the packages.
func incompleteCheck(checked, all int, files bool) string {
	text := fmt.Sprintf("INCOMPLETE: there was time for %d of %d packages.", checked, all)
	if files {
		text += " Those with the files and those that import them came first."
	}
	return text + " The others can have errors, too. Repeat the call: the finished ones are kept."
}
