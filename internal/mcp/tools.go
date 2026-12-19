package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	mcplib "github.com/mark3labs/mcp-go/mcp"
)

// Tool definitions -----------------------------------------------------------

var navigateTool = mcplib.NewTool("navigate",
	mcplib.WithDescription("Navigate to a URL and wait for the page to load. When input_lease.mode is advisory or strict, this tool checks the input lease first — only when no tab lock is active (a locked navigate stays inside the locked tab)."),
	mcplib.WithString("url",
		mcplib.Description("The URL to navigate to"),
		mcplib.Required(),
	),
	mcplib.WithString("wait_until",
		mcplib.Description("Wait condition: domcontentloaded, load, networkidle"),
		mcplib.DefaultString("networkidle"),
	),
	mcplib.WithNumber("timeout",
		mcplib.Description("Timeout in milliseconds"),
		mcplib.DefaultNumber(30000),
	),
)

var screenshotTool = mcplib.NewTool("screenshot",
	mcplib.WithDescription("Take a screenshot of the current page or a specific element"),
	mcplib.WithString("selector",
		mcplib.Description("CSS selector of element to capture (optional)"),
	),
	mcplib.WithString("format",
		mcplib.Description("Image format: jpeg or png"),
		mcplib.DefaultString("jpeg"),
	),
	mcplib.WithNumber("quality",
		mcplib.Description("Image quality 0-100 (jpeg only)"),
		mcplib.DefaultNumber(80),
	),
)

var getContentTool = mcplib.NewTool("get_content",
	mcplib.WithDescription("Get text content of the page or a specific element"),
	mcplib.WithString("selector",
		mcplib.Description("CSS selector to extract content from (optional)"),
	),
	mcplib.WithString("type",
		mcplib.Description("Content type: text, markdown, or html"),
		mcplib.DefaultString("text"),
	),
)

var clickTool = mcplib.NewTool("click",
	mcplib.WithDescription("Click on an element matching the CSS selector"),
	mcplib.WithString("selector",
		mcplib.Description("CSS selector of the element to click"),
		mcplib.Required(),
	),
	mcplib.WithNumber("timeout",
		mcplib.Description("Timeout in milliseconds to wait for element"),
		mcplib.DefaultNumber(10000),
	),
)

var typeTool = mcplib.NewTool("type",
	mcplib.WithDescription("Type text into an input field"),
	mcplib.WithString("selector",
		mcplib.Description("CSS selector of the input field"),
		mcplib.Required(),
	),
	mcplib.WithString("text",
		mcplib.Description("Text to type"),
		mcplib.Required(),
	),
	mcplib.WithBoolean("clear_first",
		mcplib.Description("Clear existing content before typing"),
		mcplib.DefaultBool(true),
	),
	mcplib.WithBoolean("press_enter",
		mcplib.Description("Press Enter after typing"),
		mcplib.DefaultBool(false),
	),
)

var scrollTool = mcplib.NewTool("scroll",
	mcplib.WithDescription("Scroll the page up or down"),
	mcplib.WithString("direction",
		mcplib.Description("Scroll direction: up or down"),
		mcplib.DefaultString("down"),
	),
	mcplib.WithString("amount",
		mcplib.Description("Scroll amount: one_page, half_page, or a CSS value like 500px"),
		mcplib.DefaultString("one_page"),
	),
)

var executeJsTool = mcplib.NewTool("execute_js",
	mcplib.WithDescription("Execute JavaScript code in the page context. NOTE: eval-based — fails on pages whose CSP forbids unsafe-eval (e.g. AWS sign-in). Use get_field_state / resync_input / click there instead."),
	mcplib.WithString("expression",
		mcplib.Description("JavaScript code to execute"),
		mcplib.Required(),
	),
	mcplib.WithBoolean("return_value",
		mcplib.Description("Whether to return the result of the last expression"),
		mcplib.DefaultBool(true),
	),
)

var getFieldStateTool = mcplib.NewTool("get_field_state",
	mcplib.WithDescription("Read a form element's live DOM state: bounding rect (viewport coords), viewport-to-screen offset (add to rect to get OS screen coords), focus state, and value length for inputs. Works on CSP-strict pages where execute_js is blocked (static injection, no eval). focus:true focuses the element first — this activates password-manager inline menus. text_prefix finds a button by visible text prefix instead of a CSS selector. click:true clicks the matched element (synthetic click — fires JS click handlers, does NOT trigger password-manager autofill)."),
	mcplib.WithString("selector",
		mcplib.Description("CSS selector (e.g. input[type=password], iframe[src*=<ext-id>])"),
		mcplib.Required(),
	),
	mcplib.WithString("text_prefix",
		mcplib.Description("Match a button/submit element by visible text prefix instead of selector"),
	),
	mcplib.WithBoolean("focus",
		mcplib.Description("Focus the element before reading state"),
		mcplib.DefaultBool(false),
	),
	mcplib.WithBoolean("click",
		mcplib.Description("Click the element after reading state"),
		mcplib.DefaultBool(false),
	),
)

