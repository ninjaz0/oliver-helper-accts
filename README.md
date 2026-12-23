<img src="assets/icon.svg" width="56" height="56" alt="Oliver ACCTS">

# Oliver ACCTS

Go 全栈的 ChatGPT / Codex 登录态分发系统（服务端 Control Plane + 跨平台常驻客户端 Agent + 内嵌管理控制台与客户自助门户）。

## 个人额度

在管理台「个人额度」里给用户设置单账号或号池上限，只对共享账号有效。托管号池的个人余额跨设备和换号累计。可按固定 Token 或套餐比例分配。套餐逐档对比本地 Plus 测算与 CodexRadar 的周估算，样本不足或偏差超过 15% 时采用该档公开值。详见[配置、换号及测算说明](docs/a-mode-quota.md)和[接口约定](docs/api.md#个人额度)。

## 个人独享账号

管理员在后台录入并授权 ChatGPT Plus 或 Pro 账号，核验额度后勾选确认，分配给个人独享用户。服务期限从录入成功起算且不可更改，分配后归属不可撤回。服务端统一续签，真实 RT 不离开服务器。用户在桌面端查看密码、两步码、额度和有效期，一键上号，每台电脑可以使用不同的账号，并可开启额度用完自动换号。详见[管理员操作说明](docs/exclusive/admin.md)和[验证记录](docs/exclusive/verification.md)。

也可以改为在用户的电脑上登录：管理员只录入资料，用户第一次一键上号时由客户端自动完成登录，之后由这台电脑续签和查额度，服务器只留加密备份。默认关闭，可以先开给内测用户。详见[设计](docs/exclusive-login/README.md)和[验证记录](docs/exclusive-login/verification.md)。

## 出口 IP 观测

平台管理员可在设备列表看到每台设备当前的公网 IP 和估算地区，并按用户查看近 180 天的换址和断档。地址由 ACCTS 自己的入口观测，每 5 秒一次，不访问第三方，也不影响派发和托管。没有开关，用户登录期间一直记录。首版只观测 IPv4，部署时需要在反向代理加一行配置。详见[设计](docs/egress-ip/README.md)、[部署与维护](docs/egress-ip/operations.md)和[验收记录](docs/egress-ip/verification.md)。

## 从平台删除托管账号

管理员可在「账号管理」里选中号池账号或独享卡，预览影响后确认删除。在用、待命、归还中、未到期的记录都能处理。删除会关闭该账号的授权、解除绑定并保留历史。当前版本不会自动分配替代账号。默认请求撤销平台保存的登录，可以在确认前取消勾选。

在「账号管理 → 已删除」查看上游处理结果与设备回执。旧版租约可在关闭后补办归还。详见[实际行为和验证范围](docs/account-deletion/verification.md)与[管理接口](docs/api.md#删除托管账号)。

## 核心设计原则

- **单刷新权持有者（Single Refresh Owner）**：每个托管账号（按真实 RT HMAC 指纹与上游账号身份去重）在任意时刻只有一个刷新权持有者，避免 ChatGPT 一次性 `refresh_token` 被并发刷新导致 `refresh_token_reused` 吊销：
  - **共享**：服务端在 AT 到期前集中续签并实时推送给所有在线设备。客户端 `~/.codex/auth.json` 中仅写入占位 RT（`accts_managed_at_only_do_not_refresh`），绝不下发真实 RT。
  - **单设备租用**：下发和续签与共享相同，同一时间只给一台设备。停止使用、换号或退出登录后账号立即空出，设备离线不影响账号。
  - **旧租约**：0.7 之前发出的租约把真实 RT 交给了设备。这些租约继续由设备续签并回传备份，按两阶段流程归还，不再新发。
- **模式互斥**：每个账号只能选共享或单设备租用，要先收回授权才能切换。单台设备同一时刻最多持有 1 个活跃/归还中授权（数据库层部分唯一索引约束）。
- **[添加与重新授权账号](docs/account-authorization/README.md)** 支持授权链接（默认，手动打开并回填完整 1455 地址）或设备码。独享账号沿用原资料与有效期，号池另可导入 `auth.json` / sub2api JSON，支持强制刷新和去重。管理员登出会使尚未保存的授权失效。
- **安全与个人凭据保护**：
  - AES-256-GCM 凭据保险库（AAD 绑定 `account_id`，启动强制主密钥一致性自检，已有数据库时严禁静默生成新密钥）。
  - 控制面支持 TLS 1.3。设备用账号密码登录后得到自己的登录凭证，吊销后立即失效。
  - 崩溃安全的个人凭据暂存与幂等恢复：无有效 `oliver-accts` marker 或 `grantId`/账号身份不匹配时严禁删除用户原有 `auth.json`，首次备份后绝不覆写，归还或 `wipe` 时无损恢复。

## 编译

```sh
# 服务端（已内嵌 web/ 管理控制台与客户门户，写入版本和提交号）
cmd/accts-server/build.sh
```

桌面客户端见[桌面客户端](#桌面客户端)。`accts-agent` 是 Mac 应用内置的后台程序，随应用一起构建，不单独使用。

## 快速开始

### 1. 启动服务端 Control Plane

```sh
./bin/accts-server -listen 127.0.0.1:8787 -data data
```

- 首次运行会自动创建 `0700` 私有目录 `data/`，并生成：
  - `data/admin.key`：平台管理密钥（`0600`，也可通过环境变量 `ACCTS_ADMIN_KEY` 指定）。
  - `data/master.key`：AES-256-GCM Token 保险库主密钥（`0600`，也可通过环境变量 `ACCTS_MASTER_KEY` 提供）。**注意**：已有 `data/accts.db` 时若缺失或错配主密钥，服务将直接拒绝启动以防数据损坏。
- 浏览器访问：
  - **用户门户**：`http://127.0.0.1:8787/`
  - **管理控制台**：`http://127.0.0.1:8787/admin/`（管理密钥，或勾选「同时具备平台管理员权限」的账号密码登录；管理员在 `/` 登录后自动进入控制台）
- 客户端安装包由 `accts-release` 生成。将不可变文件同步到 `data/releases/` 或 `-releases-dir` 指定的目录，最后原子替换 `manifest.json`。保留旧文件，已打开的下载链接仍可使用。Windows 和缺少有效团队签名的 macOS 客户端需手动更新。详见[客户端发布与应用内增量更新](docs/api.md#客户端发布与应用内增量更新)。

#### 自部署

- 主站 `-listen` 提供网页、API、下载以及桌面端的 HTTPS/WSS 连接。非回环监听必须同时指定 `-cert` 和 `-key`。由反向代理终止 HTTPS 时，可让主站只监听回环 HTTP，启用 `-trust-proxy`，限制后端仅代理可达。代理应支持 WebSocket 升级，覆盖 `X-Forwarded-Proto`，正确设置客户端 IP 转发头。
- `-agent-listen` 和 `-agent-public-url` 从 0.7.0 起不再起作用，可以从启动参数里去掉。留着不影响启动。
- `GET /healthz` 的 HTTP 状态反映主库是否可用。监控用量采集时还应检查 `usageEnabled`、`usageHealthy` 和 `usageError`。

### 2. 在客户端电脑登录

安装桌面客户端，用账号和密码登录。0.7.0 起没有命令行版，用它登记的设备升级后标为已停用。

## 测试与验证

```sh
go vet ./...
go test -race -count=1 ./...
```

## 桌面客户端

`clients/desktop/` 是基于 Wails v3 的 macOS / Windows 桌面客户端（独立 Go 模块），macOS 上可在关闭界面后由后台服务继续托管。

自部署在构建前设置 `ACCTS_SERVER_URL` 为主站 HTTPS 地址。未设置时使用 `https://accts.nevas.dev`，显式设为空字符串则需要在首次登录前指定站点。macOS 脚本同时注入应用和内置 Agent。

```sh
# macOS（universal .app，可选 DMG）
BUILD_DMG=1 clients/desktop/scripts/build-macos.sh
# Windows（x64 / ARM64）
clients/desktop/scripts/build-windows.sh
# 桌面模块测试
(cd clients/desktop && go vet ./... && go test -race -count=1 ./...)
```

相关文档：[系统架构设计](docs/design.md) · [前后端接口契约](docs/api.md) · [桌面客户端设计](docs/desktop-client-design.md) · [桌面界面设计](docs/desktop-ui-design.md) · [后台生命周期](docs/agent-lifecycle.md) · [新版桌面端调研](docs/desktop-research.md)

## 问题反馈与报错日志

在桌面端「设置 → 通用 → 维护 → 反馈问题」填写描述，可取消附带诊断和最近日志，或先预览脱敏后的完整内容。未登录、后台未连接或设备认证已失效时，以未验证身份提交，不附后台日志和诊断。崩溃记录默认仅保留在本机，最多 5 条。只有手动确认，或主动开启「自动发送崩溃报告」后才会上报。请勿在描述或联系方式中填写密码、令牌等敏感信息。

离线反馈保存在本机发件箱，最多 20 条。满时新反馈不会保存。可在设置中核对待发项和回执，删除待发项。Core 启动、连接成功及每 30 分钟会重试。平台管理员在「错误」查看客户端上报与按指纹汇总的服务端错误。每小时清理一次，客户端上报保留 90 天、最多 5000 条，其中匿名报告最多 500 条。服务端错误从最近一次出现算起保留 30 天、最多 2000 条。详见[接口说明](docs/api.md#问题反馈与报错日志)。
