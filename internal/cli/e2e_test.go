// End-to-end tests through the production code path — no session seam.
// Run → openSession → loadConfig → dialSession → the real mcp-go client,
// against an in-process server built along cmd/server/main.go's lines
// (mcp.NewServer → server.NewStreamableHTTPServer → auth.HTTPMiddleware on
// /mcp), minus production's 24h session-idle sweeper — see newE2EServer.
// They pin what unit tests with a scripted session cannot see:
// what the real client does with a real old binary, a real 401 / 403, a
// real refused port and a real timeout (docs/PLAN-INPUT-LEASE.md §3.7 /
// I3), and what it leaves behind on the server — one MCP session per CLI
// invocation must be terminated by Close, not leaked (the DELETE has to
// carry the Bearer credential through the auth middleware).
//
// The broader CLI integration scenarios are P1-9; this file only covers
// the audit surface of P1-8.
package cli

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
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ety001/hermes-browser/internal/auth"
	"github.com/ety001/hermes-browser/internal/config"
	"github.com/ety001/hermes-browser/internal/mcp"
	"github.com/ety001/hermes-browser/internal/ws"
	mcpclient "github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// e2eToken is a throwaway credential; the config file carries it so
// LoadFrom never generates ~/.hermes-browser/.token.
const e2eToken = "e2e-fake-token-7f3a"

// e2eRequest is one HTTP request as it passed through the server's
// middleware: what the CLI actually put on the wire.
type e2eRequest struct {
	method  string
	hasAuth bool   // carried an Authorization header
	authOK  bool   // ...carrying the configured Bearer token
	session string // Mcp-Session-Id request header
	status  int    // response status
	tool    string // tools/call only: the tool named in the request body
}

// e2eServer is a production-shaped MCP endpoint plus observability.
type e2eServer struct {
	ts       *httptest.Server
	cfgPath  string // a config file whose server.http.bind points at ts
	sessions *countingSessionManager
	mu       sync.Mutex
	reqs     []e2eRequest
}

// countingSessionManager is the observability hook for session leaks: it
// wraps the default StatelessGeneratingSessionIdManager behaviour and
// counts the server's own session calls. mcp-go's handlePost generates an
// ID for every initialize and registers the session right after; its
// handleDelete calls Terminate and then removes everything the session
// owned. With no idle sweeper configured (this server, like production,
// configures none) generated − terminated is therefore the number of
// sessions still registered on the server.
type countingSessionManager struct {
	server.StatelessGeneratingSessionIdManager
	generated  atomic.Int64
	terminated atomic.Int64
}

func (m *countingSessionManager) Generate() string {
	m.generated.Add(1)
	return m.StatelessGeneratingSessionIdManager.Generate()
}

func (m *countingSessionManager) Terminate(sessionID string) (bool, error) {
	m.terminated.Add(1)
	return m.StatelessGeneratingSessionIdManager.Terminate(sessionID)
}

func (m *countingSessionManager) live() (generated, terminated, live int64) {
	g, t := m.generated.Load(), m.terminated.Load()
	return g, t, g - t
}

// statusRecorder captures the status the handler writes.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

// newE2EServer builds the endpoint. With full=true it is the real
// hermes-browser tool set (mcp.NewServer); with full=false it stands in
// for an OLD binary: a real mcp-go server that registers browser tools
// but none of the input_lease ones.
func newE2EServer(t *testing.T, full bool) *e2eServer {
	t.Helper()

	var mcpS *server.MCPServer
	if full {
		cfg := config.DefaultConfig()
		mcpS = mcp.NewServer(cfg, ws.NewHub(cfg)).MCPServer()
	} else {
		old := server.NewMCPServer("hermes-browser", "0.0.0-old")
		old.AddTool(mcplib.NewTool("screenshot"),
			func(_ context.Context, _ mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
				return mcplib.NewToolResultText("ok"), nil
			})
		mcpS = old
	}

	s := &e2eServer{sessions: &countingSessionManager{}}
	// Deliberately no WithSessionIdleTTL (production runs a 24h one via
	// mcp.NewStreamableHTTPHandler, P1-9b): here nothing may reclaim a
	// session the client fails to terminate, so a leak stays countable
	// instead of disappearing a day later. A 24h TTL would not change
	// these tests either way; the sweeper itself is pinned in
	// internal/mcp (session_idle_test.go) and cmd/server.
	h := server.NewStreamableHTTPServer(mcpS, server.WithSessionIdManager(s.sessions))
	mux := http.NewServeMux()
	mux.Handle("/mcp", s.recording(auth.HTTPMiddleware(h, e2eToken)))
	s.ts = httptest.NewServer(mux)
	t.Cleanup(s.ts.Close)

	host, port, err := net.SplitHostPort(s.ts.Listener.Addr().String())
	if err != nil {
		t.Fatalf("test server address: %v", err)
	}
	s.cfgPath = configPointingAt(t, net.JoinHostPort(host, port))
	return s
}

