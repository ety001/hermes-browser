// Package lease implements the foreground input-lease state machine
// (docs/PLAN-INPUT-LEASE.md §3.1).
//
// A Manager holds at most one valid lease at any moment (R1):
//
//	FREE ──acquire──► HELD ──renew / re-acquire──► HELD (expires_at = now+TTL)
//	 ▲                  │
//	 └─────release──────┘
//	                    └── now >= expires_at ──► FREE (lazy, R3)
//
// Expiry is lazy: no goroutine sweeps. Every entry point first drops a
// lease whose ExpiresAt has passed, so a lease dies at ExpiresAt
// without the holder's cooperation and the first access after that
// moment — from anyone — performs the cleanup. The state lives in
// memory only, so a server restart releases it (R6); the old holder
// learns of it through a failing Renew (I5).
//
// Authorization has a single gate (R4, §3.2): a caller presents either
// the lease ID — a bearer token handed out by Acquire and compared in
// constant time — or its session identity. An empty session never
// matches anything. Status is readable by anyone (R5) and never
// carries the token.
//
// Acquire blocks only when asked to (waitSecs > 0) and never while
// holding the mutex: a waiter parks on the broadcast channel that
// every mutation closes, plus a timer at min(wait deadline, current
// lease expiry), and re-checks the state under the lock after each
// wake. When several waiters wake together exactly one of them takes
// the lease; the rest go back to sleep.
//
// The package is deliberately standalone: it is constructed from
// plain numeric options instead of internal/config, and it must not
// depend on internal/mcp or internal/ws so that the MCP handler
// (P1-4) and the CLI (P1-8) can layer on top of it independently.
package lease

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"time"
)

// Defaults mirroring internal/config's input_lease section (P1-1).
// NewManager normalizes non-positive options to them so a zero-value
// Options stays usable in tests and quick embedders.
const (
	DefaultTTL     = 120 * time.Second
	DefaultMaxTTL  = 600 * time.Second
	DefaultMaxWait = 30 * time.Second
	// MinTTL is the lower clamp for every effective TTL (R2): a lease
	// that could be requested down to zero length would make the TTL
	// guarantee meaningless.
	MinTTL = 10 * time.Second
)

// Lease is a held foreground-input lease. ID doubles as the bearer
// token for the CLI face (§3.2); OwnerSession carries the MCP session
// identity of the acquirer and is empty for session-less callers.
// Every Lease handed out by the Manager is a copy: mutating it never
// changes the Manager's state.
type Lease struct {
	ID           string
	Holder       string
	Purpose      string
	OwnerSession string
	AcquiredAt   time.Time
	ExpiresAt    time.Time
}

// Status is the public view of the lease that any caller may request
// (R5). OwnerIsCaller is decided by the single authorization gate
// isOwner: by session identity when the caller presents no lease_id, by
// the bearer token when it does (StatusFor) — a presented token is
// authoritative, exactly as for Renew and Release. Status itself never
// carries the token.
type Status struct {
	Held          bool
	Holder        string
	Purpose       string
	AcquiredAt    time.Time
	ExpiresAt     time.Time
	ExpiresInSecs int
	OwnerIsCaller bool
}

// ErrHeld reports that the lease is held by someone else (§3.3
// LEASE_HELD). Test with errors.Is(err, ErrHeld); the holder details
// are reachable through errors.As into *HeldError.
var ErrHeld = errors.New("lease held by another holder")

// HeldError carries the current holder's registration info alongside
// ErrHeld. ExpiresInSecs is the remaining lifetime rounded up, so a
// driver can decide whether waiting for the lease is worthwhile.
// It never contains the holder's lease ID.
type HeldError struct {
	Holder        string
	Purpose       string
	ExpiresInSecs int
}

func (e *HeldError) Error() string {
	return fmt.Sprintf("%s: holder=%s purpose=%s expires_in_s=%d",
		ErrHeld, e.Holder, e.Purpose, e.ExpiresInSecs)
}

