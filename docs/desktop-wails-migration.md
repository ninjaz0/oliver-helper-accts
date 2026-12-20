# Oliver ACCTS 桌面端迁移方案：Swift → Wails v3（Mac 先行，Windows 跟进）

> 基线：`a40a1a9`（2026-12-20）。前置调研见对话结论：Magpie（Go + Wails v3）、CC Switch（Tauri）、FlClash（Flutter + Rust）。
> 现状：`clients/macos/`（SwiftUI，约 3.3k 行）+ 内置 `accts-agent serve-local`（Go Core，Unix socket NDJSON）。

---

## 0. 结论

**没有 Windows 机器，先做 Mac 版 Wails 是可行的，而且这个顺序是对的。**

- Wails 的 Mac 版必须在 Mac 上用 cgo 编译；Windows 版用 WebView2，**不需要 cgo，可以在 Mac 上交叉编译**（Magpie 就是这样发版的）。所以日常开发只需要 Mac。
- 约 80% 的工作是平台无关的：Go Core 拆分、视图逻辑下沉到 Go、前端 3 个界面。这些在 Mac 上做完，Windows 直接复用。
- Mac 上**验证不了**的只有 Windows 专属行为：托盘点击、WebView2、文件占用、路径、开机自启。这部分靠三件事兜底：
  1. GitHub Actions `windows-latest` 跑 `go test`（免费，每次提交都跑）。
  2. Apple Silicon 上用 UTM / Parallels 装 Windows 11 ARM 虚拟机，做发版前的手工冒烟测试。也可以按小时租一台云 Windows 机器。
  3. Windows 版先以 beta 形式发给少量用户。

**唯一的代价**：Mac 用户会从刚重设计完的原生 SwiftUI 换成 WebView UI。菜单栏弹窗的手感要靠第 4 节的做法去追平；追不平就保留 Swift（见第 7 节的回退条件）。

---

## 1. 目标架构

```
┌──────────────── OliverACCTS（单进程，单个二进制）────────────────┐
│  WebView（嵌入的原生 JS + CSS，只做渲染）                         │
│     │  Bridge.Call(method, params)      ▲  事件 "core:push"      │
│     ▼                                   │                         │
│  clients/desktop  （Wails v3 外壳：托盘、窗口、开机自启、通知）   │
│     │  *_darwin.go / *_windows.go 只放平台外壳代码                │
│     ▼                                                             │
│  internal/agent.Core（现有状态机，transport 无关）                │
│     ├── Call(ctx, method, raw)   ← 原 dispatch，命令表不变        │
│     ├── Subscribe(fn)            ← 原 broadcast                   │
│     └── 可选：ServeUnix(ln)      ← 保留给 serve-local / CLI 调试  │
└───────────────────────────────────────────────────────────────────┘
```

关键决定：

| 决定 | 理由 |
|---|---|
| **Core 跑在 UI 进程里**，不再起 helper 子进程 | 省掉 HelperSupervisor、socket 重连，Windows 上也不用做命名管道、ACL 和 HMAC 握手 |
| **只暴露一个泛型绑定 `Call(method, params)`**，不为每个命令生成一个绑定 | [mac-client-design.md](mac-client-design.md) 的命令表和事件表继续作为唯一契约；Swift 和 Wails 过渡期共用同一套 `dispatch` |
| **视图逻辑下沉到 Go**（状态词、状态颜色、切换列表、按钮组、剩余时长） | 现在这部分写在 `Models.swift`（`statusText`、`menuBarSymbol`、`switcherItems`、`swapControlState`），换成 JS 会再写一遍。放进 Go 后只有一份，用 Go 表驱动测试覆盖，前端只负责渲染 |
| **前端用原生 JS，不用框架，也不打包**，和 `web/` 一致 | 只有 3 个界面；团队已有 `web/` 的 graphite/cobalt 设计 token；没有 node 工具链需要维护 |
| **桌面端单独一个 Go module**（`clients/desktop/go.mod`，`replace` 指向仓库根） | Wails 和 cgo 依赖不进 `accts-server` 和 `accts-agent` 的构建；服务端仍保持 `CGO_ENABLED=0` |
| **沿用 Bundle ID `com.oliver.accts` 和状态目录** | 用户升级后绑定、证书、个人暂存全部无缝接上；`SMAppService` 的登录项也能延续 |

