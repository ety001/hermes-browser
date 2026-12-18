package lease

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"sync/atomic"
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

// TestAcquireIdleSetsAllFields pins the lease a free Manager grants on
// the direct path (wait == 0): every field comes from the call and the
// clock, the token is the documented 128-bit hex value, and a second
// grant after a release never reuses the first token.
func TestAcquireIdleSetsAllFields(t *testing.T) {
	start := time.Unix(1_700_000_000, 0)
	clock := newFakeClock(start)
	m := NewManager(Options{Now: clock.Now, NewTimer: clock.NewTimer})
	ctx := context.Background()

	l, err := m.Acquire(ctx, "alpha", "alpha run", "sess-a", 0, 0)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	if len(l.ID) != 32 {
		t.Fatalf("lease id %q is %d chars, want 32 (128-bit hex token)", l.ID, len(l.ID))
	}
	if _, err := hex.DecodeString(l.ID); err != nil {
		t.Fatalf("lease id %q is not hex: %v", l.ID, err)
	}
	if l.Holder != "alpha" || l.Purpose != "alpha run" || l.OwnerSession != "sess-a" {
		t.Fatalf("lease registration info = %+v, want holder/purpose/session from the call", l)
	}
	if !l.AcquiredAt.Equal(start) {
		t.Fatalf("acquired at %v, want %v (the frozen clock)", l.AcquiredAt, start)
	}
	if want := start.Add(DefaultTTL); !l.ExpiresAt.Equal(want) {
		t.Fatalf("expires at %v, want %v (default ttl)", l.ExpiresAt, want)
	}
	if err := m.Release(l.ID, ""); err != nil {
		t.Fatalf("release: %v", err)
	}

	second, err := m.Acquire(ctx, "beta", "beta run", "sess-b", 0, 0)
	if err != nil {
		t.Fatalf("second acquire: %v", err)
	}
	if second.ID == l.ID {
		t.Fatal("two grants reused one lease id")
	}
	if !second.AcquiredAt.Equal(start) || second.ExpiresAt != start.Add(DefaultTTL) {
		t.Fatalf("second lease = %+v, want the same frozen-clock window", second)
	}
}

// TestRenewPushesExpiryKeepsIdentity pins Renew (R2) on the injected
// clock. ExpiresAt moves to now + ttl — the caller's own ttl, the
// default when it asks for none, under the same bounds as Acquire —
// while the identity registered at acquisition (token, holder, purpose,
// session, AcquiredAt) stays put; and a renewed lease really outlives
// the expiry it was born with. Before this the only check of Renew's
// effect on time was TestSmoke's relative "later than before" on the
// real clock with the default ttl, so a Renew that ignored its ttl
// argument passed the suite.
func TestRenewPushesExpiryKeepsIdentity(t *testing.T) {
	ctx := context.Background()
	start := time.Unix(1_700_000_000, 0)

	cases := []struct {
		name    string
		byToken bool
		step    time.Duration // how far the clock moves before the renew
		ttlSecs int
		wantTTL time.Duration
	}{
		{"explicit ttl, by token", true, 4 * time.Second, 50, 50 * time.Second},
		{"default ttl, by session", false, time.Second, 0, DefaultTTL},
		{"ttl below MinTTL is raised, by token", true, time.Second, 1, MinTTL},
		{"ttl above MaxTTL is cut, by session", false, time.Second, math.MaxInt, DefaultMaxTTL},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clock := newFakeClock(start)
			m := NewManager(Options{Now: clock.Now, NewTimer: clock.NewTimer})
			a, err := m.Acquire(ctx, "alpha", "alpha run", "sess-a", 30, 0)
			if err != nil {
				t.Fatalf("acquire: %v", err)
			}

			clock.Advance(tc.step)
			leaseID, session := "", "sess-a"
			if tc.byToken {
				leaseID, session = a.ID, ""
			}
			r, err := m.Renew(ctx, leaseID, session, tc.ttlSecs)
			if err != nil {
				t.Fatalf("renew: %v", err)
			}
			if r.ID != a.ID || r.Holder != a.Holder || r.Purpose != a.Purpose ||
				r.OwnerSession != a.OwnerSession || !r.AcquiredAt.Equal(a.AcquiredAt) {
				t.Fatalf("renewed lease = %+v; want the identity registered at acquisition (%+v)", r, a)
			}
			want := start.Add(tc.step).Add(tc.wantTTL)
			if !r.ExpiresAt.Equal(want) {
				t.Fatalf("renewed lease expires at %v, want %v (now %v + %v)", r.ExpiresAt, want, start.Add(tc.step), tc.wantTTL)
			}
			// The Manager's state moved with the returned copy.
			if st := m.Status("sess-b"); !st.Held || st.Holder != "alpha" ||
				!st.ExpiresAt.Equal(want) || !st.AcquiredAt.Equal(start) {
				t.Fatalf("status after the renew = %+v; want acquired %v, expires %v", st, start, want)
			}
			clock.assertNoArmedTimers(t)
		})
	}

	t.Run("the renewed lease outlives the expiry it was born with", func(t *testing.T) {
		clock := newFakeClock(start)
		m := NewManager(Options{Now: clock.Now, NewTimer: clock.NewTimer})
		if _, err := m.Acquire(ctx, "alpha", "alpha run", "sess-a", 30, 0); err != nil {
			t.Fatalf("acquire: %v", err)
		}

		clock.Advance(29 * time.Second) // T+29s: one second before the original expiry.
		r, err := m.Renew(ctx, "", "sess-a", 0)
		if err != nil {
			t.Fatalf("renew: %v", err)
		}
		if want := start.Add(149 * time.Second); !r.ExpiresAt.Equal(want) {
			t.Fatalf("renewed lease expires at %v, want %v", r.ExpiresAt, want)
		}

		clock.Advance(time.Second) // T+30s: the instant the lease was born to die at.
		if st := m.Status("sess-b"); !st.Held || st.Holder != "alpha" || st.ExpiresInSecs != 119 {
			t.Fatalf("status at the original expiry after a renew = %+v, want still held with 119s left", st)
		}
		clock.Advance(118 * time.Second) // T+148s.
		if st := m.Status("sess-a"); !st.Held || !st.OwnerIsCaller || st.ExpiresInSecs != 1 {
			t.Fatalf("status 1s before the renewed expiry = %+v, want held by the caller with 1s left", st)
		}
		clock.Advance(time.Second) // T+149s: the renewed expiry.
		assertLeaseGone(t, m)
		clock.assertNoArmedTimers(t)
	})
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