// Unwrap makes errors.Is(err, ErrHeld) true for every *HeldError.
func (e *HeldError) Unwrap() error { return ErrHeld }

// ErrNotOwner reports that the caller is not the current holder (R4),
// including the case where no lease is held at all. Renew and Release
// return it so a holder can detect that its lease expired, was taken
// by someone else, or vanished with a server restart (I5, R6).
var ErrNotOwner = errors.New("lease not owned by caller")

// Timer is the part of *time.Timer the Manager uses: a channel that
// receives one value when the timer fires, and Stop. Options.NewTimer
// lets a test swap in a deterministic implementation beside a fake
// Options.Now; production code never has to implement it, because the
// default wraps time.NewTimer.
type Timer interface {
	C() <-chan time.Time
	Stop() bool
}

// realTimer adapts *time.Timer to Timer; the field C is not a method,
// so the standard type does not satisfy the interface by itself.
type realTimer struct{ t *time.Timer }

func (r realTimer) C() <-chan time.Time { return r.t.C }
func (r realTimer) Stop() bool          { return r.t.Stop() }

func newRealTimer(d time.Duration) Timer { return realTimer{t: time.NewTimer(d)} }

// Options configures a Manager. The zero value is usable: every
// non-positive duration falls back to its package default, Now to
// time.Now and NewTimer to time.NewTimer.
//
// Now and NewTimer must describe the same clock. The Manager judges
// every TTL and wait deadline on Now and sleeps with NewTimer, so a
// test that freezes Now must also inject a NewTimer whose timers fire
// only once that fake clock advances. A frozen Now next to the real
// timer re-arms the same sleep forever: the wait never times out and
// an expiry never arrives.
type Options struct {
	DefaultTTL time.Duration
	MaxTTL     time.Duration
	MaxWait    time.Duration
	Now        func() time.Time
	// NewTimer creates the timer a waiting Acquire sleeps on. The
	// Manager stops every timer it creates before returning, however
	// the wait ends (lease freed, timer fired or ctx canceled).
	NewTimer func(d time.Duration) Timer
}

// Manager keeps the single current lease (R1). There is no background
// sweeper (R3): expiry is enforced lazily at every access, and waiters
// rely on the changed broadcast channel plus their own timers instead
// of any goroutine owned by the Manager. A Manager must be built with
// NewManager; the zero value is not usable.
type Manager struct {
	mu    sync.Mutex
	lease *Lease
	// changed is closed and replaced on every lease mutation, waking
	// all current waiters; they re-check under mu afterwards. Closing
	// is sticky, so a waiter that snapshotted the channel under mu
	// before the mutation still observes it.
	changed    chan struct{}
	now        func() time.Time
	newTimer   func(d time.Duration) Timer
	defaultTTL time.Duration
	maxTTL     time.Duration
	maxWait    time.Duration
}

