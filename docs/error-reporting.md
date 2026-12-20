# 报错日志与客户端问题反馈 设计方案

> 状态：已实现（桌面端 0.3.0，构建号 300）（分支 `aninjaz/error-reporting-logs`）
> 范围：服务端「报错」后台（服务端错误 + 客户端上报）、Agent 上报接口、桌面客户端（macOS / Windows，Wails）崩溃捕获与用户主动反馈。
> 原则：**用户同意才上传**；**任何 Token / RT / AT / 私钥 / auth.json 内容绝不出本机**；所有上报内容在客户端与服务端各脱敏一次；体积、频率都有硬上限。

---

## 0. 现状（实现前必须先读）

- 服务端：`internal/server/server.go`（管理/门户 API，`requireAuth(platformOnly, h)`）、`internal/server/agent_gateway.go`（Agent 接口，`requireDevice` 校验设备证书/令牌，见 `swap_handlers.go:handleAgentSwapRequest` 作为最接近的范例）。
- 存储：`internal/store/schema.sql` + `store.go` 的迁移方式；已有 `audit_logs`、`token_events`。`store.go:safeDiagnostic` 与 `oauth.SanitizeText`（会截断到 240 字符）是现有脱敏工具。
- 管理后台：`web/admin/app.js`（侧栏：总览/账号/租户与池/设备/授权/换号审批/日志）。「日志」页现在只有 Token 与审计两个子页。
- Agent Core：`internal/agent/ipc.go`（`appendLogLocked` 仅保留内存中 50 条；`export_diagnostics` 已存在）、`core.go`、`swap.go:RequestRemoteSwap`（Agent → 服务端 HTTP 调用范例）。`IsAllowedCoreMethod` 是 IPC 白名单。
- 桌面端：`clients/desktop/bridge.go`（JS → Go 唯一入口，`shellMethods` 白名单 + `trustedWindow` 校验）、`host_darwin.go` / `host_windows.go`（拉起 `accts-agent serve-local` 子进程）、`frontend/settings.js`（通用 → 维护分区已有「导出诊断」）、`frontend/popover.js`、`frontend/ui.js`。
- 目前没有持久化日志文件，也没有崩溃捕获（`log` 写 stderr，slog 只写 Warn 到 stderr）。

---

## 1. 服务端

### 1.1 数据表（`schema.sql`，按现有迁移方式添加）

```sql
-- 客户端上报（用户主动反馈 / 崩溃 / 错误提示处一键上报）
CREATE TABLE IF NOT EXISTS client_reports (
    id TEXT PRIMARY KEY,                 -- 对用户展示的短编号，如 R-7K3F9Q（大写，无易混字符）
    tenant_id TEXT NOT NULL DEFAULT '',  -- 未认证上报为空
    device_id TEXT NOT NULL DEFAULT '',
    verified INTEGER NOT NULL DEFAULT 0, -- 1 = 通过设备身份认证上报
    kind TEXT NOT NULL CHECK(kind IN ('manual','crash','error')),
    category TEXT NOT NULL DEFAULT 'other', -- connect | switch | login | update | crash | other
    title TEXT NOT NULL DEFAULT '',      -- 一行摘要（崩溃取 panic 首行；错误取 lastError）
    description TEXT NOT NULL DEFAULT '',-- 用户填写，≤ 4000 字符
    contact TEXT NOT NULL DEFAULT '',    -- 可选，≤ 200 字符
    app_version TEXT NOT NULL DEFAULT '',
    os TEXT NOT NULL DEFAULT '',
    arch TEXT NOT NULL DEFAULT '',
    fingerprint TEXT NOT NULL DEFAULT '',-- 崩溃/错误归并用：sha256(kind|title 规范化|栈顶 3 帧)
    payload BLOB,                        -- gzip(JSON)：diagnostics、日志尾部、崩溃栈、UI 错误
    payload_size INTEGER NOT NULL DEFAULT 0, -- 解压后字节数
    status TEXT NOT NULL DEFAULT 'new' CHECK(status IN ('new','triaged','resolved','ignored')),
    admin_note TEXT NOT NULL DEFAULT '',
    client_ip TEXT NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_client_reports_created ON client_reports(created_at DESC);
CREATE INDEX IF NOT EXISTS idx_client_reports_status ON client_reports(status, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_client_reports_device ON client_reports(device_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_client_reports_fp ON client_reports(fingerprint);

-- 服务端自身错误（按指纹聚合，避免刷屏）
CREATE TABLE IF NOT EXISTS server_errors (
    fingerprint TEXT PRIMARY KEY,        -- sha256(component|level|message 规范化(去数字/ID)|栈顶帧)
    level TEXT NOT NULL CHECK(level IN ('error','panic')),
    component TEXT NOT NULL,             -- http | agent_gateway | scheduler | oauth | store | hub | ...
    message TEXT NOT NULL,               -- 最近一次原文（已脱敏，≤ 2000 字符）
    stack TEXT NOT NULL DEFAULT '',      -- panic 栈（已脱敏，≤ 32 KB）
    context TEXT NOT NULL DEFAULT '',    -- 最近一次上下文 JSON：method、path(不含 query)、status、tenant/device/account id
    count INTEGER NOT NULL DEFAULT 1,
    first_seen INTEGER NOT NULL,
    last_seen INTEGER NOT NULL,
    resolved_at INTEGER NOT NULL DEFAULT 0 -- 标记已处理；之后再次出现则自动清零并视为「复发」
);
CREATE INDEX IF NOT EXISTS idx_server_errors_last ON server_errors(last_seen DESC);
```