var resyncInputTool = mcplib.NewTool("resync_input",
	mcplib.WithDescription("Force framework (React) state sync for an input after password-manager autofill: reset the _valueTracker, re-set the current value through the native prototype setter, and dispatch input/change events. MAIN world, static injection (CSP-immune). Returns the final value length."),
	mcplib.WithString("selector",
		mcplib.Description("CSS selector of the input (e.g. input[type=password])"),
		mcplib.Required(),
	),
)

var waitForTool = mcplib.NewTool("wait_for",
	mcplib.WithDescription("Wait for an element to appear on the page"),
	mcplib.WithString("selector",
		mcplib.Description("CSS selector to wait for"),
		mcplib.Required(),
	),
	mcplib.WithString("state",
		mcplib.Description("Element state: visible, hidden, attached, detached"),
		mcplib.DefaultString("visible"),
	),
	mcplib.WithNumber("timeout",
		mcplib.Description("Maximum wait time in milliseconds"),
		mcplib.DefaultNumber(30000),
	),
)

var getCookiesTool = mcplib.NewTool("get_cookies",
	mcplib.WithDescription("Get cookies for the current page"),
	mcplib.WithString("url",
		mcplib.Description("Filter cookies by URL (optional)"),
	),
	mcplib.WithString("name",
		mcplib.Description("Filter cookies by name (optional)"),
	),
)

var listTabsTool = mcplib.NewTool("list_tabs",
	mcplib.WithDescription("List all open browser tabs"),
)

var switchTabTool = mcplib.NewTool("switch_tab",
	mcplib.WithDescription("Switch to a specific browser tab. When input_lease.mode is advisory or strict, this tool checks the input lease first."),
	mcplib.WithNumber("tab_id",
		mcplib.Description("Tab ID to switch to"),
		mcplib.Required(),
	),
)

var closeTabTool = mcplib.NewTool("close_tab",
	mcplib.WithDescription("Close a specific browser tab. When input_lease.mode is advisory or strict, this tool checks the input lease first — only when the target tab is the currently visible one."),
	mcplib.WithNumber("tab_id",
		mcplib.Description("Tab ID to close (omit to close current tab)"),
	),
)

var newTabTool = mcplib.NewTool("new_tab",
	mcplib.WithDescription("Open a new browser tab. When input_lease.mode is advisory or strict, this tool checks the input lease first."),
	mcplib.WithString("url",
		mcplib.Description("URL to open in the new tab (optional)"),
	),
)

var hoverTool = mcplib.NewTool("hover",
	mcplib.WithDescription("Hover the mouse over an element"),
	mcplib.WithString("selector",
		mcplib.Description("CSS selector of the element to hover over"),
		mcplib.Required(),
	),
)

var selectOptionTool = mcplib.NewTool("select_option",
	mcplib.WithDescription("Select an option in a dropdown/select element"),
	mcplib.WithString("selector",
		mcplib.Description("CSS selector of the select element"),
		mcplib.Required(),
	),
	mcplib.WithString("value",
		mcplib.Description("Value of the option to select"),
		mcplib.Required(),
	),
)

var lockTabTool = mcplib.NewTool("lock_tab",
	mcplib.WithDescription("Lock the agent onto a specific tab. ALL subsequent operations (navigate, click, type, get_content, execute_js, screenshot, ...) are confined to this tab: navigate loads URLs inside it instead of opening new tabs, new_tab is rejected, and the user's other tabs are never touched. Workflow: call list_tabs first, ask the user which tab to use (or pick the most relevant one), then lock it. Remember to unlock_tab when done."),
	mcplib.WithNumber("tab_id",
		mcplib.Description("Tab ID to lock onto (from list_tabs). If omitted, locks the user's currently visible tab."),
	),
)

var unlockTabTool = mcplib.NewTool("unlock_tab",
	mcplib.WithDescription("Release the tab lock set by lock_tab, restoring normal behavior (navigate opens new tabs again)."),
)

