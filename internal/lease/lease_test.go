package lease

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// TestSmoke walks the basic path once with the real clock: acquire →
// status shows the caller as holder → renew pushes expiry → release →
// status shows nobody holding. It uses no injected clock or timer, so
// it also proves that the default Options wiring behaves like before.
func TestSmoke(t *testing.T) {
	m := NewManager(Options{
		DefaultTTL: 12 * time.Second,
		MaxTTL:     60 * time.Second,
		MaxWait:    2 * time.Second,
	})
	ctx := context.Background()

	l, err := m.Acquire(ctx, "smoke-tester", "smoke run", "sess-1", 0, 0)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	if l.ID == "" || l.Holder != "smoke-tester" {
		t.Fatalf("unexpected lease: %+v", l)
	}

	st := m.Status("sess-1")
	if !st.Held || st.Holder != "smoke-tester" || st.Purpose != "smoke run" ||
		!st.OwnerIsCaller || st.ExpiresInSecs <= 0 {
		t.Fatalf("unexpected status after acquire: %+v", st)
	}

	// Give the clock a moment so the renewed expiry is strictly later
	// than the acquired one.
	time.Sleep(20 * time.Millisecond)
	before := l.ExpiresAt
	renewed, err := m.Renew(ctx, "", "sess-1", 0)
	if err != nil {
		t.Fatalf("renew: %v", err)
	}
	if renewed.ID != l.ID {
		t.Fatalf("renew changed the lease id: got %s, want %s", renewed.ID, l.ID)
	}
	if !renewed.ExpiresAt.After(before) {
		t.Fatalf("renew did not push expiry: %v not after %v", renewed.ExpiresAt, before)
	}

	if err := m.Release("", "sess-1"); err != nil {
		t.Fatalf("release: %v", err)
	}
	st = m.Status("sess-1")
	if st.Held {
		t.Fatalf("lease still held after release: %+v", st)
	}
}

// acquireResult is what a background waiter hands back.
type acquireResult struct {
	lease *Lease
	err   error
}

// startWaiter runs Acquire in the background and returns its result
// channel.
func startWaiter(ctx context.Context, m *Manager, holder, purpose, session string, ttlSecs, waitSecs int) <-chan acquireResult {
	res := make(chan acquireResult, 1)
	go func() {
		l, err := m.Acquire(ctx, holder, purpose, session, ttlSecs, waitSecs)
		res <- acquireResult{lease: l, err: err}
	}()
	return res
}

func waitResult(t testing.TB, res <-chan acquireResult) acquireResult {
	t.Helper()
	select {
	case r := <-res:
		return r
	case <-time.After(5 * time.Second):
		t.Fatalf("lease: waiter did not return within 5s")
		return acquireResult{}
	}
}

// assertStillWaiting fails the test if the waiter returned early. The
// clock is frozen and nothing else can wake it, so the only way to
// return is a bug; the short real-time pause cannot flake.
func assertStillWaiting(t testing.TB, res <-chan acquireResult) {
	t.Helper()
	select {
	case r := <-res:
		t.Fatalf("lease: waiter returned before it could be woken: %+v", r)
	case <-time.After(50 * time.Millisecond):
	}
}

