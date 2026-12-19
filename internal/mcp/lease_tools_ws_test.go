package mcp

// The P1-4 DoD as a test: the input_lease tools never send a WebSocket
// command to the extension.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	wslib "github.com/coder/websocket"

	"github.com/ety001/hermes-browser/internal/ws"
	mcplib "github.com/mark3labs/mcp-go/mcp"
)

// fakeExtension stands in for the Chrome Extension: a WebSocket server that
// accepts connections and records every frame it receives, never answering.
type fakeExtension struct {
	srv    *httptest.Server
	frames chan []byte
}

func startFakeExtension(t *testing.T) *fakeExtension {
	t.Helper()
	readCtx, cancelRead := context.WithCancel(context.Background())
	fe := &fakeExtension{frames: make(chan []byte, 16)}
	fe.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
			case fe.frames <- data:
			default: // full: the test fails on the first frame anyway
			}
		}
	}))
	// Cleanup runs last-in-first-out: the client side (registered later in
	// connect) goes first, then readCtx is canceled so the handler returns
	// even without a close handshake, and only then may httptest close the
	// server — it waits for the upgraded connection's handler to return.
	t.Cleanup(fe.srv.Close)
	t.Cleanup(cancelRead)
	return fe
}

// connect dials the fake extension and registers the connection with s's
// hub as the extension client, so IsExtensionConnected() becomes true.
func (fe *fakeExtension) connect(t *testing.T, s *Server) {
	t.Helper()
	conn, _, err := wslib.Dial(context.Background(), "ws"+strings.TrimPrefix(fe.srv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial the fake extension: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(wslib.StatusNormalClosure, "") })
	ws.NewClient(context.Background(), conn, s.hub)

	deadline := time.Now().Add(5 * time.Second)
	for !s.IsExtensionConnected() {
		if time.Now().After(deadline) {
			t.Fatal("the hub never registered the fake extension")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// awaitConnectUnlock consumes the unlock_tab frame the P2-3 connection hook
// (server.go NewServer) sends exactly once per extension connect
// (lock_server_side_test.go pins it), so the frame-count assertion below
// measures only what the input_lease tools themselves put on the wire.
func (fe *fakeExtension) awaitConnectUnlock(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		select {
		case frame := <-fe.frames:
			if strings.Contains(string(frame), `"method":"unlock_tab"`) {
				return
			}
		default:
			if time.Now().After(deadline) {
				t.Fatal("the connect hook's unlock_tab frame never arrived")
			}
			time.Sleep(2 * time.Millisecond)
		}
	}
}

// TestInputLeaseToolsSendNoWSCommand runs the whole lease cycle with an
// extension connected — the situation in which a WebSocket command would
// actually leave the server — and checks that the extension receives no
// frame: every answer comes from server state alone. The control at the
// end sends a tool that does talk to the extension, which proves the frame
// counter is not blind.
func TestInputLeaseToolsSendNoWSCommand(t *testing.T) {
	fe := startFakeExtension(t)
	s := newTestServer()
	fe.connect(t, s)
	fe.awaitConnectUnlock(t) // consume the connect hook's one unlock_tab
	if !s.IsExtensionConnected() {
		t.Fatal("expected the fake extension to be connected for this test")
	}
	ctxA, ctxB := leaseSessionCtx(s, "A"), leaseSessionCtx(s, "B")

	steps := []struct {
		what string
		tool string
		ctx  context.Context
		args any
	}{
		{"acquire", "input_lease_acquire", ctxA, map[string]any{"holder": "alice", "purpose": "work", "ttl_s": float64(300)}},
		{"status by holder", "input_lease_status", ctxA, nil},
		{"renew", "input_lease_renew", ctxA, nil},
		{"blocked acquire", "input_lease_acquire", ctxB, map[string]any{"holder": "bob"}},
		{"rejected renew", "input_lease_renew", ctxB, nil},
		{"rejected release", "input_lease_release", ctxB, nil},
		{"release", "input_lease_release", ctxA, nil},
		{"status, free", "input_lease_status", nil, nil},
		{"acquire rejected by the handler", "input_lease_acquire", ctxB, map[string]any{"holder": float64(1)}},
	}
	for _, st := range steps {
		var (
			res *mcplib.CallToolResult
			err error
		)
		// boundedCall: a lease tool that did send a command would block
		// on the extension's answer until the hub timeout.
		boundedCall(t, st.what, func() {
			res, err = leaseRaw(s, st.ctx, st.tool, st.args)
		})
		if err != nil {
			t.Errorf("%s returned a Go error: %v", st.what, err)
			continue
		}
		text, err := leaseResultText(res)
		if err != nil {
			t.Errorf("%s: %v", st.what, err)
			continue
		}
		// An extension round trip would surface as an extension error
		// code or the "not connected" message; lease codes aside, the
		// text must be pure lease state.
		if strings.Contains(text, "Extension") || strings.Contains(text, "TIMEOUT") || strings.Contains(text, "NO_EXTENSION") {
			t.Errorf("%s involved the extension: %q", st.what, text)
		}
	}
	if frames := fe.drainFrames(); len(frames) != 0 {
		t.Fatalf("the input_lease tools sent %d WebSocket frame(s) to the extension; first: %s", len(frames), frames[0])
	}

	// Control: navigate is an ordinary tool and must reach the extension
	// (as a new_tab command, since no tab is locked).
	go func() {
		_, _ = s.handleNavigate(ctxA, mcplib.CallToolRequest{
			Params: mcplib.CallToolParams{
				Name:      "navigate",
				Arguments: map[string]any{"url": "https://example.com"},
			},
		})
	}()
	select {
	case frame := <-fe.frames:
		if !strings.Contains(string(frame), `"method":"new_tab"`) {
			t.Fatalf("control frame = %s, want a new_tab command", frame)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("control failed: navigate never reached the fake extension, so the empty frame count above proves nothing")
	}
}

// drainFrames waits a settle period for an in-flight frame, then returns
// every frame recorded so far (as text).
func (fe *fakeExtension) drainFrames() []string {
	timer := time.NewTimer(300 * time.Millisecond)
	defer timer.Stop()
	var out []string
	for {
		select {
		case frame := <-fe.frames:
			out = append(out, string(frame))
		case <-timer.C:
			return out
		}
	}
}
