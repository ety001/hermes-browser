// Server-side MCP session idle reclamation, P1-9b (docs/OPERATIONS.md §5.2
// B14, docs/PLAN-INPUT-LEASE.md §11.2 P1-9b). The tests drive the exact
// production wiring — mcp.NewStreamableHTTPHandler, the function
// cmd/server/main.go mounts behind the auth middleware — with the idle TTL
// shortened to 500ms and the real mcp-go Streamable HTTP client on the wire.
// No session manager is copied into the tests: where the sweep itself must
// be observed, a counting manager rides in through the function's extra
// options; the call-still-works test uses the pure default wiring (default
// StatelessGeneratingSessionIdManager) so "stateless stays the default" is
// pinned by behavior, not by injection.
//
// mcp-go v0.53.0 facts these tests lean on (server/streamable_http.go):
//   - the sweeper ticks every max(ttl/2, 1s) — 1s at this TTL — and on a
//     tick reclaims every session whose last activity is ≥ ttl ago, calling
//     the session ID manager's Terminate and then dropping the per-session
//     state: the registered session, the active-session entry and the
//     last-activity entry (sweepExpiredSessions → cleanupSessionState);
//   - "activity" is a POST arriving (handlePost touches at arrival, so a
//     request in flight never refreshes it) or an SSE event written to a
//     standalone GET stream; an open but silent GET stream is NOT activity,
//     while opening (or re-opening) one is (handleGet touches);
//   - reclaiming closes nothing: neither the in-flight request nor an open
//     GET stream is disturbed, each keeps its own reference to the session;
//   - Terminate is otherwise called only by the session-terminating DELETE,
//     so a terminated count rising without any DELETE on the wire is the
//     sweeper, by elimination.
//
// Time margins. A session is reclaimed at the first tick that finds it idle
// for ≥ 500ms, i.e. between 0.5s and 1.5s after its last activity; sweepWait
// (3s) is twice that worst case. TestSessionActiveSessionIsNotReclaimed
// touches its session every ~100ms, so a reclaim there needs a ≥ 400ms
// stall between two calls (5× the cadence).
package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/ety001/hermes-browser/internal/config"
	"github.com/ety001/hermes-browser/internal/ws"
	mcpclient "github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// idleTTL is the short idle TTL the tests drive the production wiring with.
const idleTTL = 500 * time.Millisecond

// sweepWait bounds every wait for the sweeper (or a client reaction to it)
// to become visible: twice the worst case of one reclaim (idleTTL + one 1s
// tick), and far shorter than the 60s leases the lease tests take.
const sweepWait = 3 * time.Second

// broadcastMethod names the server-to-client notification the state test
// broadcasts. hermes-browser never sends one in production; it is the only
// externally visible consumer of mcp-go's registered-session table.
const broadcastMethod = "notifications/idle-test-probe"

// idleCountingSessions observes the sweep through the session ID manager:
// the sweeper calls Terminate (as does a DELETE, which the tests keep off
// the wire until after their assertions), handlePost calls Generate for
// every initialize. generated − terminated is the number of sessions still
// registered on the server — zero once the idle one has been reclaimed.
// The terminated session IDs are kept in order, so one session can be
// followed across several sweeps.
type idleCountingSessions struct {
	server.StatelessGeneratingSessionIdManager

	mu         sync.Mutex
	generated  int
	terminated []string
}

func (m *idleCountingSessions) Generate() string {
	m.mu.Lock()
	m.generated++
	m.mu.Unlock()
	return m.StatelessGeneratingSessionIdManager.Generate()
}

func (m *idleCountingSessions) Terminate(sessionID string) (bool, error) {
	m.mu.Lock()
	m.terminated = append(m.terminated, sessionID)
	m.mu.Unlock()
	return m.StatelessGeneratingSessionIdManager.Terminate(sessionID)
}

func (m *idleCountingSessions) live() (generated, terminated, live int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.generated, len(m.terminated), m.generated - len(m.terminated)
}

// terminatedCount is how many times the server has been asked to terminate
// sessionID.
func (m *idleCountingSessions) terminatedCount(sessionID string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, id := range m.terminated {
		if id == sessionID {
			n++
		}
	}
	return n
}

