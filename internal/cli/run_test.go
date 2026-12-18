// Subcommand behavior with a scripted session (P1-8 §H): exit codes, token
// file side effects, degradation verdicts and the exec renewal loop. The
// real-server integration is P1-9; here the session seam (openSessionFunc)
// and the command runner / renewal timer seams are faked, so the logic runs
// deterministically without a server.
package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeSession scripts callTool replies per tool and records every call.
// The records are mutex-guarded: exec's renewal goroutine calls the
// session while the test goroutine reads the log.
type fakeSession struct {
	replies map[string]func(args map[string]any) (*toolReply, error)
	// before, when set, runs at the start of every call with the
	// caller's context; a test blocks on ctx.Done() here to prove a call
	// is abandoned once exec's command has ended.
	before func(ctx context.Context, tool string)

	mu     sync.Mutex
	calls  []fakeCall
	closed bool
}

type fakeCall struct {
	tool string
	args map[string]any
	ctx  context.Context
}

func (f *fakeSession) callTool(ctx context.Context, name string, args map[string]any) (*toolReply, error) {
	f.mu.Lock()
	f.calls = append(f.calls, fakeCall{tool: name, args: args, ctx: ctx})
	f.mu.Unlock()
	if f.before != nil {
		f.before(ctx, name)
	}
	fn, ok := f.replies[name]
	if !ok {
		return nil, fmt.Errorf("fakeSession: unexpected tool %q", name)
	}
	return fn(args)
}

func (f *fakeSession) Close() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
}

func (f *fakeSession) callsOf(tool string) []fakeCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []fakeCall
	for _, c := range f.calls {
		if c.tool == tool {
			out = append(out, c)
		}
	}
	return out
}

func (f *fakeSession) isClosed() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.closed
}

func jsonReply(text string) (*toolReply, error) {
	return parseToolReply(text), nil
}

func heldReply(holder string) (*toolReply, error) {
	return parseToolReply(fmt.Sprintf(
		"Error [LEASE_HELD]: holder=%s purpose=test expires_in_s=42", holder)), nil
}

func notOwnerReply() (*toolReply, error) {
	return parseToolReply("Error [LEASE_NOT_OWNER]: no lease is currently held"), nil
}

// stubSession installs fs as the session every subcommand dials.
func stubSession(t *testing.T, fs *fakeSession) {
	t.Helper()
	openSessionFunc = func(lf *leaseFlags, stderr io.Writer) (session, bool, int) {
		return fs, true, ExitOK
	}
	t.Cleanup(func() { openSessionFunc = openSession })
}

// stubDegraded makes every subcommand see the unavailable-lease verdict.
func stubDegraded(t *testing.T, errOut *bytes.Buffer) {
	t.Helper()
	openSessionFunc = func(lf *leaseFlags, stderr io.Writer) (session, bool, int) {
		fmt.Fprintln(stderr, degradedWarn)
		return nil, false, ExitOK
	}
	t.Cleanup(func() { openSessionFunc = openSession })
}

func TestRunStatusJSONAndReadable(t *testing.T) {
	withTempHome(t)
	free := `{"held":false,"holder":"","purpose":"","acquired_at":"","expires_in_s":0,"owner_is_caller":false}`
	fs := &fakeSession{replies: map[string]func(map[string]any) (*toolReply, error){
		"input_lease_status": func(args map[string]any) (*toolReply, error) {
			if len(args) != 0 {
				return nil, fmt.Errorf("status must not send arguments, got %v", args)
			}
			return jsonReply(free)
		},
	}}
	stubSession(t, fs)

	var out, errOut bytes.Buffer
	if code := Run([]string{"status", "--json"}, &out, &errOut); code != ExitOK {
		t.Fatalf("status --json exit = %d, stderr %q", code, errOut.String())
	}
	if got := strings.TrimSpace(out.String()); got != free {
		t.Fatalf("status --json output = %q, want raw %q", got, free)
	}

	out.Reset()
	if code := Run([]string{"status"}, &out, &errOut); code != ExitOK {
		t.Fatalf("status exit = %d", code)
	}
	for _, want := range []string{"held: false", "holder: ", "expires_in_s: 0", "owner_is_caller: false"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("readable status missing %q:\n%s", want, out.String())
		}
	}
	if errOut.Len() != 0 {
		t.Errorf("unexpected stderr: %q", errOut.String())
	}
	if !fs.isClosed() {
		t.Error("session was not closed")
	}
}

