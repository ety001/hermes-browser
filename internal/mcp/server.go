package mcp

import (
	"context"
	"io"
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

	// leaseLogW receives the [input_lease] verdict lines of the P2-4
	// enforcement hook (lease_enforce.go, §3.6). nil means os.Stderr —
	// production logs there; tests inject a buffer to assert the lines.
	// It is touched only on a non-holder verdict in advisory / strict:
	// mode=off and a holding caller never reach the log.
	leaseLogW io.Writer
	// leaseLogMu serialises the hook's writes to leaseLogW so that one
	// verdict line (written in a single Write) never interleaves with
	// another, whatever writer is installed.
	leaseLogMu sync.Mutex

	// mu guards the per-session tab-tracking state below. MCP handlers run
	// concurrently (one goroutine per tool call) and share the map, so
	// every access goes through the mutex-guarded accessors in this file —
	// never touch the map or its entries directly.
	//
	// Since P2-2 (docs/PLAN-INPUT-LEASE.md §11.4) the state is keyed by
	// sessionID(ctx): one session's lock and last tab are invisible to the
	// others (backlog B4). Callers with no session identity share the ""
	// entry, which keeps single-client and legacy behavior identical to the
	// pre-P2-2 process-level fields.
	mu        sync.Mutex
	tabStates map[string]*tabState
}

// tabState is one MCP session's tab-tracking state.
type tabState struct {
	locked int // tab locked via lock_tab (0 = no lock active)
	last   int // last tab opened by this session's navigate/new_tab (0 = none)
}

