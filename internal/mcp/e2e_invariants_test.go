// P2-5 (docs/PLAN-INPUT-LEASE.md §11.4): the end-to-end proofs for §7's P2
// row — invariants I1–I7 each get one e2e test here or an explicit reference
// to an existing one, and TestInvariantsP2HaveEndToEndCoverage pins the
// whole mapping against the actual test functions found in the repo.
//
//	I1 → TestE2EStrictNeverRejectsNonForegroundTools (e2e_lease_test.go)
//	I2 → TestE2ELeaseSingleTenantAndExpiry (this file)
//	I3 → internal/cli's TestE2E*Degraded/DoesNotDegrade family (the CLI on
//	     the real transport against an old binary, a refused port, 401/403,
//	     a 5xx and a hanging server)
//	I4 → TestE2ELeaseDoesNotMoveTabTargeting (this file) plus scenario 1/2
//	     in e2e_lease_test.go for the lock side of the orthogonality
//	I5 → TestE2EServerRestartDropsTheLease (this file)
//	I6 → TestE2EConfigWithoutInputLeaseSectionIsForcedOff (this file)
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
	stt := e2eJSON(t, e2eCall(t, clientA, "input_lease_status", nil))
	if stt["held"] != true || stt["owner_is_caller"] != true || stt["holder"] != "inv-two" {
		t.Errorf("holder's status after B's rejected calls = %v, want held by inv-two for the caller", stt)
	}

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
// the same tab before and after it acquires the lease, and lock_tab /
// unlock_tab leave input_lease_status untouched (both directions of the
// orthogonality, §2.2 / I4).
func TestE2ELeaseDoesNotMoveTabTargeting(t *testing.T) {
	st := newLeaseStack(t, "off")
	client := newMCPSession(t, st, "e2e-inv4")

	e2eCall(t, client, "lock_tab", map[string]any{"tab_id": float64(33)})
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

	e2eCall(t, client, "unlock_tab", nil)
	stt := e2eJSON(t, e2eCall(t, client, "input_lease_status", nil))
	if stt["held"] != true || stt["owner_is_caller"] != true || stt["holder"] != "inv-four" {
		t.Errorf("status after unlock_tab = %v, want still held by the caller (the lock must not touch the lease)", stt)
	}

	e2eCall(t, client, "input_lease_release", nil)
	stt = e2eJSON(t, e2eCall(t, client, "input_lease_status", nil))
	if stt["held"] != false {
		t.Errorf("status after release = %v, want held=false", stt)
	}
}

// ---------------------------------------------------------------------------
// I5 — a server restart drops the lease
// ---------------------------------------------------------------------------

// TestE2EServerRestartDropsTheLease: the lease lives in the server process.
// Take one on instance 1, stop it, start a same-config instance 2 (its own
// hub and extension) and both the MCP status and the CLI's status report a
// free lease there.
func TestE2EServerRestartDropsTheLease(t *testing.T) {
	e2eHome(t)
	st1 := newLeaseStack(t, "strict")
	clientA := newMCPSession(t, st1, "e2e-inv5-A")
	e2eJSON(t, e2eCall(t, clientA, "input_lease_acquire", map[string]any{"holder": "inv-five"}))

	stt := e2eJSON(t, e2eCall(t, clientA, "input_lease_status", nil))
	if stt["held"] != true {
		t.Fatalf("status on instance 1 = %v, want held", stt)
	}

	// "Restart": stop instance 1's HTTP endpoint and drop its extension, then
	// start a same-config instance 2 with fresh state. Close A's session
	// first so its cleanup DELETE does not hit the already-stopped endpoint.
	_ = clientA.Close()
	st1.ts.Close()
	st1.ext.dropConn()
	st1.waitExtGone(t)

	st2 := newLeaseStack(t, "strict")
	clientB := newMCPSession(t, st2, "e2e-inv5-B")
	stt = e2eJSON(t, e2eCall(t, clientB, "input_lease_status", nil))
	if stt["held"] != false || stt["holder"] != "" {
		t.Errorf("status on the restarted server = %v, want held=false with no holder", stt)
	}
	// And the CLI sees the same world (its config points at instance 2's
	// address, so this exercises the CLI's own load → dial → status path).
	res := st2.runCLI(t, "status")
	if res.code != 0 || !strings.Contains(res.stdout, "held: false") {
		t.Errorf("CLI status after the restart = exit %d, stdout %q, want held: false", res.code, res.stdout)
	}
}

// ---------------------------------------------------------------------------
// I6 — no input_lease section in the config file: enforcement forced off
// ---------------------------------------------------------------------------

// TestE2EConfigWithoutInputLeaseSectionIsForcedOff loads the server's config
// the real way (config.LoadFrom over a file WITHOUT an input_lease section,
// as every pre-P1 deploy.yaml looks), asserts the loader's default mode is
// off, and proves the enforcement is inert end to end: a non-holder's
// switch_tab executes byte-for-byte like off and not one [input_lease] line
// reaches the server's stderr, while the lease tools themselves still work.
func TestE2EConfigWithoutInputLeaseSectionIsForcedOff(t *testing.T) {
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
	before := st.ext.frameCount()
	text := e2eText(t, e2eCall(t, clientB, "switch_tab", map[string]any{"tab_id": float64(77)}))
	if got, want := text, switchTabOffText; got != want {
		t.Errorf("switch_tab under a config without input_lease = %q, want the byte-for-byte off text %q", got, want)
	}
	if got := frameTabIDs(st.ext.framesSince(before), "switch_tab"); len(got) != 1 || got[0] != 77 {
		t.Errorf("switch_tab frames = %v, want [77] (executed)", got)
	}
	if lines := leaseLogLines(t, logC); len(lines) != 0 {
		t.Errorf("the default-off config logged %v, want zero [input_lease] lines", lines)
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
		time.Sleep(300 * time.Millisecond) // let the waiter reach its blocking wait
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
var invariantsP2Rows = []struct {
	invariant string
	// dir is relative to this package's directory.
	dir   string
	tests []string
}{
	{"I1", ".", []string{"TestE2EStrictNeverRejectsNonForegroundTools"}},
	{"I2", ".", []string{"TestE2ELeaseSingleTenantAndExpiry"}},
	{"I3", "../cli", []string{
		"TestE2EOldBinaryDegrades",
		"TestE2EUnreachableDegrades",
		"TestE2EAuthFailureDoesNotDegrade",
		"TestE2EForbiddenDoesNotDegrade",
		"TestE2EServerErrorDoesNotDegrade",
		"TestE2EHTTPTimeoutDoesNotDegrade",
	}},
	{"I4", ".", []string{"TestE2ELeaseDoesNotMoveTabTargeting", "TestE2ETwoSessionsLockDifferentTabsConcurrently"}},
	{"I5", ".", []string{"TestE2EServerRestartDropsTheLease"}},
	{"I6", ".", []string{"TestE2EConfigWithoutInputLeaseSectionIsForcedOff"}},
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
