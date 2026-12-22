# Oliver ACCTS — 前后端 API 与前端开发契约 (v1.0)

本文档是服务端（Go）与前端（`web/`）的唯一接口契约。前端构建必须严格对齐本文档中的所有路径、字段名、枚举值和错误语义。

## 0. 全局约束

- **形态**：纯静态 HTML + CSS + 原生 ES Modules（`type="module"`），位于 `web/` 目录，由 Go `//go:embed web` 嵌入单二进制。
- **零构建 / 零外部依赖**：不使用 React/Vue/Vite/npm，不引用任何外部 CDN、字体或脚本；所有图标使用内联 SVG 或本地 SVG sprite。
- **安全头兼容**：服务端启用严格 CSP：`default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; frame-ancestors 'none'; base-uri 'none'; form-action 'self'`。
  - **严禁**任何 HTML 内联 `<script>` 或 `onclick=` 等内联事件处理器。
  - 所有 API 请求使用原生 `fetch`，同源相对路径，自动携带 HttpOnly Cookie。
  - 严禁在 `localStorage` / `sessionStorage` 中存储管理密钥、登录密码或一次性注册码。
- **JSON 约定**：
  - 所有 `POST` / `PATCH` / `DELETE`（带 body 时）使用 `Content-Type: application/json`。
  - 成功返回 HTTP `200`（或 `201`）+ JSON 对象；失败返回 `4xx/5xx` + `{"error":"中文错误提示"}`。
  - 收到 `401` 时自动切回对应登录界面并提示会话已过期。
  - 所有时间戳为 RFC3339 UTC 字符串（无值时为 `""` 或 `null`）；所有列表字段始终为数组 `[]`（不为 `null`）；所有 ID 为字符串。
- **双端入口**：
  - **用户门户**：`/`（`web/index.html` + `portal.js` / `portal.css`，租户客户自助查看配额、管理本租户设备、查看当前授权/租约、发起归还、下载客户端）。`/portal`、`/portal/` 302 跳转到 `/`。
  - **管理控制台**：`/admin/`（`web/admin/index.html` + `admin/app.js`；`/admin` 302 跳转到 `/admin/`）。登录方式：管理密钥，或 `is_admin` 账号的账号密码。
  - 共享静态资源位于根路径：`/styles.css`、`/api.js`、`/format.js`、`/favicon.svg`。
- **管理员双身份**：
  - 租户可设置 `isAdmin`（「同时具备平台管理员权限」）。该账号通过 `POST /api/auth/login`（`username + password`）登录时获得 `role: "platform"` 会话，并记录其本人 `tenantId`。
  - `POST /api/auth/login` 与 `GET /api/auth/me` 返回 `{ ok, role, tenantId, tenantName }`；平台会话下 `tenantId` 仅标识管理员本人账号（管理密钥登录时为 `""`），不限制数据范围。`GET /api/state` 的 `tenantId` / `tenantName` 同理。
  - 撤销 `isAdmin`、修改密码或暂停该租户会立即使其全部网页会话失效。
  - `POST /agent/v1/login`（桌面客户端设备登录）始终按普通租户授权，`isAdmin` 永不赋予设备任何管理权限。
- **客户端发布（公开、无需登录）**：
  - `GET /api/releases/latest`：返回 `<releases-dir>/manifest.json`（`ReleaseManifest`，见 `internal/update/manifest.go`）；未发布时 `404 {"error":"暂无可下载的客户端版本"}`。
  - `GET /downloads/latest.dmg`：下载当前 macOS 安装包（`Content-Disposition: attachment; filename="OliverACCTS-<version>.dmg"`）。
  - `GET /downloads/latest-windows-amd64` 和 `GET /downloads/latest-windows-arm64` 分别下载当前 Windows x64 和 ARM64 文件。未发布对应架构时返回 `404`。
  - `GET /downloads/<name>.dmg`、`/downloads/<name>.zip`、`/downloads/<name>.exe`、`/downloads/<name>.msi`、`/downloads/files/<sha256>.gz`、`/downloads/deltas/<id>.oad`：只读发布产物，支持 Range；拒绝隐藏文件、路径穿越与符号链接逃逸。
- **视觉与设计要求**：
  - 使用简体中文，品牌标识由深色底上的白环、蓝点（见 `assets/icon.svg` / `web/favicon.svg`）和 `Oliver ACCTS` 字标组成。
  - 专业、精致、克制的控制台美学（亮色主调，清晰的层次与留白，表格/状态徽章/进度条/模态框/抽屉体验优雅，适配桌面与移动端）。
  - **状态徽章语义清晰**：
    - 账号模式：`idle`（空闲 · 灰）、`shared`（A 模式共享 · 蓝/紫）、`leased`（B 模式独占 · 绿/青）、`needs_relogin`（需重登 · 琥珀/橙）、`lease_lost`（租约失联 · 红）。
    - 刷新权持有者：`server`（服务端托管）vs `device:<id>`（设备独占）。
    - 设备的 `online` 表示托管已连接或近 45 秒有客户端联系，`hosting` 表示托管连接已激活。`lastSeenAt` 取最近一次有效联系时间。已吊销设备始终显示「已吊销」。
  - 严禁伪造演示数据；所有视图真实绑定后端接口。

---

## 1. 认证接口（管理端与客户门户共用）

### `POST /api/auth/login`
- 平台管理员请求：`{"key": "平台管理密钥"}`（仅校验 `admin.key`）
- 租户请求：`{"username": "登录账号", "password": "登录密码"}`（租户不再支持密钥登录）
- 响应 `200`：
  ```json
  {
    "ok": true,
    "role": "platform",
    "tenantId": "",
    "tenantName": ""
  }
  ```
  - 平台管理员：`role: "platform"`, `tenantId: ""`
  - 租户管理员/客户：`role: "tenant"`, `tenantId: "t_..."`, `tenantName: "研发团队"`
  - 用户（租户）账号长期有效、没有到期日：即使没有任何号池或号池已全部过期，仍可登录门户与桌面客户端、保持设备绑定并查看历史；仅当管理员将 `status` 设为 `suspended` 时返回 `403`「该账号已被暂停，请联系管理员」。

### `POST /api/auth/logout`
- 请求：`{}`
- 响应 `200`：`{"ok": true}`

