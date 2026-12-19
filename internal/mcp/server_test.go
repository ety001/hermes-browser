package mcp

import (
	"context"
	"errors"
	"maps"
	"slices"
	"testing"

	"github.com/ety001/hermes-browser/internal/config"
	"github.com/ety001/hermes-browser/internal/ws"
	mcplib "github.com/mark3labs/mcp-go/mcp"
)

func newTestServer() *Server {
	cfg := config.DefaultConfig()
	cfg.Browser.DefaultTimeout = 30000
	hub := ws.NewHub(cfg)
	return NewServer(cfg, hub)
}

func TestNewServer(t *testing.T) {
	s := newTestServer()
	if s == nil {
		t.Fatal("expected non-nil server")
	}
	if s.MCPServer() == nil {
		t.Fatal("expected non-nil MCPServer")
	}
}

func TestIsExtensionConnected(t *testing.T) {
	s := newTestServer()
	if s.IsExtensionConnected() {
		t.Error("expected IsExtensionConnected to be false with no client")
	}
}

func TestAllToolsRegistered(t *testing.T) {
	s := newTestServer()
	tools := s.MCPServer().ListTools()
	if tools == nil {
		t.Fatal("expected non-nil tools map")
	}

	expectedTools := []string{
		"navigate", "screenshot", "get_content", "click", "type",
		"scroll", "execute_js", "wait_for", "get_cookies", "list_tabs",
		"switch_tab", "close_tab", "new_tab", "hover", "select_option",
		"lock_tab", "unlock_tab", "get_field_state", "resync_input",
		"input_lease_acquire", "input_lease_renew",
		"input_lease_release", "input_lease_status",
	}

	if len(tools) != len(expectedTools) {
		t.Errorf("expected %d tools, got %d", len(expectedTools), len(tools))
	}

	for _, name := range expectedTools {
		if _, ok := tools[name]; !ok {
			t.Errorf("expected tool '%s' not found", name)
		}
	}
}

func TestToolDescriptions(t *testing.T) {
	s := newTestServer()
	tools := s.MCPServer().ListTools()

	type testCase struct {
		name       string
		wantMinLen int
	}
	cases := []testCase{
		{"navigate", 10}, {"screenshot", 10}, {"get_content", 10},
		{"click", 10}, {"type", 10}, {"scroll", 5},
		{"execute_js", 10}, {"wait_for", 10}, {"get_cookies", 10},
		{"list_tabs", 5}, {"switch_tab", 10}, {"close_tab", 10},
		{"new_tab", 5}, {"hover", 10}, {"select_option", 10},
		// Input-lease descriptions are written for LLM agents (what the
		// lease covers, what stays unaffected, release duty, wait cap,
		// lease_id): keep them substantial.
		{"input_lease_acquire", 100}, {"input_lease_renew", 50},
		{"input_lease_release", 50}, {"input_lease_status", 50},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st, ok := tools[tc.name]
			if !ok {
				t.Fatalf("tool '%s' not found", tc.name)
			}
			if st.Tool.Description == "" {
				t.Errorf("tool '%s' has empty description", tc.name)
			}
			if len(st.Tool.Description) < tc.wantMinLen {
				t.Errorf("tool '%s' description too short (%d chars)", tc.name, len(st.Tool.Description))
			}
		})
	}
}

func TestToolRequiredParams(t *testing.T) {
	s := newTestServer()
	tools := s.MCPServer().ListTools()

	type testCase struct {
		name           string
		requiredParams []string
	}
	cases := []testCase{
		{"navigate", []string{"url"}},
		{"click", []string{"selector"}},
		{"type", []string{"selector", "text"}},
		{"execute_js", []string{"expression"}},
		{"wait_for", []string{"selector"}},
		{"switch_tab", []string{"tab_id"}},
		{"hover", []string{"selector"}},
		{"select_option", []string{"selector", "value"}},
		{"input_lease_acquire", []string{"holder"}},
		{"input_lease_renew", nil},
		{"input_lease_release", nil},
		{"input_lease_status", nil},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st, ok := tools[tc.name]
			if !ok {
				t.Fatalf("tool '%s' not found", tc.name)
			}

			schema := st.Tool.InputSchema
			if schema.Type != "object" {
				t.Errorf("schema type should be 'object', got '%s'", schema.Type)
			}

			for _, param := range tc.requiredParams {
				if _, ok := schema.Properties[param]; !ok {
					t.Errorf("missing required parameter '%s'", param)
				}
			}

			if len(tc.requiredParams) > 0 && len(schema.Required) == 0 {
				t.Errorf("has required params but Required array is empty")
			}
			// The Required array must be exactly the listed set: an
			// optional argument marked required (or a required one left
			// out) is a schema that lies to the model.
			if got, want := sortedStrings(schema.Required), sortedStrings(tc.requiredParams); !equalStrings(got, want) {
				t.Errorf("Required = %v, want exactly %v", got, want)
			}
		})
	}
}