// recording logs every request before handing it to next. The request
// body is buffered (and handed on unchanged) so a tools/call can be
// attributed to the tool it named.
func (s *e2eServer) recording(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		r.Body = io.NopCloser(bytes.NewReader(body))
		next.ServeHTTP(rec, r)
		s.mu.Lock()
		s.reqs = append(s.reqs, e2eRequest{
			method:  r.Method,
			hasAuth: r.Header.Get("Authorization") != "",
			authOK:  r.Header.Get("Authorization") == "Bearer "+e2eToken,
			session: r.Header.Get("Mcp-Session-Id"),
			status:  rec.status,
			tool:    toolCalled(body),
		})
		s.mu.Unlock()
	})
}

// toolCalled returns the tool a JSON-RPC tools/call request names, "" for
// every other request.
func toolCalled(body []byte) string {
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

// toolCalls returns every logged tools/call of that tool.
func (s *e2eServer) toolCalls(name string) []e2eRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []e2eRequest
	for _, r := range s.reqs {
		if r.tool == name {
			out = append(out, r)
		}
	}
	return out
}

// requests returns the log so far.
func (s *e2eServer) requests() []e2eRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]e2eRequest(nil), s.reqs...)
}

// of filters the log by method.
func of(reqs []e2eRequest, method string) []e2eRequest {
	var out []e2eRequest
	for _, r := range reqs {
		if r.method == method {
			out = append(out, r)
		}
	}
	return out
}

// cliResult is one CLI invocation's outcome.
type cliResult struct {
	code   int
	stdout string
	stderr string
}

// runCLI runs the real CLI (no seams) with -c pointing at the test
// server's config.
func (s *e2eServer) runCLI(t *testing.T, args ...string) cliResult {
	t.Helper()
	return runWithConfig(t, s.cfgPath, args...)
}

// e2eHome isolates HOME (token files, no real ~/.hermes-browser).
func e2eHome(t *testing.T) {
	t.Helper()
	withTempHome(t)
}

// unauthedWrap returns a handler that rejects everything with status.
func unauthedWrap(status int) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":"no"}`, status)
	})
}

// plainTextWrap answers every request with status and a non-JSON body —
// what a reverse proxy or a crashed upstream actually sends for a 5xx.
func plainTextWrap(status int, body string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, body, status)
	})
}

// closedPortAddr returns a 127.0.0.1 host:port nothing listens on.
func closedPortAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := l.Addr().String()
	l.Close()
	return addr
}

// configPointingAt writes a config whose server.http.bind is bind and
// returns its path. The token is in the file, so config.LoadFrom never
// generates ~/.hermes-browser/.token.
func configPointingAt(t *testing.T, bind string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	yaml := fmt.Sprintf("token: %q\nserver:\n  http:\n    bind: %q\n", e2eToken, bind)
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatalf("writing config: %v", err)
	}
	return path
}

// runWithConfig runs the real CLI with an explicit -c path.
func runWithConfig(t *testing.T, cfgPath string, args ...string) cliResult {
	t.Helper()
	var out, errOut bytes.Buffer
	code := Run(append([]string{"-c", cfgPath}, args...), &out, &errOut)
	return cliResult{code: code, stdout: out.String(), stderr: errOut.String()}
}

// newBareClient is an mcp-go client shaped like the CLI before the
// credential was moved onto every request: the Bearer header goes through
// WithHTTPHeaders, which the transport stamps on POSTs only.
func newBareClient(t *testing.T, url string) *mcpclient.Client {
	t.Helper()
	c, err := mcpclient.NewStreamableHttpClient(url,
		transport.WithHTTPHeaders(map[string]string{"Authorization": "Bearer " + e2eToken}),
		transport.WithHTTPTimeout(10*time.Second))
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	return c
}

