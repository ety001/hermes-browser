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

命令路由规则：`BACKGROUND_METHODS`（extension/background.js）内的方法由 Service Worker 直接处理，其余经 `chrome.tabs.sendMessage(tabId)` 转发给 Content Script。lock 免疫方法仅 `list_tabs / lock_tab / unlock_tab`（同文件的 `LOCK_IMMUNE_METHODS`）。另有 4 个 `input_lease_*` 工具是 server 内状态（§4.3）：不经 WS、不经扩展，扩展断连时仍可用。

## 2. 一次请求的完整链路

1. MCP 客户端 `tools/call` → mcp-go StreamableHTTPServer → 对应 handler goroutine（`internal/mcp/tools.go`）。
2. handler 通过 `s.getActiveTabID(ctx, args)`（internal/mcp/server.go；优先级链在一个 `withTabState` 临界区内判定）解析目标 tab：
   优先级 **本会话的 tab lock > 显式 `tab_id` 参数 > 本会话的 lastTab > 激活 tab**（末级通过 list_tabs 查询 active；P2-2 起 lock 与 lastTab 均按 MCP 会话隔离，无会话身份的调用方共享 `""` 一项）。
3. `s.sendCmd(ctx, method, params, tabID)`（internal/mcp/server.go）：server 发往扩展的每条命令都走这个唯一入口，它逐字转调、不包装、不改写（P2-1）；`ctx` 在其中供会话清锁取调用方会话（P2-3 的 `releaseLockIfTabGone`，见 §3.1）。P2-4 的租约钩子**不**在 sendCmd 内，而是挂在四个前台变更 handler 的调用点（§4.4）。`hub.SendCommand(method, params, tabID)`：生成 uuid、注册 response channel、经 WS 发出、阻塞等待（超时 = `default_timeout` ≥ 10s 时为 default_timeout+10s，否则为 60s+10s）。
4. 扩展 `handleMessage`（extension/background.js）异步分发 → `resolveLockedTab` 的 lock 校验（扩展侧锁是 legacy，正常为 0 时原样放行）→ 执行 → 按 uuid 回送响应。
5. Hub.HandleResponse 按 uuid 投递到等待的 channel。

**注意**：本会话的 lastTab 只由该会话"未加锁的 navigate / new_tab"经 `setLastTab` 设置（tools.go 的 `handleNavigate` / `handleNewTab`）；加锁期间的 navigate 在锁定 tab 内加载、不更新 lastTab（`handleNavigate` 的加锁分支）。因此一个只做过加锁导航的会话里 lastTab 可能一直是 0——该会话的未加锁操作会落到激活 tab，这是预期行为而非 bug。

## 3. Tab 定向与锁定语义（核心业务逻辑）

### 3.1 tab 锁：server 侧按 MCP 会话的状态（扩展侧 lock 命令为 legacy，连接时清遗留）

tab 锁自 P2-3 起**只存在于 server 内存**，并按 MCP 会话隔离（P2-2）：

| 位置 | 字段 | 谁写 | 生效范围 |
|------|------|------|---------|
| Go `internal/mcp/server.go` | 本会话的 lock（`tabStates` map 内 `sessionID(ctx)` 条目的 `locked`，经 mutex 访问器读写） | `lock_tab` / `unlock_tab` handler + sendCmd 的"路由 tab 已不存在"清锁（`releaseLockIfTabGone`，P2-3） | 仅该会话的调用——经 `getActiveTabID` 解析目标的内容类工具与 `close_tab`（优先级链第一步）、`navigate` 的加锁分支、`new_tab` 的 `TAB_LOCKED` 拒绝；其它会话不受影响；无会话身份的调用方共享 `""` 一项（P2-2） |
| JS `extension/background.js` | `lockedTabID` | **legacy**：只有旧版本（P2-3 之前）server 同步过的残留会把它置为非 0；扩展自己的 tab 关闭自动释放（`chrome.tabs.onRemoved` 监听）与现版本 server 的连接钩子（发 `unlock_tab`）只把它清 0，现版本 server 从不设置非 0 值 | 所有经 WS 到达的命令（`resolveLockedTab`，同文件；`LOCK_IMMUNE_METHODS` 除外）——浏览器级单值；正常部署下恒为 0（server 只清不设） |

