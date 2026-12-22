# 独享账号录入与分配验证记录

2026-12-21 · 本地工作区，相对 `faee624` 验证。使用方法见[管理员操作说明](admin.md)。

## 0.5.1：按样稿重做桌面端，每台电脑分别选号

0.5.0 的桌面账号列表与已确认的[交互样稿](prototype.html)不一致，也没有密码、两步码和一键上号。0.5.1 改为样稿的账号卡，并把当前账号从用户级改为设备级。升级时，每台电脑沿用原先的共同选择。

- 存储、调度、服务端和桌面核心的测试覆盖：两台电脑使用不同的卡、只对耗尽的电脑自动换号、跨用户和已吊销设备被拒绝、到期或需重新授权后停止提供密码和两步码、密码不进入快照。
- 桌面界面测试覆盖：失焦后收起、迟到的响应不显示、临近过期的两步码不可复制、断网提示、上号、切换、退出和取消。
- 用虚构数据在 Chromium 中逐一查看了各状态的浅色界面和主要状态的深色界面，以及门户设备选号。macOS 和 Windows 的 WebView 与实际上号仍待实机验收。

以下为 0.5.0 的记录，其中「当前账号」指当时的用户级选择。

## 发布前交叉审查

三个审查方并行审查了独享账号、桌面下发、出口 IP 设计文档和号池回归：GPT-6.3 Astra、Gemini 4 Neon，以及 Claude Cage 中的 Opus 5.5。三方结论都是 `REQUEST_CHANGES`。以下问题已修复。存储层、端到端和 `id_token` 相关的新增测试，已确认在修复前的代码上会失败。

| 问题 | 修复 |
| --- | --- |
| 下发时清空了 `id_token`，Codex 无法解析 auth.json | 下发登录时保存的 `id_token`。缺失或格式无效时，合成只含本卡身份的无签名令牌。端到端测试按 Codex 的规则解析写入的文件。 |
| 重新授权后，未核验工作区就下发；无套餐的账号仍会下发 | 新登录要等完整查额确认后才下发。额度返回 Plus、Pro 以外的套餐时标记为需重新授权。 |
| 切换到个人登录或退出托管后，被下一次对账重新接管 | 服务端和桌面端都记住这次暂停，直到用户在本机重新选择云端账号或重新登录。 |
| 回退到旧版后，承载行可能授权给其他用户 | 增加数据库触发器；启动时关闭越权授权并清理引用。 |
| 手动切到授权已过期的卡会关闭原授权；到期扫描前的其他写入会固定不可信的回退卡 | 切换前检查目标授权；无论从哪个入口写入，评估结果都与到期扫描一致。 |
| 释放设备时写入承载行的令牌事件；空闲时每 15 秒推送；读接口加写锁 | 不再写入这些事件。只在实际变化时推送。号池设备的读接口不开写事务。 |
| 个人额度未隔离独享用户 | 不能为独享用户启用规则，转为独享时停用旧规则，门户、设备和桌面端不显示。 |
| 桌面端用本机时钟，额度报错时清空所有读数，耗尽卡仍显示「可用」 | 下发 `serverTime`，桌面端按单调时钟推算，并在到期和重置时刷新。逐个窗口显示读数，耗尽卡标为「已耗尽」，不提供切换。 |
| 当前卡未排在首位；开关在无卡时仍显示，请求进行中会闪回或失焦 | 两端当前卡置顶。无可用卡时隐藏开关。开关节点不再重建，门户退出登录时清理待处理状态。 |
| 后台信息架构和文案 | 账号池单独成页，归入号池管理。补充数据统计分组。显示用户名称而非登录名。表格按服务器时间计算。独享设备显示跟随的当前账号。 |
| 端到端测试偶发超时 | 测试先等服务端记录确认，再推进时钟。 |

