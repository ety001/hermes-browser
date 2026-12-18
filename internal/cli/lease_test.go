// The P1-9 functional matrix over the REAL transport: every CLI invocation
// goes through cli.Run → openSession → the real mcp-go client → an
// in-process server built the way cmd/server/main.go builds it
// (mcp.NewServer → NewStreamableHTTPServer → auth middleware), with a real
// config file and a real token, HOME pointed at a temp dir. The session
// seam (openSessionFunc) is never replaced — run_test.go already covers the
// subcommand logic with a scripted session; this file pins what only a real
// round trip can prove (docs/PLAN-INPUT-LEASE.md §3.3, §6 "集成").
//
// Scenario map (P1-9):
//  1. TestLeaseCLIAcquireBlocksExecUntilRelease — A acquire → B exec
//     exits 75 without running → A release → B exec runs (the mutex).
//  2. TestLeaseCLIReleaseForce — every outcome of release --force.
//  3. TestLeaseCLIStatusJSONFields — status --json complete in both
//     states, human-readable output usable.
//  4. TestLeaseCLIAdoptMixedFlow / …FromAnotherHome / …Rejects… — adopt is
//     read-only, succeeds on both paths, and every failure branch exits 1
//     without a token file.
//  5. TestLeaseCLIExecRenewsBeyondOneTTL — a command longer than one TTL
//     survives because exec keeps renewing while it runs.
//  6. The degradation pair of §3.7 is e2e_test.go's TestE2EOldBinaryDegrades
//     (degrades AND runs the command) and TestE2EAuthFailureDoesNotDegrade
//     (401: exit 1, command NOT run) — both real-server, not duplicated.
//  7. TestLeaseCLIBinaryAcceptsBothConfigFlagForms — every `-c` spelling
//     through the real main.go dispatch, and main.go's exit codes.
//  8. TestLeaseCLITokenFilesAndExitCodes — exit codes and token file
//     permissions/side effects.
//
// Beyond the planned list — each one a regression a scripted session cannot
// show, because it lives in state only the real server holds or in real
// time (§3.1 R3/R4/R6, §3.8):
//  9. TestLeaseCLIWrongTokenIsRefused — a wrong lease_id renews nothing
//     and releases nothing (R4).
//  10. TestLeaseCLIStaleTokenFallsBackToAcquire — a token the server no
//     longer knows is forgotten, never kept (R6).
//  11. TestLeaseCLIExpiredLeaseIsGoneAtEveryEntry — an expired lease is dead
//     whichever entry point comes first, and a waiting driver is woken at
//     the expiry instant (R3).
//  12. TestLeaseCLIWaiterWakesOnRelease / …WaitTimesOutNamingTheHolder —
//     `--wait` end to end.
//  13. TestLeaseCLIConcurrentExecsExactlyOneRuns — the mutex under real
//     concurrency.
//  14. TestLeaseCLIRenewalLosingTheLeaseIsReportedNotFatal — the lease is
//     taken away while a command runs.
package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	mcpclient "github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	mcplib "github.com/mark3labs/mcp-go/mcp"
)

// freeStatusRendering is the human-readable status of a free lease.
const freeStatusRendering = "held: false\nholder: \npurpose: \nacquired_at: \nexpires_in_s: 0\nowner_is_caller: false\n"

var (
	// leaseIDPattern is the shape of every lease_id the server hands out
	// (internal/lease newToken: 16 random bytes as hex).
	leaseIDPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)
	// heldLinePattern is the complete LEASE_HELD text, which the CLI
	// passes through to stderr verbatim (§3.3).
	heldLinePattern = regexp.MustCompile(`(?:^|\n)Error \[LEASE_HELD\]: holder=(\S*) purpose=(\S*) expires_in_s=(\d+)\n?$`)
)

// mcpAgent is an mcp-go client session shaped like a driver agent
// (§3.2's "MCP 会话型驱动"): it authenticates with the Bearer credential
// on every request — the same bearerTransport the CLI itself uses, so
// even the session-terminating DELETE reaches the server. A lease taken
// through it is session-bound: no token file exists anywhere on disk,
// which is exactly what release --force must report.
type mcpAgent struct {
	c *mcpclient.Client
}

