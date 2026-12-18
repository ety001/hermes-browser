# Hermes Browser 架构与核心行为语义（as-built）

> 以当前代码实现为准。本文回答"系统实际是怎么工作的、为什么这样设计"，是改动 background.js / content.js / internal/* 前的必读文档。

## 1. 三层架构

```
Hermes Agent（可多机、多客户端并发）
    │ MCP StreamableHTTP (JSON-RPC 2.0), Authorization: Bearer <token>
    ▼
MCP Server (Go, internal/mcp + internal/ws + internal/auth + internal/config)
    │ :19875/mcp  ← StreamableHTTPServer（mark3labs/mcp-go），支持多客户端会话
    │ :19876      ← WebSocket（coder/websocket），单 Extension 连接
    ▼
Chrome Extension (Manifest V3)
    ├─ background.js   Service Worker：WS 客户端 + 命令分发 + Tab/Lock 状态
    │    ├─ Background 直处理：navigate, screenshot, list_tabs, switch_tab,
    │    │   new_tab, close_tab, get_cookies, execute_js, resync_input
    │    └─ 转发 Content Script：click, type, hover, scroll, select_option,
    │        get_content, wait_for, get_field_state
    └─ content.js      Content Script：按需注入（chrome.scripting.executeScript），DOM 操作
    ▼
目标网页
```

命令路由规则：`BACKGROUND_METHODS`（background.js:23-28）内的方法由 Service Worker 直接处理，其余经 `chrome.tabs.sendMessage(tabId)` 转发给 Content Script。lock 免疫方法仅 `list_tabs / lock_tab / unlock_tab`（background.js:31）。

## 2. 一次请求的完整链路

1. MCP 客户端 `tools/call` → mcp-go StreamableHTTPServer → 对应 handler goroutine（`internal/mcp/tools.go`）。
2. handler 通过 `s.getActiveTabID(args)`（internal/mcp/server.go:108-169；优先级链在一个 `withTabState` 临界区内判定）解析目标 tab：
   优先级 **`s.lockedTabID` > 显式 `tab_id` 参数 > `s.lastTabID` > 激活 tab**（末级通过 list_tabs 查询 active）。
3. `hub.SendCommand(method, params, tabID)`：生成 uuid、注册 response channel、经 WS 发出、阻塞等待（超时 = max(default_timeout,10s)+10s）。
4. 扩展 `handleMessage`（background.js:292）异步分发 → resolveLockedTab 强制 lock 校验 → 执行 → 按 uuid 回送响应。
5. Hub.HandleResponse 按 uuid 投递到等待的 channel。

**注意**：`s.lastTabID` 只由"未加锁的 navigate / new_tab"经 `setLastTab` 设置（tools.go:287、803）；加锁期间的 navigate 在锁定 tab 内加载、不更新 lastTabID（tools.go:251-268）。因此一个长期运行、只做过加锁导航的 server 进程里 lastTabID 可能一直是 0——未加锁操作会落到激活 tab，这是预期行为而非 bug。

## 3. Tab 定向与锁定语义（核心业务逻辑）

### 3.1 两处 lock 状态，浏览器级全局

| 位置 | 字段 | 谁写 | 生效范围 |
|------|------|------|---------|
| Go `internal/mcp/server.go` | `s.lockedTabID`（经 mutex 访问器读写） | lock_tab / unlock_tab handler | 本进程所有 MCP 客户端的所有工具调用（getActiveTabID 第一步） |
| JS `extension/background.js` | `lockedTabID` | lock_tab / unlock_tab 命令 + tab 关闭自动释放 | 所有经 WS 到达的命令（resolveLockedTab，background.js:304-318） |

lock_tab 会同时写两处（tools.go:728-757）。语义要点：

- **所有**内容类/导航类命令被 pin 到锁定 tab，即使显式传了别的 tab_id（lock 覆盖，不拒绝）。
- `new_tab` 在锁定期间被拒（`TAB_LOCKED`）；navigate 在锁定 tab 内加载。
- 锁定的 tab 被关闭时自动释放锁（background.js:432-439）。
- **不加锁时**：工具 schema 未暴露 `tab_id` 参数（除 tab 管理类），所有内容操作落到激活 tab 或 lastTabID（见 §2）。

### 3.2 后台（非激活）tab 能力矩阵（实测验证）

| 操作 | 后台 tab | 说明 |
|------|---------|------|
| get_content / get_field_state / wait_for / hover / scroll | ✅ | chrome.tabs.sendMessage + executeScript 不要求 tab 激活 |
| click / type（合成事件） | ✅（技术上） | DOM 级事件在后台 tab 有效；但真实键盘焦点属于前台应用，React 受控输入常不收合成输入 |
| execute_js | ✅（技术上） | 同上注入通道；页面自身 CSP/Trusted Types 仍可能拒绝（Gemini 实测拒绝） |
| screenshot | ❌ | captureVisibleTab 只能截窗口可见 tab；代码显式检查 tab.active 并抛 `TAB_NOT_VISIBLE`，**故意不自动激活** |
| navigate | ✅ | chrome.tabs.update 后台加载 |

**读后台 tab 的标准姿势**：`lock_tab(目标tab)` → 读操作 → `unlock_tab`。实测（2026-12-18，44.3）：X 前台 + lock Gemini，get_content 返回的是 Gemini DOM。

### 3.3 设计意图：绝不抢用户焦点

`ensureTabActive`（操作前把目标 tab 切到前台）在实现中被**有意移除**（background.js:416-418 注释）：chrome.scripting.executeScript 在 `host_permissions: <all_urls>` 下对非激活 tab 有效，content 操作因此不需要、也不应该切换前台。代价是 screenshot 不可用于后台 tab（接受）。

### 3.4 navigate 的行为分叉

- 未加锁：**总是新开 tab**（tools.go:237-270，"never hijack the user's currently active tab"），新 tab 自动成为激活 tab。副作用：agent 多轮导航会积累 tab，收尾应 close_tab。
- 加锁：在锁定 tab 内加载（tools.go:251-268）。

## 4. 并发模型与共享状态

### 4.1 支持并发的部分

- StreamableHTTPServer 天然接受多 MCP 客户端会话；每个 tool call 在独立 goroutine 执行。
- tab 状态（`lockedTabID`/`lastTabID`）由 `mu sync.Mutex` 保护，handler 经访问器读写（见 §4.2）。
- Hub.SendCommand 并发安全：每请求独立 uuid + capacity-1 channel，无全局串行队列（internal/ws/hub.go:45-84）。
- 扩展 handleMessage 对每条 WS 消息异步处理，按 id 回路。

### 4.2 全局可变状态（当前无会话隔离；Go 侧 tab 状态已加 mutex）

| 状态 | 位置 | 并发风险 |
|------|------|---------|
| `s.lockedTabID` / `s.lastTabID` | internal/mcp/server.go（mutex 保护的 int 字段） | 已加 mutex：全部经访问器 `lockedTab` / `setLockedTab` / `lastTab` / `setLastTab` / `withTabState` 读写，纯内存的读-判定-写原子（server.go）；并发回归测试 `internal/mcp/concurrency_test.go`（`make test-race`，PR #3 / #5，2026-12-18）。与扩展往返交错的状态读写仍不原子（`lock_tab` / `new_tab`；既有行为，PLAN-INPUT-LEASE.md P2-3 消除） |
| `lockedTabID` | extension background.js | 浏览器级单值：多客户端语义 = **后锁者赢**，且一方持锁会劫持另一方全部操作（实测：agent A 锁 Gemini 后，agent B 不带 tab_id 的 execute_js 会被 pin 到 Gemini tab） |

结论：**多客户端可以同时接入、只读操作可并行；但 lock 是互斥资源，必须短持有**。多任务共存约束见 docs/OPERATIONS.md §4；前台输入互斥的正式方案（input lease）见 docs/PLAN-INPUT-LEASE.md——租约与 tab lock 正交：租约管"谁能动前台"，lock 管"操作发往哪个 tab"。

## 5. 错误码总表

来源：`internal/ws/protocol.go`（WS 协议层）+ `extension/background.js`（本地抛出）。

| 错误码 | 来源 | 含义 | 建议动作 |
|--------|------|------|---------|
| `ELEMENT_NOT_FOUND` | protocol.go | CSS 选择器未匹配 | 先 wait_for，再重试 |
| `TIMEOUT` | protocol.go | 操作超时 | 增大 timeout |
| `NAVIGATION_ERROR` | protocol.go | 导航失败 | 检查 URL/网络/登录态 |
| `JS_EXECUTION_ERROR` | protocol.go | JS 抛错（含页面 CSP/Trusted Types 拒绝 eval） | 换静态注入工具（get_field_state / resync_input / get_content） |
| `TAB_NOT_FOUND` | protocol.go | tab_id 不存在 | 重新 list_tabs |
| `TAB_CLOSED` | protocol.go | tab 已关闭 | 换 tab |
| `NO_EXTENSION_CONNECTED` | protocol.go | 扩展未连接（含断连瞬间/重启重连窗口 5-10s） | 检查扩展弹窗连接状态，稍后重试 |
| `PERMISSION_DENIED` | protocol.go | 权限不足/受限页面（chrome:// 等无法注入） | 换普通 http(s) 页面 |
| `UNKNOWN_METHOD` | protocol.go | 未知命令 | 校验方法名 |
| `TAB_NOT_VISIBLE` | background.js:518-525 | screenshot 目标不是窗口可见 tab | switch_tab 切过去再截（代码故意不自动激活） |
| `TAB_LOCKED` | background.js:308-313 | 锁定期间调用 new_tab | 用 navigate 在锁定 tab 内加载，或先 unlock_tab |
| `NO_TAB` | background.js:508-514 / 664-669 | screenshot / execute_js 无 tab 且无法解析（拒绝猜测用户激活 tab） | lock_tab 或传 tab_id |

## 6. 关键设计决策（ADR 摘要）

| # | 决策 | 理由 | 代码锚点 |
|---|------|------|---------|
| D1 | Go MCP Server + WebSocket 连接扩展，而非 Native Messaging | NM 占用 stdin/stdout 与 MCP transport 冲突；WS 支持跨机 | internal/ws |
| D2 | MV3 Extension 操作真实浏览器，而非 Playwright 实例 | 保留用户登录态、反爬友好 | extension/ |
| D3 | execute_js 用 MAIN world + eval 注入 | 绕过页面 CSP 的传输层限制 | background.js:660-714 |
| D4 | resync_input 独立工具（静态注入，无 eval） | 修 React _valueTracker 不同步；严格 CSP 页面（AWS sign-in）eval 被拒，静态注入免疫 | background.js:242-270 |
| D5 | 移除 ensureTabActive | executeScript 对后台 tab 有效，操作不应抢用户焦点 | background.js:416-418 |
| D6 | screenshot 不自动激活 tab | 同 D5；宁可报 TAB_NOT_VISIBLE 也不 steal focus | background.js:517-525 |
| D7 | 未加锁 navigate 必开新 tab | 永不劫持用户当前页 | tools.go:237-270 |
| D8 | lock_tab 双写（Go + Extension）且全局 | 单用户自用产品，简化实现；副作用见 §4.2，per-session 隔离列入 backlog | tools.go:728-757 |

## 7. 通信协议（WS 层）

请求（Server→Extension）：`{"id":"uuid","method":"...","params":{...},"tab_id":N}`
响应（Extension→Server）：`{"id":"uuid","status":"success|error","data":{...},"code":"...","error":"..."}`

心跳：扩展每 30s 发 `{"type":"ping"}`。断线后指数退避重连（1s 起、上限 30s）；重连窗口内命令报 `NO_EXTENSION_CONNECTED`。
