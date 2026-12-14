package cache

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"golang.org/x/tools/go/packages"
	"golang.org/x/tools/gopls/internal/protocol"
	"golang.org/x/tools/gopls/internal/settings"
	"golang.org/x/tools/internal/packagesinternal"
	"golang.org/x/tools/internal/testenv"
)

func TestSharedPureGoList(t *testing.T) {
	testenv.NeedsTool(t, "go")
	defer SetSharing(SharingEnabled())
	t.Setenv("GOPACKAGESDRIVER", "off")
	t.Setenv("GOWORK", "off")
	root := protocol.URIFromPath(writeFiles(t, map[string]string{
		"go.mod":    "module example.com/m\ngo 1.26\n",
		"p.go":      "package p\nimport _ \"embed\"\n//go:embed data.txt\nvar S string\n",
		"data.txt":  "embedded\n",
		"p_test.go": "package p\nvar TestValue = S\n",
		"x_test.go": "package p_test\nimport p \"example.com/m\"\nvar Value = p.TestValue\n",
		"c.go":      "package p\nimport \"C\"\n",
		"tag.go":    "//go:build extra\n\npackage p\nvar Tagged int\n",
	}))
	opts := settings.DefaultOptions()
	opts.Env = map[string]string{"CGO_ENABLED": "0", "GOENV": "off", "GOFLAGS": "", "GOEXPERIMENT": "", "GOTOOLCHAIN": "local"}
	opts.BuildFlags = []string{"-mod=readonly", "-tags=extra"}
	ctx := t.Context()
	env, err := FetchGoEnv(ctx, root, opts)
	if err != nil {
		t.Fatal(err)
	}
	if env.GoVersion != 27 {
		t.Skip("optimization is specific to Go 1.27")
	}
	SetSharing(true)
	session := NewSession(ctx, New(nil))
	defer session.Shutdown(ctx)
	_, snap, release, err := session.NewView(ctx, &Folder{Dir: root, Name: "workspace", Options: opts, Env: *env})
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	snap.AwaitInitialized(ctx)
	if !snap.CleanInitialSources() {
		t.Fatalf("no clean initial module load: %v", snap.InitializationError())
	}

	// Compare every package the loader returns, including both test
	// variants, the generated test main, embed files and dependency edges.
	wantBroken := false
	load := func(shared bool, overlay map[string][]byte, want ...bool) map[string]string {
		t.Helper()
		SetSharing(shared)
		cfg, err := snap.config(ctx, NoNetwork)
		if err != nil {
			t.Fatal(err)
		}
		cfg.Overlay = overlay
		var mu sync.Mutex
		var compiled []bool
		cfg.Logf = func(format string, args ...any) {
			msg := fmt.Sprintf(format, args...)
			if strings.HasPrefix(msg, "starting ") && strings.Contains(msg, "-compiled=") {
				mu.Lock()
				compiled = append(compiled, strings.Contains(msg, "-compiled=true"))
				mu.Unlock()
			}
		}
		pkgs, err := packages.Load(cfg, "./...", "builtin")
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(compiled, want) {
			t.Fatalf("shared %t: -compiled values %v, want %v", shared, compiled, want)
		}
		out := map[string]string{}
		var loadErrors int
		for _, pkg := range pkgs {
			if packagesinternal.FromSourceList(pkg) == want[len(want)-1] {
				t.Fatalf("wrong source-list marker for %s with -compiled=%v", pkg.ID, want)
			}
		}
		packages.Visit(pkgs, nil, func(pkg *packages.Package) {
			loadErrors += len(pkg.Errors)
			data, err := json.Marshal([]any{pkg, pkg.ForTest, pkg.EmbedFiles, packagesinternal.GetDepsErrors(pkg)})
			if err != nil {
				t.Fatal(err)
			}
			out[pkg.ID] = string(data)
		})
		if len(pkgs) < 5 || !strings.Contains(out["example.com/m"], "tag.go") || !strings.Contains(out["example.com/m"], "data.txt") {
			t.Fatalf("incomplete test graph with %d roots", len(pkgs))
		}
		_, broken := out["example.com/m/missing"]
		if broken != (loadErrors > 0) || broken != wantBroken {
			t.Fatalf("missing dependency present = %v, errors = %d, want broken = %v", broken, loadErrors, wantBroken)
		}
		return out
	}
	const compiled, sourceOnly = true, false
	compare := func(overlay map[string][]byte, want ...bool) {
		t.Helper()
		a, b := load(false, overlay, compiled), load(true, overlay, want...)
		if !reflect.DeepEqual(a, b) {
			for id, before := range a {
				if b[id] != before {
					t.Fatalf("different metadata for %s", id)
				}
			}
			t.Fatalf("different graph sizes %d vs %d", len(a), len(b))
		}
	}
	compare(nil, sourceOnly)
	compare(map[string][]byte{filepath.Join(root.Path(), "tag.go"): []byte("package p\nvar Changed int\n")}, compiled)

	// Load an incomplete graph. The error on the ordinary package must
	// still reach both test variants after the full command is retried.
	if err := os.WriteFile(filepath.Join(root.Path(), "broken.go"), []byte("package p\nimport _ \"example.com/m/missing\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	wantBroken = true
	compare(nil, sourceOnly, compiled)
	second := NewSession(ctx, New(nil))
	defer second.Shutdown(ctx)
	_, broken, done, err := second.NewView(ctx, &Folder{Dir: root, Name: "workspace", Options: opts, Env: *env})
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	broken.AwaitInitialized(ctx)
	if broken.CleanInitialSources() {
		t.Fatal("missing import allowed a clean initial module load")
	}
}