// newMCPAgent starts and initializes one agent session against url.
func newMCPAgent(t *testing.T, url string) *mcpAgent {
	t.Helper()
	httpClient := &http.Client{
		Timeout:   30 * time.Second,
		Transport: &bearerTransport{token: e2eToken, base: http.DefaultTransport},
	}
	c, err := mcpclient.NewStreamableHttpClient(url, transport.WithHTTPBasicClient(httpClient))
	if err != nil {
		t.Fatalf("agent client: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := c.Start(ctx); err != nil {
		t.Fatalf("agent start: %v", err)
	}
	initReq := mcplib.InitializeRequest{}
	initReq.Params.ClientInfo = mcplib.Implementation{Name: "lease-agent", Version: "0"}
	if _, err := c.Initialize(ctx, initReq); err != nil {
		t.Fatalf("agent initialize: %v", err)
	}
	return &mcpAgent{c: c}
}

// callTool invokes one tool and returns its single text entry.
func (a *mcpAgent) callTool(t *testing.T, name string, args map[string]any) string {
	t.Helper()
	req := mcplib.CallToolRequest{}
	req.Params.Name = name
	req.Params.Arguments = args
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := a.c.CallTool(ctx, req)
	if err != nil {
		t.Fatalf("agent call %s: %v", name, err)
	}
	text, err := resultText(res)
	if err != nil {
		t.Fatalf("agent call %s: %v", name, err)
	}
	return text
}

// acquireViaMCP takes the lease the way an MCP-session driver does and
// returns the acquire tool's JSON reply — which carries the lease_id
// (internal/mcp/lease_tools.go leaseAcquireResult), so the mixed flow's
// step 2 (CLI adopt) has a token to register. ttlSecs 0 means the server
// default.
func (a *mcpAgent) acquireViaMCP(t *testing.T, holder string, ttlSecs int) acquireResult {
	t.Helper()
	args := map[string]any{"holder": holder}
	if ttlSecs > 0 {
		args["ttl_s"] = float64(ttlSecs)
	}
	text := a.callTool(t, "input_lease_acquire", args)
	var res acquireResult
	if err := json.Unmarshal([]byte(text), &res); err != nil {
		t.Fatalf("acquire reply %q: %v", text, err)
	}
	if !leaseIDPattern.MatchString(res.LeaseID) {
		t.Fatalf("acquire reply %q carried no usable lease_id", text)
	}
	return res
}

// statusSnapshot runs `status --json` through the real CLI and decodes
// the tool's JSON into the CLI's own view of it.
func statusSnapshot(t *testing.T, s *e2eServer) statusResult {
	t.Helper()
	res := s.runCLI(t, "status", "--json")
	if res.code != ExitOK {
		t.Fatalf("status --json = exit %d, stderr %q", res.code, res.stderr)
	}
	var st statusResult
	if err := json.Unmarshal([]byte(strings.TrimSpace(res.stdout)), &st); err != nil {
		t.Fatalf("status --json output %q: %v", res.stdout, err)
	}
	return st
}

// heldLine parses the LEASE_HELD line the CLI passed to stderr.
func heldLine(t *testing.T, stderr string) (holder, purpose string, expiresInS int) {
	t.Helper()
	m := heldLinePattern.FindStringSubmatch(stderr)
	if m == nil {
		t.Fatalf("stderr %q is not the `Error [LEASE_HELD]: holder=… purpose=… expires_in_s=…` line", stderr)
	}
	expiresInS, _ = strconv.Atoi(m[3])
	return m[1], m[2], expiresInS
}

// expiresMessagePattern is the "…, expiring in N seconds" tail both
// release --force refusals end with.
var expiresMessagePattern = regexp.MustCompile(`将在 (\d+) 秒后过期\n$`)

// expiresInMessage returns the remaining seconds in a --force refusal.
func expiresInMessage(t *testing.T, stderr string) (int, bool) {
	t.Helper()
	m := expiresMessagePattern.FindStringSubmatch(stderr)
	if m == nil {
		t.Errorf("stderr %q does not end with the remaining-seconds message", stderr)
		return 0, false
	}
	n, _ := strconv.Atoi(m[1])
	return n, true
}

// assertTokenFile returns the holder's saved lease_id: the file exists and
// holds a well-formed id.
func assertTokenFile(t *testing.T, holder string) string {
	t.Helper()
	path, err := leaseTokenPath(holder)
	if err != nil {
		t.Fatalf("leaseTokenPath(%q): %v", holder, err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("token file for %q: %v; want the saved lease_id", holder, err)
	}
	id := strings.TrimSpace(string(data))
	if !leaseIDPattern.MatchString(id) {
		t.Fatalf("token file for %q holds %q; want a 32-hex lease_id", holder, id)
	}
	return id
}

// assertNoTokenFile fails the test when holder's token file exists at all
// — an empty or unusable file counts as existing (checked with Stat, not
// through loadLeaseToken, which reports such a file as "no token").
func assertNoTokenFile(t *testing.T, holder string) {
	t.Helper()
	path, err := leaseTokenPath(holder)
	if err != nil {
		t.Fatalf("leaseTokenPath(%q): %v", holder, err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("token file for %q: %v; want no file at all", holder, err)
	}
}

// invoke runs the real CLI (no seams) and returns its outcome without
// touching t, so it is safe from a goroutine that may outlive the test.
func (s *e2eServer) invoke(args ...string) cliResult {
	var out, errOut bytes.Buffer
	code := Run(append([]string{"-c", s.cfgPath}, args...), &out, &errOut)
	return cliResult{code: code, stdout: out.String(), stderr: errOut.String()}
}

// initializations counts the MCP sessions opened on s so far: every
// session starts with an initialize POST, the one request that carries no
// session id yet.
func (s *e2eServer) initializations() int {
	n := 0
	for _, r := range s.requests() {
		if r.method == http.MethodPost && r.session == "" {
			n++
		}
	}
	return n
}

// await polls cond every 10 ms and fails the test if it does not hold
// within bound.
func await(t *testing.T, bound time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(bound)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// execOutcome is one background exec's result and how long it took.
type execOutcome struct {
	res     cliResult
	elapsed time.Duration
}

// pendingExec is one background exec started by startWaitingExec.
type pendingExec struct {
	outcome chan execOutcome
	over    chan struct{} // closed once the outcome has been delivered
}

// done reports whether the background exec has already returned.
func (p *pendingExec) done() bool {
	select {
	case <-p.over:
		return true
	default:
		return false
	}
}

// wait returns the background exec's outcome, or ok=false after bound.
func (p *pendingExec) wait(bound time.Duration) (execOutcome, bool) {
	select {
	case o := <-p.outcome:
		return o, true
	case <-time.After(bound):
		return execOutcome{}, false
	}
}

// startWaitingExec runs `exec --holder holder --wait N -- cmd` in the
// background against the held lease on s. It returns once the driver's
// session exists on the server and has had a moment to park in the
// blocking acquire. Should the test fail while the driver is parked, a
// cleanup wakes it and waits for it before the test's temp HOME goes away
// (a background exec must never run on with the real HOME restored).
func startWaitingExec(t *testing.T, s *e2eServer, holder string, waitSecs int, cmd ...string) *pendingExec {
	t.Helper()
	sessions := s.initializations()
	p := &pendingExec{outcome: make(chan execOutcome, 1), over: make(chan struct{})}
	started := time.Now()
	go func() {
		res := s.invoke(append([]string{"exec", "--holder", holder, "--wait", strconv.Itoa(waitSecs), "--"}, cmd...)...)
		p.outcome <- execOutcome{res: res, elapsed: time.Since(started)}
		close(p.over)
	}()
	t.Cleanup(func() {
		if p.done() {
			return
		}
		// The test failed while the driver was still parked. Free
		// whatever is held and take-and-release a throwaway lease, so the
		// broadcast channel wakes a driver whose own timer was broken.
		// Then wait for it — it must be over before withTempHome's cleanup
		// (which runs after this one) restores the real HOME, because the
		// goroutine resolves HOME by itself when it saves its token.
		_ = s.invoke("release", "--force")
		_ = s.invoke("acquire", "--holder", "cleanup-wake")
		_ = s.invoke("release", "--holder", "cleanup-wake")
		select {
		case <-p.over:
		case <-time.After(time.Duration(waitSecs)*time.Second + 15*time.Second):
			t.Errorf("a background exec did not return within its %d s wait budget", waitSecs)
		}
	})
	await(t, 5*time.Second, "the waiting driver's MCP session", func() bool {
		return s.initializations() == sessions+1
	})
	time.Sleep(200 * time.Millisecond)
	return p
}

// ---------------------------------------------------------------------------
// Scenario 1: the mutex itself.

// TestLeaseCLIAcquireBlocksExecUntilRelease: A holds, B's exec answers 75
// without running the command, A releases, B's exec then takes a NEW lease
// (a new token: a released lease_id never comes back), runs the command
// and saves the verified token. acquire's own output names the token file
// it wrote.
func TestLeaseCLIAcquireBlocksExecUntilRelease(t *testing.T) {
	home := withTempHome(t)
	s := newE2EServer(t, true)

	res := s.runCLI(t, "acquire", "--holder", "driver-a", "--purpose", "write-seq")
	if res.code != ExitOK {
		t.Fatalf("A acquire = exit %d, stderr %q", res.code, res.stderr)
	}
	tokenA := assertTokenFile(t, "driver-a")

	// The human-readable acquire output is what a shell driver reads:
	// lease_id / holder / expires_in_s / "token file", one line each.
	lines := strings.Split(strings.TrimSuffix(res.stdout, "\n"), "\n")
	if len(lines) != 4 {
		t.Fatalf("A acquire stdout = %q; want four lines: lease_id, holder, expires_in_s, token file", res.stdout)
	}
	id, _ := strings.CutPrefix(lines[0], "lease_id: ")
	holder, _ := strings.CutPrefix(lines[1], "holder: ")
	expiresText, _ := strings.CutPrefix(lines[2], "expires_in_s: ")
	tokenFile, _ := strings.CutPrefix(lines[3], "token file: ")
	expires, err := strconv.Atoi(expiresText)
	if err != nil || expires <= 0 || expires > 120 {
		t.Errorf("A acquire expires_in_s line = %q; want 1..120 (%v)", lines[2], err)
	}
	if id != tokenA || holder != "driver-a" {
		t.Errorf("A acquire stdout = %q; want lease_id %q (the saved token) and holder driver-a", res.stdout, tokenA)
	}
	// The token lives where §3.2 says, under the test's HOME — not wherever
	// the CLI's own idea of the directory happens to be.
	if want := filepath.Join(home, ".hermes-browser", "lease", "driver-a.token"); tokenFile != want {
		t.Errorf("A acquire printed token file %q; want %q", tokenFile, want)
	}

	st := statusSnapshot(t, s)
	if !st.Held || st.Holder != "driver-a" || st.Purpose != "write-seq" ||
		st.OwnerIsCaller || st.ExpiresInS <= 0 {
		t.Fatalf("status while held = %+v; want held by driver-a with owner_is_caller=false", st)
	}

	// B is refused: 75, the whole server line reaches stderr, the marker
	// is never created, no token file.
	marker := filepath.Join(t.TempDir(), "marker")
	res = s.runCLI(t, "exec", "--holder", "driver-b", "--wait", "0", "--", "touch", marker)
	if res.code != ExitLeaseHeld {
		t.Fatalf("B exec while held = exit %d, want 75; stderr %q", res.code, res.stderr)
	}
	if holder, purpose, n := heldLine(t, res.stderr); holder != "driver-a" || purpose != "write-seq" || n <= 0 || n > 120 {
		t.Errorf("B exec stderr = %q; want the server's complete line naming driver-a / write-seq", res.stderr)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("the blocked exec created the marker; the command must not run")
	}
	assertNoTokenFile(t, "driver-b")

	// A lets go; the dead token file goes with the lease.
	res = s.runCLI(t, "release", "--holder", "driver-a")
	if res.code != ExitOK {
		t.Fatalf("A release = exit %d, stderr %q", res.code, res.stderr)
	}
	assertNoTokenFile(t, "driver-a")

	// B's exec now takes the lease and runs the command. It is a new
	// lease, not A's come back: the token differs from A's.
	res = s.runCLI(t, "exec", "--holder", "driver-b", "--", "touch", marker)
	if res.code != ExitOK {
		t.Fatalf("B exec after release = exit %d, stderr %q", res.code, res.stderr)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("the freed exec did not create the marker: %v", err)
	}
	if tokenB := assertTokenFile(t, "driver-b"); tokenB == tokenA {
		t.Errorf("B's lease reuses A's released token %q; a handover must issue a new lease_id", tokenA)
	}
	if st := statusSnapshot(t, s); !st.Held || st.Holder != "driver-b" {
		t.Errorf("status after B's exec = %+v; want driver-b holding (exec does not release)", st)
	}

	// Five CLI invocations, five MCP sessions, none left on the server
	// (exec's included).
	if g, term, live := s.sessions.live(); live != 0 || g != term {
		t.Errorf("sessions on the server: generated=%d terminated=%d live=%d; want every one terminated", g, term, live)
	}
}

// ---------------------------------------------------------------------------
// Scenario 2: release --force.

// TestLeaseCLIReleaseForce covers every outcome of --force: nothing held
// → nothing to do (0); a holder WITH a local token file is released
// through that file — whichever holder status names, never --holder's own
// file; a stale file for the current holder is refused (1) and dropped; a
// session-bound lease taken over MCP has no local token: the CLI says so
// with the remaining seconds, exits 1, and leaves the lease alone; and so
// it does for a holder name that could never have a token file.
func TestLeaseCLIReleaseForce(t *testing.T) {
	withTempHome(t)
	s := newE2EServer(t, true)

	// Nothing held: nothing to do.
	res := s.runCLI(t, "release", "--force")
	if res.code != ExitOK || res.stdout != "no lease is currently held; nothing to release\n" {
		t.Fatalf("force with nothing held = exit %d, stdout %q, stderr %q; want 0 and the nothing-to-release line", res.code, res.stdout, res.stderr)
	}

	// Branch 1: a holder WITH a local token file can be force-released.
	res = s.runCLI(t, "acquire", "--holder", "driver-a")
	if res.code != ExitOK {
		t.Fatalf("acquire = exit %d, stderr %q", res.code, res.stderr)
	}
	// A decoy: another holder's leftover file, whose token belongs to no
	// lease. --force is pointed at it by --holder; it must be ignored —
	// the holder comes from status — and the decoy must not be touched.
	const decoy = "00000000000000000000000000000000"
	decoyPath, err := leaseTokenPath("driver-b")
	if err != nil {
		t.Fatalf("leaseTokenPath: %v", err)
	}
	if _, err := saveLeaseToken("driver-b", decoy); err != nil {
		t.Fatalf("planting the decoy token: %v", err)
	}

	res = s.runCLI(t, "release", "--force", "--holder", "driver-b")
	if res.code != ExitOK {
		t.Fatalf("release --force = exit %d, stderr %q", res.code, res.stderr)
	}
	if want := "released holder driver-a via its local token"; !strings.Contains(res.stdout, want) {
		t.Errorf("force stdout = %q, want %q", res.stdout, want)
	}
	assertNoTokenFile(t, "driver-a")
	if data, err := os.ReadFile(decoyPath); err != nil || string(data) != decoy {
		t.Errorf("the decoy token file = %q, %v; --force must touch only the current holder's file", data, err)
	}
	if st := statusSnapshot(t, s); st.Held {
		t.Errorf("lease still held after the force release: %+v", st)
	}
	_ = os.Remove(decoyPath)

	// Branch 1b: the current holder's token file is stale (server
	// restarted, the lease re-taken elsewhere, a tampered file). --force
	// cannot release it, says so, and drops the dead file.
	res = s.runCLI(t, "acquire", "--holder", "driver-c")
	if res.code != ExitOK {
		t.Fatalf("acquire = exit %d, stderr %q", res.code, res.stderr)
	}
	tokenC := assertTokenFile(t, "driver-c")
	if _, err := saveLeaseToken("driver-c", decoy); err != nil {
		t.Fatalf("staling driver-c's token: %v", err)
	}
	res = s.runCLI(t, "release", "--force")
	if res.code != ExitErr {
		t.Fatalf("force with a stale current-holder token = exit %d, want 1; stderr %q", res.code, res.stderr)
	}
	if want := "Error [LEASE_NOT_OWNER]: lease is held by driver-c"; !strings.Contains(res.stderr, want) {
		t.Errorf("force stderr = %q, want %q", res.stderr, want)
	}
	assertNoTokenFile(t, "driver-c")
	if st := statusSnapshot(t, s); !st.Held || st.Holder != "driver-c" {
		t.Errorf("the refused force disturbed the lease: %+v; want it still held by driver-c", st)
	}
	// Restore the real token so the lease can be released for the next
	// branch (a session-bound one needs the server free).
	if _, err := saveLeaseToken("driver-c", tokenC); err != nil {
		t.Fatalf("restoring driver-c's token: %v", err)
	}
	res = s.runCLI(t, "release", "--holder", "driver-c")
	if res.code != ExitOK {
		t.Fatalf("driver-c release = exit %d, stderr %q", res.code, res.stderr)
	}

	// Branch 2: a session-bound lease has no local token anywhere.
	agent := newMCPAgent(t, s.ts.URL+"/mcp")
	if lr := agent.acquireViaMCP(t, "session-only", 0); lr.Holder != "session-only" {
		t.Fatalf("agent acquire reply = %+v", lr)
	}
	res = s.runCLI(t, "release", "--force")
	if res.code != ExitErr {
		t.Fatalf("force of a session-bound lease = exit %d, want 1; stderr %q", res.code, res.stderr)
	}
	if n, ok := expiresInMessage(t, res.stderr); !ok || n <= 0 || n > 120 {
		t.Errorf("force stderr = %q, want the no-local-token message with the remaining seconds (1..120)", res.stderr)
	}
	if st := statusSnapshot(t, s); !st.Held || st.Holder != "session-only" {
		t.Errorf("the refused force disturbed the lease: %+v; want it still held by session-only", st)
	}

	// Branch 3: a holder name that cannot have a token file (registered
	// over MCP with any string) gets the same treatment, naming it.
	if text := agent.callTool(t, "input_lease_release", nil); !strings.HasPrefix(text, "{") {
		t.Fatalf("agent release = %q", text)
	}
	if lr := agent.acquireViaMCP(t, "ops/team", 0); lr.Holder != "ops/team" {
		t.Fatalf("agent acquire reply = %+v", lr)
	}
	res = s.runCLI(t, "release", "--force")
	if res.code != ExitErr {
		t.Fatalf("force of an unadoptable holder = exit %d, want 1; stderr %q", res.code, res.stderr)
	}
	if want := `lease: 当前持有者 "ops/team" 名字不合法，没有本地 token 文件，无法强制释放，将在 `; !strings.Contains(res.stderr, want) {
		t.Errorf("force stderr = %q, want the invalid-holder message naming ops/team", res.stderr)
	}
	if n, ok := expiresInMessage(t, res.stderr); !ok || n <= 0 || n > 120 {
		t.Errorf("force stderr = %q; want the remaining seconds (1..120) in the message", res.stderr)
	}
	if st := statusSnapshot(t, s); !st.Held || st.Holder != "ops/team" {
		t.Errorf("the refused force disturbed the lease: %+v; want it still held by ops/team", st)
	}
}

// ---------------------------------------------------------------------------
// Scenario 3: status --json in both states.

// TestLeaseCLIStatusJSONFields: --json carries exactly the six §3.3 fields
// in the free and the held state (acquired_at a real RFC3339 timestamp
// when held), and the human-readable rendering stays usable.
func TestLeaseCLIStatusJSONFields(t *testing.T) {
	withTempHome(t)
	s := newE2EServer(t, true)
	fields := []string{"held", "holder", "purpose", "acquired_at", "expires_in_s", "owner_is_caller"}

	decode := func(out string) map[string]any {
		t.Helper()
		var m map[string]any
		if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &m); err != nil {
			t.Fatalf("status --json output %q: %v", out, err)
		}
		if len(m) != len(fields) {
			t.Errorf("status --json has %d fields (%v), want exactly %d", len(m), m, len(fields))
		}
		for _, k := range fields {
			if _, ok := m[k]; !ok {
				t.Errorf("status --json missing field %q: %v", k, m)
			}
		}
		return m
	}

	// Free: held=false, no timestamp.
	res := s.runCLI(t, "status", "--json")
	if res.code != ExitOK {
		t.Fatalf("free status --json = exit %d, stderr %q", res.code, res.stderr)
	}
	free := decode(res.stdout)
	if free["held"] != false || free["owner_is_caller"] != false {
		t.Errorf("free status --json = %v, want held=false owner_is_caller=false", free)
	}
	if free["acquired_at"] != "" {
		t.Errorf("free acquired_at = %v, want an empty string", free["acquired_at"])
	}

	res = s.runCLI(t, "status")
	if res.code != ExitOK || res.stdout != freeStatusRendering {
		t.Errorf("free human-readable status = exit %d, stdout %q", res.code, res.stdout)
	}

	// Held: all six fields populated; a fresh CLI session is not the owner.
	res = s.runCLI(t, "acquire", "--holder", "st-h", "--purpose", "st-purpose")
	if res.code != ExitOK {
		t.Fatalf("acquire = exit %d, stderr %q", res.code, res.stderr)
	}
	res = s.runCLI(t, "status", "--json")
	if res.code != ExitOK {
		t.Fatalf("held status --json = exit %d, stderr %q", res.code, res.stderr)
	}
	held := decode(res.stdout)
	if held["held"] != true {
		t.Errorf("held status --json = %v, want held=true", held)
	}
	if held["holder"] != "st-h" || held["purpose"] != "st-purpose" {
		t.Errorf("held status --json = %v, want holder=st-h purpose=st-purpose", held)
	}
	if held["owner_is_caller"] != false {
		t.Errorf("held owner_is_caller = %v, want false (each CLI call is its own session)", held["owner_is_caller"])
	}
	if n, ok := held["expires_in_s"].(float64); !ok || n <= 0 {
		t.Errorf("held expires_in_s = %v, want a positive number", held["expires_in_s"])
	}
	if at, _ := held["acquired_at"].(string); at == "" {
		t.Errorf("held acquired_at = %v, want an RFC3339 timestamp", held["acquired_at"])
	} else if _, err := time.Parse(time.RFC3339, at); err != nil {
		t.Errorf("held acquired_at %q is not RFC3339: %v", at, err)
	}

	// Human-readable held output: every line filled and parseable.
	res = s.runCLI(t, "status")
	if res.code != ExitOK {
		t.Fatalf("held human-readable status = exit %d, stderr %q", res.code, res.stderr)
	}
	for _, want := range []string{"held: true\n", "holder: st-h\n", "purpose: st-purpose\n", "owner_is_caller: false\n"} {
		if !strings.Contains(res.stdout, want) {
			t.Errorf("held human-readable status missing %q:\n%s", want, res.stdout)
		}
	}
	acquiredAt := ""
	for _, line := range strings.Split(res.stdout, "\n") {
		if rest, ok := strings.CutPrefix(line, "acquired_at: "); ok {
			acquiredAt = rest
		}
	}
	if _, err := time.Parse(time.RFC3339, acquiredAt); err != nil {
		t.Errorf("human-readable acquired_at %q is not RFC3339: %v", acquiredAt, err)
	}
}

// ---------------------------------------------------------------------------
// Scenario 4: adopt (the mixed flow's step 2, §3.2).

// TestLeaseCLIAdoptMixedFlow: the plan's original shape — an MCP-session
// driver takes the lease, the acquire tool's JSON reply carries the
// lease_id (leaseAcquireResult), and the CLI registers it locally with
// adopt. The check behind adopt is read-only: the lease's remaining
// lifetime (300 s here) is not moved. The adopted token then authorizes
// renewal: a later exec moves the expiry to its own --ttl instead of
// having to acquire — which could only answer LEASE_HELD, since the lease
// belongs to the agent's session.
func TestLeaseCLIAdoptMixedFlow(t *testing.T) {
	withTempHome(t)
	s := newE2EServer(t, true)

	agent := newMCPAgent(t, s.ts.URL+"/mcp")
	lr := agent.acquireViaMCP(t, "mixed-agent", 300)
	before := statusSnapshot(t, s)
	if !before.Held || before.Holder != "mixed-agent" || before.ExpiresInS < 299 || before.ExpiresInS > 300 {
		t.Fatalf("status after the agent's acquire = %+v; want mixed-agent holding a 300 s lease", before)
	}

	res := s.runCLI(t, "adopt", "--holder", "mixed-agent", "--lease-id", lr.LeaseID)
	if res.code != ExitOK {
		t.Fatalf("adopt = exit %d, stderr %q", res.code, res.stderr)
	}
	if want := "adopted: holder=mixed-agent"; !strings.Contains(res.stdout, want) {
		t.Errorf("adopt stdout = %q, want %q", res.stdout, want)
	}
	if got := assertTokenFile(t, "mixed-agent"); got != lr.LeaseID {
		t.Fatalf("token file after adopt = %q; want %q", got, lr.LeaseID)
	}
	// Read-only: adopting did not renew (a renew-based check would reset
	// the remaining lifetime to the default TTL, 120 s).
	if st := statusSnapshot(t, s); st.Holder != "mixed-agent" || st.AcquiredAt != before.AcquiredAt ||
		st.ExpiresInS > before.ExpiresInS || st.ExpiresInS < 295 {
		t.Errorf("status after adopt = %+v; want the same lease with its 300 s lifetime untouched", st)
	}

	// The adopted token authorizes renewal with exec's own --ttl: the
	// expiry moved to 30 s although no acquire could have succeeded.
	res = s.runCLI(t, "exec", "--holder", "mixed-agent", "--ttl", "30", "--", "touch", filepath.Join(t.TempDir(), "adopted-marker"))
	if res.code != ExitOK {
		t.Fatalf("exec after adopt = exit %d, stderr %q", res.code, res.stderr)
	}
	st := statusSnapshot(t, s)
	if !st.Held || st.Holder != "mixed-agent" || st.AcquiredAt != before.AcquiredAt {
		t.Fatalf("status after the adopted exec = %+v; want the agent's lease, unchanged in identity", st)
	}
	if st.ExpiresInS <= 0 || st.ExpiresInS > 30 {
		t.Errorf("expires_in_s after `exec --ttl 30` = %d, want 1..30: the adopted token must have renewed the lease", st.ExpiresInS)
	}
	if got := assertTokenFile(t, "mixed-agent"); got != lr.LeaseID {
		t.Errorf("token file after exec = %q; want the adopted %q", got, lr.LeaseID)
	}
}

// TestLeaseCLIAdoptFromAnotherHome: the task's variant of the flow — the
// lease was taken by a CLI acquire in one HOME; a second HOME (another
// user's shell, or the same driver on another box) reads the lease_id out
// of that token file and adopts it under the matching holder name. The
// adoption is read-only here too, and the adopted token renews.
func TestLeaseCLIAdoptFromAnotherHome(t *testing.T) {
	s := newE2EServer(t, true)

	// HOME A: the acquiring side.
	withTempHome(t)
	res := s.runCLI(t, "acquire", "--holder", "adoptable", "--ttl", "60")
	if res.code != ExitOK {
		t.Fatalf("acquire = exit %d, stderr %q", res.code, res.stderr)
	}
	leaseID := assertTokenFile(t, "adoptable")
	before := statusSnapshot(t, s)
	if !before.Held || before.Holder != "adoptable" || before.ExpiresInS < 59 || before.ExpiresInS > 60 {
		t.Fatalf("status after acquire = %+v; want adoptable holding a 60 s lease", before)
	}

	// HOME B: never acquired anything, adopts the very same lease.
	withTempHome(t)
	assertNoTokenFile(t, "adoptable")
	res = s.runCLI(t, "adopt", "--holder", "adoptable", "--lease-id", leaseID)
	if res.code != ExitOK {
		t.Fatalf("adopt from another home = exit %d, stderr %q", res.code, res.stderr)
	}
	if got := assertTokenFile(t, "adoptable"); got != leaseID {
		t.Fatalf("token file after adopt = %q; want %q", got, leaseID)
	}
	if st := statusSnapshot(t, s); st.AcquiredAt != before.AcquiredAt || st.ExpiresInS > before.ExpiresInS || st.ExpiresInS < 55 {
		t.Errorf("status after adopt = %+v; want the 60 s lease untouched (before: %+v)", st, before)
	}

	// …and the adopted token renews: exec runs under the still-held lease.
	res = s.runCLI(t, "exec", "--holder", "adoptable", "--", "true")
	if res.code != ExitOK {
		t.Fatalf("exec after the cross-home adopt = exit %d, stderr %q", res.code, res.stderr)
	}
}

// TestLeaseCLIAdoptRejectsBadTokenAndHolder: nothing held, a wrong
// lease_id, a mismatched holder — each is exit 1 with the reason and no
// token file written.
func TestLeaseCLIAdoptRejectsBadTokenAndHolder(t *testing.T) {
	withTempHome(t)
	s := newE2EServer(t, true)

	res := s.runCLI(t, "adopt", "--holder", "fail-holder", "--lease-id", "bogus-id")
	if res.code != ExitErr {
		t.Fatalf("adopt with nothing held = exit %d, want 1; stderr %q", res.code, res.stderr)
	}
	if !strings.Contains(res.stderr, "adopt failed: no lease is currently held") {
		t.Errorf("nothing-held stderr = %q", res.stderr)
	}
	assertNoTokenFile(t, "fail-holder")

	agent := newMCPAgent(t, s.ts.URL+"/mcp")
	lr := agent.acquireViaMCP(t, "fail-holder", 0)

	res = s.runCLI(t, "adopt", "--holder", "fail-holder", "--lease-id", "bogus-id")
	if res.code != ExitErr {
		t.Fatalf("adopt with a wrong lease_id = exit %d, want 1; stderr %q", res.code, res.stderr)
	}
	if !strings.Contains(res.stderr, "lease_id is not the current lease") {
		t.Errorf("wrong-lease_id stderr = %q", res.stderr)
	}
	assertNoTokenFile(t, "fail-holder")

	res = s.runCLI(t, "adopt", "--holder", "other-name", "--lease-id", lr.LeaseID)
	if res.code != ExitErr {
		t.Fatalf("adopt under a mismatched holder = exit %d, want 1; stderr %q", res.code, res.stderr)
	}
	if want := `lease holder is "fail-holder"`; !strings.Contains(res.stderr, want) {
		t.Errorf("holder-mismatch stderr = %q, want it to name %q", res.stderr, want)
	}
	assertNoTokenFile(t, "other-name")
}

// ---------------------------------------------------------------------------
// Scenario 5: exec renews while a longer-than-one-TTL command runs.

// TestLeaseCLIExecRenewsBeyondOneTTL: the command runs 14 s under a 10 s
// TTL (the lease package's minimum). The wire shows what happened: the
// pre-command renew, then exactly four renewals while the command ran —
// one every 3 s (TTL/3), at 3, 6, 9 and 12 s. Afterwards the lease is
// STILL held, live, and unchanged in identity. The count and the end
// state rule out, between them, three broken renewers:
//   - no renewal at all: 0 calls, and the pre-command renew's expiry
//     (T+10 s) is gone before the command ends at T+14 s;
//   - a single renewal, then silence (a renewer that never re-arms): 1
//     call, and its expiry (T+13 s) is gone as well;
//   - renewals that do not carry --ttl (or the server ignores it): the
//     lease stays the default 120 s → expires_in_s would exceed 10.
//
// 14 s is chosen so the fourth renewal (T+12 s) is safely before the end
// and the fifth (T+15 s) safely after it: the count is exact, not a race.
func TestLeaseCLIExecRenewsBeyondOneTTL(t *testing.T) {
	if testing.Short() {
		t.Skip("needs ~14 s of wall clock (a 14 s command under a 10 s TTL)")
	}
	withTempHome(t)
	s := newE2EServer(t, true)

	res := s.runCLI(t, "acquire", "--holder", "slow", "--ttl", "10")
	if res.code != ExitOK {
		t.Fatalf("acquire = exit %d, stderr %q", res.code, res.stderr)
	}
	before := statusSnapshot(t, s)
	if !before.Held || before.AcquiredAt == "" || before.ExpiresInS <= 0 || before.ExpiresInS > 10 {
		t.Fatalf("status before the long command = %+v; want held with a 10 s TTL", before)
	}
	if n := len(s.toolCalls("input_lease_renew")); n != 0 {
		t.Fatalf("%d renew calls before the command; want none", n)
	}

	res = s.runCLI(t, "exec", "--holder", "slow", "--ttl", "10", "--", "sleep", "14")
	if res.code != ExitOK {
		t.Fatalf("long exec = exit %d, stderr %q", res.code, res.stderr)
	}
	if strings.Contains(res.stderr, "renewal failed") {
		t.Errorf("renewals failed during the command: %q", res.stderr)
	}

	// What went over the wire: the pre-command renew, then one renewal
	// every 3 s while the command ran (at 3, 6, 9 and 12 s — the next one
	// would have been due at 15 s, after `sleep 14` ended), all on the
	// exec's own session.
	renews := s.toolCalls("input_lease_renew")
	if len(renews) != 5 {
		t.Errorf("%d input_lease_renew calls during `exec --ttl 10 -- sleep 14`; want 5: the pre-command renew plus one every 3 s (TTL/3)", len(renews))
	}
	for _, r := range renews {
		if r.session == "" || r.session != renews[0].session || r.status != http.StatusOK || !r.authOK {
			t.Errorf("renew request = %+v; want it on the exec's session, authenticated and answered 200 (first: session %q)", r, renews[0].session)
		}
	}

	after := statusSnapshot(t, s)
	if !after.Held || after.Holder != "slow" {
		t.Fatalf("status after the 14 s command = %+v; the lease must still be held by slow", after)
	}
	if after.AcquiredAt != before.AcquiredAt {
		t.Errorf("acquired_at changed (%q → %q); renew must extend the same lease, not re-take it",
			before.AcquiredAt, after.AcquiredAt)
	}
	if after.ExpiresInS <= 0 || after.ExpiresInS > 10 {
		t.Errorf("expires_in_s after the command = %d, want 1..10: the in-command renewals carry --ttl, "+
			"and without them the pre-command renew (T+10 s) would have expired before `sleep 14` ended", after.ExpiresInS)
	}
}

// ---------------------------------------------------------------------------
// Scenario 6 is e2e_test.go's TestE2EOldBinaryDegrades (degrades AND runs
// the command) and TestE2EAuthFailureDoesNotDegrade (401: exit 1, command
// NOT run) — both real-server, both exec paths, not duplicated here.

// ---------------------------------------------------------------------------
// Scenario 7: every P1-7 `-c` spelling through the real main.go dispatch.

// buildRealBinary compiles ./cmd/server into a throwaway directory and
// returns the binary's path. go test runs the test binary in the package
// directory, so the module root is ../...
func buildRealBinary(t *testing.T, goBin string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "hermes-browser")
	build := exec.Command(goBin, "build", "-o", bin, "./cmd/server")
	build.Dir = "../.."
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build ./cmd/server: %v\n%s", err, out)
	}
	return bin
}

// TestLeaseCLIBinaryAcceptsBothConfigFlagForms: the real binary, dispatch
// included (cmd/server/main.go → SplitLeaseArgs → cli.Run → os.Exit),
// accepts the config flag before `lease` in every spelling and after it
// alike — all exit 0 against the in-process server with identical output
// — and main.go propagates the CLI's exit codes. The subprocess's HOME
// points at a temp dir, so the real ~/.hermes-browser is never touched.
func TestLeaseCLIBinaryAcceptsBothConfigFlagForms(t *testing.T) {
	if testing.Short() {
		t.Skip("building the real binary is skipped in -short")
	}
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skipf("go not in PATH (%v); the real-binary -c test needs it", err)
	}
	bin := buildRealBinary(t, goBin)
	s := newE2EServer(t, true)
	withTempHome(t) // the subprocess inherits this HOME

	// runBinary runs the real binary and fails the test when it did not
	// exit on its own: a dispatch that misses `lease` starts the server
	// instead, which waits for a signal forever.
	runBinary := func(args ...string) cliResult {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, bin, args...)
		var out, errOut bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errOut
		err := cmd.Run()
		if err == nil {
			return cliResult{code: ExitOK, stdout: out.String(), stderr: errOut.String()}
		}
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			t.Fatalf("running %v: %v", args, err)
		}
		if ee.ExitCode() == -1 {
			// Killed by the timeout above.
			t.Fatalf("%v did not exit within 30 s: it took the server start path instead of the lease CLI (stderr %q)", args, errOut.String())
		}
		return cliResult{code: ee.ExitCode(), stdout: out.String(), stderr: errOut.String()}
	}

	forms := []struct {
		name string
		args []string
	}{
		{"-c CFG lease status", []string{"-c", s.cfgPath, "lease", "status"}},
		{"-c=CFG lease status", []string{"-c=" + s.cfgPath, "lease", "status"}},
		{"--config CFG lease status", []string{"--config", s.cfgPath, "lease", "status"}},
		{"--config=CFG lease status", []string{"--config=" + s.cfgPath, "lease", "status"}},
		{"lease -c CFG status", []string{"lease", "-c", s.cfgPath, "status"}},
		{"lease --config=CFG status", []string{"lease", "--config=" + s.cfgPath, "status"}},
	}
	var first cliResult
	for i, form := range forms {
		res := runBinary(form.args...)
		if i == 0 {
			first = res
			if res.code != ExitOK || res.stderr != "" {
				t.Errorf("%s = exit %d, stderr %q; want 0 and an empty stderr", form.name, res.code, res.stderr)
			}
			if res.stdout != freeStatusRendering {
				t.Errorf("%s stdout = %q; want the free-lease rendering %q", form.name, res.stdout, freeStatusRendering)
			}
			continue
		}
		if res.code != first.code || res.stdout != first.stdout || res.stderr != first.stderr {
			t.Errorf("%s = exit %d, stdout %q, stderr %q; disagrees with %s (exit %d, stdout %q, stderr %q)",
				form.name, res.code, res.stdout, res.stderr, forms[0].name, first.code, first.stdout, first.stderr)
		}
	}

	// main.go hands the CLI's exit code to the process: 0, then 75 for a
	// held acquire, 1 for a rejected adopt, 0 for the release.
	res := runBinary("-c", s.cfgPath, "lease", "acquire", "--holder", "real-h")
	if res.code != ExitOK {
		t.Fatalf("real binary acquire = exit %d, stderr %q", res.code, res.stderr)
	}
	assertTokenFile(t, "real-h")
	res = runBinary("-c", s.cfgPath, "lease", "acquire", "--holder", "real-h")
	if res.code != ExitLeaseHeld {
		t.Errorf("real binary held acquire = exit %d, want 75; stderr %q", res.code, res.stderr)
	}
	if holder, _, _ := heldLine(t, res.stderr); holder != "real-h" {
		t.Errorf("held acquire stderr = %q; want the LEASE_HELD line naming real-h", res.stderr)
	}
	res = runBinary("-c", s.cfgPath, "lease", "adopt", "--holder", "real-h", "--lease-id", "not-the-lease")
	if res.code != ExitErr {
		t.Errorf("real binary rejected adopt = exit %d, want 1; stderr %q", res.code, res.stderr)
	}
	res = runBinary("-c", s.cfgPath, "lease", "release", "--holder", "real-h")
	if res.code != ExitOK {
		t.Errorf("real binary release = exit %d, want 0; stderr %q", res.code, res.stderr)
	}
	assertNoTokenFile(t, "real-h")
}

