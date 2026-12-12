package goplsdengine_test

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"golang.org/x/tools/gopls/goplsdengine"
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

	uri := "file://" + filepath.ToSlash(root)
	var initialized json.RawMessage
	if _, err := client.Call(ctx, "initialize", map[string]any{"rootUri": uri, "capabilities": map[string]any{}}, &initialized); err != nil {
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
