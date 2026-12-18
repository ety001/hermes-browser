// Degradation classification (P1-8 §H, §3.7 / I3): only the two "lease
// unavailable" shapes degrade — the old binary's -32602 "tool … not found"
// and connection-level failures. Auth failures (401/403), other -32602 and
// every unexpected error do NOT. The constructed-error cases pin the rule
// itself; the httptest cases prove the rule against the REAL mcp-go
// client/server error shapes (what an old binary actually answers, what a
// 401 actually produces, what a refused dial actually looks like).
package cli

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	mcpclient "github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// The client-side rendering of an old binary's answer (mcp-go server text
// "tool '<name>' not found: tool not found", wrapped by
// JSONRPCErrorDetails.AsError into "invalid params: …").
func oldBinaryError(tool string) error {
	return fmt.Errorf("%w: %s", mcplib.ErrInvalidParams,
		fmt.Sprintf("tool '%s' not found: tool not found", tool))
}

func TestClassifyConstructedErrors(t *testing.T) {
	const tool = "input_lease_status"
	cases := []struct {
		name string
		err  error
		tool string
		want failureClass
	}{
		{name: "nil", err: nil, tool: tool, want: classOther},
		{name: "old binary not-found", err: oldBinaryError(tool), tool: tool, want: classOldBinary},
		{name: "invalid params, different message", err: fmt.Errorf("%w: ttl_s must be a number of seconds", mcplib.ErrInvalidParams), tool: tool, want: classOther},
		{name: "not-found for another tool", err: oldBinaryError("input_lease_acquire"), tool: tool, want: classOther},
		{name: "auth 401 transport error", err: &transport.AuthorizationRequiredError{}, tool: tool, want: classAuth},
		{name: "auth 401 wrapped in transport error", err: &transport.Error{Err: &transport.AuthorizationRequiredError{}}, tool: tool, want: classAuth},
		{name: "auth 403 status text", err: fmt.Errorf("request failed with status 403: forbidden"), tool: tool, want: classAuth},
		{name: "auth 401 status text", err: fmt.Errorf("request failed with status 401: unauthorized"), tool: tool, want: classAuth},
		{name: "connection refused text", err: fmt.Errorf(`Post "http://127.0.0.1:1/mcp": dial tcp 127.0.0.1:1: connect: connection refused`), tool: tool, want: classUnreachable},
		{name: "no such host text", err: fmt.Errorf(`Post "http://nosuchhost.invalid/mcp": dial tcp: lookup nosuchhost.invalid: no such host`), tool: tool, want: classUnreachable},
		{name: "plain unexpected error", err: fmt.Errorf("something exploded"), tool: tool, want: classOther},
		{name: "timeout is not unreachable", err: fmt.Errorf(`Post "http://127.0.0.1:1/mcp": context deadline exceeded (Client.Timeout exceeded while awaiting headers)`), tool: tool, want: classOther},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := classify(tc.err, tc.tool); got != tc.want {
				t.Fatalf("classify(%v) = %d, want %d", tc.err, got, tc.want)
			}
		})
	}
}

func TestClassifyDegradedFlag(t *testing.T) {
	if !(failureClass(classOldBinary)).degraded() || !(failureClass(classUnreachable)).degraded() {
		t.Fatal("old-binary and unreachable must count as degraded")
	}
	for _, c := range []failureClass{classOther, classAuth} {
		if c.degraded() {
			t.Fatalf("class %d must not count as degraded", c)
		}
	}
	if degradedWarn != "WARN: input lease unavailable, proceeding without lease" {
		t.Fatalf("degradedWarn = %q", degradedWarn)
	}
}

// callOnServer drives a real mcp-go HTTP client against srv and returns the
// error of calling the named tool (initialize first, per the CLI's flow).
func callOnServer(t *testing.T, url, tool string) error {
	t.Helper()
	c, err := mcpclient.NewStreamableHttpClient(url + "/mcp")
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	defer c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := c.Start(ctx); err != nil {
		t.Fatalf("start: %v", err)
	}
	initReq := mcplib.InitializeRequest{}
	initReq.Params.ClientInfo = mcplib.Implementation{Name: "classify-test", Version: "0"}
	if _, err := c.Initialize(ctx, initReq); err != nil {
		return err
	}
	req := mcplib.CallToolRequest{}
	req.Params.Name = tool
	_, err = c.CallTool(ctx, req)
	return err
}

