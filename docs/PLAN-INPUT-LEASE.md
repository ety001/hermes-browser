# 开发计划：前台输入租约（Input Lease）

> 状态：待评审 → 评审通过后按 §4 分阶段执行
> 日期：2026-12-18
> 关联：docs/DESIGN.md §3（tab 定向/lock）、§4（并发模型）；docs/OPERATIONS.md §4（多任务共存）、§5.2 backlog
> backlog 映射：B1（mutex）→ P0；B11（租约核心）→ P1；B2（per-session lock）+ B12（强制模式）→ P2；B4 随 B2 顺带关闭
> 本计划以当前代码（commit 3b639ce）与 44.3 实测为准；核实依据见 §0.3

## 0. 背景

### 0.1 问题

44.3 只有一套"前台"：一个键盘焦点、一个鼠标指针、每个 Chrome 窗口一个可见 tab、一块剪贴板。现在有两套自动化在上面并发运行：

| 驱动 | 通道 | 对前台的需求 |
|------|------|-------------|
| AWS SSO 续期 `sso-443-authorize.py`（tai-worker cron，token 临期触发，单次 ≤15 分钟） | crossdesk MCP 桌面级动作（激活窗口/粘贴/hotkey/坐标点击）+ hermes-browser `execute_js` 读页面 | 写序列期间**独占**前台 |
| Gemini 头脑风暴（skill `gemini-brainstorm-443`） | hermes-browser MCP 读 + ssh xdotool 真实输入 | 写序列期间**独占**前台；轮询读不需要 |

现状只有"pgrep 探测"约定（OPERATIONS.md §4），无超时、无排队、无持有者登记，靠 agent 自觉。实测已发生过：auth 切走可见 tab 后，另一方的点击落到 AWS 页面上。

### 0.2 结论（本计划要落实的）

**实现"带 TTL 的前台租约 + 阻塞等待 + 持有者登记"，不做每次调用加锁，不做 FIFO 队列。**

- 锁的粒度是"前台会话"（一次连续写序列），不是"浏览器"也不是"单次工具调用"。后台通道（合成 DOM 操作、读）完全不受影响。
- 不做 FIFO broker：注入路径异构（合成事件 / XTEST / crossdesk 坐标点击），broker 必须接管全部路径才有效；且队列会拆散"聚焦→打字→发送"的原子序列。阻塞式 acquire 在语义上就是无公平性要求的队列，对 2-3 个 agent 足够。
- 必须有 TTL：agent 崩溃/会话被杀是常态，无 TTL 的锁等于单点死锁。

### 0.3 核实依据（2026-12-18）

| 事实 | 依据 | 对计划的影响 |
|------|------|-------------|
| tool handler 可取 MCP 会话 ID | mcp-go v0.53.0 `server.ClientSessionFromContext(ctx).SessionID()`（server/session.go:113、server.go:1198） | 租约可按会话绑定，agent 不必自己保管 token；B2 可行 |
| crossdesk 无跨会话输入互斥 | `crossdesk_set_control` = 授权开关（且不能越过人工暂停）；`crossdesk_release_inputs` = 本会话卡键清理，15s 自动过期 | 不能依赖 crossdesk 原生提供；需中立方案 |
| AWS auth 驱动已使用 hermes-browser MCP | tai-worker `~/.local/bin/sso-443-authorize.py`：`hb_client_from_config()`(L227)、`hb_tool()`(L265)，主循环 L742，`finally` L1127 | 租约做在 hermes-browser server 内即可被其遵守；**不需要独立锁文件 daemon** |
| 未加锁时扩展按请求的 tab_id 执行 | background.js `resolveLockedTab`：`lockedTabID===0` 时原样返回 requestedTabId | per-session lock 可只在 server 侧实现，扩展无需改动 |
| 后台 tab 读可行、screenshot 需可见 tab | DESIGN.md §3.2 | 租约不约束读路径 |

> 修订说明：早期讨论倾向"flock 锁文件 / 微型 lease daemon"作为中立互操作点。核实后发现唯一的 crossdesk 侧驱动本来就经 hermes-browser MCP 通信，因此改为**server 内单一实现**，对外提供 MCP 工具与 CLI（可 ssh 调用）两个面——一套代码，无实现分歧。

## 1. 目标与非目标

### 目标

1. G1 同一时刻至多一个 agent 持有前台租约；持有者的写序列不被其他遵守租约的驱动打断。
2. G2 读路径（后台通道）零影响：不加延迟、不被拒绝。
3. G3 持锁者崩溃后系统在 TTL 内自愈；人和 agent 都能查到"谁在持、干什么、还剩多久"。
4. G4 未接入的旧驱动与单 agent 部署行为不变（兼容降级）。
5. G5 tab lock（定向）与 input lease（前台独占）语义正交、互不干扰；tab lock 改为 per-session（B2）。

### 非目标（明确不做）

- FIFO 队列 / 公平调度 / 自动抢占（理由见 §0.2；`priority` 字段仅登记不参与决策）。
- 多机租约（租约是单机资源，server 即边界）。
- 约束人工操作：人通过 crossdesk 直接接管时租约无法约束（见 §9 OQ1）。
- 后台 tab 截图。
- per-window 租约（一个 display 一个租约）。

## 2. 资源模型

### 2.1 "前台"的定义

租约覆盖的原子资源 = { 键盘焦点，鼠标指针，本 display 上所有 Chrome 窗口的可见 tab，剪贴板 }。四者物理耦合（换可见 tab 往往伴随焦点变化，粘贴依赖焦点与剪贴板），拆开没有意义，故为一个整体。

### 2.2 与 tab lock 的关系

| | tab lock（`lock_tab`） | input lease |
|---|---|---|
| 管什么 | 操作**发往哪个 tab**（定向） | 谁**可以动前台**（独占） |
| 作用域 | P2 后为 per-session | 全局（前台本来就只有一个） |
| 约束的操作 | 全部内容/导航类工具 | 仅"前台变更"类工具 + OS 级输入 |
| 互不影响 | 持有租约不改变定向；加锁不需要租约 | 读后台 tab 的 `lock_tab` 不需要租约 |

### 2.3 工具分类（强制模式的"拒绝集合"以此为准，完全枚举）

