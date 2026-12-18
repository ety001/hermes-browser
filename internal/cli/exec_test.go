// exec's renewal loop and token-candidate handling (P1-8 §3.3): the
// TTL/3 interval, the renew-or-acquire order, what a renewal failure may
// and may not do to the running command, and the session's lifetime.
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRenewInterval(t *testing.T) {
	cases := map[int]time.Duration{
		-5:  time.Second, // a nonsensical reading never spins
		0:   time.Second,
		1:   time.Second,
		2:   time.Second, // 2/3 truncates to 0 → floor
		3:   time.Second,
		30:  10 * time.Second,
		120: 40 * time.Second,
		600: 200 * time.Second,
	}
	for in, want := range cases {
		if got := renewInterval(in); got != want {
			t.Errorf("renewInterval(%d) = %v, want %v", in, got, want)
		}
	}
}

// TestRunExecClosesItsSession: exec keeps the session for its renewals,
// and must still terminate it when the command ends — the other
// subcommands do, and a session left open stays registered on the server
// for good (no idle sweeper).
func TestRunExecClosesItsSession(t *testing.T) {
	withTempHome(t)
	sc := newExecScenario(t)
	sc.fs.replies["input_lease_acquire"] = func(map[string]any) (*toolReply, error) {
		return jsonReply(`{"lease_id":"tok","holder":"h","expires_in_s":120}`)
	}
	stubSession(t, sc.fs)
	var out, errOut strings.Builder
	if code := Run([]string{"exec", "--holder", "h", "--", "true"}, &out, &errOut); code != ExitOK {
		t.Fatalf("exec exit = %d, stderr %q", code, errOut.String())
	}
	if !sc.fs.isClosed() {
		t.Error("exec returned without closing its MCP session")
	}
}

// TestRunExecExplicitStaleLeaseIDKeepsSavedToken: an explicit --lease-id
// that turns out stale must not take the holder's saved token down with
// it. The saved token is tried next; only a stale token that came FROM
// the file deletes the file.
func TestRunExecExplicitStaleLeaseIDKeepsSavedToken(t *testing.T) {
	withTempHome(t)
	if _, err := saveLeaseToken("h", "saved-live"); err != nil {
		t.Fatalf("saveLeaseToken: %v", err)
	}
	sc := newExecScenario(t)
	fs := sc.fs
	fs.replies["input_lease_renew"] = func(args map[string]any) (*toolReply, error) {
		if args["lease_id"] == "saved-live" {
			return jsonReply(`{"expires_in_s":300}`)
		}
		return notOwnerReply()
	}
	fs.replies["input_lease_acquire"] = func(map[string]any) (*toolReply, error) {
		t.Errorf("acquire called; the saved token is live and should have been renewed")
		return heldReply("h")
	}
	stubSession(t, fs)

	var out, errOut strings.Builder
	code := Run([]string{"exec", "--holder", "h", "--lease-id", "stale-explicit", "--", "true"}, &out, &errOut)
	if code != ExitOK {
		t.Fatalf("exec exit = %d, stderr %q", code, errOut.String())
	}
	if sc.runnerN != 1 {
		t.Fatalf("command ran %d times, want 1", sc.runnerN)
	}
	renews := fs.callsOf("input_lease_renew")
	if len(renews) != 2 || renews[0].args["lease_id"] != "stale-explicit" || renews[1].args["lease_id"] != "saved-live" {
		t.Fatalf("renew calls = %+v; want the explicit token first, then the saved one", renews)
	}
	token, ok, _ := loadLeaseToken("h")
	if !ok || token != "saved-live" {
		t.Fatalf("token file = %q, %v; a stale --lease-id must not delete the holder's live saved token", token, ok)
	}

	// The deletion would bite when the saved token cannot be confirmed
	// right now (the server failed to answer its renew): exec must stop
	// with a hard error and leave the saved token exactly as it was —
	// the lease it belongs to is still out there until it expires.
	fs.replies["input_lease_renew"] = func(args map[string]any) (*toolReply, error) {
		if args["lease_id"] == "saved-live" {
			return nil, errors.New(`Post "/mcp": context deadline exceeded`)
		}
		return notOwnerReply()
	}
	out.Reset()
	errOut.Reset()
	code = Run([]string{"exec", "--holder", "h", "--lease-id", "stale-explicit", "--", "true"}, &out, &errOut)
	if code != ExitErr || sc.runnerN != 1 {
		t.Fatalf("exec exit = %d (ran %d commands in total), want 1 and no second run; stderr %q", code, sc.runnerN, errOut.String())
	}
	if token, ok, _ := loadLeaseToken("h"); !ok || token != "saved-live" {
		t.Fatalf("token file = %q, %v after a failed exec; the saved token must survive a stale --lease-id", token, ok)
	}
}

