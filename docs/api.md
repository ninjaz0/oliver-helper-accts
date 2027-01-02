# Oliver ACCTS — 前后端 API 与前端开发契约 (v1.0)

本文档是服务端（Go）与前端（`web/`）的唯一接口契约。前端构建必须严格对齐本文档中的所有路径、字段名、枚举值和错误语义。

## 0. 全局约束

- **形态**：纯静态 HTML + CSS + 原生 ES Modules（`type="module"`），位于 `web/` 目录，由 Go `//go:embed web` 嵌入单二进制。
- **零构建 / 零外部依赖**：不使用 React/Vue/Vite/npm，不引用任何外部 CDN、字体或脚本；所有图标使用内联 SVG 或本地 SVG sprite。
- **安全头兼容**：服务端启用严格 CSP：`default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; frame-ancestors 'none'; base-uri 'none'; form-action 'self'`。
  - **严禁**任何 HTML 内联 `<script>` 或 `onclick=` 等内联事件处理器。
  - 所有 API 请求使用原生 `fetch`，同源相对路径，自动携带 HttpOnly Cookie。
  - 严禁在 `localStorage` / `sessionStorage` 中存储管理密钥或登录密码。
- **JSON 约定**：
  - 所有 `POST` / `PUT` / `PATCH` / `DELETE`（带 body 时）使用 `Content-Type: application/json`。
  - 成功返回 HTTP `200`（或 `201`）+ JSON 对象；失败返回 `4xx/5xx` + `{"error":"中文错误提示"}`。
  - 收到 `401` 时自动切回对应登录界面并提示会话已过期。
  - 时间默认使用 RFC3339 UTC 字符串。用量、额度、预演和反馈的数字时间见各接口。部分错误额外返回 `code`，应按该字段处理冲突。批量操作还需检查逐项结果。
- **双端入口**：
  - **用户门户**：`/`（`web/index.html` + `portal.js` / `portal.css`，租户客户自助查看配额、管理本租户设备、查看当前授权/租约、发起归还、下载客户端）。
  - **管理控制台**：`/admin/`（`web/admin/index.html` + `admin/app.js`；`/admin` 302 跳转到 `/admin/`）。支持通行密钥和账号密码加第二步验证，首次设置与恢复见[管理员登录](admin-login.md)。
  - 共享静态资源位于根路径：`/styles.css`、`/motion.js`、`/api.js`、`/format.js`、`/favicon.svg`。
- **管理员双身份**：
  - 管理员权限沿用 `isAdmin`。完成登录验证后获得 `role: "platform"` 会话，并记录其本人 `tenantId`。
  - `POST /api/auth/login` 与 `GET /api/auth/me` 返回 `{ok, role, tenantId, tenantName, selfTenantId, actor}`。平台会话下 `tenantId` 仅标识管理员本人账号（管理密钥登录时为 `""`），不限制数据范围。`GET /api/state` 的 `tenantId` / `tenantName` 同理。平台会话的 `tenants` 包含全部用户，只为管理后台新建的账号带 `staff: true`，不计入 `summary.totalTenants`，客户列表也不显示。
  - 撤销 `isAdmin`、重置登录方式、重置密码或暂停账号会结束全部网页会话。本人改密保留当前会话。
  - 租户可设置 `insider`（「内测用户」），创建和 `PATCH /api/tenants/{id}` 都接受，省略表示不改。改动需要最近验证过身份，并写入审计 `tenant.insider`。只有管理员的列表里能看到这一项。
  - `POST /agent/v1/login`（桌面客户端设备登录）始终按普通租户授权，`isAdmin` 永不赋予设备任何管理权限。
