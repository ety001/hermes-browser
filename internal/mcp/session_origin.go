package mcp

// P2-8a (docs/PLAN-INPUT-LEASE.md §11.4): the session-origin log — the
// "session ID → client" mapping the P2-8 observation period needs. The
// [input_lease] verdict lines (lease_enforce.go) key on the mcp-go session
// ID, which does not name a client; this middleware writes exactly ONE line
// per MCP session, at initialize time, so any verdict line can be joined to
// the client that owns the session:
//
//	[session_origin] id=<session id> client=<clientInfo.name> version=<clientInfo.version> from=<client IP>
//
// Wiring (cmd/server/main.go, startHTTPServer): the middleware sits INSIDE
// the auth middleware — auth.HTTPMiddleware(mcp.LogSessionOrigin(sseServer),
// …) — so a request without valid credentials (401) never reaches it and
// never logs. The e2e layer drives the same order in its origin-log stack.
//
// A line is logged exactly when ALL of these hold:
//
//   - the request is a POST (GET — the SSE stream — DELETE — the session
//     termination — and every other verb pass through unread: this is not
//     an access log. The P2-8 observation only needs the session ID →
//     client mapping, and a line per request would be pure volume);
//   - the body is ONE JSON object (json.Unmarshal — the parse mcp-go's
//     handlePost applies, so trailing data after the object is "malformed"
//     here exactly as it is downstream) whose top-level method is
//     "initialize" with a clientInfo object whose name is a JSON string
//     (tools/call, notifications, malformed JSON, a clientInfo that is not
//     an object and name-less clientInfos pass through without a line — a
//     clientInfo without a name attributes nothing, and a client="" row
//     would be un-joinable noise, so "present but name-less" counts as
//     missing). Only the NAME has to be a string: a version of any other
//     JSON type is logged as "" instead of suppressing the line, because
//     mcp-go answers such an initialize with a JSON-RPC error yet still
//     mints and registers the session (handlePost sets the header and
//     registers for every initialize) — that session exists, later
//     [input_lease] lines can name it, so it must stay joinable;
//   - a session identity is available: the RESPONSE header's
//     Mcp-Session-Id first — a new session's ID only exists in the response
//     (mcp-go generates it per initialize and sets it right before writing
//     the JSON response) — falling back to the request header when the
//     response named none (a re-initialize answered without one), and with
//     neither, NOTHING is logged: an initialize that minted no session
//     cannot be joined to any [input_lease] session= value, and an id=""
//     line would only add un-joinable noise to the one-line-per-session
//     invariant. This choice (skip rather than log id="") is deliberate.
//
// The line is written after the downstream handler returned, from a
// snapshot of the response header taken at its first WriteHeader/Write —
// the snapshot is what makes "the header as the client saw it" readable
// even if the handler cleared the map on the way out, and the post-return
// Header() read only covers the handler that returned without writing. A
// downstream error status is logged exactly like a 200 whenever the header
// names a session (a rejected initialize that still minted a session is
// real traffic worth attributing); the middleware never writes a response,
// never changes a status. A downstream panic propagates untouched —
// net/http's connection-level recovery owns it — and nothing is logged on
// the panic path (the request never completed).
//
// Only these four fields are logged. Never the Authorization header, the
// query, the rest of the body, or any other header. Values follow the
// [input_lease] quoting rules (leaseLogValue: a bare printable-ASCII token
// or a JSON string literal), client and version are capped at
// sessionOriginLogMaxFieldRunes runes — tighter than the lease line's
// leaseLogMaxValueRunes (256) on purpose: clientInfo is client-chosen text
// and a hostile client must not be able to pad server stderr with huge
// lines per session, while 64 runes covers every known driver's name — and
// from is RemoteAddr without its port, capped at sessionOriginMaxAddrBytes
// bytes when it is not host:port. One addition to the shared renderer
// (originEscapeFormatChars): the control and format runes encoding/json
// leaves raw inside a string literal (bidi overrides, zero-width marks,
// ESC, DEL) are written as \uXXXX escapes — the decoded value is the same,
// but no invisible rune can visually reorder the line an operator reads in
// journalctl. The whole line is ONE Write under sessionOriginLogMu, so
// concurrent initializes never interleave — the same discipline as the
// lease verdicts.
//
// The request body is passed through verbatim: read once (capped at
// sessionOriginMaxBodyBytes), put back with the consumed bytes prepended to
// the untouched remainder and ContentLength restored to the buffered length.
// An over-cap or failing read is prepended back the same way — the
// downstream handler still reads the ORIGINAL byte stream (and hits the same
// read error at the same offset) — and logs nothing. Nothing on the logging
// path can fail the request: the log write happens after the response is
// done, write errors are ignored, and nothing here panics. Observability
// must never be the reason a tool call fails.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

