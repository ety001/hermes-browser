// Run implements `hermes-browser lease …` (P1-8). main.go calls it before
// config.Load() and exits with the returned code. Every subcommand follows
// §3.7: exactly two failure shapes degrade (old binary, unreachable
// server), everything else is a hard error. The degradation verdict is
// taken at every place a lease tool is called — opening the session only
// proves the server is reachable, an old binary answers initialize like
// any other and fails later, on the input_lease_* call itself.
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
)

// Run parses args (WITHOUT the `lease` word — SplitLeaseArgs already
// removed it), runs the subcommand and returns the process exit code.
func Run(args []string, stdout, stderr io.Writer) int {
	lf, err := parseLeaseFlags(stderr, args)
	if err != nil {
		fmt.Fprintf(stderr, "lease: %v\n", err)
		return ExitErr
	}
	if lf.help {
		printUsage(stdout)
		return ExitOK
	}
	if err := lf.checkUsage(); err != nil {
		fmt.Fprintf(stderr, "lease: %v\n", err)
		return ExitErr
	}

	switch lf.sub {
	case "status":
		return runStatus(lf, stdout, stderr)
	case "acquire":
		return runAcquire(lf, stdout, stderr)
	case "adopt":
		return runAdopt(lf, stdout, stderr)
	case "exec":
		return runExec(lf, stdout, stderr)
	case "release":
		return runRelease(lf, stdout, stderr)
	}
	// checkUsage already rejected unknown subcommands; unreachable.
	return ExitErr
}

// openSession loads the config and dials the MCP session for one command.
// It reports the degradation verdict for connection errors: ok=false means
// the caller should print the WARN line and proceed without a lease.
func openSession(lf *leaseFlags, stderr io.Writer) (session, bool, int) {
	cfg, err := loadConfig(lf.config)
	if err != nil {
		fmt.Fprintf(stderr, "lease: %v\n", err)
		return nil, false, ExitErr
	}
	sess, err := dialSession(cfg)
	if err != nil {
		if classify(err, "initialize").degraded() {
			reportDegraded(err, "initialize", stderr)
			return nil, false, ExitOK
		}
		fmt.Fprintf(stderr, "lease: %v\n", err)
		return nil, false, ExitErr
	}
	return sess, true, ExitOK
}

// openSessionFunc is the seam unit tests replace with a scripted session.
var openSessionFunc = openSession

// reportDegraded prints the §3.7 WARN line followed by the reason, so an
// operator can tell an old server from an unreachable one.
func reportDegraded(err error, tool string, stderr io.Writer) {
	fmt.Fprintln(stderr, degradedWarn)
	fmt.Fprintf(stderr, "lease: (%s: %v)\n", classify(err, tool).reason(), err)
}

// leaseUnavailable applies the degradation verdict (§3.7) to a failed
// lease-tool call: when classify says the lease system is unavailable —
// the old binary's -32602 "tool '…' not found", or the connection layer
// down — it prints the WARN and reports true, and the caller proceeds
// without a lease. Every other failure (reported by the caller) is a
// hard error.
func leaseUnavailable(err error, tool string, stderr io.Writer) bool {
	if !classify(err, tool).degraded() {
		return false
	}
	reportDegraded(err, tool, stderr)
	return true
}

// runStatus prints input_lease_status: --json echoes the tool's raw
// single-line JSON, the default renders it readably.
func runStatus(lf *leaseFlags, stdout, stderr io.Writer) int {
	sess, ok, code := openSessionFunc(lf, stderr)
	if !ok {
		return code
	}
	defer sess.Close()

	reply, err := sess.callTool(context.Background(), "input_lease_status", nil)
	if err != nil {
		if leaseUnavailable(err, "input_lease_status", stderr) {
			return ExitOK
		}
		fmt.Fprintf(stderr, "lease: %v\n", err)
		return ExitErr
	}
	if reply.kind != replyJSON {
		// status has no failure mode of its own; any error text is
		// unexpected and reported, not swallowed.
		fmt.Fprintf(stderr, "lease: input_lease_status failed: %s\n", reply.raw)
		return ExitErr
	}
	if lf.jsonOut {
		fmt.Fprintln(stdout, reply.raw)
		return ExitOK
	}
	var st statusResult
	if err := decodeJSON(reply, &st); err != nil {
		fmt.Fprintf(stderr, "lease: %v\n", err)
		return ExitErr
	}
	fmt.Fprintf(stdout, "held: %v\nholder: %s\npurpose: %s\nacquired_at: %s\nexpires_in_s: %d\nowner_is_caller: %v\n",
		st.Held, st.Holder, st.Purpose, st.AcquiredAt, st.ExpiresInS, st.OwnerIsCaller)
	return ExitOK
}

