package mcp

// Contract tests for the input_lease tools (docs/PLAN-INPUT-LEASE.md §3.3).
//
// The tool text is the only wire format these tools have, so every case
// below asserts the COMPLETE output string. The one value that cannot be
// spelled out (the random lease_id) is substituted into the literal, never
// matched loosely; everything time-dependent is made deterministic by
// freezeLeaseClock.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ety001/hermes-browser/internal/config"
	"github.com/ety001/hermes-browser/internal/ws"
	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

const (
	// leaseClockT0 is the RFC3339 rendering of leaseClockStart, the instant
	// every frozen-clock test starts at (UTC, so it ends with a "Z").
	leaseClockT0 = "2026-12-18T12:00:00Z"

	// leaseStatusFree is input_lease_status when nobody holds the lease.
	leaseStatusFree = `{"held":false,"holder":"","purpose":"","acquired_at":"","expires_in_s":0,"owner_is_caller":false}`
)

var leaseClockStart = time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)

var leaseIDPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

// leaseRaw invokes the handler of the named input_lease tool the way the
// MCP server does (one call, raw arguments). It never touches t, so it is
// safe inside worker goroutines; leaseCall adds the contract checks.
func leaseRaw(s *Server, ctx context.Context, name string, args any) (*mcplib.CallToolResult, error) {
	req := mcplib.CallToolRequest{Params: mcplib.CallToolParams{Name: name, Arguments: args}}
	switch name {
	case "input_lease_acquire":
		return s.handleInputLeaseAcquire(ctx, req)
	case "input_lease_renew":
		return s.handleInputLeaseRenew(ctx, req)
	case "input_lease_release":
		return s.handleInputLeaseRelease(ctx, req)
	case "input_lease_status":
		return s.handleInputLeaseStatus(ctx, req)
	}
	return nil, fmt.Errorf("leaseRaw: unknown tool %q", name)
}

// leaseResultText returns the single text entry of a lease tool result
// without touching t, so it is safe inside worker goroutines.
func leaseResultText(res *mcplib.CallToolResult) (string, error) {
	if res == nil {
		return "", errors.New("lease tool returned a nil result")
	}
	if len(res.Content) != 1 {
		return "", fmt.Errorf("lease tool returned %d content entries, want exactly one text entry", len(res.Content))
	}
	tc, ok := res.Content[0].(mcplib.TextContent)
	if !ok {
		return "", fmt.Errorf("lease tool returned %T, want text", res.Content[0])
	}
	return tc.Text, nil
}

// leaseCall runs leaseRaw on the test goroutine and returns the tool text.
// A Go error breaks the contract: lease tools report every failure as text
// with a nil error, like the rest of the package. The result must be
// exactly one single-line text entry.
func leaseCall(t *testing.T, s *Server, ctx context.Context, name string, args any) string {
	t.Helper()
	res, err := leaseRaw(s, ctx, name, args)
	if err != nil {
		t.Fatalf("%s returned a Go error (%v); lease tools must report failures as text", name, err)
	}
	text, err := leaseResultText(res)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	if strings.ContainsAny(text, "\n\r") {
		t.Errorf("%s output is not a single line: %q", name, text)
	}
	return text
}

// leaseSessionCtx returns a ctx carrying the MCP session identity id.
func leaseSessionCtx(s *Server, id string) context.Context {
	return s.MCPServer().WithContext(context.Background(), server.NewInProcessSession(id, nil))
}

// fakeLeaseClock is a frozen clock shared by the lease Manager and the
// lease tool handlers (freezeLeaseClock wires both).
type fakeLeaseClock struct{ t time.Time }

func (c *fakeLeaseClock) now() time.Time          { return c.t }
func (c *fakeLeaseClock) advance(d time.Duration) { c.t = c.t.Add(d) }

// tickingLeaseClock advances by step on every read, so time passes between
// two consecutive clock reads — what a frozen clock cannot show.
type tickingLeaseClock struct {
	t    time.Time
	step time.Duration
}

func (c *tickingLeaseClock) now() time.Time {
	now := c.t
	c.t = c.t.Add(c.step)
	return now
}

// freezeLeaseClock installs now as the server's lease clock. The lease
// Manager reads it through s.now as well, so acquired_at and every
// expires_in_s are deterministic. Call it before the first lease call.
// Never combine a frozen clock with a blocking wait (wait_s > 0 while the
// lease is held): a Now that never advances never reaches the wait
// deadline, so the waiter would loop forever.
func freezeLeaseClock(s *Server, now func() time.Time) {
	s.now = now
}

