// Package cli implements the `hermes-browser lease` subcommand family
// (docs/PLAN-INPUT-LEASE.md §3.3): status, acquire, adopt, exec, release.
//
// main.go dispatches to this package before config.Load() runs, so the
// lease CLI owns its own flag handling entirely (P1-7 split config loading
// into ResolveConfigPath/LoadFrom precisely so a subcommand could do that).
//
// The CLI talks to the server through the same MCP HTTP endpoint the agents
// use (Bearer token from the server config, /mcp path), calling the four
// input_lease_* tools and translating their text results into exit codes:
// 0 success, 75 (EX_TEMPFAIL) when the lease is held by someone else, the
// executed command's own exit code for exec, 1 for everything else
// (including auth failures, which must NOT degrade — §3.7).
package cli

import (
	"flag"
	"fmt"
	"io"
	"regexp"
	"strings"
)

// Exit codes (§3.3 CLI table).
const (
	// ExitOK: success, and the degraded "lease unavailable, proceed
	// without one" path for the non-exec subcommands (§3.7).
	ExitOK = 0
	// ExitErr: usage errors, config errors, auth failures, unexpected
	// tool errors, adopt validation failures, release failures. Never
	// the degradation path: those are configuration problems that must
	// be surfaced (§3.7).
	ExitErr = 1
	// ExitLeaseHeld (EX_TEMPFAIL): the lease is held by someone else and
	// the call was non-blocking, so the agent decides what to do next.
	ExitLeaseHeld = 75
)

// holderPattern is the only spelling allowed for --holder: it becomes a
// file name under ~/.hermes-browser/lease/, so anything outside
// [A-Za-z0-9_-] is rejected before it can reach the filesystem or the wire.
var holderPattern = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// validHolder reports whether s is a usable holder name.
func validHolder(s string) bool { return holderPattern.MatchString(s) }

// SplitLeaseArgs decides whether an argument vector invokes the lease CLI
// and, if so, returns the arguments with the `lease` word removed (the
// lease FlagSet below never sees it). The §3.3 spellings and the P1-7 DoD
// forms must all dispatch:
//
//	hermes-browser lease …
//	hermes-browser -c x.yaml lease …
//	hermes-browser -c=x.yaml lease …
//	hermes-browser --config x.yaml lease …
//	hermes-browser --config=x.yaml lease …
//
// The scanner skips only the global config flags (-c/--config, with an
// attached or a following value); any other argument ends the scan. That
// keeps everything else exactly as it was: `hermes-browser` with no
// arguments, `hermes-browser -c x.yaml`, `hermes-browser --help`, and any
// call whose first non-config token is not `lease` all return ok=false and
// start the server as before. A separated -c value is consumed even when it
// reads "lease" (it names the config file, `-c lease status` is a server
// invocation with a config named lease), and a bare `--` ends the scan —
// `hermes-browser -- lease` stays on the server path, exactly what
// flag.Parse does with it today.
func SplitLeaseArgs(args []string) (rest []string, ok bool) {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--":
			// Everything after -- is positional for the server's flag
			// set too; a `lease` here is not the subcommand.
			return nil, false
		case arg == "-c" || arg == "--config":
			// The value follows as the next token and is consumed
			// whatever it says. A dangling -c/--config is the server
			// path's problem (its flag.Parse reports it), not ours.
			if i+1 >= len(args) {
				return nil, false
			}
			i++
		case strings.HasPrefix(arg, "-c=") || strings.HasPrefix(arg, "--config="):
			// Attached value; only this token is skipped.
		case arg == "lease":
			rest := make([]string, 0, len(args)-1)
			rest = append(rest, args[:i]...)
			rest = append(rest, args[i+1:]...)
			return rest, true
		default:
			// Anything else (the server's own flags, a stray
			// positional, --help) ends the scan.
			return nil, false
		}
	}
	return nil, false
}

// leaseFlags is the parsed view of one CLI invocation. One FlagSet carries
// every flag; the first positional argument is the subcommand and, for
// exec, everything after `--` (or after the flags) is the command to run.
type leaseFlags struct {
	config  string
	holder  string
	purpose string
	ttl     int
	wait    int
	leaseID string
	force   bool
	jsonOut bool

	sub  string   // status|acquire|adopt|exec|release
	cmd  []string // exec: the command after --
	help bool     // --help/-h, or bare `lease` with no subcommand
}

