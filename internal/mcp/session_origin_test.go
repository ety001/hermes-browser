package mcp

// P2-8a (docs/PLAN-INPUT-LEASE.md §11.4): tests for the session-origin log
// middleware (session_origin.go). Everything here drives the middleware
// directly through httptest with a stub downstream handler, and watches the
// lines the middleware wrote to ITS stderr — os.Stderr redirected into a
// regular temp file, the same capture discipline the e2e layer documents
// (a pipe + goroutine copy is deliberately NOT used: its copy is
// asynchronous and trails the response under load).
//
// What each test proves:
//
//   - TestSessionOriginLogsInitialize — one authenticated, clientInfo-carrying
//     initialize logs exactly one line with the four fields bare and in
//     order, the id taken from the RESPONSE header, and the downstream
//     handler receives the request body byte-for-byte with a restored
//     ContentLength.
//   - TestSessionOriginQuotesNonBareValues — a name with spaces, quotes,
//     `=`, a newline and non-ASCII is written as one JSON string literal on
//     one physical line; empty values are quoted "".
//   - TestSessionOriginTruncatesLongFields — client / version / id are cut
//     to 64 runes + "…", a non host:port RemoteAddr to 64 bytes.
//   - TestSessionOriginSkipsNonInitialize — tools/call, notifications, GET,
//     DELETE, non-JSON and clientInfo-less initializes log nothing, and every
//     POST's downstream handler still reads the original body bytes.
//   - TestSessionOriginOverCapBodyPassesThroughUnlogged — a body beyond the
//     cap logs nothing and reaches the downstream handler whole.
//   - TestSessionOriginSessionIDSource — response header wins; without a
//     response header the request header is used; with neither, nothing is
//     logged (no id="" line).
//   - TestSessionOriginLogsOnErrorStatus — a downstream error status with a
//     session header still logs one line and the status passes through.
//   - TestSessionOriginDoesNotSwallowDownstreamPanic — the panic escapes the
//     middleware for net/http's connection-level recovery; nothing is logged
//     on the panic path.
//   - TestSessionOriginConcurrentInitializesDoNotInterleave — N concurrent
//     initializes produce N complete, parseable lines, one per session.
//
// The production wiring (inside the auth middleware, on the real transport)
// is pinned by cmd/server/main_test.go and the e2e layer's origin-log stack.

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/mark3labs/mcp-go/server"
)

// ---------------------------------------------------------------------------
// os.Stderr capture (the middleware's default writer)
// ---------------------------------------------------------------------------

// originStderrCapture redirects os.Stderr into a regular file for the
// duration of a test. The middleware resolves os.Stderr at the moment of
// the write, and a write to a regular file is synchronous: by the time
// ServeHTTP has returned, the line is on the file. (Same rationale as the
// e2e layer's captureServerStderr — no pipe + goroutine copy.)
type originStderrCapture struct {
	prev *os.File
	f    *os.File
	path string
}

func captureOriginStderr(t *testing.T) *originStderrCapture {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "origin-stderr-*.log")
	if err != nil {
		t.Fatalf("capture file: %v", err)
	}
	c := &originStderrCapture{prev: os.Stderr, f: f, path: f.Name()}
	os.Stderr = f
	t.Cleanup(c.stop)
	return c
}

// stop restores the real stderr. Idempotent. The capture stays readable
// afterwards.
func (c *originStderrCapture) stop() {
	if c.f == nil {
		return
	}
	os.Stderr = c.prev
	_ = c.f.Close()
	c.f = nil
}

// String is everything written to the captured stderr so far.
func (c *originStderrCapture) String() string {
	b, err := os.ReadFile(c.path)
	if err != nil {
		return ""
	}
	return string(b)
}