保留策略（挂到已有的周期性清理里，没有就在 scheduler 中加一个每小时任务）：
- `client_reports`：保留 90 天；总数超过 5000 条时删除最旧的 `resolved`/`ignored`，再删最旧的。
- `server_errors`：`last_seen` 超过 30 天的删除；总行数上限 2000。

### 1.2 服务端错误采集（`internal/server/errlog.go` 新文件 + store 方法）

- `ErrorRecorder`：`Record(ctx, level, component, msg string, kv map[string]string)` 与 `RecordPanic(component, recovered any, stack []byte, kv)`。
  - 写库走**有界异步队列**（如 256 容量 channel + 单 goroutine，满了丢弃并计数），绝不阻塞请求；同一指纹 1 秒内重复只在内存里累加 count，批量 upsert。
  - 文本统一经过新的非截断脱敏函数（见 §3.1 `redact.Text`），再自行截断。
  - 关闭服务时 flush。
- 接入点：
  1. HTTP 中间件（管理 API 与 Agent 网关都包）：`recover()` → `RecordPanic` + 返回 500 `{"error":"服务器内部错误"}`；响应状态 ≥ 500 时 `Record(error,"http", ...)`。
  2. 把 `writeErr` 中 status ≥ 500 的分支接入（拿到原始 err 的地方优先记录原始 err，而不是给用户的提示文案）。
  3. scheduler 的刷新失败 / 健康检查异常、agent_gateway 中现有的 `log.Printf(... error ...)`、hub 推送失败：替换或并行调用 `Record`。只记录**异常**，不要把正常的业务拒绝（400/401/403/404/409）记成错误。
  4. 后台 goroutine（scheduler、hub、flows）入口加 `defer recorder.RecoverGo("scheduler")`，记录后**按原行为**处理（将异常写入数据库后重新抛出，由服务管理器负责重启）。
- 现有 `log.Printf` 输出保留（stderr），Recorder 是补充。

### 1.3 Agent 上报接口（`agent_gateway.go` 注册，处理放 `internal/server/reports.go`）

`POST /agent/v1/reports`

- 认证：优先 `requireDevice`（成功则 `verified=1`，填 tenant/device）。**未认证也允许**（登录页/绑定页出问题是最常见场景），但：`verified=0`，单 IP 每小时 5 条、全局未认证每小时 60 条、body ≤ 64 KiB。匿名报告最多并发处理 4 条，只保留最近 500 条。
- 已认证：单设备每小时 20 条、每天 100 条；body ≤ 2 MB（gzip 前 JSON）。超限返回 429 `{"error":"上报过于频繁，请稍后再试"}`。
- 请求体：

```json
{
  "clientReportId": "uuid",          // 客户端生成，幂等键：同设备同 id 重复提交返回同一条
  "kind": "manual|crash|error",
  "category": "connect|switch|login|update|crash|other",
  "title": "…", "description": "…", "contact": "…",
  "appVersion": "0.3.0", "os": "darwin", "arch": "arm64",
  "occurredAt": "RFC3339",
  "diagnostics": { ... export_diagnostics 结构 ... },
  "logs": "日志尾部文本（≤ 512 KB）",
  "crash": { "process": "desktop|agent", "exitCode": 2, "stack": "…" },
  "uiErrors": [ { "at": "...", "message": "...", "source": "settings.js:120", "stack": "..." } ]
}
```

