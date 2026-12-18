// exec: run one command under the lease (§3.3). Renew-or-acquire first,
// then keep the lease alive with a renew every third of its remaining TTL
// while the command runs, never release, never kill the command on renewal
// trouble — report after it ends. Degraded (§3.7): the command still runs,
// without a lease, and its exit code is the answer.
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

// execRunner is what exec uses to start and wait for the command. A var so
// tests can substitute a fake (the default runs the real process with the
// CLI's own stdio).
var execRunner = func(cmd []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	c := exec.Command(cmd[0], cmd[1:]...) // #nosec G204 — the CLI's whole job is running this
	c.Stdin = stdin
	c.Stdout = stdout
	c.Stderr = stderr
	if err := c.Start(); err != nil {
		// Convention: a command that cannot be started is 127.
		return 127, err
	}
	if err := c.Wait(); err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return exitCodeOf(ee), nil
		}
		return 127, err
	}
	return 0, nil
}

// exitCodeOf maps an ExitError to the process exit code, 128+signal when
// the command was terminated by a signal (shell convention).
func exitCodeOf(ee *exec.ExitError) int {
	ws, ok := ee.Sys().(syscall.WaitStatus)
	if ok && ws.Signaled() {
		return 128 + int(ws.Signal())
	}
	return ee.ExitCode()
}

// renewAfter abstracts the renewal sleep so tests fire renewals
// deterministically instead of waiting wall-clock seconds.
var renewAfter = time.After

// renewInterval converts a remaining-lifetime reading into the next
// renewal interval: a third of it, never below one second.
func renewInterval(expiresInS int) time.Duration {
	if expiresInS <= 0 {
		return time.Second
	}
	d := expiresInS / 3
	if d < 1 {
		return time.Second
	}
	return time.Duration(d) * time.Second
}

// runExec implements the exec subcommand.
func runExec(lf *leaseFlags, stdout, stderr io.Writer) int {
	sess, ok, code := openSessionFunc(lf, stderr)
	if !ok {
		if code != ExitOK {
			return code // config/auth problem: hard error, nothing runs
		}
		// Lease system unavailable (§3.7): run the command without one.
		return runCommandOnly(lf.cmd, stdout, stderr)
	}
	// The session lives as long as the command (the renewals use it) and
	// is terminated afterwards — like every other subcommand's, with the
	// Bearer credential on the terminating DELETE.
	defer sess.Close()
	return execWithSession(lf, sess, stdout, stderr)
}

// runCommandOnly starts the command and returns its exit code, reporting a
// start failure (127) on stderr.
func runCommandOnly(cmd []string, stdout, stderr io.Writer) int {
	exitCode, runErr := execRunner(cmd, os.Stdin, stdout, stderr)
	if exitCode == 127 && runErr != nil && !isExitError(runErr) {
		fmt.Fprintf(stderr, "lease: %v\n", runErr)
	}
	return exitCode
}

// leaseStep is the outcome of one lease call on exec's critical path
// (before the command starts). Everything the CLI has to say about it
// has been printed by the time the step is returned.
type leaseStep int

const (
	// stepOK: the lease is held.
	stepOK leaseStep = iota
	// stepStale: LEASE_NOT_OWNER — the token is dead and will never work
	// again; forget it.
	stepStale
	// stepHeld: LEASE_HELD — someone else holds the lease (exit 75).
	stepHeld
	// stepDegraded: the lease system is unavailable (§3.7, WARN printed)
	// — proceed without a lease.
	stepDegraded
	// stepError: a hard error (printed) — exit 1.
	stepError
)

// leaseCandidate is a token exec may renew with: the explicit --lease-id,
// or the holder's saved token file.
type leaseCandidate struct {
	id       string
	fromFile bool
}

