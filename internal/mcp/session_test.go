package mcp

import (
	"context"
	"testing"

	"github.com/mark3labs/mcp-go/server"
)

func TestSessionIDWithoutSession(t *testing.T) {
	if got := sessionID(context.Background()); got != "" {
		t.Fatalf("sessionID(context.Background()) = %q, want \"\"", got)
	}
}

func TestSessionIDNilContext(t *testing.T) {
	// Handlers are unit-tested with a nil ctx; that must read as "no
	// session", not panic inside ClientSessionFromContext.
	if got := sessionID(nil); got != "" {
		t.Fatalf("sessionID(nil) = %q, want \"\"", got)
	}
}

func TestSessionIDWithInProcessSession(t *testing.T) {
	session := server.NewInProcessSession("test-session-P0-4", nil)
	s := newTestServer()
	ctx := s.MCPServer().WithContext(context.Background(), session)

	got := sessionID(ctx)
	if got == "" {
		t.Fatal("sessionID(ctx with session) = \"\", want non-empty")
	}
	if want := session.SessionID(); got != want {
		t.Fatalf("sessionID(ctx with session) = %q, want the session's SessionID() %q", got, want)
	}
}
