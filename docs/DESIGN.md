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

命令路由规则：`BACKGROUND_METHODS`（background.js:23-28）内的方法由 Service Worker 直接处理，其余经 `chrome.tabs.sendMessage(tabId)` 转发给 Content Script。lock 免疫方法仅 `list_tabs / lock_tab / unlock_tab`（background.js:31）。另有 4 个 `input_lease_*` 工具是 server 内状态（§4.3）：不经 WS、不经扩展，扩展断连时仍可用。

## 2. 一次请求的完整链路

1. MCP 客户端 `tools/call` → mcp-go StreamableHTTPServer → 对应 handler goroutine（`internal/mcp/tools.go`）。
2. handler 通过 `s.getActiveTabID(ctx, args)`（internal/mcp/server.go；优先级链在一个 `withTabState` 临界区内判定）解析目标 tab：
   优先级 **本会话的 tab lock > 显式 `tab_id` 参数 > 本会话的 lastTab > 激活 tab**（末级通过 list_tabs 查询 active；P2-2 起 lock 与 lastTab 均按 MCP 会话隔离，无会话身份的调用方共享 `""` 一项）。
3. `s.sendCmd(ctx, method, params, tabID)`（internal/mcp/server.go）：server 发往扩展的每条命令都走这个唯一入口，它逐字转调、不包装、不改写（P2-1）；`ctx` 目前只占位，会话清锁（P2-3）与租约钩子（P2-4）后续挂在这里。`hub.SendCommand(method, params, tabID)`：生成 uuid、注册 response channel、经 WS 发出、阻塞等待（超时 = `default_timeout` ≥ 10s 时为 default_timeout+10s，否则为 60s+10s）。
4. 扩展 `handleMessage`（background.js:292）异步分发 → resolveLockedTab 强制 lock 校验 → 执行 → 按 uuid 回送响应。
5. Hub.HandleResponse 按 uuid 投递到等待的 channel。

**注意**：本会话的 lastTab 只由该会话"未加锁的 navigate / new_tab"经 `setLastTab` 设置（tools.go:287、805）；加锁期间的 navigate 在锁定 tab 内加载、不更新 lastTab（tools.go:251-268）。因此一个只做过加锁导航的会话里 lastTab 可能一直是 0——该会话的未加锁操作会落到激活 tab，这是预期行为而非 bug。

## 3. Tab 定向与锁定语义（核心业务逻辑）

### 3.1 两处 lock 状态（Go 侧 P2-2 起按会话；扩展侧仍浏览器级全局，P2-3 起为 legacy、仅连接时清理）

| 位置 | 字段 | 谁写 | 生效范围 |
|------|------|------|---------|
| Go `internal/mcp/server.go` | 本会话的 lock（`tabStates` map 内该会话项的 `locked`，经 mutex 访问器读写） | lock_tab / unlock_tab handler + sendCmd 的"路由 tab 已不存在"清锁（P2-3） | 该会话的所有工具调用（getActiveTabID 第一步）；无会话身份的调用方共享 `""` 一项（P2-2） |
| JS `extension/background.js` | `lockedTabID` | （legacy）旧 server 同步的残留 + tab 关闭自动释放；P2-3 起 server 不再同步 lock_tab / unlock_tab，仅在扩展每次连接时经连接钩子发一次 `unlock_tab` 清除遗留锁 | 所有经 WS 到达的命令（resolveLockedTab，background.js:304-318）——浏览器级单值；新部署下正常为 0，只在旧 server 升级残留时短暂非 0 |

P2-3 起 `lock_tab` 只写 Go 侧的会话状态。扩展的 `lock_tab` / `unlock_tab` 命令为 **legacy**：server 不再调用它们（扩展侧锁是浏览器级全局，同步会让一个会话的锁改道其它会话的命令）；唯一例外是扩展每次连接时，server 的连接钩子 best-effort 发一次 `unlock_tab` 清除旧 server 同步过去的遗留锁（否则 `resolveLockedTab` 会把无 tab_id 命令改道到它并以 `TAB_LOCKED` 拒绝 `new_tab`）。语义要点：