| 类别 | 工具 | 说明 |
|------|------|------|
| 前台变更（需租约） | `switch_tab` | 改变可见 tab |
| | `new_tab` | 新 tab 自动激活 |
| | `navigate`（**未加锁**时） | 必开新 tab 并激活（DESIGN.md §3.4） |
| | `close_tab`（目标为可见 tab 时） | 可见 tab 切换到相邻 tab |
| 只读（不需租约） | `screenshot` | 只能截当前可见 tab；拍到别人的页面是调用方自己的问题 |
| | `list_tabs` `get_cookies` `input_lease_status` | |
| 后台通道（不需租约） | `get_content` `get_field_state` `wait_for` `click` `type` `hover` `scroll` `select_option` `execute_js` `resync_input` | 合成 DOM 操作，不碰前台 |
| | `navigate`（**已加锁**时） | 在自己锁定的 tab 内加载，不改变可见 tab 归属 |
| | `close_tab`（目标为后台 tab 时） | |
| 仅定向（不需租约） | `lock_tab` `unlock_tab` | |
| 租约自身 | `input_lease_acquire` `input_lease_renew` `input_lease_release` | |
| server 之外 | 一切 OS 级输入：xdotool、crossdesk 桌面动作 | 只能靠驱动遵守（§5） |

## 3. 方案设计

### 3.1 租约状态机

```
            acquire（无人持有或已过期）              renew（持有者）
  FREE ───────────────────────────────► HELD ───────────────────► HELD（expires_at 后移）
   ▲                                        │
   │  release（持有者 / CLI --force）        │ 到达 expires_at（惰性清理：下次任一访问时判定；不启用后台 sweeper）
   └────────────────────────────────────────┘

acquire 时若被他人持有：wait_s>0 则阻塞等待（持有者 release/过期时被唤醒）；
                       超过 wait_s 仍未获得 → 返回 LEASE_HELD（含持有者信息）。
```

规则：
- R1 同一时刻至多一条有效租约。
- R2 TTL 默认 120s，可配 10–600s。持有者每次成功 renew/acquire/exec 都把 `expires_at` 推到 now+TTL。
- R3 过期即失效，无需持有者配合。
- R4 只有持有者能 renew / release（鉴权见 §3.2）。
- R5 `input_lease_status` 任何会话都能调用，返回是否本人持有。
- R6 server 进程重启 = 租约释放（状态在内存）。持有者通过 renew 失败感知。

### 3.2 身份与鉴权（两种，按调用面）

| 调用面 | 身份 | 适用 |
|--------|------|------|
| MCP 工具（agent 长连接会话） | **会话绑定**：租约记录 `owner_session = SessionID()`；renew/release 校验调用方会话 | LLM agent 不必保管 token，默认方式 |
| CLI（每次调用都是新 MCP 会话） | **token**：acquire 返回 `lease_id`，CLI 存于 `~/.hermes-browser/lease/<holder>.token`（0600），后续调用携带 `lease_id` 参数 | ssh + xdotool 的 shell 侧驱动 |

`input_lease_renew` 与 `input_lease_release` 接受可选 `lease_id` 参数：给了就按 token 校验，没给按会话校验。两条路径走同一个校验函数。

`holder`（人可读名，如 `aws-sso-auth`、`gemini-brainstorm`）与 `purpose` 是登记信息，不参与鉴权。

### 3.3 接口

**MCP 工具（4 个）**

| 工具 | 参数 | 成功返回 | 被占时返回 |
|------|------|---------|-----------|
| `input_lease_acquire` | `holder`（必填）、`purpose`、`ttl_s`（默认取配置）、`wait_s`（默认 0，上限 600） | `{lease_id, holder, expires_in_s}` | `Error [LEASE_HELD]: holder=… purpose=… expires_in_s=…` |
| `input_lease_renew` | `ttl_s`、`lease_id?` | `{expires_in_s}` | `Error [LEASE_NOT_OWNER]` 或 `LEASE_HELD`（已被他人取得） |
| `input_lease_release` | `lease_id?` | `{released: true}` | `Error [LEASE_NOT_OWNER]` |
| `input_lease_status` | — | `{held, holder, purpose, acquired_at, expires_in_s, owner_is_caller}` | — |

错误文本沿用现有 `Error [CODE]: …` 风格（与 `TAB_LOCKED` 一致）。`LEASE_HELD` / `LEASE_NOT_OWNER` 是 server 侧文本错误码，不进 WS 协议层，扩展无需改动、无需重载。

**CLI 子命令（`hermes-browser lease …`，在浏览器机器上运行，可经 ssh 调用）**

| 子命令 | 行为 | 退出码 |
|--------|------|--------|
| `status [--json]` | 查询并打印 | 0 |
| `acquire --holder NAME [--purpose T] [--ttl S] [--wait S]` | 取得租约并保存 token | 0 成功；75 被占 |
| `exec --holder NAME [--purpose T] [--ttl S] [--wait S] -- CMD…` | **续租或取得成功后**执行 CMD；不释放（释放显式调用） | CMD 的退出码；75 被占（不执行） |
| `release [--holder NAME] [--force]` | 释放自己的租约；`--force` 释放任意租约（人工排障用） | 0 |

CLI 通过本机 MCP HTTP 端点调用上述工具，token 取自 server 配置（`hermes-browser lease` 与 server 同机，信任边界不变）。

`exec` 的定位：给 ssh + xdotool 这类"每条命令一个进程"的驱动用。一次写序列 = 若干次 `exec`（各自自动续租）+ 末尾一次 `release`。

### 3.4 配置

```yaml
input_lease:
  default_ttl_s: 120      # 默认租期
  max_ttl_s: 600
  max_wait_s: 600
  mode: off               # off | advisory | strict，见 §3.6
```

### 3.5 等待与优先级策略

不做自动抢占。各驱动自行决定 `wait_s`，遵守统一纪律：**交互式任务只在整个写序列期间持有租约，等待回复/轮询期间必须释放。**

| 驱动 | `holder` | 策略 |
|------|---------|------|
| AWS SSO 续期 | `aws-sso-auth` | 开始前 `acquire(wait_s=180)`；超时仍被占 → Telegram 通知 + exit 1（沿用其 fail-closed 设计，30 分钟后 cron 重试） |
| Gemini 头脑风暴 | `gemini-brainstorm` | 每个写序列 `exec --wait 0`；75 → 轮询 status；持有者是 `aws-sso-auth` 时告知用户预计 ≤15 分钟 |

