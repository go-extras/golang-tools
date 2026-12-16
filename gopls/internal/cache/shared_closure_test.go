package cache

import (
	"crypto/rand"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"golang.org/x/tools/gopls/internal/cache/metadata"
	"golang.org/x/tools/gopls/internal/file"
	"golang.org/x/tools/gopls/internal/filecache"
	"golang.org/x/tools/gopls/internal/protocol"
	"golang.org/x/tools/gopls/internal/settings"
	"golang.org/x/tools/internal/testenv"
)

func TestSharedResultUsesReachableInputs(t *testing.T) {
	testenv.NeedsTool(t, "go")
	t.Setenv("GOPACKAGESDRIVER", "off")
	t.Setenv("GOWORK", "off")
	previous := sharing.enabled.Load()
	SetSharing(true)
	t.Cleanup(func() { SetSharing(previous) })
	ctx := t.Context()
	module := "example.test/m" + rand.Text()
	client := PackageID(module + "/client")
	checkout := func(leaf, result string) (*Snapshot, *packageHandle) {
		t.Helper()
		root := protocol.URIFromPath(writeFiles(t, map[string]string{
			"go.mod":           "module " + module + "\ngo 1.22\n",
			"base/base.go":     "package base\n" + leaf + "\n",
			"api/api.go":       fmt.Sprintf("package api\nimport %q\nfunc Value() %s { return base.X }\n", module+"/base", result),
			"client/client.go": fmt.Sprintf("package client\nimport %q\nvar N int = api.Value()\n", module+"/api"),
		}))
		session := NewSession(ctx, New(nil))
		t.Cleanup(func() { session.Shutdown(ctx) })
		opts := settings.DefaultOptions()
		env, err := FetchGoEnv(ctx, root, opts)
		if err != nil {
			t.Fatal(err)
		}
		_, snap, release, err := session.NewView(ctx, &Folder{Dir: root, Name: "workspace", Options: opts, Env: *env})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(release)
		if _, err := snap.WorkspaceMetadata(ctx); err != nil {
			t.Fatal(err)
		}
		handles, err := snap.getPackageHandles(ctx, []PackageID{client})
		if err != nil {
			t.Fatal(err)
		}
		ph := handles[client]
		if ph == nil || !ph.shareable || ph.sharedResultKey == (file.Hash{}) {
			t.Fatal("missing shared client result key")
		}
		return snap, ph
	}
	check := func(s *Snapshot, ph *packageHandle, wantError bool) {
		t.Helper()
		got, err := s.PackageDiagnostics(ctx, client)
		if err != nil || (len(got[ph.mp.CompiledGoFiles[0]]) > 0) != wantError {
			t.Fatalf("diagnostics: %v, %v, want type error: %v", got, err, wantError)
		}
	}
	a, first := checkout("const X = 1", "int")
	check(a, first, false)
	b, second := checkout("const X = 2", "int")
	if first.sharedResultKey != second.sharedResultKey || first.sharedKey == second.sharedKey || first.key == second.key {
		t.Fatal("only the relative serialized result should survive a different checkout with an unreachable edit")
	}
	for deadline := time.Now().Add(5 * time.Second); ; {
		if _, ok := filecache.GetMemory(sharedCleanKind, first.sharedResultKey, decodeDiagnostics); ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("clean diagnostics not published")
		}
		time.Sleep(time.Millisecond)
	}
	before := GetSharingStats()
	check(b, second, false)
	if after := GetSharingStats(); after.SyntaxChecks != before.SyntaxChecks || after.SharedBinds != before.SharedBinds {
		t.Error("rechecked a package after an unreachable edit")
	}
	c, third := checkout("type T = int; const X T = 1", "base.T")
	check(c, third, false)
	d, fourth := checkout("type T = string; const X T = \"s\"", "base.T")
	if third.sharedResultKey == fourth.sharedResultKey {
		t.Fatal("an indirect type alias change preserved the shared result key")
	}
	check(d, fourth, true)
}