server 不再向扩展同步 lock 的原因：扩展侧锁是**浏览器级全局**，一旦它非 0，`resolveLockedTab`（extension/background.js）就会把所有不带 `tab_id`（tab_id=0）的命令改道到锁定的 tab、覆盖显式指定的 `tab_id`，并以 `TAB_LOCKED` 拒绝 `new_tab`（lock 免疫的 `list_tabs` / `lock_tab` / `unlock_tab` 除外）——一个会话的锁会劫持所有其它会话。因此扩展自己的 `lock_tab` / `unlock_tab` 命令是 **legacy**：现版本 server 不再调用扩展的 `lock_tab`，对 `unlock_tab` 也只剩一个用途——扩展每次（重）连接时，server 的连接钩子（`Hub.SetOnRegister`，internal/ws/hub.go；`NewServer` 安装）best-effort 发一次 `unlock_tab`（tabID=0，忽略结果与错误）清除旧版本同步过去的遗留锁。这是全 server 唯一仍发送的 lock 类命令，且只清不设。

语义要点：

- 锁定后**所有**内容类/导航类命令被 pin 到锁定 tab，即使显式传了别的 tab_id（lock 覆盖，不拒绝）——pin 由 server 在解析目标 tab 时完成（§2 的优先级链），不再依赖扩展。
- `new_tab` 在锁定期间被拒（`Error [TAB_LOCKED]: …`，由 server 的 `handleNewTab` 在发任何命令之前拒绝——这个 server 侧检查自 tab lock 功能引入起就有；P2-3 之后扩展不再持有锁，它成了 `TAB_LOCKED` 的唯一来源）；navigate 在锁定 tab 内加载。
- **锁定的 tab 消失时由 server 清锁**（P2-3，`sendCmd` → `releaseLockIfTabGone`，server.go）：命令正好路由到本会话锁定的 tab 且以错误应答时——`TAB_NOT_FOUND` / `NO_TAB` 是协议级"无此 tab"码，直接释放；**其它任何错误码**（`UNKNOWN` / `JS_EXECUTION_ERROR` / `TIMEOUT` / `ELEMENT_NOT_FOUND` / `TAB_CLOSED` / …，含 Chrome API 对已关闭 tab 的 reject 落进的兜底码）再向扩展发一次 `list_tabs` 核实——锁定 tab 不在返回的列表里才释放；仍在列表里、或 `list_tabs` 拿不到一份成功解析的数组（扩展断开、error status、数据不是数组）则保留锁（fail-safe，等下一条命令能证明 tab 已消失）。判定只看错误码与扩展的 tab 列表，**不读任何消息文本**（与 Chrome 的语言环境无关；扩展实际从不发出计划假设的 `TAB_CLOSED`）。清锁是 compare-and-clear（`clearLockedTabIfEqualTo`，单临界区），**不动 last、不动其它会话**；每条落在锁定 tab 上的失败命令至多多这一次往返，调用方这一次仍看到自己的错误，下一次操作才解析到活 tab。
- 不带 `tab_id` 的 `lock_tab` 由 server 用 `list_tabs` 的 active 项解析（P2-3，`activeTabFromExtension`），不再借助扩展的 `lock_tab` 命令；列表条目不带窗口 / 焦点信息，server 取列表中**第一个 `active` 项**，多窗口时不保证是焦点窗口的可见 tab（与 `getActiveTabID` 的回退同口径；旧实现由扩展按 `currentWindow` 解析，没有这个歧义）。扩展未连接 → `NO_EXTENSION_CONNECTED` 错误；无激活项或 `list_tabs` 返回 error status → `Error [NO_TAB]: No active tab found to lock`（fail-safe 不上锁）。
- **不加锁时**：工具 schema 未暴露 `tab_id` 参数（除 tab 管理类），所有内容操作落到本会话的 lastTab 或激活 tab（见 §2）。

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

`ensureTabActive`（操作前把目标 tab 切到前台）在实现中被**有意移除**（extension/background.js 里 `ensureContentScript` 上方的 NOTE 注释）：chrome.scripting.executeScript 在 `host_permissions: <all_urls>` 下对非激活 tab 有效，content 操作因此不需要、也不应该切换前台。代价是 screenshot 不可用于后台 tab（接受）。

### 3.4 navigate 的行为分叉

- 未加锁：**总是新开 tab**（tools.go `handleNavigate` 的未加锁分支，"never hijack the user's currently active tab"），新 tab 自动成为激活 tab，并被记为**本会话**的 lastTab（`setLastTab`）。副作用：agent 多轮导航会积累 tab，收尾应 close_tab。未加锁 navigate 属前台变更（新 tab 自动激活），advisory / strict 下先过输入租约钩子（§4.4）。
- 加锁：在本会话锁定的 tab 内加载，不改变可见 tab 归属、不更新 lastTab（后台通道，不经过租约钩子）。因此一个只做过加锁导航的会话 lastTab 可能一直是 0——该会话的未加锁操作会落到激活 tab，这是预期行为而非 bug。