func TestRunAcquireSuccessSavesToken(t *testing.T) {
	withTempHome(t)
	fs := &fakeSession{replies: map[string]func(map[string]any) (*toolReply, error){
		"input_lease_acquire": func(args map[string]any) (*toolReply, error) {
			if args["holder"] != "gemini-brainstorm" {
				return nil, fmt.Errorf("holder arg = %v", args["holder"])
			}
			if args["ttl_s"] != float64(300) || args["wait_s"] != float64(7) {
				return nil, fmt.Errorf("ttl/wait args = %v", args)
			}
			return jsonReply(`{"lease_id":"tok-123","holder":"gemini-brainstorm","expires_in_s":300}`)
		},
	}}
	stubSession(t, fs)

	var out, errOut bytes.Buffer
	code := Run([]string{"acquire", "--holder", "gemini-brainstorm", "--ttl", "300", "--wait", "7"}, &out, &errOut)
	if code != ExitOK {
		t.Fatalf("acquire exit = %d, stderr %q", code, errOut.String())
	}
	token, ok, err := loadLeaseToken("gemini-brainstorm")
	if err != nil || !ok || token != "tok-123" {
		t.Fatalf("token file = %q, %v, %v", token, ok, err)
	}
	if !strings.Contains(out.String(), "lease_id: tok-123") {
		t.Errorf("stdout = %q", out.String())
	}
}

func TestRunAcquireHeldExits75WithoutTokenFile(t *testing.T) {
	withTempHome(t)
	fs := &fakeSession{replies: map[string]func(map[string]any) (*toolReply, error){
		"input_lease_acquire": func(map[string]any) (*toolReply, error) {
			return heldReply("aws-sso-auth")
		},
	}}
	stubSession(t, fs)

	var out, errOut bytes.Buffer
	code := Run([]string{"acquire", "--holder", "gemini-brainstorm"}, &out, &errOut)
	if code != ExitLeaseHeld {
		t.Fatalf("acquire exit = %d, want 75", code)
	}
	if _, ok, _ := loadLeaseToken("gemini-brainstorm"); ok {
		t.Error("token file written despite LEASE_HELD")
	}
	if want := "Error [LEASE_HELD]: holder=aws-sso-auth purpose=test expires_in_s=42"; strings.TrimSpace(errOut.String()) != want {
		t.Fatalf("stderr = %q, want verbatim %q", errOut.String(), want)
	}
	if out.Len() != 0 {
		t.Errorf("unexpected stdout: %q", out.String())
	}
}

func TestRunAcquireDegradedExitsZero(t *testing.T) {
	withTempHome(t)
	var errOut bytes.Buffer
	stubDegraded(t, &errOut)
	var out bytes.Buffer
	if code := Run([]string{"acquire", "--holder", "h"}, &out, &errOut); code != ExitOK {
		t.Fatalf("degraded acquire exit = %d, want 0", code)
	}
	if !strings.Contains(errOut.String(), degradedWarn) {
		t.Errorf("stderr missing WARN line: %q", errOut.String())
	}
	if _, ok, _ := loadLeaseToken("h"); ok {
		t.Error("token file written in degraded mode")
	}
}

