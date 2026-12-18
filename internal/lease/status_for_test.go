package lease

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

// StatusFor is the read-only query behind input_lease_status (P1-8):
// everything Status reports, with owner_is_caller decided for a caller
// that presents a lease_id token and/or a session identity. These tests
// pin the three properties the MCP handler relies on: the token is
// authoritative, the answer tracks every state change immediately, and
// it never disagrees with what Renew / Release would decide for the
// same caller.

// newStatusManager builds a Manager on a fake clock.
func newStatusManager(t *testing.T, start time.Time) (*fakeClock, *Manager) {
	t.Helper()
	clock := newFakeClock(start)
	m := NewManager(Options{Now: clock.Now, NewTimer: clock.NewTimer})
	t.Cleanup(func() { clock.assertNoArmedTimers(t) })
	return clock, m
}

// TestStatusForTokenIsAuthoritative (§3.2: "a given lease_id is validated
// as a token, nothing else"): with a token presented, only the token
// decides — true from any session and from no session at all, false for
// a wrong token even when the calling session owns the lease. Without a
// token the session decides, as Status always did.
func TestStatusForTokenIsAuthoritative(t *testing.T) {
	_, m := newStatusManager(t, time.Unix(1_700_000_000, 0))
	ctx := context.Background()

	assertNothingHeld := m.StatusFor("", "")
	if assertNothingHeld.Held || assertNothingHeld.OwnerIsCaller {
		t.Fatalf("status with nothing held = %+v, want the zero Status", assertNothingHeld)
	}

	a, err := m.Acquire(ctx, "alpha", "run", "sess-a", 0, 0)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	wrong := "not-the-token"

	cases := []struct {
		name          string
		leaseID       string
		callerSession string
		owner         bool
	}{
		{"right token from the owning session", a.ID, "sess-a", true},
		{"right token from another session", a.ID, "sess-b", true},
		{"right token without any session", a.ID, "", true},
		{"wrong token despite the owning session", wrong, "sess-a", false},
		{"wrong token from another session", wrong, "sess-b", false},
		{"wrong token without any session", wrong, "", false},
		{"no token: the owning session", "", "sess-a", true},
		{"no token: another session", "", "sess-b", false},
		{"no token and no session", "", "", false},
	}
	for _, tc := range cases {
		st := m.StatusFor(tc.leaseID, tc.callerSession)
		if st.OwnerIsCaller != tc.owner {
			t.Errorf("StatusFor(%q, %q).OwnerIsCaller = %v, want %v", tc.leaseID, tc.callerSession, st.OwnerIsCaller, tc.owner)
		}
		// The token never changes what is reported, only who is told
		// it is the owner.
		if !st.Held || st.Holder != "alpha" || st.Purpose != "run" || !st.ExpiresAt.Equal(a.ExpiresAt) {
			t.Errorf("StatusFor(%q, %q) = %+v; want alpha's lease as acquired (expires %v)", tc.leaseID, tc.callerSession, st, a.ExpiresAt)
		}
	}

	// Status is StatusFor with no token, field for field.
	for _, sess := range []string{"sess-a", "sess-b", ""} {
		if got, want := m.Status(sess), m.StatusFor("", sess); got != want {
			t.Errorf("Status(%q) = %+v, want StatusFor(\"\", %q) = %+v", sess, got, sess, want)
		}
	}
}

// TestStatusForSessionlessLease covers the CLI face: a lease taken
// without session identity answers owner_is_caller=false to every
// session, and its token verifies from anywhere — which is exactly what
// `lease adopt` relies on.
func TestStatusForSessionlessLease(t *testing.T) {
	_, m := newStatusManager(t, time.Unix(1_700_000_000, 0))
	ctx := context.Background()

	b, err := m.Acquire(ctx, "cli", "shell", "", 0, 0)
	if err != nil {
		t.Fatalf("session-less acquire: %v", err)
	}
	for _, sess := range []string{"sess-a", "any-session", ""} {
		if st := m.StatusFor("", sess); st.OwnerIsCaller {
			t.Errorf("StatusFor(\"\", %q) of a session-less lease = owner, want false", sess)
		}
		if st := m.StatusFor(b.ID, sess); !st.OwnerIsCaller || st.Holder != "cli" {
			t.Errorf("StatusFor(token, %q) = %+v, want owner_is_caller=true", sess, st)
		}
	}
}