// ---------------------------------------------------------------------------
// Scenario 8: exit codes and token file side effects.

// TestLeaseCLITokenFilesAndExitCodes: success 0 with a 0600 token in a
// 0700 directory — enforced on a directory and a file that predate the
// CLI with wider bits; being held 75 without writing anything, for
// another holder and for the same holder name alike (the name is
// registration, not authority, §3.2); a failed adopt 1 without writing
// anything; release clears the file; exec answers with the command's own
// exit code (7, 1, 127) and keeps the lease; ttl_s is clamped to 10..600.
func TestLeaseCLITokenFilesAndExitCodes(t *testing.T) {
	withTempHome(t)
	s := newE2EServer(t, true)

	dir, err := leaseTokenDir()
	if err != nil {
		t.Fatalf("leaseTokenDir: %v", err)
	}
	path, err := leaseTokenPath("perm-h")
	if err != nil {
		t.Fatalf("leaseTokenPath: %v", err)
	}
	// A directory and a file that predate the CLI with wider bits (an
	// older umask, a manual chmod): the write must tighten both.
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
		t.Fatalf("seeding %s: %v", path, err)
	}
	if err := os.Chmod(dir, 0o755); err != nil || os.Chmod(path, 0o644) != nil {
		t.Fatalf("widening the seeded dir/file: %v", err)
	}

	res := s.runCLI(t, "acquire", "--holder", "perm-h")
	if res.code != ExitOK {
		t.Fatalf("acquire = exit %d, stderr %q", res.code, res.stderr)
	}
	token := assertTokenFile(t, "perm-h")
	if fi, err := os.Stat(path); err != nil {
		t.Errorf("token file after acquire: %v", err)
	} else if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Errorf("token file permissions = %o, want 600 (the seeded 644 must be tightened)", perm)
	}
	if fi, err := os.Stat(dir); err != nil {
		t.Errorf("lease token dir: %v", err)
	} else if perm := fi.Mode().Perm(); perm != 0o700 {
		t.Errorf("lease token dir permissions = %o, want 700 (the seeded 755 must be tightened)", perm)
	}

	// Held: 75 with the server's complete line, nothing written — for
	// another holder, and for the same holder name from a new session:
	// the holder name is registration info, never authority (§3.2), so
	// "my own" lease answers LEASE_HELD like anyone else's, and the
	// saved token is left as it was.
	res = s.runCLI(t, "acquire", "--holder", "blocked-h")
	if res.code != ExitLeaseHeld {
		t.Fatalf("held acquire = exit %d, want 75; stderr %q", res.code, res.stderr)
	}
	if holder, _, n := heldLine(t, res.stderr); holder != "perm-h" || n <= 0 || n > 120 {
		t.Errorf("held acquire stderr = %q; want the complete LEASE_HELD line naming perm-h", res.stderr)
	}
	assertNoTokenFile(t, "blocked-h")
	res = s.runCLI(t, "acquire", "--holder", "perm-h")
	if res.code != ExitLeaseHeld {
		t.Errorf("acquire under the holder's own name = exit %d, want 75 (a new session is not the owner)", res.code)
	}
	if got := assertTokenFile(t, "perm-h"); got != token {
		t.Errorf("token file = %q after the refused re-acquire; want the original %q", got, token)
	}

	// Failed adopt: 1, nothing written (the lease is held by perm-h, so
	// a wrong lease_id can never be the current one).
	res = s.runCLI(t, "adopt", "--holder", "adopt-h", "--lease-id", "wrong")
	if res.code != ExitErr {
		t.Fatalf("failed adopt = exit %d, want 1; stderr %q", res.code, res.stderr)
	}
	assertNoTokenFile(t, "adopt-h")

	// Release: 0, the dead token file goes away.
	res = s.runCLI(t, "release", "--holder", "perm-h")
	if res.code != ExitOK {
		t.Fatalf("release = exit %d, stderr %q", res.code, res.stderr)
	}
	assertNoTokenFile(t, "perm-h")

	// exec answers with the command's own exit code and does not release.
	for _, c := range []struct {
		name string
		cmd  []string
		want int
	}{
		{"a failing command", []string{"sh", "-c", "exit 7"}, 7},
		{"false", []string{"false"}, 1},
		{"a command that cannot start", []string{"/nonexistent/hermes-browser-lease-test"}, 127},
	} {
		res = s.runCLI(t, append([]string{"exec", "--holder", "code-h", "--"}, c.cmd...)...)
		if res.code != c.want {
			t.Errorf("exec -- %s = exit %d, want %d; stderr %q", c.name, res.code, c.want, res.stderr)
		}
	}
	if st := statusSnapshot(t, s); !st.Held || st.Holder != "code-h" {
		t.Errorf("status after the execs = %+v; want code-h still holding (exec never releases)", st)
	}
	assertTokenFile(t, "code-h")
	res = s.runCLI(t, "release", "--holder", "code-h")
	if res.code != ExitOK {
		t.Fatalf("release = exit %d, stderr %q", res.code, res.stderr)
	}

	// ttl_s is clamped by the server: below the minimum and above the
	// maximum both land on the bound, and acquire --json echoes the
	// tool's raw reply.
	for _, c := range []struct {
		ttl  string
		want int
	}{{"1", 10}, {"100000", 600}} {
		res = s.runCLI(t, "acquire", "--json", "--holder", "clamp-h", "--ttl", c.ttl)
		if res.code != ExitOK {
			t.Fatalf("acquire --ttl %s = exit %d, stderr %q", c.ttl, res.code, res.stderr)
		}
		var ar acquireResult
		if err := json.Unmarshal([]byte(strings.TrimSpace(res.stdout)), &ar); err != nil {
			t.Fatalf("acquire --json --ttl %s output %q: %v", c.ttl, res.stdout, err)
		}
		if ar.Holder != "clamp-h" || ar.ExpiresInS != c.want {
			t.Errorf("acquire --ttl %s = %+v; want holder clamp-h and expires_in_s %d", c.ttl, ar, c.want)
		}
		if got := assertTokenFile(t, "clamp-h"); got != ar.LeaseID {
			t.Errorf("token file = %q; want the acquired lease_id %q", got, ar.LeaseID)
		}
		res = s.runCLI(t, "release", "--holder", "clamp-h")
		if res.code != ExitOK {
			t.Fatalf("release after --ttl %s = exit %d, stderr %q", c.ttl, res.code, res.stderr)
		}
	}
}

