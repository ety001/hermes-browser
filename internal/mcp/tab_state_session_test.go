package mcp

// P2-2 (docs/PLAN-INPUT-LEASE.md §11.4, backlog B4): the server's tab state
// is keyed by MCP session. These tests prove the isolation the task asks
// for: one session's lock and last tab are invisible to every other session,
// explicit tab_id (including 0) keeps its priority inside a session,
// session-less callers keep sharing the "" entry exactly as before P2-2, an
// unlock only touches its own session, and the map stays bounded (sessions
// that only read, only use the lease tools, or unlock down to (0,0) leave
// nothing behind).
//
// The second half of the file (TestSessionLockConstrains… onward) closes
// the gaps the P2-2 audit found by mutation: a session's lock must bind
// that session's own navigate / new_tab, a lock_tab without tab_id must
// land in the calling session, the read accessors themselves must not
// create entries, withTabState must run fn under the mutex, and each
// write accessor must keep the other field. The wiring guard for the call
// sites lives in tab_state_callsite_test.go.
//
// Wire-level assertions read the frames the stub extension receives, so a
// regression that resolves the wrong tab is caught even when the handler
// masks it behind a generic success text. Session ctxs reuse leaseSessionCtx
// (lease_tools_contract_test.go) — MCPServer().WithContext over
// server.NewInProcessSession(id, nil), the same construction
// session_test.go uses to prove sessionID(ctx) works; no context keys are
// invented here.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	wslib "github.com/coder/websocket"

	"github.com/ety001/hermes-browser/internal/ws"
	mcplib "github.com/mark3labs/mcp-go/mcp"
)

// tabbedExtension stands in for the Chrome Extension. It answers like
// echoExtension (sendcmd_test.go), except that new_tab responses carry a
// minted tab_id like the real extension does — that is what an unlocked
// navigate / new_tab handler needs to record a session's last tab — and
// lock_tab responses report the tab they locked (the requested one, else
// the visible tab 55), which is what a lock_tab without tab_id needs. All
// other methods get the echo map — unless speakActiveListTabs is set, which
// switches list_tabs to the protocol-conformant active-entry answer (see
// startTabbedExtensionWithActiveTab). frames records every request in
// arrival order; nextID and listTabsCalls are only touched by the single
// read loop, so they need no mutex of their own.
type tabbedExtension struct {
	srv    *httptest.Server
	frames chan ws.Request
	nextID float64
	// speakActiveListTabs, when set, makes list_tabs answer with exactly
	// one active entry, as the real extension reports: tab 55 on the first
	// list_tabs call, tab 77 on every later one (the user moved on). The
	// plain stub's echo answer parses as "no active entry" on purpose —
	// several tests pin the tab-0 fallback that produces — so the variant
	// exists for the tab_id-less lock_tab test (P2-3), whose lock resolves
	// through list_tabs' active entry. The moving id lets that test tell a
	// session pinned by its lock from a free session that follows the
	// active tab on the wire.
	speakActiveListTabs bool
	listTabsCalls       int
}

func startTabbedExtension(t *testing.T) *tabbedExtension {
	t.Helper()
	readCtx, cancelRead := context.WithCancel(context.Background())
	te := &tabbedExtension{frames: make(chan ws.Request, 64), nextID: 1000}
	te.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
			case te.frames <- req:
			default:
			}
			answer := ws.Response{ID: req.ID, Status: "success"}
			if req.Method == "new_tab" {
				te.nextID++
				answer.Data = map[string]any{
					"tab_id": te.nextID,
					"url":    newTabURL(req.Params),
					"title":  fmt.Sprintf("title of %v", newTabURL(req.Params)),
				}
			} else if req.Method == "lock_tab" {
				// The real extension locks the requested tab when the
				// command names one, else the visible tab, and reports
				// the tab it locked.
				locked := float64(55)
				if id, ok := paramNumber(req.Params, "tab_id"); ok && id > 0 {
					locked = id
				}
				answer.Data = map[string]any{
					"tab_id": locked,
					"title":  "Locked",
					"url":    "https://locked.example/",
				}
			} else if req.Method == "list_tabs" && te.speakActiveListTabs {
				// Exactly one active entry, as the real extension reports;
				// the id moves 55 → 77 after the first call (see
				// speakActiveListTabs above).
				te.listTabsCalls++
				id, title, url := float64(55), "Locked", "https://locked.example/"
				if te.listTabsCalls > 1 {
					id, title, url = float64(77), "Moved on", "https://moved.example/"
				}
				answer.Data = []any{map[string]any{
					"id": id, "active": true, "title": title, "url": url,
				}}
			} else {
				answer.Data = map[string]any{
					"echo_method": req.Method,
					"echo_tab_id": float64(req.TabID),
					"echo_params": req.Params,
				}
			}
			out, _ := json.Marshal(answer)
			writeCtx, cancelWrite := context.WithTimeout(readCtx, 5*time.Second)
			_ = conn.Write(writeCtx, wslib.MessageText, out)
			cancelWrite()
		}
	}))
	// Same cleanup ordering as fakeExtension / echoExtension: the client
	// side goes first, then the read loop is canceled, then the server may
	// shut down.
	t.Cleanup(te.srv.Close)
	t.Cleanup(cancelRead)
	return te
}