> 待核实 #1：AWS 续期错过一次尝试后 30 分钟才重试，`sso-watch.sh` 的续期提前量必须 ≥45 分钟才能容忍一次错过。P1.5 接入时核对提前量，不足则调大。

### 3.6 强制模式

| 模式 | 行为 | 用途 |
|------|------|------|
| `off`（默认） | 不检查任何工具 | 单 agent 部署与过渡期，行为与现状一致 |
| `advisory` | 前台变更类工具被非持有者调用时**照常执行**，响应末尾追加一行警告 `Warning [LEASE_HELD]: …` | 上线初期观察违规情况 |
| `strict` | 前台变更类工具被非持有者调用时**拒绝**：`Error [LEASE_HELD]: …` | 所有驱动接入后开启（44.3 目标状态） |

strict 只能约束经 server 的工具；OS 级输入（xdotool、crossdesk）不在 server 视野内，只能靠驱动通过 `lease exec` / MCP 工具自觉遵守。**因此 strict ≠ 绝对安全，它是"遵守者不被遵守者打扰"的保证。**

### 3.7 兼容与降级

租约系统不可用 = 无租约，行为回到现状。两个调用面的降级规则必须一致：

| 调用面 | 不可用表现 | 降级动作 |
|--------|-----------|---------|
| MCP 工具 | server 返回 unknown tool（旧二进制）或 `NO_EXTENSION_CONNECTED` 之外的连接错误 | 驱动记 WARN 日志，**继续执行** |
| CLI | 调用工具失败且错误为 unknown tool | 打印 WARN，**照常执行 CMD**（退出码取 CMD） |

`input_lease` 的 MCP 调用不经过扩展（纯 server 内状态），不受扩展断连影响。

### 3.8 失败模式与恢复

| 情形 | 结果 | 恢复 |
|------|------|------|
| 持有者崩溃未释放 | 其他驱动最多等 TTL（默认 120s） | 过期自动释放；或人工 `lease release --force` |
| agent 忘记 release | 同上，TTL 兜底 | status 可见持有者与剩余时间；advisory/strict 日志可统计 |
| server 重启 | 租约丢失 | 持有者下次 renew/exec 得到 `LEASE_NOT_OWNER`；sso 脚本按 fail-closed 中止本次尝试 |
| 两个驱动都走降级路径 | 并发写，回到现状 | 只在 server 未升级时发生；部署顺序见 §4 P1 |
| 租约被占且都不让 | 交互方无限等 | `max_wait_s` 上限 + 75 退出码把决定权交还 agent |

## 4. 阶段计划

顺序固定：**P0 → P1 → P1.5 → P2 →（P3 可选）**。P1 与 P0 之间无代码耦合，但 P0 必须先合并——租约的强制检查会读 `lockedTabID` 来给 `navigate` 分类，那块字段现在有数据竞争。

### P0 基线加固（B1）

> 任务：P0-1 ～ P0-7（见 §11）

- 目标：消除 mcp 包共享字段的数据竞争；补会话身份助手。无行为变化。
- 改动：`internal/mcp/server.go` 加 `mu sync.Mutex`，`lockedTabID`/`lastTabID` 改为经 getter/setter 访问；`tools.go` 所有直接读写改走访问器；新增 `sessionID(ctx) string`（`server.ClientSessionFromContext`，取不到返回空串）。
- 验收：`go test -race ./...` 通过；新增并发用例（N 个 goroutine 同时 `lock_tab`/`unlock_tab`/`navigate`）在 `-race` 下无报告。
- 回滚：revert 提交即可。

### P1 租约核心（B11）

> 任务：P1-1 ～ P1-11（见 §11）

- 前置：P0 已合并。
- 目标：提供 §3.3 的 4 个 MCP 工具与 CLI；`mode=off`，不强制。
- 改动：
  - 新增 `internal/lease/`：`Manager`（`mu` + 条件变量 + 当前租约 + 可注入的时钟）、`Acquire/Renew/Release/Status`、过期 sweeper；状态机单测。
  - `internal/mcp/tools.go`：注册 4 个工具与 handler。
  - `internal/config`：`input_lease` 段 + 默认值 + 环境变量 `HB_INPUT_LEASE_*`。
  - 新增 `internal/cli/lease.go` + `cmd/server/main.go` 子命令解析（注意保留现有 `-c` 参数）：HTTP MCP 客户端、token 文件读写、退出码 75。
- 验收：
  - 单测覆盖：acquire/TTL 过期/非持有者 renew 与 release 被拒/`wait_s` 内被 release 唤醒/`wait_s` 超时返回持有者信息。
  - CLI 集成测试：两个终端 A `acquire` → B `exec --wait 0` 退出 75 且不执行 CMD → A `release` → B `exec` 成功。
  - 兼容用例：CLI 指向无租约工具的旧 server → WARN + 照常执行。
  - 部署到 44.3：`/health` 正常；`tools/list` 为 23 个；现有 Gemini 流程回归不受影响。
- 回滚：回退二进制。租约状态在内存，无残留。

### P1.5 驱动接入

> 任务：P1.5-1 ～ P1.5-6（见 §11）

- 前置：P1 已部署到 44.3。
- 目标：两个现有驱动遵守租约（§5）。
- 改动：tai-worker `sso-443-authorize.py`；skill `gemini-brainstorm-443`；docs（§8）。
- 验收：
  - 模拟占用：CLI `acquire --holder test-blocker` 后运行 auth 驱动的租约段（dry 路径），日志显示等待并在 180s 后通知退出；释放后正常取得。
  - Gemini 流程：占用期间读操作全部正常，写操作得到 75 并轮询；释放后写成功。
  - 下一次真实续期窗口后查 `~/.hermes/logs/sso-443-authorize-*.log` 确认 acquire/renew/release 三条记录齐全。
  - 核对并记录 §3.5 待核实 #1 的续期提前量。

### P2 会话隔离与强制（B2 + B12，顺带关闭 B4）