// NewManager builds a Manager. Non-positive TTL/wait options are
// normalized to the package defaults so a zero-value Options stays
// usable; tests that need other values pass them explicitly. There is
// deliberately no way to disable waiting through MaxWait: a zero value
// means "default", and the config layer (P1-1) requires max_wait_s to
// be positive.
func NewManager(opts Options) *Manager {
	if opts.DefaultTTL <= 0 {
		opts.DefaultTTL = DefaultTTL
	}
	if opts.MaxTTL <= 0 {
		opts.MaxTTL = DefaultMaxTTL
	}
	if opts.MaxWait <= 0 {
		opts.MaxWait = DefaultMaxWait
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.NewTimer == nil {
		opts.NewTimer = newRealTimer
	}
	return &Manager{
		changed:    make(chan struct{}),
		now:        opts.Now,
		newTimer:   opts.NewTimer,
		defaultTTL: opts.DefaultTTL,
		maxTTL:     opts.MaxTTL,
		maxWait:    opts.MaxWait,
	}
}

// Acquire takes the lease (§3.1). When nobody holds it the caller
// wins immediately; when the caller's session already holds it the
// call degrades into a renew and returns the same Lease.ID, keeping
// the mixed MCP/CLI flows of §3.2 stable. When someone else holds it,
// waitSecs == 0 reports ErrHeld right away and waitSecs > 0 blocks
// until the lease is released, it expires, the wait budget runs out
// (→ ErrHeld) or ctx is canceled (→ ctx.Err()).
//
// ctx must not already be canceled: the call then returns ctx.Err()
// without touching the lease, so a vanished caller never leaves one
// behind. The returned Lease is a copy.
func (m *Manager) Acquire(ctx context.Context, holder, purpose, session string, ttlSecs, waitSecs int) (*Lease, error) {
	if holder == "" {
		// holder is registration info, but it is mandatory: status
		// output and LEASE_HELD errors must be able to tell humans
		// and other agents who is driving the foreground (G3).
		return nil, errors.New("lease: holder must not be empty")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		// A canceled caller must not take the lease: nobody would be
		// left to release it and it would block the foreground for a
		// whole TTL.
		return nil, err
	}
	ttl := m.clampTTL(ttlSecs)
	deadline := m.now().Add(m.clampWait(waitSecs))

	for {
		m.mu.Lock()
		m.expireLocked()

		if m.lease == nil {
			l, err := m.acquireLocked(holder, purpose, session, ttl)
			if err != nil {
				m.mu.Unlock()
				return nil, err
			}
			m.notifyLocked()
			m.mu.Unlock()
			return l, nil
		}

		// Same session re-acquiring is an idempotent renew (R2): the
		// ID stays stable so an agent that lost track of its lease_id
		// does not fork the lease.
		if isOwner(m.lease, "", session) {
			m.lease.ExpiresAt = m.now().Add(ttl)
			m.notifyLocked()
			l := *m.lease
			m.mu.Unlock()
			return &l, nil
		}

		now := m.now()
		if !now.Before(deadline) {
			// wait == 0 lands here on the first pass (deadline is
			// already now): report the holder instead of waiting.
			he := heldError(m.lease, now)
			m.mu.Unlock()
			return nil, he
		}

		// Snapshot what the wait needs, then release mu: waiting
		// while holding it would block Release, Renew and Status for
		// the whole wait.
		ch := m.changed
		expiry := m.lease.ExpiresAt
		m.mu.Unlock()

		// Wake at min(wait deadline, current lease expiry). The
		// deadline keeps invariant I7 (a single call never blocks
		// past MaxWait); the expiry timer covers a lease that dies
		// early, so a waiter never sleeps past the moment the lease
		// could have become free. A release meanwhile closes ch and
		// wakes us sooner.
		wake := deadline
		if expiry.Before(wake) {
			wake = expiry
		}
		timerDur := wake.Sub(m.now())
		if timerDur <= 0 {
			// Real time raced past wake between the locked check and
			// here; re-check under the lock.
			continue
		}
		timer := m.newTimer(timerDur)
		select {
		case <-ch: // lease mutated (released, renewed or re-acquired)
		case <-timer.C():
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		}
		timer.Stop()
	}
}

// Renew extends the caller's lease (R2, R4): ExpiresAt moves to
// now+ttl and the updated lease comes back as a copy. ttlSecs <= 0
// means the default TTL. Renew never blocks, so ctx is accepted only
// for signature symmetry with Acquire and is not consulted.
func (m *Manager) Renew(ctx context.Context, leaseID, session string, ttlSecs int) (*Lease, error) {
	ttl := m.clampTTL(ttlSecs)

	m.mu.Lock()
	defer m.mu.Unlock()
	m.expireLocked()

	if m.lease == nil {
		// Nothing to renew: after expiry or a restart the holder must
		// re-acquire, and this failure is how it learns (R6).
		return nil, fmt.Errorf("%w: no lease is currently held", ErrNotOwner)
	}
	if !isOwner(m.lease, leaseID, session) {
		return nil, fmt.Errorf("%w: lease is held by %s", ErrNotOwner, m.lease.Holder)
	}
	m.lease.ExpiresAt = m.now().Add(ttl)
	m.notifyLocked()
	l := *m.lease
	return &l, nil
}

// Release gives up the lease (R4). Only the holder may release; a
// release by anyone else — or when no lease is held — fails with
// ErrNotOwner so callers can tell a no-op from a success.
func (m *Manager) Release(leaseID, session string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.expireLocked()

	if m.lease == nil {
		return fmt.Errorf("%w: no lease is currently held", ErrNotOwner)
	}
	if !isOwner(m.lease, leaseID, session) {
		return fmt.Errorf("%w: lease is held by %s", ErrNotOwner, m.lease.Holder)
	}
	m.lease = nil
	m.notifyLocked() // waiters blocked in Acquire must wake now.
	return nil
}

// Status reports the current lease to any caller (R5). Without a
// holder it returns the zero Status. It is StatusFor with no token:
// owner_is_caller is decided by session identity alone.
func (m *Manager) Status(callerSession string) Status {
	return m.StatusFor("", callerSession)
}

// StatusFor is the read-only query behind input_lease_status: the
// current lease as any caller may see it, with OwnerIsCaller decided for
// the caller that presents leaseID and/or callerSession. The decision
// goes through the single authorization gate (R4) exactly like Renew
// and Release — a non-empty leaseID is a bearer token and is
// authoritative (the session identity is then ignored, and a wrong
// token answers false even for the owning session); an empty one falls
// back to session identity.
//
// The snapshot and the ownership decision are taken in one critical
// section, so the answer describes precisely the lease the other fields
// describe: a lease that was released, expired or handed over no longer
// verifies the instant that happens, and a freshly installed one
// verifies from its first moment. Deciding on state read elsewhere — a
// copy of the token kept by a caller — would reopen both windows.
//
// Like Status it never blocks, never mutates anything beyond the lazy
// expiry every entry point performs, and never reveals the token: the
// caller only learns whether the token it already holds is the current
// one.
func (m *Manager) StatusFor(leaseID, callerSession string) Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.expireLocked()

	if m.lease == nil {
		return Status{}
	}
	now := m.now()
	return Status{
		Held:          true,
		Holder:        m.lease.Holder,
		Purpose:       m.lease.Purpose,
		AcquiredAt:    m.lease.AcquiredAt,
		ExpiresAt:     m.lease.ExpiresAt,
		ExpiresInSecs: secsUntil(now, m.lease.ExpiresAt),
		OwnerIsCaller: isOwner(m.lease, leaseID, callerSession),
	}
}

