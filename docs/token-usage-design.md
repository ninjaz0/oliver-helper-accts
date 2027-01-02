# Oliver ACCTS 平台账号 Token 用量读取与记录功能设计方案（v1.1 冻结实施版）

> **产品定义**：Oliver ACCTS 在有效托管期间，只读增量采集受支持的本地 Codex 会话记录，按**租户（用户）、设备、平台账号与模型**记录可验证归属的已观测 Token 用量；无法确认归属或个人账号产生的消耗绝不进入平台账本。
> **已拍板产品策略**：
> 1. **平台托管账号默认强制开启**：面向平台托管账号的 Token 用量采集默认开启且强制生效（客户端不提供关闭托管账号统计的开关；仅服务端具备全局停用开关 `enabled`），并在桌面端登录页、设置页及用户门户的显著位置以使用条款/说明明确告知；**本机个人账号严格零采集、零记录、零上传**。
> 2. **旧版 Codex（< 0.179，无 `creator_*` 身份字段）保守默认值**：默认所有 `CODEX_HOME` 视为「混用目录」，拒绝上传无 `creator_*` 的旧版日志并提示升级 Codex ≥ 0.179；仅当用户在本机桌面端主动标记「专用托管目录」或开启「旧版 Codex 估算」（禁止管理员远程下发）时，附加三守卫将旧版日志归入独立 `observed_estimated` 桶（永不并入正式总数），一旦检测到非托管身份立刻自动降级回「混用」。
>
> **设计依据**：基于对 `cc-switch`（v4.0.59）、`magpie`（2026-12-20）、`t3code / OliverBuilder`（本地源码）、`OpenAI Codex`（0.179.0 / main）及 `Oliver ACCTS` 当前 `main` 基线的源码级调研，并经协调者、`claude-cage / claude-opus-5-5` 与 `codex / gpt-6.3-astra` 三轮交叉评审达成冻结共识。

---

## 后续实施补充

以下约定更新了下方冻结设计中的时钟、收尾和健康上报部分。

