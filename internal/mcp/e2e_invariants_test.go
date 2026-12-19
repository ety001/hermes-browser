// P2-5 (docs/PLAN-INPUT-LEASE.md §11.4): the end-to-end proofs for §7's P2
// row — invariants I1–I7 each get e2e evidence here or an explicit reference
// to an existing one, and TestInvariantsP2HaveEndToEndCoverage pins the
// whole mapping against the actual test functions found in the repo.
//
//	I1 → TestE2EStrictNeverRejectsNonForegroundTools (e2e_lease_test.go: the
//	     16 read-only / background / lock / status tools) and
//	     TestE2EStrictRejectionSetIsExactlySection23 (e2e_modes_test.go: the
//	     non-foreground FORMS of the foreground tools — a locked navigate,
//	     a locked new_tab, close_tab of a background tab)
//	I2 → TestE2ELeaseSingleTenantAndExpiry (this file)
//	I3 → TestE2EMCPFaceSeesTheLeaseUnavailableShapes (this file: the MCP
//	     face) and internal/cli's TestE2E*Degraded / *DoesNotDegrade family
//	     (the CLI face, on the real transport against an old binary, a
//	     refused port, 401/403, a 5xx and a hanging server)
//	I4 → TestE2ELeaseDoesNotMoveTabTargeting (this file)
//	I5 → TestE2EServerRestartDropsTheLease (this file)
//	I6 → TestE2EConfigWithoutInputLeaseSectionIsForcedOff (this file: the
//	     default) and TestE2EStrictRejectionSetIsExactlySection23 (the
//	     rejection set)
//	I7 → TestE2EBlockedAcquireNeverWaitsPastMaxWait (this file)
//
// Only legs that must wait out wall-clock time skip under -short — a real
// 10-second TTL (I2's expiry) and a real max_wait_s block (I7's clamp).
// Every other leg of every invariant is evidence in a -short run too.
package mcp_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ety001/hermes-browser/internal/auth"
	"github.com/ety001/hermes-browser/internal/config"
	"github.com/ety001/hermes-browser/internal/mcp"
	mcpclient "github.com/mark3labs/mcp-go/client"
	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// ---------------------------------------------------------------------------
// I2 — at most one lease; non-holders cannot renew or release; expiry is real
// ---------------------------------------------------------------------------