// frozenTestServer is newTestServer with its lease clock stopped at
// leaseClockStart.
func frozenTestServer(t *testing.T) (*Server, *fakeLeaseClock) {
	t.Helper()
	s := newTestServer()
	c := &fakeLeaseClock{t: leaseClockStart}
	freezeLeaseClock(s, c.now)
	return s, c
}

// leaseJSONValue decodes tool text that must be a JSON object and returns
// the value of the named key.
func leaseJSONValue(t *testing.T, text, key string) any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(text), &m); err != nil {
		t.Fatalf("tool text is not a JSON object: %v (%q)", err, text)
	}
	v, ok := m[key]
	if !ok {
		t.Fatalf("tool text %q has no %q key", text, key)
	}
	return v
}

// leaseIDOf returns the lease_id of an acquire response and checks that it
// has the documented token shape (128-bit hex).
func leaseIDOf(t *testing.T, acquireText string) string {
	t.Helper()
	id, ok := leaseJSONValue(t, acquireText, "lease_id").(string)
	if !ok || !leaseIDPattern.MatchString(id) {
		t.Fatalf("lease_id = %#v in %q, want a 32-char lowercase hex string", id, acquireText)
	}
	return id
}

// expectText fails when got differs from the wanted complete tool text.
func expectText(t *testing.T, what, got, want string) {
	t.Helper()
	if got != want {
		t.Errorf("%s text = %q, want %q", what, got, want)
	}
}