// Handler implementations ----------------------------------------------------

func (s *Server) handleNavigate(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
	args := req.GetArguments()

	url, ok := args["url"].(string)
	if !ok || url == "" {
		return mcplib.NewToolResultError("url is required"), nil
	}
	waitUntil, _ := args["wait_until"].(string)
	if waitUntil == "" {
		waitUntil = s.cfg.Browser.DefaultWaitUntil
	}

	// Always create a new tab for navigation — never hijack the user's
	// currently active tab.  The new tab becomes active automatically,
	// so subsequent operations (click, type, get_content, …) target it.
	//
	// EXCEPTION: when a tab lock is active, navigate loads the URL inside
	// the locked tab instead of spawning a new one.
	params := map[string]any{
		"url":        url,
		"wait_until": waitUntil,
	}
	if timeout, ok := args["timeout"].(float64); ok && timeout > 0 {
		params["timeout"] = timeout
	}

	locked := s.lockedTab(sessionID(ctx))
	if locked != 0 {
		params["wait_until"] = waitUntil
		resp, err := s.sendCmd(ctx, "navigate", params, locked)
		if err != nil {
			if isNoExtensionError(err) {
				return mcplib.NewToolResultText("Error: Chrome Extension is not connected. Please check if the Hermes Browser extension is running."), nil
			}
			return mcplib.NewToolResultText(fmt.Sprintf("Error: %v", err)), nil
		}
		if resp.Status == "error" {
			return mcplib.NewToolResultText(fmt.Sprintf("Error [%s]: %s", resp.Code, resp.Error)), nil
		}
		data, _ := resp.Data.(map[string]any)
		urlStr, _ := data["url"].(string)
		title, _ := data["title"].(string)
		return mcplib.NewToolResultText(fmt.Sprintf("Navigated to %s (locked tab %d)\nTitle: %s", urlStr, locked, title)), nil
	}

	// Input-lease hook (P2-4, docs/PLAN-INPUT-LEASE.md §3.6): ONLY the
	// unlocked branch passes it — it always activates a new tab, so it is a
	// foreground change (§2.3). The locked branch above is a background
	// channel (loads inside this session's locked tab) and never sees the
	// hook; a rejected call returns before the new_tab command below, so
	// nothing goes on the wire.
	leaseWarn, leaseErr := s.checkFrontendLease(ctx, "navigate")
	if leaseErr != nil {
		return mcplib.NewToolResultText(leaseErr.Error()), nil
	}

	resp, err := s.sendCmd(ctx, "new_tab", params, 0)
	if err != nil {
		if isNoExtensionError(err) {
			return s.appendLeaseWarning(mcplib.NewToolResultText("Error: Chrome Extension is not connected. Please check if the Hermes Browser extension is running."), leaseWarn), nil
		}
		return s.appendLeaseWarning(mcplib.NewToolResultText(fmt.Sprintf("Error: %v", err)), leaseWarn), nil
	}

	if resp.Status == "error" {
		return s.appendLeaseWarning(mcplib.NewToolResultText(fmt.Sprintf("Error [%s]: %s", resp.Code, resp.Error)), leaseWarn), nil
	}

	data, _ := resp.Data.(map[string]any)
	urlStr, _ := data["url"].(string)
	title, _ := data["title"].(string)
	tabID, _ := data["tab_id"].(float64)
	if tabID > 0 {
		s.setLastTab(sessionID(ctx), int(tabID)) // remember for this session's subsequent ops
		return s.appendLeaseWarning(mcplib.NewToolResultText(fmt.Sprintf("Navigated to %s (new tab %d)\nTitle: %s", urlStr, int(tabID), title)), leaseWarn), nil
	}
	return s.appendLeaseWarning(mcplib.NewToolResultText(fmt.Sprintf("Navigated to %s\nTitle: %s", urlStr, title)), leaseWarn), nil
}