// startTabbedExtensionWithActiveTab is startTabbedExtension whose list_tabs
// answers the protocol-conformant active entry (55, then 77 — see
// speakActiveListTabs). The tab_id-less lock_tab (P2-3) resolves the visible
// tab through list_tabs' active entry, so a test of that path needs the stub
// to speak it; the plain stub answers list_tabs unparseably on purpose and
// other tests pin the tab-0 fallback that produces. Set before the first
// connection, so the handler reads it from the first request on.
func startTabbedExtensionWithActiveTab(t *testing.T) *tabbedExtension {
	t.Helper()
	te := startTabbedExtension(t)
	te.speakActiveListTabs = true
	return te
}

// newTabURL reads the url param out of a new_tab request's params (typed
// any on the wire protocol).
func newTabURL(params any) any {
	if m, ok := params.(map[string]any); ok {
		return m["url"]
	}
	return nil
}

// paramNumber reads a numeric field out of a request's params (typed any
// on the wire protocol); ok is false when it is absent or not a number.
func paramNumber(params any, key string) (float64, bool) {
	m, ok := params.(map[string]any)
	if !ok {
		return 0, false
	}
	f, ok := m[key].(float64)
	return f, ok
}

// drainFrames empties the stub's frame channel. The stub records a request
// BEFORE answering it, so once a handler has returned, every frame that
// call produced is already queued: draining right after a call yields
// exactly that call's frames, in arrival order.
func drainFrames(te *tabbedExtension) []ws.Request {
	var out []ws.Request
	for {
		select {
		case req := <-te.frames:
			out = append(out, req)
		default:
			return out
		}
	}
}

// wireSummary renders frames as "method tab=N", space separated, in
// arrival order — what an assertion compares against.
func wireSummary(reqs []ws.Request) string {
	parts := make([]string, 0, len(reqs))
	for _, r := range reqs {
		parts = append(parts, fmt.Sprintf("%s tab=%d", r.Method, r.TabID))
	}
	return strings.Join(parts, " ")
}

