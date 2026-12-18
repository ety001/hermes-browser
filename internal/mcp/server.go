package mcp

import (
	"sync"

	"github.com/ety001/hermes-browser/internal/config"
	"github.com/ety001/hermes-browser/internal/ws"
	"github.com/mark3labs/mcp-go/server"
)

// Server wraps the MCP server and provides browser control tools.
type Server struct {
	cfg  *config.Config
	hub  *ws.Hub
	mcpS *server.MCPServer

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
	}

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
// in-memory state transitions.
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
	var resolved int
	s.withTabState(func(locked, last int) (int, int) {
		// Tab lock wins over everything: all operations stay confined.
		if locked != 0 {
			resolved = locked
			return locked, last
		}

		if tabID, ok := args["tab_id"]; ok {
			if id, ok := tabID.(float64); ok {
				resolved = int(id)
				return locked, last
			}
		}

		// Use the tab opened by the most recent navigate/new_tab call
		if last != 0 {
			resolved = last
		}
		return locked, last
	})
	if resolved != 0 {
		return resolved, nil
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
}