func TestToolOptionalParams(t *testing.T) {
	s := newTestServer()
	tools := s.MCPServer().ListTools()

	type testCase struct {
		name           string
		optionalParams []string
	}
	cases := []testCase{
		{"navigate", []string{"wait_until", "timeout"}},
		{"screenshot", []string{"selector", "format", "quality"}},
		{"get_content", []string{"selector", "type"}},
		{"type", []string{"clear_first", "press_enter"}},
		{"scroll", []string{"direction", "amount"}},
		{"execute_js", []string{"return_value"}},
		{"input_lease_acquire", []string{"purpose", "ttl_s", "wait_s"}},
		{"input_lease_renew", []string{"ttl_s", "lease_id"}},
		{"input_lease_release", []string{"lease_id"}},
		{"input_lease_status", []string{"lease_id"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st, ok := tools[tc.name]
			if !ok {
				t.Fatalf("tool '%s' not found", tc.name)
			}
			schema := st.Tool.InputSchema
			for _, param := range tc.optionalParams {
				prop, ok := schema.Properties[param]
				if !ok {
					t.Errorf("missing optional parameter '%s'", param)
					continue
				}
				for _, req := range schema.Required {
					if req == param {
						t.Errorf("parameter '%s' is listed as optional but is marked required", param)
					}
				}
				propSchema, ok := prop.(map[string]any)
				if !ok {
					t.Errorf("optional parameter '%s' schema is %T, want an object", param, prop)
					continue
				}
				if _, ok := propSchema["type"].(string); !ok {
					t.Errorf("optional parameter '%s' has no type in its schema", param)
				}
			}
		})
	}
}

// sortedStrings returns a sorted copy; nil and empty are the same set.
func sortedStrings(in []string) []string {
	out := slices.Clone(in)
	slices.Sort(out)
	return out
}

func equalStrings(a, b []string) bool {
	return slices.Equal(a, b)
}

// serverLocalTools are MCP tools that are pure server-side state and have
// no corresponding WebSocket method: the input_lease_* tools talk only to
// the in-process lease Manager (lease_tools.go) and never reach the
// extension, so TestToolNamesMatchWSMethods excludes them.
var serverLocalTools = map[string]bool{
	"input_lease_acquire": true,
	"input_lease_renew":   true,
	"input_lease_release": true,
	"input_lease_status":  true,
}

// TestServerLocalToolsAreTheLeaseTools keeps the exclusion set in
// TestToolNamesMatchWSMethods honest: exactly the four input_lease tools,
// each of them registered. An extra entry there would let a future tool
// silently skip the WS-method check.
func TestServerLocalToolsAreTheLeaseTools(t *testing.T) {
	want := []string{"input_lease_acquire", "input_lease_release", "input_lease_renew", "input_lease_status"}
	if got := slices.Sorted(maps.Keys(serverLocalTools)); !equalStrings(got, want) {
		t.Errorf("serverLocalTools = %v, want exactly %v", got, want)
	}
	s := newTestServer()
	registered := s.MCPServer().ListTools()
	for name := range serverLocalTools {
		if _, ok := registered[name]; !ok {
			t.Errorf("serverLocalTools lists %q, which is not a registered tool", name)
		}
	}
}

func TestToolNamesMatchWSMethods(t *testing.T) {
	wsMethods := map[string]bool{
		"navigate": true, "screenshot": true, "get_content": true,
		"click": true, "type": true, "scroll": true, "execute_js": true,
		"wait_for": true, "get_cookies": true, "list_tabs": true,
		"switch_tab": true, "close_tab": true, "new_tab": true,
		"hover": true, "select_option": true,
		"lock_tab": true, "unlock_tab": true,
		"get_field_state": true, "resync_input": true,
	}

	s := newTestServer()
	for name := range s.MCPServer().ListTools() {
		if serverLocalTools[name] {
			continue
		}
		if !wsMethods[name] {
			t.Errorf("tool '%s' has no matching WS method constant", name)
		}
	}
}

func TestToolHandlerExists(t *testing.T) {
	s := newTestServer()
	for name, st := range s.MCPServer().ListTools() {
		if st.Handler == nil {
			t.Errorf("tool '%s' has nil handler", name)
		}
	}
}

func TestHandleNavigateWithoutExtension(t *testing.T) {
	s := newTestServer()

	req := mcplib.CallToolRequest{
		Params: mcplib.CallToolParams{
			Name: "navigate",
			Arguments: map[string]any{
				"url": "https://example.com",
			},
		},
	}

	result, err := s.handleNavigate(nil, req)
	if err != nil {
		t.Fatalf("handleNavigate unexpected error: %v", err)
	}
	if result == nil {
		t.Fatal("handleNavigate returned nil")
	}

	// Should contain an error message about no Extension
	if len(result.Content) == 0 {
		t.Fatal("expected non-empty content")
	}
	// NewToolResultText is used (not NewToolResultError), so IsError may be false
	// but the text should indicate the issue
	if !result.IsError {
		// Check text content for error indication
		foundError := false
		for _, c := range result.Content {
			if tc, ok := c.(mcplib.TextContent); ok {
				if tc.Text != "" {
					foundError = true
					break
				}
			}
		}
		if !foundError {
			t.Error("expected some content in result")
		}
	}
}