// acquireLocked installs a fresh lease and returns a copy of it, so
// the caller can never reach the Manager's state through the result.
// Caller must hold mu.
func (m *Manager) acquireLocked(holder, purpose, session string, ttl time.Duration) (*Lease, error) {
	id, err := newToken()
	if err != nil {
		return nil, err
	}
	now := m.now()
	m.lease = &Lease{
		ID:           id,
		Holder:       holder,
		Purpose:      purpose,
		OwnerSession: session,
		AcquiredAt:   now,
		ExpiresAt:    now.Add(ttl),
	}
	l := *m.lease
	return &l, nil
}

// expireLocked drops the current lease once now >= ExpiresAt (R3).
// Lazy by design: there is no sweeper, so the first access after
// expiry — from any caller — performs the cleanup. It does not wake
// waiters: every waiter already owns a timer at or before the expiry
// it snapshotted, and the expiry can only move through paths that do
// notify. Caller must hold mu.
func (m *Manager) expireLocked() {
	if m.lease != nil && !m.now().Before(m.lease.ExpiresAt) {
		m.lease = nil
	}
}

// notifyLocked wakes every current waiter by closing the broadcast
// channel and installing a fresh one for the next generation. Release
// must wake waiters immediately; renew and acquire are covered too
// because they can move the expiry earlier than a waiter's timer.
// Caller must hold mu.
func (m *Manager) notifyLocked() {
	close(m.changed)
	m.changed = make(chan struct{})
}

