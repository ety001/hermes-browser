package mcp

import (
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

	// leaseMu guards leaseTokenID (lease_tools.go): the ID the lease
	// Manager most recently issued or accepted through this Server's own
	// handlers, tracked so input_lease_status can answer owner_is_caller
	// for a caller presenting a lease_id token (P1-8's adopt step) without
	// exposing the bearer credential through the Manager's read API.
	leaseMu      sync.Mutex
	leaseTokenID string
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

// getActiveTabID resolves the target tab ID from request arguments.
// Priority: tab lock > explicit tab_id arg > lastTabID (from navigate/new_tab) > active tab.
func (s *Server) getActiveTabID(args map[string]any) (int, error) {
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
	resp, err := s.hub.SendCommand(ws.MethodListTabs, nil, 0)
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