// connect dials the tabbed extension and registers the connection with s's
// hub (same shape as the other stubs' connect methods).
func (te *tabbedExtension) connect(t *testing.T, s *Server) {
	t.Helper()
	conn, _, err := wslib.Dial(context.Background(), "ws"+te.srv.URL[len("http"):], nil)
	if err != nil {
		t.Fatalf("dial the tabbed extension: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(wslib.StatusNormalClosure, "") })
	ws.NewClient(context.Background(), conn, s.hub)

	deadline := time.Now().Add(5 * time.Second)
	for !s.IsExtensionConnected() {
		if time.Now().After(deadline) {
			t.Fatal("the hub never registered the tabbed extension")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// awaitConnectUnlock consumes the unlock_tab frame the P2-3 connection hook
// (server.go NewServer) sends exactly once per extension connect
// (lock_server_side_test.go pins it), so the exact wireSummary assertions
// below measure only what the handlers themselves put on the wire. Same
// pattern as fakeExtension/echoExtension.awaitConnectUnlock.
func (te *tabbedExtension) awaitConnectUnlock(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		select {
		case req := <-te.frames:
			if req.Method == "unlock_tab" {
				return
			}
		default:
			if time.Now().After(deadline) {
				t.Fatal("the connect hook's unlock_tab frame never arrived")
			}
			time.Sleep(2 * time.Millisecond)
		}
	}
}

// wireTabIDs reads frames until it has collected n requests of the given
// method (skipping other methods, e.g. the connect hook's unlock_tab) and
// returns their tab_ids in arrival order.
func wireTabIDs(t *testing.T, frames <-chan ws.Request, method string, n int) []int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	ids := make([]int, 0, n)
	for len(ids) < n {
		select {
		case req := <-frames:
			if req.Method == method {
				ids = append(ids, req.TabID)
			}
		default:
			if time.Now().After(deadline) {
				t.Fatalf("only %d/%d %q frames arrived on the wire", len(ids), n, method)
			}
			time.Sleep(2 * time.Millisecond)
		}
	}
	return ids
}

// sameTabIDSet compares two tab-id multisets, so the two concurrent frames
// of a race-free run match regardless of arrival order.
func sameTabIDSet(t *testing.T, what string, got, want []int) {
	t.Helper()
	a := append([]int(nil), got...)
	b := append([]int(nil), want...)
	sort.Ints(a)
	sort.Ints(b)
	if !reflect.DeepEqual(a, b) {
		t.Errorf("%s: tab ids on the wire = %v, want (as a set) %v", what, got, want)
	}
}

// navigateAsText / newTabAsText / contentAsText / unlockAsText run one
// handler call and return its text (toolText fails the test on nil results).
func navigateAsText(t *testing.T, s *Server, ctx context.Context, url string) string {
	t.Helper()
	res, err := s.handleNavigate(ctx, mcplib.CallToolRequest{
		Params: mcplib.CallToolParams{
			Name:      "navigate",
			Arguments: map[string]any{"url": url},
		},
	})
	if err != nil {
		t.Fatalf("navigate(%s) unexpected error: %v", url, err)
	}
	return toolText(t, res)
}

func newTabAsText(t *testing.T, s *Server, ctx context.Context, url string) string {
	t.Helper()
	args := map[string]any{}
	if url != "" {
		args["url"] = url
	}
	res, err := s.handleNewTab(ctx, mcplib.CallToolRequest{
		Params: mcplib.CallToolParams{Name: "new_tab", Arguments: args},
	})
	if err != nil {
		t.Fatalf("new_tab unexpected error: %v", err)
	}
	return toolText(t, res)
}

func contentAsText(t *testing.T, s *Server, ctx context.Context, args map[string]any) string {
	t.Helper()
	res, err := s.handleGetContent(ctx, mcplib.CallToolRequest{
		Params: mcplib.CallToolParams{Name: "get_content", Arguments: args},
	})
	if err != nil {
		t.Fatalf("get_content unexpected error: %v", err)
	}
	return toolText(t, res)
}

func unlockAsText(t *testing.T, s *Server, ctx context.Context) string {
	t.Helper()
	res, err := s.handleUnlockTab(ctx, mcplib.CallToolRequest{
		Params: mcplib.CallToolParams{Name: "unlock_tab"},
	})
	if err != nil {
		t.Fatalf("unlock_tab unexpected error: %v", err)
	}
	return toolText(t, res)
}

// lockSessionTab locks tabID in ctx's session and asserts the confirmation
// text, so a silent lock failure cannot hollow out the tests below.
func lockSessionTab(t *testing.T, s *Server, ctx context.Context, tabID int) {
	t.Helper()
	res, err := s.handleLockTab(ctx, mcplib.CallToolRequest{
		Params: mcplib.CallToolParams{
			Name:      "lock_tab",
			Arguments: map[string]any{"tab_id": float64(tabID)},
		},
	})
	if err != nil {
		t.Fatalf("lock_tab(%d) unexpected error: %v", tabID, err)
	}
	want := fmt.Sprintf("Tab locked: %d. All operations are now confined to this tab. new_tab is disabled; navigate loads URLs inside it.", tabID)
	if got := toolText(t, res); got != want {
		t.Fatalf("lock_tab text = %q, want %q", got, want)
	}
}

// mintedTabID extracts the "new tab N" id a navigate result reports; the
// tabbed extension mints ids from 1001, so every call below can pin the
// exact id its session remembered.
var mintedTabIDRe = regexp.MustCompile(`\(new tab (\d+)\)`)

func mintedTabID(t *testing.T, text string) int {
	t.Helper()
	m := mintedTabIDRe.FindStringSubmatch(text)
	if m == nil {
		t.Fatalf("navigate text %q does not report a new tab id", text)
	}
	id, err := strconv.Atoi(m[1])
	if err != nil {
		t.Fatalf("parsing tab id from %q: %v", text, err)
	}
	return id
}

// TestSessionLocksAreIndependentOnTheWire is the core B4 proof: two
// sessions lock different tabs, then concurrently call get_content without a
// tab_id. Each wire frame must carry its own session's locked tab — under
// the pre-P2-2 global fields both calls would resolve the same (last-writer)
// lock and the multiset would collapse to one id.
func TestSessionLocksAreIndependentOnTheWire(t *testing.T) {
	te := startEchoExtension(t)
	s := newTestServer()
	te.connect(t, s)
	ctxA, ctxB := leaseSessionCtx(s, "lock-A"), leaseSessionCtx(s, "lock-B")

	const tabA, tabB = 11, 22
	lockSessionTab(t, s, ctxA, tabA)
	lockSessionTab(t, s, ctxB, tabB)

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
			res, err := s.handleGetContent(ctx, mcplib.CallToolRequest{
				Params: mcplib.CallToolParams{Name: "get_content"},
			})
			if err != nil {
				fail.add("get_content[%d] returned error: %v", slot, err)
			} else if res == nil {
				fail.add("get_content[%d] returned nil result", slot)
			}
		}(slot, ctx)
	}
	close(start)
	joinGoroutines(t, &wg, "concurrent get_content")
	fail.report(t)

	sameTabIDSet(t, "concurrent get_content", wireTabIDs(t, te.frames, "get_content", 2), []int{tabA, tabB})
}

// TestUnlockedNavigateAndNewTabAreSessionScoped pins the last-tab half of
// the isolation: session A's unlocked navigate / new_tab traffic must not
// move session B's last tab, and B's next tab_id-less get_content still
// targets the tab B itself opened.
func TestUnlockedNavigateAndNewTabAreSessionScoped(t *testing.T) {
	te := startTabbedExtension(t)
	s := newTestServer()
	te.connect(t, s)
	ctxA, ctxB := leaseSessionCtx(s, "nav-A"), leaseSessionCtx(s, "nav-B")

	// B opens a tab first: its session last becomes the minted id.
	bLast := mintedTabID(t, navigateAsText(t, s, ctxB, "https://b.example/1"))
	if got := s.lastTab("nav-B"); got != bLast {
		t.Fatalf("lastTab(nav-B) = %d, want its own minted %d", got, bLast)
	}
	if got := s.lastTab("nav-A"); got != 0 {
		t.Fatalf("lastTab(nav-A) = %d before A did anything, want 0", got)
	}

	// A navigates and opens a new_tab. None of that may touch B.
	mintedTabID(t, navigateAsText(t, s, ctxA, "https://a.example/1"))
	newTabAsText(t, s, ctxA, "https://a.example/2")
	if got := s.lastTab("nav-B"); got != bLast {
		t.Fatalf("A's traffic moved B's last: lastTab(nav-B) = %d, want %d", got, bLast)
	}
	if got := s.lastTab("nav-A"); got == 0 || got == bLast {
		t.Fatalf("lastTab(nav-A) = %d, want a non-zero id of A's own (≠ B's %d)", got, bLast)
	}

	// On the wire: B's next get_content goes to B's own tab, not to A's.
	contentAsText(t, s, ctxB, nil)
	if got := wireTabIDs(t, te.frames, "get_content", 1); len(got) == 1 && got[0] != bLast {
		t.Fatalf("B's get_content hit tab %d on the wire, want its own %d", got[0], bLast)
	}
}

// TestExplicitTabIDBeatsSessionLast keeps the priority chain's arg rules
// intact inside a session: an explicit tab_id wins over the session's own
// last tab, and tab_id=0 is an answer that must be forwarded as-is — not
// replaced by the last tab or by the active-tab query.
func TestExplicitTabIDBeatsSessionLast(t *testing.T) {
	te := startTabbedExtension(t)
	s := newTestServer()
	te.connect(t, s)
	ctxB := leaseSessionCtx(s, "explicit-B")

	bLast := mintedTabID(t, navigateAsText(t, s, ctxB, "https://b.example/1"))
	if bLast == 77 {
		t.Fatalf("stub minted %d; the explicit id below must differ from it", bLast)
	}

	contentAsText(t, s, ctxB, map[string]any{"tab_id": float64(77)})
	contentAsText(t, s, ctxB, map[string]any{"tab_id": float64(0)})
	got := wireTabIDs(t, te.frames, "get_content", 2)
	if len(got) == 2 {
		if got[0] != 77 {
			t.Errorf("explicit tab_id 77 hit tab %d on the wire, want 77 (not the session last %d)", got[0], bLast)
		}
		if got[1] != 0 {
			t.Errorf("explicit tab_id 0 hit tab %d on the wire, want 0 forwarded as-is (not replaced by the session last %d)", got[1], bLast)
		}
	}
}

// TestSessionlessCallersShareOneTabState pins the "" key: every caller
// without a session identity shares one entry, so the fallback behavior is
// byte-identical to the pre-P2-2 process-level fields — a session-less
// navigate's last tab is visible to another session-less caller, a
// session-less lock confines all of them, and a session'd caller is
// untouched by any of it.
func TestSessionlessCallersShareOneTabState(t *testing.T) {
	te := startTabbedExtension(t)
	s := newTestServer()
	te.connect(t, s)

	sharedLast := mintedTabID(t, navigateAsText(t, s, context.Background(), "https://shared.example/1"))
	if got := s.lastTab(""); got != sharedLast {
		t.Fatalf(`lastTab("") = %d, want the session-less minted %d`, got, sharedLast)
	}

	contentAsText(t, s, context.Background(), nil)
	contentAsText(t, s, nil, nil) // nil ctx is session-less too (session.go)

	// A session-less lock confines every session-less caller — still the
	// shared entry, not a per-caller one.
	lockSessionTab(t, s, nil, 33)
	contentAsText(t, s, context.Background(), nil)

	// A caller WITH a session resolves independently: no lock, no last of
	// its own, so it falls through to the active-tab query — which the stub
	// answers unparseably, i.e. tab 0 — and never inherits the shared
	// entry's lock or last.
	ctxZ := leaseSessionCtx(s, "z")
	contentAsText(t, s, ctxZ, nil)

	if got := wireTabIDs(t, te.frames, "get_content", 4); len(got) == 4 {
		want := []int{sharedLast, sharedLast, 33, 0}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("session-less get_content tab ids = %v, want %v (shared last, shared last, shared lock, independent fallback)", got, want)
		}
	}
	if got := s.lockedTab("z"); got != 0 {
		t.Errorf("lockedTab(z) = %d, want 0: the session-less lock must not leak into a session", got)
	}
}

