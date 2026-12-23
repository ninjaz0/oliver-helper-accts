# 自动更新验证记录

2026-12-23，分支 `feat/auto-update`。做法见 [更新演练](drill.md)，设计见 [README](README.md)。

## 审查和修改之后的复验（2026-12-23，分支 `fix/client-070`）

| 检查 | 结果 |
|---|---|
| Mac 真机，13 个场景 | 92 项全部通过。更新时后台空档 12.3 秒，新版崩溃再换回 20.8 秒 |
| Windows（GitHub 的机器），12 个场景 | 全部通过 |
| 两个安装器同时启动 | 两个系统都只有一个生效，约 1 分钟后更新成功 |
| 安装器接手前就退出 | 旧版没有关闭，约 10 秒后重试成功 |
| 安装器放弃时交接记录删不掉 | 旧版照常打开，记录随后清掉，再推送能更新。Windows 上用真实的文件占用，Mac 上模拟 |
| 安装器相关测试在 Windows 上各重复 20 次 | 真实进程、文件和记录两组全部通过，另有两项只在 Mac 和 Linux 上跑 |

下面是第一次完整验证的记录。

## Mac 真机（macOS 27.2.1，Apple 芯片）

| 检查 | 结果 |
|---|---|
| 没有苹果签名的应用在「应用程序」里替换自己 | 临时签名和自签名各连续 3 次成功，没有拦截或密码提示 |
| 正式的 0.6.0 被手动覆盖成新版 | 连续 5 轮成功，后台恢复，强制结束后能自己起来 |
| 自动更新：下载、替换、后台恢复、删除旧版 | 连续 5 轮成功。加快换回的改动之后又跑 2 轮，成功 |
| 新版一启动就崩溃，自动换回旧版 | 每轮都成功，同一个版本不再重试 |
| 更新期间后台空档 | 最长 12.4 秒 |
| 新版崩溃再换回的后台空档 | 最长 20.7 秒。改动前 80 多秒，见下 |

交接单有效期至少 110 秒，以上都在有效期内。新版卡住不动时要看护满 75 秒，这种情况只在自动测试里走过。

系统提示：第一次启用后台和更新后，会出现「App Background Activity」通知，内容是「可以在后台运行」。没有别的弹窗。

## Windows（GitHub 的 Windows 机器，每次 CI 都跑）

用真实的试验版程序完整演练，2026-12-23 第一次全部通过：

| 检查 | 结果 |
|---|---|
| 登录窗口开着时推送更新 | 45 秒内没有动，窗口关闭后 2.1 秒装好 |
| 新版启动并被确认 | 0.6 秒 |
| 新版刚装好时连点 5 次图标 | 不影响，不算崩溃 |
| 新版一启动就崩溃 | 推送后 8.4 秒换回旧版，同一个版本不再重试 |
| Defender | 没有记录 |

桌面端测试也用真实进程走过运行中替换、启动失败换回、断电恢复。真实的 Windows 电脑还没有试过，步骤见 [Windows 真机检查](windows-check.md)。

## 自动测试覆盖的主要情况

| 情况 | 测试 |
|---|---|
| 更新前后 ChatGPT 不被关闭，登录不变，开着和没开着都一样 | `TestUpdateLeavesChatGPTAlone` |
| 交接单过期、电脑重启、改过时间、登录被换过，一律不用 | `TestUpdateTicketRefused`、`TestUpdateTicketRunsOut` |
| 后台起不来时，界面进程接着托管 | `TestUpdateGoesOnInASession` |
| 登录进行中收到更新，等它结束 | `TestUpdateDoesNotInterruptASignIn`、`TestUpdateWaitsForSignIn` |
| 电脑在更新途中睡眠过久，正常的新版不会被换掉 | `TestTableSleepDuringAnUpdate` |
| 换回旧版时又打开了程序，只有一个安装器在做 | `TestTableOneInstallerGoesBack` |
| 每一步断电一次或两次、失败一次、一直写不进磁盘，都能继续或换回 | `TestTablePowerCuts`、`TestTableFailures`、`TestTableEveryState` |
| 界面反复崩溃而后台仍占着锁，也能换回 | `TestNewProgramGoesBackWhileTheServiceRuns` |
| 安装前文件被改动过就不装 | `TestInstallerChecksAgain` |
| 下载途中或等待期间暂停推送就不装 | `TestPushIsHeldMeanwhile` |
| 拿不准就不锁定，原因消失就解锁 | `TestMustLock`、`TestUpdateDoesNotLock`、`TestUpdateLockEndsWithItsShell` |
| 核心起不来也能收到下一个版本 | `TestUpdateWithoutACore` |
| 换回旧版不动登录数据 | `TestNewProgramGoesBackAfterCrashes` |
| 签名不对、文件缺失或损坏的版本不会推给任何人 | `TestBrokenReleaseIsNeverAskedFor` |
| 内测用户先收到，取消后不退回也不锁定 | `TestInsidersGetReleasesFirst` |
| 转为正式版要两个系统都成功 | `TestReleaseIsPromotedOnceItWorkedEverywhere` |
| v0.6.0 和 main 的 55f5a52 建的数据库，升级后和新建的一致 | `TestUpgradeFrom060` |

## 过程中发现并修好的问题

- **更新后后台起不来。** 系统要在同一次注册里拒绝新程序两次，才会记住它。见 [README 3.4](README.md#34-macos-后台服务)。
- **新版崩溃后换回太慢。** macOS 不说明启动的是哪个进程，安装器要等满 75 秒，快到交接单的期限。现在自己找到新进程，崩溃后立即换回。
- **试运行期间重启电脑，新版不再被确认。** 别的程序可能用了同一个进程号。改用文件锁判断。
- **试运行期间重复点图标，被当成崩溃。** 已不计数。

## 没有验证的

- 更新时开着真实的 ChatGPT、使用真实账号。自动测试用的是模拟的 ChatGPT。
- 从浏览器下载、带下载标记的安装包，以及重启电脑后后台自己启动。需要人操作，见 [更新演练](drill.md)。
- 真实的 Windows 电脑，包括各种安全软件的反应。
- macOS 14 到 26，以及 Intel 芯片的 Mac。
