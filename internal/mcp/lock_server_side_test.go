package mcp

// P2-3 (docs/PLAN-INPUT-LEASE.md §11.4) at the wire level, against stub
// extensions that mimic the real one's command routing:
//
//   - no handler puts lock_tab / unlock_tab on the wire anymore — all 19 WS
//     tools are driven, including lock_tab / unlock_tab themselves; the only
//     lock-class frame left is the connect hook's single unlock_tab, which
//     every test consumes explicitly and whose exactly-once-per-connect
//     behavior is pinned on its own.
//   - a session whose locked tab is answered with the extension's real
//     "tab does not exist" verdicts has its lock released server-side: the
//     caller still sees that one error, the next tab_id-less operation
//     resolves a live tab (session last, or the active tab from list_tabs),
//     last is untouched, other sessions keep their locks, and unlocked
//     sessions receiving the same verdicts change no state.
//   - tab_id-less lock_tab resolves the active tab server-side from
//     list_tabs (one list_tabs frame on the wire, no lock_tab frame).
//   - the connect hook clears a legacy extension-side lock that a pre-P2-3
//     server left behind: the stub routes like resolveLockedTab until the
//     hook's unlock_tab lands, after which commands reach the tabs they
//     name.
//
// Session ctxs reuse leaseSessionCtx (lease_tools_contract_test.go); the
// stubs follow the same connect/cleanup shape as echoExtension /
// fakeExtension (sendcmd_test.go / lease_tools_ws_test.go).

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	wslib "github.com/coder/websocket"

	"github.com/ety001/hermes-browser/internal/config"
	"github.com/ety001/hermes-browser/internal/ws"
	mcplib "github.com/mark3labs/mcp-go/mcp"
)

// routingExtension stands in for the Chrome extension with configurable
// command routing: respond decides the Response for every incoming request,
// and every request is recorded in frames in arrival order — including the
// connect hook's unlock_tab, so tests can prove exactly what was sent.
type routingExtension struct {
	srv     *httptest.Server
	frames  chan ws.Request
	respond func(req ws.Request) ws.Response
}

func startRoutingExtension(t *testing.T, respond func(req ws.Request) ws.Response) *routingExtension {
	t.Helper()
	readCtx, cancelRead := context.WithCancel(context.Background())
	re := &routingExtension{frames: make(chan ws.Request, 256), respond: respond}
	re.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := wslib.Accept(w, r, &wslib.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer conn.Close(wslib.StatusNormalClosure, "")
		for {
			_, data, err := conn.Read(readCtx)
			if err != nil {
				return
			}
			var req ws.Request
			if err := json.Unmarshal(data, &req); err != nil {
				continue
			}
			select {
			case re.frames <- req:
			default:
			}
			answer := re.respond(req)
			answer.ID = req.ID
			out, _ := json.Marshal(answer)
			writeCtx, cancelWrite := context.WithTimeout(readCtx, 5*time.Second)
			_ = conn.Write(writeCtx, wslib.MessageText, out)
			cancelWrite()
		}
	}))
	// Same cleanup ordering as the other stubs: the client side goes first,
	// then the read loop is canceled, then the server may shut down.
	t.Cleanup(re.srv.Close)
	t.Cleanup(cancelRead)
	return re
}