// TestUnlockTabOnlyAffectsItsOwnSession: A's unlock_tab releases A's lock
// (and reports it), leaves B's lock standing, and A's subsequent tab-id-less
// get_content falls through to the active-tab fallback while B's still hits
// B's locked tab.
func TestUnlockTabOnlyAffectsItsOwnSession(t *testing.T) {
	te := startTabbedExtension(t)
	s := newTestServer()
	te.connect(t, s)
	ctxA, ctxB := leaseSessionCtx(s, "unlock-A"), leaseSessionCtx(s, "unlock-B")

	lockSessionTab(t, s, ctxA, 44)
	lockSessionTab(t, s, ctxB, 55)

	if got := unlockAsText(t, s, ctxA); got != "Tab unlocked (was 44). navigate opens new tabs again." {
		t.Fatalf("A's unlock_tab text = %q", got)
	}
	if got := s.lockedTab("unlock-A"); got != 0 {
		t.Fatalf("lockedTab(unlock-A) = %d after its unlock, want 0", got)
	}
	if got := s.lockedTab("unlock-B"); got != 55 {
		t.Fatalf("A's unlock cleared B's lock: lockedTab(unlock-B) = %d, want 55", got)
	}

	contentAsText(t, s, ctxB, nil)
	contentAsText(t, s, ctxA, nil)
	if got := wireTabIDs(t, te.frames, "get_content", 2); len(got) == 2 {
		want := []int{55, 0} // B still locked; A falls through to the fallback
		if !reflect.DeepEqual(got, want) {
			t.Errorf("post-unlock get_content tab ids = %v, want %v", got, want)
		}
	}

	if got := unlockAsText(t, s, ctxA); got != "No tab lock was active." {
		t.Errorf("second unlock_tab text = %q, want the no-op confirmation", got)
	}
}

