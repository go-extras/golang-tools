package cache

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/tools/gopls/internal/file"
	"golang.org/x/tools/gopls/internal/protocol"
	"golang.org/x/tools/gopls/internal/settings"
	"golang.org/x/tools/internal/testenv"
)

func TestSnapshotSymbolSearches(t *testing.T) {
	testenv.NeedsTool(t, "go")
	t.Setenv("GOPACKAGESDRIVER", "off")
	t.Setenv("GOWORK", "off")
	defer SetSharing(SharingEnabled())
	SetSharing(true)
	ctx := t.Context()
	session := NewSession(ctx, New(nil))
	defer session.Shutdown(ctx)
	root := protocol.URIFromPath(writeFiles(t, map[string]string{
		"go.mod": "module example.org/p\ngo 1.22\n",
		"p.go":   "package p\nvar First int\n",
	}))
	opts := settings.DefaultOptions()
	env, err := FetchGoEnv(ctx, root, opts)
	if err != nil {
		t.Fatal(err)
	}
	view, s, release, err := session.NewView(ctx, &Folder{Dir: root, Name: "workspace", Options: opts, Env: *env})
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	calls := 0
	search := func() ([]protocol.SymbolInformation, error) {
		calls++
		return []protocol.SymbolInformation{{Name: "First", Tags: []protocol.SymbolTag{1}}}, nil
	}
	matcher, style := settings.SymbolFuzzy, settings.PackageQualifiedSymbols
	run := func(s *Snapshot, q string, m settings.SymbolMatcher, st settings.SymbolStyle, want int) {
		t.Helper()
		got, err := s.SearchSymbols(ctx, q, m, st, search)
		if err != nil || calls != want || len(got) != 1 || got[0].Name != "First" || got[0].Tags[0] != 1 {
			t.Fatalf("calls=%d, want %d; result %v, error %v", calls, want, got, err)
		}
		got[0].Name = "changed"
		got[0].Tags[0] = 0
	}
	run(s, "F", matcher, style, 1)
	run(s, "F", matcher, style, 1)
	run(s, "F", matcher, style, 1)
	run(s, "F", settings.SymbolCaseInsensitive, style, 2)
	run(s, "F", matcher, settings.DynamicSymbols, 3)
	run(s, "f", matcher, style, 4)

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := s.SearchSymbols(canceled, "F", matcher, style, search); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled hit: %v", err)
	}
	failed := errors.New("read error")
	if _, err := s.SearchSymbols(ctx, "missing", matcher, style, func() ([]protocol.SymbolInformation, error) {
		return nil, failed
	}); err != failed {
		t.Fatalf("search error = %v", err)
	}
	run(s, "missing", matcher, style, 5)
	large := strings.Repeat("x", symbolSearchBudget)
	run(s, large, matcher, style, 6)
	run(s, large, matcher, style, 7)

	// Make a metadata load complete while a search is in progress.
	// The result of that search belongs only to the old table.
	if _, err := s.SearchSymbols(ctx, "during", matcher, style, func() ([]protocol.SymbolInformation, error) {
		if err := s.load(ctx, NoNetwork, viewLoadScope{}); err != nil {
			return nil, err
		}
		return search()
	}); err != nil {
		t.Fatal(err)
	}
	run(s, "during", matcher, style, 9)
	run(s, "F", matcher, style, 10)
	run(s, "F", matcher, style, 10)

	// An edit that leaves the package list unchanged still needs a fresh result.
	path := filepath.Join(root.Path(), "p.go")
	if err := os.WriteFile(path, []byte("package p\nvar Second int\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := session.DidModifyFiles(ctx, []file.Modification{{URI: protocol.URIFromPath(path), Action: file.Change, OnDisk: true}}); err != nil {
		t.Fatal(err)
	}
	next, release, err := view.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	run(next, "F", matcher, style, 11)
	run(next, "F", matcher, style, 11)
}
