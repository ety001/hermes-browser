package mcp

// P2-1 (docs/PLAN-INPUT-LEASE.md §11.4): sendCmd is the single funnel for
// every Extension command. These tests pin its contract as a pure
// pass-through — sendCmd must hand method / params / tabID to hub.SendCommand
// exactly as the caller gave them, return the hub's response and error
// untouched — and guard that no non-test code calls hub.SendCommand directly
// anymore, so future phases (P2-3 lock clearing, P2-4 lease hook) find every
// send behind the funnel.

import (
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
// Response whose Data echoes method / tab_id / params back.
type echoExtension struct {
	srv    *httptest.Server
	frames chan ws.Request
}

func startEchoExtension(t *testing.T) *echoExtension {
	t.Helper()
	readCtx, cancelRead := context.WithCancel(context.Background())
	ee := &echoExtension{frames: make(chan ws.Request, 16)}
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

// TestNoDirectSendCommandOutsideSendCmd is the straggler guard: in non-test
// code the ONLY call to .SendCommand( must be the forward inside sendCmd
// itself. A future direct call anywhere in the repo makes this test fail, so
// every command keeps flowing through the funnel P2-3 / P2-4 will hook.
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
			case *ast.CallExpr:
				sel, ok := x.Fun.(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "SendCommand" {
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
