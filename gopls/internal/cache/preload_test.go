// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package cache

import (
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/tools/gopls/internal/file"
	"golang.org/x/tools/gopls/internal/protocol"
)

type preloadSource struct {
	active, calls atomic.Int64
	t             *testing.T
}

func (src *preloadSource) ReadFile(_ context.Context, uri protocol.DocumentURI) (file.Handle, error) {
	if src.active.Add(1) > 20 {
		src.t.Error("exceeded file read limit")
	}
	defer src.active.Add(-1)
	src.calls.Add(1)
	return &diskFile{uri: uri}, nil
}

func TestPreloadFiles(t *testing.T) {
	root := t.TempDir()
	src := &preloadSource{t: t}
	s := &Snapshot{view: &View{fs: newOverlayFS(src)}, files: newFileMap()}
	defer s.files.destroy()
	uris := make([]protocol.DocumentURI, 417)
	for i := range uris {
		uris[i] = protocol.URIFromPath(filepath.Join(root, fmt.Sprintf("p%d.go", i)))
	}
	first := &diskFile{uri: uris[0]}
	s.files.set(uris[0], first)
	open := &overlay{uri: uris[1], version: 1}
	s.view.fs.overlays[open.uri] = open
	s.preloadFiles(t.Context(), nil, time.Time{}, false)
	s.preloadFiles(t.Context(), uris, time.Time{}, false)
	if calls := src.calls.Load(); calls != int64(len(uris)-1) || src.active.Load() != 0 {
		t.Fatalf("read %d files, want %d with none in flight", calls, len(uris)-1)
	}
	for i, uri := range uris {
		fh, ok := s.files.get(uri)
		if !ok || fh.URI() != uri || i == 0 && fh != first || i == 1 && fh != open {
			t.Fatalf("wrong handle for %v", uri)
		}
	}
}

// timedSource has files that were written at the time in their name, in
// milliseconds relative to zero. A name without a timestamp is missing.
type timedSource struct{ zero time.Time }

func (src timedSource) ReadFile(_ context.Context, uri protocol.DocumentURI) (file.Handle, error) {
	var at int
	if _, err := fmt.Sscanf(uri.Base(), "at%d.go", &at); err != nil {
		return &diskFile{uri: uri, err: err}, nil
	}
	return &diskFile{uri: uri, modTime: src.zero.Add(time.Duration(at) * time.Millisecond)}, nil
}

func TestLateFiles(t *testing.T) {
	root, listed := t.TempDir(), time.Now()
	s := &Snapshot{view: &View{fs: newOverlayFS(timedSource{listed})}, files: newFileMap()}
	defer s.files.destroy()
	var uris []protocol.DocumentURI
	want := make(map[protocol.DocumentURI]bool)
	for name, late := range map[string]bool{
		"at-60000.go": false,
		"at-2000.go":  false, // old enough for the file cache
		"at-1999.go":  true,
		"at-900.go":   true, // a write during the listing rounded down to the second
		"at-20.go":    true,
		"at-5.go":     true,
		"at0.go":      true,
		"at300.go":    true,
		"removed.go":  true,
		"at400.go":    false, // a change notification already supplied this file
	} {
		uri := protocol.URIFromPath(filepath.Join(root, name))
		uris = append(uris, uri)
		if late {
			want[uri] = true
		}
		if name == "at400.go" { // A report about it has come earlier.
			s.files.set(uri, &diskFile{uri: uri})
		}
	}
	s.preloadFiles(t.Context(), uris, listed, false)
	if !maps.Equal(s.lateFiles, want) {
		t.Errorf("got %v, want %v", s.lateFiles, want)
	}
}
