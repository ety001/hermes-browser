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
// Audit additions (P2-8a review; each pinned a surviving mutant):
//
//   - TestSessionOriginForwardsFlush — the wrapper is an http.Flusher and
//     Flush reaches the real writer.
//   - TestSessionOriginRestoresContentLengthOfUnknownLengthBody — a body
//     that arrived without a declared length (ContentLength -1, chunked
//     shape) has ContentLength set to the buffered length downstream.
//   - TestSessionOriginCapBoundary — exactly the cap is logged, one byte
//     more is not; both pass through byte-for-byte.
//   - TestSessionOriginTruncationBoundary — 64 runes / 64 bytes exactly pass
//     unchanged, 65 are cut; a RemoteAddr that is not host:port is used
//     as-is (unix socket path, capped).
//   - TestSessionOriginOtherVerbsWithInitializeBodyNeverLog — GET / DELETE /
//     PUT / OPTIONS with an initialize body are not read and not logged.
//   - TestSessionOriginNeverLogsCredentials — the line is exactly the four
//     fields; Bearer token, cookie, query, API-key headers, User-Agent and
//     the body's other fields never reach stderr.
//   - TestSessionOriginWritesTheLineOnlyAfterTheHandlerReturned.
//   - TestSessionOriginReadErrorReplaysDownstream — a body that fails
//     mid-stream (or after its last byte) is passed through with the same
//     bytes and the same error at the same offset, unlogged.
//   - TestSessionOriginSnapshotSurvivesHeaderClearing,
//     TestSessionOriginHeaderSetWithoutWritingStillLogs — the two fallbacks
//     behind the response-header snapshot.
//   - TestSessionOriginWhitespaceOnlyNameIsLogged — "   " is a name.
//   - TestSessionOriginNonStringVersionIsLoggedAsEmpty — only the name
//     must be a JSON string (mcp-go mints the session regardless).
//   - TestSessionOriginHostileClientInfoIsOnePhysicalLine — forged
//     [input_lease] line, CR, NUL, invalid UTF-8, ANSI, DEL, bidi
//     overrides (BMP and astral): one physical line, exact round trip, no
//     raw control/format rune.
//   - TestSessionOriginConcurrentLinesAreSerializedByTheMutex — with an
//     unsynchronised writer, N concurrent lines stay whole (a lost lock is
//     a data race under -race).
//
// The production wiring (inside the auth middleware, on the real transport)
// is pinned by cmd/server/main_test.go and the e2e layer's origin-log stack.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"unicode"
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
		{"clientInfo is a string", http.MethodPost, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"clientInfo":"str-client"}}`},
		{"clientInfo is null", http.MethodPost, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"clientInfo":null}}`},
		{"clientInfo is an array", http.MethodPost, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"clientInfo":[{"name":"x"}]}}`},
		{"name is a number", http.MethodPost, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"clientInfo":{"name":123,"version":"1"}}}`},
		{"name is null", http.MethodPost, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"clientInfo":{"name":null,"version":"1"}}}`},
		{"name is an object", http.MethodPost, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"clientInfo":{"name":{"nested":"x"}}}}`},
		{"params is a string", http.MethodPost, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":"clientInfo"}`},
		{"initialize followed by trailing garbage", http.MethodPost, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"clientInfo":{"name":"x","version":"1"}}} trailing`},
		{"two concatenated initialize values", http.MethodPost, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"clientInfo":{"name":"x","version":"1"}}}{"jsonrpc":"2.0","id":2,"method":"initialize","params":{"clientInfo":{"name":"y","version":"1"}}}`},
		{"top level is null", http.MethodPost, `null`},
		{"top level is a string", http.MethodPost, `"initialize"`},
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

// ---------------------------------------------------------------------------
// Audit additions (P2-8a review): the properties the first version asserted
// only indirectly, each pinned at the boundary or on the path a mutation
// would take. Every test here killed a surviving mutant of session_origin.go.
// ---------------------------------------------------------------------------