// TestE2EOldBinaryDegrades is the §3.7 rule against a real old binary:
// initialize succeeds (every binary speaks it), the input_lease_* call
// answers -32602 "tool '…' not found", and every subcommand must take
// the degradation path — WARN on stderr, exit 0, and exec runs the
// command with the command's own exit code.
func TestE2EOldBinaryDegrades(t *testing.T) {
	e2eHome(t)
	s := newE2EServer(t, false)

	res := s.runCLI(t, "status")
	if res.code != ExitOK || !strings.Contains(res.stderr, degradedWarn) {
		t.Errorf("status against an old binary = exit %d, stderr %q; want exit 0 + WARN", res.code, res.stderr)
	}

	res = s.runCLI(t, "acquire", "--holder", "h")
	if res.code != ExitOK || !strings.Contains(res.stderr, degradedWarn) {
		t.Errorf("acquire against an old binary = exit %d, stderr %q; want exit 0 + WARN", res.code, res.stderr)
	}
	if _, ok, _ := loadLeaseToken("h"); ok {
		t.Error("degraded acquire wrote a token file")
	}

	res = s.runCLI(t, "adopt", "--holder", "h", "--lease-id", "x")
	if res.code != ExitOK || !strings.Contains(res.stderr, degradedWarn) {
		t.Errorf("adopt against an old binary = exit %d, stderr %q; want exit 0 + WARN", res.code, res.stderr)
	}
	if _, ok, _ := loadLeaseToken("h"); ok {
		t.Error("degraded adopt wrote a token file")
	}

	res = s.runCLI(t, "release", "--holder", "h")
	if res.code != ExitOK || !strings.Contains(res.stderr, degradedWarn) {
		t.Errorf("release against an old binary = exit %d, stderr %q; want exit 0 + WARN", res.code, res.stderr)
	}

	marker := filepath.Join(t.TempDir(), "ran")
	res = s.runCLI(t, "exec", "--holder", "h", "--", "sh", "-c", "echo ran > "+marker+"; exit 7")
	if res.code != 7 {
		t.Errorf("exec against an old binary = exit %d, stderr %q; want the command's own 7", res.code, res.stderr)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("degraded exec did not run the command: %v", err)
	}
	if !strings.Contains(res.stderr, degradedWarn) {
		t.Errorf("degraded exec stderr = %q, want the WARN line", res.stderr)
	}

	// Sessions the CLI opened against the old binary are terminated too
	// (that binary's DELETE handling is the same mcp-go code).
	if _, _, live := s.sessions.live(); live != 0 {
		t.Errorf("%d session(s) left on the old-binary server", live)
	}
}

// TestE2EAuthFailureDoesNotDegrade: a real 401 is a configuration
// problem — exit 1, no WARN, and exec must not run the command.
func TestE2EAuthFailureDoesNotDegrade(t *testing.T) {
	e2eHome(t)
	ts := httptest.NewServer(unauthedWrap(http.StatusUnauthorized))
	defer ts.Close()
	cfgPath := configPointingAt(t, ts.Listener.Addr().String())

	res := runWithConfig(t, cfgPath, "status")
	if res.code != ExitErr {
		t.Errorf("status against a 401 server = exit %d, want 1", res.code)
	}
	if strings.Contains(res.stderr, degradedWarn) {
		t.Errorf("401 printed the degradation WARN: %q", res.stderr)
	}

	marker := filepath.Join(t.TempDir(), "ran")
	res = runWithConfig(t, cfgPath, "exec", "--holder", "h", "--", "touch", marker)
	if res.code != ExitErr {
		t.Errorf("exec against a 401 server = exit %d, want 1", res.code)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("command ran despite the 401")
	}
}