---

## 2. 代码布局

```
internal/agent/
  core.go                 # 新：从 LocalIPCServer 拆出的 Core（Run / Call / Subscribe）
  ipc.go                  # 保留：dispatch 命令实现（改为 Core 的方法）
  ipc_unix.go             # 新：ServeUnix(ln)，原 Serve 里的 socket 部分
  view.go / view_test.go  # 新：Snapshot → ViewModel（从 Models.swift 移植）
  flock_windows.go        # 新：LockFileEx
  desktop_proc_windows.go # 新：OpenProcess / TerminateProcess / 存活检测
  proc_windows.go         # 新：子进程统一带 CREATE_NO_WINDOW
web/
  tokens.css + embed.go   # 抽出共享设计 token，以 embed.FS 导出给桌面端
clients/desktop/          # 新 Go module
  go.mod                  # require wails v3（精确版本），replace ../..
  main.go                 # application.New、托盘、窗口、生命周期
  bridge.go               # Bridge.Call / 事件转发 / 方法白名单
  autostart_darwin.go     # SMAppService（cgo，约 30 行 ObjC）
  autostart_windows.go    # HKCU\Software\Microsoft\Windows\CurrentVersion\Run
  tray_darwin.go / tray_windows.go
  webview2_windows.go     # 启动前检查 WebView2 运行时
  frontend/               # index.html、popover.js、settings.js、login.js、app.css
  build/darwin/           # Info.plist、icns、entitlements
  build/windows/          # winres.json、ico、manifest（DPI aware）
  Makefile / scripts/
clients/macos/            # 过渡期保留，Wails 版达到同等功能后删除
```

---

## 3. 分阶段计划

每个阶段都能独立合并，合并后仓库保持可发版状态。

### P0 原型验证（约 1 天，先决定做不做）

只写一个能跑的最小 Wails v3 app，逐项回答：

- [ ] 固定一个 Wails v3 版本（参考 Magpie 用的 `v3.0.0-beta.24`，以当时最新的 beta 为准），`go.mod` 写死，不用 `latest`。
- [ ] 托盘图标 + `AttachWindow` 弹窗：点托盘时弹窗贴着图标出现，失焦时隐藏。
- [ ] 没有 Dock 图标（Accessory activation policy，相当于 `LSUIElement`）。
- [ ] 弹窗背景用原生半透明材质（Mac 的 translucent backdrop），对比现在 Swift 版的观感。
- [ ] 嵌套 module 能否 import `internal/agent`（Go 的 internal 规则按 import path 判断，预期可以，原型里实测一下）。
- [ ] 系统通知：Wails v3 自带的通知服务能不能用；不能用就退回 cgo 调 `UNUserNotificationCenter`。
- [ ] 内存与启动时间，和 Swift 版对比并记下来（Swift 版约 15 MB）。
- [ ] 在 Mac 上 `CGO_ENABLED=0 GOOS=windows` 交叉编译出 `.exe`。

**放弃条件**：弹窗定位或失焦隐藏不可靠，或者观感明显比 Swift 差而且调不回来。这时 Mac 保留 Swift，Wails 只用于 Windows（P1、P2、P5 照做，不浪费）。

### P1 拆出 Core（纯重构，不改 UI，Swift 版照常可用）

`LocalIPCServer.Serve` 现在把“生命周期”（状态锁、个人账号 watcher、grants 刷新、daemon 启停）和“传输”（`net.ListenUnix`、`verifyPeerUID`、NDJSON）写在一起。拆成：

