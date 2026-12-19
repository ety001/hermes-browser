# Hermes Browser

MCP bridge for Hermes Agent to control a real Chrome browser through a Chrome Extension.

## Documentation

| Doc | Content |
|-----|---------|
| [docs/PRODUCT.md](docs/PRODUCT.md) | Product scope, full tool inventory (23), lease CLI reference, security model, config reference |
| [docs/DESIGN.md](docs/DESIGN.md) | As-built architecture: tab targeting & lock semantics, background-tab behavior, concurrency model, error codes, ADRs — read before changing `extension/` or `internal/` |
| [docs/OPERATIONS.md](docs/OPERATIONS.md) | Deploy/upgrade, troubleshooting, multi-agent coexistence (AWS auto auth), known issues & backlog |
| [docs/PLAN-INPUT-LEASE.md](docs/PLAN-INPUT-LEASE.md) | Development plan: front-end input lease (TTL, holder registry, blocking wait) for multi-agent coexistence — phases P0–P3, invariants, acceptance criteria |


## Architecture

```
┌─ Hermes Agent ───────────────────────────────────────┐
│  ~/.hermes/config.yaml:                              │
│    mcp_servers.hermes-browser.url → ...:19875/mcp    │
│    headers: Authorization: Bearer <token>            │
└──────────────────────┬───────────────────────────────┘
                       │ MCP StreamableHTTP (JSON-RPC 2.0)
                       ▼
┌─ MCP Server (Go binary) ────────────────────────────┐
│  Port 19875: HTTP transport (for Hermes)            │
│  Port 19876: WebSocket transport (for Extension)    │
│  Single token authenticates both transports         │
└──────────────────────┬──────────────────────────────┘
                       │ WebSocket (ws://...:19876?token=...)
                       ▼
┌─ Chrome Extension (Manifest V3) ────────────────────┐
│  background.js: command dispatcher + tab lock       │
│    ├─ Direct: navigate, screenshot, list_tabs,      │
│    │  switch_tab, new_tab, close_tab,               │
│    │  get_cookies, execute_js, resync_input         │
│    └─ Content Script: click, type, hover, scroll,   │
│       select_option, get_content, wait_for,         │
│       get_field_state                               │
└─────────────────────────────────────────────────────┘
```

## Deployment Topologies

### Scenario A — Same machine

Hermes Agent and Chrome browser run on the same computer.
Both ports bind to `127.0.0.1`.

```
localhost
├── hermes
├── MCP Server (127.0.0.1:19875, 127.0.0.1:19876)
└── Chrome + Extension
```

### Scenario B — Cross-machine (Hermes remote, browser local)

```
Hermes machine                    Browser machine
┌──────────────┐                  ┌──────────────────────┐
│ hermes       │── HTTP :19875──→ │ MCP Server (0.0.0.0) │
│              │                  │ Chrome + Extension   │
└──────────────┘                  │ WS :19876 (127.0.0.1)│
                                  └──────────────────────┘
```

| Port | Default bind | Purpose |
|------|-------------|---------|
| `19875` | `0.0.0.0` (cross‑machine) / `127.0.0.1` (same‑machine) | MCP StreamableHTTP — Hermes connects here |
| `19876` | `127.0.0.1` always | WebSocket — Extension connects here |

---

## Quick Start

### Choose your binary source

**Option 1 — Download pre-built binary (recommended)**