// connect dials the routing extension and registers the connection with s's
// hub (same shape as the other stubs' connect methods).
func (re *routingExtension) connect(t *testing.T, s *Server) {
	t.Helper()
	conn, _, err := wslib.Dial(context.Background(), "ws"+strings.TrimPrefix(re.srv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial the routing extension: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(wslib.StatusNormalClosure, "") })
	ws.NewClient(context.Background(), conn, s.hub)

	deadline := time.Now().Add(5 * time.Second)
	for !s.IsExtensionConnected() {
		if time.Now().After(deadline) {
			t.Fatal("the hub never registered the routing extension")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// awaitFrame reads frames until a request with the given method arrives
// (skipping anything else in between, e.g. the connect hook's unlock_tab)
// and returns the matching request.
func awaitFrame(t *testing.T, frames <-chan ws.Request, method string) ws.Request {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		select {
		case req := <-frames:
			if req.Method == method {
				return req
			}
		default:
			if time.Now().After(deadline) {
				t.Fatalf("no %q frame arrived on the wire within 5s", method)
			}
			time.Sleep(2 * time.Millisecond)
		}
	}
}

// consumeConnectUnlock consumes the single unlock_tab frame the P2-3
// connection hook sends on every extension connect and checks its shape
// (tab_id 0, no params). Fails unless the frame is there.
func consumeConnectUnlock(t *testing.T, frames <-chan ws.Request) {
	t.Helper()
	req := awaitFrame(t, frames, ws.MethodUnlockTab)
	if req.TabID != 0 || req.Params != nil {
		t.Errorf("connect hook's unlock_tab frame: tab_id=%d params=%v, want tab_id=0 and no params", req.TabID, req.Params)
	}
}

// assertNoMoreUnlocks fails if another unlock_tab frame arrives within a
// short grace window: the connect hook must fire exactly once per
// connection, and no handler may add to it.
func assertNoMoreUnlocks(t *testing.T, frames <-chan ws.Request) {
	t.Helper()
	deadline := time.Now().Add(300 * time.Millisecond)
	for {
		select {
		case req := <-frames:
			if req.Method == ws.MethodUnlockTab {
				t.Fatalf("a second unlock_tab frame arrived on the wire: %+v", req)
			}
		default:
			if time.Now().After(deadline) {
				return
			}
			time.Sleep(2 * time.Millisecond)
		}
	}
}

// drainAll returns every frame that arrives within a quiet window, so a test
// can assert the complete set of frames a call produced.
func drainAll(t *testing.T, frames <-chan ws.Request, quiet time.Duration) []ws.Request {
	t.Helper()
	deadline := time.Now().Add(quiet)
	var out []ws.Request
	for {
		select {
		case req := <-frames:
			out = append(out, req)
			deadline = time.Now().Add(quiet)
		default:
			if time.Now().After(deadline) {
				return out
			}
			time.Sleep(2 * time.Millisecond)
		}
	}
}

// collectFrames reads exactly n frames from frames and returns their
// methods in arrival order.
func collectFrames(t *testing.T, frames <-chan ws.Request, n int) []string {
	t.Helper()
	out := make([]string, 0, n)
	deadline := time.Now().Add(5 * time.Second)
	for len(out) < n {
		select {
		case req := <-frames:
			out = append(out, req.Method)
		default:
			if time.Now().After(deadline) {
				t.Fatalf("only %d/%d expected frames arrived on the wire", len(out), n)
			}
			time.Sleep(2 * time.Millisecond)
		}
	}
	return out
}

// TestHandlersSendNoLockCommandsOnTheWire drives ALL 19 WS tools through
// their handlers, including lock_tab and unlock_tab themselves, and pins the
// exact frame sequence on the wire: the connect hook's unlock_tab first, and
// not a single lock_tab / unlock_tab frame from any handler. The exact
// sequence (not a filtered scan) also proves no handler sneaks in an extra
// frame anywhere else.
func TestHandlersSendNoLockCommandsOnTheWire(t *testing.T) {
	te := startTabbedExtension(t)
	s := newTestServer()
	te.connect(t, s)

	// First frame on the wire is the connect hook's legacy-lock cleanup.
	consumeConnectUnlock(t, te.frames)
	assertNoMoreUnlocks(t, te.frames)

	// A fresh session per tool, so one call's lock / last state cannot
	// retarget another's tab resolution: every tab_id-less call then goes
	// through the list_tabs fallback, which is what the expected sequence
	// below assumes (the stub answers list_tabs unparseably, i.e. tab 0).
	ctx := func(name string) context.Context { return leaseSessionCtx(s, "sweep-"+name) }

	type step struct {
		name string
		args map[string]any
		run  func(context.Context, mcplib.CallToolRequest) (*mcplib.CallToolResult, error)
	}
	steps := []step{
		{"navigate", map[string]any{"url": "https://sweep.example/1"}, s.handleNavigate},
		{"screenshot", nil, s.handleScreenshot},
		{"get_content", nil, s.handleGetContent},
		{"click", map[string]any{"selector": "#a"}, s.handleClick},
		{"type", map[string]any{"selector": "#a", "text": "hi"}, s.handleType},
		{"scroll", nil, s.handleScroll},
		{"execute_js", map[string]any{"expression": "1"}, s.handleExecuteJs},
		{"wait_for", map[string]any{"selector": "#a"}, s.handleWaitFor},
		{"get_cookies", nil, s.handleGetCookies},
		{"list_tabs", nil, s.handleListTabs},
		{"switch_tab", map[string]any{"tab_id": float64(123)}, s.handleSwitchTab},
		{"close_tab", nil, s.handleCloseTab},
		{"new_tab", map[string]any{"url": "https://sweep.example/2"}, s.handleNewTab},
		{"hover", map[string]any{"selector": "#a"}, s.handleHover},
		{"select_option", map[string]any{"selector": "#s", "value": "v"}, s.handleSelectOption},
		{"lock_tab", map[string]any{"tab_id": float64(777)}, s.handleLockTab},
		{"unlock_tab", nil, s.handleUnlockTab},
		{"get_field_state", map[string]any{"selector": "#a"}, s.handleGetFieldState},
		{"resync_input", map[string]any{"selector": "#a"}, s.handleResyncInput},
	}

	for _, st := range steps {
		callCtx := ctx(st.name)
		res, err := st.run(callCtx, mcplib.CallToolRequest{
			Params: mcplib.CallToolParams{Name: st.name, Arguments: st.args},
		})
		if err != nil {
			t.Fatalf("%s returned a Go error: %v", st.name, err)
		}
		if res == nil {
			t.Fatalf("%s returned a nil result", st.name)
		}
	}

	// The exact wire sequence for the 19 calls above: nothing but the
	// commands themselves (plus the list_tabs fallbacks), never a
	// lock_tab / unlock_tab frame.
	want := []string{
		"new_tab",
		"list_tabs", "screenshot",
		"list_tabs", "get_content",
		"list_tabs", "click",
		"list_tabs", "type",
		"list_tabs", "scroll",
		"list_tabs", "execute_js",
		"list_tabs", "wait_for",
		"list_tabs", "get_cookies",
		"list_tabs",
		"switch_tab",
		"list_tabs", "close_tab",
		"new_tab",
		"list_tabs", "hover",
		"list_tabs", "select_option",
		// lock_tab / unlock_tab contribute nothing on the wire
		"list_tabs", "get_field_state",
		"list_tabs", "resync_input",
	}
	got := collectFrames(t, te.frames, len(want))
	for i, method := range got {
		if method == ws.MethodLockTab || method == ws.MethodUnlockTab {
			t.Fatalf("frame #%d on the wire is %q; handlers must never send lock commands", i, method)
		}
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("wire sequence for the 19 tools:\n  got  %v\n  want %v", got, want)
	}
	// The sweep's lock_tab / unlock_tab pair was pure server-side state: the
	// lock was really taken, and the unlock cleared its own session's (the
	// two steps run in different sessions, so nothing else could clear it).
	if gotLocked := s.lockedTab("sweep-lock_tab"); gotLocked != 777 {
		t.Fatalf("lockedTab(sweep-lock_tab) = %d, want 777 (lock_tab must still set the server-side lock)", gotLocked)
	}
	if gotLocked := s.lockedTab("sweep-unlock_tab"); gotLocked != 0 {
		t.Fatalf("lockedTab(sweep-unlock_tab) = %d, want 0", gotLocked)
	}
}

// TestLockReleasedWhenExtensionReportsTabGone is the DoD proof: a session's
// locked tab is answered with the extension's real "tab does not exist"
// verdict → the session's lock is released server-side (and only that
// session's), the caller still sees this one error, last is untouched, and
// the session's NEXT tab_id-less get_content resolves its own last tab —
// not the dead one.
func TestLockReleasedWhenExtensionReportsTabGone(t *testing.T) {
	const gone = 42
	re := startRoutingExtension(t, func(req ws.Request) ws.Response {
		if req.TabID == gone {
			return ws.Response{Status: "error", Code: ws.ErrCodeTabNotFound, Error: fmt.Sprintf("Tab %d not found", gone)}
		}
		if req.Method == ws.MethodListTabs {
			return ws.Response{Status: "success", Data: []any{
				map[string]any{"id": float64(5), "active": true, "url": "https://active.example", "title": "Active"},
			}}
		}
		return ws.Response{Status: "success", Data: map[string]any{"echo_tab_id": float64(req.TabID)}}
	})
	s := newTestServer()
	re.connect(t, s)
	consumeConnectUnlock(t, re.frames)

	ctxA := leaseSessionCtx(s, "gone-A")
	ctxB := leaseSessionCtx(s, "gone-B")
	s.setLastTab("gone-A", 7)
	lockSessionTab(t, s, ctxA, gone)
	lockSessionTab(t, s, ctxB, 99)

	// A's get_content routes to the locked tab and comes back "gone".
	text := contentAsText(t, s, ctxA, nil)
	expectText(t, "get_content on the dead locked tab", text, "Error [TAB_NOT_FOUND]: Tab 42 not found")
	if got := awaitFrame(t, re.frames, ws.MethodGetContent).TabID; got != gone {
		t.Fatalf("get_content routed to tab %d on the wire, want the locked %d", got, gone)
	}

	// The release happened server-side — for A only, last untouched.
	if got := s.lockedTab("gone-A"); got != 0 {
		t.Fatalf("lockedTab(gone-A) = %d after the gone response, want 0 (lock released)", got)
	}
	if got := s.lastTab("gone-A"); got != 7 {
		t.Fatalf("lastTab(gone-A) = %d after the release, want 7 (last must be untouched)", got)
	}
	if got := s.lockedTab("gone-B"); got != 99 {
		t.Fatalf("lockedTab(gone-B) = %d, want 99 (another session's lock is untouched)", got)
	}

	// A's NEXT tab_id-less get_content resolves a live tab — the session's
	// own last (7), not the dead 42.
	contentAsText(t, s, ctxA, nil)
	if got := awaitFrame(t, re.frames, ws.MethodGetContent).TabID; got != 7 {
		t.Fatalf("post-release get_content routed to tab %d on the wire, want the session's last 7", got)
	}
	// B still routes to its own locked tab.
	contentAsText(t, s, ctxB, nil)
	if got := awaitFrame(t, re.frames, ws.MethodGetContent).TabID; got != 99 {
		t.Fatalf("B's get_content routed to tab %d on the wire, want its locked 99", got)
	}
}

// TestLockReleaseFallsBackToActiveTabAndSparesUnlockedSessions covers the
// other two quadrants: a released session without a last falls through to
// the active tab from list_tabs, and an unlocked session that receives the
// same verdict on an explicit tab_id changes no state at all.
func TestLockReleaseFallsBackToActiveTabAndSparesUnlockedSessions(t *testing.T) {
	re := startRoutingExtension(t, func(req ws.Request) ws.Response {
		switch req.TabID {
		case 42, 77:
			return ws.Response{Status: "error", Code: ws.ErrCodeTabNotFound, Error: "gone"}
		}
		if req.Method == ws.MethodListTabs {
			return ws.Response{Status: "success", Data: []any{
				map[string]any{"id": float64(5), "active": true, "url": "u", "title": "t"},
			}}
		}
		return ws.Response{Status: "success", Data: map[string]any{"echo_tab_id": float64(req.TabID)}}
	})
	s := newTestServer()
	re.connect(t, s)
	consumeConnectUnlock(t, re.frames)

	// D: the locked tab dies, D has no last → the next call falls through
	// to the active tab (5) reported by list_tabs.
	ctxD := leaseSessionCtx(s, "gone-D")
	lockSessionTab(t, s, ctxD, 42)
	contentAsText(t, s, ctxD, nil) // routed 42 → TAB_NOT_FOUND → released
	if got := awaitFrame(t, re.frames, ws.MethodGetContent).TabID; got != 42 {
		t.Fatalf("first get_content routed to tab %d, want the locked 42", got)
	}
	if got := s.lockedTab("gone-D"); got != 0 {
		t.Fatalf("lockedTab(gone-D) = %d after the gone response, want 0", got)
	}
	if got := s.lastTab("gone-D"); got != 0 {
		t.Fatalf("lastTab(gone-D) = %d, want 0 (D never had one)", got)
	}
	contentAsText(t, s, ctxD, nil)
	if got := awaitFrame(t, re.frames, ws.MethodGetContent).TabID; got != 5 {
		t.Fatalf("fallback get_content routed to tab %d on the wire, want the active tab 5", got)
	}

	// C: an unlocked session whose explicit tab_id hits the same verdict —
	// nothing to release, nothing written, error returned as-is.
	ctxC := leaseSessionCtx(s, "gone-C")
	text := contentAsText(t, s, ctxC, map[string]any{"tab_id": float64(77)})
	expectText(t, "get_content on a gone explicit tab", text, "Error [TAB_NOT_FOUND]: gone")
	if got := awaitFrame(t, re.frames, ws.MethodGetContent).TabID; got != 77 {
		t.Fatalf("explicit tab_id 77 routed to tab %d on the wire", got)
	}
	if got := s.lockedTab("gone-C"); got != 0 {
		t.Errorf("lockedTab(gone-C) = %d, want 0 (C was never locked)", got)
	}
	if got := s.lastTab("gone-C"); got != 0 {
		t.Errorf("lastTab(gone-C) = %d, want 0 (an error response must not write state)", got)
	}
}

// TestLockReleaseVerdictTable pins which response codes release a session's
// lock and which do not, each on its own locked session. Released: the
// protocol-level "no such tab" codes (TAB_NOT_FOUND / NO_TAB) and the codes
// Chrome's missing-tab rejection actually surfaces as (UNKNOWN, and
// JS_EXECUTION_ERROR via execute_js's wrapper) when the message says
// "no tab with id". Not released: ordinary script failures, unknown errors
// without that message, and TAB_LOCKED / TAB_NOT_VISIBLE — those tabs exist.
func TestLockReleaseVerdictTable(t *testing.T) {
	cases := []struct {
		name         string
		code         string
		errMsg       string
		wantReleased bool
	}{
		{"TAB_NOT_FOUND releases", ws.ErrCodeTabNotFound, "Tab 42 not found", true},
		{"NO_TAB releases", extCodeNoTab, "no tab", true},
		{"UNKNOWN with Chrome's missing-tab message releases", extCodeUnknown, "No tab with id: 42.", true},
		{"JS_EXECUTION_ERROR with Chrome's missing-tab message releases", ws.ErrCodeJSExecutionError, "No tab with id: 42.", true},
		{"UNKNOWN without the message does not release", extCodeUnknown, "Something else broke", false},
		{"JS_EXECUTION_ERROR without the message does not release", ws.ErrCodeJSExecutionError, "eval failed: page CSP", false},
		{"TAB_LOCKED is not tab-gone", "TAB_LOCKED", "Tab lock active (tab 42)", false},
		{"TAB_NOT_VISIBLE is not tab-gone", "TAB_NOT_VISIBLE", "not the visible tab", false},
		{"ELEMENT_NOT_FOUND is not tab-gone", ws.ErrCodeElementNotFound, "no match", false},
		{"TIMEOUT is not tab-gone", ws.ErrCodeTimeout, "timed out", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			re := startRoutingExtension(t, func(req ws.Request) ws.Response {
				if req.TabID == 42 {
					return ws.Response{Status: "error", Code: tc.code, Error: tc.errMsg}
				}
				return ws.Response{Status: "success", Data: map[string]any{"echo_tab_id": float64(req.TabID)}}
			})
			s := newTestServer()
			re.connect(t, s)
			consumeConnectUnlock(t, re.frames)

			ctx := leaseSessionCtx(s, "verdict")
			lockSessionTab(t, s, ctx, 42)
			contentAsText(t, s, ctx, nil) // routed 42 → the scripted verdict
			awaitFrame(t, re.frames, ws.MethodGetContent)

			want := 42
			if tc.wantReleased {
				want = 0
			}
			if got := s.lockedTab("verdict"); got != want {
				t.Fatalf("lockedTab(verdict) = %d after code %s, want %d", got, tc.code, want)
			}
		})
	}
}

// TestLockTabWithoutTabIDResolvesActiveTabServerSide pins the new tab_id-less
// lock_tab: the active tab comes from list_tabs on the server side — one
// list_tabs frame, no lock_tab frame — with the extension's own error texts
// on the failure paths.
func TestLockTabWithoutTabIDResolvesActiveTabServerSide(t *testing.T) {
	t.Run("locks the active entry from list_tabs", func(t *testing.T) {
		re := startRoutingExtension(t, func(req ws.Request) ws.Response {
			if req.Method == ws.MethodListTabs {
				return ws.Response{Status: "success", Data: []any{
					map[string]any{"id": float64(1001), "active": false, "url": "https://bg.example", "title": "BG"},
					map[string]any{"id": float64(2002), "active": true, "url": "https://vis.example", "title": "Visible"},
				}}
			}
			return ws.Response{Status: "success", Data: map[string]any{"echo_tab_id": float64(req.TabID)}}
		})
		s := newTestServer()
		re.connect(t, s)
		consumeConnectUnlock(t, re.frames)

		ctx := leaseSessionCtx(s, "lock-active")
		res, err := s.handleLockTab(ctx, mcplib.CallToolRequest{
			Params: mcplib.CallToolParams{Name: "lock_tab"},
		})
		if err != nil {
			t.Fatalf("lock_tab without tab_id returned an error: %v", err)
		}
		expectText(t, "lock_tab without tab_id", toolText(t, res),
			"Tab locked: 2002 (Visible — https://vis.example). All operations are now confined to this tab. new_tab is disabled; navigate loads URLs inside it.")
		if got := s.lockedTab("lock-active"); got != 2002 {
			t.Fatalf("lockedTab(lock-active) = %d, want the active tab 2002", got)
		}

		frames := drainAll(t, re.frames, 300*time.Millisecond)
		listTabs, lockCmds := 0, 0
		for _, fr := range frames {
			switch fr.Method {
			case ws.MethodListTabs:
				listTabs++
			case ws.MethodLockTab, ws.MethodUnlockTab:
				lockCmds++
			}
		}
		if listTabs != 1 || lockCmds != 0 {
			t.Fatalf("tab_id-less lock_tab wire traffic: %d list_tabs, %d lock-class frames, want exactly 1 list_tabs and 0", listTabs, lockCmds)
		}
	})

	t.Run("extension not connected", func(t *testing.T) {
		s := newTestServer() // never connected
		ctx := leaseSessionCtx(s, "lock-noext")
		res, err := s.handleLockTab(ctx, mcplib.CallToolRequest{
			Params: mcplib.CallToolParams{Name: "lock_tab"},
		})
		if err != nil {
			t.Fatalf("lock_tab without tab_id returned an error: %v", err)
		}
		expectText(t, "lock_tab without an extension", toolText(t, res),
			"Error: NO_EXTENSION_CONNECTED: Chrome Extension is not connected")
		if got := s.lockedTab("lock-noext"); got != 0 {
			t.Fatalf("lockedTab = %d after the failed resolve, want 0", got)
		}
	})

	t.Run("no active tab in the list", func(t *testing.T) {
		re := startRoutingExtension(t, func(req ws.Request) ws.Response {
			if req.Method == ws.MethodListTabs {
				return ws.Response{Status: "success", Data: []any{
					map[string]any{"id": float64(1), "active": false, "url": "u", "title": "t"},
				}}
			}
			return ws.Response{Status: "success", Data: map[string]any{}}
		})
		s := newTestServer()
		re.connect(t, s)
		consumeConnectUnlock(t, re.frames)

		ctx := leaseSessionCtx(s, "lock-inactive")
		res, err := s.handleLockTab(ctx, mcplib.CallToolRequest{
			Params: mcplib.CallToolParams{Name: "lock_tab"},
		})
		if err != nil {
			t.Fatalf("lock_tab without tab_id returned an error: %v", err)
		}
		// The text the extension's own lock_tab used to answer with
		// (background.js: "No active tab found to lock").
		expectText(t, "lock_tab with no active tab", toolText(t, res),
			"Error [NO_TAB]: No active tab found to lock")
		if got := s.lockedTab("lock-inactive"); got != 0 {
			t.Fatalf("lockedTab = %d after the failed resolve, want 0", got)
		}
	})

	t.Run("list_tabs error status maps to the same text", func(t *testing.T) {
		re := startRoutingExtension(t, func(req ws.Request) ws.Response {
			if req.Method == ws.MethodListTabs {
				return ws.Response{Status: "error", Code: "EXT_FAIL", Error: "boom"}
			}
			return ws.Response{Status: "success", Data: map[string]any{}}
		})
		s := newTestServer()
		re.connect(t, s)
		consumeConnectUnlock(t, re.frames)

		ctx := leaseSessionCtx(s, "lock-fail")
		res, err := s.handleLockTab(ctx, mcplib.CallToolRequest{
			Params: mcplib.CallToolParams{Name: "lock_tab"},
		})
		if err != nil {
			t.Fatalf("lock_tab without tab_id returned an error: %v", err)
		}
		expectText(t, "lock_tab with a failing list_tabs", toolText(t, res),
			"Error [NO_TAB]: No active tab found to lock")
		if got := s.lockedTab("lock-fail"); got != 0 {
			t.Fatalf("lockedTab = %d after the failed resolve, want 0", got)
		}
	})
}

// legacyLockExtension holds an extension-side lock exactly like a pre-P2-3
// server leaves behind, and routes commands like resolveLockedTab
// (extension/background.js:304-318): everything is pinned to the lock, an
// explicit tab_id pointing elsewhere is overridden, and new_tab is rejected
// with TAB_LOCKED. unlock_tab clears it.
type legacyLockExtension struct {
	srv    *httptest.Server
	frames chan ws.Request

	mu     sync.Mutex
	locked float64
	seen   []ws.Request
}

func startLegacyLockExtension(t *testing.T) *legacyLockExtension {
	t.Helper()
	readCtx, cancelRead := context.WithCancel(context.Background())
	le := &legacyLockExtension{frames: make(chan ws.Request, 64), locked: 5000}
	le.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := wslib.Accept(w, r, &wslib.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer conn.Close(wslib.StatusNormalClosure, "")
		for {
			_, data, err := conn.Read(readCtx)
			if err != nil {
				return
			}
			var req ws.Request
			if err := json.Unmarshal(data, &req); err != nil {
				continue
			}
			select {
			case le.frames <- req:
			default:
			}
			le.mu.Lock()
			le.seen = append(le.seen, req)
			answer := le.respondLocked(req)
			le.mu.Unlock()
			answer.ID = req.ID
			out, _ := json.Marshal(answer)
			writeCtx, cancelWrite := context.WithTimeout(readCtx, 5*time.Second)
			_ = conn.Write(writeCtx, wslib.MessageText, out)
			cancelWrite()
		}
	}))
	t.Cleanup(le.srv.Close)
	t.Cleanup(cancelRead)
	return le
}