// assertLeaseGone fails the test unless every caller — the holder's
// session, a stranger's and a session-less one — sees the zero Status.
func assertLeaseGone(t *testing.T, m *Manager) {
	t.Helper()
	for _, session := range []string{"", "sess-a", "sess-b"} {
		if st := m.Status(session); st != (Status{}) {
			t.Fatalf("status as seen by %q = %+v, want the zero Status", session, st)
		}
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

// heldManager builds a Manager on an injected clock whose only lease
// is alpha's, taken with the minimum TTL at the instant the clock
// starts. The clock is left at that start, so a test can move it to
// ExpiresAt — or just short of it — without a Manager call in between.
func heldManager(t *testing.T) (*fakeClock, *Manager, *Lease) {
	t.Helper()
	clock := newFakeClock(time.Unix(1_700_000_000, 0))
	m := NewManager(Options{Now: clock.Now, NewTimer: clock.NewTimer})
	a, err := m.Acquire(context.Background(), "alpha", "alpha run", "sess-a", int(MinTTL/time.Second), 0)
	if err != nil {
		t.Fatalf("alpha acquire: %v", err)
	}
	if want := clock.Now().Add(MinTTL); !a.ExpiresAt.Equal(want) {
		t.Fatalf("alpha expires at %v, want %v", a.ExpiresAt, want)
	}
	return clock, m, a
}

// assertTakeoverAtExpiry has beta take a lease that has just died and
// checks the grant is fresh: a new token stamped at the expiry
// instant, after which alpha's token and session are both dead.
func assertTakeoverAtExpiry(t *testing.T, m *Manager, dead *Lease) {
	t.Helper()
	ctx := context.Background()
	b, err := m.Acquire(ctx, "beta", "beta run", "sess-b", 0, 0)
	if err != nil {
		t.Fatalf("beta acquire after expiry: %v", err)
	}
	if b.ID == "" || b.ID == dead.ID || b.Holder != "beta" || b.Purpose != "beta run" || b.OwnerSession != "sess-b" {
		t.Fatalf("takeover lease = %+v, want fresh registration for beta", b)
	}
	if !b.AcquiredAt.Equal(dead.ExpiresAt) {
		t.Fatalf("takeover acquired at %v, want %v (the expiry instant)", b.AcquiredAt, dead.ExpiresAt)
	}
	if st := m.Status("sess-b"); !st.Held || !st.OwnerIsCaller || st.Holder != "beta" {
		t.Fatalf("status for beta after the takeover = %+v", st)
	}
	if st := m.Status("sess-a"); !st.Held || st.Holder != "beta" || st.OwnerIsCaller {
		t.Fatalf("status for the expired holder after the takeover = %+v", st)
	}
	if _, err := m.Renew(ctx, dead.ID, "", 0); !errors.Is(err, ErrNotOwner) {
		t.Fatalf("renew with the dead token after the takeover = %v, want ErrNotOwner", err)
	}
	if _, err := m.Renew(ctx, "", "sess-a", 0); !errors.Is(err, ErrNotOwner) {
		t.Fatalf("renew by the expired holder's session after the takeover = %v, want ErrNotOwner", err)
	}
	if err := m.Release(dead.ID, ""); !errors.Is(err, ErrNotOwner) {
		t.Fatalf("release with the dead token after the takeover = %v, want ErrNotOwner", err)
	}
}

// TestExpiredLeaseTakenByNextCaller pins the lazy-expiry contract (R3)
// on the direct paths, with no waiter involved. One nanosecond before
// ExpiresAt the lease is fully alive; at the instant itself it is dead
// and the first access afterwards — whichever entry point that is —
// performs the cleanup: a read reports nobody holding, the expired
// holder's renew and release are refused, and an acquire takes over
// with a fresh token stamped at the expiry instant. Each entry point is
// exercised as that first access on its own Manager, so none of them
// can lean on another one's cleanup. The Manager never arms a timer
// for any of this: there is no sweeper behind the lazy judgment.
func TestExpiredLeaseTakenByNextCaller(t *testing.T) {
	ctx := context.Background()

	t.Run("nothing was ever held", func(t *testing.T) {
		clock := newFakeClock(time.Unix(1_700_000_000, 0))
		m := NewManager(Options{Now: clock.Now, NewTimer: clock.NewTimer})
		if _, err := m.Renew(ctx, "", "anyone", 0); !errors.Is(err, ErrNotOwner) {
			t.Fatalf("renew with nothing ever held = %v, want ErrNotOwner", err)
		}
		if err := m.Release("", "anyone"); !errors.Is(err, ErrNotOwner) {
			t.Fatalf("release with nothing ever held = %v, want ErrNotOwner", err)
		}
		assertLeaseGone(t, m)
		clock.assertNoArmedTimers(t)
	})

	t.Run("one nanosecond before expiry", func(t *testing.T) {
		clock, m, _ := heldManager(t)
		clock.Advance(MinTTL - time.Nanosecond)

		if st := m.Status("sess-b"); !st.Held || st.Holder != "alpha" {
			t.Fatalf("status 1ns before expiry = %+v, want still held by alpha", st)
		}
		if _, err := m.Renew(ctx, "", "sess-b", 0); !errors.Is(err, ErrNotOwner) {
			t.Fatalf("stranger renew 1ns before expiry = %v, want ErrNotOwner", err)
		}
		if _, err := m.Acquire(ctx, "beta", "beta run", "sess-b", 0, 0); !errors.Is(err, ErrHeld) {
			t.Fatalf("beta acquire 1ns before expiry = %v, want ErrHeld", err)
		}
		if st := m.Status("sess-a"); !st.Held || st.Holder != "alpha" || !st.OwnerIsCaller {
			t.Fatalf("alpha's lease was disturbed 1ns before expiry: %+v", st)
		}
		clock.assertNoArmedTimers(t)
	})

	// Every entry point but Acquire, each as the first access after
	// expiry on its own Manager.
	entries := []struct {
		name  string
		first func(t *testing.T, m *Manager, a *Lease)
	}{
		{"Status by a stranger", func(t *testing.T, m *Manager, a *Lease) {
			if st := m.Status("sess-b"); st != (Status{}) {
				t.Fatalf("status by a stranger at the expiry instant = %+v, want the zero Status", st)
			}
		}},
		{"Status by the expired holder's session", func(t *testing.T, m *Manager, a *Lease) {
			if st := m.Status("sess-a"); st != (Status{}) {
				t.Fatalf("status by the expired holder at the expiry instant = %+v, want the zero Status", st)
			}
		}},
		{"Renew by the expired holder's token", func(t *testing.T, m *Manager, a *Lease) {
			if l, err := m.Renew(ctx, a.ID, "", 0); !errors.Is(err, ErrNotOwner) {
				t.Fatalf("renew with the expired token = %+v, %v; want no lease and ErrNotOwner", l, err)
			}
		}},
		{"Renew by the expired holder's session", func(t *testing.T, m *Manager, a *Lease) {
			if l, err := m.Renew(ctx, "", "sess-a", 0); !errors.Is(err, ErrNotOwner) {
				t.Fatalf("renew by the expired holder's session = %+v, %v; want no lease and ErrNotOwner", l, err)
			}
		}},
		{"Release by the expired holder's token", func(t *testing.T, m *Manager, a *Lease) {
			if err := m.Release(a.ID, ""); !errors.Is(err, ErrNotOwner) {
				t.Fatalf("release with the expired token = %v, want ErrNotOwner: the holder must learn its lease died", err)
			}
		}},
		{"Release by the expired holder's session", func(t *testing.T, m *Manager, a *Lease) {
			if err := m.Release("", "sess-a"); !errors.Is(err, ErrNotOwner) {
				t.Fatalf("release by the expired holder's session = %v, want ErrNotOwner", err)
			}
		}},
	}
	for _, tc := range entries {
		t.Run(tc.name+" is the first access after expiry", func(t *testing.T) {
			clock, m, a := heldManager(t)
			clock.Advance(MinTTL) // Exactly ExpiresAt; nobody has looked since.

			tc.first(t, m, a)

			// The cleanup really happened — nothing is held, and the
			// next caller takes over as if the lease had never existed.
			assertLeaseGone(t, m)
			assertTakeoverAtExpiry(t, m, a)
			clock.assertNoArmedTimers(t)
		})
	}

	t.Run("Acquire by a stranger is the first access after expiry", func(t *testing.T) {
		clock, m, a := heldManager(t)
		clock.Advance(MinTTL)
		assertTakeoverAtExpiry(t, m, a)
		clock.assertNoArmedTimers(t)
	})

	t.Run("Acquire by the expired holder's own session is the first access after expiry", func(t *testing.T) {
		clock, m, a := heldManager(t)
		clock.Advance(MinTTL)

		// The dead lease must not be mistaken for the caller's own: an
		// idempotent renew here would resurrect it under the old token.
		b, err := m.Acquire(ctx, "alpha", "second run", "sess-a", 0, 0)
		if err != nil {
			t.Fatalf("re-acquire by the expired holder: %v", err)
		}
		if b.ID == "" || b.ID == a.ID {
			t.Fatalf("re-acquire by the expired holder = lease %q, want a fresh token (the dead one was %q)", b.ID, a.ID)
		}
		if b.Holder != "alpha" || b.Purpose != "second run" || b.OwnerSession != "sess-a" {
			t.Fatalf("re-acquire by the expired holder = %+v, want the new registration", b)
		}
		if want := a.ExpiresAt.Add(DefaultTTL); !b.AcquiredAt.Equal(a.ExpiresAt) || !b.ExpiresAt.Equal(want) {
			t.Fatalf("fresh lease runs %v → %v, want %v → %v (stamped at the expiry instant)",
				b.AcquiredAt, b.ExpiresAt, a.ExpiresAt, want)
		}
		if st := m.Status("sess-a"); !st.Held || st.Holder != "alpha" || !st.OwnerIsCaller {
			t.Fatalf("status after the fresh grant = %+v", st)
		}
		clock.assertNoArmedTimers(t)
	})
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

// TestAcquireReturnsCopy: the Lease handed out by every path is a
// copy; writing through it must not reach the Manager's state.
func TestAcquireReturnsCopy(t *testing.T) {
	clock := newFakeClock(time.Unix(1_700_000_000, 0))
	m := NewManager(Options{Now: clock.Now, NewTimer: clock.NewTimer})
	ctx := context.Background()

	l, err := m.Acquire(ctx, "alpha", "run", "sess-a", 0, 0)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	id := l.ID
	l.Holder, l.ID, l.OwnerSession, l.ExpiresAt = "forged", "forged", "evil", l.AcquiredAt.Add(-time.Hour)

	want := Status{Held: true, Holder: "alpha", Purpose: "run", OwnerIsCaller: true, ExpiresInSecs: 120}
	if st := m.Status("sess-a"); st.Holder != want.Holder || st.OwnerIsCaller != want.OwnerIsCaller || st.ExpiresInSecs != want.ExpiresInSecs {
		t.Fatalf("status after writing through the returned lease = %+v, want %+v", st, want)
	}

	renewed, err := m.Renew(ctx, id, "", 0)
	if err != nil || renewed.Holder != "alpha" || renewed.ID != id {
		t.Fatalf("renew with the real id after the forgery = %+v, %v", renewed, err)
	}
	renewed.ExpiresAt = time.Time{}
	again, err := m.Acquire(ctx, "alpha", "run", "sess-a", 0, 0)
	if err != nil || again.ID != id {
		t.Fatalf("idempotent re-acquire = %+v, %v; want id %s", again, err, id)
	}
	again.ID = "forged"
	if st := m.Status("sess-a"); st.ExpiresInSecs != 120 || !st.Held {
		t.Fatalf("status after writing through renewed/re-acquired leases = %+v", st)
	}
	if err := m.Release(id, ""); err != nil {
		t.Fatalf("release with the real id: %v", err)
	}
}

// TestAcquireCanceledContextTakesNothing: a ctx that is already
// canceled makes Acquire return ctx.Err() without touching the lease,
// whether the lease is free (it must not be taken) or held (the
// answer is the cancellation, not ErrHeld).
func TestAcquireCanceledContextTakesNothing(t *testing.T) {
	clock := newFakeClock(time.Unix(1_700_000_000, 0))
	m := NewManager(Options{Now: clock.Now, NewTimer: clock.NewTimer})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if l, err := m.Acquire(ctx, "gone", "run", "sess-gone", 0, 0); l != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("acquire with a canceled ctx on a free lease = %+v, %v; want no lease and context.Canceled", l, err)
	}
	if st := m.Status("sess-gone"); st.Held {
		t.Fatalf("a canceled caller left a lease behind: %+v", st)
	}

	if _, err := m.Acquire(context.Background(), "holder", "run", "sess-h", 0, 0); err != nil {
		t.Fatalf("holder acquire: %v", err)
	}
	if l, err := m.Acquire(ctx, "gone", "run", "sess-gone", 0, 30); l != nil || !errors.Is(err, context.Canceled) || errors.Is(err, ErrHeld) {
		t.Fatalf("waiting acquire with a canceled ctx = %+v, %v; want no lease and context.Canceled", l, err)
	}
	clock.assertNoArmedTimers(t)
}

// TestNilContextAndEmptyHolder: a nil ctx means Background; an empty
// holder is refused and takes nothing.
func TestNilContextAndEmptyHolder(t *testing.T) {
	m := NewManager(Options{})
	l, err := m.Acquire(nil, "alpha", "run", "", 0, 0)
	if err != nil {
		t.Fatalf("acquire with nil ctx: %v", err)
	}
	if _, err := m.Renew(nil, l.ID, "", 0); err != nil {
		t.Fatalf("renew with nil ctx: %v", err)
	}
	if err := m.Release(l.ID, ""); err != nil {
		t.Fatalf("release: %v", err)
	}

	if l, err := m.Acquire(nil, "", "run", "sess-a", 0, 0); l != nil || err == nil {
		t.Fatalf("acquire with an empty holder = %+v, %v; want an error and no lease", l, err)
	}
	if st := m.Status("sess-a"); st.Held {
		t.Fatalf("an empty-holder acquire took the lease: %+v", st)
	}
}

func TestClampTTL(t *testing.T) {
	cases := []struct {
		name    string
		opts    Options
		ttlSecs int
		want    time.Duration
	}{
		{"zero options use the default", Options{}, 0, DefaultTTL},
		{"negative ttl means the default", Options{DefaultTTL: 45 * time.Second}, -5, 45 * time.Second},
		{"below MinTTL is raised", Options{}, 1, MinTTL},
		{"explicit value inside the range", Options{}, 300, 300 * time.Second},
		{"above MaxTTL is cut", Options{}, 601, DefaultMaxTTL},
		{"absurd ttl is cut, not overflowed", Options{}, math.MaxInt, DefaultMaxTTL},
		{"default above MaxTTL is cut", Options{DefaultTTL: 700 * time.Second}, 0, DefaultMaxTTL},
		{"MaxTTL below MinTTL wins", Options{MaxTTL: 5 * time.Second}, 0, 5 * time.Second},
		{"sub-second MaxTTL is kept exactly", Options{MaxTTL: 15*time.Second + 500*time.Millisecond}, 600, 15*time.Second + 500*time.Millisecond},
		{"sub-second MaxTTL below MinTTL still wins", Options{MaxTTL: 500 * time.Millisecond}, 0, 500 * time.Millisecond},
		{"absurd MaxTTL is not overflowed", Options{MaxTTL: math.MaxInt64}, math.MaxInt32, time.Duration(math.MaxInt32) * time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clock := newFakeClock(time.Unix(1_700_000_000, 0))
			opts := tc.opts
			opts.Now, opts.NewTimer = clock.Now, clock.NewTimer
			m := NewManager(opts)

			l, err := m.Acquire(context.Background(), "holder", "run", "sess", tc.ttlSecs, 0)
			if err != nil {
				t.Fatalf("acquire: %v", err)
			}
			if got := l.ExpiresAt.Sub(l.AcquiredAt); got != tc.want {
				t.Fatalf("effective ttl = %v, want %v", got, tc.want)
			}
			if err := m.Release(l.ID, ""); err != nil {
				t.Fatalf("release: %v", err)
			}
		})
	}
}

func TestClampWait(t *testing.T) {
	cases := []struct {
		name     string
		opts     Options
		waitSecs int
		want     time.Duration
	}{
		{"negative wait is 0", Options{}, -1, 0},
		{"zero wait", Options{}, 0, 0},
		{"inside MaxWait", Options{}, 5, 5 * time.Second},
		{"above MaxWait is cut", Options{}, 31, DefaultMaxWait},
		{"absurd wait is cut, not overflowed", Options{}, math.MaxInt, DefaultMaxWait},
		{"zero MaxWait means the default", Options{MaxWait: 0}, 45, DefaultMaxWait},
		{"negative MaxWait means the default", Options{MaxWait: -time.Second}, 45, DefaultMaxWait},
		{"sub-second MaxWait is kept exactly", Options{MaxWait: 300 * time.Millisecond}, 1, 300 * time.Millisecond},
		{"MaxWait with a fraction is not truncated", Options{MaxWait: 1500 * time.Millisecond}, 60, 1500 * time.Millisecond},
		{"absurd MaxWait is not overflowed", Options{MaxWait: math.MaxInt64}, math.MaxInt32, time.Duration(math.MaxInt32) * time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := waitBudget(t, tc.opts, tc.waitSecs); got != tc.want {
				t.Fatalf("effective wait = %v, want %v", got, tc.want)
			}
		})
	}
}