## 4. 并发模型与共享状态

### 4.1 支持并发的部分

- StreamableHTTPServer 天然接受多 MCP 客户端会话；每个 tool call 在独立 goroutine 执行。
- tab 状态（per-session `tabStates`，每项含该会话的 locked/last）由 `mu sync.Mutex` 保护，handler 经带会话参数的访问器读写（见 §4.2）。
- Hub.SendCommand 并发安全：每请求独立 uuid + capacity-1 channel，无全局串行队列（`Hub.SendCommand`，internal/ws/hub.go）。
- 扩展 handleMessage 对每条 WS 消息异步处理，按 id 回路。

### 4.2 全局可变状态（tab 状态 P2-2 起按 MCP 会话隔离；扩展侧 lock 为 legacy，正常恒 0）

| 状态 | 位置 | 并发风险 |
|------|------|---------|
| 本会话的 tab lock / lastTab | internal/mcp/server.go（`tabStates map[string]*tabState`，key 为 `sessionID(ctx)`，`""` 为无会话身份调用方的共享项；P2-2） | 已加 mutex：全部经访问器 `lockedTab(sess)` / `setLockedTab(sess, id)` / `lastTab(sess)` / `setLastTab(sess, id)` / `withTabState(sess, fn)` 读写，纯内存的读-判定-写原子（server.go）；并发回归测试 `internal/mcp/concurrency_test.go`（`make test-race`）与按会话隔离测试 `internal/mcp/tab_state_session_test.go`；调用点的会话接线由 `internal/mcp/tab_state_callsite_test.go` 守护（非测试代码里每个访问器都必须传所在 handler 自己 ctx 的会话）。`locked` 与 `last` 均为 0 的条目即删、纯读（`lockedTab` / `lastTab` / 不写的 `withTabState` / `getActiveTabID`）不建条目；map 的大小以"曾留下非零 lock 或 last 的会话数"为上界——会话结束不会通知 server，导航过或仍持锁的会话各留一条（P2-2 审计实测约 88 B/条，约 100 B 量级），进程重启即清，只读或只用租约工具的会话不留。同一会话内跨扩展往返的"检查 → 往返 → 写入"仍不是原子的（如不带 tab_id 的 `lock_tab`：先 list_tabs 再 `setLockedTab`；若同会话的 `unlock_tab` 恰好落在这两步之间，它读到的是"未加锁"、回答 `No tab lock was active.`，随后仍被这次 `setLockedTab` 上锁）——P2-3 停止同步后扩展侧不再有第二份状态，不存在"两边不一致"，只是同会话内后写的那次生效 |
| `lockedTabID` | extension background.js（legacy） | P2-3 起 server 不再向扩展同步 lock：正常部署下扩展侧锁恒为 0，`resolveLockedTab` 的改派路径不会触发；只有旧版本 server 同步的残留会让它短暂非 0，且在扩展下一次连接时被连接钩子清掉（§3.1） |
| input lease 当前租约 | internal/lease `Manager`（自有 `mu` + 广播 channel + 可注入时钟，§4.3） | 单条当前租约，互斥由 Manager 自己的锁保证；快照与归属判定在同一临界区内完成（`StatusFor`）；返回给调用方的一律是副本。与 tab lock 互不读写对方状态（租约工具不触碰 `tabStates`） |

结论：**多客户端可以同时接入、只读操作可并行；Go 侧的 lock 与 lastTab 均按会话隔离（server 解析目标 tab 时只看调用方自己会话的状态），且不再向扩展同步——正常部署下扩展的 `resolveLockedTab` 改派不会发生**。多任务共存约束见 docs/OPERATIONS.md §4；前台输入互斥已落地为 input lease（§4.3）——租约与 tab lock 正交：租约管"谁能动前台"，lock 管"操作发往哪个 tab"。设计全案见 docs/PLAN-INPUT-LEASE.md。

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

**拒绝集合与强制模式**（`internal/mcp/lease_enforce.go`，P2-4 已落地）：拒绝集合严格等于 PLAN-INPUT-LEASE.md §2.3 枚举的前台变更四项；server 之外的 OS 级输入（xdotool、crossdesk 桌面动作）在 server 视野外，只能靠驱动凭 `lease exec` / MCP 工具自觉遵守。`input_lease.mode` 的三种取值 `off` / `advisory` / `strict`（配置层校验）下各工具的逐条语义、警告与错误文本、`[input_lease]` 日志行的语法与归因注意见 §4.4。

