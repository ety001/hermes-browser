package ws

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	wslib "github.com/coder/websocket"
)

// openSocket starts a WebSocket endpoint that stands in for the Extension:
// it accepts connections, records every frame it receives on the returned
// channel and keeps the connection open until the client side closes. The
// returned dialer opens client-side connections to it.
func openSocket(t *testing.T) (dial func() *wslib.Conn, frames <-chan Request) {
	t.Helper()
	received := make(chan Request, 16)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := wslib.Accept(w, r, &wslib.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer conn.Close(wslib.StatusNormalClosure, "")
		for {
			_, data, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			var req Request
			if err := json.Unmarshal(data, &req); err != nil {
				continue
			}
			select {
			case received <- req:
			default:
			}
		}
	}))
	t.Cleanup(srv.Close)
	return func() *wslib.Conn {
		conn, _, err := wslib.Dial(context.Background(), "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
		if err != nil {
			t.Fatalf("dial the socket: %v", err)
		}
		t.Cleanup(func() { _ = conn.Close(wslib.StatusNormalClosure, "") })
		return conn
	}, received
}

// TestOnRegisterFiresOncePerConnectionOutsideTheLock pins the contract
// RegisterClient gives SetOnRegister (P2-3, docs/PLAN-INPUT-LEASE.md §11.4):
//
//   - the hook fires once per registration — a second connection fires it
//     once more, and never twice for one;
//   - RegisterClient does not wait for it: it returns while the hook is
//     still blocked inside;
//   - it runs while h.mu is free. A hook that sends a command (the server's
//     legacy-lock cleanup does) takes h.mu.RLock inside SendCommand, so a
//     hook invoked while the lock is held would deadlock the hub for good.
//
// Every wait is bounded (5s): a regression is a plain failure here, never a
// package that hangs until go test's own timeout.
func TestOnRegisterFiresOncePerConnectionOutsideTheLock(t *testing.T) {
	hub := newTestHub()
	var calls atomic.Int32
	entered := make(chan struct{}, 8)
	release := make(chan struct{})
	hub.SetOnRegister(func() {
		calls.Add(1)
		entered <- struct{}{}
		<-release // stay inside the hook until the test lets go
	})
	dial, _ := openSocket(t)

	// Registration must come back although the hook is still blocked inside
	// it (a hook run on the registration path would never let this return).
	register := func(what string) {
		t.Helper()
		conn := dial()
		done := make(chan struct{})
		go func() {
			NewClient(context.Background(), conn, hub)
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: RegisterClient did not return within 5s — the hook must not run on the registration path", what)
		}
	}

	register("first connection")
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the hook did not fire within 5s of the first registration")
	}

	// The hook is blocked INSIDE right now. Were it running with h.mu held,
	// this RLock would never be acquired.
	got := make(chan bool, 1)
	go func() { got <- hub.HasClient() }()
	select {
	case ok := <-got:
		if !ok {
			t.Fatal("HasClient = false right after the registration, want true")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("HasClient blocked for 5s while the hook was running: the hook is invoked under h.mu")
	}

	// Exactly once for that registration (no twin goroutine trailing it).
	time.Sleep(100 * time.Millisecond)
	if n := calls.Load(); n != 1 {
		t.Errorf("hook calls after one registration = %d, want 1", n)
	}
	close(release)

	// A (re)connection fires it exactly once more.
	register("second connection")
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the hook did not fire within 5s of the second registration")
	}
	time.Sleep(100 * time.Millisecond)
	if n := calls.Load(); n != 2 {
		t.Errorf("hook calls after two registrations = %d, want 2", n)
	}
}

// TestOnRegisterHookCanSendCommand: the hook the server installs sends a
// command through the hub. Run from RegisterClient's detached goroutine that
// works — the frame reaches the extension — and nothing else is pushed.
func TestOnRegisterHookCanSendCommand(t *testing.T) {
	hub := newTestHub()
	hub.SetOnRegister(func() {
		_, _ = hub.SendCommand(MethodUnlockTab, nil, 0)
	})
	dial, frames := openSocket(t)

	done := make(chan struct{})
	go func() {
		NewClient(context.Background(), dial(), hub)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("RegisterClient did not return within 5s")
	}
	select {
	case req := <-frames:
		if req.Method != MethodUnlockTab || req.TabID != 0 {
			t.Errorf("hook frame = %+v, want unlock_tab with tab_id 0", req)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the hook's command never reached the extension within 5s")
	}
	select {
	case req := <-frames:
		t.Fatalf("a second frame was pushed after the hook's: %+v", req)
	case <-time.After(150 * time.Millisecond):
	}
}

// TestRegisterClientWithoutHook: a hub that never got SetOnRegister — or had
// it cleared again — registers clients exactly as before the hook existed
// and pushes nothing to the extension.
func TestRegisterClientWithoutHook(t *testing.T) {
	hub := newTestHub()
	dial, frames := openSocket(t)

	register := func(what string) {
		t.Helper()
		conn := dial()
		client := NewClient(context.Background(), conn, hub)
		deadline := time.Now().Add(5 * time.Second)
		for !hub.HasClient() {
			if time.Now().After(deadline) {
				t.Fatalf("%s: the hub never registered the client", what)
			}
			time.Sleep(time.Millisecond)
		}
		hub.UnregisterClient(client)
		if hub.HasClient() {
			t.Fatalf("%s: HasClient = true after UnregisterClient, want false", what)
		}
	}
	register("no hook installed")

	hub.SetOnRegister(func() { t.Error("a cleared hook must not fire") })
	hub.SetOnRegister(nil)
	register("hook cleared again")

	select {
	case req := <-frames:
		t.Fatalf("a hookless registration pushed a frame: %+v", req)
	case <-time.After(150 * time.Millisecond):
	}
}
