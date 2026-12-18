// Degradation classification (docs/PLAN-INPUT-LEASE.md §3.7, invariant I3):
// "lease unavailable" is EXACTLY two things — a JSON-RPC -32602 whose
// message says the tool does not exist (the peer is an old binary), or a
// connection-level failure (dial refused, unreachable host). Everything
// else — 401/403 auth failures, timeouts mid-call, protocol garbage,
// unexpected -32602 — is a configuration or server problem that must be
// surfaced with exit 1, never papered over.
package cli

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"

	"github.com/mark3labs/mcp-go/client/transport"
	mcplib "github.com/mark3labs/mcp-go/mcp"
)

// failureClass is what classify decided about one error.
type failureClass int

const (
	// classOther: not a degradation — report and exit 1.
	classOther failureClass = iota
	// classOldBinary: -32602 "tool '<name>' not found" — the peer predates
	// the input_lease tools.
	classOldBinary
	// classUnreachable: the connection layer failed before the server
	// could answer (dial error, refused, no route, unknown host).
	classUnreachable
	// classAuth: the server rejected the Bearer token (401/403). Named
	// separately for tests and error text; it never degrades either.
	classAuth
)

// degraded reports whether the class means "proceed without a lease".
func (c failureClass) degraded() bool {
	return c == classOldBinary || c == classUnreachable
}

// reason names the class for the line the CLI prints under the WARN
// (§3.7): an operator must be able to tell an old server from an
// unreachable one without re-running anything.
func (c failureClass) reason() string {
	switch c {
	case classOldBinary:
		return "the server predates the input_lease tools"
	case classUnreachable:
		return "server unreachable"
	case classAuth:
		return "authentication rejected"
	}
	return "unexpected error"
}

// degradedWarn is the exact stderr line §3.7 requires on the degraded path.
const degradedWarn = "WARN: input lease unavailable, proceeding without lease"

// classify maps a client-side error to a failureClass. tool is the tool the
// CLI was calling; only the "tool '<name>' not found" spelling of -32602
// (what an old binary answers every input_lease call with — mcp-go server
// text: `tool '<name>' not found: tool not found`, client-side wrapped as
// "invalid params: …") counts as old-binary; a -32602 about bad arguments
// is this CLI's own bug and stays a hard error.
//
// The client wraps every transport error in *transport.Error, and dial
// failures additionally in *url.Error/*net.OpError; the checks below walk
// that chain instead of matching one layer.
func classify(err error, tool string) failureClass {
	if err == nil {
		return classOther
	}

	// Auth: 401 arrives as transport.AuthorizationRequiredError (the
	// transport turns any HTTP 401 into it before parsing a body); 403
	// (or a proxy rewriting 401) can surface as the transport's generic
	// "request failed with status NNN" error.
	var authErr *transport.AuthorizationRequiredError
	if errors.As(err, &authErr) {
		return classAuth
	}
	text := err.Error()
	if strings.Contains(text, "status 401") || strings.Contains(text, "status 403") {
		return classAuth
	}

	// Old binary: the JSON-RPC INVALID_PARAMS sentinel with the
	// tool-not-found message.
	if errors.Is(err, mcplib.ErrInvalidParams) &&
		strings.Contains(text, fmt.Sprintf("tool '%s' not found", tool)) {
		return classOldBinary
	}

	// Connection layer: a dial-level error anywhere in the chain.
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Op == "dial" {
		return classUnreachable
	}
	for _, marker := range []string{
		"connection refused",
		"no such host",
		"network is unreachable",
		"network is down",
		"dial tcp",
	} {
		if strings.Contains(text, marker) {
			return classUnreachable
		}
	}
	return classOther
}

// unwrapClientError peels the client's *transport.Error/*url.Error layers —
// exposed for tests that want the raw cause.
func unwrapClientError(err error) error {
	var te *transport.Error
	if errors.As(err, &te) {
		err = te.Err
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	return err
}