> 任务：P2-1 ～ P2-8（见 §11）
- 前置：P1.5 完成（两个驱动已遵守租约）。强制钩子在本阶段才实现，所以 **44.3 在本阶段部署时才切 `advisory`**；观察 ≥1 周、`LEASE_HELD` 警告无未解释来源后，仅改配置切 `strict`（P2-8）。
- 目标：tab lock 改 per-session；交付 advisory / strict 两种强制模式。
- 改动：
  - `lockedTabID`/`lastTabID` 改为 `map[sessionID]int`；`getActiveTabID` 按会话解析。
  - server **不再**向扩展下发 `lock_tab`/`unlock_tab`（扩展侧命令保留以兼容手工/旧客户端，文档标为 legacy）；每条命令显式携带会话解析出的 tab_id。
  - server 接管两件原本由扩展做的事：锁定期间拒绝 `new_tab`（已有）；锁定的 tab 被关闭时清除该会话的锁（监听 `TAB_CLOSED` 错误）。
  - 强制钩子 `checkFrontendLease(ctx, mutating)`，拒绝集合严格等于 §2.3"前台变更"四项；`close_tab` 与 `navigate` 按条件判定。
  - 无 MCP 会话身份的调用（空 sessionID）：lock 退回全局单值行为（保持旧客户端兼容），记 WARN。
- 验收：
  - 两个 MCP 客户端各自 lock 不同 tab，并发 `get_content` 各自命中自己的 tab。
  - 会话 A `navigate`（未加锁）不再影响会话 B 的 `lastTabID`（B4 关闭）。
  - advisory：非持有者 `switch_tab` 执行成功且响应带 `Warning [LEASE_HELD]`。
  - strict：同一调用返回 `Error [LEASE_HELD]`；持有者不受影响；后台通道工具与 `lock_tab` 永不被拒（不变量 I1）。
  - 扩展不重载（本阶段不改 `extension/`）。
- 回滚：`mode` 改回 `off` 立即关闭强制；per-session lock 需回退二进制（无持久化状态）。

### P3 可观测与收尾（可选）

> 任务：P3-1 ～ P3-4（见 §11）

- `input_lease_status --json` 接入监控；占用超时时 Telegram 通知（复用 sso-control 的 `notify`）。
- 评估 OQ1（人工接管时的租约失效）。
- 视需要再做 §1 非目标里的条目（目前均无需求）。

## 5. 驱动接入规范

对所有会动前台的驱动通用，按调用面二选一。

### 5.1 MCP 会话型驱动（以 `sso-443-authorize.py` 为例）

1. 在**第一个前台变更动作之前**取得租约（该脚本：`close_stale_aws_tabs()` / `open_auth_tab()` 之前）：
   `hb_tool('input_lease_acquire', {holder:'aws-sso-auth', purpose:'<profile> renew', ttl_s:120, wait_s:180})`
2. 工具不存在 → 记 WARN 继续（§3.7）。`LEASE_HELD` 超时 → 通知 + exit 1。
3. 主循环每轮 renew 一次（该脚本：L742 循环顶部）。renew 得到 `LEASE_NOT_OWNER` → 视为丢失租约，`acquire(wait_s=30)` 重取，失败则中止本次并通知（fail-closed）。
4. `finally` 中 best-effort release（该脚本：L1127）。
5. 整个持有期不超过自身 deadline；不得在持有期内做任何需要人工介入的等待。

> 待核实 #2：该脚本的 hb 客户端是否整个生命周期只 initialize 一次（会话绑定生效的前提）。若每次调用新建会话，则改用 `lease_id` 参数（token 模式）。P1.5 动手时先确认。

### 5.2 Shell 型驱动（以 skill `gemini-brainstorm-443` 为例）

1. 写序列内每条 OS 级命令包一层：
   `ssh crossdesk 'hermes-browser lease exec --holder gemini-brainstorm --purpose "BS-NNN" -- env DISPLAY=:10 XAUTHORITY=… xdotool …'`
2. 序列结束（点完发送）立即 `lease release --holder gemini-brainstorm`；轮询回复期间不持有。
3. 需要截图时的 `switch_tab` 属前台变更：P2 strict 前先用 MCP 工具取租约（会话绑定），或改用 DOM 读替代截图。
4. `exec` 退出 75：不重试写入；轮询 `status`；`holder=aws-sso-auth` 时告知用户预计 ≤15 分钟，其余持有者超过 TTL 仍未释放时报告用户。

### 5.3 新驱动清单

任何新增的 44.3 自动化，若产生 OS 级输入或前台变更类工具调用，必须在本节登记其 `holder` 名与持有窗口。

## 6. 测试计划

| 层 | 内容 | 阶段 |
|----|------|------|
| 单元 | 状态机全路径；时钟可注入以测 TTL；`-race` | P1 |
| 单元 | 会话并发 lock / lease / navigate 混跑 `-race` | P0、P2 |
| 集成 | CLI 双终端竞争；降级路径；退出码 | P1 |
| 集成 | 两 MCP 客户端隔离；advisory / strict 行为 | P2 |
| 端到端（44.3） | §4 P1.5 的三条验收 | P1.5 |
| 回归 | 现有单 agent 流程在 `mode=off` 下零差异（`make test` + 手工冒烟） | 每阶段 |

## 7. 一致性检查

不变量（每个阶段合并前逐条核对）：

- **I1** 读路径永不因租约被阻塞或拒绝（后台通道工具、`lock_tab`、读类工具不在拒绝集合内）。
- **I2** 任一时刻至多一条有效租约；到期即失效；非持有者不能续租或释放。
- **I3** 租约不可用 = 无租约：MCP 面与 CLI 面降级行为一致（都是继续执行）。
- **I4** 租约不改变任何操作的 tab 定向；tab lock 不改变租约状态。
- **I5** server 重启 = 租约释放；持有者可通过 renew/status 感知。
- **I6** 强制默认关闭；拒绝集合完全等于 §2.3 枚举。

| 阶段 | I1 | I2 | I3 | I4 | I5 | I6 |
|------|----|----|----|----|----|----|
| P0 | 现状 | 不适用 | 现状 | 现状 | 不适用 | 无强制（满足） |
| P1 | 满足（无强制） | 满足 | 满足（工具与 CLI 同时交付） | 满足（租约与定向无交集） | 满足 | 满足（`mode=off` 默认） |
| P1.5 | 满足 | 满足 | 满足（两个驱动实现同一降级规则） | 满足 | 满足（sso 脚本对 renew 失败 fail-closed） | 满足 |
| P2 | 满足（拒绝集合不含读类） | 满足 | 满足 | 满足（lock 与 lease 分别按会话/全局管理，互不读写对方状态） | 满足 | 满足（advisory 先于 strict） |