// TestAcquireWaitTimeoutReportsHolder drives a wait to its deadline
// with a fake clock: the waiter sleeps on an injected timer, wakes
// exactly when the wait budget is spent and reports who holds the
// lease — all without a single second of real time.
func TestAcquireWaitTimeoutReportsHolder(t *testing.T) {
	start := time.Unix(1_700_000_000, 0)
	clock := newFakeClock(start)
	m := NewManager(Options{Now: clock.Now, NewTimer: clock.NewTimer})
	ctx := context.Background()

	a, err := m.Acquire(ctx, "alpha", "alpha run", "sess-a", 0, 0)
	if err != nil {
		t.Fatalf("alpha acquire: %v", err)
	}

	res := startWaiter(ctx, m, "beta", "beta run", "sess-b", 0, 5)
	clock.waitTimers(t, 1)

	// The waiter's wait deadline (T+5s) is earlier than the lease
	// expiry (T+120s), so its timer must be armed for the deadline.
	if got := clock.liveDeadlines(); len(got) != 1 || !got[0].Equal(start.Add(5*time.Second)) {
		t.Fatalf("waiter timer deadlines = %v, want exactly one at %v", got, start.Add(5*time.Second))
	}

	clock.Advance(4 * time.Second)
	assertStillWaiting(t, res)
	if st := m.Status("sess-b"); !st.Held || st.Holder != "alpha" || st.ExpiresInSecs != 116 {
		t.Fatalf("lease changed while the waiter was parked: %+v", st)
	}

	clock.Advance(time.Second) // T+5s: wait budget spent, lease still held.
	r := waitResult(t, res)
	if r.lease != nil {
		t.Fatalf("waiter took the lease after its wait budget ran out: %+v", r.lease)
	}
	if !errors.Is(r.err, ErrHeld) {
		t.Fatalf("waiter error = %v, want ErrHeld", r.err)
	}
	var he *HeldError
	if !errors.As(r.err, &he) {
		t.Fatalf("waiter error = %v, want a *HeldError", r.err)
	}
	if he.Holder != "alpha" || he.Purpose != "alpha run" || he.ExpiresInSecs != 115 {
		t.Fatalf("held error = %+v, want holder=alpha purpose=\"alpha run\" expires_in_s=115", he)
	}
	if strings.Contains(r.err.Error(), a.ID) {
		t.Fatalf("held error leaks the holder's lease id %q: %v", a.ID, r.err)
	}
	if st := m.Status("sess-a"); !st.Held || st.Holder != "alpha" || st.ExpiresInSecs != 115 {
		t.Fatalf("lease after the timed-out wait = %+v", st)
	}
	clock.assertNoArmedTimers(t)
}

// TestAcquireWaitWakesOnLeaseExpiry proves the other half of the wake
// rule: when the lease dies before the wait deadline, the waiter is
// armed for the expiry instant, wakes there and takes the lease —
// again with no real time involved.
func TestAcquireWaitWakesOnLeaseExpiry(t *testing.T) {
	start := time.Unix(1_700_000_000, 0)
	clock := newFakeClock(start)
	m := NewManager(Options{Now: clock.Now, NewTimer: clock.NewTimer})
	ctx := context.Background()

	a, err := m.Acquire(ctx, "alpha", "alpha run", "sess-a", 10, 0) // MinTTL: dies at T+10s.
	if err != nil {
		t.Fatalf("alpha acquire: %v", err)
	}
	if want := start.Add(10 * time.Second); !a.ExpiresAt.Equal(want) {
		t.Fatalf("alpha expires at %v, want %v", a.ExpiresAt, want)
	}

	res := startWaiter(ctx, m, "beta", "beta run", "sess-b", 0, 30)
	clock.waitTimers(t, 1)

	// The wait budget runs to T+30s, but the lease dies at T+10s: the
	// waiter must be armed for the earlier instant.
	if got := clock.liveDeadlines(); len(got) != 1 || !got[0].Equal(start.Add(10*time.Second)) {
		t.Fatalf("waiter timer deadlines = %v, want exactly one at %v", got, start.Add(10*time.Second))
	}

	clock.Advance(9 * time.Second)
	assertStillWaiting(t, res)
	if st := m.Status("sess-a"); !st.Held || st.Holder != "alpha" || st.ExpiresInSecs != 1 {
		t.Fatalf("lease changed one second before expiry: %+v", st)
	}

	clock.Advance(time.Second) // T+10s: the lease expires, the waiter wakes now.
	r := waitResult(t, res)
	if r.err != nil {
		t.Fatalf("waiter did not take the expired lease: %v", r.err)
	}
	b := r.lease
	if b.Holder != "beta" || b.OwnerSession != "sess-b" || b.ID == "" || b.ID == a.ID {
		t.Fatalf("waiter lease = %+v, want a fresh lease for beta", b)
	}
	if !b.AcquiredAt.Equal(start.Add(10*time.Second)) || !b.ExpiresAt.Equal(start.Add(130*time.Second)) {
		t.Fatalf("waiter lease acquired %v, expires %v; want %v and %v",
			b.AcquiredAt, b.ExpiresAt, start.Add(10*time.Second), start.Add(130*time.Second))
	}

	// alpha's lease is gone for good: its token and session no longer work.
	if _, err := m.Renew(ctx, a.ID, "", 0); !errors.Is(err, ErrNotOwner) {
		t.Fatalf("expired holder renew = %v, want ErrNotOwner", err)
	}
	if st := m.Status("sess-a"); st.OwnerIsCaller || st.Holder != "beta" {
		t.Fatalf("status for the expired holder = %+v", st)
	}
	if st := m.Status("sess-b"); !st.Held || !st.OwnerIsCaller || st.Holder != "beta" {
		t.Fatalf("status for the new holder = %+v", st)
	}
	clock.assertNoArmedTimers(t)
}