// TestE2ELeaseSingleTenantAndExpiry drives §3.1's rules R1–R4 over the real
// transport, in three legs:
//
//   - one lease, and only its holder renews or releases it: a second session
//     gets LEASE_NOT_OWNER on renew and release, a wrong lease_id is refused
//     even for the holder's own session (a presented token is authoritative,
//     §3.2), the holder's lease is untouched by all of it, and the second
//     session's acquire gets LEASE_HELD — while the RIGHT lease_id authorizes
//     that other session (the token is the bearer credential);
//   - expiry is real: a ttl_s=10 lease (the lower clamp) is gone ~10s later —
//     status reports it free, the former holder's renew and release fail and,
//     under strict, it is a non-holder to the hook as well; the next driver
//     takes the lease. This leg waits out a real TTL and is the one leg
//     skipped under -short (docs/PLAN §11.4 P2-5: "接受一次约 10 秒的等待");
//   - two sessions acquiring at once: exactly one wins.
func TestE2ELeaseSingleTenantAndExpiry(t *testing.T) {
	t.Run("one lease, only the holder renews or releases it", func(t *testing.T) {
		st := newLeaseStack(t, "strict")
		clientA := newMCPSession(t, st, "e2e-inv2-A")
		clientB := newMCPSession(t, st, "e2e-inv2-B")

		acq := e2eJSON(t, e2eCall(t, clientA, "input_lease_acquire",
			map[string]any{"holder": "inv-two", "ttl_s": float64(600)}))
		leaseID, _ := acq["lease_id"].(string)
		if acq["holder"] != "inv-two" || leaseID == "" {
			t.Fatalf("acquire = %v, want holder inv-two and a lease_id", acq)
		}

		// B cannot renew or release A's lease by session.
		for _, tool := range []string{"input_lease_renew", "input_lease_release"} {
			text := e2eText(t, e2eCall(t, clientB, tool, nil))
			if !strings.HasPrefix(text, "Error [LEASE_NOT_OWNER]: ") || !strings.Contains(text, "inv-two") {
				t.Errorf("B's %s = %q, want LEASE_NOT_OWNER naming inv-two", tool, text)
			}
		}
		// A wrong token authorizes nobody — not even the holder's own session
		// (a presented lease_id replaces the session check, §3.2).
		for _, who := range []struct {
			name   string
			client *mcpclient.Client
		}{{"B", clientB}, {"A, the holder's own session", clientA}} {
			for _, tool := range []string{"input_lease_renew", "input_lease_release"} {
				text := e2eText(t, e2eCall(t, who.client, tool, map[string]any{"lease_id": "0123456789abcdef0123456789abcdef"}))
				if !strings.HasPrefix(text, "Error [LEASE_NOT_OWNER]: lease is held by inv-two") {
					t.Errorf("%s's %s with a wrong lease_id = %q, want LEASE_NOT_OWNER naming inv-two", who.name, tool, text)
				}
			}
		}
		stt := e2eJSON(t, e2eCall(t, clientA, "input_lease_status", nil))
		if stt["held"] != true || stt["owner_is_caller"] != true || stt["holder"] != "inv-two" {
			t.Errorf("holder's status after the refused calls = %v, want held by inv-two for the caller", stt)
		}

		// B cannot take it either (R1: at most one lease).
		text := e2eText(t, e2eCall(t, clientB, "input_lease_acquire", map[string]any{"holder": "inv-two-b"}))
		holder, purpose, _ := e2eHeldFields(t, "B's blocked acquire", text, "Error")
		if holder != "inv-two" || purpose != "" {
			t.Errorf("B's blocked acquire named holder=%q purpose=%q, want inv-two with no purpose", holder, purpose)
		}

		// The RIGHT lease_id is the bearer credential: the same B that was
		// just refused renews by token, reads owner_is_caller=true for that
		// token, and can release by it — the lease, not the session, is what
		// the token points at.
		ren := e2eJSON(t, e2eCall(t, clientB, "input_lease_renew", map[string]any{"lease_id": leaseID}))
		if n, ok := ren["expires_in_s"].(float64); !ok || n < 1 || n > 120 {
			t.Errorf("B's renew by token = %v, want expires_in_s in 1..120", ren)
		}
		stt = e2eJSON(t, e2eCall(t, clientB, "input_lease_status", map[string]any{"lease_id": leaseID}))
		if stt["held"] != true || stt["owner_is_caller"] != true || stt["holder"] != "inv-two" {
			t.Errorf("B's status with the right lease_id = %v, want held, inv-two, owner_is_caller=true", stt)
		}
		if got := e2eJSON(t, e2eCall(t, clientB, "input_lease_release", map[string]any{"lease_id": leaseID})); got["released"] != true {
			t.Errorf("B's release by token = %v, want released:true", got)
		}
		if stt = e2eJSON(t, e2eCall(t, clientA, "input_lease_status", nil)); stt["held"] != false {
			t.Errorf("A's status after B released by token = %v, want held=false", stt)
		}
		st.assertDistinctSessions(t, "input_lease_renew", 2)
		st.assertDistinctSessions(t, "input_lease_release", 2)
	})

	t.Run("a ttl_s=10 lease really expires", func(t *testing.T) {
		if testing.Short() {
			t.Skip("waits out a real 10s TTL")
		}
		st := newLeaseStack(t, "strict")
		clientA := newMCPSession(t, st, "e2e-inv2-exp-A")
		clientB := newMCPSession(t, st, "e2e-inv2-exp-B")
		logC := captureServerStderr(t)

		started := time.Now()
		e2eJSON(t, e2eCall(t, clientA, "input_lease_acquire",
			map[string]any{"holder": "inv-two", "ttl_s": float64(10)}))

		free := func() bool {
			st := e2eJSON(t, e2eCall(t, clientB, "input_lease_status", nil))
			return st["held"] == false
		}
		deadline := time.Now().Add(20 * time.Second)
		for !free() {
			if time.Now().After(deadline) {
				t.Fatalf("the ttl_s=10 lease was still held 20s later")
			}
			time.Sleep(200 * time.Millisecond)
		}
		elapsed := time.Since(started)
		if elapsed < 9*time.Second {
			t.Errorf("the lease expired after %v, want >=9s (TTL must not shorten)", elapsed)
		}
		if elapsed > 20*time.Second {
			t.Errorf("the lease expired after %v, want <=20s", elapsed)
		}

		// The former holder is nobody now: its renew and release fail…
		for _, tool := range []string{"input_lease_renew", "input_lease_release"} {
			if got, want := e2eText(t, e2eCall(t, clientA, tool, nil)), "Error [LEASE_NOT_OWNER]: no lease is currently held"; got != want {
				t.Errorf("the expired holder's %s = %q, want %q", tool, got, want)
			}
		}
		// …and under strict it is a non-holder to the hook as well.
		before := st.ext.frameCount()
		if got, want := e2eText(t, e2eCall(t, clientA, "switch_tab", map[string]any{"tab_id": float64(77)})), leaseRequiredText("Error", "switch_tab"); got != want {
			t.Errorf("the expired holder's switch_tab under strict = %q, want %q", got, want)
		}
		assertWire(t, "the expired holder's switch_tab", st.ext.framesSince(before))
		lines := leaseLogLines(t, logC)
		if len(lines) != 1 {
			t.Fatalf("the expiry leg logged %d [input_lease] line(s), want exactly 1 (%v)", len(lines), lines)
		}
		assertLeaseLogLine(t, 0, lines[0], e2eLogWant{"strict", "switch_tab",
			st.onlySessionOf(t, "switch_tab", "the expired holder's switch_tab"), "reject_required", "", "", 0, 0})
		logC.stop()

		// The next driver takes it.
		acq := e2eJSON(t, e2eCall(t, clientB, "input_lease_acquire", map[string]any{"holder": "next-driver"}))
		if acq["holder"] != "next-driver" {
			t.Fatalf("the next driver could not take the expired lease: %v", acq)
		}
		st.assertDistinctSessions(t, "input_lease_acquire", 2)
	})

	t.Run("two acquires at once: exactly one wins", func(t *testing.T) {
		st := newLeaseStack(t, "strict")
		clientA := newMCPSession(t, st, "e2e-inv2-race-A")
		clientB := newMCPSession(t, st, "e2e-inv2-race-B")

		type outcome struct {
			text string
			err  error
		}
		out := make([]outcome, 2)
		var wg sync.WaitGroup
		begin := make(chan struct{})
		for i, c := range []*mcpclient.Client{clientA, clientB} {
			wg.Add(1)
			go func(i int, c *mcpclient.Client) {
				defer wg.Done()
				<-begin
				creq := callToolReq("input_lease_acquire", map[string]any{
					"holder": fmt.Sprintf("race-%c", 'a'+i),
				})
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				res, err := c.CallTool(ctx, creq)
				if err != nil {
					out[i] = outcome{err: err}
					return
				}
				var parts []string
				for _, cc := range res.Content {
					if tc, ok := cc.(mcplib.TextContent); ok {
						parts = append(parts, tc.Text)
					}
				}
				out[i] = outcome{text: strings.Join(parts, "\n")}
			}(i, c)
		}
		close(begin)
		done := make(chan struct{})
		go func() { wg.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			t.Fatal("the concurrent acquires did not return within 30s")
		}
		for i, o := range out {
			if o.err != nil {
				t.Fatalf("concurrent acquire[%d] failed: %v", i, o.err)
			}
		}
		wins, held := 0, 0
		for _, o := range out {
			var m map[string]any
			if json.Unmarshal([]byte(o.text), &m) == nil && m["lease_id"] != nil {
				wins++
			} else if strings.HasPrefix(o.text, "Error [LEASE_HELD]: ") {
				held++
			}
		}
		if wins != 1 || held != 1 {
			t.Errorf("concurrent acquires = %v, want exactly one JSON success and one LEASE_HELD", out)
		}
		st.assertDistinctSessions(t, "input_lease_acquire", 2)
	})
}

