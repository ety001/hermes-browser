package mcp

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/ety001/hermes-browser/internal/lease"
	mcplib "github.com/mark3labs/mcp-go/mcp"
)

// Input-lease tools (docs/PLAN-INPUT-LEASE.md §3.3).
//
// These four tools are pure server-side state: they never send a WebSocket
// command to the extension, so they keep working while the extension is
// disconnected (P1-4 DoD). The lease itself lives in internal/lease; the
// handlers below only translate between tool arguments/results and the
// Manager API, and resolve the caller identity through sessionID(ctx)
// (§3.2): a non-empty lease_id argument is a bearer token and wins,
// otherwise the MCP session identity is used.
//
// mcp-go does not validate arguments against the tool schema (that is
// opt-in and off here), so every argument is checked by the handler: a
// value of the wrong type is reported as "Error: …" instead of being
// silently dropped — a dropped wait_s would turn a blocking call into a
// non-blocking one, and a dropped lease_id would silently switch a token
// check to a session check.
//
// The descriptions are written for LLM agents and follow §2.3 / §3.5 /
// §3.6: they list what the lease covers and what it does not touch, the
// release duty, the single-call wait cap (I7) and the lease_id token, and
// they say plainly that the lease is cooperative — no mode enforces it on
// foreground tools until P2 lands.

var inputLeaseAcquireTool = mcplib.NewTool("input_lease_acquire",
	mcplib.WithDescription("Acquire the exclusive foreground-input lease: the mutual exclusion between drivers for the keyboard focus, mouse pointer and visible tab. Acquire it before foreground-changing work — switch_tab, new_tab, navigate on an unlocked tab, close_tab of the visible tab, or OS-level input outside this server (xdotool, crossdesk) — and hold it only for that write sequence. Read-only and background tools (screenshot, list_tabs, get_cookies, get_content, get_field_state, click, type, execute_js, ...) never need it: do not acquire for those. The lease is cooperative — this server does not (yet) refuse foreground tools to non-holders; it only coordinates drivers that check it. You MUST release the lease with input_lease_release as soon as your input sequence ends; otherwise it expires on its own after ttl_s. If someone else holds it, the call blocks up to wait_s (capped by the server's max_wait_s, 30s by default) and then fails with LEASE_HELD naming the current holder. To wait longer, loop the call yourself instead of raising wait_s. Save the lease_id from the response: it authorizes input_lease_renew / input_lease_release from any session."),
	mcplib.WithString("holder",
		mcplib.Description("Human-readable name of whoever drives the foreground (e.g. aws-sso-auth, gemini-brainstorm)"),
		mcplib.Required(),
	),
	mcplib.WithString("purpose",
		mcplib.Description("What the lease is for; shown to other agents in status and LEASE_HELD errors"),
	),
	mcplib.WithNumber("ttl_s",
		mcplib.Description("Lease duration in whole seconds (rounded to the nearest second); omitted or 0 uses the configured default (120s); clamped to 10s..max_ttl_s (600s by default)"),
	),
	mcplib.WithNumber("wait_s",
		mcplib.Description("Seconds to block waiting for a free lease (rounded to the nearest second); 0 fails immediately with LEASE_HELD. Single-call cap is max_wait_s (30s by default) — loop instead for longer waits"),
	),
)

var inputLeaseRenewTool = mcplib.NewTool("input_lease_renew",
	mcplib.WithDescription("Extend the foreground-input lease you hold: its expiry moves to now+ttl_s (omitted or 0 = configured default TTL, clamped to 10s..max_ttl_s, 600s by default). Pass the lease_id returned by input_lease_acquire when calling from a session other than the one that acquired it (token auth); otherwise your MCP session authorizes the call. Fails with LEASE_NOT_OWNER when the lease expired, was released or was taken by someone else — re-acquire then."),
	mcplib.WithNumber("ttl_s",
		mcplib.Description("New lease duration in whole seconds (rounded to the nearest second); omitted or 0 uses the configured default"),
	),
	mcplib.WithString("lease_id",
		mcplib.Description("Token from input_lease_acquire; required only when renewing from a different session than the acquirer's"),
	),
)

var inputLeaseReleaseTool = mcplib.NewTool("input_lease_release",
	mcplib.WithDescription("Release the foreground-input lease when your input sequence is done — always do this; other drivers wait while you hold it. Pass the lease_id returned by input_lease_acquire when calling from a session other than the one that acquired it (token auth); otherwise your MCP session authorizes the call. Fails with LEASE_NOT_OWNER when you are not the holder."),
	mcplib.WithString("lease_id",
		mcplib.Description("Token from input_lease_acquire; required only when releasing from a different session than the acquirer's"),
	),
)