// parseLeaseFlags parses args (already without the `lease` word) in two
// passes: flags before the subcommand token, then the subcommand's own
// flags. Go's flag package stops at the first non-flag argument, so a
// second Parse over the remainder is what makes both
// `lease --json status` and `lease status --json` work. Parsing stops for
// good at `--` (the flag package consumes it), which is how exec keeps
// `sh -c 'echo hi'` — with its own `-c` — out of the lease flags.
func parseLeaseFlags(errOut io.Writer, args []string) (*leaseFlags, error) {
	fs := flag.NewFlagSet("lease", flag.ContinueOnError)
	fs.SetOutput(errOut)
	// Silent: help output is Run's job (one copy on stdout); an unknown
	// flag still gets the flag package's own "flag provided but not
	// defined: -x" line on errOut, which is all the user needs.
	fs.Usage = func() {}

	lf := &leaseFlags{}
	fs.StringVar(&lf.config, "c", "", "path to the server's config.yaml (the same file the server runs with)")
	fs.StringVar(&lf.config, "config", "", "alias for -c")
	fs.StringVar(&lf.holder, "holder", "", "holder name ([A-Za-z0-9_-]+)")
	fs.StringVar(&lf.purpose, "purpose", "", "what the lease is for")
	fs.IntVar(&lf.ttl, "ttl", 0, "lease duration in seconds (0 = server default)")
	fs.IntVar(&lf.wait, "wait", 0, "seconds to wait for a free lease (0 = fail immediately)")
	fs.StringVar(&lf.leaseID, "lease-id", "", "lease_id token (from acquire output or the local token file)")
	fs.BoolVar(&lf.force, "force", false, "release: resolve the current holder via status and use that holder's local token file")
	fs.BoolVar(&lf.jsonOut, "json", false, "print the raw single-line JSON the tool returned")

	// Pass 1: everything before the subcommand token.
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			lf.help = true
			return lf, nil
		}
		return nil, err
	}
	rest := fs.Args()
	if len(rest) == 0 {
		lf.help = true // bare `lease` — show usage
		return lf, nil
	}
	lf.sub = rest[0]

	// Pass 2: the subcommand's flags. `--` ends this pass, so exec's
	// command line (which may contain -c-like tokens) survives intact.
	if err := fs.Parse(rest[1:]); err != nil {
		if err == flag.ErrHelp {
			lf.help = true
			return lf, nil
		}
		return nil, err
	}
	lf.cmd = fs.Args()
	return lf, nil
}

// checkUsage validates the flag combinations every subcommand shares. It
// returns a human-readable error (printed with a "lease: " prefix, exit 1).
func (lf *leaseFlags) checkUsage() error {
	switch lf.sub {
	case "status", "acquire", "adopt", "exec", "release":
	default:
		return fmt.Errorf("unknown subcommand %q (want status, acquire, adopt, exec or release)", lf.sub)
	}
	if lf.holder != "" && !validHolder(lf.holder) {
		return fmt.Errorf("--holder must match [A-Za-z0-9_-]+, got %q", lf.holder)
	}
	if lf.ttl < 0 {
		return fmt.Errorf("--ttl must not be negative")
	}
	if lf.wait < 0 {
		return fmt.Errorf("--wait must not be negative")
	}
	switch lf.sub {
	case "acquire":
		if lf.holder == "" {
			return fmt.Errorf("--holder is required for acquire")
		}
	case "adopt":
		if lf.holder == "" {
			return fmt.Errorf("--holder is required for adopt")
		}
		if lf.leaseID == "" {
			return fmt.Errorf("--lease-id is required for adopt")
		}
	case "exec":
		if lf.holder == "" {
			return fmt.Errorf("--holder is required for exec")
		}
		if len(lf.cmd) == 0 {
			return fmt.Errorf("exec needs a command after --")
		}
	}
	return nil
}

// printUsage writes the top-level lease help (lease --help / bare lease).
func printUsage(w io.Writer) {
	fmt.Fprint(w, `Usage: hermes-browser lease [-c CONFIG] <subcommand> [flags] [-- CMD...]

Serialize foreground input between drivers (docs/PLAN-INPUT-LEASE.md §3.3).
The CLI talks to the server's MCP HTTP endpoint using the token from the
same config file the server runs with, so CLI and server must run as the
same user.

Subcommands:
  status [--json]
      Show who holds the lease.
  acquire --holder H [--purpose P] [--ttl S] [--wait S]
      Take the lease and save its token to ~/.hermes-browser/lease/H.token.
  adopt --holder H --lease-id ID
      Register an MCP-acquired lease locally (mixed flow, §3.2): the token
      is verified with input_lease_status and must be the current lease's,
      held by H. Do not re-verify with renew — that would shorten the lease.
  exec --holder H [--purpose P] [--ttl S] [--wait S] [--lease-id ID] -- CMD…
      Run CMD under the lease: renew with --lease-id, then with H's saved
      token, when possible, otherwise acquire (wait defaults to 0). The
      token that verified is saved as H's token file. While CMD runs the
      lease is renewed every third of its remaining TTL (at least once a
      second); renewal failures are reported after CMD exits and never kill
      it. The lease is NOT released when CMD ends; exit code is CMD's own
      (128+signal when signalled, 127 when CMD cannot be started).
  release [--holder H] [--lease-id ID] [--force]
      Release via the saved token. --force resolves the CURRENT holder via
      status and uses that holder's local token file — it only works when
      this user can read the holder's token (CLI and server same user); a
      session-bound lease with no local token cannot be force-released and
      simply expires (the remaining seconds are printed, exit 1).

Global flags:
  -c, --config PATH   the server's config.yaml (explicit paths must exist)
  --json              print the raw single-line JSON the tool returned
  --help              show this help

Exit codes: 0 success; 75 lease held by someone else (acquire/exec, the
command is not run); the command's own code for exec; 1 for usage, config,
auth or unexpected tool errors, and adopt/release failures.
When the lease system is unavailable (server unreachable, or an old binary
that does not know the input_lease tools — JSON-RPC -32602 "tool … not
found"), a warning is printed to stderr and the operation proceeds without
a lease; auth failures (401/403) and every other error exit 1 instead
(§3.7).
`)
}