// originCountingReader counts Read calls: "the middleware did not read the
// body" is observable as zero reads.
type originCountingReader struct {
	r     io.Reader
	reads int
}

func (c *originCountingReader) Read(p []byte) (int, error) {
	c.reads++
	return c.r.Read(p)
}

// originFailingReader yields data in chunks of at most chunk bytes up to
// failAt bytes, then err (sticky) instead of EOF — a body that breaks off
// or fails after its last byte.
type originFailingReader struct {
	data   []byte
	failAt int
	chunk  int
	err    error
	off    int
}

func (r *originFailingReader) Read(p []byte) (int, error) {
	if r.off >= r.failAt {
		return 0, r.err
	}
	n := len(p)
	if n > r.chunk {
		n = r.chunk
	}
	if n > r.failAt-r.off {
		n = r.failAt - r.off
	}
	n = copy(p, r.data[r.off:r.off+n])
	r.off += n
	return n, nil
}

// originClearingWriter is the smallest http.ResponseWriter whose header map
// the handler can clear AFTER WriteHeader — httptest.ResponseRecorder
// snapshots the map at WriteHeader, so a post-return read cannot observe a
// deletion there; over a real connection the map is the same one.
type originClearingWriter struct {
	h      http.Header
	status int
	body   bytes.Buffer
}

func newOriginClearingWriter() *originClearingWriter {
	return &originClearingWriter{h: http.Header{}}
}

func (c *originClearingWriter) Header() http.Header { return c.h }
func (c *originClearingWriter) WriteHeader(code int) {
	if c.status == 0 {
		c.status = code
	}
}
func (c *originClearingWriter) Write(p []byte) (int, error) {
	if c.status == 0 {
		c.status = http.StatusOK
	}
	return c.body.Write(p)
}

// TestSessionOriginForwardsFlush: the wrapper the handler sees for an
// initialize is an http.Flusher and Flush reaches the real writer. mcp-go
// type-asserts http.Flusher on its writer (CanStream); a wrapper that drops
// the interface would turn the streaming paths it wraps into 405s.
func TestSessionOriginForwardsFlush(t *testing.T) {
	cap := captureOriginStderr(t)
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "not a flusher", http.StatusInternalServerError)
			return
		}
		w.Header().Set(server.HeaderKeySessionID, "mcp-session-flush")
		w.WriteHeader(http.StatusOK)
		f.Flush()
		_, _ = w.Write([]byte("ok"))
	})
	rec := httptest.NewRecorder()
	LogSessionOrigin(next).ServeHTTP(rec, originPost(t, originInitBody("flush-probe", "0"), ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("handler saw a non-flusher: status %d body %q", rec.Code, rec.Body.String())
	}
	if !rec.Flushed {
		t.Errorf("the handler's Flush never reached the underlying ResponseWriter")
	}
	if lines := cap.originLines(); len(lines) != 1 {
		t.Errorf("logged %d line(s), want 1 (%q)", len(lines), cap.String())
	}
}

// TestSessionOriginRestoresContentLengthOfUnknownLengthBody: a body whose
// length the request did not declare (ContentLength -1 — what a chunked
// request arrives as) is fully known after the buffer, and the middleware
// says so. httptest.NewRequest only sets -1 for an unknown reader type,
// which is exactly the shape used here.
func TestSessionOriginRestoresContentLengthOfUnknownLengthBody(t *testing.T) {
	cap := captureOriginStderr(t)
	body := originInitBody("unknown-length", "3")
	r := httptest.NewRequest(http.MethodPost, "/mcp", io.NopCloser(&originCountingReader{r: strings.NewReader(body)}))
	if r.ContentLength != -1 {
		t.Fatalf("fixture: ContentLength = %d, want -1 (unknown length)", r.ContentLength)
	}
	_, res := runOriginThroughStub(t, r, "mcp-session-unknown-length", "ok", 0, "")
	if string(res.body) != body {
		t.Errorf("downstream body = %q, want the original byte-for-byte", res.body)
	}
	if res.contentLength != int64(len(body)) {
		t.Errorf("downstream ContentLength = %d, want %d (the buffered length once the whole body is known)", res.contentLength, len(body))
	}
	if lines := cap.originLines(); len(lines) != 1 {
		t.Errorf("logged %d line(s), want 1", len(lines))
	}
}