// ---------------------------------------------------------------------------
// I3 — the MCP face sees the same two "lease unavailable" shapes as the CLI
// ---------------------------------------------------------------------------

// TestE2EMCPFaceSeesTheLeaseUnavailableShapes is the MCP-face half of I3
// (§3.7: the two call faces must see the same world). On the real transport,
// the two — and only the two — conditions §3.7 calls "the lease is
// unavailable" reach an MCP session as plain client errors:
//
//   - an old binary — a real mcp-go server that registers browser tools but
//     none of the input_lease_* ones — initializes like any server and fails
//     every input_lease_* tools/call with JSON-RPC -32602 "tool '<name>' not
//     found"; its own tool still works on the very same session;
//   - an unreachable server fails the session at the connection layer, on
//     the initialize itself (a dial error: nothing answered).
//
// What a driver DOES with these errors is the drivers' code (§5, P1.5); the
// CLI's decision is pinned over the same transport by internal/cli's
// TestE2E* family (see invariantsP2Rows). Control: the real server answers
// the same input_lease_status call with its JSON.
func TestE2EMCPFaceSeesTheLeaseUnavailableShapes(t *testing.T) {
	t.Run("old binary: -32602 tool not found, on the tool call only", func(t *testing.T) {
		old := server.NewMCPServer("hermes-browser", "0.0.0-old")
		old.AddTool(mcplib.NewTool("screenshot"),
			func(context.Context, mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
				return mcplib.NewToolResultText("ok"), nil
			})
		h := server.NewStreamableHTTPServer(old, server.WithSessionIdleTTL(mcp.DefaultSessionIdleTTL))
		mux := http.NewServeMux()
		mux.Handle("/mcp", auth.HTTPMiddleware(h, e2eToken))
		ts := httptest.NewServer(mux)
		t.Cleanup(ts.Close)
		t.Cleanup(func() { _ = h.Shutdown(context.Background()) }) // stop the old binary's session sweeper

		// initialize is normal on an old binary: a driver learns of it only
		// on the tool call.
		c := newMCPSessionAt(t, ts.URL+"/mcp", "e2e-i3-old", nil)
		if got := e2eText(t, e2eCall(t, c, "screenshot", nil)); got != "ok" {
			t.Fatalf("the old binary's own tool = %q, want ok (the session works)", got)
		}
		for _, tool := range []string{"input_lease_status", "input_lease_acquire", "input_lease_renew", "input_lease_release"} {
			_, err := e2eTry(t, c, tool, map[string]any{"holder": "x"})
			if err == nil {
				t.Fatalf("%s against an old binary returned no error", tool)
			}
			// The two conditions the CLI's classifier requires for
			// "old binary" (internal/cli/classify.go): the JSON-RPC
			// INVALID_PARAMS sentinel and the tool-not-found spelling.
			if !errors.Is(err, mcplib.ErrInvalidParams) || !strings.Contains(err.Error(), fmt.Sprintf("tool '%s' not found", tool)) {
				t.Errorf("%s against an old binary = %v, want -32602 (ErrInvalidParams) with \"tool '%s' not found\"", tool, err, tool)
			}
		}
		// Still the same session afterwards: the old binary's tool answers again.
		if got := e2eText(t, e2eCall(t, c, "screenshot", nil)); got != "ok" {
			t.Errorf("the old binary's own tool after the refused calls = %q, want ok", got)
		}
	})

	t.Run("unreachable: the initialize itself fails at the connection layer", func(t *testing.T) {
		// An address nothing listens on anymore.
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		addr := ln.Addr().String()
		if err := ln.Close(); err != nil {
			t.Fatalf("closing the probe listener: %v", err)
		}
		_, err = dialMCPSession(t, "http://"+addr+"/mcp", "e2e-i3-unreachable", nil)
		if err == nil {
			t.Fatal("a session came up against a closed port")
		}
		// What the CLI's classifier requires for "unreachable": a dial-level
		// error (net.OpError with Op "dial").
		var opErr *net.OpError
		if !errors.As(err, &opErr) || opErr.Op != "dial" {
			t.Errorf("an MCP session against a closed port failed with %v (%T), want a dial error (net.OpError)", err, err)
		}
		if !strings.Contains(err.Error(), "connection refused") {
			t.Errorf("the closed-port error = %q, want \"connection refused\" in it", err)
		}
	})

	t.Run("control: the real server answers the same call", func(t *testing.T) {
		st := newLeaseStack(t, "off")
		c := newMCPSession(t, st, "e2e-i3-control")
		stt := e2eJSON(t, e2eCall(t, c, "input_lease_status", nil))
		if stt["held"] != false {
			t.Errorf("status on the real server = %v, want held=false (the lease tools exist)", stt)
		}
	})
}

// ---------------------------------------------------------------------------
// I4 — the lease does not move tab targeting; the lock does not touch the lease
// ---------------------------------------------------------------------------

