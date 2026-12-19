// P2-5 audit additions (docs/PLAN-INPUT-LEASE.md §11.4): the parts of §2.3 /
// §3.6 / §3.2 / §3.3 the first cut of the e2e layer left unexercised on the
// real transport —
//
//   - the rejection set is exactly §2.3: every registered tool classified,
//     the six foreground forms rejected in strict and warned in advisory for
//     a non-holder, and the non-foreground FORMS of the same tools (a locked
//     navigate, a locked new_tab, close_tab of a background tab) left alone;
//   - the remaining session-scoped tab-state paths: unlock_tab, navigate and
//     new_tab reading only their own session's lock, the tab-less lock_tab,
//     new_tab's last tab;
//   - the CLI faces of "held", "not owner", "stale token" and "renew while
//     the command runs".
//
// Same rig as e2e_lease_test.go: real mcp-go server behind the production
// Streamable HTTP wiring, real MCP client sessions, the fake extension on the
// real WS client/hub path, the real CLI (cli.Run full path).
package mcp_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	mcpclient "github.com/mark3labs/mcp-go/client"
	mcplib "github.com/mark3labs/mcp-go/mcp"
)

// lockText / unlockText are the lock tools' success texts.
func lockText(id int) string {
	return fmt.Sprintf("Tab locked: %d. All operations are now confined to this tab. new_tab is disabled; navigate loads URLs inside it.", id)
}

func unlockText(id int) string {
	return fmt.Sprintf("Tab unlocked (was %d). navigate opens new tabs again.", id)
}

// e2eRegisteredTools returns the tool names the server really registered,
// read over the wire (tools/list), sorted.
func e2eRegisteredTools(t *testing.T, c *mcpclient.Client) []string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res, err := c.ListTools(ctx, mcplib.ListToolsRequest{})
	if err != nil {
		t.Fatalf("tools/list: %v", err)
	}
	names := make([]string, 0, len(res.Tools))
	for _, tool := range res.Tools {
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	return names
}

// e2eFGForm is one FOREGROUND form of §2.3 — a call that must pass the
// input-lease hook — with what it looks like on the wire in each case:
//
//	offFrames     the hook does not apply: mode off, or the caller holds the
//	              lease (byte-identical to off, no extra round trip)
//	strictFrames  strict, non-holder: rejected — no command of the tool
//	              itself; only close_tab's own target resolution / visibility
//	              query may show
//	advFrames     advisory, non-holder: executed
//
// text is the executed tool text (exact, or a prefix when prefix is set).
//
// Order matters inside one session: new_tab and navigate remember their tab
// as the session's last tab, which a later tab-less close_tab would resolve
// to — so the close_tab forms come first.
type e2eFGForm struct {
	name         string
	tool         string
	args         map[string]any
	offFrames    []string
	strictFrames []string
	advFrames    []string
	text         string
	prefix       bool
}

func e2eFGForms() []e2eFGForm {
	return []e2eFGForm{
		{"switch_tab", "switch_tab", map[string]any{"tab_id": float64(77)},
			[]string{"switch_tab tab=77"}, nil, []string{"switch_tab tab=77"},
			switchTabOffText, false},
		// tab_id 0 IS the visible tab: closed by definition, no round trip.
		{"close_tab tab_id=0", "close_tab", map[string]any{"tab_id": float64(0)},
			[]string{"close_tab tab=0"}, nil, []string{"close_tab tab=0"},
			"Closed tab 0", false},
		// No tab_id: the target resolves to the active tab (one list_tabs),
		// then the visibility query (one more list_tabs) for a non-holder.
		{"close_tab {}", "close_tab", nil,
			[]string{"list_tabs tab=0", "close_tab tab=55"},
			[]string{"list_tabs tab=0", "list_tabs tab=0"},
			[]string{"list_tabs tab=0", "list_tabs tab=0", "close_tab tab=55"},
			"Closed tab 55", false},
		// Explicit visible tab: one visibility query for a non-holder, none
		// for a holder (its wire stays byte-identical to off).
		{"close_tab tab_id=55", "close_tab", map[string]any{"tab_id": float64(55)},
			[]string{"close_tab tab=55"},
			[]string{"list_tabs tab=0"},
			[]string{"list_tabs tab=0", "close_tab tab=55"},
			"Closed tab 55", false},
		{"new_tab", "new_tab", nil,
			[]string{"new_tab tab=0"}, nil, []string{"new_tab tab=0"},
			"New tab: map[", true},
		{"navigate", "navigate", map[string]any{"url": "https://fg.example/"},
			[]string{"new_tab tab=0"}, nil, []string{"new_tab tab=0"},
			"Navigated to https://fg.example/ (new tab ", true},
	}
}

