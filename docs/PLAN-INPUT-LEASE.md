# 开发计划：前台输入租约（Input Lease）

> 状态：评审通过，执行中（2026-12-18 起）。两项决定已确认并落地：strict 取"必须持有"语义（§3.6）；`sso-watch.sh` 续期阈值已改为过期前 50 分钟（§3.5）。执行方式见 §11 执行约定，进度以 §11 的勾选为准。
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

立项时（2026-12-18）只有"pgrep 探测"约定（当时的 OPERATIONS.md §4；2026-12-19 已随 P1.5-6 改写为租约流程），无超时、无排队、无持有者登记，靠 agent 自觉。实测已发生过：auth 切走可见 tab 后，另一方的点击落到 AWS 页面上。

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
| sso 脚本的 MCP 客户端只 initialize 一次，之后复用 `Mcp-Session-Id` | `sso-443-authorize.py`：`hb_client_from_config()`、`McpHttp._post()` | 租约按会话绑定可用，该脚本不需要 token |
| sso 脚本经 MCP 只调用 `execute_js`、`get_field_state`、`list_tabs`、`resync_input` | 同上，全部调用点 | 都不在强制拒绝集合内，strict 不影响它 |
| sso 脚本单次 MCP 调用默认超时 45 秒 | 同上：`hb_tool()` 的 `timeout=45` | 服务端长阻塞等待会先撞客户端超时，等待必须在客户端循环（§3.5） |
| `sso-watch.sh` 是**过期后反应式**续期（阈值：距过期不足 2 分钟或已过期），30 分钟一检、25 分钟防抖 | tai-worker `~/.hermes/scripts/sso-watch.sh` | 不存在"续期提前量"；错过一次的代价是再等 ≤30 分钟（§3.5、§9 R2） |
| 44.3 的 server 是**系统级** systemd 单元；二进制与配置在 `/root/Apps/hermes-browser/`，不在 PATH，也没有 `~/.hermes-browser/config.yaml` | `/etc/systemd/system/hermes-browser.service`、`ps` | CLI 必须用全路径并显式 `-c`（§3.3） |
| CI 工作流名为 `release`，只在 release 发布时触发 | `.github/workflows/ci.yml` | 测试必须放进新的 workflow（P0-1） |
| `tools.go` 有 21 处 `s.hub.SendCommand(`，错误处理分散在 19 处 | 代码检索 | "收到 TAB_CLOSED 清锁"没有现成落脚点，需先引入统一发送入口（P2-1） |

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

无会话身份（空 session）的调用方按会话比对永远不相等，必须用 `lease_id` 续租 / 释放；`input_lease_status` 对它返回 `owner_is_caller=false`。

`input_lease_renew` 与 `input_lease_release` 接受可选 `lease_id` 参数：给了就按 token 校验，没给按会话校验。两条路径走同一个校验函数。

`holder`（人可读名，如 `aws-sso-auth`、`gemini-brainstorm`）与 `purpose` 是登记信息，不参与鉴权。

**混合流程（同一个 agent 既走 MCP 又走 CLI）必须有明确协议**，否则 strict 模式下会误拒：如果租约是 CLI 取得的（token 身份），agent 随后用 MCP 调 `switch_tab`，其会话既不是持有者会话也不带 token，会被当成"非持有者"。协议是"**MCP 会话为主，CLI 凭 token 加入**"：

1. agent 用 MCP `input_lease_acquire` 取得租约（会话绑定），响应里有 `lease_id`。
2. CLI 执行一次 `lease adopt --holder <h> --lease-id <id>`，把 `lease_id` 写入本地 token 文件。`adopt` 会校验 `lease_id` 有效且与 `<h>` 这条租约的 holder 一致——这只是防止把租约登记到错误的名字下，鉴权靠的仍然是 `lease_id` 本身。
3. 之后每条 `lease exec --holder <h> -- …` 都凭该 token 续租；MCP 侧的 `switch_tab` 等按会话判定为持有者本人。
4. 结束用 MCP `input_lease_release`。

纯 CLI 流程（整个写序列不调任何前台变更类 MCP 工具）不需要第 1、2 步，直接 `exec` 即可。

### 3.3 接口

**MCP 工具（4 个）**

| 工具 | 参数 | 成功返回 | 被占时返回 |
|------|------|---------|-----------|
| `input_lease_acquire` | `holder`（必填）、`purpose`、`ttl_s`（默认取配置）、`wait_s`（默认 0，上限取 `max_wait_s`，默认 30；原因见 §3.5） | `{lease_id, holder, expires_in_s}` | `Error [LEASE_HELD]: holder=… purpose=… expires_in_s=…` |
| `input_lease_renew` | `ttl_s`、`lease_id?` | `{expires_in_s}` | `Error [LEASE_NOT_OWNER]: …`（已被他人取得时 reason 指名当前持有者，无人持有时为 `no lease is currently held`；与 §3.8、§5.1 的"renew 失败即重取"一致） |
| `input_lease_release` | `lease_id?` | `{released: true}` | `Error [LEASE_NOT_OWNER]` |
| `input_lease_status` | `lease_id?` | `{held, holder, purpose, acquired_at, expires_in_s, owner_is_caller}` | — |

错误文本沿用现有 `Error [CODE]: …` 风格（与 `TAB_LOCKED` 一致）。`LEASE_HELD` / `LEASE_NOT_OWNER` 是 server 侧文本错误码，不进 WS 协议层，扩展无需改动、无需重载。

`input_lease_status` 的可选 `lease_id`（P1-8）：给了就按 token 判定 `owner_is_caller`——token 与 renew/release 走同一个鉴权入口 `isOwner`，给了 token 就只看 token，会话身份被忽略；没给按会话判定，行为与原来一致。只读、无副作用（除每个入口都会做的惰性过期清理外不触碰租约），JSON 返回字段不变。判定由 `internal/lease` 的只读查询 `StatusFor(leaseID, callerSession)` 完成：快照与 `OwnerIsCaller` 在**同一个临界区**内计算，所以"刚交接/刚过期仍判为本人""刚取得却判非本人"的窗口不存在；`Status(callerSession)` 即 `StatusFor("", callerSession)`。CLI 的 `adopt` 用它校验 token（见下）。

**CLI 子命令（`hermes-browser lease …`，在浏览器机器上运行，可经 ssh 调用）**

| 子命令 | 行为 | 退出码 |
|--------|------|--------|
| `status [--json]` | 查询并打印 | 0 |
| `acquire --holder NAME [--purpose T] [--ttl S] [--wait S]` | 取得租约并保存 token | 0 成功；75 被占 |
| `adopt --holder NAME --lease-id ID` | 把 MCP 取得的租约登记到本地 token 文件（混合流程第 2 步，§3.2） | 0；ID 无效或持有者不符 → 1 |
| `exec --holder NAME [--purpose T] [--ttl S] [--wait S] [--lease-id ID] -- CMD…` | **续租或取得成功后**执行 CMD；先依次用 `--lease-id`、NAME 的本地 token 续租，都不是当前租约再 acquire（`--wait` 默认 0）；命令运行期间每 TTL/3（下限 1 秒）自动续租一次；不释放（释放显式调用） | CMD 的退出码；75 被占（不执行） |
| `release [--holder NAME] [--lease-id ID] [--force]` | 释放自己的租约（`--lease-id` 或 NAME 的本地 token 文件）。`--force` 释放任意租约（人工排障用）：先 `status` 取得**当前** holder，再读本机 `~/.hermes-browser/lease/<holder>.token` 去释放——依赖 CLI 与 server（及 holder）同用户运行；会话绑定租约在本机没有 token 文件，无法强制释放，只能等 TTL 到期（CLI 明确提示剩余秒数并以 1 退出） | 0；无 token 可用 → 1 |

CLI 通过本机 MCP HTTP 端点调用上述工具，token 取自 server 配置（CLI 与 server 同机、同用户，信任边界不变）。它必须能找到 server 用的那份配置——44.3 上二进制不在 PATH，也没有默认路径的配置文件，所以实际调用形式是全路径加显式 `-c`：

    ssh crossdesk '/root/Apps/hermes-browser/hermes-browser -c /root/Apps/hermes-browser/configs/deploy.yaml lease exec --holder gemini-brainstorm -- …'

`exec` 的定位：给 ssh + xdotool 这类"每条命令一个进程"的驱动用。一次写序列 = 若干次 `exec`（各自自动续租）+ 末尾一次 `release`。命令运行期间的自动续租是为了覆盖单条长命令（如 2000 字 × 40ms ≈ 80 秒的 `xdotool type`）——只在开头续一次的话，命令还没跑完租约就可能过期。

### 3.4 配置

```yaml
input_lease:
  default_ttl_s: 120      # 默认租期
  max_ttl_s: 600
  max_wait_s: 30          # 服务端单次阻塞上限（不变量 I7）；更长的等待由驱动在客户端循环
  mode: off               # off | advisory | strict，见 §3.6
```

环境变量：`HB_INPUT_LEASE_DEFAULT_TTL_S`、`HB_INPUT_LEASE_MAX_TTL_S`、`HB_INPUT_LEASE_MAX_WAIT_S`、`HB_INPUT_LEASE_MODE`。

加载语义（P1-1 已落地，`internal/config`）：文件里没写的字段——包括整个 `input_lease` 段不存在——保留上面的默认值，所以升级前的配置文件原样可用。环境变量在文件之后覆盖，非整数值按既有 `HB_*` 约定静默忽略（同 `HB_BROWSER_DEFAULT_TIMEOUT`）。最后校验：`mode` 必须是小写的 `off` / `advisory` / `strict`，三个数值必须为正；不合法则启动失败，错误信息指出字段与实际取值。

### 3.5 等待与优先级策略

不做自动抢占。各驱动自行决定等待方式，遵守统一纪律：**交互式任务只在整个写序列期间持有租约，等待回复/轮询期间必须释放。**

**等待一律由驱动在客户端循环实现，单次 `wait_s ≤ 30`，不要依赖服务端长阻塞。** 这不只是约定，而是结构约束：服务端把单次阻塞钳制在 `max_wait_s`（默认 30 秒，不变量 I7）。原因：MCP 客户端对单次工具调用普遍有超时——sso 脚本的 `hb_tool()` 默认 45 秒，服务端若阻塞 180 秒，调用会先在客户端超时，表现为连接错误而不是 `LEASE_HELD`，驱动就无法区分"被占"和"server 挂了"。

| 驱动 | `holder` | 策略 |
|------|---------|------|
| AWS SSO 续期 | `aws-sso-auth` | `acquire(wait_s=30)` 最多循环 6 次（累计 ≤180 秒）；仍未取得 → Telegram 通知 + exit 1（沿用其 fail-closed 设计，cron 稍后重试）。租期用 `ttl_s=300`：它的主循环每 5 秒一轮，但单轮内可能有多次 crossdesk 调用（各 45 秒超时），默认 120 秒在极端情况下不够 |
| Gemini 头脑风暴 | `gemini-brainstorm` | 每个写序列 `exec --wait 0`；75 → 轮询 status；持有者是 `aws-sso-auth` 时告知用户预计 ≤15 分钟 |

> **关于 AWS 续期错过一次的代价（原"待核实 #1"）**：已核实，`sso-watch.sh` 没有"续期提前量"——它是过期后反应式的：只有 token 距过期不足 2 分钟或已过期才触发，30 分钟检查一次、25 分钟防抖。所以错过一次的代价是"再等 ≤30 分钟"，与它现有的"过期后最多 30 分钟才发现"是同一量级。**已决定并实施（2026-12-18）**：`sso-watch.sh` 的阈值改为"距过期不足 50 分钟即触发"，续期发生在过期之前，天然容忍一次错过；50 分钟 > 30 分钟检查间隔 + 余量，旧 token 能撑到下一轮。已用伪造缓存验证（剩余 49 分钟 → 续期，51 分钟 → 静默）。`sso-control.sh` 的 `status` 仍保留 2 分钟余量（判断真实有效性）。原脚本备份为 `sso-watch.sh.bak-20261218`，变更见 tai-worker `~/.hermes` 提交 645d6f9。

### 3.6 强制模式

| 模式 | 行为 | 用途 |
|------|------|------|
| `off`（默认） | 不检查任何工具 | 单 agent 部署与过渡期，行为与现状一致 |
| `advisory` | 前台变更类工具被**非持有者**调用时照常执行，但做两件事：响应末尾追加 `Warning [LEASE_HELD]: …`；**在 server 日志写一行结构化记录**（固定前缀 `[input_lease]`，含工具名、调用会话、当前持有者） | 上线初期观察违规情况；这行日志是 P2 观察期唯一的数据来源 |
| `strict` | 前台变更类工具要求**调用方必须持有租约**：无人持有时返回 `Error [LEASE_REQUIRED]: acquire the input lease before <tool>`；他人持有时返回 `Error [LEASE_HELD]: …`；两种情况都不执行 | 所有驱动接入后开启（44.3 目标状态） |

strict 的语义是"必须持有"，不是"他人持有才拒"。后者留有竞态——调用方检查时无人持有、动手时别人已经取得；它还会让"从不开租约的驱动"永远游离在可见性之外。`LEASE_REQUIRED` 的错误文本要直接告诉 agent 下一步做什么（先 `input_lease_acquire`），这样 44.3 上的临时 agent 会话也能自我纠正。

strict 只能约束经 server 的工具；OS 级输入（xdotool、crossdesk）不在 server 视野内，只能靠驱动通过 `lease exec` / MCP 工具自觉遵守。**因此 strict ≠ 绝对安全，它是"遵守者不被遵守者打扰"的保证。**

已知限制：已加锁的 `navigate` 归为非前台变更（§2.3）。如果锁定的 tab 恰好是当前可见 tab、而且租约持有者正在操作它，这次导航会打断持有者。这是病态场景（持有者在别人的锁定 tab 里操作），为避免每次 `navigate` 多一次 `list_tabs` 往返，不改分类，记入 §9 R6。

### 3.7 兼容与降级

租约系统不可用 = 无租约，行为回到现状。两个调用面的降级规则必须一致：

| 调用面 | 不可用表现 | 降级动作 |
|--------|-----------|---------|
| MCP 工具 | JSON-RPC 错误码 `-32602`（`INVALID_PARAMS`，消息形如 `tool 'input_lease_acquire' not found`，即对端是旧二进制——mcp-go v0.53.0 的实际形态，实现时用测试固定）；或连接层错误（server 不可达） | 驱动记 WARN 日志，**继续执行** |
| CLI | 同上两种（CLI 走的也是 MCP HTTP） | 打印 WARN，**照常执行 CMD**（退出码取 CMD） |

`input_lease` 的 MCP 调用不经过扩展（纯 server 内状态），不受扩展断连影响。

"不可用"只指上表两种情况。鉴权失败（401/403）与其它非预期错误**不属于不可用**，两个调用面都不降级：那是配置问题，应当暴露而不是被静默吞掉。

CLI 的降级判定发生在**每一次 `input_lease_*` 调用**上，而不只是在建会话时：旧二进制的 `initialize` 与新 server 没有区别，`-32602` 是在工具调用上才出现的；server 在 `exec` 取得/续租租约时才消失，同样按不可达处理（命令照常执行）。降级时 stderr 先打 `WARN: input lease unavailable, proceeding without lease`，下一行给出原因（`the server predates the input_lease tools` / `server unreachable` 与底层错误），便于运维区分"server 没升级"和"server 不在"。

### 3.8 失败模式与恢复

| 情形 | 结果 | 恢复 |
|------|------|------|
| 持有者崩溃未释放 | 其他驱动最多等 TTL（默认 120s） | 过期自动释放；或人工 `lease release --force` |
| agent 忘记 release | 同上，TTL 兜底 | status 可见持有者与剩余时间；advisory/strict 日志可统计 |
| server 重启 | 租约丢失 | 持有者下次 renew/exec 得到 `LEASE_NOT_OWNER`；sso 脚本按 fail-closed 中止本次尝试 |
| 两个驱动都走降级路径 | 并发写，回到现状 | 只在 server 未升级时发生；部署顺序见 §4 P1 |
| 租约被占且都不让 | 交互方无限等 | 服务端单次最多阻塞 `max_wait_s`（默认 30 秒）；循环多少次由驱动自定（§3.5）；CLI 的 75 退出码把决定权交还 agent |

## 4. 阶段计划

顺序固定：**P0 → P1 → P1.5 → P2 →（P3 可选）**。P1 与 P0 之间无代码耦合，但 P0 必须先合并——租约的强制检查会读会话的 tab lock（P2-2 前是 `lockedTabID` 字段，现为 `lockedTab(sessionID(ctx))`）来给 `navigate` 分类，那块状态曾有数据竞争（B1 已随 P0 的 PR #3 修复）。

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
  - 新增 `internal/lease/`：`Manager`（`mu` + 广播 channel + 当前租约 + 可注入的时钟）、`Acquire/Renew/Release/Status`；惰性清理，不起后台 sweeper（见 P1-2）；状态机单测。
  - `internal/mcp/tools.go`：注册 4 个工具与 handler。
  - `internal/config`：`input_lease` 段 + 默认值 + 环境变量 `HB_INPUT_LEASE_*`。
  - 新增 `internal/cli/lease.go` + `cmd/server/main.go` 子命令解析（注意保留现有 `-c` 参数）：HTTP MCP 客户端、token 文件读写、`adopt`、命令期间自动续租、退出码 75。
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
  - 模拟占用：CLI `acquire --holder test-blocker` 后运行 auth 驱动的租约段（dry 路径），日志显示每 30 秒重试一次、累计 180 秒后通知退出；释放后正常取得。
  - Gemini 流程：占用期间读操作全部正常，写操作得到 75 并轮询；释放后写成功。
  - 下一次真实续期窗口后查 `~/.hermes/logs/sso-443-authorize.log` 确认 acquire/renew/release 三条记录齐全。

### P2 会话隔离与强制（B2 + B12，顺带关闭 B4）

> 任务：P2-1 ～ P2-9（见 §11）
- 前置：P1.5 完成（两个驱动已遵守租约）。强制钩子在本阶段才实现，所以 **44.3 在本阶段部署时才切 `advisory`**；观察 ≥1 周、`[input_lease]` 日志里的违规记录无未解释来源后，仅改配置切 `strict`（P2-9）。
- 目标：tab lock 改 per-session；交付 advisory / strict 两种强制模式。
- 改动：
  - **先引入统一发送入口**（如 `s.sendCmd(ctx, method, params, tabID)`），把 `tools.go` 里全部 21 处 `s.hub.SendCommand(` 改走它。原因：错误处理分散在 19 处，"收到 `TAB_CLOSED` 时清锁"没有现成落脚点。这一步是纯重构，单独成任务（P2-1），先于本阶段其余改动合并。
  - `lockedTabID`/`lastTabID` 改为 `map[sessionID]int`；`getActiveTabID` 按会话解析。
  - 在统一入口里：server **不再**向扩展下发 `lock_tab`/`unlock_tab`（扩展侧命令保留以兼容手工/旧客户端，文档标为 legacy）；每条命令显式携带会话解析出的 tab_id；响应为 `TAB_CLOSED` / `TAB_NOT_FOUND` 且该 tab 正是本会话锁定的 tab 时，清除该会话的锁（接管扩展原有的自动释放，background.js:432-439）。
  - 不带 `tab_id` 的 `lock_tab`（"锁当前可见 tab"）改由 server 用 `list_tabs` 的 active 项解析，不再借助扩展的 `lock_tab` 命令——后者会设置扩展的全局锁。
  - 强制钩子 `checkFrontendLease(ctx, toolName)`，拒绝集合严格等于 §2.3"前台变更"四项；`close_tab` 与 `navigate` 按条件判定；advisory 写 `[input_lease]` 日志；strict 返回 `LEASE_REQUIRED` / `LEASE_HELD`（§3.6）。
  - 无 MCP 会话身份的调用（空 sessionID）：lock 退回全局单值行为（保持旧客户端兼容），记 WARN。
- 验收：
  - 两个 MCP 客户端各自 lock 不同 tab，并发 `get_content` 各自命中自己的 tab。
  - 会话 A `navigate`（未加锁）不再影响会话 B 的 `lastTabID`（B4 关闭）。
  - 锁定的 tab 被关闭后，该会话的下一次操作不再指向失效 tab。
  - advisory：非持有者 `switch_tab` 执行成功、响应带 `Warning [LEASE_HELD]`，且 server 日志出现对应的 `[input_lease]` 行。
  - strict：无人持有时同一调用返回 `LEASE_REQUIRED`，他人持有时返回 `LEASE_HELD`；持有者不受影响；后台通道工具与 `lock_tab` 永不被拒（不变量 I1）。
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

前提已核实：该脚本的 `hb_client_from_config()` 只 initialize 一次，并在整个生命周期复用 `Mcp-Session-Id`，所以会话绑定直接可用，不需要 `lease_id`。它经 MCP 调用的工具（`execute_js`、`get_field_state`、`list_tabs`、`resync_input`）都不在强制拒绝集合内，strict 模式不会影响它。

1. 在**第一个前台变更动作之前**取得租约（该脚本：`close_stale_aws_tabs()` / `open_auth_tab()` 之前）。`hb` 为 `None`（server 不可用）时跳过本节全部步骤并记 WARN（§3.7）。
2. 等待在客户端循环：`acquire(wait_s=30)` 最多 6 次。单次调用不要超过 30 秒——`hb_tool()` 默认超时 45 秒，服务端长阻塞会先在客户端超时。仍未取得 → 通知 + exit 1（沿用其 fail-closed 设计）。
3. 租期用 `ttl_s=300`（理由见 §3.5）。
4. 主循环每轮 renew 一次（该脚本：L742 循环顶部，每轮 5 秒）。renew 得到 `LEASE_NOT_OWNER` → 视为丢失租约，重取一次（同样 ≤30 秒），失败则中止本次并通知（fail-closed）。
5. `finally` 中 best-effort release（该脚本：L1127）。
6. 整个持有期不超过自身 deadline；不得在持有期内做任何需要人工介入的等待。

P2 之后的改进建议（不属于本计划的任务）：该脚本给 `get_field_state` 传了 `tab_id`，但工具 schema 没有这个参数，实际靶向取决于当时的锁或激活 tab。per-session lock 落地后，它可以在开头锁定自己的授权 tab，获得确定性定向。

### 5.2 Shell 型驱动（以 skill `gemini-brainstorm-443` 为例）

1. 写序列内每条 OS 级命令包一层。CLI 在 44.3 上不在 PATH，也没有默认配置，必须全路径加 `-c`：
   `ssh crossdesk '/root/Apps/hermes-browser/hermes-browser -c /root/Apps/hermes-browser/configs/deploy.yaml lease exec --holder gemini-brainstorm --purpose "BS-NNN" -- env DISPLAY=:10 XAUTHORITY=… xdotool …'`
2. 序列结束（点完发送）立即 `lease release --holder gemini-brainstorm`；轮询回复期间不持有。
3. 写序列里如果要用 MCP 调前台变更类工具（截图前的 `switch_tab`），走 §3.2 的混合流程：MCP `input_lease_acquire` → CLI `lease adopt --holder gemini-brainstorm --lease-id <id>` → `exec …` → MCP `input_lease_release`。P2 strict 上线后这是硬性要求，否则 `switch_tab` 会被拒；P1.5 接入时就按这个写。
4. `exec` 退出 75：不重试写入；轮询 `status`；`holder=aws-sso-auth` 时告知用户预计 ≤15 分钟，其余持有者超过 TTL 仍未释放时报告用户。

### 5.3 新驱动清单

任何新增的 44.3 自动化，若产生 OS 级输入或前台变更类工具调用，必须在本节登记其 `holder` 名与持有窗口，并按 §5.1 / §5.2 的接入规范走租约。

| holder | 驱动 | 类型 | 持有窗口 | 接入于 |
|--------|------|------|---------|--------|
| `aws-sso-auth` | `sso-443-authorize.py`（tai-worker 的 `~/.local/bin/sso-443-authorize.py` 是指向实机工作树的符号链接，源码在 `ety001/myconfigs` 仓库的 `aws-sso-helper/`；由 `sso-watch.sh` 每 30 分钟巡检触发） | MCP 会话型（§5.1） | 整个授权流程：只需确认时约 1 分钟、完整登录 4–7 分钟、最长 15 分钟（状态机 deadline 900 秒）；`ttl_s=300`、每 100 秒续租；被占时最多等 180 秒后放弃本次；被回收（SIGTERM）时释放并以 143 退出 | P1.5-3 / P1.5-3b（2026-12-19，`ety001/myconfigs` master `d0ab9c9`） |
| `gemini-brainstorm` | skill `gemini-brainstorm-443`（`~/.hermes/skills/devops/`） | Shell 型（§5.2） | 每个写序列几秒到两分钟；点完发送立即释放，轮询期间不持有 | P1.5-4（2026-12-19，skill v0.2.1） |
| `test-blocker` | 人工验证用的占位 holder（`lease acquire --holder test-blocker`），用完必须释放 | — | 仅验证期间 | P1.5-5（2026-12-19） |

运维侧的对应说明见 docs/OPERATIONS.md §4。

## 6. 测试计划

| 层 | 内容 | 阶段 |
|----|------|------|
| 单元 | 状态机全路径；时钟可注入以测 TTL 与 `max_wait_s` 钳制；`-race` | P1 |
| 单元 | 会话并发 lock / lease / navigate 混跑 `-race` | P0、P2 |
| 集成 | CLI 双终端竞争；`adopt`；命令期间自动续租；降级路径；退出码 | P1 |
| 集成 | 两 MCP 客户端隔离；advisory / strict 行为（`LEASE_REQUIRED`、`LEASE_HELD`、`[input_lease]` 日志） | P2 |
| 端到端（44.3） | §4 P1.5 的三条验收 | P1.5 |
| 回归 | 现有单 agent 流程在 `mode=off` 下零差异（`make test` + 手工冒烟） | 每阶段 |

## 7. 一致性检查

不变量（每个阶段合并前逐条核对）：

- **I1** 读路径永不因租约被阻塞或拒绝（后台通道工具、`lock_tab`、读类工具不在拒绝集合内）。
- **I2** 任一时刻至多一条有效租约；到期即失效；非持有者不能续租或释放。
- **I3** 租约不可用 = 无租约：MCP 面与 CLI 面降级行为一致（都是继续执行）。"不可用"仅指旧二进制（`-32602`）与连接不可达两种，鉴权失败不在其列（§3.7）。
- **I4** 租约不改变任何操作的 tab 定向；tab lock 不改变租约状态。
- **I5** server 重启 = 租约释放；持有者可通过 renew/status 感知。
- **I6** 强制默认关闭；拒绝集合完全等于 §2.3 枚举。
- **I7** 服务端单次阻塞不超过 `max_wait_s`（默认 30 秒），从结构上保证单次调用不会撞上常见的 MCP 客户端超时；更长的等待只能由驱动在客户端循环完成。

| 阶段 | I1 | I2 | I3 | I4 | I5 | I6 | I7 |
|------|----|----|----|----|----|----|----|
| P0 | 现状 | 不适用 | 现状 | 现状 | 不适用 | 无强制（满足） | 不适用 |
| P1 | 满足（无强制） | 满足 | 满足（工具与 CLI 同时交付） | 满足（租约与定向无交集） | 满足 | 满足（`mode=off` 默认） | 满足（`max_wait_s` 默认 30） |
| P1.5 | 满足 | 满足 | 满足（两个驱动实现同一降级规则） | 满足 | 满足（sso 脚本对 renew 失败 fail-closed） | 满足 | 满足（两个驱动都按 ≤30 秒循环） |
| P2 | 满足（拒绝集合不含读类） | 满足 | 满足 | 满足（lock 与 lease 分别按会话/全局管理，互不读写对方状态） | 满足 | 满足（advisory 先于 strict） | 满足 |

跨文档一致性：P2 合并前，DESIGN.md §3.1"lock 浏览器级全局"与 §4.2 仍是准确描述；P2 合并时同步改写（§8）——已随 P2-6 落实（P2-1～P2-4 的代码先于文档合并，其间 §3.1 / §4.2 短暂滞后于实现）。

## 8. 文档同步清单

| 文档 | P0 | P1 | P1.5 | P2 |
|------|----|----|------|----|
| docs/PRODUCT.md 工具清单 19→23、配置参考加 `input_lease` | | ✓ | | |
| docs/PRODUCT.md：`mode` 语义（off / advisory / strict） | | | | ✓ |
| docs/DESIGN.md：新增"前台租约"小节与 ADR（单一实现而非锁文件 daemon、TTL 必要性、拒绝集合定义） | | ✓ | | |
| docs/DESIGN.md §4.2：标记已加 mutex（B1 落地） | ✓ | | | |
| docs/DESIGN.md §3.1/§4.2：lock 改 per-session、扩展 lock 标 legacy、`lastTabID` 按会话 | | | | ✓ |
| docs/OPERATIONS.md §4：pgrep 约定替换为租约流程；排障加 `LEASE_HELD` / `LEASE_NOT_OWNER` / `LEASE_REQUIRED`、`[input_lease]` 日志、`lease release --force` | | ✓ | ✓ | ✓ |
| docs/OPERATIONS.md §5：B1 落地；B11/B12 状态更新，B4 标记关闭 | ✓ | ✓ | | ✓ |
| README 工具表与数量 | | ✓ | | |

## 9. 风险与未决问题

