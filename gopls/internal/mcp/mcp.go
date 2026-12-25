// Copyright 2025 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package mcp

import (
	"context"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/tools/gopls/internal/cache"
	"golang.org/x/tools/gopls/internal/cache/metadata"
	"golang.org/x/tools/gopls/internal/file"
	"golang.org/x/tools/gopls/internal/protocol"
	"golang.org/x/tools/gopls/internal/settings"
	"golang.org/x/tools/internal/collection/set"
	"golang.org/x/tools/internal/moremaps"
)

//go:embed instructions.md
var Instructions string

// A handler implements various MCP tools for an LSP session.
type handler struct {
	session   *cache.Session
	lspServer protocol.Server
}

// Sessions is the interface used to access gopls sessions.
type Sessions interface {
	Session(id string) (*cache.Session, protocol.Server)
	FirstSession() (*cache.Session, protocol.Server)
	SetSessionExitFunc(func(string))
}

// Serve starts an MCP server serving at the input address.
//
// The server receives LSP session events on the specified channel, which the
// caller is responsible for closing. The server runs until the context is
// canceled.
//
// The rootsHandler callback is invoked immediately after initialization and
// subsequently whenever the MCP client signals a change to the workspace roots.
// It is passed the list roots result returned by the MCP client, or an error
// if the roots could not be retrieved. rootsHandler may be called concurrently.
func Serve(ctx context.Context, address string, sessions Sessions, isDaemon bool, rootsHandler func(*mcp.ListRootsResult, error)) error {
	if strings.HasPrefix(address, ":") {
		return fmt.Errorf("address %s implicitly binds all network interfaces; please use an explicit host such as 0.0.0.0 (all interfaces) or localhost (safer)", address)
	}

	var token string
	if tokenFile := os.Getenv("GOPLSD_MCP_TOKEN_FILE"); tokenFile != "" {
		var err error
		token, err = privateToken(tokenFile)
		if err != nil {
			return err
		}
		host, _, err := net.SplitHostPort(address)
		if err != nil || net.ParseIP(host) == nil || !net.ParseIP(host).IsLoopback() {
			return fmt.Errorf("private MCP requires an explicit loopback listener")
		}
	}
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return err
	}
	defer listener.Close()

	{
		kind := "server"
		if isDaemon {
			kind = "daemon"
		}

		log.Printf("Gopls MCP %s: listening on %s", kind, listener.Addr())
		defer log.Printf("Gopls MCP %s: exiting", kind)
	}

	handler := HTTPHandler(sessions, isDaemon, rootsHandler)
	if token != "" {
		listener = &privateListener{Listener: listener, pending: make(chan struct{}, 256)}
		native := handler
		handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+token)) != 1 {
				// A rejected body must not retain a pre-authentication slot.
				r.Close = true
				w.Header().Set("Connection", "close")
				if conn, ok := r.Context().Value(privateConnectionKey{}).(*privateConnection); ok {
					_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
				}
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			if conn, ok := r.Context().Value(privateConnectionKey{}).(*privateConnection); ok {
				conn.authenticated()
			}
			native.ServeHTTP(w, r)
		})
		record, _ := json.Marshal(struct {
			Address        string `json:"address"`
			Authentication string `json:"authentication"`
		}{listener.Addr().String(), "bearer-file-v1"})
		log.Printf("GOPLSD_PRIVATE_MCP_V1 %s", record)
	}
	svr := http.Server{
		Handler: handler,
		BaseContext: func(net.Listener) context.Context {
			return ctx
		},
	}

	if token != "" {
		svr.ReadHeaderTimeout = 5 * time.Second
		svr.MaxHeaderBytes = 16 << 10
		svr.IdleTimeout = 30 * time.Second
		svr.ConnContext = func(ctx context.Context, conn net.Conn) context.Context {
			return context.WithValue(ctx, privateConnectionKey{}, conn)
		}
	}

	// Run the server until cancellation.
	go func() {
		<-ctx.Done()
		svr.Close() // ignore error
	}()
	return svr.Serve(listener)
}

// Only unauthenticated accepted sockets consume this budget. Authentication
// releases it without a response deadline, so long-lived SSE remains valid.
type privateListener struct {
	net.Listener
	pending chan struct{}
}

