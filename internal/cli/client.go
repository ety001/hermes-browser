// MCP HTTP client for the lease CLI: one session per command (initialize →
// tool call → close), the Bearer token from the server config, and the
// result-shape translation every subcommand relies on.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/ety001/hermes-browser/internal/config"
	mcpclient "github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	mcplib "github.com/mark3labs/mcp-go/mcp"
)

// mcpURL derives the /mcp endpoint from the server's http.bind. Wildcard
// hosts bind every interface but are not dialable, so they become
// 127.0.0.1 — the CLI runs on the same machine as the server (§3.3).
// A malformed bind is a configuration error (the server itself could not
// have started with it), not a connection failure: it is reported before
// any dial so it can never take the degradation path.
func mcpURL(bind string) (string, error) {
	if bind == "" {
		return "", errors.New("HTTP bind not configured")
	}
	host, port, err := net.SplitHostPort(bind)
	if err != nil {
		return "", fmt.Errorf("invalid server.http.bind %q: %w", bind, err)
	}
	if n, perr := strconv.Atoi(port); perr != nil || n < 1 || n > 65535 {
		return "", fmt.Errorf("invalid server.http.bind %q: port %q is not a valid port number", bind, port)
	}
	switch host {
	case "", "0.0.0.0", "::", "[::]", "0:0:0:0:0:0:0:0":
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port) + "/mcp", nil
}

// loadConfig resolves and loads the server config the way the server does:
// an explicit path must exist (P1-7), the environment and the conventional
// locations apply otherwise. No command line is parsed here.
func loadConfig(explicit string) (*config.Config, error) {
	path, err := config.ResolveConfigPath(explicit)
	if err != nil {
		return nil, err
	}
	return config.LoadFrom(path)
}

// session is the part of the MCP client the subcommands use. An interface
// so unit tests can script the tool replies without a server; P1-9 adds
// the real-server integration tests.
type session interface {
	callTool(name string, args map[string]any) (*toolReply, error)
	Close()
}

// mcpSession is a live client session: NewStreamableHttpClient + Start +
// Initialize, closed by Close (which ends the MCP session server-side).
type mcpSession struct {
	c *mcpclient.Client
}

// dialSession opens and initializes one MCP session against the server the
// config points at. Callers translate the error with classify (a refused
// connection and an old binary degrade; auth failures do not).
func dialSession(cfg *config.Config) (*mcpSession, error) {
	url, err := mcpURL(cfg.Server.HTTP.Bind)
	if err != nil {
		return nil, err
	}
	c, err := mcpclient.NewStreamableHttpClient(url,
		transport.WithHTTPHeaders(map[string]string{
			"Authorization": "Bearer " + cfg.GetHTTPToken(),
		}),
		// A non-blocking acquire can wait up to the server's max_wait_s
		// before answering; give every request headroom above that so a
		// server-side block never looks like a client-side failure.
		transport.WithHTTPTimeout(time.Duration(cfg.InputLease.MaxWaitSecs)*time.Second+60*time.Second),
	)
	if err != nil {
		return nil, err
	}
	ctx := context.Background()
	if err := c.Start(ctx); err != nil {
		c.Close()
		return nil, err
	}
	initReq := mcplib.InitializeRequest{}
	initReq.Params.ClientInfo = mcplib.Implementation{
		Name:    "hermes-browser-lease-cli",
		Version: "1.0.0",
	}
	if _, err := c.Initialize(ctx, initReq); err != nil {
		c.Close()
		return nil, err
	}
	return &mcpSession{c: c}, nil
}

// Close ends the session (the transport deletes it server-side). An error
// here is never actionable for the CLI — the calls already happened.
func (s *mcpSession) Close() {
	if s != nil && s.c != nil {
		_ = s.c.Close()
	}
}

// callTool invokes one tool and translates its reply. Lease tools report
// failures as text with a nil Go error, so a nil error here does NOT mean
// success — inspect the returned toolReply (replyJSON / replyHeld /
// replyNotOwner / replyToolErr). A non-nil error is transport/protocol
// level; classify turns it into the degradation decision.
func (s *mcpSession) callTool(name string, args map[string]any) (*toolReply, error) {
	req := mcplib.CallToolRequest{}
	req.Params.Name = name
	req.Params.Arguments = args
	res, err := s.c.CallTool(context.Background(), req)
	if err != nil {
		return nil, err
	}
	text, err := resultText(res)
	if err != nil {
		return nil, err
	}
	return parseToolReply(text), nil
}

// resultText extracts the single text entry the lease tools return.
func resultText(res *mcplib.CallToolResult) (string, error) {
	if res == nil {
		return "", errors.New("tool returned no result")
	}
	if len(res.Content) != 1 {
		return "", fmt.Errorf("tool returned %d content entries, want exactly one text entry", len(res.Content))
	}
	tc, ok := res.Content[0].(mcplib.TextContent)
	if !ok {
		return "", fmt.Errorf("tool returned %T, want text", res.Content[0])
	}
	return tc.Text, nil
}

// replyKind is the parsed shape of a lease tool's text reply (§3.3).
type replyKind int

const (
	// replyJSON: success — the single-line JSON the tools return.
	replyJSON replyKind = iota
	// replyHeld: "Error [LEASE_HELD]: …" — someone else holds the lease.
	replyHeld
	// replyNotOwner: "Error [LEASE_NOT_OWNER]: …" — the token/session is
	// not the current holder (expired, released, taken over).
	replyNotOwner
	// replyToolErr: any other "Error …" text (bad arguments, internal).
	replyToolErr
)

// toolReply is one lease tool call's outcome, parsed once and shared by
// every subcommand.
type toolReply struct {
	kind replyKind
	raw  string          // the complete tool text, verbatim
	json json.RawMessage // replyJSON only: the raw JSON payload
}

// parseToolReply classifies tool text. Success is a JSON object; the two
// named error codes get their own kinds because the CLI maps them to exit
// codes and recovery steps (75 / delete stale token and re-acquire); every
// other "Error …" is a plain failure.
func parseToolReply(text string) *toolReply {
	r := &toolReply{raw: text}
	switch {
	case strings.HasPrefix(text, "{"):
		if json.Unmarshal([]byte(text), new(json.RawMessage)) == nil {
			r.kind = replyJSON
			r.json = json.RawMessage(text)
			return r
		}
		r.kind = replyToolErr
	case strings.HasPrefix(text, "Error [LEASE_HELD]: "):
		r.kind = replyHeld
	case strings.HasPrefix(text, "Error [LEASE_NOT_OWNER]: "):
		r.kind = replyNotOwner
	default:
		r.kind = replyToolErr
	}
	return r
}

// Typed views of the success payloads (§3.3 result shapes).
type acquireResult struct {
	LeaseID    string `json:"lease_id"`
	Holder     string `json:"holder"`
	ExpiresInS int    `json:"expires_in_s"`
}

type statusResult struct {
	Held          bool   `json:"held"`
	Holder        string `json:"holder"`
	Purpose       string `json:"purpose"`
	AcquiredAt    string `json:"acquired_at"`
	ExpiresInS    int    `json:"expires_in_s"`
	OwnerIsCaller bool   `json:"owner_is_caller"`
}

type renewResult struct {
	ExpiresInS int `json:"expires_in_s"`
}

// decodeJSON unmarshals a reply's payload into v.
func decodeJSON(r *toolReply, v any) error {
	if r == nil {
		return errors.New("no tool reply")
	}
	if r.kind != replyJSON {
		return fmt.Errorf("tool did not return JSON: %s", r.raw)
	}
	return json.Unmarshal(r.json, v)
}