| # | 内容 | 处理 |
|---|------|------|
| R1 | strict 模式给人"绝对安全"的错觉 | §3.6 明确边界；文档与工具描述都写明只约束经 server 的工具 |
| R2 | sso 续期因租约错过一次，要等下一次 cron（≤30 分钟，另有 25 分钟防抖） | 已消除：`sso-watch.sh` 阈值已改为过期前 50 分钟触发（§3.5，2026-12-18 实施），错过一次后旧 token 仍撑到下一轮 |
| R3 | LLM agent 持有租约后忘记 release | TTL 兜底；skill 明确"序列结束即 release"；status 可见 |
| R4 | 44.3 server 升级窗口内新旧驱动并存 | P1 先于 P1.5 部署；旧驱动在 `mode=off` 下不受影响 |
| R5 | per-session lock 改变了"锁全局生效"这一现有认知 | 仅影响多客户端并发场景；单 agent 无感；DESIGN.md 同步 |
| R6 | 已加锁的 `navigate` 在"锁定 tab 恰为可见 tab 且他人持有租约"时会打断持有者 | 病态场景，记为已知限制（§3.6），不改分类 |
| R7 | 服务端长阻塞等待撞上 MCP 客户端超时，驱动把"被占"误判为"server 挂了" | 等待一律客户端循环、单次 ≤30 秒（§3.5） |
| R8 | strict 上线后，"CLI 持租约 + MCP 调 `switch_tab`"的混合流程被误拒 | §3.2 混合流程协议 + CLI `adopt`；P1.5 接入 skill 时即按此实现 |
| R9 | CLI 在 44.3 上找不到配置（不在 PATH、无默认配置文件） | 调用形式固定为全路径 + `-c`（§3.3）；P1-11 在 44.3 实测 |
| R10 | "收到 TAB_CLOSED 清锁"需要先重构全部命令发送点 | P2-1 作为独立纯重构任务先行，21 处调用点逐个迁移并有测试兜底 |
| OQ1 | 人工经 crossdesk 直接操作 44.3 时，租约是否应自动失效 | crossdesk 有"人工暂停"概念但未见可订阅事件；P3 调研 |
| OQ2 | 同一 tab 被两个会话同时 lock 后的合成操作交错 | 定向与独占正交所致，当前无此场景；出现时再评估"tab 级写互斥" |

## 10. 工作量

| 阶段 | 估算 | 备注 |
|------|------|------|
| P0 | 0.5 天 | 纯重构 + 测试 |
| P1 | 2 天 | 租约包与测试 0.5、工具与配置 0.5、CLI 1.5（含 `adopt`、命令期间自动续租、集成测试） |
| P1.5 | 0.5 天 | 两个驱动各几处改动 + 真实验证依赖下一次续期窗口 |
| P2 | 1.5 天 | 统一发送入口 1、per-session lock 1、强制钩子 0.5（advisory 观察期是日历时间，不计入） |
| P3 | 按需 | |

关键路径：P0 → P1 → P1.5 → P2（部署后以 advisory 观察 ≥1 周，再仅改配置切 strict）→ P3 按需。

## 11. 执行清单（Todo List）

任务 ID = `阶段-序号`（如 `P1-4`）。它与 §5.2（OPERATIONS.md）backlog 的 `B#` 编号是**两套体系**，不要混用：`B#` 表示"要做的事"，`P?-?` 表示"这次怎么做"。

执行约定（2026-12-18 定稿）：

- **一个 todo 一个 PR**。分支从最新的 master 拉出，命名 `todo/<任务ID>-<短名>`（如 `todo/P0-1-test-workflow`）；PR 以 squash 方式合并进 master，合并后删除分支、本地回 master pull，再开下一个。不在已合并分支上继续提交。
- **每个 todo 固定三步**：
  1. **开发**：子代理（magpie / `zhipu/glm-5.3-flash`）按任务描述实现并满足 DoD，在分支上提交。
  2. **审计**：另开一个子代理（magpie / `zhipu/glm-5.4`）审计该 PR 并直接修复，直到 PR 自洽——代码、测试、文档三者一致，`make lint && make test-race` 通过，§7 对应行的不变量逐条核对无问题。
  3. **合并**：编排者复核后 squash merge。
- **提交信息**沿用仓库现有前缀（`feat:` / `fix:` / `docs:` / `test:`），并带任务 ID，如 `feat: register input_lease tools (P1-4)`。
- **状态与文档随 PR 走**：每个 PR 必须同时包含该任务在 §11 的勾选（`[ ]` → `[x]`）和它在 §8 对应的文档更新；审计子代理把"文档是否与代码一致、勾选是否到位"列为必查项。合并即代表状态已更新。
- **非代码任务**（部署到 44.3、端到端验证、外部脚本与 skill 的修改）没有 GitHub PR：由编排者直接执行，同样要满足 DoD，勾选与文档在随后的第一个 PR 里补上。涉及运行中系统的步骤（替换 44.3 二进制并重启、改 AWS auth 脚本）执行前先确认没有正在进行的前台任务。
- **发布点**：P0、P1 结束时各发布一次二进制到 44.3（P1.5 依赖 P1 已部署）；P2 结束发布一次。
- **backlog 同步**：OPERATIONS.md §5.2 的 `B#` 状态随相关任务的 PR 一并更新。

### 11.0 总览

| ID | 任务 | 依赖 | 估算 |
|----|------|------|------|
| P0-1 | 新建 test workflow（push / PR 触发）与 `make test-race` | — | 0.5h |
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
| P1-8 | CLI `hermes-browser lease`（含 `adopt`、命令期间自动续租） | P1-4、P1-7 | 3.5h |
| P1-9 | CLI 集成测试 | P1-8 | 2h |
| P1-10 | 文档同步 | P1-9 | 1.5h |
| P1-11 | 合并、发布、部署 44.3 与冒烟 | P1-10 | 0.5h |
| P1.5-1 | 核实 #2：hb 客户端会话生命周期（**已完成**：会话绑定可用） | — | 已完成 |
| P1.5-2 | 核实 #1：sso-watch 续期提前量（**已完成**：阈值已改为过期前 50 分钟触发） | — | 已完成 |
| P1.5-3 | 改 `sso-443-authorize.py` | P1-11 | 1h |
| P1.5-3b | 驱动被终止时的收尾（P1.5-5(c) 派生，见 §11.3） | P1.5-3 | 已完成 |
| P1.5-4 | 改 skill `gemini-brainstorm-443` | P1-11 | 1h |
| P1.5-5 | 44.3 端到端验证 | P1.5-3、P1.5-4 | 1h |
| P1.5-6 | 文档：OPERATIONS §4 改写、holder 登记 | P1.5-5 | 0.5h |
| P2-1 | 统一发送入口 `sendCmd`，迁移全部 22 处调用（tools.go 21 + server.go 1） | P1.5 完成 | 2h |
| P2-2 | tab 状态按会话化 | P2-1 | 2h |
| P2-3 | 停止向扩展同步 lock；server 侧清锁；可见 tab 解析 | P2-2 | 1h |
| P2-4 | 强制钩子与四个调用点（含 `[input_lease]` 日志） | P2-2 | 1.5h |
| P2-5 | 隔离与强制模式测试 | P2-3、P2-4 | 2h |
| P2-6 | 文档：DESIGN 重写、backlog 关闭 | P2-5 | 1.5h |
| P2-7 | 合并、部署，44.3 切 advisory | P2-6 | 0.5h |
| P2-8 | 观察 ≥1 周 `[input_lease]` 日志来源 | P2-7、P2-8a | 日历时间 |
| P2-8a | 会话来源日志 `[session_origin]`（P2-8 的归因前置） | P2-7 | 1.5h |
| P2-9 | 切 strict 与回归冒烟 | P2-8 | 0.5h |
| P3-1 | `status --json` 接入监控 | P2-9 | 按需 |
| P3-2 | 占用超时 Telegram 通知 | P2-9 | 按需 |
| P3-3 | 调研 OQ1（人工接管） | — | 按需 |
| P3-4 | 评估 OQ2（同 tab 并发写） | — | 按需 |
| P3-5 | `[input_lease]` 行对方向控制符的转义（与 `[session_origin]` 相同） | — | 按需 |

### 11.1 P0 基线加固

- [x] **P0-1 新建 test workflow 与 `make test-race`**
  现状：`.github/workflows/ci.yml` 的工作流名是 `release`，**只在 release 发布时触发**，而且只做构建、打包、上传，不跑任何测试。所以不能把测试加进这个文件——加了也只在发版时跑。新建 `.github/workflows/test.yml`（`on: push` 与 `pull_request`），内容为 `go vet ./...` + `go test -race ./...`，Go 版本沿用 release 工作流里钉死的 `1.27.3`（安全原因，见提交 956893a）。`Makefile` 增加 `test-race` 目标；现有 `lint`（`go vet`）不动。
  DoD：向任务分支（`todo/P0-1-test-workflow`）推送后 test workflow 运行并通过；本地 `make test-race` 通过。
- [x] **P0-2 `Server` 状态加锁**
  `internal/mcp/server.go`：`Server` 增加 `mu sync.Mutex`；`lockedTabID`、`lastTabID` 保持字段名，但只经访问器读写：`lockedTab()`、`setLockedTab(id)`、`lastTab()`、`setLastTab(id)`，以及一个把"检查+赋值"包进同一临界区的 `withTabState(func(locked, last int) (int, int))`。
  DoD：`grep -n "\.lockedTabID\|\.lastTabID" internal/mcp/*.go` 只命中访问器内部的行。
- [x] **P0-3 替换裸访问**（已并入 P0-2 的 PR #3，无独立 PR）
  P0-2 的 DoD（grep 只命中访问器内部行）要求把全部 18 处裸访问一次替换完，所以这项工作随 PR #3 完成。原文还要求 `lock_tab` / `unlock_tab` / `new_tab` 三个 handler 的"读—判断—写"同处一个临界区——这对 `lock_tab` 与 `new_tab` 不可行：它们的检查与写入之间隔着一次扩展往返，要原子就只能持锁做 I/O（所有 handler 都会排在扩展延迟后面）。实际落地的口径：**纯内存的状态转换是原子的**（访问器 / `withTabState`）；跨 I/O 的"检查 → 往返 → 写入"保持原样，可能的交错（例如两个 `lock_tab` 并发时 server 记录的锁与扩展的锁不一致）是既有行为，由 P2-3"server 不再向扩展同步 lock"消除。
  DoD：`make build`、`make test` 通过；对外行为不变（PR #3 含 `tab_id=0` 的回归用例）。
- [x] **P0-4 会话身份助手**
  新增 `internal/mcp/session.go`：`func sessionID(ctx context.Context) string`，取 `server.ClientSessionFromContext(ctx)`，为 nil 时返回 `""`。
  DoD：带会话与不带会话两种 ctx 的单测（用 `server.NewInProcessSession` + `MCPServer().WithContext`）。
- [x] **P0-5 并发回归测试**
  新增 `internal/mcp/concurrency_test.go`：≥32 个 goroutine 混跑 `lock_tab`、`unlock_tab`、`new_tab`（命中 `TAB_LOCKED` 拒绝路径）与 `navigate` 句柄读取。
  DoD：`make test-race` 无 data race 报告。
- [x] **P0-6 文档同步**
  `docs/OPERATIONS.md` §5.1 加一行"B1 已落地"；`docs/DESIGN.md` §4.2 表格首行的风险描述改为"已加 mutex"。
  DoD：文档与代码一致。
- [x] **P0-7 合并、发布、部署**
  PR 合并 → `make build` → 把二进制替换到 44.3 的 `/root/Apps/hermes-browser/hermes-browser`（先备份旧文件）→ `ssh crossdesk 'systemctl restart hermes-browser'`（系统级单元，不是 user 单元；详见 OPERATIONS.md §1）。重启会让扩展进入 1–30 秒的重连窗口，避开 Gemini 写序列和 AWS 续期窗口执行。
  DoD：44.3 上二进制的 sha256 与本地构建产物一致（OPERATIONS.md §2）；`/health` 返回 `extension_connected: true`；现有 Gemini 流程冒烟一次无差异。
  执行记录（2026-12-18，编排者直接执行）：44.3 已部署 master `74f8851` 的构建，sha256 `0b9443bc…` 与本地一致；服务 active，扩展 2 秒重连；旧二进制备份为 `/root/Apps/hermes-browser/hermes-browser.bak-20261218`。冒烟做的是读路径（`list_tabs` → `lock_tab` Gemini → 后台 `get_content` → `unlock_tab`），无差异；完整的头脑风暴流程冒烟放在 P1-11 与 P1.5-4（它们本就要求）。

### 11.2 P1 租约核心

- [x] **P1-1 配置段 `input_lease`**
  `internal/config/config.go`：新增 `InputLeaseConfig{DefaultTTLSecs, MaxTTLSecs, MaxWaitSecs int; Mode string}` 挂到 `Config`；`DefaultConfig` 给 120 / 600 / 30 / `off`（`max_wait_s` 默认 30 是不变量 I7 的落点）；`applyEnvOverrides` 支持 `HB_INPUT_LEASE_DEFAULT_TTL_S`、`HB_INPUT_LEASE_MAX_TTL_S`、`HB_INPUT_LEASE_MAX_WAIT_S`、`HB_INPUT_LEASE_MODE`；`Load` 校验 `Mode ∈ {off, advisory, strict}`，非法值返回错误。
  DoD：`config_test.go` 覆盖默认值、环境变量、非法 mode。
- [x] **P1-2 `internal/lease` 状态机**
  新增 `internal/lease/lease.go`：`Lease{ID, Holder, Purpose, OwnerSession, AcquiredAt, ExpiresAt}`；`Manager` 持有 `mu`、当前租约、可注入的 `Options{DefaultTTL, MaxTTL, MaxWait, Now, NewTimer}`。**`Now` 与 `NewTimer` 必须描述同一个时钟**（`Manager` 用 `Now` 判定截止、用 `NewTimer` 睡眠）：假时钟要配假定时器，只冻结 `Now` 而用真实定时器会让等待永远不超时；测试用 `fakeClock`（`fakeclock_test.go`）两者一起注入。
  方法：`Acquire(ctx, holder, purpose, session, ttl, wait)`、`Renew(ctx, leaseID, session, ttl)`、`Release(leaseID, session)`、`Status(callerSession)`。
  要点：
  - 鉴权只有一个入口 `isOwner(leaseID, session)`：给了 `leaseID` 按 token 常量时间比对（给了就以它为准），否则按会话比对。
  - TTL 钳制到 `[10, max]`，`wait` 钳制到 `[0, max_wait]`；`Options` 的非正值（含零值 `Options`）回退到默认值，上界按 duration 精确比较（`MaxWait: 300ms` 不会被截成 0）。
  - **惰性清理，不起后台 sweeper**：每次访问时判断是否过期。等待方用广播 channel + 定时器，在 `min(wait 截止, 当前租约过期时刻)` 被唤醒后重试，这样租约提前过期不会让等待方白等。等待不持锁；定时器在租约释放、超时、`ctx` 取消三条返回路径上都被 `Stop`。
  - 同一持有者重复 `Acquire` 幂等：按会话识别为同一持有者时视为续租，返回同一个 `Lease.ID`。
  - 错误类型 `ErrHeld`（携带当前持有者信息，不含 `lease_id`）与 `ErrNotOwner`；返回给调用方的 `*Lease` 一律是副本；`ctx` 已取消时 `Acquire` 直接返回 `ctx.Err()`，不占用租约。
  DoD：`go vet` 通过；包不依赖 `internal/mcp` 与 `internal/ws`。
  审计记录（2026-12-18）：修复三处——首次取得时返回的是内部指针而非副本、已取消的 `ctx` 仍会占用租约、亚秒级 `MaxWait` / `MaxTTL` 被截断为 0；新增 `Options.NewTimer` 解决可测试性缺口，并补上两条等待用例、并发压力测试与 18 项变异验证（全部被杀）。
- [x] **P1-3 租约单元测试**
  **扩展** `internal/lease/lease_test.go`（不是从零新增：P1-2 及其审计已放入冒烟、等待超时 / 过期唤醒 / 释放唤醒 / `ctx` 取消、钳制与临界点、错误类型、鉴权路径、并发压力等用例，假时钟在 `fakeclock_test.go`）。逐项核对下面的清单，缺的补齐，已有的不必重写：
  用注入时钟覆盖：取得 / 续租推迟过期 / 过期后他人可取得 / 非持有者续租与释放被拒 / 持有者 release 唤醒等待方 / 租约提前过期时等待方在过期时刻即被唤醒 / `wait` 超时返回持有者信息 / 重复 acquire 幂等 / TTL 与 wait 钳制 / token 与会话两种鉴权。
  DoD：全部通过；≥64 个 goroutine 并发 `Acquire` 时恰好一个成功（`-race`）。
  覆盖对照（语义 → 用例名，新增用例加 ★）：取得（空闲时成功、字段正确）→ `TestAcquireIdleSetsAllFields`★ + `TestSmoke`；续租推迟过期（ID 与登记信息不变、过期时刻 = now+ttl、越过原过期时刻仍有效）→ `TestRenewPushesExpiryKeepsIdentity`★ + `TestSmoke`；过期后他人可取得（惰性；下一次访问判定，每个入口各自作为过期后的第一次访问）→ `TestExpiredLeaseTakenByNextCaller`★ + `TestStatusExpiresInSecsAtBoundary` + `TestAcquireWaitWakesOnLeaseExpiry`；非持有者续租/释放被拒 → `TestErrorTypes` + `TestAuthPaths`；release 唤醒等待方 → `TestAcquireWaitWakesOnReleaseAndStopsTimer` + `TestAcquireWaitWakesOnReleaseInsideSnapshotWindow`；租约提前过期时等待方在过期时刻被唤醒 → `TestAcquireWaitWakesOnLeaseExpiry`；`wait` 超时返回持有者信息 → `TestAcquireWaitTimeoutReportsHolder`；重复 acquire 幂等（同 ID、过期后移）→ `TestAuthPaths`；TTL/wait 钳制 → `TestClampTTL` + `TestClampWait`；token/会话两种鉴权（空会话永不相等）→ `TestAuthPaths`；无人持有 renew/release → `TestErrorTypes` + `TestExpiredLeaseTakenByNextCaller`★（从未持有）；Status（任何会话可读、owner_is_caller 相反、无人持有时零值）→ `TestAuthPaths` + `TestStatusExpiresInSecsAtBoundary`；并发恰好一个成功（64 goroutine，`-race`）→ `TestConcurrentAcquireExactlyOneWins`。
  审计记录（2026-12-18）：变异验证（仓库外副本，`go test -race`）在原提交上发现三个存活变异——`Renew`、`Release` 各自作为过期后的第一次访问时去掉惰性清理（原用例先调 `Status` 完成清理，二者只见过已清空的 Manager）、`Renew` 忽略 `ttl` 参数（原只有真实时钟下的相对断言）。修复：`TestExpiredLeaseTakenByNextCaller` 改为每个入口（`Status`、`Renew`、`Release` 各两种调用方，`Acquire` 两种）分别作为过期后第一次访问的子测试；新增 `TestRenewPushesExpiryKeepsIdentity`；`TestAuthPaths` 补"任何会话可读"与无人持有时的零值。修复后 18 项定向变异（含 `expireLocked` 空操作、`Acquire` 不设置 Purpose / OwnerSession、过期后旧持有者续租）与 P1-2 的 18 项变异全部被杀；去掉 `Acquire` 的互斥锁时 64 goroutine 用例报 `DATA RACE`。
- [x] **P1-4 注册 4 个 MCP 工具与 handler**
  `internal/mcp/lease_tools.go`（工具定义与 handler；`registerTools` 在 `server.go`）：定义 `input_lease_acquire`（`holder` 必填、`purpose`、`ttl_s`、`wait_s`）、`input_lease_renew`（`ttl_s`、`lease_id`）、`input_lease_release`（`lease_id`）、`input_lease_status`，并在 `registerTools` 注册；`Server` 增加 `leases *lease.Manager` 与时钟 `now`，`NewServer` 用配置构造（Manager 与工具读同一个时钟）。
  错误文本固定为 `Error [LEASE_HELD]: holder=<h> purpose=<p> expires_in_s=<n>` 与 `Error [LEASE_NOT_OWNER]: …`。
  DoD：4 个工具不向扩展发任何 WS 命令（扩展断连时仍可用）。
  审计记录（2026-12-18）：原实现用 `args["x"].(float64)` 式的断言取参，类型不对的参数被静默当成"没传"——`ttl_s: "60"` 落到默认 TTL，`wait_s: "5"` 把阻塞调用变成立即返回 `LEASE_HELD`，类型错误的 `lease_id` 让持有者自己的 renew / release 悄悄改走会话鉴权（§3.2 要求给了 `lease_id` 就只按 token 校验），`holder: 42` 报成"holder 为空"。另外 `int(1e308)` 是未定义结果的转换：amd64 生成 `CVTTSD2SI`，实测溢出为最小 int（落到默认 TTL），arm64 生成的是饱和的 `FCVTZSD`（会落到最大值），行为随平台而变；`expires_in_s` 用墙上时钟算，与 Manager 的时钟是两个来源。修复：handler 逐参数校验类型（mcp-go 的 schema 校验是可选项，本服务未启用），类型不对返回 `Error: <参数> must be …`；秒数先四舍五入到整秒再饱和到 int32，区间钳制仍由 `internal/lease` 完成；`holder` 去首尾空白；`Server.now` 是 Manager 与工具共用的时钟。补测试：完整输出字符串的契约用例（冻结时钟，`lease_id` 以 32 位 hex 模式代入）、异常输入与数值边界、单次阻塞上限（`max_wait_s=1` 时 `wait_s=100` 约 1 秒返回）、带假扩展的"零 WS 帧"用例（含对照）；40 项变异（仓库外副本，`go test -race`）全部被杀。
- [x] **P1-5 更新既有工具测试**（已并入 P1-4 的 PR，无独立 PR）
  `internal/mcp/server_test.go`：`TestAllToolsRegistered` 的名单 19 → 23；**`TestToolNamesMatchWSMethods` 会因为租约工具没有 WS 方法而失败**——增加 `serverLocalTools` 集合（4 个租约工具）并在断言中排除；`TestToolDescriptions`、`TestToolRequiredParams`、`TestToolOptionalParams`、`TestToolHandlerExists` 覆盖新工具。
  并入原因：注册新工具会立刻打红既有测试，PR 不能带红测试，所以随 P1-4 一起改绿。
  DoD：`make test` 全绿。
  审计记录（2026-12-18）：`TestToolRequiredParams` 原先只断言"列出的参数存在且 `Required` 非空"，没有断言 `holder` 确实在 `Required` 里，也没覆盖 renew / release。现改为 `Required` 与清单精确相等；`TestToolOptionalParams` 断言可选参数不在 `Required` 中且带类型；新增 `TestInputLeaseToolSchema`（四个工具的参数名、JSON 类型、必填集合与 handler 已挂载）和 `TestServerLocalToolsAreTheLeaseTools`（排除集恰好是四个已注册的租约工具，防止以后有工具被悄悄排除在 WS 方法检查之外）；`TestInputLeaseToolDescriptions` 钉住描述必须说明的内容与不得出现的措辞（不得声称强制）。
- [x] **P1-6 handler 双会话单测**
  用 `server.NewInProcessSession("A", nil)` / `("B", nil)` + `WithContext` 构造两个会话的 ctx。用例：A 取得 → B 取得（wait=0）得 `LEASE_HELD` → B 续租、释放均得 `LEASE_NOT_OWNER` → A 释放 → B 取得成功；`status` 的 `owner_is_caller` 在 A、B 两会话下相反；带 `lease_id` 的调用在任意会话下都按 token 判定。
  覆盖对照（场景→用例；引号内是用例里的断言标签，每条都断言完整输出文本）：①②③⑤⑥ 在 `TestInputLeaseToolContract`（`internal/mcp/lease_tools_contract_test.go`）——① A 取得："acquire (ttl_s=300)"；② B（wait=0）得 `LEASE_HELD`："blocked acquire"＋"blocked acquire (wait_s=0)"，另加 "blocked acquire under the holder's own name"（holder 名只是登记信息，另一个会话用同名申请照样 `LEASE_HELD`，§3.2）；③ B 续租、释放被拒且 A 的租约不受影响："renew by another session"＋"release by another session"，随后的 "status after the rejected calls" 钉住 holder、purpose、`expires_in_s=300`（剩余时间）与 `owner_is_caller=true`，"renew by token" 用同一个 lease_id 续租成功＝租约未变未过期；⑤ "status by holder" 与 "status by another session" 共用同一前缀＝其余字段相同，只有 `owner_is_caller` 相反；⑥ 持有者带错误 token 被拒："renew with a wrong token, sent by the owner"＋"release with a wrong token, sent by the owner"；他人带正确 token 成功："renew by token"，release 侧是 `TestInputLeaseHandoverIssuesNewToken` 里的 "release with B's token from A"。④ A 释放后 B 取得成功且新 lease_id≠旧 → `TestInputLeaseHandoverIssuesNewToken`；⑦ 无会话身份取得后 `owner_is_caller=false`、按会话续/放被拒、必须带 token → `TestInputLeaseSessionlessLeaseRequiresToken`（"status without a session"；"renew by session A"/"release by session A"/"renew without any session"/"release without any session"；"renew by token from A"/"release by token from B"）。新增的两个用例在 `internal/mcp/lease_tools_session_test.go`。
  审计记录（2026-12-18）：变异验证（仓库外副本，`go test -race`，handler 用例与全量各跑一遍）在原提交上发现两个存活变异——`Release` 对"持有者会话＋错误 token"放行（全仓库都没有 release 侧的"持有者带错误 token 被拒"，⑥只钉了 renew）；`Acquire` 按 holder 名而非会话识别重复取得（§3.2：holder 不参与鉴权；handler 用例杀不掉，只有 `internal/lease` 的 `TestAuthPaths` 杀掉）。修复：`TestInputLeaseToolContract` 补 "release with a wrong token, sent by the owner" 与 "blocked acquire under the holder's own name"；`TestInputLeaseSessionlessLeaseRequiresToken` 补 "release without any session"（原注释与场景 ⑦ 都说"续/放"，却只断言了续）；`TestInputLeaseHandoverIssuesNewToken` 补 "release with B's token from A"；`internal/lease` 的 `TestAuthPaths` 同步补 "release with a wrong token despite the right session"（单元层同样只钉了 renew）。修复后 24 项定向变异（`internal/lease/lease.go` 的 `isOwner` / `newToken` / `Acquire` / `Renew` / `Release` / `Status` 与 handler 接线）22 项被杀，存活的两项是等价变异体（`isOwner` 的空会话守卫 `session == "" || l.OwnerSession == ""` 只删其中一个子句时，谓词对所有输入不变）；P1-4 的 39 项 handler 变异仍全部被杀；`internal/lease` 的变异清单补上按入口、按方向拆开的 13 项鉴权变异后共 38 项，全部被杀。三项必查变异的杀手：去掉 `isOwner` 空会话守卫 → `TestInputLeaseSessionlessLeaseRequiresToken`＋`TestInputLeaseToolContract`；`newToken` 返回常量（交接后复用旧 lease_id）→ handler 层只有 `TestInputLeaseHandoverIssuesNewToken`；非持有者 `Release` 实际生效（含"仍报 `LEASE_NOT_OWNER` 但把租约释放了"）→ `TestInputLeaseToolContract`＋`TestInputLeaseSessionlessLeaseRequiresToken`。`go test -race -count=10 -run InputLease ./internal/mcp/` 无闪烁。
  DoD：全部通过。
- [x] **P1-7 配置加载拆分 `LoadFrom`**
  现状（P1-7 已拆分）：`config.Load()` 原先把路径查找与 `flag.Parse()` 混在一起，会把子命令 `lease` 当成位置参数并停止解析，其后的 `--holder` 等无法被 server 的 flag 集识别。已拆出 `LoadFrom(path string) (*Config, error)`（不解析命令行；`path == ""` 表示没有配置文件）与 `ResolveConfigPath(explicit string) (string, error)`；`findConfigPath()` 已删除，`flag.` 只留在 `Load()` 内，`Load()` 改为调用它们，对外行为只多出下述一处变化。
  DoD：`config_test.go` 既有用例不变且通过；`hermes-browser -c x.yaml lease …` 与 `hermes-browser lease -c x.yaml …` 两种写法都可用（在 P1-8 验证）。
  行为变化：`ResolveConfigPath` 返回 `(string, error)`。显式 `-c` 与环境变量 `HERMES_BROWSER_CONFIG` 是"明确要求"的两级：路径不存在（含悬空符号链接）报 `config file not found: <path>`，存在但不是普通文件（目录、FIFO 等）报 `config path is not a regular file: <path>`，其它 stat 错误（如路径分量不是目录、无权限）报 `checking config file <path>: …`；server 启动即以退出码 1 退出（stderr 为 `Failed to load config: …`）。原行为：`-c` 不存在时静默用默认值（不再查环境变量与约定路径）；环境变量不存在时静默跳过、继续查约定路径；指向目录时要到读文件那一步才报 `reading config file …`；FIFO 等特殊文件照读。不变的部分：`./config.yaml` 与 `~/.hermes-browser/config.yaml` 两级找不到仍是"没有配置，用默认值"（返回 `"", nil`）；`HERMES_BROWSER_CONFIG` 设为空串仍视同未设置；符号链接按指向判定；加载顺序（默认值 → 文件 → `HB_*` 覆盖 → 校验 → `ReadLimit` 补默认 → token 解析）与读文件 / 解析错误的包装文本与原来一致。
  审计记录（2026-12-19）：变异验证（仓库外副本，`go test -race`，CI 同版 go1.27.3；`internal/config/config.go` 22 项变异）在原提交上发现 11 项存活——三级优先级顺序都没有钉住（环境变量先于 `-c`、当前目录先于环境变量、家目录先于当前目录；最后一种只在开发者真实 HOME 下有 config.yaml 时才会被杀，否则结果取决于机器），`LoadFrom` 不解析 token、读文件 / 解析错误去掉包装、环境变量先于文件、文件里的 `read_limit` 被默认值覆盖，以及 `Load()` 自身的接线：丢弃解析出的路径、吞掉 `ResolveConfigPath` 的错误、丢掉 `-c` 的值（`TestLoadLegacyConfigWithoutInputLease` 断言的值全部可以由默认值加环境变量给出，`Load()` 完全不读文件也能通过）。必查变异"显式不存在 → 静默回退"在原提交上已被 `TestResolveConfigPathExplicit` 的 "missing file is an error naming the path" 杀掉。修复（只增用例）：`TestResolveConfigPathPrecedence`（三级顺序，空环境变量视同未设置）、`TestResolveConfigPathSymlinks`（指向普通文件 / 悬空 / 指向目录）、`TestLoadFromFileErrors`（两种错误包装文本与 `%w`）、`TestLoadFromEnvOverridesFile`（环境变量覆盖文件，文件里的 `read_limit` 保留）、`TestLoadFromRepeatable`（同一进程连调三次，各自返回独立的 `Config` 且 token 已解析；`Load()` 第二次调用会因重复注册 `-c` 而 panic）、`TestLoadWiring`（在子进程里跑真正的 `Load()`：`-c`、环境变量、`-c` 不存在报错、无配置时生成 token；子进程改写 `os.Args`，因为 go test 自身的 flag 解析会先于任何用例拒绝未知的 `-c`）。修复后 22 项变异全部被杀。另加 `TestMain` 把 HOME 指到临时目录：原用例靠"设了 `HB_TOKEN`"避免生成 `~/.hermes-browser/.token`，变异去掉环境变量覆盖后测试会写进开发者的真实家目录（本次实测）。`TestLoadLegacyConfigWithoutInputLease` 只改了注释（原注释提到已删除的 `findConfigPath`），既有用例的断言未动。真实二进制对照（master 与本分支各构建一份，临时 HOME 与 cwd，同一组场景）：`-c` 不存在、悬空链接、环境变量不存在三项在 master 上静默按默认值启动，本分支退出码 1 并在 stderr 给出路径；FIFO 在 master 上阻塞在读、本分支报错；目录两边都是退出码 1（文本不同）；合法文件、符号链接、坏 YAML、无参数、约定路径命中与三级顺序两边一致；`-c configs/deploy.yaml` 能启动并响应 `/health`。`go test -count>1` 全包重跑仍会因 `Load()` 重复注册 flag 而 panic——master 上同样如此，用 `-run` 排除该用例即可（新用例 `-count=10 -shuffle=on` 无闪烁）。