// TestAcquireWaitWakesOnReleaseAndStopsTimer covers the wake path
// that does not involve the timer: a release closes the broadcast
// channel and the waiter takes the lease at once, leaving no armed
// timer behind.
func TestAcquireWaitWakesOnReleaseAndStopsTimer(t *testing.T) {
	start := time.Unix(1_700_000_000, 0)
	clock := newFakeClock(start)
	m := NewManager(Options{Now: clock.Now, NewTimer: clock.NewTimer})
	ctx := context.Background()

	if _, err := m.Acquire(ctx, "alpha", "alpha run", "sess-a", 0, 0); err != nil {
		t.Fatalf("alpha acquire: %v", err)
	}
	res := startWaiter(ctx, m, "beta", "beta run", "sess-b", 0, 30)
	clock.waitTimers(t, 1)

	if err := m.Release("", "sess-a"); err != nil {
		t.Fatalf("alpha release: %v", err)
	}
	r := waitResult(t, res)
	if r.err != nil || r.lease == nil || r.lease.Holder != "beta" {
		t.Fatalf("waiter did not take the released lease: %+v", r)
	}
	if !r.lease.AcquiredAt.Equal(start) {
		t.Fatalf("waiter lease acquired at %v, want %v (the clock never moved)", r.lease.AcquiredAt, start)
	}
	clock.assertNoArmedTimers(t)
	if got := clock.stopped(); got != 1 {
		t.Fatalf("%d timer(s) were stopped, want 1: the un-fired wait timer must be stopped on return", got)
	}
}

// TestAcquireWaitWakesOnReleaseInsideSnapshotWindow closes the
// lost-wakeup gap: the release lands after the waiter snapshotted the
// broadcast channel and unlocked, but before it reaches the select.
// Closing is sticky, so the waiter must still wake without a timer.
func TestAcquireWaitWakesOnReleaseInsideSnapshotWindow(t *testing.T) {
	clock := newFakeClock(time.Unix(1_700_000_000, 0))
	m := NewManager(Options{Now: clock.Now, NewTimer: clock.NewTimer})
	ctx := context.Background()

	a, err := m.Acquire(ctx, "alpha", "alpha run", "sess-a", 0, 0)
	if err != nil {
		t.Fatalf("alpha acquire: %v", err)
	}
	// Acquire calls NewTimer after it has dropped the mutex and
	// snapshotted the channel; releasing right there hits the window.
	clock.onNewTimer = func() {
		clock.onNewTimer = nil
		if err := m.Release(a.ID, ""); err != nil {
			t.Errorf("release inside the snapshot window: %v", err)
		}
	}

	res := startWaiter(ctx, m, "beta", "beta run", "sess-b", 0, 30)
	r := waitResult(t, res)
	if r.err != nil || r.lease == nil || r.lease.Holder != "beta" {
		t.Fatalf("waiter missed the release that landed before its select: %+v", r)
	}
	clock.assertNoArmedTimers(t)
}

// TestAcquireWaitContextCancelStopsTimer: a canceled ctx ends the
// wait with ctx.Err(), takes nothing and stops the timer.
func TestAcquireWaitContextCancelStopsTimer(t *testing.T) {
	clock := newFakeClock(time.Unix(1_700_000_000, 0))
	m := NewManager(Options{Now: clock.Now, NewTimer: clock.NewTimer})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if _, err := m.Acquire(context.Background(), "alpha", "alpha run", "sess-a", 0, 0); err != nil {
		t.Fatalf("alpha acquire: %v", err)
	}
	res := startWaiter(ctx, m, "beta", "beta run", "sess-b", 0, 30)
	clock.waitTimers(t, 1)

	cancel()
	r := waitResult(t, res)
	if r.lease != nil || !errors.Is(r.err, context.Canceled) || errors.Is(r.err, ErrHeld) {
		t.Fatalf("canceled waiter = %+v, want context.Canceled and no lease", r)
	}
	if st := m.Status("sess-a"); !st.Held || st.Holder != "alpha" {
		t.Fatalf("canceled waiter disturbed the lease: %+v", st)
	}
	clock.assertNoArmedTimers(t)
	if got := clock.stopped(); got != 1 {
		t.Fatalf("%d timer(s) were stopped, want 1", got)
	}
}
