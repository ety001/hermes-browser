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

`UnregisterClient` 曾持写锁做阻塞式 channel 发送导致全 Hub 死锁；现为非阻塞 select+default（internal/ws/hub.go:100-124）。症状：所有命令永久挂起 → 重启服务恢复。再遇先看这里。

### 3.3 execute_js 报 JS_EXECUTION_ERROR 且换页面正常

页面自身 CSP/Trusted Types 拒绝 eval（实测：gemini.google.com 必拒）。这不是 bug：改用 get_content / get_field_state / resync_input（静态注入，CSP 免疫）。AWS sign-in 的密码框状态读取用 `get_field_state`；React 输入不同步用 `resync_input`。

### 3.4 操作"没反应"但无报错

常见于：目标 tab 不是窗口可见 tab（真实输入打到别的 tab）或页面框架对合成事件无响应（Material 菜单触发器等）。诊断顺序：list_tabs 看激活态 → get_field_state 取 rect 确认元素位置 → 必要时 switch_tab 后重试。

### 3.5 screenshot 报 TAB_NOT_VISIBLE

设计行为（DESIGN.md §3.2/§D6）：目标 tab 不是窗口可见 tab。switch_tab 切过去再截；不要期望后台截图。

### 3.6 扩展重连窗口

服务重启后扩展指数退避重连（1s/2s/4s…上限 30s），期间命令报 NO_EXTENSION_CONNECTED，5-10s 自动恢复；`ss -tnp | grep 19876` 看到 ESTAB 即恢复。

## 4. 多任务共存约束（44.3：Gemini 头脑风暴 × AWS auto auth）

> 本节是过渡期约定（靠 agent 自觉 + pgrep 探测）。正式方案是前台输入租约，见 [docs/PLAN-INPUT-LEASE.md](PLAN-INPUT-LEASE.md)；P1.5 接入完成后本节改写为租约流程。

44.3 上跑着两套自动化，共享同一个 Chrome、同一个扩展、同一个 MCP server、同一把全局 lock：

| 任务 | 驱动方式 | 占用的独占资源 |
|------|---------|--------------|
| AWS SSO 监控（tai-worker cron `sso-watch.sh`，每 30 分钟） | 纯 CLI 检查 token 有效期 | **无**（不碰浏览器） |
| AWS SSO 续期（token 临期时触发 `aws-sso-helper --browser-target crossdesk` → `sso-443-authorize.py`） | crossdesk MCP（vm109）桌面级驱动：激活窗口、剪贴板粘贴、hotkey、a11y 坐标点击 + 本服务 execute_js 读页面状态 | **前台 tab + 键盘 + 剪贴板**；单次最长 ~15 分钟；结束 Ctrl+W 关授权 tab |
| Gemini 头脑风暴（devops/gemini-brainstorm-443 skill） | 本服务 MCP + ssh crossdesk xdotool 真实输入 | **前台 tab + 键盘**（写操作时） |

### 能做什么 / 不能做什么（实测结论）

- ✅ **只读操作可全程并行**：get_content / get_field_state / wait_for / list_tabs。Gemini tab 在后台时 DOM 照常可读（需先 lock 该 tab，见 DESIGN.md §3.1/§3.2）。
- ❌ **写操作不可并行**：xdotool 真实点击/打字、菜单点击、文件对话框、screenshot、剪贴板——都落在当前前台/焦点上，auth 运行期间会把按键打进授权页（双方都可能坏）。
- ⚠️ **lock 是互斥资源**：sso-443-authorize.py 的 execute_js 不带 tab_id，被另一方 lock 劫持会导致其续期 fail-closed（30 分钟后 cron 自动重试，非致命但应避免）。

### 写操作前的互斥探测

```bash
ssh crossdesk 'pgrep -f sso-443-authorize' && echo "AWS auth running, wait" || echo "safe"
# tai-worker 侧日志佐证：~/.hermes/logs/sso-443-authorize-*.log
```

存在进程 → 等待其退出后再执行写操作。轮询类读操作不受影响，可继续。

## 5. 已知问题与改进 backlog

### 5.1 已落地（原 audit 建议中已实现）

