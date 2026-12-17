# Hermes Browser 产品文档

> 以当前代码实现为准（as-built），用于指导后续开发与维护。
> 依据：extension/background.js、extension/content.js、internal/*（cmd/server、mcp、ws、config、auth）代码审读 + 44.3 部署实例实测（2026-12-18）。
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
| 多 Agent 共享一台浏览器 | 多个 MCP 客户端会话可同时接入（并发语义见 docs/DESIGN.md §5） |

### 非目标（明确不做）

- 不做多浏览器 profile / 多实例管理（一个 server 绑定一个 Chrome 的一个 Extension）。
- 不做人机验证绕过。
- 当前不提供 per-client 会话隔离（lock 是浏览器级全局，见 DESIGN.md §4）。
- 不做后台 tab 截图（captureVisibleTab 平台限制，见 DESIGN.md §4.3）。

## 2. 工具清单（19 个，与 internal/mcp/tools.go 注册一致）

所有工具经 MCP 暴露为 `<name>`；Hermes 侧自动加前缀（如 `mcp_hermes_browser_443_click`，前缀取决于 config.yaml 中的 server 名）。

### Tab 管理（Background 直处理）

| 工具 | 参数 | 返回 | 备注 |
|------|------|------|------|
| `list_tabs` | — | `[{id,url,title,active}]` | lock 免疫 |
| `switch_tab` | `tab_id`（必填，number 或含科学计数法的字符串） | `{switched,url,title}` | 使目标 tab 成为窗口可见 tab |
| `new_tab` | `url?` | `{tab_id,url,title}` | 有 lock 时报 `TAB_LOCKED` |
| `close_tab` | `tab_id?` | `{closed}` | 省略 = 关当前激活 tab |
| `lock_tab` | `tab_id?` | `{locked,tab_id,url,title}` | 省略 = 锁当前可见 tab；**浏览器级全局** |
| `unlock_tab` | — | `{locked,previous_tab_id}` | lock 免疫 |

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

## 3. 安全模型

1. **统一 Token**：顶层 `token` 同时用于 MCP HTTP（Authorization: Bearer）与 WebSocket（query param）；`server.http.token` / `websocket.token` 可分别覆盖。留空则首次启动生成 64 字符 hex 并持久化到 `~/.hermes-browser/.token`。
2. **监听范围**：HTTP 与 WebSocket bind 独立配置；跨机部署时 HTTP 才需要 0.0.0.0，WebSocket 永远 127.0.0.1。
3. **Origin 白名单**：`websocket.allowed_extensions` 配置时校验升级请求 Origin（chrome-extension://<id>）。
4. **WS 消息上限**：`websocket.read_limit` 默认 64MB（截图 base64 响应很大， coder/websocket 默认 32KB 会断连，见 OPERATIONS.md §3.1）。
5. **健康检查无鉴权**：`/health` 仅暴露 `{status, extension_connected}`。

## 4. 配置参考

配置路径优先级（高→低）：`-c` 参数 → 环境变量 `HERMES_BROWSER_CONFIG` → `./config.yaml` → `~/.hermes-browser/config.yaml` → 可执行文件同目录。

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
  default_timeout: 30000              # ms；Hub 侧等待 = max(该值,10s)+10s
  screenshot_format: "jpeg"
  screenshot_quality: 80
  max_content_length: 500000
logging:
  level: "info"
  file: ""                      # 留空输出 stderr
```

环境变量覆盖：`HB_` 前缀 + `_` 分层，如 `HB_TOKEN`、`HB_SERVER_HTTP_BIND`、`HB_WEBSOCKET_BIND`、`HB_BROWSER_DEFAULT_TIMEOUT`、`HB_LOGGING_LEVEL`。

stdio 模式：`server.http.bind` 留空时启用；stdin 为 terminal 时打印 WARNING（防误挂起）。stdio 模式下 WebSocket 端口仍需监听（Extension 只认 WebSocket）。

## 5. 部署形态

- **Scenario A 同机**：Hermes 与 Chrome 同机，两个端口都绑 127.0.0.1。
- **Scenario B 跨机**：Hermes 远程 → `http://<browser-ip>:19875/mcp`；WebSocket 只在本机。
- 服务建议以 systemd user service 运行（enable-linger）；完整安装步骤见仓库根 README.md。