// ---------------------------------------------------------------------------
// 9: R4 at the CLI — a wrong lease_id authorizes nothing.

// TestLeaseCLIWrongTokenIsRefused: while auth-a holds the lease, driver
// auth-b presents a made-up lease_id. It renews nothing (exec is refused
// with 75 like any non-holder, the command does not run) and releases
// nothing (exit 1, LEASE_NOT_OWNER); auth-a's lease keeps its identity and
// its remaining lifetime. The `--ttl 600` on the exec makes an accepted
// wrong token visible: the lease would jump to 600 s.
func TestLeaseCLIWrongTokenIsRefused(t *testing.T) {
	withTempHome(t)
	s := newE2EServer(t, true)

	res := s.runCLI(t, "acquire", "--holder", "auth-a", "--purpose", "guard")
	if res.code != ExitOK {
		t.Fatalf("acquire = exit %d, stderr %q", res.code, res.stderr)
	}
	tokenA := assertTokenFile(t, "auth-a")
	before := statusSnapshot(t, s)

	marker := filepath.Join(t.TempDir(), "marker")
	res = s.runCLI(t, "exec", "--holder", "auth-b", "--lease-id", "not-a-lease-id", "--ttl", "600", "--", "touch", marker)
	if res.code != ExitLeaseHeld {
		t.Fatalf("exec with a wrong lease_id = exit %d, want 75; stderr %q", res.code, res.stderr)
	}
	if holder, purpose, n := heldLine(t, res.stderr); holder != "auth-a" || purpose != "guard" || n <= 0 || n > 120 {
		t.Errorf("exec stderr = %q; want the LEASE_HELD line naming auth-a / guard", res.stderr)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("the exec with a wrong lease_id ran its command")
	}
	assertNoTokenFile(t, "auth-b")

	res = s.runCLI(t, "release", "--holder", "auth-b", "--lease-id", "not-a-lease-id")
	if res.code != ExitErr {
		t.Fatalf("release with a wrong lease_id = exit %d, want 1; stderr %q", res.code, res.stderr)
	}
	if want := "Error [LEASE_NOT_OWNER]: lease is held by auth-a"; !strings.Contains(res.stderr, want) {
		t.Errorf("release stderr = %q, want %q", res.stderr, want)
	}

	// auth-a's lease survived both: same identity, not extended.
	after := statusSnapshot(t, s)
	if !after.Held || after.Holder != "auth-a" || after.Purpose != "guard" || after.AcquiredAt != before.AcquiredAt {
		t.Errorf("status after the refused calls = %+v; before: %+v", after, before)
	}
	if after.ExpiresInS > before.ExpiresInS {
		t.Errorf("expires_in_s grew from %d to %d: a rejected token moved the expiry", before.ExpiresInS, after.ExpiresInS)
	}
	if got := assertTokenFile(t, "auth-a"); got != tokenA {
		t.Errorf("auth-a's token file = %q; want the original %q", got, tokenA)
	}

	res = s.runCLI(t, "release", "--holder", "auth-a")
	if res.code != ExitOK {
		t.Fatalf("auth-a release = exit %d, stderr %q", res.code, res.stderr)
	}
}