const (
	// sessionOriginMaxBodyBytes caps how much of a POST body the middleware
	// buffers to decide "is this an initialize". A real initialize is a few
	// hundred bytes; beyond the cap the request passes through
	// unlogged-but-intact.
	sessionOriginMaxBodyBytes = 1 << 20

	// sessionOriginLogMaxFieldRunes caps the client and version fields (see
	// the comment at the top of this file for why it is tighter than the
	// lease line's leaseLogMaxValueRunes).
	sessionOriginLogMaxFieldRunes = 64

	// sessionOriginMaxAddrBytes caps a RemoteAddr that is not host:port —
	// same anti-padding reason as the rune cap above.
	sessionOriginMaxAddrBytes = 64
)

// sessionOriginLogMu serializes the one-Write-per-line discipline across
// concurrently served sessions: one short write cannot interleave with
// another, whatever writer os.Stderr resolves to.
var sessionOriginLogMu sync.Mutex

// LogSessionOrigin wraps next with the session-origin logging described at
// the top of this file. Exported for the production wiring (main.go) and
// the e2e layer, which mount it identically.
func LogSessionOrigin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			// GET (the SSE stream), DELETE (session termination) and any
			// other verb never log and never have their body touched.
			next.ServeHTTP(w, r)
			return
		}

		body, buffered := readBodyForOrigin(r)
		name, version, isInit := "", "", false
		if buffered {
			name, version, isInit = parseInitializeClientInfo(body)
		}
		if !isInit {
			// tools/call, notifications, garbage, clientInfo-less
			// initializes — pass through with the body already restored.
			next.ServeHTTP(w, r)
			return
		}

		ww := &sessionOriginWriter{ResponseWriter: w}
		next.ServeHTTP(ww, r)

		// Resolve the session identity in strict preference order: response
		// header snapshot → response header as left behind → request header.
		id := ww.sessionID
		if id == "" {
			// The handler returned without writing (net/http would emit an
			// implicit empty 200): the header map still holds whatever it set.
			id = ww.Header().Get(server.HeaderKeySessionID)
		}
		if id == "" {
			id = r.Header.Get(server.HeaderKeySessionID)
		}
		if id == "" {
			// No session identity anywhere — skip, per the choice documented
			// at the top of this file.
			return
		}
		writeSessionOriginLine(id, name, version, sessionOriginClientAddr(r))
	})
}

// sessionOriginWriter snapshots the response's Mcp-Session-Id at the first
// WriteHeader/Write — before anything could clear the header map — and
// forwards Flush so the middleware never breaks streaming for the handlers
// it wraps (mcp-go type-asserts http.Flusher for SSE responses and POST→SSE
// upgrades).
type sessionOriginWriter struct {
	http.ResponseWriter
	snapOnce  sync.Once
	sessionID string
}

func (w *sessionOriginWriter) WriteHeader(code int) {
	w.snapshotSessionID()
	w.ResponseWriter.WriteHeader(code)
}

func (w *sessionOriginWriter) Write(p []byte) (int, error) {
	w.snapshotSessionID()
	return w.ResponseWriter.Write(p)
}

func (w *sessionOriginWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *sessionOriginWriter) snapshotSessionID() {
	w.snapOnce.Do(func() {
		w.sessionID = w.Header().Get(server.HeaderKeySessionID)
	})
}