Go to the [Releases page](https://github.com/ety001/hermes-browser/releases) and download the correct binary for your browser machine.

> ⚠️ **AI Agent note:** Before downloading, check the target machine's platform:
> ```bash
> # On the machine that will run the browser:
> uname -s   # → Linux / Darwin
> uname -m   # → x86_64 / aarch64 / arm64
> ```
> Then pick the matching `hermes-browser-<os>-<arch>` file.
>
> Download table:
> | `uname -s` | `uname -m` | Download |
> |---|---|---|
> | Linux | x86_64 | `hermes-browser-linux-amd64` |
> | Linux | aarch64 | `hermes-browser-linux-arm64` |
> | Darwin | x86_64 | `hermes-browser-darwin-amd64` |
> | Darwin | arm64 | `hermes-browser-darwin-arm64` |

**Option 2 — Build from source**

```bash
git clone https://github.com/ety001/hermes-browser.git
cd hermes-browser
make build
```

### File placement on browser machine

Place the files on the machine that runs Chrome:

```
~/.hermes-browser/           # config and token directory
├── config.yaml              # server configuration
└── .token                   # auto-generated token (if token:"")

~/hermes-browser/             # or any directory you choose
├── hermes-browser            # the compiled binary
└── extension/                # Chrome Extension directory
    ├── manifest.json
    ├── background.js
    ├── content.js
    ├── icons/
    └── popup/
```

### 1. Configure

Create `~/.hermes-browser/config.yaml` (or use `configs/deploy.yaml` from the repo):

```yaml
token: "your-chosen-token"

server:
  http:
    bind: "0.0.0.0:19875"        # use "127.0.0.1" if Hermes is local

websocket:
  bind: "127.0.0.1:19876"

browser:
  default_wait_until: "networkidle"
  default_timeout: 30000
  screenshot_format: "jpeg"
  screenshot_quality: 80
  max_content_length: 500000

logging:
  level: "info"

input_lease:
  default_ttl_s: 120          # default lease duration (seconds)
  max_ttl_s: 600
  max_wait_s: 30              # server-side cap on a single blocking wait
  mode: "off"                 # off | advisory | strict (foreground-tool enforcement)
```

**Token strategies:**
- **Fixed token:** set `token:` to a value you choose — same token works for both HTTP and WebSocket
- **Auto-generated:** leave `token: ""`. On first start, a 64-char hex token is generated and saved to `~/.hermes-browser/.token`

### 2. Start server (on browser machine)

```bash
# If downloaded from Release:
chmod +x hermes-browser-linux-amd64
./hermes-browser-linux-amd64 -c ~/.hermes-browser/config.yaml

# If built from source:
./hermes-browser -c configs/deploy.yaml
```

Expected output:
```
WebSocket server listening on 127.0.0.1:19876
MCP HTTP server listening on 0.0.0.0:19875
```

### 3. Run as a systemd user service (recommended)

To auto-start on boot and survive crashes, set up a user-level systemd service.

**Create the service file:**

```bash
mkdir -p ~/.config/systemd/user
cat > ~/.config/systemd/user/hermes-browser.service << 'EOF'
[Unit]
Description=Hermes Browser MCP Server
After=network-online.target

[Service]
Type=simple
ExecStart=%h/Apps/hermes-browser/hermes-browser -c %h/Apps/hermes-browser/configs/deploy.yaml
Restart=on-failure
RestartSec=5

[Install]
WantedBy=default.target
EOF
```

> Adjust the `ExecStart` path to match your binary and config locations (e.g. `%h/hermes-browser/hermes-browser`).

**Enable lingering (start services at boot without logging in):**

```bash
loginctl enable-linger $USER
```

**Enable and start:**

```bash
systemctl --user daemon-reload
systemctl --user enable --now hermes-browser.service
```

**Verify:**

```bash
systemctl --user status hermes-browser.service
ss -tlnp | grep -E '19875|19876'
```

> **Manual start (alternative):** If you don't want systemd, you can still run manually:
> ```bash
> cd ~/hermes-browser && nohup ./hermes-browser -c configs/deploy.yaml > /tmp/hermes-browser.log 2>&1 &
> ```

### 4. Load Chrome Extension (on browser machine)

1. Open `chrome://extensions/`
2. Enable **Developer mode** (top‑right toggle)
3. Click **Load unpacked**
4. Select the `extension/` directory
5. The Hermes Browser icon appears in the toolbar

> After updating extension files: always click the 🔄 reload button on `chrome://extensions/`.

### 5. Connect Extension to Server

1. Click the Hermes Browser icon in the Chrome toolbar
2. **WebSocket address:** `ws://127.0.0.1:19876`
3. **Token:** the same token from your config
4. Click **Connect**
5. Status dot turns **green**

### 6. Configure Hermes

Run this on the machine where Hermes is installed:

```bash
# Replace SERVER_IP with the browser machine's IP (or 127.0.0.1 if same machine)
# Replace TOKEN with the token from step 1
hermes mcp add hermes-browser \
  --url "http://<SERVER_IP>:19875/mcp" \
  --auth header
```

When prompted, enter:
- Header name: `Authorization`
- Header value: `Bearer <TOKEN>`

**Or**, manually add to `~/.hermes/config.yaml`:

```yaml
mcp_servers:
  hermes-browser:
    url: "http://<SERVER_IP>:19875/mcp"
    headers:
      Authorization: "Bearer <TOKEN>"
    timeout: 180
    connect_timeout: 60
```

Where:
- `<SERVER_IP>` — the IP address of the machine running the MCP Server and Chrome
- `<TOKEN>` — the token from the config file on the browser machine

### 7. Install Skill (optional)

Copy `SKILL.md` to Hermes Agent's skills directory so the agent knows when and how to use the browser tools:

```bash
mkdir -p ~/.hermes/skills/hermes-browser
cp SKILL.md ~/.hermes/skills/hermes-browser/
```

After installing, restart Hermes Agent or reload skills. The agent will then prefer `mcp_hermes_browser_*` tools over the built-in `browser_*` tools.

### 8. Verify

```bash
# Health check (no auth required)
curl http://<SERVER_IP>:19875/health
# → {"status":"ok","extension_connected":true}

# MCP initialize (get session ID)
SESSION_ID=$(curl -s -i -X POST http://<SERVER_IP>:19875/mcp \
  -H "Authorization: Bearer <TOKEN>" \
  -H "Content-Type: application/json" \
  -d '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"test","version":"1.0"}}}' \
  | grep -i "Mcp-Session-Id" | awk '{print $2}' | tr -d '\r')

# List all 23 tools
curl -s -X POST http://<SERVER_IP>:19875/mcp \
  -H "Authorization: Bearer <TOKEN>" \
  -H "Content-Type: application/json" \
  -H "Mcp-Session-Id: $SESSION_ID" \
  -d '{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}'

# Call a tool
curl -s -X POST http://<SERVER_IP>:19875/mcp \
  -H "Authorization: Bearer <TOKEN>" \
  -H "Content-Type: application/json" \
  -H "Mcp-Session-Id: $SESSION_ID" \
  -d '{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"list_tabs","arguments":{}}}'
```

---

## MCP Tools (23)

All registered as `<name>`. Hermes automatically prefixes with `mcp_hermes_browser_` (per server name).

A `lease` CLI (`hermes-browser lease status|acquire|adopt|exec|release`) drives the same input lease from the browser machine's shell (exit codes 0 / 75 / 1, plus the command's own code for `exec`; token files under `~/.hermes-browser/lease/`) — full reference in [docs/PRODUCT.md](docs/PRODUCT.md) §5.