// TestRunExecSavesVerifiedExplicitLeaseID: a --lease-id that verifies is
// registered as the holder's token, so a later plain `release --holder H`
// finds it (same as after an acquire).
func TestRunExecSavesVerifiedExplicitLeaseID(t *testing.T) {
	withTempHome(t)
	sc := newExecScenario(t)
	fs := sc.fs
	fs.replies["input_lease_renew"] = func(args map[string]any) (*toolReply, error) {
		if args["lease_id"] != "handover-token" {
			t.Errorf("renew args = %v, want the explicit token", args)
		}
		return jsonReply(`{"expires_in_s":240}`)
	}
	fs.replies["input_lease_acquire"] = func(map[string]any) (*toolReply, error) {
		t.Error("acquire called although the explicit token verified")
		return nil, errors.New("unreachable")
	}
	stubSession(t, fs)

	var out, errOut strings.Builder
	code := Run([]string{"exec", "--holder", "h", "--lease-id", "handover-token", "--", "true"}, &out, &errOut)
	if code != ExitOK || sc.runnerN != 1 {
		t.Fatalf("exec exit = %d, ran %d, stderr %q", code, sc.runnerN, errOut.String())
	}
	if token, ok, _ := loadLeaseToken("h"); !ok || token != "handover-token" {
		t.Errorf("token file = %q, %v; want the verified --lease-id saved for the holder", token, ok)
	}
}

// TestRunExecExplicitStaleLeaseIDWithoutSavedTokenAcquires: with nothing
// else to try, a stale --lease-id falls through to acquire.
func TestRunExecExplicitStaleLeaseIDWithoutSavedTokenAcquires(t *testing.T) {
	withTempHome(t)
	sc := newExecScenario(t)
	fs := sc.fs
	fs.replies["input_lease_renew"] = func(map[string]any) (*toolReply, error) { return notOwnerReply() }
	fs.replies["input_lease_acquire"] = func(map[string]any) (*toolReply, error) {
		return jsonReply(`{"lease_id":"fresh","holder":"h","expires_in_s":120}`)
	}
	stubSession(t, fs)

	var out, errOut strings.Builder
	code := Run([]string{"exec", "--holder", "h", "--lease-id", "stale", "--", "true"}, &out, &errOut)
	if code != ExitOK || sc.runnerN != 1 {
		t.Fatalf("exec exit = %d, ran %d, stderr %q", code, sc.runnerN, errOut.String())
	}
	if len(fs.callsOf("input_lease_acquire")) != 1 {
		t.Error("acquire not attempted after a stale --lease-id")
	}
	if token, ok, _ := loadLeaseToken("h"); !ok || token != "fresh" {
		t.Fatalf("token file = %q, %v; want fresh", token, ok)
	}
}

