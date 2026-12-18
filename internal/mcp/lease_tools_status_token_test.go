package mcp

// input_lease_status's optional lease_id parameter (docs/PLAN-INPUT-LEASE.md
// §3.3, §11.2 P1-8): with a lease_id given, owner_is_caller is decided by
// the token alone — the same single authorization gate isOwner uses for
// renew/release ("a presented token is authoritative") — so a fresh session
// (the CLI's adopt step) can verify the lease it holds by token. Without
// the parameter the answer stays session-based, byte-for-byte as before.
//
// The JSON result shape is unchanged (§3.3): same six fields, same order.
//
// The tests reuse the contract-test helpers on a frozen clock, so every
// output is byte-deterministic and stable under -race -count=5.

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestInputLeaseStatusWithLeaseIDToken(t *testing.T) {
	s, clock := frozenTestServer(t)
	ctxA, ctxB := leaseSessionCtx(s, "A"), leaseSessionCtx(s, "B")

	// A takes a session-bound lease.
	got := leaseCall(t, s, ctxA, "input_lease_acquire", map[string]any{"holder": "alice", "ttl_s": float64(600)})
	leaseID := leaseIDOf(t, got)

	held := `{"held":true,"holder":"alice","purpose":"","acquired_at":"` + leaseClockT0 + `","expires_in_s":600,"owner_is_caller":`
	wantWithToken := func(owner bool) string { return held + fmt.Sprint(owner) + `}` }

	// Token path: the presented token is authoritative, the calling
	// session is irrelevant — true from the holder's session, from
	// another session and from a session-less caller alike.
	expectText(t, "status with the token by the holder's session",
		leaseCall(t, s, ctxA, "input_lease_status", map[string]any{"lease_id": leaseID}),
		wantWithToken(true))
	expectText(t, "status with the token by another session",
		leaseCall(t, s, ctxB, "input_lease_status", map[string]any{"lease_id": leaseID}),
		wantWithToken(true))
	expectText(t, "status with the token without any session",
		leaseCall(t, s, nil, "input_lease_status", map[string]any{"lease_id": leaseID}),
		wantWithToken(true))

	// Wrong token: false everywhere, including from the holder's own
	// session — isOwner refuses a wrong lease_id even for the owning
	// session, and status must not answer differently from what renew
	// would decide.
	expectText(t, "status with a wrong token by another session",
		leaseCall(t, s, ctxB, "input_lease_status", map[string]any{"lease_id": "00000000000000000000000000000000"}),
		wantWithToken(false))
	expectText(t, "status with a wrong token by the holder's session",
		leaseCall(t, s, ctxA, "input_lease_status", map[string]any{"lease_id": "00000000000000000000000000000000"}),
		wantWithToken(false))

	// Contrast: without the parameter the session identity decides, as
	// before (owner_is_caller flips between A and B, byte-identical to
	// the contract test's output).
	expectText(t, "status without the parameter by the holder",
		leaseCall(t, s, ctxA, "input_lease_status", nil), wantWithToken(true))
	expectText(t, "status without the parameter by another session",
		leaseCall(t, s, ctxB, "input_lease_status", nil), wantWithToken(false))

	// A wrongly-typed lease_id is an argument error, not a silent
	// session fallback (a dropped lease_id would flip the verdict).
	expectText(t, "status with a numeric lease_id",
		leaseCall(t, s, ctxB, "input_lease_status", map[string]any{"lease_id": float64(42)}),
		"Error: lease_id must be a string, got a number")

	// After release the token is dead: held=false and no ownership, even
	// though the presented token matches what was once the lease.
	expectText(t, "release by A", leaseCall(t, s, ctxA, "input_lease_release", nil), `{"released":true}`)
	expectText(t, "status with the released token",
		leaseCall(t, s, ctxB, "input_lease_status", map[string]any{"lease_id": leaseID}), leaseStatusFree)

	// Handover: B takes the free lease; the OLD token must not verify
	// against the new lease, B's token must — even read by A.
	got = leaseCall(t, s, ctxB, "input_lease_acquire", map[string]any{"holder": "bob", "ttl_s": float64(300)})
	newID := leaseIDOf(t, got)
	expectText(t, "status with the old token after the handover",
		leaseCall(t, s, ctxA, "input_lease_status", map[string]any{"lease_id": leaseID}),
		`{"held":true,"holder":"bob","purpose":"","acquired_at":"`+leaseClockT0+`","expires_in_s":300,"owner_is_caller":false}`)
	expectText(t, "status with the new token read by the old holder",
		leaseCall(t, s, ctxA, "input_lease_status", map[string]any{"lease_id": newID}),
		`{"held":true,"holder":"bob","purpose":"","acquired_at":"`+leaseClockT0+`","expires_in_s":300,"owner_is_caller":true}`)

	// Expiry (lazy — no handler call): the token no longer verifies.
	clock.advance(301 * time.Second)
	expectText(t, "status with the expired token",
		leaseCall(t, s, ctxB, "input_lease_status", map[string]any{"lease_id": newID}), leaseStatusFree)
}