```go
type Core struct{ /* 原 LocalIPCServer 的字段，去掉 socketPath 和 peers */ }

func NewCore(stateDir, identityPath string, homes []string) (*Core, error)
func (c *Core) Run(ctx context.Context) error            // 拿锁、起 watcher 和 daemon、阻塞到 ctx 结束、Flush
func (c *Core) Call(ctx context.Context, method string, params json.RawMessage) (any, error) // 原 dispatch
func (c *Core) Subscribe(fn func(event string, data any)) (unsubscribe func())                // 原 broadcast
func ServeUnix(ctx context.Context, c *Core, socketPath string) error                         // 原 Serve 的 socket 部分
```

- `serve-local` = `Run` + `ServeUnix`，对 Swift 来说行为完全不变。
- `Call` 返回的错误统一经过 `oauth.SanitizeError`，这一步从 `servePeer` 移进 `Call`，保证所有 transport 都脱敏。
- `Core` 未就绪时（`Run` 还没拿到锁）`Call` 返回明确的错误，让 UI 显示“另一个 OliverACCTS 或 `accts-agent run` 正在运行”。
- 验收：现有 `ipc_test.go`、`swap_ipc_test.go` 等测试全部通过；新增进程内测试，不经过 socket 直接调用 `Call` 和 `Subscribe`；`go test -race ./internal/agent/...` 通过。

### P2 视图逻辑下沉到 Go

- 把 `Models.swift` 里的 `statusText`、`menuBarSymbol`（改名为 `statusTone`：gray / blue / green / yellow / red）、`deviceDisplayName`、`switcherItems`、`swapControlState`、`isReturnInFlight`、`needsReturnRetry`、`formatRemaining` 移植成 `internal/agent/view.go`。
- `LocalSnapshot` 新增 `view` 字段（只读、已脱敏），同时加一个 `schemaVersion`。
- 把 `OliverACCTSKitTests.swift` 里对应的用例逐条改写成 Go 表驱动测试，作为移植是否正确的判据。
- 文案只保留一份：第 3 节文案规范表里的字符串全部定义在 `view.go`。
- Swift 版可以继续用自己的逻辑，不强制改，因为它最终会被删掉。

### P3 Wails Mac 外壳（功能对齐 Swift 版）

以 [mac-client-design.md](mac-client-design.md) 第 2 节为验收清单：

- 托盘：4 种状态图标。Mac 用 template 图标加彩色状态点；`core:push` 收到 snapshot 后按 `view.statusTone` 切换图标。
- 弹窗（宽 300）：顶行、统一账号切换列表、2 个操作按钮、异常条、底栏。窗口懒创建，之后只隐藏不销毁，失焦即隐藏。
- 设置窗（520×380，3 个标签）：`CODEX_HOME` 列表用 Wails 自带的目录选择对话框；导出日志用保存对话框。
- 登录窗：密码只从 JS 传给 `Call("login")` 一次，前端不缓存，调用后立即清空输入框。
- 开机自启：`SMAppService.mainApp`（cgo）。通知：证书到期、被吊销、需要重启桌面端。
- 门户链接用系统浏览器打开（`Browser.OpenURL`），**WebView 里不导航到任何外部页面**。
- 退出流程：先 `Call("prepare_shutdown")`（6 秒超时），再取消 `Run` 的 ctx，等它返回后退出，和现在 `AppStore.prepareShutdownAndQuit` 的顺序一致。
- 单实例：Wails 的单实例选项负责把第二次启动转给已有实例；状态锁作为最后一道防线。

### P4 Mac 打包、灰度、替换

- Universal：分别在 `GOARCH=arm64` 和 `GOARCH=amd64` 下用 `CGO_ENABLED=1` 构建，再 `lipo` 合并。
- 沿用 `build-app.sh` 的签名和公证流程：Developer ID + Hardened Runtime + notarytool；Bundle ID 保持 `com.oliver.accts`，`LSUIElement=true`，最低系统版本 14.0。
- 自己先用至少 1 周。Swift 版和 Wails 版**不能同时运行**（状态锁会拒绝第二个），这正好防止两边并发写状态。
- 保留最后一个 Swift 版 DMG 作为回退包。

