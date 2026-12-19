// P2-5 (docs/PLAN-INPUT-LEASE.md §11.4): the end-to-end layer for session
// isolation and the enforcement modes. Everything here runs the PRODUCTION
// code path with no seams:
//
//	real mcp-go server (mcp.NewServer, all 23 tools)
//	  + real Streamable HTTP transport (mcp.NewStreamableHTTPHandler, the
//	    production wiring behind the auth middleware on /mcp)
//	  + a scripted fake Chrome extension on the real WS client/hub path
//	    (ws.NewClient — the same registration the real /ws endpoint does)
//	  + several REAL MCP client sessions (mcp-go client: Start → Initialize,
//	    each with its own Mcp-Session-Id)
//	  + the real CLI (cli.Run full path, temp HOME, config file via -c).
//
// input_lease.mode is set per test (off / advisory / strict); I6 builds the
// server from a config FILE without an input_lease section through the real
// config.LoadFrom path.
//
// The in-process tests (lease_enforce_test.go, tab_state_session_test.go, …)
// already pin the handler-level matrices byte for byte; this layer only
// asserts what a seam-free run can see: complete tool texts on the wire
// responses, the frames that reached the extension, the [input_lease] lines
// the server wrote to ITS stderr, the Mcp-Session-Id each request carried,
// and the CLI's exit codes / token files. Nothing here duplicates an
// in-process assertion.
package mcp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	wslib "github.com/coder/websocket"
	"github.com/ety001/hermes-browser/internal/auth"
	"github.com/ety001/hermes-browser/internal/cli"
	"github.com/ety001/hermes-browser/internal/config"
	"github.com/ety001/hermes-browser/internal/mcp"
	"github.com/ety001/hermes-browser/internal/ws"
	mcpclient "github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// ---------------------------------------------------------------------------
// The scripted fake extension
// ---------------------------------------------------------------------------

// e2eExt stands in for the Chrome extension on the wire. It records every
// request frame (in arrival order, so once a tool call has returned all of
// that call's frames are already recorded — the stub answers only after
// recording) and answers like the real one closely enough to pin behavior:
//
//   - list_tabs answers with a mutable tab list (55 active, 77 background),
//     or an error status on demand (setListTabsError),
//   - new_tab mints tab ids from 1001 and activates the new tab,
//   - lock_tab reports the tab it locked (requested, else the active one),
//   - get_content answers with a string naming the tab it was routed to,
//   - screenshot answers with a tiny base64 image,
//   - everything else gets the echo map,
//   - a tab removed via removeTab / vanishTab is gone from list_tabs and
//     answers TAB_CLOSED (or the given code) for any command routed to it;
//     a tab broken via breakTab is still listed but answers the given code
//     ("the extension made the tab disappear" / "this tab is failing").
//
// dropConn closes the current connection so a test can drive the extension
// (re)connect flow against the same server.
type e2eExt struct {
	srv *httptest.Server

	mu     sync.Mutex
	tabs   []map[string]any
	gone   map[float64]string // tab id → error code every command routed to it answers (and it is not in list_tabs)
	broken map[float64]string // tab id → error code every command routed to it answers (still in list_tabs)
	minted float64
	conns  int
	gen    int                // connection generation, for clearReadCancel
	cancel context.CancelFunc // read-context cancel of the current conn
	// listTabsErr makes list_tabs answer an error status — "the verifier is
	// down" while a command's tab is gone.
	listTabsErr bool

	framesMu sync.Mutex
	frames   []ws.Request
}

func startE2EExt(t *testing.T) *e2eExt {
	t.Helper()
	e := &e2eExt{
		tabs: []map[string]any{
			{"id": float64(55), "active": true, "title": "Visible", "url": "https://visible.example/"},
			{"id": float64(77), "active": false, "title": "Background", "url": "https://background.example/"},
		},
		gone:   map[float64]string{},
		broken: map[float64]string{},
		minted: 1000,
	}
	e.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := wslib.Accept(w, r, &wslib.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		readCtx, cancel := context.WithCancel(context.Background())
		e.mu.Lock()
		e.conns++
		e.gen++
		e.cancel = cancel
		gen := e.gen
		e.mu.Unlock()
		defer func() {
			e.clearReadCancel(gen)
			_ = conn.Close(wslib.StatusNormalClosure, "")
		}()
		for {
			_, data, err := conn.Read(readCtx)
			if err != nil {
				return
			}
			var req ws.Request
			if json.Unmarshal(data, &req) != nil {
				continue
			}
			e.record(req)
			out, _ := json.Marshal(e.answer(req))
			writeCtx, cancelWrite := context.WithTimeout(readCtx, 5*time.Second)
			_ = conn.Write(writeCtx, wslib.MessageText, out)
			cancelWrite()
		}
	}))
	t.Cleanup(e.srv.Close)
	return e
}

func (e *e2eExt) clearReadCancel(gen int) {
	e.mu.Lock()
	if e.gen == gen {
		e.cancel = nil
	}
	e.mu.Unlock()
}

// dropConn tears down the current extension connection (the read loop exits
// and the hub unregisters the client).
func (e *e2eExt) dropConn() {
	e.mu.Lock()
	cancel := e.cancel
	e.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (e *e2eExt) record(req ws.Request) {
	e.framesMu.Lock()
	e.frames = append(e.frames, req)
	e.framesMu.Unlock()
}

// framesSince returns every frame recorded after the given count. A stub
// records BEFORE answering, so after a tool call has returned, framesSince
// of the count taken before the call is exactly that call's frames.
func (e *e2eExt) framesSince(n int) []ws.Request {
	e.framesMu.Lock()
	defer e.framesMu.Unlock()
	return append([]ws.Request(nil), e.frames[n:]...)
}

func (e *e2eExt) frameCount() int {
	e.framesMu.Lock()
	defer e.framesMu.Unlock()
	return len(e.frames)
}

// conns reports how many WS connections the stub has accepted.
func (e *e2eExt) connectionCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.conns
}

// addTab / removeTab / vanishTab / breakTab mutate the stub's world.
//
// removeTab makes the tab disappear the way this stub always did: it is
// dropped from list_tabs and answers TAB_CLOSED for anything routed to it.
// vanishTab does the same with any other error code (TAB_NOT_FOUND is the
// protocol-level "no such tab" verdict the server releases on without a
// round trip). breakTab keeps the tab listed but makes every command routed
// to it fail with code — the "tab is still there, this command failed" case
// that must NOT release the lock.
func (e *e2eExt) addTab(id float64, active bool, title, url string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.tabs = append(e.tabs, map[string]any{"id": id, "active": active, "title": title, "url": url})
}

func (e *e2eExt) removeTab(id float64) {
	e.vanishTab(id, ws.ErrCodeTabClosed)
}

func (e *e2eExt) vanishTab(id float64, code string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.gone[id] = code
	for i, tab := range e.tabs {
		if tab["id"].(float64) == id {
			e.tabs = append(e.tabs[:i], e.tabs[i+1:]...)
			break
		}
	}
}

func (e *e2eExt) breakTab(id float64, code string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.broken[id] = code
}

func (e *e2eExt) repairTab(id float64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.broken, id)
}

// setListTabsError makes list_tabs answer an error status (on) or the tab
// list again (off).
func (e *e2eExt) setListTabsError(on bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.listTabsErr = on
}

// answer builds the response for one request. The per-tab error overrides
// are checked first: a command routed to a vanished or broken tab fails like
// it would against the real extension.
func (e *e2eExt) answer(req ws.Request) ws.Response {
	e.mu.Lock()
	defer e.mu.Unlock()
	if req.TabID > 0 {
		if code, ok := e.broken[float64(req.TabID)]; ok {
			return ws.Response{ID: req.ID, Status: "error", Code: code,
				Error: fmt.Sprintf("Tab %d is not answering", req.TabID)}
		}
		if code, ok := e.gone[float64(req.TabID)]; ok {
			return ws.Response{ID: req.ID, Status: "error", Code: code,
				Error: fmt.Sprintf("Tab %d is gone", req.TabID)}
		}
	}
	answer := ws.Response{ID: req.ID, Status: "success"}
	switch req.Method {
	case ws.MethodListTabs:
		if e.listTabsErr {
			return ws.Response{ID: req.ID, Status: "error", Code: ws.ErrCodeTimeout,
				Error: "list_tabs is down"}
		}
		list := make([]any, len(e.tabs))
		for i, tab := range e.tabs {
			list[i] = tab
		}
		answer.Data = list
	case ws.MethodNewTab:
		e.minted++
		url := ""
		if params, ok := req.Params.(map[string]any); ok {
			url, _ = params["url"].(string)
		}
		for _, tab := range e.tabs {
			tab["active"] = false
		}
		e.tabs = append(e.tabs, map[string]any{
			"id": e.minted, "active": true, "title": "title of " + url, "url": url,
		})
		answer.Data = map[string]any{"tab_id": e.minted, "url": url, "title": "title of " + url}
	case ws.MethodLockTab:
		locked := e.activeID()
		if params, ok := req.Params.(map[string]any); ok {
			if id, ok := params["tab_id"].(float64); ok && id > 0 {
				locked = id
			}
		}
		answer.Data = map[string]any{"tab_id": locked, "title": "Locked", "url": "https://locked.example/"}
	case ws.MethodScreenshot:
		answer.Data = map[string]any{"image": "ZmFrZQ=="} // base64("fake")
	case ws.MethodGetContent:
		answer.Data = fmt.Sprintf("e2e content of tab %d", req.TabID)
	default:
		answer.Data = map[string]any{
			"echo_method": req.Method,
			"echo_tab_id": float64(req.TabID),
			"echo_params": req.Params,
		}
	}
	return answer
}

func (e *e2eExt) activeID() float64 {
	for _, tab := range e.tabs {
		if active, _ := tab["active"].(bool); active {
			id, _ := tab["id"].(float64)
			return id
		}
	}
	return 0
}

// wireMethods renders frames as "method tab=N" in arrival order, what the
// wire assertions compare against.
func wireMethods(frames []ws.Request) string {
	return strings.Join(wireList(frames), " ")
}

// wireList renders each frame as "method tab=N", in arrival order.
func wireList(frames []ws.Request) []string {
	parts := make([]string, 0, len(frames))
	for _, f := range frames {
		parts = append(parts, fmt.Sprintf("%s tab=%d", f.Method, f.TabID))
	}
	return parts
}

// assertWire fails unless frames is exactly want ("method tab=N" entries, in
// order) — count, method, tab and order all pinned.
func assertWire(t *testing.T, what string, frames []ws.Request, want ...string) {
	t.Helper()
	if got := wireList(frames); !slices.Equal(got, want) {
		t.Errorf("%s: wire = %v, want exactly %v", what, got, want)
	}
}

// frameTabIDs returns the tab ids of every frame of the given method, in
// arrival order.
func frameTabIDs(frames []ws.Request, method string) []int {
	var out []int
	for _, f := range frames {
		if f.Method == method {
			out = append(out, f.TabID)
		}
	}
	return out
}

// mintedTabID extracts the "(new tab N)" id a navigate text reports.
func mintedTabID(t *testing.T, text string) int {
	t.Helper()
	i := strings.Index(text, "(new tab ")
	if i < 0 {
		t.Fatalf("navigate text %q does not report a new tab id", text)
	}
	rest := text[i+len("(new tab "):]
	j := strings.Index(rest, ")")
	if j < 0 {
		t.Fatalf("navigate text %q does not report a new tab id", text)
	}
	id, err := strconv.Atoi(rest[:j])
	if err != nil {
		t.Fatalf("parsing tab id from %q: %v", text, err)
	}
	return id
}

func sameTabIDSet(t *testing.T, what string, got, want []int) {
	t.Helper()
	a := append([]int(nil), got...)
	b := append([]int(nil), want...)
	sort.Ints(a)
	sort.Ints(b)
	if len(a) == 0 && len(b) == 0 {
		return
	}
	if fmt.Sprint(a) != fmt.Sprint(b) {
		t.Errorf("%s: tab ids on the wire = %v, want (as a set) %v", what, got, want)
	}
}

