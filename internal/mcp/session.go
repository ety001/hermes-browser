package mcp

import (
	"context"

	"github.com/mark3labs/mcp-go/server"
)

// sessionID extracts the MCP session identity carried by a request context.
// Later phases (P2) use it to isolate tab locks and input-lease ownership
// per MCP session; an empty string means the call had no session identity.
//
// A nil ctx counts as session-less too: handlers are unit-tested with a nil
// ctx, and once they resolve identity through here that must read as "no
// session", not panic.
func sessionID(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if session := server.ClientSessionFromContext(ctx); session != nil {
		return session.SessionID()
	}
	return ""
}