func (s *Server) handleScreenshot(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
	args := req.GetArguments()

	format, _ := args["format"].(string)
	if format == "" {
		format = s.cfg.Browser.ScreenshotFormat
		if format == "" {
			format = "jpeg"
		}
	}

	selector, _ := args["selector"].(string)

	tabID, err := s.getActiveTabID(ctx, args)
	if err != nil {
		return mcplib.NewToolResultText(fmt.Sprintf("Error: %v", err)), nil
	}

	params := map[string]any{
		"format": format,
	}
	if quality, ok := args["quality"].(float64); ok && quality > 0 {
		params["quality"] = int(quality)
	} else {
		params["quality"] = s.cfg.Browser.ScreenshotQuality
	}
	if selector != "" {
		params["selector"] = selector
	}

	resp, err := s.sendCmd(ctx, "screenshot", params, tabID)
	if err != nil {
		return mcplib.NewToolResultText(fmt.Sprintf("Error: %v", err)), nil
	}

	if resp.Status == "error" {
		return mcplib.NewToolResultText(fmt.Sprintf("Error [%s]: %s", resp.Code, resp.Error)), nil
	}

	data, _ := resp.Data.(map[string]any)
	imageBase64, _ := data["image"].(string)

	mimeType := "image/jpeg"
	if format == "png" {
		mimeType = "image/png"
	}
	return mcplib.NewToolResultImage("Screenshot captured", imageBase64, mimeType), nil
}

func (s *Server) handleGetContent(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
	args := req.GetArguments()

	selector, _ := args["selector"].(string)
	contentType, _ := args["type"].(string)
	if contentType == "" {
		contentType = "text"
	}

	tabID, err := s.getActiveTabID(ctx, args)
	if err != nil {
		return mcplib.NewToolResultText(fmt.Sprintf("Error: %v", err)), nil
	}

	params := map[string]any{
		"type": contentType,
	}
	if selector != "" {
		params["selector"] = selector
	}

	resp, err := s.sendCmd(ctx, "get_content", params, tabID)
	if err != nil {
		return mcplib.NewToolResultText(fmt.Sprintf("Error: %v", err)), nil
	}

	if resp.Status == "error" {
		return mcplib.NewToolResultText(fmt.Sprintf("Error [%s]: %s", resp.Code, resp.Error)), nil
	}

	data, _ := resp.Data.(string)
	if len(data) > s.cfg.Browser.MaxContentLength {
		data = data[:s.cfg.Browser.MaxContentLength] + "\n\n... [content truncated]"
	}
	return mcplib.NewToolResultText(data), nil
}

func (s *Server) handleClick(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
	args := req.GetArguments()

	selector, ok := args["selector"].(string)
	if !ok || selector == "" {
		return mcplib.NewToolResultError("selector is required"), nil
	}

	tabID, err := s.getActiveTabID(ctx, args)
	if err != nil {
		return mcplib.NewToolResultText(fmt.Sprintf("Error: %v", err)), nil
	}

	params := map[string]any{
		"selector": selector,
	}
	if timeout, ok := args["timeout"].(float64); ok && timeout > 0 {
		params["timeout"] = timeout
	}

	resp, err := s.sendCmd(ctx, "click", params, tabID)
	if err != nil {
		return mcplib.NewToolResultText(fmt.Sprintf("Error: %v", err)), nil
	}

	if resp.Status == "error" {
		return mcplib.NewToolResultText(fmt.Sprintf("Error [%s]: %s", resp.Code, resp.Error)), nil
	}

	return mcplib.NewToolResultText(fmt.Sprintf("Clicked element: %s", selector)), nil
}

func (s *Server) handleType(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
	args := req.GetArguments()

	selector, ok := args["selector"].(string)
	if !ok || selector == "" {
		return mcplib.NewToolResultError("selector is required"), nil
	}
	text, ok := args["text"].(string)
	if !ok {
		return mcplib.NewToolResultError("text is required"), nil
	}

	tabID, err := s.getActiveTabID(ctx, args)
	if err != nil {
		return mcplib.NewToolResultText(fmt.Sprintf("Error: %v", err)), nil
	}

	params := map[string]any{
		"selector": selector,
		"text":     text,
	}
	if clearFirst, ok := args["clear_first"].(bool); ok {
		params["clear_first"] = clearFirst
	}
	if pressEnter, ok := args["press_enter"].(bool); ok {
		params["press_enter"] = pressEnter
	}

	resp, err := s.sendCmd(ctx, "type", params, tabID)
	if err != nil {
		return mcplib.NewToolResultText(fmt.Sprintf("Error: %v", err)), nil
	}

	if resp.Status == "error" {
		return mcplib.NewToolResultText(fmt.Sprintf("Error [%s]: %s", resp.Code, resp.Error)), nil
	}

	return mcplib.NewToolResultText(fmt.Sprintf("Typed %d characters into %s", len(text), selector)), nil
}

