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
// reject_required} — warn covers both advisory outcomes (holder empty
// distinguishes "nobody holds" from "someone else holds"), reject is strict
// against a current holder (LEASE_HELD), reject_required is strict with no
// lease held (LEASE_REQUIRED). session is sessionID(ctx) ("" for
// session-less callers). holder / purpose / expires_in_s describe the
// CURRENT lease — "" / "" / 0 when nobody holds.
//
// Machine parsing (leaseLogLine / leaseLogValue): after the "[input_lease]"
// prefix come exactly seven key=value tokens separated by single spaces, in
// the order above. A value is either
//
//	BARE  — non-empty, printable ASCII only, and no space, `"`, `=` or `\`,
//	        so splitting on spaces and on the FIRST `=` is unambiguous
//	        (aws-sso-auth, mcp-session-<uuid>, 120);
//	or a JSON string literal (encoding/json, strconv.Unquote) — which is how
//	    an empty value (""), anything with spaces / quotes / `=` / newlines /
//	    non-ASCII, and an over-long value is written. holder and purpose are
//	    free text from the client (the CLI's --purpose may contain spaces),
//	    so a bare key=value split on the raw text was not parseable; a value
//	    longer than leaseLogMaxValueRunes is cut to that many runes and
//	    terminated by "…".
//
// One post-processing step on every value (P3-5, escapeLogFormatChars — the
// same post-processing the [session_origin] line applies, so identical
// values render identically on both lines): every control and format rune
// (Unicode Cc/Cf) still RAW inside the string literal — DEL, the C1 range,
// bidi overrides U+202E, zero-width marks, isolates, …; encoding/json has
// already escaped the C0 controls (ESC, NUL, tab, newline) itself — is
// written as a \uXXXX escape. The literal still decodes to the same value,
// so the grammar and every machine reader are untouched, but no invisible
// rune reaches the terminal — holder / purpose are client-controlled text
// and must not be able to visually reorder the line an operator reads in
// journalctl. Ordinary non-ASCII (中文, emoji) stays readable as-is.
//
// Whatever the values contain, a verdict is one physical line (newlines are
// escaped) shorter than 4 KiB and reaches the writer in a single Write, so
// concurrent verdicts never interleave — on a regular file, a pipe
// (PIPE_BUF) or a test buffer alike.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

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

// leaseLogMaxValueRunes caps the holder and purpose fields of a log line.
// Two capped fields escape to well under 4 KiB even when every rune needs a
// \uXXXX escape, which keeps a line within PIPE_BUF — the size up to which
// a write to a pipe is atomic — so one Write per line really is one
// uninterruptible line on every kind of stderr.
const leaseLogMaxValueRunes = 256

// logLeaseVerdict writes the single [input_lease] verdict line for one
// non-holder foreground call (§3.6). Both advisory and strict log exactly
// one line here; a holding caller and mode=off never reach it. Production
// writes to stderr; tests inject s.leaseLogW to assert the lines.
//
// The whole line is handed to the writer in ONE Write, under s.leaseLogMu:
// handler goroutines run concurrently (one per tool call), and a single
// short write is what keeps two verdicts from interleaving — os.Stderr by
// itself only guarantees that per write, and an injected test buffer not at
// all. Nothing here waits on the lease or the extension.
func (s *Server) logLeaseVerdict(mode, tool, session, verdict string, st lease.Status) {
	w := s.leaseLogW
	if w == nil {
		w = os.Stderr
	}
	line := leaseLogLine(mode, tool, session, verdict, st)
	s.leaseLogMu.Lock()
	defer s.leaseLogMu.Unlock()
	_, _ = w.Write([]byte(line))
}

// leaseLogLine renders one [input_lease] verdict line (format at the top of
// this file): the prefix and seven key=value tokens in a fixed order, every
// field always present, terminated by a single newline. Every value takes
// the same two steps as the [session_origin] line's fields: leaseLogValue
// (bare token or JSON string literal) and then escapeLogFormatChars. For
// mode / tool / verdict (fixed enums), session (a server-minted session ID)
// and expires_in_s (strconv.Itoa) the escape step is a no-op, but all seven
// fields walk the one path so the grammar stays single-sourced.
func leaseLogLine(mode, tool, session, verdict string, st lease.Status) string {
	fields := []struct{ key, val string }{
		{"mode", mode},
		{"tool", tool},
		{"session", session},
		{"verdict", verdict},
		{"holder", st.Holder},
		{"purpose", st.Purpose},
		{"expires_in_s", strconv.Itoa(st.ExpiresInSecs)},
	}
	var b strings.Builder
	b.WriteString("[input_lease]")
	for _, f := range fields {
		b.WriteByte(' ')
		b.WriteString(f.key)
		b.WriteByte('=')
		b.WriteString(escapeLogFormatChars(leaseLogValue(f.val)))
	}
	b.WriteByte('\n')
	return b.String()
}

