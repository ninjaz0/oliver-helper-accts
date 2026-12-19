# Oliver ACCTS — ChatGPT / Codex 登录态分发系统架构设计 (v1.0)

## 1. 核心不变量与模式定义

**最高不变量（Single Refresh Owner）**：每个托管账号在任意时刻只能有一个「刷新权持有者」（`refresh_owner`）：
- `server`：账号处于 `idle` 或 `shared`（模式 A）时，仅服务端持有并使用真实 `refresh_token`，定时提前续签。
- `device:<device_id>`：账号处于 `leased`（模式 B）时，服务端先强制刷新一代新 token 后将完整 token 下发给唯一租约设备，随后服务端彻底停止刷新该账号；设备原生运行 Codex 自主轮换，Agent 监听落盘变化并附带单调递增的 `generation` 回传服务端备份。

**模式互斥**：单个账号同一时刻只能处于 `idle`、`shared`（模式 A）、`leased`（模式 B）、`needs_relogin`、`lease_lost` 之一。A 模式与 B 模式在同一账号上严格互斥。

```text
               导入 / 设备码 / 1455 PKCE 登录
                             │
                             ▼
     ┌───────────────────► IDLE (refresh_owner = server)
     │                      │   │
     │   关闭/全部到期       │   │ 发放 A 模式授权 (share)
     │◄─────────────────────┼───┤──────────────────────► SHARED (N 台设备, 仅下发 AT + 占位 RT)
     │                      │
     │   归还确认/收回成功   │ 发放 B 模式独占租约 (lease: 先强刷一代, 转交 RT)
     │◄─────────────────────┴──────────────────────────► LEASED (1 台设备, refresh_owner = device:<id>)
     │                                                      │
     │   上游 invalid_grant / reused / revoked              │ 设备失联超时 / 异常中断
     │                      ▼                               ▼
     ├────────────── NEEDS_RELOGIN                      LEASE_LOST
     │                      │                               │
     └──────────────────────┴─── 管理员重新登录 + 吊销旧 RT ──┘
```

## 2. 模式 A：共享下发 Access Token (`share`)

1. **服务端集中刷新**：调度器定期检查 `refresh_owner = 'server'` 且 `mode IN ('idle','shared')` 的账号；当 AT 剩余有效期低于 `max(1h, TTL/3)`（可通过配置调整）时，获取账号互斥锁，通过账号绑定的固定出口代理执行刷新，并以 SQLite 事务 CAS（校验 `generation` 与 `refresh_owner`）写回加密保险库，递增 `generation`。
2. **实时推送**：刷新成功后，推送网关通过 WebSocket 将新 `access_token`、`id_token`、`account_id` 推送至该账号所有在线的 A 模式授权设备；离线设备上线重连后立即补发最新一代。
3. **占位 RT 防误消耗**：下发给 A 模式设备的 `auth.json` 中 `refresh_token` 固定为占位值（`accts_managed_at_only_do_not_refresh`），绝不下发真实 RT。即使设备偶发断网导致 Codex 尝试刷新，也只会触发客户端报错而不会消耗服务端真实 RT。
4. **客户端兜底**：Agent 每 30 秒检查本地 AT 剩余有效期，若不足 30 分钟则主动向服务端发起 `pull_request`。
5. **撤销**：服务端停止推送并发送 `wipe` 指令，Agent 删除托管的 `auth.json` 并恢复用户原有备份。（已签发 AT 在自然过期前无法从上游单点作废；若需紧急止损，管理员可对该账号执行重新登录并吊销旧 RT。）

## 3. 模式 B：独占租约 (`lease`)

1. **发放前置**：账号必须处于 `idle` 且设备无其他冲突活跃授权。
2. **先刷后交**：服务端先执行一次强制刷新（拿到全新一代 RT/AT，确保旧端失效），再将 `refresh_owner` 设为 `device:<id>`、状态切换为 `leased`、递增 `generation`，通过 mTLS WebSocket 下发完整 token（含真实 RT）。此后服务端停止一切自动刷新。
3. **轮换监听与代际回传**：租约设备上 Codex CLI / IDE / 桌面端原生运行并自行刷新 `auth.json`。Agent 持续监听文件变化，一旦检测到 `refresh_token` 更新，立即递增 `generation` 并通过 `rt_upload` 回传服务端。服务端校验 `refresh_owner == device:<id>` 且 `generation > 当前值` 后加密入库备份（仅备份，不使用）。
4. **正常归还 / 到期收回**：
   - 租约到期、管理员点击收回或用户在设备端执行归还时，服务端将 grant 标记为 `returning` 并向设备推送 `lease_return`。
   - Agent 读取一次最新的 `auth.json`（捕获最后一刻的 RT 轮换），清空托管文件并恢复用户原始备份，向服务端发送 `return_ack`（附带最新 token 与 `generation`）。
   - 服务端在事务中核验并落盘最新 token，将 `refresh_owner` 收回为 `server`，账号恢复为 `idle`。
5. **异常与失联 (`lease_lost`)**：
   - 租约期间若设备超过阈值未心跳（默认 2 小时，可配置），或管理员判定需强制止损，账号标记为 `lease_lost`。
   - 管理员通过设备码 / 1455 回调 / 导入重新登录该账号，系统自动尝试调用 `/oauth/revoke` 吊销旧 RT，重置代际链并回到 `idle`。

## 4. 模块与目录结构

- `internal/vault`：AES-256-GCM 凭据保险库（AAD 绑定 `account_id`，独立主密钥文件 `0600`，敏感字段脱敏）。
- `internal/oauth`：Codex OAuth2 客户端（Device Code、PKCE S256 1455 回调、`auth.json`/sub2api 导入、Token 刷新与错误分类、`/oauth/revoke`、JWT claims 解码、`/backend-api/wham/usage` 额度探测、账号独立出口代理）。
- `internal/store`：SQLite WAL 持久化层（租户、账号池、账号、设备、一次性注册码、授权/租约、Token 生命周期事件、审计日志、会话）。
- `internal/scheduler`：后台定时刷新调度器（每账号锁 + CAS + 退避）、租约到期与失联监控、额度轮询器。
- `internal/hub`：设备 WebSocket 双向长连接管理器（推送、回执、RT 回传、主动拉取）。
- `internal/server`：Control Plane REST API（管理端 + 客户门户）、mTLS Agent Gateway、内嵌静态前端资源。
- `internal/agent`：跨平台常驻 Agent（Ed25519 mTLS 证书注册、WebSocket 断线重连、多 `CODEX_HOME` 原子写入、`config.toml` 强制 `cli_auth_credentials_store = "file"`、原生登录暂存与恢复、Mode B 文件监听、Desktop App/CLI 环境探测）。
- `cmd/accts-server` & `cmd/accts-agent`：服务端与客户端可执行入口。
- `web/`：零构建原生 ES Modules 管理控制台（`/`）与客户门户（`/portal/`）。

## 5. 安全设计

- **传输安全**：远程生产环境要求 TLS 1.3；Agent 通道独立端口，开启 `RequireAnyClientCert` 并在注册时将设备 Ed25519 证书 SHA-256 指纹固定到数据库；吊销设备立即断开 WebSocket 连接并拒绝后续握手。
- **存储安全**：数据目录强制 `0700`，密钥/证书/凭据文件强制 `0600`；数据库仅存 AES-256-GCM 密文；日志、API 快照、错误响应均严禁包含任何明文 token。
- **Web 安全**：HttpOnly + SameSite=Strict Cookie，严格 CSP（无内联脚本与外部 CDN），管理端与客户门户接口严格按角色与 `tenant_id` 隔离。