// waitBudget measures how long a waiter with waitSecs would block
// before its wait deadline. The holder takes an effectively endless
// lease, so the timer the waiter arms tracks its own deadline rather
// than the lease expiry; a waiter that returns without arming a timer
// has a zero budget.
func waitBudget(t *testing.T, opts Options, waitSecs int) time.Duration {
	t.Helper()
	start := time.Unix(1_700_000_000, 0)
	clock := newFakeClock(start)
	opts.Now, opts.NewTimer = clock.Now, clock.NewTimer
	opts.MaxTTL = math.MaxInt64
	m := NewManager(opts)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if _, err := m.Acquire(ctx, "holder", "hold", "sess-holder", math.MaxInt32, 0); err != nil {
		t.Fatalf("holder acquire: %v", err)
	}
	res := startWaiter(ctx, m, "waiter", "probe", "sess-waiter", 0, waitSecs)

	budget := time.Now().Add(5 * time.Second)
	for len(clock.liveDeadlines()) == 0 {
		select {
		case r := <-res:
			if r.lease != nil || !errors.Is(r.err, ErrHeld) {
				t.Fatalf("waiter returned without arming a timer: %+v, want an immediate ErrHeld", r)
			}
			return 0
		default:
		}
		if time.Now().After(budget) {
			t.Fatalf("waiter neither armed a timer nor returned within 5s")
		}
		time.Sleep(time.Millisecond)
	}
	got := clock.liveDeadlines()[0].Sub(start)

	cancel()
	if r := waitResult(t, res); r.lease != nil || !errors.Is(r.err, context.Canceled) {
		t.Fatalf("waiter after cancel = %+v, %v; want context.Canceled", r.lease, r.err)
	}
	clock.assertNoArmedTimers(t)
	return got
}

