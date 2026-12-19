// P2-5 (docs/PLAN-INPUT-LEASE.md §11.4): the end-to-end proofs for §7's P2
// row — invariants I1–I7 each get one e2e test here or an explicit reference
// to an existing one, and TestInvariantsP2HaveEndToEndCoverage pins the
// whole mapping against the actual test functions found in the repo.
//
//	I1 → TestE2EStrictNeverRejectsNonForegroundTools (e2e_lease_test.go: the
//	     16 read-only / background / lock / status tools) and
//	     TestE2EStrictRejectionSetIsExactlySection23 (e2e_modes_test.go: the
//	     non-foreground FORMS of the foreground tools — a locked navigate,
//	     a locked new_tab, close_tab of a background tab)
//	I2 → TestE2ELeaseSingleTenantAndExpiry (this file)
//	I3 → internal/cli's TestE2E*Degraded/DoesNotDegrade family (the CLI on
//	     the real transport against an old binary, a refused port, 401/403,
//	     a 5xx and a hanging server)
//	I4 → TestE2ELeaseDoesNotMoveTabTargeting (this file)
//	I5 → TestE2EServerRestartDropsTheLease (this file)
//	I6 → TestE2EConfigWithoutInputLeaseSectionIsForcedOff (this file: the
//	     default) and TestE2EStrictRejectionSetIsExactlySection23 (the
//	     rejection set)
//	I7 → TestE2EBlockedAcquireNeverWaitsPastMaxWait (this file)
package mcp_test

import (
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ety001/hermes-browser/internal/config"
	mcpclient "github.com/mark3labs/mcp-go/client"
	mcplib "github.com/mark3labs/mcp-go/mcp"
)

// ---------------------------------------------------------------------------
// I2 — at most one lease; non-holders cannot renew or release; expiry is real
// ---------------------------------------------------------------------------

// TestE2ELeaseSingleTenantAndExpiry drives §3.1's rules R1–R4 over the real
// transport: a second session gets LEASE_HELD on acquire, LEASE_NOT_OWNER on
// renew and release (and the holder's lease is untouched by both), a lease
// with ttl_s=10 (the lower clamp) is really gone ~10s later — status reports
// it free and the next driver takes it, the former holder's renew then
// failing LEASE_NOT_OWNER — and a race of two acquires lets exactly one win.
// Skipped under -short: the expiry leg waits out a real 10-second TTL, the
// shortest the Manager accepts (docs/PLAN §11.4 P2-5: "接受一次约 10 秒的等待").
func TestE2ELeaseSingleTenantAndExpiry(t *testing.T) {
	if testing.Short() {
		t.Skip("waits out a real 10s TTL")
	}
	st := newLeaseStack(t, "strict")
	clientA := newMCPSession(t, st, "e2e-inv2-A")
	clientB := newMCPSession(t, st, "e2e-inv2-B")

	acq := e2eJSON(t, e2eCall(t, clientA, "input_lease_acquire",
		map[string]any{"holder": "inv-two", "ttl_s": float64(600)}))
	if acq["holder"] != "inv-two" {
		t.Fatalf("acquire = %v, want holder inv-two", acq)
	}

	// B cannot renew or release A's lease; A's lease is untouched by both.
	for _, tool := range []string{"input_lease_renew", "input_lease_release"} {
		text := e2eText(t, e2eCall(t, clientB, tool, nil))
		if !strings.HasPrefix(text, "Error [LEASE_NOT_OWNER]: ") || !strings.Contains(text, "inv-two") {
			t.Errorf("B's %s = %q, want LEASE_NOT_OWNER naming inv-two", tool, text)
		}
	}
	// A wrong token authorizes nobody — not even the holder's own session (a
	// presented lease_id is authoritative and replaces the session check,
	// §3.2): B and A alike are refused, whatever they present.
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
		t.Errorf("holder's status after B's rejected calls = %v, want held by inv-two for the caller", stt)
	}
	st.assertDistinctSessions(t, "input_lease_renew", 2)

	// B cannot take it either (R1: at most one lease).
	text := e2eText(t, e2eCall(t, clientB, "input_lease_acquire", map[string]any{"holder": "inv-two-b"}))
	holder, purpose, _ := e2eHeldFields(t, "B's blocked acquire", text, "Error")
	if holder != "inv-two" || purpose != "" {
		t.Errorf("B's blocked acquire named holder=%q purpose=%q, want inv-two with no purpose", holder, purpose)
	}

	// Expiry (R3): release, take a ttl_s=10 lease, wait it out.
	e2eCall(t, clientA, "input_lease_release", nil)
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

	// The former holder is nobody now: its renew fails, the next driver
	// takes the lease.
	text = e2eText(t, e2eCall(t, clientA, "input_lease_renew", nil))
	if !strings.HasPrefix(text, "Error [LEASE_NOT_OWNER]: ") || !strings.Contains(text, "no lease is currently held") {
		t.Errorf("expired holder's renew = %q, want LEASE_NOT_OWNER with the no-lease reason", text)
	}
	acq = e2eJSON(t, e2eCall(t, clientB, "input_lease_acquire", map[string]any{"holder": "next-driver"}))
	if acq["holder"] != "next-driver" {
		t.Fatalf("the next driver could not take the expired lease: %v", acq)
	}
	e2eCall(t, clientB, "input_lease_release", nil)

	// R1 under contention: two sessions acquire simultaneously, exactly one
	// wins and the other gets LEASE_HELD.
	e2eCall(t, clientB, "input_lease_release", nil)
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
		if strings.HasPrefix(o.text, "{") {
			wins++
		} else if strings.HasPrefix(o.text, "Error [LEASE_HELD]: ") {
			held++
		}
	}
	if wins != 1 || held != 1 {
		t.Errorf("concurrent acquires = %v, want exactly one JSON success and one LEASE_HELD", out)
	}
}