func TestRunAdoptValidatesHolderAndToken(t *testing.T) {
	withTempHome(t)
	fs := &fakeSession{replies: map[string]func(map[string]any) (*toolReply, error){
		"input_lease_status": func(args map[string]any) (*toolReply, error) {
			if fmt.Sprint(args["lease_id"]) != "tok-abc" {
				return nil, fmt.Errorf("status args = %v, want lease_id tok-abc", args)
			}
			return jsonReply(`{"held":true,"holder":"gemini-brainstorm","purpose":"","acquired_at":"2026-12-18T12:00:00Z","expires_in_s":250,"owner_is_caller":true}`)
		},
	}}
	stubSession(t, fs)

	var out, errOut bytes.Buffer
	code := Run([]string{"adopt", "--holder", "gemini-brainstorm", "--lease-id", "tok-abc"}, &out, &errOut)
	if code != ExitOK {
		t.Fatalf("adopt exit = %d, stderr %q", code, errOut.String())
	}
	token, ok, _ := loadLeaseToken("gemini-brainstorm")
	if !ok || token != "tok-abc" {
		t.Fatalf("token file = %q, %v", token, ok)
	}
	if fs.callsOf("input_lease_renew") != nil {
		t.Error("adopt must not renew (that would move the expiry)")
	}
}

func TestRunAdoptRejectsWrongTokenAndHolder(t *testing.T) {
	withTempHome(t)
	fs := &fakeSession{replies: map[string]func(map[string]any) (*toolReply, error){
		"input_lease_status": func(args map[string]any) (*toolReply, error) {
			// The token is NOT the current lease.
			return jsonReply(`{"held":true,"holder":"gemini-brainstorm","purpose":"","acquired_at":"","expires_in_s":9,"owner_is_caller":false}`)
		},
	}}
	stubSession(t, fs)
	var out, errOut bytes.Buffer
	if code := Run([]string{"adopt", "--holder", "gemini-brainstorm", "--lease-id", "stale"}, &out, &errOut); code != ExitErr {
		t.Fatalf("adopt wrong-token exit = %d, want 1", code)
	}
	if _, ok, _ := loadLeaseToken("gemini-brainstorm"); ok {
		t.Error("token file written despite failed adopt")
	}
	if !strings.Contains(errOut.String(), "lease_id is not the current lease") {
		t.Errorf("stderr = %q", errOut.String())
	}

	// Holder mismatch: token valid, but the lease belongs to someone else.
	fs.replies["input_lease_status"] = func(map[string]any) (*toolReply, error) {
		return jsonReply(`{"held":true,"holder":"aws-sso-auth","purpose":"","acquired_at":"","expires_in_s":9,"owner_is_caller":true}`)
	}
	errOut.Reset()
	if code := Run([]string{"adopt", "--holder", "gemini-brainstorm", "--lease-id", "tok"}, &out, &errOut); code != ExitErr {
		t.Fatalf("adopt holder-mismatch exit = %d, want 1", code)
	}
	if !strings.Contains(errOut.String(), `lease holder is "aws-sso-auth"`) {
		t.Errorf("stderr = %q", errOut.String())
	}
}

func TestRunAdoptDegradedDoesNotWriteToken(t *testing.T) {
	withTempHome(t)
	var errOut bytes.Buffer
	stubDegraded(t, &errOut)
	var out bytes.Buffer
	if code := Run([]string{"adopt", "--holder", "h", "--lease-id", "tok"}, &out, &errOut); code != ExitOK {
		t.Fatalf("degraded adopt exit = %d, want 0", code)
	}
	if _, ok, _ := loadLeaseToken("h"); ok {
		t.Error("degraded adopt wrote an unverified token")
	}
	if !strings.Contains(errOut.String(), degradedWarn) {
		t.Errorf("stderr = %q", errOut.String())
	}
}