func (s *Server) handleScroll(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
	args := req.GetArguments()

	direction, _ := args["direction"].(string)
	if direction == "" {
		direction = "down"
	}
	amount, _ := args["amount"].(string)
	if amount == "" {
		amount = "one_page"
	}

	tabID, err := s.getActiveTabID(ctx, args)
	if err != nil {
		return mcplib.NewToolResultText(fmt.Sprintf("Error: %v", err)), nil
	}

	params := map[string]any{
		"direction": direction,
		"amount":    amount,
	}

	resp, err := s.sendCmd(ctx, "scroll", params, tabID)
	if err != nil {
		return mcplib.NewToolResultText(fmt.Sprintf("Error: %v", err)), nil
	}

	if resp.Status == "error" {
		return mcplib.NewToolResultText(fmt.Sprintf("Error [%s]: %s", resp.Code, resp.Error)), nil
	}

	return mcplib.NewToolResultText(fmt.Sprintf("Scrolled %s by %s", direction, amount)), nil
}

func (s *Server) handleExecuteJs(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
	args := req.GetArguments()

	expression, ok := args["expression"].(string)
	if !ok || expression == "" {
		return mcplib.NewToolResultError("expression is required"), nil
	}

	returnValue := true
	if rv, ok := args["return_value"].(bool); ok {
		returnValue = rv
	}

	tabID, err := s.getActiveTabID(ctx, args)
	if err != nil {
		return mcplib.NewToolResultText(fmt.Sprintf("Error: %v", err)), nil
	}

	params := map[string]any{
		"expression":   expression,
		"return_value": returnValue,
	}

	resp, err := s.sendCmd(ctx, "execute_js", params, tabID)
	if err != nil {
		return mcplib.NewToolResultText(fmt.Sprintf("Error: %v", err)), nil
	}

	if resp.Status == "error" {
		return mcplib.NewToolResultText(fmt.Sprintf("Error [%s]: %s", resp.Code, resp.Error)), nil
	}

	return mcplib.NewToolResultText(fmt.Sprintf("Execution result: %v", resp.Data)), nil
}

func (s *Server) handleGetFieldState(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
	args := req.GetArguments()

	selector, _ := args["selector"].(string)
	textPrefix, _ := args["text_prefix"].(string)
	if selector == "" && textPrefix == "" {
		return mcplib.NewToolResultError("selector or text_prefix is required"), nil
	}

	tabID, err := s.getActiveTabID(ctx, args)
	if err != nil {
		return mcplib.NewToolResultText(fmt.Sprintf("Error: %v", err)), nil
	}

	params := map[string]any{
		"selector":    selector,
		"text_prefix": textPrefix,
	}
	if focus, ok := args["focus"].(bool); ok {
		params["focus"] = focus
	}
	if click, ok := args["click"].(bool); ok {
		params["click"] = click
	}
	if all, ok := args["all"].(bool); ok {
		params["all"] = all
	}

	resp, err := s.sendCmd(ctx, "get_field_state", params, tabID)
	if err != nil {
		return mcplib.NewToolResultText(fmt.Sprintf("Error: %v", err)), nil
	}

	if resp.Status == "error" {
		return mcplib.NewToolResultText(fmt.Sprintf("Error [%s]: %s", resp.Code, resp.Error)), nil
	}

	data, err := json.Marshal(resp.Data)
	if err != nil {
		return mcplib.NewToolResultText(fmt.Sprintf("Error: %v", err)), nil
	}
	return mcplib.NewToolResultText(string(data)), nil
}

func (s *Server) handleResyncInput(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
	args := req.GetArguments()

	selector, ok := args["selector"].(string)
	if !ok || selector == "" {
		return mcplib.NewToolResultError("selector is required"), nil
	}

	tabID, err := s.getActiveTabID(ctx, args)
	if err != nil {
		return mcplib.NewToolResultText(fmt.Sprintf("Error: %v", err)), nil
	}

	resp, err := s.sendCmd(ctx, "resync_input", map[string]any{"selector": selector}, tabID)
	if err != nil {
		return mcplib.NewToolResultText(fmt.Sprintf("Error: %v", err)), nil
	}

	if resp.Status == "error" {
		return mcplib.NewToolResultText(fmt.Sprintf("Error [%s]: %s", resp.Code, resp.Error)), nil
	}

	data, err := json.Marshal(resp.Data)
	if err != nil {
		return mcplib.NewToolResultText(fmt.Sprintf("Error: %v", err)), nil
	}
	return mcplib.NewToolResultText(string(data)), nil
}