// TestE2ELeaseDoesNotMoveTabTargeting is I4's two directions, §2.2:
//
//   - a locked session's get_content hits the same tab before the lease,
//     while it is held, and after it is released; lock_tab / unlock_tab
//     leave input_lease_status untouched both ways (mode off);
//   - the one place the enforcement hook talks to the extension — the
//     visibility query behind close_tab — does not move the caller's
//     targeting either: a non-holder closes a background tab and the visible
//     tab (rejected in strict, warned in advisory) and its next tab-less read
//     still goes to its own last tab.
func TestE2ELeaseDoesNotMoveTabTargeting(t *testing.T) {
	t.Run("off: same tab before, during and after a lease", func(t *testing.T) {
		st := newLeaseStack(t, "off")
		client := newMCPSession(t, st, "e2e-inv4")

		e2eCall(t, client, "lock_tab", map[string]any{"tab_id": float64(33)})
		// The lock did not create a lease.
		stt := e2eJSON(t, e2eCall(t, client, "input_lease_status", nil))
		if stt["held"] != false {
			t.Errorf("status right after lock_tab = %v, want held=false (a lock is not a lease)", stt)
		}

		before := st.ext.frameCount()
		text := e2eText(t, e2eCall(t, client, "get_content", nil))
		if got, want := text, "e2e content of tab 33"; got != want {
			t.Fatalf("get_content before acquiring = %q, want %q", got, want)
		}
		assertWire(t, "get_content before acquiring", st.ext.framesSince(before), "get_content tab=33")

		e2eCall(t, client, "input_lease_acquire", map[string]any{"holder": "inv-four"})
		before = st.ext.frameCount()
		text = e2eText(t, e2eCall(t, client, "get_content", nil))
		if got, want := text, "e2e content of tab 33"; got != want {
			t.Errorf("get_content after acquiring = %q, want %q (the lease must not move targeting)", got, want)
		}
		assertWire(t, "get_content after acquiring", st.ext.framesSince(before), "get_content tab=33")

		// Re-locking and unlocking while holding the lease: the lease is
		// untouched (held, still the caller's) and so is the targeting.
		e2eCall(t, client, "lock_tab", map[string]any{"tab_id": float64(33)})
		e2eCall(t, client, "unlock_tab", nil)
		stt = e2eJSON(t, e2eCall(t, client, "input_lease_status", nil))
		if stt["held"] != true || stt["owner_is_caller"] != true || stt["holder"] != "inv-four" {
			t.Errorf("status after unlock_tab = %v, want still held by the caller (the lock must not touch the lease)", stt)
		}
		e2eCall(t, client, "lock_tab", map[string]any{"tab_id": float64(33)})

		e2eCall(t, client, "input_lease_release", nil)
		stt = e2eJSON(t, e2eCall(t, client, "input_lease_status", nil))
		if stt["held"] != false {
			t.Errorf("status after release = %v, want held=false", stt)
		}
		before = st.ext.frameCount()
		text = e2eText(t, e2eCall(t, client, "get_content", nil))
		if got, want := text, "e2e content of tab 33"; got != want {
			t.Errorf("get_content after releasing = %q, want %q (releasing must not move targeting either)", got, want)
		}
		assertWire(t, "get_content after releasing", st.ext.framesSince(before), "get_content tab=33")
		st.assertDistinctSessions(t, "get_content", 1)
	})

	t.Run("the enforcement check leaves the caller's targeting alone", func(t *testing.T) {
		for _, mode := range []string{"advisory", "strict"} {
			t.Run(mode, func(t *testing.T) {
				st := newLeaseStack(t, mode)
				caller := newMCPSession(t, st, "e2e-inv4-caller-"+mode)
				holder := newMCPSession(t, st, "e2e-inv4-holder-"+mode)

				// Setup, all by holders: the caller opens its own tab while it
				// holds the lease (strict would reject a non-holder's
				// navigate), then gives the foreground up — the next driver
				// takes the lease and its navigate makes ANOTHER tab the
				// visible one.
				e2eJSON(t, e2eCall(t, caller, "input_lease_acquire", map[string]any{"holder": "inv-four"}))
				cLast := mintedTabID(t, e2eText(t, e2eCall(t, caller, "navigate", map[string]any{"url": "https://caller.example/"})))
				e2eJSON(t, e2eCall(t, caller, "input_lease_release", nil))
				e2eJSON(t, e2eCall(t, holder, "input_lease_acquire", map[string]any{"holder": "aws-sso", "purpose": "auth"}))
				hLast := mintedTabID(t, e2eText(t, e2eCall(t, holder, "navigate", map[string]any{"url": "https://holder.example/"})))
				if cLast == hLast {
					t.Fatalf("the stub minted the same id %d twice", cLast)
				}
				logC := captureServerStderr(t)

				// A tab-less close_tab resolves to the caller's OWN last tab
				// — a background tab now that the holder navigated — so the
				// hook does not apply: the visibility query decides
				// "background", the close executes bare, nothing is logged.
				before := st.ext.frameCount()
				if got, want := e2eText(t, e2eCall(t, caller, "close_tab", nil)), fmt.Sprintf("Closed tab %d", cLast); got != want {
					t.Errorf("tab-less close_tab of a background last tab = %q, want %q (not a lease verdict)", got, want)
				}
				assertWire(t, "tab-less close_tab of a background last tab", st.ext.framesSince(before),
					"list_tabs tab=0", fmt.Sprintf("close_tab tab=%d", cLast))
				if got := len(leaseLogLines(t, logC)); got != 0 {
					t.Errorf("the background close logged %d line(s), want none (%v)", got, leaseLogLines(t, logC))
				}

				// close_tab of the VISIBLE tab is the one form that makes
				// the hook ask the extension which tab is visible: rejected
				// in strict, executed with a warning in advisory, one
				// verdict line either way.
				before = st.ext.frameCount()
				text := e2eText(t, e2eCall(t, caller, "close_tab", map[string]any{"tab_id": float64(hLast)}))
				wantLine := e2eLogWant{mode: mode, tool: "close_tab", holder: "aws-sso", purpose: "auth", expiresMin: 1, expiresMax: 120}
				if mode == "strict" {
					what := "strict close_tab of the visible tab"
					h, p, exp := e2eHeldFields(t, what, text, "Error")
					if h != "aws-sso" || p != "auth" || exp <= 0 || exp > 120 {
						t.Errorf("%s = %q, want aws-sso / auth / 1..120", what, text)
					}
					assertWire(t, what, st.ext.framesSince(before), "list_tabs tab=0")
					wantLine.verdict = "reject"
				} else {
					what := "advisory close_tab of the visible tab"
					prefix := fmt.Sprintf("Closed tab %d\n\n", hLast)
					if !strings.HasPrefix(text, prefix) {
						t.Fatalf("%s = %q, want the executed text then a blank line", what, text)
					}
					h, p, exp := e2eHeldFields(t, what, text[len(prefix):], "Warning")
					if h != "aws-sso" || p != "auth" || exp <= 0 || exp > 120 {
						t.Errorf("%s = %q, want aws-sso / auth / 1..120", what, text)
					}
					assertWire(t, what, st.ext.framesSince(before), "list_tabs tab=0", fmt.Sprintf("close_tab tab=%d", hLast))
					wantLine.verdict = "warn"
				}
				lines := leaseLogLines(t, logC)
				if len(lines) != 1 {
					t.Fatalf("the visible-tab close logged %d line(s), want exactly 1 (%v)", len(lines), lines)
				}
				wantLine.session = st.onlySessionOf(t, "close_tab", "the caller's close_tab calls")
				assertLeaseLogLine(t, 0, lines[0], wantLine)

				// …and the caller's targeting is exactly what it was: its
				// next tab-less read goes to its OWN last tab, not to the
				// tab the check just looked at.
				before = st.ext.frameCount()
				if got, want := e2eText(t, e2eCall(t, caller, "get_content", nil)), fmt.Sprintf("e2e content of tab %d", cLast); got != want {
					t.Errorf("the caller's next tab-less read = %q, want %q — the lease check must not move targeting", got, want)
				}
				assertWire(t, "the caller's next tab-less read", st.ext.framesSince(before), fmt.Sprintf("get_content tab=%d", cLast))

				// Holder and caller were two real sessions.
				for _, tool := range []string{"input_lease_acquire", "navigate"} {
					st.assertDistinctSessions(t, tool, 2)
				}
				// …and the release rode on the caller's own session.
				callerSession := st.onlySessionOf(t, "close_tab", "the caller's close_tab calls")
				if ids := st.sessionIDsOf("input_lease_release"); len(ids) != 1 || ids[""] || !ids[callerSession] {
					t.Errorf("input_lease_release rode on sessions %v, want only the caller's %q", ids, callerSession)
				}
				logC.stop()
			})
		}
	})
}

