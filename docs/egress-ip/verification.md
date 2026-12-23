# 出口 IP 的 30 项验收记录

[设计](README.md) · [验收标准](risks.md) · [部署与维护](operations.md)

2026-12-22 · 分支 `feat/egress-ip-reporting` · 尚未上线

首版只启用 IPv4（2026-12-22 决定）。IPv6 的逻辑仍由下列测试覆盖，但不需要在上线前做外网验证。

「自动」指有自动测试覆盖，随 CI 在 macOS、Windows、Linux 上运行。「实跑」指用真实程序在隔离环境跑过。「待」指需要真机、真实网络或生产入口才能确认，上线前逐项补上。

| 编号 | 状态 | 依据 | 还需确认 |
|---|---|---|---|
| 01 未登录不采集 | 自动、实跑 | `TestEgressFollowsTheLogin` 登录前 33 秒无任何请求，登录当刻首轮，退出后 60 秒无请求。`TestEgressNoticesALoginByItself` 没有通知也会在 5 秒内发现身份变化。`TestObserveEgressWithoutLogin` 未登录不写文件。`TestEgressReachesTheHistory` 全链路 | — |
| 02 与托管无关 | 自动 | `TestEgressLoginFollowsCore` 各种连接状态，`TestEgressReachesTheHistory` 从未托管的设备，`TestReportsHaveNoSideEffects` 不改变业务状态 | 真机依次走完开启、切换、停止、归还 |
| 03 托盘与完全退出 | 自动、实跑 | 正常退出即结束会话，强杀后 9 秒出现断档，重启后 0.05 秒内恢复 | Windows 托盘、macOS 菜单栏真机 |
| 04 macOS 交接 | 自动、实跑 | `TestEgressHandover`、`TestEgressHelper`、`TestObserveEgressUntilTheShellEnds`、`TestReplacedSessionContinuesTheTimeline`、`TestQuickRestartContinuesTheRecords`、`TestMacObservesExitAddresses`。在 Mac 上用真实程序连续切换 10 次，30 次接棒无双采、无虚假换址和断档、无残留进程。强杀界面进程后辅助进程 12 毫秒内退出，结束接口无响应时 1.5 秒 | 已签名应用的登录项开关 |
| 05 切换用户不串户 | 自动 | `TestEgressFollowsTheLogin` 含前一用户迟到的 IPv6，`TestSignedOutDevicesStopAtOnce` | — |
| 06 撤销、暂停、过期票 | 自动 | `TestEligibilityIsCheckedEveryTime`、`TestRevocationWinsOverReportsUnderWay`、`TestRevocationRacesReports`、`TestTicketLifetime`、`TestEgressRenewsItsTickets` | — |
| 07 只看 ACCTS 入口 | 自动 | 模拟网络中出现任何其他目标即失败。页面注明「ACCTS 入口观测」和分流限制 | 分流环境真机 |
| 08 每轮每族一次请求 | 自动 | `TestEgressKeepsItsPace` 每族 12 轮 12 次，协商单独计数。`TestEgressWithOneFamily` 只有 IPv4 时每轮一次 | — |
| 09 入口配置有误 | 自动、实跑 | `TestEntrySelfCheckFindsMistakes` 8 种错误，`TestEntrySelfCheckReadsPublishedRecords` 解析。用真实 Caddy 和 nginx 跑通文档中的配置，漏加来源头时能报出 | 正式入口从外网核验 |
| 10 单栈与转换网络 | 自动 | `TestOneFamilyWithoutEntry`、`TestSourceOfAReport` 按实际族核对，错族不入库。`TestEgressBehindATranslatingGateway` 纯 IPv6 网络经转换网关到达 IPv4 入口，`TestEgressStartsOverAtOnceWithOneFamily` 单栈设备的恢复速度 | 真实的 NAT64 网络 |
| 11 代理 | 自动 | `TestEgressGoesThroughTheProxy` 仅 IPv4 的 CONNECT 和 SOCKS5 代理到 IPv6 入口，故障不直连，`TestEgressChecksTheEntryCertificate` | 系统代理和代理例外真机 |
| 12 换址及时出现 | 自动、实跑 | `TestEgressKeepsItsPace` 每轮新连接，`TestEveryChangeAndGapIsKept`。实跑换址在下一轮出现 | — |
| 13 伪造来源 | 自动 | `TestSourceOfAReport`、`TestEgressSettings`，自检每 5 分钟发送伪造头 | 正式反向代理 |
| 14 规范化与特殊地址 | 自动 | `TestPublicNormalisesAndFiltersAddresses`、`TestInvalidSamplesNeverReachTheDatabase` | — |
| 15 凭据不外泄 | 自动 | 模拟入口检查无主凭据、Cookie、证书，`TestEgressEntryCannotRedirect`、`TestTrustedEntryOnlyAllowsNamesDerivedFromTheServer`、`TestTicketsOpenNothingElse` | — |
| 16 固定节拍 | 自动 | `TestEgressKeepsItsPace` 分别卡住拨号（含解析）、握手、响应，`TestEgressGivesUpOnASilentProxy` 卡住代理的 CONNECT 和 SOCKS5 协商 | — |
| 17 休眠与限流 | 自动 | `TestEgressAfterSleep`、`TestEgressSkipsMissedRounds`、`TestEgressHonoursRateLimits`、`TestEgressNegotiationLimitHolds`、`TestEgressOutage`、`TestEgressAnswerCutOff` | 真机合盖休眠 |
| 18 去重与迟到 | 自动 | `TestFamiliesSettleIndependently`、`TestRoundsOutsideTheScheduleAreRefused` | — |
| 19 单族失联 | 自动 | `TestFamiliesSettleIndependently`、`TestSecondFamilyMayFollowUntilTheEarlierDeadline` | — |
| 20 两族都没有请求 | 自动、实跑 | `TestSilenceOpensOneGapFromTheFirstMissingRound`、`TestStoppingOnPurposeLeavesNoGap` | — |
| 21 短暂切换 | 自动 | `TestEveryChangeAndGapIsKept` 含设计稿中的示例表 | — |
| 22 断档前后同址 | 自动、实跑 | 同上，恢复后另起一段 | — |
| 23 崩溃与写入失败 | 自动、实跑 | `TestRestartRestoresTheTimeline`、`TestClockPutBackBeforeARestart`、`TestClockCorrectionKeepsRecordsInOrder`、`TestSweepAlwaysEnds`、`TestBusyDatabasesRefuseReports`、`TestOverloadIsRefusedInsteadOfQueued`、`TestFullDiskIsNotConfirmed`。负载中强杀服务端 8 次，4,718 个已确认样本全部在库，无重复和残缺记录 | — |
| 24 地区 | 自动、实跑 | `TestRegionIsKeptPerSegment`、`TestDamagedOrMissingFileKeepsTheLastValidOne`、`TestInstallValidatesAndKeepsThePreviousFile`、`TestCorruptBytesNeverPanicOrHang`。用 2026 年 12 月的真实 DB-IP 库实跑安装、20 万次随机查询和 18 个已知地址 | — |
| 25 180 天 | 自动 | `TestWindowCutsRecordsAndEarlierAddresses`、`TestOpenRecordsSurviveTheRetentionLimit`、`TestShorterRangeShowsWhatReachesIn`、`TestCurrentKeepsWithinTheRetention`、`TestPagesWhileTheWindowMoves`、`TestHistoryMatchesASimpleFilter` 随机历史对比 | — |
| 26 注销与删除 | 自动 | `TestDeletedUserBecomesUnreadableAtOnceAndIsErased`、`TestDevicesWithoutRecordsAreRemovedCompletely`、`TestAdminReads` | — |
| 27 权限 | 自动 | `TestAddressesAndTicketsDoNotLeak`、`TestAdminReads`、`TestHistoryRejectsMixedQueries` | — |
| 28 日志与缓存 | 自动、实跑 | `TestAddressesAndTicketsDoNotLeak`、`TestEveryAccessLeavesARecord`。浏览器实跑确认不写存储和 URL，退出后页面无地址 | 正式反向代理的日志 |
| 29 页面 | 自动、实跑 | `web/tests/egress.test.mjs`。浏览器实跑刷新节拍、隐藏暂停、翻旧页提示、展开与选中保持、迟到响应、断网恢复，宽度 320 至 1440 | — |
| 30 容量与兼容 | 实跑 | 1000 台稳态、同刻启动、全换址零丢失，见[容量](operations.md#容量)。新客户端连接 0.5.1 服务端正常 | 正式环境的握手、流量和客户端能耗 |

## 与设计稿的出入

- **没有开关，也不弹提示。** 0.7.0 去掉了 `-egress-enabled` 和小窗、设置窗里的一次性提示，只在设置里保留一行说明。缺少入口时管理台显示异常。上报循环内部出错后自己恢复，不用等软件重启。见 `TestObservationWithoutEntry`、`TestEgressStartsOnceTheServerObserves`、`TestEgressNetworkChange`、`TestEgressContainsPanics`。
- **只观测 IPv4。** 见上。设计稿中的双入口域名、防火墙和 AAAA 记录首版都不需要。
- **首轮放宽到 5 秒。** 每个会话的第一轮要先建立到入口的连接，允许在会话就绪后 5 秒内到达，之后各轮仍为预计时间加 3 秒。
- **新增「未观测到」。** 本次运行开始后一直没有收到某族的样本，单独标为「未观测到」，与中途出现的「观测断档」区分。
- **有序交接不产生断档。** 每个采集者正常停止时都结束自己的会话。距最后一次样本 8 秒内有新会话开始，就接着原来的记录，不另起一段。崩溃和强杀不发送结束，仍由服务端超时开断档。
- **启动后恢复观测。** 停止期间的空白不算断档。再次启动且地址未变时另起一段，标为「重新开始」。
- **撤销与写入用一把读写锁排队**，没有按设备分锁。两个数据库本来就各只有一个连接，分锁不会更快。撤销最多等待在途请求 2 秒。
- **会话配额。** 每台设备 10 分钟内最多 120 次协商，足够连续开关后台。
- **翻页时恰逢清理。** 180 天窗口裁剪后，服务端已抹去原始起点，接口可能再次返回同一条记录。管理台只在本次翻页期间记住前页记录的 ID，去重并跳过整页重复项。界面显示实际浏览到的页码。重新筛选、回到首页或离开页面时清空，旧地址和旧起点都不会写入翻页状态。
- **停留在历史页。** 首页按服务端时间滚动筛选，翻到旧页时固定查询窗口，所有页都在刷新时裁掉超过 180 天的内容，包括前次地址。服务暂不可用时，从最近一次服务端时间推算经过的时长。最后一条记录清理后，已消失的设备筛选会回到「全部设备」。
- **地区库读取。** 仓库内自带只读解析，未增加第三方依赖。
- **地区名称。** DB-IP City Lite 只有国家名带中文，省州和城市是英文，按「优先中文，其次英文」显示，例如「中国 · Zhejiang · Hangzhou」。香港、澳门、台湾在库中与国家并列，按原型显示在「中国」之下。
