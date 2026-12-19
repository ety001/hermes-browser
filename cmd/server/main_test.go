package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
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

// ---------------------------------------------------------------------------
// P2-8a (docs/PLAN-INPUT-LEASE.md §11.4): the session-origin log middleware
// on /mcp sits INSIDE the auth middleware — main.go's startHTTPServer wiring.
// ---------------------------------------------------------------------------

// originStderrCapture redirects os.Stderr into a regular temp file for the
// duration of a test (the middleware resolves os.Stderr at the moment of
// the write; a write to a regular file is synchronous, so by the time
// ServeHTTP has returned the line is on the file — no pipe + goroutine
// copy, the discipline the e2e layer documents for the same reason).
type originStderrCapture struct {
	prev *os.File
	f    *os.File
	path string
}

func captureOriginStderr(t *testing.T) *originStderrCapture {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "origin-stderr-*.log")
	if err != nil {
		t.Fatalf("capture file: %v", err)
	}
	c := &originStderrCapture{prev: os.Stderr, f: f, path: f.Name()}
	os.Stderr = f
	t.Cleanup(c.stop)
	return c
}

func (c *originStderrCapture) stop() {
	if c.f == nil {
		return
	}
	os.Stderr = c.prev
	_ = c.f.Close()
	c.f = nil
}

// String is everything written to the captured stderr so far.
func (c *originStderrCapture) String() string {
	b, err := os.ReadFile(c.path)
	if err != nil {
		return ""
	}
	return string(b)
}

// originLines is every [session_origin] line written so far.
func (c *originStderrCapture) originLines() []string {
	var out []string
	for _, line := range strings.Split(strings.TrimSuffix(c.String(), "\n"), "\n") {
		if strings.HasPrefix(line, "[session_origin]") {
			out = append(out, line)
		}
	}
	return out
}

// TestSessionOriginLogWiredInsideAuth pins the production wiring through
// startHTTPServer itself: on /mcp, the session-origin middleware is reached
// only PAST the auth middleware, so
//
//   - an initialize without credentials is answered 401 and logs NOTHING
//     (this is the assertion that kills mounting it outside the auth
//     middleware), and
//   - an initialize WITH credentials logs exactly one [session_origin] line
//     whose id is the response's Mcp-Session-Id and whose client/version are
//     the initialize's clientInfo (this is the assertion that kills removing
//     the wiring).
func TestSessionOriginLogWiredInsideAuth(t *testing.T) {
	cfg := config.DefaultConfig()
	// An ephemeral loopback port: nothing else can be listening there and
	// nothing outside this process can reach it.
	cfg.Server.HTTP.Bind = "127.0.0.1:0"
	cfg.Server.HTTP.Token = "session-origin-wiring-token"
	mcpServer := mcp.NewServer(cfg, ws.NewHub(cfg))

	// The stderr capture MUST be in place before startHTTPServer: its
	// serving goroutine reads the os.Stderr package variable when it
	// announces the listener, and the swap has to happen-before that
	// goroutine's start (the go statement is the synchronization edge) or
	// -race reports a read/write race between the two.
	cap := captureOriginStderr(t)

	httpSrv := startHTTPServer(cfg, mcpServer)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(ctx)
	})

	initBody := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"main-wiring-probe","version":"9"}}}`

	// 1. No credentials: 401, zero lines — even when the request carries a
	// session header. The request-header variant is the discriminator for
	// the mounting ORDER: an unauthenticated initialize never reaches the
	// middleware (inside auth), so it cannot log even via the request-header
	// fallback; mounted outside the auth middleware it would (a 401 response
	// names no session, the request header does, and a line appears).
	noAuth := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(initBody))
	noAuth.Header.Set("Content-Type", "application/json")
	noAuth.Header.Set("Accept", "application/json, text/event-stream")
	noAuth.Header.Set("Mcp-Session-Id", "mcp-session-unauthenticated-probe")
	recNoAuth := httptest.NewRecorder()
	httpSrv.Handler.ServeHTTP(recNoAuth, noAuth)
	if recNoAuth.Code != http.StatusUnauthorized {
		t.Errorf("initialize without credentials = %d, want 401", recNoAuth.Code)
	}
	if got := len(cap.originLines()); got != 0 {
		t.Errorf("an unauthenticated initialize logged %d [session_origin] line(s) (%v), want 0 — the middleware must sit inside the auth middleware", got, cap.originLines())
	}

	// 2. With credentials: 200, exactly one line naming the client.
	withAuth := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(initBody))
	withAuth.Header.Set("Content-Type", "application/json")
	withAuth.Header.Set("Accept", "application/json, text/event-stream")
	withAuth.Header.Set("Authorization", "Bearer "+cfg.Server.HTTP.Token)
	recAuth := httptest.NewRecorder()
	httpSrv.Handler.ServeHTTP(recAuth, withAuth)
	if recAuth.Code != http.StatusOK {
		t.Fatalf("authenticated initialize = %d, want 200 (body %q)", recAuth.Code, recAuth.Body.String())
	}
	lines := cap.originLines()
	if len(lines) != 1 {
		t.Fatalf("an authenticated initialize logged %d [session_origin] line(s) (%q), want exactly 1 — the middleware must be wired", len(lines), cap.String())
	}
	if !strings.Contains(lines[0], "client=main-wiring-probe") || !strings.Contains(lines[0], "version=9") {
		t.Errorf("session_origin line = %q, want client=main-wiring-probe version=9", lines[0])
	}
	sessID := recAuth.Header().Get("Mcp-Session-Id")
	if sessID == "" {
		t.Fatal("the initialize response carries no Mcp-Session-Id")
	}
	if !strings.Contains(lines[0], "id="+sessID) {
		t.Errorf("session_origin line = %q, want id=%q (the response header's session id)", lines[0], sessID)
	}
}