// ---------------------------------------------------------------------------
// I5 — a server restart drops the lease, and the holder can tell
// ---------------------------------------------------------------------------

// TestE2EServerRestartDropsTheLease: the lease lives in the server process.
// Instance 1 holds a lease for an MCP session and (by adopted token) for the
// CLI. restart() then does what a process restart does at the same bind
// address: the extension connection drops, the listener CLOSES (every open
// HTTP connection to instance 1 is reset), and a brand-new instance — hub,
// MCP server with an empty lease Manager, production HTTP handler — comes
// up on a new listener at the same address, where the extension reconnects.
// Then:
//
//   - the stop is observable: the old holder's first call after the restart
//     had to dial a fresh connection (its pre-restart keep-alive connection
//     died with the old listener), where its last call BEFORE the restart
//     dialed none — the control that makes the observation mean something;
//   - the old holder's session — same URL, same Mcp-Session-Id, never
//     re-initialized — sees the loss through every read it has: status says
//     free and not its own, renew and release answer LEASE_NOT_OWNER "no
//     lease is currently held";
//   - the CLI face, with the same config file, sees the same world: `lease
//     status` prints held: false, and `release` on the pre-restart token is
//     refused as LEASE_NOT_OWNER (the dead token file is dropped);
//   - the lease is really free: a new session takes it, and the old holder
//     is a non-holder on the restarted instance.
func TestE2EServerRestartDropsTheLease(t *testing.T) {
	e2eHome(t)
	st := newLeaseStack(t, "strict")
	aDials, clientA := st.newObservedSession(t, "e2e-inv5-A")
	acq := e2eJSON(t, e2eCall(t, clientA, "input_lease_acquire", map[string]any{"holder": "inv-five"}))
	leaseID, _ := acq["lease_id"].(string)
	if leaseID == "" {
		t.Fatalf("acquire returned no lease_id: %v", acq)
	}
	aSession := st.onlySessionOf(t, "input_lease_acquire", "A's acquire")
	// The CLI joins by token (§3.2's mixed flow) and sees the held lease.
	if res := st.runCLI(t, "adopt", "--holder", "inv-five", "--lease-id", leaseID); res.code != 0 {
		t.Fatalf("CLI adopt before the restart = exit %d, stderr %q", res.code, res.stderr)
	}
	if res := st.runCLI(t, "status"); res.code != 0 || !strings.Contains(res.stdout, "held: true") {
		t.Fatalf("CLI status before the restart = exit %d, stdout %q, want held: true", res.code, res.stdout)
	}

	// Observatory control: while instance 1 listens, A's call rides its
	// idle keep-alive connection — A dials nothing for it.
	dialsBefore := aDials.dials.Load()
	stt := e2eJSON(t, e2eCall(t, clientA, "input_lease_status", nil))
	if stt["held"] != true || stt["owner_is_caller"] != true {
		t.Fatalf("status on instance 1 = %v, want held by the caller", stt)
	}
	if got := aDials.dials.Load() - dialsBefore; got != 0 {
		t.Fatalf("control: A dialed %d connection(s) for a call before the restart, want 0 (it must reuse its keep-alive connection)", got)
	}

	st.restart(t)

	// The old listener is really gone: A's first call after the restart
	// cannot ride its pre-restart connection — it has to dial a new one.
	// Same URL, same client session, new instance behind it.
	dialsBefore = aDials.dials.Load()
	stt = e2eJSON(t, e2eCall(t, clientA, "input_lease_status", nil))
	if stt["held"] != false || stt["holder"] != "" || stt["owner_is_caller"] != false {
		t.Errorf("the old holder's status on the restarted server = %v, want held=false, no holder, not the caller's", stt)
	}
	if got := aDials.dials.Load() - dialsBefore; got == 0 {
		t.Errorf("A dialed no connection for its first call after the restart: its pre-restart connection survived, so the old listener was not closed")
	}
	for _, tool := range []string{"input_lease_renew", "input_lease_release"} {
		if got, want := e2eText(t, e2eCall(t, clientA, tool, nil)), "Error [LEASE_NOT_OWNER]: no lease is currently held"; got != want {
			t.Errorf("the old holder's %s on the restarted server = %q, want %q", tool, got, want)
		}
	}
	// The CLI sees the same world through the same config file (its own
	// load → dial → status path).
	if res := st.runCLI(t, "status"); res.code != 0 || !strings.Contains(res.stdout, "held: false") {
		t.Errorf("CLI status after the restart = exit %d, stdout %q, want held: false", res.code, res.stdout)
	}
	// The token the CLI adopted before the restart is dead: release is
	// refused and the stale file is dropped.
	resCLI := st.runCLI(t, "release", "--holder", "inv-five")
	if want := "Error [LEASE_NOT_OWNER]: no lease is currently held\n"; resCLI.code != 1 || resCLI.stderr != want {
		t.Errorf("CLI release with the pre-restart token = exit %d, stderr %q, want exit 1 and %q", resCLI.code, resCLI.stderr, want)
	}
	if tokenFileExists(t, tokenFileFor(t, "inv-five")) {
		t.Error("release on a dead token left the token file behind")
	}

	// The lease is really free: the next driver takes it, and the old
	// holder is now a non-holder there — to the hook as well, with the
	// verdict line that says so.
	clientB := newMCPSession(t, st, "e2e-inv5-B")
	acq = e2eJSON(t, e2eCall(t, clientB, "input_lease_acquire", map[string]any{"holder": "next-driver"}))
	if acq["holder"] != "next-driver" {
		t.Fatalf("the next driver could not take the lease on the restarted server: %v", acq)
	}
	logC := captureServerStderr(t)
	before := st.ext.frameCount()
	if got, want := e2eText(t, e2eCall(t, clientA, "switch_tab", map[string]any{"tab_id": float64(77)})),
		"Error [LEASE_HELD]: holder=next-driver purpose= expires_in_s=120"; got != want {
		t.Errorf("the old holder's switch_tab vs the next driver = %q, want %q", got, want)
	}
	assertWire(t, "the old holder's switch_tab on the restarted server", st.ext.framesSince(before))
	lines := leaseLogLines(t, logC)
	if len(lines) != 1 {
		t.Fatalf("the restarted server logged %d [input_lease] line(s) for one rejection, want exactly 1 (%v)", len(lines), lines)
	}
	assertLeaseLogLine(t, 0, lines[0], e2eLogWant{"strict", "switch_tab", aSession, "reject", "next-driver", "", 1, 120})
	logC.stop()

	// Identity: every call A made after the restart carried A's PRE-restart
	// Mcp-Session-Id — the new instance served an old session, which is why
	// the holder can perceive the loss without re-initializing. The CLI's
	// status invocations (adopt + one before + one after the restart) rode
	// on three sessions of their own; its post-restart release on a fourth.
	for _, tool := range []string{"input_lease_renew", "switch_tab"} {
		if ids := st.sessionIDsOf(tool); len(ids) != 1 || ids[""] || !ids[aSession] {
			t.Errorf("%s rode on sessions %v, want exactly A's pre-restart session %q", tool, ids, aSession)
		}
	}
	if ids := st.sessionIDsOf("input_lease_status"); len(ids) != 4 || ids[""] || !ids[aSession] {
		t.Errorf("input_lease_status rode on sessions %v, want A's %q plus the CLI adopt's and two status'", ids, aSession)
	}
	if ids := st.sessionIDsOf("input_lease_release"); len(ids) != 2 || ids[""] || !ids[aSession] {
		t.Errorf("input_lease_release rode on sessions %v, want A's %q and the CLI release's", ids, aSession)
	}
	if ids := st.sessionIDsOf("input_lease_acquire"); len(ids) != 2 || ids[""] || !ids[aSession] {
		t.Errorf("the acquires rode on sessions %v, want A's %q and B's", ids, aSession)
	}
	if st.ext.connectionCount() < 2 {
		t.Errorf("the extension saw %d connection(s), want >=2 (it reconnected to the new instance)", st.ext.connectionCount())
	}
}