- [x] **P1-8 CLI `hermes-browser lease`**
  新增 `internal/cli`（`args.go` 分发与解析、`client.go` MCP 会话与结果解析、`classify.go` 降级分类、`token.go` token 文件、`lease.go` 子命令、`exec.go` 自动续租）；`cmd/server/main.go` 在调用 `config.Load()` **之前**用 `cli.SplitLeaseArgs(os.Args[1:])` 识别 `lease` 子命令（允许前面带全局 `-c/--config` 及其值，`-c=x.yaml`、`--config x.yaml` 两种写法都可用；其余任何参数——含无参数与 `--help`——照旧走 server 启动路径），命中则交给 CLI 的独立 `FlagSet`（`-c/--config`、`--holder`、`--purpose`、`--ttl`、`--wait`、`--lease-id`、`--force`、`--json`，`--` 之后为要执行的命令；`lease --help` 与每个子命令的 `--help` 可用）。
  实现要点：
  - MCP 客户端用 `client.NewStreamableHttpClient`（已在依赖内，不新增）；地址由 `server.http.bind` 推导（`0.0.0.0` / `[::]` / 空 host → `127.0.0.1`，路径 `/mcp`，非法 bind 在拨号前报错），token 用 `cfg.GetHTTPToken()`；每条命令 initialize → 调用 → 关闭会话（`exec` 的会话在命令结束后同样关闭）。Bearer 凭证经自定义 `http.Client` 的 RoundTripper（`bearerTransport`）注入，覆盖**所有**请求——包括 mcp-go `Close()` 自己组装的会话终止 DELETE（`WithHTTPHeaders` 不覆盖那个 DELETE，不带凭证的 DELETE 会被鉴权中间件 401，server 端会话永不回收；见 OPERATIONS §5.2 B14）。`bind` 为空时报错"HTTP bind not configured"。配置用 `ResolveConfigPath` + `LoadFrom` 加载（`-c` 指向不存在的文件会报错，P1-7 语义）。
  - 子命令：`status`（`--json` 原样输出，否则人类可读）；`acquire`（成功写 token 文件；被占 → stderr 原文 + 75，不写）；`adopt`（用扩展后的 `input_lease_status` 的 `lease_id` 参数无副作用校验 token 是当前租约且 holder 相符，通过才写 token 文件；**不用 renew 校验**——那会把租期改短）；`exec`（依次用 `--lease-id`、holder 的 token 文件尝试续租，都得不到租约再 acquire——`--wait` 默认 0；`LEASE_NOT_OWNER` 时只删除**来自文件**的那个 token，显式 `--lease-id` 失效不动 token 文件；验证通过的 token 写入 holder 的 token 文件，供之后的 `release --holder`；被占 → 75 且不执行；成功后执行 CMD，期间每 `expires_in_s/3`（下限 1 秒）续租一次，续租失败不杀命令、结束后向 stderr 报告——同一失败连续出现只报一次并带次数，续租得到 `LEASE_NOT_OWNER` 即停止续租（token 永久失效），命令结束时在途的续租请求被取消、不拖延退出码；**不释放**）；`release`（`--lease-id` 或 holder 的 token 文件；没有可用 token 时先用 `input_lease_status` 探测一次，旧二进制/不可达 → 降级成功，否则报"no saved token"退出 1；成功与 `LEASE_NOT_OWNER` 都清掉失效的 token 文件）。`--force` 的语义（编排者已定）：先 `status` 取得当前 holder，再读本机该 holder 的 token 文件释放——依赖 CLI 与 server 同用户；会话绑定租约无本地 token 时提示"该租约无本地 token，无法强制释放，将在 N 秒后过期"并退出 1（holder 名不符合 `[A-Za-z0-9_-]+`、不可能有 token 文件时同理，提示指名该 holder）；无人持有 → "nothing to release" 退出 0；`LEASE_NOT_OWNER` 同样清掉失效 token 并退出 1；`--json` 输出工具原始 JSON。
  - 退出码：成功 0；被占 75（`EX_TEMPFAIL`）且不执行命令；`exec` 其他情况取命令自身的退出码（信号终止按 128+信号号，无法启动为 127）；`adopt` 校验失败 → 1；`release` 无 token 可用 → 1。
  - token 文件 `~/.hermes-browser/lease/<holder>.token`，内容为 `lease_id`，文件 0600、目录 0700——每次写入都强制（已存在且权限过宽的目录/文件会被收紧），写入经临时文件 + rename，并发读者不会读到半截文件；`holder` 只允许 `[A-Za-z0-9_-]+`。
  - 降级仅限两种情况（`classify` 纯函数，按真实 mcp-go 客户端错误形态单测）：`-32602`（`tool '…' not found`，对端是旧二进制）和连接层不可达（拨号失败）。判定落在**每一处** `input_lease_*` 调用上（不只建会话时）。此时 stderr 打 `WARN: input lease unavailable, proceeding without lease` 与原因行，`exec` 照常运行命令（退出码取命令的），其余子命令直接成功退出。鉴权失败（401/403）与其它错误（含其他 `-32602`、`-32601`、超时、5xx、404）**不降级**——那是配置问题，应当暴露，退出码 1。
  - 对 `internal/lease` 与 `internal/mcp` 的扩展：`Manager` 新增只读查询 `StatusFor(leaseID, callerSession) Status`——快照与 `OwnerIsCaller`（单一鉴权入口 `isOwner(current, leaseID, session)`）在同一临界区内计算，`Status(callerSession)` 等价于 `StatusFor("", callerSession)`，既有行为不变；`input_lease_status` 的 handler 改用它，mcp 层不再另存"最近一次成功变更的租约 ID"的影子状态（那份状态与状态机内部变更之间有微秒级误判窗口，且惰性过期不会经过 handler，已删除）。JSON 字段不变。
  - 配置：44.3 上二进制不在 PATH，也没有 `~/.hermes-browser/config.yaml`，所以调用形式固定为全路径加 `-c`（§3.3）。CLI 与 server 须同用户运行；不同用户时用 `-c` 指向同一配置文件。
  DoD：`make build` 产出同一个二进制，`./hermes-browser lease --help` 可用，`./hermes-browser`（无参数）行为不变；`make lint`、`make test-race` 通过；`internal/lease` 只新增只读查询 `StatusFor`，既有 38 项变异仍全部被杀。真实二进制冒烟（临时 HOME、空闲端口）：status → acquire → status → exec → release → 被占的 exec 得 75，两种 `-c` 写法均验证（见任务报告）。
  审计记录（2026-12-19）：在原提交上用真实 mcp-go server + 真实客户端（经 `Run()` 全路径，不替换会话）复现出两个必修问题——① **旧二进制降级从未生效**：降级判定只在建会话时做，而旧二进制的 `initialize` 正常、`-32602` 出在 `input_lease_*` 调用上，所以对旧二进制每个子命令都退出 1、`exec` 不执行命令（实测 stderr：`lease: invalid params: tool 'input_lease_status' not found: tool not found`），违反 §3.7 / I3；原测试只对 `classify` 函数和桩会话做了断言，没有一条驱动真实路径。② **MCP 会话泄漏**：`Close()` 的 DELETE 不带 Bearer（mcp-go v0.53.0 `StreamableHTTP.Close` 只带会话头），被鉴权中间件 401，server 端不回收（本服务未配 `WithSessionIdleTTL`），且 `runExec` 根本没有关闭会话——实测 6 次调用后 server 上残留 6 个会话（generated=6 / terminated=0），`lease exec` 每条 xdotool 命令调用一次，会话随 server 进程生命周期线性增长。另按编排者要求：③ mcp 层为 `status(lease_id)` 维护的影子状态（`leaseMu` / `leaseTokenID` / `recordLeaseToken` / `leaseTokenMatches`）与状态机内部变更有微秒级误判窗口，已用 `internal/lease.StatusFor`（同一临界区计算 `OwnerIsCaller`）替换并删除。修复：`leaseUnavailable` 在每个租约工具调用点给降级结论，`release` 无 token 时先探测；`bearerTransport`（经 `WithHTTPBasicClient`）让凭证出现在所有请求上，`runExec` 补 `defer sess.Close()`，续租调用带 ctx、命令结束时在途请求被取消；`--lease-id` 显式失效不再误删 holder 的有效 token（候选顺序 `--lease-id` → token 文件 → acquire）；续租遇 `LEASE_NOT_OWNER` 即停、重复失败合并报告；`release --force` 在 `LEASE_NOT_OWNER` 时清掉失效 token 并支持 `--json`；token 文件原子写入并强制 0600/0700。新增测试：`internal/lease/status_for_test.go`（`TestStatusForTokenIsAuthoritative`、`TestStatusForSessionlessLease`、`TestStatusForTracksEveryStateChange`、`TestStatusForAgreesWithRenewAndRelease`、`TestStatusForDecidesOnTheSnapshotItReports`、`TestStatusForConsistentUnderConcurrentHandover`）；`internal/mcp`：`TestInputLeaseStatusConsistentUnderConcurrentHandover`；`internal/cli/e2e_test.go`（真实 server 全路径：`TestE2EOldBinaryDegrades`、`…AuthFailure/Forbidden/Unreachable/HTTPTimeout/ServerError…`、`TestE2ESessionsAreTerminated`（6 次调用 generated=6 / terminated=6 / live=0，每个 DELETE 带 Bearer 且 200）、`TestE2EDeleteWithoutCredentialIsRejected`（修复前形态：DELETE 401、live=1））、`classify_real_test.go`、`client_test.go`、`exec_test.go`、`release_test.go`。变异验证（仓库外副本，`go test -race`）：`internal/lease` 43 项全部被杀（原 38 项中 M22/M36/M37 按新语义指向 `StatusFor`，等价调整；新增 M39"StatusFor 忽略 leaseID"、M40"去掉锁"、M41"错 token 回退会话"、M42"快照与判定分两个临界区"、M43"Status 丢会话"）；handler 层 `mutate_lease_tools` 42 项全部被杀（M26 同步指向 `StatusFor`，新增 M41/M42 status handler 丢弃/对调 token 与会话），M40/M42 在 `--handler` 模式下也被 `TestInputLeaseStatusConsistentUnderConcurrentHandover` 杀掉；CLI 41 项全部被杀（续租 goroutine 被占仍执行命令、adopt 改用 renew、`--force` 不看 status、降级放宽到所有 -32602 与 -32601、`SplitLeaseArgs` 吞掉 `lease` 之前的未知 flag 与 `--` 之后的 `lease`、凭证漏掉 DELETE（即修复前的客户端形态）、每个租约调用点不给降级结论等）。真实二进制（分支与 master 各构建一份，临时 HOME、空闲端口、经记录型反向代理）：非 lease 启动路径 8 种调用 master 与分支输出/退出码一致；两种 `-c` 写法（另含 `--config=`、`--config`）均可用；退出码 0/1/75/7/143/127/137 实测；server 停掉后 WARN + 原因 + 退出 0；token 不符（401）退出 1 且不执行命令；经代理 32 个请求全部带 Bearer，8 次调用 8 个 DELETE 全部 200，8 个会话全部终止；`e2e_lease_tools.py` 21 项通过。`internal/cli` 的 HOME 隔离与 `config` 包一致（`withTempHome`），真实家目录全程未生成 `~/.hermes-browser`。
- [x] **P1-9 CLI 集成测试**
  新增 `internal/cli/lease_test.go`，进程内起真实 MCP HTTP server：A `acquire` → B `exec --wait 0 -- touch marker` 退出 75 且 marker 不存在 → A `release` → B `exec` 成功且 marker 存在 → `release --force` 可释放他人租约 → `status --json` 字段齐全 → `adopt`：用另一会话经 MCP 取得 `lease_id` 后 `adopt` 成功、随后的 `exec` 能续租，错误的 `lease_id` 退出 1 → `exec` 运行一条耗时超过一个 TTL 的命令，结束后 `status` 显示租约未过期 → 对"返回 `-32602`"的桩降级执行，对"返回 401"的桩不降级 → P1-7 的两种 `-c` 写法。
  DoD：全部通过（`-race`）。
  执行记录（2026-12-19）：新增 `internal/cli/lease_test.go`（审计后 16 个测试函数，原 9 个；全部走真实传输——进程内 `mcp.NewServer` + `NewStreamableHTTPServer` + 鉴权中间件 + 含真实 token 的临时配置 + 临时 HOME，经 `cli.Run` 全路径，不替换 `openSessionFunc`，复用 e2e_test.go 的 `newE2EServer`/`runCLI` 辅助）：① `TestLeaseCLIAcquireBlocksExecUntilRelease`（A acquire → B `exec --wait 0 -- touch marker` 退出 75、marker 不存在、无 token 文件 → A release 并清文件 → B exec 成功、marker 存在并保存 token）；② `TestLeaseCLIReleaseForce`（`--force` 经本机 token 文件释放**他人**的租约；会话绑定租约——mcp-go 客户端取得、本机无 token——明确提示剩余秒数并以 1 退出，租约不受影响）；③ `TestLeaseCLIStatusJSONFields`（空闲与持有两种状态下 `--json` 恰好六个字段、held 态 `acquired_at` 为 RFC3339、人类可读输出可用）；④ `TestLeaseCLIAdoptMixedFlow` + `TestLeaseCLIAdoptFromAnotherHome` + `TestLeaseCLIAdoptRejectsBadTokenAndHolder`（adopt 成功两条路径 + 随后 `exec` 能续租（退出 0 即证明：租约由 agent 会话持有，adopted token 若无效 exec 只能 acquire 而被拒 75）+ 错误 `lease_id` 与不匹配 holder 各退出 1 且不写 token 文件）；⑤ `TestLeaseCLIExecRenewsBeyondOneTTL`（`exec --ttl 10 -- sleep 14`，约 14 秒；服务端请求日志里 `input_lease_renew` 恰好 5 次——命令开始前 1 次 + 命令期间 4 次（每 3 秒 = TTL/3；第 4 次在 12 秒、第 5 次要到 15 秒，所以次数是确定的而不是赛跑）；结束后 status 仍 held、`acquired_at` 不变、`0 < expires_in_s ≤ 10`；stderr 无续租失败；`-short` 跳过）；⑥ 降级两条路径已由 e2e_test.go 的**真实**版本覆盖——`TestE2EOldBinaryDegrades`（降级时执行命令、退出码取命令的 7）与 `TestE2EAuthFailureDoesNotDegrade`（401 不执行且退出 1）——本任务未重复编写；⑦ `TestLeaseCLIBinaryAcceptsBothConfigFlagForms`（`go build` 构建真实二进制到 `t.TempDir()`，以子进程对进程内 server 跑 `lease status`：`-c CFG lease status`、`-c=CFG lease status`、`--config CFG lease status`、`--config=CFG lease status`、`lease -c CFG status`、`lease --config=CFG status` 六种写法均退出 0、stderr 为空、stdout 一致且为空闲态渲染；二进制 30 秒内不自行退出（即走进了 server 启动路径）直接判失败；再经 `main.go` 验证退出码 0 / 75 / 1 原样传出；子进程 HOME 指向临时目录；`-short` 或找不到 `go` 时 Skip）；⑧ `TestLeaseCLITokenFilesAndExitCodes`（成功 0、被占 75 且不写文件、adopt 失败 1 且不写文件、release 后文件清除、token 文件 0600、目录 0700——①②④中亦有对应断言）。
  与计划原文的偏差（场景 4）：任务描述认为"工具返回里没有 `lease_id`（会话绑定租约的 token 不下发给调用方）"，故指示改为"先 CLI `acquire` 写 token、从 token 文件读 `lease_id`、另一份临时 HOME `adopt`"——实际 `input_lease_acquire` 的返回 JSON **包含** `lease_id`（internal/mcp/lease_tools.go 的 `leaseAcquireResult`，对每个调用方都返回），计划原文"从另一会话（mcp-go 客户端）取得 `lease_id` 后 `adopt`"的做法可行，已照做（`TestLeaseCLIAdoptMixedFlow`：agent 会话取得 → 从返回读 `lease_id` → CLI `adopt` 成功 → `exec` 续租）；任务描述建议的变体（acquire 写 token → 读文件 → 另一份临时 HOME adopt）也一并覆盖（`TestLeaseCLIAdoptFromAnotherHome`）。两个失败分支均按原文断言。
  DoD：`go test -race ./internal/cli/`、`go test -race -count=3 -shuffle=on ./internal/cli/` 无闪烁；`make lint`、`make test-race` 通过；生产代码零改动。
  审计记录（2026-12-19）：变异验证只跑新增用例（仓库外副本，`go test -race -count=1 -run TestLeaseCLI ./internal/cli/`）：`internal/cli` 41 项、租约工具 41 项、`internal/lease` 43 项，加本次为"新用例必须单独杀死"补写的 38 项定向变异（被占的 `acquire` 仍写 token 文件、adopt 在无人持有时仍写文件、exec 保留失效 token、`--force` 不看 status / 跳过 holder 名校验 / 不清失效 token、去掉续租与续租只做一次就停、续租不带 ttl 或 token、间隔算成 3×TTL、六种 `-c` 写法各自不被分发、`main.go` 丢弃退出码等），共 163 项。原提交上只杀 56 项、存活 107 项；把存活者放到全部既有用例下复跑：102 项被既有用例杀死，**5 项全仓库没有任何用例能杀**——① 被占的 `acquire` 仍写 token 文件（原 `assertNoTokenFile` 经 `loadLeaseToken` 判断，空文件被当成"没有文件"）；② adopt 在"无人持有"分支仍写 token 文件；③ exec 的后续 acquire 也被拒时保留失效的 token 文件（重取成功时文件被新 token 覆盖，掩盖了它）；④ `main.go` 丢弃 CLI 的退出码（没有用例经真实二进制观察过非零退出码）；⑤ `--force` 跳过 holder 名合法性校验（既有用例只断言退出码 1，没钉"名字不合法"的提示）。修复（只动测试：`internal/cli/lease_test.go`、`e2e_test.go`、`token_test.go`）：`assertNoTokenFile` 改用 `os.Stat`，新增 `assertTokenFile`（32 位 hex）；场景 1 加 acquire 的四行输出（`lease_id` / `holder` / `expires_in_s` / `token file` 与 `HOME/.hermes-browser/lease/<holder>.token` 实际路径）、`LEASE_HELD` 整行解析、交接后的 token 必须是新签发的、会话全部终止；场景 2 补齐 `--force` 的各种结果（无人持有、用 `--holder` 诱饵文件证明只认 status 给出的当前 holder、当前 holder 的 token 已失效 → 退出 1 并清文件、holder 名不合法）；场景 4 证明 adopt 只读（300 s / 60 s 的剩余租期不被改写）且 `exec --ttl 30` 把过期时间挪到 30 s（adopted token 续租的直接证据），补"无人持有"分支；场景 5 改为 14 s 并用请求日志计数；场景 7 六种写法 + 退出码；场景 8 预置 0755 目录 / 0644 文件验证收紧、同名再 `acquire` 得 75 且原 token 不变（holder 名只是登记信息）、exec 的退出码 7 / 1 / 127、`ttl_s` 钳制到 10 与 600；新增 `TestLeaseCLIWrongTokenIsRefused`（错误 `lease_id` 续不了也放不了，原租约的剩余时间不动）、`TestLeaseCLIStaleTokenFallsBackToAcquire`（server 不再认识的 token：重取、显式 `--lease-id` 失效不删有效 token、重取被拒时失效文件照样清掉、`release` 报 `LEASE_NOT_OWNER` 并清文件）、`TestLeaseCLIExpiredLeaseIsGoneAtEveryEntry`（四个入口各自作为过期后的第一次访问；等待方在过期时刻被唤醒并拿到新租约）、`TestLeaseCLIWaiterWakesOnRelease`、`TestLeaseCLIWaitTimesOutNamingTheHolder`（`--wait` 端到端）、`TestLeaseCLIConcurrentExecsExactlyOneRuns`（8 个并发 exec 恰好一个执行）、`TestLeaseCLIRenewalLosingTheLeaseIsReportedNotFatal`（命令期间被 `--force` 释放：只报一次、不再重试、退出码仍是命令的）。修复后同一矩阵：新用例单独杀死 102 项（100 项断言失败 + 2 项由 `-race` 报出：`Acquire` 去锁、等待方在解锁后读广播 channel），其余 61 项全部被既有用例杀死——降级分类与参数解析（`TestClassify*`、`TestE2E*DoesNotDegrade`、`TestInputLeaseToolBadArguments/Numbers/Schema/Descriptions`）、桩会话下的子命令细节（`TestRunExecExplicitStaleLeaseIDKeepsSavedToken`、`TestRenewInterval`、`TestSplitLeaseArgs`、`TestRunReleaseWithoutTokenProbesTheLeaseSystem`）、需要注入时钟或进程内会话才能观察的状态机细节（`TestClampTTL`、`TestClampWait`、`TestAcquireReturnsCopy`、`TestAuthPaths`、`TestStatusFor*`、`TestInputLeaseStatusWithLeaseIDToken` 等）。其中对 CLI 不可达或等价的：续租 1 秒下限（TTL ≥ 10 → 间隔 ≥ 3 秒）、亚秒级 MaxTTL / MaxWait 截断、空会话守卫、"持有者会话 + 错 token"（CLI 的会话永远不是持有者）、`released:false`（CLI 不读该字段，server 也从不返回）；"显式 `--lease-id` 失效误删 token 文件"只在后续续租遇到硬错误时才可见，留给桩用例。另修两处隔离问题：`withTempHome` 清空全部 `HB_*`——`config.LoadFrom` 的环境变量覆盖优先于配置文件，实测导出 `HB_SERVER_HTTP_BIND` 会让这些用例的 CLI 调用离开进程内 server（指向真实 server 时 `acquire` / `release --force` 会打到它上面）；后台 `exec` 的清理改为先唤醒并等 goroutine 结束、再恢复 HOME（审计中在一个变异体下，等待方 goroutine 在 HOME 复原后往真实家目录写了 `~/.hermes-browser/lease/next-driver.token`，确认是本次生成后已删除；修后 163 项变异全程真实家目录未再出现该目录）。去掉 `TestMain` / `sync.Once`，真实二进制改建在 `t.TempDir()`。稳定性：`-count=10 -shuffle=on -race -run TestLeaseCLI` 372 秒无闪烁；`-short` 跳过三个实时用例与二进制构建（约 4.5 秒）；`-race` 下 `internal/cli` 约 40 秒（四个实时用例合计约 34 秒：14 / 11 / 7 / 2），`GOFLAGS=-count=1 make lint && make test-race` 全量 48 秒（审计前 23 秒）。CI 同版 go1.27.3 下 `go vet`、`gofmt` 与新增用例复核通过。
- [x] **P1-9b 服务端 MCP 会话空闲回收（OPERATIONS B14）**
  `cmd/server/main.go` 创建 Streamable HTTP server 时加 `server.WithSessionIdleTTL(24 * time.Hour)`（保持默认的 StatelessGeneratingSessionIdManager，不要同时启用 WithStateful——回收后的会话下一次调用会 404 且客户端不会重新 initialize）。进程内测试（TTL 设得很短）：空闲会话被回收、回收后同一会话 ID 的下一次 tools/call 仍成功、server 上不再保留该会话状态。
  DoD：`make lint`、`make test-race` 通过；OPERATIONS §5.2 的 B14 标记已落地。
  执行记录（2026-12-19）：创建对外 transport 的接线抽为导出函数 `mcp.NewStreamableHTTPHandler(s *Server, extra ...server.StreamableHTTPOption) *server.StreamableHTTPServer`（internal/mcp/server.go），函数内默认挂 `server.WithSessionIdleTTL(DefaultSessionIdleTTL)`（导出常量，**24 小时**；extra 选项后置可覆盖——测试经同一函数以 `WithSessionIdleTTL(300ms)` 驱动生产接线，不在测试里复制接线），main.go 的 startHTTPServer 改调它；stdio 占位那一处（startStdioServer）的返回值被丢弃、从不服务请求、不会创建会话，不加 sweeper（注释已说明）。会话管理器保持默认 StatelessGeneratingSessionIdManager，未启用 WithStateful。新增 internal/mcp/session_idle_test.go，全部走真实 mcp-go Streamable HTTP 客户端：①计数型会话管理器证明空闲会话被回收（线上无 DELETE 时 sweeper 调 Terminate、live=0）；②纯默认接线（不注入管理器）下回收后同一会话 ID 的 tools/call 仍成功，线上恰好一次 initialize、会话头不变（WithStateful 下该调用得 404，此断言同时钉住"默认仍是 stateless"）；③持续调用（间隔 100ms < 300ms TTL）2.5s（≈8×TTL、两个 sweeper tick）后会话仍在（terminated=0、generated=1）；④取得 ttl_s=60 的会话绑定租约（≫空闲 TTL）后闲置到被回收，同一会话不带 token 的 input_lease_renew 成功、input_lease_status 的 owner_is_caller=true、holder 不变。`go test -race -count=10 -shuffle=on`（新用例）无闪烁。
  审计记录（2026-12-19）：接线核对无误——mcp-go 按序应用 option，`extra` 后置生效；生产接线经 `mcp.NewStreamableHTTPHandler(mcpServer)` 无 extra，即 24 小时；未启用 `WithStateful`；stdio 占位不挂载 handler、不服务请求、不建会话，不加 sweeper 成立；鉴权中间件、路由、`/health` 在 diff 里未动。**测试缺口**：原 4 个用例都用短 TTL 驱动同一函数，生产默认值与 main.go 调用点没有被钉住。变异（仓库外副本，只跑 `TestSession`，24 项）在原提交上存活 16 项：去掉默认 `WithSessionIdleTTL`、默认 TTL 传 0、常量改 12h、函数里改用 1h 字面量；main.go 改回 `server.NewStreamableHTTPServer`、调用点传 TTL 0、stdio 改用新函数；sweeper 不调用 `cleanupSessionState`，或分别保留 active-session / 注册表 / last-activity 条目；`handleGet` 不 touch；mcp-go 客户端不重连、GET 不带会话头；sweeper 间隔 ×2（与 1s 下限等价）；main.go 调用点额外传 `WithStateful(true)`。修复只动测试（提交 cd73089）：`internal/mcp/session_idle_test.go` 把 wire log 改为"到达即记录、写头时补状态、返回时标完成"，记录型 ResponseWriter 实现 `Flush`（否则 mcp-go 对 GET 回 405），计数型会话管理器按 ID 记下每次 `Terminate`，cleanup 里停掉 sweeper goroutine，`idleTTL` 由 300ms 调到 500ms（tick 仍是 1s、上界仍是 3s；"活跃不回收"要两次调用之间停顿 400ms 才会误判，原来是 200ms）；新增 `TestSessionDefaultWiringUses24HourIdleTTL`（无 extra 时 handler 的 TTL 等于 `DefaultSessionIdleTTL`=24h，extra 的 TTL 覆盖默认值；TTL 是反射读 mcp-go 的未导出字段——24 小时在测试里观察不到）、`TestSessionReclaimDropsServerSideState`（广播通知不再到达仍开着的 GET 流 = 已注销；sampling 应答探针由 400 变 404 = active-session 条目已删；之后两个 tick 不再 `Terminate` = last-activity 条目已删）、`TestSessionOpenGetStreamIsReclaimedAndRecovers`（`WithContinuousListening` 客户端：静默的 GET 流不算活动、回收不关流、同一会话的调用成功；server 断流后客户端 1 秒后带同一会话 ID 自动重连、因重连重新登记并再次被回收；wire 上一次 initialize、两条 GET 流、每个 `tools/call` 都带原会话头且 200）、`TestSessionWaitingAcquireSurvivesReclaim`（等待方在 `acquire --wait` 期间被回收，释放后仍被唤醒、应答 200、按原会话 ID 持有租约）；`cmd/server/main_test.go` 新增 `TestSessionSweeperRunsInHTTPServer`（`startHTTPServer` 之后恰好多一个 sweeper goroutine）与 `TestSessionSweeperAbsentInStdioPlaceholder`；`internal/cli/e2e_test.go` 里"与 cmd/server/main.go 完全一致"的过期注释改为说明它故意不挂 sweeper（泄漏要立刻可数）。修复后同一矩阵 22 项被杀：去掉 option / 传 0 / 常量 / 字面量 → `TestSessionDefaultWiringUses24HourIdleTTL`；main.go 改回 / 传 0 → `TestSessionSweeperRunsInHTTPServer`；stdio → `TestSessionSweeperAbsentInStdioPlaceholder`；sweeper 不清理、保留 active-session 或 last-activity → `TestSessionReclaimDropsServerSideState`（保留注册表另被 `TestSessionOpenGetStreamIsReclaimedAndRecovers` 杀：重连的 GET 因 `RegisterSession` 报已存在而得 400）；GET 不 touch、客户端不重连、GET 丢会话头 → `TestSessionOpenGetStreamIsReclaimedAndRecovers`；原本就被杀的 8 项不变（默认 stateful 与回收后 POST 被拒 → `TestSessionCallAfterReclaimKeepsWorking`，不看活跃度 → `TestSessionActiveSessionIsNotReclaimed`，extra 前置 / 间隔 ×60 / 阈值 ×10 / 不 `Terminate` / touch 写到未来 → `TestSessionIdleReclaimsIdleSession` 等）。存活 2 项即上面的已知边界（main.go 调用点的 `WithStateful(true)` 在 24h 下不可观察；间隔公式与 1s 下限等价）。**sweeper 边界**（源码 + 进程内实测）：空闲 = 距上一次 POST 到达或上一次 GET 流写出事件超过 TTL，静默的 GET 流不算活动；回收只删登记，不关连接、不打断进行中的请求；GET 流被断开后 mcp-go 客户端 1 秒后带同一会话 ID 重连，POST 照常。**Python MCP SDK 2.3.0**（Hermes 的消费方，取自 Hermes 运行环境）：`notifications/initialized` 后即开独立 GET 流；在隔离的探针 server（仓库外的副本加一个只用一次的 `cmd/idleprobe`：`mcp.NewStreamableHTTPHandler` + `WithSessionIdleTTL(1s)` + 计数型会话管理器 + 鉴权中间件；临时配置、临时 token 文件、内核分配的回环端口、临时 HOME、`timeout` 看门狗）上实测——initialize，空闲 3s 被回收（流未被关闭），同一会话 `tools/call input_lease_status` 成功；server 端断流后 SDK 1 秒后带同一会话 ID 重连、会话再次被回收，同一会话 `tools/call` 再次成功；全程一次 initialize，关闭时 DELETE 200，探针 SIGTERM 退出 0，真实家目录无任何写入。同一 SDK 把读超时调到 2s 时：GET 流每次静默超时即 `ReadTimeout`，重连一次后放弃该流，之后没有 GET 流也照常调用（Hermes 配的是 300s）。稳定性：`go test -race -count=10 -shuffle=on -run TestSession ./internal/mcp/ ./cmd/server/`（go1.27.3）160 秒无闪烁；6 个并发 `-race` 进程加 40 个 CPU 占用下 12 轮全绿；`GOFLAGS=-count=1 make lint && make test-race` 全量通过（`internal/mcp` 20 秒）。真实二进制（master 724a2ee 与分支 cd73089 各建一个）：`e2e_lease_cli.py` 54/54（8 种启动路径 master 与分支逐项一致、32 个请求全部带凭证、8 次 DELETE 全 200、SIGTERM 退出 0），`e2e_lease_tools.py` 21/21。CI：原 head bdcab1f 通过；审计新增的提交未 push，合并前以其 head 的 CI 为准。