// respondLocked runs under le.mu.
func (le *legacyLockExtension) respondLocked(req ws.Request) ws.Response {
	switch req.Method {
	case ws.MethodUnlockTab:
		le.locked = 0
		return ws.Response{Status: "success", Data: map[string]any{"locked": false}}
	case ws.MethodLockTab:
		// The server must not send this anymore; recorded via le.seen.
		le.locked = float64(req.TabID)
		return ws.Response{Status: "success", Data: map[string]any{"locked": true}}
	case ws.MethodNewTab:
		if le.locked != 0 {
			return ws.Response{Status: "error", Code: "TAB_LOCKED",
				Error: fmt.Sprintf("Tab lock active (tab %.0f).", le.locked)}
		}
		return ws.Response{Status: "success", Data: map[string]any{"tab_id": float64(6001)}}
	default:
		// Content / background commands: the extension lock wins over the
		// requested tab (override, not rejection) — background.js:314-317.
		if le.locked != 0 {
			return ws.Response{Status: "success", Data: map[string]any{"echo_tab_id": le.locked}}
		}
		return ws.Response{Status: "success", Data: map[string]any{"echo_tab_id": float64(req.TabID)}}
	}
}

func (le *legacyLockExtension) countSeen() (unlocks, lockCmds int, locked float64) {
	le.mu.Lock()
	defer le.mu.Unlock()
	for _, r := range le.seen {
		switch r.Method {
		case ws.MethodUnlockTab:
			unlocks++
		case ws.MethodLockTab:
			lockCmds++
		}
	}
	return unlocks, lockCmds, le.locked
}

