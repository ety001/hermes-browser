// The P1-9 multi-step functional matrix over the REAL transport: every
// CLI invocation goes through cli.Run → openSession → the real mcp-go
// client → an in-process server built the way cmd/server/main.go builds
// it (mcp.NewServer → NewStreamableHTTPServer → auth middleware), with a
// real config file and a real token, HOME pointed at a temp dir. The
// session seam (openSessionFunc) is never replaced — run_test.go already
// covers the logic with a scripted session; this file pins what only a
// real round trip can prove (docs/PLAN-INPUT-LEASE.md §3.3, §6 "集成").
//
// Scenario map (P1-9):
//  1. TestLeaseCLIAcquireBlocksExecUntilRelease — A acquire → B exec
//     exits 75 without running → A release → B exec runs.
//  2. TestLeaseCLIReleaseForce — force releases another holder's lease
//     through its local token file; a session-bound lease with no local
//     token only gets the expiry message and exit 1.
//  3. TestLeaseCLIStatusJSONFields — status --json complete in both
//     states, human-readable output usable.
//  4. TestLeaseCLIAdoptMixedFlow / …FromAnotherHome / …Rejects… — adopt
//     success, renewal afterwards, and both failure branches.
//  5. TestLeaseCLIExecRenewsBeyondOneTTL — a command longer than one
//     TTL survives because exec renews while it runs.
//  6. TestLeaseCLIBinaryAcceptsBothConfigFlagForms — both P1-7 `-c`
//     spellings through the real main.go dispatch (subprocess).
//  7. TestLeaseCLITokenFilesAndExitCodes — exit codes and token file
//     permissions/side effects.
//
// The degradation pair of §3.7 (old binary degrades AND runs the
// command; 401 does not degrade and does not run it) is already covered
// end-to-end by e2e_test.go's TestE2EOldBinaryDegrades and
// TestE2EAuthFailureDoesNotDegrade and is not duplicated here.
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
	"strings"
	"sync"
	"testing"
	"time"

	mcpclient "github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	mcplib "github.com/mark3labs/mcp-go/mcp"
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
// step 2 (CLI adopt) has a token to register.
func (a *mcpAgent) acquireViaMCP(t *testing.T, holder string) acquireResult {
	t.Helper()
	text := a.callTool(t, "input_lease_acquire", map[string]any{"holder": holder})
	var res acquireResult
	if err := json.Unmarshal([]byte(text), &res); err != nil {
		t.Fatalf("acquire reply %q: %v", text, err)
	}
	if res.LeaseID == "" {
		t.Fatalf("acquire reply %q carried no lease_id", text)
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

// assertNoTokenFile fails the test when holder's token file exists.
func assertNoTokenFile(t *testing.T, holder string) {
	t.Helper()
	if _, ok, _ := loadLeaseToken(holder); ok {
		t.Errorf("token file for %q exists; want none", holder)
	}
}

// ---------------------------------------------------------------------------
// Scenario 1: the mutex itself.

// TestLeaseCLIAcquireBlocksExecUntilRelease: A holds, B's exec answers 75
// without running the command, A releases, B's exec then runs the command
// and saves the verified token.
func TestLeaseCLIAcquireBlocksExecUntilRelease(t *testing.T) {
	withTempHome(t)
	s := newE2EServer(t, true)

	res := s.runCLI(t, "acquire", "--holder", "driver-a", "--purpose", "write-seq")
	if res.code != ExitOK {
		t.Fatalf("A acquire = exit %d, stderr %q", res.code, res.stderr)
	}
	if token, ok, _ := loadLeaseToken("driver-a"); !ok || token == "" {
		t.Fatalf("A acquire wrote no usable token file (token %q, ok %v)", token, ok)
	}

	st := statusSnapshot(t, s)
	if !st.Held || st.Holder != "driver-a" || st.Purpose != "write-seq" ||
		st.OwnerIsCaller || st.ExpiresInS <= 0 {
		t.Fatalf("status while held = %+v; want held by driver-a with owner_is_caller=false", st)
	}

	// B is refused: 75, the marker is never created, no token file.
	marker := filepath.Join(t.TempDir(), "marker")
	res = s.runCLI(t, "exec", "--holder", "driver-b", "--wait", "0", "--", "touch", marker)
	if res.code != ExitLeaseHeld {
		t.Fatalf("B exec while held = exit %d, want 75; stderr %q", res.code, res.stderr)
	}
	if want := "Error [LEASE_HELD]: holder=driver-a"; !strings.Contains(res.stderr, want) {
		t.Errorf("B exec stderr = %q, want it to name the holder (%q)", res.stderr, want)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("the blocked exec created the marker; the command must not run")
	}
	assertNoTokenFile(t, "driver-b")

	// A lets go; B's exec now takes the lease and runs the command.
	res = s.runCLI(t, "release", "--holder", "driver-a")
	if res.code != ExitOK {
		t.Fatalf("A release = exit %d, stderr %q", res.code, res.stderr)
	}
	assertNoTokenFile(t, "driver-a") // release removes the dead token

	res = s.runCLI(t, "exec", "--holder", "driver-b", "--", "touch", marker)
	if res.code != ExitOK {
		t.Fatalf("B exec after release = exit %d, stderr %q", res.code, res.stderr)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("the freed exec did not create the marker: %v", err)
	}
	if token, ok, _ := loadLeaseToken("driver-b"); !ok || token == "" {
		t.Errorf("the successful exec saved no token for its holder (token %q, ok %v)", token, ok)
	}
}

// ---------------------------------------------------------------------------
// Scenario 2: release --force's two branches.

// TestLeaseCLIReleaseForce: --force releases another holder's lease via
// that holder's LOCAL token file (the CLI and the server run as the same
// user), but a session-bound lease — taken over MCP, never adopted — has
// no local token: the CLI says so with the remaining seconds, exits 1,
// and leaves the lease untouched.
func TestLeaseCLIReleaseForce(t *testing.T) {
	withTempHome(t)
	s := newE2EServer(t, true)

	// Branch 1: a holder WITH a local token file can be force-released.
	res := s.runCLI(t, "acquire", "--holder", "driver-a")
	if res.code != ExitOK {
		t.Fatalf("acquire = exit %d, stderr %q", res.code, res.stderr)
	}
	res = s.runCLI(t, "release", "--force")
	if res.code != ExitOK {
		t.Fatalf("release --force = exit %d, stderr %q", res.code, res.stderr)
	}
	if want := "released holder driver-a via its local token"; !strings.Contains(res.stdout, want) {
		t.Errorf("force stdout = %q, want %q", res.stdout, want)
	}
	assertNoTokenFile(t, "driver-a")
	if st := statusSnapshot(t, s); st.Held {
		t.Errorf("lease still held after the force release: %+v", st)
	}

	// Branch 2: a session-bound lease has no local token anywhere.
	agent := newMCPAgent(t, s.ts.URL+"/mcp")
	if lr := agent.acquireViaMCP(t, "session-only"); lr.Holder != "session-only" {
		t.Fatalf("agent acquire reply = %+v", lr)
	}
	res = s.runCLI(t, "release", "--force")
	if res.code != ExitErr {
		t.Fatalf("force of a session-bound lease = exit %d, want 1; stderr %q", res.code, res.stderr)
	}
	if !strings.Contains(res.stderr, "无本地 token") || !strings.Contains(res.stderr, "秒后过期") {
		t.Errorf("force stderr = %q, want the no-local-token message with the remaining seconds", res.stderr)
	}
	st := statusSnapshot(t, s)
	if !st.Held || st.Holder != "session-only" {
		t.Errorf("the refused force disturbed the lease: %+v; want it still held by session-only", st)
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
	if res.code != ExitOK || !strings.Contains(res.stdout, "held: false") {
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
	for _, want := range []string{"held: true", "holder: st-h", "purpose: st-purpose", "owner_is_caller: false"} {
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
// adopt; the adopted token then renews for every exec.
func TestLeaseCLIAdoptMixedFlow(t *testing.T) {
	withTempHome(t)
	s := newE2EServer(t, true)

	agent := newMCPAgent(t, s.ts.URL+"/mcp")
	lr := agent.acquireViaMCP(t, "mixed-agent")

	res := s.runCLI(t, "adopt", "--holder", "mixed-agent", "--lease-id", lr.LeaseID)
	if res.code != ExitOK {
		t.Fatalf("adopt = exit %d, stderr %q", res.code, res.stderr)
	}
	if want := "adopted: holder=mixed-agent"; !strings.Contains(res.stdout, want) {
		t.Errorf("adopt stdout = %q, want %q", res.stdout, want)
	}
	if token, ok, _ := loadLeaseToken("mixed-agent"); !ok || token != lr.LeaseID {
		t.Fatalf("token file after adopt = %q, %v; want %q", token, ok, lr.LeaseID)
	}

	// The adopted token authorizes renewal: exec must NOT have to
	// acquire (the lease is held by the agent's session — an acquire
	// would answer LEASE_HELD and exit 75), so exit 0 with the command
	// run is the renewal proof.
	marker := filepath.Join(t.TempDir(), "adopted-marker")
	res = s.runCLI(t, "exec", "--holder", "mixed-agent", "--", "touch", marker)
	if res.code != ExitOK {
		t.Fatalf("exec after adopt = exit %d, stderr %q", res.code, res.stderr)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("the exec after adopt did not run: %v", err)
	}
	if st := statusSnapshot(t, s); !st.Held || st.Holder != "mixed-agent" || st.ExpiresInS <= 0 {
		t.Errorf("status after the adopted exec = %+v; want the lease still held and live", st)
	}
}

// TestLeaseCLIAdoptFromAnotherHome: the task's variant of the flow — the
// lease was taken by a CLI acquire in one HOME; a second HOME (another
// user's shell, or the same driver on another box) reads the lease_id out
// of that token file and adopts it under the matching holder name.
func TestLeaseCLIAdoptFromAnotherHome(t *testing.T) {
	s := newE2EServer(t, true)

	// HOME A: the acquiring side.
	withTempHome(t)
	res := s.runCLI(t, "acquire", "--holder", "adoptable")
	if res.code != ExitOK {
		t.Fatalf("acquire = exit %d, stderr %q", res.code, res.stderr)
	}
	leaseID, ok, err := loadLeaseToken("adoptable")
	if err != nil || !ok || leaseID == "" {
		t.Fatalf("token file after acquire = %q, %v, %v", leaseID, ok, err)
	}

	// HOME B: never acquired anything, adopts the very same lease.
	withTempHome(t)
	assertNoTokenFile(t, "adoptable")
	res = s.runCLI(t, "adopt", "--holder", "adoptable", "--lease-id", leaseID)
	if res.code != ExitOK {
		t.Fatalf("adopt from another home = exit %d, stderr %q", res.code, res.stderr)
	}
	if token, ok, _ := loadLeaseToken("adoptable"); !ok || token != leaseID {
		t.Fatalf("token file after adopt = %q, %v; want %q", token, ok, leaseID)
	}
	// …and the adopted token renews: exec runs under the still-held lease.
	res = s.runCLI(t, "exec", "--holder", "adoptable", "--", "true")
	if res.code != ExitOK {
		t.Fatalf("exec after the cross-home adopt = exit %d, stderr %q", res.code, res.stderr)
	}
}

// TestLeaseCLIAdoptRejectsBadTokenAndHolder: a wrong lease_id and a
// mismatched holder are both exit 1, with a clear reason and no token
// file written.
func TestLeaseCLIAdoptRejectsBadTokenAndHolder(t *testing.T) {
	withTempHome(t)
	s := newE2EServer(t, true)

	agent := newMCPAgent(t, s.ts.URL+"/mcp")
	lr := agent.acquireViaMCP(t, "fail-holder")

	res := s.runCLI(t, "adopt", "--holder", "fail-holder", "--lease-id", "bogus-id")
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

// TestLeaseCLIExecRenewsBeyondOneTTL: the command runs 12 s under a 10 s
// TTL (the lease package's minimum). Afterwards the lease is STILL held,
// live, and unchanged in identity. The pre-command renew alone would
// have expired ~2 s before `sleep 12` ended, so held=true with
// 0 < expires_in_s ≤ 10 proves a renewal fired while the command ran.
func TestLeaseCLIExecRenewsBeyondOneTTL(t *testing.T) {
	if testing.Short() {
		t.Skip("needs ~13 s of wall clock (a 12 s command under a 10 s TTL)")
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

	res = s.runCLI(t, "exec", "--holder", "slow", "--ttl", "10", "--", "sleep", "12")
	if res.code != ExitOK {
		t.Fatalf("long exec = exit %d, stderr %q", res.code, res.stderr)
	}
	if strings.Contains(res.stderr, "renewal failed") {
		t.Errorf("renewals failed during the command: %q", res.stderr)
	}

	after := statusSnapshot(t, s)
	if !after.Held || after.Holder != "slow" {
		t.Fatalf("status after the 12 s command = %+v; the lease must still be held by slow", after)
	}
	if after.AcquiredAt != before.AcquiredAt {
		t.Errorf("acquired_at changed (%q → %q); renew must extend the same lease, not re-take it",
			before.AcquiredAt, after.AcquiredAt)
	}
	if after.ExpiresInS <= 0 || after.ExpiresInS > 10 {
		t.Errorf("expires_in_s after the command = %d, want 1..10: the lease must have been renewed "+
			"while sleep ran (12 s > one 10 s TTL; without a mid-command renewal it would be expired)", after.ExpiresInS)
	}
}

// ---------------------------------------------------------------------------
// Scenario 6 is e2e_test.go's TestE2EOldBinaryDegrades (degrades AND runs
// the command) and TestE2EAuthFailureDoesNotDegrade (401: exit 1, command
// NOT run) — both real-server, both exec paths, not duplicated here.

// ---------------------------------------------------------------------------
// Scenario 7: both P1-7 `-c` spellings through the real main.go dispatch.

// The binary is built once per test process into a shared temp dir that
// TestMain removes.
var (
	realBinOnce sync.Once
	realBinDir  string
	realBinPath string
	realBinErr  error
)

// buildRealBinary compiles ./cmd/server once and returns its path.
func buildRealBinary(t *testing.T) string {
	t.Helper()
	realBinOnce.Do(func() {
		goBin, err := exec.LookPath("go")
		if err != nil {
			realBinErr = fmt.Errorf("go not in PATH: %w", err)
			return
		}
		dir, err := os.MkdirTemp("", "hb-p19-binary-*")
		if err != nil {
			realBinErr = err
			return
		}
		realBinDir = dir
		realBinPath = filepath.Join(dir, "hermes-browser")
		build := exec.Command(goBin, "build", "-o", realBinPath, "./cmd/server")
		build.Dir = "../.." // the repo root, from internal/cli
		if out, err := build.CombinedOutput(); err != nil {
			realBinErr = fmt.Errorf("go build ./cmd/server: %w\n%s", err, out)
		}
	})
	if realBinErr != nil {
		t.Fatalf("building the real binary: %v", realBinErr)
	}
	return realBinPath
}

// TestLeaseCLIBinaryAcceptsBothConfigFlagForms: the real binary, dispatch
// included, accepts `lease -c x.yaml status` and `-c x.yaml lease status`
// alike — both exit 0 against the in-process server with identical
// output. The subprocess's HOME points at a temp dir, so the real
// ~/.hermes-browser is never touched.
func TestLeaseCLIBinaryAcceptsBothConfigFlagForms(t *testing.T) {
	if testing.Short() {
		t.Skip("building the real binary is skipped in -short")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skipf("go not in PATH (%v); the real-binary -c test needs it", err)
	}
	bin := buildRealBinary(t)
	s := newE2EServer(t, true)
	withTempHome(t) // the subprocess inherits this HOME

	run := func(args ...string) (stdout, stderr string, code int) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, bin, args...)
		var out, errOut bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errOut
		err := cmd.Run()
		if err == nil {
			return out.String(), errOut.String(), 0
		}
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return out.String(), errOut.String(), ee.ExitCode()
		}
		t.Fatalf("running %v: %v", args, err)
		return "", "", -1
	}

	out1, err1, code1 := run("-c", s.cfgPath, "lease", "status")
	out2, err2, code2 := run("lease", "-c", s.cfgPath, "status")

	if code1 != 0 || code2 != 0 {
		t.Errorf("-c spellings: exit codes %d / %d, want 0 / 0 (stderr %q / %q)", code1, code2, err1, err2)
	}
	if err1 != "" || err2 != "" {
		t.Errorf("-c spellings wrote stderr:\n--\n%s\n--\n%s\n--", err1, err2)
	}
	if out1 != out2 {
		t.Errorf("the two -c spellings disagree:\nfirst:  %q\nsecond: %q", out1, out2)
	}
	if !strings.Contains(out1, "held: false") {
		t.Errorf("status output = %q, want the free-lease rendering", out1)
	}
}

// ---------------------------------------------------------------------------
// Scenario 8: exit codes and token file side effects.

// TestLeaseCLITokenFilesAndExitCodes: success 0 with a 0600 token in a
// 0700 directory; being held 75 without writing anything; a failed adopt
// 1 without writing anything; release clears the file.
func TestLeaseCLITokenFilesAndExitCodes(t *testing.T) {
	withTempHome(t)
	s := newE2EServer(t, true)

	res := s.runCLI(t, "acquire", "--holder", "perm-h")
	if res.code != ExitOK {
		t.Fatalf("acquire = exit %d, stderr %q", res.code, res.stderr)
	}
	path, err := leaseTokenPath("perm-h")
	if err != nil {
		t.Fatalf("leaseTokenPath: %v", err)
	}
	if fi, err := os.Stat(path); err != nil {
		t.Errorf("token file after acquire: %v", err)
	} else if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Errorf("token file permissions = %o, want 600", perm)
	}
	if fi, err := os.Stat(filepath.Dir(path)); err != nil {
		t.Errorf("lease token dir: %v", err)
	} else if perm := fi.Mode().Perm(); perm != 0o700 {
		t.Errorf("lease token dir permissions = %o, want 700", perm)
	}

	// Held: 75, nothing written for the blocked holder.
	res = s.runCLI(t, "acquire", "--holder", "blocked-h")
	if res.code != ExitLeaseHeld {
		t.Fatalf("held acquire = exit %d, want 75; stderr %q", res.code, res.stderr)
	}
	if want := "Error [LEASE_HELD]: holder=perm-h"; !strings.Contains(res.stderr, want) {
		t.Errorf("held acquire stderr = %q, want the server text (%q)", res.stderr, want)
	}
	assertNoTokenFile(t, "blocked-h")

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
}

// TestMain removes the once-built real binary's temp dir.
func TestMain(m *testing.M) {
	code := m.Run()
	if realBinDir != "" {
		os.RemoveAll(realBinDir)
	}
	os.Exit(code)
}