// leaseLogValue renders one field value so the line can be split on spaces
// and on the first `=` without ambiguity: a non-empty run of printable ASCII
// without space, `"`, `=` or `\` is written bare (aws-sso-auth); everything
// else — the empty string, spaces, quotes, newlines, non-ASCII — as a JSON
// string literal, which any JSON / strconv.Unquote reader decodes. A value
// longer than leaseLogMaxValueRunes is cut to that many runes and terminated
// by "…" before rendering. JSON string encoding of a string cannot fail;
// the fallback only keeps the function total.
func leaseLogValue(v string) string {
	if utf8.RuneCountInString(v) > leaseLogMaxValueRunes {
		v = string([]rune(v)[:leaseLogMaxValueRunes]) + "…"
	}
	if leaseLogBare(v) {
		return v
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false) // <, > and & stay readable; the literal is still valid JSON
	if err := enc.Encode(v); err != nil {
		return `""`
	}
	return strings.TrimSuffix(buf.String(), "\n")
}

// escapeLogFormatChars rewrites the control and format runes (Unicode Cc and
// Cf: bidi overrides, zero-width marks, isolates, DEL, the C1 range, …) that
// encoding/json leaves RAW inside a JSON string literal into their \uXXXX
// escapes (a surrogate pair above the BMP); the C0 controls (ESC, NUL, tab,
// newline) are already \uXXXX-escaped by encoding/json and never reach this
// step raw. The decoded value is unchanged — the literal still reads back to
// the same string — but no invisible rune reaches a terminal, so
// client-controlled holder / purpose text cannot visually reorder the line
// an operator reads in journalctl. The [session_origin] line (P2-8a) has run
// its values through this same post-processing from the start; P3-5 put it
// here, next to the leaseLogValue renderer both lines share, and pointed
// leaseLogLine's values at it too, so identical values render
// byte-identically on both log lines. A bare token is printable ASCII and
// never contains such runes; an unquoted rendering is returned as is. The
// step is idempotent — its output holds no Cc/Cf rune, so a second pass is a
// no-op — and astral NON-format runes (emoji) stay raw.
func escapeLogFormatChars(v string) string {
	if len(v) < 2 || v[0] != '"' || !strings.ContainsFunc(v, isLogFormatRune) {
		return v
	}
	var b strings.Builder
	b.Grow(len(v) + 8)
	for _, r := range v {
		switch {
		case r > 0xFFFF && isLogFormatRune(r):
			r -= 0x10000
			fmt.Fprintf(&b, `\u%04x\u%04x`, 0xD800+(r>>10), 0xDC00+(r&0x3FF))
		case isLogFormatRune(r):
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func isLogFormatRune(r rune) bool {
	return unicode.Is(unicode.Cc, r) || unicode.Is(unicode.Cf, r)
}

// leaseLogBare reports whether v may be written without quoting.
func leaseLogBare(v string) bool {
	if v == "" {
		return false
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		if c <= ' ' || c >= 0x7f || c == '"' || c == '=' || c == '\\' {
			return false
		}
	}
	return true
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
// tabID 0 IS the visible tab: the Extension closes the active tab of the
// current window when it gets no tab id (extension/background.js
// handleCloseTab), and the server forwards a tab_id of 0 verbatim
// (getActiveTabID) — an explicit `tab_id: 0` ("close the current tab") or a
// failed active-tab lookup both land here with 0. The verdict is therefore
// known without asking, and no round trip is made.
//
// For any other target, visibility comes from the extension's list_tabs
// active item — one extra round trip, paid only here and only when the
// answer can change the verdict: off never queries (no extra wire frame),
// and a holder passes without it, so a holder's close_tab wire stays
// byte-identical to off. Visibility that cannot be determined (extension not
// connected, list_tabs fails or reports an error, no active item — including
// the hub giving up on a hung extension at its fixed command timeout:
// default_timeout when it is >= 10 s, else 60 s, plus a 10 s network
// buffer — 40 s under the default config) counts as visible: the close itself
// would fail anyway, and whether the hook applies must not depend on the
// extension being up. The hook itself never waits on the lease; this round
// trip is the only place a foreground call can block, and only in advisory /
// strict, for a non-holder, with a non-zero target.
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
	if tabID == 0 {
		return true // "the tab the user is looking at" — visible by definition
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