// ---------------------------------------------------------------------------
// 10: R6 at the CLI — a token the server no longer knows.

// TestLeaseCLIStaleTokenFallsBackToAcquire: the token file outlives its
// lease (server restart, expiry). exec forgets such a token and acquires
// a fresh one; an explicit --lease-id that is stale never deletes a
// VALID saved token; when the fresh acquire is refused the stale file is
// dropped anyway; and a plain release of a dead token reports
// LEASE_NOT_OWNER and removes the file.
func TestLeaseCLIStaleTokenFallsBackToAcquire(t *testing.T) {
	withTempHome(t)
	s := newE2EServer(t, true)
	const dead = "deadbeefdeadbeefdeadbeefdeadbeef"

	if _, err := saveLeaseToken("stale-h", dead); err != nil {
		t.Fatalf("planting the stale token: %v", err)
	}
	marker := filepath.Join(t.TempDir(), "marker")
	res := s.runCLI(t, "exec", "--holder", "stale-h", "--", "touch", marker)
	if res.code != ExitOK {
		t.Fatalf("exec with a stale saved token = exit %d, stderr %q; want it to re-acquire and run", res.code, res.stderr)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("the exec after the re-acquire did not run: %v", err)
	}
	fresh := assertTokenFile(t, "stale-h")
	if fresh == dead {
		t.Fatal("exec kept the stale token instead of saving the lease it acquired")
	}
	if st := statusSnapshot(t, s); !st.Held || st.Holder != "stale-h" {
		t.Errorf("status after the re-acquire = %+v; want stale-h holding", st)
	}

	// An explicit --lease-id that is stale is not the file's business:
	// the valid saved token is still tried and survives.
	res = s.runCLI(t, "exec", "--holder", "stale-h", "--lease-id", dead, "--", "true")
	if res.code != ExitOK {
		t.Fatalf("exec with a stale --lease-id over a valid token = exit %d, stderr %q", res.code, res.stderr)
	}
	if got := assertTokenFile(t, "stale-h"); got != fresh {
		t.Errorf("token file = %q after a stale explicit --lease-id; want the valid %q kept", got, fresh)
	}

	// While the lease is held by someone else, a stale saved token
	// cannot be renewed AND no acquire can succeed: the dead file must
	// still be dropped, so it does not delay the next acquire.
	if _, err := saveLeaseToken("stuck-h", dead); err != nil {
		t.Fatalf("planting the stale token: %v", err)
	}
	res = s.runCLI(t, "exec", "--holder", "stuck-h", "--", "true")
	if res.code != ExitLeaseHeld {
		t.Fatalf("exec with a stale token while held = exit %d, want 75; stderr %q", res.code, res.stderr)
	}
	if holder, _, _ := heldLine(t, res.stderr); holder != "stale-h" {
		t.Errorf("exec stderr = %q; want LEASE_HELD naming stale-h", res.stderr)
	}
	assertNoTokenFile(t, "stuck-h")

	res = s.runCLI(t, "release", "--holder", "stale-h")
	if res.code != ExitOK {
		t.Fatalf("release = exit %d, stderr %q", res.code, res.stderr)
	}

	// Nothing held, a dead token file: release says so and drops it.
	if _, err := saveLeaseToken("gone-h", dead); err != nil {
		t.Fatalf("planting the stale token: %v", err)
	}
	res = s.runCLI(t, "release", "--holder", "gone-h")
	if res.code != ExitErr {
		t.Fatalf("release of a dead token = exit %d, want 1; stderr %q", res.code, res.stderr)
	}
	if want := "Error [LEASE_NOT_OWNER]: no lease is currently held\n"; res.stderr != want {
		t.Errorf("release stderr = %q, want exactly %q", res.stderr, want)
	}
	assertNoTokenFile(t, "gone-h")
}