- 服务端：所有字符串字段再过一次 `redact.Text`；字段长度截断；`kind/category` 白名单；`fingerprint` 服务端计算；`payload` = gzip(diagnostics/logs/crash/uiErrors)。
- 响应：`{"id":"R-7K3F9Q","duplicate":false}`。
- 写一条 `audit_logs`（actor = device:<id> 或 anonymous，action = `client_report.create`）。
- 需要同时出现在 `docs/api.md`。

### 1.4 管理 API（`requireAuth(true, ...)`，仅平台管理员）

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/api/error-logs/summary` | `{newReports, openServerErrors}`，供侧栏角标 |
| GET | `/api/client-reports?status=&kind=&tenant=&device=&q=&before=&limit=` | 列表（不含 payload），按 `created_at` 倒序，游标分页，limit ≤ 200 |
| GET | `/api/client-reports/{id}` | 详情，含解压后的 payload |
| GET | `/api/client-reports/{id}/download` | 下载完整 JSON（`Content-Disposition: attachment`） |
| PATCH | `/api/client-reports/{id}` | `{status?, adminNote?}` |
| DELETE | `/api/client-reports/{id}` | 删除 |
| GET | `/api/server-errors?state=open|resolved|all&component=&q=` | 列表 |
| GET | `/api/server-errors/{fingerprint}` | 详情（含 stack、context） |
| POST | `/api/server-errors/{fingerprint}/resolve` | 标记已处理 |
| DELETE | `/api/server-errors/{fingerprint}` | 删除 |

所有状态变更写 `audit_logs`。

### 1.5 管理后台 UI（`web/admin/app.js` + `web/styles.css`）

- 侧栏在「日志」上方新增 **「报错」**（图标：警示三角，沿用现有 icon 风格），右侧数字 = 新上报数 + 未处理服务端错误数（为 0 时与其他项一致显示 `0` 或不显示——跟随现有侧栏约定）。仅平台管理员可见。
- 页面两个分段子页（沿用「日志」页 `segmented` 组件）：**客户端上报 (n)** ｜ **服务端错误 (n)**，顶部搜索框 + 状态筛选（全部/新/处理中/已解决/已忽略）。
- 客户端上报表格列：编号、类型徽标（崩溃=红、错误=橙、反馈=蓝）、标题、租户 / 设备（未认证显示「未验证」灰色徽标）、版本 / 系统、状态、时间（相对时间，悬停显示绝对时间，复用 `web/format.js`）。同指纹的条数在标题后显示 `×n`。
- 点击行打开右侧详情抽屉（沿用现有抽屉/对话框样式）：
  - 头部：编号、类型、状态下拉、时间。
  - 用户描述、联系方式。
  - 环境：版本、系统/架构、设备、租户、连接状态、生命周期、授权模式。
  - 崩溃栈（等宽字体，可折叠，复制按钮）。
  - 客户端日志（等宽、可滚动、支持按级别过滤 error/warn/info，复制按钮）。
  - UI 错误列表、诊断 JSON（折叠显示）。
  - 管理员备注（保存）、「下载 JSON」、「删除」（二次确认，复用现有 confirm 对话框）。
- 服务端错误表格列：级别（panic/error）、组件、消息（单行省略）、次数、首次/最近出现、状态（未处理/已处理/复发）。详情抽屉显示完整消息、栈、最近上下文、「标记已处理」「删除」。
- 总览页「最近活动」旁可选加一张「待处理报错」小卡片（≤ 5 条），点击跳到报错页。若与现有布局冲突可省略。
- 文案全部中文，风格与现有后台一致；不要引入新的前端依赖。

---

## 2. 客户端 Agent Core（`internal/agent`）

### 2.1 持久化日志文件

- 新增 `internal/agent/logfile.go`：滚动文件写入器，`<state-dir>/logs/agent.log`，单文件 2 MB，保留 3 个（`agent.log.1` …），目录 `0700`、文件 `0600`。
- 每行格式：`2026-12-20T14:28:38.123Z LEVEL component message key=value…`；写入前过 `redact.Text`。
- `serve-local` / `run` 启动时把标准库 `log` 输出 tee 到该文件（stderr 保留）；`appendLogLocked` 也同步写一行 `INFO`/`ERROR`；连接断开、重连、HTTP 失败、IPC 错误返回、更新失败等关键路径补 `WARN/ERROR` 日志（不要记录正文/凭据，只记录操作名、状态码、脱敏后的错误）。
- 启动时写一行 `INFO startup version=… os=… pid=…`，正常退出写 `INFO shutdown`。

### 2.2 崩溃捕获

- `serve-local` 启动最早期：`debug.SetCrashOutput(f, debug.CrashOptions{})`，`f` 为 `<state-dir>/crashes/agent-<unix>-<pid>.log`（启动时先建，正常退出时若为空则删除）。所有 goroutine 的未恢复 panic / fatal error 都会写进去。
- 已有的 `recover` 位置（如 `core.go` subscriber panic）额外写日志文件 + 生成一个崩溃记录文件（`kind=recovered_panic`），但保持原有恢复行为。
- 下次启动扫描 `crashes/`：非空文件 → 生成「待上报崩溃」记录（`crashes/pending.json`，最多保留 5 条，超过删最旧），带进程、时间、栈文本（读取 ≤ 256 KB）。

### 2.3 IPC 方法（加入 `IsAllowedCoreMethod` 白名单）

| 方法 | 说明 |
|---|---|
| `get_pending_crashes` | 返回待上报崩溃列表（id、进程、时间、首行摘要） |
| `dismiss_crash` | `{id}` 或 `{all:true}`，删除本地崩溃记录 |
| `preview_report` | 参数同 `submit_report`，返回**将要上传的完整内容**（已脱敏），供 UI「查看将发送的内容」 |
| `submit_report` | `{kind, category, title?, description, contact?, includeLogs:bool, crashIds?:[], uiErrors?:[], shellLogs?:string}` → 组装、脱敏、发送；失败写入 outbox，返回 `{status:"sent"|"queued", id?, message}` |

- 组装内容：`export_diagnostics` 结构 + `agent.log` 尾部（最近 ≤ 384 KB，按行截断）+ 选中的崩溃栈 + UI 传入的 `uiErrors`/`shellLogs`（桌面壳日志尾部，≤ 128 KB）。
- 隐私：**本机个人账号**的邮箱/标签一律打码（`a***@gmail.com`）；云端授权账号标签保留；`homes` 路径中的用户名替换为 `~`；不包含 `auth.json`、`personal-stash.json`、证书/私钥任何内容。
- 设备身份有效时认证上报。未登录、证书过期或设备已吊销时以未验证身份发送，不附后台诊断和后台日志。单次请求超时 30 秒。
- 服务器拒绝认证时保留未发送的崩溃记录。已认证的预览和待发报告不会自动转成未验证报告。
- Outbox：`<state-dir>/reports/outbox/<clientReportId>.json`（`0600`，最多 20 个，超限删最旧），连接成功后、以及每 30 分钟后台重试；成功后删除并 `emit("report_sent", {id})`。
- 提交成功后 `appendLogLocked("report", "已提交问题反馈 R-xxxx")`。
- 新增偏好 `autoSendCrashReports bool`（默认 false），走现有 `update_preferences`。为 true 时检测到崩溃自动以 `kind=crash`、`includeLogs=true` 发送，不弹窗。

### 2.4 共享脱敏包

新建 `internal/redact`（服务端、Agent、桌面端共用）：
- `Text(s string) string`：复用 `oauth` 里的正则（proxy userinfo、Bearer、JWT、token 字段），**不截断**；额外覆盖：`refresh_token`/`access_token`/`id_token`/`password`/`code`/`client_secret` 的 JSON 与 query 形式、`-----BEGIN … PRIVATE KEY-----` 块、`sk-`/`rt_` 等长随机串前缀、`Authorization:` 头、URL query 中的 `token|code|state|key` 参数。
- `Email(s string) string`：打码。
- `oauth.SanitizeText` 改为调用 `redact.Text` 后截断，保证行为向后兼容（现有测试必须仍通过）。
- 表驱动测试覆盖上述每种形式。

---

## 3. 桌面客户端（`clients/desktop`）

### 3.1 壳日志与崩溃

- `<config-dir>/logs/desktop.log` 滚动（1 MB × 3），复用 §2.1 的写入器（如果跨 module 引用不便，就在 `internal/agent` 导出该类型，桌面端已依赖主 module）。Wails `Logger` 改为同时写该文件（级别 Info）。
- `main.go` 最早期 `debug.SetCrashOutput` 到 `crashes/desktop-<unix>-<pid>.log`，规则同 §2.2；主 goroutine 和桥接 `Call` 加 `recover`（记录后返回错误「操作异常，已记录」，不让整个应用崩）。
- `host_darwin.go` / `host_windows.go`：helper `serve-local` 子进程**非预期退出**（非我们主动停止、退出码 ≠ 0 或被信号杀死）时，写入崩溃记录（process=agent，exitCode，附 helper stderr 最后 64 KB——需要把子进程 stderr 接到环形缓冲区）。

### 3.2 JS 错误捕获

- `frontend/boot.js`：`window.onerror` 与 `unhandledrejection` → 本地环形缓冲（最近 30 条，消息/来源/栈，各自截断）并调用新的 shell 方法 `record_ui_error`（写 desktop.log）。提交报告时附带。

### 3.3 Bridge 方法（`shellMethods` + 只读模式放行列表）

- `record_ui_error`、`get_pending_crashes`（合并壳与 Agent 两侧的崩溃）、`dismiss_crash`、`preview_report`、`submit_report`（壳附加 `shellLogs` 与壳侧崩溃后转发给 Core）。
- `submit_report` / `preview_report` / `dismiss_crash` 需要 `trustedWindow`。
- **只读模式（ReadOnly）也必须允许上报**——出问题时最需要它。
- 后台不可用时，桌面端从本机配置读取自动发送偏好。未验证报告仅附桌面端日志、界面错误和选中的崩溃记录，包括本次会话子进程的异常退出。网络失败时暂存本机，后台恢复后重试。

### 3.4 界面

1. **设置 → 通用 → 维护**：在「导出诊断」上方新增一行「反馈问题」｜描述「把问题和诊断日志发送给管理员」｜按钮「反馈…」。
2. **反馈对话框**（设置窗口内的模态，复用 `ui.js` 现有对话框/表单组件，宽度跟随设置窗口）：
   - 问题类型（分段或下拉）：无法连接 / 切换账号 / 登录绑定 / 更新 / 其他。
   - 描述（多行，必填，占位「发生了什么？你当时在做什么？」，≤ 4000 字）。
   - 联系方式（可选）。
   - 复选「附带诊断信息和最近日志」（默认勾选），下方链接「查看将发送的内容」→ 展开只读等宽预览（调用 `preview_report`）。
   - 一行小字：「不会包含登录凭据或令牌，本机个人账号邮箱会被隐去。」
   - 按钮：取消 ｜ 发送（发送中显示加载，按钮保持焦点，参照现有 busy 处理）。
   - 结果：成功「已发送，编号 R-7K3F9Q」+ 复制按钮；离线「已保存，联网后自动发送」；失败显示错误并保留已填内容。
3. **崩溃提示**：启动后 `get_pending_crashes` 非空且 `autoSendCrashReports=false` 时：
   - Popover 顶部异常条（沿用现有 1 行异常条样式）：「Oliver ACCTS 上次意外退出」+ 按钮「发送报告」「忽略」。
   - 同时发一次系统通知（复用 `notify.go`），点击打开设置窗口的反馈对话框，类型预选「崩溃」，描述选填，自动勾选对应崩溃。
4. **错误处一键上报**：Popover / 设置中显示 `lastError` 或操作失败 toast 的地方，加一个次要文字按钮「上报问题」，打开反馈对话框并预填类型与标题（`kind=error`，`title=错误文案`）。
5. **设置 → 通用** 新增开关「自动发送崩溃报告」（默认关）。
6. `open_window` 的 `section` 白名单新增 `feedback`（直接打开反馈对话框），并支持传 `prefill`（kind/category/title/crashIds）。

---

## 4. 测试要求

- `internal/redact`：表驱动，每种凭据形式 + 不误伤普通文本 + 不截断。
- store：`client_reports` CRUD、幂等键、保留清理、`server_errors` upsert/count/复发逻辑。
- server：上报接口认证/匿名/限流/体积超限/字段白名单/再脱敏（构造含 JWT、RT 的 payload，断言库里没有原文）；管理 API 权限（租户角色 403）；panic 中间件返回 500 且被记录。
- agent：报告组装（个人账号邮箱打码、无 auth.json 内容）、outbox 写入与重试、日志文件滚动、崩溃文件扫描与清理、IPC 白名单。
- desktop：bridge 白名单 / trustedWindow / 只读放行、helper 非预期退出记录、`open_window` 新 section。
- 必须通过：`go test ./...`、`cd clients/desktop && go test ./...`、`go vet ./...`（两个 module）、以及 `.github/workflows/test.yml` 里的其他检查。

## 5. 交付

- 更新 `docs/api.md`（新接口）、`README.md`（简短一节「问题反馈与报错日志」）。
- 桌面客户端版本号升到 0.3.0（build 300），按上一次提交 `b1aa21a` 的方式改版本相关文件。
- 分多个逻辑提交（redact → store/server → admin UI → agent → desktop → docs），提交信息英文。
