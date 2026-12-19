package mcp

// P2-4 (docs/PLAN-INPUT-LEASE.md §11.4): the input-lease enforcement hook
// (§3.6). The rejection set is exactly §2.3's foreground-changing tools, at
// exactly four call sites — switch_tab, new_tab (reached only past its
// tab-lock rejection), the UNLOCKED branch of navigate, and close_tab when
// the target tab is the visible one. Every other tool — background channels
// (get_content, click, type, …), read-only tools (screenshot, list_tabs,
// get_cookies), lock_tab / unlock_tab and the four input_lease_* tools —
// never calls the hook. TestFrontendLeaseCallSites guards the call sites
// with go/parser; TestFrontendLeaseRegisteredToolsEnum enumerates every
// registered tool and pins that exactly these four (in their foreground
// form) are gated.
//
// Semantics (§3.6):
//
//	off    → ("", nil) immediately: no lease read, no log line, no extra
//	         wire frame — byte-for-byte the pre-P2-4 behavior on every tool.
//	holder → ("", nil): the caller owns the lease; every mode lets it pass
//	         silently (no log line, no extra round trip either).
//	other  → exactly one [input_lease] line, then
//	         advisory: warn = "Warning [LEASE_HELD]: holder=… purpose=… expires_in_s=…"
//	         strict:   err  = "Error [LEASE_HELD]: holder=… purpose=… expires_in_s=…"
//	none   → exactly one [input_lease] line, then
//	         advisory: warn = "Warning [LEASE_REQUIRED]: the input lease is not held by this session; strict mode would reject <tool>"
//	         strict:   err  = "Error [LEASE_REQUIRED]: acquire the input lease before <tool>"
//
// The strict err carries the COMPLETE tool text: the handler renders it via
// mcplib.NewToolResultText(err.Error()) and never reaches its first sendCmd,
// so a rejected call puts no tool command on the wire. (close_tab's
// visibility query below is the check's own list_tabs, made to decide
// whether the hook applies at all — it is not the tool's execution.)
//
// Log line format — the single data source P2-8's observation period
// attributes; do not change it without updating §11.4's execution record and
// the P2-8 queries:
//
//	[input_lease] mode=<m> tool=<t> session=<s> verdict=<v> holder=<h> purpose=<p> expires_in_s=<n>
//
// mode ∈ {advisory, strict} (off never logs); verdict ∈ {warn, reject,
// reject_required} — warn covers both advisory outcomes (holder= empty
// distinguishes "nobody holds" from "someone else holds"), reject is strict
// against a current holder (LEASE_HELD), reject_required is strict with no
// lease held (LEASE_REQUIRED). session is sessionID(ctx) (empty for
// session-less callers). holder / purpose / expires_in_s describe the
// CURRENT lease — all empty / 0 when nobody holds. Values are rendered raw:
// a holder or purpose containing a space blurs the key=value split, but
// registrations in practice are identifiers (aws-sso-auth, gemini-brainstorm).

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/ety001/hermes-browser/internal/lease"
	"github.com/ety001/hermes-browser/internal/ws"
	mcplib "github.com/mark3labs/mcp-go/mcp"
)

// Enforcement modes (input_lease.mode, §3.4). internal/config validates the
// configured value against exactly these literals.
const (
	leaseModeOff      = "off"
	leaseModeAdvisory = "advisory"
	leaseModeStrict   = "strict"
)

// Verdicts of the [input_lease] log line.
const (
	leaseVerdictWarn           = "warn"            // advisory: executed, warning appended
	leaseVerdictReject         = "reject"          // strict, another holder: LEASE_HELD
	leaseVerdictRejectRequired = "reject_required" // strict, no lease held: LEASE_REQUIRED
)

// checkFrontendLease runs the input-lease gate for one foreground-changing
// tool call (§3.6). warn is non-empty only in advisory mode when the caller
// does not hold the lease — the handler must append it to the END of its
// response via appendLeaseWarning and still execute. err is non-nil only in
// strict mode under the same conditions — the handler must render
// err.Error() as the whole tool text and NOT execute (no cable command).
// mode=off and a holding caller both return ("", nil) without any observable
// behavior.
func (s *Server) checkFrontendLease(ctx context.Context, toolName string) (string, error) {
	mode := s.cfg.InputLease.Mode
	if mode == leaseModeOff {
		// Backward compatibility is byte-for-byte: under off this hook does
		// not read the lease, log, or touch the wire.
		return "", nil
	}

	sess := sessionID(ctx)
	st := s.leases.Status(sess)
	if st.Held && st.OwnerIsCaller {
		return "", nil // the holder passes silently in every mode
	}

	switch mode {
	case leaseModeAdvisory:
		s.logLeaseVerdict(mode, toolName, sess, leaseVerdictWarn, st)
		if st.Held {
			return leaseHeldStatusText("Warning", st.Holder, st.Purpose, st.ExpiresInSecs), nil
		}
		return fmt.Sprintf("Warning [LEASE_REQUIRED]: the input lease is not held by this session; strict mode would reject %s", toolName), nil
	case leaseModeStrict:
		if st.Held {
			s.logLeaseVerdict(mode, toolName, sess, leaseVerdictReject, st)
			return "", errors.New(leaseHeldStatusText("Error", st.Holder, st.Purpose, st.ExpiresInSecs))
		}
		s.logLeaseVerdict(mode, toolName, sess, leaseVerdictRejectRequired, st)
		return "", fmt.Errorf("Error [LEASE_REQUIRED]: acquire the input lease before %s", toolName)
	default:
		// Unreachable while internal/config validates Mode (off / advisory /
		// strict). An unknown value fails open like off instead of breaking
		// the tools.
		return "", nil
	}
}