// connect dials the legacy-lock extension and registers it with s's hub.
func (le *legacyLockExtension) connect(t *testing.T, s *Server) {
	t.Helper()
	conn, _, err := wslib.Dial(context.Background(), "ws"+strings.TrimPrefix(le.srv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial the legacy-lock extension: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(wslib.StatusNormalClosure, "") })
	ws.NewClient(context.Background(), conn, s.hub)

	deadline := time.Now().Add(5 * time.Second)
	for !s.IsExtensionConnected() {
		if time.Now().After(deadline) {
			t.Fatal("the hub never registered the legacy-lock extension")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestConnectHookClearsLegacyExtensionLock pins the one remaining lock-class
// sender: on every extension connect the hook fires exactly once, its
// unlock_tab lands FIRST on the wire, and the stub's legacy lock — which
// would otherwise reroute every command to tab 5000 and reject new_tab — is
// really cleared, so a later command with an explicit tab_id hits that tab
// and new_tab works again. A second connection fires the hook once more.
//
// The hook calls sendCmd → hub.SendCommand, which takes hub.mu.RLock: if
// RegisterClient ever invoked the hook while still holding hub.mu, this test
// would hang on the first unlock_tab — the 5s await below is the deadlock
// detector, and -race proves the hook read/write has no data race.
func TestConnectHookClearsLegacyExtensionLock(t *testing.T) {
	le := startLegacyLockExtension(t)
	s := newTestServer()

	le.connect(t, s)
	consumeConnectUnlock(t, le.frames)
	assertNoMoreUnlocks(t, le.frames)
	if unlocks, lockCmds, locked := le.countSeen(); unlocks != 1 || lockCmds != 0 || locked != 0 {
		t.Fatalf("after the first connect: unlock_tab=%d lock_tab=%d stub lock=%.0f, want 1/0/0", unlocks, lockCmds, locked)
	}

	// With the legacy lock cleared, a command with an explicit tab_id
	// reaches THAT tab on the stub side (before the cleanup it would have
	// been overridden to the lock, 5000).
	ctx := leaseSessionCtx(s, "legacy")
	resp, err := s.sendCmd(ctx, ws.MethodGetContent, nil, 3001)
	if err != nil {
		t.Fatalf("get_content after the cleanup: %v", err)
	}
	if echo, ok := resp.Data.(map[string]any); !ok || echo["echo_tab_id"] != float64(3001) {
		t.Fatalf("get_content(tab_id=3001) hit echo_tab_id %v, want 3001 (the legacy lock must be cleared)", resp.Data)
	}
	if got := awaitFrame(t, le.frames, ws.MethodGetContent).TabID; got != 3001 {
		t.Fatalf("get_content frame carried tab_id %d, want 3001", got)
	}

	// new_tab is no longer rejected with TAB_LOCKED either.
	res, err := s.handleNewTab(ctx, mcplib.CallToolRequest{
		Params: mcplib.CallToolParams{Name: "new_tab", Arguments: map[string]any{"url": "https://new.example"}},
	})
	if err != nil {
		t.Fatalf("new_tab after the cleanup: %v", err)
	}
	if !strings.Contains(toolText(t, res), "New tab:") {
		t.Fatalf("new_tab after the cleanup = %q, want a New tab confirmation", toolText(t, res))
	}

	// A second connection runs the cleanup once again.
	le.connect(t, s)
	consumeConnectUnlock(t, le.frames)
	if unlocks, lockCmds, locked := le.countSeen(); unlocks != 2 || lockCmds != 0 || locked != 0 {
		t.Fatalf("after the second connect: unlock_tab=%d lock_tab=%d stub lock=%.0f, want 2/0/0", unlocks, lockCmds, locked)
	}
}

// TestRegisterClientWithoutHookSendsNothing pins the other half of the hook
// contract: a hub without SetOnRegister behaves exactly as before —
// registration works, commands flow, and no lock-class frame is pushed.
func TestRegisterClientWithoutHookSendsNothing(t *testing.T) {
	ee := startEchoExtension(t) // records every frame; answers everything
	cfg := config.DefaultConfig()
	cfg.Browser.DefaultTimeout = 30000
	hub := ws.NewHub(cfg) // no SetOnRegister

	conn, _, err := wslib.Dial(context.Background(), "ws"+strings.TrimPrefix(ee.srv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial the echo extension: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(wslib.StatusNormalClosure, "") })
	ws.NewClient(context.Background(), conn, hub)

	deadline := time.Now().Add(5 * time.Second)
	for !hub.HasClient() {
		if time.Now().After(deadline) {
			t.Fatal("the hookless hub never registered the client")
		}
		time.Sleep(5 * time.Millisecond)
	}

	resp, err := hub.SendCommand("list_tabs", nil, 0)
	if err != nil {
		t.Fatalf("SendCommand without a hook: %v", err)
	}
	if resp.Status != "success" {
		t.Fatalf("SendCommand without a hook = %q, want success", resp.Status)
	}

	// The only frames the stub saw are the ones this test sent itself; a
	// hookless connect must not push any lock-class command.
	time.Sleep(300 * time.Millisecond)
	for {
		select {
		case req := <-ee.frames:
			if req.Method == ws.MethodUnlockTab || req.Method == ws.MethodLockTab {
				t.Fatalf("hookless RegisterClient sent %q to the extension", req.Method)
			}
		default:
			return
		}
	}
}

// TestConcurrentGoneTabReleasesOnlyItsOwnSessionLock is the -race companion:
// two sessions work concurrently on the same server, one locked to a tab the
// stub reports as gone, one locked to a live tab. The race detector proves
// no data race; the end state proves only the dead tab's session lost its
// lock.
func TestConcurrentGoneTabReleasesOnlyItsOwnSessionLock(t *testing.T) {
	re := startRoutingExtension(t, func(req ws.Request) ws.Response {
		if req.TabID == 42 {
			return ws.Response{Status: "error", Code: ws.ErrCodeTabNotFound, Error: "Tab 42 not found"}
		}
		if req.Method == ws.MethodListTabs {
			return ws.Response{Status: "success", Data: []any{
				map[string]any{"id": float64(5), "active": true},
			}}
		}
		return ws.Response{Status: "success", Data: map[string]any{"echo_tab_id": float64(req.TabID)}}
	})
	s := newTestServer()
	re.connect(t, s)
	consumeConnectUnlock(t, re.frames)

	ctxA := leaseSessionCtx(s, "racegone-A")
	ctxB := leaseSessionCtx(s, "racegone-B")
	lockSessionTab(t, s, ctxA, 42)
	lockSessionTab(t, s, ctxB, 99)

	var (
		wg   sync.WaitGroup
		fail failureRecorder
	)
	wg.Add(2)
	start := make(chan struct{})
	for slot, ctx := range []context.Context{ctxA, ctxB} {
		go func(slot int, ctx context.Context) {
			defer wg.Done()
			defer fail.recoverPanic(slot)
			<-start
			for i := 0; i < 15; i++ {
				res, err := s.handleGetContent(ctx, mcplib.CallToolRequest{
					Params: mcplib.CallToolParams{Name: "get_content"},
				})
				if err != nil {
					fail.add("get_content[%d] iter %d returned error: %v", slot, i, err)
				} else if res == nil {
					fail.add("get_content[%d] iter %d returned nil result", slot, i)
				}
			}
		}(slot, ctx)
	}
	close(start)
	joinGoroutines(t, &wg, "concurrent gone-tab traffic")
	fail.report(t)

	if got := s.lockedTab("racegone-A"); got != 0 {
		t.Errorf("lockedTab(racegone-A) = %d, want 0 (its locked tab is gone)", got)
	}
	if got := s.lockedTab("racegone-B"); got != 99 {
		t.Errorf("lockedTab(racegone-B) = %d, want 99 (its tab lives; only A's lock may be released)", got)
	}
	if got := s.lastTab("racegone-A"); got != 0 {
		t.Errorf("lastTab(racegone-A) = %d, want 0 (the release must not write last)", got)
	}
	if got := s.lastTab("racegone-B"); got != 0 {
		t.Errorf("lastTab(racegone-B) = %d, want 0", got)
	}
}
