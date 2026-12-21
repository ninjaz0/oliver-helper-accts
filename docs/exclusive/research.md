# 独享上号器调研依据

调研日期为 2026-12-21。本地对照从 `42ec234` 开始，复核及既有自动化测试使用 `faee624`。以下区分开源项目已有行为、ACCTS 现状与产品建议。未使用真实用户账号测试第三方服务。

[回到产品方案](README.md) · [30 项验收](risks.md)

## 九个开源项目

| 项目与一手依据 | 实现里有用的细节 | 对本产品的取舍 |
|---|---|---|
| **authentik** · [邀请文档](https://docs.goauthentik.io/users-sources/user/invitations/) · [注册阶段](https://github.com/goauthentik/authentik/blob/23810d7548c5a3ee7b11d6064a929c2dd8b961ca/authentik/stages/invitation/stage.py#L35-L75) · [过期复盘](https://docs.goauthentik.io/security/advisories/GHSA-ch7q-53v8-73pc) | 邀请能限制注册流程、有效时间和使用次数。过去只依赖后台清理，会延长已过期邀请的可用时间 | 仅在提交注册时核销，按服务端当前时间判断。与创建用户一起提交，保留审计，不把邀请码放入 URL。对应 01–03 |
| **Zulip** · [角色及邀请检查](https://github.com/zulip/zulip/blob/32b2ed58181fcde5bfa717df19e9901de32a4e71/zerver/views/invite.py#L45-L91) · [批量撤销](https://github.com/zulip/zulip/blob/32b2ed58181fcde5bfa717df19e9901de32a4e71/zerver/lib/invites.py#L43-L55) | 核对组织、邀请人、授权角色和状态，能批量让同一邀请人的邀请码失效 | 只让具备权限的管理员发码，注册只能成为普通用户。可按批次或发码人停用未核销的码。对应 01、04 |
| **Snipe-IT** · [指派对象检查](https://github.com/grokability/snipe-it/blob/10b8df53a98a5ce94655e33de786ac6378f6ff8b/app/Http/Controllers/Assets/AssetCheckoutController.php#L89-L121) · [事务中再次确认可分配](https://github.com/grokability/snipe-it/blob/10b8df53a98a5ce94655e33de786ac6378f6ff8b/app/Http/Controllers/Assets/AssetCheckoutController.php#L216-L240) | 在提交时重新检查可分配性，防止两名管理员同时分配同一件资产 | 沿用指派和复查的思路。SQLite 使用事务、条件更新与唯一索引。登录资料一旦展示，不能沿用硬件归还后立即转交的做法。对应 07–11、20 |
| **OpenBao** · [TOTP 引擎](https://openbao.org/docs/secrets/totp/) · [参数说明](https://openbao.org/api-docs/secret/totp/) | 配置验证器、读取当期动态码可使用不同权限。能按条目控制读码并审计，支持周期和位数 | 采用服务端保管、只返回当期码的模型。首版可以在已有 Go 服务中隔离处理，不要求另部署一套基础设施。对应 14–17 |
| **KeePassXC** · [动态码窗口](https://github.com/keepassxreboot/keepassxc/blob/2.7.10/src/gui/TotpDialog.cpp#L36-L95) · [剪贴板](https://github.com/keepassxreboot/keepassxc/blob/2.7.10/src/gui/Clipboard.cpp#L40-L106) | 分组显示数字、按周期更新，复制时取当前码。清理前检查剪贴板内容 | 桌面端显示剩余秒数，跨周期重新请求，切卡取消未完成的复制。已完成的复制留出粘贴时间。对应 16–18、23 |
| **Bitwarden** · [敏感字段复制](https://github.com/bitwarden/clients/blob/728d2c3961561b619aedf3ed7ea9d1a02439d59a/libs/vault/src/services/copy-cipher-field.service.ts#L168-L198) · [重验的边界](https://bitwarden.com/help/master-password-re-prompt/) | 复制验证码有专门分支，先判断是否需要重新验证，再取得当前码。界面重新验证本身不提供存储加密 | 将显示密码、显示动态码和复制分开授权。不能先把秘密放进通用快照再用圆点遮住。对应 14–18 |
| **Ente Auth** · [离线库与换机](https://ente.com/help/auth/features/offline-mode) | 本机加密库依赖设备安全存储，重装、换机、遗失密钥都涉及恢复 | 比较本机保管与服务端保管的代价。为让用户装好软件就能使用，建议第一版不在设备长期保存种子或密码，换机只需重新核验设备。对应 12、19 |
| **OpenAI Codex** · [App Server 协议](https://learn.chatgpt.com/docs/app-server#6-rate-limits-chatgpt) · [账号](https://github.com/openai/codex/blob/37c4a209808a03963c1d4384cd1c64c4d2bac26f/codex-rs/app-server-protocol/schema/typescript/v2/Account.ts) · [查询入参](https://github.com/openai/codex/blob/37c4a209808a03963c1d4384cd1c64c4d2bac26f/codex-rs/app-server-protocol/schema/typescript/v2/GetAccountRateLimitsParams.ts) · [返回值](https://github.com/openai/codex/blob/37c4a209808a03963c1d4384cd1c64c4d2bac26f/codex-rs/app-server-protocol/schema/typescript/v2/GetAccountRateLimitsResponse.ts) | 查询依赖已登录上下文，入参没有任意账号选择器。响应里的账号 ID 和普通使用许可均可能缺失 | 显示密码、打开登录、确认外部身份和查询额度分开处理。只有可确认来源的账号才展示该账号读数。对应 22、25–30 |
| **CodexBar** · [多账号视图约定](https://github.com/steipete/CodexBar/blob/3e3ddb8e86bdc4f15bda99a27ee9294bdeea7c31/docs/dashboard-api.md#L324-L340) | 每份记录有独立 ID，当前选择与外部登录分开。已保存的读数以账号和工作区匹配，错配保留空行，错误按卡隔离 | 选择器切换整张卡，分别保留更新时间和错误。任何来源不明的数据都不能拿另一卡补齐。对应 21–26、30 |

## 哪些上游事实会改变设计

- [ChatGPT 与 Codex 共享额度说明](https://help.openai.com/en/articles/20001625-understanding-chatgpt-and-codex-shared-usage-limits)列出 Plus 的五小时和周窗口，Pro 100、200、500 为周窗口。按这套口径显示**剩余百分比和重置时间**。额外积分、单模型限制、旧 A 模式个人预算都不混进主进度条。
- [窗口类型](https://github.com/openai/codex/blob/37c4a209808a03963c1d4384cd1c64c4d2bac26f/codex-rs/app-server-protocol/schema/typescript/v2/RateLimitWindow.ts)、[额度类别](https://github.com/openai/codex/blob/37c4a209808a03963c1d4384cd1c64c4d2bac26f/codex-rs/app-server-protocol/schema/typescript/v2/RateLimitSnapshot.ts)和[增量更新](https://github.com/openai/codex/blob/37c4a209808a03963c1d4384cd1c64c4d2bac26f/codex-rs/app-server-protocol/schema/typescript/v2/AccountRateLimitsUpdatedNotification.ts)表明时长、重置时间和窗口可空，增量会遗漏字段。收到增量后可合并触发一次完整读取。禁止按主次顺序推断窗口含义。
- [多账号切换说明](https://help.openai.com/en/articles/20001068-using-multiple-chatgpt-accounts-on-web-and-mobile)描述了网页与手机端的账号切换及工作区区别。[认证说明](https://learn.chatgpt.com/docs/auth)区分各端身份。不能由网页已打开、一个工具已经登录或一个进程重启推断其他应用都切换成功。
- [登录方式说明](https://help.openai.com/en/articles/7426629-why-cant-i-log-in-to-chatgpt)及[多因素验证说明](https://help.openai.com/en/articles/7967234-managing-multi-factor-authentication-mfa)表明，并非每个身份都有独立密码和验证器动态码。OAuth 成功也不会交付验证器种子。缺字段需在录入和交付前给出明确提示。
- [网站身份文档](https://developers.openai.com/siwc/website)中的稳定身份基于完成验证的签发者、客户端和主体标识。仅凭邮箱、工作区名、客户端自报或未验证的令牌内容，无法证明两个外部身份一定相同。不同来源的 ID 没有已证实映射时不做自动关联。
- [官方会话管理](https://help.openai.com/en/articles/8304786-keeping-your-openai-account-secure)是独立操作，外部会话退出可能有延迟。禁止把 ACCTS 卡片过期显示成第三方已全部登出。
- [RFC 6238](https://datatracker.ietf.org/doc/html/rfc6238)给出动态码的时间口径和正确性向量。[OWASP 短时令牌](https://cheatsheetseries.owasp.org/cheatsheets/Forgot_Password_Cheat_Sheet.html)、[访问控制](https://cheatsheetseries.owasp.org/cheatsheets/Authorization_Cheat_Sheet.html)和[日志](https://cheatsheetseries.owasp.org/cheatsheets/Logging_Cheat_Sheet.html)支持单次限时、逐请求校验及秘密排除。[Windows 剪贴板](https://learn.microsoft.com/en-us/windows/win32/dataxchg/clipboard-formats#cloud-clipboard-and-clipboard-history-formats)提供排除系统历史和云同步的标记，无法约束所有第三方工具。

## 本仓库需要留心的差异

| 已核对的入口 | 对设计的影响 |
|---|---|
| [门户路由](../../internal/server/server.go) · [下载路由](../../internal/server/releases.go) · [门户页面](../../web/index.html) | 已支持登录和公开更新下载。新增邀请码注册和成功页即可。下载限制与软件登录权限分开考虑 |
| [数据库和创建用户](../../internal/store/store.go) · [设备登记](../../internal/store/devices_grants.go) | 现有数据库最多一条连接，创建用户会自己开事务。核销时应抽出事务内的创建逻辑，避免重入。现有设备码给已存在的用户登记设备，不能兼作注册邀请 |
| [表结构](../../internal/store/schema.sql) · [使用模式](../../internal/store/access_modes.go) · [跨池直发](../../internal/store/pool_expiry.go) | 旧固定单号只约束用户的目标，独占租约约束设备。账号表要求加密令牌，账号模式和用户模式均有枚举检查。没有任何一项单独表达“一人多号、每号一人” |
| [设备登录及证书注册](../../internal/server/agent_gateway.go) · [自动分配](../../internal/scheduler/access.go) | 旧实现先写设备再处理协议分支，旧密码登录还可能触发自动分配。独享用户在落库前检查登录版本与能力，旧接口、直发、托管、旧采集都要有服务端限制 |
| [现有保险库](../../internal/vault/vault.go) · [身份解析](../../internal/oauth/jwt.go) | 原保险库存放 OAuth 令牌，不会自动得到上游密码或验证器。现有 JWT 解码函数明示不做签名校验，不能独立充当身份核验依据 |
| [窗口广播](../../clients/desktop/app.go) · [桥接约定](../../clients/desktop/bridge.go) · [切换动作](../../internal/agent/ipc.go) | 现有主面板宽 336、高度上限 560。普通快照广播给多个窗口，桥接层约定不返回秘密。原切号有副作用。新增只查看的选卡动作与受控的敏感显示区 |
| [现有查额和解析](../../internal/oauth/client.go) · [候选列表](../../internal/store/accounts.go) · [健康处理](../../internal/scheduler/health.go) · [调度器](../../internal/scheduler/scheduler.go) | 服务端已有依赖有效授权的按号读数和缓存。候选含租约中账号，但刷新权在设备时遇到 401 不能由服务端续签。旧处理还会写健康状态、采样并可能触发换号扫描。仅借用解析、去重和缓存思路，独享卡走独立读取流程，既有内部接口不视为稳定的公开承诺 |

## 多设备登录为什么要单独建模

1. [OAuth 令牌分工](https://www.rfc-editor.org/rfc/rfc6749.html#section-1.5)中 AT 用于访问资源，RT 用于获取新的 AT。[Codex 登录态维护说明](https://learn.chatgpt.com/docs/auth/ci-cd-auth#operational-rules-that-matter)以自动化任务为例，提醒同一份登录缓存只给单台机器或串行任务使用。结合 [OAuth 刷新令牌轮换规范](https://www.rfc-editor.org/rfc/rfc9700.html#section-4.14.2)和 [Codex 对旧 RT 重用的处理](https://github.com/openai/codex/blob/37c4a209808a03963c1d4384cd1c64c4d2bac26f/codex-rs/login/src/auth/manager.rs#L1986-L2008)，不能将一次登录复制成两份独立续签的授权。两次得到的字符串不同也不能证明独立，可能仅是同一会话的前后两代。
2. [Codex 刷新前重读](https://github.com/openai/codex/blob/37c4a209808a03963c1d4384cd1c64c4d2bac26f/codex-rs/login/src/auth/manager.rs#L3698-L3754)、[轮换提交](https://github.com/openai/codex/blob/37c4a209808a03963c1d4384cd1c64c4d2bac26f/codex-rs/login/src/auth/manager.rs#L1866-L1903)和[存储锁](https://github.com/openai/codex/blob/37c4a209808a03963c1d4384cd1c64c4d2bac26f/codex-rs/login/src/auth/storage.rs#L191-L224)能减少部分本机竞争。存储锁保护提交，不证明网络刷新全程互斥，更不协调多台机器。需要按目标版本实测桌面端和 CLI 的凭据存储及并发行为。
3. [实验性多账号说明](https://github.com/openai/codex/blob/37c4a209808a03963c1d4384cd1c64c4d2bac26f/codex-rs/app-server/README.md#L1277-L1322)在所查版本里限制可添加的用户数，添加不会自动切换，切换只支持当前用户的工作区，通用退出会影响全部已保存的登录。它不能直接替代 ACCTS 的多账号选择器。遇到额外登录记录时必须保护其他身份，不允许用退出全部实现单号到期。
4. [旧账号重新登录](../../internal/store/accounts.go)会撤销该账号的其他授权，[旧租约发放](../../internal/scheduler/scheduler.go)和[归还确认](../../internal/store/lease_return.go)修改账号级刷新权。新增电脑必须走「追加设备授权」。新会话要有自己的持有者、代次和归还记录。旧表的唯一索引继续保护旧用户。
5. [现有设备列表](../../internal/store/devices_grants.go)和[设备状态](../../internal/server/agent_gateway.go)可能继续向设备返回归还中租约的邮箱。用户明确要求到期后整卡消失，故展示必须来自单独的有效归属查询。后台清理只保留必要的内部编号和处理状态。
6. [切换入口](../../internal/agent/ipc.go)、[本地清理](../../internal/agent/lifecycle.go)、[个人备份恢复](../../internal/agent/codex.go)和[桌面退出重开](../../internal/agent/desktop_transition.go)证明现有思路可以复用。对已确认归属的登录才执行替换、恢复或删除。[默认桌面控制器](../../internal/agent/desktop_restart.go)及 [macOS 实现](../../internal/agent/desktop_control_darwin.go)目前仅在 macOS 上自动执行。Windows 首先保证能在用户正常退出后重试，自动化能力另做实机验证。
7. [本地授权时限](../../internal/agent/stream_v2.go)现有实现把进程内有效确认上限设为 120 秒，并按服务器给出的更早截止缩短。过期时清理，回拨时失效。新设计复用这种保护，但新增账号本身的截止秒和独立的数据可见性规则，不能依赖下一次后台扫描。

## 讨论后调整了什么

三位 GPT‑6.3 Astra 分别调研门户及归属、凭据及动态码、多账号及额度。另由 GPT‑6.3 Astra 和 Claude Cage 的 Opus 5.5 对照本仓库交叉评审，根据用户答复再次核对多设备、查额和回收。

| 分歧 | 依据与采用的方案 |
|---|---|
| 让用户自行配置本机资料，还是管理员在后台提前准备 | 本机保管无法保证新设备打开就显示资料。采用管理员预录、后台登录、服务端保管当期码的生成材料，用户登录后直接看到当期码 |
| 每台电脑先登录才能查看额度，还是后台统一查额 | 现有服务端能按有授权的账号读取。采用分配前后台核验，同号共用读数。旧健康探测和换号副作用需要拆开 |
| 选卡只看资料，还是还要完成真正的上号 | 首版保留两件事。选卡整张切换，点击上号实际切换本机 ChatGPT 桌面端与 Codex CLI，各端单独验证 |
| 一份 RT 能否供多台电脑使用 | 旧租约是单设备。用户确定单机和多机都用 RT。每个账号的首台使用后台授权，其余电脑由用户在本机完成一次独立登录。每份授权同时只有一个续签方。能否独立续签和清理是发布门槛 |
| 后台要不要永远保留另一条能刷新的会话 | 首分配在移交前完成读取。移交后选一个可核验的来源更新额度，来源不可用则展示带时间的旧值或待更新。首版不要求管理员为查额再登录一次，也不与设备争用同一条授权 |
| 必需窗口归零，或预绑多号只有部分通过 | 用户确定剩余 0% 是有效读数，管理员看过耗尽和重置提醒后仍可发号。临时读不到的账号由同一用户独占等待，其他合格账号先发，恢复后单独补发 |
| 到期保留脱敏卡还是彻底移除 | 用户选择彻底移除。用户界面即刻失去可见性，设备回收在后台逐台跟进，未确认不报成功 |

## 本轮实际验证

在独立临时目录用 Go 1.26.0 和模拟服务运行 24 个现有用例，19 个来自客户端、4 个来自存储、1 个来自调度，全部通过。重点覆盖[换号](../../internal/agent/ipc_test.go)、[恢复与误删保护](../../internal/agent/codex_test.go)、[离线与重启规则](../../internal/agent/offline_desktop_test.go)、[归还和失败重试](../../internal/agent/agent_test.go)、[单刷新者和到期分类](../../internal/store/store_test.go)及[在途轮换](../../internal/scheduler/scheduler_test.go)。桌面进程是测试替身。

在临时 SQLite 数据库中对建议的事务约束做了独立模拟。分别用 50 个并发请求核销同一码、补发同一个预留、竞争同一手动分配和认领同一份首台授权，每组都只有一次成功。重名、提交前故障、读取版本改变、到期及撤销均未错误交付。此结果只覆盖设计模型，正式服务还需重新验收。

[交互样稿](prototype.html)在 320、380、728 像素宽度下检查了普通码、预绑与部分补发、必需窗口归零、设备限制、两机分别首次登录、跨卡切换、失焦、离线、读数跨重置点、切换中到期与精确截止。使用虚构数据和可控时钟，上号、换号与回收均为界面模拟。没有验证任何真实 RT、真实桌面进程、Windows 整机行为或生产环境。

邀请码 48 小时、密码展示 15 秒等细节属于可调建议。各客户端组合的登录成功判据及额度来源仍需在开发阶段做真实兼容性验证。