func TestRunReleasePlainAndForce(t *testing.T) {
	withTempHome(t)

	t.Run("plain by holder file", func(t *testing.T) {
		if _, err := saveLeaseToken("h", "tok-1"); err != nil {
			t.Fatalf("saveLeaseToken: %v", err)
		}
		fs := &fakeSession{replies: map[string]func(map[string]any) (*toolReply, error){
			"input_lease_release": func(args map[string]any) (*toolReply, error) {
				if args["lease_id"] != "tok-1" {
					return nil, fmt.Errorf("release args = %v", args)
				}
				return jsonReply(`{"released":true}`)
			},
		}}
		stubSession(t, fs)
		var out, errOut bytes.Buffer
		if code := Run([]string{"release", "--holder", "h"}, &out, &errOut); code != ExitOK {
			t.Fatalf("release exit = %d, stderr %q", code, errOut.String())
		}
		if _, ok, _ := loadLeaseToken("h"); ok {
			t.Error("token file kept after release")
		}
	})

	t.Run("plain not owner exits 1 and clears stale token", func(t *testing.T) {
		if _, err := saveLeaseToken("h", "stale"); err != nil {
			t.Fatalf("saveLeaseToken: %v", err)
		}
		fs := &fakeSession{replies: map[string]func(map[string]any) (*toolReply, error){
			"input_lease_release": func(map[string]any) (*toolReply, error) {
				return notOwnerReply()
			},
		}}
		stubSession(t, fs)
		var out, errOut bytes.Buffer
		if code := Run([]string{"release", "--holder", "h"}, &out, &errOut); code != ExitErr {
			t.Fatalf("release not-owner exit = %d, want 1", code)
		}
		if _, ok, _ := loadLeaseToken("h"); ok {
			t.Error("stale token kept after LEASE_NOT_OWNER")
		}
	})

	t.Run("force via current holder's local token", func(t *testing.T) {
		if _, err := saveLeaseToken("aws-sso-auth", "tok-2"); err != nil {
			t.Fatalf("saveLeaseToken: %v", err)
		}
		fs := &fakeSession{replies: map[string]func(map[string]any) (*toolReply, error){
			"input_lease_status": func(args map[string]any) (*toolReply, error) {
				if len(args) != 0 {
					return nil, fmt.Errorf("force status must not pass lease_id, got %v", args)
				}
				return jsonReply(`{"held":true,"holder":"aws-sso-auth","purpose":"","acquired_at":"","expires_in_s":30,"owner_is_caller":false}`)
			},
			"input_lease_release": func(args map[string]any) (*toolReply, error) {
				if args["lease_id"] != "tok-2" {
					return nil, fmt.Errorf("release args = %v", args)
				}
				return jsonReply(`{"released":true}`)
			},
		}}
		stubSession(t, fs)
		var out, errOut bytes.Buffer
		if code := Run([]string{"release", "--force"}, &out, &errOut); code != ExitOK {
			t.Fatalf("force release exit = %d, stderr %q", code, errOut.String())
		}
		if _, ok, _ := loadLeaseToken("aws-sso-auth"); ok {
			t.Error("token file kept after force release")
		}
	})

	t.Run("force without local token explains expiry", func(t *testing.T) {
		fs := &fakeSession{replies: map[string]func(map[string]any) (*toolReply, error){
			"input_lease_status": func(map[string]any) (*toolReply, error) {
				return jsonReply(`{"held":true,"holder":"session-bound","purpose":"","acquired_at":"","expires_in_s":77,"owner_is_caller":false}`)
			},
			"input_lease_release": func(map[string]any) (*toolReply, error) {
				t.Error("release must not be attempted without a local token")
				return notOwnerReply()
			},
		}}
		stubSession(t, fs)
		var out, errOut bytes.Buffer
		if code := Run([]string{"release", "--force"}, &out, &errOut); code != ExitErr {
			t.Fatalf("force without token exit = %d, want 1", code)
		}
		if !strings.Contains(errOut.String(), "该租约无本地 token，无法强制释放，将在 77 秒后过期") {
			t.Errorf("stderr = %q", errOut.String())
		}
	})

	t.Run("force when nothing is held", func(t *testing.T) {
		fs := &fakeSession{replies: map[string]func(map[string]any) (*toolReply, error){
			"input_lease_status": func(map[string]any) (*toolReply, error) {
				return jsonReply(`{"held":false,"holder":"","purpose":"","acquired_at":"","expires_in_s":0,"owner_is_caller":false}`)
			},
		}}
		stubSession(t, fs)
		var out, errOut bytes.Buffer
		if code := Run([]string{"release", "--force"}, &out, &errOut); code != ExitOK {
			t.Fatalf("force nothing-held exit = %d", code)
		}
		if !strings.Contains(out.String(), "no lease is currently held") {
			t.Errorf("stdout = %q", out.String())
		}
	})
}

