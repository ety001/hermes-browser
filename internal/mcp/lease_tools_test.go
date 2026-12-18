package mcp

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	mcplib "github.com/mark3labs/mcp-go/mcp"
)

// TestInputLeaseToolsWithoutExtension exercises the full acquire → renew →
// status → release flow with NO extension connected, which is itself the
// P1-4 DoD: the lease tools are pure server-side state and never send a WS
// command. The caller has no MCP session (nil ctx → empty sessionID), so
// every authorization below runs through the lease_id token path (§3.2).
func TestInputLeaseToolsWithoutExtension(t *testing.T) {
	s := newTestServer()

	// acquire: default TTL (120) applies because ttl_s is omitted.
	acqRes, err := s.handleInputLeaseAcquire(nil, mcplib.CallToolRequest{
		Params: mcplib.CallToolParams{
			Name: "input_lease_acquire",
			Arguments: map[string]any{
				"holder":  "minimal-test",
				"purpose": "P1-4 smoke",
			},
		},
	})
	if err != nil {
		t.Fatalf("handleInputLeaseAcquire unexpected error: %v", err)
	}
	acqText := toolText(t, acqRes)
	if strings.ContainsAny(acqText, "\n\r") {
		t.Errorf("acquire result is not single-line JSON: %q", acqText)
	}

	var acquired struct {
		LeaseID    string `json:"lease_id"`
		Holder     string `json:"holder"`
		ExpiresInS int    `json:"expires_in_s"`
	}
	if err := json.Unmarshal([]byte(acqText), &acquired); err != nil {
		t.Fatalf("acquire result is not JSON: %v (%q)", err, acqText)
	}
	if acquired.LeaseID == "" {
		t.Error("acquire result has empty lease_id")
	}
	if acquired.Holder != "minimal-test" {
		t.Errorf("acquire holder = %q, want minimal-test", acquired.Holder)
	}
	// Default TTL is 120s; ceil-rounded remaining lifetime is 120 or
	// marginally less on a slow test machine — never above it.
	if acquired.ExpiresInS <= 0 || acquired.ExpiresInS > 120 {
		t.Errorf("acquire expires_in_s = %d, want 1..120", acquired.ExpiresInS)
	}

	// renew with the returned lease_id: expiry moves to now+ttl_s.
	renewRes, err := s.handleInputLeaseRenew(nil, mcplib.CallToolRequest{
		Params: mcplib.CallToolParams{
			Name: "input_lease_renew",
			Arguments: map[string]any{
				"lease_id": acquired.LeaseID,
				"ttl_s":    float64(60),
			},
		},
	})
	if err != nil {
		t.Fatalf("handleInputLeaseRenew unexpected error: %v", err)
	}
	renewText := toolText(t, renewRes)
	var renewed struct {
		ExpiresInS int `json:"expires_in_s"`
	}
	if err := json.Unmarshal([]byte(renewText), &renewed); err != nil {
		t.Fatalf("renew result is not JSON: %v (%q)", err, renewText)
	}
	if renewed.ExpiresInS < 59 || renewed.ExpiresInS > 60 {
		t.Errorf("renew expires_in_s = %d, want 59..60 (ttl_s=60)", renewed.ExpiresInS)
	}

	// status from the session-less caller: lease visible, but the caller
	// owns it by token only, so owner_is_caller stays false (§3.2).
	statusRes, err := s.handleInputLeaseStatus(nil, mcplib.CallToolRequest{
		Params: mcplib.CallToolParams{Name: "input_lease_status"},
	})
	if err != nil {
		t.Fatalf("handleInputLeaseStatus unexpected error: %v", err)
	}
	statusText := toolText(t, statusRes)
	var status struct {
		Held          bool   `json:"held"`
		Holder        string `json:"holder"`
		Purpose       string `json:"purpose"`
		AcquiredAt    string `json:"acquired_at"`
		ExpiresInS    int    `json:"expires_in_s"`
		OwnerIsCaller bool   `json:"owner_is_caller"`
	}
	if err := json.Unmarshal([]byte(statusText), &status); err != nil {
		t.Fatalf("status result is not JSON: %v (%q)", err, statusText)
	}
	if !status.Held {
		t.Error("status held = false, want true while the lease is held")
	}
	if status.Holder != "minimal-test" || status.Purpose != "P1-4 smoke" {
		t.Errorf("status holder/purpose = %q/%q, want minimal-test/P1-4 smoke", status.Holder, status.Purpose)
	}
	if _, err := time.Parse(time.RFC3339, status.AcquiredAt); err != nil {
		t.Errorf("status acquired_at %q is not RFC3339: %v", status.AcquiredAt, err)
	}
	if status.ExpiresInS < 59 || status.ExpiresInS > 60 {
		t.Errorf("status expires_in_s = %d, want 59..60 after the renew", status.ExpiresInS)
	}
	if status.OwnerIsCaller {
		t.Error("status owner_is_caller = true for a session-less caller, want false")
	}

	// acquire while held: LEASE_HELD text with the current holder, and the
	// Go error stays nil like every other tool failure.
	heldRes, err := s.handleInputLeaseAcquire(nil, mcplib.CallToolRequest{
		Params: mcplib.CallToolParams{
			Name:      "input_lease_acquire",
			Arguments: map[string]any{"holder": "intruder"},
		},
	})
	if err != nil {
		t.Fatalf("blocked handleInputLeaseAcquire unexpected error: %v", err)
	}
	heldText := toolText(t, heldRes)
	if !strings.HasPrefix(heldText, "Error [LEASE_HELD]: holder=minimal-test purpose=P1-4 smoke expires_in_s=") {
		t.Errorf("blocked acquire text = %q, want Error [LEASE_HELD]: holder=minimal-test purpose=P1-4 smoke expires_in_s=…", heldText)
	}

	// release with the lease_id token.
	releaseRes, err := s.handleInputLeaseRelease(nil, mcplib.CallToolRequest{
		Params: mcplib.CallToolParams{
			Name:      "input_lease_release",
			Arguments: map[string]any{"lease_id": acquired.LeaseID},
		},
	})
	if err != nil {
		t.Fatalf("handleInputLeaseRelease unexpected error: %v", err)
	}
	if got := toolText(t, releaseRes); got != `{"released":true}` {
		t.Errorf("release text = %q, want {\"released\":true}", got)
	}

	// status after release: everything back to the zero shape, with an
	// empty acquired_at string.
	statusRes, err = s.handleInputLeaseStatus(nil, mcplib.CallToolRequest{
		Params: mcplib.CallToolParams{Name: "input_lease_status"},
	})
	if err != nil {
		t.Fatalf("post-release handleInputLeaseStatus unexpected error: %v", err)
	}
	statusText = toolText(t, statusRes)
	if statusText != `{"held":false,"holder":"","purpose":"","acquired_at":"","expires_in_s":0,"owner_is_caller":false}` {
		t.Errorf("post-release status text = %q, want the zero shape", statusText)
	}
}