func TestSecsUntilRoundsUp(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	cases := []struct {
		left time.Duration
		want int
	}{
		{-time.Second, 0},
		{0, 0},
		{time.Nanosecond, 1},
		{time.Second - time.Nanosecond, 1},
		{time.Second, 1},
		{time.Second + time.Nanosecond, 2},
		{119 * time.Second, 119},
		{120*time.Second + 500*time.Millisecond, 121},
		{math.MaxInt64, int((math.MaxInt64 / time.Second) + 1)},
	}
	for _, tc := range cases {
		if got := secsUntil(now, now.Add(tc.left)); got != tc.want {
			t.Fatalf("secsUntil(%v) = %d, want %d", tc.left, got, tc.want)
		}
	}
}

// TestStatusExpiresInSecsAtBoundary: the last nanosecond before
// expiry still reports 1, the expiry instant itself reports nothing.
func TestStatusExpiresInSecsAtBoundary(t *testing.T) {
	clock := newFakeClock(time.Unix(1_700_000_000, 0))
	m := NewManager(Options{Now: clock.Now, NewTimer: clock.NewTimer})
	if _, err := m.Acquire(context.Background(), "alpha", "run", "sess-a", 120, 0); err != nil {
		t.Fatalf("acquire: %v", err)
	}
	if got := m.Status("").ExpiresInSecs; got != 120 {
		t.Fatalf("expires_in_s right after acquire = %d, want 120", got)
	}
	clock.Advance(119 * time.Second)
	if got := m.Status("").ExpiresInSecs; got != 1 {
		t.Fatalf("expires_in_s 1s before expiry = %d, want 1", got)
	}
	clock.Advance(time.Second - time.Nanosecond)
	if st := m.Status(""); !st.Held || st.ExpiresInSecs != 1 {
		t.Fatalf("status 1ns before expiry = %+v, want held with expires_in_s 1", st)
	}
	clock.Advance(time.Nanosecond)
	if st := m.Status("sess-a"); st != (Status{}) {
		t.Fatalf("status at the expiry instant = %+v, want the zero Status", st)
	}
}