func TestRunReleaseDegradedExitsZero(t *testing.T) {
	withTempHome(t)
	var errOut bytes.Buffer
	stubDegraded(t, &errOut)
	var out bytes.Buffer
	if code := Run([]string{"release", "--holder", "h"}, &out, &errOut); code != ExitOK {
		t.Fatalf("degraded release exit = %d, want 0", code)
	}
	if !strings.Contains(errOut.String(), degradedWarn) {
		t.Errorf("stderr = %q", errOut.String())
	}
}

func TestRunAuthFailureDoesNotDegrade(t *testing.T) {
	withTempHome(t)
	openSessionFunc = func(lf *leaseFlags, stderr io.Writer) (session, bool, int) {
		fmt.Fprintln(stderr, `lease: Post "/mcp": authorization required`)
		return nil, false, ExitErr
	}
	t.Cleanup(func() { openSessionFunc = openSession })
	var out, errOut bytes.Buffer
	if code := Run([]string{"status"}, &out, &errOut); code != ExitErr {
		t.Fatalf("auth-failure exit = %d, want 1 (never degrade)", code)
	}
	if strings.Contains(errOut.String(), degradedWarn) {
		t.Error("auth failure printed the degradation WARN")
	}
}

// execScenario fakes the command runner and the renewal timer. fire
// delivers one renewal tick; the runner waits on a channel the test
// controls so renewals are guaranteed to happen while the command runs.
type execScenario struct {
	fs        *fakeSession
	fire      chan time.Time
	runnerN   int
	cmdLine   []string
	runnerRan chan struct{}
}

func newExecScenario(t *testing.T) *execScenario {
	t.Helper()
	sc := &execScenario{
		fs:        &fakeSession{},
		fire:      make(chan time.Time, 8),
		runnerRan: make(chan struct{}, 8),
	}
	sc.fs.replies = map[string]func(map[string]any) (*toolReply, error){}
	prevAfter, prevRunner := renewAfter, execRunner
	renewAfter = func(time.Duration) <-chan time.Time { return sc.fire }
	execRunner = func(cmd []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
		sc.runnerN++
		sc.cmdLine = cmd
		sc.runnerRan <- struct{}{}
		return 0, nil
	}
	t.Cleanup(func() { renewAfter, execRunner = prevAfter, prevRunner })
	return sc
}

// runAsync runs Run on its own goroutine (exec blocks until the faked
// command ends) and returns the exit-code channel.
func runAsync(args []string) <-chan int {
	done := make(chan int, 1)
	go func() {
		var out, errOut bytes.Buffer
		done <- Run(args, &out, &errOut)
	}()
	return done
}

// awaitSignal waits for a signal on ch for up to five seconds. The fake
// command runner uses it for every channel the renewal goroutine is
// supposed to feed: an unbounded wait would hang the whole package (until
// the test timeout) when the renewer is broken, instead of failing the
// test crisply.
func awaitSignal(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	case <-time.After(5 * time.Second):
		return false
	}
}