// TestSessionOriginCapBoundary: the body cap is inclusive — exactly
// sessionOriginMaxBodyBytes is still parsed and logged, one byte more is
// not — and either way the downstream handler reads the original bytes with
// a truthful ContentLength.
func TestSessionOriginCapBoundary(t *testing.T) {
	initPart := originInitBody("cap-edge", "0")
	exactly := initPart + strings.Repeat(" ", sessionOriginMaxBodyBytes-len(initPart))
	if len(exactly) != sessionOriginMaxBodyBytes {
		t.Fatalf("fixture: %d bytes, want exactly the cap", len(exactly))
	}
	oneOver := exactly + " "
	for _, tc := range []struct {
		name    string
		body    string
		wantLog bool
	}{
		{"exactly at the cap", exactly, true},
		{"one byte over", oneOver, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cap := captureOriginStderr(t)
			_, res := runOriginThroughStub(t, originPost(t, tc.body, ""), "mcp-session-cap-edge", "ok", 0, "")
			if got := len(cap.originLines()); (got == 1) != tc.wantLog || got > 1 {
				t.Errorf("logged %d line(s), want %v", got, map[bool]string{true: "1", false: "0"}[tc.wantLog])
			}
			if string(res.body) != tc.body {
				t.Errorf("downstream body = %d bytes, want the original %d byte-for-byte", len(res.body), len(tc.body))
			}
			if res.contentLength != int64(len(tc.body)) {
				t.Errorf("downstream ContentLength = %d, want %d", res.contentLength, len(tc.body))
			}
		})
	}
}

// TestSessionOriginTruncationBoundary: a value of exactly 64 runes / 64
// bytes passes UNCHANGED (no "…"); one more is cut to 64 + "…". A RemoteAddr
// that is not host:port (no TCP listener produces one, but a unix socket
// would) is used as-is, capped at 64 bytes.
func TestSessionOriginTruncationBoundary(t *testing.T) {
	cases := []struct {
		name       string
		client     string
		version    string
		remoteAddr string
		wantClient string
		wantFrom   string
	}{
		{"64 runes exactly", strings.Repeat("n", 64), strings.Repeat("v", 64), "192.0.2.10:4711", strings.Repeat("n", 64), "192.0.2.10"},
		{"65 runes", strings.Repeat("n", 65), strings.Repeat("v", 65), "192.0.2.10:4711", strings.Repeat("n", 64) + "…", "192.0.2.10"},
		{"not host:port, 64 bytes exactly", "edge", "1", strings.Repeat("a", 64), "edge", strings.Repeat("a", 64)},
		{"not host:port, 65 bytes", "edge", "1", strings.Repeat("a", 65), "edge", strings.Repeat("a", 64)},
		{"unix socket path", "edge", "1", "/run/hermes-browser/mcp.sock", "edge", "/run/hermes-browser/mcp.sock"},
		{"ipv6 host:port", "edge", "1", "[2001:db8::1]:4711", "edge", "2001:db8::1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cap := captureOriginStderr(t)
			r := originPost(t, originInitBody(tc.client, tc.version), "")
			r.RemoteAddr = tc.remoteAddr
			_, _ = runOriginThroughStub(t, r, "mcp-session-edge", "ok", 0, "")
			lines := cap.originLines()
			if len(lines) != 1 {
				t.Fatalf("logged %d line(s), want 1", len(lines))
			}
			m := parseOriginTestLine(t, lines[0])
			wantVersion := tc.version
			if utf8.RuneCountInString(wantVersion) > 64 {
				wantVersion = string([]rune(wantVersion)[:64]) + "…"
			}
			if m["client"] != tc.wantClient || m["version"] != wantVersion || m["from"] != tc.wantFrom {
				t.Errorf("line = %q\nwant client=%q version=%q from=%q", lines[0], tc.wantClient, wantVersion, tc.wantFrom)
			}
		})
	}
}

