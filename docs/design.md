# Oliver ACCTS — ChatGPT / Codex 登录态分发系统架构设计 (v1.1 加固版)

## 1. 核心不变量与模式定义

**最高不变量（Single Refresh Owner）**：每个托管账号（按真实 RT HMAC 指纹与上游账号身份去重）在任意时刻只能有一个「刷新权持有者」（`refresh_owner`）：
- `server`：账号处于 `idle` 或 `shared` 时，仅服务端持有并使用真实 `refresh_token`，定时提前续签。共享和单设备租用都是这种情况。
- `device:<device_id>`：只见于 0.7 之前发出的旧租约，账号处于 `leased`。服务端先在账号锁内强制刷新出**确认已轮换的新一代 RT** 并先落盘入库（确保后续移交失败绝不丢 RT），再将完整 token 下发给唯一租约设备的**单个权威 `CODEX_HOME`**，随后服务端停止刷新该账号；设备原生运行 Codex 自主轮换，Agent 监听落盘变化并附带单调递增的 `generation` 实时回传服务端备份。
- `none` 表示不再持有刷新权。失联账号需要管理员重新登录。已删除的历史行禁止重新启用。

**模式互斥**：账号的分发模式是共享（`dispatch_mode=share`）或单设备租用（`dispatch_mode=lease`），要先收回授权才能切换。单个账号同一时刻只能处于 `idle`、`shared`、`leased`（旧租约）、`needs_relogin`、`lease_lost` 之一；同一台设备同一时刻最多持有 1 个活跃/归还中授权（数据库层部分唯一索引保证）。

## 2. 共享和单设备租用：只下发 Access Token (`share`)

1. **服务端集中刷新**：调度器（刷新、过期、额度三个独立 goroutine）定期检查 `refresh_owner = 'server'` 且 `mode IN ('idle','shared')` 的账号；AT 剩余有效期低于 `max(1h, TTL/3)`（`at_expires_at = 0` 时按最小间隔限频）时，在账号锁内通过 `context.WithoutCancel` + 独立超时执行刷新，以 SQLite 事务 CAS（校验 `generation` 与 `refresh_owner`）写回加密保险库，递增 `generation`。
2. **实时推送与有效期校验**：推送前实时校验授权未过期（`ends_at = 0` 为永久）、租户处于 `active`，且受号池约束的授权仍被该租户未过期的号池覆盖（租户本身长期有效，有效期按「租户 × 号池」单独设置）；推送的 `refresh_token` 强制为占位值（`accts_managed_at_only_do_not_refresh`）。
3. **客户端兜底**：Agent 每 30 秒检查本地 AT 剩余有效期，若不足 30 分钟则向服务端发起 `pull_request`（服务端按账号退避策略合并刷新）。
4. **撤销与换号**：`RotateShareGrant` 在单事务内先校验 `kind == 'share'` 与同池/租户池目标账号，再原子切换并保留原 `ends_at`（按目标账号的号池到期时间截断，绝不延长；跟随号池到期的授权对齐目标账号的号池到期时间）。撤销活动授权时发送带 `grantId` 的 `wipe`，撤销待命授权只通知列表变化；Agent 仅在 marker 有效且 `grantId` 与内容归属匹配时清理并恢复个人备份。

5. **单设备租用**：授权是 `kind='share'`、`rental=1`，下发、续签、到期和收回与共享相同。一个账号只能有一个未结束的租用授权，由唯一索引 `idx_grants_rental` 和发放事务保证。停止托管、切换账号、退出登录时在同一事务里结束授权并空出账号，不转为待命。设备离线不影响授权，到期才结束。个人额度和一键换号只用于共享。

## 3. 旧租约 (`lease`) 与可靠归还协议

0.7 起不再发放这种租约。已经发出的继续按本节归还或到期，客户端 0.2.0 到 0.6.0 都会用到。

1. **先刷后落库再移交**：
   - 账号锁内先在事务中校验租户/池/设备/配额，调用上游刷新并强制要求 `RotatedRT == true`（上游未返回新 RT 拒绝移交）。
   - 刷新成功后**立即以 `CommitServerRefresh` CAS 持久化新 RT**，再用第二个事务以新 `generation` CAS 将 `refresh_owner` 转移为 `device:<id>` 并创建租约。即使第二步因设备被并发占用或吊销失败，新 RT 仍安全留在服务端保险库中。
2. **重连防回滚协议**：
   - 服务端仅在首次送达（`last_ack_generation == 0`）时发送 `token_push`。
   - 后续重连发送非破坏性 `grant_state`（含服务端 `generation`）。Agent 收到 `token_push` 时若 `msg.Generation <= localState.Generation` 或本地 RT 哈希已变化则拒绝覆盖，转而主动触发 `rt_upload`。
   - 服务端在事务落盘 `rt_upload`（严格校验 `grantId`、`accountId`、`deviceId`、JWT `chatgpt_account_id`/`chatgpt_user_id` 与代际单调性）后返回 `upload_ack`，Agent 收到确认后才清除本地加密持久化的待上传状态。
   - Agent 顶层常驻 watcher 跨断线持续运行，且 Mode B 仅写入单个权威 `CODEX_HOME`。