// TestInputLeaseToolContract pins the complete output string of every
// input_lease tool on its success and failure paths (§3.3): field names,
// field order, JSON types, the LEASE_HELD / LEASE_NOT_OWNER text, and "Go
// error is nil" on failures. Session A is the holder wherever one is
// needed.
func TestInputLeaseToolContract(t *testing.T) {
	s, clock := frozenTestServer(t)
	ctxA, ctxB := leaseSessionCtx(s, "A"), leaseSessionCtx(s, "B")
	status := func(ctx context.Context) string {
		return leaseCall(t, s, ctx, "input_lease_status", nil)
	}

	// --- acquire (default TTL, no purpose, no session): the exact shape.
	got := leaseCall(t, s, nil, "input_lease_acquire", map[string]any{"holder": "bare"})
	leaseID := leaseIDOf(t, got)
	expectText(t, "acquire", got, fmt.Sprintf(`{"lease_id":"%s","holder":"bare","expires_in_s":120}`, leaseID))

	// status while held, read by a session-less caller: the lease is
	// visible but owner_is_caller is false (no session identity to match).
	expectText(t, "status (held, session-less)", status(nil),
		`{"held":true,"holder":"bare","purpose":"","acquired_at":"`+leaseClockT0+`","expires_in_s":120,"owner_is_caller":false}`)

	// release by token from anywhere.
	expectText(t, "release by token", leaseCall(t, s, ctxB, "input_lease_release", map[string]any{"lease_id": leaseID}), `{"released":true}`)
	expectText(t, "status after release", status(ctxA), leaseStatusFree)

	// --- session-bound lease held by A.
	got = leaseCall(t, s, ctxA, "input_lease_acquire",
		map[string]any{"holder": "aws-sso-auth", "purpose": "renew sso", "ttl_s": float64(300)})
	leaseID = leaseIDOf(t, got)
	expectText(t, "acquire (ttl_s=300)", got, fmt.Sprintf(`{"lease_id":"%s","holder":"aws-sso-auth","expires_in_s":300}`, leaseID))

	held := `{"held":true,"holder":"aws-sso-auth","purpose":"renew sso","acquired_at":"` + leaseClockT0 + `","expires_in_s":300,"owner_is_caller":`
	expectText(t, "status by holder", status(ctxA), held+`true}`)
	expectText(t, "status by another session", status(ctxB), held+`false}`)
	expectText(t, "status without session", status(nil), held+`false}`)

	// --- LEASE_HELD: another session acquires without waiting.
	wantHeld := `Error [LEASE_HELD]: holder=aws-sso-auth purpose=renew sso expires_in_s=300`
	expectText(t, "blocked acquire", leaseCall(t, s, ctxB, "input_lease_acquire", map[string]any{"holder": "gemini-brainstorm"}), wantHeld)
	expectText(t, "blocked acquire (wait_s=0)", leaseCall(t, s, ctxB, "input_lease_acquire", map[string]any{"holder": "gemini-brainstorm", "wait_s": float64(0)}), wantHeld)
	// The holder name is registration information, never a credential
	// (§3.2): another session asking under the holder's own name is a
	// stranger and gets the same LEASE_HELD — the "same holder" shortcut
	// of Acquire is decided by session, not by name.
	expectText(t, "blocked acquire under the holder's own name", leaseCall(t, s, ctxB, "input_lease_acquire", map[string]any{"holder": "aws-sso-auth"}), wantHeld)

	// --- LEASE_NOT_OWNER while someone else holds it: the reason names the
	// holder. Renew and release behave the same.
	wantNotOwnerHeld := `Error [LEASE_NOT_OWNER]: lease is held by aws-sso-auth`
	expectText(t, "renew by another session", leaseCall(t, s, ctxB, "input_lease_renew", nil), wantNotOwnerHeld)
	expectText(t, "release by another session", leaseCall(t, s, ctxB, "input_lease_release", nil), wantNotOwnerHeld)
	expectText(t, "renew without session", leaseCall(t, s, nil, "input_lease_renew", nil), wantNotOwnerHeld)
	expectText(t, "release without session", leaseCall(t, s, nil, "input_lease_release", nil), wantNotOwnerHeld)
	// A given lease_id is checked as a token and nothing else — even for
	// the session that owns the lease. Renew and release share that rule.
	expectText(t, "renew with a wrong token, sent by the owner",
		leaseCall(t, s, ctxA, "input_lease_renew", map[string]any{"lease_id": "not-the-token"}), wantNotOwnerHeld)
	expectText(t, "release with a wrong token, sent by the owner",
		leaseCall(t, s, ctxA, "input_lease_release", map[string]any{"lease_id": "not-the-token"}), wantNotOwnerHeld)
	// None of that moved the lease.
	expectText(t, "status after the rejected calls", status(ctxA), held+`true}`)

	// --- renew: by session (owner) and by token (any session).
	expectText(t, "renew by session", leaseCall(t, s, ctxA, "input_lease_renew", map[string]any{"ttl_s": float64(600)}), `{"expires_in_s":600}`)
	expectText(t, "renew by token", leaseCall(t, s, ctxB, "input_lease_renew", map[string]any{"lease_id": leaseID, "ttl_s": float64(420)}), `{"expires_in_s":420}`)
	expectText(t, "renew, ttl_s omitted (default)", leaseCall(t, s, ctxA, "input_lease_renew", nil), `{"expires_in_s":120}`)

	// --- release by session, then LEASE_NOT_OWNER with nothing held.
	expectText(t, "release by session", leaseCall(t, s, ctxA, "input_lease_release", nil), `{"released":true}`)
	expectText(t, "status after release", status(ctxA), leaseStatusFree)
	wantNotOwnerFree := `Error [LEASE_NOT_OWNER]: no lease is currently held`
	expectText(t, "renew after release", leaseCall(t, s, ctxA, "input_lease_renew", nil), wantNotOwnerFree)
	expectText(t, "release after release", leaseCall(t, s, ctxA, "input_lease_release", nil), wantNotOwnerFree)
	expectText(t, "renew with the released token", leaseCall(t, s, ctxB, "input_lease_renew", map[string]any{"lease_id": leaseID}), wantNotOwnerFree)
	expectText(t, "renew, never held anything", leaseCall(t, s, ctxB, "input_lease_renew", nil), wantNotOwnerFree)
	expectText(t, "release, never held anything", leaseCall(t, s, ctxB, "input_lease_release", nil), wantNotOwnerFree)

	// --- expiry: the holder's next renew / release finds nothing (R6, I5).
	got = leaseCall(t, s, ctxA, "input_lease_acquire", map[string]any{"holder": "aws-sso-auth", "ttl_s": float64(300)})
	leaseID = leaseIDOf(t, got)
	clock.advance(300 * time.Second)
	expectText(t, "renew after expiry", leaseCall(t, s, ctxA, "input_lease_renew", nil), wantNotOwnerFree)
	expectText(t, "status after expiry", status(ctxA), leaseStatusFree)
	expectText(t, "release by token after expiry", leaseCall(t, s, ctxA, "input_lease_release", map[string]any{"lease_id": leaseID}), wantNotOwnerFree)

	// --- plain failures keep the "Error: …" form.
	expectText(t, "acquire, blank holder", leaseCall(t, s, nil, "input_lease_acquire", map[string]any{"holder": "  "}), `Error: lease: holder must not be empty`)
	canceled, cancel := context.WithCancel(ctxA)
	cancel()
	expectText(t, "acquire with a canceled ctx", leaseCall(t, s, canceled, "input_lease_acquire", map[string]any{"holder": "gemini-brainstorm"}), `Error: context canceled`)
	expectText(t, "status after the canceled acquire", status(nil), leaseStatusFree)

	// LEASE_HELD with an empty purpose renders "purpose=" (nothing
	// between the spaces), and an expired lease is free again for the next
	// caller (clock is at T0+300s).
	got = leaseCall(t, s, ctxA, "input_lease_acquire", map[string]any{"holder": "aws-sso-auth"})
	leaseID = leaseIDOf(t, got)
	expectText(t, "acquire after expiry", got, fmt.Sprintf(`{"lease_id":"%s","holder":"aws-sso-auth","expires_in_s":120}`, leaseID))
	expectText(t, "blocked acquire, empty purpose", leaseCall(t, s, ctxB, "input_lease_acquire", map[string]any{"holder": "x"}), `Error [LEASE_HELD]: holder=aws-sso-auth purpose= expires_in_s=120`)
	expectText(t, "status at T0+300s", status(ctxB), `{"held":true,"holder":"aws-sso-auth","purpose":"","acquired_at":"2026-12-18T12:05:00Z","expires_in_s":120,"owner_is_caller":false}`)
}