// ---------------------------------------------------------------------------
// The server stack: real MCP server + real HTTP transport + request log
// ---------------------------------------------------------------------------

const e2eToken = "e2e-lease-token-42"

// leaseReq is one HTTP request as it passed the /mcp middleware.
type leaseReq struct {
	verb    string
	session string // Mcp-Session-Id header
	tool    string // tools/call only
	status  int
}

// leaseStack is one full production-shaped deployment under test: a real
// MCP server behind the production Streamable HTTP wiring on one listener.
type leaseStack struct {
	ext     *e2eExt
	hub     *ws.Hub
	srv     *mcp.Server
	ts      *httptest.Server
	cfg     *config.Config
	cfgPath string // config file for the CLI (token + bind)
	// addr is the listener's host:port — the server's bind address, which
	// survives a restart() unchanged — and baseURL the client-facing URL.
	addr    string
	baseURL string

	// originLog mounts the P2-8a session-origin middleware between the auth
	// middleware and the instance, the production order (main.go); only the
	// origin-log e2e suite sets it, so the other suites' stderr keeps
	// exactly the [input_lease] lines their assertions count.
	originLog bool

	// handler is the instance currently serving /mcp. restart() swaps it
	// (with hub and srv) for a fresh one behind the same listener; the
	// serving goroutines read it, hence the atomic pointer.
	handler atomic.Pointer[server.StreamableHTTPServer]

	mu   sync.Mutex
	reqs []leaseReq
	// arrived counts tools/call requests per tool at ARRIVAL (before the
	// handler runs), so a test can wait for a call it knows will block —
	// reqs only records a request once it has completed.
	arrived map[string]int
}

// newLeaseStackWithOriginLog is newLeaseStack with the P2-8a session-origin
// middleware mounted between the auth middleware and the current instance —
// auth.HTTPMiddleware(mcp.LogSessionOrigin(instance), …), the production
// wiring of cmd/server/main.go's startHTTPServer.
func newLeaseStackWithOriginLog(t *testing.T, mode string) *leaseStack {
	t.Helper()
	cfg := config.DefaultConfig()
	cfg.InputLease.Mode = mode
	st := &leaseStack{cfg: cfg, originLog: true, arrived: map[string]int{}}
	st.start(t)
	return st
}

// newLeaseStack builds the stack with config.DefaultConfig() and the given
// input_lease.mode. tweak runs before the server is constructed, so tests
// can adjust any config field (I6 passes its file-loaded config instead).
func newLeaseStack(t *testing.T, mode string) *leaseStack {
	t.Helper()
	cfg := config.DefaultConfig()
	cfg.InputLease.Mode = mode
	return newLeaseStackWithConfig(t, cfg)
}

// clearLeaseEnv blanks every HB_* variable and HERMES_BROWSER_CONFIG for the
// test. config.LoadFrom applies them over the file, so an exported
// HB_SERVER_HTTP_BIND / HB_TOKEN would send the CLI at another server and
// HB_INPUT_LEASE_MODE would flip the mode under test; an empty value is
// "unset" to the config package. The CLI tests in internal/cli do the same.
func clearLeaseEnv(t *testing.T) {
	t.Helper()
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "HB_") || k == "HERMES_BROWSER_CONFIG" {
			t.Setenv(k, "")
		}
	}
}

func newLeaseStackWithConfig(t *testing.T, cfg *config.Config) *leaseStack {
	t.Helper()
	st := &leaseStack{cfg: cfg, arrived: map[string]int{}}
	st.start(t)
	return st
}

// start is the boot sequence every constructor shares: env isolation, the
// first instance behind the listener, the CLI-facing config file and the
// fake extension.
func (st *leaseStack) start(t *testing.T) {
	t.Helper()
	clearLeaseEnv(t)

	// boot builds the instance behind the listener: the hub is created
	// here and handed to mcp.NewServer so the test can attach the fake
	// extension through the real ws.NewClient registration path — the same
	// thing the production /ws endpoint does after auth. The handler is
	// the production wiring (mcp.NewStreamableHTTPHandler).
	st.boot()

	st.ts = httptest.NewServer(st.routes())
	// One cleanup for "the listener of the moment": restart() swaps st.ts, and
	// the clients registered after this point must close (their terminating
	// DELETE) before the listener goes away.
	t.Cleanup(func() { st.ts.Close() })
	t.Cleanup(func() { _ = st.handler.Load().Shutdown(context.Background()) })

	st.addr = st.ts.Listener.Addr().String()
	st.baseURL = st.ts.URL
	host, port, err := splitHostPort(st.addr)
	if err != nil {
		t.Fatalf("test server address: %v", err)
	}
	st.cfgPath = writeE2EConfig(t, e2eToken, host+":"+port)

	st.ext = startE2EExt(t)
	st.connectExt(t)
}

// routes is the /mcp mount in front of the listener: the recording
// middleware (the test's observer — it outlives a restart), the production
// auth middleware, and — when originLog is set, as in the P2-8a suite — the
// session-origin middleware between auth and the instance currently serving,
// the production order of cmd/server/main.go's startHTTPServer.
func (st *leaseStack) routes() http.Handler {
	var inner http.Handler = st
	if st.originLog {
		inner = mcp.LogSessionOrigin(st)
	}
	mux := http.NewServeMux()
	mux.Handle("/mcp", st.recording(auth.HTTPMiddleware(inner, e2eToken)))
	return mux
}

// boot builds a fresh instance (hub + MCP server with its own lease Manager
// + production HTTP handler) and makes it the one serving /mcp.
func (st *leaseStack) boot() {
	st.hub = ws.NewHub(st.cfg)
	st.srv = mcp.NewServer(st.cfg, st.hub)
	st.handler.Store(mcp.NewStreamableHTTPHandler(st.srv))
}

// ServeHTTP hands /mcp to the current instance.
func (st *leaseStack) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	st.handler.Load().ServeHTTP(w, r)
}

// restart models a server process restart at the same bind address, in the
// order a real one happens in:
//
//	STOP   the extension connection drops, the listener closes — every open
//	       HTTP connection to the instance is reset, exactly as when the
//	       process's socket goes away — and the old instance's sessions are
//	       terminated and its sweeper stopped. Nothing of it serves anymore;
//	       its lease Manager, tab state and hub go out of scope with it.
//	START  a brand-new instance (hub, MCP server with an empty lease
//	       Manager, production HTTP handler) comes up on a NEW listener bound
//	       to the SAME address, and the extension reconnects to it.
//
// Client URLs and the CLI's config file stay valid, as for a real restart;
// the test asserts the address really is the same. A client that held an
// idle keep-alive connection to the old listener has to get past the reset
// on its next call, which is the client's transport's business, not the
// lease's.
func (st *leaseStack) restart(t *testing.T) {
	t.Helper()
	oldHandler := st.handler.Load()
	oldServer := st.ts

	// STOP.
	st.ext.dropConn()
	st.waitExtGone(t)
	oldServer.Close()
	_ = oldHandler.Shutdown(context.Background())

	// START on the same address.
	ln, err := net.Listen("tcp", st.addr)
	if err != nil {
		t.Fatalf("the restarted server could not bind its old address %s: %v", st.addr, err)
	}
	fresh := httptest.NewUnstartedServer(st.routes())
	fresh.Listener = ln
	fresh.Start()
	st.ts = fresh // the stack's one listener cleanup closes this one
	if got := st.ts.URL; got != st.baseURL {
		t.Fatalf("the restarted server serves at %q, want the pre-restart URL %q", got, st.baseURL)
	}

	st.boot()
	st.connectExt(t)
}

func splitHostPort(addr string) (string, string, error) {
	i := strings.LastIndex(addr, ":")
	if i < 0 {
		return "", "", fmt.Errorf("no port in %q", addr)
	}
	return addr[:i], addr[i+1:], nil
}

// writeE2EConfig writes the CLI-facing config file: token + http bind and
// nothing else. It never contains an input_lease section, so the CLI's own
// config load (which does not read mode) is unaffected by the test's mode.
func writeE2EConfig(t *testing.T, token, bind string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	yaml := fmt.Sprintf("token: %q\nserver:\n  http:\n    bind: %q\n", token, bind)
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatalf("writing config: %v", err)
	}
	return path
}