3. **两阶段可靠归还协议**：
   - **阶段 1（上传最终凭据）**：设备冻结托管态，核对本地 `auth.json` 仍属于目标托管账号，将最新 RT 上传至服务端（WS `return_upload` 或 HTTP `POST /agent/v1/lease/return/upload`）。服务端核验身份与代际后加密持久化最终凭据并把 grant 保持在 `returning`（**此时不恢复 `refresh_owner = 'server'`**），返回 `return_uploaded` / HTTP `200`。
   - **阶段 2（清理并移交刷新权）**：设备仅在收到阶段 1 确认后执行幂等 `WipeAndRestoreForGrant`；**确认本地清理成功后**发送 `return_ack`（`wiped: true`）或 HTTP `POST /agent/v1/lease/return/confirm`。服务端核验 `wiped == true` 且已有有效最新凭据后，才将 `refresh_owner` 收回 `server` 并恢复 `idle`。
   - 设备离线超时后，只有从未推送且未确认的租约（`last_push_at == 0` 且 `last_ack_generation == 0`）可按未送达收回。已尝试推送但确认丢失的租约也要按可能送达处理，进入 `lease_lost` 隔离。判定见[到期扫描](../internal/store/expiry.go)。

### 关闭后的清理

删除与补办归还采用不同的完成条件。删除在数据库事务提交时生效，原授权立即退出开放集合。若租约曾尝试下发，设备上线后仍能用原授权报告本机清理。服务端单独记录补办时间，保留关闭原因和时间，不恢复刷新权。强制收回、失联以及管理员重新登录也允许这种清理。

历史行以 `deleted_at` 标记，保留旧用量与审计所需的关联。后台撤销和原设备的回执独立跟踪。见[删除验证和恢复注意事项](account-deletion/verification.md)。

## 4. 客户端 Agent 个人凭据保护与崩溃安全

下一版独立后台、关机收尾、失联判定与重新授权的顺序见[后台运行与恢复设计](agent-lifecycle.md)。该方案需要服务端和客户端共同升级。

- **崩溃安全暂存**：`auth.json.bak` 一经创建永不覆写；读取原个人文件遇非 `ErrNotExist` 错误立即中止接管；先写 `Phase: "preparing"` marker 再改 `config.toml` 与写 `auth.json`，写完后再置 `Phase: "managed"` 并记录 `AuthSHA256`、`ChatGPTAccountID`。
- **幂等安全清理**：无有效 `oliver-accts` marker 严禁删除任何文件；`grantId` 不匹配直接跳过；若磁盘文件已被用户手动换为个人账号，严禁删除。恢复个人备份后再删 `.bak` 与 marker；原本无 `config.toml` 时若未被用户改写则清除残留。
- **自定义 WebSocket 关闭码**：
  - `4001` (`CloseCodeDeviceRevoked`)：仅数据库确认 `ErrNotFound` 永久吊销时关闭；Agent 经 `GET /agent/v1/state` 返回 401 二次确认后才清理托管文件。
  - `4002` (`CloseCodeCertExpired`)：证书到期，不触发 wipe，提示或执行证书续期（`POST /agent/v1/cert/renew`）。
  - `4003` (`CloseCodeReplaced`)：被同设备新连接取代。
  - `4004` (`CloseCodeServerClosing`)：服务端优雅关停。

## 5. 安全与多租户隔离

- **Vault 启动自检**：数据库 `meta` 表存储 `vault_key_check`；已有 `accts.db` 时严禁静默生成新 `master.key`，启动校验主密钥不匹配立即失败退出。
- **永久吊销证书**：`revoked_certs` 表永久记录已吊销设备证书指纹，禁止复用同一密钥对重新登记。
- **租户生命周期与脱敏**：`LookupSession` 校验会话有效期、租户 `status == 'active'` 和平台账号管理权限，号池到期不影响租户登录，引入 `key_version` 消除改密与登录的并发窗口（租户仅支持账号密码登录）；租户快照严格白名单过滤，隐藏跨租户池 ID、外部设备 ID 与代理认证信息；错误文本与日志统一经 `oauth.SanitizeError` 脱敏并按 UTF-8 rune 截断。
- **传输强制安全**：主站可直接启用 TLS 1.3 或在受控反向代理后监听回环 HTTP。桌面端使用主站 HTTPS/WSS，命令行证书登记使用专用 mTLS 网关。详见[自部署](../README.md#自部署)。