| 项 | 状态 |
|----|------|
| Hub.UnregisterClient 死锁风险（S4） | ✅ 非阻塞 select（hub.go:100-124） |
| WS read_limit 导致截图断连（E3 相关） | ✅ read_limit 默认 64MB |
| switch_tab 接受科学计数法字符串 tab_id | ✅ |
| get_content 截断（T2 部分） | ✅ 追加 `[content truncated]`（无 total_length 字段） |
| waitForTabComplete 超时应 reject 而非 resolve（E1） | ✅ 现在 reject + TIMEOUT 码（background.js:496-502） |
| B1：mcp 包 `s.lockedTabID`/`s.lastTabID` 多客户端数据竞争 | ✅ `mu sync.Mutex` + 访问器 `lockedTab`/`setLockedTab`/`lastTab`/`setLastTab`/`withTabState`（server.go），纯内存的读-判定-写原子；并发回归测试 `internal/mcp/concurrency_test.go`（PR #3、#5，2026-12-18）；CI 自 PR #2 起每次 push/PR 跑 `make lint` + `make test-race`。已知限制：`lock_tab`/`new_tab` 中 Go 侧状态写入与扩展往返交错，跨 I/O 不原子（既有行为，PLAN-INPUT-LEASE.md P2-3 消除）；扩展侧 lock 仍是浏览器级单值 |

### 5.2 未落地 backlog（按影响排序）

| # | 项 | 影响 | 来源 |
|---|----|------|------|
| B2 | lock 语义 per-session 化（按 MCP session ID 隔离，而非进程级单值） | 两个 agent 无法各自持锁，互相劫持 | 代码审读 + 44.3 实测 |
| B3 | 工具暴露可选 `tab_id` 参数（内容类工具） | 免 lock 即可定向后台 tab（audit T5，当年提出未采纳） | audit |
| B4 | lastTabID 兜底语义澄清或移除 | 跨客户端污染：A 的 new_tab 会被 B 的无参操作命中 | 代码审读（PLAN P2 随 B2 关闭：改为按会话） |
| B5 | networkidle 真实现（PerformanceObserver）或文档明示简化版 | SPA 兼容性 | audit C2 |
| B6 | cleanText 保留 pre/code 原始缩进 | 代码块可读性 | audit E5 |
| B7 | wait_for 轮询改 setTimeout 退避（现为 rAF） | CPU 占用 | audit E6 |
| B8 | WS token 移出 query param（首条消息认证） | token 可能进日志 | audit A1 |
| B9 | token 文件与配置文件路径关系澄清 | 困惑 | audit C1 |
| B10 | get_content 截断返回 total_length | LLM 判断信息完整性 | audit T2 |
| B11 | 前台输入租约：`input_lease_acquire/renew/release/status` 工具 + `hermes-browser lease` CLI | 多 agent 共享前台时写序列互斥；TTL 自愈；持有者可查 | [PLAN-INPUT-LEASE.md](PLAN-INPUT-LEASE.md) P1 |
| B12 | 租约强制模式（advisory → strict）与 per-session lock 落地 | 未遵守的经 server 工具不再抢前台 | [PLAN-INPUT-LEASE.md](PLAN-INPUT-LEASE.md) P2 |
| B13 | 启用 mcp-go `server.WithRecovery()` 并补一条 panic 回归测试 | 现状：本仓库 `NewServer` 构造 `NewMCPServer` 未传任何 option（internal/mcp/server.go:33-36），而 v0.53.0 的 tool handler 中间件默认为空（mcp-go server/server.go:626）——tool handler panic 不被捕获，穿透 JSON-RPC dispatcher（server/hooks.go:139 注释）；StreamableHTTP 路径上 `HandleMessage` 同步跑在 HTTP handler goroutine 内（server/streamable_http.go:606），所以只落到 net/http 的按连接兜底：该连接被关闭，客户端得到 EOF 而非 JSON-RPC 错误响应，进程不退出、重连后原会话可继续（2026-12-18 以 mcp-go v0.53.0 实测）。建议：构造 server 时传 `server.WithRecovery()`（无参数；把 panic 转成 JSON-RPC `INTERNAL_ERROR`（-32603）错误响应，server/server.go:375-391）并补一条 panic 回归测试 | 审计 PR #4 时发现（2026-12-18） |

### 5.3 维护纪律

- 改行为先更新 docs/DESIGN.md 对应小节（本文档与代码强锚定，漂移即是债）。
- 新增工具必须：internal/mcp/tools.go 注册 + background.js 路由（BACKGROUND_METHODS 或 content.js dispatch）+ README 工具表 + 本文件工具清单同步。
- lock 相关改动必须同时考虑两处状态（Go + extension）的一致性。