// ---------------------------------------------------------------------------
// 11: R3 at the CLI — expiry is final, whichever entry point comes first.

// TestLeaseCLIExpiredLeaseIsGoneAtEveryEntry: a holder that crashes never
// releases; after its TTL the lease must be dead for everyone. Lazy expiry
// (§3.1 R3) runs at every entry point, and whichever comes first performs
// the cleanup, so each entry point gets its own server and its own lease
// taken at the minimum TTL (10 s), and is the first access after that
// lease's expiry:
//   - status (what a waiting driver polls) reads the free state;
//   - acquire: a driver that was already waiting is woken AT the expiry
//     instant, not at its own wait budget, and takes a new lease;
//   - release: the dead holder's own release is refused (LEASE_NOT_OWNER)
//     and its stale file is dropped;
//   - renew: the dead holder's next exec does not resurrect the expired
//     lease — it ends up with a fresh one (new token, new acquired_at).
//
// The four leases expire together, so the wait is paid once (~11 s).
func TestLeaseCLIExpiredLeaseIsGoneAtEveryEntry(t *testing.T) {
	if testing.Short() {
		t.Skip("needs ~11 s of wall clock (the 10 s minimum TTL)")
	}
	withTempHome(t)

	entries := []string{"status", "acquire", "release", "renew"}
	server := map[string]*e2eServer{}
	oldToken := map[string]string{}
	oldAcquiredAt := map[string]string{}
	var latest time.Time
	for _, e := range entries {
		server[e] = newE2EServer(t, true)
		holder := "expired-" + e
		res := server[e].runCLI(t, "acquire", "--holder", holder, "--ttl", "10")
		if res.code != ExitOK {
			t.Fatalf("%s: acquire = exit %d, stderr %q", e, res.code, res.stderr)
		}
		oldToken[e] = assertTokenFile(t, holder)
		st := statusSnapshot(t, server[e])
		if !st.Held || st.Holder != holder || st.ExpiresInS < 9 || st.ExpiresInS > 10 {
			t.Fatalf("%s: status after acquire = %+v; want %s holding a 10 s lease", e, st, holder)
		}
		oldAcquiredAt[e] = st.AcquiredAt
		at, err := time.Parse(time.RFC3339, st.AcquiredAt)
		if err != nil {
			t.Fatalf("%s: acquired_at %q: %v", e, st.AcquiredAt, err)
		}
		if at.After(latest) {
			latest = at
		}
	}

	// The next driver on the "acquire" server asks before the expiry and
	// parks in the blocking acquire.
	acq := server["acquire"]
	marker := filepath.Join(t.TempDir(), "next-marker")
	waiter := startWaitingExec(t, acq, "next-driver", 30, "touch", marker)

	// acquired_at is whole seconds, so a 10 s lease recorded at T is
	// certainly dead at floor(T) + 11 s.
	time.Sleep(time.Until(latest.Add(11 * time.Second)))

	// status: an expired lease reads as free — exactly what a driver
	// polling status to decide whether to wait must see.
	if st := statusSnapshot(t, server["status"]); st.Held || st.Holder != "" || st.AcquiredAt != "" || st.ExpiresInS != 0 {
		t.Errorf("status right after the expiry = %+v; want the free state", st)
	}

	// acquire: the waiting driver was woken by the expiry (~10 s after it
	// parked) and holds a NEW lease. Its own budget was 30 s, so one that
	// is not there within the next seconds was not woken by the expiry.
	o, ok := waiter.wait(3 * time.Second)
	if !ok {
		t.Fatal("the waiting driver was not woken by the expiry of the lease it was waiting for")
	}
	if o.res.code != ExitOK {
		t.Fatalf("the waiting driver after the expiry = exit %d, stderr %q", o.res.code, o.res.stderr)
	}
	if o.elapsed > 15*time.Second {
		t.Errorf("the waiting driver got the lease %v after it started; want it woken at the expiry, about 10 s", o.elapsed)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("the woken driver did not run its command: %v", err)
	}
	if next := assertTokenFile(t, "next-driver"); next == oldToken["acquire"] {
		t.Errorf("the lease taken after the expiry reuses the expired token %q", next)
	}
	if st := statusSnapshot(t, acq); !st.Held || st.Holder != "next-driver" || st.AcquiredAt == oldAcquiredAt["acquire"] {
		t.Errorf("status after the woken driver = %+v; want a new lease held by next-driver", st)
	}

	// release: the dead holder's own release is refused and drops the
	// stale file.
	res := server["release"].runCLI(t, "release", "--holder", "expired-release")
	if res.code != ExitErr {
		t.Fatalf("release of an expired lease = exit %d, want 1; stderr %q", res.code, res.stderr)
	}
	if want := "Error [LEASE_NOT_OWNER]: no lease is currently held"; !strings.Contains(res.stderr, want) {
		t.Errorf("release stderr = %q, want %q", res.stderr, want)
	}
	assertNoTokenFile(t, "expired-release")
	if st := statusSnapshot(t, server["release"]); st.Held {
		t.Errorf("release of an expired lease left it held: %+v", st)
	}

	// renew: the dead holder's next exec does not resurrect the expired
	// lease; it acquires a fresh one and runs.
	renewMarker := filepath.Join(t.TempDir(), "renew-marker")
	res = server["renew"].runCLI(t, "exec", "--holder", "expired-renew", "--", "touch", renewMarker)
	if res.code != ExitOK {
		t.Fatalf("exec with the expired lease's token = exit %d, stderr %q", res.code, res.stderr)
	}
	if _, err := os.Stat(renewMarker); err != nil {
		t.Errorf("the exec after the expiry did not run: %v", err)
	}
	if fresh := assertTokenFile(t, "expired-renew"); fresh == oldToken["renew"] {
		t.Errorf("exec resurrected the expired lease (token %q unchanged); want a fresh lease", fresh)
	}
	if st := statusSnapshot(t, server["renew"]); !st.Held || st.Holder != "expired-renew" || st.AcquiredAt == oldAcquiredAt["renew"] {
		t.Errorf("status after the exec = %+v; want a new lease held by expired-renew (acquired_at was %q)", st, oldAcquiredAt["renew"])
	}
}