// TestInputLeaseStatusWithSessionlessLeaseToken covers the CLI face (§3.2):
// a lease taken without any session identity answers owner_is_caller=false
// to every session, but its token verifies from anywhere — that is exactly
// what `lease adopt` relies on.
func TestInputLeaseStatusWithSessionlessLeaseToken(t *testing.T) {
	s, _ := frozenTestServer(t)
	ctxA, ctxB := leaseSessionCtx(s, "A"), leaseSessionCtx(s, "B")

	got := leaseCall(t, s, context.Background(), "input_lease_acquire", map[string]any{"holder": "cli"})
	leaseID := leaseIDOf(t, got)

	held := `{"held":true,"holder":"cli","purpose":"","acquired_at":"` + leaseClockT0 + `","expires_in_s":120,"owner_is_caller":`
	// Without the token every reader sees false (session-less lease).
	expectText(t, "status by a session", leaseCall(t, s, ctxA, "input_lease_status", nil), held+`false}`)
	// With the token the verdict flips to true, from any session.
	expectText(t, "status with the token by A",
		leaseCall(t, s, ctxA, "input_lease_status", map[string]any{"lease_id": leaseID}), held+`true}`)
	expectText(t, "status with the token by B",
		leaseCall(t, s, ctxB, "input_lease_status", map[string]any{"lease_id": leaseID}), held+`true}`)
	expectText(t, "status with the token without any session",
		leaseCall(t, s, nil, "input_lease_status", map[string]any{"lease_id": leaseID}), held+`true}`)
}

// TestInputLeaseStatusConsistentUnderConcurrentHandover is the handler-level
// counterpart of internal/lease's TestStatusForConsistentUnderConcurrentHandover:
// the verdict input_lease_status returns must describe one lease, even
// while the other handlers hand that lease back and forth. Alpha is always
// session A's lease and beta always session B's, so for a caller in session
// A "held by alpha" and "owner_is_caller" are the same fact; an answer that
// reports one holder with the other holder's verdict means the snapshot and
// the decision were not taken together. The correct handler cannot fail
// this, however long it runs.
func TestInputLeaseStatusConsistentUnderConcurrentHandover(t *testing.T) {
	s, _ := frozenTestServer(t)
	ctxA, ctxB := leaseSessionCtx(s, "A"), leaseSessionCtx(s, "B")
	ctxCLI := context.Background() // a session-less caller: token only

	res, err := leaseRaw(s, ctxA, "input_lease_acquire", map[string]any{"holder": "alpha"})
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	text, err := leaseResultText(res)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	id := leaseIDOf(t, text)

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		type owner struct {
			ctx    context.Context
			holder string
		}
		owners := []owner{{ctxB, "beta"}, {ctxA, "alpha"}}
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			res, err := leaseRaw(s, ctxCLI, "input_lease_release", map[string]any{"lease_id": id})
			if err != nil {
				return
			}
			if text, _ := leaseResultText(res); text != `{"released":true}` {
				return
			}
			next := owners[i%2]
			res, err = leaseRaw(s, next.ctx, "input_lease_acquire", map[string]any{"holder": next.holder})
			if err != nil {
				return
			}
			text, err := leaseResultText(res)
			var got struct {
				LeaseID string `json:"lease_id"`
			}
			if err != nil || json.Unmarshal([]byte(text), &got) != nil || got.LeaseID == "" {
				return
			}
			id = got.LeaseID
		}
	}()

	deadline := time.Now().Add(300 * time.Millisecond)
	for reads := 0; time.Now().Before(deadline); reads++ {
		text := leaseCall(t, s, ctxA, "input_lease_status", nil)
		var st struct {
			Held          bool   `json:"held"`
			Holder        string `json:"holder"`
			OwnerIsCaller bool   `json:"owner_is_caller"`
		}
		if err := json.Unmarshal([]byte(text), &st); err != nil {
			t.Fatalf("status text is not JSON: %v (%q)", err, text)
		}
		if st.Held && st.Holder != "alpha" && st.Holder != "beta" {
			t.Fatalf("status reports an unknown holder: %q", text)
		}
		if st.OwnerIsCaller != (st.Held && st.Holder == "alpha") {
			t.Fatalf("torn status after %d reads: %q — holder %q does not go with owner_is_caller=%v", reads, text, st.Holder, st.OwnerIsCaller)
		}
	}
	close(stop)
	wg.Wait()
	leaseCall(t, s, ctxCLI, "input_lease_release", map[string]any{"lease_id": id})
}