// idleRequest is one request as it crossed the test server's edge. It is
// logged on arrival; status and reply are filled in when the handler writes
// its header, done when the handler returns (a standalone GET stream is
// done only once the stream ends).
type idleRequest struct {
	verb    string
	rpc     string // JSON-RPC method, "" for non-JSON bodies
	session string // request Mcp-Session-Id header
	reply   string // response Mcp-Session-Id header (set on initialize)
	status  int    // 0 until the handler wrote its header
	done    bool
}

// idleStatusRecorder captures the response status while letting everything
// else through unchanged.
type idleStatusRecorder struct {
	http.ResponseWriter
	is    *idleServer
	entry *idleRequest
}

func (r *idleStatusRecorder) WriteHeader(code int) {
	r.is.mu.Lock()
	if r.entry.status == 0 {
		r.entry.status = code
		r.entry.reply = r.Header().Get("Mcp-Session-Id")
	}
	r.is.mu.Unlock()
	r.ResponseWriter.WriteHeader(code)
}

// Flush keeps the writer streaming-capable: mcp-go decides CanStream by a
// type assertion on http.Flusher, and without it the standalone GET stream
// is refused with 405.
func (r *idleStatusRecorder) Flush() {
	r.ResponseWriter.(http.Flusher).Flush()
}

// idleServer is the production wiring plus observability: every request is
// logged before it reaches the handler, standalone GET streams can be ended
// from the server side, and (when withCounter) the session ID manager is
// the counting variant.
type idleServer struct {
	ts       *httptest.Server
	h        *server.StreamableHTTPServer
	srv      *Server
	sessions *idleCountingSessions // nil without withCounter: pure default wiring

	mu         sync.Mutex
	req        []*idleRequest
	getCancels []context.CancelFunc // one per standalone GET stream opened
}

// newIdleServer builds the production handler on a fresh hermes-browser MCP
// server, shortened to idleTTL. withCounter additionally swaps in the
// counting session ID manager via the function's extra options — the same
// seam the production default rides through.
func newIdleServer(t *testing.T, withCounter bool) *idleServer {
	t.Helper()

	opts := []server.StreamableHTTPOption{server.WithSessionIdleTTL(idleTTL)}
	is := &idleServer{}
	if withCounter {
		is.sessions = &idleCountingSessions{}
		opts = append(opts, server.WithSessionIdManager(is.sessions))
	}
	is.srv = NewServer(config.DefaultConfig(), ws.NewHub(config.DefaultConfig()))
	is.h = NewStreamableHTTPHandler(is.srv, opts...)

	is.ts = httptest.NewServer(http.HandlerFunc(is.serve))
	// Runs after every client's cleanup (LIFO), so the terminating DELETE
	// reaches the server before the server stops; any GET stream a client
	// left open is ended first so Close does not wait on it; the sweeper
	// goroutine is stopped last.
	t.Cleanup(func() {
		is.dropGetStreams()
		is.ts.Close()
		_ = is.h.Shutdown(context.Background())
	})
	return is
}

// serve logs the request, then hands it to the production handler. GET
// requests get a cancellable context so a test can end the stream the way
// a server restart or an idle-timeout proxy would.
func (is *idleServer) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	r.Body = io.NopCloser(bytes.NewReader(body))
	entry := &idleRequest{
		verb:    r.Method,
		rpc:     rpcMethod(body),
		session: r.Header.Get("Mcp-Session-Id"),
	}
	if r.Method == http.MethodGet {
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		r = r.WithContext(ctx)
		is.mu.Lock()
		is.getCancels = append(is.getCancels, cancel)
		is.mu.Unlock()
	}
	is.mu.Lock()
	is.req = append(is.req, entry)
	is.mu.Unlock()

	is.h.ServeHTTP(&idleStatusRecorder{ResponseWriter: w, is: is, entry: entry}, r)

	is.mu.Lock()
	entry.done = true
	is.mu.Unlock()
}

// dropGetStreams ends every standalone GET stream opened so far. Streams
// opened afterwards are not affected.
func (is *idleServer) dropGetStreams() {
	is.mu.Lock()
	defer is.mu.Unlock()
	for _, cancel := range is.getCancels {
		cancel()
	}
}

// rpcMethod returns the JSON-RPC method a request body names, "" for bodies
// that are not JSON-RPC (notifications carry a method too).
func rpcMethod(body []byte) string {
	var req struct {
		Method string `json:"method"`
	}
	if json.Unmarshal(body, &req) != nil {
		return ""
	}
	return req.Method
}