// ---------------------------------------------------------------------------
// 12: `--wait` end to end.

// TestLeaseCLIWaiterWakesOnRelease: a second driver's exec waits while
// the first holds; the command does not run until then; the holder's
// release wakes it at once (not at its own 20 s budget) and it runs.
func TestLeaseCLIWaiterWakesOnRelease(t *testing.T) {
	withTempHome(t)
	s := newE2EServer(t, true)

	res := s.runCLI(t, "acquire", "--holder", "holder-w")
	if res.code != ExitOK {
		t.Fatalf("acquire = exit %d, stderr %q", res.code, res.stderr)
	}

	marker := filepath.Join(t.TempDir(), "waiter-marker")
	waiter := startWaitingExec(t, s, "waiter-w", 20, "touch", marker)
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the waiting driver's command ran while the lease was held")
	}
	select {
	case o := <-waiter.outcome:
		t.Fatalf("the waiting driver returned (exit %d) while the lease was still held", o.res.code)
	default:
	}

	released := time.Now()
	res = s.runCLI(t, "release", "--holder", "holder-w")
	if res.code != ExitOK {
		t.Fatalf("release = exit %d, stderr %q", res.code, res.stderr)
	}
	o, ok := waiter.wait(10 * time.Second)
	if !ok {
		t.Fatal("the waiting driver was not woken by the release")
	}
	if o.res.code != ExitOK {
		t.Fatalf("the waiting driver after the release = exit %d, stderr %q", o.res.code, o.res.stderr)
	}
	if d := time.Since(released); d > 3*time.Second {
		t.Errorf("the waiting driver finished %v after the release; want it woken at once (its own budget was 20 s)", d)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("the woken driver did not run its command: %v", err)
	}
	assertTokenFile(t, "waiter-w")
	if st := statusSnapshot(t, s); !st.Held || st.Holder != "waiter-w" {
		t.Errorf("status after the handover = %+v; want waiter-w holding", st)
	}
}

