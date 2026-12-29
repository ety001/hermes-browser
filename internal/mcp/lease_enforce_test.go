package mcp

// P2-4 (docs/PLAN-INPUT-LEASE.md §11.4): tests for the input-lease
// enforcement hook (lease_enforce.go).
//
// What each test proves:
//
//   - TestFrontendLeaseMatrix — the full 3 modes × 4 tools × 3 identities
//     matrix. off is byte-for-byte the pre-P2-4 behavior (texts and wire
//     frames spelled out absolutely); the holder is identical to off in
//     advisory and strict (no warning, no log, no extra frame); advisory
//     executes and appends the warning to the END of the tool's own text;
//     strict rejects with the §3.3 error texts and zero tool frames.
//   - TestFrontendLeaseRejectionSetBoundaries — the §2.3 edge cases: a
//     locked navigate and a background-tab close_tab skip the hook even in
//     strict, a visible-tab close_tab does not, an undeterminable
//     visibility counts as visible, and the TAB_LOCKED rejection happens
//     before the hook.
//   - TestFrontendLeaseRegisteredToolsEnum — every registered tool called
//     under strict + nobody-holds / other-holds: exactly the four
//     foreground forms are hook-rejected; the 19 others execute with their
//     own semantics and never emit an [input_lease] line.
//   - TestFrontendLeaseNonHookToolsMatchOff — those 19 tools under advisory
//     and strict, with nobody holding and with someone else holding: texts
//     and wire frames byte-identical to off, zero [input_lease] lines.
//   - TestFrontendLeaseLogLines — one [input_lease] line per verdict, none
//     for off / holder / pre-hook rejections, with the prescribed fields.
//   - TestFrontendLeaseLogLineFormat, TestFrontendLeaseLogCarriesFreeText,
//     TestFrontendLeaseLogEscapesBidiAndControlRunes,
//     TestFrontendLeaseLogIsOneWritePerLine,
//     TestFrontendLeaseLogConcurrentVerdictsDoNotInterleave — the log line
//     is machine-parseable (bare or JSON-string values, fixed field order,
//     explicit "" and 0, 256-rune cap), shows the Cc/Cf control and format
//     runes a hostile holder/purpose carries only as \uXXXX escapes (P3-5,
//     the [session_origin] post-processing now shared by both lines),
//     reaches the writer as ONE Write per line, and concurrent verdicts
//     never interleave.
//   - TestEscapeLogFormatChars — the shared post-processing on its own:
//     unquoted renderings untouched, every Cc/Cf rune of the Unicode tables
//     escaped (sweep), astral non-format runes raw, idempotent (audit).
//   - TestFrontendLeaseCallSites — the go/parser guard: checkFrontendLease
//     is defined once and referenced — as a direct call with the handler's
//     own ctx and its own tool name, never as a method value — from exactly
//     the four handlers, with handleNavigate's call after the locked branch
//     and close_tab's call behind the visibility/mode gate.
//   - TestFrontendLeaseCloseTabZeroIsTheVisibleTab — `tab_id: 0` closes the
//     ACTIVE tab in the Extension, so it is a foreground change and passes
//     the hook for a non-holder, without a visibility round trip.
//   - TestFrontendLeaseCliHeldLeaseGatesMcpSessions — the CLI topology: a
//     lease held under a lease_id token with no session gates every MCP
//     session (LEASE_HELD) in advisory and strict.
//   - TestFrontendLeaseExpiryTurnsTheHolderIntoNobody — a lease that
//     expires between two calls turns the former holder into LEASE_REQUIRED.
//   - TestFrontendLeaseOffReadsNoLeaseState — under off no foreground tool
//     consults the lease (observed through the lease clock, which every
//     lease entry point reads).
//   - TestFrontendLeaseStrictConcurrentSessionsNoRace — a rejected session
//     and a background session hammer the server concurrently under -race.
//
// Real HTTP-transport end-to-end coverage is P2-5; these tests drive the
// handlers directly through the registered handlers (the same functions the
// MCP server dispatches to) with leaseSessionCtx session identities, and
// watch the wire through a stub extension.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	wslib "github.com/coder/websocket"

	"github.com/ety001/hermes-browser/internal/config"
	"github.com/ety001/hermes-browser/internal/lease"
	"github.com/ety001/hermes-browser/internal/ws"
	mcplib "github.com/mark3labs/mcp-go/mcp"
)

// ---------------------------------------------------------------------------
// Fixtures
// ---------------------------------------------------------------------------

// enforceExtension stands in for the Chrome Extension: list_tabs answers
// with a fixed two-tab list (55 = visible/active, 77 = background) —
// overridable via listTabsResp to simulate an erroring extension —,
// get_content answers with a fixed string, everything else the echo map
// like echoExtension, and new_tab mints tab ids like tabbedExtension (an
// unlocked navigate needs a tab_id to record). frames records every request
// in arrival order; the stub records a request BEFORE answering it, so once
// a handler has returned, every frame that call produced is already queued.
type enforceExtension struct {
	srv          *httptest.Server
	frames       chan ws.Request
	nextID       float64
	listTabsResp *ws.Response
}

func startEnforceExtension(t *testing.T) *enforceExtension {
	t.Helper()
	readCtx, cancelRead := context.WithCancel(context.Background())
	ee := &enforceExtension{frames: make(chan ws.Request, 1024), nextID: 1000}
	ee.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := wslib.Accept(w, r, &wslib.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer conn.Close(wslib.StatusNormalClosure, "")
		for {
			_, data, err := conn.Read(readCtx)
			if err != nil {
				return
			}
			var req ws.Request
			if err := json.Unmarshal(data, &req); err != nil {
				continue
			}
			select {
			case ee.frames <- req:
			default:
			}
			answer := ws.Response{ID: req.ID, Status: "success"}
			switch req.Method {
			case "list_tabs":
				if ee.listTabsResp != nil {
					answer = *ee.listTabsResp
					answer.ID = req.ID
				} else {
					answer.Data = []any{
						map[string]any{"id": float64(55), "active": true, "title": "Visible", "url": "https://visible.example/"},
						map[string]any{"id": float64(77), "active": false, "title": "Background", "url": "https://background.example/"},
					}
				}
			case "get_content":
				answer.Data = "enforce-stub-content"
			case "new_tab":
				ee.nextID++
				answer.Data = map[string]any{
					"tab_id": ee.nextID,
					"url":    newTabURL(req.Params),
					"title":  fmt.Sprintf("title of %v", newTabURL(req.Params)),
				}
			default:
				answer.Data = map[string]any{
					"echo_method": req.Method,
					"echo_tab_id": float64(req.TabID),
					"echo_params": req.Params,
				}
			}
			out, _ := json.Marshal(answer)
			writeCtx, cancelWrite := context.WithTimeout(readCtx, 5*time.Second)
			_ = conn.Write(writeCtx, wslib.MessageText, out)
			cancelWrite()
		}
	}))
	// Same cleanup ordering as the other stubs: the client side goes first,
	// then the read loop is canceled, then the server may shut down.
	t.Cleanup(ee.srv.Close)
	t.Cleanup(cancelRead)
	return ee
}

func (ee *enforceExtension) connect(t *testing.T, s *Server) {
	t.Helper()
	conn, _, err := wslib.Dial(context.Background(), "ws"+ee.srv.URL[len("http"):], nil)
	if err != nil {
		t.Fatalf("dial the enforce extension: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(wslib.StatusNormalClosure, "") })
	ws.NewClient(context.Background(), conn, s.hub)

	deadline := time.Now().Add(5 * time.Second)
	for !s.IsExtensionConnected() {
		if time.Now().After(deadline) {
			t.Fatal("the hub never registered the enforce extension")
		}
		time.Sleep(5 * time.Millisecond)
	}
	ee.awaitConnectUnlock(t)
}

// The P2-3 connection hook (server.go NewServer: one best-effort unlock_tab
// per extension connect) landed on master after this branch forked, so the
// stub has to work with and without it. The first connect of the test binary
// probes for the frame; once seen, every connect waits for it, so no
// assertion after connect ever sees the hook's traffic. Without the hook the
// probe costs one short wait per test binary.
var (
	leaseConnectHookOnce sync.Once
	leaseConnectHook     bool
)

// awaitConnectUnlock consumes the connection hook's single unlock_tab when
// this build has the hook. Call it right after connect, before any tool call.
func (ee *enforceExtension) awaitConnectUnlock(t *testing.T) {
	t.Helper()
	probing := false
	leaseConnectHookOnce.Do(func() {
		probing = true
		leaseConnectHook = ee.unlockArrives(time.Second)
	})
	// The probe already consumed this connection's own hook frame.
	if probing || !leaseConnectHook {
		return
	}
	if !ee.unlockArrives(5 * time.Second) {
		t.Fatal("the connection hook's unlock_tab never reached the enforce extension")
	}
}

// unlockArrives consumes recorded requests until an unlock_tab shows up or
// the wait elapses. Only connect-time traffic is on the channel at that
// point; anything else is put back for the caller.
func (ee *enforceExtension) unlockArrives(wait time.Duration) bool {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		select {
		case req := <-ee.frames:
			if req.Method == ws.MethodUnlockTab {
				return true
			}
			ee.frames <- req
		case <-timer.C:
			return false
		}
	}
}

func (ee *enforceExtension) drain() {
	for {
		select {
		case <-ee.frames:
		default:
			return
		}
	}
}

func (ee *enforceExtension) collect() []ws.Request {
	var out []ws.Request
	for {
		select {
		case r := <-ee.frames:
			out = append(out, r)
		default:
			return out
		}
	}
}

// leaseLogBuffer collects the hook's [input_lease] lines. The hook writes
// from handler goroutines (one per tool call), so the buffer is
// mutex-guarded: plain bytes.Buffer would be a data race under -race.
type leaseLogBuffer struct {
	mu   sync.Mutex
	data bytes.Buffer
}

func (b *leaseLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.data.Write(p)
}

func (b *leaseLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.data.String()
}

func (b *leaseLogBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.data.Reset()
}

func (b *leaseLogBuffer) lines() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.Count(b.data.String(), "\n")
}

// leaseEnforceServer is newTestServer with the given input_lease.mode and
// the hook's log sink captured. The lease clock is frozen at leaseClockStart
// so every expires_in_s a rejection or warning reports is deterministic
// (120 with the default TTL).
func leaseEnforceServer(t *testing.T, mode string) (*Server, *leaseLogBuffer) {
	t.Helper()
	cfg := config.DefaultConfig()
	cfg.Browser.DefaultTimeout = 30000
	cfg.InputLease.Mode = mode
	hub := ws.NewHub(cfg)
	s := NewServer(cfg, hub)
	clock := &fakeLeaseClock{t: leaseClockStart}
	freezeLeaseClock(s, clock.now)
	buf := &leaseLogBuffer{}
	s.leaseLogW = buf
	return s, buf
}

// callRegisteredTool invokes a tool the way the MCP server dispatches: via
// the registered handler (the same function AddTool stored), so the
// enumeration really covers what tools/list advertises.
func callRegisteredTool(s *Server, ctx context.Context, name string, args map[string]any) (*mcplib.CallToolResult, error) {
	tool, ok := s.MCPServer().ListTools()[name]
	if !ok {
		return nil, fmt.Errorf("tool %q not registered", name)
	}
	req := mcplib.CallToolRequest{Params: mcplib.CallToolParams{Name: name, Arguments: args}}
	return tool.Handler(ctx, req)
}