// TestErrorTypes pins the error contract the handler (P1-4) and the
// CLI (P1-8) will build on: ErrHeld through errors.Is and a
// *HeldError through errors.As, ErrNotOwner detectable through
// errors.Is when wrapped, and no lease id in any error text.
func TestErrorTypes(t *testing.T) {
	clock := newFakeClock(time.Unix(1_700_000_000, 0))
	m := NewManager(Options{Now: clock.Now, NewTimer: clock.NewTimer})
	ctx := context.Background()

	a, err := m.Acquire(ctx, "alpha", "aws sso", "sess-a", 0, 0)
	if err != nil {
		t.Fatalf("alpha acquire: %v", err)
	}
	_, err = m.Acquire(ctx, "beta", "beta run", "sess-b", 0, 0)
	if !errors.Is(err, ErrHeld) {
		t.Fatalf("acquire while held = %v, want ErrHeld", err)
	}
	var he *HeldError
	if !errors.As(err, &he) {
		t.Fatalf("acquire while held = %v, want a *HeldError", err)
	}
	if want := "lease held by another holder: holder=alpha purpose=aws sso expires_in_s=120"; err.Error() != want {
		t.Fatalf("held error text = %q, want %q", err.Error(), want)
	}

	notOwner := func(name string, err error) {
		t.Helper()
		if !errors.Is(err, ErrNotOwner) {
			t.Fatalf("%s = %v, want ErrNotOwner", name, err)
		}
		if strings.Contains(err.Error(), a.ID) {
			t.Fatalf("%s leaks the lease id: %v", name, err)
		}
	}
	notOwner("renew by a stranger session", func() error { _, err := m.Renew(ctx, "", "sess-b", 0); return err }())
	notOwner("renew with a wrong token", func() error { _, err := m.Renew(ctx, "wrong", "", 0); return err }())
	notOwner("release by a stranger session", m.Release("", "sess-b"))

	if err := m.Release(a.ID, ""); err != nil {
		t.Fatalf("holder release: %v", err)
	}
	notOwner("renew with nothing held", func() error { _, err := m.Renew(ctx, a.ID, "", 0); return err }())
	notOwner("release with nothing held", m.Release(a.ID, ""))
}