// TestTabStateMapStaysBounded pins the map's boundedness rule: an entry is
// deleted the moment both of its values are 0, and pure readers never create
// one. Sessions that only do read-only work or only lease tools leave
// nothing behind, and unlock_tab deletes a lock-only entry while keeping a
// session that still remembers a last tab.
func TestTabStateMapStaysBounded(t *testing.T) {
	te := startTabbedExtension(t)
	s := newTestServer()
	te.connect(t, s)

	// Many distinct sessions do read-only work only: every get_content
	// resolves through the active-tab fallback (no lock, no last) and the
	// read-only withTabState must not materialize an entry for any of them.
	const readers = 50
	for i := 0; i < readers; i++ {
		ctx := leaseSessionCtx(s, fmt.Sprintf("reader-%d", i))
		contentAsText(t, s, ctx, nil)
	}
	if got := len(s.tabStates); got != 0 {
		t.Fatalf("after %d read-only sessions the tab-state map holds %d entries, want 0", readers, got)
	}

	// Lease-tool-only sessions likewise leave nothing (the lease handlers
	// never touch tab state).
	for i := 0; i < 5; i++ {
		ctx := leaseSessionCtx(s, fmt.Sprintf("lessee-%d", i))
		leaseCall(t, s, ctx, "input_lease_acquire", map[string]any{"holder": fmt.Sprintf("h-%d", i)})
		leaseCall(t, s, ctx, "input_lease_release", nil)
	}
	if got := len(s.tabStates); got != 0 {
		t.Fatalf("after lease-only sessions the tab-state map holds %d entries, want 0", got)
	}

	// A session that navigates, locks, then unlocks keeps its entry (its
	// last tab is still meaningful) but loses the lock...
	ctxX := leaseSessionCtx(s, "bound-x")
	xLast := mintedTabID(t, navigateAsText(t, s, ctxX, "https://x.example/1"))
	lockSessionTab(t, s, ctxX, 66)
	if got := len(s.tabStates); got != 1 {
		t.Fatalf("a locked session must occupy exactly one entry, got %d", got)
	}
	if got := unlockAsText(t, s, ctxX); got != "Tab unlocked (was 66). navigate opens new tabs again." {
		t.Fatalf("unlock_tab text = %q", got)
	}
	if got := len(s.tabStates); got != 1 {
		t.Fatalf("unlock_tab must keep a session that still has a last tab: %d entries, want 1", got)
	}
	if got := s.lockedTab("bound-x"); got != 0 {
		t.Errorf("lockedTab(bound-x) = %d after unlock, want 0", got)
	}
	if got := s.lastTab("bound-x"); got != xLast {
		t.Errorf("lastTab(bound-x) = %d after unlock, want %d (unlock must not touch lastTab)", got, xLast)
	}

	// ...while a lock-only session's unlock deletes its entry entirely —
	// this is the "unlock_tab and no last" case the boundedness rule names.
	ctxY := leaseSessionCtx(s, "bound-y")
	lockSessionTab(t, s, ctxY, 77)
	if got := len(s.tabStates); got != 2 {
		t.Fatalf("the second locked session must add one entry: %d entries, want 2", got)
	}
	if got := unlockAsText(t, s, ctxY); got != "Tab unlocked (was 77). navigate opens new tabs again." {
		t.Fatalf("unlock_tab text = %q", got)
	}
	if got := len(s.tabStates); got != 1 {
		t.Fatalf("unlock_tab in a session with no last tab must delete its entry: %d entries, want 1", got)
	}
	if got := s.lastTab("bound-y"); got != 0 {
		t.Errorf("lastTab(bound-y) = %d after its entry was deleted, want 0", got)
	}
}