- [x] **P1-10 文档同步**
  `docs/PRODUCT.md`：工具清单 19 → 23，配置参考与环境变量加 `input_lease`；§4 的配置路径优先级补一句"前两级（`-c`、`HERMES_BROWSER_CONFIG`）指向不存在的文件即启动报错"（P1-7）。
  `docs/DESIGN.md`：新增"前台租约"小节（状态机、两种鉴权、拒绝集合、与 lock 正交），ADR 增加 D9"租约做在 server 内而非锁文件 daemon"、D10"必须 TTL"。
  `docs/OPERATIONS.md`：§3 增加 `LEASE_HELD` / `LEASE_NOT_OWNER` 排障与 `lease release --force`；§5.2 的 B11 标记已落地；并记录 `-c` / `HERMES_BROWSER_CONFIG` 指向不存在的文件或非普通文件时启动即报错退出（P1-7；systemd 单元写错 `ExecStart` 的路径时不再静默按默认值运行）。
  `README.md`：工具表与数量改为 23。
  DoD：§8 中 P1 列的所有项全部完成。
  执行记录（2026-12-19）：PRODUCT.md 工具清单 23（新增四个 `input_lease_*` 的参数 / 返回 / 错误表）、§4 补 `input_lease` 段（默认值、校验错误文本、`HB_INPUT_LEASE_*`）、配置路径两级报错规则，并新增 §5 lease CLI 参考（子命令、退出码 0/75/1、token 文件位置与权限、降级行为、`release --force` 语义）；DESIGN.md 新增 §4.3 前台租约（状态机、两种鉴权、`StatusFor` 同临界区、拒绝集合、与 lock 正交、`mode` 三取值与默认 off）、§4.2 表加租约行、错误码表加 `LEASE_HELD` / `LEASE_NOT_OWNER`、ADR 加 D9–D12；OPERATIONS.md §3.7/3.8/3.9（租约错误排障、CLI 退出码与降级行、配置路径报错与 systemd 影响）、§4 加 `lease status` 提示与"lease CLI 的使用（44.3）"小节、§5.1 收 B11（PLAN P1-1～P1-9）、§5.2 的 B12 注明核心已落地、§5.3 例外 server 本地工具；README.md 工具数量 23 + lease CLI 入口 + 四工具表 + 两个错误码；DEPLOY.md 的"MCP Tools (15)"过期引用改为 (23)（原指向的锚点早已失效）。每条事实到代码或真实二进制输出核对（工具参数/错误文本/默认值/环境变量/退出码/降级 WARN 与原因行/token 文件权限均实测）。
  留给后续任务（本任务未做，见 §8）：OPERATIONS §4 的 pgrep 约定改写为租约流程与 PLAN §5.3（新驱动清单）的 holder 登记 → P1.5-6；PRODUCT `mode` 语义（advisory / strict）、`LEASE_REQUIRED` 与 `[input_lease]` 日志排障 → P2-6（当前 server 无任何 `[input_lease]` 日志输出，文档如实注明）；44.3 部署与冒烟 → P1-11。
  审计记录（2026-12-19）：diff 新增 / 修改的事实性陈述逐条列成清单核对，共 75 条——工具数量（`registerTools` 里 23 处 `AddTool`）与四个工具的参数名 / 必填 / JSON 类型（`tools/list` 实测）、返回字段与空闲时的取值、错误文本（逐字对照 `internal/lease/lease.go`、`internal/mcp/lease_tools.go` 与真实二进制输出）；配置字段与 `DefaultConfig()`（120 / 600 / 30 / `off`）、五条校验错误文本、四个 `HB_INPUT_LEASE_*` 与"非整数静默忽略"；配置路径三级与三条错误文本（不存在 / 悬空符号链接 → `config file not found`，目录 / FIFO → `config path is not a regular file`，无权限等 → `checking config file …`；server 前缀 `Failed to load config: ` 退出 1，CLI 前缀 `lease: ` 退出 1）；CLI 六种 `-c` 写法、五个子命令与全部 flag、退出码（0 / 1 / 75 / 7 / 143 / 127 实测）、token 文件（目录 0700、文件 0600、32 字符）、降级行（对不含租约工具的旧二进制与不可达端口各实测一遍，WARN 与两种原因行逐字一致）、`release --force` 三条分支、续租间隔、`StatusFor` 同临界区、`mode` 只在 `internal/config` 被读取（全仓库非测试代码没有 `[input_lease]` 日志与 `LEASE_REQUIRED`，未启用 `WithStateful`）、`DefaultSessionIdleTTL` = 24h；文档间的锚点与节号引用全部有效；§8 P1 列的 5 个 ✓ 逐项属实，`LEASE_REQUIRED` / strict / `[input_lease]` 日志与 OPERATIONS §4 的 pgrep 约定仍标为未做。修正 9 处与行为不符或易误导的表述：① `LEASE_HELD` 与退出 75 被写成"非阻塞被拒"——实测 `wait_s` / `--wait` 等满仍被占同样返回 `LEASE_HELD`、退出 75（`acquire --wait 2` 约 2 秒后 75），README / DESIGN §5 / OPERATIONS §3.7、§3.8 一并改准；② OPERATIONS §4 的 `lease status` 提示写"P1 起即可用"——44.3 在 P1-11 之前跑的仍是 P0-7 部署的 `74f8851` 构建，本机以该版本源码构建实测：`-c <配置> lease status` 不查询租约，而是按同一份配置再启动一个 server（端口被占 → `bind: address already in use`）并一直等信号，ssh 挂住；在跑的 service 不受影响。已补前提与告警；③ PRODUCT 的 `release` 行漏了 `LEASE_NOT_OWNER` 也退出 1，且"清掉 token 文件"只对来自文件的 token 成立（显式 `--lease-id` 不动文件，实测）；④ 补两条容易踩的行为：CLI 对同名 holder 再次 `acquire` 得 75（不是续租），同一 MCP 会话重复 `input_lease_acquire` 保持原 `lease_id` 与登记信息；⑤ PRODUCT §4 两条重复的"缺省保留默认值"合并为一条；⑥ DESIGN D9 的"跨会话前台驱动"改回事实来源（§0.3）的说法"crossdesk 侧驱动"；⑦ OPERATIONS §5.3 的"本文件工具清单"指向 OPERATIONS.md 里并不存在的清单，改为 docs/PRODUCT.md；⑧ B14 行的"只增不减"是服务端回收落地之前的状态，已注明现状，并在 OPERATIONS §5.1 补一行 B14 指针（调查记录留在其 §5.2，`internal/mcp/server.go` 与 `cmd/server/main.go` 的注释指向那里）；⑨ P1-11 的预期输出由 `held=false` 改为实际的 `held: false`。B11 由 OPERATIONS §5.2 移入 §5.1，与任务原文"§5.2 的 B11 标记已落地"的差别以此为准。PRODUCT / PLAN §3.4 / README 的 YAML 示例与文档里的命令全部在隔离环境（临时 HOME、回环空闲端口、假 token、`timeout` 看门狗）下由真实二进制跑通，真实家目录未出现 `~/.hermes-browser`；`make lint && make test-race`（go1.27.3）通过。CI：原 head 9df2994 通过；审计新增的提交未 push，合并前以其 head 的 CI 为准。
- [x] **P1-11 合并、发布、部署与冒烟**
  PR 合并 → `make build` → 替换 44.3 的二进制（备份旧文件）→ `ssh crossdesk 'systemctl restart hermes-browser'`。在 44.3 上验证：`/health` OK；`tools/list` 为 23；`/root/Apps/hermes-browser/hermes-browser -c /root/Apps/hermes-browser/configs/deploy.yaml lease status` 输出 `held: false`（加 `--json` 为 `{"held":false,…}`；这一条同时证明 CLI 找得到配置和 token）；现有 Gemini 头脑风暴跑一轮，`mode=off` 下与之前无差异。
  DoD：以上四项在 44.3 上实测通过。
  执行记录（2026-12-19，编排者直接执行）：部署 master `129cc90` 的构建，sha256 `7dfee56b…` 与本地一致；旧文件备份为 `hermes-browser.bak-20261219-0712`。先传到 `.new`，再停服务 → 换文件 → 启动，停机约 2 秒，`/health` 第 2 秒即 `extension_connected: true`；`tools/list` 23 个（含四个租约工具）；CLI `lease status` 退出 0、输出 `held: false`；44.3 上没有生成 `/root/.hermes-browser`。部署前自动核对：本机没有进行中的 AWS 续期驱动或头脑风暴进程，且距巡检下次运行 3 分钟以上（巡检是每 30 分钟的间隔任务，时刻不固定）。冒烟两项：① 07:17 的真实 AWS SSO 续期在新二进制上跑完整条链路并成功（关残留 tab → 用户名 → 密码 → 通行密钥 → 授权确认）；② Gemini 头脑风暴一轮（BS-001，约 15 分钟，无一步重试），全程 `lease status` 为 `held: false`，server 日志无 error / panic。

### 11.3 P1.5 驱动接入

- [x] **P1.5-1 核实 #2：hb 客户端会话生命周期**（评审时已完成）
  结论：`hb_client_from_config()` 只 initialize 一次，`McpHttp` 之后复用 `Mcp-Session-Id`。走会话绑定，不需要 `lease_id`。已回填 §5.1。
- [x] **P1.5-2 核实 #1：续期提前量**（评审时已完成）
  结论：`sso-watch.sh` 原为反应式（距过期不足 2 分钟或已过期才触发；30 分钟一检，25 分钟防抖）。用户已决定并实施：阈值改为距过期 50 分钟即触发（§3.5），错过一次租约后旧 token 仍撑到下一轮。
- [x] **P1.5-3 改 `sso-443-authorize.py`**
  按 §5.1：`hb` 为 `None` 时跳过租约并记 WARN；在 `close_stale_aws_tabs()` 之前循环 `acquire`（`holder=aws-sso-auth`，`ttl_s=300`，每次 `wait_s=30`，最多 6 次）；仍未取得 → 通知 + exit 1；主循环（L742）顶部每轮 `renew`，得到 `LEASE_NOT_OWNER` → 重取一次，失败 → 中止并通知；`finally`（L1127）best-effort `release`。对 `-32602`（对端是旧 server）按降级处理。
  DoD：`python3 -m py_compile` 通过；失败路径均会走到 release；单次 `hb_tool` 调用不超过 45 秒。
  执行记录（2026-12-19）：脚本不在本仓库，而在 `ety001/myconfigs` 仓库的 `aws-sso-helper/`（tai-worker 的 `~/.local/bin/sso-443-authorize.py` 是指向实机工作树的符号链接）。在该仓库的克隆上走开发 + 审计（该仓库没有 PR 机制，审计后 fast-forward 合并并推送，实机工作树 `git pull --ff-only`）：`lease_begin` 在 crossdesk 连接之后、`close_stale_aws_tabs()` 之前；`lease_tick` 在主循环顶部，按 100 秒间隔续租，`LEASE_NOT_OWNER` 重取一次（≤30 秒）失败即中止；`finally` 里 best-effort release 并关闭 hb 会话（DELETE 带鉴权头）；`hb` 为 `None` 时跳过并记 WARN；降级仅限 `-32602 tool not found` 与连接层不可达；另加自检模式 `SSO443_LEASE_ONLY=1`（只跑租约段，不连 crossdesk、不碰前台），供 P1.5-5 在不触发授权的情况下验证。81 个 stdlib unittest（测试进程 HOME 隔离 + 审计钩子守卫，不写真实日志、不联网），43 项变异全部被杀。**与 §5.1 的偏差**：§3.5 提到的 Telegram 通知未做，被占用尽次数时沿用既有 fail-closed 路径（`FAIL` 日志 + 退出 1，由下一轮巡检重试），通知属于 P3；续租遇连接不可达时把续租基准推后一个续租间隔（100 秒），而不是每 5 秒重试。遗留的既有行为（未改，README 已写明）：`hb_client_from_config()` 遇 401/403 本来就返回 `None` 并回退旧路径，此时租约随之跳过——与 §5.1"`hb` 为 `None` 时跳过"一致，但与 §3.7"鉴权失败不降级"的字面不同。租约等待最长 180 秒发生在 `authorize()` 的 900 秒 deadline 之前，会把授权页的可用时间压缩约 3 分钟（device code 约 600 秒有效）；只在别的驱动持续占用时发生，失败是 fail-closed。cron 流程下驱动被 SIGTERM 回收时不执行 `finally` 的问题由 P1.5-3b 处理。
- [x] **P1.5-3b 驱动被终止时的收尾**（P1.5-5(c) 派生）
  `sso-control.sh renew` 用 `systemd-run` 起临时单元（`KillMode=control-group`），helper 退出后驱动收到 SIGTERM；给 `main()` 开头加 SIGTERM → `SystemExit(143)`，让 `finally` 里的 release、crossdesk 断开、hb 关闭照常执行；二次信号不打断收尾；README 与测试同步。
  DoD：`py_compile` 与全部单测通过；真实续期的日志里 acquire / renew / release 三条齐全。
  执行记录（2026-12-19）：在 `todo/P1.5-3b-sigterm` 分支上开发 + 审计后 fast-forward 合并，master `d0ab9c9` 已推送、实机工作树已更新。处理器装在 `main()` 最开头（自检分支之前），首个 SIGTERM 记 `[lease] 收到 SIGTERM（helper 已退出），执行收尾` 并 `raise SystemExit(143)`；**收尾已经在执行时再收到 SIGTERM 只记日志不抛**（审计用真实信号实验发现开发版本会在这里打断收尾——而生产上 helper 一返回就触发 SIGTERM，此时脚本多半正在收尾）；收尾跑完仍以 143 结束；二次信号靠 `done` 标志 + `SIG_IGN` 双保险。最坏收尾耗时 release 20s + disconnect 30s + hb 关闭 30s ≈ 80 秒，小于 systemd 的 90 秒停止超时。98 个用例（含 1 例用真实信号端到端），变异 25 项 23 杀 2 等价存活。真实验证：自检模式取得租约 3 秒后发真实 SIGTERM → `release ok`、退出 143；09:52 的真实 cron 续期 `acquire ok` → 确认 → `收到 SIGTERM` → `release ok`（同一秒释放）。DoD 后半句里的 `renew` 记录已在 10:54–10:58 那一轮完整登录的真实续期里出现（见 P1.5-5(c)），DoD 全部满足。
- [x] **P1.5-4 改 skill `gemini-brainstorm-443`**
  按 §5.2：写序列内每条 OS 级命令改为全路径加 `-c` 的 `lease exec --holder gemini-brainstorm --purpose "BS-NNN" -- …`；需要截图（`switch_tab`）的写序列走混合流程（MCP acquire → CLI `adopt` → `exec` → MCP release）；点完发送立即 release；轮询期间不持有；`exec` 退出 75 时轮询 `status`，持有者为 `aws-sso-auth` 时告知用户预计 ≤15 分钟。
  DoD：skill 在 44.3 上完整跑通一轮头脑风暴（含一次带截图的写序列）。
  执行记录（2026-12-19，编排者直接执行）：skill 改为 v0.2.0 → v0.2.1。写序列纪律：读操作不持有；写序列（一切 xdotool 与 `switch_tab` 等前台变更类 MCP 调用）先取得租约——混合流程：MCP `input_lease_acquire` → CLI `lease adopt` → 每条 xdotool 用 `lease exec` 包 → 立即 `input_lease_release`；轮询期间不持有；被占时每 30 秒查 `status`，`holder=aws-sso-auth` 告知用户通常 4–7 分钟、最长 15 分钟，其他持有者超过 TTL 仍持有则报告并停止；只有旧 server（`-32602`）降级并改用进程探测兜底。**与任务原文的两处偏差**：① 验证时本会话的 MCP 工具清单里没有 `input_lease_*`（server 升级后 Hermes 未重启，工具清单不会自动刷新），所以"MCP 取得 → CLI 认领"的主路径未能实测；验证走的是 skill 里写明的 CLI 回退路径（`lease acquire --holder gemini-brainstorm --purpose …` → `switch_tab` → `exec` → `lease release`），主路径留到 P2 启用 strict 之前补做（届时 Hermes 需重启）。② `--purpose` 只在取得时需要，`exec` 不带。验证（BS-002，07:45–08:04）：流程 A 与带图的流程 C（写序列内截图确认附件）完整跑通，四个写序列共 17 条 `lease exec` 全部退出 0，持有 28 / 89 / 131 / 7 秒，每次释放后 `held: false`、token 目录为空，轮询期间始终未持有。验证中发现的 8 处 skill 文本问题已在 v0.2.1 修正（写序列开头先确认可见 tab、默认 TTL 120 秒与 `exec` 的续租范围、重命名按 Return 前核对对话框输入、回复刚完成时 text 为空改读 html 等）。
- [x] **P1.5-5 44.3 端到端验证**
  (a) CLI `acquire --holder test-blocker` 占用 → 执行 auth 驱动的租约段，日志显示每 30 秒重试、累计 180 秒后通知退出；释放后可正常取得。
  (b) 占用期间跑 Gemini 头脑风暴：读操作全部正常；写操作得到 75 并轮询；释放后写成功。
  (c) 下一次真实续期后，`~/.hermes/logs/sso-443-authorize.log` 中 acquire / renew / release 三条记录齐全（驱动的 `log()` 写这个汇总文件；每次运行另建的 `sso-443-authorize-<时间戳>.log` 只接 stdout / stderr，里面没有 `[lease]` 行）。
  DoD：(a)(b) 当场通过；(c) 以真实窗口的日志为准，可后补勾选。
  执行记录（2026-12-19）：(b) 已通过——`test-blocker` 占用期间 BS-002 的读操作（navigate、合成 click、get_field_state、list_tabs）全部正常；第一次 `lease acquire` 退出 75（stderr `Error [LEASE_HELD]: holder=test-blocker …`），未做任何写入，按 30 秒轮询到 `held: false` 后重做写序列成功。
  (a) 已通过（P1.5-3 部署后，08:56–08:59，用驱动的自检模式 `SSO443_LEASE_ONLY=1` 跑真实 server 上的租约段，不触发授权）：CLI `lease acquire --holder test-blocker --ttl 600` 占用后，日志每 30 秒一行 `[lease] acquire 被占（第 N/6 次，wait_s=30）: holder=test-blocker …`（08:56:49 → 08:59:19），累计 180 秒后 `FAIL: 前台租约被占用，已等待约 180 秒，放弃本次续期`，退出 1，未持有故未调用 release；释放后重跑 6 秒内 `acquire ok` / `renew ok` / `release ok` 三条齐全，退出 0。
  (c) 进行中，发现并派生了 **P1.5-3b**：08:50 的第一轮真实续期已按预期在第一个前台动作之前取得租约（`[lease] acquire ok` 紧跟在 crossdesk 连接之后、关闭残留 tab 之前），但没有 release 记录——cron 流程里 helper 一退出，systemd 就按控制组对驱动发 SIGTERM，而脚本没有信号处理，`finally` 不执行；租约只能靠 300 秒 TTL 过期（实测 08:54 仍被上一轮的租约占着，同名的新会话也要等它过期），crossdesk 会话也不会正常断开。P1.5-3b 给 `main()` 加 SIGTERM → `SystemExit(143)` 的处理，使收尾照常执行；部署后以真实续期的日志补 (c) 的 acquire / renew / release 三条记录。
  (c) 部分完成（2026-12-19 09:52，P1.5-3b 部署后的第一轮真实续期）：`acquire ok`（09:52:46，在第一个前台动作之前）→ 确认 → `收到 SIGTERM，执行收尾` → `release ok`（09:53:36，与被回收同一秒）。这一轮只用了 50 秒，不到 100 秒的续租间隔，所以没有 `renew` 记录；`renew` 要等一轮完整登录（约 4 分钟）的真实续期，届时补记并勾选。租约段的续租路径已由自检模式在真实 server 上验证（08:59:21–26：acquire ok / renew ok / release ok）。
  (c) 已完成（2026-12-19 10:54–10:58，一轮完整登录的真实续期）：`acquire ok`（10:54:41）→ `renew ok`（10:56:31）→ `收到 SIGTERM，执行收尾` → `release ok`（10:58:19）。三条记录在同一个驱动的日志里齐全，(a)(b)(c) 全部通过。
- [x] **P1.5-6 文档**
  `docs/OPERATIONS.md` §4 由 pgrep 约定改写为租约流程（pgrep 保留为 server 不可用时的兜底）；§5.3 登记 `aws-sso-auth` 与 `gemini-brainstorm` 两个 holder 及各自持有窗口。

### 11.4 P2 会话隔离与强制

- [x] **P2-1 统一发送入口 `sendCmd`**
  现状：`tools.go` 有 21 处 `s.hub.SendCommand(`，错误处理分散在 19 处；"收到 `TAB_CLOSED` 时清锁"没有现成落脚点。新增 `s.sendCmd(ctx, method, params, tabID)`（内部调 `hub.SendCommand`），把全部 21 处迁移过去；本任务**只搬运、不改行为**，单独提交、先于本阶段其余改动合并。
  DoD：`grep -c "s\.hub\.SendCommand(" internal/mcp/tools.go` 为 0；`make test` 全绿且对外响应逐字节不变。
  执行记录（2026-12-19）：22 处（tools.go 21 + server.go `getActiveTabID` 内 1）全部迁至 `s.sendCmd(ctx context.Context, method string, params any, tabID int) (*ws.Response, error)`（internal/mcp/server.go，逐字转调、不包装不改写，调用点除换名与传 ctx 外一行未动）；`getActiveTabID` 无 ctx，按"必要的搬运"补了 `ctx context.Context` 首参并同步其 13 处 handler 调用与 2 处既有测试调用（机械传 `context.Background()`，断言未动）。新增 `internal/mcp/sendcmd_test.go`：characterization 测试（真实 hub + 应答型假扩展，钉住 method/params/tabID 原样上送、线缆帧字节等于调用方原值的 JSON 编码、响应与错误原样返回、不改写调用方 params）与"无漏网"守护（go/ast 扫全仓非测试代码，对 `.SendCommand` 的任何引用——调用、方法值、方法表达式——只允许出现在 sendCmd 体内一处）。`make lint`、`make test-race` 全绿。
  审计（2026-12-19）：① 行为等价——在分支基点（129cc90）与本分支各建一棵仓库外源码树，同一套脚本驱动全部 19 个 WS 工具（进程内 handler 直调 + 真实 Streamable HTTP 传输；正常值 / 显式 `tab_id=0` / 非法参数 / 扩展未连接与中途断开 / 锁定与未锁定 / nil、已取消、会话 ctx），7799 个用例、9153 次工具调用，工具返回与假扩展线缆上的请求帧逐字节相同（同一棵树跑两遍亦相同；含一次 70s 的 hub 超时路径）。另用 go1.27.3 构建的 master 与分支真实二进制（隔离 HOME、回环端口、`timeout`）各接一只应答型假扩展，经真实 WS 与 HTTP 传输驱动 480 次调用，结果同样逐字节相同。② diff 纯度——`tools.go` 恰为 master 文本加两处机械替换，`server.go` 只多出 `sendCmd` 定义、`getActiveTabID` 的 ctx 首参与 `context` import；22 处 `sendCmd` 与 13 处 `getActiveTabID` 调用传的都是所在 handler 的 `ctx`。③ 变异——丢 tabID、调换 method/params、包装或替换错误、吞错误、拷贝或改写 params、各类直调（同包、别包、方法值别名、方法表达式）均被杀死；既有并发测试在 master 与本分支上同样杀死去锁变异。审计补了线缆字节测试与守护的方法值分支，DESIGN.md §2 同步。