// TestAuthPaths walks §3.2: a session-bound lease is renewed and
// released by session or by lease_id, a session-less lease only by
// lease_id, an empty session never matches, and Status is readable by
// every session while deciding owner_is_caller by session alone.
func TestAuthPaths(t *testing.T) {
	clock := newFakeClock(time.Unix(1_700_000_000, 0))
	m := NewManager(Options{Now: clock.Now, NewTimer: clock.NewTimer})
	ctx := context.Background()

	// Nothing held yet: every caller sees the zero Status.
	assertLeaseGone(t, m)

	mustRenew := func(name, leaseID, session string) {
		t.Helper()
		if _, err := m.Renew(ctx, leaseID, session, 0); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	deniedRenew := func(name, leaseID, session string) {
		t.Helper()
		if _, err := m.Renew(ctx, leaseID, session, 0); !errors.Is(err, ErrNotOwner) {
			t.Fatalf("%s = %v, want ErrNotOwner", name, err)
		}
	}

	start := clock.Now()
	a, err := m.Acquire(ctx, "alpha", "run", "sess-a", 0, 0)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}

	// Session-bound lease.
	mustRenew("renew by session", "", "sess-a")
	mustRenew("renew by token from a session-less caller", a.ID, "")
	mustRenew("renew by token from another session", a.ID, "sess-b")
	deniedRenew("renew by another session", "", "sess-b")
	deniedRenew("renew with a wrong token despite the right session", "wrong", "sess-a")
	deniedRenew("renew with no token and no session", "", "")

	clock.Advance(time.Second)
	again, err := m.Acquire(ctx, "alpha-again", "second step", "sess-a", 300, 0)
	if err != nil || again.ID != a.ID || again.Holder != "alpha" || again.Purpose != "run" ||
		!again.ExpiresAt.Equal(start.Add(301*time.Second)) {
		t.Fatalf("idempotent re-acquire = %+v, %v; want lease %s renewed to %v", again, err, a.ID, start.Add(301*time.Second))
	}

	// Status is readable by any session (R5) — alpha's registration
	// shows through to strangers and to a session-less caller alike —
	// and only owner_is_caller depends on who is asking.
	for _, v := range []struct {
		session string
		owner   bool
	}{{"sess-a", true}, {"sess-b", false}, {"", false}} {
		st := m.Status(v.session)
		if !st.Held || st.Holder != "alpha" || st.Purpose != "run" || st.OwnerIsCaller != v.owner {
			t.Fatalf("status as seen by %q = %+v, want alpha's lease readable with owner_is_caller=%v", v.session, st, v.owner)
		}
	}

	denied := func(name string, err error) {
		t.Helper()
		if !errors.Is(err, ErrNotOwner) {
			t.Fatalf("%s = %v, want ErrNotOwner", name, err)
		}
	}
	denied("release by another session", m.Release("", "sess-b"))
	denied("release with no token and no session", m.Release("", ""))
	// A given lease_id is authoritative for Release exactly as for Renew:
	// the owning session presenting a wrong token is still rejected.
	denied("release with a wrong token despite the right session", m.Release("wrong", "sess-a"))
	if err := m.Release("", "sess-a"); err != nil {
		t.Fatalf("release by session: %v", err)
	}

	// Session-less lease (the CLI face): only the token works.
	b, err := m.Acquire(ctx, "cli", "shell", "", 0, 0)
	if err != nil {
		t.Fatalf("session-less acquire: %v", err)
	}
	deniedRenew("renew of a session-less lease by session", "", "sess-a")
	deniedRenew("renew of a session-less lease with an empty session", "", "")
	mustRenew("renew of a session-less lease by token", b.ID, "any-session")
	if st := m.Status("any-session"); st.OwnerIsCaller || st.Holder != "cli" {
		t.Fatalf("status of a session-less lease = %+v, want owner_is_caller=false", st)
	}
	if _, err := m.Acquire(ctx, "cli", "shell", "", 0, 0); !errors.Is(err, ErrHeld) {
		t.Fatalf("a session-less holder re-acquiring = %v, want ErrHeld (it must renew by token)", err)
	}
	denied("release of a session-less lease by session", m.Release("", "any-session"))
	if err := m.Release(b.ID, ""); err != nil {
		t.Fatalf("release by token: %v", err)
	}
	// Released: back to the zero Status for every caller.
	assertLeaseGone(t, m)
	clock.assertNoArmedTimers(t)
}