// TestClassifyRealOldBinary proves the degradation rule end-to-end: a
// server that has tools but not the input_lease ones (what an old binary
// is, from this CLI's point of view) answers tools/call with -32602 and
// the "tool '<name>' not found" message, and classify must call it
// degraded.
func TestClassifyRealOldBinary(t *testing.T) {
	oldSrv := server.NewMCPServer("old-binary", "1.0.0")
	// The old binary served the 19 browser tools — one stands in for them
	// all. Without ANY tool the server answers -32601 "tools not
	// supported" instead (different JSON-RPC code, different message),
	// which per §3.7 does NOT degrade.
	oldSrv.AddTool(mcplib.NewTool("screenshot"),
		func(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
			return mcplib.NewToolResultText("ok"), nil
		})
	ts := httptest.NewServer(server.NewStreamableHTTPServer(oldSrv))
	defer ts.Close()

	err := callOnServer(t, ts.URL, "input_lease_status")
	if err == nil {
		t.Fatal("calling a missing tool returned no error")
	}
	if got := classify(err, "input_lease_status"); got != classOldBinary {
		t.Fatalf("classify(%v) = %d, want classOldBinary", err, got)
	}
}

// TestClassifyRealAuthFailure: a server rejecting every request with 401
// must classify as auth — surfaced, never degraded.
func TestClassifyRealAuthFailure(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"invalid token"}`, http.StatusUnauthorized)
	}))
	defer ts.Close()

	err := callOnServer(t, ts.URL, "input_lease_status")
	if err == nil {
		t.Fatal("a 401 server let the call through")
	}
	if got := classify(err, "input_lease_status"); got != classAuth {
		t.Fatalf("classify(%v) = %d, want classAuth", err, got)
	}
	if (failureClass(classAuth)).degraded() {
		t.Fatal("auth failure must not degrade")
	}
}

// TestClassifyRealUnreachable: a closed port must classify as
// unreachable — degraded.
func TestClassifyRealUnreachable(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := l.Addr().String()
	l.Close() // nothing listens there anymore

	err = callOnServer(t, "http://"+addr, "input_lease_status")
	if err == nil {
		t.Fatal("calling a closed port returned no error")
	}
	if !strings.Contains(err.Error(), "refuse") && !strings.Contains(err.Error(), "dial") {
		t.Fatalf("unexpected error shape: %v", err)
	}
	if got := classify(err, "input_lease_status"); got != classUnreachable {
		t.Fatalf("classify(%v) = %d, want classUnreachable", err, got)
	}
}

func TestParseToolReply(t *testing.T) {
	cases := []struct {
		text string
		want replyKind
	}{
		{`{"held":false,"holder":"","purpose":"","acquired_at":"","expires_in_s":0,"owner_is_caller":false}`, replyJSON},
		{`{"lease_id":"abc","holder":"h","expires_in_s":120}`, replyJSON},
		{"Error [LEASE_HELD]: holder=aws-sso-auth purpose=p expires_in_s=99", replyHeld},
		{"Error [LEASE_NOT_OWNER]: no lease is currently held", replyNotOwner},
		{"Error [LEASE_NOT_OWNER]: lease is held by gemini-brainstorm", replyNotOwner},
		{"Error: ttl_s must be a number of seconds, got a string", replyToolErr},
		{"Error: internal boom", replyToolErr},
		{"", replyToolErr},
		{"{not json", replyToolErr},
	}
	for _, tc := range cases {
		r := parseToolReply(tc.text)
		if r.kind != tc.want {
			t.Errorf("parseToolReply(%q).kind = %d, want %d", tc.text, r.kind, tc.want)
		}
		if r.raw != tc.text {
			t.Errorf("parseToolReply(%q).raw = %q", tc.text, r.raw)
		}
	}
}

func TestDecodeJSON(t *testing.T) {
	r := parseToolReply(`{"lease_id":"abc","holder":"h","expires_in_s":120}`)
	var res acquireResult
	if err := decodeJSON(r, &res); err != nil {
		t.Fatalf("decodeJSON: %v", err)
	}
	if res.LeaseID != "abc" || res.Holder != "h" || res.ExpiresInS != 120 {
		t.Fatalf("decoded = %+v", res)
	}
	if err := decodeJSON(parseToolReply("Error [LEASE_HELD]: holder=x purpose=p expires_in_s=1"), &res); err == nil {
		t.Fatal("decodeJSON accepted an error reply")
	}
}