// TestE2EForbiddenDoesNotDegrade: 403 behaves like 401 — surfaced, never
// degraded. (On the initialize POST mcp-go folds every 4xx into
// ErrLegacySSEServer, so the CLI's text mentions a legacy server; the
// verdict is what matters.)
func TestE2EForbiddenDoesNotDegrade(t *testing.T) {
	e2eHome(t)
	ts := httptest.NewServer(unauthedWrap(http.StatusForbidden))
	defer ts.Close()
	cfgPath := configPointingAt(t, ts.Listener.Addr().String())

	res := runWithConfig(t, cfgPath, "status")
	if res.code != ExitErr {
		t.Errorf("status against a 403 server = exit %d, want 1", res.code)
	}
	if strings.Contains(res.stderr, degradedWarn) {
		t.Errorf("403 printed the degradation WARN: %q", res.stderr)
	}
	res = runWithConfig(t, cfgPath, "exec", "--holder", "h", "--", "true")
	if res.code != ExitErr {
		t.Errorf("exec against a 403 server = exit %d, want 1", res.code)
	}
}

// TestE2EUnreachableDegrades: a refused port is the other degradation
// class — WARN, exit 0, exec runs.
func TestE2EUnreachableDegrades(t *testing.T) {
	e2eHome(t)
	cfgPath := configPointingAt(t, closedPortAddr(t))

	res := runWithConfig(t, cfgPath, "status")
	if res.code != ExitOK || !strings.Contains(res.stderr, degradedWarn) {
		t.Errorf("status against a closed port = exit %d, stderr %q; want exit 0 + WARN", res.code, res.stderr)
	}
	res = runWithConfig(t, cfgPath, "exec", "--holder", "h", "--", "sh", "-c", "exit 5")
	if res.code != 5 {
		t.Errorf("exec against a closed port = exit %d, want the command's own 5", res.code)
	}
}

// TestE2EHTTPTimeoutDoesNotDegrade: a server that accepts the connection
// and never answers is NOT "unreachable" — the client's timeout must
// surface as a hard error, not as a silent lease-less run.
func TestE2EHTTPTimeoutDoesNotDegrade(t *testing.T) {
	e2eHome(t)
	ts := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		// Drain the body first: net/http only watches the connection
		// for a client that gave up once the handler has consumed it.
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done() // hang until the client gives up
	}))
	defer ts.Close()
	cfgPath := configPointingAt(t, ts.Listener.Addr().String())
	// The production timeout is max_wait_s + 60s; the test only shrinks
	// it, the decision path is the production one.
	prev := httpTimeout
	httpTimeout = func(*config.Config) time.Duration { return 300 * time.Millisecond }
	t.Cleanup(func() { httpTimeout = prev })

	res := runWithConfig(t, cfgPath, "status")
	if res.code != ExitErr {
		t.Errorf("status against a hanging server = exit %d, want 1", res.code)
	}
	if strings.Contains(res.stderr, degradedWarn) {
		t.Errorf("a timeout printed the degradation WARN: %q", res.stderr)
	}
	marker := filepath.Join(t.TempDir(), "ran")
	res = runWithConfig(t, cfgPath, "exec", "--holder", "h", "--", "touch", marker)
	if res.code != ExitErr {
		t.Errorf("exec against a hanging server = exit %d, want 1", res.code)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("command ran although the lease could not be verified")
	}
}

// TestE2EServerErrorDoesNotDegrade: a 5xx is a server problem, not a
// lease-less world — exit 1. (Non-JSON body, so the client sees the
// transport's "request failed with status 500" text.)
func TestE2EServerErrorDoesNotDegrade(t *testing.T) {
	e2eHome(t)
	ts := httptest.NewServer(plainTextWrap(http.StatusInternalServerError, "upstream crashed"))
	defer ts.Close()
	cfgPath := configPointingAt(t, ts.Listener.Addr().String())

	res := runWithConfig(t, cfgPath, "status")
	if res.code != ExitErr {
		t.Errorf("status against a 500 server = exit %d, want 1", res.code)
	}
	if strings.Contains(res.stderr, degradedWarn) {
		t.Errorf("a 500 printed the degradation WARN: %q", res.stderr)
	}
}

