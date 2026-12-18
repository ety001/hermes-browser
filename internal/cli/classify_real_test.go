// The degradation rule (§3.7 / I3) against the REAL error shapes the
// mcp-go client produces for the remaining boundary cases: -32601 (a
// server with no tools capability), a 5xx, a 403 on the initialize POST
// (which the transport folds into ErrLegacySSEServer), and a client
// timeout. None of them is "lease unavailable" — all must surface.
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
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

// callWithTimeout drives a real mcp-go client with the given per-request
// timeout against url and returns the error of calling tool.
func callWithTimeout(t *testing.T, url, tool string, timeout time.Duration) error {
	t.Helper()
	c, err := mcpclient.NewStreamableHttpClient(url+"/mcp",
		transport.WithHTTPTimeout(timeout))
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	defer c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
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

// TestClassifyRealMethodNotFound: a server whose tool set is empty
// answers tools/call with -32601 ("Tools not supported"), not with the
// old binary's -32602 "tool '…' not found". Only the latter degrades.
func TestClassifyRealMethodNotFound(t *testing.T) {
	empty := server.NewMCPServer("no-tools", "1.0.0")
	ts := httptest.NewServer(server.NewStreamableHTTPServer(empty))
	defer ts.Close()

	err := callWithTimeout(t, ts.URL, "input_lease_status", 10*time.Second)
	if err == nil {
		t.Fatal("calling a tool on a tool-less server returned no error")
	}
	if !errors.Is(err, mcplib.ErrMethodNotFound) {
		t.Fatalf("a tool-less server answered %v; want -32601 (the test's premise)", err)
	}
	if got := classify(err, "input_lease_status"); got != classOther {
		t.Fatalf("classify(%v) = %d, want classOther: -32601 is not the old-binary shape", err, got)
	}
}

// TestClassifyRealForbiddenOnInitialize: mcp-go folds every 4xx on the
// initialize POST into ErrLegacySSEServer — the status code is not
// visible to the CLI. 403 therefore arrives as that error; it is not a
// degradation class either way.
func TestClassifyRealForbiddenOnInitialize(t *testing.T) {
	ts := httptest.NewServer(unauthedWrap(http.StatusForbidden))
	defer ts.Close()

	err := callWithTimeout(t, ts.URL, "input_lease_status", 10*time.Second)
	if err == nil || !errors.Is(err, transport.ErrLegacySSEServer) {
		t.Fatalf("403 on initialize produced %v; want ErrLegacySSEServer (the test's premise)", err)
	}
	if got := classify(err, "initialize"); got != classOther {
		t.Fatalf("classify(%v) = %d, want classOther", err, got)
	}
}

// TestClassifyRealServerError: a 5xx with a non-JSON body (what a proxy
// or a crashed upstream sends) surfaces as the transport's "request
// failed with status 500" and is a hard error — a broken server is not
// an absent lease system.
func TestClassifyRealServerError(t *testing.T) {
	ts := httptest.NewServer(plainTextWrap(http.StatusInternalServerError, "upstream crashed"))
	defer ts.Close()

	err := callWithTimeout(t, ts.URL, "input_lease_status", 10*time.Second)
	if err == nil {
		t.Fatal("a 500 server let the call through")
	}
	if !strings.Contains(err.Error(), "status 500") {
		t.Fatalf("unexpected error shape for a 500: %v", err)
	}
	if got := classify(err, "initialize"); got != classOther {
		t.Fatalf("classify(%v) = %d, want classOther: a server error is not an unreachable server", err, got)
	}
}

// TestClassifyStatusTextsAreNotUnreachable: none of the transport's
// "request failed with status N" shapes means "lease unavailable" —
// 401/403 are auth, everything else is a plain error. Only the
// connection layer (dial) and the old binary's -32602 degrade.
func TestClassifyStatusTextsAreNotUnreachable(t *testing.T) {
	for _, status := range []int{400, 404, 409, 429, 500, 502, 503, 504} {
		err := fmt.Errorf("request failed with status %d: <html>oops</html>", status)
		if got := classify(err, "initialize"); got != classOther {
			t.Errorf("classify(status %d) = %d, want classOther", status, got)
		}
	}
	for _, status := range []int{401, 403} {
		err := fmt.Errorf("request failed with status %d: no", status)
		if got := classify(err, "initialize"); got != classAuth {
			t.Errorf("classify(status %d) = %d, want classAuth", status, got)
		}
	}
}

// TestClassifyRealTimeout: the client giving up on a server that accepts
// the connection and never answers yields a context-deadline error, not
// a dial error. It must not degrade — a hung server is not an absent
// lease system.
func TestClassifyRealTimeout(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body) // let the server see the client give up
		<-r.Context().Done()
	}))
	defer ts.Close()

	err := callWithTimeout(t, ts.URL, "input_lease_status", 200*time.Millisecond)
	if err == nil {
		t.Fatal("a hanging server returned a result")
	}
	if !strings.Contains(err.Error(), "Client.Timeout") && !strings.Contains(err.Error(), "deadline") {
		t.Fatalf("unexpected error shape for a timeout: %v", err)
	}
	if got := classify(err, "initialize"); got != classOther {
		t.Fatalf("classify(%v) = %d, want classOther", err, got)
	}
}

// TestClassifyReasonNamesTheClass pins the text printed under the WARN.
func TestClassifyReasonNamesTheClass(t *testing.T) {
	for c, want := range map[failureClass]string{
		classOldBinary:   "predates the input_lease tools",
		classUnreachable: "server unreachable",
	} {
		if !strings.Contains(c.reason(), want) {
			t.Errorf("class %d reason = %q, want it to mention %q", c, c.reason(), want)
		}
	}
}