// isOwner is the single authorization gate (R4): Renew, Release and
// the "is it me" decisions all compare through it. A non-empty
// leaseID is matched against the lease token with a constant-time
// compare (it is a bearer credential) and is authoritative — a wrong
// lease_id fails even for the owning session; otherwise ownership
// falls back to MCP session identity. An empty session never matches
// anything — a caller without session identity cannot claim a
// session-bound lease, and a lease taken without a session (CLI face)
// cannot be claimed by session either — so session-less callers must
// present lease_id for renew/release.
func isOwner(l *Lease, leaseID, session string) bool {
	if leaseID != "" {
		return subtle.ConstantTimeCompare([]byte(leaseID), []byte(l.ID)) == 1
	}
	if session == "" || l.OwnerSession == "" {
		return false
	}
	return session == l.OwnerSession
}

// clampTTL resolves the effective TTL (R2): ttlSecs <= 0 means the
// default, and the result — default or caller-supplied alike — is
// clamped to [MinTTL, MaxTTL], with MaxTTL winning if the configured
// bounds contradict each other (too-short leases fail safe by
// expiring early; too-long ones would over-occupy the foreground).
// The arithmetic stays in whole seconds — it is the unit every caller
// (ttl_s, config) speaks and it keeps an absurd ttlSecs from
// overflowing the int64 behind time.Duration — but the bounds
// themselves are compared as durations, so a sub-second MaxTTL is
// honoured exactly instead of being truncated away.
func (m *Manager) clampTTL(ttlSecs int) time.Duration {
	secs := int64(m.defaultTTL / time.Second)
	if ttlSecs > 0 {
		secs = int64(ttlSecs)
	}
	if secs < int64(MinTTL/time.Second) {
		secs = int64(MinTTL / time.Second)
	}
	if secs > int64(m.maxTTL/time.Second) {
		return m.maxTTL
	}
	return time.Duration(secs) * time.Second
}

// clampWait resolves the effective wait (§3.5): negative becomes 0
// and anything above MaxWait is cut to it (as a duration, so a
// sub-second MaxWait is not truncated to zero). MaxWait is invariant
// I7's structural bound — MCP clients time out single tool calls
// well below a longer block and would misread "lease held" as
// "server gone"; longer waits belong in the driver's client-side
// loop.
func (m *Manager) clampWait(waitSecs int) time.Duration {
	secs := int64(waitSecs)
	if secs < 0 {
		secs = 0
	}
	if secs > int64(m.maxWait/time.Second) {
		return m.maxWait
	}
	return time.Duration(secs) * time.Second
}

// heldError builds the ErrHeld payload from the current lease, with
// the remaining seconds counted against now.
func heldError(l *Lease, now time.Time) *HeldError {
	return &HeldError{
		Holder:        l.Holder,
		Purpose:       l.Purpose,
		ExpiresInSecs: secsUntil(now, l.ExpiresAt),
	}
}

// secsUntil is the whole seconds from now until until, rounded up so
// a lease with a fraction of a second left still reports 1, and
// floored at 0 for an already-expired instant. It divides before it
// rounds so an absurd remaining lifetime cannot overflow the
// nanosecond count.
func secsUntil(now, until time.Time) int {
	d := until.Sub(now)
	if d <= 0 {
		return 0
	}
	secs := d / time.Second
	if d%time.Second != 0 {
		secs++
	}
	return int(secs)
}

// newToken returns a random 128-bit hex token. Acquire hands it out
// as the bearer credential for token-based renew/release (§3.2), so
// it must come from crypto/rand.
func newToken() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("lease: generating lease id: %w", err)
	}
	return hex.EncodeToString(b), nil
}