// textOf joins a result's TextContent entries into the string a client
// reads. Tolerant of non-text entries (screenshot's image), unlike toolText.
func textOf(res *mcplib.CallToolResult) string {
	var parts []string
	for _, c := range res.Content {
		if tc, ok := c.(mcplib.TextContent); ok {
			parts = append(parts, tc.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// ---------------------------------------------------------------------------
// [input_lease] log line parsing
// ---------------------------------------------------------------------------

// leaseLogKeys is the documented field order of the [input_lease] line.
var leaseLogKeys = []string{"mode", "tool", "session", "verdict", "holder", "purpose", "expires_in_s"}

// parseLeaseLogLine parses one [input_lease] line with an implementation of
// the documented grammar (top of lease_enforce.go) written independently of
// leaseLogValue, so a renderer that drifts from the grammar cannot pass by
// agreeing with its own parser: the prefix, then exactly the seven fields in
// order, each `key=value`, where a value is BARE — non-empty, printable
// ASCII without space, `"`, `=` or `\` — or a JSON string literal. Anything
// else does not parse.
func parseLeaseLogLine(line string) (map[string]string, error) {
	const prefix = "[input_lease] "
	if !strings.HasPrefix(line, prefix) {
		return nil, fmt.Errorf("missing %q prefix", prefix)
	}
	if strings.ContainsAny(line, "\r\n") {
		return nil, fmt.Errorf("embedded line break")
	}
	body, out := line[len(prefix):], map[string]string{}
	for _, key := range leaseLogKeys {
		tok, rest, ok := cutLeaseLogToken(body)
		if !ok {
			return nil, fmt.Errorf("field %s: line ends early or has a malformed token", key)
		}
		k, v, ok := strings.Cut(tok, "=")
		if !ok || k != key {
			return nil, fmt.Errorf("expected field %s, got token %q", key, tok)
		}
		decoded, err := decodeLeaseLogValue(v)
		if err != nil {
			return nil, fmt.Errorf("field %s: %w", key, err)
		}
		out[key] = decoded
		body = rest
	}
	if body != "" {
		return nil, fmt.Errorf("trailing text %q after %s", body, leaseLogKeys[len(leaseLogKeys)-1])
	}
	return out, nil
}

// cutLeaseLogToken splits body into its first `key=value` token and the rest
// (without the separating space). The key runs to the first `=`; a value
// that starts with a quote runs to the closing quote of the JSON string
// literal, escapes honoured; a bare value runs to the next space. A line
// that ends on a space is malformed, like any other stray text.
func cutLeaseLogToken(body string) (tok, rest string, ok bool) {
	if body == "" {
		return "", "", false
	}
	i := 0
	for i < len(body) && body[i] != '=' && body[i] != ' ' {
		i++
	}
	if i >= len(body) || body[i] != '=' {
		return "", "", false // no key= at the start of the token
	}
	i++ // the '='
	if i < len(body) && body[i] == '"' {
		for i++; i < len(body) && body[i] != '"'; i++ {
			if body[i] == '\\' {
				i++
			}
		}
		if i >= len(body) {
			return "", "", false // unterminated literal
		}
		i++ // the closing quote
	} else {
		for i < len(body) && body[i] != ' ' {
			i++
		}
	}
	tok, rest = body[:i], body[i:]
	if rest == "" {
		return tok, "", true
	}
	if rest[0] != ' ' {
		return "", "", false // text glued to a quoted literal
	}
	if len(rest) == 1 {
		return "", "", false // the line ends on a space
	}
	return tok, rest[1:], true
}

// decodeLeaseLogValue decodes one value: a JSON string literal, or a bare
// token that satisfies the bare rule.
func decodeLeaseLogValue(v string) (string, error) {
	if strings.HasPrefix(v, `"`) {
		var s string
		if err := json.Unmarshal([]byte(v), &s); err != nil {
			return "", fmt.Errorf("not a JSON string literal: %q", v)
		}
		return s, nil
	}
	if v == "" {
		return "", fmt.Errorf("an empty value must be written as \"\"")
	}
	for i := 0; i < len(v); i++ {
		if c := v[i]; c <= ' ' || c >= 0x7f || c == '"' || c == '=' || c == '\\' {
			return "", fmt.Errorf("bare value contains %q: %q", c, v)
		}
	}
	return v, nil
}

func parseLeaseLog(t *testing.T, raw string) []map[string]string {
	t.Helper()
	var out []map[string]string
	if raw == "" {
		return out
	}
	if !strings.HasSuffix(raw, "\n") {
		// A verdict split across physical lines (a raw newline inside a
		// value) surfaces here: the log does not end on a line boundary.
		t.Fatalf("[input_lease] log does not end with a newline: %q", raw)
	}
	for i, line := range strings.Split(strings.TrimSuffix(raw, "\n"), "\n") {
		m, err := parseLeaseLogLine(line)
		if err != nil {
			t.Fatalf("[input_lease] log line %d does not match the documented format: %v (%q)", i+1, err, line)
		}
		out = append(out, m)
	}
	return out
}

func expectLogLine(t *testing.T, what string, got []map[string]string, want map[string]string) {
	t.Helper()
	if len(got) != 1 {
		t.Fatalf("%s: %d [input_lease] lines (%v), want exactly one", what, len(got), got)
	}
	line := got[0]
	for k, v := range want {
		if line[k] != v {
			t.Errorf("%s: log field %s = %q, want %q (full line: %v)", what, k, line[k], v, line)
		}
	}
}

// ---------------------------------------------------------------------------
// The matrix: 3 modes × 4 tools × 3 identities
// ---------------------------------------------------------------------------

var hookedForegroundTools = map[string]bool{
	"navigate": true, "switch_tab": true, "new_tab": true, "close_tab": true,
}

var foregroundTools = []string{"switch_tab", "navigate", "new_tab", "close_tab"}

// offTexts / offFrames spell out the pre-P2-4 behavior of the four tools
// against enforceExtension (frozen clock; minted ids 1001/1002 in call
// order), so the off rows of the matrix are pinned absolutely instead of
// only relative to a computed baseline.
var (
	offTexts = map[string]string{
		"switch_tab": "Switched to tab 77\nData: map[echo_method:switch_tab echo_params:map[] echo_tab_id:77]",
		"navigate":   "Navigated to https://matrix.example/ (new tab 1001)\nTitle: title of https://matrix.example/",
		"new_tab":    "New tab: map[tab_id:1002 title:title of https://matrix-new.example/ url:https://matrix-new.example/]",
		"close_tab":  "Closed tab 55",
	}
	offFrames = map[string]string{
		"switch_tab": "switch_tab tab=77",
		"navigate":   "new_tab tab=0",
		"new_tab":    "new_tab tab=0",
		"close_tab":  "close_tab tab=55",
	}
)

// The warning texts of advisory mode (§3.6), spelled in full.
const (
	leaseWarnHeld   = "Warning [LEASE_HELD]: holder=aws-sso purpose=auth expires_in_s=120"
	leaseWarnFormat = "Warning [LEASE_REQUIRED]: the input lease is not held by this session; strict mode would reject %s"
)

// The strict rejection texts of the two non-holder verdicts.
const (
	leaseRejectHeldFormat   = "Error [LEASE_HELD]: holder=aws-sso purpose=auth expires_in_s=120"
	leaseRejectReqdTemplate = "Error [LEASE_REQUIRED]: acquire the input lease before %s"
)

// leaseScenario is one mode × identity run of the four foreground tools.
type leaseScenario struct {
	text   map[string]string // full tool text per tool
	frames map[string]string // wire summary per tool
	logs   []map[string]string
}

// runForegroundScenario builds a server of the given mode, sets up the
// identity (holder = sess-A acquires and CALLS; other = sess-A acquires,
// sess-B calls; none = nobody acquires, sess-B calls) and runs the four
// tools in fixed order, collecting text, wire frames and log lines.
func runForegroundScenario(t *testing.T, mode, identity string) *leaseScenario {
	t.Helper()
	s, logBuf := leaseEnforceServer(t, mode)
	ext := startEnforceExtension(t)
	ext.connect(t, s)

	caller := leaseSessionCtx(s, "sess-B")
	if identity != "none" {
		holder := leaseSessionCtx(s, "sess-A")
		leaseCall(t, s, holder, "input_lease_acquire",
			map[string]any{"holder": "aws-sso", "purpose": "auth"})
		if identity == "holder" {
			caller = leaseSessionCtx(s, "sess-A") // the acquirer's own session
		}
	}

	calls := []struct {
		tool string
		args map[string]any
	}{
		{"switch_tab", map[string]any{"tab_id": float64(77)}},
		{"navigate", map[string]any{"url": "https://matrix.example/"}},
		{"new_tab", map[string]any{"url": "https://matrix-new.example/"}},
		{"close_tab", map[string]any{"tab_id": float64(55)}},
	}

	sc := &leaseScenario{text: map[string]string{}, frames: map[string]string{}}
	for _, c := range calls {
		ext.drain()
		logBuf.Reset()
		res, err := callRegisteredTool(s, caller, c.tool, c.args)
		if err != nil {
			t.Fatalf("%s: handler returned a Go error: %v", c.tool, err)
		}
		sc.text[c.tool] = textOf(res)
		sc.frames[c.tool] = wireSummary(ext.collect())
		sc.logs = append(sc.logs, parseLeaseLog(t, logBuf.String())...)
	}
	return sc
}

func TestFrontendLeaseMatrix(t *testing.T) {
	for _, mode := range []string{"off", "advisory", "strict"} {
		for _, identity := range []string{"holder", "other", "none"} {
			t.Run(mode+"/"+identity, func(t *testing.T) {
				sc := runForegroundScenario(t, mode, identity)

				if mode == "off" {
					// off: the pre-P2-4 behavior for every identity, zero logs.
					for _, tool := range foregroundTools {
						expectText(t, tool+" text", sc.text[tool], offTexts[tool])
						if got, want := sc.frames[tool], offFrames[tool]; got != want {
							t.Errorf("%s wire = %q, want %q", tool, got, want)
						}
					}
					if len(sc.logs) != 0 {
						t.Errorf("off logged %v, want no [input_lease] lines", sc.logs)
					}
					return
				}

				if identity == "holder" {
					// The holder passes silently: byte-identical to off in
					// both advisory and strict, no warning, no log, no extra
					// frame.
					for _, tool := range foregroundTools {
						expectText(t, tool+" text", sc.text[tool], offTexts[tool])
						if got, want := sc.frames[tool], offFrames[tool]; got != want {
							t.Errorf("%s wire = %q, want %q (holder must not pay any extra frame)", tool, got, want)
						}
					}
					if len(sc.logs) != 0 {
						t.Errorf("holder logged %v, want no [input_lease] lines", sc.logs)
					}
					return
				}

				// Non-holder expectations per mode. Advisory close_tab keeps
				// the visibility list_tabs the gate itself makes (mode !=
				// off) before executing; the strict non-holder sends no
				// tool command at all.
				nonHolderFrames := func(tool string) string {
					switch {
					case mode == "advisory" && tool == "close_tab":
						return "list_tabs tab=0 " + offFrames[tool]
					case mode == "advisory":
						return offFrames[tool]
					case tool == "close_tab":
						return "list_tabs tab=0"
					default:
						return ""
					}
				}
				for _, tool := range foregroundTools {
					switch {
					case mode == "advisory" && identity == "other":
						expectText(t, tool+" text", sc.text[tool], offTexts[tool]+"\n\n"+leaseWarnHeld)
						if got, want := sc.frames[tool], nonHolderFrames(tool); got != want {
							t.Errorf("%s wire = %q, want %q (advisory must execute)", tool, got, want)
						}
					case mode == "advisory" && identity == "none":
						want := fmt.Sprintf(leaseWarnFormat, tool)
						expectText(t, tool+" text", sc.text[tool], offTexts[tool]+"\n\n"+want)
						if got, want := sc.frames[tool], nonHolderFrames(tool); got != want {
							t.Errorf("%s wire = %q, want %q (advisory must execute)", tool, got, want)
						}
					case mode == "strict" && identity == "other":
						expectText(t, tool+" rejection", sc.text[tool], leaseRejectHeldFormat)
					case mode == "strict" && identity == "none":
						expectText(t, tool+" rejection", sc.text[tool], fmt.Sprintf(leaseRejectReqdTemplate, tool))
					}
				}

				// Wire: a strict non-holder call sends no tool command; only
				// close_tab keeps the visibility list_tabs the check itself
				// needs to decide whether the hook applies.
				if mode == "strict" {
					for _, tool := range foregroundTools {
						want := ""
						if tool == "close_tab" {
							want = "list_tabs tab=0"
						}
						if got := sc.frames[tool]; got != want {
							t.Errorf("strict %s/%s wire = %q, want %q (rejected calls must not execute)", identity, tool, got, want)
						}
					}
				}

				// Exactly one complete log line per call, in call order.
				holderFields := map[string]string{
					"mode": mode, "session": "sess-B", "holder": "aws-sso",
					"purpose": "auth", "expires_in_s": "120",
				}
				for i, tool := range foregroundTools {
					want := map[string]string{"tool": tool}
					for k, v := range holderFields {
						want[k] = v
					}
					switch {
					case mode == "advisory":
						want["verdict"] = "warn"
						if identity == "none" {
							want["holder"], want["purpose"], want["expires_in_s"] = "", "", "0"
						}
					case mode == "strict" && identity == "other":
						want["verdict"] = "reject"
					case mode == "strict" && identity == "none":
						want["verdict"] = "reject_required"
						want["holder"], want["purpose"], want["expires_in_s"] = "", "", "0"
					}
					expectLogLine(t, mode+"/"+identity+"/"+tool, sc.logs[i:i+1], want)
				}
				if len(sc.logs) != len(foregroundTools) {
					t.Errorf("%d [input_lease] lines, want exactly one per call", len(sc.logs))
				}
			})
		}
	}
}

// TestFrontendLeaseWarningRidesInTheResultText pins the append mechanics:
// the warning is part of the SAME text entry as the tool's own text (never
// a second content entry), on its own line after a blank one, and the tool's
// own error text stays byte-for-byte — a client reads tool result → warning.
func TestFrontendLeaseWarningRidesInTheResultText(t *testing.T) {
	s, logBuf := leaseEnforceServer(t, "advisory")
	ext := startEnforceExtension(t)
	ext.connect(t, s)
	holder := leaseSessionCtx(s, "sess-A")
	leaseCall(t, s, holder, "input_lease_acquire",
		map[string]any{"holder": "aws-sso", "purpose": "auth"})
	caller := leaseSessionCtx(s, "sess-B")

	ext.drain()
	logBuf.Reset()
	res, err := callRegisteredTool(s, caller, "switch_tab", map[string]any{"tab_id": float64(77)})
	if err != nil {
		t.Fatalf("switch_tab: handler returned a Go error: %v", err)
	}
	if len(res.Content) != 1 {
		t.Fatalf("switch_tab returned %d content entries, want exactly one (the warning must ride inside the tool's own text entry)", len(res.Content))
	}
	want := offTexts["switch_tab"] + "\n\n" + leaseWarnHeld
	expectText(t, "switch_tab text", textOf(res), want)
	if lines := logBuf.lines(); lines != 1 {
		t.Errorf("%d [input_lease] lines, want 1", lines)
	}

	// The tool's own downstream error also keeps its exact text with the
	// warning appended after it. This second server has no extension
	// connected at all, so navigate's own error text is the not-connected
	// one, and the holder (sess-A) is someone else from the caller (sess-B).
	s2, _ := leaseEnforceServer(t, "advisory")
	holder2 := leaseSessionCtx(s2, "sess-A")
	leaseCall(t, s2, holder2, "input_lease_acquire",
		map[string]any{"holder": "aws-sso", "purpose": "auth"})
	caller2 := leaseSessionCtx(s2, "sess-B") // no extension connected at all
	res2, err := callRegisteredTool(s2, caller2, "navigate", map[string]any{"url": "https://down.example/"})
	if err != nil {
		t.Fatalf("navigate: handler returned a Go error: %v", err)
	}
	notConnected := "Error: Chrome Extension is not connected. Please check if the Hermes Browser extension is running."
	expectText(t, "navigate text", textOf(res2), notConnected+"\n\n"+leaseWarnHeld)
}

// ---------------------------------------------------------------------------
// Rejection-set boundaries (§2.3)
// ---------------------------------------------------------------------------

func TestFrontendLeaseRejectionSetBoundaries(t *testing.T) {
	t.Run("locked navigate is a background channel: hook skipped", func(t *testing.T) {
		// strict + nobody holds: the navigate still executes inside the
		// locked tab, with no [input_lease] line and no rejection.
		s, logBuf := leaseEnforceServer(t, "strict")
		ext := startEnforceExtension(t)
		ext.connect(t, s)
		ctx := leaseSessionCtx(s, "sess-L")

		res, err := callRegisteredTool(s, ctx, "lock_tab", map[string]any{"tab_id": float64(55)})
		if err != nil {
			t.Fatalf("lock_tab: %v", err)
		}
		expectText(t, "lock_tab", textOf(res), "Tab locked: 55. All operations are now confined to this tab. new_tab is disabled; navigate loads URLs inside it.")

		ext.drain()
		logBuf.Reset()
		res, err = callRegisteredTool(s, ctx, "navigate", map[string]any{"url": "https://locked.example/"})
		if err != nil {
			t.Fatalf("navigate: %v", err)
		}
		// The stub answers the navigate command with the echo map, so the
		// url/title fields render empty — the point is the (locked tab 55)
		// execution, not the title.
		expectText(t, "navigate", textOf(res), "Navigated to  (locked tab 55)\nTitle: ")
		if got, want := wireSummary(ext.collect()), "navigate tab=55"; got != want {
			t.Errorf("navigate wire = %q, want %q", got, want)
		}
		if lines := logBuf.lines(); lines != 0 {
			t.Errorf("%d [input_lease] lines, want 0: a locked navigate must not pass the hook", lines)
		}
	})

	t.Run("new_tab under lock is refused before the hook", func(t *testing.T) {
		s, logBuf := leaseEnforceServer(t, "strict")
		ext := startEnforceExtension(t)
		ext.connect(t, s)
		ctx := leaseSessionCtx(s, "sess-L")

		if _, err := callRegisteredTool(s, ctx, "lock_tab", map[string]any{"tab_id": float64(55)}); err != nil {
			t.Fatalf("lock_tab: %v", err)
		}
		ext.drain()
		logBuf.Reset()
		res, err := callRegisteredTool(s, ctx, "new_tab", nil)
		if err != nil {
			t.Fatalf("new_tab: %v", err)
		}
		expectText(t, "new_tab", textOf(res), "Error [TAB_LOCKED]: Tab lock is active (tab 55). new_tab is disabled — use navigate to load a URL inside the locked tab, or call unlock_tab first.")
		if got := wireSummary(ext.collect()); got != "" {
			t.Errorf("new_tab wire = %q, want no frame", got)
		}
		if lines := logBuf.lines(); lines != 0 {
			t.Errorf("%d [input_lease] lines, want 0: the lock rejection returns before the hook", lines)
		}
	})

	t.Run("close_tab of a background tab skips the hook", func(t *testing.T) {
		// strict + nobody holds: closing the background tab 77 must execute
		// even though the lease is not held. The visibility list_tabs the
		// gate makes IS on the wire (mode != off), but the hook never runs.
		s, logBuf := leaseEnforceServer(t, "strict")
		ext := startEnforceExtension(t)
		ext.connect(t, s)
		ctx := leaseSessionCtx(s, "sess-B")

		ext.drain()
		logBuf.Reset()
		res, err := callRegisteredTool(s, ctx, "close_tab", map[string]any{"tab_id": float64(77)})
		if err != nil {
			t.Fatalf("close_tab: %v", err)
		}
		expectText(t, "close_tab", textOf(res), "Closed tab 77")
		if got, want := wireSummary(ext.collect()), "list_tabs tab=0 close_tab tab=77"; got != want {
			t.Errorf("close_tab wire = %q, want %q", got, want)
		}
		if lines := logBuf.lines(); lines != 0 {
			t.Errorf("%d [input_lease] lines, want 0: a background close must not pass the hook", lines)
		}
	})

	t.Run("close_tab of the visible tab passes the hook", func(t *testing.T) {
		s, logBuf := leaseEnforceServer(t, "strict")
		ext := startEnforceExtension(t)
		ext.connect(t, s)
		ctx := leaseSessionCtx(s, "sess-B")

		ext.drain()
		res, err := callRegisteredTool(s, ctx, "close_tab", map[string]any{"tab_id": float64(55)})
		if err != nil {
			t.Fatalf("close_tab: %v", err)
		}
		expectText(t, "close_tab", textOf(res), fmt.Sprintf(leaseRejectReqdTemplate, "close_tab"))
		if got, want := wireSummary(ext.collect()), "list_tabs tab=0"; got != want {
			t.Errorf("close_tab wire = %q, want %q (rejected: only the visibility query)", got, want)
		}
		expectLogLine(t, "close_tab", parseLeaseLog(t, logBuf.String()), map[string]string{
			"mode": "strict", "tool": "close_tab", "session": "sess-B",
			"verdict": "reject_required", "holder": "", "purpose": "", "expires_in_s": "0",
		})
	})

	t.Run("visibility undeterminable (extension down) counts as visible", func(t *testing.T) {
		s, logBuf := leaseEnforceServer(t, "strict")
		ctx := leaseSessionCtx(s, "sess-B") // no extension connected at all

		res, err := callRegisteredTool(s, ctx, "close_tab", map[string]any{"tab_id": float64(55)})
		if err != nil {
			t.Fatalf("close_tab: %v", err)
		}
		// The close itself would fail on the missing extension; the hook
		// must still reject first (undeterminable visibility = visible).
		expectText(t, "close_tab", textOf(res), fmt.Sprintf(leaseRejectReqdTemplate, "close_tab"))
		expectLogLine(t, "close_tab", parseLeaseLog(t, logBuf.String()), map[string]string{
			"mode": "strict", "tool": "close_tab", "session": "sess-B",
			"verdict": "reject_required", "holder": "", "purpose": "", "expires_in_s": "0",
		})
	})

	t.Run("visibility undeterminable (list_tabs error) counts as visible", func(t *testing.T) {
		s, logBuf := leaseEnforceServer(t, "strict")
		ext := startEnforceExtension(t)
		ext.listTabsResp = &ws.Response{Status: "error", Code: "STUB", Error: "list failed"}
		ext.connect(t, s)
		ctx := leaseSessionCtx(s, "sess-B")

		ext.drain()
		res, err := callRegisteredTool(s, ctx, "close_tab", map[string]any{"tab_id": float64(55)})
		if err != nil {
			t.Fatalf("close_tab: %v", err)
		}
		expectText(t, "close_tab", textOf(res), fmt.Sprintf(leaseRejectReqdTemplate, "close_tab"))
		if got, want := wireSummary(ext.collect()), "list_tabs tab=0"; got != want {
			t.Errorf("close_tab wire = %q, want %q", got, want)
		}
		expectLogLine(t, "close_tab", parseLeaseLog(t, logBuf.String()), map[string]string{
			"mode": "strict", "tool": "close_tab", "session": "sess-B",
			"verdict": "reject_required", "holder": "", "purpose": "", "expires_in_s": "0",
		})
	})

	t.Run("holder closes the visible tab without the extra round trip", func(t *testing.T) {
		// strict + holder: close_tab must behave byte-identically to off —
		// in particular no visibility list_tabs before the close.
		s, logBuf := leaseEnforceServer(t, "strict")
		ext := startEnforceExtension(t)
		ext.connect(t, s)
		ctx := leaseSessionCtx(s, "sess-A")
		leaseCall(t, s, ctx, "input_lease_acquire",
			map[string]any{"holder": "aws-sso", "purpose": "auth"})

		ext.drain()
		logBuf.Reset()
		res, err := callRegisteredTool(s, ctx, "close_tab", map[string]any{"tab_id": float64(55)})
		if err != nil {
			t.Fatalf("close_tab: %v", err)
		}
		expectText(t, "close_tab", textOf(res), "Closed tab 55")
		if got, want := wireSummary(ext.collect()), "close_tab tab=55"; got != want {
			t.Errorf("close_tab wire = %q, want %q (holder must not pay the visibility round trip)", got, want)
		}
		if lines := logBuf.lines(); lines != 0 {
			t.Errorf("%d [input_lease] lines, want 0 for the holder", lines)
		}
	})

	t.Run("off adds no visibility round trip to close_tab", func(t *testing.T) {
		s, logBuf := leaseEnforceServer(t, "off")
		ext := startEnforceExtension(t)
		ext.connect(t, s)
		ctx := leaseSessionCtx(s, "sess-B")

		ext.drain()
		res, err := callRegisteredTool(s, ctx, "close_tab", map[string]any{"tab_id": float64(55)})
		if err != nil {
			t.Fatalf("close_tab: %v", err)
		}
		expectText(t, "close_tab", textOf(res), "Closed tab 55")
		if got, want := wireSummary(ext.collect()), "close_tab tab=55"; got != want {
			t.Errorf("close_tab wire = %q, want %q (off must not add any frame)", got, want)
		}
		if lines := logBuf.lines(); lines != 0 {
			t.Errorf("%d [input_lease] lines, want 0 under off", lines)
		}
	})
}

// ---------------------------------------------------------------------------
// Enumeration of all registered tools (DoD main proof)
// ---------------------------------------------------------------------------

// enumOrder drives the registered-tools enumeration: the WS non-hook tools
// first, then the lease tools except acquire, then the four hooked
// foreground forms, and input_lease_acquire last — under the "none"
// identity it takes the lease for the calling session, and it must not do
// so before the hook tools are judged (they must be judged with nobody
// holding). Nothing after acquire depends on the lease being free.
var enumOrder = []string{
	"screenshot", "get_content", "click", "type", "scroll", "execute_js",
	"wait_for", "get_cookies", "list_tabs", "hover", "select_option",
	"get_field_state", "resync_input", "lock_tab", "unlock_tab",
	"input_lease_status", "input_lease_renew", "input_lease_release",
	"navigate", "switch_tab", "new_tab", "close_tab",
	"input_lease_acquire",
}

// enumArgs gives every tool arguments that make its handler execute
// successfully against enforceExtension under off.
var enumArgs = map[string]map[string]any{
	"screenshot":          {},
	"get_content":         {},
	"click":               {"selector": "#btn"},
	"type":                {"selector": "#in", "text": "hi"},
	"scroll":              {},
	"execute_js":          {"expression": "1+1"},
	"wait_for":            {"selector": "#x"},
	"get_cookies":         {},
	"list_tabs":           {},
	"hover":               {"selector": "#h"},
	"select_option":       {"selector": "#s", "value": "v"},
	"get_field_state":     {"selector": "#f"},
	"resync_input":        {"selector": "#r"},
	"lock_tab":            {"tab_id": float64(55)},
	"unlock_tab":          {},
	"input_lease_status":  {},
	"input_lease_renew":   {},
	"input_lease_release": {},
	"input_lease_acquire": {"holder": "enum-driver", "purpose": "enumerate"},
	"navigate":            {"url": "https://enum.example/"},
	"switch_tab":          {"tab_id": float64(55)},
	"new_tab":             {},
	"close_tab":           {"tab_id": float64(55)}, // foreground form: the stub's active tab
}

// enumerResult records one full enumeration run.
type enumerResult struct {
	text     map[string]string
	frames   map[string]string
	logLines map[string]int // [input_lease] lines emitted during that tool's call
}

// runEnumeration calls every registered tool once, in enumOrder, as sess-B
// (identity holder/other: sess-A holds the lease). input_lease_acquire's
// random lease_id is normalized so runs are comparable byte-for-byte.
func runEnumeration(t *testing.T, mode, identity string) *enumerResult {
	t.Helper()
	s, logBuf := leaseEnforceServer(t, mode)
	ext := startEnforceExtension(t)
	ext.connect(t, s)

	if identity != "none" {
		holder := leaseSessionCtx(s, "sess-A")
		leaseCall(t, s, holder, "input_lease_acquire",
			map[string]any{"holder": "aws-sso", "purpose": "auth"})
	}
	caller := leaseSessionCtx(s, "sess-B")

	er := &enumerResult{
		text: map[string]string{}, frames: map[string]string{}, logLines: map[string]int{},
	}
	for _, name := range enumOrder {
		ext.drain()
		before := logBuf.lines()
		res, err := callRegisteredTool(s, caller, name, enumArgs[name])
		if err != nil {
			t.Fatalf("%s: handler returned a Go error: %v", name, err)
		}
		text := textOf(res)
		if name == "input_lease_acquire" {
			text = normalizeAcquireText(text)
		}
		er.text[name] = text
		er.frames[name] = wireSummary(ext.collect())
		er.logLines[name] = logBuf.lines() - before
	}
	return er
}

func normalizeAcquireText(text string) string {
	var m map[string]any
	if err := json.Unmarshal([]byte(text), &m); err != nil {
		return text
	}
	if _, ok := m["lease_id"]; !ok {
		return text
	}
	m["lease_id"] = "<lease_id>"
	// SetEscapeHTML(false): json.Marshal would render "<lease_id>" as
	// \u003clease_id\u003e and break the byte comparison.
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(m); err != nil {
		return text
	}
	return strings.TrimSuffix(buf.String(), "\n")
}

// TestFrontendLeaseRegisteredToolsEnum is the DoD main proof: under strict,
// with nobody holding and with someone else holding, exactly the four
// foreground forms are hook-rejected and every other registered tool
// executes with its own semantics.
func TestFrontendLeaseRegisteredToolsEnum(t *testing.T) {
	for _, identity := range []string{"none", "other"} {
		t.Run(identity, func(t *testing.T) {
			er := runEnumeration(t, "strict", identity)

			var rejected []string
			for _, name := range enumOrder {
				if hookedForegroundTools[name] {
					rejected = append(rejected, name)
					var want string
					if identity == "none" {
						want = fmt.Sprintf(leaseRejectReqdTemplate, name)
					} else {
						want = leaseRejectHeldFormat
					}
					expectText(t, name+" rejection", er.text[name], want)

					wantFrames := ""
					if name == "close_tab" {
						wantFrames = "list_tabs tab=0" // the check's own visibility query
					}
					if got := er.frames[name]; got != wantFrames {
						t.Errorf("%s wire = %q, want %q (a rejected call must not execute)", name, got, wantFrames)
					}
					if er.logLines[name] != 1 {
						t.Errorf("%s emitted %d [input_lease] lines, want 1", name, er.logLines[name])
					}
					continue
				}

				// Every other tool executes: no hook verdict, no log line,
				// and its own semantics intact.
				if strings.Contains(er.text[name], "LEASE_REQUIRED") {
					t.Errorf("%s: hook-rejected but not in the rejection set: %q", name, er.text[name])
				}
				if er.logLines[name] != 0 {
					t.Errorf("%s emitted %d [input_lease] lines, want 0 (must not pass the hook)", name, er.logLines[name])
				}
				switch name {
				case "input_lease_status":
					var m map[string]any
					if err := json.Unmarshal([]byte(er.text[name]), &m); err != nil {
						t.Fatalf("input_lease_status text is not JSON: %v (%q)", err, er.text[name])
					}
					wantHeld := "false"
					if identity == "other" {
						wantHeld = "true"
					}
					if got := fmt.Sprintf("%v", m["held"]); got != wantHeld {
						t.Errorf("input_lease_status held = %v, want %v", got, wantHeld)
					}
				case "input_lease_renew", "input_lease_release":
					if !strings.HasPrefix(er.text[name], "Error [LEASE_NOT_OWNER]: ") {
						t.Errorf("%s text = %q, want the tool's own LEASE_NOT_OWNER error", name, er.text[name])
					}
				case "input_lease_acquire":
					if identity == "none" {
						if !strings.Contains(er.text[name], `"lease_id":"<lease_id>"`) {
							t.Errorf("input_lease_acquire text = %q, want a successful acquire", er.text[name])
						}
					} else {
						// The lease tool's OWN §3.3 LEASE_HELD (identical
						// formatting, its own semantics — not a hook verdict).
						expectText(t, "input_lease_acquire", er.text[name], leaseRejectHeldFormat)
					}
				case "lock_tab", "unlock_tab":
					// P2-3 (on master since this branch forked) made both
					// tools server-side: no lock-class command reaches the
					// wire any more. Either way the tool must have run —
					// a wire frame, or its own success text.
					if !strings.Contains(er.frames[name], name+" tab=") &&
						!strings.HasPrefix(er.text[name], "Tab locked: ") &&
						!strings.HasPrefix(er.text[name], "Tab unlocked (was ") {
						t.Errorf("%s did not execute: wire = %q, text = %q", name, er.frames[name], er.text[name])
					}
				default:
					// WS tool: its own command must have reached the wire.
					if !strings.Contains(er.frames[name], name+" tab=") {
						t.Errorf("%s wire = %q, want a %q frame (tool must execute)", name, er.frames[name], name)
					}
				}
			}

			want := []string{"close_tab", "navigate", "new_tab", "switch_tab"}
			slices.Sort(rejected)
			if !slices.Equal(rejected, want) {
				t.Errorf("rejected set = %v, want exactly %v", rejected, want)
			}
		})
	}
}

// TestFrontendLeaseNonHookToolsMatchOff proves the DoD byte-identity claim:
// the background channels, read-only tools, lock_tab/unlock_tab and the four
// lease tools return the same text and put the same frames on the wire under
// advisory and strict — nobody holding or someone else holding — as under
// off, and never emit an [input_lease] line.
func TestFrontendLeaseNonHookToolsMatchOff(t *testing.T) {
	for _, identity := range []string{"none", "other"} {
		t.Run(identity, func(t *testing.T) {
			base := runEnumeration(t, "off", identity)
			for _, name := range enumOrder {
				if base.logLines[name] != 0 {
					t.Errorf("off: %s emitted %d [input_lease] lines, want 0", name, base.logLines[name])
				}
			}
			for _, mode := range []string{"advisory", "strict"} {
				er := runEnumeration(t, mode, identity)
				for _, name := range enumOrder {
					if hookedForegroundTools[name] {
						continue // the four foreground forms: covered by the matrix
					}
					if er.text[name] != base.text[name] {
						t.Errorf("%s/%s text differs from off:\n got %q\nwant %q", mode, name, er.text[name], base.text[name])
					}
					if er.frames[name] != base.frames[name] {
						t.Errorf("%s/%s wire differs from off: got %q, want %q", mode, name, er.frames[name], base.frames[name])
					}
					if er.logLines[name] != 0 {
						t.Errorf("%s/%s emitted %d [input_lease] lines, want 0", mode, name, er.logLines[name])
					}
				}
			}
		})
	}
}

// ---------------------------------------------------------------------------
// [input_lease] log lines
// ---------------------------------------------------------------------------

func TestFrontendLeaseLogLines(t *testing.T) {
	setup := func(t *testing.T, mode string, hold bool) (*Server, *enforceExtension, *leaseLogBuffer, context.Context) {
		t.Helper()
		s, logBuf := leaseEnforceServer(t, mode)
		ext := startEnforceExtension(t)
		ext.connect(t, s)
		if hold {
			holder := leaseSessionCtx(s, "sess-A")
			leaseCall(t, s, holder, "input_lease_acquire",
				map[string]any{"holder": "aws-sso", "purpose": "auth"})
		}
		return s, ext, logBuf, leaseSessionCtx(s, "sess-B")
	}

	t.Run("advisory other holder: warn line with full fields", func(t *testing.T) {
		s, ext, logBuf, ctx := setup(t, "advisory", true)
		ext.drain()
		logBuf.Reset()
		if _, err := callRegisteredTool(s, ctx, "switch_tab", map[string]any{"tab_id": float64(77)}); err != nil {
			t.Fatalf("switch_tab: %v", err)
		}
		expectLogLine(t, "switch_tab", parseLeaseLog(t, logBuf.String()), map[string]string{
			"mode": "advisory", "tool": "switch_tab", "session": "sess-B",
			"verdict": "warn", "holder": "aws-sso", "purpose": "auth", "expires_in_s": "120",
		})
	})

	t.Run("advisory nobody: holder/purpose empty, expires 0", func(t *testing.T) {
		s, ext, logBuf, ctx := setup(t, "advisory", false)
		ext.drain()
		logBuf.Reset()
		if _, err := callRegisteredTool(s, ctx, "new_tab", nil); err != nil {
			t.Fatalf("new_tab: %v", err)
		}
		expectLogLine(t, "new_tab", parseLeaseLog(t, logBuf.String()), map[string]string{
			"mode": "advisory", "tool": "new_tab", "session": "sess-B",
			"verdict": "warn", "holder": "", "purpose": "", "expires_in_s": "0",
		})
	})

	t.Run("strict other: reject line", func(t *testing.T) {
		s, logBuf := leaseEnforceServer(t, "strict")
		holder := leaseSessionCtx(s, "sess-A")
		leaseCall(t, s, holder, "input_lease_acquire",
			map[string]any{"holder": "aws-sso", "purpose": "auth"})
		ctx := leaseSessionCtx(s, "sess-B")
		logBuf.Reset()
		if _, err := callRegisteredTool(s, ctx, "navigate", map[string]any{"url": "https://x.example/"}); err != nil {
			t.Fatalf("navigate: %v", err)
		}
		expectLogLine(t, "navigate", parseLeaseLog(t, logBuf.String()), map[string]string{
			"mode": "strict", "tool": "navigate", "session": "sess-B",
			"verdict": "reject", "holder": "aws-sso", "purpose": "auth", "expires_in_s": "120",
		})
	})

	t.Run("strict nobody: reject_required line", func(t *testing.T) {
		s, logBuf := leaseEnforceServer(t, "strict")
		ctx := leaseSessionCtx(s, "sess-B")
		logBuf.Reset()
		if _, err := callRegisteredTool(s, ctx, "navigate", map[string]any{"url": "https://x.example/"}); err != nil {
			t.Fatalf("navigate: %v", err)
		}
		expectLogLine(t, "navigate", parseLeaseLog(t, logBuf.String()), map[string]string{
			"mode": "strict", "tool": "navigate", "session": "sess-B",
			"verdict": "reject_required", "holder": "", "purpose": "", "expires_in_s": "0",
		})
	})

	t.Run("off: zero lines for every tool", func(t *testing.T) {
		s, ext, logBuf, ctx := setup(t, "off", false)
		logBuf.Reset()
		for _, tool := range foregroundTools {
			ext.drain()
			if _, err := callRegisteredTool(s, ctx, tool, enumArgs[tool]); err != nil {
				t.Fatalf("%s: %v", tool, err)
			}
		}
		if lines := logBuf.lines(); lines != 0 {
			t.Errorf("%d [input_lease] lines under off, want 0", lines)
		}
	})

	t.Run("holder: zero lines in advisory and strict", func(t *testing.T) {
		for _, mode := range []string{"advisory", "strict"} {
			s, logBuf := leaseEnforceServer(t, mode)
			ext := startEnforceExtension(t)
			ext.connect(t, s)
			ctx := leaseSessionCtx(s, "sess-A")
			leaseCall(t, s, ctx, "input_lease_acquire",
				map[string]any{"holder": "aws-sso", "purpose": "auth"})
			logBuf.Reset()
			for _, tool := range foregroundTools {
				ext.drain()
				if _, err := callRegisteredTool(s, ctx, tool, enumArgs[tool]); err != nil {
					t.Fatalf("%s: %v", tool, err)
				}
			}
			if lines := logBuf.lines(); lines != 0 {
				t.Errorf("%s: %d [input_lease] lines for the holder, want 0", mode, lines)
			}
		}
	})

	t.Run("sessionless caller: session field empty", func(t *testing.T) {
		s, logBuf := leaseEnforceServer(t, "advisory")
		ext := startEnforceExtension(t)
		ext.connect(t, s)
		logBuf.Reset()
		// nil ctx = no MCP session identity (sessionID(nil) == "").
		if _, err := callRegisteredTool(s, nil, "switch_tab", map[string]any{"tab_id": float64(77)}); err != nil {
			t.Fatalf("switch_tab: %v", err)
		}
		expectLogLine(t, "switch_tab", parseLeaseLog(t, logBuf.String()), map[string]string{
			"mode": "advisory", "tool": "switch_tab", "session": "",
			"verdict": "warn", "holder": "", "purpose": "", "expires_in_s": "0",
		})
	})

	t.Run("calls rejected before the hook log nothing", func(t *testing.T) {
		// switch_tab's argument validation runs before the hook: a bad
		// tab_id is the tool's own error, no warning appended, no log line.
		s, logBuf := leaseEnforceServer(t, "advisory")
		ext := startEnforceExtension(t)
		ext.connect(t, s)
		holder := leaseSessionCtx(s, "sess-A")
		leaseCall(t, s, holder, "input_lease_acquire",
			map[string]any{"holder": "aws-sso", "purpose": "auth"})
		ctx := leaseSessionCtx(s, "sess-B")

		logBuf.Reset()
		res, err := callRegisteredTool(s, ctx, "switch_tab", map[string]any{"tab_id": "abc"})
		if err != nil {
			t.Fatalf("switch_tab: %v", err)
		}
		expectText(t, "switch_tab", textOf(res), `tab_id is not a valid number: "abc"`)
		if lines := logBuf.lines(); lines != 0 {
			t.Errorf("%d [input_lease] lines, want 0: argument validation precedes the hook", lines)
		}

		// And strict's zero-lease verdict is not issued for a TAB_LOCKED
		// new_tab either (the lock rejection returns before the hook).
		s2, logBuf2 := leaseEnforceServer(t, "strict")
		ext2 := startEnforceExtension(t)
		ext2.connect(t, s2)
		ctx2 := leaseSessionCtx(s2, "sess-L")
		if _, err := callRegisteredTool(s2, ctx2, "lock_tab", map[string]any{"tab_id": float64(55)}); err != nil {
			t.Fatalf("lock_tab: %v", err)
		}
		logBuf2.Reset()
		if _, err := callRegisteredTool(s2, ctx2, "new_tab", nil); err != nil {
			t.Fatalf("new_tab: %v", err)
		}
		if lines := logBuf2.lines(); lines != 0 {
			t.Errorf("%d [input_lease] lines, want 0: TAB_LOCKED precedes the hook", lines)
		}
	})
}

// ---------------------------------------------------------------------------
// Call-site guard (go/parser, in the spirit of tab_state_callsite_test.go)
// ---------------------------------------------------------------------------

// leaseCallSite records one call to checkFrontendLease found in non-test code.
type leaseCallSite struct {
	file     string
	funcName string
	line     int
	topStmt  ast.Stmt // the top-level statement of the function body containing the call
	call     *ast.CallExpr
}

// leaseHookToolOfHandler maps each hooked handler to the tool name it must
// pass to the hook — the handler is the tool.
var leaseHookToolOfHandler = map[string]string{
	"handleSwitchTab": "switch_tab",
	"handleNewTab":    "new_tab",
	"handleNavigate":  "navigate",
	"handleCloseTab":  "close_tab",
}

// TestFrontendLeaseCallSites guards the P2-4 wiring: in non-test code,
// checkFrontendLease is defined once and referenced from EXACTLY the four
// handlers — one direct call each, with that handler's own ctx and its own
// tool name, no fifth reference anywhere (a method value such as
// `check := s.checkFrontendLease`, a method expression or an alias counts
// as a reference and is rejected: matching the selector, not only the call,
// is what closes that bypass) — with the structural placement pinned:
// handleSwitchTab / handleNewTab call it unconditionally at the top level
// (after their cheap pre-checks), handleNavigate's call sits AFTER the
// locked-branch `if locked != 0 { … }` block (the unlocked branch only),
// and handleCloseTab's call is nested behind the mode/visibility gate if.
func TestFrontendLeaseCallSites(t *testing.T) {
	// Repo root: this file lies at <root>/internal/mcp/.
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate this test file to find the repo root")
	}
	root := filepath.Dir(filepath.Dir(filepath.Dir(file)))

	fset := token.NewFileSet()
	var sites []leaseCallSite
	var offenders []string
	definitions := 0
	// FuncDecls of interest, from the SAME parse as the sites: token.Pos
	// values are only comparable within one parse of a file, so the
	// structural checks below must reuse these, never re-parse.
	handlerDecls := map[string]*ast.FuncDecl{}
	walkErr := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "vendor", "node_modules", "dist":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return fmt.Errorf("parse %s: %w", path, err)
		}
		rel := filepath.ToSlash(strings.TrimPrefix(path, root+string(filepath.Separator)))

		// Every call's Fun position, so a selector can be told apart as a
		// call's callee or as a method value / method expression.
		calls := map[token.Pos]*ast.CallExpr{}
		ast.Inspect(f, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok {
				calls[call.Fun.Pos()] = call
			}
			return true
		})

		for _, decl := range f.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok {
				continue
			}
			if fd.Recv != nil && fd.Name.Name == "checkFrontendLease" {
				definitions++
			}
			if fd.Body == nil {
				continue
			}
			if _, want := leaseHookToolOfHandler[fd.Name.Name]; want {
				handlerDecls[fd.Name.Name] = fd
			}
			ctxParam := contextParamName(fd)

			// The SELECTOR is matched, wherever it appears in the function
			// body: a direct call becomes a site to pin below; anything
			// else (method value, method expression, alias) is a reference
			// the structural checks could not see.
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				sel, ok := n.(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "checkFrontendLease" {
					return true
				}
				line := fset.Position(sel.Pos()).Line
				at := fmt.Sprintf("%s:%d (%s)", rel, line, fd.Name.Name)
				call, isCall := calls[sel.Pos()]
				if !isCall {
					offenders = append(offenders, at+": checkFrontendLease used as a method value / method expression — call it directly")
					return true
				}
				idx := topStmtIndex(fd, sel.Pos())
				var top ast.Stmt
				if idx >= 0 {
					top = fd.Body.List[idx]
				}
				sites = append(sites, leaseCallSite{
					file: rel, funcName: fd.Name.Name, line: line, topStmt: top, call: call,
				})
				wantTool, hooked := leaseHookToolOfHandler[fd.Name.Name]
				if !hooked {
					offenders = append(offenders, fmt.Sprintf("%s: checkFrontendLease called outside the four hooked handlers (tool name %s)",
						at, exprText(call.Args[len(call.Args)-1])))
					return true
				}
				if len(call.Args) != 2 {
					offenders = append(offenders, at+": checkFrontendLease must take (ctx, toolName)")
					return true
				}
				if ctxParam == "" || !isSameIdent(call.Args[0], ctxParam) {
					offenders = append(offenders, fmt.Sprintf("%s: checkFrontendLease must be given this handler's own ctx (%q), got %s",
						at, ctxParam, exprText(call.Args[0])))
				}
				if lit, ok := call.Args[1].(*ast.BasicLit); !ok || lit.Kind != token.STRING || lit.Value != strconv.Quote(wantTool) {
					offenders = append(offenders, fmt.Sprintf("%s: handleCloseTab analogue — %s must gate its own tool %q, got %s",
						at, fd.Name.Name, wantTool, exprText(call.Args[1])))
				}
				return true
			})
		}
		return nil
	})
	if walkErr != nil {
		t.Fatalf("walk the repo: %v", walkErr)
	}

	// The guard on the guard: the hook must exist exactly once as a method,
	// and the four handlers must all have been seen — otherwise a rename
	// would leave this test silently checking nothing.
	if definitions != 1 {
		t.Errorf("checkFrontendLease is defined %d times as a method in non-test code, want exactly once — update lease_enforce_test.go", definitions)
	}
	for fn := range leaseHookToolOfHandler {
		if handlerDecls[fn] == nil {
			t.Errorf("handler %s not found in non-test code — update lease_enforce_test.go", fn)
		}
	}

	if len(sites) != 4 {
		t.Fatalf("found %d checkFrontendLease call sites in non-test code (%v), want exactly 4",
			len(sites), sites)
	}

	byFunc := map[string][]leaseCallSite{}
	for _, cs := range sites {
		byFunc[cs.funcName] = append(byFunc[cs.funcName], cs)
	}
	for fn := range leaseHookToolOfHandler {
		if len(byFunc[fn]) != 1 {
			t.Errorf("%s has %d checkFrontendLease call sites, want exactly 1", fn, len(byFunc[fn]))
		}
	}
	for fn := range byFunc {
		if _, want := leaseHookToolOfHandler[fn]; !want {
			t.Errorf("checkFrontendLease called from %s (%s:%d): not one of the four hooked handlers",
				fn, byFunc[fn][0].file, byFunc[fn][0].line)
		}
	}

	// handleSwitchTab / handleNewTab: the call is the top-level assignment
	// itself — unconditional once the cheap pre-checks have passed.
	for _, fn := range []string{"handleSwitchTab", "handleNewTab"} {
		for _, cs := range byFunc[fn] {
			assign, ok := cs.topStmt.(*ast.AssignStmt)
			if !ok || len(assign.Rhs) == 0 || assign.Rhs[0].Pos() != cs.call.Pos() {
				t.Errorf("%s: the checkFrontendLease call must be the top-level assignment (got top statement %T at %s:%d)",
					fn, cs.topStmt, cs.file, cs.line)
			}
		}
	}

	// handleNavigate: the call must sit AFTER the locked-branch
	// `if locked != 0 { … }` statement — the hook belongs to the unlocked
	// branch only.
	for _, cs := range byFunc["handleNavigate"] {
		assign, ok := cs.topStmt.(*ast.AssignStmt)
		if !ok || len(assign.Rhs) == 0 || assign.Rhs[0].Pos() != cs.call.Pos() {
			t.Errorf("handleNavigate: the checkFrontendLease call must be a top-level assignment (got top statement %T at %s:%d)",
				cs.topStmt, cs.file, cs.line)
			continue
		}
		fnDecl := handlerDecls["handleNavigate"]
		if fnDecl == nil {
			t.Fatal("handleNavigate not found by the guard")
		}
		// Locate the locked-branch if: `if locked != 0 { … }`.
		lockedIfIdx := -1
		for i, stmt := range fnDecl.Body.List {
			if isLockedNeqZeroIf(stmt) {
				lockedIfIdx = i
			}
		}
		if lockedIfIdx < 0 {
			t.Fatal("handleNavigate: guard could not find the `if locked != 0` block")
		}
		callIdx := topStmtIndex(fnDecl, cs.call.Pos())
		if callIdx < 0 {
			t.Fatalf("handleNavigate: the call at %s:%d is not in a top-level statement", cs.file, cs.line)
		}
		if callIdx <= lockedIfIdx {
			t.Errorf("handleNavigate: the checkFrontendLease call (top-level statement %d) must come after the locked branch (statement %d) — the locked navigate is a background channel and must not pass the hook",
				callIdx, lockedIfIdx)
		}
	}

	// handleCloseTab: the call must be nested behind the mode/visibility
	// gate — its top-level containing statement is an if, not the
	// assignment itself — and that if's condition must be the gate call.
	for _, cs := range byFunc["handleCloseTab"] {
		ifStmt, isIf := cs.topStmt.(*ast.IfStmt)
		if !isIf {
			t.Errorf("handleCloseTab: the checkFrontendLease call must be nested behind the mode/visibility gate if (top statement is %T at %s:%d)",
				cs.topStmt, cs.file, cs.line)
			continue
		}
		gate, ok := ifStmt.Cond.(*ast.CallExpr)
		sel, isSel := gate.Fun.(*ast.SelectorExpr)
		if !ok || !isSel || sel.Sel.Name != "closeTabNeedsLeaseCheck" || len(gate.Args) != 2 ||
			!isSameIdent(gate.Args[0], contextParamName(handlerDecls["handleCloseTab"])) {
			t.Errorf("handleCloseTab: the hook must sit behind `if s.closeTabNeedsLeaseCheck(ctx, tabID)`, got condition %s at %s:%d",
				exprText(ifStmt.Cond), cs.file, cs.line)
		}
	}

	sort.Strings(offenders)
	for _, o := range offenders {
		t.Error(o)
	}
}