- **所有**内容类/导航类命令被 pin 到锁定 tab，即使显式传了别的 tab_id（lock 覆盖，不拒绝）。
- `new_tab` 在锁定期间被拒（`TAB_LOCKED`，P2-3 起由 server 在 handler 内拒绝）；navigate 在锁定 tab 内加载。
- 锁定的 tab 被关闭时：扩展侧自动释放（background.js:432-439）；Go 侧会话锁由 `sendCmd` 释放（P2-3，`releaseLockIfTabGone`）：命令正好路由到本会话锁定的 tab 且以错误应答时，`TAB_NOT_FOUND` / `NO_TAB` 直接释放；其它任何错误码再向扩展发一次 `list_tabs` 核实——锁定 tab 不在列表里才释放，仍在列表里或 `list_tabs` 失败则保留。判定只看错误码与扩展的 tab 列表，不读消息文本（与 Chrome 的语言无关；扩展实际不发计划假设的 `TAB_CLOSED`）。每条落在锁定 tab 上的失败命令至多多这一次往返；调用方这一次仍看到自己的错误，下一次操作才解析到活 tab。
- 不带 `tab_id` 的 `lock_tab` 取 `list_tabs` 中第一个 `active` 项（P2-3 起由 server 解析）；列表不带窗口 / 焦点信息，多窗口时不保证是焦点窗口的可见 tab（与 `getActiveTabID` 的回退同口径）。
- **不加锁时**：工具 schema 未暴露 `tab_id` 参数（除 tab 管理类），所有内容操作落到激活 tab 或本会话的 lastTab（见 §2）。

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
- tab 状态（per-session `tabStates`，每项含该会话的 locked/last）由 `mu sync.Mutex` 保护，handler 经带会话参数的访问器读写（见 §4.2）。
- Hub.SendCommand 并发安全：每请求独立 uuid + capacity-1 channel，无全局串行队列（internal/ws/hub.go:45-84）。
- 扩展 handleMessage 对每条 WS 消息异步处理，按 id 回路。

### 4.2 全局可变状态（Go 侧 tab 状态 P2-2 起按会话隔离；扩展侧 lock 仍浏览器级全局）

| 状态 | 位置 | 并发风险 |
|------|------|---------|
| 本会话的 tab lock / lastTab | internal/mcp/server.go（`tabStates map[string]*tabState`，key 为 `sessionID(ctx)`，`""` 为无会话身份调用方的共享项；P2-2） | 已加 mutex：全部经访问器 `lockedTab(sess)` / `setLockedTab(sess, id)` / `lastTab(sess)` / `setLastTab(sess, id)` / `withTabState(sess, fn)` 读写，纯内存的读-判定-写原子（server.go）；并发回归测试 `internal/mcp/concurrency_test.go`（`make test-race`）与按会话隔离测试 `internal/mcp/tab_state_session_test.go`；调用点的会话接线由 `internal/mcp/tab_state_callsite_test.go` 守护（非测试代码里每个访问器都必须传所在 handler 自己 ctx 的会话）。`locked` 与 `last` 均为 0 的条目即删、纯读（`lockedTab` / `lastTab` / 不写的 `withTabState` / `getActiveTabID`）不建条目；map 的大小以"曾留下非零 lock 或 last 的会话数"为上界——会话结束不会通知 server，导航过或仍持锁的会话各留一条（约 100 字节，进程重启即清），只读或只用租约工具的会话不留。与扩展往返交错的状态读写仍不原子（`lock_tab` / `new_tab`；既有行为，PLAN-INPUT-LEASE.md P2-3 消除） |
| `lockedTabID` | extension background.js | 浏览器级单值：多客户端语义 = **后锁者赢**，且一方持锁会劫持另一方全部操作（实测：agent A 锁 Gemini 后，agent B 不带 tab_id 的 execute_js 会被 pin 到 Gemini tab）。Go 侧已按会话隔离后，server 只把本会话的 lock 下发扩展（P2-3 将停止同步） |
| input lease 当前租约 | internal/lease `Manager`（自有 `mu` + 广播 channel + 可注入时钟，§4.3） | 单条当前租约，互斥由 Manager 自己的锁保证；快照与归属判定在同一临界区内完成（`StatusFor`）；返回给调用方的一律是副本。与 tab lock 互不读写对方状态（租约工具不触碰 `tabStates`） |

结论：**多客户端可以同时接入、只读操作可并行；Go 侧 lock P2-2 起按会话隔离（server 解析目标 tab 时不再受其他会话的锁影响），但命令到达扩展后仍受其浏览器级单值 lock 约束——P2-3 停止同步之前，一方持锁期间另一方的命令依旧会被扩展的 resolveLockedTab 改派到锁定的 tab**。多任务共存约束见 docs/OPERATIONS.md §4；前台输入互斥已落地为 input lease（§4.3）——租约与 tab lock 正交：租约管"谁能动前台"，lock 管"操作发往哪个 tab"。设计全案见 docs/PLAN-INPUT-LEASE.md。

### 4.3 前台输入租约（input lease，P1 已落地）

"前台"= { 键盘焦点，鼠标指针，本 display 上各 Chrome 窗口的可见 tab，剪贴板 }，四者物理耦合，是单一整体资源。租约保证**同一时刻至多一条有效租约**（R1），用于多驱动共享前台时"一次连续写序列"的互斥；后台通道（合成 DOM 操作、读）与读类工具完全不受影响（不变量 I1）。工具与 CLI 接口见 docs/PRODUCT.md §2 / §5，驱动接入规范与配置见 docs/PLAN-INPUT-LEASE.md。

