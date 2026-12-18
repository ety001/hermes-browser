package lease

import (
	"sync"
	"testing"
	"time"
)

// fakeClock is a manual clock for the wait tests. Now is frozen until
// Advance moves it, and NewTimer hands out timers that fire only when
// the clock passes their deadline, so a wait can be driven step by
// step instead of in real time. Both halves go into Options together:
// the Manager judges deadlines on Now and sleeps on NewTimer.
type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*fakeTimer
	// onNewTimer, when set, runs in the waiter's goroutine right
	// after a timer is armed and before the waiter reaches its
	// select, outside the clock's own mutex. A test uses it to make
	// something happen inside that window.
	onNewTimer func()
}

func newFakeClock(start time.Time) *fakeClock {
	return &fakeClock{now: start}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// NewTimer registers a timer due d after the clock's current time.
func (c *fakeClock) NewTimer(d time.Duration) Timer {
	c.mu.Lock()
	t := &fakeTimer{clock: c, deadline: c.now.Add(d), ch: make(chan time.Time, 1)}
	c.timers = append(c.timers, t)
	hook := c.onNewTimer
	c.mu.Unlock()
	if hook != nil {
		hook()
	}
	return t
}

// Advance moves the clock forward by d and fires every live timer
// whose deadline has been reached. A fired timer's value sits in its
// buffered channel until the waiter reads it, exactly like a real
// *time.Timer.
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	var due []*fakeTimer
	for _, t := range c.timers {
		if t.state == timerLive && !t.deadline.After(c.now) {
			t.state = timerFired
			due = append(due, t)
		}
	}
	now := c.now
	c.mu.Unlock()
	for _, t := range due {
		t.ch <- now
	}
}

// liveDeadlines returns the deadlines of the timers that are still
// armed, in creation order.
func (c *fakeClock) liveDeadlines() []time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []time.Time
	for _, t := range c.timers {
		if t.state == timerLive {
			out = append(out, t.deadline)
		}
	}
	return out
}

// waitTimers blocks until at least n timers are armed, so a test can
// be sure the waiter has parked before it advances the clock. It
// fails the test if that does not happen within the budget.
func (c *fakeClock) waitTimers(t testing.TB, n int) {
	t.Helper()
	budget := time.Now().Add(5 * time.Second)
	for {
		live := len(c.liveDeadlines())
		if live >= n {
			return
		}
		if time.Now().After(budget) {
			t.Fatalf("lease: expected %d armed timers, still %d after 5s", n, live)
		}
		time.Sleep(time.Millisecond)
	}
}

// assertNoArmedTimers fails the test if any timer is still armed:
// after a wait has ended its timer must have been stopped or fired.
func (c *fakeClock) assertNoArmedTimers(t testing.TB) {
	t.Helper()
	if live := c.liveDeadlines(); len(live) != 0 {
		t.Fatalf("lease: %d timer(s) still armed after the wait returned: %v", len(live), live)
	}
}

// stopped reports how many timers were stopped before they fired.
func (c *fakeClock) stopped() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, tm := range c.timers {
		if tm.state == timerStopped {
			n++
		}
	}
	return n
}

type timerState int

const (
	timerLive timerState = iota
	timerFired
	timerStopped
)

type fakeTimer struct {
	clock    *fakeClock
	deadline time.Time
	ch       chan time.Time
	state    timerState // guarded by clock.mu
}

func (t *fakeTimer) C() <-chan time.Time { return t.ch }

// Stop disarms the timer and reports whether it was still armed,
// mirroring *time.Timer.Stop.
func (t *fakeTimer) Stop() bool {
	t.clock.mu.Lock()
	defer t.clock.mu.Unlock()
	if t.state != timerLive {
		return false
	}
	t.state = timerStopped
	return true
}