// ---------------------------------------------------------------------------
// I6 — no input_lease section in the config file: enforcement forced off
// ---------------------------------------------------------------------------

// TestE2EConfigWithoutInputLeaseSectionIsForcedOff loads the server's config
// the real way (config.LoadFrom over a file WITHOUT an input_lease section,
// as every pre-P1 deploy.yaml looks), asserts the loader's default mode is
// off, and proves the enforcement is inert end to end: while ANOTHER session
// holds the lease, every foreground form of §2.3 executes for the non-holder
// byte-for-byte like off — the off text, the off wire, no visibility round
// trip — and not one [input_lease] line reaches the server's stderr, while
// the lease tools themselves still work.
func TestE2EConfigWithoutInputLeaseSectionIsForcedOff(t *testing.T) {
	// A config loader that ever wrote under HOME must land in a temp dir,
	// not in the real home.
	t.Setenv("HOME", t.TempDir())
	path := filepath.Join(t.TempDir(), "config.yaml")
	yaml := fmt.Sprintf("token: %q\nserver:\n  http:\n    bind: %q\n", e2eToken, "127.0.0.1:1")
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatalf("writing config: %v", err)
	}
	cfg, err := config.LoadFrom(path)
	if err != nil {
		t.Fatalf("LoadFrom: %v", err)
	}
	if cfg.InputLease.Mode != "off" {
		t.Fatalf("a config without an input_lease section loaded mode %q, want off", cfg.InputLease.Mode)
	}

	st := newLeaseStackWithConfig(t, cfg)
	clientA := newMCPSession(t, st, "e2e-inv6-A")
	clientB := newMCPSession(t, st, "e2e-inv6-B")
	logC := captureServerStderr(t)

	// A holds the lease (the tools exist and work), B does not.
	e2eJSON(t, e2eCall(t, clientA, "input_lease_acquire", map[string]any{"holder": "inv-six"}))
	for _, f := range e2eFGForms() {
		before := st.ext.frameCount()
		text := e2eText(t, e2eCall(t, clientB, f.tool, f.args))
		ok := strings.HasPrefix(text, f.text)
		if !f.prefix {
			ok = text == f.text
		}
		if !ok {
			t.Errorf("%s under a config without input_lease = %q, want the byte-for-byte off text %q", f.name, text, f.text)
		}
		if strings.Contains(text, "LEASE_HELD") || strings.Contains(text, "LEASE_REQUIRED") {
			t.Errorf("%s under a config without input_lease carries a lease verdict: %q", f.name, text)
		}
		assertWire(t, f.name, st.ext.framesSince(before), f.offFrames...)
	}
	if lines := leaseLogLines(t, logC); len(lines) != 0 {
		t.Errorf("the default-off config logged %v, want zero [input_lease] lines", lines)
	}
	aSession := st.onlySessionOf(t, "input_lease_acquire", "A's acquire")
	bSession := st.onlySessionOf(t, "switch_tab", "B's switch_tab")
	if aSession == bSession {
		t.Fatalf("holder and caller rode on the same session %q", aSession)
	}
	logC.stop()
}