**状态机**（internal/lease/lease.go）：

```
FREE ──acquire（无人持有或已过期）──► HELD ──renew / 同会话重复 acquire（幂等续租：lease_id 与登记的 holder / purpose 不变）──► HELD（expires_at = now+TTL）
  ▲                                     │
  └──────────release（持有者）───────────┘
                                        到期即失效（惰性清理：每个入口先判定，无后台 sweeper）
```

- TTL 钳制到 `[10s, max_ttl_s]`（`default_ttl_s` / `max_ttl_s` 默认 120 / 600）；`wait_s` 钳制到 `[0, max_wait_s]`（默认上限 30——不变量 I7：单次调用不阻塞超过常见 MCP 客户端超时，更长的等待由驱动在客户端循环完成）。
- 过期是惰性的：没有后台 sweeper，每个入口（acquire / renew / release / status）先判定 `now >= expires_at` 再操作，所以租约在 `expires_at` 时刻即失效，无需持有者配合（R3）。
- server 重启 = 租约释放（纯内存状态，R6）；持有者通过 renew 失败（`LEASE_NOT_OWNER`）感知。
- 等待（`wait_s > 0`）不持锁：等待方停在广播 channel + 定时器（唤醒时刻 = min(等待截止, 当前租约过期时刻)）上，release / 过期 / 超时 / ctx 取消都能唤醒；多个等待方同时醒来时恰好一个拿到租约。

**两种鉴权**，单一入口 `isOwner`（R4）：

| 调用面 | 身份 | 说明 |
|--------|------|------|
| MCP 工具 | 会话绑定 | acquire 记录 MCP 会话 ID（`OwnerSession`）；同会话的 renew / release 直接放行。空会话（无 MCP 会话身份的调用方）永不匹配，必须用 token |
| CLI（每条命令一个新 MCP 会话） | token | acquire 返回 `lease_id`（crypto/rand 128bit hex，常量时间比对）；给了 `lease_id` 就**只**按 token 判定，会话身份被忽略——renew / release / status 三条路径共用同一规则。token 落在 `~/.hermes-browser/lease/<holder>.token`（0600） |

`holder` 与 `purpose` 是人可读的登记信息，不参与鉴权。

**`input_lease_status` 的归属判定**：由只读查询 `StatusFor(leaseID, callerSession)` 完成——返回的快照与 `OwnerIsCaller` 在**同一个临界区**内计算，"刚交接/刚过期仍判为本人""刚取得却判非本人"的窗口不存在；`Status(callerSession)` 等价于 `StatusFor("", callerSession)`。`StatusFor` 除每个入口都会做的惰性过期清理外不触碰租约，也永不泄露 token。

**与 lock 正交**（不变量 I4）：四个租约工具不读写任何 tab 定向状态（`tabStates`，P2-2 前为 `lockedTabID` / `lastTabID`），也不向扩展发命令；tab lock 不改变租约状态。

**拒绝集合**（前台变更类，PLAN-INPUT-LEASE.md §2.3 完全枚举）：`switch_tab`、`new_tab`、未加锁的 `navigate`、目标为可见 tab 的 `close_tab`；server 之外的 OS 级输入（xdotool、crossdesk 桌面动作）在 server 视野外，只能靠驱动凭 `lease exec` / MCP 工具自觉遵守。**当前默认 `input_lease.mode: off`——off 等价于"无租约"（前台变更类工具不被任何检查拒绝），但四个工具与 CLI 完全可用。** `mode` 的三个取值 `off` / `advisory` / `strict` 已在配置层校验；advisory（警告 + `[input_lease]` 日志）与 strict（拒绝，`LEASE_REQUIRED` / `LEASE_HELD`，不执行）的强制钩子已随 P2-4 落地（`internal/mcp/lease_enforce.go`，只在上述四个调用点生效；`mode=off` 与持有者调用行为不变）。`close_tab` 的 `tab_id: 0` 就是可见 tab（扩展收不到 tab id 时关闭激活 tab），同样进钩子；`[input_lease]` 日志行的字段与解析规则见 PLAN-INPUT-LEASE.md §11.4 P2-4 执行记录。

## 5. 错误码总表

来源：`internal/ws/protocol.go`（WS 协议层）+ `extension/background.js`（本地抛出）+ `internal/mcp/lease_tools.go`（租约工具的文本错误码——server 内状态，不进 WS 协议层，扩展无需改动）。