var inputLeaseStatusTool = mcplib.NewTool("input_lease_status",
	mcplib.WithDescription("Report who currently holds the foreground-input lease: held flag, holder, purpose, acquired_at (RFC3339, empty when free), expires_in_s and owner_is_caller (true only when the call owns the lease — by MCP session identity by default; with lease_id, when that lease_id is the current lease's token: a presented token is authoritative, the same single rule input_lease_renew and input_lease_release authorize by). Never blocks and has no side effects. Use it to decide whether to wait for input_lease_acquire or coordinate with the holder; pass the lease_id returned by input_lease_acquire to check a token before registering it locally. Read tools never need the lease, so a held lease does not affect read-only work."),
	mcplib.WithString("lease_id",
		mcplib.Description("Token from input_lease_acquire. When given, owner_is_caller is decided by the token alone (session identity is ignored), so a fresh session can verify a lease it holds by token"),
	),
)

// Result shapes: field names AND order follow §3.3 exactly; Go marshals
// struct fields in declaration order, so these declarations are the wire
// format. Success responses are single-line JSON text.
type leaseAcquireResult struct {
	LeaseID    string `json:"lease_id"`
	Holder     string `json:"holder"`
	ExpiresInS int    `json:"expires_in_s"`
}

type leaseRenewResult struct {
	ExpiresInS int `json:"expires_in_s"`
}

type leaseReleaseResult struct {
	Released bool `json:"released"`
}

type leaseStatusResult struct {
	Held          bool   `json:"held"`
	Holder        string `json:"holder"`
	Purpose       string `json:"purpose"`
	AcquiredAt    string `json:"acquired_at"` // RFC3339, empty when free
	ExpiresInS    int    `json:"expires_in_s"`
	OwnerIsCaller bool   `json:"owner_is_caller"`
}

// Handler implementations ----------------------------------------------------

func (s *Server) handleInputLeaseAcquire(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
	args := req.GetArguments()

	holder, err := leaseArgString(args, "holder")
	if err != nil {
		return leaseToolErr(err)
	}
	// Trimmed so a blank name cannot be registered: status and LEASE_HELD
	// must be able to tell who drives the foreground.
	holder = strings.TrimSpace(holder)
	purpose, err := leaseArgString(args, "purpose")
	if err != nil {
		return leaseToolErr(err)
	}
	ttlSecs, err := leaseArgSeconds(args, "ttl_s")
	if err != nil {
		return leaseToolErr(err)
	}
	waitSecs, err := leaseArgSeconds(args, "wait_s")
	if err != nil {
		return leaseToolErr(err)
	}

	// The lease package owns every clamp (TTL to 10s..max, wait to
	// 0..max_wait_s) and the holder-must-not-be-empty rule; see
	// leaseArgSeconds for why the conversion itself happens here.
	l, err := s.leases.Acquire(ctx, holder, purpose, sessionID(ctx), ttlSecs, waitSecs)
	if err != nil {
		return leaseToolResultError(err), nil
	}
	s.recordLeaseToken(l.ID)
	return mcplib.NewToolResultText(leaseToolJSON(leaseAcquireResult{
		LeaseID:    l.ID,
		Holder:     l.Holder,
		ExpiresInS: s.leaseSecsUntil(l.ExpiresAt),
	})), nil
}

func (s *Server) handleInputLeaseRenew(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
	args := req.GetArguments()

	ttlSecs, err := leaseArgSeconds(args, "ttl_s")
	if err != nil {
		return leaseToolErr(err)
	}
	leaseID, err := leaseArgString(args, "lease_id")
	if err != nil {
		return leaseToolErr(err)
	}

	l, err := s.leases.Renew(ctx, leaseID, sessionID(ctx), ttlSecs)
	if err != nil {
		return leaseToolResultError(err), nil
	}
	s.recordLeaseToken(l.ID)
	return mcplib.NewToolResultText(leaseToolJSON(leaseRenewResult{
		ExpiresInS: s.leaseSecsUntil(l.ExpiresAt),
	})), nil
}

