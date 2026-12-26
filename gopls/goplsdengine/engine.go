// Package goplsdengine is the entry point of goplsd into this fork of the
// gopls core. goplsd imports no other package of the fork: everything else
// lives under gopls/internal, which another module cannot import.
package goplsdengine

import (
	"context"
	"io"
	"net"
	"os/exec"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"golang.org/x/tools/gopls/internal/cache"
	"golang.org/x/tools/gopls/internal/debug"
	"golang.org/x/tools/gopls/internal/filecache"
	"golang.org/x/tools/gopls/internal/lsprpc"
	goplsmcp "golang.org/x/tools/gopls/internal/mcp"
	"golang.org/x/tools/gopls/internal/settings"
	"golang.org/x/tools/internal/gocommand"
	"golang.org/x/tools/internal/jsonrpc2"
	"golang.org/x/tools/internal/modindex"
)

// UseExecutableHash lets a host that has already verified its own executable
// supply the SHA-256 of those exact bytes before serving any sessions.
// The digest is process-wide. The call returns false for a zero digest,
// an earlier read error or a different identity already in use.
// Without a digest the file cache reads the executable itself.
func UseExecutableHash(sum [32]byte) bool {
	return filecache.UseExecutableHash(sum)
}

// SetGoCommandStarter configures how the embedded engine starts Go SDK
// commands. A nil hook restores os/exec for subsequent commands.
func SetGoCommandStarter(start func(*exec.Cmd) (func() error, error)) {
	gocommand.SetCommandStarter(start)
}

// SetLog directs the core's own log to w instead of the process's standard
// error. The setting is process-wide. Messages addressed to a client, such
// as window/logMessage, are still sent to that client.
func SetLog(w io.Writer) {
	debug.SetLogWriter(w)
}

// SetSharing enables or disables, for the whole process, the reuse of
// type-checked packages between sessions whose worktrees hold the same
// package at different paths.
func SetSharing(enabled bool) {
	cache.SetSharing(enabled)
}

// SetSharingRetention sets how many recently used shared packages the
// process keeps alive after no session uses them.
func SetSharingRetention(n int) {
	cache.SetSharingRetention(n)
}

// DefaultSharingRetentionBytes is the default bound on the Go source size of
// retained shared packages.
const DefaultSharingRetentionBytes = cache.DefaultSharingRetentionBytes

// SetSharingRetentionBytes bounds the Go source size of the recently used
// shared packages that the process keeps alive after no session uses them.
func SetSharingRetentionBytes(n int64) {
	cache.SetSharingRetentionBytes(n)
}

// ReleaseIdleMemory drops recent packages, cached file results, and
// module indexes retained for later sessions. References held by live
// sessions and in-flight disk writes remain valid.
func ReleaseIdleMemory() {
	cache.ReleaseRetainedPackages()
	filecache.ReleaseMemory()
	modindex.ReleaseMemory()
}

// Stats counts the loading, parsing, type-checking and analysis work of the
// process, and the shared packages it retains.
type Stats = cache.SharingStats

// ReadStats returns the process-wide counters.
func ReadStats() Stats {
	return cache.GetSharingStats()
}

// Engine serves LSP sessions in the calling process. All sessions of one
// engine use the same cache.
type Engine struct {
	server *lsprpc.StreamServer
	cache  *cache.Cache
}

// New returns an engine with a new cache. The host sets the collection
// policy, so New releases the heap ballast that standalone gopls keeps.
func New() *Engine {
	cache.ReleaseBallast()
	c := cache.New(nil)
	return &Engine{cache: c, server: lsprpc.NewStreamServer(c, false, func(o *settings.Options) {
		o.SynchronousWatchedFiles = true
	})}
}

// SetSourceVerifier allows a second session in the same checkout to take
// a clean source list from a live session. Call before serving sessions.
// The verifier must pass only if it can fingerprint the full checkout,
// SDK and module cache at the given absolute paths. It returns an identity
// for all inputs and an additional fence for changes during the Go command.
// Returning false requests a fresh Go command.
func (e *Engine) SetSourceVerifier(verify func(context.Context, string, string, string) (inputs, fence [32]byte, ok bool)) {
	e.cache.SetSourceVerifier(verify)
}