// TestConcurrentSessionTabStateHasNoRace is the -race companion of
// concurrency_test.go for per-session state: two sessions work different
// tabs (lock → get_content → unlock → unlocked navigate, repeatedly) while a
// session-less worker drives the shared "" entry, all on one server. The
// race detector proves no data race; the end state proves each session's
// lock really was released by its own unlock (each worker's final op is an
// unlocked navigate, so no lock may survive).
func TestConcurrentSessionTabStateHasNoRace(t *testing.T) {
	te := startTabbedExtension(t)
	s := newTestServer()
	te.connect(t, s)
	ctxA, ctxB := leaseSessionCtx(s, "race-A"), leaseSessionCtx(s, "race-B")

	var (
		wg   sync.WaitGroup
		fail failureRecorder
	)
	wg.Add(3)
	start := make(chan struct{})

	sessionWorker := func(slot int, ctx context.Context, name string, own float64) {
		defer wg.Done()
		defer fail.recoverPanic(slot)
		<-start
		for iter := 0; iter < 20; iter++ {
			var res *mcplib.CallToolResult
			var err error
			switch iter % 4 {
			case 0: // lock its own tab
				res, err = s.handleLockTab(ctx, mcplib.CallToolRequest{
					Params: mcplib.CallToolParams{
						Name:      "lock_tab",
						Arguments: map[string]any{"tab_id": own},
					},
				})
			case 1: // get_content — confined to its own lock while held
				res, err = s.handleGetContent(ctx, mcplib.CallToolRequest{
					Params: mcplib.CallToolParams{Name: "get_content"},
				})
			case 2: // unlock
				res, err = s.handleUnlockTab(ctx, mcplib.CallToolRequest{
					Params: mcplib.CallToolParams{Name: "unlock_tab"},
				})
			case 3: // unlocked navigate — writes this session's last tab
				res, err = s.handleNavigate(ctx, mcplib.CallToolRequest{
					Params: mcplib.CallToolParams{
						Name:      "navigate",
						Arguments: map[string]any{"url": fmt.Sprintf("https://%s.example/%d", name, iter)},
					},
				})
			}
			if err != nil {
				fail.add("worker %d op %d returned error: %v", slot, iter, err)
			} else if res == nil {
				fail.add("worker %d op %d returned nil result", slot, iter)
			}
		}
	}
	go sessionWorker(0, ctxA, "race-a", 100)
	go sessionWorker(1, ctxB, "race-b", 200)

	go func(slot int) {
		defer wg.Done()
		defer fail.recoverPanic(slot)
		<-start
		for iter := 0; iter < 20; iter++ {
			// Session-less traffic shares the "" entry; it interleaves with
			// the two sessions on the same mutex and map.
			_, _ = s.handleGetContent(context.Background(), mcplib.CallToolRequest{
				Params: mcplib.CallToolParams{Name: "get_content"},
			})
			_, _ = s.handleNavigate(context.Background(), mcplib.CallToolRequest{
				Params: mcplib.CallToolParams{
					Name:      "navigate",
					Arguments: map[string]any{"url": fmt.Sprintf("https://shared.example/%d", iter)},
				},
			})
		}
	}(2)

	close(start)
	joinGoroutines(t, &wg, "session tab-state race phase")
	fail.report(t)

	for _, sess := range []string{"race-A", "race-B", ""} {
		if got := s.lockedTab(sess); got != 0 {
			t.Errorf("lockedTab(%q) = %d after the run, want 0 (every worker ends unlocked)", sess, got)
		}
	}
}

// --------------------------------------------------------------------------
// Gaps the P2-2 audit closed (each test below kills a mutation that
// survived the original seven).
// --------------------------------------------------------------------------

// TestSessionLockConstrainsItsOwnNavigateAndNewTab completes the lock half
// of the isolation: a session's lock must still bind THAT session — its
// navigate loads inside the locked tab, its new_tab is refused — while
// every other session stays free, and none of it may be resolved from or
// written to the shared "" entry.
func TestSessionLockConstrainsItsOwnNavigateAndNewTab(t *testing.T) {
	te := startTabbedExtension(t)
	s := newTestServer()
	te.connect(t, s)
	te.awaitConnectUnlock(t) // consume the connect hook's one unlock_tab
	ctxA, ctxB := leaseSessionCtx(s, "own-A"), leaseSessionCtx(s, "own-B")

	lockSessionTab(t, s, ctxA, 5)
	// The lock itself is server-side only (P2-3): nothing reaches the
	// extension for it. Drain any stragglers so the exact wire summary
	// below starts from an empty channel.
	drainFrames(te)

	// A's navigate loads inside A's locked tab: navigate(tab 5) on the
	// wire, not new_tab — and it does not become a "last tab" of A's.
	if got := navigateAsText(t, s, ctxA, "https://a.example/in-lock"); !strings.Contains(got, "(locked tab 5)") {
		t.Errorf("navigate under A's own lock text = %q, want it to report the locked tab 5", got)
	}
	if got := wireSummary(drainFrames(te)); got != "navigate tab=5" {
		t.Errorf("navigate under A's own lock on the wire = %q, want %q", got, "navigate tab=5")
	}
	if got := s.lastTab("own-A"); got != 0 {
		t.Errorf("lastTab(own-A) = %d after a locked navigate, want 0 (a locked navigate is not a new tab)", got)
	}

	// A's own lock disables A's new_tab — and nothing reaches the
	// extension for it.
	wantRefused := "Error [TAB_LOCKED]: Tab lock is active (tab 5). new_tab is disabled — use navigate to load a URL inside the locked tab, or call unlock_tab first."
	if got := newTabAsText(t, s, ctxA, "https://a.example/refused"); got != wantRefused {
		t.Errorf("new_tab under A's own lock text = %q, want %q", got, wantRefused)
	}
	if got := wireSummary(drainFrames(te)); got != "" {
		t.Errorf("a refused new_tab reached the extension: %q", got)
	}

	// B is free: its navigate opens a tab and remembers it as B's own.
	bLast := mintedTabID(t, navigateAsText(t, s, ctxB, "https://b.example/1"))
	drainFrames(te)
	if got := s.lockedTab("own-A"); got != 5 {
		t.Errorf("lockedTab(own-A) = %d after B's navigate, want 5", got)
	}
	if got := s.lastTab("own-A"); got != 0 {
		t.Errorf("B's navigate moved A's last tab: lastTab(own-A) = %d, want 0", got)
	}

	// A unlocks: new_tab works again and becomes A's own last tab.
	unlockAsText(t, s, ctxA)
	drainFrames(te)
	newTabAsText(t, s, ctxA, "https://a.example/after-unlock")
	drainFrames(te)
	aLast := s.lastTab("own-A")
	if aLast == 0 || aLast == bLast {
		t.Errorf("lastTab(own-A) = %d after A's new_tab, want a non-zero id of A's own (≠ B's %d)", aLast, bLast)
	}
	if got := s.lastTab("own-B"); got != bLast {
		t.Errorf("A's new_tab moved B's last tab: lastTab(own-B) = %d, want %d", got, bLast)
	}
	// Nothing of the above may live in the shared "" entry.
	if got := s.lockedTab(""); got != 0 {
		t.Errorf(`lockedTab("") = %d, want 0: a session's lock must not be stored under ""`, got)
	}
	if got := s.lastTab(""); got != 0 {
		t.Errorf(`lastTab("") = %d, want 0: a session's new tab must not be stored under ""`, got)
	}

	// On the wire each session's next read still hits its own tab.
	contentAsText(t, s, ctxA, nil)
	contentAsText(t, s, ctxB, nil)
	if got := wireTabIDs(t, te.frames, "get_content", 2); !reflect.DeepEqual(got, []int{aLast, bLast}) {
		t.Errorf("get_content tab ids = %v, want %v (each session's own last tab)", got, []int{aLast, bLast})
	}
}