// contextParamName returns the name of fd's context.Context parameter (""
// when it has none).
func contextParamName(fd *ast.FuncDecl) string {
	if fd.Type.Params == nil {
		return ""
	}
	for _, p := range fd.Type.Params.List {
		if sel, ok := p.Type.(*ast.SelectorExpr); ok && sel.Sel.Name == "Context" && len(p.Names) == 1 {
			return p.Names[0].Name
		}
	}
	return ""
}

// isLockedNeqZeroIf reports whether stmt is `if locked != 0 { … }`.
func isLockedNeqZeroIf(stmt ast.Stmt) bool {
	ifStmt, ok := stmt.(*ast.IfStmt)
	if !ok {
		return false
	}
	bin, ok := ifStmt.Cond.(*ast.BinaryExpr)
	if !ok || bin.Op != token.NEQ {
		return false
	}
	x, ok := bin.X.(*ast.Ident)
	if !ok || x.Name != "locked" {
		return false
	}
	lit, ok := bin.Y.(*ast.BasicLit)
	return ok && lit.Kind == token.INT && lit.Value == "0"
}

// topStmtIndex returns the index of the top-level statement containing pos.
func topStmtIndex(fnDecl *ast.FuncDecl, pos token.Pos) int {
	for i, stmt := range fnDecl.Body.List {
		found := false
		ast.Inspect(stmt, func(n ast.Node) bool {
			if n == nil {
				return true
			}
			if n.Pos() == pos {
				found = true
			}
			return !found
		})
		if found {
			return i
		}
	}
	return -1
}