> **Tab targeting semantics:** every operation resolves a target tab as
> the caller's MCP-session `lock_tab` state > explicit `tab_id` (only tab-management tools expose it) > the session's last opened tab > active tab.
> The tab lock and the "last tab" are **server-side, per-MCP-session** state — one session's lock never
> affects another session; session-less callers share one entry with the old global behavior.
> Content operations work on background (non-active) tabs; `screenshot` requires the tab to be the
> visible one and never auto-activates. Unlocked `navigate` always opens a NEW tab; with an active
> lock it loads inside the locked tab. Details: [docs/DESIGN.md](docs/DESIGN.md) §3-§4.

### Tab Management

| Tool | Parameters | Returns |
|------|-----------|---------|
| `list_tabs` | (none) | `[{id, url, title, active}]` |
| `switch_tab` | `tab_id` (req) | `{switched, url, title}` |
| `new_tab` | `url?` | `{tab_id, url, title}` |
| `close_tab` | `tab_id?` | `{closed}` |
| `lock_tab` | `tab_id?` (omit = server resolves the active tab via `list_tabs`; lock is per MCP session) | `{locked, tab_id, url, title}` |
| `unlock_tab` | (none) | `{locked, previous_tab_id}` |

### Navigation & Screenshot

| Tool | Parameters | Returns |
|------|-----------|---------|
| `navigate` | `url` (req), `wait_until?` (`domcontentloaded`\|`load`\|`networkidle`), `timeout?` | `{url, title}` |
| `screenshot` | `format?` (jpeg\|png), `quality?`, `selector?` | ImageContent |

### Page Interaction (Content Script)

| Tool | Parameters | Returns |
|------|-----------|---------|
| `click` | `selector` (req), `timeout?` | `{clicked, tag, text}` |
| `type` | `selector` (req), `text` (req), `clear_first?`, `press_enter?` | `{typed, length}` |
| `hover` | `selector` (req) | `{hovered, tag, text}` |
| `scroll` | `direction?` (up\|down), `amount?` (one_page\|half_page\|`<N>px`) | `{scrolled, scroll_y, scroll_height}` |
| `select_option` | `selector` (req), `value` (req) | `{selected, value}` |

