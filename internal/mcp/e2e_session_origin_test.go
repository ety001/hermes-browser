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