// runAcquire takes the lease and saves its token. LEASE_HELD exits 75 with
// the server's text on stderr and leaves no token file.
func runAcquire(lf *leaseFlags, stdout, stderr io.Writer) int {
	sess, ok, code := openSessionFunc(lf, stderr)
	if !ok {
		return code
	}
	defer sess.Close()

	res, raw, step := acquireLease(lf, sess, stderr)
	switch step {
	case stepOK:
	case stepHeld:
		// acquireLease printed the server's text verbatim.
		return ExitLeaseHeld
	case stepDegraded:
		// Nothing was acquired and nothing is written.
		return ExitOK
	default:
		return ExitErr
	}
	path, err := saveLeaseToken(lf.holder, res.LeaseID)
	if err != nil {
		fmt.Fprintf(stderr, "lease: %v\n", err)
		return ExitErr
	}
	if lf.jsonOut {
		fmt.Fprintln(stdout, raw)
		return ExitOK
	}
	fmt.Fprintf(stdout, "lease_id: %s\nholder: %s\nexpires_in_s: %d\ntoken file: %s\n",
		res.LeaseID, res.Holder, res.ExpiresInS, path)
	return ExitOK
}

// runAdopt validates an MCP-acquired lease_id and registers it locally
// (mixed flow §3.2 step 2). The check is read-only: input_lease_status with
// lease_id — never renew, which would move the expiry (§3.3).
func runAdopt(lf *leaseFlags, stdout, stderr io.Writer) int {
	sess, ok, code := openSessionFunc(lf, stderr)
	if !ok {
		return code
	}
	defer sess.Close()

	reply, err := sess.callTool(context.Background(), "input_lease_status",
		map[string]any{"lease_id": lf.leaseID})
	if err != nil {
		if leaseUnavailable(err, "input_lease_status", stderr) {
			return ExitOK // nothing verified, nothing written
		}
		fmt.Fprintf(stderr, "lease: %v\n", err)
		return ExitErr
	}
	if reply.kind != replyJSON {
		fmt.Fprintf(stderr, "lease: adopt failed: %s\n", reply.raw)
		return ExitErr
	}
	var st statusResult
	if err := decodeJSON(reply, &st); err != nil {
		fmt.Fprintf(stderr, "lease: %v\n", err)
		return ExitErr
	}
	switch {
	case !st.Held:
		fmt.Fprintf(stderr, "lease: adopt failed: no lease is currently held\n")
	case !st.OwnerIsCaller:
		// The token is not the current lease (stale, wrong, or the lease
		// was re-taken by someone else since it was handed over).
		fmt.Fprintf(stderr, "lease: adopt failed: lease_id is not the current lease (holder=%s)\n", st.Holder)
	case st.Holder != lf.holder:
		fmt.Fprintf(stderr, "lease: adopt failed: lease holder is %q, want %q\n", st.Holder, lf.holder)
	default:
		path, err := saveLeaseToken(lf.holder, lf.leaseID)
		if err != nil {
			fmt.Fprintf(stderr, "lease: %v\n", err)
			return ExitErr
		}
		if lf.jsonOut {
			fmt.Fprintln(stdout, reply.raw)
			return ExitOK
		}
		fmt.Fprintf(stdout, "adopted: holder=%s expires_in_s=%d\ntoken file: %s\n",
			st.Holder, st.ExpiresInS, path)
		return ExitOK
	}
	return ExitErr
}

// runRelease releases by token. --force first asks status who currently
// holds the lease and then uses THAT holder's local token file: it relies
// on the CLI running as the same user as the server (and the holder), and
// it cannot touch a session-bound lease that never wrote a local token —
// that one simply expires (§3.3).
func runRelease(lf *leaseFlags, stdout, stderr io.Writer) int {
	if lf.force {
		return runReleaseForce(lf, stdout, stderr)
	}
	sess, ok, code := openSessionFunc(lf, stderr)
	if !ok {
		return code
	}
	defer sess.Close()

	// Only after the degradation verdict: with the lease system
	// unavailable there is nothing to release, whatever the local state.
	token, fromFile, holder, err := releaseToken(lf)
	if err != nil {
		// No usable local token is a local problem — unless the lease
		// system itself is unavailable, in which case there is no lease
		// to release and the call succeeds like every other subcommand
		// would. An old binary only reveals that on a lease tool call.
		_, callErr := sess.callTool(context.Background(), "input_lease_status", nil)
		if callErr != nil {
			if leaseUnavailable(callErr, "input_lease_status", stderr) {
				return ExitOK
			}
			fmt.Fprintf(stderr, "lease: %v\n", callErr)
			return ExitErr
		}
		fmt.Fprintf(stderr, "lease: %v\n", err)
		return ExitErr
	}

	reply, err := sess.callTool(context.Background(), "input_lease_release", map[string]any{"lease_id": token})
	if err != nil {
		if leaseUnavailable(err, "input_lease_release", stderr) {
			return ExitOK
		}
		fmt.Fprintf(stderr, "lease: %v\n", err)
		return ExitErr
	}
	switch reply.kind {
	case replyJSON:
		// The token is dead from here on: the lease is gone, the ID can
		// never authorize anything again. Remove the file it came from
		// so the next exec does not renew a corpse.
		if fromFile && holder != "" {
			if err := removeLeaseToken(holder); err != nil {
				fmt.Fprintf(stderr, "lease: %v\n", err)
				return ExitErr
			}
		}
		if lf.jsonOut {
			fmt.Fprintln(stdout, reply.raw)
			return ExitOK
		}
		fmt.Fprintln(stdout, "released")
		return ExitOK
	case replyNotOwner:
		// Not ours (or already gone). Same hygiene: the token is stale;
		// a file that cannot ever work again only delays the next
		// acquire.
		if fromFile && holder != "" {
			_ = removeLeaseToken(holder)
		}
		fmt.Fprintln(stderr, reply.raw)
		return ExitErr
	default:
		fmt.Fprintf(stderr, "lease: %s\n", reply.raw)
		return ExitErr
	}
}

