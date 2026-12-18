package mcp

// Concurrency regression tests for the Server tab-state accessors (P0-5).
// MCP handlers run one goroutine per tool call and share lockedTabID /
// lastTabID through the mutex-guarded accessors on server.go. These tests
// hammer the handlers concurrently so `go test -race` pins the invariant
// "no data race on the tab state, no lost invariant under interleaving".

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
)

const (
	// Goroutine count for the deterministic TAB_LOCKED rejection phase
	// (plan requires >= 32).
	concurrencyRejectionGoroutines = 48
	// Size of the free-for-all phase (plan requires >= 32 goroutines and
	// 1-2s runtime; 64 goroutines x 40 iterations of fail-fast handlers
	// finish in milliseconds, so no real sleeps are used).
	concurrencyMixedGoroutines = 64
	concurrencyMixedIterations = 40
	// Bounds each phase's WaitGroup join so a regression that deadlocks
	// fails the test instead of hanging CI.
	concurrencyJoinTimeout = 10 * time.Second
	// lock_tab ids used by the mixed phase: goroutine gi locks
	// concurrencyLockIDBase + gi%concurrencyLockIDSpan. The final-state
	// assertion accepts exactly this set (plus 0 = unlocked).
	concurrencyLockIDBase = 100
	concurrencyLockIDSpan = 24
)

// joinGoroutines waits for wg, failing the test with a timeout instead of
// hanging forever if a phase deadlocks.
func joinGoroutines(t *testing.T, wg *sync.WaitGroup, phase string) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(concurrencyJoinTimeout):
		t.Fatalf("%s: goroutines did not finish within %v (deadlock?)", phase, concurrencyJoinTimeout)
	}
}

// failureRecorder collects worker-goroutine failures so they can be reported
// from the test goroutine (t.Fatal / FailNow must only run on the test
// goroutine; t.Errorf after the join keeps that rule).
type failureRecorder struct {
	mu  sync.Mutex
	msg []string
}

func (f *failureRecorder) add(format string, args ...any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.msg = append(f.msg, fmt.Sprintf(format, args...))
}

func (f *failureRecorder) report(t *testing.T) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, m := range f.msg {
		t.Error(m)
	}
}

// resultText extracts the first TextContent string without touching
// *testing.T (worker goroutines must not use the Fatal-style toolText
// helper from server_test.go).
func resultText(res *mcplib.CallToolResult) (string, bool) {
	if res == nil || len(res.Content) == 0 {
		return "", false
	}
	tc, ok := res.Content[0].(mcplib.TextContent)
	if !ok {
		return "", false
	}
	return tc.Text, true
}

// TestConcurrentNewTabRejection pins the deterministic part of the lock
// contract: while a tab lock is held, every concurrent new_tab call must be
// rejected with TAB_LOCKED (proving the rejection path is really reached
// concurrently), and unlocking afterwards must clear the lock.
func TestConcurrentNewTabRejection(t *testing.T) {
	s := newTestServer()

	// Hold the lock for the entire phase: the goroutines are all in place
	// behind the ready/start barrier before it is ever released.
	lockRes, err := s.handleLockTab(nil, mcplib.CallToolRequest{
		Params: mcplib.CallToolParams{
			Name:      "lock_tab",
			Arguments: map[string]any{"tab_id": float64(7)},
		},
	})
	if err != nil {
		t.Fatalf("handleLockTab unexpected error: %v", err)
	}
	if text, ok := resultText(lockRes); !ok || !strings.Contains(text, "Tab locked: 7") {
		t.Fatalf("handleLockTab did not lock tab 7, got result %v", lockRes)
	}
	if got := s.lockedTab(); got != 7 {
		t.Fatalf("lockedTab() = %d, want 7 before the concurrent phase", got)
	}

	req := mcplib.CallToolRequest{
		Params: mcplib.CallToolParams{
			Name:      "new_tab",
			Arguments: map[string]any{"url": "https://example.com"},
		},
	}

	var (
		readyWG, doneWG sync.WaitGroup
		fail            failureRecorder
		texts           = make([]string, concurrencyRejectionGoroutines)
		oks             = make([]bool, concurrencyRejectionGoroutines)
	)
	start := make(chan struct{})
	readyWG.Add(concurrencyRejectionGoroutines)
	doneWG.Add(concurrencyRejectionGoroutines)
	for i := 0; i < concurrencyRejectionGoroutines; i++ {
		go func(slot int) {
			defer doneWG.Done()
			readyWG.Done()
			<-start
			res, err := s.handleNewTab(nil, req)
			if err != nil {
				fail.add("new_tab[%d] returned error: %v", slot, err)
				return
			}
			text, ok := resultText(res)
			if !ok {
				fail.add("new_tab[%d] returned nil result or non-text content", slot)
				return
			}
			texts[slot] = text
			oks[slot] = true
		}(i)
	}

	// Every goroutine is in place while the lock is still held.
	readyWG.Wait()
	close(start)
	joinGoroutines(t, &doneWG, "TAB_LOCKED rejection phase")

	for i := range texts {
		if oks[i] && !strings.Contains(texts[i], "TAB_LOCKED") {
			t.Errorf("new_tab[%d] text %q does not contain TAB_LOCKED", i, texts[i])
		}
	}
	fail.report(t)

	// Unlock and confirm the lock is fully cleared afterwards.
	unlockRes, err := s.handleUnlockTab(nil, mcplib.CallToolRequest{
		Params: mcplib.CallToolParams{Name: "unlock_tab"},
	})
	if err != nil {
		t.Fatalf("handleUnlockTab unexpected error: %v", err)
	}
	if text, ok := resultText(unlockRes); !ok || !strings.Contains(text, "Tab unlocked") {
		t.Errorf("handleUnlockTab text = %q, want a Tab unlocked confirmation", text)
	}
	if got := s.lockedTab(); got != 0 {
		t.Errorf("lockedTab() after unlock = %d, want 0", got)
	}
}

