<img src="assets/icon.svg" width="56" height="56" alt="OH">

# Oliver ACCTS

Go 全栈的 ChatGPT / Codex 登录态分发系统（服务端 Control Plane + 跨平台常驻客户端 Agent + 内嵌管理控制台与客户自助门户）。

## 核心设计原则

- **单刷新权持有者（Single Refresh Owner）**：每个托管账号在任意时刻只有一个刷新权持有者，避免 ChatGPT 一次性 `refresh_token` 被并发刷新导致 `refresh_token_reused` 吊销：
  - **模式 A（共享下发 AT）**：`refresh_owner = server`。服务端在 AT 到期前集中续签并实时推送给所有在线设备；客户端 `~/.codex/auth.json` 中仅写入占位 RT（`accts_managed_at_only_do_not_refresh`），绝不下发真实 RT。
  - **模式 B（独占租约）**：`refresh_owner = device:<id>`。发放前服务端先强制刷新一代新凭据再转交单台设备，同时停止服务端刷新；Agent 监听本地 `auth.json` 变化并将 Codex 自刷新后的新 RT 附带单调递增 `generation` 实时回传服务端备份；归还后刷新权交回服务端。
- **A / B 模式互斥**：单个账号同一时刻只能处于 `idle`、`shared`（A）、`leased`（B）、`needs_relogin`、`lease_lost` 之一。
- **三种登录接入**：设备码登录（推荐，服务端免浏览器）、1455 PKCE 回调 URL 粘贴、导入 `auth.json` / sub2api JSON（支持导入时强制轮换 RT）。
- **安全与冲突保护**：AES-256-GCM 凭据保险库（AAD 绑定 `account_id`）、TLS 1.3 mTLS 设备证书指纹固定、每账号固定出口代理（HTTP/SOCKS5）、首次覆盖前自动备份用户原有 `auth.json` 与 `config.toml` 并在 `wipe`/归还时无损恢复。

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
  - `data/master.key`：AES-256-GCM Token 保险库主密钥（`0600`，也可通过环境变量 `ACCTS_MASTER_KEY` 提供）。
  - `data/agent-server.crt` / `data/agent-server.key`：本机监听自动生成的 TLS 1.3 自签证书（公网部署请传入正式 `-cert` 与 `-key`）。
- 浏览器访问：
  - **管理控制台**：`http://127.0.0.1:8787/`
  - **客户自助门户**：`http://127.0.0.1:8787/portal/`

### 2. 在客户端电脑登记并运行 Agent

1. 在管理控制台创建租户（保存一次性租户密钥）并生成 10 分钟有效的设备注册码。
2. 在目标电脑执行登记（首次自动生成 1 年有效期的 Ed25519 mTLS 设备证书）：

```sh
# 生产环境（服务端使用受信任证书时无需 -ca）
./bin/accts-agent -server https://accts.example.com:8788 -name "研发工作站" -code XXXX-XXXX-XXXX-XXXX enroll

# 本地测试（使用自动生成的自签证书）
./bin/accts-agent -server https://127.0.0.1:8788 -ca data/agent-server.crt -name "本机测试" -code XXXX-XXXX-XXXX-XXXX enroll
```

3. 启动常驻守护进程（实时接收推送、自动设置 `config.toml` 的 `cli_auth_credentials_store = "file"`、原子写入 `auth.json`、Mode A 30 分钟兜底拉取、Mode B 监听 RT 轮换回传）：

```sh
./bin/accts-agent -server https://127.0.0.1:8788 -ca data/agent-server.crt run
```

4. 其他常用子命令：

```sh
./bin/accts-agent -server https://127.0.0.1:8788 -ca data/agent-server.crt status   # 查看本地状态与检测到的桌面端/CLI 版本
./bin/accts-agent -server https://127.0.0.1:8788 -ca data/agent-server.crt return   # 主动归还当前租约并恢复个人备份
./bin/accts-agent restore                                                           # 离线紧急恢复暂存的个人 auth.json
```

## 测试与验证

```sh
go vet ./...
go test -race -count=1 ./...
```

相关文档：[系统架构设计](docs/design.md) · [前后端接口契约](docs/api.md) · [新版桌面端调研](docs/desktop-research.md)