// renewLease renews with one candidate token.
func renewLease(lf *leaseFlags, sess session, cand leaseCandidate, stderr io.Writer) (expiresIn int, step leaseStep) {
	reply, err := sess.callTool(context.Background(), "input_lease_renew", renewArgs(lf, cand.id))
	if err != nil {
		if leaseUnavailable(err, "input_lease_renew", stderr) {
			return 0, stepDegraded
		}
		fmt.Fprintf(stderr, "lease: %v\n", err)
		return 0, stepError
	}
	switch reply.kind {
	case replyJSON:
		var res renewResult
		if err := decodeJSON(reply, &res); err != nil {
			fmt.Fprintf(stderr, "lease: %v\n", err)
			return 0, stepError
		}
		return res.ExpiresInS, stepOK
	case replyNotOwner:
		// Expired, released, taken over, or lost with a server
		// restart: this token is dead; try the next candidate or a
		// fresh acquire.
		return 0, stepStale
	default:
		fmt.Fprintf(stderr, "lease: %s\n", reply.raw)
		return 0, stepError
	}
}

// acquireLease takes a fresh lease for the holder. On success it returns
// the decoded result and the tool's raw text (for --json).
func acquireLease(lf *leaseFlags, sess session, stderr io.Writer) (res acquireResult, raw string, step leaseStep) {
	args := map[string]any{"holder": lf.holder}
	if lf.purpose != "" {
		args["purpose"] = lf.purpose
	}
	if lf.ttl > 0 {
		args["ttl_s"] = float64(lf.ttl)
	}
	if lf.wait > 0 {
		args["wait_s"] = float64(lf.wait)
	}
	reply, err := sess.callTool(context.Background(), "input_lease_acquire", args)
	if err != nil {
		if leaseUnavailable(err, "input_lease_acquire", stderr) {
			return acquireResult{}, "", stepDegraded
		}
		fmt.Fprintf(stderr, "lease: %v\n", err)
		return acquireResult{}, "", stepError
	}
	switch reply.kind {
	case replyJSON:
		var res acquireResult
		if err := decodeJSON(reply, &res); err != nil {
			fmt.Fprintf(stderr, "lease: %v\n", err)
			return acquireResult{}, "", stepError
		}
		return res, reply.raw, stepOK
	case replyHeld:
		// The exact server text (holder/purpose/expires_in_s) goes to
		// stderr verbatim; the agent decides what to do with it.
		fmt.Fprintln(stderr, reply.raw)
		return acquireResult{}, "", stepHeld
	default:
		fmt.Fprintf(stderr, "lease: %s\n", reply.raw)
		return acquireResult{}, "", stepError
	}
}