- 先按文件时间和本机确认区间核对归属，再用该区间的服务器时差换算上报时间。客户端用包含睡眠的运行时间检查时钟跳变，分段保存时差。已入队的时间和去重编号保持不变。服务端按自己的时间及授权记录校验。
- 短暂重连和正常交还时复核托管状态，收尾扫描按回复发生时的确认记录处理。
- 切换登录前限时发送已入队的记录。原用户在同一服务器重新登录，且服务端支持核验原设备凭据时，可按原设备补传。沿用接收期限和队列容量限制。原设备凭据只绑定来源，不能代替有效登录。
- [分类计数](api.md#用量状态中的-gaps) 和 [每日采集统计](api.md#每日采集统计) 仅提供汇总数字。每日统计在本机去重，随读取进度一并保存，服务端按天合并设备快照。自动审查单独排除，旧对话分类只用于分析。未确认目录只报目录数，时间缺口仅统计可核实的部分。

## 一、竞品与上游机制调研结论

| 对比维度 | CC Switch (`farion1231/cc-switch`) | Magpie (`yetone/magpie`) | T3 Code (`pingdotgg/t3code`) | OpenAI Codex 0.179.0 & ACCTS 现状 |
|---|---|---|---|---|
| **采集机制** | 双轨：本地 HTTP/SSE 代理（WS 426 回退）+ CLI 会话日志扫描 | 三轨：本地网关（含双向 WS）`through` + 本地 rollout `direct` + 外部上报 `reported` | 被动扫描 JSONL/ZST + 独立实时 `app-server` 轮次统计 | 无代理下发 `auth.json`；v2 默认 `d.Desktop = nil`，支持多 `CODEX_HOME` 与 `PersonalStash` |
| **Codex 日志数据源** | `token_count` + `token_usage_record`（含远程压缩 #8479） | `token_count` + `token_usage_record` + `compacted`（#695） | `token_usage_record`（优先）+ `token_count` + `thread/sample` | 新版写入 `token_usage_record`、`session_meta.creator_account_id/user_id`（续聊不更新）、`.jsonl.zst`；另有官方 `account/usage/read` → `/backend-api/wham/profiles/me` |
| **Token 口径与去重** | 优先 `last_token_usage` + `limit_id` 签名；旧累计差分曾 6–8x 高估（#3011） | `response_id` 去重 + `last_token_usage`；`cached` 含于 `input`、`reasoning` 含于 `output` | `last_token_usage` 用 `total_token_usage` 校验（`C-P==L`）；过滤零输入零输出 `fill_to_context_window` | 必须同时兼容 0.179+ 请求记录与旧版 `token_count`，严格 `int64` |
| **Fork / 子代理防重** | 加载父线程签名匹配重放前缀 + `forked_from_ordinal_exclusive`（#9420/#9638） | `codex_fork.go` 过滤父线程复制快照与分段续写 | `FORK_COPY_MAX_GAP_MS = 1000` 启发式（实测不过滤会放大 1.85 倍） | Codex Fork 复制行会重打时间戳，不能单靠时间戳判断 |
| **增量扫描与 OS 坑** | 按 `(mtime_ns, size)` 扫描（修复 Windows 活跃文件 `mtime` 不变 #7219）；Claude 用字节 seek + 4KB 尾指纹 | size / header / offset / 前缀摘要增量续读 | `dev:ino` + 字节偏移 + 64B FNV-1a guard + 尾行暂存 + >8MB 流式投影 | Go 在 Windows 默认 `os.Open` 缺 `FILE_SHARE_DELETE`，会阻塞 Codex 重命名/压缩；默认 `bufio.Scanner` 64KB 限制会卡死 |
| **多账号归属** | 非代理统一写入 `_codex_session`；用登录指纹检测旧进程缓存（#7700） | 读取 `creator_account_id/user_id`，冲突或未知标 `session-unknown` | 仅按 Provider+目录+Session；Shadow Home 跨账号共享 `sessions/` | **ACCTS 核心难点**：同 `CODEX_HOME` 混用 Mode A / Mode B / 个人账号，且 Mode B 期间服务端上游探测会遇 `http_401_leased` |
| **存储模型** | 本地 SQLite（明细 + 30 天日汇总 + 游标表） | 追加式 `usage.jsonl` + 32MB 轮转 + 索引缓存 | 版本化 JSON 缓存（v21）+ 92 天保留 | 服务端 `accts.db` 为 `MaxOpenConns=1` + `_txlock=immediate`；已有 `token_events` 为 OAuth 凭据表不可复用 |

---

## 二、多模型三轮研讨关键演进与最终裁决

在 `claude-opus-5-5` 与 `gpt-6.3-astra` 的三轮交叉辩论中，最初的 v0 草案经历了多处重要修正并全部达成收敛：

| 议题 | v0 初始设想 | 研讨中暴露的缺陷 / 反例 | v1.1 最终冻结裁决 |
|---|---|---|---|
| **P0 主数据源** | Agent 本地采集 + 服务端 `profiles/me` 双账本同步上线 | 需求主语是「用户」，上游 `profiles/me` 无法拆分 Mode A 共享租户，Mode B 遇 `http_401_leased`，且新增上游调用增加风控面 | **P0 以 Agent 本地采集为唯一 Token 账本**；服务端仅对现有 `/wham/usage` 成功探测做异步零耦合小时采样（`account_quota_hourly`，纯 `%` 面板）；`profiles/me` 延至 P1 实测后接入 |
| **切号文件水位线** | 切号瞬间遍历 stat 活跃 rollout 文件记录字节偏移 | 同机同钟且 Codex 写盘时才打 `timestamp`；在途请求与旧 `app-server` 缓存均落在水位后；且把文件遍历塞进 `auth.json` 关键路径破坏故障隔离 | **彻底否决切号水位线**；仅保留首次启动 EOF 基线（含 `DiscardUntilLF`）与普通增量游标 |
| **归属证据与 `tenant_certain`** | `applyHome` 的 `phaseManaged` 挂钩；R2 曾提议 `tenant_certain` | `ApplyManagedAuth` 逐 Home 写入可能回滚；v2 下 `d.Desktop = nil` 不重启桌面端；线程创建者 X 之后可能被个人账号恢复，故 `tenant_certain` 仍有泄露反例 | **双证据交集**：`v2Stream.apply` 全部提交后 Core 无锁发布不可变 `Evidence`（双时钟截止）∩ 采集器 15s 只读 `OwnershipProbe`（三步防撕裂读盘）；**P0 拒绝 `tenant_certain`**，Creator 冲突一律本地 `ambiguous` 零上传 |
| **旧版无 `creator_*` Codex** | 只要在托管区间内新建（`>5s`）即可估算 | 反例成立：旧个人 `app-server` 在接管后新建无 Creator 线程会泄露个人用量 | **默认所有 Home 按「混用」拒绝无 Creator 事件**；仅本机用户主动标记「专用托管 Home」或手动开启旧版估算时，附加三守卫归入独立 `observed_estimated`（不计入总数；检测到非托管身份自动降级回混用） |
| **`event_id` 密钥范围** | 设备本机随机盐 HMAC | 本机重建 `usage.db` 或重新登录（生成新 `device_id`）后 `eid` 全变，无法去重；同步盘跨设备重复计数 | **服务端 Vault 免存表派生租户级密钥** `HKDF-SHA256(master_key, info="accts/usage-dedup/v" + ver + "\|" + installation_id + "\|" + tenant_id)`；服务端主键 `(tenant_id, eid)`；跨设备重复时单调事务迁移原设备小时桶至 `device_id="_conflict"` |
| **服务端库与汇总粒度** | 写入主库 `accts.db` + UTC 日桶 | 主库 `MaxOpenConns=1` 写锁竞争会拖慢租约与心跳；90 天后 UTC 日桶无法还原北京时间自然日 | **服务端拆分独立 `usage.db`**；采用普通 ROWID 表 **`usage_hourly`（UTC 小时桶，保留 13 个月）** + 超过 13 个月按平台时区归档 `usage_day_archive`；原始 `usage_event` 保留 90 天、接收窗口 45 天（数学杜绝清理后复计） |
| **模糊用量与隐私边界** | 上报 `ambiguous` 按小时/按日条数 | 归还后切回个人号立即干活，上报模糊条数仍泄露个人使用时间 | **零上传 `ambiguous` 与 `excluded` 的任何明细或条数**；仅上报粗粒度采集覆盖/健康元数据（中断原因合并为 `not_managed` 等粗粒度枚举，时间取整到分钟） |
| **采集开关策略** | 桌面端提供本地开关允许关闭 | 产品要求面向托管账号统一计量并配合使用条款告知 | **托管账号默认强制开启**（仅受服务端 `enabled` 总控），登录页/设置页/用户门户明示条款与范围；本机个人账号严格零采集、零上传 |
| **解析器与行长上限** | 通用 4MB 上限 + `compacted` 入账 + `sequence_anchor` 签名 | `session_meta` 可超 64KB；`compacted` 是恢复快照易误记历史；`sequence_anchor` 随行号变化会导致 `rate_limits` 重放双计 | **分级上限 + `session_meta` 流式解码**（普通 token 行 256KB、`session_meta` 流式跳过大字段或 2MB 兜底、非目标行 64KB 分块零分配排空）；**P0 不解析、不入账 `compacted`**；旧版无 `response_id` 签名去 `sequence_anchor` 改 `(thread_id, total, last)` |
| **客户端持久化与进程隔离** | Agent 本地 SQLite（WAL）+ 同进程 goroutine | 两处 `go.mod` 的 `modernc.org/sqlite` 落入 SQLite WAL-reset 低概率缺陷区间；不等待采集器退出可能引发新旧 Core 双开 `usage.db` 竞态 | 统一升级 `modernc.org/sqlite`（≥ SQLite 3.51.3）；Agent 单写者 `usage.db` 用 **`journal_mode=DELETE` + `synchronous=FULL`**；引入独立非阻塞 **`usage.lock` + `RunID`**，采集器不加入 Core 关机 `wg.Wait()` |

---

## 三、20 个核心潜在问题与定稿解决方案

### 模块 A：架构、数据源与边界（#1 - #4）

| # | 潜在问题 | 根因与危害 | 定稿解决方案 |
|---|---|---|---|
| **1** | **采集架构选型冲突（代理 vs 日志 vs 上游接口）** | 本地代理需实现 Codex 双向 WS 与 `previous_response_id`、改写 `config.toml` 易致 app-server 崩溃（Magpie #4550）、成单点故障并暴露正文；纯上游 `profiles/me` 无法区分 Mode A 租户且 Mode B 遇 `http_401_leased`。 | **零代理、零额外 `config.toml` 修改**。P0 以 Agent 被动只读扫描本地 Codex rollout 为唯一 Token 账本；服务端零额外上游请求，仅异步留存现有 `/wham/usage` 配额小时快照；`profiles/me` 延至 P1 实测后作为账号级补充。 |
| **2** | **客户端不可观测盲区与虚假覆盖率** | `codex exec --ephemeral` 不落盘；Codex 云端任务、普通 ChatGPT 聊天、Remote SSH/WSL/容器不在本机 rollout；强行算「设备合计 ÷ 上游总量」会因口径/时区/延迟差异超过 100% 或为负。 | **P0 严禁计算或展示 Coverage Ratio / 差额**。界面明确口径为「本机 Codex 已观测用量（客户端上报）」，同步展示覆盖区间与采集健康状态（`active`/`partial`/`paused_by_server`/`degraded`/`unsupported`），如实告知不覆盖云端与普通聊天。 |
| **3** | **上游接口演进与单位混淆风险** | Codex Analytics 路径混有 Credits 与 RelativeUsage 单位；`/wham/profiles/me` 字段可为 `null`；新增上游探测增加共享凭据风控暴露面；`internal/oauth/client.go` 中 `parseUsage` 未区分缺失窗口与 0%。 | P0 不新增上游调用。修改 `parseUsage` 增加 `HasPrimaryWindow`/`HasSecondaryWindow` 存在性标记，缺失窗口在 `account_quota_hourly` 存 `NULL`；所有上游用量同步（含 P1 `profiles/me`）**严禁触发 RT 刷新、不占账号锁、不影响健康状态与自动换号**。 |
| **4** | **订阅配额百分比与 Token 数量混算** | 配额权重随模型、缓存、推理强度、Fast 档位动态变化，不可换算为 Token；Mode A 多设备看到的是同一账号共享配额，不可累加。 | 彻底解耦：`usage_hourly` 存 Token 分项；`account_quota_hourly` 存每账号每小时最新百分比快照，管理端仅作为独立 `%` 坐标面板展示，不与 Token 曲线叠加或换算，且租户不可见。 |

### 模块 B：账号归属、多模式与生命周期（#5 - #9）

| # | 潜在问题 | 根因与危害 | 定稿解决方案 |
|---|---|---|---|
| **5** | **同 `CODEX_HOME` 多账号/个人账号混用与挂钩时机错误** | 平台 Mode A/B 与个人号共用 `~/.codex`；`ApplyManagedAuth` 逐 Home 写入（部分失败会回滚），在 `phaseManaged` 挂钩会产生虚假区间；Team 工作区个人号与平台号可能共享 `chatgpt_account_id`。 | **双证据交集模型**：仅在 `v2Stream.apply` 全部 Home 成功 + `verifyFiles` + `saveLife()` 后由 Core 原子发布不可变 `Evidence`（含双时钟截止），切号/清理/个人切换/冲突前立刻冻结；采集器每 15s 调用纯只读 `OwnershipProbe`（`读 marker → 读 auth → 重读 marker` 防撕裂，复用 `ownsAuth`/`isProvenOwnedByGrant`），取连续两次成功观察之间为有效覆盖区间，同时校验 `(creator_account_id, creator_user_id)` 双身份。 |
| **6** | **v2 不自动重启桌面端导致旧进程缓存旧凭据** | 当前 v2 默认 `d.Desktop = nil`；切号后常驻 `app-server`/Desktop/CLI 仍持有旧内存凭据（CC Switch #7700）；旧个人进程在接管后甚至可新建无 Creator 线程。 | 对 Codex ≥ 0.179：严格要求事件落在有效覆盖区间内且 `(creator_account_id, creator_user_id)` **精确匹配**当前托管身份（不引入有泄露反例的 `tenant_certain`），任何不匹配直接判为本地 `ambiguous`/`excluded` 零上传。对 < 0.179 无 Creator 线程：见问题 #7。 |
| **7** | **旧版无 `creator_*` 会话与 T3 Shadow Home 共享 `sessions/` 串台** | T3 Code Shadow Home 各自持有私有 `auth.json` 却软链接共享同一个 `sessions/`；旧版 Codex 会话无 `creator_*`，无法区分来自主 Home 还是影子 Home 或旧个人进程。 | **默认所有 Home 视作「混用」，对无 `creator_*` 的旧版会话一律不上传**（UI 引导升级 Codex ≥ 0.179）。仅当用户**本机主动**勾选「专用托管 Home」或「旧版估算模式」（禁止管理员远程开启）且未检测到共享软链接时，才附加三守卫（无接管前存活 Codex 进程、非派生/Fork 文件、第一方 `originator` 白名单）归入独立 `observed_estimated` 桶（不并入正式总数）；一旦检测到非托管 `auth.json` 身份自动降级回「混用」。同时用物理目录身份（Unix `dev:ino` / Windows Volume+FileID）去重扫描，禁止跟随未知 symlink/junction。 |
| **8** | **首次上线/开启功能时存量历史日志引发“误归属雪崩”** | 已有 `~/.codex/sessions/` 存有数月个人或历史日志；首次设 `offset = EOF` 若落在半行会损坏下次解析；后续突然拷贝进来的旧归档文件也不能当成新会话。 | **高水位基线初始化**：采集器首次初始化某目录或本地 `usage.db` 损坏重建时，将 `horizon` 设为当前时间，记录已有文件当前 EOF；若末尾不是 `\n`，置 `DiscardUntilLF = true` 丢弃至下一换行。只对 `timestamp >= horizon` 且命中有效覆盖区间的事件建账，**严禁回溯历史**。 |
| **9** | **v2 120s 确认窗、崩溃离线、Share `standby` 与迟到补报** | v2 本地确认严格受 120s 双时钟截止限制（不能按服务端 2h 失联补算）；Agent 崩溃期间无法证明磁盘未被替换；同一 Share Grant 可多次 `active ↔ standby`；注销/吊销设备无法通过 `requireDevice`。 | 采集器严格遵守 `Evidence` 的 `DeadlineWall` 与 `DeadlineMono`，崩溃后未确认空窗绝不补算；已确认并入本机 Outbox 的事件允许在 Grant 关闭后宽限期（45 天接收窗）内迟到补报。服务端 P0 校验 `grant.device_id == authed_device` 与 `starts_at <= ts <= coalesce(nullif(closed_at, 0), ends_at) + 120s`（已关闭以实际关闭时间为准，两者为零表示永久授权）；同时在状态变更事务提交后异步尽力写入 `grant_activity_log` 留存切换轨迹（仅辅助解释，不做授权裁决）；设备已吊销则拒绝后续上报。 |

### 模块 C：Codex 日志精确解析与去重（#10 - #15）

| # | 潜在问题 | 根因与危害 | 定稿解决方案 |
|---|---|---|---|
| **10** | **Token 语义误算（缓存与推理重复叠加、零值短路与浮点精度）** | `input_tokens` 已含 `cached_input_tokens` 与 `cache_write_input_tokens`，`output_tokens` 已含 `reasoning_output_tokens`；兼容字段存在零值短路（#8041）；`map[string]any` 默认 `float64` 丢大整数精度。 | 全链路强类型 `*int64` 区分缺失与显式零，存 6 个标准原始字段（`input/cached/cache_write/output/reasoning/reported_total`）+ `semantics = 1`；强制校验 `0 <= cached + cache_write <= input`、`0 <= reasoning <= output`、`input + output > 0`、`reported_total == input + output`（不等记录异常不静默改写）；统一展示 **`observed_tokens = input + output`**（缓存与推理作子项展示，不用 `billable_total` 命名）。 |
| **11** | **旧版 `token_count` 累计交错、限额重放与 `fill_to_context_window` 暴涨** | 累计差分曾致 6–8x 高估（#3011）；`rate_limits` 刷新在不同时间重发相同快照；窗口填满写出 `input=0, output=0, total=40000`。 | 严格过滤 `info == nil` 及 `last.input + last.output == 0`；旧格式状态机维护单调累计校验（`C == P` 忽略、`C < P` 重建基线、`C - P == L` 才采信 `L`，其余跳过并计异常）；绝不对无校验的累计值直接做差。 |
| **12** | **新旧格式混用、`compacted` 恢复快照误记与中途升级双计** | Codex 0.179+ 同时存在 `token_usage_record`、`compacted.latest_token_usage_record` 与 `token_count`；`compacted` 是状态恢复快照（易把基线前或区间外历史重复入账）；同文件升级版本可能先旧后新产生边界双计。 | **三态账本 `LedgerMode (Unknown / Legacy / Request)`**：`LedgerRequest` 下仅采信带非空 `response_id` 的 `token_usage_record.usage`，永久忽略后续 `token_count`（`turn_context` 不重置模式）；`LedgerLegacy` 保留 1 个持久化待定槽（pending，同事务落盘），若紧接出现向量/基线匹配的 `token_usage_record` 则丢弃旧槽并永久升至 `LedgerRequest`，否则空闲 30s 提交。**P0 不解析、不主动入账 `compacted`**（零分配跳过；P1 经实测后评估远程压缩补记，且区分 `snapshot_seen` 与 `counted` 状态）。 |
| **13** | **Fork / Subagent / Revert 复制父会话导致 1.85x+ 虚高** | Fork/子代理复制父会话并重打时间戳（1s 内），若个人历史线程被平台号 Fork，复制的 `response_id` 在平台账本中也是首次出现；Revert 还会产生 `<thread_id>_<rollout_id>` 导致两者不等。 | **归属校验永远先于去重入账**。分别提取 `thread_id` 与 `rollout_id`；解析 `session_meta`（仅采信首条）中的 `forked_from_id`、`source.subagent.thread_spawn.parent_thread_id`、`history_base` 及文件名 `<thread_id>_<rollout_id>`；对新版带 `response_id` 事件核对 `record.thread_id == current_thread_id` 与归属；对旧版无 `response_id` 派生文件在 P0 直接跳过不确定继承段（不靠不稳定的 1s 规则或删 `thread_id` 碰运气）。 |
| **14** | **归档移动（`archived_sessions/`）与 `.jsonl.zst` 压缩/解压重放** | Codex 归档移动路径、压缩为 `.jsonl.zst` 及恢复解压为 `.jsonl` 会改变路径或使物理字节偏移失效。 | 游标按物理文件标识（`file_key = dev:ino` / Volume+FileID）与逻辑 `(thread_id, rollout_id)` 关联；`sessions/` 与 `archived_sessions/` 移动靠文件标识无缝续读；跳过 `.jsonl.zst`，仅统计本次覆盖起点以来修改的非空压缩文件。 |
| **15** | **超大单行 OOM、半行写入、Windows `mtime` 不刷新与文件共享锁冲突** | `session_meta` 可含巨型 `base_instructions`、普通消息含几十 MB 图片 base64；Go 默认 `bufio.Scanner` 64KB 卡死；Windows 活跃文件 `mtime` 不变（#7219）；Go Windows `os.Open` 缺 `FILE_SHARE_DELETE` 会阻塞 Codex 重命名/压缩。 | **分级限流流式读取**：`bufio.NewReaderSize(f, 64<<10)` + `ReadSlice('\n')`；非目标行首块识别后零分配排空至 `\n`；token 事件上限 256 KiB；`session_meta` 用 `json.Decoder` 流式跳过大字段（兜底上限 2 MiB，超限将整文件标 `meta_unreadable` 排除）；单轮预算 16 MiB、64 文件、并发 1。严格分离 `observed_size` 与 `committed_byte_offset`（仅推进至完整 `\n`），以 `(size, mtime_ns)` 或未完预算触发扫描，续读前校验 `file_key` + 头部 4KB + 断点前 64B 保护哈希。Windows 专用 `CreateFileW` 传 `FILE_SHARE_READ \| FILE_SHARE_WRITE \| FILE_SHARE_DELETE`，每轮即开即读即关不长持句柄。 |

### 模块 D：上报同步、服务端性能与跨库运维（#16 - #18）

| # | 潜在问题 | 根因与危害 | 定稿解决方案 |
|---|---|---|---|
| **16** | **服务端 `accts.db` 单连接锁竞争、SQLite WAL 缺陷与清理后重放复计** | `accts.db` `MaxOpenConns=1` 承担核心租约/心跳；旧版 `modernc.org/sqlite` 对应 SQLite 3.50.4 / 3.51.2（含 WAL-reset 低概率并发缺陷）；清理旧明细后重扫会复活双计。 | **服务端与客户端均拆分独立 `usage.db`**，并统一升级 `modernc.org/sqlite` 至包含 SQLite ≥ 3.51.3 的版本（客户端单写者用 `journal_mode=DELETE`）。服务端入库先从 `accts.db` 一次性批量查 Grant 后立即释放主库连接，再在 `usage.db` 单短事务内用 `ON CONFLICT(tenant_id, eid) DO NOTHING RETURNING ...` 幂等落库并按桶内存合并后 UPSERT `usage_hourly`。采用 **接收窗口（45 天）< 明细保留期（90 天）** 数学杜绝清理后重放复计；每小时分批清理 250–500 行，禁止高峰全库 `VACUUM`。 |
| **17** | **跨设备同步重复、时区自然日偏移与毒丸批次阻塞** | 重装/重建 DB 或同步盘拷贝 `~/.codex` 会导致重复上报；长期仅存 UTC 日桶会导致 90 天后无法准确看北京时间自然日；单条非法事件若整批返回 500 会卡死 Outbox。 | **租户级免存表派生密钥**：在 `Vault` 内新增 `HKDF-SHA256(master_key, info="accts/usage-dedup/v" + ver + "\|" + installation_id + "\|" + tenant_id)`，服务端主键 `(tenant_id, eid)`；校验 `key_check` 与 `key_version`（错配返回 `stale_key` 丢弃旧批防双计）。同租户跨设备重复触发单调事务 `UPDATE ... WHERE device_conflict=0 RETURNING device_id`，将原设备小时桶原子迁移至 `device_id="_conflict"`（仅迁一次，后续仅增 `xdev_dup`），payload 矛盾标 `payload_conflict` 不覆盖。长期表用 **普通 ROWID `usage_hourly`（留 13 个月）** + 按平台时区事务压缩至 `usage_day_archive`（存 `timezone` 与 `local_date`）。批接口逐条返回 `accepted / duplicate / rejected / stale_key` 消除毒丸；413 拆批、429 遵 `Retry-After`、401/403 仅停用量上传不注销设备。 |
| **18** | **跨库删除/备份一致性、多租户隔离与轮询接口膨胀** | `accts.db` 删除账号会级联删 Grant；维表若照搬回退为邮箱/主机名的标签会泄露 PII；`authCtx` 中空 `tenantID` 代表平台管理员；往 `/api/state` 塞明细会拖慢全量轮询。 | `usage.db` 无外键；删除账号/设备时**保留历史用量**，展示名从实时主库映射（绝不在 `usage.db` 存邮箱/主机名），找不到显示「已删除账号/设备」；禁止 `INNER JOIN` 吞历史；删除租户时触发异步幂等擦除任务与防重放标记。双库各自用 Online Backup/`VACUUM INTO` 备份并由清单绑定 `installation_id`（存入 `accts.db` `meta`）与 `backup_set_id`。Web 查询拆为独立的 `TenantUsage`（强拒空 `tenantID`）与 `PlatformUsage`，不往 `/api/state` 塞趋势数据。 |

### 模块 E：故障隔离、隐私与可信度边界（#19 - #20）

| # | 潜在问题 | 根因与危害 | 定稿解决方案 |
|---|---|---|---|
| **19** | **与 v2 生命周期的耦合风险及 Windows 同进程退出的双开竞态** | 采集器若共享 `lifeMu`/`opMu`/`codexWriteMu`、走 v2 WS 流、或加入 Core 关机 `wg.Wait()`，可能阻塞 5s 关机预算、拖慢 15s 心跳、甚至挂死授权；但直接不等待退出会导致新旧 Core 交接期双开 `usage.db`。 | **10 条隔离硬约束 + 独立运行期锁**：代码独立包（`internal/usage`、`internal/agentusage`，禁止反向导入 `agent`）；零共享锁，Core 仅 `atomic.Pointer` 无锁发布不可变 `Evidence`；独立 `http.Client`；每个工作 goroutine 独立 `recover`（连续 panic 自动禁用不高速重启）；引入独立非阻塞 **`usage.lock` + `RunID`**（`WHERE meta.run_id = ?` 写守卫），关机优先发 `Stop()` 且**不加入 Core `wg.Wait()`**，新 Core 抢不到 `usage.lock` 仅延后启动采集绝不阻塞授权。书面明确同进程对进程级 OOM/runtime fatal 的残余风险，P2 可演进独立子进程。 |
| **20** | **隐私泄露、用户知情告知与客户端伪造/反作弊边界** | Rollout 含完整代码与 Prompt，甚至 `model`/`response_id`/报错日志或覆盖中断明细都可能夹带隐私；客户端可控，用户可删日志、停采集或伪造合法数值。 | **零正文、零路径、零邮箱、零原始 ID、零模糊事件计数上传**：`model` 经字符集/长度/白名单规范化（未知归 `unknown`）；中断原因粗化为 `not_managed`/`agent_down`/`collector_degraded`/`paused_by_server` 且时间取整到分钟；面向托管账号强制开启并在登录页/设置页/门户明示条款与范围，个人账号零采集零上传。服务端 `tenant_id`/`device_id` 严取认证上下文、`account_id` 严取 `grants` 表，限制单事件上限与设备/租户写速率；所有数据明确标为观测统计，**严禁作为自动扣费或封号唯一凭证**。 |

---

## 四、最终系统架构设计

### 4.1 总体分层与数据流

```mermaid
flowchart TB
    subgraph Client["用户设备 (ACCTS Agent / Wails Desktop Core)"]
        Codex["Codex CLI / Desktop / IDE"] -->|"写入 rollout-*.jsonl"| Sessions["CODEX_HOME/sessions & archived_sessions"]
        Core["internal/agent Core (v2 Lifecycle)"] -->|"1. 提交后无锁发布 Evidence"| Feed["atomic.Pointer Evidence"]
        Core -->|"2. 纯只读接口 (无锁)"| Probe["OwnershipProbe (ownsAuth 双读防撕裂)"]
        Feed --> Collector["internal/agentusage (独立 usage.lock + RunID)"]
        Probe --> Collector
        Sessions -->|"只读增量扫描 (Windows FILE_SHARE_DELETE)"| Collector
        Collector -->|"单事务提交 (游标+状态+Outbox)"| LocalDB["stateDir/usage/usage.db (journal_mode=DELETE)"]
        LocalDB -->|"独立 http.Client 批量上报"| Uploader["Uploader (退避 / 拆批 / 停传保护)"]
    end

    subgraph Server["服务端 Control Plane (cmd/accts-server)"]
        Gateway["Agent Gateway (Bearer)"] -->|"1. 批量校验 Grant 归属 (立即释放)"| MainDB["data/accts.db (MaxOpenConns=1)"]
        Gateway -->|"2. 短事务幂等入库 + 聚合"| UsageDB["data/usage.db (独立连接)"]
        Health["scheduler/health.go (/wham/usage)"] -.->|"非阻塞有界 channel (零额外请求)"| QuotaWriter["异步写 account_quota_hourly"]
        QuotaWriter -.-> UsageDB
        LifeHook["Grant 状态切换提交后"] -.->|"非阻塞异步追加"| ActivityLog["grant_activity_log"]
        ActivityLog -.-> UsageDB
        WebAPI["Web API (PlatformUsage / TenantUsage)"] --> UsageDB
        WebAPI -->|"按需补当前活跃显示名"| MainDB
    end

    Uploader -->|"GET /agent/v1/usage/config\nPOST /agent/v1/usage/batches\nPOST /agent/v1/usage/status"| Gateway
    WebAPI --> AdminUI["/admin/ 管理控制台 (全局视图 + 独立配额%面板)"]
    WebAPI --> PortalUI["/ 用户门户 (仅本租户已观测用量)"]
    LocalDB -->|"IPC 脱敏摘要 (非直连 DB)"| DesktopUI["Wails v3 桌面端 (条款明示 + 状态 + 本机高级选项)"]
```

### 4.2 Go 代码包与依赖边界

```text
internal/
├── usage/                  # 纯领域层（无网络、无 IO、无生命周期依赖）
│   ├── types.go            # 6 维 Token (*int64)、质量枚举、模型规范化
│   ├── codex_parser.go     # 三态 LedgerMode + 分级行长 + 流式 session_meta + pending 槽
│   ├── dedup.go            # 规范编码 + HMAC-SHA256 eid 生成（新版/旧版）
│   └── wire.go             # Config / Batch / Status 传输协议与校验
├── agent/
│   └── usage_bridge.go     # 极薄适配层：发布 Evidence、封装纯只读 OwnershipProbe、生命周期启停入口
├── agentusage/             # 客户端采集运行期（严禁 import internal/agent）
│   ├── runtime.go          # 独立 usage.lock、RunID、recover 监督者、非阻塞 Stop
│   ├── scanner.go          # 物理目录去重、首次 EOF 基线、DiscardUntilLF、增量读取
│   ├── attribution.go      # 双证据交集、覆盖区间、三守卫旧版估算、自动降级
│   ├── db.go               # 本地 usage.db (DELETE 模式, user_version 迁移, 损坏重建)
│   ├── uploader.go         # 独立 http.Client、退避、413 拆批、429/401/stale_key 处理
│   └── files_{unix,windows}.go # dev:ino / Volume+FileID & Windows FILE_SHARE_DELETE
├── usagestore/             # 服务端独立 usage.db 访问层（不调用 store.Open）
│   ├── schema.sql          # 服务端用量表结构与 PRAGMA user_version
│   ├── ingest.go           # 单事务幂等入库、跨设备冲突迁移、按桶内存合并 UPSERT
│   ├── query.go            # PlatformUsage / TenantUsage 查询（强拒空 tenantID）
│   ├── retention.go        # 分批清理 90d 明细、13m 小时桶压缩为日归档、租户异步擦除
│   └── auxiliary.go        # 异步 account_quota_hourly & grant_activity_log 写入器
├── vault/
│   └── vault.go            # 新增 DeriveUsageDedupKey / UsageDedupKeyCheck (HKDF-SHA256)
└── server/
    ├── agent_usage.go      # /agent/v1/usage/{config,batches,status}
    └── usage_api.go        # /api/usage/* 管理端与租户端查询接口
```

---

## 五、核心机制精确规范

### 5.1 双证据归属状态机

1. **Core 不可变证据（`Evidence`）**：
   - 字段：`RunID, Revision (单调递增), Epoch, DeviceSeq, TenantID, DeviceID, GrantID, AccountID, ChatGPTAccountID, ChatGPTUserID, Mode, Active, StartedAt, DeadlineWall, DeadlineMono, Homes[]`（含用于 `ownsAuth` 的只读摘要副本）。
   - 发布点：仅在 `internal/agent/stream_v2.go` `v2Stream.apply` 全部目标 Home 安装成功 + `verifyFiles` 通过 + `life.Op` 清空 + `saveLife()` 完成后（以及已安装租约直接 ACK 和合法 heartbeat ACK 刷新截止时间时），通过 `atomic.Pointer.Store` 无锁发布。
   - 冻结时机：在 `restoreHomes`、`cleanup`、`switchPersonal`、`conflict`、`invalidate` **开始前**立刻发布 `Active = false`；采集器发现 `Revision` 跳跃时立即断开区间，绝不桥接中间空白。
2. **采集器只读盘面校验（`OwnershipProbe`）**：
   - 每 15 秒执行一次（当 `life.Op != nil` 时跳过本轮）。
   - 对每个目标 Home 执行无锁防撕裂三步读：**读 `.accts-managed.json`（记录 `updated_at/generation/auth_sha256`）→ 读 `auth.json` → 重读 `.accts-managed.json`**，两次 marker 一致后复用纯函数 `ownsAuth` / `isProvenOwnedByGrant` 校验归属与 `(chatgpt_account_id, chatgpt_user_id)` 一致性。
3. **有效覆盖区间与事件分类**：
   - 有效覆盖区间 = `Core 已提交激活区间 ∩ 连续两次 OwnershipProbe 成功确认区间 ∩ v2 双时钟有效区间`（新尾部事件等待下一次确认成功再入 Outbox）。
   - 事件落库分类规则：

| 归属档位 | 成立条件 | 上报与展示策略 |
|---|---|---|
| `observed_high` | Codex ≥ 0.179；事件在有效覆盖区间内；`session_meta` 存在 `(creator_account_id, creator_user_id)` 且**双双精确匹配**当前托管身份；通过派生/Fork 校验 | **上报并计入正式总数**（租户 / 设备 / 账号 / 模型） |
| `observed_estimated` | 无 `creator_*` 的旧版 Codex；**仅当本机用户显式启用「专用托管 Home」或「旧版估算」**（非管理员远程开启），非共享软链接目录，且同时通过三守卫（无接管前存活 Codex 进程、非派生/Fork 文件、第一方 `originator` 白名单） | **上报但独立分列「估算（旧版 Codex）」**，任何界面不得并入正式总数；一旦在专用 Home 检测到非托管身份立刻自动降级回「混用」 |
| `ambiguous` | 事件在覆盖区间内但 Creator 不匹配、或处于切号/停机边界、或无 Creator 的混用 Home | **仅本地忽略/保留，绝不上传任何明细或条数** |
| `excluded` | 个人账号区间、非托管状态、`meta_unreadable`、基线前历史 | **本地直接丢弃，零记录、零上传** |

### 5.2 Codex 日志增量解析器规范

- **文件发现与防重**。递归遍历各目标 Home 的 `sessions/` 与 `archived_sessions/`，按物理身份去重并跳过符号链接。只解析 `.jsonl`，忽略历史压缩文件，覆盖期内修改的非空 `.jsonl.zst` 计入压缩文件统计。
- **读取与内存硬上限**：
  - `bufio.NewReaderSize(f, 64<<10)` + `ReadSlice('\n')`；
  - Windows 用 `CreateFileW(..., FILE_SHARE_READ | FILE_SHARE_WRITE | FILE_SHARE_DELETE)`，每轮即开即读即关；
  - 首块（64 KiB）识别非目标类型行直接零分配排空至 `\n`；
  - 目标行分级上限：`token_usage_record` / `token_count` / `turn_context` / `thread_settings_applied` 为 **256 KiB**；`session_meta` 使用 `json.Decoder` 按 token 流式读取白名单字段并跳过 `base_instructions`/`dynamic_tools`（兜底硬上限 **2 MiB**，超限整文件标 `meta_unreadable` 排除）；**不解析 `compacted` 行（零分配排空）**；
- **轮转扫描**。文件清点与内容读取分开。各目录交错加入 `scan_queue`，每轮最多读 16 MiB、64 个文件。游标和排队进度一同提交，未读完的文件轮转续读。归还收尾时固定覆盖区间、文件身份及读取上限，重启后可继续，不把之后追加的个人记录算入原授权。
- **本机诊断**。`backlogFiles`、`oldestPendingAt` 表示积压文件数和最早等待时间。`coverageGapReason` 可为 `closing_incomplete`、`file_unreadable`、`scan_budget` 或 `parse_gap`。
- **半行与替换检测**：仅推进 `committed_byte_offset` 到最后一个完整 `\n`；首次初始化 EOF 不在 `\n` 时设 `DiscardUntilLF = true`；续读前校验 `file_key` + 文件头 4 KiB 哈希 + 断点前 64B 保护哈希，不符或文件缩小则按替换/截断重读（不清空已上传去重事实）。
- **三态账本与幂等键**：
  - `LedgerUnknown → LedgerRequest`（见到带非空 `response_id` 的合法 `token_usage_record`）：只入账 `record.usage`，永久忽略后续 `token_count`，`turn_context` 不重置模式；
  - `LedgerLegacy`（旧版无 `token_usage_record`）：忽略 `info == nil` 与零输入零输出记录，按单调累计校验 `C - P == L` 采信 `L`（回退则 rebase），保留 1 个持久化待定槽（同事务落盘）以消除同文件升级版本边界双计（30s 空闲提交）。
  - 幂等键 `eid`（32 字节二进制）：
    - 新版：`HMAC-SHA256(k_v, len_encode("codex-response-v1", response_id))`
    - 旧版：`HMAC-SHA256(k_v, len_encode("codex-legacy-v1", thread_id, canon(total_6tuple), canon(last_6tuple)))`（不含时间戳与易变行号，防 `rate_limits` 重放双计）。
  - 模型名规范化：限制长度 ≤ 64、仅允许 `[a-zA-Z0-9._:/-]`，去除 `provider/` 前缀与日期后缀；异常或缺失归为 `unknown`。

### 5.3 密钥派生与轮换防护

- `installation_id`（首次建库生成 128-bit 随机 ID）存入 `accts.db` 的 `meta` 表，随主库备份恢复。
- `Vault.DeriveUsageDedupKey(installationID, tenantID string, keyVersion int)` 使用标准库 `crypto/hkdf`（SHA-256），领域信息 `"accts/usage-dedup/v" + itoa(keyVersion) + "|" + installationID + "|" + tenantID`；严禁复用 `Vault.Fingerprint` 路径，严禁将 `master.key` 暴露给 `usagestore` 或客户端。
- `usage.db` 的 `meta` 表记录 `installation_id`、`dedup_key_version`、`key_effective_from_ms`、`key_check = HMAC(HKDF(master, "accts/usage-dedup/check|" + installationID + "|v" + ver), "ok")`。
- 启动自检：若 `key_check` 不匹配（如主密钥更换或跨服恢复），自动递增 `dedup_key_version`、记录新 `key_effective_from_ms = now`，对旧版本且时间早于生效点的批次返回 `stale_key`，客户端丢弃旧队列并上报覆盖缺口，杜绝静默双计。

---

## 六、数据库 Schema 设计（SQLite）

### 6.1 Agent 端 `stateDir/usage/usage.db`

配置：`MaxOpenConns=1`、`MaxIdleConns=1`、`journal_mode=DELETE`、`synchronous=FULL`、`busy_timeout=200ms`、`cache_size=-2048`；目录权限 `0700`（Windows 复用 ACL 加固）；受独立非阻塞 `stateDir/usage/usage.lock` 保护。

表：`meta`、`auth_coverage`、`rollout_cursors`、`usage_outbox`（STRICT 模式，详见 `internal/agentusage/db.go`）。

### 6.2 服务端 `data/usage.db`

配置：`MaxOpenConns=1`、`journal_mode=WAL`（SQLite ≥ 3.51.3）、`busy_timeout=5000`、`_txlock=immediate`；与 `accts.db` 完全分离，零外键、零跨库 `ATTACH`。

表：`meta`、`usage_event`（90 天明细，接收窗口 45 天）、`usage_hourly`（普通 ROWID + UNIQUE，保留 13 个月）、`usage_day_archive`（超 13 个月按平台时区归档日表）、`usage_device_status`、`account_quota_hourly`、`grant_activity_log`、`tenant_erasure_tombstones`（STRICT 模式，详见 `internal/usagestore/schema.sql`）。

### 6.3 跨设备冲突单调幂等事务

当同一租户下设备 B 上报了一个已存在的 `(tenant_id, eid)` 时：
1. 若 `device_id == existing.device_id`：返回 `duplicate`（若 Token 向量不一致则置 `payload_conflict = 1`、不覆盖原值）。
2. 若 `device_id != existing.device_id`：
   - 若核心字段（`account_id / model / inp / cached / cache_write / outp / reasoning`）不一致：置 `payload_conflict = 1` + 记管理员告警，不改聚合桶，返回 `duplicate`。
   - 若内容一致：执行单调原子条件更新 `UPDATE usage_event SET device_conflict = 1, xdev_dup_count = xdev_dup_count + 1 WHERE tenant_id = ? AND eid = ? AND device_id <> ? AND device_conflict = 0 RETURNING ...`；仅当返回 1 行（首次冲突）时，在同一事务内对 `usage_hourly` 扣减首设备桶并累加到 `device_id = '_conflict'` 桶；第 3 台及以上设备再上报仅递增 `xdev_dup_count`、不再迁移。

---

## 七、接口契约与前端展示规划

### 7.1 Agent 网关接口（独立通道，绝不更新 `last_seen_at` 与租约活性）

| 接口 | 认证 | 说明 |
|---|---|---|
| `GET /agent/v1/usage/config` | Bearer | 返回 `{ enabled, keyVersion, dedupKey, acceptWindowSeconds: 3888000, maxBatchEvents: 100, minIntervalSeconds: 30 }` |
| `POST /agent/v1/usage/batches` | Bearer | 请求体上限 `128 KiB`，单批最多 `100` 条事件、最多 `8` 个不同 `grantId`（P0 不启用 gzip 避开解压炸弹）。服务端从认证上下文推导 `tenant_id`/`device_id`，从 `accts.db` 查询授权和额度覆盖记录，校验归属与 `starts_at <= ts <= coalesce(nullif(closed_at, 0), ends_at) + 120s`（已关闭以实际关闭时间为准，两者为零表示永久授权），返回 `accepted, duplicate, rejected, staleKey, keyVersion` 及可选 `deferred`。时钟超前不超过 5 分钟的 A 模式高可信事件暂缓入账，保留原 EID 重试 |
| `POST /agent/v1/usage/status` | Bearer | 上报设备采集状态与粗粒度健康指标（`active`、`partial`、`paused_by_server`、`degraded`、`unsupported`、`covered_seconds_24h`、`gap_not_managed_min`、`gap_agent_down_min`、`oversize_lines`、`unknown_format`、`dropped_outbox`），客户端通常每 5 分钟或状态变化时上报，服务端每台设备每 10 分钟限 12 次 |

### 7.2 Web 管理控制台与用户门户接口（严格遵守零构建 + CSP 契约）

不向 `GET /api/state` 塞趋势或明细，新增独立按需接口（内部强分离 `PlatformUsage` 与强拒空 `tenantID` 的 `TenantUsage`）：
- `GET /api/usage/report` 在同一读事务中返回 `summary, daily, breakdown`，仅支持日粒度。租户限定本人。平台使用 `view=customer` 时须给出 `tenantId`。客户视图隐藏内部账号标签，不可见账号显示租户专属别名。详见[用量报表](api.md#用量报表)。
- `GET /api/usage/summary?from=...&to=...&tz=Asia/Shanghai&includeEstimated=0&tenantId=...&accountId=...&deviceId=...`
- `GET /api/usage/series?from=...&to=...&tz=Asia/Shanghai&granularity=hour|day&includeEstimated=0&accountId=...&tenantId=...&deviceId=...`
- `GET /api/usage/breakdown?by=tenant|account|device|model&from=...&to=...&tz=Asia/Shanghai&includeEstimated=0&tenantId=...&accountId=...&deviceId=...`
- `GET /api/usage/devices?tenantId=...`（按权限返回设备采集状态。`lastSyncAt` 为同步时间，`statusReportedAt` 为状态报告时间，收到用量批次不能代替采集健康确认）
- `GET /api/admin/accounts/{id}/quota-history?from=...&to=...`（仅平台管理员）：返回 `account_quota_hourly` 独立百分比序列。另含 `quota_history` 的分段记录（独享和号池，保留 35 天）。这张表的写入、转入旧记录和清理见 `internal/usagestore/quota_history.go`。
- `POST /api/admin/tenants/{id}/usage/erase`（仅平台管理员）：触发租户历史用量异步幂等擦除。

### 7.3 三端 UI 呈现原则

服务端按模型重新汇总现有小时桶和归档日桶，历史明细和去重键保持原样。自动安全审查单独汇总，见[个人套餐费率](a-mode-quota.md#个人套餐费率-personal-202701)。

- **管理控制台（`/admin/`）**：新增「用量」页签——支持按租户、账号、设备、模型筛选（默认北京时间自然日），正式总数与「估算（旧版 Codex）」清晰分列；按电脑显示「正常」「没在用」「有漏记」（只列没移除的电脑，只有真的少记才用警告色）与跨设备冲突提示；账号详情或用量账号视图提供独立「上游额度使用率（%，非 Token）」面板，不混算、不算覆盖率。
- **用户门户（`/`）**：展示**本租户名下已观测用量**（汇总卡片 + 按日趋势 + 设备/模型分布），严禁显示上游账号总用量或其他租户数据。页面不写统计口径，也不显示设备采集状态，这两样只在管理控制台和本文里。
- **桌面客户端（Wails v3）**：
  - **登录窗口**：在登录说明中明确告知使用平台托管账号期间自动统计可验证的 Codex Token 用量，本机个人账号完全不采集。
  - **设置 → 通用（「统计与隐私」区）**：展示托管账号用量采集状态（面向托管账号默认强制开启，界面只写「只统计用量，不读取提示词和代码」，实际范围是 Token、模型和时间，绝不上传提示词、代码、路径与个人账号数据）、最近同步时间与状态；显示积压文件、最早待处理时间和采集缺口。旧版估算默认关闭，macOS 可在目录菜单单独标记专用托管目录，检测到非托管登录后自动降级。

---

## 八、P0 必过验收测试清单

- [ ] 同一响应同时出现 `token_usage_record`、`token_count`、重发限额快照 → 仅计 1 次
- [ ] 同一线程两个真实请求 Token 6 维完全相同 → 计 2 次；累计回退 / `fill_to_context_window` → 零虚假高峰
- [ ] 切号前旧进程请求、切号后落盘 / 个人线程被平台号 Fork → 不污染平台账号、零上传个人消费
- [ ] 多 Home 局部写入失败回滚 / 同账号 AT·RT 轮换 / Grant `active ↔ standby` 切换 → 覆盖区间严格准确
- [ ] 100 MiB 单行图片/工具输出夹在正常记录中 → 内存稳定受控且后续事件正常解析
- [ ] Windows 并发读活跃文件同时触发重命名/压缩 → 零共享冲突（编译与单元测试验证）
- [ ] 本地 `usage.db` 损坏 / 采集器 panic / 上报持续 429·503 / 核心关机 5s 预算 → 主授权路径耗时与正确性零受影响
- [ ] 跨设备同步重复上报 `A → B → C → A` → 租户总量恒为 1x，设备维度准确迁移至 `_conflict` 仅 1 次
- [ ] 诊断导出与报错反馈审计 → 零 Prompt、零代码、零路径、零邮箱、零原始 ID、零去重密钥