// TestSessionOriginOtherVerbsWithInitializeBodyNeverLog: the verb gate, not
// the parse, keeps GET / DELETE / PUT quiet — an initialize-shaped body on
// another verb is never even read, let alone logged, whatever the response
// header says.
func TestSessionOriginOtherVerbsWithInitializeBodyNeverLog(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodDelete, http.MethodPut, http.MethodOptions} {
		t.Run(method, func(t *testing.T) {
			cap := captureOriginStderr(t)
			body := originInitBody("wrong-verb", "0")
			counter := &originCountingReader{r: strings.NewReader(body)}
			r := httptest.NewRequest(method, "/mcp", io.NopCloser(counter))
			r.RemoteAddr = "192.0.2.10:4711"
			r.Header.Set(server.HeaderKeySessionID, "mcp-session-request-side")
			var readsBeforeHandler int
			var got []byte
			next := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				readsBeforeHandler = counter.reads // what the middleware read, before this handler touches the body
				w.Header().Set(server.HeaderKeySessionID, "mcp-session-response-side")
				got, _ = io.ReadAll(req.Body)
				_, _ = w.Write([]byte("ok"))
			})
			rec := httptest.NewRecorder()
			LogSessionOrigin(next).ServeHTTP(rec, r)
			if lines := cap.originLines(); len(lines) != 0 {
				t.Errorf("%s with an initialize body logged %d line(s) (%v), want 0", method, len(lines), lines)
			}
			if readsBeforeHandler != 0 {
				t.Errorf("%s: the middleware read the body %d time(s); non-POST bodies must pass through unread", method, readsBeforeHandler)
			}
			if string(got) != body || rec.Code != http.StatusOK {
				t.Errorf("%s: downstream saw %d bytes and answered %d, want the whole body and 200", method, len(got), rec.Code)
			}
		})
	}
}

// TestSessionOriginNeverLogsCredentials: the one line carries exactly the
// four fields and nothing of the request's secrets — a realistic Bearer
// token, a cookie, a signed query, an API-key header, the User-Agent, and
// the body's other fields (_meta, capabilities, protocolVersion) never
// reach stderr, even though every one of them is in the middleware's hands.
func TestSessionOriginNeverLogsCredentials(t *testing.T) {
	cap := captureOriginStderr(t)
	const (
		bearer    = "hb_k9F2wPq7TzXvLmJ3nR8dYcBaE5gH1sU4" // fake, realistic shape
		cookie    = "sid=8f14e45fceea167a5a36dedd4bea2543"
		qToken    = "qt-4b6a7c8d9e0f1a2b3c4d5e6f708192a"
		qAPIKey   = "ak-7d793037a0760186574b0282f2f435e7"
		xAPIKey   = "xk-b53b3a3d6ab90ce026782647c9785dc"
		userAgent = "curl/8.5.0 (x86_64-pc-linux-gnu)"
		metaKey   = "mk-9bf31c7ff062936a96d3c8bd1f8f2ff3"
		capKey    = "ck-c74d97b01eae257e44aa9d5bade97baf"
	)
	body := `{"jsonrpc":"2.0","id":1,"method":"initialize","_meta":{"api_key":"` + metaKey + `","progressToken":"tok-1"},"params":{"protocolVersion":"2025-06-18","capabilities":{"roots":{"secret":"` + capKey + `"}},"clientInfo":{"name":"creds-probe","version":"7"}}}`
	r := originPost(t, body, "")
	r.URL.RawQuery = "token=" + qToken + "&api_key=" + qAPIKey + "&mode=advisory"
	r.Header.Set("Authorization", "Bearer "+bearer)
	r.Header.Set("Cookie", cookie)
	r.Header.Set("X-Api-Key", xAPIKey)
	r.Header.Set("User-Agent", userAgent)
	r.Header.Set("Mcp-Session-Id", "mcp-session-request-side")

	_, _ = runOriginThroughStub(t, r, "mcp-session-creds", `{"session":"mcp-session-creds"}`, 0, "")

	raw := cap.String()
	want := "[session_origin] id=mcp-session-creds client=creds-probe version=7 from=192.0.2.10"
	if raw != want+"\n" {
		t.Errorf("stderr = %q, want exactly %q", raw, want)
	}
	for label, secret := range map[string]string{
		"Bearer token": bearer, "cookie": cookie, "query token": qToken, "query api_key": qAPIKey,
		"X-Api-Key": xAPIKey, "User-Agent": userAgent, "body _meta.api_key": metaKey, "body capabilities secret": capKey,
		"progressToken": "tok-1", "protocolVersion": "2025-06-18", "query mode": "mode=advisory", "Authorization scheme": "Bearer ",
	} {
		if strings.Contains(raw, secret) {
			t.Errorf("the line leaks the %s: %q", label, raw)
		}
	}
}