// e2eNonFGForm is a form of a foreground tool that §2.3 classifies as a
// background channel op and the hook must never see: navigate inside the
// session's lock, new_tab under a lock (rejected by the lock, not by the
// lease), close_tab of a background tab. frames is the wire in strict for a
// non-holder — close_tab's one list_tabs is the visibility query that
// DECIDED "background" (the check's own round trip; the tool itself is not
// rejected and nothing is logged).
type e2eNonFGForm struct {
	name   string
	tool   string
	args   map[string]any
	lock   bool // lock tab 33 for the caller first, unlock afterwards
	text   string
	frames []string
}

func e2eNonFGForms() []e2eNonFGForm {
	return []e2eNonFGForm{
		{"navigate under a lock", "navigate", map[string]any{"url": "https://locked.example/"}, true,
			"Navigated to  (locked tab 33)\nTitle: ", []string{"navigate tab=33"}},
		{"new_tab under a lock", "new_tab", nil, true,
			"Error [TAB_LOCKED]: Tab lock is active (tab 33). new_tab is disabled — use navigate to load a URL inside the locked tab, or call unlock_tab first.",
			nil},
		{"close_tab of a background tab", "close_tab", map[string]any{"tab_id": float64(77)}, false,
			"Closed tab 77", []string{"list_tabs tab=0", "close_tab tab=77"}},
	}
}

// e2eClassifiedTools is the set of registered tools this layer classifies:
// the non-foreground matrix (e2eNonForegroundTools), the lease tools, and the
// foreground tools in both of their forms.
func e2eClassifiedTools() []string {
	set := map[string]bool{}
	for _, tc := range e2eNonForegroundTools() {
		set[tc.tool] = true
	}
	for _, tool := range []string{"input_lease_acquire", "input_lease_renew", "input_lease_release", "input_lease_status"} {
		set[tool] = true
	}
	for _, f := range e2eFGForms() {
		set[f.tool] = true
	}
	for _, f := range e2eNonFGForms() {
		set[f.tool] = true
	}
	names := make([]string, 0, len(set))
	for n := range set {
		names = append(names, n)
	}
	slices.Sort(names)
	return names
}