// ---------------------------------------------------------------------------
// I7 — a blocked acquire never waits past max_wait_s
// ---------------------------------------------------------------------------

// TestE2EBlockedAcquireNeverWaitsPastMaxWait: with the config's max_wait_s
// lowered to 3, an acquire asking wait_s=100 is clamped to it and answers
// LEASE_HELD within a tight bound (§3.5's structural cap, §11.4 P2-5 "等待
// 时间不超过 max_wait_s（留合理余量）"); and a waiter is woken early by a
// release instead of sitting out its whole wait. Only the clamp leg blocks
// for real seconds and skips under -short; the wake-on-release leg returns
// in a fraction of a second and runs always.
func TestE2EBlockedAcquireNeverWaitsPastMaxWait(t *testing.T) {
	t.Run("clamp", func(t *testing.T) {
		if testing.Short() {
			t.Skip("blocks for max_wait_s (3s) in real time")
		}
		cfg := config.DefaultConfig()
		cfg.InputLease.MaxWaitSecs = 3
		st := newLeaseStackWithConfig(t, cfg)
		clientA := newMCPSession(t, st, "e2e-inv7-holder")
		clientB := newMCPSession(t, st, "e2e-inv7-waiter")
		e2eJSON(t, e2eCall(t, clientA, "input_lease_acquire",
			map[string]any{"holder": "inv-seven", "ttl_s": float64(600)}))

		started := time.Now()
		text := e2eText(t, e2eCall(t, clientB, "input_lease_acquire",
			map[string]any{"holder": "waiter", "wait_s": float64(100)}))
		elapsed := time.Since(started)
		holder, _, _ := e2eHeldFields(t, "clamped acquire", text, "Error")
		if holder != "inv-seven" {
			t.Errorf("clamped acquire named holder %q, want inv-seven", holder)
		}
		if elapsed > 6*time.Second {
			t.Errorf("the blocked acquire returned after %v, want <= max_wait_s (3s) + margin", elapsed)
		}
		if elapsed < 2500*time.Millisecond {
			t.Errorf("the blocked acquire returned after %v, want ~max_wait_s (it must really have waited)", elapsed)
		}
		st.assertDistinctSessions(t, "input_lease_acquire", 2)
	})

	t.Run("wake-on-release", func(t *testing.T) {
		st := newLeaseStack(t, "strict")
		clientA := newMCPSession(t, st, "e2e-inv7-rel-holder")
		clientB := newMCPSession(t, st, "e2e-inv7-rel-waiter")
		e2eJSON(t, e2eCall(t, clientA, "input_lease_acquire",
			map[string]any{"holder": "inv-seven", "ttl_s": float64(600)}))

		type outcome struct {
			text    string
			err     error
			elapsed time.Duration
		}
		out := make(chan outcome, 1)
		acquiresBefore := st.arrivals("input_lease_acquire")
		go func() {
			started := time.Now()
			req := map[string]any{"holder": "waiter", "wait_s": float64(2)}
			cctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			creq := callToolReq("input_lease_acquire", req)
			res, err := clientB.CallTool(cctx, creq)
			if err != nil {
				out <- outcome{err: err, elapsed: time.Since(started)}
				return
			}
			var parts []string
			for _, c := range res.Content {
				if tc, ok := c.(mcplib.TextContent); ok {
					parts = append(parts, tc.Text)
				}
			}
			out <- outcome{text: strings.Join(parts, "\n"), elapsed: time.Since(started)}
		}()
		// Release once the waiter's acquire has REACHED the server (the
		// arrival log, not a fixed sleep), plus a short grace so the
		// handler is parked in its wait when the release lands. The verdict
		// does not hinge on that grace: a release that arrives before the
		// waiter parks lets it take the lease on its first check — the same
		// observable. What it hinges on is the time: a waiter that is NOT
		// woken by the release sleeps out its whole wait_s.
		deadline := time.Now().Add(5 * time.Second)
		for st.arrivals("input_lease_acquire") == acquiresBefore {
			if time.Now().After(deadline) {
				t.Fatal("the waiter's acquire never reached the server")
			}
			time.Sleep(5 * time.Millisecond)
		}
		time.Sleep(150 * time.Millisecond)
		e2eCall(t, clientA, "input_lease_release", nil)

		select {
		case o := <-out:
			if o.err != nil {
				t.Fatalf("waiter's acquire failed: %v", o.err)
			}
			var m map[string]any
			if json.Unmarshal([]byte(o.text), &m) != nil || m["holder"] != "waiter" {
				t.Fatalf("waiter's acquire = %q, want a success for holder waiter (woken by the release)", o.text)
			}
			if o.elapsed >= 2*time.Second {
				t.Errorf("the waiter took %v, want it woken by the release well before its 2s wait_s", o.elapsed)
			}
		case <-time.After(15 * time.Second):
			t.Fatal("the waiter never returned")
		}
		st.assertDistinctSessions(t, "input_lease_acquire", 2)
	})
}