跨文档一致性：P2 合并前，DESIGN.md §3.1"lock 浏览器级全局"与 §4.2 仍是准确描述；P2 合并时同步改写（§8）。

## 8. 文档同步清单

| 文档 | P0 | P1 | P1.5 | P2 |
|------|----|----|------|----|
| docs/PRODUCT.md 工具清单 19→23、配置参考加 `input_lease` | | ✓ | | |
| docs/PRODUCT.md：`mode` 语义（off / advisory / strict） | | | | ✓ |
| docs/DESIGN.md：新增"前台租约"小节与 ADR（单一实现而非锁文件 daemon、TTL 必要性、拒绝集合定义） | | ✓ | | |
| docs/DESIGN.md §4.2：标记已加 mutex（B1 落地） | ✓ | | | |
| docs/DESIGN.md §3.1/§4.2：lock 改 per-session、扩展 lock 标 legacy、`lastTabID` 按会话 | | | | ✓ |
| docs/OPERATIONS.md §4：pgrep 约定替换为租约流程；排障加 `LEASE_HELD`、`lease release --force` | | ✓ | ✓ | ✓ |
| docs/OPERATIONS.md §5：B1 落地；B11/B12 状态更新，B4 标记关闭 | ✓ | ✓ | | ✓ |
| README 工具表与数量 | | ✓ | | |

## 9. 风险与未决问题

| # | 内容 | 处理 |
|---|------|------|
| R1 | strict 模式给人"绝对安全"的错觉 | §3.6 明确边界；文档与工具描述都写明只约束经 server 的工具 |
| R2 | sso 续期因租约错过一次，30 分钟后才重试 | 待核实 #1；提前量不足则调大 sso-watch 的触发阈值 |
| R3 | LLM agent 持有租约后忘记 release | TTL 兜底；skill 明确"序列结束即 release"；status 可见 |
| R4 | 44.3 server 升级窗口内新旧驱动并存 | P1 先于 P1.5 部署；旧驱动在 `mode=off` 下不受影响 |
| R5 | per-session lock 改变了"锁全局生效"这一现有认知 | 仅影响多客户端并发场景；单 agent 无感；DESIGN.md 同步 |
| OQ1 | 人工经 crossdesk 直接操作 44.3 时，租约是否应自动失效 | crossdesk 有"人工暂停"概念但未见可订阅事件；P3 调研 |
| OQ2 | 同一 tab 被两个会话同时 lock 后的合成操作交错 | 定向与独占正交所致，当前无此场景；出现时再评估"tab 级写互斥" |

## 10. 工作量

| 阶段 | 估算 | 备注 |
|------|------|------|
| P0 | 0.5 天 | 纯重构 + 测试 |
| P1 | 2 天 | 租约包 0.5、工具与配置 0.5、CLI 1（含集成测试） |
| P1.5 | 0.5 天 | 两个驱动各几处改动 + 真实验证依赖下一次续期窗口 |
| P2 | 1.5 天 | per-session lock 1、强制钩子 0.5 |
| P3 | 按需 | |

关键路径：P0 → P1 → P1.5 → P2（部署后以 advisory 观察 ≥1 周，再仅改配置切 strict）→ P3 按需。

## 11. 执行清单（Todo List）

任务 ID = `阶段-序号`（如 `P1-4`）。它与 §5.2（OPERATIONS.md）backlog 的 `B#` 编号是**两套体系**，不要混用：`B#` 表示"要做的事"，`P?-?` 表示"这次怎么做"。

执行约定：

- **分支**：每阶段一个分支、一个 PR，从最新的 master 拉出：`feat/lease-p0`、`feat/lease-p1`、`feat/lease-p1.5`、`feat/lease-p2`。合并后回 master pull 再开下一分支，不在已合并分支上继续提交。
- **提交**：一个任务一个提交，沿用仓库现有前缀（`feat:` / `fix:` / `docs:` / `test:`），如 `feat: register input_lease tools (P1-4)`。
- **合并门槛**：`make lint && make test-race` 通过 + 该阶段在 §8 的文档项完成 + §7 对应行的不变量逐条核对。
- **发布点**：P0、P1 结束时各发布一次二进制到 44.3（P1.5 依赖 P1 已部署）；P2 结束发布一次。
- **勾选**：任务完成即把 `[ ]` 改 `[x]`，并在 OPERATIONS.md §5.2 同步对应 `B#` 状态。

### 11.0 总览

| ID | 任务 | 依赖 | 估算 |
|----|------|------|------|
| P0-1 | CI 补测试与竞态检测 | — | 0.5h |
| P0-2 | `Server` 状态加锁 | P0-1 | 0.5h |
| P0-3 | 替换 18 处裸字段访问 | P0-2 | 1h |
| P0-4 | 会话身份助手 `sessionID(ctx)` | — | 0.25h |
| P0-5 | 并发回归测试 | P0-3、P0-4 | 0.75h |
| P0-6 | 文档同步 | P0-5 | 0.25h |
| P0-7 | 合并、发布、部署 44.3 | P0-6 | 0.5h |
| P1-1 | 配置段 `input_lease` | — | 0.75h |
| P1-2 | `internal/lease` 状态机 | — | 2h |
| P1-3 | 租约单元测试 | P1-2 | 1.5h |
| P1-4 | 注册 4 个 MCP 工具与 handler | P1-1、P1-2 | 1.5h |
| P1-5 | 更新既有工具测试 | P1-4 | 0.5h |
| P1-6 | handler 双会话单测 | P1-4 | 1h |
| P1-7 | 配置加载拆分 `LoadFrom` | — | 0.5h |
| P1-8 | CLI `hermes-browser lease` | P1-4、P1-7 | 3h |
| P1-9 | CLI 集成测试 | P1-8 | 1.5h |
| P1-10 | 文档同步 | P1-9 | 1.5h |
| P1-11 | 合并、发布、部署 44.3 与冒烟 | P1-10 | 0.5h |
| P1.5-1 | 核实 #2：hb 客户端会话生命周期 | P1-11 | 0.25h |
| P1.5-2 | 核实 #1：sso-watch 续期提前量 | — | 0.25h |
| P1.5-3 | 改 `sso-443-authorize.py` | P1.5-1、P1.5-2 | 1h |
| P1.5-4 | 改 skill `gemini-brainstorm-443` | P1-11 | 1h |
| P1.5-5 | 44.3 端到端验证 | P1.5-3、P1.5-4 | 1h |
| P1.5-6 | 文档：OPERATIONS §4 改写、holder 登记 | P1.5-5 | 0.5h |
| P2-1 | tab 状态按会话化 | P1.5 完成 | 3h |
| P2-2 | 停止向扩展同步 lock；server 侧清锁 | P2-1 | 1h |
| P2-3 | 强制钩子与四个调用点 | P2-1 | 1.5h |
| P2-4 | 隔离与强制模式测试 | P2-2、P2-3 | 2h |
| P2-5 | 文档：DESIGN 重写、backlog 关闭 | P2-4 | 1.5h |
| P2-6 | 合并、部署，44.3 切 advisory | P2-5 | 0.5h |
| P2-7 | 观察 ≥1 周 `LEASE_HELD` 来源 | P2-6 | 日历时间 |
| P2-8 | 切 strict 与回归冒烟 | P2-7 | 0.5h |
| P3-1 | `status --json` 接入监控 | P2-8 | 按需 |
| P3-2 | 占用超时 Telegram 通知 | P2-8 | 按需 |
| P3-3 | 调研 OQ1（人工接管） | — | 按需 |
| P3-4 | 评估 OQ2（同 tab 并发写） | — | 按需 |

