package mcp

// Session-identity coverage for the input_lease handlers that the contract
// tests do not pin yet (docs/PLAN-INPUT-LEASE.md §3.2, §11.2 P1-6). Both
// tests run on a frozen clock and reuse the contract-test helpers, so every
// output below is byte-deterministic and stays stable under -race -count=5.
//
// The two behaviours the existing suite leaves uncovered:
//   - a re-acquisition after a release mints a NEW lease_id (R1: one lease
//     at a time — the old token must not be silently reused);
//   - a lease taken WITHOUT session identity (the CLI face, §3.2) can never
//     be claimed by any session — renew/release fail with LEASE_NOT_OWNER
//     until the caller presents the lease_id token, because an empty
//     session never matches anything.

import (
	"context"
	"fmt"
	"testing"
)

// TestInputLeaseHandoverIssuesNewToken walks the P1-6 handover flow: A
// acquires in its session, A releases, B acquires — and the lease B receives
// carries a fresh lease_id, not a reuse of A's (P1-6 scenario 4; the
// contract test covers the surrounding flow but never compares the two
// tokens). It then pins that ownership moved with the lease (owner_is_caller
// flips between the sessions) and that B's token releases it from A's
// session — the release side of "the token is judged in any session"
// (scenario 6).
func TestInputLeaseHandoverIssuesNewToken(t *testing.T) {
	s, _ := frozenTestServer(t)
	ctxA, ctxB := leaseSessionCtx(s, "A"), leaseSessionCtx(s, "B")

	// A takes the lease in its own session.
	got := leaseCall(t, s, ctxA, "input_lease_acquire", map[string]any{"holder": "alice", "ttl_s": float64(600)})
	firstID := leaseIDOf(t, got)
	expectText(t, "acquire by A", got, fmt.Sprintf(`{"lease_id":"%s","holder":"alice","expires_in_s":600}`, firstID))

	// A releases by session; B immediately takes the free lease without
	// waiting.
	expectText(t, "release by A", leaseCall(t, s, ctxA, "input_lease_release", nil), `{"released":true}`)
	got = leaseCall(t, s, ctxB, "input_lease_acquire", map[string]any{"holder": "bob"})
	secondID := leaseIDOf(t, got)
	expectText(t, "acquire by B", got, fmt.Sprintf(`{"lease_id":"%s","holder":"bob","expires_in_s":120}`, secondID))
	if secondID == firstID {
		t.Fatalf("B's lease_id %q equals A's released one; every acquisition must mint a fresh token", firstID)
	}

	// The handover really moved ownership: B's session owns the new lease,
	// A's does not, and every other field is unchanged.
	want := `{"held":true,"holder":"bob","purpose":"","acquired_at":"` + leaseClockT0 + `","expires_in_s":120,"owner_is_caller":`
	expectText(t, "status by A", leaseCall(t, s, ctxA, "input_lease_status", nil), want+`false}`)
	expectText(t, "status by B", leaseCall(t, s, ctxB, "input_lease_status", nil), want+`true}`)

	// The token is a bearer credential (§3.2): A, who owns nothing since
	// the handover, releases B's session-bound lease with B's token —
	// the release-side counterpart of "renew by token".
	expectText(t, "release with B's token from A", leaseCall(t, s, ctxA, "input_lease_release", map[string]any{"lease_id": secondID}), `{"released":true}`)
	expectText(t, "status after the token release", leaseCall(t, s, ctxB, "input_lease_status", nil), leaseStatusFree)
}

// TestInputLeaseSessionlessLeaseRequiresToken covers P1-6 scenario 7: a
// lease acquired with NO session identity (context.Background(), the CLI
// face of §3.2) reports owner_is_caller=false to every reader, and no
// session — not even another session-less caller whose sessionID is "" as
// well — can renew or release it without the lease_id token. The token path
// works from any session.
func TestInputLeaseSessionlessLeaseRequiresToken(t *testing.T) {
	s, _ := frozenTestServer(t)
	ctxA, ctxB := leaseSessionCtx(s, "A"), leaseSessionCtx(s, "B")

	// Acquire with no session identity at all.
	got := leaseCall(t, s, context.Background(), "input_lease_acquire", map[string]any{"holder": "cli"})
	leaseID := leaseIDOf(t, got)
	expectText(t, "acquire without a session", got, fmt.Sprintf(`{"lease_id":"%s","holder":"cli","expires_in_s":120}`, leaseID))

	// Every reader sees the lease; nobody sees owner_is_caller=true.
	held := `{"held":true,"holder":"cli","purpose":"","acquired_at":"` + leaseClockT0 + `","expires_in_s":120,"owner_is_caller":false}`
	expectText(t, "status by a session", leaseCall(t, s, ctxA, "input_lease_status", nil), held)
	expectText(t, "status without a session", leaseCall(t, s, context.Background(), "input_lease_status", nil), held)

	// Session auth can never match a session-less lease: neither A's
	// session nor a session-less caller gets through without the token.
	notOwner := `Error [LEASE_NOT_OWNER]: lease is held by cli`
	expectText(t, "renew by session A", leaseCall(t, s, ctxA, "input_lease_renew", nil), notOwner)
	expectText(t, "release by session A", leaseCall(t, s, ctxA, "input_lease_release", nil), notOwner)
	expectText(t, "renew without any session", leaseCall(t, s, nil, "input_lease_renew", nil), notOwner)
	expectText(t, "release without any session", leaseCall(t, s, nil, "input_lease_release", nil), notOwner)
	// None of the rejected calls disturbed the lease.
	expectText(t, "status after the rejected calls", leaseCall(t, s, ctxA, "input_lease_status", nil), held)

	// With the token, renew and release work from any session.
	expectText(t, "renew by token from A", leaseCall(t, s, ctxA, "input_lease_renew", map[string]any{"lease_id": leaseID, "ttl_s": float64(600)}), `{"expires_in_s":600}`)
	expectText(t, "release by token from B", leaseCall(t, s, ctxB, "input_lease_release", map[string]any{"lease_id": leaseID}), `{"released":true}`)
	expectText(t, "status after the token release", leaseCall(t, s, ctxB, "input_lease_status", nil), leaseStatusFree)
}
