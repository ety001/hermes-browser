// Server-side MCP session idle reclamation, P1-9b (docs/OPERATIONS.md §5.2
// B14, docs/PLAN-INPUT-LEASE.md §11.2 P1-9b). The tests drive the exact
// production wiring — mcp.NewStreamableHTTPHandler, the function
// cmd/server/main.go mounts behind the auth middleware — with the idle TTL
// shortened to 300ms and the real mcp-go Streamable HTTP client on the wire.
// No session manager is copied into the tests: where the sweep itself must
// be observed, a counting manager rides in through the function's extra
// options; the call-still-works test uses the pure default wiring (default
// StatelessGeneratingSessionIdManager) so "stateless stays the default" is
// pinned by behavior, not by injection.
//
// mcp-go v0.53.0 timing facts these tests lean on (server/streamable_http.go):
//   - the sweeper interval is max(ttl/2, 1s), so 300ms TTL → a tick every 1s;
//   - a tick reclaims every session whose last activity is ≥ ttl ago, by
//     calling the session ID manager's Terminate and then dropping the
//     per-session state (registered session, active sessions, per-session
//     stores);
//   - Terminate is otherwise called only by the session-terminating DELETE,
//     so a terminated count rising without any DELETE on the wire is the
//     sweeper, by elimination.
package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ety001/hermes-browser/internal/config"
	"github.com/ety001/hermes-browser/internal/ws"
	mcpclient "github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// idleTTL is the short idle TTL the tests drive the production wiring with.
// mcp-go's sweeper ticks every max(ttl/2, 1s) = 1s at this value, so the
// first tick after a session's last request is the one that reclaims it.
const idleTTL = 300 * time.Millisecond

// sweepWait bounds the wait for a sweep to become visible: three ticks at
// the 1s interval is far more than a healthy scheduler needs, and a wait
// this short cannot outrun the 60s lease in the lease-survival test.
const sweepWait = 3 * time.Second

// idleCountingSessions observes the sweep through the session ID manager:
// the sweeper calls Terminate (as does a DELETE, which the tests keep off
// the wire until after their assertions), handlePost calls Generate for
// every initialize. generated − terminated is the number of sessions still
// registered on the server — zero once the idle one has been reclaimed.
type idleCountingSessions struct {
	server.StatelessGeneratingSessionIdManager
	generated  atomic.Int64
	terminated atomic.Int64
}

func (m *idleCountingSessions) Generate() string {
	m.generated.Add(1)
	return m.StatelessGeneratingSessionIdManager.Generate()
}

func (m *idleCountingSessions) Terminate(sessionID string) (bool, error) {
	m.terminated.Add(1)
	return m.StatelessGeneratingSessionIdManager.Terminate(sessionID)
}

func (m *idleCountingSessions) live() (generated, terminated, live int64) {
	g, t := m.generated.Load(), m.terminated.Load()
	return g, t, g - t
}

// idleRequest is one request as it crossed the test server's edge: which
// JSON-RPC method it carried, which session header it brought and which
// session header (and status) came back.
type idleRequest struct {
	verb    string
	rpc     string // JSON-RPC method, "" for non-JSON bodies
	session string // request Mcp-Session-Id header
	reply   string // response Mcp-Session-Id header (set on initialize)
	status  int
}

// idleStatusRecorder captures the response status while letting everything
// else through unchanged.
type idleStatusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *idleStatusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

// idleServer is the production wiring plus observability: every request is
// logged before it reaches the handler, and (when withCounter) the session
// ID manager is the counting variant.
type idleServer struct {
	ts       *httptest.Server
	sessions *idleCountingSessions // nil without withCounter: pure default wiring

	mu  sync.Mutex
	req []idleRequest
}

