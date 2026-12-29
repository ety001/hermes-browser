# Hermes Browser 运维手册：部署、多任务共存、已知问题与改进 backlog

> 以当前代码实现为准（2026-12-18）。安装步骤见根 README.md；行为语义见 docs/DESIGN.md。

## 1. 部署与升级

```bash
# 构建（纯 Go 单二进制）
cd ~/workspace/hermes-browser && make build && make test-race

# 服务侧（44.3 crossdesk）：替换二进制 + 重启
# 44.3 上是**系统级** systemd 单元（/etc/systemd/system/hermes-browser.service），不是 user 单元；
# 二进制与配置都在 /root/Apps/hermes-browser/，以 root 运行。替换前先备份旧二进制。
ssh crossdesk 'systemctl restart hermes-browser'
curl -s http://127.0.0.1:19875/health             # → {"status":"ok","extension_connected":true}
```

- **只改 Go 侧**（internal/*）：替换二进制重启即可，扩展无需动。
- **改 extension/**（background.js/content.js/manifest.json）：必须到 `chrome://extensions/` 点 🔄 重载扩展；重载后 WS 自动重连（指数退避，最长 30s），页面中残留的旧 content script listener 可能产生 `Receiving end does not exist` 告警，不影响功能。
- 修改任何后建议跑 `make verify`（起服务 + health + initialize + tools/list）。

## 2. 部署实例差异检查

仓库代码 ≠ 运行中二进制。排障前先确认 44.3 上跑的版本：

```bash
ssh crossdesk 'systemctl status hermes-browser --no-pager | head -4; sha256sum /root/Apps/hermes-browser/hermes-browser'
# 本地：sha256sum hermes-browser（make build 的产物）。两者一致才说明 44.3 跑的是当前代码；
# 行为与 docs/DESIGN.md 不符时优先怀疑版本落后。
```

## 3. 故障排查速查

### 3.1 大响应必断连（截图后全部命令报 NO_EXTENSION_CONNECTED）

历史根因（2026-09-30 已修）：coder/websocket 默认 32KB 消息上限，截图 base64（数 MB）超限拆连接。现默认 `read_limit=64MB`。若复发：检查 config 是否重置了 `websocket.read_limit`，或响应是否超上限。

### 3.2 Hub 死锁（历史，2026-09-30 已修）

`UnregisterClient` 曾持写锁做阻塞式 channel 发送导致全 Hub 死锁；现为非阻塞 select+default（`Hub.UnregisterClient`，internal/ws/hub.go）。症状：所有命令永久挂起 → 重启服务恢复。再遇先看这里。

### 3.3 execute_js 报 JS_EXECUTION_ERROR 且换页面正常

页面自身 CSP/Trusted Types 拒绝 eval（实测：gemini.google.com 必拒）。这不是 bug：改用 get_content / get_field_state / resync_input（静态注入，CSP 免疫）。AWS sign-in 的密码框状态读取用 `get_field_state`；React 输入不同步用 `resync_input`。

### 3.4 操作"没反应"但无报错

常见于：目标 tab 不是窗口可见 tab（真实输入打到别的 tab）或页面框架对合成事件无响应（Material 菜单触发器等）。诊断顺序：list_tabs 看激活态 → get_field_state 取 rect 确认元素位置 → 必要时 switch_tab 后重试。

### 3.5 screenshot 报 TAB_NOT_VISIBLE

设计行为（DESIGN.md §3.2/§D6）：目标 tab 不是窗口可见 tab。switch_tab 切过去再截；不要期望后台截图。

### 3.6 扩展重连窗口

服务重启后扩展指数退避重连（1s/2s/4s…上限 30s），期间命令报 NO_EXTENSION_CONNECTED，5-10s 自动恢复；`ss -tnp | grep 19876` 看到 ESTAB 即恢复。

### 3.7 租约错误：LEASE_HELD / LEASE_NOT_OWNER / LEASE_REQUIRED（P1 落地；`LEASE_REQUIRED` 与日志行随 P2-4 落地；44.3 自 2026-12-29 14:27 起 `mode=strict`——不持租约即拒绝；2026-12-19～12-29 曾为 advisory）

`LEASE_HELD` / `LEASE_NOT_OWNER` 是 `input_lease_*` 工具返回的文本，`LEASE_REQUIRED` 是强制模式下前台变更工具的返回文本（都是 server 内状态，见 DESIGN.md §4.3），不进 WS 协议层：

- `Error [LEASE_HELD]: holder=<h> purpose=<p> expires_in_s=<n>`：租约被他人持有，`input_lease_acquire` 没拿到——`wait_s` 缺省或为 0 时立即返回；给了 `wait_s`（CLI 的 `--wait`）则等满这段时间仍被占才返回。`expires_in_s` 是持有者的剩余寿命（向上取整）——默认租期 120s、上限 600s，到期即失效，无需持有者配合。处理：需要前台就等（客户端循环重试，单次 `wait_s` ≤ 30，服务端把单次阻塞钳制在 `max_wait_s`），或与持有者协调；`input_lease_status` / `lease status` 随时可查持有者与剩余时间。读路径与后台通道工具不受租约影响，可继续用。
- `Error [LEASE_NOT_OWNER]: <原因>`：`input_lease_renew` / `input_lease_release` 的调用方不是当前持有者。原因两种：`lease is held by <holder>`（被他人接管）与 `no lease is currently held`（已过期、已释放，或 server 重启过——租约是纯内存状态）。处理：重新 acquire；持有者应在自己的写序列结束后显式 release，忘记 release 由 TTL 兜底。
- 人工强制释放：`lease release --force`——先 `status` 取得当前 holder，再读**本机**该 holder 的 token 文件（`~/.hermes-browser/lease/<holder>.token`）去释放。限制：依赖 CLI 与 server（及 holder）同用户；会话绑定租约（经 MCP 取得、没 adopt 过）在本机没有 token 文件，无法强制释放，CLI 输出 `lease: 该租约无本地 token，无法强制释放，将在 <n> 秒后过期` 并以 1 退出——只能等 TTL 到期（当前 holder 的名字不合 `[A-Za-z0-9_-]+`、不可能有 token 文件时同理）。
- `Error [LEASE_REQUIRED]: acquire the input lease before <tool>`：只在 `input_lease.mode: strict` 下出现（advisory 下是同一码的警告、正文不同：`Warning [LEASE_REQUIRED]: the input lease is not held by this session; strict mode would reject <tool>`，跟在工具文本之后、工具照常执行）——调用方没有持有租约（从未取得、已过期或已释放）却调用了前台变更工具（`switch_tab`、`new_tab`、未加锁的 `navigate`、目标为可见 tab 的 `close_tab`，`tab_id: 0` 即当前可见 tab）。strict 下不执行。处理：先 `input_lease_acquire`（被占见第一条），再重试。44.3 当前 `mode=off`，不会出现。
- `[input_lease]` 日志行：server 只在 `mode=advisory` / `strict` 且调用方非租约持有者调用前台变更工具时输出，每次判定一行写到 stderr（`mode=off` 与持有者调用无日志）。一条判定始终是一个物理行，值要么是裸 token、要么是 JSON 字符串。**怎么读**：`[input_lease]` 前缀之后恰好七个 `key=value`（`mode` `tool` `session` `verdict` `holder` `purpose` `expires_in_s`，顺序固定、每个字段必出）——按空格切分、再按每个 token 的**第一个** `=` 切分；值是裸 token（非空、仅可打印 ASCII、不含空格 / `"` / `=` / `\`，如 `aws-sso-auth`、`mcp-session-<uuid>`、`120`）时直接可用，`""` 开头或含空格等字符的值是 JSON 字符串字面量，用 `strconv.Unquote` / `json.Unmarshal`（或 Python `json.loads`）解码——空值、含空格/引号/等号/反斜杠/换行/非 ASCII 的值、超过 256 rune 的值（截断并以 `…` 结尾）都走这条。另外，控制符与格式符（Unicode Cc/Cf：换行转义之外的 ESC、DEL、C1 控制符、双向覆盖 U+202E、零宽字符等）在字面量里一律写成 `\uXXXX` 转义（P3-5 起，与 `[session_origin]` 同一后处理）——解码值不变，`journalctl` 里不会被视觉重排；正常的非 ASCII（如中文）保持可读。`verdict=warn` 只出现在 advisory（照常执行），`reject` / `reject_required` 只出现在 strict（未执行）；`holder` 为 `""` 即无人持有。归因时注意：`session=` 是 mcp-go 的会话 ID（客户端每次 initialize 都换），**不指名客户端**（P2-8a 起 server 在 initialize 时记一行 `[session_origin]`，把会话 ID 连到客户端，见下一条）；纯 CLI 取得的租约对任何 MCP 会话都算非持有者（见 DESIGN.md §4.4 与 PLAN §3.2 混合流程）。字段含义的权威定义见 PLAN-INPUT-LEASE.md §11.4 P2-4 执行记录。44.3 当前 `mode=off`，排障仍只能靠工具返回值。
- `[session_origin]` 日志行（P2-8a）：每个 MCP 会话在 `initialize` 时写**一行**到 stderr——`[session_origin] id=<会话 ID> client=<clientInfo.name> version=<clientInfo.version> from=<客户端 IP>`。只在 POST + `initialize`（且 `clientInfo.name` 是 JSON 字符串）时产生，中间件挂在**鉴权内层**（无凭证的 401 不产生日志）；`tools/call`、通知、GET（SSE 流）、DELETE 都不产生——不是访问日志。`version` 不是字符串（数字、null）时照记、记作 `""`：mcp-go 对这种 initialize 回 JSON-RPC 错误但照样建立会话，会话存在就得能归因；`clientInfo` 缺失、不是对象或 `name` 不是字符串的 initialize 不记。请求体必须是**一个** JSON 值（与 mcp-go 的解析一致）：对象后带尾巴（`{…} x`、两个拼接的对象）按畸形处理、不记。`id` 取**响应头** `Mcp-Session-Id`（新会话的 ID 只出现在响应里），响应头没有时回退请求头的，两者都没有就不记；值的引号规则与 `[input_lease]` 相同（裸 token 或 JSON 字符串字面量），另外控制符与格式符（换行、回车、NUL、ESC、DEL、双向覆盖 U+202E、零宽字符等 Unicode Cc/Cf）在字面量里一律写成 `\uXXXX` 转义——解码值不变，但 `journalctl` 里不会被视觉重排、也伪造不出第二行；正常的非 ASCII（如中文）保持可读。`client` / `version` 超 64 rune 截断并以 `…` 结尾，`from` 是 `RemoteAddr` 去端口（非 host:port 形式截断到 64 字节）——它记的是 TCP 对端：经 Hermes 网关来的会话记网关所在主机，驱动直连记驱动所在主机，同一主机上的多个会话靠 `client` 区分；一条一行、一次 Write，并发不交错。**只记这四项**——不记凭证（Authorization）、query、Cookie、请求体其余内容与任意 header（单测 `TestSessionOriginNeverLogsCredentials` 用真实形状的凭证与敏感字段逐项核对）。**怎么把一条 `[input_lease]` 归因到客户端**：`journalctl -u hermes-browser | grep -E '\[session_origin\]|\[input_lease\]'`，按 `[input_lease]` 的 `session=` ↔ `[session_origin]` 的 `id=` 连接（每个经 initialize 建立、且 `clientInfo.name` 是字符串的会话恰有一条；name 缺失或不是字符串的 initialize 不记，这类会话的判定行对不上来源，按"未解释来源"处理）。已知客户端的 `client=` 取值：CLI = `hermes-browser-lease-cli`（`version=1.0.0`，`internal/cli/client.go`）、SSO 驱动 = `sso-443-authorize`（`version=1`，`aws-sso-helper/sso-443-authorize.py` 的 initialize）、Hermes 网关 = `hermes-agent`（源码层核对：hermes-agent 的 `tools/mcp/transport.py` 给 MCP `ClientSession` 传 `Implementation(name="hermes-agent", version=<Hermes 版本>)`；44.3 上未实测，观察期确认）。**量级**：每个会话一行、与请求数无关（不是每请求日志）。CLI 每条命令一个会话（ADR D12），所以每次 `hermes-browser lease …` 恰有一行 `client=hermes-browser-lease-cli version=1.0.0`（`exec` 的续租走同一会话，不再加行）；Hermes 网关一次（重）连一行；SSO 驱动每轮一行。按当前节拍（SSO 约每 30 分钟一轮）每天约几十行，CLI 的行数等于人工 / 回退路径上实际执行的命令数——它由命令次数封顶，不随请求增长。

### 3.8 lease CLI 的退出码与降级行

- **退出 75**（`EX_TEMPFAIL`）：`acquire` / `exec` 没拿到租约——被他人持有，且 `--wait`（默认 0，即不等待）用尽后仍然如此；`exec` 此时**不执行命令**。stderr 有完整的 `Error [LEASE_HELD]: …` 行，按 §3.7 处理（实测：被占时 `acquire --wait 2` 约 2 秒后退出 75）。
- **退出 1**：用法错误（子命令/flag、`--holder` 字符集）、配置错误（含 `-c` 指向不存在的文件，见 §3.9）、鉴权失败（401/403）、`adopt` 校验失败、`release` 无可用 token 或被拒（`LEASE_NOT_OWNER`，stderr 原样输出）、`release --force` 无法释放（会话绑定租约）。这一类**不降级**——是配置/环境问题，应当暴露而不是吞掉。
- **退出 0 + `WARN: input lease unavailable, proceeding without lease`**：租约系统不可用的降级路径（§3.7 / PLAN §3.7）。判定落在每一次 `input_lease_*` 调用上，原因在 WARN 的下一行 `lease: (…)` 给出，只有两种：
  - `the server predates the input_lease tools`（JSON-RPC `-32602` `tool '…' not found`）——server 是没升级的旧二进制；
  - `server unreachable`（连接层不可达）——server 没起、端口不对、网络问题。
  降级时 `exec` 照常执行命令（退出码取命令的），其余子命令按成功返回。见到 WARN 先确认 server 已换成含 input_lease 工具的二进制并正常运行，再重试；不建议在降级状态下跑需要前台互斥的写序列。
- `exec` 的其余退出码 = 被执行命令自己的退出码（信号终止 128+信号号，无法启动 127）；命令运行期间的自动续租失败只向 stderr 报告（`lease: WARN renewal failed…`），不改变退出码。

### 3.9 配置路径指向不存在的文件（启动即退出，P1-7）

`-c` 与 `HERMES_BROWSER_CONFIG` 是显式指定：路径不存在（含悬空符号链接）→ `config file not found: <path>`；存在但不是普通文件（目录、FIFO 等）→ `config path is not a regular file: <path>`；其它 stat 错误（无权限等）→ `checking config file <path>: …`。server 侧 stderr 前缀 `Failed to load config: ` 并以退出码 1 退出；CLI 侧前缀 `lease: ` 同样退出 1。约定路径（`./config.yaml`、`~/.hermes-browser/config.yaml`）找不到不是错误，按默认值启动。

对 systemd（44.3 为系统级单元 `/etc/systemd/system/hermes-browser.service`）：`ExecStart` 里 `-c` 的路径写错时 server 启动即失败、单元起不来（journal 里能看到上面的错误文本），不再静默按默认值运行——升级后单元起不来的第一件事就是核对 `ExecStart` 的路径。

## 4. 多任务共存（44.3：Gemini 头脑风暴 × AWS auto auth）

> 2026-12-19 起两套自动化都通过**前台输入租约**仲裁（设计与接入规范见 [docs/PLAN-INPUT-LEASE.md](PLAN-INPUT-LEASE.md) §3、§5）。进程探测（pgrep）降为 server 不可用时的兜底。`mode` 现为 `strict`（2026-12-29 14:27 起，PLAN 的 P2-9）：不持租约的会话调用前台变更工具会被拒（`Error [LEASE_*]`，被拒调用零线缆命令），持有者照常；advisory 时代（2026-12-19 23:54 ～ 2026-12-29 14:27）只追加 `Warning [LEASE_*]` 并留一行 `[input_lease]` 日志。经 Hermes 使用 44.3 前台工具的会话都必须按 PLAN §5 接入租约（MCP `input_lease_acquire` → CLI `lease adopt` 混合流程）。

44.3 上跑着两套自动化，共享同一个 Chrome、同一个扩展、同一个 MCP server。凡是会动前台的动作（OS 级键鼠输入、切换可见 tab）都必须在持有租约时进行；读操作与轮询不需要租约。

| holder | 驱动 | 接入方式 | 持有窗口 |
|--------|------|---------|---------|
| `aws-sso-auth` | AWS SSO 续期：`sso-watch.sh`（Hermes 的 30 分钟间隔任务）在 token 剩余不足 50 分钟时触发 `aws-sso-helper --browser-target crossdesk` → `sso-443-authorize.py`，经 crossdesk MCP（vm109）桌面级驱动 + 本服务 MCP 操作浏览器 | MCP 会话绑定：`input_lease_acquire`（`ttl_s=300`，被占时每次 `wait_s=30`、最多 6 次，用尽则放弃本次、退出 1）→ 主循环每 100 秒续租 → 结束时释放（含被 systemd 终止时，退出码 143） | 整个授权流程：只需确认时约 1 分钟，完整登录 4–7 分钟，最长 15 分钟（`authorize()` 状态机的 deadline 900 秒，从状态机启动算起；此前的关残留 tab、等 Chrome（上限 90 秒）与收尾也在持有期内）。租约等待最长再加 180 秒 |
| `gemini-brainstorm` | Gemini 头脑风暴（skill `devops/gemini-brainstorm-443`） | 混合流程：MCP `input_lease_acquire` → CLI `lease adopt` → 每条 xdotool 用 `lease exec` 包 → 立即 `input_lease_release`（Hermes 的 MCP 工具清单未刷新时走 CLI `lease acquire` 回退，见 skill） | 每个写序列几秒到两分钟；点完发送立即释放，轮询与读回复期间不持有 |

新增会动 44.3 前台的自动化，必须按 PLAN §5 的接入规范走租约，并在 PLAN §5.3 登记 holder 名与持有窗口。

### 能做什么 / 不能做什么（实测结论）

- ✅ **只读操作可全程并行**：get_content / get_field_state / wait_for / list_tabs。Gemini tab 在后台时 DOM 照常可读（需先 lock 该 tab，见 DESIGN.md §3.1/§3.2）。
- **写操作由租约串行化**：xdotool 真实点击/打字、菜单点击、文件对话框、剪贴板都作用在当前前台/焦点上——不持租约就做，会把按键打进别人的页面（2026-12-19 接入前实测到一次：头脑风暴的写序列刚开始，续期驱动的授权页就抢走了前台，只是时间上错开才没有相撞）。`screenshot` 不发输入，但只能拍到当时的前台。所以写操作只在持有租约时进行，而且不要在写序列之间长时间持有（发送后就释放）。
- ⚠️ **lock 仍要短持**：sso-443-authorize.py 对 hermes-browser 的页面探测依赖它**自己会话**的锁或当时的激活 tab（它传的 `tab_id` 并非对每个工具都生效，见 PLAN §5.1 末尾的改进建议）。代码里 lock 已按会话隔离（P2-2 / P2-3）——另一方的 `lock_tab` 不再劫持它的命令（B2 关闭；44.3 自 2026-12-19 起运行含此改动的构建）；但锁外工具的"激活 tab"回退仍随真实前台变化，另一方不持租约就 `switch_tab`（44.3 当前是 advisory：照常执行、只警告；strict 下才会被拒）仍会把它的探测指到别的 tab，导致其续期 fail-closed（30 分钟后巡检自动重试，非致命但应避免）。lock 的持有期要极短（读完就 `unlock_tab`）。

### 动前台之前：先查租约

```bash
ssh crossdesk '/root/Apps/hermes-browser/hermes-browser -c /root/Apps/hermes-browser/configs/deploy.yaml lease status'
# held: true 时输出 holder / purpose / expires_in_s——按 §3.7 等它释放或到期；
# held: false 表示当前无人持有前台租约。
```

- 取得租约本身是原子的，所以正常情况下不需要"先查再取"：直接按各自 skill / 驱动的流程去取，被占会得到 `LEASE_HELD`（CLI 退出 75）。`lease status` 用来在被占之后判断要等多久：`holder=aws-sso-auth` 通常 1–7 分钟、最长 15 分钟；`holder=gemini-brainstorm` 用默认租期 120 秒、每个写序列结束即释放，通常 2 分钟内到期。每 30 秒再查一次；不要对别人的租约用 `release --force`（它也只对本机有 token 文件的租约有效）。
- 驱动的租约段可以直接验证而不触发授权：`SSO443_LEASE_ONLY=1 python3 ~/.local/bin/sso-443-authorize.py`（真实取得一次租约约 5 秒；被占时最长等 180 秒后退出 1）。它成功时 stdout 没有输出，结果看 tai-worker 的 `~/.hermes/logs/sso-443-authorize.log` 末尾：`[lease] acquire ok` / `renew ok` / `release ok` 三行才算验证通过；末尾只有 `[lease] WARN: …` 行（`HB 不可用…本次无租约` 或 `input lease unavailable…`）时退出码同样是 0，但那表示没连上 server 或对端是旧版本，等于没验证。不要在头脑风暴的写序列期间运行它。

> **二进制没升级之前不要跑这条命令。** P1-11 部署前（2026-12-19 07:12 之前，44.3 上现已换成含 CLI 的构建）跑的是不含 CLI 的旧版本（P0-7 部署的 `74f8851` 构建），它不认识 `lease`：`lease` 被当成位置参数，进程按同一份配置再去启动一个 server——端口已被在跑的 service 占用，stderr 报 `HTTP server error: … bind: address already in use`（WebSocket 同款），然后一直等信号，ssh 会话挂住（本机以该版本的源码构建实测）。Ctrl-C 断开即可，不影响在跑的 service；`… lease -c <配置> status` 的写法在旧版本上还会把 `lease` 当成 `-c` 的值——读不到配置、落到 stdio 模式，并可能在 `~/.hermes-browser/.token` 生成一个新 token。版本核对见 §2。

**进程探测是兜底，只在租约不可用时用**（server 是旧版本、连不上，或要操作的二进制还没升级）：续期驱动跑在 tai-worker 上而不是 44.3 上，所以要查 tai-worker——`ssh tai-worker "pgrep -f '^python3 .*sso-443-authorize[.]py' | wc -l"` 为 0 才动手。不要在 crossdesk 上 pgrep——驱动不在那里，能匹配到的只有调用方自己的命令行或瞬时的命令包装进程（误命中）；也不要把 `.sso-watch.status` 里的 `sso=authorizing` 当作"仍在跑"的依据（驱动退出后它不更新，要到下一次巡检才改写）。tai-worker 的 `~/.hermes/logs/sso-443-authorize.log` 可以佐证：2026-12-19 起驱动把租约段写进这个文件——取得时记 `[lease] acquire ok`，正常结束或被回收时记 `[lease] release ok`（P1.5-3b 于 2026-12-19 09:47 部署，此前的轮次被回收时不收尾、同样没有这一行）；`[lease] renew ok` 只在授权流程持续 100 秒以上时出现（只需确认的轮次约 50 秒，没有这一行）。有 `acquire ok` 而没有 `release ok`，说明驱动还在跑，或者被 SIGKILL / 崩溃、没走到收尾（租约靠 300 秒 TTL 回收）；只有 `acquire 被占` 行的是等满 180 秒后放弃（其后是 `FAIL: 前台租约被占用…`），没持有过租约。

### lease CLI 的使用（44.3）

44.3 上二进制不在 PATH、也没有默认路径的配置文件，调用形式固定为**全路径 + 显式 `-c`**（指向 server 运行用的同一份配置；CLI 用它拿 MCP 地址与 Bearer token，所以 **CLI 与 server 须同用户**——44.3 上即 root）：

```
/root/Apps/hermes-browser/hermes-browser -c /root/Apps/hermes-browser/configs/deploy.yaml lease <子命令> [flags]
```

- 子命令：`status`（查询）、`acquire`（取得并保存 token）、`adopt`（把 MCP 会话取得的租约登记到本地，混合流程见 PLAN-INPUT-LEASE.md §3.2）、`exec`、`release`；flag 与退出码的完整清单见 docs/PRODUCT.md §5 与 `lease --help`。
- `exec` 的语义：先续租（`--lease-id` → holder 的本地 token 文件）或直接 acquire（`--wait` 默认 0，被占退出 75 不执行命令），成功后运行 `--` 之后的命令；命令运行期间每 `expires_in_s/3`（下限 1 秒）自动续租一次，覆盖单条长命令（如数十秒的 `xdotool type`）；**命令结束不释放**——一次写序列 = 若干次 `exec` + 末尾一次 `lease release --holder <h>`。
- token 文件目录：`~/.hermes-browser/lease/<holder>.token`（内容为 `lease_id`，文件 0600、目录 0700）。

### 强制模式（`input_lease.mode`）的语义

`mode` 决定四个**前台变更工具**（`switch_tab`、`new_tab`、未加锁的 `navigate`、目标为可见 tab 的 `close_tab`）被**非持有者**调用时的行为。持有者调用、读类工具与后台通道工具在三种模式下行为完全相同（无警告、无日志、无线缆差异）；拒绝集合与逐模式文本的完整定义见 docs/DESIGN.md §4.4。

| mode | 非持有者调用前台变更工具 | `[input_lease]` 日志 |
|------|------|------|
| `off`（默认） | 照常执行，与没有租约系统完全相同 | 无 |
| `advisory` | 照常执行；响应末尾追加 `Warning [LEASE_HELD]: …`（他人持有时）或 `Warning [LEASE_REQUIRED]: …`（无人持有时） | 每次判定一行，`verdict=warn`（读法见 §3.7） |
| `strict` | **不执行**：`Error [LEASE_REQUIRED]: acquire the input lease before <tool>`（无人持有）或 `Error [LEASE_HELD]: …`（他人持有） | 每次判定一行，`verdict=reject` / `reject_required` |

strict 下"纯 CLI 取得的租约对任何 MCP 会话都算非持有者"——同一 agent 混用 MCP 与 CLI 时必须按 PLAN-INPUT-LEASE.md §3.2 的混合流程（MCP acquire → CLI `lease adopt`）走，否则 MCP 侧的前台调用会被拒。

### 44.3 当前部署状态（2026-12-29）

以 PLAN-INPUT-LEASE.md 的 P2-9 / P3-5 执行记录为准：44.3 运行的是 master `9969901` 的构建（2026-12-29 14:27 部署，sha256 `071340ea…`），含 P0～P3-5 全部改动；`deploy.yaml` 的 `input_lease.mode: strict`（其余三个键取默认值）。P2-9 部署前的备份：配置 `configs/deploy.yaml.p2bak`（advisory 版），旧二进制 `hermes-browser.bak-20261229-1427`（即 P2-8a 的 `79896cc` advisory 构建；更早的备份 `bak-20261218` / `bak-20261219-0712` / `bak-20261219-2354` / `bak-20261220-0143` 仍在）。生效探针 17/17 全过（无人持有拒 / 持有者放行 / 他人持有拒 / 混合流程 adopt+exec / 后台通道豁免 / 释放后恢复拒绝），SSO 续期驱动与头脑风暴（BS-004-smoke-strict）两轮冒烟零拒绝。巡检 cron 继续运行：strict 下 `[input_lease]` 的 `verdict=reject*` 行属**已生效的拦截**，仍按异常告警（有人试图绕过租约就该知道）。

### 切换强制模式的操作步骤（备查；`advisory` 已于 2026-12-19 随 P2-7 执行，`strict` 已于 2026-12-29 随 P2-9 执行）

0. 前提一：44.3 已换上含 P2-4 强制钩子的构建——2026-12-19 起已满足（见上一小节）；更早的 `129cc90` 构建只校验 `mode` 的取值，没有代码读取它，在它上面只改 `mode` 并重启**不会**有任何强制效果。
   前提二（切 `strict` 时）：先重启 Hermes 网关，让 44.3 的 MCP 工具清单刷新为 23 个工具（工具清单不会随 server 升级自动刷新）。否则 `gemini-brainstorm-443` 拿不到 `input_lease_acquire`，只能走 CLI `lease acquire` 回退，而纯 CLI 租约对任何 MCP 会话都是非持有者——它写序列里的 `switch_tab` 在 strict 下会被拒（advisory 下只是警告；2026-12-20 00:04:18 实测到这一条）。其他经 Hermes 使用 44.3 前台工具的会话同理，strict 生效前确认它们已按 PLAN §5 接入租约。
1. 备份配置：`ssh crossdesk 'cp /root/Apps/hermes-browser/configs/deploy.yaml /root/Apps/hermes-browser/configs/deploy.yaml.bak-<日期>'`。
2. 编辑 `deploy.yaml` 的 `input_lease.mode`：改为目标值（`advisory` 或 `strict`；整个 `input_lease` 段不存在时新增它，其余三个字段可省略、保留默认值）。值必须是 `off` / `advisory` / `strict` 之一——非法值会让 server 启动即失败（`input_lease.mode must be one of off, advisory, strict, got "<值>"`，journal 可见，见 §3.9 的 systemd 影响）。
3. 确认没有正在进行的前台任务（`lease status` 为 `held: false`，且续期驱动未在跑——探测方法见本节"进程探测是兜底"一段），然后 `ssh crossdesk 'systemctl restart hermes-browser'`（44.3 为系统级单元）。
4. 验证：
   - `/health` 返回 `{"status":"ok","extension_connected":true}`；`tools/list` 仍为 23 个工具；
   - advisory：任一 MCP 会话（非持有者）先 `list_tabs` 取当前激活 tab 的 id，对同一 id 调一次 `switch_tab`——响应末尾应出现 `Warning [LEASE_*]`，且 server 的 stderr 出现一行 `[input_lease] mode=advisory … verdict=warn`（`journalctl -u hermes-browser` 确实收录 server 的 stderr，2026-12-19 实测）；
   - strict：同样一次调用应被拒（`Error [LEASE_REQUIRED]: …`）且日志 `verdict=reject_required`；由**同一个 MCP 会话**调 `input_lease_acquire` 取得租约后重试应成功（租约按会话绑定；若改用 CLI `lease acquire` 取得，对这个会话仍算他人持有、得到 `LEASE_HELD`），验证后记得 `input_lease_release`；
   - 最后跑一轮现有驱动的正常流程作回归（Gemini 头脑风暴含带截图的写序列 + 一次 auth），确认各自的租约段不受影响。
5. 回滚：把 `mode` 改回 `advisory` 或 `off`，再重启即恢复；无需回退二进制（租约与 tab 状态都在内存，重启即清）。

## 5. 已知问题与改进 backlog

### 5.1 已落地（原 audit 建议中已实现）

| 项 | 状态 |
|----|------|
| Hub.UnregisterClient 死锁风险（S4） | ✅ 非阻塞 select（`Hub.UnregisterClient`，internal/ws/hub.go） |
| WS read_limit 导致截图断连（E3 相关） | ✅ read_limit 默认 64MB |
| switch_tab 接受科学计数法字符串 tab_id | ✅ |
| get_content 截断（T2 部分） | ✅ 追加 `[content truncated]`（无 total_length 字段） |
| waitForTabComplete 超时应 reject 而非 resolve（E1） | ✅ 现在 reject + TIMEOUT 码（background.js `waitForTabComplete`） |
| B1：mcp 包 `s.lockedTabID`/`s.lastTabID` 多客户端数据竞争 | ✅ `mu sync.Mutex` + 访问器 `lockedTab`/`setLockedTab`/`lastTab`/`setLastTab`/`withTabState`（server.go），纯内存的读-判定-写原子；并发回归测试 `internal/mcp/concurrency_test.go`（PR #3、#5，2026-12-18）；CI 自 PR #2 起每次 push/PR 跑 `make lint` + `make test-race`。P2-2 起状态按 MCP 会话存储（`tabStates` map）；P2-3 起不再向扩展同步 lock，"Go 侧写入与扩展往返交错、两边不一致"的问题随之消失（残留的只是同会话内跨一次扩展往返的检查-写入，见 docs/DESIGN.md §4.2）；扩展侧 lock 降为 legacy，仅连接时清遗留 |
| B2：lock 语义 per-session 化（按 MCP session ID 隔离，而非进程级单值） | ✅ PLAN-INPUT-LEASE.md P2-2（2026-12-19）：lock 与 lastTab 存入 `tabStates map[string]*tabState`（key 为 `sessionID(ctx)`；无会话身份的调用方共享 `""` 一项，保持单客户端行为不变）；P2-3 停止向扩展同步、连接时清遗留锁。两个 agent 在含 P2-2 / P2-3 的构建上可各自持锁互不劫持（44.3 自 2026-12-19 起运行该构建），见 docs/DESIGN.md §3.1 / §4.2 |
| B4：lastTabID 兜底语义澄清或移除 | ✅ 随 P2-2 关闭（2026-12-19）：lastTab 同样按会话存储，A 的未加锁 navigate / new_tab 不再影响 B 的定向；显式 `tab_id` 仍优先于本会话 last，`tab_id=0` 原样转发。见 docs/DESIGN.md §4.2 |
| B11：前台输入租约（4 个 `input_lease_*` 工具 + `hermes-browser lease` CLI；44.3 当前 `mode=advisory`） | ✅ `internal/lease` 状态机 + `internal/mcp/lease_tools.go` + `internal/cli`（PLAN-INPUT-LEASE.md P1-1～P1-9，2026-12-19）；TTL 默认 120s（钳制 10–600s）、惰性过期、`wait_s` 上限 30s；advisory / strict 的强制钩子已随 P2-4 落地（`internal/mcp/lease_enforce.go`，默认 `mode=off` 不生效；44.3 自 2026-12-19 起 `advisory`（P2-7），切 strict 属 P2-9，见 §5.2 的 B12）。使用说明见本文件 §3.7 / §3.8 / §4，接口见 PRODUCT.md §2 / §5，设计见 DESIGN.md §4.3 / §4.4 |
| B14：MCP 会话空闲回收（服务端，默认 24 小时） | ✅ 随 P1-9b 落地（2026-12-19）：`mcp.NewStreamableHTTPHandler` 默认挂 `WithSessionIdleTTL(24h)`、保持默认 stateless 会话管理器，main.go 经它挂载；调查记录、残留风险与生效条件（需重启 server）保留在 §5.2 的 B14 行，代码注释也指向那里 |

### 5.2 未落地 backlog（按影响排序）

| # | 项 | 影响 | 来源 |
|---|----|------|------|
| B3 | 工具暴露可选 `tab_id` 参数（内容类工具） | 免 lock 即可定向后台 tab（audit T5，当年提出未采纳） | audit |
| B5 | networkidle 真实现（PerformanceObserver）或文档明示简化版 | SPA 兼容性 | audit C2 |
| B6 | cleanText 保留 pre/code 原始缩进 | 代码块可读性 | audit E5 |
| B7 | wait_for 轮询改 setTimeout 退避（现为 rAF） | CPU 占用 | audit E6 |
| B8 | WS token 移出 query param（首条消息认证） | token 可能进日志 | audit A1 |
| B9 | token 文件与配置文件路径关系澄清 | 困惑 | audit C1 |
| B10 | get_content 截断返回 total_length | LLM 判断信息完整性 | audit T2 |
| B12 | 租约强制模式 advisory → strict 的部署与验证（B2 的 per-session lock 已随 P2-2 关闭；强制钩子**代码**已随 P2-4 落地并在单测中验证，44.3 已于 2026-12-19 换上含钩子的构建并切 `advisory`（P2-7）；观察 ≥1 周（P2-8）后切 `strict` 是 P2-9，**尚未执行**，操作步骤见 §4，故本项不标完成） | 未遵守的经 server 工具不再抢前台 | [PLAN-INPUT-LEASE.md](PLAN-INPUT-LEASE.md) P2 |
| B13 | 启用 mcp-go `server.WithRecovery()` 并补一条 panic 回归测试 | 现状：本仓库 `NewServer` 构造 `NewMCPServer` 未传任何 option（internal/mcp/server.go，`NewServer` 内），而 v0.53.0 的 tool handler 中间件默认为空（mcp-go v0.53.0 `NewMCPServer` 把 `toolHandlerMiddlewares` 初始化为空切片，server/server.go:626；本行其余行号同属 go.mod 钉住的 v0.53.0）——tool handler panic 不被捕获，穿透 JSON-RPC dispatcher（server/hooks.go:139 注释）；StreamableHTTP 路径上 `HandleMessage` 由 `handlePost` 同步调用、跑在 HTTP handler goroutine 内（server/streamable_http.go:606），所以只落到 net/http 的按连接兜底：该连接被关闭，客户端得到 EOF 而非 JSON-RPC 错误响应，进程不退出、重连后原会话可继续（2026-12-18 以 mcp-go v0.53.0 实测）。建议：构造 server 时传 `server.WithRecovery()`（无参数；把 panic 转成 JSON-RPC `INTERNAL_ERROR`（-32603）错误响应，server/server.go:375-391）并补一条 panic 回归测试 | 审计 PR #4 时发现（2026-12-18） |
| B14 | **MCP 会话空闲回收（服务端）——CLI 侧已修；服务端已落地（P1-9b，2026-12-19，默认 24 小时）。** | 现状（调查时）：`cmd/server/main.go` 的 `NewStreamableHTTPServer` 不传任何 option，mcp-go v0.53.0 在未配置 `WithSessionIdleTTL` 时**不回收**会话（`NewStreamableHTTPServer` 仅在 `sessionIdleTTL > 0` 时启动 sweeper；该 option 的注释："A zero or negative value disables the sweeper (the default)"）。会话只在客户端发来 DELETE 时被清理（`handleDelete` → `Terminate` + `cleanupSessionState`），而 `/mcp` 整段挂在鉴权中间件后面——不带 Bearer 的 DELETE 得 401，会话就留下。P1-8 审计（2026-12-19）实测：CLI 原 `Close()` 的 DELETE 不带凭证、且 `exec` 根本不关会话，6 次调用残留 6 个会话；已修（凭证经 RoundTripper 覆盖所有请求、`exec` 也关闭；修后 6/6 终止、DELETE 全部 200）。残留风险：被杀的 agent、崩溃或不实现 DELETE 的 MCP 客户端（含 tai-worker 的自写 `McpHttp`，未核实）仍会在 server 进程生命周期内各留一个会话（`MCPServer.sessions` 与 `activeSessions` 各一项 + 一个 `streamableHttpSession`：通知 channel 容量 100 × 48 字节 ≈ 4.8 KB，另 3 个容量 10 的请求 channel 与一个 `sync.Map`），server 以 systemd 长期运行时只增不减（这是服务端回收落地之前的状态；现在这类会话空闲超过 24 小时即被回收，见下文 (c)）。**调查结论（mcp-go v0.53.0 源码 + 实测，TTL=1s）**：(a) 保持默认的 `StatelessGeneratingSessionIdManager`、只加 `WithSessionIdleTTL(T)`：sweeper 每 `max(T/2, 1s)` 清掉空闲超过 T 的会话的 per-session 传输状态并注销；会话 ID 仍能通过（只校验格式），**空闲超过 T 的长连接客户端下一次调用照常成功**（server 为它新建临时会话，实测 `err=nil`、会话 ID 不变），客户端既不会、也不需要重新 initialize；代价是它不再登记在通知列表里、`clientInfo`/capabilities 丢失，直到它下次 initialize（或它的独立 GET 流重连，见 (d)）——本 server 目前不向客户端推送任何通知，无实际影响。(b) **不要**同时切 `WithStateful(true)`：其 `InsecureStatefulSessionIdManager` 把回收的会话标为 terminated，客户端下一次调用得 404，mcp-go 客户端报 `ErrSessionTerminated`（"need to re-initialize"）且**不会自动重新 initialize**（实测第二次调用同样失败），自写客户端拿到 HTTP 404 → sso 驱动 fail-closed 中止本次续期；并且它的 `terminated` tombstone 永不删除，本身又是每会话一项的泄漏。(c) **已实施：** `server.WithSessionIdleTTL(24 * time.Hour)`（sweeper 间隔 12h），只作为"客户端不发 DELETE"的兜底：24h 远大于任何合法客户端的空闲间隔（MCP agent 会话两次工具调用之间可空闲数小时到数天），而 lease 的 `owner_session` 与 P2 的 per-session tab lock 都按会话 ID 字符串存放在本仓库自己的状态里，不依赖 mcp-go 的 per-session store，回收不影响它们。风险：若将来依赖会话登记（服务端通知推送、跨调用的 sampling/elicitation 持久会话），空闲超过 TTL 后需重新 initialize 才能恢复。改动点已随 P1-9b 落地：创建对外 transport 抽为 `internal/mcp` 的 `mcp.NewStreamableHTTPHandler`（默认挂 `WithSessionIdleTTL(24h)`，保持默认 stateless 管理器、未启用 WithStateful；main.go 改调它），`internal/mcp/session_idle_test.go` 钉住回收 / 回收后同一会话 ID 继续可用 / 活跃不回收 / 会话绑定租约仍可续租四条行为（审计后扩为 8 个用例，另加 `cmd/server/main_test.go` 2 个，见 (g)）；需重启 server 生效（44.3 重启窗口，P1-11）。**审计补充（P1-9b 审计，2026-12-19：mcp-go v0.53.0 源码 + 进程内用例 + Python MCP SDK 实测）。** (d) "空闲"的精确定义：`touchSession` 只在两处被调用——POST 到达时（`handlePost`，在处理之前，所以进行中的请求不会续期）与独立 GET SSE 流写出一个事件之后（`handleGet`）。打开着但静默的 GET 流不算活动；打开（或重连）一次 GET 流算活动，并把已被回收的会话重新登记。回收动作只有会话管理器的 `Terminate` 加 `cleanupSessionState`（注销、删 active-session 条目、删 per-session stores、删 last-activity 条目），不关闭任何连接、不打断进行中的请求：进行中的 POST 与打开的 GET 流各自持有会话对象的引用，照常完成——进程内实测，`input_lease_acquire` 的等待方在等待期间会话被回收，释放后仍被唤醒、应答 200、按原会话 ID 持有租约。(e) GET 流被断开（server 重启、代理空闲超时）之后：mcp-go 客户端（`WithContinuousListening`）的 `listenForever` 1 秒后自动重连并带同一会话 ID，只有 404 / 405 才停止；Python MCP SDK（Hermes 所用，本机 Hermes 运行环境里是 2.3.0）在发出 `notifications/initialized` 后即打开独立 GET 流，断开后 1 秒重连（同一会话 ID），连续 2 次异常后放弃该流、POST 照常；该流还受 httpx 读超时约束（Hermes 配 300s），静默超过读超时即 `ReadTimeout`，实测（读超时调到 2s）重连一次后不再有 GET 流——SDK 的既有行为，与本改动无关。(f) Python 客户端实测（TTL=1s，隔离的探针 server：`mcp.NewStreamableHTTPHandler` + 鉴权中间件）：initialize → 打开 GET 流 → 空闲 3s 被回收（流未被关闭）→ 同一会话 `tools/call input_lease_status` 200 → server 端断流 → SDK 1 秒后带同一会话 ID 重连、会话再次被回收 → 同一会话 `tools/call` 200；全程一次 initialize，关闭时 DELETE 200。结论：默认 stateless + 24h 对现有长连接客户端（mcp-go、Python）没有可见影响。(g) 覆盖：`internal/mcp/session_idle_test.go` 8 个用例（原 4 个，加生产默认值与 extra 覆盖、回收确实清掉三张表、GET 流的回收与恢复、等待中的 acquire）与 `cmd/server/main_test.go` 2 个（HTTP 接线启动 sweeper、stdio 占位不启动）。变异（仓库外副本，只跑 `TestSession`，24 项）：原提交存活 16 项，补测后 22 项被杀；存活的 2 项是已知边界——main.go 调用点若额外传 `WithStateful(true)`，24h TTL 下测试观察不到（靠评审；`internal/mcp` 的用例只钉函数自身的默认值）；sweeper 间隔公式在亚秒 TTL 下与 1s 下限等价（`max(T/2, 1s)`，生产的 12h 只是源码结论） | 审计 PR #13 时发现（2026-12-19）；P1-8 审计记录；P1-9b 审计补充（2026-12-19） |

### 5.3 维护纪律

- 改行为先更新 docs/DESIGN.md 对应小节（本文档与代码强锚定，漂移即是债）。
- 新增工具必须：internal/mcp 注册（tools.go；server 本地工具如 `input_lease_*` 在 lease_tools.go，不经扩展）+ 需要扩展执行的再加 background.js 路由（BACKGROUND_METHODS 或 content.js dispatch）+ README 工具表 + docs/PRODUCT.md 工具清单同步。属于前台变更（PLAN-INPUT-LEASE.md §2.3）的新工具还必须接入 `checkFrontendLease`——`TestFrontendLeaseCallSites` 钉死调用点恰为四处，新增时要一并更新守护测试与 §2.3。
- tab lock 只存 server 侧、按 MCP 会话隔离：不要再向扩展同步 lock（扩展侧锁是浏览器级全局，会劫持别的会话，理由见 docs/DESIGN.md §3.1 / D8）；扩展自己的 `lock_tab` / `unlock_tab` 是 legacy 命令，server 只在扩展每次连接时发一次 `unlock_tab` 清旧版本留下的遗留锁。
