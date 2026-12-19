# Hermes Browser 产品文档

> 以当前代码实现为准（as-built），用于指导后续开发与维护。
> 依据：extension/background.js、extension/content.js、internal/*（cmd/server、mcp、ws、config、auth、lease、cli）代码审读 + 44.3 部署实例实测（2026-12-18）+ 本机真实二进制冒烟（2026-12-19）。
> 历史设计稿（plans/v1-v6）与审计报告（audit/）已移除，仍然有效的结论已合并进 docs/PRODUCT.md、docs/DESIGN.md、docs/OPERATIONS.md。

## 1. 产品定位

Hermes Browser 是一个 MCP bridge：让 Hermes Agent 通过 MCP 协议控制一台**真实的 Chrome 浏览器**（继承用户全部登录态），而不是 Playwright/Puppeteer 的自动化实例。

### 解决什么问题

- 内置 `browser_*` 工具依赖本地 Playwright Chromium，部分环境因缺系统库不可用。
- 自动化浏览器实例没有用户登录态，且容易被反爬识别（Cloudflare、人机验证）。
- Chrome Native Messaging 占用 stdin/stdout，与 MCP stdio transport 冲突，且不支持跨机部署。

### 典型用户与场景

| 场景 | 说明 |
|------|------|
| Agent 网页操作 | 登录态页面的抓取、点击、表单、截图（如 X、Discord、Steem 前端） |
| CSP 严格页面 | AWS sign-in、Gemini 等 Trusted Types/CSP 严格页面，用静态注入类工具（get_field_state / resync_input）替代 execute_js |
| AWS SSO 设备授权 | tai-worker 的 `sso-443-authorize.py` 通过本服务对 44.3 Chrome 完成 Builder ID 授权（读页面状态用 execute_js） |
| 多 Agent 共享一台浏览器 | 多个 MCP 客户端会话可同时接入（并发语义见 docs/DESIGN.md §4；前台输入互斥见 docs/DESIGN.md §4.3） |

### 非目标（明确不做）

- 不做多浏览器 profile / 多实例管理（一个 server 绑定一个 Chrome 的一个 Extension）。
- 不做人机验证绕过。
- 不做同一 tab 上并发写的互斥（两个会话锁定同一个 tab 的写交错不做仲裁，见 DESIGN.md §4.2 的按会话 lock 与 PLAN-INPUT-LEASE.md §9 的 OQ2）。
- 不做后台 tab 截图（captureVisibleTab 平台限制，见 DESIGN.md §3.2）。

## 2. 工具清单（23 个，与 internal/mcp/server.go 的 registerTools() 注册一致）

所有工具经 MCP 暴露为 `<name>`；Hermes 侧自动加前缀（如 `mcp_hermes_browser_443_click`，前缀取决于 config.yaml 中的 server 名）。

### Tab 管理（Background 直处理）

| 工具 | 参数 | 返回 | 备注 |
|------|------|------|------|
| `list_tabs` | — | `[{id,url,title,active}]` | lock 免疫 |
| `switch_tab` | `tab_id`（必填，number 或含科学计数法的字符串） | `{switched,url,title}` | 使目标 tab 成为窗口可见 tab |
| `new_tab` | `url?` | `{tab_id,url,title}` | 本会话有 lock 时报 `TAB_LOCKED`（server 侧拒绝） |
| `close_tab` | `tab_id?` | `{closed}` | 目标按 DESIGN.md §2 优先级链解析：本会话有 lock 时关锁定的 tab（显式 `tab_id` 也不会改变它）；否则显式 `tab_id` 优先（`tab_id: 0` 原样转发——扩展收到 0 时关闭当前窗口的激活 tab），省略时关本会话的 lastTab，都没有才落到激活 tab |
| `lock_tab` | `tab_id?` | `{locked,tab_id,url,title}` | 省略 = server 用 `list_tabs` 的 active 项解析可见 tab；**按 MCP 会话隔离**（见下） |
| `unlock_tab` | — | `{locked,previous_tab_id}` | lock 免疫；只影响本会话的锁 |

**`lock_tab` / `unlock_tab` / `navigate` / `new_tab` 的按会话语义**（P2-2 / P2-3）：tab 锁与"最近打开的 tab"（lastTab）都是 **server 侧按 MCP 会话**的状态——每个 MCP 会话只看自己的锁与 lastTab，互不影响；无 MCP 会话身份的调用方共享一项（行为与旧版全局一致）。server 不再把锁同步给扩展：扩展自己的 `lock_tab` / `unlock_tab` 命令是 **legacy**，仅在扩展每次连接时被 server 发的一次 `unlock_tab` 清除旧版本同步的遗留锁（正常部署下扩展侧锁恒为 0）。锁定的 tab 被关闭时由 server 清锁（判定方式见 docs/DESIGN.md §3.1）。

### 导航与截图（Background 直处理）

| 工具 | 参数 | 返回 | 备注 |
|------|------|------|------|
| `navigate` | `url`（必填）、`wait_until?`（domcontentloaded/load/networkidle）、`timeout?` ms | `{url,title}` | 未加锁 = **必开新 tab**；加锁 = 在锁定 tab 内加载 |
| `screenshot` | `format?`(jpeg/png)、`quality?`、`selector?` | 图片 | 仅窗口可见 tab（否则 `TAB_NOT_VISIBLE`），不自动激活 |

### 页面交互（Content Script）

| 工具 | 参数 | 返回 | 备注 |
|------|------|------|------|
| `click` | `selector`（必填）、`timeout?` | `{clicked,tag,text}` | 合成 click（el.click()），对 Material 菜单触发器等可能无效 |
| `type` | `selector`、`text`（必填）、`clear_first?`、`press_enter?` | `{typed,length}` | 仅 input/textarea/contenteditable |
| `hover` | `selector`（必填） | `{hovered,tag,text}` | 合成事件 |
| `scroll` | `direction?`(up/down)、`amount?`(one_page/half_page/`Npx`) | `{scrolled,scroll_y,scroll_height}` | |
| `select_option` | `selector`、`value`（必填） | `{selected,value}` | |

### 内容与脚本（Content Script）

| 工具 | 参数 | 返回 | 备注 |
|------|------|------|------|
| `get_content` | `selector?`、`type?`(text/markdown/html) | 字符串 | 选择器多匹配时只返回第一个；超 `browser.max_content_length`（默认 500000 字符）截断并追加 `[content truncated]` |
| `execute_js` | `expression`（必填）、`return_value?`（默认 true） | `{value,type}` | MAIN world 注入绕过 CSP **传输层**，但页面自身的 eval 类 CSP/Trusted Types（如 Gemini）仍会拒绝 |
| `wait_for` | `selector`（必填）、`state?`(visible/hidden/attached/detached)、`timeout?` | `{found,elapsed}` | 内部 requestAnimationFrame 轮询 |

### 表单状态与同步（静态注入，CSP 免疫）

| 工具 | 参数 | 返回 | 备注 |
|------|------|------|------|
| `get_field_state` | `selector` 或 `text_prefix`、`focus?`、`click?` | `{found,focused,rect{x,y,w,h},screen_off{x,y},tag,value_len}` | 读元素实时 DOM 状态；rect+screen_off = OS 屏幕坐标（供 xdotool 等 OS 级输入使用）；为 AWS sign-in 场景而加 |
| `resync_input` | `selector`（必填） | `{found,value_len}` | 修密码管理器自动填充后 React `_valueTracker` 不同步（AWS CloudScape "couldn't verify" 根因） |

### Cookie（Background 直处理）

| 工具 | 参数 | 返回 |
|------|------|------|
| `get_cookies` | `url?`、`name?` | `[{name,value,domain,path,secure,httpOnly}]` |

### 前台输入租约（Server 内，不经扩展）

四个 `input_lease_*` 工具是纯 server 内状态（internal/lease + internal/mcp/lease_tools.go）：不向扩展发任何 WS 命令，扩展断连时仍可用。语义与设计全案见 docs/DESIGN.md §4.3 / §4.4 与 docs/PLAN-INPUT-LEASE.md。

#### `input_lease.mode`：三种强制模式（P2-4 已落地，默认 `off`）

`mode` 决定四个**前台变更工具**（`switch_tab`、`new_tab`、未加锁的 `navigate`、目标为可见 tab 的 `close_tab`，`tab_id: 0` 即可见 tab）被**非持有者**调用时的行为。持有者调用、读类工具（screenshot / list_tabs / get_cookies）与后台通道工具（get_content、click 等）在三种模式下行为完全相同——无警告、无日志、无额外往返。

| mode | 非持有者调用前台变更工具 | `[input_lease]` 日志 |
|------|------|------|
| `off`（默认） | 照常执行，行为与没有租约系统完全相同 | 无 |
| `advisory` | 照常执行；响应**末尾**追加警告——他人持有时 `Warning [LEASE_HELD]: holder=… purpose=… expires_in_s=…`，无人持有时 `Warning [LEASE_REQUIRED]: the input lease is not held by this session; strict mode would reject <tool>`（工具自身文本逐字节不变） | 每次判定一行，`verdict=warn` |
| `strict` | **不执行**——无人持有时 `Error [LEASE_REQUIRED]: acquire the input lease before <tool>`；他人持有时 `Error [LEASE_HELD]: holder=… purpose=… expires_in_s=…` | 每次判定一行，`verdict=reject` / `reject_required` |

- 被拒的调用不产生任何工具命令（`close_tab` 判定可见性所需的一次 `list_tabs` 除外——目标为 0、持有者与 off 模式下都没有这次往返）；无法判定可见性（扩展未连接、list_tabs 失败、无 active 项）按可见处理。
- 日志行写到 server 的 stderr，格式 `[input_lease] mode=<m> tool=<t> session=<s> verdict=<v> holder=<h> purpose=<p> expires_in_s=<n>`：字段顺序固定、一条判定一个物理行，值是裸 token 或 JSON 字符串字面量（读法见 docs/OPERATIONS.md §3.7，权威定义见 PLAN-INPUT-LEASE.md §11.4 P2-4 执行记录）。归因注意：`session=` 是 mcp-go 会话 ID，不指名客户端；**纯 CLI 取得的租约对任何 MCP 会话都算非持有者**——混用 MCP 与 CLI 时按 PLAN-INPUT-LEASE.md §3.2 的混合流程（MCP acquire → CLI `lease adopt`）。
- 44.3 目前运行 `79896cc` 构建（2026-12-20 01:43 部署，PLAN 的 P2-7 / P2-8a），`mode=advisory`：不持租约的前台调用照常执行、追加警告并留一行 `[input_lease]` 日志；strict 拒绝要等观察期后切换（P2-9），操作步骤见 docs/OPERATIONS.md §4。

| 工具 | 参数 | 成功返回 | 失败返回 |
|------|------|---------|---------|
| `input_lease_acquire` | `holder`（必填，string）、`purpose?`（string）、`ttl_s?`（number，默认取配置 120；钳制 10–max_ttl_s）、`wait_s?`（number，默认 0；上限 max_wait_s 30） | `{lease_id, holder, expires_in_s}` | 被占：`Error [LEASE_HELD]: holder=… purpose=… expires_in_s=…` |
| `input_lease_renew` | `ttl_s?`、`lease_id?`（给了就只按 token 校验，否则按 MCP 会话） | `{expires_in_s}` | `Error [LEASE_NOT_OWNER]: <原因>`——原因指名当前持有者（`lease is held by <holder>`），或 `no lease is currently held` |
| `input_lease_release` | `lease_id?` | `{released: true}` | `Error [LEASE_NOT_OWNER]: <原因>`（同上） |
| `input_lease_status` | `lease_id?`（给了 `owner_is_caller` 只按该 token 判定，会话身份被忽略） | `{held, holder, purpose, acquired_at, expires_in_s, owner_is_caller}`（`acquired_at` 为 RFC3339，空闲时为空串） | —（只读，永不阻塞） |

- `holder` 缺省或为空白时报 `Error: lease: holder must not be empty`；参数类型不对时报 `Error: <参数> must be …`（handler 逐参数校验，不静默丢弃）。
- 租约同一时刻至多一条；TTL 到期即失效（惰性清理，无需持有者配合）；server 重启 = 租约释放。
- 同一个 MCP 会话重复 `input_lease_acquire` 是幂等续租：返回原来的 `lease_id`，登记的 holder / purpose 不变（即使这次传了别的名字），只后移过期时刻；别的会话即使用同名 holder 也会得 `LEASE_HELD`——holder 只是登记信息。

## 3. 安全模型

1. **统一 Token**：顶层 `token` 同时用于 MCP HTTP（Authorization: Bearer）与 WebSocket（query param）；`server.http.token` / `websocket.token` 可分别覆盖。留空则首次启动生成 64 字符 hex 并持久化到 `~/.hermes-browser/.token`。
2. **监听范围**：HTTP 与 WebSocket bind 独立配置；跨机部署时 HTTP 才需要 0.0.0.0，WebSocket 永远 127.0.0.1。
3. **Origin 白名单**：`websocket.allowed_extensions` 配置时校验升级请求 Origin（chrome-extension://<id>）。
4. **WS 消息上限**：`websocket.read_limit` 默认 64MB（截图 base64 响应很大， coder/websocket 默认 32KB 会断连，见 OPERATIONS.md §3.1）。
5. **健康检查无鉴权**：`/health` 仅暴露 `{status, extension_connected}`。

## 4. 配置参考

配置路径优先级（高→低）：`-c` 参数 → 环境变量 `HERMES_BROWSER_CONFIG` → `./config.yaml` → `~/.hermes-browser/config.yaml` → 可执行文件同目录（未实现，见 `ResolveConfigPath`）。

**前两级（`-c`、`HERMES_BROWSER_CONFIG`）是显式指定**：路径不存在（含悬空符号链接）报 `config file not found: <path>`，存在但不是普通文件（目录、FIFO 等）报 `config path is not a regular file: <path>`——server 启动即失败（stderr 前缀 `Failed to load config: `，退出码 1），不再静默按默认值运行；其它 stat 错误（无权限等）报 `checking config file <path>: …`。**后两级找不到只是没有配置文件**（按默认值启动），不是错误。

```yaml
token: ""                       # 留空自动生成 → ~/.hermes-browser/.token
server:
  http:
    bind: "0.0.0.0:19875"       # 留空 = stdio 模式（检测 stdin 是否为 pipe）
websocket:
  bind: "127.0.0.1:19876"
  allowed_extensions: []
  read_limit: 67108864          # 默认 64<<20
browser:
  default_wait_until: "networkidle"   # 简化实现：load 事件 + 500ms（非真 networkidle）
  default_timeout: 30000              # ms；Hub 侧等待 = （该值 ≥ 10s 时取该值，否则取 60s）+ 10s
  screenshot_format: "jpeg"
  screenshot_quality: 80
  max_content_length: 500000
logging:
  level: "info"
  file: ""                      # 留空输出 stderr
input_lease:
  default_ttl_s: 120            # 未指定 ttl_s 时的租期（秒）
  max_ttl_s: 600                # ttl_s 上限（下限固定 10 秒）
  max_wait_s: 30                # 服务端单次阻塞等待上限（秒，不变量 I7）
  mode: "off"                   # off | advisory | strict；advisory 警告 + 日志、strict 拒绝（钩子已落地；44.3 当前为 advisory）
```

- `input_lease` 段可整体省略（含升级前的旧配置文件）：文件里没写的字段、以及整个段不存在，都保留默认值，所以升级前的配置文件原样可用。
- 校验（文件与环境变量覆盖之后）：`mode` 必须是小写的 `off` / `advisory` / `strict`（错误 `input_lease.mode must be one of off, advisory, strict, got "<值>"`）；三个数值必须为正（错误 `input_lease.default_ttl_s must be positive, got <n>`，`max_ttl_s` / `max_wait_s` 同式）。不合法则启动失败。

环境变量覆盖：`HB_` 前缀 + `_` 分层，如 `HB_TOKEN`、`HB_SERVER_HTTP_BIND`、`HB_WEBSOCKET_BIND`、`HB_BROWSER_DEFAULT_TIMEOUT`、`HB_LOGGING_LEVEL`、`HB_INPUT_LEASE_DEFAULT_TTL_S`、`HB_INPUT_LEASE_MAX_TTL_S`、`HB_INPUT_LEASE_MAX_WAIT_S`、`HB_INPUT_LEASE_MODE`。环境变量在文件之后生效；三个数值变量非整数时按既有 `HB_*` 约定静默忽略（同 `HB_BROWSER_DEFAULT_TIMEOUT`），`HB_INPUT_LEASE_MODE` 是字符串、取值会过上面的校验。

stdio 模式：`server.http.bind` 留空时启用；stdin 为 terminal 时打印 WARNING（防误挂起）。stdio 模式下 WebSocket 端口仍需监听（Extension 只认 WebSocket）。

## 5. lease CLI 参考

`hermes-browser lease <子命令>` 在**浏览器机器上**运行（可经 ssh 调用），通过 server 的 MCP HTTP 端点调用四个 `input_lease_*` 工具：Bearer token 取自 `-c` 指定的同一份 server 配置，所以 **CLI 与 server 必须同用户运行**。地址由 `server.http.bind` 推导（通配 host（`0.0.0.0` / `[::]` / 省略 host 的 `:19875`）拨号到 `127.0.0.1`，路径 `/mcp`；`bind` 为空报 `HTTP bind not configured`，非法 bind 在拨号前报错、不走降级路径）。子命令分发先于 server 启动路径，`hermes-browser -c x.yaml lease …` 与 `hermes-browser lease -c x.yaml …` 两种写法都可用。

| 子命令 | 行为 | 退出码 |
|--------|------|--------|
| `status [--json]` | 查询当前租约并打印（`--json` 原样输出工具的六字段单行 JSON，默认渲染成人类可读的六行） | 0 |
| `acquire --holder H [--purpose P] [--ttl S] [--wait S]` | 取得租约，并把 `lease_id` 写入 `~/.hermes-browser/lease/H.token` | 0 成功；75 被占（stderr 原样输出 `Error [LEASE_HELD]: …`，不写 token 文件） |
| `adopt --holder H --lease-id ID` | 把 MCP 会话取得的租约登记到本地 token 文件（混合流程第 2 步）。校验是只读的：`input_lease_status` 带 `lease_id` 判定 `owner_is_caller` 且 holder 相符——**不用 renew 校验**，那会把租期改短 | 0；校验失败（无人持有 / 不是当前租约 / holder 不符）→ 1，不写文件 |
| `exec --holder H [--purpose P] [--ttl S] [--wait S] [--lease-id ID] -- CMD…` | 先依次用 `--lease-id`、H 的本地 token 续租，都得不到当前租约再 acquire（`--wait` 默认 0）；成功后运行 CMD，期间每 `expires_in_s/3`（下限 1 秒）自动续租一次（续租失败不杀命令，结束后向 stderr 报告；得到 `LEASE_NOT_OWNER` 即停止续租）；**命令结束不释放**——结束需显式 `release`。验证通过的 token 会写入 H 的 token 文件 | CMD 自己的退出码（信号终止 128+信号号，无法启动 127）；75 被占（不执行 CMD） |
| `release [--holder H] [--lease-id ID] [--force]` | 用 `--lease-id` 或 H 的本地 token 文件释放；token 来自文件时，成功与 `LEASE_NOT_OWNER` 都会清掉该文件（显式 `--lease-id` 不动任何文件） | 0 成功；`LEASE_NOT_OWNER`（stderr 原样输出）、无可用 token → 1 |

- `--holder` 只允许 `[A-Za-z0-9_-]+`；token 文件 `~/.hermes-browser/lease/<holder>.token`（内容为 `lease_id`），文件 0600、目录 0700，每次写入都强制收紧（已存在但权限过宽的会被 chmod 回来）。
- `acquire` 对同名 holder **不是**续租：租约还在有效期内在本机再 `acquire --holder H`（哪怕 H 的 token 文件就是当前租约）得 75——CLI 每次调用都是新的 MCP 会话，`Acquire` 的幂等只按 MCP 会话识别。延长租期用 `exec`（凭 token 文件自动续租），或调 `input_lease_renew`（带 `lease_id`，或在持有租约的那个 MCP 会话里不带）。
- `release --force`（人工排障用）：先 `status` 取得**当前** holder，再读本机该 holder 的 token 文件去释放——依赖 CLI 与 server（及 holder）同用户。会话绑定租约（经 MCP 取得、无本地 token）**无法强制释放**：CLI 输出 `lease: 该租约无本地 token，无法强制释放，将在 <n> 秒后过期` 并以 1 退出，只能等 TTL 到期（holder 名不含合法字符、不可能有 token 文件时同理，提示 `…名字不合法，没有本地 token 文件…`）。无人持有时输出 `no lease is currently held; nothing to release` 并退出 0；释放成功输出 `released holder <h> via its local token`。
- 退出码含义：0 成功；75（`EX_TEMPFAIL`）= 租约被他人持有；1 = 用法 / 配置 / 鉴权 / 其它工具错误；`exec` 除被占外取 CMD 的退出码。
- 降级（PLAN-INPUT-LEASE.md §3.7）：仅两种情况视为"租约系统不可用"——server 不认识工具（旧二进制，JSON-RPC `-32602` `tool '…' not found`）与连接不可达。此时 stderr 先打 `WARN: input lease unavailable, proceeding without lease`，下一行给原因（`the server predates the input_lease tools` 或 `server unreachable` 与底层错误），`exec` 照常执行 CMD（退出码取 CMD 的），其余子命令按成功退出。鉴权失败（401/403）与其它错误**不降级**，退出码 1——那是配置问题，应当暴露。
- `-c` 指向不存在的文件同样报错退出（见 §4）：CLI 与 server 用同一条显式路径规则。

## 6. 部署形态

- **Scenario A 同机**：Hermes 与 Chrome 同机，两个端口都绑 127.0.0.1。
- **Scenario B 跨机**：Hermes 远程 → `http://<browser-ip>:19875/mcp`；WebSocket 只在本机。
- 服务建议以 systemd user service 运行（enable-linger）；完整安装步骤见仓库根 README.md。