type privateConnectionKey struct{}
type privateConnection struct {
	net.Conn
	pending chan struct{}
	once    sync.Once
}

func (l *privateListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		select {
		case l.pending <- struct{}{}:
			return &privateConnection{Conn: conn, pending: l.pending}, nil
		default:
			_ = conn.Close()
		}
	}
}

func (c *privateConnection) authenticated() { c.once.Do(func() { <-c.pending }) }
func (c *privateConnection) Close() error {
	c.authenticated()
	return c.Conn.Close()
}

// privateToken is the narrow goplsd transport patch. The supervisor owns the
// containing private directory; reject symbolic links, replacements, broad file
// permissions, and malformed material before publishing an authenticated listener.
func privateToken(path string) (string, error) {
	before, err := os.Lstat(path)
	if err != nil || !before.Mode().IsRegular() || (runtime.GOOS != "windows" && before.Mode().Perm() != 0600) || before.Size() != 64 {
		return "", fmt.Errorf("invalid private MCP credential file")
	}
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("open private MCP credential file")
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(before, opened) {
		return "", fmt.Errorf("private MCP credential changed")
	}
	data, err := io.ReadAll(io.LimitReader(f, 65))
	if err != nil || len(data) != 64 {
		return "", fmt.Errorf("read private MCP credential file")
	}
	decoded, err := hex.DecodeString(string(data))
	if err != nil || len(decoded) != 32 {
		return "", fmt.Errorf("invalid private MCP credential")
	}
	return string(data), nil
}

// StartStdIO starts an MCP server over stdio.
func StartStdIO(ctx context.Context, session *cache.Session, server protocol.Server, rpcLog io.Writer, rootsHandler func(*mcp.ListRootsResult, error)) error {
	s := NewServer(session, server, rootsHandler)
	if rpcLog != nil {
		return s.Run(ctx, &mcp.LoggingTransport{
			Transport: &mcp.StdioTransport{},
			Writer:    rpcLog,
		})
	} else {
		return s.Run(ctx, &mcp.StdioTransport{})
	}

}

func HTTPHandler(sessions Sessions, isDaemon bool, rootsHandler func(*mcp.ListRootsResult, error)) http.Handler {
	var (
		mu          sync.Mutex                         // lock for mcpHandlers.
		mcpHandlers = make(map[string]*mcp.SSEHandler) // map from lsp session ids to MCP sse handlers.
	)
	mux := http.NewServeMux()

	// In daemon mode, gopls serves mcp server at ADDRESS/sessions/$SESSIONID.
	// Otherwise, gopls serves mcp server at ADDRESS.
	if isDaemon {
		mux.HandleFunc("/sessions/{id}", func(w http.ResponseWriter, r *http.Request) {
			sessionID := r.PathValue("id")

			mu.Lock()
			handler, ok := mcpHandlers[sessionID]
			if !ok {
				if s, svr := sessions.Session(sessionID); s != nil {
					handler = mcp.NewSSEHandler(func(request *http.Request) *mcp.Server {
						return NewServer(s, svr, rootsHandler)
					}, nil)
					mcpHandlers[sessionID] = handler
				}
			}
			mu.Unlock()

			if handler == nil {
				http.Error(w, fmt.Sprintf("session %s not established", sessionID), http.StatusNotFound)
				return
			}

			handler.ServeHTTP(w, r)
		})
	} else {
		// TODO(hxjiang): should gopls serve only at a specific path?
		mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			// When not in daemon mode, gopls has at most one LSP session.
			_, handler, ok := moremaps.Arbitrary(mcpHandlers)
			if !ok {
				s, svr := sessions.FirstSession()
				handler = mcp.NewSSEHandler(func(request *http.Request) *mcp.Server {
					return NewServer(s, svr, rootsHandler)
				}, nil)
				mcpHandlers[s.ID()] = handler
			}
			mu.Unlock()

			if handler == nil {
				http.Error(w, "session not established", http.StatusNotFound)
				return
			}

			handler.ServeHTTP(w, r)
		})
	}
	sessions.SetSessionExitFunc(func(sessionID string) {
		mu.Lock()
		defer mu.Unlock()
		// TODO(rfindley): add a way to close SSE handlers (and therefore
		// close their transports). Otherwise, we leak JSON-RPC goroutines.
		delete(mcpHandlers, sessionID)
	})
	return mux
}