func (s *Server) handleWaitFor(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
	args := req.GetArguments()

	selector, ok := args["selector"].(string)
	if !ok || selector == "" {
		return mcplib.NewToolResultError("selector is required"), nil
	}

	state, _ := args["state"].(string)
	if state == "" {
		state = "visible"
	}

	tabID, err := s.getActiveTabID(ctx, args)
	if err != nil {
		return mcplib.NewToolResultText(fmt.Sprintf("Error: %v", err)), nil
	}

	params := map[string]any{
		"selector": selector,
		"state":    state,
	}
	if timeout, ok := args["timeout"].(float64); ok && timeout > 0 {
		params["timeout"] = timeout
	}

	resp, err := s.sendCmd(ctx, "wait_for", params, tabID)
	if err != nil {
		return mcplib.NewToolResultText(fmt.Sprintf("Error: %v", err)), nil
	}

	if resp.Status == "error" {
		return mcplib.NewToolResultText(fmt.Sprintf("Error [%s]: %s", resp.Code, resp.Error)), nil
	}

	return mcplib.NewToolResultText(fmt.Sprintf("Element '%s' is now %s", selector, state)), nil
}

func (s *Server) handleGetCookies(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
	args := req.GetArguments()

	tabID, err := s.getActiveTabID(ctx, args)
	if err != nil {
		return mcplib.NewToolResultText(fmt.Sprintf("Error: %v", err)), nil
	}

	params := map[string]any{}
	if url, ok := args["url"].(string); ok {
		params["url"] = url
	}
	if name, ok := args["name"].(string); ok {
		params["name"] = name
	}

	resp, err := s.sendCmd(ctx, "get_cookies", params, tabID)
	if err != nil {
		return mcplib.NewToolResultText(fmt.Sprintf("Error: %v", err)), nil
	}

	if resp.Status == "error" {
		return mcplib.NewToolResultText(fmt.Sprintf("Error [%s]: %s", resp.Code, resp.Error)), nil
	}

	return mcplib.NewToolResultText(fmt.Sprintf("Cookies: %v", resp.Data)), nil
}

func (s *Server) handleListTabs(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
	resp, err := s.sendCmd(ctx, "list_tabs", nil, 0)
	if err != nil {
		return mcplib.NewToolResultText(fmt.Sprintf("Error: %v", err)), nil
	}

	if resp.Status == "error" {
		return mcplib.NewToolResultText(fmt.Sprintf("Error [%s]: %s", resp.Code, resp.Error)), nil
	}

	return mcplib.NewToolResultText(fmt.Sprintf("Tabs: %v", resp.Data)), nil
}

func (s *Server) handleSwitchTab(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
	args := req.GetArguments()

	// tab_id may arrive as float64 (JSON number) or string: list_tabs output
	// is Go-formatted text, so agents often echo IDs back as strings like
	// "1.975625249e+09" or "1975625249". Accept both.
	var tabID float64
	switch v := args["tab_id"].(type) {
	case float64:
		tabID = v
	case string:
		parsed, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		if err != nil {
			return mcplib.NewToolResultError(fmt.Sprintf("tab_id is not a valid number: %q", v)), nil
		}
		tabID = parsed
	}
	if tabID == 0 {
		return mcplib.NewToolResultError("tab_id is required"), nil
	}

	// Input-lease hook (P2-4, docs/PLAN-INPUT-LEASE.md §3.6): switching the
	// visible tab is a foreground change. The hook runs after the cheap
	// argument validation above and before the first cable command, so a
	// rejected call puts nothing on the wire.
	leaseWarn, leaseErr := s.checkFrontendLease(ctx, "switch_tab")
	if leaseErr != nil {
		return mcplib.NewToolResultText(leaseErr.Error()), nil
	}

	params := map[string]any{}
	resp, err := s.sendCmd(ctx, "switch_tab", params, int(tabID))
	if err != nil {
		return s.appendLeaseWarning(mcplib.NewToolResultText(fmt.Sprintf("Error: %v", err)), leaseWarn), nil
	}

	if resp.Status == "error" {
		return s.appendLeaseWarning(mcplib.NewToolResultText(fmt.Sprintf("Error [%s]: %s", resp.Code, resp.Error)), leaseWarn), nil
	}

	return s.appendLeaseWarning(mcplib.NewToolResultText(fmt.Sprintf("Switched to tab %d\nData: %v", int(tabID), resp.Data)), leaseWarn), nil
}

