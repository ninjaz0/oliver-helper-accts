<img src="assets/icon.svg" width="56" height="56" alt="Oliver ACCTS">

# Oliver ACCTS

Go 全栈的 ChatGPT / Codex 登录态分发系统（服务端 Control Plane + 跨平台常驻客户端 Agent + 内嵌管理控制台与客户自助门户）。

## A 模式个人额度

在管理台「个人额度」里给用户设置单账号或号池上限。托管号池的个人余额跨设备和换号累计。可按固定 Token 或套餐比例分配。套餐逐档对比本地 Plus 测算与 CodexRadar 的周估算，样本不足或偏差超过 15% 时采用该档公开值。详见[配置、换号及测算说明](docs/a-mode-quota.md)和[接口约定](docs/api.md#a-模式个人额度)。

## 个人独享账号

管理员在后台录入并授权 ChatGPT Plus 或 Pro 账号，核验额度后分配给个人独享用户。服务端统一续签，真实 RT 不离开服务器。用户在桌面端查看密码、两步码、额度和有效期，一键上号，每台电脑可以使用不同的账号，并可开启额度用完自动换号。详见[管理员操作说明](docs/exclusive/admin.md)和[验证记录](docs/exclusive/verification.md)。

## 出口 IP 观测

平台管理员可在设备列表看到每台设备当前的公网 IP 和估算地区，并按用户查看近 180 天的换址和断档。地址由 ACCTS 自己的入口观测，每 5 秒一次，不访问第三方，也不影响派发和托管。默认关闭，首版只观测 IPv4，启用时在反向代理加一行配置即可。详见[设计](docs/egress-ip/README.md)、[部署与维护](docs/egress-ip/operations.md)和[验收记录](docs/egress-ip/verification.md)。

## 从平台删除托管账号

管理员可在「账号管理」里选中号池账号或独享卡，预览影响后确认删除。在用、待命、归还中、未到期的记录都能处理。删除会关闭该账号的授权、解除绑定并保留历史。当前版本不会自动分配替代账号。默认请求撤销平台保存的登录，可以在确认前取消勾选。

在「账号管理 → 已删除」查看上游处理结果与设备回执。B 租约可在关闭后补办归还。详见[实际行为和验证范围](docs/account-deletion/verification.md)与[管理接口](docs/api.md#删除托管账号)。

## 核心设计原则

- **单刷新权持有者（Single Refresh Owner）**：每个托管账号（按真实 RT HMAC 指纹与上游账号身份去重）在任意时刻只有一个刷新权持有者，避免 ChatGPT 一次性 `refresh_token` 被并发刷新导致 `refresh_token_reused` 吊销：
  - **模式 A（共享下发 AT）**：`refresh_owner = server`。服务端在 AT 到期前集中续签并实时推送给所有在线设备；客户端 `~/.codex/auth.json` 中仅写入占位 RT（`accts_managed_at_only_do_not_refresh`），绝不下发真实 RT。
  - **模式 B（独占租约）**：`refresh_owner = device:<id>`。发放前服务端先强制刷新并确认拿到新一代 RT（优先落盘保护，避免移交失败丢 RT），再转交单台设备的唯一权威 `CODEX_HOME`，同时停止服务端刷新；Agent 顶层常驻 watcher 跨断线监听本地 `auth.json` 变化，校对上游账号身份后附带单调递增 `generation` 回传服务端备份，并支持重连防回滚与两阶段可靠归还。
- **A / B 模式互斥**：单个账号同一时刻只能处于 `idle`、`shared`（A）、`leased`（B）、`needs_relogin`、`lease_lost` 之一；单台设备同一时刻最多持有 1 个活跃/归还中授权（数据库层部分唯一索引约束）。
- **[添加与重新授权账号](docs/account-authorization/README.md)** 支持授权链接（默认，手动打开并回填完整 1455 地址）或设备码。独享账号沿用原资料与有效期，号池另可导入 `auth.json` / sub2api JSON，支持强制刷新和去重。管理员登出会使尚未保存的授权失效。
- **安全与个人凭据保护**：
  - AES-256-GCM 凭据保险库（AAD 绑定 `account_id`，启动强制主密钥一致性自检，已有数据库时严禁静默生成新密钥）。
  - TLS 1.3 控制面与 mTLS 设备证书网关（永久吊销证书指纹表 `revoked_certs`、支持到期前 `renew` 证书轮换、自定义 WS 关闭码 `4001/4002/4003/4004`）。
  - 崩溃安全的个人凭据暂存与幂等恢复：无有效 `oliver-accts` marker 或 `grantId`/账号身份不匹配时严禁删除用户原有 `auth.json`，首次备份后绝不覆写，归还或 `wipe` 时无损恢复。

## 编译

```sh
# 服务端（已内嵌 web/ 管理控制台与客户门户）
go build -o bin/accts-server ./cmd/accts-server

# 客户端 Agent（本机平台）
go build -o bin/accts-agent ./cmd/accts-agent

# 跨平台编译客户端 Agent
GOOS=linux   GOARCH=amd64 go build -o bin/accts-agent-linux-amd64 ./cmd/accts-agent
GOOS=windows GOARCH=amd64 go build -o bin/accts-agent-windows-amd64.exe ./cmd/accts-agent
```

## 快速开始

### 1. 启动服务端 Control Plane

```sh
./bin/accts-server -listen 127.0.0.1:8787 -agent-listen 127.0.0.1:8788 -data data
```

- 首次运行会自动创建 `0700` 私有目录 `data/`，并生成：
  - `data/admin.key`：平台管理密钥（`0600`，也可通过环境变量 `ACCTS_ADMIN_KEY` 指定）。
  - `data/master.key`：AES-256-GCM Token 保险库主密钥（`0600`，也可通过环境变量 `ACCTS_MASTER_KEY` 提供）。**注意**：已有 `data/accts.db` 时若缺失或错配主密钥，服务将直接拒绝启动以防数据损坏。
  - `data/agent-server.crt` / `data/agent-server.key`：本机监听自动生成的 TLS 1.3 自签证书（公网部署请传入正式 `-cert` 与 `-key`）。
- 浏览器访问：
  - **用户门户**：`http://127.0.0.1:8787/`（旧地址 `/portal/` 自动跳转）
  - **管理控制台**：`http://127.0.0.1:8787/admin/`（管理密钥，或勾选「同时具备平台管理员权限」的账号密码登录；管理员在 `/` 登录后自动进入控制台）
- 客户端安装包：将 `go run ./cmd/accts-release …` 生成的发布目录放到 `data/releases/`（或 `-releases-dir`），用户门户即提供「下载客户端」，macOS 与 Windows 桌面客户端自动检测新版。Windows 和缺少有效团队签名的 macOS 客户端需下载安装包手动更新。

### 2. 在客户端电脑登记并运行 Agent

1. 在管理控制台创建租户（设置登录账号与密码）并生成 10 分钟有效的设备注册码。
2. 在目标电脑执行登记（默认强制 `https://`；推荐不通过命令行 `-code` 传参而采用交互式输入以避免留在 Shell 历史）：

```sh
# 生产环境（服务端使用受信任证书时无需 -ca，回车后粘贴注册码）
./accts-agent -server 'https://accts.example.com:8788' -name '研发工作站' enroll

# 本地测试（使用自动生成的自签证书）
./accts-agent -server 'https://127.0.0.1:8788' -ca 'data/agent-server.crt' -name '本机测试' enroll
```

3. 启动常驻守护进程（实时接收推送、自动配置 `config.toml` 顶层 `cli_auth_credentials_store = "file"`、原子写入 `auth.json`、Mode A 兜底拉取、Mode B 跨断线监听 RT 轮换回传与两阶段归还）：

```sh
./accts-agent -server 'https://127.0.0.1:8788' -ca 'data/agent-server.crt' run
```

4. 其他常用子命令：

```sh
./accts-agent -server 'https://127.0.0.1:8788' -ca 'data/agent-server.crt' status   # 查看本地与远端状态及检测到的桌面端/CLI 版本
./accts-agent -server 'https://127.0.0.1:8788' -ca 'data/agent-server.crt' return   # 两阶段主动归还当前租约并恢复个人备份
./accts-agent -server 'https://127.0.0.1:8788' -ca 'data/agent-server.crt' renew    # 设备证书到期前自动轮换新 Ed25519 证书
./accts-agent restore                                                               # 离线安全恢复暂存的个人 auth.json（无托管 marker 时无副作用）
```

## 测试与验证

```sh
go vet ./...
go test -race -count=1 ./...
```

## 桌面客户端

`clients/desktop/` 是基于 Wails v3 的 macOS / Windows 桌面客户端（独立 Go 模块），macOS 上可在关闭界面后由后台服务继续托管。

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

离线反馈保存在本机发件箱，最多 20 条。Core 启动、连接成功及每 30 分钟会重试。平台管理员在「报错」查看客户端上报与按指纹汇总的服务端错误。每小时清理一次，客户端上报保留 90 天、最多 5000 条，其中匿名报告最多 500 条。服务端错误从最近一次出现算起保留 30 天、最多 2000 条。详见[接口说明](docs/api.md#问题反馈与报错日志)。
