package mcp

// Concurrency regression tests for the Server tab-state accessors (P0-5).
// MCP handlers run one goroutine per tool call and share the per-session tab
// state (the tabStates map on server.go) through the mutex-guarded
// accessors. These tests hammer the handlers concurrently so `go test -race`
// pins the invariant "no data race on the tab state, no lost invariant under
// interleaving".
//
// Worker goroutines never call t.Fatal / FailNow (only valid on the test
// goroutine): they record failures in a failureRecorder or write their own
// slot, and the test goroutine reports after the join.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ety001/hermes-browser/internal/ws"
	mcplib "github.com/mark3labs/mcp-go/mcp"
)

const (
	// Goroutine count for the deterministic TAB_LOCKED rejection phase
	// (plan requires >= 32).
	concurrencyRejectionGoroutines = 48
	// Size of the free-for-all phase (plan requires >= 32 goroutines).
	// Every handler fails fast without a connected extension, so 64
	// goroutines x 40 iterations finish in milliseconds: no real sleeps are
	// involved.
	concurrencyMixedGoroutines = 64
	concurrencyMixedIterations = 40
	// Bounds every WaitGroup join and every handler / accessor call made
	// from the test goroutine, so a regression that deadlocks the tab-state
	// mutex fails the test instead of hanging CI.
	concurrencyJoinTimeout = 10 * time.Second
	// lock_tab ids used by the mixed phase: goroutine gi locks
	// concurrencyLockIDBase + gi%concurrencyLockIDSpan. The final-state
	// assertion accepts exactly this set (plus 0 = unlocked).
	concurrencyLockIDBase = 100
	concurrencyLockIDSpan = 24
)

// boundedCall runs fn on its own goroutine and fails the test when it has not
// returned within concurrencyJoinTimeout. It wraps every WaitGroup join and
// every handler / accessor call made from the test goroutine, so a regression
// that deadlocks the tab-state mutex (s.mu is not re-entrant) fails the test
// in seconds instead of hanging until go test's package-wide timeout (10
// minutes by default). A stuck goroutine cannot be stopped: it is leaked and
// the binary still exits once the remaining tests are done. fn must not use t.
func boundedCall(t *testing.T, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	select {
	case <-done:
	case <-time.After(concurrencyJoinTimeout):
		t.Fatalf("%s did not return within %v (deadlock?)", what, concurrencyJoinTimeout)
	}
}

// joinGoroutines waits for wg under the deadlock bound of boundedCall.
func joinGoroutines(t *testing.T, wg *sync.WaitGroup, phase string) {
	t.Helper()
	boundedCall(t, phase+" goroutines", wg.Wait)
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

// recoverPanic turns a worker panic into a recorded failure instead of a
// crashed test binary. Register it after the WaitGroup Done defer (defers run
// last-in-first-out) so a panicking worker still signals Done.
func (f *failureRecorder) recoverPanic(worker int) {
	if r := recover(); r != nil {
		f.add("worker %d panicked: %v", worker, r)
	}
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
	var (
		lockRes *mcplib.CallToolResult
		lockErr error
		locked  int
	)
	boundedCall(t, "lock_tab", func() {
		lockRes, lockErr = s.handleLockTab(nil, mcplib.CallToolRequest{
			Params: mcplib.CallToolParams{
				Name:      "lock_tab",
				Arguments: map[string]any{"tab_id": float64(7)},
			},
		})
		locked = s.lockedTab("")
	})
	if lockErr != nil {
		t.Fatalf("handleLockTab unexpected error: %v", lockErr)
	}
	if text, ok := resultText(lockRes); !ok || !strings.Contains(text, "Tab locked: 7") {
		t.Fatalf("handleLockTab did not lock tab 7, got result %v", lockRes)
	}
	if locked != 7 {
		t.Fatalf("lockedTab() = %d, want 7 before the concurrent phase", locked)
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
			defer fail.recoverPanic(slot)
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
	var (
		unlockRes *mcplib.CallToolResult
		unlockErr error
		lockedNow int
	)
	boundedCall(t, "unlock_tab", func() {
		unlockRes, unlockErr = s.handleUnlockTab(nil, mcplib.CallToolRequest{
			Params: mcplib.CallToolParams{Name: "unlock_tab"},
		})
		lockedNow = s.lockedTab("")
	})
	if unlockErr != nil {
		t.Fatalf("handleUnlockTab unexpected error: %v", unlockErr)
	}
	if text, ok := resultText(unlockRes); !ok || !strings.Contains(text, "Tab unlocked") {
		t.Errorf("handleUnlockTab text = %q, want a Tab unlocked confirmation", text)
	}
	if lockedNow != 0 {
		t.Errorf("lockedTab() after unlock = %d, want 0", lockedNow)
	}
}

// TestConcurrentHandlerMixedTraffic runs a free-for-all mix of the tab-state
// handlers and accessors: lock_tab (with distinct explicit tab_ids),
// unlock_tab, new_tab, navigate, getActiveTabID and direct
// setLastTab/lastTab traffic, all concurrently, under -race. Whatever the
// interleaving, every handler must return a non-nil result without
// panicking, and the final state must stay sane. No assertion depends on a
// particular interleaving taking place.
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
			defer fail.recoverPanic(gi)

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
					// Two legal outcomes under any interleaving: resolved
					// locally from the lock / explicit id / last tab (no
					// error), or the active-tab fallback, which fails fast
					// with ErrNoExtensionConnected because no extension is
					// connected. Anything else is a regression.
					id, err := s.getActiveTabID(context.Background(), args)
					if err != nil && !errors.Is(err, ws.ErrNoExtensionConnected) {
						fail.add("getActiveTabID(gi=%d) returned unexpected error: %v", gi, err)
					} else if err == nil && id < 0 {
						fail.add("getActiveTabID(gi=%d) = %d, want >= 0", gi, id)
					}
				case 5: // direct accessor traffic on lastTab
					s.setLastTab("", gi+1)
					if got := s.lastTab(""); got < 0 {
						fail.add("lastTab(\"\") = %d, want >= 0 (gi=%d)", got, gi)
					}
				}
			}
		}(gi)
	}

	joinGoroutines(t, &wg, "mixed-traffic phase")

	// Final state: whatever the interleaving, the lock is either cleared
	// (the last op was unlock_tab) or one of the ids the workers locked;
	// lastTab is 0 or one of the 1..N values written by the workers (the
	// handlers cannot set it without an extension).
	var locked, last int
	boundedCall(t, "final tab-state read", func() {
		locked = s.lockedTab("")
		last = s.lastTab("")
	})
	if locked != 0 &&
		(locked < concurrencyLockIDBase || locked >= concurrencyLockIDBase+concurrencyLockIDSpan) {
		t.Errorf("lockedTab() = %d, want 0 or a used lock id in [%d,%d)",
			locked, concurrencyLockIDBase, concurrencyLockIDBase+concurrencyLockIDSpan)
	}
	if last < 0 || last > concurrencyMixedGoroutines {
		t.Errorf("lastTab() = %d, want 0 or a value in [1,%d]", last, concurrencyMixedGoroutines)
	}
	fail.report(t)
}