// ---------------------------------------------------------------------------
// Concurrency
// ---------------------------------------------------------------------------

// TestFrontendLeaseStrictConcurrentSessionsNoRace runs a rejected session
// (switch_tab, strict + nobody holds) against a background session
// (get_content) concurrently: -race must stay clean, the rejection must
// hold on every interleaving, and the background session must never be
// rejected or lose a frame.
func TestFrontendLeaseStrictConcurrentSessionsNoRace(t *testing.T) {
	s, _ := leaseEnforceServer(t, "strict")
	ext := startEnforceExtension(t)
	ext.connect(t, s)
	tools := s.MCPServer().ListTools()
	ctxA := leaseSessionCtx(s, "race-A")
	ctxB := leaseSessionCtx(s, "race-B")

	const iters = 40
	var (
		wg  sync.WaitGroup
		rec failureRecorder
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		defer rec.recoverPanic(1)
		req := mcplib.CallToolRequest{Params: mcplib.CallToolParams{
			Name: "switch_tab", Arguments: map[string]any{"tab_id": float64(77)},
		}}
		for i := 0; i < iters; i++ {
			res, err := tools["switch_tab"].Handler(ctxA, req)
			if err != nil {
				rec.add("switch_tab: Go error: %v", err)
				return
			}
			if txt, ok := resultText(res); !ok || txt != fmt.Sprintf(leaseRejectReqdTemplate, "switch_tab") {
				rec.add("switch_tab iter %d: text %q", i, txt)
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		defer rec.recoverPanic(2)
		req := mcplib.CallToolRequest{Params: mcplib.CallToolParams{Name: "get_content"}}
		for i := 0; i < iters; i++ {
			res, err := tools["get_content"].Handler(ctxB, req)
			if err != nil {
				rec.add("get_content: Go error: %v", err)
				return
			}
			if txt, ok := resultText(res); !ok || txt != "enforce-stub-content" {
				rec.add("get_content iter %d: text %q", i, txt)
				return
			}
		}
	}()
	joinGoroutines(t, &wg, "lease enforcement")
	rec.report(t)

	// Wire: the rejected session sent nothing; the background session's
	// frames all arrived (list_tabs + get_content per iteration).
	switchFrames, contentFrames := 0, 0
	deadline := time.Now().Add(5 * time.Second)
	for contentFrames < iters {
		select {
		case r := <-ext.frames:
			switch r.Method {
			case "switch_tab":
				switchFrames++
			case "get_content":
				contentFrames++
			}
		default:
			if time.Now().After(deadline) {
				t.Fatalf("frames did not arrive: switch_tab=%d get_content=%d/%d",
					switchFrames, contentFrames, iters)
			}
			time.Sleep(2 * time.Millisecond)
		}
	}
	if switchFrames != 0 {
		t.Errorf("%d switch_tab frames on the wire, want 0 (rejected calls must not execute)", switchFrames)
	}
}

// ---------------------------------------------------------------------------
// [input_lease] line: machine-parseable rendering (audit)
// ---------------------------------------------------------------------------

// TestFrontendLeaseLogLineFormat pins the exact text of the [input_lease]
// line (grammar at the top of lease_enforce.go): fixed field order, every
// field always present, bare values for plain identifiers and the empty
// string / spaces / quotes / `=` / newlines / non-ASCII / over-long values
// as JSON string literals, one physical line under 4 KiB.
func TestFrontendLeaseLogLineFormat(t *testing.T) {
	held := func(holder, purpose string, secs int) lease.Status {
		return lease.Status{Held: true, Holder: holder, Purpose: purpose, ExpiresInSecs: secs}
	}
	cases := []struct {
		name                         string
		mode, tool, session, verdict string
		st                           lease.Status
		want                         string
	}{
		{"bare identifiers stay bare", "advisory", "switch_tab", "sess-B", "warn",
			held("aws-sso-auth", "auth", 120),
			"[input_lease] mode=advisory tool=switch_tab session=sess-B verdict=warn holder=aws-sso-auth purpose=auth expires_in_s=120\n"},
		{"nobody holds: explicit empty strings and 0", "strict", "navigate", "sess-B", "reject_required", lease.Status{},
			`[input_lease] mode=strict tool=navigate session=sess-B verdict=reject_required holder="" purpose="" expires_in_s=0` + "\n"},
		{"session-less caller: session=\"\"", "advisory", "new_tab", "", "warn", lease.Status{},
			`[input_lease] mode=advisory tool=new_tab session="" verdict=warn holder="" purpose="" expires_in_s=0` + "\n"},
		{"an mcp-go session id is bare", "advisory", "new_tab", "mcp-session-3f2a1b4c-5d6e-4f70-8a9b-0c1d2e3f4a5b", "warn", lease.Status{},
			`[input_lease] mode=advisory tool=new_tab session=mcp-session-3f2a1b4c-5d6e-4f70-8a9b-0c1d2e3f4a5b verdict=warn holder="" purpose="" expires_in_s=0` + "\n"},
		{"spaces make a JSON string literal", "advisory", "close_tab", "sess-B", "warn",
			held("aws sso auth", "renew at 09:00", 300),
			`[input_lease] mode=advisory tool=close_tab session=sess-B verdict=warn holder="aws sso auth" purpose="renew at 09:00" expires_in_s=300` + "\n"},
		{"a quote or an equals sign alone is quoted", "advisory", "close_tab", "sess-B", "warn",
			held(`say"hi`, `a=b`, 1),
			`[input_lease] mode=advisory tool=close_tab session=sess-B verdict=warn holder="say\"hi" purpose="a=b" expires_in_s=1` + "\n"},
		{"a lone backslash is quoted", "advisory", "close_tab", "sess-B", "warn",
			held(`a\b`, `c`, 1),
			`[input_lease] mode=advisory tool=close_tab session=sess-B verdict=warn holder="a\\b" purpose=c expires_in_s=1` + "\n"},
		{"newline, tab and control characters are escaped", "strict", "switch_tab", "sess-B", "reject",
			held("cli-driver", "gemini brainstorm: type \"hello world\"\nsecond line\ttab\x01", 120),
			"[input_lease] mode=strict tool=switch_tab session=sess-B verdict=reject holder=cli-driver purpose=\"gemini brainstorm: type \\\"hello world\\\"\\nsecond line\\ttab\\u0001\" expires_in_s=120\n"},
		{"non-ASCII is quoted and stays readable", "strict", "switch_tab", "sess-B", "reject",
			held("AWS续期", "sso@44.3:续期", 5),
			`[input_lease] mode=strict tool=switch_tab session=sess-B verdict=reject holder="AWS续期" purpose="sso@44.3:续期" expires_in_s=5` + "\n"},
		{"a bidi override and zero-width marks come out as \\uXXXX escapes, 中文 stays readable", "strict", "switch_tab", "sess-B", "reject",
			held("ev\u202Eil\u200Bholder", "目的\u202E改写\u200C藏", 60),
			`[input_lease] mode=strict tool=switch_tab session=sess-B verdict=reject holder="ev\u202eil\u200bholder" purpose="目的\u202e改写\u200c藏" expires_in_s=60` + "\n"},
		{"DEL and U+009B are escaped, never raw Cc bytes", "strict", "switch_tab", "sess-B", "reject",
			held("del\x7fholder", "csi\u009b31m", 1),
			`[input_lease] mode=strict tool=switch_tab session=sess-B verdict=reject holder="del\u007fholder" purpose="csi\u009b31m" expires_in_s=1` + "\n"},
		{"an astral format rune becomes its surrogate-pair escape", "strict", "switch_tab", "sess-B", "reject",
			held("a\U0001D173b", "p", 1),
			`[input_lease] mode=strict tool=switch_tab session=sess-B verdict=reject holder="a\ud834\udd73b" purpose=p expires_in_s=1` + "\n"},
		{"astral NON-format runes (emoji) stay readable next to an escaped format rune (audit)", "strict", "switch_tab", "sess-B", "reject",
			held("drv🚀\u202E", "step 2😀 \u200B", 1),
			"[input_lease] mode=strict tool=switch_tab session=sess-B verdict=reject holder=\"drv🚀\\u202e\" purpose=\"step 2😀 \\u200b\" expires_in_s=1\n"},
		{"HTML characters inside a quoted value are not \\u-escaped", "strict", "switch_tab", "sess-B", "reject",
			held("h", "<b> & </b>", 1),
			`[input_lease] mode=strict tool=switch_tab session=sess-B verdict=reject holder=h purpose="<b> & </b>" expires_in_s=1` + "\n"},
		{"HTML characters in a bare value stay bare", "strict", "switch_tab", "sess-B", "reject",
			held("h", "<b>&</b>", 1),
			"[input_lease] mode=strict tool=switch_tab session=sess-B verdict=reject holder=h purpose=<b>&</b> expires_in_s=1\n"},
		{"over-long values are cut to 256 runes and end with …", "strict", "switch_tab", "sess-B", "reject",
			held(strings.Repeat("x", 300), strings.Repeat("y", 5000), 1),
			"[input_lease] mode=strict tool=switch_tab session=sess-B verdict=reject holder=\"" + strings.Repeat("x", 256) + "…\" purpose=\"" + strings.Repeat("y", 256) + "…\" expires_in_s=1\n"},
		{"exactly 256 runes is not cut", "strict", "switch_tab", "sess-B", "reject",
			held(strings.Repeat("z", 256), "p", 1),
			"[input_lease] mode=strict tool=switch_tab session=sess-B verdict=reject holder=" + strings.Repeat("z", 256) + " purpose=p expires_in_s=1\n"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := leaseLogLine(c.mode, c.tool, c.session, c.verdict, c.st)
			if got != c.want {
				t.Fatalf("line =\n%q\nwant\n%q", got, c.want)
			}
			if n := strings.Count(got, "\n"); n != 1 || !strings.HasSuffix(got, "\n") {
				t.Errorf("line holds %d newlines, want exactly one, terminating the line", n)
			}
			// No Cc/Cf rune reaches the stream raw — a bidi override, a
			// zero-width mark or a C1 byte in holder/purpose must appear
			// only as its \uXXXX escape text (P3-5).
			for i, r := range strings.TrimSuffix(got, "\n") {
				if unicode.Is(unicode.Cc, r) || unicode.Is(unicode.Cf, r) {
					t.Errorf("raw control/format rune %U at byte %d in the rendered line: %q", r, i, got)
				}
			}
			if len(got) >= 4096 {
				t.Errorf("line is %d bytes, want < 4096 (PIPE_BUF)", len(got))
			}
			m, err := parseLeaseLogLine(strings.TrimSuffix(got, "\n"))
			if err != nil {
				t.Fatalf("the documented grammar does not parse the rendered line: %v", err)
			}
			cut := func(v string) string {
				r := []rune(v)
				if len(r) > 256 {
					return string(r[:256]) + "…"
				}
				return v
			}
			for k, want := range map[string]string{
				"mode": c.mode, "tool": c.tool, "session": c.session, "verdict": c.verdict,
				"holder": cut(c.st.Holder), "purpose": cut(c.st.Purpose),
				"expires_in_s": strconv.Itoa(c.st.ExpiresInSecs),
			} {
				if m[k] != want {
					t.Errorf("parsed field %s = %q, want %q", k, m[k], want)
				}
			}
		})
	}

	// Round trip: whatever the text, the line parses and decodes back to
	// the original values (invalid UTF-8 becomes U+FFFD, as JSON does).
	for _, v := range []string{
		"", " ", "  leading and trailing  ", "tab\there", "line\nbreak", "a=b", `quote"`, `back\slash`,
		"\x00\x01\x1f", "del\x7fchar", "中文", "emoji 🚀", "ideographic space　here", "line sep here",
		"bidi \u202eoverride", "\u009bcsi\u0085nel", "zero\u200bwidth\ufeffmark", "\U0001D173astral\uE0001tag",
		"((()))", "#comment", "%percent%encoded", strings.Repeat("w", 255),
	} {
		line := leaseLogLine("advisory", "new_tab", "s", "warn", held(v, v+" ", 7))
		m, err := parseLeaseLogLine(strings.TrimSuffix(line, "\n"))
		if err != nil {
			t.Errorf("value %q: the rendered line does not parse: %v (%q)", v, err, line)
			continue
		}
		if m["holder"] != v || m["purpose"] != v+" " {
			t.Errorf("value %q did not round-trip: holder=%q purpose=%q", v, m["holder"], m["purpose"])
		}
	}

	// The parser rejects what the renderer must never produce.
	for _, bad := range []string{
		`[input_lease] mode=advisory tool=new_tab session=s verdict=warn holder= purpose= expires_in_s=7`,           // bare empty
		`[input_lease] mode=advisory tool=new_tab session=s verdict=warn holder="a purpose="b" expires_in_s=7`,      // unterminated literal
		`[input_lease] mode=advisory tool=new_tab session=s verdict=warn holder=a b purpose=c expires_in_s=7`,       // bare value with a space
		`[input_lease] mode=advisory tool=new_tab session=s verdict=warn holder=a=b purpose=c expires_in_s=7`,       // bare `=`
		`[input_lease] mode=advisory tool=new_tab session=s verdict=warn holder=a"b purpose=c expires_in_s=7`,       // bare quote
		`[input_lease] mode=advisory tool=new_tab session=s verdict=warn holder=a\b purpose=c expires_in_s=7`,       // bare backslash
		`[input_lease] mode=advisory tool=new_tab session=s verdict=warn holder=a«b purpose=c expires_in_s=7`,       // bare non-ASCII
		`[input_lease] mode=advisory tool=new_tab session=s verdict=warn holder=a purpose=c expires_in_s=7 extra=1`, // trailing field
		`[input_lease] mode=advisory tool=new_tab session=s verdict=warn holder=a purpose=c`,                        // field missing
		`[input_lease] mode=advisory session=s verdict=warn tool=new_tab holder=a purpose=c expires_in_s=7`,         // field order
		`[input-lease] mode=advisory tool=new_tab session=s verdict=warn holder=a purpose=c expires_in_s=7`,         // prefix
		"[input_lease] mode=advisory tool=new_tab\nsession=s verdict=warn holder=a purpose=c expires_in_s=7",        // embedded newline
		`[input_lease] mode=advisory tool=new_tab session=s verdict=warn holder=a purpose=c expires_in_s=7 `,        // trailing space
	} {
		if _, err := parseLeaseLogLine(bad); err == nil {
			t.Errorf("parser accepted a malformed line: %q", bad)
		}
	}
}

// TestFrontendLeaseLogCarriesFreeText drives a verdict for a lease whose
// holder and purpose contain spaces, quotes, an equals sign, a tab and a
// newline — what the CLI's --purpose may carry — and shows the log line
// survives as ONE physical line that parses back to exactly those strings
// (the pre-audit renderer left spaces raw and split the line at the newline).
func TestFrontendLeaseLogCarriesFreeText(t *testing.T) {
	s, logBuf := leaseEnforceServer(t, "advisory")
	ext := startEnforceExtension(t)
	ext.connect(t, s)
	holder, purpose := `aws-sso "auth" = 44.3`, "renew\ttokens\nfor profile=admin"
	if _, err := s.leases.Acquire(context.Background(), holder, purpose, "sess-A", 300, 0); err != nil {
		t.Fatalf("register the lease: %v", err)
	}
	caller := leaseSessionCtx(s, "sess-B")

	ext.drain()
	logBuf.Reset()
	res, err := callRegisteredTool(s, caller, "switch_tab", map[string]any{"tab_id": float64(77)})
	if err != nil {
		t.Fatalf("switch_tab: %v", err)
	}
	warn := fmt.Sprintf("Warning [LEASE_HELD]: holder=%s purpose=%s expires_in_s=300", holder, purpose)
	expectText(t, "switch_tab text", textOf(res), offTexts["switch_tab"]+"\n\n"+warn)

	raw := logBuf.String()
	if n := strings.Count(raw, "\n"); n != 1 {
		t.Errorf("the verdict took %d physical lines, want exactly one: %q", n, raw)
	}
	expectLogLine(t, "switch_tab", parseLeaseLog(t, raw), map[string]string{
		"mode": "advisory", "tool": "switch_tab", "session": "sess-B", "verdict": "warn",
		"holder": holder, "purpose": purpose, "expires_in_s": "300",
	})
	wantTail := `holder="aws-sso \"auth\" = 44.3" purpose="renew\ttokens\nfor profile=admin" expires_in_s=300` + "\n"
	if !strings.HasSuffix(raw, wantTail) {
		t.Errorf("log tail = %q, want %q", raw[len(raw)-len(wantTail):], wantTail)
	}
}

// TestFrontendLeaseLogEscapesBidiAndControlRunes drives a full verdict for a
// lease whose holder and purpose carry exactly the runes a hostile client
// would plant to visually reorder or fake lines in journalctl — a bidi
// override, zero-width marks, ESC, U+009B, DEL, an astral format rune —
// alongside ordinary Chinese that must stay readable. P3-5: the rendered
// line shows every Cc/Cf rune only as its \uXXXX escape (never a raw byte),
// is still ONE physical line that parses, and the JSON literal decodes back
// to exactly the strings that went in.
func TestFrontendLeaseLogEscapesBidiAndControlRunes(t *testing.T) {
	s, logBuf := leaseEnforceServer(t, "advisory")
	ext := startEnforceExtension(t)
	ext.connect(t, s)
	holder := "ev\u202Eil\u200Bholder"
	purpose := "目的\u202E改写\x1b[31m\u009b31m\x7f\U0001D173"
	if _, err := s.leases.Acquire(context.Background(), holder, purpose, "sess-A", 300, 0); err != nil {
		t.Fatalf("register the lease: %v", err)
	}
	caller := leaseSessionCtx(s, "sess-B")

	ext.drain()
	logBuf.Reset()
	if _, err := callRegisteredTool(s, caller, "switch_tab", map[string]any{"tab_id": float64(77)}); err != nil {
		t.Fatalf("switch_tab: %v", err)
	}

	raw := logBuf.String()
	if n := strings.Count(raw, "\n"); n != 1 || !strings.HasSuffix(raw, "\n") {
		t.Fatalf("the verdict took %d physical lines, want exactly one: %q", n, raw)
	}
	body := strings.TrimSuffix(raw, "\n")
	for i, r := range body {
		if unicode.Is(unicode.Cc, r) || unicode.Is(unicode.Cf, r) {
			t.Errorf("raw control/format rune %U at byte %d in the line: %q", r, i, raw)
		}
	}
	for _, want := range []string{
		`holder="ev\u202eil\u200bholder"`,
		`purpose="目的\u202e改写\u001b[31m\u009b31m\u007f\ud834\udd73"`,
	} {
		if !strings.Contains(raw, want) {
			t.Errorf("line %q does not contain the escape rendering %q", raw, want)
		}
	}
	m, err := parseLeaseLogLine(body)
	if err != nil {
		t.Fatalf("the line does not parse: %v (%q)", err, raw)
	}
	if m["holder"] != holder || m["purpose"] != purpose {
		t.Errorf("decoded holder=%q purpose=%q, want %q / %q", m["holder"], m["purpose"], holder, purpose)
	}
	if m["mode"] != "advisory" || m["verdict"] != "warn" || m["tool"] != "switch_tab" || m["session"] != "sess-B" {
		t.Errorf("unexpected verdict fields: %v", m)
	}
}

// TestEscapeLogFormatChars pins the shared post-processing of both log lines
// (P3-5, escapeLogFormatChars) on its own, independently of either line: an
// unquoted rendering comes back as is (a bare token is printable ASCII and
// never carries Cc/Cf; the empty string and a lone quote do not panic), every
// Cc/Cf rune inside a JSON string literal becomes its lower-case \uXXXX
// escape (a surrogate pair above the BMP), every other rune — including
// astral non-format runes such as emoji — stays raw, and the step is
// idempotent: its own output holds no Cc/Cf rune, so a second pass is a no-op
// (a \u escape can never turn into a \\u double escape). The sweep at the end
// walks the whole Unicode range, so the escaped set is pinned against the
// tables, not against whichever runes encoding/json happens to leave raw.
func TestEscapeLogFormatChars(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"empty", "", ""},
		{"a lone quote is returned as is", `"`, `"`},
		{"a bare token is returned as is", "aws-sso-auth", "aws-sso-auth"},
		{"the empty literal is returned as is", `""`, `""`},
		{"a literal without control/format runes is returned as is",
			`"中文 é 🚀 <b>&</b> \"q\""`, `"中文 é 🚀 <b>&</b> \"q\""`},
		{"encoding/json's own escapes are left alone",
			"\"a\\nb\\u0001c\\t\\ud834\\udd73\"", "\"a\\nb\\u0001c\\t\\ud834\\udd73\""},
		{"bidi override and zero-width marks", "\"ev\u202Eil\u200Bholder\"", `"ev\u202eil\u200bholder"`},
		{"DEL and a C1 control", "\"del\x7f csi\u009b\"", `"del\u007f csi\u009b"`},
		{"astral format runes become surrogate pairs", "\"a\U0001D173b\U000E0001\"", `"a\ud834\udd73b\udb40\udc01"`},
		{"an astral non-format rune stays raw", "\"\U0001F680\"", "\"\U0001F680\""},
		{"an astral non-format rune next to a format rune stays raw (the loop runs)", "\"\U0001F600\u202E\U0001F680\"", "\"\U0001F600\\u202e\U0001F680\""},
		{"the closing quote survives a trailing format rune", "\"a\u202E\"", `"a\u202e"`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := escapeLogFormatChars(c.in)
			if got != c.want {
				t.Fatalf("escapeLogFormatChars(%q) =\n%q\nwant\n%q", c.in, got, c.want)
			}
			if again := escapeLogFormatChars(got); again != got {
				t.Errorf("not idempotent: a second pass gave %q, want %q", again, got)
			}
		})
	}

	// Every Cc/Cf rune (the Unicode tables, not the helper's own predicate) is
	// escaped to exactly the \uXXXX rendering that decodes back to the rune;
	// a handful of runes from other categories stay raw.
	isCcOrCf := func(r rune) bool { return unicode.Is(unicode.Cc, r) || unicode.Is(unicode.Cf, r) }
	escaped := 0
	for r := rune(0); r <= utf8.MaxRune; r++ {
		if r >= 0xD800 && r <= 0xDFFF || !isCcOrCf(r) {
			continue // surrogates are not runes
		}
		in := "\"" + string(r) + "\""
		want := fmt.Sprintf(`"\u%04x"`, r)
		if r > 0xFFFF {
			want = fmt.Sprintf(`"\u%04x\u%04x"`, 0xD800+((r-0x10000)>>10), 0xDC00+((r-0x10000)&0x3FF))
		}
		got := escapeLogFormatChars(in)
		if got != want {
			t.Errorf("rune %U: got %q, want %q", r, got, want)
			continue
		}
		var back string
		if err := json.Unmarshal([]byte(got), &back); err != nil || back != string(r) {
			t.Errorf("rune %U: %q does not decode back to the rune (err %v, got %q)", r, got, err, back)
		}
		escaped++
	}
	if escaped < 200 {
		t.Errorf("only %d Cc/Cf runes swept, want the whole Cc + Cf tables (65 + ~160)", escaped)
	}
	for _, r := range []rune{
		'a', 'Z', '0', ' ', '"', '\\', '/', 'é', '中', '。', '…',
		'\u2028', '\u2029', // Zl / Zp: encoding/json escapes them, the helper does not
		'\uE000', '\uF8FF', '\U0001F600', '\U0010FFFF',
	} {
		in := "\"x" + string(r) + "y\""
		if got := escapeLogFormatChars(in); got != in {
			t.Errorf("rune %U: got %q, want the literal untouched %q", r, got, in)
		}
		// The same rune INSIDE a literal that does get escaped (a format rune
		// sits next to it, so the loop really runs): still raw.
		in = "\"x" + string(r) + "\u202Ey\""
		if got, want := escapeLogFormatChars(in), "\"x"+string(r)+"\\u202ey\""; got != want {
			t.Errorf("rune %U next to U+202E: got %q, want %q", r, got, want)
		}
	}
}