// TestConcurrentAcquireExactlyOneWins is the P1-3 DoD: 64 goroutines
// race for one free lease and exactly one of them gets it.
func TestConcurrentAcquireExactlyOneWins(t *testing.T) {
	clock := newFakeClock(time.Unix(1_700_000_000, 0))
	m := NewManager(Options{Now: clock.Now})
	const n = 64

	var wg sync.WaitGroup
	results := make(chan error, n)
	gate := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-gate
			_, err := m.Acquire(context.Background(), fmt.Sprintf("w%d", i), "race", fmt.Sprintf("s%d", i), 0, 0)
			results <- err
		}(i)
	}
	close(gate)
	wg.Wait()
	close(results)

	var wins, held int
	for err := range results {
		switch {
		case err == nil:
			wins++
		case errors.Is(err, ErrHeld):
			held++
		default:
			t.Fatalf("unexpected error from a racer: %v", err)
		}
	}
	if wins != 1 || held != n-1 {
		t.Fatalf("%d racer(s) won and %d were refused, want exactly 1 and %d", wins, held, n-1)
	}
	if st := m.Status(""); !st.Held {
		t.Fatalf("nobody holds the lease after the race: %+v", st)
	}
}

// holderLog records who currently believes it holds the lease, so a
// stress test can prove the Manager never granted it twice. A holder
// deregisters itself before calling Release and re-checks after a
// successful release that nobody who registered earlier is still
// registered. Under a correct Manager both checks hold, because a new
// grant can only follow the previous holder's release, which follows
// its deregistration.
type holderLog struct {
	mu   sync.Mutex
	seq  uint64
	open map[string]uint64 // lease ID → sequence number at registration
}

func newHolderLog() *holderLog { return &holderLog{open: map[string]uint64{}} }

// registered records that id was just acquired and describes the
// violation if another holder has not released yet.
func (h *holderLog) registered(id string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.seq++
	var violation string
	for other := range h.open {
		violation = fmt.Sprintf("lease granted to %q while %q still held it", id, other)
		break
	}
	h.open[id] = h.seq
	return violation
}

// releasing deregisters id and returns the sequence number the
// release call starts at.
func (h *holderLog) releasing(id string) uint64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.open, id)
	h.seq++
	return h.seq
}

// releasedOK is called when Release succeeded; it describes the
// violation if a holder that registered before that release call is
// still registered.
func (h *holderLog) releasedOK(since uint64) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	for other, at := range h.open {
		if at < since {
			return fmt.Sprintf("release succeeded while %q, registered earlier, still held the lease", other)
		}
	}
	return ""
}

// problemLog collects failures from worker goroutines, where Fatal
// is not allowed.
type problemLog struct {
	mu       sync.Mutex
	problems []string
}

func (p *problemLog) add(format string, args ...any) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.problems = append(p.problems, fmt.Sprintf(format, args...))
}

func (p *problemLog) report(t *testing.T) {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.problems) > 0 {
		t.Fatalf("%d problem(s):\n  %s", len(p.problems), strings.Join(p.problems, "\n  "))
	}
}