func NewServer(session *cache.Session, lspServer protocol.Server, rootsHandler func(*mcp.ListRootsResult, error)) *mcp.Server {
	h := handler{
		session:   session,
		lspServer: lspServer,
	}
	opts := &mcp.ServerOptions{}
	if rootsHandler != nil {
		// TODO(hxjiang): deprecate roots following upstream SEP 2577.
		// https://modelcontextprotocol.io/seps/2577-deprecate-roots-sampling-and-logging
		queryRoots := func(ctx context.Context, session *mcp.ServerSession) {
			if session == nil {
				return
			}
			iparams := session.InitializeParams()
			if iparams == nil || iparams.Capabilities == nil || iparams.Capabilities.RootsV2 == nil {
				return
			}
			roots, err := session.ListRoots(ctx, &mcp.ListRootsParams{})
			rootsHandler(roots, err)
		}
		opts.InitializedHandler = func(ctx context.Context, req *mcp.InitializedRequest) {
			queryRoots(ctx, req.Session)
		}
		opts.RootsListChangedHandler = func(ctx context.Context, req *mcp.RootsListChangedRequest) {
			queryRoots(ctx, req.Session)
		}
	}
	mcpServer := mcp.NewServer(&mcp.Implementation{Name: "gopls", Version: "v1.0.0"}, opts)

	defaultTools := []string{
		"go_workspace",
		"go_package_api",
		"go_diagnostics",
		"go_rename_symbol",
		"go_symbol_references",
		"go_symbol_source",
		"go_call_hierarchy",
		"go_search",
		"go_file_context",
		"go_vulncheck"}
	disabledTools := append(defaultTools,
		// The fileMetadata tool is redundant with fileContext.
		[]string{"go_file_metadata",
			// The context tool returns context for all imports, which can consume a
			// lot of tokens. Conservatively, rely on the model selecting the imports
			// to summarize using the outline tool.
			"go_context",
			// The fileDiagnosticsTool only returns diagnostics for the current file,
			// but often changes will cause breakages in other tools. The
			// workspaceDiagnosticsTool always returns breakages, and supports running
			// deeper diagnostics in selected files.
			"go_file_diagnostics",
			// The references tool requires a location, which models tend to get wrong.
			// The symbolic variant seems to be easier to get right, albeit less
			// powerful.
			"go_references",
		}...)
	var toolConfig map[string]bool // non-default settings
	// For testing, poke through to the gopls server to access its options,
	// and enable some of the disabled tools.
	if hasOpts, ok := lspServer.(interface{ Options() *settings.Options }); ok {
		toolConfig = hasOpts.Options().MCPTools
	}
	var tools []string
	for _, tool := range defaultTools {
		if enabled, ok := toolConfig[tool]; !ok || enabled {
			tools = append(tools, tool)
		}
	}
	// Disabled tools must be explicitly enabled.
	for _, tool := range disabledTools {
		if toolConfig[tool] {
			tools = append(tools, tool)
		}
	}
	for _, tool := range tools {
		addToolByName(mcpServer, h, tool)
	}

	return mcpServer
}

