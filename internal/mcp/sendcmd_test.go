package mcp

// P2-1 (docs/PLAN-INPUT-LEASE.md §11.4): sendCmd is the single funnel for
// every Extension command. These tests pin its contract as a pure
// pass-through — sendCmd must hand method / params / tabID to hub.SendCommand
// exactly as the caller gave them, return the hub's response and error
// untouched, and put the caller's own values on the wire byte for byte — and
// guard that no non-test code references hub.SendCommand directly anymore, so
// future phases (P2-3 lock clearing, P2-4 lease hook) find every send behind
// the funnel.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	wslib "github.com/coder/websocket"

	"github.com/ety001/hermes-browser/internal/ws"
)

// echoExtension stands in for the Chrome Extension: a WebSocket server that
// records every request it receives and answers each one with a success
// Response whose Data echoes method / tab_id / params back. frames holds the
// decoded requests, raw the undecoded frame bytes in the same order.
type echoExtension struct {
	srv    *httptest.Server
	frames chan ws.Request
	raw    chan []byte
}

func startEchoExtension(t *testing.T) *echoExtension {
	t.Helper()
	readCtx, cancelRead := context.WithCancel(context.Background())
	ee := &echoExtension{frames: make(chan ws.Request, 16), raw: make(chan []byte, 16)}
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
			select {
			case ee.raw <- append([]byte(nil), data...):
			default:
			}
			var req ws.Request
			if err := json.Unmarshal(data, &req); err != nil {
				continue
			}
			select {
			case ee.frames <- req:
			default:
			}
			answer := ws.Response{
				ID:     req.ID,
				Status: "success",
				Data: map[string]any{
					"echo_method": req.Method,
					"echo_tab_id": float64(req.TabID),
					"echo_params": req.Params,
				},
			}
			out, _ := json.Marshal(answer)
			writeCtx, cancelWrite := context.WithTimeout(readCtx, 5*time.Second)
			_ = conn.Write(writeCtx, wslib.MessageText, out)
			cancelWrite()
		}
	}))
	// Same cleanup ordering as fakeExtension: the client side goes first,
	// then the read loop is canceled, then the server may shut down.
	t.Cleanup(ee.srv.Close)
	t.Cleanup(cancelRead)
	return ee
}