// originLines is every [session_origin] line written so far (other stderr
// traffic is ignored — the same strictness boundary the e2e parser draws).
func (c *originStderrCapture) originLines() []string {
	var out []string
	for _, line := range strings.Split(strings.TrimSuffix(c.String(), "\n"), "\n") {
		if strings.HasPrefix(line, "[session_origin]") {
			out = append(out, line)
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// Independent parse of one [session_origin] line
// ---------------------------------------------------------------------------

var originTestFieldOrder = []string{"id", "client", "version", "from"}

// cutOriginTestToken cuts the next key=value token from body — the same
// grammar as the [input_lease] parser (a bare printable-ASCII token, or a
// JSON string literal which may itself contain spaces), split on spaces and
// on the FIRST `=` of each token.
func cutOriginTestToken(body string) (tok, rest string, ok bool) {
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

// parseOriginTestLine parses one [session_origin] line per the documented
// grammar, independently of how it was rendered: prefix, then exactly four
// key=value fields in order, each value a bare token or a JSON string
// literal (decoded here).
func parseOriginTestLine(t *testing.T, line string) map[string]string {
	t.Helper()
	const prefix = "[session_origin] "
	if !strings.HasPrefix(line, prefix) {
		t.Fatalf("line %q lacks the [session_origin] prefix", line)
	}
	body := line[len(prefix):]
	out := map[string]string{}
	for _, key := range originTestFieldOrder {
		tok, rest, ok := cutOriginTestToken(body)
		if !ok {
			t.Fatalf("line %q: field %s malformed", line, key)
		}
		k, v, ok := strings.Cut(tok, "=")
		if !ok || k != key {
			t.Fatalf("line %q: expected field %s, got %q", line, key, tok)
		}
		if strings.HasPrefix(v, `"`) {
			var s string
			if json.Unmarshal([]byte(v), &s) != nil {
				t.Fatalf("line %q: field %s is a bad JSON literal %q", line, key, v)
			}
			out[key] = s
		} else {
			if v == "" {
				t.Fatalf("line %q: field %s: empty value must be quoted", line, key)
			}
			for i := 0; i < len(v); i++ {
				if ch := v[i]; ch <= ' ' || ch >= 0x7f || ch == '"' || ch == '=' || ch == '\\' {
					t.Fatalf("line %q: bare value %q has %q", line, v, ch)
				}
			}
			out[key] = v
		}
		body = rest
	}
	if body != "" {
		t.Fatalf("line %q has trailing text %q", line, body)
	}
	return out
}

// ---------------------------------------------------------------------------
// Shared request/downstream builders
// ---------------------------------------------------------------------------

// originInitBody is an initialize request body with the given clientInfo.
func originInitBody(name, version string) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":%s,"version":%s}}}`,
		mustOriginJSONString(name), mustOriginJSONString(version))
}

// mustOriginJSONString renders s as a JSON string literal (test input
// construction only).
func mustOriginJSONString(s string) string {
	b, err := json.Marshal(s)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// originDownstreamResult records what the stub downstream handler received.
type originDownstreamResult struct {
	called        bool
	body          []byte
	contentLength int64
	method        string
	sessionHeader string // the Mcp-Session-Id the request carried
}

// runOriginThroughStub serves one request through the middleware and a stub
// downstream that: echoes everything it received into res, sets the response
// Mcp-Session-Id to respSession ("" = never sets it), answers with status
// (0 = implicit 200 via body write) and body out, or panics with panicMsg.
func runOriginThroughStub(t *testing.T, r *http.Request, respSession, out string, status int, panicMsg string) (*httptest.ResponseRecorder, originDownstreamResult) {
	t.Helper()
	var res originDownstreamResult
	next := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		res.called = true
		res.method = req.Method
		res.sessionHeader = req.Header.Get(server.HeaderKeySessionID)
		b, err := io.ReadAll(req.Body)
		if err != nil {
			res.body = []byte(fmt.Sprintf("READ-ERROR: %v", err))
		} else {
			res.body = b
		}
		res.contentLength = req.ContentLength
		if panicMsg != "" {
			panic(panicMsg)
		}
		if respSession != "" {
			w.Header().Set(server.HeaderKeySessionID, respSession)
		}
		if status != 0 {
			w.WriteHeader(status)
		}
		_, _ = w.Write([]byte(out))
	})
	rec := httptest.NewRecorder()
	LogSessionOrigin(next).ServeHTTP(rec, r)
	return rec, res
}

// originPost builds an authenticated-looking POST /mcp with the given body
// and optional request session header.
func originPost(t *testing.T, body, reqSession string) *http.Request {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
	r.RemoteAddr = "192.0.2.10:4711"
	if reqSession != "" {
		r.Header.Set(server.HeaderKeySessionID, reqSession)
	}
	return r
}

// ---------------------------------------------------------------------------
// The tests
// ---------------------------------------------------------------------------

// TestSessionOriginLogsInitialize: one initialize, one line, four bare
// fields in order, id from the RESPONSE header, body passed through
// byte-for-byte with the ContentLength restored.
func TestSessionOriginLogsInitialize(t *testing.T) {
	cap := captureOriginStderr(t)
	const session = "mcp-session-01842f7e-unit"
	body := originInitBody("unit-client", "1.2.3")

	rec, res := runOriginThroughStub(t, originPost(t, body, ""), session, `{"ok":true}`, 0, "")

	lines := cap.originLines()
	if len(lines) != 1 {
		t.Fatalf("initialize logged %d [session_origin] lines (%q), want exactly 1", len(lines), cap.String())
	}
	want := "[session_origin] id=" + session + " client=unit-client version=1.2.3 from=192.0.2.10"
	if lines[0] != want {
		t.Errorf("session_origin line = %q, want %q", lines[0], want)
	}
	// One physical line: exactly one newline in the whole capture, at the end.
	if raw := cap.String(); strings.Count(raw, "\n") != 1 || !strings.HasSuffix(raw, "\n") {
		t.Errorf("capture = %q, want exactly one line terminated by one newline", raw)
	}
	if !res.called || res.method != http.MethodPost {
		t.Errorf("downstream not reached as POST: %+v", res)
	}
	if string(res.body) != body {
		t.Errorf("downstream body = %q, want the original %q byte-for-byte", res.body, body)
	}
	if res.contentLength != int64(len(body)) {
		t.Errorf("downstream ContentLength = %d, want %d (restored)", res.contentLength, len(body))
	}
	if rec.Code != http.StatusOK {
		t.Errorf("response status = %d, want 200", rec.Code)
	}
}

// TestSessionOriginQuotesNonBareValues: a clientInfo name with spaces,
// quotes, `=`, a newline and non-ASCII is ONE physical line whose client
// value is a JSON string literal; empty values are quoted "".
func TestSessionOriginQuotesNonBareValues(t *testing.T) {
	cap := captureOriginStderr(t)
	const session = "mcp-session-quote"
	name := "wei rd \"name\"=x\n中 文"
	body := originInitBody(name, "")

	_, res := runOriginThroughStub(t, originPost(t, body, ""), session, "ok", 0, "")

	lines := cap.originLines()
	if len(lines) != 1 {
		t.Fatalf("initialize logged %d lines (%q), want exactly 1 — one verdict, one physical line", len(lines), cap.String())
	}
	if strings.Count(lines[0], "\n") != 0 {
		t.Errorf("the line contains a raw newline: %q", lines[0])
	}
	m := parseOriginTestLine(t, lines[0])
	if m["id"] != session {
		t.Errorf("id = %q, want %q", m["id"], session)
	}
	if m["client"] != name {
		t.Errorf("client = %q, want the original %q decoded from the JSON literal", m["client"], name)
	}
	if m["version"] != "" {
		t.Errorf("version = %q, want the empty string (quoted \"\")", m["version"])
	}
	if m["from"] != "192.0.2.10" {
		t.Errorf("from = %q, want 192.0.2.10", m["from"])
	}
	if !strings.Contains(lines[0], `client="`) || !strings.Contains(lines[0], `version=""`) {
		t.Errorf("non-bare values are not quoted in the raw line: %q", lines[0])
	}
	if string(res.body) != body {
		t.Errorf("downstream body = %q, want the original byte-for-byte", res.body)
	}
}

// TestSessionOriginTruncatesLongFields: client, version and id are cut to
// 64 runes and terminated by "…"; a RemoteAddr without a port is cut to
// 64 bytes. A hostile clientInfo cannot pad the log.
func TestSessionOriginTruncatesLongFields(t *testing.T) {
	cap := captureOriginStderr(t)
	longName := strings.Repeat("n", 100)
	longVersion := strings.Repeat("v", 70)
	longSession := strings.Repeat("s", 100)
	body := originInitBody(longName, longVersion)

	r := originPost(t, body, "")
	// A RemoteAddr whose host part is not an IP at all: the raw value is
	// still capped, at 64 bytes.
	r.RemoteAddr = strings.Repeat("a", 100) + ":no-port-here"
	_, _ = runOriginThroughStub(t, r, longSession, "ok", 0, "")

	lines := cap.originLines()
	if len(lines) != 1 {
		t.Fatalf("initialize logged %d lines (%q), want exactly 1", len(lines), cap.String())
	}
	m := parseOriginTestLine(t, lines[0])
	wantClient := strings.Repeat("n", 64) + "…"
	if m["client"] != wantClient {
		t.Errorf("client = %d runes %q, want the 64-rune prefix + …", utf8.RuneCountInString(m["client"]), m["client"])
	}
	wantVersion := strings.Repeat("v", 64) + "…"
	if m["version"] != wantVersion {
		t.Errorf("version = %d runes %q, want the 64-rune prefix + …", utf8.RuneCountInString(m["version"]), m["version"])
	}
	wantID := strings.Repeat("s", 64) + "…"
	if m["id"] != wantID {
		t.Errorf("id = %d runes %q, want the 64-rune prefix + …", utf8.RuneCountInString(m["id"]), m["id"])
	}
	if m["from"] != strings.Repeat("a", 64) {
		t.Errorf("from = %d bytes %q, want the raw RemoteAddr cut to 64 bytes", len(m["from"]), m["from"])
	}
}

// TestSessionOriginSkipsNonInitialize: tools/call, a notification, GET,
// DELETE, non-JSON bodies and clientInfo-less initializes log NOTHING —
// and every POST's downstream handler still reads its original body bytes.
func TestSessionOriginSkipsNonInitialize(t *testing.T) {
	cases := []struct {
		name   string
		method string
		body   string
	}{
		{"tools/call", http.MethodPost, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list_tabs","arguments":{}}}`},
		{"notification", http.MethodPost, `{"jsonrpc":"2.0","method":"notifications/initialized"}`},
		{"initialize without clientInfo", http.MethodPost, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05"}}`},
		{"initialize without params", http.MethodPost, `{"jsonrpc":"2.0","id":1,"method":"initialize"}`},
		{"clientInfo without name/version keys", http.MethodPost, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"clientInfo":{}}}`},
		{"clientInfo with empty name", http.MethodPost, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"clientInfo":{"name":"","version":"1"}}}`},
		{"non-JSON body", http.MethodPost, `this is not json at all`},
		{"JSON array body", http.MethodPost, `[{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"clientInfo":{"name":"x","version":"1"}}}]`},
		{"empty body", http.MethodPost, ``},
		{"GET", http.MethodGet, ``},
		{"DELETE", http.MethodDelete, ``},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cap := captureOriginStderr(t)
			r := httptest.NewRequest(tc.method, "/mcp", strings.NewReader(tc.body))
			r.RemoteAddr = "192.0.2.10:4711"
			rec, res := runOriginThroughStub(t, r, "mcp-session-would-be", "ok", 0, "")

			if lines := cap.originLines(); len(lines) != 0 {
				t.Errorf("%s logged %d [session_origin] line(s) (%v), want 0", tc.name, len(lines), lines)
			}
			if !res.called {
				t.Fatalf("%s never reached the downstream handler", tc.name)
			}
			if res.method != tc.method {
				t.Errorf("%s: downstream saw method %q, want %q", tc.name, res.method, tc.method)
			}
			if tc.method == http.MethodPost && string(res.body) != tc.body {
				t.Errorf("%s: downstream body = %q, want the original %q byte-for-byte", tc.name, res.body, tc.body)
			}
			if rec.Code != http.StatusOK {
				t.Errorf("%s: response status = %d, want 200", tc.name, rec.Code)
			}
		})
	}
}