// callToolReq builds the request the raw client goroutine above needs (it
// cannot use e2eCall, which runs on the test goroutine only).
func callToolReq(name string, args map[string]any) mcplib.CallToolRequest {
	req := mcplib.CallToolRequest{}
	req.Params.Name = name
	req.Params.Arguments = args
	return req
}

// ---------------------------------------------------------------------------
// The invariant → test mapping, checked against the repo's actual test funcs
// ---------------------------------------------------------------------------

// invariantsP2Rows maps each §7 P2-row invariant to the end-to-end test
// functions that are its evidence: tests in this package (internal/mcp) and
// explicit references into internal/cli's real-transport e2e family (I3's
// CLI face). TestInvariantsP2HaveEndToEndCoverage fails if any referenced
// function does not exist, so renaming or deleting a piece of evidence
// breaks the table loudly instead of rotting silently.
//
// What each row really proves, end to end (the row is only as honest as
// this):
//
//	I1 — under strict, every registered tool that is not a foreground
//	     form executes for a non-holder (nobody holds / someone else
//	     holds) and logs nothing; the registered tool set equals this
//	     layer's classified set.
//	I2 — a second session gets LEASE_HELD on acquire and LEASE_NOT_OWNER
//	     on renew / release, a wrong lease_id is refused even for the
//	     holder's session and the right one authorizes another session; a
//	     ttl_s=10 lease really expires (status free, former holder refused,
//	     next driver takes it); of two concurrent acquires exactly one
//	     wins.
//	I3 — the two "lease unavailable" shapes reach an MCP session as the
//	     same errors the CLI classifies (-32602 tool not found from an old
//	     binary, on the tool call only; a dial error from an unreachable
//	     server), and the CLI face — on the real transport — degrades on
//	     exactly those two and on nothing else (401/403, 5xx and a timeout
//	     are hard errors).
//	I4 — targeting is the same before / during / after a lease; lock_tab /
//	     unlock_tab leave the lease alone; the hook's visibility query
//	     does not move the caller's targeting.
//	I5 — the listener really closes and a new instance binds the same
//	     address (the old holder's next call dials a fresh connection;
//	     before the restart it reused one); that holder's status / renew /
//	     release and the CLI's status / release all report the loss, and
//	     the lease is free for the next driver.
//	I6 — a file without an input_lease section loads mode=off and every
//	     foreground form is inert (off text, off wire, zero log lines);
//	     in strict exactly the six foreground forms are rejected while
//	     everything else is not.
//	I7 — a blocked acquire returns within max_wait_s + margin, and a
//	     release wakes a waiter well before its wait_s.
var invariantsP2Rows = []struct {
	invariant string
	// dir is relative to this package's directory.
	dir   string
	tests []string
}{
	{"I1", ".", []string{"TestE2EStrictNeverRejectsNonForegroundTools", "TestE2EStrictRejectionSetIsExactlySection23"}},
	{"I2", ".", []string{"TestE2ELeaseSingleTenantAndExpiry"}},
	{"I3", ".", []string{"TestE2EMCPFaceSeesTheLeaseUnavailableShapes"}},
	{"I3", "../cli", []string{
		"TestE2EOldBinaryDegrades",
		"TestE2EUnreachableDegrades",
		"TestE2EAuthFailureDoesNotDegrade",
		"TestE2EForbiddenDoesNotDegrade",
		"TestE2EServerErrorDoesNotDegrade",
		"TestE2EHTTPTimeoutDoesNotDegrade",
	}},
	{"I4", ".", []string{"TestE2ELeaseDoesNotMoveTabTargeting"}},
	{"I5", ".", []string{"TestE2EServerRestartDropsTheLease"}},
	{"I6", ".", []string{"TestE2EConfigWithoutInputLeaseSectionIsForcedOff", "TestE2EStrictRejectionSetIsExactlySection23"}},
	{"I7", ".", []string{"TestE2EBlockedAcquireNeverWaitsPastMaxWait"}},
}

// testFuncsInDir parses the *_test.go files of dir and returns every top-level
// Test function name (go/parser, no toolchain needed at run time).
func testFuncsInDir(t *testing.T, dir string) map[string]bool {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("reading %s: %v", dir, err)
	}
	names := map[string]bool{}
	fset := token.NewFileSet()
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(dir, entry.Name()), nil, 0)
		if err != nil {
			t.Fatalf("parsing %s: %v", entry.Name(), err)
		}
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv != nil || !strings.HasPrefix(fn.Name.Name, "Test") {
				continue
			}
			names[fn.Name.Name] = true
		}
	}
	return names
}

// TestInvariantsP2HaveEndToEndCoverage is the structured §7 P2 row: every
// invariant's evidence must exist as an actual test function in the named
// package's test files.
func TestInvariantsP2HaveEndToEndCoverage(t *testing.T) {
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate this test file")
	}
	base := filepath.Dir(thisFile)

	byDir := map[string]map[string]bool{}
	seen := map[string]bool{}
	for _, row := range invariantsP2Rows {
		if _, done := byDir[row.dir]; !done {
			byDir[row.dir] = testFuncsInDir(t, filepath.Join(base, row.dir))
		}
		if len(row.tests) == 0 {
			t.Errorf("%s: the mapping row carries no test", row.invariant)
		}
		for _, name := range row.tests {
			if !byDir[row.dir][name] {
				t.Errorf("%s: evidence test %s does not exist in %s (%d test funcs found there)", row.invariant, name, row.dir, len(byDir[row.dir]))
			}
		}
		seen[row.invariant] = true
	}
	// Every invariant of the P2 row is covered — no silent gaps.
	for _, inv := range []string{"I1", "I2", "I3", "I4", "I5", "I6", "I7"} {
		if !seen[inv] {
			t.Errorf("invariant %s has no row in the P2 mapping", inv)
		}
	}
}