> **`type` validation:** Only works on `<input>` (type: text/email/password/search/tel/url/number), `<textarea>`, and `contenteditable` elements.

### Content & Scripting

| Tool | Parameters | Returns |
|------|-----------|---------|
| `get_content` | `selector?`, `type?` (text\|markdown\|html) | string |
| `execute_js` | `expression` (req), `return_value?` | `{value, type}` |
| `wait_for` | `selector` (req), `state?` (visible\|hidden\|attached\|detached), `timeout?` | `{found, elapsed}` |

> **`execute_js`:**
> - Runs in the page's MAIN world via `chrome.scripting.executeScript` — bypasses CSP
> - Supports `await` and Promise-based code
> - For multi-statement code, use `return_value: false`

### Cookies

| Tool | Parameters | Returns |
|------|-----------|---------|
| `get_cookies` | `url?`, `name?` | `[{name, value, domain, path, secure, httpOnly}]` |

### CSP-strict pages (static injection, no eval)

| Tool | Parameters | Returns |
|------|-----------|---------|
| `get_field_state` | `selector` (req) or `text_prefix`, `focus?`, `click?` | `{found, focused, rect{x,y,w,h}, screen_off{x,y}, tag, value_len}` — rect + screen_off = OS screen coords |
| `resync_input` | `selector` (req) | `{found, value_len}` — fixes React `_valueTracker` desync after password-manager autofill |

### Foreground Input Lease (server-side, no extension round trip)

Pure server state (internal/lease + internal/mcp/lease_tools.go): these four never send a WebSocket command and keep working while the extension is disconnected. With the default `input_lease.mode: off` they coordinate drivers but enforce nothing; `advisory` appends a `Warning [LEASE_HELD]` / `Warning [LEASE_REQUIRED]` to non-holder foreground calls (which still execute) and logs one `[input_lease]` line per verdict; `strict` rejects them without executing (`Error [LEASE_REQUIRED]` when nobody holds, `Error [LEASE_HELD]` when someone else does). See [docs/DESIGN.md](docs/DESIGN.md) §4.3-§4.4.

| Tool | Parameters | Returns | Failure |
|------|-----------|---------|---------|
| `input_lease_acquire` | `holder` (req), `purpose?`, `ttl_s?` (default 120, clamped 10–max_ttl_s), `wait_s?` (default 0, capped by max_wait_s 30) | `{lease_id, holder, expires_in_s}` | `Error [LEASE_HELD]: holder=… purpose=… expires_in_s=…` |
| `input_lease_renew` | `ttl_s?`, `lease_id?` (token auth when given, session otherwise) | `{expires_in_s}` | `Error [LEASE_NOT_OWNER]: <reason>` |
| `input_lease_release` | `lease_id?` | `{released: true}` | `Error [LEASE_NOT_OWNER]: <reason>` |
| `input_lease_status` | `lease_id?` (when given, `owner_is_caller` is decided by that token alone) | `{held, holder, purpose, acquired_at, expires_in_s, owner_is_caller}` (`acquired_at` RFC3339, empty when free) | — (read-only, never blocks; only a wrong-typed argument fails, with `Error: <arg> must be …`) |

### Error Codes

