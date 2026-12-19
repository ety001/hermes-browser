// P2-8a (docs/PLAN-INPUT-LEASE.md §11.4): the session-origin log over the
// PRODUCTION transport. Everything here is the same seam-free run as the
// lease e2e suite — real mcp-go server, real Streamable HTTP behind the
// auth middleware, real MCP client sessions — with the one addition the
// production wiring has and the other suites deliberately omit: the
// session-origin middleware mounted between auth and the instance
// (newLeaseStackWithOriginLog, the order of cmd/server/main.go's
// startHTTPServer).
//
// What the test proves end to end:
//
//   - one real client session's initialize writes exactly ONE
//     [session_origin] line, whose id is the Mcp-Session-Id the session
//     really carried on its subsequent requests, whose client is the
//     initialize's clientInfo.name and version its clientInfo.version, and
//     whose from is the loopback client address;
//   - the same session's tools/call, GET (SSE stream) and DELETE add no
//     further line — only initialize logs.
//
// TestE2ESessionOriginJoinVerdictToClient is the attribution itself: an
// [input_lease] verdict's session= equals the id= of the non-holder's
// [session_origin] line (client= its clientInfo.name), every session id has
// exactly one line, and each CLI lease command leaves one line of its own
// (ADR D12: one session per command).
//
// The [session_origin] grammar is parsed by an INDEPENDENT implementation
// below (same discipline as the [input_lease] parser in e2e_lease_test.go),
// so a renderer that drifts from its own parser cannot pass by agreeing
// with itself.
package mcp_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

// TestE2ESessionOriginLog is the production-wiring proof: initialize logs
// the one line that names the session, everything else the session does
// afterwards logs nothing.
func TestE2ESessionOriginLog(t *testing.T) {
	st := newLeaseStackWithOriginLog(t, "off")
	logC := captureServerStderr(t)

	// The capture must be in place BEFORE the initialize so the line lands
	// inside the observed window.
	client := newMCPSession(t, st, "e2e-origin-probe")

	// One real tool call, so the stack records the session id this client
	// rode on after the initialize — the ground truth for the id= field.
	e2eCall(t, client, "list_tabs", nil)
	sessionID := st.onlySessionOf(t, "list_tabs", "the probe's list_tabs")

	lines := sessionOriginLogLines(t, logC)
	if len(lines) != 1 {
		t.Fatalf("after one initialize the log holds %d [session_origin] lines (%v), want exactly 1", len(lines), lines)
	}
	line := lines[0]
	if line["id"] != sessionID {
		t.Errorf("session_origin id = %q, want the session's Mcp-Session-Id %q", line["id"], sessionID)
	}
	if line["client"] != "e2e-origin-probe" {
		t.Errorf("session_origin client = %q, want e2e-origin-probe (the initialize's clientInfo.name)", line["client"])
	}
	if line["version"] != "0" {
		t.Errorf("session_origin version = %q, want \"0\" (the initialize's clientInfo.version)", line["version"])
	}
	if line["from"] != "127.0.0.1" {
		t.Errorf("session_origin from = %q, want 127.0.0.1 (the loopback client)", line["from"])
	}

	// The rest of the session's life logs nothing: tools/call already ran
	// above; GET (the standing SSE stream) and DELETE (the termination)
	// follow here.
	originRawGet(t, st, sessionID)
	originRawDelete(t, st, sessionID)
	if got := len(sessionOriginLogLines(t, logC)); got != 1 {
		t.Errorf("after tools/call + GET + DELETE the log holds %d [session_origin] lines, want still 1 (only initialize logs)", got)
	}
}

// ---------------------------------------------------------------------------