// TestE2ESessionsAreTerminated is the session-leak regression test. The
// CLI opens one MCP session per invocation; every session it opened must
// be gone from the server when the command returns — the DELETE Close()
// sends carries the Bearer credential and gets 200 from the server. With
// the credential missing, the auth middleware answers the DELETE with
// 401, mcp-go never calls Terminate, and (no idle sweeper configured)
// the session stays registered for the life of the server process.
func TestE2ESessionsAreTerminated(t *testing.T) {
	e2eHome(t)
	s := newE2EServer(t, true)

	res := s.runCLI(t, "status")
	if res.code != ExitOK || strings.TrimSpace(res.stdout) != "held: false\nholder: \npurpose: \nacquired_at: \nexpires_in_s: 0\nowner_is_caller: false" {
		t.Fatalf("status = exit %d, stdout %q, stderr %q", res.code, res.stdout, res.stderr)
	}
	res = s.runCLI(t, "acquire", "--holder", "h")
	if res.code != ExitOK {
		t.Fatalf("acquire = exit %d, stderr %q", res.code, res.stderr)
	}
	res = s.runCLI(t, "status")
	if !strings.Contains(res.stdout, "held: true") || !strings.Contains(res.stdout, "holder: h") {
		t.Fatalf("status after acquire = %q, stderr %q", res.stdout, res.stderr)
	}
	res = s.runCLI(t, "exec", "--holder", "h", "--", "true")
	if res.code != ExitOK {
		t.Fatalf("exec = exit %d, stderr %q", res.code, res.stderr)
	}
	res = s.runCLI(t, "release", "--holder", "h")
	if res.code != ExitOK {
		t.Fatalf("release = exit %d, stderr %q", res.code, res.stderr)
	}
	res = s.runCLI(t, "release", "--force")
	if !strings.Contains(res.stdout, "no lease is currently held") || res.code != ExitOK {
		t.Fatalf("release --force = exit %d, stdout %q, stderr %q", res.code, res.stdout, res.stderr)
	}

	// Six invocations, six sessions — one initialize each — and all six
	// terminated: nothing left on the server.
	g, term, live := s.sessions.live()
	if g != 6 || term != 6 || live != 0 {
		t.Errorf("sessions on the server after 6 CLI invocations: generated=%d terminated=%d live=%d; want 6/6/0", g, term, live)
	}

	// The wire-level evidence: every request the CLI sent carried the
	// Bearer credential — the terminating DELETE included — and no
	// request was rejected by the auth middleware.
	for _, r := range s.requests() {
		if !r.authOK {
			t.Errorf("%s request (session %q) went out without the Bearer credential; got status %d", r.method, r.session, r.status)
		}
		if r.status == http.StatusUnauthorized || r.status == http.StatusForbidden {
			t.Errorf("%s request was rejected with %d", r.method, r.status)
		}
	}
	deletes := of(s.requests(), http.MethodDelete)
	if len(deletes) != 6 {
		t.Fatalf("the CLI sent %d session-terminating DELETE requests, want 6 (one per invocation)", len(deletes))
	}
	for _, d := range deletes {
		if d.session == "" || d.status != http.StatusOK {
			t.Errorf("DELETE = session %q status %d; want a session id and 200", d.session, d.status)
		}
	}
}

// TestE2EDeleteWithoutCredentialIsRejected documents the other half of
// the leak: this is what a client that does not stamp the credential on
// its DELETE gets — 401 from the middleware, and the session stays.
func TestE2EDeleteWithoutCredentialIsRejected(t *testing.T) {
	e2eHome(t)
	s := newE2EServer(t, true)

	c := newBareClient(t, s.ts.URL+"/mcp")
	defer c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := c.Start(ctx); err != nil {
		t.Fatalf("start: %v", err)
	}
	initReq := mcplib.InitializeRequest{}
	initReq.Params.ClientInfo = mcplib.Implementation{Name: "bare", Version: "0"}
	if _, err := c.Initialize(ctx, initReq); err != nil {
		t.Fatalf("initialize: %v", err)
	}
	c.Close()
	if _, term, live := s.sessions.live(); term != 0 || live != 1 {
		t.Errorf("after Close without the credential on the DELETE: terminated=%d live=%d; want 0/1 (the leak)", term, live)
	}
	deletes := of(s.requests(), http.MethodDelete)
	if len(deletes) != 1 || deletes[0].hasAuth || deletes[0].status != http.StatusUnauthorized {
		t.Errorf("DELETE = %+v; want one unauthenticated DELETE answered with 401", deletes)
	}
	// Control: the POSTs of the same client did carry it.
	posts := of(s.requests(), http.MethodPost)
	if len(posts) == 0 {
		t.Fatal("no POST recorded")
	}
	for _, p := range posts {
		if !p.authOK {
			t.Errorf("POST went out without the credential: %+v", p)
		}
	}
}