### 4.4 强制模式与 `[input_lease]` 日志（P2-4 已落地）

**拒绝集合**——严格等于 PLAN-INPUT-LEASE.md §2.3 的四项及其条件，恰好四个调用点（`TestFrontendLeaseCallSites` 用 go/parser 守护"非测试代码恰好 4 处"；`TestFrontendLeaseRegisteredToolsEnum` 对全部 23 个注册工具枚举验证被拒的恰好是这四个前台形态）：

| 工具 | 进钩子的条件 | 说明 |
|------|------|------|
| `switch_tab` | 参数校验之后、第一条 `switch_tab` 线缆命令之前 | 改变可见 tab |
| `new_tab` | TAB_LOCKED 拒绝**之后**（被锁拒绝本来就不执行，不经过钩子）、第一条 `new_tab` 命令之前 | 新 tab 自动激活 |
| `navigate` | **仅未加锁分支**（已加锁的 navigate 在锁定 tab 内加载，属后台通道，不算前台变更） | 未加锁必开新 tab 并激活 |
| `close_tab` | 目标为可见 tab 时（`closeTabNeedsLeaseCheck` 门控） | `tab_id: 0` **就是**可见 tab（扩展收不到 tab id 时关闭激活 tab，server 原样转发 0）——不发 list_tabs、直接进钩子；其余目标发一次 `list_tabs`，取 active 项与目标比对；**无法判定**（扩展未连接、`list_tabs` 传输出错 / 返回 error status / 数据不是数组 / 没有 active 项——含扩展挂死时等到 hub 的固定命令超时才返回，默认配置 40s）按**可见**处理；判定为后台 tab 则完全不进钩子。持有者免这次 list_tabs（线缆与 off 逐字节相同）。注意这是门控自己的那次往返：省略 `tab_id` 且本会话无 lock / last 的 `close_tab {}` 会先为解析目标发一次 `list_tabs`（`getActiveTabID` 的激活 tab 回退，先于门控，任何模式都有） |

其余 19 个注册工具（后台通道 10、只读 3、`lock_tab` / `unlock_tab`、租约 4）在任何模式下都不经过钩子，行为与 off 逐字节相同。

**逐模式语义**（调用方持有租约时，三种模式都静默放行——无警告、无日志、无额外线缆帧）：

| mode | 非持有者调用前台变更工具 | 线缆 |
|------|------|------|
| `off`（默认） | `("", nil)` 立即返回：不读租约、不写日志、不加任何线缆帧——与改动前逐字节相同 | 与改动前相同 |
| `advisory` | **照常执行**；响应**末尾**（工具文本 + 空行之后，仍是同一个 TextContent）追加：他人持有时 `Warning [LEASE_HELD]: holder=… purpose=… expires_in_s=…`；无人持有时 `Warning [LEASE_REQUIRED]: the input lease is not held by this session; strict mode would reject <tool>`（工具自身的成功或错误文本逐字节不变） | 与改动前相同 |
| `strict` | **不执行**：无人持有时 `Error [LEASE_REQUIRED]: acquire the input lease before <tool>`；他人持有时 `Error [LEASE_HELD]: holder=… purpose=… expires_in_s=…`（与租约工具的 `LEASE_HELD` 复用同一格式化函数） | 被拒调用**零工具命令**（`close_tab` 判定可见性所需的那次 `list_tabs` 除外，目标为 0 时门控不发它；省略 `tab_id` 且本会话无 lock / last 的 `close_tab {}` 另有解析目标的那次 `list_tabs`，见上表） |

`LEASE_HELD` / `LEASE_NOT_OWNER` / `LEASE_REQUIRED` 都是 server 侧文本错误码，不进 WS 协议层，扩展无需改动。advisory 无人持有也追加 `LEASE_REQUIRED` 警告：计划原文只要求 `Warning [LEASE_HELD]`，实现补了 `LEASE_REQUIRED`（D15）——它告诉 agent strict 会拒这个调用，可自我纠正。

**`[input_lease]` 日志行**——advisory / strict 下每次非持有者判定恰一行，写到 server 的 stderr（systemd 下即 journal）；`mode=off` 与持有者调用永不输出。格式（前缀后恰好七个 `key=value`，字段顺序固定、每个字段必出，一次 `Write` 写入、并发判定不交错，整行 < 4 KiB）：