// writeRecorder records every Write call separately and has no locking of
// its own: it shows how many writes a verdict took and, under -race, whether
// the hook serialises concurrent writers.
type writeRecorder struct{ writes []string }

func (r *writeRecorder) Write(p []byte) (int, error) {
	r.writes = append(r.writes, string(p))
	return len(p), nil
}

// TestFrontendLeaseLogIsOneWritePerLine: every verdict reaches the writer
// as a single Write holding exactly one complete line — what keeps lines
// from interleaving on a pipe (PIPE_BUF) or in a non-thread-safe sink.
func TestFrontendLeaseLogIsOneWritePerLine(t *testing.T) {
	s, _ := leaseEnforceServer(t, "advisory")
	ext := startEnforceExtension(t)
	ext.connect(t, s)
	rec := &writeRecorder{}
	s.leaseLogW = rec
	other := leaseSessionCtx(s, "sess-A")
	leaseCall(t, s, other, "input_lease_acquire",
		map[string]any{"holder": "aws-sso", "purpose": "two words"})
	calls := []struct {
		ctx  context.Context
		tool string
	}{
		{leaseSessionCtx(s, "sess-B"), "switch_tab"},
		{nil, "new_tab"}, // session-less
		{leaseSessionCtx(s, "sess-C"), "navigate"},
	}
	for _, c := range calls {
		if _, err := callRegisteredTool(s, c.ctx, c.tool, enumArgs[c.tool]); err != nil {
			t.Fatalf("%s: %v", c.tool, err)
		}
	}
	if len(rec.writes) != len(calls) {
		t.Fatalf("%d Write calls for %d verdicts, want one per verdict: %q", len(rec.writes), len(calls), rec.writes)
	}
	for i, w := range rec.writes {
		if !strings.HasSuffix(w, "\n") || strings.Count(w, "\n") != 1 {
			t.Errorf("write %d is not one complete line: %q", i, w)
			continue
		}
		m, err := parseLeaseLogLine(strings.TrimSuffix(w, "\n"))
		if err != nil {
			t.Errorf("write %d does not parse: %v (%q)", i, err, w)
			continue
		}
		if m["tool"] != calls[i].tool || m["purpose"] != "two words" {
			t.Errorf("write %d = %v, want tool %s and the spaced purpose decoded", i, m, calls[i].tool)
		}
	}
}