// TestSessionOriginWritesTheLineOnlyAfterTheHandlerReturned: while the
// handler is still running the log is still empty; the line appears once
// the handler returned (the P2-8 reader sees a line only for requests that
// completed).
func TestSessionOriginWritesTheLineOnlyAfterTheHandlerReturned(t *testing.T) {
	cap := captureOriginStderr(t)
	var during string
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set(server.HeaderKeySessionID, "mcp-session-late")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
		during = cap.String()
	})
	LogSessionOrigin(next).ServeHTTP(httptest.NewRecorder(), originPost(t, originInitBody("late-probe", "0"), ""))
	if during != "" {
		t.Errorf("stderr while the handler was still running = %q, want empty", during)
	}
	if after := cap.String(); after != "[session_origin] id=mcp-session-late client=late-probe version=0 from=192.0.2.10\n" {
		t.Errorf("stderr after the handler returned = %q", after)
	}
}

// TestSessionOriginReadErrorReplaysDownstream: a body that fails mid-stream
// reaches the downstream handler as the SAME bytes followed by the SAME
// error at the SAME offset (an oracle read of the identical reader decides
// what that is), and nothing is logged. A body that is complete JSON but
// ends in an error instead of EOF is treated the same way: passed through,
// not logged — the request did not arrive intact.
func TestSessionOriginReadErrorReplaysDownstream(t *testing.T) {
	full := originInitBody("read-err", "0")
	errBroken := errors.New("fake: connection reset by peer")
	for _, tc := range []struct {
		name   string
		failAt int
	}{
		{"breaks off half-way", len(full) / 2},
		{"complete JSON, then an error instead of EOF", len(full)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cap := captureOriginStderr(t)
			oracle, oracleErr := io.ReadAll(&originFailingReader{data: []byte(full), failAt: tc.failAt, chunk: 7, err: errBroken})
			var got []byte
			var gotErr error
			next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set(server.HeaderKeySessionID, "mcp-session-readerr")
				got, gotErr = io.ReadAll(r.Body)
				w.WriteHeader(http.StatusBadGateway)
			})
			r := httptest.NewRequest(http.MethodPost, "/mcp", io.NopCloser(&originFailingReader{data: []byte(full), failAt: tc.failAt, chunk: 7, err: errBroken}))
			r.RemoteAddr = "192.0.2.10:4711"
			rec := httptest.NewRecorder()
			LogSessionOrigin(next).ServeHTTP(rec, r)
			if string(got) != string(oracle) || !errors.Is(gotErr, errBroken) || oracleErr != errBroken {
				t.Errorf("downstream read (%d bytes, err %v); the same reader read directly gives (%d bytes, err %v)", len(got), gotErr, len(oracle), oracleErr)
			}
			if tc.failAt < len(full) && len(oracle) != tc.failAt {
				t.Fatalf("fixture: the oracle read %d bytes before failing, want %d", len(oracle), tc.failAt)
			}
			if lines := cap.originLines(); len(lines) != 0 {
				t.Errorf("a failed body logged %d line(s) (%v), want 0", len(lines), lines)
			}
			if rec.Code != http.StatusBadGateway {
				t.Errorf("status = %d, want 502 unchanged", rec.Code)
			}
		})
	}
}