// The edited package and its two importers form one branch. The other
// branch imports the same base package and should keep using its analysis.
func TestSharedAnalysisAfterSavedEdits(t *testing.T) {
	testenv.NeedsTool(t, "go")
	t.Setenv("GOPACKAGESDRIVER", "off")
	t.Setenv("GOWORK", "off")
	previous := sharing.enabled.Load()
	SetSharing(true)
	t.Cleanup(func() { SetSharing(previous) })
	ctx := t.Context()

	// A unique module path makes the first view cold even on repeated runs.
	module := "example.test/m" + rand.Text()
	api := func(typ, body string) string {
		return fmt.Sprintf("package api\nimport %q\nfunc Answer() %s { return base.One%s }\n", module+"/base", typ, body)
	}
	files := map[string]string{
		"go.mod":           "module " + module + "\ngo 1.22\n",
		"base/base.go":     "package base\nconst One = 1\n",
		"api/api.go":       api("int", ""),
		"bridge/bridge.go": fmt.Sprintf("package bridge\nimport %q\nvar Value = api.Answer()\n", module+"/api"),
		"client/client.go": fmt.Sprintf("package client\nimport %q\nvar Result = bridge.Value\n", module+"/bridge"),
		"side/side.go":     fmt.Sprintf("package side\nimport %q\nvar Other = base.One\n", module+"/base"),
	}
	open := func() (*Session, *View) {
		t.Helper()
		root := protocol.URIFromPath(writeFiles(t, files))
		session := NewSession(ctx, New(nil))
		t.Cleanup(func() { session.Shutdown(ctx) })
		opts := settings.DefaultOptions()
		env, err := FetchGoEnv(ctx, root, opts)
		if err != nil {
			t.Fatal(err)
		}
		view, _, release, err := session.NewView(ctx, &Folder{Dir: root, Name: "workspace", Options: opts, Env: *env})
		if err != nil {
			t.Fatal(err)
		}
		release()
		return session, view
	}

	type keys map[PackageID]file.Hash
	analyze := func(view *View, stage, resultType string, prior keys, changed ...string) keys {
		t.Helper()
		snapshot, release, err := view.Snapshot()
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		meta, err := snapshot.WorkspaceMetadata(ctx)
		if err != nil {
			t.Fatal(err)
		}
		pkgs := make(map[PackageID]*metadata.Package)
		for _, mp := range meta {
			pkgs[mp.ID] = mp
		}
		if len(pkgs) != 5 {
			t.Fatalf("%s: got packages %v", stage, slices.Sorted(maps.Keys(pkgs)))
		}
		before := GetSharingStats()
		diags, err := snapshot.Analyze(ctx, pkgs, nil)
		if err != nil || len(diags) != 0 {
			t.Fatalf("%s: diagnostics %v, error %v", stage, diags, err)
		}
		after := GetSharingStats()
		runs, hits := after.AnalysisRuns-before.AnalysisRuns, after.AnalysisHits-before.AnalysisHits
		if runs != int64(len(changed)) || hits != int64(len(pkgs)-len(changed)) {
			t.Errorf("%s: %d analysis runs and %d hits, want %d runs and %d hits",
				stage, runs, hits, len(changed), len(pkgs)-len(changed))
		}
		current := keys{}
		for id, mp := range pkgs {
			snapshot.mu.Lock()
			key, ok := snapshot.fullAnalysisKeys.Get(id)
			snapshot.mu.Unlock()
			if !ok {
				t.Fatalf("%s: missing analysis key for %s", stage, id)
			}
			current[id] = key
			if (prior[id] != key) != slices.Contains(changed, string(mp.Name)) {
				t.Errorf("%s: unexpected key transition for %s", stage, id)
			}
			// runShared publishes asynchronously. Wait for this exact
			// result before testing whether another view can reuse it.
			deadline := time.Now().Add(10 * time.Second)
			for {
				if _, ok := filecache.GetOrFatal("analysis-shared", key, analyzeSummaryCodec.Decode); ok {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("%s: no shared analysis for %s", stage, id)
				}
				time.Sleep(time.Millisecond)
			}
		}
		// Check the transitive caller too. An analyzer cache hit alone
		// cannot establish which API its view would expose to an editor.
		pkgsChecked, err := snapshot.TypeCheck(ctx, PackageID(module+"/client"))
		if err != nil {
			t.Fatal(err)
		}
		obj := pkgsChecked[0].Types().Scope().Lookup("Result")
		if obj == nil || obj.Type().String() != resultType {
			t.Fatalf("%s: got %v, want Result of type %s", stage, obj, resultType)
		}
		return current
	}
	_, original := open()
	baseline := analyze(original, "original", "int", nil, "api", "base", "bridge", "client", "side")
	session, sibling := open()
	same := analyze(sibling, "sibling", "int", baseline)
	// Each warm root already has its complete summary. None of its
	// dependencies should need a separate lookup, even when requested
	// roots import one another. The first call has no fact-only keys.
	for _, ids := range [][]string{{"client"}, {"client", "bridge"}, {"bridge", "side"}} {
		snap, release, err := sibling.Snapshot()
		if err != nil {
			t.Fatal(err)
		}
		roots := make(map[PackageID]*metadata.Package)
		for _, name := range ids {
			id := PackageID(module + "/" + name)
			roots[id] = snap.Metadata(id)
		}
		before := GetSharingStats()
		diags, err := snap.Analyze(ctx, roots, nil)
		after := GetSharingStats()
		release()
		if err != nil || len(diags) != 0 || after.AnalysisRuns != before.AnalysisRuns ||
			after.AnalysisHits-before.AnalysisHits != int64(len(ids)) {
			t.Fatalf("warm roots %v: got %d checks, %d hits, diagnostics %v, error %v",
				ids, after.AnalysisRuns-before.AnalysisRuns, after.AnalysisHits-before.AnalysisHits, diags, err)
		}
	}
	path := filepath.Join(sibling.folder.Dir.Path(), "api", "api.go")
	save := func(source string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(source), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := session.DidModifyFiles(ctx, []file.Modification{{
			URI: protocol.URIFromPath(path), Action: file.Change, OnDisk: true,
		}}); err != nil {
			t.Fatal(err)
		}
	}
	save(api("int", " + 1"))
	body := analyze(sibling, "body", "int", same, "api", "bridge", "client")
	save(api("uint64", ""))
	analyze(sibling, "API", "uint64", body, "api", "bridge", "client")
	analyze(original, "unchanged sibling", "int", baseline)
	save(files["api/api.go"])
	analyze(sibling, "restored", "int", baseline)
}