### `GET /api/auth/me`
- 响应 `200`：`{"role": "platform"|"tenant", "tenantId": "", "tenantName": ""}`
- 未登录返回 `401`。

---

## 2. 管理控制台全量快照（核心轮询接口）

### `GET /api/state`
登录态有效时返回当前权限范围内的全量视图快照。平台管理员看到全局数据；租户管理员仅看到本租户的租户信息、关联账号池/可见账号摘要、设备、授权与审计日志。

响应 `200`：
```json
{
  "role": "platform",
  "tenantId": "",
  "serverTime": "2026-12-19T15:10:00Z",
  "agentEndpoint": "https://127.0.0.1:8788",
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
      "expiresAt": "",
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
      "certFingerprint": "a1b2c3d4e5f6...",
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
> - `tenants[].expiresAt` 固定为 `""`（租户本身不再有有效期，保留字段仅为兼容）。
> - `tenants[].pools` 列出该租户绑定的全部号池（含已过期，`expired: true`），`expiresAt` 为该「租户 × 号池」的到期时间，`""` 表示永久。到期后绑定不会被删除，管理员修改日期即可续期。
> - `tenants[].poolIds` 仅包含当前**未过期**的号池 ID。
> - 租户视角下 `accounts` 只包含未过期号池内的账号，`poolIds` 只含有效号池，`atExpiresAt` 恒为 `""`（不向客户暴露内部 AT 轮换时间）；`availableUntil` 为覆盖该账号的有效号池中最晚的到期时间（任一覆盖号池为永久则为 `""`）。平台视角保留 `atExpiresAt`，`availableUntil` 为 `""`。`pools` 也只包含有效号池。
> - `grants[].endsAt` 为 `""` 表示授权没有固定到期日。`viaPool` 表示授权受号池约束，`followPoolExpiry` 表示授权跟随号池到期。手动收回、租户暂停、号池失效或额度核验失败仍可结束授权。设备展示授权期限时使用列表中的值，流式确认和下发时的 `endsAt` 可能因额度核验而提前。

---

### 独享当前账号与自动换号

`GET /api/state` 的 `tenants[]` 在管理员和本人门户视图中均包含 `userKind`（`exclusive` 或 `pool`）、`exclusiveAutoSwitch`（布尔，默认关闭）。每台电脑使用的卡在 `devices[].exclusiveCurrentId`。这张卡须属于该用户、未到期且状态为 `assigned`。首次未指定时按 `endsAt`、`id` 升序选第一张有效卡。关闭自动换号时，已选卡失效会停止下发，`devices[].exclusiveCurrentId` 省略（`GET /agent/v1/state` 则返回空字符串），用户可手动选择其他有效卡。自动换号开启且某台电脑的卡确认耗尽、暂无可信目标时返回 `devices[].exclusiveAllExhausted: true`，其他情况省略。候选卡读数未知也会导致没有可信目标。切换规则见[管理员说明](exclusive/admin.md#当前账号与自动换号)。

两个接口都使用浏览器会话和 `application/json`。门户会话按登录身份限定归属，可省略 `tenantId`，指定他人返回 403。平台管理员须额外提交 `"tenantId":"ten_xxx"`，遗漏返回 400。非独享用户返回 409。

| 方法和路径 | 门户请求示例 | 成功响应（200） |
| --- | --- | --- |
| `POST /api/exclusive/current` | `{"id":"exc_xxx","deviceId":"dev_xxx"}` | `{"ok":true,"currentId":"exc_xxx","deviceId":"dev_xxx"}` |
| `PUT /api/exclusive/auto-switch` | `{"enabled":true}` | `{"ok":true,"enabled":true}` |

缺少 `deviceId` 返回 400。卡或设备不存在、不属于指定用户或设备已失效返回 404。已到期、需重新授权、授权正在核验或续签时返回 409，原当前卡保持不变。`enabled` 必须是布尔值，开启时立即评估。更新后重新读取快照获取有效当前账号。审计动作分别为 `exclusive.current_set`、`exclusive.auto_switch_set` 和实际切换时的 `exclusive.auto_switch`。新建独享设备授权时记录 `exclusive.deliver`，只记录设备和卡 ID 等元数据。

#### 独享设备接口

设备使用现有 Bearer 凭据或客户端证书。只允许操作设备所属用户。下列写接口对无效或已撤销的设备、已停用的用户返回 403，`error` 说明原因。号池设备不返回下列扩展字段，调用写接口返回 409。请求必须为 `application/json`，上限 32 KiB，拒绝未知字段（含 `tenantId`）及尾随 JSON。缺少字段或格式不符返回 400，其他用户的卡返回 404，失效卡返回 409。

| 方法和路径 | 请求与成功响应 |
| --- | --- |
| `GET /agent/v1/state` | 独享用户增加 `userKind: "exclusive"`、`exclusiveAutoSwitch`、`exclusiveCurrentId`、`exclusiveAllExhausted` 和 `exclusiveAccounts`。用户被停用时 `exclusiveAccounts` 为 `[]`。卡片仅含 `id`、`email`、`planType`、`endsAt`、`status` 及可选的 `quota`、`quotaUpdatedAt`、`quotaError`、`isCurrent`。有活动授权时 `grant` 使用该卡的邮箱和套餐。所有设备另收到毫秒精度的 `serverTime`，客户端据此计算到期和重置时间。独享用户不返回号池额度规则，`budgets` 为空。 |
| `POST /agent/v1/exclusive/current` | 提交 `{"id":"exc_xxx"}`，只更改本设备使用的卡，成功返回 `{"ok":true}`。 |
| `POST /agent/v1/exclusive/secret` | 提交 `{"id":"exc_xxx","field":"password"}` 或 `"field":"code"`，返回 `{"value":"…"}`。两步码另含 `expiresInMs`，即本周期剩余毫秒数。卡不存在或属于其他用户返回 404，状态不是 `assigned` 返回 409。读取密码写入审计 `exclusive.password_view`。每台设备每分钟最多读取 10 次密码、60 次两步码，超出返回 429。 |
| `POST /agent/v1/exclusive/refresh` | 提交 `{"id":"exc_xxx"}`，立即核验这张卡的额度。15 秒内重复提交不会再次查询。 |
| `PUT /agent/v1/exclusive/auto-switch` | 提交 `{"enabled":true}` 或 `{"enabled":false}`，成功返回 `{"ok":true}`。 |

门户、管理员与设备复用同一选择逻辑。多设备可同时使用当前卡。服务端统一续签，按 A 共享协议发送 AT 和占位 RT。通过 `grants_updated` 通知在线设备重读列表，替换使用已有的授权切换与重新核验流程。每台设备只有一个独享授权，截止时间等于卡的截止时间。撤销时沿用共享清理流程。凭据只通过受校验的下发通道传输。

## 3. 账号接入与管理接口（仅平台管理员 `role == "platform"`）

独享账号使用单独的 [录入、授权、查额和分配接口](exclusive/admin.md#接口约定)。`GET /api/state` 可额外返回 `exclusiveAccounts` 和 `tenants[].hasExclusiveHistory`。快照的 `serverTime` 保留到毫秒，客户端应按 RFC3339 解析可选的小数秒。这些账号不计入旧 `accounts`、号池或旧授权。管理员快照含 `accountLoginFlows: true`，供控制台确认新接口可用。新旧授权入口均绑定发起管理员的当前浏览器会话。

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
- **`GET /api/accounts/login/device/{flowId}`**（旧设备客户端兼容接口，等待时仅原会话可读取设备码）
  - 响应 `200`：
    ```json
    {
      "flowId": "flow_xxx",
      "status": "pending",
      "userCode": "ABCD-EFGH",
      "verificationUrl": "https://auth.openai.com/codex/device",
      "accountId": "",
      "email": "",
      "planType": "",
      "error": ""
    }
    ```
    - `status` 枚举：`pending` | `completed` | `failed` | `cancelled`
- **`POST /api/accounts/login/device/{flowId}/cancel`**
  - 提交 `{}`，取消成功返回 `200` 和 `ok=true`。不能取消时按上述进度语义返回 409。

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

号池链接沿用同步完成，200 才表示已保存。已消费的流程返回 409，提交响应丢失时可走通用进度查询。

### 3.3 导入 `auth.json` / sub2api 凭据 JSON

只支持号池。指定 `reauthAccountId` 时限单条，并与两种交互授权共用重登互斥。批量新增逐条处理。部分成功时返回 200、`ok=false`、`imported` 和 `failed`，以 `index` 标明原条目序号。已提交项不会因后续会话失效回滚。

- **`POST /api/accounts/import`**
  - 请求：
    ```json
    {
      "label": "导入账号-01",
      "proxyUrl": "",
      "dispatchMode": "share",
      "forceRefresh": true,
      "reauthAccountId": "",
      "payload": "{ ...粘贴 auth.json 或 sub2api 导出 JSON... }"
    }
    ```
  - 响应 `200`：`{"ok": true, "imported": [{"accountId": "acc_xxx", "email": "...", "planType": "plus"}]}`

### 3.4 账号维护操作

- **`PATCH /api/accounts/{id}`**：修改标签、代理、分发模式、所属账号池
  - 请求：`{"label": "主号-01", "proxyUrl": "http://...", "dispatchMode": "share", "poolIds": ["pool_xxx"]}`
  - 响应 `200`：`{"ok": true}`
- **`POST /api/accounts/{id}/refresh`**：手动触发一次服务端刷新（仅当 `refreshOwner == "server"` 时允许）
  - 请求：`{}` -> 响应 `200`：`{"ok": true, "generation": 5, "atExpiresAt": "..."}`
- **`POST /api/accounts/{id}/check-usage`**：立即探测 `/backend-api/wham/usage` 额度
  - 请求：`{}` -> 响应 `200`：`{"ok": true, "quota": {...}}`
- **`POST /api/accounts/{id}/mark-lost`** 将失联租约账号标记为 `lease_lost`。已尝试下发的租约通知原设备补办归还。
  - 请求：`{"reason": "设备离线超时"}` -> 响应 `200`：`{"ok": true}`
- **`DELETE /api/accounts/{id}`** 保留旧版号池入口。使用中、待命或归还中返回 `409`。允许删除时会保留历史并默认请求撤销登录。
  - 响应 `200`：`{"ok": true}`

### 删除托管账号

以下接口只允许平台管理员会话。未登录返回 `401`，普通用户返回 `403`。号池账号和独享卡使用相同的内部 ID 路径。成功响应设置 `Cache-Control: no-store`。

| 接口 | 行为 |
| --- | --- |
| `GET /api/accounts/{id}/deletion` | 预览，在本地事务中演练后回滚。未知 ID 返回 `404`。已删除的 ID 返回原删除记录。 |
| `POST /api/accounts/{id}/deletion` | 确认并返回删除记录。重复请求不会再次通知、撤销或更改原决定。 |
| `GET /api/account-deletions?limit=25&offset=0&attention=0` | 返回 `records`、当前筛选的总数 `total`、全部需处理数 `attention`。按删除时间倒序，同秒按 ID 排序。每页 1 至 100 条，偏移量非负。`attention=1` 只看重试中和失败的记录。 |

预览含 `id`、`kind`（`share`、`lease`、`exclusive`）、`label`、`email`、`planType`、`mode`、`revokeAvailable`、`impactVersion` 和下列列表。按需返回 `accessExpiresAt`、`ownerId`、`serviceEndsAt`、`passwordViewedAt`。时间使用 RFC 3339。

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

## 4. 租户与账号池接口（仅平台管理员）

创建和更新用户均可提交 `userKind` 和 `exclusiveAutoSwitch`。省略类型时创建默认 `pool`，更新保留原值。独享用户可提交 `"userKind":"exclusive","exclusiveAutoSwitch":true`，不能绑定号池、固定单账号或手动签发 A/B 授权。`accessMode` 仅对号池用户生效。切回号池模式会清空当前卡和自动换号偏好。仍有未到期独享卡，或转为独享前尚有未释放的授权、有效号池绑定，均返回 409。

升级时仅在首次新增 `user_kind` 列的事务中回填。凡有独享账号归属记录（含过期）的用户均设为独享。若这些用户已恢复旧模式，原模式、账号 ID 和号池绑定先备份至 `meta` 的 `exclusive.previous_access.<用户ID>`，再解除旧绑定。已有授权仍走正常收回或归还流程。后续启动不会改写管理员手动选择的类型。

- **`POST /api/tenants`**
  - 请求：`{"name": "Acme 研发组", "username": "acme", "password": "至少 6 位", "planName": "Team Pro", "maxDevices": 10, "pools": [{"poolId": "pool_xxx", "expiresAt": "2027-01-20T15:59:59Z"}, {"poolId": "pool_yyy", "expiresAt": ""}]}`（`username` 与 `password` 必填；不设 A/B 授权数量上限）
    - `pools[].expiresAt`：该号池对该租户的到期时间，RFC3339 或 `YYYY-MM-DD`（按 UTC 当天 23:59:59），空字符串表示永久。管理控制台按浏览器本地时区取所选日期的 23:59:59 再转成 RFC3339 提交。
    - 兼容旧请求：只传 `poolIds` 时，新增号池为永久、保留号池沿用原到期时间。租户本身没有有效期，旧的 `expiresAt` 字段会被忽略。
  - 响应 `200`：`{"id": "ten_xxx"}`
- **`PATCH /api/tenants/{id}`**
  - 请求：`{"name": "...", "username": "...", "password": "留空不修改", "status": "active"|"suspended", "planName": "...", "maxDevices": 10, "pools": [{"poolId": "pool_xxx", "expiresAt": "..."}]}`
  - `pools` 会整体替换该租户的号池绑定（未出现的号池解除绑定）；`pools` 与 `poolIds` 都省略时保持绑定不变。
  - 响应 `200`：`{"ok": true}`（修改密码会立即吊销该租户全部浏览器会话；已配置的登录账号不可清空）
  - 保存后立即对账：跟随号池到期的授权同步新到期时间（续期顺延、改永久变为永久、缩短压低），自定义时长授权只会被压低到号池到期时间，并向在线设备推送新的截止时间；已无任何有效号池覆盖的授权立即收回（A 模式下发 `wipe`，B 模式进入两阶段归还 `returning`）。
- 号池到期、取消租户绑定、从号池移除账号（`PATCH /api/pools/{id}` 或 `PATCH /api/accounts/{id}` 的 `poolIds`）、删除号池（`DELETE /api/pools/{id}`）都会触发同样的对账与收回。平台管理员跨池直派的授权（`viaPool: false`）不受号池变更影响。
- **`POST /api/pools`**
  - 请求：`{"name": "Plus 共享池", "description": "...", "accountIds": ["acc_xxx"]}`
  - 响应 `200`：`{"id": "pool_xxx"}`
- **`PATCH /api/pools/{id}`**
  - 请求：`{"name": "...", "description": "...", "accountIds": ["acc_xxx"]}`
  - 响应 `200`：`{"ok": true}`
- **`DELETE /api/pools/{id}`**
  - 响应 `200`：`{"ok": true}`

---

## 5. 设备注册码与设备管理（平台 + 租户管理员）

- **`POST /api/codes`**
  - 请求：`{"tenantId": "ten_xxx", "label": "可选备注"}`（租户管理员可省略 `tenantId` 或传本租户 ID）
  - 响应 `200`：`{"code": "XXXX-XXXX-XXXX-XXXX", "expiresAt": "2026-12-19T15:20:00Z", "agentCommand": "./accts-agent -server https://... enroll -name \"我的电脑\""}`
- **`POST /api/devices/{id}/revoke`**
  - 请求：`{"reason": "员工离职"}`
  - 效果：永久吊销设备证书，立即收回该设备所有 A/B 模式授权并向在线设备推送 `revoked` 指令（清空本地托管文件并恢复备份）。
  - 响应 `200`：`{"ok": true}`

---

## 6. 授权与租约分发引擎（平台 + 租户管理员）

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
    - `kind`：`"share"`（模式 A：共享下发 AT）或 `"lease"`（模式 B：独占租约，先强刷一代再转交 RT）
    - `followPoolExpiry`：`true` 时授权跟随号池到期，忽略 `minutes`：截止时间为覆盖该账号的有效号池中最晚的到期时间，任一覆盖号池为永久则授权永久（`endsAt: ""`）；之后号池续期/缩短/改永久会自动同步。要求账号在设备所属租户的有效号池内，否则返回 `400`。
    - `minutes`：`followPoolExpiry` 为 `false`（默认）时必填，1 到 43200（30 天）；若授权受号池约束，超过号池到期时间的部分会被截断。
  - 约束：
    - A/B 模式在同一账号上互斥；`lease` 要求账号当前为 `idle` 且拥有真实 `refresh_token`。
    - 每台设备同一时刻最多持有 1 个活跃授权（避免本地 `~/.codex/auth.json` 冲突）。
    - 租户状态需为 `active`（不限制 A 共享账号并发数与租户 A/B 授权上限）。
    - 租户自助发放时账号必须位于本租户**未过期**的号池中，否则返回 `403`「该账号不在本租户的有效账号池中或所属号池已过期」。平台管理员发放给租户有效号池内的账号时同样受号池约束（`viaPool: true`）；发放给号池外账号视为跨池特批（`viaPool: false`），只能自定义时长，且不会因号池变更被收回。
  - 响应 `200`：`{"id": "grt_xxx", "status": "active", "generation": 5, "pushed": true, "endsAt": "2027-01-20T15:59:59Z", "followPoolExpiry": true}`
- **`POST /api/grants/{id}/release`**
  - 请求：`{"force": false}`
  - 行为：
    - 模式 A：立即撤销授权并推送 `wipe`；若该账号无其他活跃 A 模式授权，状态回到 `idle`。
    - 模式 B（`force: false`）：将授权置为 `returning` 并向在线设备推送 `lease_return`，等待设备回传最新 RT 并清空本地文件后收回刷新权；若设备已离线，前端可提示等待上线或使用 `force: true`（强制转为 `lease_lost` 并提醒管理员重登）。
  - 响应 `200`：`{"ok": true, "status": "revoked"|"returning"|"lease_lost"}`
- **`POST /api/grants/{id}/rotate`**（仅模式 A，可选换号调度）
  - 请求：`{"targetAccountId": ""}`（为空则自动从同一有效号池选择可用且额度充足的健康账号；已过期号池内的账号不可作为目标）
  - 新授权继承原授权的号池约束：跟随号池到期的授权对齐目标账号的号池到期时间，自定义时长授权保留原截止时间并按目标账号的号池到期时间截断。
  - 响应 `200`：`{"ok": true, "grantId": "grt_new", "accountId": "acc_new"}`

---

## 7. 客户门户专用聚合视图（`/portal/`）

客户门户复用上述 `/api/auth/*`、`/api/state`、`/api/codes`、`/api/devices/{id}/revoke`、`/api/grants`、`/api/grants/{id}/release` 接口：
- 使用租户账号密码登录后，`/api/state` 自动限定为本租户数据（`role: "tenant"`），包含：
  - 本租户套餐与配额状态（设备数上限、在线设备、A/B 模式授权数；租户本身长期有效，顶部只显示套餐名）
  - 「我的号池」：逐个列出号池名称、有效账号数与到期状态（`剩 X 天` / `至 YYYY-MM-DD` / `永久` / `已过期`）；没有有效号池时提示联系管理员开通或续期，设备、授权与记录照常显示
  - 有效号池中允许分配的账号列表（含模式、健康状态、5h/7d 额度进度条，并显示所属号池名与号池有效期；不显示内部 AT 轮换倒计时，隐藏底层代理与敏感字段）
  - 分配授权默认「跟随号池到期」，也可切换为自定义时长；生效授权中 `endsAt` 为空显示「永久」
  - 本租户所有设备（含在线状态、检测到的 Codex CLI / 新版 ChatGPT 桌面端版本、当前绑定的授权）
  - 生成一次性设备注册码 + 一键复制跨平台 Agent 注册/启动命令（macOS / Linux / Windows）
  - 快捷分配授权 / 发起归还 / 吊销设备 / 查看本租户操作日志

---

## 8. Agent mTLS 网关接口协议

`/agent/v2/stream` 从 RC2 支持在线授权变更。通过核验帧中的 `acceptChanges` 声明能力。服务端仅可向原激活连接发送不含登录内容的 `grant_changed`，包括 `connId`、`deviceId`、`tenantId`、`previousGrantId`、`grantId`、`accountId`、`mode` 与递增的 `deviceSeq`。共享授权在 15 秒内用 `verify` 和 `intent=replace` 回送匹配的新旧授权、账号、模式与序号，服务端消费一次许可并核对数据库，再按普通激活流程交付。停止和连接替换使许可作废。列表通知 `grants_updated` 仅用于刷新显示。

所有 Agent 端点仅部署在独立的 TLS 1.3 mTLS 监听端口（`ClientAuth: RequireAnyClientCert`），应用层按客户端证书 SHA-256 指纹核对设备身份与永久吊销表。

### HTTP 端点

**已关闭租约的补办归还**。以下普通归还流程只适用于开放的租约。若原租约已因删除、失联、强制收回或重新登录而关闭，且有下发尝试、确认或已暂存的归还，则允许原设备继续完成清理。`GET /agent/v1/lease/return/receipt?grantId=...` 在等待时返回 `returning`，收到 `wiped=true` 和正代际后返回 `returned`。可附 `generation` 查询指定代际的回执。阶段一可只传原授权 ID、账号 ID 和代际。服务端忽略旧客户端附带的凭据，不恢复账号或刷新权。原关闭时间与原因保留，补办时间单独记录。设备身份和租户归属仍须匹配。

- **`POST /agent/v1/register`**：使用一次性注册码绑定设备 Ed25519 证书指纹（已被吊销的证书指纹永久禁止重新注册）。
- **`GET /agent/v1/state`**：核对设备状态与当前活跃授权。成功查询会更新门户设备在线时间，不延长独占授权（401 表示确认吊销/未注册，403 表示证书无效或过期）。可选请求头 `X-ACCTS-Local-State` 仅允许 `installed`、`clean`、`switching`、`cleanup`、`conflict`、`unconfirmed`。门户设备的 `localState` 另可为 `stopped_cleanup`，表示派发停用且本机仍待清理。上报不改变授权，过期后不用于推断本机已清理。
- **`POST /agent/v1/lease/return/upload`**（两阶段归还 · 阶段 1）：
  - 请求：`{"grantId":"...","accountId":"...","generation":5,"accessToken":"...","refreshToken":"...","idToken":"...","chatgptAccountId":"...","atExpiresAt":"..."}`
  - 行为：严格校验 `grantId`、`accountId`、`deviceId`、JWT `chatgpt_account_id`/`chatgpt_user_id`；将最新 RT 持久化入库并将 grant 维持在 `returning`（**不释放 `refresh_owner`**）。响应 `200`：`{"ok":true,"generation":5}`。
- **`POST /agent/v1/lease/return/confirm`**（两阶段归还 · 阶段 2）：
  - 请求：`{"grantId":"...","accountId":"...","generation":5,"wiped":true,"restoredBackup":true}`
  - 行为：仅当 `wiped == true` 且阶段 1 凭据已安全入库时，才将 `refresh_owner` 收回 `server` 并把账号恢复为 `idle`（Mode A 共享授权调用此接口则直接撤销授权）。响应 `200`：`{"ok":true,"status":"returned"}`。
- **`POST /agent/v1/cert/renew`**（证书到期前续期）：
  - 请求：`{"newCertPem":"-----BEGIN CERTIFICATE-----..."}`
  - 行为：使用当前仍有效的旧 mTLS 证书完成鉴权后，将设备指纹原子切换为新证书指纹，并将旧指纹加入已替换/吊销记录。响应 `200`：`{"ok":true,"fingerprint":"..."}`。

### WebSocket 双向流 (`GET /agent/v1/stream`)
- **自定义关闭码**：
  - `4001` (`CloseCodeDeviceRevoked`)：设备在数据库确认已吊销（仅 `ErrNotFound`）。
  - `4002` (`CloseCodeCertExpired`)：客户端证书过期，Agent 不执行本地清除。
  - `4003` (`CloseCodeReplaced`)：同设备建立新连接取代旧连接。
  - `4004` (`CloseCodeServerClosing`)：服务端优雅停机。
- **重连防回滚**：
  - Mode B 仅在首次送达（`last_ack_generation == 0`）推送 `token_push`；后续重连推送 `grant_state`（含 `generation`、`status`、`chatgptAccountId`），避免旧备份覆盖本地更新一代 RT。
  - 服务端成功落盘 `rt_upload` 后返回 `upload_ack`（`ok: true`）；Agent 收到确认后才清空持久化待上传队列。
  - 服务端发起 `lease_return` 后，Agent 先发 `return_upload` 等服务端返回 `return_uploaded` (`ok: true`)，本地幂等清理成功后再发 `return_ack` (`wiped: true`) 完成刷新权交回。

---

## 客户端发布与应用内增量更新

1. **构建**：macOS：`APP_VERSION=1.3.0 APP_BUILD=130 BUILD_DMG=1 clients/desktop/scripts/build-macos.sh`（产出 `dist/OliverACCTS.app` 与 `dist/OliverACCTS.dmg`）；Windows：`clients/desktop/scripts/build-windows.sh`。
2. **生成发布目录**：
   ```sh
   go run ./cmd/accts-release -app dist/OliverACCTS.app -dmg dist/OliverACCTS.dmg \
     -version 1.3.0 -build 130 -notes "界面重设计，支持应用内增量更新" \
     -out dist/release -prev-dir /path/with/<oldVersion>/OliverACCTS.app
   ```
   可按需追加 `-win-amd64 dist/x64.zip` 和 `-win-arm64 dist/arm64.exe`，两者均支持 ZIP、EXE 和 MSI。发布工具将文件保存为 `OliverACCTS-<version>-windows-<arch>.<ext>`，并将文件名、下载地址、SHA-256 和字节数写入清单的 `windows.amd64` 或 `windows.arm64`。不指定 Windows 文件时，清单省略 `windows`。

   输出 `manifest.json`、`OliverACCTS-<version>.dmg`、`files/<sha256>.gz`（每个文件）与 `deltas/<from>-<to>-<hash>.oad`（仅当补丁 < 全量 gz 的 85%）。
3. **发布**：将输出目录同步到服务端 `-releases-dir`（默认 `<data>/releases`），`manifest.json` 最后替换。
4. **客户端 IPC**（`accts-agent serve-local`）：
   - `check_update {appPath, currentVersion, currentBuild}` → `UpdateCheckResult`（未登录也可用）。Windows 提供同源的 `downloadUrl` 和 `downloadBytes`，`canSelfUpdate=false`，请下载后手动更新。ARM64 客户端优先使用 ARM64 文件，缺少时使用 x64 文件。macOS 在 `/Volumes/`、App Translocation 或目录不可写时 `canSelfUpdate=false` 并给出 `blockReason`。
   - `apply_update {appPath, currentVersion, currentBuild, hostPid}` 仅用于 macOS，逐文件选择「本地复用 / OAD1 增量 / 全量 gz」，全部 SHA-256 校验后写入 `<parent>/.OliverACCTS.app.staging-<pid>`；执行与 `prepare_shutdown` 相同的退出准备（B 模式租约先落盘 `offline-park.json`）；启动独立会话的 `/bin/sh` 交换程序（路径仅以位置参数传入），待应用退出后原子替换、清除隔离属性并重新打开，失败自动回滚。进度通过 `update_progress` 事件推送。

## 问题反馈与报错日志

### 提交反馈

`POST /agent/v1/reports` 接受 UTF-8 JSON。已登录设备使用现有 Bearer 或 mTLS 认证，租户和设备由服务端确定。未登录时通过主域名无凭证提交，专用 mTLS 监听端口仍要求客户端证书。带无效凭证的请求按认证错误返回，不自动降级。Agent 路由拒绝带 Origin 的请求。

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

下列接口均要求平台会话。未登录返回 401，普通租户返回 403。列表返回数组，时间戳以 Unix 秒计。创建、修改、处理和删除均写审计日志。修改和删除成功返回 `{"ok":true}`。

| 方法 | 路径 | 用途 |
| --- | --- | --- |
| GET | `/api/error-logs/summary` | 返回 `newReports` 和 `openServerErrors` |
| GET | `/api/client-reports` | 用 `status, kind, tenant, device, q` 筛选。按创建时间和编号倒序，`limit` 最大 200。下一页传 `before=<createdAt>,<id>`，单独传秒数则取更早记录。含同指纹条数 `count`，省略 `payload` |
| GET | `/api/client-reports/{id}` | 含解压后的 `payload`、处理状态、管理员备注和设备验证信息 |
| GET | `/api/client-reports/{id}/download` | 以附件下载完整 JSON |
| PATCH | `/api/client-reports/{id}` | 提交 `status` 或 `adminNote`，可同时提交。状态为 `new, triaged, resolved, ignored` |
| DELETE | `/api/client-reports/{id}` | 删除反馈 |
| GET | `/api/server-errors` | 按最近时间倒序，支持 `state=open|resolved|all`、`component` 和 `q` |
| GET | `/api/server-errors/{fingerprint}` | 包含栈和最近上下文 JSON 字符串，`reopened` 为真表示复发 |
| POST | `/api/server-errors/{fingerprint}/resolve` | 标记已处理，同指纹再次出现会自动重开 |
| DELETE | `/api/server-errors/{fingerprint}` | 删除该指纹及累计记录 |

### 本地反馈接口

Core 提供 `get_pending_crashes`、`dismiss_crash`（`id` 或 `all:true`）、`preview_report` 和 `submit_report`，只读模式也可用。后两者接受类型、分类、标题、描述、联系方式、`includeLogs` 和 `crashIds`。桌面壳通过 `record_ui_error` 收集错误，发送前补充版本和可选附件。预览返回脱敏后的完整请求，提交时可传 `previewId`（预览的 `clientReportId`）锁定内容，预览失效须重新查看。返回 `status=sent|queued`、`message` 及发送成功时的 `id`。重试成功发出 `report_sent` 事件。自动发送由 `update_preferences` 的 `autoSendCrashReports` 控制，默认关闭。

当 Core 不可用时，桌面壳仅以匿名身份提交用户填写的内容、壳日志、界面错误和壳采集的崩溃记录（包括壳观察到的子进程非预期退出）。桌面壳拉起的会话子进程异常退出时优先采用同一进程的运行时崩溃栈，其他后台进程的崩溃栈等 Core 恢复后处理。设备被吊销或证书过期时，新报告使用未验证身份，不附后台日志和诊断。发件箱按服务端地址和原身份范围重试，匿名报告重试时仍为匿名。

## A 模式个人额度

详细规则见[配置说明](a-mode-quota.md)。时间戳 `checkedAt`、`resetAt` 和 `nextCheckAt` 使用 Unix 秒。`resetAt=0` 代表一次性总包。个人周从北京时间周一零点开始。

| 方法 | 路径 | 权限及结果 |
|---|---|---|
| GET | `/api/budgets` | 登录后返回 `{enabled, budgets}`。用户只能读本人，隐藏停用规则、目标 ID 和账号标签。平台管理员可传 `tenantId` 过滤，另返回四档 `planSources`。已发布本地测算时还返回 `calibration` 和 `accountIds` |
| POST | `/api/admin/budgets` | 仅平台管理员。返回 `{budget, affectedDevices, standby, message}`。单次预览不保存规则。只能为号池用户启用规则，个人独享用户返回 400，已有规则仍可停用 |
| POST | `/api/admin/budgets/calibrate` | 仅平台管理员。传入 `{accountIds}` 试算，选 1 至 128 个独立的 Plus 账号。返回 `{calibration, planSources}`。确认发布时附 `publish=true` 和试算所得 `version`。基准未就绪或已变化时返回 409 |
| POST | `/api/admin/budgets/retry-start` | 仅平台管理员。使用 `GET /api/budgets` 的 `failedStarts` 中的 `deviceId` 和 `firstAt` 重新核准一次采集启动。仅适用于首次采集已超时且已下发的 A 授权已关闭的设备。过期或重复请求返回 409 |
| POST | `/agent/v1/usage/batches` | 设备的 A 模式高可信事件时间超前且在 5 分钟容差内时，响应中的 `deferred` 列出暂缓入账的 EID。客户端保留原事件并在后续批次重试 |
| POST | `/api/admin/budgets/refresh-radar` | 仅平台管理员。空对象触发同步公开周估算与匹配价表，成功返回 `{ok:true}`。30 秒内重复刷新返回 429，公开来源失败返回 502，原缓存不被覆盖 |
| GET | `/agent/v1/state` | 设备会收到 `budgets` 和 `budgetCleanup`。仅在服务端允许原设备继续时附带 `budgetResumeId`。个人独享用户的 `budgets` 为空 |
| POST | `/agent/v1/budget-cleanup` | 仅相应设备。传入任务的 `id`、`grantId`、`deviceSeq` 和 `status`（`clean` 或 `conflict`）。相同结果可以重试 |

### 套餐计价来源

- `planSources` 逐档给出 `plan`、`source`、`reason`、`version`、`capacity`、可比的 `localMicroUsd` 和公开读数 `radar`。公开读数包括 `microUsd`、`samples`、`priceVersion`、`updatedAt` 和 `expiresAt`，时间为 Unix 秒。
- 本地已验证时，用 Plus 折算值乘以 1、10、20、50 后分别与各档公布值比较。偏差不超过 15% 用 `local`。缺样、不可比或偏差超过 15% 用 `codexradar`，直接使用该档周金额。缺少可靠来源时返回 `pending`。
- 已生效规则上的 `source` 和 `calibrationVersion` 锁定在本期，公开估算附带 `sourceAt`。`limit`、`used`、`remaining`、`extra` 在 `codexradar` 口径下是整数微美元，1 美元等于 1,000,000 微美元。管理台按 API 等价美元展示及输入补额。本地套餐使用加权单位。固定量仍为 Token。
- 预览后将 `budget.calibrationVersion` 作为 `expectedCalibration` 传入保存接口。若生效版本发生变化，返回 409 并要求重新预览。

### 处理用量异常

- 已执行的周套餐处于待核对状态时，管理员可显式设置 `reviewRemaining=true`，使用 `mode=tokens`、`period=week`、`state=enforce`、剩余 `tokens`、`extra=0`、原规则版本和必填的 `reason`。通过预览后保存。本周从核准时刻计量，历史记录保留，下周恢复原定规则。正常规则、过期请求和重复确认均不允许这样调整。
- 用量库代际变化或修订回退时，受影响规则进入 `frozen`，保留最近一次核实的累计。管理员在调整界面明确填写可用剩余额度与原因后重新核准。正常规则继续对账。

### 额度写入与预览

下面的请求预览给某用户分配每周一百万 Token 的影响。确认时将 `preview` 改为 `false`。已存在的规则必须带上读取到的 `version`。并发编辑和跨周期版本冲突返回 409，需刷新并重新预览。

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

- `scope` 为 `pool` 或 `account`。`targetId` 对应号池或 A 账号 ID。每个用户、范围和目标只保留一条规则。
- `state` 支持 `observe`、`enforce`、`off`。仅 `enforce` 拦截交付。采集已关闭或无法核对时，开启执行返回 503。`extra` 表示本期补额总数，修改时须填写 `reason`。
- `mode=tokens` 支持 `once`、`day`、`week`、`month`。`mode=plan` 只支持 `week`，同时填写 `plan`（`plus`、`pro100`、`pro200` 或 `pro500`）及 `basisPoints`（2500 代表 25%）。尚无有效基准时不能执行套餐。更改周期、计量方式或档位时通过 `next` 返回下期配置。
- 规则包含 `limit`、`used`、`remaining`、`warning`、`status`。状态有 `ok`、`waiting`、`exhausted`、`pending`、`stale`、`frozen`、`off`。提醒值为 0、80、95、100。等待时可读取 `waitMessage` 和 `nextCheckAt`，管理员另可见待清理、冲突和不兼容设备数。
- 设备 v2 在 `verify` 时声明 `budgetCapable`。`wipe` 原因包括 `budget_wait`、`budget_exhausted` 和 `budget_unavailable`。仅匹配当前已核验授权的 `budget_wait` 可创建等待意图，`reqId` 为规则 ID。恢复时 `verify` 和 `allocate` 必须携带同一 `budgetResumeId`，服务端按规则、周期、设备和权限再次检查。手动换号结果 `status=waiting` 表示正在等同池账号。

## 出口 IP 观测

规则见[设计](egress-ip/README.md)，参数和入口要求见[部署与维护](egress-ip/operations.md)。未启用时，设备接口返回 `{"enabled":false,"retryAfterMs":600000}`，管理接口返回 `{"enabled":false,"serverTime":"…"}`。时间为带毫秒的 RFC 3339 UTC。完整地址只出现在下面的 `current` 和 `history` 中，不进入 `/api/state`、用户门户和设备响应。

### 设备接口

| 方法 | 路径 | 认证与结果 |
|---|---|---|
| POST | `/api/agent/egress/session` | 主站和 mTLS 网关，使用设备原有认证。请求 `{"session":"可选，续票时传当前会话"}`，返回 `{enabled, session, renewAfterMs, retryAfterMs, entries:[{family, origin, ticket}]}`。`session` 与传入的一致时只换票、轮次继续，不一致时从第 1 轮重新开始。每台设备 10 分钟内最多 120 次，超出返回 429 |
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

- **`GET /api/admin/egress/current`**：传 `tenantId`，或最多 200 个以逗号分隔的 `deviceIds`，二选一。
  - 返回 `{enabled, problem, serverTime, revision, entries, geo, devices, past}`。`revision` 和 `past`（已退出但仍有记录的设备）只在按用户查询时返回。
  - 历史记录全部清除后，`revision` 可以省略，等价于零。`past` 省略时表示没有可选的已退出设备。原选中的设备消失后，管理页清除该筛选，按一次新的查看记录审计。
  - `entries[].state` 为 `ok`、`problem`（附 `reason`）、`unknown`（尚未自检）或 `unconfigured`，`checkedAt` 为最近一次自检时间。
  - `devices[].active` 表示设备已登录且用户未暂停。
  - `devices[].families[].state` 为 `seen`（附 `ip`、`place`、`firstSeen`、`lastSeen`）、`waiting`（本轮待测）、`unknown`（附 `since`）、`stopped`、`never`（从未上报）或 `unconfigured`。`record` 对应历史中未结束的记录。早于 180 天的 `firstSeen` 和 `since` 不返回。
- **`GET /api/admin/egress/history`**：必传 `tenantId`，可选 `deviceId`、`family`（4 或 6）、`days`（1 至 180）、`limit`（默认 20，最多 100）、`cursor`。
  - 返回 `{enabled, records, next, total, totalMore, revision, from, asOf}`，按开始时间倒序。`next` 只能用于相同的查询条件。
  - 翻页固定原始查询时刻 `asOf`，同时按当前服务端时间执行 180 天的保留限制。清理时被裁剪的记录可能再次出现在后页，管理页按记录 ID 去重。
  - 记录的 `kind` 为 `address` 或 `gap`，`event` 为 `first`、`change`、`resume`（断档后恢复）、`restart`（停止后重新开始）、`gap`、`absent`（开始后从未观测到）。`startedBeforeWindow` 表示真正的开始早于查询范围，此时不返回更早的地址。
  - 混用其他用户的设备或游标返回 400，用户不存在返回 404，正在清除返回 409。从未上报的设备返回空列表。
- **`GET /api/admin/egress/views`** 返回 `{enabled, views}`。仅平台管理员可读。即使观测已停用，仍可查看最近 200 条查看记录，字段同 `auditLogs`。这些记录不占用 `/api/state` 的 `auditLogs`。观测未启用且没有查看记录时，管理台隐藏此入口。
  打开普通审计页时用 `?summary=1`，只返回 `{enabled, hasViews}`。选中「出口 IP 查看记录」后再请求明细。

前两个接口在返回数据前写入审计，写入失败则不返回数据。已打开的页面自动刷新时传 `poll=1`，按会话和目标合并为一条「自动刷新 N 次」，最长一小时写一次。翻页、换用户或换一批设备不算刷新，单独记录。

## 商店、钱包与登录安全

设计和规则见[商店设计](shop/README.md)。金额均为整数分。错误返回 `{"error","code"}`，页面按 `code` 处理。

**错误码**　`insufficient_balance`、`price_changed`、`sold_out`、`limit_reached`、`kind_conflict`、`not_renewable`、`shop_paused`、`invite_invalid`、`username_taken`、`too_many_attempts`（含 `Retry-After`）、`challenge_required`、`totp_required`、`totp_setup_required`、`password_change_required`、`verify_required`。

| 接口 | 说明 |
| --- | --- |
| `POST /api/auth/register` | `username`、`password`、`invite`，成功后直接登录 |
| `POST /api/auth/login` | 新增可选字段 `code`（管理员两步码）、`challenge` 和 `answer`。返回 `restricted`：空、`password` 或 `totp` |
| `POST /api/auth/password` | `old`、`new`、`logoutDevices` |
| `GET /api/auth/sessions`、`POST /api/auth/sessions/end-others` | 会话和登录记录，退出其他网页，`devices` 为真时也退出电脑 |
| `POST /api/auth/verify` | 管理员重新验证，`code` 或 `key`，10 分钟有效 |
| `POST /api/auth/totp/start`、`/confirm` | 设置两步验证 |
| `POST /api/tenants/{id}/reset-password`、`/reset-totp` | 人工重置，临时密码只返回一次 |
| `GET /api/shop`、`GET/POST /api/shop/orders`、`POST /api/shop/orders/{id}/cancel` | 商品（本人价格）、订单、下单（`productId`、`price`、`idem`，续费另需 `parentId`）、取消 |
| `GET /api/wallet`、`POST /api/wallet/topups`、`GET /api/wallet/topups/{no}`、`POST …/check` | 余额与流水、充值、查询、主动核对 |
| `GET /api/invite` | 自己的邀请码和返利 |
| `GET /pay/{no}`、`GET /pay/result` | 支付跳转页和返回页 |
| `/api/payments/zpay/notify` | ZPAY 通知，成功入账后返回 `success` |
| `/api/admin/shop/…` | `settings`、`products`（`keepOldPrice`）、`orders/{id}/complete｜reissue｜cancel｜refund`、`wallets/{id}/adjust`、`entries`、`topups/{no}/refund｜refund-result`、`invites`、`groups`、`groups/{id}/members` |
| `GET /api/admin/alerts`、`POST /api/admin/alerts/seen` | 安全和资金告警 |

**额外验证**　`challenge_required` 附带 `challenge` 和 `bits`。求整数字符串 `answer`，使 `SHA-256(challenge + ":" + answer)` 的前 `bits` 位为 0，再连同账号密码重新提交。每题只能用一次，5 分钟内有效。

删除账号的请求新增 `orderAction`：`reissue`、`refund` 或 `none`。预览返回 `order` 时必填。