// TestInputLeaseToolClockTicks covers what a frozen clock cannot: time
// passes between the Manager's last clock read inside Acquire / Renew and
// the handler's own read (a few microseconds in production). The remaining
// time is then a fraction below a whole second and must still be reported
// rounded up, and acquired_at keeps second precision although the lease
// was taken between two seconds.
func TestInputLeaseToolClockTicks(t *testing.T) {
	s := newTestServer()
	// 100ms per read: after any 1..9 reads a 60s lease has 59.1..59.9
	// seconds left — 60 rounded up, 59 truncated.
	freezeLeaseClock(s, (&tickingLeaseClock{t: leaseClockStart, step: 100 * time.Millisecond}).now)
	ctxA := leaseSessionCtx(s, "A")

	got := leaseCall(t, s, ctxA, "input_lease_acquire", map[string]any{"holder": "alice", "ttl_s": float64(60)})
	expectText(t, "acquire", got, fmt.Sprintf(`{"lease_id":"%s","holder":"alice","expires_in_s":60}`, leaseIDOf(t, got)))

	// The lease was taken at T0 plus a few ticks: still 12:00:00 in
	// RFC3339 (no fraction).
	st := leaseCall(t, s, ctxA, "input_lease_status", nil)
	if want := `{"held":true,"holder":"alice","purpose":"","acquired_at":"` + leaseClockT0 + `","expires_in_s":`; !strings.HasPrefix(st, want) {
		t.Errorf("status text = %q, want prefix %q", st, want)
	}
	if secs, _ := leaseJSONValue(t, st, "expires_in_s").(float64); secs != 59 && secs != 60 {
		t.Errorf("status expires_in_s = %v, want 59 or 60 (%s)", secs, st)
	}

	expectText(t, "renew", leaseCall(t, s, ctxA, "input_lease_renew", map[string]any{"ttl_s": float64(30)}), `{"expires_in_s":30}`)
}

// TestInputLeaseToolOutputIsTypedJSON checks the JSON types a client sees
// after decoding: numbers are numbers (not strings), flags are booleans.
func TestInputLeaseToolOutputIsTypedJSON(t *testing.T) {
	s, _ := frozenTestServer(t)
	ctxA := leaseSessionCtx(s, "A")

	acq := leaseCall(t, s, ctxA, "input_lease_acquire", map[string]any{"holder": "h"})
	if v, ok := leaseJSONValue(t, acq, "expires_in_s").(float64); !ok {
		t.Errorf("acquire expires_in_s = %#v, want a JSON number (%s)", v, acq)
	}
	renew := leaseCall(t, s, ctxA, "input_lease_renew", nil)
	if v, ok := leaseJSONValue(t, renew, "expires_in_s").(float64); !ok {
		t.Errorf("renew expires_in_s = %#v, want a JSON number (%s)", v, renew)
	}
	rel := leaseCall(t, s, ctxA, "input_lease_release", nil)
	if v, ok := leaseJSONValue(t, rel, "released").(bool); !ok || !v {
		t.Errorf("release released = %#v, want JSON true (%s)", v, rel)
	}
	svc := leaseCall(t, s, ctxA, "input_lease_acquire", map[string]any{"holder": "h"})
	leaseIDOf(t, svc)
	st := leaseCall(t, s, ctxA, "input_lease_status", nil)
	for key, want := range map[string]bool{"held": true, "owner_is_caller": true} {
		if v, ok := leaseJSONValue(t, st, key).(bool); !ok || v != want {
			t.Errorf("status %s = %#v, want JSON %v (%s)", key, v, want, st)
		}
	}
	if v, ok := leaseJSONValue(t, st, "expires_in_s").(float64); !ok {
		t.Errorf("status expires_in_s = %#v, want a JSON number (%s)", v, st)
	}
}

