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
//   - TestFrontendLeaseLogLines — the [input_lease] line format, one line
//     per verdict, none for off / holder / pre-hook rejections.
//   - TestFrontendLeaseCallSites — the go/parser guard: exactly four
//     checkFrontendLease calls in non-test code, in the four handlers, with
//     handleNavigate's call after the locked branch and close_tab's call
//     behind the visibility/mode gate.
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
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	wslib "github.com/coder/websocket"

	"github.com/ety001/hermes-browser/internal/config"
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

// leaseLogLineRe is the documented log format (the comment on
// checkFrontendLease and §11.4's execution record are its source of truth).
var leaseLogLineRe = regexp.MustCompile(
	`^\[input_lease\] mode=([^ ]*) tool=([^ ]*) session=([^ ]*) verdict=([^ ]*) holder=([^ ]*) purpose=([^ ]*) expires_in_s=([0-9]+)$`)

func parseLeaseLog(t *testing.T, raw string) []map[string]string {
	t.Helper()
	var out []map[string]string
	if raw == "" {
		return out
	}
	for _, line := range strings.Split(strings.TrimSuffix(raw, "\n"), "\n") {
		m := leaseLogLineRe.FindStringSubmatch(line)
		if m == nil {
			t.Fatalf("[input_lease] log line does not match the documented format: %q", line)
		}
		out = append(out, map[string]string{
			"mode": m[1], "tool": m[2], "session": m[3], "verdict": m[4],
			"holder": m[5], "purpose": m[6], "expires_in_s": m[7],
		})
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

// TestFrontendLeaseCallSites guards the P2-4 wiring: in non-test code,
// checkFrontendLease is called from EXACTLY the four handlers — one call
// each, no fifth call site anywhere — with the structural placement pinned:
// handleSwitchTab / handleNewTab call it unconditionally at the top level
// (after their cheap pre-checks), handleNavigate's call sits AFTER the
// locked-branch `if locked != 0 { … }` block (the unlocked branch only), and
// handleCloseTab's call is nested behind the mode/visibility gate if.
func TestFrontendLeaseCallSites(t *testing.T) {
	// Repo root: this file lives at <root>/internal/mcp/.
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate this test file to find the repo root")
	}
	root := filepath.Dir(filepath.Dir(filepath.Dir(file)))

	fset := token.NewFileSet()
	var sites []leaseCallSite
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
		for _, decl := range f.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			if _, want := hookedHandlerNames[fd.Name.Name]; want {
				handlerDecls[fd.Name.Name] = fd
			}
			for _, stmt := range fd.Body.List {
				ast.Inspect(stmt, func(n ast.Node) bool {
					call, ok := n.(*ast.CallExpr)
					if !ok {
						return true
					}
					sel, ok := call.Fun.(*ast.SelectorExpr)
					if !ok || sel.Sel.Name != "checkFrontendLease" {
						return true
					}
					sites = append(sites, leaseCallSite{
						file:     rel,
						funcName: fd.Name.Name,
						line:     fset.Position(call.Pos()).Line,
						topStmt:  stmt,
						call:     call,
					})
					return true
				})
			}
		}
		return nil
	})
	if walkErr != nil {
		t.Fatalf("walk the repo: %v", walkErr)
	}

	if len(sites) != 4 {
		t.Fatalf("found %d checkFrontendLease call sites in non-test code (%v), want exactly 4",
			len(sites), sites)
	}

	byFunc := map[string][]leaseCallSite{}
	for _, cs := range sites {
		byFunc[cs.funcName] = append(byFunc[cs.funcName], cs)
	}
	for _, fn := range []string{"handleSwitchTab", "handleNewTab", "handleNavigate", "handleCloseTab"} {
		if len(byFunc[fn]) != 1 {
			t.Errorf("%s has %d checkFrontendLease call sites, want exactly 1", fn, len(byFunc[fn]))
		}
	}
	for fn := range byFunc {
		switch fn {
		case "handleSwitchTab", "handleNewTab", "handleNavigate", "handleCloseTab":
		default:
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
	// assignment itself.
	for _, cs := range byFunc["handleCloseTab"] {
		if _, isIf := cs.topStmt.(*ast.IfStmt); !isIf {
			t.Errorf("handleCloseTab: the checkFrontendLease call must be nested behind the mode/visibility gate if (top statement is %T at %s:%d)",
				cs.topStmt, cs.file, cs.line)
		}
	}
}

// hookedHandlerNames are the four handlers the guard expects to hold the
// hook's four call sites.
var hookedHandlerNames = map[string]bool{
	"handleSwitchTab": true, "handleNewTab": true, "handleNavigate": true, "handleCloseTab": true,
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