- [x] **P2-2 tab 状态按会话化**
  `lockedTabID` / `lastTabID` 改为 `map[string]int`，key 为 `sessionID(ctx)`；空会话统一用 `""` 作 key（保持旧客户端的全局行为）；`getActiveTabID(ctx, args)` 按会话解析，所有 handler 调用处传入 ctx。
  DoD：单客户端下行为不变；`lastTabID` 不再跨会话（B4 关闭）。
  执行记录（2026-12-19）：与计划原文的偏差——落地为 `map[string]*tabState`（`tabState{locked, last int}`，internal/mcp/server.go）而非 `map[string]int`：两项各一个 map 会让"锁与 last 同临界区读写"的 `withTabState` 无法一次拿到一对值，把两项拼进一个 int 又不可行，任务描述即按每项含两字段给出。`""` key 与按会话解析按原文落地。
  数据结构与访问器：`Server.mu` 仍保护全部状态；五个访问器加会话参数——`lockedTab(sess string) int`、`setLockedTab(sess string, id int)`、`lastTab(sess string) int`、`setLastTab(sess string, id int)`、`withTabState(sess string, fn func(locked, last int) (int, int))`（fn 仍在临界区内收到并返回该会话的 `(locked, last)`）；另有一个私有落点 `storeTabState(sess, locked, last)`（只能持锁调用）。读从不建条目：会话无条目时 `lockedTab`/`lastTab` 返回 0，`withTabState` 的 fn 不写时也不建项。
  调用点：非测试代码共 8 处——tools.go 7 处（`handleNavigate` 的 `lockedTab`/`setLastTab`、`handleLockTab` 两处 `setLockedTab`、`handleUnlockTab` 的 `withTabState`、`handleNewTab` 的 `lockedTab`/`setLastTab`，全部传所在 handler 的真实 ctx 的 `sessionID(ctx)`，无一处用 `context.Background()` 代替）+ server.go `getActiveTabID` 内 1 处 `withTabState(sessionID(ctx), …)`；`getActiveTabID` 的 13 处 handler 调用点签名未变（ctx 已随 P2-1 传入），active-tab 回退查询仍在临界区之外。
  map 有界策略：会话结束不会通知 server，故一项的 `locked` 与 `last` 都为 0 时由产生该状态的写入删除条目（如无 last 的 `unlock_tab`）；纯读不建条目。用例钉住：50 个只读会话 + 5 个只调租约工具的会话之后 `len(tabStates)==0`；navigate→lock→unlock 后条目保留（last 仍有意义）、lock→unlock（无 last）后条目删除。
  既有测试的机械适配（断言与检出力未动）：server_test.go 的 `TestGetActiveTabIDPriority` / `TestLockUnlockTabWithoutExtension` 与 concurrency_test.go 的两个并发用例，把裸访问器调用补上 `""` 会话参数（那里的 handler 全部用 nil ctx 调用，恰好对应 `""`），文件头注释同步；`make test-race` 语义不变。检出力确认：把 `setLastTab` 的写入临时改成无锁后 `go test -race -run TestConcurrentHandlerMixedTraffic` 立即报 DATA RACE（"去掉锁就 DATA RACE"保持），随后还原。
  新增 `internal/mcp/tab_state_session_test.go` 7 个用例：两会话各锁不同 tab 并发 `get_content` 线缆帧各自命中自己的 tab（`TestSessionLocksAreIndependentOnTheWire`，用 sendcmd_test.go 现成的 `startEchoExtension`）；A 的未加锁 navigate/new_tab 不影响 B 的 last 且 B 的 get_content 仍指向自己的 tab（`TestUnlockedNavigateAndNewTabAreSessionScoped`）；显式 `tab_id` 胜过本会话 last、`tab_id=0` 原样转发不被替换（`TestExplicitTabIDBeatsSessionLast`）；无会话调用方共享 `""` 一项、行为与改前一致且不漏进会话（`TestSessionlessCallersShareOneTabState`）；一个会话的 unlock 不影响另一个会话的锁（`TestUnlockTabOnlyAffectsItsOwnSession`）；map 不残留（`TestTabStateMapStaysBounded`）；两会话并发操作不同 tab 加无会话流量在 `-race` 下无数据竞争（`TestConcurrentSessionTabStateHasNoRace`）。带会话 ctx 复用 `lease_tools_contract_test.go` 的 `leaseSessionCtx`（`MCPServer().WithContext` + `server.NewInProcessSession`，与 session_test.go 同一构造，未自造 context key）；需要 new_tab 应答带 tab_id 的用例用本文件新增的 `tabbedExtension`（与 echoExtension 同构的假扩展，new_tab 依次发 minted id）。
  DoD 输出：`make lint`、`make test-race` 全绿（2026-12-19，全仓 7 包 ok）；grep 全仓非测试代码无 `lastTabID` / `lockedTabID`，`tabStates` 仅出现在五个访问器与 `storeTabState` 内部。
  审计（2026-12-19，针对 `399d005`；修复为之后的 4 个 `test:` / `docs(lease):` 提交）：① 行为等价——在 merge-base `321b04a` 与本分支各建一棵仓库外源码树，同一套 transcript harness（进程内 handler 直调 + 真实 Streamable HTTP 传输；19 个工具 × 4 组参数 × 3 种 tab 状态 × 7 种扩展应答 × 4 种 ctx，8 条状态序列各在 4 种 ctx × 8 种模式下重放，get_content 截断与一次 70s hub 超时）：**只用一个会话 key 的 8394 个用例 / 12833 次调用逐字节相同**（handlers 6388 用例、sequences 768、timeout 1、http 1237；同一棵树跑两遍亦相同）；真实二进制（go1.27.3 构建、隔离 HOME、回环端口、`timeout`）单会话 480 次调用同样逐字节相同（SIGTERM 退出 0）。多会话用例（进程内 9 条交错序列 × 3 状态 × 8 模式 = 216 例；HTTP 两条真实会话 + 不带会话头的调用 80 例）与 master 的差异落在 204 / 64 例，逐条都是"各自的 last / 锁互不影响"（并发 `get_content` 的线缆帧 `[22,22]→[11,22]`、别人的 unlock 不再清掉自己的锁、`new_tab` 不再被别人的锁拒绝……）；把 master 按会话分片（每个会话 key 一个 Server、共享 hub）得到的"完美隔离" oracle 与本分支**逐字节相同**（multi、http-multi），真实二进制两会话 30 次调用亦与"master 每会话一进程"的合并结果逐字节相同。灵敏度对照：navigate 的 `setLastTab` 改传 `""`、`getActiveTabID` 改按 `""` 解析两个变异体分别让 12 / 745 个单会话用例变化，且只变 session ctx 的用例。② 线缆与调用点——go/parser 扫全仓非测试代码：21 处（13 处 `getActiveTabID(ctx, …)` + 8 处访问器）全部传所在 handler 自己 ctx 的 `sessionID(ctx)`（或由它定义、之后未被改写的局部变量），`tabStates` 只在 `NewServer`、五个访问器与 `storeTabState` 里出现；生产传输上不带 `Mcp-Session-Id` 的调用被 mcp-go 以 404 拒绝，到不了 handler。③ 并发与有界——并发 / 会话用例 `-race -count=25` 无竞争；2 万个只读会话（4 万次调用）、5 万个只经读访问器的会话、5 千个只用租约工具的会话、5 千个 lock→unlock 会话之后 map 均为 0 项；导航过的会话各留一条、不再回收（3 万会话约 88 B/条）——map 的上界是"曾留下非零状态的会话数"，DESIGN §4.2 的"map 有界"已改成这个准确说法。④ 变异——36 项（五个访问器忽略会话、`getActiveTabID` 按 `""` 解析、不删全零项、删除条件写反 ×2、读建条目 ×3、写访问器丢另一字段 ×2、unlock 清 last、优先级调换、`tab_id=0` 被回退替换 ×2、锁判定失效、(locked, last) 对调、nil map、去锁 4 项、回调出临界区、8 个调用点 + 1 个 `context.Background()` 变体共 10 项传 `""`）在 `399d005` 上存活 8 项：navigate 的 `lockedTab`、`new_tab` 的三处、`lock_tab` 无 tab_id 路径写成 `""`，`lockedTab` / `lastTab` 读时建条目，`withTabState` 的回调在临界区外执行。补 6 个用例与调用点 AST 守护后 36/36 全杀、无一靠编译器：去锁 4 项由 `TestConcurrent*` 的 DATA RACE（并发 map 读写直接 fatal）杀死，`TestConcurrentSessionTabStateHasNoRace` 单独也杀得掉；回调出临界区由 `TestWithTabStateRunsFnUnderLock` 杀死；10 个调用点变异由守护 `TestTabStateCallSitesUseTheHandlerSession` 杀死，且全部同时被行为用例杀死。审计自己的两个测试缺陷同样由变异暴露并修正：under-lock 探针 `TryLock` 成功后没释放，会让被变异的实现死锁（挂到 go test 超时而不是失败）；"读不建条目"在 withTabState 之后才数 map，全零删除会掩盖读访问器建的空条目。⑤ 文档——勾选属实：P1.5-5(c) 的三行与 `sso-443-authorize.log` 的 10:54:41 / 10:56:31 / 10:58:19 相符，(a) 的 6 次重试（08:56:49 → 08:59:19）亦相符；DESIGN 的最小修正没有把 P2-3 / P2-4 写成已完成。
- [x] **P2-3 停止向扩展同步 lock；server 侧清锁**
  删除 `tools.go` 中向扩展下发 `lock_tab`（L734）与 `unlock_tab`（L763）的调用；每条命令显式携带会话解析出的 tab_id。在 `sendCmd` 里：响应为 `TAB_CLOSED` / `TAB_NOT_FOUND` 且该 tab 正是本会话锁定的 tab 时，清除该会话的锁（接管扩展原有的自动释放，background.js:432-439）。不带 `tab_id` 的 `lock_tab` 改由 server 用 `list_tabs` 的 active 项解析，不再借助扩展的 `lock_tab` 命令。`extension/` 不改动，其 `lock_tab` 命令在文档中标为 legacy。
  DoD：扩展不重载；锁定 tab 被关闭后该会话下一次操作不再指向失效 tab。
  执行记录（2026-12-19）：
  - 同步删除：`handleLockTab` 显式 tab_id 分支的 `lock_tab` 同步、`handleUnlockTab` 的 `unlock_tab` 同步全部删除，调用方可见文本逐字未动（`Tab locked: %d. …` / `Tab unlocked (was %d). …` / `No tab lock was active.`）。
  - **清锁判定错误码与计划的出入**：计划假设 `TAB_CLOSED` / `TAB_NOT_FOUND`。对 background.js 的核实结论——扩展从不发出 `TAB_CLOSED`（`git log -S TAB_CLOSED -- extension/` 亦无记录）；`NO_TAB`（L512/L647/L666）与 `TAB_NOT_FOUND`（L578）只在路由 tab_id 为 falsy/0 时抛出（"requires a tab_id" / "tab_id is required" / "No active tab found to lock"），对非零失效 tab 不会出现。真正的线上信号：chrome.tabs / chrome.scripting 对不存在 tab 的 reject 是无 `code` 属性的普通 Error，落进兜底 `code: err.code || 'UNKNOWN'`（L370/L402）→ 码 `UNKNOWN`，execute_js 的包装（L711-712）→ 码 `JS_EXECUTION_ERROR`，消息是 Chrome API 的文本（英文版为 "No tab with id: N."）。最终实现（`sendCmd` → `releaseLockIfTabGone`，server.go；开发实现靠匹配那条英文消息，审计改为下面这样）**不读任何消息文本**：`TAB_NOT_FOUND` / `NO_TAB` 是协议级"无此 tab"码，直接释放；**其它任何错误码**（`UNKNOWN` / `JS_EXECUTION_ERROR` / `TIMEOUT` / `ELEMENT_NOT_FOUND` / `TAB_CLOSED` / 计划没列到的任何码，无论带英文、非英文还是没有消息）都只向扩展发一次 `list_tabs` 核实——锁定 tab 不在返回的列表里才释放；仍在列表里、或 `list_tabs` 拿不到一份成功解析的数组（扩展断开、error status、数据不是数组）都保留锁（fail-safe，等下一条命令能证明 tab 已消失）。`TAB_CLOSED` 常量仍留在 protocol.go，错误码总表的全面修订留给 P2-6。
  - `sendCmd` 清锁：响应为 error status、`tabID > 0`、method 非 `lock_tab` / `unlock_tab` / `list_tabs`（后两者本身不带 tab 语义、`list_tabs` 是核实器，按方法显式排除，结构上不可能递归）时进入 `releaseLockIfTabGone`：① `tabID` 必须**此刻**就是本会话的锁（`sessionID(ctx)` 的条目），否则直接返回——显式 `tab_id`、未加锁会话的 last、tab 0 命令、连接钩子的 unlock 都不触发，也不多一次往返；② 确定码直接清，其它错误码经一次 `list_tabs` 核实（`tabListedByExtension`）。释放始终是 `clearLockedTabIfEqualTo` 的 compare-and-clear，在 `withTabState` 单临界区内完成——核实往返期间并发 `lock_tab` 到别的 tab 不会被覆盖；不动 `last`、不动其它会话；响应本身原样返回，调用方这一次仍看到自己的错误，下一次操作才解析到活 tab。**每条失败命令至多多一次 `list_tabs` 往返**，且只在"会话有锁且命令正好路由到锁定的 tab"时发生；tab 还在时的失败（如常见的 `ELEMENT_NOT_FOUND`）也付这一次往返。
  - 无 `tab_id` 的 `lock_tab`：server 用 `list_tabs` 的 active 项解析——`getActiveTabID` 末段解析抽成 `activeTabFromExtension(ctx) (id, tab, err)` 助手，`getActiveTabID` 回退与 `lock_tab` 两处复用，无复制粘贴；`getActiveTabID` 行为逐字节不变（`TestGetActiveTabIDPriority` 未动）。错误文本沿用现状最接近者：扩展未连接 → `Error: NO_EXTENSION_CONNECTED: Chrome Extension is not connected`（原 sendCmd 错误路径的文本）；无激活项 → `Error [NO_TAB]: No active tab found to lock`（原扩展 lock_tab 自己的文案，background.js L647）。`list_tabs` 返回 error status 的罕见路径也映射到后者（无可用激活项、fail-safe 不上锁），与 `getActiveTabID` 吞掉 status error 的既有口径一致。成功文本格式不变（title/url 取自 list_tabs 条目）。边界（审计补记）：`list_tabs` 的条目不带 windowId / 焦点信息，server 取列表中**第一个 `active` 项**；多窗口时不保证是焦点窗口的可见 tab（与 `getActiveTabID` 既有回退同口径；旧实现由扩展按 `currentWindow` 解析，没有这个歧义）。
  - **连接钩子**：`Hub.SetOnRegister(func())`（internal/ws/hub.go）；`RegisterClient` 在登记新客户端、释放 `h.mu` 之后以独立 goroutine 触发——锁外调用是结构性要求：钩子要发命令就得拿 `h.mu.RLock`（持锁调用必自死锁），且 NewClient 里 readLoop 在 RegisterClient 返回后才启动，阻塞登记会让 unlock_tab 的回包永远无人读。server 侧在 `NewServer` 设置钩子：扩展每次连接 best-effort 发一次 `unlock_tab`（tabID=0，忽略结果与错误；扩展未连接时不触发——钩子只在 RegisterClient 里发）。理由写入代码与 DESIGN：P2-3 起不再同步，但旧 server 写进扩展 `lockedTabID` 的锁会在 server 升级后残留，`resolveLockedTab`（background.js:304-318）会把所有无 tab_id 命令改道到它并以 `TAB_LOCKED` 拒绝 `new_tab`；这是部署后唯一仍向扩展发送 lock 类命令的位置，且只清不设。
  - 既有测试更新（全部因线缆上新增/移除帧，断言本身未动）：`sendcmd_test.go` 新增 `echoExtension.awaitConnectUnlock`（钩子帧落在 raw 与 frames 两个记录通道，先各消费一份），`TestSendCmdForwardsToHubVerbatim` / `TestSendCmdWireBytesVerbatim` 在 connect 后各补一行调用；`lease_tools_ws_test.go` 新增 `fakeExtension.awaitConnectUnlock`，`TestInputLeaseToolsSendNoWSCommand` 补一行调用（其"input_lease 工具不发任何帧"的断言未动）；`tab_state_session_test.go` 的 `wireTabIDs` 注释把已过时的"best-effort lock_tab 同步"例子改为"连接钩子的 unlock_tab"（逻辑未动）。其余既有测试零改动（含 `TestGetActiveTabIDPriority`、`TestLockUnlockTabWithoutExtension`、tab_state 7 例与并发 2 例）。
  - `internal/mcp/lock_server_side_test.go` 用例（开发 8 个 + 审计 5 个）：`TestHandlersSendNoLockCommandsOnTheWire`——19 个 WS 工具全部经 handler 驱动（含 lock / unlock 本身；审计补"已上锁会话的 unlock_tab"分支——原用例的 unlock 跑在没上锁的会话里，恢复那条同步的变异曾全包存活），线缆帧序列逐一比对：钩子的 unlock_tab 之后没有任何 handler 发出的 lock_tab / unlock_tab，序列之后也没有；`TestLockReleasedWhenExtensionReportsTabGone`——DoD 主证明（确定码路径）：锁定 tab 被 `TAB_NOT_FOUND` 拒绝后该会话锁清零、`last` 保持 7、另一会话的锁 99 不动、本次响应仍是原错误、下一次无 tab_id 的 get_content 线缆帧指向本会话 last=7；`TestLockReleaseFallsBackToActiveTabAndSparesUnlockedSessions`——无 last 的会话清锁后回退到 list_tabs 的激活 tab，未锁会话收到同样错误码时状态零变化；`TestLockReleaseVerdictTable`——18 个子例钉死"哪些应答清锁、花几次往返"（确定码 0 次往返；英文 / 非英文 / 无消息的 `UNKNOWN`、`JS_EXECUTION_ERROR`、`TIMEOUT`、`NAVIGATION_ERROR` 与计划假设的 `TAB_CLOSED` 在列表不含该 tab 时 1 次核实后清，空列表亦清；tab 仍在列表里不清；`list_tabs` error status / 非数组 / 断连不清）；`TestLockReleaseVerificationRoundTripBound`——往返上限：锁定 tab 上的失败命令恰好 [命令, list_tabs] 两帧、逐条重新计费不累积、列表确认后释放且没有第三帧；成功命令、tab 0 命令、别的 tab、未加锁会话、`lock_tab` / `unlock_tab` / `list_tabs` 方法都只有自己那一帧（此时列表已不含锁定 tab，按会话的锁而不是按路由 tab 判的实现在这里现形）；`TestLockReleaseCompareAndClearSurvivesRelockDuringVerification`——核实往返期间会话 re-lock 到 99，返回后锁仍是 99；`TestLockReleaseIsConfinedToTheCallingSession`——另一个会话与 `""` 项锁在同一个 tab 上也不动；`TestLockReleaseNeedsAReachableVerifier`——命令在途时扩展断开，核实发不出去，锁保留、线缆上没有 list_tabs；`TestLockTabWithoutTabIDResolvesActiveTabServerSide`——4 个子例：list_tabs 激活项锁定（线缆恰好 1 帧 list_tabs、0 帧 lock 类）、扩展未连接、无激活项、list_tabs error status；`TestConnectHookClearsLegacyExtensionLock`——预持锁的假扩展按 resolveLockedTab 路由（改道到 5000、拒绝 new_tab），连接后恰收到 1 次 unlock_tab、锁真被清（显式 tab_id 3001 命中 3001、new_tab 不再被拒），第二次连接再次恰好 1 次；`TestTablessUnlockNeverTouchesSessionState`——钩子那一帧 `unlock_tab`（`context.Background()`、tabID 0）即使被回 `TAB_NOT_FOUND` 也不读不写任何会话项、不建条目，无扩展时只是一次失败的发送；`TestRegisterClientWithoutHookSendsNothing`——未设钩子的裸 Hub 行为与改前一致；`TestConcurrentGoneTabReleasesOnlyItsOwnSessionLock`——两会话并发走核实路径，`-race` 干净。四个 stub 的 connect 统一经 `registerBounded`：登记 5 秒不返回即判失败并闩锁后续 connect——钩子若在持锁或登记路径上被调用是普通失败，而不是挂到包级超时。
  - DoD 输出：`make lint`（go vet ./…，退出 0）、`make test-race` 全绿（7 包 ok：cmd/server、internal/auth、internal/cli、internal/config、internal/lease、internal/mcp、internal/ws）；`git diff --stat origin/master..HEAD -- extension/` 为空（扩展未改动一个字节）。
  - 变基适配（rebase 到含 P2-2 审计提交的 master 后）：审计新增的 3 个测试是按"server 仍向扩展同步 lock"的旧行为写的，按 P2-3 新行为适配、未放宽任何守护——① `clearLockedTabIfEqualTo` 改为收 `ctx`（内部 `sess := sessionID(ctx)`，调用点传 `sendCmd` 自己的 ctx），让 `TestTabStateCallSitesUseTheHandlerSession` 的 AST 守护通过（原因：辅助函数用字符串参数收会话再调访问器正是守护要禁止的写法）；② `TestSessionLockConstrainsItsOwnNavigateAndNewTab` 补 `tabbedExtension.awaitConnectUnlock`，断言前消费连接钩子每次 connect 发的那帧 `unlock_tab tab=0`（原因：线缆上不再有 lock 同步帧，钩子帧成了精确 wireSummary 断言里的杂音，旧注释"best-effort lock_tab 同步"一并改写）；③ `TestLockTabWithoutTabIDIsSessionScoped` 的假扩展换成 list_tabs 带 active 项的新协议 stub（`startTabbedExtensionWithActiveTab`：active 项首次 55、其后 77）（原因：不带 `tab_id` 的 `lock_tab` 改由 server 解析 `list_tabs` 的 active 项，旧 stub 的 echo 应答解析不出 active 项；旧 `[55 0]` 是"list_tabs 无 active 项"的产物，新断言 `[55 77]` 钉死"A 被锁钉在 55、B 自由跟新 active 项"，A 的锁若漏进 B 的路由则 B 也命中 55 而失败）。三个变异（`handleNavigate` / `handleNewTab` / 无 `tab_id` 的 `handleLockTab` 把 `sessionID(ctx)` 换成 `""`）各在仓库外副本复核一次，对应测试仍失败（M1 线缆 `new_tab tab=0` ≠ `navigate tab=5`；M2 拒绝文案缺失且帧到了扩展；M3 `lockedTab(vis-A)=0` 且线缆 `[77 77]`），检出力未削弱；`make lint` / `make test-race` 全绿。
  - 审计（2026-12-19，针对 `7f1666d`；修复为其后的 `fix:` / `test:` / `docs(lease):` 提交）：① **行为差异恰好是声明的那些**——merge-base `a28da51` 与本分支各建一棵仓库外源码树，同一套 transcript harness（进程内 handler 直调 + 真实 Streamable HTTP 传输；19 个工具 × 4 组参数 × 3 种 tab 状态 × 10 种扩展应答 × 4 种 ctx，8 条状态序列 × 11 种模式，9 条多会话序列，get_content 截断与一次 70s hub 超时）。P2-3 审计给 harness 加了三种扩展应答与连接帧记录：`gone`——只有 tab 11/22/33 存在，其它 tab 一律回**非英文消息**的 `UNKNOWN`；`kept`——每条命令都回**无消息**的 `TIMEOUT`，但 `list_tabs` 仍列出该 tab；`dropcmd`——答连接钩子那一帧、在第一条 handler 命令上断开（原 `drop` 模式在带钩子的树上被钩子那一帧吃掉）；连接后由 rig 等到钩子那一帧再开始计量，记为每个用例的 `connect_wire`（原 harness 下分支树跑两遍不逐字节相同——钩子帧随机落进第 0 步；修后两棵树各自跑两遍均相同）。**13914 对用例 / 24290 条调用记录逐条归类，未归类差异 0。** 归类（按用例对）：连接帧 3610——每个连了扩展的用例恰一帧 `unlock_tab tab_id=0`、master 为空，`none` 模式两边皆空；除连接帧外逐字节相同 10304（其中 `none` 模式 1283 对完全相同）；handler 不再发 lock 同步 819 对 / 1535 条记录（master 侧多出 `lock_tab` / `unlock_tab` 帧，其余全同）；随之 190 对（120 对：被删的那一帧在 drop 类 stub 上触发了断开，master 侧此后显示未连接；70 对：断开因此后移一步）——stub 的 drop-on-first-frame 设计所致，不是行为差异；不带 tab_id 的 `lock_tab` 改走 `list_tabs` 713 对（master 发 `lock_tab`、分支发一帧 `list_tabs`；锁定 id 与返回文本随之不同——成功应答下 55（Locked — https://locked.example/）→ 22（B — https://b.example/），失败应答下 master 是扩展 lock_tab 的错误码 / 文案、分支是 `Error [NO_TAB]: No active tab found to lock`），其后续 139 对与"把该步换成显式 `lock_tab(tab_id=22)`"的 oracle 变体逐条相符；核实往返 742 对 / 1142 条记录（分支线缆 = master 线缆 + 一帧 `list_tabs tab_id=0`，文本与状态全同，出现在 `error` / `exterr` / `kept` 模式）；清锁 256 对 / 266 条记录（`gone` 模式：同一条命令、同一应答、`locked_after` master 非零 → 分支 0，`last` 不变），其后 66 对与"master 在该步之后插入一条 `unlock_tab`"的 oracle 变体逐条相符（多会话序列按记录自己的会话选变体，`m8` 同时含解析与清锁，用 `l22i` 变体）；分支 `drop` 模式 1283 对与 master 的 `none` 模式逐字节相同；分支 `dropcmd` ↔ master `drop` 同上归类。另有两条正向要求：`gone` 模式下每条路由到已不存在的锁定 tab 的命令都必须清锁，`gone` 之外不得出现清锁。**原提交 `7f1666d` 在同一 harness 下有 389 处"路由到已关闭的锁定 tab 却没清锁"**（非英文消息路径），其余差异与上面相同——即下面②修正的内容。灵敏度对照（分支 + 变异，只跑 sequences / multi，对 master 归类）：清锁整体禁用 → 162 处"应清未清"；恢复 unlock 同步 → 543 条未归类；清锁时连 `last` 一起清 → 282 条；不带 tab_id 的 `lock_tab` 锁到第一个条目 → 320 条；钩子触发两次 → 1230 条（每个用例两帧连接帧）。真实二进制（go1.27.3 构建、隔离 HOME、回环端口、`timeout` 父进程）经真实 WS / HTTP：master / 分支各 1698 次调用（840 次基础 + 858 次 oracle 变体），SIGTERM 退出 0，两边各自跑两遍逐字节相同；逐条归类未归类 0（连接帧 6、lock 同步 24、不带 tab_id 的 lock_tab 20 及其后 9、核实 5、清锁后 3、`drop`≡`none` 8）；原提交二进制在同一流程里留 1 处"应清未清"。② **清锁改为与语言环境无关**：原实现靠 `UNKNOWN` / `JS_EXECUTION_ERROR` + 英文消息 "No tab with id" 判定，harness 换成非英文消息一跑即现形（389 处）。改为确定码直接清、其它错误码经一次 `list_tabs` 核实（设计见上面两条），往返上限、re-lock 期间的 compare-and-clear、别的会话与 `""` 项锁在同一 tab、扩展在途断开各补用例。③ **连接钩子**：hub 层新增 3 个用例（`internal/ws/hub_register_test.go`）——每次登记恰触发一次、第二次连接再一次、`RegisterClient` 在钩子仍阻塞时就返回、钩子运行期间 `HasClient()` 5 秒内可得（`h.mu` 未被持有）、钩子里经 hub 发命令能到达扩展、不设钩子或置 nil 的 Hub 行为如旧。只读核对 background.js：`unlock_tab` 在 `BACKGROUND_METHODS` 与 `LOCK_IMMUNE_METHODS` 里，`resolveLockedTab` 对它原样放行，`handleUnlockTab()` 不取参数即清 `lockedTabID`——钩子发的 `params` 省略、`tab_id:0` 的帧被接受并清锁。钩子的 `sendCmd(context.Background(), …, 0)`：tabID 0 进不了解锁分支，`sessionID(ctx)` 根本不被求值（`TestTablessUnlockNeverTouchesSessionState`）。原实现的三个 stub 同步调用 `ws.NewClient`，钩子若在持锁时被调用会挂到包级超时而不是失败——"5 秒 await 即死锁检测器"当时并不成立；四个 stub 改经 `registerBounded` 后，该变异 30 秒内被 ws 层的 5 秒有界等待与 mcp 包的首个 connect 杀死。④ **变异**：34 项（清锁 20：整体禁用、连 last 清、清所有别的会话、只清同 tab 的别的会话、清到 `""`、不做 compare、tab 0 命令按会话的锁判、lock/unlock 方法触发、list_tabs 方法触发、tab 在列表判成消失、不在列表判成还在、传输失败 / error status / 非数组也清、去掉预检、忽略确定码、所有码当确定码、核实两次、改写响应、成功响应也进判定；不带 tab_id 的 lock_tab 4：锁第一个条目、存到 `""`、不上锁、锁相邻 id；恢复同步 3：lock_tab 同步、unlock_tab 同步、改回扩展的 lock_tab；钩子 7：不触发、触发两次、锁内同步、锁外同步、server 不装钩子、钩子发 lock_tab、钩子带 tab_id）在仓库外副本上 **34/34 全杀、无一靠编译器**。只被一个用例杀死的变异：不做 compare → `TestLockReleaseCompareAndClearSurvivesRelockDuringVerification`；tab 0 命令按会话的锁判、lock/unlock 方法触发、list_tabs 方法触发、去掉预检 → `TestLockReleaseVerificationRoundTripBound`；tab 在列表判成消失、非数组也清、忽略确定码 → `TestLockReleaseVerdictTable`；锁第一个条目、改回扩展的 lock_tab → `TestLockTabWithoutTabIDResolvesActiveTabServerSide`。补用例之前存活的两个：传输失败也清（list_tabs 发不出去）→ `TestLockReleaseNeedsAReachableVerifier` 与 `TestTablessUnlockNeverTouchesSessionState`；恢复 unlock 同步 → `TestHandlersSendNoLockCommandsOnTheWire`（补"已上锁会话的 unlock_tab"之前它全包存活）；钩子在锁内 / 锁外同步 → ws 层 `TestOnRegisterFiresOncePerConnectionOutsideTheLock`（5 秒有界等待）。其余由 `TestLockReleaseVerdictTable`、`TestLockReleasedWhenExtensionReportsTabGone`、`TestLockReleaseIsConfinedToTheCallingSession`、`TestLockTabWithoutTabID*`、`TestConnectHookClearsLegacyExtensionLock` 与 P2-2 的调用点守护 `TestTabStateCallSitesUseTheHandlerSession`（未改动、未放宽）杀死。"只去掉 `tabID <= 0` 判断"是等价变异（锁永不为 0，tab 0 永不等于会话的锁），换成 L07 才是真破坏。⑤ **文档**：DESIGN §3.1 改写清锁判定（不再提消息匹配）；DESIGN §5 与 README 错误码总表的 `TAB_CLOSED` 行加"扩展从不发出"的最小批注——`internal/ws/protocol.go` 的 `ErrCodeTabClosed` 常量与 `ErrorCodes` 条目已无来源，留给 P2-6 的总表清理统一处理。⑥ DoD：`gofmt`（本 PR 触碰的 Go 文件无偏差）、`make lint`、`make test-race`（go vet / go test -race，go1.27.3 下 7 包 ok）。