- **公开健康检查** `GET /healthz` 返回 `{ok, usageEnabled, usageHealthy, usageError}`。只有主库探测失败才返回 503 和 `ok:false`。用量库不可用、探测忙或超时（250 ms）时，主库正常仍返回 200，`usageHealthy:false`。采集已启用或有用量库时，失败原因显示「用量库不可用」。采集关闭且未连接用量库时原因留空。
- **客户端发布（公开只读）**
  - `GET /api/releases/latest` 校验当前清单及全部引用文件的大小与 SHA-256 后返回 JSON。字段含 `version, build, publishedAt, notes`，可选 `minVersion, dmg, windows.{amd64,arm64}, macos.{files,deltas}`。安装包含 `filename, url, sha256, size`。网页按文件名固定同源下载地址。
  - 清单使用 `no-cache`。安装包按清单中的固定文件名下载，0.7.0 移除三个 `latest` 安装包别名。
  - `GET /downloads/{filename}` 支持 DMG、ZIP、EXE、MSI，另有 `GET /downloads/files/{sha256}.gz` 和 `GET /downloads/deltas/{id}.oad`。文件支持 Range 和基于 SHA-256 的 ETag。带摘要且经核验的固定地址可缓存一年（`immutable`）。旧文件保留时仍能按原地址下载。下载没有其他接口的 60 秒限制：平均每秒不低于 8 KB 就能下完，单次停顿最多 10 分钟，更慢的连接到时断开。
  - 登录、注册、建立连接和开始上报出口 IP 需要有效的 `X-ACCTS-Build`，缺失或无效时返回 426，提示手动下载新版。版本查询、安装包下载和退出清理不受此限制。
  - `GET /api/releases/policy` 返回未登录电脑要用的构建号，`GET /agent/v1/update-policy` 用设备身份返回同样的内容，内测用户先收到，`GET /api/releases/signed/{build}` 原样返回签过名的发布信息。推送、内测和最低版本见 [auto-update](auto-update/README.md#4-服务器)。
  - 未发布、缺少所选架构或请求不存在的历史文件返回 404。清单无效、超限或被校验的清单文件缺失、损坏返回 503 和 `Retry-After: 60`。错误响应为 `no-store`。
- **视觉与设计要求**：
  - 使用简体中文，品牌标识由深色底上的白环、蓝点（见 `assets/icon.svg` / `web/favicon.svg`）和 `Oliver ACCTS` 字标组成。
  - 专业、精致、克制的控制台美学（亮色主调，清晰的层次与留白，表格/状态徽章/进度条/模态框/抽屉体验优雅，适配桌面与移动端）。
  - **状态徽章语义清晰**：
    - 账号模式：`idle`（空闲 · 灰）、`shared`（共享中 · 蓝，单设备租用的账号显示为租用中 · 绿）、`leased`（旧租约，租用中 · 绿）、`needs_relogin`（需重登 · 琥珀/橙）、`lease_lost`（租约失联 · 红）。
    - 刷新权持有者：`server`（服务端托管）。`device:<id>` 只见于旧租约。
    - 设备的 `online` 表示托管已连接或近 45 秒有客户端联系，`hosting` 表示托管连接已激活。`lastSeenAt` 取最近一次有效联系时间。已吊销设备始终显示「已吊销」。
  - 严禁伪造演示数据；所有视图真实绑定后端接口。

---

## 1. 认证接口（管理端与客户门户共用）

### `POST /api/auth/login`
- 应急登录请求：`{"key": "平台管理密钥"}`（仅校验 `admin.key`）
- 租户请求：`{"username": "登录账号", "password": "登录密码"}`（租户不再支持密钥登录）
- 响应 `200`：
  ```json
  {
    "ok": true,
    "role": "platform",
    "tenantId": "",
    "tenantName": "",
    "selfTenantId": "",
    "actor": "platform_key"
  }
  ```
  - 平台密钥登录时 `role` 为 `platform`，`tenantId` 为空。管理员账号登录时角色相同，`tenantId` 为本人 ID。
  - 租户管理员/客户：`role: "tenant"`, `tenantId: "t_..."`, `tenantName: "研发团队"`
  - 用户（租户）账号长期有效、没有到期日：即使没有任何号池或号池已全部过期，仍可登录门户与桌面客户端、保持设备绑定并查看历史；仅当管理员将 `status` 设为 `suspended` 时返回 `403`「该账号已被暂停，请联系管理员」。

### 管理员登录和通行密钥

`GET /api/auth/console` 返回 `bootstrap`（尚无能用的管理员）和 `origin`（未配置时可能为空）。不接收账号。账号密码正确后，需要第二步的管理员收到 401 `totp_required`，附 `totp` 布尔值及可选的 `passkey` 质询。可按原接口加 `code` 提交 6 位验证码，或提交通行密钥响应。未设置登录方式的管理员只得到 `restricted=totp` 的设置会话，需修改临时密码时先返回 `restricted=password`。

| 接口 | 用法 |
| --- | --- |
| `POST /api/auth/passkey/options` | 无账号登录，返回 `attempt, challenge, rpId, ids`，其中 `ids` 为空数组 |
| `POST /api/auth/passkey/login` | 直接登录或完成密码后的通行密钥验证。成功返回与登录相同的会话信息 |
| `GET /api/admin/methods` | 本人的 `username, totp, keys[]`，每项含 `id, label, added, used` |
| `POST /api/admin/passkeys/{purpose}/options`、`/finish` | `create` 登记，`verify` 重新验证。登记选项另含 `user`，已有编号用于排除重复登记。验证时编号限定为本人凭据 |
| `POST /api/admin/passkeys/edit` | `{id,label}` 改名，`{id,remove:true}` 删除。至少保留一种第二步验证方式 |
| `GET /api/admin/administrators` | `items[]` 包含 `id, name, username, status, accounts, devices, totp, passkeys, lastLogin`，其中 `accounts` 为有效账号去重数，`devices` 为未移除的电脑数。临时密码尚未修改时有 `pending: true`，撤权后会停用时有 `retires: true`，另有 `former[]` 供选择已撤权的专用身份 |
| `POST /api/admin/administrators` | 提交 `name, username`，只在这次响应中返回 `id, password, validHours` |
| `POST /api/admin/administrators/{id}/{action}` | `grant` 授权已有用户，`suspend` 停用，`restore` 恢复，`reset` 清除两种登录方式，`revoke` 撤权，`resume` 仅供应急会话继续未完成的首次设置，重发临时密码。密码重置沿用 `POST /api/tenants/{id}/reset-password` |

通行密钥响应提交 `attempt, type, id, clientData, authenticatorData`。登记补充 `publicKey`（SPKI）及可选的 `label`。验证补充 `signature` 和认证器返回的 `userHandle`，无账号登录必须带后者。二进制字段用不带填充的 base64url。质询 5 分钟内只能提交一次，验证失败返回 403 `passkey_invalid`，限流返回 429。管理员变更和登录方式管理需要最近 10 分钟的验证，首次设置使用受限会话。旧版 `reset-totp` 同样清除两种登录方式。只有管理密钥会话可以重置最后一人的登录方式。删除通行密钥会结束本人的其他网页会话。

### `POST /api/auth/logout`
- 请求：`{}`
- 响应 `200`：`{"ok": true}`

### `GET /api/auth/me`
- 响应 `200` 与登录成功一致。`selfTenantId` 与 `tenantId` 相同，`actor` 分别为 `platform_key`、`admin:<tenantId>` 或 `tenant:<tenantId>`。
- 未登录返回 `401`。

---

## 2. 管理控制台全量快照（核心轮询接口）

### `GET /api/state`
登录态有效时返回当前权限范围内的全量视图快照。平台管理员看到全局数据；租户管理员仅看到本租户的租户信息、关联账号池/可见账号摘要、设备与授权。`auditLogs` 和 `tokenEvents` 仅平台可见，租户得到空数组。

响应 `200` 示例（节选）
```json
{
  "role": "platform",
  "tenantId": "",
  "tenantName": "",
  "selfTenantId": "",
  "actor": "platform_key",
  "serverTime": "2026-12-19T15:10:00Z",
  "summary": {
    "totalAccounts": 8,
    "idleAccounts": 3,
    "sharedAccounts": 2,
    "leasedAccounts": 2,
    "alertAccounts": 1,
    "onlineDevices": 5,
    "activeGrants": 6,
    "totalTenants": 3
  },
  "tenants": [
    {
      "id": "ten_xxx",
      "name": "Acme 研发组",
      "userKind": "pool",
      "exclusiveAutoSwitch": false,
      "status": "active",
      "planName": "Team Pro",
      "maxDevices": 10,
      "maxSharedGrants": 10,
      "maxLeases": 2,
      "poolIds": ["pool_xxx"],
      "pools": [
        { "poolId": "pool_xxx", "poolName": "Plus 共享池", "expiresAt": "2027-01-20T15:59:59Z", "expired": false },
        { "poolId": "pool_old", "poolName": "Pro 体验池", "expiresAt": "2026-12-01T15:59:59Z", "expired": true }
      ],
      "activeDevices": 3,
      "activeShared": 2,
      "activeLeases": 1,
      "createdAt": "2026-12-19T10:00:00Z"
    }
  ],
  "pools": [
    {
      "id": "pool_xxx",
      "name": "Plus 共享池",
      "description": "面向日常共享模式",
      "accountIds": ["acc_xxx"],
      "version": 1,
      "createdAt": "2026-12-19T10:00:00Z"
    }
  ],
  "accounts": [
    {
      "id": "acc_xxx",
      "label": "主号-01",
      "email": "ops01@example.com",
      "chatgptAccountId": "00000000-0000-0000-0000-000000000001",
      "planType": "plus",
      "mode": "shared",
      "refreshOwner": "server",
      "generation": 4,
      "proxyUrl": "http://10.0.0.2:7890",
      "hasRefreshToken": true,
      "activeGrants": 2,
      "activeUsers": 2,
      "atExpiresAt": "2026-12-20T01:00:00Z",
      "availableUntil": "",
      "lastRefreshAt": "2026-12-19T14:50:00Z",
      "lastError": "",
      "quota": {
        "allowed": true,
        "limitReached": false,
        "primaryUsedPercent": 24.5,
        "primaryWindowSeconds": 18000,
        "primaryResetAt": "2026-12-19T19:00:00Z",
        "secondaryUsedPercent": 12.0,
        "secondaryWindowSeconds": 604800,
        "secondaryResetAt": "2026-12-25T00:00:00Z",
        "hasCredits": false,
        "unlimited": false,
        "balance": ""
      },
      "quotaUpdatedAt": "2026-12-19T15:00:00Z",
      "poolIds": ["pool_xxx"],
      "createdAt": "2026-12-19T09:00:00Z"
    }
  ],
  "devices": [
    {
      "id": "dev_xxx",
      "tenantId": "ten_xxx",
      "tenantName": "Acme 研发组",
      "name": "Oliver-MacBook-Pro",
      "os": "darwin",
      "arch": "arm64",
      "hostname": "oliver-mbp.local",
      "status": "active",
      "online": true,
      "hosting": true,
      "lastSeenAt": "2026-12-19T15:09:50Z",
      "appInfo": {
        "codexCliVersion": "0.166.0",
        "desktopAppName": "ChatGPT",
        "desktopAppVersion": "26.1212.42035",
        "desktopBundleId": "com.openai.codex",
        "codexHomes": ["/Users/oliver/.codex"]
      },
      "createdAt": "2026-12-19T11:00:00Z"
    }
  ],
  "grants": [
    {
      "id": "grt_xxx",
      "tenantId": "ten_xxx",
      "tenantName": "Acme 研发组",
      "accountId": "acc_xxx",
      "accountLabel": "主号-01",
      "accountEmail": "ops01@example.com",
      "deviceId": "dev_xxx",
      "deviceName": "Oliver-MacBook-Pro",
      "deviceOnline": true,
      "kind": "share",
      "status": "active",
      "startsAt": "2026-12-19T12:00:00Z",
      "endsAt": "2026-12-20T12:00:00Z",
      "lastAckGeneration": 4,
      "lastPushAt": "2026-12-19T14:50:02Z",
      "viaPool": true,
      "followPoolExpiry": false
    }
  ],
  "tokenEvents": [
    {
      "id": "tev_xxx",
      "accountId": "acc_xxx",
      "accountLabel": "主号-01",
      "generation": 4,
      "source": "server",
      "kind": "refresh",
      "detail": "定时续签成功并推送 2 台在线设备",
      "at": "2026-12-19T14:50:00Z"
    }
  ],
  "auditLogs": [
    {
      "id": "aud_xxx",
      "tenantId": "ten_xxx",
      "actor": "platform",
      "action": "发放共享授权",
      "targetType": "grant",
      "targetId": "grt_xxx",
      "detail": "主号-01 -> Oliver-MacBook-Pro (24小时)",
      "at": "2026-12-19T12:00:00Z"
    }
  ]
}
```
> `accounts[].proxyRev` 仅平台管理员可见，代理有任何改动时都会变化，包括 `proxyUrl` 中隐去的登录信息。它不能还原代理内容。
>
> 注意：`quota` 字段如果从未探测过，为 `null`；前端展示为“未探测”。`accounts` 在租户视角下不会暴露 `proxyUrl` 和非本租户账号池的账号。
>
> 号池有效期字段：
> - `tenants[].pools` 列出该租户绑定的全部号池（含已过期，`expired: true`），`expiresAt` 为该「租户 × 号池」的到期时间，`""` 表示永久。到期后绑定不会被删除，管理员修改日期即可续期。
> - `tenants[].poolIds` 仅包含当前**未过期**的号池 ID。
> - 租户视角下 `accounts` 按访问模式展示，自选号池只含有效池内账号，固定单号和托管模式只展示当前目标，`poolIds` 只含有效号池，`atExpiresAt` 恒为 `""`（不向客户暴露内部 AT 轮换时间）；`availableUntil` 为覆盖该账号的有效号池中最晚的到期时间（任一覆盖号池为永久则为 `""`）。平台视角保留 `atExpiresAt`，`availableUntil` 为 `""`。顶层 `pools` 在平台视角列出全部号池，自选号池用户只看到有效号池，固定单号和托管用户得到空数组。
> - `grants[].endsAt` 为 `""` 表示授权没有固定到期日。`viaPool` 表示授权受号池约束，`followPoolExpiry` 表示授权跟随号池到期。手动收回、租户暂停、号池失效或额度核验失败仍可结束授权。设备展示授权期限时使用列表中的值，流式确认和下发时的 `endsAt` 可能因额度核验而提前。

---

### 首页共用提示条与 OpenAI 故障

`GET /api/state` 和 `GET /agent/v1/state` 按当前身份返回相同的可选字段。使用服务器已有结果，不等待外部请求。公告只在首次下发时批量补记送达，后续状态刷新不重复写入。送达记录写入失败不影响提示条显示，后续刷新会再次尝试。网页按登录者本人取，管理员代看不代收。无提醒时省略字段，旧客户端忽略新增字段。桌面 0.7.5 起显示，体检单独交付。

| 字段 | 约定 |
| --- | --- |
| `banners[]` | 每条含字符串 `id`、整数 `revision`、`kind`、`level`、纯文本 `text` 和窄屏 `compactText`、`action`、布尔 `dismissible`、RFC3339 `expiresAt`。身份、种类、编号和版本共同确定一次操作。 |
| `hasAnnouncements` | 当前用户有有效公告或可查历史时为 true。省略时隐藏历史入口。 |
| `moreAnnouncements` | 除当前公告以外仍有效的未读公告数，省略时为 0。 |
| `announcementsVersion` | 当前用户可查公告的内容版本字符串。变化时网页和桌面重新获取已打开的详情或历史。已读操作不改内容版本。 |
| `openaiStatus` | 和故障条同一条记录，含 `id, scope, components, source, level, text, compactText, updatedAt, expiresAt`。范围 `chatgpt_login` 或 `codex`。官方来源 `official` 的组件为 `["chatgpt_login"]` 或 `web / desktop / api / cli / vscode` 中的一项或多项。标题明确提到 Codex 且未限定端时，多端异常合并为一条「Codex」，按组件名升序列出匹配项。仅全部不可用才标为 `outage`。手动来源 `manual` 的组件为空数组，不提供官方确认。 |

- 最多两条，不轮播。第一条是故障（若有），第二条是公告（若有）。本机错误单独保留。用服务器时间判过期，离线、换用户、状态读取失败时先清空提示条。网页仅因刷新失败不关闭已打开的公告弹窗。切回标签页保留有效提醒并立即复核，过期即清空。缺失或过期不代表官方正常。
- 故障 `incident` 只有 `degraded`（部分受影响）和 `outage`（不可用）。管理员手动提醒优先，自动故障按不可用优先、更新时间倒序、编号升序取一条。`revision` 为事件更新时间的 Unix 毫秒，复查延长有效期不改版本。`dismissible=false`，不能由用户关闭。动作 `openai_status` 只打开固定的 [官方状态页](https://status.openai.com/)。不接收网址，不转发英文正文。
- 公告 `announcement` 取未读里 `important` 优先、再按发布时间从新到旧的一条。点 `detail` 打开详情，`dismissible=true` 才显示关闭键。看详情和主动关闭都按公告编号与版本确认已读，跨端去重，不影响故障。条内只传标题，不含正文和链接。网页把其余未读数传给条目的 `more`，`createBanners(root, onAnnouncement)` 回调传 `detail`、`dismiss` 或 `more` 和条目。
- 体检只对匹配的功能、组件显示对应结论。仅当官方明确不可用且账号各项检查正常，体检才可排除账号问题。普通提示条不作这个判断。

### 公告详情、历史和已读

网页使用本人会话。设备使用原设备身份和版本头。服务端从身份确定用户，每次都核对用户是否启用、当前收件范围、开始和撤回时间，忽略客户端指定的用户身份。网页和设备沿用状态刷新，不增加轮询。

桌面本机快照的可选 `bulletins` 包含上表字段、`serverTime` 和本机毫秒时间 `sentAt`、`until`。重新显示快照不会延长时限。没有有效快照时暂时隐藏提示条，保留已打开的详情。有效快照确认没有公告时关闭详情。桌面只保留一条故障和一条公告，故障文字最多 160 字。历史最多 100 条，标题和正文分别最多 40、300 字，超过 2048 字节的链接丢弃。窗口仅在用户操作时调用 `announcements`（可传 `id`）或 `announcement_read`（传 `id`、`revision`），两者都带 `deviceId` 和公告内容版本 `version` 供本机核对。没有常驻后台的 Mac 通过一次性的 `inspect-announcements` 处理同一请求。设备端只向配置中的服务器发送下表指定的参数。

| 网页 | 设备 | 用法 |
| --- | --- | --- |
| `GET /api/announcements` | `GET /agent/v1/announcements` | 返回 `{items,serverTime}`。加 `?id=…` 只查一条，不存在或不可见返回 404。 |
| `POST /api/announcements/read` | `POST /agent/v1/announcements/read` | 正文 `{id,revision}`。打开详情或主动关闭时提交。成功和重复提交均返回 `{"ok":true}`。不可见返回 404，版本过旧返回 409，重新获取状态。 |

每条含 `id, revision, title, body, link, level, startsAt, expiresAt, read`。时间用 RFC3339，正文和链接可为空字符串。标题和正文按纯文本显示，保留正文换行。链接只允许完整 HTTPS 网址，禁止带登录信息。展示实际网址，由用户主动打开。客户拿不到名单、筛选条件或已读人数。

有效期含开始、不含截止。当前有效的公告可查，按有效、未读、重要、发布时间较新优先排序。自然到期仅保留发布后 30 天内且在有效期内送达过的公告。撤回、用户停用或不再符合范围时，历史一并隐藏。仅打开列表或收到状态不算已读。按用户和公告去重，修改文案保留已读。

### `GET /api/admin/announcements` 和 `POST /api/admin/announcements`

仅平台管理员。GET 可带非负 `offset`，返回 `{items, more, serverTime}`，按进行中、定时、已撤下分组，每页最多 50 条。每条含上述内容字段，去掉 `read`，增加 `audience, reads` 以及可选 `recipients, withdrawnAt`。自然到期用 `expiresAt` 判断。只返回去重后的已读总人数。

POST 成功返回 `{"ok":true}`，写入和操作记录在同一事务内提交。操作记录包含标题，修改时可查看前后的标题、正文和链接。链接中的敏感参数按现有规则遮盖。发布和修改要求最近 10 分钟内验证过身份，否则返回 403 和 `verify_required`。撤回无需再次验证。参数错误返回 400，版本冲突、已过期或已撤回返回 409。

| action | 参数与效果 |
| --- | --- |
| `create` | 提交下述内容字段和一次生成的 `requestId`（16–100 字节）。同一请求重试只创建一条，复用编号更改内容返回 409。初始 `revision=1`。 |
| `edit` | 带 `id, revision` 和完整内容。定时发布前可改全部内容。发布后仅允许修改标题、正文和链接，其余字段保持原值。 |
| `withdraw` | 带 `id, revision`。取消定时或立即撤回，在线端下次状态刷新移除。 |

- `title` 单行 1–40 字，`body` 选填，最多 300 字，制表符替换为单个空格，`link` 选填，最多 2048 字节。`level` 为 `normal` 或 `important`。
- `audience` 为 `all`、`insiders`、`plus`、`pro`、`paid`（Plus 或 Pro）或 `selected`。仅最后一种带 `recipients`，为 1–100 个启用的用户编号。内测按当前内测标记，套餐按购买或续费订单判断，包括未到期的 `active` 和售后暂停的 `aftersale`。等待换号期间仍属于原套餐，原到期日不影响接收和查阅历史。已退款或已结束的订单不计入。公告没有总开关。
- `startsAt` 省略表示立即发布，`expiresAt` 必填且须晚于发布。后台输入按北京时间换算，传 RFC3339，服务器按秒判定。默认普通、所有人、立即发布，约 24 小时后撤下。

### `GET /api/admin/openai-status` 和 `POST /api/admin/openai-status`

仅平台管理员。返回 `revision, audience, checkedAt, nextAt` 与可选的 `official, hidden, manual, problem`。未检查时为零时间。`official` 是当前优先展示的自动故障，全部已隐藏时返回优先级最高的隐藏项和 `hidden=true`，可恢复。手动提醒含 `id, scope, level, text, updatedAt, expiresAt`，文字不含固定的「管理员提醒」前缀。读取失败只在管理端显示原因。管理页刷新只读本地结果。

每次 POST 带上一次读到的整数 `revision` 和下列 `action`。成功返回最新视图，版本递增并记录操作。无权限返回 403，参数不合法返回 400，设置版本或目标已变化返回 409，需重新读取。

| action | 参数和效果 |
| --- | --- |
| `audience` | `audience` 为 `off`（默认）、`insiders`（已有内测标记）或 `all`。关闭停止轮询、清除缓存并结束手动提醒。 |
| `publish` | 发布和修改都检查近期身份验证，需验证时返回 403 和 `verify_required`。传 `scope, level, text, minutes`，一行纯文本，最多 40 字。新建时长 15、30、60（界面默认）、120 或 240 分钟。修改时带当前手动提醒 `id`，默认 `minutes=0` 或省略，保留原结束时间。选择新时长则从此次保存开始计算。 |
| `end` | 传当前手动提醒 `id`。无需重新验证身份。结束或到期后恢复自动判断。 |
| `hide / restore` | 传当前自动事件 `id`。只隐藏或恢复这次事件。事件更新或暂时消失不解除隐藏，其他事件仍可显示。官方明确解决后自动取消隐藏，设置版本也会递增。 |

全站开启后每轮结束至少等 60 秒，只在关注的组件异常时追加事件查询。两次合计限 5 秒。失败立即停用自动提示并记录，连续同一问题只报一次。失败间隔按 1、2、4、8、15 分钟退避，429 按更长的 Retry-After 等待，上限 24 小时。关闭后再开启立即重新读取。自动结果最长有效 3 分钟。同一组件优先采用唯一一条明确点名且未过期的事件，笼统事件仍可覆盖其他组件。仍有冲突或已满 2 小时未更新时跳过该组件。未解决却带有解决时间的事件单独跳过。手动提醒独立到期。详见[故障判断规则](openai-status.md)。

### 独享当前账号与自动换号

`GET /api/state` 和 `GET /agent/v1/state` 可在 `exclusiveAccounts[]` 中返回 `quotaForecast`。它只用于显示最早可能用完的额度，包含 `seconds`（18000 或 604800）、`emptyAt`（预计用完时间）和 `validUntil`（最迟显示到何时）。时间均为 RFC3339，按服务器时钟判断，按查看者时区显示。仅在本次快照和对应读数有效时使用，过期或字段缺失就撤下，不能据此判断是否够用、自动切换或主动查额。见[额度预测](quota-forecast.md)。

本机桌面端的 `update_preferences` 可单独写入 `quotaRemindersOff`，缺省为 `false`。关闭 `notifyExpiry` 会同时静音，不改变这个选择。本机快照的 `quotaSessionAt` 是本轮连续在线同步独享卡片的起点（服务器 Unix 毫秒），缺失或变化时不补发提醒。两个字段只在本机使用。

`GET /api/state` 的 `tenants[]` 在管理员和本人门户视图中均包含 `userKind`（`exclusive` 或 `pool`）、`exclusiveAutoSwitch`（布尔，默认关闭，用户有第二个有效账号时自动开启，改过的保持不变）。每台电脑使用的卡在 `devices[].exclusiveCurrentId`。这张卡须属于该用户、未到期且状态为 `assigned`。首次未指定时按 `endsAt`、`id` 升序选第一张有效卡。关闭自动换号时，已选卡失效会停止下发，`devices[].exclusiveCurrentId` 省略（`GET /agent/v1/state` 则返回空字符串），用户可手动选择其他有效卡。自动换号开启且某台电脑的卡确认耗尽、暂无可信目标时返回 `devices[].exclusiveAllExhausted: true`，其他情况省略。候选卡都已用完或查询失败时才算没有，正在查的不算。`devices[].exclusiveNeedsLogin` 列出这台电脑还没有登录、因此暂时不能选用的卡，`devices[].signsIn` 表示它的客户端支持登录。切换规则见[管理员说明](exclusive/admin.md#当前账号与自动换号)。

两个接口都使用浏览器会话和 `application/json`。门户会话按登录身份限定归属，可省略 `tenantId`，指定他人返回 403。平台管理员须额外提交 `"tenantId":"ten_xxx"`，遗漏返回 400。非独享用户返回 409。

| 方法和路径 | 门户请求示例 | 成功响应（200） |
| --- | --- | --- |
| `POST /api/exclusive/current` | `{"id":"exc_xxx","deviceId":"dev_xxx"}` | `{"ok":true,"currentId":"exc_xxx","deviceId":"dev_xxx"}` |
| `PUT /api/exclusive/auto-switch` | `{"enabled":true}` | `{"ok":true,"enabled":true}` |

缺少 `deviceId` 返回 400。卡或设备不存在、不属于指定用户或设备已失效返回 404。已到期、需重新授权、授权正在核验或续签时返回 409，原当前卡保持不变。`enabled` 必须是布尔值，开启时立即评估。这台电脑还没有登录这张卡时返回 409 `login_required`，客户端太旧时返回 `client_update`。更新后重新读取快照获取有效当前账号。审计动作分别为 `exclusive.current_set`、`exclusive.auto_switch_set` 和实际切换时的 `exclusive.auto_switch`。新建独享设备授权时记录 `exclusive.deliver`，只记录设备和卡 ID 等元数据。

#### 独享设备接口

设备使用现有 Bearer 凭据。只允许操作设备所属用户。下列写接口对无效或已撤销的设备、已停用的用户返回 403，`error` 说明原因。号池设备不返回下列扩展字段，调用写接口返回 409。请求必须为 `application/json`，上限 32 KiB，拒绝未知字段（含 `tenantId`）及尾随 JSON。缺少字段或格式不符返回 400，其他用户的卡返回 404，失效卡返回 409。

| 方法和路径 | 请求与成功响应 |
| --- | --- |
| `GET /agent/v1/state` | 独享用户增加 `userKind: "exclusive"`、`exclusiveAutoSwitch`、`exclusiveCurrentId`、`exclusiveAllExhausted` 和 `exclusiveAccounts`。用户被停用时 `exclusiveAccounts` 为 `[]`。卡片含 `id`、`email`、可选的 `hideInfo`、`planType`、`endsAt`、`status` 及可选的 `quota`、`quotaUpdatedAt`、`quotaError`、`quotaForecast`、`isCurrent`。有活动授权时 `grant` 使用该卡的显示名称和套餐。所有设备另收到毫秒精度的 `serverTime`，客户端据此计算到期和重置时间。独享用户不返回号池额度规则，`budgets` 为空。支持在本机登录的客户端每次读取都要带请求头 `X-ACCTS-Features: client-login`，相关字段见[下一节](#在电脑上登录独享账号)。 |
| `POST /agent/v1/exclusive/current` | 提交 `{"id":"exc_xxx"}`，只更改本设备使用的卡，成功返回 `{"ok":true}`。 |
| `POST /agent/v1/exclusive/secret` | 提交 `{"id":"exc_xxx","field":"password"}` 或 `"field":"code"`，返回 `{"value":"…"}`。两步码另含 `expiresInMs`，即本周期剩余毫秒数。卡不存在或属于其他用户返回 404，状态不是 `assigned` 返回 409。隐藏卡普通读取返回 403。手动读取密码记为 `exclusive.password_view`，支持隐藏的新客户端在登录中自动填写记为 `exclusive.password_fill`。每台设备每分钟最多读取 10 次密码、60 次两步码，超出返回 429。 |
| `POST /agent/v1/exclusive/refresh` | 提交 `{"id":"exc_xxx"}`，立即核验这张卡的额度。15 秒内重复提交不会再次查询。 |
| `PUT /agent/v1/exclusive/auto-switch` | 提交 `{"enabled":true}` 或 `{"enabled":false}`，成功返回 `{"ok":true}`。 |

门户、管理员与设备复用同一选择逻辑。多设备可同时使用当前卡。服务端统一续签，按共享协议发送 AT 和占位 RT。通过 `grants_updated` 通知在线设备重读列表，替换使用已有的授权切换与重新核验流程。每台设备只有一个独享授权，截止时间等于卡的截止时间。撤销时沿用共享清理流程。凭据只通过受校验的下发通道传输。在这台电脑上登录的卡例外：下发消息不带令牌，客户端使用自己保存的 AT，由它续签。

#### 隐藏独享账号资料

管理员录入 `POST /api/admin/exclusive` 和修改 `PATCH /api/admin/exclusive/{id}/profile` 接受布尔字段 `hideInfo`。省略时录入默认显示，修改保持原值。管理员快照保留邮箱，隐藏时另给 `displayName`，有密码查看记录时给 `passwordViewed: true`。用户快照不含后两项。隐藏时门户、设备和授权展示字段 `email`、`label`、订单的 `cardEmail` 及用户用量账号名均为固定名。范围与回退风险见[独享账号资料显示范围](exclusive/visibility.md)。

客户端用 `hideInfo` 决定是否显示账号资料及手动填写入口。`canClose` 表示服务器支持在窗口关闭时结束本次资料访问。旧客户端看到 `update_required` 时需先更新，已有登录仍按原规则续签。

#### 在电脑上登录独享账号

[设计和安全说明](exclusive-login/README.md)。`GET /agent/v1/state` 另有：

- `exclusiveClientLogin`　这个用户是否在自己的电脑上登录。
- `exclusiveQuotaWanted`　要马上查一次并上报的卡：管理员正在等待，或自动换号需要它的读数。
- `exclusiveAccounts[].login`　`device`（这台电脑有自己的登录）、`server`（由服务器下发）、`required`（要先登录）、`broken`（登录失效，要重新登录）。`loginVersion` 是服务器保存的版本。
- `exclusiveAccounts[].status`　还可能是 `fault`（账号异常）或 `update_required`（要先更新客户端）。

下列接口都是 `POST`，沿用上面的设备身份和请求限制，正文都含 `id`（卡）。

| 路径 | 请求与成功响应 |
| --- | --- |
| `/agent/v1/exclusive/login/start` | 开始一次登录，每台设备 10 分钟最多 6 次，因为 IP 被拒绝的不计，连同这些最多 60 次。返回 `flow`、`email`、`plan`、`mail`（固定为 `true`，邮箱验证码由服务器给出）、`mailbox`（服务器能自动取码）和可选的 `rules`（页面规则）。 |
| `/agent/v1/exclusive/secret` | `"field":"mail"` 加 `flow` 取这次登录的邮箱验证码，来自取信链接、取码网站或管理员填写。还没有时 `value` 为空，同一个验证码只返回一次。`waitMs` 是还可以等多久。可选字段：`waits`（按服务器给的时间等，10 分钟；不带时按旧客户端自己的 2 分钟算）、`resent`（已让 OpenAI 重新发送几次）、`passwordRefused`、`visit`（`able` 能自己去取件网站取，`failed` 没取到）。返回 `visit:true` 时，用 `"field":"visit"` 取得查邮件用的资料，条件见[设计说明](exclusive-login/README.md#68-客户点验证的取件网站)。`flow` 20 分钟有效。 |
| `/agent/v1/exclusive/login/close` | 支持 `canClose` 的服务器接收 `id` 和 `flow`，停止为已关闭的登录窗口提供资料，返回 `{"ok":true}`。 |
| `/agent/v1/exclusive/login/result` | 成功时提交 `version`、`accessToken`、`refreshToken`、`idToken`、`login/start` 给的 `flow` 和可选的 `passwordRefused`，返回 `{"ok":true}`。账号本身登录不了时提交 `fault`（`password`、`code`、`blocked`、`missing`、`mail`、`plan`）和 `login/start` 给的 `flow`，返回 `{"ok":false,"fault":"…","outcome":"…","newId":"…"}`。`outcome` 为 `replaced`（已换成 `newId`）、`waiting`（排队补发）或 `manual`（转人工）。`mail` 不处置账号，返回 409 `mail_late` 和可以直接显示的文字。同时带 `passwordRefused` 时按 `password` 处理。套餐不符时，成功的登录也按 `plan` 处理。登录成功的结果 30 天内都收，电脑可能一直没有网络；期间同一台电脑重新登录、管理员修改资料或撤销登录，就不再收。拒绝登录结果时一定带 `code`，不带的是网关或代理的回答。 |
| `/agent/v1/exclusive/login/tokens` | 上传续签后的登录，`version` 加 1。重复上传同一份不会出错。 |
| `/agent/v1/exclusive/login/fetch` | 提交 `have`（现有版本），服务器有更新的就返回 `version` 和三个令牌，只给原来那台电脑。 |
| `/agent/v1/exclusive/login/lost` | 提交 `version`，报告 OpenAI 不再接受这份登录。 |
| `/agent/v1/exclusive/quota` | 提交 `plan`、`quota`，读取失败时提交 `problem`。`readAt` 是开始读取的时间（服务器时钟，Unix 毫秒），比已知读数更早的会被忽略。套餐不符时服务器会自己核对一次。 |

409 的 `code`：`wrong_account`（登录的不是这张卡）、`login_reused`（这份登录已在别处使用）、`login_ended`、`login_outdated`（服务器有更新的，先取回）、`card_fault`、`client_login_off`（不需要在电脑上登录）、`flow_missing`、`no_inbox`。上报登录结果时还可能是 `client_update` 或 `signin_refused`（其他原因，状态码可能是 400、403、404 或 409）。

流式消息里，`token_push` 带 `login: "device"` 时没有令牌，`generation` 是登录的版本。有效授权的确认带 `graceSeconds`，是断网后还能继续使用的秒数，没有或为 0 时是 120 秒。

`verify_result` 的 `decision` 是 `none` 时可能带 `moved: true`：授权没有被收回，只是统一分配的用户换了账号。客户端先收回登录，再用 `interactive` 取新账号。没有这个字段时照旧结束托管，等用户手动开始。

流上的 `error` 表示服务器拒绝了请求，客户端会结束托管。服务器自己出错时不发 `error`，只断开连接，由客户端重试。

## 3. 账号接入与管理接口（仅平台管理员 `role == "platform"`）

独享账号使用单独的 [录入、授权、查额和分配接口](exclusive/admin.md#接口约定)。`GET /api/state` 可额外返回 `exclusiveAccounts` 和 `tenants[].hasExclusiveHistory`。快照的 `serverTime` 保留到毫秒，客户端应按 RFC3339 解析可选的小数秒。独享设备的 `exclusiveLastSwitchReason` 和 `exclusiveLastSwitchAt` 给出最近一次换卡的原因和时间，从未更换时省略。这些账号不计入旧 `accounts`、号池或旧授权。管理员快照含 `accountLoginFlows: true`，供控制台确认新接口可用。新旧授权入口均绑定发起管理员的当前浏览器会话。

独享录入 `POST /api/admin/exclusive` 的 `validDays` 是分配后的有效天数，1 到 28 的整数，省略或 `null` 时为 28，超出范围返回 400。分配前可用 `PATCH /api/admin/exclusive/{id}/profile` 的 `validDays` 修改，分配后返回 409 `days_fixed`。到期时间从分配时算起。天数少于 28 的账号只能手动分配，商店接口的 `stock` 不计入，自动交付、补发和续费换新也不使用。

取码渠道 `mailSource` 可以是一个取码网站的编号，可选的在管理员 `GET /api/state` 的 `mailWebsites` 里。`POST /api/admin/exclusive/{id}/mail-check` 查一个账号在它的网站上有没有取件记录，见[取码网站](exclusive/admin.md#取码网站)。`GET /api/admin/mail-codes` 的条目带 `auto: true` 时，服务器还在自动取码，这时也可以填写。`siteName` 是网站的名字。用户的网页收不到渠道、名字和网址，设备只在客户要点验证时收到那个网址，收不到名字。`PUT /api/admin/client-login` 忽略旧页面还会提交的 `mailSite`。

独享账号的备注是可选字段 `note`：录入时提交，用上面的 `PATCH` 修改，空字符串表示删除，超过 64 个字返回 400。只出现在管理员的 `GET /api/state` 里（`exclusiveAccounts[].note`），用户的 `/api/state` 和 `/agent/v1` 的所有接口都不返回。

独享分配提交 `POST /api/admin/exclusive/{id}/assign`，正文为 `{tenantId}`，可加 `validDays`（管理员确认时看到的天数），和现在不同时返回 409 `days_changed`。409 的 `tenant_ineligible` 表示用户不符合条件，`client_login_only` 表示这张卡还没有登录过，只能给在自己电脑上登录的用户，`already_assigned` 需核对归属，`not_assignable` 表示卡片未授权、需重新授权或正在续签。

以下三种方式新增账号时，`label` 去除首尾空白后最多 64 个字符。旧备注超长但未修改时，仍可编辑其他字段。

### 账号授权进度

控制台的五个入口默认选中授权链接，点击主按钮才发起。设备码和独享链接最长等待 15 分钟，号池链接 30 分钟。独享以卡片截止时间和授权截止时间中更早者为准。仅设备码由服务器轮询上游。

| 接口 | 行为 |
|---|---|
| `POST /api/admin/exclusive/{id}/authorize` | 原设备码入口，沿用空体、`null`、`{}` 或传启动参数。 |
| `POST /api/admin/exclusive/{id}/pkce/start` | HTTPS，提交 `{}` 或启动参数。只认路径中的独享记录，响应字段与号池链接启动相同。 |
| `POST /api/admin/exclusive/{id}/pkce/complete` | HTTPS，字段同号池完成接口。202 表示已受理。请按原编号查进度，收到 `completed` 后再看原卡的额度核验结果。 |
| `POST /api/accounts/login/flows/lookup` | 传 `{"requestId":"…"}`，用于启动响应丢失后定位进度。 |
| `GET /api/accounts/login/flows/{flowId}` | 返回 `flowId`、`method`（`pkce` 或 `device`）、`status`、`canCancel`、`expiresAt` 及可选 `accountId`、`reason`、`error`。不返回授权材料。 |
| `POST /api/accounts/login/flows/{flowId}/cancel` | 提交 `{}`。200 和 `status=cancelled` 才确认已取消。处理中或终态不可取消时返回 409 和当前阶段。 |

- 启动参数均可省略。`requestId` 在当前会话中标识一次明确发起，限定 1–96 位英文字母、数字、下划线或短横线。相同编号和参数只返回已有进度，改变参数返回 409。`replaceFlowId` 必须指向当前会话、同目标、同配置下的等待项。新挑战准备成功后才替换旧项。
- 每张独享卡或每个号池重登账号只接受一个活动授权。冲突返回 409 和 `flow_busy`，仅原会话可收到 `flow` 进度。不同号池新增任务互不占用。未登录返回 401，非管理员返回 403，跨会话读写流程或找不到流程均返回 404。
- `starting`、`pending` 允许取消。`completing` 表示已经受理，禁止再次兑换。`completed` 表示已保存。`cancelled`、`expired`、`failed` 表示已结束，`reason=check_result` 时需核对账号列表。终态自结束起保留 10 分钟。登记和互斥均在单进程内，服务重启后先核对列表。
- 回填仅接受 16 KiB 内的一个 JSON 对象。回调必须为 HTTP 本机 `localhost:1455` 或 `127.0.0.1:1455` 的 `/auth/callback`，含唯一非空 `code` 和 `state`。格式错误或本次 `state` 不匹配返回 400，不消耗原流程。提交结果未知时只查进度，不自动重交。
- 保存事务复核原会话、权限和目标版本。登出或失权先提交时不再写入本次授权。已保存的账号不受登出影响。请勿记录链接、回调、设备码或凭据。

### 到期账号转入号池

`POST /api/admin/exclusive/{id}/pool/start`，HTTPS，仅平台管理员。提交 `method`（`pkce` 或 `device`）、`poolId`、`dispatchMode`（`share` 或 `lease`），可带 `requestId` 和 `replaceFlowId`。响应和对应的启动接口相同。先完整演练一遍写入再给授权材料，号池已删除、没到期、在售后中或登录异常时返回 409。

之后和其他独享授权一样：链接用 `/api/admin/exclusive/{id}/pkce/complete` 回填，进度、取消和重试用同一组接口，每张卡同时只有一个授权。`completed` 时 `accountId` 是新的号池账号。`failed` 且 `reason` 为 `not_moved` 表示没有转入，`error` 是原因，独享记录不变，这次得到的登录会撤销。

转入在一个事务里移除独享卡并新建号池账号。`/api/account-deletions` 的记录带 `movedTo`（`accountId`、`poolId`、`poolName`）和可选的 `serviceStartedAt`，`reason` 为「转入号池」。`revokeStatus` 和需处理数把这张卡到期时开始撤销的登录也算进去。

### 3.1 设备码登录

- **`POST /api/accounts/login/device/start`**
  - 请求：`{"label": "主号-02", "proxyUrl": "", "dispatchMode": "share", "reauthAccountId": ""}`（`reauthAccountId` 非空时用于对 `needs_relogin` / `lease_lost` 账号重新登录）
  - 响应 `200`：
    ```json
    {
      "flowId": "flow_xxx",
      "userCode": "ABCD-EFGH",
      "verificationUrl": "https://auth.openai.com/codex/device",
      "intervalSec": 5,
      "expiresAt": "2026-12-19T15:25:00Z"
    }
    ```

### 3.2 授权链接（默认，PKCE S256）

- **`POST /api/accounts/login/pkce/start`**
  - 请求：`{"label": "主号-03", "proxyUrl": "", "dispatchMode": "share", "reauthAccountId": ""}`
  - 响应 `200`：
    ```json
    {
      "flowId": "flow_xxx",
      "authorizeUrl": "https://auth.openai.com/oauth/authorize?...",
      "redirectUri": "http://localhost:1455/auth/callback",
      "expiresAt": "2026-12-19T15:40:00Z"
    }
    ```
- **`POST /api/accounts/login/pkce/complete`**
  - 请求：`{"flowId": "flow_xxx", "callbackUrl": "http://localhost:1455/auth/callback?code=...&state=..."}`
  - 响应 `200`：`{"ok": true, "accountId": "acc_xxx", "email": "...", "planType": "plus"}`
  - 仅 400 `pkce_callback_invalid` 可修正回调地址后在原链接重试。400 `pkce_flow_ended`（已结束或过期）、400 `pkce_state_mismatch`（状态不匹配）、502 `pkce_exchange_failed`（交换失败）均须重新生成链接。

号池链接沿用同步完成，200 才表示已保存。已消费的流程返回 409，提交响应丢失时可走通用进度查询。

### 3.3 导入 `auth.json` / sub2api 凭据 JSON

只支持号池。指定 `reauthAccountId` 时限单条，并与两种交互授权共用重登互斥。批量新增逐条处理。部分成功时返回 200、`ok=false`、`imported` 和 `failed`，以 `index` 标明原条目序号。已提交项不会因后续会话失效回滚。

- **`POST /api/accounts/import`**
  - 请求：
    ```json
    {
      "clientBatchId": "batch-001",
      "label": "导入账号-01",
      "proxyUrl": "",
      "dispatchMode": "share",
      "forceRefresh": true,
      "reauthAccountId": "",
      "payload": "{ ...粘贴 auth.json 或 sub2api 导出 JSON... }"
    }
    ```
  - 请求上限 2 MiB。`payload` 是 JSON 对象或非空数组的字符串，指定重登账号时仅允许一项。可选 `clientBatchId` 去除首尾空白后最多 128 字节，带批次号时限 1–500 项。
  - 首次处理返回 `{ok, imported, failed}`，提供批次号时一并返回。成功项含 `index, accountId, email, planType`，失败项含 `index, error`，均从 **1** 编号。部分成功仍为 200，但 `ok:false`。全部失败使用首项错误的 HTTP 状态并返回 `error`。
  - 同一操作人重复提交同号、同数量批次时，只返回 `{ok:true, reconciled:true, clientBatchId, items}`，不比较内容或重新导入。数量不同返回 409 `import_batch_conflict`。
- **`GET /api/import-receipts/{batchId}`**
  - 响应丢失时按原操作人查询，管理密钥登录共用同一操作人。返回 `{clientBatchId, items}`，不存在返回 404。回执 `index` 从 **0** 开始，`status` 为 `pending | committed | failed | unknown | interrupted`，另可含 `accountId, detail, createdAt, updatedAt`。
  - `unknown` 表示连接或服务中断时尚未轮到该项，没有写入。`interrupted` 表示该项可能已经处理但结果没有保存，须在账号列表核对。任一结果保存失败后，本批其余项不再处理。`failed` 和 `unknown` 可用新批次号重试。响应丢失或查询返回 404 时，用原批次号重新提交同一请求。
  - 回执不存凭据原文。完成批次自最后更新起保留 7 天，创建新批次时清理，仍有 `pending` 的批次保留。服务启动时结清上次遗留的 `pending`。

### 3.4 账号维护操作

- **`PATCH /api/accounts/{id}`**：修改标签、代理、分发模式、所属账号池
  - 请求：`{"label": "主号-01", "proxyUrl": "http://...", "dispatchMode": "share", "poolIds": ["pool_xxx"]}`
  - 响应 `200`：`{"ok": true}`
- **`POST /api/accounts/{id}/refresh`**：手动触发一次服务端刷新（仅当 `refreshOwner == "server"` 时允许）
  - 请求：`{}` -> 响应 `200`：`{"ok": true, "generation": 5, "atExpiresAt": "..."}`
- **`POST /api/accounts/{id}/check-usage`**：立即探测 `/backend-api/wham/usage` 额度
  - 请求：`{}` -> 响应 `200`：`{"ok": true, "quota": {...}}`
- **`POST /api/accounts/{id}/probe`** 接受可选的 `{"deep":true}`，成功返回 `{ok:true, result}`。
- **`POST /api/accounts/{id}/mark-lost`** 将失联租约账号标记为 `lease_lost`。已尝试下发的租约通知原设备补办归还。
  - 请求：`{"reason": "设备离线超时"}` -> 响应 `200`：`{"ok": true}`
  - 响应 `200`：`{"ok": true}`

### 删除托管账号

以下接口只允许平台管理员会话。未登录返回 `401`，普通用户返回 `403`。号池账号和独享卡使用相同的内部 ID 路径。成功响应设置 `Cache-Control: no-store`。

| 接口 | 行为 |
| --- | --- |
| `GET /api/accounts/{id}/deletion` | 预览，在本地事务中演练后回滚。未知 ID 返回 `404`。已删除的 ID 返回原删除记录。 |
| `POST /api/accounts/{id}/deletion` | 确认并返回删除记录。重复请求不会再次通知、撤销或更改原决定。 |
| `GET /api/account-deletions?limit=25&offset=0&attention=0` | 返回 `records`、当前筛选的总数 `total`、全部需处理数 `attention`。按删除时间倒序，同秒按 ID 排序。每页 1 至 100 条，偏移量非负。`attention=1` 只看重试中和失败的记录。 |

预览含 `id`、`kind`（`share`、`lease`、`exclusive`）、`label`、`email`、`planType`、`mode`、`revokeAvailable`、`impactVersion` 和下列列表。按需返回 `accessExpiresAt`、`ownerId`、`serviceEndsAt`、`passwordViewedAt`、`logins`（有登录的电脑数）。时间使用 RFC 3339。

- `users[]` 列出受影响的用户和绑定，含 `tenantId`、`name`、`accessMode`、`bound` 和 `devices[]`。每台设备可能有多条历史租约，使用 `grantId` 区分。设备记录的 `status` 是删除时的授权状态。
- `pools[]` 含 `id`、`name` 和 `noAvailable`。该提示是删除当时的库存估算，不保证任何用户可用。
- `pendingRequests[]` 是将结束的换号申请 ID。`budgets[]` 是将停用并保留的单号规则，含 `id`、`state`、`version`。

确认使用 `application/json`，传回预览中的 64 位十六进制 `impactVersion`。可选的 `reason` 最多 200 个字符，只给管理员查看。`revokeUpstream` 默认 `true`。未知字段、无效摘要和超长原因返回 `400`。请求中不传账号凭据或替代账号。

```json
{
  "impactVersion": "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
  "reason": "结束托管",
  "revokeUpstream": true
}
```

确认时影响范围或管理员登录授权已变化，返回 `409`。重新获取预览并请管理员再次确认。普通续签和最近在线时间变化不要求再次确认。响应丢失时可用同一请求重试。

记录额外包含 `deletedAt`、`actor`、可选的 `reason` 和 `revokeStatus`。`skipped` 表示取消勾选，`unavailable` 表示没有可撤销登录，`pending` 等待执行，`retry` 退避重试，`accepted` 上游请求获 2xx 响应，`failed` 处理失败。管理员的 `/api/state` 在存在重试或失败时给出 `summary.deletionAttention`。

历史列表另外更新设备的 `lastSeenAt`、`returnedAt` 和 `cleanup`。`not_sent` 表示无下发记录，`unconfirmed` 没有清理证据，`awaiting_return` 等待补办，`returned` 已收到回执，`revoked` 设备被吊销。上游响应和设备回执都不能证明所有应用已经退出。

---

### 3.5 批量查额（平台和租户）

`POST /api/portal/check-usage` 和 `POST /api/accounts/check-usage` 接受空请求或 `{"force":true}`。默认跳过 30 秒内已查的账号，强制查询仅取消时间限制，只对平台有效。租户每分钟最多查 4 次，超过的全部计入 `skipped`。租户只能查本人可见账号，查询参数 `tenantId` 指向他人返回 403。平台调用门户路径须指定 `tenantId`，调用账号路径时省略该参数查全平台，显式传空返回 400。

返回 `{ok, checked, failed, skipped, scope, candidateError}`。成功数、失败数和跳过数分开统计。`scope=tenant` 以可见账号为基数，`platform` 以筛过时效的候选为基数。部分失败或全部跳过仍为 200 和 `ok:true`。有失败且无成功时为 200 和 `ok:false`。候选列表读取失败返回 503，附 `error` 和 `candidateError`。

## 4. 租户与账号池接口（仅平台管理员）

创建和更新用户均可提交 `userKind` 和 `exclusiveAutoSwitch`。省略类型时创建默认 `pool`，更新保留原值。独享用户可提交 `"userKind":"exclusive","exclusiveAutoSwitch":true`，不能绑定号池、固定单账号或手动签发 A/B 授权。`accessMode` 仅对号池用户生效。切回号池模式会清空当前卡和自动换号偏好。仍有未到期独享卡，或转为独享前尚有未释放的授权、有效号池绑定，均返回 409。

升级时仅在首次新增 `user_kind` 列的事务中回填。凡有独享账号归属记录（含过期）的用户均设为独享。若这些用户已恢复旧模式，原模式、账号 ID 和号池绑定先备份至 `meta` 的 `exclusive.previous_access.<用户ID>`，再解除旧绑定。已有授权仍走正常收回或归还流程。后续启动不会改写管理员手动选择的类型。

- **`POST /api/tenants`**
  - 请求：`{"name": "Acme 研发组", "username": "acme", "password": "至少 6 位", "planName": "Team Pro", "maxDevices": 10, "pools": [{"poolId": "pool_xxx", "expiresAt": "2027-01-20T15:59:59Z"}, {"poolId": "pool_yyy", "expiresAt": ""}]}`（`username` 与 `password` 必填；不设 A/B 授权数量上限）
    - `pools[].expiresAt`：该号池对该租户的到期时间，RFC3339 或 `YYYY-MM-DD`（按 UTC 当天 23:59:59），空字符串表示永久。管理控制台按浏览器本地时区取所选日期的 23:59:59 再转成 RFC3339 提交。
  - 响应 `200`：`{"id": "ten_xxx"}`
- **`PATCH /api/tenants/{id}`**
  - 请求：`{"name": "...", "username": "...", "password": "留空不修改", "status": "active"|"suspended", "planName": "...", "maxDevices": 10, "pools": [{"poolId": "pool_xxx", "expiresAt": "..."}]}`
  - 管理员停用本人或撤销本人管理员权限返回 409 `self_lockout`。
  - 解绑时提交的 `unbindDigests` 以号池 ID 为键、解绑预演的 `impactDigest` 为值。任一影响已变化，或实际解绑的号池未经预演（例如他人刚新增的绑定）时，整个请求不生效，返回 409 `pool_impact_conflict` 和最新 `impact`。没有解绑时可传空对象。
  - `pools` 会整体替换该租户的号池绑定（未出现的号池解除绑定）；省略 `pools` 时保持绑定不变。
  - 响应 `200`：`{"ok": true}`（修改密码会立即吊销该租户全部浏览器会话；已配置的登录账号不可清空）
  - 保存后立即对账：跟随号池到期的授权同步新到期时间（续期顺延、改永久变为永久、缩短压低），自定义时长授权只会被压低到号池到期时间，并向在线设备推送新的截止时间；已无任何有效号池覆盖的授权立即收回（下发 `wipe`，旧租约进入两阶段归还 `returning`）。
- 号池到期、取消租户绑定、从号池移除账号（`PATCH /api/pools/{id}` 或 `PATCH /api/accounts/{id}` 的 `poolIds`）、删除号池（`DELETE /api/pools/{id}`）都会触发同样的对账与收回。平台管理员跨池直派的授权（`viaPool: false`）不受号池变更影响。
- **`POST /api/pools`**
  - 请求：`{"name": "Plus 共享池", "description": "...", "accountIds": ["acc_xxx"]}`
  - 响应 `200`：`{"id": "pool_xxx"}`
- **`PATCH /api/pools/{id}`**
  - 请求：`{"name": "...", "description": "...", "accountIds": ["acc_xxx"]}`
  - 响应 `200`：`{"ok": true}`
- **`DELETE /api/pools/{id}`** 成功返回 `{ok:true, impact, reconciledDevices}`。

### 变更前预演

| 请求 | 预演内容 |
| --- | --- |
| `GET /api/pools/{id}/delete-preview` | 删除整个号池（`delete`） |
| `POST /api/pools/{id}/membership-preview` | 提交 `{accountIds}` 预演成员替换（`membership`）。省略保留原成员，空数组移除全部 |
| `GET /api/tenants/{id}/pools/{poolId}/unbind-preview` | 解绑该租户的一个号池（`unbind`）。再用租户 PATCH 更新绑定，并在 `unbindDigests` 中提交预演摘要。同一次编辑解绑多个号池时，用可重复的查询参数 `with` 传入其余号池，影响按全部解绑后计算 |

预演直接返回 `poolId, version, action, impactDigest`，解绑另含 `tenantId`。`removedAccountIds, bindings, enforceRules` 列出移除的账号、绑定和执行中规则。`active, standby, lease, shortened` 分列受影响的活动授权、待命授权、租约及期限缩短的授权。这里的 `expiresAt, endsAt, newEndsAt` 使用 Unix 秒。

- 修改号池时，把预演的 `version` 和 `impactDigest` 分别作为 `expectedVersion` 和 `expectedDigest` 随相同成员列表提交。缺少任一项返回 400。版本冲突返回 409 `pool_version`。
- 删除时用查询参数提交 `expectedDigest`。有执行中规则时返回 409 `pool_enforced`。缺少匹配摘要时返回 409 `pool_impact_confirm_required`。
- 写入时复核摘要不符返回 409 `pool_impact_conflict`。上述号池冲突都附最新 `impact`，须重新核对后确认。

### 待回访

仅平台管理员可用，客户门户和 `/api/state` 不返回回访数据。[筛选规则](churn.md)在服务端固定。

- `GET /api/admin/churn?view=summary` 从内存取最多 3 人。`view=all` 取全部待回访，`view=contacted` 取仍在 14 天内的已联系人。后两者按 `offset` 分页，每次最多 30 人，越界回第一页。首次计算中返回 202 和 `{"loading":true}`，计算失败返回 503。
- 成功返回 `{items,total,offset,expired,renewed,now}`。人数按客户去重，`expired` 和 `renewed` 为北京时间本月已到期及其中已续的人数。所有时间为 Unix 秒。
- 每项含 `id,name,kind,version`。待回访类别是 `first`、`idle`、`expired`，按需带 `plan,start,end,seen,last,days,frequency,errors,renewals`，分别为套餐、交付、到期、最近在线、最后使用小时的末秒、使用天数、相邻使用日的中位间隔天数、登录报错次数和连续续费次数。`contacted` 项带 `contacted,until`。
- `POST /api/admin/churn/{id}` 提交 `{action,version}`，原样传回列表项的版本。服务端复核当前状态，过期操作返回 409，刷新名单后重试。`detail` 与 `copy` 返回当前项。`mark` 暂停提醒 14 天，返回 `{mark,until}`，可立即用该 `mark` 作为 `version` 提交 `undo`。撤销成功返回空标记和 0，重新判断是否应列入名单。
- 复制请求、标记、撤销分别记录平台审计 `churn.copy`、`churn.mark`、`churn.undo`。话术只在后台网页生成，点击时网页立即发起剪贴板写入，再提交复制请求。服务端对存在的客户记录该请求，即使随后复核返回 409 也保留审计。剪贴板写入结果由浏览器提示。服务端不发送消息。

---

## 5. 设备管理（平台 + 租户管理员）

- **`POST /api/devices/{id}/revoke`**
  - 请求：`{"reason": "员工离职"}`
  - 效果：永久吊销设备登录，撤销共享授权，未归还的独占租约按失联处理。在线设备收到 `revoked` 后执行本机清理。吊销成功不保证设备已清理。
  - 响应 `200`：`{"ok": true}`

---

## 6. 授权与租约分发引擎（平台 + 租户管理员）

租户仅在 `pool_free` 模式下可自助发放、收回和轮换号池授权。其余模式返回 403。

- **`POST /api/grants`**
  - 请求：
    ```json
    {
      "accountId": "acc_xxx",
      "deviceId": "dev_xxx",
      "kind": "share",
      "minutes": 1440,
      "followPoolExpiry": false
    }
    ```
    - `kind`：`"share"`（共享）或 `"lease"`（单设备租用），须与账号的分发模式一致，省略时按账号的分发模式。两种都只下发 AT 和占位 RT，由服务端续签。租用的授权在快照和设备列表里是 `kind: "share"`、`rental: true`
    - `followPoolExpiry`：`true` 时授权跟随号池到期，忽略 `minutes`：截止时间为覆盖该账号的有效号池中最晚的到期时间，任一覆盖号池为永久则授权永久（`endsAt: ""`）；之后号池续期/缩短/改永久会自动同步。要求账号在设备所属租户的有效号池内，否则返回 `400`。
    - `minutes`：`followPoolExpiry` 为 `false`（默认）时必填，1 到 43200（30 天）；若授权受号池约束，超过号池到期时间的部分会被截断。
  - 约束：
    - 单设备租用要求账号当前为 `idle` 且拥有真实 `refresh_token`，设备没有在租用其他账号。AT 已过期时先续签再发放。设备停止使用、切换账号或退出登录时租用立即结束，账号空出。
    - 每台设备同一时刻最多持有一个活动或归还中的授权。已有此类授权时新增的共享授权为待命（`standby`）。
    - 租户状态需为 `active`（不限制共享账号的并发数，也不限制租户的授权数量）。
    - 租户自助发放时账号必须位于本租户**未过期**的号池中，否则返回 `403`「该账号不在本租户的有效账号池中或所属号池已过期」。平台管理员发放给租户有效号池内的账号时同样受号池约束（`viaPool: true`）；发放给号池外账号视为跨池特批（`viaPool: false`），只能自定义时长，且不会因号池变更被收回。
  - 响应 `200`：`{"id": "grt_xxx", "status": "active", "generation": 5, "pushed": true, "deliveryState": "queued", "endsAt": "2027-01-20T15:59:59Z", "followPoolExpiry": true}`
  - `deliveryState` 为 `standby`（待命）、`queued`（已入队）、`offline`（等待设备同步）、`queue_full`（队列已满）或 `prep_failed`（准备下发失败）。有说明时附 `deliveryReason`。上述结果均已提交授权，勿重复发放。`pushed:true` 仅表示入队，本机是否装好需另行核对。
  - 常见 409 代码有 `occupied`、`mode_mismatch`、`banned`、`auth_invalid`。额度限制可返回 403 和 `pool_budget`、`account_budget`、`budget_pending` 或 `budget_device`。
- **`POST /api/grants/{id}/release`**
  - 请求示例 `{"force":false,"expectedStatus":"active"}`。可选 `expectedStatus` 与尚未结束的授权状态不符返回 409 `grant_status_changed`。只有平台管理员可强制收回。
  - 行为：
    - 模式 A：撤销活动授权时推送 `wipe`，撤销待命授权只通知列表变化。没有其他活动或待命共享授权时账号回到 `idle`。
    - 模式 B（`force: false`）：将授权置为 `returning` 并向在线设备推送 `lease_return`，等待设备回传最新 RT 并清空本地文件后收回刷新权；若设备已离线，前端可提示等待上线或使用 `force: true`（强制转为 `lease_lost` 并提醒管理员重登）。
  - 返回 `{ok:true, status, delivered, deliveryState}`。`status` 为 `revoked | returning | lease_lost`。`delivered` 表示消息是否入队，`deliveryState` 为消息发送结果（`queued | offline | queue_full | mismatch`）。
- **`POST /api/grants/{id}/rotate`**（仅模式 A，可选换号调度）
  - 可选 `expectedStatus`（`active` 或 `standby`）在换号的同一事务内核对。状态已变化时不执行，返回 409 `grant_status_changed` 和 `currentStatus`。省略时不核对。
  - 请求：`{"targetAccountId": ""}`（为空则自动从同一有效号池选择可用且额度充足的健康账号；已过期号池内的账号不可作为目标）
  - 新授权继承原授权的号池约束：跟随号池到期的授权对齐目标账号的号池到期时间，自定义时长授权保留原截止时间并按目标账号的号池到期时间截断。
  - 响应 `200`：`{"ok": true, "grantId": "grt_new", "accountId": "acc_new", "status": "active"}`

---

### 换号申请和历史分页

- `POST /api/swap-requests` 提交 `{reason}`，平台还须指定 `tenantId`。返回 `{ok, status, autoSwapped, duplicate, requestId, newAccountId, newAccountLabel, message}`。有探测结果时平台可见 `probe`，租户只得到 `healthStatus`。
- 管理员用 `POST /api/swap-requests/{id}/approve` 指定可选 `targetAccountId, note`，返回同上。用 `POST /api/swap-requests/{id}/reject` 提交 `note`，返回 `{ok:true, status:"rejected"}`。`note` 最多 200 字，超出返回 400，审计保存全文。
- 管理员用 `GET /api/swap-requests/{id}/targets` 读取可选目标，返回 `{targets:[{accountId, label, eligible, reason}]}`。范围是该用户有效号池中除原账号和当前账号外的账号，按批准时的同一套规则判断，不改变任何状态。申请已处理或用户已不是托管模式返回 409，用户已暂停返回 403。

下列 GET 接口均返回 `{items, total}`。查询参数 `limit` 为 1–200，默认 200，`offset` 从 0 开始，越界或格式错误返回 400。均可按 `tenantId` 和 `q` 筛选。

| 路径 | 访问范围与筛选 |
| --- | --- |
| `/api/swap-requests` | 平台或租户本人。指定其他租户返回 403。支持 `status`，待处理优先，再按创建时间倒序。`status=pending` 时等待最久的在前。平台可见审核人和探测详情 |
| `/api/token-events` | 仅平台，不含独享账号。`q` 匹配账号名称、邮箱、事件名称和脱敏后的详情，按时间倒序 |
| `/api/audit-logs` | 仅平台。支持 `targetType`，按操作时间倒序 |
| `/api/reports` | 仅平台。支持 `status, kind, device, tenantId` 和 `ids`（英文逗号分隔，最多 200 个编号）。按创建时间和编号倒序。`openFirst=1` 时先列未解决的记录，未指定 `ids` 且有结果时附带本次筛选的完整编号顺序 `order`。翻页时用 `ids` 获取对应记录，按原顺序显示 |

## 7. 客户门户专用聚合视图（`/`）

客户门户复用上述 `/api/auth/*`、`/api/state`、`/api/devices/{id}/revoke`、`/api/grants`、`/api/grants/{id}/release` 接口：
- 使用租户账号密码登录后，`/api/state` 自动限定为本租户数据（`role: "tenant"`），包含：
  - 本租户套餐与配额状态（设备数上限、在线设备、共享与租用的授权数；租户本身长期有效，顶部只显示套餐名）
  - 「我的号池」：逐个列出号池名称、有效账号数与到期状态（`剩 X 天` / `至 YYYY-MM-DD` / `永久` / `已过期`）；没有有效号池时提示联系管理员开通或续期，设备、授权与记录照常显示
  - 有效号池中允许分配的账号列表（含模式、健康状态、5h/7d 额度进度条，并显示所属号池名与号池有效期；不显示内部 AT 轮换倒计时，隐藏底层代理与敏感字段）
  - 分配授权默认「跟随号池到期」，也可切换为自定义时长；生效授权中 `endsAt` 为空显示「永久」
  - 本租户所有设备（含在线状态、检测到的 Codex CLI / 新版 ChatGPT 桌面端版本、当前绑定的授权）
  - 按访问模式分配授权、发起归还或申请换号，查看本租户换号记录及吊销设备

### 成就徽章

客户接口只允许租户本人使用。管理员代看或携带 `tenantId` 返回 403。网页在「用量」、徽章页和战报里读取，首页不查。点亮条件和时间范围见[成就徽章](badges.md)。

| 接口 | 请求与返回 |
| --- | --- |
| `GET /api/badges` | 返回 `{enabled, ready, notify, renewable, remaining, pending, awards, tokens, days, streak, last}`。未开放时 `enabled=false`。首次补算中 `ready=false`，将本人加入优先队列，重复请求合并。尚无结果且用量库不可用返回 503。 |
| `POST /api/badges/claim` | 无请求体。一次领取本人所有待提醒徽章，返回 `{ids}`。多窗口同时领取只有一个能拿到同一批。北京时间 23 点至次日 2 点保留待提醒记录。 |
| `PUT /api/badges/notifications` | 请求 `{"notify":false}` 或 `{"notify":true}`，保存偏好并清除积压提醒，返回 `{"ids":null}`。未开放时两个写接口都返回 403。 |
| `GET /api/admin/badges`、`PUT /api/admin/badges` | 仅平台。读取或提交并返回 `{mode}`，取值为 `off`（默认）、`test`（内测用户）、`all`（全部）。PUT 需近期身份验证，过期返回 403 和 `verify_required`，保持原设置。GET 无需再次验证。修改写入审计记录。 |

`awards` 为 `[{id,date}]`，日期按北京时间写作 `YYYY-MM-DD`，无法确认首次上号日时为空字符串。无徽章或无提醒时对应列表为 `null`。`renewable` 决定是否展示尚未获得的续费章。已支付、等待生效的续费单也会保留这枚章，生效后才点亮。已获得的始终保留。`notify` 是本人提醒偏好，`pending` 表示当前可领取。`tokens`、`days`、`streak`、`last` 分别是累计正式用量、使用天数、仍可延续的连续天数和末次使用日期。`remaining` 为距注册满 28 天的剩余天数。

### 用量报表

- 平台视图的 `GET /api/usage/summary` 及 `GET /api/usage/report` 的 `summary` 可另含 `autoReview`，字段与 `formal` 相同。自动安全审查独立汇总，沿用相同筛选条件，`includeEstimated` 控制是否包含估算。管理后台单列自动审查次数。客户视图不返回此字段。

`GET /api/usage/report` 在同一用量库读事务内取汇总、每日序列和分组数据。租户只查本人，忽略传入的 `tenantId`。平台可按 `tenantId` 筛选，使用 `view=customer` 时必须指定租户，否则返回 400。

- `from, to` 为 RFC3339 或正整数 Unix 毫秒，区间左闭右开，默认最近 30 天。`tz` 默认平台时区。`granularity` 只接受 `day`。可按 `accountId, deviceId, model` 过滤，`includeEstimated=true` 或 `1` 纳入估算。`by` 可选 `model`（默认）、`account`、`device` 或 `tenant`，客户视图按租户分组返回 403。
- 返回 `{enabled, available, from, to, timezone, by, summary, daily, breakdown}`。汇总含 `fromMs, toMs, timezone, formal, estimated, activeDevices, conflictEvents, payloadConflicts, deviceStates`。每日项含 `bucket`（当地日期）、`formal, estimated`。分组项含 `key, label, subLabel, deleted, conflict, formal, estimated`。客户视图的 `payloadConflicts` 为 0，已不可见账号显示租户专属别名。
- `GET /api/usage/report` 与 `GET /api/usage/summary` 的 `available:false` 表示用量库打开失败，`enabled:false` 且 `available:true` 表示管理员停用了采集。
- `GET /api/usage/summary`、`GET /api/usage/series`、`GET /api/usage/breakdown` 可分别取汇总、`{timezone, granularity, points}` 和 `{by, rows}`。序列支持 `hour` 或 `day`。`GET /api/usage/devices` 区分最近同步 `lastSyncAt` 与状态上报 `statusReportedAt`。只列没移除的电脑。`status` 为 `ok`（都记上了）、`idle`（关机或没在用账号，没有可记的）、`missed`（正在托管但有用量记不上）或 `paused`（管理员停用了统计）。`collectionState` 是客户端的原始状态，0.7.2 及以前的客户端退出和归还时也报 `partial`，所以只有正在托管且连续 20 分钟以上不完整或没有报告才算 `missed`，从没报告过的这时也列出来，`statusReportedAt` 为空。`droppedOutbox` 是客户端装好以来的累计数，不影响 `status`。`coveredSeconds24h` 是最后一次报告时的数，`current` 表示这次报告在 10 分钟以内。
- 平台管理员可用 `GET /api/admin/accounts/{id}/quota-history` 按 `from, to` 查询额度历史，默认最近 7 天，返回 `{accountId, available, windows, points, chartFailed}`。`chartFailed:true` 表示图表读取失败，`windows` 为空，原有每小时统计 `points` 仍然可用。`windows` 给后台的图表用，每项是 `{seconds, rows}`，`rows` 的每行是 `[开始, 结束, 还剩百分比, 重置时间]`，时间为 Unix 秒，重置时间未知时为 0。读数不变时只延长同一行，超过 45 分钟没有读数就另起一行。独享和号池账号都有，保留 35 天。图表按查询跨度分段，1 天以内按 1 分钟，7 天以内按 5 分钟，更长按 15 分钟。每段超过 4 行时，只返回首尾及最高、最低读数，原始记录不变。`points` 是只有号池账号才有的每小时已用百分比。`POST /api/admin/tenants/{id}/usage/erase` 冻结相关规则并异步擦除，返回 `{ok, tenantId, status, erasedBefore}`。`pending` 期间重复提交沿用原截止点。

---

## 8. 客户端接口协议

`/agent/v2/stream` 从 RC2 支持在线授权变更。通过核验帧中的 `acceptChanges` 声明能力。服务端仅可向原激活连接发送不含登录内容的 `grant_changed`，包括 `connId`、`deviceId`、`tenantId`、`previousGrantId`、`grantId`、`accountId`、`mode` 与递增的 `deviceSeq`。共享授权在 15 秒内用 `verify` 和 `intent=replace` 回送匹配的新旧授权、账号、模式与序号，服务端消费一次许可并核对数据库，再按普通激活流程交付。停止和连接替换使许可作废。列表通知 `grants_updated` 仅用于刷新显示。

Agent 路由拒绝带非空 `Origin` 的请求。桌面端通过主站 HTTPS 登录，后续使用设备 Bearer 凭据和 WSS。部署说明见 [README](../README.md#1-启动服务端-control-plane)。

### HTTP 端点

**已关闭租约的补办归还**。以下普通归还流程只适用于开放的租约。若原租约已因删除、失联、强制收回或重新登录而关闭，且有下发尝试、确认或已暂存的归还，则允许原设备继续完成清理。`GET /agent/v1/lease/return/receipt?grantId=...` 在等待时返回 `returning`，收到 `wiped=true` 和正代际后返回 `returned`。可附 `generation` 查询指定代际的回执。阶段一可只传原授权 ID、账号 ID 和代际。服务端忽略旧客户端附带的凭据，不恢复账号或刷新权。原关闭时间与原因保留，补办时间单独记录。设备身份和租户归属仍须匹配。

- **`POST /agent/v1/login`** 接收 `{username, password, name, os, arch, hostname, appInfo}`，返回 `{deviceId, tenantId, tenantName, username, name, token}`。独享用户登录后即有服务端选定的账号，其他用户点「开启托管」时才分配。
- **`POST /agent/v1/logout`** 注销当前设备并断开连接，返回 `{"ok":true}`。存在活动或归还中的租约时返回 409。
- **`GET /agent/v1/state`** 核对设备状态与当前活跃授权。成功查询会更新门户设备在线时间，不延长独占授权（401 表示设备未登录或已吊销）。可选请求头 `X-ACCTS-Local-State` 仅允许 `installed`、`clean`、`switching`、`cleanup`、`conflict`、`unconfirmed`。门户设备的 `localState` 另可为 `stopped_cleanup`，表示派发停用且本机仍待清理。上报不改变授权，过期后不用于推断本机已清理。
- **`POST /agent/v1/grants/switch`** 暂停使用云端账号。必须传 `grantId`，只接受空串，其他值返回 403。`reason` 可省略、留空或取 `stop`、`user_return`。返回 `{ok, activeGrantId, pushed, grants}`。
- **`POST /agent/v1/swap-request`** 传 `{reason}`，按设备所属租户申请换号，返回租户视角的换号结果。
- **`POST /agent/v1/stop`** 停止派发，返回 `{"ok":true}`。租约是否已归还须另查回执。
- **`GET /agent/v1/lease/return/receipt`** 必须传 `grantId`，可传非负 `generation`。返回 `{grantId, deviceId, status, finalGeneration, closedAt}`。查不到租约或指定的正代次与已记录的正代次不符时为 `unknown`。仅凭授权已关闭不能确认归还。
- **`POST /agent/v1/lease/return/upload`**（两阶段归还 · 阶段 1）：
  - 请求：`{"grantId":"...","accountId":"...","generation":5,"accessToken":"...","refreshToken":"...","idToken":"...","chatgptAccountId":"...","atExpiresAt":"..."}`
  - 行为：严格校验 `grantId`、`accountId`、`deviceId`、JWT `chatgpt_account_id`/`chatgpt_user_id`；将最新 RT 持久化入库并将 grant 维持在 `returning`（**不释放 `refresh_owner`**）。响应 `200`：`{"ok":true,"generation":5}`。
- **`POST /agent/v1/lease/return/confirm`**（两阶段归还 · 阶段 2）：
  - 请求：`{"grantId":"...","accountId":"...","generation":5,"wiped":true,"restoredBackup":true}`
  - 行为：仅当 `wiped == true` 且阶段 1 凭据已安全入库时，才将 `refresh_owner` 收回 `server` 并把账号恢复为 `idle`。Mode A 共享授权传 `reason=stop` 时暂停，其他有效原因会释放授权。响应 `200`：`{"ok":true,"status":"returned"}`。

### WebSocket 双向流 (`GET /agent/v2/stream`)
- **自定义关闭码**：
  - `4001` (`CloseCodeDeviceRevoked`)：设备在数据库确认已吊销（仅 `ErrNotFound`）。
  - `4003` (`CloseCodeReplaced`)：同设备建立新连接取代旧连接。
  - `4004` (`CloseCodeServerClosing`)：服务端优雅停机。
- **重连防回滚**：
  - Mode B 仅在首次送达（`last_ack_generation == 0`）推送 `token_push`；后续重连推送 `grant_state`（含 `generation`、`status`、`chatgptAccountId`），避免旧备份覆盖本地更新一代 RT。
  - 服务端成功落盘 `rt_upload` 后返回 `upload_ack`（`ok: true`）；Agent 收到确认后才清空持久化待上传队列。
  - 服务端发起 `lease_return` 后，客户端通过上面的两阶段归还接口交回刷新权。

---

## 客户端发布与应用内增量更新

1. **构建**。两个脚本均读取 `APP_VERSION`、`APP_BUILD` 和 `ACCTS_SERVER_URL`。后者未设置时为 `https://accts.nevas.dev`，显式置空时首次登录前须选服务器。自部署指定主站 HTTPS 地址。

   ```sh
   export APP_VERSION=1.3.0 APP_BUILD=130 ACCTS_SERVER_URL=https://accts.example.com
   BUILD_DMG=1 clients/desktop/scripts/build-macos.sh
   clients/desktop/scripts/build-windows.sh
   ```

2. **生成发布目录**。以下命令在 macOS 上发布双平台制品。

   ```sh
   go run ./cmd/accts-release -app dist/OliverACCTS.app -dmg dist/OliverACCTS.dmg \
     -version "$APP_VERSION" -build "$APP_BUILD" -out dist/release \
     -win-amd64 "dist/OliverACCTS-$APP_VERSION-windows-amd64.zip" \
     -win-arm64 "dist/OliverACCTS-$APP_VERSION-windows-arm64.zip"
   ```

   工具核对通用应用、助手、版本、签名及可选 DMG 内的文件。Windows 可选 ZIP（根目录仅一个 `OliverACCTS.exe`）、EXE 或 MSI（需 msitools），校验架构与版本。仅发 Windows 用 `-windows-only`，至少提供一个架构，不能同时给 `-app`、`-dmg` 或 `-prev-dir`。新清单只含本次发布的平台。

   安装包文件名前缀为 `OliverACCTS-<version>-b<build>-<SHA-256 前 12 位>`，版本中的 `+` 替换为 `_`。macOS 追加 `.dmg`，Windows 追加 `-windows-<arch>.<ext>`。应用文件按压缩后摘要保存到 `files/<gzSha256>.gz`。可用 `-prev-dir` 指向包含 `<旧版本>/OliverACCTS.app` 的父目录，仅保留小于全量 gzip 大小 85% 的 `deltas/<from>-<to>-<补丁摘要前 12 位>.oad`。

3. **发布**。清单上限 4 MiB。按 SemVer 优先级比较，忽略构建元数据，优先级相同时再比正整数 `build`（含 Windows 时最多 65535）。同一输出目录加锁发布，拒绝降级和同版本同构建改内容。先以硬链接加入不可变文件，核对大小、摘要，最后原子重命名替换 `manifest.json`。跨机同步至服务端 `-releases-dir`（默认 `<data>/releases`）时同样先传文件，清单在目标目录写临时文件后原子替换，保留旧文件。
4. **客户端 IPC**（`accts-agent serve-local`）：
   - 更新由桌面壳自己进行，不经过页面，见 [auto-update](auto-update/README.md)。Core 只提供两个内部方法：`prepare_update {record, force}` 冻结本机状态并留下交接单，忙时返回「正在处理账号，稍后自动更新」；`set_update_lock {locked}` 收回或接回托管。快照增加 `clientUpdate {build, required, spread}`。

## 问题反馈与报错日志

### 提交反馈

`POST /agent/v1/reports` 接受 UTF-8 JSON。已登录设备使用现有 Bearer 认证，租户和设备由服务端确定。未登录时无凭证提交。带无效凭证的请求按认证错误返回，不自动降级。Agent 路由拒绝带 Origin 的请求。

| 身份 | 原始 JSON 上限 | 滚动限额 |
| --- | --- | --- |
| 设备 | 2 MiB | 每台每小时 20 条、24 小时 100 条 |
| 匿名 | 64 KiB | 每个来源 IP 每小时 5 条、全局每小时 60 条 |

匿名限流默认使用 TCP 对端地址；开启 `TrustProxy` 时改用反向代理追加的 `X-Forwarded-For` 最右侧地址（缺失时用 `X-Real-IP`），因此代理必须覆盖或追加该头。最多同时处理 8 个上报请求，其中匿名请求最多 4 个。匿名报告只保留最近 500 条。参数错误返回 400，超出体积返回 413，超出频率或并发限制返回 429 和 `{"error":"上报过于频繁，请稍后再试"}`。

```json
{
  "clientReportId": "2830224a-26bd-4d93-b5ff-53cfbb0efab0",
  "kind": "error",
  "category": "connect",
  "title": "连接失败",
  "description": "切换网络后一直在重连。",
  "contact": "",
  "appVersion": "0.3.0",
  "os": "darwin",
  "arch": "arm64",
  "occurredAt": "2026-12-20T12:34:56Z",
  "diagnostics": {"connection":"reconnecting"},
  "logs": "2026-12-20T12:34:56.000Z WARN connection reconnecting",
  "uiErrors": []
}
```

- `clientReportId` 必填，客户端生成 UUID。服务端按设备和此值去重，匿名使用独立命名空间。首次成功返回 HTTP 200 和 `{"id":"R-7K3F9QXZ","duplicate":false}`，重复返回原编号和 `duplicate:true`，不再占额度或写审计。
- `kind` 为 `manual | crash | error`，`category` 为 `connect | switch | login | update | crash | other`。标题保留首行至多 240 字，描述和联系方式分别最多 4000、200 字。
- 可选的 `crash` 含 `process`、`exitCode` 和 `stack`。`uiErrors` 保留最近 30 项，每项含 `at`、`message`、`source`、`stack`。日志、合并后的栈各至多 512 KiB。服务端再次脱敏并计算指纹，将时间、诊断、日志、崩溃和界面错误压缩为 gzip JSON。客户端按照实际 JSON 体积裁剪附件后再预览。

### 平台管理

下列接口均要求平台会话。未登录返回 401，普通租户返回 403。`/api/client-reports` 和 `/api/server-errors` 列表返回数组，时间戳以 Unix 秒计。`/api/reports` 使用[偏移分页](#换号申请和历史分页)。创建、手动修改、解决、撤回和删除均写审计日志。手动修改和删除成功返回 `{"ok":true}`。

| 方法 | 路径 | 用途 |
| --- | --- | --- |
| GET | `/api/error-logs/summary` | 总览和侧栏用未读数 `newReports`、`newServerErrors`。列表用未解决数 `openReports`（新和已看）、`openServerErrors` |
| POST | `/api/error-logs/seen` | 提交 `reports: [{id, version}]` 或 `errors: [{fingerprint, version}]`，可混合，共 1–200 条。仅标记版本匹配的未读记录，冲突、重复或已删除的记录跳过。返回 `versions`，按编号列出本次更新的客户端反馈新版本。不写审计日志 |
| GET | `/api/client-reports` | 用 `status, kind, tenant, device, q` 筛选。按创建时间和编号倒序，`limit` 最大 200。下一页传 `before=<createdAt>,<id>`，单独传秒数则取更早记录。含同指纹条数 `count`，省略 `payload` |
| GET | `/api/client-reports/{id}` | 含解压后的 `payload`、处理状态、管理员备注和设备验证信息 |
| GET | `/api/client-reports/{id}/download` | 以附件下载完整 JSON |
| PATCH | `/api/client-reports/{id}` | 必须传 `expectedVersion` 对照记录的 `version`，已更新或删除返回 409 `report_version`。 提交 `status` 或 `adminNote`，可同时提交。状态依次为新、已看、已解决、已忽略（`new, triaged, resolved, ignored`），撤回解决用 `triaged` |
| DELETE | `/api/client-reports/{id}` | 删除反馈。查询参数 `expectedVersion` 必填，记录已更新或删除时返回 409 `report_version` |
| GET | `/api/server-errors` | 未解决的在前，各组按最近时间倒序。支持 `state`（`open`、`new`、`triaged`、`resolved`、`all`）、`component` 和 `q`。列表与详情含 `seen` 和字符串 `version` |
| GET | `/api/server-errors/{fingerprint}` | 包含栈和最近上下文 JSON 字符串，`reopened` 为真表示复发 |
| POST | `/api/server-errors/{fingerprint}/resolve` | 标为已解决。同指纹再次出现时自动重开并恢复未读，即使两次发生在同一秒 |
| POST | `/api/server-errors/{fingerprint}/reopen` | 撤回解决，恢复为已看。查询参数 `expectedVersion` 必填 |
| DELETE | `/api/server-errors/{fingerprint}` | 删除该指纹及累计记录和已看标记 |

已看状态由管理员共享。后台在前台列表中完整显示标题或点击记录时标记已看。解决和撤回后记录留在原位，手动刷新、重新进入或更改筛选时重新排序。客户端反馈自动从 `new` 改为 `triaged` 并递增版本号。服务端错误按指纹在 `meta` 保存首次发生时间和已看的累计次数，首次发生时间不匹配的标记无效。自动标记不改变版本。解决、撤回和删除服务端错误必须在查询参数中传 `expectedVersion`，缺少或过期均返回 409 `report_version`，需刷新页面后再操作。

### 本地反馈接口

Core 提供 `get_pending_crashes`、`dismiss_crash`（`id` 或 `all:true`）、`preview_report` 和 `submit_report`，只读模式也可用。后两者接受类型、分类、标题、描述、联系方式、`includeLogs` 和 `crashIds`。桌面壳通过 `record_ui_error` 收集错误，发送前补充版本和可选附件。预览返回脱敏后的完整请求，提交时可传 `previewId`（预览的 `clientReportId`）锁定内容，预览失效须重新查看。返回 `clientReportId, anonymous, status, message`，`status` 为 `sent` 或 `queued`，发送成功另含 `id`。重试结案发出 `report_sent` 或 `report_failed`，含 `clientReportId, status, id`。自动发送由 `update_preferences` 的 `autoSendCrashReports` 控制，默认关闭。

只读模式也支持 `get_report_outbox`，返回当前目标和身份的 `{anonymous, diagnosticsAvailable, queued, recent, recoverable, used}`，`used` 是整个发件箱的占用数，`recoverable` 列出可用 `retry_crash_report` 重新发送的崩溃副本，副本保留 7 天。每项含 `clientReportId, status, at` 和可选 `id`。`delete_queued_report` 传 `{id: clientReportId}` 删除待发项。发件箱共 20 条，满时拒绝保存新项。详见[问题反馈说明](error-reporting.md)。

当 Core 不可用时，桌面壳仅以匿名身份提交用户填写的内容、壳日志、界面错误和壳采集的崩溃记录（包括壳观察到的子进程非预期退出）。桌面壳拉起的会话子进程异常退出时优先采用同一进程的运行时崩溃栈，其他后台进程的崩溃栈等 Core 恢复后处理。设备被吊销或证书过期时，新报告使用未验证身份，不附后台日志和诊断。发件箱按服务端地址和原身份范围重试，匿名报告重试时仍为匿名。

## 个人额度

只对共享授权扣量，不包括单设备租用。详细规则见[配置说明](a-mode-quota.md)。时间戳 `checkedAt`、`resetAt` 和 `nextCheckAt` 使用 Unix 秒。`resetAt=0` 代表一次性总包。个人周从北京时间周一零点开始。

| 方法 | 路径 | 权限及结果 |
|---|---|---|
| GET | `/api/budgets/eligibility` | 平台须传 `tenantId`，租户默认本人，越权返回 403。返回 `{tenantId, eligibility}`，按有效号池的账号 ID 索引，每项含 `accountId, canGrant, canSwapOut` 和可选 `code, reason`。仅预判健康和额度，实际发放仍须校验设备和授权状态 |
| GET | `/api/budgets` | 登录后返回 `{enabled, budgets}`。用户只能读本人。客户视图隐藏停用规则和内部账号标签，清空 `targetId`，仅对当前可见的单号目标附 `visibleAccountId`。平台使用 `view=customer` 时必须指定 `tenantId`。平台管理员可传 `tenantId` 过滤，另返回四档 `planSources`。已发布本地测算时还返回 `calibration` 和 `accountIds`。采用标准价估算的规则在平台视图附 `estimated: true`，不影响核对状态。平台传 `reviewId` 时，该条待核对规则附 `unmetered`，按模型、档位和原因列出未计量的 Token |
| POST | `/api/admin/budgets` | 仅平台管理员。返回 `{budget, affectedDevices, standby, message}`。单次预览不保存规则。只能为号池用户启用规则，个人独享用户返回 400，已有规则仍可停用 |
| POST | `/api/admin/budgets/calibrate` | 仅平台管理员。传入 `{accountIds}` 试算，选 1 至 128 个独立的 Plus 账号。返回 `{calibration, contributions, planSources}`，`contributions` 逐账号给出合格周样本数 `samples` 和没有贡献的 `reason`。确认发布时附 `publish=true` 和试算所得 `version`。基准未就绪或已变化时返回 409 |
| POST | `/api/admin/budgets/retry-start` | 仅平台管理员。使用 `GET /api/budgets` 的 `failedStarts` 中的 `deviceId` 和 `firstAt` 重新核准一次采集启动。仅适用于首次采集已超时且已下发的 A 授权已关闭的设备。过期或重复请求返回 409 |
| GET | `/agent/v1/usage/config` | 启用时可返回服务器 Unix 毫秒时间 `serverTimeMs` 和原设备凭据 `originReceipt`。旧服务器没有这两个字段，客户端可用响应中的 HTTP Date 校时 |
| POST | `/agent/v1/usage/batches` | `loggedMs` 按采集时段校时。同一用户重新登录后补传旧设备队列时，整批带该设备的 `originReceipt`，仍须当前设备认证。服务端核验用户、原设备、授权和事件时间，按原设备记账。共享授权的高可信事件在 5 分钟容差内超前时，`deferred` 列出暂缓入账的 EID。客户端保留原事件重试 |
| POST | `/agent/v1/usage/status` | 可带 `gaps` 和 `days`。服务端按设备保存状态和每日快照，重复发送不累加。旧客户端可省略，旧服务器忽略新增字段 |
| POST | `/api/admin/budgets/refresh-radar` | 仅平台管理员。空对象触发同步公开周估算与匹配价表，成功返回 `{ok:true}`。30 秒内重复刷新返回 429，公开来源失败返回 502，原缓存不被覆盖。周估算要求的价表与公开价表版本不同时，502 附 `code:"price_version_conflict"` 和 `details:{required, public}` |
| GET | `/agent/v1/state` | 设备会收到 `budgets` 和 `budgetCleanup`。仅在服务端允许原设备继续时附带 `budgetResumeId`。个人独享用户的 `budgets` 为空 |
| POST | `/agent/v1/budget-cleanup` | 仅相应设备。传入任务的 `id`、`grantId`、`deviceSeq` 和 `status`（`clean` 或 `conflict`）。相同结果可以重试 |

#### 用量状态中的 gaps

`reason` 可省略，取值为 `inactive`、`sync_error`、`awaiting_config`、`unconfirmed_coverage`、`previous_account`、`closing_incomplete`、`file_unreadable`、`scan_budget`、`parse_gap`、`compressed_in_window`。计数为非负整数，按本机用量库中的用户与设备隔离。

| 字段 | 口径 |
| --- | --- |
| `previous_account` | 历史托管对话的累计回复条数 |
| `unconfirmed_time` | 各次托管期间身份已确认、时间段未确认的累计回复条数 |
| `clock` | 时间异常，累计条数 |
| `format` | 已确认托管来源的格式异常，累计记录条数 |
| `unconfirmed_homes` | 本次未确认的目录数，不读取其中的会话来推算回复数 |
| `pending_upload` | 当前设备队列待传的回复条数 |

每次只统计本次托管开始后出现的时间缺口。客户端未运行、停止托管、交还账号或切换登录期间的回复不计入缺口。各类计数的单位不同，不能相加推算消耗。

#### 每日采集统计

平台管理员可用 `GET /api/admin/usage/gaps` 读取最近 35 个 UTC 自然日（含今天）的 `days`，按日期升序返回有数据的天。每一项是所有上报设备的合计。接口不返回客户、设备或对话标识。状态上报中的 `days` 采用相同格式，表示本设备的每日累计值。

| 字段 | 含义 |
| --- | --- |
| `start_ms` | 当日最早一条统计记录的 Unix 毫秒时间 |
| `matched`、`matched_tokens` | 当前托管对话的回复数和 Token 合计 |
| `previous_account`、`previous_tokens` | 历史托管对话的回复数和 Token 合计 |
| `other`、`other_tokens` | 其他旧对话的回复数和 Token 合计 |
| `unconfirmed_time`、`unconfirmed_tokens` | 当日各次托管期间可识别的时间缺口回复数和 Token 合计 |

省略的计数为零。Token 合计为输入与输出之和。旧对话占比为后两类旧对话之和除以前三类合计，条数和 Token 分开算。分母为零时占比未知。自动审查、时间缺口和估算记录不参与占比。多天合并时先汇总再计算。统计仅描述客户端观测到的样本，不能用于结算。

### 套餐计价来源

- `planSources` 逐档给出 `plan`、`source`、`reason`、`version`、`capacity`、可比的 `localMicroUsd` 和公开读数 `radar`。公开读数包括 `microUsd`、`samples`、`priceVersion`、`updatedAt` 和 `expiresAt`，时间为 Unix 秒。
- 本地已验证时，用 Plus 折算值乘以 1、10、20、50 后分别与各档公布值比较。偏差不超过 15% 用 `local`。缺样、不可比或偏差超过 15% 用 `codexradar`，直接使用该档周金额。缺少可靠来源时返回 `pending`。
- 已生效规则上的 `source` 和 `calibrationVersion` 锁定在本期，公开估算附带 `sourceAt`。`limit`、`used`、`remaining`、`extra` 在 `codexradar` 口径下是整数微美元，1 美元等于 1,000,000 微美元。管理台按 API 等价美元展示及输入补额。本地套餐使用加权单位。固定量仍为 Token。
- 预览后将 `budget.calibrationVersion` 作为 `expectedCalibration` 传入保存接口。若生效版本发生变化，返回 409 并要求重新预览。

### 处理用量异常

- 已执行的周套餐处于待核对状态时，管理员可显式设置 `reviewRemaining=true`，使用 `mode=tokens`、`period=week`、`state=enforce`、剩余 `tokens`、`extra=0`、原规则版本和必填的 `reason`。通过预览后保存。本周从核准时刻计量，历史记录保留，下周恢复原定规则。正常规则、过期请求和重复确认均不允许这样调整。
- 用量库代际变化或修订回退时，受影响规则进入 `frozen`，保留最近一次核实的累计。管理员在调整界面明确填写可用剩余额度与原因后重新核准。正常规则继续对账。

### 额度写入与预览

下面的请求预览给某用户分配每周一百万 Token 的影响。确认时将 `preview` 改为 `false`。已存在的规则必须带上读取到的 `version`。409 `budget_version` 表示版本冲突，`budget_calibration` 表示计价基准已变，`missing_baseline` 表示缺少可执行的套餐基准。刷新后重新预览。

```json
{
  "tenantId": "tenant_example",
  "scope": "pool",
  "targetId": "pool_example",
  "version": 0,
  "state": "enforce",
  "mode": "tokens",
  "period": "week",
  "tokens": 1000000,
  "extra": 0,
  "preview": true
}
```

- `scope` 为 `pool` 或 `account`。`targetId` 对应号池或共享账号 ID。每个用户、范围和目标只保留一条规则。
- `state` 支持 `observe`、`enforce`、`off`。仅 `enforce` 拦截交付。采集已关闭或无法核对时，开启执行返回 503。`extra` 表示本期补额总数，修改时须填写 `reason`。
- `mode=tokens` 支持 `once`、`day`、`week`、`month`。`mode=plan` 只支持 `week`，同时填写 `plan`（`plus`、`pro100`、`pro200` 或 `pro500`）及 `basisPoints`（2500 代表 25%）。尚无有效基准时不能执行套餐。更改周期、计量方式或档位时通过 `next` 返回下期配置。
- 规则包含 `limit`、`used`、`remaining`、`warning`、`status`。状态有 `ok`、`waiting`、`exhausted`、`pending`、`stale`、`frozen`、`off`。提醒值为 0、80、95、100。`exhaustionSeq` 区分再次确认耗尽，列表的 `unknownReason` 取规则的 `reviewReason`。等待时可读取 `waitMessage` 和 `nextCheckAt`，管理员另可见待清理、冲突和不兼容设备数。
- 设备 v2 在 `verify` 时声明 `budgetCapable`。`wipe` 原因包括 `budget_wait`、`budget_exhausted` 和 `budget_unavailable`。仅匹配当前已核验授权的 `budget_wait` 可创建等待意图，`reqId` 为规则 ID。恢复时 `verify` 和 `allocate` 必须携带同一 `budgetResumeId`，服务端按规则、周期、设备和权限再次检查。手动换号结果 `status=waiting` 表示正在等同池账号。

## 出口 IP 观测

规则见[设计](egress-ip/README.md)，参数和入口要求见[部署与维护](egress-ip/operations.md)。没有开关。没有配置入口或观测库打不开时，设备接口返回 `{"enabled":false,"retryAfterMs":600000}`，`current` 和 `history` 返回 `{"problem":"…","serverTime":"…"}`，管理台显示为异常。时间为带毫秒的 RFC 3339 UTC。完整地址只出现在下面的 `current`、`history` 和 [IP 规则与评分](#ip-规则与评分)的管理接口（含订单详情的质保证据）中，不进入 `/api/state`、用户门户和设备响应。

### 设备接口

| 方法 | 路径 | 认证与结果 |
|---|---|---|
| POST | `/api/agent/egress/session` | 使用设备原有认证。请求 `{"session":"可选，续票时传当前会话"}`，返回 `{enabled, session, renewAfterMs, retryAfterMs, entries:[{family, origin, ticket}]}`。`session` 与传入的一致时只换票、轮次继续，不一致时从第 1 轮重新开始。每台设备 10 分钟内最多 120 次，超出返回 429。没有有效构建号的旧客户端返回 426 |
| POST | `/api/agent/egress/session/end` | 同上。请求 `{"session":"…"}`。软件退出时调用，不影响其他会话 |
| POST | `/api/agent/egress/observe` | 仅主站监听，`Authorization: Bearer <观测票>`。请求只有 `{"round_seq":1}`，不接受地址、时间或设备。已落库或重复时返回 204 |
| GET | `/api/agent/egress/check` | 服务端自检专用，外部请求一律 404 |

观测票只在一个入口、一个地址族和一个会话内有效，10 分钟过期，不能读取任何内容。`observe` 的失败响应带 `code`：

| 状态 | `code` | 客户端处理 |
|---|---|---|
| 401 | `ticket` | 票无效或已过期，重新协商后补发本轮 |
| 409 | `late` | 本轮已结算，忽略 |
| 409 | `resync` | 轮次与服务器不符，开始新会话 |
| 422 | `source` | 连接没有该族的公网来源，等下一轮 |
| 429 | — | 按 `Retry-After` 等待，每票每分钟 30 次 |
| 408、503 | `unavailable` | 暂时无法写入，等下一轮 |

### 管理接口

仅平台会话。无会话返回 401，普通用户返回 403。响应均为 `Cache-Control: private, no-store`。

- **`GET /api/admin/egress/current`**：传 `tenantId`，或最多 200 个以逗号分隔的 `deviceIds`，二选一。都不传时只返回 `problem`、`entries` 和 `geo`，用于还没有设备时显示能否记录，不记入查看记录。
  - 返回 `{problem, serverTime, revision, entries, geo, devices, past}`。`revision` 和 `past`（已退出但仍有记录的设备）只在按用户查询时返回。
  - 历史记录全部清除后，`revision` 可以省略，等价于零。`past` 省略时表示没有可选的已退出设备。原选中的设备消失后，管理页清除该筛选，按一次新的查看记录审计。
  - `entries[].state` 为 `ok`、`problem`（附 `reason`）、`unknown`（尚未自检）或 `unconfigured`，`checkedAt` 为最近一次自检时间。
  - `devices[].active` 表示设备已登录且用户未暂停。
  - `devices[].families[].state` 为 `seen`（附 `ip`、`place`、`firstSeen`、`lastSeen`）、`waiting`（本轮待测）、`unknown`（附 `since`）、`stopped`、`never`（从未上报）或 `unconfigured`。`record` 对应历史中未结束的记录。早于 180 天的 `firstSeen` 和 `since` 不返回。
- **`GET /api/admin/egress/history`**：必传 `tenantId`，可选 `deviceId`、`family`（4 或 6）、`days`（1 至 180）、`limit`（默认 20，最多 100）、`cursor`。
  - 返回 `{records, next, total, totalMore, revision, from, asOf}`，按开始时间倒序。`next` 只能用于相同的查询条件。
  - 翻页固定原始查询时刻 `asOf`，同时按当前服务端时间执行 180 天的保留限制。清理时被裁剪的记录可能再次出现在后页，管理页按记录 ID 去重。
  - 记录的 `kind` 为 `address` 或 `gap`，`event` 为 `first`、`change`、`resume`（断档后恢复）、`restart`（停止后重新开始）、`gap`、`absent`（开始后从未观测到）。`startedBeforeWindow` 表示真正的开始早于查询范围，此时不返回更早的地址。
  - 混用其他用户的设备或游标返回 400，用户不存在返回 404，正在清除返回 409。从未上报的设备返回空列表。
- **`GET /api/admin/egress/views`** 返回 `{views}`。仅平台管理员可读。最近 200 条查看记录，字段同 `auditLogs`，没有配置入口时也能查看。这些记录不占用 `/api/state` 的 `auditLogs`，选中「查看出口 IP」后才请求。

前两个接口在返回数据前写入审计，写入失败则不返回数据。已打开的页面自动刷新时传 `poll=1`，按会话和目标合并为一条「自动刷新 N 次」，最长一小时写一次。翻页、换用户或换一批设备不算刷新，单独记录。

## IP 规则与评分

规则见[设计](ip-quality/README.md)。管理接口仅平台会话，不缓存，`overview`、`address`、`raw` 和预览或冲突时返回的名单会写入查看记录，记录里没有地址。

| 接口 | 说明 |
| --- | --- |
| `GET /api/admin/ip/overview` | `{serverTime, rules, resting, computers, used, quota, lookups, geo}`。`resting` 是某条规则暂时不判断的原因，`lookups` 是评分查询故障或额度提醒，额度快用完时仍可判断。`computers[]` 的 `held` 是正在停用的原因，`rules` 是命中的规则，`limited` 表示等管理员确认，`unsure` 为 `sources`、`file` 或 `crowd`，`waived` 是客户确认继续使用的时间。自动刷新传 `poll=1` |
| `GET /api/admin/ip/changes` | `tenantId`、`days`（1 至 180）。最多返回最近 500 条。`{changes, countries, line, pass, passEnds}` 中未放行时省略后两项，`continue` 事件省略的 `score` 为 0，`kind` 为 `hit`、`clear`、`pause`、`resume`、`pass`、`unpass`、`continue`、`ban` |
| `GET /api/admin/ip/address` | `ip`。`{ip, place, country, line, users, history, latest, source, at}`，`latest` 是最近一次查询的原文，`users` 最多 50 条，`history` 最多 200 条 |
| `GET /api/admin/ip/raw` | `id` 取自 `history`，返回 `{raw}`，内容是那一次的原文 |
| `POST /api/admin/ip/lookup` | `{ip}`，立即重查。只能查有电脑用过的 IP，每分钟 10 次 |
| `POST /api/admin/ip/rules/preview` | 传整份规则 `{region, countries, score, line, version}`，返回保存后会停用的 `computers`。`region` 和 `score` 为 `off`、`observe`、`pause` |
| `PUT /api/admin/ip/rules` | 同上，加 `confirm`（设备编号数组）。名单不一致返回 409 `ip_list_changed` 和最新的 `computers`，须重新确认。版本过期返回 409 `rules_changed`，须重新读取规则 |
| `POST /api/admin/ip/confirm` | `{deviceIds}`，停用因数量限制在等确认的电脑 |
| `PUT /api/admin/ip/passes/{tenant}` | `{days}`，0 为一直。`DELETE` 取消 |
| `POST /api/admin/shop/orders/{id}/cover` | 请求体 `{}`，把仍在服务期且不在质保内的订单改为按售后处理。管理端 `GET /api/admin/shop/orders/{id}` 的 `exclusion` 是证据，订单的 `excluded` 表示不在质保内 |
| `POST /api/ip/continue` | 客户本人，`{deviceId, cardId, heldAt, line, signin}`，取自 `ipPaused`。`line` 和现在的分数线不同时返回 409 `ip_changed`，0.7.2 的页面不传，分数线改动后 60 秒内也返回 409。`signin` 为真时回答的是登录前的提问，问题已经不在时返回 409 `ip_changed`。号池账号返回 403 `ip_shared`，地区停用返回 409 `ip_region`，卡或停用时间不符返回 409 `ip_changed`，找不到当前账号返回 404。停用已解除时重复确认不再记录 |
| `POST /agent/v1/ip/continue` | 设备认证，`{cardId, heldAt, line, signin}`，取自 `ipPause` 或 `ipSignin`，同上 |

- `/api/state`：客户得到 `ipPaused`，以设备编号为键，值为 `{rule, text, restart, since, canContinue, title, notice, cardId, heldAt, line}`，不含地址。`line` 是 `notice` 写的分数线。`restart` 只对 Windows 为真。`signin` 为真表示电脑没有停用，只是登录 `cardId` 之前被拒绝，设备接口放在 `ipSignin`。客户还得到 `ipQuality`，以正在上报的设备编号为键，值为 `{place, score, grade, type, low, asking, soon}`，没有的项省略，`asking` 表示评分还没查到、会查，`soon` 表示几秒内会有，不含地址。平台得到 `ipAttention`，是停用中和等确认的台数。
- `/agent/v1/state`：多出 `ip`（`place`、`score`、`grade`、`type`、`low`、`asking`、`soon`）和 `ipPause`，结构同上。`ip` 里没有的项省略，地址超过 20 秒没有新的观测时整个 `ip` 不返回。还没上号、因为地区先不下发登录的电脑也有 `ipPause`（地区规则，没有 `canContinue`），`/api/state` 相同。0.7.0 和 0.7.1 忽略它们。客户端在 `X-Accts-Features` 里声明 `ip-pause`，表示停用时会保留并停止使用本机登录。
- `/agent/v1/state` 的 `ipSignin`（0.7.3 起）：电脑没有停用，但现在登录会被拒绝的原因，结构同 `ipPause`。这台电脑 40 分钟内开始过登录，或评分的提问还在时才有这一项，现在可以登录时是 `{}`，服务器重启后照样知道。没有这一项表示不知道，或服务器是旧版，客户端不能因此去掉已显示的原因。0.7.2 忽略它。
- 停用期间，设备接口的选择账号、查看密码和验证码、开始本机登录返回 409 `ip_paused`。没有停用时，开始本机登录也会先等地区和评分的结果，最多 5 秒，不合格同样返回 409 `ip_paused`。0.7.3 起，`ip_paused` 的响应多出 `ipPause`，结构同 `ipSignin`。登录途中（带 `flow`）取资料时，地区刚变得不支持的 30 秒内返回 409 `ip_wait`，客户端隔几秒再取，地区恢复后照常返回。申请售后时，不在质保内的订单返回 409 `not_covered`。
- `/api/admin/egress/history` 的地址记录多出 `country`（按当前地区库查得的国家代码）和 `lookup`（记录结束前最后一次评分，没有时取该地址最早一次评分）。`place` 仍为观测时保存的地区。

## 商店、钱包与登录安全

设计和规则见[商店设计](shop/README.md)。金额均为整数分。错误返回 `{"error","code"}`，页面按 `code` 处理。

**错误码**　`insufficient_balance`、`price_changed`、`sold_out`、`limit_reached`、`kind_conflict`、`not_renewable`、`renewal_exists`（已经续费）、`card_changed`（补发时账号已换过）、`shop_paused`、`payment_unclear`（上一笔付款暂时无法核对，稍后重试）、`invite_invalid`、`username_taken`、`too_many_attempts`（含 `Retry-After`）、`challenge_required`、`totp_required`、`totp_setup_required`、`password_change_required`、`verify_required`。

**礼品贺卡**　`card` 的可选字段为 `cover`（默认 `moon`，另有 `birthday`、`newyear`、`thanks`、`climb`、`simple`）、`to` 和 `from`（各 12 字）、`text`（60 字，最多换行两次）。按字素计数，每项另限字数上限的 32 倍字节。每个字最多 4 个叠加符号。非空字段须有可见字符，仅接受纯文本，拒绝常见网址、四组四位横线分隔的礼品码、字母数字混合的连续 16 位礼品码和异常控制字符。校验错误 `card_cover`、`card_length`、`card_format`、`card_link` 均在扣款前返回。不传 `card` 保持无卡。

| 接口 | 说明 |
| --- | --- |
| `POST /api/auth/register` | `username`、`password`、`invite`，成功后直接登录。用礼品码注册时传 `gift`，不传 `invite`，同时兑换。回复丢了，10 分钟内用同样的内容再提交就直接登录，不占当天的注册名额。`gift_invalid` 算一次输错。用拼团链接注册时传 `team`，也不传 `invite`，只建账号不参团：`team_full`、`team_over`、`team_no_signup`（这个链接不能带新用户），`team_invalid` 算一次输错 |
| `GET /api/gift`、`POST /api/gift/look`、`POST /api/gift/cover` | 不用登录。`open`：有没有礼品码可兑换。看一个码（`code`）：`name`、`plan`、`days`、没货时 `waits`，有效贺卡另带 `card`。拆开前只看 `cover`（无卡时为空）和 `status`（`open`、`waits`、`taken`、`gone`）。输错次数和注册合计 |
| `POST /api/auth/login` | 新增可选字段 `code`（管理员两步码）、`challenge` 和 `answer`。返回 `restricted`：空、`password` 或 `totp` |
| `POST /api/auth/password` | `old`、`new`、`logoutDevices` |
| `GET /api/auth/sessions`、`POST /api/auth/sessions/end-others` | 会话和登录记录，退出其他网页，`devices` 为真时也退出电脑 |
| `POST /api/auth/verify` | 管理员重新验证，`code` 或 `key`，10 分钟有效 |
| `POST /api/auth/totp/start`、`/confirm` | 设置两步验证 |
| `POST /api/tenants/{id}/reset-password`、`/reset-totp` | 人工重置，临时密码只返回一次 |
| `GET /api/shop`、`GET/POST /api/shop/orders`、`POST /api/shop/orders/{id}/cancel｜help` | 商品（本人价格）、订单（可用 `status` 筛选）、下单（`productId`、`price`、`idem`，续费另需 `parentId`，可选 `seen`，含义见[桌面客户端的商店](#桌面客户端的商店)）。商品接口另返回 `lastOrder`、取消、申请售后（`text`）。会员对这位用户开放时，商品接口另有 `level`（`rank`、`name`、`next`、没看过的升级 `up`、三级的门槛和价格），按会员价卖的商品另有 `listPrice`（没有会员时这个人的价）、它的叫法 `listName`（普通价，有组价的人是原价，组价高于普通价的人两个都没有）和等级名 `priceName`，见[会员等级](shop/levels.md)。没开放时没有这些字段。[优惠券](shop/coupons.md)对这位用户开放时，另有 `redeem: true` 和 `coupons`（`name`、`amount`、`min`、只限的商品名 `only`、`message`、`expiresAt`、`state` 为 `open｜used｜expired｜taken｜unlisted`，还没告诉过用户的 `tell` 为 `new｜soon`），能用券的商品有 `coupons`（`id`、`off`、用它的价 `price`，最划算的在前）和 `ownName`。没开放时没有这些字段。下单可带 `coupon`，`price` 是用券后的价。用不了返回 `coupon_used｜coupon_expired｜coupon_gone｜coupon_unfit｜coupon_no_use`。这张券还在另一张没付的付款单上时先向支付通道核对，查到已付返回 `payment_arrived`，不下单。用过券的订单有 `couponOff`，下单的返回和订单列表相同。这张券已被管理员收回时另有 `couponTaken`，取消订单不会退回它。订单的 `pending` 表示续费待生效，`renewsAt` 是预计换号的时间，原订单暂停计时期间为空，`renewalId` 是原订单对应的续费单。拼团开放、这件商品能开团而且比自己的价便宜时，商品有 `team`（`price`、`need`、`hours`、设置的版本 `offer`、`base`、`baseName`）。有进行中的团时另有 `teams`，参加过的有 `hasTeams` |
| `POST /api/shop/quote` | 一件商品用一张券的价格，不下单：`productId`、`coupon`，返回 `price`（不用券）、`off`、`pay` |
| `POST /api/shop/coupons/seen` | 用户看过这些券，带 `ids` |
| `POST /api/shop/redeem/look`、`/api/shop/redeem` | 看兑换码是什么（`code`）、领取（`code`、`idem`，同一 `idem` 返回同一张）。返回 `kind`：`coupon` 另带 `coupon`；`gift` 看的时候带 `gift`（同 `/api/gift/look`，不带贺卡），领取后带 `order`，同一个人再领返回同一单。不认识的 `kind` 不要当成券。礼品码的错误：`gift_redeemed`、`gift_mine`（自己领过）、`gift_returned`、`gift_disabled`、`gift_paused`（买的人被停用）、`kind_conflict`（正在用号池）、`shop_paused`，都不计输错。`code_unknown` 才算输错，同一来源每小时 10 次（和注册的邀请码合计），每个用户每小时 10 次，超过返回 429。`code_claimed`、`code_gone`、`code_ended` 不计，没开放时也不计 |
| `POST /api/shop/level/seen` | 看过升级提示，带 `rank`。没开放、没到这一级的忽略 |
| `GET /api/wallet`、`POST /api/wallet/topups`、`GET /api/wallet/topups/{no}`、`POST …/check` | 余额与流水、充值、查询、主动核对。创建时带 `buy`（`productId`、`parentId`、`price`，可选 `seen`、`coupon`，拼团带 `team{code,offer}`，开团时 `code` 为空，`offer` 是看到的那一版）表示到账后自动下单，结果见充值单的 `purchase`，拼团的另有 `team`：团的码，还没开成时是 `new`。同一商品已有未付款的付款单时，返回原来的，或作废它再新建。刚查到已经付了就返回那一张，`status` 为 `paid` |
| `GET /api/invite` | 自己的邀请码和返利。本人和邀请码均启用、码未过期且有剩余名额时，额外返回 `shareCode`，值同 `code`。字段缺失时战报不附邀请码。 |
| `GET /api/invite` 的 `goal` | [邀请奖励](invite-progress.md)对这位用户开放时才有：各档 `steps`（`need`、`amount`、拿到了 `got`）、已计入 `counted`、预计计入时间 `soon`、已发奖励 `rewards`、最低实付 `min`、没看过的 `fresh`（`steps` 是第几档，`need`、合计 `amount`）、打码的好友 `friends`（`name`、`state`、`at`、`pending`、`paid`，最近 200 位）、现在能注册的邀请码 `code`、没有码但已有账号 `served`。`GET /api/shop` 此时可能另有 `invite`（`kind` 为 `got｜near`，`steps`、`need`、`amount`），是首页要说的一句 |
| `GET/POST /api/shop/gifts`、`POST /api/shop/gifts/{id}/return` | 买过的礼品码（没兑换的带 `code`，其他只有 `tail`），买一个送人（`productId`、`price`、`idem`、`seen.version` 都要，只用余额），退回没兑换的。没开放返回 409 `gifts_closed`。购买可选传 `card`，同一 `idem` 重试不改卡。未兑换时买家可见 `card`，不能编辑时带 `cardLocked` |
| `POST /api/shop/gifts/{id}/card` | 买家传 `{card}` 整张替换，仅限开放时未兑换、未退回、未锁定的礼品。状态不符返回 409 `card_changed` |
| `POST /api/gift/report` | 持码人传 `{code,card}`，附上看到的原文。共用输错次数限制。仅受理仍有效、含自填文字且与当前内容一致的卡，同一版本重复投诉不重复创建 |
| `POST /api/admin/shop/gifts/sold/{id}/card` | 管理员近期验证，传 `{report,action}`。仅限待处理投诉，`view` 记审计后返回贺卡，`keep` 保留，`hide` 清空文字并锁定默认卡。后台礼品码概览的 `reports` 最多返回最早 50 条待处理项，售出列表的 `report` 为待处理投诉编号，均不含正文 |
| `POST /api/team/look` | 不用登录，看一个团（`code`）：`name`、`plan`、`days`、`price`、普通价 `list`、`need`、`people`（名字的第一个字）、`endsAt`、服务器时间 `now`、`status`（`waiting`、`done`、`failed`）、时间到了但还有付款没确认时 `closing`。输错次数和注册合计 |
| `GET/POST /api/shop/teams`、`POST /api/shop/teams/look`、`POST /api/shop/teams/{id}/leave` | [拼团](shop/group-buy.md)：参加过的团；用余额开团或参团（`productId`、`price`、`idem`、`seen`，开团带看到的 `offer`，参团带 `code`）；看朋友发来的团；退出并退款（带自己的名额 `seat`）。团另有自己是否在里面 `in`、名额 `seat`、开团 `started`、退出过 `left`、拼成后的订单号 `order`、不拼团时的价 `own`、能参加时的 `deal`（`price`、`need`，和它比较的 `base`、`baseName`）。错误码：`teams_closed`、`team_gone`、`team_full`、`team_over`、`team_changed`（价格、人数或时限改过，重新确认）、`team_mine`（同一商品已在拼）、`team_no_use`（自己的价格更低）、`team_done`、`purchase_waiting`（更早到账的付款还没下单，稍候再试，没有扣款） |
| `POST /api/invite/seen` | 看过或关掉了那一句，带 `kind` 和给他看过的 `steps` |
| `GET /pay/{no}`、`GET /pay/result` | 支付跳转页和返回页 |
| `/api/payments/zpay/notify` | ZPAY 通知，成功入账后返回 `success` |
| `/api/admin/shop/…` | `settings`、`products`（`keepOldPrice`）、`orders/{id}/answer｜complete｜reissue｜cancel｜refund`、`wallets/{id}/adjust`、`entries`、`topups/{no}/refund｜refund-result`、`invites`、`groups`、`groups/{id}/members`。`reissue` 必须带要换掉的 `cardId`，重复提交不会再换一次。带 `"unused":true` 时，客户已经登录成功返回 `signed_in`，验证码刚填好返回 `code_given`，都不换。`settings` 另有 `autoReissue`、`autoReissueDaily`。订单详情的 `price` 是成交时的报价（普通价 `list`、没有会员时的价 `base`、`own`、`pay`、`kind`、`kindName`，用了券另有 `couponName`、`couponOff`），以前的订单没有。订单详情的 `refund.parts` 中 `cancelled` 是一起取消的续费 |
| `DELETE /api/admin/shop/products/{id}` | 删除商品，带读到的 `version`，商品已改过返回 `product_changed`。已经删除的（包括重复删除、旧页面再保存）返回 404 `product_deleted`。之后它不在任何商品列表里，购买返回 404，和下架相同 |
| `GET /api/admin/shop/levels` | 会员：`open`（0 不开放，1 只给内测用户，2 所有人）、`version`、`levels`（`rank`、`name`、`spent`）、`products`（`version`、普通价 `price`、三级的 `prices`、最低成交价 `floor`，0 表示没有）、`users`（`spent`、`atLeast`、`rank`）、`cheaper`（开放给内测用户 `insiders`、所有人 `all` 时，多少人的价格比没开放时低） |
| `PUT /api/admin/shop/levels`、`/levels/open`、`/levels/products/{id}`、`/levels/users/{id}` | 改等级（三级 `levels`、`version`，`keep` 让现有用户保留等级）、开放范围（`open`、`version`）、一件商品的会员价（商品的 `version`、恰好三级的 `prices`、`floor`，`levels` 是读到的会员 `version`）、手动定级（`atLeast`，0 为按累计消费，`version`）。字段都必填，缺失、`null`、多给或个数不对返回 400，清空要明确传 0。期间有人改过返回 409 `levels_changed` 或 `product_changed` |
| `GET /api/admin/shop/coupons`、`/coupons/kinds/{id}` | 优惠券：`open`、`version`、合计 `sum`（`issued`、`usable`、`used`、`expired`、减了 `off`、实付减退款 `paid`）、活动 `kinds`、单独发的 `given`（最近 200 张）、`products`、能登录的 `users`（`open` 表示对他开放）、没有最低成交价的在售商品 `unfloored`。后者列出一个活动最近 200 张的领取人 |
| `PUT /api/admin/shop/coupons/open`、`POST /coupons/kinds`、`PUT /coupons/kinds/{id}`、`POST /coupons/kinds/{id}/stop`、`POST /coupons/give`、`POST /coupons/take` | 开放范围（`open`）、新建活动（`way` 为 `code｜signup｜lapsed｜days`，`name`、`amount`、`min`、`days`，口令另需 `code`、`total`、`perUser`，到期没续另需 `after`、`again`，满天数另需 `every`）、编辑（不含 `way` 和 `code`）、停用（`take` 同时收回没用的）、发给用户（`users`、`message`、`amount`、`min`、`days`、`idem`）、收回一张（`id`）。都带读到的 `version`，期间有人改过返回 409 `coupons_changed`。适用商品必须写明 `all: true`，或 `all: false` 加 `products`。缺字段、`null` 返回 400，清空要明确传 0。同一 `idem` 重复发券不会多发，内容不同返回 409 `request_reused` |
| `GET /api/admin/shop/teams`、`GET …/teams/list` | 拼团：`open`、`version`、进行中的个数 `waiting`、每件独享商品的设置 `offers`（普通价 `list`、最低成交价 `floor`、`active`、`price`、`need`、`hours`、最多几份 `total`、已卖 `sold`、进行中占的 `held`）；团的列表，按 `status` 筛选，`before` 用上一页最后的 `seq` |
| `PUT /api/admin/shop/teams/open`、`PUT …/teams/offers/{productId}`、`POST …/teams/{id}/end` | 开放范围（`open`）、一件商品的设置（`active`、`price`、`need`、`hours`、`total` 都要写全，`total` 为 0 不限），都带 `version`，期间有人改过返回 409 `teams_changed`。结束一个团并全部退款，重复提交不会多退 |
| `GET /api/admin/shop/gifts`、`/gifts/batches/{id}`、`/gifts/sold` | 礼品码：`open`、`version`、后台生成的各批 `batches`（`readable` 是现在导出会有几个；`exported` 在还有能兑换、没导出过的码时为空）；一批里每个码的尾号和状态；客户买的，`before` 用上一页最后的 `seq`。都没有完整的码 |
| `PUT /api/admin/shop/gifts/open`、`POST …/gifts/batches`、`PUT …/gifts/batches/{id}/disabled`、`PUT …/gifts/codes/{id}/disabled` | 开放范围（`open`）、生成（`productId`、`count` 1 至 200、`note`、`idem`）、停用或启用一批或一个（`disabled`）。都带 `version`，期间有人改过返回 409 `gifts_changed`，缺字段返回 400 |
| `POST /api/admin/shop/gifts/batches/{id}/export`、`POST …/gifts/sold/{id}/return` | 导出一批里现在能兑换的（`note`、`codes`），每个码导出后 10 分钟内可重复。没有可导出的返回 409：都导出过是 `gift_exported`，都停用了是 `gift_disabled`，什么都不改。停用着没导出的，启用后仍能导出。替客户退回没兑换的码 |
| `GET /api/admin/shop/goal` | 邀请奖励：`open`、`version`、四档 `steps`、最低实付 `min`、合计 `sum` 和邀请过人的用户 `users`（最多 200 人，注册 `joined`、已计入 `counted`、待计入 `waiting`、奖励 `rewards`、返利 `rebates`、好友实付 `spent`、下一档 `next`）。没开放时 `counted` 是开放后会算的人数 |
| `PUT /api/admin/shop/goal`、`POST …/goal/try` | 保存，和预演保存会马上发多少（返回 `people`、`amount`，不改数据）。都要写全 `open`、`min`、四个 `steps`、`version`，保存另需 `due`（预演的结果）。缺字段、`null`、档数不对返回 400，不用的一档两个数都明确传 0。期间有人改过返回 409 `goal_changed`，要发的数变了返回 409 `goal_due`，都不发也不改 |
| `POST /api/admin/shop/coupons/limits` | 这样的券有多少人会因为最低成交价减不满：`amount`、`min`、`all`、`products`，可选 `users`。返回 `users` 人数和减得最少的 `user`、`product`、`off`。不改数据 |
| `GET /api/admin/alerts`、`POST /api/admin/alerts/seen` | 安全和资金告警 |

### 桌面客户端的商店

设计和规则见[在客户端里购买](shop/client.md)。以下接口都用电脑的登录（`Authorization: Bearer`），要求有效的 `X-ACCTS-Build`，拒绝带 `Origin` 的请求。401 只表示电脑的登录已失效，其他拒绝一律是 403、409 或 429。

| 接口 | 说明 |
| --- | --- |
| `POST /agent/v1/register` | `username`、`password`、`invite`、`idem` 和电脑信息（同 `/agent/v1/login`）。成功后返回和登录相同的内容。10 分钟内用同一 `idem` 和密码重复提交，给同一台电脑换发登录。次数和网页注册合计。商店没有对所有人开放时返回 `client_shop_off` |
| `GET /agent/v1/register` | 不需要登录。`open` 表示现在能不能在客户端注册 |
| `GET /agent/v1/shop` | `products`（另有 `bought`、`boughtAt`：这位用户最近 30 天买过几件、最后一次的时间）、`balance`、`orders`（使用中、排队、售后）、`payments`（在电脑上发起的充值单：未付款的，和 24 小时内到账的）、`paused`、`canTopup`、`topupMin`、`topupMax`、`codes`（能不能扫码充值）、`lastOrder`（最后一笔订单的编号，没有时为空） |
| `POST /agent/v1/shop/confirm` | `password`。返回 `proof` 和有效秒数 `seconds`。`/agent/v1/login` 和注册也返回 `proof` |
| `POST /agent/v1/shop/orders` | 用余额购买：`productId`、`price`、`parentId`、`seen`、`idem`、`proof`。返回 `order` |
| `POST /agent/v1/shop/topups` | 充值：`amount`、`idem`。返回 `payment`，已有同样金额、未付款、剩余 5 分钟以上的就返回那一张。`codes` 为真时可以带 `way: "code"`，`payment` 里就有 `byCode`、`code`（二维码内容）和 `codeSeconds`（还能显示几秒），没有 `path`；拿不到二维码时和不带一样返回 `path`。`instead` 是二维码已过期的那张单号，已经付了就返回它，状态 `paid`。旧单查不清返回 409 `payment_unclear`。最多等 25 秒。电脑不能直接付款购买，多出的字段一律拒绝 |
| `GET /agent/v1/shop/topups/{no}`、`POST …/check` | 一张付款单。停用后仍可查询 |
| `POST /agent/v1/shop/requests/{idem}/close` | 回复丢失后问结果：返回 `order` 或 `payment`，都没有就作废这个编号，返回 `ended: true`。停用后仍可使用。每台电脑 10 分钟最多作废 30 个编号，超过返回 409 `too_many_requests`，重复问同一个不算。作废的编号保留 90 天 |

- `payment` 在充值单之外另有 `path`（付款页，拼在服务器地址后面，不需要网页登录）。不能再付时没有。
- `seen` 是用户点购买时看到的：`after`（打开确认窗口时的 `lastOrder`）和 `version`（商品的 `version`）。那之后买过同一商品返回 `already_bought`，商品被改过返回 `product_changed`，价格不同先返回 `price_changed`。
- `idem` 必须是 32 位小写十六进制。网页接口的 `idem` 可以用字母、数字、`-` 和 `_`，最多 64 位。
- `GET /agent/v1/state` 增加 `shop`（这位用户可以在客户端购买，正在使用号池的没有）和 `renewOrders`（账号编号对应的可续费订单）。
- `/agent/v1/login` 的 `challenge_required` 也附带 `challenge` 和 `bits`，算出后带 `challenge`、`answer` 重新提交。
- 错误码另有 `confirm_required`（要输登录密码）、`wrong_password`、`client_shop_off`、`account_suspended`、`admin_cannot_buy`、`device_ended`、`request_ended`、`purchase_waiting`（网站上的上一笔付款已到账，正在下单）。
- 本机后台的 `shop_get` 和 `shop_buy` 在核对中或确认请求已作废时，用 `topupOnly: true` 标明原请求是单独充值。
- 商店设置 `clientShop`：0 关闭，1 只给内测用户，2 所有人。`clientCodes`：客户端扫码充值，默认关闭。
- 充值单带 `byCode: true` 的在客户端扫码付，没有付款页。

**额外验证**　`challenge_required` 附带 `challenge` 和 `bits`。求整数字符串 `answer`，使 `SHA-256(challenge + ":" + answer)` 的前 `bits` 位为 0，再连同账号密码重新提交。每题只能用一次，5 分钟内有效。

删除账号的请求新增 `orderAction`：`reissue`、`refund` 或 `none`。预览返回 `order` 时必填。`order.renewalId` 是会一起处理的续费单。

## 财务分析

仅平台管理员网页会话可用，响应为 `Cache-Control: no-store`。客户、设备和公开接口不返回财务记录。算法、补发判定和算例见[财务分析](finance.md)。

- `GET /api/admin/finance?from=2026-01-01&to=2026-01-31`。日期均为北京时间，含首尾日，截止日不晚于今天。可传 `prev`、`prevTo` 指定上一期间，默认紧邻的等长区间。返回 `from, to, total, days, missing, previous, products, inventory, unpriced, losses, issues, entries, categories, rates`。金额为整数分，`income` 含其他收入，`loss` 已减赔回，`cost` 含净货损，`profit` 为收入减总成本。`missing` 是影响本期成本的未填账号数，库存缺项单列 `unpriced`。`issues` 列待核对的补发，每条的 `choices` 给出本单可选旧号的 `id, assigned, deleted`，无分配日期时省略 `assigned`。已核对的货损行用 `match` 返回可重新选择的账号及版本，`link` 是原记录。重复货损标 `noCharge:true`，当次损失为 0。
- 同一查询加 `view=accounts` 返回 `{cards,total}`，支持 `id`、`offset`（从 0 开始，每页 50 条）和 `filter`（`missing` 本期缺项、`blank` 全部缺项、`stock` 期末库存、`direct` 直接分配，含首次交付即为管理员自用的账号，这类账号带 `selfUse: true`，没有售价）。加 `view=csv` 下载 UTF-8 CSV。
- `POST /api/admin/finance` 传 `{"items":[{"kind":"cost","account":"example","amount":0,"version":0}]}`。一次 1 至 200 条，同事务成功返回 `{"ok":true}`。版本从 0 新增，改动携带当前版本，冲突返回 409，非法输入返回 400。每次成功后重新读取。收支或赔回可传 `fin_` 加 32 位十六进制随机编号作为 `id` 防重，编辑沿用原编号。删除这些记录传原记录加 `deleted:true`。
- `cost`、`sale` 传 `account,amount`，售价仅限直接分配。账号的 `sales` 按交付顺序列出直接分配的 `ref,day,amount,version`，`sale` 兼容返回最近一次。补录或编辑时传该次分配的 `ref`，省略时只尝试最后一次交付。留空不新增，清空已有金额传 `null`，0 代表已填。
- `expense`、`income` 新增时传 `name,category,amount,day`（完整日期），可带 `note,repeat`。周期留空、`month` 或 `year`，创建后不可改。一次性收支编辑时仍传完整日期。
- 重复收支的报表行用 `id,period` 定位。月期为 `YYYY-MM`，年期为 `YYYY`。`date` 是实际入账日，`day` 是系列扣费日，月费为 `DD`，年费为 `MM-DD`。`until` 是首个不再计入的期次。
- 每次编辑重复收支只传一条，带 `id,version,kind,repeat,period,scope` 和新值。`single` 只改原期，`day` 传完整日期。`future` 从原期起替换后续规则，`series` 重设全部规则，均用系列扣费日格式。两者清除当前期的单次修改，保留其他期的单次修改和所有作废记录。按相同范围删除传 `deleted:true`。停止重复用 `scope=stop`，`period` 传首个停止期。客户端不能直接写 `rules,singles,until`。
- `rate` 传 `day,amount`，单位为基点，50 表示 0.5%。`loss` 用 `account,day,name` 登记库存货损，`match` 用 `ref,account,name` 核对补发或改原因，`ref` 来自待核对记录或原货损关联。人工核对时服务端标记 `confirmed`，可沿用原 `ref,version` 改选账号，传原记录加 `deleted:true` 撤销。重选用待核对项的当前版本。`recovery` 用 `account,day,amount,note` 登记上家赔回，累计不超过该账号已填成本。到账日已记货损的计入 `recovered`，其余从账号或号池成本中扣除。
