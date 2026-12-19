package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/ety001/hermes-browser/internal/auth"
	"github.com/ety001/hermes-browser/internal/cli"
	"github.com/ety001/hermes-browser/internal/config"
	"github.com/ety001/hermes-browser/internal/mcp"
	"github.com/ety001/hermes-browser/internal/ws"
	"github.com/mark3labs/mcp-go/server"
)

func main() {
	// 0. The lease CLI is dispatched before config.Load() so it never
	// touches the server's flag set (P1-8): SplitLeaseArgs recognizes
	// `lease …` and `-c/--config x.yaml lease …` (both -c spellings);
	// every other invocation — including no arguments and --help — falls
	// through to the server start below, unchanged.
	if rest, ok := cli.SplitLeaseArgs(os.Args[1:]); ok {
		os.Exit(cli.Run(rest, os.Stdout, os.Stderr))
	}

	// 1. Load configuration
	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to load config: %v\n", err)
		os.Exit(1)
	}

	// 2. stdio mode detection
	if cfg.Server.HTTP.Bind == "" && !config.IsStdinPipe() {
		fmt.Fprintf(os.Stderr, `WARNING: No HTTP bind configured and stdin is not a pipe.
The server will wait for MCP stdio input. If you meant to start
as a standalone server, configure server.http.bind in config.yaml.
`)
	}

	// 3. Create Hub (shared between WebSocket and MCP Server)
	hub := ws.NewHub(cfg)

	// 4. Start WebSocket Server (if configured)
	var wsSrv *http.Server
	if cfg.WebSocket.Bind != "" {
		wsSrv = ws.StartServer(context.Background(), cfg, hub)
	}

	// 5. Create MCP Server (with shared hub)
	mcpServer := mcp.NewServer(cfg, hub)

	// 6. Start MCP transport
	var httpSrv *http.Server
	if cfg.Server.HTTP.Bind != "" {
		httpSrv = startHTTPServer(cfg, mcpServer)
	} else {
		startStdioServer(mcpServer)
	}

	// 7. Wait for shutdown signal
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	<-sigCh

	// 8. Graceful shutdown
	fmt.Fprintf(os.Stderr, "\nShutting down...\n")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if httpSrv != nil {
		httpSrv.Shutdown(shutdownCtx)
	}
	if wsSrv != nil {
		wsSrv.Shutdown(shutdownCtx)
	}
}

// startHTTPServer creates an HTTP server wrapping the MCP StreamableHTTP
// handler with auth middleware.
func startHTTPServer(cfg *config.Config, mcpServer *mcp.Server) *http.Server {
	// The production transport, built by internal/mcp: the session idle
	// sweeper is on (mcp.DefaultSessionIdleTTL, 24h — OPERATIONS §5.2 B14),
	// so clients that never send the session-terminating DELETE no longer
	// leak one session for the life of the process.
	sseServer := mcp.NewStreamableHTTPHandler(mcpServer)

	mux := http.NewServeMux()
	// The P2-8a session-origin log wraps the MCP handler INSIDE the auth
	// middleware (internal/mcp/session_origin.go): only authenticated
	// requests reach it, so an initialize answered 401 never logs. It logs
	// exactly one [session_origin] line per MCP session, at initialize —
	// the session-ID → client mapping the P2-8 observation period joins
	// the [input_lease] verdict lines against.
	mux.Handle("/mcp", auth.HTTPMiddleware(mcp.LogSessionOrigin(sseServer), cfg.GetHTTPToken()))

	// Health check endpoint (no auth required)
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		connected := mcpServer.IsExtensionConnected()
		fmt.Fprintf(w, `{"status":"ok","extension_connected":%v}`, connected)
	})

	httpSrv := &http.Server{
		Addr:    cfg.Server.HTTP.Bind,
		Handler: mux,
	}

	go func() {
		fmt.Fprintf(os.Stderr, "MCP HTTP server listening on %s\n", cfg.Server.HTTP.Bind)
		if err := httpSrv.ListenAndServe(); err != http.ErrServerClosed {
			fmt.Fprintf(os.Stderr, "HTTP server error: %v\n", err)
		}
	}()

	return httpSrv
}

// startStdioServer starts the MCP server in stdio mode.
func startStdioServer(mcpServer *mcp.Server) {
	// In stdio mode, create a StreamableHTTP server and use stdio transport.
	// The transport is built and discarded: no handler is mounted, it never
	// serves a request, so no session can ever be created here — the idle
	// sweeper (B14) has nothing to reclaim and is deliberately NOT added to
	// this placeholder call.
	_ = server.NewStreamableHTTPServer(
		mcpServer.MCPServer(),
	)

	fmt.Fprintf(os.Stderr, "MCP server running in stdio mode\n")
	// Note: Full stdio transport requires additional mcp-go integration.
	// For now, this serves as a placeholder.
}