// TestConcurrentHandlerMixedTraffic runs a free-for-all mix of the tab-state
// handlers and accessors: lock_tab (with distinct explicit tab_ids),
// unlock_tab, new_tab, navigate, getActiveTabID and direct
// setLastTab/lastTab traffic, all concurrently, under -race. Whatever the
// interleaving, every handler must return a non-nil result without
// panicking, and the final state must stay sane.
func TestConcurrentHandlerMixedTraffic(t *testing.T) {
	s := newTestServer()

	var (
		wg   sync.WaitGroup
		fail failureRecorder
	)
	wg.Add(concurrencyMixedGoroutines)
	for gi := 0; gi < concurrencyMixedGoroutines; gi++ {
		go func(gi int) {
			defer wg.Done()
			defer func() {
				if r := recover(); r != nil {
					fail.add("goroutine %d panicked: %v", gi, r)
				}
			}()

			lockID := float64(concurrencyLockIDBase + gi%concurrencyLockIDSpan)
			for iter := 0; iter < concurrencyMixedIterations; iter++ {
				// Rotate the op mix per iteration so the handlers
				// interleave instead of running in lockstep.
				switch (gi + iter) % 6 {
				case 0: // lock_tab with an explicit per-goroutine tab_id
					res, err := s.handleLockTab(nil, mcplib.CallToolRequest{
						Params: mcplib.CallToolParams{
							Name:      "lock_tab",
							Arguments: map[string]any{"tab_id": lockID},
						},
					})
					if err != nil {
						fail.add("lock_tab(gi=%d) returned error: %v", gi, err)
					} else if res == nil {
						fail.add("lock_tab(gi=%d) returned nil result", gi)
					}
				case 1: // unlock_tab
					res, err := s.handleUnlockTab(nil, mcplib.CallToolRequest{
						Params: mcplib.CallToolParams{Name: "unlock_tab"},
					})
					if err != nil {
						fail.add("unlock_tab(gi=%d) returned error: %v", gi, err)
					} else if res == nil {
						fail.add("unlock_tab(gi=%d) returned nil result", gi)
					}
				case 2: // new_tab — TAB_LOCKED path or no-extension error path
					res, err := s.handleNewTab(nil, mcplib.CallToolRequest{
						Params: mcplib.CallToolParams{
							Name:      "new_tab",
							Arguments: map[string]any{"url": "https://example.com"},
						},
					})
					if err != nil {
						fail.add("new_tab(gi=%d) returned error: %v", gi, err)
					} else if res == nil {
						fail.add("new_tab(gi=%d) returned nil result", gi)
					}
				case 3: // navigate — reads the lock, fails fast without extension
					res, err := s.handleNavigate(nil, mcplib.CallToolRequest{
						Params: mcplib.CallToolParams{
							Name:      "navigate",
							Arguments: map[string]any{"url": "https://example.com"},
						},
					})
					if err != nil {
						fail.add("navigate(gi=%d) returned error: %v", gi, err)
					} else if res == nil {
						fail.add("navigate(gi=%d) returned nil result", gi)
					}
				case 4: // getActiveTabID — priority chain over the shared state
					var args map[string]any
					if iter%2 == 0 {
						// 0 is a valid explicit answer, exercised too.
						args = map[string]any{"tab_id": float64(iter % 3)}
					}
					// The error return is legitimate without a connected
					// extension (active-tab fallback); only a panic
					// matters here, caught by the deferred recover.
					_, _ = s.getActiveTabID(args)
				case 5: // direct accessor traffic on lastTab
					s.setLastTab(gi + 1)
					if got := s.lastTab(); got < 0 {
						fail.add("lastTab() = %d, want >= 0 (gi=%d)", got, gi)
					}
				}
			}
		}(gi)
	}

	joinGoroutines(t, &wg, "mixed-traffic phase")

	// Final state: whatever the interleaving, the lock is either cleared
	// (the last op was unlock_tab) or one of the ids the workers locked.
	locked := s.lockedTab()
	if locked != 0 &&
		(locked < concurrencyLockIDBase || locked >= concurrencyLockIDBase+concurrencyLockIDSpan) {
		t.Errorf("lockedTab() = %d, want 0 or a used lock id in [%d,%d)",
			locked, concurrencyLockIDBase, concurrencyLockIDBase+concurrencyLockIDSpan)
	}
	if got := s.lastTab(); got < 0 {
		t.Errorf("lastTab() = %d, want >= 0", got)
	}
	fail.report(t)
}