// recording logs every /mcp request (method, session header, tool name,
// response status) before handing it on unchanged. tools/call requests are
// counted at arrival too (see leaseStack.arrived).
func (st *leaseStack) recording(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		r.Body = io.NopCloser(bytes.NewReader(body))
		tool := e2eToolCalled(body)
		if tool != "" {
			st.mu.Lock()
			st.arrived[tool]++
			st.mu.Unlock()
		}
		next.ServeHTTP(rec, r)
		st.mu.Lock()
		st.reqs = append(st.reqs, leaseReq{
			verb:    r.Method,
			session: r.Header.Get("Mcp-Session-Id"),
			tool:    tool,
			status:  rec.status,
		})
		st.mu.Unlock()
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

// Flush forwards to the underlying writer when it supports streaming.
// mcp-go type-asserts http.Flusher on the handler chain (GET SSE streams
// and POST→SSE upgrades); without this pass-through the recording
// middleware would answer every GET 405 "Streaming unsupported".
func (r *statusRecorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func e2eToolCalled(body []byte) string {
	var req struct {
		Method string `json:"method"`
		Params struct {
			Name string `json:"name"`
		} `json:"params"`
	}
	if json.Unmarshal(body, &req) != nil || req.Method != "tools/call" {
		return ""
	}
	return req.Params.Name
}

func (st *leaseStack) requests() []leaseReq {
	st.mu.Lock()
	defer st.mu.Unlock()
	return append([]leaseReq(nil), st.reqs...)
}

// toolReqs returns the recorded tools/call requests for one tool.
func (st *leaseStack) toolReqs(tool string) []leaseReq {
	var out []leaseReq
	for _, r := range st.requests() {
		if r.tool == tool {
			out = append(out, r)
		}
	}
	return out
}

// arrivals reports how many tools/call requests naming tool have reached the
// server so far — completed or still being served.
func (st *leaseStack) arrivals(tool string) int {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.arrived[tool]
}

// sessionIDsOf returns the distinct Mcp-Session-Id values the recorded
// tools/call requests of one tool carried ("" included when a call went out
// without one).
func (st *leaseStack) sessionIDsOf(tool string) map[string]bool {
	ids := map[string]bool{}
	for _, r := range st.toolReqs(tool) {
		ids[r.session] = true
	}
	return ids
}

// assertDistinctSessions fails unless the recorded calls of tool carried
// exactly n session ids, none of them empty — the proof that n clients really
// were n separate MCP sessions on the wire.
func (st *leaseStack) assertDistinctSessions(t *testing.T, tool string, n int) {
	t.Helper()
	ids := st.sessionIDsOf(tool)
	if ids[""] || len(ids) != n {
		t.Errorf("the %s calls carried %d distinct Mcp-Session-Id values %v (empty included: %v), want %d non-empty ones", tool, len(ids), ids, ids[""], n)
	}
}

// onlySessionOf returns the single Mcp-Session-Id every recorded call of
// tool carried; what names the caller in the failure message.
func (st *leaseStack) onlySessionOf(t *testing.T, tool, what string) string {
	t.Helper()
	ids := st.sessionIDsOf(tool)
	if len(ids) != 1 || ids[""] {
		t.Fatalf("%s: the %s calls carried session ids %v, want exactly one non-empty id", what, tool, ids)
	}
	for id := range ids {
		return id
	}
	return ""
}

// connectExt dials the fake extension and registers it with the stack's hub
// through ws.NewClient — the production registration path. The registration
// is bounded: the connect hook must run detached, after the hub's lock is
// released, so RegisterClient returning late (or never) is a failure in
// itself rather than a slow test.
func (st *leaseStack) connectExt(t *testing.T) {
	t.Helper()
	// This connection's hook frame is the (so far + 1)-th unlock_tab on the
	// wire: every earlier connection's hook frame has already landed (its
	// connectExt waited for it), so waiting for one more is exactly waiting
	// for THIS registration's hook.
	unlocksSoFar := st.unlockFrameCount()
	conn, _, err := wslib.Dial(context.Background(), "ws"+strings.TrimPrefix(st.ext.srv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial the fake extension: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(wslib.StatusNormalClosure, "") })
	registered := make(chan struct{})
	go func() {
		ws.NewClient(context.Background(), conn, st.hub)
		close(registered)
	}()
	select {
	case <-registered:
	case <-time.After(5 * time.Second):
		t.Fatal("the hub's RegisterClient did not return within 5s: the connect hook must run detached, outside the registration path")
	}

	deadline := time.Now().Add(5 * time.Second)
	for !st.srv.IsExtensionConnected() {
		if time.Now().After(deadline) {
			t.Fatal("the hub never registered the fake extension")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// P2-3's connect hook fires once per registration, in its own detached
	// goroutine, and puts exactly one unlock_tab frame on the wire. Wait for
	// it here so every later frame window in the tests starts after the
	// connect traffic — no assertion ever has to wonder whether the hook's
	// frame already landed.
	st.waitUnlockFrames(t, unlocksSoFar+1)
}

// waitUnlockFrames blocks until at least n unlock_tab frames have been
// recorded since the beginning of the connection history (the connect hook's
// frames accumulate across reconnects). The hook is detached, so without
// this wait its frame could land inside an assertion's window.
func (st *leaseStack) waitUnlockFrames(t *testing.T, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		got := 0
		for _, f := range st.ext.framesSince(0) {
			if f.Method == ws.MethodUnlockTab {
				got++
			}
		}
		if got >= n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("only %d/%d unlock_tab frame(s) arrived (the connect hook never fired?)", got, n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// unlockFrameCount returns the total unlock_tab frames recorded so far.
func (st *leaseStack) unlockFrameCount() int {
	n := 0
	for _, f := range st.ext.framesSince(0) {
		if f.Method == ws.MethodUnlockTab {
			n++
		}
	}
	return n
}

// waitExtGone waits until the hub has dropped the extension (after dropConn).
func (st *leaseStack) waitExtGone(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for st.srv.IsExtensionConnected() {
		if time.Now().After(deadline) {
			t.Fatal("the extension never disconnected")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// ---------------------------------------------------------------------------
// Real MCP client sessions
// ---------------------------------------------------------------------------

// bearerRoundTripper stamps the stack's token on every request the mcp-go
// transport sends (initialize POSTs, tool calls, and the terminating DELETE),
// the same thing internal/cli's bearerTransport does for the CLI.
type bearerRoundTripper struct {
	token string
	base  http.RoundTripper
}

func (b *bearerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	r := req.Clone(req.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return b.base.RoundTrip(r)
}

// dialCounter counts the connections one client's transport dials. A call
// served over the client's idle keep-alive connection dials none; a call
// whose connection went away — because the listener it was attached to was
// closed, i.e. the server really stopped — must dial a new one (the
// transport retries the request on it). It is how I5 tells a real stop from
// a handler swap under a live socket.
type dialCounter struct{ dials atomic.Int64 }

func (d *dialCounter) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	d.dials.Add(1)
	var nd net.Dialer
	return nd.DialContext(ctx, network, addr)
}

// newMCPSession opens one real mcp-go client session against the stack's
// URL. Each call yields its own Mcp-Session-Id (asserted by the callers).
func newMCPSession(t *testing.T, st *leaseStack, name string) *mcpclient.Client {
	t.Helper()
	_, c := st.newObservedSession(t, name)
	return c
}

// newObservedSession is newMCPSession for a client whose connection dials
// the test wants to count (restart, I5).
func (st *leaseStack) newObservedSession(t *testing.T, name string) (*dialCounter, *mcpclient.Client) {
	t.Helper()
	// baseURL, not st.ts.URL: a client must keep talking to the address it
	// was built with, also across a restart() (which rebinds that address).
	d := &dialCounter{}
	c := newMCPSessionAt(t, st.baseURL+"/mcp", name, d)
	return d, c
}

// newMCPSessionAt opens one real mcp-go client session — Start →
// Initialize — against an arbitrary /mcp URL (the stack's, or a stand-in
// server's), authenticated with the e2e token. dials, when non-nil, counts
// the connections the client's transport dials.
func newMCPSessionAt(t *testing.T, url, name string, dials *dialCounter) *mcpclient.Client {
	t.Helper()
	c, err := dialMCPSession(t, url, name, dials)
	if err != nil {
		t.Fatalf("open an MCP session with %s at %s: %v", name, url, err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// dialMCPSession is newMCPSessionAt without the fatality: it drives a real
// mcp-go client through Start → Initialize and reports the client together
// with Initialize's error, so a test can assert on a session that must FAIL
// to come up (I3's unreachable server).
func dialMCPSession(t *testing.T, url, name string, dials *dialCounter) (*mcpclient.Client, error) {
	t.Helper()
	tr := &http.Transport{ResponseHeaderTimeout: 90 * time.Second}
	if dials != nil {
		tr.DialContext = dials.dial
	}
	c, err := mcpclient.NewStreamableHttpClient(url,
		transport.WithHTTPBasicClient(&http.Client{
			// No client-wide timeout: it would also cut a standing GET
			// stream. ResponseHeaderTimeout bounds every request whose
			// answer is expected (the longest is a blocking acquire,
			// capped by max_wait_s).
			Transport: &bearerRoundTripper{
				token: e2eToken,
				base:  tr,
			},
		}),
	)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := c.Start(ctx); err != nil {
		_ = c.Close()
		return nil, err
	}
	initReq := mcplib.InitializeRequest{}
	initReq.Params.ClientInfo = mcplib.Implementation{Name: name, Version: "0"}
	if _, err := c.Initialize(ctx, initReq); err != nil {
		_ = c.Close()
		return nil, err
	}
	return c, nil
}

// e2eCall invokes one tool through the real client and returns the raw
// result. ctx is bounded so a regression can only slow the test, not hang it.
func e2eCall(t *testing.T, c *mcpclient.Client, name string, args map[string]any) *mcplib.CallToolResult {
	t.Helper()
	res, err := e2eTry(t, c, name, args)
	if err != nil {
		t.Fatalf("tools/call %s: %v", name, err)
	}
	return res
}

// e2eTry is e2eCall for a call whose ERROR is the point (I3: what the
// client gets from an old binary).
func e2eTry(t *testing.T, c *mcpclient.Client, name string, args map[string]any) (*mcplib.CallToolResult, error) {
	t.Helper()
	req := mcplib.CallToolRequest{}
	req.Params.Name = name
	req.Params.Arguments = args
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	return c.CallTool(ctx, req)
}

// e2eText joins a result's text entries — the string a client reads.
func e2eText(t *testing.T, res *mcplib.CallToolResult) string {
	t.Helper()
	var parts []string
	for _, c := range res.Content {
		if tc, ok := c.(mcplib.TextContent); ok {
			parts = append(parts, tc.Text)
		}
	}
	return strings.Join(parts, "\n")
}

func e2eJSON(t *testing.T, res *mcplib.CallToolResult) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal([]byte(e2eText(t, res)), &out); err != nil {
		t.Fatalf("tool text is not JSON: %v (%q)", err, e2eText(t, res))
	}
	return out
}

// ---------------------------------------------------------------------------
// Real CLI runs (cli.Run full path, isolated HOME)
// ---------------------------------------------------------------------------

type e2eCLIResult struct {
	code   int
	stdout string
	stderr string
}

// runCLI runs the real CLI (Run full path) with -c pointing at the stack's
// config. The test must have set HOME to a temp dir ONCE up front (e2eHome)
// — the CLI's token files must survive across invocations within a test,
// which is exactly the mixed flow's premise (§3.2).
func (st *leaseStack) runCLI(t *testing.T, args ...string) e2eCLIResult {
	t.Helper()
	if os.Getenv("HOME") == "" {
		t.Fatal("HOME is empty: call e2eHome(t) at the start of the test")
	}
	return st.cli(args...)
}

// cli is runCLI's core: the real CLI (cli.Run full path) with -c pointing at
// the stack's config. Safe to call from another goroutine (no t.Fatal), for
// invocations a test must run concurrently with its own assertions.
func (st *leaseStack) cli(args ...string) e2eCLIResult {
	var out, errOut bytes.Buffer
	code := cli.Run(append([]string{"-c", st.cfgPath}, args...), &out, &errOut)
	return e2eCLIResult{code: code, stdout: out.String(), stderr: errOut.String()}
}

// e2eHome isolates HOME for the whole test: token files land in a temp dir
// and never touch the real home. One call per test — the CLI's token files
// must persist across its invocations within that test. HB_* / config-path
// variables are blanked here too (clearLeaseEnv): the CLI loads its config
// through config.LoadFrom, which applies them over the file.
func e2eHome(t *testing.T) {
	t.Helper()
	clearLeaseEnv(t)
	t.Setenv("HOME", t.TempDir())
}

// tokenFileFor is the CLI's token file path for a holder (0600 file under
// the test HOME).
func tokenFileFor(t *testing.T, holder string) string {
	t.Helper()
	home := os.Getenv("HOME")
	if home == "" {
		t.Fatal("HOME is not set")
	}
	return filepath.Join(home, ".hermes-browser", "lease", holder+".token")
}

func tokenFileExists(t *testing.T, path string) bool {
	t.Helper()
	_, err := os.Stat(path)
	return err == nil
}

// ---------------------------------------------------------------------------
// Server stderr capture (the [input_lease] verdict lines)
// ---------------------------------------------------------------------------

// stderrCapture redirects os.Stderr (the hook's default writer) into a
// regular file for the duration of a test. The hook writes to whatever
// os.Stderr is at the moment of the verdict, and a write to a regular file
// is synchronous: by the time the HTTP handler has answered, the line is on
// the file, and the test reads the file back. Nothing sits between the
// write and the assertion — which is what makes "exactly N lines since the
// call returned" a deterministic statement.
//
// (The first cut used a pipe with a goroutine copying it into a buffer. That
// looks equivalent and is not: the copy is asynchronous, so under load it
// can trail the HTTP response and an assertion sees one line too few — seen
// once in 216 loaded runs of the suite, as a strict rejection that
// "logged 0 lines".)
type stderrCapture struct {
	prev *os.File
	f    *os.File
	path string
}

func captureServerStderr(t *testing.T) *stderrCapture {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "server-stderr-*.log")
	if err != nil {
		t.Fatalf("capture file: %v", err)
	}
	c := &stderrCapture{prev: os.Stderr, f: f, path: f.Name()}
	os.Stderr = f
	t.Cleanup(c.stop)
	return c
}

// stop restores the real stderr. Idempotent (the cleanup and explicit stops
// share it). The capture stays readable afterwards.
func (c *stderrCapture) stop() {
	if c.f == nil {
		return
	}
	os.Stderr = c.prev
	_ = c.f.Close()
	c.f = nil
}

// String is everything written to the captured stderr so far.
func (c *stderrCapture) String() string {
	b, err := os.ReadFile(c.path)
	if err != nil {
		return ""
	}
	return string(b)
}

// ---------------------------------------------------------------------------
// [input_lease] line parsing — an INDEPENDENT implementation of the grammar
// documented at the top of internal/mcp/lease_enforce.go, so a renderer that
// drifts from its own parser cannot pass by agreeing with itself.
// ---------------------------------------------------------------------------

var leaseLogFieldOrder = []string{"mode", "tool", "session", "verdict", "holder", "purpose", "expires_in_s"}

// parseE2ELogLine parses one [input_lease] line per the documented grammar:
// prefix, then exactly seven key=value fields in the documented order, each
// value a bare printable-ASCII token (no space, quote, = or backslash) or a
// JSON string literal.
func parseE2ELogLine(line string) (map[string]string, error) {
	const prefix = "[input_lease] "
	if !strings.HasPrefix(line, prefix) {
		return nil, fmt.Errorf("missing prefix")
	}
	body := line[len(prefix):]
	out := map[string]string{}
	for _, key := range leaseLogFieldOrder {
		tok, rest, ok := cutE2ELogToken(body)
		if !ok {
			return nil, fmt.Errorf("field %s: malformed", key)
		}
		k, v, ok := strings.Cut(tok, "=")
		if !ok || k != key {
			return nil, fmt.Errorf("expected %s, got %q", key, tok)
		}
		if strings.HasPrefix(v, `"`) {
			var s string
			if json.Unmarshal([]byte(v), &s) != nil {
				return nil, fmt.Errorf("field %s: bad JSON literal %q", key, v)
			}
			out[key] = s
		} else {
			if v == "" {
				return nil, fmt.Errorf("field %s: empty value must be quoted", key)
			}
			for i := 0; i < len(v); i++ {
				if ch := v[i]; ch <= ' ' || ch >= 0x7f || ch == '"' || ch == '=' || ch == '\\' {
					return nil, fmt.Errorf("field %s: bare value %q has %q", key, v, ch)
				}
			}
			out[key] = v
		}
		body = rest
	}
	if body != "" {
		return nil, fmt.Errorf("trailing text %q", body)
	}
	return out, nil
}

func cutE2ELogToken(body string) (tok, rest string, ok bool) {
	if body == "" {
		return "", "", false
	}
	i := 0
	for i < len(body) && body[i] != '=' && body[i] != ' ' {
		i++
	}
	if i >= len(body) || body[i] != '=' {
		return "", "", false
	}
	i++
	if i < len(body) && body[i] == '"' {
		for i++; i < len(body) && body[i] != '"'; i++ {
			if body[i] == '\\' {
				i++
			}
		}
		if i >= len(body) {
			return "", "", false
		}
		i++
	} else {
		for i < len(body) && body[i] != ' ' {
			i++
		}
	}
	tok, rest = body[:i], body[i:]
	if rest == "" {
		return tok, "", true
	}
	if rest[0] != ' ' || len(rest) == 1 {
		return "", "", false
	}
	return tok, rest[1:], true
}

// leaseLogLines splits the captured stderr into parsed [input_lease] lines.
func leaseLogLines(t *testing.T, c *stderrCapture) []map[string]string {
	t.Helper()
	var out []map[string]string
	for _, line := range strings.Split(strings.TrimSuffix(c.String(), "\n"), "\n") {
		if line == "" {
			continue
		}
		if !strings.HasPrefix(line, "[input_lease]") {
			continue // other stderr traffic (there should be none, but be strict only about our lines)
		}
		m, err := parseE2ELogLine(line)
		if err != nil {
			t.Fatalf("[input_lease] line does not match the documented format: %v (%q)", err, line)
		}
		out = append(out, m)
	}
	return out
}

// ---------------------------------------------------------------------------
// Common assertions
// ---------------------------------------------------------------------------

// e2eHeldFields matches a complete LEASE_HELD line (error or warning) and
// returns holder, purpose and expires_in_s.
func e2eHeldFields(t *testing.T, what, text, severity string) (holder, purpose string, expires int) {
	t.Helper()
	re := regexp.MustCompile(`^` + severity + ` \[LEASE_HELD\]: holder=(.*) purpose=(.*) expires_in_s=(\d+)$`)
	m := re.FindStringSubmatch(text)
	if m == nil {
		t.Fatalf("%s: text %q is not a %s [LEASE_HELD] line", what, text, severity)
	}
	n, err := strconv.Atoi(m[3])
	if err != nil {
		t.Fatalf("%s: expires_in_s %q: %v", what, m[3], err)
	}
	return m[1], m[2], n
}

// leaseRequiredText is the strict / advisory "nobody holds" text for a tool.
func leaseRequiredText(severity, tool string) string {
	if severity == "Error" {
		return "Error [LEASE_REQUIRED]: acquire the input lease before " + tool
	}
	return "Warning [LEASE_REQUIRED]: the input lease is not held by this session; strict mode would reject " + tool
}

// e2eLogWant is what one parsed [input_lease] line must say: every one of
// the seven fields, expires_in_s as an inclusive range.
type e2eLogWant struct {
	mode, tool, session, verdict, holder, purpose string
	expiresMin, expiresMax                        int
}

// assertLeaseLogLine checks all seven fields of one parsed [input_lease]
// line against want.
func assertLeaseLogLine(t *testing.T, idx int, line map[string]string, want e2eLogWant) {
	t.Helper()
	for k, w := range map[string]string{
		"mode": want.mode, "tool": want.tool, "session": want.session,
		"verdict": want.verdict, "holder": want.holder, "purpose": want.purpose,
	} {
		if line[k] != w {
			t.Errorf("log line %d: %s = %q, want %q (line: %v)", idx, k, line[k], w, line)
		}
	}
	n, err := strconv.Atoi(line["expires_in_s"])
	if err != nil || n < want.expiresMin || n > want.expiresMax {
		t.Errorf("log line %d: expires_in_s = %q, want %d..%d", idx, line["expires_in_s"], want.expiresMin, want.expiresMax)
	}
}

// switchTabOffText is the switch_tab text under off (and for a holder in
// every mode): the echo map of the enforce-free call, spelled out.
const switchTabOffText = "Switched to tab 77\nData: map[echo_method:switch_tab echo_params:map[] echo_tab_id:77]"

// ---------------------------------------------------------------------------
// Scenario 1: two sessions lock different tabs, concurrent get_content
// ---------------------------------------------------------------------------

// TestE2ETwoSessionsLockDifferentTabsConcurrently is the B4 proof over the
// real transport: two REAL MCP sessions (independent Mcp-Session-Id, asserted
// from the request log) lock different tabs, then call get_content without a
// tab_id concurrently. Each wire frame must carry its own session's lock and
// each response must be that tab's content.
func TestE2ETwoSessionsLockDifferentTabsConcurrently(t *testing.T) {
	st := newLeaseStack(t, "off")
	clientA := newMCPSession(t, st, "e2e-lock-A")
	clientB := newMCPSession(t, st, "e2e-lock-B")

	res := e2eCall(t, clientA, "lock_tab", map[string]any{"tab_id": float64(11)})
	if got, want := e2eText(t, res), "Tab locked: 11. All operations are now confined to this tab. new_tab is disabled; navigate loads URLs inside it."; got != want {
		t.Fatalf("A lock_tab text = %q, want %q", got, want)
	}
	res = e2eCall(t, clientB, "lock_tab", map[string]any{"tab_id": float64(22)})
	if got, want := e2eText(t, res), "Tab locked: 22. All operations are now confined to this tab. new_tab is disabled; navigate loads URLs inside it."; got != want {
		t.Fatalf("B lock_tab text = %q, want %q", got, want)
	}

	// The two lock_tab calls must have traveled under two DIFFERENT MCP
	// session ids — the whole point of the per-session state.
	sessions := map[string]bool{}
	for _, r := range st.toolReqs("lock_tab") {
		if r.session == "" {
			t.Errorf("lock_tab request went out without an Mcp-Session-Id")
		}
		sessions[r.session] = true
	}
	if len(sessions) != 2 {
		t.Fatalf("the two clients' lock_tab calls carried %d distinct Mcp-Session-Id values (%v), want 2", len(sessions), sessions)
	}

	before := st.ext.frameCount()
	type outcome struct {
		text string
		err  error
	}
	out := make([]outcome, 2)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i, c := range []*mcpclient.Client{clientA, clientB} {
		wg.Add(1)
		go func(i int, c *mcpclient.Client) {
			defer wg.Done()
			<-start
			req := mcplib.CallToolRequest{}
			req.Params.Name = "get_content"
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			res, err := c.CallTool(ctx, req)
			if err != nil {
				out[i] = outcome{err: err}
				return
			}
			var parts []string
			for _, cc := range res.Content {
				if tc, ok := cc.(mcplib.TextContent); ok {
					parts = append(parts, tc.Text)
				}
			}
			out[i] = outcome{text: strings.Join(parts, "\n")}
		}(i, c)
	}
	close(start)
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("the concurrent get_content calls did not return within 20s")
	}
	for i, o := range out {
		if o.err != nil {
			t.Errorf("get_content[%d] returned an error: %v", i, o.err)
		}
	}
	if out[0].text != "e2e content of tab 11" {
		t.Errorf("A's get_content text = %q, want its own locked tab's content", out[0].text)
	}
	if out[1].text != "e2e content of tab 22" {
		t.Errorf("B's get_content text = %q, want its own locked tab's content", out[1].text)
	}
	sameTabIDSet(t, "concurrent get_content", frameTabIDs(st.ext.framesSince(before), "get_content"), []int{11, 22})
	// …and the concurrent get_content calls rode on the same two sessions.
	st.assertDistinctSessions(t, "get_content", 2)
}

// ---------------------------------------------------------------------------
// Scenario 2: A's unlocked navigate does not move B's tab targeting
// ---------------------------------------------------------------------------

// TestE2EUnlockedNavigateStaysSessionScoped: A (no lock) navigates; that
// must not touch session B's remembered tab, and B's next tab_id-less
// get_content must still hit the tab B itself opened.
func TestE2EUnlockedNavigateStaysSessionScoped(t *testing.T) {
	st := newLeaseStack(t, "off")
	clientA := newMCPSession(t, st, "e2e-nav-A")
	clientB := newMCPSession(t, st, "e2e-nav-B")

	bLast := mintedTabID(t, e2eText(t, e2eCall(t, clientB, "navigate", map[string]any{"url": "https://b.example/1"})))
	aLast := mintedTabID(t, e2eText(t, e2eCall(t, clientA, "navigate", map[string]any{"url": "https://a.example/1"})))
	if aLast == bLast {
		t.Fatalf("the stub minted the same id %d twice", aLast)
	}

	before := st.ext.frameCount()
	res := e2eCall(t, clientB, "get_content", nil)
	if got, want := e2eText(t, res), fmt.Sprintf("e2e content of tab %d", bLast); got != want {
		t.Errorf("B's get_content text = %q, want %q (B's own last tab, not A's %d)", got, want, aLast)
	}
	if got := frameTabIDs(st.ext.framesSince(before), "get_content"); len(got) != 1 || got[0] != bLast {
		t.Errorf("B's get_content hit tab %v on the wire, want [%d]", got, bLast)
	}

	before = st.ext.frameCount()
	res = e2eCall(t, clientA, "get_content", nil)
	if got, want := e2eText(t, res), fmt.Sprintf("e2e content of tab %d", aLast); got != want {
		t.Errorf("A's get_content text = %q, want %q (A's own last tab)", got, want)
	}
	if got := frameTabIDs(st.ext.framesSince(before), "get_content"); len(got) != 1 || got[0] != aLast {
		t.Errorf("A's get_content hit tab %v on the wire, want [%d]", got, aLast)
	}

	// Both navigates and both reads really traveled on two sessions.
	st.assertDistinctSessions(t, "navigate", 2)
	st.assertDistinctSessions(t, "get_content", 2)
}

// ---------------------------------------------------------------------------
// Scenario 3: advisory mode — executed, warned, one parseable log line
// ---------------------------------------------------------------------------

// TestE2EAdvisoryWarnsAndLogs: a non-holder's switch_tab EXECUTES (the frame
// is on the wire), the response text carries the tool's own text plus the
// advisory warning at the end, and the server's stderr gained exactly one
// machine-parseable [input_lease] line per verdict — for another-holder and
// nobody-holds alike.
func TestE2EAdvisoryWarnsAndLogs(t *testing.T) {
	st := newLeaseStack(t, "advisory")
	clientA := newMCPSession(t, st, "e2e-adv-holder")
	clientB := newMCPSession(t, st, "e2e-adv-other")
	logC := captureServerStderr(t)

	acq := e2eJSON(t, e2eCall(t, clientA, "input_lease_acquire",
		map[string]any{"holder": "aws-sso", "purpose": "auth"}))
	if acq["lease_id"] == "" {
		t.Fatalf("acquire returned no lease_id: %v", acq)
	}

	// Someone else holds: execute + Warning [LEASE_HELD] at the end.
	before := st.ext.frameCount()
	res := e2eCall(t, clientB, "switch_tab", map[string]any{"tab_id": float64(77)})
	text := e2eText(t, res)
	if !strings.HasPrefix(text, switchTabOffText) {
		t.Fatalf("advisory switch_tab (other holds) = %q, want the tool's own text %q first", text, switchTabOffText)
	}
	if sep := text[len(switchTabOffText) : len(switchTabOffText)+2]; sep != "\n\n" {
		t.Fatalf("advisory warning separator = %q, want a blank line before the warning", sep)
	}
	holder, purpose, expires := e2eHeldFields(t, "advisory switch_tab (other holds)",
		text[len(switchTabOffText)+2:], "Warning")
	if holder != "aws-sso" || purpose != "auth" {
		t.Errorf("advisory warning names holder=%q purpose=%q, want aws-sso/auth", holder, purpose)
	}
	if expires <= 0 || expires > 120 {
		t.Errorf("advisory warning expires_in_s = %d, want 1..120", expires)
	}
	if got := frameTabIDs(st.ext.framesSince(before), "switch_tab"); len(got) != 1 || got[0] != 77 {
		t.Errorf("advisory switch_tab (other holds) frames = %v, want it executed on tab 77", got)
	}

	// Exactly one [input_lease] line for that verdict, parseable, naming the
	// tool, the CALLING session (B's Mcp-Session-Id) and the current holder.
	lines := leaseLogLines(t, logC)
	if len(lines) != 1 {
		t.Fatalf("after one advisory verdict the log holds %d [input_lease] lines (%v), want exactly 1", len(lines), lines)
	}
	bSession := ""
	for _, r := range st.toolReqs("switch_tab") {
		bSession = r.session
	}
	line := lines[0]
	for k, want := range map[string]string{
		"mode": "advisory", "tool": "switch_tab", "session": bSession,
		"verdict": "warn", "holder": "aws-sso", "purpose": "auth",
	} {
		if line[k] != want {
			t.Errorf("log field %s = %q, want %q (line: %v)", k, line[k], want, line)
		}
	}
	if n, err := strconv.Atoi(line["expires_in_s"]); err != nil || n <= 0 || n > 120 {
		t.Errorf("log expires_in_s = %q, want 1..120", line["expires_in_s"])
	}
	// The holder and the warned caller were two different real sessions.
	if ids := st.sessionIDsOf("input_lease_acquire"); len(ids) != 1 || ids[""] || ids[bSession] {
		t.Fatalf("A's acquire rode on session ids %v while B's switch_tab rode on %q: holder and caller must be different sessions", ids, bSession)
	}

	// Nobody holds after A releases: the warning flips to LEASE_REQUIRED and
	// exactly one further line appears.
	e2eCall(t, clientA, "input_lease_release", nil)
	before = st.ext.frameCount()
	text = e2eText(t, e2eCall(t, clientB, "switch_tab", map[string]any{"tab_id": float64(77)}))
	if !strings.HasPrefix(text, switchTabOffText) {
		t.Errorf("advisory switch_tab (nobody holds) = %q, want the tool's own text first", text)
	}
	want := "Warning [LEASE_REQUIRED]: the input lease is not held by this session; strict mode would reject switch_tab"
	if got := text[len(switchTabOffText):]; got != "\n\n"+want {
		t.Errorf("advisory warning (nobody holds) = %q, want %q", got, "\n\n"+want)
	}
	if got := frameTabIDs(st.ext.framesSince(before), "switch_tab"); len(got) != 1 || got[0] != 77 {
		t.Errorf("advisory switch_tab (nobody holds) frames = %v, want it executed on tab 77", got)
	}
	lines = leaseLogLines(t, logC)
	if len(lines) != 2 {
		t.Fatalf("after both advisory verdicts the log holds %d lines, want exactly 2", len(lines))
	}
	line = lines[1]
	for k, want := range map[string]string{
		"mode": "advisory", "tool": "switch_tab", "session": bSession,
		"verdict": "warn", "holder": "", "purpose": "", "expires_in_s": "0",
	} {
		if line[k] != want {
			t.Errorf("second log line field %s = %q, want %q (line: %v)", k, line[k], want, line)
		}
	}
	logC.stop()
}

// ---------------------------------------------------------------------------
// Scenario 4: strict mode — reject without executing, holder passes
// ---------------------------------------------------------------------------

// TestE2EStrictRejectsNonHolderAndPassesHolder: in strict, a non-holder's
// foreground call returns the §3.6 error text and puts NOTHING for that tool
// on the wire; the holder's identical call succeeds byte-for-byte like off
// with no warning and no [input_lease] line.
func TestE2EStrictRejectsNonHolderAndPassesHolder(t *testing.T) {
	st := newLeaseStack(t, "strict")
	clientA := newMCPSession(t, st, "e2e-strict-holder")
	clientB := newMCPSession(t, st, "e2e-strict-other")
	logC := captureServerStderr(t)

	// Nobody holds: LEASE_REQUIRED, zero tool frames, one reject_required line.
	before := st.ext.frameCount()
	res := e2eCall(t, clientB, "switch_tab", map[string]any{"tab_id": float64(77)})
	if got, want := e2eText(t, res), leaseRequiredText("Error", "switch_tab"); got != want {
		t.Errorf("strict switch_tab (nobody holds) = %q, want %q", got, want)
	}
	if frames := st.ext.framesSince(before); len(frames) != 0 {
		t.Errorf("strict rejection put %v on the wire, want nothing", wireMethods(frames))
	}
	bSession := st.onlySessionOf(t, "switch_tab", "B's rejected switch_tab")
	lines := leaseLogLines(t, logC)
	if len(lines) != 1 {
		t.Fatalf("after one strict rejection the log holds %d [input_lease] lines (%v), want exactly 1", len(lines), lines)
	}
	assertLeaseLogLine(t, 0, lines[0], e2eLogWant{"strict", "switch_tab", bSession, "reject_required", "", "", 0, 0})

	// Unlocked navigate is gated the same way.
	before = st.ext.frameCount()
	res = e2eCall(t, clientB, "navigate", map[string]any{"url": "https://strict.example/"})
	if got, want := e2eText(t, res), leaseRequiredText("Error", "navigate"); got != want {
		t.Errorf("strict navigate (nobody holds) = %q, want %q", got, want)
	}
	if frames := st.ext.framesSince(before); len(frames) != 0 {
		t.Errorf("strict navigate rejection put %v on the wire, want nothing", wireMethods(frames))
	}

	// Someone else holds: LEASE_HELD with the holder's registration.
	e2eCall(t, clientA, "input_lease_acquire", map[string]any{"holder": "aws-sso", "purpose": "auth"})
	if ids := st.sessionIDsOf("input_lease_acquire"); len(ids) != 1 || ids[""] || ids[bSession] {
		t.Fatalf("A's acquire rode on session ids %v (B's is %q): the holder and the caller must be different sessions", ids, bSession)
	}
	before = st.ext.frameCount()
	res = e2eCall(t, clientB, "switch_tab", map[string]any{"tab_id": float64(77)})
	holder, purpose, expires := e2eHeldFields(t, "strict switch_tab (other holds)", e2eText(t, res), "Error")
	if holder != "aws-sso" || purpose != "auth" {
		t.Errorf("strict LEASE_HELD names holder=%q purpose=%q, want aws-sso/auth", holder, purpose)
	}
	if expires <= 0 || expires > 120 {
		t.Errorf("strict LEASE_HELD expires_in_s = %d, want 1..120", expires)
	}
	if frames := st.ext.framesSince(before); len(frames) != 0 {
		t.Errorf("strict LEASE_HELD put %v on the wire, want nothing", wireMethods(frames))
	}
	lines = leaseLogLines(t, logC)
	if len(lines) != 3 {
		t.Fatalf("after two rejections + the navigate one, the log holds %d lines, want 3", len(lines))
	}
	// All three lines, field by field: the caller's session, the right
	// tool, and the verdict that matches the rejection the client saw.
	assertLeaseLogLine(t, 1, lines[1], e2eLogWant{"strict", "navigate", bSession, "reject_required", "", "", 0, 0})
	assertLeaseLogLine(t, 2, lines[2], e2eLogWant{"strict", "switch_tab", bSession, "reject", "aws-sso", "auth", 1, 120})

	// The holder's own call passes silently: byte-for-byte the off text, no
	// warning, no further log line, one switch_tab frame.
	before = st.ext.frameCount()
	logLen := len(leaseLogLines(t, logC))
	res = e2eCall(t, clientA, "switch_tab", map[string]any{"tab_id": float64(77)})
	if got, want := e2eText(t, res), switchTabOffText; got != want {
		t.Errorf("holder's switch_tab = %q, want %q (byte-for-byte off)", got, want)
	}
	if got := frameTabIDs(st.ext.framesSince(before), "switch_tab"); len(got) != 1 || got[0] != 77 {
		t.Errorf("holder's switch_tab frames = %v, want [77]", got)
	}
	if got := len(leaseLogLines(t, logC)); got != logLen {
		t.Errorf("the holder's call added %d [input_lease] lines, want 0", got-logLen)
	}
	// The two switch_tab callers were two sessions, and the log's session=
	// named the non-holder each time.
	st.assertDistinctSessions(t, "switch_tab", 2)
	logC.stop()
}

// ---------------------------------------------------------------------------
// Scenario 5: strict never rejects background / read-only / lock tools
// ---------------------------------------------------------------------------

// e2eNonForegroundTools is the strict-immune set, one entry per tool with the
// arguments to call it with and a matcher for the text that proves EXECUTION
// (not a lease rejection). lock_tab/unlock_tab and the lease tools are here
// too: the hook must never even see them.
type e2eToolCase struct {
	tool   string
	args   map[string]any
	verify func(t *testing.T, text string)
}

func e2eNonForegroundTools() []e2eToolCase {
	isJSON := func(t *testing.T, text string) {
		var m map[string]any
		if json.Unmarshal([]byte(text), &m) != nil {
			t.Fatalf("text %q is not the lease tool's JSON", text)
		}
	}
	return []e2eToolCase{
		{"get_content", nil, func(t *testing.T, s string) {
			if s != "e2e content of tab 55" { // active-tab fallback: 55
				t.Fatalf("get_content = %q", s)
			}
		}},
		{"execute_js", map[string]any{"expression": "1+1"}, func(t *testing.T, s string) {
			if !strings.Contains(s, "echo_method") {
				t.Fatalf("execute_js = %q, want the extension's echo", s)
			}
		}},
		{"get_field_state", map[string]any{"selector": "#f"}, func(t *testing.T, s string) {
			if !strings.Contains(s, "echo_method") {
				t.Fatalf("get_field_state = %q, want the extension's echo", s)
			}
		}},
		{"wait_for", map[string]any{"selector": "#w"}, func(t *testing.T, s string) {
			if want := "Element '#w' is now visible"; s != want {
				t.Fatalf("wait_for = %q, want %q", s, want)
			}
		}},
		{"click", map[string]any{"selector": "#btn"}, func(t *testing.T, s string) {
			if want := "Clicked element: #btn"; s != want {
				t.Fatalf("click = %q, want %q", s, want)
			}
		}},
		{"type", map[string]any{"selector": "#in", "text": "hi"}, func(t *testing.T, s string) {
			if want := "Typed 2 characters into #in"; s != want {
				t.Fatalf("type = %q, want %q", s, want)
			}
		}},
		{"hover", map[string]any{"selector": "#h"}, func(t *testing.T, s string) {
			if want := "Hovered over: #h"; s != want {
				t.Fatalf("hover = %q, want %q", s, want)
			}
		}},
		{"scroll", nil, func(t *testing.T, s string) {
			if want := "Scrolled down by one_page"; s != want {
				t.Fatalf("scroll = %q, want %q", s, want)
			}
		}},
		{"select_option", map[string]any{"selector": "#s", "value": "v"}, func(t *testing.T, s string) {
			if want := "Selected option in: #s"; s != want {
				t.Fatalf("select_option = %q, want %q", s, want)
			}
		}},
		{"resync_input", map[string]any{"selector": "#r"}, func(t *testing.T, s string) {
			if !strings.Contains(s, "echo_method") {
				t.Fatalf("resync_input = %q, want the extension's echo", s)
			}
		}},
		{"screenshot", nil, func(t *testing.T, s string) {
			if want := "Screenshot captured"; s != want {
				t.Fatalf("screenshot text = %q, want %q", s, want)
			}
		}},
		{"list_tabs", nil, func(t *testing.T, s string) {
			if !strings.HasPrefix(s, "Tabs:") || !strings.Contains(s, "Visible") {
				t.Fatalf("list_tabs = %q, want the tab list", s)
			}
		}},
		{"get_cookies", nil, func(t *testing.T, s string) {
			if !strings.HasPrefix(s, "Cookies:") {
				t.Fatalf("get_cookies = %q", s)
			}
		}},
		{"lock_tab", map[string]any{"tab_id": float64(31)}, func(t *testing.T, s string) {
			if want := "Tab locked: 31. All operations are now confined to this tab. new_tab is disabled; navigate loads URLs inside it."; s != want {
				t.Fatalf("lock_tab = %q, want %q", s, want)
			}
		}},
		{"unlock_tab", nil, func(t *testing.T, s string) {
			if want := "Tab unlocked (was 31). navigate opens new tabs again."; s != want {
				t.Fatalf("unlock_tab = %q, want %q", s, want)
			}
		}},
		{"input_lease_status", nil, isJSON},
	}
}

// TestE2EStrictNeverRejectsNonForegroundTools is invariant I1 end to end:
// under strict, every background-channel tool, every read-only tool,
// lock_tab / unlock_tab and input_lease_status execute normally for a
// non-holder — nobody holds and someone else holds alike — and the server's
// stderr gains ZERO [input_lease] lines for all of it. The wire shows one
// command frame per cable tool: executed, not just unlogged.
func TestE2EStrictNeverRejectsNonForegroundTools(t *testing.T) {
	for _, identity := range []string{"nobody-holds", "other-holds"} {
		t.Run(identity, func(t *testing.T) {
			st := newLeaseStack(t, "strict")
			client := newMCPSession(t, st, "e2e-bg-"+identity)
			logC := captureServerStderr(t)

			if identity == "other-holds" {
				holder := newMCPSession(t, st, "e2e-bg-holder-"+identity)
				e2eCall(t, holder, "input_lease_acquire", map[string]any{"holder": "aws-sso", "purpose": "auth"})
			}

			before := st.ext.frameCount()
			for _, tc := range e2eNonForegroundTools() {
				text := e2eText(t, e2eCall(t, client, tc.tool, tc.args))
				if strings.Contains(text, "LEASE_HELD") || strings.Contains(text, "LEASE_REQUIRED") {
					t.Errorf("%s was rejected by the lease hook under strict: %q", tc.tool, text)
				}
				tc.verify(t, text)
			}
			// The non-holder's calls all came from ONE session, and under
			// other-holds it was not the holder's.
			caller := st.onlySessionOf(t, "get_content", "the non-holder's get_content")
			if identity == "other-holds" {
				if ids := st.sessionIDsOf("input_lease_acquire"); len(ids) != 1 || ids[""] || ids[caller] {
					t.Fatalf("the holder's acquire rode on %v while the non-holder's calls rode on %q", ids, caller)
				}
			}
			// One command frame per cable tool (list_tabs extras from the
			// active-tab fallback are a different method and checked in the
			// counts of the tools that need it). lock_tab / unlock_tab are
			// excluded: whether they sync a frame to the extension is P2-3's
			// concern, not the hook's.
			frames := st.ext.framesSince(before)
			counts := map[string]int{}
			for _, f := range frames {
				counts[f.Method]++
			}
			for _, tc := range e2eNonForegroundTools() {
				switch tc.tool {
				case "lock_tab", "unlock_tab", "input_lease_status":
					continue
				case "list_tabs":
					// Every tab-less call's active-tab fallback also sends
					// one list_tabs frame, so its count is >= its own call.
					if counts[tc.tool] < 1 {
						t.Errorf("list_tabs put %d frame(s) on the wire, want >=1", counts[tc.tool])
					}
				default:
					if counts[tc.tool] != 1 {
						t.Errorf("%s put %d frame(s) on the wire (%v), want exactly 1 — executed, not rejected", tc.tool, counts[tc.tool], counts)
					}
				}
			}
			if lines := leaseLogLines(t, logC); len(lines) != 0 {
				t.Errorf("strict logged %v for non-foreground traffic, want zero [input_lease] lines", lines)
			}
			logC.stop()
		})
	}
}

// ---------------------------------------------------------------------------
// Scenario 6: the §3.2 mixed flow and the pure-CLI reverse control
// ---------------------------------------------------------------------------

// TestE2EMixedFlowMCPAcquireCLIAdoptExecRelease is §3.2's mixed flow over the
// real transport, strict mode: MCP session A acquires (session-bound), the
// CLI adopts the lease_id into a local token, A's switch_tab passes the
// strict hook, the CLI's exec really runs a command (renewing by token on the
// way), and A's release frees the lease. A bad lease_id must be refused by
// adopt before anything is written.
func TestE2EMixedFlowMCPAcquireCLIAdoptExecRelease(t *testing.T) {
	e2eHome(t)
	st := newLeaseStack(t, "strict")
	clientA := newMCPSession(t, st, "e2e-mixed-A")
	clientB := newMCPSession(t, st, "e2e-mixed-B")
	logC := captureServerStderr(t)

	// Step 1: MCP acquire — the response carries the lease_id (§3.3).
	acq := e2eJSON(t, e2eCall(t, clientA, "input_lease_acquire",
		map[string]any{"holder": "gemini-e2e", "purpose": "mixed-flow"}))
	leaseID, _ := acq["lease_id"].(string)
	if leaseID == "" {
		t.Fatalf("acquire returned no lease_id: %v", acq)
	}
	// A's session: the one the acquire rode on (identity checks below).
	aSession := st.onlySessionOf(t, "input_lease_acquire", "A's acquire")

	// Adopt must refuse a lease_id that is not the current lease, before any
	// token file appears (the guard the mutation "adopt does not verify"
	// must fail against).
	res := st.runCLI(t, "adopt", "--holder", "gemini-e2e", "--lease-id", "0123456789abcdef0123456789abcdef")
	if res.code != 1 {
		t.Errorf("adopt with a wrong lease_id = exit %d, want 1 (stderr %q)", res.code, res.stderr)
	}
	if !strings.Contains(res.stderr, "adopt failed: lease_id is not the current lease (holder=gemini-e2e)") {
		t.Errorf("adopt with a wrong lease_id printed %q, want the not-the-current-lease reason", res.stderr)
	}
	if tokenFileExists(t, tokenFileFor(t, "gemini-e2e")) {
		t.Error("a refused adopt wrote a token file")
	}

	// The real lease_id under the WRONG holder name is refused too (§3.2:
	// adopt registers the lease under <h> only when <h> is its holder) —
	// before any token file appears, under either name.
	res = st.runCLI(t, "adopt", "--holder", "gemini-e2e-ghost", "--lease-id", leaseID)
	if want := `lease: adopt failed: lease holder is "gemini-e2e", want "gemini-e2e-ghost"` + "\n"; res.code != 1 || res.stderr != want {
		t.Errorf("adopt with the wrong --holder = exit %d, stderr %q, want exit 1 and %q", res.code, res.stderr, want)
	}
	if tokenFileExists(t, tokenFileFor(t, "gemini-e2e-ghost")) || tokenFileExists(t, tokenFileFor(t, "gemini-e2e")) {
		t.Error("an adopt refused for the holder name wrote a token file")
	}

	// Step 2: CLI adopt with the real lease_id.
	res = st.runCLI(t, "adopt", "--holder", "gemini-e2e", "--lease-id", leaseID)
	if res.code != 0 {
		t.Fatalf("adopt = exit %d, stdout %q, stderr %q", res.code, res.stdout, res.stderr)
	}
	if !strings.Contains(res.stdout, "adopted: holder=gemini-e2e") {
		t.Errorf("adopt stdout = %q, want the adopted line", res.stdout)
	}
	tokenPath := tokenFileFor(t, "gemini-e2e")
	if !tokenFileExists(t, tokenPath) {
		t.Fatal("adopt did not write the token file")
	}
	if raw, err := os.ReadFile(tokenPath); err != nil || string(raw) != leaseID {
		t.Errorf("token file = %q (err %v), want the adopted lease_id %q", raw, err, leaseID)
	}

	// Step 3: the session-bound holder passes the strict hook.
	before := st.ext.frameCount()
	logLen := len(leaseLogLines(t, logC))
	text := e2eText(t, e2eCall(t, clientA, "switch_tab", map[string]any{"tab_id": float64(77)}))
	if got, want := text, switchTabOffText; got != want {
		t.Errorf("A's switch_tab after adopt = %q, want %q (not rejected, no warning)", got, want)
	}
	if got := frameTabIDs(st.ext.framesSince(before), "switch_tab"); len(got) != 1 || got[0] != 77 {
		t.Errorf("A's switch_tab frames = %v, want [77]", got)
	}
	if got := len(leaseLogLines(t, logC)); got != logLen {
		t.Errorf("the holder's switch_tab logged %d lines, want 0", got-logLen)
	}

	// Step 4: CLI exec really runs the command (renewing by token first).
	res = st.runCLI(t, "exec", "--holder", "gemini-e2e", "--", "sh", "-c", "echo e2e-exec-ran")
	if res.code != 0 {
		t.Fatalf("exec = exit %d, stdout %q, stderr %q", res.code, res.stdout, res.stderr)
	}
	if !strings.Contains(res.stdout, "e2e-exec-ran") {
		t.Errorf("exec stdout = %q, want the command's output", res.stdout)
	}
	// Exactly one renew: the one by token BEFORE the command (the command is
	// instant, so the in-command renewal at ttl/3 — 40s here — never fires).
	renews := st.toolReqs("input_lease_renew")
	if len(renews) != 1 {
		t.Errorf("exec made %d input_lease_renew call(s), want exactly the one before the command", len(renews))
	}
	for _, r := range renews {
		if r.session == "" || r.session == aSession {
			t.Errorf("exec's renew rode on session %q, want a CLI session distinct from A's", r.session)
		}
	}

	// Step 5: MCP release; the strict hook then rejects B again (control).
	rel := e2eJSON(t, e2eCall(t, clientA, "input_lease_release", nil))
	if rel["released"] != true {
		t.Errorf("release = %v, want released:true", rel)
	}
	text = e2eText(t, e2eCall(t, clientB, "switch_tab", map[string]any{"tab_id": float64(77)}))
	if want := "Error [LEASE_REQUIRED]: acquire the input lease before switch_tab"; text != want {
		t.Errorf("B's switch_tab after the release = %q, want %q", text, want)
	}

	// Identity separation: the CLI's sessions are different MCP sessions from
	// A's, and A's session is the one the acquire/release rode on.
	cliSessions := map[string]bool{}
	for _, tool := range []string{"input_lease_status", "input_lease_renew"} {
		for _, r := range st.toolReqs(tool) {
			if r.session != aSession {
				cliSessions[r.session] = true
			}
		}
	}
	if len(cliSessions) == 0 {
		t.Error("no CLI session observed in the request log — the CLI never reached the server")
	}
	if _, ok := cliSessions[aSession]; ok {
		t.Errorf("the CLI's calls rode on A's session %q — identity separation broken", aSession)
	}
	if cliSessions[""] {
		t.Error("a CLI call went out without an Mcp-Session-Id")
	}
	// Every CLI invocation opens its own session: the four adopt/exec
	// invocations so far must have ridden on four distinct ones.
	if len(cliSessions) != 4 {
		t.Errorf("the CLI's 4 invocations rode on %d distinct sessions %v, want one per invocation", len(cliSessions), cliSessions)
	}
	for _, tool := range []string{"input_lease_acquire", "input_lease_release"} {
		st.assertDistinctSessions(t, tool, 1)
	}
	logC.stop()
}

// TestE2EPureCLILeaseGatesMCPSessions is the reverse control for §3.2: a
// lease taken purely by the CLI has NO session identity (owner_session=""),
// so by session comparison every MCP session is a non-holder — switch_tab is
// rejected in strict (nothing on the wire) and warned in advisory. After the
// CLI releases, strict rejects with LEASE_REQUIRED again.
func TestE2EPureCLILeaseGatesMCPSessions(t *testing.T) {
	e2eHome(t)
	t.Run("strict", func(t *testing.T) {
		st := newLeaseStack(t, "strict")
		clientB := newMCPSession(t, st, "e2e-pure-B")
		logC := captureServerStderr(t)

		res := st.runCLI(t, "acquire", "--holder", "cli-holder", "--purpose", "cli-run")
		if res.code != 0 {
			t.Fatalf("CLI acquire = exit %d, stdout %q, stderr %q", res.code, res.stdout, res.stderr)
		}
		if !tokenFileExists(t, tokenFileFor(t, "cli-holder")) {
			t.Fatal("CLI acquire did not write the token file")
		}

		before := st.ext.frameCount()
		text := e2eText(t, e2eCall(t, clientB, "switch_tab", map[string]any{"tab_id": float64(77)}))
		holder, purpose, expires := e2eHeldFields(t, "strict switch_tab vs CLI lease", text, "Error")
		if holder != "cli-holder" || purpose != "cli-run" {
			t.Errorf("LEASE_HELD names holder=%q purpose=%q, want cli-holder/cli-run", holder, purpose)
		}
		if expires <= 0 || expires > 120 {
			t.Errorf("LEASE_HELD expires_in_s = %d, want 1..120", expires)
		}
		if frames := st.ext.framesSince(before); len(frames) != 0 {
			t.Errorf("strict rejection vs a CLI lease put %v on the wire, want nothing", wireMethods(frames))
		}
		lines := leaseLogLines(t, logC)
		if len(lines) != 1 || lines[0]["verdict"] != "reject" || lines[0]["holder"] != "cli-holder" {
			t.Fatalf("log = %v, want exactly one reject line naming cli-holder", lines)
		}
		// The CLI's lease and the rejected MCP caller are two identities on
		// the wire: the acquire rode on a CLI session that is not B's.
		acqSession := st.onlySessionOf(t, "input_lease_acquire", "the CLI acquire")
		bSession := st.onlySessionOf(t, "switch_tab", "B's switch_tab")
		if acqSession == bSession {
			t.Fatalf("the CLI's acquire and B's switch_tab rode on the same session %q", acqSession)
		}

		// status from an MCP session: the CLI lease is held but NOT the
		// caller's (session comparison can never match a token identity).
		stt := e2eJSON(t, e2eCall(t, clientB, "input_lease_status", nil))
		if stt["held"] != true || stt["holder"] != "cli-holder" || stt["owner_is_caller"] != false {
			t.Errorf("status from an MCP session = %v, want held by cli-holder with owner_is_caller=false", stt)
		}

		res = st.runCLI(t, "release", "--holder", "cli-holder")
		if res.code != 0 {
			t.Fatalf("CLI release = exit %d, stderr %q", res.code, res.stderr)
		}
		if tokenFileExists(t, tokenFileFor(t, "cli-holder")) {
			t.Error("release left the token file behind")
		}
		// Every CLI invocation is its own MCP session (§3.2): the release
		// that just worked rode on a session OTHER than the acquire's — it
		// was the saved token, not a session identity, that authorized it.
		if ids := st.sessionIDsOf("input_lease_release"); len(ids) != 1 || ids[""] || ids[acqSession] {
			t.Fatalf("the CLI's release rode on session ids %v; want one new session, distinct from the acquire's %q", ids, acqSession)
		}
		text = e2eText(t, e2eCall(t, clientB, "switch_tab", map[string]any{"tab_id": float64(77)}))
		if want := "Error [LEASE_REQUIRED]: acquire the input lease before switch_tab"; text != want {
			t.Errorf("switch_tab after the CLI release = %q, want %q", text, want)
		}
		logC.stop()
	})

	t.Run("advisory", func(t *testing.T) {
		st := newLeaseStack(t, "advisory")
		clientB := newMCPSession(t, st, "e2e-pure-B-adv")
		logC := captureServerStderr(t)

		res := st.runCLI(t, "acquire", "--holder", "cli-holder2", "--purpose", "p2")
		if res.code != 0 {
			t.Fatalf("CLI acquire = exit %d, stderr %q", res.code, res.stderr)
		}
		before := st.ext.frameCount()
		text := e2eText(t, e2eCall(t, clientB, "switch_tab", map[string]any{"tab_id": float64(77)}))
		if !strings.HasPrefix(text, switchTabOffText) {
			t.Fatalf("advisory switch_tab = %q, want the tool's own text first", text)
		}
		if sep := text[len(switchTabOffText) : len(switchTabOffText)+2]; sep != "\n\n" {
			t.Fatalf("advisory warning separator = %q, want a blank line before the warning", sep)
		}
		holder, purpose, _ := e2eHeldFields(t, "advisory switch_tab vs CLI lease", text[len(switchTabOffText)+2:], "Warning")
		if holder != "cli-holder2" || purpose != "p2" {
			t.Errorf("warning names holder=%q purpose=%q, want cli-holder2/p2", holder, purpose)
		}
		if got := frameTabIDs(st.ext.framesSince(before), "switch_tab"); len(got) != 1 || got[0] != 77 {
			t.Errorf("advisory switch_tab frames = %v, want it executed on tab 77", got)
		}
		lines := leaseLogLines(t, logC)
		if len(lines) != 1 || lines[0]["verdict"] != "warn" || lines[0]["holder"] != "cli-holder2" {
			t.Errorf("advisory log = %v, want exactly one warn line naming cli-holder2", lines)
		}
		logC.stop()
	})
}

// ---------------------------------------------------------------------------
// Scenario 7: the session-less caller never reaches the server on the wire
// ---------------------------------------------------------------------------

// TestE2ESessionlessToolsCallIsRejectedOnTheWire: on the REAL transport, a
// tools/call without an Mcp-Session-Id is refused by mcp-go with 404 before
// any handler runs — the request log shows the 404 and no tool frame reaches
// the extension. The in-process fallback behavior (an empty session id
// sharing one tab-state entry) is therefore unreachable end to end; it is
// pinned by TestSessionlessCallersShareOneTabState in package mcp and must
// not be re-implemented here.
func TestE2ESessionlessToolsCallIsRejectedOnTheWire(t *testing.T) {
	st := newLeaseStack(t, "off")

	body := `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"switch_tab","arguments":{"tab_id":77}}}`
	req, err := http.NewRequest(http.MethodPost, st.ts.URL+"/mcp", strings.NewReader(body))
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+e2eToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	// Deliberately NO Mcp-Session-Id header.

	before := st.ext.frameCount()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	defer resp.Body.Close()
	drain, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("session-less tools/call status = %d (body %q), want 404", resp.StatusCode, drain)
	}
	if frames := st.ext.framesSince(before); len(frames) != 0 {
		t.Errorf("the rejected call put %v on the extension wire, want nothing", wireMethods(frames))
	}
	var matched bool
	for _, r := range st.requests() {
		if r.verb == http.MethodPost && r.session == "" && r.status == http.StatusNotFound {
			matched = true
		}
	}
	if !matched {
		t.Errorf("the request log has no session-less POST answered 404: %+v", st.requests())
	}

	// Control: an initialize POST legitimately carries no session header and
	// must succeed — the 404 above is about a session-less tools/call, not
	// about a missing header per se.
	initBody := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"e2e-probe","version":"0"}}}`
	req2, _ := http.NewRequest(http.MethodPost, st.ts.URL+"/mcp", strings.NewReader(initBody))
	req2.Header.Set("Authorization", "Bearer "+e2eToken)
	req2.Header.Set("Content-Type", "application/json")
	req2.Header.Set("Accept", "application/json, text/event-stream")
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatalf("initialize POST: %v", err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Errorf("initialize without a session header = %d, want 200 (sessions are born this way)", resp2.StatusCode)
	}
	if got := resp2.Header.Get("Mcp-Session-Id"); got == "" {
		t.Error("initialize response carries no Mcp-Session-Id")
	}
}

// ---------------------------------------------------------------------------
// Scenario 8: a locked tab that disappears, over the P2-3 base
// ---------------------------------------------------------------------------

// doomedLock starts a fresh stack (mode off) and a fresh session that locks
// tab 22, then registers tab 22 with the stub as a present, inactive tab.
func doomedLock(t *testing.T, session string) (*leaseStack, *mcpclient.Client) {
	t.Helper()
	st := newLeaseStack(t, "off")
	client := newMCPSession(t, st, session)
	if got, want := e2eText(t, e2eCall(t, client, "lock_tab", map[string]any{"tab_id": float64(22)})), lockText(22); got != want {
		t.Fatalf("lock_tab = %q, want %q", got, want)
	}
	st.ext.addTab(22, false, "Doomed", "https://doomed.example/")
	return st, client
}

// assertGoneCall makes one tab-less get_content by a session whose lock is on
// the vanished tab 22 and asserts what the caller and the wire see: this
// call's error (code), the command routed to 22, and — unless code is one of
// the definite no-such-tab verdicts — the server's list_tabs verification
// right behind it.
func assertGoneCall(t *testing.T, st *leaseStack, client *mcpclient.Client, code string, verified bool) {
	t.Helper()
	before := st.ext.frameCount()
	if got, want := e2eText(t, e2eCall(t, client, "get_content", nil)), "Error ["+code+"]: Tab 22 is gone"; got != want {
		t.Fatalf("get_content after the tab vanished = %q, want %q (the caller sees this call's error)", got, want)
	}
	want := []string{"get_content tab=22"}
	if verified {
		want = append(want, "list_tabs tab=0")
	}
	assertWire(t, "the vanished-tab call", st.ext.framesSince(before), want...)
}

// TestE2ELockedTabDisappears drives P2-3's locked-tab-closed flow end to end
// (its DoD: "锁定 tab 被关闭后该会话下一次操作不再指向失效 tab") over every
// verdict of releaseLockIfTabGone:
//
//   - the session's lock confines it to the tab while the tab exists;
//   - when the extension makes the tab disappear, the caller still sees THAT
//     call's error and sendCmd releases the session's lock behind it —
//     TAB_CLOSED is not a definite verdict, so the release is verified by one
//     list_tabs round trip, visible on the wire;
//   - the next tab-less call no longer targets the vanished tab: the
//     session's own last tab if it has one, else the active tab;
//   - the release touches neither the last tab nor another session's lock on
//     the same tab, survives a failed verification (fail-safe: the lock
//     stays), needs no round trip for a definite no-such-tab code, and does
//     not happen while the tab is still listed;
//   - the extension (re)connect hook clears the extension's legacy lock with
//     exactly ONE unlock_tab frame per (re)connect, and nothing else ever
//     sends lock-class frames (TestE2ELockToolCallsCostNoWireFrames).
func TestE2ELockedTabDisappears(t *testing.T) {
	t.Run("no last tab: the next call falls back to the active tab", func(t *testing.T) {
		st, client := doomedLock(t, "e2e-gone-A")

		// The connect hook fired for the initial connection (connectExt
		// waited for it): exactly one unlock_tab so far.
		if got := st.unlockFrameCount(); got != 1 {
			t.Fatalf("after the initial connect the wire holds %d unlock_tab frame(s), want exactly 1 (the P2-3 legacy-lock cleanup)", got)
		}

		// While the tab exists the lock confines the session.
		before := st.ext.frameCount()
		if got, want := e2eText(t, e2eCall(t, client, "get_content", nil)), "e2e content of tab 22"; got != want {
			t.Fatalf("get_content while the tab exists = %q, want %q (the lock confines the session)", got, want)
		}
		assertWire(t, "get_content under the lock", st.ext.framesSince(before), "get_content tab=22")

		// The extension makes the tab disappear: gone from list_tabs and
		// answering TAB_CLOSED for anything routed to it.
		st.ext.removeTab(22)
		assertGoneCall(t, st, client, ws.ErrCodeTabClosed, true)

		// The NEXT tab-less call no longer targets the vanished tab: with
		// no lock and no last tab it falls back to list_tabs' active tab.
		before = st.ext.frameCount()
		if got, want := e2eText(t, e2eCall(t, client, "get_content", nil)), "e2e content of tab 55"; got != want {
			t.Errorf("the next tab-less call = %q, want %q — the lock must be released once the tab is gone", got, want)
		}
		assertWire(t, "the next tab-less call", st.ext.framesSince(before), "list_tabs tab=0", "get_content tab=55")

		// Extension (re)connect: drop the connection, let the hub
		// unregister it, dial again. The hook fires once per registration,
		// and connectExt returns only once this reconnect's own unlock_tab
		// frame has landed. Then a settle window for the NEGATIVE half of
		// the assertion — "no second frame": a spurious frame would be
		// asynchronous (a second hook goroutine), so it can only be given
		// time to show itself; its absence cannot be awaited.
		unlocksBefore := st.unlockFrameCount()
		st.ext.dropConn()
		st.waitExtGone(t)
		st.connectExt(t) // returns after the reconnect hook's unlock_tab
		deadline := time.Now().Add(500 * time.Millisecond)
		for time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
		}
		if got := st.unlockFrameCount(); got != unlocksBefore+1 {
			t.Errorf("%d unlock_tab frame(s) crossed the reconnect (%d total), want exactly one more (one per (re)connect)", got-unlocksBefore, got)
		}

		// The reconnected extension serves the session again; the lock
		// stays released, so the call still falls back to the active tab.
		before = st.ext.frameCount()
		if got, want := e2eText(t, e2eCall(t, client, "get_content", nil)), "e2e content of tab 55"; got != want {
			t.Errorf("get_content after the reconnect = %q, want %q (still no lock)", got, want)
		}
		assertWire(t, "get_content after the reconnect", st.ext.framesSince(before), "list_tabs tab=0", "get_content tab=55")

		if st.ext.connectionCount() < 2 {
			t.Errorf("the fake extension saw %d connection(s), want >=2 (the reconnect really happened)", st.ext.connectionCount())
		}
	})

	t.Run("the last tab survives the release", func(t *testing.T) {
		st := newLeaseStack(t, "off")
		b := newMCPSession(t, st, "e2e-gone-last-B")
		a := newMCPSession(t, st, "e2e-gone-last-A")
		// B remembers its own new tab; A's later navigate makes A's tab the
		// active one, so "B's last tab" and "the active tab" differ.
		bLast := mintedTabID(t, e2eText(t, e2eCall(t, b, "navigate", map[string]any{"url": "https://b.example/"})))
		aLast := mintedTabID(t, e2eText(t, e2eCall(t, a, "navigate", map[string]any{"url": "https://a.example/"})))
		if aLast == bLast {
			t.Fatalf("the stub minted the same id %d twice", aLast)
		}
		if got, want := e2eText(t, e2eCall(t, b, "lock_tab", map[string]any{"tab_id": float64(22)})), lockText(22); got != want {
			t.Fatalf("lock_tab = %q, want %q", got, want)
		}
		st.ext.addTab(22, false, "Doomed", "https://doomed.example/")
		// The lock wins over the remembered tab.
		before := st.ext.frameCount()
		if got, want := e2eText(t, e2eCall(t, b, "get_content", nil)), "e2e content of tab 22"; got != want {
			t.Fatalf("get_content under the lock = %q, want %q", got, want)
		}
		assertWire(t, "get_content under the lock", st.ext.framesSince(before), "get_content tab=22")

		st.ext.removeTab(22)
		assertGoneCall(t, st, b, ws.ErrCodeTabClosed, true)
		// The lock is gone, the last tab is not: the next call targets B's
		// own last tab — not the active tab, which is A's.
		before = st.ext.frameCount()
		if got, want := e2eText(t, e2eCall(t, b, "get_content", nil)), fmt.Sprintf("e2e content of tab %d", bLast); got != want {
			t.Errorf("the next tab-less call = %q, want %q (the last tab must survive the release)", got, want)
		}
		assertWire(t, "the next tab-less call", st.ext.framesSince(before), fmt.Sprintf("get_content tab=%d", bLast))
		st.assertDistinctSessions(t, "navigate", 2)
	})

	t.Run("another session's lock on the same tab survives", func(t *testing.T) {
		st := newLeaseStack(t, "off")
		a := newMCPSession(t, st, "e2e-gone-shared-A")
		b := newMCPSession(t, st, "e2e-gone-shared-B")
		for _, c := range []*mcpclient.Client{a, b} {
			if got, want := e2eText(t, e2eCall(t, c, "lock_tab", map[string]any{"tab_id": float64(22)})), lockText(22); got != want {
				t.Fatalf("lock_tab = %q, want %q", got, want)
			}
		}
		st.assertDistinctSessions(t, "lock_tab", 2)
		st.ext.addTab(22, false, "Doomed", "https://doomed.example/")
		st.ext.removeTab(22)

		// A's failing call releases A's lock only.
		assertGoneCall(t, st, a, ws.ErrCodeTabClosed, true)
		// B's lock was not touched by it: B's call is still routed to 22
		// and runs its own verification — that is what releases B.
		assertGoneCall(t, st, b, ws.ErrCodeTabClosed, true)
		// Both released now: both fall back to the active tab.
		for i, c := range []*mcpclient.Client{a, b} {
			before := st.ext.frameCount()
			if got, want := e2eText(t, e2eCall(t, c, "get_content", nil)), "e2e content of tab 55"; got != want {
				t.Errorf("session %d's next call = %q, want %q", i, got, want)
			}
			assertWire(t, "session next call", st.ext.framesSince(before), "list_tabs tab=0", "get_content tab=55")
		}
	})

	t.Run("a failed verification keeps the lock", func(t *testing.T) {
		st, client := doomedLock(t, "e2e-gone-verify")
		st.ext.removeTab(22)
		st.ext.setListTabsError(true) // the verifier itself is down

		assertGoneCall(t, st, client, ws.ErrCodeTabClosed, true) // verification attempted and failed
		assertGoneCall(t, st, client, ws.ErrCodeTabClosed, true) // fail-safe: still locked, still routed to 22, verified again

		st.ext.setListTabsError(false)
		assertGoneCall(t, st, client, ws.ErrCodeTabClosed, true) // now verified: released behind this call
		before := st.ext.frameCount()
		if got, want := e2eText(t, e2eCall(t, client, "get_content", nil)), "e2e content of tab 55"; got != want {
			t.Errorf("the next tab-less call = %q, want %q (released once the verification could run)", got, want)
		}
		assertWire(t, "the next tab-less call", st.ext.framesSince(before), "list_tabs tab=0", "get_content tab=55")
	})

	t.Run("a definite no-such-tab code releases without a round trip", func(t *testing.T) {
		st, client := doomedLock(t, "e2e-gone-definite")
		st.ext.vanishTab(22, ws.ErrCodeTabNotFound)
		assertGoneCall(t, st, client, ws.ErrCodeTabNotFound, false) // no list_tabs: the code settles it
		before := st.ext.frameCount()
		if got, want := e2eText(t, e2eCall(t, client, "get_content", nil)), "e2e content of tab 55"; got != want {
			t.Errorf("the next tab-less call = %q, want %q", got, want)
		}
		assertWire(t, "the next tab-less call", st.ext.framesSince(before), "list_tabs tab=0", "get_content tab=55")
	})

	t.Run("a tab still listed keeps the lock", func(t *testing.T) {
		st, client := doomedLock(t, "e2e-gone-kept")
		// The tab is still there; this command fails. Verified present →
		// the lock stays, and the next call is routed to 22 again.
		st.ext.breakTab(22, ws.ErrCodeTimeout)
		for i := 0; i < 2; i++ {
			before := st.ext.frameCount()
			if got, want := e2eText(t, e2eCall(t, client, "get_content", nil)), "Error [TIMEOUT]: Tab 22 is not answering"; got != want {
				t.Fatalf("get_content on a listed but failing tab (call %d) = %q, want %q", i, got, want)
			}
			assertWire(t, "listed-but-failing tab call", st.ext.framesSince(before), "get_content tab=22", "list_tabs tab=0")
		}
		// The lock still confines the session once the tab answers again.
		st.ext.repairTab(22)
		before := st.ext.frameCount()
		if got, want := e2eText(t, e2eCall(t, client, "get_content", nil)), "e2e content of tab 22"; got != want {
			t.Errorf("get_content after the tab recovered = %q, want %q (the lock was never released)", got, want)
		}
		assertWire(t, "get_content after recovery", st.ext.framesSince(before), "get_content tab=22")
	})
}

// TestE2ELockToolCallsCostNoWireFrames pins P2-3's other half end to end:
// lock_tab / unlock_tab no longer tell the extension anything (its lock is
// legacy), and a tab_id-less lock_tab resolves the visible tab server-side
// with ONE list_tabs round trip. The texts are unchanged from pre-P2-3.
func TestE2ELockToolCallsCostNoWireFrames(t *testing.T) {
	st := newLeaseStack(t, "off")
	client := newMCPSession(t, st, "e2e-lockwire")

	before := st.ext.frameCount()
	res := e2eCall(t, client, "lock_tab", map[string]any{"tab_id": float64(31)})
	if got, want := e2eText(t, res), "Tab locked: 31. All operations are now confined to this tab. new_tab is disabled; navigate loads URLs inside it."; got != want {
		t.Fatalf("lock_tab text = %q, want %q", got, want)
	}
	if frames := st.ext.framesSince(before); len(frames) != 0 {
		t.Errorf("lock_tab put %s on the wire, want nothing (the extension is not told about locks)", wireMethods(frames))
	}

	// The lock is fully server-side: it confines the session anyway.
	before = st.ext.frameCount()
	if got, want := e2eText(t, e2eCall(t, client, "get_content", nil)), "e2e content of tab 31"; got != want {
		t.Fatalf("get_content under the server-side lock = %q, want %q", got, want)
	}
	if got := frameTabIDs(st.ext.framesSince(before), "get_content"); len(got) != 1 || got[0] != 31 {
		t.Fatalf("get_content hit %v, want [31]", got)
	}

	// unlock_tab: no wire frame either.
	before = st.ext.frameCount()
	res = e2eCall(t, client, "unlock_tab", nil)
	if got, want := e2eText(t, res), "Tab unlocked (was 31). navigate opens new tabs again."; got != want {
		t.Fatalf("unlock_tab text = %q, want %q", got, want)
	}
	if frames := st.ext.framesSince(before); len(frames) != 0 {
		t.Errorf("unlock_tab put %s on the wire, want nothing", wireMethods(frames))
	}

	// A tab_id-less lock_tab resolves the visible tab from ONE list_tabs.
	before = st.ext.frameCount()
	res = e2eCall(t, client, "lock_tab", nil)
	if got, want := e2eText(t, res), "Tab locked: 55 (Visible — https://visible.example/). All operations are now confined to this tab. new_tab is disabled; navigate loads URLs inside it."; got != want {
		t.Fatalf("tab-less lock_tab text = %q, want %q", got, want)
	}
	frames := st.ext.framesSince(before)
	if len(frames) != 1 || frames[0].Method != ws.MethodListTabs || frames[0].TabID != 0 {
		t.Fatalf("tab-less lock_tab wire = %s, want exactly one list_tabs", wireMethods(frames))
	}
	before = st.ext.frameCount()
	if got, want := e2eText(t, e2eCall(t, client, "get_content", nil)), "e2e content of tab 55"; got != want {
		t.Fatalf("get_content under the resolved lock = %q, want %q", got, want)
	}
	if got := frameTabIDs(st.ext.framesSince(before), "get_content"); len(got) != 1 || got[0] != 55 {
		t.Fatalf("get_content hit %v, want [55]", got)
	}
}
