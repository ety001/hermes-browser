// exec: run one command under the lease (§3.3). Renew-or-acquire first,
// then keep the lease alive with a renew every third of its remaining TTL
// while the command runs, never release, never kill the command on renewal
// trouble — report after it ends. Degraded (§3.7): the command still runs,
// without a lease, and its exit code is the answer.
package cli

import (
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

// execWithSession is exec's lease-holding path:
//
//  1. --lease-id or a saved token file → renew with it; success means we
//     hold the lease. LEASE_NOT_OWNER (stale token — server restarted,
//     lease re-taken) → delete the token file and fall through to acquire.
//  2. acquire (--wait defaults to 0): success → save token; LEASE_HELD →
//     stderr gets the server's text verbatim, exit 75, the command is NOT
//     run.
//  3. Run the command with inherited stdio, renewing every ttl/3 (never
//     below one second, re-read from each renew's expires_in_s). Renewal
//     failures are collected and reported to stderr after the command ends;
//     they never kill it. The lease is not released.
func execWithSession(lf *leaseFlags, sess session, stdout, stderr io.Writer) int {
	token := ""
	if lf.leaseID != "" {
		token = lf.leaseID
	} else if saved, found, err := loadLeaseToken(lf.holder); err != nil {
		fmt.Fprintf(stderr, "lease: %v\n", err)
		return ExitErr
	} else if found {
		token = saved
	}

	var expiresIn int // remaining lifetime from the successful call
	if token != "" {
		reply, err := sess.callTool("input_lease_renew", renewArgs(lf, token))
		if err != nil {
			fmt.Fprintf(stderr, "lease: %v\n", err)
			return ExitErr
		}
		switch reply.kind {
		case replyJSON:
			var res renewResult
			if err := decodeJSON(reply, &res); err != nil {
				fmt.Fprintf(stderr, "lease: %v\n", err)
				return ExitErr
			}
			expiresIn = res.ExpiresInS
		case replyNotOwner:
			// Token expired/released/server restarted: forget it and
			// take a fresh lease instead.
			_ = removeLeaseToken(lf.holder)
			token = ""
		default:
			fmt.Fprintf(stderr, "lease: %s\n", reply.raw)
			return ExitErr
		}
	}

	if token == "" {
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
		reply, err := sess.callTool("input_lease_acquire", args)
		if err != nil {
			fmt.Fprintf(stderr, "lease: %v\n", err)
			return ExitErr
		}
		switch reply.kind {
		case replyJSON:
			var res acquireResult
			if err := decodeJSON(reply, &res); err != nil {
				fmt.Fprintf(stderr, "lease: %v\n", err)
				return ExitErr
			}
			token = res.LeaseID
			expiresIn = res.ExpiresInS
		case replyHeld:
			fmt.Fprintln(stderr, reply.raw)
			return ExitLeaseHeld
		default:
			fmt.Fprintf(stderr, "lease: %s\n", reply.raw)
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
	var renewMu sync.Mutex
	var renewFailures []string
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
				reply, err := sess.callTool("input_lease_renew", renewArgs(lf, token))
				if err != nil {
					renewMu.Lock()
					renewFailures = append(renewFailures, "renew call failed: "+err.Error())
					renewMu.Unlock()
				} else if reply.kind == replyJSON {
					var res renewResult
					if err := decodeJSON(reply, &res); err == nil {
						expiresIn = res.ExpiresInS // re-arms the next interval
					}
				} else {
					renewMu.Lock()
					renewFailures = append(renewFailures, reply.raw)
					renewMu.Unlock()
				}
				timer = renewAfter(renewInterval(expiresIn))
			}
		}
	}()

	exitCode, runErr := execRunner(lf.cmd, os.Stdin, stdout, stderr)
	close(stop)
	wg.Wait()
	renewMu.Lock()
	failures := renewFailures
	renewMu.Unlock()
	for _, f := range failures {
		fmt.Fprintf(stderr, "lease: WARN renewal failed: %s\n", f)
	}
	if exitCode == 127 && runErr != nil && !isExitError(runErr) {
		fmt.Fprintf(stderr, "lease: %v\n", runErr)
	}
	return exitCode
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
