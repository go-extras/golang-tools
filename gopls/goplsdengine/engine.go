// Package goplsdengine is the entry point of goplsd into this fork of the
// gopls core. goplsd imports no other package of the fork: everything else
// lives under gopls/internal, which another module cannot import.
package goplsdengine

import (
	"context"
	"io"
	"net"

	"golang.org/x/tools/gopls/internal/cache"
	"golang.org/x/tools/gopls/internal/debug"
	"golang.org/x/tools/gopls/internal/lsprpc"
	"golang.org/x/tools/internal/jsonrpc2"
)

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

// Stats counts the type-checking work of the process.
type Stats = cache.SharingStats

// ReadStats returns the process-wide type-checking counters.
func ReadStats() Stats {
	return cache.GetSharingStats()
}

// Engine serves LSP sessions in the calling process. All sessions of one
// engine use the same cache.
type Engine struct {
	server *lsprpc.StreamServer
}

// New returns an engine with a new cache.
func New() *Engine {
	return &Engine{server: lsprpc.NewStreamServer(cache.New(nil), false, nil)}
}

// ServeLSP serves one LSP session over conn. It returns when the
// connection ends or ctx is done.
func (e *Engine) ServeLSP(ctx context.Context, conn net.Conn) error {
	return e.server.ServeStream(ctx, jsonrpc2.NewConn(jsonrpc2.NewHeaderStream(conn)))
}