func (s *Server) handleCloseTab(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
	args := req.GetArguments()

	// tab_id is optional; if not provided, close the current tab
	tabID, err := s.getActiveTabID(ctx, args)
	if err != nil {
		return mcplib.NewToolResultText(fmt.Sprintf("Error: %v", err)), nil
	}

	// Input-lease hook (P2-4, docs/PLAN-INPUT-LEASE.md §3.6): closing the
	// VISIBLE tab is a foreground change; closing a background tab is a
	// background channel op and never passes the hook. closeTabNeedsLeaseCheck
	// decides — a tab_id of 0 is the visible tab by definition (the
	// Extension closes the active tab); any other target costs one extra
	// list_tabs round trip, made only when the mode is not off (off adds no
	// wire frame at all) and the caller does not already hold the lease (a
	// holder passes without the extra round trip, keeping its close_tab wire
	// byte-identical to off); visibility that cannot be determined counts as
	// visible.
	var leaseWarn string
	if s.closeTabNeedsLeaseCheck(ctx, tabID) {
		warn, leaseErr := s.checkFrontendLease(ctx, "close_tab")
		if leaseErr != nil {
			return mcplib.NewToolResultText(leaseErr.Error()), nil
		}
		leaseWarn = warn
	}

	resp, err := s.sendCmd(ctx, "close_tab", nil, tabID)
	if err != nil {
		return s.appendLeaseWarning(mcplib.NewToolResultText(fmt.Sprintf("Error: %v", err)), leaseWarn), nil
	}

	if resp.Status == "error" {
		return s.appendLeaseWarning(mcplib.NewToolResultText(fmt.Sprintf("Error [%s]: %s", resp.Code, resp.Error)), leaseWarn), nil
	}

	return s.appendLeaseWarning(mcplib.NewToolResultText(fmt.Sprintf("Closed tab %d", tabID)), leaseWarn), nil
}

// handleLockTab pins this session's subsequent operations to one tab.
//
// P2-3 (docs/PLAN-INPUT-LEASE.md §11.4): the extension is no longer told
// about the lock. Its own lock_tab command is legacy — the extension-side
// lock is browser-global, so syncing to it would let one session's lock
// reroute every other session's commands behind this server's back. The only
// lock-class command the server still sends is the connect-time legacy-lock
// cleanup (NewServer's hook), which clears.
func (s *Server) handleLockTab(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
	args := req.GetArguments()
	sess := sessionID(ctx)

	// Explicit tab_id from the agent
	if tabID, ok := args["tab_id"].(float64); ok && tabID > 0 {
		id := int(tabID)
		s.setLockedTab(sess, id)
		return mcplib.NewToolResultText(fmt.Sprintf("Tab locked: %d. All operations are now confined to this tab. new_tab is disabled; navigate loads URLs inside it.", id)), nil
	}

	// No tab_id: resolve the user's currently visible tab server-side, from
	// list_tabs' active entry — no longer via the extension's (legacy)
	// lock_tab command.
	id, tab, err := s.activeTabFromExtension(ctx)
	if err != nil {
		return mcplib.NewToolResultText(fmt.Sprintf("Error: %v", err)), nil
	}
	if id == 0 {
		// The text the extension's own lock_tab used to answer with when no
		// tab was visible (background.js: "No active tab found to lock"),
		// kept now that the server resolves it. A list_tabs response that
		// is an error status also lands here — there is no usable active
		// entry, and the fail-safe answer is "no lock".
		return mcplib.NewToolResultText("Error [NO_TAB]: No active tab found to lock"), nil
	}
	s.setLockedTab(sess, id)
	title, _ := tab["title"].(string)
	urlStr, _ := tab["url"].(string)
	return mcplib.NewToolResultText(fmt.Sprintf("Tab locked: %d (%s — %s). All operations are now confined to this tab. new_tab is disabled; navigate loads URLs inside it.", id, title, urlStr)), nil
}

// handleUnlockTab releases this session's tab lock.
func (s *Server) handleUnlockTab(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
	// Read-then-clear must be one critical section: a concurrent lock_tab
	// between the two writes would otherwise be silently discarded.
	//
	// P2-3: the extension is not informed — its lock state is legacy now,
	// and the only unlock_tab the server still sends is the connect-time
	// legacy-lock cleanup (NewServer's hook).
	var previous int
	s.withTabState(sessionID(ctx), func(locked, last int) (int, int) {
		previous = locked
		return 0, last
	})
	if previous != 0 {
		return mcplib.NewToolResultText(fmt.Sprintf("Tab unlocked (was %d). navigate opens new tabs again.", previous)), nil
	}
	return mcplib.NewToolResultText("No tab lock was active."), nil
}