// ---------------------------------------------------------------------------
// I4 — the lease does not move tab targeting; the lock does not touch the lease
// ---------------------------------------------------------------------------

// TestE2ELeaseDoesNotMoveTabTargeting: a locked session's get_content hits
// the same tab before the lease, while it is held, and after it is
// released; and lock_tab / unlock_tab leave input_lease_status untouched
// both ways (the two directions of the orthogonality, §2.2 / I4).
func TestE2ELeaseDoesNotMoveTabTargeting(t *testing.T) {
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
	targets := frameTabIDs(st.ext.framesSince(before), "get_content")
	if len(targets) != 1 || targets[0] != 33 {
		t.Fatalf("get_content before acquiring hit %v, want [33]", targets)
	}

	e2eCall(t, client, "input_lease_acquire", map[string]any{"holder": "inv-four"})
	before = st.ext.frameCount()
	text = e2eText(t, e2eCall(t, client, "get_content", nil))
	if got, want := text, "e2e content of tab 33"; got != want {
		t.Errorf("get_content after acquiring = %q, want %q (the lease must not move targeting)", got, want)
	}
	targets = frameTabIDs(st.ext.framesSince(before), "get_content")
	if len(targets) != 1 || targets[0] != 33 {
		t.Errorf("get_content after acquiring hit %v, want [33]", targets)
	}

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
	targets = frameTabIDs(st.ext.framesSince(before), "get_content")
	if len(targets) != 1 || targets[0] != 33 {
		t.Errorf("get_content after releasing hit %v, want [33]", targets)
	}
	st.assertDistinctSessions(t, "get_content", 1)
}

// ---------------------------------------------------------------------------
// I5 — a server restart drops the lease, and the holder can tell
// ---------------------------------------------------------------------------

