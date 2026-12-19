package mcp

import (
	"context"
	"sync"
	"time"

	"github.com/ety001/hermes-browser/internal/config"
	"github.com/ety001/hermes-browser/internal/lease"
	"github.com/ety001/hermes-browser/internal/ws"
	"github.com/mark3labs/mcp-go/server"
)

// Server wraps the MCP server and provides browser control tools.
type Server struct {
	cfg  *config.Config
	hub  *ws.Hub
	mcpS *server.MCPServer

	// leases serializes foreground input between drivers
	// (docs/PLAN-INPUT-LEASE.md §3.1). It is pure server-side state:
	// the input_lease_* tools (lease_tools.go) never touch the extension.
	leases *lease.Manager

	// now is the clock the lease Manager judges expiry on and the lease
	// tools compute expires_in_s on — one field for both (the Manager
	// reads it through an indirection in NewServer), so a tool's answer can
	// never disagree with the Manager. time.Now in production; tests swap it
	// for a frozen clock before the server is used (freezeLeaseClock).
	now func() time.Time

	// mu guards the tab-tracking state below. MCP handlers run
	// concurrently (one goroutine per tool call) and share these fields,
	// so every access goes through the mutex-guarded accessors in this
	// file — never touch the fields directly.
	mu          sync.Mutex
	lastTabID   int // last tab created/opened by navigate or new_tab
	lockedTabID int // when non-zero, ALL operations are confined to this tab
}

// NewServer creates a new MCP Server instance, registering all tools.
func NewServer(cfg *config.Config, hub *ws.Hub) *Server {
	s := &Server{
		cfg: cfg,
		hub: hub,
		now: time.Now,
	}
	// The configured seconds become durations; NewManager normalizes
	// non-positive values to its package defaults, matching the config
	// layer's positivity requirement (P1-1). NewTimer stays nil: the
	// Manager falls back to time.NewTimer.
	s.leases = lease.NewManager(lease.Options{
		DefaultTTL: time.Duration(cfg.InputLease.DefaultTTLSecs) * time.Second,
		MaxTTL:     time.Duration(cfg.InputLease.MaxTTLSecs) * time.Second,
		MaxWait:    time.Duration(cfg.InputLease.MaxWaitSecs) * time.Second,
		// Through an indirection, so the Manager and the lease tools
		// always read the same field: swapping s.now moves both clocks.
		Now: func() time.Time { return s.now() },
	})

	s.mcpS = server.NewMCPServer(
		"hermes-browser",
		"1.0.0",
	)

	s.registerTools()
	return s
}

// MCPServer returns the underlying MCPServer for HTTP transport wrapping.
func (s *Server) MCPServer() *server.MCPServer {
	return s.mcpS
}

// DefaultSessionIdleTTL is the idle TTL the production HTTP transport gives
// its per-session transport state (docs/OPERATIONS.md §5.2 B14). mcp-go
// reclaims nothing by default (a zero TTL disables its sweeper), so a client
// that never sends the session-terminating DELETE — a killed agent, a crash,
// a client without DELETE support — used to leave one session behind for the
// life of the server process. 24h sits far above any legitimate client's
// idle gap between two tool calls.
const DefaultSessionIdleTTL = 24 * time.Hour

// NewStreamableHTTPHandler creates the production-facing Streamable HTTP
// transport for s — what cmd/server/main.go mounts behind the auth
// middleware on /mcp.
//
// The session idle sweeper is enabled with DefaultSessionIdleTTL. Sweeping
// drops the server-side transport state of a session idle longer than the
// TTL, while the default StatelessGeneratingSessionIdManager keeps accepting
// its ID (format-only validation): the client's next call succeeds on a
// fresh ephemeral session and it never has to re-initialize (B14's
// investigation conclusion). Do NOT pair this with server.WithStateful —
// that manager marks swept IDs terminated, the next call gets 404, and the
// mcp-go client surfaces ErrSessionTerminated without ever
// re-initializing on its own.
//
// extra options are applied after the default TTL option, so they can
// override any of it: tests drive this exact wiring with a short
// server.WithSessionIdleTTL and a counting server.WithSessionIdManager
// instead of copying the wiring.
func NewStreamableHTTPHandler(s *Server, extra ...server.StreamableHTTPOption) *server.StreamableHTTPServer {
	opts := make([]server.StreamableHTTPOption, 0, len(extra)+1)
	opts = append(opts, server.WithSessionIdleTTL(DefaultSessionIdleTTL))
	opts = append(opts, extra...)
	return server.NewStreamableHTTPServer(s.MCPServer(), opts...)
}

// IsExtensionConnected returns whether a Chrome Extension is currently
// connected via WebSocket.
func (s *Server) IsExtensionConnected() bool {
	return s.hub.HasClient()
}

// Tab-state accessors.
//
// lastTabID / lockedTabID are shared mutable state used by concurrent MCP
// handlers (every tool call runs in its own goroutine), so all reads and
// writes go through these mutex-guarded helpers. Compound
// "check one value, then assign another" decisions use withTabState so the
// check and the assignment happen inside one critical section and cannot
// interleave with another handler's.

// lockedTab returns the currently locked tab ID (0 = no lock active).
func (s *Server) lockedTab() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lockedTabID
}

// setLockedTab pins all operations to tab id (0 releases the lock).
func (s *Server) setLockedTab(id int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lockedTabID = id
}

// lastTab returns the tab created by the most recent navigate/new_tab
// (0 = none remembered).
func (s *Server) lastTab() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastTabID
}