func addToolByName(mcpServer *mcp.Server, h handler, name string) {
	switch name {
	case "go_call_hierarchy":
		mcp.AddTool(mcpServer, &mcp.Tool{
			Name: "go_call_hierarchy",
			Description: `Follows calls between Go functions: callers, callees, or the path between two functions.

To find how one function reaches another, pass both: {"symbol": "lib.Engine.Process",
"from": "main.main"} returns the most direct call path and up to two others in one request,
with the source line of each call and the conditions around it. For other paths, "through"
and "avoid" list functions, types or packages that a path must or must not contain:
"through": ["lib.Queue.handle"], "avoid": ["replay"]. The start of a path is always allowed.

To see who calls a function, pass {"symbol": "lib.T.Method"}. For the functions that
it calls, add "direction": "callees". The answer is a tree with the position of each call.

A symbol is qualified with its package name or import path. With "file" it can also be
a name that is visible in that file, such as "Foo" or "T.Method".

Functions that are passed as values, such as handlers, are followed to the place that calls
them, and a call of a function value lists the functions that the program passes for it.
Calls through interfaces are followed and marked. Test files are left out unless
"include_tests" is set.
Large answers are cut and say so.
`,
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
		}, h.callHierarchyHandler)
	case "go_context":
		mcp.AddTool(mcpServer, &mcp.Tool{
			Name:        "go_context",
			Description: "Provide context for a region within a Go file",
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
		}, h.contextHandler)
	case "go_diagnostics":
		mcp.AddTool(mcpServer, &mcp.Tool{
			Name: "go_diagnostics",
			Description: `Provides Go workspace diagnostics.

Checks for parse and build errors across the entire Go workspace. If provided,
"files" holds absolute paths for active files, on which additional linting is
performed.
`,
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
		}, h.workspaceDiagnosticsHandler)
	case "go_file_context":
		mcp.AddTool(mcpServer, &mcp.Tool{
			Name:        "go_file_context",
			Description: "Summarizes a file's cross-file dependencies",
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
		}, h.fileContextHandler)
	case "go_file_diagnostics":
		mcp.AddTool(mcpServer, &mcp.Tool{
			Name:        "go_file_diagnostics",
			Description: "Provides diagnostics for a Go file",
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
		}, h.fileDiagnosticsHandler)
	case "go_file_metadata":
		mcp.AddTool(mcpServer, &mcp.Tool{
			Name:        "go_file_metadata",
			Description: "Provides metadata about the Go package containing the file",
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
		}, h.fileMetadataHandler)
	case "go_package_api":
		mcp.AddTool(mcpServer, &mcp.Tool{
			Name:        "go_package_api",
			Description: "Provides a summary of a Go package API",
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
		}, h.outlineHandler)
	case "go_references":
		mcp.AddTool(mcpServer, &mcp.Tool{
			Name:        "go_references",
			Description: "Provide the locations of references to a given object",
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
		}, h.referencesHandler)
	case "go_rename_symbol":
		mcp.AddTool(mcpServer, &mcp.Tool{
			Name: "go_rename_symbol",
			Description: `Renames a symbol in the Go workspace

For example, given arguments {"file": "/path/to/foo.go", "symbol": "Foo", "new_name": "Bar"},
go_rename_symbol returns the edits necessary to rename the symbol "Foo" (located in the file foo.go) to
"Bar" across the Go workspace.`,
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
		}, h.renameSymbolHandler)
	case "go_search":
		mcp.AddTool(mcpServer, &mcp.Tool{
			Name: "go_search",
			Description: `Search for symbols in the Go workspace.

Search for symbols using case-insensitive fuzzy search, which may match all or
part of the fully qualified symbol name. For example, the query 'foo' matches
Go symbols 'Foo', 'fooBar', 'futils.Oboe', 'github.com/foo/bar.Baz'. The query
'foo|bar' searches both names.

Results are limited to 100 symbols.
`,
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
		}, h.searchHandler)
	case "go_symbol_references":
		mcp.AddTool(mcpServer, &mcp.Tool{
			Name: "go_symbol_references",
			Description: `Finds all references to a Go symbol: a function, type, variable, constant,
field or method.

The symbol is enough if you know only the name, as in {"symbol": "Foo"},
{"symbol": "T.Method"} or {"symbol": "lib.T.Field"}. If several symbols have
the name, the answer has the references of each, or a list of the symbols if
there are many. You can qualify it with a package path, as in
{"symbol": "example.com/lib.T.Method"}. {"symbol": "Foo|T.Method"} finds the
references of both.

With a file, the symbol means what it means there: "Foo" is declared in the
package of the file, and "lib.Foo" comes from a package that it imports. This
also finds symbols of other modules.
`,
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
		}, h.symbolReferencesHandler)
	case "go_symbol_source":
		mcp.AddTool(mcpServer, &mcp.Tool{
			Name: "go_symbol_source",
			Description: `Shows the source code of functions, methods, types, constants and variables by name.

Use it instead of a text search and reading a part of the file. For example,
{"symbols": ["lib.New", "T.Method"]} returns both declarations with their comments
and the lines that they have in their files. A field shows its struct. For a type,
the answer also lists its methods and their lines.

Symbols of imported packages work, too, such as "http.Client.Do". If several symbols
have a name, qualify it with a package path, as in "example.com/lib.T.Method".
With a file, the symbols mean what they mean there.
`,
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
		}, h.symbolSourceHandler)
	case "go_workspace":
		mcp.AddTool(mcpServer, &mcp.Tool{
			Name:        "go_workspace",
			Description: "Summarize the Go programming language workspace",
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
		}, h.workspaceHandler)
	case "go_vulncheck":
		mcp.AddTool(mcpServer, &mcp.Tool{
			Name: "go_vulncheck",
			Description: `Runs a vulnerability check on the Go workspace.

	The check is performed on a given package pattern within a specified directory.
	If no directory is provided, it defaults to the workspace root.
	If no pattern is provided, it defaults to "./...".`,
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
		}, h.vulncheckHandler)
	}
}