func (s *Server) handleNewTab(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
	args := req.GetArguments()
	sess := sessionID(ctx)

	// Tab lock: refuse to spawn tabs — the whole point of the lock is to
	// stop the agent from opening one tab after another.
	if locked := s.lockedTab(sess); locked != 0 {
		return mcplib.NewToolResultText(fmt.Sprintf(
			"Error [TAB_LOCKED]: Tab lock is active (tab %d). new_tab is disabled — use navigate to load a URL inside the locked tab, or call unlock_tab first.", locked)), nil
	}

	// Input-lease hook (P2-4, docs/PLAN-INPUT-LEASE.md §3.6): a new tab
	// activates itself, so new_tab is a foreground change. The hook runs
	// only past the tab-lock rejection above (a locked session's new_tab
	// already returned there and never sees the hook) and before the first
	// cable command, so a rejected call puts nothing on the wire.
	leaseWarn, leaseErr := s.checkFrontendLease(ctx, "new_tab")
	if leaseErr != nil {
		return mcplib.NewToolResultText(leaseErr.Error()), nil
	}

	params := map[string]any{}
	if url, ok := args["url"].(string); ok {
		params["url"] = url
	}

	resp, err := s.sendCmd(ctx, "new_tab", params, 0)
	if err != nil {
		return s.appendLeaseWarning(mcplib.NewToolResultText(fmt.Sprintf("Error: %v", err)), leaseWarn), nil
	}

	if resp.Status == "error" {
		return s.appendLeaseWarning(mcplib.NewToolResultText(fmt.Sprintf("Error [%s]: %s", resp.Code, resp.Error)), leaseWarn), nil
	}

	// Track the new tab so this session's subsequent ops target it
	if data, ok := resp.Data.(map[string]any); ok {
		if tabID, ok := data["tab_id"].(float64); ok && tabID > 0 {
			s.setLastTab(sess, int(tabID))
		}
	}

	return s.appendLeaseWarning(mcplib.NewToolResultText(fmt.Sprintf("New tab: %v", resp.Data)), leaseWarn), nil
}

func (s *Server) handleHover(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
	args := req.GetArguments()

	selector, ok := args["selector"].(string)
	if !ok || selector == "" {
		return mcplib.NewToolResultError("selector is required"), nil
	}

	tabID, err := s.getActiveTabID(ctx, args)
	if err != nil {
		return mcplib.NewToolResultText(fmt.Sprintf("Error: %v", err)), nil
	}

	params := map[string]any{
		"selector": selector,
	}

	resp, err := s.sendCmd(ctx, "hover", params, tabID)
	if err != nil {
		return mcplib.NewToolResultText(fmt.Sprintf("Error: %v", err)), nil
	}

	if resp.Status == "error" {
		return mcplib.NewToolResultText(fmt.Sprintf("Error [%s]: %s", resp.Code, resp.Error)), nil
	}

	return mcplib.NewToolResultText(fmt.Sprintf("Hovered over: %s", selector)), nil
}

func (s *Server) handleSelectOption(ctx context.Context, req mcplib.CallToolRequest) (*mcplib.CallToolResult, error) {
	args := req.GetArguments()

	selector, ok := args["selector"].(string)
	if !ok || selector == "" {
		return mcplib.NewToolResultError("selector is required"), nil
	}
	value, ok := args["value"].(string)
	if !ok || value == "" {
		return mcplib.NewToolResultError("value is required"), nil
	}

	tabID, err := s.getActiveTabID(ctx, args)
	if err != nil {
		return mcplib.NewToolResultText(fmt.Sprintf("Error: %v", err)), nil
	}

	params := map[string]any{
		"selector": selector,
		"value":    value,
	}

	resp, err := s.sendCmd(ctx, "select_option", params, tabID)
	if err != nil {
		return mcplib.NewToolResultText(fmt.Sprintf("Error: %v", err)), nil
	}

	if resp.Status == "error" {
		return mcplib.NewToolResultText(fmt.Sprintf("Error [%s]: %s", resp.Code, resp.Error)), nil
	}

	return mcplib.NewToolResultText(fmt.Sprintf("Selected option in: %s", selector)), nil
}

// isNoExtensionError checks if an error is a "no extension connected" error.
func isNoExtensionError(err error) bool {
	return err != nil && err.Error() == "NO_EXTENSION_CONNECTED: Chrome Extension is not connected"
}