// releaseToken decides which token a plain release uses: --lease-id wins,
// otherwise --holder's local token file.
func releaseToken(lf *leaseFlags) (token string, fromFile bool, holder string, err error) {
	if lf.leaseID != "" {
		return lf.leaseID, false, lf.holder, nil
	}
	if lf.holder == "" {
		return "", false, "", errors.New("release needs --holder or --lease-id")
	}
	token, ok, err := loadLeaseToken(lf.holder)
	if err != nil {
		return "", false, "", err
	}
	if !ok {
		return "", false, "", fmt.Errorf("no saved token for holder %q (pass --lease-id, or acquire first)", lf.holder)
	}
	return token, true, lf.holder, nil
}

// runReleaseForce implements --force: resolve the current holder via
// status, then release with that holder's LOCAL token file. Same-user
// constraint, no server-side override (the orchestrator's decision).
// Three outcomes: nothing held → nothing to do (0); held but no local
// token (or a holder name that cannot have one) → explains when the
// lease expires and exits 1; held with a local token → releases with it.
func runReleaseForce(lf *leaseFlags, stdout, stderr io.Writer) int {
	sess, ok, code := openSessionFunc(lf, stderr)
	if !ok {
		return code
	}
	defer sess.Close()

	statusReply, err := sess.callTool(context.Background(), "input_lease_status", nil)
	if err != nil {
		if leaseUnavailable(err, "input_lease_status", stderr) {
			return ExitOK // no lease system, no lease to force-release
		}
		fmt.Fprintf(stderr, "lease: %v\n", err)
		return ExitErr
	}
	if statusReply.kind != replyJSON {
		fmt.Fprintf(stderr, "lease: release --force failed: %s\n", statusReply.raw)
		return ExitErr
	}
	var st statusResult
	if err := decodeJSON(statusReply, &st); err != nil {
		fmt.Fprintf(stderr, "lease: %v\n", err)
		return ExitErr
	}
	if !st.Held {
		if lf.jsonOut {
			fmt.Fprintln(stdout, statusReply.raw)
			return ExitOK
		}
		fmt.Fprintln(stdout, "no lease is currently held; nothing to release")
		return ExitOK
	}
	// The holder name comes from the server; it may in principle contain
	// characters the token file rules forbid (registered via MCP with any
	// string). Guard before touching the filesystem.
	if !validHolder(st.Holder) {
		fmt.Fprintf(stderr, "lease: 当前持有者 %q 名字不合法，没有本地 token 文件，无法强制释放，将在 %d 秒后过期\n", st.Holder, st.ExpiresInS)
		return ExitErr
	}
	token, found, err := loadLeaseToken(st.Holder)
	if err != nil {
		fmt.Fprintf(stderr, "lease: %v\n", err)
		return ExitErr
	}
	if !found {
		// Session-bound lease (acquired over MCP, never adopted): there
		// is nothing on this machine that can release it.
		fmt.Fprintf(stderr, "lease: 该租约无本地 token，无法强制释放，将在 %d 秒后过期\n", st.ExpiresInS)
		return ExitErr
	}
	reply, err := sess.callTool(context.Background(), "input_lease_release", map[string]any{"lease_id": token})
	if err != nil {
		if leaseUnavailable(err, "input_lease_release", stderr) {
			return ExitOK
		}
		fmt.Fprintf(stderr, "lease: %v\n", err)
		return ExitErr
	}
	switch reply.kind {
	case replyJSON:
		if err := removeLeaseToken(st.Holder); err != nil {
			fmt.Fprintf(stderr, "lease: %v\n", err)
			return ExitErr
		}
		if lf.jsonOut {
			fmt.Fprintln(stdout, reply.raw)
			return ExitOK
		}
		fmt.Fprintf(stdout, "released holder %s via its local token\n", st.Holder)
		return ExitOK
	case replyNotOwner:
		// The file's token is not the current lease (it went stale
		// between the status read and now, or was already dead): it can
		// never authorize anything again, so it goes — same hygiene as a
		// plain release.
		_ = removeLeaseToken(st.Holder)
		fmt.Fprintf(stderr, "lease: %s\n", reply.raw)
		return ExitErr
	default:
		fmt.Fprintf(stderr, "lease: %s\n", reply.raw)
		return ExitErr
	}
}
