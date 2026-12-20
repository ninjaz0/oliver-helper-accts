# Oliver ACCTS macOS 客户端设计方案 (`OliverACCTS.app`)

> 协议基线：Oliver ACCTS v1.1（[架构设计](design.md) · [接口契约](api.md) · [桌面端调研](desktop-research.md)）
> 设计原则：**最小必要界面 + 最简清晰文案 + 完整 v1.1 功能与安全能力**。
> 下一版的关机恢复和后台生命周期见[后台运行与恢复设计](agent-lifecycle.md)。当前发布版仍由 Swift 外壳管理子进程。

---

## 1. 架构方案（SwiftUI 原生壳 + 内置 Go Core）

- **外壳**：macOS 14+ 原生 SwiftUI / AppKit（`MenuBarExtra` + 单设置窗口 + 单页绑定表单），约 15 MB 内存，**绝不接触任何明文 Token 或私钥**。
- **核心**：内置 `Contents/Helpers/accts-agent serve-local`，100% 复用 [internal/agent](file:///Users/oliverwu/.t3/projects/oliver-helper-accts/internal/agent/daemon.go) 现有状态机（单 actor 串行、崩溃安全备份、`config.toml` 编辑、Mode B 跨断线监听、双 JWT 切号保护、两阶段归还、证书续期）。
- **本地通信**：使用 `~/Library/Application Support/oliver-accts/agent.sock`（目录 `0700`、Socket `0600`）+ `LOCAL_PEERCRED` 校验 `peerUID == geteuid()`，NDJSON 双向通信；**不监听 `127.0.0.1` HTTP**，避免浏览器 CSRF。
- **与 CLI 互通**：共用 `os.UserConfigDir()` 状态目录（`device.pem`、`agent-state.json`、`pending-upload.json`、`stash/`），CLI 已绑定设备可直接无缝接管。
- **下一版后台**由用户主动开启。获准后由 LaunchAgent 运行同一个 `serve-local`，界面只连接已有服务。未启用时可手动选择仅本次运行。所有写入操作共用锁和恢复检查。

### Go Core 新增本地 IPC 接口（`internal/agent/ipc.go`）

| 命令（UI → Core） | 作用 |
|---|---|
| `get_snapshot` | 获取脱敏快照（连接态、授权、云端多账号列表、本机多槽位账号、备份、目录、双 CLI 版本、证书到期日、最近事件） |
| `switch_account` | 统一切换云端授权（`source="cloud"`）或本机个人账号槽位（`source="personal"`）；切离独占租约前自动完成两阶段归还 |
| `remove_personal_slot` | 移除非当前生效的本机暂存账号槽位 |
| `enroll` | 校验 HTTPS、生成 `0600` 证书并提交注册码（注册码用后即清，不落盘不进日志） |
| `pull_now` | 刷新远端状态并在共享模式下主动拉取最新 AT |
| `voluntary_return` | 发起两阶段归还并推送进度（`上传` → `清理` → `完成`），失败支持断点重试 |
| `renew_cert` | 调用 `/agent/v1/cert/renew` 轮换设备证书并重连（支持 `.pending` 恢复） |
| `restore_personal` | 暂停云端共享推送并校验托管标记后无损恢复原登录（无标记时无副作用） |
| `update_codex_homes` | 更新 `CODEX_HOME` 列表（第 1 项为独占模式唯一写入目录） |
| `reset_identity` | 解绑或确认吊销后归档旧证书，回到绑定表单 |
| `export_diagnostics` | 导出经 `oauth.SanitizeText` 脱敏的诊断日志 |

实时推送事件：`connection_changed`、`grant_changed`、`return_progress`、`personal_switch`、`cert_expiring`、`desktop_running_hint`。

---

## 2. 界面结构（最小必要）

客户端仅包含 **3 个界面**：菜单栏 Popover、轻量设置窗口（3 个顶部标签）、首次绑定单页弹窗。

### 2.1 状态栏图标

仅用 4 种清晰状态点，不堆砌复杂图标：
- **灰**：未绑定 / 离线
- **蓝**：在线 · 共享（或空闲）
- **绿**：在线 · 独占
- **黄 / 红**：已暂停（切号 / 归还中断 / 证书过期 / 已吊销）

### 2.2 菜单栏 Popover（宽 300pt）

高频查看与多账号切换全部在此一步完成：
1. **顶行**：状态点 + 设备名 + 状态词（`在线` / `离线` / `归还中` / `已暂停` / `证书过期` / `已吊销` / `未绑定`）。
2. **统一账号切换列表（云端多账号 + 本机多槽位个人账号）**：
   - 每行仅 1 行核心信息：勾选标记（当前生效项）+ 邮箱/标签 + 类型标签（`共享` / `独占` / `本机`）+ 剩余时长（云端项）。
   - 云端多个共享账号支持点击秒切（服务端 `standby` 待命模式，单激活不冲突）；切离独占租约前弹 1 行确认并自动完成两阶段归还。
   - 本机个人账号全自动识别：启动时、`codex login` / `codex logout` 后（约 2 秒内）以及云端推送覆盖 `auth.json` 之前，自动将未托管的本机登录保存到本地 `0600` `personal-stash.json`，无需手动操作；只读取 `CODEX_HOME/auth.json` 与旧版 `auth.json.bak`，从不读取钥匙串，从不收录托管凭据。
   - 本机个人账号按 `<user_id>|account:<chatgpt_account_id>` 分槽位存放（同一邮箱的 Plus 与 Team 工作区互不覆盖，切出前自动保存最新轮换 RT，绝不上传服务端）。
   - 异常条（仅异常时出现 1 行）：切号保护 / 证书过期 / 归还三段进度 / 吊销恢复 / ChatGPT 桌面端重启提示。
3. **操作区（固定 2 个按钮）**：
   - 共享模式：`刷新` ｜ `退出托管`
   - 独占模式：`同步` ｜ `归还`（归还进行中直接显示 `上传 → 清理 → 完成` 三段状态，失败变为 `重试归还`）
   - 证书过期：`续期证书` ｜ `恢复原登录`
   - 已吊销 / 未绑定：`绑定设备`
4. **底栏**保留「设置…」「门户 ↗」「退出…」。开启后台后，退出菜单区分「仅退出界面」和「停止托管并退出」。停止失败或归还中断时分别提示本机和云端进度。

### 2.3 轻量设置窗口（520×380pt，顶部 3 标签，无侧栏）

1. **`当前`**：
   - 当前授权：账号、模式、到期时间、归还状态（如有）。
   - 原登录备份：`已备份` / `无` + `恢复原登录` 按钮。
   - 最近记录：最新 5 条精简事件 + `导出日志` 按钮。
2. **`环境`**：
   - `CODEX_HOME` 目录列表（添加 / 移除 / 设为优先；独占模式仅用第一项）。
   - 已检测客户端：终端 `Codex CLI` 版本 + 新版 `ChatGPT` 桌面端版本与内置 CLI 版本。
   - 仅当桌面端运行且刚发生切换/恢复时显示 1 行提示：`ChatGPT 正在运行，如未生效请新建会话或重启。`
3. **`设置`**：
   - 服务端地址、证书到期日 + `续期证书`、`重新绑定`。
   - 分别设置「登录时显示菜单栏图标」「登录 Mac 后在后台保持托管」「到期提醒」。后台一项同时展示系统批准状态与连接结果。

### 2.4 登录弹窗（单页极简表单）

- 内置服务端地址 `https://accts.nevas.dev`（无需填写服务器地址，无需手动选择 `.crt` 证书，无 HTTP 调试开关）。
- 字段仅保留：`账号`、`密码` + `登录` 按钮。
- 登录成功后服务端签发可按设备远程吊销的设备凭证（`0600` 存盘，走标准 HTTPS/WSS 443 端口）；后台仍向下兼容原有 CLI 的 mTLS 端口。

---

## 3. 最简文案规范表

原则：**不暴露内部协议词（如 WS 4002 / JWT / marker / Gen），只说当前状态与下一步动作。**

| 场景 | 状态词 | 提示文案（≤ 1 行） | 主操作 |
|---|---|---|---|
| 空闲在线 | `在线` | `暂无授权，当前使用本机登录。` | `刷新` |
| A 模式共享 | `在线` | `共享 · 剩 4h` | `刷新` / `退出托管` |
| B 模式独占 | `在线` | `独占 · 剩 21h`（离线有轮换：`待同步`） | `同步` / `归还` |
| 归还中 / 中断 | `归还中` | `上传 → 清理 → 完成`（中断：`归还中断，点击重试。`） | `重试归还` |
| 用户切回个人号 | `已暂停` | `检测到账号已切换，已暂停同步，保留当前登录。` | `结束托管` |
| 证书过期（`4002`） | `证书过期` | `证书已过期，本地登录未受影响。` | `续期证书` |
| 设备确认吊销（`4001`） | `已吊销` | `设备已吊销，已恢复原登录。` | `重新绑定` |
| 无备份恢复 | — | `无托管记录，未改动现有登录。` | — |

---

## 4. 打包、签名与实现阶段

- **目录**：`internal/agent/ipc.go` + `cmd/accts-agent/main.go`（新增 `serve-local`）+ `clients/macos/`（SwiftPM 原生工程，已在 P7 由 `clients/desktop/` Wails 版取代并删除）。
- **分发**：因需访问 `~/.codex/`，不启用 App Sandbox；使用 `lipo` 合成 `arm64 + x86_64` Universal Binary，采用 Developer ID + Hardened Runtime + Notarization 打包 DMG（本地开发支持 ad-hoc 签名）。
- **四阶段落地**：
  1. **Phase 1**：`internal/agent/ipc.go`（`0600` UDS + UID 校验 + NDJSON）与双 CLI / 桌面端运行态探测 + `-race` 测试。
  2. **Phase 2**：`clients/macos/` SwiftPM 骨架、Helper 监督、300pt 状态栏 Popover 与单页绑定表单。
  3. **Phase 3**：3 标签设置窗、两阶段归还进度、证书续期、切号暂停提示、`SMAppService` 与系统通知。
  4. **Phase 4**：Universal Binary 构建脚本、图标与实机验收。