// NewServer creates a new MCP Server instance, registering all tools.
func NewServer(cfg *config.Config, hub *ws.Hub) *Server {
	s := &Server{
		cfg:       cfg,
		hub:       hub,
		now:       time.Now,
		tabStates: make(map[string]*tabState),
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

	// P2-3 (docs/PLAN-INPUT-LEASE.md §11.4): the server stopped mirroring
	// lock_tab / unlock_tab to the extension, so the extension's own
	// lockedTabID only ever holds what a PRE-P2-3 server wrote there (the
	// lock handlers used to sync it on every call). Such a stale lock
	// survives a server upgrade inside the extension's service worker and —
	// because resolveLockedTab (extension/background.js:304-318) reroutes
	// every tab_id-less command to it and rejects new_tab with TAB_LOCKED —
	// silently takes over command routing behind this server's back, state
	// the server cannot see. Clear it once per (re)connect, best-effort.
	//
	// This is the ONLY place in the server that still sends a lock-class
	// command to the extension, and it only ever clears — never sets.
	hub.SetOnRegister(func() {
		// Best-effort by design: result and error are ignored, and a dead
		// or mute extension just costs this (already detached) hook
		// goroutine one hub-timeout wait. tabID 0 keeps sendCmd's
		// lock-release path out of it, and unlock_tab is excluded there
		// anyway.
		_, _ = s.sendCmd(context.Background(), ws.MethodUnlockTab, nil, 0)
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
// Tab state is per MCP session (P2-2, docs/PLAN-INPUT-LEASE.md §11.4): every
// accessor takes the session ID string — sessionID(ctx) of the calling
// handler — and touches only that session's entry. All reads and writes go
// through these mutex-guarded helpers; nothing outside them touches
// s.tabStates. Compound "check one value, then assign another" decisions use
// withTabState so the check and the assignment happen inside one critical
// section and cannot interleave with another handler's.
//
// Boundedness: a session never signals its end to the server, so an entry
// whose locked and last are both 0 is deleted by the write that produced
// that state (e.g. unlock_tab in a session with no remembered last tab).
// Reads never create entries: sessions that only call read-only tools, only
// the lease tools, or only unlock leave nothing behind in the map.

// lockedTab returns sess's locked tab ID (0 = no lock active for it).
func (s *Server) lockedTab(sess string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if st, ok := s.tabStates[sess]; ok {
		return st.locked
	}
	return 0
}

// setLockedTab pins all of sess's operations to tab id (0 releases its lock).
func (s *Server) setLockedTab(sess string, id int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var last int
	if st, ok := s.tabStates[sess]; ok {
		last = st.last
	}
	s.storeTabState(sess, id, last)
}

// lastTab returns the tab sess opened most recently by navigate/new_tab
// (0 = none remembered for it).
func (s *Server) lastTab(sess string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if st, ok := s.tabStates[sess]; ok {
		return st.last
	}
	return 0
}

// setLastTab records the tab sess opened most recently by navigate/new_tab.
func (s *Server) setLastTab(sess string, id int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var locked int
	if st, ok := s.tabStates[sess]; ok {
		locked = st.locked
	}
	s.storeTabState(sess, locked, id)
}

// withTabState runs fn while holding the tab-state mutex: fn receives sess's
// current (locked, last) pair and returns the new pair, which is stored
// before the mutex is released. Use it for compound read-decide-write logic
// (e.g. unlock_tab's "remember previous, then clear", or getActiveTabID's
// priority chain) so the check and the assignment cannot interleave with
// another handler's. Keep fn free of blocking work (no extension round
// trips) — hold the mutex only for in-memory state transitions. fn must not
// call the accessors above or withTabState itself: s.mu is not re-entrant,
// so doing so deadlocks.
func (s *Server) withTabState(sess string, fn func(locked, last int) (int, int)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.tabStates[sess]
	if !ok {
		locked, last := fn(0, 0)
		s.storeTabState(sess, locked, last)
		return
	}
	newLocked, newLast := fn(st.locked, st.last)
	s.storeTabState(sess, newLocked, newLast)
}

// storeTabState writes (locked, last) for sess under an already-held mutex.
// An all-zero pair is deleted instead of stored — the map's boundedness rule
// — and an all-zero write for an unknown session creates nothing, so pure
// readers never materialize an entry.
func (s *Server) storeTabState(sess string, locked, last int) {
	if locked == 0 && last == 0 {
		delete(s.tabStates, sess)
		return
	}
	s.tabStates[sess] = &tabState{locked: locked, last: last}
}

// sendCmd is the single funnel through which this Server sends a command to
// the Extension (P2-1, docs/PLAN-INPUT-LEASE.md §11.4). It forwards to
// hub.SendCommand verbatim — no wrapping, rewriting, logging or error
// handling of its own — so every handler keeps its exact behavior, and later
// phases find every send in one place (P2-4 will add the lease hook).
// phases find every send in one place. (The P2-4 input-lease hook does
// NOT sit here: it is called at the four foreground-changing handlers
// in lease_enforce.go.)
//
//
// P2-3 adds the one piece of behavior the funnel exists for: when a command
// that was routed to a specific tab (tabID > 0; tab_id-less commands route
// nowhere in particular) comes back with an error, and that tab is still
// exactly the calling session's lock, the lock is released iff the tab is
// really gone (releaseLockIfTabGone) — the server-side replacement for the
// extension's own auto-release on tab close (background.js onRemoved), which
// cannot see the per-session lock. The response itself is returned
// untouched: the caller still sees this call's error, and only the NEXT
// operation resolves a live tab.
//
// Tab-less commands can never trigger it (releaseCheckDue): lock_tab /
// unlock_tab and list_tabs, and every tabID <= 0 call — which covers the
// connect-time legacy-lock cleanup (NewServer's hook) and the verification
// list_tabs that releaseLockIfTabGone itself sends, so the release can never
// recurse.
func (s *Server) sendCmd(ctx context.Context, method string, params any, tabID int) (*ws.Response, error) {
	resp, err := s.hub.SendCommand(method, params, tabID)
	if err == nil && resp != nil && resp.Status == "error" && releaseCheckDue(method, tabID) {
		s.releaseLockIfTabGone(ctx, tabID, resp)
	}
	return resp, err
}

// extCodeNoTab is the one extension-side code that has no constant in
// internal/ws/protocol.go because the hub itself never sends it — only the
// extension puts it on the wire (extension/background.js).
const extCodeNoTab = "NO_TAB"

// releaseCheckDue reports whether an error response to this command may
// lead to a tab-lock release: only commands routed to a specific tab, and
// never the tab-less ones. list_tabs is excluded explicitly (not only by
// its tabID 0) because it is the verifier — an error from it says nothing
// about any one tab, and letting it re-enter would let a failing verifier
// verify itself.
func releaseCheckDue(method string, tabID int) bool {
	if tabID <= 0 {
		return false
	}
	switch method {
	case ws.MethodLockTab, ws.MethodUnlockTab, ws.MethodListTabs:
		return false
	}
	return true
}

// releaseLockIfTabGone releases the calling session's tab lock when the
// command it just sent to tabID came back with resp, an error response,
// and the tab is really gone. Two steps, both required:
//
//  1. tabID must be that session's lock RIGHT NOW (sessionID(ctx); the
//     shared "" entry for session-less callers). An error on an explicit
//     tab_id, or on the session's last tab while it is unlocked, releases
//     nothing — and skips the round trip of step 2 entirely.
//  2. The tab must be gone:
//     - tabGoneOnTheWire(resp): a definite no-such-tab verdict releases at
//     once, with no extra round trip.
//     - any OTHER error (UNKNOWN, JS_EXECUTION_ERROR, TIMEOUT,
//     ELEMENT_NOT_FOUND, TAB_LOCKED, …) proves nothing on its own — for a
//     closed tab the real extension answers UNKNOWN / JS_EXECUTION_ERROR
//     with whatever text Chrome's API rejection carries, which the server
//     must not try to read (it is not a protocol field; see
//     tabGoneOnTheWire). So the extension's own tab list decides: one
//     list_tabs, and the lock goes only if tabID is absent from a
//     successfully parsed list. Tab still listed, or list_tabs failing
//     (extension gone, error status, unparseable data) → no release:
//     fail-safe, the lock survives until a later command can prove the tab
//     is gone.
//
// The release is the compare-and-clear of clearLockedTabIfEqualTo, so a
// lock_tab that moved this session's lock elsewhere during the round trip
// is never clobbered; last and every other session stay untouched.
func (s *Server) releaseLockIfTabGone(ctx context.Context, tabID int, resp *ws.Response) {
	sess := sessionID(ctx)
	if s.lockedTab(sess) != tabID {
		return
	}
	if tabGoneOnTheWire(resp) {
		s.clearLockedTabIfEqualTo(ctx, tabID)
		return
	}
	if present, verified := s.tabListedByExtension(ctx, tabID); verified && !present {
		s.clearLockedTabIfEqualTo(ctx, tabID)
	}
}

// tabGoneOnTheWire reports whether resp is, by its code alone, a definite
// "the tab this command was routed to does not exist" verdict. Only the
// protocol-level no-such-tab codes count (internal/ws/protocol.go; verified
// against extension/background.js — the plan's TAB_CLOSED is never sent):
//
//   - TAB_NOT_FOUND and NO_TAB. background.js throws them only when the
//     routed id is falsy (switch_tab's "tab_id is required" guard,
//     screenshot / execute_js "requires a tab_id", lock_tab's "No active
//     tab found"), so behind a non-zero tab_id they cannot occur today;
//     they are still trusted because they are the codes' defined meaning and
//     a future source must not have to bypass the release.
//   - For a non-zero id that no longer exists the extension has NO dedicated
//     code: the chrome.tabs / chrome.scripting rejection is a plain Error
//     without a code property, which falls into the catch-all
//     `code: err.code || 'UNKNOWN'` (handleBackgroundCommand /
//     forwardToContentScript), or into JS_EXECUTION_ERROR through
//     execute_js's wrapper. The message beside those codes is Chrome's API
//     text, not a protocol field — nothing here matches it; such responses
//     are settled by the list_tabs verification instead.
//
// Everything else (UNKNOWN, JS_EXECUTION_ERROR, TIMEOUT, ELEMENT_NOT_FOUND,
// NAVIGATION_ERROR, TAB_LOCKED, TAB_NOT_VISIBLE, TAB_CLOSED, …) is "not
// proven either way" and goes to the verification.
func tabGoneOnTheWire(resp *ws.Response) bool {
	switch resp.Code {
	case ws.ErrCodeTabNotFound, extCodeNoTab:
		return true
	}
	return false
}

// tabListedByExtension asks the Extension for its tab list and reports
// whether tabID is in it. verified is false whenever the list could not be
// obtained and parsed — transport error, error status, or data that is not
// an array — and then present is meaningless: the caller must release
// nothing.
//
// The request goes through sendCmd with tabID 0, so it can never enter the
// release path itself (no recursion).
func (s *Server) tabListedByExtension(ctx context.Context, tabID int) (present, verified bool) {
	resp, err := s.sendCmd(ctx, ws.MethodListTabs, nil, 0)
	if err != nil || resp == nil || resp.Status != "success" {
		return false, false
	}
	tabs, ok := resp.Data.([]any)
	if !ok {
		return false, false
	}
	for _, t := range tabs {
		tab, ok := t.(map[string]any)
		if !ok {
			continue
		}
		if id, ok := tab["id"].(float64); ok && int(id) == tabID {
			return true, true
		}
	}
	return false, true
}

// clearLockedTabIfEqualTo releases the calling session's tab lock when — and
// only when — it still points at tabID, leaving last and every other session
// untouched. The session is read from ctx (sessionID), so the release lands
// in exactly the session whose command found its tab gone — never the shared
// "" entry or another session's. The compare-and-clear runs inside one
// withTabState critical section so it can never clobber a lock_tab that a
// concurrent call of the same session just moved to a different tab.
func (s *Server) clearLockedTabIfEqualTo(ctx context.Context, tabID int) {
	sess := sessionID(ctx)
	s.withTabState(sess, func(locked, last int) (int, int) {
		if locked == tabID {
			return 0, last
		}
		return locked, last
	})
}

// getActiveTabID resolves the target tab ID from request arguments, for the
// session that issued the call (sessionID(ctx); session-less callers share
// the "" entry). Priority: that session's tab lock > explicit tab_id arg >
// that session's lastTab (from its own navigate/new_tab) > active tab.
func (s *Server) getActiveTabID(ctx context.Context, args map[string]any) (int, error) {
	// Decide between lock / explicit arg / last tab inside one withTabState
	// critical section: the priority chain reads the session's two fields
	// and must not observe a torn lock/last pair. The blocking extension
	// fallback below runs without holding s.mu.
	//
	// found records that one of the three local rules produced an answer.
	// It is tracked separately from the value because an explicit tab_id of
	// 0 is an answer too: the handler forwards it and the Extension decides
	// what tab 0 means (close_tab → active tab, execute_js → NO_TAB). It
	// must not be replaced by lastTab or by the active-tab query, which
	// would silently retarget the call.
	//
	// The fn never writes, so a session with no entry (read-only or lease
	// tool traffic) does not materialize one.
	var tabID int
	var found bool
	s.withTabState(sessionID(ctx), func(locked, last int) (int, int) {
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
	id, _, err := s.activeTabFromExtension(ctx)
	return id, err
}

// activeTabFromExtension asks the Extension for its tab list and returns the
// active entry: its id plus the raw tab map (url/title for callers that show
// them). It is the ONE place the active tab is parsed — getActiveTabID's
// fallback and the tab_id-less lock_tab (P2-3) both resolve through it.
//
// No usable active entry — list_tabs transport error aside — reads as
// (0, nil, nil): the status-error and unparseable-data cases are swallowed
// exactly as getActiveTabID's fallback always did (the caller then routes
// tab 0), and a transport error is returned unchanged.
func (s *Server) activeTabFromExtension(ctx context.Context) (int, map[string]any, error) {
	resp, err := s.sendCmd(ctx, ws.MethodListTabs, nil, 0)
	if err != nil {
		return 0, nil, err
	}
	if resp.Status == "error" {
		return 0, nil, nil
	}

	tabs, ok := resp.Data.([]any)
	if !ok {
		return 0, nil, nil
	}
	for _, t := range tabs {
		tab, ok := t.(map[string]any)
		if !ok {
			continue
		}
		if active, ok := tab["active"].(bool); ok && active {
			if id, ok := tab["id"].(float64); ok {
				return int(id), tab, nil
			}
		}
	}
	return 0, nil, nil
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