// TestFrontendLeaseLogConcurrentVerdictsDoNotInterleave hammers the hook
// from many sessions at once into a recorder that is not safe for
// concurrent use: the hook's own serialisation must keep every Write one
// complete parseable line (and -race must stay clean).
func TestFrontendLeaseLogConcurrentVerdictsDoNotInterleave(t *testing.T) {
	s, _ := leaseEnforceServer(t, "advisory")
	ext := startEnforceExtension(t)
	ext.connect(t, s)
	rec := &writeRecorder{}
	s.leaseLogW = rec
	tools := s.MCPServer().ListTools()

	const workers, iters = 16, 8
	var (
		wg  sync.WaitGroup
		f   failureRecorder
		req = mcplib.CallToolRequest{Params: mcplib.CallToolParams{Name: "switch_tab", Arguments: map[string]any{"tab_id": float64(77)}}}
	)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			defer f.recoverPanic(w + 1)
			ctx := leaseSessionCtx(s, fmt.Sprintf("race-%d", w))
			for i := 0; i < iters; i++ {
				if res, err := tools["switch_tab"].Handler(ctx, req); err != nil {
					f.add("worker %d: %v", w, err)
					return
				} else if txt, ok := resultText(res); !ok || !strings.HasSuffix(txt, fmt.Sprintf(leaseWarnFormat, "switch_tab")) {
					f.add("worker %d iter %d: text %q", w, i, txt)
					return
				}
			}
		}(w)
	}
	joinGoroutines(t, &wg, "concurrent lease verdicts")
	f.report(t)

	if len(rec.writes) != workers*iters {
		t.Fatalf("%d Write calls for %d verdicts, want one per verdict", len(rec.writes), workers*iters)
	}
	sessions := map[string]int{}
	for i, w := range rec.writes {
		if !strings.HasSuffix(w, "\n") || strings.Count(w, "\n") != 1 {
			t.Errorf("write %d is not one complete line: %q", i, w)
			continue
		}
		m, err := parseLeaseLogLine(strings.TrimSuffix(w, "\n"))
		if err != nil {
			t.Errorf("write %d does not parse: %v (%q)", i, err, w)
			continue
		}
		sessions[m["session"]]++
	}
	if len(sessions) != workers {
		t.Errorf("%d distinct sessions logged, want %d", len(sessions), workers)
	}
}