[管理员说明](admin.md#当前账号与自动换号)中列出了尚未处理的三项非阻断限制。

Claude Cage 的 Opus 5.5 复审上述修复，结论为 `APPROVE`，另提出六条非阻断意见，均已处理。每项都补了测试，并确认在修复前的代码上会失败：

| 意见 | 处理 |
| --- | --- |
| 本机切卡成功后的跟随实际不执行，空闲设备要等下一次轮询（约 15 秒）才上号 | 改为在已持有的操作锁内直接跟随，调用返回时已开始连接。 |
| 已到期但尚未刷新快照的卡，让桌面端每秒重绘一次 | 只在到期前的最后一分钟每秒刷新。 |
| `id_token` 的检查比 Codex 宽松 | 按 Codex 读取的字段类型解码，使用严格的 base64url，拒绝换行和无效 UTF-8；身份与本卡不符时改用合成令牌。 |
| 当前卡需重新授权或待核验时，自动换号改选新卡但没有审计 | 记录 `exclusive.auto_switch`，原因写明原卡状态。 |
| 跑过早期独享版本的数据库，升级后所有卡变为待核验 | 新增列时，对已有 Plus 或 Pro 读数的登录回填为已核验。线上 0.4.0 数据库没有独享表，不受影响。 |
| 暂停的设备点「切换到此账号」只改变其他电脑，界面没有说明 | 卡片列表上方提示本机已暂停托管，点击「开启托管」后才会使用当前账号。暂停语义不变。 |

Opus 5.5 随后复核了这六项修复，产品代码未发现新问题。以下意见已处理：

| 意见 | 处理 |
| --- | --- |
| 新增端到端测试的清理与后台退出竞争，不带 `-race` 时 40 次失败 28 次，可能导致 Windows CI 失败 | 清理改为等待后台退出。不带 `-race` 时，三个端到端测试各连续运行 40 次，全部通过。 |
| `id_token` 检查仍比 Codex 宽松：允许 fedramp 为 null、重复字段或大小写不同的字段名，且未核对 profile 中的邮箱 | 按 Codex 的规则逐项读取：字段名区分大小写且不得重复，fedramp 必须是布尔值，没有顶层邮箱时核对 profile 邮箱。Codex 自己登录时也会解析同一令牌，因此不处理孤立代理项。 |
| 新登录在设定托管意图之前，可能短暂显示暂停提示 | 新登录处理完之前不显示暂停提示。 |
| 暂停提示缺少「已停止托管」和「到期后空闲」两种情形的测试 | 补充断言。 |

## 界面走查

GPT-6.3 Astra 用假数据服务和模拟桌面运行时走查了后台、门户和桌面端（1440 到 320 像素，浅色与深色），未发现阻断问题。以下意见已修复，并在本机无头浏览器中复核了后台导航、审计、额度规则弹窗和门户的焦点：

| 意见 | 处理 |
| --- | --- |
| 已改为个人独享的用户，其旧额度规则仍可选「仅观察」或「执行限制」，预览时才被服务端拒绝 | 弹窗说明用户已改为个人独享。仍生效的旧规则只能选择停用；已停用的规则只读，仅保留「关闭」。 |
| 桌面端把没有当前额度读数的卡标为「可用」，没有读数时额度区为空 | 改标「额度未知」，并显示「额度待更新」。仍可手动切换。 |
| 窄屏后台收起的导航仍可获得键盘焦点，Escape 不能关闭 | 收起时设为 `inert`，同步 `aria-expanded`，Escape 关闭并把焦点还给菜单按钮。 |
| 门户切换账号或改自动换号后，键盘焦点回到页面开头 | 重绘时保留焦点。切换成功后焦点移到新的当前卡并提示「已切换当前账号」。 |
| 320 像素下设备码被拆成两行 | 设备码不换行，复制按钮移到下一行。 |
| 后台总览和审计显示 `exclusive.add` 等内部事件名和操作者编号 | 显示中文事件名，操作者显示为平台管理员、系统任务，或带名称的用户、管理员。 |
| 门户设备说明没有提到暂停托管的电脑 | 改为「已开启托管的电脑会自动跟随当前账号上号」。 |

两条意见未采纳：

- 所有卡都耗尽时仍显示自动换号开关。这个开关决定额度恢复后是否自动换到最先恢复的卡，此时关掉或打开仍有意义，所以保留，并在提示后补充「有账号恢复额度后会自动使用」。
- 用户列表在名称下仍显示登录名。管理员需要用登录名告诉用户如何登录，名称也可能重复，所以保留。

网页目前固定使用浅色主题，深色只验证了桌面端。

## 桌面下发补充验证

独享测试使用临时 SQLite、模拟授权和独立登录目录。两台模拟设备验证手动换号、额度切换、续签推送和到期处理。V2 生命周期夹具通过本地 TLS 网关登录，接收当前卡，调用开关与切换接口，检查替换后的登录文件，再模拟到期并核对个人登录恢复。设备接口测试包括跨类型隔离、字段检查、失效授权和用量批次。前端使用模拟 DOM 检查文本转义、未知额度、开关和按钮。

**待实机验收**　macOS 和 Windows 上 ChatGPT 桌面端与 Codex CLI 的真实登录、长期续签、切换和退出恢复。此次未使用真实账号、未改动本机真实登录文件，也未部署。

本轮使用 Go 1.26.0，设置 `GOTOOLCHAIN=local GOPROXY=off`。桌面模块使用短路径临时目录，避免本地套接字路径过长。macOS 链接器提示部分对象的目标版本与链接目标不一致，未更改构建设置。

| 目录 | 已通过的命令 | 结果 |
| --- | --- | --- |
| 根目录 | `go build ./...`、`go vet ./...`、`go test ./internal/...`、`go test -race ./internal/...` | 14 个含测试的包通过 |
| `clients/desktop` | `go build ./...`、`go test ./...`、`go test -race ./...` | 3 个包通过 |
| 根目录 | `node --test web/tests/*.mjs` | 24 项通过 |
| `clients/desktop` | `node --test tests/*.mjs` | 5 项通过 |

### 本轮桌面接入改动清单

按本轮实际修改的文件列出，部分文件同时包含上一轮未提交的改动。

| 目录 | 文件 |
| --- | --- |
| `internal/store` | [schema.sql](../../internal/store/schema.sql)、[store.go](../../internal/store/store.go)、[exclusive.go](../../internal/store/exclusive.go)、[exclusive_current.go](../../internal/store/exclusive_current.go)、[exclusive_delivery.go](../../internal/store/exclusive_delivery.go)、[exclusive_delivery_test.go](../../internal/store/exclusive_delivery_test.go)、[accounts.go](../../internal/store/accounts.go)、[devices_grants.go](../../internal/store/devices_grants.go)、[lifecycle.go](../../internal/store/lifecycle.go)、[access_modes.go](../../internal/store/access_modes.go)、[health.go](../../internal/store/health.go)、[snapshot.go](../../internal/store/snapshot.go)、[swap_requests.go](../../internal/store/swap_requests.go)、[usage_lookup.go](../../internal/store/usage_lookup.go)、[budget_cleanup.go](../../internal/store/budget_cleanup.go)、[budget_coverage.go](../../internal/store/budget_coverage.go)、[budget_gate.go](../../internal/store/budget_gate.go)、[budget_rules.go](../../internal/store/budget_rules.go) |
| `internal/scheduler` | [access.go](../../internal/scheduler/access.go)、[scheduler.go](../../internal/scheduler/scheduler.go)、[exclusive.go](../../internal/scheduler/exclusive.go)、[exclusive_delivery_test.go](../../internal/scheduler/exclusive_delivery_test.go) |
| `internal/server` | [agent_gateway.go](../../internal/server/agent_gateway.go)、[exclusive.go](../../internal/server/exclusive.go)、[exclusive_agent_test.go](../../internal/server/exclusive_agent_test.go) |
| `internal/agent` | [core.go](../../internal/agent/core.go)、[ipc.go](../../internal/agent/ipc.go)、[lifecycle_ipc.go](../../internal/agent/lifecycle_ipc.go)、[stream_v2.go](../../internal/agent/stream_v2.go)、[swap.go](../../internal/agent/swap.go)、[view.go](../../internal/agent/view.go)、[view_desktop.go](../../internal/agent/view_desktop.go)、[exclusive.go](../../internal/agent/exclusive.go)、[exclusive_integration_test.go](../../internal/agent/exclusive_integration_test.go) |
| `clients/desktop` | [bridge.go](../../clients/desktop/bridge.go)、[frontend/ui.js](../../clients/desktop/frontend/ui.js)、[frontend/popover.js](../../clients/desktop/frontend/popover.js)、[frontend/settings.js](../../clients/desktop/frontend/settings.js)、[frontend/app.css](../../clients/desktop/frontend/app.css)、[tests/exclusive.test.mjs](../../clients/desktop/tests/exclusive.test.mjs) |
| `web` | [portal.js](../../web/portal.js) |
| `docs` | [api.md](../../docs/api.md)、[exclusive/README.md](../../docs/exclusive/README.md)、[exclusive/admin.md](../../docs/exclusive/admin.md)、[exclusive/desktop-delivery.md](../../docs/exclusive/desktop-delivery.md)、[exclusive/verification.md](../../docs/exclusive/verification.md) |

## 前一轮录入和分配验证

管理员录入资料并本人授权。服务端自动核对身份、识别套餐、查额和维护授权，管理员随后可将一个或多个账号分配给已有普通门户用户。个人门户显示本人名下仍在有效期内的账号摘要。

三组交互实测使用实际的 Go HTTP 处理器、内嵌管理后台和门户、临时 SQLite 数据库及独立 Chrome 会话。修改传输要求后，用本机 HTTPS 测试服务复跑了主要场景。外部授权页、令牌响应和额度响应来自本机模拟服务。三名 GPT‑6.3 Astra 分别执行了录入、分配、门户场景。没有使用生产数据库或真人登录凭据。

## 审查和修复

初审由 Claude Cage 的 Opus 5.5 和 Antigravity 的 Gemini 4 Neon 分别完成。前者附意见通过，后者要求修改。下面合并了审查、用户实测和补充故障测试中的重复发现。

| 场景 | 修复后的验证结果 |
| --- | --- |
| 单行粘贴、切换分栏、纠错 | 单行末尾可有换行。密码中的分隔符可用分栏录入。切换时保留输入。纠正错误后清除旧提示，多行仍拒绝。 |
| 取消或关闭授权 | 取消、Esc、关闭和点击遮罩均会刷新列表。已保存的账号保留原计时。仅未授权记录可删除。等待设备码期间删除资料、登出或到期，均不会向浏览器返回设备码或留下轮询。 |
| 多个管理员 | 其他会话不能查看、取消或抢占仍有效的授权流程。用两个 Chrome 会话确认了冲突时显示预计等待分钟数，发起人取消后另一管理员拿到新设备码。发起人会话失效后可重新申请，登出后原授权页的确认无法完成绑定。 |
| 代理和网页隐私 | 明文请求即使来自本机也返回 403。接受直接 HTTPS 或受信代理声明的唯一 HTTPS 值。代理到服务端采用 TLS 时仍会核对浏览器到代理的协议。卡片、报错和审计不返回录入密码、验证器密钥或令牌。 |
| 续签成功但紧接着查额失败 | 模拟 HTTP 503，已分配卡仍归原用户，两个未重置窗口和最后成功时间保留，旧样本不可分配。 |
| 额度缺失、耗尽、跨重置 | Plus 缺一个窗口不可分配，补齐后可用。Pro 只展示周额度。明确剩余 0% 有耗尽和重置提醒，仍可分配。单个窗口重置不删除其他未重置窗口。 |
| 中断、额度变化、并发 | 取消普通查额不会误报上游故障。慢响应期间刷新列表仍可进入分配。过期样本不能反复提交，复核后使用新名单和新读数。 |
| 归属和用户资格 | 两个管理员向不同用户并发提交 16 次，只有一位用户获得账号。其他用户看不到该邮箱。提交时不能再点取消，冲突时直接显示归属。用户被暂停后不会继续出现在新名单中。 |
| 旧授权和角色 | 有效独享账号、旧号池和旧设备授权不能混用。不能将持有有效独享账号的用户提升为管理员。所有卡片到期后不再阻止切换。 |
| 多张卡、跨标签和到期 | 同一用户的多张卡分别到期，门户只隐藏到期的那一张。最后一张消失后保持独享空状态。退出或换人登录会通知其他标签清屏。首次进入不再误报会话过期。 |
| 不同屏幕宽度 | 测试覆盖 320、375、390 和 1366 像素宽度。窄屏下关键按钮可见，长邮箱可换行，授权弹窗被拦截时仍能从页面继续。 |

集中修复后，Claude Cage 的 Opus 5.5 复审通过，并提出三条非阻断意见。随后收紧了传输要求，修复了在等待设备码时删除资料的竞态，并补充其他管理员的预计等待时间。

补测还发现，快照的服务器时间取整到秒，可能让门户延迟近一秒移除卡片。现已保留毫秒精度。同一台机器的一次 Chrome 对照测试中，页面移除卡片相对截止时间的延迟由 796 毫秒缩短至 18 毫秒。该结果受网络、浏览器调度和休眠影响，不能作为固定的延迟保证。服务端始终在截止时刻按账号过滤。

**最终复审通过。** Claude Cage 的 Opus 5.5 复核了上述三项修改和时间精度，给出 `APPROVE`，未发现阻断项。复审中独立通过了服务端和存储模块的静态检查、三轮独享账号竞态测试和全部 23 项 JavaScript 测试。

运行时需留意两点。数据库繁忙时，登记授权前的复查可能短暂延迟其他设备码的轮询和取消。启用 `-trust-proxy` 后，即使后端启用了 TLS，缺少受信协议头的直连录入也会返回 403。

## 前一轮可重复的检查

```sh
go vet ./...
go test -race -count=1 ./...
go build -o /dev/null ./cmd/accts-server
node --test clients/desktop/tests/*.test.mjs web/tests/*.test.mjs
GOOS=windows CGO_ENABLED=0 go vet ./...
GOOS=linux CGO_ENABLED=0 go vet ./...
(cd clients/desktop && go vet ./... && go test -race -count=1 ./...)
```

以上检查均已在本机通过。JavaScript 共 23 项，其中网页 20 项、桌面端 3 项。根模块和 macOS 桌面模块分别执行了竞态测试。macOS 桌面测试使用较短的临时目录，以免本地通信路径过长。链接器报告部分对象的 macOS 目标版本与链接目标不一致，本次未修改桌面构建设置。

既有预算测试在事件与关闭时间落在同一毫秒时偶发失败。仅调整测试的时间间隔，使其符合左闭右开区间，未改预算计算逻辑。

## 前一轮未验证范围

未进行线上部署或外部账号实登。过期后保留加密记录，未向外部服务吊销授权。实际授权服务是否对目标账号开放设备码、额度响应中的 `account_id` 是否对应授权工作区，以及长周期真实续签仍需在接入时确认。前一轮未验收邀请码、桌面上号或到期后的外部会话清理。本地对 Windows 和 Linux 只做了交叉静态检查，未做桌面实机验证。