// TestLockTabWithoutTabIDIsSessionScoped: a lock_tab with no tab_id has the
// server resolve the visible tab from list_tabs' active entry (P2-3; the
// extension's own lock_tab command is legacy and is not consulted) and
// records it in the calling session's entry only — the extension is shared,
// the lock it produced is not.
func TestLockTabWithoutTabIDIsSessionScoped(t *testing.T) {
	te := startTabbedExtensionWithActiveTab(t)
	s := newTestServer()
	te.connect(t, s)
	ctxA, ctxB := leaseSessionCtx(s, "vis-A"), leaseSessionCtx(s, "vis-B")

	res, err := s.handleLockTab(ctxA, mcplib.CallToolRequest{
		Params: mcplib.CallToolParams{Name: "lock_tab"},
	})
	if err != nil {
		t.Fatalf("lock_tab without tab_id unexpected error: %v", err)
	}
	// Title and url come from the active entry the server resolved (the
	// stub's first list_tabs answer: tab 55).
	want := "Tab locked: 55 (Locked — https://locked.example/). All operations are now confined to this tab. new_tab is disabled; navigate loads URLs inside it."
	if got := toolText(t, res); got != want {
		t.Errorf("lock_tab without tab_id text = %q, want %q", got, want)
	}
	if got := s.lockedTab("vis-A"); got != 55 {
		t.Errorf(`lockedTab(vis-A) = %d after its lock_tab, want 55`, got)
	}
	if got := s.lockedTab("vis-B"); got != 0 {
		t.Errorf(`lockedTab(vis-B) = %d after A's lock_tab, want 0 (not shared)`, got)
	}
	if got := s.lockedTab(""); got != 0 {
		t.Errorf(`lockedTab("") = %d after a session's lock_tab, want 0 (not stored under "")`, got)
	}

	// On the wire A is confined to its lock while B is free — but under the
	// P2-3 protocol B's tab-id-less get_content falls through to the
	// active-tab query TOO, which this stub answers (the old [55 0] came
	// from a stub whose list_tabs had no active entry at all). The stub
	// moves its active entry 55 → 77 after the lock's list_tabs call, so
	// the free session follows the NEW active tab while the locked session
	// stays pinned to 55 — the observable difference between confined and
	// free. A lock that leaked out of A's session ("" or shared) would pin
	// B's frame to 55 as well and fail here.
	drainFrames(te)
	contentAsText(t, s, ctxA, nil)
	contentAsText(t, s, ctxB, nil)
	if got := wireTabIDs(t, te.frames, "get_content", 2); !reflect.DeepEqual(got, []int{55, 77}) {
		t.Errorf("get_content tab ids = %v, want [55 77] (A confined to its lock, B free on the current active tab)", got)
	}
	if got := newTabAsText(t, s, ctxB, "https://b.example/free"); strings.HasPrefix(got, "Error") {
		t.Errorf("B's new_tab under A's lock = %q, want it allowed", got)
	}
}

