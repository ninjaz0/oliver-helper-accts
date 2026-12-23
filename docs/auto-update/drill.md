# 更新演练

用试验版演练真实的更新代码。试验版是另一个程序：名字「OliverACCTS Trial」，自己的数据目录和登录目录，一次性发布密钥，只连本机 `127.0.0.1:18787`。不碰正式的 Oliver ACCTS 和 ChatGPT。

| 脚本 | 用途 |
|---|---|
| `cmd/accts-drill/drill.sh build <目录>` | 构建 9001、9002 和故意打不开的 9009。`WINDOWS=1` 同时构建 Windows 版 |
| `cmd/accts-drill/mac-check.sh <目录>` | 在 Mac 上自动跑完：正常更新、恢复后台、换回旧版、手动覆盖后修复 |
| `cmd/accts-drill/overlay-check.sh <0.6.0> <新版>` | 用正式的 0.6.0 复现手动覆盖。装有 Oliver ACCTS 的 Mac 上会拒绝运行 |
| `cmd/accts-drill/windows-check.ps1 -Dir <目录>` | 在 Windows 上自动跑完，CI 每次都跑。登录窗口开着时推送、正常更新、重复点击、换回旧版。给真人用的检查包见 [windows-check](windows-check.md) |

前两个 Mac 脚本加 `ROUNDS=5` 会连跑多轮，遇到第一次失败就停。

## 带下载标记的安装（需要人操作，约 5 分钟）

真实用户从网上下载 DMG，再手动放行，系统对这样的应用可能更严。脚本代替不了「放行」这一步。

准备：`drill.sh serve <目录>` 保持运行。

1. 用 Safari 打开 `http://127.0.0.1:18787/install/`，下载 `OliverACCTS-Trial.dmg`。
2. 打开 DMG，把「OliverACCTS Trial」拖进「应用程序」。
3. 打开它。系统会说无法验证开发者，点「完成」。
4. 打开「系统设置 → 隐私与安全性」，在底部找到它，点「仍要打开」，按提示输入密码。
5. 菜单栏出现图标后，告诉发布线程。之后不用操作，约两分钟内它会自动更新：图标消失几秒再出现。
6. 记下过程中出现的每一个系统提示，最好截图。特别留意有没有「已阻止修改应用」一类的通知。

发布线程这时执行 `drill.sh push <目录> 9002`，并检查安装的版本是否变成 9002，以及 `~/Library/Application Support/oliver-accts-trial/logs/desktop.log`。

做完后运行 `cmd/accts-drill/mac-check.sh clean`。