// TestSessionOriginOverCapBodyPassesThroughUnlogged: a body beyond the cap
// (here: an initialize-shaped one, padded) logs NOTHING and reaches the
// downstream handler whole — the consumed prefix plus the unread remainder.
func TestSessionOriginOverCapBodyPassesThroughUnlogged(t *testing.T) {
	cap := captureOriginStderr(t)
	body := originInitBody("over-cap", "0") + strings.Repeat(" ", 1<<20+137)

	rec, res := runOriginThroughStub(t, originPost(t, body, ""), "mcp-session-overcap", "ok", 0, "")

	if lines := cap.originLines(); len(lines) != 0 {
		t.Errorf("an over-cap body logged %d [session_origin] line(s), want 0", len(lines))
	}
	if string(res.body) != body {
		t.Errorf("downstream body = %d bytes, want the full %d bytes byte-for-byte", len(res.body), len(body))
	}
	if res.contentLength != int64(len(body)) {
		t.Errorf("downstream ContentLength = %d, want %d (untouched by the cap path)", res.contentLength, len(body))
	}
	if rec.Code != http.StatusOK {
		t.Errorf("response status = %d, want 200", rec.Code)
	}
}

// TestSessionOriginSessionIDSource: the response header wins; without one
// the request header is used; with neither, nothing is logged (never an
// id="" line).
func TestSessionOriginSessionIDSource(t *testing.T) {
	t.Run("response header wins", func(t *testing.T) {
		cap := captureOriginStderr(t)
		body := originInitBody("src-resp", "0")
		_, _ = runOriginThroughStub(t, originPost(t, body, "mcp-session-from-request"), "mcp-session-from-response", "ok", 0, "")
		lines := cap.originLines()
		if len(lines) != 1 {
			t.Fatalf("logged %d lines (%q), want 1", len(lines), cap.String())
		}
		if m := parseOriginTestLine(t, lines[0]); m["id"] != "mcp-session-from-response" {
			t.Errorf("id = %q, want the RESPONSE header's value", m["id"])
		}
	})

	t.Run("request header fallback", func(t *testing.T) {
		cap := captureOriginStderr(t)
		body := originInitBody("src-req", "0")
		_, _ = runOriginThroughStub(t, originPost(t, body, "mcp-session-from-request"), "", "ok", 0, "")
		lines := cap.originLines()
		if len(lines) != 1 {
			t.Fatalf("logged %d lines (%q), want 1", len(lines), cap.String())
		}
		if m := parseOriginTestLine(t, lines[0]); m["id"] != "mcp-session-from-request" {
			t.Errorf("id = %q, want the request header's value", m["id"])
		}
	})

	t.Run("no identity anywhere logs nothing", func(t *testing.T) {
		cap := captureOriginStderr(t)
		body := originInitBody("src-none", "0")
		rec, _ := runOriginThroughStub(t, originPost(t, body, ""), "", "ok", 0, "")
		if lines := cap.originLines(); len(lines) != 0 {
			t.Errorf("logged %d line(s) (%v), want 0 — never an id=\"\" line", len(lines), lines)
		}
		if rec.Code != http.StatusOK {
			t.Errorf("response status = %d, want 200 (the skip must not affect the request)", rec.Code)
		}
	})
}