// readBodyForOrigin buffers a POST body once (capped) and puts it back
// verbatim whatever the outcome. complete is false only when the body could
// not be fully buffered within sessionOriginMaxBodyBytes or the read failed
// — in both cases the consumed bytes are prepended to the untouched
// remainder, so the downstream handler still reads the original byte stream;
// a complete read restores the buffered bytes with ContentLength updated to
// their length.
func readBodyForOrigin(r *http.Request) (body []byte, complete bool) {
	if r.Body == nil {
		return nil, true
	}
	buf, err := io.ReadAll(io.LimitReader(r.Body, sessionOriginMaxBodyBytes+1))
	// Restore the exact bytes consumed + the unread remainder. On the happy
	// path the remainder is empty; on the cap / error path the downstream
	// handler sees the original stream byte-for-byte (a read error replays
	// at the same offset). net/http closes the ORIGINAL body itself, so the
	// swap is safe — the same pattern the e2e fixture's recorder uses.
	r.Body = io.NopCloser(io.MultiReader(bytes.NewReader(buf), r.Body))
	if err != nil || len(buf) > sessionOriginMaxBodyBytes {
		return buf, false
	}
	r.ContentLength = int64(len(buf))
	return buf, true
}

// sessionOriginInitProbe is the only shape read out of a request body: the
// top-level method and params.clientInfo's name/version. Everything below
// the method is raw so that each field is decoded on its own: only the NAME
// has to be a JSON string for a line to be written, and a version of the
// wrong type (mcp-go answers such an initialize with a JSON-RPC error but
// still mints the session) must not hide a present name.
type sessionOriginInitProbe struct {
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

// parseInitializeClientInfo reports whether body is a JSON-RPC request for
// "initialize" carrying a clientInfo object whose name is a JSON string,
// and extracts name and version. Anything else — malformed JSON, an array,
// trailing data after the object, another method, no clientInfo, a
// clientInfo that is not an object, one without a string name (present but
// name-less attributes nothing) — reports false: no log, request proceeds
// untouched. The version is "" whenever it is not a JSON string and renders
// as a quoted "".
func parseInitializeClientInfo(body []byte) (name, version string, ok bool) {
	var probe sessionOriginInitProbe
	if err := json.Unmarshal(body, &probe); err != nil {
		return "", "", false // not ONE JSON object: malformed, an array, trailing data
	}
	if probe.Method != string(mcplib.MethodInitialize) || len(probe.Params) == 0 {
		return "", "", false
	}
	var params struct {
		ClientInfo json.RawMessage `json:"clientInfo"`
	}
	if err := json.Unmarshal(probe.Params, &params); err != nil {
		return "", "", false // params is not an object
	}
	if info := bytes.TrimSpace(params.ClientInfo); len(info) == 0 || info[0] != '{' {
		return "", "", false // absent, null, or not an object
	}
	var info struct {
		Name    json.RawMessage `json:"name"`
		Version json.RawMessage `json:"version"`
	}
	if err := json.Unmarshal(params.ClientInfo, &info); err != nil {
		return "", "", false
	}
	// Anything but a JSON string — a number, a boolean, null, a missing key
	// — leaves its target at "": json.Unmarshal reports the type error
	// without touching it, and a missing key is an error too.
	_ = json.Unmarshal(info.Name, &name)
	_ = json.Unmarshal(info.Version, &version)
	if name == "" {
		return "", "", false
	}
	return name, version, true
}

// sessionOriginClientAddr is the client IP for the from= field: RemoteAddr
// without its port. A RemoteAddr that is not host:port (never the case for
// a TCP listener) is used as-is, capped at sessionOriginMaxAddrBytes bytes.
func sessionOriginClientAddr(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	return sessionOriginTruncateBytes(host, sessionOriginMaxAddrBytes)
}

// sessionOriginLogWriter resolves the writer one line goes to, at call time:
// os.Stderr in production (the wiring and e2e tests swap os.Stderr for a
// regular file and read it back). It is a variable so a test can hand the
// middleware a writer that is NOT synchronised inside and prove under -race
// that the mutex is what keeps concurrent lines apart — an *os.File
// serialises its own writes, so with the real stderr a lost lock is
// invisible.
var sessionOriginLogWriter = func() io.Writer { return os.Stderr }

// writeSessionOriginLine renders and writes the one [session_origin] line —
// ONE Write under sessionOriginLogMu. Write errors are ignored: a logging
// failure must never influence the request.
func writeSessionOriginLine(id, client, version, from string) {
	line := sessionOriginLogLine(id, client, version, from)
	w := sessionOriginLogWriter()
	sessionOriginLogMu.Lock()
	defer sessionOriginLogMu.Unlock()
	_, _ = w.Write([]byte(line))
}

// sessionOriginLogLine renders one [session_origin] line (format at the top
// of this file): the prefix and exactly four key=value tokens in a fixed
// order, every field always present, terminated by a single newline. Values
// reuse the [input_lease] renderer (leaseLogValue) so both log lines parse
// with one grammar; the tighter caps are applied before it, and the
// control/format-rune escaping after it.
func sessionOriginLogLine(id, client, version, from string) string {
	fields := []struct{ key, val string }{
		{"id", sessionOriginTruncateRunes(id, sessionOriginLogMaxFieldRunes)},
		{"client", sessionOriginTruncateRunes(client, sessionOriginLogMaxFieldRunes)},
		{"version", sessionOriginTruncateRunes(version, sessionOriginLogMaxFieldRunes)},
		{"from", sessionOriginTruncateBytes(from, sessionOriginMaxAddrBytes)},
	}
	var b strings.Builder
	b.WriteString("[session_origin]")
	for _, f := range fields {
		b.WriteByte(' ')
		b.WriteString(f.key)
		b.WriteByte('=')
		b.WriteString(originEscapeFormatChars(leaseLogValue(f.val)))
	}
	b.WriteByte('\n')
	return b.String()
}

// originEscapeFormatChars rewrites the control and format runes (Unicode Cc
// and Cf: bidi overrides, zero-width marks, isolates, ESC, DEL, …) that
// encoding/json leaves RAW inside a JSON string literal into their \uXXXX
// escapes (a surrogate pair above the BMP). The decoded value is unchanged —
// the literal still reads back to the same string — but no invisible rune
// reaches a terminal, so a clientInfo.name cannot visually reorder the
// line a P2-8 operator reads in journalctl. A bare token is printable ASCII
// and never contains such runes; an unquoted rendering is returned as is.
func originEscapeFormatChars(v string) string {
	if len(v) < 2 || v[0] != '"' || !strings.ContainsFunc(v, originIsFormatRune) {
		return v
	}
	var b strings.Builder
	b.Grow(len(v) + 8)
	for _, r := range v {
		switch {
		case r > 0xFFFF && originIsFormatRune(r):
			r -= 0x10000
			fmt.Fprintf(&b, `\u%04x\u%04x`, 0xD800+(r>>10), 0xDC00+(r&0x3FF))
		case originIsFormatRune(r):
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func originIsFormatRune(r rune) bool {
	return unicode.Is(unicode.Cc, r) || unicode.Is(unicode.Cf, r)
}

// sessionOriginTruncateRunes cuts v to max runes, terminated by "…" — the
// same convention as leaseLogValue's own cap, applied earlier at the tighter
// session-origin limit (64+1 runes stays far under it).
func sessionOriginTruncateRunes(v string, max int) string {
	if utf8.RuneCountInString(v) <= max {
		return v
	}
	return string([]rune(v)[:max]) + "…"
}

// sessionOriginTruncateBytes cuts v to max bytes. An address is not
// client-chosen text the way clientInfo is, so the lease line's rune rule
// is not needed; whatever survives is still rendered through leaseLogValue,
// which quotes it as a JSON literal unless it is a bare token.
func sessionOriginTruncateBytes(v string, max int) string {
	if len(v) <= max {
		return v
	}
	return v[:max]
}