// TestSessionOriginSnapshotSurvivesHeaderClearing: the session ID is taken
// from the header AS THE CLIENT SAW IT — the snapshot at WriteHeader — so a
// handler that clears the map on its way out cannot un-log the line.
func TestSessionOriginSnapshotSurvivesHeaderClearing(t *testing.T) {
	cap := captureOriginStderr(t)
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(server.HeaderKeySessionID, "mcp-session-cleared")
		w.WriteHeader(http.StatusOK)
		w.Header().Del(server.HeaderKeySessionID) // too late for the client, and for the log
		_, _ = w.Write([]byte("ok"))
	})
	w := newOriginClearingWriter()
	LogSessionOrigin(next).ServeHTTP(w, originPost(t, originInitBody("cleared", "0"), ""))
	lines := cap.originLines()
	if len(lines) != 1 || !strings.HasPrefix(lines[0], "[session_origin] id=mcp-session-cleared ") {
		t.Errorf("logged %d line(s) (%q), want one naming the cleared header's session", len(lines), cap.String())
	}
	if w.status != http.StatusOK || w.body.String() != "ok" {
		t.Errorf("response = %d %q, want 200 ok", w.status, w.body.String())
	}
}

// TestSessionOriginHeaderSetWithoutWritingStillLogs: a handler that sets the
// session header and returns without WriteHeader/Write (net/http then sends
// an implicit 200 with that header) is logged from the header map it left
// behind.
func TestSessionOriginHeaderSetWithoutWritingStillLogs(t *testing.T) {
	cap := captureOriginStderr(t)
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set(server.HeaderKeySessionID, "mcp-session-unwritten")
	})
	r := originPost(t, originInitBody("unwritten", "0"), "mcp-session-request-side")
	LogSessionOrigin(next).ServeHTTP(httptest.NewRecorder(), r)
	lines := cap.originLines()
	if len(lines) != 1 || !strings.HasPrefix(lines[0], "[session_origin] id=mcp-session-unwritten ") {
		t.Errorf("logged %d line(s) (%q), want one with the RESPONSE header's id (not the request's)", len(lines), cap.String())
	}
}

// TestSessionOriginWhitespaceOnlyNameIsLogged: "   " is a name — non-empty
// client-chosen text — and is logged quoted, like any other non-bare value.
// (Whether it should count as name-less was a design choice; this pins the
// chosen behaviour.)
func TestSessionOriginWhitespaceOnlyNameIsLogged(t *testing.T) {
	cap := captureOriginStderr(t)
	_, _ = runOriginThroughStub(t, originPost(t, originInitBody("   ", " "), ""), "mcp-session-blank", "ok", 0, "")
	want := `[session_origin] id=mcp-session-blank client="   " version=" " from=192.0.2.10`
	if lines := cap.originLines(); len(lines) != 1 || lines[0] != want {
		t.Errorf("logged %q, want exactly %q", cap.String(), want)
	}
}