// TestStatusForTracksEveryStateChange: a token stops verifying the
// moment its lease is gone — by release, by handover (someone else took
// the lease) and by expiry — and never resurrects.
func TestStatusForTracksEveryStateChange(t *testing.T) {
	clock, m := newStatusManager(t, time.Unix(1_700_000_000, 0))
	ctx := context.Background()

	a, err := m.Acquire(ctx, "alpha", "first", "sess-a", 0, 0)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	assertOwner := func(what string, leaseID, session string, want bool) {
		t.Helper()
		if st := m.StatusFor(leaseID, session); st.OwnerIsCaller != want {
			t.Errorf("%s: StatusFor(%q, %q).OwnerIsCaller = %v, want %v (held=%v holder=%q)",
				what, leaseID, session, st.OwnerIsCaller, want, st.Held, st.Holder)
		}
	}

	assertOwner("while held, by token", a.ID, "sess-b", true)
	assertOwner("while held, by session", "", "sess-a", true)

	// Handover without an intermediate status read: A releases, B takes
	// the lease. A's token is dead immediately, and the session answer
	// flips with it.
	if _, err := m.Acquire(ctx, "beta", "second", "sess-b", 0, 0); !errors.Is(err, ErrHeld) {
		t.Fatalf("acquire while held = %v, want ErrHeld", err)
	}
	if err := m.Release(a.ID, ""); err != nil {
		t.Fatalf("release by token: %v", err)
	}
	b, err := m.Acquire(ctx, "beta", "second", "sess-b", 0, 0)
	if err != nil {
		t.Fatalf("acquire after release: %v", err)
	}
	if b.ID == a.ID {
		t.Fatal("handover reused the old lease id")
	}
	assertOwner("old token right after the handover", a.ID, "sess-a", false)
	assertOwner("old session right after the handover", "", "sess-a", false)
	assertOwner("new token right after the handover", b.ID, "sess-a", true)
	assertOwner("new session right after the handover", "", "sess-b", true)

	// Expiry is lazy — no handler call announces it. StatusFor as the
	// first access after the expiry performs the cleanup and reports
	// the lease gone; the token and the session both stop verifying.
	clock.Advance(121 * time.Second)
	st := m.StatusFor(b.ID, "sess-b")
	if st.Held || st.OwnerIsCaller || st.Holder != "" || st.ExpiresInSecs != 0 {
		t.Errorf("StatusFor after expiry = %+v, want the zero Status", st)
	}
	if _, err := m.Renew(ctx, b.ID, "", 0); !errors.Is(err, ErrNotOwner) {
		t.Errorf("renew with the expired token after StatusFor = %v, want ErrNotOwner", err)
	}

	// A new lease under the same holder name does not revive the old
	// token (holder is registration info, never identity).
	c, err := m.Acquire(ctx, "beta", "third", "sess-b", 0, 0)
	if err != nil {
		t.Fatalf("re-acquire after expiry: %v", err)
	}
	assertOwner("expired token after a same-holder re-acquire", b.ID, "sess-b", false)
	assertOwner("fresh token", c.ID, "", true)
}

// TestStatusForAgreesWithRenewAndRelease: for every (token, session)
// pair, owner_is_caller says exactly what a renew and a release with
// that pair would be allowed to do — status is a read-only preview of
// the same single authorization gate, never a second opinion.
func TestStatusForAgreesWithRenewAndRelease(t *testing.T) {
	_, m := newStatusManager(t, time.Unix(1_700_000_000, 0))
	ctx := context.Background()

	type pair struct{ name, token, session string }
	pairs := []pair{
		{"token from a session-less caller", "TOKEN", ""},
		{"token from another session", "TOKEN", "sess-b"},
		{"token from the owning session", "TOKEN", "sess-a"},
		{"wrong token despite the owning session", "wrong", "sess-a"},
		{"wrong token from another session", "wrong", "sess-b"},
		{"session only: owner", "", "sess-a"},
		{"session only: another", "", "sess-b"},
		{"nothing", "", ""},
	}
	for _, p := range pairs {
		// (Re)take the lease as sess-a: idempotent while it is still
		// held by that session, fresh after an allowed pair released it.
		l, err := m.Acquire(ctx, "alpha", "run", "sess-a", 0, 0)
		if err != nil {
			t.Fatalf("%s: acquire: %v", p.name, err)
		}
		token := p.token
		if token == "TOKEN" {
			token = l.ID
		}

		owner := m.StatusFor(token, p.session).OwnerIsCaller
		_, renewErr := m.Renew(ctx, token, p.session, 0)
		releaseErr := m.Release(token, p.session)
		if owner != (renewErr == nil) || owner != (releaseErr == nil) {
			t.Errorf("%s: status owner=%v, renew ok=%v, release ok=%v; want all three to agree",
				p.name, owner, renewErr == nil, releaseErr == nil)
		}
		if !owner && (!errors.Is(renewErr, ErrNotOwner) || !errors.Is(releaseErr, ErrNotOwner)) {
			t.Errorf("%s: denied pair got renew=%v release=%v, want ErrNotOwner", p.name, renewErr, releaseErr)
		}
	}

	// Nothing held: every caller is told it owns nothing, and renew and
	// release agree.
	if err := m.Release("", "sess-a"); err != nil {
		t.Fatalf("release after the matrix: %v", err)
	}
	for _, sess := range []string{"sess-a", "sess-b", ""} {
		if st := m.StatusFor("anything", sess); st.OwnerIsCaller || st.Held {
			t.Errorf("status with nothing held (session %q) = %+v", sess, st)
		}
		if _, err := m.Renew(ctx, "anything", sess, 0); !errors.Is(err, ErrNotOwner) {
			t.Errorf("renew with nothing held (session %q) = %v, want ErrNotOwner", sess, err)
		}
		if err := m.Release("anything", sess); !errors.Is(err, ErrNotOwner) {
			t.Errorf("release with nothing held (session %q) = %v, want ErrNotOwner", sess, err)
		}
	}
}