### 11.1 P0 基线加固（`feat/lease-p0`）

- [ ] **P0-1 CI 补测试与竞态检测**
  现状：`.github/workflows/ci.yml` 只做构建、打包、上传，**不跑任何测试**。新增 `test` job（`go vet ./...` + `go test -race ./...`）；`Makefile` 增加 `test-race` 目标，并把 `lint` 改为 `go vet`（现有）不动。
  DoD：推分支触发 CI 且 `test` job 通过；本地 `make test-race` 通过。
- [ ] **P0-2 `Server` 状态加锁**
  `internal/mcp/server.go`：`Server` 增加 `mu sync.Mutex`；`lockedTabID`、`lastTabID` 保持字段名，但只经访问器读写：`lockedTab()`、`setLockedTab(id)`、`lastTab()`、`setLastTab(id)`，以及一个把"检查+赋值"包进同一临界区的 `withTabState(func(locked, last int) (locked, last int))`。
  DoD：`grep -n "\.lockedTabID\|\.lastTabID" internal/mcp/*.go` 只命中访问器内部的行。
- [ ] **P0-3 替换裸访问**
  共 18 处：`server.go` L49、L50、L60、L61；`tools.go` L251、L253、L266、L286、L732、L734、L735、L749、L752、L759、L760、L774、L776、L796（以合并时实际行号为准）。`lock_tab`（L727）、`unlock_tab`（L758）、`new_tab`（L769）三个 handler 的"读—判断—写"必须在同一临界区。
  DoD：`make build`、`make test` 通过；对外行为逐字节不变。
- [ ] **P0-4 会话身份助手**
  新增 `internal/mcp/session.go`：`func sessionID(ctx context.Context) string`，取 `server.ClientSessionFromContext(ctx)`，为 nil 时返回 `""`。
  DoD：带会话与不带会话两种 ctx 的单测（用 `server.NewInProcessSession` + `MCPServer().WithContext`）。
- [ ] **P0-5 并发回归测试**
  新增 `internal/mcp/concurrency_test.go`：≥32 个 goroutine 混跑 `lock_tab`、`unlock_tab`、`new_tab`（命中 `TAB_LOCKED` 拒绝路径）与 `navigate` 句柄读取。
  DoD：`make test-race` 无 data race 报告。
- [ ] **P0-6 文档同步**
  `docs/OPERATIONS.md` §5.1 加一行"B1 已落地"；`docs/DESIGN.md` §4.2 表格首行的风险描述改为"已加 mutex"。
  DoD：文档与代码一致。
- [ ] **P0-7 合并、发布、部署**
  PR 合并 → 构建 → 部署 44.3（OPERATIONS.md §1）→ `curl :19875/health`。
  DoD：44.3 运行新二进制；现有 Gemini 流程冒烟一次无差异。

### 11.2 P1 租约核心（`feat/lease-p1`）

- [ ] **P1-1 配置段 `input_lease`**
  `internal/config/config.go`：新增 `InputLeaseConfig{DefaultTTLSecs, MaxTTLSecs, MaxWaitSecs int; Mode string}` 挂到 `Config`；`DefaultConfig` 给 120 / 600 / 600 / `off`；`applyEnvOverrides` 支持 `HB_INPUT_LEASE_DEFAULT_TTL_S`、`HB_INPUT_LEASE_MAX_TTL_S`、`HB_INPUT_LEASE_MAX_WAIT_S`、`HB_INPUT_LEASE_MODE`；`Load` 校验 `Mode ∈ {off, advisory, strict}`，非法值返回错误。
  DoD：`config_test.go` 覆盖默认值、环境变量、非法 mode。
- [ ] **P1-2 `internal/lease` 状态机**
  新增 `internal/lease/lease.go`：`Lease{ID, Holder, Purpose, OwnerSession, AcquiredAt, ExpiresAt}`；`Manager` 持有 `mu`、当前租约、可注入的 `now func() time.Time`。
  方法：`Acquire(holder, purpose, session, ttl, wait)`、`Renew(leaseID, session, ttl)`、`Release(leaseID, session)`、`Status(callerSession)`。
  要点：
  - 鉴权只有一个入口 `isOwner(leaseID, session)`：给了 `leaseID` 按 token 比对，否则按会话比对。
  - TTL 钳制到 `[10, max]`，`wait` 钳制到 `[0, max_wait]`。
  - **惰性清理，不起后台 sweeper**：每次访问时判断是否过期。等待方用广播 channel + 定时器，在 `min(wait 截止, 当前租约过期时刻)` 被唤醒后重试，这样租约提前过期不会让等待方白等。
  - 同一持有者重复 `Acquire` 幂等：按会话识别为同一持有者时视为续租，返回同一个 `Lease.ID`。
  - 错误类型 `ErrHeld`（携带当前持有者信息）与 `ErrNotOwner`。
  DoD：`go vet` 通过；包不依赖 `internal/mcp` 与 `internal/ws`。