func (s *Server) handleInputLeaseRelease(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
	leaseID, err := leaseArgString(req.GetArguments(), "lease_id")
	if err != nil {
		return leaseToolErr(err)
	}

	if err := s.leases.Release(leaseID, sessionID(ctx)); err != nil {
		return leaseToolResultError(err), nil
	}
	s.recordLeaseToken("")
	return mcplib.NewToolResultText(leaseToolJSON(leaseReleaseResult{Released: true})), nil
}

func (s *Server) handleInputLeaseStatus(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
	leaseID, err := leaseArgString(req.GetArguments(), "lease_id")
	if err != nil {
		return leaseToolErr(err)
	}

	st := s.leases.Status(sessionID(ctx))

	// owner_is_caller follows the Manager's single authorization gate
	// (isOwner, internal/lease): a presented lease_id is a bearer token
	// and is authoritative — with one given, the session identity is
	// ignored entirely and the answer is "is this the current lease's
	// token"; without one, the session identity decides. Status() itself
	// only compares sessions (it deliberately does not carry the token),
	// so the token branch checks against the ID this Server last saw a
	// handler successfully install (recordLeaseToken), gated on Held so
	// an expired or released lease answers false even though the shadow
	// may not have been cleared by a handler yet (lazy expiry produces no
	// handler call).
	ownerIsCaller := st.OwnerIsCaller
	if leaseID != "" {
		ownerIsCaller = st.Held && s.leaseTokenMatches(leaseID)
	}

	// A free lease comes back as the zero Status (lease.Manager.Status),
	// so its zero AcquiredAt renders as "".
	acquiredAt := ""
	if !st.AcquiredAt.IsZero() {
		acquiredAt = st.AcquiredAt.Format(time.RFC3339)
	}
	return mcplib.NewToolResultText(leaseToolJSON(leaseStatusResult{
		Held:          st.Held,
		Holder:        st.Holder,
		Purpose:       st.Purpose,
		AcquiredAt:    acquiredAt,
		ExpiresInS:    st.ExpiresInSecs,
		OwnerIsCaller: ownerIsCaller,
	})), nil
}

// Lease-token tracking (for input_lease_status's lease_id parameter) -------
//
// The Manager deliberately never exposes the current lease's token through
// its read API: Status is readable by any caller, and the lease ID is a
// bearer credential. input_lease_status's lease_id parameter (P1-8) still
// needs the "is this the current lease" answer for adopt, and
// internal/lease is finalized and must not grow a query method — so the
// Server tracks it at the only place lease mutations happen: its own tool
// handlers. Every successful Acquire/Renew installs the resulting ID, every
// successful Release clears it.
//
// Invariant: all lease state changes flow through these handlers (the
// Manager is reachable only via Server.leases, referenced nowhere else).
// The recorded value can trail the Manager by the microseconds between a
// handler's Manager call returning and its recording call; a status read in
// that window can see the previous lease's token. The Held gate keeps a
// released/expired lease from ever answering true for long, and status is a
// read-only convenience check, so the window is acceptable — a caller that
// acts on the answer (renew/release) is still authenticated by the Manager
// itself.

// recordLeaseToken remembers the lease ID a successful mutation installed
// (or clears the record on release).
func (s *Server) recordLeaseToken(id string) {
	s.leaseMu.Lock()
	defer s.leaseMu.Unlock()
	s.leaseTokenID = id
}

// leaseTokenMatches reports whether id is the token of the lease the
// handlers currently see. Constant-time compare, mirroring the Manager's
// isOwner: status is read-only, but the answer still must not become a
// timing oracle for the bearer token.
func (s *Server) leaseTokenMatches(id string) bool {
	s.leaseMu.Lock()
	defer s.leaseMu.Unlock()
	return s.leaseTokenID != "" &&
		subtle.ConstantTimeCompare([]byte(id), []byte(s.leaseTokenID)) == 1
}

// Argument helpers ------------------------------------------------------------

// leaseArgString reads a string argument. An absent argument and JSON null
// both mean "not given" (empty). Any other non-string value is an error:
// dropping it would let a wrong-typed lease_id fall through to the session
// check (§3.2: a given lease_id is validated as a token, nothing else).
func leaseArgString(args map[string]any, name string) (string, error) {
	v, ok := args[name]
	if !ok || v == nil {
		return "", nil
	}
	s, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("%s must be a string, got %s", name, leaseArgTypeName(v))
	}
	return s, nil
}