| Code | Meaning | Suggested Action |
|------|---------|-----------------|
| `ELEMENT_NOT_FOUND` | CSS selector not matched | Check selector, use `wait_for` first |
| `TIMEOUT` | Operation timed out | Increase timeout, check page state |
| `NAVIGATION_ERROR` | Page navigation failed | Check URL, network, login |
| `JS_EXECUTION_ERROR` | JavaScript threw (incl. page CSP/Trusted Types rejecting eval, e.g. Gemini) | Use static-injection tools instead (`get_content`, `get_field_state`, `resync_input`) |
| `TAB_NOT_FOUND` | Protocol-level "no such tab" code; the extension raises it only when the routed tab id is 0 (e.g. `switch_tab` without a usable id) — a tab id that no longer exists surfaces as `UNKNOWN` instead | Pass a real `tab_id` (`list_tabs` to get one) |
| `TAB_CLOSED` | Tab was closed (a protocol constant the extension never emits) | Use a different tab |
| `UNKNOWN` | Extension catch-all (`err.code \|\| 'UNKNOWN'`): typically a Chrome API rejection on a closed tab or a failed injection/communication on a restricted page; the message is Chrome's own text and locale-dependent | `list_tabs` to confirm the tab still exists, then re-target |
| `NO_EXTENSION_CONNECTED` | Extension disconnected (also during its 1-30s reconnect window) | Check popup connection status, retry shortly |
| `PERMISSION_DENIED` | Restricted page (chrome:// etc. cannot be injected) — a protocol constant nobody emits today; such failures actually surface as `UNKNOWN` / `JS_EXECUTION_ERROR` | Use a regular http(s) page |
| `TAB_NOT_VISIBLE` | `screenshot` target is not the visible tab of its window (never auto-activates) | `switch_tab` first |
| `TAB_LOCKED` | `new_tab` called while a tab lock is active | `navigate` loads inside the locked tab, or `unlock_tab` first |
| `NO_TAB` | `screenshot`/`execute_js` without a resolvable tab (refuses to guess), or `lock_tab` without `tab_id` when no active tab can be resolved (fail-safe: no lock is set) | `lock_tab` or pass `tab_id` |
| `LEASE_HELD` | The input lease is held by someone else and `input_lease_acquire` did not get it — immediately when `wait_s` is 0 (the default), or after a positive `wait_s` ran out; in `strict` mode a non-holder's foreground-changing tool call also returns it (rejected, not executed) | Wait client-side (single `wait_s` ≤ 30) or coordinate with the holder; `input_lease_status` shows holder & remaining seconds |
| `LEASE_NOT_OWNER` | The caller of `input_lease_renew`/`input_lease_release` is not the current holder (expired, released, taken over, or server restarted) | Re-acquire |
| `LEASE_REQUIRED` | `strict` mode: the caller does not hold the input lease but called a foreground-changing tool (`switch_tab`, `new_tab`, unlocked `navigate`, `close_tab` of the visible tab) and the call was not executed; in `advisory` mode the same code appears as a `Warning` with different wording (`Warning [LEASE_REQUIRED]: the input lease is not held by this session; strict mode would reject <tool>`) appended after the tool result, which still executes | Acquire first (`input_lease_acquire`), then retry |

---

## Development

### Prerequisites

- Go 1.23+
- Chrome / Chromium

### Commands

```bash
make build      # compile Go binary
make test       # run all tests (config, auth, ws, mcp)
make test-race  # run all tests with the race detector enabled
make verify     # start server + health check + MCP initialize + listTools
make clean      # remove binary
```

### Project Structure

```
├── .github/workflows/ci.yml      # release workflow: build + upload assets
├── .github/workflows/test.yml    # lint (go vet) + race tests on every push / PR
├── cmd/server/main.go            # Entry point
├── internal/
│   ├── config/config.go           # YAML + env + CLI config, token auto-gen
│   ├── auth/auth.go               # Token validation, HTTP middleware
│   ├── ws/                        # WebSocket protocol, hub, client, server
│   └── mcp/                       # MCP server, 23 tool handlers
├── extension/                     # Chrome Extension (Manifest V3)
│   ├── manifest.json
│   ├── background.js              # Service Worker
│   ├── content.js                 # DOM operations
│   └── popup/                     # Connection UI
├── configs/
│   ├── config.yaml                # Dev config (auto-generated token)
│   └── deploy.yaml                # Deployment config (fixed token)
├── docs/                          # As-built product/design/operations docs
├── SKILL.md                       # Hermes Agent skill definition
├── Makefile
└── README.md
```

---

## Troubleshooting

### `extension_connected: false`

1. Extension loaded? → check `chrome://extensions/`
2. Token mismatch? → popup token must match config token
3. Reload needed? → click 🔄 on `chrome://extensions/`
4. Wrong WS address? → popup should use `ws://127.0.0.1:19876`

### `execute_js` CSP error

Reload the extension on `chrome://extensions/` — the fix uses `world: 'MAIN'` injection.
Note: `world: 'MAIN'` bypasses the extension-side injection path restrictions, but pages with their
own eval-blocking CSP / Trusted Types (e.g. gemini.google.com) still reject `execute_js`.
Use `get_content` / `get_field_state` / `resync_input` (static injection) there instead.

### WebSocket connection fails

```bash
curl http://127.0.0.1:19875/health     # server running?
ss -tlnp | grep 19876                   # WebSocket port listening?
```

### Auto-generated token

```bash
cat ~/.hermes-browser/.token
```

---

## License

MIT