// requests returns the wire log so far.
func (is *idleServer) requests() []idleRequest {
	is.mu.Lock()
	defer is.mu.Unlock()
	out := make([]idleRequest, len(is.req))
	for i, r := range is.req {
		out[i] = *r
	}
	return out
}

// request returns the wire log entry at i as it stands now.
func (is *idleServer) request(i int) idleRequest {
	is.mu.Lock()
	defer is.mu.Unlock()
	return *is.req[i]
}

// find returns the position of the first logged request satisfying want.
func (is *idleServer) find(want func(r idleRequest) bool) (int, bool) {
	is.mu.Lock()
	defer is.mu.Unlock()
	for i, r := range is.req {
		if want(*r) {
			return i, true
		}
	}
	return -1, false
}

// waitForRequest blocks until a request satisfying want is on the wire log
// and returns its position.
func (is *idleServer) waitForRequest(t *testing.T, want func(r idleRequest) bool, what string) int {
	t.Helper()
	deadline := time.Now().Add(sweepWait)
	for time.Now().Before(deadline) {
		if i, ok := is.find(want); ok {
			return i
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("no %s reached the server within %s; wire log:\n%s", what, sweepWait, is.dump())
	return -1
}

// getStreamIndex returns the log position of the n-th (1-based) standalone
// GET stream that reached status 200, or -1 if there are fewer yet.
func (is *idleServer) getStreamIndex(n int) int {
	is.mu.Lock()
	defer is.mu.Unlock()
	seen := 0
	for i, r := range is.req {
		if r.verb == http.MethodGet && r.status == http.StatusOK {
			seen++
			if seen == n {
				return i
			}
		}
	}
	return -1
}

// waitGetStream blocks until the n-th standalone GET stream is established
// (status 200 written) and returns its log position.
func (is *idleServer) waitGetStream(t *testing.T, n int) int {
	t.Helper()
	deadline := time.Now().Add(sweepWait)
	for time.Now().Before(deadline) {
		if i := is.getStreamIndex(n); i >= 0 {
			return i
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("GET stream #%d was not established within %s; wire log:\n%s", n, sweepWait, is.dump())
	return -1
}

// waitDone blocks until the logged request at i has returned.
func (is *idleServer) waitDone(t *testing.T, i int, what string) {
	t.Helper()
	deadline := time.Now().Add(sweepWait)
	for time.Now().Before(deadline) {
		if is.request(i).done {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("%s did not end within %s; wire log:\n%s", what, sweepWait, is.dump())
}

// dump renders the wire log for failure messages.
func (is *idleServer) dump() string {
	var b strings.Builder
	for i, r := range is.requests() {
		fmt.Fprintf(&b, "  #%d %s rpc=%q session=%q status=%d done=%v\n",
			i, r.verb, r.rpc, r.session, r.status, r.done)
	}
	return b.String()
}

// newIdleClient opens a real mcp-go Streamable HTTP client session against
// the test server: Start → Initialize, like every production client. The
// cleanup Close (the terminating DELETE) runs after the test's assertions —
// Cleanup order is LIFO, so the DELETE reaches the server before it stops.
func newIdleClient(t *testing.T, url string, opts ...transport.StreamableHTTPCOption) *mcpclient.Client {
	t.Helper()
	opts = append([]transport.StreamableHTTPCOption{
		// No client-wide timeout: it would also cut a standalone GET
		// stream. A request whose headers do not arrive in time still
		// fails instead of hanging.
		transport.WithHTTPBasicClient(&http.Client{
			Transport: &http.Transport{ResponseHeaderTimeout: 10 * time.Second},
		}),
	}, opts...)
	c, err := mcpclient.NewStreamableHttpClient(url, opts...)
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	ctx := context.Background()
	if err := c.Start(ctx); err != nil {
		t.Fatalf("start: %v", err)
	}
	initReq := mcplib.InitializeRequest{}
	initReq.Params.ClientInfo = mcplib.Implementation{Name: "session-idle-test", Version: "0"}
	if _, err := c.Initialize(ctx, initReq); err != nil {
		c.Close()
		t.Fatalf("initialize: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// callToolJSON invokes one tool through the real client and parses the
// single-line JSON the lease tools answer with. It is the goroutine-safe
// form, for calls that must be left in flight: err != nil here is exactly
// the transport/protocol failure B14 pins against — a 404 after the sweep
// would surface as mcp-go's ErrSessionTerminated on this path.
func callToolJSON(c *mcpclient.Client, name string, args map[string]any) (map[string]any, error) {
	req := mcplib.CallToolRequest{}
	req.Params.Name = name
	req.Params.Arguments = args
	res, err := c.CallTool(context.Background(), req)
	if err != nil {
		return nil, err
	}
	if res.IsError {
		return nil, fmt.Errorf("tool error: %+v", res)
	}
	text, ok := resultText(res)
	if !ok {
		return nil, fmt.Errorf("no text content: %+v", res)
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		return nil, fmt.Errorf("non-JSON text %q", text)
	}
	return out, nil
}

func idleCallTool(t *testing.T, c *mcpclient.Client, name string, args map[string]any) map[string]any {
	t.Helper()
	out, err := callToolJSON(c, name, args)
	if err != nil {
		t.Fatalf("tools/call %s: %v", name, err)
	}
	return out
}

// waitSwept blocks until the sweeper has visibly reclaimed a session
// (Terminate observed) or the deadline passes.
func waitSwept(t *testing.T, m *idleCountingSessions) {
	t.Helper()
	deadline := time.Now().Add(sweepWait)
	for time.Now().Before(deadline) {
		if _, terminated, _ := m.live(); terminated > 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	generated, terminated, live := m.live()
	t.Fatalf("the idle session was not reclaimed within %s: generated=%d terminated=%d live=%d", sweepWait, generated, terminated, live)
}

// waitSessionSwept blocks until the server has been asked to terminate
// sessionID at least n times — the sweeper, since no DELETE is on the wire.
func waitSessionSwept(t *testing.T, m *idleCountingSessions, sessionID string, n int) {
	t.Helper()
	deadline := time.Now().Add(sweepWait)
	for time.Now().Before(deadline) {
		if m.terminatedCount(sessionID) >= n {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	generated, terminated, live := m.live()
	t.Fatalf("session %s was not reclaimed %d× within %s (terminated %d× in total); generated=%d terminated=%d live=%d",
		sessionID, n, sweepWait, m.terminatedCount(sessionID), generated, terminated, live)
}

// samplingProbe POSTs a sampling *response* to a request the server never
// made. mcp-go answers it from the active-session table before it looks for
// the pending request (deliverSamplingResponse): 400 "No pending sampling
// request" while the table has the session, 404 "No active session" once it
// does not. It touches nothing, so the idle clock is not reset.
func samplingProbe(t *testing.T, url, sessionID string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url,
		strings.NewReader(`{"jsonrpc":"2.0","id":1,"result":{"probe":true}}`))
	if err != nil {
		t.Fatalf("probe request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Mcp-Session-Id", sessionID)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("sampling probe: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

// receiveNote waits for one notification on notes.
func receiveNote(t *testing.T, notes <-chan mcplib.JSONRPCNotification, what string) mcplib.JSONRPCNotification {
	t.Helper()
	select {
	case n := <-notes:
		return n
	case <-time.After(sweepWait):
		t.Fatalf("%s did not arrive within %s", what, sweepWait)
		return mcplib.JSONRPCNotification{}
	}
}

// TestSessionIdleReclaimsIdleSession: after initialize, the client goes
// silent for longer than the idle TTL, sends no DELETE — and the sweeper
// still reclaims the session server-side (Terminate observed, nothing left
// registered). This is the leak B14 closes: a killed agent or a client
// without DELETE support no longer pins its session for the process's life.
func TestSessionIdleReclaimsIdleSession(t *testing.T) {
	is := newIdleServer(t, true)
	newIdleClient(t, is.ts.URL)

	waitSwept(t, is.sessions)

	generated, terminated, live := is.sessions.live()
	if generated != 1 || terminated != 1 || live != 0 {
		t.Errorf("after the idle wait: generated=%d terminated=%d live=%d; want 1/1/0 — exactly the idle session swept", generated, terminated, live)
	}
	for _, r := range is.requests() {
		if r.verb == http.MethodDelete {
			t.Errorf("a DELETE reached the server before any Close; the sweep evidence must come from the sweeper alone")
		}
	}
}

// TestSessionReclaimDropsServerSideState pins what "reclaimed" means on the
// server, each part through what a client can see: the session leaves the
// registered-session table (a broadcast notification stops reaching the
// client's standalone GET stream), the active-session table (a sampling
// response probe flips from 400 to 404) and the last-activity table (later
// ticks do not terminate it again). The session ID itself stays valid: the
// next tools/call succeeds.
func TestSessionReclaimDropsServerSideState(t *testing.T) {
	is := newIdleServer(t, true)
	c := newIdleClient(t, is.ts.URL, transport.WithContinuousListening())
	sessionID := c.GetTransport().GetSessionId()
	notes := make(chan mcplib.JSONRPCNotification, 16)
	c.OnNotification(func(n mcplib.JSONRPCNotification) { notes <- n })

	is.waitGetStream(t, 1)

	// Registered and active before the sweep.
	is.srv.MCPServer().SendNotificationToAllClients(broadcastMethod, nil)
	if n := receiveNote(t, notes, "the broadcast before the sweep"); n.Method != broadcastMethod {
		t.Errorf("the broadcast before the sweep arrived as %q, want %q", n.Method, broadcastMethod)
	}
	if status, body := samplingProbe(t, is.ts.URL, sessionID); status != http.StatusBadRequest || !strings.Contains(body, "No pending sampling request") {
		t.Errorf("sampling probe before the sweep = %d %q, want 400 naming the missing pending request (the session is active)", status, body)
	}

	waitSessionSwept(t, is.sessions, sessionID, 1)

	// Terminate is observed before cleanupSessionState runs; the probe is
	// what proves the cleanup has finished (the active-session entry is
	// deleted right after the unregistration).
	deadline := time.Now().Add(sweepWait)
	for {
		status, _ := samplingProbe(t, is.ts.URL, sessionID)
		if status == http.StatusNotFound {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("sampling probe after the sweep = %d, want 404 \"No active session\": the swept session is still in the active-session table", status)
		}
		time.Sleep(20 * time.Millisecond)
	}
	// The registered-session table: a broadcast no longer reaches the
	// stream, which is still attached to the reclaimed session object.
	is.srv.MCPServer().SendNotificationToAllClients(broadcastMethod, nil)
	select {
	case n := <-notes:
		t.Errorf("a broadcast reached the client after its session was reclaimed (%+v): the session is still registered", n)
	case <-time.After(500 * time.Millisecond):
	}
	// The last-activity table: two more ticks at the 1s interval must not
	// terminate the session again.
	time.Sleep(2200 * time.Millisecond)
	if got := is.sessions.terminatedCount(sessionID); got != 1 {
		t.Errorf("the server was asked to terminate the reclaimed session %d×, want exactly 1: later sweeps keep finding its last-activity entry", got)
	}

	st := idleCallTool(t, c, "input_lease_status", nil)
	if held, _ := st["held"].(bool); held {
		t.Errorf("status after the sweep = held=true (%+v), want the idle lease view", st)
	}
}

// TestSessionCallAfterReclaimKeepsWorking is B14's core conclusion, pinned
// against the pure production wiring (default manager, no injection): after
// the session has been idle longer than the TTL — long enough that at least
// two 1s sweep ticks must have run — the SAME session ID's next tools/call
// succeeds. No re-initialize, no new session ID: with WithStateful this call
// would get 404 "Session terminated" and the client would surface
// ErrSessionTerminated without ever re-initializing on its own.
func TestSessionCallAfterReclaimKeepsWorking(t *testing.T) {
	is := newIdleServer(t, false)
	c := newIdleClient(t, is.ts.URL)
	sessionID := c.GetTransport().GetSessionId()
	if sessionID == "" {
		t.Fatal("client holds no session ID after initialize")
	}

	// 2.5s = 5× the idle TTL and ≥ 2 sweep ticks: the session's last touch
	// is the initialize round trip, so the sweeper has certainly reclaimed
	// it by now (tests with the counter prove a tick does that).
	time.Sleep(2500 * time.Millisecond)

	st := idleCallTool(t, c, "input_lease_status", nil)
	if held, _ := st["held"].(bool); held {
		t.Errorf("status after the sweep = held=true (%+v), want the idle lease view", st)
	}

	// Wire-level proof that the client never re-initialized and never
	// changed its session ID: exactly one initialize round trip, and the
	// post-sweep call carried the initialize-issued session header.
	var initRoundTrips, callRoundTrips int
	for _, r := range is.requests() {
		if r.rpc == "initialize" {
			initRoundTrips++
		}
		if r.rpc == "tools/call" && r.session != "" {
			callRoundTrips++
			if r.session != sessionID {
				t.Errorf("tools/call went out with session %q, want the unchanged %q", r.session, sessionID)
			}
		}
	}
	if initRoundTrips != 1 {
		t.Errorf("%d initialize round trips on the wire, want exactly 1 (no re-initialize)", initRoundTrips)
	}
	if callRoundTrips != 1 {
		t.Errorf("%d tools/call round trips on the wire, want 1", callRoundTrips)
	}
}

// TestSessionActiveSessionIsNotReclaimed: calls spaced 100ms apart — well
// under the 500ms TTL — keep the session alive through ~2.5s (5× TTL, two
// sweep ticks). Every request retouches the session, so the sweeper never
// sees it idle for long enough.
func TestSessionActiveSessionIsNotReclaimed(t *testing.T) {
	is := newIdleServer(t, true)
	c := newIdleClient(t, is.ts.URL)

	for i := 0; i < 25; i++ {
		idleCallTool(t, c, "input_lease_status", nil)
		time.Sleep(100 * time.Millisecond)
	}

	generated, terminated, live := is.sessions.live()
	if terminated != 0 || live != 1 {
		t.Errorf("after 2.5s of activity: generated=%d terminated=%d live=%d; want generated=1 terminated=0 live=1 — the active session survives", generated, terminated, live)
	}
	if generated != 1 {
		t.Errorf("generated=%d, want 1: the active session must never be re-initialized", generated)
	}
}

// TestSessionLeaseSurvivesIdleReclaim: a session-bound lease must not depend
// on mcp-go's per-session store. The lease (ttl_s=60, far above the 500ms
// idle TTL) is taken in the client's session; after the idle sweep has
// reclaimed the session, the SAME session renews WITHOUT a lease_id —
// session-identity authorization — and the lease state is untouched
// (owner_is_caller stays true, same holder). This is why the reclaim is
// safe for owner_session bookkeeping and, later, per-session tab locks.
func TestSessionLeaseSurvivesIdleReclaim(t *testing.T) {
	is := newIdleServer(t, true)
	c := newIdleClient(t, is.ts.URL)

	got := idleCallTool(t, c, "input_lease_acquire", map[string]any{
		"holder":  "idle-agent",
		"purpose": "survival-test",
		"ttl_s":   float64(60),
	})
	if h, _ := got["holder"].(string); h != "idle-agent" {
		t.Fatalf("acquire = %+v, want holder idle-agent", got)
	}

	waitSwept(t, is.sessions)

	// Renew by session only — no lease_id argument. After the sweep this
	// runs on a fresh ephemeral session that carries the same session ID,
	// which is exactly what the lease Manager stores as OwnerSession.
	renewed := idleCallTool(t, c, "input_lease_renew", map[string]any{"ttl_s": float64(60)})
	if expires, _ := renewed["expires_in_s"].(float64); expires <= 0 || expires > 60 {
		t.Errorf("renew = %+v, want expires_in_s in (0, 60]", renewed)
	}

	st := idleCallTool(t, c, "input_lease_status", nil)
	if held, _ := st["held"].(bool); !held {
		t.Errorf("status = %+v, want held=true", st)
	}
	if h, _ := st["holder"].(string); h != "idle-agent" {
		t.Errorf("status = %+v, want holder idle-agent (the same lease, not a fresh one)", st)
	}
	if owner, _ := st["owner_is_caller"].(bool); !owner {
		t.Errorf("status = %+v, want owner_is_caller=true after the reclaim", st)
	}

	// The sweep evidence stands: the reclaim happened before the renew, and
	// nothing but the sweeper terminated anything (no DELETE yet).
	_, terminated, _ := is.sessions.live()
	if terminated != 1 {
		t.Errorf("terminated=%d, want 1 (the sweeper, before the successful renew)", terminated)
	}
}

// TestSessionOpenGetStreamIsReclaimedAndRecovers pins the client that keeps
// a standalone GET SSE stream open — what the mcp-go client does with
// WithContinuousListening and the Python MCP SDK does after every
// initialize (OPERATIONS §5.2 B14):
//
//   - the open but silent stream is not activity: the idle session is
//     reclaimed anyway, and the reclaim does not end the stream;
//   - the same session ID's next tools/call succeeds while the stream is
//     open;
//   - when the stream does end (here the server ends it, as a restart or an
//     idle-timeout proxy would), the client reconnects by itself with the
//     same session ID and the next call succeeds again — no 404, no
//     re-initialize;
//   - re-opening the stream is activity (it re-registers the session) but a
//     silent stream does not keep it alive: it is reclaimed once more.
func TestSessionOpenGetStreamIsReclaimedAndRecovers(t *testing.T) {
	is := newIdleServer(t, true)
	c := newIdleClient(t, is.ts.URL, transport.WithContinuousListening())
	sessionID := c.GetTransport().GetSessionId()
	if sessionID == "" {
		t.Fatal("client holds no session ID after initialize")
	}

	// The listener opens the stream once initialize has returned.
	first := is.waitGetStream(t, 1)
	if r := is.request(first); r.session != sessionID {
		t.Errorf("the GET stream was opened with session %q, want %q", r.session, sessionID)
	}

	// An open, silent stream is not activity.
	waitSessionSwept(t, is.sessions, sessionID, 1)
	if is.request(first).done {
		t.Log("note: the server ended the GET stream when it reclaimed the session")
	} else {
		t.Log("note: the GET stream stayed open across the reclaim (v0.53.0 closes nothing)")
	}

	// The call goes through on the same session ID.
	st := idleCallTool(t, c, "input_lease_status", nil)
	if held, _ := st["held"].(bool); held {
		t.Errorf("status after the sweep = held=true (%+v), want the idle lease view", st)
	}
	// Let the sweeper take that POST's touch as well, so that nothing of
	// this session is pending when the stream is re-opened below.
	waitSessionSwept(t, is.sessions, sessionID, 2)

	// The server ends the stream. The client reconnects on its own (1s
	// retry interval) and still identifies as the same session.
	is.dropGetStreams()
	is.waitDone(t, first, "the first GET stream")
	second := is.waitGetStream(t, 2)
	if r := is.request(second); r.session != sessionID {
		t.Errorf("the reconnected GET stream used session %q, want the unchanged %q", r.session, sessionID)
	}

	// Opening a stream IS activity (handleGet touches, and re-registers the
	// session) but a silent one is not: reclaimed once more, and with no
	// POST since the re-open only the re-opened stream can account for it.
	waitSessionSwept(t, is.sessions, sessionID, 3)
	st = idleCallTool(t, c, "input_lease_status", nil)
	if held, _ := st["held"].(bool); held {
		t.Errorf("status after the third sweep = held=true (%+v), want the idle lease view", st)
	}

	// Wire-level: one initialize, two GET streams, and every tools/call on
	// the unchanged session header.
	var inits, gets, calls int
	for _, r := range is.requests() {
		switch {
		case r.rpc == "initialize":
			inits++
		case r.verb == http.MethodGet && r.status == http.StatusOK:
			gets++
		case r.rpc == "tools/call":
			calls++
			if r.session != sessionID {
				t.Errorf("tools/call went out with session %q, want the unchanged %q", r.session, sessionID)
			}
			if r.status != http.StatusOK {
				t.Errorf("tools/call answered %d, want 200", r.status)
			}
		}
	}
	if inits != 1 || gets != 2 || calls != 2 {
		t.Errorf("on the wire: initialize=%d GET streams=%d tools/call=%d; want 1/2/2 (no re-initialize, one reconnect, one call per stretch)", inits, gets, calls)
	}
}

// TestSessionWaitingAcquireSurvivesReclaim is the other direction of
// TestSessionLeaseSurvivesIdleReclaim: a session that is BLOCKED inside a
// call — input_lease_acquire waiting for the lease, which can last longer
// than the idle TTL — is reclaimed while its request is in flight (the
// touch happens at arrival, nothing refreshes it), and the reclaim must not
// disturb it: the waiter is still woken by the release, its call answers
// 200 with the lease, and it owns the lease under its unchanged session ID.
func TestSessionWaitingAcquireSurvivesReclaim(t *testing.T) {
	is := newIdleServer(t, true)
	holder := newIdleClient(t, is.ts.URL)
	waiter := newIdleClient(t, is.ts.URL)
	waiterID := waiter.GetTransport().GetSessionId()
	if waiterID == "" {
		t.Fatal("waiter holds no session ID after initialize")
	}

	idleCallTool(t, holder, "input_lease_acquire", map[string]any{
		"holder": "holder",
		"ttl_s":  float64(60),
	})

	// The waiter blocks for up to 5s; its POST stays in flight.
	type outcome struct {
		res map[string]any
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		res, err := callToolJSON(waiter, "input_lease_acquire", map[string]any{
			"holder": "waiter",
			"ttl_s":  float64(60),
			"wait_s": float64(5),
		})
		done <- outcome{res, err}
	}()
	arrival := is.waitForRequest(t, func(r idleRequest) bool {
		return r.rpc == "tools/call" && r.session == waiterID
	}, "the waiter's acquire")
	stillWaiting := func() {
		t.Helper()
		select {
		case o := <-done:
			t.Fatalf("the waiter's acquire returned before the release: %+v", o)
		default:
		}
	}
	stillWaiting()

	// The waiter's session goes idle for longer than the TTL while the
	// call is in flight, so the sweeper reclaims it under the call.
	waitSessionSwept(t, is.sessions, waiterID, 1)
	stillWaiting()

	// The release wakes the waiter.
	idleCallTool(t, holder, "input_lease_release", nil)
	var o outcome
	select {
	case o = <-done:
	case <-time.After(sweepWait):
		t.Fatal("the waiter was not woken by the release within 3s of it")
	}
	if o.err != nil {
		t.Fatalf("the waiter's acquire failed after its session was reclaimed mid-call: %v", o.err)
	}
	if h, _ := o.res["holder"].(string); h != "waiter" {
		t.Errorf("the waiter's acquire = %+v, want holder waiter", o.res)
	}
	if r := is.request(arrival); !r.done || r.status != http.StatusOK {
		t.Errorf("the waiter's acquire on the wire: status=%d done=%v, want 200 done", r.status, r.done)
	}

	// It owns the lease under the same session ID — the one that was
	// reclaimed mid-call.
	st := idleCallTool(t, waiter, "input_lease_status", nil)
	if held, _ := st["held"].(bool); !held {
		t.Errorf("status = %+v, want held=true", st)
	}
	if owner, _ := st["owner_is_caller"].(bool); !owner {
		t.Errorf("status = %+v, want owner_is_caller=true for the woken waiter", st)
	}
	idleCallTool(t, waiter, "input_lease_release", nil)
}

// handlerIdleTTL reads the idle TTL a built StreamableHTTPServer carries.
// mcp-go keeps the field unexported and a TTL of hours cannot be observed
// through behaviour in a test, so this is the only place the production
// default can be checked for the value it really runs with. It is pinned to
// the field name of mcp-go v0.53.0 (go.mod): an upgrade that renames it
// fails here loudly instead of silently checking nothing.
func handlerIdleTTL(t *testing.T, h *server.StreamableHTTPServer) time.Duration {
	t.Helper()
	f := reflect.ValueOf(h).Elem().FieldByName("sessionIdleTTL")
	if !f.IsValid() || f.Kind() != reflect.Int64 {
		t.Fatalf("StreamableHTTPServer has no int64 field sessionIdleTTL any more (mcp-go upgrade?): valid=%v kind=%s", f.IsValid(), f.Kind())
	}
	return *(*time.Duration)(unsafe.Pointer(f.UnsafeAddr()))
}

// TestSessionDefaultWiringUses24HourIdleTTL pins the production default,
// which no short-TTL test can see: NewStreamableHTTPHandler with no extra
// option — what cmd/server/main.go mounts — must run mcp-go's sweeper with
// DefaultSessionIdleTTL, and that is 24 hours. (A zero or negative TTL is
// how mcp-go switches the sweeper OFF, so "forgot the option" and "passed
// 0" both read 0 here.) And the extra options still win over the default.
func TestSessionDefaultWiringUses24HourIdleTTL(t *testing.T) {
	if DefaultSessionIdleTTL != 24*time.Hour {
		t.Errorf("DefaultSessionIdleTTL = %s, want 24h (OPERATIONS §5.2 B14)", DefaultSessionIdleTTL)
	}
	srv := NewServer(config.DefaultConfig(), ws.NewHub(config.DefaultConfig()))

	prod := NewStreamableHTTPHandler(srv)
	t.Cleanup(func() { _ = prod.Shutdown(context.Background()) })
	if got := handlerIdleTTL(t, prod); got != DefaultSessionIdleTTL {
		t.Errorf("the production wiring (no extra option) runs with idle TTL %s, want DefaultSessionIdleTTL=%s", got, DefaultSessionIdleTTL)
	}

	over := NewStreamableHTTPHandler(srv, server.WithSessionIdleTTL(idleTTL))
	t.Cleanup(func() { _ = over.Shutdown(context.Background()) })
	if got := handlerIdleTTL(t, over); got != idleTTL {
		t.Errorf("an extra WithSessionIdleTTL(%s) left the handler with idle TTL %s: extra options must be applied after the default and win", idleTTL, got)
	}
}