// leaseArgSeconds reads a whole-seconds argument (ttl_s, wait_s) as the int
// the lease package takes. It only converts; the clamping to the configured
// ranges stays in internal/lease.
//
// Three things a bare int(v) would get wrong:
//   - a non-number is reported, not silently read as 0 ("ttl_s": "60" must
//     not become the default TTL);
//   - the value is rounded to the nearest second first, so a fraction
//     behaves the same way on every platform and a positive fraction never
//     truncates to 0 (the default TTL) or to "do not wait";
//   - it saturates before the int conversion: converting an out-of-range
//     float to int is implementation-defined in Go (amd64 yields the most
//     negative int, arm64 the largest), which would turn 1e308 into the
//     default TTL on one arch and into the maximum on another. Saturated to
//     MaxInt32 the lease package clamps it to the configured maximum.
func leaseArgSeconds(args map[string]any, name string) (int, error) {
	v, ok := args[name]
	if !ok || v == nil {
		return 0, nil
	}
	var f float64
	switch n := v.(type) {
	case float64: // what encoding/json produces for every JSON number
		f = n
	case json.Number: // a decoder using UseNumber; still a number
		var err error
		if f, err = n.Float64(); err != nil {
			return 0, fmt.Errorf("%s must be a number of seconds, got %q", name, n.String())
		}
	default:
		return 0, fmt.Errorf("%s must be a number of seconds, got %s", name, leaseArgTypeName(v))
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, fmt.Errorf("%s must be a finite number of seconds", name)
	}
	f = math.Round(f)
	if f > math.MaxInt32 {
		f = math.MaxInt32
	} else if f < math.MinInt32 {
		f = math.MinInt32
	}
	return int(f), nil
}

// leaseArgTypeName names a JSON value's type for argument errors.
func leaseArgTypeName(v any) string {
	switch v.(type) {
	case bool:
		return "a boolean"
	case string:
		return "a string"
	case float64, json.Number:
		return "a number"
	case []any:
		return "an array"
	case map[string]any:
		return "an object"
	}
	return fmt.Sprintf("%T", v)
}

// Result helpers ---------------------------------------------------------------

// leaseToolErr renders a plain failure as "Error: …" tool text with a nil
// Go error, like every other failure in this package.
func leaseToolErr(err error) (*mcplib.CallToolResult, error) {
	return mcplib.NewToolResultText(fmt.Sprintf("Error: %v", err)), nil
}

// leaseToolResultError maps an internal/lease error to the tool-text error
// conventions (§3.3): LEASE_HELD carries the current holder's registration
// info, LEASE_NOT_OWNER the reason (current holder, or that no lease is
// held), anything else the plain error text. Like every tool in this
// package it returns text with a nil Go error.
func leaseToolResultError(err error) *mcplib.CallToolResult {
	var he *lease.HeldError
	if errors.As(err, &he) {
		return mcplib.NewToolResultText(fmt.Sprintf(
			"Error [LEASE_HELD]: holder=%s purpose=%s expires_in_s=%d",
			he.Holder, he.Purpose, he.ExpiresInSecs))
	}
	if errors.Is(err, lease.ErrNotOwner) {
		// Drop the "lease not owned by caller: " base the lease package
		// prepends: §3.3 wants "Error [LEASE_NOT_OWNER]: <reason>", where
		// the reason names the current holder or that no lease is held.
		// TrimPrefix is a no-op if the text ever changes shape.
		reason := strings.TrimPrefix(err.Error(), lease.ErrNotOwner.Error()+": ")
		return mcplib.NewToolResultText(fmt.Sprintf("Error [LEASE_NOT_OWNER]: %s", reason))
	}
	return mcplib.NewToolResultText(fmt.Sprintf("Error: %v", err))
}

// leaseToolJSON marshals one of the result structs above to the single-line
// JSON the lease tools return. These structs only hold plain values, so a
// marshal error is impossible in practice; it is still reported as tool
// text rather than a Go error, like every other failure here.
func leaseToolJSON(v any) string {
	data, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprintf("Error: %v", err)
	}
	return string(data)
}

// leaseSecsUntil converts an absolute expiry into whole remaining seconds,
// rounded up and floored at 0 — the same rounding internal/lease uses for
// its ExpiresInSecs, so every expires_in_s these tools report agrees. It
// reads the server clock (s.now), which is also the lease Manager's clock:
// computing against a different clock would let acquire's answer disagree
// with status.
func (s *Server) leaseSecsUntil(until time.Time) int {
	d := until.Sub(s.now())
	if d <= 0 {
		return 0
	}
	secs := d / time.Second
	if d%time.Second != 0 {
		secs++
	}
	return int(secs)
}