// TestInputLeaseToolBadArguments feeds every argument of every lease tool
// with values of the wrong type, missing values and non-object argument
// sets. None may panic or be silently dropped: each yields a readable
// "Error: …" text (Go error nil) and leaves the lease state untouched.
func TestInputLeaseToolBadArguments(t *testing.T) {
	// Nothing held: a rejected acquire must not create a lease.
	acquireCases := []struct {
		name string
		args any
		want string
	}{
		{"holder is a number", map[string]any{"holder": float64(42)}, `Error: holder must be a string, got a number`},
		{"holder is a boolean", map[string]any{"holder": true}, `Error: holder must be a string, got a boolean`},
		{"holder is an array", map[string]any{"holder": []any{"a"}}, `Error: holder must be a string, got an array`},
		{"holder is an object", map[string]any{"holder": map[string]any{"a": 1}}, `Error: holder must be a string, got an object`},
		{"purpose is a number", map[string]any{"holder": "h", "purpose": float64(42)}, `Error: purpose must be a string, got a number`},
		{"ttl_s is a string", map[string]any{"holder": "h", "ttl_s": "60"}, `Error: ttl_s must be a number of seconds, got a string`},
		{"ttl_s is a boolean", map[string]any{"holder": "h", "ttl_s": true}, `Error: ttl_s must be a number of seconds, got a boolean`},
		{"ttl_s is an array", map[string]any{"holder": "h", "ttl_s": []any{}}, `Error: ttl_s must be a number of seconds, got an array`},
		{"ttl_s is an object", map[string]any{"holder": "h", "ttl_s": map[string]any{}}, `Error: ttl_s must be a number of seconds, got an object`},
		{"ttl_s is NaN", map[string]any{"holder": "h", "ttl_s": math.NaN()}, `Error: ttl_s must be a finite number of seconds`},
		{"ttl_s is +Inf", map[string]any{"holder": "h", "ttl_s": math.Inf(1)}, `Error: ttl_s must be a finite number of seconds`},
		{"ttl_s is -Inf", map[string]any{"holder": "h", "ttl_s": math.Inf(-1)}, `Error: ttl_s must be a finite number of seconds`},
		{"wait_s is a string", map[string]any{"holder": "h", "wait_s": "5"}, `Error: wait_s must be a number of seconds, got a string`},
		{"wait_s is a boolean", map[string]any{"holder": "h", "wait_s": true}, `Error: wait_s must be a number of seconds, got a boolean`},
		{"wait_s is an object", map[string]any{"holder": "h", "wait_s": map[string]any{}}, `Error: wait_s must be a number of seconds, got an object`},
		{"wait_s is NaN", map[string]any{"holder": "h", "wait_s": math.NaN()}, `Error: wait_s must be a finite number of seconds`},
		{"holder omitted", map[string]any{"purpose": "x"}, `Error: lease: holder must not be empty`},
		{"holder is null", map[string]any{"holder": nil}, `Error: lease: holder must not be empty`},
		{"holder is empty", map[string]any{"holder": ""}, `Error: lease: holder must not be empty`},
		{"holder is blank", map[string]any{"holder": "   "}, `Error: lease: holder must not be empty`},
		{"arguments nil", nil, `Error: lease: holder must not be empty`},
		{"arguments not an object (string)", "str", `Error: lease: holder must not be empty`},
		{"arguments not an object (array)", []any{1}, `Error: lease: holder must not be empty`},
	}
	for _, tc := range acquireCases {
		t.Run("acquire/"+tc.name, func(t *testing.T) {
			s, _ := frozenTestServer(t)
			expectText(t, "acquire "+tc.name, leaseCall(t, s, nil, "input_lease_acquire", tc.args), tc.want)
			expectText(t, "status after "+tc.name, leaseCall(t, s, nil, "input_lease_status", nil), leaseStatusFree)
		})
	}

	// While session A holds the lease, A itself sends the bad calls: a
	// rejected call must neither take nor move the lease, and a
	// wrong-typed lease_id must not fall through to the session check
	// (which would let the owner's call through).
	heldA := `{"held":true,"holder":"alice","purpose":"work","acquired_at":"` + leaseClockT0 + `","expires_in_s":600,"owner_is_caller":true}`
	cases := []struct {
		tool string
		name string
		args any
		want string
	}{
		{"input_lease_acquire", "ttl_s is a string", map[string]any{"holder": "bob", "ttl_s": "60"}, `Error: ttl_s must be a number of seconds, got a string`},
		{"input_lease_acquire", "wait_s is a string", map[string]any{"holder": "bob", "wait_s": "5"}, `Error: wait_s must be a number of seconds, got a string`},
		{"input_lease_acquire", "holder is not a string", map[string]any{"holder": float64(1), "wait_s": float64(5)}, `Error: holder must be a string, got a number`},
		{"input_lease_renew", "lease_id is a number", map[string]any{"lease_id": float64(123)}, `Error: lease_id must be a string, got a number`},
		{"input_lease_renew", "lease_id is a boolean", map[string]any{"lease_id": true}, `Error: lease_id must be a string, got a boolean`},
		{"input_lease_renew", "lease_id is an array", map[string]any{"lease_id": []any{"x"}}, `Error: lease_id must be a string, got an array`},
		{"input_lease_renew", "ttl_s is a string", map[string]any{"ttl_s": "5"}, `Error: ttl_s must be a number of seconds, got a string`},
		{"input_lease_renew", "ttl_s is NaN", map[string]any{"ttl_s": math.NaN()}, `Error: ttl_s must be a finite number of seconds`},
		{"input_lease_release", "lease_id is a number", map[string]any{"lease_id": float64(123)}, `Error: lease_id must be a string, got a number`},
		{"input_lease_release", "lease_id is a boolean", map[string]any{"lease_id": true}, `Error: lease_id must be a string, got a boolean`},
		{"input_lease_release", "lease_id is an array", map[string]any{"lease_id": []any{"x"}}, `Error: lease_id must be a string, got an array`},
	}
	for _, tc := range cases {
		t.Run(tc.tool+"/"+tc.name+" (from the holder)", func(t *testing.T) {
			s, _ := frozenTestServer(t)
			ctxA := leaseSessionCtx(s, "A")
			leaseCall(t, s, ctxA, "input_lease_acquire", map[string]any{"holder": "alice", "purpose": "work", "ttl_s": float64(600)})
			expectText(t, tc.tool+" "+tc.name, leaseCall(t, s, ctxA, tc.tool, tc.args), tc.want)
			expectText(t, "status after "+tc.name, leaseCall(t, s, ctxA, "input_lease_status", nil), heldA)
		})
	}

	// Zero-value requests and non-object arguments for the tools that take
	// no required argument: no panic, sensible text. A renew without a
	// ttl_s uses the default TTL whatever the arguments looked like.
	s, _ := frozenTestServer(t)
	ctxA := leaseSessionCtx(s, "A")
	leaseCall(t, s, ctxA, "input_lease_acquire", map[string]any{"holder": "alice", "purpose": "work", "ttl_s": float64(600)})
	expectText(t, "renew with non-object arguments", leaseCall(t, s, ctxA, "input_lease_renew", "not an object"), `{"expires_in_s":120}`)
	expectText(t, "renew, zero-value request", leaseCall(t, s, ctxA, "input_lease_renew", nil), `{"expires_in_s":120}`)
	heldA120 := `{"held":true,"holder":"alice","purpose":"work","acquired_at":"` + leaseClockT0 + `","expires_in_s":120,"owner_is_caller":true}`
	expectText(t, "status with non-object arguments", leaseCall(t, s, ctxA, "input_lease_status", "garbage"), heldA120)
	// A zero-value CallToolRequest carries no arguments at all.
	expectText(t, "acquire, zero-value request", leaseCall(t, s, ctxA, "input_lease_acquire", nil), `Error: lease: holder must not be empty`)
	expectText(t, "release, zero-value request", leaseCall(t, s, ctxA, "input_lease_release", nil), `{"released":true}`)
}