// TestE2EStrictRejectionSetIsExactlySection23 is the e2e half of I6 ("the
// rejection set is exactly §2.3's enumeration") and of I1:
//
//   - every registered tool (tools/list, over the wire) has a place in this
//     layer's tables, so a new tool cannot ship unclassified;
//   - in strict, the six foreground forms are rejected for a non-holder —
//     nobody holds and someone else holds alike — with the §3.6 text, no
//     command of the tool on the wire, and exactly one [input_lease] line
//     naming the tool, the caller's session and the verdict the client saw;
//   - the non-foreground forms of the same tools (locked navigate, locked
//     new_tab, background close_tab) execute for that non-holder and log
//     nothing;
//   - the holder's foreground calls are byte-for-byte off: the off text, the
//     off wire (no visibility round trip), no log line.
func TestE2EStrictRejectionSetIsExactlySection23(t *testing.T) {
	st := newLeaseStack(t, "strict")
	client := newMCPSession(t, st, "e2e-set-caller")
	holder := newMCPSession(t, st, "e2e-set-holder")
	logC := captureServerStderr(t)

	// (0) Enumeration: the registered tool set is exactly the classified one.
	if got, want := e2eRegisteredTools(t, client), e2eClassifiedTools(); !slices.Equal(got, want) {
		missing, extra := []string{}, []string{}
		for _, n := range got {
			if !slices.Contains(want, n) {
				missing = append(missing, n) // registered but unclassified
			}
		}
		for _, n := range want {
			if !slices.Contains(got, n) {
				extra = append(extra, n) // classified but not registered
			}
		}
		t.Fatalf("registered tools %v vs classified %v: unclassified %v, stale %v", got, want, missing, extra)
	}

	// (1) A non-holder: nobody holds, then someone else holds.
	for _, identity := range []string{"nobody-holds", "other-holds"} {
		if identity == "other-holds" {
			e2eJSON(t, e2eCall(t, holder, "input_lease_acquire", map[string]any{"holder": "aws-sso", "purpose": "auth"}))
		} else {
			// The lease tools are "the lease itself" (§2.3), never hooked:
			// with nobody holding, a non-holder takes, renews and releases
			// the lease in strict mode without one verdict line.
			logLen := len(leaseLogLines(t, logC))
			acq := e2eJSON(t, e2eCall(t, client, "input_lease_acquire", map[string]any{"holder": "nobody-else"}))
			if acq["holder"] != "nobody-else" {
				t.Fatalf("a non-holder's acquire in strict = %v, want success", acq)
			}
			e2eJSON(t, e2eCall(t, client, "input_lease_renew", nil))
			if got := e2eJSON(t, e2eCall(t, client, "input_lease_release", nil)); got["released"] != true {
				t.Fatalf("release = %v, want released:true", got)
			}
			if got := len(leaseLogLines(t, logC)); got != logLen {
				t.Errorf("the lease tools logged %d line(s), want none", got-logLen)
			}
		}
		for _, f := range e2eFGForms() {
			before := st.ext.frameCount()
			logLen := len(leaseLogLines(t, logC))
			text := e2eText(t, e2eCall(t, client, f.tool, f.args))
			wantLine := e2eLogWant{"strict", f.tool, "", "reject_required", "", "", 0, 0}
			if identity == "nobody-holds" {
				if want := leaseRequiredText("Error", f.tool); text != want {
					t.Errorf("[%s] %s = %q, want %q", identity, f.name, text, want)
				}
			} else {
				holderName, purpose, expires := e2eHeldFields(t, identity+" "+f.name, text, "Error")
				if holderName != "aws-sso" || purpose != "auth" || expires <= 0 || expires > 120 {
					t.Errorf("[%s] %s = %q, holder=%q purpose=%q expires_in_s=%d, want aws-sso / auth / 1..120", identity, f.name, text, holderName, purpose, expires)
				}
				wantLine.verdict, wantLine.holder, wantLine.purpose = "reject", "aws-sso", "auth"
				wantLine.expiresMin, wantLine.expiresMax = 1, 120
			}
			assertWire(t, identity+" "+f.name, st.ext.framesSince(before), f.strictFrames...)
			lines := leaseLogLines(t, logC)
			if len(lines) != logLen+1 {
				t.Fatalf("[%s] %s: %d new [input_lease] lines, want exactly 1 (%v)", identity, f.name, len(lines)-logLen, lines)
			}
			wantLine.session = st.onlySessionOf(t, f.tool, identity+" "+f.name)
			assertLeaseLogLine(t, logLen, lines[logLen], wantLine)
		}
		// The non-foreground forms of the same tools: executed, unlogged.
		for _, f := range e2eNonFGForms() {
			if f.lock {
				if got, want := e2eText(t, e2eCall(t, client, "lock_tab", map[string]any{"tab_id": float64(33)})), lockText(33); got != want {
					t.Fatalf("[%s] lock_tab = %q, want %q", identity, got, want)
				}
			}
			before := st.ext.frameCount()
			logLen := len(leaseLogLines(t, logC))
			text := e2eText(t, e2eCall(t, client, f.tool, f.args))
			if text != f.text {
				t.Errorf("[%s] %s = %q, want %q (not a lease verdict)", identity, f.name, text, f.text)
			}
			assertWire(t, identity+" "+f.name, st.ext.framesSince(before), f.frames...)
			if got := len(leaseLogLines(t, logC)); got != logLen {
				t.Errorf("[%s] %s logged %d line(s), want none — the hook must never see it", identity, f.name, got-logLen)
			}
			if f.lock {
				if got, want := e2eText(t, e2eCall(t, client, "unlock_tab", nil)), unlockText(33); got != want {
					t.Fatalf("[%s] unlock_tab = %q, want %q", identity, got, want)
				}
			}
		}
		if identity == "other-holds" {
			e2eJSON(t, e2eCall(t, holder, "input_lease_release", nil))
		}
	}
	// Twelve rejections, one line each, all under the caller's session —
	// never the holder's. Two acquires rode on two sessions (the caller's
	// lease-tools probe and the holder's); the one that is not the caller's
	// is the holder's.
	callerID := st.onlySessionOf(t, "switch_tab", "the caller's rejected switch_tab calls")
	// The caller's lease-tools probe and the holder's acquire/release each
	// rode on their own session (the holder never renewed).
	for _, tool := range []string{"input_lease_acquire", "input_lease_release"} {
		if ids := st.sessionIDsOf(tool); len(ids) != 2 || ids[""] || !ids[callerID] {
			t.Errorf("%s rode on sessions %v, want the caller's %q and the holder's", tool, ids, callerID)
		}
	}
	if ids := st.sessionIDsOf("input_lease_renew"); len(ids) != 1 || ids[""] {
		t.Errorf("input_lease_renew rode on sessions %v, want only the caller's %q", ids, callerID)
	}
	ids := st.sessionIDsOf("input_lease_acquire")
	delete(ids, callerID)
	holderID := ""
	for id := range ids {
		holderID = id
	}
	if holderID == "" {
		t.Fatalf("the holder's acquire session was not observed (ids %v)", st.sessionIDsOf("input_lease_acquire"))
	}
	if lines := leaseLogLines(t, logC); len(lines) != 12 {
		t.Errorf("the two non-holder passes logged %d lines, want 12", len(lines))
	}
	for i, line := range leaseLogLines(t, logC) {
		if line["session"] != callerID {
			t.Errorf("log line %d names session %q, want the caller's %q", i, line["session"], callerID)
		}
	}

	// (2) The holder: every foreground form passes byte-for-byte like off.
	e2eJSON(t, e2eCall(t, holder, "input_lease_acquire", map[string]any{"holder": "aws-sso", "purpose": "auth"}))
	for _, f := range e2eFGForms() {
		before := st.ext.frameCount()
		logLen := len(leaseLogLines(t, logC))
		text := e2eText(t, e2eCall(t, holder, f.tool, f.args))
		ok := strings.HasPrefix(text, f.text)
		if !f.prefix {
			ok = text == f.text
		}
		if !ok {
			t.Errorf("[holder] %s = %q, want the off text %q", f.name, text, f.text)
		}
		assertWire(t, "holder "+f.name, st.ext.framesSince(before), f.offFrames...)
		if got := len(leaseLogLines(t, logC)); got != logLen {
			t.Errorf("[holder] %s logged %d line(s), want none", f.name, got-logLen)
		}
	}
	e2eJSON(t, e2eCall(t, holder, "input_lease_release", nil))
	// The holder's foreground calls really came from the holder's session.
	for _, tool := range []string{"switch_tab", "close_tab", "new_tab", "navigate"} {
		if ids := st.sessionIDsOf(tool); len(ids) != 2 || !ids[holderID] || !ids[callerID] {
			t.Errorf("%s rode on sessions %v, want exactly the caller's %q and the holder's %q", tool, ids, callerID, holderID)
		}
	}
	logC.stop()
}