// TestLeaseCLIWaitTimesOutNamingTheHolder: with nobody letting go, a
// blocked acquire waits exactly the requested budget on the server and
// then answers 75 with the holder's line, writing no token.
func TestLeaseCLIWaitTimesOutNamingTheHolder(t *testing.T) {
	withTempHome(t)
	s := newE2EServer(t, true)

	res := s.runCLI(t, "acquire", "--holder", "slow-holder", "--purpose", "typing")
	if res.code != ExitOK {
		t.Fatalf("acquire = exit %d, stderr %q", res.code, res.stderr)
	}

	begin := time.Now()
	res = s.runCLI(t, "acquire", "--holder", "impatient", "--wait", "2")
	if d, want := time.Since(begin), 2*time.Second; d < want || d > 8*time.Second {
		t.Errorf("acquire --wait 2 returned after %v; want the server-side wait of about %v", d, want)
	}
	if res.code != ExitLeaseHeld {
		t.Fatalf("acquire --wait 2 while held = exit %d, want 75; stderr %q", res.code, res.stderr)
	}
	if holder, purpose, n := heldLine(t, res.stderr); holder != "slow-holder" || purpose != "typing" || n <= 0 || n > 120 {
		t.Errorf("acquire --wait stderr = %q; want the LEASE_HELD line naming slow-holder / typing", res.stderr)
	}
	assertNoTokenFile(t, "impatient")
	if st := statusSnapshot(t, s); !st.Held || st.Holder != "slow-holder" {
		t.Errorf("the refused waiter disturbed the lease: %+v", st)
	}
}

// ---------------------------------------------------------------------------
// 13: the mutex under real concurrency.

// TestLeaseCLIConcurrentExecsExactlyOneRuns: eight drivers exec at the
// same instant on a free lease. Whatever the interleaving, exactly one
// takes the lease and runs its command; the other seven answer 75 without
// running; and all eight MCP sessions are terminated.
func TestLeaseCLIConcurrentExecsExactlyOneRuns(t *testing.T) {
	withTempHome(t)
	s := newE2EServer(t, true)

	const racers = 8
	dir := t.TempDir()
	start := make(chan struct{})
	results := make(chan [2]int, racers)
	var wg sync.WaitGroup
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			res := s.invoke("exec", "--holder", fmt.Sprintf("racer-%d", i), "--", "touch", filepath.Join(dir, fmt.Sprintf("marker-%d", i)))
			results <- [2]int{i, res.code}
		}(i)
	}
	close(start)
	wg.Wait()
	close(results)

	var ran []int
	var refused int
	for r := range results {
		switch r[1] {
		case ExitOK:
			ran = append(ran, r[0])
		case ExitLeaseHeld:
			refused++
		default:
			t.Errorf("racer-%d = exit %d; want 0 or 75", r[0], r[1])
		}
	}
	if len(ran) != 1 || refused != racers-1 {
		t.Fatalf("racers that ran = %v, refused = %d, of %d; want exactly one to run and the rest refused", ran, refused, racers)
	}
	winner := fmt.Sprintf("racer-%d", ran[0])
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 || entries[0].Name() != "marker-"+strconv.Itoa(ran[0]) {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("markers created = %v, %v; want only the winner's %s", names, err, "marker-"+strconv.Itoa(ran[0]))
	}
	assertTokenFile(t, winner)
	if st := statusSnapshot(t, s); !st.Held || st.Holder != winner {
		t.Errorf("status after the race = %+v; want %s holding", st, winner)
	}
	if g, term, live := s.sessions.live(); live != 0 || g != term {
		t.Errorf("sessions on the server: generated=%d terminated=%d live=%d; want every one terminated", g, term, live)
	}
	res := s.runCLI(t, "release", "--holder", winner)
	if res.code != ExitOK {
		t.Fatalf("release = exit %d, stderr %q", res.code, res.stderr)
	}
}

// ---------------------------------------------------------------------------
// 14: the lease is taken away while a command runs.

// TestLeaseCLIRenewalLosingTheLeaseIsReportedNotFatal: an operator's
// `release --force` frees the lease in the middle of a 7 s command. The
// next renewal answers LEASE_NOT_OWNER; exec reports it once, after the
// command, stops renewing, and still answers with the command's own exit
// code. The command spans two renewal intervals after the loss (TTL 10 →
// one renewal every 3 s), so a renewer that kept retrying would report the
// failure twice.
func TestLeaseCLIRenewalLosingTheLeaseIsReportedNotFatal(t *testing.T) {
	if testing.Short() {
		t.Skip("needs ~7 s of wall clock (two 3 s renewal intervals)")
	}
	withTempHome(t)
	s := newE2EServer(t, true)

	res := s.runCLI(t, "acquire", "--holder", "victim", "--ttl", "10")
	if res.code != ExitOK {
		t.Fatalf("acquire = exit %d, stderr %q", res.code, res.stderr)
	}

	dir := t.TempDir()
	started := filepath.Join(dir, "started")
	marker := filepath.Join(dir, "ran")
	done := make(chan cliResult, 1)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		done <- s.invoke("exec", "--holder", "victim", "--ttl", "10", "--",
			"sh", "-c", "touch "+started+"; sleep 7; touch "+marker+"; exit 5")
	}()
	// Should the test fail early, let the exec finish (it is bounded by
	// its own command) before the test's temp HOME goes away.
	t.Cleanup(func() {
		select {
		case <-finished:
		case <-time.After(20 * time.Second):
		}
	})
	// The command is running: the lease step is over, the renewals have
	// the floor to themselves.
	await(t, 5*time.Second, "the command to start", func() bool {
		_, err := os.Stat(started)
		return err == nil
	})

	res = s.runCLI(t, "release", "--force")
	if res.code != ExitOK || !strings.Contains(res.stdout, "released holder victim via its local token") {
		t.Fatalf("release --force under the running command = exit %d, stdout %q, stderr %q", res.code, res.stdout, res.stderr)
	}

	var r cliResult
	select {
	case r = <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("exec did not return after the lease was taken away")
	}
	if r.code != 5 {
		t.Errorf("exec exit = %d after losing the lease; want the command's own 5 (renewal trouble never kills it)", r.code)
	}
	want := "lease: WARN renewal failed: lease no longer held, renewals stopped: Error [LEASE_NOT_OWNER]: no lease is currently held\n"
	if r.stderr != want {
		t.Errorf("exec stderr = %q; want exactly one report, %q", r.stderr, want)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("the command did not run to its end: %v", err)
	}
	if st := statusSnapshot(t, s); st.Held {
		t.Errorf("status after the lost lease = %+v; want it free (nobody re-took it)", st)
	}
}