// TestConcurrentStressFrozenClock hammers Acquire, Renew and Release
// from 64 goroutines. The frozen clock makes the lease unexpirable,
// so every outcome is attributable to the workers' own calls and the
// checks below are exact: while you hold the lease nothing can take it
// from you (renew and re-acquire succeed with the same ID), and when
// you do not hold it every owner-only call is refused.
func TestConcurrentStressFrozenClock(t *testing.T) {
	clock := newFakeClock(time.Unix(1_700_000_000, 0))
	m := NewManager(Options{Now: clock.Now})
	const workers, iters = 64, 150

	var acquired, released atomic.Int64
	var problems problemLog
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			ctx := context.Background()
			holder, session := fmt.Sprintf("w%d", w), fmt.Sprintf("s%d", w)
			for i := 0; i < iters; i++ {
				l, err := m.Acquire(ctx, holder, "stress", session, 0, 0)
				if errors.Is(err, ErrHeld) {
					// Someone else holds it: owner-only calls must all be refused.
					if _, err := m.Renew(ctx, "not-a-token", "", 0); !errors.Is(err, ErrNotOwner) {
						problems.add("%s: renew by a stranger = %v, want ErrNotOwner", holder, err)
						return
					}
					if _, err := m.Renew(ctx, "", "", 0); !errors.Is(err, ErrNotOwner) {
						problems.add("%s: renew without identity = %v, want ErrNotOwner", holder, err)
						return
					}
					if err := m.Release("not-a-token", ""); !errors.Is(err, ErrNotOwner) {
						problems.add("%s: release by a stranger = %v, want ErrNotOwner", holder, err)
						return
					}
					if st := m.Status(session); st.OwnerIsCaller {
						problems.add("%s: refused as a stranger but status says owner: %+v", holder, st)
						return
					}
					continue
				}
				if err != nil {
					problems.add("%s: acquire = %v", holder, err)
					return
				}
				acquired.Add(1)

				// We hold it and nobody can take it away.
				renewed, err := m.Renew(ctx, l.ID, "", 0)
				if err != nil || renewed.ID != l.ID {
					problems.add("%s: renew of own lease = %+v, %v", holder, renewed, err)
					return
				}
				again, err := m.Acquire(ctx, holder, "stress", session, 0, 0)
				if err != nil || again.ID != l.ID || again.Holder != holder {
					problems.add("%s: idempotent re-acquire = %+v, %v; want lease %s", holder, again, err, l.ID)
					return
				}
				if err := m.Release("", session+"x"); !errors.Is(err, ErrNotOwner) {
					problems.add("%s: release by a look-alike session = %v, want ErrNotOwner", holder, err)
					return
				}
				if err := m.Release("", session); err != nil {
					problems.add("%s: release of own lease = %v", holder, err)
					return
				}
				released.Add(1)
				if err := m.Release(l.ID, ""); !errors.Is(err, ErrNotOwner) {
					problems.add("%s: second release = %v, want ErrNotOwner", holder, err)
					return
				}
			}
		}(w)
	}
	wg.Wait()
	problems.report(t)

	if got := acquired.Load(); got != released.Load() {
		t.Fatalf("%d successful acquires but %d successful releases", got, released.Load())
	}
	if st := m.Status(""); st.Held {
		t.Fatalf("lease still held after every worker finished: %+v", st)
	}
}

// TestConcurrentWaitersHandOver exercises the real-timer wait path
// under contention: 32 waiters park on a held lease, the holder
// releases, and the lease is then handed from waiter to waiter while
// the rest go back to sleep. No waiter may be granted the lease while
// another one still holds it, nobody may be forgotten, and the lease
// must end up free.
func TestConcurrentWaitersHandOver(t *testing.T) {
	m := NewManager(Options{MaxWait: time.Second}) // real clock, real timers
	ctx := context.Background()
	log := newHolderLog()

	first, err := m.Acquire(ctx, "first", "warmup", "sess-first", 0, 0)
	if err != nil {
		t.Fatalf("first acquire: %v", err)
	}
	if v := log.registered(first.ID); v != "" {
		t.Fatal(v)
	}

	const waiters = 32
	var acquired, released, timedOut atomic.Int64
	var problems problemLog
	var wg sync.WaitGroup
	gate := make(chan struct{})
	for i := 0; i < waiters; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-gate
			l, err := m.Acquire(ctx, fmt.Sprintf("w%d", i), "handover", fmt.Sprintf("s%d", i), 0, 1)
			switch {
			case errors.Is(err, ErrHeld):
				timedOut.Add(1)
				return
			case err != nil:
				problems.add("waiter %d: %v", i, err)
				return
			}
			if v := log.registered(l.ID); v != "" {
				problems.add("waiter %d: %s", i, v)
			}
			acquired.Add(1)
			// Hold briefly so the rest pile up on the broadcast again.
			time.Sleep(5 * time.Millisecond)
			since := log.releasing(l.ID)
			if err := m.Release(l.ID, ""); err != nil {
				problems.add("waiter %d: releasing own lease: %v", i, err)
				return
			}
			released.Add(1)
			if v := log.releasedOK(since); v != "" {
				problems.add("waiter %d: %s", i, v)
			}
		}(i)
	}
	close(gate)
	time.Sleep(20 * time.Millisecond)

	since := log.releasing(first.ID)
	if err := m.Release(first.ID, ""); err != nil {
		t.Fatalf("first release: %v", err)
	}
	if v := log.releasedOK(since); v != "" {
		t.Fatal(v)
	}
	wg.Wait()
	problems.report(t)

	if got := acquired.Load(); got == 0 {
		t.Fatal("no waiter ever took the released lease")
	}
	if got := acquired.Load(); got != released.Load() {
		t.Fatalf("%d waiters acquired the lease but %d released it", got, released.Load())
	}
	t.Logf("handovers: %d acquired, %d timed out", acquired.Load(), timedOut.Load())
	if st := m.Status(""); st.Held {
		t.Fatalf("lease still held after every waiter returned: %+v", st)
	}
}
