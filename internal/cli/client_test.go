// The CLI's HTTP client wiring (P1-8): the Bearer credential on every
// request — the session-terminating DELETE included — and the request
// timeout derived from the config.
package cli

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ety001/hermes-browser/internal/config"
)

// roundTripperFunc adapts a function to http.RoundTripper.
type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestBearerTransportStampsEveryRequest: every method gets the
// credential, including the bare DELETE mcp-go's Close builds (no
// headers of its own), and the caller's request is left untouched.
func TestBearerTransportStampsEveryRequest(t *testing.T) {
	var seen []string
	base := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		seen = append(seen, r.Method+" "+r.Header.Get("Authorization"))
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Request: r}, nil
	})
	tr := &bearerTransport{token: "secret-token", base: base}

	for _, method := range []string{http.MethodPost, http.MethodGet, http.MethodDelete} {
		req := httptest.NewRequest(method, "http://127.0.0.1:1/mcp", nil)
		if method == http.MethodDelete {
			// What StreamableHTTP.Close sends: session header only.
			req.Header.Set("Mcp-Session-Id", "mcp-session-abc")
		}
		resp, err := tr.RoundTrip(req)
		if err != nil {
			t.Fatalf("%s: %v", method, err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: status %d", method, resp.StatusCode)
		}
		if got := req.Header.Get("Authorization"); got != "" {
			t.Errorf("%s: the transport modified the caller's request (Authorization = %q)", method, got)
		}
		if req.Header.Get("Mcp-Session-Id") != "mcp-session-abc" && method == http.MethodDelete {
			t.Errorf("%s: the session header was lost in the copy", method)
		}
	}
	want := []string{
		"POST Bearer secret-token",
		"GET Bearer secret-token",
		"DELETE Bearer secret-token",
	}
	for i := range want {
		if seen[i] != want[i] {
			t.Errorf("request %d seen by the base transport = %q, want %q", i, seen[i], want[i])
		}
	}
}

// A credential already on the request (e.g. set by a caller) is
// replaced, never duplicated.
func TestBearerTransportReplacesAnExistingCredential(t *testing.T) {
	var got []string
	base := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		got = r.Header.Values("Authorization")
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Request: r}, nil
	})
	tr := &bearerTransport{token: "right", base: base}
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:1/mcp", nil)
	req.Header.Set("Authorization", "Bearer wrong")
	if _, err := tr.RoundTrip(req); err != nil {
		t.Fatalf("round trip: %v", err)
	}
	if len(got) != 1 || got[0] != "Bearer right" {
		t.Errorf("Authorization values seen by the server = %q, want exactly [Bearer right]", got)
	}
}

// TestHTTPTimeoutFollowsMaxWait: every request gets max_wait_s plus a
// minute of headroom, so a server-side block up to the configured cap
// can never look like a client-side failure.
func TestHTTPTimeoutFollowsMaxWait(t *testing.T) {
	cfg := &config.Config{}
	cfg.InputLease.MaxWaitSecs = 30
	if got, want := httpTimeout(cfg), 90*time.Second; got != want {
		t.Errorf("httpTimeout(max_wait_s=30) = %v, want %v", got, want)
	}
	cfg.InputLease.MaxWaitSecs = 5
	if got, want := httpTimeout(cfg), 65*time.Second; got != want {
		t.Errorf("httpTimeout(max_wait_s=5) = %v, want %v", got, want)
	}
}