- [ ] **P1-3 租约单元测试**
  新增 `internal/lease/lease_test.go`，用注入时钟覆盖：取得 / 续租推迟过期 / 过期后他人可取得 / 非持有者续租与释放被拒 / 持有者 release 唤醒等待方 / 租约提前过期时等待方在过期时刻即被唤醒 / `wait` 超时返回持有者信息 / 重复 acquire 幂等 / TTL 与 wait 钳制 / token 与会话两种鉴权。
  DoD：全部通过；≥64 个 goroutine 并发 `Acquire` 时恰好一个成功（`-race`）。
- [ ] **P1-4 注册 4 个 MCP 工具与 handler**
  `internal/mcp/tools.go`：定义 `input_lease_acquire`（`holder` 必填、`purpose`、`ttl_s`、`wait_s`）、`input_lease_renew`（`ttl_s`、`lease_id`）、`input_lease_release`（`lease_id`）、`input_lease_status`，并在 `registerTools` 注册；`Server` 增加 `leases *lease.Manager`，`NewServer` 用配置构造。
  错误文本固定为 `Error [LEASE_HELD]: holder=<h> purpose=<p> expires_in_s=<n>` 与 `Error [LEASE_NOT_OWNER]: …`。
  DoD：4 个工具不向扩展发任何 WS 命令（扩展断连时仍可用）。
- [ ] **P1-5 更新既有工具测试**
  `internal/mcp/server_test.go`：`TestAllToolsRegistered` 的名单 19 → 23；**`TestToolNamesMatchWSMethods` 会因为租约工具没有 WS 方法而失败**——增加 `serverLocalTools` 集合（4 个租约工具）并在断言中排除；`TestToolDescriptions`、`TestToolRequiredParams`、`TestToolOptionalParams`、`TestToolHandlerExists` 覆盖新工具。
  DoD：`make test` 全绿。
- [ ] **P1-6 handler 双会话单测**
  用 `server.NewInProcessSession("A", nil)` / `("B", nil)` + `WithContext` 构造两个会话的 ctx。用例：A 取得 → B 取得（wait=0）得 `LEASE_HELD` → B 续租、释放均得 `LEASE_NOT_OWNER` → A 释放 → B 取得成功；`status` 的 `owner_is_caller` 在 A、B 两会话下相反；带 `lease_id` 的调用在任意会话下都按 token 判定。
  DoD：全部通过。
- [ ] **P1-7 配置加载拆分 `LoadFrom`**
  现状：`config.Load()` 内部的 `findConfigPath()` 直接调用 `flag.Parse()`，会把子命令 `lease` 当成位置参数并停止解析，其后的 `--holder` 等无法被 server 的 flag 集识别。拆出 `LoadFrom(path string) (*Config, error)`（不解析命令行）与 `ResolveConfigPath(explicit string) string`；`Load()` 保持原行为并改为调用它们。
  DoD：`config_test.go` 既有用例不变且通过；`hermes-browser -c x.yaml lease …` 与 `hermes-browser lease -c x.yaml …` 两种写法都可用（在 P1-8 验证）。
- [ ] **P1-8 CLI `hermes-browser lease`**
  新增 `internal/cli/lease.go`；`cmd/server/main.go` 在调用 `config.Load()` **之前**检查 `os.Args[1] == "lease"`，命中则交给 CLI 并用独立 `FlagSet` 解析（`-c/--config`、`--holder`、`--purpose`、`--ttl`、`--wait`、`--force`、`--json`，`--` 之后为要执行的命令）。
  实现要点：
  - MCP 客户端用 `client.NewStreamableHttpClient`（已在依赖内，不新增）；地址由 `server.http.bind` 推导（`0.0.0.0` → `127.0.0.1`），token 用 `cfg.GetHTTPToken()`；每次调用 initialize → call → 关闭会话。`bind` 为空时报错"HTTP bind not configured"。
  - 子命令：`status`、`acquire`、`exec`（续租或取得成功后执行命令，**不释放**）、`release`（`--force` 可释放任意租约）。
  - 退出码：成功 0；被占 75（`EX_TEMPFAIL`）且不执行命令；`exec` 其他情况取命令自身的退出码。
  - token 文件 `~/.hermes-browser/lease/<holder>.token`，0600；`holder` 只允许 `[A-Za-z0-9_-]`。
  - 降级：调用返回 unknown tool → stderr 打 `WARN: input lease unavailable, proceeding without lease`，照常执行命令。
  - CLI 必须与 server **同用户**运行（共享 `~/.hermes-browser` 下的配置与 token）；不同用户时用 `-c` 指向同一配置文件。
  DoD：`make build` 产出同一个二进制，`./hermes-browser lease --help` 可用，`./hermes-browser`（无参数）行为不变。
- [ ] **P1-9 CLI 集成测试**
  新增 `internal/cli/lease_test.go`，进程内起真实 MCP HTTP server：A `acquire` → B `exec --wait 0 -- touch marker` 退出 75 且 marker 不存在 → A `release` → B `exec` 成功且 marker 存在 → `release --force` 可释放他人租约 → `status --json` 字段齐全 → 对"返回 unknown tool"的桩降级执行 → P1-7 的两种 `-c` 写法。
  DoD：全部通过（`-race`）。
- [ ] **P1-10 文档同步**
  `docs/PRODUCT.md`：工具清单 19 → 23，配置参考与环境变量加 `input_lease`。
  `docs/DESIGN.md`：新增"前台租约"小节（状态机、两种鉴权、拒绝集合、与 lock 正交），ADR 增加 D9"租约做在 server 内而非锁文件 daemon"、D10"必须 TTL"。
  `docs/OPERATIONS.md`：§3 增加 `LEASE_HELD` / `LEASE_NOT_OWNER` 排障与 `lease release --force`；§5.2 的 B11 标记已落地。
  `README.md`：工具表与数量改为 23。
  DoD：§8 中 P1 列的三项全部勾掉。
- [ ] **P1-11 合并、发布、部署与冒烟**
  PR 合并 → 构建 → 部署 44.3。`/health` OK；`tools/list` 为 23；`hermes-browser lease status` 返回 `held=false`；现有 Gemini 头脑风暴跑一轮，`mode=off` 下与之前无差异。
  DoD：以上四项在 44.3 上实测通过。

### 11.3 P1.5 驱动接入（`feat/lease-p1.5`）