- [x] **P2-4 强制钩子与调用点**
  新增 `checkFrontendLease(ctx, toolName) (warn string, err error)`，拒绝集合严格等于 §2.3 四项：`switch_tab`、`new_tab`、未加锁的 `navigate`、目标为可见 tab 的 `close_tab`（可见性取 `list_tabs` 的 `active`）。`advisory`：响应末尾追加 `Warning [LEASE_HELD]: …`，并写一行 `[input_lease]` 日志（工具名、调用会话、当前持有者）。`strict`：无人持有 → `Error [LEASE_REQUIRED]: acquire the input lease before <tool>`；他人持有 → `Error [LEASE_HELD]: …`；两种情况都不执行。调用方是持有者时直接放行。
  DoD：后台通道工具与 `lock_tab` / `unlock_tab` 在任何模式下都不经过此钩子。
  执行记录（2026-12-19）：落地为 `internal/mcp/lease_enforce.go`（钩子 + 门控辅助 + 日志 + 警告拼接）与 `internal/mcp/lease_enforce_test.go`（全部用例），调用点改在 `internal/mcp/tools.go` 四个 handler，日志落盘字段挂在 `Server.leaseLogW`（internal/mcp/server.go，nil = os.Stderr）。未新增依赖；`extension/`、CLI、配置项均未动。
  钩子语义（§3.6 的实现形态，`mode` 读 `s.cfg.InputLease.Mode`）：

  | mode | 调用方是持有者 | 无人持有 / 他人持有 → 返回 | 线缆 | `[input_lease]` 日志 |
  |---|---|---|---|---|
  | `off`（默认） | — | `("", nil)`，立即返回：不读租约、不写日志、不加任何线缆帧 | 与改动前逐字节相同 | 无 |
  | `advisory` | `("", nil)` 放行，无日志 | 执行；响应**末尾**追加 `Warning [LEASE_HELD]: holder=… purpose=… expires_in_s=…`（他人持有）或 `Warning [LEASE_REQUIRED]: the input lease is not held by this session; strict mode would reject <tool>`（无人持有）；工具自身文本（成功或它自己的错误文本）逐字节不变 | 与改动前相同 | 恰一行，`verdict=warn` |
  | `strict` | `("", nil)` 放行，无日志 | 不执行，返回 `Error [LEASE_REQUIRED]: acquire the input lease before <tool>`（无人持有）或 `Error [LEASE_HELD]: holder=… purpose=… expires_in_s=…`（他人持有，与 lease_tools 的 `leaseToolResultError` 复用同一格式化函数 `leaseHeldStatusText`） | 被拒调用**零工具命令** | 恰一行，`verdict=reject`（他人持有）/ `reject_required`（无人持有） |

  日志行格式（P2-8 观察期逐条归因的唯一依据；也写在 lease_enforce.go 顶部注释）：`[input_lease] mode=<m> tool=<t> session=<s> verdict=<v> holder=<h> purpose=<p> expires_in_s=<n>`——前缀后恰好七个 `key=value`，字段顺序固定、每个字段必出。mode ∈ {advisory, strict}（off 永不写）；verdict ∈ {warn, reject, reject_required}（warn 覆盖 advisory 的两种情形；acquire 要求 holder 非空，故 holder 为空即无人持有）；session 为 `sessionID(ctx)`（无会话为 `""`）；holder / purpose / expires_in_s 描述当前租约（无人持有时为 `""` / `""` / `0`）。**解析规则（审计后定稿，P2-8 的查询按它写）**：值要么是裸 token——非空、仅可打印 ASCII，且不含空格、`"`、`=`、`\`（如 `aws-sso-auth`、`mcp-session-<uuid>`、`120`），按空格切分、再按第一个 `=` 切分即可；要么是 JSON 字符串字面量（`encoding/json`，`strconv.Unquote` / `json.Unmarshal` 可解）——空值写作 `""`，含空格 / 引号 / `=` / 反斜杠 / 换行 / 制表 / 非 ASCII 的值加引号转义（换行转义成 `\n`，一条判定始终是**一个物理行**）。holder 与 purpose 超过 256 个 rune 时截断并以 `…` 结尾，整行恒小于 4 KiB（PIPE_BUF）。示例：`[input_lease] mode=advisory tool=switch_tab session=mcp-session-3f2a1b4c-5d6e-4f70-8a9b-0c1d2e3f4a5b verdict=warn holder=aws-sso-auth purpose="AWS SSO 续期" expires_in_s=120`。整行在 `Server.leaseLogMu` 下**一次 `Write`** 写入 stderr，并发判定不交错。审计前的实现把值裸渲染：CLI `--purpose` 带空格时无法按 key=value 切分，带换行时一条判定被拆成两个物理行。
  调用点恰好四处（tools.go；`TestFrontendLeaseCallSites` 用 go/parser 守护"非测试代码恰好这 4 处、每处 1 次"）：① `handleSwitchTab`：tab_id 校验之后、第一条 `switch_tab` 线缆命令之前，顶层无条件；② `handleNewTab`：TAB_LOCKED 拒绝之后（被锁拒绝本来就不执行，不经过钩子）、第一条 `new_tab` 命令之前，顶层无条件；③ `handleNavigate`：`if locked != 0 {…}` 加锁分支**之后**的未加锁分支（守护测试断言调用点所在顶层语句序号大于该 if；已加锁的 navigate 属后台通道不经过钩子）；④ `handleCloseTab`：目标 tabID 解析之后、`close_tab` 命令之前，嵌在 `closeTabNeedsLeaseCheck` 的 if 门控内。其余 19 个注册工具（后台通道 10、只读 3、`lock_tab`/`unlock_tab`、租约 4）一律不经过——`TestFrontendLeaseRegisteredToolsEnum` 对全部 23 个注册工具枚举：strict + 无人持有 / 他人持有时被拒的恰好是那 4 个的前台形态，其余照常执行且 `[input_lease]` 行数为 0；`TestFrontendLeaseNonHookToolsMatchOff` 证明这 19 个在 advisory / strict × 无人持有 / 他人持有下文本与线缆帧与 off 逐字节相同。
  `close_tab` 的可见性判定与额外往返：`closeTabNeedsLeaseCheck` 在 mode≠off 且调用方非持有者时判定目标是否可见——**`tab_id: 0` 即可见 tab**：扩展的 `handleCloseTab`（extension/background.js）收不到 tab id 时关闭当前窗口的激活 tab，server 的 `getActiveTabID` 又把显式的 `tab_id: 0` 原样转发（"关当前 tab"正是 agent 最自然的写法），active-tab 回退失败时也落到 0，所以目标为 0 时门控直接判可见、不发 `list_tabs`（审计前它把 0 与 active 项比较后判成后台 tab，strict 下非持有者可以用 `close_tab {tab_id: 0}` 关掉可见 tab）；其余目标发一次 `list_tabs`，取 active 项与目标 tabID 比对——相等（或**无法判定**：扩展未连接、`list_tabs` 出错 / 非 error 状态、无 active 项）才进钩子；判定为后台 tab 则完全不进钩子（无日志无拒绝）。无法判定按"可见"处理的原因：close 本来也会失败，且钩子是否生效不应依赖扩展在线。off 下门控立即返回 false，不加任何线缆帧。与计划原文的两处出入：**① advisory 无人持有时也追加警告**——计划 §3.6 只写了 `Warning [LEASE_HELD]`，实现按本任务规格补了 `Warning [LEASE_REQUIRED]`（文本告诉 agent strict 会拒它），日志 verdict 仍是 warn；**② 持有者的 `close_tab` 不发那次可见性 `list_tabs`**——门控先读一次 Status（钩子内再读一次，两者之间租约可能变化，verdict 总以较后一次为准，对协调门无害），否则持有者的线缆会多一帧、违反"持有者与 off 完全相同"。附带代价：strict 被拒的 `close_tab` 线上可能有门控自己的那次 `list_tabs`（判定钩子是否适用所需；目标为 0 时没有），但永远没有 `close_tab` 帧；mode≠off 时每次 `close_tab` 至多多一次 `list_tabs`（目标为 0、持有者与 off 除外）。这次 `list_tabs` 是前台工具唯一的阻塞点：扩展挂死时它在 hub 的固定命令超时（`default_timeout` 不小于 10s 时取它，否则 60s，再加 10s 网络缓冲——默认配置 30s 即 40s；原注释写成 `max(default_timeout, 60s) + 10s`，已更正）返回错误 → 可见性未知 → 按可见处理，advisory 下随后的 `close_tab` 命令再等一次超时（最坏约两倍超时）；钩子本身不等待租约。
  警告的追加方式：`appendLeaseWarning` 把警告拼进结果**唯一的 TextContent**（`原文本 + "\n\n" + 警告`），不新增 content 条目——客户端读到的顺序是"工具结果 → 警告"，`TestFrontendLeaseWarningRidesInTheResultText` 断言条目数仍为 1、工具自身错误文本（如扩展未连接）也逐字节保留且警告跟在其后；warn 为空时原结果原样返回，不动任何字节。
  测试（`internal/mcp/lease_enforce_test.go`，复用 `leaseSessionCtx` / `leaseCall` / `failureRecorder` / `joinGoroutines` 等既有夹具，新增 `enforceExtension` 假扩展——list_tabs 应答固定 tab 表（55 可见 / 77 后台，可注入错误应答）、get_content 应答固定串、其余 echo、new_tab 发 minted id）：矩阵 3 模式 × 4 工具 × 3 身份（off 行的文本与线缆按假扩展行为绝对拼写，不相对基线）；边界 8 例（加锁 navigate 跳过钩子、锁定 new_tab 先于钩子、后台 close 跳过钩子、可见 close 进钩子、扩展不可达按可见、list_tabs 错误按可见、持有者 close 无额外往返、off 无额外往返）；全部 23 工具枚举（strict × 两种非持有身份）；19 个非钩子工具与 off 的逐字节等价（advisory / strict × 两种身份）；日志行格式 / 每判定恰一行 / off 与持有者零行 / 无会话 session= 为空 / 先于钩子的拒绝（坏参数、TAB_LOCKED）零行；go/parser 守护（`checkFrontendLease` 恰定义一次、引用恰 4 处——按 **selector** 匹配，直接调用须传所在 handler 自己的 ctx 与它自己的工具名，方法值 / 方法表达式 / 包装函数都算引用；navigate 调用在加锁分支之后、close_tab 调用在 `closeTabNeedsLeaseCheck` 的 if 内、switch/new 顶层无条件——变异验证：第 5 处调用的直接 / 方法值 / 方法表达式 / 包装函数四种写法与移入加锁分支的调用均被守护杀死）；审计补的用例：`close_tab {tab_id: 0}` 的 3 模式 × 身份 × 扩展在线 / 离线（`TestFrontendLeaseCloseTabZeroIsTheVisibleTab`）、日志行精确文本与往返 / 畸形行拒绝（`TestFrontendLeaseLogLineFormat`）、自由文本经钩子仍是单行且可解析（`TestFrontendLeaseLogCarriesFreeText`）、一次 Write 一行（`TestFrontendLeaseLogIsOneWritePerLine`）、并发判定不交错（`TestFrontendLeaseLogConcurrentVerdictsDoNotInterleave`，无锁记录器在 `-race` 下验证钩子自己串行化）、CLI 持有（`lease_id` token、无会话）的租约对 MCP 会话的 LEASE_HELD（`TestFrontendLeaseCliHeldLeaseGatesMcpSessions`）、过期后持有者变 LEASE_REQUIRED（`TestFrontendLeaseExpiryTurnsTheHolderIntoNobody`）、off 下前台工具不读租约（`TestFrontendLeaseOffReadsNoLeaseState`，用计数时钟观察）；strict 下被拒会话与后台会话并发 `-race -count=3` 无竞争。既有测试零改动。真实 HTTP 传输端到端留 P2-5。
  off 逐字节等价证明：除上述用例（off 行绝对断言、19 工具三模式等价）外，另用一份自包含临时 harness（只用合并基点已有夹具）分别在 `a28da51` 与本分支驱动全部 23 个注册工具 × {扩展连接, 未连接}，off 下工具文本与线缆帧 **diff 逐字节相同**（acquire 的随机 lease_id 归一化），harness 用后即删未入库。工具描述的 4 句新增（任务要求）是 off 下唯一可见差异（`tools/list`）。审计的独立复核见下。
  DoD 输出：`make lint`、`make test-race` 全绿（2026-12-19；审计在修复后的提交上以 `GOFLAGS=-count=1` 重跑并以 CI 钉的 go1.27.3 复核 lint / test-race / gofmt，均全绿——`gofmt -l` 只列出本 PR 未触碰的 `internal/ws/*.go` 既有偏差）；`git status` 干净，未 push。
  审计（2026-12-19，针对 `d63a0cf`；修复为其后的 `412c3ed`（日志行）、`5b6a3aa`（`tab_id: 0`）、`8728fd0`（守护与用例）与本次 `docs(lease):` 提交）：
  **① off 逐字节等价**——skill 的 transcript harness（进程内 handler 直调 + 真实 Streamable HTTP 传输：19 个 WS 工具 × 4 组参数 × 3 种 tab 状态 × 7 种扩展应答 × 4 种 ctx，8 条状态序列，get_content 截断与一次 70s hub 超时）在 merge-base `a28da51` 与本分支各跑两遍：8690 个用例 / 16273 次调用 / 11013 帧**逐字节相同**（六类 transcript 的 sha256 一致）。另加一份 P2-4 专用 harness（已入审计 skill：`equiv_p24_harness_test.go` + `p24_check.py`）驱动**全部 23 个注册工具**（19 个 WS 工具 × 4 组参数 + 4 个租约工具 × 4 组参数，每次调用前重置 tab 状态）：进程内 off × 7 种扩展应答 × 3 种 tab 状态 × 7 种（身份 × ctx）= 147 个场景 / 13524 次调用，真实 HTTP 48 个场景 / 4416 次调用，另 4 条租约流转序列（持有者中途 release、A→B 交接、冻结时钟上的过期、CLI 持有）——进程内 transcript 与 master **字节相同**（sha256 `00a89176…`），HTTP 仅 `tools/list` 的 4 句工具描述不同；master 在 off / advisory / strict 三种 mode 下三种 transcript 全部相同（master 没有任何代码读 `mode`）。真实二进制（go1.27.3 构建、隔离 HOME、回环空闲端口、`timeout` 父进程，SIGTERM 退出 0）：19 个 WS 工具 480 次调用仅 `tools/list` 一行不同；23 个工具 × 18 个场景 1656 次调用，master / 本分支 / 修复后三者相同（只归一化时间戳、会话 id 与随机 `lease_id`）。
  **② 矩阵**（3 模式 × 4 工具 × 持有者 / 无人持有 / 他人持有 / CLI 持有，进程内与真实 HTTP；CLI 持有即用 `lease_id` token、无会话的租约，进程内直接向 Manager 登记，不依赖真实 CLI）：advisory / strict 下持有者的 1932 条记录与 off 逐字节相同（无警告、无日志、无额外帧）；19 个非钩子工具的 9576 条记录在所有身份、所有模式下与 off 相同且零 `[input_lease]` 行；1146 个非持有者判定（advisory）与 1146 个（strict）的文本、线缆帧、日志字段全部符合上表——strict 被拒调用线上没有工具命令，advisory 工具自身文本逐字不变且警告在末尾；已加锁的 navigate 与后台 tab 的 close_tab 不进钩子；`close_tab` 的额外 `list_tabs` 只在 mode≠off、调用方非持有者且目标非 0 时出现。拒绝集合：对全部 23 个注册工具枚举 strict × 无人持有 / 他人持有 / CLI 持有 × 有会话 / 无会话，被拒的恰为四个前台形态。CLI 持有场景：MCP 会话在 strict 下得 `Error [LEASE_HELD]: holder=aws-sso-auth purpose=aws sso renew expires_in_s=300`、advisory 下带同名警告，无会话的调用方同样不是持有者；token 本身对 renew / release / status 的授权不变。
  **审计发现并已修复的缺陷**：(a) **拒绝集合有洞**——`close_tab {tab_id: 0}` 绕过钩子：扩展收到 tab id 0 时关闭当前窗口的激活 tab，门控却把 0 与 active 项比较后判成后台 tab，strict 下非持有者照样关掉可见 tab（原提交在进程内 24 个、真实 HTTP 12 个场景格复现）；(b) **日志行不可机器解析**——原提交把值裸渲染，purpose 含空格时进程内 374 行、HTTP 97 行全部无法按 key=value 切分，含换行时同样数量的判定被拆成两个物理行；现按上面的解析规则渲染并一次 Write；(c) **AST 守护只匹配调用**——`check := s.checkFrontendLease` 这类方法值的第 5 处引用守护放行，只有行为用例能杀；现按 selector 匹配。另：调用点守护原不校验 ctx 与工具名字面量，现一并钉住。
  **③ 变异**（仓库外副本，`go test -race ./internal/mcp/`）：原提交 `d63a0cf` 37 项中 36 项被开发者的用例杀死，**1 项存活**——off 下也读租约状态（外部不可观察，需计数时钟才能看到）；方法值第 5 处调用被行为用例杀死但守护漏杀。修复后 `8728fd0` 上 **67 / 67 被用例杀死、无一靠编译器**：四个调用点各删一个、第 5 处调用的直接 / 方法值 / 方法表达式 / 包装函数写法、navigate 的调用挪进加锁分支；持有者判定取反、strict 先执行再报错（四个工具各一）、strict 只写日志不拒、strict 的 Held 判定取反、advisory 丢警告 / 无人持有不追加 / 警告插在工具文本之前 / 分隔符 / 另起 content 条目 / 当成 strict 拒绝、new_tab 成功路径丢警告；off 读租约、off 写日志、off 下 close_tab 多发 `list_tabs`；可见性取反、未知可见性判后台、取非激活项、忽略可见性、持有者也发 `list_tabs`、门控把 advisory 当 off、close_tab 钩子写成 switch_tab；日志缺字段 ×4、重复两行 ×2、verdict 对调、session 写死、LEASE_HELD / LEASE_REQUIRED 文本改坏 ×3；渲染器 21 项（不加引号、裸值放行引号 / 等号 / 反斜杠 / 空格 / DEL / 非 ASCII、空值不加引号、不截断 / 截断位差一 / 截断标记丢失、拆成两次 Write、去互斥锁、字段顺序对调、HTML 转义、expires 差一、行尾换行缺 / 多、前缀改写、两种分隔符改写）；`tab_id: 0` 判定删除 / 取反。去互斥锁由 `TestFrontendLeaseLogConcurrentVerdictsDoNotInterleave` 的 DATA RACE 杀死，off 读租约仅由 `TestFrontendLeaseOffReadsNoLeaseState` 杀死，`tab_id: 0` 仅由 `TestFrontendLeaseCloseTabZeroIsTheVisibleTab` 杀死，方法值第 5 处调用现由守护 `TestFrontendLeaseCallSites` 杀死；`TestTabStateCallSitesUseTheHandlerSession` 在每个变异体下照常通过。
  **④ 并发与失败路径**——`-race -count=25`（租约钩子 / 并发 / 会话 / 租约工具用例）与 `-race -count=100`（两个并发用例 + 一次 Write）无竞争。扩展未连接时 strict 的被拒工具仍返回租约错误而不是"扩展未连接"（显式 `tab_id` 的 `close_tab` 亦然）；唯一例外是不带 `tab_id` 且无锁 / last 的 `close_tab {}`——目标解析先于门控，报扩展未连接。钩子不等待租约也不等待扩展；唯一的阻塞点是 `close_tab` 门控的那次 `list_tabs`（超时行为见上）。
  **⑤ 文档**——PRODUCT.md 两处过时陈述（"强制行为随 P2 落地""当前仅 off 生效"）已改；OPERATIONS §3.7 补 `LEASE_REQUIRED` 与日志行；本记录里两处悬空引用（"§11.4 第 4 点""§11.4 尾部输出记录"）已去掉。P2-5 及之后各项的勾选状态未动（P2-8 条目下补了一条"会话 ID 不指名客户端"的归因注意）。
- [x] **P2-5 隔离与强制模式测试**
  用例：两客户端各自 lock 不同 tab，并发 `get_content` 各自命中自己的 tab；A 的未加锁 `navigate` 不影响 B 的 `lastTabID`；advisory 下非持有者 `switch_tab` 执行成功、带警告且产生 `[input_lease]` 日志行；strict 下无人持有返回 `LEASE_REQUIRED`、他人持有返回 `LEASE_HELD`，持有者不受影响；strict 下后台通道工具与 `lock_tab` 永不被拒；空会话回退全局行为。
  DoD：`make test-race` 全绿；§7 的 P2 行逐条核对。
  执行记录（2026-12-19；**以下为审计后的最终状态**，原提交 `77475ef` 的首轮自查见本条目末尾的审计记录）：新增**端到端层**——外部测试包 `package mcp_test`（与 `internal/cli` 的导入不构成环）的三个文件：`internal/mcp/e2e_lease_test.go`（夹具与场景 ①–⑧）、`e2e_invariants_test.go`（I2–I7 的证据与不变量对照表）、`e2e_modes_test.go`（拒绝集合、advisory 全形态、会话化 tab 状态的剩余路径、CLI 边界——审计补）。进程内用例（P2-2/P2-4 的矩阵、枚举、AST 守护）不重复——本层只断言无缝全路径上可见的东西。架构：**真实组件** = `mcp.NewServer`（全部 23 个工具）+ 生产接线 `mcp.NewStreamableHTTPHandler`（经 `auth.HTTPMiddleware` 挂在 `/mcp`）+ 每用例多个真实 mcp-go 客户端会话（各自 `initialize`、独立 `Mcp-Session-Id`）+ 真实 CLI（`cli.Run` 全路径、`-c` 指向临时配置文件、`t.Setenv("HOME", t.TempDir())` 一次性隔离，`HB_*` / `HERMES_BROWSER_CONFIG` 全部置空）+ 真实配置加载（I6 用 `config.LoadFrom` 读一份**没有 `input_lease` 段**的文件，HOME 同样隔离）；**假组件** = 一只脚本化的假扩展（真实 `ws.NewClient`/hub 注册路径，可变的 tab 表、可消失 / 可损坏的 tab、`list_tabs` 可按需报错、可断开重连、逐帧记录）+ 服务端 stderr 捕获（`os.Stderr` 换成一个临时文件：写入同步完成，handler 应答之前那一行已在文件上，调用返回后读回文件即可断言"自调用返回起恰 N 行"；`[input_lease]` 行用独立实现的文法解析器解析，不与 `leaseLogValue` 共享代码，七个字段逐一比对）+ 请求日志（每个 `/mcp` 请求的方法、`Mcp-Session-Id`、工具名、状态码；`tools/call` 到达即计数，供需要等一个会阻塞的调用的用例使用）。每个工具调用返回后其帧已全部记录（桩先记录后应答），帧断言一律用 `assertWire` 钉"数量 + 方法 + tab + 顺序"，文本断言逐字，等待全部是带 deadline 的轮询；仅有的两处定时窗口见审计记录。**会话真实性的证据**：凡有两个调用方的用例，都从请求日志断言相关工具调用携带了预期数量的、互不相同且非空的 `Mcp-Session-Id`（`assertDistinctSessions` / `onlySessionOf`）——持有者与被拒 / 被警告的调用方各是一个会话，CLI 的每次调用各是一个新会话，日志行的 `session=` 等于调用会话的 ID。
  场景 → 用例（`TestE2E*` 均在 `internal/mcp/e2e_*_test.go`）：① 双客户端锁不同 tab 并发 `get_content` 各自命中 → `TestE2ETwoSessionsLockDifferentTabsConcurrently`（帧 tab 集合 {11,22} + 各自内容文本 + 两个会话 ID 互异）；② A 未加锁 navigate 不影响 B → `TestE2EUnlockedNavigateStaysSessionScoped`（B 的 `get_content` 线缆与文本都指向 B 自己 mint 的 tab）；③ advisory → `TestE2EAdvisoryWarnsAndLogs`（switch_tab：他人持有 `Warning [LEASE_HELD]` / 无人持有 `Warning [LEASE_REQUIRED]`，工具原文在前、空行分隔，stderr 每判定恰一行）+ `TestE2EAdvisoryWarnsOnEveryForegroundTool`（审计补：§2.3 的六种前台形态 × 无人持有 / 他人持有 = 12 个子测试——工具原文逐字在前、恰一个空行、恰一条警告，线缆照常执行，stderr 恰一行七字段、`session=` 等于调用会话）；④ strict → `TestE2EStrictRejectsNonHolderAndPassesHolder`（无人持有 `Error [LEASE_REQUIRED]: acquire the input lease before switch_tab`、他人持有 `Error [LEASE_HELD]: holder=… purpose=… expires_in_s=…`、未加锁 `navigate` 同拒；两种被拒线缆上**零帧**；三行日志逐字段；持有者文本与 off 逐字节相同、无警告、日志零增量）；⑤ strict 永不拒非前台工具 → `TestE2EStrictNeverRejectsNonForegroundTools`（16 个工具 × 无人持有 / 他人持有：全部执行、逐工具恰一帧（`list_tabs` 因回退而 ≥1）、**零** `[input_lease]` 行）；⑥ 混合流程与反向对照 → `TestE2EMixedFlowMCPAcquireCLIAdoptExecRelease`（MCP acquire → 错误 `lease_id` 与错误 `--holder` 的 adopt 均退出 1 且不写文件 → 正确 adopt 写 token 文件且内容 == lease_id → strict 下 A 的 `switch_tab` 放行 → CLI `exec` 真的执行了命令且恰做了一次 `input_lease_renew`（命令前，经 CLI 自己的会话）→ MCP release 后 B 被 LEASE_REQUIRED 拒绝）+ `TestE2EPureCLILeaseGatesMCPSessions`（纯 CLI 租约：strict 拒 MCP 会话（零帧）+ advisory 警告（恰一行日志）+ MCP `input_lease_status` 的 `owner_is_caller=false` + release 后转 LEASE_REQUIRED）；⑦ 空会话 → `TestE2ESessionlessToolsCallIsRejectedOnTheWire`（真实传输上无 `Mcp-Session-Id` 的 `tools/call` 得 404、到不了 handler、零帧、请求日志留痕；initialize 不带会话头得 200 作对照）；⑧ 锁定 tab 消失 → `TestE2ELockedTabDisappears`（审计后为六个子测试，覆盖 `releaseLockIfTabGone` 的每一种判定，见下）+ `TestE2ELockToolCallsCostNoWireFrames`；⑨ 拒绝集合恰为 §2.3（审计补）→ `TestE2EStrictRejectionSetIsExactlySection23`（`tools/list` 读回的注册工具集合 == 本层的分类表，新工具不分类就过不了；strict 下六种前台形态对非持有者全部被拒——无人持有 / 他人持有 alike，`LEASE_REQUIRED` / `LEASE_HELD` 逐字、工具命令零帧（`close_tab` 只有判定自己的 `list_tabs`）、恰一行日志；同四个工具的**非前台形态**——加锁的 navigate、加锁的 new_tab（被 `TAB_LOCKED` 拒，不是租约）、后台 tab 的 close_tab——执行且零日志；持有者的六种形态与 off 逐字节相同、无可见性往返、零日志；十二次拒绝全部记在调用方的会话名下）；⑩ 会话化 tab 状态的剩余路径（审计补）→ `TestE2ELockAndLastTabAreSessionScoped`（`unlock_tab` 只清本会话、`navigate` / `new_tab` 只读本会话的锁、不带 tab_id 的 `lock_tab` 落在调用会话、`new_tab` 的 last tab 按会话）；⑪ CLI 边界（审计补）→ `TestE2ECLILeaseEdges`（他人持有时 `exec` 退出 75、server 的 `LEASE_HELD` 原文在 stderr、命令不执行、不写 token 文件；非持有者 `release`——凭陈旧的 token 文件与凭错误的 `--lease-id`——退出 1、租约完好、陈旧文件被清；`exec` 遇陈旧 token 把它忘掉、随后被占退出 75；命令运行期间按 ttl/3 续租，命令由测试放行）。
  与计划原文的出入：**"空会话回退全局行为"在真实传输上不可达**——mcp-go 对不带会话头的 `tools/call` 直接 404，handler 与 `\"\"` 回退都到不了；该行为只能进程内直调验证，由 P2-2 的 `TestSessionlessCallersShareOneTabState` 钉住，端到端层只钉 404 本身（不重复实现）。但"不带 tab_id 的 `lock_tab` 把锁登记到 `\"\"`"这一**回归**在端到端上可观察（活动 tab 被别的会话换掉之后，加锁会话的下一次调用仍须命中它锁的 tab），由 ⑩ 钉住。任务分支原基于 P2-4 审计中途的 `53bbed4`（当时无 P2-3），场景 8 曾以刻画测试钉旧行为；编排者通知 P2-3/P2-4 已合并后于提交点执行 `git rebase --onto master 53bbed4`（重放基点 = master `fafc721`，重放的首个提交 `4097e58`、适配提交 `926ff65`），场景 8 改为断言 P2-3 语义。本层未改任何生产代码。审计后的三点出入：**I3 的证据分两半**——CLI 面由 `internal/cli` 的真实传输家族钉住（对照表按函数名校验其存在），MCP 面由本层的 `TestE2EMCPFaceSeesTheLeaseUnavailableShapes` 钉住（旧二进制对四个 `input_lease_*` 回 `-32602` "tool not found"——`initialize` 正常、同一会话上它自己的工具照常可用；不可达在建会话时就是拨号错误；真实 server 作对照）；两个面上"不可用"都只有这两种形态，驱动拿到之后怎么做是驱动代码（§5，P1.5）。**I5 的"重启"是真实的停启**——`restart()` 先断开扩展连接、**关闭监听器**（已建立的 HTTP 连接全部被重置）、停掉旧实例，再以**同一地址**上的新监听器起一个全新实例（新 hub、新 MCP server、空的租约 Manager、生产 handler）并让扩展重连；测试用旧持有者传输层的拨号计数区分"真停了"与"活套接字下换 handler"：重启前它的上一次调用没有拨新连接（对照），重启后它的第一次调用必须拨新连接。**`-short` 只跳过必须等真实时间的三段**（I2 的 `ttl_s=10` 到期、I7 的 3 秒钳制、CLI 的 ttl/3 续租），其余每条不变量的每一段在 `-short` 下也是证据（原提交整条跳过 I2 与 I7，`-short` 下这两条不变量没有任何用例执行）。
  场景 8 的端到端断言（P2-3 语义；`TestE2ELockedTabDisappears` 的六个子测试）：锁 confines 会话（tab 存在时线缆恰 `get_content tab=22`）；tab 消失后该调用仍把该调用的错误原样交给调用方（`releaseLockIfTabGone` 不改响应），**锁已在它背后释放**——`TAB_CLOSED` 不是 `tabGoneOnTheWire` 的"确定不存在"判定，释放走核实路径，线缆在失败帧之后恰一帧核实用 `list_tabs`；**下一次**不带 `tab_id` 的调用不再指向 22——有 last tab 时落到会话自己的 last tab（不是 active tab），没有时回退到 active tab 55；同 tab 上**另一会话**的锁不受这次释放影响（它自己的下一次调用仍被路由到 22 并各自核实）；核实失败（`list_tabs` 报错）时锁保留，直到核实能成功的那次调用才释放（fail-safe）；`TAB_NOT_FOUND` 这类确定码直接释放、不往返；tab 仍在列表里（命令失败但 tab 还在）不清锁、恢复后锁仍然生效；扩展（重）连接钩子每次恰一帧 `unlock_tab`（初次连接与重连各断言一次），`lock_tab` / `unlock_tab` 工具调用零帧、无 tab_id 的 `lock_tab` 走恰一次 `list_tabs` 解析可见 tab（`TestE2ELockToolCallsCostNoWireFrames`）。
  §7 P2 行不变量对照（结构化校验 = `TestInvariantsP2HaveEndToEndCoverage`：表行引用的每个测试函数用 go/parser 在 `internal/mcp` / `internal/cli` 的 `*_test.go` 里核实存在，引用改名 / 删除即失败；每行真正证明了什么写在表前的注释里）：I1 → `TestE2EStrictNeverRejectsNonForegroundTools`（16 个非钩子工具 × 两种身份）+ `TestE2EStrictRejectionSetIsExactlySection23`（四个前台工具的非前台形态执行且零日志；注册集合 == 分类集合）；I2 → `TestE2ELeaseSingleTenantAndExpiry`（三段：B 的 renew / release 被拒且 A 的租约不受影响、错误 `lease_id` 对持有者自己的会话同样被拒、正确 `lease_id` 授权另一个会话、B 的 acquire 得 LEASE_HELD；`ttl_s=10`（下限）真实到期——status 变 free、原持有者 renew / release 得 LEASE_NOT_OWNER `no lease is currently held`、strict 下它的 `switch_tab` 得 LEASE_REQUIRED、下一个驱动取得；两个会话并发 acquire 恰一个成功）；I3 → `TestE2EMCPFaceSeesTheLeaseUnavailableShapes`（MCP 面）+ 引用 `internal/cli` 的真实传输降级家族 `TestE2EOldBinaryDegrades` / `TestE2EUnreachableDegrades` / `TestE2EAuthFailureDoesNotDegrade` / `TestE2EForbiddenDoesNotDegrade` / `TestE2EServerErrorDoesNotDegrade` / `TestE2EHTTPTimeoutDoesNotDegrade`（CLI 面，不替换会话 seam）；I4 → `TestE2ELeaseDoesNotMoveTabTargeting`（off 下取得租约前后 `get_content` 同指 33、持租期间 `lock_tab` / `unlock_tab` 不改 status；advisory / strict 下非持有者关后台 tab 与可见 tab——strict 被拒、advisory 带警告——之后它的下一条调用仍指向它自己的 last tab：钩子的可见性查询不改定向）；I5 → `TestE2EServerRestartDropsTheLease`（监听器真的关闭并在同一地址重起；旧持有者用原会话的 status / renew / release 与 CLI 的 `lease status` / `release` 都感知到丢失、陈旧 token 文件被清，下一个驱动取得，旧持有者成非持有者）；I6 → `TestE2EConfigWithoutInputLeaseSectionIsForcedOff`（`LoadFrom` 无 `input_lease` 段 → mode=off，另一会话持有租约时六种前台形态对非持有者与 off 逐字节相同、零日志）+ `TestE2EStrictRejectionSetIsExactlySection23`（拒绝集合恰为 §2.3）；I7 → `TestE2EBlockedAcquireNeverWaitsPastMaxWait`（`max_wait_s=3` 时 `wait_s=100` 被钳制，2.5–6 秒内返回 LEASE_HELD；release 提前唤醒 <wait_s）。
  变异确认（仓库外副本，`git archive` 导出，只让新增用例参与判定：`go test -race -count=1 -run 'TestE2E|TestInvariantsP2' ./internal/mcp/`；清单对被测的非测试代码做精确文本替换——强制钩子 E 系、会话隔离 I 系、P2-3 清锁与连接钩子 P 系、租约 / 配置 / CLI L 系，每项替换必须恰好命中一次）：原提交 `77475ef` 上 62 项中 **42 项被杀（其中 1 项"钩子在锁内同步触发"只是把包拖到超时，不算用例的功劳）、20 项存活**；审计后 **72 项（62 + 审计新增 10 项）全部被新增用例杀死**，无一靠编译器、无一靠超时。原存活的 20 项各自的杀手：`close_tab` 的 `tab_id=0` 不进钩子 / 可见性判定写反 / `close_tab` 钩子整体去掉 / `new_tab` 钩子去掉 → `TestE2EStrictRejectionSetIsExactlySection23` + `TestE2EAdvisoryWarnsOnEveryForegroundTool`；加锁的 navigate 也进钩子 → `TestE2EStrictRejectionSetIsExactlySection23`；`close_tab` 的闸把 advisory 当 off → `TestE2EAdvisoryWarnsOnEveryForegroundTool`；`new_tab` 的 last tab / navigate 与 new_tab 读锁 / `unlock_tab` 清别的会话 / 不带 tab_id 的 `lock_tab` 登记到 `\"\"` → `TestE2ELockAndLastTabAreSessionScoped`（其中读锁的两项与 `unlock_tab` 一项另被 ⑨ 杀死）；清锁连 last 一起清 / 清别的会话 / 核实失败也清 / 不认确定码 → `TestE2ELockedTabDisappears` 的对应子测试；`adopt` 不校验 holder → `TestE2EMixedFlowMCPAcquireCLIAdoptExecRelease`；`exec` 被占仍执行 / 退出码错 / 命令期间不续租、`release` 非持有者当成功 → `TestE2ECLILeaseEdges`（`release` 一项另被 `TestE2EServerRestartDropsTheLease` 杀死）。审计新增的 10 项各对应一条新断言：钩子把 strict / advisory 当 off、`close_tab` 的闸把 strict 当 off、钩子的可见性查询改写调用方的 last tab、重连时钩子触发两次、给了 token 却仍按会话判 / 错 token 回退到会话判、非持有者 release 不清陈旧 token 文件、`exec` 不忘陈旧 token、被占时先执行命令再退 75。仍由进程内用例负责、端到端不重复的：无会话调用方的 `\"\"` 共享项语义本身（真实传输 404）、日志行的引号 / 截断 / 单次 Write / 并发不交错（要注入 writer 与畸形输入）、参数类型错误矩阵、23 工具 × 模式 × 身份的逐字节矩阵与调用点 AST 守护、hub 层钩子契约的细粒度断言。
  DoD 输出（审计后，go1.27.3）：`make lint`、`make test-race` 全绿（全仓 7 包，mcp 包 48.6s）；新用例 `go test -race -count=10 -shuffle=on -run 'TestE2E|TestInvariantsP2' ./internal/mcp/` 210/210 通过（3m25s，无抖动）；`-short` 下只剩 10 秒到期、3 秒钳制、ttl/3 续租三段跳过，21 个顶层用例 7.0s 全过；模拟 2 核（`taskset -c 0,1`）`go test -race ./...` 1m03s 全过；测试前后真实 HOME 下没有 `~/.hermes-browser`。确定性来源：端口由 httptest 分配、重启后重绑同一地址、等待全部为带 deadline 的轮询、帧窗口在调用返回后确定性排空、连接钩子帧在每次（重）连接后先行等待。
  审计记录（2026-12-19，针对 `77475ef`；修复为 `02fdfad`、`4858c2a`、`105a8f0`、`d75a408`、`5c559eb`、`6a56066` 与其后的 `docs:` 提交，未 push、未合并）：上一轮审计在用量配额处中断，留下未提交的夹具改动与一个写完未验证的场景文件；接手后先确认该状态 `go vet` 与 `go test -race` 通过即提交保存（`02fdfad`；在它上面复跑变异已是 62/62），再逐项核对并补完。**保留**——`close_tab` 三形态 / `new_tab` / `navigate` 的前台形态表与 strict / advisory / off 三种线缆期望、`TestE2EStrictRejectionSetIsExactlySection23`、`TestE2EAdvisoryWarnsOnEveryForegroundTool`、`TestE2ELockAndLastTabAreSessionScoped`、`TestE2ELockedTabDisappears` 的子测试拆分与假扩展的 `vanishTab` / `breakTab` / `setListTabsError`、`assertWire`（帧的数量 + 方法 + tab + 顺序）、`assertLeaseLogLine`（七个字段逐一比对）、请求日志里的 `Mcp-Session-Id` 断言、`connectExt` 的 5 秒有界登记（"钩子在锁内同步触发"由包级超时变为 19 个用例的明确失败）、`clearLeaseEnv`、唤醒等待方改用到达计数、CLI 边界的前身。**改掉**——① 重启原来是"监听器不动、换 handler"，I5 要的"停掉再起一个新实例"名不副实：改为真关监听器、同址重绑新实例，并以拨号计数证明停过（重启前 0 次是对照，重启后至少 1 次）；② `connectExt` 的 `waitUnlockFrames(t, 1)` 在第二次连接时立刻返回（那一帧初次连接已经有过），"等重连钩子的帧"的注释不成立——改为等"此前帧数 + 1"，重连后"恰多一帧"的断言自此才真正等到自己的帧（变异"重连时触发两次"被它杀死）；③ I2 与 I7 原来整条在 `-short` 下跳过，拆成子测试后只跳过真实等时间的那一段；④ 接手状态里重启用例在真实 stderr 上留了一行未断言的判定（审计给到期段加的 strict 下 `switch_tab` 起初也一样），两处都改为捕获并逐字段断言；⑤ I6 的 `config.LoadFrom` 在真实 HOME 下执行，改为隔离 HOME；⑥ `exec` 的续租次数改按到达计数（请求日志只记已完成的请求）；⑦ 重连断言里 500ms 的等待是"不多出一帧"这个否定断言的观察窗——多余的帧只可能异步到来，只能给它时间，无法等待其缺席；唤醒用例里释放前的 150ms 不承担判定（释放早于等待方入队时它同样立刻取得，可观察结果相同），判定靠的是时间：不被释放唤醒的等待方会坐满 `wait_s`；⑧ stderr 捕获原来是 `os.Stderr` 换管道再由 goroutine 拷进缓冲——拷贝是异步的，负载下可能落后于 HTTP 响应，"恰 N 行"的断言就会少读一行（两轮 14 路并行的变异复跑共 144 次里至少出现 4 次：strict 下被拒的 `close_tab` / `navigate` 报"0 行"、纯 CLI 用例报"log = []"，都落在与该变异无关的用例上；换成文件后的一轮 72 次里 0 次；不带负载的 `-shuffle` 复跑从未出现），改为换成临时文件、去掉拷贝 goroutine。**补上**——I3 的 MCP 面证据、I4 的钩子路径（可见性查询不改定向）、I2 的 token 边界与到期后的 LEASE_REQUIRED、CLI 的陈旧 token 文件卫生（release / exec）、全部多会话用例的会话 ID 断言、每条新断言各一项变异。**未改**任何非测试代码，`extension/` 未动。**与 master 的冲突**：master 在本分支之后合入 P2-6（`fea7398`）与工具描述修正（`81c7747`），PLAN 里紧邻本条目的 P2-6 条目被改写，`git merge-tree master HEAD` 在 `docs/PLAN-INPUT-LEASE.md` 上冲突（Go 文件自动合并），`gh pr view 23` 亦报 `CONFLICTING`——合并前需要 rebase 并保留两边的条目；审计在仓库外副本上把本分支与 master 合并（PLAN 两边条目都保留）后 `make lint && make test-race` 全绿。
- [x] **P2-6 文档**
  `docs/DESIGN.md` §3.1（lock 改 per-session、扩展 lock 标 legacy）、§3.4、§4.2 重写，增加拒绝集合、`LEASE_REQUIRED` 与强制模式说明；`docs/OPERATIONS.md` §5.2 关闭 B2、B4、B12；`docs/PRODUCT.md` 补 `mode` 语义。
  执行记录（2026-12-19，分支 `todo/P2-6-docs`，基线 `fafc721`；纯文档改动，未触碰任何 Go 代码、配置与 `extension/`，未 push）：
  - 改动的文件与小节：
    - **docs/DESIGN.md**：§2（sendCmd 的 `ctx` 用途改为已落地的 `releaseLockIfTabGone`；lastTab 的 tools.go 行号引用改为函数名）；§3.1 重写——tab 锁 = **server 侧按 MCP 会话**的状态（`tabStates` 内该会话条目的 `locked`），扩展的 `lock_tab` / `unlock_tab` 命令标 **legacy** 并写明理由（扩展侧锁浏览器级全局，非 0 时 `resolveLockedTab`（extension/background.js）会改道所有无 tab_id 命令、覆盖显式 `tab_id`、以 `TAB_LOCKED` 拒绝 `new_tab`）；连接钩子（`Hub.SetOnRegister`）每次（重）连接 best-effort 发一次 `unlock_tab` 清旧版本遗留锁、只清不设、正常部署下扩展侧锁恒 0；不带 `tab_id` 的 `lock_tab` 由 server 用 `list_tabs` 的 active 项解析（多窗口取第一个 active 项的边界、扩展未连接 → `NO_EXTENSION_CONNECTED`、无激活项 → `Error [NO_TAB]: No active tab found to lock`）；锁定 tab 消失由 server 清锁（`TAB_NOT_FOUND` / `NO_TAB` 直接清、其它任何错误码经一次 `list_tabs` 核实、不读消息文本与语言环境无关、compare-and-clear 不动 last 不动其它会话）；§3.4 重写（未加锁 = 新 tab + 记本会话 lastTab + 过租约钩子；加锁 = 锁定 tab 内加载、不更新 lastTab、不经过钩子）；§4.2 重写（lock/lastTab 按会话、`""` 共享项、map 上界 = "留下过非零 lock 或 last 的会话数"（P2-2 审计实测约 88 B/条）、进程重启即清；P2-3 后扩展侧 lock 恒 0、"Go 侧写入与扩展往返交错不一致"随同步停止而消失、残留的同会话跨一次往返的检查-写入如实注明；结论段同步）；新增 **§4.4 强制模式与 `[input_lease]` 日志**（拒绝集合四项及各自条件——`switch_tab` / `new_tab`（TAB_LOCKED 之后）/ `navigate` 仅未加锁分支 / `close_tab` 经 `closeTabNeedsLeaseCheck`（`tab_id: 0` 即可见 tab、其余目标一次 `list_tabs`、无法判定按可见、持有者免这次往返）；逐模式语义表（off 与改动前逐字节、advisory 照常执行 + 末尾警告、strict 不执行）与逐字警告/错误文本；`[input_lease]` 日志行的七字段格式、verdict 取值、解析规则（裸 token / JSON 字符串字面量、>256 rune 截断、单行单次 Write）、归因注意（`session=` 是 mcp-go 会话 ID 不指名客户端；纯 CLI 租约对任何 MCP 会话都是非持有者，混合流程指向 PLAN §3.2）；strict 边界与已加锁 navigate 的已知限制）；§4.3 拒绝集合段改为指向 §4.4；§5 错误码表（`TAB_LOCKED` 来源改为 server 侧 `handleNewTab`、`LEASE_HELD` 行去掉悬空的"P2"、新增 `LEASE_REQUIRED` 行）；§6 ADR（D7 的行号改函数名；D8 改写为"server 侧按会话 + 扩展 legacy + 连接时清遗留"；新增 D13 清锁用 tab 列表核实而非错误消息、D14 close_tab 可见性判定与无法判定按可见、D15 advisory 无人持有也追加 `LEASE_REQUIRED` 警告、D16 日志行可机器解析）。
    - **docs/OPERATIONS.md**：§3.7 的 `[input_lease]` 条目补"怎么读"（七个 key=value、按第一个 `=` 切分、裸 token / JSON 字符串、verdict 与空 holder 的含义、`session=` 归因注意）；§4 新增三小节——"强制模式（`input_lease.mode`）的语义"（三模式表 + strict 下混合流程注意）、"44.3 当前部署状态（2026-12-19）"（运行 `129cc90` 构建——该构建没有任何代码读取 `mode`，即无强制；构建与 sha256 以 P1-11 执行记录为准）、"切换强制模式的操作步骤（备查；截至 2026-12-19 未执行）"（前提：先换上含钩子的二进制 → 备份配置 → 改 `mode` → 确认无前台任务并重启 → `/health` + `tools/list` + advisory/strict 各自的验证与 `[input_lease]` 行核对 → 回滚 = 改回 `advisory` 或 `off` 再重启；只写步骤，不写成已执行）；§4 的 lock ⚠️ 条目按 per-session 现状改写（另一方的 lock 不再劫持 sso 驱动的命令；残留风险是"激活 tab"回退随真实前台变化）；§5.1 收入 B2、B4（✅，随 P2-2/P2-3 关闭）并更新 B1 / B11 行的过时括注；§5.2 删除 B2、B4 两行，B12 改写为准确现状，B13 的 `server.go:33-36` 行号改为符号引用（`NewServer` 内）。
    - **docs/PRODUCT.md**：§1 非目标里已过时的"不提供 per-client 会话隔离（lock 浏览器级全局）"改为如实的"不做同一 tab 上并发写的互斥（OQ2）"；§2 tab 工具表 `lock_tab` / `new_tab` / `close_tab` / `unlock_tab` 行改按会话语义，表后新增按会话语义段（server 侧状态、扩展命令 legacy、连接清遗留、锁定的 tab 由 server 清锁）；§2 租约节新增"`input_lease.mode`：三种强制模式"小节（三模式表、逐字警告/错误文本、日志行格式与读法指针、归因注意、44.3 现状与切换步骤指针）。
    - **README.md**：Tab targeting 注记补 per-MCP-session 与"server 侧"表述；Tab Management 表 `lock_tab` 行注 per MCP session；Quick Start 配置示例补 `input_lease` 段（含 `mode`）；前台租约节的 off / advisory / strict 行为句改写（原"advisory/strict enforcement lands with plan P2"已过时）；错误码表 `LEASE_HELD` 行补 strict 语义、新增 `LEASE_REQUIRED` 行。
    - **DEPLOY.md / SKILL.md**：查无本任务范围内的过时陈述，未改动；`docs/llms*.txt` 不存在。
  - **与计划原文的出入**：
    1. **B12 不关闭**。本条目原文写"§5.2 关闭 B2、B4、B12"。B12 的强制钩子**代码**确已随 P2-4 落地，但 B12 指的是"advisory → strict 上线"这件事：44.3 仍运行 `129cc90` 构建（没有任何代码读取 `mode`，无强制），切 advisory 是 P2-7、观察 ≥1 周后切 strict 是 P2-9，均未执行（P2-5 也未做）。把 B12 标成已完成会与 P2-7 / P2-9 未做冲突，故 §5.2 的 B12 行改为准确现状（代码已落地、部署未执行、步骤见 §4），并在 §4 写明 44.3 当前部署状态。B2、B4 照原计划关闭（移入 §5.1）。
    2. 原文只列 DESIGN §3.1/§3.4/§4.2、OPERATIONS §5.2、PRODUCT `mode`；实际按任务规格补了 DESIGN §4.4（拒绝集合 / 强制模式 / 日志行 / ADR）、OPERATIONS §3.7 / §4、PRODUCT §1 / §2 与 README 的相关句子——均属 §8 P2 列各行与任务描述的覆盖范围。
    3. DESIGN §4.4 与 ADR 如实记录了实现与计划的两处出入（与 P2-4 执行记录一致）：advisory 无人持有也追加 `Warning [LEASE_REQUIRED]`（D15）；`close_tab` 的 `tab_id: 0` 判可见、无法判定按可见（D14）。
    4. **顺序**：§11.0 里 P2-6 依赖 P2-5，实际先于 P2-5 执行——P2-5 只补测试、不改行为，本条目核对的是已合并的 P2-1～P2-4 实现；P2-5 的 DoD"§7 的 P2 行逐条核对"若需要改文档，在其 PR 里补。
  - **事实核对方法**（审计逐条可复核）：工具名 / 参数 / 返回字段 / 错误与警告文本逐字对照 internal/mcp/tools.go（六个相关 handler 与 19 个工具描述）、internal/mcp/lease_tools.go（四工具描述、`leaseToolResultError` / `leaseHeldStatusText`）、internal/mcp/lease_enforce.go（`checkFrontendLease` 三模式分支、`closeTabNeedsLeaseCheck` / `visibleTabID`、`leaseLogLine` / `leaseLogValue` / `appendLeaseWarning`）；锁 / lastTab / 清锁 / 连接钩子对照 internal/mcp/server.go（`tabStates`、五访问器、`storeTabState` 全零即删、`sendCmd` / `releaseCheckDue` / `releaseLockIfTabGone` / `tabGoneOnTheWire` / `tabListedByExtension` / `clearLockedTabIfEqualTo`、`getActiveTabID` 的 `withTabState` 优先级链与 `found` 语义、`activeTabFromExtension`、`NewServer` 的钩子安装）与 internal/ws/hub.go（`SetOnRegister` / `RegisterClient` 锁外触发、`SendCommand` 超时公式）；配置字段与默认值对照 internal/config/config.go（`InputLeaseConfig`、`DefaultConfig` 120/600/30/off、`validateInputLease` 错误文本、`HB_INPUT_LEASE_*`）；TTL/wait 钳制与鉴权对照 internal/lease/lease.go（`MinTTL`=10s、`clampTTL` / `clampWait`、`isOwner`、`StatusFor`）；扩展 legacy 行为对照 extension/background.js（`resolveLockedTab`、`handleCloseTab` falsy tabId 关激活 tab、onRemoved 自动释放；`3e6bbd5` 上 §5 表保留的 background.js 行号 grep 复核准确，审计时与本仓库其它行号引用一并改为符号名，见下）；44.3 部署状态只引用本文件 P1-11 执行记录（构建与 sha256），未访问外部系统；"`129cc90` 构建里没有代码读取 `mode`"由对该提交的 `git grep` 核实。
  - **过时陈述的 grep**（关键词：`无行为代码读取`、`lands with plan` / `landed with plan`、`best-effort lock 同步`、`TAB_CLOSED 会清锁`、`浏览器级全局`、`进程级单值`、`双写`、`P2-3 将停止`、`P2-3 消除`、`per-client 会话隔离`、`待 P2`）：修复前（`fafc721`）命中 12 行过时陈述——DESIGN §3.1 标题与表格行、§4.2 标题与表格行（两行）、D8（"双写"），OPERATIONS §5.1 的 B1（"P2-3 消除"）与 B11（"待 P2"）行、§5.2 的 B2 行，PRODUCT §1 与 §2 各一行，README 一行——全部改写；修后剩下的都是如实表述：指扩展侧锁**性质**的"浏览器级全局"（DESIGN §3.1、§6 的 D8 与 OPERATIONS §5.3 的维护纪律，非 server 行为陈述）、OPERATIONS §5.1 B2 行标题与 §4 两处描述 `129cc90` 旧构建的"进程级单值"（旧行为），B2 行的"待 P2-7 换新二进制"，以及 OPERATIONS §3.7 标题、§4 引言、B11 / B12 行里属实的"随 P2-4 落地"。
  - DoD：`make lint` 通过（文档改动不影响 go vet）；仓库无 docs 一致性检查脚本可跑（无 `scripts/` 目录，Makefile 无 xref/docs 目标）。
  审计（2026-12-19，针对 `3e6bbd5`；修复为其后的 `docs:` 提交，未 push、未合并）：把 diff 新增 / 修改的以及被改文件里的事实性陈述逐条列成清单核对，共 95 条（README 11、DESIGN 46、OPERATIONS 15、PRODUCT 16、PLAN 7）：属实 65 条，修正 / 改写 30 条（下列 ①–⑦、⑨、⑩ 与行号处理落在这 30 条内；⑧ 是对错误码总表既有行的补改，不在这 95 条之内）。逐字文本（四个前台工具的警告与错误、`[input_lease]` 七字段与 verdict、`TAB_LOCKED` / `NO_TAB` 文本、配置校验错误）、拒绝集合四项及各自条件、清锁判定、连接钩子、`getActiveTabID` 优先级链与无会话共享项、map 上界（88 B/条出自 P2-2 审计记录）、默认值与钳制、CLI 退出码与 token 文件、ADR D7 / D8 / D13–D16 均与代码一致；hub 超时按 `NewHub` 的公式重算为默认配置 30s + 10s = 40s。修正的事实错误：① `TAB_LOCKED` 的 server 侧拒绝写成"P2-3 起"——`handleNewTab` 的检查自 tab lock 功能引入（`5b52da0`，2026-09-14）就有，P2-3 只是让它成了唯一来源（DESIGN §3.1、§5）；② §4.2 的同会话竞态例子写反——落在不带 tab_id 的 `lock_tab` 两次调用之间的 `unlock_tab` 会被随后的 `setLockedTab` 覆盖（调用方看到 `No tab lock was active.` 却仍被上锁），不是 unlock 赢；③ advisory 的 `LEASE_REQUIRED` 警告与 strict 的错误被写成"同文 / the same text"——正文不同（README、DESIGN §5、OPERATIONS §3.7）；④ PRODUCT `close_tab` 行"省略 = 关当前激活 tab"漏了优先级链——有 lock 时连显式 `tab_id` 也让位给锁，省略时先关本会话 lastTab；⑤ PRODUCT 配置注释的 Hub 等待公式 `max(该值,10s)+10s` 写错——`NewHub` 是"该值 ≥ 10s 取该值，否则 60s"再加 10s；⑥ §4.4 的"list_tabs 出错 / 非 error 状态"改为实际分支（传输出错 / error status / 数据不是数组 / 无 active 项），并补上省略 `tab_id` 的 `close_tab {}` 会先为解析目标发一次 `list_tabs`；⑦ OPERATIONS §5.3 的"lock 相关改动必须同时考虑两处状态（Go + extension）的一致性"是同步时代的遗留，改写为"只存 server 侧、不再同步"；⑧ §5 总表补 `UNKNOWN` 行（扩展兜底码，已关闭 tab 的实际表现），`TAB_NOT_FOUND` / `PERMISSION_DENIED` / `UNKNOWN_METHOD` / `NO_TAB` 行按实际发出点改写（P2-3 执行记录留给本任务的"错误码总表全面修订"），README 错误码表同步。无法核实而改写的陈述：⑨ "44.3 的 `deploy.yaml` 未配置 `input_lease.mode`"——仓库与 PLAN 都没有留档（`configs/deploy.yaml` 模板无 `input_lease` 段，不等于 44.3 上的文件），改为可核实的"`129cc90` 构建没有任何代码读取 `mode`（`git grep` 该提交），无论配置如何都无强制"，OPERATIONS §4 / B12、PRODUCT 与本记录一并统一。补上的前提：⑩ 切换步骤与 §4 引言原来写"改 `mode` 并重启即生效"——在 `129cc90` 构建上没有任何效果，补"先换上含钩子的二进制"；§4 的 lock ⚠️ 条目与 B2 行注明 44.3 要等 P2-7 换新二进制才是按会话隔离；strict 验证步骤注明须由同一 MCP 会话 acquire（CLI 取得的租约对它仍是他人持有）。行号引用：README / DESIGN / OPERATIONS / PRODUCT 与本记录里指向本仓库文件的 `file:line` 全部改为符号名（PLAN 其它条目的历史执行 / 审计记录保留原样），含三处已漂移的 `hub.go` 引用（DESIGN §4.1 的 `45-84`、OPERATIONS §3.2 与 §5.1 的 `100-124`——`SendCommand` 与 `UnregisterClient` 自 P2-3 加入 `SetOnRegister` 后已不在那些行）；mcp-go 的行号逐个对 `go.mod` 钉住的 v0.53.0 源码核实仍准确（`NewMCPServer` 的空中间件切片、`WithRecovery`、hooks 注释、`handlePost` 同步调用 `HandleMessage`），行内注明版本。PLAN 自身：§11.4 勾选属实（P2-5、P2-7～P2-9 与 P3 未勾），§8 P2 列的四个 ✓ 逐行落地；本记录"过时陈述 grep"的计数与位置按实际 grep 更正（修复前 12 行，含 B1 / B11 行；修后剩下的是 §3.1、D8 与 OPERATIONS §5.3 里指扩展侧锁性质的"浏览器级全局"，以及 B2 行标题和 OPERATIONS §4 描述 `129cc90` 旧构建的"进程级单值"）；补记与 §11.0 依赖顺序的出入（P2-6 先于 P2-5 执行）。代码侧发现（本 PR 不改代码，留给后续任务）：`input_lease_acquire` 的工具描述仍写 "this server does not (yet) refuse foreground tools to non-holders"，`mode` 为 advisory / strict 时与实际行为相反，且经 `tools/list` 对 agent 可见（`internal/mcp/lease_tools.go`，同文件头注释的 "until P2 lands" 同已过时）；`internal/ws/protocol.go` 的 `ErrCodeTabClosed`、`ErrCodePermissionDenied` 与 `ErrorCodes` 表没有发出点，`ErrorCodes` 在非测试代码里无引用。DoD：`make lint` 通过；相对 master 的改动仍只有 5 个 Markdown 文件；`gh pr checks 22` 的 CI 对应 head `3e6bbd5`，审计提交未 push。
  遗留修正（2026-12-19，P2-6 审计报出的代码内过时陈述，由编排者以单独的小 PR 修正，未经独立审计）：`input_lease_acquire` 的工具描述仍写"本 server（还）不会拒绝非持有者的前台工具，只协调会检查它的驱动"，同文件头注释的"直到 P2 落地"与 `sessionID` 的"后续阶段（P2）会用到它"同样过时。描述与注释改为按 `input_lease.mode` 陈述实际行为（`off` 不强制、`advisory` 执行并追加警告、`strict` 拒绝且不执行）。
  驱动核实（2026-12-19，回应审计"未核实"项）：`/data/myconfigs/aws-sso-helper/sso-443-authorize.py` 经 MCP 只调用 `execute_js`、`get_field_state`、`list_tabs`、`resync_input`（均为后台通道工具）与四个租约工具，从不经 MCP 调 `navigate` / `switch_tab` / `new_tab` / `close_tab`；它的租约由 `hb` 会话内的 `input_lease_acquire` 取得（会话绑定，自己就是持有者）。结论：§0.3 属实，`strict` 不影响该驱动；§5.1 的"在前台动作之前取得租约"只是动作先后的要求，两处不冲突。
- [x] **P2-7 合并、部署，44.3 切 `advisory`**
  替换二进制，把 44.3 的 `deploy.yaml` 改为 `mode: advisory`，然后 `systemctl restart hermes-browser`（一次重启完成）；跑一轮 Gemini 头脑风暴（含带截图的写序列）与一次 auth 作为冒烟。
  执行记录（2026-12-19 / 20）：
  - **部署**：44.3 运行 master `850f2c9` 的构建（sha256 `29a3a40ed62a63fe`），2026-12-19 23:54:12 一次重启、2 秒后健康。`deploy.yaml` 原无 `input_lease` 段，部署脚本追加 `input_lease: {mode: advisory}`（其余三个键取默认值），备份为 `configs/deploy.yaml.p2bak` 与 `hermes-browser.bak-20261219-2354`。`tools/list` 23 个工具（含四个 `input_lease_*`），`lease status` → `held: false`。切换前先做了一次 `--dry-run`（不替换、不停服务，结束时还原配置）。
  - **advisory 生效探针（生产实测）**：无租约会话对当前激活 tab 调 `switch_tab`——照常执行，结果末尾追加 `Warning [LEASE_REQUIRED]: the input lease is not held by this session; strict mode would reject switch_tab`；server 日志恰多一行 `[input_lease] mode=advisory tool=switch_tab session=… verdict=warn holder="" purpose="" expires_in_s=0`（其中的会话 ID 就是探针自己的会话）；`get_content` 无警告、无日志行。顺带证实 `journalctl -u hermes-browser` 收录 server 的 stderr。
  - **冒烟**：① Gemini 头脑风暴 BS-003（任务模式 + Neon）：三个写序列（发送议题、重命名、带图），`lease exec` 共 20 次全部退出 0，全程未被占，结束后 `held: false`；议题回复与带图回复均读到。② 一次真实 SSO 续期（2026-12-20 00:20:48 取得 → 00:21:36 正常收尾释放，监视器判定成功）：驱动是持有者且只用后台通道工具，server 日志零租约行。
  - **与预期的出入**：
    1. **整个冒烟只有一条警告**：`00:04:18 … tool=switch_tab … verdict=warn holder=gemini-brainstorm purpose=BS-003-smoke-advisory`。原因不在 skill 的步骤，而在环境：Hermes 网关里 44.3 的 MCP 工具清单仍是 server 升级前的 19 个工具（没有 `input_lease_*`——工具清单不会随 server 升级自动刷新），冒烟只能走 CLI `lease acquire` 回退；纯 CLI 取得的租约对任何 MCP 会话都是非持有者（§3.2 的另一种形态，设计内）。**strict 下这次 `switch_tab` 会被拒**：P2-9 之前必须重启 Hermes 网关刷新工具清单，否则 `gemini-brainstorm-443` 的主路径（MCP acquire → CLI adopt）不可用（已写进 P2-9 条目与 OPERATIONS §4）。
    2. 探针一度把\"会话 DELETE 之后同一个 ID 仍可用\"当成缺陷。它不是：OPERATIONS §5.2 的 B14 记载了这是既定设计（默认 stateless 管理器 + 空闲回收）。对租约的含义只有一条——**DELETE 不释放租约**，释放途径仍是 `input_lease_release`、过期、server 重启。
    3. 部署脚本自身的缺陷（不是产品问题）：远端验证段沿用了 `set -e`，advisory 探针在 `grep -c` 计数为 0 时误退——替换与验证在那之前已完成，线上无影响；探针随后以独立脚本补跑通过。脚本已修正，供 P2-9 复用。
  - DoD 满足：44.3 上 advisory 生效，两个驱动的正常流程均不受影响。
- [x] **P2-8 观察 ≥1 周**
  每天统计 server 日志中的 `[input_lease]` 行，逐条归因到已知驱动；出现未解释来源则先修驱动再继续观察。
  注意（P2-4 审计补充）：日志行按 §11.4 P2-4 执行记录的解析规则读取（裸 token 或 JSON 字符串值，一条判定一个物理行）。`session=` 是 mcp-go 的会话 ID（形如 `mcp-session-<uuid>`，客户端每次 initialize 都会换），**不指名客户端**——要把一条违规对到"已知驱动"，需要另一份对应关系：同一时段驱动自己的日志，或 server 侧在 `initialize` 时记下 `clientInfo`（P2-8a 起会记，见下方观察期记录）。观察期开始前先定下这个对应办法，或把"未解释来源"定义为"holder 不是两个已知驱动、且无法与已知客户端对上的调用"，否则下面的 DoD 无法判定。
  DoD：连续 7 天无未解释来源。
  观察期记录：
  - **归因办法（观察期开始前定下，即 P2-8a）**：server 在每个 MCP 会话 `initialize` 时写一行 `[session_origin] id=<会话 ID> client=<clientInfo.name> version=<clientInfo.version> from=<客户端 IP>`，按会话 ID 与 `[input_lease]` 行连接。已知客户端名：CLI `hermes-browser-lease-cli`、SSO 续期驱动 `sso-443-authorize`、Hermes 网关 `hermes-agent`（本机源码核实，待 44.3 上实际出现）。
  - **起点**：2026-12-20 01:43（P2-8a 部署到 44.3 并在生产上验证连接成立之后；见下方 P2-8a 的部署记录）。44.3：master `79896cc` 的构建（sha256 `9a3a21624b77b4b8`），`mode=advisory`。
  - **每日巡检**：Hermes 的 cron 任务 `43ad007b5102`（每天 09:25，脚本 `~/.hermes/scripts/hermes-browser-lease-watch.py`，正常静默、异常才发 Telegram，查询失败也告警）。它取过去 24 小时的两类日志行与本机 SSO 驱动的活动，逐行归类——`probe`（部署 / 验证探针）与 `brainstorm-cli-fallback`（`holder=gemini-brainstorm` 且 `purpose` 以 `BS-` 开头：Hermes 工具清单未刷新时 skill 走 CLI 回退）算已解释；`sso-driver-foreground`、`cli-foreground`、`agent-foreground-no-lease`、`reject-under-advisory`、`service-down`、`journal-panic` 算需要处理（strict 下会被拒或服务异常）；在 journal 里找不到来源行的会话记为 `unattributed`，同样算需要处理——归因不了就是未解释来源（典型情况是早于 P2-8a 部署的长期会话，例如刷新工具清单之前的 Hermes 网关），只有 holder 与 purpose 本身表明是头脑风暴的 CLI 回退时才按已解释处理。观测值每次全量写入 `~/.hermes/logs/hermes-browser-lease-watch.log`。
  - **计数规则**：一个自然日内每次巡检都查询成功、无"需要处理"类、且窗口 ≥20 小时，才算干净的一天；连续 7 个干净日达成 DoD（12-21 起算，最早 2026-12-27 的巡检判定）。巡检脚本用伪造 ssh 跑过 19 个场景（`~/.hermes/scripts/hermes-browser-deploy/lease-watch-selftest.py`）。
  - [x] **P2-8a 会话来源日志（P2-8 的归因前置；2026-12-20 合并 `79896cc`（PR #25），01:43 部署到 44.3）**
    新增 `internal/mcp/session_origin.go` 的导出 HTTP 中间件 `LogSessionOrigin(next http.Handler) http.Handler`，接线在 `cmd/server/main.go` 的 `startHTTPServer`：`mux.Handle("/mcp", auth.HTTPMiddleware(mcp.LogSessionOrigin(sseServer), cfg.GetHTTPToken()))`——日志中间件在**鉴权内层**，未带凭证的请求（401）不产生日志。每个 MCP 会话在 `initialize` 时写**一行**到 server 的 stderr：`[session_origin] id=<会话 ID> client=<clientInfo.name> version=<clientInfo.version> from=<客户端 IP>`。格式与用法见 OPERATIONS §3.7 与 DESIGN §4.4。
    设计要点（对应本任务的要求）：
    - **触发条件**：仅 POST + JSON-RPC `method=="initialize"` 且 `params.clientInfo` 是对象**且 `name` 是 JSON 字符串**（clientInfo 存在但没有 name、或 name 不是字符串视同缺失——`client=""` 的行同样无法归因，只会成为噪声；version 不是字符串时照记、记作 `""`）；`tools/call`、通知、GET（SSE 流）、DELETE、非 JSON body 一律不记——不是访问日志；请求体必须是一个 JSON 值，对象后带尾巴按畸形处理、不记（审计后：与 mcp-go 的 `json.Unmarshal` 一致）。
    - **ID 来源**：响应头 `Mcp-Session-Id` 优先（新会话的 ID 只出现在响应里；经 mcp-go v0.53.0 源码核实：`handlePost` 对 initialize 用 `Generate()` 生成新 ID，在写 JSON 响应前 `w.Header().Set`，中间件在第一次 `WriteHeader`/`Write` 前快照到 ResponseWriter 包装里）。响应头没有时回退**请求头**（重初始化应答未带会话头的少见情形）；两者都没有**不记**（任务在"不记 / 记 `id=\"\"`"二选一里选了**不记**：`id=""` 的行无法与任何 `[input_lease]` 的 `session=` 连接，未能产生会话的 initialize 也不该有一行）。
    - **下游错误状态码**：只要响应头里有会话 ID 就照记（按任务建议），状态码原样透传——中间件从不自己写响应、不改写状态码。
    - **下游 panic**：不吞，让 net/http 的连接级恢复照旧；panic 路径不写日志行（请求没有完整走完）。
    - **body 原样放回**：读一次（上限 1 MiB）后把已读字节经 `io.MultiReader` + `io.NopCloser` 拼回并恢复 `ContentLength`；超上限或读失败时把已读字节拼回剩余原 body（下游读到的字节流与原请求逐字节相同、读错误在同一偏移重现）后放行、不记日志。
    - **字段与上限**：只记 id / client / version / from 四项，绝不记 Authorization、query、请求体其余内容或任意 header；值复用 `leaseLogValue`（裸 token 或 JSON 字符串字面量，与 `[input_lease]` 同一语法），client / version 各截 **64 rune**（比租约行的 256 更紧并写明理由：clientInfo 是客户端可控文本，64 rune 已覆盖全部已知客户端名，防恶意超长 clientInfo 刷日志），非 host:port 的 `from` 截 **64 字节**；审计后追加：控制符 / 格式符（Unicode Cc/Cf）在 JSON 字面量里写成 `\uXXXX` 转义（解码值不变，终端里不被视觉重排；正常非 ASCII 保持可读）；整行在独立包级互斥锁下**一次 `Write`**，并发不交错。
    - 测试：`internal/mcp/session_origin_test.go`（记/不记矩阵、引号与特殊字符、64 rune/64 字节截断、ID 来源四态、错误状态码、panic 不吞、32 路并发不交错、body 逐字节还原与 ContentLength）；`internal/mcp/e2e_session_origin_test.go`（生产接线端到端：真实 mcp-go 会话 initialize 恰一行、id==后续请求的 Mcp-Session-Id、client==clientInfo.name；随后 tools/call、GET 流、DELETE 都不加行。夹具新增 `newLeaseStackWithOriginLog`，并把 recording 中间件补成流透明——它此前不实现 `http.Flusher`，GET 流会被 mcp-go 以 405 拒掉）；`cmd/server/main_test.go`（走 `startHTTPServer` 的接线断言：无凭证 0 行——含带请求会话头的变体、有凭证恰一行、id==响应头会话 ID）。审计后新增 15 个用例（`4575033` / `d1dd9c5` / `a35c8a3`：Flush 透传、未知长度 body 的 ContentLength、1 MiB 边界、64 rune / 64 字节边界与非 host:port 的 RemoteAddr、带 initialize body 的 GET / DELETE / PUT / OPTIONS 不读不记、凭证与敏感字段零泄露、handler 返回后才写、读错误同偏移重现、快照与两个回退、空白 name、非字符串 version、敌意 clientInfo 一个物理行、不加锁写入器下的并发），不记矩阵加 11 行（clientInfo 为字符串 / null / 数组、name 为数字 / null / 对象、params 为字符串、带尾巴、两个拼接值、顶层 null / 字符串）；`TestE2ESessionOriginJoinVerdictToClient`（`d460979`）在生产接线上证明归因：advisory 判定行的 `session=` 等于非持有者来源行的 `id=`，每个会话 ID 恰一行，CLI 每条命令一行。
    - 变异自检（仓库外副本 scratch/p28a，7 个全部被杀）：①去掉 main.go 接线 → `TestSessionOriginLogWiredInsideAuth` 有凭证用例 0 行失败；②去掉 initialize 过滤（记每个 POST）→ 不记矩阵与 e2e 失败（e2e 见 3 行）；③ID 改取请求头 → ID 来源用例与 e2e（0 行）失败；④不恢复 body → 逐字节断言与超上限用例失败；⑤把 Authorization 值记进 from → 单元（字段值不符）与 e2e（token 出现在行里）失败；⑥去掉截断 → 截断用例失败；⑦移到鉴权外层 → 首轮**存活**（无凭证且无请求会话头时"两者都没有就不记"把顺序问题遮住了），把无凭证用例补上**带请求 Mcp-Session-Id 的变体**后杀死（401 响应无会话头，回退请求头就落行）——该变体已并入 `TestSessionOriginLogWiredInsideAuth`，第二轮确认被杀。
    - 与要求的出入：无实质出入。"缺 clientInfo 不记"细化为"clientInfo 缺 name 同样不记"（写明理由如上；审计后进一步：只有 `name` 必须是字符串，`version` 不是字符串也照记，`clientInfo` 逐字段解码、请求体须是一个 JSON 值）；`from` 按任务原文按字节截断、其余按 rune；变异⑦首轮存活属于测试缺口而非实现缺口，已补测。
    - 审计记录（2026-12-20，针对原提交 `f5982d2`；修复为其后的 `4575033`（test）、`d1dd9c5`（fix）、`d460979`（test）、`a35c8a3`（test）与本条所在的 `docs(lease):` 提交，未 push、未合并）：① **变异**——仓库外副本、独立于开发自检的 57 项（`scratch/p28a-audit`，`go test -race -count=1 -run SessionOrigin ./internal/mcp/ ./cmd/server/`，全部可编译：首版 5 项被编译器杀死的改写后重跑）。原提交上 **15 项存活**，全是测试缺口：去掉动词判断 / DELETE 也读 body、去掉"header 留存"回退、去掉快照、去掉 Flush 透传 / Flush 空实现、去掉互斥锁、不恢复 ContentLength（原用例的 `httptest.NewRequest` 已知长度，恢复与否不可观察）、1 MiB 边界差一、读错误时丢已读前缀、读错误当完整、64 rune 边界差一、非 host:port 分支删除、clientInfo 为字符串也记、空白 name 跳过。修复后 **57 项中 55 项被杀**（去互斥锁由 `TestSessionOriginConcurrentLinesAreSerializedByTheMutex` 的 DATA RACE 杀，其余均由断言杀），**2 项等价存活**：`r.Body == nil` 返回 false——nil body 解析不出 initialize，两种返回同路径；按字节截断的 `<=` 改 `<`——恰好 64 字节时截到 64 字节就是原值（按 rune 截断带 `…` 终止符，故不等价、被杀）。② **真实二进制**（修复后的树 `go build`；临时 HOME、回环空闲端口、假 token、`timeout` 父进程；跑前跑后真实 HOME 均无 `~/.hermes-browser`，临时 HOME 为空）：66 项探针全过——无凭证 / 错 token / 空 Authorization / `Bearer ` 空 token / 带请求会话头的无凭证五种 401 零行；带真实形状 Bearer、Cookie、签名 query、`X-Api-Key`、User-Agent、`_meta` 密钥的 initialize 一行恰四字段、密钥零出现；注入（伪造 `[input_lease]` 行、CR、NUL、无效 UTF-8、RTL、ANSI、超长）一个物理行、独立 Python 解析器四字段往返、无第二行、无原始控制 / 格式符；chunked、`Expect: 100-continue`、恰好 1 MiB 记 / 1 MiB+1 不记 / 1 MiB+200k 不记（均 100 + 200）；逐字节慢速 body 照记、中途放弃的 body 不记且 server 存活；`version:1` → 200 + JSON-RPC 错误 + 会话头 + **一行**（修复前零行——`d1dd9c5` 第一处的来源）；对象后带尾巴 400 零行；`clientInfo` 为字符串 200 + JSON-RPC 错误零行；initialize 带陈旧会话头 → 行里的 id 是**响应头**的新会话；GET 流 / tools 调用 / 通知 / DELETE / 带 body 的 GET 与 DELETE 不加行；advisory 判定行的 `session=` 与来源行 `id=` 连接、恰一行；CLI 三条命令三行、id 互异；SIGTERM 退出 0。skill 的 `e2e_lease_tools.py` 全过。③ **修复的两处行为细化**（设计不变，理由写在上面的要点里）：`clientInfo` 逐字段解码 + 整体 `json.Unmarshal`；控制 / 格式符转义。另加一个测试缝：写入器经包级变量解析（生产仍是 `os.Stderr`）。④ **门禁**：gofmt、`make lint`、`make test-race`（go1.27.3，7 包 ok；`internal/mcp` 50.1s 对 master `bdf0435` 的 49.4s、`internal/cli` 40.5s 对 40.8s、`cmd/server` 1.16s 对 1.20s）；新增用例 `-race -count=10 -shuffle=on` 稳定；`-short` 下全部照跑（无等时间的段）；`extension/` 零改动；非测试代码改动只在 `internal/mcp/session_origin.go` 与 `cmd/server/main.go`。⑤ **文档**：OPERATIONS §3.7 补 CLI 一命令一行（ADR D12）的量级与"不是每请求日志"、`version` 非字符串照记、尾巴按畸形、控制 / 格式符转义、`from` 的含义、已知客户端名的出处（CLI `1.0.0`、SSO 驱动 `1`；Hermes 网关 `hermes-agent` 为源码层核对，44.3 未实测）；DESIGN §4.4 同步。P2-8 / P2-9 的勾选状态未动。
    - 合并与部署（2026-12-20，编排者）：审计的 5 个提交加 1 处注释更正（`ca8f331`——原注释称"PLAN 明确禁止每请求日志"，PLAN 里没有这句话，审计指出后改写）经 CI 通过后 squash 合并为 `79896cc`（PR #25）。部署脚本在 01:43:00 替换并重启 44.3（sha256 `9a3a21624b77b4b8`，`mode` 仍为 advisory；配置编辑对已有的 advisory 段幂等），验证与 advisory 探针通过，脚本退出码 0。生产验证：重启后 journal 出现 `[session_origin]` 行（`probe`、`hermes-browser-lease-cli`、`p27-probe`），探针那条 `[input_lease]` 行的会话恰有一条来源行。
  - **结果（DoD 达成，2026-12-27；巡检数据截至 12-28 09:25）**：12-21 至 12-28 连续 **8 个干净日**（每日一次完整 ≥24h 窗口），全程零"需要处理"类、零 RED；观察期内 journal 的 `[input_lease]` 行总共只有部署验证探针那一行。SSO 驱动每天约 46-49 轮续期、零前台触碰；头脑风暴期间未运行。归因体系在生产得到验证：网关 02:28:25 重启后 23 秒出现 `[session_origin] client=hermes-agent from=192.168.44.2`，随后两轮 SSO 续期（02:55 / 03:26）也被正确连接。P2-8 完成。
- [x] **P2-9 切 `strict` 与回归冒烟**
  仅改配置为 `mode: strict` 并重启；用双客户端脚本回归 P2-5 的场景，并在 44.3 上实测混合流程（CLI `adopt` 之后 MCP `switch_tab` 不被拒）；回滚方式 = 改回 `advisory` 或 `off`。
  **前提（P2-7 冒烟发现）**：先重启 Hermes 网关，让 44.3 的 MCP 工具清单刷新为 23 个工具。否则 `gemini-brainstorm-443` 拿不到 `input_lease_acquire`，只能走 CLI `lease acquire` 回退，而纯 CLI 租约对任何 MCP 会话都是非持有者——它写序列里的 `switch_tab` 在 strict 下会被拒（advisory 下只是警告，2026-12-20 00:04:18 实测到那一条）。其他经 Hermes 使用 44.3 前台工具的会话同理：strict 生效前确认它们的 skill / 流程已按 §5 接入租约。
  **前提核实（2026-12-20，用户于 02:28:25 重启网关）**：44.3 的 journal 在 02:28:48 出现 `[session_origin] client=hermes-agent version=0.23.6 from=192.168.44.2`——网关启动后 23 秒即以新会话重连并取得新工具清单；此后 02:55 / 03:26 的两轮 SSO 续期也被来源日志如实归因。sudo 重启遗留的 447 个 root 属主 `.pyc`（skill `hermes-gateway-restart` 坑 4）已当场改回。子代理确认新会话工具清单含四个 `input_lease_*` 后，本前提关闭。
  DoD：44.3 上 strict 生效，两个驱动的正常流程均不受影响。
  执行记录（2026-12-29，编排者；P3-5 随同上线）：
  - **部署**：master `9969901`（P3-5 squash 合并，含审计 2 提交）构建，14:27 上线（sha256 `071340ea7e7ad688`，`mode: strict`，NRestarts=0）。部署脚本为 `deploy-443-p2.sh` 的 strict 副本 `~/.hermes/scripts/hermes-browser-deploy/deploy-443-p2-strict.sh`（mode 值与探针替换），生效探针独立为 `probe-strict-443.sh`。回滚备份：`configs/deploy.yaml.p2bak`（切换前的 advisory 配置）、`hermes-browser.bak-20261229-1427`（切换前的 `79896cc` advisory 二进制）；回滚 = 改回 advisory/off 重启，无需回退二进制。
  - **探针（17/17 全过）**：无人持有拒（`Error [LEASE_REQUIRED]` + journal `verdict=reject_required`）、持有者静默放行、他人持有拒（`LEASE_HELD` 且点名 holder）、混合流程（MCP acquire → crossdesk CLI `lease adopt` → `lease exec` → MCP 前台仍放行）、后台通道工具与 `lock_tab` 豁免、释放后恢复拒绝。首轮探针 3 处误报均为探针自身 bug，修正后复跑全绿——两条写探针的事实：① `switch_tab` 的 `tab_id:0` 在**参数校验层**即被拒（`tab_id is required`），到不了租约钩子（钩子在校验之后，本就不该有日志行）；取激活 tab id 应用 `lock_tab {}` 的 `Tab locked: <id>` 解析；② `input_lease_acquire` 回复在 wire 上是 JSON 字符串字面量（引号带转义），`lease_id` 提取用 32-hex 正则。首轮留在 server 里的探针租约已用 CLI release 释放。
  - **驱动冒烟**：SSO 续期驱动手动触发一轮——授权 UI 流程与既往成功周期逐拍一致（授权码确认 → 正常收尾 SIGTERM + `release ok`），strict 下其会话零拒绝行；本轮 telegram 确认因 TLS 抖动未发出（curl 35，下一 30 分钟节拍自动补验，既往已知链路问题）。头脑风暴按 skill v0.2.3 跑 **BS-004-smoke-strict**：MCP acquire（600s TTL）→ crossdesk CLI adopt → `switch_tab` 放行 → 3 次 `lease exec` 包裹的 xdotool（`--delay 90` 输入经 get_content 逐字校验）→ MCP release + token 文件删除，全程零拒绝、约 3 分钟。
  - DoD 满足：44.3 strict 生效，两驱动正常流程不受影响。巡检 cron `43ad007b5102` 继续作 tripwire（strict 下 `verdict=reject*` 行属已生效拦截，仍按异常告警）。PLAN 的 P0～P3 全部完成。

### 11.5 P3 可观测与收尾（按需）

- [ ] **P3-1** `hermes-browser lease status --json` 接入监控。
- [ ] **P3-2** 占用超时 Telegram 通知（复用 `sso-control.sh` 的 `notify`）。
- [ ] **P3-3** 调研 OQ1：crossdesk 人工接管是否有可订阅事件。
- [ ] **P3-4** 评估 OQ2：同一 tab 被两个会话锁定后的写交错是否需要处理。
- [x] **P3-5** `[input_lease]` 行对 Unicode 方向控制符与零宽字符的转义：`leaseLogValue` 渲染 JSON 字面量时，对 Cc / Cf 类字符做与 `[session_origin]` 相同的 `\uXXXX` 后处理（原 `session_origin.go` 的 `originEscapeFormatChars`，P3-5 起移到 `lease_enforce.go`、更名 `escapeLogFormatChars`，两行共用；解码值与语法不变）。来源：P2-8a 审计（2026-12-20）——`holder` / `purpose` 是客户端可控文本，这些字符会原样落进 journal，在 `journalctl` 里可造成视觉重排；不影响机器解析与归因。
  执行记录（2026-12-29，分支 `todo/P3-5-lease-line-bidi-escape`，未 push）：实现如上——`leaseLogLine` 的全部七个字段值统一走 `leaseLogValue` → `escapeLogFormatChars`（`mode` / `tool` / `verdict` / `session` / `expires_in_s` 是固定枚举或服务端生成的会话 ID，转义对其为 no-op，但走同一路径保持语法单源；仍是一物理行、一次 Write）。测试（`internal/mcp/lease_enforce_test.go`）：`TestFrontendLeaseLogLineFormat` 新增 3 个精确匹配行（U+202E + U+200B/U+200C 混中文——中文保持可读、控制符只以 `\uXXXX` 出现；DEL 与 U+009B；U+1D173 的代理对转义），表运行器统一加“渲染行内无原始 Cc/Cf 字节”扫描，往返清单加 U+009B/U+0085、零宽+FEFF、U+1D173/U+E0001 三项；新增端到端用例 `TestFrontendLeaseLogEscapesBidiAndControlRunes`（真实租约的 advisory 判定行：恰一物理行、逐 rune 无原始 Cc/Cf、含 `\uXXXX` 渲染、解码与输入一致）。变异自检（仓库外副本 `/tmp/p35-mutant`，仅去掉 `leaseLogLine` 的转义后重跑租约日志用例）：3 个精确匹配行与端到端用例全部失败（端到端逐 rune 报出 U+202E / U+200B / U+009B / U+007F / U+1D173 原始字节），变异被杀；`[session_origin]` 路径不受影响、其既有用例仍绿。门禁：改动文件 `gofmt -l` 为空；`make lint` 通过；`GOTOOLCHAIN=go1.27.3 make test-race` 全 7 包 ok。提交：实现与测试 `fa9f815`（feat(lease)），本记录随 docs(lease) 提交。
  审计记录（2026-12-29，针对原提交 `fa9f815` 与 `13aebf7`；修复为其后的 `3183d7b`（test）与本条所在的 `docs(lease):` 提交，未 push、未合并）：① **helper 迁移等价**——机械替换（删两个函数体 + 改引用 + 删 `fmt` / `unicode` import）后 `session_origin.go` 与 `lease_enforce.go` 对 master 的残差只有注释；`escapeLogFormatChars` / `isLogFormatRune` 的函数体与 master 的 `originEscapeFormatChars` / `originIsFormatRune` 改名后逐字节相同（455 / 101 字节）。两棵源码树（`git archive 07248ec` 与 `13aebf7`）上 40 组输入的 `sessionOriginLogLine` 输出 80/80 逐字节相同、23 个 SessionOrigin 用例同名全绿；`leaseLogLine` 的 160 行输出恰 15 行不同、全部是含 Cc/Cf 的输入（C0、U+2028 / U+2029、无效 UTF-8 由 encoding/json 自己转义，两边相同）。② **顺序**——转义发生在 JSON 字面量之内（`escapeLogFormatChars(leaseLogValue(v))`）；"先转义后引号"、"转义后再引号"两种错写在两条线上都被杀死；"转义两次"是等价变异（输出只含 ASCII 转义文本，二次无害，不会出现 `\\u` 双重转义）。③ **变异**（仓库外副本，`go test -race -count=1 ./internal/mcp/` 全包；28 项全部可编译，1 项首版被编译器杀死后改写重跑）：原提交 **24 杀 / 2 等价存活 / 2 缺口**。缺口一：`[session_origin]` 只转义 `client`（不转义 `version` / `from` / `id`）全绿——从没有用例把 Cc/Cf 放进 `version`；缺口二：所有 astral 字符都转成代理对（emoji 可读性未钉，且纯 emoji 字面量不含 Cc/Cf、在 `ContainsFunc` 短路处就返回，必须与格式符同在一个值里才进循环）。修复后 **26 杀 / 2 等价存活**（去掉 `ContainsFunc` 短路、转义两次）；新增 `TestEscapeLogFormatChars` 直接钉 helper 契约（未加引号的渲染原样返回、encoding/json 自带的转义不动、全 Unicode 范围按 Cc/Cf 表扫描、幂等）。④ **传输损坏复核**——`lease_enforce_test.go` 对 master 只少 3 行（2 行注释改写 + 往返清单拆成两行且 5 个原条目俱在）；`wantTail` 原始字符串与 `line sep<U+2028>here` 条目逐字节同 master；分支源码、测试与新增文档文本里无原始 Cc/Cf 字节（夹具一律写成 Go 转义序列）。⑤ **文档**——DESIGN §4.4 与 `lease_enforce.go` 的注释原把 ESC 列为"encoding/json 原样放行"，实际 C0 由 encoding/json 自己转义、到达后处理的只有 DEL、C1 与 Cf，已改写；OPERATIONS §3.7 的新增句是效果陈述、准确。⑥ **门禁**：gofmt、`make lint`、`GOTOOLCHAIN=go1.27.3 make test-race` 7 包 ok；`extension/`、`internal/ws` 零改动；新增用例 `-race -count=3 -shuffle=on` 稳定，`-short` 下照跑。