// TestReadsNeverCreateTabStateEntries pins the other half of the
// boundedness rule with the read accessors themselves: every read path —
// lockedTab, lastTab, a non-writing withTabState, getActiveTabID with or
// without a local answer — leaves a session without state entry-less, and
// a session whose entry was deleted (lock, then unlock) is not brought
// back by later reads. The map is counted after EACH read path on its own:
// a withTabState that follows a read accessor would sweep an empty entry
// the accessor created, so one count at the end would hide it.
func TestReadsNeverCreateTabStateEntries(t *testing.T) {
	// No extension: the active-tab fallback fails, and the reads must
	// still not write.
	s := newTestServer()

	const readers = 200
	for i := 0; i < readers; i++ {
		key := fmt.Sprintf("fresh-%d", i)
		if got := s.lockedTab(key); got != 0 {
			t.Fatalf("lockedTab(%q) = %d for a session that never wrote, want 0", key, got)
		}
		if got := s.lastTab(key); got != 0 {
			t.Fatalf("lastTab(%q) = %d for a session that never wrote, want 0", key, got)
		}
	}
	if got := len(s.tabStates); got != 0 {
		t.Errorf("after %d sessions of lockedTab/lastTab reads the tab-state map holds %d entries, want 0", readers, got)
	}

	for i := 0; i < readers; i++ {
		key := fmt.Sprintf("fresh-%d", i)
		ctx := leaseSessionCtx(s, key)
		boundedCall(t, "withTabState identity read", func() {
			s.withTabState(key, func(locked, last int) (int, int) { return locked, last })
		})
		for _, args := range []map[string]any{{"tab_id": float64(0)}, {"tab_id": float64(9)}, nil} {
			_, _ = s.getActiveTabID(ctx, args)
		}
	}
	if got := len(s.tabStates); got != 0 {
		t.Errorf("after %d sessions of withTabState/getActiveTabID reads the tab-state map holds %d entries, want 0", readers, got)
	}

	// A lock-only session's entry is deleted by its unlock and stays
	// deleted through later reads of every kind.
	ctx := leaseSessionCtx(s, "gone")
	lockSessionTab(t, s, ctx, 3)
	if got := len(s.tabStates); got != 1 {
		t.Fatalf("a locked session must occupy exactly one entry, got %d", got)
	}
	if got := unlockAsText(t, s, ctx); got != "Tab unlocked (was 3). navigate opens new tabs again." {
		t.Fatalf("unlock_tab text = %q", got)
	}
	if got := len(s.tabStates); got != 0 {
		t.Fatalf("a lock-only session's unlock must delete its entry: %d entries, want 0", got)
	}
	_ = s.lockedTab("gone")
	_ = s.lastTab("gone")
	if got := len(s.tabStates); got != 0 {
		t.Errorf("lockedTab/lastTab reads on a session whose entry was deleted brought it back: %d entries, want 0", got)
	}
	boundedCall(t, "withTabState identity read after delete", func() {
		s.withTabState("gone", func(locked, last int) (int, int) { return locked, last })
	})
	_, _ = s.getActiveTabID(ctx, map[string]any{"tab_id": float64(1)})
	_, _ = s.getActiveTabID(ctx, nil)
	if got := len(s.tabStates); got != 0 {
		t.Errorf("withTabState/getActiveTabID reads on a session whose entry was deleted brought it back: %d entries, want 0", got)
	}
}

// TestWithTabStateRunsFnUnderLock pins the contract the compound decisions
// rely on: fn executes while s.mu is held — a check-then-assign cannot
// interleave with another handler's — and the mutex is released again. The
// TryLock calls are the observation itself (asserting that a callback does,
// and the caller afterwards does not, hold the mutex); a TryLock that
// succeeds takes the mutex, so it is released at once — otherwise the
// implementation under test would deadlock after fn instead of failing.
func TestWithTabStateRunsFnUnderLock(t *testing.T) {
	s := newTestServer()
	s.setLastTab("held", 7)

	var heldInside bool
	var seenLocked, seenLast int
	boundedCall(t, "withTabState probe", func() {
		s.withTabState("held", func(locked, last int) (int, int) {
			heldInside = !s.mu.TryLock()
			if !heldInside {
				s.mu.Unlock()
			}
			seenLocked, seenLast = locked, last
			return 42, last
		})
	})
	if seenLocked != 0 || seenLast != 7 {
		t.Errorf("fn saw (locked, last) = (%d, %d), want (0, 7)", seenLocked, seenLast)
	}
	if !heldInside {
		t.Fatal("withTabState ran fn without holding s.mu: TryLock succeeded inside fn")
	}
	if locked, last := s.lockedTab("held"), s.lastTab("held"); locked != 42 || last != 7 {
		t.Errorf("after withTabState: (locked, last) = (%d, %d), want (42, 7)", locked, last)
	}
	if !s.mu.TryLock() {
		t.Fatal("withTabState returned without releasing s.mu")
	}
	s.mu.Unlock()
}

// TestTabStateAccessorsKeepTheOtherField: the two halves of an entry are
// written through different accessors, and each must leave the other alone
// — setLockedTab keeps the remembered last tab, setLastTab keeps the lock.
func TestTabStateAccessorsKeepTheOtherField(t *testing.T) {
	s := newTestServer()
	boundedCall(t, "setLastTab(9)", func() { s.setLastTab("both", 9) })
	boundedCall(t, "setLockedTab(4)", func() { s.setLockedTab("both", 4) })
	var locked, last int
	boundedCall(t, "read both", func() { locked, last = s.lockedTab("both"), s.lastTab("both") })
	if locked != 4 || last != 9 {
		t.Errorf("after setLastTab(9) + setLockedTab(4): (locked, last) = (%d, %d), want (4, 9)", locked, last)
	}
	boundedCall(t, "setLastTab(10)", func() { s.setLastTab("both", 10) })
	boundedCall(t, "read both again", func() { locked, last = s.lockedTab("both"), s.lastTab("both") })
	if locked != 4 || last != 10 {
		t.Errorf("after setLastTab(10) under a lock: (locked, last) = (%d, %d), want (4, 10)", locked, last)
	}
}
