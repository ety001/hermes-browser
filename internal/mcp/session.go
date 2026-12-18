package mcp

import (
	"context"

	"github.com/mark3labs/mcp-go/server"
)

// sessionID extracts the MCP session identity carried by a request context.
// Later phases (P2) use it to isolate tab locks and input-lease ownership
// per MCP session; an empty string means the call had no session identity.
func sessionID(ctx context.Context) string {
	if session := server.ClientSessionFromContext(ctx); session != nil {
		return session.SessionID()
	}
	return ""
}