// TestE2ESessionOriginJoinVerdictToClient is the reason P2-8a exists, end
// to end on the production wiring: a verdict line can be attributed. Two
// real sessions — A holds the lease, B is a non-holder that calls the
// foreground switch_tab under advisory — and the one [input_lease] line's
// session= must equal the id= of B's [session_origin] line (B's clientInfo
// name comes back as client=), while A's line names A. Then the CLI: every
// lease command opens its own session (ADR D12), so every command leaves
// exactly one line naming hermes-browser-lease-cli — the expected volume
// the operator sees during the observation period.
func TestE2ESessionOriginJoinVerdictToClient(t *testing.T) {
	st := newLeaseStackWithOriginLog(t, "advisory")
	logC := captureServerStderr(t) // before any initialize: the origin lines must land inside the window
	e2eHome(t)                     // the CLI part needs an isolated HOME

	holder := newMCPSession(t, st, "e2e-join-holder")
	other := newMCPSession(t, st, "e2e-join-other")

	acq := e2eJSON(t, e2eCall(t, holder, "input_lease_acquire",
		map[string]any{"holder": "aws-sso", "purpose": "auth"}))
	if acq["lease_id"] == "" {
		t.Fatalf("acquire returned no lease_id: %v", acq)
	}
	if got := sessionOriginLogLines(t, logC); len(got) != 2 {
		t.Fatalf("after two initializes the log holds %d [session_origin] lines (%v), want 2", len(got), got)
	}
	if got := leaseLogLines(t, logC); len(got) != 0 {
		t.Fatalf("acquire is not a hooked tool, yet the log holds %d [input_lease] lines", len(got))
	}

	// B, a non-holder, performs a foreground change: one verdict line.
	e2eCall(t, other, "switch_tab", map[string]any{"tab_id": float64(77)})
	verdicts := leaseLogLines(t, logC)
	if len(verdicts) != 1 {
		t.Fatalf("after one advisory verdict the log holds %d [input_lease] lines (%v), want 1", len(verdicts), verdicts)
	}
	verdict := verdicts[0]
	for k, want := range map[string]string{"mode": "advisory", "tool": "switch_tab", "verdict": "warn", "holder": "aws-sso", "purpose": "auth"} {
		if verdict[k] != want {
			t.Errorf("verdict field %s = %q, want %q (line: %v)", k, verdict[k], want, verdict)
		}
	}

	// The join: every session id has exactly one origin line, and the
	// verdict's session is the non-holder's.
	byID := map[string]map[string]string{}
	for _, o := range sessionOriginLogLines(t, logC) {
		if byID[o["id"]] != nil {
			t.Errorf("session %q has two [session_origin] lines", o["id"])
		}
		byID[o["id"]] = o
	}
	holderSession := st.onlySessionOf(t, "input_lease_acquire", "the holder's acquire")
	otherSession := st.onlySessionOf(t, "switch_tab", "the non-holder's switch_tab")
	if holderSession == otherSession {
		t.Fatalf("holder and non-holder rode the same session %q", holderSession)
	}
	if verdict["session"] != otherSession {
		t.Fatalf("verdict session = %q, want the non-holder's Mcp-Session-Id %q", verdict["session"], otherSession)
	}
	if o := byID[otherSession]; o == nil || o["client"] != "e2e-join-other" || o["version"] != "0" {
		t.Errorf("the non-holder's origin line = %v, want client=e2e-join-other version=0", o)
	} else if o["from"] != "127.0.0.1" {
		t.Errorf("the non-holder's origin from = %q, want 127.0.0.1", o["from"])
	}
	if o := byID[holderSession]; o == nil || o["client"] != "e2e-join-holder" {
		t.Errorf("the holder's origin line = %v, want client=e2e-join-holder", o)
	}
	if len(byID) != 2 {
		t.Errorf("%d distinct session ids have an origin line, want 2", len(byID))
	}

	// CLI: one session per command → one line per command, each a NEW
	// session with the CLI's clientInfo, and no verdict line (status is not
	// a hooked tool).
	for i := 0; i < 2; i++ {
		r := st.runCLI(t, "status")
		if r.code != 0 {
			t.Fatalf("lease status #%d exited %d: %s", i+1, r.code, r.stderr)
		}
	}
	origins := sessionOriginLogLines(t, logC)
	if len(origins) != 4 {
		t.Fatalf("after two CLI commands the log holds %d [session_origin] lines (%v), want 4 (2 MCP sessions + 2 commands)", len(origins), origins)
	}
	for i, o := range origins[2:] {
		if o["client"] != "hermes-browser-lease-cli" || o["version"] != "1.0.0" {
			t.Errorf("CLI origin line #%d = %v, want client=hermes-browser-lease-cli version=1.0.0", i+1, o)
		}
		if byID[o["id"]] != nil {
			t.Errorf("CLI command #%d reused an earlier session %q; each command opens its own", i+1, o["id"])
		}
		byID[o["id"]] = o
	}
	// The CLI's session was real and is the one whose line was written: the
	// recorded input_lease_status calls carried exactly those two ids.
	if ids := st.sessionIDsOf("input_lease_status"); len(ids) != 2 || ids[""] {
		t.Errorf("the two CLI status calls carried session ids %v, want two distinct non-empty ones", ids)
	} else {
		for _, o := range origins[2:] {
			if !ids[o["id"]] {
				t.Errorf("origin line id %q does not match any CLI status call's session header %v", o["id"], ids)
			}
		}
	}
	if got := leaseLogLines(t, logC); len(got) != 1 {
		t.Errorf("the CLI status calls are not hooked, yet the log now holds %d [input_lease] lines, want still 1", len(got))
	}
	logC.stop()
}