// newIdleServer builds the production handler on a fresh hermes-browser MCP
// server, shortened to idleTTL. withCounter additionally swaps in the
// counting session ID manager via the function's extra options — the same
// seam the production default rides through.
func newIdleServer(t *testing.T, withCounter bool) *idleServer {
	t.Helper()

	cfg := config.DefaultConfig()
	is := &idleServer{}
	if withCounter {
		is.sessions = &idleCountingSessions{}
	}

	var opts []server.StreamableHTTPOption
	opts = append(opts, server.WithSessionIdleTTL(idleTTL))
	if is.sessions != nil {
		opts = append(opts, server.WithSessionIdManager(is.sessions))
	}
	h := NewStreamableHTTPHandler(NewServer(cfg, ws.NewHub(cfg)), opts...)

	is.ts = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := &idleStatusRecorder{ResponseWriter: w, status: http.StatusOK}
		body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		r.Body = io.NopCloser(bytes.NewReader(body))
		h.ServeHTTP(rec, r)
		is.mu.Lock()
		is.req = append(is.req, idleRequest{
			verb:    r.Method,
			rpc:     rpcMethod(body),
			session: r.Header.Get("Mcp-Session-Id"),
			reply:   rec.Header().Get("Mcp-Session-Id"),
			status:  rec.status,
		})
		is.mu.Unlock()
	}))
	t.Cleanup(is.ts.Close)
	return is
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
	return append([]idleRequest(nil), is.req...)
}

// newIdleClient opens a real mcp-go Streamable HTTP client session against
// the test server: Start → Initialize, like every production client. The
// cleanup Close (the terminating DELETE) runs after the test's assertions —
// Cleanup order is LIFO, so the DELETE reaches the server before it stops.
func newIdleClient(t *testing.T, url string) *mcpclient.Client {
	t.Helper()
	c, err := mcpclient.NewStreamableHttpClient(url,
		transport.WithHTTPTimeout(10*time.Second))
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

// idleCallTool invokes one tool through the real client and parses the
// single-line JSON the lease tools answer with. err != nil here is exactly
// the transport/protocol failure B14 pins against: a 404 after the sweep
// would surface as mcp-go's ErrSessionTerminated on this path.
func idleCallTool(t *testing.T, c *mcpclient.Client, name string, args map[string]any) map[string]any {
	t.Helper()
	req := mcplib.CallToolRequest{}
	req.Params.Name = name
	req.Params.Arguments = args
	res, err := c.CallTool(context.Background(), req)
	if err != nil {
		t.Fatalf("tools/call %s: %v", name, err)
	}
	if res.IsError {
		t.Fatalf("tools/call %s returned a tool error: %+v", name, res)
	}
	text, ok := resultText(res)
	if !ok {
		t.Fatalf("tools/call %s returned no text content: %+v", name, res)
	}
	var out map[string]any
	if json.Unmarshal([]byte(text), &out) != nil {
		t.Fatalf("tools/call %s returned non-JSON text %q", name, text)
	}
	return out
}

// waitSwept blocks until the sweeper has visibly reclaimed a session
// (Terminate observed) or the deadline passes. It never blocks long enough
// to matter for the lease in the lease-survival test (sweepWait ≪ lease TTL).
func waitSwept(t *testing.T, m *idleCountingSessions) {
	t.Helper()
	deadline := time.Now().Add(sweepWait)
	for time.Now().Before(deadline) {
		if m.terminated.Load() > 0 {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	_, term, live := m.live()
	t.Fatalf("the idle session was not reclaimed within %s: generated=%d terminated=%d live=%d", sweepWait, m.generated.Load(), term, live)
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

	// 2.5s ≈ 8× the idle TTL and ≥ 2 sweep ticks: the session's last touch
	// is the initialize round trip, so the sweeper has certainly reclaimed
	// it by now (tests with the counter prove the tick does that).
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
// under the 300ms TTL — keep the session alive through ~2.5s (≈8× TTL, two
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
// on mcp-go's per-session store. The lease (ttl_s=60, far above the 300ms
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