// ---------------------------------------------------------------------------
// close_tab with tab_id 0 (audit)
// ---------------------------------------------------------------------------

// TestFrontendLeaseCloseTabZeroIsTheVisibleTab: the Extension closes the
// ACTIVE tab of the current window whenever it receives no tab id
// (extension/background.js handleCloseTab), and getActiveTabID forwards an
// explicit `tab_id: 0` verbatim — "close the current tab" is therefore a
// foreground change under §2.3 and must pass the hook for a non-holder in
// every mode. The verdict needs no round trip: tab 0 is visible by
// definition. Before the audit the gate compared 0 against the active tab
// id, judged it a background tab and let strict close the visible tab.
func TestFrontendLeaseCloseTabZeroIsTheVisibleTab(t *testing.T) {
	reqdWarn := fmt.Sprintf(leaseWarnFormat, "close_tab")
	reqdErr := fmt.Sprintf(leaseRejectReqdTemplate, "close_tab")
	notConnected := "Error: NO_EXTENSION_CONNECTED: Chrome Extension is not connected"
	cases := []struct {
		name        string
		mode        string
		identity    string // none | holder | other
		connected   bool
		wantText    string
		wantWire    string
		wantLogLine bool
	}{
		{"off/nobody", "off", "none", true, "Closed tab 0", "close_tab tab=0", false},
		{"off/holder", "off", "holder", true, "Closed tab 0", "close_tab tab=0", false},
		{"off/other holder", "off", "other", true, "Closed tab 0", "close_tab tab=0", false},
		{"off/extension down", "off", "none", false, notConnected, "", false},
		{"advisory/holder", "advisory", "holder", true, "Closed tab 0", "close_tab tab=0", false},
		{"advisory/nobody", "advisory", "none", true, "Closed tab 0\n\n" + reqdWarn, "close_tab tab=0", true},
		{"advisory/other holder", "advisory", "other", true, "Closed tab 0\n\n" + leaseWarnHeld, "close_tab tab=0", true},
		{"advisory/extension down", "advisory", "none", false, notConnected + "\n\n" + reqdWarn, "", true},
		{"strict/holder", "strict", "holder", true, "Closed tab 0", "close_tab tab=0", false},
		{"strict/nobody", "strict", "none", true, reqdErr, "", true},
		{"strict/other holder", "strict", "other", true, leaseRejectHeldFormat, "", true},
		{"strict/extension down", "strict", "none", false, reqdErr, "", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, logBuf := leaseEnforceServer(t, c.mode)
			var ext *enforceExtension
			if c.connected {
				ext = startEnforceExtension(t)
				ext.connect(t, s)
			}
			caller := leaseSessionCtx(s, "sess-B")
			if c.identity != "none" {
				holder := leaseSessionCtx(s, "sess-A")
				leaseCall(t, s, holder, "input_lease_acquire",
					map[string]any{"holder": "aws-sso", "purpose": "auth"})
				if c.identity == "holder" {
					caller = leaseSessionCtx(s, "sess-A")
				}
			}
			if ext != nil {
				ext.drain()
			}
			logBuf.Reset()
			res, err := callRegisteredTool(s, caller, "close_tab", map[string]any{"tab_id": float64(0)})
			if err != nil {
				t.Fatalf("close_tab: %v", err)
			}
			expectText(t, "close_tab", textOf(res), c.wantText)
			if ext != nil {
				if got := wireSummary(ext.collect()); got != c.wantWire {
					t.Errorf("wire = %q, want %q (no visibility round trip for tab 0, and no close_tab frame when rejected)", got, c.wantWire)
				}
			}
			lines := parseLeaseLog(t, logBuf.String())
			if !c.wantLogLine {
				if len(lines) != 0 {
					t.Errorf("%d [input_lease] lines, want 0: %v", len(lines), lines)
				}
				return
			}
			want := map[string]string{"mode": c.mode, "tool": "close_tab", "session": "sess-B", "expires_in_s": "120"}
			switch {
			case c.mode == "advisory":
				want["verdict"] = "warn"
			case c.identity == "none":
				want["verdict"] = "reject_required"
			default:
				want["verdict"] = "reject"
			}
			if c.identity == "none" {
				want["holder"], want["purpose"], want["expires_in_s"] = "", "", "0"
			} else {
				want["holder"], want["purpose"] = "aws-sso", "auth"
			}
			expectLogLine(t, "close_tab", lines, want)
		})
	}
}