### P5 Windows 适配（Go 部分，可以和 P3 并行）

全部能在 Mac 上写，并由 Windows CI 验证：

| 项 | 做法 | 现状 |
|---|---|---|
| 状态目录锁 | `flock_windows.go`：`LockFileEx(EXCLUSIVE \| FAIL_IMMEDIATELY)`，参考 Magpie `internal/filelock` | [flock_other.go](../internal/agent/flock_other.go) 是空实现 |
| 子进程不弹黑框 | 所有 `exec.Command` 改走一个 helper，Windows 下设置 `CREATE_NO_WINDOW` | `desktop.go` 的 `--version` 探测会弹出控制台窗口 |
| 桌面端进程 | `desktop_proc_windows.go`：`OpenProcess` / `GetExitCodeProcess` / `TerminateProcess`；Windows v1 **只显示“请重启 ChatGPT”提示，不自动重启** | [desktop_proc_other.go](../internal/agent/desktop_proc_other.go) 全部是空操作；`desktop_restart.go` 只支持 darwin |
| `auth.json` 替换 | `codex.go` 的 `replaceFile` 已经有 Windows 重试（10→80ms）；补测试：目标被另一个句柄打开时能成功；必要时改成 `ReplaceFileW`，并先解析软链接（参考 CC Switch `commit_staged`） | 已有部分处理 |
| 文件权限 | **Windows 上 `0600` / `0700` 基本不起作用**。状态目录放在 `%APPDATA%\oliver-accts`，默认只有本用户可访问；`device.pem` 和 `device-token` 另外显式设置只允许当前用户 SID 的 DACL | 现在依赖 Unix 权限位 |
| Unix socket | Windows 版不监听 socket；`ServeUnix` 只在 unix 平台编译 | `ipc_peer_other.go` 直接报错，不影响 |
| Codex 凭据存储 | 确认 Windows 上 `cli_auth_credentials_store = "file"` 同样生效 | 需要在 Windows 上实测 |

CI（新建 `.github/workflows/test.yml`）：

```yaml
jobs:
  test:
    strategy: { matrix: { os: [macos-latest, ubuntu-latest, windows-latest] } }
    runs-on: ${{ matrix.os }}
    steps:
      - uses: actions/checkout@v4
      - uses: actions/setup-go@v5
        with: { go-version-file: go.mod }
      - run: go vet ./...
      - run: go test -race ./...          # windows 上也真正运行测试，而不只是编译
  cross-vet:
    runs-on: macos-latest
    steps:
      - run: GOOS=windows go vet ./...     # 根 module
      - run: cd clients/desktop && GOOS=windows CGO_ENABLED=0 go build ./...
```

### P6 Windows 外壳与 beta

- 复用 P3 的全部前端和 `bridge.go`，只补 `*_windows.go`：
  - 托盘交互：左键弹出面板，右键弹出原生菜单（含“退出”）。
  - 面板定位在任务栏托盘区附近；注意任务栏可能在屏幕的上、下、左、右任一边。
  - 开机自启写 `HKCU\...\Run`；启动时检查 WebView2，缺失就用系统对话框提示并给出下载链接。
  - 背景材质用 Mica；不支持的系统（Win10）退回纯色。
- 构建：在 Mac 上交叉编译 amd64 和 arm64；用 `go-winres` 写入图标、版本号和 DPI manifest；链接参数加 `-H windowsgui`。
- 安装包：按用户安装的 MSI（WiX）或 NSIS，不需要管理员权限；如果以后接入自动更新，MSI 必须带 `REBOOT=ReallySuppress`。
- 签名：不签名会触发 SmartScreen 警告。beta 阶段可以先接受；正式版需要代码签名证书（例如 Azure Trusted Signing）。
- 用 UTM / Parallels 里的 Windows 11 ARM 跑一遍第 6.4 节的冒烟清单，再发给第一批用户。