// TestInputLeaseToolNumbers pins how ttl_s / wait_s become the whole
// seconds the lease package takes: negatives, fractions and values far
// outside int range all end up inside the configured window, the same on
// every platform. Clamping itself is internal/lease's job; what is pinned
// here is that the handler neither overflows nor silently replaces an
// extreme value with something else on one arch and something else again
// on another.
func TestInputLeaseToolNumbers(t *testing.T) {
	cases := []struct {
		name string
		ttl  any // nil = omitted
		want int // expected expires_in_s
	}{
		{"in range", float64(60), 60},
		{"omitted means the default (120)", nil, 120},
		{"zero means the default", float64(0), 120},
		{"negative means the default", float64(-5), 120},
		{"below the minimum is raised to 10s", float64(1), 10},
		{"above the maximum is cut to 600s", float64(700), 600},
		{"fraction rounds to the nearest second (10.5 -> 11)", float64(10.5), 11},
		{"fraction rounding up to the minimum (9.5 -> 10)", float64(9.5), 10},
		{"positive fraction rounding to 0 means the default (0.4)", float64(0.4), 120},
		{"positive fraction rounding to 1 hits the minimum (0.5)", float64(0.5), 10},
		{"negative fraction means the default (-0.5)", float64(-0.5), 120},
		{"larger than int64 saturates, then the maximum", float64(9.3e18), 600},
		{"1e308 saturates, then the maximum", 1e308, 600},
		{"MaxInt32 saturates, then the maximum", float64(math.MaxInt32), 600},
		{"-1e308 saturates, then the default", -1e308, 120},
	}
	for _, tc := range cases {
		t.Run("acquire ttl_s "+tc.name, func(t *testing.T) {
			s, _ := frozenTestServer(t)
			args := map[string]any{"holder": "h"}
			if tc.ttl != nil {
				args["ttl_s"] = tc.ttl
			}
			got := leaseCall(t, s, nil, "input_lease_acquire", args)
			expectText(t, "acquire", got, fmt.Sprintf(`{"lease_id":"%s","holder":"h","expires_in_s":%d}`, leaseIDOf(t, got), tc.want))
			// status must tell the same story as the acquire response.
			expectText(t, "status", leaseCall(t, s, nil, "input_lease_status", nil),
				fmt.Sprintf(`{"held":true,"holder":"h","purpose":"","acquired_at":"%s","expires_in_s":%d,"owner_is_caller":false}`, leaseClockT0, tc.want))
		})
	}

	// renew takes the same ttl_s.
	renewCases := []struct {
		name string
		ttl  any // nil = omitted
		want int
	}{
		{"omitted means the default", nil, 120},
		{"in range", float64(45), 45},
		{"negative means the default", float64(-5), 120},
		{"positive fraction hits the minimum", float64(0.5), 10},
		{"above the maximum is cut", float64(700), 600},
		{"1e308 saturates, then the maximum", 1e308, 600},
		{"-1e308 means the default", -1e308, 120},
	}
	for _, tc := range renewCases {
		t.Run("renew ttl_s "+tc.name, func(t *testing.T) {
			s, _ := frozenTestServer(t)
			ctxA := leaseSessionCtx(s, "A")
			leaseCall(t, s, ctxA, "input_lease_acquire", map[string]any{"holder": "alice"})
			args := map[string]any{}
			if tc.ttl != nil {
				args["ttl_s"] = tc.ttl
			}
			expectText(t, "renew", leaseCall(t, s, ctxA, "input_lease_renew", args), fmt.Sprintf(`{"expires_in_s":%d}`, tc.want))
		})
	}

	// A json.Number reads as a number too (only a programmatic caller can
	// send it, e.g. a decoder using UseNumber); a Go int does not, because
	// JSON never arrives as one and guessing would hide a wrong decoder.
	s, _ := frozenTestServer(t)
	got := leaseCall(t, s, nil, "input_lease_acquire", map[string]any{"holder": "h", "ttl_s": json.Number("60")})
	expectText(t, `ttl_s json.Number("60")`, got, fmt.Sprintf(`{"lease_id":"%s","holder":"h","expires_in_s":60}`, leaseIDOf(t, got)))
	expectText(t, `ttl_s json.Number("abc")`, leaseCall(t, s, nil, "input_lease_acquire", map[string]any{"holder": "h", "ttl_s": json.Number("abc")}), `Error: ttl_s must be a number of seconds, got "abc"`)
	s, _ = frozenTestServer(t)
	expectText(t, "ttl_s Go int 60", leaseCall(t, s, nil, "input_lease_acquire", map[string]any{"holder": "h", "ttl_s": 60}), `Error: ttl_s must be a number of seconds, got int`)
	expectText(t, "status", leaseCall(t, s, nil, "input_lease_status", nil), leaseStatusFree)
}