func TestRunExecAcquiresRunsAndRenews(t *testing.T) {
	withTempHome(t)
	sc := newExecScenario(t)
	fs := sc.fs
	renews := make(chan struct{}, 8)
	fs.replies["input_lease_acquire"] = func(args map[string]any) (*toolReply, error) {
		if args["holder"] != "h" || args["purpose"] != "testing" {
			return nil, fmt.Errorf("acquire args = %v", args)
		}
		if _, blocked := args["wait_s"]; blocked {
			return nil, fmt.Errorf("exec must not wait by default, args = %v", args)
		}
		return jsonReply(`{"lease_id":"tok-new","holder":"h","expires_in_s":30}`)
	}
	fs.replies["input_lease_renew"] = func(args map[string]any) (*toolReply, error) {
		if args["lease_id"] != "tok-new" || args["ttl_s"] != float64(600) {
			return nil, fmt.Errorf("renew args = %v", args)
		}
		renews <- struct{}{}
		return jsonReply(`{"expires_in_s":600}`)
	}
	stubSession(t, fs)

	// The command waits until the test has seen two renewals before
	// ending: the runner consumes only allRenewed (closed below), so the
	// renews channel stays the test's alone.
	allRenewed := make(chan struct{})
	prev := execRunner
	execRunner = func(cmd []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
		sc.runnerN++
		sc.cmdLine = cmd
		sc.runnerRan <- struct{}{}
		if !awaitSignal(allRenewed) {
			return 98, nil // the test never saw its renewals
		}
		return 0, nil
	}
	t.Cleanup(func() { execRunner = prev })

	done := runAsync([]string{"exec", "--holder", "h", "--purpose", "testing", "--ttl", "600", "--", "true"})
	select {
	case <-sc.runnerRan:
	case <-time.After(5 * time.Second):
		t.Fatal("command never started")
	}
	for i := 0; i < 2; i++ {
		sc.fire <- time.Time{}
		select {
		case <-renews:
		case <-time.After(5 * time.Second):
			close(allRenewed) // let the abandoned command end
			<-done
			t.Fatalf("renewal %d never happened", i+1)
		}
	}
	close(allRenewed)
	code := <-done
	if code != ExitOK {
		t.Fatalf("exec exit = %d", code)
	}
	if sc.runnerN != 1 {
		t.Fatalf("command ran %d times, want 1", sc.runnerN)
	}
	if len(fs.callsOf("input_lease_release")) != 0 {
		t.Error("exec released the lease; it must not")
	}
	token, ok, _ := loadLeaseToken("h")
	if !ok || token != "tok-new" {
		t.Fatalf("token file = %q, %v", token, ok)
	}
}

func TestRunExecHeldExits75WithoutRunning(t *testing.T) {
	withTempHome(t)
	sc := newExecScenario(t)
	sc.fs.replies["input_lease_acquire"] = func(map[string]any) (*toolReply, error) {
		return heldReply("aws-sso-auth")
	}
	stubSession(t, sc.fs)

	var out, errOut bytes.Buffer
	code := Run([]string{"exec", "--holder", "h", "--", "touch", "marker"}, &out, &errOut)
	if code != ExitLeaseHeld {
		t.Fatalf("held exec exit = %d, want 75", code)
	}
	if sc.runnerN != 0 {
		t.Error("command ran despite LEASE_HELD")
	}
	if _, ok, _ := loadLeaseToken("h"); ok {
		t.Error("token written despite LEASE_HELD")
	}
	if !strings.Contains(errOut.String(), "Error [LEASE_HELD]: holder=aws-sso-auth") {
		t.Errorf("stderr = %q", errOut.String())
	}
}

func TestRunExecStaleTokenFallsBackToAcquire(t *testing.T) {
	withTempHome(t)
	if _, err := saveLeaseToken("h", "old-token"); err != nil {
		t.Fatalf("saveLeaseToken: %v", err)
	}
	sc := newExecScenario(t)
	fs := sc.fs
	fs.replies["input_lease_renew"] = func(args map[string]any) (*toolReply, error) {
		if args["lease_id"] != "old-token" {
			return nil, fmt.Errorf("renew args = %v", args)
		}
		return notOwnerReply()
	}
	fs.replies["input_lease_acquire"] = func(map[string]any) (*toolReply, error) {
		return jsonReply(`{"lease_id":"fresh","holder":"h","expires_in_s":120}`)
	}
	stubSession(t, fs)

	var out, errOut bytes.Buffer
	code := Run([]string{"exec", "--holder", "h", "--", "true"}, &out, &errOut)
	if code != ExitOK {
		t.Fatalf("exec exit = %d, stderr %q", code, errOut.String())
	}
	if len(fs.callsOf("input_lease_acquire")) != 1 {
		t.Error("acquire not attempted after LEASE_NOT_OWNER")
	}
	token, ok, _ := loadLeaseToken("h")
	if !ok || token != "fresh" {
		t.Fatalf("token file = %q, %v; want fresh", token, ok)
	}
}