// TestE2EAdvisoryWarnsOnEveryForegroundTool: in advisory, every foreground
// form of §2.3 EXECUTES for a non-holder — nobody holds and someone else
// holds alike — with the tool's own text byte-for-byte first, the warning
// after a blank line at the end, and exactly one warn line on the server's
// stderr naming the tool and the caller's session.
func TestE2EAdvisoryWarnsOnEveryForegroundTool(t *testing.T) {
	for _, identity := range []string{"nobody-holds", "other-holds"} {
		for _, f := range e2eFGForms() {
			t.Run(identity+"/"+f.name, func(t *testing.T) {
				st := newLeaseStack(t, "advisory")
				client := newMCPSession(t, st, "e2e-adv-"+f.tool)
				logC := captureServerStderr(t)
				if identity == "other-holds" {
					holder := newMCPSession(t, st, "e2e-adv-holder-"+f.tool)
					e2eJSON(t, e2eCall(t, holder, "input_lease_acquire", map[string]any{"holder": "aws-sso", "purpose": "auth"}))
				}

				before := st.ext.frameCount()
				text := e2eText(t, e2eCall(t, client, f.tool, f.args))
				// The warning rides at the very end, after exactly one blank
				// line; everything before it is the tool's own text.
				sep := strings.LastIndex(text, "\n\n")
				if sep < 0 || sep != strings.Index(text, "\n\n") || sep == 0 {
					t.Fatalf("%s = %q, want the tool's own text, one blank line, then the warning", f.name, text)
				}
				toolText, warn := text[:sep], text[sep+2:]
				if !strings.HasPrefix(toolText, f.text) {
					t.Fatalf("%s = %q, want the tool's own text %q first", f.name, text, f.text)
				}
				wantLine := e2eLogWant{"advisory", f.tool, "", "warn", "", "", 0, 0}
				if identity == "nobody-holds" {
					if want := leaseRequiredText("Warning", f.tool); warn != want {
						t.Errorf("%s: warning = %q, want %q", f.name, warn, want)
					}
				} else {
					holderName, purpose, expires := e2eHeldFields(t, f.name, warn, "Warning")
					if holderName != "aws-sso" || purpose != "auth" || expires <= 0 || expires > 120 {
						t.Errorf("%s: warning names holder=%q purpose=%q expires_in_s=%d, want aws-sso / auth / 1..120", f.name, holderName, purpose, expires)
					}
					wantLine.holder, wantLine.purpose = "aws-sso", "auth"
					wantLine.expiresMin, wantLine.expiresMax = 1, 120
				}
				assertWire(t, f.name, st.ext.framesSince(before), f.advFrames...)
				lines := leaseLogLines(t, logC)
				if len(lines) != 1 {
					t.Fatalf("%s: %d [input_lease] lines, want exactly 1 (%v)", f.name, len(lines), lines)
				}
				wantLine.session = st.onlySessionOf(t, f.tool, f.name)
				assertLeaseLogLine(t, 0, lines[0], wantLine)
				// The warned caller and the holder were two real sessions.
				st.assertDistinctSessions(t, f.tool, 1)
				if identity == "other-holds" {
					if ids := st.sessionIDsOf("input_lease_acquire"); len(ids) != 1 || ids[""] || ids[wantLine.session] {
						t.Fatalf("the holder's acquire rode on sessions %v while the warned caller's %s rode on %q: holder and caller must be different sessions", ids, f.tool, wantLine.session)
					}
				}
				logC.stop()
			})
		}
	}
}