// TestInputLeaseToolWaitClampAndCancel runs against the real clock, since
// it is about actual blocking: a single call never blocks longer than the
// configured max_wait_s (I7) however large wait_s is, a canceled ctx ends
// the wait early, and a release hands the lease to the waiter.
func TestInputLeaseToolWaitClampAndCancel(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Browser.DefaultTimeout = 30000
	cfg.InputLease.MaxWaitSecs = 1
	s := NewServer(cfg, ws.NewHub(cfg))
	ctxA, ctxB := leaseSessionCtx(s, "A"), leaseSessionCtx(s, "B")
	leaseCall(t, s, ctxA, "input_lease_acquire", map[string]any{"holder": "alice", "ttl_s": float64(600)})

	// blockedAcquire measures how long a blocked acquire takes. It uses
	// leaseRaw / leaseResultText because it runs inside boundedCall's
	// goroutine, where t.Fatal is not allowed.
	blockedAcquire := func(t *testing.T, ctx context.Context, wait float64) (string, time.Duration) {
		t.Helper()
		var (
			text    string
			elapsed time.Duration
			failure error
		)
		started := time.Now()
		boundedCall(t, "blocked acquire", func() {
			res, err := leaseRaw(s, ctx, "input_lease_acquire", map[string]any{"holder": "bob", "wait_s": wait})
			if err != nil {
				failure = err
				return
			}
			elapsed = time.Since(started)
			text, failure = leaseResultText(res)
		})
		if failure != nil {
			t.Fatalf("blocked acquire: %v", failure)
		}
		return text, elapsed
	}

	// wait_s=100 is cut to max_wait_s = 1s.
	got, elapsed := blockedAcquire(t, ctxB, 100)
	if want := `Error [LEASE_HELD]: holder=alice purpose= expires_in_s=`; !strings.HasPrefix(got, want) {
		t.Errorf("clamped wait text = %q, want prefix %q", got, want)
	}
	if elapsed < 900*time.Millisecond || elapsed > 5*time.Second {
		t.Errorf("wait_s=100 returned after %v, want about max_wait_s = 1s", elapsed)
	}
	// 1.6 rounds to 2s and is cut back to max_wait_s.
	if _, elapsed := blockedAcquire(t, ctxB, 1.6); elapsed < 900*time.Millisecond || elapsed > 5*time.Second {
		t.Errorf("wait_s=1.6 returned after %v, want about max_wait_s = 1s", elapsed)
	}
	// Non-positive waits do not block at all.
	for _, wait := range []float64{0, -1, 0.4} {
		if _, elapsed := blockedAcquire(t, ctxB, wait); elapsed > 500*time.Millisecond {
			t.Errorf("wait_s=%v blocked for %v, want an immediate LEASE_HELD", wait, elapsed)
		}
	}

	// A canceled ctx ends the wait and leaves the lease alone.
	timedCtx, cancel := context.WithTimeout(ctxB, 100*time.Millisecond)
	defer cancel()
	got, elapsed = blockedAcquire(t, timedCtx, 30)
	expectText(t, "canceled wait", got, `Error: context deadline exceeded`)
	if elapsed > 5*time.Second {
		t.Errorf("canceled wait returned after %v, want well under max_wait_s", elapsed)
	}
	if want := `{"held":true,"holder":"alice","purpose":"","acquired_at":"`; !strings.HasPrefix(leaseCall(t, s, ctxB, "input_lease_status", nil), want) {
		t.Errorf("status after the canceled wait = %q, want alice still holding", leaseCall(t, s, ctxB, "input_lease_status", nil))
	}

	// A release while B is waiting hands the lease over to B.
	type waiterResult struct {
		text string
		err  error
	}
	received := make(chan waiterResult, 1)
	go func() {
		res, err := leaseRaw(s, ctxB, "input_lease_acquire", map[string]any{"holder": "bob", "wait_s": float64(30)})
		if err != nil {
			received <- waiterResult{err: err}
			return
		}
		text, err := leaseResultText(res)
		received <- waiterResult{text: text, err: err}
	}()
	time.Sleep(50 * time.Millisecond)
	expectText(t, "release while someone waits", leaseCall(t, s, ctxA, "input_lease_release", nil), `{"released":true}`)
	select {
	case r := <-received:
		if r.err != nil {
			t.Fatalf("the waiter's acquire failed: %v", r.err)
		}
		expectText(t, "the waiter's acquire", r.text, fmt.Sprintf(`{"lease_id":"%s","holder":"bob","expires_in_s":120}`, leaseIDOf(t, r.text)))
	case <-time.After(concurrencyJoinTimeout):
		t.Fatal("the waiter was not woken by the release")
	}
	// B now owns the lease by session.
	st := leaseCall(t, s, ctxB, "input_lease_status", nil)
	if v := leaseJSONValue(t, st, "holder"); v != "bob" {
		t.Errorf("status holder after the hand-over = %#v, want bob (%s)", v, st)
	}
	if v, _ := leaseJSONValue(t, st, "owner_is_caller").(bool); !v {
		t.Errorf("status owner_is_caller after the hand-over = %v, want true (%s)", v, st)
	}
	if v, _ := leaseJSONValue(t, st, "expires_in_s").(float64); v != 119 && v != 120 {
		t.Errorf("status expires_in_s after the hand-over = %v, want 119..120 (%s)", v, st)
	}
}