// execWithSession is exec's lease-holding path:
//
//  1. --lease-id, then the holder's saved token file → renew with it;
//     success means we hold the lease. LEASE_NOT_OWNER (stale token —
//     server restarted, lease re-taken) → forget that token (a saved
//     file is deleted; an explicit --lease-id is not the file's business)
//     and try the next candidate, finally acquire.
//  2. acquire (--wait defaults to 0): success → save token; LEASE_HELD →
//     stderr gets the server's text verbatim, exit 75, the command is NOT
//     run.
//  3. Run the command with inherited stdio, renewing every ttl/3 (never
//     below one second, re-read from each renew's expires_in_s). Renewal
//     failures are collected and reported to stderr after the command ends;
//     they never kill it. LEASE_NOT_OWNER from a renewal is terminal —
//     the token is dead for good — and renewals stop. The lease is not
//     released.
//
// Whenever the lease system turns out to be unavailable (§3.7) the
// command runs without a lease and its exit code is the answer.
func execWithSession(lf *leaseFlags, sess session, stdout, stderr io.Writer) int {
	runDegraded := func() int { return runCommandOnly(lf.cmd, stdout, stderr) }

	var candidates []leaseCandidate
	if lf.leaseID != "" {
		candidates = append(candidates, leaseCandidate{id: lf.leaseID})
	}
	saved, found, err := loadLeaseToken(lf.holder)
	if err != nil {
		fmt.Fprintf(stderr, "lease: %v\n", err)
		return ExitErr
	}
	if found && saved != lf.leaseID {
		candidates = append(candidates, leaseCandidate{id: saved, fromFile: true})
	}

	token := ""
	expiresIn := 0
	for _, cand := range candidates {
		remaining, step := renewLease(lf, sess, cand, stderr)
		switch step {
		case stepOK:
			token, expiresIn = cand.id, remaining
		case stepStale:
			if cand.fromFile {
				_ = removeLeaseToken(lf.holder)
			}
		case stepDegraded:
			return runDegraded()
		default: // stepError (renew never answers LEASE_HELD)
			return ExitErr
		}
		if token != "" {
			break
		}
	}

	if token == "" {
		acquired, _, step := acquireLease(lf, sess, stderr)
		switch step {
		case stepOK:
			token, expiresIn = acquired.LeaseID, acquired.ExpiresInS
		case stepDegraded:
			return runDegraded()
		case stepHeld:
			return ExitLeaseHeld
		default:
			return ExitErr
		}
	}

	// The token file must reflect the lease this process now holds, so a
	// later plain `release --holder H` finds it. Rewriting the same ID is
	// a no-op.
	if _, err := saveLeaseToken(lf.holder, token); err != nil {
		fmt.Fprintf(stderr, "lease: %v\n", err)
		return ExitErr
	}

	// Renew in the background while the command runs. Stop when the
	// command ends; failures never kill it, they are reported afterwards.
	stop := make(chan struct{})
	// renewCtx bounds the renewal calls: once the command has ended an
	// in-flight renew is abandoned instead of delaying the exit code.
	renewCtx, cancelRenews := context.WithCancel(context.Background())
	defer cancelRenews()
	var renewMu sync.Mutex
	var renewFailures []renewFailure
	var wg sync.WaitGroup
	wg.Add(1)
	timer := renewAfter(renewInterval(expiresIn))
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			case <-timer:
			}
			reply, err := sess.callTool(renewCtx, "input_lease_renew", renewArgs(lf, token))
			switch {
			case err != nil:
				if renewCtx.Err() != nil {
					return // abandoned on purpose when the command ended
				}
				renewMu.Lock()
				renewFailures = appendRenewFailure(renewFailures, "renew call failed: "+err.Error())
				renewMu.Unlock()
			case reply.kind == replyJSON:
				var res renewResult
				if err := decodeJSON(reply, &res); err != nil {
					renewMu.Lock()
					renewFailures = appendRenewFailure(renewFailures, err.Error())
					renewMu.Unlock()
				} else {
					expiresIn = res.ExpiresInS // re-arms the next interval
				}
			case reply.kind == replyNotOwner:
				// The token is dead for good (a new lease never reuses
				// an old ID): retrying cannot bring it back.
				renewMu.Lock()
				renewFailures = appendRenewFailure(renewFailures, "lease no longer held, renewals stopped: "+reply.raw)
				renewMu.Unlock()
				return
			default:
				renewMu.Lock()
				renewFailures = appendRenewFailure(renewFailures, reply.raw)
				renewMu.Unlock()
			}
			timer = renewAfter(renewInterval(expiresIn))
		}
	}()

	exitCode, runErr := execRunner(lf.cmd, os.Stdin, stdout, stderr)
	close(stop)
	cancelRenews()
	wg.Wait()

	renewMu.Lock()
	failures := renewFailures
	renewMu.Unlock()
	for _, f := range failures {
		if f.count > 1 {
			fmt.Fprintf(stderr, "lease: WARN renewal failed (%d×): %s\n", f.count, f.text)
		} else {
			fmt.Fprintf(stderr, "lease: WARN renewal failed: %s\n", f.text)
		}
	}
	if exitCode == 127 && runErr != nil && !isExitError(runErr) {
		fmt.Fprintf(stderr, "lease: %v\n", runErr)
	}
	return exitCode
}

// renewFailure is one distinct renewal problem and how often it repeated
// consecutively, so a long command reports a persisting failure once
// instead of once per interval.
type renewFailure struct {
	text  string
	count int
}

// appendRenewFailure adds text, bumping the last entry when it is the
// same problem again.
func appendRenewFailure(failures []renewFailure, text string) []renewFailure {
	if n := len(failures); n > 0 && failures[n-1].text == text {
		failures[n-1].count++
		return failures
	}
	return append(failures, renewFailure{text: text, count: 1})
}

// renewArgs builds the renew call arguments: the token authorizes, the
// TTL (if given) re-arms the expiry.
func renewArgs(lf *leaseFlags, token string) map[string]any {
	args := map[string]any{"lease_id": token}
	if lf.ttl > 0 {
		args["ttl_s"] = float64(lf.ttl)
	}
	return args
}

// isExitError reports whether err is an exec.ExitError (i.e. the command
// itself ran and failed) rather than a start failure.
func isExitError(err error) bool {
	var ee *exec.ExitError
	return errors.As(err, &ee)
}