// snapshot returns the best default snapshot to use for workspace queries.
func (h *handler) snapshot() (*cache.Snapshot, func(), error) {
	views := h.session.Views()
	if len(views) == 0 {
		return nil, nil, fmt.Errorf("No active builds.")
	}
	return views[0].Snapshot()
}

// fileOf is like [cache.Session.FileOf], but does a sanity check for file
// changes. Currently, it checks for modified files in the transitive closure
// of the file's narrowest package.
//
// This helps avoid stale packages, but is not a substitute for real file
// watching, as it misses things like files being added to a package.
func (h *handler) fileOf(ctx context.Context, filePath string) (file.Handle, *cache.Snapshot, func(), error) {
	uri := protocol.URIFromPath(filePath)
	fh, snapshot, release, err := h.session.FileOf(ctx, uri)
	if err != nil {
		return nil, nil, nil, err
	}
	md, err := snapshot.NarrowestMetadataForFile(ctx, uri)
	if err != nil {
		release()
		return nil, nil, nil, err
	}
	fileEvents, err := checkForFileChanges(ctx, snapshot, md.ID)
	if err != nil {
		release()
		return nil, nil, nil, err
	}
	if len(fileEvents) == 0 {
		return fh, snapshot, release, nil
	}
	release() // snapshot is not latest

	// We detect changed files: process them before getting the snapshot.
	mods := file.EventsToModifications(fileEvents)
	if _, err := h.session.DidModifyFiles(ctx, mods); err != nil {
		return nil, nil, nil, err
	}
	return h.session.FileOf(ctx, uri)
}

// checkForFileChanges checks for file changes in the transitive closure of
// the given package, by checking file modification time. Since it does not
// actually read file contents, it may miss changes that occur within the mtime
// resolution of the current file system (on some operating systems, this may
// be as much as a second).
//
// It also doesn't catch package changes that occur due to added files or
// changes to the go.mod file.
func checkForFileChanges(ctx context.Context, snapshot *cache.Snapshot, id metadata.PackageID) ([]protocol.FileEvent, error) {
	var events []protocol.FileEvent

	seen := make(set.Set[metadata.PackageID])
	var checkPkg func(id metadata.PackageID) error
	checkPkg = func(id metadata.PackageID) error {
		if !seen.Insert(id) {
			return nil
		}

		mp := snapshot.Metadata(id)
		for _, uri := range mp.CompiledGoFiles {
			fh, err := snapshot.ReadFile(ctx, uri)
			if err != nil {
				return err // context cancelled
			}

			mtime, mtimeErr := fh.ModTime()
			fi, err := os.Stat(uri.Path())
			switch {
			case err != nil:
				if mtimeErr == nil {
					// file existed, and doesn't anymore, so the file was deleted
					events = append(events, protocol.FileEvent{URI: uri, Type: protocol.Deleted})
				}
			case mtimeErr != nil:
				// err == nil (from above), so the file was created
				events = append(events, protocol.FileEvent{URI: uri, Type: protocol.Created})
			case !mtime.IsZero() && fi.ModTime().After(mtime):
				events = append(events, protocol.FileEvent{URI: uri, Type: protocol.Changed})
			}
		}
		for _, depID := range mp.DepsByPkgPath {
			if err := checkPkg(depID); err != nil {
				return err
			}
		}
		return nil
	}
	return events, checkPkg(id)
}

func textResult(text string) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: text}},
	}
}