// TestSessionOriginLogsOnErrorStatus: a downstream error status with a
// session header still logs exactly one line, and the status passes through
// unchanged — the middleware never writes a response of its own.
func TestSessionOriginLogsOnErrorStatus(t *testing.T) {
	cap := captureOriginStderr(t)
	body := originInitBody("err-status", "0")

	rec, _ := runOriginThroughStub(t, originPost(t, body, ""), "mcp-session-error", `{"error":"rejected"}`, http.StatusServiceUnavailable, "")

	lines := cap.originLines()
	if len(lines) != 1 {
		t.Fatalf("logged %d lines (%q), want 1 (a session that minted is logged regardless of status)", len(lines), cap.String())
	}
	m := parseOriginTestLine(t, lines[0])
	if m["id"] != "mcp-session-error" || m["client"] != "err-status" {
		t.Errorf("line fields = %v, want id=mcp-session-error client=err-status", m)
	}
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("response status = %d, want 503 unchanged", rec.Code)
	}
}

// TestSessionOriginDoesNotSwallowDownstreamPanic: the panic escapes the
// middleware (net/http's connection-level recovery is the owner) and the
// panic path writes no line.
func TestSessionOriginDoesNotSwallowDownstreamPanic(t *testing.T) {
	cap := captureOriginStderr(t)
	body := originInitBody("panicky", "0")

	func() {
		defer func() {
			rec := recover()
			if rec == nil {
				t.Error("the middleware swallowed the downstream panic")
				return
			}
			if rec != "boom-origin" {
				t.Errorf("recovered %v, want the downstream's own panic value", rec)
			}
		}()
		_, _ = runOriginThroughStub(t, originPost(t, body, ""), "mcp-session-panic", "never", 0, "boom-origin")
	}()

	if lines := cap.originLines(); len(lines) != 0 {
		t.Errorf("the panic path logged %d line(s) (%v), want 0", len(lines), lines)
	}
}