// TestStatusForDecidesOnTheSnapshotItReports pins the one-critical-section
// property on a single read. The Manager's clock is the trip wire:
// StatusFor reads the clock inside its critical section, and on that read
// a second goroutine starts a handover (release the lease, re-acquire it
// as someone else). The handover needs the mutex, so while StatusFor is
// reading it can only queue — the answer must be the old lease, whole,
// with its token verifying. A StatusFor that reads without the mutex lets
// the handover run mid-read and reports the new lease (or a torn one) —
// under -race the detector fires as well. Whether a StatusFor that
// snapshots and decides in two separate critical sections lets the
// handover slip in between is a scheduling matter; the concurrent test
// below covers that by repetition.
func TestStatusForDecidesOnTheSnapshotItReports(t *testing.T) {
	for round := 0; round < 8; round++ {
		clock := newFakeClock(time.Unix(1_700_000_000, 0))
		var m *Manager
		// trip is armed and consumed on the reading goroutine only;
		// the handover goroutine's clock reads happen after it has
		// taken the mutex, i.e. strictly after the read under test.
		var trip func()
		m = NewManager(Options{
			Now: func() time.Time {
				if trip != nil {
					f := trip
					trip = nil
					f()
				}
				return clock.Now()
			},
			NewTimer: clock.NewTimer,
		})
		ctx := context.Background()
		a, err := m.Acquire(ctx, "alpha", "run", "sess-a", 0, 0)
		if err != nil {
			t.Fatalf("acquire: %v", err)
		}

		fire := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			<-fire
			// Blocks on the Manager's mutex for as long as StatusFor
			// is inside its critical section.
			err := m.Release(a.ID, "")
			if err == nil {
				_, err = m.Acquire(ctx, "beta", "took over", "sess-b", 0, 0)
			}
			done <- err
		}()
		trip = func() {
			close(fire)
			// Give the handover time to queue on the mutex while this
			// goroutine still holds it.
			time.Sleep(5 * time.Millisecond)
		}

		st := m.StatusFor(a.ID, "sess-a")

		// The handover was queued for the whole read and could not run:
		// the answer is alpha's lease, whole, with alpha's token
		// verifying.
		if !st.Held || st.Holder != "alpha" || !st.OwnerIsCaller {
			t.Fatalf("round %d: status = %+v; want alpha's lease with owner_is_caller=true — the handover cannot run while the snapshot is being read", round, st)
		}

		if err := <-done; err != nil {
			t.Fatalf("round %d: handover: %v", round, err)
		}
		// After the handover the answer follows immediately.
		if st := m.StatusFor(a.ID, "sess-a"); st.Holder != "beta" || st.OwnerIsCaller {
			t.Fatalf("round %d: status after the handover = %+v; want beta's lease and alpha's token denied", round, st)
		}
		clock.assertNoArmedTimers(t)
	}
}

// TestStatusForConsistentUnderConcurrentHandover is the same property
// under real concurrency: while another goroutine hands the lease back and
// forth between two owners (alpha is always sess-a's, beta always
// sess-b's), every Status a session-a caller reads must describe ONE
// lease: holder and owner_is_caller can never disagree, because in every
// reachable state "held by alpha" and "owned by sess-a" are the same
// fact. A StatusFor that snapshots and decides in two critical sections
// eventually straddles a handover and reports the old holder with the
// new owner's verdict. The correct implementation cannot fail this,
// however long it runs: one critical section means one lease per answer.
func TestStatusForConsistentUnderConcurrentHandover(t *testing.T) {
	m := NewManager(Options{})
	ctx := context.Background()

	cur, err := m.Acquire(ctx, "alpha", "", "sess-a", 0, 0)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		holders := []struct{ holder, session string }{{"beta", "sess-b"}, {"alpha", "sess-a"}}
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			if err := m.Release(cur.ID, ""); err != nil {
				return // only after a failed acquire below
			}
			next := holders[i%2]
			l, err := m.Acquire(ctx, next.holder, "", next.session, 0, 0)
			if err != nil {
				return
			}
			cur = l
		}
	}()

	deadline := time.Now().Add(300 * time.Millisecond)
	for reads := 0; time.Now().Before(deadline); reads++ {
		st := m.StatusFor("", "sess-a")
		if st.Held {
			if st.Holder != "alpha" && st.Holder != "beta" {
				t.Fatalf("status reports an unknown holder %+v", st)
			}
			if st.OwnerIsCaller != (st.Holder == "alpha") {
				t.Fatalf("torn status after %d reads: %+v — holder %q goes with owner_is_caller=%v", reads, st, st.Holder, st.OwnerIsCaller)
			}
		} else if st.OwnerIsCaller {
			t.Fatalf("status reports no lease but owner_is_caller=true: %+v", st)
		}
	}
	close(stop)
	wg.Wait()
	_ = m.Release("", "sess-a")
	_ = m.Release("", "sess-b")
}