// TestSessionOriginNonStringVersionIsLoggedAsEmpty: only the NAME has to be
// a JSON string. mcp-go answers an initialize whose version is a number /
// null / a boolean / an object with a JSON-RPC error yet still mints and
// registers the session, so the session exists and its line must exist.
func TestSessionOriginNonStringVersionIsLoggedAsEmpty(t *testing.T) {
	for _, tc := range []struct{ name, versionJSON string }{
		{"number", `1`},
		{"null", `null`},
		{"boolean", `true`},
		{"object", `{"nested":"1"}`},
		{"array", `["1"]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cap := captureOriginStderr(t)
			body := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"clientInfo":{"name":"num-version","version":` + tc.versionJSON + `}}}`
			_, _ = runOriginThroughStub(t, originPost(t, body, ""), "mcp-session-num-version", "ok", 0, "")
			want := `[session_origin] id=mcp-session-num-version client=num-version version="" from=192.0.2.10`
			if lines := cap.originLines(); len(lines) != 1 || lines[0] != want {
				t.Errorf("version %s: logged %q, want exactly %q", tc.name, cap.String(), want)
			}
		})
	}
}

// TestSessionOriginHostileClientInfoIsOnePhysicalLine: whatever a client
// puts into clientInfo — a forged [input_lease] verdict, CR, LF, NUL,
// invalid UTF-8, ANSI escapes, DEL, bidi overrides and isolates (BMP and
// astral), line separators, a tab — the output is ONE physical line that
// parses to exactly the four fields and reads back to the value sent (after
// the 64-rune cap), no physical line starts with [input_lease], and no
// control or format rune reaches the stream raw.
func TestSessionOriginHostileClientInfoIsOnePhysicalLine(t *testing.T) {
	forged := "\n[input_lease] mode=strict tool=switch_tab verdict=reject"
	cases := []struct {
		name        string
		client      string
		version     string
		wantClient  string
		wantVersion string
		rawBytes    bool // send client verbatim inside the JSON text (invalid UTF-8 on the wire)
	}{
		{"forged second log line", forged, "1", forged, "1", false},
		{"carriage return", "a\rb", "1", "a\rb", "1", false},
		{"NUL", "a\x00b", "1", "a\x00b", "1", false},
		{"invalid UTF-8", "bad\xff\x80utf", "1", "bad\ufffd\ufffdutf", "1", true},
		{"RTL override, isolate, zero-width space, LRM", "ev\u202Eylma\u2066\u200B\u200F", "1", "ev\u202Eylma\u2066\u200B\u200F", "1", false},
		{"astral format runes", "a\U000E0001b\U0001D173c", "1", "a\U000E0001b\U0001D173c", "1", false},
		{"bidi and DEL in version (audit)", "drv", "1\u202E0\x7f\u009b", "drv", "1\u202E0\x7f\u009b", false},
		{"emoji next to escaped runes (audit)", "drv🚀\u202E", "2😀\u009b", "drv🚀\u202E", "2😀\u009b", false},
		{"ANSI escape", "\x1b[31mred\x1b[0m", "1", "\x1b[31mred\x1b[0m", "1", false},
		{"DEL", "a\x7fb", "1", "a\x7fb", "1", false},
		{"line and paragraph separators", "a\u2028b\u2029c", "1", "a\u2028b\u2029c", "1", false},
		{"tab and equals", "a	b=c", "1", "a	b=c", "1", false},
		{"forged verdict in the version", "v", forged, "v", forged, false},
		{"over the cap", strings.Repeat("n\x00", 60), "1", strings.Repeat("n\x00", 32) + "…", "1", false},
		{"non-ASCII escaped in the JSON body", "\u00e9\u4e2d", "\u00e9", "\u00e9\u4e2d", "\u00e9", false},
	}
	// Raw renderings that must appear verbatim in the line: legitimate
	// non-ASCII stays readable (only control/format runes are escaped), and
	// a bidi override comes out as its lower-case \u escape.
	wantRaw := map[string]string{
		"non-ASCII escaped in the JSON body":           `client="é中" version="é"`,
		"RTL override, isolate, zero-width space, LRM": `client="ev\u202eylma\u2066\u200b\u200f"`,
		"astral format runes":                          `client="a\udb40\udc01b\ud834\udd73c"`,
		"bidi and DEL in version (audit)":              `version="1\u202e0\u007f\u009b"`,
		"emoji next to escaped runes (audit)":          `client="drv🚀\u202e" version="2😀\u009b"`,
		"NUL":                                          `client="a\u0000b"`,
		"invalid UTF-8":                                `client="bad` + "\ufffd\ufffd" + `utf"`,
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cap := captureOriginStderr(t)
			body := originInitBody(tc.client, tc.version)
			if tc.rawBytes {
				body = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"clientInfo":{"name":"` + tc.client + `","version":"1"}}}`
			}
			_, res := runOriginThroughStub(t, originPost(t, body, ""), "mcp-session-hostile", "ok", 0, "")
			if string(res.body) != body {
				t.Errorf("downstream body differs from the original")
			}
			raw := cap.String()
			if n := strings.Count(raw, "\n"); n != 1 || !strings.HasSuffix(raw, "\n") {
				t.Fatalf("stderr holds %d newline(s) (%q), want exactly one physical line", n, raw)
			}
			for _, phys := range strings.Split(raw, "\n") {
				if strings.HasPrefix(phys, "[input_lease]") {
					t.Errorf("a forged second log line reached the stream: %q", phys)
				}
			}
			m := parseOriginTestLine(t, strings.TrimSuffix(raw, "\n"))
			if m["client"] != tc.wantClient || m["version"] != tc.wantVersion {
				t.Errorf("decoded client=%q version=%q, want %q / %q", m["client"], m["version"], tc.wantClient, tc.wantVersion)
			}
			for i, r := range strings.TrimSuffix(raw, "\n") {
				if unicode.Is(unicode.Cc, r) || unicode.Is(unicode.Cf, r) {
					t.Errorf("raw control/format rune %U at byte %d in the line: %q", r, i, raw)
				}
			}
			if raw != strings.TrimSuffix(raw, "\n")+"\n" || !strings.HasPrefix(raw, "[session_origin] id=mcp-session-hostile ") {
				t.Errorf("unexpected line shape: %q", raw)
			}
			if want, ok := wantRaw[tc.name]; ok && !strings.Contains(raw, want) {
				t.Errorf("line %q does not contain the raw rendering %q", raw, want)
			}
		})
	}
}

// TestSessionOriginConcurrentLinesAreSerializedByTheMutex: with a writer
// that is NOT synchronised inside (an *os.File serialises its own writes,
// so the real stderr could never show a lost lock), N concurrent
// initializes are one clean Write each. Without sessionOriginLogMu the
// concurrent writes to the buffer are a data race that -race reports and
// the test binary fails.
func TestSessionOriginConcurrentLinesAreSerializedByTheMutex(t *testing.T) {
	captureOriginStderr(t) // the real stderr stays untouched whatever happens
	var sink bytes.Buffer  // deliberately not synchronised
	prev := sessionOriginLogWriter
	sessionOriginLogWriter = func() io.Writer { return &sink }
	t.Cleanup(func() { sessionOriginLogWriter = prev })

	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(server.HeaderKeySessionID, r.Header.Get(server.HeaderKeySessionID))
		_, _ = w.Write([]byte("ok"))
	})
	mw := LogSessionOrigin(next)
	const n = 64
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			body := originInitBody(fmt.Sprintf("racy-%02d", i), "1")
			mw.ServeHTTP(httptest.NewRecorder(), originPost(t, body, fmt.Sprintf("mcp-session-racy-%02d", i)))
		}(i)
	}
	wg.Wait()

	seen := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSuffix(sink.String(), "\n"), "\n") {
		m := parseOriginTestLine(t, line)
		seen[m["id"]] = true
		if !strings.HasPrefix(m["id"], "mcp-session-racy-") || m["client"] != strings.TrimPrefix(m["id"], "mcp-session-") {
			t.Errorf("torn or mixed line: %q", line)
		}
	}
	if len(seen) != n {
		t.Errorf("%d distinct sessions logged, want %d", len(seen), n)
	}
}