### P7 收尾

- Wails Mac 版稳定运行 2 个版本周期、没有需要回退的问题后，删除 `clients/macos/`。
- 届时如果没有任何东西再用 `serve-local`，删掉它和 `ServeUnix`；如果 CLI 调试还在用，就保留。
- 更新 `README.md` 和 `mac-client-design.md`，后者改名为 `desktop-client-design.md`。

---

## 4. 弹窗手感：要追平原生的几件事

WebView UI 和原生 SwiftUI 的差距主要在这几处，P3 必须逐项处理：

1. **首帧不能白屏**：窗口懒创建但不销毁；首次显示前先等页面 ready 事件，再 show。
2. **背景**：页面 `background: transparent`，下面用原生半透明材质（Mac translucent / Windows Mica），卡片只画半透明背景。
3. **字体与颜色**：`font: -apple-system` / `Segoe UI Variable`；跟随系统深色模式（`prefers-color-scheme`）；强调色用 cobalt token。
4. **交互细节**：禁止文本选择和右键菜单（输入框除外）；禁用缩放；Esc 关闭弹窗；键盘可聚焦。
5. **数据刷新**：弹窗每次显示时立刻用最近一份 snapshot 渲染，不等网络。

---

## 5. 安全边界（替换后必须继续成立）

现在的设计承诺“UI 外壳绝不接触明文 Token 或私钥”。合进同一个进程后，这条边界从“进程”变成了“WebView 和 Go 之间”：

- WebView 只能拿到 `Snapshot()`（已脱敏）和 `Call` 的返回值。新增一个 Go 测试：对各种状态下的 snapshot JSON 做扫描，确认不含 JWT、RT 或 PEM 形态的字符串。
- `Bridge.Call` 使用**方法白名单**，和 `dispatch` 的 case 一一对应；未知方法直接拒绝。
- WebView 只加载嵌入的静态资源；CSP 设为 `default-src 'self'`；不加载任何远程脚本、字体或图片；拦截一切外部导航，改用系统浏览器打开。
- 正式版关闭 DevTools；调试版通过 build tag 打开。
- **不监听任何 TCP 端口**，包括 `127.0.0.1`（Wails 的 asset server 走自定义协议，不占端口；开发模式的 dev server 只在 `wails3 dev` 下存在）。
- 诊断导出继续经过 `oauth.SanitizeText`。

---

## 6. 后期维护指南

### 6.1 分层规则：改动该放在哪

| 改动类型 | 放在哪里 | 不该放的地方 |
|---|---|---|
| 账号、租约、切换、归还、证书等业务状态 | `internal/agent`（Core 和 daemon） | 前端、外壳 |
| 状态词、按钮组、颜色、剩余时长等“怎么显示” | `internal/agent/view.go` | 前端 JS（前端只按 `view` 渲染） |
| 布局、样式、动画 | `clients/desktop/frontend` | Go |
| 托盘、窗口、开机自启、通知、文件对话框 | `clients/desktop/*_darwin.go` / `*_windows.go` | `internal/agent` |
| 平台相关的文件和进程操作 | `internal/agent/*_windows.go` / `*_unix.go` | 用 `runtime.GOOS` 写 if-else |

判断标准：**如果 Windows 和 Mac 应该表现一致，就写进 Go；如果只是外观不同，就写进外壳或 CSS。**

### 6.2 新增一个命令或事件的流程

1. 在 `Core.Call`（`dispatch`）里加 case，写 Go 测试。
2. 加入 `bridge.go` 的白名单。
3. 更新命令表文档（`mac-client-design.md` 第 1 节，P7 之后改为 `desktop-client-design.md`）。
4. 前端调用；如果新增了显示状态，在 `view.go` 里加字段，前端不自行推导。
5. snapshot 结构有不兼容变化时，`schemaVersion` 加 1。

