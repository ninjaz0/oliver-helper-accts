# 更新演练

用试验版演练真实的更新代码。试验版是另一个程序：名字「OliverACCTS Trial」，自己的数据目录和登录目录，一次性发布密钥，只连本机 `127.0.0.1:18787`。不碰正式的 Oliver ACCTS 和 ChatGPT。

| 脚本 | 用途 |
|---|---|
| `cmd/accts-drill/drill.sh build <目录>` | 构建 9001、9002 和故意打不开的 9009。`WINDOWS=1` 同时构建 Windows 版 |
| `cmd/accts-drill/mac-check.sh <目录>` | 在 Mac 上自动跑完：正常更新、恢复后台、换回旧版、手动覆盖后修复 |
| `cmd/accts-drill/overlay-check.sh <0.6.0> <新版>` | 用正式的 0.6.0 复现手动覆盖。装有 Oliver ACCTS 的 Mac 上会拒绝运行 |
| `cmd/accts-drill/windows-check.ps1 -Dir <目录>` | 在 Windows 上自动跑完，CI 每次都跑。登录窗口开着时推送、正常更新、重复点击、换回旧版。给真人用的检查包见 [windows-check](windows-check.md) |

前两个 Mac 脚本加 `ROUNDS=5` 会连跑多轮，遇到第一次失败就停。

## 带下载标记的安装和重启（需要人操作，约 10 分钟）

真实用户从网上下载 DMG 再手动放行，系统对这样的应用可能更严。放行和重启电脑，脚本代替不了。

制作：`PERSON=1 cmd/accts-drill/drill.sh build <目录>`，得到 `<目录>/person`。演练私钥不在里面。

给用户的步骤：

1. 双击 `开始检查.command`，按窗口里的提示做：用 Safari 下载，拖到「应用程序」，打开，在「系统设置 → 隐私与安全性」点「仍要打开」。
2. 菜单栏出现图标后不用操作，约 3 分钟。它会自动更新一次，图标消失几秒再出现。
3. 窗口提示后**重启电脑**。登录后先不要打开试验程序，再双击一次 `开始检查.command`，约 1 分钟。
4. 最后显示「通过」或「没有通过」。把 `结果.txt` 发回来，试验程序会自动删除。

中途出现别的系统提示就截图，不用处理。特别留意有没有「已阻止修改应用」一类的通知。

不影响正式的 Oliver ACCTS、ChatGPT 和用户的登录。