// SetModuleVerifier enables source-list handoffs between sibling checkouts.
// As with SetSourceVerifier, call it before serving any sessions. In
// addition to the local identity and fence, the verifier reports a digest
// for the SDK and module cache and an immutable checkout inventory. A nil
// inventory permits only a same-checkout handoff. The reader accepts a
// root and relative name and must reject unstable or non-regular input.
// The cache authenticates the returned bytes against the inventory.
func (e *Engine) SetModuleVerifier(verify func(context.Context, string, string, string) ([32]byte, [32]byte, [32]byte, map[string][32]byte, bool), read func(context.Context, string, string) ([]byte, bool)) {
	e.cache.SetModuleVerifier(verify, read)
}

// SetWorkspaceVerifier enables initial list handoffs for vendored go.work
// workspaces. Install it before opening sessions. The functions have the
// SetModuleVerifier contract. The verifier must also prove that the workspace,
// every local replacement and all participating modules are contained
// in the checkout. The paths in the inventory are relative to its root.
func (e *Engine) SetWorkspaceVerifier(verify func(context.Context, string, string, string) ([32]byte, [32]byte, [32]byte, map[string][32]byte, bool), read func(context.Context, string, string) ([]byte, bool)) {
	e.cache.SetWorkspaceVerifier(verify, read)
}

// PackageLists lets one session use the package lists of earlier loads.
type PackageLists = cache.ListSource

// PackageLists returns the lists for one session. The inputs function returns
// a digest of everything in the module at root and in the Go SDK that decides
// which packages the go command lists for root/... with tests, and with which
// files and imports. It need not cover directories that the directory filters
// exclude or whose name begins with a period. It describes the module before
// the session starts.
//
// If shared is set, a session that starts later waits for the list of this
// session instead of loading the same module itself. As soon as the caller
// knows whether the module has changed since the digest, and before it tells
// the session about any change, it must call Settle or Outdate. For a session
// whose load it does not wait for, EndLoads tells from when on a look at the
// files covers the whole load. It must also call Settle when the session ends.
func (e *Engine) PackageLists(inputs func(ctx context.Context, root, sdk string) (digest [32]byte, ok bool), shared bool) *PackageLists {
	return e.cache.NewListSource(inputs, shared)
}

// WithPackageLists returns a context for ServeLSP or ServeKeeper.
func WithPackageLists(ctx context.Context, lists *PackageLists) context.Context {
	return cache.WithListSource(ctx, lists)
}

// ServeLSP serves one LSP session over conn. It returns when the
// connection ends or ctx is done.
func (e *Engine) ServeLSP(ctx context.Context, conn net.Conn) error {
	return e.server.ServeStream(ctx, jsonrpc2.NewConn(jsonrpc2.NewHeaderStream(conn)))
}

// ServeKeeper serves the broker's private saved-file connection. The broker
// waits for the initial workspace load but never consumes push diagnostics on
// this connection. Editors must use ServeLSP, even if they also use MCP.
func (e *Engine) ServeKeeper(ctx context.Context, conn net.Conn) error {
	return e.server.ServeKeeper(ctx, jsonrpc2.NewConn(jsonrpc2.NewHeaderStream(conn)))
}

// MCPServer returns a server for the native MCP tools of the LSP session
// with the given ID, as gopls/handshake reports it on that session's
// connection. It returns nil if the engine is not serving that session.
// The caller connects it to a transport of its choice; the server answers
// against the session's current state until the session ends.
func (e *Engine) MCPServer(sessionID string) *mcp.Server {
	session, server := e.server.Session(sessionID)
	if session == nil {
		return nil
	}
	return goplsmcp.NewServer(session, server, nil)
}

// CleanInitialLoad reports whether the live session loaded the requested
// module on its original snapshot without package-list errors. A false
// result means the broker must check the workspace after initialization.
func (e *Engine) CleanInitialLoad(sessionID, root string) bool {
	session, _ := e.server.Session(sessionID)
	if session == nil {
		return false
	}
	views := session.Views()
	if len(views) != 1 || views[0].Root().Path() != root {
		return false
	}
	snapshot, release, err := views[0].Snapshot()
	if err != nil {
		return false
	}
	defer release()
	return snapshot.CleanInitialSources()
}