```
[input_lease] mode=<m> tool=<t> session=<s> verdict=<v> holder=<h> purpose=<p> expires_in_s=<n>
```

- `mode` ∈ {advisory, strict}；`verdict` ∈ {warn（advisory 的两种情形）, reject（strict，他人持有）, reject_required（strict，无人持有）}；`session` 为 `sessionID(ctx)`（无会话身份为 `""`）；`holder` / `purpose` / `expires_in_s` 描述**当前**租约（无人持有时为 `""` / `""` / `0`——acquire 要求 holder 非空，故 holder 为空即无人持有）。
- **解析规则**：值要么是裸 token——非空、仅可打印 ASCII、不含空格、`"`、`=`、`\`（如 `aws-sso-auth`、`mcp-session-<uuid>`、`120`）——按空格切分、再按第一个 `=` 切分即可；要么是 JSON 字符串字面量（`strconv.Unquote` / `json.Unmarshal` 可解）——空值写作 `""`，含空格 / 引号 / 等号 / 反斜杠 / 换行 / 非 ASCII 的值加引号转义，超长值（>256 rune）截断并以 `…` 结尾。换行被转义，一条判定始终是一个物理行。encoding/json 原样放行的控制符 / 格式符（Unicode Cc/Cf：DEL、C1 控制符、双向覆盖 U+202E、零宽字符等；C0 控制符如 ESC、NUL、换行由 encoding/json 自己转义）在字面量里写成 `\uXXXX`（P3-5 起，与 `[session_origin]` 共用同一后处理 `escapeLogFormatChars`）——解码值不变，终端里不会被视觉重排；正常的非 ASCII（如中文、emoji）保持可读。示例：`[input_lease] mode=advisory tool=switch_tab session=mcp-session-3f2a1b4c-… verdict=warn holder=aws-sso-auth purpose="AWS SSO 续期" expires_in_s=120`。
- **归因注意**：`session=` 是 mcp-go 的会话 ID（形如 `mcp-session-<uuid>`，客户端每次 initialize 都会换），**不指名客户端**——把一条违规对到具体驱动需要另一份对应关系：同一时段驱动自己的日志，或 P2-8a 起的 `[session_origin]` 会话来源日志（见下一条，按 `session=` ↔ `id=` 连接）。纯 CLI（`lease acquire` / `lease exec`）取得的租约对**任何** MCP 会话都算非持有者（会话比对不相等、也不带 token）——同一 agent 混用 MCP 与 CLI 时，必须按 PLAN-INPUT-LEASE.md §3.2 的混合流程（MCP acquire → CLI `lease adopt`）让两侧共用同一条租约，否则 strict 下 MCP 侧的前台调用会被拒。
- **会话来源日志（P2-8a 已落地）**：`internal/mcp/session_origin.go` 的导出中间件 `LogSessionOrigin` 挂在鉴权中间件**内层**（main.go 的 `startHTTPServer`：`auth.HTTPMiddleware(mcp.LogSessionOrigin(sseServer), …)`），每个 MCP 会话在 `initialize` 时向 server 的 stderr 写一行 `[session_origin] id=<会话 ID> client=<clientInfo.name> version=<clientInfo.version> from=<客户端 IP>`：只对 POST + `initialize`（`clientInfo.name` 是 JSON 字符串）记——`tools/call`、通知、GET、DELETE、无凭证 401 都不产生（不是访问日志）；`id` 取**响应头** `Mcp-Session-Id`（新会话的 ID 只在响应里出现；在第一次 WriteHeader/Write 前快照），响应头没有时回退请求头的，两者都没有不记（记 `id=""` 与不记二选一，选了不记：`id=""` 的行无法与任何 `[input_lease]` 的 `session=` 连接，只成为噪声）；下游错误状态码照记（只要响应头里有会话 ID）、状态码不改写；下游 panic 不吞、照 net/http 的连接级恢复走，panic 路径不记。`clientInfo` 逐字段解码、请求体须是一个 JSON 值（与 mcp-go 的解析一致）：`version` 不是字符串时照记、记作 `""`——mcp-go 对这种 initialize 回 JSON-RPC 错误却照样建立会话，会话存在就得能归因；对象后带尾巴按畸形处理、不记。值的引号规则与 `[input_lease]` 相同（复用 `leaseLogValue`），另把 encoding/json 原样放行的控制符 / 格式符（Unicode Cc/Cf：换行转义之外的 ESC、DEL、双向覆盖、零宽字符等）在字面量里写成 `\uXXXX`——解码值不变，终端里不会被视觉重排；`client` / `version` 截到 64 rune（比租约行的 256 更紧——clientInfo 是客户端可控文本，防刷日志）、非 host:port 的 `from` 截 64 字节；整行一次 `Write`（独立互斥锁；写入器经包级变量解析，生产仍是 `os.Stderr`——换成内部不加锁的写入器后，去锁在 `-race` 下是数据竞争，由用例钉住），请求体读一次（上限 1 MiB）后原样放回并恢复 `ContentLength`，日志路径任何失败都不影响请求。**只记这四项**，不记凭证（Authorization）、query、请求体其余内容与任意 header。上一条"归因注意"的对应关系由此补上。

**边界**：strict 只能约束经 server 的工具（§4.4 开头的四个调用点）；OS 级输入不在 server 视野内，只能靠驱动自觉。**因此 strict ≠ 绝对安全，它是"遵守者不被遵守者打扰"的保证。** 已知限制：已加锁的 `navigate` 不算前台变更——若锁定的 tab 恰为当前可见 tab 且他人持有租约，这次导航会打断持有者（病态场景，见 PLAN §3.6 / R6）。

## 5. 错误码总表

来源：`internal/ws/protocol.go`（WS 协议层的码常量）+ `extension/background.js` / `extension/content.js`（扩展本地抛出）+ server 侧 handler（`internal/mcp/tools.go`、`server.go`）+ `internal/mcp/lease_tools.go` / `lease_enforce.go`（租约工具与强制钩子的文本错误码——server 内状态，不进 WS 协议层，扩展无需改动）。"常量仍在"的码（`TAB_CLOSED`、`PERMISSION_DENIED`）今天只有 protocol.go 里的定义，扩展与 server 都不会返回。

| 错误码 | 来源 | 含义 | 建议动作 |
|--------|------|------|---------|
| `ELEMENT_NOT_FOUND` | protocol.go | CSS 选择器未匹配 | 先 wait_for，再重试 |
| `TIMEOUT` | protocol.go | 操作超时 | 增大 timeout |
| `NAVIGATION_ERROR` | protocol.go | 导航失败 | 检查 URL/网络/登录态 |
| `JS_EXECUTION_ERROR` | protocol.go | JS 抛错（含页面 CSP/Trusted Types 拒绝 eval） | 换静态注入工具（get_field_state / resync_input / get_content） |
| `TAB_NOT_FOUND` | protocol.go 常量；background.js 只在路由到的 tab id 为 0 时抛出（`handleSwitchTab` 的 "tab_id is required"） | 协议级"无此 tab"码，server 清锁把它当作确定码（§3.1 / D13）。注意一个已不存在的非零 tab id **不会**得到它——那种情况落进 `UNKNOWN`（见下） | tab_id 为 0：先 `list_tabs` 取 id 再重试 |
| `TAB_CLOSED` | protocol.go（常量仍在，无人发出；扩展从不发出——已关闭的 tab 以 `UNKNOWN` / `JS_EXECUTION_ERROR` 出现，见 §3.1） | （仅常量）tab 已关闭 | 换 tab |
| `UNKNOWN` | background.js 的兜底码（`handleBackgroundCommand` / `forwardToContentScript` catch 里的 `err.code \|\| 'UNKNOWN'`） | 未归类的异常；最常见的是 Chrome API 对已关闭 tab 的 reject（没有 `code` 的普通 Error，英文版消息如 "No tab with id: N."）与受限页面上经 Content Script 的注入 / 通信失败（`execute_js` 自己的包装则落 `JS_EXECUTION_ERROR`）。旁边的消息是 Chrome API 文本、随语言环境变化——server 不读它，清锁靠一次 `list_tabs` 核实（§3.1 / D13） | 先 `list_tabs` 确认 tab 还在；不在则重新定向 |
| `NO_EXTENSION_CONNECTED` | protocol.go | 扩展未连接（含断连瞬间/重启重连窗口 5-10s） | 检查扩展弹窗连接状态，稍后重试 |
| `PERMISSION_DENIED` | protocol.go（常量仍在，无人发出） | （仅常量）受限页面（chrome:// 等无法注入）今天实际落进 `UNKNOWN` / `JS_EXECUTION_ERROR`，不是这个码 | 换普通 http(s) 页面 |
| `UNKNOWN_METHOD` | protocol.go 常量；content.js 的 dispatch 兜底 | 转给 Content Script 的方法名不在其分发表里 | 校验方法名 |
| `TAB_NOT_VISIBLE` | background.js `handleScreenshot`（`!tab.active` 守卫） | screenshot 目标不是窗口可见 tab | switch_tab 切过去再截（代码故意不自动激活） |
| `TAB_LOCKED` | server 侧 tools.go `handleNewTab`（发命令之前拒绝，P2-3 之后是唯一来源）；扩展 `resolveLockedTab` 的同码只在扩展仍残留 legacy 锁时出现 | 本会话锁定期间调用 new_tab | 用 navigate 在锁定 tab 内加载，或先 unlock_tab |
| `NO_TAB` | background.js `handleScreenshot` / `handleExecuteJs`（`!tabId` 守卫）+ server 侧 `handleLockTab`（不带 `tab_id` 且解析不到激活项） | screenshot / execute_js 无 tab 且无法解析（拒绝猜测用户激活 tab）；lock_tab 找不到可见 tab（fail-safe 不上锁）。扩展应答里的这个码是 server 清锁的直接清锁码之一（§3.1） | lock_tab 或传 tab_id |
| `LEASE_HELD` | lease_tools.go（`leaseToolResultError`，取 internal/lease `HeldError` 的字段）/ lease_enforce.go（`checkFrontendLease`，取 `lease.Status` 的字段）——两处共用格式化函数 `leaseHeldStatusText` | 租约被他人持有：`Error [LEASE_HELD]: holder=<h> purpose=<p> expires_in_s=<n>`（acquire 被拒——被他人占着，且 `wait_s` 的等待预算已用尽，缺省或 0 即立即返回；strict 模式下非持有者的前台变更调用也将返回它） | 看 `expires_in_s` 决定是否等待（客户端循环，单次 wait_s ≤ 30）或与持有者协调；`input_lease_status` 可查 |
| `LEASE_NOT_OWNER` | lease_tools.go（internal/lease `ErrNotOwner` 渲染） | renew / release 的调用方不是当前持有者——租约已过期、已释放、被他人接管或 server 重启过 | 重新 acquire；CLI 的 exec 会清掉来自文件的失效 token 并重取 |
| `LEASE_REQUIRED` | lease_enforce.go（`checkFrontendLease`，strict 模式） | 调用方未持有租约却调用了前台变更工具：`Error [LEASE_REQUIRED]: acquire the input lease before <tool>`（advisory 下是同一码的警告、正文不同：`Warning [LEASE_REQUIRED]: the input lease is not held by this session; strict mode would reject <tool>`，跟在工具文本之后、工具照常执行；`mode=off` 永不出现）。见 §4.4 | 先 `input_lease_acquire`（被占见 `LEASE_HELD` 行），再重试 |

## 6. 关键设计决策（ADR 摘要）

| # | 决策 | 理由 | 代码锚点 |
|---|------|------|---------|
| D1 | Go MCP Server + WebSocket 连接扩展，而非 Native Messaging | NM 占用 stdin/stdout 与 MCP transport 冲突；WS 支持跨机 | internal/ws |
| D2 | MV3 Extension 操作真实浏览器，而非 Playwright 实例 | 保留用户登录态、反爬友好 | extension/ |
| D3 | execute_js 用 MAIN world + eval 注入 | 绕过页面 CSP 的传输层限制 | background.js `handleExecuteJs` |
| D4 | resync_input 独立工具（静态注入，无 eval） | 修 React _valueTracker 不同步；严格 CSP 页面（AWS sign-in）eval 被拒，静态注入免疫 | background.js `handleResyncInput` |
| D5 | 移除 ensureTabActive | executeScript 对后台 tab 有效，操作不应抢用户焦点 | background.js `ensureContentScript` 上方的 NOTE 注释 |
| D6 | screenshot 不自动激活 tab | 同 D5；宁可报 TAB_NOT_VISIBLE 也不 steal focus | background.js `handleScreenshot` |
| D7 | 未加锁 navigate 必开新 tab | 永不劫持用户当前页 | tools.go `handleNavigate` |
| D8 | tab 锁只存 server 侧、按 MCP 会话隔离（P2-2/P2-3）；扩展侧 lock 命令为 legacy，仅连接时清遗留 | 扩展侧锁是浏览器级全局：同步会让一个会话的锁改道所有会话的无 tab_id 命令、覆盖显式 tab_id、拒绝 new_tab（resolveLockedTab）；按会话隔离后单客户端行为不变（无会话身份的调用方共享 `""` 一项） | server.go `tabStates` + tools.go `handleLockTab` / `handleUnlockTab`；连接钩子 hub.go `SetOnRegister`（§3.1） |
| D9 | 租约做在 server 内，而非独立锁文件 daemon | 唯一的 crossdesk 侧驱动（sso-443-authorize.py）本就经本服务 MCP 通信，server 内单一实现即可被它遵守；一套代码同时提供 MCP 工具与 CLI 两个面，无实现分歧 | internal/lease + internal/mcp/lease_tools.go + internal/cli |
| D10 | 租约必须带 TTL 且有下限（10s） | 持有者崩溃 / 会话被杀是常态，无 TTL 的锁是单点死锁；TTL 钳制 `[10s, max_ttl_s]`、惰性过期（无 sweeper）、server 重启即释放，系统自愈 | internal/lease/lease.go（clampTTL / expireLocked） |
| D11 | 租约系统不可用时降级继续而非拒绝 | 仅两种形态（旧二进制的 `-32602` tool not found、连接层不可达）视为"不可用"：CLI 打 WARN 照常执行命令，租约缺失不放大为驱动失效；鉴权失败等配置问题必须暴露（退出 1，不降级） | internal/cli/classify.go（`degradedWarn` / `classify`） |
| D12 | CLI 每条命令一个 MCP 会话，用后即删 | CLI 是"每命令一进程"的调用面：initialize → 工具调用 → Close；DELETE 经 `bearerTransport` 带凭证，server 侧会话即时回收，长会话不堆积（B14） | internal/cli/client.go（dialSession / Close / bearerTransport） |
| D13 | 锁定 tab 消失的清锁用 tab 列表核实，而不是匹配错误消息 | 扩展对已关闭的 tab 没有专用错误码：`TAB_CLOSED` 从不发出，真实的 chrome.tabs / chrome.scripting reject 是无 `code` 的普通 Error，落进兜底 `UNKNOWN` / `JS_EXECUTION_ERROR`，旁边的消息是 Chrome API 文本——不是协议字段、还随语言环境变化。`TAB_NOT_FOUND` / `NO_TAB`（协议级"无此 tab"码）直接清，其余错误码经一次 `list_tabs` 核实，拿不到可解析列表则保留（fail-safe） | server.go `releaseLockIfTabGone` / `tabGoneOnTheWire` / `tabListedByExtension` |
| D14 | `close_tab` 的可见性判定：`tab_id: 0` 即可见 tab；无法判定按可见 | 扩展收不到 tab id 时关闭当前窗口的激活 tab，而 agent 最自然的写法是 `close_tab {tab_id: 0}`——按"与 active 项比较"会把 0 判成后台 tab，strict 下非持有者就能绕过钩子关掉可见 tab。无法判定（扩展未连接 / list_tabs 失败 / 无 active 项）按可见：close 本来也会失败，且钩子是否生效不应依赖扩展在线 | lease_enforce.go `closeTabNeedsLeaseCheck`（§4.4） |
| D15 | advisory 下无人持有时也追加 `LEASE_REQUIRED` 警告（计划原文只要求 `LEASE_HELD`） | 只 warn `LEASE_HELD` 会让"从不开租约的驱动"只在日志里可见、对 agent 无感；`Warning [LEASE_REQUIRED]` 直接告诉它 strict 会拒这个调用，可当场自我纠正——与 strict 的 `LEASE_REQUIRED` 文本意图一致 | lease_enforce.go `checkFrontendLease`（§4.4） |
| D16 | `[input_lease]` 日志行用可机器解析的语法（裸 token 或 JSON 字符串值、固定字段顺序、单行单次 Write） | P2-8 观察期要逐条归因；holder / purpose 是客户端自由文本（CLI 的 `--purpose` 可含空格），裸渲染会被空格/换行拆坏，无法按 key=value 切分 | lease_enforce.go `leaseLogLine` / `leaseLogValue`（§4.4） |

## 7. 通信协议（WS 层）

请求（Server→Extension）：`{"id":"uuid","method":"...","params":{...},"tab_id":N}`
响应（Extension→Server）：`{"id":"uuid","status":"success|error","data":{...},"code":"...","error":"..."}`

心跳：扩展每 30s 发 `{"type":"ping"}`。断线后指数退避重连（1s 起、上限 30s）；重连窗口内命令报 `NO_EXTENSION_CONNECTED`。