// ---------------------------------------------------------------------------
// The CLI topology: a token-held, session-less lease (audit)
// ---------------------------------------------------------------------------

// TestFrontendLeaseCliHeldLeaseGatesMcpSessions is 44.3's real shape: a
// shell driver holds the lease through the CLI, i.e. under a lease_id token
// with NO MCP session identity (internal/lease: OwnerSession == ""). An MCP
// session that then calls a foreground tool is not the holder — the hook
// has no token to check, only the session — so it must meet the lease as
// somebody else's: LEASE_HELD in advisory (warning, executed) and in strict
// (rejected, nothing on the wire). The token itself keeps authorising
// renew / release / status for whoever presents it (P1 contract, unchanged).
func TestFrontendLeaseCliHeldLeaseGatesMcpSessions(t *testing.T) {
	const holder, purpose = "aws-sso-auth", "aws sso renew"
	for _, mode := range []string{"advisory", "strict"} {
		t.Run(mode, func(t *testing.T) {
			s, logBuf := leaseEnforceServer(t, mode)
			ext := startEnforceExtension(t)
			ext.connect(t, s)
			// Registered in-process, the way `lease exec` leaves it: no session.
			l, err := s.leases.Acquire(nil, holder, purpose, "", 300, 0)
			if err != nil {
				t.Fatalf("register the CLI lease: %v", err)
			}
			caller := leaseSessionCtx(s, "some-mcp-session")
			// The matrix's four calls, so the advisory rows can spell the
			// executed tool's own text from offTexts (minted ids 1001/1002).
			calls := []struct {
				tool string
				args map[string]any
			}{
				{"switch_tab", map[string]any{"tab_id": float64(77)}},
				{"navigate", map[string]any{"url": "https://matrix.example/"}},
				{"new_tab", map[string]any{"url": "https://matrix-new.example/"}},
				{"close_tab", map[string]any{"tab_id": float64(55)}},
			}
			for _, c := range calls {
				tool, args := c.tool, c.args
				ext.drain()
				logBuf.Reset()
				res, err := callRegisteredTool(s, caller, tool, args)
				if err != nil {
					t.Fatalf("%s: %v", tool, err)
				}
				held := fmt.Sprintf("holder=%s purpose=%s expires_in_s=300", holder, purpose)
				wantLog := map[string]string{
					"mode": mode, "tool": tool, "session": "some-mcp-session",
					"holder": holder, "purpose": purpose, "expires_in_s": "300",
				}
				switch mode {
				case "strict":
					expectText(t, tool+" rejection", textOf(res), "Error [LEASE_HELD]: "+held)
					wantWire := ""
					if tool == "close_tab" { // the visibility round trip that decides the hook applies
						wantWire = "list_tabs tab=0"
					}
					if got := wireSummary(ext.collect()); got != wantWire {
						t.Errorf("%s wire = %q, want %q (a CLI-held lease must stop the MCP session)", tool, got, wantWire)
					}
					wantLog["verdict"] = "reject"
				default:
					expectText(t, tool+" text", textOf(res), offTexts[tool]+"\n\nWarning [LEASE_HELD]: "+held)
					wantLog["verdict"] = "warn"
				}
				expectLogLine(t, mode+"/"+tool, parseLeaseLog(t, logBuf.String()), wantLog)
			}

			// A session-less caller is not the holder either: an empty
			// session never matches, even a session-less lease.
			logBuf.Reset()
			res, err := callRegisteredTool(s, nil, "switch_tab", map[string]any{"tab_id": float64(77)})
			if err != nil {
				t.Fatalf("switch_tab (session-less): %v", err)
			}
			held := fmt.Sprintf("holder=%s purpose=%s expires_in_s=300", holder, purpose)
			if mode == "strict" {
				expectText(t, "session-less switch_tab", textOf(res), "Error [LEASE_HELD]: "+held)
			} else {
				expectText(t, "session-less switch_tab", textOf(res), offTexts["switch_tab"]+"\n\nWarning [LEASE_HELD]: "+held)
			}
			lines := parseLeaseLog(t, logBuf.String())
			expectLogLine(t, "session-less", lines, map[string]string{"tool": "switch_tab", "session": ""})

			// The token still authorises the lease tools for its bearer.
			status := leaseCall(t, s, caller, "input_lease_status", map[string]any{"lease_id": l.ID})
			if !strings.Contains(status, `"owner_is_caller":true`) || !strings.Contains(status, `"holder":"`+holder+`"`) {
				t.Errorf("input_lease_status with the token = %q, want owner_is_caller true", status)
			}
			raw := logBuf.String()
			if len(parseLeaseLog(t, raw)) != 1 {
				t.Errorf("the lease tools must not log: %q", raw)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Expiry between two calls (audit)
// ---------------------------------------------------------------------------

// TestFrontendLeaseExpiryTurnsTheHolderIntoNobody: a lease that reaches
// its expiry between two foreground calls turns the former holder into
// "nobody holds" at the next call — lazy expiry happens inside the very
// Status read the hook makes — so the second call is LEASE_REQUIRED, not
// LEASE_HELD, with expires_in_s=0 in text and log.
func TestFrontendLeaseExpiryTurnsTheHolderIntoNobody(t *testing.T) {
	for _, mode := range []string{"advisory", "strict"} {
		t.Run(mode, func(t *testing.T) {
			s, logBuf := leaseEnforceServer(t, mode)
			clock := &fakeLeaseClock{t: leaseClockStart}
			freezeLeaseClock(s, clock.now)
			ext := startEnforceExtension(t)
			ext.connect(t, s)
			holder := leaseSessionCtx(s, "sess-A")
			leaseCall(t, s, holder, "input_lease_acquire",
				map[string]any{"holder": "aws-sso", "purpose": "auth", "ttl_s": float64(60)})

			clock.advance(59 * time.Second)
			logBuf.Reset()
			res, err := callRegisteredTool(s, holder, "switch_tab", map[string]any{"tab_id": float64(77)})
			if err != nil {
				t.Fatalf("switch_tab before expiry: %v", err)
			}
			expectText(t, "switch_tab before expiry", textOf(res), offTexts["switch_tab"])
			if lines := parseLeaseLog(t, logBuf.String()); len(lines) != 0 {
				t.Errorf("the holder logged %v, want nothing", lines)
			}

			clock.advance(time.Second) // now == ExpiresAt: expired (R3)
			logBuf.Reset()
			res, err = callRegisteredTool(s, holder, "switch_tab", map[string]any{"tab_id": float64(77)})
			if err != nil {
				t.Fatalf("switch_tab after expiry: %v", err)
			}
			reqdWarn := fmt.Sprintf(leaseWarnFormat, "switch_tab")
			reqdErr := fmt.Sprintf(leaseRejectReqdTemplate, "switch_tab")
			if mode == "strict" {
				expectText(t, "switch_tab after expiry", textOf(res), reqdErr)
			} else {
				expectText(t, "switch_tab after expiry", textOf(res), offTexts["switch_tab"]+"\n\n"+reqdWarn)
			}
			verdict := "warn"
			if mode == "strict" {
				verdict = "reject_required"
			}
			expectLogLine(t, "expired", parseLeaseLog(t, logBuf.String()), map[string]string{
				"mode": mode, "tool": "switch_tab", "session": "sess-A", "verdict": verdict,
				"holder": "", "purpose": "", "expires_in_s": "0",
			})
			status := leaseCall(t, s, holder, "input_lease_status", nil)
			if !strings.HasPrefix(status, `{"held":false`) {
				t.Errorf("input_lease_status after expiry = %q, want held false", status)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// off consults nothing (audit)
// ---------------------------------------------------------------------------

// TestFrontendLeaseOffReadsNoLeaseState pins the "off is byte-for-byte the
// pre-P2-4 behavior" claim one level deeper than texts and frames: under
// off no foreground tool READS the lease. Every internal/lease entry point
// consults the clock (lazy expiry), so a lease clock that counts its reads
// observes the read; a holder, a non-holder, a locked session and every
// close_tab shape must leave the counter untouched. The same probe on a
// strict server does see reads, so the probe is not blind.
func TestFrontendLeaseOffReadsNoLeaseState(t *testing.T) {
	shape := []struct {
		tool string
		args map[string]any
	}{
		{"switch_tab", map[string]any{"tab_id": float64(77)}},
		{"navigate", map[string]any{"url": "https://off.example/"}},
		{"new_tab", nil},
		{"close_tab", map[string]any{"tab_id": float64(55)}}, // the visible tab
		{"close_tab", map[string]any{"tab_id": float64(0)}},  // tab 0
		{"close_tab", nil}, // active-tab fallback
		{"list_tabs", nil}, // control: not a foreground tool either
	}
	run := func(t *testing.T, mode string) int {
		s, _ := leaseEnforceServer(t, mode)
		ext := startEnforceExtension(t)
		ext.connect(t, s)
		holder := leaseSessionCtx(s, "sess-A")
		leaseCall(t, s, holder, "input_lease_acquire", map[string]any{"holder": "aws-sso", "purpose": "auth"})
		// A second session under a tab lock, for the locked navigate branch.
		locked := leaseSessionCtx(s, "sess-L")
		if _, err := callRegisteredTool(s, locked, "lock_tab", map[string]any{"tab_id": float64(55)}); err != nil {
			t.Fatalf("lock_tab: %v", err)
		}
		reads := 0
		freezeLeaseClock(s, func() time.Time { reads++; return leaseClockStart })
		for _, c := range shape {
			for _, ctx := range []context.Context{holder, leaseSessionCtx(s, "sess-B"), locked, nil} {
				if _, err := callRegisteredTool(s, ctx, c.tool, c.args); err != nil {
					t.Fatalf("%s: %v", c.tool, err)
				}
			}
		}
		return reads
	}
	if reads := run(t, "off"); reads != 0 {
		t.Errorf("under off the foreground tools consulted the lease clock %d times, want 0 (off must not read the lease)", reads)
	}
	if reads := run(t, "strict"); reads == 0 {
		t.Error("the probe is blind: strict read the lease clock 0 times")
	}
}
