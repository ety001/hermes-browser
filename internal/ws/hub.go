package ws

import (
	"fmt"
	"sync"
	"time"

	"github.com/ety001/hermes-browser/internal/config"
	"github.com/google/uuid"
)

// Hub manages a single Chrome Extension WebSocket client connection and
// provides request/response dispatching.
type Hub struct {
	mu        sync.RWMutex
	client    *Client                  // single Extension client
	responses map[string]chan Response // requestID -> response channel
	timeout   time.Duration

	// onRegister is the optional connection hook installed by
	// SetOnRegister. It fires once after each new client is registered
	// (P2-3, docs/PLAN-INPUT-LEASE.md §11.4).
	onRegister func()
}

// NewHub creates a new Hub with timeout derived from the configuration.
func NewHub(cfg *config.Config) *Hub {
	timeout := time.Duration(cfg.Browser.DefaultTimeout) * time.Millisecond
	if timeout < 10*time.Second {
		timeout = 60 * time.Second
	}
	timeout += 10 * time.Second // network buffer

	return &Hub{
		responses: make(map[string]chan Response),
		timeout:   timeout,
	}
}

// HasClient returns true if an Extension is currently connected.
func (h *Hub) HasClient() bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.client != nil
}

// SetOnRegister installs fn as the connection hook: it fires once after each
// new Extension client has been registered. Nil (the default) keeps
// RegisterClient's behavior exactly as before. Install it before the first
// client connects.
//
// Why it exists (P2-3, docs/PLAN-INPUT-LEASE.md §11.4): the server no longer
// mirrors lock_tab / unlock_tab to the extension, but an extension that still
// carries a lock written there by a pre-P2-3 server reroutes every
// tab_id-less command and rejects new_tab behind this server's back
// (resolveLockedTab, extension/background.js). The hook lets the server clear
// that legacy lock once per connection, best-effort.
func (h *Hub) SetOnRegister(fn func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.onRegister = fn
}

// SendCommand sends a command to the Extension and waits for the response.
// It generates a new request ID, sends the command via the WebSocket client,
// and blocks until a response is received or the timeout expires.
func (h *Hub) SendCommand(method string, params interface{}, tabID int) (*Response, error) {
	h.mu.RLock()
	client := h.client
	h.mu.RUnlock()

	if client == nil {
		return nil, ErrNoExtensionConnected
	}

	requestID := uuid.New().String()
	respCh := make(chan Response, 1)

	h.mu.Lock()
	h.responses[requestID] = respCh
	h.mu.Unlock()

	defer func() {
		h.mu.Lock()
		delete(h.responses, requestID)
		h.mu.Unlock()
	}()

	req := Request{
		ID:     requestID,
		Method: method,
		Params: params,
		TabID:  tabID,
	}

	if err := client.SendJSON(req); err != nil {
		return nil, fmt.Errorf("send command failed: %w", err)
	}

	select {
	case resp := <-respCh:
		return &resp, nil
	case <-time.After(h.timeout):
		return nil, ErrTimeout
	}
}

// RegisterClient registers a new Extension client. If a previous client
// exists, it is closed first.
//
// The connection hook, if installed, fires after the new client is registered
// and OUTSIDE h.mu, in its own goroutine: a hook that sends a command (the
// server's legacy-lock cleanup sends unlock_tab) goes through SendCommand,
// which takes h.mu.RLock — calling it while h.mu is still held would
// self-deadlock, and blocking registration on a hook's round trip would
// delay the read loop that the round trip itself depends on. Running it
// detached also keeps a mute extension from stalling the accept path for a
// hub timeout.
func (h *Hub) RegisterClient(client *Client) {
	h.mu.Lock()
	if h.client != nil {
		h.client.Close()
	}
	h.client = client
	hook := h.onRegister
	h.mu.Unlock()

	if hook != nil {
		go hook()
	}
}

// UnregisterClient removes a client from the hub. If it is the current
// client, all pending requests are notified of the disconnection.
func (h *Hub) UnregisterClient(client *Client) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.client == client {
		h.client = nil
		for id, ch := range h.responses {
			// Non-blocking send: a response may already occupy the buffered
			// channel (capacity 1). Blocking here while holding the write
			// lock would deadlock the entire Hub — every subsequent command
			// would hang forever on h.mu.Lock().
			select {
			case ch <- Response{
				ID:     id,
				Status: "error",
				Code:   ErrCodeNoExtensionConnected,
				Error:  "Extension disconnected",
			}:
			default:
				// Channel full — the pending request already got its real
				// response; nothing to deliver.
			}
		}
	}
}

// HandleResponse routes an incoming response to the waiting request channel.
func (h *Hub) HandleResponse(resp Response) {
	h.mu.RLock()
	ch, ok := h.responses[resp.ID]
	h.mu.RUnlock()

	if ok {
		select {
		case ch <- resp:
		default:
			// Channel already has a value or closed; discard.
		}
	}
}