// TestE2ELockAndLastTabAreSessionScoped completes the wire-level proof that
// the tab lock and the last tab are per session (P2-2's B4): the paths the
// first two scenarios left alone — unlock_tab clearing only its own session,
// navigate / new_tab reading only their own session's lock, the tab-less
// lock_tab landing in the calling session, and new_tab's last tab.
func TestE2ELockAndLastTabAreSessionScoped(t *testing.T) {
	t.Run("unlock clears only its own session", func(t *testing.T) {
		st := newLeaseStack(t, "off")
		a := newMCPSession(t, st, "e2e-iso-unlock-A")
		b := newMCPSession(t, st, "e2e-iso-unlock-B")
		e2eCall(t, a, "lock_tab", map[string]any{"tab_id": float64(11)})
		e2eCall(t, b, "lock_tab", map[string]any{"tab_id": float64(22)})

		before := st.ext.frameCount()
		if got, want := e2eText(t, e2eCall(t, a, "unlock_tab", nil)), unlockText(11); got != want {
			t.Fatalf("A unlock_tab = %q, want %q", got, want)
		}
		assertWire(t, "unlock_tab", st.ext.framesSince(before)) // no frame: the lock is server-side

		// B is still confined to its own tab; A is free again.
		before = st.ext.frameCount()
		if got, want := e2eText(t, e2eCall(t, b, "get_content", nil)), "e2e content of tab 22"; got != want {
			t.Errorf("B's get_content after A's unlock = %q, want %q (B's lock must survive)", got, want)
		}
		assertWire(t, "B get_content", st.ext.framesSince(before), "get_content tab=22")
		before = st.ext.frameCount()
		if got, want := e2eText(t, e2eCall(t, a, "get_content", nil)), "e2e content of tab 55"; got != want {
			t.Errorf("A's get_content after its unlock = %q, want %q (active-tab fallback)", got, want)
		}
		assertWire(t, "A get_content", st.ext.framesSince(before), "list_tabs tab=0", "get_content tab=55")
		st.assertDistinctSessions(t, "lock_tab", 2)
		st.assertDistinctSessions(t, "get_content", 2)
	})

	t.Run("navigate reads only its own session's lock", func(t *testing.T) {
		st := newLeaseStack(t, "off")
		a := newMCPSession(t, st, "e2e-iso-nav-A")
		b := newMCPSession(t, st, "e2e-iso-nav-B")
		e2eCall(t, a, "lock_tab", map[string]any{"tab_id": float64(11)})

		// B has no lock: its navigate opens a NEW tab, it does not load
		// inside A's locked tab.
		before := st.ext.frameCount()
		if got := e2eText(t, e2eCall(t, b, "navigate", map[string]any{"url": "https://b.example/"})); !strings.HasPrefix(got, "Navigated to https://b.example/ (new tab ") {
			t.Fatalf("B's navigate = %q, want a new tab", got)
		}
		assertWire(t, "B navigate", st.ext.framesSince(before), "new_tab tab=0")

		// A's navigate loads inside A's lock.
		before = st.ext.frameCount()
		if got, want := e2eText(t, e2eCall(t, a, "navigate", map[string]any{"url": "https://a.example/"})), "Navigated to  (locked tab 11)\nTitle: "; got != want {
			t.Errorf("A's navigate = %q, want %q", got, want)
		}
		assertWire(t, "A navigate", st.ext.framesSince(before), "navigate tab=11")
		st.assertDistinctSessions(t, "navigate", 2)
	})

	t.Run("new_tab reads only its own session's lock", func(t *testing.T) {
		st := newLeaseStack(t, "off")
		a := newMCPSession(t, st, "e2e-iso-newtab-A")
		b := newMCPSession(t, st, "e2e-iso-newtab-B")
		e2eCall(t, a, "lock_tab", map[string]any{"tab_id": float64(11)})

		before := st.ext.frameCount()
		if got, want := e2eText(t, e2eCall(t, a, "new_tab", nil)),
			"Error [TAB_LOCKED]: Tab lock is active (tab 11). new_tab is disabled — use navigate to load a URL inside the locked tab, or call unlock_tab first."; got != want {
			t.Errorf("A's new_tab under its lock = %q, want %q", got, want)
		}
		assertWire(t, "A new_tab", st.ext.framesSince(before))

		// B is not locked by A: its new_tab opens a tab.
		before = st.ext.frameCount()
		if got := e2eText(t, e2eCall(t, b, "new_tab", nil)); !strings.HasPrefix(got, "New tab: map[") {
			t.Fatalf("B's new_tab = %q, want a new tab (A's lock must not reject it)", got)
		}
		assertWire(t, "B new_tab", st.ext.framesSince(before), "new_tab tab=0")
		st.assertDistinctSessions(t, "new_tab", 2)
	})

	t.Run("tab-less lock_tab lands in the calling session", func(t *testing.T) {
		st := newLeaseStack(t, "off")
		a := newMCPSession(t, st, "e2e-iso-tabless-A")
		b := newMCPSession(t, st, "e2e-iso-tabless-B")
		if got, want := e2eText(t, e2eCall(t, a, "lock_tab", nil)),
			"Tab locked: 55 (Visible — https://visible.example/). All operations are now confined to this tab. new_tab is disabled; navigate loads URLs inside it."; got != want {
			t.Fatalf("A's tab-less lock_tab = %q, want %q", got, want)
		}
		// Somebody else changes the active tab.
		mintedOf := e2eText(t, e2eCall(t, b, "navigate", map[string]any{"url": "https://b.example/"}))
		if !strings.Contains(mintedOf, "(new tab 1001)") {
			t.Fatalf("B's navigate = %q, want new tab 1001", mintedOf)
		}
		// A stays pinned to the tab it locked — 55, not the new active one.
		before := st.ext.frameCount()
		if got, want := e2eText(t, e2eCall(t, a, "get_content", nil)), "e2e content of tab 55"; got != want {
			t.Errorf("A's get_content after B navigated = %q, want %q (A's lock is A's own)", got, want)
		}
		assertWire(t, "A get_content", st.ext.framesSince(before), "get_content tab=55")
		// The lock and the navigate that moved the active tab came from two
		// real sessions.
		lockSession := st.onlySessionOf(t, "lock_tab", "A's tab-less lock_tab")
		navSession := st.onlySessionOf(t, "navigate", "B's navigate")
		if lockSession == navSession {
			t.Fatalf("A's tab-less lock_tab and B's navigate rode on the same session %q", lockSession)
		}
	})

	t.Run("new_tab's last tab is session-scoped", func(t *testing.T) {
		st := newLeaseStack(t, "off")
		a := newMCPSession(t, st, "e2e-iso-last-A")
		b := newMCPSession(t, st, "e2e-iso-last-B")
		// A then B each open a tab: B's is the active one now.
		if got := e2eText(t, e2eCall(t, a, "new_tab", nil)); !strings.Contains(got, "tab_id:1001 ") {
			t.Fatalf("A's new_tab = %q, want tab 1001", got)
		}
		if got := e2eText(t, e2eCall(t, b, "new_tab", nil)); !strings.Contains(got, "tab_id:1002 ") {
			t.Fatalf("B's new_tab = %q, want tab 1002", got)
		}
		// Each session's next tab-less read hits its OWN new tab — not the
		// other's, and not the (shared) active tab either.
		before := st.ext.frameCount()
		if got, want := e2eText(t, e2eCall(t, a, "get_content", nil)), "e2e content of tab 1001"; got != want {
			t.Errorf("A's get_content = %q, want %q (A's own last tab)", got, want)
		}
		assertWire(t, "A get_content", st.ext.framesSince(before), "get_content tab=1001")
		before = st.ext.frameCount()
		if got, want := e2eText(t, e2eCall(t, b, "get_content", nil)), "e2e content of tab 1002"; got != want {
			t.Errorf("B's get_content = %q, want %q (B's own last tab)", got, want)
		}
		assertWire(t, "B get_content", st.ext.framesSince(before), "get_content tab=1002")
		st.assertDistinctSessions(t, "new_tab", 2)
		st.assertDistinctSessions(t, "get_content", 2)
	})
}