func TestRunExecRenewalFailureDoesNotKillCommand(t *testing.T) {
	withTempHome(t)
	sc := newExecScenario(t)
	fs := sc.fs
	renewFailed := make(chan struct{}, 8)
	fs.replies["input_lease_acquire"] = func(map[string]any) (*toolReply, error) {
		return jsonReply(`{"lease_id":"tok","holder":"h","expires_in_s":12}`)
	}
	fs.replies["input_lease_renew"] = func(map[string]any) (*toolReply, error) {
		renewFailed <- struct{}{}
		return nil, errors.New("post failed: connection reset")
	}
	stubSession(t, fs)

	// The command waits until one renewal has failed before ending, so the
	// failure provably happens while the command is still running.
	prev := execRunner
	execRunner = func(cmd []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
		sc.runnerN++
		sc.runnerRan <- struct{}{}
		if !awaitSignal(renewFailed) {
			return 98, nil // the failing renewal never happened
		}
		return 3, nil
	}
	t.Cleanup(func() { execRunner = prev })

	done := runAsync([]string{"exec", "--holder", "h", "--", "true"})
	select {
	case <-sc.runnerRan:
	case <-time.After(5 * time.Second):
		t.Fatal("command never started")
	}
	sc.fire <- time.Time{}
	code := <-done
	if code != 3 {
		t.Fatalf("exec exit = %d; a renewal failure must not change the command's code", code)
	}
}

func TestRunExecDegradedStillRunsCommand(t *testing.T) {
	withTempHome(t)
	var errOut bytes.Buffer
	stubDegraded(t, &errOut)
	sc := newExecScenario(t)

	var out bytes.Buffer
	code := Run([]string{"exec", "--holder", "h", "--", "true"}, &out, &errOut)
	if code != ExitOK {
		t.Fatalf("degraded exec exit = %d, want the command's own code 0", code)
	}
	if sc.runnerN != 1 {
		t.Fatalf("command ran %d times in degraded mode, want 1", sc.runnerN)
	}
	if !strings.Contains(errOut.String(), degradedWarn) {
		t.Errorf("stderr = %q", errOut.String())
	}
	if sc.fs.calls != nil {
		t.Error("degraded exec talked to the lease tools")
	}
}

func TestRunExecCommandExitCodePropagates(t *testing.T) {
	withTempHome(t)
	prevRunner := execRunner
	execRunner = func(cmd []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
		return 3, nil
	}
	t.Cleanup(func() { execRunner = prevRunner })
	openSessionFunc = func(lf *leaseFlags, stderr io.Writer) (session, bool, int) {
		return nil, false, ExitOK // degraded: the command's code is the answer
	}
	t.Cleanup(func() { openSessionFunc = openSession })
	var out, errOut bytes.Buffer
	if code := Run([]string{"exec", "--holder", "h", "--", "false"}, &out, &errOut); code != 3 {
		t.Fatalf("exec exit = %d, want 3 (the command's own code)", code)
	}
}

func TestRunUnknownSubcommandExits1(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := Run([]string{"restart"}, &out, &errOut); code != ExitErr {
		t.Fatalf("unknown subcommand exit = %d, want 1", code)
	}
	if !strings.Contains(errOut.String(), "unknown subcommand") {
		t.Errorf("stderr = %q", errOut.String())
	}
}

func TestRunHelpExitsZero(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := Run([]string{"--help"}, &out, &errOut); code != ExitOK {
		t.Fatalf("--help exit = %d", code)
	}
	if !strings.Contains(out.String(), "Usage: hermes-browser lease") {
		t.Errorf("help stdout = %q", out.String())
	}
	out.Reset()
	if code := Run(nil, &out, &errOut); code != ExitOK {
		t.Fatalf("bare lease exit = %d", code)
	}
	if !strings.Contains(out.String(), "Subcommands:") {
		t.Errorf("bare lease stdout = %q", out.String())
	}
}
