package main

import (
	"context"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ety001/hermes-browser/internal/config"
	"github.com/ety001/hermes-browser/internal/mcp"
	"github.com/ety001/hermes-browser/internal/ws"
)

// sweeperGoroutines counts the live mcp-go session-idle sweeper goroutines
// in this process. mcp-go starts exactly one, named after
// (*StreamableHTTPServer).startSessionSweeper, when — and only when — the
// transport is built with a positive idle TTL; it is the only trace the
// 24h production default leaves within the lifetime of a test.
func sweeperGoroutines() int {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			// Each sweeper goroutine names its function once in its own
			// frame ("created by …startSessionSweeper" has no ".func1").
			return strings.Count(string(buf[:n]), "startSessionSweeper.func1")
		}
		buf = make([]byte, 2*len(buf))
	}
}

// TestSessionSweeperRunsInHTTPServer pins cmd/server's own wiring
// (OPERATIONS §5.2 B14): the HTTP transport main.go mounts is built through
// mcp.NewStreamableHTTPHandler, so the session idle sweeper is running.
// Through mcp-go's bare server.NewStreamableHTTPServer — the wiring before
// P1-9b — nothing reclaims a session the client fails to terminate, and no
// sweeper goroutine exists. The sweeper itself is what the internal/mcp
// session-idle tests exercise; here only its presence is asserted.
func TestSessionSweeperRunsInHTTPServer(t *testing.T) {
	cfg := config.DefaultConfig()
	// An ephemeral loopback port: nothing else can be listening there and
	// nothing outside this process can reach it.
	cfg.Server.HTTP.Bind = "127.0.0.1:0"
	cfg.Server.HTTP.Token = "session-idle-test-token"
	mcpServer := mcp.NewServer(cfg, ws.NewHub(cfg))

	before := sweeperGoroutines()
	httpSrv := startHTTPServer(cfg, mcpServer)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(ctx)
	})

	// The goroutine is started synchronously by the constructor, so it is
	// there the moment startHTTPServer returns.
	if started := sweeperGoroutines() - before; started != 1 {
		t.Errorf("startHTTPServer started %d session sweeper goroutine(s), want 1: the production transport must come from mcp.NewStreamableHTTPHandler (idle TTL %s)", started, mcp.DefaultSessionIdleTTL)
	}
}

// TestSessionSweeperAbsentInStdioPlaceholder pins the other half of the wiring
// decision: the stdio placeholder builds a bare mcp-go transport that is
// never mounted and never serves a request, so no session can exist there
// and the session sweeper is deliberately not started for it.
func TestSessionSweeperAbsentInStdioPlaceholder(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Server.HTTP.Token = "session-idle-test-token"
	mcpServer := mcp.NewServer(cfg, ws.NewHub(cfg))

	before := sweeperGoroutines()
	startStdioServer(mcpServer)
	if started := sweeperGoroutines() - before; started != 0 {
		t.Errorf("startStdioServer started %d session sweeper goroutine(s), want 0: the placeholder serves no request, so it has no session to reclaim", started)
	}
}
