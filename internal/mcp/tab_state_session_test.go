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
// navigate / new_tab handler needs to record a session's last tab. All
// other methods get the echo map. frames records every request in arrival
// order; nextID is only touched by the single read loop, so it needs no
// mutex of its own.
type tabbedExtension struct {
	srv    *httptest.Server
	frames chan ws.Request
	nextID float64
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

// newTabURL reads the url param out of a new_tab request's params (typed
// any on the wire protocol).
func newTabURL(params any) any {
	if m, ok := params.(map[string]any); ok {
		return m["url"]
	}
	return nil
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

// wireTabIDs reads frames until it has collected n requests of the given
// method (skipping other methods, e.g. the best-effort lock_tab syncs) and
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