// setLastTab records the tab created by the most recent navigate/new_tab.
func (s *Server) setLastTab(id int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastTabID = id
}

// withTabState runs fn while holding the tab-state mutex: fn receives the
// current (locked, last) pair and returns the new pair, which is stored
// before the mutex is released. Use it for compound read-decide-write logic
// (e.g. unlock_tab's "remember previous, then clear") so the check and the
// assignment cannot interleave with another handler's. Keep fn free of
// blocking work (no extension round trips) — hold the mutex only for
// in-memory state transitions. fn must not call the accessors above or
// withTabState itself: s.mu is not re-entrant, so doing so deadlocks.
func (s *Server) withTabState(fn func(locked, last int) (int, int)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	newLocked, newLast := fn(s.lockedTabID, s.lastTabID)
	s.lockedTabID, s.lastTabID = newLocked, newLast
}

// sendCmd is the single funnel through which this Server sends a command to
// the Extension (P2-1, docs/PLAN-INPUT-LEASE.md §11.4). It forwards to
// hub.SendCommand verbatim — no wrapping, rewriting, logging or error
// handling of its own — so every handler keeps its exact behavior while
// later phases gain one place to hook (P2-3 clears the session's tab lock
// on TAB_CLOSED / TAB_NOT_FOUND responses; P2-4 adds the lease hook).
//
// ctx is accepted for that upcoming work but deliberately unused here: this
// task is a pure move, and Go permits unused function parameters.
func (s *Server) sendCmd(ctx context.Context, method string, params any, tabID int) (*ws.Response, error) {
	return s.hub.SendCommand(method, params, tabID)
}

// getActiveTabID resolves the target tab ID from request arguments.
// Priority: tab lock > explicit tab_id arg > lastTabID (from navigate/new_tab) > active tab.
func (s *Server) getActiveTabID(ctx context.Context, args map[string]any) (int, error) {
	// Decide between lock / explicit arg / last tab inside one withTabState
	// critical section: the priority chain reads two shared fields and must
	// not observe a torn lock/last pair. The blocking extension fallback
	// below runs without holding s.mu.
	//
	// found records that one of the three local rules produced an answer.
	// It is tracked separately from the value because an explicit tab_id of
	// 0 is an answer too: the handler forwards it and the Extension decides
	// what tab 0 means (close_tab → active tab, execute_js → NO_TAB). It
	// must not be replaced by lastTab or by the active-tab query, which
	// would silently retarget the call.
	var tabID int
	var found bool
	s.withTabState(func(locked, last int) (int, int) {
		// Tab lock wins over everything: all operations stay confined.
		if locked != 0 {
			tabID, found = locked, true
			return locked, last
		}

		if arg, ok := args["tab_id"].(float64); ok {
			tabID, found = int(arg), true
			return locked, last
		}

		// Use the tab opened by the most recent navigate/new_tab call
		if last != 0 {
			tabID, found = last, true
		}
		return locked, last
	})
	if found {
		return tabID, nil
	}

	// Fallback: query the active tab from the Extension
	resp, err := s.sendCmd(ctx, ws.MethodListTabs, nil, 0)
	if err != nil {
		return 0, err
	}
	if resp.Status == "error" {
		return 0, nil
	}

	tabs, ok := resp.Data.([]any)
	if !ok || len(tabs) == 0 {
		return 0, nil
	}
	for _, t := range tabs {
		tab, ok := t.(map[string]any)
		if !ok {
			continue
		}
		if active, ok := tab["active"].(bool); ok && active {
			if id, ok := tab["id"].(float64); ok {
				return int(id), nil
			}
		}
	}
	return 0, nil
}

func (s *Server) registerTools() {
	s.mcpS.AddTool(navigateTool, s.handleNavigate)
	s.mcpS.AddTool(screenshotTool, s.handleScreenshot)
	s.mcpS.AddTool(getContentTool, s.handleGetContent)
	s.mcpS.AddTool(clickTool, s.handleClick)
	s.mcpS.AddTool(typeTool, s.handleType)
	s.mcpS.AddTool(scrollTool, s.handleScroll)
	s.mcpS.AddTool(executeJsTool, s.handleExecuteJs)
	s.mcpS.AddTool(getFieldStateTool, s.handleGetFieldState)
	s.mcpS.AddTool(resyncInputTool, s.handleResyncInput)
	s.mcpS.AddTool(waitForTool, s.handleWaitFor)
	s.mcpS.AddTool(getCookiesTool, s.handleGetCookies)
	s.mcpS.AddTool(listTabsTool, s.handleListTabs)
	s.mcpS.AddTool(switchTabTool, s.handleSwitchTab)
	s.mcpS.AddTool(closeTabTool, s.handleCloseTab)
	s.mcpS.AddTool(newTabTool, s.handleNewTab)
	s.mcpS.AddTool(hoverTool, s.handleHover)
	s.mcpS.AddTool(selectOptionTool, s.handleSelectOption)
	s.mcpS.AddTool(lockTabTool, s.handleLockTab)
	s.mcpS.AddTool(unlockTabTool, s.handleUnlockTab)

	// Input-lease tools (lease_tools.go): pure server-side state, no
	// WebSocket round trips, usable while the extension is disconnected.
	s.mcpS.AddTool(inputLeaseAcquireTool, s.handleInputLeaseAcquire)
	s.mcpS.AddTool(inputLeaseRenewTool, s.handleInputLeaseRenew)
	s.mcpS.AddTool(inputLeaseReleaseTool, s.handleInputLeaseRelease)
	s.mcpS.AddTool(inputLeaseStatusTool, s.handleInputLeaseStatus)
}
