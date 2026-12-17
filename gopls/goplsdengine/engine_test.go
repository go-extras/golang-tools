package goplsdengine_test

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"golang.org/x/tools/gopls/goplsdengine"
	"golang.org/x/tools/gopls/internal/filecache"
	"golang.org/x/tools/gopls/internal/protocol"
	"golang.org/x/tools/internal/jsonrpc2"
)

// An engine session answers LSP on its connection and native MCP tools
// through MCPServer, in the calling process.
func TestEngineServesLSPAndMCP(t *testing.T) {
	t.Setenv("GOPLSCACHE", fileCache(t))
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/engine\n\ngo 1.26\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "a.go"), []byte("package engine\n\n// Answer is defined here.\nfunc Answer() int { return 42 }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "use.go"), []byte("package engine\n\nvar _ = Answer()\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	engine := goplsdengine.New()
	serverConn, clientConn := net.Pipe()
	go engine.ServeLSP(ctx, serverConn)
	client := jsonrpc2.NewConn(jsonrpc2.NewHeaderStream(clientConn))
	client.Go(ctx, func(ctx context.Context, reply jsonrpc2.Replier, req jsonrpc2.Request) error {
		return reply(ctx, nil, nil)
	})
	defer client.Close()

	uri := protocol.URIFromPath(root)
	var initialized json.RawMessage
	if _, err := client.Call(ctx, "initialize", map[string]any{
		"rootUri": uri, "capabilities": map[string]any{},
		"initializationOptions": map[string]any{"watchedFileDelay": "30s"},
	}, &initialized); err != nil {
		t.Fatal(err)
	}
	if err := client.Notify(ctx, "initialized", map[string]any{}); err != nil {
		t.Fatal(err)
	}
	var handshake struct {
		SessionID string `json:"sessionID"`
	}
	if _, err := client.Call(ctx, "gopls/handshake", map[string]any{}, &handshake); err != nil {
		t.Fatal(err)
	}
	if engine.MCPServer("no-such-session") != nil {
		t.Fatal("MCPServer served an unknown session")
	}
	server := engine.MCPServer(handshake.SessionID)
	if server == nil {
		t.Fatalf("no MCP server for session %q", handshake.SessionID)
	}
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	serverSession, err := server.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer serverSession.Close()
	mcpClient := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "v0"}, nil)
	session, err := mcpClient.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "go_search", Arguments: map[string]any{"query": "Answer"}})
	if err != nil {
		t.Fatal(err)
	}
	var text string
	for _, content := range result.Content {
		if content, ok := content.(*mcp.TextContent); ok {
			text += content.Text
		}
	}
	if result.IsError || !containsAll(text, "Answer", "a.go") {
		t.Fatalf("go_search returned %q (error %t)", text, result.IsError)
	}

	// A watch notification is the broker's disk update barrier. Even with
	// a long debounce interval the next request must see the new definition.
	path := filepath.Join(root, "a.go")
	definition := func(line uint32) {
		t.Helper()
		var locations []protocol.Location
		if _, err := client.Call(ctx, "textDocument/definition", map[string]any{
			"textDocument": map[string]any{"uri": protocol.URIFromPath(filepath.Join(root, "use.go"))},
			"position":     protocol.Position{Line: 2, Character: 8},
		}, &locations); err != nil {
			t.Fatal(err)
		}
		if len(locations) != 1 || locations[0].URI != protocol.URIFromPath(path) || locations[0].Range.Start.Line != line {
			t.Fatalf("definition = %v, want a.go at line %d", locations, line)
		}
	}
	definition(3)
	if err := os.WriteFile(path, []byte("package engine\n\n\n// Answer moved.\nfunc Answer() int { return 42 }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := client.Notify(ctx, "workspace/didChangeWatchedFiles", map[string]any{
		"changes": []protocol.FileEvent{{URI: protocol.URIFromPath(path), Type: protocol.Changed}},
	}); err != nil {
		t.Fatal(err)
	}
	definition(4)
}

func containsAll(s string, parts ...string) bool {
	for _, part := range parts {
		if !strings.Contains(s, part) {
			return false
		}
	}
	return true
}

// fileCache returns a private GOPLSCACHE. The cache finishes writes in the
// background after a session ends, so removal is retried.
func fileCache(t *testing.T) string {
	dir, err := os.MkdirTemp("", "goplsdengine-cache-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
			if err := os.RemoveAll(dir); err == nil || time.Now().After(deadline) {
				return
			}
		}
	})
	return dir
}

// ReleaseIdleMemory may race a new session. It must drop the cache's
// reference without modifying bytes returned to an existing reader.
func TestReleaseIdleMemory(t *testing.T) {
	const kind = "TestReleaseIdleMemory"
	var key [32]byte
	filecache.PrepareSet(kind, key, []byte("live"))
	live, ok := filecache.GetMemory(kind, key, filecache.Bytes)
	if !ok || string(live) != "live" {
		t.Fatal("missing initial result")
	}
	goplsdengine.ReleaseIdleMemory()
	if _, ok := filecache.GetMemory(kind, key, filecache.Bytes); ok || string(live) != "live" {
		t.Fatal("wrong file cache lifetime")
	}
}

// The embedded engine leaves the collection policy to its host. A host that
// returns idle memory must not keep the 100 MB ballast as live heap, whether
// a standalone cache allocated it first or not. Measure in a new process,
// because the ballast is process-wide state.
func TestNewHoldsNoBallast(t *testing.T) {
	if os.Getenv("GOPLSDENGINE_BALLAST_CHILD") == "1" {
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		goplsdengine.New()
		runtime.GC()
		runtime.ReadMemStats(&after)
		if grown := int64(after.HeapAlloc) - int64(before.HeapAlloc); grown >= 90e6 {
			t.Fatalf("New added %d bytes of live heap, as much as the 100 MB ballast", grown)
		}
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestNewHoldsNoBallast$", "-test.count=1")
	cmd.Env = append(os.Environ(), "GOPLSDENGINE_BALLAST_CHILD=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("child test failed: %v\n%s", err, out)
	}
}

// Hosts may create engines from several goroutines. Run with -race.
func TestNewConcurrently(t *testing.T) {
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() { goplsdengine.New() })
	}
	wg.Wait()
}