// TestSessionOriginConcurrentInitializesDoNotInterleave: N concurrent
// initializes produce N complete, parseable lines — one per session, no
// torn lines, no lost or duplicated sessions.
func TestSessionOriginConcurrentInitializesDoNotInterleave(t *testing.T) {
	cap := captureOriginStderr(t)
	const n = 32

	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Echo the request's session header into the response, like mcp-go
		// hands the minted ID back.
		w.Header().Set(server.HeaderKeySessionID, r.Header.Get(server.HeaderKeySessionID))
		_, _ = w.Write([]byte("ok"))
	})
	mw := LogSessionOrigin(next)

	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			body := originInitBody(fmt.Sprintf("client-%02d", i), "1")
			r := originPost(t, body, fmt.Sprintf("mcp-session-%02d", i))
			mw.ServeHTTP(httptest.NewRecorder(), r)
		}(i)
	}
	wg.Wait()

	lines := cap.originLines()
	if len(lines) != n {
		t.Fatalf("got %d [session_origin] lines, want exactly %d (raw stderr %q)", len(lines), n, cap.String())
	}
	seen := map[string]bool{}
	for i, line := range lines {
		m := parseOriginTestLine(t, line)
		id, client := m["id"], m["client"]
		if !strings.HasPrefix(id, "mcp-session-") || !strings.HasPrefix(client, "client-") {
			t.Errorf("line %d is not one session's fields: %q", i, line)
			continue
		}
		if id[len(id)-2:] != client[len(client)-2:] {
			t.Errorf("line %d mixes two sessions: id=%q client=%q", i, id, client)
		}
		if seen[id] {
			t.Errorf("session %q logged twice", id)
		}
		seen[id] = true
	}
	if len(seen) != n {
		t.Errorf("%d distinct sessions logged, want %d", len(seen), n)
	}
}