// TestRunExecRenewalNotOwnerStopsRenewing: once a renewal answers
// LEASE_NOT_OWNER the token is dead for good — a new lease never reuses
// an old ID — so retrying every interval is pure noise. The command is
// neither killed nor disturbed; the loss is reported once it ends.
func TestRunExecRenewalNotOwnerStopsRenewing(t *testing.T) {
	withTempHome(t)
	sc := newExecScenario(t)
	fs := sc.fs
	renewed := make(chan struct{}, 8)
	fs.replies["input_lease_acquire"] = func(map[string]any) (*toolReply, error) {
		return jsonReply(`{"lease_id":"tok","holder":"h","expires_in_s":12}`)
	}
	fs.replies["input_lease_renew"] = func(map[string]any) (*toolReply, error) {
		renewed <- struct{}{}
		return parseToolReply("Error [LEASE_NOT_OWNER]: lease is held by someone-else"), nil
	}
	stubSession(t, fs)

	// The command stays alive well after the first renewal was answered
	// and two more ticks are queued: a renewer that wrongly kept going
	// would pick them up at once.
	// The command stays alive well after the first renewal was answered
	// and two more ticks are queued: a renewer that wrongly kept going
	// would pick them up at once.
	finished := make(chan struct{})
	prev := execRunner
	execRunner = func(cmd []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
		sc.fire <- time.Time{}
		if !awaitSignal(renewed) {
			return 98, nil // the first renewal never happened
		}
		sc.fire <- time.Time{}
		sc.fire <- time.Time{}
		if !awaitSignal(finished) {
			return 97, nil
		}
		return 9, nil
	}
	t.Cleanup(func() { execRunner = prev })

	var out, errOut strings.Builder
	done := make(chan int, 1)
	go func() { done <- Run([]string{"exec", "--holder", "h", "--", "true"}, &out, &errOut) }()
	time.Sleep(50 * time.Millisecond)
	close(finished)
	select {
	case code := <-done:
		if code != 9 {
			t.Fatalf("exec exit = %d; a lost lease must not change the command's code", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("exec did not return after the command ended")
	}
	if n := len(fs.callsOf("input_lease_renew")); n != 1 {
		t.Errorf("%d renewals after LEASE_NOT_OWNER, want exactly 1 (then stop)", n)
	}
	if !strings.Contains(errOut.String(), "lease no longer held, renewals stopped: Error [LEASE_NOT_OWNER]") {
		t.Errorf("stderr = %q; want the lease loss reported after the command", errOut.String())
	}
}

// TestRunExecRepeatedRenewalFailureReportedOnce: a failure that repeats
// on consecutive renewals is reported once with a count, not once per
// interval.
func TestRunExecRepeatedRenewalFailureReportedOnce(t *testing.T) {
	withTempHome(t)
	sc := newExecScenario(t)
	fs := sc.fs
	fs.replies["input_lease_acquire"] = func(map[string]any) (*toolReply, error) {
		return jsonReply(`{"lease_id":"tok","holder":"h","expires_in_s":12}`)
	}
	stubSession(t, fs)

	renewed := make(chan struct{}, 8)
	prev := execRunner
	execRunner = func(cmd []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
		for i := 0; i < 3; i++ {
			sc.fire <- time.Time{}
			if !awaitSignal(renewed) {
				return 98, nil // a renewal never happened
			}
		}
		return 0, nil
	}
	t.Cleanup(func() { execRunner = prev })
	fs.replies["input_lease_renew"] = func(map[string]any) (*toolReply, error) {
		renewed <- struct{}{}
		return parseToolReply("Error: upstream flaking"), nil
	}

	var out, errOut strings.Builder
	if code := Run([]string{"exec", "--holder", "h", "--", "true"}, &out, &errOut); code != ExitOK {
		t.Fatalf("exec exit = %d, stderr %q", code, errOut.String())
	}
	if n := strings.Count(errOut.String(), "lease: WARN renewal failed"); n != 1 {
		t.Errorf("renewal failure reported %d times, want once:\n%s", n, errOut.String())
	}
	if !strings.Contains(errOut.String(), "lease: WARN renewal failed (3×): Error: upstream flaking") {
		t.Errorf("stderr = %q", errOut.String())
	}
}

// TestRunExecAbandonsInFlightRenewWhenCommandEnds: when the command
// ends while a renewal is still waiting on the server, the CLI must not
// sit out the request's timeout before returning the command's exit
// code. The call is canceled, and the abandonment is not a failure.
func TestRunExecAbandonsInFlightRenewWhenCommandEnds(t *testing.T) {
	withTempHome(t)
	sc := newExecScenario(t)
	fs := sc.fs
	fs.replies["input_lease_acquire"] = func(map[string]any) (*toolReply, error) {
		return jsonReply(`{"lease_id":"tok","holder":"h","expires_in_s":12}`)
	}
	inFlight := make(chan struct{}, 1)
	sawCancel := make(chan struct{}, 1)
	fs.before = func(ctx context.Context, tool string) {
		if tool != "input_lease_renew" {
			return
		}
		inFlight <- struct{}{}
		<-ctx.Done() // a server that never answers
		sawCancel <- struct{}{}
	}
	fs.replies["input_lease_renew"] = func(map[string]any) (*toolReply, error) {
		return nil, errors.New("unreachable: the call was canceled before the server answered")
	}
	stubSession(t, fs)

	prev := execRunner
	execRunner = func(cmd []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
		sc.fire <- time.Time{}
		if !awaitSignal(inFlight) {
			return 98, nil // the renewal never reached the server
		}
		return 4, nil // …and now the command ends
	}
	t.Cleanup(func() { execRunner = prev })

	var out, errOut strings.Builder
	done := make(chan int, 1)
	go func() { done <- Run([]string{"exec", "--holder", "h", "--", "true"}, &out, &errOut) }()
	select {
	case code := <-done:
		if code != 4 {
			t.Fatalf("exec exit = %d, want the command's own 4", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("exec waited for the in-flight renewal instead of abandoning it")
	}
	select {
	case <-sawCancel:
	case <-time.After(5 * time.Second):
		t.Fatal("the in-flight renewal was not canceled")
	}
	if strings.Contains(errOut.String(), "renewal failed") {
		t.Errorf("an abandoned renewal is not a failure; stderr = %q", errOut.String())
	}
}

// TestRunExecDegradedAtTheLeaseCallRunsTheCommand: the lease system can
// turn out to be unavailable only at the input_lease_* call (an old
// binary answers initialize like any other). exec then runs the command
// without a lease and answers with the command's own code.
func TestRunExecDegradedAtTheLeaseCallRunsTheCommand(t *testing.T) {
	withTempHome(t)
	sc := newExecScenario(t)
	sc.fs.replies["input_lease_acquire"] = func(map[string]any) (*toolReply, error) {
		return nil, oldBinaryError("input_lease_acquire")
	}
	stubSession(t, sc.fs)

	var out, errOut strings.Builder
	code := Run([]string{"exec", "--holder", "h", "--", "true"}, &out, &errOut)
	if code != ExitOK || sc.runnerN != 1 {
		t.Fatalf("exec exit = %d, ran %d times; want the command run, exit 0", code, sc.runnerN)
	}
	if !strings.Contains(errOut.String(), degradedWarn) {
		t.Errorf("stderr = %q, want the WARN line", errOut.String())
	}
	if !strings.Contains(errOut.String(), "predates the input_lease tools") {
		t.Errorf("stderr = %q, want the reason spelled out", errOut.String())
	}
	if _, ok, _ := loadLeaseToken("h"); ok {
		t.Error("degraded exec wrote a token file")
	}
	// Same for a renew that finds the lease system gone (the server was
	// replaced while the CLI held a saved token).
	sc = newExecScenario(t)
	if _, err := saveLeaseToken("h", "tok"); err != nil {
		t.Fatalf("saveLeaseToken: %v", err)
	}
	sc.fs.replies["input_lease_renew"] = func(map[string]any) (*toolReply, error) {
		return nil, oldBinaryError("input_lease_renew")
	}
	sc.fs.replies["input_lease_acquire"] = func(map[string]any) (*toolReply, error) {
		t.Error("acquire attempted after the renew already showed the lease system unavailable")
		return nil, errors.New("unreachable")
	}
	stubSession(t, sc.fs)
	out.Reset()
	errOut.Reset()
	if code := Run([]string{"exec", "--holder", "h", "--", "true"}, &out, &errOut); code != ExitOK || sc.runnerN != 1 {
		t.Fatalf("exec exit = %d, ran %d times, stderr %q", code, sc.runnerN, errOut.String())
	}
}

// TestRunExecDegradedRenewalMidCommandIsReportedNotFatal: the renewal
// goroutine meeting an unreachable server records it and keeps the
// command running.
func TestRunExecDegradedRenewalMidCommandIsReportedNotFatal(t *testing.T) {
	withTempHome(t)
	sc := newExecScenario(t)
	fs := sc.fs
	fs.replies["input_lease_acquire"] = func(map[string]any) (*toolReply, error) {
		return jsonReply(`{"lease_id":"tok","holder":"h","expires_in_s":12}`)
	}
	renewed := make(chan struct{}, 8)
	fs.replies["input_lease_renew"] = func(map[string]any) (*toolReply, error) {
		renewed <- struct{}{}
		return nil, fmt.Errorf(`Post "http://127.0.0.1:1/mcp": dial tcp 127.0.0.1:1: connect: connection refused`)
	}
	stubSession(t, fs)
	prev := execRunner
	execRunner = func(cmd []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
		sc.fire <- time.Time{}
		if !awaitSignal(renewed) {
			return 98, nil // the failing renewal never happened
		}
		return 6, nil
	}
	t.Cleanup(func() { execRunner = prev })

	var out, errOut strings.Builder
	code := Run([]string{"exec", "--holder", "h", "--", "true"}, &out, &errOut)
	if code != 6 {
		t.Fatalf("exec exit = %d, want the command's own 6", code)
	}
	if !strings.Contains(errOut.String(), "lease: WARN renewal failed: renew call failed:") {
		t.Errorf("stderr = %q, want the renewal failure reported", errOut.String())
	}
}

// TestRunExecMissingCommandExits127: a command that cannot be started is
// reported and exits 127, with the lease left as it is (not released).
func TestRunExecMissingCommandExits127(t *testing.T) {
	withTempHome(t)
	realRunner := execRunner // captured before the scenario fakes it
	sc := newExecScenario(t)
	execRunner = realRunner
	sc.fs.replies["input_lease_acquire"] = func(map[string]any) (*toolReply, error) {
		return jsonReply(`{"lease_id":"tok","holder":"h","expires_in_s":120}`)
	}
	stubSession(t, sc.fs)
	missing := filepath.Join(t.TempDir(), "definitely-not-here")
	var out, errOut strings.Builder
	code := Run([]string{"exec", "--holder", "h", "--", missing}, &out, &errOut)
	if code != 127 {
		t.Fatalf("exec of a missing command = exit %d, want 127", code)
	}
	if !strings.Contains(errOut.String(), "no such file or directory") {
		t.Errorf("stderr = %q, want the start failure reported", errOut.String())
	}
	if len(sc.fs.callsOf("input_lease_release")) != 0 {
		t.Error("exec released the lease; it must not")
	}
	if token, ok, _ := loadLeaseToken("h"); !ok || token != "tok" {
		t.Errorf("token file = %q, %v; want the acquired token kept", token, ok)
	}
}