### 6.3 平台代码规范

- 文件名后缀即平台：`foo_windows.go`、`foo_darwin.go`、`foo_unix.go`、`foo_other.go`。**每个平台专属文件都要有覆盖其余平台的对应文件**，保证所有 `GOOS` 都能编译。
- Windows 下所有子进程都通过统一的 helper 启动（带 `CREATE_NO_WINDOW`），不直接调用 `exec.Command`。可以加一个 `go vet` 规则或 grep 检查来防止遗漏。
- 路径一律用 `filepath` 和 `os.UserConfigDir()` / `os.UserHomeDir()`，不手写 `/` 或 `~`。
- 涉及 Windows 的改动，PR 描述里写明“已在 Windows CI 运行测试”，以及“是否需要在虚拟机里冒烟”。

### 6.4 发版前冒烟清单（每个平台各跑一遍）

1. 全新安装 → 登录 → 托盘图标变蓝。
2. 云端共享账号切换 → `~/.codex/auth.json` 更新 → `codex` CLI 可用。
3. 切到个人账号再切回 → 个人暂存没有丢失。
4. 独占模式归还：上传 → 清理 → 完成；中途断网后能重试。
5. 证书续期；被吊销后自动恢复原登录。
6. ChatGPT 桌面端运行时切换 → 出现提示（Mac 上会自动重启桌面端）。
7. 再启动一个实例 → 已有实例的窗口被唤起，没有出现第二个托盘图标。
8. 开机自启开 → 重启电脑后自动运行；关 → 不再自动运行。
9. 退出 → 托盘图标消失，状态锁已释放（`accts-agent status` 能正常读取）。
10. 深色和浅色模式、多显示器、任务栏在屏幕其他边（仅 Windows）。

### 6.5 依赖升级

- **Wails v3 目前仍是 beta**：版本固定在精确版本号；升级要单独开一个 PR，读完 changelog 后在两个平台各跑一遍第 6.4 节；不把 Wails 升级和功能改动混在同一个 PR 里。
- Go 版本跟随根 `go.mod`；桌面 module 使用相同的 Go 版本。
- 前端没有 npm 依赖，不需要维护 lockfile。

### 6.6 没有 Windows 机器时怎么排查 Windows 问题

- 先在 CI 的 `windows-latest` 上复现（写成测试）。Magpie 的经验是：只编译不运行的 Windows CI 会让只在 Windows 上出现的 bug 漏出去，所以测试必须真正运行。
- 需要看界面时用 Windows 11 ARM 虚拟机；虚拟机里能运行 arm64 版，也能通过模拟运行 amd64 版。
- 让用户通过 `export_diagnostics` 导出脱敏日志。日志位置：Mac `~/Library/Application Support/oliver-accts/`，Windows `%APPDATA%\oliver-accts\`。

---

## 7. 风险与回退

| 风险 | 影响 | 应对 |
|---|---|---|
| Wails v3 beta 出现 breaking change 或 bug | 升级受阻 | 固定版本；外壳代码集中在 `clients/desktop`，Core 不依赖 Wails |
| Mac 弹窗手感不如 Swift | 用户体验下降 | P0 决定做不做；P4 灰度；保留 Swift DMG 回退 |
| Windows 专属问题在 Mac 上发现不了 | Windows 版质量 | Windows CI 真正运行测试 + 虚拟机冒烟 + beta 用户 |
| 合进同一进程后 UI 崩溃会带走 Core | 状态写到一半 | Core 本来就按崩溃安全设计（暂存、两阶段归还、`.pending` 恢复）；P1 增加“`Run` 被中途取消”的测试 |
| 没有代码签名，Windows 上出现 SmartScreen 警告 | 安装转化率 | beta 期接受；正式版前采购签名 |

**回退条件**：P0 不通过，或 P4 灰度期间出现必须回退的问题。回退只影响 Mac 外壳；P1、P2、P5 的成果对 Swift 版和未来的 Windows 版同样有用。