// connect dials the echo extension and registers the connection with s's hub.
func (ee *echoExtension) connect(t *testing.T, s *Server) {
	t.Helper()
	conn, _, err := wslib.Dial(context.Background(), "ws"+strings.TrimPrefix(ee.srv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial the echo extension: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(wslib.StatusNormalClosure, "") })
	ws.NewClient(context.Background(), conn, s.hub)

	deadline := time.Now().Add(5 * time.Second)
	for !s.IsExtensionConnected() {
		if time.Now().After(deadline) {
			t.Fatal("the hub never registered the echo extension")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// awaitConnectUnlock consumes the unlock_tab frame the P2-3 connection hook
// (server.go NewServer) sends exactly once per extension connect. The stub
// records each request on two channels — raw bytes and decoded requests —
// and the hook frame lands on both, so both are drained here; every
// assertion after this call then only sees the traffic of its own sendCmd /
// handler calls. (The stub itself never answers unlock_tab, so the hook's
// goroutine is left waiting on the hub timeout — harmless, best-effort.)
func (ee *echoExtension) awaitConnectUnlock(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	rawDone, framesDone := false, false
	for !rawDone || !framesDone {
		if !rawDone {
			select {
			case b := <-ee.raw:
				var req ws.Request
				if err := json.Unmarshal(b, &req); err == nil && req.Method == ws.MethodUnlockTab {
					rawDone = true
				}
			default:
			}
		}
		if !framesDone {
			select {
			case req := <-ee.frames:
				if req.Method == ws.MethodUnlockTab {
					framesDone = true
				}
			default:
			}
		}
		if !rawDone || !framesDone {
			if time.Now().After(deadline) {
				t.Fatalf("the connect hook's unlock_tab frame never arrived (raw=%v, frames=%v)", rawDone, framesDone)
			}
			time.Sleep(2 * time.Millisecond)
		}
	}
}

// TestSendCmdForwardsToHubVerbatim is the P2-1 characterization test: whatever
// the caller hands to sendCmd must reach the Extension byte-for-byte, and
// whatever the Extension answers must come back from sendCmd unchanged. The
// assertion runs against the wire (what hub.SendCommand actually sent) and
// against sendCmd's return values, with JSON-safe values so a failed
// comparison is never a type round-trip artifact.
func TestSendCmdForwardsToHubVerbatim(t *testing.T) {
	ee := startEchoExtension(t)
	s := newTestServer()
	ee.connect(t, s)
	ee.awaitConnectUnlock(t) // consume the connect hook's one unlock_tab

	const (
		method = "unit_test_method"
		tabID  = 421337
	)
	params := map[string]any{
		"selector": "#main",
		"timeout":  float64(1500),
		"flag":     true,
		"nested":   map[string]any{"k": "v", "n": float64(2)},
		"arr":      []any{"a", "b"},
	}
	before := func() map[string]any {
		// Deep copy to check afterwards that sendCmd did not mutate the
		// caller's map in place.
		cp := map[string]any{}
		raw, _ := json.Marshal(params)
		_ = json.Unmarshal(raw, &cp)
		return cp
	}()
	wantParams := before

	ctx := context.Background()
	resp, err := s.sendCmd(ctx, method, params, tabID)
	if err != nil {
		t.Fatalf("sendCmd returned an error: %v", err)
	}
	if resp == nil {
		t.Fatal("sendCmd returned a nil response without an error")
	}

	select {
	case got := <-ee.frames:
		if got.Method != method {
			t.Errorf("hub received method %q, want %q (verbatim)", got.Method, method)
		}
		if got.TabID != tabID {
			t.Errorf("hub received tab_id %d, want %d (verbatim)", got.TabID, tabID)
		}
		if !reflect.DeepEqual(got.Params, wantParams) {
			t.Errorf("hub received params:\n  %#v\nwant (as given by the caller):\n  %#v", got.Params, wantParams)
		}
		if resp.ID != got.ID {
			t.Errorf("response ID %q does not match the request ID %q on the wire", resp.ID, got.ID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the echo extension never received the request")
	}

	if !reflect.DeepEqual(params, before) {
		t.Errorf("sendCmd mutated the caller's params map: got\n  %#v\nwant\n  %#v", params, before)
	}
	if resp.Status != "success" {
		t.Errorf("sendCmd returned status %q, want the extension's %q", resp.Status, "success")
	}
	echo, ok := resp.Data.(map[string]any)
	if !ok {
		t.Fatalf("sendCmd returned Data of type %T, want the extension's echoed map", resp.Data)
	}
	if echo["echo_method"] != method {
		t.Errorf("echoed method %v, want %q", echo["echo_method"], method)
	}
	if echo["echo_tab_id"] != float64(tabID) {
		t.Errorf("echoed tab_id %v, want %v", echo["echo_tab_id"], float64(tabID))
	}
	if !reflect.DeepEqual(echo["echo_params"], wantParams) {
		t.Errorf("echoed params:\n  %#v\nwant (as given by the caller):\n  %#v", echo["echo_params"], wantParams)
	}
}

// TestSendCmdReturnsHubErrorUnchanged pins the error path: sendCmd must not
// wrap, replace or swallow the hub's error.
func TestSendCmdReturnsHubErrorUnchanged(t *testing.T) {
	s := newTestServer() // no extension connected

	resp, err := s.sendCmd(context.Background(), "navigate", map[string]any{"url": "https://example.com"}, 7)
	if resp != nil {
		t.Errorf("sendCmd returned a response (%+v) alongside an error, want nil", resp)
	}
	if !errors.Is(err, ws.ErrNoExtensionConnected) {
		t.Fatalf("sendCmd returned %v, want the hub's ErrNoExtensionConnected unchanged", err)
	}
	if err.Error() != ws.ErrNoExtensionConnected.Error() {
		t.Errorf("sendCmd error text %q differs from the hub's %q", err.Error(), ws.ErrNoExtensionConnected.Error())
	}
}

// jsonRoundTrip is the natural way a "copy params before sending" change
// would be written: marshal, then decode back into generic any values.
func jsonRoundTrip(v any) any {
	raw, err := json.Marshal(v)
	if err != nil {
		return v
	}
	var out any
	if err := json.Unmarshal(raw, &out); err != nil {
		return v
	}
	return out
}

// nilAsEmptyMap is the other natural rewrite: a nil params value handed on
// as an empty object.
func nilAsEmptyMap(v any) any {
	if v == nil {
		return map[string]any{}
	}
	return v
}

// TestSendCmdWireBytesVerbatim pins the pass-through one level closer to
// the wire than TestSendCmdForwardsToHubVerbatim: the frame the Extension
// receives is exactly encoding/json applied to the caller's own arguments —
// sendCmd does not copy, normalise or rewrite them on the way. The values
// are chosen so that such a rewrite changes the encoding: nil params are
// omitted (omitempty) where an empty map is not, and an int64 above 2^53
// loses its last digit through a float64 round trip. The expectation is
// json.Marshal of the original values rather than a string literal, so the
// test does not depend on the encoder's formatting details.
func TestSendCmdWireBytesVerbatim(t *testing.T) {
	cases := []struct {
		name     string
		method   string
		params   any
		tabID    int
		rewrites map[string]func(any) any // each one must change the frame
	}{
		{
			name: "nil params are omitted (list_tabs / close_tab)", method: "list_tabs", tabID: 0,
			rewrites: map[string]func(any) any{"nil as empty map": nilAsEmptyMap},
		},
		{
			name: "empty map is sent as an empty object (switch_tab)", method: "switch_tab",
			params: map[string]any{}, tabID: 1975625249,
		},
		{
			name: "int64 above 2^53 keeps its exact digits", method: "unit_test_method",
			params: map[string]any{"big": int64(1<<53 + 1)}, tabID: 7,
			rewrites: map[string]func(any) any{"JSON round trip": jsonRoundTrip},
		},
		{
			name: "nested values pass untouched", method: "unit_test_method",
			params: map[string]any{"n": nil, "arr": []any{nil, float64(1), "a<b>&"}, "inner": map[string]any{"k": "v"}},
			tabID:  421337,
		},
	}
	e := startEchoExtension(t)
	s := newTestServer()
	e.connect(t, s)
	e.awaitConnectUnlock(t) // consume the connect hook's one unlock_tab

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := s.sendCmd(context.Background(), tc.method, tc.params, tc.tabID)
			if err != nil {
				t.Fatalf("sendCmd returned an error: %v", err)
			}
			var raw []byte
			select {
			case raw = <-e.raw:
			case <-time.After(5 * time.Second):
				t.Fatal("the echo extension never received the frame")
			}
			var onWire ws.Request
			if err := json.Unmarshal(raw, &onWire); err != nil {
				t.Fatalf("decoding the frame the extension received: %v (frame: %s)", err, raw)
			}
			if resp.ID != onWire.ID {
				t.Errorf("response ID %q does not match the request ID %q on the wire", resp.ID, onWire.ID)
			}

			frame := func(params any) []byte {
				b, err := json.Marshal(ws.Request{ID: onWire.ID, Method: tc.method, Params: params, TabID: tc.tabID})
				if err != nil {
					t.Fatalf("encoding the expected frame: %v", err)
				}
				return b
			}
			want := frame(tc.params)
			if !bytes.Equal(raw, want) {
				t.Errorf("frame on the wire:\n  %s\nwant json.Marshal of the caller's own values:\n  %s", raw, want)
			}
			// Guard on the guard: every rewrite this case claims to
			// detect must really produce a different frame, otherwise
			// the case could not tell rewritten params from verbatim
			// ones and would be pinning nothing.
			for name, rewrite := range tc.rewrites {
				if rewritten := frame(rewrite(tc.params)); bytes.Equal(rewritten, want) {
					t.Errorf("test defect: rewriting params (%s) yields the same frame, so this case detects nothing", name)
				}
			}
		})
	}
}

// TestNoDirectSendCommandOutsideSendCmd is the straggler guard: in non-test
// code the ONLY reference to the hub's SendCommand method must be the
// forward inside sendCmd itself — as a call, a method value or a method
// expression, since all three reach the Extension without the funnel. A
// future direct call anywhere in the repo makes this test fail, so every
// command keeps flowing through the funnel P2-3 / P2-4 will hook.
func TestNoDirectSendCommandOutsideSendCmd(t *testing.T) {
	// Repo root: this file lives at <root>/internal/mcp/sendcmd_test.go.
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate this test file to find the repo root")
	}
	root := filepath.Dir(filepath.Dir(filepath.Dir(file)))

	fset := token.NewFileSet()
	insideSendCmd := 0
	var offenders []string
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
		var sendCmdStart, sendCmdEnd token.Pos = token.NoPos, token.NoPos
		ast.Inspect(f, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.FuncDecl:
				if x.Recv != nil && x.Name.Name == "sendCmd" {
					sendCmdStart, sendCmdEnd = x.Pos(), x.End()
				}
			case *ast.SelectorExpr:
				// Match the selector, not the call: s.hub.SendCommand(...)
				// as a call, `send := s.hub.SendCommand` as a method
				// value and (*ws.Hub).SendCommand as a method expression
				// all bypass the funnel, and only the first has a
				// CallExpr of its own.
				if x.Sel.Name != "SendCommand" {
					return true
				}
				if sendCmdEnd != token.NoPos && x.Pos() >= sendCmdStart && x.End() <= sendCmdEnd {
					insideSendCmd++
				} else {
					offenders = append(offenders, fmt.Sprintf("%s:%d", path, fset.Position(x.Pos()).Line))
				}
			}
			return true
		})
		return nil
	})
	if walkErr != nil {
		t.Fatalf("walking the repo: %v", walkErr)
	}

	if insideSendCmd != 1 {
		t.Errorf("sendCmd itself must call hub.SendCommand exactly once, found %d", insideSendCmd)
	}
	for _, o := range offenders {
		t.Errorf("direct SendCommand call outside sendCmd: %s", o)
	}
}