// toolText returns the text of a tool result's first TextContent entry.
func toolText(t *testing.T, res *mcplib.CallToolResult) string {
	t.Helper()
	if res == nil || len(res.Content) == 0 {
		t.Fatal("tool returned no content")
	}
	tc, ok := res.Content[0].(mcplib.TextContent)
	if !ok {
		t.Fatalf("tool returned %T, want mcplib.TextContent", res.Content[0])
	}
	return tc.Text
}

// TestGetActiveTabIDPriority pins the resolution order documented on
// getActiveTabID: tab lock > explicit tab_id > last tab > active tab.
// No Extension is connected, so a case that reaches the active-tab fallback
// fails with ws.ErrNoExtensionConnected — that is how the test tells
// "resolved locally" apart from "queried the Extension".
func TestGetActiveTabIDPriority(t *testing.T) {
	cases := []struct {
		name    string
		locked  int
		last    int
		args    map[string]any
		wantID  int
		wantErr error
	}{
		{"tab lock wins over explicit tab_id", 3, 7, map[string]any{"tab_id": float64(11)}, 3, nil},
		{"tab lock wins over last tab", 3, 7, nil, 3, nil},
		{"explicit tab_id wins over last tab", 0, 7, map[string]any{"tab_id": float64(11)}, 11, nil},
		// An explicit tab_id of 0 is an answer too: it is forwarded as-is
		// and the Extension decides what tab 0 means. It must neither be
		// replaced by lastTab nor trigger the active-tab query.
		{"explicit tab_id 0 is honored", 0, 7, map[string]any{"tab_id": float64(0)}, 0, nil},
		{"last tab used when no tab_id", 0, 7, nil, 7, nil},
		{"non-numeric tab_id falls through to last tab", 0, 7, map[string]any{"tab_id": "abc"}, 7, nil},
		{"nothing local: active-tab fallback is queried", 0, 0, nil, 0, ws.ErrNoExtensionConnected},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestServer()
			s.setLockedTab("", tc.locked)
			s.setLastTab("", tc.last)

			gotID, gotErr := s.getActiveTabID(context.Background(), tc.args)
			if gotID != tc.wantID || !errors.Is(gotErr, tc.wantErr) {
				t.Errorf("getActiveTabID() = (%d, %v), want (%d, %v)", gotID, gotErr, tc.wantID, tc.wantErr)
			}
		})
	}
}

// TestLockUnlockTabWithoutExtension pins the lock_tab / unlock_tab contract
// on the paths that need no Extension: lock_tab with an explicit tab_id sets
// the lock, and unlock_tab reports the tab it released, clears the lock and
// leaves lastTab alone.
func TestLockUnlockTabWithoutExtension(t *testing.T) {
	s := newTestServer()
	s.setLastTab("", 7)

	res, err := s.handleLockTab(nil, mcplib.CallToolRequest{
		Params: mcplib.CallToolParams{
			Name:      "lock_tab",
			Arguments: map[string]any{"tab_id": float64(42)},
		},
	})
	if err != nil {
		t.Fatalf("handleLockTab unexpected error: %v", err)
	}
	if got := toolText(t, res); got != "Tab locked: 42. All operations are now confined to this tab. new_tab is disabled; navigate loads URLs inside it." {
		t.Errorf("lock_tab text = %q", got)
	}
	if got := s.lockedTab(""); got != 42 {
		t.Errorf("lockedTab(\"\") after lock_tab = %d, want 42", got)
	}

	unlockReq := mcplib.CallToolRequest{Params: mcplib.CallToolParams{Name: "unlock_tab"}}
	res, err = s.handleUnlockTab(nil, unlockReq)
	if err != nil {
		t.Fatalf("handleUnlockTab unexpected error: %v", err)
	}
	if got := toolText(t, res); got != "Tab unlocked (was 42). navigate opens new tabs again." {
		t.Errorf("unlock_tab text = %q", got)
	}
	if got := s.lockedTab(""); got != 0 {
		t.Errorf("lockedTab(\"\") after unlock_tab = %d, want 0", got)
	}
	if got := s.lastTab(""); got != 7 {
		t.Errorf("lastTab(\"\") after unlock_tab = %d, want 7 (unlock must not touch lastTab)", got)
	}

	res, err = s.handleUnlockTab(nil, unlockReq)
	if err != nil {
		t.Fatalf("second handleUnlockTab unexpected error: %v", err)
	}
	if got := toolText(t, res); got != "No tab lock was active." {
		t.Errorf("second unlock_tab text = %q", got)
	}
}
