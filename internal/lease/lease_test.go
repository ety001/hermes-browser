package lease

import (
	"context"
	"testing"
	"time"
)

// TestSmoke walks the basic path once with the real clock: acquire →
// status shows the caller as holder → renew pushes expiry → release →
// status shows nobody holding. The full state-machine matrix (TTL
// clamping, wait wakeup, both auth paths) is covered by P1-3.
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
