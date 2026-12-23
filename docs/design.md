# Oliver ACCTS — ChatGPT / Codex 登录态分发系统架构设计 (v1.1 加固版)

## 1. 核心不变量与模式定义

**最高不变量（Single Refresh Owner）**：每个托管账号（按真实 RT HMAC 指纹与上游账号身份去重）在任意时刻只能有一个「刷新权持有者」（`refresh_owner`）：
- `server`：账号处于 `idle` 或 `shared` 时，仅服务端持有并使用真实 `refresh_token`，定时提前续签。共享和单设备租用都是这种情况。
- `none` 表示不再持有刷新权。失联账号需要管理员重新登录。已删除的历史行禁止重新启用。

**模式互斥**：账号的分发模式是共享（`dispatch_mode=share`）或单设备租用（`dispatch_mode=lease`），要先收回授权才能切换。单个账号同一时刻只能处于 `idle`、`shared`、`leased`（旧租约）、`needs_relogin`、`lease_lost` 之一；同一台设备同一时刻最多持有 1 个活跃/归还中授权（数据库层部分唯一索引保证）。

## 2. 共享和单设备租用：只下发 Access Token (`share`)

1. **服务端集中刷新**：调度器（刷新、过期、额度三个独立 goroutine）定期检查 `refresh_owner = 'server'` 且 `mode IN ('idle','shared')` 的账号；AT 剩余有效期低于 `max(1h, TTL/3)`（`at_expires_at = 0` 时按最小间隔限频）时，在账号锁内通过 `context.WithoutCancel` + 独立超时执行刷新，以 SQLite 事务 CAS（校验 `generation` 与 `refresh_owner`）写回加密保险库，递增 `generation`。
2. **实时推送与有效期校验**：推送前实时校验授权未过期（`ends_at = 0` 为永久）、租户处于 `active`，且受号池约束的授权仍被该租户未过期的号池覆盖（租户本身长期有效，有效期按「租户 × 号池」单独设置）；推送的 `refresh_token` 强制为占位值（`accts_managed_at_only_do_not_refresh`）。
3. **客户端兜底**：Agent 每 30 秒检查本地 AT 剩余有效期，若不足 30 分钟则向服务端发起 `pull_request`（服务端按账号退避策略合并刷新）。
4. **撤销与换号**：`RotateShareGrant` 在单事务内先校验 `kind == 'share'` 与同池/租户池目标账号，再原子切换并保留原 `ends_at`（按目标账号的号池到期时间截断，绝不延长；跟随号池到期的授权对齐目标账号的号池到期时间）。撤销活动授权时发送带 `grantId` 的 `wipe`，撤销待命授权只通知列表变化；Agent 仅在 marker 有效且 `grantId` 与内容归属匹配时清理并恢复个人备份。

5. **单设备租用**：授权是 `kind='share'`、`rental=1`，下发、续签、到期和收回与共享相同。一个账号只能有一个未结束的租用授权，由唯一索引 `idx_grants_rental` 和发放事务保证。停止托管、切换账号、退出登录时在同一事务里结束授权并空出账号，不转为待命。设备离线不影响授权，到期才结束。个人额度和一键换号只用于共享。

## 3. 0.7.0 升级和回退

0.7.0 支持空库和两种 0.6.0 主库。升级基准是加入直接购买的 `55f5a52`，原样保留 `topup_purchases` 的待下单、已下单和下单失败记录。较早的 `v0.6.0` 标签版没有这张表，升级时会创建空表。已有表缺列时拒绝启动，提示具体字段。

两个旧版本都没有设置 SQLite 的 `user_version`，首次打开时按表和列识别，忽略列顺序。旧结构、缺少安装标识、未知版本和不完整的新版库会拒绝启动。初始化或升级成功后写入 `user_version=700`。原安装标识继续关联独立的用量库。

升级时，停止旧服务，备份同一时点的完整数据目录和对应的主密钥。保留 SQLite 日志文件。先用副本验证。用户表移除废弃的密钥占位、整户到期日和整户选中账号，按号池的到期日和按设备的选择保留。升级与主密钥核验、外键检查在同一事务内，失败时回滚。

旧单设备租约中仍在使用或正在归还的记录统一关闭，保留原始关联和历史，按笔增加审计记录。对应的号池账号在管理后台账号列表显示「失联」，可用「重登」按钮处理。旧设备可能离线，关闭记录不能保证旧设备已清理本地登录。已关闭的历史记录、共享授权和独享账号资料保留。

如需回退，先停新版服务，保留当前数据副本，再用升级前整套备份和旧版服务端恢复。不要用 0.6.0 服务端直接打开升级后的数据库。如果它已经补回旧字段，0.7.0 会拒绝启动并提示恢复备份，不会自动修复。回退会丢失备份之后的变动，重新开放写入前须核对付款、订单和流水。可在包含 `55f5a52` 提交和 `v0.6.0` 标签的 macOS 或 Linux 检出目录运行 `go test -v -count=1 -run '^TestUpgradeV060$' ./internal/store` 验证升级、再次启动和备份恢复。确认两个版本的子测试均通过，缺少对应历史时该项会跳过。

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