// ---------------------------------------------------------------------------
// Raw HTTP traffic a listening client makes outside tools/call
// ---------------------------------------------------------------------------

// originRawGet opens one standing GET SSE stream against /mcp with the
// session's header — the connection a listening client keeps open — and
// closes it again. The server answers the headers immediately; closing the
// body is what ends the stream.
func originRawGet(t *testing.T, st *leaseStack, sessionID string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, st.baseURL+"/mcp", nil)
	if err != nil {
		t.Fatalf("GET request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+e2eToken)
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Mcp-Session-Id", sessionID)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET stream: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET stream = %d, want 200", resp.StatusCode)
	}
}

// originRawDelete sends the session-terminating DELETE with credentials —
// what mcp-go's client Close does — and expects the 200.
func originRawDelete(t *testing.T, st *leaseStack, sessionID string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodDelete, st.baseURL+"/mcp", nil)
	if err != nil {
		t.Fatalf("DELETE request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+e2eToken)
	req.Header.Set("Mcp-Session-Id", sessionID)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("DELETE: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE = %d, want 200", resp.StatusCode)
	}
}

// ---------------------------------------------------------------------------
// [session_origin] line parsing — an INDEPENDENT implementation of the
// grammar documented at the top of internal/mcp/session_origin.go
// ---------------------------------------------------------------------------

var sessionOriginFieldOrder = []string{"id", "client", "version", "from"}

// parseE2EOriginLine parses one [session_origin] line per the documented
// grammar: prefix, then exactly four key=value fields in the documented
// order, each value a bare printable-ASCII token or a JSON string literal.
func parseE2EOriginLine(line string) (map[string]string, error) {
	const prefix = "[session_origin] "
	if !strings.HasPrefix(line, prefix) {
		return nil, fmt.Errorf("missing prefix")
	}
	body := line[len(prefix):]
	out := map[string]string{}
	for _, key := range sessionOriginFieldOrder {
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

// sessionOriginLogLines splits the captured stderr into parsed
// [session_origin] lines. [input_lease] lines share the file during these
// tests only if the enforcement hook fires — mode off here, so it never
// does — and are ignored by the prefix filter either way.
func sessionOriginLogLines(t *testing.T, c *stderrCapture) []map[string]string {
	t.Helper()
	var out []map[string]string
	for _, line := range strings.Split(strings.TrimSuffix(c.String(), "\n"), "\n") {
		if line == "" || !strings.HasPrefix(line, "[session_origin]") {
			continue
		}
		m, err := parseE2EOriginLine(line)
		if err != nil {
			t.Fatalf("[session_origin] line does not match the documented format: %v (%q)", err, line)
		}
		out = append(out, m)
	}
	return out
}