| 错误码 | 来源 | 含义 | 建议动作 |
|--------|------|------|---------|
| `ELEMENT_NOT_FOUND` | protocol.go | CSS 选择器未匹配 | 先 wait_for，再重试 |
| `TIMEOUT` | protocol.go | 操作超时 | 增大 timeout |
| `NAVIGATION_ERROR` | protocol.go | 导航失败 | 检查 URL/网络/登录态 |
| `JS_EXECUTION_ERROR` | protocol.go | JS 抛错（含页面 CSP/Trusted Types 拒绝 eval） | 换静态注入工具（get_field_state / resync_input / get_content） |
| `TAB_NOT_FOUND` | protocol.go | tab_id 不存在 | 重新 list_tabs |
| `TAB_CLOSED` | protocol.go（常量仍在；扩展从不发出——已关闭的 tab 以 `UNKNOWN` / `JS_EXECUTION_ERROR` 出现，见 §3.1） | tab 已关闭 | 换 tab |
| `NO_EXTENSION_CONNECTED` | protocol.go | 扩展未连接（含断连瞬间/重启重连窗口 5-10s） | 检查扩展弹窗连接状态，稍后重试 |
| `PERMISSION_DENIED` | protocol.go | 权限不足/受限页面（chrome:// 等无法注入） | 换普通 http(s) 页面 |
| `UNKNOWN_METHOD` | protocol.go | 未知命令 | 校验方法名 |
| `TAB_NOT_VISIBLE` | background.js:518-525 | screenshot 目标不是窗口可见 tab | switch_tab 切过去再截（代码故意不自动激活） |
| `TAB_LOCKED` | background.js:308-313 | 锁定期间调用 new_tab | 用 navigate 在锁定 tab 内加载，或先 unlock_tab |
| `NO_TAB` | background.js:508-514 / 664-669 | screenshot / execute_js 无 tab 且无法解析（拒绝猜测用户激活 tab） | lock_tab 或传 tab_id |
| `LEASE_HELD` | lease_tools.go（internal/lease `HeldError` 渲染） | 租约被他人持有：`Error [LEASE_HELD]: holder=<h> purpose=<p> expires_in_s=<n>`（acquire 被拒——被他人占着，且 `wait_s` 的等待预算已用尽，缺省或 0 即立即返回；strict 模式下非持有者的前台变更调用也将返回它，P2） | 看 `expires_in_s` 决定是否等待（客户端循环，单次 wait_s ≤ 30）或与持有者协调；`input_lease_status` 可查 |
| `LEASE_NOT_OWNER` | lease_tools.go（internal/lease `ErrNotOwner` 渲染） | renew / release 的调用方不是当前持有者——租约已过期、已释放、被他人接管或 server 重启过 | 重新 acquire；CLI 的 exec 会清掉来自文件的失效 token 并重取 |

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
| D8 | lock_tab 双写（Go + Extension）且全局（Go 侧 P2-2 起改为 per-session，扩展侧仍全局） | 单用户自用产品，简化实现；副作用见 §4.2，per-session 隔离已落地（Go 侧），扩展同步由 P2-3 停止 | tools.go:729-757 |
| D9 | 租约做在 server 内，而非独立锁文件 daemon | 唯一的 crossdesk 侧驱动（sso-443-authorize.py）本就经本服务 MCP 通信，server 内单一实现即可被它遵守；一套代码同时提供 MCP 工具与 CLI 两个面，无实现分歧 | internal/lease + internal/mcp/lease_tools.go + internal/cli |
| D10 | 租约必须带 TTL 且有下限（10s） | 持有者崩溃 / 会话被杀是常态，无 TTL 的锁是单点死锁；TTL 钳制 `[10s, max_ttl_s]`、惰性过期（无 sweeper）、server 重启即释放，系统自愈 | internal/lease/lease.go（clampTTL / expireLocked） |
| D11 | 租约系统不可用时降级继续而非拒绝 | 仅两种形态（旧二进制的 `-32602` tool not found、连接层不可达）视为"不可用"：CLI 打 WARN 照常执行命令，租约缺失不放大为驱动失效；鉴权失败等配置问题必须暴露（退出 1，不降级） | internal/cli/classify.go（`degradedWarn` / `classify`） |
| D12 | CLI 每条命令一个 MCP 会话，用后即删 | CLI 是"每命令一进程"的调用面：initialize → 工具调用 → Close；DELETE 经 `bearerTransport` 带凭证，server 侧会话即时回收，长会话不堆积（B14） | internal/cli/client.go（dialSession / Close / bearerTransport） |

## 7. 通信协议（WS 层）

请求（Server→Extension）：`{"id":"uuid","method":"...","params":{...},"tab_id":N}`
响应（Extension→Server）：`{"id":"uuid","status":"success|error","data":{...},"code":"...","error":"..."}`

心跳：扩展每 30s 发 `{"type":"ping"}`。断线后指数退避重连（1s 起、上限 30s）；重连窗口内命令报 `NO_EXTENSION_CONNECTED`。