// TestE2ECLILeaseEdges covers, over the real transport, the CLI faces the
// mixed and pure flows did not reach:
//
//   - exec while ANOTHER holder holds the lease: exit 75, the server's
//     LEASE_HELD text verbatim, the command does not run, no token file;
//   - release by a non-owner — by a stale token FILE and by an explicit
//     wrong --lease-id: refused (exit 1), the lease is intact, and a stale
//     file is dropped (it could never work again);
//   - exec on a stale token file: the dead token is forgotten (file gone),
//     exec then tries to acquire, is held off (75) and runs nothing;
//   - exec's renewal WHILE the command runs (§3.3).
func TestE2ECLILeaseEdges(t *testing.T) {
	e2eHome(t)

	t.Run("exec while another holder holds the lease", func(t *testing.T) {
		st := newLeaseStack(t, "strict")
		res := st.runCLI(t, "acquire", "--holder", "owner-exec", "--purpose", "cli run")
		if res.code != 0 {
			t.Fatalf("CLI acquire = exit %d, stderr %q", res.code, res.stderr)
		}
		res = st.runCLI(t, "exec", "--holder", "bystander-exec", "--", "sh", "-c", "echo E2E_BYSTANDER_RAN")
		if res.code != 75 {
			t.Errorf("exec against a held lease = exit %d, want 75 (stdout %q, stderr %q)", res.code, res.stdout, res.stderr)
		}
		if res.stdout != "" {
			t.Errorf("exec against a held lease printed %q, want nothing — the command must not run", res.stdout)
		}
		holder, purpose, expires := e2eHeldFields(t, "exec's stderr", strings.TrimSuffix(res.stderr, "\n"), "Error")
		if holder != "owner-exec" || purpose != "cli run" || expires <= 0 || expires > 120 {
			t.Errorf("exec's stderr names holder=%q purpose=%q expires_in_s=%d, want owner-exec / cli run / 1..120", holder, purpose, expires)
		}
		if tokenFileExists(t, tokenFileFor(t, "bystander-exec")) {
			t.Error("a refused exec wrote a token file for the bystander")
		}
		// The owner's lease is untouched.
		probe := newMCPSession(t, st, "e2e-cli-edges-probe")
		stt := e2eJSON(t, e2eCall(t, probe, "input_lease_status", nil))
		if stt["held"] != true || stt["holder"] != "owner-exec" || stt["owner_is_caller"] != false {
			t.Errorf("status after the bystander's exec = %v, want still held by owner-exec", stt)
		}
		// Two CLI invocations, two acquire attempts: two sessions of their
		// own, neither of them the probe's.
		probeSession := st.onlySessionOf(t, "input_lease_status", "the probe's status")
		if ids := st.sessionIDsOf("input_lease_acquire"); len(ids) != 2 || ids[""] || ids[probeSession] {
			t.Errorf("the acquires rode on sessions %v, want two CLI sessions distinct from the probe's %q", ids, probeSession)
		}
		if res = st.runCLI(t, "release", "--holder", "owner-exec"); res.code != 0 {
			t.Fatalf("CLI release = exit %d, stderr %q", res.code, res.stderr)
		}
	})

	t.Run("release by a non-owner", func(t *testing.T) {
		st := newLeaseStack(t, "strict")
		owner := newMCPSession(t, st, "e2e-cli-edges-owner")

		// A lease ghost once held BY TOKEN: an MCP session registered it
		// under ghost's name, the CLI adopted the lease_id (ghost's token
		// file exists), and the session then released it — the file is
		// stale from here on.
		acq := e2eJSON(t, e2eCall(t, owner, "input_lease_acquire",
			map[string]any{"holder": "ghost-rel", "purpose": "handover"}))
		ghostToken, _ := acq["lease_id"].(string)
		if ghostToken == "" {
			t.Fatalf("acquire returned no lease_id: %v", acq)
		}
		res := st.runCLI(t, "adopt", "--holder", "ghost-rel", "--lease-id", ghostToken)
		if res.code != 0 {
			t.Fatalf("CLI adopt = exit %d, stderr %q", res.code, res.stderr)
		}
		adoptSession := st.onlySessionOf(t, "input_lease_status", "ghost's adopt")
		if raw, err := os.ReadFile(tokenFileFor(t, "ghost-rel")); err != nil || string(raw) != ghostToken {
			t.Fatalf("ghost's token file after adopt = %q (err %v), want the adopted lease_id", raw, err)
		}
		e2eJSON(t, e2eCall(t, owner, "input_lease_release", nil))

		// Someone else holds the lease now.
		e2eJSON(t, e2eCall(t, owner, "input_lease_acquire",
			map[string]any{"holder": "owner-rel", "purpose": "p"}))
		ownerSession := st.onlySessionOf(t, "input_lease_acquire", "the owner's acquires")

		// ghost's release by its stale FILE: refused, nothing on stdout, and
		// the stale file is dropped — a token that cannot ever work again
		// only delays the next acquire.
		res = st.runCLI(t, "release", "--holder", "ghost-rel")
		if want := "Error [LEASE_NOT_OWNER]: lease is held by owner-rel\n"; res.code != 1 || res.stderr != want {
			t.Errorf("release by a non-owner (stale token file) = exit %d, stderr %q, want exit 1 and %q", res.code, res.stderr, want)
		}
		if res.stdout != "" {
			t.Errorf("release by a non-owner printed %q, want nothing", res.stdout)
		}
		if tokenFileExists(t, tokenFileFor(t, "ghost-rel")) {
			t.Error("a refused release left the stale token file behind — the next exec would renew a corpse")
		}

		// And by an explicit wrong --lease-id: refused the same way; no
		// token file appears under the name.
		res = st.runCLI(t, "release", "--holder", "ghost-rel", "--lease-id", "0123456789abcdef0123456789abcdef")
		if want := "Error [LEASE_NOT_OWNER]: lease is held by owner-rel\n"; res.code != 1 || res.stderr != want {
			t.Errorf("release with a wrong --lease-id = exit %d, stderr %q, want exit 1 and %q", res.code, res.stderr, want)
		}
		if res.stdout != "" || tokenFileExists(t, tokenFileFor(t, "ghost-rel")) {
			t.Errorf("release with a wrong --lease-id: stdout %q, token file present %v; want neither", res.stdout, tokenFileExists(t, tokenFileFor(t, "ghost-rel")))
		}

		// The owner's lease is untouched by both refusals.
		stt := e2eJSON(t, e2eCall(t, owner, "input_lease_status", nil))
		if stt["held"] != true || stt["holder"] != "owner-rel" || stt["owner_is_caller"] != true {
			t.Errorf("status after the refused releases = %v, want still held by owner-rel for its session", stt)
		}
		e2eCall(t, owner, "input_lease_release", nil)

		// Identities: every CLI invocation was its own session — the adopt's,
		// and one per refused release — distinct from the owner's.
		if adoptSession == ownerSession {
			t.Fatalf("the CLI's adopt and the owner's acquires rode on the same session %q", ownerSession)
		}
		if ids := st.sessionIDsOf("input_lease_release"); len(ids) != 3 || ids[""] || !ids[ownerSession] || ids[adoptSession] {
			t.Errorf("input_lease_release rode on sessions %v, want the owner's %q plus two CLI sessions of their own", ids, ownerSession)
		}
	})

	t.Run("exec forgets a stale token, then is held off", func(t *testing.T) {
		st := newLeaseStack(t, "strict")
		owner := newMCPSession(t, st, "e2e-cli-edges-stale-owner")
		acq := e2eJSON(t, e2eCall(t, owner, "input_lease_acquire",
			map[string]any{"holder": "ghost-exec", "purpose": "handover"}))
		ghostToken, _ := acq["lease_id"].(string)
		if ghostToken == "" {
			t.Fatalf("acquire returned no lease_id: %v", acq)
		}
		if res := st.runCLI(t, "adopt", "--holder", "ghost-exec", "--lease-id", ghostToken); res.code != 0 {
			t.Fatalf("CLI adopt = exit %d, stderr %q", res.code, res.stderr)
		}
		e2eJSON(t, e2eCall(t, owner, "input_lease_release", nil))
		// Another holder is in ghost's way.
		e2eJSON(t, e2eCall(t, owner, "input_lease_acquire",
			map[string]any{"holder": "owner-stale", "purpose": "p"}))

		res := st.runCLI(t, "exec", "--holder", "ghost-exec", "--", "sh", "-c", "echo E2E_GHOST_EXEC_RAN")
		if res.code != 75 || res.stdout != "" {
			t.Errorf("exec on a stale token while another holder holds the lease = exit %d, stdout %q; want exit 75 and nothing run (stderr %q)", res.code, res.stdout, res.stderr)
		}
		holder, purpose, _ := e2eHeldFields(t, "exec's stderr", strings.TrimSuffix(res.stderr, "\n"), "Error")
		if holder != "owner-stale" || purpose != "p" {
			t.Errorf("exec's stderr names holder=%q purpose=%q, want owner-stale / p", holder, purpose)
		}
		if tokenFileExists(t, tokenFileFor(t, "ghost-exec")) {
			t.Error("exec kept the stale token file: the dead lease_id must be forgotten")
		}
		probe := newMCPSession(t, st, "e2e-cli-edges-stale-probe")
		if stt := e2eJSON(t, e2eCall(t, probe, "input_lease_status", nil)); stt["held"] != true || stt["holder"] != "owner-stale" {
			t.Errorf("status after the stale-token exec = %v, want still held by owner-stale", stt)
		}
	})

	t.Run("exec renews while the command runs", func(t *testing.T) {
		if testing.Short() {
			t.Skip("waits out a real ttl/3 renewal interval (3s)")
		}
		st := newLeaseStack(t, "strict")
		res := st.runCLI(t, "acquire", "--holder", "long-runner", "--ttl", "10")
		if res.code != 0 {
			t.Fatalf("CLI acquire = exit %d, stderr %q", res.code, res.stderr)
		}
		// The command blocks until the test releases it — and the test only
		// does once the server has SEEN the in-command renewal (the renew
		// before the command is the 1st; the renewal loop's is the 2nd, at
		// ttl/3 = 3s). A renewal loop that never fires keeps the command
		// blocked until the deadline below fails the test.
		goFile := filepath.Join(t.TempDir(), "go")
		done := make(chan e2eCLIResult, 1)
		go func() {
			done <- st.cli("exec", "--holder", "long-runner", "--ttl", "10", "--",
				"sh", "-c", `while [ ! -e "$1" ]; do sleep 0.02; done; echo e2e-long-command-finished`, "sh", goFile)
		}()
		deadline := time.Now().Add(20 * time.Second)
		for st.arrivals("input_lease_renew") < 2 {
			if time.Now().After(deadline) {
				t.Fatal("exec never renewed the lease while its command was running")
			}
			time.Sleep(10 * time.Millisecond)
		}
		if err := os.WriteFile(goFile, nil, 0o600); err != nil {
			t.Fatalf("releasing the command: %v", err)
		}
		select {
		case res = <-done:
		case <-time.After(15 * time.Second):
			t.Fatal("exec did not return after its command was released")
		}
		if res.code != 0 || !strings.Contains(res.stdout, "e2e-long-command-finished") || res.stderr != "" {
			t.Errorf("exec = exit %d, stdout %q, stderr %q, want exit 0, the command's output and no renewal complaint", res.code, res.stdout, res.stderr)
		}
		// Exactly two renews reached the server: the one before the command
		// and one while it ran (the next would be due 3s later; the command
		// ended first). Counted at arrival: a renew whose client gave up on
		// its answer when the command ended is still a renew that was made.
		if renews := st.arrivals("input_lease_renew"); renews != 2 {
			t.Errorf("exec made %d input_lease_renew call(s), want exactly 2 (before + during the command)", renews)
		}
		// exec never releases.
		probe := newMCPSession(t, st, "e2e-cli-edges-probe2")
		stt := e2eJSON(t, e2eCall(t, probe, "input_lease_status", nil))
		if stt["held"] != true || stt["holder"] != "long-runner" {
			t.Errorf("status after exec = %v, want still held by long-runner", stt)
		}
	})
}