// leaseHeldStatusText renders the LEASE_HELD holder/purpose/expires_in_s
// triple with the given severity word — the one formatter shared by the
// input_lease tools' §3.3 error (leaseToolResultError, severity "Error"),
// the strict hook's rejection ("Error") and the advisory warning
// ("Warning"), so every surface spells the fields identically.
func leaseHeldStatusText(severity, holder, purpose string, expiresInSecs int) string {
	return fmt.Sprintf("%s [LEASE_HELD]: holder=%s purpose=%s expires_in_s=%d",
		severity, holder, purpose, expiresInSecs)
}

// logLeaseVerdict writes the single [input_lease] verdict line for one
// non-holder foreground call (§3.6). Both advisory and strict log exactly
// one line here; a holding caller and mode=off never reach it. Production
// writes to stderr; tests inject s.leaseLogW to assert the lines.
func (s *Server) logLeaseVerdict(mode, tool, session, verdict string, st lease.Status) {
	w := s.leaseLogW
	if w == nil {
		w = os.Stderr
	}
	fmt.Fprintf(w, "[input_lease] mode=%s tool=%s session=%s verdict=%s holder=%s purpose=%s expires_in_s=%d\n",
		mode, tool, session, verdict, st.Holder, st.Purpose, st.ExpiresInSecs)
}

// appendLeaseWarning rides the advisory warning on the END of an executed
// tool's response: the tool's own text (success or its own error) stays
// byte-for-byte and the warning follows on its own line after a blank one,
// so a client reads "tool result → warning" in that order. warn == "" (off,
// holder, or a passing call) returns res untouched — nothing is mutated on
// any path that must stay byte-identical.
func (s *Server) appendLeaseWarning(res *mcplib.CallToolResult, warn string) *mcplib.CallToolResult {
	if warn == "" || res == nil {
		return res
	}
	for i := len(res.Content) - 1; i >= 0; i-- {
		if tc, ok := res.Content[i].(mcplib.TextContent); ok {
			tc.Text += "\n\n" + warn
			res.Content[i] = tc
			return res
		}
	}
	// No text entry to ride on (the four hooked tools always produce one);
	// append a dedicated entry rather than dropping the warning.
	res.Content = append(res.Content, mcplib.TextContent{Type: mcplib.ContentTypeText, Text: warn})
	return res
}

// closeTabNeedsLeaseCheck reports whether closing tabID must pass the
// input-lease hook: the mode is not off, the caller is not already the
// holder, and the target is (or may be) the visible tab — §2.3 classifies
// close_tab of the visible tab as a foreground change and of a background
// tab as a background channel op.
//
// Visibility comes from the extension's list_tabs active item — one extra
// round trip, paid only here and only when the answer can change the
// verdict: off never queries (no extra wire frame), and a holder passes
// without it, so a holder's close_tab wire stays byte-identical to off.
// Visibility that cannot be determined (extension not connected, list_tabs
// fails or reports an error, no active item) counts as visible: the close
// itself would fail anyway, and whether the hook applies must not depend on
// the extension being up.
func (s *Server) closeTabNeedsLeaseCheck(ctx context.Context, tabID int) bool {
	if s.cfg.InputLease.Mode == leaseModeOff {
		return false
	}
	// A holder passes regardless of visibility; reading the lease before
	// the list_tabs round trip keeps the holder's close_tab free of the
	// extra frame. checkFrontendLease reads the lease again afterwards —
	// between the two reads the lease may change, and the hook's verdict is
	// always based on the later (current) state, which is the correct one
	// for a coordination gate.
	if st := s.leases.Status(sessionID(ctx)); st.Held && st.OwnerIsCaller {
		return false
	}
	active, known := s.visibleTabID(ctx)
	return !known || active == tabID
}

// visibleTabID asks the extension which tab is currently active (the same
// active item getActiveTabID's fallback reads). known is false whenever the
// answer cannot be determined.
func (s *Server) visibleTabID(ctx context.Context) (id int, known bool) {
	resp, err := s.sendCmd(ctx, ws.MethodListTabs, nil, 0)
	if err != nil {
		return 0, false
	}
	if resp.Status == "error" {
		return 0, false
	}
	tabs, ok := resp.Data.([]any)
	if !ok {
		return 0, false
	}
	for _, t := range tabs {
		tab, ok := t.(map[string]any)
		if !ok {
			continue
		}
		if active, ok := tab["active"].(bool); ok && active {
			if id, ok := tab["id"].(float64); ok {
				return int(id), true
			}
		}
	}
	return 0, false
}