// TestE2EServerRestartDropsTheLease: the lease lives in the server process.
// Instance 1 holds a lease for an MCP session and (by adopted token) for the
// CLI; restart() replaces everything behind the listener — hub, MCP server
// with its lease Manager, HTTP handler — with a fresh instance at the same
// bind address, and the (same) extension reconnects to it. Then:
//
//   - the old holder's session, still talking to the same URL, sees the
//     loss through every read it has: status says free and not its own,
//     renew and release answer LEASE_NOT_OWNER "no lease is currently held";
//   - the CLI face, with the same config file, sees the same world: `lease
//     status` prints held: false, and `release` on the pre-restart token is
//     refused as LEASE_NOT_OWNER (the dead token file is dropped);
//   - the lease is really free: a new session takes it, and the old holder
//     is a non-holder on the restarted instance.
func TestE2EServerRestartDropsTheLease(t *testing.T) {
	e2eHome(t)
	st := newLeaseStack(t, "strict")
	clientA := newMCPSession(t, st, "e2e-inv5-A")
	acq := e2eJSON(t, e2eCall(t, clientA, "input_lease_acquire", map[string]any{"holder": "inv-five"}))
	leaseID, _ := acq["lease_id"].(string)
	if leaseID == "" {
		t.Fatalf("acquire returned no lease_id: %v", acq)
	}
	// The CLI joins by token (§3.2's mixed flow) and sees the held lease.
	if res := st.runCLI(t, "adopt", "--holder", "inv-five", "--lease-id", leaseID); res.code != 0 {
		t.Fatalf("CLI adopt before the restart = exit %d, stderr %q", res.code, res.stderr)
	}
	if res := st.runCLI(t, "status"); res.code != 0 || !strings.Contains(res.stdout, "held: true") {
		t.Fatalf("CLI status before the restart = exit %d, stdout %q, want held: true", res.code, res.stdout)
	}
	stt := e2eJSON(t, e2eCall(t, clientA, "input_lease_status", nil))
	if stt["held"] != true || stt["owner_is_caller"] != true {
		t.Fatalf("status on instance 1 = %v, want held by the caller", stt)
	}

	st.restart(t)

	// The old holder perceives the loss — same URL, same client session,
	// new instance behind it.
	stt = e2eJSON(t, e2eCall(t, clientA, "input_lease_status", nil))
	if stt["held"] != false || stt["holder"] != "" || stt["owner_is_caller"] != false {
		t.Errorf("the old holder's status on the restarted server = %v, want held=false, no holder, not the caller's", stt)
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
	res := st.runCLI(t, "release", "--holder", "inv-five")
	if want := "Error [LEASE_NOT_OWNER]: no lease is currently held\n"; res.code != 1 || res.stderr != want {
		t.Errorf("CLI release with the pre-restart token = exit %d, stderr %q, want exit 1 and %q", res.code, res.stderr, want)
	}
	if tokenFileExists(t, tokenFileFor(t, "inv-five")) {
		t.Error("release on a dead token left the token file behind")
	}

	// The lease is really free: the next driver takes it, and the old
	// holder is now a non-holder there.
	clientB := newMCPSession(t, st, "e2e-inv5-B")
	acq = e2eJSON(t, e2eCall(t, clientB, "input_lease_acquire", map[string]any{"holder": "next-driver"}))
	if acq["holder"] != "next-driver" {
		t.Fatalf("the next driver could not take the lease on the restarted server: %v", acq)
	}
	if got, want := e2eText(t, e2eCall(t, clientA, "switch_tab", map[string]any{"tab_id": float64(77)})),
		"Error [LEASE_HELD]: holder=next-driver purpose= expires_in_s=120"; got != want {
		t.Errorf("the old holder's switch_tab vs the next driver = %q, want %q", got, want)
	}
	aSession := st.onlySessionOf(t, "input_lease_renew", "the old holder's renew calls")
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
	clearLeaseEnv(t) // an exported HB_INPUT_LEASE_MODE would flip the default under test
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
// release instead of sitting out its whole wait. Skipped under -short.
func TestE2EBlockedAcquireNeverWaitsPastMaxWait(t *testing.T) {
	if testing.Short() {
		t.Skip("blocks up to max_wait_s in real time")
	}

	t.Run("clamp", func(t *testing.T) {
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
		// Release only once the waiter's acquire has REACHED the server (the
		// arrival log, not a fixed sleep) — then a short grace for the
		// handler to park in its wait.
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
			if o.elapsed < 150*time.Millisecond {
				t.Errorf("the waiter took %v: it cannot have been parked before the release", o.elapsed)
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
// degradation paths). TestInvariantsP2HaveEndToEndCoverage fails if any
// referenced function does not exist, so renaming or deleting a piece of
// evidence breaks the table loudly instead of rotting silently.
//
// What each row really proves, end to end (the row is only as honest as
// this): I1 — under strict, every registered tool that is not a foreground
// form executes for a non-holder and logs nothing; I2 — a second session
// gets LEASE_HELD / LEASE_NOT_OWNER (with or without a token), a ttl_s=10
// lease really expires, exactly one of two concurrent acquires wins; I3 —
// the CLI face degrades on exactly the two "unavailable" shapes and on
// nothing else, over the real transport (the MCP face sees the same
// mcp-go -32602 / connection error on the same HTTP path; what an MCP
// driver DOES with it is the drivers' code, P1.5); I4 — targeting is the
// same before / during / after a lease, and lock_tab / unlock_tab leave the
// lease alone; I5 — after a restart at the same address the old holder's
// status / renew / release and the CLI's status / release all report the
// loss, and the lease is free for the next driver; I6 — a file without an
// input_lease section loads mode=off and every foreground form is inert
// (off text, off wire, zero log lines), and in strict exactly the six
// foreground forms are rejected while everything else is not; I7 — a
// blocked acquire returns within max_wait_s + margin and a release wakes a
// waiter early.
var invariantsP2Rows = []struct {
	invariant string
	// dir is relative to this package's directory.
	dir   string
	tests []string
}{
	{"I1", ".", []string{"TestE2EStrictNeverRejectsNonForegroundTools", "TestE2EStrictRejectionSetIsExactlySection23"}},
	{"I2", ".", []string{"TestE2ELeaseSingleTenantAndExpiry"}},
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
	}
	// Every invariant of the P2 row is covered — no silent gaps.
	for _, inv := range []string{"I1", "I2", "I3", "I4", "I5", "I6", "I7"} {
		found := false
		for _, row := range invariantsP2Rows {
			if row.invariant == inv {
				found = true
			}
		}
		if !found {
			t.Errorf("invariant %s has no row in the P2 mapping", inv)
		}
	}
}