- [ ] **P1.5-1 核实 #2：hb 客户端会话生命周期**
  读 tai-worker `~/.local/bin/sso-443-authorize.py` 的 `hb_client_from_config()` 与 `call()`：是否只 initialize 一次并复用 `Mcp-Session-Id`。是 → 走会话绑定；否 → 改用 `lease_id`。结论回填 §5.1。
- [ ] **P1.5-2 核实 #1：续期提前量**
  读 tai-worker `~/.hermes/scripts/sso-watch.sh` 的触发阈值。提前量 <45 分钟则调大并记录到 `aws-sso-vm-authorization` skill。
- [ ] **P1.5-3 改 `sso-443-authorize.py`**
  在 `close_stale_aws_tabs()` 之前 `acquire`（`holder=aws-sso-auth`，`wait_s=180`）；工具不存在 → WARN 继续；等待超时 → 通知 + exit 1；主循环（L742）顶部每轮 `renew`，得到 `LEASE_NOT_OWNER` → `acquire(wait_s=30)` 重取，失败 → 中止并通知；`finally`（L1127）best-effort `release`。
  DoD：`python3 -m py_compile` 通过；失败路径均会走到 release。
- [ ] **P1.5-4 改 skill `gemini-brainstorm-443`**
  写序列内每条 OS 级命令改为 `ssh crossdesk 'hermes-browser lease exec --holder gemini-brainstorm --purpose "BS-NNN" -- …'`；点完发送立即 `lease release`；轮询期间不持有；`exec` 退出 75 时轮询 `status`，持有者为 `aws-sso-auth` 时告知用户预计 ≤15 分钟。注明 P2 上线前 `switch_tab` / 截图的处理方式。
  DoD：skill 在 44.3 上完整跑通一轮头脑风暴。
- [ ] **P1.5-5 44.3 端到端验证**
  (a) `lease acquire --holder test-blocker` 占用 → 执行 auth 驱动的租约段，确认进入等待并在 180s 后通知退出；释放后可正常取得。
  (b) 占用期间跑 Gemini 头脑风暴：读操作全部正常；写操作得到 75 并轮询；释放后写成功。
  (c) 下一次真实续期后，`~/.hermes/logs/sso-443-authorize-*.log` 中 acquire / renew / release 三条记录齐全。
  DoD：(a)(b) 当场通过；(c) 以真实窗口的日志为准，可后补勾选。
- [ ] **P1.5-6 文档**
  `docs/OPERATIONS.md` §4 由 pgrep 约定改写为租约流程（pgrep 保留为 server 不可用时的兜底）；§5.3 登记 `aws-sso-auth` 与 `gemini-brainstorm` 两个 holder 及各自持有窗口。

### 11.4 P2 会话隔离与强制（`feat/lease-p2`）

- [ ] **P2-1 tab 状态按会话化**
  `lockedTabID` / `lastTabID` 改为 `map[string]int`，key 为 `sessionID(ctx)`；空会话统一用 `""` 作 key（保持旧客户端的全局行为）；`getActiveTabID(ctx, args)` 按会话解析，所有 handler 调用处传入 ctx。
  DoD：单客户端下行为不变；`lastTabID` 不再跨会话（B4 关闭）。
- [ ] **P2-2 停止向扩展同步 lock；server 侧清锁**
  删除 `tools.go` 中向扩展下发 `lock_tab`（L734）与 `unlock_tab`（L763）的调用；每条命令显式携带会话解析出的 tab_id。server 在收到 `TAB_CLOSED` / `TAB_NOT_FOUND` 时清除该会话的锁。`extension/` 不改动，其 `lock_tab` 命令在文档中标为 legacy。
  DoD：扩展不重载；锁定 tab 被关闭后该会话下一次操作不再指向失效 tab。
- [ ] **P2-3 强制钩子与调用点**
  新增 `checkFrontendLease(ctx) (warn string, err error)`，拒绝集合严格等于 §2.3 四项：`switch_tab`、`new_tab`、未加锁的 `navigate`、目标为可见 tab 的 `close_tab`（可见性取 `list_tabs` 的 `active`）。`advisory` 追加 `Warning [LEASE_HELD]: …`；`strict` 返回 `Error [LEASE_HELD]: …`；调用方是持有者或租约系统不可用时直接放行。
  DoD：后台通道工具与 `lock_tab` / `unlock_tab` 在任何模式下都不经过此钩子。
- [ ] **P2-4 隔离与强制模式测试**
  用例：两客户端各自 lock 不同 tab，并发 `get_content` 各自命中自己的 tab；A 的未加锁 `navigate` 不影响 B 的 `lastTabID`；advisory 下非持有者 `switch_tab` 执行成功且带警告；strict 下同一调用被拒、持有者不受影响；strict 下后台通道工具与 `lock_tab` 永不被拒；空会话回退全局行为。
  DoD：`make test-race` 全绿；§7 的 P2 行逐条核对。
- [ ] **P2-5 文档**
  `docs/DESIGN.md` §3.1（lock 改 per-session、扩展 lock 标 legacy）、§3.4、§4.2 重写，增加拒绝集合与强制模式说明；`docs/OPERATIONS.md` §5.2 关闭 B2、B4、B12；`docs/PRODUCT.md` 补 `mode` 语义。
- [ ] **P2-6 合并、部署，44.3 切 `advisory`**
  部署后把 44.3 配置改为 `mode: advisory` 并重启；跑一轮 Gemini 头脑风暴与一次 auth 作为冒烟。
- [ ] **P2-7 观察 ≥1 周**
  每天统计 server 日志中的 `Warning [LEASE_HELD]`，逐条归因到已知驱动；出现未解释来源则先修驱动再继续观察。
  DoD：连续 7 天无未解释来源。
- [ ] **P2-8 切 `strict` 与回归冒烟**
  仅改配置为 `mode: strict` 并重启；用双客户端脚本回归 P2-4 的场景；回滚方式 = 改回 `advisory` 或 `off`。
  DoD：44.3 上 strict 生效，两个驱动的正常流程均不受影响。

### 11.5 P3 可观测与收尾（按需）

- [ ] **P3-1** `hermes-browser lease status --json` 接入监控。
- [ ] **P3-2** 占用超时 Telegram 通知（复用 `sso-control.sh` 的 `notify`）。
- [ ] **P3-3** 调研 OQ1：crossdesk 人工接管是否有可订阅事件。
- [ ] **P3-4** 评估 OQ2：同一 tab 被两个会话锁定后的写交错是否需要处理。

